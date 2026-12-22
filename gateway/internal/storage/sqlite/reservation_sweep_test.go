package sqlite

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// TestReserveQuotaExpiresOnlyTheAdmittedAccountsHolds pins the scoped
// in-transaction sweep: admitting account B expires B's stale holds (so B's
// quota decision is the same as with a global sweep) and leaves account A's
// stale hold to the background sweep.
func TestReserveQuotaExpiresOnlyTheAdmittedAccountsHolds(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	createAccount(t, store, "acct_sweep_a")
	createAccount(t, store, "acct_sweep_b")
	created := fixedTime().Add(-25 * time.Hour)
	for _, account := range []string{"acct_sweep_a", "acct_sweep_b"} {
		if _, err := store.ReserveQuota(ctx, storage.ReservationRequest{
			AccountID: account, RequestID: "req_stale", WindowDate: "2026-05-29",
			RequestedTokens: 90, DailyQuota: 100, CreatedAt: created, ExpiresAt: created.Add(24 * time.Hour),
		}); err != nil {
			t.Fatalf("ReserveQuota stale fixture %s: %v", account, err)
		}
	}

	// B's stale 90-token hold must be expired inside this admission, or
	// 50 more tokens would not fit B's 100-token quota.
	decision, err := store.ReserveQuota(ctx, storage.ReservationRequest{
		AccountID: "acct_sweep_b", RequestID: "req_fresh", WindowDate: "2026-05-29",
		RequestedTokens: 50, DailyQuota: 100, CreatedAt: fixedTime(), ExpiresAt: fixedTime().Add(time.Hour),
	})
	if err != nil || !decision.Admitted {
		t.Fatalf("ReserveQuota B decision=%+v err=%v, want admitted after its stale hold expires", decision, err)
	}
	if decision.ReservedTokens != 50 || decision.RemainingTokens != 50 {
		t.Fatalf("ReserveQuota B reserved=%d remaining=%d, want 50/50", decision.ReservedTokens, decision.RemainingTokens)
	}
	if got := quotaStatus(t, store, "acct_sweep_b", "req_stale"); got != "expired" {
		t.Fatalf("B stale hold status=%q, want expired", got)
	}
	if got := quotaStatus(t, store, "acct_sweep_a", "req_stale"); got != "active" {
		t.Fatalf("A stale hold status=%q, want active until the background sweep", got)
	}

	reaped, err := store.ReapExpiredReservations(ctx, fixedTime())
	if err != nil || reaped != 1 {
		t.Fatalf("ReapExpiredReservations reaped=%d err=%v, want 1 (A's hold)", reaped, err)
	}
	if got := quotaStatus(t, store, "acct_sweep_a", "req_stale"); got != "expired" {
		t.Fatalf("A stale hold status=%q after background sweep, want expired", got)
	}
	// Nothing left to expire: the probe skips the write transaction.
	if reaped, err := store.ReapExpiredReservations(ctx, fixedTime()); err != nil || reaped != 0 {
		t.Fatalf("second ReapExpiredReservations reaped=%d err=%v, want 0", reaped, err)
	}
}

// TestWalletAdmissionRefundsOnlyTheAdmittedAccountsExpiredClaims pins the
// scoped wallet-session claim refund that runs inside wallet admission.
func TestWalletAdmissionRefundsOnlyTheAdmittedAccountsExpiredClaims(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	createWalletSession(t, store, "acct_wallet_scope_a", "ws_scope_a", 100, 50)
	createWalletSession(t, store, "acct_wallet_scope_b", "ws_scope_b", 100, 50)
	for _, ids := range [][2]string{{"acct_wallet_scope_a", "ws_scope_a"}, {"acct_wallet_scope_b", "ws_scope_b"}} {
		req := walletAdmission(ids[0], ids[1], "req_claim", 20)
		req.ExpiresAt = fixedTime().Add(time.Second)
		if _, err := store.AdmitWalletSessionInference(ctx, req); err != nil {
			t.Fatalf("AdmitWalletSessionInference %s: %v", ids[0], err)
		}
	}
	next := walletAdmission("acct_wallet_scope_b", "ws_scope_b", "req_next", 20)
	next.CreatedAt = fixedTime().Add(2 * time.Second)
	next.ExpiresAt = fixedTime().Add(time.Hour)
	if _, err := store.AdmitWalletSessionInference(ctx, next); err != nil {
		t.Fatalf("AdmitWalletSessionInference B next: %v", err)
	}
	assertWalletClaim(t, store, "acct_wallet_scope_b", "ws_scope_b", "refunded", "refunded", "refunded")
	assertWalletClaim(t, store, "acct_wallet_scope_a", "ws_scope_a", "active", "claimed", "active")

	if _, err := store.ReapExpiredReservations(ctx, fixedTime().Add(2*time.Second)); err != nil {
		t.Fatalf("ReapExpiredReservations: %v", err)
	}
	assertWalletClaim(t, store, "acct_wallet_scope_a", "ws_scope_a", "refunded", "refunded", "refunded")
}

