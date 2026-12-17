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

func TestUnlimitedStripeInvoiceKeepsPrepaidBalance(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := enableUnlimitedSalesForTest(t, store)
	cfg.TrialEnabled = true
	store.SetUnlimitedPlanConfig(cfg)
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	const acct = "acct_stripe_month"
	seedAdditionalPrepaidDeposit(t, store, acct, "dep-stripe-month", 10_000_000, now)
	before, err := store.PrepaidBalanceFor(ctx, acct)
	if err != nil {
		t.Fatal(err)
	}
	headroom := cryptoHeadroomForTest(t, store, acct)
	st, err := store.MintUnlimitedSubscriptionInvoice(ctx, monthlyInvoice("in_month_1", "sub_month_1", acct, "pi_month_1", 1, now), now)
	if err != nil || !st.Active || st.Agents != 1 || st.SubscriptionStatus != "active" || st.CancelAtPeriodEnd || st.TrialActive || !st.TrialEligible {
		t.Fatalf("monthly mint: %+v %v", st, err)
	}
	after, err := store.PrepaidBalanceFor(ctx, acct)
	if err != nil || after.PaidCredits != before.PaidCredits || after.USDCAvailable() != before.USDCAvailable() || cryptoHeadroomForTest(t, store, acct) != headroom {
		t.Fatalf("stripe fee changed prepaid balance: %+v -> %+v", before, after)
	}
	var funding string
	var price, fees int64
	if err := store.db.QueryRowContext(ctx, `SELECT funding, price_credits FROM plan_fee_charges WHERE account_id = ?`, acct).Scan(&funding, &price); err != nil || funding != UnlimitedFundingStripe || price != UnlimitedMonthlyCentsPerSeat*10_000 {
		t.Fatalf("fee = %s %d err=%v", funding, price, err)
	}
	if compatFloorForTest(t, store) != billingCompatContractUnlimitedSubscriptions {
		t.Fatal("stripe mint did not raise the compat floor")
	}
	if _, err := store.MintUnlimitedSubscriptionInvoice(ctx, monthlyInvoice("in_month_1", "sub_month_1", acct, "pi_month_1", 1, now), now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	update := monthlyInvoice("in_month_update", "sub_month_1", acct, "pi_month_update", 1, now)
	update.BillingReason, update.AmountCents = "subscription_update", 500
	if _, err := store.MintUnlimitedSubscriptionInvoice(ctx, update, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	bad := monthlyInvoice("in_bad_amount", "sub_bad", "acct_bad_amount", "pi_bad", 1, now)
	bad.AmountCents = 2499
	if _, err := store.MintUnlimitedSubscriptionInvoice(ctx, bad, now); !errors.Is(err, ErrUnlimitedInvoiceAmount) {
		t.Fatalf("amount mismatch: %v", err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM plan_fee_charges WHERE account_id = ?`, acct).Scan(&fees); err != nil || fees != 1 {
		t.Fatalf("fee rows = %d err=%v", fees, err)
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
	if err != nil || !st.Active || st.Agents != 1 {
		t.Fatalf("annual mint: %+v %v", st, err)
	}
	var n int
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
	trial := monthlyInvoice("in_trial_1", "sub_trial_1", "acct_trial_window", "pi_trial_1", 1, now)
	trial.AmountCents, trial.SubStatus, trial.CheckoutMode = UnlimitedTrialFeeCents, "trialing", "trial"
	trial.PeriodEndMs, trial.TrialEndMs = now.Add(UnlimitedTrialDuration).UnixMilli(), now.Add(UnlimitedTrialDuration).UnixMilli()
	st, err = store.MintUnlimitedSubscriptionInvoice(ctx, trial, now)
	if err != nil || !st.Active || !st.TrialActive || st.TrialEndsUTC == "" {
		t.Fatalf("trial mint: %+v %v", st, err)
	}
	var window int64
	if err := store.db.QueryRowContext(ctx, `SELECT period_end_ms - period_start_ms FROM plan_fee_charges WHERE account_id = 'acct_trial_window'`).Scan(&window); err != nil || window != int64(UnlimitedTrialDuration/time.Millisecond) {
		t.Fatalf("trial window = %d err=%v", window, err)
	}
	longTrial := trial
	longTrial.InvoiceID, longTrial.SubscriptionID, longTrial.AccountID, longTrial.PaymentIntentID = "in_trial_long", "sub_trial_long", "acct_trial_long", "pi_trial_long"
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
	var used *UnlimitedTrialUsedError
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
	var agents, price int64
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
	var feeRows int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM plan_fee_charges WHERE account_id = ?`, acct).Scan(&feeRows); err != nil || feeRows != 2 {
		t.Fatalf("fee rows after seat replay = %d err=%v", feeRows, err)
	}
	st, err = store.SyncUnlimitedSubscriptionSeats(ctx, acct, "sub_seat_1", 1, now.Add(4*time.Minute))
	if err != nil || st.Agents != 1 {
		t.Fatalf("seat toggle back to 1: %+v %v", st, err)
	}
	if err := store.db.QueryRowContext(ctx, q, acct, UnlimitedFundingStripe).Scan(&agents, &price); err != nil || agents != 1 || price != UnlimitedPriceFor(1) {
		t.Fatalf("toggled sibling = %d %d err=%v", agents, price, err)
	}
}

func TestUnlimitedSubscriptionRefundAndDisputeRestoreNothing(t *testing.T) {
	store := openTestBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	const acct = "acct_revoke_card"
	seedAdditionalPrepaidDeposit(t, store, acct, "dep-revoke", 8_000_000, now)
	before, err := store.PrepaidBalanceFor(ctx, acct)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.MintUnlimitedSubscriptionInvoice(ctx, monthlyInvoice("in_revoke_1", "sub_revoke_1", acct, "pi_revoke_1", 1, now), now); err != nil {
		t.Fatal(err)
	}
	res, err := store.RevokeUnlimitedSubscriptionPayment(ctx, "evt_revoke_1", "charge.refunded", "pi_revoke_1", UnlimitedRevokeReasonStripeRefund, now.Add(time.Minute))
	if err != nil || !res.Handled || res.AccountID != acct || res.SubscriptionID != "sub_revoke_1" {
		t.Fatalf("refund = %+v %v", res, err)
	}
	var restored int64
	var revokes int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(restore_credits), 0) FROM plan_fee_revocations WHERE account_id = ?`, acct).Scan(&revokes, &restored); err != nil || revokes != 1 || restored != 0 {
		t.Fatalf("refund revocations = %d restored %d err=%v", revokes, restored, err)
	}
	st, err := store.GetUnlimitedStatus(ctx, acct, now.Add(2*time.Minute))
	after, balErr := store.PrepaidBalanceFor(ctx, acct)
	if err != nil || balErr != nil || st.Active || st.SubscriptionStatus != "canceled" || after.PaidCredits != before.PaidCredits || after.USDCAvailable() != before.USDCAvailable() {
		t.Fatalf("after refund: %+v %+v %v %v", st, after, err, balErr)
	}
	if _, err := store.RevokeUnlimitedSubscriptionPayment(ctx, "evt_revoke_1", "charge.refunded", "pi_revoke_1", UnlimitedRevokeReasonStripeRefund, now.Add(3*time.Minute)); err != nil {
		t.Fatal(err)
	}
	late := monthlyInvoice("in_revoke_2", "sub_revoke_1", acct, "pi_revoke_2", 1, now.Add(31*24*time.Hour))
	st, err = store.MintUnlimitedSubscriptionInvoice(ctx, late, now.Add(4*time.Minute))
	var lateCharge, fees int64
	if err != nil || st.Active || st.SubscriptionStatus != "canceled" || store.db.QueryRowContext(ctx, `SELECT charge_id FROM unlimited_subscription_invoices WHERE stripe_invoice_id = 'in_revoke_2'`).Scan(&lateCharge) != nil || lateCharge != 0 {
		t.Fatalf("post-revoke invoice: %+v charge %d err=%v", st, lateCharge, err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM plan_fee_charges WHERE account_id = ?`, acct).Scan(&fees); err != nil || fees != 1 || store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM plan_fee_revocations WHERE account_id = ?`, acct).Scan(&revokes) != nil || revokes != 1 {
		t.Fatalf("fees=%d revocations=%d err=%v", fees, revokes, err)
	}
	const disputeAcct = "acct_dispute_card"
	if _, err := store.MintUnlimitedSubscriptionInvoice(ctx, monthlyInvoice("in_dispute_1", "sub_dispute_1", disputeAcct, "pi_dispute_1", 1, now), now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordUnlimitedSubscriptionDispute(ctx, "evt_dispute_1", "dp_dispute_1", "pi_dispute_1", UnlimitedMonthlyCentsPerSeat*10_000, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	bal, err := store.PrepaidBalanceFor(ctx, disputeAcct)
	if err != nil || bal.PaidCredits != 0 || store.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(restore_credits), 0) FROM plan_fee_revocations WHERE account_id = ?`, disputeAcct).Scan(&restored) != nil || restored != 0 {
		t.Fatalf("dispute paid=%+v restored=%d err=%v", bal, restored, err)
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
	st, err := store.GetUnlimitedStatus(ctx, acct, now.Add(time.Minute))
	if err != nil || !st.Active || st.SubscriptionStatus != "active" {
		t.Fatalf("disabled revocation changed status: %+v %v", st, err)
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
	if err := store.db.QueryRowContext(ctx, `
SELECT COALESCE(SUM(CASE WHEN c.funding = 'stripe_subscription' THEN 1 ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN c.funding = 'balance' THEN 1 ELSE 0 END), 0)
  FROM plan_fee_revocations r JOIN plan_fee_charges c ON c.id = r.charge_id
 WHERE r.account_id = ?`, acct).Scan(&stripeRevokes, &balanceRevokes); err != nil || stripeRevokes != 0 || balanceRevokes != 1 {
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
