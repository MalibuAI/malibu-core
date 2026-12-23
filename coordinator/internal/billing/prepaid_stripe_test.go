package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

func newTestStripeBillingStore(t *testing.T) *Store {
	t.Helper()
	_, store := newRequestAndBillingStores(t)
	return store
}

func TestStripeDepositIdempotencyAndCustomerBinding(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

	if _, err := store.BindStripeCustomer(ctx, "acct_1", "cus_1", now); err != nil {
		t.Fatalf("BindStripeCustomer: %v", err)
	}

	// Mismatched customer must fail closed.
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID:          "evt_bad",
		EventType:        "payment_intent.succeeded",
		PaymentIntentID:  "pi_1",
		AccountID:        "acct_1",
		StripeCustomerID: "cus_other",
		AmountCredits:    10_000_000,
	}, now); !errors.Is(err, ErrStripeCustomerMismatch) {
		t.Fatalf("expected ErrStripeCustomerMismatch, got %v", err)
	}

	// First credit via checkout.session.completed.
	res, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID:           "evt_1",
		EventType:         "checkout.session.completed",
		PaymentIntentID:   "pi_1",
		AccountID:         "acct_1",
		StripeCustomerID:  "cus_1",
		CheckoutSessionID: "cs_1",
		AmountCredits:     25_000_000,
	}, now)
	if err != nil {
		t.Fatalf("CreditStripeDeposit #1: %v", err)
	}
	if res.AlreadyProcessed || res.AlreadyCredited || res.NetPaidCredits != 25_000_000 {
		t.Fatalf("unexpected result #1: %+v", res)
	}

	// Duplicate event_id is a no-op.
	res2, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID:          "evt_1",
		EventType:        "checkout.session.completed",
		PaymentIntentID:  "pi_1",
		AccountID:        "acct_1",
		StripeCustomerID: "cus_1",
		AmountCredits:    25_000_000,
	}, now)
	if err != nil || !res2.AlreadyProcessed {
		t.Fatalf("expected AlreadyProcessed on duplicate event_id, got %+v err=%v", res2, err)
	}

	// Second event (payment_intent.succeeded) for same payment_intent_id saves card without double-crediting.
	res3, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID:           "evt_2",
		EventType:         "payment_intent.succeeded",
		PaymentIntentID:   "pi_1",
		AccountID:         "acct_1",
		StripeCustomerID:  "cus_1",
		AmountCredits:     25_000_000,
		SavePaymentMethod: true,
		PaymentMethodID:   "pm_card_1",
		CardBrand:         "visa",
		CardLast4:         "4242",
	}, now)
	if err != nil || !res3.AlreadyCredited {
		t.Fatalf("expected AlreadyCredited on same payment_intent_id, got %+v err=%v", res3, err)
	}

	bal, err := store.PrepaidBalanceFor(ctx, "acct_1")
	if err != nil {
		t.Fatalf("PrepaidBalanceFor: %v", err)
	}
	if bal.PaidCredits != 25_000_000 || bal.Available() != 25_000_000 {
		t.Fatalf("expected 25_000_000 paid/available, got %+v", bal)
	}
	cust, ok, err := store.GetStripeCustomer(ctx, "acct_1")
	if err != nil || !ok || cust.DefaultPaymentMethodID != "pm_card_1" || cust.CardLast4 != "4242" {
		t.Fatalf("expected saved pm_card_1/4242, got %+v ok=%v err=%v", cust, ok, err)
	}
}

