package billing

import (
	"context"
	"math/rand"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
)

var memberTestDay0 = time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)

func memberDay(n int) time.Time { return memberTestDay0.Add(time.Duration(n-1) * 24 * time.Hour) }

func memberTestConfig() config.MemberTiersConfig {
	return config.MemberTiersConfig{
		Enabled:     true,
		DiscountBps: map[string]int{"starter": 500, "builder": 800, "pro": 1000, "max": 1200},
		Models:      []string{"deepseek/deepseek-v4.1-flash-1214", "qwen-4-35b-a3b-uncensored"},
	}
}

func TestMemberStatusReachAndKeep(t *testing.T) {
	deposits := []memberDeposit{
		{at: memberDay(1), credits: 9_000_000},
		{at: memberDay(25), credits: 10_000_000},
		{at: memberDay(40), credits: 40_000_000},
	}
	cases := []struct {
		day   int
		tier  string
		until int
		total int64
	}{
		{1, "starter", 31, 9_000_000},
		{24, "starter", 31, 9_000_000},
		{25, "builder", 55, 19_000_000},
		// Day 1's deposit ages out of the total, but Builder is kept.
		{31, "builder", 55, 10_000_000},
		{40, "pro", 70, 50_000_000},
		{69, "pro", 70, 40_000_000},
		{70, "", 0, 0},
	}
	for _, c := range cases {
		st := memberStatusAt(deposits, memberDay(c.day))
		if st.Tier != c.tier {
			t.Fatalf("day %d: tier %q, want %q", c.day, st.Tier, c.tier)
		}
		if st.Deposits30dCredits != c.total {
			t.Fatalf("day %d: 30-day total %d, want %d", c.day, st.Deposits30dCredits, c.total)
		}
		if c.tier != "" {
			if want := memberDay(c.until).Format(time.RFC3339Nano); st.ActiveUntilUTC != want {
				t.Fatalf("day %d: until %s, want %s", c.day, st.ActiveUntilUTC, want)
			}
		} else if st.ActiveUntilUTC != "" {
			t.Fatalf("day %d: expected no tier end, got %s", c.day, st.ActiveUntilUTC)
		}
	}
}

func TestMemberStatusSmallTopUpsAddUpAndNextTier(t *testing.T) {
	deposits := []memberDeposit{
		{at: memberDay(1), credits: 5_000_000},
		{at: memberDay(2), credits: 5_000_000},
	}
	st := memberStatusAt(deposits, memberDay(2))
	if st.Tier != "starter" || st.NextTier != "builder" || st.NextTierShortfallCredits != 9_000_000 {
		t.Fatalf("after $5+$5: %+v", st)
	}
	deposits = append(deposits, memberDeposit{at: memberDay(3), credits: 10_000_000})
	st = memberStatusAt(deposits, memberDay(3))
	if st.Tier != "builder" || st.NextTier != "pro" || st.NextTierShortfallCredits != 29_000_000 {
		t.Fatalf("after $5+$5+$10: %+v", st)
	}
	// Under $9 in total is no tier.
	st = memberStatusAt([]memberDeposit{{at: memberDay(1), credits: 8_999_999}}, memberDay(1))
	if st.Tier != "" || st.NextTier != "starter" || st.NextTierShortfallCredits != 1 {
		t.Fatalf("under threshold: %+v", st)
	}
	// Max has no next tier.
	st = memberStatusAt([]memberDeposit{{at: memberDay(1), credits: 149_000_000}}, memberDay(1))
	if st.Tier != "max" || st.NextTier != "" || st.NextTierShortfallCredits != 0 {
		t.Fatalf("max: %+v", st)
	}
}

func TestMemberStatusLowerTierOutlastsExpiredHigherTier(t *testing.T) {
	deposits := []memberDeposit{
		{at: memberDay(1), credits: 49_000_000}, // Pro until day 31
		{at: memberDay(20), credits: 1_000_000}, // total 50M: Pro again, until day 50
	}
	if st := memberStatusAt(deposits, memberDay(45)); st.Tier != "pro" {
		t.Fatalf("day 45: %+v", st)
	}
	deposits = []memberDeposit{
		{at: memberDay(1), credits: 49_000_000},  // Pro until day 31
		{at: memberDay(35), credits: 19_000_000}, // Builder until day 65
	}
	st := memberStatusAt(deposits, memberDay(32))
	if st.Tier != "" {
		t.Fatalf("day 32 between tiers: %+v", st)
	}
	st = memberStatusAt(deposits, memberDay(36))
	if st.Tier != "builder" {
		t.Fatalf("day 36: %+v", st)
	}
}

