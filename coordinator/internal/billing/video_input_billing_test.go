package billing

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

func testVideoInputRateCard() config.VideoInputRateCard {
	includedFalse := false
	return config.VideoInputRateCard{
		"google/gemini-2.5-pro": {
			PricingMode:        config.VideoInputPricingModePerSecond,
			CreditsPerSecond:   500,
			MaxDurationSeconds: 120,
		},
		"qwen3.5-27b": {
			PricingMode:     config.VideoInputPricingModePerFrame,
			CreditsPerFrame: 120,
			MaxFrames:       200,
			FramesPerSecond: 2,
		},
		"openai/gpt-5-vision": {
			PricingMode:     config.VideoInputPricingModeVisualTokens,
			CreditsPerMtok:  200_000,
			MaxVisualTokens: 2_000_000,
			TokensPerFrame:  256,
			TokensPerSecond: 512,
		},
		"anthropic/claude-vision-sep": {
			PricingMode:                  config.VideoInputPricingModeVisualTokens,
			CreditsPerMtok:               300_000,
			MaxVisualTokens:              1_000_000,
			VisualTokensIncludedInPrompt: &includedFalse,
		},
	}
}

func TestResolveVideoInputPriceAllModesAndFailClosed(t *testing.T) {
	card := testVideoInputRateCard()

	// per_second
	pSec, err := ResolveVideoInputPrice(card, "google/gemini-2.5-pro", VideoInputUsage{DurationSeconds: 15})
	if err != nil {
		t.Fatalf("per_second: %v", err)
	}
	if pSec.PricingMode != config.VideoInputPricingModePerSecond || pSec.MaxUnits != 15 || pSec.UnitRate != 500 || pSec.BoundCredits != 7500 || !pSec.VisualTokensIncludedInPrompt || len(pSec.RateCardSHA256) != 64 {
		t.Fatalf("unexpected per_second price: %+v", pSec)
	}

	// per_frame via direct frames + malibu/ prefix normalization
	pFrame, err := ResolveVideoInputPrice(card, "malibu/qwen/qwen3.5-27b", VideoInputUsage{Frames: 25})
	if err != nil {
		t.Fatalf("per_frame direct: %v", err)
	}
	if pFrame.MaxUnits != 25 || pFrame.BoundCredits != 3000 {
		t.Fatalf("unexpected per_frame direct: %+v", pFrame)
	}

	// per_frame via duration * frames_per_second
	pFrameEst, err := ResolveVideoInputPrice(card, "qwen3.5-27b", VideoInputUsage{DurationSeconds: 10})
	if err != nil {
		t.Fatalf("per_frame estimated: %v", err)
	}
	if pFrameEst.MaxUnits != 20 || pFrameEst.BoundCredits != 2400 {
		t.Fatalf("unexpected per_frame estimated: %+v", pFrameEst)
	}

	// visual_tokens direct with ceiling rounding (1 token -> 1 credit)
	pVisMin, err := ResolveVideoInputPrice(card, "openai/gpt-5-vision", VideoInputUsage{VisualTokens: 1})
	if err != nil {
		t.Fatalf("visual_tokens min: %v", err)
	}
	if pVisMin.BoundCredits != 1 {
		t.Fatalf("expected ceiling 1 credit for 1 visual token, got %d", pVisMin.BoundCredits)
	}

	// visual_tokens estimated from frames
	pVisFrames, err := ResolveVideoInputPrice(card, "openai/gpt-5-vision", VideoInputUsage{Frames: 10})
	if err != nil {
		t.Fatalf("visual_tokens from frames: %v", err)
	}
	// 10 * 256 = 2560 tokens; ceil(2560 * 200_000 / 1_000_000) = 512
	if pVisFrames.MaxUnits != 2560 || pVisFrames.BoundCredits != 512 {
		t.Fatalf("unexpected visual_tokens from frames: %+v", pVisFrames)
	}

	// visual_tokens estimated from duration
	pVisDur, err := ResolveVideoInputPrice(card, "openai/gpt-5-vision", VideoInputUsage{DurationSeconds: 5})
	if err != nil {
		t.Fatalf("visual_tokens from duration: %v", err)
	}
	// 5 * 512 = 2560 tokens -> 512 credits
	if pVisDur.MaxUnits != 2560 || pVisDur.BoundCredits != 512 {
		t.Fatalf("unexpected visual_tokens from duration: %+v", pVisDur)
	}

	// Fail-closed cases
	if _, err := ResolveVideoInputPrice(card, "unpriced/model", VideoInputUsage{DurationSeconds: 10}); !errors.Is(err, ErrVideoInputUnpriced) {
		t.Fatalf("expected ErrVideoInputUnpriced, got %v", err)
	}
	if _, err := ResolveVideoInputPrice(card, "google/gemini-2.5-pro", VideoInputUsage{DurationSeconds: 121}); !errors.Is(err, ErrVideoInputInvalid) {
		t.Fatalf("expected ErrVideoInputInvalid on over model cap, got %v", err)
	}
	if _, err := ResolveVideoInputPrice(card, "google/gemini-2.5-pro", VideoInputUsage{DurationSeconds: -1}); !errors.Is(err, ErrVideoInputInvalid) {
		t.Fatalf("expected ErrVideoInputInvalid on negative duration, got %v", err)
	}
	if _, err := ResolveVideoInputPrice(card, "google/gemini-2.5-pro", VideoInputUsage{Frames: 10}); !errors.Is(err, ErrVideoInputInvalid) {
		t.Fatalf("expected ErrVideoInputInvalid when per_second missing duration, got %v", err)
	}
	if _, err := ResolveVideoInputPrice(card, "qwen3.5-27b", VideoInputUsage{DurationSeconds: 101}); !errors.Is(err, ErrVideoInputInvalid) {
		t.Fatalf("expected ErrVideoInputInvalid when estimated frames exceed cap, got %v", err)
	}
}

