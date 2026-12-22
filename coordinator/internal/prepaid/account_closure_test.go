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
