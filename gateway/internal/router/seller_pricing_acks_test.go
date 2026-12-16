package router

import (
	"net/http"
	"strings"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/sellermarket"
)

// SPEC-056: discount pricing bounds (30-95%) and the 30% fee floor are published.
func TestSellerProvidersPublishesDiscountBoundsAndTerms(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	check := func(minMult, maxDiscount float64) {
		t.Helper()
		status, out := e.do(t, http.MethodGet, "/v1/seller/providers", "", nil)
		if status != http.StatusOK {
			t.Fatalf("providers: %d %v", status, out)
		}
		want := map[string]any{
			"min_multiplier": minMult, "max_multiplier": 0.7, "buyback_factor": 0.7,
			"min_discount_percent": float64(30), "max_discount_percent": maxDiscount, "default_discount_percent": float64(50),
			"marketplace_fee_bps": float64(3000), "seller_terms_version": sellermarket.SellerTermsVersion,
		}
		for k, v := range want {
			if out[k] != v {
				t.Fatalf("%s = %v, want %v", k, out[k], v)
			}
		}
	}
	// Unset, the cap is the safe 50% until seller_marketplace.max_discount_percent is raised.
	check(0.5, 50)
	e.sm.MaxDiscountPercent = 95
	check(0.05, 95)
	e.sm.MaxDiscountPercent = 96 // out of range falls back to the safe cap
	check(0.5, 50)
	// The advertised pre-fill never exceeds the cap.
	e.sm.MaxDiscountPercent = 40
	if _, out := e.do(t, http.MethodGet, "/v1/seller/providers", "", nil); out["default_discount_percent"] != float64(40) || out["max_discount_percent"] != float64(40) {
		t.Fatalf("default above a 40%% cap: %v", out)
	}
}

