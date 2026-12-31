package prepaid

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
)

func TestUnlimitedRenewalLock(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()
	end := now.Add(30 * 24 * time.Hour)
	const acct, path = "acct_l", "POST /v1/subscriptions/sub_l"
	lock := func(note string) (bool, error) { return svc.LockPlanRenewal(ctx, acct, "unlimited", note, false) }
	set := func(k string, v any) {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		fake.subs["sub_l"][k] = v
	}
	get := func(k string) any {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return fake.subs["sub_l"][k]
	}
	notices := func(want int) []billing.PlanNonRenewalNotice {
		t.Helper()
		got, err := store.ListPlanNonRenewalNotices(ctx, 0, 100, *now)
		if err != nil || len(got) != want {
			t.Fatalf("notices %+v %v, want %d", got, err, want)
		}
		return got
	}

	if _, err := lock("no plan"); !errors.Is(err, ErrRenewalLockNoPlan) {
		t.Fatalf("no plan: %v", err)
	}
	fake.addSub("sub_l", acct, "monthly", "active", 1, *now, end)
	fake.addInvoice("in_l", "sub_l", acct, "pi_l", "subscription_create", "fp_l", billing.UnlimitedMonthlyCentsPerSeat, 1, *now, end)
	if rec := postStripeEvent(t, svc, *now, "evt_l", "invoice.paid", map[string]any{"id": "in_l"}); rec.Code != http.StatusOK {
		t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
	}
	if _, err := lock(" "); !errors.Is(err, billing.ErrPlanInvalidInput) {
		t.Fatalf("a note is required: %v", err)
	}
	if n := len(fake.forms[path]); n != 0 {
		t.Fatalf("refused lock wrote to Stripe %d times", n)
	}

	// Stripe unreachable: the lock holds, and no email is due until a repeat
	// turns renewal off.
	fake.mu.Lock()
	saved := fake.subs["sub_l"]
	delete(fake.subs, "sub_l")
	fake.mu.Unlock()
	if changed, err := lock("terms"); !changed || !errors.Is(err, ErrStripeUpstream) {
		t.Fatalf("stripe down: %v %v", changed, err)
	}
	fake.mu.Lock()
	fake.subs["sub_l"] = saved
	fake.mu.Unlock()
	notices(0)
	if err := svc.ResumeUnlimited(ctx, acct); !errors.Is(err, billing.ErrPlanNotRenewed) {
		t.Fatalf("resume before Stripe was reached: %v", err)
	}
	if changed, err := lock("terms"); changed || err != nil {
		t.Fatalf("repeat: %v %v", changed, err)
	}
	if get("cancel_at_period_end") != true {
		t.Fatal("renewal still on in Stripe")
	}
	if n := notices(1)[0]; n.AccountID != acct || n.Tier != "unlimited" || n.PeriodEndUTC != end.Format(time.RFC3339) {
		t.Fatalf("notice %+v", n)
	}
	st, err := store.GetUnlimitedStatus(ctx, acct, *now)
	if err != nil || !st.Active || !st.CancelAtPeriodEnd || !st.RenewalLocked {
		t.Fatalf("status %+v %v", st, err)
	}

	// The customer can neither resume nor add seats; both refusals come before
	// any Stripe write.
	writes := len(fake.forms[path])
	if err := svc.ResumeUnlimited(ctx, acct); !errors.Is(err, billing.ErrPlanNotRenewed) {
		t.Fatalf("resume: %v", err)
	}
	if _, err := svc.ChangeUnlimitedSeats(ctx, acct, 2); !errors.Is(err, billing.ErrPlanNotRenewed) {
		t.Fatalf("seats: %v", err)
	}
	if n := len(fake.forms[path]); n != writes {
		t.Fatal("a refused change wrote to Stripe")
	}

	// Renewal turned on outside the Console is turned off again.
	set("cancel_at_period_end", false)
	set("cancel_at", nil)
	if rec := postStripeEvent(t, svc, *now, "evt_u", "customer.subscription.updated", map[string]any{"id": "sub_l"}); rec.Code != http.StatusOK {
		t.Fatalf("subscription.updated %d %s", rec.Code, rec.Body)
	}
	if get("cancel_at_period_end") != true {
		t.Fatal("webhook left a locked subscription renewing")
	}
	notices(1)

	// Clearing the lock leaves renewal off; the customer may turn it on.
	if changed, err := store.UnlockPlanRenewal(ctx, acct, "unlimited", "reviewed", *now); err != nil || !changed {
		t.Fatalf("unlock %v %v", changed, err)
	}
	if get("cancel_at_period_end") != true {
		t.Fatal("clearing the lock turned renewal on")
	}
	notices(0)
	if err := svc.ResumeUnlimited(ctx, acct); err != nil {
		t.Fatal(err)
	}

	// Once the plan is over, a locked account cannot buy it again.
	if _, err := lock("again"); err != nil {
		t.Fatal(err)
	}
	set("status", "canceled")
	if rec := postStripeEvent(t, svc, end, "evt_d", "customer.subscription.deleted", map[string]any{"id": "sub_l"}); rec.Code != http.StatusOK && rec.Code != http.StatusBadRequest {
		t.Fatalf("subscription.deleted %d %s", rec.Code, rec.Body)
	}
	*now = end.Add(time.Hour)
	_ = postStripeEvent(t, svc, *now, "evt_d2", "customer.subscription.deleted", map[string]any{"id": "sub_l"})
	notices(0)
	_, err = svc.CreateUnlimitedCheckout(ctx, UnlimitedCheckoutRequest{AccountID: acct, Mode: "monthly", Seats: 1, SuccessURL: "https://malibu.tech/ok", CancelURL: "https://malibu.tech/no"})
	if !errors.Is(err, billing.ErrPlanNotRenewed) {
		t.Fatalf("checkout: %v", err)
	}
	if _, _, err := store.QuoteUnlimitedPeriod(ctx, acct, 1, *now); !errors.Is(err, billing.ErrPlanNotRenewed) {
		t.Fatalf("balance period: %v", err)
	}
	if changed, err := lock("repeat after the end"); changed || err != nil {
		t.Fatalf("repeat after the end: %v %v", changed, err)
	}
}

