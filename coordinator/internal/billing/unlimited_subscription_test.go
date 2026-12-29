package billing

import (
	"context"
	"database/sql"
	"errors"
	"strings"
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
	ok(t, e2(admitUnlimitedTest(t, s, a, "r2", UnlimitedModel, uMn(now, 9))), ErrRoutedInsufficientPrepaid)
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
	for _, ag := range []int{-1, UnlimitedMaxAgents + 1} {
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

func TestUnlimitedSubscriptionCancelTimestampsAndEvents(t *testing.T) {
	s, ctx, now := uSetup(t)
	const a, sub = "act", "sub_ct"
	t1 := now
	t2 := uMn(now, 15)
	t3 := uMn(now, 30)
	t4 := uMn(now, 45)
	t5 := uMn(now, 60)
	t6 := uMn(now, 75)
	canceledAt := uMn(now, 70)

	// Start active with cancel_at_period_end = false.
	ok(t, s.UpsertUnlimitedSubscription(ctx, UnlimitedSubscriptionWrite{
		AccountID: a, StripeSubscriptionID: sub, StripeCustomerID: "cus_" + a,
		Mode: "monthly", Agents: 1, Status: "active", EventTimeMs: t1.UnixMilli(),
	}, t1))
	if got := uQ(t, s, `SELECT cancel_requested_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, sub); got != 0 {
		t.Fatalf("initial cancel_requested_at_ms = %d, want 0", got)
	}
	if got := uQ(t, s, `SELECT canceled_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, sub); got != 0 {
		t.Fatalf("initial canceled_at_ms = %d, want 0", got)
	}

	// Cancel requested at t2 with Stripe canceled_at populated while still active:
	// cancel_requested_at_ms = t2, canceled_at_ms MUST remain 0.
	ok(t, s.SetUnlimitedSubscriptionStatusAt(ctx, sub, "active", true, 0, 0, 0, 1, t2.UnixMilli(), t2.UnixMilli(), t2))
	if got := uQ(t, s, `SELECT cancel_requested_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, sub); got != t2.UnixMilli() {
		t.Fatalf("cancel_requested_at_ms after cancel = %d, want %d", got, t2.UnixMilli())
	}
	if got := uQ(t, s, `SELECT canceled_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, sub); got != 0 {
		t.Fatalf("canceled_at_ms must stay 0 while still active, got %d", got)
	}

	// Stale/earlier transition at t1 or non-transition sync (eventTimeMs=0) preserves t2;
	// a later explicit cancel transition at t3 advances cancel_requested_at_ms to MAX(t2, t3) = t3.
	ok(t, s.SetUnlimitedSubscriptionStatusAt(ctx, sub, "active", true, 0, 0, 0, 1, 0, t1.UnixMilli(), t3))
	if got := uQ(t, s, `SELECT cancel_requested_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, sub); got != t2.UnixMilli() {
		t.Fatalf("stale update must not backdate cancel_requested_at_ms: got %d, want %d", got, t2.UnixMilli())
	}
	ok(t, s.SetUnlimitedSubscriptionStatusAt(ctx, sub, "active", true, 0, 0, 0, 1, 0, 0, t3))
	if got := uQ(t, s, `SELECT cancel_requested_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, sub); got != t2.UnixMilli() {
		t.Fatalf("non-transition sync must preserve cancel_requested_at_ms: got %d, want %d", got, t2.UnixMilli())
	}
	ok(t, s.SetUnlimitedSubscriptionStatusAt(ctx, sub, "active", true, 0, 0, 0, 1, 0, t3.UnixMilli(), t3))
	if got := uQ(t, s, `SELECT cancel_requested_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, sub); got != t3.UnixMilli() {
		t.Fatalf("cancel_requested_at_ms after later explicit transition = %d, want %d", got, t3.UnixMilli())
	}

	// Live subscription reactivated (cancel_at_period_end = false) at t4 -> clears cancel_requested_at_ms and keeps canceled_at_ms=0.
	ok(t, s.SetUnlimitedSubscriptionStatusAt(ctx, sub, "active", false, 0, 0, 0, 1, 0, t4.UnixMilli(), t4))
	if got := uQ(t, s, `SELECT cancel_requested_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, sub); got != 0 {
		t.Fatalf("cancel_requested_at_ms after reactivate = %d, want 0", got)
	}
	if got := uQ(t, s, `SELECT canceled_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, sub); got != 0 {
		t.Fatalf("canceled_at_ms after reactivate = %d, want 0", got)
	}

	// Cancel requested again at t5, then canceled with cancel_at_period_end=false at t6 (canceledAt).
	ok(t, s.SetUnlimitedSubscriptionStatusAt(ctx, sub, "active", true, 0, 0, 0, 1, 0, t5.UnixMilli(), t5))
	ok(t, s.SetUnlimitedSubscriptionStatusAt(ctx, sub, "canceled", false, 0, 0, 0, 1, canceledAt.UnixMilli(), t6.UnixMilli(), t6))
	if got := uQ(t, s, `SELECT cancel_requested_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, sub); got != t5.UnixMilli() {
		t.Fatalf("cancel_requested_at_ms must be preserved on canceled: got %d, want %d", got, t5.UnixMilli())
	}
	if got := uQ(t, s, `SELECT canceled_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, sub); got != canceledAt.UnixMilli() {
		t.Fatalf("canceled_at_ms = %d, want %d", got, canceledAt.UnixMilli())
	}

	// Later sync with a different canceledAt must not overwrite the original canceled_at_ms.
	ok(t, s.SetUnlimitedSubscriptionStatusAt(ctx, sub, "canceled", false, 0, 0, 0, 1, t6.Add(time.Hour).UnixMilli(), t6.Add(time.Hour).UnixMilli(), t6.Add(time.Hour)))
	if got := uQ(t, s, `SELECT canceled_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, sub); got != canceledAt.UnixMilli() {
		t.Fatalf("canceled_at_ms overwritten: got %d, want %d", got, canceledAt.UnixMilli())
	}

	// RecordUnlimitedSubscriptionEvent persists row and ignores duplicate event_id.
	ev := UnlimitedSubscriptionEvent{
		EventID:              "evt_sub_1",
		StripeSubscriptionID: sub,
		AccountID:            a,
		EventType:            "customer.subscription.updated",
		Status:               "active",
		CancelAtPeriodEnd:    true,
		Agents:               1,
		CanceledAtMs:         canceledAt.UnixMilli(),
		CancelAtMs:           t6.UnixMilli(),
		EventCreatedMs:       t5.UnixMilli(),
	}
	ok(t, s.RecordUnlimitedSubscriptionEvent(ctx, ev, t5))
	ok(t, s.RecordUnlimitedSubscriptionEvent(ctx, ev, t6))
	if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_subscription_events WHERE event_id='evt_sub_1'`); got != 1 {
		t.Fatalf("event count = %d, want 1", got)
	}
	var gotCancelAt, gotCanceledAt, gotEvCreated int64
	ok(t, s.db.QueryRowContext(ctx, `SELECT cancel_at_ms, canceled_at_ms, event_created_ms FROM unlimited_subscription_events WHERE event_id='evt_sub_1'`).Scan(&gotCancelAt, &gotCanceledAt, &gotEvCreated))
	if gotCancelAt != t6.UnixMilli() || gotCanceledAt != canceledAt.UnixMilli() || gotEvCreated != t5.UnixMilli() {
		t.Fatalf("event timestamps = (%d, %d, %d), want (%d, %d, %d)", gotCancelAt, gotCanceledAt, gotEvCreated, t6.UnixMilli(), canceledAt.UnixMilli(), t5.UnixMilli())
	}

	// Refund revocation also sets canceled_at_ms and appends ledger event.
	revAt := uMn(now, 90)
	uMint(t, s, uInv("irev_ts", "srev_ts", "arev_ts", "prev_ts", now), now)
	uRev(t, s, "erev_ts", "prev_ts", revAt)
	if got := uQ(t, s, `SELECT canceled_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id='srev_ts'`); got != revAt.UnixMilli() {
		t.Fatalf("refund canceled_at_ms = %d, want %d", got, revAt.UnixMilli())
	}
	if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_subscription_events WHERE event_id='ledger:cancel:erev_ts' AND status='canceled' AND canceled_at_ms=?`, revAt.UnixMilli()); got != 1 {
		t.Fatalf("refund ledger event count = %d, want 1", got)
	}

	// Operator RevokeUnlimited sets canceled_at_ms and appends ledger.operator_revoked event (replayed key writes once).
	opAt := uMn(now, 100)
	uMint(t, s, uInv("iop_ts", "sop_ts", "aop_ts", "pop_ts", now), now)
	ok(t, uOpRev(s, "aop_ts", "oprev_ts_key", 0, false, opAt))
	ok(t, uOpRev(s, "aop_ts", "oprev_ts_key", 0, false, opAt.Add(time.Minute)))
	if got := uQ(t, s, `SELECT canceled_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id='sop_ts'`); got != opAt.UnixMilli() {
		t.Fatalf("operator revoke canceled_at_ms = %d, want %d", got, opAt.UnixMilli())
	}
	if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_subscription_events WHERE stripe_subscription_id='sop_ts' AND event_type='ledger.operator_revoked' AND canceled_at_ms=?`, opAt.UnixMilli()); got != 1 {
		t.Fatalf("operator revoke event count = %d, want 1", got)
	}

	// noGrant invoice cancel sets canceled_at_ms and appends ledger.nongrant_canceled event.
	ngAt := uMn(now, 110)
	ok(t, uSub(s, "ang_ts", "sng_ts", "cus_ang_ts", "monthly", "incomplete", 0, now))
	uCfg(s, true, true, true)
	c := s.unlimitedPlanConfig()
	c.SalesEnabled = false
	s.SetUnlimitedPlanConfig(c)
	_, err := s.MintUnlimitedSubscriptionInvoice(ctx, uInv("ing_ts", "sng_ts", "ang_ts", "png_ts", ngAt), ngAt)
	ok(t, err)
	if got := uQ(t, s, `SELECT canceled_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id='sng_ts'`); got != ngAt.UnixMilli() {
		t.Fatalf("nongrant canceled_at_ms = %d, want %d", got, ngAt.UnixMilli())
	}
	if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_subscription_events WHERE event_id='ledger:nongrant:ing_ts' AND event_type='ledger.nongrant_canceled' AND canceled_at_ms=?`, ngAt.UnixMilli()); got != 1 {
		t.Fatalf("nongrant event count = %d, want 1", got)
	}

	// Upgrade migration: older table without cancel_requested_at_ms/canceled_at_ms migrates without bumping compat floor.
	sMig := openTestBillingStore(t)
	floorBefore := compatFloorForTest(t, sMig)
	ok(t, e2(sMig.db.ExecContext(ctx, `DROP TABLE unlimited_subscriptions`)))
	ok(t, e2(sMig.db.ExecContext(ctx, `CREATE TABLE unlimited_subscriptions (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		account_id TEXT NOT NULL,
		stripe_subscription_id TEXT NOT NULL UNIQUE,
		stripe_customer_id TEXT NOT NULL DEFAULT '',
		mode TEXT NOT NULL CHECK(mode IN ('trial','monthly','annual')),
		agents INTEGER NOT NULL CHECK(agents IN (1,2)),
		status TEXT NOT NULL CHECK(status IN ('incomplete','trialing','active','past_due','canceled','unpaid','paused')),
		trial_end_ms INTEGER NOT NULL DEFAULT 0,
		current_period_start_ms INTEGER NOT NULL DEFAULT 0,
		current_period_end_ms INTEGER NOT NULL DEFAULT 0,
		cancel_at_period_end INTEGER NOT NULL DEFAULT 0 CHECK(cancel_at_period_end IN (0,1)),
		attribution_src TEXT NOT NULL DEFAULT '',
		referral_code TEXT NOT NULL DEFAULT '',
		created_at_utc TEXT NOT NULL,
		updated_at_utc TEXT NOT NULL
	)`)))
	ok(t, sMig.ensureUnlimitedPlanTables(ctx))
	for _, col := range []string{"cancel_requested_at_ms", "canceled_at_ms"} {
		exists, err := sMig.columnExists(ctx, "unlimited_subscriptions", col)
		if err != nil || !exists {
			t.Fatalf("column %s missing after migration: exists=%v err=%v", col, exists, err)
		}
	}
	if floorAfter := compatFloorForTest(t, sMig); floorAfter != floorBefore {
		t.Fatalf("compat floor bumped by additive telemetry migration: before=%d after=%d", floorBefore, floorAfter)
	}

	// upsertUnlimitedSubscriptionTx conflict + preserveCancel semantics, and non-fatal validation in recordSubEventsBestEffort.
	const upSub, upAcct = "sub_up_pres", "aup_pres"
	ok(t, s.UpsertUnlimitedSubscription(ctx, UnlimitedSubscriptionWrite{
		AccountID: upAcct, StripeSubscriptionID: upSub, StripeCustomerID: "cus_" + upAcct,
		Mode: "monthly", Agents: 1, Status: "active", CancelAtPeriodEnd: true, EventTimeMs: t2.UnixMilli(),
	}, t2))
	ok(t, s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return upsertUnlimitedSubscriptionTx(ctx, conn, UnlimitedSubscriptionWrite{
			AccountID: upAcct, StripeSubscriptionID: upSub, StripeCustomerID: "cus_" + upAcct,
			Mode: "monthly", Agents: 1, Status: "active", CancelAtPeriodEnd: false, EventTimeMs: t3.UnixMilli(),
		}, true, t3)
	}))
	if got := uQ(t, s, `SELECT cancel_requested_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, upSub); got != t2.UnixMilli() {
		t.Fatalf("preserveCancel upsert changed cancel_requested_at_ms: got %d, want %d", got, t2.UnixMilli())
	}
	// Non-transition sync (eventTimeMs=0) reading live cancel_at_period_end=false intentionally clears cancel_requested_at_ms (reactivation).
	ok(t, s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return upsertUnlimitedSubscriptionTx(ctx, conn, UnlimitedSubscriptionWrite{
			AccountID: upAcct, StripeSubscriptionID: upSub, StripeCustomerID: "cus_" + upAcct,
			Mode: "monthly", Agents: 1, Status: "active", CancelAtPeriodEnd: false, EventTimeMs: 0,
		}, false, t4)
	}))
	if got := uQ(t, s, `SELECT cancel_requested_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, upSub); got != 0 {
		t.Fatalf("non-preserve upsert cancel=false must clear cancel_requested_at_ms: got %d, want 0", got)
	}
	// Invalid event payload must be skipped non-fatally by recordSubEventsBestEffort.
	s.recordSubEventsBestEffort(ctx, []UnlimitedSubscriptionEvent{{EventID: "", Status: "bogus"}}, now)
}

