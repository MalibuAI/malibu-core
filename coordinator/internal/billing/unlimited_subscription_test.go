package billing

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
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

func TestUnlimitedRedirectAndConsent(t *testing.T) {
	cfg := config.DefaultUnlimitedPlanConfig()
	if !cfg.AllowsRedirectURL("https://malibu.tech/console/balance/?x=1") {
		t.Fatal("default origin must allow the console balance URL")
	}
	for _, raw := range []string{
		"javascript:alert(1)",
		"https://user:pass@malibu.tech/console/balance/",
		"https://evilmalibu.tech/console/balance/",
		"http://malibu.tech/console/balance/",
		"https://malibu.tech:8443/console/balance/",
		"https://malibu.tech/console /balance/",
	} {
		if cfg.AllowsRedirectURL(raw) {
			t.Fatalf("rejected URL was allowed: %q", raw)
		}
	}
	if !ValidUnlimitedAttribution("", "") || !ValidUnlimitedAttribution("vs-page", "ref_1") {
		t.Fatal("empty and allowlisted attribution must pass")
	}
	if ValidUnlimitedAttribution("has space", "") || ValidUnlimitedAttribution("", "ref/path") {
		t.Fatal("attribution outside the pattern must fail")
	}
	trial := UnlimitedCheckoutConsent("trial")
	if trial == "" || len(trial) < 40 {
		t.Fatal("trial consent must disclose the charge and the renewal")
	}
}

func TestUnlimitedTrialClaimDoesNotRaiseFloorOnConflict(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	if f := compatFloorForTest(t, store); f != billingCompatContractEvidenceRetention {
		t.Fatalf("empty unlimited tables floor = %d, want %d", f, billingCompatContractEvidenceRetention)
	}
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO unlimited_trial_fingerprints (account_id, stripe_customer_id, card_fingerprint, created_at_utc)
VALUES ('acct_trial_a', 'cus_trial_a', 'fp_trial_a', ?)`, now.Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	claim, err := store.ClaimUnlimitedTrial(ctx, "acct_trial_b", "cus_trial_b", "fp_trial_a", now)
	if err != nil || claim != UnlimitedTrialConflict {
		t.Fatalf("card conflict = %v %v", claim, err)
	}
	claim, err = store.ClaimUnlimitedTrial(ctx, "acct_trial_c", "cus_trial_a", "fp_other", now)
	if err != nil || claim != UnlimitedTrialConflict {
		t.Fatalf("customer conflict = %v %v", claim, err)
	}
	if f := compatFloorForTest(t, store); f != billingCompatContractEvidenceRetention {
		t.Fatalf("conflict must not raise the compat floor, got %d", f)
	}
	var rows int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM unlimited_trial_fingerprints`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("fingerprint rows = %d err=%v", rows, err)
	}
	claim, err = store.ClaimUnlimitedTrial(ctx, "acct_trial_d", "", "", now)
	if err != nil || claim != UnlimitedTrialNew {
		t.Fatalf("new trial = %v %v", claim, err)
	}
	if f := compatFloorForTest(t, store); f != billingCompatContractUnlimitedSubscriptions {
		t.Fatalf("floor after insert = %d, want %d", f, billingCompatContractUnlimitedSubscriptions)
	}
	claim, err = store.ClaimUnlimitedTrial(ctx, "acct_trial_d", "cus_trial_d", "fp_trial_d", now)
	if err != nil || claim != UnlimitedTrialReplay {
		t.Fatalf("replay = %v %v", claim, err)
	}
	var customer, card string
	if err := store.db.QueryRowContext(ctx, `
SELECT stripe_customer_id, card_fingerprint FROM unlimited_trial_fingerprints WHERE account_id = 'acct_trial_d'`).Scan(&customer, &card); err != nil {
		t.Fatal(err)
	}
	if customer != "cus_trial_d" || card != "fp_trial_d" {
		t.Fatalf("replay fill = %s %s", customer, card)
	}
}

