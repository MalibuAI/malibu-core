package billing

import (
	"context"
	"database/sql"
	"math"
	"strings"
	"testing"
	"time"
)

type rcrBucketRow struct {
	bucket, account, model, funding string
	unlimited                       int
	requests, grossPos, fullPromo   int64
	prompt, cached, completion      int64
	gross, promo                    int64
}

func queryExpectedRollup(t *testing.T, db *sql.DB, bucketExpr string) map[string]rcrBucketRow {
	t.Helper()
	rows, err := db.Query(`
SELECT `+bucketExpr+` AS bucket,
       r.account_id,
       COALESCE(NULLIF(r.normalized_model, ''), r.model) AS model,
       r.funding,
       r.unlimited_applied,
       COUNT(*) AS requests,
       SUM(CASE WHEN r.funding = 'prepaid' AND r.gross_credits > 0 THEN 1 ELSE 0 END) AS gross_pos,
       SUM(CASE WHEN r.funding = 'prepaid' AND r.gross_credits > 0 AND COALESCE(p.promo_credits, 0) >= r.gross_credits THEN 1 ELSE 0 END) AS full_promo,
       SUM(r.prompt_tokens),
       SUM(r.cached_prompt_tokens),
       SUM(r.completion_tokens),
       SUM(CASE WHEN r.funding = 'prepaid' THEN r.gross_credits ELSE 0 END) AS gross,
       SUM(CASE WHEN r.funding = 'prepaid' THEN MIN(COALESCE(p.promo_credits, 0), r.gross_credits) ELSE 0 END) AS promo
  FROM routed_billing_charges r
  LEFT JOIN promo_credit_charges p
    ON p.account_id = r.account_id AND p.request_id = r.request_id AND p.source_type = 'routed'
 GROUP BY 1, 2, 3, 4, 5`)
	if err != nil {
		t.Fatalf("expected rollup: %v", err)
	}
	defer rows.Close()
	out := map[string]rcrBucketRow{}
	for rows.Next() {
		var r rcrBucketRow
		if err := rows.Scan(&r.bucket, &r.account, &r.model, &r.funding, &r.unlimited,
			&r.requests, &r.grossPos, &r.fullPromo, &r.prompt, &r.cached, &r.completion, &r.gross, &r.promo); err != nil {
			t.Fatal(err)
		}
		key := strings.Join([]string{r.bucket, r.account, r.model, r.funding, string(rune('0' + r.unlimited))}, "|")
		out[key] = r
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func queryStoredRollup(t *testing.T, db *sql.DB, table, bucketCol string) map[string]rcrBucketRow {
	t.Helper()
	rows, err := db.Query(`
SELECT ` + bucketCol + `, account_id, model, funding, unlimited_applied,
       requests, prepaid_gross_positive_requests, prepaid_fully_promo_requests,
       prompt_tokens, cached_prompt_tokens, completion_tokens,
       prepaid_gross_credits, prepaid_promo_credits
  FROM ` + table)
	if err != nil {
		t.Fatalf("stored %s: %v", table, err)
	}
	defer rows.Close()
	out := map[string]rcrBucketRow{}
	for rows.Next() {
		var r rcrBucketRow
		if err := rows.Scan(&r.bucket, &r.account, &r.model, &r.funding, &r.unlimited,
			&r.requests, &r.grossPos, &r.fullPromo, &r.prompt, &r.cached, &r.completion, &r.gross, &r.promo); err != nil {
			t.Fatal(err)
		}
		if r.requests == 0 && r.grossPos == 0 && r.fullPromo == 0 && r.prompt == 0 && r.cached == 0 && r.completion == 0 && r.gross == 0 && r.promo == 0 {
			continue
		}
		key := strings.Join([]string{r.bucket, r.account, r.model, r.funding, string(rune('0' + r.unlimited))}, "|")
		out[key] = r
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func assertRollupMatchesExpected(t *testing.T, db *sql.DB) {
	t.Helper()
	for _, spec := range []struct {
		table, col, expr string
	}{
		{"routed_charge_hourly_rollup", "hour_utc", "substr(r.charged_at, 1, 13)"},
		{"routed_charge_daily_rollup", "day_utc", "substr(r.charged_at, 1, 10)"},
	} {
		want := queryExpectedRollup(t, db, spec.expr)
		got := queryStoredRollup(t, db, spec.table, spec.col)
		if len(got) != len(want) {
			t.Fatalf("%s len=%d want %d\ngot=%+v\nwant=%+v", spec.table, len(got), len(want), got, want)
		}
		for k, w := range want {
			if g := got[k]; g != w {
				t.Fatalf("%s[%s]=%+v want %+v", spec.table, k, g, w)
			}
		}
	}
}

func newRCRTestHarness(t *testing.T) *ledgerTotalsHarness {
	t.Helper()
	store := openTestBillingStore(t)
	return &ledgerTotalsHarness{t: t, store: store, ctx: context.Background()}
}

func TestRoutedChargeRollupsCloseRoutedHoldZeroPendingAndParity(t *testing.T) {
	h := newRCRTestHarness(t)
	store := h.store
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 3, 15, 0, 0, time.UTC)

	h.exec(`INSERT INTO prepaid_balances (account_id, paid_credits, spent_credits) VALUES ('acct_rcr', 50000000, 0)`)
	h.exec(`INSERT INTO promo_credit_balances (account_id, granted_credits, spent_credits) VALUES ('acct_rcr', 300, 0)`)

	admitAndClose := func(reqID string, promptTok, compTok int64, at time.Time) {
		t.Helper()
		maxPrompt := promptTok
		if maxPrompt <= 0 {
			maxPrompt = 100
		}
		hold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			RequestID: reqID, AccountID: "acct_rcr", Model: "m-raw", NormalizedModel: "m/norm",
			Funding: RoutedFundingPrepaid, Day: at.Format("2006-01-02"),
			MaxPromptTokens: maxPrompt, MaxOutputTokens: compTok,
			PromptRatePerMtok: 1_000_000, CompletionRateMtok: 2_000_000, GlobalMultiplierPPM: 1_000_000, Now: at,
		})
		if err != nil {
			t.Fatalf("admit %s: %v", reqID, err)
		}
		if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: hold.HoldID, PromptTokens: promptTok, CompletionTokens: compTok,
			SettleReason: "ok", Now: at,
		}); err != nil {
			t.Fatalf("close %s: %v", reqID, err)
		}
	}

	// 1. 100% promo (200 credits from 300 promo balance; 100 promo left).
	admitAndClose("req_full", 200, 0, now)
	// 2. Partial promo (100 promo + 400 cash = 500 credits).
	admitAndClose("req_part", 500, 0, now.Add(time.Minute))
	// 3. Pure cash (300 credits, no promo).
	admitAndClose("req_cash", 300, 0, now.Add(2*time.Hour))
	// 4. Zero-cost prepaid charge.
	admitAndClose("req_zero", 0, 0, now.Add(2*time.Hour+time.Minute))

	var pending int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM routed_charge_promo_pending`).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 0 {
		t.Fatalf("routed_charge_promo_pending=%d want 0 after CloseRoutedHold", pending)
	}
	assertRollupMatchesExpected(t, store.db)

	// Re-running ensureRoutedChargeRollups on a healthy DB is a fast no-op.
	if err := store.ensureRoutedChargeRollups(ctx); err != nil {
		t.Fatalf("second ensureRoutedChargeRollups: %v", err)
	}
	assertRollupMatchesExpected(t, store.db)
}

func TestRoutedChargeRollupsPendingDrainRebuildAndMutationGuards(t *testing.T) {
	h := newRCRTestHarness(t)
	ctx := context.Background()
	stamp := "2026-12-20T10:05:00.123Z"

	// Raw SQL inserts mimic old binary / test fixtures.
	h.exec(`INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day,
		prompt_tokens, completion_tokens, cached_prompt_tokens, prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok,
		completion_rate_per_mtok, global_multiplier_ppm, gross_credits, operator_credits, settle_reason, charged_at, unlimited_applied)
		VALUES
		('h1', 'r1', 'acct_a', 'raw-m', '', 'prepaid', '2026-12-20', 100, 50, 20, 1000000, 0, 2000000, 1000000, 1000, 1000, 'ok', ?, 0),
		('h2', 'r2', 'acct_a', 'raw-m', 'norm/m', 'prepaid', '2026-12-20', 200, 100, 0, 1000000, 0, 2000000, 1000000, 600, 600, 'ok', ?, 0),
		('h3', 'r3', 'acct_a', 'raw-m', 'norm/m', 'allowance', '2026-12-20', 50, 10, 0, 1000000, 0, 2000000, 1000000, 999, 999, 'ok', ?, 0)`,
		stamp, stamp, stamp)
	h.exec(`INSERT INTO promo_credit_charges (account_id, request_id, source_type, gross_credits, promo_credits, usdc_credits, created_at_utc) VALUES
		('acct_a', 'r1', 'routed', 1000, 1000, 0, ?),
		('acct_a', 'r2', 'routed', 600, 200, 400, ?)`, stamp, stamp)

	var pending int
	if err := h.store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM routed_charge_promo_pending`).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 2 {
		t.Fatalf("pending=%d want 2 before drain", pending)
	}
	if err := h.store.ensureRoutedChargeRollups(ctx); err != nil {
		t.Fatalf("drain: %v", err)
	}
	if err := h.store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM routed_charge_promo_pending`).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 0 {
		t.Fatalf("pending=%d want 0 after drain", pending)
	}
	assertRollupMatchesExpected(t, h.store.db)

	// UPDATE promo_credit_charges (partial -> full -> lowered) updates pending and drains cleanly.
	h.exec(`UPDATE promo_credit_charges SET promo_credits = 600, usdc_credits = 0 WHERE account_id = 'acct_a' AND request_id = 'r2'`)
	h.exec(`UPDATE promo_credit_charges SET promo_credits = 150, usdc_credits = 450 WHERE account_id = 'acct_a' AND request_id = 'r2'`)
	if err := h.store.ensureRoutedChargeRollups(ctx); err != nil {
		t.Fatalf("drain after update: %v", err)
	}
	assertRollupMatchesExpected(t, h.store.db)

	// Trigger DROP + rebuild recovers exact state (and also tests Pass 2 caps promo <= gross via MIN).
	h.exec(`DROP TRIGGER rcr1_rbc_ins`)
	h.exec(`INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day,
		prompt_tokens, completion_tokens, cached_prompt_tokens, prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok,
		completion_rate_per_mtok, global_multiplier_ppm, gross_credits, operator_credits, settle_reason, charged_at, unlimited_applied)
		VALUES ('h4', 'r4', 'acct_b', 'm', 'm', 'prepaid', '2026-12-20', 10, 5, 0, 1000000, 0, 2000000, 1000000, 400, 400, 'ok', ?, 0)`, stamp)
	if err := h.store.ensureRoutedChargeRollups(ctx); err != nil {
		t.Fatalf("rebuild after missing trigger: %v", err)
	}
	assertRollupMatchesExpected(t, h.store.db)

	// promo_credit_charges key change sets force_rebuild = 1 and rebuilds cleanly.
	h.exec(`UPDATE promo_credit_charges SET account_id = 'acct_a', request_id = 'r2' WHERE account_id = 'acct_a' AND request_id = 'r2'`)
	h.exec(`UPDATE promo_credit_charges SET request_id = 'r4', account_id = 'acct_b' WHERE account_id = 'acct_a' AND request_id = 'r2'`)
	h.exec(`UPDATE promo_credit_charges SET gross_credits = 400, promo_credits = 100, usdc_credits = 300 WHERE account_id = 'acct_b' AND request_id = 'r4'`)
	var force int
	if err := h.store.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT value FROM routed_charge_rollup_meta WHERE name = 'force_rebuild'), 0)`).Scan(&force); err != nil {
		t.Fatal(err)
	}
	if force != 1 {
		t.Fatalf("force_rebuild=%d want 1 after key mutation", force)
	}
	if err := h.store.ensureRoutedChargeRollups(ctx); err != nil {
		t.Fatalf("force rebuild: %v", err)
	}
	assertRollupMatchesExpected(t, h.store.db)

	// Deleting a routed promo row (with guard dropped) sets force_rebuild = 1 and rebuilds cleanly.
	h.exec(`DROP TRIGGER plt1_pcc_del_guard`)
	h.exec(`DELETE FROM promo_credit_charges WHERE account_id = 'acct_b' AND request_id = 'r4'`)
	if err := h.store.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT value FROM routed_charge_rollup_meta WHERE name = 'force_rebuild'), 0)`).Scan(&force); err != nil {
		t.Fatal(err)
	}
	if force != 1 {
		t.Fatalf("force_rebuild=%d want 1 after promo delete", force)
	}
	if err := h.store.ensureRoutedChargeRollups(ctx); err != nil {
		t.Fatalf("rebuild after promo delete: %v", err)
	}
	assertRollupMatchesExpected(t, h.store.db)

	// Overflow guard rejects REAL promotion.
	if _, err := h.store.db.ExecContext(ctx, `
		INSERT INTO routed_charge_hourly_rollup (hour_utc, account_id, model, funding, unlimited_applied, prepaid_gross_credits)
		VALUES ('2026-12-20T10', 'acct_ovf', 'm', 'prepaid', 0, ?)
		ON CONFLICT(hour_utc, account_id, model, funding, unlimited_applied) DO UPDATE SET prepaid_gross_credits = prepaid_gross_credits + excluded.prepaid_gross_credits`,
		int64(math.MaxInt64)); err != nil {
		t.Fatalf("seed maxint: %v", err)
	}
	if _, err := h.store.db.ExecContext(ctx, `
		UPDATE routed_charge_hourly_rollup SET prepaid_gross_credits = prepaid_gross_credits + 1
		 WHERE hour_utc = '2026-12-20T10' AND account_id = 'acct_ovf'`); err == nil {
		t.Fatalf("expected integer type CHECK to fail on int64 overflow")
	}
}

func TestRoutedChargeRollupsSourceRenameSafety(t *testing.T) {
	h := newRCRTestHarness(t)
	h.exec(`ALTER TABLE routed_billing_charges RENAME TO routed_billing_charges_hidden`)
	h.exec(`INSERT INTO promo_credit_charges (account_id, request_id, source_type, gross_credits, promo_credits, usdc_credits, created_at_utc)
		VALUES ('acct_r', 'req_r', 'routed', 500, 100, 400, '2026-12-20T10:00:00Z')`)
	h.exec(`ALTER TABLE routed_billing_charges_hidden RENAME TO routed_billing_charges`)

	h.exec(`ALTER TABLE promo_credit_charges RENAME TO promo_credit_charges_hidden`)
	h.exec(`INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day,
		prompt_tokens, completion_tokens, cached_prompt_tokens, prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok,
		completion_rate_per_mtok, global_multiplier_ppm, gross_credits, operator_credits, settle_reason, charged_at, unlimited_applied)
		VALUES ('hr', 'req_r', 'acct_r', 'm', 'm', 'prepaid', '2026-12-20', 10, 5, 0, 1000000, 0, 2000000, 1000000, 500, 500, 'ok', '2026-12-20T10:00:00Z', 0)`)
	h.exec(`ALTER TABLE promo_credit_charges_hidden RENAME TO promo_credit_charges`)

	if err := h.store.ensureRoutedChargeRollups(context.Background()); err != nil {
		t.Fatalf("drain after renames: %v", err)
	}
	assertRollupMatchesExpected(t, h.store.db)
}

func TestRoutedChargeRollupBackfillPromoPassDrivesFromPromoTable(t *testing.T) {
	h := newRCRTestHarness(t)
	rows, err := h.store.db.Query(`EXPLAIN QUERY PLAN
		SELECT substr(r.charged_at, 1, 13), r.account_id
		  FROM promo_credit_charges p
		 CROSS JOIN routed_billing_charges r
		 WHERE p.source_type = 'routed' AND p.promo_credits > 0
		   AND r.account_id = p.account_id AND r.request_id = p.request_id
		   AND r.funding = 'prepaid'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, detail)
	}
	plan := strings.Join(lines, "\n")
	if !strings.Contains(plan, "SEARCH r USING INDEX") || strings.Contains(plan, "SCAN r") {
		t.Fatalf("promo backfill pass must seek routed_billing_charges by index:\n%s", plan)
	}
}
