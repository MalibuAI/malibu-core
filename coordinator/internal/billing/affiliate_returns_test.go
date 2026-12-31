package billing

import (
	"context"
	"fmt"
	"testing"
	"time"
)

func arBalancePeriod(t *testing.T, s *Store, acct, pi string, at time.Time) {
	t.Helper()
	apCard(t, s, acct, pi, 29_000_000, at)
	ok(t, e2(s.SubscribeUnlimited(context.Background(), acct, "", at)))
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
	s, _, now := auSetup(t)
	auAttr(t, s, "ref", "u1", now)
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
	apSpend(t, s, "u1", "r1", 10_000_000, uMn(now, 1))
	ok(t, e2(s.SubscribeUnlimited(ctx, "u1", "", uMn(now, 2))))
	auWant(t, auDash(t, s, uDy(now, 31)), 0, 0, 0)
	if n := uQ(t, s, `SELECT (SELECT COUNT(*) FROM affiliate_queue) + (SELECT COUNT(*) FROM affiliate_cursors)
     + (SELECT COUNT(*) FROM affiliate_commission_ledger) + (SELECT COUNT(*) FROM affiliate_payg_terms)`); n != 0 {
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
