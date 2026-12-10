package billing

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

func openTestBillingStore(t *testing.T) *Store {
	t.Helper()
	_, store := newRequestAndBillingStores(t)
	return store
}

func seedPrepaidAccount(t *testing.T, store *Store, accountID string, paidCredits int64) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	_, err := store.BeginPrepaidPayment(ctx, PrepaidPayment{
		Payer:         "0xpayer-" + accountID,
		Nonce:         "0xnonce-" + accountID,
		AccountID:     accountID,
		PayTo:         "0xrecipient",
		AmountCredits: paidCredits,
		FromBlock:     1,
		ValidBefore:   now.Add(time.Hour).Unix(),
	}, now)
	if err != nil {
		t.Fatalf("BeginPrepaidPayment: %v", err)
	}
	if err := store.CreditPrepaidPayment(ctx, "0xpayer-"+accountID, "0xnonce-"+accountID, "0xtx", now); err != nil {
		t.Fatalf("CreditPrepaidPayment: %v", err)
	}
}

func seedAllowanceGrant(t *testing.T, store *Store, accountID, day string, granted int64) {
	t.Helper()
	ctx := context.Background()
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO allowance_refresh_runs (
    day, budget_credits, credits_per_malibu, per_account_cap_credits, stake_source,
    total_stake_units, total_raw_credits, total_granted_credits, scale_ppm, account_count, created_at_utc
) VALUES (?, ?, 1, ?, 'test', 1, ?, ?, 1000000, 1, ?)
ON CONFLICT(day) DO NOTHING`,
		day, granted*10, granted*2, granted, granted, "2026-12-06T00:00:00Z"); err != nil {
		t.Fatalf("insert allowance_refresh_runs: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO allowance_grants (account_id, day, github_user_id, stake_units, raw_credits, granted_credits, created_at_utc)
VALUES (?, ?, 123, 1, ?, ?, ?)`,
		accountID, day, granted, granted, "2026-12-06T00:00:00Z"); err != nil {
		t.Fatalf("insert allowance_grants: %v", err)
	}
}

