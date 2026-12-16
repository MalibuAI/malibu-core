package billing

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

const unlimitedTestModel = "deepseek/deepseek-v4.1-flash"

func admitUnlimitedTest(t *testing.T, store *Store, accountID, requestID, model string, now time.Time) (RoutedHold, error) {
	t.Helper()
	return store.AdmitRoutedHold(context.Background(), RoutedHoldAdmission{
		AccountID:           accountID,
		RequestID:           requestID,
		Model:               model,
		NormalizedModel:     model,
		Funding:             RoutedFundingAuto,
		MaxPromptTokens:     200_000,
		MaxOutputTokens:     50_000,
		PromptRatePerMtok:   50_000,
		CompletionRateMtok:  250_000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now,
	})
}

func closeUnlimitedTest(t *testing.T, store *Store, holdID string, prompt, cached, completion int64, now time.Time) RoutedCharge {
	t.Helper()
	charge, err := store.CloseRoutedHold(context.Background(), RoutedCloseInput{
		HoldID:             holdID,
		PromptTokens:       prompt,
		CachedPromptTokens: cached,
		CompletionTokens:   completion,
		SettleReason:       "completed",
		Now:                now,
	})
	if err != nil {
		t.Fatalf("CloseRoutedHold: %v", err)
	}
	return charge
}

func TestUnlimitedCoveredModelExcludesVariants(t *testing.T) {
	for _, m := range []string{"deepseek/deepseek-v4.1-flash", "deepseek-v4.1-flash", "DeepSeek/DeepSeek-V4.1-Flash", "malibu/deepseek-v4.1-flash"} {
		if !IsUnlimitedCoveredModel(m, unlimitedTestModel) {
			t.Errorf("%q should be covered", m)
		}
	}
	for _, m := range []string{
		"deepseek/deepseek-v4.1-flash-1214",
		"deepseek-v4.1-flash-1214",
		"deepseek/deepseek-v4.1-flash-1214-uncensored",
		"deepseek-v4.1-flash-1214-uncensored",
		"deepseek/deepseek-v4.1-flash-uncensored",
		"deepseek-v4.1-flash-uncensored",
		"deepseek/deepseek-v4.1-flash-uncensored-tee",
		"deepseek/deepseek-v4.1-flash:fast",
		"deepseek-v4.1-flash-fast",
		"deepseek/deepseek-v4.1-pro",
		"deepseek/deepseek-v4-pro",
		"deepseek-v4-pro",
		"glm-5.3-flash",
	} {
		if IsUnlimitedCoveredModel(m, m) {
			t.Errorf("%q must not be covered", m)
		}
	}
	// The rate-card key must match too: a covered name priced as another row is not covered.
	if IsUnlimitedCoveredModel(unlimitedTestModel, "deepseek/deepseek-v4.1-flash-uncensored") {
		t.Errorf("mismatched rate-card key must not be covered")
	}
}

func enableUnlimitedSalesForTest(t *testing.T, store *Store) config.UnlimitedPlanConfig {
	t.Helper()
	cfg := config.DefaultUnlimitedPlanConfig()
	if cfg.SalesEnabled {
		t.Fatalf("DefaultUnlimitedPlanConfig().SalesEnabled must default to false")
	}
	cfg.SalesEnabled = true
	store.SetUnlimitedPlanConfig(cfg)
	return cfg
}