func TestStripeRefundConservationAndClawbackOffset(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

	// Out-of-order refund before payment is credited must return ErrStripePaymentNotFound
	// and NOT poison prepaid_stripe_events so Stripe's retry succeeds later.
	if _, err := store.ApplyStripeRefund(ctx, "evt_ref_early", "pi_refund", 5_000_000, now); !errors.Is(err, ErrStripePaymentNotFound) {
		t.Fatalf("expected ErrStripePaymentNotFound for out-of-order refund, got %v", err)
	}

	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID:          "evt_topup",
		EventType:        "payment_intent.succeeded",
		PaymentIntentID:  "pi_refund",
		AccountID:        "acct_r",
		StripeCustomerID: "cus_r",
		AmountCredits:    20_000_000,
	}, now); err != nil {
		t.Fatalf("credit: %v", err)
	}

	// Simulate $15 already spent.
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 15000000 WHERE account_id = 'acct_r'`); err != nil {
		t.Fatalf("spend update: %v", err)
	}

	// Full $20 refund: only $5 is unspent, so paid_credits drops to $15 (preserving spent <= paid)
	// and $15 shortfall is recorded in clawback_owed_credits.
	if _, err := store.ApplyStripeRefund(ctx, "evt_ref_1", "pi_refund", 20_000_000, now); err != nil {
		t.Fatalf("ApplyStripeRefund: %v", err)
	}
	bal, err := store.PrepaidBalanceFor(ctx, "acct_r")
	if err != nil {
		t.Fatalf("PrepaidBalanceFor: %v", err)
	}
	if bal.PaidCredits != 15_000_000 || bal.SpentCredits != 15_000_000 {
		t.Fatalf("BalanceConservation violated: %+v", bal)
	}
	if bal.StripeClawbackOwed != 15_000_000 || bal.Available() != 0 || !bal.StripeBlocked() {
		t.Fatalf("expected clawback_owed=15M and blocked, got %+v", bal)
	}

	// New $25 top-up offsets $15 clawback first, crediting net $10 to paid_credits.
	res, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID:          "evt_topup_2",
		EventType:        "payment_intent.succeeded",
		PaymentIntentID:  "pi_2",
		AccountID:        "acct_r",
		StripeCustomerID: "cus_r",
		AmountCredits:    25_000_000,
	}, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("CreditStripeDeposit #2: %v", err)
	}
	if res.ClawbackOffset != 15_000_000 || res.NetPaidCredits != 10_000_000 {
		t.Fatalf("expected offset=15M net=10M, got %+v", res)
	}
	bal, err = store.PrepaidBalanceFor(ctx, "acct_r")
	if err != nil {
		t.Fatalf("PrepaidBalanceFor #2: %v", err)
	}
	if bal.StripeClawbackOwed != 0 || bal.Available() != 10_000_000 || bal.StripeBlocked() {
		t.Fatalf("expected unblocked with 10M available, got %+v", bal)
	}
}

func TestStripeDisputeFreezesInferenceAdmitsAndUnfreezesOnWon(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID:          "evt_c1",
		EventType:        "payment_intent.succeeded",
		PaymentIntentID:  "pi_d1",
		AccountID:        "acct_d",
		StripeCustomerID: "cus_d",
		AmountCredits:    20_000_000,
	}, now); err != nil {
		t.Fatalf("credit: %v", err)
	}
	// Also grant promo credit to verify dispute_frozen blocks even promo spend.
	if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := grantPromoCreditsTx(ctx, conn, "acct_d", "admin_grant", 5_000_000, "ref_1", "{}", now)
		return err
	}); err != nil {
		t.Fatalf("grantPromoCreditsTx: %v", err)
	}

	// Open dispute for $10 (leaving $10 paid + $5 promo unclawed, yet frozen).
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_disp_1", "dp_1", "pi_d1", 10_000_000, now); err != nil {
		t.Fatalf("ApplyStripeDisputeCreated: %v", err)
	}
	// A subsequent charge.refunded for $10 on the same PI must NOT double-clawback.
	if _, err := store.ApplyStripeRefund(ctx, "evt_ref_after_disp", "pi_d1", 10_000_000, now); err != nil {
		t.Fatalf("ApplyStripeRefund after dispute: %v", err)
	}
	balFrozen, err := store.PrepaidBalanceFor(ctx, "acct_d")
	if err != nil || balFrozen.PaidCredits != 10_000_000 {
		t.Fatalf("expected 10M paid_credits (no double clawback), got %+v err=%v", balFrozen, err)
	}
	// Fleet prepaid admit must be blocked (Short: true, Held: false).
	dec, err := store.AdmitPrepaid(ctx, "acct_d", "req_blocked", "llama-70b", 1_000_000, true, now)
	if err != nil {
		t.Fatalf("AdmitPrepaid: %v", err)
	}
	if dec.Held || !dec.Short {
		t.Fatalf("expected frozen account admit to be rejected as Short, got %+v", dec)
	}

	// Dispute won: restores $10 and unfreezes account.
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_disp_won", "dp_1", "won", now.Add(time.Hour)); err != nil {
		t.Fatalf("ApplyStripeDisputeClosed: %v", err)
	}
	dec2, err := store.AdmitPrepaid(ctx, "acct_d", "req_ok", "llama-70b", 1_000_000, true, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("AdmitPrepaid after won: %v", err)
	}
	if !dec2.Held || dec2.Short {
		t.Fatalf("expected admit to succeed after dispute won, got %+v", dec2)
	}
}

func TestStripeDepositsExcludedFromCryptoAffiliateCommissions(t *testing.T) {
	store := newTestStripeBillingStore(t)
	cfg := config.DefaultAffiliateConfig()
	cfg.Enabled = true
	store.SetAffiliateConfig(cfg)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

	// Attribute acct_buyer to acct_ref.
	dash, err := store.GetAffiliateDashboard(ctx, "acct_ref", 1001, 10, now)
	if err != nil {
		t.Fatalf("GetAffiliateDashboard: %v", err)
	}
	if _, _, err := store.AttributeReferral(ctx, "acct_buyer", 2002, dash.Code, time.Time{}, "signup", now); err != nil {
		t.Fatalf("AttributeReferral: %v", err)
	}

	// Fund acct_buyer via Stripe only.
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID:          "evt_aff_1",
		EventType:        "payment_intent.succeeded",
		PaymentIntentID:  "pi_aff_1",
		AccountID:        "acct_buyer",
		StripeCustomerID: "cus_buyer",
		AmountCredits:    50_000_000,
	}, now); err != nil {
		t.Fatalf("CreditStripeDeposit: %v", err)
	}

	// No referral promo bonus should have been granted on card deposit.
	bal, err := store.PrepaidBalanceFor(ctx, "acct_buyer")
	if err != nil {
		t.Fatalf("PrepaidBalanceFor: %v", err)
	}
	if bal.PromoGranted != 0 {
		t.Fatalf("expected 0 promo bonus on Stripe deposit, got %d", bal.PromoGranted)
	}

	// Simulate spend: must accrue 0 affiliate commission.
	err = store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return store.accrueAffiliateCommissionTx(ctx, conn, "acct_buyer", "routed", "routed:1:req1", "m", "m", 20_000_000, 20_000_000, 0, now)
	})
	if err != nil {
		t.Fatalf("accrueAffiliateCommissionTx: %v", err)
	}
	var ledgerRows int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM affiliate_ledger WHERE referred_account_id = 'acct_buyer'`).Scan(&ledgerRows); err != nil {
		t.Fatalf("count affiliate_ledger: %v", err)
	}
	if ledgerRows != 0 {
		t.Fatalf("expected 0 affiliate_ledger rows for Stripe-funded spend, got %d", ledgerRows)
	}
}

func TestPriorCryptoSpendExhaustionBlocksStripeFleetAffiliate(t *testing.T) {
	probeReqStore, probeStore := newRequestAndBillingStores(t)
	unit := writeAllowanceAttempt(t, probeReqStore, probeStore, "acct_probe_f", "req_probe_f", "coord_probe_f", 0, "provider-a")
	if unit <= 0 {
		t.Fatalf("expected positive unit gross credits, got %d", unit)
	}

	reqStore, store := newRequestAndBillingStores(t)
	cfg := config.DefaultAffiliateConfig()
	cfg.Enabled = true
	store.SetAffiliateConfig(cfg)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

	dash, err := store.GetAffiliateDashboard(ctx, "acct_ref2", 1002, 10, now)
	if err != nil {
		t.Fatalf("GetAffiliateDashboard: %v", err)
	}
	if _, _, err := store.AttributeReferral(ctx, "acct_buyer2", 2003, dash.Code, time.Time{}, "signup", now); err != nil {
		t.Fatalf("AttributeReferral: %v", err)
	}

	// Deposit 10*unit crypto USDC (referral grants 10% = 1*unit promo)
	// and consume 100% of crypto USDC via one real fleet hold + settlement.
	// Fleet is USDC-only under C5, so the 1*unit promo bonus stays untouched.
	if _, err := store.BeginPrepaidPayment(ctx, PrepaidPayment{
		Payer: "0xcryptobuyer2", Nonce: "0xnonce-crypto2", AccountID: "acct_buyer2",
		PayTo: "0xpayto", AmountCredits: 10 * unit, FromBlock: 1, ValidBefore: now.Add(time.Hour).Unix(),
	}, now); err != nil {
		t.Fatalf("BeginPrepaidPayment: %v", err)
	}
	if err := store.CreditPrepaidPayment(ctx, "0xcryptobuyer2", "0xnonce-crypto2", "0xhashcrypto2", now); err != nil {
		t.Fatalf("CreditPrepaidPayment: %v", err)
	}
	dec1, err := store.AdmitPrepaid(ctx, "acct_buyer2", "req_fleet_1", "model-a", 10*unit, true, now)
	if err != nil || !dec1.Held {
		t.Fatalf("AdmitPrepaid #1: dec=%+v err=%v", dec1, err)
	}
	if err := store.ClosePrepaidHold(ctx, "acct_buyer2", "req_fleet_1", now.Add(time.Second)); err != nil {
		t.Fatalf("ClosePrepaidHold #1: %v", err)
	}
	for i := range 10 {
		writeAllowanceAttempt(t, reqStore, store, "acct_buyer2", "req_fleet_1", fmt.Sprintf("coord_fleet_1_%d", i), 0, "provider-a")
	}
	if _, err := store.ChargePrepaidHolds(ctx, now.Add(2*time.Minute), time.Hour); err != nil {
		t.Fatalf("ChargePrepaidHolds #1: %v", err)
	}
	balAfterCrypto, err := store.PrepaidBalanceFor(ctx, "acct_buyer2")
	if err != nil {
		t.Fatalf("PrepaidBalanceFor: %v", err)
	}
	if balAfterCrypto.USDCAvailable() != 0 || balAfterCrypto.PromoAvailable() != unit {
		t.Fatalf("expected crypto exhausted and promo untouched on Fleet under C5, got %+v", balAfterCrypto)
	}

	// Now deposit 5*unit via reversible Stripe card and settle a second real fleet request req_fleet_2.
	if _, err := store.BindStripeCustomer(ctx, "acct_buyer2", "cus_buyer2", now); err != nil {
		t.Fatalf("BindStripeCustomer: %v", err)
	}
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID:          "evt_aff_2",
		EventType:        "payment_intent.succeeded",
		PaymentIntentID:  "pi_aff_2",
		AccountID:        "acct_buyer2",
		StripeCustomerID: "cus_buyer2",
		AmountCredits:    5 * unit,
	}, now); err != nil {
		t.Fatalf("CreditStripeDeposit: %v", err)
	}
	dec2, err := store.AdmitPrepaid(ctx, "acct_buyer2", "req_fleet_2", "model-a", unit, true, now.Add(3*time.Minute))
	if err != nil || !dec2.Held {
		t.Fatalf("AdmitPrepaid #2: dec=%+v err=%v", dec2, err)
	}
	if err := store.ClosePrepaidHold(ctx, "acct_buyer2", "req_fleet_2", now.Add(3*time.Minute+time.Second)); err != nil {
		t.Fatalf("ClosePrepaidHold #2: %v", err)
	}
	writeAllowanceAttempt(t, reqStore, store, "acct_buyer2", "req_fleet_2", "coord_fleet_2", 0, "provider-a")
	if _, err := store.ChargePrepaidHolds(ctx, now.Add(5*time.Minute), time.Hour); err != nil {
		t.Fatalf("ChargePrepaidHolds #2: %v", err)
	}

	// req_fleet_1 (crypto) accrued 1 row; req_fleet_2 (Stripe after crypto exhausted) MUST accrue 0 rows.
	var totalRows, stripeReqRows int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM affiliate_ledger WHERE referred_account_id = 'acct_buyer2'`).Scan(&totalRows); err != nil {
		t.Fatalf("count affiliate_ledger: %v", err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM affiliate_ledger WHERE referred_account_id = 'acct_buyer2' AND source_ref_id = 'fleet:acct_buyer2:req_fleet_2'`).Scan(&stripeReqRows); err != nil {
		t.Fatalf("count req_fleet_2 affiliate_ledger: %v", err)
	}
	if totalRows != 1 || stripeReqRows != 0 {
		balDbg, _ := store.PrepaidBalanceFor(ctx, "acct_buyer2")
		t.Fatalf("unit=%d bal=%+v expected exactly 1 affiliate row (from req_fleet_1 crypto) and 0 for Stripe req_fleet_2, got total=%d stripeReq=%d", unit, balDbg, totalRows, stripeReqRows)
	}
}

