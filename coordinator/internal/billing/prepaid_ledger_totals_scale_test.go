package billing

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/requestlog"
)

// TestPrepaidLedgerTotalsBackfillScale measures the one-time totals build on
// a large synthetic money DB. It is skipped unless
// MALIBU_PLT_SCALE_ROWS (routed charge rows) is set, e.g.
//
//	MALIBU_PLT_SCALE_ROWS=10000000 go test ./internal/billing -run BackfillScale -v -timeout 2h
//
// Every prepaid routed charge gets a promo_credit_charges row, as the
// pre-counter binary wrote; MALIBU_PLT_SCALE_DIR keeps the database on a
// chosen disk.
func TestPrepaidLedgerTotalsBackfillScale(t *testing.T) {
	rows, _ := strconv.Atoi(os.Getenv("MALIBU_PLT_SCALE_ROWS"))
	if rows <= 0 {
		t.Skip("set MALIBU_PLT_SCALE_ROWS to run")
	}
	dir := os.Getenv("MALIBU_PLT_SCALE_DIR")
	if dir == "" {
		dir = t.TempDir()
	}
	path := filepath.Join(dir, "plt-scale.db")
	_ = os.Remove(path)
	reqStore, err := requestlog.OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reqStore.Close()
	store, err := NewStore(reqStore.DB())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	exec := func(what, q string, args ...any) {
		t.Helper()
		start := time.Now()
		if _, err := store.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		t.Logf("%s: %s", what, time.Since(start).Round(time.Millisecond))
	}
	const accounts = 20000
	// Seed without the counter triggers, as a pre-counter database.
	for _, tr := range prepaidLedgerTotalsTriggers() {
		exec("drop "+tr.name, `DROP TRIGGER `+tr.name)
	}
	exec("drop totals", `DROP TABLE prepaid_ledger_totals`)
	exec("drop meta", `DROP TABLE prepaid_ledger_totals_meta`)
	// Account i%accounts with a skew: every 7th row goes to acct-heavy.
	exec("routed_billing_charges", `
WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?1)
INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day,
    prompt_tokens, completion_tokens, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm,
    provider_share_bps, gross_credits, provider_credits, operator_credits, settle_reason, charged_at)
SELECT printf('rh_%032x', i), printf('chatcmpl-%032x', i),
       CASE WHEN i % 7 = 0 THEN 'acct-heavy' ELSE 'github:' || (i % ?2) END,
       'deepseek/deepseek-v4.1-flash-uncensored', 'deepseek/deepseek-v4.1-flash-uncensored',
       CASE WHEN i % 20 < 17 THEN 'prepaid' ELSE 'allowance' END, '2026-12-' || printf('%02d', 1 + i % 18),
       1000 + i % 9000, 200 + i % 3000, 150000, 600000, 1000000, 0, 100 + i % 5000, 0, 100 + i % 5000,
       'completed', '2026-12-18T00:00:00.000000000Z'
  FROM n`, rows, accounts)
	exec("promo_credit_charges", `
INSERT INTO promo_credit_charges (account_id, request_id, source_type, gross_credits, promo_credits, usdc_credits, created_at_utc)
SELECT account_id, request_id, 'routed', gross_credits,
       CASE WHEN charge_id % 20 = 0 THEN gross_credits / 2 ELSE 0 END,
       gross_credits - CASE WHEN charge_id % 20 = 0 THEN gross_credits / 2 ELSE 0 END, charged_at
  FROM routed_billing_charges WHERE funding = 'prepaid'`)
	exec("routed_charge_suppliers", `
INSERT INTO routed_charge_suppliers (charge_id, hold_id, request_id, supplier_offer_id, eligible_usdc_credits, created_at)
SELECT charge_id, hold_id, request_id, 'offer', gross_credits / 2, charged_at FROM routed_billing_charges WHERE charge_id % 50 = 0`)
	exec("affiliate_ledger", `
INSERT INTO affiliate_ledger (referrer_account_id, referred_account_id, source_type, source_ref_id, paid_spend_credits,
    net_margin_credits, rate_bps, commission_credits, tier_at_accrual, status, accrued_at_utc, mature_at_utc)
SELECT 'referrer', account_id, 'routed', 'routed:' || charge_id, gross_credits, 0, 0, 0, 'starter', 'pending', charged_at, charged_at
  FROM routed_billing_charges WHERE charge_id % 25 = 0 AND funding = 'prepaid'`)
	exec("prepaid_payments", `
WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?1)
INSERT INTO prepaid_payments (payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before, status, created_at_utc)
SELECT printf('0x%040x', i), 'n', 'github:' || i, '0xpay', 10000000, 1, 0, 'credited', '2026-12-01T00:00:00Z' FROM n`, accounts)
	exec("media_billing_charges", `
WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?1)
INSERT INTO media_billing_charges (hold_id, request_id, account_id, model, kind, size, funding, day,
    held_units, billed_units, unit_credits, bound_credits, gross_credits, refunded_credits, operator_credits, outcome, charged_at)
SELECT printf('mh_%032x', i), printf('img-%032x', i), 'github:' || (i % ?2), 'img', 'image', '1024x1024', 'prepaid', '2026-12-18',
       1, 1, 40000, 40000, 40000, 0, 40000, 'succeeded', '2026-12-18T00:00:00Z' FROM n`, rows/50, accounts)
	exec("analyze", `ANALYZE`)
	exec("checkpoint", `PRAGMA wal_checkpoint(TRUNCATE)`)
	if fi, err := os.Stat(path); err == nil {
		t.Logf("db size before build: %.2f GiB", float64(fi.Size())/(1<<30))
	}

	start := time.Now()
	if err := store.ensurePrepaidLedgerTotals(ctx); err != nil {
		t.Fatal(err)
	}
	t.Logf("BACKFILL (one write transaction): %s for %d routed charge rows", time.Since(start).Round(time.Millisecond), rows)

	start = time.Now()
	drift, err := store.CheckPrepaidLedgerTotals(ctx)
	if err != nil || drift.Drifted != 0 {
		t.Fatalf("drift after backfill: %+v %v", drift, err)
	}
	t.Logf("drift check (read snapshot): %s, accounts=%d", time.Since(start).Round(time.Millisecond), drift.Accounts)

	for _, acct := range []string{"acct-heavy", "github:1"} {
		start = time.Now()
		want, err := referencePrepaidBalance(ctx, store.db, acct)
		if err != nil {
			t.Fatal(err)
		}
		old := time.Since(start)
		start = time.Now()
		got, err := prepaidBalance(ctx, store.db, acct)
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("%s: balance %+v, old sum %+v", acct, got, want)
		}
		t.Logf("prepaidBalance(%s): old sums %s, counters %s", acct, old.Round(time.Microsecond), time.Since(start).Round(time.Microsecond))
	}
}
