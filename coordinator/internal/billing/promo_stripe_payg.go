package billing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// DefaultStripePaygPromoHoldWindow delays unlocking Stripe PAYG deposit bonuses
	// so immediate refunds or stolen-card chargebacks void the grant before spend (D3/C4).
	DefaultStripePaygPromoHoldWindow = 24 * time.Hour

	// stripePaygRecheckBackoff rotates deferred (unspent / blocked) due grants to
	// the back of the unlock queue so they never starve newer eligible grants.
	stripePaygRecheckBackoff = 10 * time.Minute

	// stripePaygReservationSentinel keeps reserved PAYG redemptions active until
	// unlock or void (never auto-expired by the 35m Unlimited checkout TTL sweep).
	stripePaygReservationSentinel = "9999-12-31T23:59:59Z"
)

const promoStripePaygDDL = `
CREATE TABLE IF NOT EXISTS pending_promo_grants (
    payment_intent_id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL,
    promo_code TEXT NOT NULL REFERENCES promo_codes(code),
    deposit_credits INTEGER NOT NULL CHECK(deposit_credits > 0),
    bonus_credits INTEGER NOT NULL CHECK(bonus_credits > 0),
    superseded_referral_credits INTEGER NOT NULL DEFAULT 0 CHECK(superseded_referral_credits >= 0),
    min_deposit_credits INTEGER NOT NULL DEFAULT 0 CHECK(min_deposit_credits >= 0),
    required_paid_spend_credits INTEGER NOT NULL CHECK(required_paid_spend_credits > 0),
    baseline_paid_spend_credits INTEGER NOT NULL DEFAULT 0 CHECK(baseline_paid_spend_credits >= 0),
    promo_kind TEXT NOT NULL DEFAULT '',
    promo_bonus_bps INTEGER NOT NULL DEFAULT 0 CHECK(promo_bonus_bps >= 0),
    promo_bonus_credits INTEGER NOT NULL DEFAULT 0 CHECK(promo_bonus_credits >= 0),
    promo_max_bonus_credits INTEGER NOT NULL DEFAULT 0 CHECK(promo_max_bonus_credits >= 0),
    is_first_purchase INTEGER NOT NULL DEFAULT 0 CHECK(is_first_purchase IN (0,1)),
    card_fingerprint TEXT NOT NULL DEFAULT '',
    unlock_after_utc TEXT NOT NULL,
    next_check_at_utc TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL CHECK(status IN ('pending','granted','voided','clawed_back')),
    granted_at_utc TEXT NOT NULL DEFAULT '',
    voided_reason TEXT NOT NULL DEFAULT '',
    created_at_utc TEXT NOT NULL,
    updated_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_pending_promo_grants_due ON pending_promo_grants(status, next_check_at_utc, unlock_after_utc) WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS idx_pending_promo_grants_acct ON pending_promo_grants(account_id, created_at_utc);
CREATE INDEX IF NOT EXISTS idx_pending_promo_grants_code ON pending_promo_grants(promo_code, status);

CREATE TABLE IF NOT EXISTS promo_credit_clawbacks (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL,
    source_event_ref TEXT NOT NULL UNIQUE,
    payment_intent_id TEXT NOT NULL,
    promo_code TEXT NOT NULL,
    clawed_back_promo_credits INTEGER NOT NULL CHECK(clawed_back_promo_credits >= 0),
    charged_to_owed_credits INTEGER NOT NULL CHECK(charged_to_owed_credits >= 0),
    reason TEXT NOT NULL CHECK(reason IN ('stripe_refund','stripe_dispute','self_referral')),
    created_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_promo_credit_clawbacks_pi ON promo_credit_clawbacks(payment_intent_id, id);
CREATE INDEX IF NOT EXISTS idx_promo_credit_clawbacks_acct ON promo_credit_clawbacks(account_id, id);
CREATE INDEX IF NOT EXISTS idx_promo_credit_clawbacks_code ON promo_credit_clawbacks(promo_code);
CREATE TRIGGER IF NOT EXISTS promo_credit_clawbacks_no_update
BEFORE UPDATE ON promo_credit_clawbacks BEGIN SELECT RAISE(ABORT, 'promo_credit_clawbacks is append-only'); END;
CREATE TRIGGER IF NOT EXISTS promo_credit_clawbacks_no_delete
BEFORE DELETE ON promo_credit_clawbacks BEGIN SELECT RAISE(ABORT, 'promo_credit_clawbacks is append-only'); END;

CREATE TABLE IF NOT EXISTS promo_credit_clawback_reversals (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    clawback_id INTEGER NOT NULL REFERENCES promo_credit_clawbacks(id),
    account_id TEXT NOT NULL,
    payment_intent_id TEXT NOT NULL,
    promo_code TEXT NOT NULL,
    source_event_ref TEXT NOT NULL,
    restored_promo_credits INTEGER NOT NULL CHECK(restored_promo_credits >= 0),
    restored_owed_credits INTEGER NOT NULL CHECK(restored_owed_credits >= 0),
    created_at_utc TEXT NOT NULL,
    UNIQUE(clawback_id, source_event_ref)
);
CREATE INDEX IF NOT EXISTS idx_promo_cb_reversals_pi ON promo_credit_clawback_reversals(payment_intent_id, id);
CREATE INDEX IF NOT EXISTS idx_promo_cb_reversals_cb ON promo_credit_clawback_reversals(clawback_id);
CREATE INDEX IF NOT EXISTS idx_promo_cb_reversals_code ON promo_credit_clawback_reversals(promo_code);
CREATE TRIGGER IF NOT EXISTS promo_credit_clawback_reversals_no_update
BEFORE UPDATE ON promo_credit_clawback_reversals BEGIN SELECT RAISE(ABORT, 'promo_credit_clawback_reversals is append-only'); END;
CREATE TRIGGER IF NOT EXISTS promo_credit_clawback_reversals_no_delete
BEFORE DELETE ON promo_credit_clawback_reversals BEGIN SELECT RAISE(ABORT, 'promo_credit_clawback_reversals is append-only'); END;

CREATE TABLE IF NOT EXISTS promo_dispute_clawback_settlements (
    clawback_id INTEGER PRIMARY KEY REFERENCES promo_credit_clawbacks(id),
    payment_intent_id TEXT NOT NULL,
    settled_by_dispute_id TEXT NOT NULL,
    settled_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_promo_dispute_cb_settle_pi ON promo_dispute_clawback_settlements(payment_intent_id);
CREATE TRIGGER IF NOT EXISTS promo_dispute_clawback_settlements_no_update
BEFORE UPDATE ON promo_dispute_clawback_settlements BEGIN SELECT RAISE(ABORT, 'promo_dispute_clawback_settlements is append-only'); END;
CREATE TRIGGER IF NOT EXISTS promo_dispute_clawback_settlements_no_delete
BEFORE DELETE ON promo_dispute_clawback_settlements BEGIN SELECT RAISE(ABORT, 'promo_dispute_clawback_settlements is append-only'); END;

CREATE INDEX IF NOT EXISTS idx_promo_redemptions_fp_code_all ON promo_redemptions(promo_code, card_fingerprint) WHERE card_fingerprint <> '' AND status IN ('reserved','redeemed','voided','clawed_back');
`

