package billing

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

const (
	freeTestModel     = "deepseek-v4.1-flash-1214-free"
	freeTestPaidModel = "deepseek/deepseek-v4.1-flash-1214"
)

func enableFreeAccessForTest(store *Store, perAccount, global int64) {
	cfg := config.DefaultFreeAccessConfig()
	cfg.Enabled = true
	cfg.PerAccountDailyRequests = perAccount
	cfg.GlobalDailyRequests = global
	store.SetFreeAccessConfig(cfg)
}

func freeAdmission(accountID, requestID string, now time.Time) RoutedHoldAdmission {
	return RoutedHoldAdmission{
		AccountID:           accountID,
		RequestID:           requestID,
		Model:               freeTestModel,
		NormalizedModel:     freeTestPaidModel,
		Funding:             RoutedFundingAuto,
		MaxPromptTokens:     100_000,
		MaxOutputTokens:     8_000,
		PromptRatePerMtok:   75_000,
		CompletionRateMtok:  300_000,
		GlobalMultiplierPPM: 1_000_000,
		FreeAccess:          true,
		Now:                 now,
	}
}

func admitFree(t *testing.T, store *Store, accountID, requestID string, now time.Time) (RoutedHold, error) {
	t.Helper()
	return store.AdmitRoutedHold(context.Background(), freeAdmission(accountID, requestID, now))
}

// seedFreePlanAccount gives accountID an active Malibu Plans tier.
func seedFreePlanAccount(t *testing.T, store *Store, accountID, tier string, credits int64, now time.Time) {
	t.Helper()
	seedAdditionalPrepaidDeposit(t, store, accountID, "n-"+accountID, credits, now)
	if _, err := store.SubscribePlan(context.Background(), accountID, tier, false, now); err != nil {
		t.Fatalf("SubscribePlan(%s): %v", tier, err)
	}
}

func TestFreeAccessGateAllowsActivePaidSubscriptionsOnly(t *testing.T) {
	store := openTestBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	enableFreeAccessForTest(store, 200, 90_000)
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

	// Every Malibu Plans tier is entitled.
	for _, spec := range PlanCatalog() {
		acct := "acct_plan_" + spec.Tier
		seedFreePlanAccount(t, store, acct, spec.Tier, spec.PriceCredits, now)
		if hold, err := admitFree(t, store, acct, "req_"+spec.Tier, now.Add(time.Minute)); err != nil || !hold.FreeAccessApplied || hold.BoundCredits != 0 {
			t.Fatalf("tier %s must be entitled: hold=%+v err=%v", spec.Tier, hold, err)
		}
	}
	// An Unlimited Plan subscriber is entitled.
	seedAdditionalPrepaidDeposit(t, store, "acct_unl", "n-unl", UnlimitedPriceCredits, now)
	if _, err := store.SubscribeUnlimited(ctx, "acct_unl", "", now); err != nil {
		t.Fatalf("SubscribeUnlimited: %v", err)
	}
	if hold, err := admitFree(t, store, "acct_unl", "req_unl", now.Add(time.Minute)); err != nil || !hold.FreeAccessApplied || hold.UnlimitedApplied {
		t.Fatalf("Unlimited subscriber must be entitled (and not billed as Unlimited): hold=%+v err=%v", hold, err)
	}
	// A funded account with no plan is refused, and no hold is written.
	seedAdditionalPrepaidDeposit(t, store, "acct_payg", "n-payg", 50_000_000, now)
	if _, err := admitFree(t, store, "acct_payg", "req_payg", now.Add(time.Minute)); !errors.Is(err, ErrFreeAccessNotEntitled) {
		t.Fatalf("no subscription must be refused, got %v", err)
	}
	if _, found, _ := store.LookupRoutedHold(ctx, "req_payg"); found {
		t.Fatal("a refused free admit must not write a hold")
	}
	// An unknown account is refused.
	if _, err := admitFree(t, store, "acct_none", "req_none", now.Add(time.Minute)); !errors.Is(err, ErrFreeAccessNotEntitled) {
		t.Fatalf("unknown account must be refused, got %v", err)
	}
	// An expired plan is refused.
	if _, err := admitFree(t, store, "acct_plan_starter", "req_expired", now.Add(PlanDuration+time.Hour)); !errors.Is(err, ErrFreeAccessNotEntitled) {
		t.Fatalf("expired plan must be refused, got %v", err)
	}
	if _, err := admitFree(t, store, "acct_unl", "req_unl_expired", now.Add(PlanDuration+time.Hour)); !errors.Is(err, ErrFreeAccessNotEntitled) {
		t.Fatalf("expired Unlimited period must be refused, got %v", err)
	}
	// A revoked Unlimited plan (refund, dispute or operator revoke) is
	// refused at once, before its period would have ended.
	if _, err := store.RevokeUnlimited(ctx, RevokeUnlimitedInput{AccountID: "acct_unl", Reason: UnlimitedRevokeReasonOperatorAbuse}, now.Add(2*time.Minute)); err != nil {
		t.Fatalf("RevokeUnlimited: %v", err)
	}
	if _, err := admitFree(t, store, "acct_unl", "req_unl_revoked", now.Add(3*time.Minute)); !errors.Is(err, ErrFreeAccessNotEntitled) {
		t.Fatalf("revoked Unlimited plan must be refused, got %v", err)
	}
}

