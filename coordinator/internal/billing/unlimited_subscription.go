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
	// UnlimitedFundingBalance is a fee paid from prepaid balance.
	UnlimitedFundingBalance = "balance"
	// UnlimitedFundingStripe is a fee minted from a paid Stripe subscription invoice.
	// It grants entitlement and is excluded from prepaid balance and crypto headroom.
	UnlimitedFundingStripe = "stripe_subscription"

	// UnlimitedTrialFeeCents is the one-time card trial fee ($1.00).
	UnlimitedTrialFeeCents int64 = 100
	// UnlimitedMonthlyCentsPerSeat is the monthly card price per seat ($25).
	UnlimitedMonthlyCentsPerSeat int64 = 2500
	// UnlimitedAnnualCentsPerSeat is the annual card price per seat ($250).
	UnlimitedAnnualCentsPerSeat int64 = 25000
	// UnlimitedTrialDuration is the card trial length.
	UnlimitedTrialDuration = 24 * time.Hour
	// UnlimitedAnnualSlices is how many entitlement rows one annual invoice mints.
	UnlimitedAnnualSlices = 12

	unlimitedLiveStatusSQL = `'incomplete','trialing','active','past_due','unpaid','paused'`
	unlimitedDayMs         = int64(24 * time.Hour / time.Millisecond)
)

var errUnlimitedTrialConflict = errors.New("unlimited trial fingerprint conflict")

var (
	unlimitedAccountIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)
	unlimitedSrcPattern       = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,48}$`)
	unlimitedReferralPattern  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	unlimitedStripeIDPattern  = regexp.MustCompile(`^[A-Za-z0-9_]{1,255}$`)
)

// UnlimitedTrialClaim is the result of recording one trial fingerprint.
type UnlimitedTrialClaim int

const (
	// UnlimitedTrialNew means this call inserted the account's only trial row.
	UnlimitedTrialNew UnlimitedTrialClaim = iota
	// UnlimitedTrialReplay means the same account retried and no other card or customer collided.
	UnlimitedTrialReplay
	// UnlimitedTrialConflict means the card or customer is already tied to a different account.
	UnlimitedTrialConflict
)

// UnlimitedTrialUsedError refuses a second $1 trial invoice. ExistingSubscriptionID
// is the subscription that already consumed the trial, when one is recorded.
type UnlimitedTrialUsedError struct {
	ExistingSubscriptionID string
}

func (e *UnlimitedTrialUsedError) Error() string { return ErrUnlimitedTrialUsed.Error() }
func (e *UnlimitedTrialUsedError) Unwrap() error { return ErrUnlimitedTrialUsed }

// UnlimitedSubscription is one card subscription row.
type UnlimitedSubscription struct {
	AccountID            string
	StripeSubscriptionID string
	StripeCustomerID     string
	Mode                 string
	Agents               int
	Status               string
	TrialEndMs           int64
	CurrentPeriodStartMs int64
	CurrentPeriodEndMs   int64
	CancelAtPeriodEnd    bool
	AttributionSrc       string
	ReferralCode         string
}

// UnlimitedSubscriptionWrite is an insert or update of one card subscription.
// Attribution is stored on insert and left unchanged on update.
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

// UnlimitedCheckoutParams is the Stripe Checkout session for an Unlimited subscription.
type UnlimitedCheckoutParams struct {
	AccountID      string
	CustomerID     string
	Mode           string
	Agents         int
	MonthlyPriceID string
	AnnualPriceID  string
	TrialPriceID   string
	TrialEndUnix   int64
	SuccessURL     string
	CancelURL      string
	Src            string
	ReferralCode   string
	ConsentText    string
	IdempotencyKey string
}

// UnlimitedInvoiceInput is one paid subscription invoice to mint or ignore.
type UnlimitedInvoiceInput struct {
	InvoiceID       string
	SubscriptionID  string
	AccountID       string
	CustomerID      string
	PaymentIntentID string
	AmountCents     int64
	Agents          int
	SubStatus       string
	CheckoutMode    string
	BillingReason   string
	PeriodStartMs   int64
	PeriodEndMs     int64
	TrialEndMs      int64
}

// UnlimitedRevokeResult reports a subscription payment that was handled as Unlimited.
// Handled is false when the payment intent is not an unlimited invoice.
type UnlimitedRevokeResult struct {
	AccountID      string
	SubscriptionID string
	Handled        bool
}

// UnlimitedCheckoutConsent is the renewal disclosure shown on Stripe Checkout.
func UnlimitedCheckoutConsent(mode string) string {
	switch mode {
	case "trial":
		return "You will be charged $1.00 today for 24 hours of Malibu Unlimited. When the trial ends, the subscription renews automatically at $25 per seat each month until you cancel. You can cancel any time before renewal."
	case "annual":
		return "The subscription renews automatically at $250 per seat each year until you cancel."
	default:
		return "The subscription renews automatically at $25 per seat each month until you cancel."
	}
}

// ValidUnlimitedAttribution reports whether src and referral_code are empty or allowlisted.
func ValidUnlimitedAttribution(src, referral string) bool {
	if src != "" && !unlimitedSrcPattern.MatchString(src) {
		return false
	}
	if referral != "" && !unlimitedReferralPattern.MatchString(referral) {
		return false
	}
	return true
}

// ClassifyUnlimitedInvoice decides which entitlement a paid invoice grants.
// Monthly and annual amounts win over a stored trial mode, so a $25 renewal
// after a trial is a month and not another 24-hour period.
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
		status := strings.ToLower(strings.TrimSpace(subStatus))
		mode := strings.ToLower(strings.TrimSpace(checkoutMode))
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

func isSQLiteUnique(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE")
}

func validUnlimitedStripeID(id string) bool {
	return unlimitedStripeIDPattern.MatchString(strings.TrimSpace(id))
}

func normalizeUnlimitedSubStatus(status, kind string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "incomplete", "trialing", "active", "past_due", "canceled", "unpaid", "paused":
		return strings.ToLower(strings.TrimSpace(status))
	}
	if kind == "trial" {
		return "trialing"
	}
	return "active"
}

// ValidateUnlimitedCheckout checks gates for a new card checkout. It does not write.
func (s *Store) ValidateUnlimitedCheckout(ctx context.Context, accountID, customerID, mode string, agents int, now time.Time) error {
	accountID = strings.TrimSpace(accountID)
	customerID = strings.TrimSpace(customerID)
	mode = strings.ToLower(strings.TrimSpace(mode))
	if !unlimitedAccountIDPattern.MatchString(accountID) || agents < 1 || agents > UnlimitedMaxAgents {
		return ErrPlanInvalidInput
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cfg := s.unlimitedPlanConfig()
	if !cfg.SalesEnabled {
		return ErrUnlimitedSalesClosed
	}
	switch mode {
	case "monthly":
	case "trial":
		if !cfg.TrialEnabled {
			return ErrUnlimitedTrialDisabled
		}
	case "annual":
		if !cfg.AnnualEnabled {
			return ErrUnlimitedAnnualDisabled
		}
	default:
		return ErrPlanInvalidInput
	}
	var frozen, owed int64
	if err := s.db.QueryRowContext(ctx, `
