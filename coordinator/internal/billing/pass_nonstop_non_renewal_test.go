package billing

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

// newNonRenewalFixture has a Pass that started on day 0. termsDay and earlierDay
// are the days from which new and earlier Passes are covered.
func newNonRenewalFixture(t *testing.T, mode string, termsDay, earlierDay int) *nonstopFixture {
	t.Helper()
	f := newNonstopFixture(t, PassTierStandard, config.PassNonstopEnforce)
	f.cfg.AbusePacing.Nonstop.NonRenewal = config.PassNonstopNonRenewalConfig{
		Mode: mode, TermsFrom: f.at(termsDay, 0).Format(time.RFC3339), EarlierPassesFrom: f.at(earlierDay, 0).Format(time.RFC3339),
	}
	f.store.SetPassPlanConfig(f.cfg)
	return f
}

// secondRun is slowed on day 1, warned at warnedAt (if not zero), released on
// day 4 and nonstop again on days 5 and 6.
func (f *nonstopFixture) secondRun(warnedAt time.Time) {
	f.t.Helper()
	f.use(0, 6, 50)
	f.use(1, 6, 50)
	f.want(1, "slow", "soft")
	if !warnedAt.IsZero() {
		if err := f.store.RecordPassNonstopWarning(context.Background(), f.notices(1)[0].ID, warnedAt); err != nil {
			f.t.Fatal(err)
		}
		if n := f.notices(1); len(n) != 0 {
			f.t.Fatalf("a reported notice must not be listed: %+v", n)
		}
	}
	f.want(2, "none", "soft")
	f.want(3, "none", "soft")
	f.want(4, "release", "none")
	f.use(5, 6, 50)
	f.want(5, "none", "none")
	f.use(6, 6, 50)
	f.want(6, "slow_repeat", "soft")
}

func (f *nonstopFixture) cases() []PassNonstopNonRenewal {
	f.t.Helper()
	c, err := f.store.PassNonstopNonRenewals(context.Background(), nonstopAcct)
	if err != nil {
		f.t.Fatal(err)
	}
	return c
}

func (f *nonstopFixture) buyAllowed() error {
	return planPurchaseAllowedQ(context.Background(), f.store.db, nonstopAcct, RenewalLockPlanPass)
}

func TestPassNonRenewalConditions(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		mode                 string
		termsDay, earlierDay int
		warned               [2]int // day, hour; day 0 is no warning
		cases                int
		locked               bool
		notices              int // emails about the second slowdown
	}{
		{"enforced after a warning", "enforce", 0, 30, [2]int{2, 2}, 1, true, 0},
		{"dry run changes nothing", "dry_run", 0, 30, [2]int{2, 2}, 1, false, 0},
		{"off", "off", 0, 30, [2]int{2, 2}, 0, false, 0},
		{"never warned", "enforce", 0, 30, [2]int{}, 0, false, 1},
		{"warned after the use began", "enforce", 0, 30, [2]int{5, 1}, 0, false, 0},
		{"earlier Pass before its date", "enforce", 1, 6, [2]int{2, 2}, 0, false, 0},
		{"earlier Pass from its date", "enforce", 1, 5, [2]int{2, 2}, 1, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNonRenewalFixture(t, tc.mode, tc.termsDay, tc.earlierDay)
			var at time.Time
			if tc.warned[0] > 0 {
				at = f.at(tc.warned[0], tc.warned[1])
			}
			f.secondRun(at)
			c := f.cases()
			if len(c) != tc.cases || (tc.cases > 0 && (c[0].DryRun == tc.locked || c[0].Active != tc.locked)) {
				t.Fatalf("cases %+v", c)
			}
			if got := errors.Is(f.buyAllowed(), ErrPlanNotRenewed); got != tc.locked {
				t.Fatalf("Pass refused %v, want %v", got, tc.locked)
			}
			if err := planPurchaseAllowedQ(context.Background(), f.store.db, nonstopAcct, RenewalLockPlanUnlimited); err != nil {
				t.Fatalf("Unlimited must stay open: %v", err)
			}
			if n := f.notices(6); len(n) != tc.notices {
				t.Fatalf("slowdown notices %+v", n)
			}
		})
	}
}

