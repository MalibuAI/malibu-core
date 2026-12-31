package billing

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"
)

func TestAffiliate_PromoSpendOrderMarginCapAndMaturation(t *testing.T) {
	ctx := context.Background()
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	// 1. Referrer generates default code and attracts a buyer via ?ref=.
	dash0, err := store.GetAffiliateDashboard(ctx, "acct_ref", 101, 20, now)
	if err != nil {
		t.Fatalf("referrer dashboard: %v", err)
	}
	if dash0.Code == "" || dash0.Tier != "starter" {
		t.Fatalf("unexpected initial affiliate profile: %+v", dash0)
	}
	if ok, err := store.RecordAffiliateClick(ctx, dash0.Code, now); err != nil || !ok {
		t.Fatalf("record click: ok=%v err=%v", ok, err)
	}

	// Expired (>90d) first-touch click does not attribute.
	if _, created, err := store.AttributeReferral(ctx, "acct_old_click", 202, dash0.Code, now.Add(-91*24*time.Hour), "link", now); err != nil || created {
		t.Fatalf("expired click should not attribute: created=%v err=%v", created, err)
	}

	// Valid first-touch attribution binds to acct_buyer.
	if _, created, err := store.AttributeReferral(ctx, "acct_buyer", 203, dash0.Code, now.Add(-time.Hour), "link", now); err != nil || !created {
		t.Fatalf("attribute referral: created=%v err=%v", created, err)
	}

	// Second referrer cannot overwrite first-touch attribution.
	dashOther, err := store.GetAffiliateDashboard(ctx, "acct_other_ref", 109, 20, now)
	if err != nil {
		t.Fatalf("other dashboard: %v", err)
	}
	attr, created, err := store.AttributeReferral(ctx, "acct_buyer", 203, dashOther.Code, now, "link", now.Add(time.Minute))
	if err != nil || created || attr.ReferrerAccountID != "acct_ref" {
		t.Fatalf("first-touch must stick: attr=%+v created=%v err=%v", attr, created, err)
	}

	// 2. Buyer deposits $100.00 USDC -> +10% first-deposit bonus = $10.00 promo credit!
	if _, err := store.BeginPrepaidPayment(ctx, PrepaidPayment{
		Payer: "0x1111111111111111111111111111111111111111", Nonce: "n1",
		AccountID: "acct_buyer", PayTo: "0x9999999999999999999999999999999999999999",
		AmountCredits: 100_000_000, FromBlock: 10, ValidBefore: now.Add(time.Hour).Unix(),
	}, now); err != nil {
		t.Fatalf("begin payment: %v", err)
	}
	if err := store.CreditPrepaidPayment(ctx, "0x1111111111111111111111111111111111111111", "n1", "0xaaa1", now); err != nil {
		t.Fatalf("credit payment: %v", err)
	}
	bal, err := store.PrepaidBalanceFor(ctx, "acct_buyer")
	if err != nil {
		t.Fatalf("balance: %v", err)
	}
	if bal.USDCAvailable() != 100_000_000 || bal.PromoAvailable() != 10_000_000 || bal.Available() != 110_000_000 {
		t.Fatalf("unexpected balances after deposit+bonus: %+v", bal)
	}

	// 3. First routed request ($6.00) consumes ONLY promo credit -> USDC untouched, $0 affiliate commission.
	hold1, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct_buyer",
		RequestID:           "req_promo_only",
		Model:               "deepseek-r1",
		NormalizedModel:     "deepseek-r1",
		Funding:             RoutedFundingAuto,
		MaxPromptTokens:     1_000_000,
		MaxOutputTokens:     1_000_000,
		PromptRatePerMtok:   3_000_000,
		CompletionRateMtok:  3_000_000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now,
	})
	if err != nil || hold1.Funding != RoutedFundingPrepaid || hold1.BoundCredits != 6_000_000 {
		t.Fatalf("admit promo hold: hold=%+v err=%v", hold1, err)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID: hold1.HoldID, PromptTokens: 1_000_000, CompletionTokens: 1_000_000, SettleReason: "ok", Now: now,
	}); err != nil {
		t.Fatalf("close promo hold: %v", err)
	}
	bal, _ = store.PrepaidBalanceFor(ctx, "acct_buyer")
	if bal.PromoAvailable() != 4_000_000 || bal.USDCAvailable() != 100_000_000 {
		t.Fatalf("expected promo spent first ($4 promo, $100 USDC left), got %+v", bal)
	}
	dash1, _ := store.GetAffiliateDashboard(ctx, "acct_ref", 101, 20, now)
	if dash1.LifetimeEarnedCredits != 0 {
		t.Fatalf("expected $0 commission on promo spend, got %d", dash1.LifetimeEarnedCredits)
	}

	// 4. Second routed request ($24.00) spends remaining $4 promo + $20 USDC.
	// Starter routed rate = 5% of $20 USDC spend = $1.00 pending commission!
	hold2, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct_buyer",
		RequestID:           "req_mixed",
		Model:               "qwen-235b",
		NormalizedModel:     "qwen-235b",
		Funding:             RoutedFundingPrepaid,
		MaxPromptTokens:     4_000_000,
		MaxOutputTokens:     4_000_000,
		PromptRatePerMtok:   3_000_000,
		CompletionRateMtok:  3_000_000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now,
	})
	if err != nil {
		t.Fatalf("admit mixed hold: %v", err)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID: hold2.HoldID, PromptTokens: 4_000_000, CompletionTokens: 4_000_000, SettleReason: "ok", Now: now,
	}); err != nil {
		t.Fatalf("close mixed hold: %v", err)
	}
	bal, _ = store.PrepaidBalanceFor(ctx, "acct_buyer")
	if bal.PromoAvailable() != 0 || bal.USDCAvailable() != 80_000_000 {
		t.Fatalf("expected $0 promo and $80 USDC left, got %+v", bal)
	}
	dash2, _ := store.GetAffiliateDashboard(ctx, "acct_ref", 101, 20, now)
	if dash2.PendingCredits != 1_000_000 || dash2.AvailableCredits != 0 {
		t.Fatalf("expected $1.00 pending commission (5%% of $20 USDC), got pending=%d avail=%d", dash2.PendingCredits, dash2.AvailableCredits)
	}

	// 5. Before 7 days, MatureAffiliateCommissions leaves it pending; after 7 days, it matures.
	if matured, err := store.MatureAffiliateCommissions(ctx, now.Add(6*24*time.Hour)); err != nil || matured != 0 {
		t.Fatalf("early maturation should be 0: matured=%d err=%v", matured, err)
	}
	if matured, err := store.MatureAffiliateCommissions(ctx, now.Add(8*24*time.Hour)); err != nil || matured != 1 {
		t.Fatalf("maturation at day 8: matured=%d err=%v", matured, err)
	}

	// 6. Convert $0.50 with +10% bonus -> grants $0.55 non-withdrawable credit to acct_ref, leaving $0.50 available!
	conv, err := store.ConvertAffiliateToCredit(ctx, "acct_ref", 500_000, now.Add(8*24*time.Hour))
	if err != nil {
		t.Fatalf("convert to credit: %v", err)
	}
	if conv.CommissionCredits != 500_000 || conv.PromoCreditsGranted != 550_000 {
		t.Fatalf("unexpected conversion: %+v", conv)
	}
	refBal, _ := store.PrepaidBalanceFor(ctx, "acct_ref")
	if refBal.PromoAvailable() != 550_000 || refBal.Available() != 550_000 {
		t.Fatalf("referrer should hold $0.55 spendable promo credit without ever depositing: %+v", refBal)
	}
	// C5: Fleet admits USDC only; promo-only referrer balance cannot admit Fleet requests
	// (preventing promo-to-Fleet seller USDC cash-out).
	dec, err := store.AdmitPrepaid(ctx, "acct_ref", "req_ref_promo", "llama-8b", 300_000, true, now.Add(8*24*time.Hour))
	if err != nil || dec.Held || !dec.Short {
		t.Fatalf("referrer promo-only balance must not admit fleet request (C5): dec=%+v err=%v", dec, err)
	}

	// 7. Partner vanity claim blocked until 5 active paying referrals.
	if _, err := store.ClaimVanityCode(ctx, "acct_ref", 101, "drj", now); err != ErrAffiliatePartnerRequired {
		t.Fatalf("expected partner required error, got %v", err)
	}
}

