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
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
		switch {
		case down.Load():
			w.WriteHeader(http.StatusInternalServerError)
		case strings.HasPrefix(r.URL.Path, "/v1/subscriptions/"):
			_ = json.NewEncoder(w).Encode(map[string]any{"id": "sub_1", "status": "canceled", "customer": "cus_1", "canceled_at": 1})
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
	if want := []string{"DELETE /v1/subscriptions/sub_1", "DELETE /v1/customers/cus_1"}; !slices.Equal(calls, want) {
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
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.Method+" "+r.URL.Path)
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
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"records_held":true`) || !strings.Contains(rec.Body.String(), `"erased":false`) || len(calls) != 0 {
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

// Unpaid top-up checkouts end with the account; one that was just paid is left
// to its webhook, and one Stripe could not end is tried again.
func TestAccountClosureExpiresOpenCheckouts(t *testing.T) {
	status := map[string]string{"cs_1": "open", "cs_2": "complete"}
	var down atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, expire := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/v1/checkout/sessions/"), "/expire")
		switch {
		case down.Load():
			w.WriteHeader(http.StatusInternalServerError)
		case expire && status[id] != "open":
			w.WriteHeader(http.StatusBadRequest)
		default:
			if expire {
				status[id] = "expired"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "status": status[id]})
		}
	}))
	defer srv.Close()
	svc, store, now := newTestStripeService(t, srv.URL)
	ctx := context.Background()
	for _, id := range []string{"1", "2"} {
		if _, err := store.ReserveCardTopUp(ctx, "r"+id, "acct_1", "", 20_000_000, billing.CardTopUpLimits{}, *now); err != nil {
			t.Fatal(err)
		}
		if err := store.AttachCardTopUpSession(ctx, "r"+id, "cs_"+id, billing.CardTopUpLimits{}, *now); err != nil {
			t.Fatal(err)
		}
	}
	down.Store(true)
	if rec := freezeCall(svc, http.MethodPost, "account-closure", "acct_1", ""); !strings.Contains(rec.Body.String(), `"erased":true`) || !strings.Contains(rec.Body.String(), `"complete":false`) {
		t.Fatalf("close during an outage: %d %s", rec.Code, rec.Body)
	}
	down.Store(false)
	*now = now.Add(2 * time.Minute)
	svc.tick(ctx)
	if status["cs_1"] != "expired" || status["cs_2"] != "complete" {
		t.Fatalf("sessions %v", status)
	}
	open, err := store.ClosureOpenCheckouts(ctx, "acct_1", *now)
	if err != nil || len(open) != 1 || open[0].CheckoutSessionID != "cs_2" {
		t.Fatalf("still open %+v err=%v", open, err)
	}
	if rec := freezeCall(svc, http.MethodPost, "account-closure", "acct_1", ""); !strings.Contains(rec.Body.String(), `"complete":true`) {
		t.Fatalf("a paid checkout must not hold the closure: %s", rec.Body)
	}
}

// The account is closed while Stripe creates the session: the session is ended
// and never handed out.
func TestAccountClosureEndsCheckoutInFlight(t *testing.T) {
	var expired atomic.Int32
	var svc *Service
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/checkout/sessions" {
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

// A checkout that cannot be ended must not leave the others payable.
func TestAccountClosureExpiresTheOtherCheckouts(t *testing.T) {
	var expired atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "cs_2") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		expired.Store(true)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "cs_2", "status": "expired"})
	}))
	defer srv.Close()
	svc, store, now := newTestStripeService(t, srv.URL)
	ctx := context.Background()
	for _, id := range []string{"1", "2"} {
		if _, err := store.ReserveCardTopUp(ctx, "r"+id, "acct_1", "", 20_000_000, billing.CardTopUpLimits{}, *now); err != nil {
			t.Fatal(err)
		}
		if err := store.AttachCardTopUpSession(ctx, "r"+id, "cs_"+id, billing.CardTopUpLimits{}, *now); err != nil {
			t.Fatal(err)
		}
	}
	if rec := freezeCall(svc, http.MethodPost, "account-closure", "acct_1", ""); !strings.Contains(rec.Body.String(), `"complete":false`) {
		t.Fatalf("close: %d %s", rec.Code, rec.Body)
	}
	open, err := store.ClosureOpenCheckouts(ctx, "acct_1", *now)
	if err != nil || !expired.Load() || len(open) != 1 || open[0].CheckoutSessionID != "cs_1" {
		t.Fatalf("expired=%v still open %+v err=%v", expired.Load(), open, err)
	}
}
