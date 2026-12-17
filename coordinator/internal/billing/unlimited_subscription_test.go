package billing

import (
	"context"
	"errors"
	"testing"
	"time"
)

func unlimitedStore(t *testing.T) (*Store, context.Context, time.Time) {
	t.Helper()
	store := openTestBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	return store, context.Background(), time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
}

func monthlyInvoice(inv, sub, acct, pi string, agents int, now time.Time) UnlimitedInvoiceInput {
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

func qInt64(t *testing.T, s *Store, q string, args ...any) int64 {
	t.Helper()
	var n int64
	ok(t, s.db.QueryRowContext(context.Background(), q, args...).Scan(&n))
	return n
}

func TestUnlimitedAnnualSlicesAndTrialWindow(t *testing.T) {
	store, ctx, now := unlimitedStore(t)
	cfg := store.unlimitedPlanConfig()
	cfg.AnnualEnabled, cfg.TrialEnabled = true, true
	store.SetUnlimitedPlanConfig(cfg)
	const acct = "acct_annual"
	end := now.Add(365 * 24 * time.Hour)
	year := monthlyInvoice("in_y1", "sub_y1", acct, "pi_y1", 1, now)
	year.AmountCents, year.CheckoutMode, year.PeriodEndMs = UnlimitedAnnualCentsPerSeat, "annual", end.UnixMilli()
	st := mint(t, store, year, now)
	if !st.Active || st.Agents != 1 || compatFloorForTest(t, store) != billingCompatContractUnlimitedSubscriptions {
		t.Fatalf("annual %+v", st)
	}
	var n, dur, price, s0, s1, rest int64
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(period_end_ms-period_start_ms),0), COALESCE(SUM(price_credits),0) FROM plan_fee_charges WHERE account_id=? AND funding=?`, acct, UnlimitedFundingStripe).Scan(&n, &dur, &price); err != nil || n != UnlimitedAnnualSlices || dur != end.UnixMilli()-now.UnixMilli() || price != UnlimitedAnnualCentsPerSeat*10_000 {
		t.Fatalf("slices %d %d %d %v", n, dur, price, err)
	}
	after0 := now.Add(31 * 24 * time.Hour)
	_, err := store.RevokeUnlimitedSubscriptionPayment(ctx, "evt_yr", "charge.refunded", "pi_y1", UnlimitedRevokeReasonStripeRefund, after0)
	ok(t, err)
	if err := store.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(c.idempotency_key='stripe:in_y1:0'),0), COALESCE(SUM(c.idempotency_key='stripe:in_y1:1'),0), COALESCE(SUM(r.restore_credits),0) FROM plan_fee_revocations r JOIN plan_fee_charges c ON c.id=r.charge_id WHERE c.account_id=?`, acct).Scan(&s0, &s1, &rest); err != nil || s0 != 0 || s1 != 1 || rest != 0 || compatFloorForTest(t, store) != billingCompatContractUnlimitedSubscriptions {
		t.Fatalf("slice %d %d %d %v", s0, s1, rest, err)
	}
	year.InvoiceID, year.PaymentIntentID, year.PeriodStartMs, year.PeriodEndMs = "in_y2", "pi_y2", after0.UnixMilli(), after0.Add(365*24*time.Hour).UnixMilli()
	if st = mint(t, store, year, after0); st.Active || st.SubscriptionStatus != "canceled" {
		t.Fatalf("y2 %+v", st)
	}
	trial := monthlyInvoice("in_t1", "sub_t1", "a_tw", "pi_t1", 1, now)
	trial.AmountCents, trial.SubStatus, trial.CheckoutMode = UnlimitedTrialFeeCents, "trialing", "trial"
	trial.PeriodEndMs, trial.TrialEndMs = now.Add(48*time.Hour).UnixMilli(), now.Add(48*time.Hour).UnixMilli()
	if _, err = store.MintUnlimitedSubscriptionInvoice(ctx, trial, now); !errors.Is(err, ErrPlanInvalidInput) {
		t.Fatalf("empty trial fp: %v", err)
	}
	trial.CardFingerprint = "fp_tw"
	if st = mint(t, store, trial, now); !st.Active || !st.TrialActive || qInt64(t, store, `SELECT period_end_ms-period_start_ms FROM plan_fee_charges WHERE account_id='a_tw'`) != int64(UnlimitedTrialDuration/time.Millisecond) {
		t.Fatalf("trial %+v", st)
	}
	cross := trial
	cross.InvoiceID, cross.SubscriptionID, cross.AccountID, cross.CustomerID, cross.PaymentIntentID = "in_tc", "sub_tc", "a_tw2", "cus_a_tw2", "pi_tc"
	if st = mint(t, store, cross, now.Add(30*time.Second)); st.Active || qInt64(t, store, `SELECT charge_id FROM unlimited_subscription_invoices WHERE stripe_invoice_id='in_tc'`) != 0 || qInt64(t, store, `SELECT COUNT(*) FROM plan_fee_charges WHERE account_id='a_tw2'`) != 0 {
		t.Fatalf("cross card trial: %+v", st)
	}
	second := trial
	second.InvoiceID, second.PaymentIntentID = "in_t2", "pi_t2"
	if mint(t, store, second, now.Add(time.Minute)); qInt64(t, store, `SELECT charge_id FROM unlimited_subscription_invoices WHERE stripe_invoice_id='in_t2'`) != 0 || qInt64(t, store, `SELECT COUNT(*) FROM plan_fee_charges WHERE account_id='a_tw'`) != 1 {
		t.Fatal("second trial")
	}
	_, err = store.RevokeUnlimitedSubscriptionPayment(ctx, "evt_t2", "charge.refunded", "pi_t2", UnlimitedRevokeReasonStripeRefund, now.Add(2*time.Minute))
	ok(t, err)
	_, err = store.RecordUnlimitedSubscriptionDispute(ctx, "evt_t2d", "dp_t2", "pi_t2", 1, now.Add(3*time.Minute))
	ok(t, err)
	var status string
	if qInt64(t, store, `SELECT COUNT(*) FROM plan_fee_revocations WHERE account_id='a_tw'`) != 0 || store.db.QueryRowContext(ctx, `SELECT status FROM unlimited_subscriptions WHERE stripe_subscription_id='sub_t1'`).Scan(&status) != nil || status != "trialing" || qInt64(t, store, `SELECT COALESCE(MAX(dispute_frozen),0) FROM prepaid_stripe_customers WHERE account_id='a_tw'`) != 0 {
		t.Fatalf("nongrant %s", status)
	}
}

