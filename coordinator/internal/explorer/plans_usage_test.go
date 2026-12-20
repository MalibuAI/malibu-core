package explorer

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

func seedPlansUsage(t *testing.T, db *sql.DB, now time.Time) {
	t.Helper()
	ctx := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("seed: %v\n%s", err, q)
		}
	}
	at := func(d time.Duration) time.Time { return now.Add(-d).UTC() }
	ts := func(d time.Duration) string { return at(d).Format(time.RFC3339Nano) }
	day := 24 * time.Hour

	// Unlimited: one live charge, one revoked (left out).
	fee := `INSERT INTO plan_fee_charges (id, account_id, tier, event_type, model, price_credits, period_start_ms, period_end_ms, created_at_utc)
		VALUES (?, ?, 'unlimited', 'subscribe', 'deepseek/deepseek-v4.1-flash', ?, ?, ?, ?)`
	exec(fee, 1, "acct_u", 25*usd, at(3*day).UnixMilli(), at(3*day).Add(planPeriod).UnixMilli(), ts(3*day))
	exec(fee, 2, "acct_r", 25*usd, at(2*day).UnixMilli(), at(2*day).Add(planPeriod).UnixMilli(), ts(2*day))
	exec(`INSERT INTO plan_fee_revocations (charge_id, account_id, reason, restore_credits, actor, created_at_utc)
		VALUES (2, 'acct_r', 'operator_refund', 0, 'operator', ?)`, ts(day))

	// Credit plan: starter 5 days ago, upgraded to pro 2 days ago; a cancel row is ignored.
	ev := `INSERT INTO plan_events (account_id, event_type, tier, price_credits, committed_credits, created_at_utc) VALUES (?, ?, ?, ?, ?, ?)`
	exec(ev, "acct_c", "subscribe", "starter", 9*usd, 9*usd, ts(5*day))
	exec(ev, "acct_c", "upgrade", "pro", 49*usd, 49*usd, ts(2*day))
	exec(ev, "acct_c", "cancel", "pro", 49*usd, 0, ts(day))
	// Expired long ago: outside the window.
	exec(ev, "acct_old", "subscribe", "max", 99*usd, 99*usd, ts(200*day))

	ch := `INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day,
		prompt_tokens, completion_tokens, cached_prompt_tokens, prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok,
		completion_rate_per_mtok, global_multiplier_ppm, gross_credits, operator_credits, settle_reason, charged_at, unlimited_applied)
		VALUES (?, ?, ?, 'm', ?, ?, ?, ?, ?, ?, 1000000, 0, 2000000, 1000000, ?, ?, 'ok', ?, ?)`
	n := 0
	charge := func(account, model, funding string, ago time.Duration, prompt, cached, completion, gross int64, unlimited int) {
		n++
		id := strings.Repeat("x", n)
		exec(ch, "h"+id, "r"+id, account, model, funding, at(ago).Format("2006-01-02"), prompt, completion, cached, gross, gross, ts(ago), unlimited)
	}
	// Unlimited subscriber: covered and PAYG rows on the same day.
	charge("acct_u", "deepseek/deepseek-v4.1-flash", "prepaid", 2*day, 1000, 400, 100, 0, 1)
	charge("acct_u", "deepseek/deepseek-v4.1-flash", "prepaid", 2*day+time.Hour, 500, 0, 50, 0, 1)
	charge("acct_u", "deepseek/deepseek-v4.1-flash", "prepaid", 2*day, 10, 0, 10, 3*usd, 0)
	// Before the Unlimited period: not exported.
	charge("acct_u", "deepseek/deepseek-v4.1-flash", "prepaid", 4*day, 99, 0, 99, usd, 0)
	// Revoked subscriber's usage: not exported.
	charge("acct_r", "deepseek/deepseek-v4.1-flash", "prepaid", day, 7, 0, 7, 0, 1)
	// Credit plan: starter-period usage, allowance usage (no revenue), pro-period usage,
	// and a row an Unlimited plan covered (never counted for a credit plan).
	charge("acct_c", "zai/glm-x", "prepaid", 4*day, 2000, 0, 1000, 4*usd, 0)
	charge("acct_c", "zai/glm-x", "allowance", 4*day, 300, 0, 100, 2*usd, 0)
	charge("acct_c", "zai/glm-x", "prepaid", day, 100, 0, 100, usd, 0)
	charge("acct_c", "zai/glm-x", "prepaid", day, 100, 0, 100, 0, 1)
}

