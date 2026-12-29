package billing

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"gopkg.in/yaml.v3"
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
		{"starter", 9_000_000, "t1", 0, false, false},
		{"builder", 19_000_000, "t2", 0, false, false},
		{"pro", 49_000_000, "t2", 0, false, false},
		{"max", 149_000_000, "t2", 0, false, false},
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
	if sub.Tier != "builder" || sub.WholesaleTier != "t2" || sub.DailyBonusTokens != 0 || !sub.AutoRenew || sub.Status != "active" {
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

	// Downgrade while higher tier is active is blocked with ErrPlanDowngradeNotAllowed.
	if _, err := store.SubscribePlan(ctx, "acct_1", "starter", true, now.Add(time.Hour)); !errors.Is(err, ErrPlanDowngradeNotAllowed) {
		t.Fatalf("expected ErrPlanDowngradeNotAllowed on downgrade, got %v", err)
	}

	// Same $19 deposit cannot activate an upgrade without a fresh deposit.
	if _, err := store.SubscribePlan(ctx, "acct_1", "pro", true, now.Add(time.Hour)); !errors.Is(err, ErrPlanInsufficientDeposit) {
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
	if proSub.Tier != "pro" || proSub.Priority || proSub.DirectSupport || proSub.DailyBonusTokens != 0 {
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
	if !ok || p != 16000 || c != 110000 || ch != 0 {
		t.Fatalf("starter T1 flash rate mismatch: ok=%v (%d,%d,%d)", ok, p, c, ch)
	}
	p, c, ch, ok = store.WholesaleRateOverride(ctx, "acct_starter", "deepseek/deepseek-v4.1-flash-uncensored", now.Add(time.Minute))
	if !ok || p != 135000 || c != 510000 || ch != 0 {
		t.Fatalf("starter T1 flash-uncensored rate mismatch: ok=%v (%d,%d,%d)", ok, p, c, ch)
	}
	p, c, ch, ok = store.WholesaleRateOverride(ctx, "acct_starter", "qwen-4-35b-a3b-uncensored", now.Add(time.Minute))
	if !ok || p != 95000 || c != 450000 || ch != 0 {
		t.Fatalf("starter T1 qwen rate mismatch: ok=%v (%d,%d,%d)", ok, p, c, ch)
	}

	// Builder member gets T2 rates.
	seedAdditionalPrepaidDeposit(t, store, "acct_builder", "nonce_b1", 19_000_000, now)
	if _, err := store.SubscribePlan(ctx, "acct_builder", "builder", true, now); err != nil {
		t.Fatalf("SubscribePlan(builder): %v", err)
	}
	p, c, ch, ok = store.WholesaleRateOverride(ctx, "acct_builder", "deepseek/deepseek-v4.1-flash", now.Add(time.Minute))
	if !ok || p != 14000 || c != 105000 || ch != 0 {
		t.Fatalf("builder T2 flash rate mismatch: ok=%v (%d,%d,%d)", ok, p, c, ch)
	}
	p, c, ch, ok = store.WholesaleRateOverride(ctx, "acct_builder", "deepseek/deepseek-v4.1-flash-uncensored", now.Add(time.Minute))
	if !ok || p != 128000 || c != 485000 || ch != 0 {
		t.Fatalf("builder T2 flash-uncensored rate mismatch: ok=%v (%d,%d,%d)", ok, p, c, ch)
	}
	p, c, ch, ok = store.WholesaleRateOverride(ctx, "acct_builder", "qwen-4-35b-a3b-uncensored", now.Add(time.Minute))
	if !ok || p != 82000 || c != 280000 || ch != 0 {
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

func TestPlansSpendFirstSubscribeBlockedAndSummaryMatches(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	// Deposit $19 USDC.
	seedAdditionalPrepaidDeposit(t, store, "acct_spend_first", "nonce_sf1", 19_000_000, now)

	// Spend $10 USDC via routed prepaid hold + close.
	hold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct_spend_first",
		RequestID:           "req_sf_1",
		Model:               "other/model-x",
		NormalizedModel:     "other/model-x",
		Funding:             RoutedFundingPrepaid,
		MaxPromptTokens:     1_000_000,
		MaxOutputTokens:     1_000_000,
		PromptRatePerMtok:   5_000_000,
		CompletionRateMtok:  5_000_000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("AdmitRoutedHold: %v", err)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:           hold.HoldID,
		PromptTokens:     1_000_000,
		CompletionTokens: 1_000_000,
		SettleReason:     "completed",
		Now:              now.Add(2 * time.Minute),
	}); err != nil {
		t.Fatalf("CloseRoutedHold: %v", err)
	}

	// Summary must reflect min(paid - committed, usdc_available) == 9_000_000.
	summary, err := store.GetPlanAccountSummary(ctx, "acct_spend_first", now.Add(3*time.Minute))
	if err != nil {
		t.Fatalf("GetPlanAccountSummary: %v", err)
	}
	if summary.PaidCredits != 19_000_000 || summary.CommittedCredits != 0 || summary.UncommittedDepositCredits != 9_000_000 {
		t.Fatalf("unexpected summary after spend: %+v", summary)
	}

	// Attempting to activate $19 builder pass with only $9 spendable USDC fails!
	if _, err := store.SubscribePlan(ctx, "acct_spend_first", "builder", true, now.Add(3*time.Minute)); !errors.Is(err, ErrPlanInsufficientDeposit) {
		t.Fatalf("expected ErrPlanInsufficientDeposit after spending deposit, got %v", err)
	}

	// Activating $9 starter pass succeeds using the remaining $9 spendable USDC.
	if _, err := store.SubscribePlan(ctx, "acct_spend_first", "starter", true, now.Add(4*time.Minute)); err != nil {
		t.Fatalf("expected starter pass to succeed with $9 available, got %v", err)
	}
}

func TestPlansIdempotencyEarlyRenewalDowngradeAndIdempotentCancel(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	seedAdditionalPrepaidDeposit(t, store, "acct_guards", "nonce_g1", 60_000_000, now)

	// Subscribe builder with Idempotency-Key.
	sub1, err := store.SubscribePlanWithIdempotency(ctx, "acct_guards", "builder", true, "idem-builder-1", now)
	if err != nil {
		t.Fatalf("SubscribePlanWithIdempotency(first): %v", err)
	}
	// Retry with same Idempotency-Key: succeeds idempotently without double-committing.
	sub2, err := store.SubscribePlanWithIdempotency(ctx, "acct_guards", "builder", true, "idem-builder-1", now.Add(time.Minute))
	if err != nil {
		t.Fatalf("SubscribePlanWithIdempotency(retry): %v", err)
	}
	if sub2.ExpiresAtUTC != sub1.ExpiresAtUTC || sub2.Tier != "builder" {
		t.Fatalf("idempotent retry returned mismatched sub: got %+v want %+v", sub2, sub1)
	}
	summary, err := store.GetPlanAccountSummary(ctx, "acct_guards", now.Add(time.Minute))
	if err != nil {
		t.Fatalf("GetPlanAccountSummary: %v", err)
	}
	if summary.CommittedCredits != 19_000_000 {
		t.Fatalf("expected committed_credits=19_000_000 (no double commit), got %d", summary.CommittedCredits)
	}

	// Same-tier early renewal (>7d before expiry) without matching idempotency key -> ErrPlanAlreadyActive.
	if _, err := store.SubscribePlanWithIdempotency(ctx, "acct_guards", "builder", true, "idem-builder-2", now.Add(2*time.Hour)); !errors.Is(err, ErrPlanAlreadyActive) {
		t.Fatalf("expected ErrPlanAlreadyActive for early renewal, got %v", err)
	}

	// Downgrade to starter while builder active -> ErrPlanDowngradeNotAllowed.
	if _, err := store.SubscribePlan(ctx, "acct_guards", "starter", true, now.Add(2*time.Hour)); !errors.Is(err, ErrPlanDowngradeNotAllowed) {
		t.Fatalf("expected ErrPlanDowngradeNotAllowed, got %v", err)
	}

	// Idempotent cancel: calling twice inserts only 1 cancel event.
	c1, err := store.CancelPlanAutoRenew(ctx, "acct_guards", now.Add(3*time.Hour))
	if err != nil {
		t.Fatalf("CancelPlanAutoRenew(first): %v", err)
	}
	c2, err := store.CancelPlanAutoRenew(ctx, "acct_guards", now.Add(4*time.Hour))
	if err != nil {
		t.Fatalf("CancelPlanAutoRenew(second): %v", err)
	}
	if c2.UpdatedAtUTC != c1.UpdatedAtUTC || c2.AutoRenew {
		t.Fatalf("expected second cancel to be no-op: c1=%+v c2=%+v", c1, c2)
	}
	var cancelEvents int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM plan_events WHERE account_id = 'acct_guards' AND event_type = 'cancel'`).Scan(&cancelEvents); err != nil {
		t.Fatalf("count cancel events: %v", err)
	}
	if cancelEvents != 1 {
		t.Fatalf("expected 1 cancel event, got %d", cancelEvents)
	}

	// Renewal within 7-day window extends expires_at_utc by 30d from existing expiry.
	renewAt := now.Add(25 * 24 * time.Hour)
	renewed, err := store.SubscribePlanWithIdempotency(ctx, "acct_guards", "builder", true, "idem-renew-1", renewAt)
	if err != nil {
		t.Fatalf("SubscribePlanWithIdempotency(renew): %v", err)
	}
	wantExpiry := now.Add(60 * 24 * time.Hour).Format(time.RFC3339Nano)
	if renewed.ExpiresAtUTC != wantExpiry {
		t.Fatalf("expected renewed expiry %s, got %s", wantExpiry, renewed.ExpiresAtUTC)
	}
}

func TestWholesaleAppliedSkipsAffiliateCommissionAndFixesMultiplier(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	// Set up referrer and attribute acct_ws_buyer -> acct_referrer.
	dash, err := store.GetAffiliateDashboard(ctx, "acct_referrer", 101, 20, now)
	if err != nil {
		t.Fatalf("GetAffiliateDashboard: %v", err)
	}
	if _, created, err := store.AttributeReferral(ctx, "acct_ws_buyer", 202, dash.Code, now.Add(-time.Hour), "link", now); err != nil || !created {
		t.Fatalf("AttributeReferral: created=%v err=%v", created, err)
	}

	// Deposit $25 and activate builder pass.
	seedAdditionalPrepaidDeposit(t, store, "acct_ws_buyer", "nonce_ws_aff", 25_000_000, now)
	if _, err := store.SubscribePlan(ctx, "acct_ws_buyer", "builder", true, now); err != nil {
		t.Fatalf("SubscribePlan(builder): %v", err)
	}

	// 1. Wholesale-covered model with GlobalMultiplierPPM = 1_500_000:
	// multiplier must be forced to 1_000_000, wholesale_applied=1, and NO affiliate commission accrued!
	wsHold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct_ws_buyer",
		RequestID:           "req_ws_aff_1",
		Model:               "deepseek/deepseek-v4.1-flash",
		NormalizedModel:     "deepseek/deepseek-v4.1-flash",
		Funding:             RoutedFundingPrepaid,
		MaxPromptTokens:     1_000_000,
		MaxOutputTokens:     1_000_000,
		PromptRatePerMtok:   50000,
		CompletionRateMtok:  250000,
		GlobalMultiplierPPM: 1_500_000,
		Now:                 now.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("AdmitRoutedHold(wholesale): %v", err)
	}
	if !wsHold.WholesaleApplied || wsHold.GlobalMultiplierPPM != 1_000_000 {
		t.Fatalf("expected wholesale_applied=true and multiplier=1_000_000, got %+v", wsHold)
	}
	wsCharge, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:           wsHold.HoldID,
		PromptTokens:     1_000_000,
		CompletionTokens: 1_000_000,
		SettleReason:     "completed",
		Now:              now.Add(2 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CloseRoutedHold(wholesale): %v", err)
	}
	if !wsCharge.WholesaleApplied || wsCharge.GrossCredits != 119000 {
		t.Fatalf("unexpected wholesale charge: %+v", wsCharge)
	}
	var commCount int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM affiliate_ledger WHERE referred_account_id = 'acct_ws_buyer'`).Scan(&commCount); err != nil {
		t.Fatalf("count affiliate_ledger: %v", err)
	}
	if commCount != 0 {
		t.Fatalf("expected 0 affiliate commissions on wholesale call, got %d", commCount)
	}

	// 2. Non-wholesale model for the same referred buyer STILL accrues affiliate commission.
	listHold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct_ws_buyer",
		RequestID:           "req_list_aff_1",
		Model:               "other/model-x",
		NormalizedModel:     "other/model-x",
		Funding:             RoutedFundingPrepaid,
		MaxPromptTokens:     1_000_000,
		MaxOutputTokens:     1_000_000,
		PromptRatePerMtok:   3_000_000,
		CompletionRateMtok:  3_000_000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now.Add(3 * time.Minute),
	})
	if err != nil {
		t.Fatalf("AdmitRoutedHold(non-wholesale): %v", err)
	}
	if listHold.WholesaleApplied {
		t.Fatalf("expected wholesale_applied=false on non-wholesale model")
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:           listHold.HoldID,
		PromptTokens:     1_000_000,
		CompletionTokens: 1_000_000,
		SettleReason:     "completed",
		Now:              now.Add(4 * time.Minute),
	}); err != nil {
		t.Fatalf("CloseRoutedHold(non-wholesale): %v", err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM affiliate_ledger WHERE referred_account_id = 'acct_ws_buyer'`).Scan(&commCount); err != nil {
		t.Fatalf("count affiliate_ledger after non-wholesale: %v", err)
	}
	if commCount != 1 {
		t.Fatalf("expected 1 affiliate commission on non-wholesale call, got %d", commCount)
	}
}

func TestPlansIdempotencyConflictRejectsParameterMismatch(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	// Deposit enough for max ($149) + starter ($9) so any conflict is strictly
	// from idempotency parameter mismatch, not insufficient deposit.
	seedAdditionalPrepaidDeposit(t, store, "acct_idem_conflict", "nonce_ic1", 200_000_000, now)

	// Initial subscribe: starter with auto_renew=true and key K.
	sub1, err := store.SubscribePlanWithIdempotency(ctx, "acct_idem_conflict", "starter", true, "idem-key-K", now)
	if err != nil {
		t.Fatalf("SubscribePlanWithIdempotency(starter): %v", err)
	}
	if sub1.Tier != "starter" || !sub1.AutoRenew {
		t.Fatalf("unexpected initial sub: %+v", sub1)
	}

	// Replaying key K with different tier (max) -> ErrPlanIdempotencyConflict.
	if _, err := store.SubscribePlanWithIdempotency(ctx, "acct_idem_conflict", "max", true, "idem-key-K", now.Add(time.Minute)); !errors.Is(err, ErrPlanIdempotencyConflict) {
		t.Fatalf("expected ErrPlanIdempotencyConflict on tier mismatch, got %v", err)
	}

	// Replaying key K with same tier (starter) but different auto_renew (false) -> ErrPlanIdempotencyConflict.
	if _, err := store.SubscribePlanWithIdempotency(ctx, "acct_idem_conflict", "starter", false, "idem-key-K", now.Add(2*time.Minute)); !errors.Is(err, ErrPlanIdempotencyConflict) {
		t.Fatalf("expected ErrPlanIdempotencyConflict on auto_renew mismatch, got %v", err)
	}

	// Verify plan was NOT changed and credits were NOT double-committed.
	summary, err := store.GetPlanAccountSummary(ctx, "acct_idem_conflict", now.Add(3*time.Minute))
	if err != nil {
		t.Fatalf("GetPlanAccountSummary: %v", err)
	}
	if !summary.Active || summary.Subscription == nil || summary.Subscription.Tier != "starter" || !summary.Subscription.AutoRenew {
		t.Fatalf("plan unexpectedly mutated after idempotency conflicts: %+v", summary)
	}
	if summary.CommittedCredits != 9_000_000 {
		t.Fatalf("expected committed_credits=9_000_000 (no double commit), got %d", summary.CommittedCredits)
	}

	// Exact replay (starter, auto_renew=true, key K) still succeeds idempotently.
	subReplay, err := store.SubscribePlanWithIdempotency(ctx, "acct_idem_conflict", "starter", true, "idem-key-K", now.Add(4*time.Minute))
	if err != nil {
		t.Fatalf("exact idempotent replay failed: %v", err)
	}
	if subReplay.Tier != "starter" || !subReplay.AutoRenew || subReplay.ExpiresAtUTC != sub1.ExpiresAtUTC {
		t.Fatalf("exact replay returned mismatched sub: got %+v want %+v", subReplay, sub1)
	}
}

func TestWholesaleAppliedAndPlanIdempotencyMigrationsAreIdempotent(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "legacy.db")
	reqStore, err := requestlog.OpenStore(dbPath)
	if err != nil {
		t.Fatalf("requestlog.OpenStore: %v", err)
	}
	t.Cleanup(func() { _ = reqStore.Close() })

	// Create legacy routed_holds, routed_billing_charges (without wholesale_applied),
	// and legacy plan_idempotency_keys (without auto_renew).
	legacyDDL := `
CREATE TABLE routed_holds (
    hold_id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL,
    request_id TEXT NOT NULL UNIQUE,
    model TEXT NOT NULL,
    normalized_model TEXT NOT NULL,
    funding TEXT NOT NULL CHECK(funding IN ('prepaid','allowance')),
    day TEXT NOT NULL,
    max_prompt_tokens INTEGER NOT NULL CHECK(max_prompt_tokens >= 0),
    max_output_tokens INTEGER NOT NULL CHECK(max_output_tokens >= 0),
    bound_credits INTEGER NOT NULL CHECK(bound_credits >= 0),
    prompt_rate_per_mtok INTEGER NOT NULL CHECK(prompt_rate_per_mtok > 0),
    completion_rate_per_mtok INTEGER NOT NULL CHECK(completion_rate_per_mtok > 0),
    global_multiplier_ppm INTEGER NOT NULL CHECK(global_multiplier_ppm > 0),
    status TEXT NOT NULL CHECK(status IN ('active','closed')),
    created_at TEXT NOT NULL,
    closed_at TEXT NULL
);
CREATE TABLE routed_billing_charges (
    charge_id INTEGER PRIMARY KEY AUTOINCREMENT,
    hold_id TEXT NOT NULL UNIQUE,
    request_id TEXT NOT NULL UNIQUE,
    account_id TEXT NOT NULL,
    model TEXT NOT NULL,
    normalized_model TEXT NOT NULL,
    funding TEXT NOT NULL CHECK(funding IN ('prepaid','allowance')),
    day TEXT NOT NULL,
    prompt_tokens INTEGER NOT NULL CHECK(prompt_tokens >= 0),
    completion_tokens INTEGER NOT NULL CHECK(completion_tokens >= 0),
    cached_prompt_tokens INTEGER NOT NULL DEFAULT 0 CHECK(cached_prompt_tokens = 0),
    prompt_rate_per_mtok INTEGER NOT NULL CHECK(prompt_rate_per_mtok > 0),
    completion_rate_per_mtok INTEGER NOT NULL CHECK(completion_rate_per_mtok > 0),
    global_multiplier_ppm INTEGER NOT NULL CHECK(global_multiplier_ppm > 0),
    provider_share_bps INTEGER NOT NULL DEFAULT 0 CHECK(provider_share_bps = 0),
    gross_credits INTEGER NOT NULL CHECK(gross_credits >= 0),
    provider_credits INTEGER NOT NULL DEFAULT 0 CHECK(provider_credits = 0),
    operator_credits INTEGER NOT NULL CHECK(operator_credits = gross_credits),
    settle_reason TEXT NOT NULL,
    charged_at TEXT NOT NULL
);
CREATE TABLE plan_idempotency_keys (
    account_id TEXT NOT NULL,
    idempotency_key TEXT NOT NULL,
    tier TEXT NOT NULL CHECK(tier IN ('starter','builder','pro','max')),
    created_at_utc TEXT NOT NULL,
    PRIMARY KEY(account_id, idempotency_key)
);
INSERT INTO routed_holds (
    hold_id, account_id, request_id, model, normalized_model, funding, day,
    max_prompt_tokens, max_output_tokens, bound_credits,
    prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm,
    status, created_at, closed_at
) VALUES (
    'hold_legacy_1', 'acct_legacy', 'req_legacy_1', 'other/model', 'other/model', 'prepaid', '2026-12-08',
    1000, 1000, 100, 10, 20, 1000000, 'closed', '2026-12-08T00:00:00Z', '2026-12-08T00:01:00Z'
);
INSERT INTO routed_billing_charges (
    hold_id, request_id, account_id, model, normalized_model, funding, day,
    prompt_tokens, completion_tokens, cached_prompt_tokens,
    prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm,
    provider_share_bps, gross_credits, provider_credits, operator_credits,
    settle_reason, charged_at
) VALUES (
    'hold_legacy_1', 'req_legacy_1', 'acct_legacy', 'other/model', 'other/model', 'prepaid', '2026-12-08',
    500, 500, 0, 10, 20, 1000000, 0, 50, 0, 50, 'completed', '2026-12-08T00:01:00Z'
);
INSERT INTO plan_idempotency_keys (account_id, idempotency_key, tier, created_at_utc)
VALUES ('acct_legacy', 'idem_legacy_1', 'starter', '2026-12-08T00:00:00Z');
`
	if _, err := reqStore.DB().ExecContext(ctx, legacyDDL); err != nil {
		t.Fatalf("seed legacy schema: %v", err)
	}

	// First NewStore runs ALTER TABLE migrations.
	store, err := NewStore(reqStore.DB())
	if err != nil {
		t.Fatalf("NewStore(first migration): %v", err)
	}

	// Second NewStore must be completely idempotent (no duplicate column error).
	if _, err := NewStore(reqStore.DB()); err != nil {
		t.Fatalf("NewStore(second idempotent init): %v", err)
	}

	// Verify migrated columns exist and legacy rows have expected defaults.
	for _, check := range []struct {
		table string
		col   string
	}{
		{"routed_holds", "wholesale_applied"},
		{"routed_billing_charges", "wholesale_applied"},
		{"plan_idempotency_keys", "auto_renew"},
	} {
		exists, err := store.columnExists(ctx, check.table, check.col)
		if err != nil {
			t.Fatalf("columnExists(%s.%s): %v", check.table, check.col, err)
		}
		if !exists {
			t.Fatalf("expected migrated column %s.%s to exist", check.table, check.col)
		}
	}

	var holdWholesale, chargeWholesale, keyAutoRenew int
	if err := reqStore.DB().QueryRowContext(ctx, `SELECT wholesale_applied FROM routed_holds WHERE hold_id = 'hold_legacy_1'`).Scan(&holdWholesale); err != nil {
		t.Fatalf("query migrated routed_holds: %v", err)
	}
	if err := reqStore.DB().QueryRowContext(ctx, `SELECT wholesale_applied FROM routed_billing_charges WHERE hold_id = 'hold_legacy_1'`).Scan(&chargeWholesale); err != nil {
		t.Fatalf("query migrated routed_billing_charges: %v", err)
	}
	if err := reqStore.DB().QueryRowContext(ctx, `SELECT auto_renew FROM plan_idempotency_keys WHERE account_id = 'acct_legacy' AND idempotency_key = 'idem_legacy_1'`).Scan(&keyAutoRenew); err != nil {
		t.Fatalf("query migrated plan_idempotency_keys: %v", err)
	}
	if holdWholesale != 0 || chargeWholesale != 0 || keyAutoRenew != 1 {
		t.Fatalf("unexpected migrated defaults: holdWholesale=%d chargeWholesale=%d keyAutoRenew=%d", holdWholesale, chargeWholesale, keyAutoRenew)
	}
}

func TestPlansFIFORenewalAfterFullSpendAndNoDoubleCommit(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	day1 := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	// Month 1: deposit $19, activate Builder ($19).
	seedAdditionalPrepaidDeposit(t, store, "acct_fifo", "m1_dep", 19_000_000, day1)
	if _, err := store.SubscribePlan(ctx, "acct_fifo", "builder", false, day1); err != nil {
		t.Fatalf("Month 1 SubscribePlan(builder): %v", err)
	}

	// Unspent committed $19 cannot fund a renewal on day 25.
	day25 := day1.Add(25 * 24 * time.Hour)
	if _, err := store.SubscribePlan(ctx, "acct_fifo", "builder", false, day25); !errors.Is(err, ErrPlanInsufficientDeposit) {
		t.Fatalf("expected ErrPlanInsufficientDeposit on unspent committed deposit, got %v", err)
	}

	// Spend all $19 of Month 1 credits (USDCAvailable becomes 0).
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 19000000 WHERE account_id = 'acct_fifo'`); err != nil {
		t.Fatalf("simulate full spend: %v", err)
	}

	// Month 2 (day 31): deposit a fresh $19 (paid=38, spent=19, avail=19, committed=19).
	// FIFO rule must allow Month 2 renewal (eligible = min(38-19, 19) = 19).
	day31 := day1.Add(31 * 24 * time.Hour)
	seedAdditionalPrepaidDeposit(t, store, "acct_fifo", "m2_dep", 19_000_000, day31)
	summary, err := store.GetPlanAccountSummary(ctx, "acct_fifo", day31)
	if err != nil {
		t.Fatalf("GetPlanAccountSummary(day31): %v", err)
	}
	if summary.UncommittedDepositCredits != 19_000_000 {
		t.Fatalf("expected 19_000_000 eligible for Month 2 renewal, got %d", summary.UncommittedDepositCredits)
	}
	if _, err := store.SubscribePlan(ctx, "acct_fifo", "builder", false, day31); err != nil {
		t.Fatalf("Month 2 SubscribePlan(builder) after full spend + fresh deposit failed: %v", err)
	}
	summaryAfter, err := store.GetPlanAccountSummary(ctx, "acct_fifo", day31)
	if err != nil {
		t.Fatalf("GetPlanAccountSummary(after): %v", err)
	}
	if summaryAfter.CommittedCredits != 38_000_000 || summaryAfter.UncommittedDepositCredits != 0 {
		t.Fatalf("expected committed=38M uncommitted=0 after Month 2 renewal, got committed=%d uncommitted=%d", summaryAfter.CommittedCredits, summaryAfter.UncommittedDepositCredits)
	}
}

