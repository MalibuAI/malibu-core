package billing

import (
	"context"
	"errors"
	"testing"
	"time"
)

const (
	qUnrev = `SELECT COUNT(*) FROM plan_fee_charges c WHERE c.account_id=? AND c.idempotency_key=? AND NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id=c.id)`
	qChg   = `FROM plan_fee_charges WHERE account_id=?`
)

func uSetup(t *testing.T) (*Store, context.Context, time.Time) {
	t.Helper()
	s := openTestBillingStore(t)
	enableUnlimitedSalesForTest(t, s)
	return s, context.Background(), time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
}

func uCfg(s *Store, rev, tri, ann bool) {
	c := s.unlimitedPlanConfig()
	c.RevocationEnabled, c.TrialEnabled, c.AnnualEnabled = rev, tri, ann
	s.SetUnlimitedPlanConfig(c)
}

func uMn(t time.Time, m int) time.Time { return t.Add(time.Duration(m) * time.Minute) }
func uDy(t time.Time, d int) time.Time { return t.Add(time.Duration(d) * 24 * time.Hour) }

func uInv(inv, sub, a, pi string, st time.Time) UnlimitedInvoiceInput {
	return UnlimitedInvoiceInput{InvoiceID: inv, SubscriptionID: sub, AccountID: a, CustomerID: "cus_" + a, PaymentIntentID: pi, AmountCents: UnlimitedMonthlyCentsPerSeat, Agents: 1, SubStatus: "active", CheckoutMode: "monthly", PeriodStartMs: st.UnixMilli(), PeriodEndMs: uDy(st, 30).UnixMilli()}
}

func uYInv(inv, sub, a, pi string, st time.Time) UnlimitedInvoiceInput {
	in := uInv(inv, sub, a, pi, st)
	in.AmountCents, in.CheckoutMode, in.PeriodEndMs = UnlimitedAnnualCentsPerSeat, "annual", uDy(st, 365).UnixMilli()
	return in
}

func uSub(s *Store, a, sub, cus, mod, st string, trEnd int64, at time.Time) error {
	return s.UpsertUnlimitedSubscription(context.Background(), UnlimitedSubscriptionWrite{AccountID: a, StripeSubscriptionID: sub, StripeCustomerID: cus, Mode: mod, Agents: 1, Status: st, TrialEndMs: trEnd}, at)
}

func ok(t *testing.T, e error, w ...error) {
	t.Helper()
	if len(w) == 0 && e != nil {
		t.Fatal(e)
	}
	if len(w) > 0 && !errors.Is(e, w[0]) {
		t.Fatalf("got %v want %v", e, w[0])
	}
}

func e2[T any](_ T, e error) error { return e }

func uMint(t *testing.T, s *Store, in UnlimitedInvoiceInput, at time.Time) UnlimitedStatus {
	t.Helper()
	st, err := s.MintUnlimitedSubscriptionInvoice(context.Background(), in, at)
	ok(t, err)
	return st
}

func uRev(t *testing.T, s *Store, ev, pi string, at time.Time) {
	t.Helper()
	ok(t, e2(s.RevokeUnlimitedSubscriptionPayment(context.Background(), ev, "charge.refunded", pi, UnlimitedRevokeReasonStripeRefund, at)))
}

func uDisp(t *testing.T, s *Store, ev, id, pi string, amt int64, at time.Time) {
	t.Helper()
	ok(t, e2(s.RecordUnlimitedSubscriptionDispute(context.Background(), ev, id, pi, amt, at)))
}

func uCD(s *Store, ev, id, res string, at time.Time) error {
	return e2(s.ApplyStripeDisputeClosed(context.Background(), ev, id, res, at))
}

func uDep(s *Store, ev, pi, a, cus string, amt int64, at time.Time) error {
	return e2(s.CreditStripeDeposit(context.Background(), StripeDepositInput{EventID: ev, EventType: "payment_intent.succeeded", PaymentIntentID: pi, AccountID: a, StripeCustomerID: cus, AmountCredits: amt}, at))
}

func uSet(s *Store, sub, st string, cp bool, ag int, at time.Time) error {
	return s.SetUnlimitedSubscriptionStatus(context.Background(), sub, st, cp, 0, 0, 0, ag, at)
}

