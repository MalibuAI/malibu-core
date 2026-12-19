package prepaid

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// startGrantedTrial grants a one-day card trial on acct_t (subscription
// sub_t), then moves the clock to the trial end, where Stripe turns the
// subscription active and creates the first renewal invoice as a draft.
func startGrantedTrial(t *testing.T) (*Service, *billing.Store, *fakeUnlimitedStripe, *time.Time, time.Time) {
	t.Helper()
	svc, store, fake, now := newUnlimitedTestService(t)
	trialEnd := now.Add(24 * time.Hour)
	fake.addSub("sub_t", "acct_t", "trial", "trialing", 1, *now, trialEnd)
	fake.addInvoice("in_trial", "sub_t", "acct_t", "pi_trial", "trial", "fp_t", billing.UnlimitedTrialFeeCents, 1, *now, trialEnd)
	if rec := postStripeEvent(t, svc, *now, "evt_trial_paid", "invoice.paid", map[string]any{"id": "in_trial"}); rec.Code != 200 {
		t.Fatalf("trial invoice.paid %d %s", rec.Code, rec.Body)
	}
	if st, err := store.GetUnlimitedStatus(context.Background(), "acct_t", *now); err != nil || !st.Active || !st.TrialActive {
		t.Fatalf("trial not granted: %+v %v", st, err)
	}
	*now = trialEnd
	periodEnd := trialEnd.Add(30 * 24 * time.Hour)
	fake.mu.Lock()
	sub := fake.subs["sub_t"]
	sub["status"], sub["current_period_start"], sub["current_period_end"] = "active", trialEnd.Unix(), periodEnd.Unix()
	fake.mu.Unlock()
	fake.addDraftRenewal("in_renew", "sub_t", "acct_t", billing.UnlimitedMonthlyCentsPerSeat, trialEnd, periodEnd)
	return svc, store, fake, now, periodEnd
}

