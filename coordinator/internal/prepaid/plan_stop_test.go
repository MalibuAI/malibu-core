package prepaid

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// listedStops is a store whose unfinished stops are given. Those without a
// subscription need no Stripe call.
type listedStops struct {
	*billing.Store
	stops   []billing.UnfinishedPlanStop
	listErr error
	slow    string                       // a check of this subscription uses up the pass
	after   []billing.UnfinishedPlanStop // the cursor of every list read
	checked []string
}

func (s *listedStops) UnfinishedPlanStopsAfter(_ context.Context, after billing.UnfinishedPlanStop, limit int, _ time.Time) ([]billing.UnfinishedPlanStop, error) {
	s.after = append(s.after, after)
	if s.listErr != nil {
		return nil, s.listErr
	}
	i := slices.Index(s.stops, after) + 1
	return s.stops[i:min(len(s.stops), i+limit)], nil
}

func (s *listedStops) PlanStopped(ctx context.Context, _, _, subID string) (bool, error) {
	s.checked = append(s.checked, subID)
	if subID == s.slow {
		<-ctx.Done()
		return false, ctx.Err()
	}
	return false, nil
}

func newListedStops(t *testing.T, n int) (*Service, *listedStops, *time.Time) {
	t.Helper()
	svc, store, _, now := newUnlimitedTestService(t)
	ls := &listedStops{Store: store}
	for i := range n {
		ls.stops = append(ls.stops, billing.UnfinishedPlanStop{AccountID: fmt.Sprintf("acct_%03d", i), Plan: billing.RenewalLockPlanUnlimited, Mode: billing.RenewalLockModePeriodEnd})
	}
	svc.store = ls
	return svc, ls, now
}

// The tick finishes a stop that Stripe did not take.
func TestTickFinishesPlanStop(t *testing.T) {
	p := startPlan(t, billing.RenewalLockPlanUnlimited)
	p.stripeDown(t, func() error { return p.ban(billing.RenewalLockModePeriodEnd) })
	p.tick(context.Background())
	p.background.Wait()
	if p.fake.subs["sub_x"]["cancel_at_period_end"] != true {
		t.Fatal("the tick did not stop the plan")
	}
}

// Each pass goes on after the last stop of the one before, and starts again at
// the end of the list, also when that is the end of a full batch.
func TestPlanStopPassesCoverTheList(t *testing.T) {
	start := billing.UnfinishedPlanStop{}
	for name, tc := range map[string]struct {
		stops int
		want  func([]billing.UnfinishedPlanStop) []billing.UnfinishedPlanStop
	}{
		"part of a batch left": {planStopRetryBatch + 1, func(s []billing.UnfinishedPlanStop) []billing.UnfinishedPlanStop {
			return []billing.UnfinishedPlanStop{start, s[planStopRetryBatch-1], start}
		}},
		"nothing left": {planStopRetryBatch, func(s []billing.UnfinishedPlanStop) []billing.UnfinishedPlanStop {
			last := s[planStopRetryBatch-1]
			return []billing.UnfinishedPlanStop{start, last, start, last, start}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			svc, ls, _ := newListedStops(t, tc.stops)
			for range 3 {
				svc.retryPlanStops(context.Background(), ls)
			}
			if want := tc.want(ls.stops); !slices.Equal(ls.after, want) {
				t.Fatalf("lists read after %+v, want %+v", ls.after, want)
			}
		})
	}
}

// Passes are 10 minutes apart. One that ran out of time goes on after 1 minute,
// behind the stop that was slow, and one without a list at the next tick.
func TestPlanStopPassTimes(t *testing.T) {
	setup := func(t *testing.T) (*listedStops, *time.Time, func(want int)) {
		svc, ls, now := newListedStops(t, 0)
		return ls, now, func(want int) {
			t.Helper()
			svc.planStopBudget = 500 * time.Millisecond
			svc.startPlanStopRetry(context.Background())
			svc.background.Wait()
			if len(ls.after) != want {
				t.Fatalf("%d lists read by %s, want %d", len(ls.after), now.Format(time.TimeOnly), want)
			}
		}
	}
	t.Run("finished", func(t *testing.T) {
		_, now, tick := setup(t)
		tick(1)
		*now = now.Add(planStopRetryWait - time.Second)
		tick(1)
		*now = now.Add(time.Second)
		tick(2)
	})
	t.Run("out of time", func(t *testing.T) {
		ls, now, tick := setup(t)
		pass := func(sub string) billing.UnfinishedPlanStop {
			return billing.UnfinishedPlanStop{AccountID: "acct_" + sub, Plan: billing.RenewalLockPlanPass, Mode: billing.RenewalLockModePeriodEnd, StripeSubscriptionID: sub}
		}
		ls.stops, ls.slow = []billing.UnfinishedPlanStop{pass("sub_a"), pass("sub_b")}, "sub_a"
		tick(1)
		*now = now.Add(planStopRetryShort - time.Second)
		tick(1)
		*now = now.Add(time.Second)
		tick(2)
		if ls.after[1] != ls.stops[0] || !slices.Equal(ls.checked, []string{"sub_a", "sub_b"}) {
			t.Fatalf("second pass after %+v, checked %v", ls.after[1], ls.checked)
		}
	})
	t.Run("no list", func(t *testing.T) {
		ls, _, tick := setup(t)
		ls.listErr = errors.New("busy")
		tick(1)
		tick(2)
	})
}