// SPEC-056 v0.4.11: discounts deeper than 50% are refused until
// seller_marketplace.max_discount_percent allows them, because an older
// colour pays shares under 50% at its 90% buyback share.
func TestSellerDiscountCapDefaultsToFifty(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	e.pickProvider(t)
	e.bindConsoleWallet(t)
	body := func(extra map[string]any) map[string]any {
		m := map[string]any{"provider_id": e.provider, "api_key": sellerAPIKey, "model": e.model, "ack_provider_terms": true, "ack_persists_state": true}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	probes := e.probes.Load()
	for _, extra := range []map[string]any{
		{"discount_percent": 51},
		{"pricing_mode": "cost_multiplier", "cost_multiplier": 0.49},
	} {
		if status, out := e.do(t, http.MethodPost, "/v1/seller/offers", e.console, body(extra)); status != http.StatusBadRequest || errCode(out) != "invalid_pricing" {
			t.Fatalf("%v under the default cap: %d %v", extra, status, out)
		}
	}
	if e.probes.Load() != probes {
		t.Fatal("a refused price spent a provider probe")
	}
	status, out := e.do(t, http.MethodPost, "/v1/seller/offers", e.console, body(map[string]any{"discount_percent": 50}))
	if status != http.StatusCreated || out["cost_multiplier_bps"] != float64(5000) {
		t.Fatalf("50%% under the default cap: %d %v", status, out)
	}
	id := out["id"].(string)
	if status, out := e.do(t, http.MethodPatch, "/v1/seller/offers/"+id, e.console, map[string]any{"discount_percent": 60}); status != http.StatusBadRequest || errCode(out) != "invalid_pricing" {
		t.Fatalf("patch 60%% under the default cap: %d %v", status, out)
	}
	// The legacy cost_multiplier PATCH has the same floor as discount_percent.
	if status, out := e.do(t, http.MethodPatch, "/v1/seller/offers/"+id, e.console, map[string]any{"pricing_mode": "cost_multiplier", "cost_multiplier": 0.49}); status != http.StatusBadRequest || errCode(out) != "invalid_pricing" {
		t.Fatalf("patch cost_multiplier 0.49 under the default cap: %d %v", status, out)
	}
	if status, out := e.do(t, http.MethodPatch, "/v1/seller/offers/"+id, e.console, map[string]any{"pricing_mode": "cost_multiplier", "cost_multiplier": 0.6}); status != http.StatusOK || out["cost_multiplier_bps"] != float64(6000) || out["discount_percent"] != float64(40) {
		t.Fatalf("patch cost_multiplier 0.6: %d %v", status, out)
	}
	// discount_percent: null is the same as leaving it out: the price is kept.
	if status, out := e.do(t, http.MethodPatch, "/v1/seller/offers/"+id, e.console, map[string]any{"discount_percent": nil, "rpm_cap": 5}); status != http.StatusOK || out["cost_multiplier_bps"] != float64(6000) {
		t.Fatalf("patch discount_percent null: %d %v", status, out)
	}
	// Buyback mode is retired on both PATCH and create.
	for _, buybackPatch := range []map[string]any{
		{"pricing_mode": "buyback"},
		{"pricing_mode": "buyback", "cost_multiplier": 0.6},
	} {
		if status, out := e.do(t, http.MethodPatch, "/v1/seller/offers/"+id, e.console, buybackPatch); status != http.StatusBadRequest || errCode(out) != "invalid_pricing" {
			t.Fatalf("patch %v must be rejected as invalid_pricing: %d %v", buybackPatch, status, out)
		}
	}
	e.sm.MaxDiscountPercent = 95
	if status, out := e.do(t, http.MethodPatch, "/v1/seller/offers/"+id, e.console, map[string]any{"discount_percent": 95}); status != http.StatusOK || out["cost_multiplier_bps"] != float64(500) {
		t.Fatalf("patch 95%% with the cap raised: %d %v", status, out)
	}
	// Lowering the cap again never touches stored prices; a non-price edit still works.
	e.sm.MaxDiscountPercent = 0
	if status, out := e.do(t, http.MethodPatch, "/v1/seller/offers/"+id, e.console, map[string]any{"status": "inactive"}); status != http.StatusOK || out["cost_multiplier_bps"] != float64(500) {
		t.Fatalf("pause after the cap is lowered: %d %v", status, out)
	}
}

// Bulk model_discounts price each named model separately.
func TestSellerBulkModelDiscountsPriceEachModel(t *testing.T) {
	const second = "deepseek/deepseek-v4.1-flash-uncensored-pricing-test"
	e := newSellerAPIEnvConfig(t, true, "777", func(c *config.Config) {
		m := c.RouterBackend.Models[0]
		m.ID, m.UpstreamID = second, second
		c.RouterBackend.Models = append(c.RouterBackend.Models, m)
	})
	e.sm.MaxDiscountPercent = 80
	_, out := e.do(t, http.MethodGet, "/v1/seller/providers", "", nil)
	var models []string
	for _, p := range out["providers"].([]any) {
		pm := p.(map[string]any)
		list, _ := pm["supported_models"].([]any)
		if pm["live_routing_supported"] != true || pm["requires_region"] == true {
			continue
		}
		for _, m := range list {
			id := m.(map[string]any)["model_id"].(string)
			if strings.HasPrefix(id, "deepseek/deepseek-v4.1-flash-uncensored") {
				models = append(models, id)
			}
		}
		if len(models) == 2 {
			e.provider = pm["id"].(string)
			break
		}
		models = nil
	}
	if len(models) != 2 {
		t.Fatalf("test catalog must offer both models through one provider: %v", out)
	}
	e.bindConsoleWallet(t)
	status, out := e.do(t, http.MethodPost, "/v1/seller/offers/bulk", e.console, map[string]any{
		"provider_id": e.provider, "api_key": sellerAPIKey, "models": models,
		"discount_percent": 30, "model_discounts": map[string]any{"  " + strings.ToUpper(models[1]) + " ": 75},
		"ack_provider_terms": true, "ack_persists_state": true,
	})
	offers, _ := out["offers"].([]any)
	if status != http.StatusCreated || len(offers) != 2 {
		t.Fatalf("bulk create: %d %v", status, out)
	}
	want := map[string]float64{strings.ToLower(models[0]): 7000, strings.ToLower(models[1]): 2500}
	for _, o := range offers {
		m := o.(map[string]any)
		if got := m["cost_multiplier_bps"]; got != want[strings.ToLower(m["model"].(string))] {
			t.Fatalf("%s: bps %v, want %v", m["model"], got, want[strings.ToLower(m["model"].(string))])
		}
	}
}

// SPEC-056 v0.4.11: both acknowledgements are required on single and bulk create,
// before any provider probe is spent.
func TestSellerCreateOfferRequiresResaleAcks(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	e.pickProvider(t)
	e.bindConsoleWallet(t)
	probes := e.probes.Load()
	for _, path := range []string{"/v1/seller/offers", "/v1/seller/offers/bulk"} {
		for _, acks := range []map[string]any{
			{},
			{"ack_provider_terms": true},
			{"ack_persists_state": true},
			{"ack_provider_terms": true, "ack_persists_state": false},
		} {
			body := map[string]any{"provider_id": e.provider, "api_key": sellerAPIKey, "model": e.model, "models": []string{e.model}, "discount_percent": 50}
			if path == "/v1/seller/offers" {
				delete(body, "models")
			} else {
				delete(body, "model")
			}
			for k, v := range acks {
				body[k] = v
			}
			status, out := e.do(t, http.MethodPost, path, e.console, body)
			if status != http.StatusBadRequest || errCode(out) != "seller_terms_ack_required" {
				t.Fatalf("%s with acks %v: %d %v", path, acks, status, out)
			}
		}
	}
	if e.probes.Load() != probes {
		t.Fatal("a create refused for missing acks spent a provider probe")
	}
}

// SPEC-056 v0.4.11: discount_percent maps to cost_multiplier_bps = (100 - d) * 100, a
// bulk model_discounts entry (matched case-insensitively) overrides the
// default, and the offer view carries discount_percent and the
// server-stamped acknowledgements.
func TestSellerBulkDiscountPercentPerModelAndAckStamp(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	e.sm.MaxDiscountPercent = 80
	e.pickProvider(t)
	e.bindConsoleWallet(t)
	create := func(body map[string]any) map[string]any {
		t.Helper()
		body["provider_id"], body["api_key"], body["models"] = e.provider, sellerAPIKey, []string{e.model}
		body["ack_provider_terms"], body["ack_persists_state"] = true, true
		status, out := e.do(t, http.MethodPost, "/v1/seller/offers/bulk", e.console, body)
		offers, _ := out["offers"].([]any)
		if status != http.StatusCreated || len(offers) != 1 {
			t.Fatalf("bulk create %v: %d %v", body, status, out)
		}
		return offers[0].(map[string]any)
	}
	check := func(o map[string]any, bps, pct, mult float64) {
		t.Helper()
		if o["pricing_mode"] != "cost_multiplier" || o["cost_multiplier_bps"] != bps || o["discount_percent"] != pct || o["cost_multiplier"] != mult {
			t.Fatalf("want bps %v discount %v multiplier %v, got %v", bps, pct, mult, o)
		}
		if o["terms_version"] != sellermarket.SellerTermsVersion || o["ack_provider_terms_at"] == nil || o["ack_persists_state_at"] == nil {
			t.Fatalf("acknowledgements not stamped: %v", o)
		}
	}

	// The per-model override beats the key default.
	o := create(map[string]any{"discount_percent": 50, "model_discounts": map[string]int{strings.ToUpper(e.model): 80}})
	check(o, 2000, 80, 0.2)
	stored, err := e.sm.Store.ListOffersByAccount(t.Context(), "acct_seller_console")
	if err != nil || len(stored) != 1 {
		t.Fatalf("stored offers: %v %v", stored, err)
	}
	if s := stored[0]; s.TermsVersion != sellermarket.SellerTermsVersion || s.AckProviderTermsAt.IsZero() || !s.AckProviderTermsAt.Equal(s.AckPersistsStateAt) {
		t.Fatalf("stored acknowledgements: %+v", s)
	}
	// An 80% discount pays the seller 20% of the buyer charge.
	if got := stored[0].SellerEarnedCredits(10_000); got != 2_000 {
		t.Fatalf("80%% discount earns %d of 10000", got)
	}
	if status, out := e.do(t, http.MethodDelete, "/v1/seller/offers/"+o["id"].(string), e.console, nil); status != http.StatusOK {
		t.Fatalf("delete: %d %v", status, out)
	}

	// Without an override the key default applies.
	o = create(map[string]any{"discount_percent": 30})
	check(o, 7000, 30, 0.7)
	id := o["id"].(string)

	e.sm.MaxDiscountPercent = 95
	status, out := e.do(t, http.MethodPatch, "/v1/seller/offers/"+id, e.console, map[string]any{"discount_percent": 95})
	if status != http.StatusOK || out["cost_multiplier_bps"] != float64(500) || out["discount_percent"] != float64(95) {
		t.Fatalf("patch discount_percent 95: %d %v", status, out)
	}
	if out["terms_version"] != sellermarket.SellerTermsVersion {
		t.Fatalf("patch dropped the acknowledgements: %v", out)
	}
	for _, bad := range []map[string]any{
		{"discount_percent": 29},
		{"discount_percent": 96},
		{"discount_percent": 50, "pricing_mode": "cost_multiplier"},
		{"discount_percent": 50, "cost_multiplier": 0.5},
		{"pricing_mode": "buyback"},
	} {
		if status, out := e.do(t, http.MethodPatch, "/v1/seller/offers/"+id, e.console, bad); status != http.StatusBadRequest || errCode(out) != "invalid_pricing" {
			t.Fatalf("patch %v: %d %v", bad, status, out)
		}
	}
	for _, frac := range []any{12.5, 50.000001} {
		if status, out := e.do(t, http.MethodPatch, "/v1/seller/offers/"+id, e.console, map[string]any{"discount_percent": frac}); status != http.StatusBadRequest || errCode(out) != "invalid_pricing" {
			t.Fatalf("fractional discount %v must be refused as invalid_pricing: %d %v", frac, status, out)
		}
	}
	// A whole number written as a float is accepted.
	if status, out := e.do(t, http.MethodPatch, "/v1/seller/offers/"+id, e.console, map[string]any{"discount_percent": 40.0}); status != http.StatusOK || out["cost_multiplier_bps"] != float64(6000) {
		t.Fatalf("discount 40.0: %d %v", status, out)
	}
}

// Bad discount inputs are refused before any probe.
func TestSellerCreateOfferRejectsBadDiscounts(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	e.sm.MaxDiscountPercent = 95
	e.pickProvider(t)
	e.bindConsoleWallet(t)
	acked := func(m map[string]any) map[string]any {
		m["provider_id"], m["api_key"], m["ack_provider_terms"], m["ack_persists_state"] = e.provider, sellerAPIKey, true, true
		return m
	}
	probes := e.probes.Load()
	for _, c := range []struct {
		path string
		body map[string]any
	}{
		{"/v1/seller/offers", map[string]any{"model": e.model, "discount_percent": 29}},
		{"/v1/seller/offers", map[string]any{"model": e.model, "discount_percent": 96}},
		{"/v1/seller/offers", map[string]any{"model": e.model, "discount_percent": 0}},
		{"/v1/seller/offers", map[string]any{"model": e.model, "discount_percent": 33.3}},
		{"/v1/seller/offers", map[string]any{"model": e.model, "pricing_mode": "buyback"}},
		{"/v1/seller/offers", map[string]any{"model": e.model}},
		{"/v1/seller/offers/bulk", map[string]any{"models": []string{e.model}, "pricing_mode": "buyback"}},
		{"/v1/seller/offers/bulk", map[string]any{"models": []string{e.model}, "discount_percent": 50, "model_discounts": map[string]any{e.model: 60.5}}},
		{"/v1/seller/offers", map[string]any{"model": e.model, "discount_percent": 50, "pricing_mode": "buyback"}},
		{"/v1/seller/offers", map[string]any{"model": e.model, "discount_percent": 50, "cost_multiplier": 0.5}},
		{"/v1/seller/offers", map[string]any{"model": e.model, "discount_percent": 50, "model_discounts": map[string]int{e.model: 60}}},
		{"/v1/seller/offers", map[string]any{"model": e.model, "pricing_mode": "cost_multiplier", "cost_multiplier": 0.04}},
		{"/v1/seller/offers", map[string]any{"model": e.model, "pricing_mode": "cost_multiplier", "cost_multiplier": 0.71}},
		{"/v1/seller/offers/bulk", map[string]any{"models": []string{e.model}, "model_discounts": map[string]int{e.model: 60}}},
		{"/v1/seller/offers/bulk", map[string]any{"models": []string{e.model}, "discount_percent": 50, "model_discounts": map[string]int{"not-requested": 60}}},
		{"/v1/seller/offers/bulk", map[string]any{"models": []string{e.model}, "discount_percent": 50, "model_discounts": map[string]int{e.model: 96}}},
		{"/v1/seller/offers/bulk", map[string]any{"models": []string{e.model}, "discount_percent": 50, "model_discounts": map[string]int{e.model: 60, strings.ToUpper(e.model): 70}}},
	} {
		status, out := e.do(t, http.MethodPost, c.path, e.console, acked(c.body))
		if status != http.StatusBadRequest || errCode(out) != "invalid_pricing" {
			t.Fatalf("%s %v: %d %v", c.path, c.body, status, out)
		}
	}
	if e.probes.Load() != probes {
		t.Fatal("a refused pricing request spent a provider probe")
	}
	// The cost_multiplier floor at max_discount_percent 95 is 0.05 (500 bps).
	status, out := e.do(t, http.MethodPost, "/v1/seller/offers", e.console, acked(map[string]any{"model": e.model, "pricing_mode": "cost_multiplier", "cost_multiplier": 0.05}))
	if status != http.StatusCreated || out["cost_multiplier_bps"] != float64(500) || out["discount_percent"] != float64(95) {
		t.Fatalf("cost_multiplier 0.05: %d %v", status, out)
	}
}