func uOpRev(s *Store, a, k string, ch int64, r bool, at time.Time) error {
	return e2(s.RevokeUnlimited(context.Background(), RevokeUnlimitedInput{AccountID: a, ChargeID: ch, Reason: UnlimitedRevokeReasonOperatorAbuse, IdempotencyKey: k, RestoreCredits: r}, at))
}

func uQ(t *testing.T, s *Store, q string, args ...any) int64 {
	t.Helper()
	var n int64
	ok(t, s.db.QueryRowContext(context.Background(), q, args...).Scan(&n))
	return n
}

func uCh(t *testing.T, s *Store, i string) int64 {
	return uQ(t, s, `SELECT charge_id FROM unlimited_subscription_invoices WHERE stripe_invoice_id=?`, i)
}

func uSt(t *testing.T, s *Store, a string, at time.Time) UnlimitedStatus {
	t.Helper()
	v, e := s.GetUnlimitedStatus(context.Background(), a, at)
	ok(t, e)
	return v
}

func uBal(t *testing.T, s *Store, a string) PrepaidBalance {
	t.Helper()
	v, e := s.PrepaidBalanceFor(context.Background(), a)
	ok(t, e)
	return v
}

func TestUnlimitedAnnualSlicesAndTrialWindow(t *testing.T) {
	s, ctx, now := uSetup(t)
	uCfg(s, true, true, true)
	yr := uYInv("iy1", "sy1", "ay", "py1", now)
	if st := uMint(t, s, yr, now); !st.Active || st.Agents != 1 || compatFloorForTest(t, s) != 13 {
		t.Fatal(st)
	}
	var n, dur, price, s0, s1, rest int64
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(period_end_ms-period_start_ms),0),COALESCE(SUM(price_credits),0) `+qChg+` AND funding=?`, "ay", UnlimitedFundingStripe).Scan(&n, &dur, &price); err != nil || n != UnlimitedAnnualSlices || dur != yr.PeriodEndMs-yr.PeriodStartMs || price != UnlimitedAnnualCentsPerSeat*10_000 {
		t.Fatal(n, dur, price, err)
	}
	a0 := uDy(now, 31)
	uRev(t, s, "eyr", "py1", a0)
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(c.idempotency_key='stripe:iy1:0'),0),COALESCE(SUM(c.idempotency_key='stripe:iy1:1'),0),COALESCE(SUM(r.restore_credits),0) FROM plan_fee_revocations r JOIN plan_fee_charges c ON c.id=r.charge_id WHERE c.account_id='ay'`).Scan(&s0, &s1, &rest); err != nil || s0 != 0 || s1 != 1 || rest != 0 || compatFloorForTest(t, s) != 13 {
		t.Fatal(s0, s1, rest, err)
	}
	if st := uMint(t, s, uYInv("iy2", "sy1", "ay", "py2", a0), a0); st.Active || st.SubscriptionStatus != "canceled" {
		t.Fatal(st)
	}
	tr := uInv("it1", "st1", "at", "pt1", now)
	tr.AmountCents, tr.SubStatus, tr.CheckoutMode, tr.PeriodEndMs, tr.TrialEndMs = 100, "trialing", "trial", uDy(now, 2).UnixMilli(), uDy(now, 2).UnixMilli()
	if _, b := ClassifyUnlimitedInvoice(100, 2, "trialing", "trial"); b {
		t.Fatal("2seat")
	}
	ok(t, e2(s.MintUnlimitedSubscriptionInvoice(ctx, tr, now)), ErrPlanInvalidInput)
	tr.CardFingerprint = "fpt"
	if st := uMint(t, s, tr, now); !st.Active || !st.TrialActive || uQ(t, s, `SELECT period_end_ms-period_start_ms `+qChg, "at") != int64(UnlimitedTrialDuration/time.Millisecond) {
		t.Fatal(st)
	}
	x := tr
	x.InvoiceID, x.SubscriptionID, x.AccountID, x.CustomerID, x.PaymentIntentID = "itc", "stc", "at2", "cus_at2", "ptc"
	if st := uMint(t, s, x, now.Add(30*time.Second)); st.Active || uCh(t, s, "itc") != 0 || uQ(t, s, `SELECT COUNT(*) `+qChg, "at2") != 0 {
		t.Fatal(st)
	}
	ok(t, uSub(s, "at2", "stc", "cus_at2", "trial", "trialing", uDy(now, 1).UnixMilli(), now.Add(35*time.Second)))
	if st := uSt(t, s, "at2", now.Add(36*time.Second)); st.Active || st.TrialActive || st.SubscriptionStatus != "canceled" {
		t.Fatal(st)
	}
	uDisp(t, s, "edtc", "dptc", "ptc", 100_000, now.Add(37*time.Second))
	ok(t, uCD(s, "edtcl", "dptc", "lost", now.Add(38*time.Second)))
	if !uBal(t, s, "at2").StripeBlocked() {
		t.Fatal("blocked")
	}
	ok(t, e2(s.db.ExecContext(ctx, `INSERT INTO unlimited_trial_fingerprints (account_id,stripe_customer_id,card_fingerprint,created_at_utc) VALUES ('au','cu','',?)`, now.Format(unlimTSFmt))))
	upd := tr
	upd.InvoiceID, upd.SubscriptionID, upd.AccountID, upd.CustomerID, upd.PaymentIntentID = "itu", "stu", "au", "cu", "ptu"
	ok(t, uSub(s, "au", "stu", "cu", "trial", "trialing", 0, now.Add(39*time.Second)))
	if st := uMint(t, s, upd, now.Add(40*time.Second)); st.Active || st.SubscriptionStatus != "canceled" || uCh(t, s, "itu") != 0 {
		t.Fatal(st)
	}
	s2 := tr
	s2.InvoiceID, s2.PaymentIntentID = "it2", "pt2"
	if uMint(t, s, s2, uMn(now, 1)); uCh(t, s, "it2") != 0 || uQ(t, s, `SELECT COUNT(*) `+qChg, "at") != 1 {
		t.Fatal("2nd")
	}
	uRev(t, s, "et2", "pt2", uMn(now, 2))
	if uBal(t, s, "at").StripeBlocked() {
		t.Fatal("froze")
	}
	uDisp(t, s, "et2d", "dpt2", "pt2", 1, uMn(now, 3))
	var subSt string
	if uQ(t, s, `SELECT COUNT(*) FROM plan_fee_revocations WHERE account_id='at'`) != 0 || s.db.QueryRowContext(ctx, `SELECT status FROM unlimited_subscriptions WHERE stripe_subscription_id='st1'`).Scan(&subSt) != nil || subSt != "trialing" || uQ(t, s, `SELECT COUNT(*) FROM prepaid_stripe_disputes WHERE dispute_id='dpt2'`) != 1 || !uBal(t, s, "at").StripeBlocked() {
		t.Fatal(subSt)
	}
	uRev(t, s, "et1r", "pt1", uMn(now, 4))
	if st := uSt(t, s, "at", uMn(now, 5)); st.Active || st.TrialActive || st.SubscriptionStatus != "canceled" {
		t.Fatal(st)
	}
}