func unlimitedActive(t *testing.T, store *billing.Store, account string, now time.Time) billing.UnlimitedStatus {
	t.Helper()
	st, err := store.GetUnlimitedStatus(context.Background(), account, now)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestUnlimitedTrialRenewalChargedAtTrialEnd(t *testing.T) {
	svc, store, fake, now, periodEnd := startGrantedTrial(t)
	// Stripe already shows the subscription active, but nothing is paid for
	// the period after the trial: no Unlimited access.
	if rec := postStripeEvent(t, svc, *now, "evt_sub_upd", "customer.subscription.updated", map[string]any{"id": "sub_t"}); rec.Code != 200 {
		t.Fatalf("subscription.updated %d %s", rec.Code, rec.Body)
	}
	if st := unlimitedActive(t, store, "acct_t", *now); st.Active || st.SubscriptionStatus != "active" {
		t.Fatalf("unpaid renewal must not grant access: %+v", st)
	}

	if rec := postStripeEvent(t, svc, *now, "evt_created", "invoice.created", map[string]any{"id": "in_renew"}); rec.Code != 200 {
		t.Fatalf("invoice.created %d %s", rec.Code, rec.Body)
	}
	if f, p := fake.invoiceCalls(); f != 1 || p != 1 {
		t.Fatalf("finalize=%d pay=%d want 1/1", f, p)
	}
	if got := fake.invoiceKeys; len(got) != 2 || got[0] != "unlim-finalize:in_renew" || got[1] != "unlim-pay:in_renew" {
		t.Fatalf("idempotency keys %v", got)
	}
	if fake.forms["POST /v1/invoices/in_renew/finalize"][0].Get("auto_advance") != "true" {
		t.Fatal("finalize must keep automatic collection on")
	}
	// Charging never grants by itself: invoice.paid records it.
	if st := unlimitedActive(t, store, "acct_t", *now); st.Active {
		t.Fatal("access before invoice.paid")
	}
	// Redelivered and repeated invoice.created: no further Stripe calls.
	for _, id := range []string{"evt_created", "evt_created_2"} {
		if rec := postStripeEvent(t, svc, *now, id, "invoice.created", map[string]any{"id": "in_renew"}); rec.Code != 200 {
			t.Fatalf("invoice.created replay %d %s", rec.Code, rec.Body)
		}
	}
	if f, p := fake.invoiceCalls(); f != 1 || p != 1 {
		t.Fatalf("replay called Stripe again: finalize=%d pay=%d", f, p)
	}
	for i := 0; i < 2; i++ {
		if rec := postStripeEvent(t, svc, *now, "evt_renew_paid", "invoice.paid", map[string]any{"id": "in_renew"}); rec.Code != 200 {
			t.Fatalf("renewal invoice.paid %d %s", rec.Code, rec.Body)
		}
	}
	st := unlimitedActive(t, store, "acct_t", *now)
	if !st.Active || st.TrialActive || st.SubscriptionMode != billing.UnlimitedModeMonthly || st.PaidThroughUTC != periodEnd.UTC().Format(time.RFC3339) {
		t.Fatalf("after renewal paid: %+v", st)
	}
	g, err := store.GetUnlimitedInvoiceGrant(context.Background(), "in_renew")
	if err != nil || !g.Found || !g.Granted || g.PaymentIntentID != "pi_in_renew" {
		t.Fatalf("renewal grant %+v %v", g, err)
	}
	if len(fake.refunds) != 0 || len(fake.deleted) != 0 {
		t.Fatalf("refunds %v deleted %v", fake.refunds, fake.deleted)
	}
}

func TestUnlimitedTrialRenewalDeclinedStopsAccessUntilPaid(t *testing.T) {
	svc, store, fake, now, periodEnd := startGrantedTrial(t)
	fake.declinePay = true
	if rec := postStripeEvent(t, svc, *now, "evt_created", "invoice.created", map[string]any{"id": "in_renew"}); rec.Code != 200 {
		t.Fatalf("declined invoice.created must still answer 200, got %d %s", rec.Code, rec.Body)
	}
	if f, p := fake.invoiceCalls(); f != 1 || p != 1 {
		t.Fatalf("finalize=%d pay=%d", f, p)
	}
	// Stripe: invoice.payment_failed, subscription past_due.
	fake.mu.Lock()
	fake.subs["sub_t"]["status"] = "past_due"
	fake.mu.Unlock()
	if rec := postStripeEvent(t, svc, *now, "evt_failed", "invoice.payment_failed", map[string]any{"id": "in_renew"}); rec.Code != 200 {
		t.Fatalf("payment_failed %d %s", rec.Code, rec.Body)
	}
	if st := unlimitedActive(t, store, "acct_t", *now); st.Active || st.SubscriptionStatus != "past_due" {
		t.Fatalf("declined renewal must leave no access: %+v", st)
	}
	// A redelivered invoice.created never retries the card itself; Stripe's
	// own retries do.
	if rec := postStripeEvent(t, svc, *now, "evt_created", "invoice.created", map[string]any{"id": "in_renew"}); rec.Code != 200 {
		t.Fatalf("replay %d", rec.Code)
	}
	if f, p := fake.invoiceCalls(); f != 1 || p != 1 {
		t.Fatalf("replay retried the card: finalize=%d pay=%d", f, p)
	}
	// A later Stripe retry succeeds: invoice.paid resumes access.
	*now = now.Add(3 * 24 * time.Hour)
	fake.mu.Lock()
	inv := fake.invoices["in_renew"]
	inv["status"], inv["paid"], inv["amount_paid"] = "paid", true, inv["amount_due"]
	inv["charge"] = map[string]any{"id": "ch_retry", "payment_method_details": map[string]any{"card": map[string]any{"fingerprint": "fp_t"}}}
	fake.subs["sub_t"]["status"] = "active"
	fake.mu.Unlock()
	if rec := postStripeEvent(t, svc, *now, "evt_paid_late", "invoice.paid", map[string]any{"id": "in_renew"}); rec.Code != 200 {
		t.Fatalf("late invoice.paid %d %s", rec.Code, rec.Body)
	}
	if st := unlimitedActive(t, store, "acct_t", *now); !st.Active || st.SubscriptionStatus != "active" || st.PaidThroughUTC != periodEnd.UTC().Format(time.RFC3339) {
		t.Fatalf("after late payment: %+v", st)
	}
}

func TestUnlimitedTrialRenewalOutOfOrderAndTransientFailure(t *testing.T) {
	t.Run("paid before created", func(t *testing.T) {
		svc, store, fake, now, _ := startGrantedTrial(t)
		// Stripe finalized and charged on its own; invoice.paid came first.
		fake.mu.Lock()
		inv := fake.invoices["in_renew"]
		inv["status"], inv["paid"], inv["amount_paid"], inv["attempt_count"], inv["payment_intent"] = "paid", true, inv["amount_due"], 1, "pi_auto"
		inv["charge"] = map[string]any{"id": "ch_auto", "payment_method_details": map[string]any{"card": map[string]any{"fingerprint": "fp_t"}}}
		fake.mu.Unlock()
		if rec := postStripeEvent(t, svc, *now, "evt_paid", "invoice.paid", map[string]any{"id": "in_renew"}); rec.Code != 200 {
			t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
		}
		if rec := postStripeEvent(t, svc, *now, "evt_created", "invoice.created", map[string]any{"id": "in_renew"}); rec.Code != 200 {
			t.Fatalf("late invoice.created %d", rec.Code)
		}
		if f, p := fake.invoiceCalls(); f != 0 || p != 0 {
			t.Fatalf("paid invoice touched: finalize=%d pay=%d", f, p)
		}
		if st := unlimitedActive(t, store, "acct_t", *now); !st.Active {
			t.Fatalf("%+v", st)
		}
	})
	t.Run("finalize fails: one try, Stripe's schedule takes over", func(t *testing.T) {
		svc, store, fake, now, _ := startGrantedTrial(t)
		fake.failFinalize = 1
		if rec := postStripeEvent(t, svc, *now, "evt_created", "invoice.created", map[string]any{"id": "in_renew"}); rec.Code != 200 {
			t.Fatalf("a Stripe error must not fail invoice.created (it delays Stripe's own finalization): %d", rec.Code)
		}
		// A duplicate delivery reuses the key and gets the stored error back:
		// no pay attempt, no second finalize.
		if rec := postStripeEvent(t, svc, *now, "evt_created", "invoice.created", map[string]any{"id": "in_renew"}); rec.Code != 200 {
			t.Fatalf("redelivery %d", rec.Code)
		}
		fake.mu.Lock()
		status := fake.invoices["in_renew"]["status"]
		fake.mu.Unlock()
		if f, p := fake.invoiceCalls(); f != 2 || p != 0 || status != "draft" || fake.invoiceKeys[0] != fake.invoiceKeys[1] {
			t.Fatalf("finalize=%d pay=%d status=%v keys=%v", f, p, status, fake.invoiceKeys)
		}
		if st := unlimitedActive(t, store, "acct_t", *now); st.Active {
			t.Fatal("no access while the renewal is unpaid")
		}
	})
	t.Run("subscription still trialing when the event is read", func(t *testing.T) {
		svc, _, fake, now, _ := startGrantedTrial(t)
		fake.mu.Lock()
		fake.subs["sub_t"]["status"] = "trialing"
		fake.mu.Unlock()
		if rec := postStripeEvent(t, svc, *now, "evt_created", "invoice.created", map[string]any{"id": "in_renew"}); rec.Code != 200 {
			t.Fatalf("%d", rec.Code)
		}
		if f, p := fake.invoiceCalls(); f != 1 || p != 1 {
			t.Fatalf("finalize=%d pay=%d", f, p)
		}
	})
	t.Run("stripe already shows the subscription canceled", func(t *testing.T) {
		svc, _, fake, now, _ := startGrantedTrial(t)
		fake.mu.Lock()
		fake.subs["sub_t"]["status"] = "canceled"
		fake.mu.Unlock()
		if rec := postStripeEvent(t, svc, *now, "evt_created", "invoice.created", map[string]any{"id": "in_renew"}); rec.Code != 200 {
			t.Fatalf("%d", rec.Code)
		}
		if f, p := fake.invoiceCalls(); f != 0 || p != 0 {
			t.Fatalf("finalize=%d pay=%d", f, p)
		}
	})
	t.Run("invoice that invoice.paid cannot mint", func(t *testing.T) {
		svc, _, fake, now, _ := startGrantedTrial(t)
		fake.mu.Lock()
		fake.invoices["in_renew"]["lines"].(map[string]any)["has_more"] = true
		fake.mu.Unlock()
		if rec := postStripeEvent(t, svc, *now, "evt_created", "invoice.created", map[string]any{"id": "in_renew"}); rec.Code != 200 {
			t.Fatalf("%d", rec.Code)
		}
		if f, p := fake.invoiceCalls(); f != 0 || p != 0 {
			t.Fatalf("finalize=%d pay=%d", f, p)
		}
	})
	t.Run("finalized but pay not attempted", func(t *testing.T) {
		svc, _, fake, now, _ := startGrantedTrial(t)
		fake.mu.Lock()
		fake.invoices["in_renew"]["status"] = "open"
		fake.mu.Unlock()
		if rec := postStripeEvent(t, svc, *now, "evt_created", "invoice.created", map[string]any{"id": "in_renew"}); rec.Code != 200 {
			t.Fatalf("%d", rec.Code)
		}
		if f, p := fake.invoiceCalls(); f != 0 || p != 1 {
			t.Fatalf("finalize=%d pay=%d", f, p)
		}
	})
	t.Run("pay reply lost after Stripe charged", func(t *testing.T) {
		svc, store, fake, now, periodEnd := startGrantedTrial(t)
		old := unlimitedTrialRenewalTimeout
		unlimitedTrialRenewalTimeout = 300 * time.Millisecond
		t.Cleanup(func() { unlimitedTrialRenewalTimeout = old })
		fake.payDelay = time.Second
		if rec := postStripeEvent(t, svc, *now, "evt_created", "invoice.created", map[string]any{"id": "in_renew"}); rec.Code != 200 {
			t.Fatalf("client-side timeout must still answer 200: %d", rec.Code)
		}
		time.Sleep(1200 * time.Millisecond) // let the fake finish its reply
		fake.mu.Lock()
		fake.payDelay = 0
		fake.mu.Unlock()
		// A duplicate delivery sees the charge (paid, attempt_count 1): no
		// second attempt.
		if rec := postStripeEvent(t, svc, *now, "evt_created_dup", "invoice.created", map[string]any{"id": "in_renew"}); rec.Code != 200 {
			t.Fatalf("%d", rec.Code)
		}
		if f, p := fake.invoiceCalls(); f != 1 || p != 1 {
			t.Fatalf("finalize=%d pay=%d want 1/1", f, p)
		}
		for i := 0; i < 2; i++ {
			if rec := postStripeEvent(t, svc, *now, "evt_paid", "invoice.paid", map[string]any{"id": "in_renew"}); rec.Code != 200 {
				t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
			}
		}
		if st := unlimitedActive(t, store, "acct_t", *now); !st.Active || st.PaidThroughUTC != periodEnd.UTC().Format(time.RFC3339) {
			t.Fatalf("%+v", st)
		}
		if g, err := store.GetUnlimitedInvoiceGrant(context.Background(), "in_renew"); err != nil || !g.Granted {
			t.Fatalf("%+v %v", g, err)
		}
	})
	t.Run("unknown invoice", func(t *testing.T) {
		svc, _, fake, now, _ := startGrantedTrial(t)
		if rec := postStripeEvent(t, svc, *now, "evt_missing", "invoice.created", map[string]any{"id": "in_missing"}); rec.Code != 200 {
			t.Fatalf("retrieve failure must answer 200, got %d", rec.Code)
		}
		if f, p := fake.invoiceCalls(); f != 0 || p != 0 {
			t.Fatalf("finalize=%d pay=%d", f, p)
		}
	})
}

func TestUnlimitedInvoiceCreatedLeavesOtherInvoicesAlone(t *testing.T) {
	t.Run("monthly renewal", func(t *testing.T) {
		svc, store, fake, now := newUnlimitedTestService(t)
		end := now.Add(30 * 24 * time.Hour)
		fake.addSub("sub_m", "acct_m", "monthly", "active", 1, *now, end)
		fake.addInvoice("in_m1", "sub_m", "acct_m", "pi_m1", "subscription_create", "fp_m", billing.UnlimitedMonthlyCentsPerSeat, 1, *now, end)
		if rec := postStripeEvent(t, svc, *now, "evt_m1", "invoice.paid", map[string]any{"id": "in_m1"}); rec.Code != 200 {
			t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
		}
		next := end.Add(30 * 24 * time.Hour)
		fake.addDraftRenewal("in_m2", "sub_m", "acct_m", billing.UnlimitedMonthlyCentsPerSeat, end, next)
		*now = end
		if rec := postStripeEvent(t, svc, *now, "evt_c", "invoice.created", map[string]any{"id": "in_m2"}); rec.Code != 200 {
			t.Fatalf("%d", rec.Code)
		}
		// The first invoice (subscription_create) is left alone too.
		if rec := postStripeEvent(t, svc, *now, "evt_c1", "invoice.created", map[string]any{"id": "in_m1"}); rec.Code != 200 {
			t.Fatalf("%d", rec.Code)
		}
		if f, p := fake.invoiceCalls(); f != 0 || p != 0 {
			t.Fatalf("non-trial renewal touched: finalize=%d pay=%d", f, p)
		}
		// Stripe charges it on its own schedule; recording is unchanged.
		fake.mu.Lock()
		inv := fake.invoices["in_m2"]
		inv["status"], inv["paid"], inv["amount_paid"], inv["payment_intent"] = "paid", true, inv["amount_due"], "pi_m2"
		fake.mu.Unlock()
		if rec := postStripeEvent(t, svc, *now, "evt_m2", "invoice.paid", map[string]any{"id": "in_m2"}); rec.Code != 200 {
			t.Fatalf("renewal invoice.paid %d %s", rec.Code, rec.Body)
		}
		if st := unlimitedActive(t, store, "acct_m", *now); !st.Active || st.PaidThroughUTC != next.UTC().Format(time.RFC3339) {
			t.Fatalf("monthly renewal %+v", st)
		}
	})
	t.Run("ledger canceled trial", func(t *testing.T) {
		svc, _, fake, now, _ := startGrantedTrial(t)
		// The trial payment was refunded: the ledger ends the subscription.
		if rec := postStripeEvent(t, svc, *now, "evt_refund", "charge.refunded", map[string]any{"payment_intent": "pi_trial", "currency": "usd", "amount_refunded": billing.UnlimitedTrialFeeCents}); rec.Code != 200 {
			t.Fatalf("refund %d %s", rec.Code, rec.Body)
		}
		fake.mu.Lock()
		fake.subs["sub_t"]["status"] = "active" // Stripe-side cancel not yet seen
		fake.mu.Unlock()
		if rec := postStripeEvent(t, svc, *now, "evt_created", "invoice.created", map[string]any{"id": "in_renew"}); rec.Code != 200 {
			t.Fatalf("%d", rec.Code)
		}
		if f, p := fake.invoiceCalls(); f != 0 || p != 0 {
			t.Fatalf("canceled subscription charged early: finalize=%d pay=%d", f, p)
		}
	})
	t.Run("trial first invoice", func(t *testing.T) {
		svc, store, fake, now := newUnlimitedTestService(t)
		end := now.Add(24 * time.Hour)
		fake.addSub("sub_f", "acct_f", "trial", "trialing", 1, *now, end)
		fake.addInvoice("in_f", "sub_f", "acct_f", "pi_f", "trial", "fp_f", billing.UnlimitedTrialFeeCents, 1, *now, end)
		rec := postStripeEvent(t, svc, *now, "evt_f", "invoice.created", map[string]any{"id": "in_f"})
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ignored":true`) {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		if f, p := fake.invoiceCalls(); f != 0 || p != 0 {
			t.Fatalf("finalize=%d pay=%d", f, p)
		}
		if g, err := store.GetUnlimitedInvoiceGrant(context.Background(), "in_f"); err != nil || g.Found {
			t.Fatalf("invoice.created must record nothing: %+v %v", g, err)
		}
		if st := unlimitedActive(t, store, "acct_f", *now); st.Active || st.SubscriptionStatus != "" {
			t.Fatalf("invoice.created must change no state: %+v", st)
		}
	})
	t.Run("not unlimited", func(t *testing.T) {
		svc, _, fake, now := newUnlimitedTestService(t)
		end := now.Add(30 * 24 * time.Hour)
		fake.addSub("sub_x", "acct_x", "monthly", "active", 1, *now, end)
		fake.mu.Lock()
		fake.subs["sub_x"]["metadata"] = map[string]any{}
		fake.mu.Unlock()
		fake.addDraftRenewal("in_x", "sub_x", "acct_x", 500, *now, end)
		rec := postStripeEvent(t, svc, *now, "evt_x", "invoice.created", map[string]any{"id": "in_x"})
		if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ignored":true`) {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		if f, p := fake.invoiceCalls(); f != 0 || p != 0 {
			t.Fatalf("finalize=%d pay=%d", f, p)
		}
	})
}
