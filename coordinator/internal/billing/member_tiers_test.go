package billing

import (
	"context"
	"database/sql"
	"fmt"
	"math"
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
	got, mult, ok, discOnly := applyMemberPricing(base, 1_000_000, memberPricing{discountBps: 1000})
	if !ok || mult != globalMultiplierDenom || discOnly != 1000 {
		t.Fatalf("discount not applied: ok=%v mult=%d discOnly=%d", ok, mult, discOnly)
	}
	if got.PromptCreditsPerMtok != 90_000 || got.CompletionCreditsPerMtok != 360_000 || got.EffectivePromptCacheHitCreditsPerMtok() != 18_000 {
		t.Fatalf("10%% off: %+v cache=%d", got, got.EffectivePromptCacheHitCreditsPerMtok())
	}

	// The global multiplier scales before the discount.
	got, _, ok, discOnly = applyMemberPricing(base, 2_000_000, memberPricing{discountBps: 500})
	if !ok || discOnly != 500 || got.PromptCreditsPerMtok != 190_000 || got.CompletionCreditsPerMtok != 760_000 {
		t.Fatalf("multiplier then 5%% off: %+v discOnly=%d", got, discOnly)
	}

	// Nothing to apply.
	if _, _, ok, discOnly := applyMemberPricing(base, 1_000_000, memberPricing{}); ok || discOnly != 0 {
		t.Fatalf("empty pricing applied: ok=%v discOnly=%d", ok, discOnly)
	}

	// Legacy plan rate alone matches the legacy path and reports discOnly=0.
	legacy := memberPricing{legacy: true, legacyPrompt: 40_000, legacyCompletion: 300_000}
	got, _, ok, discOnly = applyMemberPricing(base, 1_000_000, legacy)
	want, _, wantOK := applyWholesaleRateOverride(base, 1_000_000, 40_000, 300_000, 0)
	if !ok || !wantOK || discOnly != 0 || got != want {
		t.Fatalf("legacy only: got %+v discOnly=%d, want %+v", got, discOnly, want)
	}

	// Both: the lower rate per token class; legacy wins so discOnly=0.
	both := legacy
	both.discountBps = 1200 // 88_000 / 352_000 / 17_600
	got, _, ok, discOnly = applyMemberPricing(base, 1_000_000, both)
	if !ok || discOnly != 0 || got.PromptCreditsPerMtok != 40_000 || got.CompletionCreditsPerMtok != 300_000 {
		t.Fatalf("both: %+v discOnly=%d", got, discOnly)
	}
	if got.EffectivePromptCacheHitCreditsPerMtok() > 17_600 {
		t.Fatalf("both: cache %d above the discounted cache rate", got.EffectivePromptCacheHitCreditsPerMtok())
	}

	// Both where legacy beats ONLY cache-hit rate -> discOnly=0.
	legacyCacheWins := memberPricing{legacy: true, legacyPrompt: 95_000, legacyCompletion: 390_000, legacyCache: 15_000, discountBps: 1000}
	got, _, ok, discOnly = applyMemberPricing(base, 1_000_000, legacyCacheWins)
	if !ok || discOnly != 0 || got.PromptCreditsPerMtok != 90_000 || got.CompletionCreditsPerMtok != 360_000 || got.EffectivePromptCacheHitCreditsPerMtok() != 15_000 {
		t.Fatalf("legacy cache wins: %+v cache=%d discOnly=%d", got, got.EffectivePromptCacheHitCreditsPerMtok(), discOnly)
	}

	// Both where member tier beats legacy on all token classes -> discOnly=discountBps.
	memberBeatsLegacy := memberPricing{legacy: true, legacyPrompt: 95_000, legacyCompletion: 380_000, legacyCache: 19_000, discountBps: 1000}
	got, _, ok, discOnly = applyMemberPricing(base, 1_000_000, memberBeatsLegacy)
	if !ok || discOnly != 1000 || got.PromptCreditsPerMtok != 90_000 || got.CompletionCreditsPerMtok != 360_000 || got.EffectivePromptCacheHitCreditsPerMtok() != 18_000 {
		t.Fatalf("member beats legacy: %+v cache=%d discOnly=%d", got, got.EffectivePromptCacheHitCreditsPerMtok(), discOnly)
	}

	// Both where legacy rates exactly tie the member-discounted rates on all token classes -> discOnly=discountBps.
	legacyTie := memberPricing{legacy: true, legacyPrompt: 90_000, legacyCompletion: 360_000, legacyCache: 18_000, discountBps: 1000}
	got, _, ok, discOnly = applyMemberPricing(base, 1_000_000, legacyTie)
	if !ok || discOnly != 1000 || got.PromptCreditsPerMtok != 90_000 || got.CompletionCreditsPerMtok != 360_000 || got.EffectivePromptCacheHitCreditsPerMtok() != 18_000 {
		t.Fatalf("legacy tie: %+v cache=%d discOnly=%d", got, got.EffectivePromptCacheHitCreditsPerMtok(), discOnly)
	}

	// Never above pay-as-you-go, even with a legacy rate above it.
	high := memberPricing{legacy: true, legacyPrompt: 500_000, legacyCompletion: 900_000, discountBps: 500}
	got, _, ok, discOnly = applyMemberPricing(base, 1_000_000, high)
	if !ok || discOnly != 500 || got.PromptCreditsPerMtok > 100_000 || got.CompletionCreditsPerMtok > 400_000 {
		t.Fatalf("above PAYG: %+v discOnly=%d", got, discOnly)
	}

	// Out-of-bounds member discount fails closed (discOnly=0).
	if _, _, ok, discOnly := applyMemberPricing(base, 1_000_000, memberPricing{discountBps: 10_000}); ok || discOnly != 0 {
		t.Fatalf("100%% discount should not apply: ok=%v discOnly=%d", ok, discOnly)
	}
	if _, _, ok, discOnly := applyMemberPricing(base, 1_000_000, memberPricing{discountBps: -500}); ok || discOnly != 0 {
		t.Fatalf("negative discount should not apply: ok=%v discOnly=%d", ok, discOnly)
	}

	// A free model stays free and untouched.
	free := RateCardEntry{}
	if _, _, ok, discOnly := applyMemberPricing(free, 1_000_000, memberPricing{discountBps: 1000}); ok || discOnly != 0 {
		t.Fatalf("free model discounted: ok=%v discOnly=%d", ok, discOnly)
	}

	// Explicit zero cache-hit rate stays 0 under member discount and under
	// legacy+member overlap (never clamped back up to prompt rate).
	zeroCache := RateCardEntry{PromptCreditsPerMtok: 100_000, CompletionCreditsPerMtok: 400_000}
	zeroCache.SetPromptCacheHitCreditsPerMtok(0)
	got, _, ok, discOnly = applyMemberPricing(zeroCache, 1_000_000, memberPricing{discountBps: 1000})
	if !ok || discOnly != 1000 || got.PromptCreditsPerMtok != 90_000 || got.CompletionCreditsPerMtok != 360_000 || got.EffectivePromptCacheHitCreditsPerMtok() != 0 {
		t.Fatalf("explicit zero cache-hit under member tier: %+v cache=%d discOnly=%d", got, got.EffectivePromptCacheHitCreditsPerMtok(), discOnly)
	}
	got, _, ok, discOnly = applyMemberPricing(zeroCache, 1_000_000, memberPricing{legacy: true, legacyPrompt: 40_000, legacyCompletion: 300_000, legacyCache: 20_000, discountBps: 1000})
	if !ok || discOnly != 0 || got.PromptCreditsPerMtok != 40_000 || got.CompletionCreditsPerMtok != 300_000 || got.EffectivePromptCacheHitCreditsPerMtok() != 0 {
		t.Fatalf("explicit zero cache-hit under legacy+member: %+v cache=%d discOnly=%d", got, got.EffectivePromptCacheHitCreditsPerMtok(), discOnly)
	}
	// Explicit zero cache-hit rate where legacy does NOT beat prompt/completion keeps discOnly=1000.
	got, _, ok, discOnly = applyMemberPricing(zeroCache, 1_000_000, memberPricing{legacy: true, legacyPrompt: 95_000, legacyCompletion: 390_000, legacyCache: 0, discountBps: 1000})
	if !ok || discOnly != 1000 || got.PromptCreditsPerMtok != 90_000 || got.CompletionCreditsPerMtok != 360_000 || got.EffectivePromptCacheHitCreditsPerMtok() != 0 {
		t.Fatalf("explicit zero cache-hit where member beats legacy: %+v cache=%d discOnly=%d", got, got.EffectivePromptCacheHitCreditsPerMtok(), discOnly)
	}

	// Unset cache-hit rate expands to prompt rate and receives the member discount.
	unsetCache := RateCardEntry{PromptCreditsPerMtok: 100_000, CompletionCreditsPerMtok: 400_000}
	got, _, ok, discOnly = applyMemberPricing(unsetCache, 1_000_000, memberPricing{discountBps: 1000})
	if !ok || discOnly != 1000 || got.EffectivePromptCacheHitCreditsPerMtok() != 90_000 {
		t.Fatalf("unset cache-hit under member tier: cache=%d discOnly=%d, want 90000/1000", got.EffectivePromptCacheHitCreditsPerMtok(), discOnly)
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
	rows, err := store.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+memberDepositsQuery, "a", "2027-01-01", "2027-03-01", 10)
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
	if !strings.Contains(plan, "idx_prepaid_stripe_disputes_acct_pi_status") {
		t.Fatalf("deposit lookup does not use the unconditional dispute composite index:\n%s", plan)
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

	write := func(reqID, acct, mdl string, ts time.Time, missingLedger bool) {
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
		if missingLedger {
			if err := store.WriteRequestLogWithIdentity(ctx, reqStore, row, input); err != nil {
				t.Fatalf("WriteRequestLogWithIdentity(%s): %v", reqID, err)
			}
			return
		}
		if err := store.WriteHotPath(ctx, reqStore, row, input); err != nil {
			t.Fatalf("WriteHotPath(%s): %v", reqID, err)
		}
	}

	ts := now.Add(2 * time.Minute)
	write("req-rec-mem-1", "acct_rec_mem", model, ts, false)
	write("req-rec-leg-1", "acct_rec_leg", legacyModel, ts.Add(time.Second), false)
	// Also test missing-credit re-insertion at member rate.
	write("req-rec-mem-2", "acct_rec_mem", model, ts.Add(2*time.Second), true)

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
	// Starter wholesale for deepseek/deepseek-v4.1-flash: min(PAYG, wholesale).
	wsPrompt, wsComp, wsCache, wsOK, err := wholesaleRateOverrideTx(ctx, store.db, "acct_rec_leg", NormalizeModelKey(legacyModel), ts.Add(time.Second))
	if err != nil || !wsOK {
		t.Fatalf("wholesaleRateOverrideTx: ok=%v err=%v", wsOK, err)
	}
	legEntry, legMult, legApplied := applyWholesaleRateOverride(cfg.RateCard[legacyModel], 1_000_000, wsPrompt, wsComp, wsCache)
	if !legApplied {
		t.Fatalf("expected legacy override to apply")
	}
	pp, cp := int64(1_000_000), int64(1_000_000)
	wantLegGross := ComputeCreditsWithCache(&pp, nil, &cp, nil, UsageProviderReported, FaultNone, legEntry, legMult, 8000).GrossCredits
	if legQuarantined != 0 || legGross != wantLegGross {
		t.Fatalf("req-rec-leg-1: got gross=%d quarantined=%d, want gross=%d quarantined=0", legGross, legQuarantined, wantLegGross)
	}
}

func TestStripeWarningClosedRefundConservationAndFreeze(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := memberDay(1)

	// 1. Partial refund + warning_closed must NOT double-credit ($100 -> dp $50 -> refund $50 -> warning_closed => $50 left).
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_wc1_dep", EventType: "checkout.session.completed", PaymentIntentID: "pi_wc1",
		AccountID: "acct_wc1", StripeCustomerID: "cus_wc1", CheckoutSessionID: "cs_wc1", AmountCredits: 100_000_000, Source: "checkout",
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_wc1_d", "dp_wc1", "pi_wc1", 50_000_000, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeRefund(ctx, "evt_wc1_r", "pi_wc1", 50_000_000, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_wc1_c", "dp_wc1", "warning_closed", now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if bal, err := store.PrepaidBalanceFor(ctx, "acct_wc1"); err != nil || bal.PaidCredits != 50_000_000 || bal.StripeBlocked() {
		t.Fatalf("partial refund + warning_closed balance: %+v err=%v, want 50M unblocked", bal, err)
	}
	if st, err := store.MemberStatus(ctx, "acct_wc1", now.Add(4*time.Minute)); err != nil || st.Tier != "pro" || st.Deposits30dCredits != 50_000_000 {
		t.Fatalf("partial refund + warning_closed tier: %+v err=%v, want pro/50M", st, err)
	}

	// 2. Spent deposit + inquiry + refund + warning_closed must NOT wipe clawback_owed_credits.
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_wc2_dep", EventType: "checkout.session.completed", PaymentIntentID: "pi_wc2",
		AccountID: "acct_wc2", StripeCustomerID: "cus_wc2", CheckoutSessionID: "cs_wc2", AmountCredits: 100_000_000, Source: "checkout",
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 100000000 WHERE account_id = 'acct_wc2'`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_wc2_d", "dp_wc2", "pi_wc2", 100_000_000, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeRefund(ctx, "evt_wc2_r", "pi_wc2", 100_000_000, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_wc2_c", "dp_wc2", "warning_closed", now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if bal, err := store.PrepaidBalanceFor(ctx, "acct_wc2"); err != nil || bal.StripeClawbackOwed != 100_000_000 {
		t.Fatalf("spent + inquiry + refund + warning_closed: %+v err=%v, want clawback_owed=100M", bal, err)
	}

	// 3. Two simultaneous disputes + partial refund + both warning_closed must NOT double-restore ($100 -> 60+40 -> refund 60 -> 40 left).
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_wc3_dep", EventType: "checkout.session.completed", PaymentIntentID: "pi_wc3",
		AccountID: "acct_wc3", StripeCustomerID: "cus_wc3", CheckoutSessionID: "cs_wc3", AmountCredits: 100_000_000, Source: "checkout",
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_wc3_d1", "dp_wc3_1", "pi_wc3", 60_000_000, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_wc3_d2", "dp_wc3_2", "pi_wc3", 40_000_000, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeRefund(ctx, "evt_wc3_r", "pi_wc3", 60_000_000, now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_wc3_c1", "dp_wc3_1", "warning_closed", now.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_wc3_c2", "dp_wc3_2", "warning_closed", now.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if bal, err := store.PrepaidBalanceFor(ctx, "acct_wc3"); err != nil || bal.PaidCredits != 40_000_000 {
		t.Fatalf("dual dispute + partial refund + warning_closed: %+v err=%v, want 40M paid", bal, err)
	}

	// 4. Lost dispute (shortfall=0) + inquiry closing warning_closed must KEEP dispute_frozen=1.
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_wc4_dep", EventType: "checkout.session.completed", PaymentIntentID: "pi_wc4",
		AccountID: "acct_wc4", StripeCustomerID: "cus_wc4", CheckoutSessionID: "cs_wc4", AmountCredits: 100_000_000, Source: "checkout",
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_wc4_d1", "dp_wc4_lost", "pi_wc4", 50_000_000, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_wc4_d2", "dp_wc4_inq", "pi_wc4", 50_000_000, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_wc4_c1", "dp_wc4_lost", "lost", now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_wc4_c2", "dp_wc4_inq", "warning_closed", now.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if bal, err := store.PrepaidBalanceFor(ctx, "acct_wc4"); err != nil || !bal.StripeBlocked() {
		t.Fatalf("lost + warning_closed must stay frozen: %+v err=%v", bal, err)
	}
}

func TestMemberRecoveryDeterministicAfterConfigChangeAndRefund(t *testing.T) {
	reqStore, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	now := memberDay(1)
	model := "deepseek/deepseek-v4.1-flash-1214"
	zeroCacheRate := config.RateCardEntry{PromptCreditsPerMtok: 100_000, CompletionCreditsPerMtok: 400_000}
	zeroCacheRate.SetPromptCacheHitCreditsPerMtok(0)
	cfg := config.RewardsConfig{
		GlobalMultiplier: 1.0,
		ProviderShare:    0.8,
		RateCard:         map[string]config.RateCardEntry{model: zeroCacheRate},
	}
	snapshotID, err := store.InsertConfigSnapshot(ctx, cfg, now)
	if err != nil {
		t.Fatal(err)
	}
	store.SetMemberTiersConfig(memberTestConfig())

	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_det_dep", EventType: "checkout.session.completed", PaymentIntentID: "pi_det",
		AccountID: "acct_det", StripeCustomerID: "cus_det", CheckoutSessionID: "cs_det", AmountCredits: 49_000_000, Source: "checkout",
	}, now); err != nil {
		t.Fatal(err)
	}
	if st, err := store.MemberStatus(ctx, "acct_det", now.Add(2*time.Minute)); err != nil || st.Tier != "pro" {
		t.Fatalf("MemberStatus before write: %+v err=%v", st, err)
	}

	write := func(reqID string, ts time.Time, cachedTokens int64) {
		t.Helper()
		pp, cached, cp := int64(1_000_000), cachedTokens, int64(1_000_000)
		row := requestlog.Row{
			TSUtc: ts, RequestID: reqID, AccountID: "acct_det", Model: model,
			ProviderAssignedID: "assigned-a", PromptTokens: &pp, CachedPromptTokens: &cached, CompletionTokens: &cp,
			Status: 200, BuyerIP: "127.0.0.1",
		}
		input := HotPathInput{
			RequestID: reqID, ProviderAssignedID: "assigned-a", ProviderID: "provider-a",
			Model: model, Status: 200, TSUtc: ts, PromptTokens: &pp, CachedPromptTokens: &cached, CompletionTokens: &cp,
			ConfigSnapshotID: snapshotID, RateEntry: zeroCacheRate, RateCard: cfg.RateCard,
			MultiplierPPM: 1_000_000, ProviderShareBps: 8000, ProviderRuntimeSource: "mlx_cache",
			ConversationKeyed: true, StickyResult: "hit",
		}
		if err := store.WriteHotPath(ctx, reqStore, row, input); err != nil {
			t.Fatalf("write %s: %v", reqID, err)
		}
	}

	ts := now.Add(2 * time.Minute)
	write("req-det-unsettled", ts, 500_000)
	write("req-det-settled", ts.Add(time.Second), 500_000)
	write("req-det-tampered", ts.Add(2*time.Second), 0)

	// Mark one row settled and tamper with another row's prompt rate above base PAYG.
	if _, err := store.db.ExecContext(ctx, `UPDATE ledger_request_credits SET settled = 1 WHERE request_id = 'req-det-settled'`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE ledger_request_credits SET prompt_rate_per_mtok = 999999 WHERE request_id = 'req-det-tampered'`); err != nil {
		t.Fatal(err)
	}

	// Disable member_tiers via SIGHUP AND fully refund the deposit BEFORE recovery runs.
	store.SetMemberTiersConfig(config.MemberTiersConfig{Enabled: false})
	if _, err := store.ApplyStripeRefund(ctx, "evt_det_ref", "pi_det", 49_000_000, now.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}

	if err := store.RecoverLedger(ctx, RecoverInput{ScanFrom: ts.Add(-time.Minute), ScanTo: ts.Add(time.Minute), Source: "startup_scan"}); err != nil {
		t.Fatalf("RecoverLedger after disable+refund must succeed: %v", err)
	}

	// Pro = 10% off: 500k uncached @ 90k + 500k cached @ 0 + 1M out @ 360k = 45k + 0 + 360k = 405k.
	for _, reqID := range []string{"req-det-unsettled", "req-det-settled"} {
		var gross int64
		var quarantined, applied int
		var cacheRate *int64
		var qReason *string
		if err := store.db.QueryRowContext(ctx, `SELECT gross_credits, quarantined, quarantine_reason, member_pricing_applied, prompt_cache_hit_rate_per_mtok FROM ledger_request_credits WHERE request_id = ?`, reqID).Scan(&gross, &quarantined, &qReason, &applied, &cacheRate); err != nil {
			t.Fatalf("query %s: %v", reqID, err)
		}
		if quarantined != 0 || applied != 1 || cacheRate == nil || *cacheRate != 0 || gross != 405_000 {
			qr, cr := "", int64(-1)
			if qReason != nil {
				qr = *qReason
			}
			if cacheRate != nil {
				cr = *cacheRate
			}
			t.Fatalf("%s: got gross=%d q=%d reason=%q applied=%d cacheRate=%d, want 405000/0/\"\"/1/0", reqID, gross, quarantined, qr, applied, cr)
		}
	}
	var tampQ int
	if err := store.db.QueryRowContext(ctx, `SELECT quarantined FROM ledger_request_credits WHERE request_id = 'req-det-tampered'`).Scan(&tampQ); err != nil || tampQ != 1 {
		t.Fatalf("tampered member row: quarantined=%d err=%v, want 1", tampQ, err)
	}
}

