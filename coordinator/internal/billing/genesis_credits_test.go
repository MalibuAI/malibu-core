package billing

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	_ "modernc.org/sqlite"
)

func setupRealGenesisBillingDB(t *testing.T) (*sql.DB, *sql.DB) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "real_genesis.db")
	reqStore, err := requestlog.OpenStore(dbPath)
	if err != nil {
		t.Fatalf("open requestlog store: %v", err)
	}
	t.Cleanup(func() { _ = reqStore.Close() })

	if _, err := NewStore(reqStore.DB()); err != nil {
		t.Fatalf("init billing store: %v", err)
	}

	// Auth & payout address tables live in the same coordinator SQLite DB.
	extra := []string{
		`CREATE TABLE IF NOT EXISTS provider_ownership (provider_id TEXT PRIMARY KEY, github_user_id INTEGER NOT NULL, claimed_at TEXT NOT NULL);`,
		`CREATE TABLE IF NOT EXISTS provider_payout_addresses (provider_id TEXT NOT NULL, chain TEXT NOT NULL, address TEXT NOT NULL, UNIQUE(provider_id, chain));`,
		`CREATE TABLE IF NOT EXISTS referral_issuers (issuer_id TEXT PRIMARY KEY, code_type TEXT NOT NULL, provider_id TEXT, revoked_at TEXT);`,
		`CREATE TABLE IF NOT EXISTS referral_redemptions (campaign TEXT NOT NULL, provider_id TEXT NOT NULL, issuer_id TEXT NOT NULL, PRIMARY KEY(campaign, provider_id));`,
	}
	for _, stmt := range extra {
		if _, err := reqStore.DB().Exec(stmt); err != nil {
			t.Fatalf("extra schema: %v", err)
		}
	}

	readStore, err := requestlog.OpenStoreReadOnly(dbPath)
	if err != nil {
		t.Fatalf("open read-only store: %v", err)
	}
	t.Cleanup(func() { _ = readStore.Close() })
	return readStore.DB(), reqStore.DB()
}

