package billing

import (
	"context"
	"testing"
	"time"
)

// The gateway sends a routed request's output cap upstream and uses the same
// value as the hold's MaxOutputTokens (for an omitted max_tokens that is the
// omitted default, e.g. 16384). A close that reaches the cap is billed in
// full; only tokens past the hold bound would go unbilled, which is why the
// upstream cap must never exceed the hold bound.
func TestRoutedCloseAtOmittedDefaultBoundBillsEveryToken(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	seedPrepaidAccount(t, store, "acct-omitted", 100_000)

	admit := func(reqID string) RoutedHold {
		t.Helper()
		// 1 credit per token: bound = prompt + output.
		h, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID: "acct-omitted", RequestID: reqID,
			Model: "acme/big-out", NormalizedModel: "acme/big-out", Funding: RoutedFundingPrepaid,
			MaxPromptTokens: 1_000, MaxOutputTokens: 16_384,
			PromptRatePerMtok: 1_000_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000,
			Now: now,
		})
		if err != nil {
			t.Fatalf("AdmitRoutedHold: %v", err)
		}
		if h.MaxOutputTokens != 16_384 || h.BoundCredits != 17_384 {
			t.Fatalf("hold %+v", h)
		}
		return h
	}

	h := admit("req-at-cap")
	c, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID: h.HoldID, PromptTokens: 1_000, CompletionTokens: 16_384, SettleReason: "completed", Now: now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("CloseRoutedHold: %v", err)
	}
	if c.CompletionTokens != 16_384 || c.GrossCredits != 17_384 {
		t.Fatalf("close at the cap: completion=%d gross=%d, want 16384 / 17384", c.CompletionTokens, c.GrossCredits)
	}

	// An upstream that ran past the hold bound is clamped to it: the
	// overshoot is unbilled. The gateway prevents this by sending the hold
	// bound as the upstream cap.
	h2 := admit("req-over-cap")
	c2, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID: h2.HoldID, PromptTokens: 1_000, CompletionTokens: 20_000, SettleReason: "completed", Now: now.Add(2 * time.Second),
	})
	if err != nil {
		t.Fatalf("CloseRoutedHold over cap: %v", err)
	}
	if c2.CompletionTokens != 16_384 || c2.GrossCredits != 17_384 {
		t.Fatalf("close past the cap: completion=%d gross=%d, want clamped 16384 / 17384", c2.CompletionTokens, c2.GrossCredits)
	}
}
