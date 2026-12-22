package explorer

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
)

const usd = int64(1_000_000)

func seedSales(t *testing.T, db *sql.DB, now time.Time) {
	t.Helper()
	ctx := context.Background()
	stamp := func(d time.Duration) string { return now.Add(-d).UTC().Format(time.RFC3339Nano) }
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("seed: %v\n%s", err, q)
		}
	}
	pay := `INSERT INTO prepaid_payments (payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before,
		status, tx_hash, created_at_utc, checked_at_utc, closed_at_utc) VALUES (?, ?, ?, 'pay_to', ?, 0, 0, ?, ?, ?, ?, ?)`
	for _, p := range []struct {
		payer, nonce, account string
		amount                int64
		status                string
		ago                   time.Duration
	}{
		{"stripe", "stripe:pi_1", "acct_a", 20 * usd, "credited", 5 * time.Minute},
		{"0xabc", "tx:0xdead", "acct_b", 50 * usd, "credited", 48 * time.Hour},
		{"0xabc", "0x1234", "acct_a", 10 * usd, "credited", 10 * 24 * time.Hour},
		{"tpayer", "tx:tron1", "acct_c", 5 * usd, "credited", 40 * 24 * time.Hour},
		{"mystery", "m1", "acct_d", 2 * usd, "credited", time.Hour},
		{"stripe", "stripe:pi_2", "acct_internal", 999 * usd, "credited", time.Minute},
		{"0xabc", "0x9999", "acct_b", 7 * usd, "pending", time.Minute},
	} {
		closed := any(nil)
		if p.status == "credited" {
			closed = stamp(p.ago)
		}
		exec(pay, p.payer, p.nonce, p.account, p.amount, p.status, "tx_"+p.nonce, stamp(p.ago), stamp(p.ago), closed)
	}
	exec(`INSERT INTO prepaid_stripe_payments (payment_intent_id, account_id, source, credited_credits,
		refunded_credits, created_at_utc, updated_at_utc) VALUES ('pi_1', 'acct_a', 'checkout', ?, ?, ?, ?)`,
		20*usd, 4*usd, stamp(5*time.Minute), stamp(time.Minute))
	exec(`INSERT INTO prepaid_stripe_disputes (dispute_id, payment_intent_id, account_id, amount_credits,
		shortfall_credits, status, created_at_utc, updated_at_utc) VALUES ('dp_1', 'pi_1', 'acct_a', ?, ?, 'open', ?, ?)`,
		3*usd, 1*usd, stamp(0), stamp(0))
	for _, b := range []struct {
		account     string
		paid, spent int64
	}{{"acct_a", 30 * usd, 12 * usd}, {"acct_b", 50 * usd, 5 * usd}, {"acct_c", 5 * usd, 5 * usd}, {"acct_internal", 999 * usd, usd}, {"acct_free", 0, 0}} {
		exec(`INSERT INTO prepaid_balances (account_id, paid_credits, spent_credits) VALUES (?, ?, ?)
			ON CONFLICT(account_id) DO UPDATE SET paid_credits = excluded.paid_credits, spent_credits = excluded.spent_credits`,
			b.account, b.paid, b.spent)
	}
	hold := `INSERT INTO prepaid_holds (account_id, request_id, model, bound_credits, after_credit_id, status,
		charged_credits, created_at_utc, process_epoch) VALUES (?, ?, ?, 0, 0, ?, ?, ?, 'e')`
	exec(hold, "acct_a", "r1", "qwen3-coder", "charged", 2*usd, stamp(30*time.Minute))
	exec(hold, "acct_b", "r2", "qwen3-coder", "charged", usd, stamp(3*time.Hour))
	exec(hold, "acct_b", "r3", "gemma-4", "charged", usd/2, stamp(5*time.Hour))
	exec(hold, "acct_a", "r4", "gemma-4", "active", 0, stamp(time.Minute))
	exec(hold, "acct_internal", "r5", "gemma-4", "charged", 7*usd, stamp(time.Minute))
	exec(hold, "acct_a", "r6", "old", "charged", 9*usd, stamp(72*time.Hour))

	routed := `INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day,
		prompt_tokens, completion_tokens, cached_prompt_tokens, prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok,
		completion_rate_per_mtok, global_multiplier_ppm, gross_credits, operator_credits, settle_reason, charged_at)
		VALUES (?, ?, ?, ?, ?, 'prepaid', ?, 1000, 500, 0, 1000000, 0, 2000000, 1000000, ?, ?, 'ok', ?)`
	exec(routed, "rh_1", "rr_1", "acct_a", "deepseek-v4.1-flash", "deepseek/deepseek-v4.1-flash",
		now.UTC().Format("2006-01-02"), 4*usd, 4*usd, stamp(2*time.Hour))
	exec(`INSERT INTO promo_credit_charges (account_id, request_id, source_type, gross_credits, promo_credits, usdc_credits, created_at_utc)
		VALUES ('acct_a', 'rr_1', 'routed', ?, ?, ?, ?)`, 4*usd, usd, 3*usd, stamp(2*time.Hour))
	exec(routed, "rh_2", "rr_2", "acct_internal", "deepseek-v4.1-flash", "deepseek/deepseek-v4.1-flash",
		now.UTC().Format("2006-01-02"), 11*usd, 11*usd, stamp(time.Hour))

	media := `INSERT INTO media_billing_charges (hold_id, request_id, account_id, model, kind, size, quality, funding, day,
		held_units, billed_units, unit_credits, bound_credits, gross_credits, refunded_credits,
		provider_share_bps, provider_credits, operator_credits, outcome, charged_at)
		VALUES (?, ?, ?, 'gpt-image-2', 'image', '1024x1024', 'standard', 'prepaid', ?, 1, 1, ?, ?, ?, 0, 0, 0, ?, 'succeeded', ?)`
	exec(media, "mh_1", "mr_1", "acct_b", now.UTC().Format("2006-01-02"), 2*usd, 2*usd, 2*usd, 2*usd, stamp(4*time.Hour))
	exec(`INSERT INTO promo_credit_charges (account_id, request_id, source_type, gross_credits, promo_credits, usdc_credits, created_at_utc)
		VALUES ('acct_b', 'mr_1', 'media', ?, ?, ?, ?)`, 2*usd, usd/2, usd+usd/2, stamp(4*time.Hour))

	// Must not change prepaid spend: an allowance-funded routed charge, and a
	// failed prepaid media attempt (the schema forces its gross to 0). Billing
	// writes routed/media promo rows only for prepaid charges, so none here.
	exec(`INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day,
		prompt_tokens, completion_tokens, cached_prompt_tokens, prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok,
		completion_rate_per_mtok, global_multiplier_ppm, gross_credits, operator_credits, settle_reason, charged_at)
		VALUES ('rh_3', 'rr_3', 'acct_a', 'm', 'm', 'allowance', ?, 1000, 500, 0, 1000000, 0, 2000000, 1000000, ?, ?, 'ok', ?)`,
		now.UTC().Format("2006-01-02"), 3*usd, 3*usd, stamp(time.Hour))
	exec(`INSERT INTO media_billing_charges (hold_id, request_id, account_id, model, kind, size, quality, funding, day,
		held_units, billed_units, unit_credits, bound_credits, gross_credits, refunded_credits,
		provider_share_bps, provider_credits, operator_credits, outcome, charged_at)
		VALUES ('mh_2', 'mr_2', 'acct_b', 'gpt-image-2', 'image', '1024x1024', 'standard', 'prepaid', ?, 1, 0, ?, ?, 0, ?, 0, 0, 0, 'failed', ?)`,
		now.UTC().Format("2006-01-02"), 2*usd, 2*usd, 2*usd, stamp(time.Hour))

	plan := `INSERT INTO plan_subscriptions (account_id, tier, price_credits, wholesale_tier, daily_bonus_tokens,
		started_at_utc, expires_at_utc, auto_renew, status, updated_at_utc)
		VALUES (?, ?, ?, 't1', 0, ?, ?, 0, 'active', ?)`
	exec(plan, "acct_a", "builder", 19*usd, stamp(24*time.Hour), stamp(-29*24*time.Hour), stamp(24*time.Hour))
	exec(plan, "acct_internal", "pro", 49*usd, stamp(24*time.Hour), stamp(-29*24*time.Hour), stamp(24*time.Hour))

	// An Unlimited fee revoked with the whole fee restored to PAYG nets to
	// zero spend, in both Sales and billing's prepaidBalance.
	exec(`INSERT INTO plan_fee_charges (id, account_id, tier, event_type, model, price_credits, period_start_ms, period_end_ms, created_at_utc)
		VALUES (9001, 'acct_a', 'unlimited', 'subscribe', 'deepseek/deepseek-v4.1-flash', ?, ?, ?, ?)`,
		25*usd, now.Add(-time.Hour).UnixMilli(), now.Add(29*24*time.Hour).UnixMilli(), stamp(time.Hour))
	exec(`INSERT INTO plan_fee_revocations (charge_id, account_id, reason, restore_credits, actor, created_at_utc)
		VALUES (9001, 'acct_a', 'operator_convert_payg', ?, 'operator', ?)`, 25*usd, stamp(time.Hour/2))
}

func sumField(t *testing.T, rows []any, field string, match func(map[string]any) bool) float64 {
	t.Helper()
	total := 0.0
	for _, r := range rows {
		m := r.(map[string]any)
		if match == nil || match(m) {
			total += m[field].(float64)
		}
	}
	return total
}

