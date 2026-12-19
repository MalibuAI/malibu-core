package billing

import (
	"context"
	"errors"
	"testing"
	"time"
)

func pSetup(t *testing.T) (*Store, context.Context, time.Time) {
	t.Helper()
	s, ctx, now := uSetup(t)
	uCfg(s, true, false, false)
	ok(t, s.EnsurePartnerIndexes(ctx))
	return s, ctx, now
}

func pCreate(t *testing.T, s *Store, code, acct string, bps, term int, at time.Time) Partner {
	t.Helper()
	p, err := s.CreatePartner(context.Background(), Partner{Code: code, AccountID: acct, UnlimitedShareBps: bps, AttributionTermDays: term, Enabled: true}, at)
	ok(t, err)
	return p
}

// pSubRef creates a monthly subscription carrying referral code ref, as the
// Stripe sync writes it at checkout.
func pSubRef(t *testing.T, s *Store, a, sub, ref string, at time.Time) {
	t.Helper()
	ok(t, s.UpsertUnlimitedSubscription(context.Background(), UnlimitedSubscriptionWrite{
		AccountID: a, StripeSubscriptionID: sub, StripeCustomerID: "cus_" + a, Mode: "monthly", Agents: 1, Status: "active", ReferralCode: ref,
	}, at))
}

func pStmt(t *testing.T, s *Store, code string, at time.Time) PartnerStatement {
	t.Helper()
	st, err := s.PartnerStatementFor(context.Background(), code, 60, at)
	ok(t, err)
	return st
}

func pRec(t *testing.T, s *Store, at time.Time) PartnerReconcileResult {
	t.Helper()
	r, err := s.ReconcilePartnerAttributions(context.Background(), at)
	ok(t, err)
	return r
}

func TestPartnerCreateReservesCode(t *testing.T) {
	s, ctx, now := pSetup(t)
	for _, bad := range []string{"ab", "mb1a2b3c4d", "Bad Code", "admin", "x--y"} {
		if _, err := s.CreatePartner(ctx, Partner{Code: bad, AccountID: "pa", UnlimitedShareBps: 2000, AttributionTermDays: 365}, now); !errors.Is(err, ErrPartnerInvalid) {
			t.Fatalf("code %q: got %v", bad, err)
		}
	}
	for _, terms := range [][2]int{{-1, 365}, {5001, 365}, {2000, 0}, {2000, 1096}} {
		if _, err := s.CreatePartner(ctx, Partner{Code: "botco", AccountID: "pa", UnlimitedShareBps: terms[0], AttributionTermDays: terms[1]}, now); !errors.Is(err, ErrPartnerInvalid) {
			t.Fatalf("terms %v: got %v", terms, err)
		}
	}
	// A code that is already another account's affiliate code is refused.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO affiliate_profiles (account_id, code, is_vanity, created_at_utc, updated_at_utc) VALUES ('other','taken',1,'x','x')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreatePartner(ctx, Partner{Code: "taken", AccountID: "pa", UnlimitedShareBps: 2000, AttributionTermDays: 365}, now); !errors.Is(err, ErrPartnerCodeTaken) {
		t.Fatalf("taken: %v", err)
	}
	// The partner account's existing affiliate code is replaced by the partner code.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO affiliate_profiles (account_id, code, is_vanity, created_at_utc, updated_at_utc) VALUES ('pa','mb00000001',0,'x','x')`); err != nil {
		t.Fatal(err)
	}
	p := pCreate(t, s, "BotCo", "pa", 2000, 365, now)
	if p.Code != "botco" || !p.Enabled {
		t.Fatal(p)
	}
	if uQ(t, s, `SELECT COUNT(*) FROM affiliate_profiles WHERE account_id='pa' AND code='botco' AND is_vanity=1`) != 1 {
		t.Fatal("code not reserved")
	}
	if _, err := s.CreatePartner(ctx, Partner{Code: "botco2", AccountID: "pa", UnlimitedShareBps: 2000, AttributionTermDays: 365}, now); !errors.Is(err, ErrPartnerExists) {
		t.Fatalf("dup account: %v", err)
	}
	if _, err := s.CreatePartner(ctx, Partner{Code: "botco", AccountID: "pb", UnlimitedShareBps: 2000, AttributionTermDays: 365}, now); !errors.Is(err, ErrPartnerExists) {
		t.Fatalf("dup code: %v", err)
	}
	// Self-serve vanity claims cannot move a partner account's code or take a partner code.
	for _, c := range [][2]string{{"pa", "newcode"}, {"someone", "botco"}} {
		held, err := partnerHoldsAffiliateCodeTx(ctx, s.db, c[0], c[1])
		if err != nil || !held {
			t.Fatalf("hold %v: %v %v", c, held, err)
		}
	}
	if held, _ := partnerHoldsAffiliateCodeTx(ctx, s.db, "someone", "free"); held {
		t.Fatal("unrelated code held")
	}
	bps := 1500
	en := false
	p, err := s.UpdatePartner(ctx, "botco", PartnerUpdate{UnlimitedShareBps: &bps, Enabled: &en}, uMn(now, 1))
	if err != nil || p.UnlimitedShareBps != 1500 || p.Enabled {
		t.Fatal(p, err)
	}
	big := 9000
	if _, err := s.UpdatePartner(ctx, "botco", PartnerUpdate{UnlimitedShareBps: &big}, now); !errors.Is(err, ErrPartnerInvalid) {
		t.Fatal(err)
	}
	if _, err := s.UpdatePartner(ctx, "nope", PartnerUpdate{}, now); !errors.Is(err, ErrPartnerNotFound) {
		t.Fatal(err)
	}
	if ps, err := s.ListPartners(ctx); err != nil || len(ps) != 1 {
		t.Fatal(ps, err)
	}
}

