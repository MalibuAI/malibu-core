package billing

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

// lockMatchFixture has the banned or locked account "a" and its matched account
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

func (f *lockMatchFixture) signals() (n int) {
	f.Helper()
	f.must(f.s.db.QueryRow(`SELECT COUNT(*) FROM plan_lock_signals`).Scan(&n))
	return n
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
				if l.MatchedBanID != st.Matches[0].BanID || l.MatchedLockID != 0 || l.BanID != 0 || l.Mode != "period_end" || l.StripeSubscriptionID == "" {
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
		for _, banned := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, banned %v", name, banned), func(t *testing.T) {
				f := newLockMatchFixture(t, true)
				f.pass("l", "pass_plus")
				f.unlimited("l")
				if banned {
					f.ban("a", PlanLock{"pass", "period_end", "sub_a"})
				} else {
					f.lock("a", "pass")
				}
				f.stops()
				match(f)
				f.stops("l pass period_end sub_p_l")
				f.refresh()
				f.stops("l pass period_end sub_p_l")
			})
		}
	}
}

// A lock of a matched account also covers a subscription that it does not name.
func TestMatchedLockCoversLaterSubscription(t *testing.T) {
	f := newLockMatchFixture(t, true)
	f.must(f.s.NoteSubscriptionCard(f.ctx, "m", "fp_1", f.now))
	f.lock("a", "pass")
	f.pass("m", "pass")
	f.stops("m pass period_end sub_p_m")
	f.must(f.s.RecordFailedPlanPayment(f.ctx, "sub_p_m", 1, f.now))
	f.must(f.s.RecordFailedPlanPayment(f.ctx, "sub_p_o", 1, f.now))
	var subs string
	f.must(f.s.db.QueryRowContext(f.ctx, `SELECT COALESCE(GROUP_CONCAT(stripe_subscription_id), '') FROM plan_failed_payments`).Scan(&subs))
	if subs != "sub_p_m" {
		t.Fatalf("failed payments of %q", subs)
	}
}

// Bans and non-renewals without sign-ins are listed in pages, each account once.
func TestWithoutSignInsPages(t *testing.T) {
	f := newLockMatchFixture(t, true)
	want := map[string]int{}
	for i := range 5 {
		ban, lock := fmt.Sprintf("b%d", i), fmt.Sprintf("l%d", i)
		f.ban(ban)
		f.lock(lock, "pass")
		f.lock(lock, "unlimited")
		want[ban], want[lock] = 1, 1
	}
	got, before := map[string]int{}, int64(0)
	for page := 0; page == 0 || before > 0; page++ {
		accounts, next, err := f.s.BansWithoutSignInsBefore(f.ctx, before, 3)
		f.must(err)
		if next > 0 && before > 0 && next >= before {
			t.Fatalf("cursor %d after %d", next, before)
		}
		for _, a := range accounts {
			got[a]++
		}
		before = next
	}
	if !maps.Equal(got, want) {
		t.Fatalf("listed %v, want %v", got, want)
	}
}

