package sqlite

import (
	"context"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// More requests than one batch, in two sessions; another account's stay.
func TestEraseReplayIPsWalksEveryBatch(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	createWalletSession(t, store, "acct_gone", "ws_gone_1", 1000, 100)
	createWalletSession(t, store, "acct_kept", "ws_kept", 1000, 100)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := store.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO wallet_sessions SELECT 'ws_gone_2', account_id, wallet_namespace, wallet_fingerprint, status, expires_at, total_token_cap,
		per_request_token_cap, model_allowlist_json, x'02', bearer_key_id, verification_public_key, session_public_key, created_at,
		revoked_at, revoked_by, revoked_reason FROM wallet_sessions WHERE session_id = 'ws_gone_1'`)
	for session, n := range map[string]int{"ws_gone_1": 2500, "ws_gone_2": 1000, "ws_kept": 3} {
		exec(`WITH RECURSIVE i(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM i WHERE n < ?)
			INSERT INTO wallet_session_replays (session_id, request_id, method, canonical_route, semantic_headers_hash, raw_body_hash, metadata_client_ip, state, created_at, updated_at)
			SELECT ?, 'req_' || n, 'GET', '/v1/models', x'', x'', '192.0.2.1', 'metadata_only', 'x', 'x' FROM i`, n, session)
	}
	if err := store.eraseReplayIPs(ctx, "acct_gone"); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM wallet_session_replays WHERE metadata_client_ip != ''`).Scan(&left); err != nil || left != 3 {
		t.Fatalf("%d addresses left, want the 3 of the other account; err=%v", left, err)
	}
	if err := store.EraseDeletedAccount(ctx, "acct_kept", fixedTime()); err != storage.ErrNotFound {
		t.Fatalf("erasing an account that is not deleted: %v", err)
	}
}
