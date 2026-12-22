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

	// 7. Full cumulative spend + 24h (past 10m recheck backoff) -> unlocks bonus and applies vanity partner attribution.
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 25000000 WHERE account_id = 'acct_s1'`); err != nil {
		t.Fatalf("simulate full spend: %v", err)
	}
	if n, err := store.UnlockPendingStripePromoGrants(ctx, 10, now.Add(25*time.Hour+11*time.Minute)); err != nil || n != 1 {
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
			if row.ClawedBackCredits != 5_000_000 { // 5M net on B; C's 5M was reversed on dispute.won
				t.Fatalf("CLAW20 clawed_back_credits=%d, want 5000000", row.ClawedBackCredits)
			}
		}
	}
	if !found {
		t.Fatalf("CLAW20 missing from report: %+v", report)
	}
}

func TestStripePaygPromo_DisputeWonThenRefundMultiDisputeAndPartialRefund(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	seedStripePaygPromo(t, store, "REV20", now)

	// 1. Dispute won -> subsequent refund MUST claw back the restored 5M bonus.
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_r1", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_rev_1",
		AccountID: "acct_rev_1", StripeCustomerID: "cus_rev_1", Source: "checkout",
		AmountCredits: 25_000_000, CardFingerprint: "fp_rev_1", PromoCode: "REV20",
	}, now); err != nil {
		t.Fatalf("deposit rev1: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 25000000 WHERE account_id = 'acct_rev_1'`); err != nil {
		t.Fatalf("spend rev1: %v", err)
	}
	if n, err := store.UnlockPendingStripePromoGrants(ctx, 10, now.Add(25*time.Hour)); err != nil || n != 1 {
		t.Fatalf("unlock rev1: n=%d err=%v", n, err)
	}
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_rd1", "dp_rev_1", "pi_rev_1", 25_000_000, now.Add(26*time.Hour)); err != nil {
		t.Fatalf("dispute created rev1: %v", err)
	}
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_rw1", "dp_rev_1", "won", now.Add(27*time.Hour)); err != nil {
		t.Fatalf("dispute won rev1: %v", err)
	}
	if _, err := store.ApplyStripeRefund(ctx, "evt_rr1", "pi_rev_1", 25_000_000, now.Add(28*time.Hour)); err != nil {
		t.Fatalf("refund after win rev1: %v", err)
	}
	pBal1, _ := store.PromoBalanceFor(ctx, "acct_rev_1")
	var st1 string
	_ = store.db.QueryRowContext(ctx, `SELECT status FROM pending_promo_grants WHERE payment_intent_id = 'pi_rev_1'`).Scan(&st1)
	if pBal1.GrantedCredits != 0 || st1 != "clawed_back" {
		t.Fatalf("refund after dispute-won should claw back restored 5M: granted=%d status=%q", pBal1.GrantedCredits, st1)
	}

	// 2. Multiple disputes on same PI: dp_m1 + dp_m2 both won -> bonus restored.
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_m1", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_md_1",
		AccountID: "acct_md_1", StripeCustomerID: "cus_md_1", Source: "checkout",
		AmountCredits: 25_000_000, CardFingerprint: "fp_md_1", PromoCode: "REV20",
	}, now); err != nil {
		t.Fatalf("deposit md1: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 25000000 WHERE account_id = 'acct_md_1'`); err != nil {
		t.Fatalf("spend md1: %v", err)
	}
	if n, err := store.UnlockPendingStripePromoGrants(ctx, 10, now.Add(25*time.Hour)); err != nil || n != 1 {
		t.Fatalf("unlock md1: n=%d err=%v", n, err)
	}
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_mdc1", "dp_m1", "pi_md_1", 25_000_000, now.Add(26*time.Hour)); err != nil {
		t.Fatalf("dispute m1: %v", err)
	}
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_mdc2", "dp_m2", "pi_md_1", 25_000_000, now.Add(26*time.Hour+time.Minute)); err != nil {
		t.Fatalf("dispute m2: %v", err)
	}
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_mdw1", "dp_m1", "won", now.Add(27*time.Hour)); err != nil {
		t.Fatalf("win m1: %v", err)
	}
	if pBalMid, _ := store.PromoBalanceFor(ctx, "acct_md_1"); pBalMid.GrantedCredits != 0 {
		t.Fatalf("must not restore while dp_m2 open: granted=%d", pBalMid.GrantedCredits)
	}
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_mdw2", "dp_m2", "won", now.Add(28*time.Hour)); err != nil {
		t.Fatalf("win m2: %v", err)
	}
	if pBalM, _ := store.PromoBalanceFor(ctx, "acct_md_1"); pBalM.GrantedCredits != 5_000_000 {
		t.Fatalf("winning both disputes must restore 5M: got %d", pBalM.GrantedCredits)
	}

	// 3. Partial refund ($5 on $25, net $20 >= min) + dispute ($20) + dispute won -> restores 4M, leaves 1M net clawed.
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_p1", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_pd_1",
		AccountID: "acct_pd_1", StripeCustomerID: "cus_pd_1", Source: "checkout",
		AmountCredits: 25_000_000, CardFingerprint: "fp_pd_1", PromoCode: "REV20",
	}, now); err != nil {
		t.Fatalf("deposit pd1: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 25000000 WHERE account_id = 'acct_pd_1'`); err != nil {
		t.Fatalf("spend pd1: %v", err)
	}
	if n, err := store.UnlockPendingStripePromoGrants(ctx, 10, now.Add(25*time.Hour)); err != nil || n != 1 {
		t.Fatalf("unlock pd1: n=%d err=%v", n, err)
	}
	if _, err := store.ApplyStripeRefund(ctx, "evt_pdr1", "pi_pd_1", 5_000_000, now.Add(26*time.Hour)); err != nil {
		t.Fatalf("partial refund pd1: %v", err)
	}
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_pdc1", "dp_pd1", "pi_pd_1", 20_000_000, now.Add(27*time.Hour)); err != nil {
		t.Fatalf("dispute pd1: %v", err)
	}
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_pdw1", "dp_pd1", "won", now.Add(28*time.Hour)); err != nil {
		t.Fatalf("win pd1: %v", err)
	}
	pBalPD, _ := store.PromoBalanceFor(ctx, "acct_pd_1")
	var stPD string
	_ = store.db.QueryRowContext(ctx, `SELECT status FROM pending_promo_grants WHERE payment_intent_id = 'pi_pd_1'`).Scan(&stPD)
	if pBalPD.GrantedCredits != 4_000_000 || stPD != "granted" {
		t.Fatalf("partial refund + dispute won should restore 4M (granted=4M, status=granted), got granted=%d status=%q", pBalPD.GrantedCredits, stPD)
	}
}