// Without a ban a non-renewal refuses and stops the same plan on a matched
// account, and nothing else there.
func TestNonRenewalStopsSamePlanOfMatchedAccount(t *testing.T) {
	f := newLockMatchFixture(t, true)
	f.pass("m", "pass_plus")
	f.unlimited("m")
	f.lock("a", "pass")
	f.stops("m pass period_end sub_p_m")
	f.buy("m", "pass", ErrPlanNotRenewed)
	f.resume("m", "pass", ErrPlanNotRenewed)
	f.buy("m", "unlimited", nil)
	f.resume("m", "unlimited", nil)
	f.buy("o", "pass", nil)

	// The account does not need a running plan to be refused.
	f.must(f.s.NoteSubscriptionCard(f.ctx, "new", "fp_1", f.now))
	f.buy("new", "pass", ErrPlanNotRenewed)
	f.buy("new", "unlimited", nil)
	if got, err := f.s.BansWithoutSignIns(f.ctx, 10); err != nil || !slices.Equal(got, []string{"a"}) {
		t.Fatalf("without sign-ins %v %v", got, err)
	}
	f.signIn("a", "a")
	f.signIn("new2", "a")
	f.buy("new2", "pass", ErrPlanNotRenewed)
	if got, err := f.s.BansWithoutSignIns(f.ctx, 10); err != nil || len(got) != 0 {
		t.Fatalf("without sign-ins %v %v", got, err)
	}
	// A matched account matches no further one.
	f.card("m", "fp_m")
	f.refresh()
	f.must(f.s.NoteSubscriptionCard(f.ctx, "far", "fp_m", f.now))
	f.buy("far", "pass", nil)
	// The cards of a lock without a ban are not for the Radar list.
	if got, err := f.s.BannedCardsToList(f.ctx, "rsl_1", f.now, 10); err != nil || len(got) != 0 {
		t.Fatalf("cards for Radar %v %v", got, err)
	}
	st, err := f.s.RenewalLockStatusFor(f.ctx, "a", f.now)
	if err != nil || len(st.MatchedLocks) != 3 || st.MatchedLocks[0].MatchedLockID != st.Locks[0].ID || len(st.Matches) != 0 {
		t.Fatalf("status %+v %v", st, err)
	}

	// The match of one account is released, then the lock itself.
	f.releaseMatch("m")
	f.refresh()
	f.must(f.s.NoteSubscriptionCard(f.ctx, "m", "fp_1", f.now))
	f.stops()
	f.buy("m", "pass", nil)
	f.resume("m", "pass", nil)
	f.buy("new", "pass", ErrPlanNotRenewed)
	if f.signals() == 0 {
		t.Fatal("no signals of an active lock")
	}
	f.matching(false)
	f.buy("new", "pass", nil)
	f.buy("a", "pass", ErrPlanNotRenewed)
	if n := f.signals(); n != 0 {
		t.Fatalf("%d signals kept while off", n)
	}
	f.matching(true)
	f.buy("new", "pass", ErrPlanNotRenewed)
	f.buy("m", "pass", nil)
	if changed, err := f.s.UnlockPlanRenewal(f.ctx, "a", "pass", "reviewed", f.now); err != nil || !changed {
		t.Fatalf("%v %v", changed, err)
	}
	f.refresh()
	for _, acct := range []string{"a", "m", "new", "new2"} {
		f.buy(acct, "pass", nil)
	}
	if n := f.signals(); n != 0 {
		t.Fatalf("%d signals kept after the lock", n)
	}
}

