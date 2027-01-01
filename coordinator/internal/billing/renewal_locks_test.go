package billing

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

func TestRenewalLockRowsAreAppendOnly(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct{ acct, plan, source, sub, note string }{
		{"", "unlimited", "operator", "", "n"},
		{"acct_a", "pro", "operator", "", "n"},
		{"acct_a", "unlimited", "operator", "", " "},
		{"acct_a", "unlimited", "other", "", "n"},
		{"acct_a", "unlimited", "automatic", "sub_a", "n"},
		{"acct_a", "pass", "automatic", "", "n"},
	} {
		if _, err := store.LockPlanRenewal(ctx, tc.acct, tc.plan, tc.source, "period_end", tc.sub, tc.note, now); !errors.Is(err, ErrPlanInvalidInput) {
			t.Fatalf("%+v: %v", tc, err)
		}
	}
	lock := func(want bool) {
		t.Helper()
		if changed, err := store.LockPlanRenewal(ctx, "acct_a", "unlimited", "operator", "period_end", "", "terms", now); err != nil || changed != want {
			t.Fatalf("lock %v %v", changed, err)
		}
	}
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled, cfg.TrialEnabled = true, true
	store.SetUnlimitedPlanConfig(cfg)
	if st, err := store.GetUnlimitedStatus(ctx, "acct_a", now); err != nil || !st.TrialEligible {
		t.Fatalf("trial before the lock: %+v %v", st, err)
	}
	lock(true)
	lock(false)
	if err := planPurchaseAllowedQ(ctx, store.db, "acct_a", "pass"); err != nil {
		t.Fatalf("another plan is locked too: %v", err)
	}
	for _, q := range []string{
		`DELETE FROM plan_renewal_locks`,
		`UPDATE plan_renewal_locks SET note = 'edited'`,
		`UPDATE plan_renewal_locks SET account_id = 'acct_b', released_at_utc = 'x'`,
		`INSERT OR REPLACE INTO plan_renewal_locks (id, account_id, plan, source, mode, note, locked_at_utc) SELECT id, 'acct_b', plan, source, mode, note, 'x' FROM plan_renewal_locks`,
	} {
		if _, err := store.db.ExecContext(ctx, q); err == nil {
			t.Fatalf("%s was accepted", q)
		}
	}
	// The same key without the id must not take the row's place either.
	if _, err := store.LockPlanRenewal(ctx, "acct_p", "pass", "automatic", "period_end", "sub_p", "terms", now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT OR REPLACE INTO plan_renewal_locks (account_id, plan, source, mode, stripe_subscription_id, note, locked_at_utc)
SELECT account_id, plan, source, mode, stripe_subscription_id, 'edited', 'x' FROM plan_renewal_locks`); err != nil {
		t.Fatal(err)
	}
	if active, err := store.listRenewalLocks(ctx, `WHERE released_at_utc = ''`); err != nil || len(active) != 2 || active[0].Note != "terms" || active[1].Note != "terms" {
		t.Fatalf("a lock was replaced: %+v %v", active, err)
	}
	if _, err := store.UnlockPlanRenewal(ctx, "acct_p", "pass", "done", now); err != nil {
		t.Fatal(err)
	}
	if st, err := store.GetUnlimitedStatus(ctx, "acct_a", now); err != nil || st.TrialEligible {
		t.Fatalf("trial under a lock: %+v %v", st, err)
	}
	if changed, err := store.UnlockPlanRenewal(ctx, "acct_a", "unlimited", "done", now); err != nil || !changed {
		t.Fatalf("unlock %v %v", changed, err)
	}
	if changed, err := store.UnlockPlanRenewal(ctx, "acct_a", "unlimited", "done", now); err != nil || changed {
		t.Fatalf("repeat unlock %v %v", changed, err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE plan_renewal_locks SET released_at_utc = ''`); err == nil {
		t.Fatal("a released lock was reopened")
	}
	lock(true)
	st, err := store.RenewalLockStatusFor(ctx, "acct_a", now)
	if err != nil || len(st.Locks) != 2 || !st.Plans[0].Locked || !st.Plans[0].PurchaseRefused || st.Plans[0].Active || st.Plans[1].Locked {
		t.Fatalf("status %+v %v", st, err)
	}
	if active, err := store.listRenewalLocks(ctx, `WHERE released_at_utc = ''`); err != nil || len(active) != 1 {
		t.Fatalf("active %+v %v", active, err)
	}
}

// The automatic lock of a Pass subscription shows in the Pass summary while that
// subscription is current. After it a new Pass can be bought, so nothing shows.
func TestPassSummaryShowsAutomaticLock(t *testing.T) {
	store, cfg := openPassTestStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	end := now.Add(30 * 24 * time.Hour)
	buy := func(n string, at time.Time) {
		t.Helper()
		if granted, _, err := store.CheckAndMintPassInvoice(ctx, PassInvoiceInput{
			InvoiceID: "in_" + n, SubscriptionID: "sub_" + n, AccountID: "acct_a", CustomerID: "cus_1", Tier: PassTierStandard,
			PaymentIntentID: "pi_" + n, AmountCents: cfg.Tiers.Pass.PriceCents, PeriodStartMs: at.UnixMilli(), PeriodEndMs: at.Add(30 * 24 * time.Hour).UnixMilli(),
			Card: PassCardTelemetry{Fingerprint: "fp_1", Funding: "credit"},
		}, at); err != nil || !granted {
			t.Fatalf("mint %s: %v %v", n, granted, err)
		}
	}
	buy("1", now)
	check := func(when string, at time.Time, active, locked, unavailable bool) {
		t.Helper()
		st, err := store.GetPassStatus(ctx, "acct_a", at)
		if err != nil || st.Active != active || st.RenewalLocked != locked || st.SubscriptionsUnavailable != unavailable {
			t.Fatalf("%s: %+v %v", when, st, err)
		}
	}
	check("no lock", now, true, false, false)
	if _, err := store.LockPlanRenewal(ctx, "acct_a", "pass", "automatic", "period_end", "sub_1", "terms", now); err != nil {
		t.Fatal(err)
	}
	check("current", now, true, true, false)
	check("ended", end, false, false, false)
	if _, err := store.SetPassSubscriptionStatus(ctx, "sub_1", "canceled", true, now.UnixMilli(), end.UnixMilli(), end.UnixMilli(), end); err != nil {
		t.Fatal(err)
	}
	buy("2", end)
	check("a new Pass, with the old lock still active", end, true, false, false)
	if _, err := store.BanSubscriptions(ctx, "acct_a", "terms", now); err != nil {
		t.Fatal(err)
	}
	check("banned", end, true, true, true)
	check("banned, ended", end.Add(30*24*time.Hour), false, true, true)
}