func TestStripePaygPromo_QueueRotationNoStarvation(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	cap100 := int64(100)
	if _, err := store.CreatePromoCode(ctx, CreatePromoCodeInput{
		Code: "QUEUE20", Kind: PromoKindBonusPercent, AppliesTo: PromoAppliesToPaygTopUp,
		AllowedRails: "stripe_card", BonusBps: 2000, MinDepositCredits: 20_000_000,
		MaxBonusCredits: 10_000_000, MaxRedemptionsPerAccount: &cap100,
	}, now); err != nil {
		t.Fatalf("CreatePromoCode: %v", err)
	}
	// Seed 55 older due grants with zero spend.
	for i := 0; i < 55; i++ {
		pi := "pi_idle_" + string(rune('a'+i/26)) + string(rune('a'+i%26))
		acct := "acct_idle_" + string(rune('a'+i/26)) + string(rune('a'+i%26))
		fp := "fp_idle_" + string(rune('a'+i/26)) + string(rune('a'+i%26))
		if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
			EventID: "evt_" + pi, EventType: "payment_intent.succeeded", PaymentIntentID: pi,
			AccountID: acct, StripeCustomerID: "cus_" + acct, Source: "checkout",
			AmountCredits: 25_000_000, CardFingerprint: fp, PromoCode: "QUEUE20",
		}, now.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatalf("seed idle %d: %v", i, err)
		}
	}
	// Seed grant #56 with full spend.
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_ready", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_ready_56",
		AccountID: "acct_ready_56", StripeCustomerID: "cus_ready_56", Source: "checkout",
		AmountCredits: 25_000_000, CardFingerprint: "fp_ready_56", PromoCode: "QUEUE20",
	}, now.Add(time.Minute)); err != nil {
		t.Fatalf("seed ready: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 25000000 WHERE account_id = 'acct_ready_56'`); err != nil {
		t.Fatalf("spend ready: %v", err)
	}
	// Tick 1 rotates first 50 idle rows; Tick 2 (1s later) reaches grant #56 and unlocks it!
	n1, err := store.UnlockPendingStripePromoGrants(ctx, 50, now.Add(25*time.Hour))
	if err != nil || n1 != 0 {
		t.Fatalf("tick1: n=%d err=%v", n1, err)
	}
	n2, err := store.UnlockPendingStripePromoGrants(ctx, 50, now.Add(25*time.Hour+time.Second))
	if err != nil || n2 != 1 {
		t.Fatalf("tick2 should unlock grant #56 without starvation: n=%d err=%v", n2, err)
	}
}

