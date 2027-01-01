package prepaid

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

func refusedPlans(t *testing.T, store *billing.Store, acct string, now time.Time, want ...string) billing.RenewalLockStatus {
	t.Helper()
	st, err := store.RenewalLockStatusFor(context.Background(), acct, now)
	if err != nil || !slices.Equal(st.Refused, want) {
		t.Fatalf("refused %v %v, want %v", st.Refused, err, want)
	}
	return st
}

// Refusing one plan leaves the other one running and for sale, each is lifted by
// itself, and a plan that the account does not have can be refused too.
func TestRefuseOnePlan(t *testing.T) {
	forEachPlan(t, func(t *testing.T, plan string) {
		ctx := context.Background()
		other := billing.RenewalLockPlanPass
		if plan == other {
			other = billing.RenewalLockPlanUnlimited
		}
		p := startPlan(t, plan)
		refuse := func(plan string, want bool) {
			t.Helper()
			if changed, err := p.LockPlanRenewal(ctx, "acct_x", plan, "terms"); err != nil || changed != want {
				t.Fatalf("refuse %s: %v %v", plan, changed, err)
			}
		}
		allowed := func(plan string, want error) {
			t.Helper()
			if err := p.store.PlanRenewalAllowed(ctx, "acct_x", plan, ""); !errors.Is(err, want) {
				t.Fatalf("buy %s: %v, want %v", plan, err, want)
			}
		}
		notices := func(want int) {
			t.Helper()
			if got, err := p.store.ListPlanNonRenewalNotices(ctx, 0, 100, *p.now); err != nil || len(got) != want {
				t.Fatalf("notices %+v %v, want %d", got, err, want)
			}
		}
		renewalOff := func(want bool) {
			t.Helper()
			if got := p.fake.subs["sub_x"]["cancel_at_period_end"]; got != want {
				t.Fatalf("renewal off %v, want %v", got, want)
			}
		}

		// The account does not have the other plan: nothing stops, no email.
		refuse(other, true)
		refuse(other, false)
		refusedPlans(t, p.store, "acct_x", *p.now, other)
		allowed(other, billing.ErrPlanNotRenewed)
		allowed(plan, nil)
		renewalOff(false)
		notices(0)

		refuse(plan, true)
		refuse(plan, false)
		renewalOff(true)
		notices(1)
		allowed(plan, billing.ErrPlanNotRenewed)
		if st := refusedPlans(t, p.store, "acct_x", *p.now, plan, other); len(st.Locks) != 2 || st.Locks[0].StripeSubscriptionID != "sub_x" {
			t.Fatalf("locks %+v", st.Locks)
		}

		if changed, err := p.store.UnlockPlanRenewal(ctx, "acct_x", other, "reviewed", *p.now); err != nil || !changed {
			t.Fatalf("allow %s: %v %v", other, changed, err)
		}
		refusedPlans(t, p.store, "acct_x", *p.now, plan)
		allowed(other, nil)
		allowed(plan, billing.ErrPlanNotRenewed)
		notices(1)

		// A lifted refusal does not stand in the way of a new one.
		refuse(other, true)
		refusedPlans(t, p.store, "acct_x", *p.now, other, plan)
		allowed(other, billing.ErrPlanNotRenewed)
	})
}

// A refusal of all on top of one plan keeps the earlier one when it is lifted.
// Meanwhile a single plan can be neither refused nor allowed.
func TestRefuseAllOnTopOfOnePlan(t *testing.T) {
	forEachPlan(t, func(t *testing.T, plan string) {
		ctx := context.Background()
		p := startPlan(t, plan)
		if _, err := p.LockPlanRenewal(ctx, "acct_x", plan, "terms"); err != nil {
			t.Fatal(err)
		}
		if err := p.ban(billing.RenewalLockModePeriodEnd); err != nil {
			t.Fatal(err)
		}
		refusedPlans(t, p.store, "acct_x", *p.now, "all", plan)
		for _, one := range []string{billing.RenewalLockPlanPass, billing.RenewalLockPlanUnlimited} {
			if changed, err := p.LockPlanRenewal(ctx, "acct_x", one, "again"); changed || !errors.Is(err, billing.ErrAllSubscriptionsRefused) {
				t.Fatalf("refuse %s: %v %v", one, changed, err)
			}
			if changed, err := p.store.UnlockPlanRenewal(ctx, "acct_x", one, "reviewed", *p.now); changed || !errors.Is(err, billing.ErrAllSubscriptionsRefused) {
				t.Fatalf("allow %s: %v %v", one, changed, err)
			}
		}
		if st := refusedPlans(t, p.store, "acct_x", *p.now, "all", plan); len(st.Locks) != 1 {
			t.Fatalf("locks %+v", st.Locks)
		}
		if changed, err := p.store.UnbanSubscriptions(ctx, "acct_x", "reviewed", *p.now); err != nil || !changed {
			t.Fatalf("allow all: %v %v", changed, err)
		}
		refusedPlans(t, p.store, "acct_x", *p.now, plan)
		if changed, err := p.store.UnlockPlanRenewal(ctx, "acct_x", plan, "reviewed", *p.now); err != nil || !changed {
			t.Fatalf("allow: %v %v", changed, err)
		}
		refusedPlans(t, p.store, "acct_x", *p.now)
	})
}

