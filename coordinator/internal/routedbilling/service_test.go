package routedbilling

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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

	// M5: Unfunded account with neither allowance nor prepaid balance gets 402 insufficient_balance.
	recDonation := doReq(t, svc, "svc-token-test", "admit", admitRequest{
		AccountID:            "acct-donation",
		RequestID:            "req-donation-1",
		Model:                "qwen/qwen-4-35b-a3b-uncensored",
		Funding:              "auto",
		MaxPromptTokensBound: 1000,
		MaxOutputTokensBound: 1000,
	})
	if recDonation.Code != http.StatusPaymentRequired || !strings.Contains(recDonation.Body.String(), "insufficient_balance") || !strings.Contains(recDonation.Body.String(), `"unclampable":true`) {
		t.Fatalf("expected 402 insufficient_balance with unclampable=true, got %d body=%s", recDonation.Code, recDonation.Body.String())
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
	mustCreditCrypto(t, store, "acct-promo", "0xpayerpromo", "promo", 100_000, now)
	admPromo := mustAdmit(t, svc, "acct-promo", "req-promo-seller", 1000, 1000)
	if admPromo.PromoBoundCredits <= 0 || admPromo.PromoBoundCredits != admPromo.BoundCredits {
		t.Fatalf("expected full promo_bound_credits (%d) for promo account, got %+v", admPromo.BoundCredits, admPromo)
	}
	clsPromo := mustClose(t, svc, admPromo.HoldID, 500, 500, "off_promo", "acct-seller-promo", "0x2222222222222222222222222222222222222222", 100)
	if clsPromo.USDCChargeCredits != 0 || clsPromo.SellerEarnedCredits != 0 {
		t.Fatalf("promo charge must not credit seller USDC: got usdc=%d seller=%d", clsPromo.USDCChargeCredits, clsPromo.SellerEarnedCredits)
	}

	// 2. Paid USDC account: close clamps seller_earned_credits <= usdc_charge_credits and preserves attribution on idempotent retry.
	admPaid := mustAdmit(t, svc, "acct-1", "req-paid-seller", 1000, 1000)
	if admPaid.PromoBoundCredits != 0 {
		t.Fatalf("expected promo_bound_credits == 0 for pure USDC account, got %d", admPaid.PromoBoundCredits)
	}
	clsPaid := mustClose(t, svc, admPaid.HoldID, 1000, 1000, "off_paid", "acct-seller-paid", "0x2222222222222222222222222222222222222222", 999_999)
	wantMaxSeller := (clsPaid.USDCChargeCredits * 9500) / 10_000
	if clsPaid.USDCChargeCredits <= 0 || clsPaid.SellerEarnedCredits != wantMaxSeller {
		t.Fatalf("expected seller_earned_credits clamped to 95%% of usdc_charge_credits (%d), got %d", wantMaxSeller, clsPaid.SellerEarnedCredits)
	}

	// Idempotent close retry returns attributed supplier_offer_id and seller_earned_credits.
	clsDup := mustClose(t, svc, admPaid.HoldID, 0, 0, "", "", "", 0)
	if clsDup.SupplierOfferID != "off_paid" || clsDup.SellerEarnedCredits != clsPaid.SellerEarnedCredits || clsDup.USDCChargeCredits != clsPaid.USDCChargeCredits {
		t.Fatalf("idempotent close lost attribution: %+v", clsDup)
	}
}