func TestNonReferredFleetSpendExhaustsStripeSellerHeadroom(t *testing.T) {
	probeReqStore, probeStore := newRequestAndBillingStores(t)
	unit := writeAllowanceAttempt(t, probeReqStore, probeStore, "acct_probe_nr", "req_probe_nr", "coord_probe_nr", 0, "provider-a")
	if unit <= 0 {
		t.Fatalf("expected positive unit gross credits, got %d", unit)
	}

	reqStore, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

	// Non-referred buyer deposits crypto USDC and spends 100% of it on fleet.
	if _, err := store.BeginPrepaidPayment(ctx, PrepaidPayment{
		Payer: "0xnonref_fleet", Nonce: "0xnonce-nr-fleet", AccountID: "acct_nr_fleet",
		PayTo: "0xpayto", AmountCredits: unit, FromBlock: 1, ValidBefore: now.Add(time.Hour).Unix(),
	}, now); err != nil {
		t.Fatalf("BeginPrepaidPayment: %v", err)
	}
	if err := store.CreditPrepaidPayment(ctx, "0xnonref_fleet", "0xnonce-nr-fleet", "0xhashnrfleet", now); err != nil {
		t.Fatalf("CreditPrepaidPayment: %v", err)
	}
	dec1, err := store.AdmitPrepaid(ctx, "acct_nr_fleet", "req_nr_fleet_1", "model-a", unit, true, now)
	if err != nil || !dec1.Held {
		t.Fatalf("AdmitPrepaid: dec=%+v err=%v", dec1, err)
	}
	if err := store.ClosePrepaidHold(ctx, "acct_nr_fleet", "req_nr_fleet_1", now.Add(time.Second)); err != nil {
		t.Fatalf("ClosePrepaidHold: %v", err)
	}
	writeAllowanceAttempt(t, reqStore, store, "acct_nr_fleet", "req_nr_fleet_1", "coord_nr_fleet_1", 0, "provider-a")
	if _, err := store.ChargePrepaidHolds(ctx, now.Add(2*time.Minute), time.Hour); err != nil {
		t.Fatalf("ChargePrepaidHolds: %v", err)
	}

	// Buyer then deposits Stripe and routes to a supplier offer: crypto headroom is 0 -> SellerEarnedCredits == 0.
	if _, err := store.BindStripeCustomer(ctx, "acct_nr_fleet", "cus_nr_fleet", now); err != nil {
		t.Fatalf("BindStripeCustomer: %v", err)
	}
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_nr_fleet", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_nr_fleet",
		AccountID: "acct_nr_fleet", StripeCustomerID: "cus_nr_fleet", AmountCredits: 50_000,
	}, now); err != nil {
		t.Fatalf("CreditStripeDeposit: %v", err)
	}
	hold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct_nr_fleet", RequestID: "req_nr_routed_2", Model: "qwen/qwen-4-35b-a3b-uncensored",
		NormalizedModel: "qwen-4-35b-a3b-uncensored", Funding: RoutedFundingPrepaid,
		MaxPromptTokens: 1000, MaxOutputTokens: 1000, PromptRatePerMtok: 1_000, CompletionRateMtok: 2_000,
		GlobalMultiplierPPM: 1_000_000, Now: now.Add(3 * time.Minute),
	})
	if err != nil {
		t.Fatalf("AdmitRoutedHold: %v", err)
	}
	if !hold.StripeFunded {
		t.Fatalf("expected StripeFunded=true after crypto exhausted on fleet, got %+v", hold)
	}
	cls, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID: hold.HoldID, PromptTokens: 1000, CompletionTokens: 1000, SettleReason: "completed",
		SupplierOfferID: "off_nr_fleet", SellerAccountID: "acct-seller-nr-fleet",
		SellerPayoutAddress: "0x2222222222222222222222222222222222222222", SellerEarnedCredits: 2_500, Now: now.Add(4 * time.Minute),
	})
	if err != nil {
		t.Fatalf("CloseRoutedHold: %v", err)
	}
	if cls.SellerEarnedCredits != 0 {
		t.Fatalf("expected 0 SellerEarnedCredits on Stripe spend after non-referred fleet exhausted crypto, got %d", cls.SellerEarnedCredits)
	}
	// Verify routed_charge_suppliers is append-only (no silent UPDATE/DELETE of settled attribution).
	if _, err := store.db.ExecContext(ctx, `UPDATE routed_charge_suppliers SET seller_earned_credits = 999 WHERE supplier_offer_id = 'off_nr_fleet'`); err == nil {
		t.Fatalf("expected UPDATE on routed_charge_suppliers to abort via append-only trigger")
	}
	if _, err := store.db.ExecContext(ctx, `DELETE FROM routed_charge_suppliers WHERE supplier_offer_id = 'off_nr_fleet'`); err == nil {
		t.Fatalf("expected DELETE on routed_charge_suppliers to abort via append-only trigger")
	}
}

