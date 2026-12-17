package billing

import (
	"context"
	"errors"
	"testing"
	"time"
)

func uStore(t *testing.T) (*Store, context.Context, time.Time) {
	t.Helper()
	s := openTestBillingStore(t)
	enableUnlimitedSalesForTest(t, s)
	return s, context.Background(), time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
}

func mInv(inv, sub, acct, pi string, agents int, now time.Time) UnlimitedInvoiceInput {
	return UnlimitedInvoiceInput{
		InvoiceID: inv, SubscriptionID: sub, AccountID: acct, CustomerID: "cus_" + acct,
		PaymentIntentID: pi, AmountCents: UnlimitedMonthlyCentsPerSeat * int64(agents), Agents: agents,
		SubStatus: "active", CheckoutMode: "monthly",
		PeriodStartMs: now.UnixMilli(), PeriodEndMs: now.Add(30 * 24 * time.Hour).UnixMilli(),
	}
}

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func mint(t *testing.T, s *Store, in UnlimitedInvoiceInput, now time.Time) UnlimitedStatus {
	t.Helper()
	st, err := s.MintUnlimitedSubscriptionInvoice(context.Background(), in, now)
	ok(t, err)
	return st
}

func revPI(t *testing.T, s *Store, evt, pi string, now time.Time) {
	t.Helper()
	_, err := s.RevokeUnlimitedSubscriptionPayment(context.Background(), evt, "charge.refunded", pi, UnlimitedRevokeReasonStripeRefund, now)
	ok(t, err)
}

func dispPI(t *testing.T, s *Store, evt, dp, pi string, amt int64, now time.Time) {
	t.Helper()
	_, err := s.RecordUnlimitedSubscriptionDispute(context.Background(), evt, dp, pi, amt, now)
	ok(t, err)
}

func qInt64(t *testing.T, s *Store, q string, args ...any) int64 {
	t.Helper()
	var n int64
	ok(t, s.db.QueryRowContext(context.Background(), q, args...).Scan(&n))
	return n
}

func qInvCh(t *testing.T, s *Store, inv string) int64 {
	return qInt64(t, s, `SELECT charge_id FROM unlimited_subscription_invoices WHERE stripe_invoice_id=?`, inv)
}

func qFeeCnt(t *testing.T, s *Store, acct string) int64 {
	return qInt64(t, s, `SELECT COUNT(*) FROM plan_fee_charges WHERE account_id=?`, acct)
}