func TestRoutedBillingServiceStripeFundedExcludesSellerPayout(t *testing.T) {
	svc, store := newTestService(t, map[string]config.RateCardEntry{
		"qwen-4-35b-a3b-uncensored": {PromptCreditsPerMtok: 1_000, CompletionCreditsPerMtok: 2_000},
	})
	now := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
	mustCreditStripe(t, store, "acct-stripe", "cus_stripe_1", "stripe_1", 50_000, now)

	adm := mustAdmit(t, svc, "acct-stripe", "req-stripe-1", 1000, 1000)
	if !adm.StripeFunded {
		t.Fatalf("expected StripeFunded=true for Stripe-deposited account, got %+v", adm)
	}
	cls := mustClose(t, svc, adm.HoldID, 1000, 1000, "off_stripe", "acct-seller-stripe", "0x2222222222222222222222222222222222222222", 2500)
	if cls.GrossCredits <= 0 {
		t.Fatalf("expected positive gross_credits for buyer charge, got %+v", cls)
	}
	if cls.USDCChargeCredits != cls.GrossCredits || cls.SellerEarnedCredits != 0 {
		t.Fatalf("Stripe-funded spend must record settled buyer USDC (%d) with 0 seller payout: got usdc=%d seller=%d",
			cls.GrossCredits, cls.USDCChargeCredits, cls.SellerEarnedCredits)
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

	// 2. Deposit 3_000 credits crypto USDC and spend ALL of it on a seller-served offer.
	mustCreditCrypto(t, store, "acct-mixed", "0xmixedcrypto", "mixed", 3_000, now)
	// Hold/close consumes the full 3_000 crypto credits on a seller offer (suppressing affiliate commission).
	adm1 := mustAdmit(t, svc, "acct-mixed", "req-mixed-seller-1", 1000, 1000)
	_ = mustClose(t, svc, adm1.HoldID, 1000, 1000, "off_mixed", "acct-seller-mixed", "0x2222222222222222222222222222222222222222", 2700)

	// 3. Now buyer deposits reversible Stripe funds and spends on a non-seller routed model.
	mustCreditStripe(t, store, "acct-mixed", "cus_mixed_1", "mixed_stripe_1", 50_000, now)
	adm2 := mustAdmit(t, svc, "acct-mixed", "req-mixed-nonseller-2", 1000, 1000)
	_ = mustClose(t, svc, adm2.HoldID, 1000, 1000, "", "", "", 0)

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
	now := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)

	// Non-referred buyer deposits crypto and spends 100% of it on Malibu's own non-seller routed path.
	mustCreditCrypto(t, store, "acct-nonref", "0xnonref", "nonref", 3_000, now)
	adm1 := mustAdmit(t, svc, "acct-nonref", "req-nonref-1", 1_000_000, 1_000_000)
	_ = mustClose(t, svc, adm1.HoldID, 1_000_000, 1_000_000, "", "", "", 0)

	// Buyer then deposits via Stripe and hits a seller offer: crypto headroom is 0, so seller payout must be 0.
	mustCreditStripe(t, store, "acct-nonref", "cus_nonref_1", "nonref_stripe_1", 50_000, now)
	adm2 := mustAdmit(t, svc, "acct-nonref", "req-nonref-2", 1000, 1000)
	cls2 := mustClose(t, svc, adm2.HoldID, 1000, 1000, "off_nonref", "acct-seller-nonref", "0x2222222222222222222222222222222222222222", 2500)
	if cls2.USDCChargeCredits != cls2.GrossCredits || cls2.SellerEarnedCredits != 0 {
		t.Fatalf("expected buyer Stripe USDC (%d) with 0 seller payout when crypto was exhausted before Stripe deposit, got usdc=%d seller=%d",
			cls2.GrossCredits, cls2.USDCChargeCredits, cls2.SellerEarnedCredits)
	}
}

