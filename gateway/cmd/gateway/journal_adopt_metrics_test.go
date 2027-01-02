package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/instance"
	"github.com/augstar/macprovider-gateway/internal/replica"
	"github.com/augstar/macprovider-gateway/internal/router"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

// adoptScrape serves the promoted gateway's /metrics (loopback scraper) and
// /admin/replication/status with a wired as main wires it.
func (h *adoptHarness) adoptScrape(t *testing.T, a *journalAdopter) (metrics func() string, status func() map[string]any) {
	t.Helper()
	cfg := config.Default()
	cfg.Auth.KeyHashSecret = "test-key-hash-secret"
	cfg.Auth.Demo.SigningSecret = "test-demo-secret"
	cfg.Storage.DBPath = h.db
	cfg.Coordinator.OperatorKey = "op_secret"
	store, err := sqlite.Open(context.Background(), h.db)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	hooks := router.ReplicationFenceHooks{Role: "primary", JournalAdoption: a.status, AdoptJournal: a.trigger, DiscardJournal: a.discard}
	handler := newGatewayRouter(cfg, store, store, nil, http.DefaultClient, nil,
		router.WithReplicationMetrics(func() string { return primaryReplicationMetrics(nil, a, time.Now()) }),
		router.WithReplicationFence(hooks)).Handler()
	get := func(path string, auth bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = "127.0.0.1:4711"
		if auth {
			req.Header.Set("Authorization", "Bearer op_secret")
		}
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, rr.Code, rr.Body.String())
		}
		return rr
	}
	metrics = func() string { return get("/metrics", false).Body.String() }
	status = func() map[string]any {
		var body struct {
			Adoption map[string]any `json:"journal_adoption"`
		}
		if err := json.Unmarshal(get("/admin/replication/status", true).Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body.Adoption
	}
	return metrics, status
}

// metricValue is the value of the series line `name` (with its labels) in
// a scrape; ok=false when the line is absent.
func metricValue(t *testing.T, scrape, series string) (float64, bool) {
	t.Helper()
	re := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(series) + ` (\S+)$`)
	m := re.FindStringSubmatch(scrape)
	if m == nil {
		return 0, false
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		t.Fatalf("%s: %v", series, err)
	}
	return v, true
}

func wantMetric(t *testing.T, scrape, series string, want float64) {
	t.Helper()
	if v, ok := metricValue(t, scrape, series); !ok || v != want {
		t.Fatalf("%s = %v (present %v), want %v\n%s", series, v, ok, want, adoptionLines(scrape))
	}
}