func TestUnlimitedCardAdmitScopingAndGuards(t *testing.T) {
	s, ctx, now := uSetup(t)
	const a = "ac"
	i1 := uInv("ic1", "sc1", a, "pc1", now)
	nc := i1
	nc.CustomerID = ""
	ok(t, e2(s.MintUnlimitedSubscriptionInvoice(ctx, nc, now)), ErrPlanInvalidInput)
	uMint(t, s, i1, now)
	h, err := admitUnlimitedTest(t, s, a, "r1", UnlimitedModel, uMn(now, 1))
	if err != nil || !h.UnlimitedApplied || h.BoundCredits != 0 {
		t.Fatal(h, err)
	}
	if cl := closeUnlimitedTest(t, s, h.HoldID, 1000, 0, 100, uMn(now, 2)); cl.GrossCredits != 0 {
		t.Fatal(cl)
	}
	ok(t, e2(s.SubscribeUnlimitedAgents(ctx, a, 1, "", uMn(now, 2))), ErrUnlimitedStripeSubscriptionActive)
	ok(t, uSet(s, "sc1", "active", true, 0, uMn(now, 3)))
	if st := uMint(t, s, uInv("ic2", "sc1", a, "pc2", uDy(now, 30)), uMn(now, 4)); !st.Active || !st.CancelAtPeriodEnd {
		t.Fatal(st)
	}
	uRev(t, s, "ec1r", "pc1", uMn(now, 5))
	t30 := uMn(uDy(now, 30), 1)
	if st := uSt(t, s, a, t30); !st.Active || st.SubscriptionStatus != "active" {
		t.Fatal(st)
	}
	ok(t, uSet(s, "sc1", "active", true, 0, uMn(t30, 1)))
	if st := uMint(t, s, uInv("ic3", "sc1", a, "pc3", uDy(now, 60)), uMn(t30, 2)); !st.Active || st.SubscriptionStatus != "active" || uCh(t, s, "ic3") == 0 {
		t.Fatal(st)
	}
	uDisp(t, s, "ed1", "dpc2", "pc2", 25_000_000, uMn(now, 7))
	uDisp(t, s, "ed2", "dpc2", "pc2", 25_000_000, uMn(now, 8))
	if !uBal(t, s, a).StripeBlocked() {
		t.Fatal("blocked")
	}
	ok(t, e2(admitUnlimitedTest(t, s, a, "r2", UnlimitedModel, uMn(now, 9))), ErrRoutedBillingUnsupported)
	ok(t, uCD(s, "edw", "dpc2", "won", uMn(now, 10)))
	uDisp(t, s, "ed3", "dpc2", "pc2", 25_000_000, uMn(now, 11))
	if uBal(t, s, a).StripeBlocked() {
		t.Fatal("refrozen")
	}
	if !ValidUnlimitedAttribution("hero", "ref_1") || ValidUnlimitedAttribution("bad src", "") || ValidUnlimitedAttribution("", "bad.ref") {
		t.Fatal("attr")
	}
	uMint(t, s, uInv("iex", "sex", "aex", "pex", uDy(now, -35)), uDy(now, -35))
	uRev(t, s, "eex", "pex", now)
	ok(t, uSet(s, "sex", "active", false, 0, uMn(now, 1)))
	ok(t, uSub(s, "aex", "sex", "cus_aex", "monthly", "active", 0, uMn(now, 2)))
	if st := uMint(t, s, uInv("iex2", "sex", "aex", "pex2", uMn(now, 3)), uMn(now, 3)); st.Active || st.SubscriptionStatus != "canceled" || uQ(t, s, `SELECT COUNT(*) `+qChg, "aex") != 1 {
		t.Fatal(st)
	}
	ok(t, uSub(s, "aex", "sex", "cus_other", "monthly", "active", 0, now), ErrStripeCustomerMismatch)
	cInv := uInv("ican", "scan", "aex", "pcan", now)
	cInv.SubStatus = "canceled"
	if uMint(t, s, cInv, now); uCh(t, s, "ican") != 0 {
		t.Fatal("canceled")
	}
	for _, b := range []string{"", "bogus"} {
		ok(t, uSet(s, "sex", b, false, 0, now), ErrPlanInvalidInput)
	}
	for _, ag := range []int{-1, 3} {
		ok(t, uSet(s, "sex", "active", false, ag, now), ErrPlanInvalidInput)
	}
	pr := uInv("ipr", "sex", "aex", "ppr", now)
	pr.BillingReason = "subscription_update"
	ok(t, e2(s.MintUnlimitedSubscriptionInvoice(ctx, pr, now)), ErrPlanInvalidInput)
	seedAdditionalPrepaidDeposit(t, s, "amb", "mb1", UnlimitedPriceCredits, now)
	ok(t, e2(s.SubscribeUnlimitedAgents(ctx, "amb", 1, "kmb", now)))
	if st := uMint(t, s, uInv("imb", "smb", "amb", "pmb", uMn(now, 1)), uMn(now, 1)); !st.Active || uCh(t, s, "imb") != 0 {
		t.Fatal(st)
	}
	uMint(t, s, uInv("il1", "sl1", "alv", "pl1", now), now)
	if st := uMint(t, s, uInv("il2", "sl2", "alv", "pl2", now), uMn(now, 1)); !st.Active || uCh(t, s, "il2") != 0 {
		t.Fatal(st)
	}
	ok(t, uSet(s, "sl1", "canceled", false, 0, uMn(now, 2)))
	seedAdditionalPrepaidDeposit(t, s, "alv", "lv1", UnlimitedPriceCredits, now)
	ok(t, e2(s.SubscribeUnlimitedAgents(ctx, "alv", 1, "klv", uDy(now, 25))), ErrUnlimitedStripeSubscriptionActive)
	ok(t, uSub(s, "ao", "so", "cus_alv", "monthly", "active", 0, now), ErrStripeCustomerMismatch)
	ok(t, e2(s.BindStripeCustomer(ctx, "ao", "cus_alv", now)), ErrStripeCustomerMismatch)
	ok(t, uDep(s, "ec", "pec", "ao", "cus_alv", 1_000_000, now), ErrStripeCustomerMismatch)
}

