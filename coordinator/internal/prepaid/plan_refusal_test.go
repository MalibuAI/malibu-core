package prepaid

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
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

// A stopped plan that Stripe ends at the end of its period did not end early:
// the time renewal was turned off, after the lock, is not the time it ended.
func TestPlanThatRanOutIsNotReportedEnded(t *testing.T) {
	store, db := openTestBillingStoreDB(t)
	svc, fake, now := newUnlimitedTestServiceOn(t, store)
	ctx := context.Background()
	const acct = "acct_e"
	cfg := enablePassForTest(store)
	start, end := *now, now.Add(30*24*time.Hour)
	fake.addSub("sub_u", acct, "monthly", "active", 1, start, end)
	fake.addInvoice("in_u", "sub_u", acct, "pi_u", "subscription_create", "fp_u", billing.UnlimitedMonthlyCentsPerSeat, 1, start, end)
	if rec := postStripeEvent(t, svc, *now, "evt_u", "invoice.paid", map[string]any{"id": "in_u"}); rec.Code != http.StatusOK {
		t.Fatalf("invoice.paid %d %s", rec.Code, rec.Body)
	}
	fake.addSub("sub_p", acct, "", "active", 1, start, end)
	fake.mu.Lock()
	fake.subs["sub_p"]["metadata"] = map[string]any{"account_id": acct, malibuProductMetadataKey: stripePassProduct, "pass_tier": "pass"}
	fake.mu.Unlock()
	if _, _, err := store.CheckAndMintPassInvoice(ctx, billing.PassInvoiceInput{
		InvoiceID: "in_p", SubscriptionID: "sub_p", AccountID: acct, CustomerID: "cus_" + acct, Tier: billing.PassTierStandard,
		PaymentIntentID: "pi_p", AmountCents: cfg.Tiers.Pass.PriceCents, PeriodStartMs: start.UnixMilli(), PeriodEndMs: end.UnixMilli(),
		Card: billing.PassCardTelemetry{Fingerprint: "fp_p"},
	}, *now); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.BanSubscriptions(ctx, acct, billing.RenewalLockModePeriodEnd, "terms"); err != nil {
		t.Fatal(err)
	}
	asked := now.Add(time.Minute)
	list := func(want int) {
		t.Helper()
		if got, err := store.ListPlanNonRenewalNotices(ctx, 0, 100, *now); err != nil || len(got) != want {
			t.Fatalf("notices %+v %v, want %d", got, err, want)
		}
	}
	list(2)
	*now = end.Add(time.Minute)
	for _, sub := range []string{"sub_u", "sub_p"} {
		fake.mu.Lock()
		s := fake.subs[sub]
		s["status"], s["cancel_at_period_end"], s["canceled_at"], s["ended_at"] = "canceled", true, asked.Unix(), end.Unix()
		fake.mu.Unlock()
		if rec := postStripeEvent(t, svc, *now, "evt_end_"+sub, "customer.subscription.deleted", map[string]any{"id": sub, "metadata": s["metadata"]}); rec.Code != http.StatusOK {
			t.Fatalf("%s ended: %d %s", sub, rec.Code, rec.Body)
		}
	}
	for _, table := range []string{"unlimited_subscriptions", "pass_subscriptions"} {
		var status string
		var ended int64
		if err := db.QueryRow(`SELECT status, canceled_at_ms FROM `+table).Scan(&status, &ended); err != nil || status != "canceled" || ended != end.UnixMilli() {
			t.Fatalf("%s: %s, ended %d, want %d, %v", table, status, ended, end.UnixMilli(), err)
		}
	}
	list(0)
}

// A lock closes the open pages of its plan only, a ban those of every plan, and
// neither touches a top-up.
func TestCloseSubscriptionCheckouts(t *testing.T) {
	for plan, want := range map[string]string{"unlimited": "cs_u", "pass": "cs_p", "": "cs_u,cs_p"} {
		var expired []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if id, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/v1/checkout/sessions/"), "/expire"); ok {
				expired = append(expired, id)
				_, _ = w.Write([]byte(`{"id":"` + id + `","status":"expired"}`))
				return
			}
			_, _ = w.Write([]byte(`{"object":"list","data":[
				{"id":"cs_u","status":"open","metadata":{"account_id":"acct_c","malibu_product":"` + stripeUnlimitedProduct + `"}},
				{"id":"cs_p","status":"open","metadata":{"account_id":"acct_c","malibu_product":"` + stripePassProduct + `"}},
				{"id":"cs_top","status":"open","metadata":{"account_id":"acct_c"}}]}`))
		}))
		svc, store, _, now := newUnlimitedTestService(t)
		svc.stripeClient = newStripeAPIClient(srv.URL, "sk_test_123456")
		if _, err := store.BindStripeCustomer(context.Background(), "acct_c", "cus_c", *now); err != nil {
			t.Fatal(err)
		}
		svc.closeRefusedCheckouts(context.Background(), "acct_c", plan)
		srv.Close()
		if got := strings.Join(expired, ","); got != want {
			t.Fatalf("plan %q closed %q, want %q", plan, got, want)
		}
	}
}