func TestSalesSummaryAggregatesPrepaidRails(t *testing.T) {
	h, db := newTestExplorer(t, nil)
	seedSales(t, db, time.Now())
	resp := requestExplorer(t, h, http.MethodGet, "/admin/explorer/sales?days=30&spend_hours=24&exclude_account=acct_internal", "operator-key")
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	body := decodeObject(t, resp)
	if strings.Contains(resp.Body.String(), "acct_internal") || strings.Contains(resp.Body.String(), "tx_") {
		t.Fatalf("excluded account or tx hash leaked: %s", resp.Body.String())
	}
	daily := body["daily_payments"].([]any)
	byRail := map[string]float64{}
	for _, r := range daily {
		m := r.(map[string]any)
		byRail[m["rail"].(string)] += m["credits"].(float64)
	}
	want := map[string]float64{"card": float64(20 * usd), "usdc_direct": float64(50 * usd), "x402": float64(10 * usd), "other": float64(2 * usd)}
	if len(byRail) != len(want) {
		t.Fatalf("rails=%v want %v", byRail, want)
	}
	for k, v := range want {
		if byRail[k] != v {
			t.Fatalf("rail %s=%v want %v (all %v)", k, byRail[k], v, byRail)
		}
	}
	if got := sumField(t, body["daily_refunds"].([]any), "refunded_credits", nil); got != float64(4*usd) {
		t.Fatalf("refunds=%v", got)
	}
	// acct_a first paid 10d ago, acct_b 2d ago, acct_d 1h ago; acct_c (40d) is outside the window.
	if got := sumField(t, body["new_payers"].([]any), "new_payers", nil); got != 3 {
		t.Fatalf("new payers=%v", got)
	}
	balances := body["balances"].(map[string]any)
	// Base spent_credits (12 + 5 + 5 = 22 USD) + net routed (4 - 1 = 3 USD) + net media (2 - 0.5 = 1.5 USD) = 26.5 USD
	if balances["accounts"] != float64(4) || balances["paying_accounts"] != float64(3) ||
		balances["paid_credits"] != float64(85*usd) || balances["spent_credits"] != float64(26*usd+usd/2) {
		t.Fatalf("balances=%v", balances)
	}
	spend := body["hourly_spend"].([]any)
	// Fleet holds (3.5 USD) + net routed (3 USD) + net media (1.5 USD) = 8 USD
	if got := sumField(t, spend, "credits", nil); got != float64(8*usd) {
		t.Fatalf("spend=%v rows=%v", got, spend)
	}
	if got := sumField(t, spend, "credits", func(m map[string]any) bool { return m["model"] == "qwen3-coder" }); got != float64(3*usd) {
		t.Fatalf("qwen spend=%v", got)
	}
	if got := sumField(t, spend, "credits", func(m map[string]any) bool { return m["model"] == "deepseek/deepseek-v4.1-flash" }); got != float64(3*usd) {
		t.Fatalf("routed spend=%v", got)
	}
	if got := sumField(t, spend, "credits", func(m map[string]any) bool { return m["model"] == "gpt-image-2" }); got != float64(usd+usd/2) {
		t.Fatalf("media spend=%v", got)
	}
	plans := body["plans"].([]any)
	if len(plans) != 1 || plans[0].(map[string]any)["tier"] != "builder" || plans[0].(map[string]any)["active"] != float64(1) || plans[0].(map[string]any)["price_credits"] != float64(19*usd) {
		t.Fatalf("plans=%v", plans)
	}
	recent := body["recent_payments"].([]any)
	if len(recent) != 5 || recent[0].(map[string]any)["rail"] != "card" {
		t.Fatalf("recent=%v", recent)
	}
	top := body["top_accounts"].([]any)
	if len(top) != 3 || top[0].(map[string]any)["account_id"] != "acct_b" {
		t.Fatalf("top=%v", top)
	}
	disputes := body["disputes"].([]any)
	if len(disputes) != 1 || disputes[0].(map[string]any)["shortfall_credits"] != float64(usd) {
		t.Fatalf("disputes=%v", disputes)
	}
	if body["excluded_accounts"] != float64(1) || body["partial"] != false {
		t.Fatalf("meta: excluded=%v partial=%v", body["excluded_accounts"], body["partial"])
	}

	// Verify Store.Sales balances.spent_credits matches billing.Store.PrepaidBalanceFor
	// summed across all non-excluded accounts (proving zero double-counting).
	bStore, err := billing.NewStore(db)
	if err != nil {
		t.Fatalf("billing.NewStore: %v", err)
	}
	var wantSpent int64
	for _, acct := range []string{"acct_a", "acct_b", "acct_c", "acct_free"} {
		bal, err := bStore.PrepaidBalanceFor(context.Background(), acct)
		if err != nil {
			t.Fatalf("PrepaidBalanceFor(%s): %v", acct, err)
		}
		wantSpent += bal.SpentCredits
	}
	if balances["spent_credits"] != float64(wantSpent) {
		t.Fatalf("balances.spent_credits=%v want sum(PrepaidBalanceFor)=%v", balances["spent_credits"], wantSpent)
	}
}

func TestSalesWithoutExclusionCountsEveryAccount(t *testing.T) {
	h, db := newTestExplorer(t, nil)
	seedSales(t, db, time.Now())
	resp := requestExplorer(t, h, http.MethodGet, "/admin/explorer/sales", "operator-key")
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	body := decodeObject(t, resp)
	if got := sumField(t, body["daily_payments"].([]any), "credits", nil); got != float64(1081*usd) {
		t.Fatalf("gross=%v", got)
	}
	// The 40-day-old Tron deposit is classified as tron, not other.
	wide := decodeObject(t, requestExplorer(t, h, http.MethodGet, "/admin/explorer/sales?days=60", "operator-key"))
	if got := sumField(t, wide["daily_payments"].([]any), "credits", func(m map[string]any) bool { return m["rail"] == "tron" }); got != float64(5*usd) {
		t.Fatalf("tron=%v rows=%v", got, wide["daily_payments"])
	}
	if body["window"].(map[string]any)["days"] != float64(salesDefaultDays) {
		t.Fatalf("window=%v", body["window"])
	}
}

func TestSalesBalancesMatchesLegacyQueryAndPrepaidBalance(t *testing.T) {
	h, db := newTestExplorer(t, nil)
	now := time.Now().UTC()
	stamp := now.Format(time.RFC3339Nano)
	day := now.Format("2006-01-02")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(context.Background(), q, args...); err != nil {
			t.Fatalf("exec: %v\n%s", err, q)
		}
	}

	// Seed accounts with prepaid/allowance routed charges, partial and full
	// promo charges (promo_credits <= gross_credits enforced by
	// CHECK(promo_credits + usdc_credits = gross_credits) and usdc_credits >= 0),
	// succeeded/failed/cancelled/timed_out media charges, and plan fee revocation.
	exec(`INSERT INTO prepaid_balances (account_id, paid_credits, spent_credits) VALUES
		('acct_mix', 100000000, 1000000),
		('acct_media_fail', 50000000, 0)`)
	exec(`INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day,
		prompt_tokens, completion_tokens, cached_prompt_tokens, prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok,
		completion_rate_per_mtok, global_multiplier_ppm, gross_credits, operator_credits, settle_reason, charged_at) VALUES
		('rh_full_promo', 'rr_full_promo', 'acct_mix', 'm', 'm', 'prepaid', ?, 10, 10, 0, 1000, 0, 1000, 1000000, 500000, 500000, 'ok', ?),
		('rh_part_promo', 'rr_part_promo', 'acct_mix', 'm', 'm', 'prepaid', ?, 10, 10, 0, 1000, 0, 1000, 1000000, 900000, 900000, 'ok', ?),
		('rh_allow', 'rr_allow', 'acct_mix', 'm', 'm', 'allowance', ?, 10, 10, 0, 1000, 0, 1000, 1000000, 777000, 777000, 'ok', ?)`,
		day, stamp, day, stamp, day, stamp)
	exec(`INSERT INTO promo_credit_charges (account_id, request_id, source_type, gross_credits, promo_credits, usdc_credits, created_at_utc) VALUES
		('acct_mix', 'rr_full_promo', 'routed', 500000, 500000, 0, ?),
		('acct_mix', 'rr_part_promo', 'routed', 900000, 300000, 600000, ?)`,
		stamp, stamp)
	exec(`INSERT INTO media_billing_charges (hold_id, request_id, account_id, model, kind, size, quality, funding, day,
		held_units, billed_units, unit_credits, bound_credits, gross_credits, refunded_credits,
		provider_share_bps, provider_credits, operator_credits, outcome, charged_at) VALUES
		('mh_ok', 'mr_ok', 'acct_mix', 'img', 'image', '1024x1024', 'standard', 'prepaid', ?, 1, 1, 400000, 400000, 400000, 0, 0, 0, 400000, 'succeeded', ?),
		('mh_fail', 'mr_fail', 'acct_media_fail', 'img', 'image', '1024x1024', 'standard', 'prepaid', ?, 1, 0, 400000, 400000, 0, 400000, 0, 0, 0, 'failed', ?),
		('mh_cancel', 'mr_cancel', 'acct_media_fail', 'img', 'image', '1024x1024', 'standard', 'prepaid', ?, 1, 0, 400000, 400000, 0, 400000, 0, 0, 0, 'cancelled', ?),
		('mh_timeout', 'mr_timeout', 'acct_media_fail', 'img', 'image', '1024x1024', 'standard', 'prepaid', ?, 1, 0, 400000, 400000, 0, 400000, 0, 0, 0, 'timed_out', ?)`,
		day, stamp, day, stamp, day, stamp, day, stamp)
	exec(`INSERT INTO promo_credit_charges (account_id, request_id, source_type, gross_credits, promo_credits, usdc_credits, created_at_utc)
		VALUES ('acct_mix', 'mr_ok', 'media', 400000, 150000, 250000, ?)`, stamp)

	// Differential check against the legacy correlated per-charge query.
	var legacySpent int64
	if err := db.QueryRowContext(context.Background(), `
		SELECT COALESCE(SUM(
			pb.spent_credits
		  + COALESCE((SELECT SUM(MAX(r.gross_credits - COALESCE(p.promo_credits, 0), 0))
		      FROM routed_billing_charges r
		      LEFT JOIN promo_credit_charges p
		        ON p.account_id = r.account_id AND p.request_id = r.request_id AND p.source_type = 'routed'
		      WHERE r.account_id = pb.account_id AND r.funding = 'prepaid'), 0)
		  + COALESCE((SELECT SUM(MAX(m.gross_credits - COALESCE(p.promo_credits, 0), 0))
		      FROM media_billing_charges m
		      LEFT JOIN promo_credit_charges p
		        ON p.account_id = m.account_id AND p.request_id = m.request_id AND p.source_type = 'media'
		      WHERE m.account_id = pb.account_id AND m.funding = 'prepaid' AND m.outcome = 'succeeded'), 0)
		), 0)
		FROM prepaid_balances pb`).Scan(&legacySpent); err != nil {
		t.Fatal(err)
	}

	resp := requestExplorer(t, h, http.MethodGet, "/admin/explorer/sales?days=30&spend_hours=24&include_gateway=false", "operator-key")
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	balances := decodeObject(t, resp)["balances"].(map[string]any)
	// Base 1,000,000 + routed (0 + 600,000) + media (250,000) = 1,850,000
	if balances["spent_credits"] != float64(1850000) || balances["spent_credits"] != float64(legacySpent) {
		t.Fatalf("sales spent_credits=%v legacy=%d want 1850000", balances["spent_credits"], legacySpent)
	}
	bStore, err := billing.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	var billingSpent int64
	for _, acct := range []string{"acct_mix", "acct_media_fail"} {
		bal, err := bStore.PrepaidBalanceFor(context.Background(), acct)
		if err != nil {
			t.Fatal(err)
		}
		billingSpent += bal.SpentCredits
	}
	if balances["spent_credits"] != float64(billingSpent) {
		t.Fatalf("sales spent_credits=%v billing sum=%d", balances["spent_credits"], billingSpent)
	}

	// Simulate an unbackfilled database (triggers dropped before a charge is
	// inserted) and verify billing.NewStore startup backfill restores exact
	// parity in Store.Sales.
	rows, err := db.QueryContext(context.Background(), `SELECT name FROM sqlite_master WHERE type = 'trigger' AND name GLOB 'plt1_*'`)
	if err != nil {
		t.Fatal(err)
	}
	var triggers []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			_ = rows.Close()
			t.Fatal(err)
		}
		triggers = append(triggers, name)
	}
	_ = rows.Close()
	for _, tr := range triggers {
		exec(`DROP TRIGGER ` + tr)
	}
	exec(`INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day,
		prompt_tokens, completion_tokens, cached_prompt_tokens, prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok,
		completion_rate_per_mtok, global_multiplier_ppm, gross_credits, operator_credits, settle_reason, charged_at) VALUES
		('rh_backfill', 'rr_backfill', 'acct_mix', 'm', 'm', 'prepaid', ?, 10, 10, 0, 1000, 0, 1000, 1000000, 250000, 250000, 'ok', ?)`,
		day, stamp)
	if _, err := billing.NewStore(db); err != nil {
		t.Fatal(err)
	}
	resp2 := requestExplorer(t, h, http.MethodGet, "/admin/explorer/sales?days=30&spend_hours=24&include_gateway=false", "operator-key")
	if resp2.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp2.Code, resp2.Body.String())
	}
	afterBackfill := decodeObject(t, resp2)["balances"].(map[string]any)["spent_credits"]
	if afterBackfill != float64(2100000) {
		t.Fatalf("after backfill spent_credits=%v want 2100000", afterBackfill)
	}
}

