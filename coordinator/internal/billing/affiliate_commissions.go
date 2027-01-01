package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

// Limited-term affiliate commission (SPEC-053-R003) for accounts referred at or
// after affiliate.new_terms_since_utc.
//
// kind 'unlimited' has one row per paid plan_fee_charges row of the referred
// account: monthly card invoices, seat upgrades, each month of an annual invoice
// once that month starts, and periods bought from the balance. Trials and
// operator grants earn nothing. kind 'card_usage' has one row per referred
// account and UTC day of card-funded usage. kind 'payout_return' is reserved, as
// a CHECK cannot be changed later.
//
// These rows are not in affiliate_ledger because its paid_spend_credits feeds
// the crypto headroom totals, which card spend and plan fees must not consume.
// Crypto-funded usage stays in affiliate_ledger under both terms.
//
// reversed_credits is the settled part whose payment was returned; it is owed
// back until owed_credits is collected from later commission.
const affiliateCommissionSchema = `
CREATE TABLE IF NOT EXISTS affiliate_commission_ledger (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    kind TEXT NOT NULL CHECK(kind IN ('unlimited','card_usage','payout_return')),
    charge_id INTEGER NULL UNIQUE,
    referrer_account_id TEXT NOT NULL,
    referred_account_id TEXT NOT NULL,
    spend_credits INTEGER NOT NULL CHECK(spend_credits >= 0),
    rate_bps INTEGER NOT NULL CHECK(rate_bps BETWEEN 0 AND 5000),
    commission_credits INTEGER NOT NULL CHECK(commission_credits >= 0),
    settled_credits INTEGER NOT NULL DEFAULT 0 CHECK(settled_credits >= 0 AND settled_credits <= commission_credits),
    reversed_credits INTEGER NOT NULL DEFAULT 0 CHECK(reversed_credits >= 0 AND reversed_credits <= settled_credits),
    owed_credits INTEGER NOT NULL DEFAULT 0 CHECK(owed_credits >= 0 AND owed_credits <= reversed_credits),
    status TEXT NOT NULL CHECK(status IN ('pending','available','converted','void')),
    accrued_at_utc TEXT NOT NULL,
    mature_at_utc TEXT NOT NULL,
    settled_at_utc TEXT NULL,
    reversed_at_utc TEXT NOT NULL DEFAULT '',
    settlement_ref TEXT NOT NULL DEFAULT '',
    CHECK((kind = 'unlimited') = (charge_id IS NOT NULL))
);
CREATE TABLE IF NOT EXISTS affiliate_payg_terms (
    referred_account_id TEXT PRIMARY KEY,
    started_at_utc TEXT NOT NULL
);
-- Payg commission each referred account has earned its referrer, less returns.
-- Kept as a total because a busy account has too many ledger rows to add up.
-- The over_ columns hold usage that earned nothing because the limit was
-- reached. A returned card payment uses up over_card_spend_credits first, and
-- over_crypto_spend_credits earns what a return makes free under the limit.
CREATE TABLE IF NOT EXISTS affiliate_payg_totals (
    referred_account_id TEXT PRIMARY KEY,
    commission_credits INTEGER NOT NULL CHECK(commission_credits >= 0),
    over_card_spend_credits INTEGER NOT NULL DEFAULT 0 CHECK(over_card_spend_credits >= 0),
    over_card_at_utc TEXT NOT NULL DEFAULT '',
    over_crypto_spend_credits INTEGER NOT NULL DEFAULT 0 CHECK(over_crypto_spend_credits >= 0)
);
CREATE INDEX IF NOT EXISTS idx_apt_over_crypto ON affiliate_payg_totals(commission_credits) WHERE over_crypto_spend_credits > 0;
-- Accounts that earned before this total existed. An older release does not keep
-- the totals: after running one, empty this table before starting this release.
INSERT INTO affiliate_payg_totals (referred_account_id, commission_credits)
SELECT t.referred_account_id,
       COALESCE((SELECT SUM(l.commission_credits) FROM affiliate_ledger l WHERE l.referred_account_id = t.referred_account_id AND l.status <> 'void'), 0)
     + COALESCE((SELECT SUM(c.commission_credits - c.reversed_credits) FROM affiliate_commission_ledger c WHERE c.kind = 'card_usage' AND c.referred_account_id = t.referred_account_id AND c.status <> 'void'), 0)
  FROM affiliate_payg_terms t
 WHERE NOT EXISTS (SELECT 1 FROM affiliate_payg_totals p WHERE p.referred_account_id = t.referred_account_id);
CREATE INDEX IF NOT EXISTS idx_acl_card_usage ON affiliate_commission_ledger(referred_account_id, id) WHERE kind = 'card_usage';
CREATE INDEX IF NOT EXISTS idx_acl_referrer_status ON affiliate_commission_ledger(referrer_account_id, status, id);
CREATE INDEX IF NOT EXISTS idx_acl_pending_mature ON affiliate_commission_ledger(mature_at_utc) WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS idx_acl_owed ON affiliate_commission_ledger(referrer_account_id) WHERE owed_credits > 0;
-- Card money taken back after it had paid an Unlimited fee from the balance.
CREATE TABLE IF NOT EXISTS affiliate_fee_returns (
    charge_id INTEGER PRIMARY KEY,
    returned_credits INTEGER NOT NULL CHECK(returned_credits > 0),
    updated_at_utc TEXT NOT NULL
);
-- How much spending each card payment already cancelled commission on.
CREATE TABLE IF NOT EXISTS affiliate_payment_returns (
    payment_intent_id TEXT PRIMARY KEY,
    returned_credits INTEGER NOT NULL CHECK(returned_credits > 0),
    updated_at_utc TEXT NOT NULL
);
`