func TestUnlimitedFeeIsConsumedNotRetained(t *testing.T) {
	store := openTestBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	seedAdditionalPrepaidDeposit(t, store, "acct_u", "n1", 30_000_000, now)

	st, err := store.SubscribeUnlimited(ctx, "acct_u", "", now)
	if err != nil {
		t.Fatalf("SubscribeUnlimited: %v", err)
	}
	if !st.Active || st.Model != UnlimitedModel || st.MaxConcurrentSlots != 2 {
		t.Fatalf("unexpected status %+v", st)
	}
	bal, err := store.PrepaidBalanceFor(ctx, "acct_u")
	if err != nil {
		t.Fatal(err)
	}
	if bal.PaidCredits != 30_000_000 || bal.USDCAvailable() != 5_000_000 {
		t.Fatalf("fee must be spent: paid=%d available=%d", bal.PaidCredits, bal.USDCAvailable())
	}
	// The $25 can no longer pay for other models.
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct_u", RequestID: "req_other", Model: "anthropic/claude-opus-5.5", NormalizedModel: "anthropic/claude-opus-5.5",
		Funding: RoutedFundingPrepaid, MaxPromptTokens: 1_000_000, MaxOutputTokens: 1_000_000,
		PromptRatePerMtok: 5_000_000, CompletionRateMtok: 25_000_000, GlobalMultiplierPPM: 1_000_000, Now: now.Add(time.Minute),
	}); !errors.Is(err, ErrRoutedInsufficientPrepaid) {
		t.Fatalf("expected insufficient prepaid for other model, got %v", err)
	}
	summary, err := store.GetPlanAccountSummary(ctx, "acct_u", now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if summary.Active || summary.Unlimited == nil || !summary.Unlimited.Active {
		t.Fatalf("summary must show Unlimited apart from deposit plans: %+v", summary)
	}
	// The fee ledger is append-only.
	if _, err := store.db.ExecContext(ctx, `UPDATE plan_fee_charges SET price_credits = 1`); err == nil {
		t.Fatalf("plan_fee_charges must reject UPDATE")
	}
	if _, err := store.db.ExecContext(ctx, `DELETE FROM plan_fee_charges`); err == nil {
		t.Fatalf("plan_fee_charges must reject DELETE")
	}
}

func TestUnlimitedZeroBalanceAdmitsCoveredModelAtZeroCost(t *testing.T) {
	store := openTestBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	seedAdditionalPrepaidDeposit(t, store, "acct_z", "n1", UnlimitedPriceCredits, now)
	if _, err := store.SubscribeUnlimited(ctx, "acct_z", "", now); err != nil {
		t.Fatalf("SubscribeUnlimited: %v", err)
	}
	bal, _ := store.PrepaidBalanceFor(ctx, "acct_z")
	if bal.Available() != 0 {
		t.Fatalf("expected $0 remaining, got %d", bal.Available())
	}

	hold, err := admitUnlimitedTest(t, store, "acct_z", "req_1", "deepseek-v4.1-flash", now.Add(time.Minute))
	if err != nil {
		t.Fatalf("covered request with $0 balance must be admitted: %v", err)
	}
	if !hold.UnlimitedApplied || hold.BoundCredits != 0 || hold.Funding != RoutedFundingPrepaid || hold.PromptRatePerMtok != 50_000 {
		t.Fatalf("unexpected unlimited hold %+v", hold)
	}
	charge := closeUnlimitedTest(t, store, hold.HoldID, 100_000, 60_000, 4_000, now.Add(2*time.Minute))
	if charge.GrossCredits != 0 || !charge.UnlimitedApplied || charge.PromptTokens != 100_000 || charge.CompletionTokens != 4_000 {
		t.Fatalf("unexpected unlimited charge %+v", charge)
	}
	if stored, ok, err := store.LookupRoutedBillingCharge(ctx, "req_1"); err != nil || !ok || !stored.UnlimitedApplied {
		t.Fatalf("stored charge must keep unlimited_applied: %+v ok=%v err=%v", stored, ok, err)
	}
	st, err := store.GetUnlimitedStatus(ctx, "acct_z", now.Add(3*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	// 40k uncached * 0.25 + 60k cached * 0.025 + 4k output = 10000 + 1500 + 4000.
	if st.Requests != 1 || st.PromptTokens != 100_000 || st.CachedPromptTokens != 60_000 || st.FairUseUnits != 15_500 {
		t.Fatalf("unexpected usage %+v", st)
	}

	// Other models and variants still need a balance.
	for i, m := range []string{"anthropic/claude-opus-5.5", "deepseek/deepseek-v4.1-flash-uncensored"} {
		if _, err := admitUnlimitedTest(t, store, "acct_z", "req_x"+string(rune('a'+i)), m, now.Add(time.Minute)); !errors.Is(err, ErrRoutedInsufficientPrepaid) {
			t.Fatalf("%s: expected insufficient prepaid, got %v", m, err)
		}
	}
	// An explicit allowance request keeps its own lane.
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct_z", RequestID: "req_allow", Model: unlimitedTestModel, NormalizedModel: unlimitedTestModel,
		Funding: RoutedFundingAllowance, MaxPromptTokens: 1000, MaxOutputTokens: 1000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: now.Add(time.Minute),
	}); !errors.Is(err, ErrRoutedAllowanceExhausted) {
		t.Fatalf("explicit allowance funding must not be rerouted, got %v", err)
	}

	// After the period ends the account is back on normal billing.
	if _, err := admitUnlimitedTest(t, store, "acct_z", "req_after", unlimitedTestModel, now.Add(PlanDuration+time.Minute)); !errors.Is(err, ErrRoutedInsufficientPrepaid) {
		t.Fatalf("expired plan must bill normally, got %v", err)
	}
}