// When the list of unfinished stops cannot be read, the next tick reads it.
func TestPlanStopRetryAfterFailedLookup(t *testing.T) {
	store, db := openTestBillingStoreDB(t)
	svc, _, _ := newUnlimitedTestServiceOn(t, store)
	run := func() time.Time {
		svc.startPlanStopRetry(context.Background())
		svc.background.Wait()
		return svc.planStopsRetryAt
	}
	if run().IsZero() {
		t.Fatal("a finished pass must wait before the next one")
	}
	svc.planStopsRetryAt = time.Time{}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if at := run(); !at.IsZero() {
		t.Fatalf("next pass at %s, want the next tick", at)
	}
}

// A Pass whose paid period is over while Stripe retries the renewal payment is
// ended by the call itself, not by a later pass.
func TestStopEndsUnpaidPassAfterItsPeriod(t *testing.T) {
	stops := map[string]func(svc *Service, acct string) (bool, error){
		"lock": func(svc *Service, acct string) (bool, error) {
			return svc.LockPlanRenewal(context.Background(), acct, "pass", "terms", false)
		},
		"ban at period end": func(svc *Service, acct string) (bool, error) {
			return svc.BanSubscriptions(context.Background(), acct, billing.RenewalLockModePeriodEnd, "terms")
		},
		"ban now": func(svc *Service, acct string) (bool, error) {
			return svc.BanSubscriptions(context.Background(), acct, billing.RenewalLockModeNow, "terms")
		},
	}
	for name, stop := range stops {
		for _, status := range []string{"past_due", "active"} { // active: the renewal is not charged yet
			t.Run(name+", "+status, func(t *testing.T) {
				svc, store, fake, now := newUnlimitedTestService(t)
				cfg := enablePassForTest(store)
				ctx := context.Background()
				const acct = "acct_p"
				start, end := *now, now.Add(30*24*time.Hour)
				if _, _, err := store.CheckAndMintPassInvoice(ctx, billing.PassInvoiceInput{
					InvoiceID: "in_p", SubscriptionID: "sub_p", AccountID: acct, CustomerID: "cus_" + acct, Tier: billing.PassTierStandard,
					PaymentIntentID: "pi_p", AmountCents: cfg.Tiers.Pass.PriceCents, PeriodStartMs: start.UnixMilli(), PeriodEndMs: end.UnixMilli(),
					Card: billing.PassCardTelemetry{Fingerprint: "fp_p"},
				}, *now); err != nil {
					t.Fatal(err)
				}
				// Stripe moves to the next period before it is paid.
				next := end.Add(30 * 24 * time.Hour)
				fake.addSub("sub_p", acct, "", status, 1, end, next)
				fake.addDraftRenewal("in_p2", "sub_p", acct, cfg.Tiers.Pass.PriceCents, end, next)
				fake.mu.Lock()
				fake.subs["sub_p"]["latest_invoice"] = "in_p2"
				fake.subs["sub_p"]["metadata"] = map[string]any{"account_id": acct, "malibu_product": "pass", "pass_tier": "pass"}
				fake.mu.Unlock()
				*now = end.Add(24 * time.Hour)
				postStripeEvent(t, svc, *now, "evt_pd", "customer.subscription.updated", map[string]any{"id": "sub_p"})

				if changed, err := stop(svc, acct); err != nil || !changed {
					t.Fatalf("stop %v %v", changed, err)
				}
				if fake.subs["sub_p"]["status"] != "canceled" {
					t.Fatalf("Stripe can still charge: %v", fake.subs["sub_p"]["status"])
				}
				if left, err := store.UnfinishedPlanStops(ctx, 10, *now); err != nil || len(left) != 0 {
					t.Fatalf("unfinished %+v %v", left, err)
				}
				got, err := store.ListPlanNonRenewalNotices(ctx, 0, 100, *now)
				if err != nil || (len(got) == 1) != (name != "lock" || status == "past_due") || (len(got) == 1 && got[0].EndedAtUTC != now.Format(time.RFC3339)) {
					t.Fatalf("notices %+v %v", got, err)
				}
			})
		}
	}
}