// affiliateSinceLayout sorts before every stored timestamp of its second.
const affiliateSinceLayout = "2006-01-02T15:04:05"

// affiliateTermGrace is taken off the end of the earning term so a
// renewal due on the anniversary (or the 13th 30-day period) never earns a
// thirteenth monthly commission.
const affiliateTermGrace = 6 * 24 * time.Hour

// AffiliateCommissionEntry is one limited-term commission row.
type AffiliateCommissionEntry struct {
	ID                int64  `json:"id"`
	ReferredAccountID string `json:"referred_account_id"`
	Kind              string `json:"kind"`
	SpendCredits      int64  `json:"spend_credits"`
	RateBps           int64  `json:"rate_bps"`
	CommissionCredits int64  `json:"commission_credits"`
	SettledCredits    int64  `json:"settled_credits"`
	ReversedCredits   int64  `json:"reversed_credits"`
	Status            string `json:"status"`
	AccruedAtUTC      string `json:"accrued_at_utc"`
	MatureAtUTC       string `json:"mature_at_utc"`
}

// settleAffiliateCommissions reverses, takes gifts back, settles new purchases,
// matures and collects, in that order. It runs every few seconds, so each step is a bounded
// batch in its own short transaction. A conversion in between is safe: it checks
// returns and debts of its referrer itself.
func (s *Store) settleAffiliateCommissions(ctx context.Context, cfg config.AffiliateConfig, now time.Time) (matured int64, err error) {
	for _, step := range []func(conn *sql.Conn) error{
		func(conn *sql.Conn) error { return reverseAffiliateCommissionsTx(ctx, conn, now) },
		func(conn *sql.Conn) error { return returnBuyerGiftsTx(ctx, conn, now) },
		func(conn *sql.Conn) error { return earnFreedPaygCommissionTx(ctx, conn, cfg, now) },
		func(conn *sql.Conn) error { return runAffiliateQueueTx(ctx, conn, cfg, now) },
		func(conn *sql.Conn) error {
			res, err := conn.ExecContext(ctx, affiliateMatureSQL, now.Format(unlimTSFmt), affiliateBatchRows)
			if err != nil {
				return fmt.Errorf("affiliate commission: mature: %w", err)
			}
			matured, _ = res.RowsAffected()
			return nil
		},
		func(conn *sql.Conn) error { return collectAffiliateDebtTx(ctx, conn, "", now) },
	} {
		if err := s.withImmediateTx(ctx, step); err != nil {
			return matured, err
		}
	}
	return matured, nil
}

const affiliateMatureSQL = `
UPDATE affiliate_commission_ledger SET status = 'available'
 WHERE id IN (SELECT id FROM affiliate_commission_ledger WHERE status = 'pending' AND mature_at_utc <= ? ORDER BY mature_at_utc LIMIT ?)`

// accrueUnlimitedChargeTx decides one plan fee once: it either earns commission
// now or never.
func accrueUnlimitedChargeTx(ctx context.Context, conn *sql.Conn, cfg config.AffiliateConfig, chargeID int64, now time.Time) error {
	c := struct {
		id, fee, startMs         int64
		account, referrer        string
		attributedAt, chargedRaw string
	}{id: chargeID}
	// Enrolled partners are paid through their statement, never twice.
	err := conn.QueryRowContext(ctx, unlimitedAccrualSQL, chargeID, UnlimitedTrialFeeCents).
		Scan(&c.fee, &c.startMs, &c.account, &c.referrer, &c.attributedAt, &c.chargedRaw)
	if errors.Is(err, sql.ErrNoRows) || cfg.UnlimitedBps <= 0 {
		return nil
	}
	if err != nil {
		return fmt.Errorf("affiliate commission: load charge: %w", err)
	}
	attributed, ok1 := parseStamp(c.attributedAt)
	charged, ok2 := parseStamp(c.chargedRaw)
	if !ok1 || !ok2 || charged.Before(attributed) {
		return nil
	}
	// The term runs from the first full payment, not from signup, and that
	// payment must come within one term of the signup.
	var firstMs int64
	if err := conn.QueryRowContext(ctx, `
SELECT COALESCE(MIN(p.period_start_ms), 0) FROM plan_fee_charges p
 WHERE p.account_id = ? AND p.funding <> 'operator_grant'
   AND NOT EXISTS (SELECT 1 FROM unlimited_subscription_invoices i WHERE `+unlimitedTrialInvoiceMatchSQL+`)`, c.account, UnlimitedTrialFeeCents).Scan(&firstMs); err != nil {
		return fmt.Errorf("affiliate commission: first payment: %w", err)
	}
	first, start := time.UnixMilli(firstMs).UTC(), time.UnixMilli(c.startMs).UTC()
	if !first.Before(attributed.AddDate(0, cfg.NewTermsMonths, 0)) ||
		!start.Before(first.AddDate(0, cfg.NewTermsMonths, 0).Add(-affiliateTermGrace)) {
		return nil
	}
	if reseller, err := isResellerAccountTx(ctx, conn, c.account); err != nil || reseller {
		return err
	}
	if reason, err := checkSelfReferralTx(ctx, conn, c.referrer, c.account); err != nil {
		return err
	} else if reason != "" {
		return blockAttributionTx(ctx, conn, c.account, reason)
	}
	commission := mulDivInt64(c.fee, cfg.UnlimitedBps, 10_000)
	if commission <= 0 {
		return nil
	}
	earned := charged
	if start.After(earned) {
		earned = start
	}
	if _, err := conn.ExecContext(ctx, `
INSERT INTO affiliate_commission_ledger (kind, charge_id, referrer_account_id, referred_account_id, spend_credits, rate_bps, commission_credits, status, accrued_at_utc, mature_at_utc)
VALUES ('unlimited', ?, ?, ?, ?, ?, ?, 'pending', ?, ?)
ON CONFLICT(charge_id) DO NOTHING`,
		c.id, c.referrer, c.account, c.fee, cfg.UnlimitedBps, commission,
		now.Format(unlimTSFmt), earned.AddDate(0, 0, cfg.CardHoldDays).Format(unlimTSFmt)); err != nil {
		return fmt.Errorf("affiliate commission: insert commission: %w", err)
	}
	return nil
}

