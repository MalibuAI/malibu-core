package router

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

const staleAgeOutGrace = 24 * time.Hour

// staleAgeOutNow is well past every fixture hold's expiry plus the grace.
func staleAgeOutNow() time.Time { return fixedNow().Add(72 * time.Hour) }

func seedStaleAgeOutHold(t *testing.T, store *sqlite.Store, accountID, requestID, reviewReason, funding string, withCandidate bool) {
	t.Helper()
	ctx := context.Background()
	createdAt := fixedNow().Add(-time.Hour)
	if _, err := store.ReserveQuota(ctx, storage.ReservationRequest{
		AccountID: accountID, RequestID: requestID, WindowDate: createdAt.UTC().Format("2006-01-02"), RequestedTokens: 20,
		DailyQuota: 1_000_000, CreatedAt: createdAt, ExpiresAt: fixedNow(), FundingSource: funding,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkReservationSettlementHold(ctx, accountID, requestID); err != nil {
		t.Fatal(err)
	}
	if withCandidate {
		seedBoundSettlementCandidate(t, store, accountID, requestID, "internal_"+requestID, createdAt, 20, "")
	}
	reservation := storage.ActiveReservation{AccountID: accountID, RequestID: requestID, CreatedAt: createdAt}
	if err := store.MarkSettlementReconcileAttempt(ctx, reservation); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkSettlementHoldOperatorReview(ctx, reservation, reviewReason, fixedNow()); err != nil {
		t.Fatal(err)
	}
}

func staleAgeOutStatus(t *testing.T, dbPath, accountID, requestID string) string {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var status string
	if err := db.QueryRow(`SELECT status FROM quota_reservations WHERE account_id = ? AND request_id = ?`, accountID, requestID).Scan(&status); err != nil {
		t.Fatalf("status %s: %v", requestID, err)
	}
	return status
}

func execStaleAgeOutSQL(t *testing.T, dbPath, stmt string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(stmt, args...); err != nil {
		t.Fatal(err)
	}
}

func TestAgeOutStaleSettlementHoldsRequiresFreshAuthoritativeNotFound(t *testing.T) {
	var mu sync.Mutex
	asked := map[string]string{}
	coordinator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestID := r.URL.Query().Get("request_id")
		mu.Lock()
		asked[requestID] = r.URL.Query().Get("required_internal_request_id")
		mu.Unlock()
		switch requestID {
		case "req_not_found":
			writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", coordinatorFinalityNotFoundMessage)
		case "req_found":
			body := drainFinality(requestID, "verified", "valid", true, 3, 2)
			body["required_internal_request_id"] = "internal_" + requestID
			writeJSON(w, http.StatusOK, body)
		case "req_generic_404":
			http.NotFound(w, r)
		default:
			writeError(w, http.StatusInternalServerError, "api_error", "internal_error", "unavailable")
		}
	}))
	defer coordinator.Close()
	_, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.OperatorURL = coordinator.URL
	})
	server := New(cfg, store, fakeOAuth{}, WithNow(staleAgeOutNow), WithHTTPClient(coordinator.Client()))
	const account = "acct_stale_age_out"
	for _, id := range []string{"req_not_found", "req_found", "req_generic_404", "req_lookup_error"} {
		seedStaleAgeOutHold(t, store, account, id, "coordinator_finality_not_found", "", true)
	}
	// Not listed at all: other review reasons, allowance funding.
	seedStaleAgeOutHold(t, store, account, "req_missing_candidate", "missing_fallback_candidate", "", true)
	seedStaleAgeOutHold(t, store, account, "req_missing_binding", "missing_internal_request_binding", "", true)
	seedStaleAgeOutHold(t, store, account, "req_allowance", "coordinator_finality_not_found", storage.FundingSourceAllowance, true)
	// Relay-blind holds: their own settlement recovery owns them.
	seedStaleAgeOutHold(t, store, account, "req_relay_blind_id", "coordinator_finality_not_found", "", true)
	execStaleAgeOutSQL(t, dbPath, `UPDATE quota_reservations SET relay_blind_internal_request_id = 'rb_internal' WHERE request_id = 'req_relay_blind_id'`)
	seedStaleAgeOutHold(t, store, account, "req_relay_blind_meta", "coordinator_finality_not_found", "", true)
	execStaleAgeOutSQL(t, dbPath, `UPDATE quota_reservations SET relay_blind_envelope_digest = 'digest' WHERE request_id = 'req_relay_blind_meta'`)
	// Listed, but with no bound internal request id: never asked, skipped.
	seedStaleAgeOutHold(t, store, account, "req_unbound", "coordinator_finality_not_found", "", false)

	summary, err := server.AgeOutStaleSettlementHolds(context.Background(), staleAgeOutGrace, storage.StaleSettlementHoldCursor{}, 100)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Scanned != 5 || summary.Checked != 5 || summary.AgedOut != 1 || summary.Skipped != 3 || summary.Errors != 1 || summary.Conflict != 0 || summary.Stopped != "" {
		t.Fatalf("summary=%+v", summary)
	}
	want := map[string]string{
		"req_not_found":         "stale_held",
		"req_found":             "active",
		"req_generic_404":       "active",
		"req_lookup_error":      "active",
		"req_missing_candidate": "active",
		"req_missing_binding":   "active",
		"req_allowance":         "active",
		"req_relay_blind_id":    "active",
		"req_relay_blind_meta":  "active",
		"req_unbound":           "active",
	}
	for id, status := range want {
		if got := staleAgeOutStatus(t, dbPath, account, id); got != status {
			t.Errorf("%s=%s want %s", id, got, status)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if asked["req_not_found"] != "internal_req_not_found" {
		t.Fatalf("lookup not bound to the candidate's internal id: %q", asked["req_not_found"])
	}
	for _, id := range []string{"req_missing_candidate", "req_missing_binding", "req_allowance", "req_relay_blind_id", "req_relay_blind_meta", "req_unbound"} {
		if _, ok := asked[id]; ok {
			t.Fatalf("coordinator asked about ineligible hold %s", id)
		}
	}
}

// The coordinator handler settles the hold while it answers, so the settle
// commits between the listing and the age-out CAS.
func TestAgeOutStaleSettlementHoldsLosesToConcurrentSettle(t *testing.T) {
	var store *sqlite.Store
	const account = "acct_stale_race"
	createdAt := fixedNow().Add(-time.Hour)
	coordinator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := store.SettleReservation(r.Context(), storage.ReservationSettlement{
			ExpectedReservationCreatedAt: createdAt, AccountID: account, RequestID: "req_race",
			PromptTokens: 2, CompletionTokens: 3, MaxTotalTokens: 20,
			TokenSource: "provider_reported", Outcome: "spec022_verified", SettledAt: staleAgeOutNow(),
		}); err != nil {
			t.Errorf("concurrent settle: %v", err)
		}
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", coordinatorFinalityNotFoundMessage)
	}))
	defer coordinator.Close()
	_, s, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.OperatorURL = coordinator.URL
	})
	store = s
	server := New(cfg, store, fakeOAuth{}, WithNow(staleAgeOutNow), WithHTTPClient(coordinator.Client()))
	seedStaleAgeOutHold(t, store, account, "req_race", "coordinator_finality_not_found", "", true)

	summary, err := server.AgeOutStaleSettlementHolds(context.Background(), staleAgeOutGrace, storage.StaleSettlementHoldCursor{}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Scanned != 1 || summary.AgedOut != 0 || summary.Conflict != 1 {
		t.Fatalf("summary=%+v want the settle to win", summary)
	}
	state := gatewaySettlementSnapshot(t, dbPath, account)
	if state.settledRows != 1 || state.usageRows != 1 {
		t.Fatalf("state=%+v want the settle's row and usage event", state)
	}
}

