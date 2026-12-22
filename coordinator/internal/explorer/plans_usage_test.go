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
	dailyArg := `[{"s":1,"a":"x","c":0,"l":"2026-01-02","h":"2026-01-05"}]`
	hourlyArg := `[{"s":1,"a":"x","c":0,"l":"2026-01-01T15","h":"2026-01-02T00"}]`
	rawArg := `[{"s":1,"a":"x","c":0,"l":"2026-01-01T14:23:00","h":"2026-01-01T15:00:00","g":1}]`
	rows, err := db.Query(`EXPLAIN QUERY PLAN `+plansUsageSQL, dailyArg, hourlyArg, rawArg, "2026-01-01", "2026-01-06T24")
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
	for _, want := range []string{
		"idx_rcdr_account_day",
		"idx_rchr_account_hour",
		"idx_routed_charges_account_charged_at",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("usage query must seek %s:\n%s", want, joined)
		}
	}
	for _, bad := range []string{"idx_routed_charges_charged_at", "SCAN c", "SCAN d", "SCAN h", "SCAN routed_billing_charges", "SCAN routed_charge_daily_rollup", "SCAN routed_charge_hourly_rollup"} {
		if strings.Contains(joined, bad) {
			t.Fatalf("usage query performed unexpected scan %q:\n%s", bad, joined)
		}
	}
	if !strings.Contains(joined, "SCAN pd") {
		t.Fatalf("pending CTE must drive from routed_charge_promo_pending:\n%s", joined)
	}
}

func TestAppendPlanUsageWindowPartitionsSecondsExactly(t *testing.T) {
	base := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name    string
		start   time.Time
		end     time.Time
		clamped bool
	}{
		{"same_second_empty", base.Add(10*time.Second + 100*time.Millisecond), base.Add(10*time.Second + 900*time.Millisecond), false},
		{"same_hour_hist", base.Add(14*time.Hour + 10*time.Minute + 5*time.Second), base.Add(14*time.Hour + 40*time.Minute + 9*time.Second), false},
		{"same_hour_now", base.Add(14*time.Hour + 10*time.Minute), base.Add(14*time.Hour + 40*time.Minute), true},
		{"adjacent_hours_hist", base.Add(14*time.Hour + 50*time.Minute), base.Add(15*time.Hour + 10*time.Minute), false},
		{"adjacent_hours_now", base.Add(14*time.Hour + 50*time.Minute), base.Add(15*time.Hour + 10*time.Minute), true},
		{"exact_hour_start_to_now", base.Add(15 * time.Hour), base.Add(15*time.Hour + 22*time.Minute + 11*time.Second), true},
		{"exact_minute_30", base.Add(14*time.Hour + 30*time.Minute), base.Add(16*time.Hour + 30*time.Minute), false},
		{"non_utc_location", base.Add(14*time.Hour + 10*time.Minute).In(time.FixedZone("ICT", 7*3600)), base.Add(39*time.Hour + 45*time.Minute).In(time.FixedZone("EST", -5*3600)), false},
		{"exact_day_boundaries", base, base.Add(48 * time.Hour), false},
		{"multiday_hist", base.Add(14*time.Hour + 23*time.Minute + 45*time.Second), base.Add(72*time.Hour + 8*time.Hour + 11*time.Minute + 2*time.Second), false},
		{"multiday_now", base.Add(14*time.Hour + 23*time.Minute + 45*time.Second), base.Add(72*time.Hour + 8*time.Hour + 11*time.Minute + 2*time.Second), true},
		{"multiday_exact_hour_now", base.Add(14 * time.Hour), base.Add(48*time.Hour + 3*time.Hour), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var daily, hourly []planUsageRange
			var raw []planUsageRawRange
			appendPlanUsageWindow(&daily, &hourly, &raw, 1, "acct", 0, tc.start, tc.end, tc.clamped)
			if tc.name == "same_hour_now" && (len(hourly) != 0 || len(raw) != 1 || raw[0].Sign != 1) {
				t.Fatalf("same_hour_now should emit a single positive raw range, got hourly=%+v raw=%+v", hourly, raw)
			}

			lo := tc.start.UTC().Truncate(time.Second)
			hi := tc.end.UTC().Truncate(time.Second)
			// Verify every second in [base, base+96h) has net weight 1 iff inside [lo, hi).
			scanStart := base.Add(-time.Hour)
			scanEnd := base.Add(96 * time.Hour)
			for sec := scanStart; sec.Before(scanEnd); sec = sec.Add(time.Second) {
				d := sec.Format("2006-01-02")
				h := sec.Format("2006-01-02T15")
				s := sec.Format(plansUsageSecondLayout)
				weight := 0
				for _, r := range daily {
					if d >= r.Lo && d < r.Hi {
						weight++
					}
				}
				for _, r := range hourly {
					if h >= r.Lo && h < r.Hi {
						weight++
					}
				}
				for _, r := range raw {
					if s >= r.Lo && s < r.Hi {
						weight += r.Sign
					}
				}
				want := 0
				if !sec.Before(lo) && sec.Before(hi) {
					want = 1
				}
				if weight != want {
					t.Fatalf("at %s: weight=%d want %d (lo=%s hi=%s daily=%+v hourly=%+v raw=%+v)",
						s, weight, want, lo.Format(plansUsageSecondLayout), hi.Format(plansUsageSecondLayout), daily, hourly, raw)
				}
			}
		})
	}
}

