package prepaid

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

func freezeCall(svc *Service, method, path, account, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, Prefix+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set(AccountIDHeader, account)
	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	return rec
}

func TestEarlyFraudWarningFreezesAccount(t *testing.T) {
	stripeCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		stripeCalls++
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "x_1", "url": "https://checkout.stripe.com/pay/x_1"})
	}))
	defer srv.Close()
	svc, store, now := newTestStripeService(t, srv.URL)
	ctx := context.Background()
	const typ = "radar.early_fraud_warning.created"
	warning := map[string]any{"id": "issfr_1", "charge": "ch_1", "payment_intent": "pi_1", "fraud_type": "made_with_stolen_card", "actionable": true}

	// The payment is not recorded yet: Stripe retries.
	if rec := postStripeEvent(t, svc, *now, "evt_w0", typ, warning); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unknown payment: %d %s", rec.Code, rec.Body)
	}
	if rec := postStripeEvent(t, svc, *now, "evt_nopi", typ, map[string]any{"id": "issfr_0", "charge": "ch_0", "payment_intent": nil}); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ignored":true`) {
		t.Fatalf("warning without payment intent: %d %s", rec.Code, rec.Body)
	}
	if _, err := store.BindStripeCustomer(ctx, "acct_1", "cus_1", *now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreditStripeDeposit(ctx, billing.StripeDepositInput{
		EventID: "evt_1", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_1",
		AccountID: "acct_1", StripeCustomerID: "cus_1", AmountCredits: 20_000_000,
	}, *now); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the retry, then a redelivery
		rec := postStripeEvent(t, svc, *now, "evt_w0", typ, warning)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"account_id":"acct_1"`) || !strings.Contains(rec.Body.String(), `"recheck_free_tier":true`) {
			t.Fatalf("warning: %d %s", rec.Code, rec.Body)
		}
	}
	var bal map[string]any
	if err := json.Unmarshal(freezeCall(svc, http.MethodGet, "balance", "acct_1", "").Body.Bytes(), &bal); err != nil {
		t.Fatal(err)
	}
	if bal["available"] != "0.000000" || bal["paid"] != "20.000000" || bal["account_frozen"] != true || bal["stripe_dispute_frozen"] != nil {
		t.Fatalf("frozen balance body %v", bal)
	}
	if rec := freezeCall(svc, http.MethodPost, "stripe/checkout", "acct_1", `{"amount_usd":20}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "stripe_account_frozen") {
		t.Fatalf("checkout while frozen: %d %s", rec.Code, rec.Body)
	}
	if _, err := store.UnfreezeAccount(ctx, "acct_1", "verified", 0, *now); err != nil {
		t.Fatal(err)
	}
	if rec := postStripeEvent(t, svc, *now, "evt_w0", typ, warning); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "revoke_free_tier") {
		t.Fatalf("redelivery after release: %d %s", rec.Code, rec.Body)
	}
	if stripeCalls != 0 {
		t.Fatalf("a frozen account reached Stripe %d times", stripeCalls)
	}

	// No Stripe customer yet: refused before one is created.
	if _, err := store.FreezeAccount(ctx, "acct_new", "review", *now); err != nil {
		t.Fatal(err)
	}
	if rec := freezeCall(svc, http.MethodPost, "stripe/checkout", "acct_new", `{"amount_usd":20}`); rec.Code != http.StatusForbidden || stripeCalls != 0 {
		t.Fatalf("checkout without customer: %d %s calls=%d", rec.Code, rec.Body, stripeCalls)
	}
	if _, err := store.UnfreezeAccount(ctx, "acct_new", "ok", 0, *now); err != nil {
		t.Fatal(err)
	}
	if rec := freezeCall(svc, http.MethodPost, "stripe/checkout", "acct_new", `{"amount_usd":20}`); rec.Code >= 400 {
		t.Fatalf("checkout after unfreeze: %d %s", rec.Code, rec.Body)
	}
}