const unlimitedAccrualSQL = `
SELECT p.price_credits, p.period_start_ms, p.account_id, aa.referrer_account_id, aa.attributed_at_utc, p.created_at_utc
  FROM plan_fee_charges p
  JOIN affiliate_attributions aa ON aa.referred_account_id = p.account_id
 WHERE p.id = ?
   AND aa.blocked_reason = ''
   AND p.funding <> 'operator_grant'
   AND NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = p.id)
   AND NOT EXISTS (SELECT 1 FROM unlimited_subscription_invoices i WHERE ` + unlimitedTrialInvoiceMatchSQL + `)
   AND NOT EXISTS (SELECT 1 FROM partners pt WHERE pt.account_id = aa.referrer_account_id)
   AND NOT EXISTS (SELECT 1 FROM partner_attributions pa WHERE pa.account_id = p.account_id AND pa.blocked_reason = '')
   AND NOT (` + unlimitedChargePaymentVoidSQL + `)`

// unlimitedChargePaymentVoidSQL matches a plan_fee_charges alias p whose own
// payment was refunded (even in part) or disputed, or that was paid from a balance
// whose card money was taken back later. It covers payments returned after the
// period ended, which revoke no charge.
const unlimitedChargePaymentVoidSQL = `
EXISTS (
    SELECT 1 FROM unlimited_subscription_invoices v
     WHERE v.account_id = p.account_id AND v.payment_intent_id <> ''
       AND (v.charge_id = p.id
            OR p.idempotency_key = 'stripe:' || v.stripe_invoice_id
            OR substr(p.idempotency_key, 1, length(v.stripe_invoice_id) + 8) = 'stripe:' || v.stripe_invoice_id || ':')
       AND (EXISTS (SELECT 1 FROM prepaid_stripe_events e WHERE e.payment_intent_id = v.payment_intent_id AND e.payment_intent_id <> '' AND e.event_type IN ('charge.refunded', 'charge.dispute.created'))
            OR EXISTS (SELECT 1 FROM prepaid_stripe_disputes d WHERE d.account_id = v.account_id AND d.payment_intent_id = v.payment_intent_id))
)
OR EXISTS (
    SELECT 1 FROM prepaid_stripe_payments sp
     WHERE sp.account_id = p.account_id
       AND p.idempotency_key = '` + unlimitedPaymentKeyPrefix + `' || sp.payment_intent_id
       AND (sp.refunded_credits > 0
            OR EXISTS (SELECT 1 FROM prepaid_stripe_disputes d WHERE d.account_id = sp.account_id AND d.payment_intent_id = sp.payment_intent_id))
)
OR EXISTS (SELECT 1 FROM affiliate_fee_returns fr WHERE fr.charge_id = p.id)`

// affiliateReversalSQL lists commission rows and whether their payment came back
// or their referral was blocked.
const affiliateReversalSQL = `
SELECT l.id, l.kind = 'unlimited' AND (EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = l.charge_id) OR (` + unlimitedChargePaymentVoidSQL + `)),
       EXISTS (SELECT 1 FROM affiliate_attributions aa WHERE aa.referred_account_id = l.referred_account_id AND aa.blocked_reason <> ''),
       l.settled_credits, l.commission_credits
  FROM affiliate_commission_ledger l
  LEFT JOIN plan_fee_charges p ON p.id = l.charge_id
 WHERE l.reversed_at_utc = '' `

const (
	affiliateReversalBatchSQL    = affiliateReversalSQL + `AND l.id > ? ORDER BY l.id LIMIT ?`
	affiliateReversalReferrerSQL = affiliateReversalSQL + `AND l.referrer_account_id = ? AND l.status = 'available' ORDER BY l.id`
)

// reverseAffiliateCommissionsTx checks the next batch of commission rows and
// starts over after the last one. Money only leaves after
// reverseReferrerCommissionsTx, so a row waiting for its turn is never paid out.
func reverseAffiliateCommissionsTx(ctx context.Context, conn *sql.Conn, now time.Time) error {
	after, err := affiliateCursorTx(ctx, conn, affiliateCursorReversal)
	if err != nil {
		return err
	}
	last, n, err := reverseCommissionRowsTx(ctx, conn, now, affiliateReversalBatchSQL, after, affiliateBatchRows)
	if err != nil {
		return err
	}
	if n < affiliateBatchRows {
		last = 0
	}
	return setAffiliateCursorTx(ctx, conn, affiliateCursorReversal, after, last)
}