func TestAutoRechargeSingleFlightMonthlyCapAndCircuitBreaker(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	limits := AutoRechargeLimits{
		MinTopUpCredits:     10_000_000,
		MaxTopUpCredits:     500_000_000,
		MaxMonthlyCapCredit: 10_000_000_000,
	}

	// Enabling without a saved card must fail.
	enabled := true
	if _, err := store.PatchAutoRechargeSettings(ctx, "acct_ar", AutoRechargePatch{Enabled: &enabled}, limits, now); !errors.Is(err, ErrStripeNoPaymentMethod) {
		t.Fatalf("expected ErrStripeNoPaymentMethod, got %v", err)
	}

	// Credit with saved card, then spend down below trigger ($5).
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID:           "evt_ar_init",
		EventType:         "payment_intent.succeeded",
		PaymentIntentID:   "pi_ar_init",
		AccountID:         "acct_ar",
		StripeCustomerID:  "cus_ar",
		AmountCredits:     10_000_000,
		SavePaymentMethod: true,
		PaymentMethodID:   "pm_ar_1",
		CardBrand:         "visa",
		CardLast4:         "4242",
	}, now); err != nil {
		t.Fatalf("credit: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 8000000 WHERE account_id = 'acct_ar'`); err != nil {
		t.Fatalf("spend: %v", err)
	}

	trig := int64(5_000_000)
	rech := int64(20_000_000)
	capAmt := int64(20_000_000)
	if _, err := store.PatchAutoRechargeSettings(ctx, "acct_ar", AutoRechargePatch{
		Enabled:           &enabled,
		TriggerCredits:    &trig,
		RechargeCredits:   &rech,
		MonthlyCapCredits: &capAmt,
	}, limits, now); err != nil {
		t.Fatalf("PatchAutoRechargeSettings: %v", err)
	}

	// Claim #1 succeeds; concurrent Claim #2 returns empty (single-flight lock).
	due, err := store.ClaimDueAutoRecharges(ctx, now, 10, 2*time.Minute, CardTopUpLimits{})
	if err != nil || len(due) != 1 {
		t.Fatalf("expected 1 due auto-recharge, got %+v err=%v", due, err)
	}
	due2, err := store.ClaimDueAutoRecharges(ctx, now.Add(10*time.Second), 10, 2*time.Minute, CardTopUpLimits{})
	if err != nil || len(due2) != 0 {
		t.Fatalf("expected 0 due while inflight, got %+v err=%v", due2, err)
	}

	// Credit the auto-recharge deposit and complete succeeded -> hits monthly cap ($20/$20),
	// so even after cooldown it won't trigger again this month (and spend down again so balance < trigger).
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID:          "pi_sync:pi_ar_1",
		EventType:        "payment_intent.succeeded",
		PaymentIntentID:  "pi_ar_1",
		AccountID:        "acct_ar",
		StripeCustomerID: "cus_ar",
		Source:           "auto_recharge",
		AmountCredits:    20_000_000,
	}, now.Add(4*time.Second)); err != nil {
		t.Fatalf("CreditStripeDeposit auto_recharge: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 28000000 WHERE account_id = 'acct_ar'`); err != nil {
		t.Fatalf("spend #2: %v", err)
	}
	if err := store.CompleteAutoRechargeAttempt(ctx, "acct_ar", due[0].AttemptID, true, false, true, "", 20_000_000, now.Add(5*time.Second)); err != nil {
		t.Fatalf("CompleteAutoRechargeAttempt: %v", err)
	}
	due3, err := store.ClaimDueAutoRecharges(ctx, now.Add(time.Hour), 10, 2*time.Minute, CardTopUpLimits{})
	if err != nil || len(due3) != 0 {
		t.Fatalf("expected 0 due after monthly cap reached, got %+v err=%v", due3, err)
	}

	// Next month: cap resets; ambiguous transport failure (advanceSeq=false) must preserve
	// the exact same deterministic AttemptID so Stripe Idempotency-Key stays identical on retry.
	nextMonth := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	due4, err := store.ClaimDueAutoRecharges(ctx, nextMonth, 10, 2*time.Minute, CardTopUpLimits{})
	if err != nil || len(due4) != 1 {
		t.Fatalf("expected 1 due next month, got %+v err=%v", due4, err)
	}
	if err := store.CompleteAutoRechargeAttempt(ctx, "acct_ar", due4[0].AttemptID, false, false, false, "timeout", 0, nextMonth.Add(time.Second)); err != nil {
		t.Fatalf("CompleteAutoRechargeAttempt ambiguous failure: %v", err)
	}
	due4Retry, err := store.ClaimDueAutoRecharges(ctx, nextMonth.Add(20*time.Minute), 10, 2*time.Minute, CardTopUpLimits{})
	if err != nil || len(due4Retry) != 1 {
		t.Fatalf("expected 1 due on retry after backoff, got %+v err=%v", due4Retry, err)
	}
	if due4Retry[0].AttemptID != due4[0].AttemptID {
		t.Fatalf("expected stable AttemptID across ambiguous retry, got %q != %q", due4Retry[0].AttemptID, due4[0].AttemptID)
	}
	// Hard decline -> trips circuit breaker immediately.
	if err := store.CompleteAutoRechargeAttempt(ctx, "acct_ar", due4Retry[0].AttemptID, false, true, true, "card_declined", 0, nextMonth.Add(21*time.Minute)); err != nil {
		t.Fatalf("CompleteAutoRechargeAttempt hard decline: %v", err)
	}
	st, err := store.GetAutoRechargeSettings(ctx, "acct_ar", nextMonth.Add(time.Minute))
	if err != nil {
		t.Fatalf("GetAutoRechargeSettings: %v", err)
	}
	if st.Enabled || !st.CircuitOpen || st.LastErrorCode != "card_declined" {
		t.Fatalf("expected circuit_open=true and enabled=false after hard decline, got %+v", st)
	}
	due5, err := store.ClaimDueAutoRecharges(ctx, nextMonth.Add(24*time.Hour), 10, 2*time.Minute, CardTopUpLimits{})
	if err != nil || len(due5) != 0 {
		t.Fatalf("expected 0 due while circuit open, got %+v err=%v", due5, err)
	}
}