func TestMemberStatusIgnoresFutureDeposits(t *testing.T) {
	st := memberStatusAt([]memberDeposit{{at: memberDay(5), credits: 149_000_000}}, memberDay(4))
	if st.Tier != "" || st.Deposits30dCredits != 0 {
		t.Fatalf("future deposit counted: %+v", st)
	}
}

func TestApplyMemberPricing(t *testing.T) {
	base := RateCardEntry{PromptCreditsPerMtok: 100_000, CompletionCreditsPerMtok: 400_000}
	base.SetPromptCacheHitCreditsPerMtok(20_000)

	// 10% off every token class.
	got, mult, ok := applyMemberPricing(base, 1_000_000, memberPricing{discountBps: 1000})
	if !ok || mult != globalMultiplierDenom {
		t.Fatalf("discount not applied: ok=%v mult=%d", ok, mult)
	}
	if got.PromptCreditsPerMtok != 90_000 || got.CompletionCreditsPerMtok != 360_000 || got.EffectivePromptCacheHitCreditsPerMtok() != 18_000 {
		t.Fatalf("10%% off: %+v cache=%d", got, got.EffectivePromptCacheHitCreditsPerMtok())
	}

	// The global multiplier scales before the discount.
	got, _, ok = applyMemberPricing(base, 2_000_000, memberPricing{discountBps: 500})
	if !ok || got.PromptCreditsPerMtok != 190_000 || got.CompletionCreditsPerMtok != 760_000 {
		t.Fatalf("multiplier then 5%% off: %+v", got)
	}

	// Nothing to apply.
	if _, _, ok := applyMemberPricing(base, 1_000_000, memberPricing{}); ok {
		t.Fatalf("empty pricing applied")
	}

	// Legacy plan rate alone matches the legacy path.
	legacy := memberPricing{legacy: true, legacyPrompt: 40_000, legacyCompletion: 300_000}
	got, _, ok = applyMemberPricing(base, 1_000_000, legacy)
	want, _, wantOK := applyWholesaleRateOverride(base, 1_000_000, 40_000, 300_000, 0)
	if !ok || !wantOK || got != want {
		t.Fatalf("legacy only: got %+v, want %+v", got, want)
	}

	// Both: the lower rate per token class.
	both := legacy
	both.discountBps = 1200 // 88_000 / 352_000 / 17_600
	got, _, ok = applyMemberPricing(base, 1_000_000, both)
	if !ok || got.PromptCreditsPerMtok != 40_000 || got.CompletionCreditsPerMtok != 300_000 {
		t.Fatalf("both: %+v", got)
	}
	if got.EffectivePromptCacheHitCreditsPerMtok() > 17_600 {
		t.Fatalf("both: cache %d above the discounted cache rate", got.EffectivePromptCacheHitCreditsPerMtok())
	}

	// Never above pay-as-you-go, even with a legacy rate above it.
	high := memberPricing{legacy: true, legacyPrompt: 500_000, legacyCompletion: 900_000, discountBps: 500}
	got, _, ok = applyMemberPricing(base, 1_000_000, high)
	if !ok || got.PromptCreditsPerMtok > 100_000 || got.CompletionCreditsPerMtok > 400_000 {
		t.Fatalf("above PAYG: %+v", got)
	}

	// A free model stays free and untouched.
	free := RateCardEntry{}
	if _, _, ok := applyMemberPricing(free, 1_000_000, memberPricing{discountBps: 1000}); ok {
		t.Fatalf("free model discounted")
	}

	// Explicit zero cache-hit rate stays 0 under member discount and under
	// legacy+member overlap (never clamped back up to prompt rate).
	zeroCache := RateCardEntry{PromptCreditsPerMtok: 100_000, CompletionCreditsPerMtok: 400_000}
	zeroCache.SetPromptCacheHitCreditsPerMtok(0)
	got, _, ok = applyMemberPricing(zeroCache, 1_000_000, memberPricing{discountBps: 1000})
	if !ok || got.PromptCreditsPerMtok != 90_000 || got.CompletionCreditsPerMtok != 360_000 || got.EffectivePromptCacheHitCreditsPerMtok() != 0 {
		t.Fatalf("explicit zero cache-hit under member tier: %+v cache=%d", got, got.EffectivePromptCacheHitCreditsPerMtok())
	}
	got, _, ok = applyMemberPricing(zeroCache, 1_000_000, memberPricing{legacy: true, legacyPrompt: 40_000, legacyCompletion: 300_000, legacyCache: 20_000, discountBps: 1000})
	if !ok || got.PromptCreditsPerMtok != 40_000 || got.CompletionCreditsPerMtok != 300_000 || got.EffectivePromptCacheHitCreditsPerMtok() != 0 {
		t.Fatalf("explicit zero cache-hit under legacy+member: %+v cache=%d", got, got.EffectivePromptCacheHitCreditsPerMtok())
	}

	// Unset cache-hit rate expands to prompt rate and receives the member discount.
	unsetCache := RateCardEntry{PromptCreditsPerMtok: 100_000, CompletionCreditsPerMtok: 400_000}
	got, _, ok = applyMemberPricing(unsetCache, 1_000_000, memberPricing{discountBps: 1000})
	if !ok || got.EffectivePromptCacheHitCreditsPerMtok() != 90_000 {
		t.Fatalf("unset cache-hit under member tier: cache=%d, want 90000", got.EffectivePromptCacheHitCreditsPerMtok())
	}
}