// reverseReferrerCommissionsTx checks everything one affiliate could be paid now.
func reverseReferrerCommissionsTx(ctx context.Context, conn *sql.Conn, referrerID string, now time.Time) error {
	_, _, err := reverseCommissionRowsTx(ctx, conn, now, affiliateReversalReferrerSQL, referrerID)
	return err
}

// reverseCommissionRowsTx cancels commission on fees that were refunded,
// disputed or revoked, and on blocked attributions. A part already settled is
// owed back. A block alone only stops further payout, as in blockAttributionTx.
func reverseCommissionRowsTx(ctx context.Context, conn *sql.Conn, now time.Time, query string, args ...any) (last int64, n int, err error) {
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, 0, fmt.Errorf("affiliate commission: list reversals: %w", err)
	}
	type reversal struct {
		id       int64
		returned bool
	}
	var revs []reversal
	for rows.Next() {
		var r reversal
		var blocked bool
		var settled, commission int64
		if err := rows.Scan(&r.id, &r.returned, &blocked, &settled, &commission); err != nil {
			_ = rows.Close()
			return 0, 0, err
		}
		last, n = r.id, n+1
		if r.returned || (blocked && settled < commission) {
			revs = append(revs, r)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, 0, fmt.Errorf("affiliate commission: iterate reversals: %w", err)
	}
	for _, r := range revs {
		if r.returned {
			if _, err := returnCommissionSpendTx(ctx, conn, r.id, math.MaxInt64, now); err != nil {
				return 0, 0, err
			}
			continue
		}
		// A settled part stays open, so it is still owed if its payment comes back.
		if _, err := conn.ExecContext(ctx, `
UPDATE affiliate_commission_ledger
   SET status = CASE WHEN settled_credits > 0 THEN 'converted' ELSE 'void' END,
       commission_credits = CASE WHEN settled_credits > 0 THEN settled_credits ELSE commission_credits END,
       reversed_at_utc = CASE WHEN settled_credits > 0 THEN '' ELSE ? END, settlement_ref = 'blocked_attribution'
 WHERE id = ?`, now.Format(unlimTSFmt), r.id); err != nil {
			return 0, 0, fmt.Errorf("affiliate commission: block commission: %w", err)
		}
	}
	return last, n, nil
}

// returnCommissionSpendTx takes up to returned of the row's spend back out of
// the commission, in proportion, and gives the spend it took. A part already
// settled becomes owed.
func returnCommissionSpendTx(ctx context.Context, conn *sql.Conn, id, returned int64, now time.Time) (int64, error) {
	var spend, commission, settled, reversed, owed int64
	var kind, referredID, status string
	if err := conn.QueryRowContext(ctx, `
SELECT kind, referred_account_id, spend_credits, commission_credits, settled_credits, reversed_credits, owed_credits, status
  FROM affiliate_commission_ledger WHERE id = ?`, id).Scan(&kind, &referredID, &spend, &commission, &settled, &reversed, &owed, &status); err != nil {
		return 0, fmt.Errorf("affiliate commission: load reversal: %w", err)
	}
	take := min(returned, spend)
	left := spend - take
	keep := mulDivInt64(commission-reversed, left, spend)
	if kind == "card_usage" {
		if err := addPaygCommissionTx(ctx, conn, referredID, keep-(commission-reversed)); err != nil {
			return 0, err
		}
	}
	reversedAt, ref := "", ""
	if left == 0 {
		reversedAt, ref = now.Format(unlimTSFmt), "payment_returned"
	}
	newReversed := max(settled-keep, reversed)
	owed += newReversed - reversed
	switch {
	case settled > 0 && keep <= settled:
		commission, status = settled, "converted"
	case left == 0:
		status = "void" // commission_credits stays as the record of what was cancelled
	default:
		commission = keep
	}
	if _, err := conn.ExecContext(ctx, `
UPDATE affiliate_commission_ledger
   SET spend_credits = ?, commission_credits = ?, reversed_credits = ?, owed_credits = ?, status = ?,
       reversed_at_utc = ?, settlement_ref = CASE WHEN ? <> '' THEN ? ELSE settlement_ref END
 WHERE id = ?`, left, commission, newReversed, owed, status, reversedAt, ref, ref, id); err != nil {
		return 0, fmt.Errorf("affiliate commission: reverse commission: %w", err)
	}
	return take, nil
}