func TestSalesRequiresBearerAndRejectsBadParams(t *testing.T) {
	h, _ := newTestExplorer(t, nil)
	if resp := requestExplorer(t, h, http.MethodGet, "/admin/explorer/sales", ""); resp.Code != http.StatusUnauthorized {
		t.Fatalf("no bearer status=%d", resp.Code)
	}
	if resp := requestExplorer(t, h, http.MethodPost, "/admin/explorer/sales", "operator-key"); resp.Code != http.StatusNotFound {
		t.Fatalf("POST status=%d want 404", resp.Code)
	}
	for _, q := range []string{
		"include_gateway=maybe",
		"days=0", "days=91", "days=x", "spend_hours=169", "spend_hours=-1",
		"exclude_account=" + "x%27)%20OR%201%3D1%20--",
		"exclude_account=" + strings.Repeat("a", 129),
		"exclude_account=" + manyAccounts(51),
	} {
		resp := requestExplorer(t, h, http.MethodGet, "/admin/explorer/sales?"+q, "operator-key")
		if resp.Code != http.StatusBadRequest {
			t.Fatalf("%s status=%d body=%s", q, resp.Code, resp.Body.String())
		}
	}
}

func manyAccounts(n int) string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = "acct_" + string(rune('a'+i%26)) + string(rune('a'+i/26))
	}
	return strings.Join(ids, ",")
}

func TestSalesEmptyDatabase(t *testing.T) {
	h, _ := newTestExplorer(t, nil)
	resp := requestExplorer(t, h, http.MethodGet, "/admin/explorer/sales", "operator-key")
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	body := decodeObject(t, resp)
	for _, k := range []string{"daily_payments", "daily_refunds", "daily_spend", "new_payers", "recent_payments", "top_accounts", "disputes", "plans", "hourly_spend"} {
		if rows, ok := body[k].([]any); !ok || len(rows) != 0 {
			t.Fatalf("%s=%v", k, body[k])
		}
	}
}

func TestSalesIncludesGatewayBuyersAndMarksPartial(t *testing.T) {
	h, _ := newTestExplorer(t, func(cfg *config.Config) { cfg.Explorer.GatewayBaseURL = "http://gateway.test" })
	h.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"gateway_health":"ok","active_accounts_window":7,"new_accounts_window":3,"active_api_keys":11}`)),
		}, nil
	})}
	body := decodeObject(t, requestExplorer(t, h, http.MethodGet, "/admin/explorer/sales", "operator-key"))
	buyers := body["buyers"].(map[string]any)
	if buyers["new_accounts_window"] != float64(3) || body["partial"] != false {
		t.Fatalf("buyers=%v partial=%v", buyers, body["partial"])
	}

	h.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusBadGateway, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})}
	resp := requestExplorer(t, h, http.MethodGet, "/admin/explorer/sales", "operator-key")
	if resp.Code != http.StatusOK || decodeObject(t, resp)["partial"] != true {
		t.Fatalf("gateway failure should be partial: %d %s", resp.Code, resp.Body.String())
	}
	// include_gateway=0 parses as false: no gateway call, so no partial.
	resp = requestExplorer(t, h, http.MethodGet, "/admin/explorer/sales?include_gateway=0", "operator-key")
	if body := decodeObject(t, resp); body["partial"] != false || len(body["buyers"].(map[string]any)) != 0 {
		t.Fatalf("include_gateway=0 still called the gateway: %s", resp.Body.String())
	}
}

func TestSalesFlagsTruncatedSpendScan(t *testing.T) {
	h, db := newTestExplorer(t, nil)
	seedSales(t, db, time.Now())
	body := decodeObject(t, requestExplorer(t, h, http.MethodGet, "/admin/explorer/sales?spend_hours=24", "operator-key"))
	if body["spend_truncated"] != false || body["partial"] != false {
		t.Fatalf("full scan flagged truncated: truncated=%v partial=%v", body["spend_truncated"], body["partial"])
	}
	window := body["window"].(map[string]any)
	if window["refunds_dated_by"] != "latest_refund" {
		t.Fatalf("window=%v", window)
	}
	if window["top_accounts_days"] != float64(salesTopAccountsDays) || window["recent_payments_limit"] != float64(salesRecentLimit) {
		t.Fatalf("window=%v", window)
	}

	// Seeded holds in rowid order: r1 30m, r2 3h, r3 5h, r4 1m, r5 1m, r6 72h ago.
	// A 2-row window reads r5, r6; the boundary row r4 (1m ago) is inside 24h.
	old := salesHoldsRowWindow
	salesHoldsRowWindow = 2
	t.Cleanup(func() { salesHoldsRowWindow = old })
	body = decodeObject(t, requestExplorer(t, h, http.MethodGet, "/admin/explorer/sales?spend_hours=24", "operator-key"))
	if body["spend_truncated"] != true || body["partial"] != true {
		t.Fatalf("truncated scan not flagged: truncated=%v partial=%v", body["spend_truncated"], body["partial"])
	}

	// A boundary row older than the spend window means nothing in-window was skipped.
	salesHoldsRowWindow = 1
	if _, err := db.Exec(`UPDATE prepaid_holds SET created_at_utc = ? WHERE request_id = 'r5'`,
		time.Now().Add(-100*time.Hour).UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	// Window of 1 reads r6 only; boundary r5 is now 100h old, outside 24h (spend_hours)
	// but still inside 35d (days), so spend_truncated is false while daily_spend_truncated is true.
	body = decodeObject(t, requestExplorer(t, h, http.MethodGet, "/admin/explorer/sales?spend_hours=24", "operator-key"))
	if body["spend_truncated"] != false {
		t.Fatalf("boundary outside spend_hours flagged spend_truncated")
	}
	if body["daily_spend_truncated"] != true {
		t.Fatalf("boundary inside days window not flagged daily_spend_truncated: %v", body["daily_spend_truncated"])
	}
	// With days=2, a 100h-old boundary is outside both windows.
	body = decodeObject(t, requestExplorer(t, h, http.MethodGet, "/admin/explorer/sales?days=2&spend_hours=24", "operator-key"))
	if body["daily_spend_truncated"] != false {
		t.Fatalf("boundary outside days window flagged daily_spend_truncated")
	}
}

func TestSalesSummaryCountsUnlimitedSubscriptionInvoices(t *testing.T) {
	h, db := newTestExplorer(t, nil)
	now := time.Now()
	seedSales(t, db, now)
	inv := `INSERT INTO unlimited_subscription_invoices (stripe_invoice_id, stripe_subscription_id, account_id,
		stripe_customer_id, charge_id, payment_intent_id, amount_cents, created_at_utc) VALUES (?, ?, ?, 'cus', ?, ?, ?, ?)`
	stamp := now.Add(-2 * time.Hour).UTC().Format(time.RFC3339Nano)
	for _, row := range []struct {
		id, account   string
		charge, cents int
	}{
		{"in_1", "acct_e", 11, 2900},
		{"in_2", "acct_f", 12, 100},
		{"in_3", "acct_g", 13, 0},           // $0 trial invoice: not a sale
		{"in_4", "acct_internal", 14, 2900}, // excluded account
		{"in_5", "acct_h", 0, 2900},         // paid but not granted (refunded): not a sale
	} {
		if _, err := db.ExecContext(context.Background(), inv, row.id, "sub_"+row.id, row.account, row.charge, "pi_"+row.id, row.cents, stamp); err != nil {
			t.Fatalf("seed invoice: %v", err)
		}
	}
	resp := requestExplorer(t, h, http.MethodGet, "/admin/explorer/sales?days=30&spend_hours=24&exclude_account=acct_internal", "operator-key")
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	body := decodeObject(t, resp)
	isUnlimited := func(m map[string]any) bool { return m["rail"] == "unlimited_card" }
	if got := sumField(t, body["daily_payments"].([]any), "credits", isUnlimited); got != float64(30*usd) {
		t.Fatalf("unlimited_card credits=%v want %v", got, float64(30*usd))
	}
	if got := sumField(t, body["daily_payments"].([]any), "payments", isUnlimited); got != 2 {
		t.Fatalf("unlimited_card payments=%v want 2", got)
	}
	if got := sumField(t, body["recent_payments"].([]any), "credits", isUnlimited); got != float64(30*usd) {
		t.Fatalf("recent unlimited_card credits=%v", got)
	}
	// acct_e and acct_f are new payers on top of the three prepaid ones.
	if got := sumField(t, body["new_payers"].([]any), "new_payers", nil); got != 5 {
		t.Fatalf("new payers=%v want 5", got)
	}
	if strings.Contains(resp.Body.String(), "acct_internal") || strings.Contains(resp.Body.String(), "acct_h") {
		t.Fatalf("excluded or refunded account leaked")
	}
}

func TestSalesDailyRefundsIncludesUnlimitedMonthlyAndAnnualWithoutDoubleCounting(t *testing.T) {
	h, db := newTestExplorer(t, nil)
	bStore, err := billing.NewStore(db)
	if err != nil {
		t.Fatalf("billing.NewStore: %v", err)
	}
	bStore.SetUnlimitedPlanConfig(config.UnlimitedPlanConfig{
		SalesEnabled:         true,
		RevocationEnabled:    true,
		MaxActiveSubscribers: 100,
	})

	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	tPay := now.Add(-2 * time.Hour)
	tRefund := now.Add(-time.Hour)
	refundDay := tRefund.Format("2006-01-02")

	monthlyCents := billing.UnlimitedMonthlyCentsPerSeat
	annualCents := billing.UnlimitedAnnualCentsPerSeat
	monthlyCredits := monthlyCents * 10_000
	annualCredits := annualCents * 10_000

	// 1. Monthly Unlimited Stripe invoice -> refunded via Stripe webhook.
	if _, err := bStore.MintUnlimitedSubscriptionInvoice(ctx, billing.UnlimitedInvoiceInput{
		InvoiceID:       "in_monthly_1",
		SubscriptionID:  "sub_monthly_1",
		AccountID:       "acct_m1",
		CustomerID:      "cus_m1",
		PaymentIntentID: "pi_monthly_1",
		AmountCents:     monthlyCents,
		Agents:          1,
		SubStatus:       "active",
		CheckoutMode:    billing.UnlimitedModeMonthly,
		PeriodStartMs:   tPay.UnixMilli(),
		PeriodEndMs:     tPay.Add(30 * 24 * time.Hour).UnixMilli(),
	}, tPay); err != nil {
		t.Fatalf("mint monthly: %v", err)
	}
	if _, err := bStore.RevokeUnlimitedSubscriptionPayment(ctx, "evt_ref_m1", "charge.refunded", "pi_monthly_1", billing.UnlimitedRevokeReasonStripeRefund, tRefund); err != nil {
		t.Fatalf("revoke monthly: %v", err)
	}

	// 2. Annual Unlimited Stripe invoice (12 slices) -> refunded via Stripe webhook.
	if _, err := bStore.MintUnlimitedSubscriptionInvoice(ctx, billing.UnlimitedInvoiceInput{
		InvoiceID:       "in_annual_1",
		SubscriptionID:  "sub_annual_1",
		AccountID:       "acct_a1",
		CustomerID:      "cus_a1",
		PaymentIntentID: "pi_annual_1",
		AmountCents:     annualCents,
		Agents:          1,
		SubStatus:       "active",
		CheckoutMode:    billing.UnlimitedModeAnnual,
		PeriodStartMs:   tPay.UnixMilli(),
		PeriodEndMs:     tPay.Add(365 * 24 * time.Hour).UnixMilli(),
	}, tPay); err != nil {
		t.Fatalf("mint annual: %v", err)
	}
	if _, err := bStore.RevokeUnlimitedSubscriptionPayment(ctx, "evt_ref_a1", "charge.refunded", "pi_annual_1", billing.UnlimitedRevokeReasonStripeRefund, tRefund); err != nil {
		t.Fatalf("revoke annual: %v", err)
	}
	// Verify all 12 slices were actually revoked (proving the query aggregates 12 rows without 12x overcount).
	var annualRevoked int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM plan_fee_revocations WHERE account_id = 'acct_a1'`).Scan(&annualRevoked); err != nil || annualRevoked != billing.UnlimitedAnnualSlices {
		t.Fatalf("expected %d annual revocation slices, got %d err=%v", billing.UnlimitedAnnualSlices, annualRevoked, err)
	}

	// 3. Disputed Unlimited Stripe invoice -> must NOT appear in daily_refunds (tracked in disputes).
	if _, err := bStore.MintUnlimitedSubscriptionInvoice(ctx, billing.UnlimitedInvoiceInput{
		InvoiceID:       "in_disp_1",
		SubscriptionID:  "sub_disp_1",
		AccountID:       "acct_disp",
		CustomerID:      "cus_disp",
		PaymentIntentID: "pi_disp_1",
		AmountCents:     monthlyCents,
		Agents:          1,
		SubStatus:       "active",
		CheckoutMode:    billing.UnlimitedModeMonthly,
		PeriodStartMs:   tPay.UnixMilli(),
		PeriodEndMs:     tPay.Add(30 * 24 * time.Hour).UnixMilli(),
	}, tPay); err != nil {
		t.Fatalf("mint disputed: %v", err)
	}
	if _, err := bStore.RecordUnlimitedSubscriptionDispute(ctx, "evt_disp_1", "dp_u1", "pi_disp_1", monthlyCredits, tRefund); err != nil {
		t.Fatalf("dispute unlimited: %v", err)
	}

	// 4. Excluded account Unlimited Stripe refund -> must be excluded.
	if _, err := bStore.MintUnlimitedSubscriptionInvoice(ctx, billing.UnlimitedInvoiceInput{
		InvoiceID:       "in_excl_1",
		SubscriptionID:  "sub_excl_1",
		AccountID:       "acct_internal",
		CustomerID:      "cus_excl",
		PaymentIntentID: "pi_excl_1",
		AmountCents:     monthlyCents,
		Agents:          1,
		SubStatus:       "active",
		CheckoutMode:    billing.UnlimitedModeMonthly,
		PeriodStartMs:   tPay.UnixMilli(),
		PeriodEndMs:     tPay.Add(30 * 24 * time.Hour).UnixMilli(),
	}, tPay); err != nil {
		t.Fatalf("mint excluded: %v", err)
	}
	if _, err := bStore.RevokeUnlimitedSubscriptionPayment(ctx, "evt_ref_excl", "charge.refunded", "pi_excl_1", billing.UnlimitedRevokeReasonStripeRefund, tRefund); err != nil {
		t.Fatalf("revoke excluded: %v", err)
	}

	// 5. PAYG Stripe refund ($4) on the same day + balance-funded operator_refund (must NOT be in daily_refunds)
	// + stripe_subscription operator_abuse (must NOT be in daily_refunds).
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("exec: %v\n%s", err, q)
		}
	}
	exec(`INSERT INTO prepaid_stripe_payments (payment_intent_id, account_id, source, credited_credits,
		refunded_credits, created_at_utc, updated_at_utc) VALUES ('pi_payg_1', 'acct_payg', 'checkout', ?, ?, ?, ?)`,
		20*usd, 4*usd, tPay.Format(time.RFC3339Nano), tRefund.Format(time.RFC3339Nano))
	exec(`INSERT INTO plan_fee_charges (id, account_id, tier, event_type, model, price_credits, funding, period_start_ms, period_end_ms, created_at_utc)
		VALUES (8001, 'acct_bal', 'unlimited', 'subscribe', 'deepseek/deepseek-v4.1-flash', ?, 'balance', ?, ?, ?)`,
		29*usd, tPay.UnixMilli(), tPay.Add(30*24*time.Hour).UnixMilli(), tPay.Format(time.RFC3339Nano))
	exec(`INSERT INTO plan_fee_revocations (charge_id, account_id, reason, restore_credits, actor, created_at_utc)
		VALUES (8001, 'acct_bal', 'operator_refund', 0, 'operator', ?)`, tRefund.Format(time.RFC3339Nano))
	exec(`INSERT INTO plan_fee_charges (id, account_id, tier, event_type, model, price_credits, funding, period_start_ms, period_end_ms, created_at_utc)
		VALUES (8002, 'acct_abuse', 'unlimited', 'subscribe', 'deepseek/deepseek-v4.1-flash', ?, 'stripe_subscription', ?, ?, ?)`,
		29*usd, tPay.UnixMilli(), tPay.Add(30*24*time.Hour).UnixMilli(), tPay.Format(time.RFC3339Nano))
	exec(`INSERT INTO plan_fee_revocations (charge_id, account_id, reason, restore_credits, actor, created_at_utc)
		VALUES (8002, 'acct_abuse', 'operator_abuse', 0, 'operator', ?)`, tRefund.Format(time.RFC3339Nano))

	resp := requestExplorer(t, h, http.MethodGet, "/admin/explorer/sales?days=30&spend_hours=24&exclude_account=acct_internal", "operator-key")
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	body := decodeObject(t, resp)
	refunds := body["daily_refunds"].([]any)
	// Expected on refundDay: $4 PAYG + monthly + annual (zero double-counting of 12 slices).
	wantRefund := float64(4*usd + monthlyCredits + annualCredits)
	if len(refunds) != 1 {
		t.Fatalf("daily_refunds=%v want 1 row for %s", refunds, refundDay)
	}
	row := refunds[0].(map[string]any)
	if row["day"] != refundDay || row["refunded_credits"] != wantRefund {
		t.Fatalf("daily_refunds[0]=%v want day=%s refunded_credits=%v", row, refundDay, wantRefund)
	}
}

