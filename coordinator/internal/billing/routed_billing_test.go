package billing

import (
	"context"
	"database/sql"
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

	// M5: Account with neither prepaid balance nor allowance grant returns insufficient prepaid (402).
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
	if !errors.Is(err, ErrRoutedInsufficientPrepaid) {
		t.Fatalf("expected ErrRoutedInsufficientPrepaid for unfunded account, got %v", err)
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

func TestRoutedBillingBalanceClampOutputTokens(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	// 1. GPT-6.2 Astra scenario: $1.00 available (1_000_000 credits), 10k prompt bound,
	// 128k default max output, $3.99/$19.99 per Mtok. Without ClampOutputTokens -> 402;
	// with ClampOutputTokens=true -> admits with clamped MaxOutputTokens and BoundCredits <= 1_000_000.
	seedPrepaidAccount(t, store, "acct-gpt", 1_000_000)
	gptAdm := RoutedHoldAdmission{
		AccountID:           "acct-gpt",
		RequestID:           "req-gpt-unclamped",
		Model:               "openai/gpt-6.2-astra",
		NormalizedModel:     "gpt-6.2-astra",
		Funding:             RoutedFundingPrepaid,
		MaxPromptTokens:     10_000,
		MaxOutputTokens:     128_000,
		PromptRatePerMtok:   3_990_000,
		CompletionRateMtok:  19_990_000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now,
	}
	if _, err := store.AdmitRoutedHold(ctx, gptAdm); !errors.Is(err, ErrRoutedInsufficientPrepaid) {
		t.Fatalf("expected ErrRoutedInsufficientPrepaid without ClampOutputTokens, got %v", err)
	}

	gptAdm.RequestID = "req-gpt-clamped"
	gptAdm.ClampOutputTokens = true
	hold, err := store.AdmitRoutedHold(ctx, gptAdm)
	if err != nil {
		t.Fatalf("AdmitRoutedHold with ClampOutputTokens: %v", err)
	}
	// (1_000_000 - 10_000 * 3.99) / 19.99 = 960_100 / 19.99 = 48_029.014 -> 48_029.
	if hold.MaxOutputTokens != 48_029 {
		t.Fatalf("clamped MaxOutputTokens=%d, want 48029", hold.MaxOutputTokens)
	}
	if hold.BoundCredits <= 0 || hold.BoundCredits > 1_000_000 {
		t.Fatalf("clamped BoundCredits=%d out of range (0, 1_000_000]", hold.BoundCredits)
	}
	// Close with completion tokens exceeding clamped bound clamps to hold.MaxOutputTokens
	// and caps gross_credits <= hold.BoundCredits.
	charge, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:           hold.HoldID,
		PromptTokens:     5_000,
		CompletionTokens: 60_000,
		SettleReason:     "completed",
		Now:              now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("CloseRoutedHold: %v", err)
	}
	if charge.CompletionTokens != hold.MaxOutputTokens || charge.GrossCredits > hold.BoundCredits {
		t.Fatalf("close did not respect clamped output bound: charge=%+v hold=%+v", charge, hold)
	}

	// 2. Prompt + video alone exceeding balance still fails closed.
	seedPrepaidAccount(t, store, "acct-prompt-over", 10_000)
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct-prompt-over",
		RequestID:           "req-prompt-over",
		Model:               "openai/gpt-6.2-astra",
		NormalizedModel:     "gpt-6.2-astra",
		Funding:             RoutedFundingPrepaid,
		MaxPromptTokens:     10_000, // costs 39_900 > 10_000 balance
		MaxOutputTokens:     128_000,
		ClampOutputTokens:   true,
		PromptRatePerMtok:   3_990_000,
		CompletionRateMtok:  19_990_000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now,
	}); !errors.Is(err, ErrRoutedInsufficientPrepaid) {
		t.Fatalf("prompt exceeding balance must fail ErrRoutedInsufficientPrepaid, got %v", err)
	}
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct-prompt-over",
		RequestID:           "req-video-over",
		Model:               "google/gemini-2.5-pro",
		NormalizedModel:     "google/gemini-2.5-pro",
		Funding:             RoutedFundingPrepaid,
		MaxPromptTokens:     100,
		MaxOutputTokens:     1000,
		ClampOutputTokens:   true,
		PromptRatePerMtok:   1_000_000,
		CompletionRateMtok:  1_000_000,
		GlobalMultiplierPPM: 1_000_000,
		VideoPricingMode:    "per_second",
		VideoMaxUnits:       10,
		VideoUnitRate:       1_000, // 10_000 == entire balance, leaving 0 for text
		Now:                 now,
	}); !errors.Is(err, ErrRoutedInsufficientPrepaid) {
		t.Fatalf("video consuming entire balance must fail ErrRoutedInsufficientPrepaid, got %v", err)
	}

	// 3. Affordable output < minRoutedClampedOutputTokens (64) fails closed.
	seedPrepaidAccount(t, store, "acct-below-floor", 1_000)
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct-below-floor",
		RequestID:           "req-below-floor",
		Model:               "openai/gpt-6.2-astra",
		NormalizedModel:     "gpt-6.2-astra",
		Funding:             RoutedFundingPrepaid,
		MaxPromptTokens:     10,
		MaxOutputTokens:     128_000,
		ClampOutputTokens:   true,
		PromptRatePerMtok:   3_990_000,
		CompletionRateMtok:  19_990_000, // 64 tokens = 1280 > 960 remaining
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now,
	}); !errors.Is(err, ErrRoutedInsufficientPrepaid) {
		t.Fatalf("affordable < 64 output tokens must fail ErrRoutedInsufficientPrepaid, got %v", err)
	}

	// 4. Tiny explicit MaxOutputTokens <= 64 that exceeds balance is never clamped below requested.
	seedPrepaidAccount(t, store, "acct-tiny-explicit", 500)
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct-tiny-explicit",
		RequestID:           "req-tiny-explicit",
		Model:               "openai/gpt-6.2-astra",
		NormalizedModel:     "gpt-6.2-astra",
		Funding:             RoutedFundingPrepaid,
		MaxPromptTokens:     10,
		MaxOutputTokens:     40, // costs 40 + 800 = 840 > 500
		ClampOutputTokens:   true,
		PromptRatePerMtok:   3_990_000,
		CompletionRateMtok:  19_990_000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now,
	}); !errors.Is(err, ErrRoutedInsufficientPrepaid) {
		t.Fatalf("explicit MaxOutputTokens <= 64 over balance must fail ErrRoutedInsufficientPrepaid, got %v", err)
	}

	// 5. Zero balance or Stripe dispute-frozen account fails closed even with ClampOutputTokens=true.
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID:          "evt_clamp_disp_credit",
		EventType:        "payment_intent.succeeded",
		PaymentIntentID:  "pi_clamp_disp",
		AccountID:        "acct-clamp-frozen",
		StripeCustomerID: "cus_clamp_disp",
		AmountCredits:    10_000_000,
	}, now); err != nil {
		t.Fatalf("CreditStripeDeposit: %v", err)
	}
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_clamp_disp_1", "dp_clamp_1", "pi_clamp_disp", 5_000_000, now); err != nil {
		t.Fatalf("ApplyStripeDisputeCreated: %v", err)
	}
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct-clamp-frozen",
		RequestID:           "req-clamp-frozen",
		Model:               "openai/gpt-6.2-astra",
		NormalizedModel:     "gpt-6.2-astra",
		Funding:             RoutedFundingPrepaid,
		MaxPromptTokens:     100,
		MaxOutputTokens:     1000,
		ClampOutputTokens:   true,
		PromptRatePerMtok:   3_990_000,
		CompletionRateMtok:  19_990_000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now,
	}); !errors.Is(err, ErrRoutedInsufficientPrepaid) {
		t.Fatalf("dispute-frozen account must fail ErrRoutedInsufficientPrepaid, got %v", err)
	}

	// 6. Wholesale member rates + promo credits + StripeFunded recomputed from clamped bound.
	// Deposit $9 USDC (9_000_000) to unlock starter (t1) wholesale rates, spend $8.5M via
	// a Stripe-backed account or drain down to 100k USDC + 50k promo (150k available).
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID:          "evt_ws_stripe",
		EventType:        "payment_intent.succeeded",
		PaymentIntentID:  "pi_ws_stripe",
		AccountID:        "acct-ws-clamp",
		StripeCustomerID: "cus_ws_clamp",
		AmountCredits:    9_000_000,
	}, now); err != nil {
		t.Fatalf("CreditStripeDeposit ws: %v", err)
	}
	if _, err := store.SubscribePlan(ctx, "acct-ws-clamp", "starter", false, now); err != nil {
		t.Fatalf("SubscribePlan starter: %v", err)
	}
	// Drain $8,900,000 of the $9M Stripe deposit so 100,000 Stripe USDC remains, plus 50,000 promo.
	drainHold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct-ws-clamp",
		RequestID:           "req-ws-drain",
		Model:               "other-model",
		NormalizedModel:     "other-model",
		Funding:             RoutedFundingPrepaid,
		MaxPromptTokens:     8_900_000,
		MaxOutputTokens:     0,
		PromptRatePerMtok:   1_000_000,
		CompletionRateMtok:  1_000_000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now,
	})
	if err != nil {
		t.Fatalf("drain hold: %v", err)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID: drainHold.HoldID, PromptTokens: 8_900_000, SettleReason: "completed", Now: now,
	}); err != nil {
		t.Fatalf("drain close: %v", err)
	}
	if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := grantPromoCreditsTx(ctx, conn, "acct-ws-clamp", "admin_grant", 50_000, "ws-clamp-promo", "{}", now)
		return err
	}); err != nil {
		t.Fatalf("grantPromoCreditsTx: %v", err)
	}
	// t1 wholesale rates for qwen-4-35b-a3b-uncensored: 95_000 prompt / 450_000 completion (list 120_000 / 720_000).
	// Available = 150_000 (100k Stripe USDC + 50k promo).
	// List rates for 100k prompt + 500k output would exceed; clamped under wholesale (95k/450k):
	// (150_000 - 100_000 * 0.095) / 0.45 = 140_500 / 0.45 = 312_222 output tokens.
	wsHold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct-ws-clamp",
		RequestID:           "req-ws-clamped",
		Model:               "qwen-4-35b-a3b-uncensored",
		NormalizedModel:     "qwen-4-35b-a3b-uncensored",
		Funding:             RoutedFundingPrepaid,
		MaxPromptTokens:     100_000,
		MaxOutputTokens:     500_000,
		ClampOutputTokens:   true,
		PromptRatePerMtok:   120_000,
		CompletionRateMtok:  720_000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now,
	})
	if err != nil {
		t.Fatalf("wholesale clamped admit: %v", err)
	}
	if !wsHold.WholesaleApplied || wsHold.MaxOutputTokens != 312_222 {
		t.Fatalf("wholesale clamp mismatch: %+v (want WholesaleApplied=true MaxOutputTokens=312222)", wsHold)
	}
	if wsHold.BoundCredits != 150_000 || wsHold.PromoBoundCredits != 50_000 || !wsHold.StripeFunded {
		t.Fatalf("promo/stripe recomputation mismatch: %+v", wsHold)
	}
}

