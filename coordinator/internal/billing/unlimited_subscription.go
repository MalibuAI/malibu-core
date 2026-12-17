package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

const (
	UnlimitedFundingBalance = "balance"
	UnlimitedFundingStripe  = "stripe_subscription"

	UnlimitedTrialFeeCents       int64 = 100
	UnlimitedMonthlyCentsPerSeat int64 = 2500
	UnlimitedAnnualCentsPerSeat  int64 = 25000
	UnlimitedTrialDuration             = 24 * time.Hour
	UnlimitedAnnualSlices              = 12

	unlimitedLiveStatusSQL = `'incomplete','trialing','active','past_due','unpaid','paused'`
	unlimitedDayMs         = int64(24 * time.Hour / time.Millisecond)
)

var (
	unlimitedAccountIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)
	unlimitedSrcPattern       = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,48}$`)
	unlimitedReferralPattern  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	unlimitedStripeIDPattern  = regexp.MustCompile(`^[A-Za-z0-9_]{1,255}$`)
)

type UnlimitedSubscriptionWrite struct {
	AccountID            string
	StripeSubscriptionID string
	StripeCustomerID     string
	Mode                 string
	Agents               int
	Status               string
	TrialEndMs           int64
	PeriodStartMs        int64
	PeriodEndMs          int64
	CancelAtPeriodEnd    bool
	Src                  string
	ReferralCode         string
}

type UnlimitedInvoiceInput struct {
	InvoiceID       string
	SubscriptionID  string
	AccountID       string
	CustomerID      string
	PaymentIntentID string
	CardFingerprint string
	AmountCents     int64
	Agents          int
	SubStatus       string
	CheckoutMode    string
	BillingReason   string
	PeriodStartMs   int64
	PeriodEndMs     int64
	TrialEndMs      int64
}

type UnlimitedRevokeResult struct {
	AccountID      string
	SubscriptionID string
	Handled        bool
}

func ValidUnlimitedAttribution(src, referral string) bool {
	if src != "" && !unlimitedSrcPattern.MatchString(src) {
		return false
	}
	if referral != "" && !unlimitedReferralPattern.MatchString(referral) {
		return false
	}
	return true
}

func ClassifyUnlimitedInvoice(amountCents int64, agents int, subStatus, checkoutMode string) (string, bool) {
	if agents < 1 || agents > UnlimitedMaxAgents || amountCents <= 0 {
		return "", false
	}
	if amountCents == UnlimitedMonthlyCentsPerSeat*int64(agents) {
		return "monthly", true
	}
	if amountCents == UnlimitedAnnualCentsPerSeat*int64(agents) {
		return "annual", true
	}
	if amountCents == UnlimitedTrialFeeCents {
		status := strings.ToLower(trim(subStatus))
		mode := strings.ToLower(trim(checkoutMode))
		if status == "trialing" || mode == "trial" {
			return "trial", true
		}
	}
	return "", false
}

func unlimitedInvoicePeriodOK(kind string, start, end int64) bool {
	if start <= 0 || end <= start {
		return false
	}
	dur := end - start
	switch kind {
	case "trial":
		return dur >= int64(time.Hour/time.Millisecond) && dur <= int64((UnlimitedTrialDuration+5*time.Minute)/time.Millisecond)
	case "monthly":
		return dur >= 27*unlimitedDayMs && dur <= 32*unlimitedDayMs
	case "annual":
		return dur >= 300*unlimitedDayMs && dur <= 380*unlimitedDayMs
	default:
		return false
	}
}

func isSQLiteUnique(err error) bool { return isSQLiteUniqueConstraint(err) }

func noRows(err error) bool { return errors.Is(err, sql.ErrNoRows) }

func trim(s string) string { return strings.TrimSpace(s) }

func uErr(op string, err error) error { return fmt.Errorf("unlimited plan: %s: %w", op, err) }

func utcNow(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now().UTC()
	}
	return t.UTC()
}

func unlimitedStatusIsLive(status string) bool {
	switch status {
	case "incomplete", "trialing", "active", "past_due", "unpaid", "paused":
		return true
	default:
		return false
	}
}

func refuseOtherLiveUnlimitedSubscriptionTx(ctx context.Context, conn *sql.Conn, accountID, subscriptionID, status string) error {
	if !unlimitedStatusIsLive(status) {
		return nil
	}
	var other string
	err := conn.QueryRowContext(ctx, `SELECT stripe_subscription_id FROM unlimited_subscriptions WHERE account_id=? AND stripe_subscription_id<>? AND status IN (`+unlimitedLiveStatusSQL+`) LIMIT 1`, accountID, subscriptionID).Scan(&other)
	if err == nil {
		return ErrUnlimitedStripeSubscriptionActive
	}
	if noRows(err) {
		return nil
	}
	return uErr("other subscription lookup", err)
}

func prefixEQ(col, pfx string) string { return `substr(` + col + `,1,length(` + pfx + `))=` + pfx }

var (
	unlimitedInvSubSQL = `plan_fee_charges.idempotency_key='stripe:'||i.stripe_invoice_id OR ` + prefixEQ(`plan_fee_charges.idempotency_key`, `'stripe:'||i.stripe_invoice_id||':'`)
	unlimitedSubFeeSQL = ` AND EXISTS (SELECT 1 FROM unlimited_subscription_invoices i WHERE i.stripe_subscription_id=? AND i.account_id=plan_fee_charges.account_id AND ((i.charge_id>0 AND plan_fee_charges.id=i.charge_id) OR ` + unlimitedInvSubSQL + `))`
	unlimitedPIFeeSQL  = ` AND EXISTS (SELECT 1 FROM unlimited_subscription_invoices i WHERE i.payment_intent_id=? AND i.charge_id>0 AND i.account_id=plan_fee_charges.account_id AND (plan_fee_charges.id=i.charge_id OR ` + unlimitedInvSubSQL + `))`
)

func stripeSubscriptionFeeRevokedTx(ctx context.Context, conn *sql.Conn, subscriptionID string) (bool, error) {
	var n int
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM plan_fee_revocations r JOIN plan_fee_charges ON plan_fee_charges.id=r.charge_id WHERE plan_fee_charges.funding=?`+unlimitedSubFeeSQL+`)`, UnlimitedFundingStripe, subscriptionID).Scan(&n); err != nil {
		return false, uErr("revoked subscription lookup", err)
	}
	return n == 1, nil
}