func TestDiscountRateOverflowSafe(t *testing.T) {
	bigRate := int64(math.MaxInt64 / 2)
	got := discountRate(bigRate, 8800)
	if got <= 0 || got >= bigRate {
		t.Fatalf("discountRate(%d, 8800) = %d, want positive and < input", bigRate, got)
	}
}

func TestMemberVerifiedReceiptSyncCachedRows(t *testing.T) {
	model := "deepseek/deepseek-v4.1-flash-1214"
	posCacheRate := config.RateCardEntry{PromptCreditsPerMtok: 100_000, CompletionCreditsPerMtok: 400_000}
	posCacheRate.SetPromptCacheHitCreditsPerMtok(20_000)
	zeroCacheRate := config.RateCardEntry{PromptCreditsPerMtok: 100_000, CompletionCreditsPerMtok: 400_000}
	zeroCacheRate.SetPromptCacheHitCreditsPerMtok(0)

	for _, tc := range []struct {
		name      string
		baseRate  config.RateCardEntry
		wantCache int64
	}{
		{"positive_cache_rate", posCacheRate, 18_000},
		{"explicit_zero_cache_rate", zeroCacheRate, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixtures := loadSettlementVerifierFixtures(t)
			pubkey := decodeSettlementVerifierPubkey(t, fixtures.ProviderReceiptPubkeyB64)
			tuple := firstSettlementTupleWithTerminal(t, fixtures, "normal_done")
			svInput := settlementVerifierInputFromFixture(t, fixtures, tuple, pubkey)
			svInput.RouteSnapshot.RouteSnapshotMode = RouteSnapshotModeEnforce
			reqStore, store := newRequestAndBillingStores(t)
			ctx := context.Background()
			ts := time.UnixMilli(svInput.TerminalStateTSUnixMS).UTC()
			depAt := ts.Add(-time.Hour)

			cfg := config.RewardsConfig{
				GlobalMultiplier: 1.0,
				ProviderShare:    0.8,
				RateCard:         map[string]config.RateCardEntry{model: tc.baseRate},
			}
			snapshotID, err := store.InsertConfigSnapshot(ctx, cfg, depAt)
			if err != nil {
				t.Fatal(err)
			}
			store.SetMemberTiersConfig(memberTestConfig())

			if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
				EventID: "evt_vr_" + tc.name, EventType: "checkout.session.completed", PaymentIntentID: "pi_vr_" + tc.name,
				AccountID: svInput.AccountScope, StripeCustomerID: "cus_vr_" + tc.name, CheckoutSessionID: "cs_vr_" + tc.name, AmountCredits: 49_000_000, Source: "checkout",
			}, depAt); err != nil {
				t.Fatal(err)
			}

			seedSettlementReceiptEvidence(t, store, svInput)
			markSPEC022ReceiptVerified(t, store.db, svInput)

			pp := svInput.ExpectedUsage.BillableInputTokens
			cached := pp / 2
			if cached <= 0 {
				t.Fatalf("fixture billable input tokens=%d too small for cached member test", pp)
			}
			cp := svInput.ExpectedUsage.BillableOutputTokens
			row := requestlog.Row{
				TSUtc: ts, RequestID: svInput.RequestID, AccountID: svInput.AccountScope, Model: model,
				ProviderAssignedID: "assigned-vr", PromptTokens: &pp, CachedPromptTokens: &cached, CompletionTokens: &cp,
				Status: 200, BuyerIP: "127.0.0.1",
			}
			hpInput := HotPathInput{
				RequestID: svInput.RequestID, AttemptN: int(svInput.AttemptN), ProviderAssignedID: "assigned-vr", ProviderID: svInput.ProviderID,
				Model: model, Status: 200, TSUtc: ts, PromptTokens: &pp, CachedPromptTokens: &cached, CompletionTokens: &cp,
				ConfigSnapshotID: snapshotID, RateEntry: tc.baseRate, RateCard: cfg.RateCard,
				MultiplierPPM: 1_000_000, ProviderShareBps: 8000, ProviderRuntimeSource: "mlx_cache",
				ConversationKeyed: true, StickyResult: "hit",
				SettlementAccountScopeHash: SettlementAccountScopeHash(svInput.AccountScope),
				SettlementPolicyMode:       RouteSnapshotModeEnforce,
				SettlementPolicyVersion:    svInput.RouteSnapshot.RouteSnapshotPolicyVersion,
			}
			if err := store.WriteHotPath(ctx, reqStore, row, hpInput); err != nil {
				t.Fatalf("WriteHotPath: %v", err)
			}

			// Compute expected pro-tier (10% off) member credits.
			memberRate := RateCardEntry{PromptCreditsPerMtok: 90_000, CompletionCreditsPerMtok: 360_000}
			memberRate.SetPromptCacheHitCreditsPerMtok(tc.wantCache)
			want := ComputeCreditsWithCache(&pp, &cached, &cp, nil, UsageProviderReported, FaultNone, memberRate, 1_000_000, 8000)

			reason, err := store.syncVerifiedReceiptLedgerCreditForAttemptTx(ctx, store.db, svInput.RequestID, int64(svInput.AttemptN), svInput.ProviderID)
			if err != nil {
				t.Fatalf("syncVerifiedReceiptLedgerCreditForAttemptTx: %v", err)
			}
			if reason != "" {
				t.Fatalf("sync reason=%q want empty", reason)
			}
			var gross, prov int64
			var quarantined int
			var cacheRate sql.NullInt64
			if err := store.db.QueryRowContext(ctx, `
SELECT gross_credits, provider_credits, quarantined, prompt_cache_hit_rate_per_mtok
  FROM ledger_request_credits
 WHERE request_id = ? AND attempt_n = ? AND provider_id = ?`, svInput.RequestID, svInput.AttemptN, svInput.ProviderID).Scan(&gross, &prov, &quarantined, &cacheRate); err != nil {
				t.Fatal(err)
			}
			if quarantined != 0 || gross != want.GrossCredits || prov != want.ProviderCredits || !cacheRate.Valid || cacheRate.Int64 != tc.wantCache {
				t.Fatalf("post-sync got gross=%d prov=%d q=%d cache=%v, want gross=%d prov=%d q=0 cache=%d", gross, prov, quarantined, cacheRate, want.GrossCredits, want.ProviderCredits, tc.wantCache)
			}

			if err := store.RecoverLedger(ctx, RecoverInput{ScanFrom: ts.Add(-time.Minute), ScanTo: ts.Add(time.Minute), Source: "startup_scan"}); err != nil {
				t.Fatalf("RecoverLedger: %v", err)
			}
			if err := store.db.QueryRowContext(ctx, `SELECT quarantined FROM ledger_request_credits WHERE request_id = ? AND attempt_n = ? AND provider_id = ?`, svInput.RequestID, svInput.AttemptN, svInput.ProviderID).Scan(&quarantined); err != nil || quarantined != 0 {
				t.Fatalf("post-recovery quarantined=%d err=%v, want 0", quarantined, err)
			}
		})
	}
}