// A plan under both kinds of lock is listed once, to be ended at once.
func TestPlanUnderNowLockIsListedOnce(t *testing.T) {
	forEachPlan(t, func(t *testing.T, plan string) {
		p := startPlan(t, plan)
		ctx := context.Background()
		for _, mode := range []string{billing.RenewalLockModePeriodEnd, billing.RenewalLockModeNow} {
			if _, err := p.store.LockPlanRenewal(ctx, "acct_x", plan, billing.RenewalLockSourceOperator, mode, "sub_x", "terms", *p.now); err != nil {
				t.Fatal(err)
			}
			if got, err := p.store.UnfinishedPlanStops(ctx, 10, *p.now); err != nil || len(got) != 1 || got[0].Mode != mode {
				t.Fatalf("%s: %+v %v", mode, got, err)
			}
		}
	})
}

// A Pass whose renewal is not paid ends at once, and stays unfinished until its
// open invoice is voided.
func TestUnpaidPassEndsAtOnce(t *testing.T) {
	ctx := context.Background()
	for _, status := range []string{"active", "past_due", "unpaid", "paused"} {
		t.Run(status, func(t *testing.T) {
			p := startPlan(t, billing.RenewalLockPlanPass)
			*p.now = p.end.Add(time.Hour)
			p.rollOver()
			p.fake.subs["sub_x"]["status"], p.fake.invoices["in_x2"]["status"], p.fake.failVoid = status, "open", 1
			stop := func() error {
				return p.stopPlan(ctx, p.store, "acct_x", billing.RenewalLockPlanPass, billing.RenewalLockModePeriodEnd, "sub_x")
			}
			if _, err := p.store.LockPlanRenewal(ctx, "acct_x", billing.RenewalLockPlanPass, billing.RenewalLockSourceOperator, billing.RenewalLockModePeriodEnd, "sub_x", "terms", *p.now); err != nil {
				t.Fatal(err)
			}
			if err := stop(); !errors.Is(err, ErrStripeUpstream) {
				t.Fatalf("invoice not voided: %v", err)
			}
			if left, err := p.store.UnfinishedPlanStops(ctx, 10, *p.now); err != nil || len(left) != 1 {
				t.Fatalf("unfinished %+v %v", left, err)
			}
			if err := stop(); err != nil {
				t.Fatal(err)
			}
			if left, err := p.store.UnfinishedPlanStops(ctx, 10, *p.now); err != nil || len(left) != 0 || len(p.fake.deleted) != 1 || p.fake.invoices["in_x2"]["status"] != "void" {
				t.Fatalf("unfinished %+v %v, ended %v, invoice %v", left, err, p.fake.deleted, p.fake.invoices["in_x2"]["status"])
			}
		})
	}
}

// A Pass stop that waited for another one checks the lock after the wait: it
// may have been released meanwhile.
func TestPassStopChecksLockAfterWaiting(t *testing.T) {
	for _, mode := range []string{billing.RenewalLockModePeriodEnd, billing.RenewalLockModeNow} {
		t.Run(mode, func(t *testing.T) {
			p := startPlan(t, billing.RenewalLockPlanPass)
			ctx := context.Background()
			if _, err := p.store.BanSubscriptions(ctx, "acct_x", "terms", *p.now, billing.PlanLock{Plan: billing.RenewalLockPlanPass, Mode: mode, StripeSubscriptionID: "sub_x"}); err != nil {
				t.Fatal(err)
			}
			var other sync.Mutex // held by another stop
			other.Lock()
			p.passStopLocks.Store("acct_x", &other)
			done := make(chan error, 1)
			go func() { done <- p.stopPlan(ctx, p.store, "acct_x", billing.RenewalLockPlanPass, mode, "sub_x") }()
			select {
			case err := <-done:
				t.Fatalf("did not wait: %v", err)
			case <-time.After(100 * time.Millisecond):
			}
			if _, err := p.store.UnbanSubscriptions(ctx, "acct_x", "reviewed", *p.now); err != nil {
				t.Fatal(err)
			}
			other.Unlock()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if sub := p.fake.subs["sub_x"]; sub["status"] != "active" || sub["cancel_at_period_end"] != false {
				t.Fatalf("a released lock stopped the Pass: %v", sub)
			}
		})
	}
}

