package prepaid

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

func TestUnlimitedCheckoutWithPromoAndExpiredRelease(t *testing.T) {
	ctx := context.Background()
	svc, store, fake, nowPtr := newUnlimitedTestService(t)
	now := *nowPtr
	fake.coupons["cpn_save20"] = map[string]any{
		"id": "cpn_save20", "valid": true, "duration": "once", "percent_off": 20,
	}
	maxTotal := int64(1)
	if _, err := store.CreatePromoCode(ctx, billing.CreatePromoCodeInput{
		Code: "SAVE20", Kind: billing.PromoKindStripePercentOff, DiscountBps: 2000,
		MaxRedemptionsTotal: &maxTotal, StripeCouponID: "cpn_save20",
	}, now); err != nil {
		t.Fatalf("create promo: %v", err)
	}
	// Trial mode rejected.
	if _, err := svc.CreateUnlimitedCheckout(ctx, UnlimitedCheckoutRequest{
		AccountID: "acct_p1", Mode: billing.UnlimitedModeTrial, Seats: 1, PromoCode: "SAVE20",
		SuccessURL: "https://malibu.tech/ok", CancelURL: "https://malibu.tech/cancel",
	}); !errors.Is(err, billing.ErrPromoTrialUnsupported) {
		t.Fatalf("trial promo err=%v want ErrPromoTrialUnsupported", err)
	}
	// Monthly checkout reserves promo, passes discounts[0][coupon] (never allow_promotion_codes),
	// forwards scoped Idempotency-Key, and renders discounted renewal text.
	res, err := svc.CreateUnlimitedCheckout(ctx, UnlimitedCheckoutRequest{
		AccountID: "acct_p1", Mode: billing.UnlimitedModeMonthly, Seats: 1,
		PromoCode: "save20", IdempotencyKey: "client-idem-1",
		SuccessURL: "https://malibu.tech/ok", CancelURL: "https://malibu.tech/cancel",
	})
	if err != nil {
		t.Fatalf("checkout with promo: %v", err)
	}
	if res.SessionID != "cs_1" {
		t.Fatalf("session=%q want cs_1", res.SessionID)
	}
	forms := fake.forms["POST /v1/checkout/sessions"]
	if len(forms) != 1 {
		t.Fatalf("checkout calls=%d want 1", len(forms))
	}
	f := forms[0]
	if f.Get("discounts[0][coupon]") != "cpn_save20" {
		t.Fatalf("coupon=%q want cpn_save20", f.Get("discounts[0][coupon]"))
	}
	if f.Get("allow_promotion_codes") != "" {
		t.Fatal("allow_promotion_codes must never be enabled")
	}
	if f.Get("metadata[promo_code]") != "SAVE20" || f.Get("subscription_data[metadata][promo_code]") != "SAVE20" {
		t.Fatalf("missing promo metadata: %v", f)
	}
	if !strings.Contains(f.Get("custom_text[submit][message]"), "$23.20 today, then $29.00") {
		t.Fatalf("unexpected renewal text: %q", f.Get("custom_text[submit][message]"))
	}
	if len(fake.checkoutKeys) != 1 || !strings.HasPrefix(fake.checkoutKeys[0], "unlim-checkout:") {
		t.Fatalf("checkout idempotency key=%v", fake.checkoutKeys)
	}
	// Expire session webhook releases the reservation so another account can use SAVE20.
	rec := postStripeEvent(t, svc, now, "evt_exp_1", "checkout.session.expired", map[string]any{
		"id": "cs_1", "mode": "subscription",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("expired webhook code=%d body=%s", rec.Code, rec.Body.String())
	}
	rep, err := store.GetPromoCodeReport(ctx, now)
	if err != nil || len(rep) != 1 || rep[0].Reserved != 0 {
		t.Fatalf("expected reservation released, report=%+v err=%v", rep, err)
	}
}

func TestUnlimitedInvoicePaidWithAuthorizedAndUnauthorizedCoupon(t *testing.T) {
	ctx := context.Background()
	svc, store, fake, nowPtr := newUnlimitedTestService(t)
	now := *nowPtr
	if _, err := store.CreatePromoCode(ctx, billing.CreatePromoCodeInput{
		Code: "SAVE20", Kind: billing.PromoKindStripePercentOff, DiscountBps: 2000,
		StripeCouponID: "cpn_save20",
	}, now); err != nil {
		t.Fatalf("create promo: %v", err)
	}
	start := now.Unix()
	end := now.Add(30 * 24 * time.Hour).Unix()
	fake.subs["sub_p1"] = map[string]any{
		"id": "sub_p1", "status": "active", "customer": "cus_p1",
		"current_period_start": start, "current_period_end": end,
		"metadata": map[string]any{"account_id": "acct_p1", "malibu_product": stripeUnlimitedProduct, "mode": "monthly", "promo_code": "SAVE20"},
		"items":    map[string]any{"data": []map[string]any{{"id": "si_1", "quantity": 1, "price": map[string]any{"id": "price_month"}}}},
	}
	fake.invoices["in_p1"] = map[string]any{
		"id": "in_p1", "status": "paid", "paid": true, "currency": "usd",
		"customer": "cus_p1", "subscription": "sub_p1", "payment_intent": "pi_p1",
		"billing_reason": "subscription_create",
		"subtotal":       2900, "amount_paid": 2320, "amount_due": 2320,
		"total_discount_amounts": []map[string]any{{"amount": 580}},
		"discount":               map[string]any{"coupon": map[string]any{"id": "cpn_save20"}},
		"charge":                 map[string]any{"payment_method_details": map[string]any{"card": map[string]any{"fingerprint": "fp_p1"}}},
		"lines":                  map[string]any{"data": []map[string]any{{"amount": 2900, "quantity": 1, "proration": false, "period": map[string]any{"start": start, "end": end}, "price": map[string]any{"id": "price_month", "recurring": map[string]any{"interval": "month"}}}}},
	}
	rec := postStripeEvent(t, svc, now, "evt_inv_p1", "invoice.paid", map[string]any{"id": "in_p1"})
	if rec.Code != http.StatusOK {
		t.Fatalf("invoice.paid code=%d body=%s", rec.Code, rec.Body.String())
	}
	g, err := store.GetUnlimitedInvoiceGrant(ctx, "in_p1")
	if err != nil || !g.Granted {
		t.Fatalf("expected authorized discounted invoice granted, got %+v err=%v", g, err)
	}
	// Unauthorized coupon triggers refund + cancel (charge_id=0).
	fake.subs["sub_bad"] = map[string]any{
		"id": "sub_bad", "status": "active", "customer": "cus_bad",
		"current_period_start": start, "current_period_end": end,
		"metadata": map[string]any{"account_id": "acct_bad", "malibu_product": stripeUnlimitedProduct, "mode": "monthly", "promo_code": "SAVE20"},
		"items":    map[string]any{"data": []map[string]any{{"id": "si_2", "quantity": 1, "price": map[string]any{"id": "price_month"}}}},
	}
	fake.invoices["in_bad"] = map[string]any{
		"id": "in_bad", "status": "paid", "paid": true, "currency": "usd",
		"customer": "cus_bad", "subscription": "sub_bad", "payment_intent": "pi_bad",
		"billing_reason": "subscription_create",
		"subtotal":       2900, "amount_paid": 2320, "amount_due": 2320,
		"total_discount_amounts": []map[string]any{{"amount": 580}},
		"discount":               map[string]any{"coupon": map[string]any{"id": "cpn_wrong"}},
		"charge":                 map[string]any{"payment_method_details": map[string]any{"card": map[string]any{"fingerprint": "fp_bad"}}},
		"lines":                  map[string]any{"data": []map[string]any{{"amount": 2900, "quantity": 1, "proration": false, "period": map[string]any{"start": start, "end": end}, "price": map[string]any{"id": "price_month", "recurring": map[string]any{"interval": "month"}}}}},
	}
	rec = postStripeEvent(t, svc, now, "evt_inv_bad", "invoice.paid", map[string]any{"id": "in_bad"})
	if rec.Code != http.StatusOK {
		t.Fatalf("bad invoice webhook code=%d body=%s", rec.Code, rec.Body.String())
	}
	gBad, err := store.GetUnlimitedInvoiceGrant(ctx, "in_bad")
	if err != nil || gBad.Granted {
		t.Fatalf("expected unauthorized coupon NOT granted, got %+v err=%v", gBad, err)
	}
	if len(fake.refunds) != 1 || fake.refunds[0] != "pi_bad" {
		t.Fatalf("expected pi_bad refunded, got %v", fake.refunds)
	}
	// Zero-amount (100% off) discounted invoice fails closed (rejected & canceled, never active with 0 periods).
	fake.subs["sub_zero"] = map[string]any{
		"id": "sub_zero", "status": "active", "customer": "cus_zero",
		"current_period_start": start, "current_period_end": end,
		"metadata": map[string]any{"account_id": "acct_zero", "malibu_product": stripeUnlimitedProduct, "mode": "monthly", "promo_code": "SAVE20"},
		"items":    map[string]any{"data": []map[string]any{{"id": "si_3", "quantity": 1, "price": map[string]any{"id": "price_month"}}}},
	}
	fake.invoices["in_zero"] = map[string]any{
		"id": "in_zero", "status": "paid", "paid": true, "currency": "usd",
		"customer": "cus_zero", "subscription": "sub_zero", "payment_intent": "",
		"billing_reason": "subscription_create",
		"subtotal":       2900, "amount_paid": 0, "amount_due": 0,
		"total_discount_amounts": []map[string]any{{"amount": 2900}},
		"discount":               map[string]any{"coupon": map[string]any{"id": "cpn_100"}},
		"lines":                  map[string]any{"data": []map[string]any{{"amount": 2900, "quantity": 1, "proration": false, "period": map[string]any{"start": start, "end": end}, "price": map[string]any{"id": "price_month", "recurring": map[string]any{"interval": "month"}}}}},
	}
	rec = postStripeEvent(t, svc, now, "evt_inv_zero", "invoice.paid", map[string]any{"id": "in_zero"})
	if rec.Code != http.StatusOK {
		t.Fatalf("zero invoice webhook code=%d body=%s", rec.Code, rec.Body.String())
	}
	gZero, err := store.GetUnlimitedInvoiceGrant(ctx, "in_zero")
	if err != nil || !gZero.Found || gZero.Granted {
		t.Fatalf("expected zero discounted invoice recorded without grant, got %+v err=%v", gZero, err)
	}
}