func TestWholesaleNeverChargesMoreThanNonMember(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	seedAdditionalPrepaidDeposit(t, store, "acct_member", "dep_m", 50_000_000, now)
	seedAdditionalPrepaidDeposit(t, store, "acct_nonmember", "dep_nm", 50_000_000, now)
	if _, err := store.SubscribePlan(ctx, "acct_member", "builder", false, now); err != nil {
		t.Fatalf("SubscribePlan(builder): %v", err)
	}

	// Case 1: Global multiplier 0.5 (500_000 ppm) makes normal PAYG (10k/60k) cheaper than wholesale T2 (14k/105k).
	// Member must pay the exact same 70,000 credits as non-member (never 126,000), and wholesale_applied must be false.
	admit := func(acct, reqID string, mult int64) RoutedHold {
		h, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID:           acct,
			RequestID:           reqID,
			Model:               "deepseek/deepseek-v4.1-flash",
			NormalizedModel:     "deepseek/deepseek-v4.1-flash",
			Funding:             RoutedFundingPrepaid,
			Day:                 "2026-12-08",
			MaxPromptTokens:     1_000_000,
			MaxOutputTokens:     1_000_000,
			PromptRatePerMtok:   20_000,
			CompletionRateMtok:  120_000,
			GlobalMultiplierPPM: mult,
			Now:                 now,
		})
		if err != nil {
			t.Fatalf("AdmitRoutedHold(%s, %s): %v", acct, reqID, err)
		}
		return h
	}

	mHold := admit("acct_member", "req_half_m", 500_000)
	nmHold := admit("acct_nonmember", "req_half_nm", 500_000)
	if mHold.WholesaleApplied {
		t.Fatalf("expected wholesale_applied=false when 0.5x PAYG is cheaper on both legs")
	}
	mCharge, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: mHold.HoldID, PromptTokens: 1_000_000, CompletionTokens: 1_000_000, Now: now})
	if err != nil {
		t.Fatalf("CloseRoutedHold(member): %v", err)
	}
	nmCharge, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: nmHold.HoldID, PromptTokens: 1_000_000, CompletionTokens: 1_000_000, Now: now})
	if err != nil {
		t.Fatalf("CloseRoutedHold(nonmember): %v", err)
	}
	if mCharge.GrossCredits != nmCharge.GrossCredits || mCharge.GrossCredits != 70_000 {
		t.Fatalf("expected member and non-member to both pay 70000 at 0.5x multiplier, got member=%d nonmember=%d", mCharge.GrossCredits, nmCharge.GrossCredits)
	}

	// Case 2: Global multiplier 0.85 (850_000 ppm) makes normal PAYG = 17k in / 102k out vs wholesale T2 = 14k in / 105k out.
	// Member must get the lower of each leg separately: 14k in / 102k out = 116,000 credits (strictly cheaper than both 119k PAYG and 119k wholesale).
	mSplit := admit("acct_member", "req_split_m", 850_000)
	if !mSplit.WholesaleApplied {
		t.Fatalf("expected wholesale_applied=true when wholesale lowers prompt leg")
	}
	if mSplit.PromptRatePerMtok != 14_000 || mSplit.CompletionRateMtok != 102_000 || mSplit.GlobalMultiplierPPM != 1_000_000 {
		t.Fatalf("expected per-leg min rates 14000/102000 @ 1x, got %d/%d @ %d", mSplit.PromptRatePerMtok, mSplit.CompletionRateMtok, mSplit.GlobalMultiplierPPM)
	}
	mSplitCharge, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: mSplit.HoldID, PromptTokens: 1_000_000, CompletionTokens: 1_000_000, Now: now})
	if err != nil {
		t.Fatalf("CloseRoutedHold(split): %v", err)
	}
	if mSplitCharge.GrossCredits != 116_000 {
		t.Fatalf("expected 116000 credits (14k + 102k), got %d", mSplitCharge.GrossCredits)
	}
}