func TestRoutedBillingServicePromoSplitPersistsHoldAndDoesNotConsumeCryptoHeadroom(t *testing.T) {
	svc, store := newTestService(t, map[string]config.RateCardEntry{
		"qwen-4-35b-a3b-uncensored": {PromptCreditsPerMtok: 1_000_000, CompletionCreditsPerMtok: 2_000_000},
	})
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)

	// Referrer earns promo credits + crypto USDC deposit on acct-split.
	dash, err := store.GetAffiliateDashboard(ctx, "acct-split-ref", 401, 20, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.AttributeReferral(ctx, "acct-split", 402, dash.Code, time.Time{}, "signup", now); err != nil {
		t.Fatal(err)
	}
	mustCreditCrypto(t, store, "acct-split", "0xsplit", "split", 3_000_000, now)
	// Deposit Stripe too so debitCryptoHeadroomTx runs the prior-spend math on the follow-up close.
	mustCreditStripe(t, store, "acct-split", "cus_split_1", "split_stripe", 5_000_000, now)

	// Admit request with bound larger than promo credits: mixes promo + non-promo USDC and persists hold metadata.
	adm := mustAdmit(t, svc, "acct-split", "req-split-1", 1_000_000, 1_000_000)
	if adm.StripeFunded || adm.PromoBoundCredits <= 0 || adm.PromoBoundCredits >= adm.BoundCredits {
		t.Fatalf("expected StripeFunded=false (crypto headroom >= bound=%d) and partial PromoBoundCredits, got %+v", adm.BoundCredits, adm)
	}
	persisted, found, err := store.LookupRoutedHold(ctx, adm.HoldID)
	if err != nil || !found || persisted.StripeFunded || persisted.PromoBoundCredits != adm.PromoBoundCredits {
		t.Fatalf("LookupRoutedHold parity mismatch: found=%v err=%v got=%+v", found, err, persisted)
	}
	cls := mustClose(t, svc, adm.HoldID, 1_000_000, 1_000_000, "off_split_1", "acct-seller-split-1", "0x2222222222222222222222222222222222222222", 1_000_000)
	wantUSDC := cls.GrossCredits - adm.PromoBoundCredits
	if cls.USDCChargeCredits != wantUSDC || cls.SellerEarnedCredits != 1_000_000 {
		t.Fatalf("expected non-promo USDC=%d and seller=1_000_000, got usdc=%d seller=%d", wantUSDC, cls.USDCChargeCredits, cls.SellerEarnedCredits)
	}

	// Follow-up crypto-headroom check: promo portion did NOT consume crypto headroom.
	adm2 := mustAdmit(t, svc, "acct-split", "req-split-2", 500_000, 500_000)
	cls2 := mustClose(t, svc, adm2.HoldID, 500_000, 500_000, "off_split_2", "acct-seller-split-2", "0x2222222222222222222222222222222222222222", 100_000)
	if cls2.SellerEarnedCredits != 100_000 {
		t.Fatalf("promo portion must not consume crypto headroom for follow-up close, got seller=%d", cls2.SellerEarnedCredits)
	}
}

func TestRoutedBillingServiceNonSupplierChargeReadbackParity(t *testing.T) {
	svc, store := newTestService(t, map[string]config.RateCardEntry{
		"qwen-4-35b-a3b-uncensored": {PromptCreditsPerMtok: 1_000, CompletionCreditsPerMtok: 2_000},
	})
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)

	mustCreditCrypto(t, store, "acct-rb", "0xreadback", "rb", 50_000, now)
	rec := doReq(t, svc, "svc-token-test", "admit", admitRequest{
		AccountID: "acct-rb", RequestID: "req-rb-1", Model: "qwen/qwen-4-35b-a3b-uncensored",
		Funding: "prepaid", MaxPromptTokensBound: 1_000_000, MaxOutputTokensBound: 1_000_000,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("admit: %d %s", rec.Code, rec.Body.String())
	}
	var adm admitResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &adm)
	recClose := doReq(t, svc, "svc-token-test", "close", closeRequest{
		HoldID: adm.HoldID, PromptTokens: 1_000_000, CompletionTokens: 1_000_000, SettleReason: "completed",
	})
	if recClose.Code != http.StatusOK {
		t.Fatalf("close: %d %s", recClose.Code, recClose.Body.String())
	}
	var cls closeResponse
	_ = json.Unmarshal(recClose.Body.Bytes(), &cls)
	if cls.USDCChargeCredits != 3_000 {
		t.Fatalf("expected non-supplier close USDCChargeCredits=3000, got %d", cls.USDCChargeCredits)
	}
	readback, found, err := store.LookupRoutedBillingCharge(ctx, "req-rb-1")
	if err != nil || !found {
		t.Fatalf("LookupRoutedBillingCharge: found=%v err=%v", found, err)
	}
	if readback.USDCChargeCredits != cls.USDCChargeCredits {
		t.Fatalf("readback USDCChargeCredits=%d must match close response=%d", readback.USDCChargeCredits, cls.USDCChargeCredits)
	}
}

