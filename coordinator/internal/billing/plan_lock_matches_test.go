package billing

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// lockMatchFixture has the banned account "a" and its matched account
// "m", which share the card fp_1, and "o", which shares nothing.
type lockMatchFixture struct {
	*testing.T
	s   *Store
	ctx context.Context
	now time.Time
}

func newLockMatchFixture(t *testing.T, matching bool) *lockMatchFixture {
	f := &lockMatchFixture{t, newTestStripeBillingStore(t), context.Background(), time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)}
	f.matching(matching)
	f.card("a", "fp_1")
	f.card("m", "fp_1")
	f.card("o", "fp_9")
	return f
}

func (f *lockMatchFixture) must(err error) {
	f.Helper()
	if err != nil {
		f.Fatal(err)
	}
}

func (f *lockMatchFixture) matching(on bool) {
	f.Helper()
	f.must(f.s.SetSubscriptionBanMatching(f.ctx, on, f.now))
}

func (f *lockMatchFixture) card(acct, fp string) {
	f.Helper()
	mustExecTest(f.T, f.s, `INSERT INTO account_card_fingerprints (account_id, card_fingerprint, updated_at_utc) VALUES (?, ?, 'x')`, acct, fp)
}

func (f *lockMatchFixture) signIn(acct, c string) {
	f.Helper()
	f.must(f.s.NoteSubscriptionSignIns(f.ctx, acct, strings.Repeat(c, 64), f.now))
}

// pass starts a Pass (tier pass or pass_plus) that renews.
func (f *lockMatchFixture) pass(acct, tier string) {
	f.Helper()
	mustExecTest(f.T, f.s, `INSERT INTO pass_subscriptions (account_id, tier, stripe_subscription_id, status, current_period_start_ms, current_period_end_ms, created_at_utc, updated_at_utc)
VALUES (?, ?, ?, 'active', ?, ?, '', '')`, acct, tier, "sub_p_"+acct, f.now.UnixMilli(), f.now.Add(PlanDuration).UnixMilli())
}

func (f *lockMatchFixture) unlimited(acct string) {
	f.Helper()
	mustExecTest(f.T, f.s, `INSERT INTO unlimited_subscriptions (account_id, stripe_subscription_id, mode, agents, status, current_period_end_ms, created_at_utc, updated_at_utc)
VALUES (?, ?, 'monthly', 1, 'active', ?, '', '')`, acct, "sub_u_"+acct, f.now.Add(PlanDuration).UnixMilli())
}

func (f *lockMatchFixture) lock(acct, plan string) {
	f.Helper()
	if changed, err := f.s.LockPlanRenewal(f.ctx, acct, plan, "operator", "period_end", "", "terms", f.now); err != nil || !changed {
		f.Fatalf("lock %v %v", changed, err)
	}
}

func (f *lockMatchFixture) ban(acct string, locks ...PlanLock) {
	f.Helper()
	if _, err := f.s.BanSubscriptions(f.ctx, acct, "terms", f.now, locks...); err != nil {
		f.Fatal(err)
	}
}

func (f *lockMatchFixture) refresh() {
	f.Helper()
	f.must(f.s.RefreshSubscriptionBans(f.ctx, f.now))
}

