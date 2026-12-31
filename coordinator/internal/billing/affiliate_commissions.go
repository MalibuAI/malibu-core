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
// account and UTC day of card-funded usage.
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
CREATE INDEX IF NOT EXISTS idx_acl_card_usage ON affiliate_commission_ledger(referred_account_id, id) WHERE kind = 'card_usage';
CREATE INDEX IF NOT EXISTS idx_acl_referrer_status ON affiliate_commission_ledger(referrer_account_id, status, id);
CREATE INDEX IF NOT EXISTS idx_acl_pending_mature ON affiliate_commission_ledger(mature_at_utc) WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS idx_acl_owed ON affiliate_commission_ledger(referrer_account_id) WHERE owed_credits > 0;
`

// affiliateSinceLayout sorts before every stored timestamp of its second.
const affiliateSinceLayout = "2006-01-02T15:04:05"

// affiliateTermGrace is taken off the end of the earning term so a
// renewal due on the anniversary (or the 13th 30-day period) never earns a
// thirteenth monthly commission.
const affiliateTermGrace = 5 * 24 * time.Hour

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

// settleAffiliateCommissionsTx reverses, settles buyer gifts, accrues, matures
// and collects, in that order, so a refunded fee never matures and a debt is taken from commission as
// soon as it becomes available.
func settleAffiliateCommissionsTx(ctx context.Context, conn *sql.Conn, cfg config.AffiliateConfig, now time.Time) (int64, error) {
	if err := reverseAffiliateCommissionsTx(ctx, conn, now); err != nil {
		return 0, err
	}
	if err := settleBuyerGiftsTx(ctx, conn, cfg, now); err != nil {
		return 0, err
	}
	if err := accrueUnlimitedCommissionsTx(ctx, conn, cfg, now); err != nil {
		return 0, err
	}
	res, err := conn.ExecContext(ctx, `UPDATE affiliate_commission_ledger SET status = 'available' WHERE status = 'pending' AND mature_at_utc <= ?`, now.Format(unlimTSFmt))
	if err != nil {
		return 0, fmt.Errorf("affiliate commission: mature: %w", err)
	}
	matured, _ := res.RowsAffected()
	return matured, collectAffiliateDebtTx(ctx, conn, "", now)
}

type unlimitedCommissionCharge struct {
	id, fee, startMs         int64
	account, referrer        string
	attributedAt, chargedRaw string
}

func accrueUnlimitedCommissionsTx(ctx context.Context, conn *sql.Conn, cfg config.AffiliateConfig, now time.Time) error {
	if !cfg.Enabled || cfg.UnlimitedBps <= 0 || strings.TrimSpace(cfg.NewTermsSinceUTC) == "" {
		return nil
	}
	since, ok := parseStamp(cfg.NewTermsSinceUTC)
	if !ok {
		return errors.New("affiliate commission: invalid new_terms_since_utc")
	}
	// Enrolled partners are paid through their statement, never twice.
	rows, err := conn.QueryContext(ctx, `