func TestMemberTiersConfigValidate(t *testing.T) {
	ok := memberTestConfig()
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	if err := (config.MemberTiersConfig{}).Validate(); err != nil {
		t.Fatalf("disabled config rejected: %v", err)
	}
	bad := []func(c *config.MemberTiersConfig){
		func(c *config.MemberTiersConfig) { delete(c.DiscountBps, "pro") },
		func(c *config.MemberTiersConfig) { c.DiscountBps["max"] = 0 },
		func(c *config.MemberTiersConfig) { c.DiscountBps["max"] = config.MaxMemberDiscountBps + 1 },
		func(c *config.MemberTiersConfig) { c.DiscountBps["pro"] = 100 },
		func(c *config.MemberTiersConfig) { c.DiscountBps["vip"] = 2000 },
		func(c *config.MemberTiersConfig) { c.Models = nil },
		func(c *config.MemberTiersConfig) { c.Models = append(c.Models, " ") },
		func(c *config.MemberTiersConfig) { c.Models = append(c.Models, "Qwen-4-35b-a3b-uncensored") },
	}
	for i, mutate := range bad {
		c := memberTestConfig()
		c.DiscountBps = map[string]int{"starter": 500, "builder": 800, "pro": 1000, "max": 1200}
		mutate(&c)
		if err := c.Validate(); err == nil {
			t.Fatalf("case %d: invalid config accepted: %+v", i, c)
		}
	}
}