func TestUnlimitedSeatSiblingAndBalanceSubscribeBlocked(t *testing.T) {
	store, ctx, now := unlimitedStore(t)
	const acct = "acct_seats"
	seedAdditionalPrepaidDeposit(t, store, acct, "dep-seats", 40_000_000, now)
	mint(t, store, monthlyInvoice("in_s1", "sub_s1", acct, "pi_s1", 1, now), now)
	st, err := store.SyncUnlimitedSubscriptionSeats(ctx, acct, "sub_s1", 2, now.Add(time.Minute))
	if err != nil || !st.Active || st.Agents != 2 || st.MaxConcurrentSlots != 4 {
		t.Fatalf("seats %+v %v", st, err)
	}
	var agents, price int64
	q := `SELECT agents, price_credits FROM plan_fee_charges WHERE account_id=? AND funding=? ORDER BY period_start_ms DESC, id DESC LIMIT 1`
	if err := store.db.QueryRowContext(ctx, q, acct, UnlimitedFundingStripe).Scan(&agents, &price); err != nil || agents != 2 || price != UnlimitedPriceFor(2) {
		t.Fatalf("win %d %d %v", agents, price, err)
	}
	if bal, err := store.PrepaidBalanceFor(ctx, acct); err != nil || bal.PaidCredits != 40_000_000 || bal.USDCAvailable() != 40_000_000 {
		t.Fatalf("payg %+v %v", bal, err)
	}
	if _, err := store.SubscribeUnlimitedAgents(ctx, acct, 1, "", now.Add(2*time.Minute)); !errors.Is(err, ErrUnlimitedStripeSubscriptionActive) {
		t.Fatalf("subscribe %v", err)
	}
	if st, err = store.SyncUnlimitedSubscriptionSeats(ctx, acct, "sub_s1", 1, now.Add(4*time.Minute)); err != nil || st.Agents != 1 || store.db.QueryRowContext(ctx, q, acct, UnlimitedFundingStripe).Scan(&agents, &price) != nil || agents != 1 || price != UnlimitedPriceFor(1) || qInt64(t, store, `SELECT COUNT(*) FROM plan_fee_charges WHERE account_id=?`, acct) != 3 {
		t.Fatalf("back %d %d %+v %v", agents, price, st, err)
	}
	if _, err = store.SyncUnlimitedSubscriptionSeats(ctx, acct, "sub_s1", 1, now.Add(5*time.Minute)); err != nil || qInt64(t, store, `SELECT COUNT(*) FROM plan_fee_charges WHERE account_id=?`, acct) != 3 {
		t.Fatalf("replay %v", err)
	}
	if st, err = store.SyncUnlimitedSubscriptionSeats(ctx, acct, "sub_s1", 2, now.Add(6*time.Minute)); err != nil || store.db.QueryRowContext(ctx, q, acct, UnlimitedFundingStripe).Scan(&agents, &price) != nil || agents != 2 || price != UnlimitedPriceFor(2) || qInt64(t, store, `SELECT COUNT(*) FROM plan_fee_charges WHERE account_id=?`, acct) != 4 {
		t.Fatalf("third %d %d %+v %v", agents, price, st, err)
	}
}

