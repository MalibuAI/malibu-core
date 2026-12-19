package prepaid

import (
	"context"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// startPaidRenewal pays the first invoice of an Unlimited subscription
// (sub_r on acct_r, monthly or annual, two seats), then moves the clock to
// the period end, where Stripe advances the subscription to the next period
// and creates the renewal invoice as a draft.
func startPaidRenewal(t *testing.T, mode string) (*Service, *billing.Store, *fakeUnlimitedStripe, *time.Time, time.Time) {
	t.Helper()
	svc, store, fake, now := newUnlimitedTestService(t)
	period, cents := 30*24*time.Hour, billing.UnlimitedMonthlyCentsPerSeat
	if mode == billing.UnlimitedModeAnnual {
		period, cents = 365*24*time.Hour, billing.UnlimitedAnnualCentsPerSeat
	}
	end := now.Add(period)
	fake.addSub("sub_r", "acct_r", mode, "active", 2, *now, end)
	fake.addInvoice("in_r1", "sub_r", "acct_r", "pi_r1", "subscription_create", "fp_r", 2*cents, 2, *now, end)
	next := end.Add(period)
	fake.addDraftRenewal("in_r2", "sub_r", "acct_r", 2*cents, end, next)
	fake.mu.Lock()
	for _, id := range []string{"in_r1", "in_r2"} {
		line := fake.invoices[id]["lines"].(map[string]any)["data"].([]any)[0].(map[string]any)
		line["quantity"] = 2
		if mode == billing.UnlimitedModeAnnual {
			line["price"] = map[string]any{"id": "price_year", "recurring": map[string]any{"interval": "year"}}
		}
	}
	if mode == billing.UnlimitedModeAnnual {
		fake.subs["sub_r"]["items"].(map[string]any)["data"].([]any)[0].(map[string]any)["price"] = map[string]any{"id": "price_year"}
	}
	fake.mu.Unlock()
	if rec := postStripeEvent(t, svc, *now, "evt_r1", "invoice.paid", map[string]any{"id": "in_r1"}); rec.Code != 200 {
		t.Fatalf("first invoice.paid %d %s", rec.Code, rec.Body)
	}
	if st := unlimitedActive(t, store, "acct_r", *now); !st.Active || st.SubscriptionMode != mode {
		t.Fatalf("first period not granted: %+v", st)
	}
	*now = end
	fake.mu.Lock()
	fake.subs["sub_r"]["current_period_start"], fake.subs["sub_r"]["current_period_end"] = end.Unix(), next.Unix()
	fake.mu.Unlock()
	return svc, store, fake, now, next
}

func TestUnlimitedRenewalChargedAtPeriodStart(t *testing.T) {
	for _, mode := range []string{billing.UnlimitedModeMonthly, billing.UnlimitedModeAnnual} {
		t.Run(mode, func(t *testing.T) {
			svc, store, fake, now, next := startPaidRenewal(t, mode)
			// The paid period has ended and the renewal is unpaid: no access.
			if st := unlimitedActive(t, store, "acct_r", *now); st.Active {
				t.Fatalf("unpaid renewal must not grant access: %+v", st)
			}
			for _, id := range []string{"evt_c", "evt_c", "evt_c2"} {
				if rec := postStripeEvent(t, svc, *now, id, "invoice.created", map[string]any{"id": "in_r2"}); rec.Code != 200 {
					t.Fatalf("invoice.created %d %s", rec.Code, rec.Body)
				}
			}
			if f, p := fake.invoiceCalls(); f != 1 || p != 1 {
				t.Fatalf("finalize=%d pay=%d want 1/1", f, p)
			}
			if got := fake.invoiceKeys; len(got) != 2 || got[0] != "unlim-finalize:in_r2" || got[1] != "unlim-pay:in_r2" {
				t.Fatalf("idempotency keys %v", got)
			}
			if st := unlimitedActive(t, store, "acct_r", *now); st.Active {
				t.Fatal("access before invoice.paid")
			}
			for i := 0; i < 2; i++ {
				if rec := postStripeEvent(t, svc, *now, "evt_r2", "invoice.paid", map[string]any{"id": "in_r2"}); rec.Code != 200 {
					t.Fatalf("renewal invoice.paid %d %s", rec.Code, rec.Body)
				}
			}
			st := unlimitedActive(t, store, "acct_r", *now)
			if !st.Active || st.SubscriptionMode != mode || st.PaidThroughUTC != next.UTC().Format(time.RFC3339) {
				t.Fatalf("after renewal paid: %+v", st)
			}
			if g, err := store.GetUnlimitedInvoiceGrant(context.Background(), "in_r2"); err != nil || !g.Found || !g.Granted {
				t.Fatalf("renewal grant %+v %v", g, err)
			}
		})
	}
}

func TestUnlimitedRenewalDeclinedAtPeriodStart(t *testing.T) {
	svc, store, fake, now, next := startPaidRenewal(t, billing.UnlimitedModeMonthly)
	fake.mu.Lock()
	fake.declinePay = true
	fake.mu.Unlock()
	if rec := postStripeEvent(t, svc, *now, "evt_c", "invoice.created", map[string]any{"id": "in_r2"}); rec.Code != 200 {
		t.Fatalf("invoice.created %d %s", rec.Code, rec.Body)
	}
	if st := unlimitedActive(t, store, "acct_r", *now); st.Active {
		t.Fatalf("declined renewal granted access: %+v", st)
	}
	// Stripe's retry later succeeds: invoice.paid restores access.
	fake.mu.Lock()
	inv := fake.invoices["in_r2"]
	inv["status"], inv["paid"], inv["amount_paid"], inv["payment_intent"] = "paid", true, inv["amount_due"], "pi_r2"
	fake.mu.Unlock()
	if rec := postStripeEvent(t, svc, *now, "evt_r2", "invoice.paid", map[string]any{"id": "in_r2"}); rec.Code != 200 {
		t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
	}
	if st := unlimitedActive(t, store, "acct_r", *now); !st.Active || st.PaidThroughUTC != next.UTC().Format(time.RFC3339) {
		t.Fatalf("after retry paid: %+v", st)
	}
}

func TestUnlimitedRenewalNotChargedEarly(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(f *fakeUnlimitedStripe)
	}{
		{"cancel at period end", func(f *fakeUnlimitedStripe) { f.subs["sub_r"]["cancel_at_period_end"] = true }},
		{"canceled", func(f *fakeUnlimitedStripe) { f.subs["sub_r"]["status"] = "canceled" }},
		{"past due", func(f *fakeUnlimitedStripe) { f.subs["sub_r"]["status"] = "past_due" }},
		{"unpaid", func(f *fakeUnlimitedStripe) { f.subs["sub_r"]["status"] = "unpaid" }},
		{"incomplete", func(f *fakeUnlimitedStripe) { f.subs["sub_r"]["status"] = "incomplete" }},
		{"paused", func(f *fakeUnlimitedStripe) { f.subs["sub_r"]["status"] = "paused" }},
		{"subscription not yet in the new period", func(f *fakeUnlimitedStripe) {
			// Stripe still shows the period that just ended.
			start, end := f.subs["sub_r"]["current_period_start"].(int64), f.subs["sub_r"]["current_period_end"].(int64)
			f.subs["sub_r"]["current_period_start"], f.subs["sub_r"]["current_period_end"] = start-(end-start), start
		}},
		{"draft for an earlier period", func(f *fakeUnlimitedStripe) {
			line := f.invoices["in_r2"]["lines"].(map[string]any)["data"].([]any)[0].(map[string]any)
			p := line["period"].(map[string]any)
			p["start"] = p["start"].(int64) - 30*24*3600
		}},
		{"payment collection paused", func(f *fakeUnlimitedStripe) {
			f.subs["sub_r"]["pause_collection"] = map[string]any{"behavior": "keep_as_draft"}
		}},
		{"auto advance off on the draft", func(f *fakeUnlimitedStripe) { f.invoices["in_r2"]["auto_advance"] = false }},
		{"subscription sends invoices", func(f *fakeUnlimitedStripe) { f.subs["sub_r"]["collection_method"] = "send_invoice" }},
		{"invoice sent for manual payment", func(f *fakeUnlimitedStripe) { f.invoices["in_r2"]["collection_method"] = "send_invoice" }},
		{"stripe already attempted the open invoice", func(f *fakeUnlimitedStripe) {
			f.invoices["in_r2"]["status"], f.invoices["in_r2"]["attempt_count"] = "open", 1
		}},
		{"ledger row on another account", func(f *fakeUnlimitedStripe) {
			f.subs["sub_r"]["metadata"].(map[string]any)["account_id"] = "acct_other"
		}},
		{"not unlimited", func(f *fakeUnlimitedStripe) { f.subs["sub_r"]["metadata"] = map[string]any{} }},
		{"other subscription on the invoice", func(f *fakeUnlimitedStripe) {
			f.subs["sub_o"] = f.subs["sub_r"]
			f.invoices["in_r2"]["subscription"] = "sub_o"
		}},
		{"seat change proration", func(f *fakeUnlimitedStripe) { f.invoices["in_r2"]["billing_reason"] = "subscription_update" }},
		{"manual invoice", func(f *fakeUnlimitedStripe) { f.invoices["in_r2"]["billing_reason"] = "manual" }},
		{"not usd", func(f *fakeUnlimitedStripe) { f.invoices["in_r2"]["currency"] = "eur" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, store, fake, now, _ := startPaidRenewal(t, billing.UnlimitedModeMonthly)
			fake.mu.Lock()
			tc.setup(fake)
			fake.mu.Unlock()
			if rec := postStripeEvent(t, svc, *now, "evt_c", "invoice.created", map[string]any{"id": "in_r2"}); rec.Code != 200 {
				t.Fatalf("invoice.created %d %s", rec.Code, rec.Body)
			}
			if f, p := fake.invoiceCalls(); f != 0 || p != 0 {
				t.Fatalf("charged early: finalize=%d pay=%d", f, p)
			}
			if g, err := store.GetUnlimitedInvoiceGrant(context.Background(), "in_r2"); err != nil || g.Found {
				t.Fatalf("invoice.created must record nothing: %+v %v", g, err)
			}
		})
	}
	t.Run("ledger canceled", func(t *testing.T) {
		svc, _, fake, now, _ := startPaidRenewal(t, billing.UnlimitedModeMonthly)
		// The first payment was refunded in full: the ledger ends the
		// subscription before Stripe's own cancel is seen.
		if rec := postStripeEvent(t, svc, *now, "evt_refund", "charge.refunded", map[string]any{"payment_intent": "pi_r1", "currency": "usd", "amount_refunded": 2 * billing.UnlimitedMonthlyCentsPerSeat}); rec.Code != 200 {
			t.Fatalf("refund %d %s", rec.Code, rec.Body)
		}
		fake.mu.Lock()
		fake.subs["sub_r"]["status"] = "active"
		fake.mu.Unlock()
		if rec := postStripeEvent(t, svc, *now, "evt_c", "invoice.created", map[string]any{"id": "in_r2"}); rec.Code != 200 {
			t.Fatalf("invoice.created %d %s", rec.Code, rec.Body)
		}
		if f, p := fake.invoiceCalls(); f != 0 || p != 0 {
			t.Fatalf("ledger-canceled subscription charged early: finalize=%d pay=%d", f, p)
		}
	})
}