func TestMemberTiersRoutedBillingEndToEnd(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := memberDay(1)
	model := "deepseek/deepseek-v4.1-flash-1214"
	admit := func(account, req string, at time.Time) RoutedHold {
		t.Helper()
		hold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID:           account,
			RequestID:           req,
			Model:               model,
			NormalizedModel:     model,
			Funding:             RoutedFundingPrepaid,
			MaxPromptTokens:     1_000_000,
			MaxOutputTokens:     1_000_000,
			PromptRatePerMtok:   100_000,
			CompletionRateMtok:  400_000,
			GlobalMultiplierPPM: 1_000_000,
			Now:                 at,
		})
		if err != nil {
			t.Fatalf("AdmitRoutedHold(%s): %v", req, err)
		}
		return hold
	}

	seedAdditionalPrepaidDeposit(t, store, "acct_m", "n1", 19_000_000, now)

	// Disabled: pay-as-you-go, no member block in the summary, no catalog.
	if h := admit("acct_m", "r0", now.Add(time.Minute)); h.PromptRatePerMtok != 100_000 || h.WholesaleApplied {
		t.Fatalf("disabled: member rate applied: %+v", h)
	}
	if store.MemberTiersCatalog() != nil {
		t.Fatalf("disabled: catalog present")
	}
	sum, err := store.GetPlanAccountSummary(ctx, "acct_m", now.Add(time.Minute))
	if err != nil || sum.Member != nil {
		t.Fatalf("disabled: summary member block %+v err=%v", sum.Member, err)
	}

	store.SetMemberTiersConfig(memberTestConfig())

	// Builder: 8% off the member model, charged at close.
	h := admit("acct_m", "r1", now.Add(2*time.Minute))
	if h.PromptRatePerMtok != 92_000 || h.CompletionRateMtok != 368_000 || !h.WholesaleApplied {
		t.Fatalf("builder hold: %+v", h)
	}
	charge, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID: h.HoldID, PromptTokens: 1_000_000, CompletionTokens: 1_000_000,
		SettleReason: "completed", Now: now.Add(3 * time.Minute),
	})
	if err != nil || charge.GrossCredits != 460_000 {
		t.Fatalf("builder charge %d err=%v, want 460000", charge.GrossCredits, err)
	}

	// A model outside the member list stays at pay-as-you-go.
	other, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct_m", RequestID: "r2", Model: "other/model-x", NormalizedModel: "other/model-x",
		Funding: RoutedFundingPrepaid, MaxPromptTokens: 1000, MaxOutputTokens: 1000,
		PromptRatePerMtok: 100_000, CompletionRateMtok: 400_000, GlobalMultiplierPPM: 1_000_000,
		Now: now.Add(4 * time.Minute),
	})
	if err != nil || other.PromptRatePerMtok != 100_000 || other.WholesaleApplied {
		t.Fatalf("non-member model: %+v err=%v", other, err)
	}

	// Summary and catalog.
	sum, err = store.GetPlanAccountSummary(ctx, "acct_m", now.Add(5*time.Minute))
	if err != nil || sum.Member == nil || sum.Member.Tier != "builder" || sum.Member.DiscountBps != 800 ||
		sum.Member.NextTier != "pro" || sum.Member.NextTierShortfallCredits != 30_000_000 || len(sum.Member.Models) != 2 {
		t.Fatalf("summary: %+v err=%v", sum.Member, err)
	}
	cat := store.MemberTiersCatalog()
	if cat == nil || cat.WindowDays != 30 || len(cat.Tiers) != 4 || cat.Tiers[3].DiscountBps != 1200 || cat.Tiers[3].MinDepositCredits != 149_000_000 {
		t.Fatalf("catalog: %+v", cat)
	}

	// After 30 days without new deposits the discount stops.
	if h := admit("acct_m", "r3", memberDay(31).Add(time.Minute)); h.PromptRatePerMtok != 100_000 || h.WholesaleApplied {
		t.Fatalf("expired: %+v", h)
	}

	// An account with no deposits gets nothing.
	seedAdditionalPrepaidDeposit(t, store, "acct_small", "n2", 5_000_000, now)
	if h := admit("acct_small", "r4", now.Add(time.Minute)); h.PromptRatePerMtok != 100_000 || h.WholesaleApplied {
		t.Fatalf("under threshold: %+v", h)
	}
}

func TestMemberDepositsNetCardRefundsAndDisputes(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := memberDay(1)
	stamp := now.Format(time.RFC3339Nano)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := store.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("exec: %v", err)
		}
	}
	card := func(pi string, amount, refunded int64) {
		exec(`INSERT INTO prepaid_payments (payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before, status, tx_hash, created_at_utc, checked_at_utc, closed_at_utc)
VALUES ('stripe', ?, 'acct_c', 'stripe_card', ?, 0, 0, 'credited', ?, ?, ?, ?)`, stripeTxNonceKey(pi), amount, stripeTxHashKey(pi), stamp, stamp, stamp)
		exec(`INSERT INTO prepaid_stripe_payments (payment_intent_id, account_id, source, credited_credits, clawback_offset_credits, refunded_credits, created_at_utc, updated_at_utc)
VALUES (?, 'acct_c', 'checkout', ?, 0, ?, ?, ?)`, pi, amount, refunded, stamp, stamp)
	}
	card("pi_full", 49_000_000, 0)
	card("pi_partial", 30_000_000, 20_000_000)
	card("pi_refunded", 100_000_000, 100_000_000)
	card("pi_disputed", 149_000_000, 0)
	exec(`INSERT INTO prepaid_stripe_disputes (dispute_id, payment_intent_id, account_id, amount_credits, status, created_at_utc, updated_at_utc)
VALUES ('dp_1', 'pi_disputed', 'acct_c', 149000000, 'open', ?, ?)`, stamp, stamp)

	deposits, err := memberDepositsTx(ctx, store.db, "acct_c", now.Add(time.Minute))
	if err != nil {
		t.Fatalf("memberDepositsTx: %v", err)
	}
	var total int64
	for _, d := range deposits {
		total += d.credits
	}
	if total != 59_000_000 {
		t.Fatalf("net deposits %d, want 59000000 (49M + 30M-20M)", total)
	}
	st, err := store.MemberStatus(ctx, "acct_c", now.Add(time.Minute))
	if err != nil || st.Tier != "pro" {
		t.Fatalf("status %+v err=%v", st, err)
	}

	// Losing the dispute keeps it out; winning it brings it back.
	exec(`UPDATE prepaid_stripe_disputes SET status = 'won' WHERE dispute_id = 'dp_1'`)
	st, err = store.MemberStatus(ctx, "acct_c", now.Add(time.Minute))
	if err != nil || st.Tier != "max" {
		t.Fatalf("after won dispute: %+v err=%v", st, err)
	}

	// A refund that removes the deposit takes the tier it reached away.
	exec(`UPDATE prepaid_stripe_payments SET refunded_credits = credited_credits WHERE payment_intent_id IN ('pi_full', 'pi_disputed')`)
	st, err = store.MemberStatus(ctx, "acct_c", now.Add(time.Minute))
	// Only pi_partial's net 10M is left: Starter.
	if err != nil || st.Tier != "starter" || st.Deposits30dCredits != 10_000_000 {
		t.Fatalf("after refunds: %+v err=%v", st, err)
	}
}