func TestUnlimitedRevocationDisabledRollsBackAndSecondLiveStatus(t *testing.T) {
	s, ctx, now := uSetup(t)
	uMint(t, s, uInv("iro", "sro", "aro", "pro", now), now)
	uCfg(s, false, false, false) // turned off after the subscription started
	ok(t, e2(s.RevokeUnlimitedSubscriptionPayment(ctx, "ero", "charge.refunded", "pro", UnlimitedRevokeReasonStripeRefund, uMn(now, 1))), ErrUnlimitedRevocationDisabled)
	ok(t, e2(s.RecordUnlimitedSubscriptionDispute(ctx, "edr", "dpr", "pro", 1, uMn(now, 1))), ErrUnlimitedRevocationDisabled)
	if uQ(t, s, `SELECT COUNT(*) FROM prepaid_stripe_events`)+uQ(t, s, `SELECT COUNT(*) FROM prepaid_stripe_disputes`) != 0 || uBal(t, s, "aro").StripeBlocked() {
		t.Fatal("events")
	}
	uCfg(s, true, false, false) // webhook retry after enabling must freeze
	uDisp(t, s, "edr", "dpr", "pro", 1, uMn(now, 2))
	if !uBal(t, s, "aro").StripeBlocked() {
		t.Fatal("retry unfrozen")
	}
}