func TestUnlimitedSubEventInsertFailureDoesNotAbortMoneyPaths(t *testing.T) {
	s, ctx, now := uSetup(t)
	uCfg(s, true, true, true)
	end := now.Add(30 * 24 * time.Hour)

	// Force every insert into unlimited_subscription_events to fail via SQL trigger.
	ok(t, e2(s.db.ExecContext(ctx, `CREATE TRIGGER fail_sub_event_insert BEFORE INSERT ON unlimited_subscription_events BEGIN SELECT RAISE(ABORT, 'simulated telemetry failure'); END`)))

	// 1. RevokeUnlimited commits even when event insert fails.
	ok(t, s.UpsertUnlimitedSubscription(ctx, UnlimitedSubscriptionWrite{
		AccountID: "acct_sf_rev", StripeSubscriptionID: "sub_sf_rev", StripeCustomerID: "cus_sf_rev",
		Mode: "monthly", Agents: 1, Status: "active", PeriodStartMs: now.UnixMilli(), PeriodEndMs: end.UnixMilli(),
	}, now))
	if _, err := s.MintUnlimitedSubscriptionInvoice(ctx, UnlimitedInvoiceInput{
		InvoiceID: "in_sf_rev", SubscriptionID: "sub_sf_rev", AccountID: "acct_sf_rev", CustomerID: "cus_sf_rev",
		PaymentIntentID: "pi_sf_rev", AmountCents: UnlimitedMonthlyCentsPerSeat, Agents: 1, SubStatus: "active",
		PeriodStartMs: now.UnixMilli(), PeriodEndMs: end.UnixMilli(),
	}, now); err != nil {
		t.Fatalf("mint rev sub: %v", err)
	}
	if _, err := s.RevokeUnlimited(ctx, RevokeUnlimitedInput{
		AccountID: "acct_sf_rev", Reason: UnlimitedRevokeReasonOperatorAbuse, IdempotencyKey: "rev_sf_1",
	}, now.Add(time.Minute)); err != nil {
		t.Fatalf("RevokeUnlimited aborted by telemetry failure: %v", err)
	}
	var status string
	ok(t, s.db.QueryRowContext(ctx, `SELECT status FROM unlimited_subscriptions WHERE stripe_subscription_id='sub_sf_rev'`).Scan(&status))
	if status != "canceled" {
		t.Fatalf("RevokeUnlimited status = %q, want canceled", status)
	}

	// 2. Non-grant MintUnlimitedSubscriptionInvoice commits even when event insert fails.
	ok(t, s.UpsertUnlimitedSubscription(ctx, UnlimitedSubscriptionWrite{
		AccountID: "acct_sf_ng", StripeSubscriptionID: "sub_sf_ng", StripeCustomerID: "cus_sf_ng",
		Mode: "monthly", Agents: 1, Status: "active", PeriodStartMs: now.UnixMilli(), PeriodEndMs: end.UnixMilli(),
	}, now))
	cfgClosed := s.unlimitedPlanConfig()
	cfgClosed.SalesEnabled = false
	s.SetUnlimitedPlanConfig(cfgClosed)
	if _, err := s.MintUnlimitedSubscriptionInvoice(ctx, UnlimitedInvoiceInput{
		InvoiceID: "in_sf_ng", SubscriptionID: "sub_sf_ng", AccountID: "acct_sf_ng", CustomerID: "cus_sf_ng",
		PaymentIntentID: "pi_sf_ng", AmountCents: UnlimitedMonthlyCentsPerSeat, Agents: 1, SubStatus: "active",
		PeriodStartMs: now.UnixMilli(), PeriodEndMs: end.UnixMilli(),
	}, now); err != nil {
		t.Fatalf("non-grant MintUnlimitedSubscriptionInvoice aborted by telemetry failure: %v", err)
	}
	ok(t, s.db.QueryRowContext(ctx, `SELECT status FROM unlimited_subscriptions WHERE stripe_subscription_id='sub_sf_ng'`).Scan(&status))
	if status != "canceled" {
		t.Fatalf("non-grant status = %q, want canceled", status)
	}

	// 3. RevokeUnlimitedSubscriptionPayment commits even when event insert fails.
	enableUnlimitedSalesForTest(t, s)
	uCfg(s, true, true, true)
	if _, err := s.MintUnlimitedSubscriptionInvoice(ctx, UnlimitedInvoiceInput{
		InvoiceID: "in_sf_pay", SubscriptionID: "sub_sf_pay", AccountID: "acct_sf_pay", CustomerID: "cus_sf_pay",
		PaymentIntentID: "pi_sf_pay", AmountCents: UnlimitedMonthlyCentsPerSeat, Agents: 1, SubStatus: "active",
		PeriodStartMs: now.UnixMilli(), PeriodEndMs: end.UnixMilli(),
	}, now); err != nil {
		t.Fatalf("mint pay sub: %v", err)
	}
	res, err := s.RevokeUnlimitedSubscriptionPayment(ctx, "evt_sf_ref", "charge.refunded", "pi_sf_pay", UnlimitedRevokeReasonStripeRefund, now.Add(2*time.Minute))
	if err != nil || !res.Handled {
		t.Fatalf("RevokeUnlimitedSubscriptionPayment aborted by telemetry failure: res=%+v err=%v", res, err)
	}
	ok(t, s.db.QueryRowContext(ctx, `SELECT status FROM unlimited_subscriptions WHERE stripe_subscription_id='sub_sf_pay'`).Scan(&status))
	if status != "canceled" {
		t.Fatalf("refunded sub status = %q, want canceled", status)
	}
	if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_subscription_events`); got != 0 {
		t.Fatalf("expected 0 event rows when trigger aborts inserts, got %d", got)
	}
}

func TestUnlimitedCancelReactivateRecancelOutOfOrder(t *testing.T) {
	ctx := context.Background()
	s := openTestBillingStore(t)
	t0 := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(10 * time.Minute) // first cancel
	t2 := t0.Add(20 * time.Minute) // reactivate
	t3 := t0.Add(30 * time.Minute) // re-cancel

	const sub, acct = "sub_ooo_1", "acct_ooo_1"
	ok(t, s.UpsertUnlimitedSubscription(ctx, UnlimitedSubscriptionWrite{
		AccountID: acct, StripeSubscriptionID: sub, StripeCustomerID: "cus_ooo_1",
		Mode: "monthly", Agents: 1, Status: "active",
	}, t0))

	// Order A: cancel(t1) -> reactivate(t2) -> recancel(t3) -> stale cancel(t1) -> non-transition sync(0)
	ok(t, s.SetUnlimitedSubscriptionStatusAt(ctx, sub, "active", true, 0, 0, 0, 1, 0, t1.UnixMilli(), t1))
	if got := uQ(t, s, `SELECT cancel_requested_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, sub); got != t1.UnixMilli() {
		t.Fatalf("after t1: got %d, want %d", got, t1.UnixMilli())
	}
	ok(t, s.SetUnlimitedSubscriptionStatusAt(ctx, sub, "active", false, 0, 0, 0, 1, 0, t2.UnixMilli(), t2))
	if got := uQ(t, s, `SELECT cancel_requested_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, sub); got != 0 {
		t.Fatalf("after reactivate t2: got %d, want 0", got)
	}
	ok(t, s.SetUnlimitedSubscriptionStatusAt(ctx, sub, "active", true, 0, 0, 0, 1, 0, t3.UnixMilli(), t3))
	ok(t, s.SetUnlimitedSubscriptionStatusAt(ctx, sub, "active", true, 0, 0, 0, 1, 0, t1.UnixMilli(), t3.Add(time.Minute)))
	if got := uQ(t, s, `SELECT cancel_requested_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, sub); got != t3.UnixMilli() {
		t.Fatalf("stale t1 overwrote t3: got %d, want %d", got, t3.UnixMilli())
	}
	// Non-transition sync (eventTimeMs=0) must preserve t3.
	ok(t, s.SetUnlimitedSubscriptionStatusAt(ctx, sub, "active", true, 0, 0, 0, 2, 0, 0, t3.Add(2*time.Minute)))
	if got := uQ(t, s, `SELECT cancel_requested_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, sub); got != t3.UnixMilli() {
		t.Fatalf("non-transition sync overwrote t3: got %d, want %d", got, t3.UnixMilli())
	}
	// Transition to canceled with cancel_at_period_end=true at a later time must preserve t3 (not overwrite with deletion time).
	ok(t, s.SetUnlimitedSubscriptionStatusAt(ctx, sub, "canceled", true, 0, 0, 0, 1, t3.Add(10*time.Minute).UnixMilli(), t3.Add(10*time.Minute).UnixMilli(), t3.Add(10*time.Minute)))
	if got := uQ(t, s, `SELECT cancel_requested_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, sub); got != t3.UnixMilli() {
		t.Fatalf("canceled row with cancel_at_period_end=true overwrote cancel_requested_at_ms: got %d, want %d", got, t3.UnixMilli())
	}

	// Non-transition sync (eventTimeMs=0) on a row with cancel_requested_at_ms=0 must leave it 0 (never pin wall-clock now).
	const sub3, acct3 = "sub_ooo_3", "acct_ooo_3"
	ok(t, s.UpsertUnlimitedSubscription(ctx, UnlimitedSubscriptionWrite{
		AccountID: acct3, StripeSubscriptionID: sub3, StripeCustomerID: "cus_ooo_3",
		Mode: "monthly", Agents: 1, Status: "active", CancelAtPeriodEnd: true, EventTimeMs: 0,
	}, t3))
	if got := uQ(t, s, `SELECT cancel_requested_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, sub3); got != 0 {
		t.Fatalf("non-transition upsert pinned wall-clock cancel_requested_at_ms: got %d, want 0", got)
	}
	ok(t, s.SetUnlimitedSubscriptionStatusAt(ctx, sub3, "active", true, 0, 0, 0, 1, 0, 0, t3.Add(time.Minute)))
	if got := uQ(t, s, `SELECT cancel_requested_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, sub3); got != 0 {
		t.Fatalf("non-transition status update pinned wall-clock cancel_requested_at_ms: got %d, want 0", got)
	}
	// Delayed explicit event with eventTimeMs=t1 (< t3) can now converge cleanly.
	ok(t, s.SetUnlimitedSubscriptionStatusAt(ctx, sub3, "active", true, 0, 0, 0, 1, 0, t1.UnixMilli(), t3.Add(2*time.Minute)))
	if got := uQ(t, s, `SELECT cancel_requested_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, sub3); got != t1.UnixMilli() {
		t.Fatalf("delayed explicit event failed to set cancel_requested_at_ms: got %d, want %d", got, t1.UnixMilli())
	}

	// Order B: stale cancel(t1) arrives first, then recancel(t3) arrives later -> converges to t3.
	const sub2, acct2 = "sub_ooo_2", "acct_ooo_2"
	ok(t, s.UpsertUnlimitedSubscription(ctx, UnlimitedSubscriptionWrite{
		AccountID: acct2, StripeSubscriptionID: sub2, StripeCustomerID: "cus_ooo_2",
		Mode: "monthly", Agents: 1, Status: "active", CancelAtPeriodEnd: true, EventTimeMs: t1.UnixMilli(),
	}, t3))
	ok(t, s.UpsertUnlimitedSubscription(ctx, UnlimitedSubscriptionWrite{
		AccountID: acct2, StripeSubscriptionID: sub2, StripeCustomerID: "cus_ooo_2",
		Mode: "monthly", Agents: 1, Status: "active", CancelAtPeriodEnd: true, EventTimeMs: t3.UnixMilli(),
	}, t3.Add(time.Minute)))
	if got := uQ(t, s, `SELECT cancel_requested_at_ms FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, sub2); got != t3.UnixMilli() {
		t.Fatalf("upsert out-of-order failed to converge to t3: got %d, want %d", got, t3.UnixMilli())
	}
}