func TestMemberTiersKeepLegacyPlanRateWhenBetter(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := memberDay(1)
	seedAdditionalPrepaidDeposit(t, store, "acct_old", "n1", 9_000_000, now)
	if _, err := store.SubscribePlan(ctx, "acct_old", "starter", false, now); err != nil {
		t.Fatalf("SubscribePlan: %v", err)
	}
	cfg := memberTestConfig()
	cfg.Models = append(cfg.Models, "deepseek/deepseek-v4.1-flash")
	store.SetMemberTiersConfig(cfg)

	hold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct_old", RequestID: "r1", Model: "deepseek/deepseek-v4.1-flash", NormalizedModel: "deepseek/deepseek-v4.1-flash",
		Funding: RoutedFundingPrepaid, MaxPromptTokens: 1000, MaxOutputTokens: 1000,
		PromptRatePerMtok: 42_000, CompletionRateMtok: 175_000, GlobalMultiplierPPM: 1_000_000,
		Now: now.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("AdmitRoutedHold: %v", err)
	}
	// Legacy Starter T1 (16_000 / 110_000) beats 5% off (39_900 / 166_250).
	if hold.PromptRatePerMtok != 16_000 || hold.CompletionRateMtok != 110_000 {
		t.Fatalf("legacy rate not kept: %+v", hold)
	}
}

func TestMemberStatusDepositAtOrAboveThresholdRestartsTheWindow(t *testing.T) {
	// $149 on day 1, $1 on day 29: the window ending at day 29 holds $150,
	// so Max is reached again there and runs to day 59 (SPEC-005 §5.6.3).
	deposits := []memberDeposit{
		{at: memberDay(1), credits: 149_000_000},
		{at: memberDay(29), credits: 1_000_000},
	}
	st := memberStatusAt(deposits, memberDay(58))
	if st.Tier != "max" || st.ActiveUntilUTC != memberDay(59).Format(time.RFC3339Nano) {
		t.Fatalf("day 58: %+v", st)
	}
	if st := memberStatusAt(deposits, memberDay(59)); st.Tier != "" {
		t.Fatalf("day 59: %+v", st)
	}
}

func TestMemberStatusSameInstantDepositsCountTogether(t *testing.T) {
	deposits := []memberDeposit{
		{at: memberDay(1), credits: 10_000_000},
		{at: memberDay(1), credits: 9_000_000},
	}
	if st := memberStatusAt(deposits, memberDay(1)); st.Tier != "builder" {
		t.Fatalf("same-instant deposits: %+v", st)
	}
}

// memberStatusReference is the direct quadratic definition memberStatusAt implements.
func memberStatusReference(deposits []memberDeposit, now time.Time) (string, time.Time, int64) {
	windowStart := now.Add(-MemberTierWindow)
	bestRank, bestTier := 0, ""
	var bestUntil time.Time
	var total30 int64
	for _, d := range deposits {
		if d.at.After(now) {
			continue
		}
		if d.at.After(windowStart) {
			total30 += d.credits
		} else {
			continue
		}
		var total int64
		for _, e := range deposits {
			if e.at.After(d.at.Add(-MemberTierWindow)) && !e.at.After(d.at) {
				total += e.credits
			}
		}
		tier := memberTierForTotal(total)
		rank := memberTierRank(tier)
		until := d.at.Add(MemberTierWindow)
		if rank > 0 && (rank > bestRank || (rank == bestRank && until.After(bestUntil))) {
			bestRank, bestTier, bestUntil = rank, tier, until
		}
	}
	return bestTier, bestUntil, total30
}

