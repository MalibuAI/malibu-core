package billing

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"
)

// arBalancePeriod buys an Unlimited period from a card-funded balance.
func arBalancePeriod(t *testing.T, s *Store, acct, pi string, at time.Time) {
	t.Helper()
	apCard(t, s, acct, pi, 29_000_000, at)
	ok(t, e2(s.SubscribeUnlimited(context.Background(), acct, "", at)))
}

func TestAffiliateBalancePeriodDisputeAfterItEnded(t *testing.T) {
	s, ctx, now := bgSetup(t)
	arBalancePeriod(t, s, "u1", "pi1", now)
	bgPromo(t, s, "u1", 6_450_000, uMn(now, 1)) // $5 and 5% of the $29 top-up
	apSpendPromo(t, s, "u1", "r1", 6_000_000, uMn(now, 2))
	auWant(t, auDash(t, s, uDy(now, 31)), 0, auShare, auShare)
	ok(t, e2(s.ApplyStripeDisputeCreated(ctx, "ev1", "dp1", "pi1", 29_000_000, uDy(now, 31))))
	// It cannot be taken out before the next run notices the dispute.
	ok(t, e2(s.ConvertAffiliateToCredit(ctx, "ref", 0, uDy(now, 31))), ErrAffiliateInsufficientFunds)
	auWant(t, auDash(t, s, uDy(now, 32)), 0, 0, 0)
	if g := bgSummary(t, s, "u1", uDy(now, 32)); len(g.Offers) != 0 {
		t.Fatalf("%+v", g)
	}
	if n := uQ(t, s, `SELECT COUNT(*) FROM affiliate_buyer_gifts WHERE returned_credits = credits`); n != 2 {
		t.Fatalf("%d gifts returned", n)
	}
}

func TestAffiliateBalancePeriodReturnedBeforeAndAfterPayout(t *testing.T) {
	s, ctx, now := auSetup(t)
	auAttr(t, s, "ref", "u1", now)
	auAttr(t, s, "ref", "u2", now)
	// Returned before the first settlement run: it never earns.
	arBalancePeriod(t, s, "u1", "pi1", now)
	ok(t, e2(s.ApplyStripeDisputeCreated(ctx, "ev1", "dp1", "pi1", 29_000_000, now)))
	auWant(t, auDash(t, s, uDy(now, 31)), 0, 0, 0)
	// Refunded after it was converted: owed back.
	arBalancePeriod(t, s, "u2", "pi2", now)
	auWant(t, auDash(t, s, uDy(now, 31)), 0, auShare, auShare)
	ok(t, e2(s.ConvertAffiliateToCredit(ctx, "ref", 0, uDy(now, 31))))
	ok(t, e2(s.ApplyStripeRefund(ctx, "ev2", "pi2", 29_000_000, uDy(now, 32))))
	auWant(t, auDash(t, s, uDy(now, 33)), 0, 0, 0)
	if n := uQ(t, s, `SELECT SUM(owed_credits) FROM affiliate_commission_ledger`); n != auShare {
		t.Fatalf("owed %d", n)
	}
}

// A one-time Unlimited payment answers for its own period only.
func TestAffiliateOneTimePeriodDisputeKeepsOtherUsage(t *testing.T) {
	s, ctx, now := auSetup(t)
	auAttr(t, s, "ref", "u1", now)
	apCard(t, s, "u1", "pi1", 20_000_001, now)
	apSpend(t, s, "u1", "r1", 20_000_000, uMn(now, 1))
	ok(t, e2(s.CreditStripeDeposit(ctx, StripeDepositInput{EventID: "evt_p", EventType: "checkout.session.completed", PaymentIntentID: "pi_period",
		AccountID: "u1", StripeCustomerID: "cus_u1", AmountCredits: 29_000_000, UnlimitedSeats: 1}, uMn(now, 2))))
	auWant(t, auDash(t, s, uDy(now, 1)), 1_000_000+auShare, 0, 1_000_000+auShare)
	ok(t, e2(s.ApplyStripeDisputeCreated(ctx, "ev1", "dp1", "pi_period", 29_000_000, uDy(now, 2))))
	auWant(t, auDash(t, s, uDy(now, 3)), 1_000_000, 0, 1_000_000)
}

