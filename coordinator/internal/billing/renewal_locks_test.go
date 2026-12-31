package billing

import (
	"context"
	"errors"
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
	if active, err := store.ActiveRenewalLocks(ctx); err != nil || len(active) != 2 || active[0].Note != "terms" || active[1].Note != "terms" {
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
	if active, err := store.ActiveRenewalLocks(ctx); err != nil || len(active) != 1 {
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

// A plan ended at once can end after the lock, when Stripe failed at first. The
// notice carries the time it ended.
func TestPlanNonRenewalNoticeEndTime(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 23, 50, 0, 0, time.UTC)
	ended := now.Add(20 * time.Minute)
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled, cfg.RevocationEnabled = true, true
	store.SetUnlimitedPlanConfig(cfg)
	seedPrepaidAccount(t, store, "acct_b", 100_000_000)
	if _, err := store.SubscribeUnlimitedAgents(ctx, "acct_b", 1, "k1", now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	mustExecTest(t, store, `INSERT INTO pass_subscriptions (account_id, tier, stripe_subscription_id, status, current_period_end_ms, canceled_at_ms, created_at_utc, updated_at_utc)
VALUES ('acct_b', 'pass', 'sub_p', 'canceled', ?, ?, '', '')`, now.Add(PlanDuration).UnixMilli(), ended.UnixMilli())
	for plan, sub := range map[string]string{"unlimited": "", "pass": "sub_p"} {
		if _, err := store.LockPlanRenewal(ctx, "acct_b", plan, RenewalLockSourceOperator, RenewalLockModeNow, sub, "terms", now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.RevokeUnlimited(ctx, RevokeUnlimitedInput{AccountID: "acct_b", Reason: UnlimitedRevokeReasonOperatorAbuse}, ended); err != nil {
		t.Fatal(err)
	}
	got, err := store.ListPlanNonRenewalNotices(ctx, 0, 100, ended)
	if err != nil || len(got) != 2 {
		t.Fatalf("notices %+v %v", got, err)
	}
	for _, n := range got {
		if n.EndedAtUTC != ended.Format(time.RFC3339) || n.LockedAtUTC != now.Format(time.RFC3339) || n.PeriodEndUTC != "" {
			t.Fatalf("notice %+v", n)
		}
	}
	// Turning renewal off earlier is not the end of the plan.
	mustExecTest(t, store, `UPDATE pass_subscriptions SET canceled_at_ms = ?`, now.Add(-time.Hour).UnixMilli())
	got, err = store.ListPlanNonRenewalNotices(ctx, 0, 100, ended)
	if err != nil || len(got) != 2 {
		t.Fatalf("notices %+v %v", got, err)
	}
	for _, n := range got {
		if n.Tier == "pass" && n.EndedAtUTC != n.LockedAtUTC {
			t.Fatalf("notice %+v", n)
		}
	}
}

func TestPlanNonRenewalNoticesQueryPlan(t *testing.T) {
	store := newTestStripeBillingStore(t)
	rows, err := store.db.Query(`EXPLAIN QUERY PLAN `+planNonRenewalNoticesSQL, 0, 1, 100, "")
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
		"purchase":   {planPurchaseLockSQL, []any{"a", "pass"}, []string{"USING COVERING INDEX idx_plan_renewal_locks_operator (account_id=? AND plan=?)"}},
		"renewal":    {planRenewalLockSQL, []any{"a", "pass", "s"}, []string{"USING INDEX idx_plan_renewal_locks_account (account_id=? AND plan=?)"}},
		"lift locks": {releaseBanLocksSQL, []any{"a", "x", "n"}, []string{"plan_renewal_locks USING INDEX idx_plan_renewal_locks_account (account_id=?)", "idx_subscription_bans_active (account_id=?)"}},
		"lift ban":   {releaseBanSQL, []any{"a", "x", "n"}, []string{"idx_subscription_bans_active (account_id=?)"}},
		"reminder":   {unlimitedEndingPeriodsSQL, []any{0, UnlimitedFundingBalance, 1, 2, 100}, []string{"k USING INDEX idx_plan_renewal_locks_account (account_id=? AND plan=?)", "b USING COVERING INDEX idx_subscription_bans_active (account_id=?)"}},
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