func TestPlansUsageBoundarySecondsMatchLegacyQueryAndEndToEndClose(t *testing.T) {
	_, db := newTestExplorer(t, nil)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	// Ensure now is not at exact :00:00 so the negative-now tail is exercised.
	if now.Minute() == 0 && now.Second() == 0 {
		now = now.Add(5 * time.Second)
	}
	dayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	subStart := dayStart.Add(-3*24*time.Hour + 14*time.Hour + 23*time.Minute + 45*time.Second)
	subEnd := subStart.Add(planPeriod)

	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("exec: %v\n%s", err, q)
		}
	}
	exec(`INSERT INTO plan_fee_charges (id, account_id, tier, event_type, model, price_credits, period_start_ms, period_end_ms, created_at_utc)
		VALUES (1, 'acct_b', 'unlimited', 'subscribe', 'm', ?, ?, ?, ?)`,
		25*usd, subStart.UnixMilli(), subEnd.UnixMilli(), subStart.Format(time.RFC3339Nano))

	// Place rows around every boundary (start, start hour, midnight, current hour, now, now+1s skew).
	ch := `INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day,
		prompt_tokens, completion_tokens, cached_prompt_tokens, prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok,
		completion_rate_per_mtok, global_multiplier_ppm, gross_credits, operator_credits, settle_reason, charged_at, unlimited_applied)
		VALUES (?, ?, 'acct_b', 'raw-m', ?, ?, ?, ?, ?, ?, 1000000, 0, 2000000, 1000000, ?, ?, 'ok', ?, ?)`
	promo := `INSERT INTO promo_credit_charges (account_id, request_id, source_type, gross_credits, promo_credits, usdc_credits, created_at_utc)
		VALUES ('acct_b', ?, 'routed', ?, ?, ?, ?)`

	curHour := time.Date(now.Year(), now.Month(), now.Day(), now.Hour(), 0, 0, 0, time.UTC)
	points := []struct {
		id      string
		at      time.Time
		norm    string
		funding string
		gross   int64
		promo   int64
		unl     int
	}{
		{"before_start", subStart.Add(-time.Second), "m/a", "prepaid", 100, 0, 0},
		{"at_start", subStart, "m/a", "prepaid", 200, 50, 0},
		{"after_start", subStart.Add(time.Second), "", "prepaid", 300, 300, 0},
		{"before_next_hr", subStart.Truncate(time.Hour).Add(time.Hour - time.Second), "m/a", "allowance", 400, 0, 0},
		{"at_next_hr", subStart.Truncate(time.Hour).Add(time.Hour), "m/a", "prepaid", 500, 0, 1},
		{"interior_mid", dayStart.Add(-24*time.Hour - time.Second), "m/a", "prepaid", 600, 200, 0},
		{"at_midnight", dayStart, "m/a", "prepaid", 700, 0, 0},
		{"cur_hour_start", curHour, "m/a", "prepaid", 800, 100, 0},
		{"just_before_now", now.Add(-time.Second), "m/a", "prepaid", 900, 0, 0},
		{"at_now_excluded", now, "m/a", "prepaid", 1111, 0, 0},
		{"after_now_skew", now.Add(2 * time.Second), "m/a", "prepaid", 2222, 0, 0},
	}
	for _, pt := range points {
		// Admission day is 1 day earlier on one row to ensure day != substr(charged_at,1,10) works.
		admDay := pt.at.Add(-24 * time.Hour).Format("2006-01-02")
		exec(ch, "h_"+pt.id, "r_"+pt.id, pt.norm, pt.funding, admDay, 100, 20, 10, pt.gross, pt.gross, pt.at.Format(time.RFC3339Nano), pt.unl)
		if pt.promo > 0 {
			exec(promo, "r_"+pt.id, pt.gross, pt.promo, pt.gross-pt.promo, pt.at.Format(time.RFC3339Nano))
		}
	}

	gotBody, err := (Store{}).PlansUsage(ctx, db, now)
	if err != nil {
		t.Fatalf("PlansUsage: %v", err)
	}
	// Differential check against the legacy raw-table query for the exact same window.
	legacyRows, err := queryMaps(ctx, db, `
		SELECT 1 AS sub,
		       substr(c.charged_at, 1, 10) AS day,
		       COALESCE(NULLIF(c.normalized_model, ''), c.model) AS model,
		       c.unlimited_applied AS unlimited_applied,
		       COUNT(*) AS requests,
		       COALESCE(SUM(c.prompt_tokens), 0) AS prompt_tokens,
		       COALESCE(SUM(c.cached_prompt_tokens), 0) AS cached_prompt_tokens,
		       COALESCE(SUM(c.completion_tokens), 0) AS completion_tokens,
		       COALESCE(SUM(CASE WHEN c.funding = 'prepaid' THEN c.gross_credits ELSE 0 END), 0) AS gross_credits,
		       COALESCE(SUM(CASE WHEN c.funding = 'prepaid' THEN MAX(c.gross_credits - COALESCE(p.promo_credits, 0), 0) ELSE 0 END), 0) AS net_cash_credits
		FROM routed_billing_charges c
		LEFT JOIN promo_credit_charges p
		  ON p.account_id = c.account_id AND p.request_id = c.request_id AND p.source_type = 'routed'
		WHERE c.account_id = 'acct_b' AND c.funding IN ('prepaid', 'allowance')
		  AND substr(c.charged_at, 1, 19) >= ? AND substr(c.charged_at, 1, 19) < ?
		GROUP BY 1, 2, 3, 4 ORDER BY 1, 2, 3, 4`,
		subStart.Format(plansUsageSecondLayout), now.Format(plansUsageSecondLayout))
	if err != nil {
		t.Fatalf("legacy query: %v", err)
	}
	gotUsage := gotBody["usage"].([]map[string]any)
	if len(gotUsage) != len(legacyRows) {
		t.Fatalf("usage len=%d want %d\ngot=%+v\nwant=%+v", len(gotUsage), len(legacyRows), gotUsage, legacyRows)
	}
	for i := range legacyRows {
		for _, k := range []string{"sub", "day", "model", "unlimited_applied", "requests", "prompt_tokens", "cached_prompt_tokens", "completion_tokens", "gross_credits", "net_cash_credits"} {
			if gotUsage[i][k] != legacyRows[i][k] {
				t.Fatalf("row[%d].%s=%v want %v (got=%+v want=%+v)", i, k, gotUsage[i][k], legacyRows[i][k], gotUsage[i], legacyRows[i])
			}
		}
	}

	// Drain pending promo deltas via BackfillRoutedChargeRollupsSync and confirm exact same result.
	bStore, err := billing.NewStore(db)
	if err != nil {
		t.Fatalf("billing.NewStore drain: %v", err)
	}
	if err := bStore.BackfillRoutedChargeRollupsSync(ctx); err != nil {
		t.Fatalf("BackfillRoutedChargeRollupsSync: %v", err)
	}
	gotAfterDrain, err := (Store{}).PlansUsage(ctx, db, now)
	if err != nil {
		t.Fatalf("PlansUsage after drain: %v", err)
	}
	gotUsage2 := gotAfterDrain["usage"].([]map[string]any)
	if len(gotUsage2) != len(legacyRows) {
		t.Fatalf("after drain len=%d want %d", len(gotUsage2), len(legacyRows))
	}
	for i := range legacyRows {
		for _, k := range []string{"sub", "day", "model", "unlimited_applied", "requests", "prompt_tokens", "cached_prompt_tokens", "completion_tokens", "gross_credits", "net_cash_credits"} {
			if gotUsage2[i][k] != legacyRows[i][k] {
				t.Fatalf("after drain row[%d].%s=%v want %v", i, k, gotUsage2[i][k], legacyRows[i][k])
			}
		}
	}
}