func TestUnlimitedRevocationDisabledRollsBackAndSecondLiveStatus(t *testing.T) {
	store, ctx, now := unlimitedStore(t)
	cfg := store.unlimitedPlanConfig()
	cfg.RevocationEnabled = false
	store.SetUnlimitedPlanConfig(cfg)
	mint(t, store, monthlyInvoice("in_roff", "sub_roff", "a_roff", "pi_roff", 1, now), now)
	if _, err := store.RevokeUnlimitedSubscriptionPayment(ctx, "evt_roff", "charge.refunded", "pi_roff", UnlimitedRevokeReasonStripeRefund, now.Add(time.Minute)); !errors.Is(err, ErrUnlimitedRevocationDisabled) || qInt64(t, store, `SELECT COUNT(*) FROM prepaid_stripe_events`) != 0 {
		t.Fatalf("off %v", err)
	}
}

func TestStripeOnlyOperatorRevokeReplayAndCancel(t *testing.T) {
	store, ctx, now := unlimitedStore(t)
	const acct = "acct_op"
	mint(t, store, monthlyInvoice("in_op1", "sub_op1", acct, "pi_op1", 1, now), now)
	if _, err := store.RevokeUnlimited(ctx, RevokeUnlimitedInput{AccountID: acct, Reason: UnlimitedRevokeReasonOperatorAbuse, IdempotencyKey: "bad\x1fk"}, now); !errors.Is(err, ErrPlanInvalidInput) {
		t.Fatalf("control key: %v", err)
	}
	in := RevokeUnlimitedInput{AccountID: acct, Reason: UnlimitedRevokeReasonOperatorAbuse, IdempotencyKey: "op_1", RestoreCredits: true}
	_, err := store.RevokeUnlimited(ctx, in, now.Add(time.Minute))
	ok(t, err)
	var status string
	var chID int64
	if err := store.db.QueryRowContext(ctx, `SELECT status, (SELECT charge_id FROM plan_fee_revocations WHERE account_id=? LIMIT 1) FROM unlimited_subscriptions WHERE stripe_subscription_id='sub_op1'`, acct).Scan(&status, &chID); err != nil || status != "canceled" {
		t.Fatalf("op %s %v", status, err)
	}
	_, err = store.RevokeUnlimited(ctx, in, now.Add(2*time.Minute))
	ok(t, err)
	in.RestoreCredits = false
	if _, err := store.RevokeUnlimited(ctx, in, now.Add(2*time.Minute)); !errors.Is(err, ErrPlanIdempotencyConflict) {
		t.Fatalf("restore %v", err)
	}
	in.RestoreCredits, in.ChargeID = true, chID+99
	if _, err := store.RevokeUnlimited(ctx, in, now.Add(3*time.Minute)); !errors.Is(err, ErrPlanIdempotencyConflict) {
		t.Fatalf("diff charge: %v", err)
	}
}

