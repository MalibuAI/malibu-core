package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/computeintegrity"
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
	if err := reqStore.MigrateIndexes(context.Background()); err != nil {
		t.Fatalf("migrate requestlog indexes: %v", err)
	}

	if _, err := NewStore(reqStore.DB()); err != nil {
		t.Fatalf("init billing store: %v", err)
	}
	if err := EnsureGenesisCreditCacheTriggers(context.Background(), reqStore.DB()); err != nil {
		t.Fatalf("ensure genesis cache triggers: %v", err)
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

func TestQueryGenesisPaidCredits_PKFirstQueryPlanUnanalyzed(t *testing.T) {
	readDB, _ := setupRealGenesisBillingDB(t)
	ctx := context.Background()

	// Do NOT run ANALYZE: production coordinator never runs ANALYZE.
	// Verify that an hourly window query drives strictly through MATERIALIZE
	// target_ids on ledger_request_credits -> idx_lrc_recovery_ts_id + INTEGER
	// PRIMARY KEY lookup, never idx_lrc_quarantine.
	flags, err := inspectGenesisBillingTables(ctx, readDB)
	if err != nil {
		t.Fatalf("inspectGenesisBillingTables: %v", err)
	}
	if !flags.ledgerRequestCredits || !flags.earningsRollupBuckets || !flags.earningsRollupState {
		t.Fatalf("expected rollup tables present: %+v", flags)
	}

	explain := func(label, q string, args ...any) string {
		rows, err := readDB.QueryContext(ctx, "EXPLAIN QUERY PLAN "+q, args...)
		if err != nil {
			t.Fatalf("%s EXPLAIN QUERY PLAN: %v", label, err)
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatalf("%s scan plan: %v", label, err)
			}
			lines = append(lines, detail)
		}
		return strings.Join(lines, "\n")
	}

	// 1. Hourly window query must use MATERIALIZE target_ids -> idx_lrc_recovery_ts_id + INTEGER PRIMARY KEY.
	windowPlan := explain("window", `
WITH target_ids AS MATERIALIZED (
    SELECT id
      FROM ledger_request_credits
     WHERE ts_utc >= ? AND ts_utc < ?
)
SELECT lrc.id, lrc.provider_id, rl.account_id, lrc.ts_utc, lrc.provider_credits
  FROM target_ids t
  JOIN spec022_payable_request_credits lrc ON lrc.id = t.id
  JOIN request_log rl
    ON rl.id = (
        SELECT rl2.id
          FROM request_log rl2
         WHERE rl2.request_id = lrc.request_id
           AND (rl2.attempt_n = lrc.attempt_n OR rl2.attempt_n IS NULL)
         ORDER BY CASE WHEN rl2.attempt_n = lrc.attempt_n THEN 0 ELSE 1 END, rl2.id DESC
         LIMIT 1
    )
 WHERE COALESCE(lrc.fault_flag, 'none') = 'none'
   AND COALESCE(lrc.rewards_excluded, 0) = 0
   AND COALESCE(lrc.positive_verification_excluded, 0) = 0
   AND lrc.provider_credits > 0`, "2026-12-15T00:00:00.000000000Z", "2026-12-15T01:00:00.000000000Z")
	if !strings.Contains(windowPlan, "MATERIALIZE target_ids") ||
		!strings.Contains(windowPlan, "idx_lrc_recovery_ts_id") ||
		!strings.Contains(windowPlan, "INTEGER PRIMARY KEY") ||
		strings.Contains(windowPlan, "idx_lrc_quarantine") {
		t.Fatalf("unexpected window plan:\n%s", windowPlan)
	}

	// 2. nextMaturity must CROSS JOIN lqr via idx_lqr_request_latest without scanning idx_lqr_kind_created or auto-indexing.
	maturityPlan := explain("nextMaturity", `
WITH target_ids AS MATERIALIZED (
    SELECT id
      FROM ledger_request_credits
     WHERE ts_utc >= ? AND ts_utc < ?
)
SELECT COALESCE(MIN(lqr.force_credit_matures_at_utc), '')
  FROM target_ids t
  CROSS JOIN ledger_quarantine_resolutions lqr
 WHERE lqr.request_credit_id = t.id
   AND lqr.resolution_kind = 'force_credit'
   AND lqr.force_credit_matures_at_utc IS NOT NULL
   AND lqr.force_credit_matures_at_utc > ?`, "2026-12-15T00:00:00.000000000Z", "2026-12-15T01:00:00.000000000Z", "2026-12-15T00:30:00.000Z")
	if !strings.Contains(maturityPlan, "idx_lqr_request_latest") ||
		strings.Contains(maturityPlan, "idx_lqr_kind_created") ||
		strings.Contains(maturityPlan, "AUTOMATIC COVERING INDEX") {
		t.Fatalf("unexpected nextMaturity plan:\n%s", maturityPlan)
	}

	// 3. routed_billing_charges delta must materialize new_charges and seek lrc by request_id.
	routedPlan := explain("routedDelta", `
WITH new_charges AS MATERIALIZED (
    SELECT request_id
      FROM routed_billing_charges
     WHERE charge_id > ?
)
SELECT DISTINCT COALESCE(`+earningsHourKeySQL("lrc.ts_utc")+`, '')
  FROM new_charges nc
  JOIN ledger_request_credits lrc
    ON lrc.request_id = nc.request_id`, int64(0))
	if !strings.Contains(routedPlan, "MATERIALIZE new_charges") ||
		!strings.Contains(routedPlan, "sqlite_autoindex_ledger_request_credits_1") ||
		strings.Contains(routedPlan, "SCAN lrc") {
		t.Fatalf("unexpected routedDelta plan:\n%s", routedPlan)
	}

	// 4. allowance_request_splits delta must materialize new_splits and seek lrc by primary key tuple.
	allowancePlan := explain("allowanceDelta", `
WITH new_splits AS MATERIALIZED (
    SELECT request_id, attempt_n, provider_id
      FROM allowance_request_splits
     WHERE rowid > ?
)
SELECT DISTINCT COALESCE(`+earningsHourKeySQL("lrc.ts_utc")+`, '')
  FROM new_splits ns
  JOIN ledger_request_credits lrc
    ON lrc.request_id = ns.request_id
   AND lrc.attempt_n = ns.attempt_n
   AND lrc.provider_id = ns.provider_id`, int64(0))
	if !strings.Contains(allowancePlan, "MATERIALIZE new_splits") ||
		!strings.Contains(allowancePlan, "sqlite_autoindex_ledger_request_credits_1") ||
		strings.Contains(allowancePlan, "SCAN lrc") {
		t.Fatalf("unexpected allowanceDelta plan:\n%s", allowancePlan)
	}

	// 5. prepaid_holds change-log delta must materialize changed and seek request_log + lrc without scanning either.
	phPlan := explain("prepaidHoldsDelta", `
WITH changed AS MATERIALIZED (
    SELECT DISTINCT account_id, external_request_id
      FROM genesis_paid_credits_ph_changes
     WHERE seq > ?
)
SELECT DISTINCT COALESCE(`+earningsHourKeySQL("lrc.ts_utc")+`, '')
  FROM changed ch
  JOIN request_log rl
    ON rl.external_request_id = ch.external_request_id
   AND rl.account_id = ch.account_id
   AND rl.external_request_id IS NOT NULL
   AND rl.account_id IS NOT NULL
  JOIN ledger_request_credits lrc
    ON lrc.request_id = rl.request_id`, int64(0))
	if !strings.Contains(phPlan, "MATERIALIZE changed") ||
		!strings.Contains(phPlan, "sqlite_autoindex_ledger_request_credits_1") ||
		strings.Contains(phPlan, "SCAN rl") ||
		strings.Contains(phPlan, "SCAN lrc") ||
		(!strings.Contains(phPlan, "idx_request_log_account_external_request_id") && !strings.Contains(phPlan, "idx_request_log_external_request_id")) {
		t.Fatalf("unexpected prepaidHoldsDelta plan:\n%s", phPlan)
	}
}