func TestRoutedBillingServiceOldStripeThenFreshCryptoAndCrossNamespaceSelfDealing(t *testing.T) {
	svc, store := newTestService(t, map[string]config.RateCardEntry{
		"qwen-4-35b-a3b-uncensored": {PromptCreditsPerMtok: 1_000, CompletionCreditsPerMtok: 2_000},
	})
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)

	// Old Stripe deposit fully spent on non-seller routed request.
	mustCreditStripe(t, store, "acct-old-stripe", "cus_old_1", "old_1", 3_000, now)
	admSpend := mustAdmit(t, svc, "acct-old-stripe", "req-old-stripe", 1_000_000, 1_000_000)
	if !admSpend.StripeFunded {
		t.Fatalf("expected StripeFunded=true before crypto deposit, got %+v", admSpend)
	}
	_ = mustClose(t, svc, admSpend.HoldID, 1_000_000, 1_000_000, "", "", "", 0)

	// Later fresh crypto USDC deposit ($100k credits) clears StripeFunded for smaller hold and pays seller.
	const buyerWallet = "0xAbC123000000000000000000000000000000dEf9"
	mustCreditCrypto(t, store, "acct-old-stripe", buyerWallet, "fresh", 100_000, now)
	admFresh := mustAdmit(t, svc, "acct-old-stripe", "req-fresh-crypto", 1_000_000, 1_000_000)
	if admFresh.StripeFunded {
		t.Fatalf("fresh crypto headroom > bound must clear StripeFunded on admit, got %+v", admFresh)
	}
	clsFresh := mustClose(t, svc, admFresh.HoldID, 1_000_000, 1_000_000, "off_third_party", "acct-seller-other", "0x1111111111111111111111111111111111111111", 2_500)
	if clsFresh.SellerEarnedCredits != 2_500 {
		t.Fatalf("expected honest third-party seller payout 2500 on fresh crypto after old Stripe, got %d", clsFresh.SellerEarnedCredits)
	}

	// H4: Cross-namespace self-dealing via buyer's own prepaid deposit wallet must earn 0 even via SIWE seller namespace.
	admSelf := mustAdmit(t, svc, "acct-old-stripe", "req-self-deal", 1_000_000, 1_000_000)
	clsSelf := mustClose(t, svc, admSelf.HoldID, 1_000_000, 1_000_000, "off_self",
		"seller_wallet_"+strings.ToLower(buyerWallet),
		strings.ToUpper(buyerWallet[:2])+strings.ToLower(buyerWallet[2:]), 2_500)
	if clsSelf.SellerEarnedCredits != 0 {
		t.Fatalf("expected cross-namespace wallet self-dealing seller payout=0, got %d", clsSelf.SellerEarnedCredits)
	}

	// H4 fail-closed: partial omission (SellerAccountID only) or zero/invalid payout address must yield 0.
	admAnon := mustAdmit(t, svc, "acct-old-stripe", "req-anon-seller", 1_000_000, 1_000_000)
	clsAnon := mustClose(t, svc, admAnon.HoldID, 1_000_000, 1_000_000, "off_missing_identity", "acct-partial-only", "", 2_500)
	if clsAnon.SellerEarnedCredits != 0 {
		t.Fatalf("expected 0 seller payout when seller_payout_address is omitted, got %d", clsAnon.SellerEarnedCredits)
	}
	admZero := mustAdmit(t, svc, "acct-old-stripe", "req-zero-seller-addr", 1_000_000, 1_000_000)
	clsZero := mustClose(t, svc, admZero.HoldID, 1_000_000, 1_000_000, "off_zero_addr", "acct-zero-addr", "0x0000000000000000000000000000000000000000", 2_500)
	if clsZero.SellerEarnedCredits != 0 {
		t.Fatalf("expected 0 seller payout for zero EVM payout address, got %d", clsZero.SellerEarnedCredits)
	}

	// H4 shared GitHub identity: two distinct accounts sharing github_user_id with a fresh address must yield 0.
	if _, err := store.GetAffiliateDashboard(ctx, "acct-old-stripe", 77701, 20, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetAffiliateDashboard(ctx, "acct-gh-sibling", 77701, 20, now); err != nil {
		t.Fatal(err)
	}
	// Also test third-party owner account matching sellerPayoutAddr via shared GitHub ID:
	if err := store.SyncAccountWallet(ctx, "acct-gh-sibling", "evm", "0x4444444444444444444444444444444444444444", now); err != nil {
		t.Fatal(err)
	}
	admGH := mustAdmit(t, svc, "acct-old-stripe", "req-gh-self", 1_000_000, 1_000_000)
	clsGH := mustClose(t, svc, admGH.HoldID, 1_000_000, 1_000_000, "off_gh_self", "acct-gh-sibling", "0x3333333333333333333333333333333333333333", 2_500)
	if clsGH.SellerEarnedCredits != 0 {
		t.Fatalf("expected 0 seller payout when buyer and seller share github_user_id, got %d", clsGH.SellerEarnedCredits)
	}
	admOwnerGH := mustAdmit(t, svc, "acct-old-stripe", "req-owner-gh-self", 1_000_000, 1_000_000)
	clsOwnerGH := mustClose(t, svc, admOwnerGH.HoldID, 1_000_000, 1_000_000, "off_owner_gh", "acct-unrelated-id", "0x4444444444444444444444444444444444444444", 2_500)
	if clsOwnerGH.SellerEarnedCredits != 0 {
		t.Fatalf("expected 0 seller payout when payout address owner shares github_user_id with buyer, got %d", clsOwnerGH.SellerEarnedCredits)
	}

	// H4 account_wallet_links branch: buyer linked a second EVM wallet via SyncAccountWallet.
	linkedWallet := "0xA11CE00000000000000000000000000000007777"
	if err := store.SyncAccountWallet(ctx, "acct-old-stripe", "evm", linkedWallet, now); err != nil {
		t.Fatalf("SyncAccountWallet: %v", err)
	}
	admLinked := mustAdmit(t, svc, "acct-old-stripe", "req-self-linked-wallet", 1_000_000, 1_000_000)
	clsLinked := mustClose(t, svc, admLinked.HoldID, 1_000_000, 1_000_000, "off_linked_self", "acct-unrelated-seller-id", strings.ToLower(linkedWallet), 2_500)
	if clsLinked.SellerEarnedCredits != 0 {
		t.Fatalf("expected 0 seller payout when SellerPayoutAddress matches account_wallet_links.wallet_key, got %d", clsLinked.SellerEarnedCredits)
	}
}