func canceledIfStripeRevokedTx(ctx context.Context, conn *sql.Conn, subscriptionID, status string) (string, error) {
	if !unlimitedStatusIsLive(status) {
		return status, nil
	}
	revoked, err := stripeSubscriptionFeeRevokedTx(ctx, conn, subscriptionID)
	if err != nil || !revoked {
		return status, err
	}
	return "canceled", nil
}

func validUnlimitedStripeID(id string) bool {
	return unlimitedStripeIDPattern.MatchString(trim(id))
}

func normalizeUnlimitedSubStatus(status, kind string) (string, bool) {
	switch s := strings.ToLower(trim(status)); s {
	case "incomplete", "trialing", "active", "past_due", "canceled", "unpaid", "paused":
		return s, true
	case "incomplete_expired":
		return "canceled", true
	case "":
		if kind == "trial" {
			return "trialing", true
		}
		if kind == "monthly" || kind == "annual" {
			return "active", true
		}
		return "", false
	default:
		return "", false
	}
}

func trialConflictColTx(ctx context.Context, conn *sql.Conn, col, val, accountID string) (bool, error) {
	if val == "" {
		return false, nil
	}
	var other string
	err := conn.QueryRowContext(ctx, `SELECT account_id FROM unlimited_trial_fingerprints WHERE `+col+`=? AND account_id<>?`, val, accountID).Scan(&other)
	if err == nil {
		return true, nil
	}
	if noRows(err) {
		return false, nil
	}
	return false, uErr("trial "+col+" lookup", err)
}

func checkTrialConflictsTx(ctx context.Context, conn *sql.Conn, accountID, customerID, cardFP string) (bool, error) {
	for _, pair := range [][2]string{{"stripe_customer_id", customerID}, {"card_fingerprint", cardFP}} {
		if c, err := trialConflictColTx(ctx, conn, pair[0], pair[1], accountID); err != nil || c {
			return c, err
		}
	}
	return false, nil
}