func TestSalesDailySpendNetOfPromoAcrossMultiDayWindow(t *testing.T) {
	h, db := newTestExplorer(t, nil)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("exec: %v\n%s", err, q)
		}
	}
	routed := `INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day,
		prompt_tokens, completion_tokens, cached_prompt_tokens, prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok,
		completion_rate_per_mtok, global_multiplier_ppm, gross_credits, operator_credits, settle_reason, charged_at)
		VALUES (?, ?, ?, 'm', 'deepseek/deepseek-v4.1-flash', ?, ?, 1000, 500, 0, 1000000, 0, 2000000, 1000000, ?, ?, 'ok', ?)`
	media := `INSERT INTO media_billing_charges (hold_id, request_id, account_id, model, kind, size, quality, funding, day,
		held_units, billed_units, unit_credits, bound_credits, gross_credits, refunded_credits,
		provider_share_bps, provider_credits, operator_credits, outcome, charged_at)
		VALUES (?, ?, ?, 'gpt-image-2', 'image', '1024x1024', 'standard', 'prepaid', ?, 1, 1, ?, ?, ?, 0, 0, 0, ?, 'succeeded', ?)`
	promo := `INSERT INTO promo_credit_charges (account_id, request_id, source_type, gross_credits, promo_credits, usdc_credits, created_at_utc)
		VALUES (?, ?, ?, ?, ?, ?, ?)`

	t0 := now.Add(-2 * time.Hour)
	t5 := now.AddDate(0, 0, -5)
	t10 := now.AddDate(0, 0, -10)
	t40 := now.AddDate(0, 0, -40) // outside 30d window

	d0, d5, d10, d40 := t0.Format("2006-01-02"), t5.Format("2006-01-02"), t10.Format("2006-01-02"), t40.Format("2006-01-02")

	// T-0: $5 routed - $2 promo = $3 net
	exec(routed, "h0", "r0", "acct_a", "prepaid", d0, 5*usd, 5*usd, t0.Format(time.RFC3339Nano))
	exec(promo, "acct_a", "r0", "routed", 5*usd, 2*usd, 3*usd, t0.Format(time.RFC3339Nano))

	// T-5: $10 routed - $4 promo = $6 net; $3 media - $1 promo = $2 net; total $8 net
	// Plus $7 routed 100% promo-funded -> $0 net; plus $9 excluded account -> excluded; plus $6 allowance -> excluded.
	exec(routed, "h5a", "r5a", "acct_a", "prepaid", d5, 10*usd, 10*usd, t5.Format(time.RFC3339Nano))
	exec(promo, "acct_a", "r5a", "routed", 10*usd, 4*usd, 6*usd, t5.Format(time.RFC3339Nano))
	exec(media, "m5", "mr5", "acct_b", d5, 3*usd, 3*usd, 3*usd, 3*usd, t5.Format(time.RFC3339Nano))
	exec(promo, "acct_b", "mr5", "media", 3*usd, usd, 2*usd, t5.Format(time.RFC3339Nano))
	exec(routed, "h5b", "r5b", "acct_a", "prepaid", d5, 7*usd, 7*usd, t5.Format(time.RFC3339Nano))
	exec(promo, "acct_a", "r5b", "routed", 7*usd, 7*usd, 0, t5.Format(time.RFC3339Nano))
	exec(routed, "h5x", "r5x", "acct_internal", "prepaid", d5, 9*usd, 9*usd, t5.Format(time.RFC3339Nano))
	exec(routed, "h5f", "r5f", "acct_a", "allowance", d5, 6*usd, 6*usd, t5.Format(time.RFC3339Nano))

	// T-10: $4 routed (no promo) = $4 net
	exec(routed, "h10", "r10", "acct_b", "prepaid", d10, 4*usd, 4*usd, t10.Format(time.RFC3339Nano))

	// T-40: outside days=30 window
	exec(routed, "h40", "r40", "acct_b", "prepaid", d40, 20*usd, 20*usd, t40.Format(time.RFC3339Nano))

	resp := requestExplorer(t, h, http.MethodGet, "/admin/explorer/sales?days=30&spend_hours=24&exclude_account=acct_internal", "operator-key")
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	body := decodeObject(t, resp)
	byDay := map[string]float64{}
	for _, raw := range body["daily_spend"].([]any) {
		m := raw.(map[string]any)
		byDay[m["day"].(string)] = m["credits"].(float64)
	}
	want := map[string]float64{
		d10: float64(4 * usd),
		d5:  float64(8 * usd),
		d0:  float64(3 * usd),
	}
	if len(byDay) != len(want) {
		t.Fatalf("daily_spend=%v want %v", byDay, want)
	}
	for d, w := range want {
		if byDay[d] != w {
			t.Fatalf("daily_spend[%s]=%v want %v (all=%v)", d, byDay[d], w, byDay)
		}
	}

	// Verify the legacy raw-table index still exists and the rollup path uses
	// routed_charge_daily_rollup PK without scanning routed_billing_charges.
	rows, err := db.QueryContext(ctx, `EXPLAIN QUERY PLAN
		SELECT day_utc AS day, account_id,
		       SUM(net_pos) AS reqs,
		       MAX(SUM(net_credits), 0) AS credits
		FROM (
			SELECT day_utc, account_id,
			       prepaid_gross_positive_requests - prepaid_fully_promo_requests AS net_pos,
			       prepaid_gross_credits - prepaid_promo_credits AS net_credits
			FROM routed_charge_daily_rollup
			WHERE day_utc >= ? AND funding = 'prepaid'
			  AND (prepaid_gross_credits > 0 OR prepaid_promo_credits > 0)
			UNION ALL
			SELECT substr(r.charged_at, 1, 10) AS day_utc,
			       r.account_id,
			       -pd.delta_full AS net_pos,
			       -pd.delta_promo AS net_credits
			FROM routed_charge_promo_pending pd
			JOIN promo_credit_charges p ON p.id = pd.promo_id
			JOIN routed_billing_charges r ON r.account_id = p.account_id AND r.request_id = p.request_id
			WHERE r.funding = 'prepaid' AND substr(r.charged_at, 1, 10) >= ?
		)
		GROUP BY 1, 2
		HAVING SUM(net_credits) > 0`, d10, d10)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer rows.Close()
	var planLines []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		planLines = append(planLines, detail)
	}
	plan := strings.Join(planLines, "\n")
	if !strings.Contains(plan, "SEARCH routed_charge_daily_rollup USING PRIMARY KEY (day_utc>?)") {
		t.Fatalf("daily_spend routed branch did not seek routed_charge_daily_rollup PK:\n%s", plan)
	}
	if strings.Contains(plan, "SCAN r ") || strings.Contains(plan, "SCAN routed_billing_charges") {
		t.Fatalf("daily_spend routed branch scanned routed_billing_charges:\n%s", plan)
	}
}