func TestRoutedBillingServiceStripeBeforeSmallerFreshCryptoPreservesHeadroom(t *testing.T) {
	svc, store := newTestService(t, map[string]config.RateCardEntry{
		"qwen-4-35b-a3b-uncensored": {PromptCreditsPerMtok: 1_000, CompletionCreditsPerMtok: 2_000},
	})
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)

	dash, err := store.GetAffiliateDashboard(ctx, "acct-aff-2", 401, 20, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.AttributeReferral(ctx, "acct-stripe-first", 402, dash.Code, time.Time{}, "signup", now); err != nil {
		t.Fatal(err)
	}

	// 1. Buyer deposits $50k credits via Stripe and spends $30k on Stripe FIRST (0 crypto exists yet).
	mustCreditStripe(t, store, "acct-stripe-first", "cus_sf_1", "sf_1", 50_000, now)
	for i := 0; i < 10; i++ {
		admS := mustAdmit(t, svc, "acct-stripe-first", fmt.Sprintf("req-sf-stripe-%d", i), 1_000_000, 1_000_000)
		_ = mustClose(t, svc, admS.HoldID, 1_000_000, 1_000_000, "", "", "", 0)
	}

	// 2. Later, buyer deposits $5k fresh crypto USDC (< $30k prior Stripe spend).
	mustCreditCrypto(t, store, "acct-stripe-first", "0xB22CE00000000000000000000000000000008888", "sf", 5_000, now)

	// 3. Route $3k seller request on fresh crypto -> StripeFunded=false, seller earns 95% of non-promo USDC.
	admF := mustAdmit(t, svc, "acct-stripe-first", "req-sf-crypto-seller", 1_000_000, 1_000_000)
	if admF.StripeFunded {
		t.Fatalf("expected StripeFunded=false on fresh $5k crypto after prior $30k Stripe spend, got %+v", admF)
	}
	clsF := mustClose(t, svc, admF.HoldID, 1_000_000, 1_000_000, "off_sf_ok", "acct-seller-sf", "0x2222222222222222222222222222222222222222", 2_500)
	wantSellerF := (clsF.USDCChargeCredits * 9500) / 10_000
	if clsF.USDCChargeCredits <= 0 || clsF.SellerEarnedCredits != wantSellerF {
		t.Fatalf("expected seller payout %d (95%% of usdc=%d), got %d", wantSellerF, clsF.USDCChargeCredits, clsF.SellerEarnedCredits)
	}

	// 4. Route a non-seller request consuming remaining crypto -> affiliate earns on remaining crypto.
	admA := mustAdmit(t, svc, "acct-stripe-first", "req-sf-crypto-aff", 1_000_000, 1_000_000)
	_ = mustClose(t, svc, admA.HoldID, 1_000_000, 1_000_000, "", "", "", 0)
	affDash, err := store.GetAffiliateDashboard(ctx, "acct-aff-2", 401, 20, now)
	if err != nil {
		t.Fatal(err)
	}
	if affDash.PendingCredits <= 0 {
		t.Fatalf("expected positive affiliate commission on remaining crypto despite prior Stripe spend, got %+v", affDash)
	}
}