func TestAffiliateQueueDecidesOnceAndKeepsUpAfterAPause(t *testing.T) {
	s, _, now := bgSetup(t)
	cfg := s.AffiliateConfig()
	cfg.Enabled = false
	s.SetAffiliateConfig(cfg)
	tr := uInv("i0", "s1", "u1", "p0", now)
	tr.AmountCents, tr.SubStatus, tr.CheckoutMode, tr.CardFingerprint = UnlimitedTrialFeeCents, "trialing", "trial", "fp_trial_card_01"
	tr.PeriodEndMs, tr.TrialEndMs = uDy(now, 1).UnixMilli(), uDy(now, 1).UnixMilli()
	uMint(t, s, tr, now)
	uMint(t, s, uInv("i2", "s2", "stranger", "p2", now), now)
	auDash(t, s, uMn(now, 1))
	if n := uQ(t, s, `SELECT COUNT(*) FROM affiliate_cursors`); n != 0 {
		t.Fatal("cursor moved while the program was off")
	}
	cfg.Enabled = true
	s.SetAffiliateConfig(cfg)
	auDash(t, s, uMn(now, 2))
	if n := uQ(t, s, `SELECT COUNT(*) FROM affiliate_queue`); n != 0 {
		t.Fatalf("%d purchases still waiting", n)
	}
	d1 := uDy(now, 1)
	in := uInv("i1", "s1", "u1", "p1", d1)
	in.BillingReason = "subscription_cycle"
	uMint(t, s, in, d1)
	auWant(t, auDash(t, s, uMn(d1, 1)), auShare, 0, auShare)
	bgPromo(t, s, "u1", 5_000_000, uMn(d1, 2))
}