func TestMemberStatusMatchesReferenceOnRandomDeposits(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	amounts := []int64{1_000_000, 5_000_000, 9_000_000, 10_000_000, 30_000_000, 100_000_000}
	for round := 0; round < 300; round++ {
		n := rng.Intn(25)
		deposits := make([]memberDeposit, n)
		for i := range deposits {
			// Whole hours, so ties and exact 30-day boundaries happen.
			deposits[i] = memberDeposit{at: memberTestDay0.Add(time.Duration(rng.Intn(90*24)) * time.Hour), credits: amounts[rng.Intn(len(amounts))]}
		}
		now := memberTestDay0.Add(time.Duration(rng.Intn(100*24)) * time.Hour)
		tier, until, total := memberStatusReference(deposits, now)
		st := memberStatusAt(deposits, now)
		wantUntil := ""
		if tier != "" {
			wantUntil = until.Format(time.RFC3339Nano)
		}
		if st.Tier != tier || st.ActiveUntilUTC != wantUntil || st.Deposits30dCredits != total {
			t.Fatalf("round %d: got %+v, want tier=%q until=%q total=%d; deposits=%v now=%v", round, st, tier, wantUntil, total, deposits, now)
		}
	}
}

func TestMemberDepositsLookupIsCapped(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := memberDay(1)
	for i := 0; i < memberTierMaxDeposits+5; i++ {
		at := now.Add(time.Duration(i) * time.Second)
		stamp := at.Format(time.RFC3339Nano)
		if _, err := store.db.ExecContext(ctx, `INSERT INTO prepaid_payments (payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before, status, tx_hash, created_at_utc, checked_at_utc, closed_at_utc)
VALUES ('0xp', ?, 'acct_many', '0xr', 1000000, 1, 0, 'credited', ?, ?, ?, ?)`, "n"+stamp, "0xtx"+stamp, stamp, stamp, stamp); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}
	deposits, err := memberDepositsTx(ctx, store.db, "acct_many", now.Add(time.Hour))
	if err != nil || len(deposits) != memberTierMaxDeposits {
		t.Fatalf("deposits read %d err=%v, want %d", len(deposits), err, memberTierMaxDeposits)
	}
	// The newest deposits are the ones kept.
	if last := deposits[0].at; !last.Equal(now.Add(time.Duration(memberTierMaxDeposits+4) * time.Second)) {
		t.Fatalf("newest kept deposit at %v", last)
	}
}

func TestMemberDepositsLookupUsesCreditedIndex(t *testing.T) {
	// The lookup runs on the billing hot path: it must never walk pending or
	// expired rows, which an account can create for free.
	store := openTestBillingStore(t)
	ctx := context.Background()
	// Mostly expired rows, then ANALYZE: the statistics that make SQLite
	// prefer the full account index.
	for i := 0; i < 300; i++ {
		status, closed := "expired", "2027-01-01T00:00:00Z"
		if i%50 == 0 {
			status = "credited"
		}
		stamp := memberTestDay0.Add(time.Duration(i) * time.Minute).Format(time.RFC3339Nano)
		if _, err := store.db.ExecContext(ctx, `INSERT INTO prepaid_payments (payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before, status, tx_hash, created_at_utc, checked_at_utc, closed_at_utc)
VALUES ('0xp', ?, 'a', '0xr', 1000000, 1, 0, ?, '', ?, ?, ?)`, "n"+stamp, status, stamp, stamp, closed); err != nil {
			t.Fatalf("insert: %v", err)
		}
	}
	if _, err := store.db.ExecContext(ctx, "ANALYZE"); err != nil {
		t.Fatalf("analyze: %v", err)
	}
	rows, err := store.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+memberDepositsQuery, "a", "2027-01-01", 10)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer rows.Close()
	var plan string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan: %v", err)
		}
		plan += detail + "\n"
	}
	if !strings.Contains(plan, "idx_prepaid_payments_account_credited_closed") {
		t.Fatalf("deposit lookup does not use the credited-closed index:\n%s", plan)
	}
}