func mustAdmit(t *testing.T, svc *Service, acct, reqID string, promptBound, compBound int64) admitResponse {
	t.Helper()
	rec := doReq(t, svc, "svc-token-test", "admit", admitRequest{
		AccountID: acct, RequestID: reqID, Model: "qwen/qwen-4-35b-a3b-uncensored",
		Funding: "prepaid", MaxPromptTokensBound: promptBound, MaxOutputTokensBound: compBound,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("admit(%s): %d %s", reqID, rec.Code, rec.Body.String())
	}
	var out admitResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal admit(%s): %v", reqID, err)
	}
	return out
}

func mustClose(t *testing.T, svc *Service, holdID string, prompt, comp int64, offerID, sellerAcct, sellerAddr string, earned int64) closeResponse {
	t.Helper()
	rec := doReq(t, svc, "svc-token-test", "close", closeRequest{
		HoldID: holdID, PromptTokens: prompt, CompletionTokens: comp, SettleReason: "completed",
		SupplierOfferID: offerID, SellerAccountID: sellerAcct, SellerPayoutAddress: sellerAddr, SellerEarnedCredits: earned,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("close(%s): %d %s", holdID, rec.Code, rec.Body.String())
	}
	var out closeResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal close(%s): %v", holdID, err)
	}
	return out
}

func mustCreditCrypto(t *testing.T, store *billing.Store, acct, payer, tag string, amount int64, now time.Time) {
	t.Helper()
	ctx := context.Background()
	nonce := "0xnonce-" + tag
	if _, err := store.BeginPrepaidPayment(ctx, billing.PrepaidPayment{
		Payer: payer, Nonce: nonce, AccountID: acct,
		PayTo: "0xpayto", AmountCredits: amount, FromBlock: 2, ValidBefore: now.Add(time.Hour).Unix(),
	}, now); err != nil {
		t.Fatalf("BeginPrepaidPayment(%s): %v", tag, err)
	}
	if err := store.CreditPrepaidPayment(ctx, payer, nonce, "0xhash-"+tag, now); err != nil {
		t.Fatalf("CreditPrepaidPayment(%s): %v", tag, err)
	}
}

func mustCreditStripe(t *testing.T, store *billing.Store, acct, cus, tag string, amount int64, now time.Time) {
	t.Helper()
	ctx := context.Background()
	if _, err := store.BindStripeCustomer(ctx, acct, cus, now); err != nil {
		t.Fatalf("BindStripeCustomer(%s): %v", tag, err)
	}
	if _, err := store.CreditStripeDeposit(ctx, billing.StripeDepositInput{
		EventID: "evt_" + tag, EventType: "checkout.session.completed",
		PaymentIntentID: "pi_" + tag, AccountID: acct, StripeCustomerID: cus,
		CheckoutSessionID: "cs_" + tag, Source: "checkout", AmountCredits: amount,
	}, now); err != nil {
		t.Fatalf("CreditStripeDeposit(%s): %v", tag, err)
	}
}