func TestStripeOnlyOperatorRevokeReplayAndCancel(t *testing.T) {
	s, ctx, now := uSetup(t)
	uCfg(s, true, false, true)
	uMint(t, s, uInv("iop1", "sop1", "aop", "pop1", now), now)
	ok(t, uOpRev(s, "aop", "bad\x1fk", 0, false, now), ErrPlanInvalidInput)
	ok(t, uOpRev(s, "aop", "op1", 0, true, uMn(now, 1)))
	var status string
	var chID int64
	if err := s.db.QueryRowContext(ctx, `SELECT status,(SELECT charge_id FROM plan_fee_revocations WHERE account_id='aop' LIMIT 1) FROM unlimited_subscriptions WHERE stripe_subscription_id='sop1'`).Scan(&status, &chID); err != nil || status != "canceled" {
		t.Fatal(status, err)
	}
	ok(t, uOpRev(s, "aop", "op1", 0, true, uMn(now, 2)))
	ok(t, uOpRev(s, "aop", "op1", 0, false, uMn(now, 2)), ErrPlanIdempotencyConflict)
	ok(t, uOpRev(s, "aop", "op1", chID+99, true, uMn(now, 3)), ErrPlanIdempotencyConflict)
	uMint(t, s, uYInv("ioma", "soma", "aoma", "poma", now), now)
	ok(t, uOpRev(s, "aoma", "opm", 0, false, uMn(now, 1)))
	ok(t, uOpRev(s, "aoma", "opm", uQ(t, s, `SELECT MIN(id) `+qChg, "aoma"), false, uMn(now, 2)), ErrPlanIdempotencyConflict)
}

func TestRefundRevokesOnlyThatSubscription(t *testing.T) {
	s, _, now := uSetup(t)
	const a = "a2"
	uMint(t, s, uInv("ia", "sa", a, "pa", now), now)
	ok(t, uSet(s, "sa", "canceled", false, 0, now))
	uMint(t, s, uInv("ib", "sb", a, "pb", now), now)
	uMint(t, s, uInv("ib2", "sb", a, "pb2", uDy(now, 30)), uMn(now, 1))
	uRev(t, s, "ea", "pa", uMn(now, 1))
	uRev(t, s, "eb2", "pb2", uMn(now, 2))
	ok(t, uSet(s, "sb", "active", false, 0, uMn(now, 3)))
	st := uSt(t, s, a, uMn(now, 4))
	if uQ(t, s, qUnrev, a, "stripe:ia") != 0 || uQ(t, s, qUnrev, a, "stripe:ib") != 1 || !st.Active || st.SubscriptionStatus != "active" {
		t.Fatal(st)
	}
}