// stops lists the plans whose renewal the next pass turns off, but not those of
// the account "a" itself.
func (f *lockMatchFixture) stops(want ...string) {
	f.Helper()
	list, err := f.s.UnfinishedPlanStops(f.ctx, 100, f.now)
	f.must(err)
	var got []string
	for _, u := range list {
		if u.AccountID != "a" {
			got = append(got, u.AccountID+" "+u.Plan+" "+u.Mode+" "+u.StripeSubscriptionID)
			if stopped, err := f.s.PlanStopped(f.ctx, u.AccountID, u.Plan, u.StripeSubscriptionID); err != nil || !stopped {
				f.Fatalf("listed but not stopped: %+v %v", u, err)
			}
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		f.Fatalf("stops %q, want %q", got, want)
	}
}

// buy is nil when the account can buy the plan.
func (f *lockMatchFixture) buy(acct, plan string, want error) {
	f.Helper()
	if err := planPurchaseAllowedQ(f.ctx, f.s.db, acct, plan); !errors.Is(err, want) || (want == nil && err != nil) {
		f.Fatalf("%s buys %s: %v, want %v", acct, plan, err, want)
	}
}

// resume is nil when the account can turn the renewal back on.
func (f *lockMatchFixture) resume(acct, plan string, want error) {
	f.Helper()
	if err := f.s.PlanRenewalAllowed(f.ctx, acct, plan, map[string]string{"pass": "sub_p_", "unlimited": "sub_u_"}[plan]+acct); !errors.Is(err, want) || (want == nil && err != nil) {
		f.Fatalf("%s resumes %s: %v, want %v", acct, plan, err, want)
	}
}

func (f *lockMatchFixture) releaseMatch(acct string) {
	f.Helper()
	if changed, err := f.s.ReleaseSubscriptionMatches(f.ctx, acct, "family", f.now); err != nil || !changed {
		f.Fatalf("release %v %v", changed, err)
	}
}

// A ban that stopped a plan stops the same plan of a matched account at the end
// of its period, also after a "now" ban. Its other plan runs on and is shown.
func TestBanStopsSamePlanOfMatchedAccount(t *testing.T) {
	const passStop, unlimitedStop = "m pass period_end sub_p_m", "m unlimited period_end sub_u_m"
	for name, tc := range map[string]struct {
		banned []string // the plans that the ban stopped
		mode   string
		tier   string // of m's Pass
		want   []string
	}{
		"pass":                       {[]string{"pass"}, "period_end", "pass", []string{passStop}},
		"a pass stops a pass plus":   {[]string{"pass"}, "period_end", "pass_plus", []string{passStop}},
		"unlimited, ended at once":   {[]string{"unlimited"}, "now", "pass", []string{unlimitedStop}},
		"both":                       {[]string{"pass", "unlimited"}, "period_end", "pass", []string{passStop, unlimitedStop}},
		"a ban that stopped no plan": {nil, "period_end", "pass", nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLockMatchFixture(t, true)
			for _, acct := range []string{"m", "o"} {
				f.pass(acct, tc.tier)
				f.unlimited(acct)
			}
			var locks []PlanLock
			for _, plan := range tc.banned {
				locks = append(locks, PlanLock{Plan: plan, Mode: tc.mode, StripeSubscriptionID: "sub_a"})
			}
			f.ban("a", locks...)
			f.stops(tc.want...)
			f.buy("m", "pass", ErrSubscriptionsUnavailable)
			f.buy("o", "pass", nil)
			f.refresh()
			st, err := f.s.RenewalLockStatusFor(f.ctx, "m", f.now)
			if err != nil || len(st.Locks) != len(tc.banned) || !st.SubscriptionsMatched {
				t.Fatalf("status %+v %v", st, err)
			}
			for _, l := range st.Locks {
				if l.MatchedBanID != st.Matches[0].BanID || l.BanID != 0 || l.Mode != "period_end" || l.StripeSubscriptionID == "" {
					t.Fatalf("lock %+v", l)
				}
			}
			// The operator sees on the banned account which plans run on others.
			st, err = f.s.RenewalLockStatusFor(f.ctx, "a", f.now)
			if err != nil || len(st.Matches) != 1 || !slices.Equal(st.Matches[0].RunningPlans, []string{"pass", "unlimited"}) || len(st.MatchedLocks) != len(tc.banned) {
				t.Fatalf("status of the banned account %+v %v", st, err)
			}
		})
	}
}

func TestMatchedBanLockIsReleased(t *testing.T) {
	setup := func(t *testing.T) *lockMatchFixture {
		f := newLockMatchFixture(t, true)
		f.pass("m", "pass")
		f.ban("a", PlanLock{"pass", "period_end", "sub_a"})
		f.stops("m pass period_end sub_p_m")
		f.resume("m", "pass", ErrSubscriptionsUnavailable)
		return f
	}
	free := func(f *lockMatchFixture) {
		f.Helper()
		for range 2 {
			f.stops()
			f.resume("m", "pass", nil)
			f.buy("m", "unlimited", nil)
			f.refresh() // the same ban does not lock it again
		}
	}
	t.Run("match", func(t *testing.T) {
		f := setup(t)
		f.releaseMatch("m")
		free(f)
		f.buy("a", "pass", ErrSubscriptionsUnavailable)
	})
	t.Run("ban", func(t *testing.T) {
		f := setup(t)
		if _, err := f.s.UnbanSubscriptions(f.ctx, "a", "reviewed", f.now); err != nil {
			t.Fatal(err)
		}
		free(f)
	})
	t.Run("only the lock", func(t *testing.T) {
		f := setup(t)
		if changed, err := f.s.UnlockPlanRenewal(f.ctx, "m", "pass", "reviewed", f.now); err != nil || !changed {
			t.Fatalf("%v %v", changed, err)
		}
		f.refresh()
		f.stops()
		f.buy("m", "pass", ErrSubscriptionsUnavailable) // the match stays
	})
	t.Run("not when it is banned itself", func(t *testing.T) {
		f := setup(t)
		id, _, err := f.s.BanSubscriptionsWithID(f.ctx, "m", "terms", f.now)
		f.must(err)
		if locked, changed, err := f.s.LockPlanRenewalForBan(f.ctx, "m", "pass", "period_end", "sub_p_m", "terms", id, f.now); err != nil || !locked || !changed {
			t.Fatalf("a lock of its own %v %v %v", locked, changed, err)
		}
		f.releaseMatch("m")
		f.stops("m pass period_end sub_p_m")
	})
	t.Run("switch", func(t *testing.T) {
		f := setup(t)
		f.matching(false)
		free(f)
		f.matching(true)
		f.stops("m pass period_end sub_p_m")
	})
}