// A page made while the ban or the lock began is closed and not returned.
func TestStopWhileCheckoutPageIsMade(t *testing.T) {
	ctx := context.Background()
	forEachPlan(t, func(t *testing.T, plan string) {
		for name, stop := range map[string]func(*billing.Store, time.Time) (bool, error){
			"ban": func(s *billing.Store, now time.Time) (bool, error) {
				return s.BanSubscriptions(ctx, "acct_n", "terms", now)
			},
			"lock": func(s *billing.Store, now time.Time) (bool, error) {
				return s.LockPlanRenewal(ctx, "acct_n", plan, billing.RenewalLockSourceOperator, billing.RenewalLockModePeriodEnd, "", "terms", now)
			},
		} {
			t.Run(name, func(t *testing.T) {
				svc, store, fake, now := newUnlimitedTestService(t)
				cfg := enablePassForTest(store)
				cfg.RevocationEnabled = true
				store.SetPassPlanConfig(cfg)
				fake.onCheckout = func() {
					if _, err := stop(store, *now); err != nil {
						t.Error(err)
					}
				}
				var res UnlimitedCheckoutResult
				var err error
				if plan == billing.RenewalLockPlanPass {
					res, err = svc.CreatePassCheckout(ctx, PassCheckoutRequest{AccountID: "acct_n", Tier: billing.PassTierStandard, SuccessURL: "https://malibu.tech/ok", CancelURL: "https://malibu.tech/no"})
				} else {
					res, err = svc.CreateUnlimitedCheckout(ctx, UnlimitedCheckoutRequest{AccountID: "acct_n", Mode: "monthly", Seats: 1, SuccessURL: "https://malibu.tech/ok", CancelURL: "https://malibu.tech/no"})
				}
				if _, _, refused := billing.PlanRefusal(err); !refused || res.URL != "" {
					t.Fatalf("page returned: %+v %v", res, err)
				}
				if n := len(fake.forms["POST /v1/checkout/sessions/cs_1/expire"]); n != 1 {
					t.Fatalf("page closed %d times", n)
				}
			})
		}
	})
}

// A lock closes the open pages of its plan and a ban those of every plan. Pages
// for a top-up, and those of another account, stay open.
func TestStopClosesOnlyPlanPages(t *testing.T) {
	ctx := context.Background()
	page := func(id, account, product string) any {
		meta := map[string]any{"account_id": account}
		if product != "" {
			meta["malibu_product"] = product
		}
		return map[string]any{"id": id, "status": "open", "metadata": meta}
	}
	forEachPlan(t, func(t *testing.T, plan string) {
		for _, ban := range []bool{false, true} {
			t.Run(fmt.Sprintf("ban=%t", ban), func(t *testing.T) {
				p := startPlan(t, plan)
				if _, err := p.store.BindStripeCustomer(ctx, "acct_x", "cus_acct_x", *p.now); err != nil {
					t.Fatal(err)
				}
				p.fake.openPages = []any{page("cs_unlimited", "acct_x", "unlimited"), page("cs_pass", "acct_x", "pass"), page("cs_topup", "acct_x", ""), page("cs_other", "acct_y", plan)}
				var err error
				if ban {
					_, err = p.BanSubscriptions(ctx, "acct_x", billing.RenewalLockModePeriodEnd, "terms")
				} else {
					_, err = p.LockPlanRenewal(ctx, "acct_x", plan, "terms")
				}
				if err != nil {
					t.Fatal(err)
				}
				for id, want := range map[string]bool{"cs_unlimited": ban || plan == "unlimited", "cs_pass": ban || plan == "pass", "cs_topup": false, "cs_other": false} {
					if closed := len(p.fake.forms["POST /v1/checkout/sessions/"+id+"/expire"]) > 0; closed != want {
						t.Errorf("%s closed: %t, want %t", id, closed, want)
					}
				}
			})
		}
	})
}