func TestWholesaleFlashUncensoredClampsToPAYGAndActivatesAfterCardUpdate(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	day := "2026-12-14"

	// Load the committed rate-card row for deepseek/deepseek-v4.1-flash-uncensored
	// from the merged signed rate-card.json + billing.routed_rate_card table so this
	// test proves member charges never exceed the committed card on any funding path.
	rawCard, err := os.ReadFile(filepath.Join("..", "..", "..", "catalog", "static", "rate-card.json"))
	if err != nil {
		t.Fatalf("read catalog/static/rate-card.json: %v", err)
	}
	var signedCard struct {
		Rows map[string]struct {
			PromptRatePerMtok     int64 `json:"prompt_rate_per_mtok"`
			CompletionRatePerMtok int64 `json:"completion_rate_per_mtok"`
		} `json:"rows"`
	}
	if err := json.Unmarshal(rawCard, &signedCard); err != nil {
		t.Fatalf("parse catalog/static/rate-card.json: %v", err)
	}
	const modelKey = "deepseek/deepseek-v4.1-flash-uncensored"
	signedRow, ok := signedCard.Rows[modelKey]
	if !ok {
		rawDist, err := os.ReadFile(filepath.Join("..", "..", "dist", "coordinator.yaml"))
		if err != nil {
			t.Fatalf("read coordinator/dist/coordinator.yaml: %v", err)
		}
		var dist struct {
			Billing struct {
				RoutedRateCard config.RoutedRateCard `yaml:"routed_rate_card"`
			} `yaml:"billing"`
		}
		if err := yaml.Unmarshal(rawDist, &dist); err != nil {
			t.Fatalf("parse coordinator/dist/coordinator.yaml: %v", err)
		}
		if routedRow, rok := dist.Billing.RoutedRateCard[modelKey]; rok {
			signedRow.PromptRatePerMtok = routedRow.PromptCreditsPerMtok
			signedRow.CompletionRatePerMtok = routedRow.CompletionCreditsPerMtok
			ok = true
		}
	}
	if !ok || signedRow.PromptRatePerMtok <= 0 || signedRow.CompletionRatePerMtok <= 0 {
		t.Fatalf("missing or invalid committed rate-card row for %s: %+v", modelKey, signedRow)
	}

	// Verify the committed rate-card row sits strictly at or above Starter (T1)
	// and Builder (T2) Malibu Plans rates so member discounts remain active and fail loudly on drift.
	if signedRow.PromptRatePerMtok < 135_000 || signedRow.CompletionRatePerMtok < 510_000 {
		t.Fatalf("rate-card row %d/%d is below Starter Plan T1 rates 135000/510000", signedRow.PromptRatePerMtok, signedRow.CompletionRatePerMtok)
	}
	if signedRow.PromptRatePerMtok < 128_000 || signedRow.CompletionRatePerMtok < 485_000 {
		t.Fatalf("rate-card row %d/%d is below Builder Plan T2 rates 128000/485000", signedRow.PromptRatePerMtok, signedRow.CompletionRatePerMtok)
	}

	seedAdditionalPrepaidDeposit(t, store, "acct_t1", "dep_t1", 50_000_000, now)
	seedAdditionalPrepaidDeposit(t, store, "acct_t2", "dep_t2", 50_000_000, now)
	seedAdditionalPrepaidDeposit(t, store, "acct_payg", "dep_payg", 50_000_000, now)
	seedAllowanceGrant(t, store, "acct_t1_allow", day, 5_000_000)
	seedAdditionalPrepaidDeposit(t, store, "acct_t1_allow", "dep_t1_allow", 9_000_000, now)
	if _, err := store.SubscribePlan(ctx, "acct_t1", "starter", false, now); err != nil {
		t.Fatalf("SubscribePlan(starter): %v", err)
	}
	if _, err := store.SubscribePlan(ctx, "acct_t2", "builder", false, now); err != nil {
		t.Fatalf("SubscribePlan(builder): %v", err)
	}
	if _, err := store.SubscribePlan(ctx, "acct_t1_allow", "starter", false, now); err != nil {
		t.Fatalf("SubscribePlan(starter allow): %v", err)
	}

	admitAndClose := func(acct, reqID, funding string, paygPrompt, paygComp int64) (RoutedHold, RoutedCharge) {
		t.Helper()
		h, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID:           acct,
			RequestID:           reqID,
			Model:               "deepseek/deepseek-v4.1-flash-uncensored",
			NormalizedModel:     "deepseek/deepseek-v4.1-flash-uncensored",
			Funding:             funding,
			Day:                 day,
			MaxPromptTokens:     1_000_000,
			MaxOutputTokens:     1_000_000,
			PromptRatePerMtok:   paygPrompt,
			CompletionRateMtok:  paygComp,
			GlobalMultiplierPPM: 1_000_000,
			Now:                 now,
		})
		if err != nil {
			t.Fatalf("AdmitRoutedHold(%s, %s, %s): %v", acct, reqID, funding, err)
		}
		c, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID:           h.HoldID,
			PromptTokens:     1_000_000,
			CompletionTokens: 1_000_000,
			SettleReason:     "completed",
			Now:              now.Add(time.Second),
		})
		if err != nil {
			t.Fatalf("CloseRoutedHold(%s, %s): %v", acct, reqID, err)
		}
		return h, c
	}

	// Phase 1: PAYG (120k / 480k) below Starter (135k / 510k) and Builder (128k / 485k).
	// Per-leg min(normal, member) clamping guarantees Malibu Plans members pay standard PAYG
	// and never more than non-members across prepaid, auto->prepaid, and allowance paths.
	for _, tc := range []struct {
		acct    string
		reqID   string
		funding string
	}{
		{"acct_t1", "req_clamp_t1", RoutedFundingPrepaid},
		{"acct_t2", "req_clamp_t2", RoutedFundingPrepaid},
		{"acct_t2", "req_clamp_t2_auto", RoutedFundingAuto},
		{"acct_t1_allow", "req_clamp_t1_allow", RoutedFundingAllowance},
		{"acct_payg", "req_clamp_payg", RoutedFundingPrepaid},
	} {
		h, c := admitAndClose(tc.acct, tc.reqID, tc.funding, 120_000, 480_000)
		if h.WholesaleApplied {
			t.Fatalf("%s (%s): expected wholesale_applied=false when PAYG (120k/480k) is lower than plan rates", tc.acct, tc.funding)
		}
		if h.PromptRatePerMtok != 120_000 || h.CompletionRateMtok != 480_000 {
			t.Fatalf("%s (%s): expected clamped PAYG rates 120000/480000, got %d/%d", tc.acct, tc.funding, h.PromptRatePerMtok, h.CompletionRateMtok)
		}
		if c.GrossCredits != 600_000 {
			t.Fatalf("%s (%s): expected 600000 credits (120k + 480k), got %d", tc.acct, tc.funding, c.GrossCredits)
		}
	}

	// Phase 2: v312 PAYG (150k / 550k) activates Starter T1 (135k / 510k) and Builder T2 (128k / 485k)
	// across prepaid and auto->prepaid, while allowance and non-member prepaid settle at 150k / 550k.
	for _, tc := range []struct {
		acct          string
		reqID         string
		funding       string
		wantWholesale bool
		wantPrompt    int64
		wantComp      int64
		wantGross     int64
	}{
		{"acct_t1", "req_v312_t1", RoutedFundingPrepaid, true, 135_000, 510_000, 645_000},
		{"acct_t2", "req_v312_t2", RoutedFundingPrepaid, true, 128_000, 485_000, 613_000},
		{"acct_t2", "req_v312_t2_auto", RoutedFundingAuto, true, 128_000, 485_000, 613_000},
		{"acct_t1_allow", "req_v312_t1_allow", RoutedFundingAllowance, false, 150_000, 550_000, 700_000},
		{"acct_payg", "req_v312_payg", RoutedFundingPrepaid, false, 150_000, 550_000, 700_000},
	} {
		h, c := admitAndClose(tc.acct, tc.reqID, tc.funding, 150_000, 550_000)
		if h.WholesaleApplied != tc.wantWholesale {
			t.Fatalf("%s (%s): expected wholesale_applied=%v, got %v", tc.acct, tc.funding, tc.wantWholesale, h.WholesaleApplied)
		}
		if h.PromptRatePerMtok != tc.wantPrompt || h.CompletionRateMtok != tc.wantComp {
			t.Fatalf("%s (%s): expected rates %d/%d, got %d/%d", tc.acct, tc.funding, tc.wantPrompt, tc.wantComp, h.PromptRatePerMtok, h.CompletionRateMtok)
		}
		if c.GrossCredits != tc.wantGross {
			t.Fatalf("%s (%s): expected %d credits, got %d", tc.acct, tc.funding, tc.wantGross, c.GrossCredits)
		}
	}
}