func TestEarlyFraudWarningOnUnlimitedSubscription(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()
	end := now.Add(30 * 24 * time.Hour)
	fake.addSub("sub_m", "acct_m", "monthly", "active", 1, *now, end)
	fake.addInvoice("in_m1", "sub_m", "acct_m", "pi_m1", "subscription_create", "fp_m", billing.UnlimitedMonthlyCentsPerSeat, 1, *now, end)
	if rec := postStripeEvent(t, svc, *now, "evt_m1", "invoice.paid", map[string]any{"id": "in_m1"}); rec.Code != http.StatusOK {
		t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
	}
	if rec := postStripeEvent(t, svc, *now, "evt_w", "radar.early_fraud_warning.created", map[string]any{"id": "issfr_m", "payment_intent": "pi_m1"}); rec.Code != http.StatusOK {
		t.Fatalf("warning %d %s", rec.Code, rec.Body)
	}
	_, err := store.AdmitRoutedHold(ctx, billing.RoutedHoldAdmission{
		AccountID: "acct_m", RequestID: "r1", Model: billing.UnlimitedModel, NormalizedModel: billing.UnlimitedModel, Funding: billing.RoutedFundingPrepaid,
		MaxPromptTokens: 10, MaxOutputTokens: 10, PromptRatePerMtok: 1_000_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000, Now: *now,
	})
	if !errors.Is(err, billing.ErrRoutedInsufficientPrepaid) {
		t.Fatalf("frozen Unlimited request: %v", err)
	}
	if _, err := svc.ChangeUnlimitedSeats(ctx, "acct_m", 2); !errors.Is(err, billing.ErrStripeAccountFrozen) {
		t.Fatalf("seat increase while frozen: %v", err)
	}
	if st, err := store.AccountFreezeStatusFor(ctx, "acct_m"); err != nil || !st.Frozen || !st.LiveCardSubscription {
		t.Fatalf("status %+v %v", st, err)
	}
	// Our early renewal charge is skipped; Stripe's own schedule is untouched.
	*now = end
	fake.addSub("sub_m", "acct_m", "monthly", "active", 1, end, end.Add(30*24*time.Hour))
	fake.addDraftRenewal("in_m2", "sub_m", "acct_m", billing.UnlimitedMonthlyCentsPerSeat, end, end.Add(30*24*time.Hour))
	renew := func(id string) (int, int) {
		t.Helper()
		if rec := postStripeEvent(t, svc, *now, id, "invoice.created", map[string]any{"id": "in_m2"}); rec.Code != http.StatusOK {
			t.Fatalf("invoice.created %d %s", rec.Code, rec.Body)
		}
		return fake.invoiceCalls()
	}
	if f, p := renew("evt_c1"); f != 0 || p != 0 {
		t.Fatalf("frozen account charged early: finalize=%d pay=%d", f, p)
	}
	if _, err := store.UnfreezeAccount(ctx, "acct_m", "ok", 0, *now); err != nil {
		t.Fatal(err)
	}
	if f, p := renew("evt_c2"); f != 1 || p != 1 {
		t.Fatalf("renewal after release: finalize=%d pay=%d", f, p)
	}
	if _, err := store.FreezeAccount(ctx, "acct_m", "again", *now); err != nil {
		t.Fatal(err)
	}
	if err := svc.CancelUnlimited(ctx, "acct_m"); err != nil {
		t.Fatalf("a frozen account may still cancel: %v", err)
	}
}

func TestAutoRechargeRechecksFreezeBeforeEachCharge(t *testing.T) {
	var store *billing.Store
	var now *time.Time
	charges := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/payment_intents" {
			charges++
			// Both claimed accounts are frozen during the first charge.
			for _, a := range []string{"acct_1", "acct_2"} {
				if _, err := store.FreezeAccount(context.Background(), a, "review", *now); err != nil {
					t.Error(err)
				}
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "pi_auto", "status": "succeeded", "amount_received": 2500, "currency": "usd"})
	}))
	defer srv.Close()
	var svc *Service
	svc, store, now = newTestStripeService(t, srv.URL)
	ctx := context.Background()
	on, monthly := true, int64(200_000_000)
	for _, a := range []string{"1", "2"} {
		if _, err := store.BindStripeCustomer(ctx, "acct_"+a, "cus_"+a, *now); err != nil {
			t.Fatal(err)
		}
		if _, err := store.CreditStripeDeposit(ctx, billing.StripeDepositInput{
			EventID: "evt_" + a, EventType: "payment_intent.succeeded", PaymentIntentID: "pi_" + a, Source: "checkout",
			AccountID: "acct_" + a, StripeCustomerID: "cus_" + a, AmountCredits: 1_000_000, SavePaymentMethod: true, PaymentMethodID: "pm_" + a,
		}, *now); err != nil {
			t.Fatal(err)
		}
		if _, err := store.PatchAutoRechargeSettings(ctx, "acct_"+a, billing.AutoRechargePatch{Enabled: &on, MonthlyCapCredits: &monthly}, svc.stripeAutoRechargeLimits(), *now); err != nil {
			t.Fatal(err)
		}
	}
	svc.reconcileAutoRecharges(ctx, store)
	if charges != 1 {
		t.Fatalf("charges=%d, want only the one already under way", charges)
	}
}