SELECT COALESCE(dispute_frozen, 0), COALESCE(clawback_owed_credits, 0)
  FROM prepaid_stripe_customers WHERE account_id = ?`, accountID).Scan(&frozen, &owed); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("unlimited plan: stripe customer lookup: %w", err)
	}
	if frozen != 0 || owed > 0 {
		return ErrStripeAccountFrozen
	}
	var live int
	if err := s.db.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM unlimited_subscriptions
 WHERE account_id = ? AND status IN (`+unlimitedLiveStatusSQL+`))`, accountID).Scan(&live); err != nil {
		return fmt.Errorf("unlimited plan: live subscription lookup: %w", err)
	}
	if live == 1 {
		return ErrUnlimitedStripeSubscriptionActive
	}
	_, _, paidThrough, err := currentUnlimitedPeriodTx(ctx, s.db, accountID, now.UnixMilli())
	if err != nil {
		return err
	}
	if paidThrough > now.UnixMilli() {
		return ErrUnlimitedNotRenewableYet
	}
	if mode == "trial" {
		var used int
		if err := s.db.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM unlimited_trial_fingerprints
 WHERE account_id = ? OR (? <> '' AND stripe_customer_id = ?))`, accountID, customerID, customerID).Scan(&used); err != nil {
			return fmt.Errorf("unlimited plan: trial lookup: %w", err)
		}
		if used == 1 {
			return ErrUnlimitedTrialUsed
		}
	}
	n, err := countUnlimitedSubscribersTx(ctx, s.db, now.UnixMilli())
	if err != nil {
		return err
	}
	if n >= cfg.MaxActiveSubscribers {
		return ErrUnlimitedSoldOut
	}
	return nil
}

// ClaimUnlimitedTrial records the one trial for an account. A replay of the same
// account fills an empty card or customer. A different account's card or customer conflicts.
func (s *Store) ClaimUnlimitedTrial(ctx context.Context, accountID, customerID, cardFingerprint string, now time.Time) (UnlimitedTrialClaim, error) {
	accountID = strings.TrimSpace(accountID)
	customerID = strings.TrimSpace(customerID)
	cardFingerprint = strings.TrimSpace(cardFingerprint)
	if !unlimitedAccountIDPattern.MatchString(accountID) {
		return 0, ErrPlanInvalidInput
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var claim UnlimitedTrialClaim
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var err error
		claim, err = claimUnlimitedTrialTx(ctx, conn, accountID, customerID, cardFingerprint, now.UTC())
		return err
	})
	if errors.Is(err, errUnlimitedTrialConflict) {
		return UnlimitedTrialConflict, nil
	}
	return claim, err
}

func claimUnlimitedTrialTx(ctx context.Context, conn *sql.Conn, accountID, customerID, cardFP string, now time.Time) (UnlimitedTrialClaim, error) {
	var existingCustomer, existingCard string
	err := conn.QueryRowContext(ctx, `
SELECT stripe_customer_id, card_fingerprint FROM unlimited_trial_fingerprints WHERE account_id = ?`, accountID).
		Scan(&existingCustomer, &existingCard)
	if err == nil {
		if customerID != "" && existingCustomer != "" && customerID != existingCustomer {
			return UnlimitedTrialConflict, nil
		}
		if cardFP != "" && existingCard != "" && cardFP != existingCard {
			return UnlimitedTrialConflict, nil
		}
		nextCustomer, nextCard := existingCustomer, existingCard
		if nextCustomer == "" {
			nextCustomer = customerID
		}
		if nextCard == "" {
			nextCard = cardFP
		}
		if nextCustomer == existingCustomer && nextCard == existingCard {
			return UnlimitedTrialReplay, nil
		}
		if _, err := conn.ExecContext(ctx, `