func TestComputeVideoInputCreditsCeilingAndBounds(t *testing.T) {
	// Exact visual token boundaries
	c1, err := ComputeVideoInputCredits(config.VideoInputPricingModeVisualTokens, 1_000_000, 13_500)
	if err != nil || c1 != 13_500 {
		t.Fatalf("exact 1M visual tokens = (%d, %v), want (13500, nil)", c1, err)
	}
	c2, err := ComputeVideoInputCredits(config.VideoInputPricingModeVisualTokens, 1_000_001, 13_500)
	if err != nil || c2 != 13_501 {
		t.Fatalf("1M+1 visual tokens ceiling = (%d, %v), want (13501, nil)", c2, err)
	}
	cZero, err := ComputeVideoInputCredits(config.VideoInputPricingModeVisualTokens, 0, 13_500)
	if err != nil || cZero != 0 {
		t.Fatalf("0 visual tokens = (%d, %v), want (0, nil)", cZero, err)
	}
	if _, err := ComputeVideoInputCredits(config.VideoInputPricingModeVisualTokens, config.MaxVideoInputVisualTokens+1, 1); !errors.Is(err, ErrVideoInputInvalid) {
		t.Fatalf("expected ErrVideoInputInvalid above visual cap, got %v", err)
	}
	if _, err := ComputeVideoInputCredits("bogus", 1, 1); !errors.Is(err, ErrVideoInputInvalid) {
		t.Fatalf("expected ErrVideoInputInvalid for bogus mode, got %v", err)
	}
}

