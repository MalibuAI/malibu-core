package sellermarket

import (
	"context"
	"testing"
	"time"
)

func TestMarketSummaryPrivacyFloorAndBucketing(t *testing.T) {
	b, s, clk := newTestBook(t)
	ctx := context.Background()

	// Empty book -> empty summary; MatchBestDiscount falls back to default.
	if got := b.MarketSummary(30, 50); len(got) != 0 {
		t.Fatalf("expected empty market summary, got %v", got)
	}
	if got := b.MatchBestDiscount("openai/gpt-6.2-astra", 30, 50, 50); got != 50 {
		t.Fatalf("MatchBestDiscount fallback = %d, want 50", got)
	}

	// 1 seller at 33% discount (cost_multiplier_bps = 6700) -> low band, bucketed to 35%.
	mustCreate(t, s, Offer{
		ID: "off_1", SellerAccountID: "acct_1", ProviderID: "openai", BaseURL: "https://api.openai.com/v1",
		RouteKind: RouteKindOpenAI, Model: "openai/gpt-6.2-astra", UpstreamModel: "gpt-6.2-astra",
		PricingMode: PricingModeCostMultiplier, CostMultiplierBps: 6700,
		EncryptedKey: "ct1", KeyFingerprint: "fp1", KeyLast4: "1111", Status: OfferStatusActive, Healthy: true,
	})
	if err := b.Reload(ctx); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	sum := b.MarketSummary(30, 50)
	m1, ok := sum["openai/gpt-6.2-astra"]
	if !ok {
		t.Fatalf("missing model in summary: %v", sum)
	}
	if m1.CompetitionBand != CompetitionBandLow || m1.BestDiscountPercent != 35 {
		t.Fatalf("1 seller: got %+v, want band=low best=35 (bucketed from 33)", m1)
	}
	// MatchBestDiscount must also return the bucketed value (no exact-price oracle).
	if got := b.MatchBestDiscount("openai/gpt-6.2-astra", 30, 50, 50); got != 35 {
		t.Fatalf("MatchBestDiscount(1 seller) = %d, want 35", got)
	}

	// 2 distinct sellers (second at 47% discount, bps = 5300) -> still low band, bucketed to 45%.
	mustCreate(t, s, Offer{
		ID: "off_2", SellerAccountID: "acct_2", ProviderID: "openai", BaseURL: "https://api.openai.com/v1",
		RouteKind: RouteKindOpenAI, Model: "openai/gpt-6.2-astra", UpstreamModel: "gpt-6.2-astra",
		PricingMode: PricingModeCostMultiplier, CostMultiplierBps: 5300,
		EncryptedKey: "ct2", KeyFingerprint: "fp2", KeyLast4: "2222", Status: OfferStatusActive, Healthy: true,
	})
	if err := b.Reload(ctx); err != nil {
		t.Fatalf("Reload 2: %v", err)
	}
	m2 := b.MarketSummary(30, 50)["openai/gpt-6.2-astra"]
	if m2.CompetitionBand != CompetitionBandLow || m2.BestDiscountPercent != 45 {
		t.Fatalf("2 sellers: got %+v, want band=low best=45 (bucketed from 47)", m2)
	}

	// 3rd distinct seller (at 30% discount, bps = 7000) -> crosses threshold (3 sellers), exact 47%.
	mustCreate(t, s, Offer{
		ID: "off_3", SellerAccountID: "acct_3", ProviderID: "openai", BaseURL: "https://api.openai.com/v1",
		RouteKind: RouteKindOpenAI, Model: "openai/gpt-6.2-astra", UpstreamModel: "gpt-6.2-astra",
		PricingMode: PricingModeCostMultiplier, CostMultiplierBps: 7000,
		EncryptedKey: "ct3", KeyFingerprint: "fp3", KeyLast4: "3333", Status: OfferStatusActive, Healthy: true,
	})
	if err := b.Reload(ctx); err != nil {
		t.Fatalf("Reload 3: %v", err)
	}
	m3 := b.MarketSummary(30, 50)["openai/gpt-6.2-astra"]
	if m3.CompetitionBand != CompetitionBandActive || m3.BestDiscountPercent != 47 {
		t.Fatalf("3 sellers: got %+v, want band=active best=47", m3)
	}

	// Clamping: when maxDiscount is 40, BestDiscountPercent and MatchBestDiscount cap at 40.
	if got := b.MarketSummary(30, 40)["openai/gpt-6.2-astra"].BestDiscountPercent; got != 40 {
		t.Fatalf("clamped summary = %d, want 40", got)
	}
	if got := b.MatchBestDiscount("openai/gpt-6.2-astra", 30, 40, 35); got != 40 {
		t.Fatalf("clamped MatchBestDiscount = %d, want 40", got)
	}

	// Ineligible offer (backed off) is excluded from market summary.
	b.RecordFailure(ctx, "off_2", 500, "upstream 500")
	mAfter := b.MarketSummary(30, 50)["openai/gpt-6.2-astra"]
	if mAfter.CompetitionBand != CompetitionBandLow || mAfter.BestDiscountPercent != 35 {
		t.Fatalf("after off_2 backoff: got %+v, want band=low best=35", mAfter)
	}
	_ = clk
}

