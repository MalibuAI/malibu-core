package prepaid

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/rs/zerolog"
)

func TestCardBlockLeavesOnlyCryptoTopUps(t *testing.T) {
	stripeCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		stripeCalls++
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "x_1", "url": "https://checkout.stripe.com/pay/x_1"})
	}))
	defer srv.Close()
	svc, store, now := newTestStripeService(t, srv.URL)
	ctx := context.Background()
	if _, err := store.BindStripeCustomer(ctx, "acct_1", "cus_1", *now); err != nil {
		t.Fatal(err)
	}
	credit := func(pi string) {
		t.Helper()
		if _, err := store.CreditStripeDeposit(ctx, billing.StripeDepositInput{
			EventID: "evt_" + pi, EventType: "payment_intent.succeeded", PaymentIntentID: pi,
			AccountID: "acct_1", StripeCustomerID: "cus_1", AmountCredits: 20_000_000,
		}, *now); err != nil {
			t.Fatal(err)
		}
	}
	credit("pi_1")
	balance := func() map[string]any {
		t.Helper()
		var bal map[string]any
		if err := json.Unmarshal(freezeCall(svc, http.MethodGet, "balance", "acct_1", "").Body.Bytes(), &bal); err != nil {
			t.Fatal(err)
		}
		return bal
	}
	hasCard := func(bal map[string]any) bool {
		rails, _ := json.Marshal(bal["deposit_rails"])
		listed := strings.Contains(string(rails), billing.StripeDepositRail)
		if listed != (bal["stripe_card"] != nil) {
			t.Fatalf("rails and descriptor disagree: %v", bal)
		}
		return listed
	}
	if bal := balance(); !hasCard(bal) || bal["card_payments_disabled"] != nil {
		t.Fatalf("before the block: %v", bal)
	}
	for _, a := range []string{"acct_1", "acct_new"} { // with and without a Stripe customer
		if _, err := store.BlockAccountCards(ctx, a, "crypto only", *now); err != nil {
			t.Fatal(err)
		}
		if rec := freezeCall(svc, http.MethodPost, "stripe/checkout", a, `{"amount_usd":20}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "card_payments_disabled") {
			t.Fatalf("%s checkout: %d %s", a, rec.Code, rec.Body)
		}
	}
	if stripeCalls != 0 {
		t.Fatalf("a blocked account reached Stripe %d times", stripeCalls)
	}
	if rec := freezeCall(svc, http.MethodPatch, "auto-recharge", "acct_1", `{"enabled":true}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "card_payments_disabled") {
		t.Fatalf("enable auto-recharge: %d %s", rec.Code, rec.Body)
	}
	if bal := balance(); hasCard(bal) || bal["card_payments_disabled"] != true || bal["account_frozen"] != nil || bal["available"] != "20.000000" {
		t.Fatalf("blocked balance %v", bal)
	}
	// A checkout opened before the block still credits its payment.
	credit("pi_2")
	if bal := balance(); bal["available"] != "40.000000" {
		t.Fatalf("late payment not credited: %v", bal)
	}
	if _, err := store.UnblockAccountCards(ctx, "acct_1", "ok", *now); err != nil {
		t.Fatal(err)
	}
	if bal := balance(); !hasCard(bal) || bal["card_payments_disabled"] != nil {
		t.Fatalf("after the release: %v", bal)
	}
	if rec := freezeCall(svc, http.MethodPost, "stripe/checkout", "acct_1", `{"amount_usd":20}`); rec.Code >= 400 {
		t.Fatalf("checkout after the release: %d %s", rec.Code, rec.Body)
	}
	// An open dispute is reported ahead of the block.
	if _, err := store.BlockAccountCards(ctx, "acct_1", "crypto only", *now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_dp", "dp_1", "pi_1", 5_000_000, *now); err != nil {
		t.Fatal(err)
	}
	if rec := freezeCall(svc, http.MethodPost, "stripe/checkout", "acct_1", `{"amount_usd":20}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "stripe_account_frozen") {
		t.Fatalf("disputed and blocked checkout: %d %s", rec.Code, rec.Body)
	}
}

func TestCardBlockOnUnlimitedSubscription(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()
	end := now.Add(30 * 24 * time.Hour)
	fake.addSub("sub_m", "acct_m", "monthly", "active", 1, *now, end)
	fake.addInvoice("in_m1", "sub_m", "acct_m", "pi_m1", "subscription_create", "fp_m", billing.UnlimitedMonthlyCentsPerSeat, 1, *now, end)
	if rec := postStripeEvent(t, svc, *now, "evt_m1", "invoice.paid", map[string]any{"id": "in_m1"}); rec.Code != http.StatusOK {
		t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
	}
	if _, err := store.BlockAccountCards(ctx, "acct_m", "crypto only", *now); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	svc.cfg.Logger = zerolog.New(&logs)
	fake.addSub("sub_late", "acct_late", "monthly", "active", 1, *now, end)
	fake.addInvoice("in_late", "sub_late", "acct_late", "pi_late", "subscription_create", "fp_late", billing.UnlimitedMonthlyCentsPerSeat, 1, *now, end)
	if _, err := store.BlockAccountCards(ctx, "acct_late", "crypto only", *now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FreezeAccount(ctx, "acct_late", "review", *now); err != nil { // a freeze must not hide the warning
		t.Fatal(err)
	}
	if rec := postStripeEvent(t, svc, *now, "evt_late", "invoice.paid", map[string]any{"id": "in_late"}); rec.Code != http.StatusOK {
		t.Fatalf("late checkout %d %s", rec.Code, rec.Body)
	}
	if !strings.Contains(logs.String(), "card payments off") || !strings.Contains(logs.String(), "sub_late") {
		t.Fatalf("a subscription paid after the block must be logged: %s", logs.String())
	}
	if _, err := svc.ChangeUnlimitedSeats(ctx, "acct_m", 2); !errors.Is(err, billing.ErrStripeCardsDisabled) {
		t.Fatalf("seat increase: %v", err)
	}
	if st, err := store.AccountCardBlockStatusFor(ctx, "acct_m"); err != nil || !st.CardsBlocked || !st.LiveCardSubscription {
		t.Fatalf("status must show the live subscription: %+v %v", st, err)
	}
	*now = end
	fake.addSub("sub_m", "acct_m", "monthly", "active", 1, end, end.Add(30*24*time.Hour))
	fake.addDraftRenewal("in_m2", "sub_m", "acct_m", billing.UnlimitedMonthlyCentsPerSeat, end, end.Add(30*24*time.Hour))
	if rec := postStripeEvent(t, svc, *now, "evt_c1", "invoice.created", map[string]any{"id": "in_m2"}); rec.Code != http.StatusOK {
		t.Fatalf("invoice.created %d %s", rec.Code, rec.Body)
	}
	if f, p := fake.invoiceCalls(); f != 0 || p != 0 {
		t.Fatalf("blocked account charged early: finalize=%d pay=%d", f, p)
	}
	if err := svc.CancelUnlimited(ctx, "acct_m"); err != nil {
		t.Fatalf("a blocked account may still cancel: %v", err)
	}
	if st, err := store.AccountCardBlockStatusFor(ctx, "acct_m"); err != nil || st.LiveCardSubscription || !st.CardSubscriptionEnding {
		t.Fatalf("status after the cancel: %+v %v", st, err)
	}
}

func TestAutoRechargeRechecksCardBlockBeforeCharge(t *testing.T) {
	var store *billing.Store
	var now *time.Time
	charges := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/payment_intents" {
			charges++
			for _, a := range []string{"acct_1", "acct_2"} { // blocked during the first charge
				if _, err := store.BlockAccountCards(context.Background(), a, "crypto only", *now); err != nil {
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
	// While blocked, auto-recharge that is already on can be turned off but not edited.
	if rec := freezeCall(svc, http.MethodPatch, "auto-recharge", "acct_2", `{"trigger_usd":60}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "card_payments_disabled") {
		t.Fatalf("edit while blocked: %d %s", rec.Code, rec.Body)
	}
	if rec := freezeCall(svc, http.MethodPatch, "auto-recharge", "acct_2", `{"enabled":false}`); rec.Code != http.StatusOK {
		t.Fatalf("turn off while blocked: %d %s", rec.Code, rec.Body)
	}
}

