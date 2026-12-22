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

	admitAndClose := func(reqID, normModel, funding string, promptTok, compTok int64, at time.Time) {
		t.Helper()
		maxPrompt := promptTok
		if maxPrompt <= 0 {
			maxPrompt = 100
		}
		hold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			RequestID: reqID, AccountID: "acct_rcr", Model: "m-raw", NormalizedModel: normModel,
			Funding: funding, Day: at.Format("2006-01-02"),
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
	admitAndClose("req_full", "m/norm", RoutedFundingPrepaid, 200, 0, now)
	// 2. Partial promo (100 promo + 400 cash = 500 credits).
	admitAndClose("req_part", "m/norm", RoutedFundingPrepaid, 500, 0, now.Add(time.Minute))
	// 3. Pure cash (300 credits, no promo).
	admitAndClose("req_cash", "m/norm", RoutedFundingPrepaid, 300, 0, now.Add(2*time.Hour))
	// 4. Zero-cost prepaid charge.
	admitAndClose("req_zero", "m/norm", RoutedFundingPrepaid, 0, 0, now.Add(2*time.Hour+time.Minute))
	// 5. Allowance-funded charge (seeded via direct settle helper).
	h.settleDirect("routed_billing_charges", "routed", "acct_rcr", "req_allow", RoutedFundingAllowance, 200, 0, now.Add(2*time.Hour+2*time.Minute))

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

	// Direct check on non-prepaid applyRoutedChargePromoRollupTx is a no-op.
	if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return applyRoutedChargePromoRollupTx(ctx, conn, now.Format(time.RFC3339Nano), "acct_rcr", "", "m-raw", RoutedFundingAllowance, 0, 0, false, 100, 100)
	}); err != nil {
		t.Fatalf("non-prepaid apply: %v", err)
	}

	// promoPreexisted sets force_rebuild = 1 instead of silently drifting.
	if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return applyRoutedChargePromoRollupTx(ctx, conn, now.Format(time.RFC3339Nano), "acct_rcr", "m/norm", "m-raw", RoutedFundingPrepaid, 0, 1, true, 100, 50)
	}); err != nil {
		t.Fatalf("preexisted apply: %v", err)
	}
	force, err := getRCRMetaTx(ctx, store.db, "force_rebuild")
	if err != nil || force != 1 {
		t.Fatalf("force_rebuild=%d err=%v want 1", force, err)
	}
}