func TestPlansUsageEndToEndCloseRoutedHoldZeroPending(t *testing.T) {
	h, db := newTestExplorer(t, nil)
	bStore, err := billing.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	subStart := now.Add(-25 * time.Hour)
	if _, err := db.ExecContext(ctx, `INSERT INTO plan_fee_charges (id, account_id, tier, event_type, model, price_credits, period_start_ms, period_end_ms, created_at_utc)
		VALUES (1, 'acct_live', 'unlimited', 'subscribe', 'm', ?, ?, ?, ?)`,
		25*usd, subStart.UnixMilli(), subStart.Add(planPeriod).UnixMilli(), subStart.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO prepaid_balances (account_id, paid_credits, spent_credits) VALUES ('acct_live', 50000000, 0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO promo_credit_balances (account_id, granted_credits, spent_credits) VALUES ('acct_live', 1500, 0)`); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		req string
		tok int64
		at  time.Time
	}{
		{"live_full", 1000, now.Add(-2 * time.Hour)},
		{"live_part", 2000, now.Add(-10 * time.Minute)},
	} {
		hold, err := bStore.AdmitRoutedHold(ctx, billing.RoutedHoldAdmission{
			RequestID: tc.req, AccountID: "acct_live", Model: "m", NormalizedModel: "m/norm",
			Funding: billing.RoutedFundingPrepaid, Day: tc.at.Format("2006-01-02"),
			MaxPromptTokens: tc.tok, PromptRatePerMtok: 1_000_000, CompletionRateMtok: 2_000_000,
			GlobalMultiplierPPM: 1_000_000, Now: tc.at,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := bStore.CloseRoutedHold(ctx, billing.RoutedCloseInput{
			HoldID: hold.HoldID, PromptTokens: tc.tok, SettleReason: "ok", Now: tc.at,
		}); err != nil {
			t.Fatal(err)
		}
	}
	var pending int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM routed_charge_promo_pending`).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("pending=%d err=%v want 0", pending, err)
	}
	body := decodeObject(t, requestExplorer(t, h, http.MethodGet, "/admin/explorer/plans-usage", "operator-key"))
	var gross, net float64
	for _, r := range body["usage"].([]any) {
		m := r.(map[string]any)
		gross += m["gross_credits"].(float64)
		net += m["net_cash_credits"].(float64)
	}
	if gross != 3000 || net != 1500 {
		t.Fatalf("gross=%v net=%v want 3000 / 1500 (body=%v)", gross, net, body["usage"])
	}
}