func TestRoutedBillingJointPrepaidBalanceAndCompatFloor(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

	seedPrepaidAccount(t, store, "acct-prepaid", 500)

	// Hold 300 locally via AdmitPrepaid so 200 remains available.
	d, err := store.AdmitPrepaid(ctx, "acct-prepaid", "local-req-1", "test-model", 300, true, now)
	if err != nil || !d.Held {
		t.Fatalf("AdmitPrepaid local failed: held=%v err=%v", d.Held, err)
	}

	// Attempt routed hold requiring 250 credits (250k prompt * 1000 per mtok = 250).
	_, err = store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct-prepaid",
		RequestID:           "routed-req-over",
		Model:               "deepseek/deepseek-v4.1-flash-uncensored",
		NormalizedModel:     "deepseek/deepseek-v4.1-flash-uncensored",
		Funding:             RoutedFundingPrepaid,
		MaxPromptTokens:     250_000,
		MaxOutputTokens:     0,
		PromptRatePerMtok:   1000,
		CompletionRateMtok:  2000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now,
	})
	if !errors.Is(err, ErrRoutedInsufficientPrepaid) {
		t.Fatalf("expected ErrRoutedInsufficientPrepaid when local+routed exceeds balance, got %v", err)
	}

	// Compat floor remains 7 until a routed hold actually inserts.
	var compatBefore int64
	if err := store.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(contract), 0) FROM billing_compat_floor WHERE id = 1`).Scan(&compatBefore); err != nil {
		t.Fatalf("query compat before: %v", err)
	}
	if compatBefore >= billingCompatContractRoutedBilling {
		t.Fatalf("compatBefore=%d, expected < %d before any routed hold", compatBefore, billingCompatContractRoutedBilling)
	}

	// Routed hold of 200 credits fits.
	hold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct-prepaid",
		RequestID:           "routed-req-ok",
		Model:               "deepseek/deepseek-v4.1-flash-uncensored",
		NormalizedModel:     "deepseek/deepseek-v4.1-flash-uncensored",
		Funding:             RoutedFundingPrepaid,
		MaxPromptTokens:     100_000,
		MaxOutputTokens:     50_000,
		PromptRatePerMtok:   1000,
		CompletionRateMtok:  2000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now,
	})
	if err != nil {
		t.Fatalf("AdmitRoutedHold: %v", err)
	}
	if hold.BoundCredits != 200 {
		t.Fatalf("BoundCredits=%d, want 200", hold.BoundCredits)
	}

	// C1: Duplicate request_id fails closed with ErrRoutedHoldConflict even while active.
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct-prepaid",
		RequestID:           "routed-req-ok",
		Model:               "deepseek/deepseek-v4.1-flash-uncensored",
		NormalizedModel:     "deepseek/deepseek-v4.1-flash-uncensored",
		Funding:             RoutedFundingPrepaid,
		MaxPromptTokens:     100_000,
		MaxOutputTokens:     50_000,
		PromptRatePerMtok:   1000,
		CompletionRateMtok:  2000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now,
	}); !errors.Is(err, ErrRoutedHoldConflict) {
		t.Fatalf("expected ErrRoutedHoldConflict on active duplicate request_id, got %v", err)
	}

	// Compat floor is now 8.
	var compatAfter int64
	if err := store.db.QueryRowContext(ctx, `SELECT contract FROM billing_compat_floor WHERE id = 1`).Scan(&compatAfter); err != nil {
		t.Fatalf("query compat after: %v", err)
	}
	if compatAfter != billingCompatContractRoutedBilling {
		t.Fatalf("compatAfter=%d, want %d", compatAfter, billingCompatContractRoutedBilling)
	}

	// Local AdmitPrepaid sees the active routed hold (300 + 200 = 500 held, 0 available).
	dOver, err := store.AdmitPrepaid(ctx, "acct-prepaid", "local-req-2", "test-model", 10, true, now)
	if err != nil || dOver.Held || !dOver.Short {
		t.Fatalf("expected local AdmitPrepaid Short=true with routed hold active, got %+v err=%v", dOver, err)
	}

	// Close routed hold with actual 50k prompt + 25k completion = 100 credits.
	charge, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:           hold.HoldID,
		PromptTokens:     50_000,
		CompletionTokens: 25_000,
		SettleReason:     "completed",
		Now:              now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("CloseRoutedHold: %v", err)
	}
	if charge.GrossCredits != 100 || charge.ProviderCredits != 0 || charge.ProviderShareBps != 0 || charge.OperatorCredits != 100 || charge.CachedPromptTokens != 0 {
		t.Fatalf("unexpected charge: %+v", charge)
	}

	// Idempotent close returns same charge.
	chargeAgain, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:           hold.HoldID,
		PromptTokens:     1_000,
		CompletionTokens: 1_000,
		SettleReason:     "retry",
		Now:              now.Add(2 * time.Second),
	})
	if err != nil || chargeAgain.ChargeID != charge.ChargeID || chargeAgain.GrossCredits != 100 {
		t.Fatalf("idempotent CloseRoutedHold failed: %+v err=%v", chargeAgain, err)
	}

	// PrepaidBalanceFor reflects 500 paid, 100 spent, 300 local held -> 100 available.
	bal, err := store.PrepaidBalanceFor(ctx, "acct-prepaid")
	if err != nil {
		t.Fatalf("PrepaidBalanceFor: %v", err)
	}
	if bal.SpentCredits != 100 || bal.HeldCredits != 300 || bal.Available() != 100 {
		t.Fatalf("unexpected balance after routed close: %+v", bal)
	}

	// Append-only triggers block UPDATE and DELETE on routed_billing_charges.
	if _, err := store.db.ExecContext(ctx, `UPDATE routed_billing_charges SET gross_credits = 0 WHERE hold_id = ?`, hold.HoldID); err == nil {
		t.Fatal("expected UPDATE trigger to abort")
	}
	if _, err := store.db.ExecContext(ctx, `DELETE FROM routed_billing_charges WHERE hold_id = ?`, hold.HoldID); err == nil {
		t.Fatal("expected DELETE trigger to abort")
	}

	// LookupBuyerReceipt serves gateway_metered metadata view for owning account only.
	view, status, err := store.LookupBuyerReceipt(ctx, "acct-prepaid", "routed-req-ok", false)
	if err != nil || status != http.StatusOK || view.Receipt != "none" || len(view.Attempts) != 1 || view.Attempts[0].SettlementOutcome != "gateway_metered" {
		t.Fatalf("LookupBuyerReceipt unexpected: status=%d err=%v view=%+v", status, err, view)
	}
	if _, statusOther, err := store.LookupBuyerReceipt(ctx, "other-acct", "routed-req-ok", false); err != nil || statusOther != http.StatusForbidden {
		t.Fatalf("expected 403 for non-owner receipt lookup, got status=%d err=%v", statusOther, err)
	}

	// C1: Post-close replay of the same request_id also fails closed with ErrRoutedHoldConflict.
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct-prepaid",
		RequestID:           "routed-req-ok",
		Model:               "deepseek/deepseek-v4.1-flash-uncensored",
		NormalizedModel:     "deepseek/deepseek-v4.1-flash-uncensored",
		Funding:             RoutedFundingPrepaid,
		MaxPromptTokens:     100_000,
		MaxOutputTokens:     50_000,
		PromptRatePerMtok:   1000,
		CompletionRateMtok:  2000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now.Add(3 * time.Second),
	}); !errors.Is(err, ErrRoutedHoldConflict) {
		t.Fatalf("expected ErrRoutedHoldConflict on closed request_id replay, got %v", err)
	}
}

func TestRoutedBillingJointAllowanceBalance(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	day := "2026-12-06"
	seedAllowanceGrant(t, store, "acct-allow", day, 400)

	// Admit a routed hold consuming 250 allowance credits (auto picks allowance).
	hold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct-allow",
		RequestID:           "routed-allow-1",
		Model:               "qwen-4-35b-a3b-uncensored",
		NormalizedModel:     "qwen-4-35b-a3b-uncensored",
		Funding:             RoutedFundingAuto,
		Day:                 day,
		MaxPromptTokens:     250_000,
		MaxOutputTokens:     0,
		PromptRatePerMtok:   1000,
		CompletionRateMtok:  2000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now,
	})
	if err != nil {
		t.Fatalf("AdmitRoutedHold auto: %v", err)
	}
	if hold.Funding != RoutedFundingAllowance || hold.BoundCredits != 250 {
		t.Fatalf("unexpected hold: %+v", hold)
	}

	// Local AdmitAllowance for 200 credits must be refused because 250 of 400 is held.
	d, err := store.AdmitAllowance(ctx, AllowanceAdmission{
		AccountID:    "acct-allow",
		RequestID:    "local-allow-1",
		Day:          day,
		Model:        "test-model",
		BoundCredits: 200,
		Required:     true,
		Now:          now,
	})
	if err != nil {
		t.Fatalf("AdmitAllowance: %v", err)
	}
	if d.Funding != AllowanceFundingRefused {
		t.Fatalf("expected AllowanceFundingRefused, got %q", d.Funding)
	}

	// Close routed hold with UseBound:true charges 250 and leaves 150 available.
	charge, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:       hold.HoldID,
		UseBound:     true,
		SettleReason: "crash_recovery",
		Now:          now.Add(time.Minute),
	})
	if err != nil || charge.GrossCredits != 250 {
		t.Fatalf("CloseRoutedHold UseBound: charge=%+v err=%v", charge, err)
	}

	// CountStaleRoutedHolds is 0 now.
	stale, err := store.CountStaleRoutedHolds(ctx, time.Millisecond, now.Add(2*time.Minute))
	if err != nil || stale != 0 {
		t.Fatalf("CountStaleRoutedHolds=%d err=%v", stale, err)
	}
}

func TestRoutedBillingOverageOptOutDonationZeroBalanceAndReaper(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	day := "2026-12-06"

	// M5: Account with neither prepaid balance nor allowance grant is refused as unsupported.
	_, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct-donation",
		RequestID:           "routed-donation-1",
		Model:               "qwen-4-35b-a3b-uncensored",
		NormalizedModel:     "qwen-4-35b-a3b-uncensored",
		Funding:             RoutedFundingAuto,
		Day:                 day,
		MaxPromptTokens:     100_000,
		MaxOutputTokens:     50_000,
		PromptRatePerMtok:   1000,
		CompletionRateMtok:  2000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now,
	})
	if !errors.Is(err, ErrRoutedBillingUnsupported) {
		t.Fatalf("expected ErrRoutedBillingUnsupported for donation account, got %v", err)
	}

	// H4: Auto funding respects allowanceOverage=false even when prepaid balance exists.
	seedAllowanceGrant(t, store, "acct-optout", day, 100)
	seedPrepaidAccount(t, store, "acct-optout", 5000)
	if err := store.SetAllowanceOverage(ctx, "acct-optout", false, now); err != nil {
		t.Fatalf("SetAllowanceOverage: %v", err)
	}
	_, err = store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct-optout",
		RequestID:           "routed-optout-1",
		Model:               "qwen-4-35b-a3b-uncensored",
		NormalizedModel:     "qwen-4-35b-a3b-uncensored",
		Funding:             RoutedFundingAuto,
		Day:                 day,
		MaxPromptTokens:     200_000,
		MaxOutputTokens:     0,
		PromptRatePerMtok:   1000,
		CompletionRateMtok:  2000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now,
	})
	if !errors.Is(err, ErrRoutedAllowanceExhausted) {
		t.Fatalf("expected ErrRoutedAllowanceExhausted when overage=false, got %v", err)
	}

	// H4: Zero available prepaid balance cannot admit even tiny/0-credit requests.
	seedPrepaidAccount(t, store, "acct-zero", 10)
	if _, err := store.AdmitPrepaid(ctx, "acct-zero", "local-drain", "m", 10, true, now); err != nil {
		t.Fatalf("AdmitPrepaid drain: %v", err)
	}
	_, err = store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct-zero",
		RequestID:           "routed-zero-1",
		Model:               "qwen-4-35b-a3b-uncensored",
		NormalizedModel:     "qwen-4-35b-a3b-uncensored",
		Funding:             RoutedFundingPrepaid,
		Day:                 day,
		MaxPromptTokens:     10,
		MaxOutputTokens:     10,
		PromptRatePerMtok:   1,
		CompletionRateMtok:  1,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now,
	})
	if !errors.Is(err, ErrRoutedInsufficientPrepaid) {
		t.Fatalf("expected ErrRoutedInsufficientPrepaid when available <= 0, got %v", err)
	}

	// H4: ReapStaleRoutedHolds closes abandoned holds at BoundCredits.
	seedPrepaidAccount(t, store, "acct-reap", 1000)
	staleHold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct-reap",
		RequestID:           "routed-stale-1",
		Model:               "qwen-4-35b-a3b-uncensored",
		NormalizedModel:     "qwen-4-35b-a3b-uncensored",
		Funding:             RoutedFundingPrepaid,
		Day:                 day,
		MaxPromptTokens:     100_000,
		MaxOutputTokens:     50_000,
		PromptRatePerMtok:   1000,
		CompletionRateMtok:  2000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now,
	})
	if err != nil {
		t.Fatalf("AdmitRoutedHold stale: %v", err)
	}
	reaped, err := store.ReapStaleRoutedHolds(ctx, 10*time.Minute, 10, now.Add(20*time.Minute))
	if err != nil || reaped != 1 {
		t.Fatalf("ReapStaleRoutedHolds got reaped=%d err=%v, want 1", reaped, err)
	}
	charge, ok, err := store.LookupRoutedBillingCharge(ctx, staleHold.RequestID)
	if err != nil || !ok || charge.GrossCredits != 200 || charge.SettleReason != "stale_hold_reaped" {
		t.Fatalf("reaped charge mismatch: ok=%v err=%v charge=%+v", ok, err, charge)
	}

	// R2-L4: Zero remaining allowance skips allowance tier in RoutedFundingAuto (falls back to prepaid if overage=true, else ErrRoutedAllowanceExhausted).
	seedAllowanceGrant(t, store, "acct-zero-allow", day, 100)
	if err := store.SetAllowanceOverage(ctx, "acct-zero-allow", false, now); err != nil {
		t.Fatalf("SetAllowanceOverage: %v", err)
	}
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct-zero-allow",
		RequestID:           "routed-drain-allow",
		Model:               "qwen-4-35b-a3b-uncensored",
		NormalizedModel:     "qwen-4-35b-a3b-uncensored",
		Funding:             RoutedFundingAuto,
		Day:                 day,
		MaxPromptTokens:     100_000,
		MaxOutputTokens:     0,
		PromptRatePerMtok:   1000,
		CompletionRateMtok:  2000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now,
	}); err != nil {
		t.Fatalf("AdmitRoutedHold drain allowance: %v", err)
	}
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct-zero-allow",
		RequestID:           "routed-zero-allow-exhausted",
		Model:               "qwen-4-35b-a3b-uncensored",
		NormalizedModel:     "qwen-4-35b-a3b-uncensored",
		Funding:             RoutedFundingAuto,
		Day:                 day,
		MaxPromptTokens:     10_000,
		MaxOutputTokens:     0,
		PromptRatePerMtok:   1,
		CompletionRateMtok:  1,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now,
	}); !errors.Is(err, ErrRoutedAllowanceExhausted) {
		t.Fatalf("expected ErrRoutedAllowanceExhausted when remaining allowance is 0, got %v", err)
	}
	seedPrepaidAccount(t, store, "acct-zero-allow", 50)
	if err := store.SetAllowanceOverage(ctx, "acct-zero-allow", true, now); err != nil {
		t.Fatalf("SetAllowanceOverage true: %v", err)
	}
	fallbackHold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct-zero-allow",
		RequestID:           "routed-zero-allow-fallback",
		Model:               "qwen-4-35b-a3b-uncensored",
		NormalizedModel:     "qwen-4-35b-a3b-uncensored",
		Funding:             RoutedFundingAuto,
		Day:                 day,
		MaxPromptTokens:     10_000,
		MaxOutputTokens:     0,
		PromptRatePerMtok:   1000,
		CompletionRateMtok:  2000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now,
	})
	if err != nil || fallbackHold.Funding != RoutedFundingPrepaid {
		t.Fatalf("expected fallback to prepaid when remaining allowance is 0 and overage=true, got hold=%+v err=%v", fallbackHold, err)
	}
}

func TestRoutedBillingMigrationPreservesRowsTriggersAndIndices(t *testing.T) {
	ctx := context.Background()
	reqStore, _ := newRequestAndBillingStores(t)
	db := reqStore.DB()

	legacyDDL := `