func TestUnlimitedTrialCarryoverReset(t *testing.T) {
	newTrial := func(t *testing.T, s *Store, acct, sub, inv, pi, fp string, start time.Time) {
		t.Helper()
		tr := uInv(inv, sub, acct, pi, start)
		tr.AmountCents = UnlimitedTrialFeeCents
		tr.SubStatus = "trialing"
		tr.CheckoutMode = "trial"
		tr.PeriodEndMs = start.Add(UnlimitedTrialDuration).UnixMilli()
		tr.TrialEndMs = tr.PeriodEndMs
		tr.CardFingerprint = fp
		st := uMint(t, s, tr, start)
		if !st.Active || !st.TrialActive {
			t.Fatalf("expected active trial for %s, got %+v", acct, st)
		}
	}

	seedSlowLane := func(t *testing.T, s *Store, acct string, at time.Time, units int64) {
		t.Helper()
		ctx := context.Background()
		bucket := unlimitedHourBucketMs(at.UnixMilli())
		ok(t, e2(s.db.ExecContext(ctx, `INSERT INTO unlimited_usage_hourly (account_id, hour_bucket_ms, fair_use_units) VALUES (?, ?, ?) ON CONFLICT(account_id, hour_bucket_ms) DO UPDATE SET fair_use_units = fair_use_units + excluded.fair_use_units`, acct, bucket, units)))
		ok(t, e2(s.db.ExecContext(ctx, `INSERT INTO unlimited_pace (account_id, next_admit_ms, balance_units, updated_ms, ewma_units, mirror_next_ms, deferred_units) VALUES (?, ?, -300000, ?, 90000, ?, 150000) ON CONFLICT(account_id) DO UPDATE SET next_admit_ms=excluded.next_admit_ms, balance_units=excluded.balance_units, updated_ms=excluded.updated_ms, ewma_units=excluded.ewma_units, mirror_next_ms=excluded.mirror_next_ms, deferred_units=excluded.deferred_units`, acct, at.Add(time.Hour).UnixMilli(), at.UnixMilli(), at.Add(time.Hour).UnixMilli())))
	}

	setupStore := func(t *testing.T) (*Store, context.Context, time.Time) {
		t.Helper()
		s, ctx, now := uSetup(t)
		c := s.unlimitedPlanConfig()
		c.RevocationEnabled, c.TrialEnabled, c.AnnualEnabled = true, true, true
		c.DailyResetMode = UnlimitedDailyResetRolling
		c.FairUseUnitsPerPeriod = 0
		c.FairUseUnitsPerDay = 8_000_000
		c.SlowLaneStartUnitsPerHour = 400_000
		c.SlowLaneFloorUnitsPerHour = 200_000
		c.SlowLaneDecayStepUnits = 2_000_000
		c.SlowLaneBurstUnits = 100_000
		c.SlowLaneInflightPerSeat = 2
		c.SlowLaneCloseDebitCapS = 120
		s.SetUnlimitedPlanConfig(c)
		return s, ctx, now
	}

	t.Run("trial_to_monthly_clears_24h_and_pace", func(t *testing.T) {
		s, ctx, t0 := setupStore(t)
		acct := "acct_tc_m"
		newTrial(t, s, acct, "sub_tc_m", "inv_tcm_1", "pi_tcm_1", "fp_tcm", t0)
		seedSlowLane(t, s, acct, t0.Add(2*time.Hour), 9_000_000)

		conv := uDy(t0, 1)
		st := uMint(t, s, uInv("inv_tcm_2", "sub_tc_m", acct, "pi_tcm_2", conv), conv)
		if st.FairUseUnits24h != 0 || st.SlowLane {
			t.Fatalf("expected clean 24h & fast lane after monthly conversion, got %+v", st)
		}
		if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_pace WHERE account_id=?`, acct); got != 0 {
			t.Fatalf("expected unlimited_pace cleared, got %d rows", got)
		}
		h, err := s.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID:           acct,
			RequestID:           "req_tcm_fast",
			Model:               s.unlimitedPlanConfig().Model,
			NormalizedModel:     s.unlimitedPlanConfig().Model,
			Funding:             RoutedFundingAuto,
			MaxPromptTokens:     1000,
			MaxOutputTokens:     100,
			PromptRatePerMtok:   100_000,
			CompletionRateMtok:  400_000,
			GlobalMultiplierPPM: 1_000_000,
			Now:                 conv.Add(time.Minute),
		})
		ok(t, err)
		if !h.UnlimitedApplied || h.UnlimitedLane != UnlimitedLaneFast {
			t.Fatalf("expected fast-lane admit, got %+v", h)
		}
	})

	t.Run("trial_to_annual_clears_24h_and_pace", func(t *testing.T) {
		s, _, t0 := setupStore(t)
		acct := "acct_tc_a"
		newTrial(t, s, acct, "sub_tc_a", "inv_tca_1", "pi_tca_1", "fp_tca", t0)
		seedSlowLane(t, s, acct, t0.Add(3*time.Hour), 9_500_000)

		conv := uDy(t0, 1)
		st := uMint(t, s, uYInv("inv_tca_2", "sub_tc_a", acct, "pi_tca_2", conv), conv)
		if st.FairUseUnits24h != 0 || st.SlowLane {
			t.Fatalf("expected clean 24h & fast lane after annual conversion, got %+v", st)
		}
		if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_pace WHERE account_id=?`, acct); got != 0 {
			t.Fatalf("expected unlimited_pace cleared, got %d rows", got)
		}
	})

	t.Run("early_trial_conversion_clears_carryover", func(t *testing.T) {
		s, _, t0 := setupStore(t)
		acct := "acct_tc_early"
		newTrial(t, s, acct, "sub_tc_e", "inv_tce_1", "pi_tce_1", "fp_tce", t0)
		seedSlowLane(t, s, acct, t0.Add(time.Hour), 8_500_000)

		conv := t0.Add(6 * time.Hour)
		st := uMint(t, s, uInv("inv_tce_2", "sub_tc_e", acct, "pi_tce_2", conv), conv)
		if st.FairUseUnits24h != 0 || st.SlowLane {
			t.Fatalf("expected clean 24h & fast lane on early conversion, got %+v", st)
		}
		if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_pace WHERE account_id=?`, acct); got != 0 {
			t.Fatalf("expected unlimited_pace cleared on early conversion, got %d rows", got)
		}
	})

	t.Run("balance_funded_after_trial_clears_carryover", func(t *testing.T) {
		s, ctx, t0 := setupStore(t)
		acct := "acct_tc_bal"
		newTrial(t, s, acct, "sub_tc_b", "inv_tcb_1", "pi_tcb_1", "fp_tcb", t0)
		seedSlowLane(t, s, acct, t0.Add(22*time.Hour), 9_000_000)

		end := uDy(t0, 1).Add(time.Minute)
		ok(t, uSet(s, "sub_tc_b", "canceled", false, 1, end))
		ok(t, uDep(s, "ev_tcb_dep", "pi_tcb_dep", acct, "cus_"+acct, UnlimitedPriceCredits, end))
		st, err := s.SubscribeUnlimitedAgents(ctx, acct, 1, "bal_tcb_1", end.Add(time.Minute))
		ok(t, err)
		if st.FairUseUnits24h != 0 || st.SlowLane {
			t.Fatalf("expected clean 24h & fast lane on balance subscribe after trial, got %+v", st)
		}
		if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_pace WHERE account_id=?`, acct); got != 0 {
			t.Fatalf("expected unlimited_pace cleared, got %d rows", got)
		}
	})

	t.Run("paid_renewal_does_not_reset", func(t *testing.T) {
		s, _, t0 := setupStore(t)
		acct := "acct_tc_ren"
		newTrial(t, s, acct, "sub_tc_r", "inv_tcr_1", "pi_tcr_1", "fp_tcr", t0)
		m1 := uDy(t0, 1)
		uMint(t, s, uInv("inv_tcr_2", "sub_tc_r", acct, "pi_tcr_2", m1), m1)
		m2 := uDy(m1, 30)
		seedSlowLane(t, s, acct, m2.Add(-time.Hour), 9_000_000)

		st := uMint(t, s, uInv("inv_tcr_3", "sub_tc_r", acct, "pi_tcr_3", m2), m2)
		if st.FairUseUnits24h != 9_000_000 || !st.SlowLane {
			t.Fatalf("renewal must not clear 24h usage or pace, got %+v", st)
		}
		if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_pace WHERE account_id=?`, acct); got != 1 {
			t.Fatalf("expected unlimited_pace kept on renewal, got %d rows", got)
		}
	})

	t.Run("seat_upgrade_does_not_reset", func(t *testing.T) {
		s, ctx, t0 := setupStore(t)
		acct := "acct_tc_seat"
		newTrial(t, s, acct, "sub_tc_s", "inv_tcs_1", "pi_tcs_1", "fp_tcs", t0)
		m1 := uDy(t0, 1)
		uMint(t, s, uInv("inv_tcs_2", "sub_tc_s", acct, "pi_tcs_2", m1), m1)
		seedSlowLane(t, s, acct, m1.Add(time.Hour), 9_000_000)
		ok(t, e2(s.db.ExecContext(ctx, `INSERT INTO unlimited_usage (account_id, period_start_ms, requests, prompt_tokens, cached_prompt_tokens, completion_tokens, fair_use_units) VALUES (?, ?, 1, 1000, 0, 9000000, 9000000)`, acct, m1.UnixMilli())))

		seatInv := UnlimitedInvoiceInput{
			InvoiceID: "inv_tcs_seat", SubscriptionID: "sub_tc_s", AccountID: acct,
			CustomerID: "cus_" + acct, PaymentIntentID: "pi_tcs_seat",
			AmountCents: UnlimitedMonthlyCentsPerSeat, Agents: 2, BillingReason: "subscription_update",
		}
		st, err := s.MintUnlimitedSeatInvoice(ctx, seatInv, m1.Add(2*time.Hour))
		ok(t, err)
		if st.FairUseUnits24h != 9_000_000 {
			t.Fatalf("seat upgrade must not clear 24h usage, got %+v", st)
		}
		if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_pace WHERE account_id=?`, acct); got != 1 {
			t.Fatalf("expected unlimited_pace kept on seat upgrade, got %d rows", got)
		}
	})

	t.Run("replayed_invoice_does_not_reset_paid_usage", func(t *testing.T) {
		s, ctx, t0 := setupStore(t)
		acct := "acct_tc_rep"
		newTrial(t, s, acct, "sub_tc_rep", "inv_tcrep_1", "pi_tcrep_1", "fp_tcrep", t0)
		conv := uDy(t0, 1)
		mInv := uInv("inv_tcrep_2", "sub_tc_rep", acct, "pi_tcrep_2", conv)
		uMint(t, s, mInv, conv)
		seedSlowLane(t, s, acct, conv.Add(2*time.Hour), 8_500_000)
		ok(t, e2(s.db.ExecContext(ctx, `INSERT INTO unlimited_usage (account_id, period_start_ms, requests, prompt_tokens, cached_prompt_tokens, completion_tokens, fair_use_units) VALUES (?, ?, 1, 1000, 0, 8500000, 8500000)`, acct, conv.UnixMilli())))

		st := uMint(t, s, mInv, conv.Add(3*time.Hour))
		if st.FairUseUnits24h != 8_500_000 || !st.SlowLane {
			t.Fatalf("invoice replay must not clear paid usage or pace, got %+v", st)
		}
		if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_pace WHERE account_id=?`, acct); got != 1 {
			t.Fatalf("expected unlimited_pace kept on replay, got %d rows", got)
		}
	})

	t.Run("nongrant_invoice_does_not_reset", func(t *testing.T) {
		s, _, t0 := setupStore(t)
		acct := "acct_tc_ng"
		newTrial(t, s, acct, "sub_tc_ng", "inv_tcng_1", "pi_tcng_1", "fp_tcng", t0)
		seedSlowLane(t, s, acct, t0.Add(time.Hour), 9_000_000)

		conv := uDy(t0, 1)
		ng := uInv("inv_tcng_2", "sub_tc_ng", acct, "pi_tcng_2", conv)
		ng.SubStatus = "canceled"
		uMint(t, s, ng, conv)
		if got := uQ(t, s, `SELECT COALESCE(SUM(fair_use_units),0) FROM unlimited_usage_hourly WHERE account_id=?`, acct); got != 9_000_000 {
			t.Fatalf("no-grant invoice must not clear hourly usage, got %d", got)
		}
		if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_pace WHERE account_id=?`, acct); got != 1 {
			t.Fatalf("no-grant invoice must not clear unlimited_pace, got %d rows", got)
		}
	})

	t.Run("revoked_trial_does_not_reset", func(t *testing.T) {
		s, ctx, t0 := setupStore(t)
		acct := "acct_tc_rev"
		newTrial(t, s, acct, "sub_tc_rev", "inv_tcrev_1", "pi_tcrev_1", "fp_tcrev", t0)
		seedSlowLane(t, s, acct, t0.Add(time.Hour), 9_000_000)
		uRev(t, s, "ev_tcrev_ref", "pi_tcrev_1", t0.Add(2*time.Hour))

		at := t0.Add(3 * time.Hour)
		ok(t, uDep(s, "ev_tcrev_dep", "pi_tcrev_dep", acct, "cus_"+acct, UnlimitedPriceCredits, at))
		st, err := s.SubscribeUnlimitedAgents(ctx, acct, 1, "bal_tcrev_1", at)
		ok(t, err)
		if st.FairUseUnits24h != 9_000_000 || !st.SlowLane {
			t.Fatalf("revoked trial must not trigger reset, got %+v", st)
		}
		if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_pace WHERE account_id=?`, acct); got != 1 {
			t.Fatalf("expected unlimited_pace kept after revoked trial, got %d rows", got)
		}
	})

	admitCovered := func(t *testing.T, s *Store, acct, reqID string, at time.Time) (RoutedHold, error) {
		t.Helper()
		return s.AdmitRoutedHold(context.Background(), RoutedHoldAdmission{
			AccountID:           acct,
			RequestID:           reqID,
			Model:               s.unlimitedPlanConfig().Model,
			NormalizedModel:     s.unlimitedPlanConfig().Model,
			Funding:             RoutedFundingAuto,
			MaxPromptTokens:     1000,
			MaxOutputTokens:     100,
			PromptRatePerMtok:   100_000,
			CompletionRateMtok:  400_000,
			GlobalMultiplierPPM: 1_000_000,
			Now:                 at,
		})
	}

	t.Run("early_webhook_under_1h_keeps_trial_slow_then_resets_at_period_start", func(t *testing.T) {
		s, ctx, t0 := setupStore(t)
		acct := "acct_tc_ew1"
		newTrial(t, s, acct, "sub_tc_ew1", "inv_tcew1_1", "pi_tcew1_1", "fp_tcew1", t0)
		paidStart := uDy(t0, 1)
		seedSlowLane(t, s, acct, paidStart.Add(-35*time.Minute), 9_000_000)

		mintAt := paidStart.Add(-30 * time.Minute)
		stEarly := uMint(t, s, uInv("inv_tcew1_2", "sub_tc_ew1", acct, "pi_tcew1_2", paidStart), mintAt)
		if stEarly.FairUseUnits24h != 9_000_000 || !stEarly.SlowLane {
			t.Fatalf("early webhook <1h must not reset active trial, got %+v", stEarly)
		}
		if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_pace WHERE account_id=?`, acct); got != 1 {
			t.Fatalf("early webhook <1h must keep trial pace row, got %d", got)
		}
		// Active trial request during remaining window stays paced.
		_, err := admitCovered(t, s, acct, "req_tcew1_trial_paced", paidStart.Add(-29*time.Minute))
		var paceErr *UnlimitedPaceError
		if !errors.As(err, &paceErr) {
			t.Fatalf("expected active trial to stay slow-lane paced after early webhook, got err=%v", err)
		}
		// Once paidStart arrives, read-only status reflects clean fast lane before first admit.
		stPaid, err := s.GetUnlimitedStatus(ctx, acct, paidStart.Add(time.Second))
		ok(t, err)
		if stPaid.Lane != UnlimitedLaneFast || stPaid.FairUseUnits24h != 0 || stPaid.SlowLane || stPaid.DailyResetUTC != "" {
			t.Fatalf("expected read-only status to show clean fast lane at paidStart, got %+v", stPaid)
		}
		// First covered paid admit clears trial carryover and enters fast lane.
		h1, err := admitCovered(t, s, acct, "req_tcew1_paid1", paidStart.Add(2*time.Second))
		ok(t, err)
		if !h1.UnlimitedApplied || h1.UnlimitedLane != UnlimitedLaneFast {
			t.Fatalf("expected fast-lane paid admit, got %+v", h1)
		}
		if got := uQ(t, s, `SELECT COALESCE(SUM(fair_use_units),0) FROM unlimited_usage_hourly WHERE account_id=?`, acct); got != 0 {
			t.Fatalf("expected trial hourly usage cleared on first paid admit, got %d", got)
		}
		if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_pace WHERE account_id=?`, acct); got != 0 {
			t.Fatalf("expected trial pace cleared on first paid admit, got %d", got)
		}
		// Closing first paid request preserves paid usage against subsequent status/admit.
		_, err = s.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID:           h1.HoldID,
			PromptTokens:     1000,
			CompletionTokens: 5000,
			Now:              paidStart.Add(3 * time.Second),
		})
		ok(t, err)
		stAfter, err := s.GetUnlimitedStatus(ctx, acct, paidStart.Add(4*time.Second))
		ok(t, err)
		if stAfter.Requests != 1 || stAfter.FairUseUnits24h == 0 {
			t.Fatalf("expected paid usage preserved after close, got %+v", stAfter)
		}
	})

	t.Run("early_webhook_over_1h_keeps_trial_slow_then_resets_at_period_start", func(t *testing.T) {
		s, ctx, t0 := setupStore(t)
		acct := "acct_tc_ew2"
		newTrial(t, s, acct, "sub_tc_ew2", "inv_tcew2_1", "pi_tcew2_1", "fp_tcew2", t0)
		paidStart := uDy(t0, 1)
		seedSlowLane(t, s, acct, paidStart.Add(-65*time.Minute), 9_000_000)

		mintAt := paidStart.Add(-2 * time.Hour)
		stEarly := uMint(t, s, uInv("inv_tcew2_2", "sub_tc_ew2", acct, "pi_tcew2_2", paidStart), mintAt)
		if stEarly.FairUseUnits24h != 9_000_000 || !stEarly.SlowLane {
			t.Fatalf("early webhook >1h must not reset active trial, got %+v", stEarly)
		}
		_, err := admitCovered(t, s, acct, "req_tcew2_trial_paced", paidStart.Add(-time.Hour))
		var paceErr *UnlimitedPaceError
		if !errors.As(err, &paceErr) {
			t.Fatalf("expected active trial to stay slow-lane paced after >1h early webhook, got err=%v", err)
		}
		stPaid, err := s.GetUnlimitedStatus(ctx, acct, paidStart.Add(time.Second))
		ok(t, err)
		if stPaid.Lane != UnlimitedLaneFast || stPaid.FairUseUnits24h != 0 || stPaid.SlowLane {
			t.Fatalf("expected clean fast lane at paidStart after >1h early webhook, got %+v", stPaid)
		}
		h1, err := admitCovered(t, s, acct, "req_tcew2_paid1", paidStart.Add(2*time.Second))
		ok(t, err)
		if !h1.UnlimitedApplied || h1.UnlimitedLane != UnlimitedLaneFast {
			t.Fatalf("expected fast-lane paid admit after >1h early webhook, got %+v", h1)
		}
		if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_pace WHERE account_id=?`, acct); got != 0 {
			t.Fatalf("expected trial pace cleared on first paid admit, got %d", got)
		}
	})

	t.Run("early_webhook_idle_day1_clears_leftover_pace_on_day3", func(t *testing.T) {
		s, _, t0 := setupStore(t)
		acct := "acct_tc_ew3"
		newTrial(t, s, acct, "sub_tc_ew3", "inv_tcew3_1", "pi_tcew3_1", "fp_tcew3", t0)
		seedSlowLane(t, s, acct, t0.Add(time.Hour), 9_000_000)

		paidStart := uDy(t0, 1)
		uMint(t, s, uInv("inv_tcew3_2", "sub_tc_ew3", acct, "pi_tcew3_2", paidStart), paidStart.Add(-2*time.Hour))
		// Idle past 25h window; heavy pace debt remains in DB until first paid admit.
		if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_pace WHERE account_id=?`, acct); got != 1 {
			t.Fatalf("expected leftover pace row before first paid admit, got %d", got)
		}
		h1, err := admitCovered(t, s, acct, "req_tcew3_day3", paidStart.Add(48*time.Hour))
		ok(t, err)
		if !h1.UnlimitedApplied || h1.UnlimitedLane != UnlimitedLaneFast {
			t.Fatalf("expected fast-lane admit on day 3, got %+v", h1)
		}
		if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_pace WHERE account_id=?`, acct); got != 0 {
			t.Fatalf("expected leftover pace row cleared on first paid admit at day 3, got %d", got)
		}
	})

	t.Run("inflight_and_reaped_trial_hold_closing_after_conversion_does_not_pollute_paid_bucket_or_2seat_pace", func(t *testing.T) {
		s, ctx, t0 := setupStore(t)
		acct := "acct_tc_inf"
		newTrial(t, s, acct, "sub_tc_inf", "inv_tcinf_1", "pi_tcinf_1", "fp_tcinf", t0)

		// Admit a trial hold BEFORE any early webhook; close it BEFORE paidStart (must still record hourly/pace).
		hPre, err := admitCovered(t, s, acct, "req_tcinf_pre", t0.Add(22*time.Hour))
		ok(t, err)
		// Admit two more trial holds that will close AFTER 2-seat paid conversion.
		hInflight, err := admitCovered(t, s, acct, "req_tcinf_inflight", t0.Add(23*time.Hour))
		ok(t, err)
		hReaped, err := admitCovered(t, s, acct, "req_tcinf_reaped", t0.Add(23*time.Hour+30*time.Minute))
		ok(t, err)

		paidStart := uDy(t0, 1)
		// Early webhook arrives at paidStart - 90m.
		paidInv := uInv("inv_tcinf_2", "sub_tc_inf", acct, "pi_tcinf_2", paidStart)
		paidInv.Agents = 2
		paidInv.AmountCents = 2 * UnlimitedMonthlyCentsPerSeat
		uMint(t, s, paidInv, paidStart.Add(-90*time.Minute))

		// Closing hPre still before paidStart must still populate unlimited_usage_hourly.
		_, err = s.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID:           hPre.HoldID,
			PromptTokens:     1000,
			CompletionTokens: 50_000,
			Now:              paidStart.Add(-30 * time.Minute),
		})
		ok(t, err)
		if got := uQ(t, s, `SELECT COALESCE(SUM(fair_use_units),0) FROM unlimited_usage_hourly WHERE account_id=?`, acct); got == 0 {
			t.Fatalf("expected trial hold closing before paidStart to record hourly usage")
		}

		// Clear carryover via first paid admit at paidStart + 1m (simulating active paid Day 1).
		hPaid, err := admitCovered(t, s, acct, "req_tcinf_paid", paidStart.Add(time.Minute))
		ok(t, err)
		if !hPaid.UnlimitedApplied || hPaid.UnlimitedLane != UnlimitedLaneFast {
			t.Fatalf("expected fast-lane 2-seat paid admit, got %+v", hPaid)
		}

		// Now close the in-flight trial hold and stale-reaped trial hold AFTER paidStart.
		_, err = s.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID:           hInflight.HoldID,
			PromptTokens:     1000,
			CompletionTokens: 500_000,
			Now:              paidStart.Add(2 * time.Minute),
		})
		ok(t, err)
		_, err = s.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID:       hReaped.HoldID,
			UseBound:     true,
			SettleReason: "stale_reaped",
			Now:          paidStart.Add(3 * time.Minute),
		})
		ok(t, err)

		// Trial period unlimited_usage retains all 3 trial closes.
		if got := uQ(t, s, `SELECT requests FROM unlimited_usage WHERE account_id=? AND period_start_ms=?`, acct, t0.UnixMilli()); got != 3 {
			t.Fatalf("expected trial unlimited_usage to retain 3 requests, got %d", got)
		}
		// Hourly rolling buckets and unlimited_pace remain completely clean.
		if got := uQ(t, s, `SELECT COALESCE(SUM(fair_use_units),0) FROM unlimited_usage_hourly WHERE account_id=?`, acct); got != 0 {
			t.Fatalf("post-conversion trial closes must not pollute unlimited_usage_hourly, got %d", got)
		}
		if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_pace WHERE account_id=?`, acct); got != 0 {
			t.Fatalf("post-conversion trial closes must not recreate unlimited_pace, got %d", got)
		}
		hNext, err := admitCovered(t, s, acct, "req_tcinf_next", paidStart.Add(4*time.Minute))
		ok(t, err)
		if !hNext.UnlimitedApplied || hNext.UnlimitedLane != UnlimitedLaneFast {
			t.Fatalf("expected subsequent paid admit in fast lane, got %+v", hNext)
		}
	})

	t.Run("large_inflight_trial_hold_above_daily_limit_after_1seat_conversion", func(t *testing.T) {
		s, ctx, t0 := setupStore(t)
		// Production Gateway/model max_output_tokens (e.g. <= 128k, 2 trial slots,
		// 1 trial per card/customer) bounds any single pre-conversion hold. Lower the
		// subtest-local daily allowance to 200k so a realistic 250k-token hold exceeds
		// it and verifies Day 1 of the 1-seat paid period stays clean.
		c := s.unlimitedPlanConfig()
		c.FairUseUnitsPerDay = 200_000
		c.SlowLaneStartUnitsPerHour = 100_000
		c.SlowLaneFloorUnitsPerHour = 50_000
		c.SlowLaneDecayStepUnits = 100_000
		s.SetUnlimitedPlanConfig(c)

		acct := "acct_tc_large1s"
		newTrial(t, s, acct, "sub_tc_l1s", "inv_tcl1s_1", "pi_tcl1s_1", "fp_tcl1s", t0)

		hInflight, err := s.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID:           acct,
			RequestID:           "req_tcl1s_inflight",
			Model:               c.Model,
			NormalizedModel:     c.Model,
			Funding:             RoutedFundingAuto,
			MaxPromptTokens:     1000,
			MaxOutputTokens:     250_000,
			PromptRatePerMtok:   100_000,
			CompletionRateMtok:  400_000,
			GlobalMultiplierPPM: 1_000_000,
			Now:                 t0.Add(23 * time.Hour),
		})
		ok(t, err)

		paidStart := uDy(t0, 1)
		uMint(t, s, uInv("inv_tcl1s_2", "sub_tc_l1s", acct, "pi_tcl1s_2", paidStart), paidStart)

		// Close the in-flight trial hold after paidStart with usage exceeding the subtest's 200k daily limit.
		_, err = s.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID:           hInflight.HoldID,
			PromptTokens:     1000,
			CompletionTokens: 250_000,
			Now:              paidStart.Add(2 * time.Minute),
		})
		ok(t, err)

		if got := uQ(t, s, `SELECT requests FROM unlimited_usage WHERE account_id=? AND period_start_ms=?`, acct, t0.UnixMilli()); got != 1 {
			t.Fatalf("expected trial unlimited_usage requests=1, got %d", got)
		}
		if got := uQ(t, s, `SELECT fair_use_units FROM unlimited_usage WHERE account_id=? AND period_start_ms=?`, acct, t0.UnixMilli()); got < 250_000 {
			t.Fatalf("expected trial unlimited_usage fair_use_units>=250000, got %d", got)
		}
		if got := uQ(t, s, `SELECT COALESCE(SUM(fair_use_units),0) FROM unlimited_usage_hourly WHERE account_id=?`, acct); got != 0 {
			t.Fatalf("expected unlimited_usage_hourly=0 after post-conversion large trial close, got %d", got)
		}
		if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_pace WHERE account_id=?`, acct); got != 0 {
			t.Fatalf("expected unlimited_pace=0 after post-conversion large trial close, got %d", got)
		}
		st, err := s.GetUnlimitedStatus(ctx, acct, paidStart.Add(3*time.Minute))
		ok(t, err)
		if st.Agents != 1 || st.Lane != UnlimitedLaneFast || st.SlowLane || st.FairUseUnits24h != 0 {
			t.Fatalf("expected 1-seat paid period in clean fast lane, got %+v", st)
		}
		hPaid, err := admitCovered(t, s, acct, "req_tcl1s_paid", paidStart.Add(3*time.Minute))
		ok(t, err)
		if !hPaid.UnlimitedApplied || hPaid.UnlimitedLane != UnlimitedLaneFast {
			t.Fatalf("expected fast-lane 1-seat paid admit, got %+v", hPaid)
		}
	})

	t.Run("pre_trial_revoked_future_slice_does_not_block_reset", func(t *testing.T) {
		s, ctx, t0 := setupStore(t)
		acct := "acct_tc_pre"
		// Insert an earlier revoked future-dated paid slice (id < trialChargeID, period_start_ms > trialStartMs).
		res, err := s.db.ExecContext(ctx, `
INSERT INTO plan_fee_charges (account_id, tier, event_type, model, price_credits, agents, period_start_ms, period_end_ms, idempotency_key, created_at_utc, funding)
VALUES (?, 'unlimited', 'subscribe', ?, ?, 1, ?, ?, 'stripe:pre_slice:0', ?, 'stripe_subscription')`,
			acct, s.unlimitedPlanConfig().Model, UnlimitedPriceCredits, t0.Add(10*24*time.Hour).UnixMilli(), t0.Add(40*24*time.Hour).UnixMilli(), t0.Add(-24*time.Hour).Format(time.RFC3339Nano))
		ok(t, err)
		preID, err := res.LastInsertId()
		ok(t, err)
		ok(t, e2(s.db.ExecContext(ctx, `
INSERT INTO plan_fee_revocations (charge_id, account_id, reason, restore_credits, actor, idempotency_key, created_at_utc)
VALUES (?, ?, 'stripe_refund', 0, 'stripe_webhook', 'rev_pre_slice', ?)`,
			preID, acct, t0.Add(-12*time.Hour).Format(time.RFC3339Nano))))

		newTrial(t, s, acct, "sub_tc_pre", "inv_tcpre_1", "pi_tcpre_1", "fp_tcpre", t0)
		seedSlowLane(t, s, acct, t0.Add(time.Hour), 9_000_000)

		conv := uDy(t0, 1)
		st := uMint(t, s, uInv("inv_tcpre_2", "sub_tc_pre", acct, "pi_tcpre_2", conv), conv)
		if st.FairUseUnits24h != 0 || st.SlowLane {
			t.Fatalf("pre-trial revoked future slice must not block reset, got %+v", st)
		}
		if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_pace WHERE account_id=?`, acct); got != 0 {
			t.Fatalf("expected unlimited_pace cleared, got %d", got)
		}
	})

	t.Run("revoked_first_paid_period_blocks_second_reset", func(t *testing.T) {
		s, ctx, t0 := setupStore(t)
		acct := "acct_tc_revp1"
		newTrial(t, s, acct, "sub_tc_rp1", "inv_tcrp1_1", "pi_tcrp1_1", "fp_tcrp1", t0)
		m1 := uDy(t0, 1)
		uMint(t, s, uInv("inv_tcrp1_2", "sub_tc_rp1", acct, "pi_tcrp1_2", m1), m1)
		seedSlowLane(t, s, acct, m1.Add(time.Hour), 9_000_000)

		uRev(t, s, "ev_tcrp1_ref", "pi_tcrp1_2", m1.Add(2*time.Hour))
		at := m1.Add(3 * time.Hour)
		ok(t, uDep(s, "ev_tcrp1_dep", "pi_tcrp1_dep", acct, "cus_"+acct, UnlimitedPriceCredits, at))
		st, err := s.SubscribeUnlimitedAgents(ctx, acct, 1, "bal_tcrp1_2", at)
		ok(t, err)
		if st.FairUseUnits24h != 9_000_000 || !st.SlowLane {
			t.Fatalf("second paid period after revoked first paid period must not reset, got %+v", st)
		}
		if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_pace WHERE account_id=?`, acct); got != 1 {
			t.Fatalf("expected unlimited_pace kept, got %d", got)
		}
	})

	t.Run("legacy_invoice_kind_empty_trial_matches_and_excludes_seat", func(t *testing.T) {
		s, ctx, t0 := setupStore(t)
		acctMatch := "acct_tc_leg_ok"
		newTrial(t, s, acctMatch, "sub_tc_lo", "inv_tclo_1", "pi_tclo_1", "fp_tclo", t0)
		ok(t, e2(s.db.ExecContext(ctx, `UPDATE unlimited_subscription_invoices SET invoice_kind = '' WHERE stripe_invoice_id = 'inv_tclo_1'`)))
		seedSlowLane(t, s, acctMatch, t0.Add(time.Hour), 9_000_000)

		conv := uDy(t0, 1)
		st := uMint(t, s, uInv("inv_tclo_2", "sub_tc_lo", acctMatch, "pi_tclo_2", conv), conv)
		if st.FairUseUnits24h != 0 || st.SlowLane {
			t.Fatalf("legacy invoice_kind='' trial should match and reset, got %+v", st)
		}

		// Legacy invoice_kind='' with amount_cents=100 on a :seat: row must NOT match as a trial.
		acctSeat := "acct_tc_leg_seat"
		res, err := s.db.ExecContext(ctx, `
INSERT INTO plan_fee_charges (account_id, tier, event_type, model, price_credits, agents, period_start_ms, period_end_ms, idempotency_key, created_at_utc, funding)
VALUES (?, 'unlimited', 'renew', ?, 1000000, 2, ?, ?, 'stripe:inv_seat_leg:seat:0', ?, 'stripe_subscription')`,
			acctSeat, s.unlimitedPlanConfig().Model, t0.UnixMilli(), uDy(t0, 1).UnixMilli(), t0.Format(time.RFC3339Nano))
		ok(t, err)
		seatID, err := res.LastInsertId()
		ok(t, err)
		ok(t, e2(s.db.ExecContext(ctx, `
INSERT INTO unlimited_subscription_invoices (stripe_invoice_id, stripe_subscription_id, account_id, stripe_customer_id, charge_id, payment_intent_id, amount_cents, invoice_kind, created_at_utc)
VALUES ('inv_seat_leg', 'sub_seat_leg', ?, 'cus_seat_leg', ?, 'pi_seat_leg', ?, '', ?)`,
			acctSeat, seatID, UnlimitedTrialFeeCents, t0.Format(time.RFC3339Nano))))
		seedSlowLane(t, s, acctSeat, t0.Add(time.Hour), 9_000_000)
		ok(t, uDep(s, "ev_seatleg_dep", "pi_seatleg_dep", acctSeat, "cus_"+acctSeat, UnlimitedPriceCredits, conv))
		stSeat, err := s.SubscribeUnlimitedAgents(ctx, acctSeat, 1, "bal_seatleg", conv)
		ok(t, err)
		if stSeat.FairUseUnits24h != 9_000_000 || !stSeat.SlowLane {
			t.Fatalf("legacy :seat: row must not match as trial and reset, got %+v", stSeat)
		}
	})

	t.Run("cross_account_isolation", func(t *testing.T) {
		s, _, t0 := setupStore(t)
		acctA, acctB := "acct_tc_iso_a", "acct_tc_iso_b"
		newTrial(t, s, acctA, "sub_tc_isoa", "inv_tcisoa_1", "pi_tcisoa_1", "fp_tcisoa", t0)
		newTrial(t, s, acctB, "sub_tc_isob", "inv_tcisob_1", "pi_tcisob_1", "fp_tcisob", t0)
		seedSlowLane(t, s, acctA, t0.Add(time.Hour), 9_000_000)
		seedSlowLane(t, s, acctB, t0.Add(time.Hour), 9_000_000)

		conv := uDy(t0, 1)
		stA := uMint(t, s, uInv("inv_tcisoa_2", "sub_tc_isoa", acctA, "pi_tcisoa_2", conv), conv)
		if stA.FairUseUnits24h != 0 || stA.SlowLane {
			t.Fatalf("expected acctA reset, got %+v", stA)
		}
		if got := uQ(t, s, `SELECT COALESCE(SUM(fair_use_units),0) FROM unlimited_usage_hourly WHERE account_id=?`, acctB); got != 9_000_000 {
			t.Fatalf("expected acctB hourly usage untouched, got %d", got)
		}
		if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_pace WHERE account_id=?`, acctB); got != 1 {
			t.Fatalf("expected acctB pace untouched, got %d", got)
		}
	})

	t.Run("query_plan_uses_account_index", func(t *testing.T) {
		s, ctx, t0 := setupStore(t)
		queries := []struct {
			name string
			sql  string
			args []any
		}{
			{
				name: "trial_lookup",
				sql: `EXPLAIN QUERY PLAN
SELECT p.id, p.period_start_ms, p.period_end_ms
  FROM plan_fee_charges p
  JOIN unlimited_subscription_invoices i ON ` + unlimitedTrialInvoiceMatchSQL + `
 WHERE p.account_id = ?
   AND p.tier = 'unlimited'
   AND NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = p.id)
 ORDER BY p.period_end_ms DESC, p.id DESC
 LIMIT 1`,
				args: []any{UnlimitedTrialFeeCents, "acct_eqp"},
			},
			{
				name: "prior_paid",
				sql: `EXPLAIN QUERY PLAN
SELECT EXISTS(
  SELECT 1
    FROM plan_fee_charges p
   WHERE p.account_id = ?
     AND p.tier = 'unlimited'
     AND p.period_start_ms >= ?
     AND (p.id > ? OR NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = p.id))
     AND NOT EXISTS (
       SELECT 1 FROM unlimited_subscription_invoices i
        WHERE ` + unlimitedTrialInvoiceMatchSQL + `
     )
)`,
				args: []any{"acct_eqp", t0.UnixMilli(), 1, UnlimitedTrialFeeCents},
			},
			{
				name: "prior_paid_lazy",
				sql: `EXPLAIN QUERY PLAN