func TestPlansUsageExport(t *testing.T) {
	h, db := newTestExplorer(t, nil)
	now := time.Now().UTC()
	seedPlansUsage(t, db, now)
	resp := requestExplorer(t, h, http.MethodGet, "/admin/explorer/plans-usage", "operator-key")
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	raw := resp.Body.String()
	for _, leak := range []string{"acct_u", "acct_c", "acct_r", "acct_old", "account"} {
		if strings.Contains(raw, leak) {
			t.Fatalf("export leaks %q: %s", leak, raw)
		}
	}
	body := decodeObject(t, resp)
	subs := body["subscriptions"].([]any)
	if len(subs) != 3 {
		t.Fatalf("subscriptions=%v", subs)
	}
	// Ordered by start: starter (5d), unlimited (3d), pro (2d).
	byPlan := map[string]map[string]any{}
	for i, want := range []string{"starter", "unlimited", "pro"} {
		s := subs[i].(map[string]any)
		if s["plan"] != want || s["sub"] != float64(i+1) {
			t.Fatalf("subs[%d]=%v want plan %s", i, s, want)
		}
		byPlan[want] = s
	}
	// The starter period ends at the upgrade, not 30 days later.
	if byPlan["starter"]["end_utc"] != byPlan["pro"]["start_utc"] {
		t.Fatalf("starter end=%v pro start=%v", byPlan["starter"]["end_utc"], byPlan["pro"]["start_utc"])
	}
	if byPlan["unlimited"]["price_credits"] != float64(25*usd) {
		t.Fatalf("unlimited=%v", byPlan["unlimited"])
	}

	type key struct {
		sub       float64
		unlimited float64
	}
	got := map[key]map[string]float64{}
	for _, r := range body["usage"].([]any) {
		m := r.(map[string]any)
		k := key{m["sub"].(float64), m["unlimited_applied"].(float64)}
		if got[k] == nil {
			got[k] = map[string]float64{}
		}
		for _, f := range []string{"requests", "prompt_tokens", "cached_prompt_tokens", "completion_tokens", "gross_credits", "net_cash_credits"} {
			got[k][f] += m[f].(float64)
		}
	}
	check := func(k key, want map[string]float64) {
		t.Helper()
		for f, v := range want {
			if got[k][f] != v {
				t.Fatalf("usage %v %s=%v want %v (all=%v)", k, f, got[k][f], v, got)
			}
		}
	}
	check(key{2, 1}, map[string]float64{"requests": 2, "prompt_tokens": 1500, "cached_prompt_tokens": 400, "completion_tokens": 150})
	check(key{2, 0}, map[string]float64{"requests": 1, "gross_credits": float64(3 * usd), "net_cash_credits": float64(3 * usd)})
	check(key{1, 0}, map[string]float64{"requests": 2, "prompt_tokens": 2300, "gross_credits": float64(4 * usd), "net_cash_credits": float64(4 * usd)})
	check(key{3, 0}, map[string]float64{"requests": 1, "prompt_tokens": 100, "gross_credits": float64(usd), "net_cash_credits": float64(usd)})
	if _, ok := got[key{3, 1}]; ok {
		t.Fatalf("credit plan exported an Unlimited-covered row: %v", got)
	}
	if len(got) != 4 {
		t.Fatalf("usage groups=%v", got)
	}
}

