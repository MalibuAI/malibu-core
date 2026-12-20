package prepaid

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/rs/zerolog"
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

func TestUnlimitedRenewalAndSeatInvoiceIgnorePermanentPromoMetadata(t *testing.T) {
	ctx := context.Background()
	fake := newFakeUnlimitedStripe()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	rl, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "billing.sqlite"))
	if err != nil {
		t.Fatalf("requestlog.Open: %v", err)
	}
	t.Cleanup(func() { _ = rl.Close() })
	db := rl.DB()
	store, err := billing.NewStore(db)
	if err != nil {
		t.Fatalf("billing.NewStore: %v", err)
	}
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled, cfg.RevocationEnabled, cfg.TrialEnabled, cfg.AnnualEnabled = true, true, true, true
	store.SetUnlimitedPlanConfig(cfg)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	svc := New(Config{
		GatewayServiceToken: "gw-secret",
		Stripe: StripeConfig{
			SecretKey: "sk_test_123456", WebhookSecret: "whsec_test_secret_123", APIBaseURL: srv.URL,
			MinTopUpCredits: 9_000_000, MaxTopUpCredits: 500_000_000, AutoRechargeMaxMonthlyCapCredits: 10_000_000_000,
			WebhookTolerance:        300 * time.Second,
			UnlimitedMonthlyPriceID: "price_month", UnlimitedAnnualPriceID: "price_year", UnlimitedTrialFeePriceID: "price_trial", UnlimitedPortalConfigurationID: "bpc_test",
		},
		Logger: zerolog.Nop(),
	}, store)
	svc.now = func() time.Time { return now }
	if _, err := store.CreatePromoCode(ctx, billing.CreatePromoCodeInput{
		Code: "SAVE20", Kind: billing.PromoKindStripePercentOff, DiscountBps: 2000,
		StripeCouponID: "cpn_save20",
	}, now); err != nil {
		t.Fatalf("create promo: %v", err)
	}
	start := now.Unix()
	end := now.Add(30 * 24 * time.Hour).Unix()
	renStart := end
	renEnd := now.Add(60 * 24 * time.Hour).Unix()
	// Subscription carries permanent promo_code & promo_reservation_id in metadata.
	fake.subs["sub_perm"] = map[string]any{
		"id": "sub_perm", "status": "active", "customer": "cus_perm",
		"current_period_start": start, "current_period_end": end,
		"metadata": map[string]any{
			"account_id": "acct_perm", "malibu_product": stripeUnlimitedProduct,
			"mode": "monthly", "promo_code": "SAVE20", "promo_reservation_id": "999",
		},
		"items": map[string]any{"data": []map[string]any{{"id": "si_perm", "quantity": 1, "price": map[string]any{"id": "price_month"}}}},
	}
	// Initial discounted subscription_create invoice grants.
	fake.invoices["in_perm_1"] = map[string]any{
		"id": "in_perm_1", "status": "paid", "paid": true, "currency": "usd",
		"customer": "cus_perm", "subscription": "sub_perm", "payment_intent": "pi_perm_1",
		"billing_reason": "subscription_create",
		"subtotal":       2900, "amount_paid": 2320, "amount_due": 2320,
		"total_discount_amounts": []map[string]any{{"amount": 580}},
		"discount":               map[string]any{"coupon": map[string]any{"id": "cpn_save20"}},
		"charge":                 map[string]any{"payment_method_details": map[string]any{"card": map[string]any{"fingerprint": "fp_perm"}}},
		"lines":                  map[string]any{"data": []map[string]any{{"amount": 2900, "quantity": 1, "proration": false, "period": map[string]any{"start": start, "end": end}, "price": map[string]any{"id": "price_month", "recurring": map[string]any{"interval": "month"}}}}},
	}
	if rec := postStripeEvent(t, svc, now, "evt_perm_1", "invoice.paid", map[string]any{"id": "in_perm_1"}); rec.Code != http.StatusOK {
		t.Fatalf("initial discounted invoice failed: %d %s", rec.Code, rec.Body.String())
	}
	// Full-price renewal (subscription_cycle, discount=0) MUST succeed despite st.Metadata["promo_code"].
	fake.subs["sub_perm"]["current_period_start"] = renStart
	fake.subs["sub_perm"]["current_period_end"] = renEnd
	fake.invoices["in_perm_ren"] = map[string]any{
		"id": "in_perm_ren", "status": "paid", "paid": true, "currency": "usd",
		"customer": "cus_perm", "subscription": "sub_perm", "payment_intent": "pi_perm_ren",
		"billing_reason": "subscription_cycle",
		"subtotal":       2900, "amount_paid": 2900, "amount_due": 2900,
		"charge": map[string]any{"payment_method_details": map[string]any{"card": map[string]any{"fingerprint": "fp_perm"}}},
		"lines":  map[string]any{"data": []map[string]any{{"amount": 2900, "quantity": 1, "proration": false, "period": map[string]any{"start": renStart, "end": renEnd}, "price": map[string]any{"id": "price_month", "recurring": map[string]any{"interval": "month"}}}}},
	}
	if rec := postStripeEvent(t, svc, now, "evt_perm_ren", "invoice.paid", map[string]any{"id": "in_perm_ren"}); rec.Code != http.StatusOK {
		t.Fatalf("full-price renewal failed: %d %s", rec.Code, rec.Body.String())
	}
	if g, err := store.GetUnlimitedInvoiceGrant(ctx, "in_perm_ren"); err != nil || !g.Granted {
		t.Fatalf("expected renewal granted, got %+v err=%v", g, err)
	}
	var renPromo string
	if err := db.QueryRow(`SELECT promo_code FROM unlimited_subscription_invoices WHERE stripe_invoice_id='in_perm_ren'`).Scan(&renPromo); err != nil {
		t.Fatalf("read renewal promo_code: %v", err)
	}
	if renPromo != "" {
		t.Fatalf("renewal invoice must not inherit promo_code, got %q", renPromo)
	}
	// Seat upgrade invoice (subscription_update) must also clear promo_code.
	fake.invoices["in_perm_seat"] = map[string]any{
		"id": "in_perm_seat", "status": "paid", "paid": true, "currency": "usd",
		"customer": "cus_perm", "subscription": "sub_perm", "payment_intent": "pi_perm_seat",
		"billing_reason": "subscription_update",
		"subtotal":       2900, "amount_paid": 2900, "amount_due": 2900,
		"charge": map[string]any{"payment_method_details": map[string]any{"card": map[string]any{"fingerprint": "fp_perm"}}},
		"lines": map[string]any{"data": []map[string]any{
			{"amount": 2900, "quantity": 2, "proration": true, "period": map[string]any{"start": renStart, "end": renEnd}, "price": map[string]any{"id": "price_month", "recurring": map[string]any{"interval": "month"}}},
		}},
	}
	if rec := postStripeEvent(t, svc, now, "evt_perm_seat", "invoice.paid", map[string]any{"id": "in_perm_seat"}); rec.Code != http.StatusOK {
		t.Fatalf("seat invoice failed: %d %s", rec.Code, rec.Body.String())
	}
	var seatPromo string
	if err := db.QueryRow(`SELECT promo_code FROM unlimited_subscription_invoices WHERE stripe_invoice_id='in_perm_seat'`).Scan(&seatPromo); err != nil {
		t.Fatalf("read seat promo_code: %v", err)
	}
	if seatPromo != "" {
		t.Fatalf("seat invoice must not inherit promo_code, got %q", seatPromo)
	}
}