func TestUnlimitedFairUseFallsBackToNormalBilling(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	cfg.FairUseUnitsPerPeriod = 6_000
	store.SetUnlimitedPlanConfig(cfg)
	seedAdditionalPrepaidDeposit(t, store, "acct_f", "n1", 30_000_000, now)
	if _, err := store.SubscribeUnlimited(ctx, "acct_f", "", now); err != nil {
		t.Fatal(err)
	}
	hold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct_f", RequestID: "req_1", Model: unlimitedTestModel, NormalizedModel: unlimitedTestModel,
		Funding: RoutedFundingAuto, MaxPromptTokens: 0, MaxOutputTokens: 6_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: now.Add(time.Minute),
	})
	if err != nil || !hold.UnlimitedApplied {
		t.Fatalf("first request should be unlimited: %+v %v", hold, err)
	}
	closeUnlimitedTest(t, store, hold.HoldID, 0, 0, 6_000, now.Add(2*time.Minute))

	st, _ := store.GetUnlimitedStatus(ctx, "acct_f", now.Add(3*time.Minute))
	if !st.FairUseExceeded {
		t.Fatalf("fair use should be exceeded: %+v", st)
	}
	hold2, err := admitUnlimitedTest(t, store, "acct_f", "req_2", unlimitedTestModel, now.Add(3*time.Minute))
	if err != nil {
		t.Fatalf("over fair use with balance should bill normally: %v", err)
	}
	if hold2.UnlimitedApplied || hold2.BoundCredits <= 0 {
		t.Fatalf("over fair use must not be unlimited: %+v", hold2)
	}
	charge := closeUnlimitedTest(t, store, hold2.HoldID, 1_000, 0, 1_000, now.Add(4*time.Minute))
	if charge.GrossCredits <= 0 || charge.UnlimitedApplied {
		t.Fatalf("over fair use must be charged: %+v", charge)
	}
}

