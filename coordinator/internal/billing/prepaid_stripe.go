package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// StripeDepositRail is the canonical rail identifier for Stripe card top-ups.
	StripeDepositRail = "stripe_card"

	stripePayerKey = "stripe"

	// Default auto-recharge settings (in micro-USD credits: 1 USD = 1,000,000 credits).
	DefaultAutoRechargeTriggerCredits    int64 = 5_000_000   // $5.00
	DefaultAutoRechargeAmountCredits     int64 = 25_000_000  // $25.00
	DefaultAutoRechargeMonthlyCapCredits int64 = 200_000_000 // $200.00
	MinAutoRechargeTriggerCredits        int64 = 1_000_000   // $1.00

	stripeAutoRechargeSuccessCooldown = 15 * time.Minute
	stripeAutoRechargeMaxFailures     = 3
)

var (
	// ErrStripeCustomerMismatch indicates a webhook's Stripe customer does not match the bound account.
	ErrStripeCustomerMismatch = errors.New("prepaid: stripe customer does not match account")
	// ErrStripeAccountFrozen indicates the account is frozen by an open Stripe
	// dispute or an account freeze.
	ErrStripeAccountFrozen = errors.New("prepaid: account frozen")
	// ErrStripeNoPaymentMethod indicates auto-recharge cannot be enabled without a saved card.
	ErrStripeNoPaymentMethod = errors.New("prepaid: no saved stripe payment method")
	// ErrStripeInvalidAutoRecharge indicates invalid auto-recharge bounds.
	ErrStripeInvalidAutoRecharge = errors.New("prepaid: invalid auto-recharge settings")
	// ErrStripePaymentNotFound indicates a refund or dispute arrived before the payment was credited.
	ErrStripePaymentNotFound = errors.New("prepaid: stripe payment not found")
	// ErrStripeDisputeNotFound indicates a dispute.closed event arrived before dispute.created.
	ErrStripeDisputeNotFound = errors.New("prepaid: stripe dispute not found")
)

const prepaidStripeSchema = `
CREATE TABLE IF NOT EXISTS prepaid_stripe_customers (
    account_id TEXT PRIMARY KEY,
    stripe_customer_id TEXT NOT NULL UNIQUE,
    default_payment_method_id TEXT NOT NULL DEFAULT '',
    card_brand TEXT NOT NULL DEFAULT '',
    card_last4 TEXT NOT NULL DEFAULT '',
    dispute_frozen INTEGER NOT NULL DEFAULT 0 CHECK(dispute_frozen IN (0, 1)),
    clawback_owed_credits INTEGER NOT NULL DEFAULT 0 CHECK(clawback_owed_credits >= 0),
    created_at_utc TEXT NOT NULL,
    updated_at_utc TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS prepaid_stripe_events (
    event_id TEXT PRIMARY KEY,
    event_type TEXT NOT NULL,
    payment_intent_id TEXT NOT NULL DEFAULT '',
    account_id TEXT NOT NULL DEFAULT '',
    processed_at_utc TEXT NOT NULL
);
CREATE TRIGGER IF NOT EXISTS prepaid_stripe_events_no_delete
BEFORE DELETE ON prepaid_stripe_events BEGIN SELECT RAISE(ABORT, 'prepaid_stripe_events is append-only'); END;
CREATE TABLE IF NOT EXISTS prepaid_stripe_payments (
    payment_intent_id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL,
    stripe_customer_id TEXT NOT NULL DEFAULT '',
    checkout_session_id TEXT NOT NULL DEFAULT '',
    source TEXT NOT NULL CHECK(source IN ('checkout', 'auto_recharge')),
    credited_credits INTEGER NOT NULL CHECK(credited_credits > 0),
    clawback_offset_credits INTEGER NOT NULL DEFAULT 0 CHECK(clawback_offset_credits >= 0),
    refunded_credits INTEGER NOT NULL DEFAULT 0 CHECK(refunded_credits >= 0),
    refund_deferred_credits INTEGER NOT NULL DEFAULT 0 CHECK(refund_deferred_credits >= 0),
    created_at_utc TEXT NOT NULL,
    updated_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_prepaid_stripe_payments_account ON prepaid_stripe_payments(account_id, created_at_utc);
CREATE TABLE IF NOT EXISTS prepaid_stripe_disputes (
    dispute_id TEXT PRIMARY KEY,
    payment_intent_id TEXT NOT NULL,
    account_id TEXT NOT NULL,
    amount_credits INTEGER NOT NULL CHECK(amount_credits > 0),
    clawed_back_credits INTEGER NOT NULL DEFAULT 0 CHECK(clawed_back_credits >= 0),
    shortfall_credits INTEGER NOT NULL DEFAULT 0 CHECK(shortfall_credits >= 0),
    status TEXT NOT NULL CHECK(status IN ('open', 'won', 'lost')),
    created_at_utc TEXT NOT NULL,
    updated_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_prepaid_stripe_disputes_account ON prepaid_stripe_disputes(account_id, status);
CREATE INDEX IF NOT EXISTS idx_prepaid_stripe_disputes_acct_pi_status ON prepaid_stripe_disputes(account_id, payment_intent_id, status);
CREATE TABLE IF NOT EXISTS prepaid_stripe_auto_recharge (
    account_id TEXT PRIMARY KEY,
    enabled INTEGER NOT NULL DEFAULT 0 CHECK(enabled IN (0, 1)),
    trigger_credits INTEGER NOT NULL DEFAULT 5000000 CHECK(trigger_credits >= 1000000),
    recharge_credits INTEGER NOT NULL DEFAULT 25000000 CHECK(recharge_credits >= 1000000),
    monthly_cap_credits INTEGER NOT NULL DEFAULT 200000000 CHECK(monthly_cap_credits >= 1000000),
    monthly_period_ym TEXT NOT NULL DEFAULT '',
    monthly_recharged_credits INTEGER NOT NULL DEFAULT 0 CHECK(monthly_recharged_credits >= 0),
    consecutive_failures INTEGER NOT NULL DEFAULT 0 CHECK(consecutive_failures >= 0),
    circuit_open INTEGER NOT NULL DEFAULT 0 CHECK(circuit_open IN (0, 1)),
    last_error_code TEXT NOT NULL DEFAULT '',
    cooldown_until_utc TEXT NOT NULL DEFAULT '',
    recharge_seq INTEGER NOT NULL DEFAULT 0 CHECK(recharge_seq >= 0),
    inflight_attempt_id TEXT NOT NULL DEFAULT '',
    inflight_until_utc TEXT NOT NULL DEFAULT '',
    last_recharged_at_utc TEXT NOT NULL DEFAULT '',
    updated_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_prepaid_stripe_ar_enabled ON prepaid_stripe_auto_recharge(enabled, circuit_open, cooldown_until_utc) WHERE enabled = 1 AND circuit_open = 0;
`