func adoptionLines(scrape string) string {
	var out []string
	for _, l := range strings.Split(scrape, "\n") {
		if strings.HasPrefix(l, "gateway_settlement_journal_adoption") {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

func wantState(t *testing.T, scrape, state string) {
	t.Helper()
	for _, s := range []string{router.JournalAdoptionNone, router.JournalAdoptionBlocked, router.JournalAdoptionPending, router.JournalAdoptionDone} {
		want := 0.0
		if s == state {
			want = 1
		}
		wantMetric(t, scrape, fmt.Sprintf("gateway_settlement_journal_adoption_state{state=%q}", s), want)
	}
}

// The promotion records the mirror's lag and the follower's last error in
// the adoption marker; journal_adoption in the primary's status shows them
// with the promotion time. A marker written before these fields still
// parses, shows none of them and is adopted.
func TestJournalAdoptRecordsTheMirrorAtPromote(t *testing.T) {
	h := newAdoptHarness(t)
	for deadline := time.Now().Add(10 * time.Second); h.ctrl.journal.f.Status().CaughtUpAt.IsZero(); {
		if time.Now().After(deadline) {
			t.Fatal("setup: the mirror never caught up")
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.p.srv.Close() // the primary is gone: the final pull fails
	before := h.ctrl.journal.f.Status().CaughtUpAt
	time.Sleep(1100 * time.Millisecond) // a lag of at least a second
	h.promoteWith(t, `{"dry_run":false,"sync_final":false}`)
	fst := h.ctrl.journal.f.Status()
	if fst.LastError == "" || fst.CaughtUpAt.IsZero() {
		t.Fatalf("setup: follower status %+v, want a last error and a catch-up time", fst)
	}
	raw, err := os.ReadFile(filepath.Join(h.mirror, replica.JournalAdoptPendingFile))
	if err != nil {
		t.Fatal(err)
	}
	var onDisk map[string]any
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatal(err)
	}
	if onDisk["v"] != float64(1) || onDisk["mirror_last_error"] != fst.LastError || onDisk["mirror_lag_bytes"] != float64(fst.LagBytes) {
		t.Fatalf("adopt.pending on disk %s, want v 1, mirror_last_error %q, mirror_lag_bytes %d", raw, fst.LastError, fst.LagBytes)
	}
	m, _, _ := readJournalAdoptMarker(h.mirror, replica.JournalAdoptPendingFile)
	lagMax := int64(time.Since(before)/time.Second) + 1
	if m.MirrorLagSeconds == nil || *m.MirrorLagSeconds != int64(m.PromotedAt.Sub(fst.CaughtUpAt)/time.Second) || *m.MirrorLagSeconds < 1 || *m.MirrorLagSeconds > lagMax {
		t.Fatalf("mirror_lag_seconds %v, want promoted_at - caught_up_at (%s - %s)", m.MirrorLagSeconds, m.PromotedAt, fst.CaughtUpAt)
	}

	a, _ := h.primary(t)
	_, status := h.adoptScrape(t, a)
	st := status()
	if st["state"] != router.JournalAdoptionPending || st["promote_mirror_last_error"] != fst.LastError ||
		st["promote_mirror_lag_bytes"] != float64(fst.LagBytes) || st["promote_mirror_lag_seconds"] != float64(*m.MirrorLagSeconds) ||
		st["promoted_at"] != m.PromotedAt.Format(time.RFC3339Nano) {
		t.Fatalf("journal_adoption %v, want the promote-time mirror facts of %s", st, raw)
	}
	a.close()

	// A marker from before these fields.
	old := fmt.Sprintf(`{"v":1,"source_database":%q,"promoted_at":%q,"revalidate_margin_seconds":300}`+"\n", m.SourceDatabase, m.PromotedAt.Format(time.RFC3339Nano))
	if err := os.WriteFile(filepath.Join(h.mirror, replica.JournalAdoptPendingFile), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	a, calls := h.primary(t)
	_, status = h.adoptScrape(t, a)
	st = status()
	for _, k := range []string{"promote_mirror_last_error", "promote_mirror_lag_bytes", "promote_mirror_lag_seconds"} {
		if _, ok := st[k]; ok {
			t.Fatalf("journal_adoption %v shows %s from a marker without it", st, k)
		}
	}
	if st["state"] != router.JournalAdoptionPending || st["promoted_at"] != m.PromotedAt.Format(time.RFC3339Nano) {
		t.Fatalf("journal_adoption %v from an older marker, want pending with its promoted_at", st)
	}
	a.startup(context.Background())
	if n := usageRows(t, h.db); a.status().State != router.JournalAdoptionDone || n != int64(len(h.p.keys)) || *calls != 0 {
		t.Fatalf("older marker: state %s rows %d calls %d, want done with one row per effect", a.status().State, n, *calls)
	}
}

// /metrics on the primary follows a pending adoption from a failed pass to
// done: state, pass failures, age, unsealed, re-check and quarantine counts.
func TestJournalAdoptMetricsFollowAPendingAdoption(t *testing.T) {
	h := newAdoptHarness(t)
	effects := float64(len(h.p.keys))
	h.p.srv.Close()
	h.promoteWith(t, `{"dry_run":false,"sync_final":false}`)
	a, _ := h.primary(t)
	metrics, _ := h.adoptScrape(t, a)
	held, err := instance.TryLock(h.mirror)
	if err != nil {
		t.Fatal(err)
	}
	a.startup(context.Background()) // fails: the mirror is locked
	_ = held.Unlock()
	s := metrics()
	wantState(t, s, router.JournalAdoptionPending)
	wantMetric(t, s, "gateway_settlement_journal_adoption_pass_failures_total", 1)
	wantMetric(t, s, "gateway_settlement_journal_adoption_held_mirror", 0)
	age, ok := metricValue(t, s, "gateway_settlement_journal_adoption_age_seconds")
	if since := time.Since(*a.status().PromotedAt).Seconds(); !ok || age < 0 || age > since+1 {
		t.Fatalf("age_seconds %v (present %v), want 0..%.0f\n%s", age, ok, since, adoptionLines(s))
	}
	if _, ok := metricValue(t, s, `gateway_settlement_journal_adoption_blocked{reason="peer_answered"}`); ok || strings.Contains(s, "gateway_settlement_journal_adoption_blocked{") {
		t.Fatalf("blocked series while pending:\n%s", adoptionLines(s))
	}

	a.limit = 2
	a.startup(context.Background())
	st := a.status()
	if st.Unsealed != int64(effects)-2 {
		t.Fatalf("setup: status %+v, want %v unsealed", st, effects-2)
	}
	s = metrics()
	wantState(t, s, router.JournalAdoptionPending)
	wantMetric(t, s, "gateway_settlement_journal_adoption_unsealed", effects-2)
	wantMetric(t, s, "gateway_settlement_journal_adoption_revalidate_remaining", float64(st.RevalidateRemaining))
	wantMetric(t, s, "gateway_settlement_journal_adoption_quarantined", float64(st.Quarantined))
	wantMetric(t, s, "gateway_settlement_journal_adoption_pass_failures_total", 1)

	// Distinct counts, each to its own series.
	a.mu.Lock()
	pub := a.status()
	pub.Unsealed, pub.RevalidateRemaining, pub.Quarantined = 7, 11, 13
	a.set(pub)
	a.mu.Unlock()
	s = metrics()
	wantMetric(t, s, "gateway_settlement_journal_adoption_unsealed", 7)
	wantMetric(t, s, "gateway_settlement_journal_adoption_revalidate_remaining", 11)
	wantMetric(t, s, "gateway_settlement_journal_adoption_quarantined", 13)

	a.limit = 100
	a.startup(context.Background())
	s = metrics()
	wantState(t, s, router.JournalAdoptionDone)
	wantMetric(t, s, "gateway_settlement_journal_adoption_unsealed", 0)
	if _, ok := metricValue(t, s, "gateway_settlement_journal_adoption_age_seconds"); ok {
		t.Fatalf("age_seconds once done:\n%s", adoptionLines(s))
	}
}

// A blocked adoption shows its reason (a reason this build does not know as
// "other") and its age; a held mirror beside it shows too. With journal
// replication off there are no adoption series.
func TestJournalAdoptMetricsShowABlockedAdoption(t *testing.T) {
	h := newAdoptHarness(t)
	h.promoteWith(t, `{"dry_run":false,"sync_final":false}`) // the peer answers: blocked
	a, _ := h.primary(t)
	metrics, _ := h.adoptScrape(t, a)
	s := metrics()
	wantState(t, s, router.JournalAdoptionBlocked)
	wantMetric(t, s, `gateway_settlement_journal_adoption_blocked{reason="peer_answered"}`, 1)
	if _, ok := metricValue(t, s, "gateway_settlement_journal_adoption_age_seconds"); !ok {
		t.Fatalf("no age_seconds while blocked:\n%s", adoptionLines(s))
	}
	wantMetric(t, s, "gateway_settlement_journal_adoption_pass_failures_total", 0)
	a.close()

	m, _, _ := readJournalAdoptMarker(h.mirror, replica.JournalAdoptBlockedFile)
	m.Reason = `by hand"}` + "\n" + `injected 1`
	m.PromotedAt = time.Now().Add(-time.Hour).UTC()
	if err := writeJournalAdoptMarker(h.mirror, replica.JournalAdoptBlockedFile, m); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(replica.JournalMirrorHeldDir(h.mirror), 0o700); err != nil {
		t.Fatal(err)
	}
	a, _ = h.primary(t)
	metrics, _ = h.adoptScrape(t, a)
	s = metrics()
	wantState(t, s, router.JournalAdoptionBlocked)
	wantMetric(t, s, `gateway_settlement_journal_adoption_blocked{reason="other"}`, 1)
	wantMetric(t, s, "gateway_settlement_journal_adoption_held_mirror", 1)
	if age, ok := metricValue(t, s, "gateway_settlement_journal_adoption_age_seconds"); !ok || age < 3595 || age > 3605 {
		t.Fatalf("age_seconds %v (present %v), want about 3600 for a promotion an hour ago\n%s", age, ok, adoptionLines(s))
	}
	if strings.Contains(s, "injected") {
		t.Fatalf("a marker's reason reached the scrape:\n%s", adoptionLines(s))
	}
	a.close()

	off := newJournalAdopter(config.Default(), replicationOptions{Role: rolePrimary}, h.db)
	off.load()
	if s := primaryReplicationMetrics(nil, off, time.Now()); strings.Contains(s, "gateway_settlement_journal_adoption") {
		t.Fatalf("adoption series with journal replication off:\n%s", s)
	}
}

// A pass that blocks the adoption (here: this primary's main database is
// not the mirror's source) is no failed pass.
func TestJournalAdoptMetricsDoNotCountABlockingPass(t *testing.T) {
	h := newAdoptHarness(t)
	h.p.srv.Close()
	h.promoteWith(t, `{"dry_run":false,"sync_final":false}`)
	a, _ := h.primary(t)
	a.mainID = func() (string, error) { return "ffffffffffff", nil }
	metrics, _ := h.adoptScrape(t, a)
	a.startup(context.Background())
	s := metrics()
	wantState(t, s, router.JournalAdoptionBlocked)
	wantMetric(t, s, `gateway_settlement_journal_adoption_blocked{reason="source_mismatch"}`, 1)
	wantMetric(t, s, "gateway_settlement_journal_adoption_pass_failures_total", 0)
}