func TestAffiliate_FleetMarginCapPartnerAndWithdrawals(t *testing.T) {
	ctx := context.Background()
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	dash, err := store.GetAffiliateDashboard(ctx, "acct_partner", 500, 20, now)
	if err != nil {
		t.Fatalf("partner dashboard: %v", err)
	}

	// Refer 5 active paying buyers to unlock Partner tier (20% fleet / 10% routed + vanity slug).
	for i := 1; i <= 5; i++ {
		buyer := "acct_pay_" + string(rune('0'+i))
		payer := "0x000000000000000000000000000000000000100" + string(rune('0'+i))
		if _, _, err := store.AttributeReferral(ctx, buyer, int64(600+i), dash.Code, now, "link", now); err != nil {
			t.Fatalf("attribute %s: %v", buyer, err)
		}
		if _, err := store.BeginPrepaidPayment(ctx, PrepaidPayment{
			Payer: payer, Nonce: "pn", AccountID: buyer,
			PayTo: "0x9999999999999999999999999999999999999999", AmountCredits: 200_000_000,
			FromBlock: 1, ValidBefore: now.Add(time.Hour).Unix(),
		}, now); err != nil {
			t.Fatalf("begin %s: %v", buyer, err)
		}
		if err := store.CreditPrepaidPayment(ctx, payer, "pn", "0xhash"+string(rune('a'+i)), now); err != nil {
			t.Fatalf("credit %s: %v", buyer, err)
		}
		if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = 10000000 WHERE account_id = ?`, buyer); err != nil {
			t.Fatalf("record spend %s: %v", buyer, err)
		}
	}

	// Reserved slug must fail; custom vanity slug "drj" must succeed!
	if _, err := store.ClaimVanityCode(ctx, "acct_partner", 500, "console", now); err != ErrAffiliateInvalidCode {
		t.Fatalf("expected invalid code for reserved slug, got %v", err)
	}
	prof, err := store.ClaimVanityCode(ctx, "acct_partner", 500, "DRJ", now)
	if err != nil || prof.Code != "drj" || !prof.IsVanity {
		t.Fatalf("claim vanity slug: prof=%+v err=%v", prof, err)
	}

	// Fleet request on acct_pay_1 ($100 gross, $70 provider / $30 operator margin):
	// First spend $20 first-deposit bonus credit on acct_pay_1, leaving $80 paid USDC spend?
	// Make it simple: simulate fleet transaction directly via accrueAffiliateCommissionTx:
	// On $100 USDC fleet spend with $70 provider ($30 net operator margin):
	// Partner raw 20% = $20, capped <= 50% of $30 net margin = $15!
	if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return store.accrueAffiliateCommissionTx(ctx, conn, "acct_pay_1", "fleet", "fleet:acct_pay_1:req_cap", "llama-70b", "llama-70b", 100_000_000, 100_000_000, 70_000_000, now)
	}); err != nil {
		t.Fatalf("accrue capped fleet: %v", err)
	}

	if _, err := store.MatureAffiliateCommissions(ctx, now.Add(8*24*time.Hour)); err != nil {
		t.Fatalf("mature: %v", err)
	}
	dashAfter, _ := store.GetAffiliateDashboard(ctx, "acct_partner", 500, 20, now.Add(8*24*time.Hour))
	if dashAfter.Tier != "partner" || dashAfter.AvailableCredits != 15_000_000 {
		t.Fatalf("expected partner tier & margin-capped $15.00 available, got tier=%s avail=%d", dashAfter.Tier, dashAfter.AvailableCredits)
	}

	// Seed node ownership + ledger_payout_ready for Apple/NVIDIA node withdrawal (#2709).
	if _, err := store.db.Exec(`INSERT INTO ledger_payout_ready (provider_id, window_start_utc, window_end_utc, cadence_days, source_credit_count, gross_credits, provider_credits, operator_credits, min_payout_credits, status, idempotency_key, created_at_utc) VALUES ('node-m4-1', '2026-12-01T00:00:00Z', '2026-12-01T12:00:00Z', 7, 1, 10000000, 7000000, 3000000, 1000000, 'ready', 'lpr-test-1', '2026-12-01T12:00:00Z')`); err != nil {
		t.Fatalf("seed ledger_payout_ready: %v", err)
	}

	// Bind EIP-712 payout wallet and verify read-only payout summary (#2709).
	if _, err := store.BindAccountPayoutWallet(ctx, "acct_partner", 500, "0x742d35Cc6634C0532925a3b844Bc9e7595f2bD6e", "0x01", "0xsig", "0xdig", now.Add(8*24*time.Hour)); err != nil {
		t.Fatalf("bind wallet: %v", err)
	}
	sum, err := store.GetAccountPayoutSummary(ctx, "acct_partner", 500, []string{"node-m4-1"}, []string{"apple_silicon"}, now.Add(8*24*time.Hour))
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	if sum.NodeWithdrawableCredits != 7_000_000 || sum.AffiliateAvailableCredits != 15_000_000 || sum.TotalWithdrawableCredits != 22_000_000 {
		t.Fatalf("unexpected payout summary balances: %+v", sum)
	}
	if sum.BoundWallet == nil || sum.BoundWallet.WalletAddress != "0x742d35Cc6634C0532925a3b844Bc9e7595f2bD6e" {
		t.Fatalf("expected bound payout wallet, got %+v", sum.BoundWallet)
	}
}

func TestAffiliate_SelfReferralBlockedAndVoided(t *testing.T) {
	ctx := context.Background()
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	dash, _ := store.GetAffiliateDashboard(ctx, "acct_r1", 888, 20, now)
	// Same account -> blocked.
	if _, _, err := store.AttributeReferral(ctx, "acct_r1", 888, dash.Code, now, "link", now); err != ErrAffiliateSelfReferral {
		t.Fatalf("same account should fail: %v", err)
	}
	// Shared GitHub user -> blocked.
	if _, _, err := store.AttributeReferral(ctx, "acct_r2", 888, dash.Code, now, "link", now); err != ErrAffiliateSelfReferral {
		t.Fatalf("shared GitHub user should fail: %v", err)
	}
	// Clean signup with distinct GitHub user attributes initially, accrues pending commission,
	// and then binds the SAME payout wallet -> attribution blocked & pending commission voided!
	if _, _, err := store.AttributeReferral(ctx, "acct_b1", 999, dash.Code, now, "link", now); err != nil {
		t.Fatalf("clean attribute: %v", err)
	}
	if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return store.accrueAffiliateCommissionEligibleTx(ctx, conn, "acct_b1", "routed", "routed:1:req1", "m", "m", 10_000_000, 0, 10_000_000, 0, 0, now)
	}); err != nil {
		t.Fatalf("accrue: %v", err)
	}

	// Test direct Base USDC deposit intent + tx_hash replay protection (#2709).
	intent, err := store.CreateDepositIntent(ctx, "acct_direct", "0x9999999999999999999999999999999999999999", "wallet", "0x2222222222222222222222222222222222222222", 15_000_000, 100, now)
	if err != nil {
		t.Fatalf("create deposit intent: %v", err)
	}
	if _, err := store.CreditDirectDeposit(ctx, "acct_direct", intent.ID, "0x3333333333333333333333333333333333333333", "0x9999999999999999999999999999999999999999", "0xdddd", 15_000_000, 101, now); err != ErrDepositSenderMismatch {
		t.Fatalf("expected sender mismatch error, got %v", err)
	}
	if _, err := store.CreditDirectDeposit(ctx, "acct_direct", intent.ID, "0x2222222222222222222222222222222222222222", "0x9999999999999999999999999999999999999999", "0xdddd", 15_000_000, 101, now); err != nil {
		t.Fatalf("credit direct deposit: %v", err)
	}
	if _, err := store.CreditDirectDeposit(ctx, "acct_direct", "", "0x2222222222222222222222222222222222222222", "0x9999999999999999999999999999999999999999", "0xdddd", 15_000_000, 101, now); err != ErrDepositTxAlreadyUsed {
		t.Fatalf("replay tx_hash must fail with ErrDepositTxAlreadyUsed, got %v", err)
	}
	sharedWallet := "0x742d35Cc6634C0532925a3b844Bc9e7595f2bD6e"
	_, _ = store.BindAccountPayoutWallet(ctx, "acct_r1", 888, sharedWallet, "0x01", "0xsig", "0xdig", now)
	_, err = store.BindAccountPayoutWallet(ctx, "acct_b1", 999, sharedWallet, "0x02", "0xsig", "0xdig", now)
	if err != nil {
		t.Fatalf("bind buyer wallet: %v", err)
	}
	matured, err := store.MatureAffiliateCommissions(ctx, now.Add(8*24*time.Hour))
	if err != nil || matured != 0 {
		t.Fatalf("shared payout wallet should void pending row instead of maturing: matured=%d err=%v", matured, err)
	}
	dashAfter, _ := store.GetAffiliateDashboard(ctx, "acct_r1", 888, 20, now.Add(8*24*time.Hour))
	if dashAfter.AvailableCredits != 0 || dashAfter.PendingCredits != 0 {
		t.Fatalf("expected zero commissions after self-referral voiding, got %+v", dashAfter)
	}

	// Long circular referral ring (20 hops) must also be rejected.
	const ringLen = 20
	for i := 0; i < ringLen-1; i++ {
		ref := fmt.Sprintf("acct_ring_%02d", i)
		buyer := fmt.Sprintf("acct_ring_%02d", i+1)
		d, err := store.GetAffiliateDashboard(ctx, ref, int64(3000+i), 10, now)
		if err != nil {
			t.Fatal(err)
		}
		if _, created, err := store.AttributeReferral(ctx, buyer, int64(3000+i+1), d.Code, now, "link", now); err != nil || !created {
			t.Fatalf("ring link %d: created=%v err=%v", i, created, err)
		}
	}
	dLast, err := store.GetAffiliateDashboard(ctx, fmt.Sprintf("acct_ring_%02d", ringLen-1), int64(3000+ringLen-1), 10, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, created, err := store.AttributeReferral(ctx, "acct_ring_00", 3000, dLast.Code, now, "link", now); err != ErrAffiliateSelfReferral || created {
		t.Fatalf("expected 20-hop ring to fail with ErrAffiliateSelfReferral, got created=%v err=%v", created, err)
	}
}

func TestAttributeReferralBlocksExistingPlanFeeAccount(t *testing.T) {
	store, ctx, now := pSetup(t)
	dash, err := store.GetAffiliateDashboard(ctx, "acct_ref_pf", 5001, 10, now)
	if err != nil {
		t.Fatalf("referrer dashboard: %v", err)
	}
	// Existing Stripe Unlimited subscriber: paid_credits is 0, but plan_fee_charges has a row.
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO plan_fee_charges (account_id, tier, event_type, model, price_credits, agents, period_start_ms, period_end_ms, idempotency_key, created_at_utc, funding)
VALUES ('acct_stripe_sub', 'unlimited', 'subscribe', 'deepseek/deepseek-v4.1-flash', 29000000, 1, ?, ?, 'stripe:in_existing', ?, 'stripe_subscription')`,
		now.UnixMilli(), now.Add(30*24*time.Hour).UnixMilli(), now.Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("insert plan_fee_charges: %v", err)
	}
	if _, created, err := store.AttributeReferral(ctx, "acct_stripe_sub", 5002, dash.Code, now, "link", now); err != ErrAffiliateAlreadyActive || created {
		t.Fatalf("expected existing plan_fee_charges account to fail with ErrAffiliateAlreadyActive, got created=%v err=%v", created, err)
	}
}