func claimUnlimitedTrialTx(ctx context.Context, conn *sql.Conn, accountID, customerID, cardFP string, now time.Time) (bool, error) {
	var existingCustomer, existingCard string
	err := conn.QueryRowContext(ctx, `SELECT stripe_customer_id, card_fingerprint FROM unlimited_trial_fingerprints WHERE account_id=?`, accountID).Scan(&existingCustomer, &existingCard)
	if err == nil {
		if (customerID != "" && existingCustomer != "" && customerID != existingCustomer) ||
			(cardFP != "" && existingCard != "" && cardFP != existingCard) {
			return true, nil
		}
		nextCustomer, nextCard := existingCustomer, existingCard
		if nextCustomer == "" {
			nextCustomer = customerID
		}
		if nextCard == "" {
			nextCard = cardFP
		}
		if nextCustomer == existingCustomer && nextCard == existingCard {
			return false, nil
		}
		if conflict, err := checkTrialConflictsTx(ctx, conn, accountID, nextCustomer, nextCard); err != nil || conflict {
			return conflict, err
		}
		if _, err := conn.ExecContext(ctx, `UPDATE unlimited_trial_fingerprints SET stripe_customer_id=?, card_fingerprint=? WHERE account_id=?`, nextCustomer, nextCard, accountID); err != nil {
			if isSQLiteUnique(err) {
				return true, nil
			}
			return false, uErr("update trial fingerprint", err)
		}
		return false, nil
	}
	if !noRows(err) {
		return false, uErr("trial fingerprint lookup", err)
	}
	if conflict, err := checkTrialConflictsTx(ctx, conn, accountID, customerID, cardFP); err != nil || conflict {
		return conflict, err
	}
	if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractUnlimitedSubscriptions); err != nil {
		return false, uErr("record compat floor on trial", err)
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO unlimited_trial_fingerprints (account_id, stripe_customer_id, card_fingerprint, created_at_utc) VALUES (?,?,?,?)`, accountID, customerID, cardFP, now.Format(time.RFC3339Nano)); err != nil {
		if isSQLiteUnique(err) {
			return true, nil
		}
		return false, uErr("insert trial fingerprint", err)
	}
	return false, nil
}

func (s *Store) UpsertUnlimitedSubscription(ctx context.Context, in UnlimitedSubscriptionWrite, now time.Time) error {
	now = utcNow(now)
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return upsertUnlimitedSubscriptionTx(ctx, conn, in, false, now)
	})
}

func checkStripeCustomerOwnerTx(ctx context.Context, conn *sql.Conn, accountID, customerID string) error {
	if customerID == "" {
		return nil
	}
	if !validUnlimitedStripeID(customerID) {
		return ErrPlanInvalidInput
	}
	var owner string
	err := conn.QueryRowContext(ctx, `SELECT account_id FROM prepaid_stripe_customers WHERE stripe_customer_id=?`, customerID).Scan(&owner)
	if err == nil && owner != accountID {
		return ErrStripeCustomerMismatch
	}
	if err != nil && !noRows(err) {
		return uErr("stripe customer owner lookup", err)
	}
	err = conn.QueryRowContext(ctx, `SELECT account_id FROM unlimited_subscriptions WHERE stripe_customer_id=? AND account_id<>? LIMIT 1`, customerID, accountID).Scan(&owner)
	if err == nil {
		return ErrStripeCustomerMismatch
	}
	if err != nil && !noRows(err) {
		return uErr("subscription customer owner lookup", err)
	}
	return nil
}

func upsertUnlimitedSubscriptionTx(ctx context.Context, conn *sql.Conn, in UnlimitedSubscriptionWrite, preserveCancel bool, now time.Time) error {
	in.AccountID = trim(in.AccountID)
	in.StripeSubscriptionID = trim(in.StripeSubscriptionID)
	in.StripeCustomerID = trim(in.StripeCustomerID)
	in.Mode = strings.ToLower(trim(in.Mode))
	st, stOK := normalizeUnlimitedSubStatus(in.Status, in.Mode)
	in.Status = st
	in.Src = trim(in.Src)
	in.ReferralCode = trim(in.ReferralCode)
	if !stOK || !unlimitedAccountIDPattern.MatchString(in.AccountID) || !validUnlimitedStripeID(in.StripeSubscriptionID) ||
		(in.Mode != "trial" && in.Mode != "monthly" && in.Mode != "annual") ||
		in.Agents < 1 || in.Agents > UnlimitedMaxAgents || !ValidUnlimitedAttribution(in.Src, in.ReferralCode) {
		return ErrPlanInvalidInput
	}
	if err := checkStripeCustomerOwnerTx(ctx, conn, in.AccountID, in.StripeCustomerID); err != nil {
		return err
	}
	var existingAccount, existingStatus string
	err := conn.QueryRowContext(ctx, `SELECT account_id, status FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, in.StripeSubscriptionID).Scan(&existingAccount, &existingStatus)
	if err == nil {
		if existingAccount != in.AccountID {
			return ErrStripeCustomerMismatch
		}
		if existingStatus == "canceled" {
			in.Status = "canceled"
		} else if in.Status, err = canceledIfStripeRevokedTx(ctx, conn, in.StripeSubscriptionID, in.Status); err != nil {
			return err
		}
	} else if !noRows(err) {
		return uErr("subscription lookup", err)
	} else if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractUnlimitedSubscriptions); err != nil {
		return uErr("record compat floor on subscription", err)
	}
	if err := refuseOtherLiveUnlimitedSubscriptionTx(ctx, conn, in.AccountID, in.StripeSubscriptionID, in.Status); err != nil {
		return err
	}
	cancel, preserve := 0, 0
	if in.CancelAtPeriodEnd {
		cancel = 1
	}
	if preserveCancel {
		preserve = 1
	}
	stamp := now.Format(time.RFC3339Nano)
	if _, err := conn.ExecContext(ctx, `INSERT INTO unlimited_subscriptions (account_id, stripe_subscription_id, stripe_customer_id, mode, agents, status, trial_end_ms, current_period_start_ms, current_period_end_ms, cancel_at_period_end, attribution_src, referral_code, created_at_utc, updated_at_utc) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(stripe_subscription_id) DO UPDATE SET stripe_customer_id=CASE WHEN excluded.stripe_customer_id<>'' THEN excluded.stripe_customer_id ELSE unlimited_subscriptions.stripe_customer_id END, mode=excluded.mode, agents=excluded.agents, status=excluded.status, trial_end_ms=CASE WHEN excluded.trial_end_ms>0 THEN excluded.trial_end_ms ELSE unlimited_subscriptions.trial_end_ms END, current_period_start_ms=CASE WHEN excluded.current_period_start_ms>0 THEN excluded.current_period_start_ms ELSE unlimited_subscriptions.current_period_start_ms END, current_period_end_ms=CASE WHEN excluded.current_period_end_ms>0 THEN excluded.current_period_end_ms ELSE unlimited_subscriptions.current_period_end_ms END, cancel_at_period_end=CASE WHEN ?=1 THEN unlimited_subscriptions.cancel_at_period_end ELSE excluded.cancel_at_period_end END, updated_at_utc=excluded.updated_at_utc`,
		in.AccountID, in.StripeSubscriptionID, in.StripeCustomerID, in.Mode, in.Agents, in.Status, in.TrialEndMs, in.PeriodStartMs, in.PeriodEndMs, cancel, in.Src, in.ReferralCode, stamp, stamp, preserve); err != nil {
		return uErr("upsert subscription", err)
	}
	return nil
}