func TestRefundRevokesOnlyThatSubscription(t *testing.T) {
	store, ctx, now := unlimitedStore(t)
	const acct = "acct_two"
	mint(t, store, monthlyInvoice("in_a", "sub_a", acct, "pi_a", 1, now), now)
	ok(t, store.SetUnlimitedSubscriptionStatus(ctx, "sub_a", "canceled", false, 0, 0, 0, 0, now))
	mint(t, store, monthlyInvoice("in_b", "sub_b", acct, "pi_b", 1, now), now)
	_, err := store.RevokeUnlimitedSubscriptionPayment(ctx, "evt_a", "charge.refunded", "pi_a", UnlimitedRevokeReasonStripeRefund, now.Add(time.Minute))
	ok(t, err)
	q := `SELECT COUNT(*) FROM plan_fee_charges c WHERE c.account_id=? AND c.idempotency_key=? AND NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id=c.id)`
	st, err := store.GetUnlimitedStatus(ctx, acct, now.Add(time.Minute))
	if qInt64(t, store, q, acct, "stripe:in_a") != 0 || qInt64(t, store, q, acct, "stripe:in_b") != 1 || err != nil || !st.Active || st.SubscriptionStatus != "active" {
		t.Fatalf("scope %+v %v", st, err)
	}
}