DROP TABLE IF EXISTS routed_billing_charges;
DROP TABLE IF EXISTS routed_holds;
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
    wholesale_applied INTEGER NOT NULL DEFAULT 0 CHECK(wholesale_applied IN (0,1)),
    status TEXT NOT NULL CHECK(status IN ('active','closed')),
    created_at TEXT NOT NULL,
    closed_at TEXT NULL
);
CREATE INDEX idx_routed_holds_account_status ON routed_holds(account_id, status, funding, day);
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
    wholesale_applied INTEGER NOT NULL DEFAULT 0 CHECK(wholesale_applied IN (0,1)),
    provider_share_bps INTEGER NOT NULL DEFAULT 0 CHECK(provider_share_bps = 0),
    gross_credits INTEGER NOT NULL CHECK(gross_credits >= 0),
    provider_credits INTEGER NOT NULL DEFAULT 0 CHECK(provider_credits = 0),
    operator_credits INTEGER NOT NULL CHECK(operator_credits = gross_credits),
    settle_reason TEXT NOT NULL,
    charged_at TEXT NOT NULL
);
CREATE INDEX idx_routed_charges_account ON routed_billing_charges(account_id, funding, day);
CREATE INDEX idx_routed_charges_charged_at ON routed_billing_charges(charged_at);
CREATE TRIGGER routed_billing_charges_no_update
BEFORE UPDATE ON routed_billing_charges BEGIN SELECT RAISE(ABORT, 'routed_billing_charges is append-only'); END;
CREATE TRIGGER routed_billing_charges_no_delete
BEFORE DELETE ON routed_billing_charges BEGIN SELECT RAISE(ABORT, 'routed_billing_charges is append-only'); END;
INSERT INTO routed_holds (
    hold_id, account_id, request_id, model, normalized_model, funding, day,
    max_prompt_tokens, max_output_tokens, bound_credits,
    prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm,
    wholesale_applied, status, created_at, closed_at
) VALUES
    ('rh_old_1', 'acct_m1', 'req_m1', 'm1', 'm1', 'prepaid', '2026-12-08', 1000, 500, 100, 2000, 4000, 1000000, 0, 'closed', '2026-12-08T00:00:00Z', '2026-12-08T00:01:00Z'),
    ('rh_old_2', 'acct_m2', 'req_m2', 'm2', 'm2', 'prepaid', '2026-12-08', 2000, 500, 200, 3000, 6000, 1000000, 0, 'closed', '2026-12-08T00:02:00Z', '2026-12-08T00:03:00Z');