UPDATE unlimited_trial_fingerprints SET stripe_customer_id = ?, card_fingerprint = ? WHERE account_id = ?`,
			nextCustomer, nextCard, accountID); err != nil {
			if isSQLiteUnique(err) {
				return UnlimitedTrialConflict, nil
			}
			return 0, fmt.Errorf("unlimited plan: update trial fingerprint: %w", err)
		}
		return UnlimitedTrialReplay, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("unlimited plan: trial fingerprint lookup: %w", err)
	}
	if customerID != "" {
		var other string
		err = conn.QueryRowContext(ctx, `
SELECT account_id FROM unlimited_trial_fingerprints WHERE stripe_customer_id = ? AND account_id <> ?`, customerID, accountID).Scan(&other)
		if err == nil {
			return UnlimitedTrialConflict, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("unlimited plan: trial customer lookup: %w", err)
		}
	}
	if cardFP != "" {
		var other string
		err = conn.QueryRowContext(ctx, `
SELECT account_id FROM unlimited_trial_fingerprints WHERE card_fingerprint = ? AND account_id <> ?`, cardFP, accountID).Scan(&other)
		if err == nil {
			return UnlimitedTrialConflict, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("unlimited plan: trial card lookup: %w", err)
		}
	}
	if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractUnlimitedSubscriptions); err != nil {
		return 0, fmt.Errorf("unlimited plan: record compat floor on trial: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `
INSERT INTO unlimited_trial_fingerprints (account_id, stripe_customer_id, card_fingerprint, created_at_utc)
VALUES (?, ?, ?, ?)`, accountID, customerID, cardFP, now.Format(time.RFC3339Nano)); err != nil {
		if isSQLiteUnique(err) {
			return 0, errUnlimitedTrialConflict
		}
		return 0, fmt.Errorf("unlimited plan: insert trial fingerprint: %w", err)
	}
	return UnlimitedTrialNew, nil
}

// UpsertUnlimitedSubscription inserts or updates one card subscription.
// A subscription id cannot move to another account. A second live subscription
// for the account is refused.
func (s *Store) UpsertUnlimitedSubscription(ctx context.Context, in UnlimitedSubscriptionWrite, now time.Time) error {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return upsertUnlimitedSubscriptionTx(ctx, conn, in, now.UTC())
	})
}

func upsertUnlimitedSubscriptionTx(ctx context.Context, conn *sql.Conn, in UnlimitedSubscriptionWrite, now time.Time) error {
	in.AccountID = strings.TrimSpace(in.AccountID)
	in.StripeSubscriptionID = strings.TrimSpace(in.StripeSubscriptionID)
	in.StripeCustomerID = strings.TrimSpace(in.StripeCustomerID)
	in.Mode = strings.ToLower(strings.TrimSpace(in.Mode))
	in.Status = normalizeUnlimitedSubStatus(in.Status, in.Mode)
	in.Src = strings.TrimSpace(in.Src)
	in.ReferralCode = strings.TrimSpace(in.ReferralCode)
	if !unlimitedAccountIDPattern.MatchString(in.AccountID) || !validUnlimitedStripeID(in.StripeSubscriptionID) ||
		(in.Mode != "trial" && in.Mode != "monthly" && in.Mode != "annual") ||
		in.Agents < 1 || in.Agents > UnlimitedMaxAgents || !ValidUnlimitedAttribution(in.Src, in.ReferralCode) {
		return ErrPlanInvalidInput
	}
	var existingAccount string
	err := conn.QueryRowContext(ctx, `
SELECT account_id FROM unlimited_subscriptions WHERE stripe_subscription_id = ?`, in.StripeSubscriptionID).Scan(&existingAccount)
	if err == nil {
		if existingAccount != in.AccountID {
			return ErrStripeCustomerMismatch
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("unlimited plan: subscription lookup: %w", err)
	} else {
		var other string
		err = conn.QueryRowContext(ctx, `
SELECT stripe_subscription_id FROM unlimited_subscriptions
 WHERE account_id = ? AND stripe_subscription_id <> ? AND status IN (`+unlimitedLiveStatusSQL+`) LIMIT 1`,
			in.AccountID, in.StripeSubscriptionID).Scan(&other)
		if err == nil {
			return ErrUnlimitedStripeSubscriptionActive
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("unlimited plan: other subscription lookup: %w", err)
		}
		if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractUnlimitedSubscriptions); err != nil {
			return fmt.Errorf("unlimited plan: record compat floor on subscription: %w", err)
		}
	}
	cancel := 0
	if in.CancelAtPeriodEnd {
		cancel = 1
	}
	stamp := now.Format(time.RFC3339Nano)
	if _, err := conn.ExecContext(ctx, `