// An automatic stop of a Pass follows the same rule as another stop: a paid
// period runs out, and an unpaid one ends at once.
func TestAutomaticPassStop(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		status, invoice string
		during          bool // the period begins while renewal is turned off
		ended           bool
	}{
		"paid":               {"active", "paid", false, false},
		"not charged yet":    {"active", "draft", false, true},
		"payment failed":     {"past_due", "open", false, true},
		"begins in the stop": {"active", "draft", true, true},
	} {
		t.Run(name, func(t *testing.T) {
			p := startPlan(t, billing.RenewalLockPlanPass)
			*p.now = p.end.Add(time.Minute)
			if tc.during {
				p.fake.onRenewalChange = p.rollOver
			} else {
				p.rollOver()
			}
			p.fake.subs["sub_x"]["status"], p.fake.invoices["in_x2"]["status"] = tc.status, tc.invoice
			if err := p.SetPassCancelAtPeriodEnd(ctx, "sub_x", true); err != nil || p.fake.subs["sub_x"]["cancel_at_period_end"] != false {
				t.Fatalf("stopped without a lock: %v", err)
			}
			if _, err := p.store.LockPlanRenewal(ctx, "acct_x", billing.RenewalLockPlanPass, billing.RenewalLockSourceAutomatic, billing.RenewalLockModePeriodEnd, "sub_x", "auto", *p.now); err != nil {
				t.Fatal(err)
			}
			if err := p.SetPassCancelAtPeriodEnd(ctx, "sub_x", true); err != nil {
				t.Fatal(err)
			}
			row, ok, err := p.store.GetPassSubscriptionByID(ctx, "sub_x")
			if err != nil || !ok || (row.Status == "canceled") != tc.ended || (len(p.fake.deleted) == 1) != tc.ended {
				t.Fatalf("ledger %+v %v %v, ended %v", row, ok, err, p.fake.deleted)
			}
			if !tc.ended && !row.CancelAtPeriodEnd {
				t.Fatal("renewal is still on")
			}
			if left, err := p.store.UnfinishedPlanStops(ctx, 10, *p.now); err != nil || len(left) != 0 {
				t.Fatalf("unfinished %+v %v", left, err)
			}
			// An automatic Pass stop that ends an unpaid period records the
			// subscription as Malibu-stopped, so a late payment is refused
			// without a strike even after the lock is unlocked.
			if tc.ended {
				if _, err := p.store.UnlockPlanRenewal(ctx, "acct_x", billing.RenewalLockPlanPass, "released", *p.now); err != nil {
					t.Fatal(err)
				}
				_, _, err := p.store.CheckAndMintPassInvoice(ctx, billing.PassInvoiceInput{
					InvoiceID:      "in_late",
					SubscriptionID: "sub_x",
					AccountID:      "acct_x",
					Tier:           row.Tier,
					AmountCents:    499,
					PeriodStartMs:  p.now.UnixMilli(),
					PeriodEndMs:    p.now.Add(billing.PlanDuration).UnixMilli(),
					Card:           billing.PassCardTelemetry{Fingerprint: "fp_late"},
				}, *p.now)
				if !errors.Is(err, billing.ErrPlanNotRenewed) {
					t.Fatalf("late payment after unlock: got %v, want ErrPlanNotRenewed", err)
				}
			}
		})
	}
}

// A payment that succeeds while a subscription event waits for another stop
// keeps its period: the event reads the subscription again after the wait.
func TestEventReadsSubscriptionAfterWaiting(t *testing.T) {
	forEachPlan(t, func(t *testing.T, plan string) {
		p := startPlan(t, plan)
		*p.now = p.end.Add(time.Minute)
		p.rollOver()
		p.fake.subs["sub_x"]["status"], p.fake.invoices["in_x2"]["status"] = "past_due", "open"
		if _, err := p.store.LockPlanRenewal(context.Background(), "acct_x", plan, billing.RenewalLockSourceOperator, billing.RenewalLockModePeriodEnd, "sub_x", "terms", *p.now); err != nil {
			t.Fatal(err)
		}
		var other sync.Mutex // held by another stop
		other.Lock()
		locks := &p.unlimitedRenewalLocks
		if plan == billing.RenewalLockPlanPass {
			locks = &p.passStopLocks
		}
		locks.Store("acct_x", &other)
		done := make(chan struct{})
		go func() {
			defer close(done)
			p.sendUpdated(t, http.StatusOK)
		}()
		select {
		case <-done:
			t.Fatal("did not wait")
		case <-time.After(100 * time.Millisecond):
		}
		p.fake.mu.Lock()
		p.fake.subs["sub_x"]["status"], p.fake.invoices["in_x2"]["status"] = "active", "paid"
		p.fake.mu.Unlock()
		other.Unlock()
		<-done
		if sub := p.fake.subs["sub_x"]; len(p.fake.deleted) != 0 || sub["cancel_at_period_end"] != true {
			t.Fatalf("ended %v, subscription %v", p.fake.deleted, sub)
		}
	})
}