func TestUnlimitedStripeInvoiceKeepsPrepaidBalance(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := enableUnlimitedSalesForTest(t, store)
	cfg.TrialEnabled = true
	cfg.AnnualEnabled = true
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
	if err != nil || !st.Active || st.Agents != 1 || st.SubscriptionStatus != "active" || st.CancelAtPeriodEnd || st.TrialActive {
		t.Fatalf("monthly mint: %+v %v", st, err)
	}
	if !st.TrialEligible {
		t.Fatal("trial flag on and no fingerprint must stay eligible")
	}
	after, err := store.PrepaidBalanceFor(ctx, acct)
	if err != nil {
		t.Fatal(err)
	}
	if after.PaidCredits != before.PaidCredits || after.USDCAvailable() != before.USDCAvailable() || cryptoHeadroomForTest(t, store, acct) != headroom {
		t.Fatalf("stripe fee changed prepaid balance: before=%+v after=%+v headroom %d -> %d", before, after, headroom, cryptoHeadroomForTest(t, store, acct))
	}
	var funding string
	var price int64
	if err := store.db.QueryRowContext(ctx, `
SELECT funding, price_credits FROM plan_fee_charges WHERE account_id = ?`, acct).Scan(&funding, &price); err != nil {
		t.Fatal(err)
	}
	if funding != UnlimitedFundingStripe || price != UnlimitedMonthlyCentsPerSeat*10_000 {
		t.Fatalf("fee = %s %d", funding, price)
	}
	if f := compatFloorForTest(t, store); f != billingCompatContractUnlimitedSubscriptions {
		t.Fatalf("stripe mint floor = %d, want %d", f, billingCompatContractUnlimitedSubscriptions)
	}
	again, err := store.MintUnlimitedSubscriptionInvoice(ctx, monthlyInvoice("in_month_1", "sub_month_1", acct, "pi_month_1", 1, now), now.Add(time.Minute))
	if err != nil || !again.Active {
		t.Fatalf("idempotent mint: %+v %v", again, err)
	}
	var fees int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM plan_fee_charges WHERE account_id = ?`, acct).Scan(&fees); err != nil || fees != 1 {
		t.Fatalf("fee rows after replay = %d err=%v", fees, err)
	}

	update := monthlyInvoice("in_month_update", "sub_month_1", acct, "pi_month_update", 1, now)
	update.BillingReason = "subscription_update"
	update.AmountCents = 500
	if _, err := store.MintUnlimitedSubscriptionInvoice(ctx, update, now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM plan_fee_charges WHERE account_id = ?`, acct).Scan(&fees); err != nil || fees != 1 {
		t.Fatalf("subscription_update fee rows = %d err=%v", fees, err)
	}

	bad := monthlyInvoice("in_bad_amount", "sub_bad", "acct_bad_amount", "pi_bad", 1, now)
	bad.AmountCents = 2499
	if _, err := store.MintUnlimitedSubscriptionInvoice(ctx, bad, now); !errors.Is(err, ErrUnlimitedInvoiceAmount) {
		t.Fatalf("amount mismatch: %v", err)
	}
}