func TestSalesSummaryReportsUnlimitedDiscounts(t *testing.T) {
	h, db := newTestExplorer(t, nil)
	now := time.Now().UTC()
	seedSales(t, db, now)
	stamp := now.Add(-2 * time.Hour).Format(time.RFC3339Nano)
	// Legacy invoice with subtotal_cents=0 falls back to amount_cents.
	if _, err := db.Exec(`INSERT INTO unlimited_subscription_invoices (stripe_invoice_id, stripe_subscription_id, account_id, stripe_customer_id, charge_id, payment_intent_id, amount_cents, invoice_kind, subtotal_cents, discount_cents, promo_code, created_at_utc) VALUES ('in_leg', 'sub_leg', 'acct_leg', 'cus_leg', 101, 'pi_leg', 2900, 'monthly', 0, 0, '', ?)`, stamp); err != nil {
		t.Fatalf("seed legacy invoice: %v", err)
	}
	// Discounted invoice ($29 subtotal, $5.80 discount, $23.20 paid).
	if _, err := db.Exec(`INSERT INTO unlimited_subscription_invoices (stripe_invoice_id, stripe_subscription_id, account_id, stripe_customer_id, charge_id, payment_intent_id, amount_cents, invoice_kind, subtotal_cents, discount_cents, promo_code, created_at_utc) VALUES ('in_d', 'sub_d', 'acct_d', 'cus_d', 102, 'pi_d', 2320, 'monthly', 2900, 580, 'SAVE20', ?)`, stamp); err != nil {
		t.Fatalf("seed discounted invoice: %v", err)
	}
	// Rejected invoice (charge_id=0) must be excluded.
	if _, err := db.Exec(`INSERT INTO unlimited_subscription_invoices (stripe_invoice_id, stripe_subscription_id, account_id, stripe_customer_id, charge_id, payment_intent_id, amount_cents, invoice_kind, subtotal_cents, discount_cents, promo_code, created_at_utc) VALUES ('in_rej', 'sub_rej', 'acct_rej', 'cus_rej', 0, 'pi_rej', 2320, 'monthly', 2900, 580, 'SAVE20', ?)`, stamp); err != nil {
		t.Fatalf("seed rejected invoice: %v", err)
	}
	resp := requestExplorer(t, h, http.MethodGet, "/admin/explorer/sales?days=7", "operator-key")
	if resp.Code != http.StatusOK {
		t.Fatalf("sales status=%d body=%s", resp.Code, resp.Body.String())
	}
	body := decodeObject(t, resp)
	sum := body["unlimited_discounts_summary"].(map[string]any)
	if sum["gross_before_discount_credits"] != float64(58000000) || sum["discount_credits"] != float64(5800000) || sum["net_cash_credits"] != float64(52200000) {
		t.Fatalf("summary=%+v want gross=58000000 disc=5800000 net=52200000", sum)
	}
	daily := body["unlimited_discounts_daily"].([]any)
	if len(daily) == 0 {
		t.Fatalf("expected non-empty unlimited_discounts_daily")
	}
	// Regression: ?exclude_account= must bind after sinceDay so filtering works cleanly.
	respEx := requestExplorer(t, h, http.MethodGet, "/admin/explorer/sales?days=7&exclude_account=acct_leg", "operator-key")
	if respEx.Code != http.StatusOK {
		t.Fatalf("sales excluded status=%d body=%s", respEx.Code, respEx.Body.String())
	}
	bodyEx := decodeObject(t, respEx)
	sumEx := bodyEx["unlimited_discounts_summary"].(map[string]any)
	if sumEx["gross_before_discount_credits"] != float64(29000000) || sumEx["discount_credits"] != float64(5800000) || sumEx["net_cash_credits"] != float64(23200000) {
		t.Fatalf("excluded summary=%+v want gross=29000000 disc=5800000 net=23200000", sumEx)
	}
	dailyEx := bodyEx["unlimited_discounts_daily"].([]any)
	if len(dailyEx) != 1 {
		t.Fatalf("expected 1 daily row after exclude_account, got %d (%v)", len(dailyEx), dailyEx)
	}
}