func TestUnlimitedAnnualSlicesAndTrialWindow(t *testing.T) {
	s, ctx, now := uStore(t)
	cfg := s.unlimitedPlanConfig()
	cfg.AnnualEnabled, cfg.TrialEnabled = true, true
	s.SetUnlimitedPlanConfig(cfg)
	const acct = "a_ann"
	end := now.Add(365 * 24 * time.Hour)
	yr := mInv("in_y1", "sub_y1", acct, "pi_y1", 1, now)
	yr.AmountCents, yr.CheckoutMode, yr.PeriodEndMs = UnlimitedAnnualCentsPerSeat, "annual", end.UnixMilli()
	st := mint(t, s, yr, now)
	if !st.Active || st.Agents != 1 || compatFloorForTest(t, s) != billingCompatContractUnlimitedSubscriptions {
		t.Fatalf("annual %+v", st)
	}
	var n, dur, price, s0, s1, rest int64
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(period_end_ms-period_start_ms),0),COALESCE(SUM(price_credits),0) FROM plan_fee_charges WHERE account_id=? AND funding=?`, acct, UnlimitedFundingStripe).Scan(&n, &dur, &price); err != nil || n != UnlimitedAnnualSlices || dur != end.UnixMilli()-now.UnixMilli() || price != UnlimitedAnnualCentsPerSeat*10_000 {
		t.Fatalf("slices %d %d %d %v", n, dur, price, err)
	}
	a0 := now.Add(31 * 24 * time.Hour)
	revPI(t, s, "evt_yr", "pi_y1", a0)
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(c.idempotency_key='stripe:in_y1:0'),0),COALESCE(SUM(c.idempotency_key='stripe:in_y1:1'),0),COALESCE(SUM(r.restore_credits),0) FROM plan_fee_revocations r JOIN plan_fee_charges c ON c.id=r.charge_id WHERE c.account_id=?`, acct).Scan(&s0, &s1, &rest); err != nil || s0 != 0 || s1 != 1 || rest != 0 || compatFloorForTest(t, s) != billingCompatContractUnlimitedSubscriptions {
		t.Fatalf("slice %d %d %d %v", s0, s1, rest, err)
	}
	yr.InvoiceID, yr.PaymentIntentID, yr.PeriodStartMs, yr.PeriodEndMs = "in_y2", "pi_y2", a0.UnixMilli(), a0.Add(365*24*time.Hour).UnixMilli()
	if st = mint(t, s, yr, a0); st.Active || st.SubscriptionStatus != "canceled" {
		t.Fatalf("y2 %+v", st)
	}
	tr := mInv("in_t1", "sub_t1", "a_tw", "pi_t1", 1, now)
	tr.AmountCents, tr.SubStatus, tr.CheckoutMode = UnlimitedTrialFeeCents, "trialing", "trial"
	tr.PeriodEndMs, tr.TrialEndMs = now.Add(48*time.Hour).UnixMilli(), now.Add(48*time.Hour).UnixMilli()
	if _, err := s.MintUnlimitedSubscriptionInvoice(ctx, tr, now); !errors.Is(err, ErrPlanInvalidInput) {
		t.Fatal(err)
	}
	tr.CardFingerprint = "fp_tw"
	if st = mint(t, s, tr, now); !st.Active || !st.TrialActive || qInt64(t, s, `SELECT period_end_ms-period_start_ms FROM plan_fee_charges WHERE account_id='a_tw'`) != int64(UnlimitedTrialDuration/time.Millisecond) {
		t.Fatalf("trial %+v", st)
	}
	x := tr
	x.InvoiceID, x.SubscriptionID, x.AccountID, x.CustomerID, x.PaymentIntentID = "in_tc", "sub_tc", "a_tw2", "cus_a_tw2", "pi_tc"
	if st = mint(t, s, x, now.Add(30*time.Second)); st.Active || qInvCh(t, s, "in_tc") != 0 || qFeeCnt(t, s, "a_tw2") != 0 {
		t.Fatalf("cross %+v", st)
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO unlimited_trial_fingerprints (account_id,stripe_customer_id,card_fingerprint,created_at_utc) VALUES ('a_upd','cus_upd','',?)`, now.Format(time.RFC3339Nano))
	ok(t, err)
	u := tr
	u.InvoiceID, u.SubscriptionID, u.AccountID, u.CustomerID, u.PaymentIntentID = "in_tu", "sub_tu", "a_upd", "cus_upd", "pi_tu"
	if st = mint(t, s, u, now.Add(40*time.Second)); st.Active || qInvCh(t, s, "in_tu") != 0 {
		t.Fatalf("upd %+v", st)
	}
	s2 := tr
	s2.InvoiceID, s2.PaymentIntentID = "in_t2", "pi_t2"
	if mint(t, s, s2, now.Add(time.Minute)); qInvCh(t, s, "in_t2") != 0 || qFeeCnt(t, s, "a_tw") != 1 {
		t.Fatal("second")
	}
	revPI(t, s, "evt_t2", "pi_t2", now.Add(2*time.Minute))
	dispPI(t, s, "evt_t2d", "dp_t2", "pi_t2", 1, now.Add(3*time.Minute))
	var subSt string
	if qInt64(t, s, `SELECT COUNT(*) FROM plan_fee_revocations WHERE account_id='a_tw'`) != 0 || s.db.QueryRowContext(ctx, `SELECT status FROM unlimited_subscriptions WHERE stripe_subscription_id='sub_t1'`).Scan(&subSt) != nil || subSt != "trialing" || qInt64(t, s, `SELECT COALESCE(MAX(dispute_frozen),0) FROM prepaid_stripe_customers WHERE account_id='a_tw'`) != 0 {
		t.Fatalf("nongrant %s", subSt)
	}
	revPI(t, s, "evt_t1r", "pi_t1", now.Add(4*time.Minute))
	if st, err := s.GetUnlimitedStatus(ctx, "a_tw", now.Add(5*time.Minute)); err != nil || st.Active || st.TrialActive || st.SubscriptionStatus != "canceled" {
		t.Fatalf("ct %+v %v", st, err)
	}
}

func TestUnlimitedCardAdmitAndScoping(t *testing.T) {
	s, ctx, now := uStore(t)
	const acct = "a_co"
	i1 := mInv("in_c1", "sub_c1", acct, "pi_c1", 1, now)
	i1.CustomerID = ""
	mint(t, s, i1, now)
	h, err := admitUnlimitedTest(t, s, acct, "r1", UnlimitedModel, now.Add(time.Minute))
	if err != nil || !h.UnlimitedApplied || h.BoundCredits != 0 {
		t.Fatalf("admit %+v %v", h, err)
	}
	if ch := closeUnlimitedTest(t, s, h.HoldID, 1000, 0, 100, now.Add(2*time.Minute)); ch.GrossCredits != 0 {
		t.Fatalf("close %+v", ch)
	}
	if _, err := s.SubscribeUnlimitedAgents(ctx, acct, 1, "", now.Add(2*time.Minute)); !errors.Is(err, ErrUnlimitedStripeSubscriptionActive) {
		t.Fatal(err)
	}
	ok(t, s.SetUnlimitedSubscriptionStatus(ctx, "sub_c1", "active", true, 0, 0, 0, 0, now.Add(3*time.Minute)))
	i2 := mInv("in_c2", "sub_c1", acct, "pi_c2", 1, now.Add(30*24*time.Hour))
	i2.CustomerID = ""
	if st := mint(t, s, i2, now.Add(4*time.Minute)); !st.Active || !st.CancelAtPeriodEnd {
		t.Fatalf("cancel %+v", st)
	}
	revPI(t, s, "evt_c1r", "pi_c1", now.Add(5*time.Minute))
	if st, err := s.GetUnlimitedStatus(ctx, acct, now.Add(30*24*time.Hour+time.Minute)); err != nil || !st.Active || st.SubscriptionStatus != "active" {
		t.Fatalf("r1 %+v %v", st, err)
	}
	dispPI(t, s, "evt_d1", "dp_c2", "pi_c2", 25_000_000, now.Add(7*time.Minute))
	dispPI(t, s, "evt_d2", "dp_c2", "pi_c2", 25_000_000, now.Add(8*time.Minute))
	if bal, err := s.PrepaidBalanceFor(ctx, acct); err != nil || !bal.StripeBlocked() {
		t.Fatalf("freeze %+v %v", bal, err)
	}
	if _, err := admitUnlimitedTest(t, s, acct, "r2", UnlimitedModel, now.Add(9*time.Minute)); !errors.Is(err, ErrRoutedBillingUnsupported) {
		t.Fatal(err)
	}
}

func TestUnlimitedNonResurrectionAndGuards(t *testing.T) {
	s, ctx, now := uStore(t)
	if !ValidUnlimitedAttribution("hero", "ref_1") || ValidUnlimitedAttribution("bad src", "") || ValidUnlimitedAttribution("", "bad.ref") {
		t.Fatal("attr")
	}
	past := now.Add(-35 * 24 * time.Hour)
	mint(t, s, mInv("in_ex", "sub_ex", "a_ex", "pi_ex", 1, past), past)
	revPI(t, s, "evt_ex", "pi_ex", now)
	ok(t, s.SetUnlimitedSubscriptionStatus(ctx, "sub_ex", "active", false, 0, 0, 0, 0, now.Add(time.Minute)))
	ok(t, s.UpsertUnlimitedSubscription(ctx, UnlimitedSubscriptionWrite{AccountID: "a_ex", StripeSubscriptionID: "sub_ex", Mode: "monthly", Agents: 1, Status: "active"}, now.Add(2*time.Minute)))
	if st := mint(t, s, mInv("in_ex2", "sub_ex", "a_ex", "pi_ex2", 1, now.Add(3*time.Minute)), now.Add(3*time.Minute)); st.Active || st.SubscriptionStatus != "canceled" || qFeeCnt(t, s, "a_ex") != 1 {
		t.Fatalf("res %+v", st)
	}
	for _, bad := range []string{"", "bogus"} {
		if err := s.SetUnlimitedSubscriptionStatus(ctx, "sub_ex", bad, false, 0, 0, 0, 0, now); !errors.Is(err, ErrPlanInvalidInput) {
			t.Fatal(bad, err)
		}
	}
	pr := mInv("in_pr", "sub_ex", "a_ex", "pi_pr", 1, now)
	pr.BillingReason = "subscription_update"
	if _, err := s.MintUnlimitedSubscriptionInvoice(ctx, pr, now); !errors.Is(err, ErrPlanInvalidInput) {
		t.Fatal(err)
	}
	mint(t, s, mInv("in_l1", "sub_l1", "a_lv", "pi_l1", 1, now), now)
	if st := mint(t, s, mInv("in_l2", "sub_l2", "a_lv", "pi_l2", 1, now), now.Add(time.Minute)); !st.Active || qInvCh(t, s, "in_l2") != 0 {
		t.Fatalf("2nd %+v", st)
	}
	if err := s.UpsertUnlimitedSubscription(ctx, UnlimitedSubscriptionWrite{AccountID: "a_oth", StripeSubscriptionID: "sub_oth", StripeCustomerID: "cus_a_lv", Mode: "monthly", Agents: 1, Status: "active"}, now); !errors.Is(err, ErrStripeCustomerMismatch) {
		t.Fatal(err)
	}
}

func TestUnlimitedRevocationDisabledRollsBackAndSecondLiveStatus(t *testing.T) {
	s, ctx, now := uStore(t)
	cfg := s.unlimitedPlanConfig()
	cfg.RevocationEnabled = false
	s.SetUnlimitedPlanConfig(cfg)
	mint(t, s, mInv("in_roff", "sub_roff", "a_roff", "pi_roff", 1, now), now)
	if _, err := s.RevokeUnlimitedSubscriptionPayment(ctx, "evt_roff", "charge.refunded", "pi_roff", UnlimitedRevokeReasonStripeRefund, now.Add(time.Minute)); !errors.Is(err, ErrUnlimitedRevocationDisabled) || qInt64(t, s, `SELECT COUNT(*) FROM prepaid_stripe_events`) != 0 {
		t.Fatal(err)
	}
}

func TestStripeOnlyOperatorRevokeReplayAndCancel(t *testing.T) {
	s, ctx, now := uStore(t)
	cfg := s.unlimitedPlanConfig()
	cfg.AnnualEnabled = true
	s.SetUnlimitedPlanConfig(cfg)
	const acct = "a_op"
	mint(t, s, mInv("in_op1", "sub_op1", acct, "pi_op1", 1, now), now)
	const ab = UnlimitedRevokeReasonOperatorAbuse
	isIdem := func(err error) bool { return errors.Is(err, ErrPlanIdempotencyConflict) }
	if _, err := s.RevokeUnlimited(ctx, RevokeUnlimitedInput{AccountID: acct, Reason: ab, IdempotencyKey: "bad\x1fk"}, now); !errors.Is(err, ErrPlanInvalidInput) {
		t.Fatal(err)
	}
	in := RevokeUnlimitedInput{AccountID: acct, Reason: ab, IdempotencyKey: "op_1", RestoreCredits: true}
	_, err := s.RevokeUnlimited(ctx, in, now.Add(time.Minute))
	ok(t, err)
	var status string
	var chID int64
	if err := s.db.QueryRowContext(ctx, `SELECT status,(SELECT charge_id FROM plan_fee_revocations WHERE account_id=? LIMIT 1) FROM unlimited_subscriptions WHERE stripe_subscription_id='sub_op1'`, acct).Scan(&status, &chID); err != nil || status != "canceled" {
		t.Fatalf("op %s %v", status, err)
	}
	_, err = s.RevokeUnlimited(ctx, in, now.Add(2*time.Minute))
	ok(t, err)
	in.RestoreCredits = false
	if _, err := s.RevokeUnlimited(ctx, in, now.Add(2*time.Minute)); !isIdem(err) {
		t.Fatal(err)
	}
	in.RestoreCredits, in.ChargeID = true, chID+99
	if _, err := s.RevokeUnlimited(ctx, in, now.Add(3*time.Minute)); !isIdem(err) {
		t.Fatal(err)
	}
	ann := mInv("in_oma", "sub_oma", "a_oma", "pi_oma", 1, now)
	ann.AmountCents, ann.CheckoutMode, ann.PeriodEndMs = UnlimitedAnnualCentsPerSeat, "annual", now.Add(365*24*time.Hour).UnixMilli()
	mint(t, s, ann, now)
	_, err = s.RevokeUnlimited(ctx, RevokeUnlimitedInput{AccountID: "a_oma", Reason: ab, IdempotencyKey: "op_m"}, now.Add(time.Minute))
	ok(t, err)
	c0 := qInt64(t, s, `SELECT MIN(id) FROM plan_fee_charges WHERE account_id='a_oma'`)
	if _, err := s.RevokeUnlimited(ctx, RevokeUnlimitedInput{AccountID: "a_oma", ChargeID: c0, Reason: ab, IdempotencyKey: "op_m"}, now.Add(2*time.Minute)); !isIdem(err) {
		t.Fatal(err)
	}
}

func TestRefundRevokesOnlyThatSubscription(t *testing.T) {
	s, ctx, now := uStore(t)
	const acct = "a_two"
	mint(t, s, mInv("in_a", "sub_a", acct, "pi_a", 1, now), now)
	ok(t, s.SetUnlimitedSubscriptionStatus(ctx, "sub_a", "canceled", false, 0, 0, 0, 0, now))
	mint(t, s, mInv("in_b", "sub_b", acct, "pi_b", 1, now), now)
	revPI(t, s, "evt_a", "pi_a", now.Add(time.Minute))
	q := `SELECT COUNT(*) FROM plan_fee_charges c WHERE c.account_id=? AND c.idempotency_key=? AND NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id=c.id)`
	st, err := s.GetUnlimitedStatus(ctx, acct, now.Add(time.Minute))
	if qInt64(t, s, q, acct, "stripe:in_a") != 0 || qInt64(t, s, q, acct, "stripe:in_b") != 1 || err != nil || !st.Active || st.SubscriptionStatus != "active" {
		t.Fatalf("scope %+v %v", st, err)
	}
}

func TestLostDisputeCollectsPAYGWhenOnlyCardPeriodIsLive(t *testing.T) {
	s, ctx, now := uStore(t)
	const acct = "a_sl"
	_, err := s.CreditStripeDeposit(ctx, StripeDepositInput{EventID: "e_sl", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_sl", AccountID: acct, StripeCustomerID: "cus_" + acct, AmountCredits: 10_000_000}, now)
	ok(t, err)
	_, err = s.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits=paid_credits WHERE account_id=?`, acct)
	ok(t, err)
	mint(t, s, mInv("in_sl", "sub_sl", acct, "pi_sl_fee", 1, now), now)
	_, err = s.ApplyStripeDisputeCreated(ctx, "e_slo", "dp_sl", "pi_sl", 10_000_000, now.Add(time.Minute))
	ok(t, err)
	seedAdditionalPrepaidDeposit(t, s, acct, "sl1", 4_000_000, now.Add(2*time.Minute))
	_, err = s.ApplyStripeDisputeClosed(ctx, "e_slc", "dp_sl", "lost", now.Add(3*time.Minute))
	ok(t, err)
	var n, clawed, short int64
	bal, err := s.PrepaidBalanceFor(ctx, acct)
	if s.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM plan_fee_revocations WHERE account_id=?),clawed_back_credits,shortfall_credits FROM prepaid_stripe_disputes WHERE dispute_id='dp_sl'`, acct).Scan(&n, &clawed, &short) != nil || n != 0 || clawed != 4_000_000 || short != 6_000_000 || err != nil || !bal.StripeBlocked() || bal.StripeClawbackOwed != short || bal.RawUSDCAvailable() != 0 {
		t.Fatalf("dp %d %d %d %+v %v", n, clawed, short, bal, err)
	}
	if st, err := s.GetUnlimitedStatus(ctx, acct, now.Add(4*time.Minute)); err != nil || !st.Active {
		t.Fatalf("live %+v %v", st, err)
	}
}

func TestSubscriptionPIMissesPAYGAndMixedReplayConflicts(t *testing.T) {
	s, ctx, now := uStore(t)
	const acct = "a_pi"
	mint(t, s, mInv("in_pi", "sub_pi", acct, "pi_sub", 1, now), now)
	_, e1 := s.ApplyStripeRefund(ctx, "e1", "pi_sub", 1, now)
	_, e2 := s.ApplyStripeDisputeCreated(ctx, "e2", "d1", "pi_sub", 1, now)
	if !errors.Is(e1, ErrStripePaymentNotFound) || !errors.Is(e2, ErrStripePaymentNotFound) {
		t.Fatal(e1, e2)
	}
	depIn := func(ev, pi, a string) StripeDepositInput {
		return StripeDepositInput{EventID: ev, EventType: "payment_intent.succeeded", PaymentIntentID: pi, AccountID: a, StripeCustomerID: "cus_" + a, AmountCredits: 1_000_000}
	}
	if _, err := s.CreditStripeDeposit(ctx, depIn("e3", "pi_sub", acct), now); !errors.Is(err, ErrUnlimitedPaymentIntentUsed) {
		t.Fatal(err)
	}
	_, err := s.CreditStripeDeposit(ctx, depIn("e4", "pi_dep", "a_dep"), now)
	ok(t, err)
	if _, err := s.MintUnlimitedSubscriptionInvoice(ctx, mInv("in_dep", "sub_dep", "a_dep", "pi_dep", 1, now), now); !errors.Is(err, ErrUnlimitedPaymentIntentUsed) {
		t.Fatal(err)
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO plan_fee_charges (account_id,tier,event_type,model,price_credits,agents,period_start_ms,period_end_ms,idempotency_key,created_at_utc) VALUES (?,'unlimited','subscribe','m',25000000,1,?,?,'b',?)`, acct, now.UnixMilli(), now.Add(time.Hour).UnixMilli(), now.Format(time.RFC3339Nano))
	ok(t, err)
	in := RevokeUnlimitedInput{AccountID: acct, Reason: UnlimitedRevokeReasonOperatorAbuse, IdempotencyKey: "k", RestoreCredits: true}
	_, err = s.RevokeUnlimited(ctx, in, now.Add(time.Minute))
	ok(t, err)
	in.RestoreCredits = false
	if _, err := s.RevokeUnlimited(ctx, in, now.Add(2*time.Minute)); !errors.Is(err, ErrPlanIdempotencyConflict) {
		t.Fatal(err)
	}
	in.RestoreCredits, in.ChargeID = true, 999999
	if _, err := s.RevokeUnlimited(ctx, in, now.Add(2*time.Minute)); !errors.Is(err, ErrPlanIdempotencyConflict) {
		t.Fatal(err)
	}
	mint(t, s, mInv("in_evc", "sub_evc", "a_evc", "pi_evc", 1, now), now)
	_, err = s.db.ExecContext(ctx, `INSERT INTO prepaid_stripe_events (event_id,event_type,payment_intent_id,account_id,processed_at_utc) VALUES ('evt_c','payment_intent.succeeded','pi_other','a_evc',?)`, now.Format(time.RFC3339Nano))
	ok(t, err)
	if _, err := s.RevokeUnlimitedSubscriptionPayment(ctx, "evt_c", "charge.refunded", "pi_evc", UnlimitedRevokeReasonStripeRefund, now.Add(time.Minute)); !errors.Is(err, ErrPlanIdempotencyConflict) {
		t.Fatal(err)
	}
	if st, err := s.GetUnlimitedStatus(ctx, "a_evc", now.Add(time.Minute)); err != nil || !st.Active {
		t.Fatalf("evc %+v %v", st, err)
	}
	revPI(t, s, "evt_ok", "pi_evc", now.Add(2*time.Minute))
	revPI(t, s, "evt_ok", "pi_evc", now.Add(3*time.Minute))
}
