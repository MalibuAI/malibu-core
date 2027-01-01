package billing

import (
	"context"
	"testing"
	"time"
)

func apCard(t *testing.T, s *Store, acct, pi string, credits int64, at time.Time) {
	t.Helper()
	ctx := context.Background()
	ok(t, e2(s.BindStripeCustomer(ctx, acct, "cus_"+acct, at)))
	ok(t, e2(s.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_" + pi, EventType: "checkout.session.completed", PaymentIntentID: pi,
		AccountID: acct, StripeCustomerID: "cus_" + acct, AmountCredits: credits, CardFingerprint: "fp_" + acct,
	}, at)))
}

// apSpend settles one real routed request costing credits.
func apSpend(t *testing.T, s *Store, acct, req string, credits int64, at time.Time) {
	t.Helper()
	ctx := context.Background()
	hold, err := s.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: acct, RequestID: req, Model: "m", NormalizedModel: "m", Funding: RoutedFundingPrepaid,
		MaxPromptTokens: 1_000_000, MaxOutputTokens: 1, PromptRatePerMtok: credits, CompletionRateMtok: 1, GlobalMultiplierPPM: 1_000_000, Now: at,
	})
	ok(t, err)
	charge, err := s.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: hold.HoldID, PromptTokens: 1_000_000, SettleReason: "completed", Now: at})
	ok(t, err)
	if charge.GrossCredits != credits {
		t.Fatalf("charged %d, want %d", charge.GrossCredits, credits)
	}
}

func TestAffiliatePaygCardEarnsAfterThirtyDays(t *testing.T) {
	s, _, now := auSetup(t)
	auAttr(t, s, "ref", "u1", now)
	apCard(t, s, "u1", "pi1", 50_000_000, now)
	apSpend(t, s, "u1", "r1", 10_000_000, uMn(now, 1))
	apSpend(t, s, "u1", "r2", 10_000_000, uMn(now, 2))
	d := auDash(t, s, uDy(now, 29))
	auWant(t, d, 1_000_000, 0, 1_000_000)
	if len(d.CommissionLedger) != 1 || d.CommissionLedger[0].Kind != "card_usage" || d.CommissionLedger[0].SpendCredits != 20_000_000 {
		t.Fatalf("want one row for the day: %+v", d.CommissionLedger)
	}
	if n := uQ(t, s, `SELECT COALESCE(SUM(affiliate_attributed_credits),0) FROM prepaid_ledger_totals`); n != 0 {
		t.Fatalf("card spend consumed crypto headroom: %d", n)
	}
	auWant(t, auDash(t, s, uDy(now, 31)), 0, 1_000_000, 1_000_000)
}

func TestAffiliatePaygMixedFundingSplitsRates(t *testing.T) {
	s, _, now := auSetup(t)
	cfg := s.AffiliateConfig()
	cfg.FirstDepositBonusBps = 0
	s.SetAffiliateConfig(cfg)
	auAttr(t, s, "ref", "u1", now)
	seedAdditionalPrepaidDeposit(t, s, "u1", "n1", 10_000_000, now)
	apCard(t, s, "u1", "pi1", 20_000_001, now)
	// $10 from crypto at 10% and $5 from card at 5%.
	apSpend(t, s, "u1", "r1", 15_000_000, uMn(now, 1))
	auWant(t, auDash(t, s, uDy(now, 1)), 1_250_000, 0, 1_250_000)
	auWant(t, auDash(t, s, uDy(now, 8)), 250_000, 1_000_000, 1_250_000)
}

func TestAffiliatePaygFullRateWhateverTheMargin(t *testing.T) {
	s, _, now := auSetup(t)
	cfg := s.AffiliateConfig()
	cfg.FirstDepositBonusBps = 0
	cfg.RoutedMarginBpsByModel = map[string]int64{"m": 600}
	s.SetAffiliateConfig(cfg)
	auAttr(t, s, "ref", "u1", now)
	auAttr(t, s, "ref", "u2", now)
	apCard(t, s, "u1", "pi1", 50_000_000, now)
	apSpend(t, s, "u1", "r1", 10_000_000, uMn(now, 1))
	seedAdditionalPrepaidDeposit(t, s, "u2", "n1", 10_000_001, now)
	apSpend(t, s, "u2", "r2", 10_000_000, uMn(now, 1))
	auWant(t, auDash(t, s, uDy(now, 1)), 1_500_000, 0, 1_500_000)
}

