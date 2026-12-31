package prepaid

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// startedPlan is a paid card plan (sub_x of acct_x) whose first period runs to
// end and whose renewal invoice is in_x2.
type startedPlan struct {
	*Service
	store     *billing.Store
	fake      *fakeUnlimitedStripe
	now       *time.Time
	plan      string
	end, next time.Time
}

func startPlan(t *testing.T, plan string) startedPlan {
	t.Helper()
	svc, store, fake, now := newUnlimitedTestService(t)
	p := startedPlan{Service: svc, store: store, fake: fake, now: now, plan: plan, end: now.Add(30 * 24 * time.Hour)}
	p.next = p.end.Add(30 * 24 * time.Hour)
	cfg := enablePassForTest(store)
	fake.addSub("sub_x", "acct_x", "monthly", "active", 1, *now, p.end)
	cents := billing.UnlimitedMonthlyCentsPerSeat
	if plan == billing.RenewalLockPlanPass {
		cents = cfg.Tiers.Pass.PriceCents
		fake.subs["sub_x"]["metadata"] = p.event()["metadata"]
	}
	fake.addInvoice("in_x1", "sub_x", "acct_x", "pi_x1", "subscription_create", "fp_x", cents, 1, *now, p.end)
	p.setCharge("in_x1")
	fake.addDraftRenewal("in_x2", "sub_x", "acct_x", cents, p.end, p.next)
	if rec := postStripeEvent(t, svc, *now, "evt_x1", "invoice.paid", map[string]any{"id": "in_x1", "metadata": p.event()["metadata"]}); rec.Code != http.StatusOK || len(fake.refunds) != 0 {
		t.Fatalf("invoice.paid %d %s, refunds %v", rec.Code, rec.Body, fake.refunds)
	}
	return p
}

func (p startedPlan) event() map[string]any {
	meta := map[string]any{"account_id": "acct_x", "malibu_product": p.plan}
	if p.plan == billing.RenewalLockPlanPass {
		meta["pass_tier"] = "pass"
	}
	return map[string]any{"id": "sub_x", "metadata": meta}
}

func (p startedPlan) setCharge(invoice string) {
	p.fake.invoices[invoice]["charge"] = map[string]any{"id": "ch_" + invoice, "payment_method_details": map[string]any{"type": "card", "card": map[string]any{"fingerprint": "fp_x", "funding": "credit"}}}
}

// rollOver begins the next period, as Stripe does. The caller holds fake.mu or
// has no request running.
func (p startedPlan) rollOver() {
	sub := p.fake.subs["sub_x"]
	sub["current_period_start"], sub["current_period_end"], sub["latest_invoice"] = p.end.Unix(), p.next.Unix(), "in_x2"
}

// stripeDown runs f while Stripe refuses every call about the subscription.
func (p startedPlan) stripeDown(t *testing.T, f func() error) {
	t.Helper()
	sub := p.fake.subs["sub_x"]
	delete(p.fake.subs, "sub_x")
	if err := f(); !errors.Is(err, ErrStripeUpstream) {
		t.Fatalf("while Stripe is down: %v", err)
	}
	p.fake.subs["sub_x"] = sub
}

func (p startedPlan) ban(mode string) error {
	_, err := p.BanSubscriptions(context.Background(), "acct_x", mode, "terms")
	return err
}

func forEachPlan(t *testing.T, f func(*testing.T, string)) {
	for _, plan := range []string{billing.RenewalLockPlanUnlimited, billing.RenewalLockPlanPass} {
		t.Run(plan, func(t *testing.T) { f(t, plan) })
	}
}

