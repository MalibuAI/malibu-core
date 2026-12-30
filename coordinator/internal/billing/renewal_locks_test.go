package billing

import (
	"context"
	"errors"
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
	lock(true)
	lock(false)
	if err := planPurchaseAllowedQ(ctx, store.db, "acct_a", "pass"); err != nil {
		t.Fatalf("another plan is locked too: %v", err)
	}
	for _, q := range []string{
		`DELETE FROM plan_renewal_locks`,
		`UPDATE plan_renewal_locks SET note = 'edited'`,
		`UPDATE plan_renewal_locks SET account_id = 'acct_b', released_at_utc = 'x'`,
	} {
		if _, err := store.db.ExecContext(ctx, q); err == nil {
			t.Fatalf("%s was accepted", q)
		}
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

// A period paid from balance never renews by itself; the lock stops the next
// purchase and the renewal reminder.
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
}
