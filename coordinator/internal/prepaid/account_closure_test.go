package prepaid

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

func TestAccountClosureCancelsAndDeletesStripeCustomerWithRetry(t *testing.T) {
	var down atomic.Bool
	var calls []string
	subStatus := "past_due"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		invoice := map[string]any{"id": "in_1", "subscription": "sub_1", "status": "open", "collection_method": "charge_automatically", "amount_due": 100}
		switch {
		case down.Load():
			w.WriteHeader(http.StatusInternalServerError)
		case strings.HasPrefix(r.URL.Path, "/v1/subscriptions/"):
			if r.Method == http.MethodDelete {
				subStatus = "canceled"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "sub_1", "status": subStatus, "customer": "cus_1"})
		case r.URL.Path == "/v1/invoices":
			_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": []any{invoice}})
		case strings.HasPrefix(r.URL.Path, "/v1/invoices/"):
			_ = json.NewEncoder(w).Encode(invoice)
		default: // the customer is already gone
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "resource_missing"}})
		}
	}))
	defer srv.Close()
	svc, store, now := newTestStripeService(t, srv.URL)
	ctx := context.Background()
	if _, err := store.BindStripeCustomer(ctx, "acct_1", "cus_1", *now); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertUnlimitedSubscription(ctx, billing.UnlimitedSubscriptionWrite{
		AccountID: "acct_1", StripeSubscriptionID: "sub_1", StripeCustomerID: "cus_1", Mode: billing.UnlimitedModeMonthly,
		Status: "active", Agents: 1, PeriodStartMs: now.UnixMilli(), PeriodEndMs: now.Add(24 * time.Hour).UnixMilli(),
	}, *now); err != nil {
		t.Fatal(err)
	}
	preview := freezeCall(svc, http.MethodGet, "account-closure", "acct_1", "")
	if preview.Code != http.StatusOK || !strings.Contains(preview.Body.String(), `"subscription_active":true`) || !strings.Contains(preview.Body.String(), `"blockers":[]`) || len(calls) != 0 {
		t.Fatalf("preview: %d %s calls=%v", preview.Code, preview.Body, calls)
	}

	// Stripe is down: the account closes and its data is erased anyway.
	down.Store(true)
	rec := freezeCall(svc, http.MethodPost, "account-closure", "acct_1", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"erased":true`) || !strings.Contains(rec.Body.String(), `"complete":false`) {
		t.Fatalf("close during an outage: %d %s", rec.Code, rec.Body)
	}
	if rec := freezeCall(svc, http.MethodPost, "stripe/checkout", "acct_1", `{"amount_usd":20}`); rec.Code != http.StatusForbidden {
		t.Fatalf("checkout on a closed account: %d %s", rec.Code, rec.Body)
	}

	down.Store(false)
	calls = nil
	svc.tick(ctx)
	if len(calls) != 0 {
		t.Fatalf("retried before the backoff: %v", calls)
	}
	*now = now.Add(2 * time.Minute)
	svc.tick(ctx)
	if want := []string{
		"GET /v1/checkout/sessions", "GET /v1/subscriptions/sub_1", "DELETE /v1/subscriptions/sub_1",
		"GET /v1/invoices", "POST /v1/invoices/in_1/void", "DELETE /v1/customers/cus_1",
	}; !slices.Equal(calls, want) {
		t.Fatalf("stripe calls %v, want %v", calls, want)
	}
	if _, live, err := store.GetUnlimitedCardSubscription(ctx, "acct_1"); err != nil || live {
		t.Fatalf("subscription still live: %v %v", live, err)
	}
	calls = nil
	if rec := freezeCall(svc, http.MethodPost, "account-closure", "acct_1", ""); !strings.Contains(rec.Body.String(), `"complete":true`) || len(calls) != 0 {
		t.Fatalf("repeat: %s calls=%v", rec.Body, calls)
	}
}

func TestAccountClosureWithOpenDisputeKeepsStripeCustomer(t *testing.T) {
	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": []any{}})
	}))
	defer srv.Close()
	svc, store, now := newTestStripeService(t, srv.URL)
	ctx := context.Background()
	if _, err := store.BindStripeCustomer(ctx, "acct_1", "cus_1", *now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreditStripeDeposit(ctx, billing.StripeDepositInput{
		EventID: "evt_1", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_1",
		AccountID: "acct_1", StripeCustomerID: "cus_1", AmountCredits: 20_000_000,
	}, *now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_2", "dp_1", "pi_1", 20_000_000, *now); err != nil {
		t.Fatal(err)
	}
	rec := freezeCall(svc, http.MethodPost, "account-closure", "acct_1", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"records_held":true`) || !strings.Contains(rec.Body.String(), `"erased":false`) || !slices.Equal(calls, []string{"GET /v1/checkout/sessions"}) {
		t.Fatalf("close with a dispute: %d %s calls=%v", rec.Code, rec.Body, calls)
	}
}