// Off, an automatic non-renewal, and a closed account.
func TestNonRenewalMatchLimits(t *testing.T) {
	f := newLockMatchFixture(t, false)
	f.pass("m", "pass")
	f.lock("a", "pass")
	f.refresh()
	f.must(f.s.NoteSubscriptionCard(f.ctx, "m", "fp_1", f.now))
	f.stops()
	f.buy("m", "pass", nil)
	if n := f.signals(); n != 0 {
		t.Fatalf("%d signals while off", n)
	}

	f = newLockMatchFixture(t, true)
	f.pass("m", "pass")
	f.pass("a", "pass")
	if _, err := f.s.LockPlanRenewal(f.ctx, "a", "pass", "automatic", "period_end", "sub_p_a", "deep", f.now); err != nil {
		t.Fatal(err)
	}
	f.refresh()
	f.stops()
	f.buy("m", "pass", nil)

	f = newLockMatchFixture(t, true)
	f.lock("a", "pass")
	f.card("a", "fp_2")
	if _, err := f.s.CloseAccount(f.ctx, "a", f.now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.EraseClosedAccount(f.ctx, "a", f.now); err != nil {
		t.Fatal(err)
	}
	f.must(f.s.NoteSubscriptionCard(f.ctx, "back", "fp_2", f.now))
	f.buy("back", "pass", ErrPlanNotRenewed)

	// Sign-in hashes recorded before closure survive while the lock stays active.
	f = newLockMatchFixture(t, true)
	f.lock("a", "pass")
	f.must(f.s.NoteSubscriptionSignIns(f.ctx, "a", "h_keep", f.now))
	if _, err := f.s.CloseAccount(f.ctx, "a", f.now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.EraseClosedAccount(f.ctx, "a", f.now); err != nil {
		t.Fatal(err)
	}
	f.must(f.s.NoteSubscriptionSignIns(f.ctx, "back_si", "h_keep", f.now))
	f.buy("back_si", "pass", ErrPlanNotRenewed)

	// An operator lock recorded with a ban never stores plan_lock_signals.
	f = newLockMatchFixture(t, true)
	f.ban("a", PlanLock{"pass", "period_end", ""})
	if n := f.signals(); n != 0 {
		t.Fatalf("%d plan lock signals for a ban lock", n)
	}
}

// A non-renewal that becomes a ban covers every plan of the matched account, and
// one that was there before the ban stays after it.
func TestNonRenewalUpgradedToBan(t *testing.T) {
	f := newLockMatchFixture(t, true)
	f.pass("m", "pass")
	f.unlimited("m")
	f.lock("a", "pass")
	f.buy("m", "unlimited", nil)
	f.ban("a", PlanLock{"unlimited", "period_end", "sub_a"})
	f.buy("m", "unlimited", ErrSubscriptionsUnavailable)
	f.buy("m", "pass", ErrSubscriptionsUnavailable)
	f.stops("m pass period_end sub_p_m", "m unlimited period_end sub_u_m")
	if _, err := f.s.UnbanSubscriptions(f.ctx, "a", "reviewed", f.now); err != nil {
		t.Fatal(err)
	}
	f.refresh()
	f.stops("m pass period_end sub_p_m")
	f.buy("m", "unlimited", nil)
	f.buy("m", "pass", ErrPlanNotRenewed)
	// The operator's own lock of the matched account is a lock of its own.
	f.lock("m", "pass")
	f.releaseMatch("m")
	f.buy("m", "pass", ErrPlanNotRenewed)
}

// The email of a matched account: one per plan, with the sentence of its cause.
func TestMatchedPlanNotices(t *testing.T) {
	f := newLockMatchFixture(t, true)
	f.pass("m", "pass")
	f.lock("a", "pass")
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
	notices("pass period_end operator banned=false")
	f.ban("a")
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
	f.lock("a", "pass")
	f.lock("m", "pass") // next to the one of the match
	if _, err := f.s.db.Exec(`UPDATE plan_renewal_locks SET matched_lock_id = 7, released_at_utc = 'x' WHERE matched_lock_id > 0`); err == nil {
		t.Fatal("the cause of a lock can change")
	}
	if _, err := f.s.db.Exec(`UPDATE plan_renewal_locks SET matched_ban_id = 7, released_at_utc = 'x' WHERE matched_lock_id > 0`); err == nil {
		t.Fatal("the ban cause of a lock can change")
	}
	f.must(f.s.ensureRenewalLockTables(f.ctx))
	f.must(f.s.ensurePlanLockMatchTables(f.ctx))
	if st, err := f.s.RenewalLockStatusFor(f.ctx, "m", f.now); err != nil || len(st.Locks) != 2 {
		t.Fatalf("locks %+v %v", st.Locks, err)
	}
	if changed, err := f.s.LockPlanRenewal(f.ctx, "m", "pass", "operator", "period_end", "", "again", f.now); err != nil || changed {
		t.Fatalf("a repeated lock %v %v", changed, err)
	}
}

// Duplicate non-renewal emails are suppressed when a matched lock with no
// stored subscription ID and a subscription-bearing lock resolve to the same
// subscription, without letting an older automatic lock hide a newer one.
func TestMatchedPlanNoticesDedupResolvedSub(t *testing.T) {
	f := newLockMatchFixture(t, true)
	f.lock("a", "pass") // creates matched lock on "m" with stripe_subscription_id = ''
	f.matching(false)
	f.pass("m", "pass")
	mustExecTest(t, f.s, `UPDATE pass_subscriptions SET cancel_at_period_end = 1 WHERE account_id = 'm'`)
	// Automatic lock on the same sub_p_m after the matched lock.
	if _, err := f.s.LockPlanRenewal(f.ctx, "m", "pass", "automatic", "period_end", "sub_p_m", "deep", f.now); err != nil {
		t.Fatal(err)
	}
	f.matching(true)
	list, err := f.s.ListPlanNonRenewalNotices(f.ctx, 0, 100, f.now.Add(time.Hour))
	f.must(err)
	count := 0
	for _, n := range list {
		if n.AccountID == "m" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("got %d notices for m, want 1: %+v", count, list)
	}

	// An older automatic lock on sub_1 must not suppress a matched lock whose
	// resolved Pass subscription rotated to sub_2.
	f = newLockMatchFixture(t, true)
	f.pass("m", "pass") // sub_p_m
	if _, err := f.s.LockPlanRenewal(f.ctx, "m", "pass", "automatic", "period_end", "sub_p_m", "deep", f.now); err != nil {
		t.Fatal(err)
	}
	f.lock("a", "pass") // matched lock on "m" stores stripe_subscription_id = 'sub_p_m'
	f.matching(false)
	mustExecTest(t, f.s, `UPDATE pass_subscriptions SET status = 'canceled' WHERE stripe_subscription_id = 'sub_p_m'`)
	mustExecTest(t, f.s, `INSERT INTO pass_subscriptions (account_id, tier, stripe_subscription_id, status, cancel_at_period_end, current_period_start_ms, current_period_end_ms, created_at_utc, updated_at_utc) VALUES ('m', 'pass', 'sub_p_m2', 'active', 1, ?, ?, '', '')`,
		f.now.UnixMilli(), f.now.Add(PlanDuration).UnixMilli())
	f.matching(true)
	list, err = f.s.ListPlanNonRenewalNotices(f.ctx, 0, 100, f.now.Add(time.Hour))
	f.must(err)
	count = 0
	for _, n := range list {
		if n.AccountID == "m" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("rotated sub: got %d notices for m, want 1: %+v", count, list)
	}
}

// A Pass stopped under a matched lock with an empty or stale stored
// subscription ID stays recognized as Malibu-stopped after release or toggle off.
func TestMatchedPlanStopRecordedPersists(t *testing.T) {
	f := newLockMatchFixture(t, true)
	f.lock("a", "pass") // matched lock on "m" has stripe_subscription_id = ''
	f.matching(false)
	f.pass("m", "pass")
	f.matching(true)
	f.must(f.s.RecordStoppedPlanSubscription(f.ctx, "m", "pass", "sub_p_m", f.now))
	f.releaseMatch("m")
	if err := subscriptionStoppedQ(f.ctx, f.s.db, "m", "pass", "sub_p_m"); !errors.Is(err, ErrPlanNotRenewed) {
		t.Fatalf("after release: %v", err)
	}
	f.matching(false)
	if err := subscriptionStoppedQ(f.ctx, f.s.db, "m", "pass", "sub_p_m"); !errors.Is(err, ErrPlanNotRenewed) {
		t.Fatalf("after matching off: %v", err)
	}
}

// PlanStoppedDirect ignores locks matched from another account.
func TestPlanStoppedDirectIgnoresMatchedLock(t *testing.T) {
	f := newLockMatchFixture(t, true)
	f.lock("a", "pass")
	if stopped, err := f.s.PlanStopped(f.ctx, "m", "pass", ""); err != nil || !stopped {
		t.Fatalf("PlanStopped: %v %v", stopped, err)
	}
	if stopped, err := f.s.PlanStoppedDirect(f.ctx, "m", "pass", ""); err != nil || stopped {
		t.Fatalf("PlanStoppedDirect: %v %v", stopped, err)
	}
	f.lock("m", "pass")
	if stopped, err := f.s.PlanStoppedDirect(f.ctx, "m", "pass", ""); err != nil || !stopped {
		t.Fatalf("PlanStoppedDirect after own lock: %v %v", stopped, err)
	}
}