// A lock on a subscription whose renewal is unpaid ends it, so Stripe stops
// retrying the payment.
func TestUnlimitedRenewalLockEndsUnpaidPlan(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()
	end := now.Add(30 * 24 * time.Hour)
	fake.addSub("sub_p", "acct_p", "monthly", "active", 1, *now, end)
	fake.addInvoice("in_p", "sub_p", "acct_p", "pi_p", "subscription_create", "fp_p", billing.UnlimitedMonthlyCentsPerSeat, 1, *now, end)
	if rec := postStripeEvent(t, svc, *now, "evt_p", "invoice.paid", map[string]any{"id": "in_p"}); rec.Code != http.StatusOK {
		t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
	}
	fake.mu.Lock()
	fake.subs["sub_p"]["status"] = "past_due"
	fake.subs["sub_p"]["current_period_start"], fake.subs["sub_p"]["current_period_end"] = end.Unix(), end.Add(30*24*time.Hour).Unix()
	fake.mu.Unlock()
	*now = end.Add(24 * time.Hour)
	if _, err := svc.LockPlanRenewal(ctx, "acct_p", "unlimited", "terms", false); err != nil {
		t.Fatal(err)
	}
	// Without a ban the email says that the last payment did not go through.
	if got, err := store.ListPlanNonRenewalNotices(ctx, 0, 100, *now); err != nil || len(got) != 1 || got[0].Banned || got[0].Source != "operator" || got[0].EndedAtUTC == "" {
		t.Fatalf("notices without a ban %+v %v", got, err)
	}
	if _, err := svc.BanSubscriptions(ctx, "acct_p", billing.RenewalLockModePeriodEnd, "terms"); err != nil {
		t.Fatal(err)
	}
	if got, err := store.ListPlanNonRenewalNotices(ctx, 0, 100, *now); err != nil || len(got) != 1 || got[0].Mode != billing.RenewalLockModeNow || got[0].EndedAtUTC != now.Format(time.RFC3339) {
		t.Fatalf("notices %+v %v", got, err)
	}
	if len(fake.deleted) != 1 {
		t.Fatalf("deleted %v", fake.deleted)
	}
	if _, found, err := store.GetUnlimitedCardSubscription(ctx, "acct_p"); err != nil || found {
		t.Fatalf("subscription still live: %v %v", found, err)
	}
}

func TestPassRenewalLock(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()
	cfg := config.DefaultPassPlanConfig()
	cfg.SalesEnabled, cfg.RevocationEnabled = true, true
	cfg.Tiers.Pass.StripePriceID = "price_pass"
	store.SetPassPlanConfig(cfg)
	mint := func(acct, sub string, end time.Time) {
		t.Helper()
		if _, _, err := store.CheckAndMintPassInvoice(ctx, billing.PassInvoiceInput{
			InvoiceID: "in_" + sub, SubscriptionID: sub, AccountID: acct, CustomerID: "cus_" + acct, Tier: billing.PassTierStandard,
			PaymentIntentID: "pi_" + sub, AmountCents: cfg.Tiers.Pass.PriceCents, PeriodStartMs: now.UnixMilli(), PeriodEndMs: end.UnixMilli(),
			Card: billing.PassCardTelemetry{Fingerprint: "fp_" + sub},
		}, *now); err != nil {
			t.Fatal(err)
		}
		fake.addSub(sub, acct, "", "active", 1, *now, end)
		fake.mu.Lock()
		fake.subs[sub]["metadata"] = map[string]any{"account_id": acct, "malibu_product": "pass", "pass_tier": "pass"}
		fake.mu.Unlock()
	}
	end := now.Add(30 * 24 * time.Hour)
	mint("acct_op", "sub_op", end)
	mint("acct_auto", "sub_auto", end)

	if changed, err := svc.LockPlanRenewal(ctx, "acct_op", "pass", "terms", false); err != nil || !changed {
		t.Fatalf("lock %v %v", changed, err)
	}
	if _, err := store.LockPlanRenewal(ctx, "acct_auto", "pass", billing.RenewalLockSourceAutomatic, "period_end", "sub_auto", "auto", *now); err != nil {
		t.Fatal(err)
	}
	// The automatic lock is applied by the next subscription event when the
	// first Stripe call failed.
	if rec := postStripeEvent(t, svc, *now, "evt_auto", "customer.subscription.updated", map[string]any{"id": "sub_auto", "metadata": map[string]any{"account_id": "acct_auto", "malibu_product": "pass", "pass_tier": "pass"}}); rec.Code != http.StatusOK {
		t.Fatalf("webhook %d %s", rec.Code, rec.Body)
	}
	for _, sub := range []string{"sub_op", "sub_auto"} {
		if fake.subs[sub]["cancel_at_period_end"] != true {
			t.Fatalf("%s still renews", sub)
		}
	}
	got, err := store.ListPlanNonRenewalNotices(ctx, 0, 100, *now)
	if err != nil || len(got) != 2 || got[0].Tier != "pass" || got[0].AccountID != "acct_op" || got[1].AccountID != "acct_auto" {
		t.Fatalf("notices %+v %v", got, err)
	}
	if st, err := store.GetPassStatus(ctx, "acct_op", *now); err != nil || !st.Active || !st.RenewalLocked {
		t.Fatalf("status %+v %v", st, err)
	}

	// After the period only the operator's lock refuses another Pass.
	later := end.Add(time.Hour)
	if _, err := store.PassCheckoutPrecheck(ctx, "acct_op", "pass", "", later); !errors.Is(err, billing.ErrPlanNotRenewed) {
		t.Fatalf("operator lock: %v", err)
	}
	if _, err := store.PassCheckoutPrecheck(ctx, "acct_auto", "pass", "", later); err != nil {
		t.Fatalf("automatic lock refused a new Pass: %v", err)
	}
}