func TestSalesSpendQueryUsesRollupsAndScaleLatency(t *testing.T) {
	_, db := newTestExplorer(t, nil)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Hour)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("exec: %v\n%s", err, q)
		}
	}

	// Verify EXPLAIN QUERY PLAN for hourly_spend and daily_spend hits the rollup
	// tables and idx_media_charges_charged_at without scanning routed_billing_charges.
	sinceHour := now.Add(-168 * time.Hour).Format("2006-01-02T15")
	sinceDay := now.AddDate(0, 0, -35).Format("2006-01-02")
	for _, check := range []struct {
		name  string
		sql   string
		args  []any
		wants []string
		bads  []string
	}{
		{
			name: "hourly_spend",
			sql: `EXPLAIN QUERY PLAN
				SELECT hour_utc, model, account_id,
				       SUM(prepaid_gross_positive_requests - prepaid_fully_promo_requests),
				       MAX(SUM(prepaid_gross_credits - prepaid_promo_credits), 0)
				FROM routed_charge_hourly_rollup
				WHERE hour_utc >= ? AND funding = 'prepaid'
				  AND (prepaid_gross_credits > 0 OR prepaid_promo_credits > 0)
				GROUP BY 1, 2, 3`,
			args:  []any{sinceHour},
			wants: []string{"routed_charge_hourly_rollup", "hour_utc>?"},
			bads:  []string{"SCAN routed_charge_hourly_rollup", "routed_billing_charges"},
		},
		{
			name: "daily_spend",
			sql: `EXPLAIN QUERY PLAN
				SELECT day_utc, account_id,
				       SUM(prepaid_gross_positive_requests - prepaid_fully_promo_requests),
				       MAX(SUM(prepaid_gross_credits - prepaid_promo_credits), 0)
				FROM routed_charge_daily_rollup
				WHERE day_utc >= ? AND funding = 'prepaid'
				  AND (prepaid_gross_credits > 0 OR prepaid_promo_credits > 0)
				GROUP BY 1, 2`,
			args:  []any{sinceDay},
			wants: []string{"routed_charge_daily_rollup", "day_utc>?"},
			bads:  []string{"SCAN routed_charge_daily_rollup", "routed_billing_charges"},
		},
		{
			name:  "media_charged_at",
			sql:   `EXPLAIN QUERY PLAN SELECT model FROM media_billing_charges m WHERE m.funding = 'prepaid' AND m.outcome = 'succeeded' AND m.charged_at >= ?`,
			args:  []any{sinceDay},
			wants: []string{"idx_media_charges_charged_at"},
			bads:  []string{"SCAN m"},
		},
	} {
		rows, err := db.QueryContext(ctx, check.sql, check.args...)
		if err != nil {
			t.Fatalf("%s explain: %v", check.name, err)
		}
		var lines []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				_ = rows.Close()
				t.Fatal(err)
			}
			lines = append(lines, detail)
		}
		_ = rows.Close()
		plan := strings.Join(lines, "\n")
		for _, w := range check.wants {
			if !strings.Contains(plan, w) {
				t.Fatalf("%s plan missing %q:\n%s", check.name, w, plan)
			}
		}
		for _, b := range check.bads {
			if strings.Contains(plan, b) {
				t.Fatalf("%s plan contained %q:\n%s", check.name, b, plan)
			}
		}
	}

	// Seed 25,000 routed charges across 30 days, 40 accounts, 5 models with skew
	// and promo rows, rebuild rollups as startup does, then confirm exact parity
	// with legacy SQL and < 200ms execution for both Sales() and PlansUsage().
	for _, tr := range []string{"rcr1_rbc_ins", "rcr1_pcc_ins"} {
		exec(`DROP TRIGGER IF EXISTS ` + tr)
	}
	const nRows = 25000
	exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?1)
		INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day,
			prompt_tokens, completion_tokens, cached_prompt_tokens, prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok,
			completion_rate_per_mtok, global_multiplier_ppm, gross_credits, operator_credits, settle_reason, charged_at, unlimited_applied)
		SELECT printf('sh_%08d', i), printf('sr_%08d', i),
		       CASE WHEN i % 5 = 0 THEN 'acct_heavy' ELSE 'acct_' || printf('%02d', i % 40) END,
		       'm', 'model/' || (i % 5),
		       CASE WHEN i % 10 = 0 THEN 'allowance' ELSE 'prepaid' END,
		       strftime('%Y-%m-%d', ?2, '-' || ((i % 30) * 86400 + (i % 24) * 3600 + (i % 3600)) || ' seconds'),
		       100 + (i % 500), 20 + (i % 100), i % 50, 1000000, 0, 2000000, 1000000,
		       CASE WHEN i % 7 = 0 THEN 0 ELSE 100 + (i % 900) END,
		       CASE WHEN i % 7 = 0 THEN 0 ELSE 100 + (i % 900) END,
		       'ok',
		       strftime('%Y-%m-%dT%H:%M:%S.123Z', ?2, '-' || ((i % 30) * 86400 + (i % 24) * 3600 + (i % 3600)) || ' seconds'),
		       CASE WHEN i % 7 = 0 THEN 1 ELSE 0 END
		  FROM n`, nRows, now.Format("2006-01-02T15:04:05Z"))
	exec(`INSERT INTO promo_credit_charges (account_id, request_id, source_type, gross_credits, promo_credits, usdc_credits, created_at_utc)
		SELECT account_id, request_id, 'routed', gross_credits,
		       CASE WHEN charge_id % 6 = 0 THEN gross_credits ELSE gross_credits / 2 END,
		       CASE WHEN charge_id % 6 = 0 THEN 0 ELSE gross_credits - gross_credits / 2 END,
		       charged_at
		  FROM routed_billing_charges
		 WHERE funding = 'prepaid' AND gross_credits > 0 AND charge_id % 3 = 0`)
	// Seed 40 Unlimited windows (one per account) ending now + 20 days.
	subStart := now.AddDate(0, 0, -20)
	subEnd := now.AddDate(0, 0, 10)
	for a := 0; a < 40; a++ {
		acct := "acct_" + string([]byte{'0' + byte(a/10), '0' + byte(a%10)})
		if a == 0 {
			acct = "acct_heavy"
		}
		exec(`INSERT INTO plan_fee_charges (account_id, tier, event_type, model, price_credits, period_start_ms, period_end_ms, created_at_utc)
			VALUES (?, 'unlimited', 'subscribe', 'model/0', 25000000, ?, ?, ?)`,
			acct, subStart.UnixMilli(), subEnd.UnixMilli(), subStart.Format(time.RFC3339Nano))
	}
	// Reset triggers via billing.NewStore (O(1)) and finish background backfill.
	bStore, err := billing.NewStore(db)
	if err != nil {
		t.Fatalf("billing.NewStore rebuild: %v", err)
	}
	// While backfill_complete = 0, Sales() and PlansUsage() fail closed with ErrRollupNotReady.
	if _, err := (Store{}).Sales(ctx, db, salesParams{days: 35, spendHours: 168, now: now}); err != ErrRollupNotReady {
		t.Fatalf("expected ErrRollupNotReady during backfill, got %v", err)
	}
	if err := bStore.BackfillRoutedChargeRollupsSync(ctx); err != nil {
		t.Fatalf("BackfillRoutedChargeRollupsSync: %v", err)
	}

	params := salesParams{days: 35, spendHours: 168, includeGateway: false, now: now}
	t0 := time.Now()
	salesBody, err := (Store{}).Sales(ctx, db, params)
	salesDur := time.Since(t0)
	if err != nil {
		t.Fatalf("Sales: %v", err)
	}
	if salesDur >= 200*time.Millisecond {
		t.Fatalf("Sales took %s (want < 200ms)", salesDur)
	}

	t1 := time.Now()
	plansBody, err := (Store{}).PlansUsage(ctx, db, now)
	plansDur := time.Since(t1)
	if err != nil {
		t.Fatalf("PlansUsage: %v", err)
	}
	if plansDur >= 200*time.Millisecond {
		t.Fatalf("PlansUsage took %s (want < 200ms)", plansDur)
	}
	t.Logf("25k routed rows: Sales=%s PlansUsage=%s", salesDur.Round(time.Microsecond), plansDur.Round(time.Microsecond))

	// Differential parity check for both hourly_spend and daily_spend against legacy SQL.
	legacyHourly, err := queryMaps(ctx, db, `
		SELECT substr(r.charged_at, 1, 13) AS hour,
		       COALESCE(NULLIF(r.normalized_model, ''), r.model) AS model,
		       COUNT(*) AS requests,
		       SUM(MAX(r.gross_credits - COALESCE(p.promo_credits, 0), 0)) AS credits,
		       COUNT(DISTINCT r.account_id) AS accounts
		FROM routed_billing_charges r
		LEFT JOIN promo_credit_charges p
		  ON p.account_id = r.account_id AND p.request_id = r.request_id AND p.source_type = 'routed'
		WHERE r.funding = 'prepaid' AND r.charged_at >= ?
		  AND MAX(r.gross_credits - COALESCE(p.promo_credits, 0), 0) > 0
		GROUP BY 1, 2 ORDER BY 1, 2`, sinceHour)
	if err != nil {
		t.Fatal(err)
	}
	gotHourly := salesBody["hourly_spend"].([]map[string]any)
	if len(gotHourly) != len(legacyHourly) {
		t.Fatalf("hourly_spend len=%d want %d", len(gotHourly), len(legacyHourly))
	}
	for i := range legacyHourly {
		for _, k := range []string{"hour", "model", "requests", "credits", "accounts"} {
			if gotHourly[i][k] != legacyHourly[i][k] {
				t.Fatalf("hourly_spend[%d].%s=%v want %v", i, k, gotHourly[i][k], legacyHourly[i][k])
			}
		}
	}

	legacyDaily, err := queryMaps(ctx, db, `
		SELECT substr(r.charged_at, 1, 10) AS day,
		       COUNT(*) AS requests,
		       SUM(MAX(r.gross_credits - COALESCE(p.promo_credits, 0), 0)) AS credits,
		       COUNT(DISTINCT r.account_id) AS accounts
		FROM routed_billing_charges r
		LEFT JOIN promo_credit_charges p
		  ON p.account_id = r.account_id AND p.request_id = r.request_id AND p.source_type = 'routed'
		WHERE r.funding = 'prepaid' AND r.charged_at >= ?
		  AND MAX(r.gross_credits - COALESCE(p.promo_credits, 0), 0) > 0
		GROUP BY 1 ORDER BY 1`, sinceDay)
	if err != nil {
		t.Fatal(err)
	}
	gotDaily := salesBody["daily_spend"].([]map[string]any)
	if len(gotDaily) != len(legacyDaily) {
		t.Fatalf("daily_spend len=%d want %d", len(gotDaily), len(legacyDaily))
	}
	for i := range legacyDaily {
		for _, k := range []string{"day", "requests", "credits", "accounts"} {
			if gotDaily[i][k] != legacyDaily[i][k] {
				t.Fatalf("daily_spend[%d].%s=%v want %v", i, k, gotDaily[i][k], legacyDaily[i][k])
			}
		}
	}
	if len(plansBody["usage"].([]map[string]any)) == 0 {
		t.Fatalf("expected non-empty PlansUsage usage rows")
	}
}

func TestSalesAndPlansUsageReturn503WhenRollupNotReady(t *testing.T) {
	h, db := newTestExplorer(t, nil)
	if _, err := db.Exec(`INSERT INTO routed_charge_rollup_meta (name, value) VALUES ('force_rebuild', 1) ON CONFLICT(name) DO UPDATE SET value = 1`); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/admin/explorer/sales?days=7", "/admin/explorer/plans-usage"} {
		resp := requestExplorer(t, h, http.MethodGet, path, "operator-key")
		if resp.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s status=%d body=%s want 503", path, resp.Code, resp.Body.String())
		}
		if resp.Header().Get("Retry-After") != "5" {
			t.Fatalf("%s missing Retry-After: 5 header", path)
		}
	}
}

func TestSalesPendingPromoExcludesAccountAndNegativeUpdateReincludes(t *testing.T) {
	h, db := newTestExplorer(t, nil)
	now := time.Now().UTC().Truncate(time.Hour).Add(10 * time.Minute)
	stamp := now.Format(time.RFC3339Nano)
	day := now.Format("2006-01-02")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("exec: %v\n%s", err, q)
		}
	}
	// acct_excl has a pending promo row; acct_reinc starts 100% promo then lowered to partial.
	exec(`INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day,
		prompt_tokens, completion_tokens, cached_prompt_tokens, prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok,
		completion_rate_per_mtok, global_multiplier_ppm, gross_credits, operator_credits, settle_reason, charged_at, unlimited_applied)
		VALUES
		('he', 're', 'acct_excl', 'm', 'm/a', 'prepaid', ?, 10, 5, 0, 1000000, 0, 2000000, 1000000, 1000, 1000, 'ok', ?, 0),
		('hr', 'rr', 'acct_reinc', 'm', 'm/a', 'prepaid', ?, 10, 5, 0, 1000000, 0, 2000000, 1000000, 1000, 1000, 'ok', ?, 0)`,
		day, stamp, day, stamp)
	exec(`INSERT INTO promo_credit_charges (account_id, request_id, source_type, gross_credits, promo_credits, usdc_credits, created_at_utc) VALUES
		('acct_excl', 're', 'routed', 1000, 400, 600, ?),
		('acct_reinc', 'rr', 'routed', 1000, 1000, 0, ?)`, stamp, stamp)

	bStore, err := billing.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := bStore.BackfillRoutedChargeRollupsSync(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Lower promo on acct_reinc via raw SQL (leaves negative delta in pending).
	exec(`UPDATE promo_credit_charges SET promo_credits = 250, usdc_credits = 750 WHERE account_id = 'acct_reinc' AND request_id = 'rr'`)

	resp := requestExplorer(t, h, http.MethodGet, "/admin/explorer/sales?days=7&spend_hours=24&exclude_account=acct_excl", "operator-key")
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	body := decodeObject(t, resp)
	hs := body["hourly_spend"].([]any)
	if len(hs) != 1 {
		t.Fatalf("hourly_spend=%v want 1 row for acct_reinc", hs)
	}
	row := hs[0].(map[string]any)
	if row["requests"] != float64(1) || row["credits"] != float64(750) || row["accounts"] != float64(1) {
		t.Fatalf("hourly_spend[0]=%v want requests=1 credits=750 accounts=1", row)
	}
}

func TestSalesSinglePassHoldsDistinctAccountCount(t *testing.T) {
	h, db := newTestExplorer(t, nil)
	now := time.Now().UTC().Truncate(time.Hour).Add(10 * time.Minute)
	stamp := now.Format(time.RFC3339Nano)
	day := now.Format("2006-01-02")
	hour := now.Format("2006-01-02T15")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("exec: %v\n%s", err, q)
		}
	}
	// Same account has both a fleet prepaid_holds charge and a routed charge in the same hour and day.
	exec(`INSERT INTO prepaid_holds (account_id, request_id, model, bound_credits, after_credit_id, status,
		charged_credits, created_at_utc, process_epoch)
		VALUES ('acct_both', 'fr1', 'm/a', 0, 0, 'charged', 300, ?, 'e')`, stamp)
	exec(`INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day,
		prompt_tokens, completion_tokens, cached_prompt_tokens, prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok,
		completion_rate_per_mtok, global_multiplier_ppm, gross_credits, operator_credits, settle_reason, charged_at, unlimited_applied)
		VALUES ('rh1', 'rr1', 'acct_both', 'm', 'm/a', 'prepaid', ?, 10, 5, 0, 1000000, 0, 2000000, 1000000, 700, 700, 'ok', ?, 0)`,
		day, stamp)

	bStore, err := billing.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := bStore.BackfillRoutedChargeRollupsSync(context.Background()); err != nil {
		t.Fatal(err)
	}

	resp := requestExplorer(t, h, http.MethodGet, "/admin/explorer/sales?days=7&spend_hours=24", "operator-key")
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	body := decodeObject(t, resp)
	hs := body["hourly_spend"].([]any)
	if len(hs) != 1 {
		t.Fatalf("hourly_spend=%v want 1 merged row", hs)
	}
	hRow := hs[0].(map[string]any)
	if hRow["hour"] != hour || hRow["model"] != "m/a" || hRow["requests"] != float64(2) || hRow["credits"] != float64(1000) || hRow["accounts"] != float64(1) {
		t.Fatalf("hourly_spend[0]=%v want hour=%s model=m/a requests=2 credits=1000 accounts=1", hRow, hour)
	}
	ds := body["daily_spend"].([]any)
	if len(ds) != 1 {
		t.Fatalf("daily_spend=%v want 1 merged row", ds)
	}
	dRow := ds[0].(map[string]any)
	if dRow["day"] != day || dRow["requests"] != float64(2) || dRow["credits"] != float64(1000) || dRow["accounts"] != float64(1) {
		t.Fatalf("daily_spend[0]=%v want day=%s requests=2 credits=1000 accounts=1", dRow, day)
	}
}

func TestSalesMergeSpendBoundariesAndMultiSource(t *testing.T) {
	// Verify sinceHour boundary (space vs T separator), multi-account distinct counts,
	// hold-only/routed-only/media rows, and type-error propagation.
	holdRows := []map[string]any{
		{"hour": "2026-12-21T09", "model": "hold-old", "account_id": "a1", "reqs": int64(1), "credits": int64(100)},
		{"hour": "2026-12-21T10", "model": "hold-edge", "account_id": "a1", "reqs": int64(2), "credits": int64(200)},
		{"hour": "2026-12-21T10", "model": "hold-edge", "account_id": "a2", "reqs": int64(1), "credits": int64(50)},
		{"hour": "2026-12-21T10", "model": "hold-edge", "account_id": nil, "reqs": int64(1), "credits": int64(0)},
		{"hour": "2026-12-21T10", "model": "hold-edge", "account_id": "", "reqs": int64(1), "credits": int64(0)},
		{"hour": "2026-12", "model": "short-ts", "account_id": "a1", "reqs": int64(1), "credits": int64(0)},
	}
	hourlyRM := []map[string]any{
		{"hour": "2026-12-21T10", "model": "hold-edge", "account_id": "a1", "reqs": int64(1), "credits": int64(300)},
		{"hour": "2026-12-21T11", "model": "media-only", "account_id": "a3", "reqs": int64(1), "credits": int64(400)},
	}
	dailyRM := []map[string]any{
		{"day": "2026-12-21", "account_id": "a1", "reqs": int64(1), "credits": int64(300)},
		{"day": "2026-12-21", "account_id": "a3", "reqs": int64(1), "credits": int64(400)},
	}
	hs, ds, err := mergeSalesSpend(holdRows, hourlyRM, dailyRM, "2026-12-21T10", "2026-12-21")
	if err != nil {
		t.Fatalf("mergeSalesSpend: %v", err)
	}
	if len(hs) != 2 {
		t.Fatalf("hourly=%v want 2 rows (09 and short-ts excluded, 10 merged, 11 media-only)", hs)
	}
	if hs[0]["hour"] != "2026-12-21T10" || hs[0]["requests"] != int64(6) || hs[0]["credits"] != int64(550) || hs[0]["accounts"] != int64(3) {
		t.Fatalf("hs[0]=%v want req=6 credits=550 accounts=3 (nil ignored, empty string counted like SQL COUNT(DISTINCT))", hs[0])
	}
	if hs[1]["model"] != "media-only" || hs[1]["credits"] != int64(400) {
		t.Fatalf("hs[1]=%v want media-only 400", hs[1])
	}
	if len(ds) != 1 || ds[0]["requests"] != int64(8) || ds[0]["credits"] != int64(1050) || ds[0]["accounts"] != int64(4) {
		t.Fatalf("daily=%v want req=8 credits=1050 accounts=4 (nil ignored, empty string counted like SQL COUNT(DISTINCT))", ds)
	}
	if _, _, err := mergeSalesSpend([]map[string]any{{"hour": "2026-12-21T10", "model": "m", "account_id": "a", "reqs": []byte("bad"), "credits": int64(1)}}, nil, nil, "2026-12-21T10", "2026-12-21"); err == nil {
		t.Fatal("expected error for unexpected []byte reqs type")
	}
}

func TestSalesSinglePassTruncationBetweenDayAndHour(t *testing.T) {
	old := salesHoldsRowWindow
	salesHoldsRowWindow = 2
	t.Cleanup(func() { salesHoldsRowWindow = old })
	h, db := newTestExplorer(t, nil)
	now := time.Now().UTC().Truncate(time.Hour)
	oldInDay := now.Add(-48 * time.Hour).Format(time.RFC3339Nano) // inside 7d daily window, outside 24h hourly window
	fresh := now.Add(-5 * time.Minute).Format(time.RFC3339Nano)
	// Insert 1 old row at boundary, then fill salesHoldsRowWindow rows newer than oldInDay.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO prepaid_holds (account_id, request_id, model, bound_credits, after_credit_id, status, charged_credits, created_at_utc, process_epoch)
		VALUES ('acct_t', ?, 'm/t', 0, 0, 'charged', 1, ?, 'e')`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stmt.Exec("old0", oldInDay); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < salesHoldsRowWindow; i++ {
		if _, err := stmt.Exec(fmt.Sprintf("r%d", i), fresh); err != nil {
			t.Fatal(err)
		}
	}
	if err := stmt.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	bStore, err := billing.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := bStore.BackfillRoutedChargeRollupsSync(context.Background()); err != nil {
		t.Fatal(err)
	}
	resp := requestExplorer(t, h, http.MethodGet, "/admin/explorer/sales?days=7&spend_hours=24", "operator-key")
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	body := decodeObject(t, resp)
	if body["spend_truncated"] != false {
		t.Fatalf("spend_truncated=%v want false (boundary row is 48h old, outside 24h hourly window)", body["spend_truncated"])
	}
	if body["daily_spend_truncated"] != true {
		t.Fatalf("daily_spend_truncated=%v want true (boundary row is 48h old, inside 7d daily window)", body["daily_spend_truncated"])
	}
}