func TestDeductVisualTokensFromPromptZeroDoubleBilling(t *testing.T) {
	// Included in prompt: deducts visual tokens from prompt, clamps cached.
	p, c, d := DeductVisualTokensFromPrompt(2650, 100, 2600, true)
	if p != 50 || c != 50 || d != 2600 {
		t.Fatalf("included=true got (%d,%d,%d), want (50,50,2600)", p, c, d)
	}
	// Not included in prompt: leaves text prompt untouched.
	p, c, d = DeductVisualTokensFromPrompt(50, 20, 2600, false)
	if p != 50 || c != 20 || d != 0 {
		t.Fatalf("included=false got (%d,%d,%d), want (50,20,0)", p, c, d)
	}
	// Visual tokens > prompt tokens: clamps cleanly to 0 text prompt.
	p, c, d = DeductVisualTokensFromPrompt(100, 10, 500, true)
	if p != 0 || c != 0 || d != 100 {
		t.Fatalf("visual>prompt got (%d,%d,%d), want (0,0,100)", p, c, d)
	}
}

func TestRoutedBillingVideoInputZeroDoubleBillingAndConservation(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 15, 0, 0, 0, time.UTC)

	store.SetVideoInputRateCard(testVideoInputRateCard())
	seedPrepaidAccount(t, store, "acct_vid", 50_000)
	if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := grantPromoCreditsTx(ctx, conn, "acct_vid", "admin_grant", 5_000, "test-vid-promo-1", "{}", now)
		return err
	}); err != nil {
		t.Fatalf("grantPromoCreditsTx: %v", err)
	}
	budget := int64(20_000)
	if _, err := store.SetKeyBudget(ctx, "acct_vid", "key_vid_1", &budget, false, now); err != nil {
		t.Fatalf("SetKeyBudget: %v", err)
	}

	// Admit per_second video hold: 10s @ 500 = 5,000 video bound + text bound.
	// Text bound: 100,000 prompt @ 100,000/mtok = 10,000; 10,000 output @ 200,000/mtok = 2,000 -> text bound 12,000.
	// Total bound = 17,000 (5,000 promo + 12,000 USDC), fits inside 20,000 key budget.
	price, err := ResolveVideoInputPrice(store.VideoInputRateCard(), "google/gemini-2.5-pro", VideoInputUsage{DurationSeconds: 10})
	if err != nil {
		t.Fatalf("ResolveVideoInputPrice: %v", err)
	}
	hold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:                   "acct_vid",
		RequestID:                   "req-vid-sec-1",
		Model:                       "google/gemini-2.5-pro",
		NormalizedModel:             "google/gemini-2.5-pro",
		Funding:                     RoutedFundingAuto,
		Day:                         "2026-12-11",
		MaxPromptTokens:             100_000,
		MaxOutputTokens:             10_000,
		PromptRatePerMtok:           100_000,
		PromptCacheHitRatePerMtok:   25_000,
		CompletionRateMtok:          200_000,
		GlobalMultiplierPPM:         1_000_000,
		KeyID:                       "key_vid_1",
		VideoPricingMode:            price.PricingMode,
		VideoMaxUnits:               price.MaxUnits,
		VideoUnitRate:               price.UnitRate,
		VideoRateCardSHA256:         price.RateCardSHA256,
		VideoVisualIncludedInPrompt: price.VisualTokensIncludedInPrompt,
		Now:                         now,
	})
	if err != nil {
		t.Fatalf("AdmitRoutedHold: %v", err)
	}
	if hold.VideoBoundCredits != 5_000 || hold.BoundCredits != 17_000 {
		t.Fatalf("hold bounds = (video=%d, total=%d), want (5000, 17000)", hold.VideoBoundCredits, hold.BoundCredits)
	}

	// Close with 8s actual video, 50,000 prompt_tokens that INCLUDE 40,000 visual tokens, and 5,000 completion tokens.
	// Even if a caller passes VisualTokensIncludedInPrompt=false at close, the frozen hold setting (true) MUST win.
	// Deducted visual tokens = 40,000 -> billable text prompt = 10,000 @ 100,000/mtok = 1,000 credits.
	// Completion = 5,000 @ 200,000/mtok = 1,000 credits.
	// Video = 8s @ 500 = 4,000 credits.
	// Total gross = 1,000 + 1,000 + 4,000 = 6,000 credits (promo pays 5,000, USDC pays 1,000).
	overrideFalse := false
	charge, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:           hold.HoldID,
		PromptTokens:     50_000,
		CompletionTokens: 5_000,
		VideoInput: &VideoInputUsage{
			DurationSeconds:              8,
			VisualTokens:                 40_000,
			VisualTokensIncludedInPrompt: &overrideFalse,
		},
		SettleReason: "completed",
		Now:          now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("CloseRoutedHold: %v", err)
	}
	if charge.PromptTokens != 10_000 || charge.VideoVisualTokensDeducted != 40_000 || charge.VideoBilledUnits != 8 || charge.VideoCredits != 4_000 || charge.GrossCredits != 6_000 {
		t.Fatalf("unexpected charge (zero double-billing): %+v", charge)
	}
	if charge.GrossCredits > hold.BoundCredits {
		t.Fatalf("invariant violation: gross %d > bound %d", charge.GrossCredits, hold.BoundCredits)
	}

	// Idempotent close returns identical charge.
	charge2, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:       hold.HoldID,
		PromptTokens: 999,
		Now:          now.Add(2 * time.Second),
	})
	if err != nil || charge2.ChargeID != charge.ChargeID || charge2.GrossCredits != charge.GrossCredits || charge2.VideoCredits != charge.VideoCredits {
		t.Fatalf("idempotent close mismatch: %+v vs %+v err=%v", charge2, charge, err)
	}

	// Verify prepaid balance + promo conservation: promo 5,000 spent, USDC 1,000 spent, 0 held.
	bal, err := store.PrepaidBalanceFor(ctx, "acct_vid")
	if err != nil {
		t.Fatalf("PrepaidBalanceFor: %v", err)
	}
	if bal.PromoSpent != 5_000 || bal.PromoHeld != 0 || bal.SpentCredits != 1_000 || bal.HeldCredits != 0 || bal.Available() != 49_000 {
		t.Fatalf("balance conservation mismatch: %+v", bal)
	}

	// Verify per-key budget synced to settled 6,000 credits.
	budgets, err := store.KeyBudgets(ctx, "acct_vid")
	if err != nil || len(budgets) != 1 || budgets[0].SpentCredits != 6_000 {
		t.Fatalf("key budget sync mismatch: %+v err=%v", budgets, err)
	}
}

