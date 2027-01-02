package prepaid

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
)

// A second nonstop run turns renewal off in Stripe, and the undo turns it on
// again, also when Stripe fails at first.
func TestPassNonstopNonRenewalAndUndo(t *testing.T) {
	svc, store, fake, now := newUnlimitedTestService(t)
	ctx := context.Background()
	cfg := enablePassForTest(store)
	day0 := now.UTC().Truncate(24 * time.Hour)
	cfg.AbusePacing.Enabled = true
	cfg.AbusePacing.Nonstop = config.PassNonstopConfig{
		Mode: config.PassNonstopEnforce, MinRequestsPerHour: 1, MinActiveHours: 1, ConsecutiveDays: 1,
		MinUnitsPerDay: config.PassUnitsByTier{Pass: 1, PassPlus: 1}, ReleaseDays: 1, RepeatWindowDays: 20,
		NonRenewal: config.PassNonstopNonRenewalConfig{
			Mode: config.PassNonstopEnforce, TermsFrom: day0.Format(time.RFC3339), EarlierPassesFrom: day0.Format(time.RFC3339),
		},
	}
	store.SetPassPlanConfig(cfg)
	end := day0.AddDate(0, 0, 40)
	if _, _, err := store.CheckAndMintPassInvoice(ctx, billing.PassInvoiceInput{
		InvoiceID: "in_ns", SubscriptionID: "sub_ns", AccountID: "acct_ns", CustomerID: "cus_ns", Tier: billing.PassTierStandard,
		PaymentIntentID: "pi_ns", AmountCents: cfg.Tiers.Pass.PriceCents, PeriodStartMs: day0.UnixMilli(), PeriodEndMs: end.UnixMilli(),
		Card: billing.PassCardTelemetry{Fingerprint: "fp_ns"},
	}, day0); err != nil {
		t.Fatal(err)
	}
	fake.addSub("sub_ns", "acct_ns", "", "active", 1, day0, end)
	fake.mu.Lock()
	fake.subs["sub_ns"]["metadata"] = map[string]any{"account_id": "acct_ns", "malibu_product": "pass", "pass_tier": "pass"}
	fake.mu.Unlock()

	use := func(day int) {
		t.Helper()
		at := day0.AddDate(0, 0, day).Add(time.Hour)
		hold, err := store.AdmitRoutedHold(ctx, billing.RoutedHoldAdmission{
			AccountID: "acct_ns", RequestID: fmt.Sprintf("req_%d", day), Model: cfg.Model, NormalizedModel: cfg.Model, Funding: billing.RoutedFundingAuto,
			MaxPromptTokens: 10, MaxOutputTokens: 10, PromptRatePerMtok: 1000, CompletionRateMtok: 1000, GlobalMultiplierPPM: 1_000_000, Now: at,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.CloseRoutedHold(ctx, billing.RoutedCloseInput{HoldID: hold.HoldID, PromptTokens: 5, CompletionTokens: 5, SettleReason: "ok", Now: at}); err != nil {
			t.Fatal(err)
		}
	}
	closeDay := func(day int) {
		t.Helper()
		*now = day0.AddDate(0, 0, day+1).Add(time.Hour)
		if _, err := store.RunPassNonstop(ctx, *now); err != nil {
			t.Fatal(err)
		}
	}
	use(0)
	closeDay(0)
	notices, err := store.ListPassNonstopNotices(ctx, 0, 10, *now)
	if err != nil || len(notices) != 1 {
		t.Fatalf("notices %+v %v", notices, err)
	}
	if err := store.RecordPassNonstopWarning(ctx, notices[0].ID, *now); err != nil {
		t.Fatal(err)
	}
	closeDay(1) // calm: released
	use(2)
	closeDay(2)
	if fake.subs["sub_ns"]["cancel_at_period_end"] == true {
		t.Fatal("the rule itself must not call Stripe")
	}
	stopPass(svc)
	if fake.subs["sub_ns"]["cancel_at_period_end"] != true {
		t.Fatal("renewal is still on")
	}

	until := now.AddDate(0, 0, 30)
	realClient := svc.stripeClient
	dead := *realClient
	dead.baseURL = "http://127.0.0.1:1"
	svc.stripeClient = &dead
	if changed, err := svc.UndoPassNonstopNonRenewal(ctx, "acct_ns", until, "believable"); !changed || !errors.Is(err, ErrStripeUpstream) {
		t.Fatalf("stripe down: %v %v", changed, err)
	}
	svc.stripeClient = realClient
	if c, err := store.PassNonstopNonRenewals(ctx, "acct_ns"); err != nil || len(c) != 1 || !c[0].RestorePending || c[0].Active {
		t.Fatalf("case %+v %v", c, err)
	}
	if changed, err := svc.UndoPassNonstopNonRenewal(ctx, "acct_ns", until, "believable"); changed || err != nil {
		t.Fatalf("repeat: %v %v", changed, err)
	}
	if fake.subs["sub_ns"]["cancel_at_period_end"] != false {
		t.Fatal("renewal is not back on")
	}
	stopPass(svc)
	if fake.subs["sub_ns"]["cancel_at_period_end"] != false {
		t.Fatal("the retry stopped an undone Pass again")
	}
	// The customer turns renewal off; another undo must not turn it on.
	if err := svc.CancelPass(ctx, "acct_ns"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UndoPassNonstopNonRenewal(ctx, "acct_ns", until, "believable"); err != nil || fake.subs["sub_ns"]["cancel_at_period_end"] != true {
		t.Fatalf("the customer's own choice was overridden: %v", err)
	}
}

// An account that may not be charged, or a Pass that Stripe would not renew in
// the usual way, keeps its renewal off.
func TestResumePassRefusals(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *billing.Store, map[string]any, time.Time)
		want  error // nil: renewal is turned on
	}{
		{"running", func(*testing.T, *billing.Store, map[string]any, time.Time) {}, nil},
		{"frozen", func(t *testing.T, s *billing.Store, _ map[string]any, now time.Time) {
			if _, err := s.FreezeAccount(ctx, "acct_r", "fraud", now); err != nil {
				t.Fatal(err)
			}
		}, billing.ErrStripeAccountFrozen},
		{"cards blocked", func(t *testing.T, s *billing.Store, _ map[string]any, now time.Time) {
			if _, err := s.BlockAccountCards(ctx, "acct_r", "fraud", now); err != nil {
				t.Fatal(err)
			}
		}, billing.ErrStripeCardsDisabled},
		{"past due", func(_ *testing.T, _ *billing.Store, sub map[string]any, _ time.Time) { sub["status"] = "past_due" }, ErrPassNotResumable},
		{"own end date", func(_ *testing.T, _ *billing.Store, sub map[string]any, now time.Time) {
			sub["cancel_at"] = now.AddDate(0, 0, 3).Unix()
		}, ErrPassNotResumable},
		{"refused by staff", func(t *testing.T, s *billing.Store, _ map[string]any, now time.Time) {
			if _, err := s.RefusePlan(ctx, "acct_r", "pass", "staff", now); err != nil {
				t.Fatal(err)
			}
		}, billing.ErrPlanNotRenewed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, store, fake, now := newUnlimitedTestService(t)
			cfg := enablePassForTest(store)
			end := now.AddDate(0, 0, 20)
			if _, _, err := store.CheckAndMintPassInvoice(ctx, billing.PassInvoiceInput{
				InvoiceID: "in_r", SubscriptionID: "sub_r", AccountID: "acct_r", CustomerID: "cus_r", Tier: billing.PassTierStandard,
				PaymentIntentID: "pi_r", AmountCents: cfg.Tiers.Pass.PriceCents, PeriodStartMs: now.UnixMilli(), PeriodEndMs: end.UnixMilli(),
				Card: billing.PassCardTelemetry{Fingerprint: "fp_r"},
			}, *now); err != nil {
				t.Fatal(err)
			}
			fake.addSub("sub_r", "acct_r", "", "active", 1, *now, end)
			sub := fake.subs["sub_r"]
			sub["metadata"] = map[string]any{"account_id": "acct_r", "malibu_product": "pass", "pass_tier": "pass"}
			sub["cancel_at_period_end"] = true
			tc.setup(t, store, sub, *now)
			err := svc.resumePass(ctx, "acct_r", "sub_r")
			if !errors.Is(err, tc.want) || (tc.want == nil) != (err == nil) {
				t.Fatalf("error %v, want %v", err, tc.want)
			}
			if on := fake.subs["sub_r"]["cancel_at_period_end"] == false; on != (tc.want == nil) {
				t.Fatalf("renewal on %v", on)
			}
		})
	}
}