func TestRoutedBillingServiceClampOutputTokens(t *testing.T) {
	svc, store := newTestService(t, map[string]config.RateCardEntry{
		"gpt-6.2-astra": {PromptCreditsPerMtok: 3_990_000, CompletionCreditsPerMtok: 19_990_000},
	})
	baseReq := admitRequest{
		AccountID:            "acct-1",
		RequestID:            "req-svc-clamp-off",
		Model:                "openai/gpt-6.2-astra",
		Funding:              "prepaid",
		MaxPromptTokensBound: 10,
		MaxOutputTokensBound: 1000,
	}
	if recFail := doReq(t, svc, "svc-token-test", "admit", baseReq); recFail.Code != http.StatusPaymentRequired {
		t.Fatalf("unclamped admit expected 402, got %d body=%s", recFail.Code, recFail.Body.String())
	}

	smallReq := baseReq
	smallReq.RequestID = "req-svc-fits"
	smallReq.MaxOutputTokensBound = 20
	recSmall := doReq(t, svc, "svc-token-test", "admit", smallReq)
	if recSmall.Code != http.StatusOK {
		t.Fatalf("small admit failed: %d body=%s", recSmall.Code, recSmall.Body.String())
	}
	var smallResp admitResponse
	if err := json.Unmarshal(recSmall.Body.Bytes(), &smallResp); err != nil {
		t.Fatal(err)
	}
	if smallResp.MaxOutputTokens != 20 {
		t.Fatalf("small admit MaxOutputTokens=%d, want 20", smallResp.MaxOutputTokens)
	}
	if recClose := doReq(t, svc, "svc-token-test", "close", closeRequest{HoldID: smallResp.HoldID, SettleReason: "cancelled"}); recClose.Code != http.StatusOK {
		t.Fatalf("close small hold failed: %d body=%s", recClose.Code, recClose.Body.String())
	}

	mustCreditCrypto(t, store, "acct-clamp", "0xpayerclamp", "clamp", 1_000_000, time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC))
	customHoldID := "rh_0123456789abcdef0123456789abcdef"
	clampReq := admitRequest{
		HoldID:               customHoldID,
		AccountID:            "acct-clamp",
		RequestID:            "req-svc-clamp-on",
		Model:                "openai/gpt-6.2-astra",
		Funding:              "prepaid",
		MaxPromptTokensBound: 10_000,
		MaxOutputTokensBound: 128_000,
		ClampOutputTokens:    true,
	}
	recClamp := doReq(t, svc, "svc-token-test", "admit", clampReq)
	if recClamp.Code != http.StatusOK {
		t.Fatalf("clamped admit expected 200, got %d body=%s", recClamp.Code, recClamp.Body.String())
	}
	var clampResp admitResponse
	if err := json.Unmarshal(recClamp.Body.Bytes(), &clampResp); err != nil {
		t.Fatal(err)
	}
	if clampResp.HoldID != customHoldID || clampResp.MaxOutputTokens != 48_029 || clampResp.BoundCredits > 1_000_000 || clampResp.BoundCredits <= 0 {
		t.Fatalf("unexpected clamped admit response: %+v", clampResp)
	}
	if recEmpty := doReq(t, svc, "svc-token-test", "close", closeRequest{HoldID: "", SettleReason: "admit_retry_ambiguous"}); recEmpty.Code != http.StatusBadRequest {
		t.Fatalf("close without hold_id expected 400, got %d body=%s", recEmpty.Code, recEmpty.Body.String())
	}
	recCancel := doReq(t, svc, "svc-token-test", "close", closeRequest{
		HoldID: customHoldID, SettleReason: "admit_retry_ambiguous",
	})
	if recCancel.Code != http.StatusOK {
		t.Fatalf("close by hold_id failed: %d body=%s", recCancel.Code, recCancel.Body.String())
	}
}