SELECT EXISTS(
  SELECT 1
    FROM plan_fee_charges p
   WHERE p.account_id = ?
     AND p.tier = 'unlimited'
     AND p.id <> ?
     AND p.period_start_ms >= ?
     AND (p.period_start_ms < ? OR (p.period_start_ms = ? AND EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = p.id)))
     AND (p.id > ? OR NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = p.id))
     AND NOT EXISTS (
       SELECT 1 FROM unlimited_subscription_invoices i
        WHERE ` + unlimitedTrialInvoiceMatchSQL + `
     )
)`,
				args: []any{"acct_eqp", 2, t0.UnixMilli(), uDy(t0, 1).UnixMilli(), uDy(t0, 1).UnixMilli(), 1, UnlimitedTrialFeeCents},
			},
			{
				name: "trial_superseded",
				sql: `EXPLAIN QUERY PLAN
SELECT EXISTS(
  SELECT 1
    FROM plan_fee_charges p
   WHERE p.account_id = ?
     AND p.tier = 'unlimited'
     AND p.period_start_ms > ?
     AND p.period_start_ms <= ?
     AND NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = p.id)
     AND NOT EXISTS (
       SELECT 1 FROM unlimited_subscription_invoices i
        WHERE ` + unlimitedTrialInvoiceMatchSQL + `
     )
)`,
				args: []any{"acct_eqp", t0.UnixMilli(), uDy(t0, 1).UnixMilli(), UnlimitedTrialFeeCents},
			},
		}
		for _, tc := range queries {
			rows, err := s.db.QueryContext(ctx, tc.sql, tc.args...)
			ok(t, err)
			var details []string
			for rows.Next() {
				var id, parent, notused int
				var detail string
				ok(t, rows.Scan(&id, &parent, &notused, &detail))
				details = append(details, detail)
				if strings.Contains(detail, "SCAN i") || strings.Contains(detail, "SCAN unlimited_subscription_invoices") {
					t.Fatalf("%s unexpectedly scans unlimited_subscription_invoices: %s", tc.name, detail)
				}
			}
			ok(t, rows.Err())
			ok(t, rows.Close())
			if !strings.Contains(strings.Join(details, " | "), "idx_unlimited_sub_invoices_account") {
				t.Fatalf("%s expected idx_unlimited_sub_invoices_account in plan, got: %v", tc.name, details)
			}
		}
	})

	t.Run("delayed_webhook_preserves_later_hour_buckets", func(t *testing.T) {
		s, ctx, t0 := setupStore(t)
		acct := "acct_tc_del"
		newTrial(t, s, acct, "sub_tc_del", "inv_tcdel_1", "pi_tcdel_1", "fp_tcdel", t0)
		seedSlowLane(t, s, acct, t0.Add(22*time.Hour), 9_000_000)

		conv := uDy(t0, 1) // 12:00 UTC next day
		laterBucket := unlimitedHourBucketMs(conv.Add(time.Hour).UnixMilli())
		ok(t, e2(s.db.ExecContext(ctx, `INSERT INTO unlimited_usage_hourly (account_id, hour_bucket_ms, fair_use_units) VALUES (?, ?, ?)`, acct, laterBucket, 250_000)))

		st := uMint(t, s, uInv("inv_tcdel_2", "sub_tc_del", acct, "pi_tcdel_2", conv), conv.Add(2*time.Hour))
		if st.FairUseUnits24h != 250_000 {
			t.Fatalf("expected only later-hour bucket (250000) preserved, got %+v", st)
		}
		if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_pace WHERE account_id=?`, acct); got != 0 {
			t.Fatalf("expected unlimited_pace cleared, got %d rows", got)
		}
	})

	t.Run("lazy_reset_tx_rollback_on_late_admit_and_admit_refusal", func(t *testing.T) {
		s, ctx, t0 := setupStore(t)
		acct := "acct_tc_rb"
		newTrial(t, s, acct, "sub_tc_rb", "inv_tcrb_1", "pi_tcrb_1", "fp_tcrb", t0)
		paidStart := uDy(t0, 1)
		ok(t, uDep(s, "ev_tcrb_dep", "pi_tcrb_dep", acct, "cus_"+acct, 1_000_000, t0.Add(time.Hour)))
		seedSlowLane(t, s, acct, paidStart.Add(-45*time.Minute), 9_000_000)

		// Early webhook leaves lazy reset pending once paidStart arrives.
		uMint(t, s, uInv("inv_tcrb_2", "sub_tc_rb", acct, "pi_tcrb_2", paidStart), paidStart.Add(-2*time.Hour))

		// LateAdmitRoutedHold refuses covered Unlimited requests inside BEGIN IMMEDIATE,
		// rolling back clearUnlimitedTrialCarryoverTx.
		_, err := s.LateAdmitRoutedHold(ctx, RoutedLateAdmission{
			RoutedHoldAdmission: RoutedHoldAdmission{
				HoldID:              "rh_0123456789abcdef0123456789abcdef",
				AccountID:           acct,
				RequestID:           "req_tc_late_rb",
				Model:               s.unlimitedPlanConfig().Model,
				NormalizedModel:     s.unlimitedPlanConfig().Model,
				Funding:             RoutedFundingAuto,
				MaxPromptTokens:     1000,
				MaxOutputTokens:     100,
				PromptRatePerMtok:   100_000,
				CompletionRateMtok:  400_000,
				GlobalMultiplierPPM: 1_000_000,
				Now:                 paidStart.Add(time.Minute),
			},
			OfflineBoundCredits: 10_000,
			CapCredits:          1_000_000,
			OfflineAdmittedAt:   paidStart.Add(time.Minute),
		})
		if !errors.Is(err, ErrRoutedLateAdmitNotEligible) {
			t.Fatalf("expected ErrRoutedLateAdmitNotEligible, got %v", err)
		}
		if got := uQ(t, s, `SELECT COALESCE(SUM(fair_use_units),0) FROM unlimited_usage_hourly WHERE account_id=?`, acct); got != 9_000_000 {
			t.Fatalf("LateAdmitRoutedHold refusal must roll back hourly delete, got %d", got)
		}
		if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_pace WHERE account_id=?`, acct); got != 1 {
			t.Fatalf("LateAdmitRoutedHold refusal must roll back pace delete, got %d", got)
		}

		// AdmitRoutedHold refusal after admitUnlimitedCheckTx also rolls back the lazy delete.
		ok(t, e2(s.db.ExecContext(ctx, `UPDATE prepaid_stripe_customers SET dispute_frozen = 1 WHERE account_id = ?`, acct)))
		if _, err := admitCovered(t, s, acct, "req_tc_admit_rb", paidStart.Add(2*time.Minute)); err == nil {
			t.Fatalf("expected AdmitRoutedHold refusal when dispute_frozen=1")
		}
		if got := uQ(t, s, `SELECT COALESCE(SUM(fair_use_units),0) FROM unlimited_usage_hourly WHERE account_id=?`, acct); got != 9_000_000 {
			t.Fatalf("AdmitRoutedHold refusal must roll back hourly delete, got %d", got)
		}
		if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_pace WHERE account_id=?`, acct); got != 1 {
			t.Fatalf("AdmitRoutedHold refusal must roll back pace delete, got %d", got)
		}

		// Once unfrozen, AdmitRoutedHold commits the lazy reset atomically with the hold.
		ok(t, e2(s.db.ExecContext(ctx, `UPDATE prepaid_stripe_customers SET dispute_frozen = 0 WHERE account_id = ?`, acct)))
		h, err := admitCovered(t, s, acct, "req_tc_admit_ok", paidStart.Add(3*time.Minute))
		ok(t, err)
		if !h.UnlimitedApplied || h.UnlimitedLane != UnlimitedLaneFast {
			t.Fatalf("expected fast-lane admit after unfreeze, got %+v", h)
		}
		if got := uQ(t, s, `SELECT COALESCE(SUM(fair_use_units),0) FROM unlimited_usage_hourly WHERE account_id=?`, acct); got != 0 {
			t.Fatalf("expected hourly usage cleared on committed admit, got %d", got)
		}
		if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_pace WHERE account_id=?`, acct); got != 0 {
			t.Fatalf("expected unlimited_pace cleared on committed admit, got %d", got)
		}
	})

	t.Run("concurrent_overlapping_paid_admits_before_first_close", func(t *testing.T) {
		s, ctx, t0 := setupStore(t)
		acct := "acct_tc_overlap"
		newTrial(t, s, acct, "sub_tc_ov", "inv_tcov_1", "pi_tcov_1", "fp_tcov", t0)
		paidStart := uDy(t0, 1)
		seedSlowLane(t, s, acct, paidStart.Add(-45*time.Minute), 9_000_000)

		// Early webhook leaves lazy reset pending once paidStart arrives.
		uMint(t, s, uInv("inv_tcov_2", "sub_tc_ov", acct, "pi_tcov_2", paidStart), paidStart.Add(-2*time.Hour))

		// First covered paid admit clears the trial-era pace row (updated_ms < paidStart).
		h1, err := admitCovered(t, s, acct, "req_overlap_1", paidStart.Add(time.Minute))
		ok(t, err)
		if !h1.UnlimitedApplied || h1.UnlimitedLane != UnlimitedLaneFast {
			t.Fatalf("expected first overlapping paid admit in fast lane, got %+v", h1)
		}
		if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_pace WHERE account_id=?`, acct); got != 0 {
			t.Fatalf("expected trial-era pace row cleared, got %d", got)
		}

		// Legacy-clock trial pace row (updated_ms = 0) must also be cleared lazily.
		ok(t, e2(s.db.ExecContext(ctx, `INSERT INTO unlimited_pace (account_id, next_admit_ms, balance_units, updated_ms, ewma_units, mirror_next_ms, deferred_units) VALUES (?, ?, 0, 0, 0, 0, 0)`, acct, paidStart.Add(30*time.Minute).UnixMilli())))
		h2, err := admitCovered(t, s, acct, "req_overlap_2", paidStart.Add(2*time.Minute))
		ok(t, err)
		if !h2.UnlimitedApplied || h2.UnlimitedLane != UnlimitedLaneFast {
			t.Fatalf("expected second overlapping paid admit in fast lane, got %+v", h2)
		}
		if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_pace WHERE account_id=?`, acct); got != 0 {
			t.Fatalf("expected legacy updated_ms=0 pace row cleared, got %d", got)
		}

		// Any pace row updated at or after paidStart must survive a lazy admit while requests == 0.
		ok(t, e2(s.db.ExecContext(ctx, `INSERT INTO unlimited_pace (account_id, next_admit_ms, balance_units, updated_ms, ewma_units, mirror_next_ms, deferred_units) VALUES (?, ?, -1000, ?, 1000, ?, 0)`, acct, paidStart.Add(10*time.Minute).UnixMilli(), paidStart.UnixMilli(), paidStart.Add(10*time.Minute).UnixMilli())))
		h3, err := admitCovered(t, s, acct, "req_overlap_3", paidStart.Add(3*time.Minute))
		ok(t, err)
		if !h3.UnlimitedApplied || h3.UnlimitedLane != UnlimitedLaneFast {
			t.Fatalf("expected third overlapping paid admit in fast lane, got %+v", h3)
		}
		if got := uQ(t, s, `SELECT COUNT(*) FROM unlimited_pace WHERE account_id=?`, acct); got != 1 {
			t.Fatalf("expected post-paidStart pace row preserved during lazy admit, got %d", got)
		}

		// Closing the first two overlapping paid holds preserves both in unlimited_usage and hourly.
		_, err = s.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID:           h1.HoldID,
			PromptTokens:     400,
			CompletionTokens: 50,
			Now:              paidStart.Add(4 * time.Minute),
		})
		ok(t, err)
		_, err = s.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID:           h2.HoldID,
			PromptTokens:     800,
			CompletionTokens: 100,
			Now:              paidStart.Add(5 * time.Minute),
		})
		ok(t, err)
		if got := uQ(t, s, `SELECT requests FROM unlimited_usage WHERE account_id=? AND period_start_ms=?`, acct, paidStart.UnixMilli()); got != 2 {
			t.Fatalf("expected unlimited_usage requests=2 after closing both holds, got %d", got)
		}
		if got := uQ(t, s, `SELECT COALESCE(SUM(fair_use_units),0) FROM unlimited_usage_hourly WHERE account_id=?`, acct); got != 450 {
			t.Fatalf("expected unlimited_usage_hourly=450 preserving both closes (150+300), got %d", got)
		}
	})
}