func TestStripeTwoDisputeWonOrderNetting(t *testing.T) {
	ctx := context.Background()
	now := memberDay(1)

	t.Run("case_A_shortfall_won_before_clawed_won_after_refund", func(t *testing.T) {
		store := newTestStripeBillingStore(t)
		if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
			EventID: "evt_a_dep", EventType: "checkout.session.completed", PaymentIntentID: "pi_a",
			AccountID: "acct_a", StripeCustomerID: "cus_a", CheckoutSessionID: "cs_a", AmountCredits: 100_000_000, Source: "checkout",
		}, now); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 50000000 WHERE account_id = 'acct_a'`); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_a_d1", "dp_a1", "pi_a", 50_000_000, now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_a_d2", "dp_a2", "pi_a", 50_000_000, now.Add(2*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ApplyStripeRefund(ctx, "evt_a_r", "pi_a", 50_000_000, now.Add(3*time.Minute)); err != nil {
			t.Fatal(err)
		}
		// Close shortfall-bearing dp_a2 first, then clawed-back dp_a1.
		if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_a_c2", "dp_a2", "won", now.Add(4*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_a_c1", "dp_a1", "won", now.Add(5*time.Minute)); err != nil {
			t.Fatal(err)
		}
		bal, err := store.PrepaidBalanceFor(ctx, "acct_a")
		if err != nil {
			t.Fatal(err)
		}
		if bal.RawUSDCAvailable() != 0 || bal.StripeClawbackOwed != 0 || bal.StripeDisputeFrozen || bal.StripeBlocked() {
			t.Fatalf("case A final balance: %+v, want avail=0 owed=0 frozen=false unblocked", bal)
		}
	})

	t.Run("case_D_cross_pi_open_shortfall_shielded", func(t *testing.T) {
		store := newTestStripeBillingStore(t)
		if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
			EventID: "evt_d_dep1", EventType: "checkout.session.completed", PaymentIntentID: "pi_d1",
			AccountID: "acct_d", StripeCustomerID: "cus_d", CheckoutSessionID: "cs_d1", AmountCredits: 50_000_000, Source: "checkout",
		}, now); err != nil {
			t.Fatal(err)
		}
		if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
			EventID: "evt_d_dep2", EventType: "checkout.session.completed", PaymentIntentID: "pi_d2",
			AccountID: "acct_d", StripeCustomerID: "cus_d", CheckoutSessionID: "cs_d2", AmountCredits: 20_000_000, Source: "checkout",
		}, now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 20000000 WHERE account_id = 'acct_d'`); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_d_d1", "dp_d1", "pi_d1", 50_000_000, now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_d_d2", "dp_d2", "pi_d2", 20_000_000, now.Add(2*time.Minute)); err != nil {
			t.Fatal(err)
		}
		// Closing dp_d1 won while dp_d2 is still open must NOT eat dp_d1's 50M restore.
		if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_d_c1", "dp_d1", "won", now.Add(3*time.Minute)); err != nil {
			t.Fatal(err)
		}
		balMid, err := store.PrepaidBalanceFor(ctx, "acct_d")
		if err != nil {
			t.Fatal(err)
		}
		if balMid.RawUSDCAvailable() != 50_000_000 || balMid.StripeClawbackOwed != 20_000_000 || !balMid.StripeDisputeFrozen {
			t.Fatalf("case D mid balance: %+v, want avail=50M owed=20M frozen=true", balMid)
		}
		if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_d_c2", "dp_d2", "won", now.Add(4*time.Minute)); err != nil {
			t.Fatal(err)
		}
		balEnd, err := store.PrepaidBalanceFor(ctx, "acct_d")
		if err != nil {
			t.Fatal(err)
		}
		if balEnd.RawUSDCAvailable() != 50_000_000 || balEnd.StripeClawbackOwed != 0 || balEnd.StripeBlocked() {
			t.Fatalf("case D end balance: %+v, want avail=50M owed=0 unblocked", balEnd)
		}
	})

	t.Run("case_E_clawed_won_before_refund_then_shortfall_won", func(t *testing.T) {
		store := newTestStripeBillingStore(t)
		if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
			EventID: "evt_e_dep", EventType: "checkout.session.completed", PaymentIntentID: "pi_e",
			AccountID: "acct_e", StripeCustomerID: "cus_e", CheckoutSessionID: "cs_e", AmountCredits: 100_000_000, Source: "checkout",
		}, now); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 50000000 WHERE account_id = 'acct_e'`); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_e_d1", "dp_e1", "pi_e", 50_000_000, now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_e_d2", "dp_e2", "pi_e", 50_000_000, now.Add(2*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_e_c1", "dp_e1", "won", now.Add(3*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ApplyStripeRefund(ctx, "evt_e_r", "pi_e", 50_000_000, now.Add(4*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_e_c2", "dp_e2", "won", now.Add(5*time.Minute)); err != nil {
			t.Fatal(err)
		}
		bal, err := store.PrepaidBalanceFor(ctx, "acct_e")
		if err != nil {
			t.Fatal(err)
		}
		if bal.RawUSDCAvailable() != 0 || bal.StripeClawbackOwed != 0 || bal.StripeDisputeFrozen || bal.StripeBlocked() {
			t.Fatalf("case E final balance: %+v, want avail=0 owed=0 frozen=false unblocked", bal)
		}
	})
}

func TestMemberRecoveryWithLongContextPrefillTiers(t *testing.T) {
	reqStore, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	now := memberDay(1)
	model := "deepseek/deepseek-v4.1-flash-1214"
	baseRate := config.RateCardEntry{PromptCreditsPerMtok: 100_000, CompletionCreditsPerMtok: 400_000}
	baseRate.SetPromptCacheHitCreditsPerMtok(20_000)
	cfg := config.RewardsConfig{
		GlobalMultiplier: 1.0,
		ProviderShare:    0.8,
		RateCard:         map[string]config.RateCardEntry{model: baseRate},
	}
	snapshotID, err := store.InsertConfigSnapshot(ctx, cfg, now)
	if err != nil {
		t.Fatal(err)
	}
	store.SetMemberTiersConfig(memberTestConfig())
	store.SetLongContextPrefillTiers([]config.LongContextPrefillTier{
		{MinPromptTokens: 100_000, PromptMultiplierPPM: 2_000_000},
	})
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_lc_dep", EventType: "checkout.session.completed", PaymentIntentID: "pi_lc",
		AccountID: "acct_lc", StripeCustomerID: "cus_lc", CheckoutSessionID: "cs_lc", AmountCredits: 49_000_000, Source: "checkout",
	}, now); err != nil {
		t.Fatal(err)
	}

	write := func(reqID string, ts time.Time, cachedTokens int64) {
		t.Helper()
		pp, cached, cp := int64(200_000), cachedTokens, int64(100_000)
		row := requestlog.Row{
			TSUtc: ts, RequestID: reqID, AccountID: "acct_lc", Model: model,
			ProviderAssignedID: "assigned-lc", PromptTokens: &pp, CachedPromptTokens: &cached, CompletionTokens: &cp,
			Status: 200, BuyerIP: "127.0.0.1",
		}
		input := HotPathInput{
			RequestID: reqID, ProviderAssignedID: "assigned-lc", ProviderID: "provider-lc",
			Model: model, Status: 200, TSUtc: ts, PromptTokens: &pp, CachedPromptTokens: &cached, CompletionTokens: &cp,
			ConfigSnapshotID: snapshotID, RateEntry: baseRate, RateCard: cfg.RateCard,
			MultiplierPPM: 1_000_000, ProviderShareBps: 8000, ProviderRuntimeSource: "mlx_cache",
			ConversationKeyed: true, StickyResult: "hit",
		}
		if err := store.WriteHotPath(ctx, reqStore, row, input); err != nil {
			t.Fatalf("write %s: %v", reqID, err)
		}
	}

	ts := now.Add(2 * time.Minute)
	write("req-lc-uncached", ts, 0)
	write("req-lc-cached", ts.Add(time.Second), 100_000)

	// Mark cached row settled and remove all long-context prefill tiers via SIGHUP
	// BEFORE recovery runs. Persisted prefill_multiplier_ppm must keep both rows valid.
	if _, err := store.db.ExecContext(ctx, `UPDATE ledger_request_credits SET settled = 1 WHERE request_id = 'req-lc-cached'`); err != nil {
		t.Fatal(err)
	}
	store.SetLongContextPrefillTiers(nil)

	if err := store.RecoverLedger(ctx, RecoverInput{ScanFrom: ts.Add(-time.Minute), ScanTo: ts.Add(time.Minute), Source: "startup_scan"}); err != nil {
		t.Fatalf("RecoverLedger after prefill-tier removal must succeed: %v", err)
	}
	// Pro (10% off): prompt 90k*2=180k, cache 18k*2=36k, completion 360k.
	// Uncached: 0.2M*180k + 0.1M*360k = 36k + 36k = 72k.
	// Cached:   0.1M*180k + 0.1M*36k + 0.1M*360k = 18k + 3.6k + 36k = 57.6k.
	for _, tc := range []struct {
		reqID string
		want  int64
	}{
		{"req-lc-uncached", 72_000},
		{"req-lc-cached", 57_600},
	} {
		var gross, prefillMult int64
		var quarantined int
		if err := store.db.QueryRowContext(ctx, `SELECT gross_credits, quarantined, prefill_multiplier_ppm FROM ledger_request_credits WHERE request_id = ?`, tc.reqID).Scan(&gross, &quarantined, &prefillMult); err != nil {
			t.Fatalf("query %s: %v", tc.reqID, err)
		}
		if quarantined != 0 || gross != tc.want || prefillMult != 2_000_000 {
			t.Fatalf("%s: got gross=%d quarantined=%d prefill=%d, want gross=%d quarantined=0 prefill=2000000", tc.reqID, gross, quarantined, prefillMult, tc.want)
		}
	}
}

func TestMemberVerifiedReceiptPrefillTierSurvivesPromptDropAndSIGHUPRemoval(t *testing.T) {
	model := "deepseek/deepseek-v4.1-flash-1214"
	baseRate := config.RateCardEntry{PromptCreditsPerMtok: 100_000, CompletionCreditsPerMtok: 400_000}
	baseRate.SetPromptCacheHitCreditsPerMtok(20_000)

	fixtures := loadSettlementVerifierFixtures(t)
	pubkey := decodeSettlementVerifierPubkey(t, fixtures.ProviderReceiptPubkeyB64)
	tuple := firstSettlementTupleWithTerminal(t, fixtures, "normal_done")
	svInput := settlementVerifierInputFromFixture(t, fixtures, tuple, pubkey)
	svInput.RouteSnapshot.RouteSnapshotMode = RouteSnapshotModeEnforce
	reqStore, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	ts := time.UnixMilli(svInput.TerminalStateTSUnixMS).UTC()
	depAt := ts.Add(-time.Hour)

	cfg := config.RewardsConfig{
		GlobalMultiplier: 1.0,
		ProviderShare:    0.8,
		RateCard:         map[string]config.RateCardEntry{model: baseRate},
	}
	snapshotID, err := store.InsertConfigSnapshot(ctx, cfg, depAt)
	if err != nil {
		t.Fatal(err)
	}
	store.SetMemberTiersConfig(memberTestConfig())
	store.SetLongContextPrefillTiers([]config.LongContextPrefillTier{
		{MinPromptTokens: 100_000, PromptMultiplierPPM: 2_000_000},
	})
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_vr_lc", EventType: "checkout.session.completed", PaymentIntentID: "pi_vr_lc",
		AccountID: svInput.AccountScope, StripeCustomerID: "cus_vr_lc", CheckoutSessionID: "cs_vr_lc", AmountCredits: 49_000_000, Source: "checkout",
	}, depAt); err != nil {
		t.Fatal(err)
	}
	seedSettlementReceiptEvidence(t, store, svInput)
	markSPEC022ReceiptVerified(t, store.db, svInput)

	// Hot path starts above 100k tier; receipt billable input is below 100k tier.
	pp := int64(150_000)
	cached := int64(1)
	cp := svInput.ExpectedUsage.BillableOutputTokens
	row := requestlog.Row{
		TSUtc: ts, RequestID: svInput.RequestID, AccountID: svInput.AccountScope, Model: model,
		ProviderAssignedID: "assigned-vrlc", PromptTokens: &pp, CachedPromptTokens: &cached, CompletionTokens: &cp,
		Status: 200, BuyerIP: "127.0.0.1",
	}
	hpInput := HotPathInput{
		RequestID: svInput.RequestID, AttemptN: int(svInput.AttemptN), ProviderAssignedID: "assigned-vrlc", ProviderID: svInput.ProviderID,
		Model: model, Status: 200, TSUtc: ts, PromptTokens: &pp, CachedPromptTokens: &cached, CompletionTokens: &cp,
		ConfigSnapshotID: snapshotID, RateEntry: baseRate, RateCard: cfg.RateCard,
		MultiplierPPM: 1_000_000, ProviderShareBps: 8000, ProviderRuntimeSource: "mlx_cache",
		ConversationKeyed: true, StickyResult: "hit",
		SettlementAccountScopeHash: SettlementAccountScopeHash(svInput.AccountScope),
		SettlementPolicyMode:       RouteSnapshotModeEnforce,
		SettlementPolicyVersion:    svInput.RouteSnapshot.RouteSnapshotPolicyVersion,
	}
	if err := store.WriteHotPath(ctx, reqStore, row, hpInput); err != nil {
		t.Fatalf("WriteHotPath: %v", err)
	}

	// Remove prefill tiers via SIGHUP BEFORE sync.
	store.SetLongContextPrefillTiers(nil)
	reason, err := store.syncVerifiedReceiptLedgerCreditForAttemptTx(ctx, store.db, svInput.RequestID, int64(svInput.AttemptN), svInput.ProviderID)
	if err != nil || reason != "" {
		t.Fatalf("first sync after SIGHUP removal: reason=%q err=%v, want empty/nil", reason, err)
	}
	// Second plan call (like ceiling_restatement.go) sees lowered lrc.prompt_tokens (< 100k).
	vrRow, found, err := loadVerifiedReceiptCreditRowTx(ctx, store.db, svInput.RequestID, int64(svInput.AttemptN), svInput.ProviderID)
	if err != nil || !found {
		t.Fatalf("loadVerifiedReceiptCreditRowTx: found=%v err=%v", found, err)
	}
	plan, err := store.planVerifiedReceiptCreditTx(ctx, store.db, vrRow, intPtrFromNull(vrRow.ledgerEstimate))
	if err != nil || plan.quarantineReason != "" {
		t.Fatalf("second planVerifiedReceiptCreditTx after prompt drop: reason=%q err=%v, want empty/nil", plan.quarantineReason, err)
	}
}

func TestStripePromoClawbackDisputeWonNoCashLoss(t *testing.T) {
	ctx := context.Background()
	now := memberDay(1)

	seedGrantedPromo := func(t *testing.T, store *Store, acct, cus, pi string, depCredits, bonusCredits, spentPromo int64) {
		t.Helper()
		if _, err := store.CreatePromoCode(ctx, CreatePromoCodeInput{
			Code: "PRW4", Kind: PromoKindBonusPercent, AppliesTo: PromoAppliesToPaygTopUp,
			AllowedRails: "stripe_card", BonusBps: 5000, MinDepositCredits: 20_000_000, MaxBonusCredits: 10_000_000,
		}, now); err != nil {
			t.Fatal(err)
		}
		if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
			EventID: "evt_dep_" + pi, EventType: "payment_intent.succeeded", PaymentIntentID: pi,
			AccountID: acct, StripeCustomerID: cus, Source: "checkout",
			AmountCredits: depCredits, CardFingerprint: "fp_" + pi, PromoCode: "PRW4",
		}, now); err != nil {
			t.Fatal(err)
		}
		if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
			if _, err := grantPromoCreditsTx(ctx, conn, acct, promoCreditSourcePromoCode, bonusCredits, "test_grant:"+pi, `{}`, now); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, `UPDATE pending_promo_grants SET status = 'granted' WHERE payment_intent_id = ?`, pi); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, `UPDATE promo_redemptions SET status = 'redeemed' WHERE source_ref = ? AND rail = 'stripe_card'`, pi); err != nil {
				return err
			}
			if spentPromo > 0 {
				if _, err := conn.ExecContext(ctx, `UPDATE promo_credit_balances SET spent_credits = ? WHERE account_id = ?`, spentPromo, acct); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("single_pi_warning_closed_restores_full_cash", func(t *testing.T) {
		store := newTestStripeBillingStore(t)
		seedGrantedPromo(t, store, "acct_pw1", "cus_pw1", "pi_pw1", 20_000_000, 10_000_000, 5_000_000)

		if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_pw1_d", "dp_pw1", "pi_pw1", 20_000_000, now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_pw1_c", "dp_pw1", "warning_closed", now.Add(2*time.Minute)); err != nil {
			t.Fatal(err)
		}
		bal, err := store.PrepaidBalanceFor(ctx, "acct_pw1")
		if err != nil {
			t.Fatal(err)
		}
		if bal.PaidCredits != 20_000_000 || bal.StripeClawbackOwed != 0 || bal.StripeBlocked() {
			t.Fatalf("single PI warning_closed balance: %+v, want paid=20M owed=0 unblocked", bal)
		}
		pBal, err := store.PromoBalanceFor(ctx, "acct_pw1")
		if err != nil || pBal.GrantedCredits != 10_000_000 {
			t.Fatalf("single PI promo balance: %+v err=%v, want granted=10M", pBal, err)
		}
	})

	t.Run("cross_pi_open_promo_owed_shielded", func(t *testing.T) {
		store := newTestStripeBillingStore(t)
		seedGrantedPromo(t, store, "acct_pw2", "cus_pw2", "pi_pw2_1", 20_000_000, 10_000_000, 10_000_000)
		if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
			EventID: "evt_dep_pi_pw2_2", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_pw2_2",
			AccountID: "acct_pw2", StripeCustomerID: "cus_pw2", Source: "checkout", AmountCredits: 20_000_000,
		}, now.Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		// Open dispute on pi_1 (takes 20M cash + records 10M promo clawback owed) and pi_2 (takes 20M cash).
		if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_pw2_d1", "dp_pw2_1", "pi_pw2_1", 20_000_000, now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_pw2_d2", "dp_pw2_2", "pi_pw2_2", 20_000_000, now.Add(2*time.Minute)); err != nil {
			t.Fatal(err)
		}
		// Closing dp_2 won first must NOT steal 10M from pi_2 to pay dp_1's open promo clawback.
		if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_pw2_c2", "dp_pw2_2", "won", now.Add(3*time.Minute)); err != nil {
			t.Fatal(err)
		}
		balMid, err := store.PrepaidBalanceFor(ctx, "acct_pw2")
		if err != nil {
			t.Fatal(err)
		}
		if balMid.PaidCredits != 20_000_000 || balMid.StripeClawbackOwed != 10_000_000 || !balMid.StripeDisputeFrozen {
			t.Fatalf("cross PI mid balance: %+v, want paid=20M owed=10M frozen=true", balMid)
		}
		if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_pw2_c1", "dp_pw2_1", "won", now.Add(4*time.Minute)); err != nil {
			t.Fatal(err)
		}
		balEnd, err := store.PrepaidBalanceFor(ctx, "acct_pw2")
		if err != nil {
			t.Fatal(err)
		}
		if balEnd.PaidCredits != 40_000_000 || balEnd.StripeClawbackOwed != 0 || balEnd.StripeBlocked() {
			t.Fatalf("cross PI end balance: %+v, want paid=40M owed=0 unblocked", balEnd)
		}
	})
}

func TestStripeInterveningDepositDuringOpenShortfallBothOrders(t *testing.T) {
	ctx := context.Background()
	now := memberDay(1)

	for _, tc := range []struct {
		name     string
		closeOrd [2]string
	}{
		{"dp1_then_dp2", [2]string{"dp_id_1", "dp_id_2"}},
		{"dp2_then_dp1", [2]string{"dp_id_2", "dp_id_1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newTestStripeBillingStore(t)
			if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
				EventID: "evt_id_dep1", EventType: "checkout.session.completed", PaymentIntentID: "pi_id_1",
				AccountID: "acct_id", StripeCustomerID: "cus_id", CheckoutSessionID: "cs_id_1", AmountCredits: 100_000_000, Source: "checkout",
			}, now); err != nil {
				t.Fatal(err)
			}
			if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 50000000 WHERE account_id = 'acct_id'`); err != nil {
				t.Fatal(err)
			}
			if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_id_d1", "dp_id_1", "pi_id_1", 50_000_000, now.Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_id_d2", "dp_id_2", "pi_id_1", 50_000_000, now.Add(2*time.Minute)); err != nil {
				t.Fatal(err)
			}
			if _, err := store.ApplyStripeRefund(ctx, "evt_id_r1", "pi_id_1", 50_000_000, now.Add(3*time.Minute)); err != nil {
				t.Fatal(err)
			}
			// Intervening deposit arrives while dp_1 and dp_2 are still open: must NOT consume dp_2's tentative shortfall.
			depRes, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
				EventID: "evt_id_dep2", EventType: "checkout.session.completed", PaymentIntentID: "pi_id_2",
				AccountID: "acct_id", StripeCustomerID: "cus_id", CheckoutSessionID: "cs_id_2", AmountCredits: 50_000_000, Source: "checkout",
			}, now.Add(4*time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			if depRes.ClawbackOffset != 0 || depRes.NetPaidCredits != 50_000_000 {
				t.Fatalf("intervening deposit offset=%d net=%d, want 0/50M", depRes.ClawbackOffset, depRes.NetPaidCredits)
			}
			if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_id_c1", tc.closeOrd[0], "won", now.Add(5*time.Minute)); err != nil {
				t.Fatal(err)
			}
			if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_id_c2", tc.closeOrd[1], "won", now.Add(6*time.Minute)); err != nil {
				t.Fatal(err)
			}
			bal, err := store.PrepaidBalanceFor(ctx, "acct_id")
			if err != nil {
				t.Fatal(err)
			}
			if bal.RawUSDCAvailable() != 50_000_000 || bal.StripeClawbackOwed != 0 || bal.StripeDisputeFrozen || bal.StripeBlocked() {
				t.Fatalf("%s final balance: %+v, want avail=50M owed=0 frozen=false unblocked", tc.name, bal)
			}
		})
	}
}