func TestUnlimitedRenewalIdempotencyAndSalesControls(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	cfg.MaxActiveSubscribers = 1
	store.SetUnlimitedPlanConfig(cfg)
	seedAdditionalPrepaidDeposit(t, store, "acct_r", "n1", 60_000_000, now)

	if _, err := store.SubscribeUnlimited(ctx, "acct_r", "idem-1", now); err != nil {
		t.Fatal(err)
	}
	// Same key: no second charge.
	if _, err := store.SubscribeUnlimited(ctx, "acct_r", "idem-1", now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	bal, _ := store.PrepaidBalanceFor(ctx, "acct_r")
	if bal.USDCAvailable() != 35_000_000 {
		t.Fatalf("idempotent retry charged twice: available=%d", bal.USDCAvailable())
	}
	// Too early to renew.
	if _, err := store.SubscribeUnlimited(ctx, "acct_r", "idem-2", now.Add(time.Hour)); !errors.Is(err, ErrUnlimitedNotRenewableYet) {
		t.Fatalf("expected not renewable yet, got %v", err)
	}
	// Cap reached for a new account.
	seedAdditionalPrepaidDeposit(t, store, "acct_other", "n2", 30_000_000, now)
	if _, err := store.SubscribeUnlimited(ctx, "acct_other", "", now.Add(time.Hour)); !errors.Is(err, ErrUnlimitedSoldOut) {
		t.Fatalf("expected sold out, got %v", err)
	}
	entry, err := store.UnlimitedPlanCatalogEntry(ctx, now.Add(time.Hour))
	if err != nil || !entry.SoldOut || entry.BillingMode != UnlimitedBillingMode || entry.PriceCredits != UnlimitedPriceCredits {
		t.Fatalf("unexpected catalog entry %+v %v", entry, err)
	}
	// Renewal inside the window extends from the paid-through time, even at the cap.
	renewAt := now.Add(PlanDuration - 3*24*time.Hour)
	st, err := store.SubscribeUnlimited(ctx, "acct_r", "idem-3", renewAt)
	if err != nil {
		t.Fatalf("renewal: %v", err)
	}
	wantThrough := now.Add(2 * PlanDuration).Format(time.RFC3339)
	if st.PaidThroughUTC != wantThrough || st.PeriodEndUTC != now.Add(PlanDuration).Format(time.RFC3339) {
		t.Fatalf("renewal period wrong: %+v want paid through %s", st, wantThrough)
	}
	// The renewed period has its own fair-use counter.
	hold, err := admitUnlimitedTest(t, store, "acct_r", "req_p2", unlimitedTestModel, now.Add(PlanDuration+time.Hour))
	if err != nil || !hold.UnlimitedApplied {
		t.Fatalf("second period should be entitled: %+v %v", hold, err)
	}
	// Sales kill switch.
	cfg.SalesEnabled = false
	store.SetUnlimitedPlanConfig(cfg)
	if _, err := store.SubscribeUnlimited(ctx, "acct_r", "idem-4", now.Add(2*PlanDuration-time.Hour)); !errors.Is(err, ErrUnlimitedSalesClosed) {
		t.Fatalf("expected sales closed, got %v", err)
	}
	// Paying subscribers keep their paid period.
	if hold, err := admitUnlimitedTest(t, store, "acct_r", "req_p2b", unlimitedTestModel, now.Add(PlanDuration+2*time.Hour)); err != nil || !hold.UnlimitedApplied {
		t.Fatalf("paused sales must not cut off a paid period: %+v %v", hold, err)
	}
}

func TestUnlimitedStripeCardPromoAndDisputeRules(t *testing.T) {
	store := newTestStripeBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	if _, err := store.BindStripeCustomer(ctx, "acct_card", "cus_card", now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_c1", EventType: "checkout.session.completed", PaymentIntentID: "pi_c1",
		AccountID: "acct_card", StripeCustomerID: "cus_card", CheckoutSessionID: "cs_c1", AmountCredits: 30_000_000,
	}, now); err != nil {
		t.Fatal(err)
	}
	st, err := store.SubscribeUnlimited(ctx, "acct_card", "card-sub-1", now)
	if err != nil || !st.Active {
		t.Fatalf("card-funded balance must pay Unlimited fee: st=%+v err=%v", st, err)
	}
	bal, err := store.PrepaidBalanceFor(ctx, "acct_card")
	if err != nil || bal.USDCAvailable() != 5_000_000 {
		t.Fatalf("remaining card balance=%d err=%v", bal.USDCAvailable(), err)
	}
	if hold, err := admitUnlimitedTest(t, store, "acct_card", "req_card_1", unlimitedTestModel, now.Add(time.Minute)); err != nil || !hold.UnlimitedApplied {
		t.Fatalf("card subscriber admit: %+v %v", hold, err)
	}
	// Stripe dispute freezes the account from Unlimited admission even with $0 hold bound.
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_disp", "dp_1", "pi_c1", 30_000_000, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := admitUnlimitedTest(t, store, "acct_card", "req_card_blocked", unlimitedTestModel, now.Add(3*time.Minute)); !errors.Is(err, ErrRoutedInsufficientPrepaid) {
		t.Fatalf("disputed Stripe account must be blocked from Unlimited admit, got %v", err)
	}

	// Promo credits alone cannot pay the fee.
	if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := grantPromoCreditsTx(ctx, conn, "acct_promo", "admin_grant", 30_000_000, "g1", "{}", now)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SubscribeUnlimited(ctx, "acct_promo", "", now); !errors.Is(err, ErrPlanInsufficientDeposit) {
		t.Fatalf("promo-only account: expected insufficient deposit, got %v", err)
	}
	if _, err := store.SubscribeUnlimited(ctx, "acct_empty", "", now); !errors.Is(err, ErrPlanInsufficientDeposit) {
		t.Fatalf("empty account: expected insufficient deposit, got %v", err)
	}
}