// Only a plan that the ban or an operator stopped, and still stops, stops on a
// matched account, and never after its match was released.
func TestMatchedBanStopsNoOtherPlan(t *testing.T) {
	f := newLockMatchFixture(t, true)
	if _, err := f.s.LockPlanRenewal(f.ctx, "a", "pass", "automatic", "period_end", "sub_p_a", "deep", f.now); err != nil {
		t.Fatal(err)
	}
	f.lock("a", "unlimited")
	if _, err := f.s.UnlockPlanRenewal(f.ctx, "a", "unlimited", "reviewed", f.now); err != nil {
		t.Fatal(err)
	}
	f.pass("m", "pass")
	f.unlimited("m")
	f.ban("a")
	f.refresh()
	f.stops()

	f = newLockMatchFixture(t, true)
	f.ban("a", PlanLock{"pass", "period_end", "sub_a"})
	f.releaseMatch("m")
	f.pass("m", "pass")
	f.refresh()
	f.stops()
}

// A match can be found long after the ban, and only then the plan stops.
func TestLaterMatchStopsSamePlan(t *testing.T) {
	for name, match := range map[string]func(f *lockMatchFixture){
		"card, regular comparison": func(f *lockMatchFixture) { f.card("l", "fp_1"); f.refresh() },
		"card of a payment":        func(f *lockMatchFixture) { f.must(f.s.NoteSubscriptionCard(f.ctx, "l", "fp_1", f.now)) },
		"sign-in":                  func(f *lockMatchFixture) { f.signIn("a", "a"); f.signIn("l", "a") },
		"matching turned on later": func(f *lockMatchFixture) { f.matching(false); f.card("l", "fp_1"); f.matching(true) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newLockMatchFixture(t, true)
			f.pass("l", "pass_plus")
			f.unlimited("l")
			f.ban("a", PlanLock{"pass", "period_end", "sub_a"})
			f.stops()
			match(f)
			f.stops("l pass period_end sub_p_l")
			f.refresh()
			f.stops("l pass period_end sub_p_l")
		})
	}
}

// The email of a matched account: one per plan, with the sentence of a ban.
func TestMatchedPlanNotices(t *testing.T) {
	f := newLockMatchFixture(t, true)
	f.pass("m", "pass")
	f.ban("a", PlanLock{"pass", "period_end", "sub_a"})
	notices := func(want ...string) {
		t.Helper()
		list, err := f.s.ListPlanNonRenewalNotices(f.ctx, 0, 100, f.now.Add(time.Hour))
		f.must(err)
		var got []string
		for _, n := range list {
			if n.AccountID == "m" {
				got = append(got, fmt.Sprintf("%s %s %s banned=%v", n.Tier, n.Mode, n.Source, n.Banned))
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("notices %q, want %q", got, want)
		}
	}
	notices() // Stripe did not confirm yet
	mustExecTest(t, f.s, `UPDATE pass_subscriptions SET cancel_at_period_end = 1`)
	notices("pass period_end operator banned=true")
	f.matching(false)
	notices()
	f.matching(true)
	f.releaseMatch("m")
	notices()
}

// The cause of a lock never changes, and an older version's schema leaves the
// index and the trigger of this one alone.
func TestPlanLockCauseSchema(t *testing.T) {
	f := newLockMatchFixture(t, true)
	f.pass("m", "pass")
	f.ban("a", PlanLock{"pass", "period_end", "sub_a"})
	f.lock("m", "pass") // next to the one of the match
	if _, err := f.s.db.Exec(`UPDATE plan_renewal_locks SET matched_ban_id = 7, released_at_utc = 'x' WHERE matched_ban_id > 0`); err == nil {
		t.Fatal("the cause of a lock can change")
	}
	f.must(f.s.ensureRenewalLockTables(f.ctx))
	f.must(f.s.ensurePlanLockCause(f.ctx))
	if st, err := f.s.RenewalLockStatusFor(f.ctx, "m", f.now); err != nil || len(st.Locks) != 2 {
		t.Fatalf("locks %+v %v", st.Locks, err)
	}
	if changed, err := f.s.LockPlanRenewal(f.ctx, "m", "pass", "operator", "period_end", "", "again", f.now); err != nil || changed {
		t.Fatalf("a repeated lock %v %v", changed, err)
	}
}