func TestFreeAccessSettlesAtZeroWithoutHoldingBalance(t *testing.T) {
	store := openTestBillingStore(t)
	enableFreeAccessForTest(store, 200, 90_000)
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	seedFreePlanAccount(t, store, "acct_f", "starter", PlanCatalog()[0].PriceCredits, now)
	before, err := store.PrepaidBalanceFor(ctx, "acct_f")
	if err != nil {
		t.Fatal(err)
	}
	hold, err := admitFree(t, store, "acct_f", "req_1", now.Add(time.Minute))
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	if hold.BoundCredits != 0 || hold.PromoBoundCredits != 0 || hold.Funding != RoutedFundingPrepaid || hold.OfflineEligible {
		t.Fatalf("free hold must be zero-bound prepaid and never offline-eligible: %+v", hold)
	}
	mid, _ := store.PrepaidBalanceFor(ctx, "acct_f")
	if mid.Available() != before.Available() {
		t.Fatalf("a free hold must reserve nothing: before=%d during=%d", before.Available(), mid.Available())
	}
	charge, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID: hold.HoldID, PromptTokens: 90_000, CachedPromptTokens: 10_000, CompletionTokens: 7_000,
		SupplierOfferID: "offer_x", SellerAccountID: "acct_seller", SellerEarnedCredits: 5_000,
		SettleReason: "completed", Now: now.Add(2 * time.Minute),
	})
	if err != nil {
		t.Fatalf("close: %v", err)
	}
	if !charge.FreeAccessApplied || charge.GrossCredits != 0 || charge.USDCChargeCredits != 0 || charge.SellerEarnedCredits != 0 || charge.SupplierOfferID != "" || charge.PromptTokens != 90_000 {
		t.Fatalf("free charge must be 0 with no seller attribution: %+v", charge)
	}
	// A use_bound close of a free hold is also 0.
	hold2, err := admitFree(t, store, "acct_f", "req_2", now.Add(3*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	charge2, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: hold2.HoldID, UseBound: true, SettleReason: "client_disconnect_after_dispatch", Now: now.Add(4 * time.Minute)})
	if err != nil || charge2.GrossCredits != 0 {
		t.Fatalf("use_bound free close must be 0: %+v err=%v", charge2, err)
	}
	after, _ := store.PrepaidBalanceFor(ctx, "acct_f")
	if after.Available() != before.Available() || after.PaidCredits != before.PaidCredits {
		t.Fatalf("free requests must never move the balance: before=%+v after=%+v", before, after)
	}
	var n int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM routed_charge_suppliers`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a free charge must never record a supplier: n=%d err=%v", n, err)
	}
}

func TestFreeAccessDailyLimitsAndRelease(t *testing.T) {
	store := openTestBillingStore(t)
	enableFreeAccessForTest(store, 2, 3)
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 23, 0, 0, 0, time.UTC)
	price := PlanCatalog()[0].PriceCredits
	seedFreePlanAccount(t, store, "acct_a", "starter", price, now)
	seedFreePlanAccount(t, store, "acct_b", "starter", price, now)

	a1, err := admitFree(t, store, "acct_a", "a1", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := admitFree(t, store, "acct_a", "a2", now); err != nil {
		t.Fatal(err)
	}
	if _, err := admitFree(t, store, "acct_a", "a3", now); !errors.Is(err, ErrFreeAccessAccountLimit) {
		t.Fatalf("third request must hit the per-account limit, got %v", err)
	}
	// A close that served nothing gives the request back.
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: a1.HoldID, SettleReason: "free_access_unavailable", Now: now}); err != nil {
		t.Fatal(err)
	}
	if acct, global, _ := store.FreeAccessUsage(ctx, "2026-12-19", "acct_a"); acct != 1 || global != 1 {
		t.Fatalf("zero-token close must release: acct=%d global=%d", acct, global)
	}
	// Closing the same hold again (a gateway retry, or the reaper after the
	// gateway) returns the existing charge and never releases twice.
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: a1.HoldID, SettleReason: "free_access_unavailable", Now: now}); err != nil {
		t.Fatalf("re-close: %v", err)
	}
	if acct, global, _ := store.FreeAccessUsage(ctx, "2026-12-19", "acct_a"); acct != 1 || global != 1 {
		t.Fatalf("re-close must not release again: acct=%d global=%d", acct, global)
	}
	// A stale hold closed by the reaper (use_bound) stays counted.
	stale, err := admitFree(t, store, "acct_b", "stale", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: stale.HoldID, UseBound: true, SettleReason: "stale_hold", Now: now}); err != nil {
		t.Fatal(err)
	}
	if b, _, _ := store.FreeAccessUsage(ctx, "2026-12-19", "acct_b"); b != 1 {
		t.Fatalf("a use_bound close must stay counted, got %d", b)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: stale.HoldID, SettleReason: "free_access_unavailable", Now: now}); err != nil {
		t.Fatalf("re-close after use_bound: %v", err)
	}
	if b, _, _ := store.FreeAccessUsage(ctx, "2026-12-19", "acct_b"); b != 1 {
		t.Fatalf("a zero-token re-close after use_bound must not release, got %d", b)
	}
	a4, err := admitFree(t, store, "acct_a", "a4", now)
	if err != nil {
		t.Fatalf("released request must be usable again: %v", err)
	}
	// A served close keeps it counted.
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: a4.HoldID, PromptTokens: 10, CompletionTokens: 2, SettleReason: "completed", Now: now}); err != nil {
		t.Fatal(err)
	}
	if acct, _, _ := store.FreeAccessUsage(ctx, "2026-12-19", "acct_a"); acct != 2 {
		t.Fatalf("served request must stay counted, got %d", acct)
	}
	// The global cap: acct_a holds 2 and acct_b 1 (the stale hold), so the
	// cap of 3 refuses the next request.
	if _, err := admitFree(t, store, "acct_b", "b2", now); !errors.Is(err, ErrFreeAccessGlobalLimit) {
		t.Fatalf("global cap must refuse, got %v", err)
	}
	// The next UTC day starts fresh, whatever day the gateway sends.
	next := now.Add(2 * time.Hour)
	in := freeAdmission("acct_b", "b3", next)
	in.Day = "2026-12-19"
	hold, err := store.AdmitRoutedHold(ctx, in)
	if err != nil || hold.Day != "2026-12-20" {
		t.Fatalf("new UTC day must reset limits on the coordinator's clock: hold=%+v err=%v", hold, err)
	}
	// Limits are reloaded live.
	enableFreeAccessForTest(store, 200, 90_000)
	if _, err := admitFree(t, store, "acct_a", "a5", now); err != nil {
		t.Fatalf("raised limits must apply at once: %v", err)
	}
}

func TestFreeAccessKillSwitchAndNoPaidFallback(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	seedFreePlanAccount(t, store, "acct_k", "starter", PlanCatalog()[0].PriceCredits, now)
	seedAdditionalPrepaidDeposit(t, store, "acct_k", "n-k2", 50_000_000, now)

	// Off by default.
	if _, err := admitFree(t, store, "acct_k", "k1", now); !errors.Is(err, ErrFreeAccessUnavailable) {
		t.Fatalf("free access must be off by default, got %v", err)
	}
	enableFreeAccessForTest(store, 200, 90_000)
	if _, err := admitFree(t, store, "acct_k", "k2", now); err != nil {
		t.Fatal(err)
	}
	// Turned off by a reload.
	off := config.DefaultFreeAccessConfig()
	store.SetFreeAccessConfig(off)
	if _, err := admitFree(t, store, "acct_k", "k3", now); !errors.Is(err, ErrFreeAccessUnavailable) {
		t.Fatalf("disabled free access must refuse, got %v", err)
	}
	// The free model is never admitted as a paid request, on or off, even
	// for a funded account.
	for _, enabled := range []bool{false, true} {
		if enabled {
			enableFreeAccessForTest(store, 200, 90_000)
		}
		in := freeAdmission("acct_k", "kp", now)
		in.FreeAccess = false
		for _, m := range []string{freeTestModel, "malibu/" + freeTestModel, "DeepSeek-V4.1-Flash-1214-FREE"} {
			in.Model = m
			if _, err := store.AdmitRoutedHold(ctx, in); !errors.Is(err, ErrFreeAccessUnavailable) {
				t.Fatalf("enabled=%v paid admit of %q must be refused, got %v", enabled, m, err)
			}
		}
	}
	// A free admit for any other model is refused.
	in := freeAdmission("acct_k", "k4", now)
	in.Model = "deepseek-v4.1-flash-1214"
	if _, err := store.AdmitRoutedHold(ctx, in); !errors.Is(err, ErrFreeAccessUnavailable) {
		t.Fatalf("free admit of another model must be refused, got %v", err)
	}
	// Video input and allowance funding are refused.
	in = freeAdmission("acct_k", "k5", now)
	in.Funding = RoutedFundingAllowance
	if _, err := store.AdmitRoutedHold(ctx, in); !errors.Is(err, ErrRoutedInvalid) {
		t.Fatalf("allowance funding must be refused, got %v", err)
	}
	// Never admitted offline (late admit).
	late := RoutedLateAdmission{RoutedHoldAdmission: freeAdmission("acct_k", "k6", now), OfflineBoundCredits: 1000, OfflineAdmittedAt: now, CapCredits: 1_000_000}
	late.HoldID = "rh_0123456789abcdef0123456789abcdef"
	if _, err := store.LateAdmitRoutedHold(ctx, late); !errors.Is(err, ErrRoutedInvalid) {
		t.Fatalf("late admit of the free model must be refused, got %v", err)
	}
	late.FreeAccess = false
	if _, err := store.LateAdmitRoutedHold(ctx, late); !errors.Is(err, ErrRoutedInvalid) {
		t.Fatalf("late admit of the free model id must be refused, got %v", err)
	}
	// A repeated request id is a conflict, never a second free request.
	if _, err := admitFree(t, store, "acct_k", "k2", now); !errors.Is(err, ErrRoutedHoldConflict) {
		t.Fatalf("repeated request id must conflict, got %v", err)
	}
}

func multiModelFreeAccessConfig(overallGlobal int64) config.FreeAccessConfig {
	return config.FreeAccessConfig{
		Enabled:             true,
		GlobalDailyRequests: overallGlobal,
		Models: []config.FreeAccessModelConfig{
			{Model: "alpha-free", PaidModel: "alpha", MinTier: config.FreeAccessTierTestDrive, GlobalDailyRequests: 10},
			{Model: "beta-free", PaidModel: "beta", MinTier: config.FreeAccessTierEntryPaid, GlobalDailyRequests: 10},
			{Model: "gamma-free", PaidModel: "gamma", MinTier: config.FreeAccessTierProPlus, GlobalDailyRequests: 10},
		},
		Tiers: config.FreeAccessTiersConfig{
			TestDrive:                  config.FreeAccessTierConfig{PerAccountDailyRequests: 2, GlobalDailyRequests: 3},
			EntryPaid:                  config.FreeAccessTierConfig{PerAccountDailyRequests: 3, GlobalDailyRequests: 4},
			ProPlus:                    config.FreeAccessTierConfig{PerAccountDailyRequests: 4, GlobalDailyRequests: 5},
			EntryPaidMinDepositCredits: 5_000_000,
		},
	}
}

func freeModelAdmission(accountID, requestID, model string, verified bool, now time.Time) RoutedHoldAdmission {
	in := freeAdmission(accountID, requestID, now)
	in.Model = model
	in.AccountVerified = verified
	return in
}

func TestFreeAccessMultiModelTiersAndEntitlement(t *testing.T) {
	store := openTestBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	store.SetRoutedLateAdmitEnabled(true)
	store.SetFreeAccessConfig(multiModelFreeAccessConfig(10))
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	// Unverified account refused on test_drive model.
	if _, err := store.AdmitRoutedHold(ctx, freeModelAdmission("acct_unver", "u1", "alpha-free", false, now)); !errors.Is(err, ErrFreeAccessNotEntitled) {
		t.Fatalf("unverified account must be refused: %v", err)
	}
	// Verified $0 account allowed on test_drive model, never offline-eligible.
	hTD, err := store.AdmitRoutedHold(ctx, freeModelAdmission("acct_ver", "v1", "alpha-free", true, now))
	if err != nil || !hTD.FreeAccessApplied || hTD.FreeAccessTier != config.FreeAccessTierTestDrive || hTD.OfflineEligible {
		t.Fatalf("verified test_drive admit: hold=%+v err=%v", hTD, err)
	}
	// Verified $0 account refused on entry_paid model.
	if _, err := store.AdmitRoutedHold(ctx, freeModelAdmission("acct_ver", "v2", "beta-free", true, now)); !errors.Is(err, ErrFreeAccessNotEntitled) {
		t.Fatalf("test_drive must be refused on entry_paid model: %v", err)
	}
	// $5 deposit grants entry_paid (multi-model keeps OfflineEligible false) and refuses pro_plus.
	seedAdditionalPrepaidDeposit(t, store, "acct_dep", "n-dep", 5_000_000, now)
	hDep, err := store.AdmitRoutedHold(ctx, freeModelAdmission("acct_dep", "d1", "beta-free", false, now))
	if err != nil || hDep.FreeAccessTier != config.FreeAccessTierEntryPaid || hDep.OfflineEligible {
		t.Fatalf("deposit entry_paid admit: hold=%+v err=%v", hDep, err)
	}
	if _, err := store.AdmitRoutedHold(ctx, freeModelAdmission("acct_dep", "d2", "gamma-free", false, now)); !errors.Is(err, ErrFreeAccessNotEntitled) {
		t.Fatalf("entry_paid deposit must be refused on pro_plus model: %v", err)
	}
	// $4.99 deposit is below threshold.
	seedAdditionalPrepaidDeposit(t, store, "acct_low", "n-low", 4_999_999, now)
	if _, err := store.AdmitRoutedHold(ctx, freeModelAdmission("acct_low", "l1", "beta-free", false, now)); !errors.Is(err, ErrFreeAccessNotEntitled) {
		t.Fatalf("below-threshold deposit must be refused: %v", err)
	}
	// Starter & Builder grant entry_paid.
	for _, tier := range []string{"starter", "builder"} {
		acct := "acct_p_" + tier
		seedFreePlanAccount(t, store, acct, tier, PlanCatalog()[1].PriceCredits, now)
		h, err := store.AdmitRoutedHold(ctx, freeModelAdmission(acct, "p_"+tier, "beta-free", false, now.Add(time.Minute)))
		if err != nil || h.FreeAccessTier != config.FreeAccessTierEntryPaid {
			t.Fatalf("%s must grant entry_paid: hold=%+v err=%v", tier, h, err)
		}
	}
	// Pro, Max, and Unlimited grant pro_plus.
	for _, tier := range []string{"pro", "max"} {
		acct := "acct_p_" + tier
		seedFreePlanAccount(t, store, acct, tier, PlanCatalog()[3].PriceCredits, now)
		h, err := store.AdmitRoutedHold(ctx, freeModelAdmission(acct, "p_"+tier, "gamma-free", false, now.Add(time.Minute)))
		if err != nil || h.FreeAccessTier != config.FreeAccessTierProPlus {
			t.Fatalf("%s must grant pro_plus: hold=%+v err=%v", tier, h, err)
		}
	}
	seedAdditionalPrepaidDeposit(t, store, "acct_unlm", "n-unlm", UnlimitedPriceCredits, now)
	if _, err := store.SubscribeUnlimited(ctx, "acct_unlm", "", now); err != nil {
		t.Fatal(err)
	}
	hUnl, err := store.AdmitRoutedHold(ctx, freeModelAdmission("acct_unlm", "u_gamma", "gamma-free", false, now.Add(time.Minute)))
	if err != nil || hUnl.FreeAccessTier != config.FreeAccessTierProPlus || hUnl.OfflineEligible {
		t.Fatalf("Unlimited must grant pro_plus (offline ineligible in multi-model mode): hold=%+v err=%v", hUnl, err)
	}
	// Starter + Unlimited resolves to pro_plus (highest entitled tier).
	seedFreePlanAccount(t, store, "acct_both", "starter", PlanCatalog()[0].PriceCredits+UnlimitedPriceCredits, now)
	if _, err := store.SubscribeUnlimited(ctx, "acct_both", "", now); err != nil {
		t.Fatal(err)
	}
	cfg := multiModelFreeAccessConfig(50)
	store.SetFreeAccessConfig(cfg)
	hBoth, err := store.AdmitRoutedHold(ctx, freeModelAdmission("acct_both", "both1", "gamma-free", false, now.Add(time.Minute)))
	if err != nil || hBoth.FreeAccessTier != config.FreeAccessTierProPlus {
		t.Fatalf("Starter+Unlimited must resolve to pro_plus: hold=%+v err=%v", hBoth, err)
	}
	// SIGHUP model swap refuses removed model and never bills it as paid.
	swapped := cfg
	swapped.Models = []config.FreeAccessModelConfig{
		{Model: "delta-free", PaidModel: "delta", MinTier: config.FreeAccessTierEntryPaid, GlobalDailyRequests: 100},
	}
	store.SetFreeAccessConfig(swapped)
	if _, err := store.AdmitRoutedHold(ctx, freeModelAdmission("acct_dep", "swap1", "beta-free", false, now)); !errors.Is(err, ErrFreeAccessUnavailable) {
		t.Fatalf("removed model must be refused: %v", err)
	}
	if !store.IsFreeAccessModel("malibu/delta-free") || store.IsFreeAccessModel("beta-free") {
		t.Fatal("IsFreeAccessModel must reflect swapped models")
	}
	paidDelta := freeModelAdmission("acct_dep", "swap_paid", "delta-free", false, now)
	paidDelta.FreeAccess = false
	if _, err := store.AdmitRoutedHold(ctx, paidDelta); !errors.Is(err, ErrFreeAccessUnavailable) {
		t.Fatalf("configured -free model must never be billed as paid: %v", err)
	}
}

func TestFreeAccessMultiModelCountersReleaseAndStripeBlock(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := config.FreeAccessConfig{
		Enabled:             true,
		GlobalDailyRequests: 5,
		Models: []config.FreeAccessModelConfig{
			{Model: "m1-free", PaidModel: "m1", MinTier: config.FreeAccessTierTestDrive, GlobalDailyRequests: 2},
			{Model: "m2-free", PaidModel: "m2", MinTier: config.FreeAccessTierEntryPaid, GlobalDailyRequests: 4},
		},
		Tiers: config.FreeAccessTiersConfig{
			TestDrive:                  config.FreeAccessTierConfig{PerAccountDailyRequests: 2, GlobalDailyRequests: 3},
			EntryPaid:                  config.FreeAccessTierConfig{PerAccountDailyRequests: 4, GlobalDailyRequests: 3},
			ProPlus:                    config.FreeAccessTierConfig{PerAccountDailyRequests: 5, GlobalDailyRequests: 5},
			EntryPaidMinDepositCredits: 5_000_000,
		},
	}
	store.SetFreeAccessConfig(cfg)
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	day := freeAccessDay(now)

	// Per-model cap & zero-token release across all 4 counters.
	h1, err := store.AdmitRoutedHold(ctx, freeModelAdmission("acct_v1", "r1", "malibu/m1-free", true, now))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AdmitRoutedHold(ctx, freeModelAdmission("acct_v2", "r2", "m1-free", true, now)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AdmitRoutedHold(ctx, freeModelAdmission("acct_v3", "r3", "m1-free", true, now)); !errors.Is(err, ErrFreeAccessGlobalLimit) {
		t.Fatalf("expected per-model global limit, got %v", err)
	}
	// Close h1 with 0 tokens -> releases account, global, tier, and model counters.
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h1.HoldID, SettleReason: "free_access_unavailable", Now: now}); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]int64{
		"acct_v1":                       0,
		freeAccessGlobalAccount:         1,
		freeAccessTierKey("test_drive"): 1,
		freeAccessModelKey("m1-free"):   1,
	} {
		got, _ := freeAccessCountTx(ctx, store.db, day, key)
		if got != want {
			t.Fatalf("counter %q after 0-token release = %d, want %d", key, got, want)
		}
	}
	// Late admit must reject test_drive explicitly (even for a known account with $0 paid_credits).
	if _, err := store.db.ExecContext(ctx, `INSERT INTO prepaid_balances (account_id, paid_credits, spent_credits) VALUES ('acct_v1', 0, 0)`); err != nil {
		t.Fatal(err)
	}
	late := RoutedLateAdmission{
		RoutedHoldAdmission: freeModelAdmission("acct_v1", "late_td", "m1-free", true, now),
		OfflineAdmittedAt:   now,
		CapCredits:          1_000_000,
		OfflineClass:        RoutedOfflineClassFreeAccess,
	}
	late.HoldID = "rh_abcdef0123456789abcdef0123456789"
	if _, err := store.LateAdmitRoutedHold(ctx, late); !errors.Is(err, ErrRoutedLateAdmitNotEligible) {
		t.Fatalf("test_drive late admit must be refused, got %v", err)
	}
	// Frozen / Stripe-blocked account must be refused.
	seedAdditionalPrepaidDeposit(t, store, "acct_blk", "n-blk", 5_000_000, now)
	if _, err := store.FreezeAccount(ctx, "acct_blk", "test freeze", now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AdmitRoutedHold(ctx, freeModelAdmission("acct_blk", "blk1", "m2-free", true, now)); !errors.Is(err, ErrRoutedInsufficientPrepaid) {
		t.Fatalf("Stripe-blocked account must be refused, got %v", err)
	}
	// *-prefixed account IDs are reserved for synthetic counters and rejected.
	if _, err := store.AdmitRoutedHold(ctx, freeModelAdmission("*m:m1-free", "star1", "m1-free", true, now)); !errors.Is(err, ErrRoutedInvalid) {
		t.Fatalf("*-prefixed account_id must be rejected, got %v", err)
	}
	// Free model cannot be late-admitted as offline_class unlimited (terminal not-eligible).
	lateUnl := late
	lateUnl.FreeAccess = false
	lateUnl.RequestID = "late_unl"
	lateUnl.HoldID = "rh_11111111111111111111111111111111"
	lateUnl.OfflineClass = RoutedOfflineClassUnlimited
	if _, err := store.LateAdmitRoutedHold(ctx, lateUnl); !errors.Is(err, ErrRoutedLateAdmitNotEligible) {
		t.Fatalf("free model under offline_class unlimited must be not-eligible, got %v", err)
	}
	// Successful multi-model late admit for entry_paid increments all 4 counters and releases symmetrically.
	seedAdditionalPrepaidDeposit(t, store, "acct_late_ep", "n-late-ep", 5_000_000, now)
	lateEP := RoutedLateAdmission{
		RoutedHoldAdmission: freeModelAdmission("acct_late_ep", "late_ep_1", "m2-free", false, now),
		OfflineAdmittedAt:   now,
		CapCredits:          1_000_000,
		OfflineClass:        RoutedOfflineClassFreeAccess,
	}
	lateEP.HoldID = "rh_22222222222222222222222222222222"
	hLateEP, err := store.LateAdmitRoutedHold(ctx, lateEP)
	if err != nil || !hLateEP.FreeAccessApplied || hLateEP.FreeAccessTier != config.FreeAccessTierEntryPaid {
		t.Fatalf("entry_paid late admit failed: hold=%+v err=%v", hLateEP, err)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: hLateEP.HoldID, SettleReason: "free_access_unavailable", Now: now}); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]int64{
		"acct_late_ep":                  0,
		freeAccessTierKey("entry_paid"): 0,
		freeAccessModelKey("m2-free"):   0,
	} {
		if got, _ := freeAccessCountTx(ctx, store.db, day, key); got != want {
			t.Fatalf("counter %q after late-admit 0-token release = %d, want %d", key, got, want)
		}
	}
	// Legacy -> multi-model mid-day switch carries *m:<model> count over.
	store2 := openTestBillingStore(t)
	enableFreeAccessForTest(store2, 10, 10)
	seedFreePlanAccount(t, store2, "acct_mig", "starter", PlanCatalog()[0].PriceCredits, now)
	if _, err := admitFree(t, store2, "acct_mig", "mig1", now); err != nil {
		t.Fatal(err)
	}
	if got, _ := freeAccessCountTx(ctx, store2.db, day, freeAccessModelKey(freeTestModel)); got != 1 {
		t.Fatalf("legacy mode must track *m:<model> for mid-day switch: got %d, want 1", got)
	}
	swCfg := config.FreeAccessConfig{
		Enabled:             true,
		GlobalDailyRequests: 0, // must fall back to DefaultFreeAccessGlobalDaily
		Models: []config.FreeAccessModelConfig{
			{Model: freeTestModel, MinTier: config.FreeAccessTierEntryPaid, GlobalDailyRequests: 1},
		},
	}
	if swCfg.EffectiveGlobalDailyRequests() != config.DefaultFreeAccessGlobalDaily {
		t.Fatalf("omitted GlobalDailyRequests must fall back to %d, got %d", config.DefaultFreeAccessGlobalDaily, swCfg.EffectiveGlobalDailyRequests())
	}
	store2.SetFreeAccessConfig(swCfg)
	if _, err := store2.AdmitRoutedHold(ctx, freeModelAdmission("acct_mig", "mig2", freeTestModel, false, now)); !errors.Is(err, ErrFreeAccessGlobalLimit) {
		t.Fatalf("mid-day switch to multi-model must enforce carried-over model cap, got %v", err)
	}
	// Closing a pre-deploy legacy hold (free_access_model_counted=0) must NOT
	// decrement *m:<model> even when a post-deploy hold already incremented it.
	legacyHoldID := "rh_33333333333333333333333333333333"
	if _, err := store2.db.ExecContext(ctx, `