INSERT INTO routed_billing_charges (
    charge_id, hold_id, request_id, account_id, model, normalized_model, funding, day,
    prompt_tokens, completion_tokens, cached_prompt_tokens,
    prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm,
    wholesale_applied, provider_share_bps, gross_credits, provider_credits, operator_credits,
    settle_reason, charged_at
) VALUES
    (7, 'rh_old_1', 'req_m1', 'acct_m1', 'm1', 'm1', 'prepaid', '2026-12-08', 1000, 200, 0, 2000, 4000, 1000000, 0, 0, 3, 0, 3, 'completed', '2026-12-08T00:01:00Z'),
    (42, 'rh_old_2', 'req_m2', 'acct_m2', 'm2', 'm2', 'prepaid', '2026-12-08', 2000, 300, 0, 3000, 6000, 1000000, 0, 0, 8, 0, 8, 'completed', '2026-12-08T00:03:00Z');
`
	if _, err := db.ExecContext(ctx, legacyDDL); err != nil {
		t.Fatalf("seed legacy routed tables: %v", err)
	}

	store, err := NewStore(db)
	if err != nil {
		t.Fatalf("NewStore(first migration): %v", err)
	}
	// Idempotent re-run must succeed with zero changes.
	if _, err := NewStore(db); err != nil {
		t.Fatalf("NewStore(second idempotent migration): %v", err)
	}

	// Existing rows and primary keys (7, 42) must be preserved 100%.
	c1, ok1, err := store.LookupRoutedBillingCharge(ctx, "req_m1")
	if err != nil || !ok1 || c1.ChargeID != 7 || c1.GrossCredits != 3 || c1.PromptCacheHitRatePerMtok != 2000 {
		t.Fatalf("migrated row 1 mismatch: ok=%v err=%v c=%+v", ok1, err, c1)
	}
	c2, ok2, err := store.LookupRoutedBillingCharge(ctx, "req_m2")
	if err != nil || !ok2 || c2.ChargeID != 42 || c2.GrossCredits != 8 || c2.PromptCacheHitRatePerMtok != 3000 {
		t.Fatalf("migrated row 2 mismatch: ok=%v err=%v c=%+v", ok2, err, c2)
	}

	// Indices and append-only triggers must be restored.
	for _, idx := range []string{"idx_routed_charges_account", "idx_routed_charges_charged_at"} {
		var name string
		if err := db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type='index' AND name=?`, idx).Scan(&name); err != nil {
			t.Fatalf("missing index %s after migration: %v", idx, err)
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE routed_billing_charges SET gross_credits = 0 WHERE charge_id = 7`); err == nil {
		t.Fatal("expected UPDATE trigger to abort after migration")
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM routed_billing_charges WHERE charge_id = 42`); err == nil {
		t.Fatal("expected DELETE trigger to abort after migration")
	}

	// AUTOINCREMENT must continue above max(charge_id)=42 and allow cached_prompt_tokens > 0.
	seedPrepaidAccount(t, store, "acct_m3", 1000)
	now := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	h3, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:                 "acct_m3",
		RequestID:                 "req_m3",
		Model:                     "m3",
		NormalizedModel:           "m3",
		Funding:                   RoutedFundingPrepaid,
		MaxPromptTokens:           1_000_000,
		MaxOutputTokens:           0,
		PromptRatePerMtok:         1000,
		PromptCacheHitRatePerMtok: 100,
		CompletionRateMtok:        2000,
		GlobalMultiplierPPM:       1_000_000,
		Now:                       now,
	})
	if err != nil {
		t.Fatalf("AdmitRoutedHold post-migration: %v", err)
	}
	c3, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:             h3.HoldID,
		PromptTokens:       1_000_000,
		CachedPromptTokens: 900_000,
		CompletionTokens:   0,
		SettleReason:       "completed",
		Now:                now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("CloseRoutedHold post-migration: %v", err)
	}
	if c3.ChargeID <= 42 {
		t.Fatalf("expected ChargeID > 42 after migration, got %d", c3.ChargeID)
	}
	if c3.CachedPromptTokens != 900_000 || c3.GrossCredits != 190 {
		t.Fatalf("unexpected post-migration cached charge: %+v", c3)
	}

	// CHECK constraint must still reject cached_prompt_tokens > prompt_tokens.
	if _, err := db.ExecContext(ctx, `
INSERT INTO routed_billing_charges (
    hold_id, request_id, account_id, model, normalized_model, funding, day,
    prompt_tokens, completion_tokens, cached_prompt_tokens,
    prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm,
    wholesale_applied, provider_share_bps, gross_credits, provider_credits, operator_credits,
    settle_reason, charged_at
) VALUES ('rh_bad', 'req_bad', 'acct_m3', 'm3', 'm3', 'prepaid', '2026-12-09', 100, 0, 101, 1000, 100, 2000, 1000000, 0, 0, 1, 0, 1, 'completed', '2026-12-09T00:00:00Z')`); err == nil {
		t.Fatal("expected CHECK constraint to reject cached_prompt_tokens > prompt_tokens")
	}
}