func TestMalibuPlansAllFourTiersFleetAndRoutedParity(t *testing.T) {
	ctx := context.Background()
	reqLog, store := newRequestAndBillingStores(t)

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	const model = "deepseek/deepseek-v4.1-flash-uncensored"
	baseRate := RateCardEntry{
		PromptCreditsPerMtok:     150_000,
		CompletionCreditsPerMtok: 550_000,
	}
	snapID, err := store.InsertConfigSnapshot(ctx, RewardsConfig{
		GlobalMultiplier: 1.0,
		ProviderShare:    0.90,
		RateCard:         map[string]RateCardEntry{model: baseRate},
	}, now)
	if err != nil {
		t.Fatalf("InsertConfigSnapshot: %v", err)
	}

	tiers := []struct {
		tier          string
		deposit       int64
		wholesaleTier string
		wantPrompt    int64
		wantComp      int64
		wantGross     int64
	}{
		{"starter", 20_000_000, "t1", 135_000, 510_000, 645_000},
		{"builder", 30_000_000, "t2", 128_000, 485_000, 613_000},
		{"pro", 60_000_000, "t2", 128_000, 485_000, 613_000},
		{"max", 160_000_000, "t2", 128_000, 485_000, 613_000},
	}

	promptTok := int64(1_000_000)
	compTok := int64(1_000_000)
	attemptZero := 0

	for _, tc := range tiers {
		acct := "acct_parity_" + tc.tier
		seedAdditionalPrepaidDeposit(t, store, acct, "nonce_"+tc.tier, tc.deposit, now)
		sub, err := store.SubscribePlan(ctx, acct, tc.tier, false, now)
		if err != nil {
			t.Fatalf("SubscribePlan(%s): %v", tc.tier, err)
		}
		if sub.WholesaleTier != tc.wholesaleTier {
			t.Fatalf("%s wholesale_tier = %q, want %q", tc.tier, sub.WholesaleTier, tc.wholesaleTier)
		}

		// 1. Routed lane admission & close.
		hold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID:           acct,
			RequestID:           "req_routed_" + tc.tier,
			Model:               model,
			NormalizedModel:     model,
			Funding:             RoutedFundingPrepaid,
			MaxPromptTokens:     promptTok,
			MaxOutputTokens:     compTok,
			PromptRatePerMtok:   baseRate.PromptCreditsPerMtok,
			CompletionRateMtok:  baseRate.CompletionCreditsPerMtok,
			GlobalMultiplierPPM: globalMultiplierDenom,
			Now:                 now.Add(time.Minute),
		})
		if err != nil {
			t.Fatalf("%s routed admit: %v", tc.tier, err)
		}
		routedClose, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID:           hold.HoldID,
			PromptTokens:     promptTok,
			CompletionTokens: compTok,
			SettleReason:     "completed",
			Now:              now.Add(2 * time.Minute),
		})
		if err != nil {
			t.Fatalf("%s routed close: %v", tc.tier, err)
		}

		// 2. Fleet lane hotpath settlement.
		fleetReqID := "req_fleet_" + tc.tier
		authAcct, err := requestlog.NewAuthenticatedAccount(acct)
		if err != nil {
			t.Fatalf("NewAuthenticatedAccount: %v", err)
		}
		err = store.WriteHotPathForAccount(ctx, reqLog, authAcct, requestlog.Row{
			RequestID:          fleetReqID,
			AttemptN:           &attemptZero,
			ProviderAssignedID: "prov_" + tc.tier,
			Model:              model,
			Status:             200,
			TSUtc:              now.Add(3 * time.Minute),
			PromptTokens:       &promptTok,
			CompletionTokens:   &compTok,
		}, HotPathInput{
			RequestID:          fleetReqID,
			AttemptN:           0,
			ProviderAssignedID: "prov_" + tc.tier,
			ProviderID:         "prov_" + tc.tier,
			Model:              model,
			Status:             200,
			TSUtc:              now.Add(3 * time.Minute),
			PromptTokens:       &promptTok,
			CompletionTokens:   &compTok,
			ConfigSnapshotID:   snapID,
			RateEntry:          baseRate,
			MultiplierPPM:      globalMultiplierDenom,
			ProviderShareBps:   9000,
		})
		if err != nil {
			t.Fatalf("%s fleet WriteHotPathForAccount: %v", tc.tier, err)
		}
		var fleetGross, fleetPromptRate, fleetCompRate int64
		if err := store.db.QueryRowContext(ctx, `
SELECT gross_credits, prompt_rate_per_mtok, completion_rate_per_mtok
  FROM ledger_request_credits WHERE request_id = ?`, fleetReqID).Scan(&fleetGross, &fleetPromptRate, &fleetCompRate); err != nil {
			t.Fatalf("%s query fleet credit: %v", tc.tier, err)
		}

		// Assert exact parity between fleet and routed lanes for this tier.
		if routedClose.GrossCredits != tc.wantGross || fleetGross != tc.wantGross {
			t.Fatalf("%s parity mismatch: routed=%d fleet=%d want=%d", tc.tier, routedClose.GrossCredits, fleetGross, tc.wantGross)
		}
		if fleetPromptRate != tc.wantPrompt || fleetCompRate != tc.wantComp {
			t.Fatalf("%s fleet rates = %d/%d, want %d/%d", tc.tier, fleetPromptRate, fleetCompRate, tc.wantPrompt, tc.wantComp)
		}
		if hold.PromptRatePerMtok != fleetPromptRate || hold.CompletionRateMtok != fleetCompRate {
			t.Fatalf("%s lane rate divergence: routed=%d/%d fleet=%d/%d", tc.tier, hold.PromptRatePerMtok, hold.CompletionRateMtok, fleetPromptRate, fleetCompRate)
		}
	}

	// Non-member on fleet lane still pays full PAYG rate (700_000).
	nonMemberAcct, err := requestlog.NewAuthenticatedAccount("acct_non_member")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.WriteHotPathForAccount(ctx, reqLog, nonMemberAcct, requestlog.Row{
		RequestID:          "req_fleet_payg",
		AttemptN:           &attemptZero,
		ProviderAssignedID: "prov_payg",
		Model:              model,
		Status:             200,
		TSUtc:              now.Add(4 * time.Minute),
		PromptTokens:       &promptTok,
		CompletionTokens:   &compTok,
	}, HotPathInput{
		RequestID:          "req_fleet_payg",
		AttemptN:           0,
		ProviderAssignedID: "prov_payg",
		ProviderID:         "prov_payg",
		Model:              model,
		Status:             200,
		TSUtc:              now.Add(4 * time.Minute),
		PromptTokens:       &promptTok,
		CompletionTokens:   &compTok,
		ConfigSnapshotID:   snapID,
		RateEntry:          baseRate,
		MultiplierPPM:      globalMultiplierDenom,
		ProviderShareBps:   9000,
	}); err != nil {
		t.Fatalf("non-member fleet WriteHotPathForAccount: %v", err)
	}
	var paygGross int64
	if err := store.db.QueryRowContext(ctx, `SELECT gross_credits FROM ledger_request_credits WHERE request_id = 'req_fleet_payg'`).Scan(&paygGross); err != nil {
		t.Fatal(err)
	}
	if paygGross != 700_000 {
		t.Fatalf("non-member fleet gross = %d, want 700000", paygGross)
	}
}

