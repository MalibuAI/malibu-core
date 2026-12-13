package routedbilling

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
)

func newTestService(t *testing.T, rateCard map[string]config.RateCardEntry) (*Service, *billing.Store) {
	t.Helper()
	reqStore, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "routed-svc.db"))
	if err != nil {
		t.Fatalf("requestlog.OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = reqStore.Close() })
	store, err := billing.NewStore(reqStore.DB())
	if err != nil {
		t.Fatalf("billing.NewStore: %v", err)
	}
	svc := New(Config{
		GatewayServiceToken: "svc-token-test",
		RewardsConfig: func() config.RewardsConfig {
			return config.RewardsConfig{
				RateCard:         rateCard,
				GlobalMultiplier: 1.0,
				ProviderShare:    0.9,
			}
		},
	}, store)
	fixed := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return fixed }
	// Seed prepaid balance via BeginPrepaidPayment + CreditPrepaidPayment.
	ctx := context.Background()
	_, err = store.BeginPrepaidPayment(ctx, billing.PrepaidPayment{
		Payer:         "0xpayer",
		Nonce:         "0xnonce-1",
		AccountID:     "acct-1",
		PayTo:         "0xpayto",
		AmountCredits: 1000,
		FromBlock:     1,
		ValidBefore:   fixed.Add(time.Hour).Unix(),
	}, fixed)
	if err != nil {
		t.Fatalf("BeginPrepaidPayment: %v", err)
	}
	if err := store.CreditPrepaidPayment(ctx, "0xpayer", "0xnonce-1", "0xhash", fixed); err != nil {
		t.Fatalf("CreditPrepaidPayment: %v", err)
	}
	return svc, store
}

func doReq(t *testing.T, svc *Service, token, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, Prefix+path, bytes.NewReader(raw))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	return rec
}