// unreadableCardBlocks is a store whose card block state cannot be read.
type unreadableCardBlocks struct{ *billing.Store }

func (unreadableCardBlocks) CardPaymentsAllowed(context.Context, string) error {
	return errors.New("db down")
}

func (unreadableCardBlocks) AccountCardsBlocked(context.Context, string) (bool, error) {
	return false, errors.New("db down")
}

func TestUnreadableCardBlockChargesNoCard(t *testing.T) {
	stripeCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		stripeCalls++
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "x_1", "status": "succeeded"})
	}))
	defer srv.Close()
	svc, store, now := newTestStripeService(t, srv.URL)
	ctx := context.Background()
	if _, err := store.BindStripeCustomer(ctx, "acct_1", "cus_1", *now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreditStripeDeposit(ctx, billing.StripeDepositInput{
		EventID: "evt_1", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_1", Source: "checkout",
		AccountID: "acct_1", StripeCustomerID: "cus_1", AmountCredits: 1_000_000, SavePaymentMethod: true, PaymentMethodID: "pm_1",
	}, *now); err != nil {
		t.Fatal(err)
	}
	on := true
	if _, err := store.PatchAutoRechargeSettings(ctx, "acct_1", billing.AutoRechargePatch{Enabled: &on}, svc.stripeAutoRechargeLimits(), *now); err != nil {
		t.Fatal(err)
	}
	broken := unreadableCardBlocks{store}
	svc.store = broken
	if rec := freezeCall(svc, http.MethodPost, "stripe/checkout", "acct_1", `{"amount_usd":20}`); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("checkout: %d %s", rec.Code, rec.Body)
	}
	svc.reconcileAutoRecharges(ctx, broken)
	if stripeCalls != 0 {
		t.Fatalf("reached Stripe %d times without a readable card block", stripeCalls)
	}
	rec := freezeCall(svc, http.MethodGet, "balance", "acct_1", "")
	if body := rec.Body.String(); rec.Code != http.StatusOK || !strings.Contains(body, `"available":"1.000000"`) || strings.Contains(body, "stripe_card") || strings.Contains(body, "card_payments_disabled") {
		t.Fatalf("balance: %d %s", rec.Code, body)
	}
	// The same recharge is due once the state is readable again.
	*now = now.Add(time.Hour)
	svc.store = store
	svc.reconcileAutoRecharges(ctx, store)
	if stripeCalls != 1 {
		t.Fatalf("recharge after recovery: %d calls", stripeCalls)
	}
}