func TestAccountClosureStepsRunBeforeTheErasure(t *testing.T) {
	svc, _, now := newTestStripeService(t, "http://127.0.0.1:0")
	fault := errors.New("store down")
	var ran []string
	svc.cfg.ClosureSteps = []ClosureStep{{Name: "stake", Run: func(_ context.Context, accountID string) error {
		ran = append(ran, accountID)
		return fault
	}}}
	if rec := freezeCall(svc, http.MethodPost, "account-closure", "acct_1", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"erased":false`) || !strings.Contains(rec.Body.String(), `"complete":false`) {
		t.Fatalf("a failed step must hold the erasure: %d %s", rec.Code, rec.Body)
	}
	fault = nil
	*now = now.Add(2 * time.Minute)
	svc.tick(context.Background())
	if len(ran) != 2 {
		t.Fatalf("the worker did not retry: %v", ran)
	}
	// A repeat after a restore runs the steps again.
	if rec := freezeCall(svc, http.MethodPost, "account-closure", "acct_1", ""); !strings.Contains(rec.Body.String(), `"complete":true`) || !slices.Equal(ran, []string{"acct_1", "acct_1", "acct_1"}) {
		t.Fatalf("repeat: %s ran=%v", rec.Body, ran)
	}
}

// A Stripe that accepts the call and never answers must not hold the erasure.
func TestAccountClosureErasesWhileStripeHangs(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	svc, store, now := newTestStripeService(t, srv.URL)
	svc.cfg.ClosureSteps = []ClosureStep{{Name: "stake", Run: func(ctx context.Context, _ string) error { return ctx.Err() }}}
	ctx := context.Background()
	if err := store.UpsertUnlimitedSubscription(ctx, billing.UnlimitedSubscriptionWrite{
		AccountID: "acct_1", StripeSubscriptionID: "sub_1", StripeCustomerID: "cus_1", Mode: billing.UnlimitedModeMonthly,
		Status: "active", Agents: 1, PeriodStartMs: now.UnixMilli(), PeriodEndMs: now.Add(24 * time.Hour).UnixMilli(),
	}, *now); err != nil {
		t.Fatal(err)
	}
	rec := freezeCall(svc, http.MethodPost, "account-closure", "acct_1", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"erased":true`) || !strings.Contains(rec.Body.String(), `"complete":false`) {
		t.Fatalf("close while Stripe hangs: %d %s", rec.Code, rec.Body)
	}
}

