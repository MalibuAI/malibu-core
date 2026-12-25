package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Card payment pause (SPEC-052-R008). After CardPaymentFailureLimit failed card
// payments that the buyer started, new card checkouts of the account wait
// CardPaymentPauseTTL. The pause is derived from the recorded failures, so
// nothing has to end it.

const (
	// CardPaymentFailureLimit is how many failures within
	// CardPaymentFailureWindow start a pause.
	CardPaymentFailureLimit  = 4
	CardPaymentFailureWindow = 24 * time.Hour
	// CardPaymentPauseTTL counts from the failure that reached the limit.
	CardPaymentPauseTTL = 24 * time.Hour
	// CardPaymentsPausedCode is the API error code of a paused checkout.
	CardPaymentsPausedCode = "card_payments_paused"
)

const cardPaymentFailureSchema = `
CREATE TABLE IF NOT EXISTS card_payment_failures (
    stripe_charge_id TEXT PRIMARY KEY CHECK(stripe_charge_id <> ''),
    account_id TEXT NOT NULL CHECK(account_id <> ''),
    failed_at_ms INTEGER NOT NULL CHECK(failed_at_ms > 0)
);
CREATE INDEX IF NOT EXISTS idx_card_payment_failures_account ON card_payment_failures(account_id, failed_at_ms);
`

func (s *Store) ensureCardPaymentFailures(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, cardPaymentFailureSchema); err != nil {
		return fmt.Errorf("prepaid stripe: card payment failure schema: %w", err)
	}
	return nil
}

// CardPaymentsPausedError refuses a card checkout until Until.
type CardPaymentsPausedError struct{ Until time.Time }

func (e *CardPaymentsPausedError) Error() string {
	return "prepaid: card payments paused until " + e.Until.UTC().Format(time.RFC3339)
}

// Message is the refusal shown to the buyer. The time is rounded up to the
// minute, so a checkout at the time shown is accepted.
func (e *CardPaymentsPausedError) Message() string {
	until := e.Until.UTC().Add(time.Minute - time.Nanosecond).Truncate(time.Minute)
	return "Too many card payments failed. You can pay by card again after " + until.Format("2006-01-02 15:04") + " UTC. Crypto top-ups still work"
}

// CardPaymentFailure is a failed charge of a payment the buyer started.
type CardPaymentFailure struct {
	ChargeID string
	// CustomerID is the Stripe customer; AccountID is the account the charge
	// itself names, if any.
	CustomerID, AccountID string
	At                    time.Time
}

// RecordCardPaymentFailure stores a failure once per charge and returns the
// account it belongs to. The account is empty, and nothing is stored, when the
// customer is unknown and the charge names no account, or when the two differ.
func (s *Store) RecordCardPaymentFailure(ctx context.Context, f CardPaymentFailure) (accountID string, err error) {
	f.ChargeID, f.CustomerID, f.AccountID = strings.TrimSpace(f.ChargeID), strings.TrimSpace(f.CustomerID), strings.TrimSpace(f.AccountID)
	if f.ChargeID == "" || f.At.UnixMilli() <= 0 {
		return "", ErrPrepaidInvalid
	}
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		accountID = ""
		var bound string
		qErr := conn.QueryRowContext(ctx, `SELECT account_id FROM prepaid_stripe_customers WHERE stripe_customer_id = ? AND stripe_customer_id <> ''`, f.CustomerID).Scan(&bound)
		if qErr != nil && !errors.Is(qErr, sql.ErrNoRows) {
			return fmt.Errorf("prepaid stripe: failed payment customer: %w", qErr)
		}
		switch {
		case bound == "":
			bound = f.AccountID
		case f.AccountID != "" && f.AccountID != bound:
			return nil
		}
		if bound == "" {
			return nil
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO card_payment_failures (stripe_charge_id, account_id, failed_at_ms) VALUES (?, ?, ?) ON CONFLICT(stripe_charge_id) DO NOTHING`,
			f.ChargeID, bound, f.At.UnixMilli()); err != nil {
			return fmt.Errorf("prepaid stripe: record failed payment: %w", err)
		}
		accountID = bound
		return nil
	})
	if err != nil {
		return "", err
	}
	return accountID, nil
}

// CardPaymentsNotPaused returns a *CardPaymentsPausedError while the account's
// card checkouts are paused. Failures before its last successful payment that
// it started itself do not count, so such a payment also ends a pause.
// Failures carry Stripe's charge time and the payment the time it was credited.
// That gap is meant to favour the buyer: failures inside it are forgiven.
// Automatic charges have their own rules and do not ask.
func (s *Store) CardPaymentsNotPaused(ctx context.Context, accountID string, now time.Time) error {
	accountID = strings.TrimSpace(accountID)
	paidMs, err := s.lastBuyerCardPaymentMs(ctx, accountID)
	if err != nil {
		return err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT failed_at_ms FROM card_payment_failures WHERE account_id = ? AND failed_at_ms > ? ORDER BY failed_at_ms`, accountID, paidMs)
	if err != nil {
		return fmt.Errorf("prepaid stripe: failed payments: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var failures []int64
	for rows.Next() {
		var ms int64
		if err := rows.Scan(&ms); err != nil {
			return fmt.Errorf("prepaid stripe: failed payments: %w", err)
		}
		failures = append(failures, ms)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("prepaid stripe: failed payments: %w", err)
	}
	if until := cardPaymentPauseEnd(failures); until > now.UnixMilli() {
		return &CardPaymentsPausedError{Until: time.UnixMilli(until).UTC()}
	}
	return nil
}

// cardPaymentPauseEnd returns when the latest pause ends, or 0 without one.
// Failures are in time order. One during a pause (a page that was still open)
// neither extends it nor counts toward the next.
func cardPaymentPauseEnd(failures []int64) int64 {
	var until int64
	var window []int64
	for _, at := range failures {
		if at < until {
			continue
		}
		for len(window) > 0 && at-window[0] >= CardPaymentFailureWindow.Milliseconds() {
			window = window[1:]
		}
		if window = append(window, at); len(window) >= CardPaymentFailureLimit {
			until, window = at+CardPaymentPauseTTL.Milliseconds(), nil
		}
	}
	return until
}

// lastBuyerCardPaymentMs is when the account's last card payment that it
// started itself was credited: a top-up checkout, or the first invoice of an
// Unlimited subscription. Auto-recharge, renewals and seat changes are left out.
func (s *Store) lastBuyerCardPaymentMs(ctx context.Context, accountID string) (int64, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT COALESCE(MAX(created_at_utc), '') FROM prepaid_stripe_payments WHERE account_id = ?1 AND source = 'checkout'
UNION ALL
SELECT COALESCE(MAX(first_utc), '') FROM (
  SELECT MIN(created_at_utc) AS first_utc FROM unlimited_subscription_invoices
   WHERE account_id = ?1 AND charge_id > 0 GROUP BY stripe_subscription_id)`, accountID)
	if err != nil {
		return 0, fmt.Errorf("prepaid stripe: last card payment: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var last int64
	for rows.Next() {
		var stamp string
		if err := rows.Scan(&stamp); err != nil {
			return 0, fmt.Errorf("prepaid stripe: last card payment: %w", err)
		}
		if stamp == "" {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil {
			return 0, fmt.Errorf("prepaid stripe: last card payment: %w", err)
		}
		last = max(last, at.UnixMilli())
	}
	return last, rows.Err()
}