func TestMemberDepositsWarningClosedAndLostDisputes(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := memberDay(1)

	// 1. A warning_closed inquiry keeps the deposit eligible for member tiers
	//    and restores provisionally deducted balance.
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_mt_wc", EventType: "checkout.session.completed", PaymentIntentID: "pi_mt_wc",
		AccountID: "acct_mt_wc", StripeCustomerID: "cus_mt_wc", CheckoutSessionID: "cs_mt_wc", AmountCredits: 49_000_000, Source: "checkout",
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_mt_wc_d", "dp_mt_wc", "pi_mt_wc", 49_000_000, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if st, err := store.MemberStatus(ctx, "acct_mt_wc", now.Add(2*time.Minute)); err != nil || st.Tier != "" {
		t.Fatalf("while inquiry open: got %+v err=%v, want no tier", st, err)
	}
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_mt_wc_c", "dp_mt_wc", "warning_closed", now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if st, err := store.MemberStatus(ctx, "acct_mt_wc", now.Add(4*time.Minute)); err != nil || st.Tier != "pro" || st.Deposits30dCredits != 49_000_000 {
		t.Fatalf("after warning_closed: got %+v err=%v, want pro/49M", st, err)
	}
	if bal, err := store.PrepaidBalanceFor(ctx, "acct_mt_wc"); err != nil || bal.PaidCredits != 49_000_000 || bal.StripeBlocked() {
		t.Fatalf("after warning_closed balance: %+v err=%v", bal, err)
	}

	// 2. warning_closed on a fully refunded deposit leaves net=0 and never double-restores balance.
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_mt_ref", EventType: "checkout.session.completed", PaymentIntentID: "pi_mt_ref",
		AccountID: "acct_mt_ref", StripeCustomerID: "cus_mt_ref", CheckoutSessionID: "cs_mt_ref", AmountCredits: 49_000_000, Source: "checkout",
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_mt_ref_d", "dp_mt_ref", "pi_mt_ref", 49_000_000, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeRefund(ctx, "evt_mt_ref_r", "pi_mt_ref", 49_000_000, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_mt_ref_c", "dp_mt_ref", "warning_closed", now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if st, err := store.MemberStatus(ctx, "acct_mt_ref", now.Add(4*time.Minute)); err != nil || st.Tier != "" || st.Deposits30dCredits != 0 {
		t.Fatalf("after warning_closed on refunded deposit: got %+v err=%v, want no tier/0", st, err)
	}
	if bal, err := store.PrepaidBalanceFor(ctx, "acct_mt_ref"); err != nil || bal.PaidCredits != 0 {
		t.Fatalf("after warning_closed on refunded deposit balance: %+v err=%v, want 0 paid", bal, err)
	}

	// 3. A genuinely lost dispute permanently removes the deposit from tier math.
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_mt_lost", EventType: "checkout.session.completed", PaymentIntentID: "pi_mt_lost",
		AccountID: "acct_mt_lost", StripeCustomerID: "cus_mt_lost", CheckoutSessionID: "cs_mt_lost", AmountCredits: 49_000_000, Source: "checkout",
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_mt_lost_d", "dp_mt_lost", "pi_mt_lost", 49_000_000, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_mt_lost_c", "dp_mt_lost", "lost", now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if st, err := store.MemberStatus(ctx, "acct_mt_lost", now.Add(3*time.Minute)); err != nil || st.Tier != "" || st.Deposits30dCredits != 0 {
		t.Fatalf("after lost dispute: got %+v err=%v, want no tier/0", st, err)
	}
}

func TestMemberDepositsDelayedCreditTimeIncluded(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := memberDay(80)
	created := now.Add(-70 * 24 * time.Hour).Format(time.RFC3339Nano)
	closed := now.Add(-2 * 24 * time.Hour).Format(time.RFC3339Nano)
	if _, err := store.db.ExecContext(ctx, `INSERT INTO prepaid_payments (payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before, status, tx_hash, created_at_utc, checked_at_utc, closed_at_utc)
VALUES ('0xdelay', 'n_delay', 'acct_delay', '0xr', 19000000, 1, 0, 'credited', '0xtxdelay', ?, ?, ?)`, created, closed, closed); err != nil {
		t.Fatalf("insert delayed deposit: %v", err)
	}
	st, err := store.MemberStatus(ctx, "acct_delay", now)
	if err != nil || st.Tier != "builder" || st.Deposits30dCredits != 19_000_000 {
		t.Fatalf("delayed deposit: got %+v err=%v, want builder/19M", st, err)
	}
}

