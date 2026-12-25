package prepaid

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

func TestResumeUnlimited(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()
	end := now.Add(30 * 24 * time.Hour)
	const path = "POST /v1/subscriptions/sub_m"

	if err := svc.ResumeUnlimited(ctx, "acct_m"); !errors.Is(err, ErrUnlimitedNoSubscription) {
		t.Fatalf("no subscription: %v", err)
	}
	fake.addSub("sub_m", "acct_m", "monthly", "active", 1, *now, end)
	fake.addInvoice("in_m1", "sub_m", "acct_m", "pi_m1", "subscription_create", "fp_m", billing.UnlimitedMonthlyCentsPerSeat, 1, *now, end)
	if rec := postStripeEvent(t, svc, *now, "evt_m1", "invoice.paid", map[string]any{"id": "in_m1"}); rec.Code != http.StatusOK {
		t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
	}

	// Already renewing: no Stripe write.
	if err := svc.ResumeUnlimited(ctx, "acct_m"); err != nil {
		t.Fatal(err)
	}
	if n := len(fake.forms[path]); n != 0 {
		t.Fatalf("no-op resume wrote to Stripe %d times", n)
	}

	cancel := func() {
		t.Helper()
		if err := svc.CancelUnlimited(ctx, "acct_m"); err != nil {
			t.Fatal(err)
		}
	}
	renewalOff := func(want bool) {
		t.Helper()
		if st, err := store.GetUnlimitedStatus(ctx, "acct_m", *now); err != nil || !st.Active || st.CancelAtPeriodEnd != want {
			t.Fatalf("cancel_at_period_end want %v: %+v %v", want, st, err)
		}
	}

	cancel()
	renewalOff(true)
	if err := svc.ResumeUnlimited(ctx, "acct_m"); err != nil {
		t.Fatal(err)
	}
	renewalOff(false)
	forms := fake.forms[path]
	if f := forms[len(forms)-1]; len(f) != 1 || f.Get("cancel_at_period_end") != "false" {
		t.Fatalf("resume form %v", f)
	}
	if finalized, paid := fake.invoiceCalls(); finalized != 0 || paid != 0 {
		t.Fatalf("resume charged now: finalize=%d pay=%d", finalized, paid)
	}

	// Cards off: resuming agrees to a charge, so it is refused and renewal
	// stays off.
	cancel()
	if _, err := store.BlockAccountCards(ctx, "acct_m", "crypto only", *now); err != nil {
		t.Fatal(err)
	}
	if err := svc.ResumeUnlimited(ctx, "acct_m"); !errors.Is(err, billing.ErrStripeCardsDisabled) {
		t.Fatalf("blocked account: %v", err)
	}
	renewalOff(true)
	if _, err := store.UnblockAccountCards(ctx, "acct_m", "ok", *now); err != nil {
		t.Fatal(err)
	}

	// An open dispute blocks the plan itself, so renewal stays off until it is
	// won.
	if _, err := store.BindStripeCustomer(ctx, "acct_m", "cus_acct_m", *now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreditStripeDeposit(ctx, billing.StripeDepositInput{
		EventID: "evt_topup", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_topup", AccountID: "acct_m",
		StripeCustomerID: "cus_acct_m", Source: "checkout", AmountCredits: 20_000_000,
	}, *now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_d1", "dp_1", "pi_topup", 20_000_000, *now); err != nil {
		t.Fatal(err)
	}
	if err := svc.ResumeUnlimited(ctx, "acct_m"); !errors.Is(err, billing.ErrStripeAccountFrozen) {
		t.Fatalf("disputed account: %v", err)
	}
	renewalOff(true)
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_d2", "dp_1", "won", *now); err != nil {
		t.Fatal(err)
	}

	// Stripe's state decides, not the ledger row.
	set := func(k string, v any) {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		fake.subs["sub_m"][k] = v
	}
	for _, status := range []string{"past_due", "unpaid", "paused", "canceled"} {
		set("status", status)
		if err := svc.ResumeUnlimited(ctx, "acct_m"); !errors.Is(err, ErrUnlimitedNotResumable) {
			t.Fatalf("%s: %v", status, err)
		}
	}
	set("status", "active")
	renewalOff(true)

	// A cancel date other than the period end was not set by the buyer:
	// refused before any Stripe write.
	writes := len(fake.forms[path])
	for _, flag := range []bool{true, false} {
		set("cancel_at_period_end", flag)
		set("cancel_at", end.Add(-time.Hour).Unix())
		if err := svc.ResumeUnlimited(ctx, "acct_m"); !errors.Is(err, ErrUnlimitedNotResumable) {
			t.Fatalf("fixed cancel date, flag %v: %v", flag, err)
		}
	}
	if n := len(fake.forms[path]); n != writes {
		t.Fatal("a refused resume wrote to Stripe")
	}
	set("cancel_at_period_end", true)
	set("cancel_at", end.Unix())

	// A refund that revokes the plan while Stripe is answering wins.
	fake.onRenewalChange = func() {
		if _, err := store.RevokeUnlimitedSubscriptionPayment(ctx, "evt_r", "charge.refunded", "pi_m1", "stripe_refund", *now); err != nil {
			t.Error(err)
		}
	}
	if err := svc.ResumeUnlimited(ctx, "acct_m"); !errors.Is(err, ErrUnlimitedNotResumable) {
		t.Fatalf("revoked meanwhile: %v", err)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if got := fake.subs["sub_m"]["status"]; got != "canceled" {
		t.Fatalf("Stripe status after a revoked resume = %v, want canceled", got)
	}
}

func TestResumeUnlimitedTrial(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()
	end := now.Add(24 * time.Hour)
	fake.addSub("sub_t", "acct_t", "trial", "trialing", 1, *now, end)
	fake.addInvoice("in_t", "sub_t", "acct_t", "pi_t", "trial", "fp_t", billing.UnlimitedTrialFeeCents, 1, *now, end)
	if rec := postStripeEvent(t, svc, *now, "evt_t", "invoice.paid", map[string]any{"id": "in_t"}); rec.Code != http.StatusOK {
		t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
	}
	if err := svc.CancelUnlimited(ctx, "acct_t"); err != nil {
		t.Fatal(err)
	}
	if err := svc.ResumeUnlimited(ctx, "acct_t"); err != nil {
		t.Fatal(err)
	}
	if st, err := store.GetUnlimitedStatus(ctx, "acct_t", *now); err != nil || !st.Active || st.CancelAtPeriodEnd || st.SubscriptionStatus != "trialing" {
		t.Fatalf("trial after resume: %+v %v", st, err)
	}
}

// Whatever fails after the Stripe write, an error never leaves renewal on.
func TestResumeUnlimitedFailureTurnsRenewalOffAgain(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		// arrange runs before the resume, onWrite after its Stripe write.
		arrange func(*fakeUnlimitedStripe)
		onWrite func(*testing.T, *sql.DB, *billing.Store, time.Time)
	}{
		{name: "stripe reply lost", arrange: func(f *fakeUnlimitedStripe) { f.loseRenewalReply = 1 }},
		{name: "ledger sync fails", onWrite: func(t *testing.T, db *sql.DB, _ *billing.Store, _ time.Time) {
			if _, err := db.Exec(`CREATE TRIGGER fail_sync BEFORE UPDATE ON unlimited_subscriptions BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
				t.Error(err)
			}
		}},
		{name: "revoked and ending it fails", arrange: func(f *fakeUnlimitedStripe) { f.failDelete = 1 }, onWrite: func(t *testing.T, _ *sql.DB, store *billing.Store, now time.Time) {
			if _, err := store.RevokeUnlimitedSubscriptionPayment(ctx, "evt_r", "charge.refunded", "pi_f", "stripe_refund", now); err != nil {
				t.Error(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, db := openTestBillingStoreDB(t)
			svc, fake, now := newUnlimitedTestServiceOn(t, store)
			end := now.Add(30 * 24 * time.Hour)
			fake.addSub("sub_f", "acct_f", "monthly", "active", 1, *now, end)
			fake.addInvoice("in_f", "sub_f", "acct_f", "pi_f", "subscription_create", "fp_f", billing.UnlimitedMonthlyCentsPerSeat, 1, *now, end)
			if rec := postStripeEvent(t, svc, *now, "evt_f", "invoice.paid", map[string]any{"id": "in_f"}); rec.Code != http.StatusOK {
				t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
			}
			if err := svc.CancelUnlimited(ctx, "acct_f"); err != nil {
				t.Fatal(err)
			}
			if tc.arrange != nil {
				tc.arrange(fake)
			}
			first := true
			fake.onRenewalChange = func() {
				if first && tc.onWrite != nil {
					tc.onWrite(t, db, store, *now)
				}
				first = false
			}
			if err := svc.ResumeUnlimited(ctx, "acct_f"); err == nil {
				t.Fatal("resume reported success")
			}
			fake.mu.Lock()
			off := fake.subs["sub_f"]["cancel_at_period_end"]
			fake.mu.Unlock()
			if off != true {
				t.Fatalf("Stripe cancel_at_period_end = %v after a failed resume, want true", off)
			}
			var ledgerOff bool
			if err := db.QueryRow(`SELECT cancel_at_period_end FROM unlimited_subscriptions WHERE stripe_subscription_id='sub_f'`).Scan(&ledgerOff); err != nil || !ledgerOff {
				t.Fatalf("ledger cancel_at_period_end = %v, %v", ledgerOff, err)
			}
		})
	}
}

// Concurrent clicks end with the ledger matching Stripe.
func TestUnlimitedRenewalChangesAreSerialized(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()
	end := now.Add(30 * 24 * time.Hour)
	fake.addSub("sub_c", "acct_c", "monthly", "active", 1, *now, end)
	fake.addInvoice("in_c", "sub_c", "acct_c", "pi_c", "subscription_create", "fp_c", billing.UnlimitedMonthlyCentsPerSeat, 1, *now, end)
	if rec := postStripeEvent(t, svc, *now, "evt_c", "invoice.paid", map[string]any{"id": "in_c"}); rec.Code != http.StatusOK {
		t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
	}
	for i := 0; i < 10; i++ {
		var wg sync.WaitGroup
		for _, change := range []func(context.Context, string) error{svc.CancelUnlimited, svc.ResumeUnlimited, svc.CancelUnlimited, svc.ResumeUnlimited} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := change(ctx, "acct_c"); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		fake.mu.Lock()
		want := fake.subs["sub_c"]["cancel_at_period_end"]
		fake.mu.Unlock()
		if st, err := store.GetUnlimitedStatus(ctx, "acct_c", *now); err != nil || st.CancelAtPeriodEnd != want {
			t.Fatalf("round %d: ledger %v, Stripe %v, err %v", i, st.CancelAtPeriodEnd, want, err)
		}
	}
}