func TestRoutedChargeRollupsChunkedBackfillConcurrentWriteAndPendingDrain(t *testing.T) {
	h := newRCRTestHarness(t)
	ctx := context.Background()
	stamp := time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339Nano)
	day := stamp[:10]

	oldCB, oldPB, oldDB := rcrBackfillChargeBatch, rcrBackfillPromoBatch, rcrPendingDrainBatch
	rcrBackfillChargeBatch, rcrBackfillPromoBatch, rcrPendingDrainBatch = 2, 2, 1
	t.Cleanup(func() {
		rcrBackfillChargeBatch, rcrBackfillPromoBatch, rcrPendingDrainBatch = oldCB, oldPB, oldDB
	})

	// Drop triggers to simulate pre-rollup rows, including a row whose promo_credits
	// exceeds r.gross_credits so Phase B's MIN(promo, gross) clamp is proven.
	for _, tr := range routedChargeRollupTriggers() {
		h.exec(`DROP TRIGGER IF EXISTS ` + tr.name)
	}
	h.exec(`INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day,
		prompt_tokens, completion_tokens, cached_prompt_tokens, prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok,
		completion_rate_per_mtok, global_multiplier_ppm, gross_credits, operator_credits, settle_reason, charged_at, unlimited_applied)
		VALUES
		('h1', 'r1', 'acct_a', 'raw-m', '', 'prepaid', ?, 100, 50, 20, 1000000, 0, 2000000, 1000000, 1000, 1000, 'ok', ?, 0),
		('h2', 'r2', 'acct_a', 'raw-m', 'norm/m', 'prepaid', ?, 200, 100, 0, 1000000, 0, 2000000, 1000000, 600, 600, 'ok', ?, 0),
		('h3', 'r3', 'acct_a', 'raw-m', 'norm/m', 'allowance', ?, 50, 10, 0, 1000000, 0, 2000000, 1000000, 999, 999, 'ok', ?, 0),
		('h4', 'r4', 'acct_b', 'm', 'm', 'prepaid', ?, 10, 5, 0, 1000000, 0, 2000000, 1000000, 400, 400, 'ok', ?, 0),
		('h5', 'r5', 'acct_b', 'm', 'm', 'prepaid', ?, 20, 10, 0, 1000000, 0, 2000000, 1000000, 0, 0, 'ok', ?, 1)`,
		day, stamp, day, stamp, day, stamp, day, stamp, day, stamp)
	h.exec(`INSERT INTO promo_credit_charges (account_id, request_id, source_type, gross_credits, promo_credits, usdc_credits, created_at_utc) VALUES
		('acct_a', 'r1', 'routed', 1000, 1000, 0, ?),
		('acct_a', 'r2', 'routed', 600, 200, 400, ?),
		('acct_b', 'r4', 'routed', 900, 900, 0, ?)`, stamp, stamp, stamp)

	// Reinstall triggers via ensureRoutedChargeRollups: O(1) reset leaves backfill_complete = 0.
	if err := h.store.ensureRoutedChargeRollups(ctx); err != nil {
		t.Fatalf("reset: %v", err)
	}
	if complete, err := getRCRMetaTx(ctx, h.store.db, "backfill_complete"); err != nil || complete != 0 {
		t.Fatalf("backfill_complete=%d err=%v want 0 before stepping", complete, err)
	}

	// Step once (first 2 charges), insert a live charge mid-backfill, then finish.
	more, err := h.store.BackfillRoutedChargeRollupsStep(ctx)
	if err != nil || !more {
		t.Fatalf("first step more=%t err=%v want true/nil", more, err)
	}
	h.exec(`INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day,
		prompt_tokens, completion_tokens, cached_prompt_tokens, prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok,
		completion_rate_per_mtok, global_multiplier_ppm, gross_credits, operator_credits, settle_reason, charged_at, unlimited_applied)
		VALUES ('h6', 'r6', 'acct_c', 'm', 'm', 'prepaid', ?, 30, 10, 0, 1000000, 0, 2000000, 1000000, 500, 500, 'ok', ?, 0)`,
		day, stamp)
	h.exec(`INSERT INTO promo_credit_charges (account_id, request_id, source_type, gross_credits, promo_credits, usdc_credits, created_at_utc)
		VALUES ('acct_c', 'r6', 'routed', 500, 150, 350, ?)`, stamp)

	if err := h.store.BackfillRoutedChargeRollupsSync(ctx); err != nil {
		t.Fatalf("BackfillRoutedChargeRollupsSync: %v", err)
	}
	assertRollupMatchesExpected(t, h.store.db)

	drift, err := h.store.CheckRoutedChargeRollups(ctx)
	if err != nil {
		t.Fatalf("CheckRoutedChargeRollups: %v", err)
	}
	if drift.MissingTriggers != 0 || drift.ForceRebuild || !drift.BackfillComplete || drift.PendingRows != 0 || drift.DriftedDays != 0 {
		t.Fatalf("unexpected drift after backfill: %+v", drift)
	}

	// Updating promo_credits triggers pending drain (bounded batch of 1).
	h.exec(`UPDATE promo_credit_charges SET promo_credits = 600, usdc_credits = 0 WHERE account_id = 'acct_a' AND request_id = 'r2'`)
	h.exec(`UPDATE promo_credit_charges SET promo_credits = 150, usdc_credits = 450 WHERE account_id = 'acct_a' AND request_id = 'r2'`)
	if err := h.store.BackfillRoutedChargeRollupsSync(ctx); err != nil {
		t.Fatalf("drain after update: %v", err)
	}
	assertRollupMatchesExpected(t, h.store.db)

	// Anomalous pending row (p.gross_credits != r.gross_credits) flags force_rebuild = 1 and rebuilds cleanly.
	h.exec(`UPDATE promo_credit_charges SET gross_credits = 950, promo_credits = 500, usdc_credits = 450 WHERE account_id = 'acct_b' AND request_id = 'r4'`)
	if err := h.store.BackfillRoutedChargeRollupsSync(ctx); err != nil {
		t.Fatalf("drain + rebuild after anomaly: %v", err)
	}
	assertRollupMatchesExpected(t, h.store.db)

	// rcr1_rbc_upd (non-key token update) updates rollups in place without force_rebuild.
	h.exec(`DROP TRIGGER routed_billing_charges_no_update`)
	h.exec(`UPDATE routed_billing_charges SET prompt_tokens = 250 WHERE request_id = 'r2'`)
	if force, err := getRCRMetaTx(ctx, h.store.db, "force_rebuild"); err != nil || force != 0 {
		t.Fatalf("non-key token update should not set force_rebuild: %d %v", force, err)
	}
	assertRollupMatchesExpected(t, h.store.db)

	// rcr1_rbc_upd_key (gross_credits change) sets force_rebuild = 1.
	h.exec(`UPDATE routed_billing_charges SET gross_credits = 700, operator_credits = 700 WHERE request_id = 'r2'`)
	if force, err := getRCRMetaTx(ctx, h.store.db, "force_rebuild"); err != nil || force != 1 {
		t.Fatalf("gross_credits update should set force_rebuild: %d %v", force, err)
	}
	if err := h.store.BackfillRoutedChargeRollupsSync(ctx); err != nil {
		t.Fatalf("rebuild after gross update: %v", err)
	}
	assertRollupMatchesExpected(t, h.store.db)

	// rcr1_rbc_del of a prepaid charge with gross > 0 sets force_rebuild = 1.
	h.exec(`DROP TRIGGER routed_billing_charges_no_delete`)
	h.exec(`DELETE FROM routed_billing_charges WHERE request_id = 'r6'`)
	if force, err := getRCRMetaTx(ctx, h.store.db, "force_rebuild"); err != nil || force != 1 {
		t.Fatalf("delete prepaid charge should set force_rebuild: %d %v", force, err)
	}
	if err := h.store.BackfillRoutedChargeRollupsSync(ctx); err != nil {
		t.Fatalf("rebuild after charge delete: %v", err)
	}
	assertRollupMatchesExpected(t, h.store.db)

	// rcr1_pcc_del fires even after promo_credits was lowered to 0.
	h.exec(`UPDATE promo_credit_charges SET promo_credits = 0, usdc_credits = 600 WHERE account_id = 'acct_a' AND request_id = 'r2'`)
	h.exec(`DROP TRIGGER plt1_pcc_del_guard`)
	h.exec(`DELETE FROM promo_credit_charges WHERE account_id = 'acct_a' AND request_id = 'r2'`)
	if force, err := getRCRMetaTx(ctx, h.store.db, "force_rebuild"); err != nil || force != 1 {
		t.Fatalf("delete zero-promo routed row should set force_rebuild: %d %v", force, err)
	}
	if err := h.store.BackfillRoutedChargeRollupsSync(ctx); err != nil {
		t.Fatalf("rebuild after promo delete: %v", err)
	}
	assertRollupMatchesExpected(t, h.store.db)

	// Retention pruning deletes only hourly rows strictly older than cutoff.
	h.exec(`INSERT INTO routed_charge_hourly_rollup (hour_utc, account_id, model, funding, unlimited_applied, requests)
		VALUES ('2025-01-01T00', 'acct_old', 'm', 'prepaid', 0, 1)`)
	pruned, err := h.store.PruneRoutedChargeHourlyRollupBatch(ctx, "2025-06-01T00")
	if err != nil || pruned != 1 {
		t.Fatalf("pruned=%d err=%v want 1", pruned, err)
	}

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

	if err := h.store.BackfillRoutedChargeRollupsSync(context.Background()); err != nil {
		t.Fatalf("drain after renames: %v", err)
	}
	assertRollupMatchesExpected(t, h.store.db)
}

func TestEnsureRoutedChargeRollupIndexesIdempotent(t *testing.T) {
	h := newRCRTestHarness(t)
	ctx := context.Background()
	if err := EnsureRoutedChargeRollupIndexes(ctx, h.store.db); err != nil {
		t.Fatalf("first EnsureRoutedChargeRollupIndexes: %v", err)
	}
	if err := EnsureRoutedChargeRollupIndexes(ctx, h.store.db); err != nil {
		t.Fatalf("second EnsureRoutedChargeRollupIndexes: %v", err)
	}
	for _, idx := range []string{"idx_routed_charges_account_charged_at", "idx_media_charges_charged_at"} {
		var n int
		if err := h.store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, idx).Scan(&n); err != nil || n != 1 {
			t.Fatalf("expected index %s present (n=%d err=%v)", idx, n, err)
		}
	}
}