func TestPartnerStatementShareClawbackAndPayout(t *testing.T) {
	s, ctx, now := pSetup(t) // 2026-12-17
	pCreate(t, s, "botco", "pa", 2000, 365, now)

	// u1 subscribes via the partner checkout code and pays two months; the
	// second payment is refunded in February.
	pSubRef(t, s, "u1", "s1", "botco", now)
	uMint(t, s, uInv("i1", "s1", "u1", "p1", now), uMn(now, 1))
	jan := uDy(now, 30)
	uMint(t, s, uInv("i2", "s1", "u1", "p2", jan), jan)
	// u2 subscribes with no code: never attributed.
	uMint(t, s, uInv("i3", "s3", "u2", "p3", now), uMn(now, 2))
	// The partner subscribing through its own code earns nothing.
	pSubRef(t, s, "pa", "s4", "botco", now)
	uMint(t, s, uInv("i4", "s4", "pa", "p4", now), uMn(now, 3))

	if r := pRec(t, s, uMn(jan, 5)); r.Attributed != 1 || r.Blocked != 1 {
		t.Fatal(r)
	}
	if r := pRec(t, s, uMn(jan, 6)); r.Attributed+r.Blocked != 0 {
		t.Fatal("reconcile not idempotent", r)
	}
	if uQ(t, s, `SELECT COUNT(*) FROM partner_attributions WHERE account_id='pa' AND blocked_reason='same_account'`) != 1 {
		t.Fatal("self not blocked")
	}
	uRev(t, s, "ev2", "p2", uDy(now, 50))

	st := pStmt(t, s, "botco", uDy(now, 55))
	if st.Funnel.Attributed != 1 || st.Funnel.Blocked != 1 || st.Funnel.PaidAccounts != 1 {
		t.Fatal(st.Funnel)
	}
	if len(st.Months) != 2 {
		t.Fatal(st.Months)
	}
	dec, janM := st.Months[0], st.Months[1]
	if dec.Month != "2026-12" || dec.ShareCents != 580 || dec.NetShareCents != 580 || dec.Status != "pending" {
		t.Fatal(dec)
	}
	// A refund of an unpaid month's invoice is netted in that month.
	if janM.Month != "2027-01" || janM.ShareCents != 580 || janM.ClawbackCents != 580 || janM.NetShareCents != 0 {
		t.Fatal(janM)
	}

	// December is payable 60 days after it ends (2027-03-02).
	if _, err := s.RecordPartnerPayout(ctx, "botco", "2026-12", 580, "wire-1", 60, time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)); !errors.Is(err, ErrPartnerNotPayable) {
		t.Fatal(err)
	}
	payDay := time.Date(2027, 3, 3, 0, 0, 0, 0, time.UTC)
	if _, err := s.RecordPartnerPayout(ctx, "botco", "2026-12", 581, "wire-1", 60, payDay); !errors.Is(err, ErrPartnerNotPayable) {
		t.Fatal("over balance", err)
	}
	if _, err := s.RecordPartnerPayout(ctx, "botco", "2026-12", 580, "bad\nref", 60, payDay); !errors.Is(err, ErrPartnerInvalid) {
		t.Fatal(err)
	}
	st, err := s.RecordPartnerPayout(ctx, "botco", "2026-12", 580, "wire-1", 60, payDay)
	if err != nil || st.Months[0].Status != "paid" || st.PaidCents != 580 || st.BalanceDueCents != 0 {
		t.Fatal(st, err)
	}
	if _, err := s.RecordPartnerPayout(ctx, "botco", "2026-12", 1, "wire-2", 60, payDay); !errors.Is(err, ErrPartnerPayoutExists) {
		t.Fatal(err)
	}
	// A chargeback of the paid December invoice months after its period ended
	// (no revocation row) is clawed back in the dispute's month and owed back.
	uDisp(t, s, "evd1", "dp_1", "p1", UnlimitedPriceCredits, uMn(payDay, 60))
	st = pStmt(t, s, "botco", uMn(payDay, 61))
	last := st.Months[len(st.Months)-1]
	if last.Month != "2027-03" || last.ClawbackCents != 580 || st.Months[0].NetShareCents != 580 || st.BalanceDueCents != -580 {
		t.Fatal(st.Months, st.BalanceDueCents)
	}
	en := false
	_, err = s.UpdatePartner(ctx, "botco", PartnerUpdate{Enabled: &en}, payDay)
	ok(t, err)
	if _, err := s.RecordPartnerPayout(ctx, "botco", "2027-01", 1, "wire-3", 60, time.Date(2027, 6, 1, 0, 0, 0, 0, time.UTC)); !errors.Is(err, ErrPartnerDisabled) {
		t.Fatal("disabled partner paid", err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM partner_payouts`); err == nil {
		t.Fatal("payouts deletable")
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE partner_attributions SET blocked_reason=''`); err == nil {
		t.Fatal("attributions mutable")
	}
}