func TestQueryGenesisPaidCreditsCache_HourlyBucketsAndPendingVerdict(t *testing.T) {
	readDB, writeDB := setupRealGenesisBillingDB(t)
	ctx := context.Background()
	seasonStart := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	_, err := writeDB.Exec(`
INSERT INTO provider_ownership (provider_id, github_user_id, claimed_at) VALUES
  ('prov_1', 101, '2026-12-01T00:00:00Z'),
  ('prov_2', 102, '2026-12-01T00:00:00Z');
INSERT INTO request_log (ts_utc, request_id, attempt_n, external_request_id, account_id, model, latency_ms, routing_ms, status, stream) VALUES
  ('2026-12-14T10:00:00.000000000Z', 'req-h1', 0, 'ext-h1', 'acct_buyer_1', 'qwen3-32b', 100, 5, 200, 0),
  ('2026-12-14T11:00:00.000000000Z', 'req-h2', 0, 'ext-h2', 'acct_buyer_1', 'qwen3-32b', 100, 5, 200, 0),
  ('2026-12-14T12:00:00.000000000Z', 'req-h3', 0, 'ext-h3', 'acct_buyer_2', 'qwen3-32b', 100, 5, 200, 0),
  ('2026-12-15T11:50:00.000000000Z', 'req-t1', 0, 'ext-t1', 'acct_buyer_2', 'qwen3-32b', 100, 5, 200, 0);
INSERT INTO prepaid_holds (account_id, request_id, model, bound_credits, after_credit_id, status, open_attempts, charged_credits, created_at_utc, process_epoch) VALUES
  ('acct_buyer_1', 'ext-h1', 'qwen3-32b', 1000, 0, 'charged', 0, 500, '2026-12-14T10:00:00Z', 'ep1'),
  ('acct_buyer_1', 'ext-h2', 'qwen3-32b', 1000, 0, 'charged', 0, 500, '2026-12-14T11:00:00Z', 'ep1'),
  ('acct_buyer_2', 'ext-h3', 'qwen3-32b', 1000, 0, 'charged', 0, 500, '2026-12-14T12:00:00Z', 'ep1'),
  ('acct_buyer_2', 'ext-t1', 'qwen3-32b', 1000, 0, 'charged', 0, 500, '2026-12-15T11:50:00Z', 'ep1');
INSERT INTO ledger_request_credits (request_id, attempt_n, provider_id, ts_utc, model, status, stream, prompt_tokens, charged_prompt_tokens, completion_tokens, usage_source, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm, gross_credits, provider_share_bps, provider_credits, fault_flag, quarantined, settlement_policy_mode, created_at_utc) VALUES
  ('req-h1', 0, 'prov_1', '2026-12-14T10:00:00.000000000Z', 'qwen3-32b', 200, 0, 100, 100, 50, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 400, 'none', 0, 'legacy', '2026-12-14T10:00:01Z'),
  ('req-h2', 0, 'prov_1', '2026-12-14T11:00:00.000000000Z', 'qwen3-32b', 200, 0, 200, 200, 60, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 410, 'none', 0, 'legacy', '2026-12-14T11:00:01Z'),
  ('req-h3', 0, 'prov_2', '2026-12-14T12:00:00.000000000Z', 'qwen3-32b', 200, 0, 300, 300, 70, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 420, 'none', 0, 'legacy', '2026-12-14T12:00:01Z'),
  ('req-t1', 0, 'prov_2', '2026-12-15T11:50:00.000000000Z', 'qwen3-32b', 200, 0, 400, 400, 80, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 430, 'none', 0, 'legacy', '2026-12-15T11:50:01Z');
`)
	if err != nil {
		t.Fatalf("seed rows: %v", err)
	}

	cache := NewGenesisPaidCreditsCache()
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
	if len(cache.buckets) != 4 {
		t.Fatalf("buckets count = %d, want 4", len(cache.buckets))
	}
	untouchedPtr := &cache.buckets["2026-12-14T10"].raw[0]
	untouchedGen := cache.buckets["2026-12-14T10"].rollupGen

	// Insert req-t2 (legacy) and req-t3 (enforce pending) into 2026-12-15T11.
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
  ('req-t2', 0, 'prov_1', '2026-12-15T11:55:00.000000000Z', 'qwen3-32b', 200, 0, 150, 150, 40, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 440, 'none', 0, 'legacy', NULL, NULL, '2026-12-15T11:55:01Z'),
  ('req-t3', 0, 'prov_2', '2026-12-15T11:56:00.000000000Z', 'qwen3-32b', 200, 0, 250, 250, 90, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 450, 'none', 0, 'enforce', ?, 'v1', '2026-12-15T11:56:01Z')`,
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
		t.Fatalf("cache.Query #1: %v", err)
	}
	if len(got) != 5 {
		t.Fatalf("expected 5 rows while req-t3 is pending, got %d (%+v)", len(got), got)
	}
	if &cache.buckets["2026-12-14T10"].raw[0] != untouchedPtr || cache.buckets["2026-12-14T10"].rollupGen != untouchedGen {
		t.Fatal("historical bucket 2026-12-14T10 should stay untouched in cache")
	}

	// Close verdict for req-t3 -> verified; rollup trigger on settlement_receipt_verdicts bumps 2026-12-15T11.
	now = now.Add(20 * time.Second)
	if _, err := writeDB.Exec(`
UPDATE settlement_receipt_verdicts
   SET closed = 1, settlement_outcome = 'verified', reason = 'ok', idempotency_status = 'terminal_after_pending'
 WHERE request_id = 'req-t3'`); err != nil {
		t.Fatalf("verify req-t3: %v", err)
	}
	got, err = cache.Query(ctx, readDB, seasonStart)
	if err != nil {
		t.Fatalf("cache.Query #2: %v", err)
	}
	want, err = QueryGenesisPaidCredits(ctx, readDB, seasonStart)
	if err != nil {
		t.Fatalf("stateless QueryGenesisPaidCredits #2: %v", err)
	}
	if !reflect.DeepEqual(got, want) || len(got) != 6 {
		t.Fatalf("mismatch after verdict close (len got=%d want=%d):\ngot:  %+v\nwant: %+v", len(got), len(want), got, want)
	}
	if &cache.buckets["2026-12-14T10"].raw[0] != untouchedPtr {
		t.Fatal("historical bucket 2026-12-14T10 was unexpectedly recomputed")
	}
}

func TestQueryGenesisPaidCreditsCache_OutOfOrderRecoveryAndSubsecondSinceUTC(t *testing.T) {
	readDB, writeDB := setupRealGenesisBillingDB(t)
	ctx := context.Background()
	seasonStart := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)

	_, err := writeDB.Exec(`
INSERT INTO provider_ownership (provider_id, github_user_id, claimed_at) VALUES
  ('prov_1', 101, '2026-12-01T00:00:00Z');
INSERT INTO request_log (ts_utc, request_id, attempt_n, external_request_id, account_id, model, latency_ms, routing_ms, status, stream) VALUES
  ('2026-12-07T00:00:00.500000000Z', 'req-subsec', 0, 'ext-subsec', 'acct_1', 'qwen3-32b', 100, 5, 200, 0),
  ('2026-12-15T11:00:00.000000000Z', 'req-cur',    0, 'ext-cur',    'acct_1', 'qwen3-32b', 100, 5, 200, 0);
INSERT INTO prepaid_holds (account_id, request_id, model, bound_credits, after_credit_id, status, open_attempts, charged_credits, created_at_utc, process_epoch) VALUES
  ('acct_1', 'ext-subsec', 'qwen3-32b', 1000, 0, 'charged', 0, 500, '2026-12-07T00:00:00Z', 'ep1'),
  ('acct_1', 'ext-cur',    'qwen3-32b', 1000, 0, 'charged', 0, 500, '2026-12-15T11:00:00Z', 'ep1');
INSERT INTO ledger_request_credits (request_id, attempt_n, provider_id, ts_utc, model, status, stream, prompt_tokens, charged_prompt_tokens, completion_tokens, usage_source, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm, gross_credits, provider_share_bps, provider_credits, fault_flag, quarantined, settlement_policy_mode, created_at_utc) VALUES
  ('req-subsec', 0, 'prov_1', '2026-12-07T00:00:00.500000000Z', 'qwen3-32b', 200, 0, 100, 100, 50, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 400, 'none', 0, 'legacy', '2026-12-07T00:00:01Z'),
  ('req-cur',    0, 'prov_1', '2026-12-15T11:00:00.000000000Z', 'qwen3-32b', 200, 0, 100, 100, 50, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 410, 'none', 0, 'legacy', '2026-12-15T11:00:01Z');
`)
	if err != nil {
		t.Fatalf("seed subsecond rows: %v", err)
	}

	cache := NewGenesisPaidCreditsCache()
	cache.chunkPause = 0
	got, err := cache.Query(ctx, readDB, seasonStart)
	if err != nil {
		t.Fatalf("initial Query: %v", err)
	}
	want, err := QueryGenesisPaidCredits(ctx, readDB, seasonStart)
	if err != nil {
		t.Fatalf("stateless Query: %v", err)
	}
	if len(got) != 2 || !reflect.DeepEqual(got, want) {
		t.Fatalf("subsecond row at exact seasonStart boundary missing or mismatched: got=%+v want=%+v", got, want)
	}
	untouchedPtr := &cache.buckets["2026-12-15T11"].raw[0]

	// Late recovery insert: high ID, earlier historical ts_utc in 2026-12-07T00.
	_, err = writeDB.Exec(`
INSERT INTO request_log (ts_utc, request_id, attempt_n, external_request_id, account_id, model, latency_ms, routing_ms, status, stream) VALUES
  ('2026-12-07T00:00:00.100000000Z', 'req-recover', 0, 'ext-recover', 'acct_1', 'qwen3-32b', 100, 5, 200, 0);
INSERT INTO prepaid_holds (account_id, request_id, model, bound_credits, after_credit_id, status, open_attempts, charged_credits, created_at_utc, process_epoch) VALUES
  ('acct_1', 'ext-recover', 'qwen3-32b', 1000, 0, 'charged', 0, 500, '2026-12-07T00:00:00Z', 'ep1');
INSERT INTO ledger_request_credits (request_id, attempt_n, provider_id, ts_utc, model, status, stream, prompt_tokens, charged_prompt_tokens, completion_tokens, usage_source, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm, gross_credits, provider_share_bps, provider_credits, fault_flag, quarantined, settlement_policy_mode, created_at_utc) VALUES
  ('req-recover', 0, 'prov_1', '2026-12-07T00:00:00.100000000Z', 'qwen3-32b', 200, 0, 100, 100, 50, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 420, 'none', 0, 'legacy', '2026-12-15T12:00:00Z');
`)
	if err != nil {
		t.Fatalf("seed late recovery row: %v", err)
	}

	got, err = cache.Query(ctx, readDB, seasonStart)
	if err != nil {
		t.Fatalf("after out-of-order recovery: %v", err)
	}
	want, err = QueryGenesisPaidCredits(ctx, readDB, seasonStart)
	if err != nil {
		t.Fatalf("stateless after recovery: %v", err)
	}
	if len(got) != 3 || !reflect.DeepEqual(got, want) {
		t.Fatalf("out-of-order recovery mismatch: got=%+v want=%+v", got, want)
	}
	if &cache.buckets["2026-12-15T11"].raw[0] != untouchedPtr {
		t.Fatal("unrelated 2026-12-15T11 bucket was recomputed instead of only 2026-12-07T00")
	}
}

func TestQueryGenesisPaidCreditsCache_RetroactiveMutations(t *testing.T) {
	readDB, writeDB := setupRealGenesisBillingDB(t)
	ctx := context.Background()
	seasonStart := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)

	_, err := writeDB.Exec(`
INSERT INTO provider_ownership (provider_id, github_user_id, claimed_at) VALUES
  ('prov_1', 101, '2026-12-01T00:00:00Z'),
  ('prov_2', 102, '2026-12-01T00:00:00Z');
INSERT INTO request_log (ts_utc, request_id, attempt_n, external_request_id, account_id, model, latency_ms, routing_ms, status, stream) VALUES
  ('2026-12-10T10:00:00.000000000Z', 'req-hold-late', 0, 'ext-hold-late', 'acct_1', 'qwen3-32b', 100, 5, 200, 0),
  ('2026-12-11T10:00:00.000000000Z', 'req-ci-win',    0, 'ext-ci-win',    'acct_1', 'qwen3-32b', 100, 5, 200, 0),
  ('2026-12-12T10:00:00.000000000Z', 'req-quar',      0, 'ext-quar',      'acct_1', 'qwen3-32b', 100, 5, 200, 0),
  ('2026-12-13T10:00:00.000000000Z', 'req-fc',        0, 'ext-fc',        'acct_1', 'qwen3-32b', 100, 5, 200, 0);
INSERT INTO prepaid_holds (account_id, request_id, model, bound_credits, after_credit_id, status, open_attempts, charged_credits, created_at_utc, process_epoch) VALUES
  ('acct_1', 'ext-hold-late', 'qwen3-32b', 1000, 0, 'closed',  0,   0, '2026-12-10T10:00:00Z', 'ep1'),
  ('acct_1', 'ext-ci-win',    'qwen3-32b', 1000, 0, 'charged', 0, 500, '2026-12-11T10:00:00Z', 'ep1'),
  ('acct_1', 'ext-quar',      'qwen3-32b', 1000, 0, 'charged', 0, 500, '2026-12-12T10:00:00Z', 'ep1'),
  ('acct_1', 'ext-fc',        'qwen3-32b', 1000, 0, 'charged', 0, 500, '2026-12-13T10:00:00Z', 'ep1');
INSERT INTO ledger_request_credits (request_id, attempt_n, provider_id, ts_utc, model, status, stream, prompt_tokens, charged_prompt_tokens, completion_tokens, usage_source, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm, gross_credits, provider_share_bps, provider_credits, fault_flag, quarantined, quarantine_reason, settlement_policy_mode, created_at_utc) VALUES
  ('req-hold-late', 0, 'prov_1', '2026-12-10T10:00:00.000000000Z', 'qwen3-32b', 200, 0, 100, 100, 50, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 400, 'none', 0, NULL,       'legacy', '2026-12-10T10:00:01Z'),
  ('req-ci-win',    0, 'prov_2', '2026-12-11T10:00:00.000000000Z', 'qwen3-32b', 200, 0, 100, 100, 50, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 410, 'none', 0, NULL,       'legacy', '2026-12-11T10:00:01Z'),
  ('req-quar',      0, 'prov_1', '2026-12-12T10:00:00.000000000Z', 'qwen3-32b', 200, 0, 100, 100, 50, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 420, 'none', 0, NULL,       'legacy', '2026-12-12T10:00:01Z'),
  ('req-fc',        0, 'prov_1', '2026-12-13T10:00:00.000000000Z', 'qwen3-32b', 200, 0, 100, 100, 50, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 430, 'none', 1, 'bad_hash', 'legacy', '2026-12-13T10:00:01Z');
`)
	if err != nil {
		t.Fatalf("seed retroactive test rows: %v", err)
	}

	writeStore := &Store{db: writeDB}
	// Open a recovery hold on prov_2 starting 2026-12-11T09:00:00Z with no window_end_utc (withholds req-ci-win).
	if _, err := openComputeIntegrityHoldExec(
		ctx, writeDB, "prov_2", "qwen3-32b", computeintegrity.HoldKindRecovery,
		time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC), nil, "recovery check",
		time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC),
	); err != nil {
		t.Fatalf("open recovery hold: %v", err)
	}
	// Insert future force_credit maturity on req-fc (id 4).
	if _, err := writeDB.Exec(`
INSERT INTO ledger_quarantine_resolutions (request_credit_id, resolution_kind, operator_id, resolution_reason, created_at_utc, force_credit_matures_at_utc, correction_deadline_at_utc) VALUES
  (4, 'force_credit', 'ops', 'future maturity', '2026-12-13T10:05:00Z', '2099-01-01T00:00:00.000000000Z', '2099-01-08T00:00:00Z')`); err != nil {
		t.Fatalf("seed future force_credit: %v", err)
	}

	cache := NewGenesisPaidCreditsCache()
	cache.chunkPause = 0

	rows, err := cache.Query(ctx, readDB, seasonStart)
	if err != nil {
		t.Fatalf("initial Query: %v", err)
	}
	if len(rows) != 1 || rows[0].ProviderCredits != 420 {
		t.Fatalf("expected only req-quar (420) initially, got %+v", rows)
	}
	if cache.buckets["2026-12-13T10"].staleAtUTC == "" {
		t.Fatal("expected future force_credit_matures_at_utc to set staleAtUTC on 2026-12-13T10")
	}

	// 1. Delayed prepaid_holds transition: closed -> charged on 2026-12-10T10.
	if _, err := writeDB.Exec(`
UPDATE prepaid_holds
   SET status = 'charged', charged_credits = 500, closed_at_utc = '2026-12-15T12:00:00Z'
 WHERE account_id = 'acct_1' AND request_id = 'ext-hold-late'`); err != nil {
		t.Fatalf("charge delayed prepaid hold: %v", err)
	}
	rows, err = cache.Query(ctx, readDB, seasonStart)
	if err != nil {
		t.Fatalf("after delayed prepaid hold: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("expected 2 rows after delayed hold charge, got %+v", rows)
	}

	// 2. Narrow open recovery hold window_end_utc BEFORE req-ci-win (status stays 'held'!).
	if err := writeStore.CloseComputeIntegrityRecoveryHold(
		ctx, "prov_2", "qwen3-32b",
		time.Date(2026, 12, 11, 9, 30, 0, 0, time.UTC), false,
		time.Date(2026, 12, 15, 12, 0, 5, 0, time.UTC),
	); err != nil {
		t.Fatalf("close recovery hold window: %v", err)
	}
	rows, err = cache.Query(ctx, readDB, seasonStart)
	if err != nil {
		t.Fatalf("after CloseComputeIntegrityRecoveryHold: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("expected 3 rows after narrowing held window_end_utc, got %+v", rows)
	}

	// 3. Retroactive quarantine on 2026-12-12T10 + immediate matured force_credit on 2026-12-13T10.
	if _, err := writeDB.Exec(`UPDATE ledger_request_credits SET quarantined = 1 WHERE request_id = 'req-quar'`); err != nil {
		t.Fatalf("retroactive quarantine: %v", err)
	}
	if _, err := writeDB.Exec(`
INSERT INTO ledger_quarantine_resolutions (request_credit_id, resolution_kind, operator_id, resolution_reason, created_at_utc, force_credit_matures_at_utc, correction_deadline_at_utc) VALUES
  (4, 'force_credit', 'ops', 'matured', '2026-12-15T12:00:10Z', '2020-01-01T00:00:00.000000000Z', '2026-12-22T12:00:10Z')`); err != nil {
		t.Fatalf("insert matured force_credit: %v", err)
	}

	got, err := cache.Query(ctx, readDB, seasonStart)
	if err != nil {
		t.Fatalf("after quarantine + matured force_credit: %v", err)
	}
	want, err := QueryGenesisPaidCredits(ctx, readDB, seasonStart)
	if err != nil {
		t.Fatalf("stateless Query final: %v", err)
	}
	if !reflect.DeepEqual(got, want) || len(got) != 3 {
		t.Fatalf("final retroactive mismatch:\ngot:  %+v\nwant: %+v", got, want)
	}
}

func TestQueryGenesisPaidCreditsCache_LiveSelfDealingAndReferralChain(t *testing.T) {
	readDB, writeDB := setupRealGenesisBillingDB(t)
	ctx := context.Background()
	seasonStart := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)

	_, err := writeDB.Exec(`
INSERT INTO provider_ownership (provider_id, github_user_id, claimed_at) VALUES
  ('prov_alpha', 201, '2026-12-01T00:00:00Z'),
  ('prov_wallet_owner', 202, '2026-12-01T00:00:00Z');
INSERT INTO provider_payout_addresses (provider_id, chain, address) VALUES
  ('prov_alpha',        'base-mainnet', '0x1111111111111111111111111111111111111111'),
  ('prov_wallet_owner', 'ethereum',     '0x2222222222222222222222222222222222222222');
INSERT INTO allowance_refresh_runs (day, budget_credits, credits_per_malibu, per_account_cap_credits, stake_source, total_stake_units, total_raw_credits, total_granted_credits, scale_ppm, account_count, created_at_utc) VALUES
  ('2026-12-10', 1000000, 1000, 250000, 'test', 1000, 1000, 1000, 1000000, 1, '2026-12-10T00:00:00Z');
INSERT INTO allowance_grants (account_id, day, github_user_id, stake_units, raw_credits, granted_credits, created_at_utc) VALUES
  ('acct_buyer_x', '2026-12-10', 202, 1000, 1000, 1000, '2026-12-10T00:00:00Z');
INSERT INTO request_log (ts_utc, request_id, attempt_n, external_request_id, account_id, model, latency_ms, routing_ms, status, stream) VALUES
  ('2026-12-14T10:00:00.000000000Z', 'req-1', 0, 'ext-1', 'acct_buyer_x', 'qwen3-32b', 100, 5, 200, 0),
  ('2026-12-14T10:01:00.000000000Z', 'req-2', 0, 'ext-2', 'acct_buyer_x', 'qwen3-32b', 100, 5, 200, 0);
INSERT INTO prepaid_holds (account_id, request_id, model, bound_credits, after_credit_id, status, open_attempts, charged_credits, created_at_utc, process_epoch) VALUES
  ('acct_buyer_x', 'ext-1', 'qwen3-32b', 1000, 0, 'charged', 0, 500, '2026-12-14T10:00:00Z', 'ep1'),
  ('acct_buyer_x', 'ext-2', 'qwen3-32b', 1000, 0, 'charged', 0, 500, '2026-12-14T10:01:00Z', 'ep1');
INSERT INTO ledger_request_credits (request_id, attempt_n, provider_id, ts_utc, model, status, stream, prompt_tokens, charged_prompt_tokens, completion_tokens, usage_source, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm, gross_credits, provider_share_bps, provider_credits, fault_flag, quarantined, settlement_policy_mode, created_at_utc) VALUES
  ('req-1', 0, 'prov_alpha', '2026-12-14T10:00:00.000000000Z', 'qwen3-32b', 200, 0, 100, 100, 50, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 400, 'none', 0, 'legacy', '2026-12-14T10:00:01Z'),
  ('req-2', 0, 'prov_hop9',  '2026-12-14T10:01:00.000000000Z', 'qwen3-32b', 200, 0, 100, 100, 50, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 410, 'none', 0, 'legacy', '2026-12-14T10:01:01Z');
`)
	if err != nil {
		t.Fatalf("seed self-deal rows: %v", err)
	}
	// Seed a 9-hop referral chain starting at prov_hop9 (exceeding depth 8 -> must fail closed on depth!).
	for hop := 1; hop <= 9; hop++ {
		fromPID := fmt.Sprintf("prov_hop%d", hop)
		prevPID := fmt.Sprintf("prov_hop%d", hop-1)
		if hop == 1 {
			prevPID = "prov_chain_seed"
		}
		issID := fmt.Sprintf("iss-%d", hop)
		if _, err := writeDB.Exec(`INSERT INTO referral_issuers (issuer_id, code_type, provider_id) VALUES (?, 'P', ?)`, issID, fromPID); err != nil {
			t.Fatalf("seed hop issuer %d: %v", hop, err)
		}
		if _, err := writeDB.Exec(`INSERT INTO referral_redemptions (campaign, provider_id, issuer_id) VALUES ('s1', ?, ?)`, prevPID, issID); err != nil {
			t.Fatalf("seed hop redemption %d: %v", hop, err)
		}
	}

	cache := NewGenesisPaidCreditsCache()
	cache.chunkPause = 0

	rows, err := cache.Query(ctx, readDB, seasonStart)
	if err != nil {
		t.Fatalf("initial Query: %v", err)
	}
	if len(rows) != 1 || rows[0].ProviderID != "prov_alpha" {
		t.Fatalf("expected prov_alpha eligible and prov_hop9 blocked on 8-hop limit, got %+v", rows)
	}
	bucketGenBefore := cache.buckets["2026-12-14T10"].rollupGen
	rawPtrBefore := &cache.buckets["2026-12-14T10"].raw[0]

	// Same address on different chain ('base-mainnet' vs 'ethereum') does NOT collide.
	if _, err := writeDB.Exec(`
INSERT INTO provider_payout_addresses (provider_id, chain, address) VALUES
  ('prov_alpha', 'ethereum', '0x3333333333333333333333333333333333333333'),
  ('prov_wallet_owner', 'base-mainnet', '0x3333333333333333333333333333333333333333')`); err != nil {
		t.Fatalf("insert cross-chain same addr: %v", err)
	}
	rows, err = cache.Query(ctx, readDB, seasonStart)
	if err != nil || len(rows) != 1 {
		t.Fatalf("cross-chain address should not collide, got (%+v, %v)", rows, err)
	}

	// Same address on SAME chain ('base-mainnet') immediately excludes prov_alpha with ZERO bucket recompute.
	if _, err := writeDB.Exec(`
INSERT OR REPLACE INTO provider_payout_addresses (provider_id, chain, address) VALUES
  ('prov_wallet_owner', 'base-mainnet', '0x1111111111111111111111111111111111111111')`); err != nil {
		t.Fatalf("insert matching-chain addr: %v", err)
	}
	rows, err = cache.Query(ctx, readDB, seasonStart)
	if err != nil {
		t.Fatalf("after matching-chain payout wallet: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("expected 0 rows after matching-chain wallet collision, got %+v", rows)
	}
	if cache.buckets["2026-12-14T10"].rollupGen != bucketGenBefore || &cache.buckets["2026-12-14T10"].raw[0] != rawPtrBefore {
		t.Fatal("self-dealing evaluation should not trigger bucket SQL recomputation")
	}
}

func TestQueryGenesisPaidCreditsCache_ErrorsFailClosedAndForwardProgress(t *testing.T) {
	readDB, writeDB := setupRealGenesisBillingDB(t)
	ctx := context.Background()
	seasonStart := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)

	_, err := writeDB.Exec(`
INSERT INTO provider_ownership (provider_id, github_user_id, claimed_at) VALUES
  ('prov_ok', 301, '2026-12-01T00:00:00Z');
INSERT INTO request_log (ts_utc, request_id, attempt_n, external_request_id, account_id, model, latency_ms, routing_ms, status, stream) VALUES
  ('2026-12-13T10:00:00.000000000Z', 'req-1', 0, 'ext-1', 'acct_buyer_ok', 'qwen3-32b', 100, 5, 200, 0),
  ('2026-12-14T10:00:00.000000000Z', 'req-2', 0, 'ext-2', 'acct_buyer_ok', 'qwen3-32b', 100, 5, 200, 0);
INSERT INTO prepaid_holds (account_id, request_id, model, bound_credits, after_credit_id, status, open_attempts, charged_credits, created_at_utc, process_epoch) VALUES
  ('acct_buyer_ok', 'ext-1', 'qwen3-32b', 1000, 0, 'charged', 0, 500, '2026-12-13T10:00:00Z', 'ep1'),
  ('acct_buyer_ok', 'ext-2', 'qwen3-32b', 1000, 0, 'charged', 0, 500, '2026-12-14T10:00:00Z', 'ep1');
INSERT INTO ledger_request_credits (request_id, attempt_n, provider_id, ts_utc, model, status, stream, prompt_tokens, charged_prompt_tokens, completion_tokens, usage_source, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm, gross_credits, provider_share_bps, provider_credits, fault_flag, quarantined, settlement_policy_mode, created_at_utc) VALUES
  ('req-1', 0, 'prov_ok', '2026-12-13T10:00:00.000000000Z', 'qwen3-32b', 200, 0, 100, 100, 50, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 400, 'none', 0, 'legacy', '2026-12-13T10:00:01Z'),
  ('req-2', 0, 'prov_ok', '2026-12-14T10:00:00.000000000Z', 'qwen3-32b', 200, 0, 100, 100, 50, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 410, 'none', 0, 'legacy', '2026-12-14T10:00:01Z');
`)
	if err != nil {
		t.Fatalf("seed rows: %v", err)
	}

	cache := NewGenesisPaidCreditsCache()
	cache.chunkPause = 200 * time.Millisecond

	// Timeout mid-bootstrap between hour 1 and hour 2: hour 1 stays cached!
	shortCtx, cancelShort := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancelShort()
	if _, err := cache.Query(shortCtx, readDB, seasonStart); err == nil {
		t.Fatal("expected deadline exceeded on mid-bootstrap inter-bucket pause")
	}
	if len(cache.buckets) != 1 {
		t.Fatalf("expected 1 completed bucket saved for forward progress, got %d", len(cache.buckets))
	}

	// Next tick completes only the remaining bucket and succeeds.
	cache.chunkPause = 0
	if rows, err := cache.Query(ctx, readDB, seasonStart); err != nil || len(rows) != 2 {
		t.Fatalf("follow-up Query = (%d rows, %v), want 2 rows", len(rows), err)
	}

	// Switching readDB resets cache state cleanly.
	otherReadDB, _ := setupRealGenesisBillingDB(t)
	if rows, err := cache.Query(ctx, otherReadDB, seasonStart); err != nil || len(rows) != 0 {
		t.Fatalf("otherReadDB Query = (%d rows, %v), want 0 rows", len(rows), err)
	}

	// Populate again on readDB, then drop core table -> fails closed and resets cache.
	if rows, err := cache.Query(ctx, readDB, seasonStart); err != nil || len(rows) != 2 {
		t.Fatalf("re-seed Query = (%d rows, %v), want 2 rows", len(rows), err)
	}
	if _, err := writeDB.Exec(`DROP TABLE provider_ownership`); err != nil {
		t.Fatalf("drop provider_ownership: %v", err)
	}
	rows, err := cache.Query(ctx, readDB, seasonStart)
	if err != nil || len(rows) != 0 {
		t.Fatalf("expected fail-closed empty result when self-deal table dropped, got (%d rows, %v)", len(rows), err)
	}
	if len(cache.buckets) != 0 {
		t.Fatalf("expected cache buckets cleared on missing core table, got %d", len(cache.buckets))
	}
}

func TestQueryGenesisPaidCreditsCache_AdditionalAuxAndFallbackInvalidations(t *testing.T) {
	readDB, writeDB := setupRealGenesisBillingDB(t)
	ctx := context.Background()
	seasonStart := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)

	_, err := writeDB.Exec(`
INSERT INTO provider_ownership (provider_id, github_user_id, claimed_at) VALUES
  ('prov_1', 401, '2026-12-01T00:00:00Z');
INSERT INTO allowance_refresh_runs (day, budget_credits, credits_per_malibu, per_account_cap_credits, stake_source, total_stake_units, total_raw_credits, total_granted_credits, scale_ppm, account_count, created_at_utc) VALUES
  ('2026-12-10', 1000000, 1000, 250000, 'test', 1000, 1000, 1000, 1000000, 1, '2026-12-10T00:00:00Z');
INSERT INTO request_log (ts_utc, request_id, attempt_n, external_request_id, account_id, model, latency_ms, routing_ms, status, stream) VALUES
  ('2026-12-08T10:00:00.000000000Z', 'req-rl-del',   0, 'ext-rl-del',   'acct_1', 'qwen3-32b', 100, 5, 200, 0),
  ('2026-12-09T10:00:00.000000000Z', 'req-rl-upd',   0, 'ext-rl-upd',   'acct_1', 'qwen3-32b', 100, 5, 200, 0),
  ('2026-12-10T10:00:00.000000000Z', 'req-lrc-tok',  0, 'ext-lrc-tok',  'acct_1', 'qwen3-32b', 100, 5, 200, 0),
  ('2026-12-11T10:00:00.000000000Z', 'req-ph-swap1', 0, 'ext-ph-swap1', 'acct_1', 'qwen3-32b', 100, 5, 200, 0),
  ('2026-12-12T10:00:00.000000000Z', 'req-ph-swap2', 0, 'ext-ph-swap2', 'acct_1', 'qwen3-32b', 100, 5, 200, 0),
  ('2026-12-13T10:00:00.000000000Z', 'req-ars',      0, 'ext-ars',      'acct_1', 'qwen3-32b', 100, 5, 200, 0),
  ('2026-12-14T10:00:00.000000000Z', 'req-rbc',      0, 'ext-rbc',      'acct_1', 'qwen3-32b', 100, 5, 200, 0);
INSERT INTO prepaid_holds (account_id, request_id, model, bound_credits, after_credit_id, status, open_attempts, charged_credits, created_at_utc, process_epoch) VALUES
  ('acct_1', 'ext-rl-del',   'qwen3-32b', 1000, 0, 'charged', 0, 500, '2026-12-08T10:00:00Z', 'ep1'),
  ('acct_1', 'ext-rl-upd',   'qwen3-32b', 1000, 0, 'charged', 0, 500, '2026-12-09T10:00:00Z', 'ep1'),
  ('acct_1', 'ext-lrc-tok',  'qwen3-32b', 1000, 0, 'charged', 0, 500, '2026-12-10T10:00:00Z', 'ep1'),
  ('acct_1', 'ext-ph-swap1', 'qwen3-32b', 1000, 0, 'charged', 0, 500, '2026-12-11T10:00:00Z', 'ep1'),
  ('acct_1', 'ext-ph-swap2', 'qwen3-32b', 1000, 0, 'closed',  0,   0, '2026-12-12T10:00:00Z', 'ep1');
INSERT INTO ledger_request_credits (request_id, attempt_n, provider_id, ts_utc, model, status, stream, prompt_tokens, charged_prompt_tokens, completion_tokens, usage_source, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm, gross_credits, provider_share_bps, provider_credits, fault_flag, quarantined, settlement_policy_mode, created_at_utc) VALUES
  ('req-rl-del',   0, 'prov_1', '2026-12-08T10:00:00.000000000Z', 'qwen3-32b', 200, 0, 100, 100, 50, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 401, 'none', 0, 'legacy', '2026-12-08T10:00:01Z'),
  ('req-rl-upd',   0, 'prov_1', '2026-12-09T10:00:00.000000000Z', 'qwen3-32b', 200, 0, 100, 100, 50, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 402, 'none', 0, 'legacy', '2026-12-09T10:00:01Z'),
  ('req-lrc-tok',  0, 'prov_1', '2026-12-10T10:00:00.000000000Z', 'qwen3-32b', 200, 0, 100, 100, 50, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 403, 'none', 0, 'legacy', '2026-12-10T10:00:01Z'),
  ('req-ph-swap1', 0, 'prov_1', '2026-12-11T10:00:00.000000000Z', 'qwen3-32b', 200, 0, 100, 100, 50, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 404, 'none', 0, 'legacy', '2026-12-11T10:00:01Z'),
  ('req-ph-swap2', 0, 'prov_1', '2026-12-12T10:00:00.000000000Z', 'qwen3-32b', 200, 0, 100, 100, 50, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 405, 'none', 0, 'legacy', '2026-12-12T10:00:01Z'),
  ('req-ars',      0, 'prov_1', '2026-12-13T10:00:00.000000000Z', 'qwen3-32b', 200, 0, 100, 100, 50, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 406, 'none', 0, 'legacy', '2026-12-13T10:00:01Z'),
  ('req-rbc',      0, 'prov_1', '2026-12-14T10:00:00.000000000Z', 'qwen3-32b', 200, 0, 100, 100, 50, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 407, 'none', 0, 'legacy', '2026-12-14T10:00:01Z');
`)
	if err != nil {
		t.Fatalf("seed aux rows: %v", err)
	}

	cache := NewGenesisPaidCreditsCache()
	cache.chunkPause = 0

	assertParity := func(label string) {
		t.Helper()
		got, err := cache.Query(ctx, readDB, seasonStart)
		if err != nil {
			t.Fatalf("%s cache.Query: %v", label, err)
		}
		want, err := QueryGenesisPaidCredits(ctx, readDB, seasonStart)
		if err != nil {
			t.Fatalf("%s stateless Query: %v", label, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s mismatch:\ngot:  %+v\nwant: %+v", label, got, want)
		}
	}

	assertParity("initial")

	// 1. FoldWholesaleRequestLog simulation: DELETE from request_log invalidates 2026-12-08T10.
	if _, err := writeDB.Exec(`DELETE FROM request_log WHERE request_id = 'req-rl-del'`); err != nil {
		t.Fatalf("delete request_log: %v", err)
	}
	assertParity("after request_log delete")

	// 2. request_log UPDATE SET rewards_excluded = 1 invalidates 2026-12-09T10.
	if _, err := writeDB.Exec(`UPDATE request_log SET rewards_excluded = 1 WHERE request_id = 'req-rl-upd'`); err != nil {
		t.Fatalf("update request_log: %v", err)
	}
	assertParity("after request_log update")

	// 3. ledger_request_credits UPDATE of completion_tokens (not in earningsRollupLRCColumns) invalidates 2026-12-10T10.
	rollupGenBefore := cache.buckets["2026-12-10T10"].rollupGen
	if _, err := writeDB.Exec(`UPDATE ledger_request_credits SET completion_tokens = 99 WHERE request_id = 'req-lrc-tok'`); err != nil {
		t.Fatalf("update completion_tokens: %v", err)
	}
	assertParity("after lrc completion_tokens update")
	if cache.buckets["2026-12-10T10"].rollupGen != rollupGenBefore {
		t.Fatalf("expected rollupGen unchanged (%d), auxGen should drive invalidation", rollupGenBefore)
	}
	if cache.buckets["2026-12-10T10"].auxGen == 0 {
		t.Fatal("expected non-zero auxGen after trg_gpc_lrc_update")
	}

	// 4. Simultaneous reopen (charged -> active) on swap1 + charge (closed -> charged, same 500 credits) on swap2.
	if _, err := writeDB.Exec(`UPDATE prepaid_holds SET status = 'active', charged_credits = 0, closed_at_utc = NULL WHERE request_id = 'ext-ph-swap1'`); err != nil {
		t.Fatalf("reopen hold: %v", err)
	}
	if _, err := writeDB.Exec(`UPDATE prepaid_holds SET status = 'charged', charged_credits = 500, closed_at_utc = '2026-12-15T12:00:00Z' WHERE request_id = 'ext-ph-swap2'`); err != nil {
		t.Fatalf("charge hold: %v", err)
	}
	assertParity("after simultaneous prepaid_holds swap")

	// 5. allowance_request_splits insert invalidates 2026-12-13T10 & routed_billing_charges insert invalidates 2026-12-14T10.
	untouchedPtr := &cache.buckets["2026-12-10T10"].raw[0]
	if _, err := writeDB.Exec(`
INSERT INTO allowance_request_splits (request_id, attempt_n, provider_id, account_id, external_request_id, day, funding, gross_credits, allowance_credits, paid_credits, rewards_excluded, created_at_utc) VALUES
  ('req-ars', 0, 'prov_1', 'acct_1', 'ext-ars', '2026-12-13', 'paid', 500, 0, 500, 0, '2026-12-13T10:00:01Z')`); err != nil {
		t.Fatalf("insert allowance_request_splits: %v", err)
	}
	if _, err := writeDB.Exec(`
INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day, prompt_tokens, completion_tokens, cached_prompt_tokens, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm, provider_share_bps, gross_credits, provider_credits, operator_credits, settle_reason, charged_at) VALUES
  ('hold-rbc', 'req-rbc', 'acct_1', 'qwen3-32b', 'qwen3-32b', 'prepaid', '2026-12-14', 100, 50, 0, 100, 100, 1000000, 0, 500, 0, 500, 'completed', '2026-12-14T10:00:01Z')`); err != nil {
		t.Fatalf("insert routed_billing_charges: %v", err)
	}
	assertParity("after ars + rbc inserts")
	if &cache.buckets["2026-12-10T10"].raw[0] != untouchedPtr {
		t.Fatal("unrelated 2026-12-10T10 bucket was recomputed on ars/rbc delta")
	}

	// 6. backfill_complete = 0 falls back cleanly to full scan matching stateless QueryGenesisPaidCredits.
	if _, err := writeDB.Exec(`UPDATE provider_earnings_rollup_state SET backfill_complete = 0 WHERE id = 1`); err != nil {
		t.Fatalf("set backfill_complete=0: %v", err)
	}
	assertParity("after backfill_complete=0 fallback")
	if len(cache.buckets) != 0 {
		t.Fatalf("expected cache buckets cleared in fallback mode, got %d", len(cache.buckets))
	}
}

func TestGenesisInMemSelfDealingMatchesCanonicalStore(t *testing.T) {
	readDB, writeDB := setupRealGenesisBillingDB(t)
	ctx := context.Background()

	// Seed rich ownership, cross-chain vs same-chain payout wallets, 'P' vs 'S'
	// referral edges, 8-hop connected chain, 9-hop depth-exceeded chain, and >256-node component.
	_, err := writeDB.Exec(`
