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
		default:
			if strings.HasPrefix(r.URL.Path, "/internal/prepaid/key-budgets/") && r.Method == http.MethodGet {
				return responseWithBody(http.StatusNotFound, jsonHeader, `{}`), nil
			}
			return responseWithBody(http.StatusOK, jsonHeader, `{}`), nil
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

func TestStripeCheckoutPromoGuardsAndPassthrough(t *testing.T) {
	var gotIdem string
	var returnErr bool
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		jsonHeader := http.Header{"Content-Type": []string{"application/json"}}
		if strings.HasPrefix(r.URL.Path, "/internal/prepaid/key-budgets/") && r.Method == http.MethodGet {
			return responseWithBody(http.StatusNotFound, jsonHeader, `{}`), nil
		}
		if r.URL.Path == "/internal/prepaid/key-budgets" {
			return responseWithBody(http.StatusOK, jsonHeader, `{"data":[]}`), nil
		}
		gotIdem = r.Header.Get("Idempotency-Key")
		if returnErr {
			return responseWithBody(http.StatusBadRequest, jsonHeader, `{"error":{"type":"invalid_request_error","code":"promo_min_deposit_not_met","message":"Deposit below min"}}`), nil
		}
		return responseWithBody(http.StatusCreated, jsonHeader, `{"session_id":"cs_p","checkout_url":"https://checkout.stripe.com/pay/cs_p","amount_usd":"25.000000","credits":25000000,"save_payment_method":false,"promo_code":"PAYG20","pending_bonus_credits":5000000,"pending_bonus_usd":"5.000000","secret":"drop"}`), nil
	})}

	h, store, _, cfg := newRetryHarness(t, client, nil)
	verifiedKey := createAccountAndKey(t, store, cfg, "acct_sp_ok")
	if err := store.AddAccountIdentity(context.Background(), storage.AccountIdentity{
		AccountID:      "acct_sp_ok",
		Provider:       "github",
		ProviderUserID: "737373",
		CreatedAt:      fixedNow(),
	}); err != nil {
		t.Fatalf("AddAccountIdentity: %v", err)
	}
	instKey := createAccountAndKey(t, store, cfg, "acct_inst_sp")

	// Unverified instant-signup account blocked when promo_code is provided.
	req := httptest.NewRequest(http.MethodPost, "/v1/balance/stripe/checkout", strings.NewReader(`{"amount_usd":25,"promo_code":"PAYG20"}`))
	req.Header.Set("Authorization", "Bearer "+instKey)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "promo_signin_required") {
		t.Fatalf("instant signup promo checkout status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Verified account receives promo fields and forwards Idempotency-Key.
	req = httptest.NewRequest(http.MethodPost, "/v1/balance/stripe/checkout", strings.NewReader(`{"amount_usd":25,"promo_code":"PAYG20"}`))
	req.Header.Set("Authorization", "Bearer "+verifiedKey)
	req.Header.Set("Idempotency-Key", "idem_gw_1")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated || gotIdem != "idem_gw_1" || strings.Contains(rec.Body.String(), "secret") || !strings.Contains(rec.Body.String(), `"pending_bonus_credits":5000000`) {
		t.Fatalf("promo checkout status=%d idem=%q body=%s", rec.Code, gotIdem, rec.Body.String())
	}

	// Coordinator promo_* error passes through directly with no-store.
	returnErr = true
	req = httptest.NewRequest(http.MethodPost, "/v1/balance/stripe/checkout", strings.NewReader(`{"amount_usd":10,"promo_code":"PAYG20"}`))
	req.Header.Set("Authorization", "Bearer "+verifiedKey)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "promo_min_deposit_not_met") || !strings.Contains(rec.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("promo error passthrough status=%d cc=%q body=%s", rec.Code, rec.Header().Get("Cache-Control"), rec.Body.String())
	}
}

