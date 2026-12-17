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
	st, err := store.MintUnlimitedSubscriptionInvoice(ctx, UnlimitedInvoiceInput{
		InvoiceID: "in_year_1", SubscriptionID: "sub_year_1", AccountID: acct, CustomerID: "cus_year_1",
		PaymentIntentID: "pi_year_1", AmountCents: UnlimitedAnnualCentsPerSeat, Agents: 1, SubStatus: "active",
		CheckoutMode: "annual", PeriodStartMs: now.UnixMilli(), PeriodEndMs: end.UnixMilli(),
	}, now)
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
	if err := store.db.QueryRowContext(ctx, `
SELECT COALESCE(SUM(c.idempotency_key = 'stripe:in_year_1:0'), 0), COALESCE(SUM(c.idempotency_key = 'stripe:in_year_1:1'), 0)
  FROM plan_fee_revocations r JOIN plan_fee_charges c ON c.id = r.charge_id WHERE c.account_id = ?`, acct).Scan(&slice0Revoked, &laterRevoked); err != nil || slice0Revoked != 0 || laterRevoked != 1 {
		t.Fatalf("slice revokes anchor=%d later=%d err=%v", slice0Revoked, laterRevoked, err)
	}
	laterEnd := afterSlice0.Add(365 * 24 * time.Hour)
	st, err = store.MintUnlimitedSubscriptionInvoice(ctx, UnlimitedInvoiceInput{
		InvoiceID: "in_year_2", SubscriptionID: "sub_year_1", AccountID: acct, CustomerID: "cus_year_1",
		PaymentIntentID: "pi_year_2", AmountCents: UnlimitedAnnualCentsPerSeat, Agents: 1, SubStatus: "active",
		CheckoutMode: "annual", PeriodStartMs: afterSlice0.UnixMilli(), PeriodEndMs: laterEnd.UnixMilli(),
	}, afterSlice0)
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
	trial := monthlyInvoice("in_trial_1", "sub_trial_1", "acct_trial_window", "pi_trial_1", 1, now)
	trial.AmountCents, trial.SubStatus, trial.CheckoutMode = UnlimitedTrialFeeCents, "trialing", "trial"
	trial.PeriodEndMs, trial.TrialEndMs = now.Add(UnlimitedTrialDuration).UnixMilli(), now.Add(UnlimitedTrialDuration).UnixMilli()
	st, err = store.MintUnlimitedSubscriptionInvoice(ctx, trial, now)
	if err != nil || !st.Active || !st.TrialActive || st.TrialEndsUTC == "" {
		t.Fatalf("trial mint: %+v %v", st, err)
	}
	var window int64
	shared := trial
	shared.InvoiceID, shared.SubscriptionID, shared.AccountID, shared.PaymentIntentID = "in_trial_shared", "sub_trial_shared", "acct_trial_shared", "pi_trial_shared"
	_, err = store.MintUnlimitedSubscriptionInvoice(ctx, shared, now)
	var used *UnlimitedTrialUsedError
	if !errors.As(err, &used) {
		t.Fatalf("shared customer trial = %v", err)
	}
	longTrial := trial
	longTrial.InvoiceID, longTrial.SubscriptionID, longTrial.AccountID, longTrial.CustomerID, longTrial.PaymentIntentID = "in_trial_long", "sub_trial_long", "acct_trial_long", "cus_acct_trial_long", "pi_trial_long"
	longTrial.PeriodEndMs, longTrial.TrialEndMs = now.Add(48*time.Hour).UnixMilli(), now.Add(48*time.Hour).UnixMilli()
	if _, err := store.MintUnlimitedSubscriptionInvoice(ctx, longTrial, now); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT period_end_ms - period_start_ms FROM plan_fee_charges WHERE account_id = 'acct_trial_long'`).Scan(&window); err != nil || window != int64(UnlimitedTrialDuration/time.Millisecond) {
		t.Fatalf("capped trial window = %d err=%v", window, err)
	}
	second := trial
	second.InvoiceID, second.PaymentIntentID = "in_trial_2", "pi_trial_2"
	_, err = store.MintUnlimitedSubscriptionInvoice(ctx, second, now.Add(time.Minute))
	if !errors.As(err, &used) || used.ExistingSubscriptionID != "sub_trial_1" {
		t.Fatalf("second trial = %v", err)
	}
	if err := store.UpsertUnlimitedSubscription(ctx, UnlimitedSubscriptionWrite{
		AccountID: "acct_canceled_trial", StripeSubscriptionID: "sub_canceled_trial", StripeCustomerID: "cus_canceled_trial", Mode: "trial", Agents: 1, Status: "canceled",
	}, now); err != nil {
		t.Fatal(err)
	}
	canceled := trial
	canceled.InvoiceID, canceled.SubscriptionID, canceled.AccountID = "in_canceled_trial", "sub_canceled_trial", "acct_canceled_trial"
	canceled.CustomerID, canceled.PaymentIntentID = "cus_canceled_trial", "pi_canceled_trial"
	st, err = store.MintUnlimitedSubscriptionInvoice(ctx, canceled, now)
	var chargeID int64
	if err != nil || st.Active || store.db.QueryRowContext(ctx, `SELECT charge_id FROM unlimited_subscription_invoices WHERE stripe_invoice_id = 'in_canceled_trial'`).Scan(&chargeID) != nil || chargeID != 0 {
		t.Fatalf("canceled trial: %+v charge %d err=%v", st, chargeID, err)
	}
	cross := canceled
	cross.InvoiceID, cross.AccountID, cross.PaymentIntentID = "in_cross_trial", "acct_other_trial", "pi_cross_trial"
	if _, err := store.MintUnlimitedSubscriptionInvoice(ctx, cross, now); !errors.Is(err, ErrStripeCustomerMismatch) {
		t.Fatalf("cross-account canceled invoice: %v", err)
	}
}

func TestUnlimitedSeatSiblingAndBalanceSubscribeBlocked(t *testing.T) {
	store := openTestBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	const acct = "acct_seats"
	seedAdditionalPrepaidDeposit(t, store, acct, "dep-seats", 40_000_000, now)
	before, err := store.PrepaidBalanceFor(ctx, acct)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MintUnlimitedSubscriptionInvoice(ctx, monthlyInvoice("in_seat_1", "sub_seat_1", acct, "pi_seat_1", 1, now), now); err != nil {
		t.Fatal(err)
	}
	st, err := store.SyncUnlimitedSubscriptionSeats(ctx, acct, "sub_seat_1", 2, now.Add(time.Minute))
	if err != nil || !st.Active || st.Agents != 2 || st.MaxConcurrentSlots != 4 {
		t.Fatalf("seat sibling: %+v %v", st, err)
	}
	var agents, price, feeRows int64
	q := `SELECT agents, price_credits FROM plan_fee_charges WHERE account_id = ? AND funding = ? ORDER BY period_start_ms DESC, id DESC LIMIT 1`
	if err := store.db.QueryRowContext(ctx, q, acct, UnlimitedFundingStripe).Scan(&agents, &price); err != nil || agents != 2 || price != UnlimitedPriceFor(2) {
		t.Fatalf("winning sibling = %d %d err=%v", agents, price, err)
	}
	after, err := store.PrepaidBalanceFor(ctx, acct)
	if err != nil || after.PaidCredits != before.PaidCredits || after.USDCAvailable() != before.USDCAvailable() {
		t.Fatalf("seat change changed PAYG balance: %+v -> %+v", before, after)
	}
	if _, err := store.SubscribeUnlimitedAgents(ctx, acct, 1, "", now.Add(2*time.Minute)); !errors.Is(err, ErrUnlimitedStripeSubscriptionActive) {
		t.Fatalf("balance subscribe during a live card subscription: %v", err)
	}
	if _, err := store.SyncUnlimitedSubscriptionSeats(ctx, acct, "sub_seat_1", 2, now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM plan_fee_charges WHERE account_id = ?`, acct).Scan(&feeRows); err != nil || feeRows != 2 {
		t.Fatalf("fee rows after seat replay = %d err=%v", feeRows, err)
	}
	st, err = store.SyncUnlimitedSubscriptionSeats(ctx, acct, "sub_seat_1", 1, now.Add(4*time.Minute))
	if err != nil || st.Agents != 1 || store.db.QueryRowContext(ctx, q, acct, UnlimitedFundingStripe).Scan(&agents, &price) != nil || agents != 1 || price != UnlimitedPriceFor(1) {
		t.Fatalf("toggled sibling = %d %d %+v %v", agents, price, st, err)
	}
}

