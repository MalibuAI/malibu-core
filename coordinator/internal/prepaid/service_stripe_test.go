package prepaid

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/rs/zerolog"
)

func signStripePayload(t *testing.T, payload []byte, secret string, ts time.Time) string {
	t.Helper()
	unix := ts.UTC().Unix()
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(fmt.Sprintf("%d.", unix)))
	_, _ = mac.Write(payload)
	return fmt.Sprintf("t=%d,v1=%s", unix, hex.EncodeToString(mac.Sum(nil)))
}

func TestVerifyStripeSignature(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	payload := []byte(`{"id":"evt_1","type":"payment_intent.succeeded"}`)
	secret := "whsec_test_secret_123"

	validSig := signStripePayload(t, payload, secret, now)
	if err := VerifyStripeSignature(payload, validSig, secret, now, 300*time.Second); err != nil {
		t.Fatalf("expected valid signature, got %v", err)
	}
	// Multiple v1 values (secret rotation) should succeed if any matches.
	rotatedSig := fmt.Sprintf("t=%d,v1=%s,v1=%s", now.Unix(), hex.EncodeToString(make([]byte, 32)), validSig[len(fmt.Sprintf("t=%d,v1=", now.Unix())):])
	if err := VerifyStripeSignature(payload, rotatedSig, secret, now, 300*time.Second); err != nil {
		t.Fatalf("expected rotated signature to verify, got %v", err)
	}
	// Tampered payload fails.
	if err := VerifyStripeSignature([]byte(`{"id":"evt_2"}`), validSig, secret, now, 300*time.Second); err == nil {
		t.Fatalf("expected tampered payload to fail")
	}
	// Expired timestamp fails.
	oldSig := signStripePayload(t, payload, secret, now.Add(-6*time.Minute))
	if err := VerifyStripeSignature(payload, oldSig, secret, now, 300*time.Second); err == nil {
		t.Fatalf("expected expired timestamp to fail")
	}
	// Future timestamp outside tolerance fails.
	futureSig := signStripePayload(t, payload, secret, now.Add(6*time.Minute))
	if err := VerifyStripeSignature(payload, futureSig, secret, now, 300*time.Second); err == nil {
		t.Fatalf("expected future timestamp to fail")
	}
}

func newTestStripeService(t *testing.T, stripeAPIURL string) (*Service, *billing.Store, *time.Time) {
	t.Helper()
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	svc := New(Config{
		GatewayServiceToken: "gw-secret",
		Stripe: StripeConfig{
			SecretKey:                        "sk_test_123456",
			WebhookSecret:                    "whsec_test_secret_123",
			APIBaseURL:                       stripeAPIURL,
			SuccessURL:                       "https://malibu.tech/console/balance/?stripe=success",
			CancelURL:                        "https://malibu.tech/console/balance/?stripe=cancel",
			MinTopUpCredits:                  9_000_000,
			MaxTopUpCredits:                  500_000_000,
			AutoRechargeMaxMonthlyCapCredits: 10_000_000_000,
			WebhookTolerance:                 300 * time.Second,
		},
		Logger: zerolog.Nop(),
	}, store)
	svc.now = func() time.Time { return now }
	return svc, store, &now
}