func TestStripePaygPromo_ConcurrentSpendOverlapAndNoSelfPoisonAndD5(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	cap2 := int64(2)
	if _, err := store.CreatePromoCode(ctx, CreatePromoCodeInput{
		Code: "REP20", Kind: PromoKindBonusPercent, AppliesTo: PromoAppliesToPaygTopUp,
		AllowedRails: "stripe_card", BonusBps: 2000, MinDepositCredits: 20_000_000,
		MaxBonusCredits: 10_000_000, MaxRedemptionsPerAccount: &cap2,
	}, now); err != nil {
		t.Fatalf("CreatePromoCode REP20: %v", err)
	}
	// 1. Two concurrent $25 deposits before spending anything.
	for _, pi := range []string{"pi_ov_1", "pi_ov_2"} {
		if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
			EventID: "evt_" + pi, EventType: "payment_intent.succeeded", PaymentIntentID: pi,
			AccountID: "acct_ov", StripeCustomerID: "cus_ov", Source: "checkout",
			AmountCredits: 25_000_000, CardFingerprint: "fp_ov_1", PromoCode: "REP20",
		}, now); err != nil {
			t.Fatalf("deposit %s: %v", pi, err)
		}
	}
	// Spending only $25 unlocks ONLY 1 grant, not both.
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 25000000 WHERE account_id = 'acct_ov'`); err != nil {
		t.Fatalf("spend 25M: %v", err)
	}
	if n, err := store.UnlockPendingStripePromoGrants(ctx, 10, now.Add(25*time.Hour)); err != nil || n != 1 {
		t.Fatalf("expected exactly 1 unlock for $25 spend across 2 concurrent $25 grants, got n=%d err=%v", n, err)
	}
	// Spending another $25 ($50 total) unlocks the 2nd grant.
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 50000000 WHERE account_id = 'acct_ov'`); err != nil {
		t.Fatalf("spend 50M: %v", err)
	}
	if n, err := store.UnlockPendingStripePromoGrants(ctx, 10, now.Add(25*time.Hour+11*time.Minute)); err != nil || n != 1 {
		t.Fatalf("expected 2nd unlock after $50 cumulative spend, got n=%d err=%v", n, err)
	}

	// 2. Simultaneous checkout.session.completed for acct_A & acct_B, then backfill same cardFP.
	cap1 := int64(1)
	if _, err := store.CreatePromoCode(ctx, CreatePromoCodeInput{
		Code: "ONCE20", Kind: PromoKindBonusPercent, AppliesTo: PromoAppliesToPaygTopUp,
		AllowedRails: "stripe_card", BonusBps: 2000, MinDepositCredits: 20_000_000,
		MaxBonusCredits: 10_000_000, MaxRedemptionsPerAccount: &cap1,
	}, now); err != nil {
		t.Fatalf("CreatePromoCode ONCE20: %v", err)
	}
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_race_a_cs", EventType: "checkout.session.completed", PaymentIntentID: "pi_race_a",
		AccountID: "acct_race_a", StripeCustomerID: "cus_race_a", CheckoutSessionID: "cs_race_a",
		Source: "checkout", AmountCredits: 25_000_000, PromoCode: "ONCE20",
	}, now); err != nil {
		t.Fatalf("race a cs: %v", err)
	}
	// ValidatePaygPromo MUST see the pending reserved row and reject a 2nd checkout on acct_race_a.
	if _, err := store.ValidatePaygPromo(ctx, "acct_race_a", "ONCE20", PromoRailStripeCard, 25_000_000, now.Add(time.Second)); err != ErrPromoUsedUp {
		t.Fatalf("ValidatePaygPromo with pending grant: err=%v, want ErrPromoUsedUp", err)
	}
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_race_b_cs", EventType: "checkout.session.completed", PaymentIntentID: "pi_race_b",
		AccountID: "acct_race_b", StripeCustomerID: "cus_race_b", CheckoutSessionID: "cs_race_b",
		Source: "checkout", AmountCredits: 25_000_000, PromoCode: "ONCE20",
	}, now.Add(time.Second)); err != nil {
		t.Fatalf("race b cs: %v", err)
	}
	// Backfill B first (voided), then A (MUST NOT be self-poisoned by B's card_fingerprint_limit void!).
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_race_b_pi", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_race_b",
		AccountID: "acct_race_b", StripeCustomerID: "cus_race_b", Source: "checkout",
		AmountCredits: 25_000_000, CardFingerprint: "fp_shared_race", PromoCode: "ONCE20",
	}, now.Add(2*time.Second)); err != nil {
		t.Fatalf("race b pi: %v", err)
	}
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_race_a_pi", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_race_a",
		AccountID: "acct_race_a", StripeCustomerID: "cus_race_a", Source: "checkout",
		AmountCredits: 25_000_000, CardFingerprint: "fp_shared_race", PromoCode: "ONCE20",
	}, now.Add(3*time.Second)); err != nil {
		t.Fatalf("race a pi: %v", err)
	}
	// Insert affiliate attribution for acct_race_a to verify D5 cross-rail consumption on unlock.
	if _, err := store.db.ExecContext(ctx, `INSERT INTO affiliate_attributions (referred_account_id, referrer_account_id, referral_code, source, attributed_at_utc, expires_at_utc, blocked_reason, first_deposit_bonus_granted) VALUES ('acct_race_a', 'acct_ref_x', 'REFX', 'link', ?, ?, '', 0)`, now.Format(promoTSFmt), now.Add(30*24*time.Hour).Format(promoTSFmt)); err != nil {
		t.Fatalf("seed affiliate attr: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 25000000 WHERE account_id IN ('acct_race_a','acct_race_b')`); err != nil {
		t.Fatalf("spend race: %v", err)
	}
	if n, err := store.UnlockPendingStripePromoGrants(ctx, 10, now.Add(25*time.Hour)); err != nil || n != 1 {
		t.Fatalf("expected acct_race_a to unlock and acct_race_b voided, got n=%d err=%v", n, err)
	}
	var stA, stB string
	var refGranted int
	_ = store.db.QueryRowContext(ctx, `SELECT status FROM pending_promo_grants WHERE payment_intent_id = 'pi_race_a'`).Scan(&stA)
	_ = store.db.QueryRowContext(ctx, `SELECT status FROM pending_promo_grants WHERE payment_intent_id = 'pi_race_b'`).Scan(&stB)
	_ = store.db.QueryRowContext(ctx, `SELECT first_deposit_bonus_granted FROM affiliate_attributions WHERE referred_account_id = 'acct_race_a'`).Scan(&refGranted)
	if stA != "granted" || stB != "voided" || refGranted != 1 {
		t.Fatalf("race/D5 result: stA=%q stB=%q refGranted=%d, want granted/voided/1", stA, stB, refGranted)
	}
}

