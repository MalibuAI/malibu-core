package router

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestStripeCheckoutAndAutoRechargeGateway(t *testing.T) {
	var mu sync.Mutex
	var upstreamCalls []string
	var lastWebhookRaw string
	var lastWebhookSig string
	budgets := map[string]any{}

	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body []byte
		if r.Body != nil {
			body, _ = io.ReadAll(r.Body)
		}
		mu.Lock()
		defer mu.Unlock()
		jsonHeader := http.Header{"Content-Type": []string{"application/json"}}
		switch r.URL.Path {
		case "/internal/prepaid/key-budgets":
			var data []map[string]any
			for k, b := range budgets {
				data = append(data, map[string]any{"key_id": k, "budget_credits": b, "spent_credits": 0})
			}
			out, _ := json.Marshal(map[string]any{"data": data})
			return responseWithBody(http.StatusOK, jsonHeader, string(out)), nil
		case "/internal/prepaid/stripe/checkout":
			upstreamCalls = append(upstreamCalls, "POST checkout")
			return responseWithBody(http.StatusCreated, jsonHeader, `{"session_id":"cs_1","checkout_url":"https://checkout.stripe.com/pay/cs_1","amount_usd":"25.000000","credits":25000000,"save_payment_method":true,"internal_secret":"drop_me"}`), nil
		case "/internal/prepaid/auto-recharge":
			upstreamCalls = append(upstreamCalls, r.Method+" auto-recharge")
			return responseWithBody(http.StatusOK, jsonHeader, `{"enabled":true,"trigger_usd":"5.000000","recharge_usd":"25.000000","monthly_cap_usd":"200.000000","has_payment_method":true,"card_brand":"visa","card_last4":"4242","internal_field":"drop_me"}`), nil
		case "/internal/prepaid/stripe/webhook":
			lastWebhookRaw = string(body)
			lastWebhookSig = r.Header.Get("Stripe-Signature")
			return responseWithBody(http.StatusOK, jsonHeader, `{"received":true,"internal_note":"drop"}`), nil
		}
		return responseWithBody(http.StatusOK, jsonHeader, `{}`), nil
	})}

	h, store, _, cfg := newRetryHarness(t, client, func(cfg *config.Config) { cfg.Retry503.Enabled = false })
	if err := store.CreateAccount(context.Background(), storage.Account{
		AccountID: "acct-stripe", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: fixedNow(),
	}); err != nil {
		t.Fatal(err)
	}
	ownerKey, _ := issueKey(t, store, cfg, "acct-stripe")
	agentKey, agent := issueKey(t, store, cfg, "acct-stripe")
	budgets[agent.KeyID] = int64(5_000_000)

	do := func(method, path, key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Owner can create checkout; internal_secret is stripped.
	rec := do(http.MethodPost, "/v1/balance/stripe/checkout", ownerKey, `{"amount_usd":25,"save_payment_method":true}`)
	if rec.Code != http.StatusCreated || strings.Contains(rec.Body.String(), "internal_secret") || !strings.Contains(rec.Body.String(), `"session_id":"cs_1"`) {
		t.Fatalf("checkout response unexpected: %d %s", rec.Code, rec.Body.String())
	}

	// Budget-locked agent key cannot create checkout (403 key_budget_locked).
	rec = do(http.MethodPost, "/v1/balance/stripe/checkout", agentKey, `{"amount_usd":25}`)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "key_budget_locked") {
		t.Fatalf("expected 403 key_budget_locked on checkout, got %d %s", rec.Code, rec.Body.String())
	}

	// Budget-locked agent key can GET auto-recharge, but cannot PATCH it.
	rec = do(http.MethodGet, "/v1/balance/auto-recharge", agentKey, "")
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "internal_field") {
		t.Fatalf("expected 200 GET auto-recharge without internal_field, got %d %s", rec.Code, rec.Body.String())
	}
	rec = do(http.MethodPatch, "/v1/balance/auto-recharge", agentKey, `{"enabled":false}`)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "key_budget_locked") {
		t.Fatalf("expected 403 key_budget_locked on PATCH auto-recharge, got %d %s", rec.Code, rec.Body.String())
	}

	// Owner can PATCH auto-recharge.
	rec = do(http.MethodPatch, "/v1/balance/auto-recharge", ownerKey, `{"enabled":true,"trigger_usd":5,"recharge_usd":25,"monthly_cap_usd":200}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 PATCH auto-recharge, got %d %s", rec.Code, rec.Body.String())
	}

	// Webhook: missing Stripe-Signature fails fast with 400.
	req := httptest.NewRequest(http.MethodPost, "/v1/webhooks/stripe", strings.NewReader(`{"id":"evt_1"}`))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_signature") {
		t.Fatalf("expected 400 invalid_signature, got %d %s", rec.Code, rec.Body.String())
	}

	// Webhook: valid signature header forwards exact raw payload bytes.
	rawBody := `{"id":"evt_raw_1","type":"payment_intent.succeeded"}`
	req = httptest.NewRequest(http.MethodPost, "/v1/webhooks/stripe", strings.NewReader(rawBody))
	req.Header.Set("Stripe-Signature", "t=1700000000,v1=deadbeef")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 webhook, got %d %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	if lastWebhookRaw != rawBody || lastWebhookSig != "t=1700000000,v1=deadbeef" {
		t.Fatalf("webhook forwarding mismatch: raw=%q sig=%q", lastWebhookRaw, lastWebhookSig)
	}
	mu.Unlock()
}