func TestStripeCheckoutWebhookAndAutoRechargeFlow(t *testing.T) {
	var piCalls atomic.Int32
	var declineNext atomic.Bool
	mockStripe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/customers":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "cus_test_1"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/checkout/sessions":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "cs_test_1", "url": "https://checkout.stripe.com/pay/cs_test_1"})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/payment_methods/pm_card_visa":
			_ = json.NewEncoder(w).Encode(map[string]any{"card": map[string]any{"brand": "visa", "last4": "4242"}})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/payment_intents":
			n := piCalls.Add(1)
			if declineNext.Load() {
				w.WriteHeader(http.StatusPaymentRequired)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"error": map[string]any{"type": "card_error", "code": "card_declined", "decline_code": "insufficient_funds"},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":              fmt.Sprintf("pi_auto_%d", n),
				"status":          "succeeded",
				"amount_received": 2500,
				"currency":        "usd",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockStripe.Close()

	svc, store, now := newTestStripeService(t, mockStripe.URL)

	// 1. Balance advertises stripe_card rail with $9 min and Malibu Plans presets.
	req := httptest.NewRequest(http.MethodGet, Prefix+"balance", nil)
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set(AccountIDHeader, "acct_1")
	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("balance status = %d: %s", rec.Code, rec.Body.String())
	}
	var balResp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &balResp)
	stripeDesc, _ := balResp["stripe_card"].(map[string]any)
	if stripeDesc == nil {
		t.Fatalf("expected stripe_card descriptor in balance response")
	}
	if stripeDesc["min_topup_usd"] != "9.000000" {
		t.Fatalf("stripe_card.min_topup_usd = %v, want 9.000000", stripeDesc["min_topup_usd"])
	}
	presetsRaw, _ := stripeDesc["preset_amounts_usd"].([]any)
	wantPresets := []string{"9.000000", "19.000000", "49.000000", "149.000000"}
	if len(presetsRaw) != len(wantPresets) {
		t.Fatalf("preset_amounts_usd = %v, want %v", presetsRaw, wantPresets)
	}
	for i, w := range wantPresets {
		if presetsRaw[i] != w {
			t.Fatalf("preset_amounts_usd[%d] = %v, want %s", i, presetsRaw[i], w)
		}
	}

	// 2. Below $9 minimum rejected with 400; $9 Starter Plan top-up accepted with 201.
	req = httptest.NewRequest(http.MethodPost, Prefix+"stripe/checkout", bytes.NewBufferString(`{"amount_usd":8.99}`))
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set(AccountIDHeader, "acct_1")
	rec = httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for $8.99 below $9 min, got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, Prefix+"stripe/checkout", bytes.NewBufferString(`{"amount_usd":9}`))
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set(AccountIDHeader, "acct_1")
	rec = httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 for $9 Starter Plan top-up, got %d: %s", rec.Code, rec.Body.String())
	}

	// 3. Valid $25 checkout with save_payment_method=true returns 201.
	req = httptest.NewRequest(http.MethodPost, Prefix+"stripe/checkout", bytes.NewBufferString(`{"amount_usd":25,"save_payment_method":true}`))
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set(AccountIDHeader, "acct_1")
	rec = httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("checkout status = %d: %s", rec.Code, rec.Body.String())
	}

	// 4. Webhook with livemode=true against sk_test_ must be rejected (400).
	liveEvt := []byte(`{"id":"evt_live","type":"checkout.session.completed","livemode":true,"data":{"object":{"id":"cs_test_1","customer":"cus_test_1","payment_intent":"pi_1","payment_status":"paid","currency":"usd","amount_total":2500,"metadata":{"account_id":"acct_1"}}}}`)
	req = httptest.NewRequest(http.MethodPost, Prefix+"stripe/webhook", bytes.NewReader(liveEvt))
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set("Stripe-Signature", signStripePayload(t, liveEvt, "whsec_test_secret_123", *now))
	rec = httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on livemode mismatch, got %d: %s", rec.Code, rec.Body.String())
	}

	// 5. Valid checkout.session.completed + payment_intent.succeeded (same PI) credits once and saves card.
	csEvt := []byte(`{"id":"evt_cs_1","type":"checkout.session.completed","livemode":false,"data":{"object":{"id":"cs_test_1","customer":"cus_test_1","payment_intent":"pi_1","payment_status":"paid","currency":"usd","amount_total":2500,"metadata":{"account_id":"acct_1"}}}}`)
	req = httptest.NewRequest(http.MethodPost, Prefix+"stripe/webhook", bytes.NewReader(csEvt))
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set("Stripe-Signature", signStripePayload(t, csEvt, "whsec_test_secret_123", *now))
	rec = httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("cs webhook status = %d: %s", rec.Code, rec.Body.String())
	}

	piEvt := []byte(`{"id":"evt_pi_1","type":"payment_intent.succeeded","livemode":false,"data":{"object":{"id":"pi_1","customer":"cus_test_1","payment_method":"pm_card_visa","currency":"usd","amount_received":2500,"metadata":{"account_id":"acct_1","save_payment_method":"true"}}}}`)
	req = httptest.NewRequest(http.MethodPost, Prefix+"stripe/webhook", bytes.NewReader(piEvt))
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set("Stripe-Signature", signStripePayload(t, piEvt, "whsec_test_secret_123", *now))
	rec = httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("pi webhook status = %d: %s", rec.Code, rec.Body.String())
	}

	bal, err := store.PrepaidBalanceFor(context.Background(), "acct_1")
	if err != nil || bal.PaidCredits != 25_000_000 {
		t.Fatalf("expected exactly 25M paid credits, got %+v err=%v", bal, err)
	}

	// 6. Enable auto-recharge via PATCH.
	req = httptest.NewRequest(http.MethodPatch, Prefix+"auto-recharge", bytes.NewBufferString(`{"enabled":true,"trigger_usd":30,"recharge_usd":25,"monthly_cap_usd":100}`))
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set(AccountIDHeader, "acct_1")
	rec = httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch auto-recharge status = %d: %s", rec.Code, rec.Body.String())
	}

	// 7. Auto-recharge sweeper fires because balance ($25) < trigger ($30), credits +$25 -> $50.
	svc.reconcileAutoRecharges(context.Background(), store)
	bal, _ = store.PrepaidBalanceFor(context.Background(), "acct_1")
	if bal.PaidCredits != 50_000_000 {
		t.Fatalf("expected 50M paid credits after auto-recharge, got %+v", bal)
	}

	// 8. Raise trigger above $50, advance past cooldown, and simulate card decline -> circuit breaker opens.
	req = httptest.NewRequest(http.MethodPatch, Prefix+"auto-recharge", bytes.NewBufferString(`{"trigger_usd":60}`))
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set(AccountIDHeader, "acct_1")
	rec = httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("patch trigger status = %d", rec.Code)
	}
	*now = now.Add(time.Hour)
	declineNext.Store(true)
	svc.reconcileAutoRecharges(context.Background(), store)
	st, _ := store.GetAutoRechargeSettings(context.Background(), "acct_1", *now)
	if !st.CircuitOpen || st.Enabled {
		t.Fatalf("expected circuit_open=true and enabled=false after card decline, got %+v", st)
	}
	// Further sweeps must NOT call Stripe again (no loop).
	beforeCalls := piCalls.Load()
	*now = now.Add(24 * time.Hour)
	svc.reconcileAutoRecharges(context.Background(), store)
	if piCalls.Load() != beforeCalls {
		t.Fatalf("declined card looped: piCalls went from %d to %d", beforeCalls, piCalls.Load())
	}

	// 9. Refund and dispute webhooks emit internal free-tier sync hints with account_id.
	postHook := func(payload string) []byte {
		r := httptest.NewRequest(http.MethodPost, Prefix+"stripe/webhook", bytes.NewBufferString(payload))
		r.Header.Set("Authorization", "Bearer gw-secret")
		r.Header.Set("Stripe-Signature", signStripePayload(t, []byte(payload), "whsec_test_secret_123", *now))
		rr := httptest.NewRecorder()
		svc.ServeHTTP(rr, r)
		if rr.Code != http.StatusOK {
			t.Fatalf("webhook %s status=%d body=%s", payload, rr.Code, rr.Body.String())
		}
		return rr.Body.Bytes()
	}
	if body := postHook(`{"id":"evt_ref_sync","type":"charge.refunded","livemode":false,"data":{"object":{"payment_intent":"pi_1","currency":"usd","amount_refunded":500}}}`); !bytes.Contains(body, []byte(`"account_id":"acct_1"`)) || !bytes.Contains(body, []byte(`"recheck_free_tier":true`)) {
		t.Fatalf("refund webhook missing free-tier recheck hint: %s", body)
	}
	if body := postHook(`{"id":"evt_disp_sync","type":"charge.dispute.created","livemode":false,"data":{"object":{"id":"dp_sync","payment_intent":"pi_1","currency":"usd","amount":500}}}`); !bytes.Contains(body, []byte(`"account_id":"acct_1"`)) || !bytes.Contains(body, []byte(`"revoke_free_tier":true`)) {
		t.Fatalf("dispute webhook missing free-tier revoke hint: %s", body)
	}
	if body := postHook(`{"id":"evt_disp_sync","type":"charge.dispute.created","livemode":false,"data":{"object":{"id":"dp_sync","payment_intent":"pi_1","currency":"usd","amount":500}}}`); !bytes.Contains(body, []byte(`"account_id":"acct_1"`)) || !bytes.Contains(body, []byte(`"revoke_free_tier":true`)) {
		t.Fatalf("replayed dispute webhook missing free-tier revoke hint: %s", body)
	}
}