func TestQueryGenesisPaidCredits_RealSchemaNullTokensAndAntiSpoof(t *testing.T) {
	readDB, writeDB := setupRealGenesisBillingDB(t)
	ctx := context.Background()
	seasonStart := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)

	// Seed real schema rows:
	// 1. Mid-stream disconnect paid row with NULL prompt_tokens & NULL completion_tokens
	//    and estimated_completion_tokens = 420 -> MUST NOT error and MUST count 420 tokens.
	// 2. Cross-account routed_billing_charges spoof:
	//    Account C pays routed call with request_id='req-spoof-k';
	//    Account B sends FREE request with external_request_id='req-spoof-k' -> MUST earn 0!
	// 3. Referral-cluster self-dealing:
	//    Buyer acct_cluster has github_user_id=500 owning prov_owner;
	//    prov_owner referred prov_referred -> serving acct_cluster on prov_referred MUST earn 0!
	_, err := writeDB.Exec(`
INSERT INTO provider_ownership (provider_id, github_user_id, claimed_at) VALUES
  ('prov_owner', 500, '2026-12-01T00:00:00Z');
INSERT INTO referral_issuers (issuer_id, code_type, provider_id) VALUES
  ('iss-owner', 'P', 'prov_owner');
INSERT INTO referral_redemptions (campaign, provider_id, issuer_id) VALUES
  ('s1', 'prov_referred', 'iss-owner');
INSERT INTO allowance_refresh_runs (day, budget_credits, credits_per_malibu, per_account_cap_credits, stake_source, total_stake_units, total_raw_credits, total_granted_credits, scale_ppm, account_count, created_at_utc) VALUES
  ('2026-12-07', 1000000, 1000, 250000, 'test', 1000, 1000, 1000, 1000000, 1, '2026-12-07T00:00:00Z');
INSERT INTO allowance_grants (account_id, day, github_user_id, stake_units, raw_credits, granted_credits, created_at_utc) VALUES
  ('acct_cluster', '2026-12-07', 500, 1000, 1000, 1000, '2026-12-07T00:00:00Z');

INSERT INTO request_log (ts_utc, request_id, attempt_n, external_request_id, account_id, model, latency_ms, routing_ms, status, stream) VALUES
  ('2026-12-07T10:00:00Z', 'req-null-tok', 0, 'ext-null-tok', 'acct_buyer_ok', 'qwen3-32b', 100, 5, 200, 1),
  ('2026-12-07T10:00:10Z', 'req-inflated-tok', 0, 'ext-inflated-tok', 'acct_buyer_ok', 'qwen3-32b', 100, 5, 200, 0),
  ('2026-12-07T10:01:00Z', 'req-free-b', 0, 'req-spoof-k', 'acct_free_b', 'qwen3-32b', 100, 5, 200, 0),
  ('2026-12-07T10:02:00Z', 'req-cluster', 0, 'ext-cluster', 'acct_cluster', 'qwen3-32b', 100, 5, 200, 0);

INSERT INTO prepaid_holds (account_id, request_id, model, bound_credits, after_credit_id, status, open_attempts, charged_credits, created_at_utc, process_epoch) VALUES
  ('acct_buyer_ok', 'ext-null-tok', 'qwen3-32b', 500000, 0, 'charged', 0, 200000, '2026-12-07T10:00:00Z', 'ep1'),
  ('acct_buyer_ok', 'ext-inflated-tok', 'qwen3-32b', 500000, 0, 'charged', 0, 30, '2026-12-07T10:00:10Z', 'ep1'),
  ('acct_cluster', 'ext-cluster', 'qwen3-32b', 500000, 0, 'charged', 0, 200000, '2026-12-07T10:02:00Z', 'ep1');

INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day, prompt_tokens, completion_tokens, cached_prompt_tokens, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm, provider_share_bps, gross_credits, provider_credits, operator_credits, settle_reason, charged_at) VALUES
  ('hold-c', 'req-spoof-k', 'acct_paid_c', 'qwen3-32b', 'qwen3-32b', 'prepaid', '2026-12-07', 10, 10, 0, 100, 100, 1000000, 0, 100, 0, 100, 'completed', '2026-12-07T10:00:30Z');

INSERT INTO ledger_request_credits (request_id, attempt_n, provider_id, ts_utc, model, status, stream, prompt_tokens, charged_prompt_tokens, completion_tokens, estimated_completion_tokens, usage_source, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm, gross_credits, provider_share_bps, provider_credits, fault_flag, quarantined, settlement_policy_mode, created_at_utc) VALUES
  ('req-null-tok', 0, 'prov_good', '2026-12-07T10:00:00Z', 'qwen3-32b', 200, 1, NULL, NULL, NULL, 420, 'byte_estimated', 1000, 2000, 1000000, 250000, 8000, 200000, 'none', 0, 'legacy', '2026-12-07T10:00:01Z'),
  ('req-inflated-tok', 0, 'prov_capped', '2026-12-07T10:00:10Z', 'qwen3-32b', 200, 0, 5000, 100, 1000000, 20, 'provider_reported', 1000, 2000, 1000000, 30, 8000, 24, 'none', 0, 'legacy', '2026-12-07T10:00:11Z'),
  ('req-free-b', 0, 'prov_attacker', '2026-12-07T10:01:00Z', 'qwen3-32b', 200, 0, 1000, 1000, 1000, NULL, 'provider_reported', 1000, 2000, 1000000, 250000, 8000, 200000, 'none', 0, 'legacy', '2026-12-07T10:01:01Z'),
  ('req-cluster', 0, 'prov_referred', '2026-12-07T10:02:00Z', 'qwen3-32b', 200, 0, 1000, 1000, 1000, NULL, 'provider_reported', 1000, 2000, 1000000, 250000, 8000, 200000, 'none', 0, 'legacy', '2026-12-07T10:02:01Z');
`)
	if err != nil {
		t.Fatalf("seed real schema: %v", err)
	}

	rows, err := QueryGenesisPaidCredits(ctx, readDB, seasonStart)
	if err != nil {
		t.Fatalf("QueryGenesisPaidCredits failed on NULL tokens: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("got %d rows (%+v), want 2 (prov_good + prov_capped; spoofed routed charge & referral cluster must be excluded)", len(rows), rows)
	}
	byProv := map[string]GenesisPaidCreditRow{}
	for _, r := range rows {
		byProv[r.ProviderID] = r
	}
	if r := byProv["prov_good"]; r.PromptTokens != 0 || r.CompletionTokens != 420 || r.ProviderCredits != 200000 {
		t.Fatalf("unexpected prov_good row: %+v", r)
	}
	if r := byProv["prov_capped"]; r.PromptTokens != 100 || r.CompletionTokens != 20 || r.ProviderCredits != 24 {
		t.Fatalf("expected billed tokens (prompt=100, completion=20), got %+v", r)
	}

	// Cancelled context must return error, never a truncated/empty success slice.
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := QueryGenesisPaidCredits(cancelledCtx, readDB, seasonStart); err == nil {
		t.Fatal("expected cancelled context to return error")
	}
}