func TestUnlimitedSubscriptionRefundAndDisputeRestoreNothing(t *testing.T) {
	store := openTestBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	const acct = "acct_revoke_card"
	if _, err := store.MintUnlimitedSubscriptionInvoice(ctx, monthlyInvoice("in_revoke_1", "sub_revoke_1", acct, "pi_revoke_1", 1, now), now); err != nil {
		t.Fatal(err)
	}
	res, err := store.RevokeUnlimitedSubscriptionPayment(ctx, "evt_revoke_1", "charge.refunded", "pi_revoke_1", UnlimitedRevokeReasonStripeRefund, now.Add(time.Minute))
	var restored int64
	var revokes int
	st, stErr := store.GetUnlimitedStatus(ctx, acct, now.Add(2*time.Minute))
	if err != nil || stErr != nil || !res.Handled || store.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(restore_credits), 0) FROM plan_fee_revocations WHERE account_id = ?`, acct).Scan(&revokes, &restored) != nil || revokes != 1 || restored != 0 || st.Active || st.SubscriptionStatus != "canceled" {
		t.Fatalf("refund %+v revokes=%d restored=%d %+v %v %v", res, revokes, restored, st, err, stErr)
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
	cfg.RevocationEnabled = true
	store.SetUnlimitedPlanConfig(cfg)
	if err := store.UpsertUnlimitedSubscription(ctx, UnlimitedSubscriptionWrite{
		AccountID: "acct_other_live", StripeSubscriptionID: "sub_other_live", Mode: "monthly", Agents: 1, Status: "active",
	}, now); err != nil {
		t.Fatal(err)
	}
	if err := store.UpsertUnlimitedSubscription(ctx, UnlimitedSubscriptionWrite{
		AccountID: "acct_other_live", StripeSubscriptionID: "sub_other_old", Mode: "monthly", Agents: 1, Status: "canceled",
	}, now); err != nil {
		t.Fatal(err)
	}
	err = store.SetUnlimitedSubscriptionStatus(ctx, "sub_other_old", "active", false, 0, 0, 0, 0, now.Add(time.Minute))
	if !errors.Is(err, ErrUnlimitedStripeSubscriptionActive) {
		t.Fatalf("revive a second live subscription: %v", err)
	}
}

func TestPAYGRefundLeavesStripeFundedPeriod(t *testing.T) {
	store := openTestBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	const acct = "acct_payg_refund"
	deposit := UnlimitedPriceFor(1) + 1_000_000
	if _, err := store.BindStripeCustomer(ctx, acct, "cus_payg_refund", now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreditStripeDeposit(ctx, StripeDepositInput{
		EventID: "evt_payg_dep", EventType: "payment_intent.succeeded", PaymentIntentID: "pi_payg_dep",
		AccountID: acct, StripeCustomerID: "cus_payg_refund", AmountCredits: deposit,
	}, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SubscribeUnlimitedAgents(ctx, acct, 1, "idem_payg_plan", now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MintUnlimitedSubscriptionInvoice(ctx, monthlyInvoice("in_payg_card", "sub_payg_card", acct, "pi_payg_card", 1, now), now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyStripeRefund(ctx, "evt_payg_refund", "pi_payg_dep", deposit, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	var stripeRevokes, balanceRevokes int
	if err := store.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(c.funding='stripe_subscription'),0), COALESCE(SUM(c.funding='balance'),0) FROM plan_fee_revocations r JOIN plan_fee_charges c ON c.id=r.charge_id WHERE r.account_id=?`, acct).Scan(&stripeRevokes, &balanceRevokes); err != nil || stripeRevokes != 0 || balanceRevokes != 1 {
		t.Fatalf("revocations stripe=%d balance=%d err=%v", stripeRevokes, balanceRevokes, err)
	}
	st, err := store.GetUnlimitedStatus(ctx, acct, now.Add(time.Minute))
	if err != nil || !st.Active || st.SubscriptionStatus != "active" {
		t.Fatalf("stripe period after PAYG refund: %+v %v", st, err)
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