func TestSalesSinglePassHourlyWiderThanDaily(t *testing.T) {
	old := salesHoldsRowWindow
	salesHoldsRowWindow = 2
	t.Cleanup(func() { salesHoldsRowWindow = old })
	h, db := newTestExplorer(t, nil)
	now := time.Now().UTC().Truncate(time.Hour)
	// With days=1 and spend_hours=72, 48h ago is inside the 72h hourly window
	// (sinceHour[:10] < sinceDay) and strictly outside the 1-day daily window.
	olderDay := now.Add(-54 * time.Hour).Format(time.RFC3339Nano)
	inHourlyOnly := now.Add(-48 * time.Hour).Format(time.RFC3339Nano)
	fresh := now.Add(-5 * time.Minute).Format(time.RFC3339Nano)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO prepaid_holds (account_id, request_id, model, bound_credits, after_credit_id, status, charged_credits, created_at_utc, process_epoch)
		VALUES ('acct_w', ?, 'm/w', 0, 0, 'charged', 100, ?, 'e')`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stmt.Exec("b0", olderDay); err != nil {
		t.Fatal(err)
	}
	if _, err := stmt.Exec("h0", inHourlyOnly); err != nil {
		t.Fatal(err)
	}
	if _, err := stmt.Exec("f0", fresh); err != nil {
		t.Fatal(err)
	}
	if err := stmt.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	bStore, err := billing.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := bStore.BackfillRoutedChargeRollupsSync(context.Background()); err != nil {
		t.Fatal(err)
	}
	resp := requestExplorer(t, h, http.MethodGet, "/admin/explorer/sales?days=1&spend_hours=72", "operator-key")
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	body := decodeObject(t, resp)
	if body["spend_truncated"] != true {
		t.Fatalf("spend_truncated=%v want true (boundary row is 54h old, inside 72h hourly window)", body["spend_truncated"])
	}
	if body["daily_spend_truncated"] != false {
		t.Fatalf("daily_spend_truncated=%v want false (boundary row is 54h old, outside 1d daily window)", body["daily_spend_truncated"])
	}
	hs := body["hourly_spend"].([]any)
	if len(hs) != 2 {
		t.Fatalf("hourly_spend=%v want 2 rows (48h ago + fresh)", hs)
	}
	ds := body["daily_spend"].([]any)
	if len(ds) != 1 {
		t.Fatalf("daily_spend=%v want 1 row (fresh only, 48h ago excluded)", ds)
	}
}

func TestAsInt64(t *testing.T) {
	if v, err := asInt64(float64(42), "credits"); err != nil || v != 42 {
		t.Fatalf("asInt64(42.0)=%d err=%v want 42 nil", v, err)
	}
	if v, err := asInt64(nil, "credits"); err != nil || v != 0 {
		t.Fatalf("asInt64(nil)=%d err=%v want 0 nil", v, err)
	}
	for _, bad := range []any{1e20, -1e20, math.NaN(), math.Inf(1), math.Inf(-1), 1.5, []byte("x")} {
		if _, err := asInt64(bad, "credits"); err == nil {
			t.Fatalf("expected asInt64(%v) to fail", bad)
		}
	}
}

func TestAddSatInt64(t *testing.T) {
	if got := addSatInt64(10, 25); got != 35 {
		t.Fatalf("addSatInt64(10, 25)=%d want 35", got)
	}
	if got := addSatInt64(math.MaxInt64-5, 10); got != math.MaxInt64 {
		t.Fatalf("addSatInt64 overflow=%d want MaxInt64", got)
	}
	if got := addSatInt64(math.MinInt64+5, -10); got != math.MinInt64 {
		t.Fatalf("addSatInt64 underflow=%d want MinInt64", got)
	}
}

func TestSalesBalancesGroupedJoinParity(t *testing.T) {
	h, db := newTestExplorer(t, nil)
	ctx := context.Background()
	now := time.Now().UTC()
	nowMs := now.UnixMilli()
	endMs := now.Add(30 * 24 * time.Hour).UnixMilli()
	stamp := now.Format(time.RFC3339Nano)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("exec failed: %v\n%s", err, q)
		}
	}
	// Four accounts:
	// 1) acct_bal_rev: balance fee 29M + partial revocation restore 10M -> net fee 19M
	// 2) acct_bal_only: balance fee 29M, no revocation -> net fee 29M
	// 3) acct_stripe_rev: stripe_subscription fee 29M + revocation restore 29M -> net fee 0
	// 4) acct_no_fees: fleet spent_credits 500k, no fee or revocation rows -> 500k
	for _, b := range []struct {
		acct        string
		paid, spent int64
	}{
		{"acct_bal_rev", 50 * usd, 0},
		{"acct_bal_only", 50 * usd, 0},
		{"acct_stripe_rev", 50 * usd, 0},
		{"acct_no_fees", 10 * usd, 500_000},
	} {
		exec(`INSERT INTO prepaid_balances (account_id, paid_credits, spent_credits)
			VALUES (?, ?, ?)`, b.acct, b.paid, b.spent)
	}
	exec(`INSERT INTO plan_fee_charges (account_id, tier, event_type, model, price_credits, agents, funding, period_start_ms, period_end_ms, idempotency_key, created_at_utc)
		VALUES ('acct_bal_rev', 'unlimited', 'subscribe', 'm/u', ?, 1, 'balance', ?, ?, 'k_bal_rev', ?)`,
		29*usd, nowMs, endMs, stamp)
	var balRevChargeID int64
	if err := db.QueryRowContext(ctx, `SELECT id FROM plan_fee_charges WHERE account_id = 'acct_bal_rev'`).Scan(&balRevChargeID); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO plan_fee_revocations (charge_id, account_id, reason, restore_credits, actor, idempotency_key, created_at_utc)
		VALUES (?, 'acct_bal_rev', 'operator_convert_payg', ?, 'operator', 'r_bal_rev', ?)`,
		balRevChargeID, 10*usd, stamp)
	exec(`INSERT INTO plan_fee_charges (account_id, tier, event_type, model, price_credits, agents, funding, period_start_ms, period_end_ms, idempotency_key, created_at_utc)
		VALUES ('acct_bal_only', 'unlimited', 'subscribe', 'm/u', ?, 1, 'balance', ?, ?, 'k_bal_only', ?)`,
		29*usd, nowMs, endMs, stamp)
	exec(`INSERT INTO plan_fee_charges (account_id, tier, event_type, model, price_credits, agents, funding, period_start_ms, period_end_ms, idempotency_key, created_at_utc)
		VALUES ('acct_stripe_rev', 'unlimited', 'subscribe', 'm/u', ?, 1, 'stripe_subscription', ?, ?, 'k_stripe_rev', ?)`,
		29*usd, nowMs, endMs, stamp)
	var stripeChargeID int64
	if err := db.QueryRowContext(ctx, `SELECT id FROM plan_fee_charges WHERE account_id = 'acct_stripe_rev'`).Scan(&stripeChargeID); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO plan_fee_revocations (charge_id, account_id, reason, restore_credits, actor, idempotency_key, created_at_utc)
		VALUES (?, 'acct_stripe_rev', 'stripe_refund', ?, 'stripe_webhook', 'r_stripe_rev', ?)`,
		stripeChargeID, 29*usd, stamp)

	bStore, err := billing.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := bStore.BackfillRoutedChargeRollupsSync(ctx); err != nil {
		t.Fatal(err)
	}

	var legacySpent int64
	if err := db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(
			pb.spent_credits
		  + MAX(
				COALESCE((SELECT SUM(c.price_credits) FROM plan_fee_charges c WHERE c.account_id = pb.account_id AND c.funding = 'balance'), 0)
			  - COALESCE((SELECT SUM(r.restore_credits) FROM plan_fee_revocations r JOIN plan_fee_charges c ON c.id = r.charge_id WHERE r.account_id = pb.account_id AND c.funding = 'balance'), 0),
				0
			)
		), 0)
		FROM prepaid_balances pb`).Scan(&legacySpent); err != nil {
		t.Fatal(err)
	}
	var billingSpent int64
	for _, acct := range []string{"acct_bal_rev", "acct_bal_only", "acct_stripe_rev", "acct_no_fees"} {
		bal, err := bStore.PrepaidBalanceFor(ctx, acct)
		if err != nil {
			t.Fatal(err)
		}
		billingSpent += bal.SpentCredits
	}
	resp := requestExplorer(t, h, http.MethodGet, "/admin/explorer/sales?days=30&spend_hours=24&include_gateway=false", "operator-key")
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	got := decodeObject(t, resp)["balances"].(map[string]any)["spent_credits"]
	want := float64(19*usd + 29*usd + 500_000)
	if got != want || got != float64(legacySpent) || got != float64(billingSpent) {
		t.Fatalf("spent_credits=%v want=%v legacy=%d billing=%d", got, want, legacySpent, billingSpent)
	}
}

