package billing

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

func seedStripePaygPromo(t *testing.T, store *Store, code string, now time.Time) {
	t.Helper()
	if _, err := store.CreatePromoCode(context.Background(), CreatePromoCodeInput{
		Code:              code,
		Kind:              PromoKindBonusPercent,
		AppliesTo:         PromoAppliesToPaygTopUp,
		AllowedRails:      "stripe_card",
		BonusBps:          2000, // 20%
		MinDepositCredits: 20_000_000,
		MaxBonusCredits:   10_000_000,
		PartnerCode:       "p_stripe",
	}, now); err != nil {
		t.Fatalf("CreatePromoCode(%s): %v", code, err)
	}
}

func TestStripePaygPromo_DefaultExcludesStripeCard(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	p, err := store.CreatePromoCode(context.Background(), CreatePromoCodeInput{
		Code:              "CRYPTOONLY",
		Kind:              PromoKindBonusPercent,
		AppliesTo:         PromoAppliesToPaygTopUp,
		BonusBps:          2000,
		MinDepositCredits: 10_000_000,
		MaxBonusCredits:   10_000_000,
	}, now)
	if err != nil {
		t.Fatalf("CreatePromoCode: %v", err)
	}
	if p.AllowedRails != "base_usdc,tron_trc20" {
		t.Fatalf("default allowed_rails=%q, want base_usdc,tron_trc20", p.AllowedRails)
	}
	if _, err := store.ValidatePaygPromo(context.Background(), "acct_1", "CRYPTOONLY", PromoRailStripeCard, 20_000_000, now); err != ErrPromoIneligible {
		t.Fatalf("stripe_card validate err=%v, want ErrPromoIneligible", err)
	}
}