// newStaleAgeOutServer seeds one eligible hold per id and serves the
// coordinator with handler.
func newStaleAgeOutServer(t *testing.T, ids []string, handler http.HandlerFunc) (*Server, string) {
	t.Helper()
	coordinator := httptest.NewServer(handler)
	t.Cleanup(coordinator.Close)
	_, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.OperatorURL = coordinator.URL
	})
	server := New(cfg, store, fakeOAuth{}, WithNow(staleAgeOutNow), WithHTTPClient(coordinator.Client()))
	for _, id := range ids {
		seedStaleAgeOutHold(t, store, "acct_stale_pass", id, "coordinator_finality_not_found", "", true)
	}
	return server, dbPath
}

func TestAgeOutStaleSettlementHoldsStopsAfterConsecutiveLookupErrors(t *testing.T) {
	var mu sync.Mutex
	var asked []string
	server, _ := newStaleAgeOutServer(t, []string{"req_a", "req_b", "req_c", "req_d", "req_e"}, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		asked = append(asked, r.URL.Query().Get("request_id"))
		mu.Unlock()
		writeError(w, http.StatusInternalServerError, "api_error", "internal_error", "unavailable")
	})
	summary, err := server.AgeOutStaleSettlementHolds(context.Background(), staleAgeOutGrace, storage.StaleSettlementHoldCursor{}, 100)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Scanned != 5 || summary.Checked != 3 || summary.Errors != 3 || summary.Skipped != 0 || summary.Stopped != "coordinator_errors" {
		t.Fatalf("summary=%+v", summary)
	}
	// The next pass resumes after the last hold reached.
	summary, err = server.AgeOutStaleSettlementHolds(context.Background(), staleAgeOutGrace, summary.Next, 100)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Scanned != 2 || summary.Checked != 2 || summary.Errors != 2 {
		t.Fatalf("second pass summary=%+v", summary)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(asked) != 5 {
		t.Fatalf("asked=%v want each hold once", asked)
	}
}