func enablePassForTest(store *billing.Store) config.PassPlanConfig {
	cfg := config.DefaultPassPlanConfig()
	cfg.SalesEnabled = true
	cfg.Tiers.Pass.StripePriceID = "price_pass"
	store.SetPassPlanConfig(cfg)
	return cfg
}

// A ban stops every plan of the account, refunds a payment that a page opened
// earlier still brings in, and finishes in the background what Stripe refused.
func TestSubscriptionBanStopsEveryPlan(t *testing.T) {
	for _, mode := range []string{billing.RenewalLockModePeriodEnd, billing.RenewalLockModeNow} {
		t.Run(mode, func(t *testing.T) {
			svc, store, fake, now := newUnlimitedTestService(t)
			cfg := enablePassForTest(store)
			ctx := context.Background()
			end := now.Add(30 * 24 * time.Hour)
			const acct = "acct_l"
			ended := mode == billing.RenewalLockModeNow

			fake.addSub("sub_l", acct, "monthly", "active", 1, *now, end)
			fake.addInvoice("in_l", "sub_l", acct, "pi_l", "subscription_create", "fp_l", billing.UnlimitedMonthlyCentsPerSeat, 1, *now, end)
			if rec := postStripeEvent(t, svc, *now, "evt_l", "invoice.paid", map[string]any{"id": "in_l"}); rec.Code != http.StatusOK {
				t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
			}
			if _, _, err := store.CheckAndMintPassInvoice(ctx, billing.PassInvoiceInput{
				InvoiceID: "in_p", SubscriptionID: "sub_p", AccountID: acct, CustomerID: "cus_" + acct, Tier: billing.PassTierStandard,
				PaymentIntentID: "pi_p", AmountCents: cfg.Tiers.Pass.PriceCents, PeriodStartMs: now.UnixMilli(), PeriodEndMs: end.UnixMilli(),
				Card: billing.PassCardTelemetry{Fingerprint: "fp_p"},
			}, *now); err != nil {
				t.Fatal(err)
			}
			fake.addSub("sub_p", acct, "", "active", 1, *now, end)
			fake.mu.Lock()
			fake.subs["sub_p"]["metadata"] = map[string]any{"account_id": acct, "malibu_product": "pass", "pass_tier": "pass"}
			saved := fake.subs["sub_p"]
			delete(fake.subs, "sub_p") // Stripe fails for one of the two plans
			fake.mu.Unlock()

			if _, err := svc.BanSubscriptions(ctx, acct, "later", "terms"); !errors.Is(err, billing.ErrPlanInvalidInput) {
				t.Fatalf("mode: %v", err)
			}
			if changed, err := svc.BanSubscriptions(ctx, acct, mode, "terms"); !changed || !errors.Is(err, ErrStripeUpstream) {
				t.Fatalf("stripe down for the Pass: %v %v", changed, err)
			}
			if left, err := store.UnfinishedPlanStops(ctx, 10, *now); err != nil || len(left) == 0 || left[0].StripeSubscriptionID != "sub_p" {
				t.Fatalf("unfinished %+v %v", left, err)
			}
			fake.mu.Lock()
			fake.subs["sub_p"] = saved
			fake.mu.Unlock()
			svc.retryPlanStops(ctx, store)
			if left, err := store.UnfinishedPlanStops(ctx, 10, *now); err != nil || len(left) != 0 {
				t.Fatalf("after the retry: %+v %v", left, err)
			}
			for _, sub := range []string{"sub_l", "sub_p"} {
				if off := fake.subs[sub]["status"] == "canceled"; off != ended {
					t.Fatalf("%s status %v", sub, fake.subs[sub]["status"])
				}
				if !ended && fake.subs[sub]["cancel_at_period_end"] != true {
					t.Fatalf("%s still renews", sub)
				}
			}
			if st, err := store.GetUnlimitedStatus(ctx, acct, *now); err != nil || st.Active == ended || !st.SubscriptionsUnavailable {
				t.Fatalf("unlimited %+v %v", st, err)
			}
			if st, err := store.GetPassStatus(ctx, acct, *now); err != nil || st.Active == ended || !st.SubscriptionsUnavailable {
				t.Fatalf("pass %+v %v", st, err)
			}
			got, err := store.ListPlanNonRenewalNotices(ctx, 0, 100, *now)
			if err != nil || len(got) != 2 || !got[0].Banned || !got[1].Banned || got[0].Mode != mode || got[1].Mode != mode || (got[0].PeriodEndUTC == "") != ended {
				t.Fatalf("notices %+v %v", got, err)
			}
			if got, err := store.ListPlanNonRenewalNotices(ctx, 0, 100, now.Add(8*24*time.Hour)); err != nil || (len(got) == 0) != ended {
				t.Fatalf("notices a week later %+v %v", got, err)
			}
			if changed, err := svc.BanSubscriptions(ctx, acct, mode, "again"); changed || err != nil {
				t.Fatalf("repeat: %v %v", changed, err)
			}
		})
	}
}

