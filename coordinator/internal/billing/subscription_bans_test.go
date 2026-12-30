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
	cfg.SalesEnabled, cfg.RevocationEnabled, cfg.WalletEnabled = true, true, true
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
	if err := store.SubscriptionsAllowed(ctx, "acct_other"); err != nil {
		t.Fatalf("another account: %v", err)
	}
	if st, err := store.GetUnlimitedStatus(ctx, "acct_b", now); err != nil || !st.RenewalLocked || !st.SubscriptionsUnavailable {
		t.Fatalf("unlimited status %+v %v", st, err)
	}
	if st, err := store.GetPassStatus(ctx, "acct_b", now); err != nil || !st.RenewalLocked || !st.SubscriptionsUnavailable {
		t.Fatalf("pass status %+v %v", st, err)
	}

	for _, q := range []string{
		`DELETE FROM subscription_bans`,
		`UPDATE subscription_bans SET note = 'edited'`,
		`UPDATE subscription_bans SET account_id = 'acct_c', released_at_utc = 'x'`,
	} {
		if _, err := store.db.ExecContext(ctx, q); err == nil {
			t.Fatalf("%s was accepted", q)
		}
	}

	// Lifting the ban lifts the operator's plan locks with it.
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
	ban(true)
	if bans, err := store.ActiveSubscriptionBans(ctx); err != nil || len(bans) != 1 {
		t.Fatalf("active %+v %v", bans, err)
	}
	if p, err := store.ListUnlimitedEndingPeriods(ctx, 3*24*time.Hour, 0, 100, now.Add(PlanDuration-24*time.Hour)); err != nil || len(p) != 0 {
		t.Fatalf("a banned account is asked to renew: %+v %v", p, err)
	}
}