func TestDirectAndTronDepositsPreserveCryptoHeadroom(t *testing.T) {
	store := newTestStripeBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

	// 1. Direct Base USDC deposit: writes 'credited' row to prepaid_payments before crediting headroom.
	intent, err := store.CreateDepositIntent(ctx, "acct_direct_ch", "0x9999999999999999999999999999999999999999", "wallet", "0x1212121212121212121212121212121212121212", 5_000, 100, now)
	if err != nil {
		t.Fatalf("CreateDepositIntent: %v", err)
	}
	if _, err := store.CreditDirectDeposit(ctx, "acct_direct_ch", intent.ID, "0x1212121212121212121212121212121212121212", "0x9999999999999999999999999999999999999999", "0xdirecttx1", 5_000, 101, now); err != nil {
		t.Fatalf("CreditDirectDeposit: %v", err)
	}

	// 2. Tron TRC-20 deposit: also writes 'credited' row to prepaid_payments before crediting headroom.
	addr, err := store.GetOrCreateTronDepositAddress(ctx, "acct_tron_ch", func(idx uint32) (string, string, error) {
		return "TUEZSdKsoDHQMeZwihtdoBiN46zxhGWYdH", "41c8398e3900b695932631b319c30a0a629880f27c", nil
	}, now)
	if err != nil {
		t.Fatalf("GetOrCreateTronDepositAddress: %v", err)
	}
	if _, err := store.CreditTronDeposit(ctx, "acct_tron_ch", "TSender111111111111111111111111111", addr.TronAddress, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", 5_000, 68_000_200, now.UnixMilli(), now); err != nil {
		t.Fatalf("CreditTronDeposit: %v", err)
	}

	// Verify both rails yield non-zero persisted headroom and non-zero CloseRoutedHold seller payout.
	for i, acct := range []string{"acct_direct_ch", "acct_tron_ch"} {
		var rem int64
		if err := store.db.QueryRowContext(ctx, `SELECT remaining_credits FROM prepaid_crypto_headroom WHERE account_id = ?`, acct).Scan(&rem); err != nil || rem != 5_000 {
			t.Fatalf("%s: expected remaining_credits=5000, got %d err=%v", acct, rem, err)
		}
		hold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID: acct, RequestID: fmt.Sprintf("req-rail-%d", i), Model: "qwen-4-35b-a3b-uncensored",
			NormalizedModel: "qwen-4-35b-a3b-uncensored", Funding: RoutedFundingPrepaid,
			MaxPromptTokens: 1000, MaxOutputTokens: 1000,
			PromptRatePerMtok: 1_000_000, CompletionRateMtok: 2_000_000, GlobalMultiplierPPM: 1_000_000, Now: now.Add(time.Minute),
		})
		if err != nil {
			t.Fatalf("%s AdmitRoutedHold: %v", acct, err)
		}
		cls, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: hold.HoldID, PromptTokens: 1000, CompletionTokens: 1000, SettleReason: "completed",
			SupplierOfferID: fmt.Sprintf("off_rail_%d", i), SellerAccountID: "acct-seller-rail",
			SellerPayoutAddress: "0x2222222222222222222222222222222222222222", SellerEarnedCredits: 2_500, Now: now.Add(2 * time.Minute),
		})
		if err != nil || cls.SellerEarnedCredits != 2_500 {
			t.Fatalf("%s CloseRoutedHold: expected seller payout 2500, got %d err=%v", acct, cls.SellerEarnedCredits, err)
		}
	}
}

func subscribeUnlimitedByCardForTest(t *testing.T, store *Store, account, pi string, amount int64, now time.Time) {
	t.Helper()
	ctx := context.Background()
	if _, err := store.BindStripeCustomer(ctx, account, "cus_"+account, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_" + pi, EventType: "checkout.session.completed", PaymentIntentID: pi,
		AccountID: account, StripeCustomerID: "cus_" + account, CheckoutSessionID: "cs_" + pi, AmountCredits: amount,
	}, now); err != nil {
		t.Fatal(err)
	}
	if st, err := store.SubscribeUnlimited(ctx, account, "", now); err != nil || !st.Active {
		t.Fatalf("subscribe: %+v %v", st, err)
	}
}

func unlimitedRevocationsForTest(t *testing.T, store *Store, account string) (n int, reason, actor string, restored int64) {
	t.Helper()
	if err := store.db.QueryRowContext(context.Background(), `
SELECT COUNT(*), COALESCE(MAX(reason), ''), COALESCE(MAX(actor), ''), COALESCE(SUM(restore_credits), 0)
  FROM plan_fee_revocations WHERE account_id = ?`, account).Scan(&n, &reason, &actor, &restored); err != nil {
		t.Fatal(err)
	}
	return
}

func TestStripeLostDisputeAutoRevokesUnlimitedPlan(t *testing.T) {
	store := newTestStripeBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	subscribeUnlimitedByCardForTest(t, store, "acct_dsp", "pi_dsp", UnlimitedPriceCredits, now)
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_dsp", "dp_dsp", "pi_dsp", UnlimitedPriceCredits, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	// While open, the freeze blocks admission and the plan is not revoked.
	if n, _, _, _ := unlimitedRevocationsForTest(t, store, "acct_dsp"); n != 0 {
		t.Fatalf("an open dispute must not revoke: %d", n)
	}
	if _, err := admitUnlimitedTest(t, store, "acct_dsp", "req_frozen", unlimitedTestModel, now.Add(2*time.Minute)); !errors.Is(err, ErrRoutedInsufficientPrepaid) {
		t.Fatalf("open dispute must block admission, got %v", err)
	}
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_dsp_lost", "dp_dsp", "lost", now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	st, err := store.GetUnlimitedStatus(ctx, "acct_dsp", now.Add(4*time.Minute))
	if err != nil || st.Active {
		t.Fatalf("lost dispute must revoke the plan: %+v %v", st, err)
	}
	n, reason, actor, restored := unlimitedRevocationsForTest(t, store, "acct_dsp")
	if n != 1 || reason != UnlimitedRevokeReasonStripeDispute || actor != UnlimitedRevokeActorStripeWebhook || restored != UnlimitedPriceCredits {
		t.Fatalf("revocation row: n=%d reason=%q actor=%q restored=%d", n, reason, actor, restored)
	}
	// The shortfall is clawed back from the restored fee: nothing owed, no
	// spendable credit left over.
	bal, err := store.PrepaidBalanceFor(ctx, "acct_dsp")
	if err != nil {
		t.Fatal(err)
	}
	if bal.PaidCredits != 0 || bal.SpentCredits != 0 || bal.StripeClawbackOwed != 0 || bal.RawUSDCAvailable() != 0 {
		t.Fatalf("balance after lost dispute: %+v", bal)
	}
	var clawed, short int64
	if err := store.db.QueryRowContext(ctx, `SELECT clawed_back_credits, shortfall_credits FROM prepaid_stripe_disputes WHERE dispute_id = 'dp_dsp'`).Scan(&clawed, &short); err != nil || clawed != UnlimitedPriceCredits || short != 0 {
		t.Fatalf("dispute row clawed=%d shortfall=%d err=%v", clawed, short, err)
	}
	var floor int64
	if err := store.db.QueryRowContext(ctx, `SELECT contract FROM billing_compat_floor WHERE id = 1`).Scan(&floor); err != nil || floor != billingCompatContractUnlimitedRevocation {
		t.Fatalf("compat floor=%d err=%v", floor, err)
	}
	// A replayed close changes nothing.
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_dsp_lost", "dp_dsp", "lost", now.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n2, _, _, r2 := unlimitedRevocationsForTest(t, store, "acct_dsp"); n2 != 1 || r2 != UnlimitedPriceCredits {
		t.Fatalf("replay must not add revocations: n=%d restored=%d", n2, r2)
	}
}