func TestStripeDeriveCheckoutRedirectURLsAndPresetBounds(t *testing.T) {
	store := openTestBillingStore(t)

	// 1. Default service (no explicit SuccessURL/CancelURL, zero MinTopUpCredits -> $9 floor).
	svc := New(Config{
		GatewayServiceToken: "gw-secret",
		Stripe: StripeConfig{
			SecretKey:     "sk_test_123456",
			WebhookSecret: "whsec_test_secret_123",
		},
		Logger: zerolog.Nop(),
	}, store)

	if svc.stripeMinTopUpCredits != 9_000_000 {
		t.Fatalf("default stripeMinTopUpCredits = %d, want 9000000", svc.stripeMinTopUpCredits)
	}

	cases := []struct {
		name        string
		resourceURL string
		wantSuccess string
		wantCancel  string
	}{
		{
			name:        "empty_header_defaults_to_malibu_tech_balance",
			resourceURL: "",
			wantSuccess: "https://malibu.tech/console/balance/?stripe=success",
			wantCancel:  "https://malibu.tech/console/balance/?stripe=cancel",
		},
		{
			name:        "api_origin_maps_to_web_console_origin",
			resourceURL: "https://api.malibu.tech/v1/balance/stripe/checkout",
			wantSuccess: "https://malibu.tech/console/balance/?stripe=success",
			wantCancel:  "https://malibu.tech/console/balance/?stripe=cancel",
		},
		{
			name:        "staging_api_origin_maps_to_staging_web_console",
			resourceURL: "https://api.staging.malibu.tech/v1/balance/stripe/checkout",
			wantSuccess: "https://staging.malibu.tech/console/balance/?stripe=success",
			wantCancel:  "https://staging.malibu.tech/console/balance/?stripe=cancel",
		},
		{
			name:        "web_origin_preserved",
			resourceURL: "https://malibu.tech/v1/balance/stripe/checkout",
			wantSuccess: "https://malibu.tech/console/balance/?stripe=success",
			wantCancel:  "https://malibu.tech/console/balance/?stripe=cancel",
		},
		{
			name:        "non_https_non_loopback_falls_back_safely",
			resourceURL: "http://evil.example/v1/balance/stripe/checkout",
			wantSuccess: "https://malibu.tech/console/balance/?stripe=success",
			wantCancel:  "https://malibu.tech/console/balance/?stripe=cancel",
		},
		{
			name:        "userinfo_url_falls_back_safely",
			resourceURL: "https://user:pass@evil.example/v1/balance/stripe/checkout",
			wantSuccess: "https://malibu.tech/console/balance/?stripe=success",
			wantCancel:  "https://malibu.tech/console/balance/?stripe=cancel",
		},
		{
			name:        "arbitrary_https_domain_rejected_to_prevent_open_redirect",
			resourceURL: "https://evil.example/v1/balance/stripe/checkout",
			wantSuccess: "https://malibu.tech/console/balance/?stripe=success",
			wantCancel:  "https://malibu.tech/console/balance/?stripe=cancel",
		},
		{
			name:        "arbitrary_api_subdomain_rejected",
			resourceURL: "https://api.evil.example/v1/balance/stripe/checkout",
			wantSuccess: "https://malibu.tech/console/balance/?stripe=success",
			wantCancel:  "https://malibu.tech/console/balance/?stripe=cancel",
		},
		{
			name:        "empty_hostname_with_port_falls_back_safely",
			resourceURL: "https://:8080/v1/balance/stripe/checkout",
			wantSuccess: "https://malibu.tech/console/balance/?stripe=success",
			wantCancel:  "https://malibu.tech/console/balance/?stripe=cancel",
		},
		{
			name:        "degenerate_api_dot_falls_back_safely",
			resourceURL: "https://api../v1/balance/stripe/checkout",
			wantSuccess: "https://malibu.tech/console/balance/?stripe=success",
			wantCancel:  "https://malibu.tech/console/balance/?stripe=cancel",
		},
		{
			name:        "trailing_empty_port_colon_falls_back_safely",
			resourceURL: "https://api.malibu.tech:/v1/balance/stripe/checkout",
			wantSuccess: "https://malibu.tech/console/balance/?stripe=success",
			wantCancel:  "https://malibu.tech/console/balance/?stripe=cancel",
		},
		{
			name:        "ipv6_zone_id_falls_back_safely",
			resourceURL: "https://[fe80::1%25eth0]/v1/balance/stripe/checkout",
			wantSuccess: "https://malibu.tech/console/balance/?stripe=success",
			wantCancel:  "https://malibu.tech/console/balance/?stripe=cancel",
		},
		{
			name:        "loopback_http_allowed_for_dev",
			resourceURL: "http://127.0.0.1:8080/v1/balance/stripe/checkout",
			wantSuccess: "http://127.0.0.1:8080/console/balance/?stripe=success",
			wantCancel:  "http://127.0.0.1:8080/console/balance/?stripe=cancel",
		},
		{
			name:        "loopback_ipv6_allowed_for_dev",
			resourceURL: "http://[::1]:8080/v1/balance/stripe/checkout",
			wantSuccess: "http://[::1]:8080/console/balance/?stripe=success",
			wantCancel:  "http://[::1]:8080/console/balance/?stripe=cancel",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, Prefix+"stripe/checkout", nil)
			if tc.resourceURL != "" {
				req.Header.Set(ResourceURLHeader, tc.resourceURL)
			}
			gotSuccess, gotCancel := svc.deriveCheckoutRedirectURLs(req)
			if gotSuccess != tc.wantSuccess || gotCancel != tc.wantCancel {
				t.Fatalf("got (%q, %q), want (%q, %q)", gotSuccess, gotCancel, tc.wantSuccess, tc.wantCancel)
			}
		})
	}

	// 2. Explicit configured SuccessURL/CancelURL override header derivation.
	explicitSvc := New(Config{
		GatewayServiceToken: "gw-secret",
		Stripe: StripeConfig{
			SecretKey:       "sk_test_123456",
			WebhookSecret:   "whsec_test_secret_123",
			SuccessURL:      "https://malibu.tech/custom/ok",
			CancelURL:       "https://malibu.tech/custom/cancel",
			MinTopUpCredits: 15_000_000,
			MaxTopUpCredits: 60_000_000,
		},
		Logger: zerolog.Nop(),
	}, store)
	req := httptest.NewRequest(http.MethodPost, Prefix+"stripe/checkout", nil)
	req.Header.Set(ResourceURLHeader, "https://api.malibu.tech/v1/balance/stripe/checkout")
	if sURL, cURL := explicitSvc.deriveCheckoutRedirectURLs(req); sURL != "https://malibu.tech/custom/ok" || cURL != "https://malibu.tech/custom/cancel" {
		t.Fatalf("explicit override got (%q, %q)", sURL, cURL)
	}
	// Presets must filter strictly to [min, max] ($15..$60 -> $19, $49).
	gotPresets := explicitSvc.stripePresetAmountsUSD()
	if len(gotPresets) != 2 || gotPresets[0] != "19.000000" || gotPresets[1] != "49.000000" {
		t.Fatalf("filtered presets = %v, want [19.000000 49.000000]", gotPresets)
	}
	// When bounds exclude every plan price, preset_amounts_usd must serialize as [] (never null).
	emptySvc := New(Config{
		GatewayServiceToken: "gw-secret",
		Stripe: StripeConfig{
			SecretKey:       "sk_test_123456",
			WebhookSecret:   "whsec_test_secret_123",
			MinTopUpCredits: 200_000_000,
			MaxTopUpCredits: 500_000_000,
		},
		Logger: zerolog.Nop(),
	}, store)
	emptyPresets := emptySvc.stripePresetAmountsUSD()
	rawPresets, err := json.Marshal(emptyPresets)
	if err != nil || string(rawPresets) != "[]" {
		t.Fatalf("empty preset_amounts_usd json = %s (err=%v), want []", rawPresets, err)
	}
}