// A period paid from balance never renews by itself; the lock stops the next
// purchase, the renewal reminder, and is announced by email.
func TestRenewalLockOnBalancePeriod(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled, cfg.RevocationEnabled, cfg.WalletEnabled = true, true, true
	store.SetUnlimitedPlanConfig(cfg)
	seedPrepaidAccount(t, store, "acct_b", 100_000_000)
	if _, err := store.SubscribeUnlimitedAgents(ctx, "acct_b", 1, "k1", now); err != nil {
		t.Fatal(err)
	}
	end := now.Add(PlanDuration)
	soon := end.Add(-24 * time.Hour)
	ending := func() int {
		t.Helper()
		p, err := store.ListUnlimitedEndingPeriods(ctx, 3*24*time.Hour, 0, 100, soon)
		if err != nil {
			t.Fatal(err)
		}
		return len(p)
	}
	if ending() != 1 {
		t.Fatal("no reminder before the lock")
	}
	if _, err := store.LockPlanRenewal(ctx, "acct_b", "unlimited", "operator", "period_end", "", "terms", now); err != nil {
		t.Fatal(err)
	}
	if ending() != 0 {
		t.Fatal("a locked account is still asked to renew")
	}
	if _, err := store.SubscribeUnlimitedAgents(ctx, "acct_b", 1, "k2", soon); !errors.Is(err, ErrPlanNotRenewed) || !isUnlimitedRefusal(err) {
		t.Fatalf("renewal from balance: %v", err)
	}
	if bal, err := store.PrepaidBalanceFor(ctx, "acct_b"); err != nil || bal.Available() != 100_000_000-UnlimitedPriceFor(1) {
		t.Fatalf("balance %+v %v", bal, err)
	}
	got, err := store.ListPlanNonRenewalNotices(ctx, 0, 100, now)
	if err != nil || len(got) != 1 || got[0].Banned || got[0].PeriodEndUTC != end.Format(time.RFC3339) {
		t.Fatalf("notices %+v %v", got, err)
	}
	if got, err := store.ListPlanNonRenewalNotices(ctx, got[0].ID, 100, now); err != nil || len(got) != 0 {
		t.Fatalf("page after the last id: %+v %v", got, err)
	}
	if got, err := store.ListPlanNonRenewalNotices(ctx, 0, 100, end); err != nil || len(got) != 0 {
		t.Fatalf("listed after the period: %+v %v", got, err)
	}
}

