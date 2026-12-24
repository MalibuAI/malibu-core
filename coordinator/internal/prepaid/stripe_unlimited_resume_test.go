package prepaid

import (
	"context"
	"errors"
	"net/http"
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

	// A fixed cancel date survives the update: never report success.
	set("cancel_at", end.Add(-time.Hour).Unix())
	if err := svc.ResumeUnlimited(ctx, "acct_m"); !errors.Is(err, ErrUnlimitedNotResumable) {
		t.Fatalf("fixed cancel date: %v", err)
	}
}