INSERT INTO provider_ownership (provider_id, github_user_id, claimed_at) VALUES
  ('p_owned',  10, '2026-12-01T00:00:00Z'),
  ('p_owner2', 20, '2026-12-01T00:00:00Z'),
  ('p_chain8', 30, '2026-12-01T00:00:00Z'),
  ('p_chain9', 40, '2026-12-01T00:00:00Z'),
  ('p_big0',   50, '2026-12-01T00:00:00Z');
INSERT INTO provider_payout_addresses (provider_id, chain, address) VALUES
  ('p_owned',       'base-mainnet', '0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'),
  ('p_same_chain',  'base-mainnet', '0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'),
  ('p_diff_chain',  'ethereum',     '0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa');
INSERT INTO referral_issuers (issuer_id, code_type, provider_id) VALUES
  ('iss-seed', 'S', 'p_owned');
INSERT INTO referral_redemptions (campaign, provider_id, issuer_id) VALUES
  ('s1', 'p_seed_other', 'iss-seed');
`)
	if err != nil {
		t.Fatalf("seed canonical parity base: %v", err)
	}

	// Exact 8-hop chain: p_chain8 <-> c1 <-> ... <-> c7 <-> p_hop8_hit (distance 8 from p_hop8_hit to p_chain8).
	prev := "p_chain8"
	for i := 1; i <= 7; i++ {
		cur := fmt.Sprintf("c%d", i)
		iss := fmt.Sprintf("iss-c8-%d", i)
		if _, err := writeDB.Exec(`INSERT INTO referral_issuers (issuer_id, code_type, provider_id) VALUES (?, 'P', ?)`, iss, prev); err != nil {
			t.Fatalf("seed 8-hop issuer: %v", err)
		}
		if _, err := writeDB.Exec(`INSERT INTO referral_redemptions (campaign, provider_id, issuer_id) VALUES ('s1', ?, ?)`, cur, iss); err != nil {
			t.Fatalf("seed 8-hop redemption: %v", err)
		}
		prev = cur
	}
	if _, err := writeDB.Exec(`INSERT INTO referral_issuers (issuer_id, code_type, provider_id) VALUES ('iss-c8-8', 'P', ?)`, prev); err != nil {
		t.Fatalf("seed 8-hop final issuer: %v", err)
	}
	if _, err := writeDB.Exec(`INSERT INTO referral_redemptions (campaign, provider_id, issuer_id) VALUES ('s1', 'p_hop8_hit', 'iss-c8-8')`); err != nil {
		t.Fatalf("seed 8-hop final redemption: %v", err)
	}

	// 9-hop chain: p_chain9 is 9 edges away from p_hop9_tail (hits depth=8 bound -> fail closed!).
	prev = "p_chain9"
	for i := 1; i <= 9; i++ {
		cur := fmt.Sprintf("d%d", i)
		if i == 9 {
			cur = "p_hop9_tail"
		}
		iss := fmt.Sprintf("iss-c9-%d", i)
		if _, err := writeDB.Exec(`INSERT INTO referral_issuers (issuer_id, code_type, provider_id) VALUES (?, 'P', ?)`, iss, prev); err != nil {
			t.Fatalf("seed 9-hop issuer: %v", err)
		}
		if _, err := writeDB.Exec(`INSERT INTO referral_redemptions (campaign, provider_id, issuer_id) VALUES ('s1', ?, ?)`, cur, iss); err != nil {
			t.Fatalf("seed 9-hop redemption: %v", err)
		}
		prev = cur
	}

	// >256 node fanout centered on p_big_hub (unrelated to p_big0 which owns provider 50, so BFS fails closed on node limit!).
	for i := 1; i <= 260; i++ {
		iss := fmt.Sprintf("iss-big-%d", i)
		leaf := fmt.Sprintf("p_big_leaf_%d", i)
		if _, err := writeDB.Exec(`INSERT INTO referral_issuers (issuer_id, code_type, provider_id) VALUES (?, 'P', 'p_big_hub')`, iss); err != nil {
			t.Fatalf("seed big issuer: %v", err)
		}
		if _, err := writeDB.Exec(`INSERT INTO referral_redemptions (campaign, provider_id, issuer_id) VALUES ('s1', ?, ?)`, leaf, iss); err != nil {
			t.Fatalf("seed big redemption: %v", err)
		}
	}

	flags, err := inspectGenesisBillingTables(ctx, readDB)
	if err != nil {
		t.Fatalf("inspectGenesisBillingTables: %v", err)
	}
	sdCtx, err := loadGenesisSelfDealContext(ctx, readDB, flags)
	if err != nil {
		t.Fatalf("loadGenesisSelfDealContext: %v", err)
	}
	roStore := &Store{db: readDB}

	cases := []struct {
		gid      int64
		provider string
	}{
		{999, "p_owned"},     // owner has no providers -> false
		{10, "p_owned"},      // directly owned -> true
		{10, "p_same_chain"}, // shared wallet same chain -> true
		{10, "p_diff_chain"}, // same address different chain -> false
		{10, "p_seed_other"}, // 'S' seed code does NOT link -> false
		{20, "p_same_chain"}, // unrelated owner -> false
		{30, "p_hop8_hit"},   // exactly 8 hops -> true
		{40, "p_hop9_tail"},  // 9 hops -> fail-closed true
		{50, "p_big_hub"},    // >256 nodes -> fail-closed true
		{999, "p_hop9_tail"}, // 0 owned providers + unreachable/bounded check -> matches canonical
		{999, "p_big_hub"},   // 0 owned providers + >256 hub check -> matches canonical
		{10, "p_isolated"},   // isolated provider -> false
	}

	for _, tc := range cases {
		canon, err := roStore.allowanceSelfDealing(ctx, tc.gid, tc.provider)
		if err != nil && !errors.Is(err, errSelfDealWalkLimit) {
			t.Fatalf("canonical allowanceSelfDealing(%d, %s) err: %v", tc.gid, tc.provider, err)
		}
		inMem := inMemOwnerSelfDealing(sdCtx, tc.gid, tc.provider)
		if inMem != canon {
			t.Fatalf("parity mismatch for (gid=%d, provider=%s): inMem=%v canonical=%v", tc.gid, tc.provider, inMem, canon)
		}
	}
}

func TestQueryGenesisPaidCreditsCache_LastPHSeqZeroPruningGapAndReadiness(t *testing.T) {
	ctx := context.Background()
	readDB, writeDB := setupRealGenesisBillingDB(t)
	seasonStart := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	if _, err := writeDB.Exec(`