type failingBindPromoStore struct {
	*billing.Store
	bindErr error
}

func (f failingBindPromoStore) BindPromoReservationSession(context.Context, int64, string, time.Time) error {
	return f.bindErr
}

func TestUnlimitedCheckoutIdempotencyRetryAndBindFailureFailsClosed(t *testing.T) {
	ctx := context.Background()
	svc, store, fake, nowPtr := newUnlimitedTestService(t)
	now := *nowPtr
	fake.coupons["cpn_save20"] = map[string]any{
		"id": "cpn_save20", "valid": true, "duration": "once", "percent_off": 20,
	}
	if _, err := store.CreatePromoCode(ctx, billing.CreatePromoCodeInput{
		Code: "SAVE20", Kind: billing.PromoKindStripePercentOff, DiscountBps: 2000,
		StripeCouponID: "cpn_save20",
	}, now); err != nil {
		t.Fatalf("create promo: %v", err)
	}
	// Same Idempotency-Key retries reuse the exact same reservation ID AND expires_at even when clock advances.
	r1, err := svc.CreateUnlimitedCheckout(ctx, UnlimitedCheckoutRequest{
		AccountID: "acct_retry", Mode: billing.UnlimitedModeMonthly, Seats: 1,
		PromoCode: "SAVE20", IdempotencyKey: "same-key",
		SuccessURL: "https://malibu.tech/ok", CancelURL: "https://malibu.tech/cancel",
	})
	if err != nil {
		t.Fatalf("first checkout: %v", err)
	}
	*nowPtr = now.Add(10 * time.Second)
	r2, err := svc.CreateUnlimitedCheckout(ctx, UnlimitedCheckoutRequest{
		AccountID: "acct_retry", Mode: billing.UnlimitedModeMonthly, Seats: 1,
		PromoCode: "SAVE20", IdempotencyKey: "same-key",
		SuccessURL: "https://malibu.tech/ok", CancelURL: "https://malibu.tech/cancel",
	})
	if err != nil || r2.SessionID != r1.SessionID {
		t.Fatalf("retry checkout got (%+v, %v) want session %q", r2, err, r1.SessionID)
	}
	forms := fake.forms["POST /v1/checkout/sessions"]
	if len(forms) != 2 {
		t.Fatalf("expected 2 checkout calls, got %d", len(forms))
	}
	if forms[0].Get("subscription_data[metadata][promo_reservation_id]") != forms[1].Get("subscription_data[metadata][promo_reservation_id]") {
		t.Fatalf("retry changed promo_reservation_id: %q vs %q",
			forms[0].Get("subscription_data[metadata][promo_reservation_id]"),
			forms[1].Get("subscription_data[metadata][promo_reservation_id]"))
	}
	if forms[0].Get("expires_at") != forms[1].Get("expires_at") {
		t.Fatalf("retry changed expires_at: %q vs %q", forms[0].Get("expires_at"), forms[1].Get("expires_at"))
	}
	// Transient Stripe 5xx/network error must NOT release the reservation, so retry reuses it.
	fake.failCheckout = http.StatusServiceUnavailable
	if _, err := svc.CreateUnlimitedCheckout(ctx, UnlimitedCheckoutRequest{
		AccountID: "acct_5xx", Mode: billing.UnlimitedModeMonthly, Seats: 1,
		PromoCode: "SAVE20", IdempotencyKey: "key-5xx",
		SuccessURL: "https://malibu.tech/ok", CancelURL: "https://malibu.tech/cancel",
	}); err == nil {
		t.Fatal("expected 503 checkout error")
	}
	fake.failCheckout = 0
	if _, err := svc.CreateUnlimitedCheckout(ctx, UnlimitedCheckoutRequest{
		AccountID: "acct_5xx", Mode: billing.UnlimitedModeMonthly, Seats: 1,
		PromoCode: "SAVE20", IdempotencyKey: "key-5xx",
		SuccessURL: "https://malibu.tech/ok", CancelURL: "https://malibu.tech/cancel",
	}); err != nil {
		t.Fatalf("retry after 503 failed: %v", err)
	}
	forms = fake.forms["POST /v1/checkout/sessions"]
	if len(forms) != 4 {
		t.Fatalf("expected 4 checkout calls, got %d", len(forms))
	}
	if forms[2].Get("subscription_data[metadata][promo_reservation_id]") != forms[3].Get("subscription_data[metadata][promo_reservation_id]") {
		t.Fatalf("5xx retry must reuse reservation ID: %q vs %q",
			forms[2].Get("subscription_data[metadata][promo_reservation_id]"),
			forms[3].Get("subscription_data[metadata][promo_reservation_id]"))
	}
	// BindPromoReservationSession failure fails closed (never returns 200 OK with untracked URL).
	svc.store = failingBindPromoStore{Store: store, bindErr: errors.New("db busy")}
	if _, err := svc.CreateUnlimitedCheckout(ctx, UnlimitedCheckoutRequest{
		AccountID: "acct_bindfail", Mode: billing.UnlimitedModeMonthly, Seats: 1,
		PromoCode: "SAVE20", IdempotencyKey: "bind-fail-key",
		SuccessURL: "https://malibu.tech/ok", CancelURL: "https://malibu.tech/cancel",
	}); err == nil {
		t.Fatal("expected BindPromoReservationSession error to fail closed")
	}

	// isDefinitiveStripeRejection excludes transient/ambiguous 4xx statuses and idempotency errors.
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"400_invalid", &stripeAPIError{HTTPStatus: http.StatusBadRequest, Type: "invalid_request_error"}, true},
		{"400_idempotency", &stripeAPIError{HTTPStatus: http.StatusBadRequest, Type: "idempotency_error"}, false},
		{"408_timeout", &stripeAPIError{HTTPStatus: http.StatusRequestTimeout}, false},
		{"409_conflict", &stripeAPIError{HTTPStatus: http.StatusConflict, Code: "idempotency_key_in_use"}, false},
		{"429_rate_limit", &stripeAPIError{HTTPStatus: http.StatusTooManyRequests}, false},
		{"500_server", &stripeAPIError{HTTPStatus: http.StatusInternalServerError}, false},
	} {
		if got := isDefinitiveStripeRejection(tc.err); got != tc.want {
			t.Fatalf("isDefinitiveStripeRejection(%s)=%v want %v", tc.name, got, tc.want)
		}
	}
}
