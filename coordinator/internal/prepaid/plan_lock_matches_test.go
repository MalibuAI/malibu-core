package prepaid

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

// matchedPlans gives acct_x and acct_m a running Unlimited plan each and turns
// matching on. A card of acct_x that acct_m used matches them.
func matchedPlans(t *testing.T) (svc *Service, store *billing.Store, fake *fakeUnlimitedStripe, now *time.Time, match func()) {
	t.Helper()
	svc, store, fake, now = newUnlimitedTestService(t)
	end := now.Add(30 * 24 * time.Hour)
	for _, a := range []string{"x", "m"} {
		fake.addSub("sub_"+a, "acct_"+a, "monthly", "active", 1, *now, end)
		fake.addInvoice("in_"+a, "sub_"+a, "acct_"+a, "pi_"+a, "subscription_create", "fp_"+a, billing.UnlimitedMonthlyCentsPerSeat, 1, *now, end)
		if rec := postStripeEvent(t, svc, *now, "evt_"+a, "invoice.paid", map[string]any{"id": "in_" + a}); rec.Code != http.StatusOK {
			t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
		}
	}
	if err := store.SetSubscriptionBanMatching(context.Background(), true, *now); err != nil {
		t.Fatal(err)
	}
	return svc, store, fake, now, func() {
		t.Helper()
		if err := store.NoteSubscriptionCard(context.Background(), "acct_m", "fp_x", *now); err != nil {
			t.Fatal(err)
		}
	}
}

// stopPass runs one background pass of unfinished stops to its end.
func stopPass(svc *Service) {
	svc.planStopsRetryAt = time.Time{}
	svc.startPlanStopRetry(context.Background())
	svc.background.Wait()
}

// The lock of a matched account is there before Stripe is called. A failure or
// a restart leaves it to the next pass, and the period that was paid runs on,
// also when the other account's plan ended at once.
func TestMatchedPlanStopsAtPeriodEnd(t *testing.T) {
	ctx := context.Background()
	for name, stop := range map[string]func(svc *Service) error{
		"ban now": func(svc *Service) error {
			_, err := svc.BanSubscriptions(ctx, "acct_x", billing.RenewalLockModeNow, "terms")
			return err
		},
		"no ban": func(svc *Service) error {
			_, err := svc.LockPlanRenewal(ctx, "acct_x", "unlimited", "terms")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			svc, store, fake, now, match := matchedPlans(t)
			if err := stop(svc); err != nil {
				t.Fatal(err)
			}
			match()
			client := svc.stripeClient
			svc.stripeClient = newStripeAPIClient("http://127.0.0.1:1", "sk_test_123456")
			stopPass(svc)
			if left, err := store.UnfinishedPlanStops(ctx, 10, *now); err != nil || len(left) != 1 || left[0].AccountID != "acct_m" || left[0].Mode != billing.RenewalLockModePeriodEnd {
				t.Fatalf("after a failure %+v %v", left, err)
			}
			notices := func() (out []billing.PlanNonRenewalNotice) {
				t.Helper()
				all, err := store.ListPlanNonRenewalNotices(ctx, 0, 100, *now)
				if err != nil {
					t.Fatal(err)
				}
				for _, n := range all {
					if n.AccountID == "acct_m" {
						out = append(out, n)
					}
				}
				return out
			}
			if got := notices(); len(got) != 0 {
				t.Fatalf("an email before Stripe confirmed: %+v", got)
			}

			restarted := New(svc.cfg, store)
			restarted.now, restarted.stripeClient = svc.now, client
			stopPass(restarted)
			if s := fake.subs["sub_m"]; s["cancel_at_period_end"] != true || s["status"] != "active" || !unlimitedActive(t, store, "acct_m", *now).Active {
				t.Fatalf("matched plan %v", s)
			}
			if left, err := store.UnfinishedPlanStops(ctx, 10, *now); err != nil || len(left) != 0 {
				t.Fatalf("unfinished %+v %v", left, err)
			}
			if got := notices(); len(got) != 1 || got[0].PeriodEndUTC == "" || got[0].Banned != (name == "ban now") || got[0].Source != "operator" {
				t.Fatalf("notices %+v", got)
			}
			err := restarted.ResumeUnlimited(ctx, "acct_m")
			if code, _, refused := billing.PlanRefusal(err); !refused || (code == billing.PlanNotRenewedCode) != (name == "no ban") {
				t.Fatalf("resume: %v", err)
			}

			// After an appeal the customer turns the renewal back on, and it stays on.
			if _, err := store.ReleaseSubscriptionMatches(ctx, "acct_m", "family", *now); err != nil {
				t.Fatal(err)
			}
			if err := restarted.ResumeUnlimited(ctx, "acct_m"); err != nil {
				t.Fatal(err)
			}
			stopPass(restarted)
			if fake.subs["sub_m"]["cancel_at_period_end"] == true {
				t.Fatal("a released match stopped the plan again")
			}
		})
	}
}