func TestStripeWonDisputeKeepsUnlimitedPlan(t *testing.T) {
	store := newTestStripeBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	subscribeUnlimitedByCardForTest(t, store, "acct_won", "pi_won", UnlimitedPriceCredits, now)
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_won", "dp_won", "pi_won", UnlimitedPriceCredits, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_won_c", "dp_won", "won", now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n, _, _, _ := unlimitedRevocationsForTest(t, store, "acct_won"); n != 0 {
		t.Fatalf("won dispute must not revoke: %d", n)
	}
	st, err := store.GetUnlimitedStatus(ctx, "acct_won", now.Add(3*time.Minute))
	if err != nil || !st.Active {
		t.Fatalf("won dispute keeps the plan: %+v %v", st, err)
	}
	bal, err := store.PrepaidBalanceFor(ctx, "acct_won")
	if err != nil || bal.StripeBlocked() || bal.USDCAvailable() != 0 {
		t.Fatalf("won dispute: no debt, no extra credit: %+v %v", bal, err)
	}
}

func TestStripeLostDisputeCoveredByUnspentBalanceKeepsUnlimitedPlan(t *testing.T) {
	store := newTestStripeBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	subscribeUnlimitedByCardForTest(t, store, "acct_dk", "pi_dk_fee", UnlimitedPriceCredits, now)
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_dk_top", EventType: "checkout.session.completed", PaymentIntentID: "pi_dk_top",
		AccountID: "acct_dk", StripeCustomerID: "cus_acct_dk", CheckoutSessionID: "cs_dk_top", AmountCredits: 10_000_000,
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_dk", "dp_dk", "pi_dk_top", 10_000_000, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_dk_c", "dp_dk", "lost", now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n, _, _, _ := unlimitedRevocationsForTest(t, store, "acct_dk"); n != 0 {
		t.Fatalf("a dispute covered by unspent balance must not revoke: %d", n)
	}
	if st, err := store.GetUnlimitedStatus(ctx, "acct_dk", now.Add(time.Minute)); err != nil || !st.Active {
		t.Fatalf("plan must stay: %+v %v", st, err)
	}
}

func TestStripeRefundShortfallAutoRevokesUnlimitedPlan(t *testing.T) {
	store := newTestStripeBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	subscribeUnlimitedByCardForTest(t, store, "acct_rf", "pi_rf", UnlimitedPriceCredits, now)
	if _, err := store.ApplyStripeRefund(ctx, "evt_rf", "pi_rf", UnlimitedPriceCredits, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	st, err := store.GetUnlimitedStatus(ctx, "acct_rf", now.Add(2*time.Minute))
	if err != nil || st.Active {
		t.Fatalf("refund of the fee payment must revoke the plan: %+v %v", st, err)
	}
	n, reason, actor, restored := unlimitedRevocationsForTest(t, store, "acct_rf")
	if n != 1 || reason != UnlimitedRevokeReasonStripeRefund || actor != UnlimitedRevokeActorStripeWebhook || restored != UnlimitedPriceCredits {
		t.Fatalf("revocation row: n=%d reason=%q actor=%q restored=%d", n, reason, actor, restored)
	}
	bal, err := store.PrepaidBalanceFor(ctx, "acct_rf")
	if err != nil {
		t.Fatal(err)
	}
	if bal.PaidCredits != 0 || bal.SpentCredits != 0 || bal.StripeClawbackOwed != 0 || bal.StripeBlocked() {
		t.Fatalf("balance after refund: %+v", bal)
	}
	if _, err := store.RevokeUnlimited(ctx, RevokeUnlimitedInput{AccountID: "acct_rf", Reason: UnlimitedRevokeReasonOperatorAbuse}, now.Add(3*time.Minute)); !errors.Is(err, ErrUnlimitedNotActive) {
		t.Fatalf("already revoked: expected ErrUnlimitedNotActive, got %v", err)
	}
}

func TestStripePartialThenFullRefundLeavesNoDebt(t *testing.T) {
	store := newTestStripeBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	subscribeUnlimitedByCardForTest(t, store, "acct_pr", "pi_pr", UnlimitedPriceCredits, now)
	if _, err := store.ApplyStripeRefund(ctx, "evt_pr1", "pi_pr", 5_000_000, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	// In the first day the whole fee is unused: it is restored and the refund
	// taken from it, leaving the rest as the customer's balance.
	n, _, _, restored := unlimitedRevocationsForTest(t, store, "acct_pr")
	if n != 1 || restored != UnlimitedPriceCredits {
		t.Fatalf("first-day refund restores the whole unused fee: n=%d restored=%d", n, restored)
	}
	bal, err := store.PrepaidBalanceFor(ctx, "acct_pr")
	if left := UnlimitedPriceCredits - 5_000_000; err != nil || bal.PaidCredits != left || bal.SpentCredits != 0 || bal.USDCAvailable() != left || bal.StripeClawbackOwed != 0 {
		t.Fatalf("after partial refund: %+v %v", bal, err)
	}
	// The rest of the payment refunded later comes out of that balance.
	if _, err := store.ApplyStripeRefund(ctx, "evt_pr2", "pi_pr", UnlimitedPriceCredits, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	bal, err = store.PrepaidBalanceFor(ctx, "acct_pr")
	if err != nil || bal.PaidCredits != 0 || bal.USDCAvailable() != 0 || bal.StripeClawbackOwed != 0 || bal.StripeBlocked() {
		t.Fatalf("after full refund: no debt: %+v %v", bal, err)
	}
}

func TestStripeRefundRestoresOnlyUnservedDays(t *testing.T) {
	store := newTestStripeBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	subscribeUnlimitedByCardForTest(t, store, "acct_half", "pi_half", UnlimitedPriceCredits, now)
	at := now.Add(15*24*time.Hour + time.Hour)
	if _, err := store.ApplyStripeRefund(ctx, "evt_half", "pi_half", UnlimitedPriceCredits, at); err != nil {
		t.Fatal(err)
	}
	// 15 of 30 days were served: half the fee is restored and refunded, the
	// served half stays paid for and the rest of the refund is owed.
	_, _, _, restored := unlimitedRevocationsForTest(t, store, "acct_half")
	if restored != UnlimitedPriceCredits/2 {
		t.Fatalf("restored=%d want %d", restored, UnlimitedPriceCredits/2)
	}
	bal, err := store.PrepaidBalanceFor(ctx, "acct_half")
	if err != nil || bal.StripeClawbackOwed != UnlimitedPriceCredits/2 || bal.SpentCredits != UnlimitedPriceCredits/2 || bal.SpentCredits+bal.HeldCredits > bal.PaidCredits {
		t.Fatalf("after mid-period refund: %+v %v", bal, err)
	}
}

func TestStripeSmallRefundRestoresUnstartedRenewal(t *testing.T) {
	store := newTestStripeBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	subscribeUnlimitedByCardForTest(t, store, "acct_rn", "pi_rn1", UnlimitedPriceCredits, now)
	renewAt := now.Add(PlanDuration - 24*time.Hour + time.Hour)
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_pi_rn2", EventType: "checkout.session.completed", PaymentIntentID: "pi_rn2",
		AccountID: "acct_rn", StripeCustomerID: "cus_acct_rn", CheckoutSessionID: "cs_rn2", AmountCredits: UnlimitedPriceCredits,
	}, renewAt); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SubscribeUnlimited(ctx, "acct_rn", "", renewAt); err != nil {
		t.Fatalf("renew: %v", err)
	}
	if _, err := store.ApplyStripeRefund(ctx, "evt_rn", "pi_rn1", 1_000_000, renewAt.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	// 29 of 30 days of the current period were served; the renewal has not
	// started, so it comes back in full.
	n, _, _, restored := unlimitedRevocationsForTest(t, store, "acct_rn")
	want := UnlimitedPriceCredits + UnlimitedPriceCredits/30
	if n != 2 || restored != want {
		t.Fatalf("n=%d restored=%d want %d", n, restored, want)
	}
	bal, err := store.PrepaidBalanceFor(ctx, "acct_rn")
	if err != nil || bal.USDCAvailable() != want-1_000_000 || bal.StripeClawbackOwed != 0 {
		t.Fatalf("after small refund: %+v %v", bal, err)
	}
}

func TestStripeLostDisputeAfterDebtRepaidKeepsUnlimitedPlan(t *testing.T) {
	store := newTestStripeBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	subscribeUnlimitedByCardForTest(t, store, "acct_rp", "pi_rp", UnlimitedPriceCredits, now)
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_rp", "dp_rp", "pi_rp", UnlimitedPriceCredits, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	// A checkout started before the dispute completes and pays the debt off.
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_rp_top", EventType: "checkout.session.completed", PaymentIntentID: "pi_rp_top",
		AccountID: "acct_rp", StripeCustomerID: "cus_acct_rp", CheckoutSessionID: "cs_rp_top", AmountCredits: UnlimitedPriceCredits,
	}, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_rp_c", "dp_rp", "lost", now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n, _, _, _ := unlimitedRevocationsForTest(t, store, "acct_rp"); n != 0 {
		t.Fatalf("a repaid shortfall must not be collected again: %d revocations", n)
	}
	bal, err := store.PrepaidBalanceFor(ctx, "acct_rp")
	if err != nil || bal.StripeClawbackOwed != 0 || bal.SpentCredits+bal.HeldCredits > bal.PaidCredits {
		t.Fatalf("after lost dispute: %+v %v", bal, err)
	}
	if st, err := store.GetUnlimitedStatus(ctx, "acct_rp", now.Add(4*time.Minute)); err != nil || !st.Active {
		t.Fatalf("plan stays: %+v %v", st, err)
	}
}

