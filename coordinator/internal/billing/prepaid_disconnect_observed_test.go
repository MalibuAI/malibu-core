package billing

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

func TestPrepaidObservedDisconnectSettlement(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	admitPrepaid := func(t *testing.T, store *Store, acct, req string, maxPrompt, maxOut, pRate, cacheRate, cRate int64) RoutedHold {
		t.Helper()
		h, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID: acct, RequestID: req, Model: "m-disc", NormalizedModel: "m-disc",
			Funding: RoutedFundingPrepaid, MaxPromptTokens: maxPrompt, MaxOutputTokens: maxOut,
			PromptRatePerMtok: pRate, PromptCacheHitRatePerMtok: cacheRate, CompletionRateMtok: cRate,
			GlobalMultiplierPPM: 1_000_000, Now: now,
		})
		if err != nil {
			t.Fatalf("AdmitRoutedHold(%s): %v", req, err)
		}
		return h
	}

	t.Run("disconnect_without_usage_prices_uncached_and_clamps", func(t *testing.T) {
		store := openTestBillingStore(t)
		seedPrepaidAccount(t, store, "acct-pdisc-1", 10_000_000)

		// 1 credit/tok prompt (0.1 credit/tok cache hit), 2 credits/tok completion.
		// Bound = 10_000*1 + 5_000*2 = 20_000 credits.
		h := admitPrepaid(t, store, "acct-pdisc-1", "r-disc-1", 10_000, 5_000, 1_000_000, 100_000, 2_000_000)
		if h.BoundCredits != 20_000 {
			t.Fatalf("bound = %d, want 20000", h.BoundCredits)
		}
		ch, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID:                 h.HoldID,
			PromptTokens:           1_000,
			CachedPromptTokens:     900, // must be ignored on UseBound
			CacheWritePromptTokens: 100, // must be zeroed on UseBound
			CompletionTokens:       50,
			UseBound:               true,
			UseBoundObserved:       true,
			SettleReason:           "  CLIENT_DISCONNECT_WITHOUT_USAGE  ",
			Now:                    now.Add(time.Second),
		})
		if err != nil {
			t.Fatalf("CloseRoutedHold: %v", err)
		}
		// Uncached: 1000*1 + 50*2 = 1100 credits (< 20000 bound).
		if ch.PromptTokens != 1_000 || ch.CachedPromptTokens != 0 || ch.CacheWritePromptTokens != 0 || ch.CompletionTokens != 50 || ch.GrossCredits != 1_100 {
			t.Fatalf("got charge %+v, want (1000,0,0,50) gross=1100", ch)
		}

		// Clamp > MaxPromptTokens / > MaxOutputTokens / > BoundCredits.
		h2 := admitPrepaid(t, store, "acct-pdisc-1", "r-disc-clamp", 10_000, 5_000, 1_000_000, 100_000, 2_000_000)
		ch2, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: h2.HoldID, PromptTokens: 99_999, CachedPromptTokens: 5_000, CompletionTokens: 88_888,
			UseBound: true, UseBoundObserved: true, SettleReason: "client_disconnect_without_usage", Now: now.Add(2 * time.Second),
		})
		if err != nil {
			t.Fatalf("CloseRoutedHold clamp: %v", err)
		}
		if ch2.PromptTokens != 10_000 || ch2.CachedPromptTokens != 0 || ch2.CompletionTokens != 5_000 || ch2.GrossCredits != h2.BoundCredits {
			t.Fatalf("clamp got %+v, want (%d,0,%d) gross=%d", ch2, h2.MaxPromptTokens, h2.MaxOutputTokens, h2.BoundCredits)
		}
	})

	t.Run("disconnect_after_dispatch_prompt_only", func(t *testing.T) {
		store := openTestBillingStore(t)
		seedPrepaidAccount(t, store, "acct-pdisc-ad", 10_000_000)
		h := admitPrepaid(t, store, "acct-pdisc-ad", "r-disc-ad", 10_000, 5_000, 1_000_000, 100_000, 2_000_000)
		ch, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: h.HoldID, PromptTokens: 1_234, CachedPromptTokens: 500, CompletionTokens: 0,
			UseBound: true, UseBoundObserved: true, SettleReason: "client_disconnect_after_dispatch", Now: now.Add(time.Second),
		})
		if err != nil {
			t.Fatalf("CloseRoutedHold: %v", err)
		}
		if ch.PromptTokens != 1_234 || ch.CachedPromptTokens != 0 || ch.CompletionTokens != 0 || ch.GrossCredits != 1_234 {
			t.Fatalf("got %+v, want (1234,0,0) gross=1234", ch)
		}
	})

	t.Run("cache_write_surcharge_preserved_on_observed_disconnect", func(t *testing.T) {
		store := openTestBillingStore(t)
		seedPrepaidAccount(t, store, "acct-pdisc-cw", 10_000_000)
		// Prompt = 1 credit/tok, cache write = 1.25x (1.25 credits/tok), completion = 2 credits/tok.
		h, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID: "acct-pdisc-cw", RequestID: "r-disc-cw", Model: "m-cw", NormalizedModel: "m-cw",
			Funding: RoutedFundingPrepaid, MaxPromptTokens: 10_000, MaxOutputTokens: 5_000,
			PromptRatePerMtok: 1_000_000, PromptCacheHitRatePerMtok: 100_000, CompletionRateMtok: 2_000_000,
			GlobalMultiplierPPM: 1_000_000, PromptCacheWritePPM: 1_250_000, Now: now,
		})
		if err != nil {
			t.Fatalf("AdmitRoutedHold cache_write: %v", err)
		}
		ch, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: h.HoldID, PromptTokens: 1_000, CachedPromptTokens: 800, CompletionTokens: 10,
			UseBound: true, UseBoundObserved: true, SettleReason: "client_disconnect_after_dispatch", Now: now.Add(time.Second),
		})
		if err != nil {
			t.Fatalf("CloseRoutedHold cache_write: %v", err)
		}
		// All 1000 prompt tokens billed at 1.25x = 1250 + 10*2 = 1270.
		if ch.CacheWritePromptTokens != 1_000 || ch.PromptCacheWriteRatePerMtok != 1_250_000 || ch.CachedPromptTokens != 0 || ch.GrossCredits != 1_270 {
			t.Fatalf("cache_write disconnect got %+v, want writeTok=1000 writeRate=1250000 cached=0 gross=1270", ch)
		}
	})

	t.Run("one_sided_hold_post_clamp_fail_closed", func(t *testing.T) {
		store := openTestBillingStore(t)
		seedPrepaidAccount(t, store, "acct-pdisc-os", 10_000_000)
		// Output-only hold: MaxPromptTokens=0, MaxOutputTokens=5000.
		h, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID: "acct-pdisc-os", RequestID: "r-disc-os", Model: "m-disc", NormalizedModel: "m-disc",
			Funding: RoutedFundingPrepaid, MaxPromptTokens: 0, MaxOutputTokens: 5_000,
			PromptRatePerMtok: 1_000_000, CompletionRateMtok: 2_000_000, GlobalMultiplierPPM: 1_000_000, Now: now,
		})
		if err != nil {
			t.Fatalf("AdmitRoutedHold output-only: %v", err)
		}
		ch, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: h.HoldID, PromptTokens: 100, CompletionTokens: 0,
			UseBound: true, UseBoundObserved: true, SettleReason: "client_disconnect_without_usage", Now: now.Add(time.Second),
		})
		if err != nil {
			t.Fatalf("CloseRoutedHold output-only: %v", err)
		}
		// Clamped prompt=0, comp=0 -> must fail closed to full bound.
		if ch.CompletionTokens != 5_000 || ch.GrossCredits != h.BoundCredits {
			t.Fatalf("output-only disconnect got %+v, want full bound gross=%d", ch, h.BoundCredits)
		}
	})

	t.Run("fail_closed_guards_and_non_disconnect_reasons", func(t *testing.T) {
		store := openTestBillingStore(t)
		seedPrepaidAccount(t, store, "acct-pdisc-fc", 10_000_000)

		cases := []struct {
			name     string
			reason   string
			observed bool
			p, c     int64
		}{
			{"zero_zero_observed", "client_disconnect_without_usage", true, 0, 0},
			{"zero_prompt_pos_comp", "client_disconnect_without_usage", true, 0, 5},
			{"neg_prompt_pos_comp", "client_disconnect_without_usage", true, -5, 5},
			{"pos_prompt_neg_comp", "client_disconnect_without_usage", true, 100, -1},
			{"negative_observed", "client_disconnect_after_dispatch", true, -5, -1},
			{"older_gateway_unobserved", "client_disconnect_without_usage", false, 100, 10},
			{"older_gateway_after_dispatch", "client_disconnect_after_dispatch", false, 100, 0},
			{"completed_without_usage", "completed_without_usage", true, 100, 10},
			{"crash_recovery", "crash_recovery", true, 100, 10},
			{"stale_hold_reaped", "stale_hold_reaped", true, 100, 10},
			{"stream_byte_cap_exceeded", "stream_byte_cap_exceeded", true, 100, 10},
			{"response_byte_cap_exceeded", "response_byte_cap_exceeded", true, 100, 10},
			{"stream_output_exceeded", "stream_output_exceeded", true, 100, 10},
		}
		for _, tc := range cases {
			h := admitPrepaid(t, store, "acct-pdisc-fc", "r-"+tc.name, 10_000, 5_000, 1_000_000, 100_000, 2_000_000)
			ch, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
				HoldID: h.HoldID, PromptTokens: tc.p, CompletionTokens: tc.c,
				UseBound: true, UseBoundObserved: tc.observed, SettleReason: tc.reason, Now: now.Add(time.Second),
			})
			if err != nil {
				t.Fatalf("%s: CloseRoutedHold: %v", tc.name, err)
			}
			if ch.PromptTokens != 10_000 || ch.CachedPromptTokens != 0 || ch.CompletionTokens != 5_000 || ch.GrossCredits != h.BoundCredits {
				t.Fatalf("%s: got %+v, want full bound (%d,0,%d) gross=%d", tc.name, ch, h.MaxPromptTokens, h.MaxOutputTokens, h.BoundCredits)
			}
		}
	})

	t.Run("long_context_prefill_tier_applies", func(t *testing.T) {
		store := openTestBillingStore(t)
		store.SetLongContextPrefillTiers([]config.LongContextPrefillTier{
			{MinPromptTokens: 100_000, PromptMultiplierPPM: 2_000_000},
		})
		seedPrepaidAccount(t, store, "acct-pdisc-lc", 10_000_000)
		h := admitPrepaid(t, store, "acct-pdisc-lc", "r-disc-lc", 200_000, 10_000, 1_000_000, 100_000, 2_000_000)
		// Prompt = 120_000 >= 100_000 -> 2x prompt rate (2_000_000/mtok).
		// Expected = 120_000*2 + 100*2 = 240_200 (< bound 420_000).
		ch, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: h.HoldID, PromptTokens: 120_000, CachedPromptTokens: 50_000, CompletionTokens: 100,
			UseBound: true, UseBoundObserved: true, SettleReason: "client_disconnect_without_usage", Now: now.Add(time.Second),
		})
		if err != nil {
			t.Fatalf("CloseRoutedHold: %v", err)
		}
		if ch.PromptRatePerMtok != 2_000_000 || ch.CachedPromptTokens != 0 || ch.GrossCredits != 240_200 {
			t.Fatalf("got %+v, want promptRate=2000000 cached=0 gross=240200", ch)
		}
	})

	t.Run("video_hold_preserves_video_bound", func(t *testing.T) {
		store := openTestBillingStore(t)
		seedPrepaidAccount(t, store, "acct-pdisc-vid", 10_000_000)
		h, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID: "acct-pdisc-vid", RequestID: "r-disc-vid", Model: "m-vid", NormalizedModel: "m-vid",
			Funding: RoutedFundingPrepaid, Day: "2026-12-29",
			MaxPromptTokens: 10_000, MaxOutputTokens: 5_000,
			PromptRatePerMtok: 1_000_000, PromptCacheHitRatePerMtok: 100_000, CompletionRateMtok: 2_000_000,
			GlobalMultiplierPPM: 1_000_000,
			VideoPricingMode:    "per_second", VideoMaxUnits: 10, VideoUnitRate: 500, VideoRateCardSHA256: "abc",
			VideoVisualIncludedInPrompt: true, Now: now,
		})
		if err != nil {
			t.Fatalf("AdmitRoutedHold video: %v", err)
		}
		ch, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: h.HoldID, PromptTokens: 1_000, CompletionTokens: 100,
			VideoInput: &VideoInputUsage{DurationSeconds: 2, VisualTokens: 800},
			UseBound:   true, UseBoundObserved: true, SettleReason: "client_disconnect_without_usage", Now: now.Add(time.Second),
		})
		if err != nil {
			t.Fatalf("CloseRoutedHold video: %v", err)
		}
		// Video units/credits stay frozen at bound (10 units, 5000 credits); visualDeducted = 0.
		// Text = 1000*1 + 100*2 = 1200; total = 6200.
		if ch.VideoBilledUnits != 10 || ch.VideoCredits != 5_000 || ch.VideoVisualTokensDeducted != 0 || ch.GrossCredits != 6_200 {
			t.Fatalf("video close got %+v, want units=10 vcred=5000 vdeduct=0 gross=6200", ch)
		}
	})

	t.Run("promo_hold_releases_unused_promo_bound", func(t *testing.T) {
		store := openTestBillingStore(t)
		seedPrepaidAccount(t, store, "acct-pdisc-promo", 10_000)
		if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
			_, err := grantPromoCreditsTx(ctx, conn, "acct-pdisc-promo", "admin_grant", 5_000, "pdisc-promo-1", "{}", now)
			return err
		}); err != nil {
			t.Fatalf("grant promo: %v", err)
		}
		h := admitPrepaid(t, store, "acct-pdisc-promo", "r-disc-promo", 10_000, 2_000, 1_000_000, 100_000, 1_000_000)
		if h.PromoBoundCredits != 5_000 {
			t.Fatalf("promo bound = %d, want 5000", h.PromoBoundCredits)
		}
		ch, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: h.HoldID, PromptTokens: 1_000, CompletionTokens: 100,
			UseBound: true, UseBoundObserved: true, SettleReason: "client_disconnect_without_usage", Now: now.Add(time.Second),
		})
		if err != nil {
			t.Fatalf("CloseRoutedHold promo: %v", err)
		}
		if ch.GrossCredits != 1_100 || ch.USDCChargeCredits != 0 {
			t.Fatalf("got %+v, want gross=1100 usdc=0", ch)
		}
		promoAvail, err := store.PromoBalanceFor(ctx, "acct-pdisc-promo")
		if err != nil {
			t.Fatalf("PromoBalanceFor: %v", err)
		}
		if promoAvail.Available() != 3_900 {
			t.Fatalf("promo remaining = %d, want 3900", promoAvail.Available())
		}
	})

	t.Run("offline_overdraft_uses_observed_gross", func(t *testing.T) {
		store := openTestBillingStore(t)
		store.SetRoutedLateAdmitEnabled(true)
		seedPrepaidAccount(t, store, "acct-pdisc-off", 500)
		h, err := store.LateAdmitRoutedHold(ctx, RoutedLateAdmission{
			RoutedHoldAdmission: RoutedHoldAdmission{
				HoldID: "rh_11111111111111111111111111111111", AccountID: "acct-pdisc-off", RequestID: "r-disc-off",
				Model: "m-disc", NormalizedModel: "m-disc", Funding: RoutedFundingAuto,
				MaxPromptTokens: 10_000, MaxOutputTokens: 10_000,
				PromptRatePerMtok: 1_000_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000,
				Now: now,
			},
			OfflineBoundCredits: 20_000,
			OfflineAdmittedAt:   now.Add(-time.Minute),
			CapCredits:          1_000_000,
		})
		if err != nil {
			t.Fatalf("LateAdmitRoutedHold: %v", err)
		}
		ch, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: h.HoldID, PromptTokens: 1_000, CompletionTokens: 100,
			UseBound: true, UseBoundObserved: true, SettleReason: "client_disconnect_without_usage", Now: now.Add(time.Second),
		})
		if err != nil {
			t.Fatalf("CloseRoutedHold offline: %v", err)
		}
		// gross=1100, available=500 -> overdraft=600 (not 19500).
		if ch.GrossCredits != 1_100 || ch.OverdraftCredits != 600 {
			t.Fatalf("offline got %+v, want gross=1100 overdraft=600", ch)
		}
	})

	t.Run("seller_attribution_clamped_to_observed_charge", func(t *testing.T) {
		store := openTestBillingStore(t)
		seedPrepaidAccount(t, store, "acct-pdisc-buyer", 10_000_000)
		h := admitPrepaid(t, store, "acct-pdisc-buyer", "r-disc-sel", 10_000, 10_000, 1_000_000, 100_000, 1_000_000)
		ch, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: h.HoldID, PromptTokens: 1_000, CompletionTokens: 0,
			UseBound: true, UseBoundObserved: true, SettleReason: "client_disconnect_after_dispatch",
			SupplierOfferID: "offer-1", SellerAccountID: "acct-pdisc-seller",
			SellerPayoutAddress: "0x2222222222222222222222222222222222222222",
			SellerEarnedCredits: 15_000, // inflated; must clamp to 95% of 1000 = 950
			Now:                 now.Add(time.Second),
		})
		if err != nil {
			t.Fatalf("CloseRoutedHold seller: %v", err)
		}
		if ch.GrossCredits != 1_000 || ch.SellerEarnedCredits != 950 {
			t.Fatalf("seller close got %+v, want gross=1000 seller=950", ch)
		}
	})

	t.Run("allowance_free_unlimited_and_completed_unchanged", func(t *testing.T) {
		store := openTestBillingStore(t)
		day := now.UTC().Format("2006-01-02")
		seedAllowanceGrant(t, store, "acct-pdisc-allow", day, 100_000)
		ha, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID: "acct-pdisc-allow", RequestID: "r-disc-allow", Model: "m-disc", NormalizedModel: "m-disc",
			Funding: RoutedFundingAllowance, Day: day, MaxPromptTokens: 10_000, MaxOutputTokens: 5_000,
			PromptRatePerMtok: 1_000_000, CompletionRateMtok: 2_000_000, GlobalMultiplierPPM: 1_000_000, Now: now,
		})
		if err != nil {
			t.Fatalf("admit allowance: %v", err)
		}
		ca, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: ha.HoldID, PromptTokens: 100, CompletionTokens: 10,
			UseBound: true, UseBoundObserved: true, SettleReason: "client_disconnect_without_usage", Now: now.Add(time.Second),
		})
		if err != nil {
			t.Fatalf("close allowance: %v", err)
		}
		if ca.PromptTokens != 10_000 || ca.CompletionTokens != 5_000 || ca.GrossCredits != ha.BoundCredits {
			t.Fatalf("allowance disconnect changed: %+v", ca)
		}

		// Free access stays zero-credit and keeps full bound tokens on UseBound.
		enableFreeAccessForTest(store, 5, 10)
		seedFreePlanAccount(t, store, "acct-pdisc-free", "starter", PlanCatalog()[0].PriceCredits, now)
		hf, err := admitFree(t, store, "acct-pdisc-free", "r-disc-free", now.Add(time.Minute))
		if err != nil {
			t.Fatalf("admit free: %v", err)
		}
		cf, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: hf.HoldID, PromptTokens: 100, CompletionTokens: 10,
			UseBound: true, UseBoundObserved: true, SettleReason: "client_disconnect_without_usage", Now: now.Add(2 * time.Minute),
		})
		if err != nil {
			t.Fatalf("close free: %v", err)
		}
		if cf.GrossCredits != 0 || cf.PromptTokens != hf.MaxPromptTokens || cf.CompletionTokens != hf.MaxOutputTokens {
			t.Fatalf("free access disconnect changed: %+v (hold %+v)", cf, hf)
		}

		// Unlimited keeps its own unlimitedUseBoundTokensForClose behavior (0,0 allowed when observed).
		cfg := slowLaneTestConfig(store)
		store.SetUnlimitedPlanConfig(cfg)
		subscribeAgentsForTest(t, store, "acct-pdisc-unl", 1, now)
		hu := admitUnlimitedUseBoundTest(t, store, "acct-pdisc-unl", "r-disc-unl", 10_000, 5_000, now)
		cu, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: hu.HoldID, PromptTokens: 0, CompletionTokens: 0,
			UseBound: true, UseBoundObserved: true, SettleReason: "client_disconnect_without_usage", Now: now.Add(time.Second),
		})
		if err != nil {
			t.Fatalf("close unlimited: %v", err)
		}
		if cu.GrossCredits != 0 || cu.PromptTokens != 0 || cu.CompletionTokens != 0 {
			t.Fatalf("unlimited disconnect changed: %+v", cu)
		}

		// Completed (UseBound: false) keeps cache discount intact.
		seedPrepaidAccount(t, store, "acct-pdisc-comp", 10_000_000)
		hc := admitPrepaid(t, store, "acct-pdisc-comp", "r-disc-comp", 10_000, 5_000, 1_000_000, 100_000, 2_000_000)
		cc, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: hc.HoldID, PromptTokens: 1_000, CachedPromptTokens: 900, CompletionTokens: 50,
			UseBound: false, SettleReason: "completed", Now: now.Add(time.Second),
		})
		if err != nil {
			t.Fatalf("close completed: %v", err)
		}
		// (1000-900)*1 + 900*0.1 + 50*2 = 100 + 90 + 100 = 290.
		if cc.CachedPromptTokens != 900 || cc.GrossCredits != 290 {
			t.Fatalf("completed close changed: %+v", cc)
		}
	})
}
