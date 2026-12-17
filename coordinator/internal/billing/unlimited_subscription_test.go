package billing

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestUnlimitedAnnualSlicesAndTrialWindow(t *testing.T) {
	store, ctx, now := unlimitedStore(t)
	cfg := store.unlimitedPlanConfig()
	cfg.AnnualEnabled, cfg.TrialEnabled = true, true
	store.SetUnlimitedPlanConfig(cfg)
	const acct = "acct_annual"
	end := now.Add(365 * 24 * time.Hour)
	year := monthlyInvoice("in_year_1", "sub_year_1", acct, "pi_year_1", 1, now)
	year.AmountCents, year.CheckoutMode, year.PeriodEndMs = UnlimitedAnnualCentsPerSeat, "annual", end.UnixMilli()
	st, err := store.MintUnlimitedSubscriptionInvoice(ctx, year, now)
	if err != nil || !st.Active || st.Agents != 1 || compatFloorForTest(t, store) != billingCompatContractUnlimitedSubscriptions {
		t.Fatalf("annual %+v %v", st, err)
	}
	var n, slice0Revoked, laterRevoked int
	var dur, price int64
	if err := store.db.QueryRowContext(ctx, `
SELECT COUNT(*), COALESCE(SUM(period_end_ms - period_start_ms), 0), COALESCE(SUM(price_credits), 0)
  FROM plan_fee_charges WHERE account_id = ? AND funding = ?`, acct, UnlimitedFundingStripe).Scan(&n, &dur, &price); err != nil {
		t.Fatal(err)
	}
	if n != UnlimitedAnnualSlices || dur != end.UnixMilli()-now.UnixMilli() || price != UnlimitedAnnualCentsPerSeat*10_000 {
		t.Fatalf("slices %d %d %d", n, dur, price)
	}
	afterSlice0 := now.Add(31 * 24 * time.Hour)
	if _, err := store.RevokeUnlimitedSubscriptionPayment(ctx, "evt_year_refund", "charge.refunded", "pi_year_1", UnlimitedRevokeReasonStripeRefund, afterSlice0); err != nil {
		t.Fatal(err)
	}
	var restored int64
	if err := store.db.QueryRowContext(ctx, `
SELECT COALESCE(SUM(c.idempotency_key = 'stripe:in_year_1:0'), 0), COALESCE(SUM(c.idempotency_key = 'stripe:in_year_1:1'), 0), COALESCE(SUM(r.restore_credits), 0)
  FROM plan_fee_revocations r JOIN plan_fee_charges c ON c.id = r.charge_id WHERE c.account_id = ?`, acct).Scan(&slice0Revoked, &laterRevoked, &restored); err != nil || slice0Revoked != 0 || laterRevoked != 1 || restored != 0 || compatFloorForTest(t, store) != billingCompatContractUnlimitedSubscriptions {
		t.Fatalf("slice %d %d %d %v", slice0Revoked, laterRevoked, restored, err)
	}
	laterEnd := afterSlice0.Add(365 * 24 * time.Hour)
	year.InvoiceID, year.PaymentIntentID, year.PeriodStartMs, year.PeriodEndMs = "in_year_2", "pi_year_2", afterSlice0.UnixMilli(), laterEnd.UnixMilli()
	st, err = store.MintUnlimitedSubscriptionInvoice(ctx, year, afterSlice0)
	var lateCharge int64
	if err != nil || st.Active || st.SubscriptionStatus != "canceled" || store.db.QueryRowContext(ctx, `SELECT charge_id FROM unlimited_subscription_invoices WHERE stripe_invoice_id = 'in_year_2'`).Scan(&lateCharge) != nil || lateCharge != 0 {
		t.Fatalf("late %+v %d %v", st, lateCharge, err)
	}
	trial := monthlyInvoice("in_t1", "sub_t1", "a_tw", "pi_t1", 1, now)
	trial.AmountCents, trial.SubStatus, trial.CheckoutMode = UnlimitedTrialFeeCents, "trialing", "trial"
	trial.PeriodEndMs, trial.TrialEndMs = now.Add(48*time.Hour).UnixMilli(), now.Add(48*time.Hour).UnixMilli()
	q1 := func(q string, args ...any) int64 {
		t.Helper()
		var n int64
		if store.db.QueryRowContext(ctx, q, args...).Scan(&n) != nil {
			t.Fatal(q)
		}
		return n
	}
	if st, err = store.MintUnlimitedSubscriptionInvoice(ctx, trial, now); err != nil || !st.Active || !st.TrialActive || q1(`SELECT period_end_ms-period_start_ms FROM plan_fee_charges WHERE account_id='a_tw'`) != int64(UnlimitedTrialDuration/time.Millisecond) {
		t.Fatal(err)
	}
	shared := trial
	shared.InvoiceID, shared.SubscriptionID, shared.AccountID, shared.PaymentIntentID = "in_tsh", "sub_tsh", "a_tsh", "pi_tsh"
	if _, err = store.MintUnlimitedSubscriptionInvoice(ctx, shared, now); err != nil || q1(`SELECT charge_id FROM unlimited_subscription_invoices WHERE stripe_invoice_id = ?`, "in_tsh") != 0 || q1(`SELECT COUNT(*) FROM plan_fee_charges WHERE account_id = ?`, "a_tsh") != 0 {
		t.Fatalf("shared customer: %v", err)
	}
	second := trial
	second.InvoiceID, second.PaymentIntentID = "in_t2", "pi_t2"
	if _, err = store.MintUnlimitedSubscriptionInvoice(ctx, second, now.Add(time.Minute)); err != nil || q1(`SELECT charge_id FROM unlimited_subscription_invoices WHERE stripe_invoice_id = ?`, "in_t2") != 0 || q1(`SELECT COUNT(*) FROM plan_fee_charges WHERE account_id = ?`, "a_tw") != 1 {
		t.Fatalf("second trial: %v", err)
	}
	if _, err = store.RevokeUnlimitedSubscriptionPayment(ctx, "evt_t2", "charge.refunded", "pi_t2", UnlimitedRevokeReasonStripeRefund, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err = store.RecordUnlimitedSubscriptionDispute(ctx, "evt_t2d", "dp_t2", "pi_t2", 1, now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	var status string
	if q1(`SELECT COUNT(*) FROM plan_fee_revocations WHERE account_id = ?`, "a_tw") != 0 || store.db.QueryRowContext(ctx, `SELECT status FROM unlimited_subscriptions WHERE stripe_subscription_id = 'sub_t1'`).Scan(&status) != nil || status != "trialing" || q1(`SELECT COALESCE(MAX(dispute_frozen), 0) FROM prepaid_stripe_customers WHERE account_id = ?`, "a_tw") != 0 {
		t.Fatalf("nongrant %s", status)
	}
}

func unlimitedStore(t *testing.T) (*Store, context.Context, time.Time) {
	t.Helper()
	store := openTestBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	return store, context.Background(), time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
}

func TestUnlimitedSeatSiblingAndBalanceSubscribeBlocked(t *testing.T) {
	store, ctx, now := unlimitedStore(t)
	const acct = "acct_seats"
	seedAdditionalPrepaidDeposit(t, store, acct, "dep-seats", 40_000_000, now)
	if _, err := store.MintUnlimitedSubscriptionInvoice(ctx, monthlyInvoice("in_seat_1", "sub_seat_1", acct, "pi_seat_1", 1, now), now); err != nil {
		t.Fatal(err)
	}
	st, err := store.SyncUnlimitedSubscriptionSeats(ctx, acct, "sub_seat_1", 2, now.Add(time.Minute))
	if err != nil || !st.Active || st.Agents != 2 || st.MaxConcurrentSlots != 4 {
		t.Fatalf("seats %+v %v", st, err)
	}
	var agents, price int64
	q := `SELECT agents, price_credits FROM plan_fee_charges WHERE account_id = ? AND funding = ? ORDER BY period_start_ms DESC, id DESC LIMIT 1`
	if err := store.db.QueryRowContext(ctx, q, acct, UnlimitedFundingStripe).Scan(&agents, &price); err != nil || agents != 2 || price != UnlimitedPriceFor(2) {
		t.Fatalf("win %d %d %v", agents, price, err)
	}
	bal, err := store.PrepaidBalanceFor(ctx, acct)
	if err != nil || bal.PaidCredits != 40_000_000 || bal.USDCAvailable() != 40_000_000 {
		t.Fatalf("payg %+v", bal)
	}
	if _, err := store.SubscribeUnlimitedAgents(ctx, acct, 1, "", now.Add(2*time.Minute)); !errors.Is(err, ErrUnlimitedStripeSubscriptionActive) {
		t.Fatalf("subscribe %v", err)
	}
	st, err = store.SyncUnlimitedSubscriptionSeats(ctx, acct, "sub_seat_1", 1, now.Add(4*time.Minute))
	if err != nil || st.Agents != 1 || store.db.QueryRowContext(ctx, q, acct, UnlimitedFundingStripe).Scan(&agents, &price) != nil || agents != 1 || price != UnlimitedPriceFor(1) {
		t.Fatalf("back %d %d %+v %v", agents, price, st, err)
	}
	countFees := func() int {
		t.Helper()
		var n int
		if store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM plan_fee_charges WHERE account_id = ?`, acct).Scan(&n) != nil {
			t.Fatal("count")
		}
		return n
	}
	if countFees() != 3 {
		t.Fatal("rows")
	}
	if _, err = store.SyncUnlimitedSubscriptionSeats(ctx, acct, "sub_seat_1", 1, now.Add(5*time.Minute)); err != nil || countFees() != 3 {
		t.Fatalf("replay %v", err)
	}
	st, err = store.SyncUnlimitedSubscriptionSeats(ctx, acct, "sub_seat_1", 2, now.Add(6*time.Minute))
	if err != nil || store.db.QueryRowContext(ctx, q, acct, UnlimitedFundingStripe).Scan(&agents, &price) != nil || agents != 2 || price != UnlimitedPriceFor(2) || countFees() != 4 {
		t.Fatalf("third %d %d %+v %v", agents, price, st, err)
	}
}

func TestUnlimitedRevocationDisabledRollsBackAndSecondLiveStatus(t *testing.T) {
	store, ctx, now := unlimitedStore(t)
	cfg := store.unlimitedPlanConfig()
	cfg.RevocationEnabled = false
	store.SetUnlimitedPlanConfig(cfg)
	const acct = "acct_rev_off"
	if _, err := store.MintUnlimitedSubscriptionInvoice(ctx, monthlyInvoice("in_rev_off", "sub_rev_off", acct, "pi_rev_off", 1, now), now); err != nil {
		t.Fatal(err)
	}
	_, err := store.RevokeUnlimitedSubscriptionPayment(ctx, "evt_rev_off", "charge.refunded", "pi_rev_off", UnlimitedRevokeReasonStripeRefund, now.Add(time.Minute))
	var events int
	if !errors.Is(err, ErrUnlimitedRevocationDisabled) || store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM prepaid_stripe_events`).Scan(&events) != nil || events != 0 {
		t.Fatalf("off %v %d", err, events)
	}
}

func TestStripeOnlyOperatorRevokeReplayAndCancel(t *testing.T) {
	store, ctx, now := unlimitedStore(t)
	const acct = "acct_op_revoke"
	if _, err := store.MintUnlimitedSubscriptionInvoice(ctx, monthlyInvoice("in_op_1", "sub_op_1", acct, "pi_op_1", 1, now), now); err != nil {
		t.Fatal(err)
	}
	in := RevokeUnlimitedInput{AccountID: acct, Reason: UnlimitedRevokeReasonOperatorAbuse, IdempotencyKey: "op_1"}
	if _, err := store.RevokeUnlimited(ctx, in, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := store.db.QueryRowContext(ctx, `SELECT status FROM unlimited_subscriptions WHERE stripe_subscription_id = 'sub_op_1'`).Scan(&status); err != nil || status != "canceled" {
		t.Fatalf("op %s %v", status, err)
	}
	in.RestoreCredits = true
	if _, err := store.RevokeUnlimited(ctx, in, now.Add(2*time.Minute)); !errors.Is(err, ErrPlanIdempotencyConflict) {
		t.Fatalf("restore %v", err)
	}
	in.RestoreCredits = false
	if _, err := store.RevokeUnlimited(ctx, in, now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
}

func TestRefundRevokesOnlyThatSubscription(t *testing.T) {
	store, ctx, now := unlimitedStore(t)
	const acct = "acct_two"
	if _, err := store.MintUnlimitedSubscriptionInvoice(ctx, monthlyInvoice("in_a", "sub_a", acct, "pi_a", 1, now), now); err != nil {
		t.Fatal(err)
	}
	if err := store.SetUnlimitedSubscriptionStatus(ctx, "sub_a", "canceled", false, 0, 0, 0, 0, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MintUnlimitedSubscriptionInvoice(ctx, monthlyInvoice("in_b", "sub_b", acct, "pi_b", 1, now), now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RevokeUnlimitedSubscriptionPayment(ctx, "evt_a", "charge.refunded", "pi_a", UnlimitedRevokeReasonStripeRefund, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	var a, b int
	q := `SELECT COUNT(*) FROM plan_fee_charges c WHERE c.account_id = ? AND c.idempotency_key = ? AND NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = c.id)`
	st, err := store.GetUnlimitedStatus(ctx, acct, now.Add(time.Minute))
	if store.db.QueryRowContext(ctx, q, acct, "stripe:in_a").Scan(&a) != nil || store.db.QueryRowContext(ctx, q, acct, "stripe:in_b").Scan(&b) != nil || a != 0 || b != 1 || err != nil || !st.Active || st.SubscriptionStatus != "active" {
		t.Fatalf("scope %d %d %+v %v", a, b, st, err)
	}
}

func TestLostDisputeCollectsPAYGWhenOnlyCardPeriodIsLive(t *testing.T) {
	store, ctx, now := unlimitedStore(t)
	const acct = "acct_sl"
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_sl", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_sl",
		AccountID: acct, StripeCustomerID: "cus_" + acct, AmountCredits: 10_000_000,
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_balances SET spent_credits = paid_credits WHERE account_id = ?`, acct); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MintUnlimitedSubscriptionInvoice(ctx, monthlyInvoice("in_sl", "sub_sl", acct, "pi_sl_fee", 1, now), now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeDisputeCreated(ctx, "evt_sl_o", "dp_sl", "pi_sl", 10_000_000, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	seedAdditionalPrepaidDeposit(t, store, acct, "sl1", 4_000_000, now.Add(2*time.Minute))
	if _, err := store.ApplyStripeDisputeClosed(ctx, "evt_sl_c", "dp_sl", "lost", now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	var n, clawed, short int64
	bal, err := store.PrepaidBalanceFor(ctx, acct)
	if store.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM plan_fee_revocations WHERE account_id = ?), clawed_back_credits, shortfall_credits FROM prepaid_stripe_disputes WHERE dispute_id = 'dp_sl'`, acct).Scan(&n, &clawed, &short) != nil || n != 0 || clawed != 4_000_000 || short != 6_000_000 || err != nil || bal.StripeClawbackOwed != short || bal.RawUSDCAvailable() != 0 {
		t.Fatalf("dispute %d %d %d %+v %v", n, clawed, short, bal, err)
	}
	if st, err := store.GetUnlimitedStatus(ctx, acct, now.Add(4*time.Minute)); err != nil || !st.Active {
		t.Fatalf("live %+v %v", st, err)
	}
}

func TestSubscriptionPIMissesPAYGAndMixedReplayConflicts(t *testing.T) {
	store, ctx, now := unlimitedStore(t)
	const acct = "a_pi"
	if _, err := store.MintUnlimitedSubscriptionInvoice(ctx, monthlyInvoice("in_pi", "sub_pi", acct, "pi_sub", 1, now), now); err != nil {
		t.Fatal(err)
	}
	_, err := store.ApplyStripeRefund(ctx, "e1", "pi_sub", 1, now)
	_, err2 := store.ApplyStripeDisputeCreated(ctx, "e2", "d1", "pi_sub", 1, now)
	var n, fr int
	if !errors.Is(err, ErrStripePaymentNotFound) || !errors.Is(err2, ErrStripePaymentNotFound) || store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM prepaid_stripe_events WHERE payment_intent_id='pi_sub'`).Scan(&n) != nil || n != 0 || store.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(dispute_frozen),0) FROM prepaid_stripe_customers WHERE account_id=?`, acct).Scan(&fr) != nil || fr != 0 {
		t.Fatal(err, err2, n, fr)
	}
	if _, err = store.db.ExecContext(ctx, `INSERT INTO plan_fee_charges (account_id,tier,event_type,model,price_credits,agents,period_start_ms,period_end_ms,idempotency_key,created_at_utc) VALUES (?,'unlimited','subscribe','m',25000000,1,?,?, 'b',?)`, acct, now.UnixMilli(), now.Add(time.Hour).UnixMilli(), now.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	in := RevokeUnlimitedInput{AccountID: acct, Reason: UnlimitedRevokeReasonOperatorAbuse, IdempotencyKey: "k", RestoreCredits: true}
	if _, err = store.RevokeUnlimited(ctx, in, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	in.RestoreCredits = false
	if _, err = store.RevokeUnlimited(ctx, in, now.Add(2*time.Minute)); !errors.Is(err, ErrPlanIdempotencyConflict) {
		t.Fatal(err)
	}
}

func monthlyInvoice(invoiceID, subID, accountID, pi string, agents int, now time.Time) UnlimitedInvoiceInput {
	return UnlimitedInvoiceInput{
		InvoiceID: invoiceID, SubscriptionID: subID, AccountID: accountID, CustomerID: "cus_" + accountID,
		PaymentIntentID: pi, AmountCents: UnlimitedMonthlyCentsPerSeat * int64(agents), Agents: agents,
		SubStatus: "active", CheckoutMode: "monthly",
		PeriodStartMs: now.UnixMilli(), PeriodEndMs: now.Add(30 * 24 * time.Hour).UnixMilli(),
	}
}
