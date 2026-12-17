package billing

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestClassifyUnlimitedInvoicePrefersRenewalOverTrialMode(t *testing.T) {
	kind, ok := ClassifyUnlimitedInvoice(UnlimitedMonthlyCentsPerSeat, 1, "trialing", "trial")
	if !ok || kind != "monthly" {
		t.Fatalf("monthly amount with trial metadata = %q %v", kind, ok)
	}
	kind, ok = ClassifyUnlimitedInvoice(UnlimitedAnnualCentsPerSeat*2, 2, "active", "monthly")
	if !ok || kind != "annual" {
		t.Fatalf("annual amount = %q %v", kind, ok)
	}
	kind, ok = ClassifyUnlimitedInvoice(UnlimitedTrialFeeCents, 2, "trialing", "monthly")
	if !ok || kind != "trial" {
		t.Fatalf("trial amount while trialing = %q %v", kind, ok)
	}
	if _, ok := ClassifyUnlimitedInvoice(UnlimitedTrialFeeCents, 1, "active", "monthly"); ok {
		t.Fatal("a $1 invoice that is not a trial must not classify")
	}
	if _, ok := ClassifyUnlimitedInvoice(2499, 1, "active", "monthly"); ok {
		t.Fatal("off-price invoice must not classify")
	}
}