// returnCardPaymentTx cancels commission on spending paid with a card payment
// that was taken back. taken is the total taken back from the payment so far,
// refunded its part refunded before this event, and shortfall is what the balance
// no longer covered this time. The fee of an Unlimited period bought with this
// very payment is cancelled on its own (unlimitedChargePaymentVoidSQL), except a
// part given back as balance that no refund took out again. A payment never
// cancels more than was taken from it at one time, however often it is disputed
// and won.
func returnCardPaymentTx(ctx context.Context, conn *sql.Conn, accountID, paymentIntentID string, taken, refunded, shortfall int64, now time.Time) error {
	var fee, restored, done int64
	if err := conn.QueryRowContext(ctx, `
SELECT COALESCE((SELECT c.price_credits FROM plan_fee_charges c WHERE c.account_id = ?1 AND c.idempotency_key = ?2 AND c.idempotency_key <> ''), 0),
       COALESCE((SELECT r.restore_credits FROM plan_fee_charges c JOIN plan_fee_revocations r ON r.charge_id = c.id
                  WHERE c.account_id = ?1 AND c.idempotency_key = ?2 AND c.idempotency_key <> ''), 0),
       COALESCE((SELECT returned_credits FROM affiliate_payment_returns WHERE payment_intent_id = ?3), 0)`,
		accountID, unlimitedPaymentKeyPrefix+paymentIntentID, paymentIntentID).Scan(&fee, &restored, &done); err != nil {
		return fmt.Errorf("affiliate commission: returned payment: %w", err)
	}
	// A refund that cancelled no commission took the restored balance itself.
	fee -= max(restored-max(refunded-done, 0), 0)
	used := min(shortfall, taken-fee-done)
	if used <= 0 {
		return nil
	}
	if referred, err := hasRow(ctx, conn, "affiliate referral", `SELECT EXISTS(SELECT 1 FROM affiliate_attributions WHERE referred_account_id = ?)`, accountID); err != nil || !referred {
		return err
	}
	if _, err := conn.ExecContext(ctx, `
INSERT INTO affiliate_payment_returns (payment_intent_id, returned_credits, updated_at_utc) VALUES (?, ?, ?)
ON CONFLICT(payment_intent_id) DO UPDATE SET returned_credits = returned_credits + excluded.returned_credits, updated_at_utc = excluded.updated_at_utc`,
		paymentIntentID, used, now.UTC().Format(unlimTSFmt)); err != nil {
		return fmt.Errorf("affiliate commission: note returned payment: %w", err)
	}
	return returnCardSpendCommissionTx(ctx, conn, accountID, used, now)
}

const affiliateNewestFeeSQL = `
SELECT c.id, c.created_at_utc, c.price_credits - COALESCE(r.restore_credits, 0) - COALESCE(fr.returned_credits, 0) AS unreturned
  FROM plan_fee_charges c
  LEFT JOIN plan_fee_revocations r ON r.charge_id = c.id
  LEFT JOIN affiliate_fee_returns fr ON fr.charge_id = c.id
 WHERE c.account_id = ? AND c.funding = 'balance' AND substr(c.idempotency_key, 1, length('` + unlimitedPaymentKeyPrefix + `')) <> '` + unlimitedPaymentKeyPrefix + `'
   AND c.price_credits > COALESCE(r.restore_credits, 0) + COALESCE(fr.returned_credits, 0)
 ORDER BY c.id DESC LIMIT 1`

// returnCardSpendCommissionTx cancels commission on spending whose card payment
// was taken back: card-funded usage and Unlimited fees paid from the balance,
// newest first. usedCredits is the returned amount the buyer had already spent,
// so returning an unspent balance cancels nothing.
func returnCardSpendCommissionTx(ctx context.Context, conn *sql.Conn, accountID string, usedCredits int64, now time.Time) error {
	if usedCredits <= 0 {
		return nil
	}
	stamp := now.UTC().Format(unlimTSFmt)
	for usedCredits > 0 {
		var usageID, feeID, feeLeft, over int64
		var usageAt, feeAt, overAt string
		if err := conn.QueryRowContext(ctx, `SELECT over_card_spend_credits, over_card_at_utc FROM affiliate_payg_totals WHERE referred_account_id = ?`, accountID).Scan(&over, &overAt); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("affiliate commission: find usage over the limit: %w", err)
		}
		if err := conn.QueryRowContext(ctx, `
SELECT id, accrued_at_utc FROM affiliate_commission_ledger
 WHERE kind = 'card_usage' AND referred_account_id = ? AND reversed_at_utc = '' AND spend_credits > 0
 ORDER BY id DESC LIMIT 1`, accountID).Scan(&usageID, &usageAt); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("affiliate commission: find card usage: %w", err)
		}
		if err := conn.QueryRowContext(ctx, affiliateNewestFeeSQL, accountID).Scan(&feeID, &feeAt, &feeLeft); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("affiliate commission: find balance fee: %w", err)
		}
		if usageID == 0 && feeID == 0 && over == 0 {
			return nil
		}
		usageTime, _ := parseStamp(usageAt)
		feeTime, _ := parseStamp(feeAt)
		overTime, _ := parseStamp(overAt)
		// Usage over the limit is newer than the usage that reached it.
		if over > 0 && (feeID == 0 || overTime.After(feeTime)) {
			take := min(usedCredits, over)
			if _, err := conn.ExecContext(ctx, `UPDATE affiliate_payg_totals SET over_card_spend_credits = over_card_spend_credits - ? WHERE referred_account_id = ?`, take, accountID); err != nil {
				return fmt.Errorf("affiliate commission: return usage over the limit: %w", err)
			}
			usedCredits -= take
			continue
		}
		if feeID == 0 || (usageID != 0 && usageTime.After(feeTime)) {
			took, err := returnCommissionSpendTx(ctx, conn, usageID, usedCredits, now.UTC())
			if err != nil {
				return err
			}
			usedCredits -= took
			continue
		}
		take := min(usedCredits, feeLeft)
		if _, err := conn.ExecContext(ctx, `
INSERT INTO affiliate_fee_returns (charge_id, returned_credits, updated_at_utc) VALUES (?, ?, ?)
ON CONFLICT(charge_id) DO UPDATE SET returned_credits = returned_credits + excluded.returned_credits, updated_at_utc = excluded.updated_at_utc`, feeID, take, stamp); err != nil {
			return fmt.Errorf("affiliate commission: return balance fee: %w", err)
		}
		usedCredits -= take
	}
	return nil
}