func TestStripeDisputeWonSettlesCrystallizedPromoDebt(t *testing.T) {
	ctx := context.Background()
	now := memberDay(1)

	seedGranted := func(t *testing.T, store *Store, acct, cus, pi string, depCredits, minDep, bps, maxBonus, bonusCredits int64) {
		t.Helper()
		if _, err := store.CreatePromoCode(ctx, CreatePromoCodeInput{
			Code: "PRW5", Kind: PromoKindBonusPercent, AppliesTo: PromoAppliesToPaygTopUp,
			AllowedRails: "stripe_card", BonusBps: bps, MinDepositCredits: minDep, MaxBonusCredits: maxBonus,
		}, now); err != nil {
			t.Fatal(err)
		}
		if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
			EventID: "evt_dep_" + pi, EventType: "payment_intent.succeeded", PaymentIntentID: pi,
			AccountID: acct, StripeCustomerID: cus, Source: "checkout",
			AmountCredits: depCredits, CardFingerprint: "fp_" + pi, PromoCode: "PRW5",
		}, now); err != nil {
			t.Fatal(err)
		}
		if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
			if _, err := grantPromoCreditsTx(ctx, conn, acct, promoCreditSourcePromoCode, bonusCredits, "test_grant:"+pi, `{}`, now); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, `UPDATE pending_promo_grants SET status = 'granted' WHERE payment_intent_id = ?`, pi); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, `UPDATE promo_redemptions SET status = 'redeemed' WHERE source_ref = ? AND rail = 'stripe_card'`, pi); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, `UPDATE promo_credit_balances SET spent_credits = ? WHERE account_id = ?`, bonusCredits, acct); err != nil {
				return err
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("keepShortfall_zero_netDeposit_below_min", func(t *testing.T) {
		store := newTestStripeBillingStore(t)
		seedGranted(t, store, "acct_c5a", "cus_c5a", "pi_c5a_1", 20_000_000, 20_000_000, 5000, 10_000_000, 10_000_000)

		if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_c5a_d1", "dp_c5a_1", "pi_c5a_1", 10_000_000, now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ApplyStripeRefund(ctx, "evt_c5a_r1", "pi_c5a_1", 10_000_000, now.Add(2*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
			EventID: "evt_c5a_dep2", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_c5a_2",
			AccountID: "acct_c5a", StripeCustomerID: "cus_c5a", Source: "checkout", AmountCredits: 20_000_000,
		}, now.Add(3*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_c5a_c1", "dp_c5a_1", "won", now.Add(4*time.Minute)); err != nil {
			t.Fatal(err)
		}
		bal, err := store.PrepaidBalanceFor(ctx, "acct_c5a")
		if err != nil {
			t.Fatal(err)
		}
		if bal.PaidCredits != 20_000_000 || bal.StripeClawbackOwed != 0 || bal.StripeDisputeFrozen || bal.StripeBlocked() {
			t.Fatalf("case 1 final balance: %+v, want paid=20M owed=0 frozen=false unblocked", bal)
		}
	})

	t.Run("keepShortfall_positive_partial_promo_reversal", func(t *testing.T) {
		store := newTestStripeBillingStore(t)
		seedGranted(t, store, "acct_c5b", "cus_c5b", "pi_c5b_1", 100_000_000, 10_000_000, 5000, 50_000_000, 50_000_000)
		if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 100000000 WHERE account_id = 'acct_c5b'`); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_c5b_d1", "dp_c5b_1", "pi_c5b_1", 100_000_000, now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ApplyStripeRefund(ctx, "evt_c5b_r1", "pi_c5b_1", 40_000_000, now.Add(2*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
			EventID: "evt_c5b_dep2", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_c5b_2",
			AccountID: "acct_c5b", StripeCustomerID: "cus_c5b", Source: "checkout", AmountCredits: 100_000_000,
		}, now.Add(3*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_c5b_c1", "dp_c5b_1", "won", now.Add(4*time.Minute)); err != nil {
			t.Fatal(err)
		}
		bal, err := store.PrepaidBalanceFor(ctx, "acct_c5b")
		if err != nil {
			t.Fatal(err)
		}
		if bal.RawUSDCAvailable() != 40_000_000 || bal.StripeClawbackOwed != 0 || bal.StripeDisputeFrozen || bal.StripeBlocked() {
			t.Fatalf("case 2 final balance: %+v, want avail=40M owed=0 frozen=false unblocked", bal)
		}
	})
}

func TestStripeSecondDisputeDoesNotRecountSettledPromoClawback(t *testing.T) {
	ctx := context.Background()
	now := memberDay(1)
	store := newTestStripeBillingStore(t)

	if _, err := store.CreatePromoCode(ctx, CreatePromoCodeInput{
		Code: "PRW5S", Kind: PromoKindBonusPercent, AppliesTo: PromoAppliesToPaygTopUp,
		AllowedRails: "stripe_card", BonusBps: 5000, MinDepositCredits: 10_000_000, MaxBonusCredits: 50_000_000,
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_s5_dep1", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_s5_1",
		AccountID: "acct_s5", StripeCustomerID: "cus_s5", Source: "checkout",
		AmountCredits: 100_000_000, CardFingerprint: "fp_s5_1", PromoCode: "PRW5S",
	}, now); err != nil {
		t.Fatal(err)
	}
	if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if _, err := grantPromoCreditsTx(ctx, conn, "acct_s5", promoCreditSourcePromoCode, 50_000_000, "test_grant:pi_s5_1", `{}`, now); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `UPDATE pending_promo_grants SET status = 'granted' WHERE payment_intent_id = 'pi_s5_1'`); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `UPDATE promo_redemptions SET status = 'redeemed' WHERE source_ref = 'pi_s5_1' AND rail = 'stripe_card'`); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `UPDATE promo_credit_balances SET spent_credits = 50000000 WHERE account_id = 'acct_s5'`); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 100000000 WHERE account_id = 'acct_s5'`); err != nil {
		t.Fatal(err)
	}
	// First dispute + partial refund + win: leaves 20M settled promo + 40M refund = 60M settled owed.
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_s5_d1", "dp_s5_1", "pi_s5_1", 50_000_000, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeRefund(ctx, "evt_s5_r1", "pi_s5_1", 40_000_000, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_s5_c1", "dp_s5_1", "won", now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	// Deposit pi_2 pays off the 60M settled debt (owed becomes 0).
	if res, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_s5_dep2", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_s5_2",
		AccountID: "acct_s5", StripeCustomerID: "cus_s5", Source: "checkout", AmountCredits: 60_000_000,
	}, now.Add(4*time.Minute)); err != nil || res.ClawbackOffset != 60_000_000 {
		t.Fatalf("pi_2 offset=%d err=%v, want 60M", res.ClawbackOffset, err)
	}
	// Second dispute opens on pi_1 (30M tentative promo + 10M tentative shortfall = 40M tentative).
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_s5_d2", "dp_s5_2", "pi_s5_1", 10_000_000, now.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	// Separate pi_3 (20M) is spent and refunded -> 20M settled debt (total owed=60M: 40M tentative + 20M settled).
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_s5_dep3", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_s5_3",
		AccountID: "acct_s5", StripeCustomerID: "cus_s5", Source: "checkout", AmountCredits: 20_000_000,
	}, now.Add(6*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = spent_credits + 20000000 WHERE account_id = 'acct_s5'`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeRefund(ctx, "evt_s5_r3", "pi_s5_3", 20_000_000, now.Add(7*time.Minute)); err != nil {
		t.Fatal(err)
	}
	// Deposit pi_4 (20M) must offset pi_3's 20M settled debt, NOT be blocked by pi_1's settled c1.rem_owed.
	res4, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_s5_dep4", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_s5_4",
		AccountID: "acct_s5", StripeCustomerID: "cus_s5", Source: "checkout", AmountCredits: 20_000_000,
	}, now.Add(8*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if res4.ClawbackOffset != 20_000_000 || res4.NetPaidCredits != 0 {
		t.Fatalf("pi_4 offset=%d net=%d, want 20M/0", res4.ClawbackOffset, res4.NetPaidCredits)
	}
	// Winning dp_2 clears the remaining 40M tentative debt cleanly.
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_s5_c2", "dp_s5_2", "won", now.Add(9*time.Minute)); err != nil {
		t.Fatal(err)
	}
	bal, err := store.PrepaidBalanceFor(ctx, "acct_s5")
	if err != nil {
		t.Fatal(err)
	}
	if bal.RawUSDCAvailable() != 0 || bal.StripeClawbackOwed != 0 || bal.StripeDisputeFrozen || bal.StripeBlocked() {
		t.Fatalf("final balance: %+v, want avail=0 owed=0 frozen=false unblocked", bal)
	}
}

func TestMemberRateBoundsMatchRejectsTamperedCacheRate(t *testing.T) {
	base := RateCardEntry{PromptCreditsPerMtok: 100_000, CompletionCreditsPerMtok: 400_000}
	base.SetPromptCacheHitCreditsPerMtok(20_000)
	if memberRateBoundsMatch(base, 1_000_000, 8000, 1_000_000, 90_000, 360_000, 1_000_000, 8000, sql.NullInt64{Valid: false}) {
		t.Fatal("expected NULL prompt_cache_hit_rate_per_mtok to be rejected")
	}
	if memberRateBoundsMatch(base, 1_000_000, 8000, 1_000_000, 90_000, 360_000, 1_000_000, 8000, sql.NullInt64{Int64: 0, Valid: true}) {
		t.Fatal("expected zero cache rate to be rejected when base cache rate > 0")
	}
	if memberRateBoundsMatch(base, 1_000_000, 8000, 500_000, 90_000, 360_000, 1_000_000, 8000, sql.NullInt64{Int64: 18_000, Valid: true}) {
		t.Fatal("expected prefill_multiplier_ppm < 1_000_000 to be rejected")
	}
	if !memberRateBoundsMatch(base, 1_000_000, 8000, 1_000_000, 90_000, 360_000, 1_000_000, 8000, sql.NullInt64{Int64: 18_000, Valid: true}) {
		t.Fatal("expected valid discounted member rate to match")
	}
}

func TestMemberTiersAffiliateCommissionAllTiersAndMarginCap(t *testing.T) {
	model := "deepseek/deepseek-v4.1-flash-1214"
	cases := []struct {
		name               string
		deposit            int64
		wantDiscountBps    int64
		wantMarginBps      int64
		wantStarterComm    int64
		wantPartnerComm    int64
		grossListPerMtok   int64
		wantChargedCredits int64
	}{
		{
			name:               "starter_5pct",
			deposit:            9_000_000,
			wantDiscountBps:    500,
			wantMarginBps:      1578,    // (2000-500)*10000/9500
			wantStarterComm:    380_000, // 5% of 7_600_000 (cap 599_640)
			wantPartnerComm:    599_640, // 50% of (7_600_000 * 1578 / 10000)
			grossListPerMtok:   4_000_000,
			wantChargedCredits: 7_600_000,
		},
		{
			name:               "builder_8pct",
			deposit:            19_000_000,
			wantDiscountBps:    800,
			wantMarginBps:      1304,    // (2000-800)*10000/9200
			wantStarterComm:    460_000, // 5% of 9_200_000 (cap 599_840)
			wantPartnerComm:    599_840, // 50% of (9_200_000 * 1304 / 10000)
			grossListPerMtok:   5_000_000,
			wantChargedCredits: 9_200_000,
		},
		{
			name:               "pro_10pct",
			deposit:            49_000_000,
			wantDiscountBps:    1000,
			wantMarginBps:      1111,    // (2000-1000)*10000/9000
			wantStarterComm:    450_000, // 5% of 9_000_000 (cap 499_950)
			wantPartnerComm:    499_950, // 50% of (9_000_000 * 1111 / 10000)
			grossListPerMtok:   5_000_000,
			wantChargedCredits: 9_000_000,
		},
		{
			name:               "max_12pct",
			deposit:            149_000_000,
			wantDiscountBps:    1200,
			wantMarginBps:      909,     // (2000-1200)*10000/8800
			wantStarterComm:    399_960, // capped at 50% of (8_800_000 * 909 / 10000)
			wantPartnerComm:    399_960, // capped identically
			grossListPerMtok:   5_000_000,
			wantChargedCredits: 8_800_000,
		},
	}

	for _, partner := range []bool{false, true} {
		for _, tc := range cases {
			tierLabel := "starter_aff"
			if partner {
				tierLabel = "partner_aff"
			}
			t.Run(tc.name+"/"+tierLabel, func(t *testing.T) {
				store := openTestBillingStore(t)
				store.SetMemberTiersConfig(memberTestConfig())
				cfg := store.AffiliateConfig()
				cfg.Enabled = true
				cfg.DefaultRoutedMarginBps = 2000
				cfg.MaxNetMarginShareBps = 5000
				cfg.StarterRoutedBps = 500
				cfg.PartnerRoutedBps = 1000
				cfg.PartnerMinPayingReferrals = 2
				cfg.PartnerMinReferralSpendCredits = 10_000_000
				cfg.FirstDepositBonusBps = 0
				store.SetAffiliateConfig(cfg)

				ctx := context.Background()
				now := memberDay(1)
				dash, err := store.GetAffiliateDashboard(ctx, "acct_ref", 101, 20, now)
				if err != nil {
					t.Fatalf("GetAffiliateDashboard: %v", err)
				}
				if partner {
					// Seed 2 paying referrals so acct_ref qualifies for partner tier (10%).
					for i, other := range []string{"acct_p1", "acct_p2"} {
						if _, _, err := store.AttributeReferral(ctx, other, int64(300+i), dash.Code, now.Add(-time.Hour), "link", now); err != nil {
							t.Fatalf("AttributeReferral(%s): %v", other, err)
						}
						if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
							_, err := conn.ExecContext(ctx, `
INSERT INTO affiliate_ledger (
    referrer_account_id, referred_account_id, source_type, source_ref_id, model,
    paid_spend_credits, net_margin_credits, rate_bps, commission_credits, settled_credits,
    tier_at_accrual, status, accrued_at_utc, mature_at_utc
) VALUES ('acct_ref', ?, 'routed', ?, 'm', 10000000, 2000000, 500, 500000, 0, 'starter', 'available', ?, ?)`,
								other, "seed:"+other, now.Format(time.RFC3339Nano), now.Add(24*time.Hour).Format(time.RFC3339Nano))
							return err
						}); err != nil {
							t.Fatalf("seed partner ledger: %v", err)
						}
					}
				}
				if _, created, err := store.AttributeReferral(ctx, "acct_buyer", 202, dash.Code, now.Add(-time.Hour), "link", now); err != nil || !created {
					t.Fatalf("AttributeReferral: created=%v err=%v", created, err)
				}
				seedAdditionalPrepaidDeposit(t, store, "acct_buyer", "nonce_"+tc.name, tc.deposit, now)

				hold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
					AccountID:           "acct_buyer",
					RequestID:           "req_" + tc.name,
					Model:               model,
					NormalizedModel:     model,
					Funding:             RoutedFundingPrepaid,
					MaxPromptTokens:     1_000_000,
					MaxOutputTokens:     1_000_000,
					PromptRatePerMtok:   tc.grossListPerMtok,
					CompletionRateMtok:  tc.grossListPerMtok,
					GlobalMultiplierPPM: 1_000_000,
					Now:                 now.Add(time.Minute),
				})
				if err != nil {
					t.Fatalf("AdmitRoutedHold: %v", err)
				}
				if !hold.WholesaleApplied || hold.MemberDiscountBps != tc.wantDiscountBps {
					t.Fatalf("hold flags: wholesale=%v member_discount_bps=%d, want true/%d", hold.WholesaleApplied, hold.MemberDiscountBps, tc.wantDiscountBps)
				}

				// Confirm DB persistence via direct scan.
				var dbBps int64
				if err := store.db.QueryRowContext(ctx, `SELECT member_discount_bps FROM routed_holds WHERE hold_id = ?`, hold.HoldID).Scan(&dbBps); err != nil {
					t.Fatalf("query member_discount_bps: %v", err)
				}
				if dbBps != tc.wantDiscountBps {
					t.Fatalf("db member_discount_bps=%d, want %d", dbBps, tc.wantDiscountBps)
				}

				charge, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
					HoldID:           hold.HoldID,
					PromptTokens:     1_000_000,
					CompletionTokens: 1_000_000,
					SettleReason:     "completed",
					Now:              now.Add(2 * time.Minute),
				})
				if err != nil {
					t.Fatalf("CloseRoutedHold: %v", err)
				}
				if !charge.WholesaleApplied || charge.GrossCredits != tc.wantChargedCredits {
					t.Fatalf("charge: wholesale=%v gross=%d, want true/%d", charge.WholesaleApplied, charge.GrossCredits, tc.wantChargedCredits)
				}

				wantNetMargin := mulDivInt64(tc.wantChargedCredits, tc.wantMarginBps, 10_000)
				wantComm := tc.wantStarterComm
				if partner {
					wantComm = tc.wantPartnerComm
				}
				var gotNetMargin, gotComm int64
				var gotTier string
				if err := store.db.QueryRowContext(ctx, `
SELECT net_margin_credits, commission_credits, tier_at_accrual
  FROM affiliate_ledger
 WHERE referred_account_id = 'acct_buyer'`).Scan(&gotNetMargin, &gotComm, &gotTier); err != nil {
					t.Fatalf("query affiliate_ledger: %v", err)
				}
				if gotNetMargin != wantNetMargin || gotComm != wantComm {
					t.Fatalf("ledger net_margin=%d comm=%d tier=%s, want %d/%d", gotNetMargin, gotComm, gotTier, wantNetMargin, wantComm)
				}
			})
		}
	}
}

func TestMemberTiersAffiliateLowMarginAndLegacyOverlap(t *testing.T) {
	ctx := context.Background()
	now := memberDay(1)
	model := "deepseek/deepseek-v4.1-flash-1214"

	// 1. Low-margin model (marginBps <= memberDiscountBps) clamps to 0 commission.
	t.Run("low_margin_clamps_to_zero", func(t *testing.T) {
		store := openTestBillingStore(t)
		store.SetMemberTiersConfig(memberTestConfig())
		cfg := store.AffiliateConfig()
		cfg.Enabled = true
		cfg.RoutedMarginBpsByModel = map[string]int64{model: 800}
		cfg.FirstDepositBonusBps = 0
		store.SetAffiliateConfig(cfg)

		dash, _ := store.GetAffiliateDashboard(ctx, "acct_ref", 101, 20, now)
		if _, _, err := store.AttributeReferral(ctx, "acct_low", 202, dash.Code, now.Add(-time.Hour), "link", now); err != nil {
			t.Fatal(err)
		}
		seedAdditionalPrepaidDeposit(t, store, "acct_low", "nonce_low", 19_000_000, now) // builder = 800 bps

		hold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID: "acct_low", RequestID: "req_low_1", Model: model, NormalizedModel: model,
			Funding: RoutedFundingPrepaid, MaxPromptTokens: 1_000_000, MaxOutputTokens: 1_000_000,
			PromptRatePerMtok: 5_000_000, CompletionRateMtok: 5_000_000, GlobalMultiplierPPM: 1_000_000,
			Now: now.Add(time.Minute),
		})
		if err != nil {
			t.Fatal(err)
		}
		charge, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: hold.HoldID, PromptTokens: 1_000_000, CompletionTokens: 1_000_000,
			SettleReason: "completed", Now: now.Add(2 * time.Minute),
		})
		if err != nil {
			t.Fatal(err)
		}
		if charge.USDCChargeCredits <= 0 {
			t.Fatalf("expected real USDC spend, got %+v", charge)
		}
		var cnt int
		if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM affiliate_ledger WHERE referred_account_id = 'acct_low'`).Scan(&cnt); err != nil {
			t.Fatal(err)
		}
		if cnt != 0 {
			t.Fatalf("expected 0 commissions when marginBps <= memberDiscountBps, got %d", cnt)
		}
	})

	// 2. Out-of-bounds memberDiscountBps fails closed to 0 margin/commission.
	t.Run("out_of_bounds_discount_fails_closed", func(t *testing.T) {
		store := openTestBillingStore(t)
		cfg := store.AffiliateConfig()
		cfg.Enabled = true
		cfg.DefaultRoutedMarginBps = 2000
		cfg.FirstDepositBonusBps = 0
		store.SetAffiliateConfig(cfg)
		dash, _ := store.GetAffiliateDashboard(ctx, "acct_ref", 101, 20, now)
		if _, _, err := store.AttributeReferral(ctx, "acct_oob", 202, dash.Code, now.Add(-time.Hour), "link", now); err != nil {
			t.Fatal(err)
		}
		for _, badBps := range []int64{-1, -500, 10_000, 15_000} {
			if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
				return store.accrueAffiliateCommissionEligibleTx(ctx, conn, "acct_oob", "routed", fmt.Sprintf("routed:oob:%d", badBps), model, model, 10_000_000, 0, 10_000_000, 0, badBps, now)
			}); err != nil {
				t.Fatalf("accrue(badBps=%d): %v", badBps, err)
			}
		}
		var cnt int
		if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM affiliate_ledger WHERE referred_account_id = 'acct_oob'`).Scan(&cnt); err != nil {
			t.Fatal(err)
		}
		if cnt != 0 {
			t.Fatalf("expected 0 commissions for out-of-bounds memberDiscountBps, got %d", cnt)
		}
	})

	// 3. Account with BOTH legacy SubscribePlan and member_tiers:
	//    - legacy rate wins -> 0 commission
	//    - member tier beats legacy on all token classes -> accrues with memberDiscountBps
	t.Run("legacy_plus_member_overlap", func(t *testing.T) {
		store := openTestBillingStore(t)
		store.SetMemberTiersConfig(memberTestConfig())
		cfg := store.AffiliateConfig()
		cfg.Enabled = true
		cfg.DefaultRoutedMarginBps = 2000
		cfg.FirstDepositBonusBps = 0
		store.SetAffiliateConfig(cfg)

		dash, _ := store.GetAffiliateDashboard(ctx, "acct_ref", 101, 20, now)
		if _, _, err := store.AttributeReferral(ctx, "acct_both", 202, dash.Code, now.Add(-time.Hour), "link", now); err != nil {
			t.Fatal(err)
		}
		seedAdditionalPrepaidDeposit(t, store, "acct_both", "nonce_both", 49_000_000, now) // pro = 1000 bps
		if _, err := store.SubscribePlan(ctx, "acct_both", "builder", true, now); err != nil {
			t.Fatalf("SubscribePlan: %v", err)
		}

		// Legacy builder plan covers deepseek/deepseek-v4.1-flash (much lower flat rate).
		wsModel := "deepseek/deepseek-v4.1-flash"
		mc := memberTestConfig()
		mc.Models = append(mc.Models, wsModel)
		store.SetMemberTiersConfig(mc)

		// 3a. Legacy flat rate beats member discount -> member_discount_bps=0 -> 0 commission.
		hLegacy, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID: "acct_both", RequestID: "req_both_legacy", Model: wsModel, NormalizedModel: wsModel,
			Funding: RoutedFundingPrepaid, MaxPromptTokens: 1_000_000, MaxOutputTokens: 1_000_000,
			PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000,
			Now: now.Add(time.Minute),
		})
		if err != nil {
			t.Fatal(err)
		}
		if !hLegacy.WholesaleApplied || hLegacy.MemberDiscountBps != 0 {
			t.Fatalf("legacy win: wholesale=%v bps=%d, want true/0", hLegacy.WholesaleApplied, hLegacy.MemberDiscountBps)
		}
		if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: hLegacy.HoldID, PromptTokens: 1_000_000, CompletionTokens: 1_000_000,
			SettleReason: "completed", Now: now.Add(2 * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		var cnt int
		if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM affiliate_ledger WHERE referred_account_id = 'acct_both'`).Scan(&cnt); err != nil {
			t.Fatal(err)
		}
		if cnt != 0 {
			t.Fatalf("expected 0 commissions when legacy beats member discount, got %d", cnt)
		}

		// 3b. When list price is low enough that 10% off member tier beats legacy flat rate on all token classes,
		// member_discount_bps=1000 and commission accrues.
		hMember, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID: "acct_both", RequestID: "req_both_member", Model: wsModel, NormalizedModel: wsModel,
			Funding: RoutedFundingPrepaid, MaxPromptTokens: 1_000_000, MaxOutputTokens: 1_000_000,
			PromptRatePerMtok: 1_000, CompletionRateMtok: 1_000, GlobalMultiplierPPM: 1_000_000,
			Now: now.Add(3 * time.Minute),
		})
		if err != nil {
			t.Fatal(err)
		}
		if !hMember.WholesaleApplied || hMember.MemberDiscountBps != 1000 {
			t.Fatalf("member win: wholesale=%v bps=%d, want true/1000", hMember.WholesaleApplied, hMember.MemberDiscountBps)
		}
		mCharge, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: hMember.HoldID, PromptTokens: 1_000_000, CompletionTokens: 1_000_000,
			SettleReason: "completed", Now: now.Add(4 * time.Minute),
		})
		if err != nil {
			t.Fatal(err)
		}
		if mCharge.USDCChargeCredits <= 0 {
			t.Fatalf("expected real USDC spend on member-win call, got %+v", mCharge)
		}
		if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM affiliate_ledger WHERE referred_account_id = 'acct_both'`).Scan(&cnt); err != nil {
			t.Fatal(err)
		}
		if cnt != 1 {
			t.Fatalf("expected 1 commission when member discount beats legacy on all token classes, got %d", cnt)
		}
	})

	// 4. Non-1.0 global multiplier with per-model RoutedMarginBpsByModel override and cache-hit tokens.
	t.Run("non_unit_multiplier_and_model_margin_override", func(t *testing.T) {
		store := openTestBillingStore(t)
		store.SetMemberTiersConfig(memberTestConfig())
		cfg := store.AffiliateConfig()
		cfg.Enabled = true
		cfg.DefaultRoutedMarginBps = 2000
		cfg.RoutedMarginBpsByModel = map[string]int64{model: 2500}
		cfg.MaxNetMarginShareBps = 5000
		cfg.StarterRoutedBps = 500
		cfg.FirstDepositBonusBps = 0
		store.SetAffiliateConfig(cfg)

		dash, err := store.GetAffiliateDashboard(ctx, "acct_ref", 101, 20, now)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.AttributeReferral(ctx, "acct_mult", 202, dash.Code, now.Add(-time.Hour), "link", now); err != nil {
			t.Fatal(err)
		}
		seedAdditionalPrepaidDeposit(t, store, "acct_mult", "nonce_mult", 49_000_000, now) // pro = 1000 bps

		// Base rates scaled by 1.5x before 10% member discount:
		// prompt: 2M * 1.5 * 0.9 = 2.7M; cache: 1M * 1.5 * 0.9 = 1.35M; completion: 2M * 1.5 * 0.9 = 2.7M
		hold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID: "acct_mult", RequestID: "req_mult_1", Model: model, NormalizedModel: model,
			Funding: RoutedFundingPrepaid, MaxPromptTokens: 2_000_000, MaxOutputTokens: 1_000_000,
			PromptRatePerMtok: 2_000_000, PromptCacheHitRatePerMtok: 1_000_000, CompletionRateMtok: 2_000_000,
			GlobalMultiplierPPM: 1_500_000, Now: now.Add(time.Minute),
		})
		if err != nil {
			t.Fatal(err)
		}
		if !hold.WholesaleApplied || hold.MemberDiscountBps != 1000 || hold.GlobalMultiplierPPM != 1_000_000 {
			t.Fatalf("unexpected hold: %+v", hold)
		}
		if hold.PromptRatePerMtok != 2_700_000 || hold.PromptCacheHitRatePerMtok != 1_350_000 || hold.CompletionRateMtok != 2_700_000 {
			t.Fatalf("unexpected discounted scaled rates: %+v", hold)
		}
		// 1M uncached prompt (2.7M) + 1M cached prompt (1.35M) + 1M completion (2.7M) = 6.75M gross.
		charge, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: hold.HoldID, PromptTokens: 2_000_000, CachedPromptTokens: 1_000_000, CompletionTokens: 1_000_000,
			SettleReason: "completed", Now: now.Add(2 * time.Minute),
		})
		if err != nil {
			t.Fatal(err)
		}
		if charge.GrossCredits != 6_750_000 || charge.USDCChargeCredits != 6_750_000 {
			t.Fatalf("unexpected charge: %+v", charge)
		}
		// effectiveMarginBps = floor((2500 - 1000) * 10000 / 9000) = 1666 bps.
		wantNetMargin := mulDivInt64(6_750_000, 1666, 10_000) // 1_124_550
		wantComm := mulDivInt64(6_750_000, 500, 10_000)       // 337_500 (< 50% cap 562_275)
		var gotNetMargin, gotComm int64
		if err := store.db.QueryRowContext(ctx, `SELECT net_margin_credits, commission_credits FROM affiliate_ledger WHERE referred_account_id = 'acct_mult'`).Scan(&gotNetMargin, &gotComm); err != nil {
			t.Fatal(err)
		}
		if gotNetMargin != wantNetMargin || gotComm != wantComm {
			t.Fatalf("ledger net_margin=%d comm=%d, want %d/%d", gotNetMargin, gotComm, wantNetMargin, wantComm)
		}
	})

	// 5. Below-1.0 global multiplier fails closed: MemberDiscountBps=0 and 0 affiliate commission.
	t.Run("below_unit_multiplier_skips_member_affiliate", func(t *testing.T) {
		store := openTestBillingStore(t)
		store.SetMemberTiersConfig(memberTestConfig())
		cfg := store.AffiliateConfig()
		cfg.Enabled = true
		cfg.DefaultRoutedMarginBps = 2000
		cfg.FirstDepositBonusBps = 0
		store.SetAffiliateConfig(cfg)

		dash, err := store.GetAffiliateDashboard(ctx, "acct_ref", 101, 20, now)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.AttributeReferral(ctx, "acct_sale", 202, dash.Code, now.Add(-time.Hour), "link", now); err != nil {
			t.Fatal(err)
		}
		seedAdditionalPrepaidDeposit(t, store, "acct_sale", "nonce_sale", 49_000_000, now) // pro = 1000 bps

		hold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID: "acct_sale", RequestID: "req_sale_1", Model: model, NormalizedModel: model,
			Funding: RoutedFundingPrepaid, MaxPromptTokens: 1_000_000, MaxOutputTokens: 1_000_000,
			PromptRatePerMtok: 2_000_000, CompletionRateMtok: 2_000_000,
			GlobalMultiplierPPM: 500_000, Now: now.Add(time.Minute),
		})
		if err != nil {
			t.Fatal(err)
		}
		if !hold.WholesaleApplied || hold.MemberDiscountBps != 0 {
			t.Fatalf("expected wholesale=true member_discount_bps=0 for below-1.0 multiplier, got %+v", hold)
		}
		if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: hold.HoldID, PromptTokens: 1_000_000, CompletionTokens: 1_000_000,
			SettleReason: "completed", Now: now.Add(2 * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		var cnt int
		if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM affiliate_ledger WHERE referred_account_id = 'acct_sale'`).Scan(&cnt); err != nil {
			t.Fatal(err)
		}
		if cnt != 0 {
			t.Fatalf("expected 0 commissions for below-1.0 multiplier, got %d", cnt)
		}
	})

	// 6. Offline late-admitted member-tier hold persists member_discount_bps and accrues 0 commission.
	t.Run("offline_late_admit_skips_affiliate", func(t *testing.T) {
		store := openTestBillingStore(t)
		store.SetMemberTiersConfig(memberTestConfig())
		cfg := store.AffiliateConfig()
		cfg.Enabled = true
		cfg.DefaultRoutedMarginBps = 2000
		cfg.FirstDepositBonusBps = 0
		store.SetAffiliateConfig(cfg)

		dash, err := store.GetAffiliateDashboard(ctx, "acct_ref", 101, 20, now)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := store.AttributeReferral(ctx, "acct_off", 202, dash.Code, now.Add(-time.Hour), "link", now); err != nil {
			t.Fatal(err)
		}
		seedAdditionalPrepaidDeposit(t, store, "acct_off", "nonce_off", 19_000_000, now) // builder = 800 bps

		hold, err := store.LateAdmitRoutedHold(ctx, RoutedLateAdmission{
			RoutedHoldAdmission: RoutedHoldAdmission{
				HoldID: "rh_00000000000000000000000000000001", AccountID: "acct_off", RequestID: "req_off_mem_1",
				Model: model, NormalizedModel: model, Funding: RoutedFundingPrepaid,
				MaxPromptTokens: 1_000_000, MaxOutputTokens: 1_000_000,
				PromptRatePerMtok: 1_000_000, CompletionRateMtok: 1_000_000,
				GlobalMultiplierPPM: 1_000_000, Now: now.Add(time.Minute),
			},
			OfflineBoundCredits: 2_000_000,
			OfflineAdmittedAt:   now.Add(time.Minute),
			CapCredits:          5_000_000,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !hold.Offline || !hold.WholesaleApplied || hold.MemberDiscountBps != 800 {
			t.Fatalf("unexpected offline member hold: %+v", hold)
		}
		var dbBps int64
		if err := store.db.QueryRowContext(ctx, `SELECT member_discount_bps FROM routed_holds WHERE hold_id = ?`, hold.HoldID).Scan(&dbBps); err != nil {
			t.Fatal(err)
		}
		if dbBps != 800 {
			t.Fatalf("db member_discount_bps=%d, want 800", dbBps)
		}
		if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: hold.HoldID, PromptTokens: 1_000_000, CompletionTokens: 1_000_000,
			SettleReason: "completed", Now: now.Add(2 * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
		var cnt int
		if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM affiliate_ledger WHERE referred_account_id = 'acct_off'`).Scan(&cnt); err != nil {
			t.Fatal(err)
		}
		if cnt != 0 {
			t.Fatalf("expected 0 commissions on offline member-tier hold, got %d", cnt)
		}
	})
}

func TestMemberDiscountBpsMigrationIdempotent(t *testing.T) {
	ctx := context.Background()
	store := openTestBillingStore(t)

	// Simulate a legacy routed_holds table without member_discount_bps.
	if _, err := store.db.ExecContext(ctx, `DROP TABLE routed_holds`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
CREATE TABLE routed_holds (
    hold_id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL,
    request_id TEXT NOT NULL UNIQUE,
    model TEXT NOT NULL,
    normalized_model TEXT NOT NULL,
    funding TEXT NOT NULL CHECK(funding IN ('prepaid','allowance')),
    day TEXT NOT NULL,
    max_prompt_tokens INTEGER NOT NULL CHECK(max_prompt_tokens >= 0),
    max_output_tokens INTEGER NOT NULL CHECK(max_output_tokens >= 0),
    bound_credits INTEGER NOT NULL CHECK(bound_credits >= 0),
    prompt_rate_per_mtok INTEGER NOT NULL CHECK(prompt_rate_per_mtok > 0),
    completion_rate_per_mtok INTEGER NOT NULL CHECK(completion_rate_per_mtok > 0),
    global_multiplier_ppm INTEGER NOT NULL CHECK(global_multiplier_ppm > 0),
    status TEXT NOT NULL CHECK(status IN ('active','closed')),
    created_at TEXT NOT NULL,
    closed_at TEXT NULL
)`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO routed_holds (
    hold_id, account_id, request_id, model, normalized_model, funding, day,
    max_prompt_tokens, max_output_tokens, bound_credits,
    prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm,
    status, created_at
) VALUES ('h_leg', 'acct_leg', 'req_leg', 'm', 'm', 'prepaid', '2027-01-01', 100, 100, 10, 100, 100, 1000000, 'active', '2027-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}

	// Run migration twice for idempotency.
	if err := store.ensureRoutedBillingTables(ctx); err != nil {
		t.Fatalf("first migration: %v", err)
	}
	if err := store.ensureRoutedBillingTables(ctx); err != nil {
		t.Fatalf("second migration: %v", err)
	}
	var bps int64
	if err := store.db.QueryRowContext(ctx, `SELECT member_discount_bps FROM routed_holds WHERE hold_id = 'h_leg'`).Scan(&bps); err != nil {
		t.Fatalf("read migrated row: %v", err)
	}
	if bps != 0 {
		t.Fatalf("migrated default member_discount_bps=%d, want 0", bps)
	}
}