func TestPlansUsageRenewExtendsAndEmpty(t *testing.T) {
	h, db := newTestExplorer(t, nil)
	now := time.Now().UTC()
	if body := decodeObject(t, requestExplorer(t, h, http.MethodGet, "/admin/explorer/plans-usage", "operator-key")); len(body["subscriptions"].([]any)) != 0 || len(body["usage"].([]any)) != 0 {
		t.Fatalf("empty db body=%v", body)
	}
	ev := `INSERT INTO plan_events (account_id, event_type, tier, price_credits, committed_credits, created_at_utc) VALUES ('a', ?, 'builder', 19000000, 19000000, ?)`
	first := now.Add(-25 * 24 * time.Hour)
	renew := now.Add(-24 * time.Hour)
	for _, e := range []struct {
		kind string
		at   time.Time
	}{{"subscribe", first}, {"renew", renew}} {
		if _, err := db.Exec(ev, e.kind, e.at.Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}
	subs := decodeObject(t, requestExplorer(t, h, http.MethodGet, "/admin/explorer/plans-usage", "operator-key"))["subscriptions"].([]any)
	if len(subs) != 2 {
		t.Fatalf("subs=%v", subs)
	}
	renewSub := subs[1].(map[string]any)
	// Live expiry (first+30d) extended by 30 days: first+60d, under the 60-day cap from the renewal.
	if want := first.Add(2 * planPeriod).Format(time.RFC3339); renewSub["end_utc"] != want {
		t.Fatalf("renew end=%v want %s", renewSub["end_utc"], want)
	}
}

func TestPlansUsageRequiresOperatorBearer(t *testing.T) {
	h, _ := newTestExplorer(t, nil)
	if resp := requestExplorer(t, h, http.MethodGet, "/admin/explorer/plans-usage", ""); resp.Code != http.StatusUnauthorized {
		t.Fatalf("no bearer status=%d", resp.Code)
	}
	if resp := requestExplorer(t, h, http.MethodGet, "/admin/explorer/plans-usage", "wrong"); resp.Code != http.StatusUnauthorized {
		t.Fatalf("wrong bearer status=%d", resp.Code)
	}
}

func TestPlansUsageOverlappingUnlimitedCountsUsageOnce(t *testing.T) {
	h, db := newTestExplorer(t, nil)
	now := time.Now().UTC()
	day := 24 * time.Hour
	// Charge A runs 10 days ago + 30d; charge B starts 4 days ago, overlapping A.
	aStart, bStart := now.Add(-10*day), now.Add(-4*day)
	fee := `INSERT INTO plan_fee_charges (id, account_id, tier, event_type, model, price_credits, period_start_ms, period_end_ms, created_at_utc)
		VALUES (?, 'acct_o', 'unlimited', ?, 'm', ?, ?, ?, ?)`
	for _, c := range []struct {
		id    int
		kind  string
		start time.Time
	}{{1, "subscribe", aStart}, {2, "renew", bStart}} {
		if _, err := db.Exec(fee, c.id, c.kind, 25*usd, c.start.UnixMilli(), c.start.Add(planPeriod).UnixMilli(), c.start.Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}
	ch := `INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day,
		prompt_tokens, completion_tokens, cached_prompt_tokens, prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok,
		completion_rate_per_mtok, global_multiplier_ppm, gross_credits, operator_credits, settle_reason, charged_at, unlimited_applied)
		VALUES (?, ?, 'acct_o', 'm', 'm', 'prepaid', ?, 100, 10, 0, 1000000, 0, 2000000, 1000000, 0, 0, 'ok', ?, 1)`
	for i, ago := range []time.Duration{6 * day, 2 * day} {
		at := now.Add(-ago)
		if _, err := db.Exec(ch, "h"+strings.Repeat("o", i+1), "r"+strings.Repeat("o", i+1), at.Format("2006-01-02"), at.Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}
	body := decodeObject(t, requestExplorer(t, h, http.MethodGet, "/admin/explorer/plans-usage", "operator-key"))
	subs := body["subscriptions"].([]any)
	if len(subs) != 2 {
		t.Fatalf("subs=%v", subs)
	}
	a, b := subs[0].(map[string]any), subs[1].(map[string]any)
	if a["end_utc"] != b["start_utc"] {
		t.Fatalf("A's window must end at B's start: A=%v B=%v", a, b)
	}
	if a["period_end_utc"] != aStart.Add(planPeriod).Format(time.RFC3339) {
		t.Fatalf("A keeps its paid period: %v", a)
	}
	perSub := map[float64]float64{}
	for _, r := range body["usage"].([]any) {
		m := r.(map[string]any)
		perSub[m["sub"].(float64)] += m["requests"].(float64)
	}
	if perSub[1] != 1 || perSub[2] != 1 {
		t.Fatalf("each request must be counted once, in the charge that covered it: %v", perSub)
	}
}

func TestPlansUsageTruncatesToNewestPurchases(t *testing.T) {
	h, db := newTestExplorer(t, nil)
	old := plansUsageMaxPurchases
	plansUsageMaxPurchases = 2
	t.Cleanup(func() { plansUsageMaxPurchases = old })
	now := time.Now().UTC()
	ev := `INSERT INTO plan_events (account_id, event_type, tier, price_credits, committed_credits, created_at_utc) VALUES (?, 'subscribe', 'starter', 9000000, 9000000, ?)`
	for i, ago := range []int{3, 2, 1} {
		if _, err := db.Exec(ev, "acct_t"+strings.Repeat("x", i), now.Add(-time.Duration(ago)*24*time.Hour).Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}
	body := decodeObject(t, requestExplorer(t, h, http.MethodGet, "/admin/explorer/plans-usage", "operator-key"))
	subs := body["subscriptions"].([]any)
	if body["truncated"] != true || len(subs) != 2 {
		t.Fatalf("truncated=%v subs=%v", body["truncated"], subs)
	}
	if want := now.Add(-2 * 24 * time.Hour).Format(time.RFC3339); subs[0].(map[string]any)["start_utc"] != want {
		t.Fatalf("oldest purchase must be dropped: %v", subs)
	}
}

func TestPlansUsageQueryUsesAccountIndex(t *testing.T) {
	_, db := newTestExplorer(t, nil)
	rows, err := db.Query(`EXPLAIN QUERY PLAN `+plansUsageSQL, `[{"s":1,"a":"x","c":0,"ld":"2026-01-01","hd":"2026-01-02","l":"2026-01-01T00:00:00","h":"2026-01-02T00:00:00"}]`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	joined := strings.Join(plan, "\n")
	if !strings.Contains(joined, "idx_routed_charges_account ") && !strings.Contains(joined, "idx_routed_charges_account(") {
		t.Fatalf("usage query must seek idx_routed_charges_account:\n%s", joined)
	}
	if strings.Contains(joined, "SCAN c") || strings.Contains(joined, "SCAN routed_billing_charges") {
		t.Fatalf("usage query scans routed_billing_charges:\n%s", joined)
	}
}

// The replay must agree with billing's own SubscribePlan: drive a subscribe,
// an early renew and an upgrade through it and compare.
func TestPlansUsageReplayMatchesSubscribePlan(t *testing.T) {
	h, db := newTestExplorer(t, nil)
	store, err := billing.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Now().UTC()
	t0 := now.Add(-50 * 24 * time.Hour)
	deposit := func(nonce string, credits int64, at time.Time) {
		t.Helper()
		payer := "0xpayer"
		if _, err := store.BeginPrepaidPayment(ctx, billing.PrepaidPayment{
			Payer: payer, Nonce: nonce, AccountID: "acct_p", PayTo: "0xrecipient",
			AmountCredits: credits, FromBlock: 1, ValidBefore: at.Add(time.Hour).Unix(),
		}, at); err != nil {
			t.Fatal(err)
		}
		if err := store.CreditPrepaidPayment(ctx, payer, nonce, "0xtx-"+nonce, at); err != nil {
			t.Fatal(err)
		}
	}
	deposit("n1", 200*usd, t0)
	subscribe := func(tier string, at time.Time) billing.PlanSubscription {
		t.Helper()
		sub, err := store.SubscribePlan(ctx, "acct_p", tier, true, at)
		if err != nil {
			t.Fatalf("SubscribePlan(%s): %v", tier, err)
		}
		return sub
	}
	subscribe("builder", t0)
	renewed := subscribe("builder", t0.Add(25*24*time.Hour)) // inside the 7-day renewal window: extends
	upgraded := subscribe("pro", t0.Add(40*24*time.Hour))

	body := decodeObject(t, requestExplorer(t, h, http.MethodGet, "/admin/explorer/plans-usage", "operator-key"))
	subs := body["subscriptions"].([]any)
	if len(subs) != 3 {
		t.Fatalf("subs=%v", subs)
	}
	norm := func(ts string) string {
		t.Helper()
		v, err := time.Parse(time.RFC3339Nano, ts)
		if err != nil {
			t.Fatal(err)
		}
		return v.UTC().Format(time.RFC3339)
	}
	renew, pro := subs[1].(map[string]any), subs[2].(map[string]any)
	if renew["period_end_utc"] != norm(renewed.ExpiresAtUTC) {
		t.Fatalf("replayed renew expiry %v, SubscribePlan gave %s", renew["period_end_utc"], renewed.ExpiresAtUTC)
	}
	if renew["end_utc"] != pro["start_utc"] {
		t.Fatalf("renew window must end at the upgrade: %v %v", renew, pro)
	}
	if pro["period_end_utc"] != norm(upgraded.ExpiresAtUTC) || pro["plan"] != "pro" {
		t.Fatalf("upgrade %v, SubscribePlan gave %s", pro, upgraded.ExpiresAtUTC)
	}
	if body["skipped_events"] != float64(0) {
		t.Fatalf("skipped_events=%v", body["skipped_events"])
	}
}

func TestPlansUsageDropsAccountWithUnparseableEvent(t *testing.T) {
	h, db := newTestExplorer(t, nil)
	now := time.Now().UTC()
	ev := `INSERT INTO plan_events (account_id, event_type, tier, price_credits, committed_credits, created_at_utc) VALUES (?, ?, 'builder', 19000000, 19000000, ?)`
	for _, r := range []struct{ account, kind, at string }{
		{"acct_bad", "subscribe", "not-a-time"},
		{"acct_bad", "renew", now.Add(-24 * time.Hour).Format(time.RFC3339Nano)},
		{"acct_ok", "subscribe", now.Add(-24 * time.Hour).Format(time.RFC3339Nano)},
	} {
		if _, err := db.Exec(ev, r.account, r.kind, r.at); err != nil {
			t.Fatal(err)
		}
	}
	body := decodeObject(t, requestExplorer(t, h, http.MethodGet, "/admin/explorer/plans-usage", "operator-key"))
	if subs := body["subscriptions"].([]any); len(subs) != 1 {
		t.Fatalf("only acct_ok's purchase may be exported: %v", subs)
	}
	if body["skipped_events"] != float64(2) {
		t.Fatalf("skipped_events=%v want 2", body["skipped_events"])
	}
}

func TestPlansUsageNetsPromoCreditsOutOfCashRevenue(t *testing.T) {
	h, db := newTestExplorer(t, nil)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("exec: %v\n%s", err, q)
		}
	}
	subAt := now.Add(-3 * 24 * time.Hour)
	useAt := now.Add(-24 * time.Hour)
	useDay := useAt.Format("2006-01-02")

	exec(`INSERT INTO plan_events (account_id, event_type, tier, price_credits, committed_credits, created_at_utc)
		VALUES ('acct_promo', 'subscribe', 'builder', ?, ?, ?)`, 19*usd, 19*usd, subAt.Format(time.RFC3339Nano))

	ch := `INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day,
		prompt_tokens, completion_tokens, cached_prompt_tokens, prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok,
		completion_rate_per_mtok, global_multiplier_ppm, gross_credits, operator_credits, settle_reason, charged_at, unlimited_applied)
		VALUES (?, ?, 'acct_promo', 'm', 'zai/glm-x', ?, ?, 1000, 500, 0, 1000000, 0, 2000000, 1000000, ?, ?, 'ok', ?, 0)`
	promo := `INSERT INTO promo_credit_charges (account_id, request_id, source_type, gross_credits, promo_credits, usdc_credits, created_at_utc)
		VALUES ('acct_promo', ?, 'routed', ?, ?, ?, ?)`

	// 1. Partially promo-funded: $4 gross, $1.50 promo -> $2.50 net cash
	exec(ch, "hp1", "rp1", "prepaid", useDay, 4*usd, 4*usd, useAt.Format(time.RFC3339Nano))
	exec(promo, "rp1", 4*usd, usd+usd/2, 2*usd+usd/2, useAt.Format(time.RFC3339Nano))
	// 2. 100% promo-funded: $2 gross, $2 promo -> $0 net cash
	exec(ch, "hp2", "rp2", "prepaid", useDay, 2*usd, 2*usd, useAt.Format(time.RFC3339Nano))
	exec(promo, "rp2", 2*usd, 2*usd, 0, useAt.Format(time.RFC3339Nano))
	// 3. 100% cash-funded: $3 gross, no promo -> $3 net cash
	exec(ch, "hp3", "rp3", "prepaid", useDay, 3*usd, 3*usd, useAt.Format(time.RFC3339Nano))
	// 4. Allowance-funded: $5 gross -> $0 gross_credits, $0 net_cash_credits
	exec(ch, "hp4", "rp4", "allowance", useDay, 5*usd, 5*usd, useAt.Format(time.RFC3339Nano))

	resp := requestExplorer(t, h, http.MethodGet, "/admin/explorer/plans-usage", "operator-key")
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	body := decodeObject(t, resp)
	usage := body["usage"].([]any)
	if len(usage) != 1 {
		t.Fatalf("usage=%v want 1 grouped row", usage)
	}
	row := usage[0].(map[string]any)
	if row["gross_credits"] != float64(9*usd) {
		t.Fatalf("gross_credits=%v want %v", row["gross_credits"], float64(9*usd))
	}
	if row["net_cash_credits"] != float64(5*usd+usd/2) {
		t.Fatalf("net_cash_credits=%v want %v", row["net_cash_credits"], float64(5*usd+usd/2))
	}
	if row["requests"] != float64(4) {
		t.Fatalf("requests=%v want 4", row["requests"])
	}
}
