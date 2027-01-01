package billing

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"testing"
	"time"
)

const auShare = int64(5_800_000) // 20% of a $29.00 fee

func auSetup(t *testing.T) (*Store, context.Context, time.Time) {
	t.Helper()
	s, ctx, now := uSetup(t)
	uCfg(s, true, true, true)
	cfg := s.AffiliateConfig()
	cfg.UnlimitedBps, cfg.PaygCryptoBps, cfg.PaygCardBps = 2000, 1000, 500
	cfg.NewTermsSinceUTC = now.Add(-time.Hour).Format(time.RFC3339)
	s.SetAffiliateConfig(cfg)
	return s, ctx, now
}

func auAttr(t *testing.T, s *Store, referrer, buyer string, at time.Time) {
	t.Helper()
	if _, err := s.db.Exec(`INSERT INTO affiliate_attributions (referred_account_id, referrer_account_id, referral_code, attributed_at_utc, expires_at_utc) VALUES (?,?,?,?,?)`,
		buyer, referrer, "code_"+referrer, at.Format(time.RFC3339Nano), at.AddDate(0, 3, 0).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	// Every buyer has its own GitHub user that is old enough for the crypto gift.
	h := fnv.New32a()
	_, _ = h.Write([]byte(buyer))
	ok(t, s.SyncAccountGitHubAge(context.Background(), buyer, int64(h.Sum32())+1_000_000, at.AddDate(-1, 0, 0), at))
}

func auDash(t *testing.T, s *Store, at time.Time) AffiliateDashboard {
	t.Helper()
	_, err := s.MatureAffiliateCommissions(context.Background(), at)
	ok(t, err)
	d, err := s.GetAffiliateDashboard(context.Background(), "ref", 0, 50, at)
	ok(t, err)
	return d
}

func auWant(t *testing.T, d AffiliateDashboard, pending, available, lifetime int64) {
	t.Helper()
	if d.PendingCredits != pending || d.AvailableCredits != available || d.LifetimeEarnedCredits != lifetime {
		t.Fatalf("pending/available/lifetime = %d/%d/%d, want %d/%d/%d", d.PendingCredits, d.AvailableCredits, d.LifetimeEarnedCredits, pending, available, lifetime)
	}
}

func TestAffiliateUnlimitedOffByDefault(t *testing.T) {
	s, _, now := auSetup(t)
	cfg := s.AffiliateConfig()
	cfg.UnlimitedBps = 0
	s.SetAffiliateConfig(cfg)
	auAttr(t, s, "ref", "u1", now)
	uMint(t, s, uInv("i1", "s1", "u1", "p1", now), uMn(now, 1))
	auWant(t, auDash(t, s, uDy(now, 40)), 0, 0, 0)
}

func TestAffiliateUnlimitedHoldAndConvert(t *testing.T) {
	s, ctx, now := auSetup(t)
	auAttr(t, s, "ref", "u1", now)
	uMint(t, s, uInv("i1", "s1", "u1", "p1", now), uMn(now, 1))
	auWant(t, auDash(t, s, uDy(now, 1)), auShare, 0, auShare)
	auWant(t, auDash(t, s, uDy(now, 29)), auShare, 0, auShare) // idempotent, still held
	auWant(t, auDash(t, s, uDy(now, 31)), 0, auShare, auShare)
	conv, err := s.ConvertAffiliateToCredit(ctx, "ref", 0, uDy(now, 31))
	ok(t, err)
	if conv.CommissionCredits != auShare || conv.PromoCreditsGranted != 6_380_000 {
		t.Fatal(conv)
	}
	auWant(t, auDash(t, s, uDy(now, 32)), 0, 0, auShare)
	// Plan fees must not count as crypto PAYG spend of the buyer.
	if n := uQ(t, s, `SELECT COALESCE(SUM(affiliate_attributed_credits),0) FROM prepaid_ledger_totals`); n != 0 {
		t.Fatalf("crypto headroom consumed: %d", n)
	}
}

func TestAffiliateUnlimitedTrialPaysNothingAndTermIsTwelvePayments(t *testing.T) {
	s, _, now := auSetup(t)
	auAttr(t, s, "ref", "u1", now)
	tr := uInv("i0", "s1", "u1", "p0", now)
	tr.AmountCents, tr.SubStatus, tr.CheckoutMode, tr.CardFingerprint = UnlimitedTrialFeeCents, "trialing", "trial", "fp_trial_card_01"
	tr.PeriodEndMs, tr.TrialEndMs = uDy(now, 1).UnixMilli(), uDy(now, 1).UnixMilli()
	uMint(t, s, tr, now)
	auWant(t, auDash(t, s, uMn(now, 5)), 0, 0, 0)
	first := uDy(now, 1)
	for i := 0; i < 14; i++ {
		start := first.AddDate(0, i, 0)
		in := uInv(fmt.Sprintf("m%d", i), "s1", "u1", fmt.Sprintf("pm%d", i), start)
		in.PeriodEndMs, in.BillingReason = first.AddDate(0, i+1, 0).UnixMilli(), "subscription_cycle"
		uMint(t, s, in, start)
	}
	auWant(t, auDash(t, s, first.AddDate(2, 0, 0)), 0, 12*auShare, 12*auShare)
}

func TestAffiliateUnlimitedRefundBeforePayout(t *testing.T) {
	s, _, now := auSetup(t)
	auAttr(t, s, "ref", "u1", now)
	uMint(t, s, uInv("i1", "s1", "u1", "p1", now), uMn(now, 1))
	auDash(t, s, uDy(now, 1))
	uRev(t, s, "ev1", "p1", uDy(now, 5))
	auWant(t, auDash(t, s, uDy(now, 60)), 0, 0, 0)
}

func TestAffiliateUnlimitedRefundAfterConvertIsOwedBack(t *testing.T) {
	s, ctx, now := auSetup(t)
	auAttr(t, s, "ref", "u1", now)
	auAttr(t, s, "ref", "u2", now)
	uMint(t, s, uInv("i1", "s1", "u1", "p1", now), uMn(now, 1))
	auDash(t, s, uDy(now, 31))
	ok(t, e2(s.ConvertAffiliateToCredit(ctx, "ref", 0, uDy(now, 31))))
	// The period is over, so the dispute revokes no charge.
	uDisp(t, s, "ev1", "dp_1", "p1", 29_000_000, uDy(now, 40))
	if d := auDash(t, s, uDy(now, 41)); d.LifetimeEarnedCredits != 0 {
		t.Fatal(d.LifetimeEarnedCredits)
	}
	at := uDy(now, 41)
	uMint(t, s, uInv("i2", "s2", "u2", "p2", at), at)
	// The next commission pays the debt once, then nothing more is taken.
	auWant(t, auDash(t, s, uDy(at, 31)), 0, 0, auShare)
	ok(t, e2(s.ConvertAffiliateToCredit(ctx, "ref", 0, uDy(at, 31))), ErrAffiliateInsufficientFunds)
	at2 := uDy(at, 31)
	uMint(t, s, uInv("i3", "s2", "u2", "p3", at2), at2)
	auWant(t, auDash(t, s, uDy(at2, 31)), 0, auShare, 2*auShare)
}

func TestAffiliateUnlimitedConvertSeesRefundFirst(t *testing.T) {
	s, ctx, now := auSetup(t)
	auAttr(t, s, "ref", "u1", now)
	uMint(t, s, uInv("i1", "s1", "u1", "p1", now), uMn(now, 1))
	auWant(t, auDash(t, s, uDy(now, 31)), 0, auShare, auShare)
	uDisp(t, s, "ev1", "dp_1", "p1", 29_000_000, uDy(now, 32))
	ok(t, e2(s.ConvertAffiliateToCredit(ctx, "ref", 0, uDy(now, 32))), ErrAffiliateInsufficientFunds)
}

func TestAffiliateUnlimitedAnnualEarnsMonthByMonth(t *testing.T) {
	s, _, now := auSetup(t)
	auAttr(t, s, "ref", "u1", now)
	uMint(t, s, uYInv("i1", "s1", "u1", "p1", now), uMn(now, 1))
	if d := auDash(t, s, uDy(now, 1)); len(d.CommissionLedger) != 1 {
		t.Fatal(d.CommissionLedger)
	}
	d := auDash(t, s, uDy(now, 400))
	if len(d.CommissionLedger) != 12 || d.AvailableCredits < 57_999_980 || d.AvailableCredits > 58_000_000 {
		t.Fatal(len(d.CommissionLedger), d.AvailableCredits)
	}
}

func TestAffiliateUnlimitedBalancePeriodAndRefund(t *testing.T) {
	s, ctx, now := auSetup(t)
	auAttr(t, s, "ref", "u1", now)
	subscribeUnlimitedByCardForTest(t, s, "u1", "pi_bal", 29_000_000, uMn(now, 1))
	auWant(t, auDash(t, s, uDy(now, 1)), auShare, 0, auShare)
	ok(t, e2(s.ApplyStripeRefund(ctx, "ev_r", "pi_bal", 29_000_000, uDy(now, 2))))
	auWant(t, auDash(t, s, uDy(now, 40)), 0, 0, 0)
}

func TestAffiliateUnlimitedExclusions(t *testing.T) {
	s, ctx, now := auSetup(t)
	since := s.AffiliateConfig().NewTermsSinceUTC
	start, _ := time.Parse(time.RFC3339, since)
	ok(t, s.EnsurePartnerIndexes(ctx))
	pCreate(t, s, "botco", "pa", 2000, 365, now)
	auAttr(t, s, "ref", "old", start.Add(-time.Minute)) // referred under the old terms
	auAttr(t, s, "pa", "viapartner", now)               // paid through the partner statement
	auAttr(t, s, "ref", "late", now)                    // first payment after the 12-month window
	auAttr(t, s, "ref", "self", now)                    // shares a card with the referrer
	for _, a := range []string{"ref", "self"} {
		if _, err := s.db.Exec(`INSERT INTO account_google_links (account_id, google_user_id, updated_at_utc) VALUES (?, 'g1', ?)`, a, now.Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}
	for i, a := range []string{"old", "viapartner", "self"} {
		uMint(t, s, uInv(fmt.Sprintf("x%d", i), "sx"+a, a, "px"+a, now), uMn(now, 1))
	}
	late := now.AddDate(0, 12, 1)
	uMint(t, s, uInv("l1", "sl", "late", "pl", late), late)
	auWant(t, auDash(t, s, uDy(late, 40)), 0, 0, 0)
	if n := uQ(t, s, `SELECT COUNT(*) FROM affiliate_commission_ledger`); n != 0 {
		t.Fatalf("%d commissions for excluded accounts", n)
	}
}

func TestAffiliateCommissionClosureCountsUnpaid(t *testing.T) {
	s, ctx, now := auSetup(t)
	auAttr(t, s, "ref", "u1", now)
	uMint(t, s, uInv("i1", "s1", "u1", "p1", now), uMn(now, 1))
	auDash(t, s, uDy(now, 1))
	conn, err := s.db.Conn(ctx)
	ok(t, err)
	defer conn.Close()
	unpaid, _, _, err := accountClosureBlockersTx(ctx, conn, "ref", uDy(now, 1))
	if ok(t, err); unpaid != auShare {
		t.Fatal(errors.New("closure ignores unpaid Unlimited commission"), unpaid)
	}
}
