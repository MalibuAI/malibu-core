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

// A stopped plan can be neither resumed, extended nor bought, and each refusal
// comes before any Stripe write.
func TestPlanRefusalOnCardSubscription(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		stop func(*billing.Store, string, time.Time) (bool, error)
		want error
	}{
		{"ban", func(s *billing.Store, acct string, now time.Time) (bool, error) {
			return s.BanSubscriptions(ctx, acct, "terms", now)
		}, billing.ErrSubscriptionsUnavailable},
		{"plan lock", func(s *billing.Store, acct string, now time.Time) (bool, error) {
			return s.LockPlanRenewal(ctx, acct, "unlimited", billing.RenewalLockSourceOperator, billing.RenewalLockModePeriodEnd, "", "terms", now)
		}, billing.ErrPlanNotRenewed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, store, fake, now := newUnlimitedTestService(t)
			end := now.Add(30 * 24 * time.Hour)
			fake.addSub("sub_s", "acct_s", "monthly", "active", 2, *now, end)
			fake.addInvoice("in_s", "sub_s", "acct_s", "pi_s", "subscription_create", "fp_s", 2*billing.UnlimitedMonthlyCentsPerSeat, 2, *now, end)
			if rec := postStripeEvent(t, svc, *now, "evt_s", "invoice.paid", map[string]any{"id": "in_s"}); rec.Code != http.StatusOK {
				t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
			}
			if err := svc.CancelUnlimited(ctx, "acct_s"); err != nil {
				t.Fatal(err)
			}
			for _, acct := range []string{"acct_s", "acct_new"} {
				if changed, err := tc.stop(store, acct, *now); err != nil || !changed {
					t.Fatalf("stop %s: %v %v", acct, changed, err)
				}
			}
			posts := func() int {
				fake.mu.Lock()
				defer fake.mu.Unlock()
				n := 0
				for path, forms := range fake.forms {
					if len(path) > 5 && path[:5] == "POST " {
						n += len(forms)
					}
				}
				return n
			}
			before := posts()
			if err := svc.ResumeUnlimited(ctx, "acct_s"); !errors.Is(err, tc.want) {
				t.Fatalf("resume: %v", err)
			}
			if _, err := svc.ChangeUnlimitedSeats(ctx, "acct_s", 3); !errors.Is(err, tc.want) {
				t.Fatalf("more seats: %v", err)
			}
			for _, mode := range []string{"monthly", "trial"} {
				if _, err := store.UnlimitedCheckoutPrecheck(ctx, "acct_new", mode, 1, *now); !errors.Is(err, tc.want) {
					t.Fatalf("%s precheck: %v", mode, err)
				}
				if _, err := svc.CreateUnlimitedCheckout(ctx, UnlimitedCheckoutRequest{AccountID: "acct_new", Mode: mode, Seats: 1, SuccessURL: "https://malibu.tech/ok", CancelURL: "https://malibu.tech/no"}); !errors.Is(err, tc.want) {
					t.Fatalf("%s checkout: %v", mode, err)
				}
			}
			if n := posts(); n != before {
				t.Fatalf("refusals wrote to Stripe %d times", n-before)
			}
		})
	}
}

// A Pass payment sent back because of a ban or lock is no rejection of the
// buyer's card: it must not add up to the checkout pause.
func TestPassPlanRefusalIsNoStrike(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()
	cfg := config.DefaultPassPlanConfig()
	cfg.SalesEnabled, cfg.RevocationEnabled = true, true
	cfg.Tiers.Pass.StripePriceID = "price_pass"
	store.SetPassPlanConfig(cfg)
	const acct = "acct_p"
	end := now.Add(30 * 24 * time.Hour)
	pay := func(sub, funding string) {
		t.Helper()
		fake.addSub(sub, acct, "", "active", 1, *now, end)
		fingerprint := "fp_" + sub
		fake.addInvoice("in_"+sub, sub, acct, "pi_"+sub, "subscription_create", fingerprint, cfg.Tiers.Pass.PriceCents, 1, *now, end)
		fake.mu.Lock()
		fake.invoices["in_"+sub]["charge"].(map[string]any)["payment_method_details"] = map[string]any{"card": map[string]any{"fingerprint": fingerprint, "funding": funding, "iin": "424242"}}
		fake.subs[sub]["metadata"] = map[string]any{"account_id": acct, "malibu_product": "pass", "pass_tier": "pass"}
		fake.mu.Unlock()
		for range 2 {
			if res := svc.handlePassInvoicePaid(ctx, "evt_"+sub, "in_"+sub); res.status != 0 {
				t.Fatalf("%s: %+v", sub, res)
			}
		}
		if fake.subs[sub]["status"] != "canceled" {
			t.Fatalf("%s still runs", sub)
		}
	}
	paused := func() bool {
		t.Helper()
		p, err := store.IsPassCheckoutPaused(ctx, acct, *now)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if _, err := store.BanSubscriptions(ctx, acct, "terms", *now); err != nil {
		t.Fatal(err)
	}
	pay("sub_1", "credit")
	pay("sub_2", "credit")
	if _, err := store.UnbanSubscriptions(ctx, acct, "reviewed", *now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LockPlanRenewal(ctx, acct, "pass", billing.RenewalLockSourceOperator, billing.RenewalLockModePeriodEnd, "", "terms", *now); err != nil {
		t.Fatal(err)
	}
	pay("sub_3", "credit")
	pay("sub_4", "credit")
	if n := len(fake.forms["POST /v1/refunds"]); n < 4 {
		t.Fatalf("%d refunds, want one per payment", n)
	}
	if paused() {
		t.Fatal("refused payments paused the Pass checkout")
	}
	if _, err := store.UnlockPlanRenewal(ctx, acct, "pass", "reviewed", *now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PassCheckoutPrecheck(ctx, acct, "pass", "", *now); err != nil {
		t.Fatalf("after the release: %v", err)
	}
	// Nor is it the buyer's fault that others paid for the last seats first.
	seats := cfg.Tiers.Pass.MaxActiveSubscribers
	cfg.Tiers.Pass.MaxActiveSubscribers = 0
	store.SetPassPlanConfig(cfg)
	before := len(fake.forms["POST /v1/refunds"])
	pay("sub_sold1", "credit")
	pay("sub_sold2", "credit")
	if n := len(fake.forms["POST /v1/refunds"]); n < before+2 {
		t.Fatalf("%d refunds for two sold-out payments", n-before)
	}
	if paused() {
		t.Fatal("sold-out payments paused the Pass checkout")
	}
	cfg.Tiers.Pass.MaxActiveSubscribers = seats
	store.SetPassPlanConfig(cfg)
	// A payment with a card that Pass does not take still counts.
	pay("sub_5", "prepaid")
	pay("sub_6", "prepaid")
	if !paused() {
		t.Fatal("rejected cards no longer pause the Pass checkout")
	}
}

// The ledger keeps the time a subscription ended, not the time its cancel at
// period end was asked for.
func TestCanceledAtMs(t *testing.T) {
	for _, tc := range []struct{ canceled, ended, want int64 }{{0, 0, 0}, {5, 0, 5000}, {5, 9, 9000}} {
		if got := (stripeSubscription{CanceledAt: tc.canceled, EndedAt: tc.ended}).canceledAtMs(); got != tc.want {
			t.Fatalf("%+v: %d", tc, got)
		}
	}
}
