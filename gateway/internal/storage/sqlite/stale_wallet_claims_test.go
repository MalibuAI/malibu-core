package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStaleWalletClaimProbeUsesTheStateIndex(t *testing.T) {
	store := newTestStore(t)
	plan := explainPlan(t, store, staleWalletClaimProbeSQL, encodeTime(fixedTime()))
	if !strings.Contains(plan, "SEARCH r USING INDEX idx_wallet_replays_state (state=? AND updated_at<?)") {
		t.Fatalf("probe does not start from the replay state index: %s", plan)
	}
	for _, step := range strings.Split(plan, "; ") {
		if strings.HasPrefix(step, "SCAN") && step != "SCAN CONSTANT ROW" {
			t.Fatalf("probe scans a table: %s", plan)
		}
	}
}

// Neither refund statement reads a whole table: one starts from the active
// rows, the other from the stale claims.
func TestStaleWalletClaimRefundPlans(t *testing.T) {
	store := newTestStore(t)
	at := encodeTime(fixedTime())
	plan := explainPlan(t, store, refundStaleWalletClaimsSQL, at, at)
	if !strings.Contains(plan, "INDEX idx_wallet_reservations_active") {
		t.Fatalf("claim refund does not use the active index: %s", plan)
	}
	plan = explainPlan(t, store, refundStaleWalletClaimQuotaSQL, at, at, at)
	if !strings.Contains(plan, "(account_id=? AND request_id=?)") || !strings.Contains(plan, "idx_wallet_replays_state (state=? AND updated_at<?)") || strings.Contains(plan, "SCAN quota") {
		t.Fatalf("hold refund does not start from the stale claims: %s", plan)
	}
}

// Two accounts may use the same request ID: refunding one's stale claim leaves
// the other's fresh claim and its quota hold alone.
func TestStaleWalletClaimRefundKeepsOtherAccounts(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	createWalletSession(t, store, "acct_a", "ws_a", 100, 50)
	createWalletSession(t, store, "acct_b", "ws_b", 100, 50)
	for _, id := range []string{"a", "b"} {
		if _, err := store.AdmitWalletSessionInference(ctx, walletAdmission("acct_"+id, "ws_"+id, "req_same", 20)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE wallet_session_replays SET updated_at = ? WHERE session_id = 'ws_b'`, encodeTime(fixedTime().Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	if n, err := store.RefundStaleWalletSessionClaims(ctx, fixedTime().Add(time.Second), fixedTime().Add(2*time.Second)); err != nil || n != 1 {
		t.Fatalf("refunded=%d err=%v, want 1", n, err)
	}
	if a, b := quotaStatus(t, store, "acct_a", "req_same"), quotaStatus(t, store, "acct_b", "req_same"); a != "refunded" || b != "active" {
		t.Fatalf("quota holds: stale=%s fresh=%s, want refunded and active", a, b)
	}
}

// With no stale claim the pass takes no write lock, so another connection's
// open write transaction does not delay it.
func TestStaleWalletClaimPassWithoutClaimsTakesNoWriteLock(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "gateway.db")
	store, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	<-store.backfillDone // Open's backfill writes too
	createWalletSession(t, store, "acct_probe", "ws_probe", 100, 50)
	if _, err := store.AdmitWalletSessionInference(ctx, walletAdmission("acct_probe", "ws_probe", "req_probe", 20)); err != nil {
		t.Fatal(err)
	}

	other, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	conn, err := other.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout = 5000; BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}

	short, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	// The claim is not older than the cutoff yet.
	if n, err := store.RefundStaleWalletSessionClaims(short, fixedTime().Add(-time.Hour), fixedTime()); err != nil || n != 0 {
		t.Fatalf("empty pass under a held write lock: refunded=%d err=%v", n, err)
	}
	// A stale claim does need the write lock.
	blocked, cancelBlocked := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancelBlocked()
	if n, err := store.RefundStaleWalletSessionClaims(blocked, fixedTime().Add(time.Second), fixedTime().Add(2*time.Second)); err == nil {
		t.Fatalf("stale claim refunded %d under another connection's write lock", n)
	}
	if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if n, err := store.RefundStaleWalletSessionClaims(ctx, fixedTime().Add(time.Second), fixedTime().Add(2*time.Second)); err != nil || n != 1 {
		t.Fatalf("stale claim: refunded=%d err=%v, want 1", n, err)
	}
	if n, err := store.RefundStaleWalletSessionClaims(ctx, fixedTime().Add(time.Second), fixedTime().Add(3*time.Second)); err != nil || n != 0 {
		t.Fatalf("second pass: refunded=%d err=%v, want 0", n, err)
	}
}