// A cancel by the customer and an undo by staff wait for each other.
func TestCancelPassWaitsForAnUndo(t *testing.T) {
	svc, store, _, _ := newUnlimitedTestService(t)
	enablePassForTest(store)
	unlock := svc.lockPassStop("acct_w")
	done := make(chan error, 1)
	go func() { done <- svc.CancelPass(context.Background(), "acct_w") }()
	select {
	case err := <-done:
		t.Fatalf("did not wait: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	unlock()
	if err := <-done; !errors.Is(err, ErrPassNoSubscription) {
		t.Fatal(err)
	}
}

// A renewal is charged about an hour after its period began. A cancel within
// that hour stays in the ledger when the payment is booked, so that a later undo
// of a non-renewal knows about it. A cancel of an earlier period does not.
func TestCancelBeforeTheRenewalIsBookedStays(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name         string
		cancelBefore bool // in the old period, and taken back at Stripe
		want         bool
	}{
		{"after the period began", false, true},
		{"in the period before", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, store, fake, now := newUnlimitedTestService(t)
			cfg := enablePassForTest(store)
			start, renewal := *now, now.AddDate(0, 1, 0)
			book := func(invoice string, from, at time.Time) {
				t.Helper()
				if granted, _, err := store.CheckAndMintPassInvoice(ctx, billing.PassInvoiceInput{
					InvoiceID: invoice, SubscriptionID: "sub_c", AccountID: "acct_c", CustomerID: "cus_c", Tier: billing.PassTierStandard,
					PaymentIntentID: "pi_" + invoice, AmountCents: cfg.Tiers.Pass.PriceCents, PeriodStartMs: from.UnixMilli(), PeriodEndMs: from.AddDate(0, 1, 0).UnixMilli(),
					Card: billing.PassCardTelemetry{Fingerprint: "fp_c"},
				}, at); err != nil || !granted {
					t.Fatalf("%s: %v %v", invoice, granted, err)
				}
			}
			book("in_1", start, start)
			from := renewal
			if tc.cancelBefore {
				from = start
			}
			fake.addSub("sub_c", "acct_c", "", "active", 1, from, from.AddDate(0, 1, 0))
			fake.mu.Lock()
			fake.subs["sub_c"]["metadata"] = map[string]any{"account_id": "acct_c", "malibu_product": "pass", "pass_tier": "pass"}
			fake.mu.Unlock()
			*now = from.Add(10 * time.Minute)
			// Stripe reports the new period before it charges it.
			if _, err := store.SetPassSubscriptionStatus(ctx, "sub_c", "active", false, from.UnixMilli(), from.AddDate(0, 1, 0).UnixMilli(), 0, *now); err != nil {
				t.Fatal(err)
			}
			if err := svc.CancelPass(ctx, "acct_c"); err != nil {
				t.Fatal(err)
			}
			*now = renewal.Add(time.Hour)
			book("in_2", renewal, *now)
			sub, found, err := store.GetPassSubscriptionByID(ctx, "sub_c")
			if err != nil || !found || sub.Status != "active" || sub.CurrentPeriodStartMs != renewal.UnixMilli() || sub.CancelAtPeriodEnd != tc.want {
				t.Fatalf("subscription %+v %v %v, want cancelled %v", sub, found, err, tc.want)
			}
		})
	}
}