func TestUnlimitedAnnualSlicesAndTrialWindow(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := enableUnlimitedSalesForTest(t, store)
	cfg.AnnualEnabled = true
	cfg.TrialEnabled = true
	store.SetUnlimitedPlanConfig(cfg)
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	const acct = "acct_annual"
	end := now.Add(365 * 24 * time.Hour)
	in := UnlimitedInvoiceInput{
		InvoiceID: "in_year_1", SubscriptionID: "sub_year_1", AccountID: acct, CustomerID: "cus_year_1",
		PaymentIntentID: "pi_year_1", AmountCents: UnlimitedAnnualCentsPerSeat, Agents: 1,
		SubStatus: "active", CheckoutMode: "annual", PeriodStartMs: now.UnixMilli(), PeriodEndMs: end.UnixMilli(),
	}
	st, err := store.MintUnlimitedSubscriptionInvoice(ctx, in, now)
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
	if n != UnlimitedAnnualSlices || dur != end.UnixMilli()-now.UnixMilli() || price != UnlimitedAnnualCentsPerSeat*10_000 || minStart != now.UnixMilli() || maxEnd != end.UnixMilli() {
		t.Fatalf("annual slices n=%d dur=%d price=%d window=%d..%d", n, dur, price, minStart, maxEnd)
	}

	const trialAcct = "acct_trial_window"
	trialEnd := now.Add(UnlimitedTrialDuration)
	trial := UnlimitedInvoiceInput{
		InvoiceID: "in_trial_1", SubscriptionID: "sub_trial_1", AccountID: trialAcct, CustomerID: "cus_trial_1",
		PaymentIntentID: "pi_trial_1", AmountCents: UnlimitedTrialFeeCents, Agents: 1,
		SubStatus: "trialing", CheckoutMode: "trial", PeriodStartMs: now.UnixMilli(), PeriodEndMs: trialEnd.UnixMilli(),
		TrialEndMs: trialEnd.UnixMilli(),
	}
	st, err = store.MintUnlimitedSubscriptionInvoice(ctx, trial, now)
	if err != nil || !st.Active || !st.TrialActive || st.TrialEndsUTC == "" {
		t.Fatalf("trial mint: %+v %v", st, err)
	}
	var gotStart, gotEnd int64
	if err := store.db.QueryRowContext(ctx, `
SELECT period_start_ms, period_end_ms FROM plan_fee_charges WHERE account_id = ?`, trialAcct).Scan(&gotStart, &gotEnd); err != nil {
		t.Fatal(err)
	}
	if gotEnd-gotStart != int64(UnlimitedTrialDuration/time.Millisecond) {
		t.Fatalf("trial window = %d ms", gotEnd-gotStart)
	}
	second := trial
	second.InvoiceID = "in_trial_2"
	second.PaymentIntentID = "pi_trial_2"
	_, err = store.MintUnlimitedSubscriptionInvoice(ctx, second, now.Add(time.Minute))
	var used *UnlimitedTrialUsedError
	if !errors.As(err, &used) || used.ExistingSubscriptionID != "sub_trial_1" {
		t.Fatalf("second trial = %v", err)
	}

	if err := store.UpsertUnlimitedSubscription(ctx, UnlimitedSubscriptionWrite{
		AccountID: "acct_canceled_trial", StripeSubscriptionID: "sub_canceled_trial", StripeCustomerID: "cus_canceled_trial",
		Mode: "trial", Agents: 1, Status: "canceled",
	}, now); err != nil {
		t.Fatal(err)
	}
	canceled := trial
	canceled.InvoiceID = "in_canceled_trial"
	canceled.SubscriptionID = "sub_canceled_trial"
	canceled.AccountID = "acct_canceled_trial"
	canceled.CustomerID = "cus_canceled_trial"
	canceled.PaymentIntentID = "pi_canceled_trial"
	st, err = store.MintUnlimitedSubscriptionInvoice(ctx, canceled, now)
	if err != nil || st.Active {
		t.Fatalf("canceled trial must not grant a period: %+v %v", st, err)
	}
	var chargeID int64
	if err := store.db.QueryRowContext(ctx, `
SELECT charge_id FROM unlimited_subscription_invoices WHERE stripe_invoice_id = 'in_canceled_trial'`).Scan(&chargeID); err != nil || chargeID != 0 {
		t.Fatalf("canceled trial charge_id = %d err=%v", chargeID, err)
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
	var topAgents, topPrice int64
	if err := store.db.QueryRowContext(ctx, `
SELECT agents, price_credits FROM plan_fee_charges
 WHERE account_id = ? AND funding = ? AND period_end_ms > ?
 ORDER BY period_start_ms DESC, id DESC LIMIT 1`, acct, UnlimitedFundingStripe, now.UnixMilli()).Scan(&topAgents, &topPrice); err != nil {
		t.Fatal(err)
	}
	if topAgents != 2 || topPrice != UnlimitedPriceFor(2) {
		t.Fatalf("winning sibling = agents %d price %d", topAgents, topPrice)
	}
	after, err := store.PrepaidBalanceFor(ctx, acct)
	if err != nil || after.PaidCredits != before.PaidCredits || after.USDCAvailable() != before.USDCAvailable() {
		t.Fatalf("seat change changed PAYG balance: before=%+v after=%+v err=%v", before, after, err)
	}
	if _, err := store.SubscribeUnlimitedAgents(ctx, acct, 1, "", now.Add(2*time.Minute)); !errors.Is(err, ErrUnlimitedStripeSubscriptionActive) {
		t.Fatalf("balance subscribe during a live card subscription: %v", err)
	}
	st, err = store.SyncUnlimitedSubscriptionSeats(ctx, acct, "sub_seat_1", 2, now.Add(3*time.Minute))
	if err != nil || st.Agents != 2 {
		t.Fatalf("seat replay: %+v %v", st, err)
	}
	var feeRows int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM plan_fee_charges WHERE account_id = ?`, acct).Scan(&feeRows); err != nil || feeRows != 2 {
		t.Fatalf("fee rows after seat replay = %d err=%v", feeRows, err)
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
	unknown, err := store.RevokeUnlimitedSubscriptionPayment(ctx, "evt_unknown", "charge.refunded", "pi_unknown", UnlimitedRevokeReasonStripeRefund, now.Add(time.Minute))
	if err != nil || unknown.Handled {
		t.Fatalf("unknown payment = %+v %v", unknown, err)
	}
	res, err := store.RevokeUnlimitedSubscriptionPayment(ctx, "evt_revoke_1", "charge.refunded", "pi_revoke_1", UnlimitedRevokeReasonStripeRefund, now.Add(time.Minute))
	if err != nil || !res.Handled || res.AccountID != acct || res.SubscriptionID != "sub_revoke_1" {
		t.Fatalf("refund = %+v %v", res, err)
	}
	var restored int64
	var revokes int
	if err := store.db.QueryRowContext(ctx, `
SELECT COUNT(*), COALESCE(SUM(restore_credits), 0) FROM plan_fee_revocations WHERE account_id = ?`, acct).Scan(&revokes, &restored); err != nil {
		t.Fatal(err)
	}
	if revokes != 1 || restored != 0 {
		t.Fatalf("refund revocations = %d restored %d", revokes, restored)
	}
	st, err := store.GetUnlimitedStatus(ctx, acct, now.Add(2*time.Minute))
	if err != nil || st.Active || st.SubscriptionStatus != "canceled" {
		t.Fatalf("after refund: %+v %v", st, err)
	}
	after, err := store.PrepaidBalanceFor(ctx, acct)
	if err != nil || after.PaidCredits != before.PaidCredits || after.USDCAvailable() != before.USDCAvailable() {
		t.Fatalf("refund changed PAYG: before=%+v after=%+v err=%v", before, after, err)
	}
	replay, err := store.RevokeUnlimitedSubscriptionPayment(ctx, "evt_revoke_1", "charge.refunded", "pi_revoke_1", UnlimitedRevokeReasonStripeRefund, now.Add(3*time.Minute))
	if err != nil || !replay.Handled {
		t.Fatalf("refund replay = %+v %v", replay, err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM plan_fee_revocations WHERE account_id = ?`, acct).Scan(&revokes); err != nil || revokes != 1 {
		t.Fatalf("revocations after replay = %d err=%v", revokes, err)
	}

	const disputeAcct = "acct_dispute_card"
	if _, err := store.MintUnlimitedSubscriptionInvoice(ctx, monthlyInvoice("in_dispute_1", "sub_dispute_1", disputeAcct, "pi_dispute_1", 1, now), now); err != nil {
		t.Fatal(err)
	}
	dres, err := store.RecordUnlimitedSubscriptionDispute(ctx, "evt_dispute_1", "dp_dispute_1", "pi_dispute_1", UnlimitedMonthlyCentsPerSeat*10_000, now.Add(time.Minute))
	if err != nil || !dres.Handled {
		t.Fatalf("dispute = %+v %v", dres, err)
	}
	var clawed, short int64
	var status string
	if err := store.db.QueryRowContext(ctx, `
SELECT clawed_back_credits, shortfall_credits, status FROM prepaid_stripe_disputes WHERE dispute_id = 'dp_dispute_1'`).Scan(&clawed, &short, &status); err != nil {
		t.Fatal(err)
	}
	if clawed != 0 || short != 0 || status != "open" {
		t.Fatalf("dispute ledger = %d %d %s", clawed, short, status)
	}
	var frozen int
	if err := store.db.QueryRowContext(ctx, `
SELECT dispute_frozen FROM prepaid_stripe_customers WHERE account_id = ?`, disputeAcct).Scan(&frozen); err != nil || frozen != 1 {
		t.Fatalf("dispute frozen = %d err=%v", frozen, err)
	}
	if err := store.db.QueryRowContext(ctx, `
SELECT COALESCE(SUM(restore_credits), 0) FROM plan_fee_revocations WHERE account_id = ?`, disputeAcct).Scan(&restored); err != nil || restored != 0 {
		t.Fatalf("dispute restore = %d err=%v", restored, err)
	}
	bal, err := store.PrepaidBalanceFor(ctx, disputeAcct)
	if err != nil || bal.PaidCredits != 0 {
		t.Fatalf("dispute paid_credits = %+v %v", bal, err)
	}
}

