package billing

import (
	"context"
	"errors"
	"strings"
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
	// Day 1: no slice has completed yet, so 0 accrues upfront.
	if st := pStmt(t, s, "botco", uDy(now, 1)); len(st.Months) != 0 {
		t.Fatalf("expected zero accrued upfront for annual invoice, got %+v", st.Months)
	}
	// Day 75: 2 monthly slices have completed (total ~2/12 of $290).
	stBefore := pStmt(t, s, "botco", uDy(now, 75))
	var shareBefore, grossBefore int64
	var slicesBefore int
	for _, m := range stBefore.Months {
		shareBefore += m.ShareCents
		grossBefore += m.GrossCents
		slicesBefore += m.PaidInvoices
	}
	if shareBefore <= 0 || shareBefore >= partnerShare(UnlimitedAnnualCentsPerSeat, 2000) || grossBefore <= 0 || slicesBefore != 2 {
		t.Fatalf("expected amortized 2-slice share before refund, got slices=%d gross=%d share=%d months=%+v", slicesBefore, grossBefore, shareBefore, stBefore.Months)
	}
	// Refund at Day 75 voids every accrued slice and MUST NOT emit ghost future slices at Day 150 or Day 400.
	uRev(t, s, "evy", "py", uDy(now, 75))
	for _, day := range []int{80, 150, 400} {
		st := pStmt(t, s, "botco", uDy(now, day))
		var invoices, revocs int
		for _, m := range st.Months {
			if m.NetShareCents != 0 {
				t.Fatalf("day %d expected net 0 after refund, got %+v", day, st.Months)
			}
			invoices += m.PaidInvoices
			revocs += m.Revocations
		}
		if invoices != 2 || revocs != 2 {
			t.Fatalf("day %d ghost future slices detected: invoices=%d revocs=%d months=%+v", day, invoices, revocs, st.Months)
		}
	}

	// Day-5 refund on a separate annual invoice (before slice 0 ends) produces zero months/lines even at Day 40.
	s2, _, now2 := pSetup(t)
	uCfg(s2, true, false, true)
	pCreate(t, s2, "botco", "pa", 2000, 365, now2)
	pSubRef(t, s2, "u2", "s2", "botco", now2)
	uMint(t, s2, uYInv("iy2", "s2", "u2", "py2", now2), uMn(now2, 1))
	pRec(t, s2, uMn(now2, 2))
	uRev(t, s2, "evy2", "py2", uDy(now2, 5))
	if st := pStmt(t, s2, "botco", uDy(now2, 40)); len(st.Months) != 0 {
		t.Fatalf("day-5 annual refund should produce zero months at day 40, got %+v", st.Months)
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

func TestPartnerFunnelExcludesLateSelfReferral(t *testing.T) {
	s, ctx, now := pSetup(t)
	pCreate(t, s, "botco", "pa", 2000, 365, now)
	pSubRef(t, s, "u1", "s1", "botco", now)
	uMint(t, s, uInv("i1", "s1", "u1", "p1", now), uMn(now, 1))
	pRec(t, s, uMn(now, 2))

	st := pStmt(t, s, "botco", uMn(now, 3))
	if st.Funnel.Attributed != 1 || st.Funnel.PaidAccounts != 1 || st.Funnel.Blocked != 0 {
		t.Fatalf("before self-ref link: %+v", st.Funnel)
	}
	// Link the same GitHub identity after attribution.
	ok(t, s.SyncAccountGitHub(ctx, "pa", 7777, uMn(now, 4)))
	ok(t, s.SyncAccountGitHub(ctx, "u1", 7777, uMn(now, 4)))

	st = pStmt(t, s, "botco", uMn(now, 5))
	if st.Funnel.Attributed != 0 || st.Funnel.PaidAccounts != 0 || st.Funnel.Blocked != 1 {
		t.Fatalf("after self-ref link expected blocked=1 attributed=0 paid=0, got %+v", st.Funnel)
	}
}

func TestPartnerSeatUpgradeAndOperatorPartialRevokeAndTermCutoff(t *testing.T) {
	// 1. Single-slice monthly seat upgrade accrues in inv.at's month and voids on stripe_webhook revocation.
	s, ctx, now := pSetup(t) // 2026-12-17
	pCreate(t, s, "botco", "pa", 2000, 365, now)
	pSubRef(t, s, "u1", "s1", "botco", now)
	pRec(t, s, uMn(now, 1))
	res, err := s.db.ExecContext(ctx, `
INSERT INTO plan_fee_charges (account_id, tier, event_type, model, price_credits, agents, period_start_ms, period_end_ms, idempotency_key, created_at_utc, funding)
VALUES ('u1', 'unlimited', 'renew', 'deepseek/deepseek-v4.1-flash', 29000000, 1, ?, ?, 'stripe:in_seat:seat:0', ?, 'stripe_subscription')`,
		now.UnixMilli(), uDy(now, 30).UnixMilli(), now.Format(time.RFC3339Nano))
	ok(t, err)
	seatChargeID, _ := res.LastInsertId()
	if _, err := s.db.ExecContext(ctx, `
INSERT INTO unlimited_subscription_invoices (stripe_invoice_id, stripe_subscription_id, account_id, stripe_customer_id, charge_id, payment_intent_id, amount_cents, created_at_utc)
VALUES ('in_seat', 's1', 'u1', 'cus_u1', ?, 'pi_seat', 2900, ?)`, seatChargeID, now.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	st := pStmt(t, s, "botco", uDy(now, 1))
	if len(st.Months) != 1 || st.Months[0].Month != "2026-12" || st.Months[0].ShareCents != 580 || st.Months[0].NetShareCents != 580 {
		t.Fatalf("monthly seat upgrade should accrue immediately in 2026-12, got %+v", st.Months)
	}
	// Base refund revokes seat-sibling charge with actor='stripe_webhook'.
	if _, err := s.db.ExecContext(ctx, `
INSERT INTO plan_fee_revocations (charge_id, account_id, actor, reason, restore_credits, created_at_utc)
VALUES (?, 'u1', 'stripe_webhook', 'stripe_refund', 0, ?)`, seatChargeID, uDy(now, 2).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	st = pStmt(t, s, "botco", uDy(now, 3))
	if len(st.Months) != 1 || st.Months[0].NetShareCents != 0 || st.Months[0].Revocations != 1 {
		t.Fatalf("stripe_webhook revocation should void seat upgrade, got %+v", st.Months)
	}

	// 2. Operator partial-slice revocation on annual invoice voids only the revoked slices, leaving completed slices paid.
	s2, ctx2, now2 := pSetup(t)
	uCfg(s2, true, false, true)
	pCreate(t, s2, "botco", "pa", 2000, 365, now2)
	pSubRef(t, s2, "u1", "s1", "botco", now2)
	uMint(t, s2, uYInv("iy", "s1", "u1", "py", now2), uMn(now2, 1))
	pRec(t, s2, uMn(now2, 2))
	if _, err := s2.db.ExecContext(ctx2, `
INSERT INTO plan_fee_revocations (charge_id, account_id, actor, reason, restore_credits, created_at_utc)
SELECT id, account_id, 'operator', 'operator_other', 0, ?
  FROM plan_fee_charges
 WHERE idempotency_key LIKE 'stripe:iy:%' AND idempotency_key NOT IN ('stripe:iy:0', 'stripe:iy:1')`, uDy(now2, 75).Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	st2 := pStmt(t, s2, "botco", uDy(now2, 200))
	var totInv, totRev int
	for _, m := range st2.Months {
		totInv += m.PaidInvoices
		totRev += m.Revocations
	}
	if totInv != 2 || totRev != 0 {
		t.Fatalf("partial operator cancel of slices 2..11 should preserve slices 0..1 unrevoked, got inv=%d rev=%d months=%+v", totInv, totRev, st2.Months)
	}

	// 3. Annual slices starting on/after expires_at_utc (e.g., 30-day term) do not accrue past the term.
	s3, _, now3 := pSetup(t)
	uCfg(s3, true, false, true)
	pCreate(t, s3, "botco", "pa", 2000, 30, now3)
	pSubRef(t, s3, "u1", "s1", "botco", now3)
	uMint(t, s3, uYInv("iy3", "s1", "u1", "py3", now3), uMn(now3, 1))
	pRec(t, s3, uMn(now3, 2))
	st3 := pStmt(t, s3, "botco", uDy(now3, 400))
	var termSlices int
	for _, m := range st3.Months {
		termSlices += m.PaidInvoices
	}
	if termSlices != 1 {
		t.Fatalf("30-day term should accrue only slice 0 (periodStart < expiresAt), got %d slices: %+v", termSlices, st3.Months)
	}
}

func TestPartnerMovedClawbackDoesNotStrandBalance(t *testing.T) {
	s, ctx, now := pSetup(t) // 2026-12-17
	pCreate(t, s, "botco", "pa", 2000, 365, now)
	pSubRef(t, s, "u1", "s1", "botco", now)
	pSubRef(t, s, "u2", "s2", "botco", now)
	// Dec: u1 pays $29 (580c).
	uMint(t, s, uInv("i_dec", "s1", "u1", "p_dec", now), uMn(now, 1))
	// Apr 2027: u2 pays $29 (580c).
	apr := time.Date(2027, 4, 10, 0, 0, 0, 0, time.UTC)
	uMint(t, s, uInv("i_apr", "s2", "u2", "p_apr", apr), uMn(apr, 1))
	// Jun 2027: u2 pays 2x $29 (1160c) while Jun is still open.
	jun := time.Date(2027, 6, 5, 0, 0, 0, 0, time.UTC)
	uMint(t, s, uInv("i_jun1", "s2", "u2", "p_jun1", jun), uMn(jun, 1))
	uMint(t, s, uInv("i_jun2", "s2", "u2", "p_jun2", jun), uMn(jun, 2))
	pRec(t, s, uMn(now, 2))

	// Pay Dec (580c) in Mar 2027 (payableAfterDays=60).
	mar := time.Date(2027, 3, 15, 0, 0, 0, 0, time.UTC)
	_, err := s.RecordPartnerPayout(ctx, "botco", "2026-12", 580, "wire-dec", 60, mar)
	ok(t, err)

	// Dispute Dec in Jun 2027 -> clawback of 580c moves into Jun (Jun net = 1160 - 580 = 580).
	uDisp(t, s, "ev_d", "dp_d", "p_dec", UnlimitedPriceCredits, jun.Add(24*time.Hour))

	// In Jul 2027, Apr (580c) is payable, owedBack = 580, BalanceDue = 0; wait until Aug with another Apr invoice so Apr is positive.
	// Add a second Apr invoice so Apr net = 1160, BalanceDue = 580 -> pay Apr 580.
	uMint(t, s, uInv("i_apr2", "s2", "u2", "p_apr2", apr), uMn(apr, 2))
	jul := time.Date(2027, 7, 15, 0, 0, 0, 0, time.UTC)
	_, err = s.RecordPartnerPayout(ctx, "botco", "2027-04", 580, "wire-apr", 60, jul)
	ok(t, err)

	// In Sep 2027, Jun is payable. Because Apr already absorbed the 580c clawback, Jun MUST pay the full 1160c balance due (not strand 580c!).
	sep := time.Date(2027, 9, 15, 0, 0, 0, 0, time.UTC)
	stBefore := pStmt(t, s, "botco", sep)
	if stBefore.BalanceDueCents != 1160 {
		t.Fatalf("expected balance due 1160 in Sep, got %d (%+v)", stBefore.BalanceDueCents, stBefore.Months)
	}
	stAfter, err := s.RecordPartnerPayout(ctx, "botco", "2027-06", 1160, "wire-jun", 60, sep)
	ok(t, err)
	if stAfter.BalanceDueCents != 0 {
		t.Fatalf("expected balance due 0 after settling Jun, got %d (%+v)", stAfter.BalanceDueCents, stAfter.Months)
	}

	// Subsequent concurrently payable months (Oct & Nov, 580c each) must settle individually with zero carryover snowball.
	oct := time.Date(2027, 10, 10, 0, 0, 0, 0, time.UTC)
	nov := time.Date(2027, 11, 10, 0, 0, 0, 0, time.UTC)
	uMint(t, s, uInv("i_oct", "s2", "u2", "p_oct", oct), uMn(oct, 1))
	uMint(t, s, uInv("i_nov", "s2", "u2", "p_nov", nov), uMn(nov, 1))
	feb := time.Date(2028, 2, 15, 0, 0, 0, 0, time.UTC)
	if _, err := s.RecordPartnerPayout(ctx, "botco", "2027-10", 1160, "wire-bad", 60, feb); !errors.Is(err, ErrPartnerNotPayable) {
		t.Fatalf("expected combined payout 1160 rejected for Oct, got %v", err)
	}
	_, err = s.RecordPartnerPayout(ctx, "botco", "2027-10", 580, "wire-oct", 60, feb)
	ok(t, err)
	stFinal, err := s.RecordPartnerPayout(ctx, "botco", "2027-11", 580, "wire-nov", 60, feb)
	ok(t, err)
	if stFinal.BalanceDueCents != 0 {
		t.Fatalf("expected balance due 0 after settling Oct+Nov, got %d", stFinal.BalanceDueCents)
	}

	// Sub-case 2: negative-net payable month (0 share, -580 moved clawback) already absorbed by an earlier shortpay.
	s2, ctx2, now2 := pSetup(t)
	pCreate(t, s2, "botco", "pa", 2000, 365, now2)
	pSubRef(t, s2, "u1", "s1", "botco", now2)
	pSubRef(t, s2, "u2", "s2", "botco", now2)
	uMint(t, s2, uInv("j_dec", "s1", "u1", "jp_dec", now2), uMn(now2, 1))
	uMint(t, s2, uInv("j_feb1", "s2", "u2", "jp_feb1", time.Date(2027, 2, 10, 0, 0, 0, 0, time.UTC)), time.Date(2027, 2, 10, 1, 0, 0, 0, time.UTC))
	uMint(t, s2, uInv("j_feb2", "s2", "u2", "jp_feb2", time.Date(2027, 2, 10, 0, 0, 0, 0, time.UTC)), time.Date(2027, 2, 10, 2, 0, 0, 0, time.UTC))
	pRec(t, s2, uMn(now2, 2))
	_, err = s2.RecordPartnerPayout(ctx2, "botco", "2026-12", 580, "j-dec", 60, mar)
	ok(t, err)
	// Dispute Dec in Apr 2027 (0 new shares in Apr -> Apr net = -580, stays payable forever).
	uDisp(t, s2, "jev_d", "jdp_d", "jp_dec", UnlimitedPriceCredits, apr)
	// May 2027: Feb is payable (1160) with owedBack = 580 -> pay Feb 580.
	may := time.Date(2027, 5, 15, 0, 0, 0, 0, time.UTC)
	_, err = s2.RecordPartnerPayout(ctx2, "botco", "2027-02", 580, "j-feb", 60, may)
	ok(t, err)
	// May & Jun invoices (580c each) both payable in Sep 2027 -> each MUST settle individually for 580c.
	uMint(t, s2, uInv("j_may", "s2", "u2", "jp_may", time.Date(2027, 5, 10, 0, 0, 0, 0, time.UTC)), time.Date(2027, 5, 10, 1, 0, 0, 0, time.UTC))
	uMint(t, s2, uInv("j_jun", "s2", "u2", "jp_jun", jun), uMn(jun, 1))
	_, err = s2.RecordPartnerPayout(ctx2, "botco", "2027-05", 580, "j-may", 60, sep)
	ok(t, err)
	stNeg, err := s2.RecordPartnerPayout(ctx2, "botco", "2027-06", 580, "j-jun", 60, sep)
	ok(t, err)
	if stNeg.BalanceDueCents != 0 {
		t.Fatalf("negative-net payable month subcase left balance due %d", stNeg.BalanceDueCents)
	}
}

func TestPartnerRecordPayoutRejectsRepeatSameMonth(t *testing.T) {
	s, ctx, now := pSetup(t) // 2026-12-17
	pCreate(t, s, "botco", "pa", 2000, 365, now)
	pSubRef(t, s, "u1", "s1", "botco", now)
	uMint(t, s, uInv("i_rep", "s1", "u1", "p_rep", now), uMn(now, 1))
	pRec(t, s, uMn(now, 2))
	late := time.Date(2027, 5, 1, 0, 0, 0, 0, time.UTC)

	st, err := s.RecordPartnerPayout(ctx, "botco", "2026-12", 580, "wire-rep-1", 60, late)
	if err != nil || st.PaidCents != 580 || st.BalanceDueCents != 0 {
		t.Fatalf("first payout failed: st=%+v err=%v", st, err)
	}
	if _, err := s.RecordPartnerPayout(ctx, "botco", "2026-12", 580, "wire-rep-2", 60, late); !errors.Is(err, ErrPartnerPayoutExists) {
		t.Fatalf("repeat payout expected ErrPartnerPayoutExists, got %v", err)
	}
	after := pStmt(t, s, "botco", late)
	if after.PaidCents != 580 || after.BalanceDueCents != 0 {
		t.Fatalf("repeat payout mutated ledger: %+v", after)
	}
}

func TestPartnerAnnualMultiSliceSeatUpgradeAmortization(t *testing.T) {
	// Multi-month annual seat-upgrade invoice (stripe:in_aseat:seat:0..2) splits
	// evenly across 3 consecutive 30-day slices. Evaluating after slice 1 ends
	// (while slice 2 is still in progress) must accrue only slices 0 and 1.
	s, ctx, now := pSetup(t) // 2026-12-17
	pCreate(t, s, "botco", "pa", 2000, 365, now)
	pSubRef(t, s, "u1", "s1", "botco", now)
	pRec(t, s, uMn(now, 1))

	const invCents = int64(9000) // $90 total -> $30/slice -> $6 (600c) share per completed slice
	const sliceCredits = int64(30_000_000)
	var firstChargeID int64
	for i := 0; i < 3; i++ {
		pStart := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC).AddDate(0, i, 0)
		pEnd := pStart.AddDate(0, 1, 0)
		res, err := s.db.ExecContext(ctx, `
INSERT INTO plan_fee_charges (account_id, tier, event_type, model, price_credits, agents, period_start_ms, period_end_ms, idempotency_key, created_at_utc, funding)
VALUES ('u1', 'unlimited', 'renew', 'deepseek/deepseek-v4.1-flash', ?, 2, ?, ?, ?, ?, 'stripe_subscription')`,
			sliceCredits, pStart.UnixMilli(), pEnd.UnixMilli(), "stripe:in_aseat:seat:"+string(rune('0'+i)), now.Format(time.RFC3339Nano))
		ok(t, err)
		if i == 0 {
			firstChargeID, _ = res.LastInsertId()
		}
	}
	if _, err := s.db.ExecContext(ctx, `
INSERT INTO unlimited_subscription_invoices (stripe_invoice_id, stripe_subscription_id, account_id, stripe_customer_id, charge_id, payment_intent_id, amount_cents, created_at_utc)
VALUES ('in_aseat', 's1', 'u1', 'cus_u1', ?, 'pi_aseat', ?, ?)`, firstChargeID, invCents, now.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}

	// Evaluate on 2027-02-15: slice 0 ended 2027-01-01 (2027-01) and slice 1 ended 2027-02-01 (2027-02);
	// slice 2 ends 2027-03-01 so must be skipped.
	evalAt := time.Date(2027, 2, 15, 0, 0, 0, 0, time.UTC)
	st := pStmt(t, s, "botco", evalAt)
	if len(st.Months) != 2 {
		t.Fatalf("expected 2 completed slices (2027-01, 2027-02), got %d: %+v", len(st.Months), st.Months)
	}
	if st.Months[0].Month != "2027-01" || st.Months[0].ShareCents != 600 || st.Months[0].NetShareCents != 600 {
		t.Fatalf("unexpected slice 0 month: %+v", st.Months[0])
	}
	if st.Months[1].Month != "2027-02" || st.Months[1].ShareCents != 600 || st.Months[1].NetShareCents != 600 {
		t.Fatalf("unexpected slice 1 month: %+v", st.Months[1])
	}
}

// Enrolling a partner replaces its generated code; links and checkouts that
// carry the old code must keep crediting it.
func TestPartnerKeepsRetiredGeneratedCode(t *testing.T) {
	for _, vanity := range []int{0, 1} {
		s, ctx, now := pSetup(t)
		const old = "mb00000001"
		if _, err := s.db.ExecContext(ctx, `INSERT INTO affiliate_profiles (account_id, code, is_vanity, created_at_utc, updated_at_utc) VALUES ('pa',?,?,'x','x')`, old, vanity); err != nil {
			t.Fatal(err)
		}
		if hit, err := s.RecordAffiliateClick(ctx, old, now); err != nil || !hit {
			t.Fatal("click before", hit, err)
		}
		pCreate(t, s, "botco", "pa", 2000, 365, now)
		for _, code := range []string{old, "botco"} {
			if hit, err := s.RecordAffiliateClick(ctx, code, now); err != nil || !hit {
				t.Fatalf("click %s: %v %v", code, hit, err)
			}
		}
		at := uMn(now, 1)
		for buyer, code := range map[string]string{"u1": old, "u2": "botco"} {
			attr, isNew, err := s.AttributeReferral(ctx, buyer, 0, code, at, "link", at)
			if err != nil || !isNew || attr.ReferrerAccountID != "pa" {
				t.Fatalf("attribute %s: %+v %v %v", code, attr, isNew, err)
			}
		}
		pSubRef(t, s, "u3", "s3", strings.ToUpper(old), at)
		uMint(t, s, uInv("i3", "s3", "u3", "p3", at), uMn(now, 2))
		if r := pRec(t, s, uMn(now, 3)); r.Attributed != 3 || r.Blocked != 0 {
			t.Fatal(r)
		}
		if st := pStmt(t, s, "botco", uMn(now, 4)); len(st.Months) != 1 || st.Months[0].ShareCents != 580 {
			t.Fatal(st.Months)
		}
		sum, err := s.PartnerProgramSummaryFor(ctx, "pa", 60, uMn(now, 4))
		if err != nil || sum.Funnel.Clicks != 3 {
			t.Fatal("clicks", sum.Funnel.Clicks, err)
		}
		ts, err := s.PartnerProgramTimeseriesFor(ctx, "pa", "day", 7, uMn(now, 4))
		ok(t, err)
		var tsClicks int64
		for _, b := range ts.Buckets {
			tsClicks += b.Clicks
		}
		if tsClicks != 3 {
			t.Fatal("timeseries clicks", tsClicks)
		}
		// The partner itself still cannot earn through its old code.
		if _, _, err := s.AttributeReferral(ctx, "pa", 0, old, at, "link", at); err == nil {
			t.Fatal("self-referral through the old code")
		}
	}
}

func TestVanityClaimKeepsGeneratedCode(t *testing.T) {
	s, ctx, now := pSetup(t)
	cfg := s.AffiliateConfig()
	cfg.PartnerMinPayingReferrals = -1 // no referral threshold in this test
	s.SetAffiliateConfig(cfg)
	const old = "mb00000001"
	if _, err := s.db.ExecContext(ctx, `INSERT INTO affiliate_profiles (account_id, code, is_vanity, created_at_utc, updated_at_utc) VALUES ('pa',?,0,'x','x')`, old); err != nil {
		t.Fatal(err)
	}
	claim := func(acct, slug string) error {
		_, err := s.ClaimVanityCode(ctx, acct, 0, slug, now)
		return err
	}
	owner := func(code string) string {
		o, err := referralCodeOwnerQ(ctx, s.db, code)
		ok(t, err)
		return o
	}
	ok(t, claim("pa", "first"))
	ok(t, claim("pa", "second"))
	// The generated code is kept; a custom code the account gave up is not.
	if owner(old) != "pa" || owner("second") != "pa" || owner("first") != "" {
		t.Fatal(owner(old), owner("second"), owner("first"))
	}
	// Nobody else can take the retired code or any code shaped like a generated one.
	for _, slug := range []string{old, "mbdeadbeef"} {
		if err := claim("other", slug); !errors.Is(err, ErrAffiliateCodeTaken) {
			t.Fatalf("claim %s: %v", slug, err)
		}
	}
	// The owner may go back to its own code, and it still counts once.
	ok(t, claim("pa", old))
	if _, err := s.RecordAffiliateClick(ctx, old, now); err != nil {
		t.Fatal(err)
	}
	d, err := s.GetAffiliateDashboard(ctx, "pa", 0, 10, now)
	if err != nil || d.Clicks != 1 {
		t.Fatal(d.Clicks, err)
	}
}

// A retired code and a second partner never make one subscription count twice.
func TestPartnerRetiredCodeAttributesOncePerSubscription(t *testing.T) {
	s, ctx, now := pSetup(t)
	for acct, code := range map[string]string{"pa": "mb00000001", "pb": "mb00000002"} {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO affiliate_profiles (account_id, code, is_vanity, created_at_utc, updated_at_utc) VALUES (?,?,0,'x','x')`, acct, code); err != nil {
			t.Fatal(err)
		}
	}
	pCreate(t, s, "botco", "pa", 2000, 365, now)
	pCreate(t, s, "acme", "pb", 2000, 365, now)
	pSubRef(t, s, "u1", "s1", "mb00000001", uMn(now, 1))
	if _, err := s.db.ExecContext(ctx, `UPDATE unlimited_subscriptions SET status='canceled' WHERE stripe_subscription_id='s1'`); err != nil {
		t.Fatal(err)
	}
	pSubRef(t, s, "u1", "s2", "acme", uMn(now, 2))
	if r := pRec(t, s, uMn(now, 3)); r.Attributed != 1 || r.Blocked != 0 {
		t.Fatal(r)
	}
	if r := pRec(t, s, uMn(now, 4)); r.Attributed+r.Blocked != 0 {
		t.Fatal("reconcile not idempotent", r)
	}
	if uQ(t, s, `SELECT COUNT(*) FROM partner_attributions WHERE account_id='u1' AND partner_code='botco'`) != 1 {
		t.Fatal("first touch through the retired code did not win")
	}
}

func TestPartnerCreateRejectsClosedAccount(t *testing.T) {
	s, ctx, now := pSetup(t)
	stamp := now.UTC().Format(time.RFC3339Nano)
	for _, tc := range []struct {
		name, acct, code, erasedAt string
	}{
		{"erased", "acct_closed_p", "closedco", stamp},
		{"pending_erasure", "acct_pending_p", "pendingco", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := s.db.ExecContext(ctx, `INSERT INTO account_closures (account_id, closed_at_utc, erased_at_utc) VALUES (?, ?, ?)`, tc.acct, stamp, tc.erasedAt); err != nil {
				t.Fatal(err)
			}
			if _, err := s.CreatePartner(ctx, Partner{
				Code:                tc.code,
				AccountID:           tc.acct,
				UnlimitedShareBps:   2000,
				AttributionTermDays: 365,
				Enabled:             true,
			}, now); !errors.Is(err, ErrPartnerAccountClosed) {
				t.Fatalf("CreatePartner on %s account = %v, want ErrPartnerAccountClosed", tc.name, err)
			}
			if got := uQ(t, s, `SELECT COUNT(*) FROM partners WHERE account_id='`+tc.acct+`' OR code='`+tc.code+`'`); got != 0 {
				t.Fatalf("expected 0 partners rows for %s account, got %d", tc.name, got)
			}
			if got := uQ(t, s, `SELECT COUNT(*) FROM affiliate_profiles WHERE account_id='`+tc.acct+`' OR code='`+tc.code+`'`); got != 0 {
				t.Fatalf("expected 0 affiliate_profiles rows for %s account, got %d", tc.name, got)
			}
		})
	}
}