func TestHotPathHardwareClassShareAndLongContextPrefillTier(t *testing.T) {
	ctx := context.Background()
	reqLog, store := newRequestAndBillingStores(t)
	now := time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC)
	const model = "qwen/qwen3.8-27b"
	baseRate := RateCardEntry{
		PromptCreditsPerMtok:     100_000,
		CompletionCreditsPerMtok: 400_000,
	}
	snapID, err := store.InsertConfigSnapshot(ctx, RewardsConfig{
		GlobalMultiplier: 1.0,
		ProviderShare:    0.90,
		RateCard:         map[string]RateCardEntry{model: baseRate},
	}, now)
	if err != nil {
		t.Fatal(err)
	}

	promptLong := int64(100_000) // >= 32_768 -> 1.5x prompt rate (150_000/Mtok)
	comp := int64(50_000)        // 400_000/Mtok unchanged
	attemptZero := 0
	tiers := []config.LongContextPrefillTier{
		{MinPromptTokens: 32_768, PromptMultiplierPPM: 1_500_000},
	}
	shares := map[string]float64{
		config.HardwareClassNVIDIAGPU:  0.85,
		config.HardwareClassTEEEnclave: 0.80,
	}
	// Install via store setters (matching coordinator main.go startup/SIGHUP path).
	store.SetHardwareClassProviderShares(shares)
	store.SetLongContextPrefillTiers(tiers)

	if err := store.WriteHotPath(ctx, reqLog, requestlog.Row{
		RequestID:          "req_hw_long_ctx",
		AttemptN:           &attemptZero,
		ProviderAssignedID: "prov_nv",
		Model:              model,
		Status:             200,
		TSUtc:              now,
		PromptTokens:       &promptLong,
		CompletionTokens:   &comp,
	}, HotPathInput{
		RequestID:          "req_hw_long_ctx",
		AttemptN:           0,
		ProviderAssignedID: "prov_nv",
		ProviderID:         "prov_nv",
		Model:              model,
		Status:             200,
		TSUtc:              now,
		PromptTokens:       &promptLong,
		CompletionTokens:   &comp,
		ConfigSnapshotID:   snapID,
		RateEntry:          baseRate,
		MultiplierPPM:      globalMultiplierDenom,
		ProviderShareBps:   9000,
		HardwareClass:      config.HardwareClassNVIDIAGPU,
	}); err != nil {
		t.Fatalf("WriteHotPath: %v", err)
	}

	var gross, provider, operator, shareBps int64
	if err := store.db.QueryRowContext(ctx, `
SELECT r.gross_credits, r.provider_credits, o.operator_credits, r.provider_share_bps
  FROM ledger_request_credits r
  JOIN ledger_operator_credits o ON o.request_credit_id = r.id
 WHERE r.request_id = 'req_hw_long_ctx'`).Scan(&gross, &provider, &operator, &shareBps); err != nil {
		t.Fatal(err)
	}
	// Prompt: 100k * 150k / 1M = 15,000; Completion: 50k * 400k / 1M = 20,000 -> Gross = 35,000
	// NVIDIA share 85% (8500 bps): Provider = 29,750; Operator = 5,250.
	if gross != 35_000 || provider != 29_750 || operator != 5_250 || shareBps != 8500 {
		t.Fatalf("got gross=%d provider=%d operator=%d shareBps=%d, want 35000/29750/5250/8500", gross, provider, operator, shareBps)
	}

	// Verify routed lane applies identical long-context prefill tier (gross = 35,000).
	seedAdditionalPrepaidDeposit(t, store, "acct_long_routed", "nonce_long_routed", 10_000_000, now)
	hold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct_long_routed",
		RequestID:           "req_routed_long_ctx",
		Model:               model,
		NormalizedModel:     model,
		Funding:             RoutedFundingPrepaid,
		MaxPromptTokens:     promptLong,
		MaxOutputTokens:     comp,
		PromptRatePerMtok:   baseRate.PromptCreditsPerMtok,
		CompletionRateMtok:  baseRate.CompletionCreditsPerMtok,
		GlobalMultiplierPPM: globalMultiplierDenom,
		Now:                 now.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("AdmitRoutedHold(long): %v", err)
	}
	routedClose, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:           hold.HoldID,
		PromptTokens:     promptLong,
		CompletionTokens: comp,
		SettleReason:     "completed",
		Now:              now.Add(2 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CloseRoutedHold(long): %v", err)
	}
	if routedClose.GrossCredits != gross || routedClose.PromptRatePerMtok != 150_000 || hold.BoundCredits != 35_000 {
		t.Fatalf("routed long-context parity mismatch: routed=%d closePromptRate=%d bound=%d fleet=%d", routedClose.GrossCredits, routedClose.PromptRatePerMtok, hold.BoundCredits, gross)
	}

	// Straddling thresholds: MaxPromptTokens >= 32k reserves 1.5x bound, but
	// actual PromptTokens < 32k settles at 1.0x with zero overpayment.
	hold2, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct_long_routed",
		RequestID:           "req_routed_short_actual",
		Model:               model,
		NormalizedModel:     model,
		Funding:             RoutedFundingPrepaid,
		MaxPromptTokens:     promptLong, // 100k (>= 32k) -> reserves 1.5x bound
		MaxOutputTokens:     comp,
		PromptRatePerMtok:   baseRate.PromptCreditsPerMtok,
		CompletionRateMtok:  baseRate.CompletionCreditsPerMtok,
		GlobalMultiplierPPM: globalMultiplierDenom,
		Now:                 now.Add(3 * time.Minute),
	})
	if err != nil {
		t.Fatalf("AdmitRoutedHold(straddle): %v", err)
	}
	if hold2.BoundCredits != 35_000 {
		t.Fatalf("straddle bound = %d, want 35000", hold2.BoundCredits)
	}
	close2, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:           hold2.HoldID,
		PromptTokens:     10_000, // < 32k -> 1.0x actual charge (1,000 prompt + 20,000 comp = 21,000)
		CompletionTokens: comp,
		SettleReason:     "completed",
		Now:              now.Add(4 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CloseRoutedHold(straddle): %v", err)
	}
	if close2.GrossCredits != 21_000 || close2.PromptRatePerMtok != 100_000 {
		t.Fatalf("straddle close = gross %d promptRate %d, want 21000 / 100000", close2.GrossCredits, close2.PromptRatePerMtok)
	}

	// Explicit tee_enclave hardware class resolves 80% (8000 bps) provider share.
	promptShort := int64(10_000)
	if err := store.WriteHotPath(ctx, reqLog, requestlog.Row{
		RequestID:          "req_hw_tee",
		AttemptN:           &attemptZero,
		ProviderAssignedID: "prov_tee",
		Model:              model,
		Status:             200,
		TSUtc:              now.Add(5 * time.Minute),
		PromptTokens:       &promptShort,
		CompletionTokens:   &comp,
	}, HotPathInput{
		RequestID:          "req_hw_tee",
		AttemptN:           0,
		ProviderAssignedID: "prov_tee",
		ProviderID:         "prov_tee",
		Model:              model,
		Status:             200,
		TSUtc:              now.Add(5 * time.Minute),
		PromptTokens:       &promptShort,
		CompletionTokens:   &comp,
		ConfigSnapshotID:   snapID,
		RateEntry:          baseRate,
		MultiplierPPM:      globalMultiplierDenom,
		ProviderShareBps:   9000,
		HardwareClass:      config.HardwareClassTEEEnclave,
	}); err != nil {
		t.Fatalf("WriteHotPath(tee): %v", err)
	}
	var teeShareBps int64
	if err := store.db.QueryRowContext(ctx, `SELECT provider_share_bps FROM ledger_request_credits WHERE request_id = 'req_hw_tee'`).Scan(&teeShareBps); err != nil {
		t.Fatal(err)
	}
	if teeShareBps != 8000 {
		t.Fatalf("tee_enclave provider_share_bps = %d, want 8000", teeShareBps)
	}
}

