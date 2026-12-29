package billing

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"
)

func TestPrepaidUpstreamFaultZeroCharge(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	admitPrepaid := func(t *testing.T, store *Store, acct, req string, maxPrompt, maxOut, pRate, cacheRate, cRate int64) RoutedHold {
		t.Helper()
		h, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID: acct, RequestID: req, Model: "m-upfault", NormalizedModel: "m-upfault",
			Funding: RoutedFundingPrepaid, MaxPromptTokens: maxPrompt, MaxOutputTokens: maxOut,
			PromptRatePerMtok: pRate, PromptCacheHitRatePerMtok: cacheRate, CompletionRateMtok: cRate,
			GlobalMultiplierPPM: 1_000_000, Now: now,
		})
		if err != nil || h.UnlimitedApplied || h.FreeAccessApplied {
			t.Fatalf("AdmitRoutedHold(%s): hold=%+v err=%v", req, h, err)
		}
		return h
	}

	reasons := []string{
		"invalid_provider_response",
		"stream_incomplete",
		"stream_truncated",
		"stream_malformed",
		"upstream_read_failed",
		"upstream_parse_failed",
		"  STREAM_INCOMPLETE  ",
		"Invalid_Provider_Response",
	}

	t.Run("all_canonical_reasons_both_observed_modes", func(t *testing.T) {
		for _, observed := range []bool{false, true} {
			for i, reason := range reasons {
				t.Run(fmt.Sprintf("obs_%t_%d_%s", observed, i, reason), func(t *testing.T) {
					store := openTestBillingStore(t)
					acct := fmt.Sprintf("acct-puf-%t-%d", observed, i)
					seedPrepaidAccount(t, store, acct, 10_000_000)

					h := admitPrepaid(t, store, acct, "r-puf", 10_000, 5_000, 1_000_000, 100_000, 2_000_000)
					ch, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
						HoldID:                 h.HoldID,
						PromptTokens:           5_000,
						CachedPromptTokens:     1_000,
						CacheWritePromptTokens: 500,
						CompletionTokens:       1_000,
						UseBound:               true,
						UseBoundObserved:       observed,
						SettleReason:           reason,
						Now:                    now.Add(time.Second),
					})
					if err != nil {
						t.Fatalf("CloseRoutedHold(%q, obs=%t): %v", reason, observed, err)
					}
					if ch.PromptTokens != 0 || ch.CachedPromptTokens != 0 || ch.CompletionTokens != 0 ||
						ch.CacheWritePromptTokens != 0 || ch.PromptCacheWriteRatePerMtok != 0 ||
						ch.VideoBilledUnits != 0 || ch.VideoCredits != 0 || ch.VideoVisualTokensDeducted != 0 ||
						ch.GrossCredits != 0 || ch.USDCChargeCredits != 0 || ch.OperatorCredits != 0 ||
						ch.SellerEarnedCredits != 0 || ch.OverdraftCredits != 0 {
						t.Fatalf("expected zeroed charge for %q (obs=%t), got %+v", reason, observed, ch)
					}

					// Repeated close must return the same zero charge idempotently.
					ch2, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
						HoldID:       h.HoldID,
						UseBound:     true,
						SettleReason: "completed_without_usage",
						Now:          now.Add(2 * time.Second),
					})
					if err != nil || ch2.ChargeID != ch.ChargeID || ch2.GrossCredits != 0 {
						t.Fatalf("idempotent close mismatch: %+v err=%v", ch2, err)
					}

					// Prepaid balance remains completely intact.
					bal, err := store.PrepaidBalanceFor(ctx, acct)
					if err != nil {
						t.Fatalf("PrepaidBalanceFor: %v", err)
					}
					if bal.Available() != 10_000_000 {
						t.Fatalf("available=%d, want 10000000", bal.Available())
					}
				})
			}
		}
	})

	t.Run("negative_tokens_and_video_cache_write_zeroed", func(t *testing.T) {
		store := openTestBillingStore(t)
		acct := "acct-puf-vid-cw"
		seedPrepaidAccount(t, store, acct, 10_000_000)

		h, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID: acct, RequestID: "r-puf-vid-cw", Model: "m-vid", NormalizedModel: "m-vid",
			Funding: RoutedFundingPrepaid, Day: "2026-12-29",
			MaxPromptTokens: 10_000, MaxOutputTokens: 5_000,
			PromptRatePerMtok: 1_000_000, PromptCacheHitRatePerMtok: 100_000, CompletionRateMtok: 2_000_000,
			GlobalMultiplierPPM: 1_000_000, PromptCacheWritePPM: 1_250_000,
			VideoPricingMode: "per_second", VideoMaxUnits: 10, VideoUnitRate: 500, VideoRateCardSHA256: "abc",
			VideoVisualIncludedInPrompt: true, Now: now,
		})
		if err != nil {
			t.Fatalf("AdmitRoutedHold video+cw: %v", err)
		}
		ch, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID:                 h.HoldID,
			PromptTokens:           -10,
			CompletionTokens:       -5,
			CacheWritePromptTokens: 100,
			VideoInput:             &VideoInputUsage{DurationSeconds: 5, VisualTokens: 800},
			UseBound:               true,
			UseBoundObserved:       false,
			SettleReason:           "  UPSTREAM_PARSE_FAILED  ",
			Now:                    now.Add(time.Second),
		})
		if err != nil {
			t.Fatalf("CloseRoutedHold video+cw: %v", err)
		}
		if ch.PromptTokens != 0 || ch.CachedPromptTokens != 0 || ch.CompletionTokens != 0 ||
			ch.CacheWritePromptTokens != 0 || ch.PromptCacheWriteRatePerMtok != 0 ||
			ch.VideoBilledUnits != 0 || ch.VideoCredits != 0 || ch.VideoVisualTokensDeducted != 0 ||
			ch.GrossCredits != 0 || ch.USDCChargeCredits != 0 {
			t.Fatalf("video+cw upstream fault got %+v, want all zeros", ch)
		}
	})

	t.Run("promo_hold_released_with_zero_charge", func(t *testing.T) {
		store := openTestBillingStore(t)
		acct := "acct-puf-promo"
		seedPrepaidAccount(t, store, acct, 10_000)
		if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
			_, err := grantPromoCreditsTx(ctx, conn, acct, "admin_grant", 5_000, "puf-promo-1", "{}", now)
			return err
		}); err != nil {
			t.Fatalf("grant promo: %v", err)
		}
		h := admitPrepaid(t, store, acct, "r-puf-promo", 10_000, 2_000, 1_000_000, 100_000, 1_000_000)
		if h.PromoBoundCredits != 5_000 {
			t.Fatalf("promo bound = %d, want 5000", h.PromoBoundCredits)
		}
		ch, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: h.HoldID, PromptTokens: 1_000, CompletionTokens: 100,
			UseBound: true, SettleReason: "stream_malformed", Now: now.Add(time.Second),
		})
		if err != nil {
			t.Fatalf("CloseRoutedHold promo: %v", err)
		}
		if ch.GrossCredits != 0 || ch.USDCChargeCredits != 0 {
			t.Fatalf("promo fault got %+v, want gross=0 usdc=0", ch)
		}
		promoAvail, err := store.PromoBalanceFor(ctx, acct)
		if err != nil {
			t.Fatalf("PromoBalanceFor: %v", err)
		}
		if promoAvail.Available() != 5_000 {
			t.Fatalf("promo remaining = %d, want 5000", promoAvail.Available())
		}
		var holdStatus string
		var chargedCredits int64
		if err := store.db.QueryRowContext(ctx, `SELECT status, charged_credits FROM promo_credit_holds WHERE account_id = ? AND request_id = 'r-puf-promo' AND source_type = 'routed'`, acct).Scan(&holdStatus, &chargedCredits); err != nil {
			t.Fatalf("read promo_credit_holds: %v", err)
		}
		if holdStatus != "charged" || chargedCredits != 0 {
			t.Fatalf("promo_credit_holds status=%q charged=%d, want charged/0", holdStatus, chargedCredits)
		}
	})

	t.Run("offline_hold_inserts_zero_overdraft", func(t *testing.T) {
		store := openTestBillingStore(t)
		store.SetRoutedLateAdmitEnabled(true)
		acct := "acct-puf-off"
		seedPrepaidAccount(t, store, acct, 100)
		h, err := store.LateAdmitRoutedHold(ctx, RoutedLateAdmission{
			RoutedHoldAdmission: RoutedHoldAdmission{
				HoldID: "rh_22222222222222222222222222222222", AccountID: acct, RequestID: "r-puf-off",
				Model: "m-upfault", NormalizedModel: "m-upfault", Funding: RoutedFundingAuto,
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
			UseBound: true, SettleReason: "upstream_read_failed", Now: now.Add(time.Second),
		})
		if err != nil {
			t.Fatalf("CloseRoutedHold offline: %v", err)
		}
		if ch.GrossCredits != 0 || ch.OverdraftCredits != 0 {
			t.Fatalf("offline fault got %+v, want gross=0 overdraft=0", ch)
		}
		var overdraftRows int
		if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM routed_overdrafts WHERE hold_id = ?`, h.HoldID).Scan(&overdraftRows); err != nil {
			t.Fatalf("count routed_overdrafts: %v", err)
		}
		if overdraftRows != 0 {
			t.Fatalf("routed_overdrafts count=%d, want 0", overdraftRows)
		}
	})

	t.Run("zero_seller_affiliate_and_headroom_accrual", func(t *testing.T) {
		store := openTestBillingStore(t)
		buyer := "acct-puf-buyer"
		referrer := "acct-puf-referrer"
		seedPrepaidAccount(t, store, buyer, 10_000_000)
		if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
			expires := now.Add(30 * 24 * time.Hour).UTC().Format(time.RFC3339Nano)
			if _, err := conn.ExecContext(ctx, `INSERT INTO affiliate_attributions (referred_account_id, referrer_account_id, referral_code, attributed_at_utc, expires_at_utc, source) VALUES (?, ?, 'TESTREF', ?, ?, 'link')`, buyer, referrer, now.UTC().Format(time.RFC3339Nano), expires); err != nil {
				return err
			}
			return nil
		}); err != nil {
			t.Fatalf("seed affiliate attribution: %v", err)
		}

		var headroomBefore int64
		if err := store.db.QueryRowContext(ctx, `SELECT remaining_credits FROM prepaid_crypto_headroom WHERE account_id = ?`, buyer).Scan(&headroomBefore); err != nil && err != sql.ErrNoRows {
			t.Fatalf("read headroom before: %v", err)
		}

		// Seller-served upstream fault: seller_earned_credits clamps to 0.
		hs := admitPrepaid(t, store, buyer, "r-puf-seller", 10_000, 10_000, 1_000_000, 100_000, 1_000_000)
		chs, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: hs.HoldID, PromptTokens: 5_000, CompletionTokens: 1_000,
			UseBound: true, SettleReason: "invalid_provider_response",
			SupplierOfferID:     "offer-puf-1",
			SellerAccountID:     "acct-puf-seller",
			SellerPayoutAddress: "0x2222222222222222222222222222222222222222",
			SellerEarnedCredits: 15_000,
			Now:                 now.Add(time.Second),
		})
		if err != nil {
			t.Fatalf("CloseRoutedHold seller: %v", err)
		}
		if chs.GrossCredits != 0 || chs.SellerEarnedCredits != 0 || chs.USDCChargeCredits != 0 {
			t.Fatalf("seller fault got %+v, want all zeros", chs)
		}
		var supEarned, supUSDC, supEligible int64
		if err := store.db.QueryRowContext(ctx, `SELECT seller_earned_credits, usdc_charge_credits, eligible_usdc_credits FROM routed_charge_suppliers WHERE hold_id = ?`, hs.HoldID).Scan(&supEarned, &supUSDC, &supEligible); err != nil {
			t.Fatalf("read routed_charge_suppliers: %v", err)
		}
		if supEarned != 0 || supUSDC != 0 || supEligible != 0 {
			t.Fatalf("routed_charge_suppliers got (%d,%d,%d), want (0,0,0)", supEarned, supUSDC, supEligible)
		}

		// Non-seller-served upstream fault: zero affiliate accrual and zero headroom debit.
		ha := admitPrepaid(t, store, buyer, "r-puf-aff", 10_000, 10_000, 1_000_000, 100_000, 1_000_000)
		cha, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: ha.HoldID, PromptTokens: 5_000, CompletionTokens: 1_000,
			UseBound: true, SettleReason: "stream_truncated",
			Now: now.Add(2 * time.Second),
		})
		if err != nil {
			t.Fatalf("CloseRoutedHold aff: %v", err)
		}
		if cha.GrossCredits != 0 || cha.USDCChargeCredits != 0 {
			t.Fatalf("aff fault got %+v, want zeros", cha)
		}
		var commRows int
		if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM affiliate_ledger WHERE referred_account_id = ?`, buyer).Scan(&commRows); err != nil {
			t.Fatalf("count affiliate_ledger: %v", err)
		}
		if commRows != 0 {
			t.Fatalf("affiliate_ledger count=%d, want 0", commRows)
		}
		var headroomAfter int64
		if err := store.db.QueryRowContext(ctx, `SELECT remaining_credits FROM prepaid_crypto_headroom WHERE account_id = ?`, buyer).Scan(&headroomAfter); err != nil && err != sql.ErrNoRows {
			t.Fatalf("read headroom after: %v", err)
		}
		if headroomAfter != headroomBefore {
			t.Fatalf("crypto headroom changed %d -> %d", headroomBefore, headroomAfter)
		}
	})

	t.Run("measured_closes_with_error_reasons_still_bill", func(t *testing.T) {
		for _, reason := range []string{"invalid_provider_response", "stream_error_with_usage", "stream_truncated_with_usage"} {
			t.Run(reason, func(t *testing.T) {
				store := openTestBillingStore(t)
				acct := "acct-puf-meas-" + reason
				seedPrepaidAccount(t, store, acct, 10_000_000)
				h := admitPrepaid(t, store, acct, "r-meas-"+reason, 10_000, 5_000, 1_000_000, 100_000, 2_000_000)
				ch, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
					HoldID:             h.HoldID,
					PromptTokens:       1_000,
					CachedPromptTokens: 400,
					CompletionTokens:   100,
					UseBound:           false,
					SettleReason:       reason,
					Now:                now.Add(time.Second),
				})
				if err != nil {
					t.Fatalf("CloseRoutedHold measured %q: %v", reason, err)
				}
				// (1000-400)*1 + 400*0.1 + 100*2 = 600 + 40 + 200 = 840.
				if ch.GrossCredits != 840 || ch.PromptTokens != 1_000 || ch.CachedPromptTokens != 400 || ch.CompletionTokens != 100 {
					t.Fatalf("measured %q got %+v, want gross=840 (1000,400,100)", reason, ch)
				}
			})
		}
	})

	t.Run("allowance_free_access_and_unlimited_unchanged", func(t *testing.T) {
		store := openTestBillingStore(t)
		day := now.UTC().Format("2006-01-02")
		seedAllowanceGrant(t, store, "acct-puf-allow", day, 100_000)
		ha, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID: "acct-puf-allow", RequestID: "r-puf-allow", Model: "m-upfault", NormalizedModel: "m-upfault",
			Funding: RoutedFundingAllowance, Day: day, MaxPromptTokens: 10_000, MaxOutputTokens: 5_000,
			PromptRatePerMtok: 1_000_000, CompletionRateMtok: 2_000_000, GlobalMultiplierPPM: 1_000_000, Now: now,
		})
		if err != nil {
			t.Fatalf("admit allowance: %v", err)
		}
		ca, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: ha.HoldID, PromptTokens: 100, CompletionTokens: 10,
			UseBound: true, SettleReason: "stream_incomplete", Now: now.Add(time.Second),
		})
		if err != nil {
			t.Fatalf("close allowance: %v", err)
		}
		if ca.PromptTokens != 10_000 || ca.CompletionTokens != 5_000 || ca.GrossCredits != ha.BoundCredits {
			t.Fatalf("allowance upstream fault changed: %+v", ca)
		}

		// Free access stays zero-credit and keeps full bound tokens on UseBound.
		enableFreeAccessForTest(store, 5, 10)
		seedFreePlanAccount(t, store, "acct-puf-free", "starter", PlanCatalog()[0].PriceCredits, now)
		hf, err := admitFree(t, store, "acct-puf-free", "r-puf-free", now.Add(time.Minute))
		if err != nil {
			t.Fatalf("admit free: %v", err)
		}
		cf, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: hf.HoldID, PromptTokens: 100, CompletionTokens: 10,
			UseBound: true, SettleReason: "stream_incomplete", Now: now.Add(2 * time.Minute),
		})
		if err != nil {
			t.Fatalf("close free: %v", err)
		}
		if cf.GrossCredits != 0 || cf.PromptTokens != hf.MaxPromptTokens || cf.CompletionTokens != hf.MaxOutputTokens {
			t.Fatalf("free access upstream fault changed: %+v (hold %+v)", cf, hf)
		}

		// Unlimited keeps zero tokens and zero credits on upstream fault.
		cfg := slowLaneTestConfig(store)
		store.SetUnlimitedPlanConfig(cfg)
		subscribeAgentsForTest(t, store, "acct-puf-unl", 1, now)
		hu := admitUnlimitedUseBoundTest(t, store, "acct-puf-unl", "r-puf-unl", 10_000, 5_000, now)
		cu, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: hu.HoldID, PromptTokens: 100, CompletionTokens: 10,
			UseBound: true, SettleReason: "stream_incomplete", Now: now.Add(time.Second),
		})
		if err != nil {
			t.Fatalf("close unlimited: %v", err)
		}
		if cu.GrossCredits != 0 || cu.PromptTokens != 0 || cu.CompletionTokens != 0 {
			t.Fatalf("unlimited upstream fault changed: %+v", cu)
		}
	})
}