func TestRoutedBillingVideoInputVisualTokensSeparateAndReapAndNonVideoReject(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 16, 0, 0, 0, time.UTC)

	store.SetVideoInputRateCard(testVideoInputRateCard())
	seedPrepaidAccount(t, store, "acct_vid2", 100_000)

	// 1. visual_tokens with VisualTokensIncludedInPrompt=false: text prompt NOT deducted.
	price, err := ResolveVideoInputPrice(store.VideoInputRateCard(), "anthropic/claude-vision-sep", VideoInputUsage{VisualTokens: 100_000})
	if err != nil {
		t.Fatalf("ResolveVideoInputPrice: %v", err)
	}
	// 100,000 visual tokens @ 300,000/mtok = 30,000 video bound.
	hold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:                   "acct_vid2",
		RequestID:                   "req-vid-sep-1",
		Model:                       "anthropic/claude-vision-sep",
		NormalizedModel:             "anthropic/claude-vision-sep",
		Funding:                     RoutedFundingPrepaid,
		Day:                         "2026-12-11",
		MaxPromptTokens:             10_000,
		MaxOutputTokens:             10_000,
		PromptRatePerMtok:           100_000,
		CompletionRateMtok:          200_000,
		GlobalMultiplierPPM:         1_000_000,
		VideoPricingMode:            price.PricingMode,
		VideoMaxUnits:               price.MaxUnits,
		VideoUnitRate:               price.UnitRate,
		VideoRateCardSHA256:         price.RateCardSHA256,
		VideoVisualIncludedInPrompt: price.VisualTokensIncludedInPrompt,
		Now:                         now,
	})
	if err != nil {
		t.Fatalf("AdmitRoutedHold: %v", err)
	}
	if hold.VideoBoundCredits != 30_000 || hold.BoundCredits != 33_000 {
		t.Fatalf("unexpected bounds: %+v", hold)
	}
	// Close with 50,000 visual tokens (15,000 credits) + 5,000 text prompt (500) + 1,000 completion (200) = 15,700.
	charge, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:           hold.HoldID,
		PromptTokens:     5_000,
		CompletionTokens: 1_000,
		VideoInput:       &VideoInputUsage{VisualTokens: 50_000},
		Now:              now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("CloseRoutedHold: %v", err)
	}
	if charge.VideoVisualTokensDeducted != 0 || charge.PromptTokens != 5_000 || charge.VideoCredits != 15_000 || charge.GrossCredits != 15_700 {
		t.Fatalf("unexpected separate visual_tokens charge: %+v", charge)
	}

	// 2. Stale per_frame hold reaped at full bound (text + video).
	pf, err := ResolveVideoInputPrice(store.VideoInputRateCard(), "qwen3.5-27b", VideoInputUsage{Frames: 10})
	if err != nil {
		t.Fatalf("ResolveVideoInputPrice per_frame: %v", err)
	}
	staleHold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:                   "acct_vid2",
		RequestID:                   "req-vid-stale-1",
		Model:                       "qwen3.5-27b",
		NormalizedModel:             "qwen3.5-27b",
		Funding:                     RoutedFundingPrepaid,
		Day:                         "2026-12-11",
		MaxPromptTokens:             10_000,
		MaxOutputTokens:             10_000,
		PromptRatePerMtok:           100_000,
		CompletionRateMtok:          200_000,
		GlobalMultiplierPPM:         1_000_000,
		VideoPricingMode:            pf.PricingMode,
		VideoMaxUnits:               pf.MaxUnits,
		VideoUnitRate:               pf.UnitRate,
		VideoRateCardSHA256:         pf.RateCardSHA256,
		VideoVisualIncludedInPrompt: pf.VisualTokensIncludedInPrompt,
		Now:                         now.Add(-2 * time.Hour),
	})
	if err != nil {
		t.Fatalf("AdmitRoutedHold stale: %v", err)
	}
	reaped, err := store.ReapStaleRoutedHolds(ctx, time.Hour, 10, now)
	if err != nil || reaped != 1 {
		t.Fatalf("ReapStaleRoutedHolds = (%d, %v), want (1, nil)", reaped, err)
	}
	reapedCharge, found, err := store.LookupRoutedBillingCharge(ctx, "req-vid-stale-1")
	if err != nil || !found || reapedCharge.GrossCredits != staleHold.BoundCredits || reapedCharge.VideoCredits != staleHold.VideoBoundCredits || reapedCharge.VideoBilledUnits != staleHold.VideoMaxUnits {
		t.Fatalf("unexpected reaped charge: found=%v err=%v charge=%+v hold=%+v", found, err, reapedCharge, staleHold)
	}

	// 3. Non-video hold must fail closed if any non-nil video_input is supplied at close
	// (including an all-zero struct with only VisualTokensIncludedInPrompt set).
	plainHold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct_vid2",
		RequestID:           "req-plain-1",
		Model:               "qwen3.5-27b",
		NormalizedModel:     "qwen3.5-27b",
		Funding:             RoutedFundingPrepaid,
		Day:                 "2026-12-11",
		MaxPromptTokens:     1_000,
		MaxOutputTokens:     1_000,
		PromptRatePerMtok:   100_000,
		CompletionRateMtok:  200_000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now,
	})
	if err != nil {
		t.Fatalf("AdmitRoutedHold plain: %v", err)
	}
	incTrue := true
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:           plainHold.HoldID,
		PromptTokens:     100,
		CompletionTokens: 100,
		VideoInput:       &VideoInputUsage{VisualTokensIncludedInPrompt: &incTrue},
		Now:              now.Add(time.Second),
	}); !errors.Is(err, ErrRoutedInvalid) {
		t.Fatalf("expected ErrRoutedInvalid closing non-video hold with non-nil video_input, got %v", err)
	}

	// 4. Duration-only per_frame close settles against frozen estimated frames (> 0),
	// while a zero-usage pre-dispatch error close refunds 0 video credits.
	pfDur, err := ResolveVideoInputPrice(store.VideoInputRateCard(), "qwen3.5-27b", VideoInputUsage{DurationSeconds: 10})
	if err != nil {
		t.Fatalf("ResolveVideoInputPrice duration-only per_frame: %v", err)
	}
	durHold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:                   "acct_vid2",
		RequestID:                   "req-vid-dur-frame-1",
		Model:                       "qwen3.5-27b",
		NormalizedModel:             "qwen3.5-27b",
		Funding:                     RoutedFundingPrepaid,
		Day:                         "2026-12-11",
		MaxPromptTokens:             10_000,
		MaxOutputTokens:             1_000,
		PromptRatePerMtok:           100_000,
		CompletionRateMtok:          200_000,
		GlobalMultiplierPPM:         1_000_000,
		VideoPricingMode:            pfDur.PricingMode,
		VideoMaxUnits:               pfDur.MaxUnits,
		VideoUnitRate:               pfDur.UnitRate,
		VideoRateCardSHA256:         pfDur.RateCardSHA256,
		VideoVisualIncludedInPrompt: pfDur.VisualTokensIncludedInPrompt,
		Now:                         now,
	})
	if err != nil {
		t.Fatalf("AdmitRoutedHold durHold: %v", err)
	}
	durCharge, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:           durHold.HoldID,
		PromptTokens:     250,
		CompletionTokens: 50,
		VideoInput:       &VideoInputUsage{DurationSeconds: 10}, // frames omitted
		SettleReason:     "completed",
		Now:              now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("CloseRoutedHold durHold: %v", err)
	}
	// Partial text: ceil(250*100k/1M + 50*200k/1M) = 25 + 10 = 35 credits.
	// Video: 20 estimated frames * 120 = 2,400 credits. Gross = 2,435 < hold.BoundCredits (3,600).
	if durCharge.VideoBilledUnits != 20 || durCharge.VideoCredits != 2_400 || durCharge.GrossCredits != 2_435 || durCharge.GrossCredits >= durHold.BoundCredits {
		t.Fatalf("duration-only per_frame close with partial tokens mismatch: charge=%+v hold=%+v", durCharge, durHold)
	}

	refundHold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:                   "acct_vid2",
		RequestID:                   "req-vid-refund-1",
		Model:                       "qwen3.5-27b",
		NormalizedModel:             "qwen3.5-27b",
		Funding:                     RoutedFundingPrepaid,
		Day:                         "2026-12-11",
		MaxPromptTokens:             10_000,
		MaxOutputTokens:             1_000,
		PromptRatePerMtok:           100_000,
		CompletionRateMtok:          200_000,
		GlobalMultiplierPPM:         1_000_000,
		VideoPricingMode:            pfDur.PricingMode,
		VideoMaxUnits:               pfDur.MaxUnits,
		VideoUnitRate:               pfDur.UnitRate,
		VideoRateCardSHA256:         pfDur.RateCardSHA256,
		VideoVisualIncludedInPrompt: pfDur.VisualTokensIncludedInPrompt,
		Now:                         now,
	})
	if err != nil {
		t.Fatalf("AdmitRoutedHold refundHold: %v", err)
	}
	refundCharge, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:       refundHold.HoldID,
		SettleReason: "upstream_error",
		Now:          now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("CloseRoutedHold refundHold: %v", err)
	}
	if refundCharge.VideoBilledUnits != 0 || refundCharge.VideoCredits != 0 || refundCharge.GrossCredits != 0 {
		t.Fatalf("pre-dispatch error close must refund video hold in full: %+v", refundCharge)
	}
}