func TestPlansUsageCreditPlanIgnoresPendingUnlimitedPromo(t *testing.T) {
	_, db := newTestExplorer(t, nil)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Hour).Add(10 * time.Minute)
	subStart := now.Add(-48 * time.Hour)
	useAt := now.Add(-24 * time.Hour)
	day := useAt.Format("2006-01-02")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("exec: %v\n%s", err, q)
		}
	}
	exec(`INSERT INTO plan_events (account_id, event_type, tier, price_credits, committed_credits, created_at_utc)
		VALUES ('acct_cu', 'subscribe', 'builder', 19000000, 19000000, ?)`, subStart.Format(time.RFC3339Nano))
	exec(`INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day,
		prompt_tokens, completion_tokens, cached_prompt_tokens, prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok,
		completion_rate_per_mtok, global_multiplier_ppm, gross_credits, operator_credits, settle_reason, charged_at, unlimited_applied)
		VALUES
		('h_pay', 'r_pay', 'acct_cu', 'm', 'm/a', 'prepaid', ?, 10, 5, 0, 1000000, 0, 2000000, 1000000, 1000, 1000, 'ok', ?, 0),
		('h_unl', 'r_unl', 'acct_cu', 'm', 'm/a', 'prepaid', ?, 10, 5, 0, 1000000, 0, 2000000, 1000000, 500, 500, 'ok', ?, 1)`,
		day, useAt.Format(time.RFC3339Nano), day, useAt.Format(time.RFC3339Nano))
	exec(`INSERT INTO promo_credit_charges (account_id, request_id, source_type, gross_credits, promo_credits, usdc_credits, created_at_utc)
		VALUES ('acct_cu', 'r_unl', 'routed', 500, 500, 0, ?)`, useAt.Format(time.RFC3339Nano))

	got, err := (Store{}).PlansUsage(ctx, db, now)
	if err != nil {
		t.Fatalf("PlansUsage: %v", err)
	}
	usage := got["usage"].([]map[string]any)
	if len(usage) != 1 || usage[0]["gross_credits"] != int64(1000) || usage[0]["net_cash_credits"] != int64(1000) {
		t.Fatalf("credit plan usage should ignore unlimited_applied=1 pending promo: %+v", usage)
	}
}

