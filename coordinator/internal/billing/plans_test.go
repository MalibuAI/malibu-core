package billing

import (
	"context"
	"errors"
	"testing"
	"time"
)

func seedAdditionalPrepaidDeposit(t *testing.T, store *Store, accountID, nonce string, amountCredits int64, now time.Time) {
	t.Helper()
	ctx := context.Background()
	payer := "0xpayer-" + accountID
	_, err := store.BeginPrepaidPayment(ctx, PrepaidPayment{
		Payer:         payer,
		Nonce:         nonce,
		AccountID:     accountID,
		PayTo:         "0xrecipient",
		AmountCredits: amountCredits,
		FromBlock:     1,
		ValidBefore:   now.Add(time.Hour).Unix(),
	}, now)
	if err != nil {
		t.Fatalf("BeginPrepaidPayment: %v", err)
	}
	if err := store.CreditPrepaidPayment(ctx, payer, nonce, "0xtx-"+nonce, now); err != nil {
		t.Fatalf("CreditPrepaidPayment: %v", err)
	}
}

func TestPlanCatalogV3Specs(t *testing.T) {
	catalog := PlanCatalog()
	if len(catalog) != 4 {
		t.Fatalf("expected 4 tiers, got %d", len(catalog))
	}
	want := []struct {
		tier             string
		priceCredits     int64
		wholesaleTier    string
		dailyBonusTokens int64
		priority         bool
		directSupport    bool
	}{
		{"starter", 9_000_000, "t1", 2_000_000, false, false},
		{"builder", 19_000_000, "t2", 3_000_000, false, false},
		{"pro", 49_000_000, "t2", 5_000_000, true, false},
		{"max", 149_000_000, "t2", 5_000_000, true, true},
	}
	for i, w := range want {
		got := catalog[i]
		if got.Tier != w.tier || got.PriceCredits != w.priceCredits || got.WholesaleTier != w.wholesaleTier ||
			got.DailyBonusTokens != w.dailyBonusTokens || got.Priority != w.priority || got.DirectSupport != w.directSupport {
			t.Fatalf("tier %d mismatch: got %+v, want %+v", i, got, w)
		}
		if len(got.WholesaleRates) != 3 {
			t.Fatalf("tier %s expected 3 wholesale models, got %d", got.Tier, len(got.WholesaleRates))
		}
	}
}