func TestStripeLostDisputeCollectsFromBalanceAtClose(t *testing.T) {
	store := newTestStripeBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	subscribeUnlimitedByCardForTest(t, store, "acct_bc", "pi_bc", UnlimitedPriceCredits, now)
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_bc", "dp_bc", "pi_bc", UnlimitedPriceCredits, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	// A crypto deposit during the freeze does not pay the card debt down, but
	// it is unspent balance when the dispute closes.
	seedAdditionalPrepaidDeposit(t, store, "acct_bc", "bc-n1", UnlimitedPriceCredits, now.Add(2*time.Minute))
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_bc_c", "dp_bc", "lost", now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n, _, _, _ := unlimitedRevocationsForTest(t, store, "acct_bc"); n != 0 {
		t.Fatalf("a shortfall covered by balance at close must not revoke: %d", n)
	}
	bal, err := store.PrepaidBalanceFor(ctx, "acct_bc")
	if err != nil || bal.StripeClawbackOwed != 0 || bal.USDCAvailable() != 0 || bal.SpentCredits+bal.HeldCredits > bal.PaidCredits {
		t.Fatalf("after lost dispute: %+v %v", bal, err)
	}
	if st, err := store.GetUnlimitedStatus(ctx, "acct_bc", now.Add(4*time.Minute)); err != nil || !st.Active {
		t.Fatalf("plan stays: %+v %v", st, err)
	}
}

func TestStripeRefundWithRevocationDisabledKeepsLegacyClawback(t *testing.T) {
	store := newTestStripeBillingStore(t)
	cfg := enableUnlimitedSalesForTest(t, store)
	cfg.RevocationEnabled = false
	store.SetUnlimitedPlanConfig(cfg)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	subscribeUnlimitedByCardForTest(t, store, "acct_off", "pi_off", UnlimitedPriceCredits, now)
	if _, err := store.ApplyStripeRefund(ctx, "evt_off", "pi_off", UnlimitedPriceCredits, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n, _, _, _ := unlimitedRevocationsForTest(t, store, "acct_off"); n != 0 {
		t.Fatalf("disabled revocation must write nothing: %d", n)
	}
	if bal, err := store.PrepaidBalanceFor(ctx, "acct_off"); err != nil || bal.StripeClawbackOwed != UnlimitedPriceCredits {
		t.Fatalf("legacy clawback expected: %+v %v", bal, err)
	}
	// With the flag off nothing raises the compat floor to 11, so older
	// colours keep starting.
	var floor int64
	if err := store.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT contract FROM billing_compat_floor WHERE id = 1), 0)`).Scan(&floor); err != nil || floor >= billingCompatContractUnlimitedRevocation {
		t.Fatalf("flag off must leave the compat floor below 11: %d %v", floor, err)
	}
}

func TestStripeRefundOfUnusedTopUpKeepsUnlimitedPlan(t *testing.T) {
	store := newTestStripeBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	subscribeUnlimitedByCardForTest(t, store, "acct_keep", "pi_fee", UnlimitedPriceCredits, now)
	// A separate top-up, left unspent, is refunded in full.
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_top", EventType: "checkout.session.completed", PaymentIntentID: "pi_top",
		AccountID: "acct_keep", StripeCustomerID: "cus_acct_keep", CheckoutSessionID: "cs_top", AmountCredits: 10_000_000,
	}, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeRefund(ctx, "evt_top_rf", "pi_top", 10_000_000, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	st, err := store.GetUnlimitedStatus(ctx, "acct_keep", now.Add(3*time.Minute))
	if err != nil || !st.Active {
		t.Fatalf("refund covered by unspent balance must keep the plan: %+v %v", st, err)
	}
	if n, _, _, _ := unlimitedRevocationsForTest(t, store, "acct_keep"); n != 0 {
		t.Fatalf("no revocation expected, got %d", n)
	}
	bal, err := store.PrepaidBalanceFor(ctx, "acct_keep")
	if err != nil || bal.StripeClawbackOwed != 0 || bal.USDCAvailable() != 0 {
		t.Fatalf("balance after unused top-up refund: %+v %v", bal, err)
	}
}

func TestUnlimitedRestoreRefusedWhileStripeBlocked(t *testing.T) {
	store := newTestStripeBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	// The fee is paid by card; the account then owes a clawback (as after a
	// refund shortfall) while the plan stays active.
	subscribeUnlimitedByCardForTest(t, store, "acct_blk", "pi_blk_fee", UnlimitedPriceCredits, now)
	if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `UPDATE prepaid_stripe_customers SET clawback_owed_credits = 1 WHERE account_id = 'acct_blk'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RevokeUnlimited(ctx, RevokeUnlimitedInput{
		AccountID: "acct_blk", Reason: UnlimitedRevokeReasonOperatorConvertPAYG, RestoreCredits: true,
	}, now.Add(time.Minute)); !errors.Is(err, ErrUnlimitedRestoreBlocked) {
		t.Fatalf("clawback owed: expected ErrUnlimitedRestoreBlocked, got %v", err)
	}
	if st, err := store.GetUnlimitedStatus(ctx, "acct_blk", now.Add(time.Minute)); err != nil || !st.Active {
		t.Fatalf("refused restore must leave the plan active: %+v %v", st, err)
	}
	// A card account cannot be revoked with nothing restored except for abuse.
	for _, reason := range []string{UnlimitedRevokeReasonOperatorRefund, UnlimitedRevokeReasonOperatorOther} {
		if _, err := store.RevokeUnlimited(ctx, RevokeUnlimitedInput{
			AccountID: "acct_blk", Reason: reason,
		}, now.Add(time.Minute)); !errors.Is(err, ErrUnlimitedUseStripeRefund) {
			t.Fatalf("%s without restore on a card account: expected ErrUnlimitedUseStripeRefund, got %v", reason, err)
		}
	}
	if _, err := store.RevokeUnlimited(ctx, RevokeUnlimitedInput{
		AccountID: "acct_blk", Reason: UnlimitedRevokeReasonOperatorConvertPAYG,
	}, now.Add(time.Minute)); !errors.Is(err, ErrPlanInvalidInput) {
		t.Fatalf("convert_payg without restore: expected ErrPlanInvalidInput, got %v", err)
	}
	// With no plan, nothing to revoke wins over the card guard.
	if _, err := store.RevokeUnlimited(ctx, RevokeUnlimitedInput{
		AccountID: "acct_nobody", Reason: UnlimitedRevokeReasonOperatorRefund,
	}, now.Add(time.Minute)); !errors.Is(err, ErrUnlimitedNotActive) {
		t.Fatalf("no plan: expected ErrUnlimitedNotActive, got %v", err)
	}
	// Without restore the operator can still end the plan for abuse.
	res, err := store.RevokeUnlimited(ctx, RevokeUnlimitedInput{
		AccountID: "acct_blk", Reason: UnlimitedRevokeReasonOperatorAbuse,
	}, now.Add(time.Minute))
	if err != nil || res.RevokedCount != 1 || res.RestoredCredits != 0 {
		t.Fatalf("revoke without restore: %+v %v", res, err)
	}
}