// deadlineStore records the time limit of the last lock check.
type deadlineStore struct {
	*billing.Store
	left time.Duration
}

func (s *deadlineStore) PlanStopped(ctx context.Context, accountID, plan, subID string) (bool, error) {
	s.left = 0
	if end, ok := ctx.Deadline(); ok && ctx.Err() == nil {
		s.left = time.Until(end)
	}
	return s.Store.PlanStopped(ctx, accountID, plan, subID)
}

// A stop goes on when its caller leaves, but not without a time limit.
func TestPlanStopHasTimeLimit(t *testing.T) {
	forEachPlan(t, func(t *testing.T, plan string) {
		for _, ban := range []bool{false, true} {
			p := startPlan(t, plan)
			ds := &deadlineStore{Store: p.store}
			p.Service.store = ds
			var err error
			if ban {
				_, err = p.BanSubscriptions(context.Background(), "acct_x", billing.RenewalLockModePeriodEnd, "terms")
			} else {
				_, err = p.LockPlanRenewal(context.Background(), "acct_x", plan, "terms")
			}
			if err != nil {
				t.Fatal(err)
			}
			if ds.left <= 0 || ds.left > 2*planStopCap {
				t.Fatalf("ban=%t: time limit %s", ban, ds.left)
			}
		}
	})
}

// releasedStore answers only the first check with a lock: it was released
// during the work.
type releasedStore struct {
	*billing.Store
	checks int
}

func (s *releasedStore) PlanStopped(context.Context, string, string, string) (bool, error) {
	s.checks++
	return s.checks == 1, nil
}

// The lock is checked again right before the change in Stripe.
func TestPlanStopChecksLockBeforeWrite(t *testing.T) {
	forEachPlan(t, func(t *testing.T, plan string) {
		p := startPlan(t, plan)
		rs := &releasedStore{Store: p.store}
		p.Service.store = rs
		if err := p.stopPlan(context.Background(), rs, "acct_x", plan, billing.RenewalLockModePeriodEnd, "sub_x"); err != nil {
			t.Fatal(err)
		}
		if rs.checks != 2 || p.fake.subs["sub_x"]["cancel_at_period_end"] != false {
			t.Fatalf("%d checks, subscription %v", rs.checks, p.fake.subs["sub_x"])
		}
	})
}

// A subscription event that names another account than the ledger changes
// nothing, also when that account is banned.
func TestEventOfAnotherAccountIsRefused(t *testing.T) {
	ctx := context.Background()
	forEachPlan(t, func(t *testing.T, plan string) {
		p := startPlan(t, plan)
		if _, err := p.store.BanSubscriptions(ctx, "acct_y", "terms", *p.now); err != nil {
			t.Fatal(err)
		}
		meta := maps.Clone(p.event()["metadata"].(map[string]any))
		meta["account_id"] = "acct_y"
		p.fake.subs["sub_x"]["metadata"] = meta
		rec := postStripeEvent(t, p.Service, *p.now, "evt_y", "customer.subscription.updated", map[string]any{"id": "sub_x", "metadata": meta})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "customer_mismatch") {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		if sub := p.fake.subs["sub_x"]; len(p.fake.deleted) != 0 || sub["cancel_at_period_end"] != false {
			t.Fatalf("ended %v, subscription %v", p.fake.deleted, sub)
		}
	})
}

// A bad note is refused before the plan is looked up.
func TestLockPlanRenewalChecksNoteFirst(t *testing.T) {
	svc, _, _, _ := newUnlimitedTestService(t)
	for _, note := range []string{"", " ", "a\x00b", strings.Repeat("n", 501)} {
		if _, err := svc.LockPlanRenewal(context.Background(), "acct_none", billing.RenewalLockPlanPass, note); !errors.Is(err, billing.ErrPlanInvalidInput) {
			t.Fatalf("note %q: %v", note, err)
		}
	}
}