func TestDefaultStripePresetCreditsMatchPlanCatalog(t *testing.T) {
	catalog := billing.PlanCatalog()
	if len(defaultStripePresetCredits) != len(catalog) {
		t.Fatalf("len(defaultStripePresetCredits) = %d, len(PlanCatalog) = %d", len(defaultStripePresetCredits), len(catalog))
	}
	for i, plan := range catalog {
		if defaultStripePresetCredits[i] != plan.PriceCredits {
			t.Fatalf("defaultStripePresetCredits[%d] = %d, want %d (%s)", i, defaultStripePresetCredits[i], plan.PriceCredits, plan.Tier)
		}
	}
}

func TestStripePaygPromoCheckoutAndDualWebhook(t *testing.T) {
	var lastIdemKey, lastPromoMeta, lastPIPromoMeta string
	var failPM atomic.Bool
	mockStripe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/customers":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "cus_p2b"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/checkout/sessions":
			lastIdemKey = r.Header.Get("Idempotency-Key")
			_ = r.ParseForm()
			lastPromoMeta = r.Form.Get("metadata[promo_code]")
			lastPIPromoMeta = r.Form.Get("payment_intent_data[metadata][promo_code]")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "cs_p2b", "url": "https://checkout.stripe.com/pay/cs_p2b"})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/payment_methods/pm_fp_card":
			if failPM.Load() {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"card": map[string]any{"brand": "visa", "last4": "4242", "fingerprint": "fp_payg_abc"}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer mockStripe.Close()

	svc, store, now := newTestStripeService(t, mockStripe.URL)
	if _, err := store.CreatePromoCode(context.Background(), billing.CreatePromoCodeInput{
		Code:              "PAYG20",
		Kind:              billing.PromoKindBonusPercent,
		AppliesTo:         billing.PromoAppliesToPaygTopUp,
		AllowedRails:      "stripe_card",
		BonusBps:          2000,
		MinDepositCredits: 20_000_000,
		MaxBonusCredits:   10_000_000,
	}, *now); err != nil {
		t.Fatalf("CreatePromoCode: %v", err)
	}

	// Below minimum deposit rejects cleanly with 400 promo_min_deposit_not_met.
	req := httptest.NewRequest(http.MethodPost, Prefix+"stripe/checkout", bytes.NewBufferString(`{"amount_usd":10,"promo_code":"payg20"}`))
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set(AccountIDHeader, "acct_p2b")
	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !bytes.Contains(rec.Body.Bytes(), []byte("promo_min_deposit_not_met")) {
		t.Fatalf("below min checkout status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Valid promo checkout forwards scoped Idempotency-Key and stamps promo_code metadata.
	req = httptest.NewRequest(http.MethodPost, Prefix+"stripe/checkout", bytes.NewBufferString(`{"amount_usd":25,"promo_code":"payg20"}`))
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set(AccountIDHeader, "acct_p2b")
	req.Header.Set("Idempotency-Key", "idem_p2b_1")
	rec = httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated || !bytes.Contains(rec.Body.Bytes(), []byte(`"pending_bonus_credits":5000000`)) {
		t.Fatalf("valid promo checkout status=%d body=%s", rec.Code, rec.Body.String())
	}
	wantSum := sha256.Sum256([]byte("acct_p2b\x00idem_p2b_1"))
	wantIdem := "payg_checkout:" + hex.EncodeToString(wantSum[:16])
	// The key of the session also names its reservation, by its expiry.
	if !strings.HasPrefix(lastIdemKey, wantIdem+":") || lastPromoMeta != "PAYG20" || lastPIPromoMeta != "PAYG20" {
		t.Fatalf("unexpected stripe checkout form: idem=%q (want %q) meta=%q piMeta=%q", lastIdemKey, wantIdem, lastPromoMeta, lastPIPromoMeta)
	}

	// payment_intent.succeeded returns 503 when card.fingerprint lookup fails on a promo checkout.
	failPM.Store(true)
	piPayload := []byte(`{"id":"evt_p2b_pi1","type":"payment_intent.succeeded","livemode":false,"created":1797000000,"data":{"object":{"id":"pi_p2b_1","customer":"cus_p2b","payment_method":"pm_fp_card","currency":"usd","amount_received":2500,"metadata":{"account_id":"acct_p2b","source":"checkout","promo_code":"PAYG20"}}}}`)
	req = httptest.NewRequest(http.MethodPost, Prefix+"stripe/webhook", bytes.NewReader(piPayload))
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set("Stripe-Signature", signStripePayload(t, piPayload, "whsec_test_secret_123", *now))
	rec = httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("pm lookup failure with promo status=%d want 503 body=%s", rec.Code, rec.Body.String())
	}

	// Once PM lookup succeeds, webhook credits deposit and records pending grant with card fingerprint.
	failPM.Store(false)
	req = httptest.NewRequest(http.MethodPost, Prefix+"stripe/webhook", bytes.NewReader(piPayload))
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set("Stripe-Signature", signStripePayload(t, piPayload, "whsec_test_secret_123", *now))
	rec = httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("pi webhook status=%d body=%s", rec.Code, rec.Body.String())
	}
	pending, err := store.ListPendingStripePromoGrants(context.Background(), "acct_p2b")
	if err != nil || len(pending) != 1 || pending[0].BonusCredits != 5_000_000 {
		t.Fatalf("expected 1 pending grant for acct_p2b, got %+v err=%v", pending, err)
	}

	// Permanent 404 PM lookup still credits cash (200) without stranding the deposit.
	pi404 := []byte(`{"id":"evt_p2b_pi404","type":"payment_intent.succeeded","livemode":false,"created":1797000000,"data":{"object":{"id":"pi_p2b_404","customer":"cus_p2b","payment_method":"pm_missing_404","currency":"usd","amount_received":2500,"metadata":{"account_id":"acct_p2b","source":"checkout","promo_code":"PAYG20"}}}}`)
	req = httptest.NewRequest(http.MethodPost, Prefix+"stripe/webhook", bytes.NewReader(pi404))
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set("Stripe-Signature", signStripePayload(t, pi404, "whsec_test_secret_123", *now))
	rec = httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("permanent 404 pm lookup should still credit deposit (200), got %d body=%s", rec.Code, rec.Body.String())
	}
	bal, err := store.PrepaidBalanceFor(context.Background(), "acct_p2b")
	if err != nil || bal.PaidCredits != 50_000_000 {
		t.Fatalf("expected 50M paid credits after 404 pm lookup deposit, got %+v err=%v", bal, err)
	}
}