INSERT INTO unlimited_subscriptions (
    account_id, stripe_subscription_id, stripe_customer_id, mode, agents, status,
    trial_end_ms, current_period_start_ms, current_period_end_ms, cancel_at_period_end,
    attribution_src, referral_code, created_at_utc, updated_at_utc
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(stripe_subscription_id) DO UPDATE SET
    stripe_customer_id = CASE WHEN excluded.stripe_customer_id <> '' THEN excluded.stripe_customer_id ELSE unlimited_subscriptions.stripe_customer_id END,
    mode = excluded.mode,
    agents = excluded.agents,
    status = excluded.status,
    trial_end_ms = CASE WHEN excluded.trial_end_ms > 0 THEN excluded.trial_end_ms ELSE unlimited_subscriptions.trial_end_ms END,
    current_period_start_ms = CASE WHEN excluded.current_period_start_ms > 0 THEN excluded.current_period_start_ms ELSE unlimited_subscriptions.current_period_start_ms END,
    current_period_end_ms = CASE WHEN excluded.current_period_end_ms > 0 THEN excluded.current_period_end_ms ELSE unlimited_subscriptions.current_period_end_ms END,
    cancel_at_period_end = excluded.cancel_at_period_end,
    updated_at_utc = excluded.updated_at_utc`,
		in.AccountID, in.StripeSubscriptionID, in.StripeCustomerID, in.Mode, in.Agents, in.Status,
		in.TrialEndMs, in.PeriodStartMs, in.PeriodEndMs, cancel, in.Src, in.ReferralCode, stamp, stamp); err != nil {
		return fmt.Errorf("unlimited plan: upsert subscription: %w", err)
	}
	return nil
}

// MintUnlimitedSubscriptionInvoice grants entitlement for one paid invoice.
// A repeated invoice id is a no-op. subscription_update and a $0 invoice do not mint.
// A trial invoice for a subscription already marked canceled records the invoice and grants nothing.
func (s *Store) MintUnlimitedSubscriptionInvoice(ctx context.Context, in UnlimitedInvoiceInput, now time.Time) (UnlimitedStatus, error) {
	in.InvoiceID = strings.TrimSpace(in.InvoiceID)
	in.SubscriptionID = strings.TrimSpace(in.SubscriptionID)
	in.AccountID = strings.TrimSpace(in.AccountID)
	in.CustomerID = strings.TrimSpace(in.CustomerID)
	in.PaymentIntentID = strings.TrimSpace(in.PaymentIntentID)
	if !validUnlimitedStripeID(in.InvoiceID) || !validUnlimitedStripeID(in.SubscriptionID) || !unlimitedAccountIDPattern.MatchString(in.AccountID) {
		return UnlimitedStatus{}, ErrPlanInvalidInput
	}
	if in.PaymentIntentID != "" && !validUnlimitedStripeID(in.PaymentIntentID) {
		return UnlimitedStatus{}, ErrPlanInvalidInput
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC()
	if in.AmountCents < 0 {
		return UnlimitedStatus{}, ErrPlanInvalidInput
	}
	if in.AmountCents == 0 || strings.EqualFold(strings.TrimSpace(in.BillingReason), "subscription_update") {
		return s.GetUnlimitedStatus(ctx, in.AccountID, now)
	}
	if in.Agents < 1 || in.Agents > UnlimitedMaxAgents {
		return UnlimitedStatus{}, ErrPlanInvalidInput
	}
	kind, ok := ClassifyUnlimitedInvoice(in.AmountCents, in.Agents, in.SubStatus, in.CheckoutMode)
	if !ok || !unlimitedInvoicePeriodOK(kind, in.PeriodStartMs, in.PeriodEndMs) {
		return UnlimitedStatus{}, ErrUnlimitedInvoiceAmount
	}
	cfg := s.unlimitedPlanConfig()
	var out UnlimitedStatus
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var existingAccount string
		err := conn.QueryRowContext(ctx, `
SELECT account_id FROM unlimited_subscription_invoices WHERE stripe_invoice_id = ?`, in.InvoiceID).Scan(&existingAccount)
		if err == nil {
			if existingAccount != in.AccountID {
				return ErrStripeCustomerMismatch
			}
			st, err := unlimitedStatusTx(ctx, conn, cfg, in.AccountID, now)
			out = st
			return err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("unlimited plan: invoice lookup: %w", err)
		}
		if kind == "trial" {
			var existingSub string
			err = conn.QueryRowContext(ctx, `
SELECT stripe_subscription_id FROM unlimited_subscription_invoices
 WHERE account_id = ? AND amount_cents = ? AND stripe_invoice_id <> ? LIMIT 1`,
				in.AccountID, UnlimitedTrialFeeCents, in.InvoiceID).Scan(&existingSub)
			if err == nil {
				return &UnlimitedTrialUsedError{ExistingSubscriptionID: existingSub}
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("unlimited plan: prior trial invoice lookup: %w", err)
			}
		}
		var existingStatus string
		err = conn.QueryRowContext(ctx, `
SELECT status FROM unlimited_subscriptions WHERE stripe_subscription_id = ?`, in.SubscriptionID).Scan(&existingStatus)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("unlimited plan: subscription status lookup: %w", err)
		}
		if existingStatus == "canceled" && kind == "trial" {
			if _, err := conn.ExecContext(ctx, `
INSERT INTO unlimited_subscription_invoices (
    stripe_invoice_id, stripe_subscription_id, account_id, charge_id, payment_intent_id, amount_cents, created_at_utc
) VALUES (?, ?, ?, 0, ?, ?, ?)`,
				in.InvoiceID, in.SubscriptionID, in.AccountID, in.PaymentIntentID, in.AmountCents, now.Format(time.RFC3339Nano)); err != nil {
				return fmt.Errorf("unlimited plan: record canceled trial invoice: %w", err)
			}
			st, err := unlimitedStatusTx(ctx, conn, cfg, in.AccountID, now)
			out = st
			return err
		}
		if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractUnlimitedSubscriptions); err != nil {
			return fmt.Errorf("unlimited plan: record compat floor on stripe fee: %w", err)
		}
		status := normalizeUnlimitedSubStatus(in.SubStatus, kind)
		if kind == "trial" && (status == "active" || status == "") {
			status = "trialing"
		}
		if err := upsertUnlimitedSubscriptionTx(ctx, conn, UnlimitedSubscriptionWrite{
			AccountID:            in.AccountID,
			StripeSubscriptionID: in.SubscriptionID,
			StripeCustomerID:     in.CustomerID,
			Mode:                 kind,
			Agents:               in.Agents,
			Status:               status,
			TrialEndMs:           in.TrialEndMs,
			PeriodStartMs:        in.PeriodStartMs,
			PeriodEndMs:          in.PeriodEndMs,
			Src:                  "",
			ReferralCode:         "",
		}, now); err != nil {
			return err
		}
		slices, err := unlimitedInvoiceSlices(kind, in.PeriodStartMs, in.PeriodEndMs, in.AmountCents*10_000)
		if err != nil {
			return err
		}
		var prior int
		if err := conn.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM plan_fee_charges WHERE account_id = ? AND tier = 'unlimited')`, in.AccountID).Scan(&prior); err != nil {
			return fmt.Errorf("unlimited plan: prior fee lookup: %w", err)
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
			res, err := conn.ExecContext(ctx, `
INSERT INTO plan_fee_charges (
    account_id, tier, event_type, model, price_credits, agents, period_start_ms, period_end_ms,
    idempotency_key, created_at_utc, funding
) VALUES (?, 'unlimited', ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				in.AccountID, eventType, model, sl.price, in.Agents, sl.start, sl.end, key,
				now.Format(time.RFC3339Nano), UnlimitedFundingStripe)
			if err != nil {
				return fmt.Errorf("unlimited plan: insert stripe fee: %w", err)
			}
			if i == 0 {
				firstCharge, _ = res.LastInsertId()
			}
			eventType = "renew"
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO unlimited_subscription_invoices (
    stripe_invoice_id, stripe_subscription_id, account_id, charge_id, payment_intent_id, amount_cents, created_at_utc
) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			in.InvoiceID, in.SubscriptionID, in.AccountID, firstCharge, in.PaymentIntentID, in.AmountCents, now.Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("unlimited plan: insert subscription invoice: %w", err)
		}
		st, err := unlimitedStatusTx(ctx, conn, cfg, in.AccountID, now)
		out = st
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
		return []unlimitedSlice{{start: start, end: end, price: totalCredits}}, nil
	}
	n := int64(UnlimitedAnnualSlices)
	if totalCredits < n || end-start < n {
		return nil, ErrUnlimitedInvoiceAmount
	}
	baseDur := (end - start) / n
	durRem := (end - start) % n
	basePrice := totalCredits / n
	priceRem := totalCredits % n
	out := make([]unlimitedSlice, 0, n)
	cursor := start
	for i := int64(0); i < n; i++ {
		dur := baseDur
		if i >= n-durRem {
			dur++
		}
		price := basePrice
		if i >= n-priceRem {
			price++
		}
		if dur <= 0 || price <= 0 {
			return nil, ErrUnlimitedInvoiceAmount
		}
		out = append(out, unlimitedSlice{start: cursor, end: cursor + dur, price: price})
		cursor += dur
	}
	if cursor != end {
		return nil, ErrUnlimitedInvoiceAmount
	}
	return out, nil
}

// SyncUnlimitedSubscriptionSeats sets the subscription quantity and inserts a
// sibling fee row for each open stripe-funded interval whose seat count differs.
// The append-only fee ledger is not updated in place. The newer id wins.
func (s *Store) SyncUnlimitedSubscriptionSeats(ctx context.Context, accountID, subscriptionID string, agents int, now time.Time) (UnlimitedStatus, error) {
	accountID = strings.TrimSpace(accountID)
	subscriptionID = strings.TrimSpace(subscriptionID)
	if !unlimitedAccountIDPattern.MatchString(accountID) || !validUnlimitedStripeID(subscriptionID) || agents < 1 || agents > UnlimitedMaxAgents {
		return UnlimitedStatus{}, ErrPlanInvalidInput
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC()
	cfg := s.unlimitedPlanConfig()
	var out UnlimitedStatus
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var owner string
		err := conn.QueryRowContext(ctx, `
SELECT account_id FROM unlimited_subscriptions WHERE stripe_subscription_id = ?`, subscriptionID).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && owner != accountID) {
			if err == nil && owner != accountID {
				return ErrStripeCustomerMismatch
			}
			return ErrUnlimitedSubscriptionNotFound
		}
		if err != nil {
			return fmt.Errorf("unlimited plan: seat subscription lookup: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `
UPDATE unlimited_subscriptions SET agents = ?, updated_at_utc = ? WHERE stripe_subscription_id = ?`,
			agents, now.Format(time.RFC3339Nano), subscriptionID); err != nil {
			return fmt.Errorf("unlimited plan: update subscription agents: %w", err)
		}
		rows, err := conn.QueryContext(ctx, `
SELECT id, model, period_start_ms, period_end_ms FROM plan_fee_charges
 WHERE account_id = ? AND tier = 'unlimited' AND funding = ? AND period_end_ms > ? AND agents <> ?
   AND `+unrevokedFeeSQL+`
 ORDER BY id ASC`, accountID, UnlimitedFundingStripe, now.UnixMilli(), agents)
		if err != nil {
			return fmt.Errorf("unlimited plan: seat fee lookup: %w", err)
		}
		type fee struct {
			id, start, end int64
			model          string
		}
		var fees []fee
		for rows.Next() {
			var f fee
			if err := rows.Scan(&f.id, &f.model, &f.start, &f.end); err != nil {
				_ = rows.Close()
				return fmt.Errorf("unlimited plan: seat fee scan: %w", err)
			}
			fees = append(fees, f)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
		if len(fees) > 0 {
			if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractUnlimitedSubscriptions); err != nil {
				return err
			}
		}
		price := UnlimitedPriceFor(agents)
		for _, f := range fees {
			key := fmt.Sprintf("stripe-seats:%s:%d:%d", subscriptionID, f.id, agents)
			var seen int
			if err := conn.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM plan_fee_charges WHERE account_id = ? AND idempotency_key = ?)`, accountID, key).Scan(&seen); err != nil {
				return fmt.Errorf("unlimited plan: seat idempotency lookup: %w", err)
			}
			if seen == 1 {
				continue
			}
			model := f.model
			if strings.TrimSpace(model) == "" {
				model = unlimitedCoveredModel(cfg)
			}
			if _, err := conn.ExecContext(ctx, `
INSERT INTO plan_fee_charges (
    account_id, tier, event_type, model, price_credits, agents, period_start_ms, period_end_ms,
    idempotency_key, created_at_utc, funding
) VALUES (?, 'unlimited', 'renew', ?, ?, ?, ?, ?, ?, ?, ?)`,
				accountID, model, price, agents, f.start, f.end, key, now.Format(time.RFC3339Nano), UnlimitedFundingStripe); err != nil {
				return fmt.Errorf("unlimited plan: insert seat sibling: %w", err)
			}
		}
		st, err := unlimitedStatusTx(ctx, conn, cfg, accountID, now)
		out = st
		return err
	})
	if err != nil {
		return UnlimitedStatus{}, err
	}
	return out, nil
}

