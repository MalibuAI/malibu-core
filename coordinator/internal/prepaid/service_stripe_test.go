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
			SuccessURL:                       "https://malibu.ai/console?stripe=success",
			CancelURL:                        "https://malibu.ai/console?stripe=cancel",
			MinTopUpCredits:                  10_000_000,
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

	// 1. Balance advertises stripe_card rail.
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
	if balResp["stripe_card"] == nil {
		t.Fatalf("expected stripe_card descriptor in balance response")
	}

	// 2. Below $10 minimum rejected with 400.
	req = httptest.NewRequest(http.MethodPost, Prefix+"stripe/checkout", bytes.NewBufferString(`{"amount_usd":5}`))
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set(AccountIDHeader, "acct_1")
	rec = httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for $5 below $10 min, got %d", rec.Code)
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
}