func (s *Store) ensurePrepaidStripeTables(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, prepaidStripeSchema); err != nil {
		return fmt.Errorf("prepaid stripe schema: %w", err)
	}
	exists, err := s.columnExists(ctx, "prepaid_stripe_payments", "refund_deferred_credits")
	if err != nil {
		return fmt.Errorf("prepaid stripe: check refund_deferred_credits: %w", err)
	}
	if !exists {
		if err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
			inTxExists, err := tableHasColumn(ctx, conn, "prepaid_stripe_payments", "refund_deferred_credits")
			if err != nil {
				return fmt.Errorf("prepaid stripe: recheck refund_deferred_credits: %w", err)
			}
			if inTxExists {
				return nil
			}
			if _, err := conn.ExecContext(ctx, `ALTER TABLE prepaid_stripe_payments ADD COLUMN refund_deferred_credits INTEGER NOT NULL DEFAULT 0 CHECK(refund_deferred_credits >= 0)`); err != nil {
				return fmt.Errorf("prepaid stripe: migrate refund_deferred_credits: %w", err)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func stripeTxHashKey(paymentIntentID string) string {
	return "stripe:" + strings.TrimSpace(paymentIntentID)
}

func stripeTxNonceKey(paymentIntentID string) string {
	return "tx:" + stripeTxHashKey(paymentIntentID)
}

// StripeCustomer is the persisted per-account Stripe customer binding and card/dispute state.
type StripeCustomer struct {
	AccountID              string
	StripeCustomerID       string
	DefaultPaymentMethodID string
	CardBrand              string
	CardLast4              string
	DisputeFrozen          bool
	ClawbackOwedCredits    int64
}

// StripeDepositInput carries a verified Stripe payment credit.
type StripeDepositInput struct {
	EventID           string
	EventType         string
	PaymentIntentID   string
	AccountID         string
	StripeCustomerID  string
	CheckoutSessionID string
	Source            string // "checkout" or "auto_recharge"
	AmountCredits     int64
	SavePaymentMethod bool
	PaymentMethodID   string
	CardBrand         string
	CardLast4         string
	CardFingerprint   string
	PromoCode         string
}

// StripeDepositResult reports the outcome of CreditStripeDeposit.
type StripeDepositResult struct {
	AlreadyProcessed bool
	AlreadyCredited  bool
	NetPaidCredits   int64
	ClawbackOffset   int64
}

// AutoRechargeSettings is the buyer-facing and internal auto-recharge state.
type AutoRechargeSettings struct {
	AccountID               string
	Enabled                 bool
	TriggerCredits          int64
	RechargeCredits         int64
	MonthlyCapCredits       int64
	MonthlyPeriodYM         string
	MonthlyRechargedCredits int64
	ConsecutiveFailures     int
	CircuitOpen             bool
	LastErrorCode           string
	CooldownUntilUTC        string
	LastRechargedAtUTC      string
	HasPaymentMethod        bool
	CardBrand               string
	CardLast4               string
	DisputeFrozen           bool
	AccountFrozen           bool
	ClawbackOwedCredits     int64
}

// AutoRechargePatch represents a partial update to auto-recharge settings.
type AutoRechargePatch struct {
	Enabled           *bool
	TriggerCredits    *int64
	RechargeCredits   *int64
	MonthlyCapCredits *int64
}

// AutoRechargeLimits holds coordinator-configured bounds for auto-recharge validation.
type AutoRechargeLimits struct {
	MinTopUpCredits     int64
	MaxTopUpCredits     int64
	MaxMonthlyCapCredit int64
}

// ClaimedAutoRecharge is one account atomically leased for an off-session Stripe charge.
type ClaimedAutoRecharge struct {
	AccountID        string
	AttemptID        string
	StripeCustomerID string
	PaymentMethodID  string
	RechargeCredits  int64
}

// GetStripeCustomer returns the account's Stripe customer binding, if any.
func (s *Store) GetStripeCustomer(ctx context.Context, accountID string) (StripeCustomer, bool, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return StripeCustomer{}, false, ErrPrepaidInvalid
	}
	var c StripeCustomer
	var frozen int
	err := s.db.QueryRowContext(ctx, `
SELECT account_id, stripe_customer_id, default_payment_method_id, card_brand, card_last4,
       dispute_frozen, clawback_owed_credits
  FROM prepaid_stripe_customers
 WHERE account_id = ?`, accountID).Scan(
		&c.AccountID, &c.StripeCustomerID, &c.DefaultPaymentMethodID,
		&c.CardBrand, &c.CardLast4, &frozen, &c.ClawbackOwedCredits,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return StripeCustomer{}, false, nil
	}
	if err != nil {
		return StripeCustomer{}, false, fmt.Errorf("prepaid stripe: get customer: %w", err)
	}
	c.DisputeFrozen = frozen != 0
	return c, true, nil
}

// BindStripeCustomer atomically binds accountID to stripeCustomerID if not already bound,
// returning the canonical StripeCustomer record.
func (s *Store) BindStripeCustomer(ctx context.Context, accountID, stripeCustomerID string, now time.Time) (StripeCustomer, error) {
	accountID = strings.TrimSpace(accountID)
	stripeCustomerID = strings.TrimSpace(stripeCustomerID)
	if accountID == "" || stripeCustomerID == "" {
		return StripeCustomer{}, ErrPrepaidInvalid
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	var out StripeCustomer
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var frozen int
		err := conn.QueryRowContext(ctx, `
SELECT account_id, stripe_customer_id, default_payment_method_id, card_brand, card_last4,
       dispute_frozen, clawback_owed_credits
  FROM prepaid_stripe_customers
 WHERE account_id = ?`, accountID).Scan(
			&out.AccountID, &out.StripeCustomerID, &out.DefaultPaymentMethodID,
			&out.CardBrand, &out.CardLast4, &frozen, &out.ClawbackOwedCredits,
		)
		if err == nil {
			out.DisputeFrozen = frozen != 0
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("prepaid stripe: lookup customer: %w", err)
		}
		if closed, err := accountClosedQ(ctx, conn, accountID); err != nil {
			return err
		} else if closed {
			// A checkout that raced the closure: no new Stripe customer.
			return ErrStripeAccountFrozen
		}
		if err := checkSubCustomerOwnerTx(ctx, conn, accountID, stripeCustomerID); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO prepaid_stripe_customers (
    account_id, stripe_customer_id, created_at_utc, updated_at_utc
) VALUES (?, ?, ?, ?)`, accountID, stripeCustomerID, stamp, stamp); err != nil {
			return fmt.Errorf("prepaid stripe: insert customer: %w", err)
		}
		out = StripeCustomer{
			AccountID:        accountID,
			StripeCustomerID: stripeCustomerID,
		}
		return nil
	})
	return out, err
}

// CreditStripeDeposit idempotently credits a verified Stripe payment in a single
// BEGIN IMMEDIATE transaction. Deduplicates on both event_id and payment_intent_id,
// verifies customer-to-account binding, offsets any outstanding clawback_owed_credits
// before adding to prepaid_balances.paid_credits, and excludes Stripe deposits from
// crypto referral bonuses.
func (s *Store) CreditStripeDeposit(ctx context.Context, in StripeDepositInput, now time.Time) (StripeDepositResult, error) {
	in.EventID = strings.TrimSpace(in.EventID)
	in.EventType = strings.TrimSpace(in.EventType)
	in.PaymentIntentID = strings.TrimSpace(in.PaymentIntentID)
	in.AccountID = strings.TrimSpace(in.AccountID)
	in.StripeCustomerID = strings.TrimSpace(in.StripeCustomerID)
	in.CheckoutSessionID = strings.TrimSpace(in.CheckoutSessionID)
	in.PaymentMethodID = strings.TrimSpace(in.PaymentMethodID)
	if in.Source == "" {
		in.Source = "checkout"
	}
	if in.EventID == "" || in.PaymentIntentID == "" || in.AccountID == "" || in.AmountCredits <= 0 {
		return StripeDepositResult{}, ErrPrepaidInvalid
	}
	if in.Source != "checkout" && in.Source != "auto_recharge" {
		return StripeDepositResult{}, ErrPrepaidInvalid
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	txHashKey := stripeTxHashKey(in.PaymentIntentID)
	nonceKey := stripeTxNonceKey(in.PaymentIntentID)

	var res StripeDepositResult
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		// 1. Verify customer-to-account binding before recording event so a spoofed
		// or mismatched payload fails closed.
		var boundCustomerID string
		var clawbackOwed int64
		err := conn.QueryRowContext(ctx, `
SELECT stripe_customer_id, clawback_owed_credits
  FROM prepaid_stripe_customers
 WHERE account_id = ?`, in.AccountID).Scan(&boundCustomerID, &clawbackOwed)
		switch {
		case err == nil:
			if in.StripeCustomerID == "" || boundCustomerID != in.StripeCustomerID {
				return ErrStripeCustomerMismatch
			}
		case errors.Is(err, sql.ErrNoRows):
			if in.StripeCustomerID == "" {
				return ErrStripeCustomerMismatch
			}
			// Reject if this Stripe customer belongs to a different account.
			var otherAccount string
			oErr := conn.QueryRowContext(ctx, `
SELECT account_id FROM prepaid_stripe_customers WHERE stripe_customer_id = ?`, in.StripeCustomerID).Scan(&otherAccount)
			if oErr == nil && otherAccount != in.AccountID {
				return ErrStripeCustomerMismatch
			}
			if oErr != nil && !errors.Is(oErr, sql.ErrNoRows) {
				return fmt.Errorf("prepaid stripe: lookup customer owner: %w", oErr)
			}
			if err := checkSubCustomerOwnerTx(ctx, conn, in.AccountID, in.StripeCustomerID); err != nil {
				return err
			}
			if _, err := conn.ExecContext(ctx, `
INSERT INTO prepaid_stripe_customers (account_id, stripe_customer_id, created_at_utc, updated_at_utc)
VALUES (?, ?, ?, ?)`, in.AccountID, in.StripeCustomerID, stamp, stamp); err != nil {
				return fmt.Errorf("prepaid stripe: bind customer: %w", err)
			}
		default:
			return fmt.Errorf("prepaid stripe: lookup customer: %w", err)
		}

		// 2. Event-level idempotency.
		evRes, err := conn.ExecContext(ctx, `
INSERT OR IGNORE INTO prepaid_stripe_events (event_id, event_type, payment_intent_id, account_id, processed_at_utc)
VALUES (?, ?, ?, ?, ?)`, in.EventID, in.EventType, in.PaymentIntentID, in.AccountID, stamp)
		if err != nil {
			return fmt.Errorf("prepaid stripe: record event: %w", err)
		}
		if n, _ := evRes.RowsAffected(); n == 0 {
			res.AlreadyProcessed = true
			return nil
		}
		// A subscription invoice PI is never a deposit (tx rolls back the event row).
		var subPI int
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM unlimited_subscription_invoices WHERE payment_intent_id = ?)`, in.PaymentIntentID).Scan(&subPI); err != nil {
			return fmt.Errorf("prepaid stripe: subscription payment lookup: %w", err)
		}
		if subPI == 1 {
			return ErrUnlimitedPaymentIntentUsed
		}

		// 3. PaymentIntent-level idempotency (checkout.session.completed + payment_intent.succeeded
		// both fire for one checkout; credit at most once, but ALWAYS record card fingerprint
		// and book/backfill any checkout promo grant regardless of webhook arrival order).
		var existingAcct string
		err = conn.QueryRowContext(ctx, `
SELECT account_id FROM prepaid_payments WHERE tx_hash = ? LIMIT 1`, txHashKey).Scan(&existingAcct)
		if err == nil {
			res.AlreadyCredited = true
			if in.SavePaymentMethod && in.PaymentMethodID != "" {
				if err := saveStripePaymentMethodTx(ctx, conn, in.AccountID, in.PaymentMethodID, in.CardBrand, in.CardLast4, stamp); err != nil {
					return err
				}
			}
			if in.CardFingerprint != "" {
				if err := recordAccountCardFingerprintTx(ctx, conn, in.AccountID, in.CardFingerprint, "stripe_payg", now); err != nil {
					return err
				}
			}
			if in.Source == "checkout" && strings.TrimSpace(in.PromoCode) != "" {
				var hasExistingGrant int
				if gErr := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pending_promo_grants WHERE payment_intent_id = ?)`, in.PaymentIntentID).Scan(&hasExistingGrant); gErr != nil {
					return fmt.Errorf("prepaid stripe: check existing grant: %w", gErr)
				}
				priorPurchase := true
				var baselineSpend int64
				if hasExistingGrant == 0 {
					var pErr error
					priorPurchase, pErr = hasPriorPurchaseExcludingStripePITx(ctx, conn, in.AccountID, in.PaymentIntentID)
					if pErr != nil {
						return pErr
					}
					baselineSpend, pErr = stripePromoPaidSpendCreditsTx(ctx, conn, in.AccountID)
					if pErr != nil {
						return pErr
					}
				}
				if err := bookStripePaygPromoTx(ctx, conn, in.AccountID, in.PaymentIntentID, in.CheckoutSessionID, in.PromoCode, in.CardFingerprint, in.AmountCredits, priorPurchase, baselineSpend, now); err != nil {
					return err
				}
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("prepaid stripe: check payment intent: %w", err)
		}

		// Snapshot prior purchase and baseline metered paid spend BEFORE inserting this deposit.
		priorPurchase, err := hasPriorPurchaseTx(ctx, conn, in.AccountID)
		if err != nil {
			return err
		}
		baselinePaidSpend, err := stripePromoPaidSpendCreditsTx(ctx, conn, in.AccountID)
		if err != nil {
			return err
		}

		// 4. Offset only settled clawback_owed_credits (excluding tentative
		// shortfalls and un-reversed stripe_dispute promo clawbacks from still-open
		// disputes) so an intervening deposit cannot be destroyed if an open
		// dispute later closes won.
		openTentativeOwed, err := openDisputeTentativeOwedTx(ctx, conn, in.AccountID)
		if err != nil {
			return err
		}
		settledClawbackOwed := max(clawbackOwed-openTentativeOwed, 0)
		offset := min(in.AmountCredits, settledClawbackOwed)
		netPaid := in.AmountCredits - offset
		if offset > 0 {
			if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_customers
   SET clawback_owed_credits = clawback_owed_credits - ?, updated_at_utc = ?
 WHERE account_id = ?`, offset, stamp, in.AccountID); err != nil {
				return fmt.Errorf("prepaid stripe: offset clawback: %w", err)
			}
		}

		// 5. Append immutable prepaid_payments row and stripe payment tracking row.
		if _, err := conn.ExecContext(ctx, `
INSERT INTO prepaid_payments (
    payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before,
    status, tx_hash, created_at_utc, checked_at_utc, closed_at_utc
) VALUES (?, ?, ?, ?, ?, 0, ?, 'credited', ?, ?, ?, ?)`,
			stripePayerKey, nonceKey, in.AccountID, StripeDepositRail, in.AmountCredits,
			now.UTC().Unix(), txHashKey, stamp, stamp, stamp); err != nil {
			return fmt.Errorf("prepaid stripe: insert prepaid_payment: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO prepaid_stripe_payments (
    payment_intent_id, account_id, stripe_customer_id, checkout_session_id,
    source, credited_credits, clawback_offset_credits, refunded_credits,
    created_at_utc, updated_at_utc
) VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?, ?)`,
			in.PaymentIntentID, in.AccountID, in.StripeCustomerID, in.CheckoutSessionID,
			in.Source, in.AmountCredits, offset, stamp, stamp); err != nil {
			return fmt.Errorf("prepaid stripe: insert stripe_payment: %w", err)
		}

		// 6. Credit netPaid to prepaid_balances.paid_credits (no affiliate referral bonus on cards).
		if netPaid > 0 {
			if _, err := conn.ExecContext(ctx, `
INSERT INTO prepaid_balances (account_id, paid_credits) VALUES (?, ?)
ON CONFLICT(account_id) DO UPDATE SET paid_credits = paid_credits + excluded.paid_credits`,
				in.AccountID, netPaid); err != nil {
				return fmt.Errorf("prepaid stripe: credit balance: %w", err)
			}
		}

		// 6b. If this credit came from auto_recharge, account for monthly cap
		// atomically here so both synchronous and webhook-reconciled charges
		// are counted exactly once.
		if in.Source == "auto_recharge" {
			currentYM := now.UTC().Format("2006-01")
			if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_auto_recharge
   SET monthly_recharged_credits = CASE WHEN monthly_period_ym = ? THEN monthly_recharged_credits + ? ELSE ? END,
       monthly_period_ym = ?,
       last_recharged_at_utc = ?,
       updated_at_utc = ?
 WHERE account_id = ?`,
				currentYM, in.AmountCredits, in.AmountCredits, currentYM, stamp, stamp, in.AccountID); err != nil {
				return fmt.Errorf("prepaid stripe: account monthly auto-recharge: %w", err)
			}
		}

		// 7. Save payment method if requested and reset auto-recharge circuit breaker.
		if in.SavePaymentMethod && in.PaymentMethodID != "" {
			if err := saveStripePaymentMethodTx(ctx, conn, in.AccountID, in.PaymentMethodID, in.CardBrand, in.CardLast4, stamp); err != nil {
				return err
			}
		}
		// 8. Record card fingerprint on ALL Stripe PAYG payments (anti-farming)
		// and book opt-in Spend-to-Unlock promo grants (checkout only, never auto_recharge).
		if in.CardFingerprint != "" {
			if err := recordAccountCardFingerprintTx(ctx, conn, in.AccountID, in.CardFingerprint, "stripe_payg", now); err != nil {
				return err
			}
		}
		if in.Source == "checkout" && strings.TrimSpace(in.PromoCode) != "" {
			if err := bookStripePaygPromoTx(ctx, conn, in.AccountID, in.PaymentIntentID, in.CheckoutSessionID, in.PromoCode, in.CardFingerprint, in.AmountCredits, priorPurchase, baselinePaidSpend, now); err != nil {
				return err
			}
		}

		res.NetPaidCredits = netPaid
		res.ClawbackOffset = offset
		return nil
	})
	return res, err
}