func TestUnlimitedCrossTierIdempotencyConcurrencyVideoAndReap(t *testing.T) {
	store := openTestBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	seedAdditionalPrepaidDeposit(t, store, "acct_idem", "n_idem", 50_000_000, now)
	if _, err := store.SubscribePlanWithIdempotency(ctx, "acct_idem", "starter", false, "shared-key-1", now); err != nil {
		t.Fatalf("starter subscribe: %v", err)
	}
	if _, err := store.SubscribeUnlimited(ctx, "acct_idem", "shared-key-1", now); !errors.Is(err, ErrPlanIdempotencyConflict) {
		t.Fatalf("deposit->unlimited shared idempotency key must conflict, got %v", err)
	}
	if _, err := store.SubscribeUnlimited(ctx, "acct_idem", "shared-key-2", now); err != nil {
		t.Fatalf("unlimited subscribe: %v", err)
	}
	if _, err := store.SubscribePlanWithIdempotency(ctx, "acct_idem", "starter", false, "shared-key-2", now); !errors.Is(err, ErrPlanIdempotencyConflict) {
		t.Fatalf("unlimited->deposit shared idempotency key must conflict, got %v", err)
	}

	// Concurrent active hold limit (2 * UnlimitedMaxConcurrentSlots = 4) and zero-close request count.
	seedAdditionalPrepaidDeposit(t, store, "acct_conc", "n_conc", UnlimitedPriceCredits, now)
	if _, err := store.SubscribeUnlimited(ctx, "acct_conc", "", now); err != nil {
		t.Fatal(err)
	}
	var holds []RoutedHold
	for i := 0; i < UnlimitedMaxConcurrentSlots*2; i++ {
		h, err := admitUnlimitedTest(t, store, "acct_conc", "req_conc_"+string(rune('a'+i)), unlimitedTestModel, now.Add(time.Minute))
		if err != nil {
			t.Fatalf("admit %d: %v", i, err)
		}
		holds = append(holds, h)
	}
	if _, err := admitUnlimitedTest(t, store, "acct_conc", "req_conc_over", unlimitedTestModel, now.Add(time.Minute)); !errors.Is(err, ErrUnlimitedSlotsBusy) {
		t.Fatalf("5th concurrent open hold must return ErrUnlimitedSlotsBusy, got %v", err)
	}
	// Pre-dispatch zero close does not increment served requests.
	closeUnlimitedTest(t, store, holds[0].HoldID, 0, 0, 0, now.Add(2*time.Minute))
	st, err := store.GetUnlimitedStatus(ctx, "acct_conc", now.Add(2*time.Minute))
	if err != nil || st.Requests != 0 {
		t.Fatalf("zero-usage close must not increment requests: st=%+v err=%v", st, err)
	}
	// Video-input request is excluded from Unlimited (fails insufficient prepaid at $0 balance).
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct_conc", RequestID: "req_video", Model: unlimitedTestModel, NormalizedModel: unlimitedTestModel,
		Funding: RoutedFundingAuto, MaxPromptTokens: 1000, MaxOutputTokens: 1000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000,
		VideoPricingMode: "per_second", VideoMaxUnits: 5, VideoUnitRate: 1_000,
		Now: now.Add(2 * time.Minute),
	}); !errors.Is(err, ErrRoutedInsufficientPrepaid) {
		t.Fatalf("video input must be excluded from Unlimited, got %v", err)
	}
	// Stale hold reaper settles an Unlimited hold at 0 credits while charging max bounds to usage.
	if _, err := store.ReapStaleRoutedHolds(ctx, 2*time.Hour, 10, now.Add(4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	stAfterReap, err := store.GetUnlimitedStatus(ctx, "acct_conc", now.Add(4*time.Hour))
	if err != nil || stAfterReap.Requests != 3 || stAfterReap.FairUseUnits <= 0 {
		t.Fatalf("reap must record usage on remaining 3 holds: %+v err=%v", stAfterReap, err)
	}
}

func TestUnlimitedRespectsDepositPlanCommitments(t *testing.T) {
	store := openTestBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	// Deposit $25 and activate Builder ($19 committed): remaining uncommitted is $6,
	// so subscribing Unlimited ($25) on the same $25 deposit must fail.
	seedAdditionalPrepaidDeposit(t, store, "acct_dbl", "d1", 25_000_000, now)
	if _, err := store.SubscribePlanWithIdempotency(ctx, "acct_dbl", "builder", false, "b1", now); err != nil {
		t.Fatalf("builder subscribe: %v", err)
	}
	if _, err := store.SubscribeUnlimited(ctx, "acct_dbl", "u1", now); !errors.Is(err, ErrPlanInsufficientDeposit) {
		t.Fatalf("builder ($19) + unlimited ($25) on $25 deposit must fail, got %v", err)
	}
	// Adding $19 (total $44) makes both committed Builder + Unlimited fee affordable.
	seedAdditionalPrepaidDeposit(t, store, "acct_dbl", "d2", 19_000_000, now)
	if _, err := store.SubscribeUnlimited(ctx, "acct_dbl", "u2", now); err != nil {
		t.Fatalf("unlimited after top-up to $44: %v", err)
	}
	summary, err := store.GetPlanAccountSummary(ctx, "acct_dbl", now)
	if err != nil {
		t.Fatal(err)
	}
	if summary.UncommittedDepositCredits != 0 {
		t.Fatalf("expected 0 uncommitted after $19 committed + $25 fee on $44, got %d", summary.UncommittedDepositCredits)
	}
}

func TestUnlimitedFairUseUnitsSaturate(t *testing.T) {
	cfg := config.DefaultUnlimitedPlanConfig()
	if got := unlimitedFairUseUnits(cfg, 1_000_000, 2_000_000, 10); got != 25_010 {
		t.Fatalf("cached tokens must be clamped to prompt tokens: got %d", got)
	}
	if got := unlimitedFairUseUnits(cfg, -5, -5, -5); got != 0 {
		t.Fatalf("negative tokens must count as 0: got %d", got)
	}
	if got := unlimitedFairUseUnits(cfg, math.MaxInt64, 0, math.MaxInt64); got != math.MaxInt64 {
		t.Fatalf("expected saturation, got %d", got)
	}
}
