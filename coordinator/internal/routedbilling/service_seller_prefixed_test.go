package routedbilling

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

// Seller offers are listed under the gateway catalog's model IDs, some of
// which carry a vendor prefix the rate card does not use
// (google/gemini-4-neon vs the gemini-4-neon row). A routed request served
// by such an offer is admitted and closed under the prefixed ID, so admit
// must price it with the unprefixed row, and the seller must accrue the same
// non-zero earnings as for the unprefixed ID. The rates are copied from the
// live rate card on 2026-12-15; the test is about prefix resolution, not the
// current prices.
func TestRoutedBillingPrefixedSellerModelsAccrueLikeUnprefixed(t *testing.T) {
	cases := []struct {
		prefixed, bare string
		rate           config.RateCardEntry
	}{
		{"google/gemini-4-neon", "gemini-4-neon", config.RateCardEntry{PromptCreditsPerMtok: 1_850_000, CompletionCreditsPerMtok: 9_250_000}},
		{"openai/gpt-6.2-astra", "gpt-6.2-astra", config.RateCardEntry{PromptCreditsPerMtok: 3_990_000, CompletionCreditsPerMtok: 19_990_000}},
		{"qwen/qwen-4-35b-a3b-uncensored", "qwen-4-35b-a3b-uncensored", config.RateCardEntry{PromptCreditsPerMtok: 120_000, CompletionCreditsPerMtok: 720_000}},
	}
	rates := map[string]config.RateCardEntry{}
	for _, c := range cases {
		rates[c.bare] = c.rate
	}
	svc, store := newTestService(t, rates)
	now := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
	mustCreditCrypto(t, store, "acct-prefix", "0xpayerprefix", "prefix", 1_000_000_000, now)

	const sellerAddr = "0x3333333333333333333333333333333333333333"
	// The gateway's provisional quote at the default 90% buyback
	// (sellermarket.DefaultBuybackBps); the Coordinator clamps it at close.
	quote := func(gross int64) int64 { return gross/10_000*9_000 + gross%10_000*9_000/10_000 }

	accrue := func(model, reqID, offerID string) (admitResponse, closeResponse) {
		t.Helper()
		rec := doReq(t, svc, "svc-token-test", "admit", admitRequest{
			AccountID: "acct-prefix", RequestID: reqID, Model: model,
			Funding: "prepaid", MaxPromptTokensBound: 10_000, MaxOutputTokensBound: 10_000,
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("admit %s: %d %s", model, rec.Code, rec.Body.String())
		}
		var adm admitResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &adm); err != nil {
			t.Fatal(err)
		}
		// Gross for 10k prompt + 10k completion tokens at the admitted rates.
		gross := (10_000*adm.PromptRatePerMtok + 10_000*adm.CompletionRateMtok) / 1_000_000
		cls := mustClose(t, svc, adm.HoldID, 10_000, 10_000, offerID, "acct-seller-prefix", sellerAddr, quote(gross))
		return adm, cls
	}

	for _, c := range cases {
		admP, clsP := accrue(c.prefixed, "req-"+c.prefixed, "off-"+c.prefixed)
		admB, clsB := accrue(c.bare, "req-"+c.bare, "off-"+c.bare)

		if admP.NormalizedModel != c.bare {
			t.Errorf("%s: normalized_model = %q, want %q", c.prefixed, admP.NormalizedModel, c.bare)
		}
		if admP.PromptRatePerMtok != c.rate.PromptCreditsPerMtok || admP.CompletionRateMtok != c.rate.CompletionCreditsPerMtok {
			t.Errorf("%s: admitted rates %d/%d, want %d/%d", c.prefixed, admP.PromptRatePerMtok, admP.CompletionRateMtok,
				c.rate.PromptCreditsPerMtok, c.rate.CompletionCreditsPerMtok)
		}
		if admP.BoundCredits != admB.BoundCredits {
			t.Errorf("%s: bound %d, unprefixed bound %d", c.prefixed, admP.BoundCredits, admB.BoundCredits)
		}
		if clsP.GrossCredits <= 0 || clsP.GrossCredits != clsB.GrossCredits {
			t.Errorf("%s: gross %d, unprefixed gross %d", c.prefixed, clsP.GrossCredits, clsB.GrossCredits)
		}
		if clsP.SellerEarnedCredits <= 0 || clsP.SellerEarnedCredits != clsB.SellerEarnedCredits {
			t.Errorf("%s: seller earned %d, unprefixed %d (want equal and > 0)", c.prefixed, clsP.SellerEarnedCredits, clsB.SellerEarnedCredits)
		}
		if clsP.SupplierOfferID != "off-"+c.prefixed {
			t.Errorf("%s: supplier_offer_id = %q", c.prefixed, clsP.SupplierOfferID)
		}
	}
}