func TestAffiliatePaygCommissionCapPerAccount(t *testing.T) {
	s, ctx, now := auSetup(t)
	cfg := s.AffiliateConfig()
	cfg.FirstDepositBonusBps = 0
	cfg.PaygCommissionCap = 2_000_000
	s.SetAffiliateConfig(cfg)
	auAttr(t, s, "ref", "u1", now)
	auAttr(t, s, "ref", "u2", now)
	// Crypto and card share one limit: $1.50 by crypto leaves $0.50 for card.
	seedAdditionalPrepaidDeposit(t, s, "u1", "n1", 15_000_001, now)
	apSpend(t, s, "u1", "r1", 15_000_000, uMn(now, 1))
	apCard(t, s, "u1", "pi1", 50_000_000, now)
	apSpend(t, s, "u1", "r2", 20_000_000, uMn(now, 2))
	apSpend(t, s, "u1", "r3", 10_000_000, uMn(now, 3))
	auWant(t, auDash(t, s, uDy(now, 1)), 2_000_000, 0, 2_000_000)
	// Unlimited does not count toward it, and another account has its own limit.
	uMint(t, s, uInv("i1", "s1", "u1", "p1", now), uMn(now, 4))
	apCard(t, s, "u2", "pi2", 20_000_000, now)
	apSpend(t, s, "u2", "r4", 10_000_000, uMn(now, 5))
	auWant(t, auDash(t, s, uDy(now, 2)), 2_500_000+auShare, 0, 2_500_000+auShare)
	// A refund of the whole card payment cancels the $0.50.
	ok(t, e2(s.ApplyStripeRefund(ctx, "ev1", "pi1", 50_000_000, uDy(now, 2))))
	auDash(t, s, uDy(now, 2))
	if n := uQ(t, s, `SELECT commission_credits FROM affiliate_payg_totals WHERE referred_account_id = 'u1'`); n != 1_500_000 {
		t.Fatalf("total after refund = %d", n)
	}
	// The total always equals the commission that stands.
	if n := uQ(t, s, `
SELECT (SELECT SUM(commission_credits) FROM affiliate_payg_totals)
     - (SELECT SUM(commission_credits) FROM affiliate_ledger WHERE status <> 'void')
     - (SELECT SUM(commission_credits - reversed_credits) FROM affiliate_commission_ledger WHERE kind = 'card_usage' AND status <> 'void')`); n != 0 {
		t.Fatalf("total is off by %d", n)
	}
	// An account that earned before the total existed is added up at startup.
	_, err := s.db.Exec(`DELETE FROM affiliate_payg_totals`)
	ok(t, err)
	_, err = s.db.Exec(affiliateCommissionSchema)
	ok(t, err)
	if n := uQ(t, s, `SELECT SUM(commission_credits) FROM affiliate_payg_totals`); n != 2_000_000 {
		t.Fatalf("total after startup = %d", n)
	}
}

// Commission that other paid usage still earns survives a returned payment.
func TestAffiliatePaygReturnAfterTheLimit(t *testing.T) {
	setup := func(t *testing.T) (*Store, context.Context, time.Time) {
		s, ctx, now := auSetup(t)
		cfg := s.AffiliateConfig()
		cfg.FirstDepositBonusBps = 0
		cfg.PaygCommissionCap = 1_000_000
		s.SetAffiliateConfig(cfg)
		auAttr(t, s, "ref", "u1", now)
		return s, ctx, now
	}
	t.Run("second card payment", func(t *testing.T) {
		s, ctx, now := setup(t)
		apCard(t, s, "u1", "pi1", 20_000_000, now)
		apCard(t, s, "u1", "pi2", 20_000_001, now)
		apSpend(t, s, "u1", "r1", 30_000_000, uMn(now, 1))
		apSpend(t, s, "u1", "r2", 10_000_000, uMn(now, 2))
		auWant(t, auDash(t, s, uDy(now, 1)), 1_000_000, 0, 1_000_000)
		ok(t, e2(s.ApplyStripeDisputeCreated(ctx, "ev1", "dp1", "pi2", 20_000_001, uDy(now, 2))))
		if d := auDash(t, s, uDy(now, 3)); d.LifetimeEarnedCredits < 999_990 || d.LifetimeEarnedCredits > 1_000_000 {
			t.Fatalf("earned %d after the second payment came back", d.LifetimeEarnedCredits)
		}
		ok(t, e2(s.ApplyStripeDisputeCreated(ctx, "ev2", "dp2", "pi1", 20_000_000, uDy(now, 4))))
		auWant(t, auDash(t, s, uDy(now, 5)), 0, 0, 0)
	})
	t.Run("crypto over the limit", func(t *testing.T) {
		s, ctx, now := setup(t)
		apCard(t, s, "u1", "pi1", 20_000_001, now)
		apSpend(t, s, "u1", "r1", 20_000_000, uMn(now, 1))
		seedAdditionalPrepaidDeposit(t, s, "u1", "n1", 15_000_000, uMn(now, 2))
		apSpend(t, s, "u1", "r2", 15_000_000, uMn(now, 3))
		auWant(t, auDash(t, s, uDy(now, 1)), 1_000_000, 0, 1_000_000)
		ok(t, e2(s.ApplyStripeDisputeCreated(ctx, "ev1", "dp1", "pi1", 20_000_001, uDy(now, 2))))
		auWant(t, auDash(t, s, uDy(now, 3)), 1_000_000, 0, 1_000_000)
		auWant(t, auDash(t, s, uDy(now, 11)), 0, 1_000_000, 1_000_000)
	})
}