func saveStripePaymentMethodTx(ctx context.Context, conn *sql.Conn, accountID, pmID, brand, last4, stamp string) error {
	if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_customers
   SET default_payment_method_id = ?, card_brand = ?, card_last4 = ?, updated_at_utc = ?
 WHERE account_id = ?`,
		pmID, strings.TrimSpace(brand), strings.TrimSpace(last4), stamp, accountID); err != nil {
		return fmt.Errorf("prepaid stripe: save payment method: %w", err)
	}
	// Reset circuit breaker when buyer successfully saves a fresh card.
	if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_auto_recharge
   SET circuit_open = 0, consecutive_failures = 0, last_error_code = '', cooldown_until_utc = '', updated_at_utc = ?
 WHERE account_id = ?`, stamp, accountID); err != nil {
		return fmt.Errorf("prepaid stripe: reset breaker on card save: %w", err)
	}
	return nil
}

// ApplyStripeRefund idempotently applies a cumulative refund amount for a
// Stripe payment_intent_id, deducting at most the account's unspent/unheld
// paid credits so BalanceConservation is never violated. Any shortfall is
// recorded in clawback_owed_credits and disables auto-recharge. When the refund
// exceeds unspent balance, live Unlimited Plan periods are revoked first and
// the unused value of their fees restored, so the refund is taken from them
// (unlimited_plan.revocation_enabled).
func (s *Store) ApplyStripeRefund(ctx context.Context, eventID, paymentIntentID string, cumulativeRefundedCredits int64, now time.Time) (bool, error) {
	eventID = strings.TrimSpace(eventID)
	paymentIntentID = strings.TrimSpace(paymentIntentID)
	if eventID == "" || paymentIntentID == "" || cumulativeRefundedCredits < 0 {
		return false, ErrPrepaidInvalid
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	var alreadyProcessed bool
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		evRes, err := conn.ExecContext(ctx, `
INSERT OR IGNORE INTO prepaid_stripe_events (event_id, event_type, payment_intent_id, account_id, processed_at_utc)
VALUES (?, 'charge.refunded', ?, '', ?)`, eventID, paymentIntentID, stamp)
		if err != nil {
			return fmt.Errorf("prepaid stripe: record refund event: %w", err)
		}
		if n, _ := evRes.RowsAffected(); n == 0 {
			alreadyProcessed = true
			return nil
		}

		var accountID string
		var credited, prevRefunded, prevDeferred int64
		err = conn.QueryRowContext(ctx, `
SELECT account_id, credited_credits, refunded_credits, refund_deferred_credits
  FROM prepaid_stripe_payments
 WHERE payment_intent_id = ?`, paymentIntentID).Scan(&accountID, &credited, &prevRefunded, &prevDeferred)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrStripePaymentNotFound
		}
		if err != nil {
			return fmt.Errorf("prepaid stripe: lookup payment for refund: %w", err)
		}
		_, _ = conn.ExecContext(ctx, `UPDATE prepaid_stripe_events SET account_id = ? WHERE event_id = ?`, accountID, eventID)

		capped := min(cumulativeRefundedCredits, credited)
		refundInc := max(capped-prevRefunded, 0)
		// Guard against double-clawback if a dispute already clawed back part or all
		// of this payment_intent_id before charge.refunded arrived. Any refund slice
		// covered by active/lost disputes is tracked in refund_deferred_credits so a
		// subsequent won/warning_closed dispute absorbs it instead of double-restoring
		// credits or wiping owed clawback.
		var disputedTotal int64
		if err := conn.QueryRowContext(ctx, `
SELECT COALESCE(SUM(clawed_back_credits + shortfall_credits), 0)
  FROM prepaid_stripe_disputes
 WHERE payment_intent_id = ? AND status IN ('open', 'lost')`, paymentIntentID).Scan(&disputedTotal); err != nil {
			return fmt.Errorf("prepaid stripe: lookup dispute clawback for refund: %w", err)
		}
		alreadyCollectedByRefund := max(prevRefunded-prevDeferred, 0)
		alreadyTaken := alreadyCollectedByRefund + disputedTotal
		delta := capped - alreadyTaken
		if delta <= 0 {
			if refundInc > 0 {
				if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_payments
   SET refunded_credits = ?,
       refund_deferred_credits = refund_deferred_credits + ?,
       updated_at_utc = ?
 WHERE payment_intent_id = ?`,
					capped, refundInc, stamp, paymentIntentID); err != nil {
					return fmt.Errorf("prepaid stripe: update refunded_credits: %w", err)
				}
			}
			return reconcileStripePromoOnRefundTx(ctx, conn, eventID, paymentIntentID, accountID, credited, capped, now)
		}
		newDeferred := max(prevDeferred+refundInc-delta, 0)

		bal, err := prepaidBalance(ctx, conn, accountID)
		if err != nil {
			return err
		}
		// A refund reaching past unspent balance into spent credits, such as
		// an Unlimited Plan fee, ends the plan and turns the unused value of
		// its fees back into balance first, so the refund is taken from them
		// rather than left as a clawback on top of a fee for service never
		// delivered. Days already served stay paid for.
		if delta > bal.RawUSDCAvailable() && s.unlimitedPlanConfig().RevocationEnabled {
			n, _, err := revokeUnlimitedTx(ctx, conn, accountID, 0, UnlimitedFundingBalance, UnlimitedRevokeReasonStripeRefund,
				UnlimitedRevokeActorStripeWebhook, unlimitedRestoreUnused, "", now)
			if err != nil {
				return fmt.Errorf("prepaid stripe: revoke unlimited plan on refund: %w", err)
			}
			if n > 0 {
				if bal, err = prepaidBalance(ctx, conn, accountID); err != nil {
					return err
				}
			}
		}
		deducted := min(delta, bal.RawUSDCAvailable())
		shortfall := delta - deducted

		if deducted > 0 {
			if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_balances SET paid_credits = paid_credits - ? WHERE account_id = ?`,
				deducted, accountID); err != nil {
				return fmt.Errorf("prepaid stripe: refund deduct balance: %w", err)
			}
		}
		if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_payments SET refunded_credits = ?, refund_deferred_credits = ?, updated_at_utc = ? WHERE payment_intent_id = ?`,
			capped, newDeferred, stamp, paymentIntentID); err != nil {
			return fmt.Errorf("prepaid stripe: update refunded_credits: %w", err)
		}
		if err := reconcileStripePromoOnRefundTx(ctx, conn, eventID, paymentIntentID, accountID, credited, capped, now); err != nil {
			return err
		}
		if shortfall > 0 {
			if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_customers
   SET clawback_owed_credits = clawback_owed_credits + ?, updated_at_utc = ?
 WHERE account_id = ?`, shortfall, stamp, accountID); err != nil {
				return fmt.Errorf("prepaid stripe: record refund shortfall: %w", err)
			}
			if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_auto_recharge
   SET enabled = 0, last_error_code = 'refund_shortfall', updated_at_utc = ?
 WHERE account_id = ?`, stamp, accountID); err != nil {
				return fmt.Errorf("prepaid stripe: disable auto-recharge on shortfall: %w", err)
			}
		}
		return nil
	})
	return alreadyProcessed, err
}

// ApplyStripeDisputeCreated idempotently records an open dispute, applies a
// conservation-safe clawback, freezes the account (blocking new inference admits,
// checkouts, and auto-recharge), and disables auto-recharge. The freeze blocks
// Unlimited Plan admission; any plan revocation waits for a lost outcome.
func (s *Store) ApplyStripeDisputeCreated(ctx context.Context, eventID, disputeID, paymentIntentID string, amountCredits int64, now time.Time) (bool, error) {
	eventID = strings.TrimSpace(eventID)
	disputeID = strings.TrimSpace(disputeID)
	paymentIntentID = strings.TrimSpace(paymentIntentID)
	if eventID == "" || disputeID == "" || paymentIntentID == "" || amountCredits <= 0 {
		return false, ErrPrepaidInvalid
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	var alreadyProcessed bool
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		evRes, err := conn.ExecContext(ctx, `
INSERT OR IGNORE INTO prepaid_stripe_events (event_id, event_type, payment_intent_id, account_id, processed_at_utc)
VALUES (?, 'charge.dispute.created', ?, '', ?)`, eventID, paymentIntentID, stamp)
		if err != nil {
			return fmt.Errorf("prepaid stripe: record dispute event: %w", err)
		}
		if n, _ := evRes.RowsAffected(); n == 0 {
			alreadyProcessed = true
			return nil
		}

		var existing string
		if err := conn.QueryRowContext(ctx, `SELECT dispute_id FROM prepaid_stripe_disputes WHERE dispute_id = ?`, disputeID).Scan(&existing); err == nil {
			return nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("prepaid stripe: check dispute: %w", err)
		}

		var accountID string
		var credited, refunded, refundDeferred int64
		err = conn.QueryRowContext(ctx, `