func TestUnlimitedCheckoutGates(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	if err := store.ValidateUnlimitedCheckout(ctx, "acct_gate", "", "trial", 1, now); !errors.Is(err, ErrUnlimitedTrialDisabled) {
		t.Fatalf("trial disabled: %v", err)
	}
	if err := store.ValidateUnlimitedCheckout(ctx, "acct_gate", "", "annual", 1, now); !errors.Is(err, ErrUnlimitedAnnualDisabled) {
		t.Fatalf("annual disabled: %v", err)
	}
	cfg.TrialEnabled = true
	store.SetUnlimitedPlanConfig(cfg)
	st, err := store.GetUnlimitedStatus(ctx, "acct_gate", now)
	if err != nil || !st.TrialEligible {
		t.Fatalf("reload trial flag: %+v %v", st, err)
	}
	if err := store.ValidateUnlimitedCheckout(ctx, "acct_gate", "", "trial", 1, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ClaimUnlimitedTrial(ctx, "acct_gate", "cus_gate", "fp_gate", now); err != nil {
		t.Fatal(err)
	}
	if err := store.ValidateUnlimitedCheckout(ctx, "acct_gate", "cus_gate", "trial", 1, now); !errors.Is(err, ErrUnlimitedTrialUsed) {
		t.Fatalf("trial used: %v", err)
	}
	if _, err := store.MintUnlimitedSubscriptionInvoice(ctx, monthlyInvoice("in_gate", "sub_gate", "acct_live", "pi_gate", 1, now), now); err != nil {
		t.Fatal(err)
	}
	if err := store.ValidateUnlimitedCheckout(ctx, "acct_live", "cus_live", "monthly", 1, now); !errors.Is(err, ErrUnlimitedStripeSubscriptionActive) {
		t.Fatalf("second checkout: %v", err)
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