// SetUnlimitedSubscriptionStatus syncs Stripe's subscription fields. Zero period
// timestamps and agents 0 leave the stored values in place. It does not mint a fee.
func (s *Store) SetUnlimitedSubscriptionStatus(ctx context.Context, subscriptionID, status string, cancelAtPeriodEnd bool, periodStartMs, periodEndMs, trialEndMs int64, agents int, now time.Time) error {
	subscriptionID = strings.TrimSpace(subscriptionID)
	status = normalizeUnlimitedSubStatus(status, "")
	if !validUnlimitedStripeID(subscriptionID) {
		return ErrPlanInvalidInput
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	cancel := 0
	if cancelAtPeriodEnd {
		cancel = 1
	}
	res, err := s.db.ExecContext(ctx, `
UPDATE unlimited_subscriptions SET
    status = ?,
    cancel_at_period_end = ?,
    trial_end_ms = CASE WHEN ? > 0 THEN ? ELSE trial_end_ms END,
    current_period_start_ms = CASE WHEN ? > 0 THEN ? ELSE current_period_start_ms END,
    current_period_end_ms = CASE WHEN ? > 0 THEN ? ELSE current_period_end_ms END,
    agents = CASE WHEN ? BETWEEN 1 AND 2 THEN ? ELSE agents END,
    updated_at_utc = ?
 WHERE stripe_subscription_id = ?`,
		status, cancel, trialEndMs, trialEndMs, periodStartMs, periodStartMs, periodEndMs, periodEndMs,
		agents, agents, now.UTC().Format(time.RFC3339Nano), subscriptionID)
	if err != nil {
		return fmt.Errorf("unlimited plan: update subscription status: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrUnlimitedSubscriptionNotFound
	}
	return nil
}

// LiveUnlimitedSubscription returns the account's live card subscription.
func (s *Store) LiveUnlimitedSubscription(ctx context.Context, accountID string) (UnlimitedSubscription, error) {
	return s.lookupUnlimitedSubscription(ctx, accountID, true)
}

// LatestUnlimitedSubscription returns the newest card subscription, preferring a live one.
func (s *Store) LatestUnlimitedSubscription(ctx context.Context, accountID string) (UnlimitedSubscription, error) {
	return s.lookupUnlimitedSubscription(ctx, accountID, false)
}

func (s *Store) lookupUnlimitedSubscription(ctx context.Context, accountID string, liveOnly bool) (UnlimitedSubscription, error) {
	accountID = strings.TrimSpace(accountID)
	if !unlimitedAccountIDPattern.MatchString(accountID) {
		return UnlimitedSubscription{}, ErrPlanInvalidInput
	}
	q := `
SELECT account_id, stripe_subscription_id, stripe_customer_id, mode, agents, status,
       trial_end_ms, current_period_start_ms, current_period_end_ms, cancel_at_period_end,
       attribution_src, referral_code
  FROM unlimited_subscriptions WHERE account_id = ?`
	if liveOnly {
		q += ` AND status IN (` + unlimitedLiveStatusSQL + `)`
	}
	q += ` ORDER BY CASE WHEN status IN (` + unlimitedLiveStatusSQL + `) THEN 0 ELSE 1 END, id DESC LIMIT 1`
	var sub UnlimitedSubscription
	var cancel int
	err := s.db.QueryRowContext(ctx, q, accountID).Scan(
		&sub.AccountID, &sub.StripeSubscriptionID, &sub.StripeCustomerID, &sub.Mode, &sub.Agents, &sub.Status,
		&sub.TrialEndMs, &sub.CurrentPeriodStartMs, &sub.CurrentPeriodEndMs, &cancel, &sub.AttributionSrc, &sub.ReferralCode)
	if errors.Is(err, sql.ErrNoRows) {
		return UnlimitedSubscription{}, ErrUnlimitedSubscriptionNotFound
	}
	if err != nil {
		return UnlimitedSubscription{}, fmt.Errorf("unlimited plan: load subscription: %w", err)
	}
	sub.CancelAtPeriodEnd = cancel != 0
	return sub, nil
}

// RevokeUnlimitedSubscriptionPayment revokes live stripe-funded periods for a
// payment intent recorded on an unlimited invoice. A payment intent that is not
// one of those invoices returns Handled false and writes nothing.
func (s *Store) RevokeUnlimitedSubscriptionPayment(ctx context.Context, eventID, eventType, paymentIntentID, reason string, now time.Time) (UnlimitedRevokeResult, error) {
	return s.finishUnlimitedPayment(ctx, eventID, eventType, paymentIntentID, reason, "", 0, false, now)
}

// RecordUnlimitedSubscriptionDispute records an open dispute with no PAYG clawback,
// freezes the customer, and revokes live stripe-funded periods.
func (s *Store) RecordUnlimitedSubscriptionDispute(ctx context.Context, eventID, disputeID, paymentIntentID string, amountCredits int64, now time.Time) (UnlimitedRevokeResult, error) {
	if strings.TrimSpace(disputeID) == "" || amountCredits <= 0 {
		return UnlimitedRevokeResult{}, ErrPrepaidInvalid
	}
	return s.finishUnlimitedPayment(ctx, eventID, "charge.dispute.created", paymentIntentID, UnlimitedRevokeReasonStripeDispute, disputeID, amountCredits, true, now)
}

func (s *Store) finishUnlimitedPayment(ctx context.Context, eventID, eventType, paymentIntentID, reason, disputeID string, amountCredits int64, freeze bool, now time.Time) (UnlimitedRevokeResult, error) {
	eventID = strings.TrimSpace(eventID)
	paymentIntentID = strings.TrimSpace(paymentIntentID)
	if eventID == "" || paymentIntentID == "" || !validUnlimitedStripeID(paymentIntentID) {
		return UnlimitedRevokeResult{}, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC()
	var accountID, subID, customerID string
	err := s.db.QueryRowContext(ctx, `
SELECT i.account_id, i.stripe_subscription_id, COALESCE(s.stripe_customer_id, '')
  FROM unlimited_subscription_invoices i
  LEFT JOIN unlimited_subscriptions s ON s.stripe_subscription_id = i.stripe_subscription_id
 WHERE i.payment_intent_id = ? LIMIT 1`, paymentIntentID).Scan(&accountID, &subID, &customerID)
	if errors.Is(err, sql.ErrNoRows) {
		return UnlimitedRevokeResult{}, nil
	}
	if err != nil {
		return UnlimitedRevokeResult{}, fmt.Errorf("unlimited plan: invoice payment lookup: %w", err)
	}
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return applyUnlimitedPaymentTx(ctx, conn, s.unlimitedPlanConfig(), eventID, eventType, paymentIntentID, accountID, subID, customerID, reason, disputeID, amountCredits, freeze, now)
	})
	if err != nil {
		return UnlimitedRevokeResult{}, err
	}
	return UnlimitedRevokeResult{AccountID: accountID, SubscriptionID: subID, Handled: true}, nil
}

func applyUnlimitedPaymentTx(ctx context.Context, conn *sql.Conn, cfg config.UnlimitedPlanConfig, eventID, eventType, paymentIntentID, accountID, subID, customerID, reason, disputeID string, amountCredits int64, freeze bool, now time.Time) error {
	if reason != UnlimitedRevokeReasonStripeRefund && reason != UnlimitedRevokeReasonStripeDispute {
		return ErrPlanInvalidInput
	}
	stamp := now.Format(time.RFC3339Nano)
	var live int
	if err := conn.QueryRowContext(ctx, `
SELECT COUNT(*) FROM plan_fee_charges
 WHERE account_id = ? AND funding = ? AND period_end_ms > ? AND `+unrevokedFeeSQL,
		accountID, UnlimitedFundingStripe, now.UnixMilli()).Scan(&live); err != nil {
		return fmt.Errorf("unlimited plan: live stripe fee count: %w", err)
	}
	ev, err := conn.ExecContext(ctx, `
INSERT OR IGNORE INTO prepaid_stripe_events (event_id, event_type, payment_intent_id, account_id, processed_at_utc)
VALUES (?, ?, ?, ?, ?)`, eventID, eventType, paymentIntentID, accountID, stamp)
	if err != nil {
		return fmt.Errorf("unlimited plan: record stripe event: %w", err)
	}
	if n, _ := ev.RowsAffected(); n == 0 {
		return nil
	}
	if live > 0 && !cfg.RevocationEnabled {
		return ErrUnlimitedRevocationDisabled
	}
	if live > 0 {
		if err := revokeStripeFundedUnlimitedTx(ctx, conn, accountID, reason, eventID, now); err != nil {
			return err
		}
	}
	if _, err := conn.ExecContext(ctx, `
UPDATE unlimited_subscriptions SET status = 'canceled', updated_at_utc = ? WHERE stripe_subscription_id = ?`,
		stamp, subID); err != nil {
		return fmt.Errorf("unlimited plan: cancel subscription row: %w", err)
	}
	if disputeID != "" {
		if _, err := conn.ExecContext(ctx, `
INSERT INTO prepaid_stripe_disputes (
    dispute_id, payment_intent_id, account_id, amount_credits,
    clawed_back_credits, shortfall_credits, status, created_at_utc, updated_at_utc
) VALUES (?, ?, ?, ?, 0, 0, 'open', ?, ?)`,
			strings.TrimSpace(disputeID), paymentIntentID, accountID, amountCredits, stamp, stamp); err != nil {
			return fmt.Errorf("unlimited plan: insert subscription dispute: %w", err)
		}
	}
	if freeze {
		res, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_customers SET dispute_frozen = 1, updated_at_utc = ? WHERE account_id = ?`, stamp, accountID)
		if err != nil {
			return fmt.Errorf("unlimited plan: freeze customer: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 && customerID != "" {
			if _, err := conn.ExecContext(ctx, `
INSERT INTO prepaid_stripe_customers (account_id, stripe_customer_id, dispute_frozen, created_at_utc, updated_at_utc)
VALUES (?, ?, 1, ?, ?)`, accountID, customerID, stamp, stamp); err != nil && !isSQLiteUnique(err) {
				return fmt.Errorf("unlimited plan: insert frozen customer: %w", err)
			}
		}
		if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_auto_recharge
   SET enabled = 0, circuit_open = 1, last_error_code = 'dispute_frozen', updated_at_utc = ?
 WHERE account_id = ?`, stamp, accountID); err != nil {
			return fmt.Errorf("unlimited plan: disable auto-recharge on dispute: %w", err)
		}
	}
	return nil
}