SELECT account_id, credited_credits, refunded_credits, refund_deferred_credits
  FROM prepaid_stripe_payments
 WHERE payment_intent_id = ?`, paymentIntentID).Scan(&accountID, &credited, &refunded, &refundDeferred)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrStripePaymentNotFound
		}
		if err != nil {
			return fmt.Errorf("prepaid stripe: lookup payment for dispute: %w", err)
		}
		_, _ = conn.ExecContext(ctx, `UPDATE prepaid_stripe_events SET account_id = ? WHERE event_id = ?`, accountID, eventID)

		var otherDisputed int64
		if err := conn.QueryRowContext(ctx, `
SELECT COALESCE(SUM(clawed_back_credits + shortfall_credits), 0)
  FROM prepaid_stripe_disputes
 WHERE payment_intent_id = ? AND status IN ('open', 'lost')`, paymentIntentID).Scan(&otherDisputed); err != nil {
			return fmt.Errorf("prepaid stripe: lookup existing disputes for pi: %w", err)
		}
		alreadyTaken := max(refunded-refundDeferred, 0) + otherDisputed
		remaining := max(credited-alreadyTaken, 0)
		target := min(amountCredits, remaining)
		bal, err := prepaidBalance(ctx, conn, accountID)
		if err != nil {
			return err
		}
		deducted := min(target, bal.RawUSDCAvailable())
		shortfall := target - deducted

		if deducted > 0 {
			if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_balances SET paid_credits = paid_credits - ? WHERE account_id = ?`,
				deducted, accountID); err != nil {
				return fmt.Errorf("prepaid stripe: dispute deduct balance: %w", err)
			}
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO prepaid_stripe_disputes (
    dispute_id, payment_intent_id, account_id, amount_credits,
    clawed_back_credits, shortfall_credits, status, created_at_utc, updated_at_utc
) VALUES (?, ?, ?, ?, ?, ?, 'open', ?, ?)`,
			disputeID, paymentIntentID, accountID, amountCredits, deducted, shortfall, stamp, stamp); err != nil {
			return fmt.Errorf("prepaid stripe: insert dispute: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_customers
   SET dispute_frozen = 1, clawback_owed_credits = clawback_owed_credits + ?, updated_at_utc = ?
 WHERE account_id = ?`, shortfall, stamp, accountID); err != nil {
			return fmt.Errorf("prepaid stripe: freeze customer on dispute: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_auto_recharge
   SET enabled = 0, circuit_open = 1, last_error_code = 'dispute_frozen', updated_at_utc = ?
 WHERE account_id = ?`, stamp, accountID); err != nil {
			return fmt.Errorf("prepaid stripe: disable auto-recharge on dispute: %w", err)
		}
		return reconcileStripePromoOnDisputeTx(ctx, conn, disputeID, paymentIntentID, accountID, now)
	})
	return alreadyProcessed, err
}

// ApplyStripeDisputeClosed idempotently settles a dispute ("won",
// "warning_closed", or "lost"). When won or closed as a non-debited inquiry
// ("warning_closed"), restores the dispute's clawed-back credits (capped to
// non-refunded credits) and clears dispute_frozen if no other open or lost disputes
// remain for the account. Unknown statuses fail closed to "lost". When lost
// with a shortfall on an account with a live Unlimited Plan, the shortfall
// still owed is collected (collectLostDisputeShortfallTx,
// unlimited_plan.revocation_enabled).
func (s *Store) ApplyStripeDisputeClosed(ctx context.Context, eventID, disputeID, status string, now time.Time) (bool, error) {
	eventID = strings.TrimSpace(eventID)
	disputeID = strings.TrimSpace(disputeID)
	status = strings.ToLower(strings.TrimSpace(status))
	if eventID == "" || disputeID == "" {
		return false, ErrPrepaidInvalid
	}
	outcome := "lost"
	if status == "won" || status == "warning_closed" {
		outcome = "won"
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	var alreadyProcessed bool
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		evRes, err := conn.ExecContext(ctx, `
INSERT OR IGNORE INTO prepaid_stripe_events (event_id, event_type, payment_intent_id, account_id, processed_at_utc)
VALUES (?, 'charge.dispute.closed', '', '', ?)`, eventID, stamp)
		if err != nil {
			return fmt.Errorf("prepaid stripe: record dispute closed event: %w", err)
		}
		if n, _ := evRes.RowsAffected(); n == 0 {
			alreadyProcessed = true
			return nil
		}

		var accountID, paymentIntentID, curStatus string
		var clawedBack, shortfall int64
		err = conn.QueryRowContext(ctx, `
SELECT account_id, payment_intent_id, status, clawed_back_credits, shortfall_credits
  FROM prepaid_stripe_disputes
 WHERE dispute_id = ?`, disputeID).Scan(&accountID, &paymentIntentID, &curStatus, &clawedBack, &shortfall)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrStripeDisputeNotFound
		}
		if err != nil {
			return fmt.Errorf("prepaid stripe: lookup dispute: %w", err)
		}
		if curStatus != "open" {
			return nil
		}
		_, _ = conn.ExecContext(ctx, `UPDATE prepaid_stripe_events SET account_id = ? WHERE event_id = ?`, accountID, eventID)

		if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_disputes SET status = ?, updated_at_utc = ? WHERE dispute_id = ?`,
			outcome, stamp, disputeID); err != nil {
			return fmt.Errorf("prepaid stripe: update dispute status: %w", err)
		}
		// Only a chargeback Stripe actually lost moves money; an inquiry closed
		// as warning_closed (mapped to won above because no funds were debited)
		// never pulled funds, so nothing is collected for it and the deposit
		// stays eligible for member tiers.
		if status == "lost" && shortfall > 0 && s.unlimitedPlanConfig().RevocationEnabled {
			if err := collectLostDisputeShortfallTx(ctx, conn, accountID, disputeID, shortfall, stamp, now); err != nil {
				return err
			}
		}
		if outcome == "lost" {
			if err := markStripeDisputePromoClawbacksSettledTx(ctx, conn, paymentIntentID, disputeID, stamp, false); err != nil {
				return err
			}
		}
		if outcome == "won" {
			// Absorb any deferred refund slice first (from clawed_back, then
			// shortfall) so a refund that arrived while the dispute/inquiry was
			// open is settled exactly once — never double-restoring paid_credits
			// or wiping owed clawback.
			var credited, refunded, refundDeferred int64
			pErr := conn.QueryRowContext(ctx, `
SELECT credited_credits, refunded_credits, refund_deferred_credits FROM prepaid_stripe_payments WHERE payment_intent_id = ?`,
				paymentIntentID).Scan(&credited, &refunded, &refundDeferred)
			if pErr != nil && !errors.Is(pErr, sql.ErrNoRows) {
				return fmt.Errorf("prepaid stripe: lookup payment for dispute win: %w", pErr)
			}
			foundPI := pErr == nil
			keepClawed := min(clawedBack, refundDeferred)
			keepShortfall := min(shortfall, refundDeferred-keepClawed)
			absorbed := keepClawed + keepShortfall
			if foundPI && absorbed > 0 {
				if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_payments
   SET refund_deferred_credits = MAX(refund_deferred_credits - ?, 0),
       updated_at_utc = ?
 WHERE payment_intent_id = ?`, absorbed, stamp, paymentIntentID); err != nil {
					return fmt.Errorf("prepaid stripe: settle deferred refund on dispute win: %w", err)
				}
			}
			restore := clawedBack - keepClawed
			if foundPI {
				restore = min(restore, max(credited-refunded, 0))
			}
			// Reverse this dispute's eligible stripe_dispute promo clawback BEFORE
			// reading curOwed / settledOwed so cash restore (or deductFromBalance)
			// never pays down promo clawback debt that is about to be reversed.
			if err := restoreStripePromoOnDisputeWonTx(ctx, conn, disputeID, paymentIntentID, accountID, credited, refunded, now); err != nil {
				return err
			}
			if err := markStripeDisputePromoClawbacksSettledTx(ctx, conn, paymentIntentID, disputeID, stamp, true); err != nil {
				return err
			}
			releaseShortfall := shortfall - keepShortfall
			// Net restore against already-settled clawback_owed_credits (excluding
			// remaining open disputes' tentative shortfalls and promo clawbacks) so
			// closing a shortfall-bearing dispute before a clawed-back dispute can
			// never leave both paid_credits > 0 and clawback_owed_credits > 0.
			var curOwed int64
			if err := conn.QueryRowContext(ctx, `
SELECT COALESCE(clawback_owed_credits, 0) FROM prepaid_stripe_customers WHERE account_id = ?`, accountID).Scan(&curOwed); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("prepaid stripe: lookup clawback owed on won dispute: %w", err)
			}
			openTentativeOwed, err := openDisputeTentativeOwedTx(ctx, conn, accountID)
			if err != nil {
				return err
			}
			settledOwed := max(curOwed-releaseShortfall-openTentativeOwed, 0)
			offsetFromRestore := min(restore, settledOwed)
			restore -= offsetFromRestore
			settledOwed -= offsetFromRestore
			totalOwedReduction := releaseShortfall + offsetFromRestore
			var deductFromBalance int64
			if restore == 0 && settledOwed > 0 {
				bal, err := prepaidBalance(ctx, conn, accountID)
				if err != nil {
					return fmt.Errorf("prepaid stripe: lookup balance for settled clawback netting: %w", err)
				}
				deductFromBalance = min(settledOwed, bal.RawUSDCAvailable())
				totalOwedReduction += deductFromBalance
			}
			if restore > 0 {
				if _, err := conn.ExecContext(ctx, `
INSERT INTO prepaid_balances (account_id, paid_credits) VALUES (?, ?)
ON CONFLICT(account_id) DO UPDATE SET paid_credits = paid_credits + excluded.paid_credits`,
					accountID, restore); err != nil {
					return fmt.Errorf("prepaid stripe: restore won dispute credits: %w", err)
				}
			} else if deductFromBalance > 0 {
				if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_balances SET paid_credits = paid_credits - ? WHERE account_id = ?`,
					deductFromBalance, accountID); err != nil {
					return fmt.Errorf("prepaid stripe: settle deferred refund from balance on won dispute: %w", err)
				}
			}
			var blockingCount int
			if err := conn.QueryRowContext(ctx, `
SELECT COUNT(*) FROM prepaid_stripe_disputes WHERE account_id = ? AND status IN ('open', 'lost')`, accountID).Scan(&blockingCount); err != nil {
				return fmt.Errorf("prepaid stripe: count blocking disputes: %w", err)
			}
			newFrozen := 1
			if blockingCount == 0 {
				newFrozen = 0
			}
			if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_customers
   SET dispute_frozen = ?,
       clawback_owed_credits = MAX(clawback_owed_credits - ?, 0),
       updated_at_utc = ?
 WHERE account_id = ?`, newFrozen, totalOwedReduction, stamp, accountID); err != nil {
				return fmt.Errorf("prepaid stripe: unfreeze customer on won dispute: %w", err)
			}
		}
		return nil
	})
	return alreadyProcessed, err
}

// openDisputeTentativeOwedTx returns the sum of clawback_owed_credits that
// belong to still-open disputes (their cash shortfall plus un-reversed
// stripe_dispute promo clawbacks on PIs with an open dispute and no lost
// dispute). Both CreditStripeDeposit and ApplyStripeDisputeClosed exclude this
// tentative portion when offsetting real paid credits against settled debt.
func openDisputeTentativeOwedTx(ctx context.Context, conn *sql.Conn, accountID string) (int64, error) {
	var openShortfall int64
	if err := conn.QueryRowContext(ctx, `
SELECT COALESCE(SUM(shortfall_credits), 0)
  FROM prepaid_stripe_disputes
 WHERE account_id = ? AND status = 'open'`, accountID).Scan(&openShortfall); err != nil {
		return 0, fmt.Errorf("prepaid stripe: lookup open dispute shortfall: %w", err)
	}
	var openPromoOwed int64
	if err := conn.QueryRowContext(ctx, `
SELECT COALESCE(SUM(rem_owed), 0)
  FROM (
      SELECT MAX(c.charged_to_owed_credits - COALESCE(SUM(r.restored_owed_credits), 0), 0) AS rem_owed
        FROM promo_credit_clawbacks c
        LEFT JOIN promo_credit_clawback_reversals r ON r.clawback_id = c.id
       WHERE c.account_id = ?
         AND c.reason = 'stripe_dispute'
         AND NOT EXISTS (
             SELECT 1 FROM promo_dispute_clawback_settlements s
              WHERE s.clawback_id = c.id
         )
         AND EXISTS (
             SELECT 1 FROM prepaid_stripe_disputes d
              WHERE d.account_id = c.account_id
                AND d.payment_intent_id = c.payment_intent_id
                AND d.status = 'open'
         )
         AND NOT EXISTS (
             SELECT 1 FROM prepaid_stripe_disputes d
              WHERE d.account_id = c.account_id
                AND d.payment_intent_id = c.payment_intent_id
                AND d.status = 'lost'
         )
       GROUP BY c.id
  )`, accountID).Scan(&openPromoOwed); err != nil {
		return 0, fmt.Errorf("prepaid stripe: lookup open dispute promo owed: %w", err)
	}
	return openShortfall + openPromoOwed, nil
}

// GetAutoRechargeSettings returns the account's auto-recharge configuration and status.
func (s *Store) GetAutoRechargeSettings(ctx context.Context, accountID string, now time.Time) (AutoRechargeSettings, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return AutoRechargeSettings{}, ErrPrepaidInvalid
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return getAutoRechargeSettingsQ(ctx, s.db, accountID, now)
}

func getAutoRechargeSettingsQ(ctx context.Context, q allowanceDB, accountID string, now time.Time) (AutoRechargeSettings, error) {
	out := AutoRechargeSettings{
		AccountID:         accountID,
		TriggerCredits:    DefaultAutoRechargeTriggerCredits,
		RechargeCredits:   DefaultAutoRechargeAmountCredits,
		MonthlyCapCredits: DefaultAutoRechargeMonthlyCapCredits,
		MonthlyPeriodYM:   now.UTC().Format("2006-01"),
	}
	var enabled, circuitOpen int
	err := q.QueryRowContext(ctx, `
SELECT enabled, trigger_credits, recharge_credits, monthly_cap_credits,
       monthly_period_ym, monthly_recharged_credits, consecutive_failures,
       circuit_open, last_error_code, cooldown_until_utc, last_recharged_at_utc
  FROM prepaid_stripe_auto_recharge
 WHERE account_id = ?`, accountID).Scan(
		&enabled, &out.TriggerCredits, &out.RechargeCredits, &out.MonthlyCapCredits,
		&out.MonthlyPeriodYM, &out.MonthlyRechargedCredits, &out.ConsecutiveFailures,
		&circuitOpen, &out.LastErrorCode, &out.CooldownUntilUTC, &out.LastRechargedAtUTC,
	)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return AutoRechargeSettings{}, fmt.Errorf("prepaid stripe: get auto-recharge: %w", err)
	}
	out.Enabled = enabled != 0
	out.CircuitOpen = circuitOpen != 0
	currentYM := now.UTC().Format("2006-01")
	if out.MonthlyPeriodYM != currentYM {
		out.MonthlyPeriodYM = currentYM
		out.MonthlyRechargedCredits = 0
	}

	var pmID string
	var frozen int
	err = q.QueryRowContext(ctx, `
SELECT default_payment_method_id, card_brand, card_last4, dispute_frozen, clawback_owed_credits
  FROM prepaid_stripe_customers
 WHERE account_id = ?`, accountID).Scan(
		&pmID, &out.CardBrand, &out.CardLast4, &frozen, &out.ClawbackOwedCredits,
	)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return AutoRechargeSettings{}, fmt.Errorf("prepaid stripe: get customer for auto-recharge: %w", err)
	}
	out.HasPaymentMethod = strings.TrimSpace(pmID) != ""
	if out.AccountFrozen, err = accountFrozenQ(ctx, q, accountID); err != nil {
		return AutoRechargeSettings{}, err
	}
	out.DisputeFrozen = frozen != 0
	return out, nil
}

// PatchAutoRechargeSettings validates and updates an account's auto-recharge settings.
// Explicitly re-enabling auto-recharge resets the circuit breaker and failure counter.
func (s *Store) PatchAutoRechargeSettings(ctx context.Context, accountID string, patch AutoRechargePatch, limits AutoRechargeLimits, now time.Time) (AutoRechargeSettings, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return AutoRechargeSettings{}, ErrPrepaidInvalid
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	currentYM := now.UTC().Format("2006-01")

	var out AutoRechargeSettings
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		cur, err := getAutoRechargeSettingsQ(ctx, conn, accountID, now)
		if err != nil {
			return err
		}
		next := cur
		if patch.TriggerCredits != nil {
			next.TriggerCredits = *patch.TriggerCredits
		}
		if patch.RechargeCredits != nil {
			next.RechargeCredits = *patch.RechargeCredits
		}
		if patch.MonthlyCapCredits != nil {
			next.MonthlyCapCredits = *patch.MonthlyCapCredits
		}
		if patch.Enabled != nil {
			next.Enabled = *patch.Enabled
		}
		// Validate whole cents and bounds.
		if next.TriggerCredits < MinAutoRechargeTriggerCredits || next.TriggerCredits%10_000 != 0 || next.TriggerCredits > limits.MaxTopUpCredits {
			return ErrStripeInvalidAutoRecharge
		}
		if next.RechargeCredits < limits.MinTopUpCredits || next.RechargeCredits > limits.MaxTopUpCredits || next.RechargeCredits%10_000 != 0 {
			return ErrStripeInvalidAutoRecharge
		}
		if next.MonthlyCapCredits < next.RechargeCredits || next.MonthlyCapCredits > limits.MaxMonthlyCapCredit || next.MonthlyCapCredits%10_000 != 0 {
			return ErrStripeInvalidAutoRecharge
		}
		if next.Enabled {
			if cur.DisputeFrozen || cur.AccountFrozen || cur.ClawbackOwedCredits > 0 {
				return ErrStripeAccountFrozen
			}
			if !cur.HasPaymentMethod {
				return ErrStripeNoPaymentMethod
			}
			// Explicit re-enable clears circuit breaker.
			next.CircuitOpen = false
			next.ConsecutiveFailures = 0
			next.LastErrorCode = ""
			next.CooldownUntilUTC = ""
		}

		enabledInt := 0
		if next.Enabled {
			enabledInt = 1
		}
		circuitInt := 0
		if next.CircuitOpen {
			circuitInt = 1
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO prepaid_stripe_auto_recharge (
    account_id, enabled, trigger_credits, recharge_credits, monthly_cap_credits,
    monthly_period_ym, monthly_recharged_credits, consecutive_failures, circuit_open,
    last_error_code, cooldown_until_utc, updated_at_utc
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(account_id) DO UPDATE SET
    enabled = excluded.enabled,
    trigger_credits = excluded.trigger_credits,
    recharge_credits = excluded.recharge_credits,
    monthly_cap_credits = excluded.monthly_cap_credits,
    consecutive_failures = excluded.consecutive_failures,
    circuit_open = excluded.circuit_open,
    last_error_code = excluded.last_error_code,
    cooldown_until_utc = excluded.cooldown_until_utc,
    updated_at_utc = excluded.updated_at_utc`,
			accountID, enabledInt, next.TriggerCredits, next.RechargeCredits, next.MonthlyCapCredits,
			currentYM, cur.MonthlyRechargedCredits, next.ConsecutiveFailures, circuitInt,
			next.LastErrorCode, next.CooldownUntilUTC, stamp); err != nil {
			return fmt.Errorf("prepaid stripe: upsert auto-recharge: %w", err)
		}
		out, err = getAutoRechargeSettingsQ(ctx, conn, accountID, now)
		return err
	})
	return out, err
}