func TestStripePaygPromo_SpendToUnlockDualWebhookAndVanityPartner(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	if _, err := store.CreatePartner(ctx, Partner{
		Code:                "p_stripe",
		AccountID:           "acct_partner_s",
		UnlimitedShareBps:   2000,
		AttributionTermDays: 365,
		Enabled:             true,
	}, now); err != nil {
		t.Fatalf("CreatePartner: %v", err)
	}
	seedStripePaygPromo(t, store, "CARD20", now)

	// 1. checkout.session.completed arrives FIRST (no card fingerprint yet).
	res1, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID:           "evt_cs_1",
		EventType:         "checkout.session.completed",
		PaymentIntentID:   "pi_card_1",
		AccountID:         "acct_s1",
		StripeCustomerID:  "cus_s1",
		CheckoutSessionID: "cs_s1",
		Source:            "checkout",
		AmountCredits:     25_000_000,
		PromoCode:         "CARD20",
	}, now)
	if err != nil || res1.AlreadyCredited || res1.NetPaidCredits != 25_000_000 {
		t.Fatalf("checkout credit: %+v err=%v", res1, err)
	}
	// Compat floor bumped lazily to 17 on booking.
	var floor int
	if err := store.db.QueryRowContext(ctx, `SELECT contract FROM billing_compat_floor WHERE id = 1`).Scan(&floor); err != nil || floor != billingCompatContractStripePaygPromos {
		t.Fatalf("compat floor=%d err=%v, want %d", floor, err, billingCompatContractStripePaygPromos)
	}
	// Promo must NOT be granted immediately.
	bal, _ := store.PrepaidBalanceFor(ctx, "acct_s1")
	if bal.PromoGranted != 0 {
		t.Fatalf("promo granted before Spend-to-Unlock: %+v", bal)
	}
	pending, err := store.ListPendingStripePromoGrants(ctx, "acct_s1")
	if err != nil || len(pending) != 1 || pending[0].BonusCredits != 5_000_000 {
		t.Fatalf("pending grants=%+v err=%v", pending, err)
	}

	// 2. payment_intent.succeeded arrives SECOND and backfills card_fingerprint.
	res2, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID:          "evt_pi_1",
		EventType:        "payment_intent.succeeded",
		PaymentIntentID:  "pi_card_1",
		AccountID:        "acct_s1",
		StripeCustomerID: "cus_s1",
		Source:           "checkout",
		AmountCredits:    25_000_000,
		CardFingerprint:  "fp_unique_card_01",
		PromoCode:        "CARD20",
	}, now.Add(time.Second))
	if err != nil || !res2.AlreadyCredited {
		t.Fatalf("pi webhook: %+v err=%v, want AlreadyCredited=true", res2, err)
	}

	// 3. Second account trying the same card fingerprint is blocked from booking CARD20.
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID:          "evt_pi_farm",
		EventType:        "payment_intent.succeeded",
		PaymentIntentID:  "pi_card_farm",
		AccountID:        "acct_farm",
		StripeCustomerID: "cus_farm",
		Source:           "checkout",
		AmountCredits:    25_000_000,
		CardFingerprint:  "fp_unique_card_01",
		PromoCode:        "CARD20",
	}, now.Add(2*time.Second)); err != nil {
		t.Fatalf("farm deposit: %v", err)
	}
	farmPending, _ := store.ListPendingStripePromoGrants(ctx, "acct_farm")
	if len(farmPending) != 0 {
		t.Fatalf("expected reused card fingerprint blocked from booking bonus: %+v", farmPending)
	}

	// 4. Before 24h elapsed -> stays pending even if spent.
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 25000000 WHERE account_id = 'acct_s1'`); err != nil {
		t.Fatalf("simulate spend: %v", err)
	}
	if n, err := store.UnlockPendingStripePromoGrants(ctx, 10, now.Add(23*time.Hour)); err != nil || n != 0 {
		t.Fatalf("unlock before 24h: n=%d err=%v", n, err)
	}

	// 5. After 24h elapsed with only partial spend (24M < 25M) -> stays pending.
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 24000000 WHERE account_id = 'acct_s1'`); err != nil {
		t.Fatalf("simulate partial spend: %v", err)
	}
	if n, err := store.UnlockPendingStripePromoGrants(ctx, 10, now.Add(25*time.Hour)); err != nil || n != 0 {
		t.Fatalf("unlock with partial spend: n=%d err=%v", n, err)
	}

	// 6. Auto-recharge never books a promo grant.
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID:          "evt_ar_1",
		EventType:        "payment_intent.succeeded",
		PaymentIntentID:  "pi_ar_1",
		AccountID:        "acct_s1",
		StripeCustomerID: "cus_s1",
		Source:           "auto_recharge",
		AmountCredits:    25_000_000,
		CardFingerprint:  "fp_unique_card_01",
		PromoCode:        "CARD20",
	}, now.Add(25*time.Hour)); err != nil {
		t.Fatalf("auto_recharge deposit: %v", err)
	}
	var arGrants int
	_ = store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pending_promo_grants WHERE payment_intent_id = 'pi_ar_1'`).Scan(&arGrants)
	if arGrants != 0 {
		t.Fatalf("auto_recharge must not book promo grant")
	}

	// 7. Full cumulative spend + 24h -> unlocks bonus and applies vanity partner attribution.
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 25000000 WHERE account_id = 'acct_s1'`); err != nil {
		t.Fatalf("simulate full spend: %v", err)
	}
	if n, err := store.UnlockPendingStripePromoGrants(ctx, 10, now.Add(25*time.Hour)); err != nil || n != 1 {
		t.Fatalf("unlock due grant: n=%d err=%v", n, err)
	}
	bal, _ = store.PrepaidBalanceFor(ctx, "acct_s1")
	if bal.PromoGranted != 5_000_000 {
		t.Fatalf("expected 5M promo granted, got %+v", bal)
	}
	var pCode string
	if err := store.db.QueryRowContext(ctx, `SELECT partner_code FROM partner_attributions WHERE account_id = 'acct_s1'`).Scan(&pCode); err != nil || pCode != "p_stripe" {
		t.Fatalf("vanity partner attr=%q err=%v, want p_stripe", pCode, err)
	}
}