func TestAffiliateReversalWorksThroughBatches(t *testing.T) {
	s, _, now := auSetup(t)
	mx(t, s, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 1200)
INSERT INTO affiliate_commission_ledger (kind, referrer_account_id, referred_account_id, spend_credits, rate_bps, commission_credits, status, accrued_at_utc, mature_at_utc)
SELECT 'card_usage', 'ref', 'b' || i, 100, 500, 5, 'pending', '2026', '2099' FROM n`)
	auAttr(t, s, "ref", "b1200", now)
	mx(t, s, `UPDATE affiliate_attributions SET blocked_reason = 'same_account' WHERE referred_account_id = 'b1200'`)
	void := func() int64 {
		return uQ(t, s, `SELECT COUNT(*) FROM affiliate_commission_ledger WHERE status = 'void'`)
	}
	auDash(t, s, now)
	auDash(t, s, now)
	if void() != 0 {
		t.Fatal("more than one batch per run")
	}
	auDash(t, s, now)
	if void() != 1 {
		t.Fatal("last batch not reached")
	}
}

func TestBuyerGiftOffersMatchWhatIsGranted(t *testing.T) {
	s, ctx, now := bgSetup(t)
	rates := func(acct string, at time.Time) (crypto, card int64) {
		for _, o := range bgSummary(t, s, acct, at).Offers {
			if o.Kind == buyerGiftTopup {
				return o.CryptoBps, o.CardBps
			}
		}
		return 0, 0
	}
	if cr, ca := rates("u1", now); cr != 1000 || ca != 500 {
		t.Fatal(cr, ca)
	}
	// The first card top-up was refunded: only a crypto top-up still counts.
	apCard(t, s, "u1", "pi1", 50_000_000, now)
	if cr, ca := rates("u1", now); cr != 0 || ca != 0 {
		t.Fatal("offered while the top-up is being decided", cr, ca)
	}
	ok(t, e2(s.ApplyStripeRefund(ctx, "ev1", "pi1", 50_000_000, now)))
	bgPromo(t, s, "u1", 0, uMn(now, 1))
	if cr, ca := rates("u1", uMn(now, 1)); cr != 1000 || ca != 0 {
		t.Fatal(cr, ca)
	}
	apCard(t, s, "u1", "pi2", 50_000_000, uMn(now, 2))
	bgPromo(t, s, "u1", 0, uMn(now, 3))
	seedAdditionalPrepaidDeposit(t, s, "u1", "n1", 50_000_000, uMn(now, 4))
	bgPromo(t, s, "u1", 5_000_000, uMn(now, 4))
}

func TestBuyerGiftOnePerPayer(t *testing.T) {
	s, ctx, now := bgSetup(t)
	pay := func(acct, payer, nonce string) {
		mx(t, s, `INSERT INTO prepaid_payments (payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before, status, tx_hash, created_at_utc)
VALUES (?, ?, ?, 'x', 100000000, 0, 0, 'credited', ?, ?)`, payer, nonce, acct, "h"+nonce, now.Format(unlimTSFmt))
	}
	bonus := func(acct, payer, nonce string) (got int64) {
		t.Helper()
		auAttr(t, s, "ref", acct, now)
		pay(acct, payer, nonce)
		ok(t, s.withImmediateTx(ctx, func(conn *sql.Conn) (err error) {
			got, err = maybeGrantReferralFirstDepositBonusTx(ctx, conn, s.AffiliateConfig(), acct, payer, 100_000_000, now)
			return err
		}))
		return got
	}
	if n := bonus("w1", "0xAB", "tx:1"); n != 10_000_000 {
		t.Fatal(n)
	}
	if n := bonus("w2", "0xab", "tx:2"); n != 0 {
		t.Fatal("second account of one wallet got", n)
	}
	// An exchange may send for many buyers, up to the limit.
	for i := range buyerGiftSharedPayerLimit + 1 {
		want := int64(10_000_000)
		if i == buyerGiftSharedPayerLimit {
			want = 0
		}
		if n := bonus(fmt.Sprintf("x%d", i), "0xexchange", fmt.Sprintf("tx:base_hd:%d", i)); n != want {
			t.Fatalf("exchange buyer %d got %d", i, n)
		}
	}
	// One Alipay account behind two accounts.
	for i, a := range []string{"a1", "a2"} {
		auAttr(t, s, "ref", a, now)
		pi := "pi_" + a
		ok(t, e2(s.BindStripeCustomer(ctx, a, "cus_"+a, now)))
		ok(t, e2(s.CreditStripeDeposit(ctx, StripeDepositInput{EventID: "evt_" + a, EventType: "payment_intent.succeeded", PaymentIntentID: pi,
			AccountID: a, StripeCustomerID: "cus_" + a, AmountCredits: 100_000_000, PaymentMethodID: "pm_" + a}, now)))
		bgPromo(t, s, a, 0, uMn(now, 1)) // the payer is not known yet
		ok(t, s.RecordStripePayerWallet(ctx, pi, "alipay:Same", uMn(now, 2)))
		ok(t, s.FinishStripeCardLookup(ctx, pi, "", true, uMn(now, 2)))
		bgPromo(t, s, a, int64(1-i)*5_000_000, uMn(now, 15))
	}
}

func TestAffiliateBlockedReferralStillOwesReturnedPayment(t *testing.T) {
	s, ctx, now := auSetup(t)
	auAttr(t, s, "ref", "u1", now)
	uMint(t, s, uInv("i1", "s1", "u1", "p1", now), uMn(now, 1))
	auDash(t, s, uDy(now, 31))
	ok(t, e2(s.ConvertAffiliateToCredit(ctx, "ref", 0, uDy(now, 31))))
	mx(t, s, `UPDATE affiliate_attributions SET blocked_reason = 'shared_wallet'`)
	auDash(t, s, uDy(now, 32))
	uDisp(t, s, "ev1", "dp_1", "p1", 29_000_000, uDy(now, 33))
	auDash(t, s, uDy(now, 34))
	if n := uQ(t, s, `SELECT SUM(owed_credits) FROM affiliate_commission_ledger`); n != auShare {
		t.Fatalf("owed %d", n)
	}
}

// A linked wallet paid for nothing, so it does not lift the limit for payments
// that name nobody.
func TestBuyerGiftUnnamedPayerLimitIgnoresLinkedWallets(t *testing.T) {
	s, ctx, now := bgSetup(t)
	for i := range buyerGiftSharedPayerLimit + 1 {
		a := fmt.Sprintf("n%d", i)
		auAttr(t, s, "ref", a, now)
		ok(t, s.SyncAccountWallet(ctx, a, "evm", fmt.Sprintf("0x%040d", i+1), now))
		apoCredit(t, s, a, now)
		want := int64(5_000_000)
		if i == buyerGiftSharedPayerLimit {
			want = 0
		}
		bgPromo(t, s, a, want, uMn(now, 15))
	}
}

func apoCredit(t *testing.T, s *Store, a string, now time.Time) {
	t.Helper()
	ctx := context.Background()
	ok(t, e2(s.BindStripeCustomer(ctx, a, "cus_"+a, now)))
	ok(t, e2(s.CreditStripeDeposit(ctx, StripeDepositInput{EventID: "evt_" + a, EventType: "payment_intent.succeeded", PaymentIntentID: "pi_" + a,
		AccountID: a, StripeCustomerID: "cus_" + a, AmountCredits: 100_000_000, PaymentMethodID: "pm_" + a}, now)))
	ok(t, s.FinishStripeCardLookup(ctx, "pi_"+a, "", true, now))
}

// The commission of a blocked and disputed referral is taken once, in whatever
// order the dispute (D), the block (B) and the cancellation (C) come.
// A debt that waits for a prepared payout cannot be escaped by converting.
// One payment cancels its own amount once, however often it is disputed.
func TestAffiliateRepeatedDisputeCancelsOnce(t *testing.T) {
	s, ctx, now := auSetup(t)
	auAttr(t, s, "ref", "u1", now)
	arBalancePeriod(t, s, "u1", "pi1", now)
	arBalancePeriod(t, s, "u1", "pi2", uDy(now, 30))
	auWant(t, auDash(t, s, uDy(now, 61)), 0, 2*auShare, 2*auShare)
	for i, d := range []string{"d1", "d2", "d3"} {
		at := uDy(now, 62+i)
		ok(t, e2(s.ApplyStripeDisputeCreated(ctx, "open"+d, d, "pi2", 29_000_000, at)))
		ok(t, e2(s.ApplyStripeDisputeClosed(ctx, "won"+d, d, "won", at)))
	}
	auWant(t, auDash(t, s, uDy(now, 66)), 0, auShare, auShare)
}

func TestAffiliateProgramOffWritesNothing(t *testing.T) {
	s, ctx, now := auSetup(t)
	cfg := s.AffiliateConfig()
	cfg.NewTermsSinceUTC = ""
	s.SetAffiliateConfig(cfg)
	auAttr(t, s, "ref", "u1", now)
	apCard(t, s, "u1", "pi1", 50_000_000, now)
	ok(t, s.RecordStripePayerWallet(ctx, "pi1", "alipay:abc", now))
	apSpend(t, s, "u1", "r1", 10_000_000, uMn(now, 1))
	ok(t, e2(s.SubscribeUnlimited(ctx, "u1", "", uMn(now, 2))))
	auWant(t, auDash(t, s, uDy(now, 31)), 0, 0, 0)
	if n := uQ(t, s, `SELECT (SELECT COUNT(*) FROM affiliate_queue) + (SELECT COUNT(*) FROM affiliate_cursors)
     + (SELECT COUNT(*) FROM affiliate_commission_ledger) + (SELECT COUNT(*) FROM affiliate_payg_terms) + (SELECT COUNT(*) FROM account_payer_wallets)`); n != 0 {
		t.Fatalf("%d rows written", n)
	}
}

// A one-time Unlimited fee given back as balance is usage like any other.
func TestAffiliateRestoredPeriodUsageIsCancelled(t *testing.T) {
	s, ctx, now := auSetup(t)
	auAttr(t, s, "ref", "u1", now)
	ok(t, e2(s.BindStripeCustomer(ctx, "u1", "cus_u1", now)))
	ok(t, e2(s.CreditStripeDeposit(ctx, StripeDepositInput{EventID: "evt_p", EventType: "checkout.session.completed", PaymentIntentID: "pi_period",
		AccountID: "u1", StripeCustomerID: "cus_u1", AmountCredits: 29_000_000, UnlimitedSeats: 1}, now)))
	ok(t, e2(s.RevokeUnlimited(ctx, RevokeUnlimitedInput{AccountID: "u1", Reason: UnlimitedRevokeReasonOperatorConvertPAYG, RestoreCredits: true, IdempotencyKey: "k"}, uMn(now, 1))))
	apSpend(t, s, "u1", "r1", 28_000_000, uMn(now, 2))
	ok(t, e2(s.ApplyStripeDisputeCreated(ctx, "ev1", "dp1", "pi_period", 29_000_000, uDy(now, 2))))
	auWant(t, auDash(t, s, uDy(now, 3)), 0, 0, 0)
}

// A part refund of a one-time Unlimited payment was never spent on other usage.
func TestAffiliatePartRefundThenDisputeKeepsOtherUsage(t *testing.T) {
	s, ctx, now := auSetup(t)
	auAttr(t, s, "ref", "u1", now)
	apCard(t, s, "u1", "pi1", 20_000_001, now)
	apSpend(t, s, "u1", "r1", 20_000_000, uMn(now, 1))
	ok(t, e2(s.CreditStripeDeposit(ctx, StripeDepositInput{EventID: "evt_p", EventType: "checkout.session.completed", PaymentIntentID: "pi_period",
		AccountID: "u1", StripeCustomerID: "cus_u1", AmountCredits: 29_000_000, UnlimitedSeats: 1}, uMn(now, 2))))
	ok(t, e2(s.ApplyStripeRefund(ctx, "ev1", "pi_period", 10_000_000, uMn(now, 3))))
	ok(t, e2(s.ApplyStripeDisputeCreated(ctx, "ev2", "dp1", "pi_period", 19_000_000, uMn(now, 4))))
	auWant(t, auDash(t, s, uDy(now, 1)), 1_000_000, 0, 1_000_000)
}

func TestAffiliateMaturesAndCollectsInBatches(t *testing.T) {
	s, _, now := auSetup(t)
	mx(t, s, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 700)
INSERT INTO affiliate_commission_ledger (kind, referrer_account_id, referred_account_id, spend_credits, rate_bps, commission_credits, status, accrued_at_utc, mature_at_utc)
SELECT 'card_usage', 'ref', 'b' || i, 100, 500, 5, 'pending', '2026', '2026' FROM n`)
	auWant(t, auDash(t, s, now), 1000, 2500, 3500)
	auWant(t, auDash(t, s, now), 0, 3500, 3500)
	mx(t, s, `UPDATE affiliate_commission_ledger SET spend_credits = 0, commission_credits = 5, settled_credits = 5, reversed_credits = 5, owed_credits = 5, status = 'converted' WHERE id <= 60`)
	owed := func() int64 { return uQ(t, s, `SELECT SUM(owed_credits) FROM affiliate_commission_ledger`) }
	auDash(t, s, now)
	if n := owed(); n != 50 {
		t.Fatalf("owed %d after one run", n)
	}
	// What one conversion cannot collect yet stays covered.
	conv, err := s.ConvertAffiliateToCredit(context.Background(), "ref", 0, now)
	ok(t, err)
	if conv.CommissionCredits != 3200-300 || owed() != 0 {
		t.Fatalf("converted %d, owed %d", conv.CommissionCredits, owed())
	}
}