func TestPartnerAnnualRefundAfterFirstSliceClawsBack(t *testing.T) {
	s, _, now := pSetup(t)
	uCfg(s, true, false, true)
	pCreate(t, s, "botco", "pa", 2000, 365, now)
	pSubRef(t, s, "u1", "s1", "botco", now)
	uMint(t, s, uYInv("iy", "s1", "u1", "py", now), uMn(now, 1))
	pRec(t, s, uMn(now, 2))
	uRev(t, s, "evy", "py", uDy(now, 75))
	st := pStmt(t, s, "botco", uDy(now, 80))
	if len(st.Months) != 1 || st.Months[0].ShareCents != partnerShare(UnlimitedAnnualCentsPerSeat, 2000) || st.Months[0].NetShareCents != 0 {
		t.Fatal(st.Months)
	}
}

func TestPartnerBackfilledReferralCode(t *testing.T) {
	s, ctx, now := pSetup(t)
	pCreate(t, s, "botco", "pa", 2000, 365, now)
	// invoice.paid first: the row is created without the code.
	uMint(t, s, uInv("i1", "s1", "u1", "p1", now), now)
	ok(t, s.BackfillUnlimitedSubscriptionAttribution(ctx, "s1", "hero", "botco", uMn(now, 1)))
	ok(t, s.BackfillUnlimitedSubscriptionAttribution(ctx, "s1", "other", "someone", uMn(now, 2)))
	if uQ(t, s, `SELECT COUNT(*) FROM unlimited_subscriptions WHERE stripe_subscription_id='s1' AND referral_code='botco' AND attribution_src='hero'`) != 1 {
		t.Fatal("code not backfilled once")
	}
	if r := pRec(t, s, uMn(now, 3)); r.Attributed != 1 {
		t.Fatal(r)
	}
	if st := pStmt(t, s, "botco", uMn(now, 4)); len(st.Months) != 1 || st.Months[0].ShareCents != 580 {
		t.Fatal(st.Months)
	}
}