func TestStripePaygPromo_RefundDisputeClawbackAndWonRestore(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	seedStripePaygPromo(t, store, "CLAW20", now)

	// Case A: Pending grant voided immediately on refund.
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_a1", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_a1",
		AccountID: "acct_cb_a", StripeCustomerID: "cus_cb_a", Source: "checkout",
		AmountCredits: 25_000_000, CardFingerprint: "fp_card_a1", PromoCode: "CLAW20",
	}, now); err != nil {
		t.Fatalf("deposit A: %v", err)
	}
	if _, err := store.ApplyStripeRefund(ctx, "evt_ref_a", "pi_a1", 5_000_000, now.Add(time.Minute)); err != nil {
		t.Fatalf("refund A: %v", err)
	}
	var stA string
	_ = store.db.QueryRowContext(ctx, `SELECT status FROM pending_promo_grants WHERE payment_intent_id = 'pi_a1'`).Scan(&stA)
	if stA != "voided" {
		t.Fatalf("pending grant after refund status=%q, want voided", stA)
	}

	// Case B: Granted bonus partially clawed back when refund keeps deposit >= min (25M -> 20M: bonus 5M -> 4M => 1M clawback).
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_b1", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_b1",
		AccountID: "acct_cb_b", StripeCustomerID: "cus_cb_b", Source: "checkout",
		AmountCredits: 25_000_000, CardFingerprint: "fp_card_b1", PromoCode: "CLAW20",
	}, now); err != nil {
		t.Fatalf("deposit B: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 25000000 WHERE account_id = 'acct_cb_b'`); err != nil {
		t.Fatalf("spend B: %v", err)
	}
	if n, err := store.UnlockPendingStripePromoGrants(ctx, 10, now.Add(25*time.Hour)); err != nil || n != 1 {
		t.Fatalf("unlock B: n=%d err=%v", n, err)
	}
	// Hold 4.5M of the 5M promo so only 0.5M is available when 1M clawback fires!
	if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return upsertPromoHoldTx(ctx, conn, "acct_cb_b", "req_hold_b", "routed", 4_500_000, false, now.Add(26*time.Hour))
	}); err != nil {
		t.Fatalf("hold B: %v", err)
	}
	if _, err := store.ApplyStripeRefund(ctx, "evt_ref_b1", "pi_b1", 5_000_000, now.Add(26*time.Hour)); err != nil {
		t.Fatalf("partial refund B: %v", err)
	}
	pBalB, _ := store.PromoBalanceFor(ctx, "acct_cb_b")
	var owedB int64
	_ = store.db.QueryRowContext(ctx, `SELECT clawback_owed_credits FROM prepaid_stripe_customers WHERE account_id = 'acct_cb_b'`).Scan(&owedB)
	if pBalB.GrantedCredits != 4_500_000 || owedB != 5_500_000 {
		// 5M refund shortfall (spent_credits==25M) + 0.5M unrecoverable promo clawback = 5.5M owed!
		t.Fatalf("after partial refund B: granted=%d (want 4500000) owed=%d (want 5500000)", pBalB.GrantedCredits, owedB)
	}

	// Second refund dropping net deposit below min_deposit_credits (20M -> 15M < 20M) claws back remaining 4M (100% total).
	if _, err := store.ApplyStripeRefund(ctx, "evt_ref_b2", "pi_b1", 10_000_000, now.Add(27*time.Hour)); err != nil {
		t.Fatalf("second refund B: %v", err)
	}
	var stB string
	_ = store.db.QueryRowContext(ctx, `SELECT status FROM pending_promo_grants WHERE payment_intent_id = 'pi_b1'`).Scan(&stB)
	if stB != "clawed_back" {
		t.Fatalf("grant B status=%q, want clawed_back", stB)
	}

	// Case C: Dispute created claws back granted bonus; dispute won restores it and clears owed delta.
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_c1", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_c1",
		AccountID: "acct_cb_c", StripeCustomerID: "cus_cb_c", Source: "checkout",
		AmountCredits: 25_000_000, CardFingerprint: "fp_card_c1", PromoCode: "CLAW20",
	}, now); err != nil {
		t.Fatalf("deposit C: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 25000000 WHERE account_id = 'acct_cb_c'`); err != nil {
		t.Fatalf("spend C: %v", err)
	}
	if n, err := store.UnlockPendingStripePromoGrants(ctx, 10, now.Add(25*time.Hour)); err != nil || n != 1 {
		t.Fatalf("unlock C: n=%d err=%v", n, err)
	}
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_dc_c", "dp_c1", "pi_c1", 25_000_000, now.Add(26*time.Hour)); err != nil {
		t.Fatalf("dispute created C: %v", err)
	}
	pBalC, _ := store.PromoBalanceFor(ctx, "acct_cb_c")
	if pBalC.GrantedCredits != 0 {
		t.Fatalf("dispute created C should claw back all 5M promo, got %d", pBalC.GrantedCredits)
	}
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_dw_c", "dp_c1", "won", now.Add(27*time.Hour)); err != nil {
		t.Fatalf("dispute won C: %v", err)
	}
	pBalC, _ = store.PromoBalanceFor(ctx, "acct_cb_c")
	var stC string
	_ = store.db.QueryRowContext(ctx, `SELECT status FROM pending_promo_grants WHERE payment_intent_id = 'pi_c1'`).Scan(&stC)
	if pBalC.GrantedCredits != 5_000_000 || stC != "granted" {
		t.Fatalf("dispute won C should restore 5M promo and status=granted, got granted=%d status=%q", pBalC.GrantedCredits, stC)
	}

	// Report aggregates pending_unlock_credits & clawed_back_credits.
	report, err := store.GetPromoCodeReport(ctx, now.Add(28*time.Hour))
	if err != nil {
		t.Fatalf("GetPromoCodeReport: %v", err)
	}
	found := false
	for _, row := range report {
		if row.Code == "CLAW20" {
			found = true
			if row.ClawedBackCredits != 10_000_000 { // 5M on B + 5M logged on C
				t.Fatalf("CLAW20 clawed_back_credits=%d, want 10000000", row.ClawedBackCredits)
			}
		}
	}
	if !found {
		t.Fatalf("CLAW20 missing from report: %+v", report)
	}
}