func TestMemberAndLegacyFleetRecoveryParity(t *testing.T) {
	reqStore, store := newRequestAndBillingStores(t)
	ctx := context.Background()

	now := memberDay(1)
	model := "deepseek/deepseek-v4.1-flash-1214"
	legacyModel := "deepseek/deepseek-v4.1-flash"
	cfg := config.RewardsConfig{
		GlobalMultiplier: 1.0,
		ProviderShare:    0.8,
		RateCard: map[string]config.RateCardEntry{
			model:       {PromptCreditsPerMtok: 100_000, PromptCacheHitCreditsPerMtok: 20_000, CompletionCreditsPerMtok: 400_000},
			legacyModel: {PromptCreditsPerMtok: 100_000, PromptCacheHitCreditsPerMtok: 20_000, CompletionCreditsPerMtok: 400_000},
		},
	}
	snapshotID, err := store.InsertConfigSnapshot(ctx, cfg, now)
	if err != nil {
		t.Fatalf("InsertConfigSnapshot: %v", err)
	}
	store.SetMemberTiersConfig(memberTestConfig())

	// Member tier account (Builder: 8% off).
	seedAdditionalPrepaidDeposit(t, store, "acct_rec_mem", "nm", 19_000_000, now)
	// Legacy Malibu Plans account (Starter wholesale rates on deepseek/deepseek-v4.1-flash).
	seedAdditionalPrepaidDeposit(t, store, "acct_rec_leg", "nl", 9_000_000, now)
	if _, err := store.SubscribePlan(ctx, "acct_rec_leg", "starter", false, now); err != nil {
		t.Fatalf("SubscribePlan: %v", err)
	}

	write := func(reqID, acct, mdl string, ts time.Time) {
		t.Helper()
		pp, cp := int64(1_000_000), int64(1_000_000)
		row := requestlog.Row{
			TSUtc: ts, RequestID: reqID, AccountID: acct, Model: mdl,
			ProviderAssignedID: "assigned-a", PromptTokens: &pp, CompletionTokens: &cp,
			Status: 200, BuyerIP: "127.0.0.1",
		}
		input := HotPathInput{
			RequestID: reqID, ProviderAssignedID: "assigned-a", ProviderID: "provider-a",
			Model: mdl, Status: 200, TSUtc: ts, PromptTokens: &pp, CompletionTokens: &cp,
			ConfigSnapshotID: snapshotID, RateEntry: cfg.RateCard[mdl], RateCard: cfg.RateCard,
			MultiplierPPM: 1_000_000, ProviderShareBps: 8000, ProviderRuntimeSource: "mlx_cache",
		}
		if err := store.WriteRequestLogWithIdentity(ctx, reqStore, row, input); err != nil {
			t.Fatalf("WriteRequestLogWithIdentity(%s): %v", reqID, err)
		}
	}

	ts := now.Add(2 * time.Minute)
	write("req-rec-mem-1", "acct_rec_mem", model, ts)
	write("req-rec-leg-1", "acct_rec_leg", legacyModel, ts.Add(time.Second))
	// Also test missing-credit re-insertion at member rate.
	write("req-rec-mem-2", "acct_rec_mem", model, ts.Add(2*time.Second))
	if _, err := store.db.ExecContext(ctx, `DELETE FROM ledger_request_credits WHERE request_id = 'req-rec-mem-2'`); err != nil {
		t.Fatalf("delete ledger row: %v", err)
	}

	if err := store.RecoverLedger(ctx, RecoverInput{ScanFrom: ts.Add(-time.Minute), ScanTo: ts.Add(time.Minute), Source: "startup_scan"}); err != nil {
		t.Fatalf("RecoverLedger: %v", err)
	}
	for _, tc := range []struct {
		reqID string
		want  int64
	}{
		{"req-rec-mem-1", 460_000}, // 8% off 100k + 400k = 92k + 368k
		{"req-rec-mem-2", 460_000}, // re-inserted at member rate
	} {
		var gross int64
		var quarantined int
		if err := store.db.QueryRowContext(ctx, `SELECT gross_credits, quarantined FROM ledger_request_credits WHERE request_id = ?`, tc.reqID).Scan(&gross, &quarantined); err != nil {
			t.Fatalf("query %s: %v", tc.reqID, err)
		}
		if quarantined != 0 || gross != tc.want {
			t.Fatalf("%s: got gross=%d quarantined=%d, want gross=%d quarantined=0", tc.reqID, gross, quarantined, tc.want)
		}
	}
	var legQuarantined int
	var legGross int64
	if err := store.db.QueryRowContext(ctx, `SELECT gross_credits, quarantined FROM ledger_request_credits WHERE request_id = 'req-rec-leg-1'`).Scan(&legGross, &legQuarantined); err != nil {
		t.Fatalf("query req-rec-leg-1: %v", err)
	}
	if legQuarantined != 0 || legGross <= 0 {
		t.Fatalf("req-rec-leg-1: got gross=%d quarantined=%d, want >0 and 0", legGross, legQuarantined)
	}
}