func TestPartnerAttributionRules(t *testing.T) {
	s, ctx, now := pSetup(t)
	pCreate(t, s, "botco", "pa", 2000, 30, now)
	pCreate(t, s, "other", "pb", 1000, 365, now)

	// u1: link attribution to botco first, then a checkout with the other code: first touch wins.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO affiliate_attributions (referred_account_id, referrer_account_id, referral_code, source, attributed_at_utc, expires_at_utc) VALUES ('u1','pa','botco','link',?,?)`,
		now.Format(time.RFC3339Nano), uDy(now, 365).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	pSubRef(t, s, "u1", "s1", "other", uMn(now, 10))
	uMint(t, s, uInv("i1", "s1", "u1", "p1", uMn(now, 10)), uMn(now, 11))
	// A blocked affiliate attribution never becomes a partner attribution.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO affiliate_attributions (referred_account_id, referrer_account_id, referral_code, source, attributed_at_utc, expires_at_utc, blocked_reason) VALUES ('u3','pa','botco','link',?,?,'shared_wallet')`,
		now.Format(time.RFC3339Nano), uDy(now, 365).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	// u2 paid an Unlimited fee before ever arriving through a partner code.
	uMint(t, s, uInv("i2", "s2", "u2", "p2", now), now)
	ok(t, uSet(s, "s2", "canceled", false, 0, uMn(now, 1)))
	pSubRef(t, s, "u2", "s2b", "BotCo", uMn(now, 20))
	// u5 arrives through a disabled partner: no attribution yet.
	en := false
	_, err := s.UpdatePartner(ctx, "other", PartnerUpdate{Enabled: &en}, now)
	ok(t, err)
	pSubRef(t, s, "u5", "s5", "other", uMn(now, 40))
	// u6 deposited before typing the code at checkout: an existing customer.
	seedPrepaidAccount(t, s, "u6", 1_000_000)
	pSubRef(t, s, "u6", "s6", "botco", uMn(now, 41))
	// u7 was already referred by an ordinary affiliate.
	addAttr := func(acct, ref, code string, at time.Time) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, `INSERT INTO affiliate_attributions (referred_account_id, referrer_account_id, referral_code, source, attributed_at_utc, expires_at_utc) VALUES (?,?,?,'link',?,?)`,
			acct, ref, code, at.Format(time.RFC3339Nano), uDy(at, 365).Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}
	addAttr("u7", "aff1", "mbaaaaaaaa", uDy(now, -3))
	pSubRef(t, s, "u7", "s7", "botco", uMn(now, 42))
	// u8 was referred by the partner account long before it became a partner
	// and subscribed back then: an existing customer.
	addAttr("u8", "pa", "botco", uDy(now, -40))
	uMint(t, s, uInv("i8", "s8", "u8", "p8", uDy(now, -10)), uDy(now, -10))
	// u9's first touch is the disabled partner: botco cannot take it later.
	addAttr("u9", "pb", "other", uMn(now, 43))
	pSubRef(t, s, "u9", "s9", "botco", uMn(now, 44))

	pRec(t, s, uMn(now, 60))
	reasons := map[string]string{}
	rows, err := s.db.QueryContext(ctx, `SELECT account_id, partner_code || ':' || source || ':' || blocked_reason FROM partner_attributions`)
	ok(t, err)
	for rows.Next() {
		var a, v string
		ok(t, rows.Scan(&a, &v))
		reasons[a] = v
	}
	rows.Close()
	if reasons["u1"] != "botco:link:" || reasons["u2"] != "botco:checkout:prior_unlimited_fee" ||
		reasons["u6"] != "botco:checkout:prior_deposit" || reasons["u7"] != "botco:checkout:other_referrer" ||
		reasons["u8"] != "botco:link:prior_unlimited_fee" {
		t.Fatal(reasons)
	}
	if _, ok := reasons["u3"]; ok {
		t.Fatal("blocked affiliate attribution copied", reasons)
	}
	for _, a := range []string{"u5", "u9"} {
		if _, ok := reasons[a]; ok {
			t.Fatal("first touch of a disabled partner attributed", a, reasons)
		}
	}
	// u1's invoice is inside botco's 30-day term; a payment 31 days later is not.
	uMint(t, s, uInv("i1b", "s1", "u1", "p1b", uDy(now, 31)), uDy(now, 31))
	st := pStmt(t, s, "botco", uDy(now, 40))
	var share int64
	for _, m := range st.Months {
		share += m.ShareCents
	}
	if share != 580 {
		t.Fatal("term not applied", st.Months)
	}
}