func TestStripeWarningClosedInquiryCollectsNothing(t *testing.T) {
	store := newTestStripeBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	subscribeUnlimitedByCardForTest(t, store, "acct_wc", "pi_wc", UnlimitedPriceCredits, now)
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_wc", "dp_wc", "pi_wc", UnlimitedPriceCredits, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_wc_c", "dp_wc", "warning_closed", now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n, _, _, _ := unlimitedRevocationsForTest(t, store, "acct_wc"); n != 0 {
		t.Fatalf("warning_closed must not revoke: %d", n)
	}
	bal, err := store.PrepaidBalanceFor(ctx, "acct_wc")
	if err != nil || bal.PaidCredits != UnlimitedPriceCredits {
		t.Fatalf("warning_closed must not collect: %+v %v", bal, err)
	}
}

func TestStripeLostDisputeLeavesOtherOpenDisputeDebt(t *testing.T) {
	store := newTestStripeBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	half := UnlimitedPriceCredits / 2
	subscribeUnlimitedByCardForTest(t, store, "acct_2d", "pi_2d", UnlimitedPriceCredits, now)
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_2a", "dp_2a", "pi_2d", half, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_2b", "dp_2b", "pi_2d", half, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	// A checkout started before the disputes pays the pooled debt down to half.
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_2d_top", EventType: "checkout.session.completed", PaymentIntentID: "pi_2d_top",
		AccountID: "acct_2d", StripeCustomerID: "cus_acct_2d", CheckoutSessionID: "cs_2d_top", AmountCredits: half,
	}, now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_2a_c", "dp_2a", "lost", now.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	// What remains owed is B's; A's share was paid by the deposit.
	if n, _, _, _ := unlimitedRevocationsForTest(t, store, "acct_2d"); n != 0 {
		t.Fatalf("A's paid-down share must not be collected again: %d", n)
	}
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_2b_c", "dp_2b", "won", now.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	bal, err := store.PrepaidBalanceFor(ctx, "acct_2d")
	if err != nil || bal.StripeClawbackOwed != 0 || bal.SpentCredits+bal.HeldCredits > bal.PaidCredits {
		t.Fatalf("after both close: %+v %v", bal, err)
	}
}

func TestStripeLostDisputePartialCollectionThenDeposit(t *testing.T) {
	store := newTestStripeBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	subscribeUnlimitedByCardForTest(t, store, "acct_pc", "pi_pc", UnlimitedPriceCredits, now)
	at := now.Add(20*24*time.Hour + time.Hour)
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_pc", "dp_pc", "pi_pc", UnlimitedPriceCredits, at); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_pc_c", "dp_pc", "lost", at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	// 20 of 30 days served: a third of the fee is collected, the rest owed.
	collected := UnlimitedPriceCredits * 10 / 30
	owed := UnlimitedPriceCredits - collected
	bal, err := store.PrepaidBalanceFor(ctx, "acct_pc")
	if err != nil || bal.PaidCredits != UnlimitedPriceCredits-collected || bal.StripeClawbackOwed != owed || bal.SpentCredits+bal.HeldCredits > bal.PaidCredits {
		t.Fatalf("after partial collection: %+v %v", bal, err)
	}
	var clawed, shortfall int64
	if err := store.db.QueryRowContext(ctx, `SELECT clawed_back_credits, shortfall_credits FROM prepaid_stripe_disputes WHERE dispute_id = 'dp_pc'`).Scan(&clawed, &shortfall); err != nil || clawed != collected || shortfall != owed {
		t.Fatalf("dispute row: clawed=%d shortfall=%d %v", clawed, shortfall, err)
	}
	// A card deposit pays the rest of the debt; nothing is deducted twice.
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_pc_top", EventType: "checkout.session.completed", PaymentIntentID: "pi_pc_top",
		AccountID: "acct_pc", StripeCustomerID: "cus_acct_pc", CheckoutSessionID: "cs_pc_top", AmountCredits: UnlimitedPriceCredits,
	}, at.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	bal, err = store.PrepaidBalanceFor(ctx, "acct_pc")
	if err != nil || bal.StripeClawbackOwed != 0 || bal.RawUSDCAvailable() != UnlimitedPriceCredits-owed || bal.SpentCredits+bal.HeldCredits > bal.PaidCredits {
		t.Fatalf("after deposit: %+v %v", bal, err)
	}
}
