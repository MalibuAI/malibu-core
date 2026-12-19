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