func TestSellerDemandAndWinRateSignals(t *testing.T) {
	b, s, clk := newTestBook(t)
	ctx := context.Background()

	// 4 sellers on the same model:
	// acct_win: cheapest (40% off, bps 6000) -> wins
	// acct_price: healthy but more expensive (20% off, bps 8000) -> skipped_price
	// acct_backoff: backed off -> skipped_backoff
	// acct_cap: daily cap exhausted -> skipped_cap
	mustCreate(t, s, Offer{
		ID: "off_win", SellerAccountID: "acct_win", ProviderID: "openai", BaseURL: "https://api.openai.com/v1",
		RouteKind: RouteKindOpenAI, Model: "openai/gpt-6.2-astra", UpstreamModel: "gpt-6.2-astra",
		PricingMode: PricingModeCostMultiplier, CostMultiplierBps: 6000,
		EncryptedKey: "ct1", KeyFingerprint: "fp1", KeyLast4: "1111", Status: OfferStatusActive, Healthy: true,
	})
	mustCreate(t, s, Offer{
		ID: "off_price", SellerAccountID: "acct_price", ProviderID: "openai", BaseURL: "https://api.openai.com/v1",
		RouteKind: RouteKindOpenAI, Model: "openai/gpt-6.2-astra", UpstreamModel: "gpt-6.2-astra",
		PricingMode: PricingModeCostMultiplier, CostMultiplierBps: 7000,
		EncryptedKey: "ct2", KeyFingerprint: "fp2", KeyLast4: "2222", Status: OfferStatusActive, Healthy: true,
	})
	mustCreate(t, s, Offer{
		ID: "off_backoff", SellerAccountID: "acct_backoff", ProviderID: "openai", BaseURL: "https://api.openai.com/v1",
		RouteKind: RouteKindOpenAI, Model: "openai/gpt-6.2-astra", UpstreamModel: "gpt-6.2-astra",
		PricingMode: PricingModeCostMultiplier, CostMultiplierBps: 5000,
		EncryptedKey: "ct3", KeyFingerprint: "fp3", KeyLast4: "3333", Status: OfferStatusActive, Healthy: true,
	})
	mustCreate(t, s, Offer{
		ID: "off_cap", SellerAccountID: "acct_cap", ProviderID: "openai", BaseURL: "https://api.openai.com/v1",
		RouteKind: RouteKindOpenAI, Model: "openai/gpt-6.2-astra", UpstreamModel: "gpt-6.2-astra",
		PricingMode: PricingModeCostMultiplier, CostMultiplierBps: 5000, CapDailyCredits: 1000,
		EncryptedKey: "ct4", KeyFingerprint: "fp4", KeyLast4: "4444", Status: OfferStatusActive, Healthy: true,
	})
	if _, _, err := s.AddOfferDailySpend(ctx, "off_cap", clk.now().Format(time.DateOnly), 1000); err != nil {
		t.Fatalf("AddOfferDailySpend: %v", err)
	}
	if err := b.Reload(ctx); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	b.RecordFailure(ctx, "off_backoff", 500, "upstream 500")

	// Request 1: off_win wins (buyer is buyer_1).
	b.RecordRoutingOutcome([]string{"openai/gpt-6.2-astra"}, "buyer_1", "off_win")
	// Request 2: off_price wins (e.g. off_win was excluded because acct_win is the buyer).
	b.RecordRoutingOutcome([]string{"openai/gpt-6.2-astra"}, "acct_win", "off_price")
	// Request 3: no seller won (winnerOfferID == ""); acct_price must NOT get skipped_price.
	b.RecordRoutingOutcome([]string{"openai/gpt-6.2-astra"}, "buyer_1", "")

	// acct_win: 1 won, 0 skipped (excluded on req 2 when it was the buyer, eligible on req 3 with no winner).
	winDemand := b.SellerDemand("acct_win")
	if len(winDemand) != 1 || winDemand[0].RequestsWon != 1 || winDemand[0].SkippedPrice != 0 || winDemand[0].WinRatePct == nil || *winDemand[0].WinRatePct != 100 {
		t.Fatalf("acct_win demand = %+v, want 1 won 0 skipped 100%%", winDemand)
	}
	// acct_price: 1 won (req 2), 1 skipped_price (req 1), 0 on req 3 -> 50% win rate.
	priceDemand := b.SellerDemand("acct_price")
	if len(priceDemand) != 1 || priceDemand[0].RequestsWon != 1 || priceDemand[0].SkippedPrice != 1 || priceDemand[0].WinRatePct == nil || *priceDemand[0].WinRatePct != 50 {
		t.Fatalf("acct_price demand = %+v, want 1 won 1 skipped_price 50%%", priceDemand)
	}
	// acct_backoff: 3 skipped_backoff, 0 won -> 0% win rate.
	backoffDemand := b.SellerDemand("acct_backoff")
	if len(backoffDemand) != 1 || backoffDemand[0].SkippedBackoff != 3 || backoffDemand[0].RequestsWon != 0 || backoffDemand[0].WinRatePct == nil || *backoffDemand[0].WinRatePct != 0 {
		t.Fatalf("acct_backoff demand = %+v, want 3 skipped_backoff 0%%", backoffDemand)
	}
	// acct_cap: 3 skipped_cap, 0 won -> 0% win rate.
	capDemand := b.SellerDemand("acct_cap")
	if len(capDemand) != 1 || capDemand[0].SkippedCap != 3 || capDemand[0].RequestsWon != 0 {
		t.Fatalf("acct_cap demand = %+v, want 3 skipped_cap", capDemand)
	}
	// Unrelated seller sees empty slice (strict scoping).
	if other := b.SellerDemand("acct_other"); len(other) != 0 {
		t.Fatalf("acct_other demand = %+v, want empty", other)
	}

	// Next UTC day resets demand counters cleanly.
	clk.add(24 * time.Hour)
	if after := b.SellerDemand("acct_win"); len(after) != 0 {
		t.Fatalf("expected empty demand after UTC day rollover, got %+v", after)
	}
}