func TestSubscriptionBanWithoutPlan(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()
	end := now.Add(30 * 24 * time.Hour)
	enablePassForTest(store)
	if changed, err := svc.BanSubscriptions(ctx, "acct_n", billing.RenewalLockModePeriodEnd, "terms"); err != nil || !changed {
		t.Fatalf("ban %v %v", changed, err)
	}
	for _, mode := range []string{"monthly", "trial"} {
		if _, err := svc.CreateUnlimitedCheckout(ctx, UnlimitedCheckoutRequest{AccountID: "acct_n", Mode: mode, Seats: 1, SuccessURL: "https://malibu.tech/ok", CancelURL: "https://malibu.tech/no"}); !errors.Is(err, billing.ErrSubscriptionsUnavailable) {
			t.Fatalf("%s checkout: %v", mode, err)
		}
	}

	// The page was open before the ban and is paid after it.
	fake.addSub("sub_n", "acct_n", "monthly", "active", 1, *now, end)
	fake.addInvoice("in_n", "sub_n", "acct_n", "pi_n", "subscription_create", "fp_n", billing.UnlimitedMonthlyCentsPerSeat, 1, *now, end)
	if rec := postStripeEvent(t, svc, *now, "evt_n", "invoice.paid", map[string]any{"id": "in_n"}); rec.Code != http.StatusOK {
		t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
	}
	if len(fake.deleted) != 1 || len(fake.forms["POST /v1/refunds"]) != 1 {
		t.Fatalf("deleted %v, refunds %d", fake.deleted, len(fake.forms["POST /v1/refunds"]))
	}
	if st, err := store.GetUnlimitedStatus(ctx, "acct_n", *now); err != nil || st.Active {
		t.Fatalf("status %+v %v", st, err)
	}
}

// A lock of one plan, without a ban, also refuses a first payment from a page
// that was opened before it.
func TestPlanLockRefusesEarlierPage(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()
	const acct = "acct_l"
	end := now.Add(30 * 24 * time.Hour)
	pay := func(evt, sub string) bool {
		t.Helper()
		if rec := postStripeEvent(t, svc, *now, evt, "invoice.paid", map[string]any{"id": "in_" + sub}); rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", evt, rec.Code, rec.Body)
		}
		grant, err := store.GetUnlimitedInvoiceGrant(ctx, "in_"+sub)
		if err != nil {
			t.Fatal(err)
		}
		return grant.Granted
	}
	open := func(sub string) {
		fake.addSub(sub, acct, "monthly", "active", 1, *now, end)
		fake.addInvoice("in_"+sub, sub, acct, "pi_"+sub, "subscription_create", "fp_l", billing.UnlimitedMonthlyCentsPerSeat, 1, *now, end)
	}
	open("sub_a")
	if !pay("evt_a", "sub_a") {
		t.Fatal("the first plan was refused")
	}
	if _, err := svc.LockPlanRenewal(ctx, acct, "unlimited", "terms", false); err != nil {
		t.Fatal(err)
	}
	if !pay("evt_a2", "sub_a") || len(fake.forms["POST /v1/refunds"]) != 0 || len(fake.deleted) != 0 {
		t.Fatal("a payment from before the lock was sent back")
	}
	fake.mu.Lock()
	fake.subs["sub_a"]["status"] = "canceled"
	fake.mu.Unlock()
	postStripeEvent(t, svc, *now, "evt_d", "customer.subscription.deleted", map[string]any{"id": "sub_a"})
	*now = end.Add(time.Hour)
	end = now.Add(30 * 24 * time.Hour)
	open("sub_b")
	if pay("evt_b", "sub_b") || len(fake.forms["POST /v1/refunds"]) != 1 || len(fake.deleted) != 1 {
		t.Fatalf("a locked plan was sold: refunds %d, ended %v", len(fake.forms["POST /v1/refunds"]), fake.deleted)
	}
	if st, err := store.GetUnlimitedStatus(ctx, acct, *now); err != nil || st.Active {
		t.Fatalf("status %+v %v", st, err)
	}
	if _, err := store.UnlockPlanRenewal(ctx, acct, "unlimited", "reviewed", *now); err != nil {
		t.Fatal(err)
	}
	open("sub_c")
	if !pay("evt_c", "sub_c") {
		t.Fatal("refused after the lock was cleared")
	}
}

// A ban does not lock an unfinished purchase: no plan ran, so no email says that
// one ended. It ends the purchase, and refunds a payment that still arrives.
func TestBanEndsUnfinishedPurchase(t *testing.T) {
	for _, mode := range []string{billing.RenewalLockModePeriodEnd, billing.RenewalLockModeNow} {
		t.Run(mode, func(t *testing.T) {
			svc, store, fake, now := newUnlimitedTestService(t)
			ctx := context.Background()
			end := now.Add(30 * 24 * time.Hour)
			fake.addSub("sub_i", "acct_i", "monthly", "incomplete", 1, *now, end)
			postStripeEvent(t, svc, *now, "evt_i", "customer.subscription.created", map[string]any{"id": "sub_i"})
			if _, err := svc.LockPlanRenewal(ctx, "acct_i", "unlimited", "terms", false); !errors.Is(err, ErrRenewalLockNoPlan) {
				t.Fatalf("lock: %v", err)
			}
			fake.failDelete = 1
			if changed, err := svc.BanSubscriptions(ctx, "acct_i", mode, "terms"); !changed || !errors.Is(err, ErrStripeUpstream) {
				t.Fatalf("stripe down: %v %v", changed, err)
			}
			if _, err := svc.BanSubscriptions(ctx, "acct_i", mode, "terms"); err != nil || len(fake.deleted) != 1 {
				t.Fatalf("repeat: %v, ended %v", err, fake.deleted)
			}
			fake.addInvoice("in_i", "sub_i", "acct_i", "pi_i", "subscription_create", "fp_i", billing.UnlimitedMonthlyCentsPerSeat, 1, *now, end)
			if rec := postStripeEvent(t, svc, *now, "evt_i2", "invoice.paid", map[string]any{"id": "in_i"}); rec.Code != http.StatusOK || len(fake.forms["POST /v1/refunds"]) != 1 {
				t.Fatalf("invoice.paid %d %s, refunds %d", rec.Code, rec.Body, len(fake.forms["POST /v1/refunds"]))
			}
			if locks, err := store.ActiveRenewalLocks(ctx); err != nil || len(locks) != 0 {
				t.Fatalf("locks %+v %v", locks, err)
			}
			if got, err := store.ListPlanNonRenewalNotices(ctx, 0, 100, now.Add(time.Hour)); err != nil || len(got) != 0 {
				t.Fatalf("notices %+v %v", got, err)
			}
		})
	}
}