func TestAttributeReferralAntiPoachingPaymentTables(t *testing.T) {
	store, ctx, now := pSetup(t)
	dash, err := store.GetAffiliateDashboard(ctx, "acct_ref_ap", 5101, 10, now)
	if err != nil {
		t.Fatalf("referrer dashboard: %v", err)
	}
	ts := now.Format(time.RFC3339Nano)

	// 1. Settled Stripe deposit (spent/refunded down to paid_credits == 0) blocks attribution.
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO prepaid_stripe_payments (payment_intent_id, account_id, source, credited_credits, created_at_utc, updated_at_utc)
VALUES ('pi_settled_1', 'acct_stripe_paid', 'checkout', 10000000, ?, ?)`, ts, ts); err != nil {
		t.Fatalf("insert prepaid_stripe_payments: %v", err)
	}
	if _, created, err := store.AttributeReferral(ctx, "acct_stripe_paid", 5102, dash.Code, now, "link", now); err != ErrAffiliateAlreadyActive || created {
		t.Fatalf("expected prepaid_stripe_payments account to fail with ErrAffiliateAlreadyActive, got created=%v err=%v", created, err)
	}

	// 2. Credited prepaid_payments row (paid_credits == 0) blocks attribution.
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO prepaid_payments (payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before, status, tx_hash, created_at_utc, checked_at_utc, closed_at_utc)
VALUES ('0x1', 'n_credited', 'acct_pp_credited', '0xpay', 5000000, 1, ?, 'credited', '0xtx1', ?, ?, ?)`,
		now.Unix()+3600, ts, ts, ts); err != nil {
		t.Fatalf("insert credited prepaid_payments: %v", err)
	}
	if _, created, err := store.AttributeReferral(ctx, "acct_pp_credited", 5103, dash.Code, now, "link", now); err != ErrAffiliateAlreadyActive || created {
		t.Fatalf("expected credited prepaid_payments account to fail with ErrAffiliateAlreadyActive, got created=%v err=%v", created, err)
	}

	// 3. Pending (unsettled) prepaid_payments row must NOT block attribution.
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO prepaid_payments (payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before, status, tx_hash, created_at_utc, checked_at_utc)
VALUES ('0x2', 'n_pending', 'acct_pp_pending', '0xpay', 5000000, 1, ?, 'pending', '', ?, ?)`,
		now.Unix()+3600, ts, ts); err != nil {
		t.Fatalf("insert pending prepaid_payments: %v", err)
	}
	if _, created, err := store.AttributeReferral(ctx, "acct_pp_pending", 5104, dash.Code, now, "link", now); err != nil || !created {
		t.Fatalf("expected pending prepaid_payments account to succeed, got created=%v err=%v", created, err)
	}

	// 4. Expired prepaid_payments row must NOT block attribution.
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO prepaid_payments (payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before, status, tx_hash, created_at_utc, checked_at_utc, closed_at_utc)
VALUES ('0x3', 'n_expired', 'acct_pp_expired', '0xpay', 5000000, 1, ?, 'expired', '', ?, ?, ?)`,
		now.Unix()-3600, ts, ts, ts); err != nil {
		t.Fatalf("insert expired prepaid_payments: %v", err)
	}
	if _, created, err := store.AttributeReferral(ctx, "acct_pp_expired", 5105, dash.Code, now, "link", now); err != nil || !created {
		t.Fatalf("expected expired prepaid_payments account to succeed, got created=%v err=%v", created, err)
	}
}