INSERT INTO routed_holds (
    hold_id, account_id, request_id, model, normalized_model, funding, day,
    max_prompt_tokens, max_output_tokens, bound_credits, promo_bound_credits, stripe_funded,
    prompt_rate_per_mtok, prompt_cache_hit_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm,
    wholesale_applied, unlimited_applied, unlimited_provisional_units, free_access_applied, free_access_tier, free_access_model_counted,
    status, created_at
) VALUES (?, 'acct_mig', 'req_pre_deploy', ?, 'legacy-no-row', 'prepaid', ?,
    1000, 100, 0, 0, 0, 100, 100, 100, 1000000, 0, 0, 0, 1, '', 0, 'active', ?)`,
		legacyHoldID, freeTestModel, day, now.UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if _, err := store2.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: legacyHoldID, SettleReason: "free_access_unavailable", Now: now}); err != nil {
		t.Fatal(err)
	}
	if got, _ := freeAccessCountTx(ctx, store2.db, day, freeAccessModelKey(freeTestModel)); got != 1 {
		t.Fatalf("closing pre-deploy legacy hold must not decrement *m:<model>: got %d, want 1", got)
	}
}

func TestFreeAccessCounterMetadataAndLateAdmitBoundaries(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	day := freeAccessDay(now)

	// 1. Legacy online + late admit both persist free_access_model_counted=1 and release cleanly from DB.
	leg := openTestBillingStore(t)
	leg.SetRoutedLateAdmitEnabled(true)
	enableFreeAccessForTest(leg, 10, 10)
	seedFreePlanAccount(t, leg, "acct_leg", "starter", PlanCatalog()[0].PriceCredits, now)
	hLegOn, err := admitFree(t, leg, "acct_leg", "leg_on", now)
	if err != nil {
		t.Fatal(err)
	}
	lateLeg := RoutedLateAdmission{
		RoutedHoldAdmission: freeAdmission("acct_leg", "leg_late", now),
		OfflineAdmittedAt:   now,
		CapCredits:          1_000_000,
		OfflineClass:        RoutedOfflineClassFreeAccess,
	}
	lateLeg.HoldID = "rh_44444444444444444444444444444444"
	hLegLate, err := leg.LateAdmitRoutedHold(ctx, lateLeg)
	if err != nil {
		t.Fatal(err)
	}
	for _, hid := range []string{hLegOn.HoldID, hLegLate.HoldID} {
		var counted int
		var tier string
		if err := leg.db.QueryRowContext(ctx, `SELECT free_access_model_counted, free_access_tier FROM routed_holds WHERE hold_id = ?`, hid).Scan(&counted, &tier); err != nil {
			t.Fatal(err)
		}
		if counted != 1 || tier != "" {
			t.Fatalf("legacy hold %s: counted=%d tier=%q, want 1 / empty", hid, counted, tier)
		}
		if _, err := leg.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: hid, SettleReason: "free_access_unavailable", Now: now}); err != nil {
			t.Fatal(err)
		}
	}
	for key, want := range map[string]int64{
		"acct_leg":                        0,
		freeAccessGlobalAccount:           0,
		freeAccessModelKey(freeTestModel): 0,
	} {
		if got, _ := freeAccessCountTx(ctx, leg.db, day, key); got != want {
			t.Fatalf("legacy counter %q after 0-token release = %d, want %d", key, got, want)
		}
	}

	// 2. Multi-model late-admit enforces all 4 cap boundaries (account, tier, model, overall).
	for _, tc := range []struct {
		name      string
		setupKey  string
		setupUsed int64
	}{
		{"account_cap", "acct_b", 1},
		{"tier_cap", freeAccessTierKey(config.FreeAccessTierEntryPaid), 2},
		{"model_cap", freeAccessModelKey("b-free"), 3},
		{"global_cap", freeAccessGlobalAccount, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openTestBillingStore(t)
			st.SetRoutedLateAdmitEnabled(true)
			st.SetFreeAccessConfig(config.FreeAccessConfig{
				Enabled:             true,
				GlobalDailyRequests: 4,
				Models: []config.FreeAccessModelConfig{
					{Model: "b-free", PaidModel: "b", MinTier: config.FreeAccessTierEntryPaid, GlobalDailyRequests: 3},
				},
				Tiers: config.FreeAccessTiersConfig{
					TestDrive:                  config.FreeAccessTierConfig{PerAccountDailyRequests: 1, GlobalDailyRequests: 1},
					EntryPaid:                  config.FreeAccessTierConfig{PerAccountDailyRequests: 1, GlobalDailyRequests: 2},
					ProPlus:                    config.FreeAccessTierConfig{PerAccountDailyRequests: 1, GlobalDailyRequests: 2},
					EntryPaidMinDepositCredits: 5_000_000,
				},
			})
			seedAdditionalPrepaidDeposit(t, st, "acct_b", "n-b", 5_000_000, now)
			if _, err := st.db.ExecContext(ctx, `INSERT INTO free_access_usage(day, account_id, requests) VALUES (?, ?, ?)`, day, tc.setupKey, tc.setupUsed); err != nil {
				t.Fatal(err)
			}
			la := RoutedLateAdmission{
				RoutedHoldAdmission: freeModelAdmission("acct_b", "la_"+tc.name, "b-free", false, now),
				OfflineAdmittedAt:   now,
				CapCredits:          1_000_000,
				OfflineClass:        RoutedOfflineClassFreeAccess,
			}
			la.HoldID = "rh_55555555555555555555555555555555"
			if _, err := st.LateAdmitRoutedHold(ctx, la); !errors.Is(err, ErrRoutedLateAdmitNotEligible) {
				t.Fatalf("%s: want ErrRoutedLateAdmitNotEligible, got %v", tc.name, err)
			}
		})
	}

	// 3. Multi-model hold closed with 0 tokens AFTER SIGHUP switch back to legacy mode
	// still releases all 4 counters (*t:<tier>, *m:<model>, *, and account).
	sw := openTestBillingStore(t)
	sw.SetFreeAccessConfig(config.FreeAccessConfig{
		Enabled:             true,
		GlobalDailyRequests: 10,
		Models: []config.FreeAccessModelConfig{
			{Model: "swap-free", PaidModel: "swap", MinTier: config.FreeAccessTierEntryPaid, GlobalDailyRequests: 10},
		},
	})
	seedAdditionalPrepaidDeposit(t, sw, "acct_sw", "n-sw", 5_000_000, now)
	hSW, err := sw.AdmitRoutedHold(ctx, freeModelAdmission("acct_sw", "sw_1", "swap-free", false, now))
	if err != nil {
		t.Fatal(err)
	}
	enableFreeAccessForTest(sw, 10, 10)
	if _, err := sw.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: hSW.HoldID, SettleReason: "free_access_unavailable", Now: now}); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]int64{
		"acct_sw":                       0,
		freeAccessGlobalAccount:         0,
		freeAccessTierKey("entry_paid"): 0,
		freeAccessModelKey("swap-free"): 0,
	} {
		if got, _ := freeAccessCountTx(ctx, sw.db, day, key); got != want {
			t.Fatalf("counter %q after multi->legacy 0-token release = %d, want %d", key, got, want)
		}
	}
}

func TestValidateFreeAccessRateCard(t *testing.T) {
	pos := config.RateCardEntry{PromptCreditsPerMtok: 100, CompletionCreditsPerMtok: 200}
	zero := config.RateCardEntry{PromptCreditsPerMtok: 0, CompletionCreditsPerMtok: 200}
	rewards := config.RewardsConfig{
		RateCard: map[string]config.RateCardEntry{
			"default":                           pos,
			"deepseek/deepseek-v4.1-flash-1214": pos,
			"deepseek/deepseek-v4.1-flash":      pos,
			"zai-org/glm-5.3-flash":             pos,
			"vendor/unmapped-model":             pos,
			"shared-key":                        zero,
		},
	}
	routed := config.RoutedRateCard{
		"routed-only": pos,
		"shared-key":  pos, // overridden to zero by rewards.RateCard
	}
	valid := config.FreeAccessConfig{
		Enabled: true,
		Models: []config.FreeAccessModelConfig{
			{Model: "deepseek-v4.1-flash-1214-free", MinTier: config.FreeAccessTierTestDrive, GlobalDailyRequests: 100},
			{Model: "deepseek-v4.1-flash-1017-free", PaidModel: "deepseek-v4.1-flash", MinTier: config.FreeAccessTierEntryPaid, GlobalDailyRequests: 100},
			{Model: "glm-5.3-flash-free", PaidModel: "z-ai/glm-5.3-flash", MinTier: config.FreeAccessTierEntryPaid, GlobalDailyRequests: 100},
			{Model: "routed-only-free", MinTier: config.FreeAccessTierProPlus, GlobalDailyRequests: 100},
		},
	}
	if err := ValidateFreeAccessRateCard(valid, rewards, routed, nil); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	for _, tc := range []struct {
		name    string
		model   config.FreeAccessModelConfig
		overlay map[string]string
	}{
		{"unpriced", config.FreeAccessModelConfig{Model: "missing-free", GlobalDailyRequests: 10}, nil},
		{"typo_paid_model_not_masked", config.FreeAccessModelConfig{Model: "deepseek-v4.1-flash-1214-free", PaidModel: "deepseek/typo", GlobalDailyRequests: 10}, nil},
		{"rewards_zero_overrides_routed", config.FreeAccessModelConfig{Model: "shared-key-free", GlobalDailyRequests: 10}, nil},
		{"unmapped_vendor_namespace", config.FreeAccessModelConfig{Model: "unmapped-model-free", GlobalDailyRequests: 10}, nil},
		{"mismatched_namespace", config.FreeAccessModelConfig{Model: "x-free", PaidModel: "org-b/deepseek-v4.1-flash", GlobalDailyRequests: 10}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.FreeAccessConfig{Enabled: true, Models: []config.FreeAccessModelConfig{tc.model}}
			if err := ValidateFreeAccessRateCard(cfg, rewards, routed, tc.overlay); err == nil {
				t.Fatalf("case %s should fail validation", tc.name)
			}
		})
	}
	// Dynamic overlay resolves an otherwise unmapped vendor namespace.
	overlayCfg := config.FreeAccessConfig{Enabled: true, Models: []config.FreeAccessModelConfig{{Model: "unmapped-model-free", GlobalDailyRequests: 10}}}
	if err := ValidateFreeAccessRateCard(overlayCfg, rewards, routed, map[string]string{"unmapped-model": "vendor/unmapped-model"}); err != nil {
		t.Fatalf("overlay-backed model rejected: %v", err)
	}
}

func TestGetFreeAccessAccountSummary(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 30, 15, 30, 0, 0, time.UTC)
	day := freeAccessDay(now)
	wantReset := "2026-12-31T00:00:00Z"

	store := openTestBillingStore(t)

	// Invalid aggregate prefix refused.
	if _, err := store.GetFreeAccessAccountSummary(ctx, "*m:gpt-6-luna-free", true, now); !errors.Is(err, ErrRoutedInvalid) {
		t.Fatalf("expected ErrRoutedInvalid for '*' prefix, got %v", err)
	}

	// Disabled config.
	got, err := store.GetFreeAccessAccountSummary(ctx, "acct_off", true, now)
	if err != nil {
		t.Fatalf("disabled summary: %v", err)
	}
	if got.Enabled || got.Tier != "none" || got.Entitled || got.DailyLimit != 0 || got.UsedToday != 0 || got.RemainingToday != 0 || got.ResetsAtUTC != wantReset {
		t.Fatalf("unexpected disabled summary: %+v", got)
	}

	// Legacy single-model mode.
	enableFreeAccessForTest(store, 2, 100)
	got, err = store.GetFreeAccessAccountSummary(ctx, "acct_legacy_none", true, now)
	if err != nil {
		t.Fatalf("legacy unentitled: %v", err)
	}
	if !got.Enabled || got.Tier != "none" || got.Entitled || got.DailyLimit != 0 || got.RemainingToday != 0 || got.ResetsAtUTC != wantReset {
		t.Fatalf("unexpected legacy unentitled summary: %+v", got)
	}

	seedFreePlanAccount(t, store, "acct_legacy_paid", "starter", 9_000_000, now)
	if _, err := admitFree(t, store, "acct_legacy_paid", "req-leg-1", now); err != nil {
		t.Fatalf("admitFree 1: %v", err)
	}
	got, err = store.GetFreeAccessAccountSummary(ctx, "acct_legacy_paid", false, now)
	if err != nil {
		t.Fatalf("legacy paid: %v", err)
	}
	if !got.Enabled || got.Tier != config.FreeAccessTierEntryPaid || !got.Entitled || got.DailyLimit != 2 || got.UsedToday != 1 || got.RemainingToday != 1 || got.ResetsAtUTC != wantReset {
		t.Fatalf("unexpected legacy paid summary: %+v", got)
	}

	// Exhausted cap clamps remaining_today to 0 (even if usage row exceeds limit).
	if _, err := store.db.ExecContext(ctx, `INSERT INTO free_access_usage (day, account_id, requests) VALUES (?, ?, 5) ON CONFLICT(day, account_id) DO UPDATE SET requests = 5`, day, "acct_legacy_paid"); err != nil {
		t.Fatalf("seed usage overflow: %v", err)
	}
	got, err = store.GetFreeAccessAccountSummary(ctx, "acct_legacy_paid", false, now)
	if err != nil {
		t.Fatalf("legacy exhausted: %v", err)
	}
	if got.RemainingToday != 0 || got.UsedToday != 5 || got.DailyLimit != 2 {
		t.Fatalf("unexpected legacy exhausted summary: %+v", got)
	}

	// Multi-model tiered mode.
	multiCfg := config.FreeAccessConfig{
		Enabled:             true,
		GlobalDailyRequests: 1000,
		Models: []config.FreeAccessModelConfig{
			{Model: "gpt-6-luna-free", PaidModel: "gpt-6-luna", MinTier: config.FreeAccessTierTestDrive, GlobalDailyRequests: 500},
			{Model: "deepseek-v4.1-flash-1214-free", PaidModel: "deepseek-v4.1-flash-1214", MinTier: config.FreeAccessTierEntryPaid, GlobalDailyRequests: 500},
		},
	}
	store.SetFreeAccessConfig(multiCfg)

	// Unverified account with no deposit -> none.
	got, err = store.GetFreeAccessAccountSummary(ctx, "acct_unverified", false, now)
	if err != nil || !got.Enabled || got.Tier != "none" || got.Entitled || got.DailyLimit != 0 {
		t.Fatalf("unexpected unverified summary: %+v err=%v", got, err)
	}

	// Verified account -> test_drive (25/day).
	got, err = store.GetFreeAccessAccountSummary(ctx, "acct_td", true, now)
	if err != nil || !got.Enabled || got.Tier != config.FreeAccessTierTestDrive || !got.Entitled || got.DailyLimit != 25 || got.UsedToday != 0 || got.RemainingToday != 25 {
		t.Fatalf("unexpected test_drive summary: %+v err=%v", got, err)
	}

	// $5 paid deposit -> entry_paid (100/day).
	seedAdditionalPrepaidDeposit(t, store, "acct_ep", "n-ep", 5_000_000, now)
	got, err = store.GetFreeAccessAccountSummary(ctx, "acct_ep", false, now)
	if err != nil || !got.Enabled || got.Tier != config.FreeAccessTierEntryPaid || !got.Entitled || got.DailyLimit != 100 || got.RemainingToday != 100 {
		t.Fatalf("unexpected entry_paid summary: %+v err=%v", got, err)
	}

	// Pro plan -> pro_plus (250/day).
	seedFreePlanAccount(t, store, "acct_pp", "pro", 49_000_000, now)
	got, err = store.GetFreeAccessAccountSummary(ctx, "acct_pp", false, now)
	if err != nil || !got.Enabled || got.Tier != config.FreeAccessTierProPlus || !got.Entitled || got.DailyLimit != 250 || got.RemainingToday != 250 {
		t.Fatalf("unexpected pro_plus summary: %+v err=%v", got, err)
	}

	// Open dispute/clawback blocks entitlement while preserving used_today.
	if _, err := store.db.ExecContext(ctx, `INSERT INTO free_access_usage (day, account_id, requests) VALUES (?, ?, 3)`, day, "acct_pp"); err != nil {
		t.Fatalf("seed usage: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO prepaid_stripe_customers (account_id, stripe_customer_id, dispute_frozen, clawback_owed_credits, created_at_utc, updated_at_utc)
VALUES ('acct_pp', 'cus_pp_frozen', 1, 0, datetime('now'), datetime('now'))`); err != nil {
		t.Fatalf("seed dispute freeze: %v", err)
	}
	got, err = store.GetFreeAccessAccountSummary(ctx, "acct_pp", true, now)
	if err != nil || !got.Enabled || got.Tier != "none" || got.Entitled || got.DailyLimit != 0 || got.UsedToday != 3 || got.RemainingToday != 0 {
		t.Fatalf("unexpected dispute-blocked summary: %+v err=%v", got, err)
	}
}