func TestUnlimitedTrialConflictDoesNotRaiseFloor(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	if _, err := store.db.ExecContext(ctx, `INSERT INTO unlimited_trial_fingerprints (account_id, stripe_customer_id, card_fingerprint, created_at_utc) VALUES ('acct_fp_a', 'cus_fp_a', 'fp_a', ?)`, now.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	claim, err := store.ClaimUnlimitedTrial(ctx, "acct_fp_b", "cus_fp_b", "fp_a", now)
	if err != nil || claim != UnlimitedTrialConflict || compatFloorForTest(t, store) != billingCompatContractEvidenceRetention {
		t.Fatalf("conflict = %v %v", claim, err)
	}
}

func TestUnlimitedAnnualSlicesAndTrialWindow(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := enableUnlimitedSalesForTest(t, store)
	cfg.AnnualEnabled, cfg.TrialEnabled = true, true
	store.SetUnlimitedPlanConfig(cfg)
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	const acct = "acct_annual"
	end := now.Add(365 * 24 * time.Hour)
	year := monthlyInvoice("in_year_1", "sub_year_1", acct, "pi_year_1", 1, now)
	year.AmountCents, year.CheckoutMode, year.PeriodEndMs = UnlimitedAnnualCentsPerSeat, "annual", end.UnixMilli()
	st, err := store.MintUnlimitedSubscriptionInvoice(ctx, year, now)
	if err != nil || !st.Active || st.Agents != 1 || compatFloorForTest(t, store) != billingCompatContractUnlimitedSubscriptions {
		t.Fatalf("annual mint: %+v %v", st, err)
	}
	var n, slice0Revoked, laterRevoked int
	var dur, price, minStart, maxEnd int64
	if err := store.db.QueryRowContext(ctx, `
SELECT COUNT(*), COALESCE(SUM(period_end_ms - period_start_ms), 0), COALESCE(SUM(price_credits), 0),
       COALESCE(MIN(period_start_ms), 0), COALESCE(MAX(period_end_ms), 0)
  FROM plan_fee_charges WHERE account_id = ? AND funding = ?`, acct, UnlimitedFundingStripe).Scan(&n, &dur, &price, &minStart, &maxEnd); err != nil {
		t.Fatal(err)
	}
	span := end.UnixMilli() - now.UnixMilli()
	if n != UnlimitedAnnualSlices || dur != span || price != UnlimitedAnnualCentsPerSeat*10_000 || minStart != now.UnixMilli() || maxEnd != end.UnixMilli() {
		t.Fatalf("annual slices n=%d dur=%d price=%d window=%d..%d", n, dur, price, minStart, maxEnd)
	}
	afterSlice0 := now.Add(31 * 24 * time.Hour)
	if _, err := store.RevokeUnlimitedSubscriptionPayment(ctx, "evt_year_refund", "charge.refunded", "pi_year_1", UnlimitedRevokeReasonStripeRefund, afterSlice0); err != nil {
		t.Fatal(err)
	}
	var restored int64
	if err := store.db.QueryRowContext(ctx, `
SELECT COALESCE(SUM(c.idempotency_key = 'stripe:in_year_1:0'), 0), COALESCE(SUM(c.idempotency_key = 'stripe:in_year_1:1'), 0), COALESCE(SUM(r.restore_credits), 0)
  FROM plan_fee_revocations r JOIN plan_fee_charges c ON c.id = r.charge_id WHERE c.account_id = ?`, acct).Scan(&slice0Revoked, &laterRevoked, &restored); err != nil || slice0Revoked != 0 || laterRevoked != 1 || restored != 0 {
		t.Fatalf("slice revokes anchor=%d later=%d restored=%d err=%v", slice0Revoked, laterRevoked, restored, err)
	}
	laterEnd := afterSlice0.Add(365 * 24 * time.Hour)
	year.InvoiceID, year.PaymentIntentID, year.PeriodStartMs, year.PeriodEndMs = "in_year_2", "pi_year_2", afterSlice0.UnixMilli(), laterEnd.UnixMilli()
	st, err = store.MintUnlimitedSubscriptionInvoice(ctx, year, afterSlice0)
	var lateCharge, feeN int64
	if err != nil || st.Active || st.SubscriptionStatus != "canceled" || store.db.QueryRowContext(ctx, `SELECT charge_id FROM unlimited_subscription_invoices WHERE stripe_invoice_id = 'in_year_2'`).Scan(&lateCharge) != nil || lateCharge != 0 {
		t.Fatalf("post-revoke annual: %+v charge %d err=%v", st, lateCharge, err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM plan_fee_charges WHERE account_id = ?`, acct).Scan(&feeN); err != nil || feeN != UnlimitedAnnualSlices {
		t.Fatalf("fees after late annual invoice = %d err=%v", feeN, err)
	}
	if err := store.SetUnlimitedSubscriptionStatus(ctx, "sub_year_1", "active", false, 0, 0, 0, 0, afterSlice0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	st, err = store.GetUnlimitedStatus(ctx, acct, afterSlice0.Add(time.Minute))
	if err != nil || st.Active || st.SubscriptionStatus != "canceled" {
		t.Fatalf("revoked subscription rearmed: %+v %v", st, err)
	}
	trial := monthlyInvoice("in_t1", "sub_t1", "a_tw", "pi_t1", 1, now)
	trial.AmountCents, trial.SubStatus, trial.CheckoutMode = UnlimitedTrialFeeCents, "trialing", "trial"
	trial.PeriodEndMs, trial.TrialEndMs = now.Add(UnlimitedTrialDuration).UnixMilli(), now.Add(UnlimitedTrialDuration).UnixMilli()
	st, err = store.MintUnlimitedSubscriptionInvoice(ctx, trial, now)
	if err != nil || !st.Active || !st.TrialActive || st.TrialEndsUTC == "" {
		t.Fatalf("trial: %+v %v", st, err)
	}
	q1 := func(q string, args ...any) int64 {
		t.Helper()
		var n int64
		if store.db.QueryRowContext(ctx, q, args...).Scan(&n) != nil {
			t.Fatal(q)
		}
		return n
	}
	shared := trial
	shared.InvoiceID, shared.SubscriptionID, shared.AccountID, shared.PaymentIntentID = "in_tsh", "sub_tsh", "a_tsh", "pi_tsh"
	if _, err = store.MintUnlimitedSubscriptionInvoice(ctx, shared, now); err != nil || q1(`SELECT charge_id FROM unlimited_subscription_invoices WHERE stripe_invoice_id = ?`, "in_tsh") != 0 || q1(`SELECT COUNT(*) FROM plan_fee_charges WHERE account_id = ?`, "a_tsh") != 0 {
		t.Fatalf("shared customer: %v", err)
	}
	longTrial := trial
	longTrial.InvoiceID, longTrial.SubscriptionID, longTrial.AccountID, longTrial.CustomerID, longTrial.PaymentIntentID = "in_tl", "sub_tl", "a_tl", "cus_a_tl", "pi_tl"
	longTrial.PeriodEndMs, longTrial.TrialEndMs = now.Add(48*time.Hour).UnixMilli(), now.Add(48*time.Hour).UnixMilli()
	if _, err = store.MintUnlimitedSubscriptionInvoice(ctx, longTrial, now); err != nil || q1(`SELECT period_end_ms - period_start_ms FROM plan_fee_charges WHERE account_id = ?`, "a_tl") != int64(UnlimitedTrialDuration/time.Millisecond) {
		t.Fatalf("capped trial: %v", err)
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
		t.Fatalf("nongrant payment changed the live trial: %s", status)
	}
	if err = store.UpsertUnlimitedSubscription(ctx, UnlimitedSubscriptionWrite{
		AccountID: "a_ct", StripeSubscriptionID: "sub_ct", StripeCustomerID: "cus_ct", Mode: "trial", Agents: 1, Status: "canceled",
	}, now); err != nil {
		t.Fatal(err)
	}
	canceled := trial
	canceled.InvoiceID, canceled.SubscriptionID, canceled.AccountID, canceled.CustomerID, canceled.PaymentIntentID = "in_ct", "sub_ct", "a_ct", "cus_ct", "pi_ct"
	st, err = store.MintUnlimitedSubscriptionInvoice(ctx, canceled, now)
	if err != nil || st.Active || q1(`SELECT charge_id FROM unlimited_subscription_invoices WHERE stripe_invoice_id = ?`, "in_ct") != 0 {
		t.Fatalf("canceled trial: %+v %v", st, err)
	}
	cross := canceled
	cross.InvoiceID, cross.AccountID, cross.PaymentIntentID = "in_x", "a_x", "pi_x"
	if _, err = store.MintUnlimitedSubscriptionInvoice(ctx, cross, now); !errors.Is(err, ErrStripeCustomerMismatch) {
		t.Fatalf("cross-account: %v", err)
	}
}

func TestUnlimitedSeatSiblingAndBalanceSubscribeBlocked(t *testing.T) {
	store := openTestBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	const acct = "acct_seats"
	seedAdditionalPrepaidDeposit(t, store, acct, "dep-seats", 40_000_000, now)
	if _, err := store.MintUnlimitedSubscriptionInvoice(ctx, monthlyInvoice("in_seat_1", "sub_seat_1", acct, "pi_seat_1", 1, now), now); err != nil {
		t.Fatal(err)
	}
	st, err := store.SyncUnlimitedSubscriptionSeats(ctx, acct, "sub_seat_1", 2, now.Add(time.Minute))
	if err != nil || !st.Active || st.Agents != 2 || st.MaxConcurrentSlots != 4 {
		t.Fatalf("seat sibling: %+v %v", st, err)
	}
	var agents, price int64
	q := `SELECT agents, price_credits FROM plan_fee_charges WHERE account_id = ? AND funding = ? ORDER BY period_start_ms DESC, id DESC LIMIT 1`
	if err := store.db.QueryRowContext(ctx, q, acct, UnlimitedFundingStripe).Scan(&agents, &price); err != nil || agents != 2 || price != UnlimitedPriceFor(2) {
		t.Fatalf("winning sibling = %d %d err=%v", agents, price, err)
	}
	bal, err := store.PrepaidBalanceFor(ctx, acct)
	if err != nil || bal.PaidCredits != 40_000_000 || bal.USDCAvailable() != 40_000_000 {
		t.Fatalf("seat change changed PAYG balance: %+v", bal)
	}
	if _, err := store.SubscribeUnlimitedAgents(ctx, acct, 1, "", now.Add(2*time.Minute)); !errors.Is(err, ErrUnlimitedStripeSubscriptionActive) {
		t.Fatalf("balance subscribe during a live card subscription: %v", err)
	}
	st, err = store.SyncUnlimitedSubscriptionSeats(ctx, acct, "sub_seat_1", 1, now.Add(4*time.Minute))
	if err != nil || st.Agents != 1 || store.db.QueryRowContext(ctx, q, acct, UnlimitedFundingStripe).Scan(&agents, &price) != nil || agents != 1 || price != UnlimitedPriceFor(1) {
		t.Fatalf("toggled sibling = %d %d %+v %v", agents, price, st, err)
	}
}

func TestUnlimitedRevocationDisabledRollsBackAndSecondLiveStatus(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := enableUnlimitedSalesForTest(t, store)
	cfg.RevocationEnabled = false
	store.SetUnlimitedPlanConfig(cfg)
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	const acct = "acct_rev_off"
	if _, err := store.MintUnlimitedSubscriptionInvoice(ctx, monthlyInvoice("in_rev_off", "sub_rev_off", acct, "pi_rev_off", 1, now), now); err != nil {
		t.Fatal(err)
	}
	_, err := store.RevokeUnlimitedSubscriptionPayment(ctx, "evt_rev_off", "charge.refunded", "pi_rev_off", UnlimitedRevokeReasonStripeRefund, now.Add(time.Minute))
	var events int
	if !errors.Is(err, ErrUnlimitedRevocationDisabled) || store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM prepaid_stripe_events`).Scan(&events) != nil || events != 0 {
		t.Fatalf("revocation disabled: %v events=%d", err, events)
	}
}

func TestStripeOnlyOperatorRevokeReplayAndCancel(t *testing.T) {
	store := openTestBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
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
		t.Fatalf("status after operator revoke = %s err=%v", status, err)
	}
	in.RestoreCredits = true
	if _, err := store.RevokeUnlimited(ctx, in, now.Add(2*time.Minute)); !errors.Is(err, ErrPlanIdempotencyConflict) {
		t.Fatalf("different restore choice = %v", err)
	}
	in.RestoreCredits = false
	if _, err := store.RevokeUnlimited(ctx, in, now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
}

func TestLostDisputeCollectsPAYGWhenOnlyCardPeriodIsLive(t *testing.T) {
	store := openTestBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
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
		t.Fatalf("n=%d clawed=%d short=%d bal=%+v err=%v", n, clawed, short, bal, err)
	}
	if st, err := store.GetUnlimitedStatus(ctx, acct, now.Add(4*time.Minute)); err != nil || !st.Active {
		t.Fatalf("card period %+v %v", st, err)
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