// Open checkouts of either kind end with the account. One that was just paid is
// left to its webhook, another account's stays open, and one Stripe could not
// end does not keep the others payable and is tried again.
func TestAccountClosureExpiresOpenCheckouts(t *testing.T) {
	svc, store, fake, now := newPauseService(t)
	ctx := context.Background()
	fake.page("cs_top", "cus_1", "acct_1", "payment", "open")
	fake.page("cs_plan", "cus_1", "acct_1", "subscription", "open")
	fake.page("cs_paid", "cus_1", "acct_1", "payment", "complete")
	fake.page("cs_other", "cus_2", "acct_2", "payment", "open")
	if _, err := store.ReserveCardTopUp(ctx, "r1", "acct_1", "", 20_000_000, billing.CardTopUpLimits{}, *now); err != nil {
		t.Fatal(err)
	}
	if err := store.AttachCardTopUpSession(ctx, "r1", "cs_top", billing.CardTopUpLimits{}, *now); err != nil {
		t.Fatal(err)
	}
	fake.failExpire = 1
	if rec := freezeCall(svc, http.MethodPost, "account-closure", "acct_1", ""); !strings.Contains(rec.Body.String(), `"erased":true`) || !strings.Contains(rec.Body.String(), `"complete":false`) {
		t.Fatalf("close while one page cannot be ended: %d %s", rec.Code, rec.Body)
	}
	if top, plan := fake.pages["cs_top"].status, fake.pages["cs_plan"].status; (top == "open") == (plan == "open") {
		t.Fatalf("top-up %s, plan %s: one failure must not keep the other payable", top, plan)
	}
	*now = now.Add(2 * time.Minute)
	svc.tick(ctx)
	for id, want := range map[string]string{"cs_top": "expired", "cs_plan": "expired", "cs_paid": "complete", "cs_other": "open"} {
		if got := fake.pages[id].status; got != want {
			t.Errorf("%s is %s, want %s", id, got, want)
		}
	}
	if rec := freezeCall(svc, http.MethodPost, "account-closure", "acct_1", ""); !strings.Contains(rec.Body.String(), `"complete":true`) {
		t.Fatalf("a paid checkout must not hold the closure: %s", rec.Body)
	}
}

// A subscription Stripe no longer has must not stay live in the ledger.
func TestAccountClosureEndsSubscriptionMissingAtStripe(t *testing.T) {
	svc, store, _, now := newPauseService(t)
	ctx := context.Background()
	if err := store.UpsertUnlimitedSubscription(ctx, billing.UnlimitedSubscriptionWrite{
		AccountID: "acct_1", StripeSubscriptionID: "sub_gone", StripeCustomerID: "cus_1", Mode: billing.UnlimitedModeMonthly,
		Status: "active", Agents: 1, PeriodStartMs: now.UnixMilli(), PeriodEndMs: now.Add(24 * time.Hour).UnixMilli(),
	}, *now); err != nil {
		t.Fatal(err)
	}
	if rec := freezeCall(svc, http.MethodPost, "account-closure", "acct_1", ""); !strings.Contains(rec.Body.String(), `"complete":true`) {
		t.Fatalf("close: %d %s", rec.Code, rec.Body)
	}
	if _, live, err := store.GetUnlimitedCardSubscription(ctx, "acct_1"); err != nil || live {
		t.Fatalf("subscription still live: %v %v", live, err)
	}
}

// Cards turned off while Stripe creates a top-up page: the page is ended and
// the refusal says why.
func TestCardBlockDuringTopUpCheckout(t *testing.T) {
	svc, store, fake, now := newPauseService(t)
	fake.onCreate = func() {
		if _, err := store.BlockAccountCards(context.Background(), "acct_1", "review", *now); err != nil {
			t.Error(err)
		}
	}
	rec := postCheckout(svc, "acct_1", `{"amount_usd":20}`)
	if p := fake.pages["cs_1"]; rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "card_payments_disabled") || p == nil || p.status != "expired" {
		t.Fatalf("checkout during a card block: %d %s page %+v", rec.Code, rec.Body, p)
	}
}

