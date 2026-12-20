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
    min_deposit_credits INTEGER NOT NULL DEFAULT 0 CHECK(min_deposit_credits >= 0),
    required_paid_spend_credits INTEGER NOT NULL CHECK(required_paid_spend_credits > 0),
    baseline_paid_spend_credits INTEGER NOT NULL DEFAULT 0 CHECK(baseline_paid_spend_credits >= 0),
    is_first_purchase INTEGER NOT NULL DEFAULT 0 CHECK(is_first_purchase IN (0,1)),
    card_fingerprint TEXT NOT NULL DEFAULT '',
    unlock_after_utc TEXT NOT NULL,
    status TEXT NOT NULL CHECK(status IN ('pending','granted','voided','clawed_back')),
    granted_at_utc TEXT NOT NULL DEFAULT '',
    voided_reason TEXT NOT NULL DEFAULT '',
    created_at_utc TEXT NOT NULL,
    updated_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_pending_promo_grants_due ON pending_promo_grants(status, unlock_after_utc) WHERE status = 'pending';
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
CREATE TRIGGER IF NOT EXISTS promo_credit_clawbacks_no_update
BEFORE UPDATE ON promo_credit_clawbacks BEGIN SELECT RAISE(ABORT, 'promo_credit_clawbacks is append-only'); END;
CREATE TRIGGER IF NOT EXISTS promo_credit_clawbacks_no_delete
BEFORE DELETE ON promo_credit_clawbacks BEGIN SELECT RAISE(ABORT, 'promo_credit_clawbacks is append-only'); END;
`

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

func cardFingerprintExceedsPromoCapTx(ctx context.Context, conn *sql.Conn, p PromoCode, cardFP, excludePI string) (bool, error) {
	if cardFP == "" {
		return false, nil
	}
	var used int64
	if err := conn.QueryRowContext(ctx, `
SELECT COUNT(*) FROM promo_redemptions
 WHERE promo_code = ? AND card_fingerprint = ? AND source_ref <> ?
   AND status IN ('reserved','redeemed','voided','clawed_back')`,
		p.Code, cardFP, excludePI).Scan(&used); err != nil {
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
 WHERE source_ref = ? AND rail = 'stripe_card' AND applies_to = 'payg_topup' AND status = 'reserved'`, nowStr, piID); err != nil {
		return fmt.Errorf("promo stripe payg: void redemption: %w", err)
	}
	return nil
}