// affiliateNewTermsTx reports whether a referral is on the limited-term program
// and, if so, whether usage at now is inside its earning term. The term starts
// with the first commissioned usage, which must come within one term of signup.
// Enrolled partners keep the terms of their own deal.
func affiliateNewTermsTx(ctx context.Context, conn allowanceDB, cfg config.AffiliateConfig, referrerID, referredID, attributedAtUTC string, now time.Time) (newTerms, inTerm bool, err error) {
	if strings.TrimSpace(cfg.NewTermsSinceUTC) == "" {
		return false, false, nil
	}
	since, ok1 := parseStamp(cfg.NewTermsSinceUTC)
	attributed, ok2 := parseStamp(attributedAtUTC)
	if !ok1 || !ok2 {
		return false, false, errors.New("affiliate commission: invalid new-terms timestamp")
	}
	if attributed.Before(since) {
		return false, false, nil
	}
	if partner, err := hasRow(ctx, conn, "affiliate partner", `SELECT EXISTS(SELECT 1 FROM partners WHERE account_id = ?)`, referrerID); err != nil || partner {
		return false, false, err
	}
	start, within := attributed, now.Before(attributed.AddDate(0, cfg.NewTermsMonths, 0))
	var raw string
	err = conn.QueryRowContext(ctx, `SELECT started_at_utc FROM affiliate_payg_terms WHERE referred_account_id = ?`, referredID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return true, within, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("affiliate commission: usage term: %w", err)
	}
	if start, ok1 = parseStamp(raw); !ok1 {
		return false, false, errors.New("affiliate commission: invalid usage term start")
	}
	return true, now.Before(start.AddDate(0, cfg.NewTermsMonths, 0)), nil
}

func startAffiliatePaygTermTx(ctx context.Context, conn *sql.Conn, referredID string, now time.Time) error {
	if _, err := conn.ExecContext(ctx, `
INSERT INTO affiliate_payg_terms (referred_account_id, started_at_utc) VALUES (?, ?)
ON CONFLICT(referred_account_id) DO NOTHING`, referredID, now.UTC().Format(unlimTSFmt)); err != nil {
		return fmt.Errorf("affiliate commission: start usage term: %w", err)
	}
	return nil
}

// paygCommissionLeftTx is how much more payg commission the referred account can
// earn its referrer under the limited terms.
func paygCommissionLeftTx(ctx context.Context, conn *sql.Conn, cfg config.AffiliateConfig, referredID string) (int64, error) {
	var earned int64
	err := conn.QueryRowContext(ctx, `SELECT commission_credits FROM affiliate_payg_totals WHERE referred_account_id = ?`, referredID).Scan(&earned)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("affiliate commission: payg total: %w", err)
	}
	return max(cfg.PaygCommissionCap-earned, 0), nil
}

// addPaygCommissionTx moves the total that paygCommissionLeftTx reads.
func addPaygCommissionTx(ctx context.Context, conn *sql.Conn, referredID string, delta int64) error {
	if _, err := conn.ExecContext(ctx, `
INSERT INTO affiliate_payg_totals (referred_account_id, commission_credits) VALUES (?1, max(?2, 0))
ON CONFLICT(referred_account_id) DO UPDATE SET commission_credits = max(commission_credits + ?2, 0)`, referredID, delta); err != nil {
		return fmt.Errorf("affiliate commission: update payg total: %w", err)
	}
	return nil
}

// splitPaygSpend divides usage that would earn at rateBps into the part that
// earns under the limit, its commission, and the part over the limit.
func splitPaygSpend(spend, rateBps, left int64) (earning, commission, over int64) {
	commission = mulDivInt64(spend, rateBps, 10_000)
	if commission <= left {
		return spend, commission, 0
	}
	if left <= 0 {
		return 0, 0, spend
	}
	earning = min(mulDivInt64(left, 10_000, rateBps)+1, spend)
	return earning, left, spend - earning
}

// addPaygOverLimitTx notes usage that earned nothing because of the limit.
func addPaygOverLimitTx(ctx context.Context, conn *sql.Conn, referredID string, card, crypto int64, now time.Time) error {
	if card <= 0 && crypto <= 0 {
		return nil
	}
	if _, err := conn.ExecContext(ctx, `
UPDATE affiliate_payg_totals
   SET over_card_spend_credits = over_card_spend_credits + ?1,
       over_card_at_utc = CASE WHEN ?1 > 0 THEN ?2 ELSE over_card_at_utc END,
       over_crypto_spend_credits = over_crypto_spend_credits + ?3
 WHERE referred_account_id = ?4`, max(card, 0), now.UTC().Format(unlimTSFmt), max(crypto, 0), referredID); err != nil {
		return fmt.Errorf("affiliate commission: note usage over the limit: %w", err)
	}
	return nil
}

const affiliateFreedPaygSQL = `
SELECT t.referred_account_id, t.commission_credits, t.over_crypto_spend_credits, COALESCE(a.referrer_account_id, '')
  FROM affiliate_payg_totals t INDEXED BY idx_apt_over_crypto
  LEFT JOIN affiliate_attributions a ON a.referred_account_id = t.referred_account_id AND a.blocked_reason = ''
 WHERE t.over_crypto_spend_credits > 0 AND t.commission_credits < ? LIMIT ?`