func revokeStripeFundedUnlimitedTx(ctx context.Context, conn *sql.Conn, accountID, reason, eventID string, now time.Time) error {
	rows, err := conn.QueryContext(ctx, `
SELECT id FROM plan_fee_charges
 WHERE account_id = ? AND tier = 'unlimited' AND funding = ? AND period_end_ms > ? AND `+unrevokedFeeSQL,
		accountID, UnlimitedFundingStripe, now.UnixMilli())
	if err != nil {
		return fmt.Errorf("unlimited plan: stripe revoke lookup: %w", err)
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
		if _, err := conn.ExecContext(ctx, `
INSERT INTO plan_fee_revocations (charge_id, account_id, reason, restore_credits, actor, idempotency_key, created_at_utc)
VALUES (?, ?, ?, 0, ?, ?, ?)`,
			id, accountID, reason, UnlimitedRevokeActorStripeWebhook, fmt.Sprintf("stripe-revoke:%s:%d", eventID, id), stamp); err != nil {
			return fmt.Errorf("unlimited plan: revoke stripe fee: %w", err)
		}
	}
	return nil
}

func attachUnlimitedBillingStatus(ctx context.Context, q allowanceDB, cfg config.UnlimitedPlanConfig, accountID string, now time.Time, st *UnlimitedStatus) error {
	st.CancelAtPeriodEnd = false
	st.TrialActive = false
	st.TrialEligible = false
	st.SubscriptionStatus = ""
	st.RenewalDateUTC = ""
	st.TrialEndsUTC = ""
	var fp int
	if err := q.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM unlimited_trial_fingerprints WHERE account_id = ?)`, accountID).Scan(&fp); err != nil {
		return fmt.Errorf("unlimited plan: trial eligibility: %w", err)
	}
	st.TrialEligible = cfg.TrialEnabled && fp == 0
	var mode, status string
	var cancel int
	var trialEnd, periodEnd int64
	err := q.QueryRowContext(ctx, `
SELECT mode, status, cancel_at_period_end, trial_end_ms, current_period_end_ms
  FROM unlimited_subscriptions
 WHERE account_id = ?
 ORDER BY CASE WHEN status IN (`+unlimitedLiveStatusSQL+`) THEN 0 ELSE 1 END, id DESC
 LIMIT 1`, accountID).Scan(&mode, &status, &cancel, &trialEnd, &periodEnd)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("unlimited plan: subscription status: %w", err)
	}
	st.SubscriptionStatus = status
	st.CancelAtPeriodEnd = cancel != 0
	if periodEnd > 0 {
		st.RenewalDateUTC = time.UnixMilli(periodEnd).UTC().Format(time.RFC3339)
	}
	if (mode == "trial" || status == "trialing") && trialEnd > now.UnixMilli() {
		st.TrialActive = true
		st.TrialEndsUTC = time.UnixMilli(trialEnd).UTC().Format(time.RFC3339)
	}
	return nil
}