func checkUnlimitedInvoiceReplayTx(ctx context.Context, conn *sql.Conn, cfg config.UnlimitedPlanConfig, in UnlimitedInvoiceInput, now time.Time, out *UnlimitedStatus) (bool, error) {
	var existingAccount string
	err := conn.QueryRowContext(ctx, `SELECT account_id FROM unlimited_subscription_invoices WHERE stripe_invoice_id=?`, in.InvoiceID).Scan(&existingAccount)
	if err == nil {
		if existingAccount != in.AccountID {
			return true, ErrStripeCustomerMismatch
		}
		*out, err = unlimitedStatusTx(ctx, conn, cfg, in.AccountID, now)
		return true, err
	}
	if !noRows(err) {
		return false, uErr("invoice lookup", err)
	}
	if in.PaymentIntentID != "" {
		var used int
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM prepaid_stripe_payments WHERE payment_intent_id=?)`, in.PaymentIntentID).Scan(&used); err != nil {
			return false, uErr("payment intent lookup", err)
		}
		if used == 1 {
			return false, ErrUnlimitedPaymentIntentUsed
		}
	}
	return false, checkStripeCustomerOwnerTx(ctx, conn, in.AccountID, in.CustomerID)
}

func insertSubInvoiceTx(ctx context.Context, conn *sql.Conn, in UnlimitedInvoiceInput, chargeID int64, now time.Time) error {
	_, err := conn.ExecContext(ctx, `INSERT INTO unlimited_subscription_invoices (stripe_invoice_id, stripe_subscription_id, account_id, charge_id, payment_intent_id, amount_cents, created_at_utc) VALUES (?,?,?,?,?,?,?)`,
		in.InvoiceID, in.SubscriptionID, in.AccountID, chargeID, in.PaymentIntentID, in.AmountCents, now.Format(time.RFC3339Nano))
	return err
}

func (s *Store) MintUnlimitedSubscriptionInvoice(ctx context.Context, in UnlimitedInvoiceInput, now time.Time) (UnlimitedStatus, error) {
	in.InvoiceID = trim(in.InvoiceID)
	in.SubscriptionID = trim(in.SubscriptionID)
	in.AccountID = trim(in.AccountID)
	in.CustomerID = trim(in.CustomerID)
	in.PaymentIntentID = trim(in.PaymentIntentID)
	in.CardFingerprint = trim(in.CardFingerprint)
	if !validUnlimitedStripeID(in.InvoiceID) || !validUnlimitedStripeID(in.SubscriptionID) || !unlimitedAccountIDPattern.MatchString(in.AccountID) {
		return UnlimitedStatus{}, ErrPlanInvalidInput
	}
	if in.PaymentIntentID != "" && !validUnlimitedStripeID(in.PaymentIntentID) {
		return UnlimitedStatus{}, ErrPlanInvalidInput
	}
	now = utcNow(now)
	if in.AmountCents < 0 {
		return UnlimitedStatus{}, ErrPlanInvalidInput
	}
	if in.AmountCents == 0 {
		return s.GetUnlimitedStatus(ctx, in.AccountID, now)
	}
	if strings.EqualFold(trim(in.BillingReason), "subscription_update") {
		return UnlimitedStatus{}, ErrPlanInvalidInput
	}
	if in.Agents < 1 || in.Agents > UnlimitedMaxAgents {
		return UnlimitedStatus{}, ErrPlanInvalidInput
	}
	kind, ok := ClassifyUnlimitedInvoice(in.AmountCents, in.Agents, in.SubStatus, in.CheckoutMode)
	if !ok {
		return UnlimitedStatus{}, ErrUnlimitedInvoiceAmount
	}
	subStatus, stOK := normalizeUnlimitedSubStatus(in.SubStatus, kind)
	if !stOK {
		return UnlimitedStatus{}, ErrPlanInvalidInput
	}
	if kind == "trial" && (subStatus == "active" || subStatus == "") {
		subStatus = "trialing"
	}
	if kind == "trial" && in.CardFingerprint == "" {
		return UnlimitedStatus{}, ErrPlanInvalidInput
	}
	if kind == "trial" && in.PeriodStartMs > 0 {
		capEnd := in.PeriodStartMs + int64(UnlimitedTrialDuration/time.Millisecond)
		if in.PeriodEndMs > capEnd {
			in.PeriodEndMs = capEnd
		}
		if in.TrialEndMs > capEnd {
			in.TrialEndMs = capEnd
		}
	}
	if !unlimitedInvoicePeriodOK(kind, in.PeriodStartMs, in.PeriodEndMs) {
		return UnlimitedStatus{}, ErrUnlimitedInvoiceAmount
	}
	cfg := s.unlimitedPlanConfig()
	var out UnlimitedStatus
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if handled, err := checkUnlimitedInvoiceReplayTx(ctx, conn, cfg, in, now, &out); err != nil || handled {
			return err
		}
		noGrant := false
		if kind == "trial" {
			var existingSub string
			err := conn.QueryRowContext(ctx, `SELECT stripe_subscription_id FROM unlimited_subscription_invoices WHERE account_id=? AND amount_cents=? AND stripe_invoice_id<>? LIMIT 1`, in.AccountID, UnlimitedTrialFeeCents, in.InvoiceID).Scan(&existingSub)
			if err == nil {
				noGrant = true
			} else if !noRows(err) {
				return uErr("prior trial invoice lookup", err)
			}
		}
		var existingStatus, subAccount string
		err := conn.QueryRowContext(ctx, `SELECT status, account_id FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, in.SubscriptionID).Scan(&existingStatus, &subAccount)
		if err == nil && subAccount != in.AccountID {
			return ErrStripeCustomerMismatch
		}
		if err != nil && !noRows(err) {
			return uErr("subscription status lookup", err)
		}
		revoked, err := stripeSubscriptionFeeRevokedTx(ctx, conn, in.SubscriptionID)
		if err != nil {
			return err
		}
		if err := refuseOtherLiveUnlimitedSubscriptionTx(ctx, conn, in.AccountID, in.SubscriptionID, "active"); err != nil {
			if !errors.Is(err, ErrUnlimitedStripeSubscriptionActive) {
				return err
			}
			noGrant = true
		}
		if revoked || existingStatus == "canceled" {
			noGrant = true
		}
		if !noGrant && kind == "trial" {
			conflict, cerr := claimUnlimitedTrialTx(ctx, conn, in.AccountID, in.CustomerID, in.CardFingerprint, now)
			if cerr != nil {
				return cerr
			}
			noGrant = conflict
		}
		if noGrant {
			if err := insertSubInvoiceTx(ctx, conn, in, 0, now); err != nil {
				return uErr("record canceled invoice", err)
			}
			out, err = unlimitedStatusTx(ctx, conn, cfg, in.AccountID, now)
			return err
		}
		if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractUnlimitedSubscriptions); err != nil {
			return uErr("record compat floor on stripe fee", err)
		}
		if err := upsertUnlimitedSubscriptionTx(ctx, conn, UnlimitedSubscriptionWrite{
			AccountID: in.AccountID, StripeSubscriptionID: in.SubscriptionID, StripeCustomerID: in.CustomerID,
			Mode: kind, Agents: in.Agents, Status: subStatus, TrialEndMs: in.TrialEndMs,
			PeriodStartMs: in.PeriodStartMs, PeriodEndMs: in.PeriodEndMs,
		}, true, now); err != nil {
			return err
		}
		slices, err := unlimitedInvoiceSlices(kind, in.PeriodStartMs, in.PeriodEndMs, in.AmountCents*10_000)
		if err != nil {
			return err
		}
		var prior int
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM plan_fee_charges WHERE account_id=? AND tier='unlimited')`, in.AccountID).Scan(&prior); err != nil {
			return uErr("prior fee lookup", err)
		}
		eventType := "subscribe"
		if prior == 1 {
			eventType = "renew"
		}
		model := unlimitedCoveredModel(cfg)
		var firstCharge int64
		for i, sl := range slices {
			key := "stripe:" + in.InvoiceID
			if kind == "annual" {
				key = fmt.Sprintf("stripe:%s:%d", in.InvoiceID, i)
			}
			res, err := conn.ExecContext(ctx, `INSERT INTO plan_fee_charges (account_id, tier, event_type, model, price_credits, agents, period_start_ms, period_end_ms, idempotency_key, created_at_utc, funding) VALUES (?,'unlimited',?,?,?,?,?,?,?,?,?)`,
				in.AccountID, eventType, model, sl.price, in.Agents, sl.start, sl.end, key, now.Format(time.RFC3339Nano), UnlimitedFundingStripe)
			if err != nil {
				return uErr("insert stripe fee", err)
			}
			if i == 0 {
				firstCharge, _ = res.LastInsertId()
			}
			eventType = "renew"
		}
		if err := insertSubInvoiceTx(ctx, conn, in, firstCharge, now); err != nil {
			return uErr("insert subscription invoice", err)
		}
		out, err = unlimitedStatusTx(ctx, conn, cfg, in.AccountID, now)
		return err
	})
	if err != nil {
		return UnlimitedStatus{}, err
	}
	return out, nil
}

type unlimitedSlice struct{ start, end, price int64 }

func unlimitedInvoiceSlices(kind string, start, end, totalCredits int64) ([]unlimitedSlice, error) {
	if totalCredits <= 0 || end <= start {
		return nil, ErrUnlimitedInvoiceAmount
	}
	if kind != "annual" {
		return []unlimitedSlice{{start, end, totalCredits}}, nil
	}
	const n = int64(UnlimitedAnnualSlices)
	if totalCredits < n || end-start < n {
		return nil, ErrUnlimitedInvoiceAmount
	}
	baseDur, durRem := (end-start)/n, (end-start)%n
	basePrice, priceRem := totalCredits/n, totalCredits%n
	out := make([]unlimitedSlice, 0, n)
	cursor := start
	for i := int64(0); i < n; i++ {
		dur, price := baseDur, basePrice
		if i >= n-durRem {
			dur++
		}
		if i >= n-priceRem {
			price++
		}
		out = append(out, unlimitedSlice{cursor, cursor + dur, price})
		cursor += dur
	}
	return out, nil
}

func (s *Store) SetUnlimitedSubscriptionStatus(ctx context.Context, subscriptionID, status string, cancelAtPeriodEnd bool, periodStartMs, periodEndMs, trialEndMs int64, agents int, now time.Time) error {
	subscriptionID = trim(subscriptionID)
	status, stOK := normalizeUnlimitedSubStatus(status, "")
	if !stOK || !validUnlimitedStripeID(subscriptionID) {
		return ErrPlanInvalidInput
	}
	now = utcNow(now)
	cancel := 0
	if cancelAtPeriodEnd {
		cancel = 1
	}
	var rows int64
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var accountID, existingStatus string
		err := conn.QueryRowContext(ctx, `SELECT account_id, status FROM unlimited_subscriptions WHERE stripe_subscription_id=?`, subscriptionID).Scan(&accountID, &existingStatus)
		if noRows(err) {
			return ErrUnlimitedSubscriptionNotFound
		}
		if err != nil {
			return uErr("subscription status lookup", err)
		}
		if existingStatus == "canceled" {
			status = "canceled"
		} else if status, err = canceledIfStripeRevokedTx(ctx, conn, subscriptionID, status); err != nil {
			return err
		}
		if err := refuseOtherLiveUnlimitedSubscriptionTx(ctx, conn, accountID, subscriptionID, status); err != nil {
			return err
		}
		res, err := conn.ExecContext(ctx, `UPDATE unlimited_subscriptions SET status=?, cancel_at_period_end=?, trial_end_ms=CASE WHEN ?>0 THEN ? ELSE trial_end_ms END, current_period_start_ms=CASE WHEN ?>0 THEN ? ELSE current_period_start_ms END, current_period_end_ms=CASE WHEN ?>0 THEN ? ELSE current_period_end_ms END, agents=CASE WHEN ? BETWEEN 1 AND 2 THEN ? ELSE agents END, updated_at_utc=? WHERE stripe_subscription_id=?`,
			status, cancel, trialEndMs, trialEndMs, periodStartMs, periodStartMs, periodEndMs, periodEndMs, agents, agents, now.Format(time.RFC3339Nano), subscriptionID)
		if err != nil {
			return uErr("update subscription status", err)
		}
		rows, _ = res.RowsAffected()
		return nil
	})
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrUnlimitedSubscriptionNotFound
	}
	return nil
}

func (s *Store) RevokeUnlimitedSubscriptionPayment(ctx context.Context, eventID, eventType, paymentIntentID, reason string, now time.Time) (UnlimitedRevokeResult, error) {
	return s.finishUnlimitedPayment(ctx, eventID, eventType, paymentIntentID, reason, "", 0, false, now)
}

func (s *Store) RecordUnlimitedSubscriptionDispute(ctx context.Context, eventID, disputeID, paymentIntentID string, amountCredits int64, now time.Time) (UnlimitedRevokeResult, error) {
	if trim(disputeID) == "" || amountCredits <= 0 {
		return UnlimitedRevokeResult{}, ErrPrepaidInvalid
	}
	return s.finishUnlimitedPayment(ctx, eventID, "charge.dispute.created", paymentIntentID, UnlimitedRevokeReasonStripeDispute, disputeID, amountCredits, true, now)
}

func (s *Store) finishUnlimitedPayment(ctx context.Context, eventID, eventType, paymentIntentID, reason, disputeID string, amountCredits int64, freeze bool, now time.Time) (UnlimitedRevokeResult, error) {
	eventID = trim(eventID)
	paymentIntentID = trim(paymentIntentID)
	if eventID == "" || paymentIntentID == "" || !validUnlimitedStripeID(paymentIntentID) {
		return UnlimitedRevokeResult{}, nil
	}
	now = utcNow(now)
	var accountID, subID, customerID string
	err := s.db.QueryRowContext(ctx, `SELECT i.account_id, i.stripe_subscription_id, COALESCE(s.stripe_customer_id,'') FROM unlimited_subscription_invoices i LEFT JOIN unlimited_subscriptions s ON s.stripe_subscription_id=i.stripe_subscription_id WHERE i.payment_intent_id=? LIMIT 1`, paymentIntentID).Scan(&accountID, &subID, &customerID)
	if noRows(err) {
		return UnlimitedRevokeResult{}, nil
	}
	if err != nil {
		return UnlimitedRevokeResult{}, uErr("invoice payment lookup", err)
	}
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return applyUnlimitedPaymentTx(ctx, conn, s.unlimitedPlanConfig(), eventID, eventType, paymentIntentID, accountID, subID, customerID, reason, disputeID, amountCredits, freeze, now)
	})
	if err != nil {
		return UnlimitedRevokeResult{}, err
	}
	return UnlimitedRevokeResult{AccountID: accountID, SubscriptionID: subID, Handled: true}, nil
}

func countLiveStripeFeesTx(ctx context.Context, conn *sql.Conn, accountID, scopeSQL, scopeArg string, now time.Time) (int, error) {
	var n int
	err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM plan_fee_charges WHERE account_id=? AND funding=? AND period_end_ms>? AND `+unrevokedFeeSQL+scopeSQL,
		accountID, UnlimitedFundingStripe, now.UnixMilli(), scopeArg).Scan(&n)
	return n, err
}