// earnFreedPaygCommissionTx pays commission on crypto usage that was over the
// limit, once a returned card payment has made room under it.
func earnFreedPaygCommissionTx(ctx context.Context, conn *sql.Conn, cfg config.AffiliateConfig, now time.Time) error {
	if !cfg.Enabled || cfg.PaygCryptoBps <= 0 || strings.TrimSpace(cfg.NewTermsSinceUTC) == "" {
		return nil
	}
	rows, err := conn.QueryContext(ctx, affiliateFreedPaygSQL, cfg.PaygCommissionCap, affiliateDecideRows)
	if err != nil {
		return fmt.Errorf("affiliate commission: list freed usage: %w", err)
	}
	type freed struct {
		referred, referrer string
		earned, over       int64
	}
	var list []freed
	for rows.Next() {
		var f freed
		if err := rows.Scan(&f.referred, &f.earned, &f.over, &f.referrer); err != nil {
			_ = rows.Close()
			return err
		}
		list = append(list, f)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("affiliate commission: iterate freed usage: %w", err)
	}
	now = now.UTC()
	for _, f := range list {
		spend, commission, over := splitPaygSpend(f.over, cfg.PaygCryptoBps, cfg.PaygCommissionCap-f.earned)
		if f.referrer == "" {
			commission, over = 0, 0 // a blocked referral earns nothing
		}
		if commission > 0 {
			if _, err := conn.ExecContext(ctx, `
INSERT INTO affiliate_ledger (
    referrer_account_id, referred_account_id, source_type, source_ref_id,
    paid_spend_credits, net_margin_credits, rate_bps, commission_credits,
    tier_at_accrual, status, accrued_at_utc, mature_at_utc
) VALUES (?, ?, 'routed', ?, ?, 0, ?, ?, 'starter', 'pending', ?, ?)`,
				f.referrer, f.referred, fmt.Sprintf("payg_freed:%s:%d:%d", f.referred, now.UnixNano(), f.over),
				spend, cfg.PaygCryptoBps, commission,
				now.Format(time.RFC3339Nano), now.AddDate(0, 0, cfg.SettlementHoldDays).Format(time.RFC3339Nano)); err != nil {
				return fmt.Errorf("affiliate commission: earn freed usage: %w", err)
			}
		}
		if _, err := conn.ExecContext(ctx, `
UPDATE affiliate_payg_totals SET commission_credits = commission_credits + ?, over_crypto_spend_credits = ? WHERE referred_account_id = ?`,
			commission, over, f.referred); err != nil {
			return fmt.Errorf("affiliate commission: update freed usage: %w", err)
		}
	}
	return nil
}

// cardCommissionableTx is the part of cardSpend covered by card money the
// account has paid, not had returned, and not yet earned commission on.
func cardCommissionableTx(ctx context.Context, conn *sql.Conn, accountID string, cardSpend int64) (int64, error) {
	var left int64
	if err := conn.QueryRowContext(ctx, `
SELECT COALESCE((SELECT SUM(credited_credits - clawback_offset_credits - refunded_credits) FROM prepaid_stripe_payments WHERE account_id = ?1), 0)
     - COALESCE((SELECT SUM(clawed_back_credits + shortfall_credits) FROM prepaid_stripe_disputes WHERE account_id = ?1 AND status IN ('open', 'lost')), 0)
     - COALESCE((SELECT SUM(spend_credits) FROM affiliate_commission_ledger WHERE kind = 'card_usage' AND referred_account_id = ?1), 0)
     - COALESCE((SELECT over_card_spend_credits FROM affiliate_payg_totals WHERE referred_account_id = ?1), 0)`, accountID).Scan(&left); err != nil {
		return 0, fmt.Errorf("affiliate commission: card funds: %w", err)
	}
	return max(min(cardSpend, left), 0), nil
}