func TestQueryGenesisPaidCredits_FailsClosedWhenSelfDealTablesMissing(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "missing_selfdeal.db")
	reqStore, err := requestlog.OpenStore(dbPath)
	if err != nil {
		t.Fatalf("open requestlog: %v", err)
	}
	t.Cleanup(func() { _ = reqStore.Close() })
	if _, err := NewStore(reqStore.DB()); err != nil {
		t.Fatalf("init billing: %v", err)
	}
	// Do NOT create provider_ownership / provider_payout_addresses / referral tables.
	rows, err := QueryGenesisPaidCredits(context.Background(), reqStore.DB(), time.Time{})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("expected 0 rows (fail closed when self-deal tables missing), got %d", len(rows))
	}
}

func TestQueryGenesisPaidCredits_PrepaidWalletCrossProviderOwnerAndClusterBlocked(t *testing.T) {
	readDB, writeDB := setupRealGenesisBillingDB(t)
	ctx := context.Background()
	seasonStart := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)

	// Prepaid-only buyer accounts (NO allowance_grants / GitHub link):
	// 1. acct_payer_owner deposits from prov_a's payout wallet (0xaaa...);
	//    prov_a and prov_b share github_user_id=700 -> traffic to prov_b MUST earn 0!
	// 2. acct_payer_ref deposits from prov_unowned_ref's payout wallet (0xbbb...);
	//    prov_unowned_ref has NO provider_ownership row, but referred prov_ref_target -> traffic to prov_ref_target MUST earn 0!
	// 3. acct_legit deposits from unrelated wallet (0xccc...) -> traffic to prov_b MUST count!
	_, err := writeDB.Exec(`
INSERT INTO provider_ownership (provider_id, github_user_id, claimed_at) VALUES
  ('prov_a', 700, '2026-12-01T00:00:00Z'),
  ('prov_b', 700, '2026-12-01T00:00:00Z');
INSERT INTO provider_payout_addresses (provider_id, chain, address) VALUES
  ('prov_a', 'base-mainnet', '0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'),
  ('prov_b', 'base-mainnet', '0xdddddddddddddddddddddddddddddddddddddddd'),
  ('prov_unowned_ref', 'base-mainnet', '0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb');
INSERT INTO referral_issuers (issuer_id, code_type, provider_id) VALUES
  ('iss-unowned', 'P', 'prov_unowned_ref');
INSERT INTO referral_redemptions (campaign, provider_id, issuer_id) VALUES
  ('s1', 'prov_ref_target', 'iss-unowned');

INSERT INTO prepaid_payments (payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before, status, created_at_utc) VALUES
  ('0xAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA', 'n1', 'acct_payer_owner', '0x0000000000000000000000000000000000000001', 1000000, 1, 9999999999, 'credited', '2026-12-07T09:00:00Z'),
  ('0xBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB', 'n2', 'acct_payer_ref',   '0x0000000000000000000000000000000000000001', 1000000, 1, 9999999999, 'credited', '2026-12-07T09:00:00Z'),
  ('0xCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCCC', 'n3', 'acct_legit',       '0x0000000000000000000000000000000000000001', 1000000, 1, 9999999999, 'credited', '2026-12-07T09:00:00Z');

INSERT INTO request_log (ts_utc, request_id, attempt_n, external_request_id, account_id, model, latency_ms, routing_ms, status, stream) VALUES
  ('2026-12-07T10:00:00Z', 'req-w-owner', 0, 'ext-w-owner', 'acct_payer_owner', 'qwen3-32b', 100, 5, 200, 0),
  ('2026-12-07T10:01:00Z', 'req-w-ref',   0, 'ext-w-ref',   'acct_payer_ref',   'qwen3-32b', 100, 5, 200, 0),
  ('2026-12-07T10:02:00Z', 'req-w-legit', 0, 'ext-w-legit', 'acct_legit',       'qwen3-32b', 100, 5, 200, 0);

INSERT INTO prepaid_holds (account_id, request_id, model, bound_credits, after_credit_id, status, open_attempts, charged_credits, created_at_utc, process_epoch) VALUES
  ('acct_payer_owner', 'ext-w-owner', 'qwen3-32b', 500000, 0, 'charged', 0, 200000, '2026-12-07T10:00:00Z', 'ep1'),
  ('acct_payer_ref',   'ext-w-ref',   'qwen3-32b', 500000, 0, 'charged', 0, 200000, '2026-12-07T10:01:00Z', 'ep1'),
  ('acct_legit',       'ext-w-legit', 'qwen3-32b', 500000, 0, 'charged', 0, 200000, '2026-12-07T10:02:00Z', 'ep1');

INSERT INTO ledger_request_credits (request_id, attempt_n, provider_id, ts_utc, model, status, stream, prompt_tokens, charged_prompt_tokens, completion_tokens, estimated_completion_tokens, usage_source, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm, gross_credits, provider_share_bps, provider_credits, fault_flag, quarantined, settlement_policy_mode, created_at_utc) VALUES
  ('req-w-owner', 0, 'prov_b',          '2026-12-07T10:00:00Z', 'qwen3-32b', 200, 0, 500, 500, 500, NULL, 'provider_reported', 1000, 2000, 1000000, 250000, 8000, 200000, 'none', 0, 'legacy', '2026-12-07T10:00:01Z'),
  ('req-w-ref',   0, 'prov_ref_target', '2026-12-07T10:01:00Z', 'qwen3-32b', 200, 0, 500, 500, 500, NULL, 'provider_reported', 1000, 2000, 1000000, 250000, 8000, 200000, 'none', 0, 'legacy', '2026-12-07T10:01:01Z'),
  ('req-w-legit', 0, 'prov_b',          '2026-12-07T10:02:00Z', 'qwen3-32b', 200, 0, 500, 500, 500, NULL, 'provider_reported', 1000, 2000, 1000000, 250000, 8000, 200000, 'none', 0, 'legacy', '2026-12-07T10:02:01Z');
`)
	if err != nil {
		t.Fatalf("seed wallet cluster test: %v", err)
	}

	rows, err := QueryGenesisPaidCredits(ctx, readDB, seasonStart)
	if err != nil {
		t.Fatalf("QueryGenesisPaidCredits: %v", err)
	}
	if len(rows) != 1 || rows[0].ProviderID != "prov_b" || rows[0].TSUTC != "2026-12-07T10:02:00Z" {
		t.Fatalf("expected only acct_legit row for prov_b, got %+v", rows)
	}
}