func TestAttributeReferralBlocksSharedGoogleAndCardFingerprint(t *testing.T) {
	store, ctx, now := pSetup(t)
	dash, err := store.GetAffiliateDashboard(ctx, "acct_ref_f", 5201, 10, now)
	if err != nil {
		t.Fatalf("referrer dashboard: %v", err)
	}

	// 1. Shared Google OAuth subject ID blocks attribution as self-referral.
	if err := store.SyncAccountGoogle(ctx, "acct_ref_f", "google-sub-999", now); err != nil {
		t.Fatalf("sync referrer google: %v", err)
	}
	if err := store.SyncAccountGoogle(ctx, "acct_buyer_gg", "google-sub-999", now); err != nil {
		t.Fatalf("sync buyer google: %v", err)
	}
	if reason, err := checkSelfReferralTx(ctx, store.db, "acct_ref_f", "acct_buyer_gg"); err != nil || reason != "shared_google_identity" {
		t.Fatalf("expected shared_google_identity, got reason=%q err=%v", reason, err)
	}
	if _, created, err := store.AttributeReferral(ctx, "acct_buyer_gg", 0, dash.Code, now, "link", now); err != ErrAffiliateSelfReferral || created {
		t.Fatalf("expected shared Google account blocked with ErrAffiliateSelfReferral, got created=%v err=%v", created, err)
	}
	// Invalid Google ID is rejected.
	if err := store.SyncAccountGoogle(ctx, "acct_buyer_bad", "bad id with spaces", now); err == nil {
		t.Fatalf("expected invalid google user id rejected")
	}

	// 2. Shared paid Unlimited card fingerprint blocks attribution as self-referral.
	refInv := uInv("in_ref_fp", "sub_ref_fp", "acct_ref_f", "pi_ref_fp", now)
	refInv.CardFingerprint = "fp_paid_shared"
	uMint(t, store, refInv, now)

	buyerInv := uInv("in_buy_fp", "sub_buy_fp", "acct_buyer_fp", "pi_buy_fp", now)
	buyerInv.CardFingerprint = "fp_paid_shared"
	uMint(t, store, buyerInv, now)

	if reason, err := checkSelfReferralTx(ctx, store.db, "acct_ref_f", "acct_buyer_fp"); err != nil || reason != "shared_card_fingerprint" {
		t.Fatalf("expected shared_card_fingerprint, got reason=%q err=%v", reason, err)
	}
	// AttributeReferral runs prior-funding check after profile lookup; use a fresh buyer
	// with a captured card fingerprint from a seat upgrade to prove ErrAffiliateSelfReferral
	// triggers directly during Attribution as well.
	seatInv := uInv("in_ref_seat", "sub_ref_fp", "acct_ref_f", "pi_ref_seat", uMn(now, 1))
	seatInv.Agents = 2
	seatInv.AmountCents = UnlimitedMonthlyCentsPerSeat / 2
	seatInv.CardFingerprint = "fp_seat_shared"
	seatInv.BillingReason = "subscription_update"
	if _, err := store.MintUnlimitedSeatInvoice(ctx, seatInv, uMn(now, 2)); err != nil {
		t.Fatalf("MintUnlimitedSeatInvoice: %v", err)
	}
	if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return recordAccountCardFingerprintTx(ctx, conn, "acct_buyer_seat_fp", "fp_seat_shared", "test", now)
	}); err != nil {
		t.Fatalf("record buyer seat fp: %v", err)
	}
	if _, created, err := store.AttributeReferral(ctx, "acct_buyer_seat_fp", 0, dash.Code, now, "link", now); err != ErrAffiliateSelfReferral || created {
		t.Fatalf("expected shared paid seat card fp blocked with ErrAffiliateSelfReferral, got created=%v err=%v", created, err)
	}

	// 3. Empty card fingerprint on a paid Unlimited invoice still mints cleanly.
	noFP := uInv("in_no_fp", "sub_no_fp", "acct_no_fp", "pi_no_fp", now)
	noFP.CardFingerprint = ""
	uMint(t, store, noFP, now)

	// 4. Append-only Google ID switch: linking a new Google ID must never erase the prior link.
	if err := store.SyncAccountGoogle(ctx, "acct_ref_f", "google-old", now); err != nil {
		t.Fatalf("sync google-old: %v", err)
	}
	// Verify read-only fast-path does not mutate updated_at_utc on repeat sync.
	var tsBefore, tsAfter string
	if err := store.db.QueryRowContext(ctx, `SELECT updated_at_utc FROM account_google_links WHERE account_id = 'acct_ref_f' AND google_user_id = 'google-old'`).Scan(&tsBefore); err != nil {
		t.Fatal(err)
	}
	if err := store.SyncAccountGoogle(ctx, "acct_ref_f", "google-old", now.Add(time.Hour)); err != nil {
		t.Fatalf("repeat sync google-old: %v", err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT updated_at_utc FROM account_google_links WHERE account_id = 'acct_ref_f' AND google_user_id = 'google-old'`).Scan(&tsAfter); err != nil {
		t.Fatal(err)
	}
	if tsBefore != tsAfter {
		t.Fatalf("repeat SyncAccountGoogle mutated updated_at_utc: %q -> %q", tsBefore, tsAfter)
	}
	// Switch partner to google-new; buyer on google-old must STILL be flagged.
	if err := store.SyncAccountGoogle(ctx, "acct_ref_f", "google-new", now.Add(2*time.Hour)); err != nil {
		t.Fatalf("sync google-new: %v", err)
	}
	if err := store.SyncAccountGoogle(ctx, "acct_buyer_oldgg", "google-old", now.Add(2*time.Hour)); err != nil {
		t.Fatalf("sync buyer google-old: %v", err)
	}
	if reason, err := checkSelfReferralTx(ctx, store.db, "acct_ref_f", "acct_buyer_oldgg"); err != nil || reason != "shared_google_identity" {
		t.Fatalf("expected google-old retained after switch, got reason=%q err=%v", reason, err)
	}
	batchSet, err := loadPartnerSelfRefSetTx(ctx, store.db, "acct_ref_f")
	if err != nil || !batchSet["acct_buyer_oldgg"] {
		t.Fatalf("expected batchSet to retain acct_buyer_oldgg after switch: err=%v set=%+v", err, batchSet)
	}

	// 5. Late Google link retroactively blocks affiliate_attributions and voids pending affiliate_ledger.
	refLate, err := store.GetAffiliateDashboard(ctx, "acct_late_ref", 5301, 10, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, created, err := store.AttributeReferral(ctx, "acct_late_b1", 0, refLate.Code, now, "link", now); err != nil || !created {
		t.Fatalf("attribute late_b1: created=%v err=%v", created, err)
	}
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO affiliate_ledger (referrer_account_id, referred_account_id, source_type, source_ref_id, model, paid_spend_credits, net_margin_credits, rate_bps, commission_credits, settled_credits, tier_at_accrual, status, accrued_at_utc, mature_at_utc)
VALUES ('acct_late_ref', 'acct_late_b1', 'routed', 'routed:late:1', 'm', 1000000, 200000, 500, 50000, 0, 'starter', 'pending', ?, ?)`,
		now.Format(time.RFC3339Nano), now.Add(7*24*time.Hour).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	if err := store.SyncAccountGoogle(ctx, "acct_late_ref", "gg-late-shared", uMn(now, 1)); err != nil {
		t.Fatal(err)
	}
	if err := store.SyncAccountGoogle(ctx, "acct_late_b1", "gg-late-shared", uMn(now, 1)); err != nil {
		t.Fatal(err)
	}
	var blockedReason, ledgerStatus string
	if err := store.db.QueryRowContext(ctx, `SELECT blocked_reason FROM affiliate_attributions WHERE referred_account_id = 'acct_late_b1'`).Scan(&blockedReason); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT status FROM affiliate_ledger WHERE source_ref_id = 'routed:late:1'`).Scan(&ledgerStatus); err != nil {
		t.Fatal(err)
	}
	if blockedReason != "shared_google_identity" || ledgerStatus != "void" {
		t.Fatalf("late Google reconcile expected (shared_google_identity, void), got (%q, %q)", blockedReason, ledgerStatus)
	}

	// 6. Late paid Unlimited card fingerprint retroactively blocks attribution and voids pending ledger.
	if _, created, err := store.AttributeReferral(ctx, "acct_late_b2", 0, refLate.Code, now, "link", now); err != nil || !created {
		t.Fatalf("attribute late_b2: created=%v err=%v", created, err)
	}
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO affiliate_ledger (referrer_account_id, referred_account_id, source_type, source_ref_id, model, paid_spend_credits, net_margin_credits, rate_bps, commission_credits, settled_credits, tier_at_accrual, status, accrued_at_utc, mature_at_utc)
VALUES ('acct_late_ref', 'acct_late_b2', 'routed', 'routed:late:2', 'm', 1000000, 200000, 500, 50000, 0, 'starter', 'pending', ?, ?)`,
		now.Format(time.RFC3339Nano), now.Add(7*24*time.Hour).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	lateRefInv := uInv("in_late_r", "sub_late_r", "acct_late_ref", "pi_late_r", now)
	lateRefInv.CardFingerprint = "fp_late_paid"
	uMint(t, store, lateRefInv, uMn(now, 2))
	lateBuyInv := uInv("in_late_b", "sub_late_b", "acct_late_b2", "pi_late_b", now)
	lateBuyInv.CardFingerprint = "fp_late_paid"
	uMint(t, store, lateBuyInv, uMn(now, 2))
	if err := store.db.QueryRowContext(ctx, `SELECT blocked_reason FROM affiliate_attributions WHERE referred_account_id = 'acct_late_b2'`).Scan(&blockedReason); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT status FROM affiliate_ledger WHERE source_ref_id = 'routed:late:2'`).Scan(&ledgerStatus); err != nil {
		t.Fatal(err)
	}
	if blockedReason != "shared_card_fingerprint" || ledgerStatus != "void" {
		t.Fatalf("late card-fp reconcile expected (shared_card_fingerprint, void), got (%q, %q)", blockedReason, ledgerStatus)
	}
}
