package router

import (
	"net/http"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/sellermarket"
)

func TestSellerProvidersMarketSummaryMatchBestAndDemand(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	e.pickProvider(t)
	e.bindConsoleWallet(t)
	e.sm.MaxDiscountPercent = 95

	// Seed an active offer from another seller at 33% discount (bps 6700) -> 1 seller = low band, bucketed to 35%.
	acctB := "acct_seller_b"
	if _, err := e.sm.Ledger.BindWallet(t.Context(), acctB, "0x1111111111111111111111111111111111111111"); err != nil {
		t.Fatalf("BindWallet seed: %v", err)
	}
	ackAt := time.Now().UTC().Truncate(time.Second)
	_, err := e.sm.Store.CreateOffer(t.Context(), sellermarket.Offer{
		ID: "off_seed_b", SellerAccountID: acctB, ProviderID: e.provider, BaseURL: "https://api.openai.com/v1",
		RouteKind: sellermarket.RouteKindOpenAI, Model: e.model, UpstreamModel: e.model,
		PricingMode: sellermarket.PricingModeCostMultiplier, CostMultiplierBps: 6700,
		EncryptedKey: "ct", KeyFingerprint: "fp_seed_b", KeyLast4: "9999",
		Status: sellermarket.OfferStatusActive, Healthy: true,
		TermsVersion: sellermarket.SellerTermsVersion, AckProviderTermsAt: ackAt, AckPersistsStateAt: ackAt,
	})
	if err != nil {
		t.Fatalf("CreateOffer seed: %v", err)
	}
	if err := e.sm.Book.Reload(t.Context()); err != nil {
		t.Fatalf("Book.Reload: %v", err)
	}

	// 1. GET /v1/seller/providers exposes non-supply-disclosing market_summary.
	status, out := e.do(t, http.MethodGet, "/v1/seller/providers", "", nil)
	if status != http.StatusOK {
		t.Fatalf("providers: %d %v", status, out)
	}
	ms, ok := out["market_summary"].(map[string]any)
	if !ok {
		t.Fatalf("missing market_summary: %v", out)
	}
	entry, ok := ms[e.model].(map[string]any)
	if !ok {
		t.Fatalf("missing model %q in market_summary: %v", e.model, ms)
	}
	if entry["best_discount_percent"] != float64(35) || entry["competition_band"] != "low" {
		t.Fatalf("market_summary entry = %v, want best_discount_percent=35 competition_band=low", entry)
	}
	for _, forbidden := range []string{"seller_id", "seller_account_id", "offer_count", "seller_count", "count"} {
		if _, leaked := entry[forbidden]; leaked {
			t.Fatalf("market_summary leaked %q: %v", forbidden, entry)
		}
	}

	// 2. Mixing match_best with discount_percent is rejected with 400 invalid_pricing.
	status, out = e.do(t, http.MethodPost, "/v1/seller/offers", e.console, map[string]any{
		"provider_id": e.provider, "api_key": sellerAPIKey, "model": e.model,
		"match_best": true, "discount_percent": 20, "ack_provider_terms": true, "ack_persists_state": true,
	})
	if status != http.StatusBadRequest || errCode(out) != "invalid_pricing" {
		t.Fatalf("mixed match_best + discount_percent: got %d %v, want 400 invalid_pricing", status, out)
	}

	// Valid match_best create resolves to 35% (cost_multiplier 0.65).
	status, out = e.do(t, http.MethodPost, "/v1/seller/offers", e.console, map[string]any{
		"provider_id": e.provider, "api_key": sellerAPIKey, "model": e.model,
		"match_best": true, "ack_provider_terms": true, "ack_persists_state": true,
	})
	if status != http.StatusCreated {
		t.Fatalf("match_best create: %d %v", status, out)
	}
	if out["discount_percent"] != float64(35) || out["cost_multiplier"] != 0.65 {
		t.Fatalf("match_best offer price = %v / %v, want 35 / 0.65", out["discount_percent"], out["cost_multiplier"])
	}
	offerID, _ := out["id"].(string)

	// 3. PATCH /v1/seller/offers/{id} with match_best=true after tightening max_discount_percent to 30.
	e.sm.MaxDiscountPercent = 30
	status, out = e.do(t, http.MethodPatch, "/v1/seller/offers/"+offerID, e.console, map[string]any{"match_best": true})
	if status != http.StatusOK {
		t.Fatalf("match_best patch: %d %v", status, out)
	}
	if out["discount_percent"] != float64(30) {
		t.Fatalf("match_best patch clamped discount = %v, want 30", out["discount_percent"])
	}
	status, out = e.do(t, http.MethodPatch, "/v1/seller/offers/"+offerID, e.console, map[string]any{"match_best": true, "discount_percent": 10})
	if status != http.StatusBadRequest || errCode(out) != "invalid_pricing" {
		t.Fatalf("patch mixed match_best: %d %v, want 400 invalid_pricing", status, out)
	}

	// 4. GET /v1/seller/earnings exposes demand_by_model scoped to the authenticated seller only.
	e.sm.Book.RecordRoutingOutcome([]string{e.model}, "buyer_x", offerID)
	e.sm.Book.RecordRoutingOutcome([]string{e.model}, "buyer_x", "off_seed_b")

	status, out = e.do(t, http.MethodGet, "/v1/seller/earnings", e.console, nil)
	if status != http.StatusOK {
		t.Fatalf("earnings: %d %v", status, out)
	}
	demand, ok := out["demand_by_model"].([]any)
	if !ok || len(demand) != 1 {
		t.Fatalf("demand_by_model = %v, want 1 entry", out["demand_by_model"])
	}
	row, _ := demand[0].(map[string]any)
	if row["model"] != e.model || row["requests_won"] != float64(1) || row["skipped_price"] != float64(1) || row["win_rate_pct"] != float64(50) {
		t.Fatalf("demand row = %v, want won=1 skipped_price=1 win_rate_pct=50", row)
	}
}