func TestSalesHourlyCutoffEquivalence(t *testing.T) {
	h, db := newTestExplorer(t, nil)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Hour)
	sinceDay := now.AddDate(0, 0, -7).Format("2006-01-02")
	sinceHour := now.Add(-24 * time.Hour).Format("2006-01-02T15")

	// Mixed RFC3339 'T' and legacy space-formatted rows across sinceDay, sinceHour,
	// and a later date sharing the same hour (both 'T' and ' ' keys stay separate
	// just like original SQL GROUP BY substr(created_at_utc, 1, 13)).
	beforeDayT := now.AddDate(0, 0, -8).Format(time.RFC3339Nano)
	beforeDaySp := now.AddDate(0, 0, -8).Format("2006-01-02 15:04:05")
	onSinceDayT := sinceDay + "T00:05:00Z"
	onSinceDaySp := sinceDay + " 00:05:00"
	beforeHourT := now.Add(-25 * time.Hour).Format(time.RFC3339Nano)
	beforeHourSp := now.Add(-25 * time.Hour).Format("2006-01-02 15:04:05")
	atHourT := now.Add(-24 * time.Hour).Format(time.RFC3339Nano)
	atHourSp := now.Add(-24 * time.Hour).Format("2006-01-02 15:04:05")
	afterHourT := now.Add(-2 * time.Hour).Format(time.RFC3339Nano)
	afterHourSp := now.Add(-2 * time.Hour).Format("2006-01-02 15:04:05")

	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO prepaid_holds (account_id, request_id, model, bound_credits, after_credit_id, status, charged_credits, created_at_utc, process_epoch)
		VALUES (?, ?, 'm/sp', 0, 0, 'charged', ?, ?, 'e')`)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		acct, id, ts string
		credits      int64
	}{
		{"acct_old", "before_day_t", beforeDayT, 11},
		{"acct_old", "before_day_sp", beforeDaySp, 12},
		{"acct_d1", "since_day_t", onSinceDayT, 100},
		{"acct_d2", "since_day_sp", onSinceDaySp, 110},
		{"acct_h0", "before_hour_t", beforeHourT, 200},
		{"acct_h0", "before_hour_sp", beforeHourSp, 210},
		{"acct_h1", "at_hour_t", atHourT, 250},
		{"acct_h2", "at_hour_sp", atHourSp, 260},
		{"acct_h3", "after_hour_t", afterHourT, 300},
		{"acct_h4", "after_hour_sp", afterHourSp, 310},
	} {
		if _, err := stmt.Exec(row.acct, row.id, row.credits, row.ts); err != nil {
			t.Fatal(err)
		}
	}
	if err := stmt.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	bStore, err := billing.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if err := bStore.BackfillRoutedChargeRollupsSync(ctx); err != nil {
		t.Fatal(err)
	}

	legacyHourly, err := queryMaps(ctx, db, `
		SELECT substr(created_at_utc, 1, 13) AS hour, model,
		       COUNT(*) AS requests, SUM(charged_credits) AS credits, COUNT(DISTINCT account_id) AS accounts
		FROM prepaid_holds
		WHERE status = 'charged' AND charged_credits > 0 AND created_at_utc >= ?
		GROUP BY 1, 2 ORDER BY 1, 2`, sinceHour)
	if err != nil {
		t.Fatal(err)
	}
	legacyDaily, err := queryMaps(ctx, db, `
		SELECT substr(created_at_utc, 1, 10) AS day,
		       COUNT(*) AS requests, SUM(charged_credits) AS credits, COUNT(DISTINCT account_id) AS accounts
		FROM prepaid_holds
		WHERE status = 'charged' AND charged_credits > 0 AND created_at_utc >= ?
		GROUP BY 1 ORDER BY 1`, sinceDay)
	if err != nil {
		t.Fatal(err)
	}

	resp := requestExplorer(t, h, http.MethodGet, "/admin/explorer/sales?days=7&spend_hours=24", "operator-key")
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	body := decodeObject(t, resp)
	hs := body["hourly_spend"].([]any)
	if len(hs) != len(legacyHourly) {
		t.Fatalf("hourly len=%d want %d (got=%v want=%v)", len(hs), len(legacyHourly), hs, legacyHourly)
	}
	for i, want := range legacyHourly {
		got := hs[i].(map[string]any)
		if got["hour"] != want["hour"] || got["model"] != want["model"] ||
			got["requests"] != float64(want["requests"].(int64)) ||
			got["credits"] != float64(want["credits"].(int64)) ||
			got["accounts"] != float64(want["accounts"].(int64)) {
			t.Fatalf("hourly[%d]=%v want %v", i, got, want)
		}
	}
	ds := body["daily_spend"].([]any)
	if len(ds) != len(legacyDaily) {
		t.Fatalf("daily len=%d want %d (got=%v want=%v)", len(ds), len(legacyDaily), ds, legacyDaily)
	}
	for i, want := range legacyDaily {
		got := ds[i].(map[string]any)
		if got["day"] != want["day"] ||
			got["requests"] != float64(want["requests"].(int64)) ||
			got["credits"] != float64(want["credits"].(int64)) ||
			got["accounts"] != float64(want["accounts"].(int64)) {
			t.Fatalf("daily[%d]=%v want %v", i, got, want)
		}
	}
}