func TestRoutedBillingVideoInputWholesaleOverride(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 17, 0, 0, 0, time.UTC)

	store.SetVideoInputRateCard(config.VideoInputRateCard{
		"deepseek/deepseek-v4.1-flash": {
			PricingMode:        config.VideoInputPricingModePerSecond,
			CreditsPerSecond:   500,
			MaxDurationSeconds: 120,
		},
	})
	// Deposit enough for Builder subscription (19,000,000) + 500,000 working balance.
	seedPrepaidAccount(t, store, "acct_ws_vid", 19_500_000)
	if _, err := store.SubscribePlan(ctx, "acct_ws_vid", "builder", true, now); err != nil {
		t.Fatalf("SubscribePlan(builder): %v", err)
	}
	balBefore, err := store.PrepaidBalanceFor(ctx, "acct_ws_vid")
	if err != nil {
		t.Fatalf("PrepaidBalanceFor before: %v", err)
	}

	price, err := ResolveVideoInputPrice(store.VideoInputRateCard(), "deepseek/deepseek-v4.1-flash", VideoInputUsage{DurationSeconds: 10})
	if err != nil {
		t.Fatalf("ResolveVideoInputPrice: %v", err)
	}
	// List rates: 50,000 / 250,000 (text bound 300,000).
	// Builder T2 wholesale rates: 14,000 / 105,000 (text bound 119,000).
	// Video bound: 10s * 500 = 5,000 (included exactly once -> total bound 124,000).
	hold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:                   "acct_ws_vid",
		RequestID:                   "req-ws-vid-1",
		Model:                       "deepseek/deepseek-v4.1-flash",
		NormalizedModel:             "deepseek/deepseek-v4.1-flash",
		Funding:                     RoutedFundingPrepaid,
		Day:                         "2026-12-11",
		MaxPromptTokens:             1_000_000,
		MaxOutputTokens:             1_000_000,
		PromptRatePerMtok:           50_000,
		CompletionRateMtok:          250_000,
		GlobalMultiplierPPM:         1_000_000,
		VideoPricingMode:            price.PricingMode,
		VideoMaxUnits:               price.MaxUnits,
		VideoUnitRate:               price.UnitRate,
		VideoRateCardSHA256:         price.RateCardSHA256,
		VideoVisualIncludedInPrompt: price.VisualTokensIncludedInPrompt,
		Now:                         now.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("AdmitRoutedHold(wholesale+video): %v", err)
	}
	if !hold.WholesaleApplied || hold.PromptRatePerMtok != 14_000 || hold.CompletionRateMtok != 105_000 || hold.VideoBoundCredits != 5_000 || hold.BoundCredits != 124_000 {
		t.Fatalf("unexpected wholesale+video hold: %+v", hold)
	}

	// Close with 500k prompt (7,000) + 200k completion (21,000) + 6s video (3,000) = 31,000 gross.
	charge, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:           hold.HoldID,
		PromptTokens:     500_000,
		CompletionTokens: 200_000,
		VideoInput:       &VideoInputUsage{DurationSeconds: 6},
		SettleReason:     "completed",
		Now:              now.Add(2 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CloseRoutedHold(wholesale+video): %v", err)
	}
	if !charge.WholesaleApplied || charge.VideoBilledUnits != 6 || charge.VideoCredits != 3_000 || charge.GrossCredits != 31_000 || charge.GrossCredits > hold.BoundCredits {
		t.Fatalf("unexpected wholesale+video charge: %+v", charge)
	}
	balAfter, err := store.PrepaidBalanceFor(ctx, "acct_ws_vid")
	if err != nil {
		t.Fatalf("PrepaidBalanceFor after: %v", err)
	}
	if balAfter.HeldCredits != 0 || balAfter.SpentCredits-balBefore.SpentCredits != 31_000 || balBefore.Available()-balAfter.Available() != 31_000 {
		t.Fatalf("balance conservation mismatch: before=%+v after=%+v", balBefore, balAfter)
	}
}