// A plan checkout that Stripe creates while the account is closed is ended and
// never handed out.
func TestAccountClosureEndsPlanCheckoutInFlight(t *testing.T) {
	svc, store, fake, now := newPauseService(t)
	fake.onCreate = func() {
		if _, err := store.CloseAccount(context.Background(), "acct_1", *now); err != nil {
			t.Error(err)
		}
	}
	if err := startUnlimited(svc, "acct_1"); !errors.Is(err, billing.ErrStripeAccountFrozen) {
		t.Fatalf("plan checkout during a closure: %v", err)
	}
	if p := fake.pages["cs_1"]; p == nil || p.status != "expired" {
		t.Fatalf("page %+v", p)
	}
}

// The account is closed while Stripe creates the session: the session is ended
// and never handed out.
func TestAccountClosureEndsCheckoutInFlight(t *testing.T) {
	var expired atomic.Int32
	var svc *Service
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/v1/checkout/sessions" {
			freezeCall(svc, http.MethodPost, "account-closure", "acct_1", "")
		} else if strings.HasSuffix(r.URL.Path, "/expire") {
			expired.Add(1)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "cs_1", "url": "https://checkout.stripe.com/pay/cs_1"})
	}))
	defer srv.Close()
	svc, store, now := newTestStripeService(t, srv.URL)
	if _, err := store.BindStripeCustomer(context.Background(), "acct_1", "cus_1", *now); err != nil {
		t.Fatal(err)
	}
	if rec := postCheckout(svc, "acct_1", `{"amount_usd":20}`); rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "cs_1") || expired.Load() != 1 {
		t.Fatalf("checkout during a closure: %d %s expired=%d", rec.Code, rec.Body, expired.Load())
	}
}

type fakeClosureOptionsStore struct {
	*billing.Store
	blocked bool
	gotOpts billing.CloseAccountOptions
}

func (f *fakeClosureOptionsStore) CloseAccountWithOptions(ctx context.Context, accountID string, now time.Time, opts billing.CloseAccountOptions) (billing.AccountClosure, error) {
	f.gotOpts = opts
	if f.blocked && !opts.WaiveReferralEarnings {
		return billing.AccountClosure{}, &billing.AccountClosureBlockedError{Blockers: []string{billing.ClosureBlockerAffiliateEarnings}}
	}
	return f.Store.CloseAccountWithOptions(ctx, accountID, now, opts)
}

func TestAccountClosureRefusesBlockedAndHonorsWaiver(t *testing.T) {
	svc, store, now := newTestStripeService(t, "http://127.0.0.1:0")
	ctx := context.Background()
	if _, err := store.FreezeAccount(ctx, "acct_f", "review", *now); err != nil {
		t.Fatal(err)
	}
	rec := freezeCall(svc, http.MethodPost, "account-closure", "acct_f", "")
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"account_deletion_blocked"`) || !strings.Contains(rec.Body.String(), `"account_under_review"`) {
		t.Fatalf("frozen close: %d %s", rec.Code, rec.Body)
	}
	wrapped := &fakeClosureOptionsStore{Store: store, blocked: true}
	svc.store = wrapped
	if rec := freezeCall(svc, http.MethodPost, "account-closure", "acct_a", ""); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"affiliate_earnings_unpaid"`) || wrapped.gotOpts.WaiveReferralEarnings {
		t.Fatalf("unwaived affiliate close: %d %s opts=%+v", rec.Code, rec.Body, wrapped.gotOpts)
	}
	if rec := freezeCall(svc, http.MethodPost, "account-closure", "acct_a", `{"waive_referral_earnings":true}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unbounded waiver must be refused: %d %s", rec.Code, rec.Body)
	}
	if rec := freezeCall(svc, http.MethodPost, "account-closure", "acct_a", `{"waive_referral_earnings":true,"waive_referral_max_credits":5000000}`); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"erased":true`) || !wrapped.gotOpts.WaiveReferralEarnings || wrapped.gotOpts.MaxWaivedReferralCredits == nil || *wrapped.gotOpts.MaxWaivedReferralCredits != 5_000_000 {
		t.Fatalf("waived affiliate close: %d %s opts=%+v", rec.Code, rec.Body, wrapped.gotOpts)
	}
}