func TestPartnerOwedBackAndRechecks(t *testing.T) {
	s, ctx, now := pSetup(t) // 2026-12-17
	pCreate(t, s, "botco", "pa", 2000, 365, now)
	pSubRef(t, s, "u1", "s1", "botco", now)
	uMint(t, s, uInv("i1", "s1", "u1", "p1", now), uMn(now, 1))
	// u3 will later turn out to share the partner's GitHub identity.
	pSubRef(t, s, "u3", "s3", "botco", now)
	uMint(t, s, uInv("i3", "s3", "u3", "p3", now), uMn(now, 2))
	// u5's December invoice is revoked by the operator.
	pSubRef(t, s, "u5", "s5", "botco", now)
	uMint(t, s, uInv("i5", "s5", "u5", "p5", now), uMn(now, 3))
	pRec(t, s, uMn(now, 5))
	if _, err := s.db.ExecContext(ctx, `INSERT INTO plan_fee_revocations (charge_id, account_id, reason, restore_credits, actor, created_at_utc) VALUES (?, 'u5', 'operator_abuse', 0, 'operator', ?)`,
		uCh(t, s, "i5"), uMn(now, 10).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"pa", "u3"} {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO account_github_links (account_id, github_user_id, updated_at_utc) VALUES (?, 4242, 'x')`, a); err != nil {
			t.Fatal(err)
		}
	}
	payDay := time.Date(2027, 3, 3, 0, 0, 0, 0, time.UTC)
	st := pStmt(t, s, "botco", payDay)
	if st.Months[0].ShareCents != 1160 || st.Months[0].NetShareCents != 580 || st.BalanceDueCents != 580 {
		t.Fatal("self-referral recheck or operator void missing", st.Months, st.BalanceDueCents)
	}
	_, err := s.RecordPartnerPayout(ctx, "botco", "2026-12", 580, "wire-1", 60, payDay)
	ok(t, err)
	// March: a new attributed invoice (u2) and a chargeback of the paid
	// December invoice. The clawback is owed back at once, not netted
	// against March's unpaid share.
	pSubRef(t, s, "u2", "s2", "botco", uDy(payDay, 1))
	uMint(t, s, uInv("i2", "s2", "u2", "p2", uDy(payDay, 1)), uDy(payDay, 1))
	pRec(t, s, uDy(payDay, 1))
	uDisp(t, s, "evd", "dp_1", "p1", UnlimitedPriceCredits, uDy(payDay, 2))
	st = pStmt(t, s, "botco", uDy(payDay, 3))
	mar := st.Months[len(st.Months)-1]
	if mar.Month != "2027-03" || mar.NetShareCents != 0 || st.BalanceDueCents != -580 {
		t.Fatal(st.Months, st.BalanceDueCents)
	}
}

func TestPartnerEnabledSinceAndVanity(t *testing.T) {
	s, ctx, now := pSetup(t)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO affiliate_profiles (account_id, code, is_vanity, created_at_utc, updated_at_utc) VALUES ('px','oldvanity',1,'x','x')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreatePartner(ctx, Partner{Code: "newco", AccountID: "px", UnlimitedShareBps: 1000, AttributionTermDays: 365, Enabled: true}, now); !errors.Is(err, ErrPartnerHasVanityCode) {
		t.Fatal(err)
	}
	p, err := s.CreatePartner(ctx, Partner{Code: "botco", AccountID: "pa", UnlimitedShareBps: 2000, AttributionTermDays: 365, Enabled: false}, now)
	if err != nil || p.EnabledSinceUTC != "" {
		t.Fatal(p, err)
	}
	// u1 arrives and pays while the partner is disabled.
	pSubRef(t, s, "u1", "s1", "botco", uMn(now, 1))
	uMint(t, s, uInv("i1", "s1", "u1", "p1", uMn(now, 1)), uMn(now, 1))
	if r := pRec(t, s, uMn(now, 2)); r.Attributed+r.Blocked != 0 {
		t.Fatal("attributed while disabled", r)
	}
	en := true
	p, err = s.UpdatePartner(ctx, "botco", PartnerUpdate{Enabled: &en}, uDy(now, 3))
	if err != nil || p.EnabledSinceUTC == "" {
		t.Fatal(p, err)
	}
	// u2 arrives after enabling.
	pSubRef(t, s, "u2", "s2", "botco", uDy(now, 4))
	uMint(t, s, uInv("i2", "s2", "u2", "p2", uDy(now, 4)), uDy(now, 4))
	pRec(t, s, uDy(now, 5))
	if uQ(t, s, `SELECT COUNT(*) FROM partner_attributions WHERE account_id='u1' AND blocked_reason='prior_unlimited_fee'`) != 1 ||
		uQ(t, s, `SELECT COUNT(*) FROM partner_attributions WHERE account_id='u2' AND blocked_reason=''`) != 1 {
		t.Fatal("enabled_since floor not applied")
	}
}

func TestPartnerPayoutSettlesOneMonthExactly(t *testing.T) {
	s, ctx, now := pSetup(t) // 2026-12-17
	pCreate(t, s, "botco", "pa", 2000, 365, now)
	pSubRef(t, s, "u1", "s1", "botco", now)
	uMint(t, s, uInv("i1", "s1", "u1", "p1", now), uMn(now, 1))
	uMint(t, s, uInv("i2", "s1", "u1", "p2", uDy(now, 30)), uDy(now, 30))
	pRec(t, s, uMn(now, 2))
	late := time.Date(2027, 5, 1, 0, 0, 0, 0, time.UTC) // Dec and Jan both payable
	if st := pStmt(t, s, "botco", late); st.BalanceDueCents != 1160 {
		t.Fatal(st.BalanceDueCents)
	}
	for _, amt := range []int64{1160, 100} {
		if _, err := s.RecordPartnerPayout(ctx, "botco", "2026-12", amt, "wire-x", 60, late); !errors.Is(err, ErrPartnerNotPayable) {
			t.Fatal("combined or partial payout accepted", amt, err)
		}
	}
	_, err := s.RecordPartnerPayout(ctx, "botco", "2026-12", 580, "wire-1", 60, late)
	ok(t, err)
	st, err := s.RecordPartnerPayout(ctx, "botco", "2027-01", 580, "wire-2", 60, late)
	if err != nil || st.BalanceDueCents != 0 || st.PaidCents != 1160 {
		t.Fatal(st, err)
	}
}

func TestUnlimitedUpsertKeepsAttribution(t *testing.T) {
	s, ctx, now := pSetup(t)
	w := UnlimitedSubscriptionWrite{AccountID: "u1", StripeSubscriptionID: "s1", StripeCustomerID: "cus_u1", Mode: "monthly", Agents: 1, Status: "active", Src: "hero", ReferralCode: "first"}
	ok(t, s.UpsertUnlimitedSubscription(ctx, w, now))
	w.Src, w.ReferralCode = "other", "second"
	ok(t, s.UpsertUnlimitedSubscription(ctx, w, uMn(now, 1)))
	if uQ(t, s, `SELECT COUNT(*) FROM unlimited_subscriptions WHERE stripe_subscription_id='s1' AND attribution_src='hero' AND referral_code='first'`) != 1 {
		t.Fatal("non-empty attribution overwritten")
	}
	// A row created empty (invoice.paid first) is filled by the later upsert.
	uMint(t, s, uInv("i2", "s2", "u2", "p2", now), now)
	ok(t, s.UpsertUnlimitedSubscription(ctx, UnlimitedSubscriptionWrite{AccountID: "u2", StripeSubscriptionID: "s2", StripeCustomerID: "cus_u2", Mode: "monthly", Agents: 1, Status: "active", ReferralCode: "botco"}, uMn(now, 1)))
	if uQ(t, s, `SELECT COUNT(*) FROM unlimited_subscriptions WHERE stripe_subscription_id='s2' AND referral_code='botco'`) != 1 {
		t.Fatal("empty attribution not filled")
	}
}