func TestRoutedBillingServiceAuthPricingAdmitAndClose(t *testing.T) {
	rates := map[string]config.RateCardEntry{
		"default": {
			PromptCreditsPerMtok:     500_000,
			CompletionCreditsPerMtok: 1_000_000,
		},
		"qwen-4-35b-a3b-uncensored": {
			PromptCreditsPerMtok:     1_000,
			CompletionCreditsPerMtok: 2_000,
		},
	}
	svc, store := newTestService(t, rates)

	// Unauthenticated -> 401.
	if rec := doReq(t, svc, "", "admit", admitRequest{}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without bearer, got %d", rec.Code)
	}

	// Unpriced model refuses default fallback fail-closed -> 400 routed_model_unpriced.
	rec := doReq(t, svc, "svc-token-test", "admit", admitRequest{
		AccountID:            "acct-1",
		RequestID:            "req-unpriced",
		Model:                "unknown/model",
		MaxPromptTokensBound: 1000,
		MaxOutputTokensBound: 1000,
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 routed_model_unpriced, got %d body=%s", rec.Code, rec.Body.String())
	}

	// qwen/ prefix normalizes to qwen-4-35b-a3b-uncensored and succeeds on prepaid.
	rec = doReq(t, svc, "svc-token-test", "admit", admitRequest{
		AccountID:            "acct-1",
		RequestID:            "req-qwen-1",
		Model:                "qwen/qwen-4-35b-a3b-uncensored",
		Funding:              "prepaid",
		MaxPromptTokensBound: 100_000,
		MaxOutputTokensBound: 100_000,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("admit qwen got %d body=%s", rec.Code, rec.Body.String())
	}
	var admitResp admitResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &admitResp); err != nil {
		t.Fatal(err)
	}
	if admitResp.NormalizedModel != "qwen-4-35b-a3b-uncensored" || admitResp.BoundCredits != 300 {
		t.Fatalf("unexpected admit response: %+v", admitResp)
	}

	// Over-budget admit fails with 402 insufficient_balance.
	recOver := doReq(t, svc, "svc-token-test", "admit", admitRequest{
		AccountID:            "acct-1",
		RequestID:            "req-qwen-over",
		Model:                "qwen/qwen-4-35b-a3b-uncensored",
		Funding:              "prepaid",
		MaxPromptTokensBound: 1_000_000,
		MaxOutputTokensBound: 0,
	})
	if recOver.Code != http.StatusPaymentRequired {
		t.Fatalf("expected 402 insufficient_balance, got %d body=%s", recOver.Code, recOver.Body.String())
	}

	// Close unknown hold -> 404.
	if rec404 := doReq(t, svc, "svc-token-test", "close", closeRequest{HoldID: "rh_missing"}); rec404.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec404.Code)
	}

	// Close held request cleanly.
	recClose := doReq(t, svc, "svc-token-test", "close", closeRequest{
		HoldID:           admitResp.HoldID,
		PromptTokens:     50_000,
		CompletionTokens: 50_000,
		SettleReason:     "completed",
	})
	if recClose.Code != http.StatusOK {
		t.Fatalf("close failed: %d %s", recClose.Code, recClose.Body.String())
	}
	var closed closeResponse
	if err := json.Unmarshal(recClose.Body.Bytes(), &closed); err != nil {
		t.Fatal(err)
	}
	if closed.GrossCredits != 150 || closed.ProviderCredits != 0 || closed.OperatorCredits != 150 {
		t.Fatalf("unexpected close response: %+v", closed)
	}
	bal, err := store.PrepaidBalanceFor(context.Background(), "acct-1")
	if err != nil || bal.Available() != 850 {
		t.Fatalf("unexpected prepaid balance after close: %+v err=%v", bal, err)
	}

	// C1: Duplicate request_id returns 409 Conflict routed_hold_conflict.
	recDup := doReq(t, svc, "svc-token-test", "admit", admitRequest{
		AccountID:            "acct-1",
		RequestID:            "req-qwen-1",
		Model:                "qwen/qwen-4-35b-a3b-uncensored",
		Funding:              "prepaid",
		MaxPromptTokensBound: 1000,
		MaxOutputTokensBound: 1000,
	})
	if recDup.Code != http.StatusConflict {
		t.Fatalf("expected 409 on duplicate request_id, got %d body=%s", recDup.Code, recDup.Body.String())
	}

	// M5: Donation / unbacked account gets 403 routed_model_billing_unsupported.
	recDonation := doReq(t, svc, "svc-token-test", "admit", admitRequest{
		AccountID:            "acct-donation",
		RequestID:            "req-donation-1",
		Model:                "qwen/qwen-4-35b-a3b-uncensored",
		Funding:              "auto",
		MaxPromptTokensBound: 1000,
		MaxOutputTokensBound: 1000,
	})
	if recDonation.Code != http.StatusForbidden {
		t.Fatalf("expected 403 routed_model_billing_unsupported, got %d body=%s", recDonation.Code, recDonation.Body.String())
	}
}

// SPEC-052-R006: a routed prepaid admit past the calling key's budget is a
// 402 key_budget_exceeded, and the same request under another key passes.
func TestRoutedBillingServiceKeyBudget(t *testing.T) {
	svc, store := newTestService(t, map[string]config.RateCardEntry{
		"qwen-4-35b-a3b-uncensored": {PromptCreditsPerMtok: 1_000, CompletionCreditsPerMtok: 2_000},
	})
	budget := int64(200)
	if _, err := store.SetKeyBudget(context.Background(), "acct-1", "key_small", &budget, false, time.Now()); err != nil {
		t.Fatal(err)
	}
	req := admitRequest{
		AccountID: "acct-1", RequestID: "req-key-1", Model: "qwen/qwen-4-35b-a3b-uncensored", Funding: "prepaid",
		MaxPromptTokensBound: 100_000, MaxOutputTokensBound: 100_000, KeyID: "key_small",
	}
	rec := doReq(t, svc, "svc-token-test", "admit", req)
	if rec.Code != http.StatusPaymentRequired || !strings.Contains(rec.Body.String(), "key_budget_exceeded") {
		t.Fatalf("over the key budget: %d %s", rec.Code, rec.Body.String())
	}
	req.KeyID = "key_other"
	if rec := doReq(t, svc, "svc-token-test", "admit", req); rec.Code != http.StatusOK {
		t.Fatalf("another key: %d %s", rec.Code, rec.Body.String())
	}
}