func assertWalletClaim(t *testing.T, store *Store, accountID, sessionID, wantQuota, wantReplay, wantWallet string) {
	t.Helper()
	var quota, replay, wallet string
	if err := store.db.QueryRow(`
		SELECT qr.status, r.state, sr.status
		FROM quota_reservations qr
		JOIN wallet_session_replays r ON r.session_id = ? AND r.request_id = qr.request_id
		JOIN wallet_session_reservations sr ON sr.account_id = qr.account_id AND sr.request_id = qr.request_id
		WHERE qr.account_id = ? AND qr.request_id = 'req_claim'`, sessionID, accountID).Scan(&quota, &replay, &wallet); err != nil {
		t.Fatalf("claim state %s: %v", accountID, err)
	}
	if quota != wantQuota || replay != wantReplay || wallet != wantWallet {
		t.Fatalf("%s quota/replay/wallet=%s/%s/%s, want %s/%s/%s", accountID, quota, replay, wallet, wantQuota, wantReplay, wantWallet)
	}
}

func TestScopedReservationSweepRequiresAccount(t *testing.T) {
	store := newTestStore(t)
	if _, err := reapExpiredAccountReservationsTx(context.Background(), store.db, fixedTime(), ""); err == nil {
		t.Fatal("scoped sweep with an empty account id must fail, not sweep every account")
	}
}

// TestReservationSweepQueryPlansUseIndexes pins the planner's choices for
// the production statements on a fresh database (no sqlite_stat1): the
// expiry sweeps and the probe range over the active-row partial indexes,
// the retention walk over rowid ranges, and none scans quota_reservations;
// the demand prune ranges over created_at.
func TestReservationSweepQueryPlansUseIndexes(t *testing.T) {
	store := newTestStore(t)
	const at = "2026-05-29T00:00:00Z"
	for _, tc := range []struct {
		name  string
		query string
		args  []any
		want  string
	}{
		{"account expiry", reapExpiredQuotaHoldsAccountSQL, []any{at, at, "acct"}, "idx_quota_active_account_expires"},
		{"background expiry", reapExpiredQuotaHoldsGlobalSQL, []any{at, at}, "idx_quota_active_expires"},
		{"background probe", expiredActiveQuotaHoldExistsSQL, []any{at}, "idx_quota_active_expires"},
		{"account claim refund quota", refundExpiredWalletClaimQuotaAccountSQL, []any{at, at, "acct", at}, "idx_quota_active_account_expires"},
		{"terminal retention window", terminalQuotaRetentionWindowSQL, []any{0, 10}, "INTEGER PRIMARY KEY"},
		{"terminal retention delete", deleteTerminalQuotaReservationsWindowSQL, []any{0, 10, at}, "INTEGER PRIMARY KEY"},
		{"demand prune batch", pruneDemandEventsBatchSQL, []any{at, 10}, "idx_demand_created_model"},
	} {
		plan := explainPlan(t, store, tc.query, tc.args...)
		if !strings.Contains(plan, tc.want) {
			t.Errorf("%s plan %q does not use %s", tc.name, plan, tc.want)
		}
		if strings.Contains(plan, "SCAN quota_reservations") || strings.Contains(plan, "SCAN demand_events") {
			t.Errorf("%s plan %q scans the table", tc.name, plan)
		}
	}
}