// TestUnlimitedRenewalStripeCollectsAfterFailedEarlyCharge: when the early
// finalize fails, Stripe still finalizes and charges the renewal on its own
// schedule, and invoice.paid records it as before.
func TestUnlimitedRenewalStripeCollectsAfterFailedEarlyCharge(t *testing.T) {
	svc, store, fake, now, next := startPaidRenewal(t, billing.UnlimitedModeMonthly)
	fake.mu.Lock()
	fake.failFinalize = 1
	fake.mu.Unlock()
	if rec := postStripeEvent(t, svc, *now, "evt_c", "invoice.created", map[string]any{"id": "in_r2"}); rec.Code != 200 {
		t.Fatalf("invoice.created %d %s", rec.Code, rec.Body)
	}
	if f, p := fake.invoiceCalls(); f != 1 || p != 0 {
		t.Fatalf("finalize=%d pay=%d want 1/0", f, p)
	}
	fake.mu.Lock()
	inv := fake.invoices["in_r2"]
	inv["status"], inv["paid"], inv["amount_paid"], inv["payment_intent"] = "paid", true, inv["amount_due"], "pi_r2"
	fake.mu.Unlock()
	if rec := postStripeEvent(t, svc, *now, "evt_r2", "invoice.paid", map[string]any{"id": "in_r2"}); rec.Code != 200 {
		t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
	}
	if st := unlimitedActive(t, store, "acct_r", *now); !st.Active || st.PaidThroughUTC != next.UTC().Format(time.RFC3339) {
		t.Fatalf("after Stripe collected: %+v", st)
	}
}

// TestUnlimitedRenewalAfterTrialUsesCurrentPeriod: Stripe keeps trial_end
// on a subscription after its trial, so a later renewal of a former trial
// is matched on current_period_start, never on trial_end.
func TestUnlimitedRenewalAfterTrialUsesCurrentPeriod(t *testing.T) {
	svc, _, fake, now, _ := startPaidRenewal(t, billing.UnlimitedModeMonthly)
	fake.mu.Lock()
	fake.subs["sub_r"]["trial_end"] = now.Add(-60 * 24 * time.Hour).Unix()
	fake.mu.Unlock()
	if rec := postStripeEvent(t, svc, *now, "evt_c", "invoice.created", map[string]any{"id": "in_r2"}); rec.Code != 200 {
		t.Fatalf("invoice.created %d %s", rec.Code, rec.Body)
	}
	if f, p := fake.invoiceCalls(); f != 1 || p != 1 {
		t.Fatalf("finalize=%d pay=%d want 1/1", f, p)
	}
}
