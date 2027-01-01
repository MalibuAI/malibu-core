package billing

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

func TestSubscriptionBan(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled, cfg.RevocationEnabled, cfg.WalletEnabled, cfg.TrialEnabled = true, true, true, true
	store.SetUnlimitedPlanConfig(cfg)
	pass := config.DefaultPassPlanConfig()
	pass.SalesEnabled, pass.RevocationEnabled = true, true
	pass.Tiers.Pass.StripePriceID = "price_pass"
	store.SetPassPlanConfig(pass)
	seedPrepaidAccount(t, store, "acct_b", 100_000_000)

	for _, tc := range [][2]string{{"", "n"}, {"acct_b", " "}} {
		if _, err := store.BanSubscriptions(ctx, tc[0], tc[1], now); !errors.Is(err, ErrPlanInvalidInput) {
			t.Fatalf("%q: %v", tc, err)
		}
	}
	ban := func(want bool) {
		t.Helper()
		if changed, err := store.BanSubscriptions(ctx, "acct_b", "terms", now); err != nil || changed != want {
			t.Fatalf("ban %v %v", changed, err)
		}
	}
	ban(true)
	ban(false)

	// Every way to get a plan is refused, and nothing is charged.
	_, balErr := store.SubscribeUnlimitedAgents(ctx, "acct_b", 1, "k1", now)
	_, oldErr := store.SubscribePlanWithIdempotency(ctx, "acct_b", "pro", false, "k2", now)
	_, _, quoteErr := store.QuoteUnlimitedPeriod(ctx, "acct_b", 1, now)
	_, passErr := store.PassCheckoutPrecheck(ctx, "acct_b", "pass", "", now)
	_, _, mintErr := store.CheckAndMintPassInvoice(ctx, PassInvoiceInput{
		InvoiceID: "in_b", SubscriptionID: "sub_b", AccountID: "acct_b", CustomerID: "cus_b", Tier: PassTierStandard, PaymentIntentID: "pi_b",
		AmountCents: pass.Tiers.Pass.PriceCents, PeriodStartMs: now.UnixMilli(), PeriodEndMs: now.Add(PlanDuration).UnixMilli(), Card: PassCardTelemetry{Fingerprint: "fp_b"},
	}, now)
	for name, err := range map[string]error{
		"balance": balErr, "earlier plan": oldErr, "wallet": quoteErr, "pass": passErr, "paid pass page": mintErr,
		"renew unlimited": store.PlanRenewalAllowed(ctx, "acct_b", "unlimited", "sub_x"), "renew pass": store.PlanRenewalAllowed(ctx, "acct_b", "pass", "sub_y"),
	} {
		if !errors.Is(err, ErrSubscriptionsUnavailable) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if !isUnlimitedRefusal(ErrSubscriptionsUnavailable) {
		t.Fatal("a wallet payment of a banned account would be retried, not kept as balance")
	}
	if bal, err := store.PrepaidBalanceFor(ctx, "acct_b"); err != nil || bal.Available() != 100_000_000 {
		t.Fatalf("balance %+v %v", bal, err)
	}
	if err := subscriptionsAllowedQ(ctx, store.db, "acct_other"); err != nil {
		t.Fatalf("another account: %v", err)
	}
	if st, err := store.GetUnlimitedStatus(ctx, "acct_b", now); err != nil || !st.RenewalLocked || !st.SubscriptionsUnavailable || st.TrialEligible {
		t.Fatalf("unlimited status %+v %v", st, err)
	}
	if st, err := store.GetPassStatus(ctx, "acct_b", now); err != nil || !st.RenewalLocked || !st.SubscriptionsUnavailable {
		t.Fatalf("pass status %+v %v", st, err)
	}

	for _, q := range []string{
		`DELETE FROM subscription_bans`,
		`UPDATE subscription_bans SET note = 'edited'`,
		`UPDATE subscription_bans SET account_id = 'acct_c', released_at_utc = 'x'`,
		`INSERT OR REPLACE INTO subscription_bans (id, account_id, note, banned_at_utc) SELECT id, 'acct_c', 'edited', 'x' FROM subscription_bans`,
	} {
		if _, err := store.db.ExecContext(ctx, q); err == nil {
			t.Fatalf("%s was accepted", q)
		}
	}

	if _, err := store.db.ExecContext(ctx, `INSERT OR REPLACE INTO subscription_bans (account_id, note, banned_at_utc) VALUES ('acct_b', 'edited', 'x')`); err != nil {
		t.Fatal(err)
	}
	if bans, err := store.ActiveSubscriptionBans(ctx); err != nil || len(bans) != 1 || bans[0].Note != "terms" {
		t.Fatalf("the ban was replaced: %+v %v", bans, err)
	}

	// Lifting the ban lifts the plan locks that came with it.
	if _, err := store.LockPlanRenewal(ctx, "acct_b", "unlimited", RenewalLockSourceOperator, RenewalLockModeNow, "", "terms", now); err != nil {
		t.Fatal(err)
	}
	if changed, err := store.UnbanSubscriptions(ctx, "acct_b", "reviewed", now); err != nil || !changed {
		t.Fatalf("unban %v %v", changed, err)
	}
	if changed, err := store.UnbanSubscriptions(ctx, "acct_b", "reviewed", now); err != nil || changed {
		t.Fatalf("repeat unban %v %v", changed, err)
	}
	st, err := store.RenewalLockStatusFor(ctx, "acct_b", now)
	if err != nil || st.SubscriptionsBanned || len(st.Bans) != 1 || st.Bans[0].ReleaseNote != "reviewed" || st.Plans[0].PurchaseRefused || st.Plans[1].PurchaseRefused {
		t.Fatalf("status %+v %v", st, err)
	}
	if _, err := store.SubscribeUnlimitedAgents(ctx, "acct_b", 1, "k3", now); err != nil {
		t.Fatalf("after the ban: %v", err)
	}
	if st, err := store.GetUnlimitedStatus(ctx, "acct_other", now); err != nil || !st.TrialEligible {
		t.Fatalf("trial of another account %+v %v", st, err)
	}
	ban(true)
	if bans, err := store.ActiveSubscriptionBans(ctx); err != nil || len(bans) != 1 {
		t.Fatalf("active %+v %v", bans, err)
	}
	if p, err := store.ListUnlimitedEndingPeriods(ctx, 3*24*time.Hour, 0, 100, now.Add(PlanDuration-24*time.Hour)); err != nil || len(p) != 0 {
		t.Fatalf("a banned account is asked to renew: %+v %v", p, err)
	}
}

// Only the locks recorded under a ban go with it. A lock from before it, and one
// recorded without any ban, stay until they are released themselves.
func TestUnbanKeepsOtherLocks(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	const acct = "acct_k"
	lock := func(plan, mode string) {
		t.Helper()
		if _, err := store.LockPlanRenewal(ctx, acct, plan, RenewalLockSourceOperator, mode, "", "terms", now); err != nil {
			t.Fatal(err)
		}
	}
	unban := func(want bool) {
		t.Helper()
		if changed, err := store.UnbanSubscriptions(ctx, acct, "reviewed", now); err != nil || changed != want {
			t.Fatalf("unban %v %v", changed, err)
		}
	}
	lock("unlimited", "period_end")
	unban(false)
	if err := planPurchaseAllowedQ(ctx, store.db, acct, "unlimited"); !errors.Is(err, ErrPlanNotRenewed) {
		t.Fatalf("lifting no ban released a lock: %v", err)
	}
	for range 2 {
		if changed, err := store.BanSubscriptions(ctx, acct, "terms", now); err != nil || !changed {
			t.Fatalf("ban %v %v", changed, err)
		}
		lock("unlimited", "period_end")
		lock("unlimited", "now")
		lock("pass", "period_end")
		if _, err := store.LockPlanRenewal(ctx, acct, "pass", RenewalLockSourceAutomatic, "period_end", "sub_k", "auto", now); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.ExecContext(ctx, `UPDATE plan_renewal_locks SET ban_id = 0, released_at_utc = 'x' WHERE ban_id > 0`); err == nil {
			t.Fatal("a lock was taken off its ban")
		}
		unban(true)
		active, err := store.listRenewalLocks(ctx, `WHERE released_at_utc = ''`)
		if err != nil || len(active) != 2 || active[0].Source != RenewalLockSourceAutomatic || active[1].Plan != "unlimited" || active[1].Mode != "period_end" || active[0].BanID != 0 || active[1].BanID != 0 {
			t.Fatalf("active after the ban %+v %v", active, err)
		}
	}
	if err := planPurchaseAllowedQ(ctx, store.db, acct, "unlimited"); !errors.Is(err, ErrPlanNotRenewed) {
		t.Fatalf("the earlier lock: %v", err)
	}
	if err := planPurchaseAllowedQ(ctx, store.db, acct, "pass"); err != nil {
		t.Fatalf("the lock of the ban: %v", err)
	}
}

// A free period is refused like a paid one on both grant routes. A repeated call
// still returns the period it gave before.
func TestPlanRefusalCoversGrants(t *testing.T) {
	now := grantTestNow
	ctx := context.Background()
	stops := map[string]struct {
		set, clear func(*Store, string) (bool, error)
		want       error
	}{
		"ban": {
			func(s *Store, a string) (bool, error) { return s.BanSubscriptions(ctx, a, "terms", now) },
			func(s *Store, a string) (bool, error) { return s.UnbanSubscriptions(ctx, a, "reviewed", now) },
			ErrSubscriptionsUnavailable,
		},
		"plan lock": {
			func(s *Store, a string) (bool, error) {
				return s.LockPlanRenewal(ctx, a, "unlimited", RenewalLockSourceOperator, RenewalLockModePeriodEnd, "", "terms", now)
			},
			func(s *Store, a string) (bool, error) {
				return s.UnlockPlanRenewal(ctx, a, "unlimited", "reviewed", now)
			},
			ErrPlanNotRenewed,
		},
	}
	grants := map[string]func(*Store, GrantUnlimitedInput) (GrantUnlimitedResult, error){
		"operator": func(s *Store, in GrantUnlimitedInput) (GrantUnlimitedResult, error) {
			return s.GrantUnlimited(ctx, in, now)
		},
		"support": func(s *Store, in GrantUnlimitedInput) (GrantUnlimitedResult, error) {
			return s.GrantSupportUnlimited(ctx, in, now)
		},
	}
	for stopName, stop := range stops {
		for route, grant := range grants {
			t.Run(stopName+"/"+route, func(t *testing.T) {
				store := openTestBillingStore(t)
				store.SetUnlimitedPlanConfig(config.UnlimitedPlanConfig{MaxActiveSubscribers: 20, RevocationEnabled: true})
				seedGoogleSignInForTest(t, store, "acct_new", "7001")
				seedGoogleSignInForTest(t, store, "acct_had", "7002")
				had := GrantUnlimitedInput{AccountID: "acct_had", Note: "goodwill", IdempotencyKey: "k"}
				if res, err := grant(store, had); err != nil || res.Replayed {
					t.Fatalf("before: %+v %v", res, err)
				}
				for _, acct := range []string{"acct_new", "acct_had"} {
					if changed, err := stop.set(store, acct); err != nil || !changed {
						t.Fatalf("stop %s: %v %v", acct, changed, err)
					}
				}
				if res, err := grant(store, had); err != nil || !res.Replayed {
					t.Fatalf("replay: %+v %v", res, err)
				}
				fresh := GrantUnlimitedInput{AccountID: "acct_new", Note: "goodwill", IdempotencyKey: "k"}
				if _, err := grant(store, fresh); !errors.Is(err, stop.want) {
					t.Fatalf("grant: %v, want %v", err, stop.want)
				}
				if st, err := store.GetUnlimitedStatus(ctx, "acct_new", now); err != nil || st.Active {
					t.Fatalf("status %+v %v", st, err)
				}
				if changed, err := stop.clear(store, "acct_new"); err != nil || !changed {
					t.Fatalf("release: %v %v", changed, err)
				}
				if res, err := grant(store, fresh); err != nil || res.Replayed || !res.Unlimited.Active {
					t.Fatalf("after the release: %+v %v", res, err)
				}
			})
		}
	}
}

// A ban and the locks of its plans are written together or not at all.
func TestBanWithLocks(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)
	unlimited, pass := PlanLock{"unlimited", RenewalLockModeNow, "sub_u"}, PlanLock{"pass", RenewalLockModePeriodEnd, "sub_p"}
	state := func(bans, locks int) {
		t.Helper()
		st, err := store.RenewalLockStatusFor(ctx, "a", now)
		if err != nil || len(st.Bans) != bans || len(st.Locks) != locks {
			t.Fatalf("status %+v %v", st, err)
		}
		for _, l := range st.Locks {
			if l.BanID != st.Bans[0].ID {
				t.Fatalf("lock %+v is not tied to the ban", l)
			}
		}
	}
	if changed, err := store.BanSubscriptions(ctx, "a", "terms", now, unlimited, PlanLock{"pass", "later", "sub_p"}); err == nil || changed {
		t.Fatalf("invalid mode: %v %v", changed, err)
	}
	state(0, 0)
	for _, step := range []struct {
		locks   []PlanLock
		changed bool
		want    int
	}{
		{[]PlanLock{unlimited}, true, 1},
		{[]PlanLock{unlimited}, false, 1},
		{[]PlanLock{unlimited, pass}, true, 2},
		{nil, false, 2},
	} {
		if changed, err := store.BanSubscriptions(ctx, "a", "terms", now, step.locks...); err != nil || changed != step.changed {
			t.Fatalf("%+v: %v %v", step, changed, err)
		}
		state(1, step.want)
	}
}