func TestLostDisputeCollectsPAYGWhenOnlyCardPeriodIsLive(t *testing.T) {
	store, ctx, now := unlimitedStore(t)
	const acct = "acct_sl"
	_, err := store.CreditStripeDeposit(ctx, StripeDepositInput{EventID: "evt_sl", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_sl", AccountID: acct, StripeCustomerID: "cus_" + acct, AmountCredits: 10_000_000}, now)
	ok(t, err)
	_, err = store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits=paid_credits WHERE account_id=?`, acct)
	ok(t, err)
	mint(t, store, monthlyInvoice("in_sl", "sub_sl", acct, "pi_sl_fee", 1, now), now)
	_, err = store.ApplyStripeDisputeCreated(ctx, "evt_sl_o", "dp_sl", "pi_sl", 10_000_000, now.Add(time.Minute))
	ok(t, err)
	seedAdditionalPrepaidDeposit(t, store, acct, "sl1", 4_000_000, now.Add(2*time.Minute))
	_, err = store.ApplyStripeDisputeClosed(ctx, "evt_sl_c", "dp_sl", "lost", now.Add(3*time.Minute))
	ok(t, err)
	var n, clawed, short int64
	bal, err := store.PrepaidBalanceFor(ctx, acct)
	if store.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM plan_fee_revocations WHERE account_id=?), clawed_back_credits, shortfall_credits FROM prepaid_stripe_disputes WHERE dispute_id='dp_sl'`, acct).Scan(&n, &clawed, &short) != nil || n != 0 || clawed != 4_000_000 || short != 6_000_000 || err != nil || bal.StripeClawbackOwed != short || bal.RawUSDCAvailable() != 0 {
		t.Fatalf("dispute %d %d %d %+v %v", n, clawed, short, bal, err)
	}
	if st, err := store.GetUnlimitedStatus(ctx, acct, now.Add(4*time.Minute)); err != nil || !st.Active {
		t.Fatalf("live %+v %v", st, err)
	}
}

func TestSubscriptionPIMissesPAYGAndMixedReplayConflicts(t *testing.T) {
	store, ctx, now := unlimitedStore(t)
	const acct = "a_pi"
	mint(t, store, monthlyInvoice("in_pi", "sub_pi", acct, "pi_sub", 1, now), now)
	_, e1 := store.ApplyStripeRefund(ctx, "e1", "pi_sub", 1, now)
	_, e2 := store.ApplyStripeDisputeCreated(ctx, "e2", "d1", "pi_sub", 1, now)
	if !errors.Is(e1, ErrStripePaymentNotFound) || !errors.Is(e2, ErrStripePaymentNotFound) {
		t.Fatal(e1, e2)
	}
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{EventID: "e3", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_sub", AccountID: acct, StripeCustomerID: "cus_" + acct, AmountCredits: 1_000_000}, now); !errors.Is(err, ErrUnlimitedPaymentIntentUsed) {
		t.Fatal(err)
	}
	const dep = "a_dep"
	_, err := store.CreditStripeDeposit(ctx, StripeDepositInput{EventID: "e4", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_dep", AccountID: dep, StripeCustomerID: "cus_" + dep, AmountCredits: 1_000_000}, now)
	ok(t, err)
	if _, err := store.MintUnlimitedSubscriptionInvoice(ctx, monthlyInvoice("in_dep", "sub_dep", dep, "pi_dep", 1, now), now); !errors.Is(err, ErrUnlimitedPaymentIntentUsed) {
		t.Fatal(err)
	}
	_, err = store.db.ExecContext(ctx, `INSERT INTO plan_fee_charges (account_id,tier,event_type,model,price_credits,agents,period_start_ms,period_end_ms,idempotency_key,created_at_utc) VALUES (?,'unlimited','subscribe','m',25000000,1,?,?, 'b',?)`, acct, now.UnixMilli(), now.Add(time.Hour).UnixMilli(), now.Format(time.RFC3339Nano))
	ok(t, err)
	in := RevokeUnlimitedInput{AccountID: acct, Reason: UnlimitedRevokeReasonOperatorAbuse, IdempotencyKey: "k", RestoreCredits: true}
	_, err = store.RevokeUnlimited(ctx, in, now.Add(time.Minute))
	ok(t, err)
	in.RestoreCredits = false
	if _, err := store.RevokeUnlimited(ctx, in, now.Add(2*time.Minute)); !errors.Is(err, ErrPlanIdempotencyConflict) {
		t.Fatal(err)
	}
	in.RestoreCredits, in.ChargeID = true, 999999
	if _, err := store.RevokeUnlimited(ctx, in, now.Add(2*time.Minute)); !errors.Is(err, ErrPlanIdempotencyConflict) {
		t.Fatal(err)
	}
	mint(t, store, monthlyInvoice("in_evc", "sub_evc", "a_evc", "pi_evc", 1, now), now)
	_, err = store.db.ExecContext(ctx, `INSERT INTO prepaid_stripe_events (event_id, event_type, payment_intent_id, account_id, processed_at_utc) VALUES ('evt_c','payment_intent.succeeded','pi_other','a_evc',?)`, now.Format(time.RFC3339Nano))
	ok(t, err)
	if _, err := store.RevokeUnlimitedSubscriptionPayment(ctx, "evt_c", "charge.refunded", "pi_evc", UnlimitedRevokeReasonStripeRefund, now.Add(time.Minute)); !errors.Is(err, ErrPlanIdempotencyConflict) {
		t.Fatalf("event conflict: %v", err)
	}
	if st, err := store.GetUnlimitedStatus(ctx, "a_evc", now.Add(time.Minute)); err != nil || !st.Active {
		t.Fatalf("conflict revoked: %+v %v", st, err)
	}
	_, err = store.RevokeUnlimitedSubscriptionPayment(ctx, "evt_ok", "charge.refunded", "pi_evc", UnlimitedRevokeReasonStripeRefund, now.Add(2*time.Minute))
	ok(t, err)
	_, err = store.RevokeUnlimitedSubscriptionPayment(ctx, "evt_ok", "charge.refunded", "pi_evc", UnlimitedRevokeReasonStripeRefund, now.Add(3*time.Minute))
	ok(t, err)
}