SELECT p.id, p.price_credits, p.period_start_ms, p.account_id, aa.referrer_account_id, aa.attributed_at_utc, p.created_at_utc
  FROM affiliate_attributions aa
  JOIN plan_fee_charges p ON p.account_id = aa.referred_account_id
 WHERE aa.blocked_reason = ''
   AND aa.attributed_at_utc >= ?
   AND p.funding <> 'operator_grant'
   AND p.period_start_ms <= ?
   AND NOT EXISTS (SELECT 1 FROM affiliate_commission_ledger l WHERE l.charge_id = p.id)
   AND NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = p.id)
   AND NOT EXISTS (SELECT 1 FROM unlimited_subscription_invoices i WHERE `+unlimitedTrialInvoiceMatchSQL+`)
   AND NOT EXISTS (SELECT 1 FROM partners pt WHERE pt.account_id = aa.referrer_account_id)
   AND NOT EXISTS (SELECT 1 FROM partner_attributions pa WHERE pa.account_id = p.account_id AND pa.blocked_reason = '')
   AND NOT (`+unlimitedChargePaymentVoidSQL+`)
 ORDER BY p.period_start_ms, p.id`, since.UTC().Format(affiliateSinceLayout), now.UnixMilli(), UnlimitedTrialFeeCents)
	if err != nil {
		return fmt.Errorf("affiliate commission: list charges: %w", err)
	}
	var charges []unlimitedCommissionCharge
	for rows.Next() {
		var c unlimitedCommissionCharge
		if err := rows.Scan(&c.id, &c.fee, &c.startMs, &c.account, &c.referrer, &c.attributedAt, &c.chargedRaw); err != nil {
			_ = rows.Close()
			return err
		}
		charges = append(charges, c)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("affiliate commission: iterate charges: %w", err)
	}
	for _, c := range charges {
		if err := accrueUnlimitedChargeTx(ctx, conn, cfg, c, now); err != nil {
			return err
		}
	}
	return nil
}

func accrueUnlimitedChargeTx(ctx context.Context, conn *sql.Conn, cfg config.AffiliateConfig, c unlimitedCommissionCharge, now time.Time) error {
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

// unlimitedChargePaymentVoidSQL matches a plan_fee_charges alias p whose own
// payment was refunded (even in part) or disputed. It covers payments returned
// after the period ended, which revoke no charge.
const unlimitedChargePaymentVoidSQL = `
EXISTS (
    SELECT 1 FROM unlimited_subscription_invoices v
     WHERE v.account_id = p.account_id AND v.payment_intent_id <> ''
       AND (v.charge_id = p.id
            OR p.idempotency_key = 'stripe:' || v.stripe_invoice_id
            OR substr(p.idempotency_key, 1, length(v.stripe_invoice_id) + 8) = 'stripe:' || v.stripe_invoice_id || ':')
       AND (EXISTS (SELECT 1 FROM prepaid_stripe_events e WHERE e.payment_intent_id = v.payment_intent_id AND e.event_type IN ('charge.refunded', 'charge.dispute.created'))
            OR EXISTS (SELECT 1 FROM prepaid_stripe_disputes d WHERE d.payment_intent_id = v.payment_intent_id))
)
OR EXISTS (
    SELECT 1 FROM prepaid_stripe_payments sp
     WHERE sp.account_id = p.account_id
       AND p.idempotency_key = '` + unlimitedPaymentKeyPrefix + `' || sp.payment_intent_id
       AND (sp.refunded_credits > 0
            OR EXISTS (SELECT 1 FROM prepaid_stripe_disputes d WHERE d.payment_intent_id = sp.payment_intent_id))
)`

// reverseAffiliateCommissionsTx cancels commission on fees that were refunded,
// disputed or revoked, and on blocked attributions. A part already settled is
// owed back, except on a blocked attribution, which only stops further payout
// as in blockAttributionTx.
func reverseAffiliateCommissionsTx(ctx context.Context, conn *sql.Conn, now time.Time) error {
	rows, err := conn.QueryContext(ctx, `
SELECT l.id, l.kind,
       EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = l.charge_id) OR (`+unlimitedChargePaymentVoidSQL+`),
       EXISTS (SELECT 1 FROM affiliate_attributions aa WHERE aa.referred_account_id = l.referred_account_id AND aa.blocked_reason <> '')
  FROM affiliate_commission_ledger l
  LEFT JOIN plan_fee_charges p ON p.id = l.charge_id
 WHERE l.reversed_at_utc = ''`)
	if err != nil {
		return fmt.Errorf("affiliate commission: list reversals: %w", err)
	}
	type reversal struct {
		id       int64
		returned bool
	}
	var revs []reversal
	for rows.Next() {
		var r reversal
		var kind string
		var blocked bool
		if err := rows.Scan(&r.id, &kind, &r.returned, &blocked); err != nil {
			_ = rows.Close()
			return err
		}
		if r.returned = r.returned && kind == "unlimited"; r.returned || blocked {
			revs = append(revs, r)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("affiliate commission: iterate reversals: %w", err)
	}
	for _, r := range revs {
		if r.returned {
			if _, err := returnCommissionSpendTx(ctx, conn, r.id, math.MaxInt64, now); err != nil {
				return err
			}
			continue
		}
		if _, err := conn.ExecContext(ctx, `