type unreadableCardBlockUnlimited struct {
	*billing.Store
}

func (unreadableCardBlockUnlimited) AccountCardsBlocked(context.Context, string) (bool, error) {
	return false, errors.New("db down")
}

func TestUnreadableCardBlockKeepsGrantedPaidInvoice(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	end := now.Add(30 * 24 * time.Hour)
	fake.addSub("sub_u", "acct_u", "monthly", "active", 1, *now, end)
	fake.addInvoice("in_u1", "sub_u", "acct_u", "pi_u1", "subscription_create", "fp_u", billing.UnlimitedMonthlyCentsPerSeat, 1, *now, end)
	var logs bytes.Buffer
	svc.cfg.Logger = zerolog.New(&logs)
	svc.store = unreadableCardBlockUnlimited{store}
	rec := postStripeEvent(t, svc, *now, "evt_u1", "invoice.paid", map[string]any{"id": "in_u1"})
	if rec.Code != http.StatusOK {
		t.Fatalf("unreadable card block must not fail a granted invoice.paid webhook: %d %s", rec.Code, rec.Body)
	}
	if !strings.Contains(logs.String(), "keeping granted subscription payment") {
		t.Fatalf("expected warning log when card block lookup fails: %s", logs.String())
	}
	grant, err := store.GetUnlimitedInvoiceGrant(context.Background(), "in_u1")
	if err != nil || !grant.Found || !grant.Granted {
		t.Fatalf("grant must stand: %+v %v", grant, err)
	}
}
