package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

// holdReadCountingStore counts the reconciler's two backlog reads.
type holdReadCountingStore struct {
	*sqlite.Store
	lists, stats, marks atomic.Int64
	afterList           func()
}

func (c *holdReadCountingStore) ListDueSettlementHeldReservations(ctx context.Context, limit int, now time.Time) ([]storage.ActiveReservation, error) {
	c.lists.Add(1)
	out, err := c.Store.ListDueSettlementHeldReservations(ctx, limit, now)
	if c.afterList != nil {
		c.afterList()
	}
	return out, err
}

func (c *holdReadCountingStore) SettlementHoldBacklogStats(ctx context.Context, now time.Time) (storage.SettlementHoldBacklogStats, error) {
	c.stats.Add(1)
	return c.Store.SettlementHoldBacklogStats(ctx, now)
}

func (c *holdReadCountingStore) MarkSettlementReconcileAttempt(ctx context.Context, r storage.ActiveReservation) error {
	c.marks.Add(1)
	return c.Store.MarkSettlementReconcileAttempt(ctx, r)
}

// The periodic reconciler reads its backlog through the read-only handle, and
// a hold that ends between that read and the write is left alone.
func TestReconcileReadsBacklogThroughReadOnlyHandle(t *testing.T) {
	ctx := context.Background()
	var coordinatorCalls atomic.Int64
	coordinator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		coordinatorCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer coordinator.Close()
	cfg := baselineValidConfig(t)
	cfg.Coordinator.OperatorURL = coordinator.URL
	cfg.Storage.DBPath = filepath.Join(t.TempDir(), "gateway.db")
	writer, err := sqlite.Open(ctx, cfg.Storage.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	readOnly, err := sqlite.OpenReadOnly(ctx, cfg.Storage.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = readOnly.Close() })

	created := fixedNow()
	if err := writer.CreateAccount(ctx, storage.Account{
		AccountID: "acct_hold", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: created,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.ReserveQuota(ctx, storage.ReservationRequest{
		AccountID: "acct_hold", RequestID: "req_hold", WindowDate: created.Format("2006-01-02"),
		RequestedTokens: 10, DailyQuota: 100, CreatedAt: created, ExpiresAt: created.Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	if err := writer.SaveSettlementFallbackCandidate(ctx, storage.SettlementFallbackCandidate{
		AccountID: "acct_hold", RequestID: "req_hold", ReservationCreatedAt: created,
		RequiredInternalRequestID: "internal_req_hold",
		WindowDate:                created.Format("2006-01-02"), PromptTokens: 2, CompletionTokens: 3, MaxTotalTokens: 10,
		TokenSource: "gateway_estimated", Outcome: "unverified_streaming",
	}); err != nil {
		t.Fatal(err)
	}

	w := &holdReadCountingStore{Store: writer}
	ro := &holdReadCountingStore{Store: readOnly}
	ro.afterList = func() {
		if err := writer.RefundReservation(ctx, "acct_hold", "req_hold", created.Unix()); err != nil {
			t.Errorf("RefundReservation: %v", err)
		}
	}
	s := New(cfg, w, fakeOAuth{}, WithNow(func() time.Time { return created.Add(time.Hour) }), WithReadStore(ro))
	summary, err := s.ReconcileSettlementHolds(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Scanned != 1 || summary.Errors != 0 || summary.ActiveHeldBacklog != 0 {
		t.Fatalf("summary=%+v, want the listed hold found already ended", summary)
	}
	if w.marks.Load() != 1 || coordinatorCalls.Load() != 0 {
		t.Fatalf("marks=%d coordinator calls=%d, want the re-check to stop the pass", w.marks.Load(), coordinatorCalls.Load())
	}
	if ro.lists.Load() != 1 || ro.stats.Load() != 1 || w.lists.Load() != 0 || w.stats.Load() != 0 {
		t.Fatalf("read-only lists=%d stats=%d, writer lists=%d stats=%d", ro.lists.Load(), ro.stats.Load(), w.lists.Load(), w.stats.Load())
	}
}

func TestBackgroundStepMetrics(t *testing.T) {
	var b backgroundStepTimes
	b.record(stepPeerSweep, 3*time.Second)
	b.record(stepPeerSweep, time.Second)
	out := b.prometheus()
	for _, want := range []string{
		"gateway_background_step_last_seconds{step=\"peer_sweep\"} 1.000000\n",
		"gateway_background_step_max_seconds{step=\"peer_sweep\"} 3.000000\n",
		"gateway_background_step_max_seconds{step=\"journal_scan\"} 0.000000\n",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	labels := regexp.MustCompile(`(?m)^gateway_background_step_max_seconds\{step="([a-z_]+)"\} [0-9.]+$`).FindAllStringSubmatch(out, -1)
	if len(labels) != int(backgroundStepCount) {
		t.Fatalf("steps=%v, want %d", labels, backgroundStepCount)
	}
}

func TestBackgroundStepsRecordedAndOperatorOnly(t *testing.T) {
	ctx := context.Background()
	var srv *Server
	h, _, _, _ := newTestHarness(t, fakeOAuth{}, func(s *Server) {
		srv = s
		s.cfg.Settlement.JournalRetentionHours = 1
		j, err := journal.Open(journal.Options{Dir: filepath.Join(t.TempDir(), "journal")})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = j.Close() })
		s.journal = j
	})
	// An empty step can take 0 ns on a coarse clock, so mark "not run" as -1.
	for step := range srv.backgroundSteps.last {
		srv.backgroundSteps.last[step].Store(-1)
	}
	ran := func() (n int) {
		for step := range srv.backgroundSteps.last {
			if srv.backgroundSteps.last[step].Load() >= 0 {
				n++
			}
		}
		return n
	}
	if _, err := srv.RecoverSettlementJournalStartup(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if n := ran(); n != 0 {
		t.Fatalf("the startup pass recorded %d steps, want 0", n)
	}
	if _, err := srv.RecoverSettlementJournal(ctx, 10); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.ReconcileSettlementHolds(ctx, 10); err != nil {
		t.Fatal(err)
	}
	srv.RecordPeerSweep(time.Millisecond)
	if n := ran(); n != int(backgroundStepCount) {
		t.Fatalf("recorded %d steps, want all %d:\n%s", n, backgroundStepCount, srv.backgroundSteps.prometheus())
	}

	get := func(path, token string) string {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Body.String()
	}
	const series = "gateway_background_step_"
	if !strings.Contains(get("/admin/metrics", srv.cfg.Coordinator.OperatorKey), series) {
		t.Fatal("/admin/metrics lacks the background step series")
	}
	if strings.Contains(get("/metrics", ""), series) || strings.Contains(get("/admin/metrics", ""), series) {
		t.Fatal("background step series served without the operator bearer")
	}
}