func TestPlansSubscribeCommitCancelAndExpiry(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	// Invalid tier fails.
	if _, err := store.SubscribePlan(ctx, "acct_1", "enterprise", true, now); !errors.Is(err, ErrPlanInvalidTier) {
		t.Fatalf("expected ErrPlanInvalidTier, got %v", err)
	}

	// No deposit yet -> insufficient deposit.
	if _, err := store.SubscribePlan(ctx, "acct_1", "builder", true, now); !errors.Is(err, ErrPlanInsufficientDeposit) {
		t.Fatalf("expected ErrPlanInsufficientDeposit, got %v", err)
	}

	// Deposit $19 USDC (19_000_000 credits).
	seedAdditionalPrepaidDeposit(t, store, "acct_1", "nonce_1", 19_000_000, now)

	// Activate builder pass.
	sub, err := store.SubscribePlan(ctx, "acct_1", "builder", true, now)
	if err != nil {
		t.Fatalf("SubscribePlan(builder): %v", err)
	}
	if sub.Tier != "builder" || sub.WholesaleTier != "t2" || sub.DailyBonusTokens != 3_000_000 || !sub.AutoRenew || sub.Status != "active" {
		t.Fatalf("unexpected subscription: %+v", sub)
	}

	// 100% of prepaid_balances.paid_credits remains spendable!
	bal, err := store.PrepaidBalanceFor(ctx, "acct_1")
	if err != nil {
		t.Fatalf("PrepaidBalanceFor: %v", err)
	}
	if bal.USDCAvailable() != 19_000_000 {
		t.Fatalf("expected full 19_000_000 USDC still spendable, got %d", bal.USDCAvailable())
	}

	// Same $19 deposit cannot activate another pass without a fresh deposit.
	if _, err := store.SubscribePlan(ctx, "acct_1", "starter", true, now.Add(time.Hour)); !errors.Is(err, ErrPlanInsufficientDeposit) {
		t.Fatalf("expected ErrPlanInsufficientDeposit on reuse of committed deposit, got %v", err)
	}

	// Active check before and after 30 days.
	activeSub, ok, err := store.GetActivePlan(ctx, "acct_1", now.Add(29*24*time.Hour))
	if err != nil || !ok || activeSub.Tier != "builder" {
		t.Fatalf("expected active builder plan before expiry, got ok=%v sub=%+v err=%v", ok, activeSub, err)
	}
	if _, ok, err := store.GetActivePlan(ctx, "acct_1", now.Add(30*24*time.Hour)); err != nil || ok {
		t.Fatalf("expected expired plan at 30d boundary, got ok=%v err=%v", ok, err)
	}

	// Cancel auto-renew preserves expires_at_utc and keeps plan active until expiry.
	canceled, err := store.CancelPlanAutoRenew(ctx, "acct_1", now.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("CancelPlanAutoRenew: %v", err)
	}
	if canceled.AutoRenew {
		t.Fatalf("expected auto_renew=false after cancel")
	}
	if canceled.ExpiresAtUTC != sub.ExpiresAtUTC {
		t.Fatalf("expected expires_at_utc preserved: got %s, want %s", canceled.ExpiresAtUTC, sub.ExpiresAtUTC)
	}
	if _, ok, err := store.GetActivePlan(ctx, "acct_1", now.Add(3*time.Hour)); err != nil || !ok {
		t.Fatalf("expected canceled-auto-renew plan to remain active until expiry, got ok=%v err=%v", ok, err)
	}

	// Fresh $49 deposit enables upgrade to pro.
	seedAdditionalPrepaidDeposit(t, store, "acct_1", "nonce_2", 49_000_000, now.Add(4*time.Hour))
	proSub, err := store.SubscribePlan(ctx, "acct_1", "pro", true, now.Add(5*time.Hour))
	if err != nil {
		t.Fatalf("SubscribePlan(pro): %v", err)
	}
	if proSub.Tier != "pro" || !proSub.Priority || proSub.DirectSupport || proSub.DailyBonusTokens != 5_000_000 {
		t.Fatalf("unexpected pro subscription: %+v", proSub)
	}

	summary, err := store.GetPlanAccountSummary(ctx, "acct_1", now.Add(6*time.Hour))
	if err != nil {
		t.Fatalf("GetPlanAccountSummary: %v", err)
	}
	if !summary.Active || summary.PaidCredits != 68_000_000 || summary.CommittedCredits != 68_000_000 || summary.UncommittedDepositCredits != 0 {
		t.Fatalf("unexpected summary: %+v", summary)
	}

	// plan_events is append-only (UPDATE and DELETE must abort).
	if _, err := store.db.ExecContext(ctx, `UPDATE plan_events SET tier = 'max'`); err == nil {
		t.Fatalf("expected UPDATE on plan_events to abort")
	}
	if _, err := store.db.ExecContext(ctx, `DELETE FROM plan_events`); err == nil {
		t.Fatalf("expected DELETE on plan_events to abort")
	}
}

