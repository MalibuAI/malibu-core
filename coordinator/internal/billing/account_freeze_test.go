package billing

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

func freezeDeposit(t *testing.T, s *Store, account, customer, pi string, credits int64, now time.Time) {
	t.Helper()
	if _, err := s.BindStripeCustomer(context.Background(), account, customer, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreditStripeDeposit(context.Background(), StripeDepositInput{
		EventID: "evt_" + pi, EventType: "payment_intent.succeeded", PaymentIntentID: pi,
		AccountID: account, StripeCustomerID: customer, AmountCredits: credits,
		Source: "checkout", SavePaymentMethod: true, PaymentMethodID: "pm_1", CardBrand: "visa", CardLast4: "4242",
	}, now); err != nil {
		t.Fatal(err)
	}
}

func TestOperatorFreezeBlocksSpendAndKeepsBalance(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	seedPrepaidAccount(t, store, "acct_f", 10_000_000)
	admitPrepaidOneToOne(t, store, "acct_f", "before", "", 1_000_000)

	changed, err := store.FreezeAccount(ctx, "acct_f", "under review", now)
	if err != nil || !changed {
		t.Fatalf("freeze: %v %v", changed, err)
	}
	if changed, err := store.FreezeAccount(ctx, "acct_f", "again", now); err != nil || changed {
		t.Fatalf("repeat freeze must be a no-op: %v %v", changed, err)
	}
	bal, err := store.PrepaidBalanceFor(ctx, "acct_f")
	if err != nil || !bal.AccountFrozen || bal.StripeDisputeFrozen || bal.Available() != 0 || bal.USDCAvailable() != 0 || bal.RawUSDCAvailable() != 9_000_000 {
		t.Fatalf("frozen balance %+v err=%v", bal, err)
	}
	if ok, err := store.HasSpendablePrepaidBalance(ctx, "acct_f"); err != nil || ok {
		t.Fatalf("frozen account spendable: %v %v", ok, err)
	}
	if d, err := store.AdmitPrepaid(ctx, "acct_f", "fleet", "m", 1_000, true, now); err != nil || d.Held || !d.Short {
		t.Fatalf("fleet hold on a frozen account: %+v %v", d, err)
	}
	if routedOfflineEligibleShape(bal, false, false, "m") {
		t.Fatal("a frozen account must not be offline eligible")
	}
	if other, err := store.AccountFrozen(ctx, "acct_other"); err != nil || other {
		t.Fatalf("other account frozen: %v %v", other, err)
	}

	if n, err := store.UnfreezeAccount(ctx, "acct_f", "verified", 0, now.Add(time.Hour)); err != nil || n != 1 {
		t.Fatalf("unfreeze: %d %v", n, err)
	}
	if n, err := store.UnfreezeAccount(ctx, "acct_f", "verified", 0, now.Add(time.Hour)); err != nil || n != 0 {
		t.Fatalf("repeat unfreeze: %d %v", n, err)
	}
	if bal, err := store.PrepaidBalanceFor(ctx, "acct_f"); err != nil || bal.Available() != 9_000_000 {
		t.Fatalf("balance after unfreeze %+v %v", bal, err)
	}
	// A second freeze is a new row; the first stays as history.
	if changed, err := store.FreezeAccount(ctx, "acct_f", "second", now.Add(2*time.Hour)); err != nil || !changed {
		t.Fatalf("second freeze: %v %v", changed, err)
	}
	st, err := store.AccountFreezeStatusFor(ctx, "acct_f")
	if err != nil || !st.Frozen || !st.SpendBlocked || st.UnspentPaidCredits != 9_000_000 || len(st.Freezes) != 2 ||
		st.Freezes[0].Note != "second" || st.Freezes[1].ReleaseNote != "verified" || st.Freezes[1].ReleasedAtUTC == "" {
		t.Fatalf("status %+v %v", st, err)
	}
	if _, err := store.db.Exec(`DELETE FROM account_freezes`); err == nil {
		t.Fatal("freeze history must not be deletable")
	}
	for _, q := range []string{
		`UPDATE account_freezes SET note = 'x'`,
		`UPDATE account_freezes SET released_at_utc = '' WHERE released_at_utc <> ''`,
		`UPDATE account_freezes SET release_note = 'x' WHERE released_at_utc <> ''`,
	} {
		if _, err := store.db.Exec(q); err == nil {
			t.Fatalf("freeze history must not be editable: %s", q)
		}
	}
}

func TestFreezeNoteValidation(t *testing.T) {
	store := newTestStripeBillingStore(t)
	for _, note := range []string{"", "  ", "a\nb", "\xff", strings.Repeat("x", accountFreezeMaxNote+1)} {
		if _, err := store.FreezeAccount(context.Background(), "acct_n", note, time.Now()); !errors.Is(err, ErrPrepaidInvalid) {
			t.Fatalf("note %q: %v", note, err)
		}
		if _, err := store.UnfreezeAccount(context.Background(), "acct_n", note, 0, time.Now()); !errors.Is(err, ErrPrepaidInvalid) {
			t.Fatalf("unfreeze note %q: %v", note, err)
		}
	}
}

func TestFraudWarningFreezeOutlivesWonDispute(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	if _, _, err := store.FreezeOnFraudWarning(ctx, "issfr_1", "pi_w", "made_with_stolen_card", now); !errors.Is(err, ErrStripePaymentNotFound) {
		t.Fatalf("unknown payment: %v", err)
	}
	freezeDeposit(t, store, "acct_w", "cus_w", "pi_w", 20_000_000, now)
	acct, frozen, err := store.FreezeOnFraudWarning(ctx, "issfr_1", "pi_w", "made_with_stolen_card", now)
	if err != nil || acct != "acct_w" || !frozen {
		t.Fatalf("warning: %q %v %v", acct, frozen, err)
	}
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_d", "dp_w", "pi_w", 20_000_000, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_dc", "dp_w", "won", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	bal, err := store.PrepaidBalanceFor(ctx, "acct_w")
	if err != nil || bal.StripeDisputeFrozen || !bal.AccountFrozen || bal.Available() != 0 || bal.RawUSDCAvailable() != 20_000_000 {
		t.Fatalf("a won dispute must not clear the freeze: %+v %v", bal, err)
	}
	// A refund still takes the balance back from a frozen account.
	if _, err := store.ApplyStripeRefund(ctx, "evt_r", "pi_w", 5_000_000, now.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if bal, _ := store.PrepaidBalanceFor(ctx, "acct_w"); bal.RawUSDCAvailable() != 15_000_000 || bal.StripeClawbackOwed != 0 {
		t.Fatalf("refund on a frozen account: %+v", bal)
	}
	// Money that lands after the freeze is kept but not spendable.
	freezeDeposit(t, store, "acct_w", "cus_w", "pi_w2", 10_000_000, now.Add(2*time.Hour))
	if bal, _ := store.PrepaidBalanceFor(ctx, "acct_w"); bal.RawUSDCAvailable() != 25_000_000 || bal.Available() != 0 {
		t.Fatalf("late deposit: %+v", bal)
	}

	if n, err := store.UnfreezeAccount(ctx, "acct_w", "verified", 0, now.Add(3*time.Hour)); err != nil || n != 1 {
		t.Fatalf("unfreeze: %d %v", n, err)
	}
	// A redelivered warning does not undo the release; a new warning freezes.
	if _, frozen, err := store.FreezeOnFraudWarning(ctx, "issfr_1", "pi_w", "", now.Add(4*time.Hour)); err != nil || frozen {
		t.Fatalf("redelivery refroze: %v %v", frozen, err)
	}
	if _, frozen, err := store.FreezeOnFraudWarning(ctx, "issfr_2", "pi_w2", "", now.Add(4*time.Hour)); err != nil || !frozen {
		t.Fatalf("new warning: %v %v", frozen, err)
	}
	list, err := store.ActiveAccountFreezes(ctx)
	if err != nil || len(list) != 1 || list[0].WarningID != "issfr_2" || list[0].Source != AccountFreezeSourceFraudWarning {
		t.Fatalf("active list %+v %v", list, err)
	}
}

func TestFreezePausesAutoRechargeAndCardPlans(t *testing.T) {
	store := newTestStripeBillingStore(t)
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled, cfg.RevocationEnabled = true, true
	store.SetUnlimitedPlanConfig(cfg)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	freezeDeposit(t, store, "acct_ar", "cus_ar", "pi_ar", 1_000_000, now)
	on, trigger, amount, monthly := true, int64(5_000_000), int64(25_000_000), int64(200_000_000)
	limits := AutoRechargeLimits{MinTopUpCredits: 9_000_000, MaxTopUpCredits: 500_000_000, MaxMonthlyCapCredit: 10_000_000_000}
	patch := AutoRechargePatch{Enabled: &on, TriggerCredits: &trigger, RechargeCredits: &amount, MonthlyCapCredits: &monthly}
	if _, err := store.PatchAutoRechargeSettings(ctx, "acct_ar", patch, limits, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FreezeAccount(ctx, "acct_ar", "review", now); err != nil {
		t.Fatal(err)
	}
	if got, err := store.ClaimDueAutoRecharges(ctx, now, 10, time.Minute, CardTopUpLimits{}); err != nil || len(got) != 0 {
		t.Fatalf("auto-recharge claimed for a frozen account: %+v %v", got, err)
	}
	if _, err := store.PatchAutoRechargeSettings(ctx, "acct_ar", patch, limits, now); !errors.Is(err, ErrStripeAccountFrozen) {
		t.Fatalf("enable auto-recharge while frozen: %v", err)
	}
	if _, err := store.UnlimitedCheckoutPrecheck(ctx, "acct_ar", "monthly", 1, now); !errors.Is(err, ErrStripeAccountFrozen) {
		t.Fatalf("unlimited checkout while frozen: %v", err)
	}
	// An account without a Stripe customer is covered too.
	if _, err := store.FreezeAccount(ctx, "acct_nocus", "review", now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UnlimitedCheckoutPrecheck(ctx, "acct_nocus", "monthly", 1, now); !errors.Is(err, ErrStripeAccountFrozen) {
		t.Fatalf("unlimited checkout without a customer: %v", err)
	}
	if _, err := store.UnfreezeAccount(ctx, "acct_ar", "ok", 0, now); err != nil {
		t.Fatal(err)
	}
	if got, err := store.ClaimDueAutoRecharges(ctx, now, 10, time.Minute, CardTopUpLimits{}); err != nil || len(got) != 1 {
		t.Fatalf("auto-recharge must resume after unfreeze: %+v %v", got, err)
	}
}

func TestUnfreezeKeepsNewerFreeze(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	freezeDeposit(t, store, "acct_u", "cus_u", "pi_u", 20_000_000, now)
	if _, err := store.FreezeAccount(ctx, "acct_u", "review", now); err != nil {
		t.Fatal(err)
	}
	st, err := store.AccountFreezeStatusFor(ctx, "acct_u")
	if err != nil || len(st.Freezes) != 1 {
		t.Fatalf("status %+v %v", st, err)
	}
	if _, _, err := store.FreezeOnFraudWarning(ctx, "issfr_u", "pi_u", "", now); err != nil {
		t.Fatal(err)
	}
	if n, err := store.UnfreezeAccount(ctx, "acct_u", "ok", st.Freezes[0].ID, now); err != nil || n != 1 {
		t.Fatalf("bounded unfreeze: %d %v", n, err)
	}
	if frozen, err := store.AccountFrozen(ctx, "acct_u"); err != nil || !frozen {
		t.Fatalf("the unseen warning must keep the account frozen: %v %v", frozen, err)
	}
}

// Every prepaid admission lane refuses a frozen account, and a hold admitted
// before the freeze still closes and charges.
func TestFreezeRefusesAdmissionAndSettlesOpenHold(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "acct_l", 20_000_000)
	h := admitPrepaidOneToOne(t, store, "acct_l", "open", "", 1_000_000)
	if _, err := store.FreezeAccount(ctx, "acct_l", "review", lateAdmitNow); err != nil {
		t.Fatal(err)
	}
	for _, clamp := range []bool{false, true} {
		for _, funding := range []string{RoutedFundingPrepaid, RoutedFundingAuto} {
			_, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
				AccountID: "acct_l", RequestID: "r-" + funding, Model: "m", NormalizedModel: "m", Funding: funding, ClampOutputTokens: clamp,
				MaxPromptTokens: 10, MaxOutputTokens: 10, PromptRatePerMtok: 1_000_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000, Now: lateAdmitNow,
			})
			if err == nil {
				t.Fatalf("frozen account admitted: funding=%s clamp=%v", funding, clamp)
			}
		}
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h.HoldID, PromptTokens: 1_000_000, Now: lateAdmitNow.Add(time.Minute)}); err != nil {
		t.Fatalf("close a hold admitted before the freeze: %v", err)
	}
	if bal, err := store.PrepaidBalanceFor(ctx, "acct_l"); err != nil || bal.SpentCredits != 1_000_000 || bal.HeldCredits != 0 || bal.RawUSDCAvailable() != 19_000_000 {
		t.Fatalf("settled balance %+v %v", bal, err)
	}
}