func TestPassNonRenewalStaysSlowAndIsMailedOnce(t *testing.T) {
	ctx := context.Background()
	f := newNonRenewalFixture(t, "enforce", 0, 30)
	f.secondRun(f.at(2, 2))
	now := f.at(7, 2)
	// The customer is mailed only once Stripe confirmed that renewal is off.
	if n, err := f.store.ListPlanNonRenewalNotices(ctx, 0, 10, now); err != nil || len(n) != 0 {
		t.Fatalf("too early: %+v %v", n, err)
	}
	stops, err := f.store.UnfinishedPlanStops(ctx, 10, now)
	if err != nil || len(stops) != 1 || stops[0].StripeSubscriptionID != "sub_ns" || stops[0].Mode != RenewalLockModePeriodEnd {
		t.Fatalf("the stop must be picked up: %+v %v", stops, err)
	}
	if _, err := f.store.SetPassSubscriptionStatus(ctx, "sub_ns", "active", true, f.day0.UnixMilli(), f.at(60, 0).UnixMilli(), 0, now); err != nil {
		t.Fatal(err)
	}
	n, err := f.store.ListPlanNonRenewalNotices(ctx, 0, 10, now)
	if err != nil || len(n) != 1 || n[0].Reason != PlanNonRenewalReasonNonstop || n[0].Source != RenewalLockSourceOperator || n[0].Tier != PassTierStandard {
		t.Fatalf("notices %+v %v", n, err)
	}
	// Calm days do not release a Pass that is not renewed.
	for day := 7; day < 12; day++ {
		if got := f.close(day); got != "none" {
			t.Fatalf("day %d: %q", day, got)
		}
	}
	if c := f.cases()[0]; c.Pace != PassAbusePaceSoft || !c.RenewalOff || !c.RenewalWasOn || c.WarnedAtUTC == "" {
		t.Fatalf("case %+v", c)
	}
	// A refusal by staff carries no reason.
	if _, err := f.store.UnlockPlanRenewal(ctx, nonstopAcct, "pass", "again", now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.RefusePlan(ctx, nonstopAcct, "pass", "staff", now); err != nil {
		t.Fatal(err)
	}
	if n, err := f.store.ListPlanNonRenewalNotices(ctx, 0, 10, now); err != nil || len(n) != 1 || n[0].Reason != "" {
		t.Fatalf("staff notice %+v %v", n, err)
	}
}

func TestPassNonRenewalUndo(t *testing.T) {
	ctx := context.Background()
	f := newNonRenewalFixture(t, "enforce", 0, 30)
	now := f.at(7, 2)
	until := f.at(30, 0)
	if _, err := f.store.UndoPassNonstopNonRenewal(ctx, nonstopAcct, until, "ok", now); !errors.Is(err, ErrPassNonRenewalNotFound) {
		t.Fatalf("nothing to undo: %v", err)
	}
	f.secondRun(f.at(2, 2))
	for _, bad := range []struct {
		until time.Time
		note  string
	}{{now, "ok"}, {now.AddDate(2, 0, 0), "ok"}, {until, " "}} {
		if _, err := f.store.UndoPassNonstopNonRenewal(ctx, nonstopAcct, bad.until, bad.note, now); !errors.Is(err, ErrPlanInvalidInput) {
			t.Fatalf("%+v: %v", bad, err)
		}
	}
	u, err := f.store.UndoPassNonstopNonRenewal(ctx, nonstopAcct, until, "believable", now)
	if err != nil || !u.Changed || !u.TurnRenewalOn || u.SubscriptionID != "sub_ns" {
		t.Fatalf("undo %+v %v", u, err)
	}
	if err := f.buyAllowed(); err != nil || f.pace() != PassAbusePaceNone {
		t.Fatalf("after the undo: %v", err)
	}
	// Until renewal is on again a repeat asks for it, and never afterwards.
	if u, err = f.store.UndoPassNonstopNonRenewal(ctx, nonstopAcct, until, "believable", now); err != nil || u.Changed || !u.TurnRenewalOn {
		t.Fatalf("repeat %+v %v", u, err)
	}
	if err := f.store.RecordPassRenewalRestored(ctx, u.ID, now); err != nil {
		t.Fatal(err)
	}
	if u, err = f.store.UndoPassNonstopNonRenewal(ctx, nonstopAcct, until, "believable", now); err != nil || u.Changed || u.TurnRenewalOn {
		t.Fatalf("finished %+v %v", u, err)
	}
	// The account is exempt now.
	f.use(8, 6, 50)
	f.want(8, "none", "none")
	f.use(9, 6, 50)
	f.want(9, "exempt", "none")
}

func TestPassNonRenewalKeepsCustomersOwnCancel(t *testing.T) {
	ctx := context.Background()
	f := newNonRenewalFixture(t, "enforce", 0, 30)
	f.use(0, 6, 50)
	f.use(1, 6, 50)
	f.want(1, "slow", "soft")
	if err := f.store.RecordPassNonstopWarning(ctx, f.notices(1)[0].ID, f.at(2, 2)); err != nil {
		t.Fatal(err)
	}
	for day := 2; day < 5; day++ {
		f.close(day)
	}
	if _, err := f.store.SetPassSubscriptionStatus(ctx, "sub_ns", "active", true, f.day0.UnixMilli(), f.at(60, 0).UnixMilli(), 0, f.at(5, 2)); err != nil {
		t.Fatal(err)
	}
	f.use(5, 6, 50)
	f.use(6, 6, 50)
	f.close(5)
	if got := f.close(6); got != "slow_repeat" {
		t.Fatal(got)
	}
	u, err := f.store.UndoPassNonstopNonRenewal(ctx, nonstopAcct, f.at(30, 0), "ok", f.at(7, 2))
	if err != nil || !u.Changed || u.TurnRenewalOn {
		t.Fatalf("renewal that the customer turned off must stay off: %+v %v", u, err)
	}
}

func TestPassNonRenewalDoesNotMatchOtherAccounts(t *testing.T) {
	ctx := context.Background()
	f := newNonRenewalFixture(t, "enforce", 0, 30)
	if err := f.store.SetSubscriptionBanMatching(ctx, true, f.day0); err != nil {
		t.Fatal(err)
	}
	f.secondRun(f.at(2, 2))
	if err := f.store.RefreshSubscriptionBans(ctx, f.at(7, 2)); err != nil {
		t.Fatal(err)
	}
	if n := scalar(t, f.store.db, `SELECT COUNT(*) FROM plan_lock_signals`); n != 0 {
		t.Fatalf("an automatic decision remembered %d cards or sign-ins", n)
	}
	if n := scalar(t, f.store.db, `SELECT COUNT(*) FROM plan_renewal_locks`); n != 1 {
		t.Fatalf("locks %d, want 1", n)
	}
}

func TestPassNonstopWarningOnlyForSlowdowns(t *testing.T) {
	f := newNonRenewalFixture(t, "enforce", 0, 30)
	for _, id := range []int64{-1, 0, 99} {
		if err := f.store.RecordPassNonstopWarning(context.Background(), id, f.day0); !errors.Is(err, ErrPlanInvalidInput) {
			t.Fatalf("id %d: %v", id, err)
		}
	}
}

// A refusal by staff replaces the lock of the rule: it has their note, covers
// matched accounts, and an undo of the rule's decision does not touch it.
func TestPassNonRenewalStaffRefusalStays(t *testing.T) {
	ctx := context.Background()
	f := newNonRenewalFixture(t, "enforce", 0, 30)
	if err := f.store.SetSubscriptionBanMatching(ctx, true, f.day0); err != nil {
		t.Fatal(err)
	}
	mustExecTest(t, f.store, `INSERT OR IGNORE INTO account_card_fingerprints (account_id, card_fingerprint, updated_at_utc) VALUES (?, 'fp_ns', 'x'), ('acct_m', 'fp_ns', 'x')`, nonstopAcct)
	f.secondRun(f.at(2, 2))
	now := f.at(7, 2)
	if err := planPurchaseAllowedQ(ctx, f.store.db, "acct_m", RenewalLockPlanPass); err != nil {
		t.Fatalf("the rule covers its own account only: %v", err)
	}
	if changed, err := f.store.RefusePlan(ctx, nonstopAcct, "pass", "staff note", now); err != nil || !changed {
		t.Fatalf("refusal %v %v", changed, err)
	}
	r, err := f.store.ActiveSubscriptionRefusals(ctx)
	if err != nil || len(r) != 1 || r[0].Note != "staff note" {
		t.Fatalf("refusals %+v %v", r, err)
	}
	if err := planPurchaseAllowedQ(ctx, f.store.db, "acct_m", RenewalLockPlanPass); !errors.Is(err, ErrPlanNotRenewed) {
		t.Fatalf("a refusal by staff must match: %v", err)
	}
	if u, err := f.store.UndoPassNonstopNonRenewal(ctx, nonstopAcct, f.at(30, 0), "ok", now); !errors.Is(err, ErrPlanNotRenewed) || u.Changed {
		t.Fatalf("undo under a refusal by staff: %+v %v", u, err)
	}
	for day := 7; day < 12; day++ {
		f.want(day, "none", "soft") // calm days release neither decision
	}
	if c := f.cases()[0]; c.UndoneAtUTC != "" || f.pace() != PassAbusePaceSoft || !errors.Is(f.buyAllowed(), ErrPlanNotRenewed) {
		t.Fatalf("a refused undo must change nothing: %+v", c)
	}
	// Repeating the refusal changes nothing, and lifting it opens the undo.
	if changed, err := f.store.RefusePlan(ctx, nonstopAcct, "pass", "again", now); err != nil || changed {
		t.Fatalf("repeat %v %v", changed, err)
	}
	if _, err := f.store.UnlockPlanRenewal(ctx, nonstopAcct, "pass", "lifted", now); err != nil {
		t.Fatal(err)
	}
	if u, err := f.store.UndoPassNonstopNonRenewal(ctx, nonstopAcct, f.at(30, 0), "ok", now); err != nil || !u.Changed || !u.TurnRenewalOn {
		t.Fatalf("undo %+v %v", u, err)
	}
}

// An older coordinator takes the lock of the rule for a decision by staff and
// covers matched accounts. The undo releases those locks too.
func TestPassNonRenewalUndoReleasesDerivedLocks(t *testing.T) {
	ctx := context.Background()
	f := newNonRenewalFixture(t, "enforce", 0, 30)
	if err := f.store.SetSubscriptionBanMatching(ctx, true, f.day0); err != nil {
		t.Fatal(err)
	}
	f.secondRun(f.at(2, 2))
	mustExecTest(t, f.store, `INSERT INTO plan_renewal_locks (account_id, plan, source, mode, note, locked_at_utc, matched_lock_id)
SELECT 'acct_m', 'pass', 'operator', 'period_end', 'matched', locked_at_utc, id FROM plan_renewal_locks WHERE account_id = ?`, nonstopAcct)
	if err := planPurchaseAllowedQ(ctx, f.store.db, "acct_m", RenewalLockPlanPass); !errors.Is(err, ErrPlanNotRenewed) {
		t.Fatalf("setup: %v", err)
	}
	if _, err := f.store.UndoPassNonstopNonRenewal(ctx, nonstopAcct, f.at(30, 0), "ok", f.at(7, 2)); err != nil {
		t.Fatal(err)
	}
	if err := planPurchaseAllowedQ(ctx, f.store.db, "acct_m", RenewalLockPlanPass); err != nil {
		t.Fatalf("the matched account is still refused: %v", err)
	}
}

// A ban stops the Pass of a matched account when it stops the one of its own
// account. A Pass that the rule had ended before is no such stop.
func TestPassNonRenewalAndLaterBan(t *testing.T) {
	ctx := context.Background()
	for _, ended := range []bool{false, true} {
		f := newNonRenewalFixture(t, "enforce", 0, 30)
		if err := f.store.SetSubscriptionBanMatching(ctx, true, f.day0); err != nil {
			t.Fatal(err)
		}
		mustExecTest(t, f.store, `INSERT OR IGNORE INTO account_card_fingerprints (account_id, card_fingerprint, updated_at_utc) VALUES (?, 'fp_ns', 'x'), ('acct_m', 'fp_ns', 'x')`, nonstopAcct)
		mustExecTest(t, f.store, `INSERT INTO pass_subscriptions (account_id, tier, stripe_subscription_id, status, current_period_start_ms, current_period_end_ms, created_at_utc, updated_at_utc)
VALUES ('acct_m', 'pass', 'sub_m', 'active', ?, ?, '', '')`, f.at(30, 0).UnixMilli(), f.at(60, 0).UnixMilli())
		f.secondRun(f.at(2, 2))
		now := f.at(8, 0)
		var locks []PlanLock
		if ended {
			if _, err := f.store.SetPassSubscriptionStatus(ctx, "sub_ns", "canceled", true, f.day0.UnixMilli(), f.at(7, 0).UnixMilli(), f.at(7, 0).UnixMilli(), now); err != nil {
				t.Fatal(err)
			}
		} else {
			locks = []PlanLock{{RenewalLockPlanPass, RenewalLockModePeriodEnd, "sub_ns"}}
		}
		if _, err := f.store.BanSubscriptions(ctx, nonstopAcct, "fraud", now, locks...); err != nil {
			t.Fatal(err)
		}
		if n := scalar(t, f.store.db, `SELECT COUNT(*) FROM subscription_ban_matches WHERE account_id = 'acct_m'`); n != 1 {
			t.Fatalf("ended=%v: the ban must match, got %d", ended, n)
		}
		stopped, err := f.store.PlanStopped(ctx, "acct_m", RenewalLockPlanPass, "sub_m")
		if err != nil || stopped == ended {
			t.Fatalf("ended=%v: Pass of the matched account stopped %v %v", ended, stopped, err)
		}
	}
}

func TestPassNonRenewalUndoOfEndedPass(t *testing.T) {
	ctx := context.Background()
	f := newNonRenewalFixture(t, "enforce", 0, 30)
	f.secondRun(f.at(2, 2))
	now := f.at(8, 0)
	if _, err := f.store.SetPassSubscriptionStatus(ctx, "sub_ns", "canceled", true, f.day0.UnixMilli(), f.at(7, 0).UnixMilli(), f.at(7, 0).UnixMilli(), now); err != nil {
		t.Fatal(err)
	}
	u, err := f.store.UndoPassNonstopNonRenewal(ctx, nonstopAcct, f.at(30, 0), "ok", now)
	if err != nil || !u.Changed || !u.Ended || u.TurnRenewalOn {
		t.Fatalf("undo %+v %v", u, err)
	}
	if err := f.buyAllowed(); err != nil {
		t.Fatalf("a new Pass must be open again: %v", err)
	}
}

// What an undo covers is no first time any more.
func TestPassNonRenewalStartsOverAfterUndo(t *testing.T) {
	f := newNonRenewalFixture(t, "enforce", 0, 30)
	f.secondRun(f.at(2, 2))
	if _, err := f.store.UndoPassNonstopNonRenewal(context.Background(), nonstopAcct, f.at(7, 3), "ok", f.at(7, 2)); err != nil {
		t.Fatal(err)
	}
	f.use(8, 6, 50)
	f.want(8, "none", "none")
	f.use(9, 6, 50)
	f.want(9, "slow", "soft")
	if c := f.cases(); len(c) != 1 {
		t.Fatalf("cases %+v", c)
	}
	if n := f.notices(9); len(n) != 1 {
		t.Fatalf("the customer must be warned again: %+v", n)
	}
}

// Stripe announces a period before its payment is booked. An unpaid Pass would
// be ended at once, so nothing is decided until then.
func TestPassNonstopWaitsForTheBooking(t *testing.T) {
	ctx := context.Background()
	f := newNonRenewalFixture(t, "enforce", 0, 30)
	f.use(0, 6, 50)
	f.use(1, 6, 50)
	if _, err := f.store.SetPassSubscriptionStatus(ctx, "sub_ns", "active", false, f.at(2, 0).UnixMilli(), f.at(32, 0).UnixMilli(), 0, f.at(2, 0)); err != nil {
		t.Fatal(err)
	}
	if run, err := f.store.RunPassNonstop(ctx, f.at(2, 1)); err != nil || run.Evaluated != 0 || f.pace() != PassAbusePaceNone {
		t.Fatalf("run %+v %v", run, err)
	}
}

func TestPassNonRenewalEmailAndDeclinedRenewal(t *testing.T) {
	ctx := context.Background()
	f := newNonRenewalFixture(t, "enforce", 0, 30)
	f.secondRun(f.at(2, 2))
	now := f.at(7, 2)
	if _, err := f.store.SetPassSubscriptionStatus(ctx, "sub_ns", "active", true, f.day0.UnixMilli(), f.at(60, 0).UnixMilli(), 0, now); err != nil {
		t.Fatal(err)
	}
	// The email of the rule offers Unlimited.
	if _, err := f.store.RefusePlan(ctx, nonstopAcct, "unlimited", "staff", now); err != nil {
		t.Fatal(err)
	}
	if n, err := f.store.ListPlanNonRenewalNotices(ctx, 0, 10, now); err != nil || len(n) != 1 || n[0].Reason != "" {
		t.Fatalf("notices %+v %v", n, err)
	}
	// The customer cancels while the Pass is stopped.
	if err := f.store.RecordPassRenewalDeclined(ctx, "sub_ns"); err != nil {
		t.Fatal(err)
	}
	if u, err := f.store.UndoPassNonstopNonRenewal(ctx, nonstopAcct, f.at(30, 0), "ok", now); err != nil || !u.Changed || u.TurnRenewalOn {
		t.Fatalf("undo %+v %v", u, err)
	}
}

// A match found after the Pass has ended depends on whether the Pass still ran
// when all plans were refused.
func TestPassNonRenewalAndLateMatchOfABan(t *testing.T) {
	ctx := context.Background()
	for _, endedBefore := range []bool{false, true} {
		f := newNonRenewalFixture(t, "enforce", 0, 30)
		if err := f.store.SetSubscriptionBanMatching(ctx, true, f.day0); err != nil {
			t.Fatal(err)
		}
		mustExecTest(t, f.store, `INSERT OR IGNORE INTO account_card_fingerprints (account_id, card_fingerprint, updated_at_utc) VALUES (?, 'fp_ns', 'x')`, nonstopAcct)
		mustExecTest(t, f.store, `INSERT INTO pass_subscriptions (account_id, tier, stripe_subscription_id, status, current_period_start_ms, current_period_end_ms, created_at_utc, updated_at_utc)
VALUES ('acct_m', 'pass', 'sub_m', 'active', ?, ?, '', '')`, f.at(5, 0).UnixMilli(), f.at(35, 0).UnixMilli())
		f.secondRun(f.at(2, 2))
		end := func() {
			if _, err := f.store.SetPassSubscriptionStatus(ctx, "sub_ns", "canceled", true, f.day0.UnixMilli(), f.at(9, 0).UnixMilli(), f.at(9, 0).UnixMilli(), f.at(9, 0)); err != nil {
				t.Fatal(err)
			}
		}
		banAt, locks := f.at(8, 0), []PlanLock{{RenewalLockPlanPass, RenewalLockModePeriodEnd, "sub_ns"}}
		if endedBefore {
			end()
			banAt, locks = f.at(10, 0), nil
		}
		if _, err := f.store.BanSubscriptions(ctx, nonstopAcct, "fraud", banAt, locks...); err != nil {
			t.Fatal(err)
		}
		if !endedBefore {
			end()
		}
		mustExecTest(t, f.store, `INSERT INTO account_card_fingerprints (account_id, card_fingerprint, updated_at_utc) VALUES ('acct_m', 'fp_ns', 'x')`)
		if err := f.store.RefreshSubscriptionBans(ctx, f.at(11, 0)); err != nil {
			t.Fatal(err)
		}
		if n := scalar(t, f.store.db, `SELECT COUNT(*) FROM subscription_ban_matches WHERE account_id = 'acct_m'`); n != 1 {
			t.Fatalf("endedBefore=%v: the ban must match, got %d", endedBefore, n)
		}
		stopped, err := f.store.PlanStopped(ctx, "acct_m", RenewalLockPlanPass, "sub_m")
		if err != nil || stopped == endedBefore {
			t.Fatalf("endedBefore=%v: stopped %v %v", endedBefore, stopped, err)
		}
	}
}

// After staff cleared the pace a repeat is still one, but the customer is warned
// again before the renewal can stop.
func TestPassNonRenewalStartsOverAfterStaffClearThePace(t *testing.T) {
	f := newNonRenewalFixture(t, "enforce", 0, 30)
	f.use(0, 6, 50)
	f.use(1, 6, 50)
	f.want(1, "slow", "soft")
	if err := f.store.RecordPassNonstopWarning(context.Background(), f.notices(1)[0].ID, f.at(2, 2)); err != nil {
		t.Fatal(err)
	}
	f.setPace(PassAbusePaceNone, f.at(3, 0))
	f.use(4, 6, 50)
	f.use(5, 6, 50)
	f.want(4, "none", "none")
	f.want(5, "slow_repeat", "soft")
	if c := f.cases(); len(c) != 0 {
		t.Fatalf("cases %+v", c)
	}
	if n := f.notices(5); len(n) != 1 {
		t.Fatalf("the customer must be warned again: %+v", n)
	}
}

func TestPassNonRenewalUndoAtDeepPace(t *testing.T) {
	ctx := context.Background()
	f := newNonRenewalFixture(t, "enforce", 0, 30)
	f.cfg.AbusePacing.AutoNonRenewOnDeep = true
	f.store.SetPassPlanConfig(f.cfg)
	f.secondRun(f.at(2, 2))
	f.setPace(PassAbusePaceDeep, f.at(7, 1))
	now := f.at(7, 2)
	if u, err := f.store.UndoPassNonstopNonRenewal(ctx, nonstopAcct, f.at(30, 0), "ok", now); !errors.Is(err, ErrPassDeepPace) || u.Changed {
		t.Fatalf("undo %+v %v", u, err)
	}
	if stops, err := f.store.UnfinishedPlanStops(ctx, 10, now); err != nil || len(stops) != 1 || f.cases()[0].UndoneAtUTC != "" {
		t.Fatalf("the stop must stay: %+v %v", stops, err)
	}
	f.setPace(PassAbusePaceNone, f.at(7, 3))
	if u, err := f.store.UndoPassNonstopNonRenewal(ctx, nonstopAcct, f.at(30, 0), "ok", f.at(7, 4)); err != nil || !u.Changed || !u.TurnRenewalOn {
		t.Fatalf("after the pace was cleared: %+v %v", u, err)
	}
}

// An account that is refused everything gets the general email.
func TestPassNonRenewalNoticeUnderABan(t *testing.T) {
	ctx := context.Background()
	f := newNonRenewalFixture(t, "enforce", 0, 30)
	f.secondRun(f.at(2, 2))
	now := f.at(7, 2)
	if _, err := f.store.SetPassSubscriptionStatus(ctx, "sub_ns", "active", true, f.day0.UnixMilli(), f.at(60, 0).UnixMilli(), 0, now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.BanSubscriptions(ctx, nonstopAcct, "fraud", now); err != nil {
		t.Fatal(err)
	}
	if n, err := f.store.ListPlanNonRenewalNotices(ctx, 0, 10, now); err != nil || len(n) != 1 || !n[0].Banned || n[0].Reason != "" {
		t.Fatalf("notices %+v %v", n, err)
	}
}