// releaseAfterList releases the match between the list of unfinished stops and
// the stop itself.
type releaseAfterList struct {
	*billing.Store
	release func()
}

func (s *releaseAfterList) UnfinishedPlanStopsAfter(ctx context.Context, after billing.UnfinishedPlanStop, limit int, now time.Time) ([]billing.UnfinishedPlanStop, error) {
	list, err := s.Store.UnfinishedPlanStopsAfter(ctx, after, limit, now)
	s.release()
	return list, err
}

func TestMatchReleasedBeforeTheStop(t *testing.T) {
	svc, store, fake, now, match := matchedPlans(t)
	ctx := context.Background()
	if _, err := svc.LockPlanRenewal(ctx, "acct_x", "unlimited", "terms"); err != nil {
		t.Fatal(err)
	}
	match()
	svc.retryPlanStops(ctx, &releaseAfterList{store, func() {
		if changed, err := store.ReleaseSubscriptionMatches(ctx, "acct_m", "family", *now); err != nil || !changed {
			t.Errorf("release %v %v", changed, err)
		}
	}})
	if fake.subs["sub_m"]["cancel_at_period_end"] == true {
		t.Fatal("a released match stopped the plan")
	}
}

// A matched plan whose renewal payment failed ends at once, as under a lock of
// its own.
func TestMatchedUnpaidPlanEnds(t *testing.T) {
	svc, store, fake, now, match := matchedPlans(t)
	ctx := context.Background()
	if _, err := svc.LockPlanRenewal(ctx, "acct_x", "unlimited", "terms"); err != nil {
		t.Fatal(err)
	}
	end := now.Add(30 * 24 * time.Hour)
	fake.mu.Lock()
	fake.subs["sub_m"]["status"] = "past_due"
	fake.subs["sub_m"]["current_period_start"], fake.subs["sub_m"]["current_period_end"] = end.Unix(), end.Add(30*24*time.Hour).Unix()
	fake.mu.Unlock()
	*now = end.Add(24 * time.Hour)
	match()
	stopPass(svc)
	if fake.subs["sub_m"]["status"] != "canceled" {
		t.Fatalf("Stripe can still charge: %v", fake.subs["sub_m"])
	}
	all, err := store.ListPlanNonRenewalNotices(ctx, 0, 100, *now)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range all {
		if n.AccountID == "acct_m" && n.EndedAtUTC != "" && !n.Banned {
			return
		}
	}
	t.Fatalf("notices %+v", all)
}

// A matched non-renewal lock on an account with no running plan must not swallow
// an operator's own direct refusal of that account.
func TestLockPlanRenewalDoesNotSwallowMatchedLock(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()
	end := now.Add(30 * 24 * time.Hour)
	fake.addSub("sub_x", "acct_x", "monthly", "active", 1, *now, end)
	fake.addInvoice("in_x", "sub_x", "acct_x", "pi_x", "subscription_create", "fp_x", billing.UnlimitedMonthlyCentsPerSeat, 1, *now, end)
	if rec := postStripeEvent(t, svc, *now, "evt_x", "invoice.paid", map[string]any{"id": "in_x"}); rec.Code != http.StatusOK {
		t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
	}
	if err := store.SetSubscriptionBanMatching(ctx, true, *now); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.LockPlanRenewal(ctx, "acct_x", "unlimited", "terms"); err != nil {
		t.Fatal(err)
	}
	if err := store.NoteSubscriptionCard(ctx, "acct_m", "fp_x", *now); err != nil {
		t.Fatal(err)
	}
	if changed, err := svc.LockPlanRenewal(ctx, "acct_m", "unlimited", "own lock"); err != nil || !changed {
		t.Fatalf("got changed=%t err=%v, want changed=true nil", changed, err)
	}
	st, err := store.RenewalLockStatusFor(ctx, "acct_m", *now)
	if err != nil {
		t.Fatal(err)
	}
	var own, matched bool
	for _, l := range st.Locks {
		if l.ReleasedAtUTC != "" || l.Plan != "unlimited" {
			continue
		}
		if l.MatchedLockID == 0 && l.MatchedBanID == 0 {
			own = true
		} else {
			matched = true
		}
	}
	if !own || !matched {
		t.Fatalf("locks %+v: want both own and matched active locks", st.Locks)
	}
}