func TestAffiliatePaygTermEndsAfterTwelveMonths(t *testing.T) {
	s, _, now := auSetup(t)
	auAttr(t, s, "ref", "u1", now)
	auAttr(t, s, "ref", "u2", now)
	first := now.AddDate(0, 6, 0)
	apCard(t, s, "u1", "pi1", 100_000_000, first)
	apSpend(t, s, "u1", "r1", 10_000_000, first)
	apSpend(t, s, "u1", "r2", 10_000_000, first.AddDate(0, 12, -1))
	apSpend(t, s, "u1", "r3", 10_000_000, first.AddDate(0, 12, 0))
	// First use more than 12 months after signup earns nothing.
	late := now.AddDate(0, 12, 0)
	apCard(t, s, "u2", "pi2", 50_000_000, late)
	apSpend(t, s, "u2", "r4", 10_000_000, late)
	auWant(t, auDash(t, s, now.AddDate(3, 0, 0)), 0, 1_000_000, 1_000_000)
}

func TestAffiliatePaygOldReferralsAndPartnersKeepTheirTerms(t *testing.T) {
	s, ctx, now := auSetup(t)
	ok(t, s.EnsurePartnerIndexes(ctx))
	cfg := s.AffiliateConfig()
	cfg.FirstDepositBonusBps = 0
	s.SetAffiliateConfig(cfg)
	pCreate(t, s, "botco", "pa", 2000, 365, now)
	auAttr(t, s, "ref", "old", now.Add(-2*time.Hour))
	auAttr(t, s, "pa", "viapartner", now)
	for _, a := range []string{"old", "viapartner"} {
		apCard(t, s, a, "pi_"+a, 20_000_000, now)
		apSpend(t, s, a, "card_"+a, 10_000_000, uMn(now, 1))
	}
	if n := uQ(t, s, `SELECT (SELECT COUNT(*) FROM affiliate_commission_ledger) + (SELECT COUNT(*) FROM affiliate_ledger)`); n != 0 {
		t.Fatalf("card usage earned on old terms: %d rows", n)
	}
	// Crypto stays lifetime at the old routed rate.
	later := now.AddDate(2, 0, 0)
	seedAdditionalPrepaidDeposit(t, s, "old", "n1", 10_000_000, later)
	apSpend(t, s, "old", "crypto_old", 10_000_000, uMn(later, 1))
	auWant(t, auDash(t, s, uDy(later, 1)), 500_000, 0, 500_000)
}

func TestAffiliatePaygRefundCancelsOnlySpentPart(t *testing.T) {
	s, ctx, now := auSetup(t)
	auAttr(t, s, "ref", "u1", now)
	apCard(t, s, "u1", "pi1", 50_000_000, now)
	apSpend(t, s, "u1", "r1", 20_000_000, uMn(now, 1))
	// Returning the unspent $30 cancels nothing.
	ok(t, e2(s.ApplyStripeRefund(ctx, "ev1", "pi1", 30_000_000, uDy(now, 1))))
	auWant(t, auDash(t, s, uDy(now, 2)), 1_000_000, 0, 1_000_000)
	// $5 more reaches spent money.
	ok(t, e2(s.ApplyStripeRefund(ctx, "ev2", "pi1", 35_000_000, uDy(now, 3))))
	auWant(t, auDash(t, s, uDy(now, 4)), 750_000, 0, 750_000)
	ok(t, e2(s.ApplyStripeRefund(ctx, "ev3", "pi1", 50_000_000, uDy(now, 5))))
	ok(t, e2(s.ApplyStripeRefund(ctx, "ev3", "pi1", 50_000_000, uDy(now, 5)))) // replay
	auWant(t, auDash(t, s, uDy(now, 40)), 0, 0, 0)
}

func TestAffiliatePaygDisputeAfterConvertIsOwedBack(t *testing.T) {
	s, ctx, now := auSetup(t)
	auAttr(t, s, "ref", "u1", now)
	auAttr(t, s, "ref", "u2", now)
	apCard(t, s, "u1", "pi1", 20_000_001, now)
	apSpend(t, s, "u1", "r1", 20_000_000, uMn(now, 1))
	auWant(t, auDash(t, s, uDy(now, 31)), 0, 1_000_000, 1_000_000)
	ok(t, e2(s.ConvertAffiliateToCredit(ctx, "ref", 600_000, uDy(now, 31))))
	// Half is disputed: $0.50 stays earned, so $0.10 of the $0.60 is owed.
	ok(t, e2(s.ApplyStripeDisputeCreated(ctx, "ev1", "dp1", "pi1", 10_000_000, uDy(now, 32))))
	if n := uQ(t, s, `SELECT SUM(owed_credits) FROM affiliate_commission_ledger`); n != 100_000 {
		t.Fatalf("owed %d", n)
	}
	auWant(t, auDash(t, s, uDy(now, 33)), 0, 0, 500_000)
	at := uDy(now, 34)
	apCard(t, s, "u2", "pi2", 21_000_000, at)
	apSpend(t, s, "u2", "r2", 20_000_000, at)
	auWant(t, auDash(t, s, uDy(at, 31)), 0, 900_000, 1_500_000)
}