// A stop that Stripe did not take before the period ended, or that meets the
// new period between its read and its write, ends the plan: the new period is
// neither collected nor announced as the last one.
func TestStopAtPeriodRollover(t *testing.T) {
	ctx := context.Background()
	stops := map[string]func(*testing.T, startedPlan){
		"event after the rollover": func(t *testing.T, p startedPlan) {
			p.stripeDown(t, func() error { return p.ban(billing.RenewalLockModePeriodEnd) })
			p.rollOver()
			p.sendUpdated(t, http.StatusOK)
		},
		"open invoice": func(t *testing.T, p startedPlan) {
			p.stripeDown(t, func() error { return p.ban(billing.RenewalLockModePeriodEnd) })
			p.rollOver()
			p.fake.invoices["in_x2"]["status"] = "open"
			p.sendUpdated(t, http.StatusOK)
		},
		"renewal already off": func(t *testing.T, p startedPlan) {
			p.stripeDown(t, func() error { return p.ban(billing.RenewalLockModePeriodEnd) })
			p.rollOver()
			p.fake.subs["sub_x"]["cancel_at_period_end"] = true
			p.fake.failDelete = 1
			p.sendUpdated(t, http.StatusServiceUnavailable)
			if left, err := p.store.UnfinishedPlanStops(ctx, 10, *p.now); err != nil || len(left) != 1 {
				t.Fatalf("a failed stop is not repeated: %+v %v", left, err)
			}
			p.sendUpdated(t, http.StatusOK)
		},
		"rollover during the event": func(t *testing.T, p startedPlan) {
			p.stripeDown(t, func() error { return p.ban(billing.RenewalLockModePeriodEnd) })
			p.fake.onRenewalChange = p.rollOver
			p.sendUpdated(t, http.StatusOK)
		},
		"rollover during the ban": func(t *testing.T, p startedPlan) {
			p.fake.onRenewalChange = p.rollOver
			if err := p.ban(billing.RenewalLockModePeriodEnd); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, stop := range stops {
		t.Run(name, func(t *testing.T) {
			forEachPlan(t, func(t *testing.T, plan string) {
				p := startPlan(t, plan)
				*p.now = p.end.Add(time.Minute)
				stop(t, p)
				inv := p.fake.invoices["in_x2"]
				if len(p.fake.deleted) != 1 || inv["status"] == "open" || inv["auto_advance"] == true && inv["status"] != "void" {
					t.Fatalf("ended %v, invoice %v %v", p.fake.deleted, inv["status"], inv["auto_advance"])
				}
				if left, err := p.store.UnfinishedPlanStops(ctx, 10, *p.now); err != nil || len(left) != 0 {
					t.Fatalf("unfinished %+v %v", left, err)
				}
				got, err := p.store.ListPlanNonRenewalNotices(ctx, 0, 100, *p.now)
				if err != nil {
					t.Fatal(err)
				}
				for _, n := range got {
					if n.PeriodEndUTC != "" {
						t.Fatalf("the unpaid period is announced: %+v", n)
					}
				}
			})
		})
	}
}

func (p startedPlan) sendUpdated(t *testing.T, want int) {
	t.Helper()
	if rec := postStripeEvent(t, p.Service, *p.now, "evt_updated", "customer.subscription.updated", p.event()); rec.Code != want {
		t.Fatalf("webhook %d %s", rec.Code, rec.Body)
	}
}

// A paid period under a lock still runs to its end.
func TestLockedPaidPeriodRunsOut(t *testing.T) {
	forEachPlan(t, func(t *testing.T, plan string) {
		p := startPlan(t, plan)
		p.stripeDown(t, func() error { return p.ban(billing.RenewalLockModePeriodEnd) })
		p.sendUpdated(t, http.StatusOK)
		p.sendUpdated(t, http.StatusOK)
		if len(p.fake.deleted) != 0 || p.fake.subs["sub_x"]["cancel_at_period_end"] != true || len(p.fake.forms["POST /v1/subscriptions/sub_x"]) != 1 {
			t.Fatalf("ended %v, %v", p.fake.deleted, p.fake.subs["sub_x"])
		}
	})
}

// The end of a stopped Pass reaches the ledger before its unpaid invoice was
// voided: the event is repeated until it is. A payment that still arrives is
// refunded and does not count as a rejected payment of the customer.
func TestEndedPassInvoiceIsVoided(t *testing.T) {
	ctx := context.Background()
	for _, mode := range []string{billing.RenewalLockModeNow, billing.RenewalLockModePeriodEnd} {
		t.Run(mode, func(t *testing.T) {
			p := startPlan(t, billing.RenewalLockPlanPass)
			*p.now = p.end.Add(2 * time.Hour)
			p.rollOver()
			p.fake.subs["sub_x"]["status"], p.fake.invoices["in_x2"]["status"] = "past_due", "open"
			p.fake.failVoid = 2
			if err := p.ban(mode); !errors.Is(err, ErrStripeUpstream) {
				t.Fatalf("ban: %v", err)
			}
			for _, want := range []int{http.StatusServiceUnavailable, http.StatusOK} {
				if p.fake.invoices["in_x2"]["status"] != "open" {
					t.Fatal("voided too early for this test")
				}
				if rec := postStripeEvent(t, p.Service, *p.now, "evt_deleted", "customer.subscription.deleted", p.event()); rec.Code != want {
					t.Fatalf("webhook %d %s, want %d", rec.Code, rec.Body, want)
				}
			}
			if p.fake.invoices["in_x2"]["status"] != "void" {
				t.Fatal("the invoice can still be paid")
			}
			pay := func(id string) {
				t.Helper()
				p.fake.addInvoice(id, "sub_x", "acct_x", "pi_"+id, "subscription_cycle", "fp_x", 999, 1, p.end, p.next)
				p.setCharge(id)
				if rec := postStripeEvent(t, p.Service, *p.now, "evt_"+id, "invoice.paid", map[string]any{"id": id, "metadata": p.event()["metadata"]}); rec.Code != http.StatusOK {
					t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
				}
			}
			pay("in_late1")
			if rec := postStripeEvent(t, p.Service, *p.now, "evt_refund_late1", "charge.refunded", map[string]any{"currency": "usd", "payment_intent": "pi_in_late1", "amount_refunded": 999}); rec.Code != http.StatusOK {
				t.Fatalf("charge.refunded %d %s", rec.Code, rec.Body)
			}
			if row, ok, err := p.store.GetPassSubscriptionByID(ctx, "sub_x"); err != nil || !ok || row.Status != "canceled" {
				t.Fatalf("refund of rejected late payment altered subscription: %+v %v %v", row, ok, err)
			}
			if _, err := p.store.UnbanSubscriptions(ctx, "acct_x", "reviewed", *p.now); err != nil {
				t.Fatal(err)
			}
			pay("in_late2")
			pay("in_late3")
			if len(p.fake.refunds) != 3 {
				t.Fatalf("refunds %v", p.fake.refunds)
			}
			if paused, err := p.store.IsPassCheckoutPaused(ctx, "acct_x", *p.now); err != nil || paused {
				t.Fatalf("the refunds count as strikes: %v %v", paused, err)
			}
			if err := p.store.RecordPassRejectionStrike(ctx, "acct_x", *p.now); err != nil {
				t.Fatal(err)
			}
			if paused, err := p.store.IsPassCheckoutPaused(ctx, "acct_x", *p.now); err != nil || paused {
				t.Fatalf("expected 0 prior strikes (1 total should not pause): %v %v", paused, err)
			}
		})
	}
}

// A Pass renewal paid just after stopPass canceled the subscription at Stripe
// (before voiding finished and the ledger row became canceled) is refunded
// without a strike rather than granted and immediately wiped to canceled.
func TestPassInvoicePaidAfterStoppedCancelBeforeDBSync(t *testing.T) {
	ctx := context.Background()
	p := startPlan(t, billing.RenewalLockPlanPass)
	*p.now = p.end.Add(time.Minute)
	p.rollOver()
	p.fake.invoices["in_x2"]["status"] = "open"
	p.fake.failVoid = 1
	if err := p.ban(billing.RenewalLockModePeriodEnd); !errors.Is(err, ErrStripeUpstream) {
		t.Fatalf("ban: %v", err)
	}
	if row, ok, err := p.store.GetPassSubscriptionByID(ctx, "sub_x"); err != nil || !ok || row.Status == "canceled" {
		t.Fatalf("expected ledger row still live before void finishes: %+v %v %v", row, ok, err)
	}
	p.fake.addInvoice("in_race", "sub_x", "acct_x", "pi_race", "subscription_cycle", "fp_x", 999, 1, p.end, p.next)
	p.setCharge("in_race")
	if rec := postStripeEvent(t, p.Service, *p.now, "evt_race", "invoice.paid", map[string]any{"id": "in_race", "metadata": p.event()["metadata"]}); rec.Code != http.StatusOK {
		t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
	}
	if len(p.fake.refunds) != 1 {
		t.Fatalf("expected refund for stopped canceled sub, got %v", p.fake.refunds)
	}
	if err := p.store.RecordPassRejectionStrike(ctx, "acct_x", *p.now); err != nil {
		t.Fatal(err)
	}
	if paused, err := p.store.IsPassCheckoutPaused(ctx, "acct_x", *p.now); err != nil || paused {
		t.Fatalf("expected 0 prior strikes: %v %v", paused, err)
	}
}

// A released automatic Pass lock must not make a paid renewal look like a late
// payment of an operator-stopped subscription.
func TestReleasedAutomaticPassLockRenews(t *testing.T) {
	ctx := context.Background()
	p := startPlan(t, billing.RenewalLockPlanPass)
	if _, err := p.store.LockPlanRenewal(ctx, "acct_x", billing.RenewalLockPlanPass, billing.RenewalLockSourceAutomatic, billing.RenewalLockModePeriodEnd, "sub_x", "auto", *p.now); err != nil {
		t.Fatal(err)
	}
	if _, err := p.store.UnlockPlanRenewal(ctx, "acct_x", billing.RenewalLockPlanPass, "cleared", *p.now); err != nil {
		t.Fatal(err)
	}
	*p.now = p.end.Add(time.Minute)
	p.rollOver()
	p.fake.addInvoice("in_renew", "sub_x", "acct_x", "pi_renew", "subscription_cycle", "fp_x", 999, 1, p.end, p.next)
	p.setCharge("in_renew")
	if rec := postStripeEvent(t, p.Service, *p.now, "evt_renew", "invoice.paid", map[string]any{"id": "in_renew", "metadata": p.event()["metadata"]}); rec.Code != http.StatusOK {
		t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
	}
	if len(p.fake.refunds) != 0 {
		t.Fatalf("expected renewal granted without refund, got refunds %v", p.fake.refunds)
	}
	if row, ok, err := p.store.GetPassSubscriptionByID(ctx, "sub_x"); err != nil || !ok || row.Status != "active" {
		t.Fatalf("expected active subscription after renewal: %+v %v %v", row, ok, err)
	}
}

// A stop that keeps failing is logged as an error, not only as a warning.
func TestRepeatedStopFailureIsAnError(t *testing.T) {
	p := startPlan(t, billing.RenewalLockPlanPass)
	var log bytes.Buffer
	p.cfg.Logger = zerolog.New(&log)
	p.stripeDown(t, func() error {
		err := p.ban(billing.RenewalLockModePeriodEnd)
		for i := 1; i <= planStopErrorAfter; i++ {
			if strings.Contains(log.String(), `"level":"error"`) {
				t.Fatalf("error before failure %d", i)
			}
			p.retryPlanStops(context.Background(), p.store)
		}
		return err
	})
	if !strings.Contains(log.String(), `"level":"error"`) {
		t.Fatalf("no error: %s", log.String())
	}
	p.retryPlanStops(context.Background(), p.store)
	if len(p.planStopFailures) != 0 || p.fake.subs["sub_x"]["cancel_at_period_end"] != true {
		t.Fatalf("failures %v", p.planStopFailures)
	}
}