UPDATE affiliate_commission_ledger
   SET status = CASE WHEN settled_credits > 0 THEN 'converted' ELSE 'void' END,
       commission_credits = CASE WHEN settled_credits > 0 THEN settled_credits ELSE commission_credits END,
       reversed_at_utc = ?, settlement_ref = 'blocked_attribution'
 WHERE id = ?`, now.Format(unlimTSFmt), r.id); err != nil {
			return fmt.Errorf("affiliate commission: block commission: %w", err)
		}
	}
	return nil
}

// returnCommissionSpendTx takes up to returned of the row's spend back out of
// the commission, in proportion, and gives the spend it took. A part already
// settled becomes owed.
func returnCommissionSpendTx(ctx context.Context, conn *sql.Conn, id, returned int64, now time.Time) (int64, error) {
	var spend, commission, settled, reversed, owed int64
	var status string
	if err := conn.QueryRowContext(ctx, `
SELECT spend_credits, commission_credits, settled_credits, reversed_credits, owed_credits, status
  FROM affiliate_commission_ledger WHERE id = ?`, id).Scan(&spend, &commission, &settled, &reversed, &owed, &status); err != nil {
		return 0, fmt.Errorf("affiliate commission: load reversal: %w", err)
	}
	take := min(returned, spend)
	left := spend - take
	keep := mulDivInt64(commission-reversed, left, spend)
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

// returnCardUsageCommissionTx cancels commission on card-funded usage whose
// payment was taken back. usedCredits is the returned amount the buyer had
// already spent, so returning an unspent balance cancels nothing. The newest
// usage is cancelled first.
func returnCardUsageCommissionTx(ctx context.Context, conn *sql.Conn, accountID string, usedCredits int64, now time.Time) error {
	for usedCredits > 0 {
		var id int64
		err := conn.QueryRowContext(ctx, `
SELECT id FROM affiliate_commission_ledger
 WHERE kind = 'card_usage' AND referred_account_id = ? AND reversed_at_utc = '' AND spend_credits > 0
 ORDER BY id DESC LIMIT 1`, accountID).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("affiliate commission: find card usage: %w", err)
		}
		took, err := returnCommissionSpendTx(ctx, conn, id, usedCredits, now.UTC())
		if err != nil {
			return err
		}
		usedCredits -= took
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

// cardCommissionableTx is the part of cardSpend covered by card money the
// account has paid, not had returned, and not yet earned commission on.
func cardCommissionableTx(ctx context.Context, conn *sql.Conn, accountID string, cardSpend int64) (int64, error) {
	var left int64
	if err := conn.QueryRowContext(ctx, `
SELECT COALESCE((SELECT SUM(credited_credits - clawback_offset_credits - refunded_credits) FROM prepaid_stripe_payments WHERE account_id = ?1), 0)
     - COALESCE((SELECT SUM(clawed_back_credits + shortfall_credits) FROM prepaid_stripe_disputes WHERE account_id = ?1 AND status IN ('open', 'lost')), 0)
     - COALESCE((SELECT SUM(spend_credits) FROM affiliate_commission_ledger WHERE kind = 'card_usage' AND referred_account_id = ?1), 0)`, accountID).Scan(&left); err != nil {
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

// collectAffiliateDebtTx takes owed commission from the referrer's
// available commission. An empty accountID collects from every referrer.
func collectAffiliateDebtTx(ctx context.Context, conn *sql.Conn, accountID string, now time.Time) error {
	rows, err := conn.QueryContext(ctx, `
SELECT id, referrer_account_id, owed_credits FROM affiliate_commission_ledger
 WHERE owed_credits > 0 AND (?1 = '' OR referrer_account_id = ?1)
 ORDER BY id`, strings.TrimSpace(accountID))
	if err != nil {
		return fmt.Errorf("affiliate commission: list debts: %w", err)
	}
	type debt struct {
		id, owed int64
		account  string
	}
	var debts []debt
	for rows.Next() {
		var d debt
		if err := rows.Scan(&d.id, &d.account, &d.owed); err != nil {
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
		if _, _, err := consumeAvailableCommissionsTx(ctx, conn, d.account, take, "converted", fmt.Sprintf("clawback:%d", d.id), now); err != nil {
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