INSERT INTO provider_ownership (provider_id, github_user_id, claimed_at) VALUES ('prov_1', 101, '2026-12-01T00:00:00Z');
INSERT INTO request_log (ts_utc, request_id, attempt_n, external_request_id, account_id, model, latency_ms, routing_ms, status, stream) VALUES
  ('2026-12-08T10:00:00.000000000Z', 'req-gap', 0, 'ext-gap', 'acct_gap', 'qwen3-32b', 100, 5, 200, 0);
INSERT INTO prepaid_holds (account_id, request_id, model, bound_credits, after_credit_id, status, open_attempts, charged_credits, created_at_utc, process_epoch) VALUES
  ('acct_gap', 'ext-gap', 'qwen3-32b', 1000, 0, 'charged', 0, 500, '2026-12-08T10:00:00Z', 'ep1');
INSERT INTO ledger_request_credits (request_id, attempt_n, provider_id, ts_utc, model, status, stream, prompt_tokens, charged_prompt_tokens, completion_tokens, usage_source, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm, gross_credits, provider_share_bps, provider_credits, fault_flag, quarantined, settlement_policy_mode, created_at_utc) VALUES
  ('req-gap', 0, 'prov_1', '2026-12-08T10:00:00.000000000Z', 'qwen3-32b', 200, 0, 100, 100, 50, 'provider_reported', 1000, 2000, 1000000, 500, 8000, 401, 'none', 0, 'legacy', '2026-12-08T10:00:01Z');