// accrueCardUsageCommissionTx adds commission on card-funded usage to the
// account's row of the day, or opens one. Each addition restarts the hold.
func accrueCardUsageCommissionTx(ctx context.Context, conn *sql.Conn, cfg config.AffiliateConfig, referrerID, referredID string, spend, commission int64, now time.Time) error {
	now = now.UTC()
	matureAt := now.AddDate(0, 0, cfg.CardHoldDays).Format(unlimTSFmt)
	res, err := conn.ExecContext(ctx, `
UPDATE affiliate_commission_ledger
   SET spend_credits = spend_credits + ?1, commission_credits = commission_credits + ?2, mature_at_utc = ?3
 WHERE id = (SELECT MAX(id) FROM affiliate_commission_ledger WHERE kind = 'card_usage' AND referred_account_id = ?4)
   AND status = 'pending' AND reversed_at_utc = '' AND rate_bps = ?5 AND substr(accrued_at_utc, 1, 10) = ?6`,
		spend, commission, matureAt, referredID, cfg.PaygCardBps, now.Format(time.DateOnly))
	if err != nil {
		return fmt.Errorf("affiliate commission: add card usage: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n > 0 {
		return err
	}
	if _, err := conn.ExecContext(ctx, `
INSERT INTO affiliate_commission_ledger (kind, referrer_account_id, referred_account_id, spend_credits, rate_bps, commission_credits, status, accrued_at_utc, mature_at_utc)
VALUES ('card_usage', ?, ?, ?, ?, ?, 'pending', ?, ?)`,
		referrerID, referredID, spend, cfg.PaygCardBps, commission, now.Format(unlimTSFmt), matureAt); err != nil {
		return fmt.Errorf("affiliate commission: insert card usage: %w", err)
	}
	return nil
}

// affiliateDebtSQL lists debts that can be collected now.
const affiliateDebtSQL = `
SELECT l.id, l.referrer_account_id, l.referred_account_id, l.owed_credits FROM affiliate_commission_ledger l INDEXED BY idx_acl_owed
 WHERE l.owed_credits > 0 AND (?1 = '' OR l.referrer_account_id = ?1)
   AND (EXISTS (SELECT 1 FROM affiliate_commission_ledger a WHERE a.referrer_account_id = l.referrer_account_id AND a.status = 'available' AND a.settled_credits < a.commission_credits)
        OR EXISTS (SELECT 1 FROM affiliate_ledger a WHERE a.referrer_account_id = l.referrer_account_id AND a.status = 'available' AND a.settled_credits < a.commission_credits))
 ORDER BY l.id LIMIT ?2`

// collectAffiliateDebtTx takes owed commission from the referrer's
// available commission, a few debts at a time. An empty accountID collects from
// every referrer.
func collectAffiliateDebtTx(ctx context.Context, conn *sql.Conn, accountID string, now time.Time) error {
	rows, err := conn.QueryContext(ctx, affiliateDebtSQL, strings.TrimSpace(accountID), affiliateDecideRows)
	if err != nil {
		return fmt.Errorf("affiliate commission: list debts: %w", err)
	}
	type debt struct {
		id, owed          int64
		account, referred string
	}
	var debts []debt
	for rows.Next() {
		var d debt
		if err := rows.Scan(&d.id, &d.account, &d.referred, &d.owed); err != nil {
			_ = rows.Close()
			return err
		}
		debts = append(debts, d)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("affiliate commission: iterate debts: %w", err)
	}
	for _, d := range debts {
		available, err := availableCommissionTx(ctx, conn, d.account)
		if err != nil {
			return err
		}
		take := min(d.owed, available)
		if take <= 0 {
			continue
		}
		if _, _, err := consumeAvailableCommissionsTx(ctx, conn, d.account, d.referred, take, "converted", fmt.Sprintf("clawback:%d", d.id), now); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `UPDATE affiliate_commission_ledger SET owed_credits = owed_credits - ? WHERE id = ?`, take, d.id); err != nil {
			return fmt.Errorf("affiliate commission: collect debt: %w", err)
		}
	}
	return nil
}

func availableCommissionTx(ctx context.Context, q allowanceDB, accountID string) (int64, error) {
	var n int64
	if err := q.QueryRowContext(ctx, `
SELECT COALESCE((SELECT SUM(commission_credits - settled_credits) FROM affiliate_ledger WHERE referrer_account_id = ?1 AND status = 'available'), 0)
     + COALESCE((SELECT SUM(commission_credits - settled_credits) FROM affiliate_commission_ledger WHERE referrer_account_id = ?1 AND status = 'available'), 0)`, accountID).Scan(&n); err != nil {
		return 0, fmt.Errorf("affiliate: available commission: %w", err)
	}
	return n, nil
}

type affiliateCommissionSummary struct {
	pending, available, earned int64
	entries                    []AffiliateCommissionEntry
}

func loadAffiliateCommissionSummary(ctx context.Context, q allowanceDB, accountID string, limit int) (affiliateCommissionSummary, error) {
	out := affiliateCommissionSummary{entries: []AffiliateCommissionEntry{}}
	// Commission on a returned payment was never earned, even while it is still
	// owed back or after it was collected.
	if err := q.QueryRowContext(ctx, `
SELECT COALESCE(SUM(CASE WHEN status = 'pending' THEN commission_credits ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN status = 'available' THEN commission_credits - settled_credits ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN status <> 'void' AND kind <> 'payout_return' THEN commission_credits - reversed_credits ELSE 0 END), 0)
  FROM affiliate_commission_ledger WHERE referrer_account_id = ?`, accountID).Scan(&out.pending, &out.available, &out.earned); err != nil {
		return out, fmt.Errorf("affiliate commission: summary: %w", err)
	}
	rows, err := q.QueryContext(ctx, `
SELECT id, kind, referred_account_id, spend_credits, rate_bps, commission_credits, settled_credits, reversed_credits, status, accrued_at_utc, mature_at_utc
  FROM affiliate_commission_ledger WHERE referrer_account_id = ? AND kind <> 'payout_return' ORDER BY id DESC LIMIT ?`, accountID, limit)
	if err != nil {
		return out, fmt.Errorf("affiliate commission: entries: %w", err)
	}
	for rows.Next() {
		var e AffiliateCommissionEntry
		if err := rows.Scan(&e.ID, &e.Kind, &e.ReferredAccountID, &e.SpendCredits, &e.RateBps, &e.CommissionCredits, &e.SettledCredits, &e.ReversedCredits, &e.Status, &e.AccruedAtUTC, &e.MatureAtUTC); err != nil {
			_ = rows.Close()
			return out, err
		}
		out.entries = append(out.entries, e)
	}
	return out, errors.Join(rows.Err(), rows.Close())
}