func TestRoutedBillingServicePromoBoundAndSellerAttributionClamp(t *testing.T) {
	svc, store := newTestService(t, map[string]config.RateCardEntry{
		"qwen-4-35b-a3b-uncensored": {PromptCreditsPerMtok: 1_000, CompletionCreditsPerMtok: 2_000},
	})
	ctx := context.Background()

	// 1. Account with first-deposit promo bonus: admit returns promo_bound_credits == bound_credits,
	// close consumes promo only (usdc_charge_credits == 0) and forces seller_earned_credits == 0.
	now := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
	dash, err := store.GetAffiliateDashboard(ctx, "acct-ref-1", 101, 20, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.AttributeReferral(ctx, "acct-promo", 202, dash.Code, now.Add(-time.Minute), "link", now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BeginPrepaidPayment(ctx, billing.PrepaidPayment{
		Payer: "0xpayerpromo", Nonce: "0xnonce-promo", AccountID: "acct-promo",
		PayTo: "0xpayto", AmountCredits: 100_000, FromBlock: 2, ValidBefore: now.Add(time.Hour).Unix(),
	}, now); err != nil {
		t.Fatal(err)
	}
	if err := store.CreditPrepaidPayment(ctx, "0xpayerpromo", "0xnonce-promo", "0xhashpromo", now); err != nil {
		t.Fatal(err)
	}
	rec := doReq(t, svc, "svc-token-test", "admit", admitRequest{
		AccountID: "acct-promo", RequestID: "req-promo-seller", Model: "qwen/qwen-4-35b-a3b-uncensored",
		Funding: "prepaid", MaxPromptTokensBound: 1000, MaxOutputTokensBound: 1000,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("promo admit: %d %s", rec.Code, rec.Body.String())
	}
	var admPromo admitResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &admPromo); err != nil {
		t.Fatal(err)
	}
	if admPromo.PromoBoundCredits <= 0 || admPromo.PromoBoundCredits != admPromo.BoundCredits {
		t.Fatalf("expected full promo_bound_credits (%d) for promo account, got %+v", admPromo.BoundCredits, admPromo)
	}
	recClose := doReq(t, svc, "svc-token-test", "close", closeRequest{
		HoldID: admPromo.HoldID, PromptTokens: 500, CompletionTokens: 500,
		SettleReason: "completed", SupplierOfferID: "off_promo", SellerEarnedCredits: 100,
	})
	if recClose.Code != http.StatusOK {
		t.Fatalf("promo close: %d %s", recClose.Code, recClose.Body.String())
	}
	var clsPromo closeResponse
	_ = json.Unmarshal(recClose.Body.Bytes(), &clsPromo)
	if clsPromo.USDCChargeCredits != 0 || clsPromo.SellerEarnedCredits != 0 {
		t.Fatalf("promo charge must not credit seller USDC: got usdc=%d seller=%d", clsPromo.USDCChargeCredits, clsPromo.SellerEarnedCredits)
	}

	// 2. Paid USDC account: close clamps seller_earned_credits <= usdc_charge_credits and preserves attribution on idempotent retry.
	recPaid := doReq(t, svc, "svc-token-test", "admit", admitRequest{
		AccountID: "acct-1", RequestID: "req-paid-seller", Model: "qwen/qwen-4-35b-a3b-uncensored",
		Funding: "prepaid", MaxPromptTokensBound: 1000, MaxOutputTokensBound: 1000,
	})
	if recPaid.Code != http.StatusOK {
		t.Fatalf("paid admit: %d %s", recPaid.Code, recPaid.Body.String())
	}
	var admPaid admitResponse
	_ = json.Unmarshal(recPaid.Body.Bytes(), &admPaid)
	if admPaid.PromoBoundCredits != 0 {
		t.Fatalf("expected promo_bound_credits == 0 for pure USDC account, got %d", admPaid.PromoBoundCredits)
	}
	recPaidClose := doReq(t, svc, "svc-token-test", "close", closeRequest{
		HoldID: admPaid.HoldID, PromptTokens: 1000, CompletionTokens: 1000,
		SettleReason: "completed", SupplierOfferID: "off_paid", SellerEarnedCredits: 999_999,
	})
	if recPaidClose.Code != http.StatusOK {
		t.Fatalf("paid close: %d %s", recPaidClose.Code, recPaidClose.Body.String())
	}
	var clsPaid closeResponse
	_ = json.Unmarshal(recPaidClose.Body.Bytes(), &clsPaid)
	wantMaxSeller := (clsPaid.USDCChargeCredits * 9500) / 10_000
	if clsPaid.USDCChargeCredits <= 0 || clsPaid.SellerEarnedCredits != wantMaxSeller {
		t.Fatalf("expected seller_earned_credits clamped to 95%% of usdc_charge_credits (%d), got %d", wantMaxSeller, clsPaid.SellerEarnedCredits)
	}

	// Idempotent close retry returns attributed supplier_offer_id and seller_earned_credits.
	recDupClose := doReq(t, svc, "svc-token-test", "close", closeRequest{HoldID: admPaid.HoldID, SettleReason: "completed"})
	var clsDup closeResponse
	_ = json.Unmarshal(recDupClose.Body.Bytes(), &clsDup)
	if clsDup.SupplierOfferID != "off_paid" || clsDup.SellerEarnedCredits != clsPaid.SellerEarnedCredits || clsDup.USDCChargeCredits != clsPaid.USDCChargeCredits {
		t.Fatalf("idempotent close lost attribution: %+v", clsDup)
	}
}

func TestRoutedBillingServiceStripeFundedExcludesSellerPayout(t *testing.T) {
	svc, store := newTestService(t, map[string]config.RateCardEntry{
		"qwen-4-35b-a3b-uncensored": {PromptCreditsPerMtok: 1_000, CompletionCreditsPerMtok: 2_000},
	})
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
	if _, err := store.BindStripeCustomer(ctx, "acct-stripe", "cus_stripe_1", now); err != nil {
		t.Fatalf("BindStripeCustomer: %v", err)
	}
	if _, err := store.CreditStripeDeposit(ctx, billing.StripeDepositInput{
		EventID:           "evt_stripe_1",
		EventType:         "checkout.session.completed",
		PaymentIntentID:   "pi_stripe_1",
		AccountID:         "acct-stripe",
		StripeCustomerID:  "cus_stripe_1",
		CheckoutSessionID: "cs_stripe_1",
		Source:            "checkout",
		AmountCredits:     50_000,
	}, now); err != nil {
		t.Fatalf("CreditStripeDeposit: %v", err)
	}

	rec := doReq(t, svc, "svc-token-test", "admit", admitRequest{
		AccountID: "acct-stripe", RequestID: "req-stripe-1", Model: "qwen/qwen-4-35b-a3b-uncensored",
		Funding: "prepaid", MaxPromptTokensBound: 1000, MaxOutputTokensBound: 1000,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("stripe admit: %d %s", rec.Code, rec.Body.String())
	}
	var adm admitResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &adm); err != nil {
		t.Fatal(err)
	}
	if !adm.StripeFunded {
		t.Fatalf("expected StripeFunded=true for Stripe-deposited account, got %+v", adm)
	}

	recClose := doReq(t, svc, "svc-token-test", "close", closeRequest{
		HoldID: adm.HoldID, PromptTokens: 1000, CompletionTokens: 1000,
		SettleReason: "completed", SupplierOfferID: "off_stripe", SellerEarnedCredits: 2500,
	})
	if recClose.Code != http.StatusOK {
		t.Fatalf("stripe close: %d %s", recClose.Code, recClose.Body.String())
	}
	var cls closeResponse
	if err := json.Unmarshal(recClose.Body.Bytes(), &cls); err != nil {
		t.Fatal(err)
	}
	if cls.GrossCredits <= 0 {
		t.Fatalf("expected positive gross_credits for buyer charge, got %+v", cls)
	}
	if cls.USDCChargeCredits != 0 || cls.SellerEarnedCredits != 0 {
		t.Fatalf("Stripe-funded spend must not mint Base USDC seller payouts: got usdc=%d seller=%d", cls.USDCChargeCredits, cls.SellerEarnedCredits)
	}
}

func TestRoutedBillingServiceStripeAfterCryptoSellerSpendBlocksAffiliateLaundering(t *testing.T) {
	svc, store := newTestService(t, map[string]config.RateCardEntry{
		"qwen-4-35b-a3b-uncensored": {PromptCreditsPerMtok: 1_000, CompletionCreditsPerMtok: 2_000},
	})
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)

	// 1. Bind referred buyer "acct-mixed" to referrer "acct-aff".
	dash, err := store.GetAffiliateDashboard(ctx, "acct-aff", 301, 20, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.AttributeReferral(ctx, "acct-mixed", 302, dash.Code, now.Add(-time.Minute), "link", now); err != nil {
		t.Fatal(err)
	}

	// 2. Deposit $10 (10_000_000 credits) crypto USDC and spend ALL of it on a seller-served offer.
	if _, err := store.BeginPrepaidPayment(ctx, billing.PrepaidPayment{
		Payer: "0xmixedcrypto", Nonce: "0xnonce-mixed", AccountID: "acct-mixed",
		PayTo: "0xpayto", AmountCredits: 3_000, FromBlock: 2, ValidBefore: now.Add(time.Hour).Unix(),
	}, now); err != nil {
		t.Fatal(err)
	}
	if err := store.CreditPrepaidPayment(ctx, "0xmixedcrypto", "0xnonce-mixed", "0xhashmixed", now); err != nil {
		t.Fatal(err)
	}
	// Hold/close consumes the full 3_000 crypto credits on a seller offer (suppressing affiliate commission).
	rec1 := doReq(t, svc, "svc-token-test", "admit", admitRequest{
		AccountID: "acct-mixed", RequestID: "req-mixed-seller-1", Model: "qwen/qwen-4-35b-a3b-uncensored",
		Funding: "prepaid", MaxPromptTokensBound: 1000, MaxOutputTokensBound: 1000,
	})
	if rec1.Code != http.StatusOK {
		t.Fatalf("admit #1: %d %s", rec1.Code, rec1.Body.String())
	}
	var adm1 admitResponse
	_ = json.Unmarshal(rec1.Body.Bytes(), &adm1)
	recClose1 := doReq(t, svc, "svc-token-test", "close", closeRequest{
		HoldID: adm1.HoldID, PromptTokens: 1000, CompletionTokens: 1000,
		SettleReason: "completed", SupplierOfferID: "off_mixed", SellerEarnedCredits: 2700,
	})
	if recClose1.Code != http.StatusOK {
		t.Fatalf("close #1: %d %s", recClose1.Code, recClose1.Body.String())
	}

	// 3. Now buyer deposits reversible Stripe funds and spends on a non-seller routed model.
	if _, err := store.BindStripeCustomer(ctx, "acct-mixed", "cus_mixed_1", now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreditStripeDeposit(ctx, billing.StripeDepositInput{
		EventID:           "evt_mixed_stripe_1",
		EventType:         "checkout.session.completed",
		PaymentIntentID:   "pi_mixed_1",
		AccountID:         "acct-mixed",
		StripeCustomerID:  "cus_mixed_1",
		CheckoutSessionID: "cs_mixed_1",
		Source:            "checkout",
		AmountCredits:     50_000,
	}, now); err != nil {
		t.Fatal(err)
	}
	rec2 := doReq(t, svc, "svc-token-test", "admit", admitRequest{
		AccountID: "acct-mixed", RequestID: "req-mixed-nonseller-2", Model: "qwen/qwen-4-35b-a3b-uncensored",
		Funding: "prepaid", MaxPromptTokensBound: 1000, MaxOutputTokensBound: 1000,
	})
	if rec2.Code != http.StatusOK {
		t.Fatalf("admit #2: %d %s", rec2.Code, rec2.Body.String())
	}
	var adm2 admitResponse
	_ = json.Unmarshal(rec2.Body.Bytes(), &adm2)
	recClose2 := doReq(t, svc, "svc-token-test", "close", closeRequest{
		HoldID: adm2.HoldID, PromptTokens: 1000, CompletionTokens: 1000, SettleReason: "completed",
	})
	if recClose2.Code != http.StatusOK {
		t.Fatalf("close #2: %d %s", recClose2.Code, recClose2.Body.String())
	}

	// Affiliate MUST earn 0 credits because the entire crypto deposit was already attributed to seller payouts.
	affDash, err := store.GetAffiliateDashboard(ctx, "acct-aff", 301, 20, now)
	if err != nil {
		t.Fatal(err)
	}
	if affDash.PendingCredits != 0 || affDash.AvailableCredits != 0 || affDash.WithdrawnCredits != 0 || affDash.LifetimeEarnedCredits != 0 {
		t.Fatalf("expected 0 affiliate commission on Stripe spend after crypto exhausted by seller payout, got pending=%d avail=%d withdrawn=%d lifetime=%d",
			affDash.PendingCredits, affDash.AvailableCredits, affDash.WithdrawnCredits, affDash.LifetimeEarnedCredits)
	}
}

func TestRoutedBillingServiceNonReferredCryptoNonSellerSpendExhaustsStripeSellerHeadroom(t *testing.T) {
	svc, store := newTestService(t, map[string]config.RateCardEntry{
		"qwen-4-35b-a3b-uncensored": {PromptCreditsPerMtok: 1_000, CompletionCreditsPerMtok: 2_000},
	})
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)

	// Non-referred buyer deposits crypto and spends 100% of it on Malibu's own non-seller routed path.
	if _, err := store.BeginPrepaidPayment(ctx, billing.PrepaidPayment{
		Payer: "0xnonref", Nonce: "0xnonce-nonref", AccountID: "acct-nonref",
		PayTo: "0xpayto", AmountCredits: 3_000, FromBlock: 2, ValidBefore: now.Add(time.Hour).Unix(),
	}, now); err != nil {
		t.Fatal(err)
	}
	if err := store.CreditPrepaidPayment(ctx, "0xnonref", "0xnonce-nonref", "0xhashnonref", now); err != nil {
		t.Fatal(err)
	}
	rec1 := doReq(t, svc, "svc-token-test", "admit", admitRequest{
		AccountID: "acct-nonref", RequestID: "req-nonref-1", Model: "qwen/qwen-4-35b-a3b-uncensored",
		Funding: "prepaid", MaxPromptTokensBound: 1_000_000, MaxOutputTokensBound: 1_000_000,
	})
	if rec1.Code != http.StatusOK {
		t.Fatalf("admit #1: %d %s", rec1.Code, rec1.Body.String())
	}
	var adm1 admitResponse
	_ = json.Unmarshal(rec1.Body.Bytes(), &adm1)
	if recClose1 := doReq(t, svc, "svc-token-test", "close", closeRequest{
		HoldID: adm1.HoldID, PromptTokens: 1_000_000, CompletionTokens: 1_000_000, SettleReason: "completed",
	}); recClose1.Code != http.StatusOK {
		t.Fatalf("close #1: %d %s", recClose1.Code, recClose1.Body.String())
	}

	// Buyer then deposits via Stripe and hits a seller offer: crypto headroom is 0, so seller payout must be 0.
	if _, err := store.BindStripeCustomer(ctx, "acct-nonref", "cus_nonref_1", now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreditStripeDeposit(ctx, billing.StripeDepositInput{
		EventID:           "evt_nonref_stripe_1",
		EventType:         "checkout.session.completed",
		PaymentIntentID:   "pi_nonref_1",
		AccountID:         "acct-nonref",
		StripeCustomerID:  "cus_nonref_1",
		CheckoutSessionID: "cs_nonref_1",
		Source:            "checkout",
		AmountCredits:     50_000,
	}, now); err != nil {
		t.Fatal(err)
	}
	rec2 := doReq(t, svc, "svc-token-test", "admit", admitRequest{
		AccountID: "acct-nonref", RequestID: "req-nonref-2", Model: "qwen/qwen-4-35b-a3b-uncensored",
		Funding: "prepaid", MaxPromptTokensBound: 1000, MaxOutputTokensBound: 1000,
	})
	if rec2.Code != http.StatusOK {
		t.Fatalf("admit #2: %d %s", rec2.Code, rec2.Body.String())
	}
	var adm2 admitResponse
	_ = json.Unmarshal(rec2.Body.Bytes(), &adm2)
	recClose2 := doReq(t, svc, "svc-token-test", "close", closeRequest{
		HoldID: adm2.HoldID, PromptTokens: 1000, CompletionTokens: 1000,
		SettleReason: "completed", SupplierOfferID: "off_nonref", SellerEarnedCredits: 2500,
	})
	if recClose2.Code != http.StatusOK {
		t.Fatalf("close #2: %d %s", recClose2.Code, recClose2.Body.String())
	}
	var cls2 closeResponse
	_ = json.Unmarshal(recClose2.Body.Bytes(), &cls2)
	if cls2.USDCChargeCredits != 0 || cls2.SellerEarnedCredits != 0 {
		t.Fatalf("expected 0 USDC/seller payout when crypto was exhausted by non-seller spend before Stripe deposit, got usdc=%d seller=%d",
			cls2.USDCChargeCredits, cls2.SellerEarnedCredits)
	}
}