// Refusing one plan closes the open pages of that plan only.
func TestRefusalClosesPagesOfThePlan(t *testing.T) {
	forEachPlan(t, func(t *testing.T, plan string) {
		p := startPlan(t, plan)
		if _, err := p.store.BindStripeCustomer(context.Background(), "acct_x", "cus_acct_x", *p.now); err != nil {
			t.Fatal(err)
		}
		for _, product := range []string{"unlimited", "pass", ""} {
			p.fake.openPages = append(p.fake.openPages, map[string]any{"id": "cs_" + product, "status": "open", "metadata": map[string]any{"account_id": "acct_x", "malibu_product": product}})
		}
		if _, err := p.LockPlanRenewal(context.Background(), "acct_x", plan, "terms"); err != nil {
			t.Fatal(err)
		}
		for _, product := range []string{"unlimited", "pass", ""} {
			if closed := len(p.fake.forms["POST /v1/checkout/sessions/cs_"+product+"/expire"]) > 0; closed != (product == plan) {
				t.Errorf("page %q closed: %t", product, closed)
			}
		}
	})
}

// Refusing Unlimited ends a purchase that is not finished, and refunds a payment
// that still arrives. No plan ran, so there is no email.
func TestRefuseUnlimitedEndsUnfinishedPurchase(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx, end := context.Background(), now.Add(30*24*time.Hour)
	fake.addSub("sub_i", "acct_i", "monthly", "incomplete", 1, *now, end)
	postStripeEvent(t, svc, *now, "evt_i", "customer.subscription.created", map[string]any{"id": "sub_i"})
	if changed, err := svc.LockPlanRenewal(ctx, "acct_i", "unlimited", "terms"); err != nil || !changed || len(fake.deleted) != 1 {
		t.Fatalf("refuse: %v %v, ended %v", changed, err, fake.deleted)
	}
	fake.addInvoice("in_i", "sub_i", "acct_i", "pi_i", "subscription_create", "fp_i", billing.UnlimitedMonthlyCentsPerSeat, 1, *now, end)
	if rec := postStripeEvent(t, svc, *now, "evt_i2", "invoice.paid", map[string]any{"id": "in_i"}); rec.Code != http.StatusOK || len(fake.forms["POST /v1/refunds"]) != 1 {
		t.Fatalf("invoice.paid %d %s, refunds %d", rec.Code, rec.Body, len(fake.forms["POST /v1/refunds"]))
	}
	if got, err := store.ListPlanNonRenewalNotices(ctx, 0, 100, now.Add(time.Hour)); err != nil || len(got) != 0 {
		t.Fatalf("notices %+v %v", got, err)
	}
}

// leavingStore is a caller that leaves as soon as the refusal is written.
type leavingStore struct {
	*deadlineStore
	leave context.CancelFunc
}

func (s *leavingStore) RefusePlan(ctx context.Context, accountID, plan, note string, now time.Time) (bool, error) {
	defer s.leave()
	return s.deadlineStore.RefusePlan(ctx, accountID, plan, note, now)
}

func (s *leavingStore) BanSubscriptionsWithID(ctx context.Context, accountID, note string, now time.Time, locks ...billing.PlanLock) (int64, bool, error) {
	defer s.leave()
	return s.deadlineStore.BanSubscriptionsWithID(ctx, accountID, note, now, locks...)
}

// A stop goes on when its caller leaves, but not without a time limit.
func TestRefusalHasTimeLimit(t *testing.T) {
	forEachPlan(t, func(t *testing.T, plan string) {
		for _, all := range []bool{false, true} {
			p := startPlan(t, plan)
			ctx, leave := context.WithCancel(context.Background())
			ds := &deadlineStore{Store: p.store}
			p.Service.store = &leavingStore{ds, leave}
			var err error
			if all {
				_, err = p.BanSubscriptions(ctx, "acct_x", billing.RenewalLockModePeriodEnd, "terms")
			} else {
				_, err = p.LockPlanRenewal(ctx, "acct_x", plan, "terms")
			}
			if err != nil || p.fake.subs["sub_x"]["cancel_at_period_end"] != true {
				t.Fatalf("all=%t: %v, subscription %v", all, err, p.fake.subs["sub_x"])
			}
			if ds.left <= 0 || ds.left > 2*planStopCap {
				t.Fatalf("all=%t: time limit %s", all, ds.left)
			}
		}
	})
}