// TestDeleteTerminalQuotaReservationsSkipsWalletMappedRows pins that a
// terminal row referenced by wallet_session_request_map (a foreign key
// without ON DELETE) does not fail the retention batch.
func TestDeleteTerminalQuotaReservationsSkipsWalletMappedRows(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	createWalletSession(t, store, "acct_wallet_retention", "ws_retention", 100, 50)
	req := walletAdmission("acct_wallet_retention", "ws_retention", "req_mapped", 20)
	req.ExpiresAt = fixedTime().Add(time.Second)
	if _, err := store.AdmitWalletSessionInference(ctx, req); err != nil {
		t.Fatalf("AdmitWalletSessionInference: %v", err)
	}
	createAccount(t, store, "acct_plain_retention")
	if _, err := store.ReserveQuota(ctx, storage.ReservationRequest{
		AccountID: "acct_plain_retention", RequestID: "req_plain", WindowDate: "2026-05-29",
		RequestedTokens: 1, DailyQuota: 100, CreatedAt: fixedTime(), ExpiresAt: fixedTime().Add(time.Second),
	}); err != nil {
		t.Fatalf("ReserveQuota: %v", err)
	}
	if _, err := store.ReapExpiredReservations(ctx, fixedTime().Add(2*time.Second)); err != nil {
		t.Fatalf("ReapExpiredReservations: %v", err)
	}
	var mapped int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM wallet_session_request_map WHERE request_id = 'req_mapped'`).Scan(&mapped); err != nil || mapped != 1 {
		t.Fatalf("wallet_session_request_map rows=%d err=%v, want 1 (fixture)", mapped, err)
	}
	deleted, err := store.DeleteTerminalQuotaReservations(ctx, fixedTime().Add(time.Hour))
	if err != nil {
		t.Fatalf("DeleteTerminalQuotaReservations: %v", err)
	}
	if deleted != 1 {
		t.Fatalf("deleted=%d, want 1 (the unmapped terminal row)", deleted)
	}
	if got := quotaStatus(t, store, "acct_wallet_retention", "req_mapped"); got != "refunded" {
		t.Fatalf("mapped row status=%q, want refunded and kept", got)
	}
}

// TestDeleteTerminalQuotaReservationsWalkIgnoresFutureCreatedAt pins that
// a row stamped far in the future (a clock that ran ahead) does not end
// the retention walk at its window: older terminal rows after it are
// still deleted.
func TestDeleteTerminalQuotaReservationsWalkIgnoresFutureCreatedAt(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	oldBatch := terminalReservationDeleteBatch
	terminalReservationDeleteBatch = 3
	t.Cleanup(func() { terminalReservationDeleteBatch = oldBatch })
	createAccount(t, store, "acct_future_walk")
	oldAt := fixedTime().Add(-8 * 24 * time.Hour)
	future := time.Now().UTC().Add(10 * 365 * 24 * time.Hour)
	reserve := func(requestID string, createdAt time.Time) {
		t.Helper()
		if _, err := store.ReserveQuota(ctx, storage.ReservationRequest{
			AccountID: "acct_future_walk", RequestID: requestID, WindowDate: "2026-05-21",
			RequestedTokens: 1, DailyQuota: 1000000, CreatedAt: createdAt, ExpiresAt: createdAt.Add(time.Hour),
		}); err != nil {
			t.Fatalf("ReserveQuota %s: %v", requestID, err)
		}
	}
	settle := func(requestID string) {
		t.Helper()
		if err := store.SettleReservation(ctx, storage.ReservationSettlement{
			AccountID: "acct_future_walk", RequestID: requestID,
			PromptTokens: 1, TotalTokens: 1, MaxTotalTokens: 1000,
			TokenSource: "provider_reported", Outcome: "ok", SettledAt: oldAt,
		}); err != nil {
			t.Fatalf("SettleReservation %s: %v", requestID, err)
		}
	}
	reserve("req_old_a", oldAt)
	settle("req_old_a")
	reserve("req_future", future) // stays active, window 1
	for _, id := range []string{"req_old_b", "req_old_c", "req_old_d", "req_old_e"} {
		reserve(id, oldAt)
		settle(id)
	}
	deleted, err := store.DeleteTerminalQuotaReservations(ctx, fixedTime().Add(-7*24*time.Hour))
	if err != nil {
		t.Fatalf("DeleteTerminalQuotaReservations: %v", err)
	}
	if deleted != 5 {
		t.Fatalf("deleted=%d, want all 5 old terminal rows despite the future-stamped row", deleted)
	}
	if got := quotaStatus(t, store, "acct_future_walk", "req_future"); got != "active" {
		t.Fatalf("future row status=%q, want active and kept", got)
	}
}

// TestDeleteTerminalQuotaReservationsWalkPrunesOutOfOrderOlderRows pins
// that an older terminal row inserted after newer rows (clock skew between
// processes, a backdated created_at) is still pruned while the walk is in
// windows that mix older and newer rows.
func TestDeleteTerminalQuotaReservationsWalkPrunesOutOfOrderOlderRows(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	oldBatch := terminalReservationDeleteBatch
	terminalReservationDeleteBatch = 3
	t.Cleanup(func() { terminalReservationDeleteBatch = oldBatch })
	createAccount(t, store, "acct_out_of_order")
	oldAt := fixedTime().Add(-8 * 24 * time.Hour)
	recentAt := fixedTime().Add(-time.Hour)
	add := func(requestID string, at time.Time) {
		t.Helper()
		if _, err := store.ReserveQuota(ctx, storage.ReservationRequest{
			AccountID: "acct_out_of_order", RequestID: requestID, WindowDate: "2026-05-21",
			RequestedTokens: 1, DailyQuota: 1000000, CreatedAt: at, ExpiresAt: at.Add(time.Hour),
		}); err != nil {
			t.Fatalf("ReserveQuota %s: %v", requestID, err)
		}
		if err := store.SettleReservation(ctx, storage.ReservationSettlement{
			AccountID: "acct_out_of_order", RequestID: requestID,
			PromptTokens: 1, TotalTokens: 1, MaxTotalTokens: 1000,
			TokenSource: "provider_reported", Outcome: "ok", SettledAt: at,
		}); err != nil {
			t.Fatalf("SettleReservation %s: %v", requestID, err)
		}
	}
	add("req_old_1", oldAt)
	add("req_recent_1", recentAt) // window 1 now holds a newer row
	add("req_old_2", oldAt)
	add("req_recent_2", recentAt)
	add("req_old_late", oldAt) // older row behind newer rows, window 2
	add("req_recent_3", recentAt)
	for i := 0; i < 3; i++ { // a whole window of newer rows ends the walk
		add(fmt.Sprintf("req_recent_tail_%d", i), recentAt)
	}
	deleted, err := store.DeleteTerminalQuotaReservations(ctx, fixedTime().Add(-7*24*time.Hour))
	if err != nil {
		t.Fatalf("DeleteTerminalQuotaReservations: %v", err)
	}
	if deleted != 3 {
		t.Fatalf("deleted=%d, want the 3 older rows including the out-of-order one", deleted)
	}
	var remaining int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM quota_reservations WHERE account_id = 'acct_out_of_order'`).Scan(&remaining); err != nil || remaining != 6 {
		t.Fatalf("remaining=%d err=%v, want the 6 newer rows", remaining, err)
	}
}

func explainPlan(t *testing.T, store *Store, query string, args ...any) string {
	t.Helper()
	rows, err := store.db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(plan, "; ")
}

func quotaStatus(t *testing.T, store *Store, accountID, requestID string) string {
	t.Helper()
	var status string
	if err := store.db.QueryRow(`SELECT status FROM quota_reservations WHERE account_id = ? AND request_id = ?`,
		accountID, requestID).Scan(&status); err != nil {
		t.Fatalf("read quota status %s/%s: %v", accountID, requestID, err)
	}
	return status
}