// A ban that ends the plan at once is finished after a crash or a failed Stripe
// call, and a renewal charged in between is refunded.
func TestBanNowIsFinishedLater(t *testing.T) {
	ctx := context.Background()
	const acct = "acct_r"
	for name, half := range map[string]func(*testing.T, *Service, *billing.Store, *fakeUnlimitedStripe, time.Time){
		"crash before Stripe": func(t *testing.T, _ *Service, store *billing.Store, _ *fakeUnlimitedStripe, now time.Time) {
			if _, err := store.BanSubscriptions(ctx, acct, "terms", now, billing.PlanLock{Plan: "unlimited", Mode: billing.RenewalLockModeNow, StripeSubscriptionID: "sub_r"}); err != nil {
				t.Fatal(err)
			}
		},
		"invoice not voided": func(t *testing.T, svc *Service, _ *billing.Store, fake *fakeUnlimitedStripe, _ time.Time) {
			fake.invoices["in_r2"]["status"], fake.failVoid = "open", 1
			if _, err := svc.BanSubscriptions(ctx, acct, billing.RenewalLockModeNow, "terms"); !errors.Is(err, ErrStripeUpstream) {
				t.Fatalf("ban: %v", err)
			}
		},
	} {
		for _, paid := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				svc, store, fake, now, next := startPaidRenewal(t, billing.UnlimitedModeMonthly)
				half(t, svc, store, fake, *now)
				if left, err := store.UnfinishedPlanStops(ctx, 10, *now); err != nil || len(left) == 0 || left[0].Mode != billing.RenewalLockModeNow {
					t.Fatalf("unfinished %+v %v", left, err)
				}
				*now = now.Add(5 * time.Minute)
				if paid {
					fake.addInvoice("in_r2", "sub_r", acct, "pi_r2", "subscription_cycle", "fp_r", 2*billing.UnlimitedMonthlyCentsPerSeat, 2, now.Add(-5*time.Minute), next)
					if rec := postStripeEvent(t, svc, *now, "evt_r2", "invoice.paid", map[string]any{"id": "in_r2"}); rec.Code != http.StatusOK {
						t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
					}
				}
				svc.retryPlanStops(ctx, store)
				if left, err := store.UnfinishedPlanStops(ctx, 10, *now); err != nil || len(left) != 0 {
					t.Fatalf("after the retry %+v %v", left, err)
				}
				if st := unlimitedActive(t, store, acct, *now); st.Active || fake.subs["sub_r"]["status"] != "canceled" || fake.invoices["in_r2"]["status"] == "open" {
					t.Fatalf("not finished: %+v, %v, %v", st, fake.subs["sub_r"]["status"], fake.invoices["in_r2"]["status"])
				}
				if n := len(fake.forms["POST /v1/refunds"]); (n == 1) != paid {
					t.Fatalf("%d refunds", n)
				}
				if got, err := store.ListPlanNonRenewalNotices(ctx, 0, 100, *now); err != nil || len(got) != 1 || got[0].EndedAtUTC == "" {
					t.Fatalf("notices %+v %v", got, err)
				}
			})
		}
	}
}