// Balance given back by staff and spent again is not taken twice by a return in steps.
func TestAffiliateRestoredPeriodReturnedInSteps(t *testing.T) {
	for name, steps := range map[string][]int64{"refunds": {10_000_000, 20_000_000, 29_000_000}, "refund then dispute": {15_000_000, -14_000_000}} {
		t.Run(name, func(t *testing.T) {
			s, ctx, now := auSetup(t)
			auAttr(t, s, "ref", "u1", now)
			ok(t, e2(s.BindStripeCustomer(ctx, "u1", "cus_u1", now)))
			ok(t, e2(s.CreditStripeDeposit(ctx, StripeDepositInput{EventID: "evt_p", EventType: "checkout.session.completed", PaymentIntentID: "pi_period",
				AccountID: "u1", StripeCustomerID: "cus_u1", AmountCredits: 29_000_000, UnlimitedSeats: 1}, now)))
			ok(t, e2(s.RevokeUnlimited(ctx, RevokeUnlimitedInput{AccountID: "u1", Reason: UnlimitedRevokeReasonOperatorConvertPAYG, RestoreCredits: true, IdempotencyKey: "k"}, uMn(now, 1))))
			apSpend(t, s, "u1", "r1", 28_000_000, uMn(now, 2))
			for i, n := range steps {
				at, ev := uMn(now, 3+i), fmt.Sprint("ev", i)
				if n < 0 {
					ok(t, e2(s.ApplyStripeDisputeCreated(ctx, ev, "dp1", "pi_period", -n, at)))
				} else {
					ok(t, e2(s.ApplyStripeRefund(ctx, ev, "pi_period", n, at)))
				}
			}
			auWant(t, auDash(t, s, uDy(now, 1)), 0, 0, 0)
		})
	}
}

// Debts whose affiliate has nothing left to take do not hold up the others.
func TestAffiliateUncollectableDebtsDoNotBlock(t *testing.T) {
	s, _, now := auSetup(t)
	mx(t, s, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 122)
INSERT INTO affiliate_commission_ledger (kind, referrer_account_id, referred_account_id, spend_credits, rate_bps, commission_credits, settled_credits, reversed_credits, owed_credits, status, accrued_at_utc, mature_at_utc)
SELECT 'card_usage', CASE WHEN i > 120 THEN 'ref' ELSE 'r' || ((i + 1) / 2) END, 'b' || i, 100, 500, CASE WHEN i % 2 = 1 THEN 5 WHEN i > 120 THEN 9 ELSE 0 END,
       (i % 2) * 5, (i % 2) * 5, (i % 2) * 5, CASE WHEN i % 2 = 1 THEN 'converted' ELSE 'available' END, '2026', '2026' FROM n`)
	auWant(t, auDash(t, s, now), 0, 4, 9)
}