func TestRoutedBillingPromptCacheDiscountAndFallbacks(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	seedPrepaidAccount(t, store, "acct-cache", 10_000)

	// 90% cache-hit discount math: 1,000,000 prompt tokens, 900,000 cached at 100/Mtok,
	// 100,000 uncached at 1000/Mtok, 50,000 completion at 2000/Mtok, 1.25x multiplier.
	// Bound uses full uncached prompt: (1_000_000*1000 + 50_000*2000) * 1.25 / 1e6 = 1375.
	// Settled uses cached discount: (100_000*1000 + 900_000*100 + 50_000*2000) * 1.25 / 1e6 = 290 * 1.25 = 362.5 -> ceil = 363.
	h1, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:                 "acct-cache",
		RequestID:                 "req-cache-90pct",
		Model:                     "anthropic/claude-sonnet-5.5",
		NormalizedModel:           "anthropic/claude-sonnet-5.5",
		Funding:                   RoutedFundingPrepaid,
		MaxPromptTokens:           1_000_000,
		MaxOutputTokens:           50_000,
		PromptRatePerMtok:         1000,
		PromptCacheHitRatePerMtok: 100,
		CompletionRateMtok:        2000,
		GlobalMultiplierPPM:       1_250_000,
		Now:                       now,
	})
	if err != nil {
		t.Fatalf("AdmitRoutedHold: %v", err)
	}
	if h1.BoundCredits != 1375 || h1.PromptCacheHitRatePerMtok != 100 {
		t.Fatalf("unexpected hold: %+v", h1)
	}
	c1, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:             h1.HoldID,
		PromptTokens:       1_000_000,
		CachedPromptTokens: 900_000,
		CompletionTokens:   50_000,
		SettleReason:       "completed",
		Now:                now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("CloseRoutedHold: %v", err)
	}
	if c1.GrossCredits != 363 || c1.CachedPromptTokens != 900_000 || c1.PromptCacheHitRatePerMtok != 100 {
		t.Fatalf("unexpected 90%% cache charge: %+v", c1)
	}

	// Fallback to prompt_rate_per_mtok when prompt_cache_hit_rate_per_mtok == 0.
	h2, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:                 "acct-cache",
		RequestID:                 "req-cache-zero-rate",
		Model:                     "deepseek/deepseek-v4.1-flash",
		NormalizedModel:           "deepseek/deepseek-v4.1-flash",
		Funding:                   RoutedFundingPrepaid,
		MaxPromptTokens:           1_000_000,
		MaxOutputTokens:           0,
		PromptRatePerMtok:         1000,
		PromptCacheHitRatePerMtok: 0,
		CompletionRateMtok:        2000,
		GlobalMultiplierPPM:       1_000_000,
		Now:                       now,
	})
	if err != nil {
		t.Fatalf("AdmitRoutedHold zero cache rate: %v", err)
	}
	if h2.PromptCacheHitRatePerMtok != 1000 {
		t.Fatalf("expected fallback cache rate 1000, got %d", h2.PromptCacheHitRatePerMtok)
	}
	c2, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:             h2.HoldID,
		PromptTokens:       1_000_000,
		CachedPromptTokens: 800_000,
		CompletionTokens:   0,
		SettleReason:       "completed",
		Now:                now.Add(2 * time.Second),
	})
	if err != nil {
		t.Fatalf("CloseRoutedHold zero cache rate: %v", err)
	}
	if c2.GrossCredits != 1000 || c2.PromptCacheHitRatePerMtok != 1000 {
		t.Fatalf("expected full uncached charge 1000 when cache rate == 0, got %+v", c2)
	}

	// Adversarial: cache_rate > prompt_rate clamps to prompt_rate; cached < 0 clamps to 0;
	// cached > prompt clamps to prompt.
	h3, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:                 "acct-cache",
		RequestID:                 "req-cache-adversarial-rate",
		Model:                     "gpt-6.2-astra",
		NormalizedModel:           "gpt-6.2-astra",
		Funding:                   RoutedFundingPrepaid,
		MaxPromptTokens:           1_000_000,
		MaxOutputTokens:           0,
		PromptRatePerMtok:         1000,
		PromptCacheHitRatePerMtok: 5000,
		CompletionRateMtok:        2000,
		GlobalMultiplierPPM:       1_000_000,
		Now:                       now,
	})
	if err != nil {
		t.Fatalf("AdmitRoutedHold adversarial rate: %v", err)
	}
	if h3.PromptCacheHitRatePerMtok != 1000 {
		t.Fatalf("expected cache rate > prompt rate clamped to 1000, got %d", h3.PromptCacheHitRatePerMtok)
	}
	c3, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:             h3.HoldID,
		PromptTokens:       500_000,
		CachedPromptTokens: -42,
		CompletionTokens:   0,
		SettleReason:       "completed",
		Now:                now.Add(3 * time.Second),
	})
	if err != nil || c3.CachedPromptTokens != 0 || c3.GrossCredits != 500 {
		t.Fatalf("expected negative cached clamped to 0 (gross=500), got %+v err=%v", c3, err)
	}

	h4, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:                 "acct-cache",
		RequestID:                 "req-cache-over-prompt",
		Model:                     "gpt-6.2-astra",
		NormalizedModel:           "gpt-6.2-astra",
		Funding:                   RoutedFundingPrepaid,
		MaxPromptTokens:           1_000_000,
		MaxOutputTokens:           0,
		PromptRatePerMtok:         1000,
		PromptCacheHitRatePerMtok: 100,
		CompletionRateMtok:        2000,
		GlobalMultiplierPPM:       1_000_000,
		Now:                       now,
	})
	if err != nil {
		t.Fatalf("AdmitRoutedHold over-prompt: %v", err)
	}
	c4, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:             h4.HoldID,
		PromptTokens:       500_000,
		CachedPromptTokens: 999_999,
		CompletionTokens:   0,
		SettleReason:       "completed",
		Now:                now.Add(4 * time.Second),
	})
	if err != nil || c4.CachedPromptTokens != 500_000 || c4.GrossCredits != 50 {
		t.Fatalf("expected cached > prompt clamped to 500_000 (gross=50), got %+v err=%v", c4, err)
	}
}