func applyUnlimitedPaymentTx(ctx context.Context, conn *sql.Conn, cfg config.UnlimitedPlanConfig, eventID, eventType, paymentIntentID, accountID, subID, customerID, reason, disputeID string, amountCredits int64, freeze bool, now time.Time) error {
	if reason != UnlimitedRevokeReasonStripeRefund && reason != UnlimitedRevokeReasonStripeDispute {
		return ErrPlanInvalidInput
	}
	scopeSQL, scopeArg := unlimitedPIFeeSQL, paymentIntentID
	if freeze {
		scopeSQL, scopeArg = unlimitedSubFeeSQL, subID
	}
	live, err := countLiveStripeFeesTx(ctx, conn, accountID, scopeSQL, scopeArg, now)
	if err != nil {
		return uErr("live stripe fee count", err)
	}
	stamp := now.Format(time.RFC3339Nano)
	ev, err := conn.ExecContext(ctx, `INSERT OR IGNORE INTO prepaid_stripe_events (event_id, event_type, payment_intent_id, account_id, processed_at_utc) VALUES (?,?,?,?,?)`, eventID, eventType, paymentIntentID, accountID, stamp)
	if err != nil {
		return uErr("record stripe event", err)
	}
	if n, _ := ev.RowsAffected(); n == 0 {
		var prevType, prevPI, prevAcct string
		if err := conn.QueryRowContext(ctx, `SELECT event_type, payment_intent_id, account_id FROM prepaid_stripe_events WHERE event_id=?`, eventID).Scan(&prevType, &prevPI, &prevAcct); err != nil {
			return uErr("lookup stripe event", err)
		}
		if prevType != eventType || prevPI != paymentIntentID || prevAcct != accountID {
			return ErrPlanIdempotencyConflict
		}
		return nil
	}
	var granted int
	if err := conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(charge_id),0)>0 FROM unlimited_subscription_invoices WHERE payment_intent_id=?`, paymentIntentID).Scan(&granted); err != nil {
		return uErr("granted invoice", err)
	}
	if granted == 0 {
		return nil
	}
	if live > 0 && !cfg.RevocationEnabled {
		return ErrUnlimitedRevocationDisabled
	}
	if live > 0 {
		if err := revokeStripeFundedUnlimitedTx(ctx, conn, accountID, scopeSQL, scopeArg, reason, eventID, now); err != nil {
			return err
		}
	}
	shouldCancel := freeze
	if !shouldCancel {
		rem, err := countLiveStripeFeesTx(ctx, conn, accountID, unlimitedSubFeeSQL, subID, now)
		if err != nil {
			return uErr("remaining stripe fee count", err)
		}
		shouldCancel = rem == 0
	}
	if shouldCancel {
		if _, err := conn.ExecContext(ctx, `UPDATE unlimited_subscriptions SET status='canceled', updated_at_utc=? WHERE stripe_subscription_id=?`, stamp, subID); err != nil {
			return uErr("cancel subscription row", err)
		}
	}
	if disputeID = trim(disputeID); disputeID != "" {
		var existing string
		err := conn.QueryRowContext(ctx, `SELECT dispute_id FROM prepaid_stripe_disputes WHERE dispute_id=?`, disputeID).Scan(&existing)
		if err != nil && !noRows(err) {
			return uErr("lookup subscription dispute", err)
		}
		if noRows(err) {
			if _, err := conn.ExecContext(ctx, `INSERT INTO prepaid_stripe_disputes (dispute_id, payment_intent_id, account_id, amount_credits, clawed_back_credits, shortfall_credits, status, created_at_utc, updated_at_utc) VALUES (?,?,?,?,0,0,'open',?,?)`, disputeID, paymentIntentID, accountID, amountCredits, stamp, stamp); err != nil {
				return uErr("insert subscription dispute", err)
			}
		}
	}
	if freeze {
		res, err := conn.ExecContext(ctx, `UPDATE prepaid_stripe_customers SET dispute_frozen=1, updated_at_utc=? WHERE account_id=?`, stamp, accountID)
		if err != nil {
			return uErr("freeze customer", err)
		}
		if n, _ := res.RowsAffected(); n == 0 && customerID != "" {
			if _, err := conn.ExecContext(ctx, `INSERT INTO prepaid_stripe_customers (account_id, stripe_customer_id, dispute_frozen, created_at_utc, updated_at_utc) VALUES (?,?,1,?,?)`, accountID, customerID, stamp, stamp); err != nil {
				return uErr("insert frozen customer", err)
			}
		}
		if _, err := conn.ExecContext(ctx, `UPDATE prepaid_stripe_auto_recharge SET enabled=0, circuit_open=1, last_error_code='dispute_frozen', updated_at_utc=? WHERE account_id=?`, stamp, accountID); err != nil {
			return uErr("disable auto-recharge on dispute", err)
		}
	}
	return nil
}

func revokeStripeFundedUnlimitedTx(ctx context.Context, conn *sql.Conn, accountID, scopeSQL, scopeArg, reason, eventID string, now time.Time) error {
	rows, err := conn.QueryContext(ctx, `SELECT id FROM plan_fee_charges WHERE account_id=? AND tier='unlimited' AND funding=? AND period_end_ms>? AND `+unrevokedFeeSQL+scopeSQL, accountID, UnlimitedFundingStripe, now.UnixMilli(), scopeArg)
	if err != nil {
		return uErr("stripe revoke lookup", err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	if len(ids) == 0 {
		return nil
	}
	if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractUnlimitedRevocation); err != nil {
		return err
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	for _, id := range ids {
		if _, err := conn.ExecContext(ctx, `INSERT INTO plan_fee_revocations (charge_id, account_id, reason, restore_credits, actor, idempotency_key, created_at_utc) VALUES (?,?,?,0,?,?,?)`, id, accountID, reason, UnlimitedRevokeActorStripeWebhook, fmt.Sprintf("stripe-revoke:%s:%d", eventID, id), stamp); err != nil {
			return uErr("revoke stripe fee", err)
		}
	}
	return nil
}

func attachUnlimitedBillingStatus(ctx context.Context, q allowanceDB, cfg config.UnlimitedPlanConfig, accountID string, now time.Time, st *UnlimitedStatus) error {
	st.CancelAtPeriodEnd, st.TrialActive, st.TrialEligible = false, false, false
	st.SubscriptionStatus, st.RenewalDateUTC, st.TrialEndsUTC = "", "", ""
	var fp int
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM unlimited_trial_fingerprints WHERE account_id=?)`, accountID).Scan(&fp); err != nil {
		return uErr("trial eligibility", err)
	}
	st.TrialEligible = cfg.TrialEnabled && fp == 0
	var mode, status string
	var cancel int
	var trialEnd, periodEnd int64
	err := q.QueryRowContext(ctx, `SELECT mode, status, cancel_at_period_end, trial_end_ms, current_period_end_ms FROM unlimited_subscriptions WHERE account_id=? ORDER BY CASE WHEN status IN (`+unlimitedLiveStatusSQL+`) THEN 0 ELSE 1 END, id DESC LIMIT 1`, accountID).Scan(&mode, &status, &cancel, &trialEnd, &periodEnd)
	if noRows(err) {
		return nil
	}
	if err != nil {
		return uErr("subscription status", err)
	}
	st.SubscriptionStatus = status
	st.CancelAtPeriodEnd = cancel != 0
	if periodEnd > 0 {
		st.RenewalDateUTC = time.UnixMilli(periodEnd).UTC().Format(time.RFC3339)
	}
	if unlimitedStatusIsLive(status) && (mode == "trial" || status == "trialing") && trialEnd > now.UnixMilli() {
		st.TrialActive = true
		st.TrialEndsUTC = time.UnixMilli(trialEnd).UTC().Format(time.RFC3339)
	}
	return nil
}