func TestAgeOutStaleSettlementHoldsPassDeadline(t *testing.T) {
	prev := staleHoldAgeOutPassTimeout
	staleHoldAgeOutPassTimeout = 200 * time.Millisecond
	t.Cleanup(func() { staleHoldAgeOutPassTimeout = prev })
	release := make(chan struct{})
	server, dbPath := newStaleAgeOutServer(t, []string{"req_a", "req_b"}, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-time.After(2 * time.Second):
		}
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", coordinatorFinalityNotFoundMessage)
	})
	defer close(release)
	summary, err := server.AgeOutStaleSettlementHolds(context.Background(), staleAgeOutGrace, storage.StaleSettlementHoldCursor{}, 100)
	if err != nil {
		t.Fatal(err)
	}
	if summary.Checked != 1 || summary.Errors != 1 || summary.AgedOut != 0 || summary.Stopped != "deadline" {
		t.Fatalf("summary=%+v", summary)
	}
	for _, id := range []string{"req_a", "req_b"} {
		if got := staleAgeOutStatus(t, dbPath, "acct_stale_pass", id); got != "active" {
			t.Fatalf("%s=%s want active", id, got)
		}
	}
}

// A backlog of holds the coordinator still answers for cannot starve the
// rest: each pass resumes after the previous one, and wraps at the end.
func TestAgeOutStaleSettlementHoldsRotatesPastSkippedHolds(t *testing.T) {
	var mu sync.Mutex
	var asked []string
	server, dbPath := newStaleAgeOutServer(t, []string{"req_a", "req_b", "req_c"}, func(w http.ResponseWriter, r *http.Request) {
		requestID := r.URL.Query().Get("request_id")
		mu.Lock()
		asked = append(asked, requestID)
		mu.Unlock()
		if requestID == "req_c" {
			writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", coordinatorFinalityNotFoundMessage)
			return
		}
		body := drainFinality(requestID, "verified", "valid", true, 3, 2)
		body["required_internal_request_id"] = "internal_" + requestID
		writeJSON(w, http.StatusOK, body)
	})
	var cursor storage.StaleSettlementHoldCursor
	for pass, want := range []StaleSettlementHoldAgeOutSummary{
		{Scanned: 2, Checked: 2, Skipped: 2},
		{Scanned: 1, Checked: 1, AgedOut: 1},
		{Scanned: 2, Checked: 2, Skipped: 2},
	} {
		got, err := server.AgeOutStaleSettlementHolds(context.Background(), staleAgeOutGrace, cursor, 2)
		if err != nil {
			t.Fatal(err)
		}
		cursor = got.Next
		got.Next = storage.StaleSettlementHoldCursor{}
		if got != want {
			t.Fatalf("pass %d summary=%+v want %+v", pass, got, want)
		}
		if pass == 1 && !cursor.IsZero() {
			t.Fatalf("cursor did not wrap after the end of the list: %+v", cursor)
		}
	}
	if got := staleAgeOutStatus(t, dbPath, "acct_stale_pass", "req_c"); got != "stale_held" {
		t.Fatalf("req_c=%s want stale_held", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if strings.Join(asked, ",") != "req_a,req_b,req_c,req_a,req_b" {
		t.Fatalf("asked=%v", asked)
	}
}