func TestRoutedBillingAutoAllowanceKeyBudgetAndCancelByRequestID(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 15, 13, 0, 0, 0, time.UTC)
	day := now.Format("2006-01-02")

	// 1. Auto funding prefers clamping within remaining stake allowance over prepaid USDC.
	seedAllowanceGrant(t, store, "acct-auto-allow", day, 500_000)
	seedPrepaidAccount(t, store, "acct-auto-allow", 500_000)
	// Prompt = 10k * 1.0 = 10k; unclamped output = 100k * 10.0 = 1M (bound = 1.01M > 500k allowance).
	// Clamped against 500k allowance: (500_000 - 10_000) / 10 = 49_000 output tokens.
	hAuto, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-auto-allow", RequestID: "req-auto-allow",
		Model: "openai/gpt-6.2-astra", NormalizedModel: "gpt-6.2-astra",
		Funding: RoutedFundingAuto, Day: day,
		MaxPromptTokens: 10_000, MaxOutputTokens: 100_000, ClampOutputTokens: true,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 10_000_000, GlobalMultiplierPPM: 1_000_000,
		Now: now,
	})
	if err != nil {
		t.Fatalf("auto allowance clamp: %v", err)
	}
	if hAuto.Funding != RoutedFundingAllowance || hAuto.MaxOutputTokens != 49_000 || hAuto.BoundCredits != 500_000 {
		t.Fatalf("unexpected auto allowance hold: %+v", hAuto)
	}
	if bal, _ := store.PrepaidBalanceFor(ctx, "acct-auto-allow"); bal.Available() != 500_000 {
		t.Fatalf("prepaid USDC must remain untouched, got %d", bal.Available())
	}

	// 1b. Auto + ClampOutputTokens when prepaid CAN fund the full unclamped request
	// stays on prepaid unclamped (does not truncate into smaller stake allowance).
	seedAllowanceGrant(t, store, "acct-auto-fullpre", day, 500_000)
	seedPrepaidAccount(t, store, "acct-auto-fullpre", 2_000_000)
	hAutoPre, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-auto-fullpre", RequestID: "req-auto-fullpre",
		Model: "openai/gpt-6.2-astra", NormalizedModel: "gpt-6.2-astra",
		Funding: RoutedFundingAuto, Day: day,
		MaxPromptTokens: 10_000, MaxOutputTokens: 100_000, ClampOutputTokens: true,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 10_000_000, GlobalMultiplierPPM: 1_000_000,
		Now: now,
	})
	if err != nil || hAutoPre.Funding != RoutedFundingPrepaid || hAutoPre.MaxOutputTokens != 100_000 || hAutoPre.BoundCredits != 1_010_000 {
		t.Fatalf("auto should use unclamped prepaid when affordable: %+v err=%v", hAutoPre, err)
	}

	// 2. Staker with $0 prepaid (overage=true) and staker with overage=false both clamp into allowance.
	seedAllowanceGrant(t, store, "acct-allow-nopre", day, 200_000)
	hNoPre, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-allow-nopre", RequestID: "req-allow-nopre",
		Model: "openai/gpt-6.2-astra", NormalizedModel: "gpt-6.2-astra",
		Funding: RoutedFundingAuto, Day: day,
		MaxPromptTokens: 10_000, MaxOutputTokens: 100_000, ClampOutputTokens: true,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 10_000_000, GlobalMultiplierPPM: 1_000_000,
		Now: now,
	})
	if err != nil || hNoPre.Funding != RoutedFundingAllowance || hNoPre.MaxOutputTokens != 19_000 {
		t.Fatalf("staker without prepaid failed: %+v err=%v", hNoPre, err)
	}
	// 2b. Staker with prepaid row drained to $0 (overage=true) and positive remaining allowance:
	// Attempt 1 (ClampOutputTokens=false) returns clampable ErrRoutedInsufficientPrepaid (NOT ErrRoutedNoPrepaidAccount)
	// so the gateway still runs Attempt 2 and switches cleanly to clamped allowance.
	seedAllowanceGrant(t, store, "acct-allow-zero-pre", day, 200_000)
	seedPrepaidAccount(t, store, "acct-allow-zero-pre", 10)
	if _, err := store.AdmitPrepaid(ctx, "acct-allow-zero-pre", "drain-1", "m", 10, true, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-allow-zero-pre", RequestID: "req-allow-zero-pre-1",
		Model: "openai/gpt-6.2-astra", NormalizedModel: "gpt-6.2-astra",
		Funding: RoutedFundingAuto, Day: day,
		MaxPromptTokens: 10_000, MaxOutputTokens: 100_000, ClampOutputTokens: false,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 10_000_000, GlobalMultiplierPPM: 1_000_000,
		Now: now,
	}); !errors.Is(err, ErrRoutedInsufficientPrepaid) || errors.Is(err, ErrRoutedNoPrepaidAccount) {
		t.Fatalf("expected clampable ErrRoutedInsufficientPrepaid (not ErrRoutedNoPrepaidAccount), got %v", err)
	}
	hZeroPre, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-allow-zero-pre", RequestID: "req-allow-zero-pre-2",
		Model: "openai/gpt-6.2-astra", NormalizedModel: "gpt-6.2-astra",
		Funding: RoutedFundingAuto, Day: day,
		MaxPromptTokens: 10_000, MaxOutputTokens: 100_000, ClampOutputTokens: true,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 10_000_000, GlobalMultiplierPPM: 1_000_000,
		Now: now,
	})
	if err != nil || hZeroPre.Funding != RoutedFundingAllowance || hZeroPre.MaxOutputTokens != 19_000 {
		t.Fatalf("expected Attempt 2 to switch and clamp into allowance: %+v err=%v", hZeroPre, err)
	}

	// Remaining allowance is now 0 -> overage=false returns ErrRoutedAllowanceExhausted;
	// exhausted allowance with prepaid balance falls through and clamps against prepaid.
	if err := store.SetAllowanceOverage(ctx, "acct-allow-nopre", false, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-allow-nopre", RequestID: "req-allow-exhausted",
		Model: "openai/gpt-6.2-astra", NormalizedModel: "gpt-6.2-astra",
		Funding: RoutedFundingAuto, Day: day,
		MaxPromptTokens: 10_000, MaxOutputTokens: 100_000, ClampOutputTokens: true,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 10_000_000, GlobalMultiplierPPM: 1_000_000,
		Now: now,
	}); !errors.Is(err, ErrRoutedAllowanceExhausted) {
		t.Fatalf("expected ErrRoutedAllowanceExhausted, got %v", err)
	}
	// Exhausted allowance with prepaid balance (acct-auto-allow now has 0 allowance, 500k prepaid):
	hFall, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-auto-allow", RequestID: "req-auto-prepaid-fallback",
		Model: "openai/gpt-6.2-astra", NormalizedModel: "gpt-6.2-astra",
		Funding: RoutedFundingAuto, Day: day,
		MaxPromptTokens: 10_000, MaxOutputTokens: 100_000, ClampOutputTokens: true,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 10_000_000, GlobalMultiplierPPM: 1_000_000,
		Now: now,
	})
	if err != nil || hFall.Funding != RoutedFundingPrepaid || hFall.MaxOutputTokens != 49_000 {
		t.Fatalf("exhausted allowance fallback to prepaid: %+v err=%v", hFall, err)
	}

	// 3. Per-key spend budget clamps when tighter than account balance, keeps normal
	// SPEC-052-R006 100% alert behavior on unclamped refusals (deduplicated once per period),
	// and enforces the clamped key budget on subsequent clamped retries.
	seedPrepaidAccount(t, store, "acct-kb-clamp", 5_000_000)
	kb := int64(100_010) // leaves 10 credits spare after 4,500 * 20 + 10,000 = 100,000
	if _, _, err := store.UpdateKeyBudget(ctx, "acct-kb-clamp", "key_sub", KeyBudgetUpdate{
		SetBudgetCredits: true, BudgetCredits: &kb,
		SetSpendAlertWebhookURL: true, SpendAlertWebhookURL: "https://hooks.example.com/key-spend",
		SetSpendAlertThresholds: true, SpendAlertThresholdsPct: []int{100},
	}, func() (string, error) { return "whsec_test_clamp", nil }, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-kb-clamp", RequestID: "req-kb-1", KeyID: "key_sub",
		Model: "openai/gpt-6.2-astra", NormalizedModel: "gpt-6.2-astra",
		Funding:         RoutedFundingPrepaid,
		MaxPromptTokens: 10_000, MaxOutputTokens: 100_000, ClampOutputTokens: false,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 20_000_000, GlobalMultiplierPPM: 1_000_000,
		Now: now,
	}); !errors.Is(err, ErrKeyBudgetExceeded) {
		t.Fatalf("unclamped over-key-budget expected ErrKeyBudgetExceeded, got %v", err)
	}
	if pending, err := store.PendingKeySpendAlerts(ctx, 10, now); err != nil || len(pending) != 1 || pending[0].ThresholdPct != 100 {
		t.Fatalf("unclamped over-key-budget refusal expected 1 deduplicated 100%% alert, got %+v err=%v", pending, err)
	}
	hKB, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-kb-clamp", RequestID: "req-kb-1", KeyID: "key_sub",
		Model: "openai/gpt-6.2-astra", NormalizedModel: "gpt-6.2-astra",
		Funding:         RoutedFundingPrepaid,
		MaxPromptTokens: 10_000, MaxOutputTokens: 100_000, ClampOutputTokens: true,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 20_000_000, GlobalMultiplierPPM: 1_000_000,
		Now: now,
	})
	if err != nil || hKB.MaxOutputTokens != 4_500 || hKB.BoundCredits != 100_000 {
		t.Fatalf("key budget clamp: %+v err=%v", hKB, err)
	}
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-kb-clamp", RequestID: "req-kb-2", KeyID: "key_sub",
		Model: "openai/gpt-6.2-astra", NormalizedModel: "gpt-6.2-astra",
		Funding:         RoutedFundingPrepaid,
		MaxPromptTokens: 10_000, MaxOutputTokens: 100_000, ClampOutputTokens: true,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 20_000_000, GlobalMultiplierPPM: 1_000_000,
		Now: now,
	}); !errors.Is(err, ErrKeyBudgetExceeded) {
		t.Fatalf("exhausted key budget expected ErrKeyBudgetExceeded, got %v", err)
	}
	if pending, err := store.PendingKeySpendAlerts(ctx, 10, now); err != nil || len(pending) != 1 || pending[0].ThresholdPct != 100 {
		t.Fatalf("100%% alert must stay deduplicated at 1 row, got %+v err=%v", pending, err)
	}

	// 3b. Non-clamp prepaid with key budget + insufficient account balance preserves
	// ErrRoutedInsufficientPrepaid precedence, and Unlimited Plan ignores ClampOutputTokens.
	seedPrepaidAccount(t, store, "acct-nonclamp-kb", 5_000)
	smallKB := int64(2_000)
	if _, err := store.SetKeyBudget(ctx, "acct-nonclamp-kb", "key_sub", &smallKB, false, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-nonclamp-kb", RequestID: "req-nonclamp-kb", KeyID: "key_sub",
		Model: "openai/gpt-6.2-astra", NormalizedModel: "gpt-6.2-astra", Funding: RoutedFundingPrepaid,
		MaxPromptTokens: 10_000, MaxOutputTokens: 100_000, ClampOutputTokens: false,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 10_000_000, GlobalMultiplierPPM: 1_000_000, Now: now,
	}); !errors.Is(err, ErrRoutedInsufficientPrepaid) {
		t.Fatalf("non-clamp prepaid with insufficient account balance expected ErrRoutedInsufficientPrepaid, got %v", err)
	}
	enableUnlimitedSalesForTest(t, store)
	seedPrepaidAccount(t, store, "acct-unlim-clamp", 30_000_000)
	if _, err := store.SubscribeUnlimited(ctx, "acct-unlim-clamp", "", now); err != nil {
		t.Fatal(err)
	}
	hUnlim, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-unlim-clamp", RequestID: "req-unlim-clamp",
		Model: "deepseek/deepseek-v4.1-flash", NormalizedModel: "deepseek/deepseek-v4.1-flash",
		Funding: RoutedFundingPrepaid, MaxPromptTokens: 10_000, MaxOutputTokens: 65_536, ClampOutputTokens: true,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 10_000_000, GlobalMultiplierPPM: 1_000_000, Now: now,
	})
	if err != nil || !hUnlim.UnlimitedApplied || hUnlim.BoundCredits != 0 || hUnlim.MaxOutputTokens != 65_536 {
		t.Fatalf("unlimited clamp admit expected zero-bound unclamped hold, got %+v err=%v", hUnlim, err)
	}

	// 4. Caller-supplied HoldID admission, duplicate HoldID/invalid HoldID rejection, and HoldID-required close.
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		HoldID: "bad-hold-id", AccountID: "acct-kb-clamp", RequestID: "req-bad-hold",
		Model: "openai/gpt-6.2-astra", NormalizedModel: "gpt-6.2-astra", Funding: RoutedFundingPrepaid,
		MaxPromptTokens: 10, MaxOutputTokens: 10,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 20_000_000, GlobalMultiplierPPM: 1_000_000, Now: now,
	}); !errors.Is(err, ErrRoutedInvalid) {
		t.Fatalf("invalid hold_id expected ErrRoutedInvalid, got %v", err)
	}
	seedPrepaidAccount(t, store, "acct-custom-hold", 1_000_000)
	customHoldID := "rh_0123456789abcdef0123456789abcdef"
	hCustom, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		HoldID: customHoldID, AccountID: "acct-custom-hold", RequestID: "req-custom-1",
		Model: "openai/gpt-6.2-astra", NormalizedModel: "gpt-6.2-astra", Funding: RoutedFundingPrepaid,
		MaxPromptTokens: 100, MaxOutputTokens: 100,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 20_000_000, GlobalMultiplierPPM: 1_000_000, Now: now,
	})
	if err != nil || hCustom.HoldID != customHoldID {
		t.Fatalf("custom hold_id admit: %+v err=%v", hCustom, err)
	}
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		HoldID: customHoldID, AccountID: "acct-custom-hold", RequestID: "req-custom-2",
		Model: "openai/gpt-6.2-astra", NormalizedModel: "gpt-6.2-astra", Funding: RoutedFundingPrepaid,
		MaxPromptTokens: 100, MaxOutputTokens: 100,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 20_000_000, GlobalMultiplierPPM: 1_000_000, Now: now,
	}); !errors.Is(err, ErrRoutedHoldConflict) {
		t.Fatalf("duplicate hold_id expected ErrRoutedHoldConflict, got %v", err)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: "", SettleReason: "admit_retry_ambiguous"}); !errors.Is(err, ErrRoutedInvalid) {
		t.Fatalf("empty HoldID close expected ErrRoutedInvalid, got %v", err)
	}
	chCancel, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: customHoldID, SettleReason: "admit_retry_ambiguous", Now: now})
	if err != nil || chCancel.HoldID != customHoldID || chCancel.GrossCredits != 0 {
		t.Fatalf("zero-credit close by custom HoldID: %+v err=%v", chCancel, err)
	}

	// 5. Auto-funded wholesale member switching to clamped allowance restores list rates,
	// caller GlobalMultiplierPPM, WholesaleApplied=false, and writes zero prepaid key/promo state.
	// Seed a $9 starter deposit + promo credits, activate Starter wholesale membership, then drain
	// prepaid down to 10_000 available so the unclamped wholesale bound exceeds prepaid while
	// daily stake allowance covers a clamped hold at list rates.
	seedAdditionalPrepaidDeposit(t, store, "acct-ws-switch", "nonce_ws_1", 9_000_000, now)
	if _, err := store.SubscribePlan(ctx, "acct-ws-switch", "starter", true, now); err != nil {
		t.Fatalf("SubscribePlan(starter): %v", err)
	}
	if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := grantPromoCreditsTx(ctx, conn, "acct-ws-switch", "admin_grant", 5_000, "promo_ws_switch", "{}", now)
		return err
	}); err != nil {
		t.Fatalf("grantPromoCreditsTx: %v", err)
	}
	hDrainWS, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-ws-switch", RequestID: "req-ws-drain",
		Model: "openai/gpt-6.2-astra", NormalizedModel: "gpt-6.2-astra",
		Funding: RoutedFundingPrepaid, MaxPromptTokens: 0, MaxOutputTokens: 899_500,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 10_000_000, GlobalMultiplierPPM: 1_000_000,
		Now: now,
	})
	if err != nil {
		t.Fatalf("drain prepaid admit: %v", err)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID: hDrainWS.HoldID, UseBound: true, SettleReason: "completed", Now: now,
	}); err != nil {
		t.Fatalf("drain prepaid close: %v", err)
	}
	seedAllowanceGrant(t, store, "acct-ws-switch", day, 500_000)
	hWSSwitch, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-ws-switch", RequestID: "req-ws-switch", KeyID: "key_ws_switch",
		Model: "deepseek/deepseek-v4.1-flash", NormalizedModel: "deepseek/deepseek-v4.1-flash",
		Funding: RoutedFundingAuto, Day: day,
		MaxPromptTokens: 100_000, MaxOutputTokens: 2_000_000, ClampOutputTokens: true,
		PromptRatePerMtok: 50_000, PromptCacheHitRatePerMtok: 25_000, CompletionRateMtok: 250_000,
		GlobalMultiplierPPM: 1_500_000, // list prompt=75_000, list completion=375_000
		Now:                 now.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("wholesale switch to allowance: %v", err)
	}
	if hWSSwitch.Funding != RoutedFundingAllowance || hWSSwitch.WholesaleApplied ||
		hWSSwitch.MaxOutputTokens >= 2_000_000 || hWSSwitch.MaxOutputTokens < minRoutedClampedOutputTokens ||
		hWSSwitch.PromptRatePerMtok != 50_000 || hWSSwitch.PromptCacheHitRatePerMtok != 25_000 ||
		hWSSwitch.CompletionRateMtok != 250_000 || hWSSwitch.GlobalMultiplierPPM != 1_500_000 {
		t.Fatalf("wholesale->allowance must clamp with list rates and GlobalMultiplierPPM, got %+v", hWSSwitch)
	}
	var wsPromoRows, wsKeyRows int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM promo_credit_holds WHERE account_id = 'acct-ws-switch' AND source_type = 'routed' AND request_id = 'req-ws-switch'`).Scan(&wsPromoRows); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM prepaid_request_keys WHERE account_id = 'acct-ws-switch' AND request_id = 'req-ws-switch'`).Scan(&wsKeyRows); err != nil {
		t.Fatal(err)
	}
	if wsPromoRows != 0 || wsKeyRows != 0 {
		t.Fatalf("allowance switch must write zero promo/key rows, got promo=%d key=%d", wsPromoRows, wsKeyRows)
	}

	// 6. Clamped retry after an unclamped key-budget refusal fires 100% alert at most once,
	// and exhausted or negative keyRem refuses even a 1-token clamped request before promo/hold writes.
	seedPrepaidAccount(t, store, "acct-kb-once", 5_000_000)
	kbOnce := int64(2_000)
	if _, _, err := store.UpdateKeyBudget(ctx, "acct-kb-once", "key_once", KeyBudgetUpdate{
		SetBudgetCredits: true, BudgetCredits: &kbOnce,
		SetSpendAlertWebhookURL: true, SpendAlertWebhookURL: "https://hooks.example.com/key-spend-once",
		SetSpendAlertThresholds: true, SpendAlertThresholdsPct: []int{100},
	}, func() (string, error) { return "whsec_test_once", nil }, now); err != nil {
		t.Fatal(err)
	}
	countAlertsFor := func(accountID string) int {
		t.Helper()
		pending, err := store.PendingKeySpendAlerts(ctx, 20, now)
		if err != nil {
			t.Fatalf("PendingKeySpendAlerts: %v", err)
		}
		n := 0
		for _, a := range pending {
			if a.AccountID == accountID && a.ThresholdPct == 100 {
				n++
			}
		}
		return n
	}
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-kb-once", RequestID: "req-kb-once-1", KeyID: "key_once",
		Model: "openai/gpt-6.2-astra", NormalizedModel: "gpt-6.2-astra", Funding: RoutedFundingPrepaid,
		MaxPromptTokens: 500, MaxOutputTokens: 500, ClampOutputTokens: false,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 20_000_000, GlobalMultiplierPPM: 1_000_000, Now: now,
	}); !errors.Is(err, ErrKeyBudgetExceeded) {
		t.Fatalf("attempt 1 expected ErrKeyBudgetExceeded, got %v", err)
	}
	if n := countAlertsFor("acct-kb-once"); n != 1 {
		t.Fatalf("attempt 1 refusal expected 1 pending 100%% alert for acct-kb-once, got %d", n)
	}
	// Consume 1_500 credits on another request so only 500 remain (< 64*20 + 500),
	// then retrying with ClampOutputTokens=true refuses without duplicating the 100% alert.
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-kb-once", RequestID: "req-kb-once-fill", KeyID: "key_once",
		Model: "openai/gpt-6.2-astra", NormalizedModel: "gpt-6.2-astra", Funding: RoutedFundingPrepaid,
		MaxPromptTokens: 500, MaxOutputTokens: 50, ClampOutputTokens: false,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 20_000_000, GlobalMultiplierPPM: 1_000_000, Now: now,
	}); err != nil {
		t.Fatalf("consume key budget: %v", err)
	}
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-kb-once", RequestID: "req-kb-once-1", KeyID: "key_once",
		Model: "openai/gpt-6.2-astra", NormalizedModel: "gpt-6.2-astra", Funding: RoutedFundingPrepaid,
		MaxPromptTokens: 500, MaxOutputTokens: 500, ClampOutputTokens: true,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 20_000_000, GlobalMultiplierPPM: 1_000_000, Now: now,
	}); !errors.Is(err, ErrKeyBudgetExceeded) {
		t.Fatalf("clamped attempt 2 expected ErrKeyBudgetExceeded, got %v", err)
	}
	// Drain key remaining budget to zero, then verify keyRem == 0 and keyRem < 0 with
	// positive token bounds (MaxPromptTokens=1, MaxOutputTokens=0) both refuse with ErrKeyBudgetExceeded.
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-kb-once", RequestID: "req-kb-once-drain", KeyID: "key_once",
		Model: "openai/gpt-6.2-astra", NormalizedModel: "gpt-6.2-astra", Funding: RoutedFundingPrepaid,
		MaxPromptTokens: 500, MaxOutputTokens: 0, ClampOutputTokens: false,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 20_000_000, GlobalMultiplierPPM: 1_000_000, Now: now,
	}); err != nil {
		t.Fatalf("drain key budget to zero: %v", err)
	}
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-kb-once", RequestID: "req-kb-once-zero-rem", KeyID: "key_once",
		Model: "openai/gpt-6.2-astra", NormalizedModel: "gpt-6.2-astra", Funding: RoutedFundingPrepaid,
		MaxPromptTokens: 1, MaxOutputTokens: 0, ClampOutputTokens: true,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 20_000_000, GlobalMultiplierPPM: 1_000_000, Now: now,
	}); !errors.Is(err, ErrKeyBudgetExceeded) {
		t.Fatalf("clamped admit at keyRem==0 expected ErrKeyBudgetExceeded, got %v", err)
	}
	kbLowered := int64(1_000) // key spent is 2_000 -> keyRem = -1_000 < 0
	if _, err := store.SetKeyBudget(ctx, "acct-kb-once", "key_once", &kbLowered, false, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-kb-once", RequestID: "req-kb-once-neg-rem", KeyID: "key_once",
		Model: "openai/gpt-6.2-astra", NormalizedModel: "gpt-6.2-astra", Funding: RoutedFundingPrepaid,
		MaxPromptTokens: 1, MaxOutputTokens: 0, ClampOutputTokens: true,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 20_000_000, GlobalMultiplierPPM: 1_000_000, Now: now,
	}); !errors.Is(err, ErrKeyBudgetExceeded) {
		t.Fatalf("clamped admit at keyRem<0 expected ErrKeyBudgetExceeded, got %v", err)
	}
	if n := countAlertsFor("acct-kb-once"); n != 1 {
		t.Fatalf("100%% alert for acct-kb-once must remain deduplicated at 1 row, got %d", n)
	}

	// 7. Unlimited Plan admission with exhausted allowance and ClampOutputTokens=false
	// still succeeds identically to main (routes to Prepaid with BoundCredits=0).
	seedPrepaidAccount(t, store, "acct-unlim-exhausted-allow", 30_000_000)
	if _, err := store.SubscribeUnlimited(ctx, "acct-unlim-exhausted-allow", "", now); err != nil {
		t.Fatalf("SubscribeUnlimited: %v", err)
	}
	seedAllowanceGrant(t, store, "acct-unlim-exhausted-allow", day, 1_000)
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-unlim-exhausted-allow", RequestID: "req-unlim-allow-drain",
		Model: "openai/gpt-6.2-astra", NormalizedModel: "gpt-6.2-astra", Funding: RoutedFundingAllowance, Day: day,
		MaxPromptTokens: 1_000, MaxOutputTokens: 0, ClampOutputTokens: false,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 10_000_000, GlobalMultiplierPPM: 1_000_000, Now: now,
	}); err != nil {
		t.Fatalf("drain allowance before unlimited admit: %v", err)
	}
	hUnlimAllow, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-unlim-exhausted-allow", RequestID: "req-unlim-allow-ok",
		Model: "deepseek/deepseek-v4.1-flash", NormalizedModel: "deepseek/deepseek-v4.1-flash",
		Funding: RoutedFundingAuto, Day: day,
		MaxPromptTokens: 10_000, MaxOutputTokens: 65_536, ClampOutputTokens: false,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 10_000_000, GlobalMultiplierPPM: 1_000_000, Now: now,
	})
	if err != nil || !hUnlimAllow.UnlimitedApplied || hUnlimAllow.Funding != RoutedFundingPrepaid || hUnlimAllow.BoundCredits != 0 {
		t.Fatalf("unlimited with exhausted allowance expected zero-bound prepaid admit, got %+v err=%v", hUnlimAllow, err)
	}
}