DELETE FROM genesis_paid_credits_ph_changes;
DELETE FROM sqlite_sequence WHERE name = 'genesis_paid_credits_ph_changes';
`); err != nil {
		t.Fatalf("seed rows: %v", err)
	}

	cache := NewGenesisPaidCreditsCache()
	cache.chunkPause = 0

	// Tick 1: ph_changes is empty so cache.lastPHSeq == 0 and c.buckets is populated.
	rows, err := cache.Query(ctx, readDB, seasonStart)
	if err != nil {
		t.Fatalf("tick 1 Query: %v", err)
	}
	if len(rows) != 1 || rows[0].ProviderCredits != 401 {
		t.Fatalf("unexpected tick 1 rows: %+v", rows)
	}
	if cache.lastPHSeq != 0 || len(cache.buckets) == 0 {
		t.Fatalf("expected lastPHSeq=0 and populated buckets, got lastPHSeq=%d buckets=%d", cache.lastPHSeq, len(cache.buckets))
	}

	// Between ticks: first change closes hold-gap to 0 credits (seq=1),
	// then >10,000 unrelated prepaid_holds inserts prune seq=1 so MIN(seq) >= 2.
	tx, err := writeDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	if _, err := tx.Exec(`
UPDATE prepaid_holds SET status = 'closed', charged_credits = 0
 WHERE account_id = 'acct_gap' AND request_id = 'ext-gap';
