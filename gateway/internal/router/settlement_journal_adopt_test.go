package router

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// adoptCoordinator records the coordinator calls of an adoption pass.
type adoptCoordinator struct {
	mu     sync.Mutex
	calls  []string // path + " " + hold or request id, in order
	bodies map[string]map[string]any
	fail   map[string]bool // calls answered 503 (still recorded)
}

func newAdoptCoordinator(t *testing.T) (*adoptCoordinator, string) {
	c := &adoptCoordinator{bodies: map[string]map[string]any{}, fail: map[string]bool{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		id, _ := body["hold_id"].(string)
		if id == "" {
			id, _ = body["request_id"].(string)
		}
		c.mu.Lock()
		c.calls = append(c.calls, r.URL.Path+" "+id)
		c.bodies[r.URL.Path+" "+id] = body
		failed := c.fail[r.URL.Path+" "+id]
		c.mu.Unlock()
		if failed {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path == mediaBillingAdmitPath {
			writeJSON(w, http.StatusOK, map[string]any{"hold_id": "mh_" + id, "status": "active"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"hold_id": id, "charge_id": len(c.calls)})
	}))
	t.Cleanup(srv.Close)
	return c, srv.URL
}

// find returns the position of the first call, -1 if none, and the count.
func (c *adoptCoordinator) find(call string) (first, n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	first = -1
	for i, got := range c.calls {
		if got == call {
			if n++; first < 0 {
				first = i
			}
		}
	}
	return first, n
}

func (c *adoptCoordinator) seen(call string) bool { _, n := c.find(call); return n > 0 }

// A pending adoption counts in journal_pending, also in carry mode, so a
// fence and demote-reset refuse until it is done.
func TestJournalAdoptionPendingBlocksFenceAndDemote(t *testing.T) {
	var adoption atomic.Pointer[JournalAdoptionStatus]
	set := func(st JournalAdoptionStatus) { adoption.Store(&st) }
	set(JournalAdoptionStatus{State: JournalAdoptionPending, Quarantined: 2})
	var demotes atomic.Int32
	h, srv := newReadinessHarness(t, func(cfg *config.Config) {
		cfg.Coordinator.OperatorKey = "op_secret"
	}, WithReplicationFence(ReplicationFenceHooks{
		Role:            "primary",
		Generations:     func() map[string]string { return map[string]string{"gateway": "abcd1234/5"} },
		DemoteReset:     func(context.Context) ([]string, error) { demotes.Add(1); return nil, nil },
		TriggerShutdown: func() { demotes.Add(1) },
		JournalAdoption: func() JournalAdoptionStatus { return *adoption.Load() },
	}))
	call := func(method, path, body string) (int, map[string]any) {
		req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer op_secret")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		var out map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return rr.Code, out
	}
	errCode := func(out map[string]any) any {
		if e, ok := out["error"].(map[string]any); ok {
			return e["code"]
		}
		return out["error"]
	}

	// Pinned by quarantines (nothing unsealed): journal_pending 1.
	if code, st := call(http.MethodGet, "/admin/replication/status", ""); code != http.StatusOK || st["journal_pending"] != float64(1) || st["journal_quarantined"] != float64(2) {
		t.Fatalf("status %d %v, want journal_pending 1 and journal_quarantined 2", code, st)
	}
	set(JournalAdoptionStatus{State: JournalAdoptionPending, Unsealed: 3, RevalidateRemaining: 4})
	code, st := call(http.MethodGet, "/admin/replication/status", "")
	if ja, _ := st["journal_adoption"].(map[string]any); code != http.StatusOK || st["journal_pending"] != float64(7) || ja["revalidate_remaining"] != float64(4) {
		t.Fatalf("status %d %v, want journal_pending 7 and journal_adoption", code, st)
	}
	srv.replicationFence.carry.Store(true)
	if n, err := srv.HandoffJournalPending(); err != nil || n != 7 {
		t.Fatalf("carry-mode HandoffJournalPending = %d %v, want 7: an adoption is no carried answer", n, err)
	}
	srv.replicationFence.carry.Store(false)
	code, out := call(http.MethodPost, "/admin/replication/fence", `{"drain_timeout_seconds":2}`)
	if ja, _ := out["journal_adoption"].(map[string]any); code != http.StatusConflict || out["error"] != "journal_adoption_pending" || out["journal_pending"] != float64(7) ||
		out["fenced"] != false || ja["state"] != JournalAdoptionPending || ja["unsealed"] != float64(3) || srv.ReplicationFenced() {
		t.Fatalf("fence %d %v fenced=%v, want 409 journal_adoption_pending with the adoption, without fencing", code, out, srv.ReplicationFenced())
	}

	// Done: the fence goes through; an adoption appearing afterwards blocks
	// demote-reset, also in carry mode.
	set(JournalAdoptionStatus{State: JournalAdoptionDone})
	if code, out := call(http.MethodPost, "/admin/replication/fence", `{"drain_timeout_seconds":2}`); code != http.StatusOK {
		t.Fatalf("fence after adoption %d %v", code, out)
	}
	set(JournalAdoptionStatus{State: JournalAdoptionPending})
	srv.replicationFence.carry.Store(true)
	demote := `{"confirm":"reset-fenced-primary","expected_generations":{"gateway":"abcd1234/5"}}`
	if code, out := call(http.MethodPost, "/admin/replication/demote-reset", demote); code != http.StatusConflict || errCode(out) != "replication_journal_not_empty" || demotes.Load() != 0 {
		t.Fatalf("demote-reset with adoption pending %d %v", code, out)
	}
	srv.replicationFence.carry.Store(false)
	if code, _ := call(http.MethodPost, "/admin/replication/unfence", `{}`); code != http.StatusOK {
		t.Fatalf("unfence %d", code)
	}
}

// T-9: the former primary died with effects in every state; the mirror is a
// byte copy of its journal and the database copy predates its last seal.
// Adoption settles each exactly once, keeps the grace windows, and a second
// pass or a restart adds nothing.
func TestAdoptedJournalCrashFailoverEndToEnd(t *testing.T) {
	coord, url := newAdoptCoordinator(t)
	start := fixedNow()
	clock := &atomic.Pointer[time.Time]{}
	clock.Store(&start)
	now := func() time.Time { return *clock.Load() }
	at := func(d time.Duration) { t := start.Add(d); clock.Store(&t) }
	srv, store, dbPath, _, cfg := newJournalHarness(t, func(cfg *config.Config) {
		testRouterBackendConfig(url, "http://127.0.0.1:1")(cfg)
	}, WithNow(now))
	routedGrace := time.Duration(cfg.RouterBackend.TimeoutSeconds+30) * time.Second

	// The database copy: reservations the replicated main database holds.
	for _, id := range []string{"s-unsealed", "s-late"} {
		seedJournalReservation(t, store, "acct-"+id, id, 20)
	}

	// The former primary's journal.
	primaryDir := t.TempDir()
	pj, err := journal.Open(journal.Options{Dir: primaryDir, Fsync: true, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	write := func(rec journal.Record) journal.Key {
		t.Helper()
		if err := pj.WriteEffect(rec); err != nil {
			t.Fatal(err)
		}
		return rec.Key()
	}
	write(journalSettleEffect("acct-s-unsealed", "s-unsealed"))
	late := write(journalSettleEffect("acct-s-late", "s-late"))
	wallet := journalSettleEffect("acct-wallet", "w-1")
	wallet.WalletSessionID = "session-missing" // no session row in the copy
	write(wallet)
	write(journal.Record{AccountID: "acct-r", RequestID: "measured", Effect: journal.EffectRoutedClose, RoutedHoldID: "rh_measured", PromptTokens: 5, CompletionTokens: 7, RoutedSettleReason: "success"})
	write(journal.Record{AccountID: "acct-r", RequestID: "offline", Effect: journal.EffectRoutedOfflineAdmit, RoutedHoldID: "rh_offline", RoutedLateAdmitBody: json.RawMessage(`{"hold_id":"rh_offline","request_id":"offline"}`)})
	write(journal.Record{AccountID: "acct-r", RequestID: "offline", Effect: journal.EffectRoutedClose, RoutedHoldID: "rh_offline", PromptTokens: 3, CompletionTokens: 4, RoutedSettleReason: "success"})
	write(journal.Record{AccountID: "acct-m", RequestID: "video", Effect: journal.EffectMediaAdmit, MediaKind: "video", MediaModel: "m", MediaUnits: 1})
	write(journal.Record{AccountID: "acct-m", RequestID: "video", Effect: journal.EffectMediaClose, MediaKind: "video", MediaModel: "m", MediaUnits: 1, MediaHoldID: "mh_video", MediaOutcome: "succeeded", MediaDeliveredUnits: 1})
	watermark := start.Add(10 * time.Minute) // last verified database pass
	at(11 * time.Minute)
	// Sealed after the watermark: the database copy has no usage row.
	if err := pj.WriteSeal(late, journal.SealSettled); err != nil {
		t.Fatal(err)
	}
	write(journal.Record{AccountID: "acct-m", RequestID: "image", Effect: journal.EffectMediaAdmit, MediaKind: "image", MediaModel: "m", MediaUnits: 1})
	at(12*time.Minute - 5*time.Second)
	write(journal.Record{AccountID: "acct-r", RequestID: "dispatch", Effect: journal.EffectRoutedDispatch, RoutedHoldID: "rh_dispatch", RoutedFunding: "prepaid", RoutedBoundCredits: 50})
	// Unlimited holds are journaled with funding "prepaid" as well.
	write(journal.Record{AccountID: "acct-r", RequestID: "unlimited", Effect: journal.EffectRoutedDispatch, RoutedHoldID: "rh_unlimited", RoutedFunding: "prepaid"})
	// An offline admit whose request may still be streaming there.
	write(journal.Record{AccountID: "acct-r", RequestID: "offline-live", Effect: journal.EffectRoutedOfflineAdmit, RoutedHoldID: "rh_offline_live", RoutedLateAdmitBody: json.RawMessage(`{"hold_id":"rh_offline_live","request_id":"offline-live"}`)})
	write(journal.Record{AccountID: "acct-r", RequestID: "offline-live", Effect: journal.EffectRoutedDispatch, RoutedHoldID: "rh_offline_live", RoutedFunding: "prepaid"})
	write(journal.Record{AccountID: "acct-r", RequestID: "r:hold:rh_ambig", Effect: journal.EffectRoutedClose, RoutedHoldID: "rh_ambig", RoutedSettleReason: journal.RoutedSettleReasonAdmitRetryAmbiguous})
	if err := pj.Close(); err != nil {
		t.Fatal(err)
	}
	// The mirror is a byte copy; the primary's directory is gone.
	mirrorDir := filepath.Join(t.TempDir(), "settlement-journal-replica")
	if err := os.CopyFS(mirrorDir, os.DirFS(primaryDir)); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(primaryDir); err != nil {
		t.Fatal(err)
	}
	open := func() *journal.Journal {
		m, err := journal.Open(journal.Options{Dir: mirrorDir, Fsync: true, Adopter: true, Now: now})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	mirror := open()
	since := watermark.Add(-5 * time.Minute)
	// The delivered close fails at first, so it stays in the mirror while
	// the re-checks run.
	pass := func() {
		t.Helper()
		if _, err := srv.RecoverAdoptedSettlementJournal(context.Background(), mirror, 0, since); err != nil {
			t.Fatal(err)
		}
	}

	// Promotion at +12 min.
	at(12 * time.Minute)
	pass()
	for _, c := range []string{routedBillingClosePath + " rh_dispatch", routedBillingClosePath + " rh_ambig", mediaBillingAdmitPath + " image"} {
		if coord.seen(c) {
			t.Fatalf("%q sent inside its grace window", c)
		}
	}
	at(12*time.Minute + routedGrace + time.Second)
	pass()
	if coord.seen(mediaBillingAdmitPath + " image") {
		t.Fatal("media admit re-driven inside the media job grace")
	}
	at(11*time.Minute + adoptedMediaAdmitGrace + time.Second)
	pass()
	// A held request may run up to the longest routed bound (the stream
	// ceiling) on the former primary: nothing held is closed before it.
	dispatchGrace := srv.adoptedDispatchGrace(routedGrace)
	if dispatchGrace < time.Duration(cfg.Timeouts.StreamCeilingMaxSeconds)*time.Second {
		t.Fatalf("dispatch grace %s below the stream ceiling", dispatchGrace)
	}
	at(12*time.Minute + dispatchGrace - 10*time.Second)
	pass()
	for _, hold := range []string{"rh_dispatch", "rh_unlimited"} {
		if coord.seen(routedBillingClosePath + " " + hold) {
			t.Fatalf("%s closed inside the longest request bound", hold)
		}
	}
	if coord.seen(routedLateAdmitPath + " rh_offline_live") {
		t.Fatal("offline admit without its close replayed inside its grace")
	}
	at(12*time.Minute + dispatchGrace)
	pass()

	// (1) one usage row per settle, with the journaled tokens.
	for _, acct := range []string{"acct-s-unsealed", "acct-s-late", "acct-wallet"} {
		if rows, total := usageTokenTotals(t, dbPath, acct); rows != 1 || total != 20 {
			t.Fatalf("%s usage rows %d total %d, want exactly one row of 20 tokens", acct, rows, total)
		}
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var window string
	if err := db.QueryRow(`SELECT window_date FROM usage_events WHERE request_id = 's-late'`).Scan(&window); err != nil || window != journalTestWindow {
		t.Fatalf("s-late usage window %q err %v, want the journaled window", window, err)
	}
	// (2) one close per hold: measured, and zero credit for the ambiguous cancel.
	for _, hold := range []string{"rh_measured", "rh_offline", "rh_dispatch", "rh_ambig", "rh_unlimited", "rh_offline_live"} {
		if _, n := coord.find(routedBillingClosePath + " " + hold); n != 1 {
			t.Fatalf("%s closed %d times, want once; calls %v", hold, n, coord.calls)
		}
	}
	for _, c := range []string{mediaBillingClosePath + " mh_video", mediaBillingAdmitPath + " image", mediaBillingClosePath + " mh_image"} {
		if _, n := coord.find(c); n != 1 {
			t.Fatalf("%q sent %d times, want once", c, n)
		}
	}
	measured := coord.bodies[routedBillingClosePath+" rh_measured"]
	if measured["prompt_tokens"] != float64(5) || measured["completion_tokens"] != float64(7) || measured["use_bound"] != false {
		t.Fatalf("measured close %v, want the journaled tokens", measured)
	}
	ambig := coord.bodies[routedBillingClosePath+" rh_ambig"]
	if ambig["prompt_tokens"] != float64(0) || ambig["completion_tokens"] != float64(0) || ambig["use_bound"] != false {
		t.Fatalf("ambiguous cancel close %v, want zero credit", ambig)
	}
	if d := coord.bodies[routedBillingClosePath+" rh_dispatch"]; d["use_bound"] != true || d["settle_reason"] != "crash_recovery" {
		t.Fatalf("dispatch-only close %v, want the full-bound crash_recovery charge", d)
	}
	// (3) the late admit precedes its close.
	la, _ := coord.find(routedLateAdmitPath + " rh_offline")
	if cl, _ := coord.find(routedBillingClosePath + " rh_offline"); la < 0 || cl < la {
		t.Fatalf("late admit at %d, close at %d: the admit must come first", la, cl)
	}
	// (5) everything resolved in the mirror.
	res, err := mirror.ScanWith(journal.ScanOptions{Revalidate: true, SealedSince: since})
	if err != nil || len(res.Unsealed) != 0 || len(res.Revalidate) != 0 || res.Quarantined != 0 {
		t.Fatalf("mirror unsealed %d revalidate %d quarantined %d err %v, want all resolved", len(res.Unsealed), len(res.Revalidate), res.Quarantined, err)
	}

	// T-12: another pass and a restart add no call and no usage row.
	coord.mu.Lock()
	calls := len(coord.calls)
	coord.mu.Unlock()
	pass()
	if err := mirror.Close(); err != nil {
		t.Fatal(err)
	}
	mirror = open()
	t.Cleanup(func() { _ = mirror.Close() })
	at(12*time.Minute + 2*dispatchGrace)
	pass()
	if got := len(coord.calls); got != calls {
		t.Fatalf("coordinator calls %d after a restart, want %d: %v", got, calls, coord.calls[calls:])
	}
	for _, acct := range []string{"acct-s-unsealed", "acct-s-late", "acct-wallet"} {
		if rows, _ := usageTokenTotals(t, dbPath, acct); rows != 1 {
			t.Fatalf("%s usage rows %d after a restart, want 1", acct, rows)
		}
	}
}

// Effects a pass keeps retrying do not starve the re-check of sealed ones.
func TestAdoptedJournalRevalidateHasItsOwnBudget(t *testing.T) {
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	t.Cleanup(down.Close)
	srv, store, dbPath, _, _ := newJournalHarness(t, func(cfg *config.Config) {
		testRouterBackendConfig(down.URL, "http://127.0.0.1:1")(cfg)
	})
	seedJournalReservation(t, store, "acct-late", "late", 20)
	dir := t.TempDir()
	primary, err := journal.Open(journal.Options{Dir: dir, Fsync: true, Now: fixedNow})
	if err != nil {
		t.Fatal(err)
	}
	late := journalSettleEffect("acct-late", "late")
	if err := primary.WriteEffect(late); err != nil {
		t.Fatal(err)
	}
	if err := primary.WriteSeal(late.Key(), journal.SealSettled); err != nil {
		t.Fatal(err)
	}
	_ = primary.Close()
	mirror, err := journal.Open(journal.Options{Dir: dir, Fsync: true, Adopter: true, Now: fixedNow})
	if err != nil {
		t.Fatal(err)
	}
	for _, hold := range []string{"rh_1", "rh_2", "rh_3"} {
		if err := mirror.WriteEffect(journal.Record{AccountID: "acct-r", RequestID: hold, Effect: journal.EffectRoutedClose, RoutedHoldID: hold, PromptTokens: 1, RoutedSettleReason: "success"}); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = mirror.Close() })
	if _, err := srv.RecoverAdoptedSettlementJournal(context.Background(), mirror, 2, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if rows, _ := usageTokenTotals(t, dbPath, "acct-late"); rows != 1 {
		t.Fatalf("late-sealed settle usage rows %d, want 1 although the routed closes used the whole batch", rows)
	} // The re-check seal lands in an adopter segment: nothing is left to re-check.
	if res, err := mirror.ScanWith(journal.ScanOptions{Revalidate: true}); err != nil || res.RevalidateTotal != 0 {
		t.Fatalf("re-check did not converge: %d left, err %v", res.RevalidateTotal, err)
	}
}

// A sealed video admit proves a job row only in the former primary's
// database: without the row in this copy its hold is refunded (after the
// grace), with the row it is only marked checked. Other sealed media admits
// are marked checked without any call.
func TestAdoptedJournalRechecksSealedVideoAdmits(t *testing.T) {
	coord, url := newAdoptCoordinator(t)
	start := fixedNow()
	clock := &atomic.Pointer[time.Time]{}
	clock.Store(&start)
	now := func() time.Time { return *clock.Load() }
	srv, store, _, _, cfg := newJournalHarness(t, func(cfg *config.Config) {
		testRouterBackendConfig(url, "http://127.0.0.1:1")(cfg)
	}, WithNow(now))
	job := storage.VideoJob{JobID: "video_0123456789abcdef0123456789abcdef", AccountID: "acct-m", RequestID: "vid-present", HoldID: "mh_present",
		Model: "m", Size: "720x1280", Seconds: 8, Status: storage.VideoStatusQueued, CreatedAt: start,
		DeadlineAt: start.Add(time.Hour), NextPollAt: start, UpdatedAt: start}
	if ok, err := store.InsertVideoJob(context.Background(), job, 2, 32); err != nil || !ok {
		t.Fatalf("insert video job: %v %v", ok, err)
	}
	job.JobID, job.RequestID, job.HoldID = "video_fedcba9876543210fedcba9876543210", "vid-unsealed", "mh_unsealed"
	if ok, err := store.InsertVideoJob(context.Background(), job, 2, 32); err != nil || !ok {
		t.Fatalf("insert video job: %v %v", ok, err)
	}
	dir := t.TempDir()
	primary, err := journal.Open(journal.Options{Dir: dir, Fsync: true, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range []journal.Record{
		{AccountID: "acct-m", RequestID: "vid-missing", Effect: journal.EffectMediaAdmit, MediaKind: "video", MediaModel: "m", MediaUnits: 1},
		{AccountID: "acct-m", RequestID: "vid-present", Effect: journal.EffectMediaAdmit, MediaKind: "video", MediaModel: "m", MediaUnits: 1},
		{AccountID: "acct-m", RequestID: "img", Effect: journal.EffectMediaAdmit, MediaKind: "image", MediaModel: "m", MediaUnits: 1},
		{AccountID: "acct-m", RequestID: "vid-delivered", Effect: journal.EffectMediaAdmit, MediaKind: "video", MediaModel: "m", MediaUnits: 1},
	} {
		if err := primary.WriteEffect(rec); err != nil {
			t.Fatal(err)
		}
		if err := primary.WriteSeal(rec.Key(), journal.SealSettled); err != nil {
			t.Fatal(err)
		}
	}
	// Admitted, no row in this copy, seal lost: may still run there.
	if err := primary.WriteEffect(journal.Record{AccountID: "acct-m", RequestID: "vid-unsealed-missing", Effect: journal.EffectMediaAdmit, MediaKind: "video", MediaModel: "m", MediaUnits: 1}); err != nil {
		t.Fatal(err)
	}
	// Admitted with its row, but the seal never reached the mirror.
	if err := primary.WriteEffect(journal.Record{AccountID: "acct-m", RequestID: "vid-unsealed", Effect: journal.EffectMediaAdmit, MediaKind: "video", MediaModel: "m", MediaUnits: 1}); err != nil {
		t.Fatal(err)
	}
	// Delivered on the former primary; its close never reached the coordinator.
	if err := primary.WriteEffect(journal.Record{AccountID: "acct-m", RequestID: "vid-delivered", Effect: journal.EffectMediaClose, MediaKind: "video", MediaModel: "m", MediaUnits: 1, MediaHoldID: "mh_delivered", MediaOutcome: "succeeded", MediaDeliveredUnits: 1}); err != nil {
		t.Fatal(err)
	}
	if err := primary.Close(); err != nil {
		t.Fatal(err)
	}
	mirror, err := journal.Open(journal.Options{Dir: dir, Fsync: true, Adopter: true, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mirror.Close() })
	pass := func() {
		t.Helper()
		if _, err := srv.RecoverAdoptedSettlementJournal(context.Background(), mirror, 0, start); err != nil {
			t.Fatal(err)
		}
	}
	coord.mu.Lock()
	coord.fail[mediaBillingClosePath+" mh_delivered"] = true
	coord.mu.Unlock()
	pass()
	if coord.seen(mediaBillingAdmitPath + " vid-missing") {
		t.Fatalf("video admit re-checked inside its grace: %v", coord.calls)
	}
	// The row is here: checked at once, without waiting the grace.
	if res, err := mirror.ScanWith(journal.ScanOptions{Revalidate: true}); err != nil ||
		slices.ContainsFunc(res.Revalidate, func(r journal.Record) bool { return r.RequestID == "vid-present" }) ||
		slices.ContainsFunc(res.Unsealed, func(r journal.Record) bool { return r.RequestID == "vid-unsealed" }) {
		t.Fatalf("video admit with its job row still waiting (err %v)", err)
	}
	if coord.seen(mediaBillingAdmitPath + " vid-unsealed") {
		t.Fatal("unsealed video admit with its job row sent to the coordinator")
	}
	_ = cfg
	// Past the image grace the video admits still wait.
	mid := start.Add(adoptedMediaAdmitGrace + time.Minute)
	clock.Store(&mid)
	pass()
	if coord.seen(mediaBillingAdmitPath + " vid-missing") {
		t.Fatal("video admit re-checked after the image grace, before the video grace")
	}
	// Literal bounds: the longest video job (4 h) still waits; at 4 h 10 min
	// the holds are refunded, below the coordinator's 6 h media reaper.
	if adoptedVideoAdmitGrace != 4*time.Hour+10*time.Minute {
		t.Fatalf("video grace %v, want the 4 h job limit plus a 10 min close margin (below the 6 h reaper)", adoptedVideoAdmitGrace)
	}
	almost := start.Add(4 * time.Hour)
	clock.Store(&almost)
	pass()
	if coord.seen(mediaBillingAdmitPath+" vid-missing") || coord.seen(mediaBillingAdmitPath+" vid-unsealed-missing") {
		t.Fatalf("video admit re-driven while the longest video job may still run: %v", coord.calls)
	}
	later := start.Add(4*time.Hour + 10*time.Minute)
	clock.Store(&later)
	pass()
	if _, n := coord.find(mediaBillingClosePath + " mh_vid-unsealed-missing"); n != 1 || coord.bodies[mediaBillingClosePath+" mh_vid-unsealed-missing"]["outcome"] != "failed" {
		t.Fatalf("unsealed missing-row video hold refunded %d times at the grace, want once as failed", n)
	}
	if _, n := coord.find(mediaBillingClosePath + " mh_vid-missing"); n != 1 {
		t.Fatalf("missing-row video hold refunded %d times at the grace, want once", n)
	}
	if coord.seen(mediaBillingAdmitPath+" vid-delivered") || coord.bodies[mediaBillingClosePath+" mh_delivered"]["outcome"] != "succeeded" {
		t.Fatalf("a video admit whose delivered close is pending was re-checked: %v", coord.calls)
	}
	if open, err := mirror.Scan(); err != nil || !slices.ContainsFunc(open.Unsealed, func(r journal.Record) bool {
		return r.RequestID == "vid-delivered" && r.Effect == journal.EffectMediaClose
	}) {
		t.Fatalf("pending delivered close sealed without reaching the coordinator (err %v)", err)
	}
	coord.mu.Lock()
	delete(coord.fail, mediaBillingClosePath+" mh_delivered")
	coord.mu.Unlock()
	last := later.Add(time.Hour)
	clock.Store(&last)
	pass()
	if _, n := coord.find(mediaBillingClosePath + " mh_vid-missing"); n != 1 {
		t.Fatalf("missing-row video hold refunded %d times, want once; calls %v", n, coord.calls)
	}
	if c := coord.bodies[mediaBillingClosePath+" mh_vid-missing"]; c["outcome"] != "failed" {
		t.Fatalf("missing-row video close %v, want the failed (refund) outcome", c)
	}
	if coord.bodies[mediaBillingClosePath+" mh_delivered"]["outcome"] != "succeeded" {
		t.Fatalf("delivered close %v, want succeeded", coord.bodies[mediaBillingClosePath+" mh_delivered"])
	}
	if coord.seen(mediaBillingAdmitPath + " vid-delivered") {
		t.Fatal("a video admit whose close is journaled was re-checked (refund of delivered work)")
	}
	if coord.seen(mediaBillingAdmitPath+" vid-present") || coord.seen(mediaBillingAdmitPath+" img") {
		t.Fatalf("admit with a row, or an image admit, sent to the coordinator: %v", coord.calls)
	}
	res, err := mirror.ScanWith(journal.ScanOptions{Revalidate: true, SealedSince: start})
	if err != nil || res.RevalidateTotal != 0 || len(res.Unsealed) != 0 {
		t.Fatalf("revalidate left %d, unsealed %d, err %v; want every media effect resolved", res.RevalidateTotal, len(res.Unsealed), err)
	}
}

// One adopted effect is re-driven at most once per recovery interval
// although adoption passes run every second: in the main loop, the re-check
// loop and the offline admit lane.
func TestAdoptedJournalPacesRedrivesPerEffect(t *testing.T) {
	var mu sync.Mutex
	calls := map[string]int{}
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls[r.URL.Path]++
		mu.Unlock()
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	t.Cleanup(down.Close)
	snapshot := func() map[string]int {
		mu.Lock()
		defer mu.Unlock()
		out := map[string]int{}
		for k, v := range calls {
			out[k] = v
		}
		return out
	}
	start := fixedNow()
	clock := &atomic.Pointer[time.Time]{}
	clock.Store(&start)
	srv, _, _, _, cfg := newJournalHarness(t, func(cfg *config.Config) {
		testRouterBackendConfig(down.URL, "http://127.0.0.1:1")(cfg)
	}, WithNow(func() time.Time { return *clock.Load() }))
	dir := t.TempDir()
	old := func() time.Time { return start.Add(-adoptedVideoAdmitGrace - time.Hour) }
	primary, err := journal.Open(journal.Options{Dir: dir, Fsync: true, Now: old})
	if err != nil {
		t.Fatal(err)
	}
	vid := journal.Record{AccountID: "acct-m", RequestID: "vid", Effect: journal.EffectMediaAdmit, MediaKind: "video", MediaModel: "m", MediaUnits: 1}
	for _, rec := range []journal.Record{
		{AccountID: "acct-r", RequestID: "m", Effect: journal.EffectRoutedClose, RoutedHoldID: "rh_m", PromptTokens: 1, RoutedSettleReason: "success"},
		{AccountID: "acct-r", RequestID: "off", Effect: journal.EffectRoutedOfflineAdmit, RoutedHoldID: "rh_off", RoutedLateAdmitBody: json.RawMessage(`{"hold_id":"rh_off","request_id":"off"}`)},
		{AccountID: "acct-r", RequestID: "off", Effect: journal.EffectRoutedClose, RoutedHoldID: "rh_off", PromptTokens: 1, RoutedSettleReason: "success"},
		vid,
	} {
		if err := primary.WriteEffect(rec); err != nil {
			t.Fatal(err)
		}
	}
	if err := primary.WriteSeal(vid.Key(), journal.SealSettled); err != nil {
		t.Fatal(err)
	}
	_ = primary.Close()
	mirror, err := journal.Open(journal.Options{Dir: dir, Fsync: true, Adopter: true, Now: fixedNow})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mirror.Close() })
	pass := func(at time.Time) {
		t.Helper()
		clock.Store(&at)
		if _, err := srv.RecoverAdoptedSettlementJournal(context.Background(), mirror, 0, time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 5; i++ {
		pass(start.Add(time.Duration(i) * time.Second))
	}
	first := snapshot()
	for _, path := range []string{routedBillingClosePath, routedLateAdmitPath, mediaBillingAdmitPath} {
		if first[path] != 1 {
			t.Fatalf("%s tried %d times in five 1 s passes, want once (calls %v)", path, first[path], first)
		}
	}
	// A handle reopened on the same mirror (the adopter reopens it after a
	// failed pass) keeps the pacing: still once within the interval.
	if err := mirror.Close(); err != nil {
		t.Fatal(err)
	}
	if mirror, err = journal.Open(journal.Options{Dir: dir, Fsync: true, Adopter: true, Now: fixedNow}); err != nil {
		t.Fatal(err)
	}
	reopened := mirror
	t.Cleanup(func() { _ = reopened.Close() })
	for i := 5; i < 8; i++ {
		pass(start.Add(time.Duration(i) * time.Second))
	}
	if got := snapshot(); !maps.Equal(got, first) {
		t.Fatalf("a reopened handle on the same mirror re-drove within the interval: %v, before %v", got, first)
	}
	// A wall clock stepped back does not stall the effect for the step.
	pass(start.Add(-time.Hour))
	if back := snapshot(); back[routedBillingClosePath] <= first[routedBillingClosePath] {
		t.Fatalf("close stalled after a backward clock step (calls %v)", back)
	}
	first = snapshot()
	pass(start.Add(-time.Hour + time.Duration(cfg.Settlement.JournalRecoveryIntervalSeconds)*time.Second))
	again := snapshot()
	for _, path := range []string{routedBillingClosePath, mediaBillingAdmitPath} {
		if again[path] <= first[path] {
			t.Fatalf("%s not tried again after the interval (calls %v)", path, again)
		}
	}
	// Another adopted journal with the same key starts with nothing paced.
	other, err := journal.Open(journal.Options{Dir: t.TempDir(), Fsync: true, Adopter: true, Now: fixedNow})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	if err := other.WriteEffect(journal.Record{AccountID: "acct-r", RequestID: "m", Effect: journal.EffectRoutedClose, RoutedHoldID: "rh_m", PromptTokens: 1, RoutedSettleReason: "success"}); err != nil {
		t.Fatal(err)
	}
	prev := snapshot()
	at := start.Add(-time.Hour + time.Duration(cfg.Settlement.JournalRecoveryIntervalSeconds)*time.Second + time.Second)
	clock.Store(&at)
	if _, err := srv.RecoverAdoptedSettlementJournal(context.Background(), other, 0, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if got := snapshot(); got[routedBillingClosePath] <= prev[routedBillingClosePath] {
		t.Fatalf("a new adoption's effect was paced by the previous adoption (calls %v)", got)
	}
}

// The common re-check: the database copy already has the settlement (plain
// and wallet-session). The re-check verifies it, adds nothing and
// quarantines nothing.
func TestAdoptedJournalRecheckOfSettledUsageIsANoop(t *testing.T) {
	srv, store, dbPath, own, _ := newJournalHarness(t, nil)
	seedJournalReservation(t, store, "acct-done", "done", 20)
	seedJournalWalletReservation(t, store, "acct-wdone", "ws_done", "wdone", 20)
	plain := journalSettleEffect("acct-done", "done")
	wallet := journalSettleEffect("acct-wdone", "wdone")
	wallet.WalletSessionID = "ws_done"
	recs := []journal.Record{plain, wallet}
	for _, rec := range recs {
		if err := own.WriteEffect(rec); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := srv.RecoverSettlementJournal(context.Background(), 10); err != nil {
		t.Fatal(err)
	}
	accounts := []string{"acct-done", "acct-wdone"}
	before := map[string]int64{}
	for _, acct := range accounts {
		rows, total := usageTokenTotals(t, dbPath, acct)
		if rows != 1 {
			t.Fatalf("setup: %s has %d usage rows", acct, rows)
		}
		before[acct] = total
	}
	if _, err := srv.RecoverAdoptedSettlementJournal(context.Background(), own, 0, time.Time{}); err == nil {
		t.Fatal("a journal not opened as an adopter was accepted: its re-check seals would never drain")
	}
	dir := t.TempDir()
	primary, err := journal.Open(journal.Options{Dir: dir, Fsync: true, Now: fixedNow})
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range recs {
		if err := primary.WriteEffect(rec); err != nil {
			t.Fatal(err)
		}
		if err := primary.WriteSeal(rec.Key(), journal.SealSettled); err != nil {
			t.Fatal(err)
		}
	}
	_ = primary.Close()
	mirror, err := journal.Open(journal.Options{Dir: dir, Fsync: true, Adopter: true, Now: fixedNow})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mirror.Close() })
	if _, err := srv.RecoverAdoptedSettlementJournal(context.Background(), mirror, 0, time.Time{}); err != nil {
		t.Fatal(err)
	}
	for _, acct := range accounts {
		if rows, total := usageTokenTotals(t, dbPath, acct); rows != 1 || total != before[acct] {
			t.Fatalf("%s: usage rows %d total %d after the re-check, want the one row unchanged", acct, rows, total)
		}
	}
	res, err := mirror.ScanWith(journal.ScanOptions{Revalidate: true})
	if err != nil || res.RevalidateTotal != 0 || res.Quarantined != 0 {
		t.Fatalf("re-check left %d, quarantined %d, err %v; want verified and sealed", res.RevalidateTotal, res.Quarantined, err)
	}
}

// The operator route: each action needs its own confirm phrase, force and
// discard exclude each other, a refusal is a 409 with its code, and only a
// primary with both hooks serves it.
func TestAdminAdoptJournalRoute(t *testing.T) {
	var adopted, discarded atomic.Int32
	var forced atomic.Bool
	refuse, fail := atomic.Bool{}, atomic.Bool{}
	hooks := ReplicationFenceHooks{
		Role:            "primary",
		Generations:     func() map[string]string { return map[string]string{"gateway": "abcd1234/5"} },
		JournalAdoption: func() JournalAdoptionStatus { return JournalAdoptionStatus{State: JournalAdoptionBlocked} },
		AdoptJournal: func(_ context.Context, force bool) (JournalAdoptionStatus, error) {
			if fail.Load() {
				return JournalAdoptionStatus{}, errors.New("disk full")
			}
			adopted.Add(1)
			forced.Store(force)
			return JournalAdoptionStatus{State: JournalAdoptionPending}, nil
		},
		DiscardJournal: func(context.Context) (JournalAdoptionStatus, error) {
			if refuse.Load() {
				return JournalAdoptionStatus{}, &JournalAdoptionError{Code: "journal_adoption_not_blocked", Message: "x"}
			}
			discarded.Add(1)
			return JournalAdoptionStatus{State: JournalAdoptionNone}, nil
		},
	}
	h, srv := newReadinessHarness(t, func(cfg *config.Config) { cfg.Coordinator.OperatorKey = "op_secret" }, WithReplicationFence(hooks))
	call := func(body string) (int, string) {
		req := httptest.NewRequest(http.MethodPost, "/admin/replication/adopt-journal", bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer op_secret")
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		var out map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		e, _ := out["error"].(map[string]any)
		code, _ := e["code"].(string)
		return rr.Code, code
	}
	disc, force := `{"confirm":"`+DiscardJournalConfirmPhrase+`","discard":true}`, `{"confirm":"`+AdoptJournalForceConfirmPhrase+`","force":true}`
	for _, tc := range []struct{ body, code string }{
		{`{"confirm":"` + AdoptJournalForceConfirmPhrase + `"}`, "invalid_adopt_confirmation"},
		{`{"confirm":"` + DiscardJournalConfirmPhrase + `","force":true}`, "invalid_adopt_confirmation"},
		{`{"confirm":"` + AdoptJournalForceConfirmPhrase + `","discard":true}`, "invalid_adopt_confirmation"},
		{`{"confirm":"` + DiscardJournalConfirmPhrase + `","discard":true,"force":true}`, "invalid_json"},
	} {
		if status, code := call(tc.body); status != http.StatusBadRequest || code != tc.code {
			t.Fatalf("%s: %d %s, want 400 %s", tc.body, status, code, tc.code)
		}
	}
	if adopted.Load() != 0 || discarded.Load() != 0 {
		t.Fatal("a refused request reached a hook")
	}
	// POST only: any other method with a valid body reaches no hook.
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		for _, body := range []string{force, disc} {
			req := httptest.NewRequest(method, "/admin/replication/adopt-journal", bytes.NewBufferString(body))
			req.Header.Set("Authorization", "Bearer op_secret")
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, req)
			if rr.Code != http.StatusMethodNotAllowed || !strings.Contains(rr.Body.String(), "method_not_allowed") {
				t.Fatalf("%s %s: %d %s, want 405 method_not_allowed", method, body, rr.Code, rr.Body.String())
			}
		}
	}
	if adopted.Load() != 0 || discarded.Load() != 0 {
		t.Fatal("a non-POST request reached a hook")
	}
	// A fenced primary adopts and discards nothing.
	srv.SetReplicationFenced(true)
	for _, body := range []string{force, disc} {
		if status, code := call(body); status != http.StatusConflict || code != "replication_fenced" {
			t.Fatalf("fenced %s: %d %s, want 409 replication_fenced", body, status, code)
		}
	}
	srv.SetReplicationFenced(false)
	srv.replicationFence.demoted = true
	if status, code := call(force); status != http.StatusConflict || code != "replication_fenced" {
		t.Fatalf("demoted: %d %s", status, code)
	}
	srv.replicationFence.demoted = false
	if adopted.Load() != 0 || discarded.Load() != 0 {
		t.Fatal("a fenced request reached a hook")
	}
	if status, _ := call(force); status != http.StatusOK || adopted.Load() != 1 || !forced.Load() {
		t.Fatalf("forced adopt: %d, adopted %d forced %v", status, adopted.Load(), forced.Load())
	}
	fail.Store(true)
	if status, code := call(force); status != http.StatusInternalServerError || code != "adopt_journal_failed" {
		t.Fatalf("failing hook: %d %s, want 500 adopt_journal_failed", status, code)
	}
	fail.Store(false)
	if status, _ := call(disc); status != http.StatusOK || discarded.Load() != 1 || adopted.Load() != 1 {
		t.Fatalf("discard: %d, discarded %d adopted %d", status, discarded.Load(), adopted.Load())
	}
	refuse.Store(true)
	if status, code := call(disc); status != http.StatusConflict || code != "journal_adoption_not_blocked" {
		t.Fatalf("refused discard: %d %s, want 409 journal_adoption_not_blocked", status, code)
	}
	hooks.Role = "standby"
	h, _ = newReadinessHarness(t, func(cfg *config.Config) { cfg.Coordinator.OperatorKey = "op_secret" }, WithReplicationFence(hooks))
	if status, code := call(force); status != http.StatusConflict || code != "replication_not_primary" {
		t.Fatalf("on a standby: %d %s", status, code)
	}
	hooks.Role = "primary"
	hooks.DiscardJournal = nil
	h2, _ := newReadinessHarness(t, func(cfg *config.Config) { cfg.Coordinator.OperatorKey = "op_secret" }, WithReplicationFence(hooks))
	h = h2
	if status, code := call(force); status != http.StatusConflict || code != "journal_replication_off" {
		t.Fatalf("without the discard hook: %d %s", status, code)
	}
}

// A video create the coordinator refuses finally is sealed as refused: an
// adopting gateway has no hold to check, so it neither waits out the video
// grace over it (buyers can cause such refusals at will) nor re-sends it.
func TestAdoptedJournalSkipsRefusalSealedVideoAdmits(t *testing.T) {
	// A refusal that is not final seals nothing (the hold may exist).
	nf := newVideoRig(t)
	nf.admitFn = func(mediaBillingAdmitRequest, int) (int, any) {
		return http.StatusConflict, map[string]any{"error": map[string]string{"code": "media_hold_conflict"}}
	}
	if rec := nf.create(`{"model":"VID-ALIAS","prompt":"a wave","size":"1280X720"}`); rec.Code == http.StatusOK {
		t.Fatalf("conflicting create: %d", rec.Code)
	}
	if res, err := nf.jnl.ScanWith(journal.ScanOptions{Revalidate: true}); err != nil || len(res.Unsealed) != 1 || res.Seals != 0 {
		t.Fatalf("non-final refusal: unsealed %d seals %d err %v, want the admit unsealed", len(res.Unsealed), res.Seals, err)
	}
	vr := newVideoRig(t)
	vr.admitFn = func(mediaBillingAdmitRequest, int) (int, any) {
		return http.StatusPaymentRequired, map[string]any{"error": map[string]string{"code": "insufficient_balance"}}
	}
	if rec := vr.create(`{"model":"VID-ALIAS","prompt":"a wave","size":"1280X720"}`); rec.Code != http.StatusPaymentRequired {
		t.Fatalf("refused create: %d %s", rec.Code, rec.Body.String())
	}
	admits := len(vr.admits)
	if admits == 0 {
		t.Fatal("setup: the create never asked the coordinator")
	}
	dir := vr.jnl.Dir()
	if err := vr.jnl.Close(); err != nil {
		t.Fatal(err)
	}
	// On disk: the admit effect and its seal saying refused.
	var raw []byte
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if journal.ValidSegmentName(e.Name()) {
			b, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			raw = append(raw, b...)
		}
	}
	if !bytes.Contains(raw, []byte(`"effect":"media_admit"`)) || !bytes.Contains(raw, []byte(`"result":"refused"`)) {
		t.Fatalf("journal does not hold a refused media admit seal:\n%s", raw)
	}
	mirror, err := journal.Open(journal.Options{Dir: dir, Fsync: true, Adopter: true, Now: vr.now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mirror.Close() })
	res, err := mirror.ScanWith(journal.ScanOptions{Revalidate: true})
	if err != nil || res.RevalidateTotal != 0 || len(res.Unsealed) != 0 {
		t.Fatalf("revalidate %d unsealed %d err %v, want nothing left for an adoption", res.RevalidateTotal, len(res.Unsealed), err)
	}
	vr.advance(adoptedVideoAdmitGrace + time.Minute)
	if _, err := vr.srv.RecoverAdoptedSettlementJournal(context.Background(), mirror, 0, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if len(vr.admits) != admits {
		t.Fatalf("the adoption re-sent a refused admit (%d admits, had %d)", len(vr.admits), admits)
	}
}