// Which locks are listed, and with which time. Each case has one account and a
// lock at hour 0; times are hours from then. A row reads "tier mode end", with
// the end of the period (period_end) or of the plan (now).
func TestPlanNonRenewalNoticeRules(t *testing.T) {
	ctx := context.Background()
	t0 := time.Date(2026, 12, 30, 23, 50, 0, 0, time.UTC)
	const day, month = 24, 30 * 24
	at := func(h int) time.Time { return t0.Add(time.Duration(h) * time.Hour) }
	ms := func(h int) int64 { return at(h).UnixMilli() }
	type fx struct {
		*testing.T
		s *Store
	}
	lock := func(f fx, plan, source, mode, sub string) {
		f.Helper()
		if changed, err := f.s.LockPlanRenewal(ctx, "acct_n", plan, source, mode, sub, "terms", t0.Add(400*time.Millisecond)); err != nil || !changed {
			f.Fatalf("lock %v %v", changed, err)
		}
	}
	op := func(f fx, plan, mode, sub string) { f.Helper(); lock(f, plan, "operator", mode, sub) }
	ban := func(f fx) {
		f.Helper()
		if _, err := f.s.BanSubscriptions(ctx, "acct_n", "terms", t0); err != nil {
			f.Fatal(err)
		}
	}
	unban := func(f fx) {
		f.Helper()
		if _, err := f.s.UnbanSubscriptions(ctx, "acct_n", "reviewed", at(2)); err != nil {
			f.Fatal(err)
		}
	}
	fee := func(f fx, id, from, to int) {
		f.Helper()
		mustExecTest(f.T, f.s, `INSERT INTO plan_fee_charges (id, account_id, tier, event_type, model, price_credits, period_start_ms, period_end_ms, created_at_utc)
VALUES (?, 'acct_n', 'unlimited', 'subscribe', 'm', 10, ?, ?, ?)`, id, ms(from), ms(to), at(from).Format(time.RFC3339Nano))
	}
	revoke := func(f fx, id, h int) {
		f.Helper()
		mustExecTest(f.T, f.s, `INSERT INTO plan_fee_revocations (charge_id, account_id, reason, actor, created_at_utc) VALUES (?, 'acct_n', 'operator_abuse', 'operator', ?)`,
			id, at(h).Add(300*time.Millisecond).Format(time.RFC3339Nano))
	}
	// end is 0 while the subscription is live; paid means that it granted a period.
	unlimited := func(f fx, sub, status string, off, periodEnd, end int, paid bool) {
		f.Helper()
		ended, charge := int64(0), 0
		if end != 0 {
			ended = ms(end)
		}
		if paid {
			charge = 1
		}
		mustExecTest(f.T, f.s, `INSERT INTO unlimited_subscriptions (account_id, stripe_subscription_id, mode, agents, status, cancel_at_period_end, current_period_end_ms, canceled_at_ms, created_at_utc, updated_at_utc)
VALUES ('acct_n', ?, 'monthly', 1, ?, ?, ?, ?, '', '')`, sub, status, off, ms(periodEnd), ended)
		mustExecTest(f.T, f.s, `INSERT INTO unlimited_subscription_invoices (stripe_invoice_id, stripe_subscription_id, account_id, charge_id, amount_cents, created_at_utc) VALUES (?, ?, 'acct_n', ?, 100, '')`, "in_"+sub, sub, charge)
	}
	pass := func(f fx, tier, status string, off, periodEnd, end int) {
		f.Helper()
		ended := int64(0)
		if end != 0 {
			ended = ms(end)
		}
		mustExecTest(f.T, f.s, `INSERT INTO pass_subscriptions (account_id, tier, stripe_subscription_id, status, cancel_at_period_end, current_period_end_ms, canceled_at_ms, created_at_utc, updated_at_utc)
VALUES ('acct_n', ?, 'sub_p', ?, ?, ?, ?, '', '')`, tier, status, off, ms(periodEnd), ended)
	}
	failed := func(f fx, sub string) {
		plan := RenewalLockPlanUnlimited
		if strings.HasPrefix(sub, "sub_p") {
			plan = RenewalLockPlanPass
		}
		f.Helper()
		for range 2 { // a repeated stop records it again
			if err := f.s.RecordFailedPlanPayment(ctx, "acct_n", plan, sub, ms(0), t0); err != nil {
				f.Fatal(err)
			}
		}
	}
	passPaid := func(f fx, h int) { // paid at h; the current period starts at 0
		f.Helper()
		mustExecTest(f.T, f.s, `UPDATE pass_subscriptions SET current_period_start_ms = ?`, ms(0))
		mustExecTest(f.T, f.s, `INSERT INTO pass_subscription_invoices (stripe_invoice_id, stripe_subscription_id, account_id, tier, amount_cents, granted, created_at_utc) VALUES (?, 'sub_p', 'acct_n', 'pass', 499, 1, ?)`,
			fmt.Sprintf("in_%d", h), at(h).Format(time.RFC3339Nano))
	}
	refundPass := func(f fx, h int) {
		f.Helper()
		cfg := config.DefaultPassPlanConfig()
		cfg.RevocationEnabled = true
		f.s.SetPassPlanConfig(cfg)
		if _, err := f.s.RevokePassSubscription(ctx, PassRevokeInput{AccountID: "acct_n", SubscriptionID: "sub_p", Reason: "operator_abuse"}, at(h)); err != nil {
			f.Fatal(err)
		}
	}
	for name, tc := range map[string]struct {
		setup func(f fx)
		at    int // hours
		want  string
	}{
		// The plan runs and does not renew.
		"pass":              {func(f fx) { pass(f, "pass", "active", 1, month, 0); op(f, "pass", "period_end", "sub_p") }, 1, "pass period_end 720 operator"},
		"pass plus, banned": {func(f fx) { ban(f); pass(f, "pass_plus", "active", 1, month, 0); op(f, "pass", "period_end", "sub_p") }, 1, "pass_plus period_end 720 banned"},
		"pass still renews": {func(f fx) { pass(f, "pass", "active", 0, month, 0); op(f, "pass", "period_end", "sub_p") }, 1, ""},
		"pass unpaid, live": {func(f fx) { ban(f); pass(f, "pass", "past_due", 1, month, 0); op(f, "pass", "period_end", "sub_p") }, 1, ""},
		"pass over":         {func(f fx) { ban(f); pass(f, "pass", "canceled", 1, day, day); op(f, "pass", "period_end", "sub_p") }, day + 1, ""},
		"lifted ban, old lock": {func(f fx) {
			pass(f, "pass", "active", 1, month, 0)
			op(f, "pass", "period_end", "sub_p")
			ban(f)
			unban(f)
		}, 3, "pass period_end 720 operator"},
		"two sources, one mail": {func(f fx) {
			pass(f, "pass", "active", 1, month, 0)
			lock(f, "pass", "automatic", "period_end", "sub_p")
			op(f, "pass", "period_end", "sub_p")
		}, 1, "pass period_end 720 operator"},
		"unlimited card": {func(f fx) {
			fee(f, 1, -1, month)
			unlimited(f, "sub_u", "active", 1, month, 0, true)
			op(f, "unlimited", "period_end", "sub_u")
		}, 1, "unlimited period_end 720 operator"},
		"unlimited renews": {func(f fx) {
			fee(f, 1, -1, month)
			unlimited(f, "sub_u", "active", 0, month, 0, true)
			op(f, "unlimited", "period_end", "sub_u")
		}, 1, ""},
		"balance, open page": {func(f fx) {
			fee(f, 1, -1, month)
			unlimited(f, "sub_u", "incomplete", 0, month, 0, false)
			op(f, "unlimited", "period_end", "")
		}, 1, "unlimited period_end 720 operator"},
		"both plans, by id": {func(f fx) {
			fee(f, 1, -1, month)
			pass(f, "pass", "active", 1, day, 0)
			op(f, "pass", "period_end", "sub_p")
			op(f, "unlimited", "period_end", "")
		}, 1, "pass period_end 24 operator, unlimited period_end 720 operator"},

		// Ended at once.
		"ended": {func(f fx) { ban(f); fee(f, 1, -1, month); op(f, "unlimited", "now", ""); revoke(f, 1, 1) }, 2, "unlimited now 1 banned"},
		"ended, prepaid period too": {func(f fx) {
			ban(f)
			fee(f, 1, -1, day)
			fee(f, 2, day, month)
			op(f, "unlimited", "now", "")
			revoke(f, 1, 1)
			revoke(f, 2, 1)
		}, 2, "unlimited now 1 banned"},
		"ended in the lock second": {func(f fx) { ban(f); fee(f, 1, -1, month); op(f, "unlimited", "now", ""); revoke(f, 1, 0) }, 1, "unlimited now 0 banned"},
		"ended, no ban":            {func(f fx) { fee(f, 1, -1, month); op(f, "unlimited", "now", ""); revoke(f, 1, 1) }, 2, ""},
		"ended, ban lifted":        {func(f fx) { fee(f, 1, -1, month); op(f, "unlimited", "now", ""); ban(f); revoke(f, 1, 1); unban(f) }, 3, ""},
		"still running":            {func(f fx) { ban(f); fee(f, 1, -1, month); op(f, "unlimited", "now", "") }, 2, ""},
		"still running, off": {func(f fx) {
			ban(f)
			fee(f, 1, -1, month)
			unlimited(f, "sub_u", "active", 1, month, 0, true)
			op(f, "unlimited", "period_end", "sub_u")
			op(f, "unlimited", "now", "sub_u")
		}, 2, ""},
		"ran out before the stop": {func(f fx) { ban(f); fee(f, 1, -1, 3); op(f, "unlimited", "now", "") }, 4, "unlimited now 3 banned"},
		"never had the plan":      {func(f fx) { ban(f); op(f, "unlimited", "now", "") }, 1, ""},
		"never paid": {func(f fx) {
			ban(f)
			unlimited(f, "sub_u", "canceled", 0, month, 1, false)
			op(f, "unlimited", "now", "sub_u")
		}, 2, ""},
		"over before":     {func(f fx) { ban(f); fee(f, 1, -month, -1); op(f, "unlimited", "now", "") }, 1, ""},
		"refunded before": {func(f fx) { ban(f); fee(f, 1, -month, month); revoke(f, 1, -2); op(f, "unlimited", "now", "") }, 1, ""},
		"unpaid card": {func(f fx) {
			ban(f)
			fee(f, 1, -month, -1)
			unlimited(f, "sub_u", "canceled", 0, month, 1, true)
			op(f, "unlimited", "now", "sub_u")
		}, 2, "unlimited now 1 banned"},
		"card ends, period later": {func(f fx) {
			ban(f)
			fee(f, 1, -1, month)
			unlimited(f, "sub_u", "canceled", 0, month, 1, true)
			op(f, "unlimited", "now", "sub_u")
			revoke(f, 1, 5)
		}, 6, "unlimited now 5 banned"},
		"pass ended":        {func(f fx) { ban(f); pass(f, "pass_plus", "canceled", 0, month, 1); op(f, "pass", "now", "sub_p") }, 2, "pass_plus now 1 banned"},
		"pass ended before": {func(f fx) { ban(f); pass(f, "pass", "canceled", 0, month, -1); op(f, "pass", "now", "sub_p") }, 2, ""},
		"card ended before": {func(f fx) {
			ban(f)
			fee(f, 1, -month, -5)
			unlimited(f, "sub_u", "canceled", 0, month, -5, true)
			op(f, "unlimited", "now", "sub_u")
		}, 2, ""},
		"card not ended yet": {func(f fx) {
			ban(f)
			fee(f, 1, -1, month)
			unlimited(f, "sub_u", "active", 0, month, 0, true)
			op(f, "unlimited", "now", "sub_u")
			revoke(f, 1, 1)
		}, 2, ""},
		"one plan ended": {func(f fx) {
			ban(f)
			fee(f, 1, -1, month)
			pass(f, "pass", "canceled", 0, month, 1)
			op(f, "pass", "now", "sub_p")
			op(f, "unlimited", "period_end", "")
		}, 2, "pass now 1 banned, unlimited period_end 720 banned"},
		"both modes, one mail": {func(f fx) {
			ban(f)
			pass(f, "pass", "canceled", 0, month, 1)
			op(f, "pass", "period_end", "sub_p")
			op(f, "pass", "now", "sub_p")
		}, 2, "pass now 1 banned"},
		"a week after the end": {func(f fx) { ban(f); fee(f, 1, -1, month); op(f, "unlimited", "now", ""); revoke(f, 1, 5*day) }, 12*day - 1, "unlimited now 120 banned"},
		"over a week after":    {func(f fx) { ban(f); fee(f, 1, -1, month); op(f, "unlimited", "now", ""); revoke(f, 1, 5*day) }, 12*day + 1, ""},

		// An unpaid plan ends early under a lock for the end of the period.
		"unpaid card, period_end": {func(f fx) {
			ban(f)
			fee(f, 1, -month, -1)
			unlimited(f, "sub_u", "canceled", 0, month, 1, true)
			op(f, "unlimited", "period_end", "sub_u")
		}, 2, "unlimited now 1 banned"},
		"unpaid card, free period over": {func(f fx) {
			ban(f)
			fee(f, 1, -1, day)
			unlimited(f, "sub_u", "canceled", 0, month, 1, true)
			op(f, "unlimited", "period_end", "sub_u")
		}, day + 1, ""},
		"another account's card": {func(f fx) {
			ban(f)
			fee(f, 1, -month, -1)
			unlimited(f, "sub_u", "canceled", 0, month, 1, true)
			mustExecTest(f.T, f.s, `UPDATE unlimited_subscriptions SET account_id = 'acct_o'`)
			op(f, "unlimited", "now", "sub_u")
		}, 2, ""},
		"trial, not renewed": {func(f fx) {
			unlimited(f, "sub_u", "trialing", 1, day, 0, false)
			op(f, "unlimited", "period_end", "sub_u")
		}, 1, "unlimited period_end 24 operator"},
		"trial still renews": {func(f fx) {
			unlimited(f, "sub_u", "trialing", 0, day, 0, false)
			op(f, "unlimited", "period_end", "sub_u")
		}, 1, ""},
		"now lock released": {func(f fx) {
			pass(f, "pass", "active", 1, month, 0)
			op(f, "pass", "period_end", "sub_p")
			op(f, "pass", "now", "sub_p")
			mustExecTest(f.T, f.s, `UPDATE plan_renewal_locks SET released_at_utc = 'x', release_note = 'x' WHERE mode = 'now'`)
		}, 1, "pass period_end 720 operator"},
		"pass ended, then refunded": {func(f fx) {
			ban(f)
			pass(f, "pass", "canceled", 0, month, 1)
			op(f, "pass", "now", "sub_p")
			refundPass(f, 5)
		}, 6, "pass now 1 banned"},
		"pass refunded while it ran": {func(f fx) {
			ban(f)
			pass(f, "pass", "active", 0, month, 0)
			op(f, "pass", "now", "sub_p")
			refundPass(f, 5)
		}, 6, "pass now 5 banned"},
		"pass refunded, period_end": {func(f fx) {
			ban(f)
			pass(f, "pass", "active", 1, month, 0)
			op(f, "pass", "period_end", "sub_p")
			refundPass(f, 5)
		}, 6, ""},
		"no plan, period_end":     {func(f fx) { ban(f); op(f, "unlimited", "period_end", "") }, 1, ""},
		"no pass row":             {func(f fx) { ban(f); op(f, "pass", "period_end", "sub_x"); op(f, "pass", "now", "sub_x") }, 1, ""},
		"over in the lock second": {func(f fx) { ban(f); fee(f, 1, -month, 0); op(f, "unlimited", "now", "") }, 1, "unlimited now 0 banned"},
		"unpaid card, no ban": {func(f fx) {
			fee(f, 1, -month, -1)
			unlimited(f, "sub_u", "canceled", 0, month, 1, true)
			mustExecTest(f.T, f.s, `UPDATE unlimited_subscriptions SET current_period_start_ms = ? WHERE stripe_subscription_id = 'sub_u'`, ms(0))
			op(f, "unlimited", "period_end", "sub_u")
			failed(f, "sub_u")
		}, 2, "unlimited now 1 operator"},
		"card not charged yet, no ban": {func(f fx) {
			fee(f, 1, -month, -1)
			unlimited(f, "sub_u", "canceled", 0, month, 1, true)
			mustExecTest(f.T, f.s, `UPDATE unlimited_subscriptions SET current_period_start_ms = ? WHERE stripe_subscription_id = 'sub_u'`, ms(0))
			op(f, "unlimited", "period_end", "sub_u")
			failed(f, "sub_other")
		}, 2, ""},
		"card period refunded before, no ban": {func(f fx) {
			fee(f, 1, -1, month)
			revoke(f, 1, -1)
			unlimited(f, "sub_u", "canceled", 0, month, 1, true)
			mustExecTest(f.T, f.s, `UPDATE unlimited_subscriptions SET current_period_start_ms = ? WHERE stripe_subscription_id = 'sub_u'`, ms(0))
			op(f, "unlimited", "period_end", "sub_u")
			failed(f, "sub_u")
		}, 2, ""},
		"unpaid card, now lock, no ban": {func(f fx) {
			fee(f, 1, -month, -1)
			unlimited(f, "sub_u", "canceled", 0, month, 1, true)
			mustExecTest(f.T, f.s, `UPDATE unlimited_subscriptions SET current_period_start_ms = ? WHERE stripe_subscription_id = 'sub_u'`, ms(0))
			op(f, "unlimited", "now", "sub_u")
			failed(f, "sub_u")
		}, 2, ""},
		"unpaid pass, no ban": {func(f fx) {
			pass(f, "pass_plus", "canceled", 0, month, 1)
			passPaid(f, -month)
			op(f, "pass", "period_end", "sub_p")
			failed(f, "sub_p")
		}, 2, "pass_plus now 1 operator"},
		"unpaid pass, previous period failed": {func(f fx) {
			pass(f, "pass", "canceled", 0, month, 1)
			passPaid(f, -month)
			op(f, "pass", "period_end", "sub_p")
			if err := f.s.RecordFailedPlanPayment(ctx, "acct_n", "pass", "sub_p", ms(-month), t0); err != nil {
				f.Fatal(err)
			}
		}, 2, ""},
		"unpaid pass, automatic sub_1 then operator sub_2": {func(f fx) {
			pass(f, "pass", "canceled", 0, month, 1)
			passPaid(f, -month)
			lock(f, "pass", "automatic", "period_end", "sub_p")
			mustExecTest(f.T, f.s, `INSERT INTO plan_failed_payments (stripe_subscription_id, period_start_ms, recorded_at_utc) VALUES ('sub_p', ?, ?)`, ms(0), t0.Format(time.RFC3339Nano))
			op(f, "pass", "period_end", "sub_p2")
		}, 2, ""},
		"unpaid pass, automatic first, no ban": {func(f fx) {
			pass(f, "pass", "canceled", 0, month, 1)
			passPaid(f, -month)
			lock(f, "pass", "automatic", "period_end", "sub_p")
			op(f, "pass", "period_end", "sub_p")
			failed(f, "sub_p")
		}, 2, "pass now 1 operator"},
		"unpaid pass, automatic only": {func(f fx) {
			pass(f, "pass", "canceled", 0, month, 1)
			passPaid(f, -month)
			lock(f, "pass", "automatic", "period_end", "sub_p")
			failed(f, "sub_p")
		}, 2, ""},
		"pass not charged yet, no ban": {func(f fx) {
			pass(f, "pass", "canceled", 0, month, 1)
			passPaid(f, -month)
			op(f, "pass", "period_end", "sub_p")
		}, 2, ""},
		"pass paid after a failure, no ban": {func(f fx) {
			pass(f, "pass", "canceled", 0, month, 1)
			passPaid(f, -month)
			passPaid(f, 0)
			op(f, "pass", "period_end", "sub_p")
			failed(f, "sub_p")
		}, 2, ""},
		"pass never paid, no ban": {func(f fx) {
			pass(f, "pass", "canceled", 0, month, 1)
			op(f, "pass", "period_end", "sub_p")
			failed(f, "sub_p")
		}, 2, ""},
		"automatic only": {func(f fx) {
			pass(f, "pass", "active", 1, month, 0)
			lock(f, "pass", "automatic", "period_end", "sub_p")
		}, 1, "pass period_end 720"},
		"operator lock released, automatic left": {func(f fx) {
			pass(f, "pass", "active", 1, month, 0)
			lock(f, "pass", "automatic", "period_end", "sub_p")
			op(f, "pass", "period_end", "sub_p")
			mustExecTest(f.T, f.s, `UPDATE plan_renewal_locks SET released_at_utc = 'x', release_note = 'x' WHERE source = 'operator'`)
		}, 1, "pass period_end 720"},
		"unpaid card, free period left": {func(f fx) {
			ban(f)
			fee(f, 1, -1, day)
			unlimited(f, "sub_u", "canceled", 0, month, 1, true)
			op(f, "unlimited", "period_end", "sub_u")
		}, 2, "unlimited period_end 24 banned"},
		"paid card, over": {func(f fx) {
			ban(f)
			fee(f, 1, -month, day)
			unlimited(f, "sub_u", "canceled", 1, day, day, true)
			op(f, "unlimited", "period_end", "sub_u")
		}, day + 1, ""},
		"refunded under the lock": {func(f fx) {
			ban(f)
			fee(f, 1, -1, month)
			unlimited(f, "sub_u", "canceled", 1, month, 1, true)
			op(f, "unlimited", "period_end", "sub_u")
			revoke(f, 1, 1)
		}, 2, ""},
		"unpaid pass, period_end":         {func(f fx) { ban(f); pass(f, "pass", "canceled", 0, month, 1); op(f, "pass", "period_end", "sub_p") }, 2, "pass now 1 banned"},
		"unpaid pass, period_end, no ban": {func(f fx) { pass(f, "pass", "canceled", 0, month, 1); op(f, "pass", "period_end", "sub_p") }, 2, ""},
	} {
		t.Run(name, func(t *testing.T) {
			f := fx{t, newTestStripeBillingStore(t)}
			tc.setup(f)
			got, err := f.s.ListPlanNonRenewalNotices(ctx, 0, 100, at(tc.at))
			if err != nil {
				t.Fatal(err)
			}
			var rows []string
			for _, n := range got {
				end := n.PeriodEndUTC + n.EndedAtUTC
				when, err := time.Parse(time.RFC3339, end)
				if err != nil || (n.EndedAtUTC != "") != (n.Mode == RenewalLockModeNow) || n.AccountID != "acct_n" {
					t.Fatalf("notice %+v %v", n, err)
				}
				row := fmt.Sprintf("%s %s %d", n.Tier, n.Mode, int(when.Sub(t0)/time.Hour))
				if n.Banned {
					row += " banned"
				} else if n.Source == RenewalLockSourceOperator {
					row += " operator"
				} else if n.Source != RenewalLockSourceAutomatic {
					t.Fatalf("notice %+v", n)
				}
				rows = append(rows, row)
			}
			if got := strings.Join(rows, ", "); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPlanNonRenewalNoticesQueryPlan(t *testing.T) {
	store := newTestStripeBillingStore(t)
	// With statistics SQLite would otherwise walk the primary key.
	mustExecTest(t, store, `INSERT INTO plan_renewal_locks (account_id, plan, source, mode, stripe_subscription_id, note, locked_at_utc) VALUES ('a', 'pass', 'operator', 'now', 's', 'n', 'x'), ('b', 'pass', 'operator', 'now', 's', 'n', 'x')`)
	mustExecTest(t, store, `ANALYZE`)
	rows, err := store.db.Query(`EXPLAIN QUERY PLAN `+planNonRenewalNoticesSQL, 0, 1, 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var plan strings.Builder
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(detail + "\n")
	}
	got := plan.String()
	if strings.Contains(got, "SCAN ") || !strings.Contains(got, "idx_plan_renewal_locks_active") {
		t.Fatalf("query plan:\n%s", got)
	}
}

// Both parameters of unfinishedPlanStopsSQL: a period paid from balance is
// unfinished while it runs, and the limit is that of the whole list.
func TestUnfinishedPlanStopsPeriodAndLimit(t *testing.T) {
	store := newTestStripeBillingStore(t)
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	end := now.Add(time.Hour)
	for _, acct := range []string{"a", "b"} {
		mustExecTest(t, store, `INSERT INTO plan_fee_charges (account_id, tier, event_type, model, price_credits, period_start_ms, period_end_ms, created_at_utc) VALUES (?, 'unlimited', 'subscribe', 'm', 1, 1, ?, ?)`, acct, end.UnixMilli(), now.Format(time.RFC3339Nano))
		if _, err := store.BanSubscriptions(context.Background(), acct, "terms", now, PlanLock{"unlimited", RenewalLockModeNow, ""}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		at          time.Time
		limit, want int
	}{{now, 10, 2}, {now, 1, 1}, {end, 10, 0}} {
		if got, err := store.UnfinishedPlanStops(context.Background(), tc.limit, tc.at); err != nil || len(got) != tc.want {
			t.Fatalf("%+v: %+v %v", tc, got, err)
		}
	}
	// Cursor pagination reaches past the limit without starvation.
	p1, err := store.UnfinishedPlanStopsAfter(context.Background(), UnfinishedPlanStop{}, 1, now)
	if err != nil || len(p1) != 1 || p1[0].AccountID != "a" {
		t.Fatalf("page 1: %+v %v", p1, err)
	}
	p2, err := store.UnfinishedPlanStopsAfter(context.Background(), p1[0], 1, now)
	if err != nil || len(p2) != 1 || p2[0].AccountID != "b" {
		t.Fatalf("page 2: %+v %v", p2, err)
	}
	p3, err := store.UnfinishedPlanStopsAfter(context.Background(), p2[0], 1, now)
	if err != nil || len(p3) != 0 {
		t.Fatalf("page 3: %+v %v", p3, err)
	}
}

func TestUnfinishedPlanStopsTimestampAndPassJoin(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	whole := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	subsec := whole.Add(100 * time.Millisecond)
	end := whole.Add(time.Hour)
	// Same-second 0ns period vs 100ms lock must still be found (RFC3339Nano '.' < 'Z').
	mustExecTest(t, store, `INSERT INTO plan_fee_charges (account_id, tier, event_type, model, price_credits, period_start_ms, period_end_ms, created_at_utc) VALUES ('acct_ts', 'unlimited', 'subscribe', 'm', 1, 1, ?, ?)`, end.UnixMilli(), whole.Format(time.RFC3339Nano))
	if _, err := store.BanSubscriptions(ctx, "acct_ts", "terms", subsec, PlanLock{"unlimited", RenewalLockModeNow, ""}); err != nil {
		t.Fatal(err)
	}
	// Pass now lock with stale subscription ID must still find the live Pass row on the same account.
	mustExecTest(t, store, `INSERT INTO pass_subscriptions (account_id, stripe_customer_id, stripe_subscription_id, tier, status, cancel_at_period_end, first_period_start_ms, current_period_end_ms, created_at_utc, updated_at_utc) VALUES ('acct_ps', 'cus_ps', 'sub_new', 'pass', 'active', 0, 1, ?, ?, ?)`, end.UnixMilli(), whole.Format(time.RFC3339Nano), whole.Format(time.RFC3339Nano))
	if _, err := store.BanSubscriptions(ctx, "acct_ps", "terms", subsec, PlanLock{"pass", RenewalLockModeNow, "sub_old"}); err != nil {
		t.Fatal(err)
	}
	got, err := store.UnfinishedPlanStops(ctx, 10, subsec)
	if err != nil || len(got) != 2 {
		t.Fatalf("got %+v err %v", got, err)
	}
	if got[0].AccountID != "acct_ps" || got[0].Mode != RenewalLockModeNow || got[0].StripeSubscriptionID != "sub_new" {
		t.Fatalf("pass arm: %+v", got[0])
	}
	if got[1].AccountID != "acct_ts" || got[1].Mode != RenewalLockModeNow {
		t.Fatalf("unlimited arm: %+v", got[1])
	}
}

func TestLockPlanRenewalForBanRejectsReleasedBan(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	banID, changed, err := store.BanSubscriptionsWithID(ctx, "acct_ban", "terms", now)
	if err != nil || !changed || banID <= 0 {
		t.Fatalf("ban: id=%d changed=%v err=%v", banID, changed, err)
	}
	if _, err := store.UnbanSubscriptions(ctx, "acct_ban", "mistake", now); err != nil {
		t.Fatal(err)
	}
	locked, lChanged, err := store.LockPlanRenewalForBan(ctx, "acct_ban", "unlimited", RenewalLockModeNow, "sub_1", "terms", banID, now)
	if err != nil || locked || lChanged {
		t.Fatalf("expected no lock after unban: locked=%v changed=%v err=%v", locked, lChanged, err)
	}
	if err := store.PlanRenewalAllowed(ctx, "acct_ban", "unlimited", "sub_1"); err != nil {
		t.Fatalf("orphan lock created: %v", err)
	}
}

// A failed payment is noted only for the plan and account of an active
// period-end lock, and not when a stop at once covers the plan too.
func TestRecordFailedPlanPayment(t *testing.T) {
	ctx, now := context.Background(), time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		modes         []string
		account, plan string
		want          int
	}{
		"period end":    {[]string{"period_end"}, "acct_f", "pass", 1},
		"also now":      {[]string{"period_end", "now"}, "acct_f", "pass", 0},
		"only now":      {[]string{"now"}, "acct_f", "pass", 0},
		"other account": {[]string{"period_end"}, "acct_g", "pass", 0},
		"other plan":    {[]string{"period_end"}, "acct_f", "unlimited", 0},
	} {
		t.Run(name, func(t *testing.T) {
			store := newTestStripeBillingStore(t)
			for _, mode := range tc.modes {
				if _, err := store.LockPlanRenewal(ctx, "acct_f", "pass", "operator", mode, "sub_f", "terms", now); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.RecordFailedPlanPayment(ctx, tc.account, tc.plan, "sub_f", 0, now); err != nil {
				t.Fatal(err)
			}
			var n int
			if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM plan_failed_payments`).Scan(&n); err != nil || n != tc.want {
				t.Fatalf("%d rows, want %d: %v", n, tc.want, err)
			}
		})
	}
}

// An automatic Pass lock records only its own subscription in
// plan_stopped_subscriptions so late payments stay non-strike after unlock,
// and records no failed payment.
func TestRecordStoppedPlanSubscriptionAutomatic(t *testing.T) {
	ctx, now := context.Background(), time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	store := newTestStripeBillingStore(t)
	if _, err := store.LockPlanRenewal(ctx, "acct_a", RenewalLockPlanPass, RenewalLockSourceAutomatic, RenewalLockModePeriodEnd, "sub_a", "auto", now); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordFailedPlanPayment(ctx, "acct_a", RenewalLockPlanPass, "sub_a", 0, now); err != nil {
		t.Fatal(err)
	}
	var failedN int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM plan_failed_payments`).Scan(&failedN); err != nil || failedN != 0 {
		t.Fatalf("plan_failed_payments %d, want 0: %v", failedN, err)
	}
	if err := store.RecordStoppedPlanSubscription(ctx, "acct_a", RenewalLockPlanPass, "sub_other", now); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordStoppedPlanSubscription(ctx, "acct_a", RenewalLockPlanPass, "sub_a", now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UnlockPlanRenewal(ctx, "acct_a", RenewalLockPlanPass, "released", now); err != nil {
		t.Fatal(err)
	}
	if err := subscriptionStoppedQ(ctx, store.db, "acct_a", RenewalLockPlanPass, "sub_a"); !errors.Is(err, ErrPlanNotRenewed) {
		t.Fatalf("sub_a after unlock: got %v, want ErrPlanNotRenewed", err)
	}
	if err := subscriptionStoppedQ(ctx, store.db, "acct_a", RenewalLockPlanPass, "sub_other"); err != nil {
		t.Fatalf("sub_other after unlock: got %v, want nil", err)
	}
}

// The checks run on every plan purchase and plan summary, and the reminder every
// few hours: none may read a whole table.
func TestPlanRefusalQueryPlans(t *testing.T) {
	store := newTestStripeBillingStore(t)
	for name, tc := range map[string]struct {
		query string
		args  []any
		want  []string
	}{
		"ban":        {subscriptionBanSQL, []any{"a"}, []string{"USING COVERING INDEX idx_subscription_bans_active (account_id=?)"}},
		"match":      {subscriptionBanMatchedSQL, []any{"a"}, []string{"m USING INDEX idx_subscription_ban_matches_account (account_id=?)", "subscription_ban_matching USING INTEGER PRIMARY KEY"}},
		"purchase":   {planPurchaseLockSQL, []any{"a", "pass"}, []string{"USING COVERING INDEX idx_plan_renewal_locks_operator (account_id=? AND plan=?)"}},
		"renewal":    {planRenewalLockSQL, []any{"a", "pass", "s"}, []string{"USING INDEX idx_plan_renewal_locks_account (account_id=? AND plan=?)"}},
		"ended now":  {planEndedAtOnceSQL, []any{"a", "pass"}, []string{"USING COVERING INDEX idx_plan_renewal_locks_operator (account_id=? AND plan=? AND mode=?)"}},
		"stopped":    {planStopRecordedSQL, []any{"a", "pass", "s"}, []string{"USING INDEX idx_plan_renewal_locks_account (account_id=? AND plan=?)"}},
		"lift locks": {releaseBanLocksSQL, []any{"a", "x", "n"}, []string{"plan_renewal_locks USING INDEX idx_plan_renewal_locks_account (account_id=?)", "idx_subscription_bans_active (account_id=?)"}},
		"lift ban":   {releaseBanSQL, []any{"a", "x", "n"}, []string{"idx_subscription_bans_active (account_id=?)"}},
		"reminder":   {unlimitedEndingPeriodsSQL, []any{0, UnlimitedFundingBalance, 1, 2, 100}, []string{"k USING INDEX idx_plan_renewal_locks_account (account_id=? AND plan=?)", "b USING COVERING INDEX idx_subscription_bans_active (account_id=?)", "m USING INDEX idx_subscription_ban_matches_account (account_id=?)"}},
	} {
		rows, err := store.db.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+tc.query, tc.args...)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var plan strings.Builder
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan.WriteString(detail + "\n")
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(plan.String(), "\n") {
			if strings.HasPrefix(line, "SCAN ") && line != "SCAN CONSTANT ROW" {
				t.Fatalf("%s scans a table:\n%s", name, plan.String())
			}
		}
		for _, want := range tc.want {
			if !strings.Contains(plan.String(), want) {
				t.Fatalf("%s does not use %q:\n%s", name, want, plan.String())
			}
		}
	}
}

// A plan that Stripe ended just before the lock by its own clock was ended by it.
func TestPlanNonRenewalNoticeStripeClock(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 12, 0, 30, 0, time.UTC)
	for before, want := range map[time.Duration]int{9 * time.Second: 2, 11 * time.Second: 0} {
		store := newTestStripeBillingStore(t)
		ended := now.Add(-before).UnixMilli()
		mustExecTest(t, store, `INSERT INTO unlimited_subscriptions (account_id, stripe_subscription_id, mode, agents, status, current_period_end_ms, canceled_at_ms, created_at_utc, updated_at_utc) VALUES ('a', 'sub_u', 'monthly', 1, 'canceled', ?, ?, '', '')`, ended+1e9, ended)
		mustExecTest(t, store, `INSERT INTO unlimited_subscription_invoices (stripe_invoice_id, stripe_subscription_id, account_id, charge_id, amount_cents, created_at_utc) VALUES ('in_u', 'sub_u', 'a', 1, 100, '')`)
		mustExecTest(t, store, `INSERT INTO pass_subscriptions (account_id, tier, stripe_subscription_id, status, current_period_end_ms, canceled_at_ms, created_at_utc, updated_at_utc) VALUES ('a', 'pass', 'sub_p', 'canceled', ?, ?, '', '')`, ended+1e9, ended)
		if _, err := store.BanSubscriptions(ctx, "a", "terms", now, PlanLock{"unlimited", "now", "sub_u"}, PlanLock{"pass", "now", "sub_p"}); err != nil {
			t.Fatal(err)
		}
		if got, err := store.ListPlanNonRenewalNotices(ctx, 0, 100, now.Add(time.Minute)); err != nil || len(got) != want {
			t.Fatalf("%v before the lock: %+v %v", before, got, err)
		}
	}
}

func TestPlanNonRenewalNoticePages(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	store := newTestStripeBillingStore(t)
	for _, acct := range []string{"c", "a", "b"} {
		mustExecTest(t, store, `INSERT INTO pass_subscriptions (account_id, tier, stripe_subscription_id, status, cancel_at_period_end, current_period_end_ms, created_at_utc, updated_at_utc) VALUES (?, 'pass', 'sub_' || ?, 'active', 1, ?, '', '')`, acct, acct, now.Add(time.Hour).UnixMilli())
		if _, err := store.LockPlanRenewal(ctx, acct, "pass", RenewalLockSourceOperator, "period_end", "sub_"+acct, "terms", now); err != nil {
			t.Fatal(err)
		}
	}
	mustExecTest(t, store, `ANALYZE`)
	var after int64
	for _, want := range []string{"c", "a", "b"} {
		got, err := store.ListPlanNonRenewalNotices(ctx, after, 1, now)
		if err != nil || len(got) != 1 || got[0].AccountID != want || got[0].ID <= after {
			t.Fatalf("after %d: %+v %v, want %s", after, got, err, want)
		}
		after = got[0].ID
	}
}

func TestUnfinishedPurchaseIsNoPlan(t *testing.T) {
	store := newTestStripeBillingStore(t)
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	mustExecTest(t, store, `INSERT INTO unlimited_subscriptions (account_id, stripe_subscription_id, mode, agents, status, current_period_end_ms, created_at_utc, updated_at_utc) VALUES ('a', 'sub_u', 'monthly', 1, 'incomplete', ?, '', '')`, now.Add(time.Hour).UnixMilli())
	if st, err := store.RenewalLockStatusFor(context.Background(), "a", now); err != nil || st.Plans[0].Active || st.Plans[0].PeriodEndUTC != "" {
		t.Fatalf("status %+v %v", st, err)
	}
}