`); err != nil {
		_ = tx.Rollback()
		t.Fatalf("close hold-gap: %v", err)
	}
	stmt, err := tx.Prepare(`
INSERT INTO prepaid_holds (account_id, request_id, model, bound_credits, after_credit_id, status, open_attempts, charged_credits, created_at_utc, process_epoch)
VALUES ('acct_noise', ?, 'qwen3-32b', 10, 0, 'closed', 0, 0, '2026-12-08T10:00:00Z', 'ep1')`)
	if err != nil {
		_ = tx.Rollback()
		t.Fatalf("prepare noise insert: %v", err)
	}
	for i := 0; i < 10005; i++ {
		rid := fmt.Sprintf("ext-noise-%d", i)
		if _, err := stmt.Exec(rid); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			t.Fatalf("insert noise hold %d: %v", i, err)
		}
	}
	_ = stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit tx: %v", err)
	}

	var minSeq int64
	if err := readDB.QueryRow(`SELECT COALESCE(MIN(seq), 0) FROM genesis_paid_credits_ph_changes`).Scan(&minSeq); err != nil {
		t.Fatalf("read min seq: %v", err)
	}
	if minSeq <= 1 {
		t.Fatalf("expected seq=1 to be pruned, got minSeq=%d", minSeq)
	}

	// Tick 2: lastPHSeq==0 with minSeq >= 2 must still detect the pruning gap and reset buckets.
	got, err := cache.Query(ctx, readDB, seasonStart)
	if err != nil {
		t.Fatalf("tick 2 Query: %v", err)
	}
	want, err := QueryGenesisPaidCredits(ctx, readDB, seasonStart)
	if err != nil {
		t.Fatalf("stateless Query: %v", err)
	}
	if len(got) != 0 || !reflect.DeepEqual(got, want) {
		t.Fatalf("expected closed 0-credit hold to exclude req-gap after seq=1 pruning; got=%+v want=%+v", got, want)
	}

	// Dropping request_log external_request_id indexes forces isGenesisRollupCacheReady to false.
	if _, err := writeDB.Exec(`DROP INDEX IF EXISTS idx_request_log_account_external_request_id`); err != nil {
		t.Fatalf("drop composite index: %v", err)
	}
	if _, err := writeDB.Exec(`DROP INDEX IF EXISTS idx_request_log_external_request_id`); err != nil {
		t.Fatalf("drop single index: %v", err)
	}
	flags, err := inspectGenesisBillingTables(ctx, readDB)
	if err != nil {
		t.Fatalf("inspect tables: %v", err)
	}
	ready, _, err := isGenesisRollupCacheReady(ctx, readDB, flags)
	if err != nil {
		t.Fatalf("isGenesisRollupCacheReady: %v", err)
	}
	if ready {
		t.Fatal("expected rollup cache not ready when request_log external_request_id indexes are absent")
	}

	// EnsureGenesisCreditCacheTriggers handles nil DB and partial schemas without failing.
	if err := EnsureGenesisCreditCacheTriggers(ctx, nil); err != nil {
		t.Fatalf("EnsureGenesisCreditCacheTriggers(nil): %v", err)
	}
	partialDB, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "partial.db"))
	if err != nil {
		t.Fatalf("open partial db: %v", err)
	}
	defer partialDB.Close()
	if _, err := partialDB.Exec(`CREATE TABLE request_log (request_id TEXT PRIMARY KEY)`); err != nil {
		t.Fatalf("create partial table: %v", err)
	}
	if err := EnsureGenesisCreditCacheTriggers(ctx, partialDB); err != nil {
		t.Fatalf("EnsureGenesisCreditCacheTriggers(partialDB): %v", err)
	}
}