// bookStripePaygPromoTx idempotently books (or backfills card_fingerprint on) a
// Spend-to-Unlock pending_promo_grants row inside CreditStripeDeposit's transaction.
// Ineligible promos are silently skipped so cash deposits always succeed.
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

	// 1. Existing row: backfill card_fingerprint from payment_intent.succeeded
	// (whichever webhook arrived second) and enforce card anti-farming / self-redeem.
	var existingCode, existingStatus, existingFP string
	err := conn.QueryRowContext(ctx, `
SELECT promo_code, status, card_fingerprint FROM pending_promo_grants WHERE payment_intent_id = ?`, piID).
		Scan(&existingCode, &existingStatus, &existingFP)
	if err == nil {
		if existingStatus != "pending" || cardFP == "" || existingFP != "" {
			return nil
		}
		if _, err := conn.ExecContext(ctx, `UPDATE pending_promo_grants SET card_fingerprint = ?, updated_at_utc = ? WHERE payment_intent_id = ? AND status = 'pending'`, cardFP, nowStr, piID); err != nil {
			return fmt.Errorf("promo stripe payg: backfill grant fp: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `UPDATE promo_redemptions SET card_fingerprint = ?, updated_at_utc = ? WHERE source_ref = ? AND rail = 'stripe_card' AND applies_to = 'payg_topup'`, cardFP, nowStr, piID); err != nil {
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
		exceeded, err := cardFingerprintExceedsPromoCapTx(ctx, conn, p, cardFP, piID)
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
		exceeded, err := cardFingerprintExceedsPromoCapTx(ctx, conn, p, cardFP, piID)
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
    is_first_purchase, card_fingerprint, unlock_after_utc, status, created_at_utc, updated_at_utc
) VALUES (?,?,?,?,?,?,?,?,?,?,?, 'pending', ?,?)`,
		piID, accountID, p.Code, depositCredits, bonus,
		p.MinDepositCredits, depositCredits, max(baselinePaidSpend, 0),
		firstInt, cardFP, unlockAfter, nowStr, nowStr); err != nil {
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
// whose cumulative paid spend meets required_paid_spend_credits, whose 24h hold
// has elapsed, and which remain free of refunds, disputes, and card-farming violations.
func (s *Store) UnlockPendingStripePromoGrants(ctx context.Context, limit int, now time.Time) (int, error) {
	if limit <= 0 {
		limit = 50
	}
	now = utcNow(now)
	nowStr := now.Format(promoTSFmt)

	rows, err := s.db.QueryContext(ctx, `
SELECT payment_intent_id FROM pending_promo_grants
 WHERE status = 'pending' AND unlock_after_utc <= ?
 ORDER BY unlock_after_utc ASC LIMIT ?`, nowStr, limit)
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
	for _, piID := range piIDs {
		didUnlock, err := s.tryUnlockOneStripePromoGrant(ctx, piID, now)
		if err != nil {
			return unlocked, err
		}
		if didUnlock {
			unlocked++
		}
	}
	return unlocked, nil
}

func (s *Store) tryUnlockOneStripePromoGrant(ctx context.Context, piID string, now time.Time) (bool, error) {
	nowStr := now.UTC().Format(promoTSFmt)
	var unlocked bool
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var (
			accountID, promoCode, cardFP, unlockAfterStr, status       string
			depositCredits, bonusCredits, requiredSpend, baselineSpend int64
			isFirstInt                                                 int
		)
		err := conn.QueryRowContext(ctx, `
SELECT account_id, promo_code, deposit_credits, bonus_credits,
       required_paid_spend_credits, baseline_paid_spend_credits,
       is_first_purchase, card_fingerprint, unlock_after_utc, status
  FROM pending_promo_grants
 WHERE payment_intent_id = ?`, piID).Scan(
			&accountID, &promoCode, &depositCredits, &bonusCredits,
			&requiredSpend, &baselineSpend,
			&isFirstInt, &cardFP, &unlockAfterStr, &status,
		)
		if errors.Is(err, sql.ErrNoRows) || status != "pending" {
			return nil
		}
		if err != nil {
			return fmt.Errorf("promo stripe payg: load due grant: %w", err)
		}
		unlockAfter, parseErr := time.Parse(time.RFC3339, unlockAfterStr)
		if parseErr != nil || now.Before(unlockAfter) {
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
		var disputed int
		if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM prepaid_stripe_disputes WHERE payment_intent_id = ? AND status IN ('open','lost'))`, piID).Scan(&disputed); err != nil {
			return fmt.Errorf("promo stripe payg: check disputes: %w", err)
		}
		if disputed != 0 {
			return voidPendingStripePromoTx(ctx, conn, piID, "stripe_dispute", nowStr)
		}

		bal, err := prepaidBalance(ctx, conn, accountID)
		if err != nil {
			return err
		}
		if bal.StripeBlocked() {
			return nil
		}
		// Cumulative paid spend check (works cleanly with auto-recharge).
		if bal.SpentCredits-baselineSpend < requiredSpend {
			return nil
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
		exceeded, err := cardFingerprintExceedsPromoCapTx(ctx, conn, p, cardFP, piID)
		if err != nil {
			return err
		}
		if exceeded {
			return voidPendingStripePromoTx(ctx, conn, piID, "card_fingerprint_limit", nowStr)
		}

		metaBytes, _ := json.Marshal(map[string]any{
			"promo_code":        p.Code,
			"rail":              PromoRailStripeCard,
			"payment_intent_id": piID,
			"deposit_credits":   depositCredits,
		})
		idemKey := "promo_stripe_payg:" + piID
		added, err := grantPromoCreditsTx(ctx, conn, accountID, promoCreditSourcePromoCode, bonusCredits, idemKey, string(metaBytes), now)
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
   SET status = 'granted', granted_at_utc = ?, updated_at_utc = ?
 WHERE payment_intent_id = ? AND status = 'pending'`, nowStr, nowStr, piID); err != nil {
			return fmt.Errorf("promo stripe payg: mark granted: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `
UPDATE promo_redemptions
   SET status = 'redeemed', updated_at_utc = ?
 WHERE source_ref = ? AND rail = 'stripe_card' AND applies_to = 'payg_topup'`, nowStr, piID); err != nil {
			return fmt.Errorf("promo stripe payg: mark redeemed: %w", err)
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
		if _, err := conn.ExecContext(ctx, `
UPDATE promo_credit_balances SET granted_credits = granted_credits - ? WHERE account_id = ? AND granted_credits - spent_credits >= ?`,
			deductPromo, accountID, deductPromo); err != nil {
			return 0, 0, fmt.Errorf("promo clawback: deduct promo balance: %w", err)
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
	var promoCode, status string
	var bonusCredits, minDeposit int64
	err := conn.QueryRowContext(ctx, `
SELECT promo_code, status, bonus_credits, min_deposit_credits
  FROM pending_promo_grants
 WHERE payment_intent_id = ?`, piID).Scan(&promoCode, &status, &bonusCredits, &minDeposit)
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
	var alreadyClawed int64
	if err := conn.QueryRowContext(ctx, `
SELECT COALESCE(SUM(clawed_back_promo_credits + charged_to_owed_credits), 0)
  FROM promo_credit_clawbacks
 WHERE payment_intent_id = ?`, piID).Scan(&alreadyClawed); err != nil {
		return fmt.Errorf("promo refund: sum clawbacks: %w", err)
	}
	targetTotal := bonusCredits
	if netDeposit > 0 && netDeposit >= minDeposit {
		p, found, pErr := getPromoCodeTx(ctx, conn, promoCode)
		if pErr != nil {
			return pErr
		}
		if found {
			if newBonus, bErr := ComputePaygPromoBonus(p, PromoRailStripeCard, netDeposit); bErr == nil {
				targetTotal = max(bonusCredits-newBonus, 0)
			}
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
		if _, err := conn.ExecContext(ctx, `UPDATE promo_redemptions SET status = 'clawed_back', updated_at_utc = ? WHERE source_ref = ? AND rail = 'stripe_card' AND applies_to = 'payg_topup'`, nowStr, piID); err != nil {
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
	var alreadyClawed int64
	if err := conn.QueryRowContext(ctx, `
SELECT COALESCE(SUM(clawed_back_promo_credits + charged_to_owed_credits), 0)
  FROM promo_credit_clawbacks
 WHERE payment_intent_id = ?`, piID).Scan(&alreadyClawed); err != nil {
		return fmt.Errorf("promo dispute: sum clawbacks: %w", err)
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
	if _, err := conn.ExecContext(ctx, `UPDATE promo_redemptions SET status = 'clawed_back', updated_at_utc = ? WHERE source_ref = ? AND rail = 'stripe_card' AND applies_to = 'payg_topup'`, nowStr, piID); err != nil {
		return fmt.Errorf("promo dispute: mark redemption clawed_back: %w", err)
	}
	return nil
}

func restoreStripePromoOnDisputeWonTx(ctx context.Context, conn *sql.Conn, disputeID, piID, accountID string, credited, refunded int64, now time.Time) error {
	if refunded > 0 {
		return nil
	}
	var otherDisputes int
	if err := conn.QueryRowContext(ctx, `
SELECT COUNT(*) FROM prepaid_stripe_disputes
 WHERE payment_intent_id = ? AND status IN ('open','lost')`, piID).Scan(&otherDisputes); err != nil {
		return fmt.Errorf("promo dispute won: check other disputes: %w", err)
	}
	if otherDisputes > 0 {
		return nil
	}
	var promoCode, status, voidedReason string
	var minDeposit int64
	err := conn.QueryRowContext(ctx, `
SELECT promo_code, status, voided_reason, min_deposit_credits
  FROM pending_promo_grants
 WHERE payment_intent_id = ?`, piID).Scan(&promoCode, &status, &voidedReason, &minDeposit)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("promo dispute won: lookup grant: %w", err)
	}
	if credited < minDeposit {
		return nil
	}
	nowStr := now.UTC().Format(promoTSFmt)
	switch {
	case status == "voided" && voidedReason == "stripe_dispute:"+disputeID:
		if _, err := conn.ExecContext(ctx, `UPDATE pending_promo_grants SET status = 'pending', voided_reason = '', updated_at_utc = ? WHERE payment_intent_id = ?`, nowStr, piID); err != nil {
			return fmt.Errorf("promo dispute won: restore pending: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `UPDATE promo_redemptions SET status = 'reserved', updated_at_utc = ? WHERE source_ref = ? AND rail = 'stripe_card' AND applies_to = 'payg_topup'`, nowStr, piID); err != nil {
			return fmt.Errorf("promo dispute won: restore reserved redemption: %w", err)
		}
	case status == "clawed_back":
		var cbPromo, cbOwed int64
		cbErr := conn.QueryRowContext(ctx, `
SELECT clawed_back_promo_credits, charged_to_owed_credits
  FROM promo_credit_clawbacks
 WHERE source_event_ref = ?`, "dispute:"+disputeID).Scan(&cbPromo, &cbOwed)
		if errors.Is(cbErr, sql.ErrNoRows) {
			return nil
		}
		if cbErr != nil {
			return fmt.Errorf("promo dispute won: lookup clawback: %w", cbErr)
		}
		if cbPromo > 0 {
			metaBytes, _ := json.Marshal(map[string]any{
				"promo_code":        promoCode,
				"payment_intent_id": piID,
				"dispute_id":        disputeID,
				"restored":          true,
			})
			if _, err := grantPromoCreditsTx(ctx, conn, accountID, promoCreditSourcePromoCode, cbPromo, "promo_dispute_won:"+disputeID, string(metaBytes), now); err != nil {
				return err
			}
		}
		if cbOwed > 0 {
			if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_stripe_customers
   SET clawback_owed_credits = MAX(clawback_owed_credits - ?, 0), updated_at_utc = ?
 WHERE account_id = ?`, cbOwed, nowStr, accountID); err != nil {
				return fmt.Errorf("promo dispute won: restore owed: %w", err)
			}
		}
		if _, err := conn.ExecContext(ctx, `UPDATE pending_promo_grants SET status = 'granted', updated_at_utc = ? WHERE payment_intent_id = ?`, nowStr, piID); err != nil {
			return fmt.Errorf("promo dispute won: mark granted: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `UPDATE promo_redemptions SET status = 'redeemed', updated_at_utc = ? WHERE source_ref = ? AND rail = 'stripe_card' AND applies_to = 'payg_topup'`, nowStr, piID); err != nil {
			return fmt.Errorf("promo dispute won: mark redeemed: %w", err)
		}
	}
	return nil
}