// A refusal by a limit or for a reused key reaches the client with its status,
// its code and the coordinator's message.
func TestStripeCheckoutRelaysRefusals(t *testing.T) {
	for _, tc := range []struct {
		status        int
		code, message string
	}{
		{http.StatusForbidden, "topup_limit_reached", "Card top-ups are limited to $500.000000 per 24 hours; $20.000000 can be added now"},
		{http.StatusForbidden, "card_payments_paused", "Too many card payments failed. You can pay by card again after 2026-12-25 14:05 UTC. Crypto top-ups still work"},
		{http.StatusConflict, "idempotency_key_reused", "Idempotency-Key was already used for another top-up; send a new one"},
		{http.StatusConflict, "plan_already_active", "The Unlimited plan is already active; it can be renewed within 7 days of the end of the period"},
		{http.StatusForbidden, "plan_not_renewed", "Malibu does not renew this plan for your account, so it cannot be turned back on or bought again. Pay as you go still works"},
		{http.StatusForbidden, "subscriptions_unavailable", "Subscriptions are not available for this account. Questions: team@malibu.tech"},
		{http.StatusConflict, "plan_sold_out", "The Unlimited plan is at capacity; try again later"},
		{http.StatusConflict, "mode_unavailable", "Paying for the Unlimited plan by Alipay or WeChat Pay is not available"},
		{http.StatusConflict, "balance_owed", "This account has an unpaid amount that a payment settles first. Top up at least $9.67 by card, then buy the plan"},
		{http.StatusServiceUnavailable, "plan_sales_closed", "Unlimited plan sales are paused"},
		{http.StatusBadRequest, "invalid_seats", "seats must be between 1 and 19"},
	} {
		t.Run(tc.code, func(t *testing.T) { checkStripeCheckoutRefusal(t, tc.status, tc.code, tc.message) })
	}
}

func checkStripeCheckoutRefusal(t *testing.T, status int, code, message string) {
	t.Helper()
	body := `{"error":{"type":"invalid_request_error","code":"` + code + `","message":"` + message + `"}}`
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		jsonHeader := http.Header{"Content-Type": []string{"application/json"}}
		if strings.HasPrefix(r.URL.Path, "/internal/prepaid/key-budgets/") && r.Method == http.MethodGet {
			return responseWithBody(http.StatusNotFound, jsonHeader, `{}`), nil
		}
		if r.URL.Path == "/internal/prepaid/key-budgets" {
			return responseWithBody(http.StatusOK, jsonHeader, `{"data":[]}`), nil
		}
		return responseWithBody(status, jsonHeader, body), nil
	})}
	h, store, _, cfg := newRetryHarness(t, client, nil)
	key := createAccountAndKey(t, store, cfg, "acct_limit")
	post := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/balance/stripe/checkout", strings.NewReader(`{"amount_usd":25}`))
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	rec := post()
	if rec.Code != status || !strings.Contains(rec.Body.String(), `"code":"`+code+`"`) || !strings.Contains(rec.Body.String(), message) {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	body = `{"error":{"code":"` + code + `"}}`
	if rec = post(); rec.Code != status || !strings.Contains(rec.Body.String(), `"message":"`) {
		t.Fatalf("without a message: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestStripeCheckoutForUnlimitedPeriodNeedsSignIn(t *testing.T) {
	var sent string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		jsonHeader := http.Header{"Content-Type": []string{"application/json"}}
		if strings.HasPrefix(r.URL.Path, "/internal/prepaid/key-budgets/") && r.Method == http.MethodGet {
			return responseWithBody(http.StatusNotFound, jsonHeader, `{}`), nil
		}
		if r.URL.Path == "/internal/prepaid/key-budgets" {
			return responseWithBody(http.StatusOK, jsonHeader, `{"data":[]}`), nil
		}
		raw, _ := io.ReadAll(r.Body)
		sent = string(raw)
		return responseWithBody(http.StatusCreated, jsonHeader, `{"session_id":"cs_w","checkout_url":"https://checkout.stripe.com/pay/cs_w","plan":"unlimited","seats":1}`), nil
	})}
	h, store, _, cfg := newRetryHarness(t, client, nil)
	post := func(account string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/balance/stripe/checkout", strings.NewReader(`{"plan":"unlimited","wallet":"alipay"}`))
		req.Header.Set("Authorization", "Bearer "+createAccountAndKey(t, store, cfg, account))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := post("acct_inst_w"); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "unlimited_sign_in_required") || sent != "" {
		t.Fatalf("keyless: status=%d sent=%q body=%s", rec.Code, sent, rec.Body.String())
	}
	if rec := post("acct_w"); rec.Code != http.StatusCreated || sent != `{"plan":"unlimited","wallet":"alipay"}` || !strings.Contains(rec.Body.String(), `"plan":"unlimited"`) {
		t.Fatalf("signed in: status=%d sent=%q body=%s", rec.Code, sent, rec.Body.String())
	}
}