// allocatedSpendOverlapTx assigns disjoint metered-spend intervals to the
// account's already-granted Stripe PAYG promos via a monotonic sweep ordered by
// (baseline ASC, granted_at ASC, payment_intent_id ASC), returning how much of
// [baselineSpend, +inf) is already consumed. This prevents 3+ overlapping or
// staggered deposits from double-counting spend.
func allocatedSpendOverlapTx(ctx context.Context, conn *sql.Conn, accountID string, baselineSpend int64) (int64, error) {
	rows, err := conn.QueryContext(ctx, `
SELECT baseline_paid_spend_credits, required_paid_spend_credits
  FROM pending_promo_grants
 WHERE account_id = ? AND status = 'granted'
 ORDER BY baseline_paid_spend_credits ASC, granted_at_utc ASC, payment_intent_id ASC`, accountID)
	if err != nil {
		return 0, fmt.Errorf("promo stripe payg: list granted spend: %w", err)
	}
	defer rows.Close()
	var cursor, overlap int64
	for rows.Next() {
		var b, r int64
		if err := rows.Scan(&b, &r); err != nil {
			return 0, fmt.Errorf("promo stripe payg: scan granted spend: %w", err)
		}
		start := max(cursor, b)
		end := start + r
		cursor = end
		if end > baselineSpend {
			overlap += end - max(start, baselineSpend)
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	return overlap, nil
}

// PendingPromoGrant represents a Stripe PAYG Spend-to-Unlock bonus awaiting
// cumulative paid spend and the 24h hold window.
type PendingPromoGrant struct {
	PaymentIntentID          string `json:"payment_intent_id"`
	AccountID                string `json:"account_id"`
	PromoCode                string `json:"promo_code"`
	DepositCredits           int64  `json:"deposit_credits"`
	BonusCredits             int64  `json:"bonus_credits"`
	MinDepositCredits        int64  `json:"min_deposit_credits"`
	RequiredPaidSpendCredits int64  `json:"required_paid_spend_credits"`
	BaselinePaidSpendCredits int64  `json:"baseline_paid_spend_credits"`
	UnlockAfterUTC           string `json:"unlock_after_utc"`
	Status                   string `json:"status"`
	GrantedAtUTC             string `json:"granted_at_utc,omitempty"`
	VoidedReason             string `json:"voided_reason,omitempty"`
	CreatedAtUTC             string `json:"created_at_utc"`
	UpdatedAtUTC             string `json:"updated_at_utc"`
}

// stripePromoPaidSpendCreditsTx returns cumulative metered paid spend (excluding
// promo credits and balance-funded Unlimited Plan fees) for Spend-to-Unlock checks.
func stripePromoPaidSpendCreditsTx(ctx context.Context, q allowanceDB, accountID string) (int64, error) {
	var spent int64
	if err := q.QueryRowContext(ctx, `
SELECT COALESCE((SELECT spent_credits FROM prepaid_balances WHERE account_id = ?1), 0)
     + MAX(COALESCE((SELECT routed_prepaid_gross_credits - routed_promo_credits FROM prepaid_ledger_totals WHERE account_id = ?1), 0), 0)
     + MAX(COALESCE((SELECT media_prepaid_gross_credits - media_promo_credits FROM prepaid_ledger_totals WHERE account_id = ?1), 0), 0)`,
		accountID).Scan(&spent); err != nil {
		return 0, fmt.Errorf("promo stripe payg: metered spend: %w", err)
	}
	return max(spent, 0), nil
}

// hasPriorPurchaseExcludingStripePITx checks whether accountID had any purchase
// prior to the already-recorded Stripe payment intent piID (used only when a
// second webhook arrives on AlreadyCredited without an existing grant row).
func hasPriorPurchaseExcludingStripePITx(ctx context.Context, conn *sql.Conn, accountID, piID string) (bool, error) {
	txHashKey := "stripe:" + piID
	var thisNetPaid int64
	if err := conn.QueryRowContext(ctx, `
SELECT COALESCE((SELECT credited_credits - clawback_offset_credits FROM prepaid_stripe_payments WHERE payment_intent_id = ?1), 0)`,
		piID).Scan(&thisNetPaid); err != nil {
		return true, fmt.Errorf("promo stripe payg: lookup this pi net paid: %w", err)
	}
	return hasRow(ctx, conn, "prior purchase excl pi", `SELECT
		EXISTS(SELECT 1 FROM prepaid_balances WHERE account_id = ?1 AND paid_credits > ?4)
		OR EXISTS(SELECT 1 FROM prepaid_payments WHERE account_id = ?1 AND status = 'credited' AND tx_hash <> ?2)
		OR EXISTS(SELECT 1 FROM prepaid_stripe_payments WHERE account_id = ?1 AND payment_intent_id <> ?3)
		OR EXISTS(SELECT 1 FROM plan_fee_charges WHERE account_id = ?1 AND funding <> 'operator_grant')
		OR EXISTS(SELECT 1 FROM unlimited_subscription_invoices WHERE account_id = ?1 AND charge_id > 0)`,
		accountID, txHashKey, piID, max(thisNetPaid, 0))
}

// ListPendingStripePromoGrants returns pending Spend-to-Unlock grants for accountID.
func (s *Store) ListPendingStripePromoGrants(ctx context.Context, accountID string) ([]PendingPromoGrant, error) {
	accountID = unlimTrim(accountID)
	if !unlimitedAccountIDPattern.MatchString(accountID) {
		return nil, ErrPlanInvalidInput
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT payment_intent_id, account_id, promo_code, deposit_credits, bonus_credits,
       min_deposit_credits, required_paid_spend_credits, baseline_paid_spend_credits,
       unlock_after_utc, status, granted_at_utc, voided_reason, created_at_utc, updated_at_utc
  FROM pending_promo_grants
 WHERE account_id = ? AND status = 'pending'
 ORDER BY created_at_utc DESC`, accountID)
	if err != nil {
		return nil, fmt.Errorf("promo stripe payg: list pending: %w", err)
	}
	defer rows.Close()
	out := []PendingPromoGrant{}
	for rows.Next() {
		var g PendingPromoGrant
		if err := rows.Scan(
			&g.PaymentIntentID, &g.AccountID, &g.PromoCode, &g.DepositCredits, &g.BonusCredits,
			&g.MinDepositCredits, &g.RequiredPaidSpendCredits, &g.BaselinePaidSpendCredits,
			&g.UnlockAfterUTC, &g.Status, &g.GrantedAtUTC, &g.VoidedReason, &g.CreatedAtUTC, &g.UpdatedAtUTC,
		); err != nil {
			return nil, fmt.Errorf("promo stripe payg: scan pending: %w", err)
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// cardFingerprintExceedsPromoCapTx enforces per-card redemption caps across
// accounts without allowing card_fingerprint_limit rejections to self-poison
// earlier legitimate grants. When beforeCreatedAt is non-empty, only earlier
// grants (by created_at_utc, payment_intent_id) or already-finalized redemptions
// count, deterministically tie-breaking simultaneous dual-account races.
func cardFingerprintExceedsPromoCapTx(ctx context.Context, conn *sql.Conn, p PromoCode, cardFP, excludePI, beforeCreatedAt string) (bool, error) {
	if cardFP == "" {
		return false, nil
	}
	var used int64
	if err := conn.QueryRowContext(ctx, `
SELECT COUNT(*)
  FROM promo_redemptions r
  LEFT JOIN pending_promo_grants g ON g.payment_intent_id = r.source_ref
 WHERE r.promo_code = ?1
   AND r.card_fingerprint = ?2
   AND r.card_fingerprint <> ''
   AND r.source_ref <> ?3
   AND r.status IN ('reserved','redeemed','voided','clawed_back')
   AND COALESCE(g.voided_reason, '') <> 'card_fingerprint_limit'
   AND (?4 = '' OR g.payment_intent_id IS NULL OR r.status IN ('redeemed','clawed_back')
        OR g.created_at_utc < ?4 OR (g.created_at_utc = ?4 AND r.source_ref < ?3))`,
		p.Code, cardFP, excludePI, beforeCreatedAt).Scan(&used); err != nil {
		return false, fmt.Errorf("promo stripe payg: fp cap: %w", err)
	}
	return used >= p.MaxRedemptionsPerAccount, nil
}

func voidPendingStripePromoTx(ctx context.Context, conn *sql.Conn, piID, reason, nowStr string) error {
	if _, err := conn.ExecContext(ctx, `
UPDATE pending_promo_grants
   SET status = 'voided', voided_reason = ?, updated_at_utc = ?
 WHERE payment_intent_id = ? AND status = 'pending'`, reason, nowStr, piID); err != nil {
		return fmt.Errorf("promo stripe payg: void grant: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `
UPDATE promo_redemptions
   SET status = 'voided', updated_at_utc = ?
 WHERE source_ref = ? AND source_ref <> '' AND rail = 'stripe_card' AND applies_to = 'payg_topup' AND status = 'reserved'`, nowStr, piID); err != nil {
		return fmt.Errorf("promo stripe payg: void redemption: %w", err)
	}
	return nil
}

func deferPendingStripePromoTx(ctx context.Context, conn *sql.Conn, piID string, now time.Time) error {
	nextCheck := now.UTC().Add(stripePaygRecheckBackoff).Format(promoTSFmt)
	nowStr := now.UTC().Format(promoTSFmt)
	if _, err := conn.ExecContext(ctx, `
UPDATE pending_promo_grants
   SET next_check_at_utc = ?, updated_at_utc = ?
 WHERE payment_intent_id = ? AND status = 'pending'`, nextCheck, nowStr, piID); err != nil {
		return fmt.Errorf("promo stripe payg: defer grant: %w", err)
	}
	return nil
}

func netClawedByPITx(ctx context.Context, conn *sql.Conn, piID string) (int64, error) {
	var netClawed int64
	if err := conn.QueryRowContext(ctx, `
SELECT MAX(
    COALESCE((SELECT SUM(clawed_back_promo_credits + charged_to_owed_credits) FROM promo_credit_clawbacks WHERE payment_intent_id = ?1), 0)
  - COALESCE((SELECT SUM(restored_promo_credits + restored_owed_credits) FROM promo_credit_clawback_reversals WHERE payment_intent_id = ?1), 0),
    0
)`, piID).Scan(&netClawed); err != nil {
		return 0, fmt.Errorf("promo stripe payg: net clawed: %w", err)
	}
	return netClawed, nil
}

func computeSnapshottedStripePaygBonusTx(
	ctx context.Context,
	conn *sql.Conn,
	promoCode, promoKind string,
	bonusBps, fixedBonus, maxBonus, minDeposit, netDeposit int64,
) (int64, bool, error) {
	if promoKind != "" {
		snap := PromoCode{
			Code:              promoCode,
			Kind:              promoKind,
			AppliesTo:         PromoAppliesToPaygTopUp,
			AllowedRails:      PromoRailStripeCard,
			BonusBps:          bonusBps,
			BonusCredits:      fixedBonus,
			MinDepositCredits: minDeposit,
			MaxBonusCredits:   maxBonus,
		}
		bonus, err := ComputePaygPromoBonus(snap, PromoRailStripeCard, netDeposit)
		if err != nil {
			return 0, false, nil
		}
		return bonus, true, nil
	}
	p, found, err := getPromoCodeTx(ctx, conn, promoCode)
	if err != nil {
		return 0, false, err
	}
	if !found {
		return 0, false, nil
	}
	bonus, err := ComputePaygPromoBonus(p, PromoRailStripeCard, netDeposit)
	if err != nil {
		return 0, false, nil
	}
	return bonus, true, nil
}

// bookStripePaygPromoTx idempotently books (or backfills card_fingerprint and
// checkout_session_id on) a Spend-to-Unlock pending_promo_grants row inside
// CreditStripeDeposit's transaction. Ineligible promos are silently skipped so
// cash deposits always succeed.
func bookStripePaygPromoTx(
	ctx context.Context,
	conn *sql.Conn,
	accountID, piID, checkoutSessionID, rawPromoCode, cardFP string,
	depositCredits int64,
	priorPurchase bool,
	baselinePaidSpend int64,
	now time.Time,
) error {
	normCode := NormalizePromoCode(rawPromoCode)
	if normCode == "" || !PromoCodePattern.MatchString(normCode) || piID == "" || depositCredits <= 0 {
		return nil
	}
	cardFP = strings.TrimSpace(cardFP)
	if cardFP != "" && !cardFingerprintPattern.MatchString(cardFP) {
		cardFP = ""
	}
	nowStr := now.UTC().Format(promoTSFmt)

	// 1. Existing row: backfill checkout_session_id and/or card_fingerprint from
	// whichever webhook arrived second, and enforce card anti-farming / self-redeem.
	var existingCode, existingStatus, existingFP, existingCreatedAt string
	err := conn.QueryRowContext(ctx, `
SELECT promo_code, status, card_fingerprint, created_at_utc FROM pending_promo_grants WHERE payment_intent_id = ?`, piID).
		Scan(&existingCode, &existingStatus, &existingFP, &existingCreatedAt)
	if err == nil {
		if checkoutSessionID != "" {
			if _, err := conn.ExecContext(ctx, `
UPDATE promo_redemptions
   SET checkout_session_id = ?, updated_at_utc = ?
 WHERE source_ref = ? AND source_ref <> '' AND rail = 'stripe_card' AND applies_to = 'payg_topup' AND checkout_session_id = ''`,
				checkoutSessionID, nowStr, piID); err != nil {
				return fmt.Errorf("promo stripe payg: backfill session id: %w", err)
			}
		}
		if existingStatus != "pending" || cardFP == "" || existingFP != "" {
			return nil
		}
		if _, err := conn.ExecContext(ctx, `UPDATE pending_promo_grants SET card_fingerprint = ?, updated_at_utc = ? WHERE payment_intent_id = ? AND status = 'pending'`, cardFP, nowStr, piID); err != nil {
			return fmt.Errorf("promo stripe payg: backfill grant fp: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `UPDATE promo_redemptions SET card_fingerprint = ?, updated_at_utc = ? WHERE source_ref = ? AND source_ref <> '' AND rail = 'stripe_card' AND applies_to = 'payg_topup'`, cardFP, nowStr, piID); err != nil {
			return fmt.Errorf("promo stripe payg: backfill redemption fp: %w", err)
		}
		p, found, err := getPromoCodeTx(ctx, conn, existingCode)
		if err != nil {
			return err
		}
		if !found {
			return voidPendingStripePromoTx(ctx, conn, piID, "promo_missing", nowStr)
		}
		if err := checkPromoPartnerSelfRedeemTx(ctx, conn, p, accountID, cardFP); err != nil {
			if errors.Is(err, ErrPromoSelfRedeem) {
				return voidPendingStripePromoTx(ctx, conn, piID, "partner_self_redeem", nowStr)
			}
			return err
		}
		exceeded, err := cardFingerprintExceedsPromoCapTx(ctx, conn, p, cardFP, piID, existingCreatedAt)
		if err != nil {
			return err
		}
		if exceeded {
			return voidPendingStripePromoTx(ctx, conn, piID, "card_fingerprint_limit", nowStr)
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("promo stripe payg: lookup existing grant: %w", err)
	}

	// 2. If this webhook arrives after a refund or dispute on an already-credited PI,
	// never book a new pending grant.
	var refunded int64
	if err := conn.QueryRowContext(ctx, `SELECT refunded_credits FROM prepaid_stripe_payments WHERE payment_intent_id = ?`, piID).Scan(&refunded); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("promo stripe payg: lookup refunded: %w", err)
	}
	if refunded > 0 {
		return nil
	}
	var disputed int
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM prepaid_stripe_disputes WHERE payment_intent_id = ? AND status IN ('open','lost'))`, piID).Scan(&disputed); err != nil {
		return fmt.Errorf("promo stripe payg: lookup dispute: %w", err)
	}
	if disputed != 0 {
		return nil
	}

	// 3. Re-validate full eligibility before booking.
	p, found, err := getPromoCodeTx(ctx, conn, normCode)
	if err != nil {
		return err
	}
	if !found || promoWindowErr(p, now) != nil {
		return nil
	}
	if p.AppliesTo != PromoAppliesToPaygTopUp || !promoRailAllowed(p.AllowedRails, PromoRailStripeCard) {
		return nil
	}
	bonus, err := ComputePaygPromoBonus(p, PromoRailStripeCard, depositCredits)
	if err != nil || bonus <= 0 {
		return nil
	}
	if p.FirstPurchaseOnly && priorPurchase {
		return nil
	}
	if err := checkPromoPartnerSelfRedeemTx(ctx, conn, p, accountID, cardFP); err != nil {
		if errors.Is(err, ErrPromoSelfRedeem) {
			return nil
		}
		return err
	}
	if cardFP != "" {
		exceeded, err := cardFingerprintExceedsPromoCapTx(ctx, conn, p, cardFP, piID, "")
		if err != nil {
			return err
		}
		if exceeded {
			return nil
		}
	}
	totalUsed, acctUsed, err := countPromoUsageTx(ctx, conn, p.Code, accountID, now, true)
	if err != nil {
		return err
	}
	if acctUsed >= p.MaxRedemptionsPerAccount || (p.MaxRedemptionsTotal != nil && totalUsed >= *p.MaxRedemptionsTotal) {
		return nil
	}

	if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractStripePaygPromos); err != nil {
		return fmt.Errorf("promo stripe payg: compat floor: %w", err)
	}
	firstInt := 0
	if !priorPurchase {
		firstInt = 1
	}
	unlockAfter := now.UTC().Add(DefaultStripePaygPromoHoldWindow).Format(promoTSFmt)
	if _, err := conn.ExecContext(ctx, `
INSERT INTO pending_promo_grants (
    payment_intent_id, account_id, promo_code, deposit_credits, bonus_credits,
    min_deposit_credits, required_paid_spend_credits, baseline_paid_spend_credits,
    promo_kind, promo_bonus_bps, promo_bonus_credits, promo_max_bonus_credits,
    is_first_purchase, card_fingerprint, unlock_after_utc, next_check_at_utc,
    status, created_at_utc, updated_at_utc
) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?, 'pending', ?,?)`,
		piID, accountID, p.Code, depositCredits, bonus,
		p.MinDepositCredits, depositCredits, max(baselinePaidSpend, 0),
		p.Kind, p.BonusBps, p.BonusCredits, p.MaxBonusCredits,
		firstInt, cardFP, unlockAfter, unlockAfter, nowStr, nowStr); err != nil {
		return fmt.Errorf("promo stripe payg: insert pending grant: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `
INSERT INTO promo_redemptions (
    promo_code, account_id, rail, applies_to, status,
    checkout_session_id, source_ref, card_fingerprint, bonus_credits,
    expires_at_utc, created_at_utc, updated_at_utc
) VALUES (?, ?, 'stripe_card', 'payg_topup', 'reserved', ?, ?, ?, ?, ?, ?, ?)`,
		p.Code, accountID, checkoutSessionID, piID, cardFP, bonus,
		stripePaygReservationSentinel, nowStr, nowStr); err != nil {
		return fmt.Errorf("promo stripe payg: insert reserved redemption: %w", err)
	}
	return nil
}

// UnlockPendingStripePromoGrants promotes due pending Stripe PAYG promo grants
// whose unallocated metered paid spend meets required_paid_spend_credits, whose
// 24h hold has elapsed, and which remain free of refunds, disputes, and
// card-farming violations. Deferred rows rotate behind next_check_at_utc so they
// never starve newer eligible grants; single-row errors do not abort the batch.
func (s *Store) UnlockPendingStripePromoGrants(ctx context.Context, limit int, now time.Time) (int, error) {
	if limit <= 0 {
		limit = 50
	}
	now = utcNow(now)
	nowStr := now.Format(promoTSFmt)

	rows, err := s.db.QueryContext(ctx, `
SELECT payment_intent_id FROM pending_promo_grants
 WHERE status = 'pending' AND next_check_at_utc <= ?1
 ORDER BY next_check_at_utc ASC, unlock_after_utc ASC, payment_intent_id ASC
 LIMIT ?2`, nowStr, limit)
	if err != nil {
		return 0, fmt.Errorf("promo stripe payg: list due grants: %w", err)
	}
	var piIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		piIDs = append(piIDs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	unlocked := 0
	var firstErr error
	for _, piID := range piIDs {
		didUnlock, err := s.tryUnlockOneStripePromoGrant(ctx, piID, now)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			// Best-effort backoff so a poison row cannot stall the head of the queue.
			nextCheck := now.UTC().Add(stripePaygRecheckBackoff).Format(promoTSFmt)
			_, _ = s.db.ExecContext(ctx, `
UPDATE pending_promo_grants SET next_check_at_utc = ?, updated_at_utc = ?
 WHERE payment_intent_id = ? AND status = 'pending'`, nextCheck, nowStr, piID)
			continue
		}
		if didUnlock {
			unlocked++
		}
	}
	return unlocked, firstErr
}

func (s *Store) tryUnlockOneStripePromoGrant(ctx context.Context, piID string, now time.Time) (bool, error) {
	nowStr := now.UTC().Format(promoTSFmt)
	var unlocked bool
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var (
			accountID, promoCode, cardFP, unlockAfterStr, status, createdAt string
			depositCredits, bonusCredits, requiredSpend, baselineSpend      int64
			isFirstInt                                                      int
		)
		err := conn.QueryRowContext(ctx, `
SELECT account_id, promo_code, deposit_credits, bonus_credits,
       required_paid_spend_credits, baseline_paid_spend_credits,
       is_first_purchase, card_fingerprint, unlock_after_utc, status, created_at_utc
  FROM pending_promo_grants
 WHERE payment_intent_id = ?`, piID).Scan(
			&accountID, &promoCode, &depositCredits, &bonusCredits,
			&requiredSpend, &baselineSpend,
			&isFirstInt, &cardFP, &unlockAfterStr, &status, &createdAt,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("promo stripe payg: load due grant: %w", err)
		}
		if status != "pending" {
			return nil
		}
		unlockAfter, parseErr := time.Parse(time.RFC3339, unlockAfterStr)
		if parseErr != nil {
			return deferPendingStripePromoTx(ctx, conn, piID, now)
		}
		if now.Before(unlockAfter) {
			if _, err := conn.ExecContext(ctx, `
UPDATE pending_promo_grants
   SET next_check_at_utc = unlock_after_utc, updated_at_utc = ?
 WHERE payment_intent_id = ? AND status = 'pending' AND next_check_at_utc < unlock_after_utc`,
				nowStr, piID); err != nil {
				return fmt.Errorf("promo stripe payg: align next_check_at_utc: %w", err)
			}
			return nil
		}

		// Refund or dispute voids the pending grant immediately.
		var refunded int64
		if err := conn.QueryRowContext(ctx, `SELECT refunded_credits FROM prepaid_stripe_payments WHERE payment_intent_id = ?`, piID).Scan(&refunded); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return voidPendingStripePromoTx(ctx, conn, piID, "payment_missing", nowStr)
			}
			return fmt.Errorf("promo stripe payg: check refunded: %w", err)
		}
		if refunded > 0 {
			return voidPendingStripePromoTx(ctx, conn, piID, "stripe_refund", nowStr)
		}
		var disputeID string
		dispErr := conn.QueryRowContext(ctx, `
SELECT dispute_id FROM prepaid_stripe_disputes
 WHERE payment_intent_id = ? AND status IN ('open','lost')
 ORDER BY created_at_utc ASC LIMIT 1`, piID).Scan(&disputeID)
		if dispErr == nil {
			return voidPendingStripePromoTx(ctx, conn, piID, "stripe_dispute:"+disputeID, nowStr)
		}
		if !errors.Is(dispErr, sql.ErrNoRows) {
			return fmt.Errorf("promo stripe payg: check disputes: %w", dispErr)
		}

		bal, err := prepaidBalance(ctx, conn, accountID)
		if err != nil {
			return err
		}
		if bal.StripeBlocked() {
			return deferPendingStripePromoTx(ctx, conn, piID, now)
		}
		// Metered paid spend only (excludes promo and Unlimited Plan fees),
		// subtracting spend already allocated to other granted deposits above baselineSpend.
		paidSpend, err := stripePromoPaidSpendCreditsTx(ctx, conn, accountID)
		if err != nil {
			return err
		}
		overlappingSpend, err := allocatedSpendOverlapTx(ctx, conn, accountID, baselineSpend)
		if err != nil {
			return err
		}
		if paidSpend-baselineSpend-overlappingSpend < requiredSpend {
			return deferPendingStripePromoTx(ctx, conn, piID, now)
		}

		// Require verified card fingerprint before unlocking Stripe PAYG promos.
		if cardFP == "" {
			return voidPendingStripePromoTx(ctx, conn, piID, "missing_card_fingerprint", nowStr)
		}
		p, found, err := getPromoCodeTx(ctx, conn, promoCode)
		if err != nil {
			return err
		}
		if !found || !p.Active || p.AppliesTo != PromoAppliesToPaygTopUp || !promoRailAllowed(p.AllowedRails, PromoRailStripeCard) {
			return voidPendingStripePromoTx(ctx, conn, piID, "promo_inactive", nowStr)
		}
		if err := checkPromoPartnerSelfRedeemTx(ctx, conn, p, accountID, cardFP); err != nil {
			if errors.Is(err, ErrPromoSelfRedeem) {
				return voidPendingStripePromoTx(ctx, conn, piID, "partner_self_redeem", nowStr)
			}
			return err
		}
		exceeded, err := cardFingerprintExceedsPromoCapTx(ctx, conn, p, cardFP, piID, createdAt)
		if err != nil {
			return err
		}
		if exceeded {
			return voidPendingStripePromoTx(ctx, conn, piID, "card_fingerprint_limit", nowStr)
		}

		grantAmount := bonusCredits
		var supersededRefCredits int64
		if isFirstInt == 1 {
			if err := conn.QueryRowContext(ctx, `
SELECT COALESCE(SUM(amount_credits), 0)
  FROM promo_credit_events
 WHERE account_id = ? AND source = 'referral_first_deposit'`, accountID).Scan(&supersededRefCredits); err != nil {
				return fmt.Errorf("promo stripe payg: check ref bonus: %w", err)
			}
			if supersededRefCredits > 0 {
				grantAmount = bonusCredits - supersededRefCredits
				if grantAmount <= 0 {
					if _, err := conn.ExecContext(ctx, `
UPDATE pending_promo_grants
   SET status = 'voided', voided_reason = 'superseded_by_referral', updated_at_utc = ?
 WHERE payment_intent_id = ? AND status = 'pending'`, nowStr, piID); err != nil {
						return fmt.Errorf("promo stripe payg: supersede grant: %w", err)
					}
					if _, err := conn.ExecContext(ctx, `
UPDATE promo_redemptions
   SET status = 'superseded_by_referral', updated_at_utc = ?
 WHERE source_ref = ? AND source_ref <> '' AND rail = 'stripe_card' AND applies_to = 'payg_topup' AND status = 'reserved'`, nowStr, piID); err != nil {
						return fmt.Errorf("promo stripe payg: supersede redemption: %w", err)
					}
					return nil
				}
			}
		}

		meta := map[string]any{
			"promo_code":        p.Code,
			"rail":              PromoRailStripeCard,
			"payment_intent_id": piID,
			"deposit_credits":   depositCredits,
		}
		if supersededRefCredits > 0 {
			meta["superseded_referral_credits"] = supersededRefCredits
		}
		metaBytes, _ := json.Marshal(meta)
		idemKey := "promo_stripe_payg:" + piID
		added, err := grantPromoCreditsTx(ctx, conn, accountID, promoCreditSourcePromoCode, grantAmount, idemKey, string(metaBytes), now)
		if err != nil {
			return err
		}
		if added {
			if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractStripePaygPromos); err != nil {
				return fmt.Errorf("promo stripe payg: compat floor: %w", err)
			}
		}
		if _, err := conn.ExecContext(ctx, `
UPDATE pending_promo_grants
   SET status = 'granted', bonus_credits = ?, superseded_referral_credits = ?, granted_at_utc = ?, updated_at_utc = ?
 WHERE payment_intent_id = ? AND status = 'pending'`, grantAmount, max(supersededRefCredits, 0), nowStr, nowStr, piID); err != nil {
			return fmt.Errorf("promo stripe payg: mark granted: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `
UPDATE promo_redemptions
   SET status = 'redeemed', bonus_credits = ?, updated_at_utc = ?
 WHERE source_ref = ? AND source_ref <> '' AND rail = 'stripe_card' AND applies_to = 'payg_topup'`, grantAmount, nowStr, piID); err != nil {
			return fmt.Errorf("promo stripe payg: mark redeemed: %w", err)
		}
		// D5 non-stacking across rails: mark affiliate first-deposit bonus consumed
		// so a later crypto deposit cannot stack a referral bonus onto this promo.
		if isFirstInt == 1 {
			if _, err := conn.ExecContext(ctx, `
UPDATE affiliate_attributions
   SET first_deposit_bonus_granted = 1
 WHERE referred_account_id = ? AND first_deposit_bonus_granted = 0`, accountID); err != nil {
				return fmt.Errorf("promo stripe payg: mark ref bonus consumed: %w", err)
			}
		}
		if isFirstInt == 1 && strings.TrimSpace(p.PartnerCode) != "" {
			if err := maybeAttributeVanityPartnerStripePaygTx(ctx, conn, p.PartnerCode, accountID, cardFP, now); err != nil {
				return err
			}
		}
		unlocked = true
		return nil
	})
	return unlocked, err
}

func maybeAttributeVanityPartnerStripePaygTx(ctx context.Context, conn *sql.Conn, partnerCode, buyerAcct, cardFP string, now time.Time) error {
	code := strings.ToLower(strings.TrimSpace(partnerCode))
	partnerAcct, enabled, found, err := lookupPartnerAccountTx(ctx, conn, code)
	if err != nil || !found || !enabled {
		return err
	}
	hasAff, err := hasRow(ctx, conn, "vanity affiliate attr", `SELECT EXISTS(SELECT 1 FROM affiliate_attributions WHERE referred_account_id = ?)`, buyerAcct)
	if err != nil || hasAff {
		return err
	}
	hasPart, err := hasRow(ctx, conn, "vanity partner attr", `SELECT EXISTS(SELECT 1 FROM partner_attributions WHERE account_id = ?)`, buyerAcct)
	if err != nil || hasPart {
		return err
	}
	hasSubRef, err := hasRow(ctx, conn, "vanity sub referral", `SELECT EXISTS(SELECT 1 FROM unlimited_subscriptions WHERE account_id = ? AND referral_code <> '')`, buyerAcct)
	if err != nil || hasSubRef {
		return err
	}
	if reason, err := checkSelfReferralTx(ctx, conn, partnerAcct, buyerAcct); err != nil || reason != "" {
		return err
	}
	if cardFP != "" {
		partnerCards, err := accountCardFingerprintsTx(ctx, conn, partnerAcct)
		if err != nil {
			return err
		}
		if partnerCards[cardFP] {
			return nil
		}
	}
	var shareBps, termDays int64
	if err := conn.QueryRowContext(ctx, `SELECT unlimited_share_bps, attribution_term_days FROM partners WHERE code = ?`, code).Scan(&shareBps, &termDays); err != nil {
		return fmt.Errorf("promo stripe payg: partner terms: %w", err)
	}
	attrAt := now.UTC().Format(promoTSFmt)
	expAt := now.UTC().AddDate(0, 0, int(termDays)).Format(promoTSFmt)
	if _, err := conn.ExecContext(ctx, `INSERT OR IGNORE INTO partner_attributions (account_id, partner_code, source, share_bps, attributed_at_utc, expires_at_utc, blocked_reason, created_at_utc) VALUES (?,?, 'checkout', ?,?,?, '', ?)`,
		buyerAcct, code, shareBps, attrAt, expAt, attrAt); err != nil {
		return fmt.Errorf("promo stripe payg: insert partner attribution: %w", err)
	}
	return nil
}

func clawbackGrantedPromoTx(ctx context.Context, conn *sql.Conn, accountID, piID, promoCode, sourceEventRef string, delta int64, reason string, now time.Time) (int64, int64, error) {
	if delta <= 0 {
		return 0, 0, nil
	}
	var exists int
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM promo_credit_clawbacks WHERE source_event_ref = ?)`, sourceEventRef).Scan(&exists); err != nil {
		return 0, 0, fmt.Errorf("promo clawback: dedupe check: %w", err)
	}
	if exists != 0 {
		return 0, 0, nil
	}
	pBal, err := promoBalance(ctx, conn, accountID)
	if err != nil {
		return 0, 0, err
	}
	deductPromo := min(delta, pBal.Available())
	owedDelta := delta - deductPromo
	stamp := now.UTC().Format(time.RFC3339Nano)

	if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractStripePaygPromos); err != nil {
		return 0, 0, fmt.Errorf("promo clawback: compat floor: %w", err)
	}
	if deductPromo > 0 {
		res, err := conn.ExecContext(ctx, `
UPDATE promo_credit_balances SET granted_credits = granted_credits - ? WHERE account_id = ? AND granted_credits - spent_credits >= ?`,
			deductPromo, accountID, deductPromo)
		if err != nil {
			return 0, 0, fmt.Errorf("promo clawback: deduct promo balance: %w", err)
		}
		if n, rErr := res.RowsAffected(); rErr != nil || n != 1 {
			return 0, 0, fmt.Errorf("promo clawback: deduct promo balance rows=%d err=%w", n, rErr)
		}
	}
	if _, err := conn.ExecContext(ctx, `
INSERT INTO promo_credit_clawbacks (
    account_id, source_event_ref, payment_intent_id, promo_code,
    clawed_back_promo_credits, charged_to_owed_credits, reason, created_at_utc
) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		accountID, sourceEventRef, piID, promoCode, deductPromo, owedDelta, reason, stamp); err != nil {
		return 0, 0, fmt.Errorf("promo clawback: insert row: %w", err)
	}
	if owedDelta > 0 {
		if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_customers
   SET clawback_owed_credits = clawback_owed_credits + ?, updated_at_utc = ?
 WHERE account_id = ?`, owedDelta, stamp, accountID); err != nil {
			return 0, 0, fmt.Errorf("promo clawback: record owed: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_auto_recharge
   SET enabled = 0, last_error_code = 'promo_clawback', updated_at_utc = ?
 WHERE account_id = ?`, stamp, accountID); err != nil {
			return 0, 0, fmt.Errorf("promo clawback: disable auto-recharge: %w", err)
		}
	}
	return deductPromo, owedDelta, nil
}

func reconcileStripePromoOnRefundTx(ctx context.Context, conn *sql.Conn, eventID, piID, accountID string, credited, cumulativeRefunded int64, now time.Time) error {
	if cumulativeRefunded <= 0 {
		return nil
	}
	var promoCode, status, promoKind string
	var bonusCredits, supersededRefCredits, minDeposit, promoBps, promoFixed, promoMax int64
	err := conn.QueryRowContext(ctx, `
SELECT promo_code, status, bonus_credits, superseded_referral_credits, min_deposit_credits,
       promo_kind, promo_bonus_bps, promo_bonus_credits, promo_max_bonus_credits
  FROM pending_promo_grants
 WHERE payment_intent_id = ?`, piID).Scan(&promoCode, &status, &bonusCredits, &supersededRefCredits, &minDeposit, &promoKind, &promoBps, &promoFixed, &promoMax)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("promo refund: lookup grant: %w", err)
	}
	nowStr := now.UTC().Format(promoTSFmt)
	if status == "pending" {
		return voidPendingStripePromoTx(ctx, conn, piID, "stripe_refund", nowStr)
	}
	if status != "granted" {
		return nil
	}
	netDeposit := max(credited-cumulativeRefunded, 0)
	alreadyClawed, err := netClawedByPITx(ctx, conn, piID)
	if err != nil {
		return err
	}
	targetTotal := bonusCredits
	if netDeposit > 0 && netDeposit >= minDeposit {
		newBonus, ok, bErr := computeSnapshottedStripePaygBonusTx(ctx, conn, promoCode, promoKind, promoBps, promoFixed, promoMax, minDeposit, netDeposit)
		if bErr != nil {
			return bErr
		}
		if ok {
			nettedNewBonus := max(newBonus-supersededRefCredits, 0)
			targetTotal = max(bonusCredits-nettedNewBonus, 0)
		}
	}
	delta := max(targetTotal-alreadyClawed, 0)
	if delta > 0 {
		if _, _, err := clawbackGrantedPromoTx(ctx, conn, accountID, piID, promoCode, "refund:"+eventID+":"+piID, delta, "stripe_refund", now); err != nil {
			return err
		}
	}
	if alreadyClawed+delta >= bonusCredits {
		if _, err := conn.ExecContext(ctx, `UPDATE pending_promo_grants SET status = 'clawed_back', updated_at_utc = ? WHERE payment_intent_id = ?`, nowStr, piID); err != nil {
			return fmt.Errorf("promo refund: mark clawed_back: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `UPDATE promo_redemptions SET status = 'clawed_back', updated_at_utc = ? WHERE source_ref = ? AND source_ref <> '' AND rail = 'stripe_card' AND applies_to = 'payg_topup'`, nowStr, piID); err != nil {
			return fmt.Errorf("promo refund: mark redemption clawed_back: %w", err)
		}
	}
	return nil
}

func reconcileStripePromoOnDisputeTx(ctx context.Context, conn *sql.Conn, disputeID, piID, accountID string, now time.Time) error {
	var promoCode, status string
	var bonusCredits int64
	err := conn.QueryRowContext(ctx, `
SELECT promo_code, status, bonus_credits
  FROM pending_promo_grants
 WHERE payment_intent_id = ?`, piID).Scan(&promoCode, &status, &bonusCredits)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("promo dispute: lookup grant: %w", err)
	}
	nowStr := now.UTC().Format(promoTSFmt)
	if status == "pending" {
		return voidPendingStripePromoTx(ctx, conn, piID, "stripe_dispute:"+disputeID, nowStr)
	}
	if status != "granted" {
		return nil
	}
	alreadyClawed, err := netClawedByPITx(ctx, conn, piID)
	if err != nil {
		return err
	}
	delta := max(bonusCredits-alreadyClawed, 0)
	if delta > 0 {
		if _, _, err := clawbackGrantedPromoTx(ctx, conn, accountID, piID, promoCode, "dispute:"+disputeID, delta, "stripe_dispute", now); err != nil {
			return err
		}
	}
	if _, err := conn.ExecContext(ctx, `UPDATE pending_promo_grants SET status = 'clawed_back', updated_at_utc = ? WHERE payment_intent_id = ?`, nowStr, piID); err != nil {
		return fmt.Errorf("promo dispute: mark clawed_back: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `UPDATE promo_redemptions SET status = 'clawed_back', updated_at_utc = ? WHERE source_ref = ? AND source_ref <> '' AND rail = 'stripe_card' AND applies_to = 'payg_topup'`, nowStr, piID); err != nil {
		return fmt.Errorf("promo dispute: mark redemption clawed_back: %w", err)
	}
	return nil
}

func restoreStripePromoOnDisputeWonTx(ctx context.Context, conn *sql.Conn, disputeID, piID, accountID string, credited, refunded int64, now time.Time) error {
	var otherDisputes int
	if err := conn.QueryRowContext(ctx, `
SELECT COUNT(*) FROM prepaid_stripe_disputes
 WHERE payment_intent_id = ? AND status IN ('open','lost')`, piID).Scan(&otherDisputes); err != nil {
		return fmt.Errorf("promo dispute won: check other disputes: %w", err)
	}
	if otherDisputes > 0 {
		return nil
	}
	var promoCode, status, voidedReason, promoKind string
	var bonusCredits, supersededRefCredits, minDeposit, promoBps, promoFixed, promoMax int64
	err := conn.QueryRowContext(ctx, `
SELECT promo_code, status, voided_reason, bonus_credits, superseded_referral_credits, min_deposit_credits,
       promo_kind, promo_bonus_bps, promo_bonus_credits, promo_max_bonus_credits
  FROM pending_promo_grants
 WHERE payment_intent_id = ?`, piID).Scan(&promoCode, &status, &voidedReason, &bonusCredits, &supersededRefCredits, &minDeposit, &promoKind, &promoBps, &promoFixed, &promoMax)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("promo dispute won: lookup grant: %w", err)
	}
	netDeposit := max(credited-refunded, 0)
	if netDeposit < minDeposit || netDeposit == 0 {
		return nil
	}
	nowStr := now.UTC().Format(promoTSFmt)
	stamp := now.UTC().Format(time.RFC3339Nano)
	switch {
	case status == "voided" && strings.HasPrefix(voidedReason, "stripe_dispute:"):
		if refunded > 0 {
			return nil
		}
		if _, err := conn.ExecContext(ctx, `UPDATE pending_promo_grants SET status = 'pending', voided_reason = '', next_check_at_utc = unlock_after_utc, updated_at_utc = ? WHERE payment_intent_id = ?`, nowStr, piID); err != nil {
			return fmt.Errorf("promo dispute won: restore pending: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `UPDATE promo_redemptions SET status = 'reserved', updated_at_utc = ? WHERE source_ref = ? AND source_ref <> '' AND rail = 'stripe_card' AND applies_to = 'payg_topup'`, nowStr, piID); err != nil {
			return fmt.Errorf("promo dispute won: restore reserved redemption: %w", err)
		}
	case status == "clawed_back":
		entitledBonus, ok, bErr := computeSnapshottedStripePaygBonusTx(ctx, conn, promoCode, promoKind, promoBps, promoFixed, promoMax, minDeposit, netDeposit)
		if bErr != nil {
			return bErr
		}
		entitledBonus = max(entitledBonus-supersededRefCredits, 0)
		if !ok || entitledBonus <= 0 {
			return nil
		}
		targetClawedAfterWin := max(bonusCredits-entitledBonus, 0)
		netClawed, err := netClawedByPITx(ctx, conn, piID)
		if err != nil {
			return err
		}
		maxRestore := max(netClawed-targetClawedAfterWin, 0)
		if maxRestore == 0 {
			return nil
		}

		// Load all un-reversed stripe_dispute clawbacks for this PI (handles multiple disputes won in any order).
		type cbRow struct {
			id      int64
			remProm int64
			remOwed int64
		}
		rows, err := conn.QueryContext(ctx, `
SELECT c.id,
       MAX(c.clawed_back_promo_credits - COALESCE(SUM(r.restored_promo_credits), 0), 0),
       MAX(c.charged_to_owed_credits - COALESCE(SUM(r.restored_owed_credits), 0), 0)
  FROM promo_credit_clawbacks c
  LEFT JOIN promo_credit_clawback_reversals r ON r.clawback_id = c.id
 WHERE c.payment_intent_id = ?
   AND c.reason = 'stripe_dispute'
   AND NOT EXISTS (
       SELECT 1 FROM promo_dispute_clawback_settlements s
        WHERE s.clawback_id = c.id
   )
 GROUP BY c.id
HAVING MAX(c.clawed_back_promo_credits - COALESCE(SUM(r.restored_promo_credits), 0), 0) > 0
    OR MAX(c.charged_to_owed_credits - COALESCE(SUM(r.restored_owed_credits), 0), 0) > 0
 ORDER BY c.id DESC`, piID)
		if err != nil {
			return fmt.Errorf("promo dispute won: list dispute clawbacks: %w", err)
		}
		var cbs []cbRow
		for rows.Next() {
			var r cbRow
			if err := rows.Scan(&r.id, &r.remProm, &r.remOwed); err != nil {
				rows.Close()
				return fmt.Errorf("promo dispute won: scan clawback: %w", err)
			}
			cbs = append(cbs, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(cbs) == 0 {
			return nil
		}

		revRef := "dispute_won:" + disputeID
		var totalRestorePromo, totalRestoreOwed int64
		remaining := maxRestore
		for _, cb := range cbs {
			if remaining <= 0 {
				break
			}
			rp := min(cb.remProm, remaining)
			remaining -= rp
			ro := min(cb.remOwed, remaining)
			remaining -= ro
			if rp == 0 && ro == 0 {
				continue
			}
			res, err := conn.ExecContext(ctx, `
INSERT OR IGNORE INTO promo_credit_clawback_reversals (
    clawback_id, account_id, payment_intent_id, promo_code,
    source_event_ref, restored_promo_credits, restored_owed_credits, created_at_utc
) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				cb.id, accountID, piID, promoCode, revRef, rp, ro, stamp)
			if err != nil {
				return fmt.Errorf("promo dispute won: insert reversal: %w", err)
			}
			n, rErr := res.RowsAffected()
			if rErr != nil {
				return fmt.Errorf("promo dispute won: reversal rows affected: %w", rErr)
			}
			if n == 1 {
				totalRestorePromo += rp
				totalRestoreOwed += ro
			}
		}
		if totalRestorePromo+totalRestoreOwed == 0 {
			return nil
		}
		if totalRestorePromo > 0 {
			metaBytes, _ := json.Marshal(map[string]any{
				"promo_code":        promoCode,
				"payment_intent_id": piID,
				"dispute_id":        disputeID,
				"restored":          true,
			})
			if _, err := grantPromoCreditsTx(ctx, conn, accountID, promoCreditSourcePromoCode, totalRestorePromo, "promo_dispute_won:"+disputeID, string(metaBytes), now); err != nil {
				return err
			}
		}
		if totalRestoreOwed > 0 {
			if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_customers
   SET clawback_owed_credits = MAX(clawback_owed_credits - ?, 0), updated_at_utc = ?
 WHERE account_id = ?`, totalRestoreOwed, nowStr, accountID); err != nil {
				return fmt.Errorf("promo dispute won: restore owed: %w", err)
			}
		}
		if _, err := conn.ExecContext(ctx, `UPDATE pending_promo_grants SET status = 'granted', updated_at_utc = ? WHERE payment_intent_id = ?`, nowStr, piID); err != nil {
			return fmt.Errorf("promo dispute won: mark granted: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `UPDATE promo_redemptions SET status = 'redeemed', updated_at_utc = ? WHERE source_ref = ? AND source_ref <> '' AND rail = 'stripe_card' AND applies_to = 'payg_topup'`, nowStr, piID); err != nil {
			return fmt.Errorf("promo dispute won: mark redeemed: %w", err)
		}
	}
	return nil
}

// markStripeDisputePromoClawbacksSettledTx appends settlement markers for
// stripe_dispute promo clawbacks on paymentIntentID once they are permanently
// adjudicated (either a dispute was lost, or a won/warning_closed dispute left
// no open disputes on the PI). Because promo_credit_clawbacks is append-only,
// this prevents future disputes on the same PI from re-treating settled promo
// debt as tentative or re-reversing it.
func markStripeDisputePromoClawbacksSettledTx(ctx context.Context, conn *sql.Conn, paymentIntentID, disputeID, stamp string, requireNoOpen bool) error {
	query := `
INSERT OR IGNORE INTO promo_dispute_clawback_settlements (
    clawback_id, payment_intent_id, settled_by_dispute_id, settled_at_utc
)
SELECT c.id, c.payment_intent_id, ?, ?
  FROM promo_credit_clawbacks c
 WHERE c.payment_intent_id = ?
   AND c.reason = 'stripe_dispute'`
	if requireNoOpen {
		query += `
   AND NOT EXISTS (
       SELECT 1 FROM prepaid_stripe_disputes d
        WHERE d.payment_intent_id = c.payment_intent_id
          AND d.status = 'open'
   )`
	}
	if _, err := conn.ExecContext(ctx, query, disputeID, stamp, paymentIntentID); err != nil {
		return fmt.Errorf("promo dispute: mark clawbacks settled: %w", err)
	}
	return nil
}