func TestLostDisputeCollectsPAYGWhenOnlyCardPeriodIsLive(t *testing.T) {
	s, ctx, now := uSetup(t)
	const a = "asl"
	ok(t, uDep(s, "esl", "psl", a, "cus_"+a, 10_000_000, now))
	ok(t, e2(s.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits=paid_credits WHERE account_id=?`, a)))
	uMint(t, s, uInv("isl", "ssl", a, "pslf", now), now)
	ok(t, e2(s.ApplyStripeDisputeCreated(ctx, "eslo", "dpsl", "psl", 10_000_000, uMn(now, 1))))
	seedAdditionalPrepaidDeposit(t, s, a, "sl1", 4_000_000, uMn(now, 2))
	ok(t, uCD(s, "eslc", "dpsl", "lost", uMn(now, 3)))
	var n, clawed, short int64
	bal := uBal(t, s, a)
	if s.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM plan_fee_revocations WHERE account_id=?),clawed_back_credits,shortfall_credits FROM prepaid_stripe_disputes WHERE dispute_id='dpsl'`, a).Scan(&n, &clawed, &short) != nil || n != 0 || clawed != 4_000_000 || short != 6_000_000 || !bal.StripeBlocked() || bal.StripeClawbackOwed != short || bal.RawUSDCAvailable() != 0 || !uSt(t, s, a, uMn(now, 4)).Active {
		t.Fatal(n, clawed, short, bal)
	}
}

func TestSubscriptionPIMissesPAYGAndMixedReplayConflicts(t *testing.T) {
	s, ctx, now := uSetup(t)
	const a = "api"
	uMint(t, s, uInv("ipi", "spi", a, "psub", now), now)
	ok(t, e2(s.MintUnlimitedSubscriptionInvoice(ctx, uInv("idup", "spi2", "ap2", "psub", now), now)), ErrUnlimitedPaymentIntentUsed)
	ok(t, e2(s.ApplyStripeRefund(ctx, "e1", "psub", 1, now)), ErrStripePaymentNotFound)
	ok(t, e2(s.ApplyStripeDisputeCreated(ctx, "e2", "d1", "psub", 1, now)), ErrStripePaymentNotFound)
	ok(t, uDep(s, "e3", "psub", a, "cus_"+a, 1_000_000, now), ErrUnlimitedPaymentIntentUsed)
	ok(t, uDep(s, "e4", "pdep", "adep", "cus_adep", 1_000_000, now))
	ok(t, uDep(s, "e4", "pdep", "adep", "cus_adep", 1_000_000, uMn(now, 1))) // replay no-op
	if uQ(t, s, `SELECT COUNT(*) FROM prepaid_stripe_events WHERE payment_intent_id='psub'`) != 0 || uBal(t, s, "adep").PaidCredits != 1_000_000 {
		t.Fatal("replay")
	}
	ok(t, e2(s.MintUnlimitedSubscriptionInvoice(ctx, uInv("idep", "sdep", "adep", "pdep", now), now)), ErrUnlimitedPaymentIntentUsed)
	ok(t, e2(s.db.ExecContext(ctx, `INSERT INTO plan_fee_charges (account_id,tier,event_type,model,price_credits,agents,period_start_ms,period_end_ms,idempotency_key,created_at_utc) VALUES (?,'unlimited','subscribe','m',25000000,1,?,?,'b',?)`, a, now.UnixMilli(), uMn(now, 60).UnixMilli(), now.Format(unlimTSFmt))))
	ok(t, uOpRev(s, a, "k", 0, true, uMn(now, 1)))
	ok(t, uOpRev(s, a, "k", 0, false, uMn(now, 2)), ErrPlanIdempotencyConflict)
	ok(t, uOpRev(s, a, "k", 999999, true, uMn(now, 2)), ErrPlanIdempotencyConflict)
	uMint(t, s, uInv("ievc", "sevc", "aevc", "pevc", now), now)
	ok(t, e2(s.db.ExecContext(ctx, `INSERT INTO prepaid_stripe_events (event_id,event_type,payment_intent_id,account_id,processed_at_utc) VALUES ('evc','payment_intent.succeeded','poth','aevc',?)`, now.Format(unlimTSFmt))))
	ok(t, e2(s.RevokeUnlimitedSubscriptionPayment(ctx, "evc", "charge.refunded", "pevc", UnlimitedRevokeReasonStripeRefund, uMn(now, 1))), ErrPlanIdempotencyConflict)
	if !uSt(t, s, "aevc", uMn(now, 1)).Active {
		t.Fatal("rev")
	}
	uRev(t, s, "eok", "pevc", uMn(now, 2))
	uRev(t, s, "eok", "pevc", uMn(now, 3))
}