func TestWholesaleRateOverrideAndRoutedBilling(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	// Non-member has no override.
	if _, _, _, ok := store.WholesaleRateOverride(ctx, "acct_free", "deepseek/deepseek-v4.1-flash", now); ok {
		t.Fatalf("expected no wholesale override for non-member")
	}

	// Starter member gets T1 rates.
	seedAdditionalPrepaidDeposit(t, store, "acct_starter", "nonce_s1", 9_000_000, now)
	if _, err := store.SubscribePlan(ctx, "acct_starter", "starter", true, now); err != nil {
		t.Fatalf("SubscribePlan(starter): %v", err)
	}
	p, c, ch, ok := store.WholesaleRateOverride(ctx, "acct_starter", "deepseek/deepseek-v4.1-flash", now.Add(time.Minute))
	if !ok || p != 16000 || c != 110000 || ch != 3500 {
		t.Fatalf("starter T1 flash rate mismatch: ok=%v (%d,%d,%d)", ok, p, c, ch)
	}
	p, c, ch, ok = store.WholesaleRateOverride(ctx, "acct_starter", "qwen-4-35b-a3b-uncensored", now.Add(time.Minute))
	if !ok || p != 95000 || c != 450000 || ch != 20000 {
		t.Fatalf("starter T1 qwen rate mismatch: ok=%v (%d,%d,%d)", ok, p, c, ch)
	}

	// Builder member gets T2 rates.
	seedAdditionalPrepaidDeposit(t, store, "acct_builder", "nonce_b1", 19_000_000, now)
	if _, err := store.SubscribePlan(ctx, "acct_builder", "builder", true, now); err != nil {
		t.Fatalf("SubscribePlan(builder): %v", err)
	}
	p, c, ch, ok = store.WholesaleRateOverride(ctx, "acct_builder", "deepseek/deepseek-v4.1-flash", now.Add(time.Minute))
	if !ok || p != 14000 || c != 105000 || ch != 3000 {
		t.Fatalf("builder T2 flash rate mismatch: ok=%v (%d,%d,%d)", ok, p, c, ch)
	}
	p, c, ch, ok = store.WholesaleRateOverride(ctx, "acct_builder", "deepseek/deepseek-v4.1-flash-uncensored", now.Add(time.Minute))
	if !ok || p != 80000 || c != 420000 || ch != 32000 {
		t.Fatalf("builder T2 flash-uncensored rate mismatch: ok=%v (%d,%d,%d)", ok, p, c, ch)
	}
	p, c, ch, ok = store.WholesaleRateOverride(ctx, "acct_builder", "qwen-4-35b-a3b-uncensored", now.Add(time.Minute))
	if !ok || p != 82000 || c != 280000 || ch != 14000 {
		t.Fatalf("builder T2 qwen rate mismatch: ok=%v (%d,%d,%d)", ok, p, c, ch)
	}
	// Non-covered model returns ok=false.
	if _, _, _, ok := store.WholesaleRateOverride(ctx, "acct_builder", "other/model-x", now.Add(time.Minute)); ok {
		t.Fatalf("expected no override for non-wholesale model")
	}

	// Routed billing automatically applies Builder T2 wholesale rates on admit & close!
	hold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct_builder",
		RequestID:           "req_ws_1",
		Model:               "deepseek/deepseek-v4.1-flash",
		NormalizedModel:     "deepseek/deepseek-v4.1-flash",
		Funding:             RoutedFundingPrepaid,
		MaxPromptTokens:     1_000_000,
		MaxOutputTokens:     1_000_000,
		PromptRatePerMtok:   50000,  // list rate
		CompletionRateMtok:  250000, // list rate
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now.Add(2 * time.Minute),
	})
	if err != nil {
		t.Fatalf("AdmitRoutedHold(member): %v", err)
	}
	if hold.PromptRatePerMtok != 14000 || hold.CompletionRateMtok != 105000 {
		t.Fatalf("expected T2 wholesale rates on hold, got prompt=%d completion=%d", hold.PromptRatePerMtok, hold.CompletionRateMtok)
	}
	charge, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:           hold.HoldID,
		PromptTokens:     1_000_000,
		CompletionTokens: 1_000_000,
		SettleReason:     "completed",
		Now:              now.Add(3 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CloseRoutedHold(member): %v", err)
	}
	if charge.GrossCredits != 119000 {
		t.Fatalf("expected member wholesale charge 119000 (14000+105000), got %d", charge.GrossCredits)
	}

	// Non-member pays list rate.
	seedAdditionalPrepaidDeposit(t, store, "acct_list", "nonce_l1", 10_000_000, now)
	listHold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct_list",
		RequestID:           "req_list_1",
		Model:               "deepseek/deepseek-v4.1-flash",
		NormalizedModel:     "deepseek/deepseek-v4.1-flash",
		Funding:             RoutedFundingPrepaid,
		MaxPromptTokens:     1_000_000,
		MaxOutputTokens:     1_000_000,
		PromptRatePerMtok:   50000,
		CompletionRateMtok:  250000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now.Add(2 * time.Minute),
	})
	if err != nil {
		t.Fatalf("AdmitRoutedHold(list): %v", err)
	}
	if listHold.PromptRatePerMtok != 50000 || listHold.CompletionRateMtok != 250000 {
		t.Fatalf("expected list rates for non-member, got prompt=%d completion=%d", listHold.PromptRatePerMtok, listHold.CompletionRateMtok)
	}
}