func TestStripePaygPromo_AlreadyCreditedBaselineAndExcludesUnlimitedFees(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	if _, err := store.CreatePromoCode(ctx, CreatePromoCodeInput{
		Code: "FIRST20", Kind: PromoKindBonusPercent, AppliesTo: PromoAppliesToPaygTopUp,
		AllowedRails: "stripe_card", BonusBps: 2000, MinDepositCredits: 20_000_000,
		MaxBonusCredits: 10_000_000, FirstPurchaseOnly: true,
	}, now); err != nil {
		t.Fatalf("CreatePromoCode FIRST20: %v", err)
	}
	// payment_intent.succeeded arrives FIRST without promo_code; checkout.session.completed SECOND with promo_code.
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_first_pi", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_first_1",
		AccountID: "acct_first_1", StripeCustomerID: "cus_first_1", Source: "checkout",
		AmountCredits: 25_000_000, CardFingerprint: "fp_first_1",
	}, now); err != nil {
		t.Fatalf("first pi: %v", err)
	}
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_first_cs", EventType: "checkout.session.completed", PaymentIntentID: "pi_first_1",
		AccountID: "acct_first_1", StripeCustomerID: "cus_first_1", CheckoutSessionID: "cs_first_1",
		Source: "checkout", AmountCredits: 25_000_000, PromoCode: "FIRST20",
	}, now.Add(time.Second)); err != nil {
		t.Fatalf("second cs: %v", err)
	}
	var isFirst int
	if err := store.db.QueryRowContext(ctx, `SELECT is_first_purchase FROM pending_promo_grants WHERE payment_intent_id = 'pi_first_1'`).Scan(&isFirst); err != nil || isFirst != 1 {
		t.Fatalf("expected is_first_purchase=1 on AlreadyCredited booking, got %d err=%v", isFirst, err)
	}
	// Buying a balance-funded Unlimited Plan fee does NOT satisfy metered PAYG Spend-to-Unlock.
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO plan_fee_charges (account_id, tier, event_type, model, funding, price_credits, period_start_ms, period_end_ms, created_at_utc)
VALUES ('acct_first_1', 'unlimited', 'subscribe', 'deepseek/deepseek-v4.1-flash', 'balance', 29000000, ?, ?, ?)`,
		now.UnixMilli(), now.Add(30*24*time.Hour).UnixMilli(), now.Format(promoTSFmt)); err != nil {
		t.Fatalf("insert plan_fee_charges: %v", err)
	}
	if n, err := store.UnlockPendingStripePromoGrants(ctx, 10, now.Add(25*time.Hour)); err != nil || n != 0 {
		t.Fatalf("unlimited plan fee must not unlock PAYG promo: n=%d err=%v", n, err)
	}
}

func TestStripePaygPromo_ThreeDepositOverlapAndCrossRailD5Deferral(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	cap5 := int64(5)
	if _, err := store.CreatePromoCode(ctx, CreatePromoCodeInput{
		Code: "MULTI20", Kind: PromoKindBonusPercent, AppliesTo: PromoAppliesToPaygTopUp,
		AllowedRails: "stripe_card", BonusBps: 2000, MinDepositCredits: 20_000_000,
		MaxBonusCredits: 10_000_000, MaxRedemptionsPerAccount: &cap5,
	}, now); err != nil {
		t.Fatalf("CreatePromoCode MULTI20: %v", err)
	}
	// Architect/Code/Security/Adversarial R2 counterexample:
	// A($20, b=0) + B($20, b=0) -> spend $20 -> C($20, b=20) -> spend $20 (total $40).
	// A and B unlock; C MUST stay pending until total spend reaches $60!
	for _, pi := range []string{"pi_3d_a", "pi_3d_b"} {
		if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
			EventID: "evt_" + pi, EventType: "payment_intent.succeeded", PaymentIntentID: pi,
			AccountID: "acct_3d", StripeCustomerID: "cus_3d", Source: "checkout",
			AmountCredits: 20_000_000, CardFingerprint: "fp_3d", PromoCode: "MULTI20",
		}, now); err != nil {
			t.Fatalf("deposit %s: %v", pi, err)
		}
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 20000000 WHERE account_id = 'acct_3d'`); err != nil {
		t.Fatalf("spend 20M: %v", err)
	}
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_pi_3d_c", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_3d_c",
		AccountID: "acct_3d", StripeCustomerID: "cus_3d", Source: "checkout",
		AmountCredits: 20_000_000, CardFingerprint: "fp_3d", PromoCode: "MULTI20",
	}, now.Add(time.Minute)); err != nil {
		t.Fatalf("deposit C: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 40000000 WHERE account_id = 'acct_3d'`); err != nil {
		t.Fatalf("spend 40M: %v", err)
	}
	if n, err := store.UnlockPendingStripePromoGrants(ctx, 10, now.Add(25*time.Hour)); err != nil || n != 2 {
		t.Fatalf("expected exactly 2 grants (A,B) to unlock on $40 spend, got n=%d err=%v", n, err)
	}
	var stC string
	_ = store.db.QueryRowContext(ctx, `SELECT status FROM pending_promo_grants WHERE payment_intent_id = 'pi_3d_c'`).Scan(&stC)
	if stC != "pending" {
		t.Fatalf("grant C must stay pending on $40 spend (needs $60), got %q", stC)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 60000000 WHERE account_id = 'acct_3d'`); err != nil {
		t.Fatalf("spend 60M: %v", err)
	}
	if n, err := store.UnlockPendingStripePromoGrants(ctx, 10, now.Add(25*time.Hour+11*time.Minute)); err != nil || n != 1 {
		t.Fatalf("grant C must unlock once cumulative spend hits $60, got n=%d err=%v", n, err)
	}

	// Cross-rail D5: referral_first_deposit already granted caps Stripe unlock to max(promo, ref).
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_d5_cap", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_d5_cap",
		AccountID: "acct_d5_cap", StripeCustomerID: "cus_d5_cap", Source: "checkout",
		AmountCredits: 25_000_000, CardFingerprint: "fp_d5_cap", PromoCode: "MULTI20",
	}, now); err != nil {
		t.Fatalf("deposit d5_cap: %v", err)
	}
	if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := grantPromoCreditsTx(ctx, conn, "acct_d5_cap", "referral_first_deposit", 2_000_000, "ref_bonus_d5", "{}", now.Add(time.Hour))
		return err
	}); err != nil {
		t.Fatalf("seed ref bonus: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 25000000 WHERE account_id = 'acct_d5_cap'`); err != nil {
		t.Fatalf("spend d5_cap: %v", err)
	}
	if n, err := store.UnlockPendingStripePromoGrants(ctx, 10, now.Add(25*time.Hour)); err != nil || n != 1 {
		t.Fatalf("unlock d5_cap: n=%d err=%v", n, err)
	}
	pBalD5, _ := store.PromoBalanceFor(ctx, "acct_d5_cap")
	if pBalD5.GrantedCredits != 5_000_000 { // 2M ref + 3M net promo = 5M = max(5M, 2M)
		t.Fatalf("expected total 5M (2M ref + 3M net promo), got %d", pBalD5.GrantedCredits)
	}
	// Cross-rail reserved check: multi-rail promo with pending Stripe grant blocks crypto validate.
	if _, err := store.CreatePromoCode(ctx, CreatePromoCodeInput{
		Code: "BOTH20", Kind: PromoKindBonusPercent, AppliesTo: PromoAppliesToPaygTopUp,
		AllowedRails: "base_usdc,stripe_card", BonusBps: 2000, MinDepositCredits: 20_000_000,
		MaxBonusCredits: 10_000_000,
	}, now); err != nil {
		t.Fatalf("CreatePromoCode BOTH20: %v", err)
	}
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_both_s", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_both_s",
		AccountID: "acct_both", StripeCustomerID: "cus_both", Source: "checkout",
		AmountCredits: 25_000_000, CardFingerprint: "fp_both", PromoCode: "BOTH20",
	}, now); err != nil {
		t.Fatalf("deposit BOTH20: %v", err)
	}
	if _, err := store.ValidatePaygPromo(ctx, "acct_both", "BOTH20", PromoRailBaseUSDC, 25_000_000, now.Add(time.Minute)); err != ErrPromoUsedUp {
		t.Fatalf("crypto validate during Stripe pending hold: err=%v, want ErrPromoUsedUp", err)
	}
	// Partial refund + dispute-won on netted D5 grant MUST subtract superseded_referral_credits:
	// acct_d5_cap deposited $25 (gross $5, ref $2, netted promo $3); refund $5 (net $20 -> gross $4 - $2 ref = $2 entitled promo -> claw back $1).
	if _, err := store.ApplyStripeRefund(ctx, "evt_d5_ref", "pi_d5_cap", 5_000_000, now.Add(26*time.Hour)); err != nil {
		t.Fatalf("partial refund d5_cap: %v", err)
	}
	pBalD5Ref, _ := store.PromoBalanceFor(ctx, "acct_d5_cap")
	if pBalD5Ref.GrantedCredits != 4_000_000 { // 2M ref + 2M net promo = 4M (exact 20% of $20 net deposit)
		t.Fatalf("netted partial refund d5_cap: granted=%d, want 4000000", pBalD5Ref.GrantedCredits)
	}
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_d5_dc", "dp_d5_1", "pi_d5_cap", 20_000_000, now.Add(27*time.Hour)); err != nil {
		t.Fatalf("dispute d5_cap: %v", err)
	}
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_d5_dw", "dp_d5_1", "won", now.Add(28*time.Hour)); err != nil {
		t.Fatalf("dispute won d5_cap: %v", err)
	}
	pBalD5Won, _ := store.PromoBalanceFor(ctx, "acct_d5_cap")
	if pBalD5Won.GrantedCredits != 4_000_000 {
		t.Fatalf("netted dispute won d5_cap must restore only 2M (total 4M), got %d", pBalD5Won.GrantedCredits)
	}
}