func TestAppendPlanUsageWindowLeapDayAndYearRollover(t *testing.T) {
	start := time.Date(2024, 2, 28, 23, 15, 0, 0, time.UTC)
	end := time.Date(2024, 3, 1, 0, 45, 0, 0, time.UTC)
	var daily, hourly []planUsageRange
	var raw []planUsageRawRange
	appendPlanUsageWindow(&daily, &hourly, &raw, 1, "acct", 0, start, end, false)
	if len(daily) != 1 || daily[0].Lo != "2024-02-29" || daily[0].Hi != "2024-03-01" {
		t.Fatalf("expected leap day 2024-02-29 in daily range, got %+v", daily)
	}
	yStart := time.Date(2026, 12, 31, 23, 10, 0, 0, time.UTC)
	yEnd := time.Date(2027, 1, 2, 0, 20, 0, 0, time.UTC)
	daily, hourly, raw = nil, nil, nil
	appendPlanUsageWindow(&daily, &hourly, &raw, 1, "acct", 0, yStart, yEnd, false)
	if len(daily) != 1 || daily[0].Lo != "2027-01-01" || daily[0].Hi != "2027-01-02" {
		t.Fatalf("expected year rollover 2027-01-01 in daily range, got %+v", daily)
	}
}

func TestPlansUsageOldCreditPlanStartAfterHourlyPrune(t *testing.T) {
	_, db := newTestExplorer(t, nil)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Hour).Add(15 * time.Minute)
	// Credit plan starting 179 days ago at :10 whose current expiry runs 60 days
	// (so end_utc is inside the 120d window and start triggers minute < 30
	// negative-prefix branch unless retainedFloor falls back to raw Sign: +1).
	subStart := now.Add(-179 * 24 * time.Hour).Truncate(time.Hour).Add(10 * time.Minute)
	subEnd := subStart.Add(60 * 24 * time.Hour)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("exec: %v\n%s", err, q)
		}
	}
	exec(`INSERT INTO plan_events (account_id, event_type, tier, price_credits, committed_credits, created_at_utc) VALUES
		('acct_179', 'subscribe', 'builder', 19000000, 19000000, ?)`,
		subStart.Format(time.RFC3339Nano))
	exec(`INSERT INTO plan_subscriptions (account_id, tier, price_credits, wholesale_tier, daily_bonus_tokens, started_at_utc, expires_at_utc, auto_renew, status, updated_at_utc) VALUES
		('acct_179', 'builder', 19000000, 't1', 0, ?, ?, 1, 'active', ?)`,
		subStart.Format(time.RFC3339Nano), subEnd.Format(time.RFC3339Nano), subStart.Format(time.RFC3339Nano))

	ch := `INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day,
		prompt_tokens, completion_tokens, cached_prompt_tokens, prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok,
		completion_rate_per_mtok, global_multiplier_ppm, gross_credits, operator_credits, settle_reason, charged_at, unlimited_applied)
		VALUES (?, ?, 'acct_179', 'm', 'm/a', 'prepaid', ?, 100, 20, 0, 1000000, 0, 2000000, 1000000, ?, ?, 'ok', ?, 0)`
	points := []struct {
		id    string
		at    time.Time
		gross int64
	}{
		{"before", subStart.Add(-5 * time.Minute), 111},
		{"in_start_hr", subStart.Add(15 * time.Minute), 200},
		{"later_start_day", subStart.Add(5 * time.Hour), 300},
		{"recent", now.Add(-150 * 24 * time.Hour), 400},
	}
	for _, pt := range points {
		exec(ch, "h_"+pt.id, "r_"+pt.id, pt.at.Format("2006-01-02"), pt.gross, pt.gross, pt.at.Format(time.RFC3339Nano))
	}
	// Simulate aggressive pruning leaving only hourly rows from -150d onward.
	cutoff := now.Add(-150 * 24 * time.Hour).Format("2006-01-02T15")
	exec(`DELETE FROM routed_charge_hourly_rollup WHERE hour_utc < ?`, cutoff)

	got, err := (Store{}).PlansUsage(ctx, db, now)
	if err != nil {
		t.Fatalf("PlansUsage: %v", err)
	}
	var reqs, gross, net int64
	for _, row := range got["usage"].([]map[string]any) {
		reqs += row["requests"].(int64)
		gross += row["gross_credits"].(int64)
		net += row["net_cash_credits"].(int64)
	}
	if reqs != 3 || gross != 900 || net != 900 {
		t.Fatalf("old pruned credit plan usage=%+v (reqs=%d gross=%d net=%d) want 3/900/900", got["usage"], reqs, gross, net)
	}
	// Also verify RoutedChargeHourlyRetentionDays covers 120d + 60d + 1d lookback.
	if billing.RoutedChargeHourlyRetentionDays <= plansUsageWindowDays+60+1 {
		t.Fatalf("RoutedChargeHourlyRetentionDays=%d too small for PlansUsage lookback", billing.RoutedChargeHourlyRetentionDays)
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
