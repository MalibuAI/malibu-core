package mediabilling

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
)

const testToken = "svc-token-test"

func newTestService(t *testing.T) *Service {
	t.Helper()
	reqStore, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "media-svc.db"))
	if err != nil {
		t.Fatalf("requestlog.OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = reqStore.Close() })
	store, err := billing.NewStore(reqStore.DB())
	if err != nil {
		t.Fatalf("billing.NewStore: %v", err)
	}
	store.SetMediaRateCard(config.MediaRateCard{
		"img-model":  {Kind: config.MediaKindImage, Images: []config.MediaImageRate{{Size: "1024x1024", Quality: "standard", CreditsPerImage: 100}}},
		"img-crypto": {Kind: config.MediaKindImage, CryptoOnly: true, Images: []config.MediaImageRate{{Size: "1024x1024", Quality: "standard", CreditsPerImage: 50}}},
	})
	fixed := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	ctx := context.Background()
	if _, err := store.BindStripeCustomer(ctx, "acct-stripe-svc", "cus_svc", fixed); err != nil {
		t.Fatalf("BindStripeCustomer: %v", err)
	}
	if _, err := store.CreditStripeDeposit(ctx, billing.StripeDepositInput{
		EventID: "evt_svc_1", EventType: "checkout.session.completed", PaymentIntentID: "pi_svc_1",
		AccountID: "acct-stripe-svc", StripeCustomerID: "cus_svc", AmountCredits: 500,
	}, fixed); err != nil {
		t.Fatalf("CreditStripeDeposit: %v", err)
	}
	if _, err := store.BeginPrepaidPayment(ctx, billing.PrepaidPayment{
		Payer: "0xpayer", Nonce: "0xnonce", AccountID: "acct-1", PayTo: "0xto", AmountCredits: 1000, FromBlock: 1, ValidBefore: fixed.Add(time.Hour).Unix(),
	}, fixed); err != nil {
		t.Fatalf("BeginPrepaidPayment: %v", err)
	}
	if err := store.CreditPrepaidPayment(ctx, "0xpayer", "0xnonce", "0xhash", fixed); err != nil {
		t.Fatalf("CreditPrepaidPayment: %v", err)
	}
	svc := New(Config{GatewayServiceToken: testToken}, store)
	svc.now = func() time.Time { return fixed }
	return svc
}

func do(t *testing.T, svc *Service, method, path, token string, body any) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if s, ok := body.(string); ok {
			buf.WriteString(s)
		} else if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func errCode(m map[string]any) string {
	e, _ := m["error"].(map[string]any)
	s, _ := e["code"].(string)
	return s
}

func TestMediaBillingServiceAdmitCloseList(t *testing.T) {
	svc := newTestService(t)
	admit := map[string]any{"account_id": "acct-1", "request_id": "img-1", "model": "img-model", "kind": "image", "size": "1024x1024", "quality": "standard", "units": 3}

	if rec, _ := do(t, svc, http.MethodPost, Prefix+"admit", "", admit); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", rec.Code)
	}
	if rec, _ := do(t, svc, http.MethodPost, Prefix+"admit", "wrong", admit); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", rec.Code)
	}
	if rec, _ := do(t, svc, http.MethodGet, Prefix+"admit", testToken, nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET admit: %d", rec.Code)
	}
	if rec, _ := do(t, svc, http.MethodPost, Prefix+"admit", testToken, `{"account_id":"acct-1","bogus":1}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field: %d", rec.Code)
	}

	rec, hold := do(t, svc, http.MethodPost, Prefix+"admit", testToken, admit)
	if rec.Code != http.StatusOK || hold["bound_credits"].(float64) != 300 || hold["funding"] != "prepaid" {
		t.Fatalf("admit: %d %v", rec.Code, hold)
	}
	if rec, again := do(t, svc, http.MethodPost, Prefix+"admit", testToken, admit); rec.Code != http.StatusOK || again["hold_id"] != hold["hold_id"] || again["reap_after"] == "" {
		t.Fatalf("retried admit: %d %v", rec.Code, again)
	}
	reused := map[string]any{"account_id": "acct-1", "request_id": "img-1", "model": "img-model", "kind": "image", "size": "1024x1024", "quality": "standard", "units": 2}
	if rec, body := do(t, svc, http.MethodPost, Prefix+"admit", testToken, reused); rec.Code != http.StatusConflict || errCode(body) != "media_hold_conflict" {
		t.Fatalf("reused request_id: %d %v", rec.Code, body)
	}
	unpriced := map[string]any{"account_id": "acct-1", "request_id": "img-2", "model": "img-model", "kind": "image", "size": "512x512", "quality": "standard", "units": 1}
	if rec, body := do(t, svc, http.MethodPost, Prefix+"admit", testToken, unpriced); rec.Code != http.StatusBadRequest || errCode(body) != "media_model_unpriced" {
		t.Fatalf("unpriced: %d %v", rec.Code, body)
	}
	tooMuch := map[string]any{"account_id": "acct-1", "request_id": "img-3", "model": "img-model", "kind": "image", "size": "1024x1024", "quality": "standard", "units": 8}
	if rec, body := do(t, svc, http.MethodPost, Prefix+"admit", testToken, tooMuch); rec.Code != http.StatusPaymentRequired || errCode(body) != "insufficient_balance" {
		t.Fatalf("insufficient: %d %v", rec.Code, body)
	}

	closeReq := map[string]any{"hold_id": hold["hold_id"], "outcome": "succeeded", "delivered_units": 2}
	rec, charge := do(t, svc, http.MethodPost, Prefix+"close", testToken, closeReq)
	if rec.Code != http.StatusOK || charge["gross_credits"].(float64) != 200 || charge["refunded_credits"].(float64) != 100 || charge["outcome"] != "succeeded" {
		t.Fatalf("close: %d %v", rec.Code, charge)
	}
	if rec, body := do(t, svc, http.MethodPost, Prefix+"close", testToken, map[string]any{"hold_id": "mh_x", "outcome": "failed"}); rec.Code != http.StatusNotFound || errCode(body) != "media_hold_not_found" {
		t.Fatalf("missing hold: %d %v", rec.Code, body)
	}
	if rec, body := do(t, svc, http.MethodPost, Prefix+"close", testToken, map[string]any{"hold_id": hold["hold_id"], "outcome": "failed"}); rec.Code != http.StatusConflict || errCode(body) != "media_hold_settled" {
		t.Fatalf("close with another outcome: %d %v", rec.Code, body)
	}
	if rec, again := do(t, svc, http.MethodPost, Prefix+"close", testToken, closeReq); rec.Code != http.StatusOK || again["charge_id"] != charge["charge_id"] {
		t.Fatalf("retried close: %d %v", rec.Code, again)
	}
	// The outcome is validated before the hold is read.
	if rec, _ := do(t, svc, http.MethodPost, Prefix+"close", testToken, map[string]any{"hold_id": hold["hold_id"], "outcome": "maybe"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad outcome: %d", rec.Code)
	}

	// A second line item, so the list pages.
	admit2 := map[string]any{"account_id": "acct-1", "request_id": "img-4", "model": "img-model", "kind": "image", "size": "1024x1024", "quality": "standard", "units": 1}
	_, hold2 := do(t, svc, http.MethodPost, Prefix+"admit", testToken, admit2)
	if rec, _ := do(t, svc, http.MethodPost, Prefix+"close", testToken, map[string]any{"hold_id": hold2["hold_id"], "outcome": "cancelled"}); rec.Code != http.StatusOK {
		t.Fatalf("close second: %d", rec.Code)
	}
	rec, list := do(t, svc, http.MethodGet, Prefix+"charges?account_id=acct-1&limit=1", testToken, nil)
	data, _ := list["data"].([]any)
	if rec.Code != http.StatusOK || len(data) != 1 || list["has_more"] != true || list["next_before_charge_id"] == nil {
		t.Fatalf("list page 1: %d %v", rec.Code, list)
	}
	if first, _ := data[0].(map[string]any); first["outcome"] != "cancelled" {
		t.Fatalf("newest first: %v", data[0])
	}
	next := int64(list["next_before_charge_id"].(float64))
	rec, list = do(t, svc, http.MethodGet, Prefix+"charges?account_id=acct-1&limit=1&before_charge_id="+strconv.FormatInt(next, 10), testToken, nil)
	data, _ = list["data"].([]any)
	if rec.Code != http.StatusOK || len(data) != 1 || list["has_more"] != false {
		t.Fatalf("list page 2: %d %v", rec.Code, list)
	}
	if rec, _ := do(t, svc, http.MethodGet, Prefix+"charges", testToken, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("list without account: %d", rec.Code)
	}
	if rec, _ := do(t, svc, http.MethodGet, Prefix+"charges?account_id=acct-1&limit=999", testToken, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("list over limit: %d", rec.Code)
	}
	if rec, _ := do(t, svc, http.MethodGet, Prefix+"nope", testToken, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown route: %d", rec.Code)
	}

	// Crypto-only media SKU returns 402 crypto_funding_required when funded only by Stripe.
	rec, body := do(t, svc, http.MethodPost, Prefix+"admit", testToken, map[string]any{
		"account_id": "acct-stripe-svc", "request_id": "img-crypto-1", "model": "img-crypto",
		"kind": "image", "size": "1024x1024", "quality": "standard", "units": 1,
	})
	if rec.Code != http.StatusPaymentRequired || errCode(body) != "crypto_funding_required" {
		t.Fatalf("crypto_only admit = %d %v, want 402 crypto_funding_required", rec.Code, body)
	}

	// Reseller isolation errors map to 403 child_key_forbidden / reseller_suspended.
	billingStore := svc.store.(*billing.Store)
	now := svc.now()
	if _, err := billingStore.UpsertResellerAccount(context.Background(), billing.ResellerAccountInput{
		AccountID: "acct-reseller-svc", Status: billing.ResellerStatusSuspended, Note: "svc test",
	}, now); err != nil {
		t.Fatalf("UpsertResellerAccount: %v", err)
	}
	rec, body = do(t, svc, http.MethodPost, Prefix+"admit", testToken, map[string]any{
		"account_id": "acct-reseller-svc", "request_id": "img-reseller-unattrib", "model": "img-model",
		"kind": "image", "size": "1024x1024", "quality": "standard", "units": 1,
	})
	if rec.Code != http.StatusForbidden || errCode(body) != "child_key_forbidden" {
		t.Fatalf("unattributed reseller admit = %d %v, want 403 child_key_forbidden", rec.Code, body)
	}
	rec, body = do(t, svc, http.MethodPost, Prefix+"admit", testToken, map[string]any{
		"account_id": "acct-reseller-svc", "request_id": "img-reseller-suspended", "model": "img-model",
		"kind": "image", "size": "1024x1024", "quality": "standard", "units": 1, "key_id": "key_reseller_1",
	})
	if rec.Code != http.StatusForbidden || errCode(body) != "reseller_suspended" {
		t.Fatalf("suspended reseller admit = %d %v, want 403 reseller_suspended", rec.Code, body)
	}
}