// Seats, and a Pass renewal, that are paid while a ban is ending the plan buy
// nothing either.
func TestPaymentDuringBanNowIsRefused(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()
	const acct = "acct_s"
	cfg := enablePassForTest(store)
	end := now.Add(30 * 24 * time.Hour)
	fake.addSub("sub_s", acct, "monthly", "active", 2, *now, end)
	fake.addInvoice("in_s", "sub_s", acct, "pi_s", "subscription_create", "fp_s", billing.UnlimitedMonthlyCentsPerSeat, 1, *now, end)
	fake.addInvoice("in_s2", "sub_s", acct, "pi_s2", "subscription_update", "fp_s", billing.UnlimitedMonthlyCentsPerSeat, 2, *now, end)
	if rec := postStripeEvent(t, svc, *now, "evt_s", "invoice.paid", map[string]any{"id": "in_s"}); rec.Code != http.StatusOK {
		t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
	}
	renewal := billing.PassInvoiceInput{
		InvoiceID: "in_p", SubscriptionID: "sub_p", AccountID: acct, CustomerID: "cus_" + acct, Tier: billing.PassTierStandard,
		PaymentIntentID: "pi_p", AmountCents: cfg.Tiers.Pass.PriceCents, PeriodStartMs: now.UnixMilli(), PeriodEndMs: end.UnixMilli(),
		Card: billing.PassCardTelemetry{Fingerprint: "fp_p"},
	}
	if _, _, err := store.CheckAndMintPassInvoice(ctx, renewal, *now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BanSubscriptions(ctx, acct, "terms", *now, billing.PlanLock{Plan: "unlimited", Mode: billing.RenewalLockModeNow, StripeSubscriptionID: "sub_s"},
		billing.PlanLock{Plan: "pass", Mode: billing.RenewalLockModeNow, StripeSubscriptionID: "sub_p"}); err != nil {
		t.Fatal(err)
	}
	if rec := postStripeEvent(t, svc, *now, "evt_s2", "invoice.paid", map[string]any{"id": "in_s2"}); rec.Code != http.StatusOK || len(fake.forms["POST /v1/refunds"]) != 1 {
		t.Fatalf("seats: %d %s, refunds %d", rec.Code, rec.Body, len(fake.forms["POST /v1/refunds"]))
	}
	renewal.InvoiceID, renewal.PaymentIntentID = "in_p2", "pi_p2"
	if _, _, err := store.CheckAndMintPassInvoice(ctx, renewal, *now); !errors.Is(err, billing.ErrPlanNotRenewed) {
		t.Fatalf("pass renewal: %v", err)
	}
}

// Renewal is off, but Stripe still retries an unpaid renewal: the stop is not
// finished before the subscription has ended.
func TestUnpaidPlanWithRenewalOffIsEnded(t *testing.T) {
	svc, store, fake, now, _ := startPaidRenewal(t, billing.UnlimitedModeMonthly)
	ctx := context.Background()
	if _, err := store.BanSubscriptions(ctx, "acct_r", "terms", *now, billing.PlanLock{Plan: "unlimited", Mode: billing.RenewalLockModePeriodEnd, StripeSubscriptionID: "sub_r"}); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	fake.subs["sub_r"]["status"], fake.subs["sub_r"]["cancel_at_period_end"] = "past_due", true
	fake.mu.Unlock()
	if err := store.SetUnlimitedSubscriptionStatus(ctx, "sub_r", "past_due", true, 0, 0, 0, 2, *now); err != nil {
		t.Fatal(err)
	}
	svc.retryPlanStops(ctx, store)
	if fake.subs["sub_r"]["status"] != "canceled" {
		t.Fatal("Stripe still retries the payment")
	}
}

// stopAfterCheck stops the plan right after the first check of the call under
// test has passed.
type stopAfterCheck struct {
	*billing.Store
	stop       func()
	stopAtCard func() // runs in the card check instead, after Stripe was read
}

func (s *stopAfterCheck) CardPaymentsAllowed(ctx context.Context, accountID string) error {
	if stop := s.stopAtCard; stop != nil {
		s.stopAtCard = nil
		stop()
	}
	return s.Store.CardPaymentsAllowed(ctx, accountID)
}

func (s *stopAfterCheck) PlanRenewalAllowed(ctx context.Context, accountID, plan, subID string) error {
	err := s.Store.PlanRenewalAllowed(ctx, accountID, plan, subID)
	if stop := s.stop; stop != nil {
		s.stop = nil
		stop()
	}
	return err
}

// A ban or lock that lands between the check and the write still wins: a paid
// page grants nothing, renewal is not turned on, and no seat is added.
func TestStopDuringCall(t *testing.T) {
	ctx := context.Background()
	stops := map[string]func(*billing.Store, time.Time) (bool, error){
		"ban": func(s *billing.Store, now time.Time) (bool, error) {
			return s.BanSubscriptions(ctx, "acct_d", "terms", now)
		},
		"lock": func(s *billing.Store, now time.Time) (bool, error) {
			return s.LockPlanRenewal(ctx, "acct_d", "unlimited", billing.RenewalLockSourceOperator, billing.RenewalLockModePeriodEnd, "", "terms", now)
		},
	}
	for name, stop := range stops {
		t.Run(name, func(t *testing.T) {
			svc, store, fake, now := newUnlimitedTestService(t)
			end := now.Add(30 * 24 * time.Hour)
			raced := &stopAfterCheck{Store: store}
			svc.store = raced
			arm := func() {
				raced.stop = func() {
					if changed, err := stop(store, *now); err != nil || !changed {
						t.Errorf("stop %v %v", changed, err)
					}
				}
			}
			release := func() {
				t.Helper()
				_, err := store.UnbanSubscriptions(ctx, "acct_d", "reviewed", *now)
				_, lErr := store.UnlockPlanRenewal(ctx, "acct_d", "unlimited", "reviewed", *now)
				if err := errors.Join(err, lErr); err != nil {
					t.Fatal(err)
				}
			}
			pay := func(sub string) {
				t.Helper()
				fake.addSub(sub, "acct_d", "monthly", "active", 1, *now, end)
				fake.addInvoice("in_"+sub, sub, "acct_d", "pi_"+sub, "subscription_create", "fp_d", billing.UnlimitedMonthlyCentsPerSeat, 1, *now, end)
				if rec := postStripeEvent(t, svc, *now, "evt_"+sub, "invoice.paid", map[string]any{"id": "in_" + sub}); rec.Code != http.StatusOK {
					t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
				}
			}

			arm()
			pay("sub_1")
			if raced.stop != nil {
				t.Fatal("the payment was not checked")
			}
			if st := unlimitedActive(t, store, "acct_d", *now); st.Active || len(fake.forms["POST /v1/refunds"]) != 1 || len(fake.deleted) != 1 {
				t.Fatalf("a stopped account got a plan: %+v, refunds %d, ended %v", st, len(fake.forms["POST /v1/refunds"]), fake.deleted)
			}

			release()
			pay("sub_2")
			if err := svc.CancelUnlimited(ctx, "acct_d"); err != nil {
				t.Fatal(err)
			}
			writes := len(fake.forms["POST /v1/subscriptions/sub_2"])
			arm()
			if err := svc.ResumeUnlimited(ctx, "acct_d"); err == nil {
				t.Fatal("a stopped plan was resumed")
			} else if _, _, refused := billing.PlanRefusal(err); !refused {
				t.Fatal(err)
			}
			if n := len(fake.forms["POST /v1/subscriptions/sub_2"]); n != writes || fake.subs["sub_2"]["cancel_at_period_end"] != true {
				t.Fatalf("renewal was turned on: %d writes", n-writes)
			}

			release()
			arm()
			raced.stop, raced.stopAtCard = nil, raced.stop
			if _, err := svc.ChangeUnlimitedSeats(ctx, "acct_d", 2); err == nil {
				t.Fatal("a stopped plan got a seat")
			} else if _, _, refused := billing.PlanRefusal(err); !refused {
				t.Fatal(err)
			}
			if n := len(fake.forms["POST /v1/subscriptions/sub_2"]); raced.stopAtCard != nil || n != writes {
				t.Fatalf("seats were changed: %d writes", n-writes)
			}
		})
	}
}

// The renewal invoice of a stopped plan is not charged early while Stripe still
// shows the subscription renewing.
func TestStoppedPlanIsNotChargedEarly(t *testing.T) {
	ctx := context.Background()
	starts := map[string]func(*testing.T) (*Service, *billing.Store, *fakeUnlimitedStripe, *time.Time, string, string){
		"monthly renewal": func(t *testing.T) (*Service, *billing.Store, *fakeUnlimitedStripe, *time.Time, string, string) {
			svc, store, fake, now, _ := startPaidRenewal(t, billing.UnlimitedModeMonthly)
			return svc, store, fake, now, "acct_r", "in_r2"
		},
		"trial conversion": func(t *testing.T) (*Service, *billing.Store, *fakeUnlimitedStripe, *time.Time, string, string) {
			svc, store, fake, now, _ := startGrantedTrial(t)
			return svc, store, fake, now, "acct_t", "in_renew"
		},
	}
	for name, start := range starts {
		for _, ban := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				svc, store, fake, now, acct, invoice := start(t)
				var err error
				if ban {
					_, err = store.BanSubscriptions(ctx, acct, "terms", *now)
				} else {
					_, err = store.LockPlanRenewal(ctx, acct, "unlimited", billing.RenewalLockSourceOperator, billing.RenewalLockModePeriodEnd, "", "terms", *now)
				}
				if err != nil {
					t.Fatal(err)
				}
				created := func(evt string) (finalize, pay int) {
					t.Helper()
					if rec := postStripeEvent(t, svc, *now, evt, "invoice.created", map[string]any{"id": invoice}); rec.Code != http.StatusOK {
						t.Fatalf("invoice.created %d %s", rec.Code, rec.Body)
					}
					return fake.invoiceCalls()
				}
				if f, p := created("evt_c1"); f != 0 || p != 0 {
					t.Fatalf("ban %v: a stopped plan was charged early: finalize=%d pay=%d", ban, f, p)
				}
				if _, err := store.UnbanSubscriptions(ctx, acct, "reviewed", *now); err != nil {
					t.Fatal(err)
				}
				if _, err := store.UnlockPlanRenewal(ctx, acct, "unlimited", "reviewed", *now); err != nil {
					t.Fatal(err)
				}
				if f, p := created("evt_c2"); f != 1 || p != 1 {
					t.Fatalf("after the release: finalize=%d pay=%d", f, p)
				}
			})
		}
	}
}