// ClaimDueAutoRecharges atomically leases up to limit accounts whose available
// balance is below trigger_credits, within monthly_cap_credits, off cooldown,
// and not already inflight (single-flight per-account lock).
func (s *Store) ClaimDueAutoRecharges(ctx context.Context, now time.Time, limit int, leaseTTL time.Duration) ([]ClaimedAutoRecharge, error) {
	if limit <= 0 || limit > 50 {
		limit = 10
	}
	if leaseTTL <= 0 {
		leaseTTL = 2 * time.Minute
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStamp := now.UTC().Format(time.RFC3339Nano)
	leaseUntil := now.UTC().Add(leaseTTL).Format(time.RFC3339Nano)
	currentYM := now.UTC().Format("2006-01")

	var claimed []ClaimedAutoRecharge
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		rows, err := conn.QueryContext(ctx, `
SELECT ar.account_id, c.stripe_customer_id, c.default_payment_method_id,
       ar.trigger_credits, ar.recharge_credits, ar.monthly_cap_credits,
       ar.monthly_period_ym, ar.monthly_recharged_credits, ar.recharge_seq
  FROM prepaid_stripe_auto_recharge ar
  JOIN prepaid_stripe_customers c ON c.account_id = ar.account_id
 WHERE ar.enabled = 1
   AND ar.circuit_open = 0
   AND c.dispute_frozen = 0
   AND NOT EXISTS (SELECT 1 FROM account_freezes f WHERE f.account_id = ar.account_id AND f.released_at_utc = '')
   AND NOT EXISTS (SELECT 1 FROM account_closures x WHERE x.account_id = ar.account_id)
   AND c.clawback_owed_credits = 0
   AND c.default_payment_method_id <> ''
   AND (ar.cooldown_until_utc = '' OR ar.cooldown_until_utc <= ?)
   AND (ar.inflight_until_utc = '' OR ar.inflight_until_utc <= ?)
 ORDER BY ar.last_recharged_at_utc ASC, ar.account_id ASC
 LIMIT ?`, nowStamp, nowStamp, limit*3)
		if err != nil {
			return fmt.Errorf("prepaid stripe: query due auto-recharges: %w", err)
		}
		type candidate struct {
			accountID, custID, pmID, periodYM                            string
			trigger, recharge, monthlyCap, monthlyRecharged, rechargeSeq int64
		}
		var candidates []candidate
		for rows.Next() {
			var c candidate
			if err := rows.Scan(&c.accountID, &c.custID, &c.pmID, &c.trigger, &c.recharge, &c.monthlyCap, &c.periodYM, &c.monthlyRecharged, &c.rechargeSeq); err != nil {
				_ = rows.Close()
				return err
			}
			candidates = append(candidates, c)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()

		for _, c := range candidates {
			if len(claimed) >= limit {
				break
			}
			bal, err := prepaidBalance(ctx, conn, c.accountID)
			if err != nil {
				return err
			}
			if bal.Available() >= c.trigger {
				continue
			}
			monthSpent := c.monthlyRecharged
			if c.periodYM != currentYM {
				monthSpent = 0
			}
			if monthSpent+c.recharge > c.monthlyCap {
				continue
			}
			attemptID := fmt.Sprintf("ar_%s_%d", c.accountID, c.rechargeSeq)
			res, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_auto_recharge
   SET inflight_attempt_id = ?, inflight_until_utc = ?, updated_at_utc = ?
 WHERE account_id = ?
   AND enabled = 1
   AND circuit_open = 0
   AND (inflight_until_utc = '' OR inflight_until_utc <= ?)`,
				attemptID, leaseUntil, nowStamp, c.accountID, nowStamp)
			if err != nil {
				return fmt.Errorf("prepaid stripe: lease auto-recharge: %w", err)
			}
			if n, _ := res.RowsAffected(); n == 0 {
				continue
			}
			claimed = append(claimed, ClaimedAutoRecharge{
				AccountID:        c.accountID,
				AttemptID:        attemptID,
				StripeCustomerID: c.custID,
				PaymentMethodID:  c.pmID,
				RechargeCredits:  c.recharge,
			})
		}
		return nil
	})
	return claimed, err
}

// CompleteAutoRechargeAttempt releases the per-account single-flight lease and
// updates cooldown, circuit-breaker state, and recharge_seq. When advanceSeq is
// false (e.g. an ambiguous transport timeout), recharge_seq is preserved so the
// retry sends the exact same Stripe Idempotency-Key and cannot double-charge.
func (s *Store) CompleteAutoRechargeAttempt(
	ctx context.Context,
	accountID, attemptID string,
	succeeded, hardDecline, advanceSeq bool,
	errCode string,
	rechargedCredits int64,
	now time.Time,
) error {
	accountID = strings.TrimSpace(accountID)
	attemptID = strings.TrimSpace(attemptID)
	if accountID == "" || attemptID == "" {
		return ErrPrepaidInvalid
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	nowStamp := now.UTC().Format(time.RFC3339Nano)

	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var curAttempt string
		var failures int
		err := conn.QueryRowContext(ctx, `
SELECT inflight_attempt_id, consecutive_failures
  FROM prepaid_stripe_auto_recharge
 WHERE account_id = ?`, accountID).Scan(&curAttempt, &failures)
		if errors.Is(err, sql.ErrNoRows) || curAttempt != attemptID {
			return nil
		}
		if err != nil {
			return fmt.Errorf("prepaid stripe: lookup auto-recharge attempt: %w", err)
		}
		seqDelta := int64(0)
		if succeeded || hardDecline || advanceSeq {
			seqDelta = 1
		}
		if succeeded {
			cooldownUntil := now.UTC().Add(stripeAutoRechargeSuccessCooldown).Format(time.RFC3339Nano)
			_, err = conn.ExecContext(ctx, `
UPDATE prepaid_stripe_auto_recharge
   SET consecutive_failures = 0,
       circuit_open = 0,
       last_error_code = '',
       cooldown_until_utc = ?,
       recharge_seq = recharge_seq + ?,
       inflight_attempt_id = '',
       inflight_until_utc = '',
       last_recharged_at_utc = ?,
       updated_at_utc = ?
 WHERE account_id = ? AND inflight_attempt_id = ?`,
				cooldownUntil, seqDelta, nowStamp, nowStamp, accountID, attemptID)
			return err
		}

		failures++
		tripCircuit := hardDecline || failures >= stripeAutoRechargeMaxFailures
		var backoff time.Duration
		switch failures {
		case 1:
			backoff = 15 * time.Minute
		case 2:
			backoff = 1 * time.Hour
		default:
			backoff = 6 * time.Hour
		}
		cooldownUntil := now.UTC().Add(backoff).Format(time.RFC3339Nano)
		enabledVal := 1
		circuitVal := 0
		if tripCircuit {
			enabledVal = 0
			circuitVal = 1
		}
		_, err = conn.ExecContext(ctx, `
UPDATE prepaid_stripe_auto_recharge
   SET enabled = ?,
       consecutive_failures = ?,
       circuit_open = ?,
       last_error_code = ?,
       cooldown_until_utc = ?,
       recharge_seq = recharge_seq + ?,
       inflight_attempt_id = '',
       inflight_until_utc = '',
       updated_at_utc = ?
 WHERE account_id = ? AND inflight_attempt_id = ?`,
			enabledVal, failures, circuitVal, strings.TrimSpace(errCode), cooldownUntil, seqDelta, nowStamp, accountID, attemptID)
		return err
	})
}

// LookupStripePaymentAccount returns the account_id recorded for paymentIntentID.
func (s *Store) LookupStripePaymentAccount(ctx context.Context, paymentIntentID string) (string, error) {
	paymentIntentID = strings.TrimSpace(paymentIntentID)
	if paymentIntentID == "" {
		return "", ErrStripePaymentNotFound
	}
	var accountID string
	err := s.db.QueryRowContext(ctx, `
SELECT account_id
  FROM prepaid_stripe_payments
 WHERE payment_intent_id = ?`, paymentIntentID).Scan(&accountID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrStripePaymentNotFound
	}
	if err != nil {
		return "", fmt.Errorf("prepaid stripe: lookup payment account: %w", err)
	}
	return accountID, nil
}

// collectLostDisputeShortfallTx runs when a dispute is lost with a shortfall
// and the account has a live Unlimited Plan. The part of the shortfall still
// owed (clawback_owed_credits, less other open disputes' shortfall, since
// deposits may have paid the pooled debt down) is
// collected first from unspent paid balance and, if that is not enough, from
// the unused value of the plan's fees, which ends the plan; days already
// served stay paid for. What is collected is deducted from paid_credits, moved
// from shortfall_credits to clawed_back_credits, and taken off
// clawback_owed_credits, all in the caller's transaction. An account without
// a live plan keeps the legacy behaviour (the debt waits for card deposits).
func collectLostDisputeShortfallTx(ctx context.Context, conn *sql.Conn, accountID, disputeID string, shortfall int64, stamp string, now time.Time) error {
	var liveBalance, liveStripe int
	if err := conn.QueryRowContext(ctx, `
SELECT COALESCE(MAX(funding='balance'),0), COALESCE(MAX(funding=?),0) FROM plan_fee_charges
 WHERE account_id=? AND tier='unlimited' AND period_end_ms>? AND `+unrevokedFeeSQL,
		UnlimitedFundingStripe, accountID, now.UnixMilli()).Scan(&liveBalance, &liveStripe); err != nil {
		return fmt.Errorf("prepaid stripe: lost dispute plan lookup: %w", err)
	}
	if liveBalance == 0 && liveStripe == 0 {
		return nil
	}
	var owed int64
	if err := conn.QueryRowContext(ctx, `
SELECT COALESCE((SELECT clawback_owed_credits FROM prepaid_stripe_customers WHERE account_id = ?), 0)`,
		accountID).Scan(&owed); err != nil {
		return fmt.Errorf("prepaid stripe: lost dispute owed lookup: %w", err)
	}
	// clawback_owed is pooled per account: leave the shortfall of the
	// account's other open disputes in it, so a deposit that paid the pool down
	// is not counted against this dispute and later forgiven on another's win.
	var otherOpen int64
	if err := conn.QueryRowContext(ctx, `
SELECT COALESCE(SUM(shortfall_credits), 0) FROM prepaid_stripe_disputes
 WHERE account_id = ? AND status = 'open' AND dispute_id <> ?`, accountID, disputeID).Scan(&otherOpen); err != nil {
		return fmt.Errorf("prepaid stripe: lost dispute other open lookup: %w", err)
	}
	need := min(shortfall, max(owed-otherOpen, 0))
	if need <= 0 {
		return nil
	}
	bal, err := prepaidBalance(ctx, conn, accountID)
	if err != nil {
		return err
	}
	if liveBalance == 1 && need > bal.RawUSDCAvailable() {
		n, _, err := revokeUnlimitedTx(ctx, conn, accountID, 0, UnlimitedFundingBalance, UnlimitedRevokeReasonStripeDispute,
			UnlimitedRevokeActorStripeWebhook, unlimitedRestoreUnused, "", now)
		if err != nil {
			return fmt.Errorf("prepaid stripe: revoke unlimited plan on lost dispute: %w", err)
		}
		if n > 0 {
			if bal, err = prepaidBalance(ctx, conn, accountID); err != nil {
				return err
			}
		}
	}
	collected := min(need, bal.RawUSDCAvailable())
	if collected <= 0 {
		return nil
	}
	if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_balances SET paid_credits = paid_credits - ? WHERE account_id = ?`, collected, accountID); err != nil {
		return fmt.Errorf("prepaid stripe: lost dispute collect: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_disputes
   SET clawed_back_credits = clawed_back_credits + ?, shortfall_credits = shortfall_credits - ?, updated_at_utc = ?
 WHERE dispute_id = ?`, collected, collected, stamp, disputeID); err != nil {
		return fmt.Errorf("prepaid stripe: lost dispute move shortfall: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_customers
   SET clawback_owed_credits = MAX(clawback_owed_credits - ?, 0), updated_at_utc = ?
 WHERE account_id = ?`, collected, stamp, accountID); err != nil {
		return fmt.Errorf("prepaid stripe: lost dispute reduce clawback: %w", err)
	}
	return nil
}