func TestQueryGenesisPaidCreditsCache_ChunkedBootstrapAndHotTail(t *testing.T) {
	readDB, writeDB := setupRealGenesisBillingDB(t)
	ctx := context.Background()
	seasonStart := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	_, err := writeDB.Exec(`
INSERT INTO provider_ownership (provider_id, github_user_id, claimed_at) VALUES
  ('prov_1', 101, '2026-12-01T00:00:00Z'),
  ('prov_2', 102, '2026-12-01T00:00:00Z');
INSERT INTO request_log (ts_utc, request_id, attempt_n, external_request_id, account_id, model, latency_ms, routing_ms, status, stream) VALUES
  ('2026-12-14T10:00:00Z', 'req-h1', 0, 'ext-h1', 'acct_buyer_1', 'qwen3-32b', 100, 5, 200, 0),
  ('2026-12-14T11:00:00Z', 'req-h2', 0, 'ext-h2', 'acct_buyer_1', 'qwen3-32b', 100, 5, 200, 0),
  ('2026-12-14T12:00:00Z', 'req-h3', 0, 'ext-h3', 'acct_buyer_2', 'qwen3-32b', 100, 5, 200, 0),
  ('2026-12-15T11:50:00Z', 'req-t1', 0, 'ext-t1', 'acct_buyer_2', 'qwen3-32b', 100, 5, 200, 0);
INSERT INTO prepaid_holds (account_id, request_id, model, bound_credits, after_credit_id, status, open_attempts, charged_credits, created_at_utc, process_epoch) VALUES
  ('acct_buyer_1', 'ext-h1', 'qwen3-32b', 1000, 0, 'charged', 0, 500, '2026-12-14T10:00:00Z', 'ep1'),
  ('acct_buyer_1', 'ext-h2', 'qwen3-32b', 1000, 0, 'charged', 0, 500, '2026-12-14T11:00:00Z', 'ep1'),
  ('acct_buyer_2', 'ext-h3', 'qwen3-32b', 1000, 0, 'charged', 0, 500, '2026-12-14T12:00:00Z', 'ep1'),
  ('acct_buyer_2', 'ext-t1', 'qwen3-32b', 1000, 0, 'charged', 0, 500, '2026-12-15T11:50:00Z', 'ep1');
INSERT INTO ledger_request_credits (request_id, attempt_n, provider_id, ts_utc, model, status, stream, prompt_tokens, charged_prompt_tokens, completion_tokens, usage_source, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm, gross_credits, provider_share_bps, provider_credits, fault_flag, quarantined, settlement_policy_mode, created_at_utc) VALUES
  ('req-h1', 0, 'prov_1', '2026-12-14T10:00:00Z', 'qwen3-32b', 200, 0, 100, 100, 50, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 400, 'none', 0, 'legacy', '2026-12-14T10:00:01Z'),
  ('req-h2', 0, 'prov_1', '2026-12-14T11:00:00Z', 'qwen3-32b', 200, 0, 200, 200, 60, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 410, 'none', 0, 'legacy', '2026-12-14T11:00:01Z'),
  ('req-h3', 0, 'prov_2', '2026-12-14T12:00:00Z', 'qwen3-32b', 200, 0, 300, 300, 70, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 420, 'none', 0, 'legacy', '2026-12-14T12:00:01Z'),
  ('req-t1', 0, 'prov_2', '2026-12-15T11:50:00Z', 'qwen3-32b', 200, 0, 400, 400, 80, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 430, 'none', 0, 'legacy', '2026-12-15T11:50:01Z');
`)
	if err != nil {
		t.Fatalf("seed rows: %v", err)
	}

	cache := NewGenesisPaidCreditsCache(func() time.Time { return now })
	cache.chunkSize = 2
	cache.chunkPause = 0

	got, err := cache.Query(ctx, readDB, seasonStart)
	if err != nil {
		t.Fatalf("initial cache.Query: %v", err)
	}
	want, err := QueryGenesisPaidCredits(ctx, readDB, seasonStart)
	if err != nil {
		t.Fatalf("stateless QueryGenesisPaidCredits: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("initial cache mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
	if !cache.initialized || cache.freezeBoundaryID != 3 || len(cache.frozenRaw) != 3 {
		t.Fatalf("unexpected freeze state after bootstrap: initialized=%v boundary=%d frozen=%d",
			cache.initialized, cache.freezeBoundaryID, len(cache.frozenRaw))
	}

	// Fast-path tick inserts a new hot-tail credit (ID 5) and closes a previously
	// pending enforce-mode credit (ID 6 -> pending -> verified) inside the hot tail.
	now = now.Add(20 * time.Second)
	scopeHash := "1111111111111111111111111111111111111111111111111111111111111111"
	digest64 := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	keyFP := "ed25519-sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for _, stmt := range []struct {
		sql  string
		args []any
	}{
		{
			sql: `INSERT INTO request_log (ts_utc, request_id, attempt_n, external_request_id, account_id, model, latency_ms, routing_ms, status, stream) VALUES
  ('2026-12-15T11:55:00Z', 'req-t2', 0, 'ext-t2', 'acct_buyer_2', 'qwen3-32b', 100, 5, 200, 0),
  ('2026-12-15T11:56:00Z', 'req-t3', 0, 'ext-t3', 'acct_buyer_2', 'qwen3-32b', 100, 5, 200, 0)`,
		},
		{
			sql: `INSERT INTO prepaid_holds (account_id, request_id, model, bound_credits, after_credit_id, status, open_attempts, charged_credits, created_at_utc, process_epoch) VALUES
  ('acct_buyer_2', 'ext-t2', 'qwen3-32b', 1000, 0, 'charged', 0, 500, '2026-12-15T11:55:00Z', 'ep1'),
  ('acct_buyer_2', 'ext-t3', 'qwen3-32b', 1000, 0, 'charged', 0, 500, '2026-12-15T11:56:00Z', 'ep1')`,
		},
		{
			sql: `INSERT INTO ledger_request_credits (request_id, attempt_n, provider_id, ts_utc, model, status, stream, prompt_tokens, charged_prompt_tokens, completion_tokens, usage_source, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm, gross_credits, provider_share_bps, provider_credits, fault_flag, quarantined, settlement_policy_mode, settlement_account_scope_hash, settlement_policy_version, created_at_utc) VALUES
  ('req-t2', 0, 'prov_1', '2026-12-15T11:55:00Z', 'qwen3-32b', 200, 0, 150, 150, 40, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 440, 'none', 0, 'legacy', NULL, NULL, '2026-12-15T11:55:01Z'),
  ('req-t3', 0, 'prov_2', '2026-12-15T11:56:00Z', 'qwen3-32b', 200, 0, 250, 250, 90, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 450, 'none', 0, 'enforce', ?, 'v1', '2026-12-15T11:56:01Z')`,
			args: []any{scopeHash},
		},
		{
			sql: `INSERT INTO settlement_route_snapshots (account_scope, request_id, attempt_n, provider_id, paid_entrypoint, provider_receipt_key_id, provider_receipt_key_source, model_id, provider_reported_model_hash, expected_catalog_model_hash, catalog_id, catalog_body_digest, catalog_signature_key_id, catalog_signature_pubkey_fingerprint, catalog_expires_at_unix_ms, spec008_hash_status, route_snapshot_policy_version, route_snapshot_mode, route_decision_ts_unix_ms, request_start_ts_unix_ms, pending_deadline_seconds, prompt_hash_basis, prompt_hash, route_snapshot_digest, route_snapshot_json, route_snapshot_canonical_json, created_at_utc) VALUES
  ('scope-1', 'req-t3', 0, 'prov_2', 'v1', ?, 'auth_session', 'qwen3-32b', ?, ?, 'cat-1', ?, 'kid-1', ?, 9999999999999, 'matched', 'v1', 'enforce', 1000, 1000, 300, 'raw', ?, ?, '{}', '{}', '2026-12-15T11:56:00Z')`,
			args: []any{keyFP, digest64, digest64, digest64, keyFP, digest64, digest64},
		},
		{
			sql: `INSERT INTO settlement_attempt_outputs (account_scope, request_id, attempt_n, provider_id, terminal_state, terminal_state_ts_unix_ms, output_available, output_prefix_start_byte, output_prefix_end_byte, output_hash, settlement_output_canonical_json, usage_hash, usage_canonical_json, usage_source, overlapping_or_duplicate, created_at_utc) VALUES
  ('scope-1', 'req-t3', 0, 'prov_2', 'normal_done', 1000, 1, 0, 10, ?, '{}', ?, '{}', 'coordinator_observed', 0, '2026-12-15T11:56:00Z')`,
			args: []any{digest64, digest64},
		},
		{
			sql: `INSERT INTO settlement_receipt_verdicts (account_scope_hash, request_id, attempt_n, provider_id, receipt_present, receipt_result, settlement_outcome, reason, idempotency_status, closed, terminal_state, terminal_state_ts_unix_ms, pending_deadline_unix_ms, received_at_unix_ms, route_snapshot_digest, route_snapshot_policy_version, route_snapshot_mode, paid_entrypoint, spec008_hash_status, provider_reported_model_hash, provider_receipt_key_fingerprint, catalog_id, catalog_body_digest, expected_catalog_model_hash, model_id, receipt_profile, buyer_debit_outcome, provider_settlement_outcome, payout_exclusion_outcome, prompt_hash, checks_json, verifier_diagnostics_json, created_at_utc) VALUES
  (?, 'req-t3', 0, 'prov_2', 1, 'valid', 'pending', 'awaiting', 'pending', 0, 'normal_done', 1000, 9999999999999, 1000, ?, 'v1', 'enforce', 'v1', 'matched', ?, ?, 'cat-1', ?, ?, 'qwen3-32b', 'spec015-v0.4', 'no_money_movement_step5', 'no_money_movement_step5', 'excluded_until_spec022_verified', ?, '[]', '{}', '2026-12-15T11:56:00Z')`,
			args: []any{scopeHash, digest64, digest64, keyFP, digest64, digest64, digest64},
		},
	} {
		if _, err := writeDB.Exec(stmt.sql, stmt.args...); err != nil {
			t.Fatalf("seed hot tail rows: %v", err)
		}
	}

	got, err = cache.Query(ctx, readDB, seasonStart)
	if err != nil {
		t.Fatalf("fast-path cache.Query #1: %v", err)
	}
	if len(got) != 5 {
		t.Fatalf("expected 5 rows while req-t3 is pending, got %d (%+v)", len(got), got)
	}

	// Now close the verdict for req-t3 -> verified, verify fast-path picks it up without reconcile.
	now = now.Add(20 * time.Second)
	if _, err := writeDB.Exec(`
UPDATE settlement_receipt_verdicts
   SET closed = 1, settlement_outcome = 'verified', reason = 'ok', idempotency_status = 'terminal_after_pending'
 WHERE request_id = 'req-t3'`); err != nil {
		t.Fatalf("verify req-t3: %v", err)
	}
	got, err = cache.Query(ctx, readDB, seasonStart)
	if err != nil {
		t.Fatalf("fast-path cache.Query #2: %v", err)
	}
	want, err = QueryGenesisPaidCredits(ctx, readDB, seasonStart)
	if err != nil {
		t.Fatalf("stateless QueryGenesisPaidCredits #2: %v", err)
	}
	if !reflect.DeepEqual(got, want) || len(got) != 6 {
		t.Fatalf("fast-path mismatch after verdict close (len got=%d want=%d):\ngot:  %+v\nwant: %+v", len(got), len(want), got, want)
	}

	// Advancing past reconcileInterval triggers a full reconcile and moves freezeBoundaryID forward.
	now = now.Add(defaultGenesisFullReconcileInterval + time.Second)
	got, err = cache.Query(ctx, readDB, seasonStart)
	if err != nil {
		t.Fatalf("reconcile cache.Query: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("post-reconcile mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
	if cache.lastReconcileAt != now {
		t.Fatalf("lastReconcileAt = %v, want %v", cache.lastReconcileAt, now)
	}
}

func TestQueryGenesisPaidCreditsCache_LiveSelfDealingAndOperatorInvalidation(t *testing.T) {
	readDB, writeDB := setupRealGenesisBillingDB(t)
	ctx := context.Background()
	seasonStart := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	_, err := writeDB.Exec(`
INSERT INTO provider_ownership (provider_id, github_user_id, claimed_at) VALUES
  ('prov_alpha', 201, '2026-12-01T00:00:00Z');
INSERT INTO allowance_refresh_runs (day, budget_credits, credits_per_malibu, per_account_cap_credits, stake_source, total_stake_units, total_raw_credits, total_granted_credits, scale_ppm, account_count, created_at_utc) VALUES
  ('2026-12-10', 1000000, 1000, 250000, 'test', 1000, 1000, 1000, 1000000, 1, '2026-12-10T00:00:00Z');
INSERT INTO allowance_grants (account_id, day, github_user_id, stake_units, raw_credits, granted_credits, created_at_utc) VALUES
  ('acct_buyer_x', '2026-12-10', 202, 1000, 1000, 1000, '2026-12-10T00:00:00Z');
INSERT INTO request_log (ts_utc, request_id, attempt_n, external_request_id, account_id, model, latency_ms, routing_ms, status, stream) VALUES
  ('2026-12-14T10:00:00Z', 'req-old-1', 0, 'ext-old-1', 'acct_buyer_x', 'qwen3-32b', 100, 5, 200, 0),
  ('2026-12-14T10:01:00Z', 'req-old-q', 0, 'ext-old-q', 'acct_buyer_y', 'qwen3-32b', 100, 5, 200, 0);
INSERT INTO prepaid_holds (account_id, request_id, model, bound_credits, after_credit_id, status, open_attempts, charged_credits, created_at_utc, process_epoch) VALUES
  ('acct_buyer_x', 'ext-old-1', 'qwen3-32b', 1000, 0, 'charged', 0, 500, '2026-12-14T10:00:00Z', 'ep1'),
  ('acct_buyer_y', 'ext-old-q', 'qwen3-32b', 1000, 0, 'charged', 0, 500, '2026-12-14T10:01:00Z', 'ep1');
INSERT INTO ledger_request_credits (request_id, attempt_n, provider_id, ts_utc, model, status, stream, prompt_tokens, charged_prompt_tokens, completion_tokens, usage_source, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm, gross_credits, provider_share_bps, provider_credits, fault_flag, quarantined, quarantine_reason, settlement_policy_mode, created_at_utc) VALUES
  ('req-old-1', 0, 'prov_alpha', '2026-12-14T10:00:00Z', 'qwen3-32b', 200, 0, 100, 100, 50, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 400, 'none', 0, NULL, 'legacy', '2026-12-14T10:00:01Z'),
  ('req-old-q', 0, 'prov_beta',  '2026-12-14T10:01:00Z', 'qwen3-32b', 200, 0, 100, 100, 50, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 400, 'none', 1, 'bad_hash', 'legacy', '2026-12-14T10:01:01Z');
`)
	if err != nil {
		t.Fatalf("seed selfdeal/op rows: %v", err)
	}

	cache := NewGenesisPaidCreditsCache(func() time.Time { return now })
	cache.chunkPause = 0

	rows, err := cache.Query(ctx, readDB, seasonStart)
	if err != nil {
		t.Fatalf("initial Query: %v", err)
	}
	if len(rows) != 1 || rows[0].ProviderID != "prov_alpha" {
		t.Fatalf("expected only req-old-1 before self-deal/force_credit, got %+v", rows)
	}
	reconcileBefore := cache.lastReconcileAt

	// 1. Live self-dealing update: buyer_x's GitHub owner (202) now claims prov_alpha!
	// Even on a fast tick (no reconcile), cached frozen row MUST be excluded immediately.
	now = now.Add(20 * time.Second)
	if _, err := writeDB.Exec(`
INSERT OR REPLACE INTO provider_ownership (provider_id, github_user_id, claimed_at) VALUES
  ('prov_alpha', 202, '2026-12-15T12:00:10Z')`); err != nil {
		t.Fatalf("update provider_ownership: %v", err)
	}
	rows, err = cache.Query(ctx, readDB, seasonStart)
	if err != nil {
		t.Fatalf("fast-path after self-deal update: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("expected 0 rows immediately after live self-deal ownership update, got %+v", rows)
	}
	if !cache.lastReconcileAt.Equal(reconcileBefore) {
		t.Fatalf("self-deal update should be handled on fast tick without full reconcile")
	}

	// 2. Operator invalidation: force_credit matures for quarantined req-old-q (frozen row ID 2).
	now = now.Add(20 * time.Second)
	if _, err := writeDB.Exec(`
INSERT INTO ledger_quarantine_resolutions (request_credit_id, resolution_kind, operator_id, resolution_reason, created_at_utc, force_credit_matures_at_utc, correction_deadline_at_utc) VALUES
  (2, 'force_credit', 'ops', 'verified manually', '2026-12-15T12:00:30Z', '2020-01-01T00:00:00Z', '2026-12-22T12:00:30Z')`); err != nil {
		t.Fatalf("insert force_credit: %v", err)
	}
	rows, err = cache.Query(ctx, readDB, seasonStart)
	if err != nil {
		t.Fatalf("after operator force_credit: %v", err)
	}
	if len(rows) != 1 || rows[0].ProviderID != "prov_beta" {
		t.Fatalf("expected prov_beta after operator fingerprint invalidation, got %+v", rows)
	}
	if cache.lastReconcileAt != now {
		t.Fatalf("operator invalidation did not trigger reconcile: got %v want %v", cache.lastReconcileAt, now)
	}
}

func TestQueryGenesisPaidCreditsCache_ErrorsFailClosedAndInvalidate(t *testing.T) {
	readDB, writeDB := setupRealGenesisBillingDB(t)
	ctx := context.Background()
	seasonStart := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	_, err := writeDB.Exec(`
INSERT INTO request_log (ts_utc, request_id, attempt_n, external_request_id, account_id, model, latency_ms, routing_ms, status, stream) VALUES
  ('2026-12-14T10:00:00Z', 'req-1', 0, 'ext-1', 'acct_buyer_ok', 'qwen3-32b', 100, 5, 200, 0);
INSERT INTO prepaid_holds (account_id, request_id, model, bound_credits, after_credit_id, status, open_attempts, charged_credits, created_at_utc, process_epoch) VALUES
  ('acct_buyer_ok', 'ext-1', 'qwen3-32b', 1000, 0, 'charged', 0, 500, '2026-12-14T10:00:00Z', 'ep1');
INSERT INTO ledger_request_credits (request_id, attempt_n, provider_id, ts_utc, model, status, stream, prompt_tokens, charged_prompt_tokens, completion_tokens, usage_source, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm, gross_credits, provider_share_bps, provider_credits, fault_flag, quarantined, settlement_policy_mode, created_at_utc) VALUES
  ('req-1', 0, 'prov_ok', '2026-12-14T10:00:00Z', 'qwen3-32b', 200, 0, 100, 100, 50, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 400, 'none', 0, 'legacy', '2026-12-14T10:00:01Z');
`)
	if err != nil {
		t.Fatalf("seed rows: %v", err)
	}

	cache := NewGenesisPaidCreditsCache(func() time.Time { return now })
	cache.chunkPause = 0
	if rows, err := cache.Query(ctx, readDB, seasonStart); err != nil || len(rows) != 1 {
		t.Fatalf("initial Query = (%d rows, %v), want 1 row", len(rows), err)
	}

	// Cancelled context must fail closed without clearing cache state.
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := cache.Query(cancelledCtx, readDB, seasonStart); err == nil {
		t.Fatal("expected cancelled context error")
	}
	if !cache.initialized || len(cache.frozenRaw) != 1 {
		t.Fatalf("cancelled query corrupted cache: initialized=%v frozen=%d", cache.initialized, len(cache.frozenRaw))
	}

	// Changing sinceUTC triggers reconcile and respects new filter.
	now = now.Add(10 * time.Second)
	laterStart := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	if rows, err := cache.Query(ctx, readDB, laterStart); err != nil || len(rows) != 0 {
		t.Fatalf("sinceUTC change = (%d rows, %v), want 0 rows", len(rows), err)
	}

	// Dropping core self-deal table fails closed and clears cached state.
	if _, err := writeDB.Exec(`DROP TABLE provider_ownership`); err != nil {
		t.Fatalf("drop provider_ownership: %v", err)
	}
	rows, err := cache.Query(ctx, readDB, seasonStart)
	if err != nil || len(rows) != 0 {
		t.Fatalf("expected fail-closed empty result when self-deal table dropped, got (%d rows, %v)", len(rows), err)
	}
	if cache.initialized || len(cache.frozenRaw) != 0 || cache.freezeBoundaryID != 0 {
		t.Fatalf("expected cache reset on missing core table: initialized=%v frozen=%d boundary=%d",
			cache.initialized, len(cache.frozenRaw), cache.freezeBoundaryID)
	}
}