// A retry pass started before an unban must not cancel or revoke the account's
// subscription after the ban has been lifted.
func TestStopPlanSkipsReleasedLock(t *testing.T) {
	svc, store, fake, now, _ := startPaidRenewal(t, billing.UnlimitedModeMonthly)
	ctx := context.Background()
	const acct = "acct_r"
	if _, err := store.BanSubscriptions(ctx, acct, "terms", *now, billing.PlanLock{Plan: "unlimited", Mode: billing.RenewalLockModeNow, StripeSubscriptionID: "sub_r"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UnbanSubscriptions(ctx, acct, "mistake", *now); err != nil {
		t.Fatal(err)
	}
	if err := svc.stopPlan(ctx, store, acct, "unlimited", billing.RenewalLockModeNow, "sub_r"); err != nil {
		t.Fatal(err)
	}
	if err := svc.stopPlan(ctx, store, acct, "unlimited", billing.RenewalLockModePeriodEnd, "sub_r"); err != nil {
		t.Fatal(err)
	}
	if fake.subs["sub_r"]["status"] != "active" || fake.subs["sub_r"]["cancel_at_period_end"] != false {
		t.Fatalf("released lock mutated stripe: %+v", fake.subs["sub_r"])
	}
	if st := unlimitedActive(t, store, acct, now.Add(-time.Minute)); !st.Active {
		t.Fatalf("released lock revoked period: %+v", st)
	}
}

// BanSubscriptions("now") fails before committing or canceling Stripe when
// unlimited_plan.revocation_enabled is false and Unlimited is running.
func TestBanNowRefusedWhenRevocationDisabled(t *testing.T) {
	svc, store, fake, now, _ := startPaidRenewal(t, billing.UnlimitedModeMonthly)
	ctx := context.Background()
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled, cfg.RevocationEnabled, cfg.TrialEnabled, cfg.AnnualEnabled, cfg.WalletEnabled = true, false, true, true, true
	store.SetUnlimitedPlanConfig(cfg)
	if changed, err := svc.BanSubscriptions(ctx, "acct_r", billing.RenewalLockModeNow, "terms"); changed || !errors.Is(err, billing.ErrUnlimitedRevocationDisabled) {
		t.Fatalf("expected ErrUnlimitedRevocationDisabled, got changed=%v err=%v", changed, err)
	}
	if fake.subs["sub_r"]["status"] != "active" {
		t.Fatalf("stripe canceled despite revocation disabled: %+v", fake.subs["sub_r"])
	}
	if st, err := store.RenewalLockStatusFor(ctx, "acct_r", *now); err != nil || st.SubscriptionsBanned || len(st.Locks) != 0 {
		t.Fatalf("ban/lock committed despite refusal: %+v %v", st, err)
	}
}

// LockPlanRenewal with ban=true still bans the account when the named plan is
// already locked and no longer running.
func TestLockPlanRenewalBanStillBansWhenPlanLocked(t *testing.T) {
	svc, store, _, now := newUnlimitedTestService(t)
	ctx := context.Background()
	const acct = "acct_b"
	if _, err := store.LockPlanRenewal(ctx, acct, "unlimited", billing.RenewalLockSourceOperator, billing.RenewalLockModePeriodEnd, "", "terms", *now); err != nil {
		t.Fatal(err)
	}
	if changed, err := svc.LockPlanRenewal(ctx, acct, "unlimited", "terms", true); err != nil || !changed {
		t.Fatalf("expected ban to be recorded: changed=%v err=%v", changed, err)
	}
	if st, err := store.RenewalLockStatusFor(ctx, acct, *now); err != nil || !st.SubscriptionsBanned {
		t.Fatalf("expected account banned: %+v %v", st, err)
	}
}

// stopPass refuses to act on a subscription belonging to a different account.
func TestStopPassRejectsAccountMismatch(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()
	enablePassForTest(store)
	end := now.Add(30 * 24 * time.Hour)
	fake.addSub("sub_p", "acct_other", "", "active", 1, *now, end)
	fake.mu.Lock()
	fake.subs["sub_p"]["metadata"] = map[string]any{"account_id": "acct_other", "malibu_product": "pass", "pass_tier": "pass"}
	fake.mu.Unlock()
	if err := svc.stopPass(ctx, "acct_victim", "sub_p", true, nil); err == nil {
		t.Fatal("expected account mismatch error")
	}
	if fake.subs["sub_p"]["status"] != "active" {
		t.Fatalf("other account subscription mutated: %+v", fake.subs["sub_p"])
	}
}

// A card is known only once it paid. A first payment with a banned card, on an
// account nothing else ties to the ban, is refunded and starts no plan.
func TestSubscriptionBanRefusesBannedCard(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()
	end := now.Add(30 * 24 * time.Hour)
	pay := func(acct, sub, fp string) {
		t.Helper()
		fake.addSub(sub, acct, "monthly", "active", 1, *now, end)
		fake.addInvoice("in_"+sub, sub, acct, "pi_"+sub, "subscription_create", fp, billing.UnlimitedMonthlyCentsPerSeat, 1, *now, end)
		if rec := postStripeEvent(t, svc, *now, "evt_"+sub, "invoice.paid", map[string]any{"id": "in_" + sub}); rec.Code != http.StatusOK {
			t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
		}
	}
	active := func(acct string) bool {
		t.Helper()
		st, err := store.GetUnlimitedStatus(ctx, acct, *now)
		if err != nil {
			t.Fatal(err)
		}
		return st.Active
	}
	pay("acct_x", "sub_x", "fp_x")
	pay("acct_friend", "sub_friend", "fp_friend")
	if _, err := svc.BanSubscriptions(ctx, "acct_x", billing.RenewalLockModePeriodEnd, "terms"); err != nil {
		t.Fatal(err)
	}
	pay("acct_off", "sub_off", "fp_x")
	if !active("acct_off") || len(fake.forms["POST /v1/refunds"]) != 0 {
		t.Fatal("a card was refused while matching is off")
	}
	if err := store.SetSubscriptionBanMatching(ctx, true, *now); err != nil {
		t.Fatal(err)
	}
	pay("acct_y", "sub_y", "fp_x")
	if active("acct_y") || len(fake.forms["POST /v1/refunds"]) != 1 || len(fake.deleted) != 1 {
		t.Fatalf("banned card: active %v refunds %d deleted %v", active("acct_y"), len(fake.forms["POST /v1/refunds"]), fake.deleted)
	}
	if _, err := svc.CreateUnlimitedCheckout(ctx, UnlimitedCheckoutRequest{AccountID: "acct_y", Mode: "monthly", Seats: 1, SuccessURL: "https://malibu.tech/ok", CancelURL: "https://malibu.tech/no"}); !errors.Is(err, billing.ErrSubscriptionsUnavailable) {
		t.Fatalf("the next checkout: %v", err)
	}

	// The same plan that ran before runs to the end of its period when its
	// account is matched (plan_lock_matches_test.go).
	if err := store.NoteSubscriptionCard(ctx, "acct_friend", "fp_x", *now); err != nil {
		t.Fatal(err)
	}
	if rec := postStripeEvent(t, svc, *now, "evt_f", "customer.subscription.updated", map[string]any{"id": "sub_friend"}); rec.Code != http.StatusOK {
		t.Fatalf("webhook %d %s", rec.Code, rec.Body)
	}
	if !active("acct_friend") || fake.subs["sub_friend"]["cancel_at_period_end"] != true {
		t.Fatal("a match ended a running plan, or left it renewing")
	}
	if _, err := svc.ChangeUnlimitedSeats(ctx, "acct_friend", 2); !errors.Is(err, billing.ErrSubscriptionsUnavailable) {
		t.Fatalf("seats: %v", err)
	}
}

// A match with a ban that stopped no such plan stops no renewal, so the renewal
// is charged at the period start.
func TestMatchedPlanIsChargedAtPeriodStart(t *testing.T) {
	svc, store, fake, now, _ := startPaidRenewal(t, billing.UnlimitedModeMonthly)
	ctx := context.Background()
	if err := store.SetSubscriptionBanMatching(ctx, true, *now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BanSubscriptions(ctx, "acct_x", "terms", *now); err != nil {
		t.Fatal(err)
	}
	for _, acct := range []string{"acct_x", "acct_r"} {
		if err := store.NoteSubscriptionCard(ctx, acct, "fp_x", *now); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.PlanRenewalAllowed(ctx, "acct_r", "unlimited", "sub_r"); !errors.Is(err, billing.ErrSubscriptionsUnavailable) {
		t.Fatalf("not matched: %v", err)
	}
	if rec := postStripeEvent(t, svc, *now, "evt_c", "invoice.created", map[string]any{"id": "in_r2"}); rec.Code != http.StatusOK {
		t.Fatalf("invoice.created %d %s", rec.Code, rec.Body)
	}
	if f, p := fake.invoiceCalls(); f != 1 || p != 1 {
		t.Fatalf("finalize=%d pay=%d want 1/1", f, p)
	}
}