func TestPlanAccountSummaryHasPaidHistory(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	check := func(acct string, want bool) {
		t.Helper()
		s, err := store.GetPlanAccountSummary(ctx, acct, now)
		if err != nil {
			t.Fatalf("GetPlanAccountSummary(%s): %v", acct, err)
		}
		if s.HasPaidHistory == nil || *s.HasPaidHistory != want {
			t.Fatalf("account %s HasPaidHistory=%v, want %v", acct, s.HasPaidHistory, want)
		}
	}

	// Fresh account: false.
	check("acct_fresh", false)

	// Incomplete Unlimited subscription (no payment settled): false.
	mustExecTest(t, store, `INSERT INTO unlimited_subscriptions (account_id, stripe_customer_id, stripe_subscription_id, mode, status, agents, cancel_at_period_end, trial_end_ms, current_period_start_ms, current_period_end_ms, created_at_utc, updated_at_utc)
		VALUES ('acct_incomplete', 'cus_inc', 'sub_inc', 'trial', 'incomplete', 1, 0, 0, 0, 0, ?, ?)`, now.Format(time.RFC3339), now.Format(time.RFC3339))
	check("acct_incomplete", false)

	// Expired incomplete -> canceled with zero period timestamps: false.
	mustExecTest(t, store, `INSERT INTO unlimited_subscriptions (account_id, stripe_customer_id, stripe_subscription_id, mode, status, agents, cancel_at_period_end, trial_end_ms, current_period_start_ms, current_period_end_ms, created_at_utc, updated_at_utc)
		VALUES ('acct_inc_exp', 'cus_exp', 'sub_exp', 'monthly', 'canceled', 1, 0, 0, 0, 0, ?, ?)`, now.Format(time.RFC3339), now.Format(time.RFC3339))
	check("acct_inc_exp", false)

	// Settled Stripe deposit even after paid_credits refunded back to 0: true.
	mustExecTest(t, store, `INSERT INTO prepaid_stripe_payments (payment_intent_id, account_id, checkout_session_id, source, credited_credits, refunded_credits, created_at_utc, updated_at_utc)
		VALUES ('pi_ref', 'acct_refunded', 'cs_ref', 'checkout', 10000000, 10000000, ?, ?)`, now.Format(time.RFC3339), now.Format(time.RFC3339))
	check("acct_refunded", true)

	// Operator grant Unlimited fee only: false.
	mustExecTest(t, store, `INSERT INTO plan_fee_charges (account_id, tier, event_type, model, price_credits, agents, funding, period_start_ms, period_end_ms, idempotency_key, created_at_utc)
		VALUES ('acct_grant', 'unlimited', 'subscribe', 'glm-5', 0, 1, 'operator_grant', 1000, 2000, 'grant:1', ?)`, now.Format(time.RFC3339))
	check("acct_grant", false)

	// Paid Unlimited fee charge: true.
	mustExecTest(t, store, `INSERT INTO plan_fee_charges (account_id, tier, event_type, model, price_credits, agents, funding, period_start_ms, period_end_ms, idempotency_key, created_at_utc)
		VALUES ('acct_fee', 'unlimited', 'subscribe', 'glm-5', 1000000, 1, 'stripe_subscription', 1000, 2000, 'stripe:1', ?)`, now.Format(time.RFC3339))
	check("acct_fee", true)

	// Real paid balance: true.
	seedAdditionalPrepaidDeposit(t, store, "acct_paid", "dep_p", 5_000_000, now)
	check("acct_paid", true)
}
