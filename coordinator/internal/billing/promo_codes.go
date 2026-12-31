package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

const (
	// PromoKindStripePercentOff applies a whole-percent Stripe Coupon (duration=once).
	PromoKindStripePercentOff = "stripe_percent_off"
	// PromoKindStripeAmountOff applies a fixed USD-cent Stripe Coupon (duration=once).
	PromoKindStripeAmountOff = "stripe_amount_off"

	// PromoAppliesToUnlimited restricts a promo code to Unlimited Plan Stripe checkouts.
	PromoAppliesToUnlimited = "unlimited"
	// PromoRailStripeCard is the Stripe card payment rail identifier.
	PromoRailStripeCard = "stripe_card"

	// UnlimitedPromoMinNetCents is the hard net invoice floor ($2.00, strictly above
	// UnlimitedTrialFeeCents = 100) so discounted invoices always produce a
	// PaymentIntent, Charge, and card fingerprint and never collide with trial checks.
	UnlimitedPromoMinNetCents int64 = 200
	// UnlimitedPromoMaxDiscountBps is the hard maximum discount percentage (90%).
	UnlimitedPromoMaxDiscountBps int64 = 9000

	// DefaultUnlimitedPromoReservationTTL matches Stripe Checkout's 35m expiry window.
	DefaultUnlimitedPromoReservationTTL = 35 * time.Minute

	// promoUnboundReservationLease protects in-flight checkout requests from having
	// their unbound reservation stolen by a concurrent request while still releasing
	// crashed attempts shortly after the HTTP timeout window.
	promoUnboundReservationLease = 2 * time.Minute

	// promoTSFmt is fixed-width UTC RFC3339Nano so SQLite string comparisons
	// stay chronologically accurate even at exact whole seconds.
	promoTSFmt = "2006-01-02T15:04:05.000000000Z"
)

var (
	// PromoCodePattern matches normalized uppercase promo codes (3..32 chars).
	PromoCodePattern = regexp.MustCompile(`^[A-Z0-9][A-Z0-9_-]{2,31}$`)

	ErrPromoInvalid             = errors.New("promo: invalid or unknown code")
	ErrPromoExpired             = errors.New("promo: code expired")
	ErrPromoNotStarted          = errors.New("promo: code not started yet")
	ErrPromoUsedUp              = errors.New("promo: redemption limit reached")
	ErrPromoTrialUnsupported    = errors.New("promo: cannot be used on the trial option")
	ErrPromoFirstPurchaseOnly   = errors.New("promo: only valid on an account's first purchase")
	ErrPromoIneligible          = errors.New("promo: not eligible for this product or rail")
	ErrPromoSelfRedeem          = errors.New("promo: partner self-redemption is blocked")
	ErrPromoDiscountOutOfBounds = errors.New("promo: discount exceeds allowed bounds")
	ErrPromoDuplicate           = errors.New("promo: code already exists")
)

const promoCodeTablesDDL = `
CREATE TABLE IF NOT EXISTS promo_codes (
    code TEXT PRIMARY KEY,
    kind TEXT NOT NULL CHECK(kind IN ('stripe_percent_off','stripe_amount_off','bonus_percent','bonus_fixed')),
    applies_to TEXT NOT NULL DEFAULT 'unlimited' CHECK(applies_to IN ('unlimited','payg_topup')),
    allowed_rails TEXT NOT NULL DEFAULT 'stripe_card',
    discount_bps INTEGER NOT NULL DEFAULT 0 CHECK(discount_bps >= 0 AND discount_bps <= 9000),
    discount_cents INTEGER NOT NULL DEFAULT 0 CHECK(discount_cents >= 0),
    bonus_bps INTEGER NOT NULL DEFAULT 0,
    bonus_credits INTEGER NOT NULL DEFAULT 0,
    min_deposit_credits INTEGER NOT NULL DEFAULT 0,
    max_bonus_credits INTEGER NOT NULL DEFAULT 0,
    max_redemptions_total INTEGER CHECK(max_redemptions_total IS NULL OR max_redemptions_total > 0),
    max_redemptions_per_account INTEGER NOT NULL DEFAULT 1 CHECK(max_redemptions_per_account >= 1),
    starts_at_utc TEXT NOT NULL DEFAULT '',
    expires_at_utc TEXT NOT NULL DEFAULT '',
    first_purchase_only INTEGER NOT NULL DEFAULT 0 CHECK(first_purchase_only IN (0,1)),
    stripe_coupon_id TEXT NOT NULL,
    partner_code TEXT NOT NULL DEFAULT '',
    block_partner_self_redeem INTEGER NOT NULL DEFAULT 1 CHECK(block_partner_self_redeem IN (0,1)),
    active INTEGER NOT NULL DEFAULT 1 CHECK(active IN (0,1)),
    created_at_utc TEXT NOT NULL,
    updated_at_utc TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS promo_redemptions (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    promo_code TEXT NOT NULL REFERENCES promo_codes(code),
    account_id TEXT NOT NULL,
    rail TEXT NOT NULL DEFAULT 'stripe_card',
    applies_to TEXT NOT NULL DEFAULT 'unlimited',
    status TEXT NOT NULL CHECK(status IN ('reserved','redeemed','released','voided','clawed_back','superseded_by_referral')),
    idempotency_key TEXT NOT NULL DEFAULT '',
    plan_mode TEXT NOT NULL DEFAULT '',
    plan_seats INTEGER NOT NULL DEFAULT 0,
    checkout_session_id TEXT NOT NULL DEFAULT '',
    source_ref TEXT NOT NULL DEFAULT '',
    card_fingerprint TEXT NOT NULL DEFAULT '',
    subtotal_cents INTEGER NOT NULL DEFAULT 0,
    discount_cents INTEGER NOT NULL DEFAULT 0,
    net_cents INTEGER NOT NULL DEFAULT 0,
    bonus_credits INTEGER NOT NULL DEFAULT 0,
    expires_at_utc TEXT NOT NULL DEFAULT '',
    created_at_utc TEXT NOT NULL,
    updated_at_utc TEXT NOT NULL
);

CREATE UNIQUE INDEX IF NOT EXISTS idx_promo_redemptions_session ON promo_redemptions(checkout_session_id) WHERE checkout_session_id <> '' AND status IN ('reserved','redeemed');
CREATE UNIQUE INDEX IF NOT EXISTS idx_promo_redemptions_source ON promo_redemptions(source_ref) WHERE source_ref <> '';
CREATE INDEX IF NOT EXISTS idx_promo_redemptions_code_status ON promo_redemptions(promo_code, status);
CREATE INDEX IF NOT EXISTS idx_promo_redemptions_acct_code ON promo_redemptions(account_id, promo_code, status);
CREATE INDEX IF NOT EXISTS idx_promo_redemptions_fp_code ON promo_redemptions(promo_code, card_fingerprint) WHERE card_fingerprint <> '' AND status IN ('redeemed','voided','clawed_back');
CREATE INDEX IF NOT EXISTS idx_promo_redemptions_idem ON promo_redemptions(account_id, idempotency_key) WHERE status = 'reserved' AND idempotency_key <> '';
CREATE INDEX IF NOT EXISTS idx_unlimited_sub_invoices_account ON unlimited_subscription_invoices(account_id);
`

// PromoCode is a persisted promo code definition.
type PromoCode struct {
	Code                     string `json:"code"`
	Kind                     string `json:"kind"`
	AppliesTo                string `json:"applies_to"`
	AllowedRails             string `json:"allowed_rails"`
	DiscountBps              int64  `json:"discount_bps"`
	DiscountCents            int64  `json:"discount_cents"`
	BonusBps                 int64  `json:"bonus_bps,omitempty"`
	BonusCredits             int64  `json:"bonus_credits,omitempty"`
	MinDepositCredits        int64  `json:"min_deposit_credits,omitempty"`
	MaxBonusCredits          int64  `json:"max_bonus_credits,omitempty"`
	MaxRedemptionsTotal      *int64 `json:"max_redemptions_total,omitempty"`
	MaxRedemptionsPerAccount int64  `json:"max_redemptions_per_account"`
	StartsAtUTC              string `json:"starts_at_utc,omitempty"`
	ExpiresAtUTC             string `json:"expires_at_utc,omitempty"`
	FirstPurchaseOnly        bool   `json:"first_purchase_only"`
	StripeCouponID           string `json:"stripe_coupon_id,omitempty"`
	PartnerCode              string `json:"partner_code,omitempty"`
	BlockPartnerSelfRedeem   bool   `json:"block_partner_self_redeem"`
	Active                   bool   `json:"active"`
	CreatedAtUTC             string `json:"created_at_utc"`
	UpdatedAtUTC             string `json:"updated_at_utc"`
}

// CreatePromoCodeInput defines fields accepted when creating a promo code.
type CreatePromoCodeInput struct {
	Code                     string
	Kind                     string
	AppliesTo                string
	AllowedRails             string
	DiscountBps              int64
	DiscountCents            int64
	BonusBps                 int64
	BonusCredits             int64
	MinDepositCredits        int64
	MaxBonusCredits          int64
	MaxRedemptionsTotal      *int64
	MaxRedemptionsPerAccount *int64
	StartsAtUTC              string
	ExpiresAtUTC             string
	FirstPurchaseOnly        bool
	StripeCouponID           string
	PartnerCode              string
	BlockPartnerSelfRedeem   *bool
	Active                   *bool
}

// PromoValidationResult is returned by ValidateUnlimitedPromo.
type PromoValidationResult struct {
	Code          string `json:"code"`
	Kind          string `json:"kind"`
	AppliesTo     string `json:"applies_to"`
	Mode          string `json:"mode"`
	Seats         int    `json:"seats"`
	SubtotalCents int64  `json:"subtotal_cents"`
	DiscountCents int64  `json:"discount_cents"`
	NetCents      int64  `json:"net_cents"`
	StripeCoupon  string `json:"-"`
}

// PromoReservation holds a bounded checkout reservation for an Unlimited Stripe promo.
type PromoReservation struct {
	ID                int64
	Code              string
	Kind              string
	StripeCoupon      string
	DiscountBps       int64
	Mode              string
	Seats             int
	SubtotalCents     int64
	DiscountCents     int64
	NetCents          int64
	CheckoutSessionID string
	ExpiresAtUTC      string
	Reused            bool
}

// PromoCodeReportRow summarizes redemptions and revenue impact for one promo code.
type PromoCodeReportRow struct {
	Code                 string `json:"code"`
	Kind                 string `json:"kind"`
	Active               bool   `json:"active"`
	Redemptions          int64  `json:"redemptions"`
	Reserved             int64  `json:"reserved"`
	Voided               int64  `json:"voided"`
	ClawedBack           int64  `json:"clawed_back"`
	GrossCents           int64  `json:"gross_cents"`
	DiscountCents        int64  `json:"discount_cents"`
	NetCashCents         int64  `json:"net_cash_cents"`
	BonusCredits         int64  `json:"bonus_credits"`
	PendingUnlockCredits int64  `json:"pending_unlock_credits"`
	ClawedBackCredits    int64  `json:"clawed_back_credits"`
}

// NormalizePromoCode trims and uppercases a raw promo code.
func NormalizePromoCode(raw string) string {
	return strings.ToUpper(strings.TrimSpace(raw))
}

func (s *Store) ensurePromoCodeTables(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, promoCodeTablesDDL); err != nil {
		return fmt.Errorf("promo: ensure tables: %w", err)
	}
	return s.ensurePaygPromoSchema(ctx)
}

// ComputeUnlimitedPromoDiscount computes (subtotal, discount, net) in USD cents
// and enforces D2 bounds (no trial, <= 90% off, net >= 200 cents).
func ComputeUnlimitedPromoDiscount(p PromoCode, mode string, seats int) (subtotalCents, discountCents, netCents int64, err error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == UnlimitedModeTrial {
		return 0, 0, 0, ErrPromoTrialUnsupported
	}
	if mode != UnlimitedModeMonthly && mode != UnlimitedModeAnnual {
		return 0, 0, 0, ErrPromoIneligible
	}
	if seats < 1 || seats > UnlimitedMaxAgents {
		return 0, 0, 0, ErrPlanInvalidInput
	}
	if p.AppliesTo != PromoAppliesToUnlimited || !promoRailAllowed(p.AllowedRails, PromoRailStripeCard) {
		return 0, 0, 0, ErrPromoIneligible
	}
	subtotalCents = UnlimitedCardPriceCents(mode, seats)
	if subtotalCents <= 0 {
		return 0, 0, 0, ErrPromoIneligible
	}
	switch p.Kind {
	case PromoKindStripePercentOff:
		if p.DiscountBps < 100 || p.DiscountBps > UnlimitedPromoMaxDiscountBps || p.DiscountBps%100 != 0 {
			return 0, 0, 0, ErrPromoDiscountOutOfBounds
		}
		// Whole-percent off matches Stripe integer percent_off with half-up rounding.
		discountCents = (subtotalCents*p.DiscountBps + 5000) / 10000
	case PromoKindStripeAmountOff:
		if p.DiscountCents <= 0 || p.DiscountCents >= subtotalCents {
			return 0, 0, 0, ErrPromoDiscountOutOfBounds
		}
		discountCents = p.DiscountCents
		if discountCents*10000 > subtotalCents*UnlimitedPromoMaxDiscountBps {
			return 0, 0, 0, ErrPromoDiscountOutOfBounds
		}
	default:
		return 0, 0, 0, ErrPromoIneligible
	}
	netCents = subtotalCents - discountCents
	if discountCents <= 0 || netCents < UnlimitedPromoMinNetCents {
		return 0, 0, 0, ErrPromoDiscountOutOfBounds
	}
	return subtotalCents, discountCents, netCents, nil
}

func promoRailAllowed(allowedRails, target string) bool {
	target = strings.ToLower(strings.TrimSpace(target))
	for _, part := range strings.Split(allowedRails, ",") {
		if strings.ToLower(strings.TrimSpace(part)) == target {
			return true
		}
	}
	return false
}

func scanPromoCode(row interface{ Scan(dest ...any) error }) (PromoCode, error) {
	var p PromoCode
	var maxTotal sql.NullInt64
	var firstPurchase, blockSelf, active int
	err := row.Scan(
		&p.Code, &p.Kind, &p.AppliesTo, &p.AllowedRails,
		&p.DiscountBps, &p.DiscountCents,
		&p.BonusBps, &p.BonusCredits, &p.MinDepositCredits, &p.MaxBonusCredits,
		&maxTotal, &p.MaxRedemptionsPerAccount,
		&p.StartsAtUTC, &p.ExpiresAtUTC, &firstPurchase, &p.StripeCouponID,
		&p.PartnerCode, &blockSelf, &active, &p.CreatedAtUTC, &p.UpdatedAtUTC,
	)
	if err != nil {
		return PromoCode{}, err
	}
	if maxTotal.Valid {
		v := maxTotal.Int64
		p.MaxRedemptionsTotal = &v
	}
	p.FirstPurchaseOnly = firstPurchase != 0
	p.BlockPartnerSelfRedeem = blockSelf != 0
	p.Active = active != 0
	return p, nil
}

const promoCodeSelectCols = `code, kind, applies_to, allowed_rails, discount_bps, discount_cents, bonus_bps, bonus_credits, min_deposit_credits, max_bonus_credits, max_redemptions_total, max_redemptions_per_account, starts_at_utc, expires_at_utc, first_purchase_only, stripe_coupon_id, partner_code, block_partner_self_redeem, active, created_at_utc, updated_at_utc`

func getPromoCodeTx(ctx context.Context, q allowanceDB, code string) (PromoCode, bool, error) {
	norm := NormalizePromoCode(code)
	if !PromoCodePattern.MatchString(norm) {
		return PromoCode{}, false, ErrPromoInvalid
	}
	p, err := scanPromoCode(q.QueryRowContext(ctx, `SELECT `+promoCodeSelectCols+` FROM promo_codes WHERE code = ?`, norm))
	if errors.Is(err, sql.ErrNoRows) {
		return PromoCode{}, false, nil
	}
	if err != nil {
		return PromoCode{}, false, fmt.Errorf("promo: lookup: %w", err)
	}
	return p, true, nil
}

// GetPromoCode fetches a single promo code by normalized code.
func (s *Store) GetPromoCode(ctx context.Context, code string) (PromoCode, bool, error) {
	return getPromoCodeTx(ctx, s.db, code)
}

func promoWindowErr(p PromoCode, now time.Time) error {
	if !p.Active {
		return ErrPromoInvalid
	}
	if p.StartsAtUTC != "" {
		st, err := time.Parse(time.RFC3339, p.StartsAtUTC)
		if err != nil {
			return ErrPromoInvalid
		}
		if now.Before(st) {
			return ErrPromoNotStarted
		}
	}
	if p.ExpiresAtUTC != "" {
		ex, err := time.Parse(time.RFC3339, p.ExpiresAtUTC)
		if err != nil {
			return ErrPromoInvalid
		}
		if !now.Before(ex) {
			return ErrPromoExpired
		}
	}
	return nil
}

// hasPriorPurchaseTx checks all 5 paid-activity tables for first_purchase_only.
// A $1 Unlimited trial counts as a prior purchase; rejected invoices (charge_id = 0) do not.
func hasPriorPurchaseTx(ctx context.Context, q allowanceDB, accountID string) (bool, error) {
	return hasRow(ctx, q, "prior purchase", `SELECT
		EXISTS(SELECT 1 FROM prepaid_balances WHERE account_id = ?1 AND paid_credits > 0)
		OR EXISTS(SELECT 1 FROM prepaid_payments WHERE account_id = ?1 AND status = 'credited')
		OR EXISTS(SELECT 1 FROM prepaid_stripe_payments WHERE account_id = ?1)
		OR EXISTS(SELECT 1 FROM plan_fee_charges WHERE account_id = ?1 AND funding <> 'operator_grant')
		OR EXISTS(SELECT 1 FROM unlimited_subscription_invoices WHERE account_id = ?1 AND charge_id > 0)`, accountID)
}

func lookupPartnerAccountTx(ctx context.Context, q allowanceDB, partnerCode string) (accountID string, enabled bool, found bool, err error) {
	code := strings.ToLower(strings.TrimSpace(partnerCode))
	if code == "" {
		return "", false, false, nil
	}
	var en int
	err = q.QueryRowContext(ctx, `SELECT account_id, enabled FROM partners WHERE code = ?`, code).Scan(&accountID, &en)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, false, nil
	}
	if err != nil {
		return "", false, false, fmt.Errorf("promo: partner lookup: %w", err)
	}
	return accountID, en != 0, true, nil
}

func checkPromoPartnerSelfRedeemTx(ctx context.Context, q allowanceDB, p PromoCode, accountID, incomingCardFP string) error {
	if !p.BlockPartnerSelfRedeem || strings.TrimSpace(p.PartnerCode) == "" {
		return nil
	}
	partnerAcct, _, found, err := lookupPartnerAccountTx(ctx, q, p.PartnerCode)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	if reason, err := checkSelfReferralTx(ctx, q, partnerAcct, accountID); err != nil {
		return err
	} else if reason != "" {
		return ErrPromoSelfRedeem
	}
	if incomingCardFP != "" {
		partnerCards, err := accountCardFingerprintsTx(ctx, q, partnerAcct)
		if err != nil {
			return err
		}
		if partnerCards[incomingCardFP] {
			return ErrPromoSelfRedeem
		}
	}
	return nil
}

func countPromoUsageTx(ctx context.Context, q allowanceDB, code, accountID string, now time.Time, includeReserved bool) (totalUsed, acctUsed int64, err error) {
	nowStr := now.Format(promoTSFmt)
	if includeReserved {
		err = q.QueryRowContext(ctx, `SELECT COUNT(*) FROM promo_redemptions WHERE promo_code = ? AND (status IN ('redeemed','voided','clawed_back') OR (status = 'reserved' AND expires_at_utc > ?))`, code, nowStr).Scan(&totalUsed)
		if err != nil {
			return 0, 0, fmt.Errorf("promo: total usage: %w", err)
		}
		err = q.QueryRowContext(ctx, `SELECT COUNT(*) FROM promo_redemptions WHERE promo_code = ? AND account_id = ? AND (status IN ('redeemed','voided','clawed_back') OR (status = 'reserved' AND expires_at_utc > ?))`, code, accountID, nowStr).Scan(&acctUsed)
		if err != nil {
			return 0, 0, fmt.Errorf("promo: acct usage: %w", err)
		}
		return totalUsed, acctUsed, nil
	}
	err = q.QueryRowContext(ctx, `SELECT COUNT(*) FROM promo_redemptions WHERE promo_code = ? AND status IN ('redeemed','voided','clawed_back')`, code).Scan(&totalUsed)
	if err != nil {
		return 0, 0, fmt.Errorf("promo: total redeemed: %w", err)
	}
	err = q.QueryRowContext(ctx, `SELECT COUNT(*) FROM promo_redemptions WHERE promo_code = ? AND account_id = ? AND status IN ('redeemed','voided','clawed_back')`, code, accountID).Scan(&acctUsed)
	if err != nil {
		return 0, 0, fmt.Errorf("promo: acct redeemed: %w", err)
	}
	return totalUsed, acctUsed, nil
}

func checkUnlimitedPromoEligibilityTx(ctx context.Context, q allowanceDB, accountID, rawCode, mode string, seats int, now time.Time) (PromoCode, int64, int64, int64, error) {
	p, found, err := getPromoCodeTx(ctx, q, rawCode)
	if err != nil {
		return PromoCode{}, 0, 0, 0, err
	}
	if !found {
		return PromoCode{}, 0, 0, 0, ErrPromoInvalid
	}
	if err := promoWindowErr(p, now); err != nil {
		return PromoCode{}, 0, 0, 0, err
	}
	subtotal, discount, net, err := ComputeUnlimitedPromoDiscount(p, mode, seats)
	if err != nil {
		return PromoCode{}, 0, 0, 0, err
	}
	if p.FirstPurchaseOnly {
		prior, err := hasPriorPurchaseTx(ctx, q, accountID)
		if err != nil {
			return PromoCode{}, 0, 0, 0, err
		}
		if prior {
			return PromoCode{}, 0, 0, 0, ErrPromoFirstPurchaseOnly
		}
	}
	if err := checkPromoPartnerSelfRedeemTx(ctx, q, p, accountID, ""); err != nil {
		return PromoCode{}, 0, 0, 0, err
	}
	totalUsed, acctUsed, err := countPromoUsageTx(ctx, q, p.Code, accountID, now, true)
	if err != nil {
		return PromoCode{}, 0, 0, 0, err
	}
	if acctUsed >= p.MaxRedemptionsPerAccount {
		return PromoCode{}, 0, 0, 0, ErrPromoUsedUp
	}
	if p.MaxRedemptionsTotal != nil && totalUsed >= *p.MaxRedemptionsTotal {
		return PromoCode{}, 0, 0, 0, ErrPromoUsedUp
	}
	return p, subtotal, discount, net, nil
}

// ValidateUnlimitedPromo checks eligibility and returns discount figures without reserving a slot.
func (s *Store) ValidateUnlimitedPromo(ctx context.Context, accountID, code, mode string, seats int, now time.Time) (PromoValidationResult, error) {
	accountID = unlimTrim(accountID)
	if !unlimitedAccountIDPattern.MatchString(accountID) {
		return PromoValidationResult{}, ErrPlanInvalidInput
	}
	now = utcNow(now)
	p, subtotal, discount, net, err := checkUnlimitedPromoEligibilityTx(ctx, s.db, accountID, code, mode, seats, now)
	if err != nil {
		return PromoValidationResult{}, err
	}
	return PromoValidationResult{
		Code:          p.Code,
		Kind:          p.Kind,
		AppliesTo:     p.AppliesTo,
		Mode:          strings.ToLower(strings.TrimSpace(mode)),
		Seats:         seats,
		SubtotalCents: subtotal,
		DiscountCents: discount,
		NetCents:      net,
		StripeCoupon:  p.StripeCouponID,
	}, nil
}

// ReserveUnlimitedPromo atomically checks eligibility and reserves a redemption slot
// for an Unlimited Stripe Checkout session. When idempotencyKey is non-empty, retries
// with the same key and matching (mode, seats) reuse the active reservation.
func (s *Store) ReserveUnlimitedPromo(ctx context.Context, accountID, code, mode string, seats int, idempotencyKey string, ttl time.Duration, now time.Time) (PromoReservation, error) {
	accountID = unlimTrim(accountID)
	if !unlimitedAccountIDPattern.MatchString(accountID) {
		return PromoReservation{}, ErrPlanInvalidInput
	}
	norm := NormalizePromoCode(code)
	if !PromoCodePattern.MatchString(norm) {
		return PromoReservation{}, ErrPromoInvalid
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	idempotencyKey = strings.TrimSpace(idempotencyKey)
	if ttl <= 0 {
		ttl = DefaultUnlimitedPromoReservationTTL
	}
	now = utcNow(now)
	nowStr := now.Format(promoTSFmt)
	staleUnboundStr := now.Add(-promoUnboundReservationLease).Format(promoTSFmt)
	expStr := now.Add(ttl).Format(promoTSFmt)
	var out PromoReservation
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		// Release expired reservations for this code first.
		if _, err := conn.ExecContext(ctx, `UPDATE promo_redemptions SET status = 'released', updated_at_utc = ? WHERE promo_code = ? AND status = 'reserved' AND expires_at_utc <= ?`, nowStr, norm, nowStr); err != nil {
			return fmt.Errorf("promo: expire reservations: %w", err)
		}
		// Release stale unbound reservations older than the in-flight lease (whole code).
		if _, err := conn.ExecContext(ctx, `UPDATE promo_redemptions SET status = 'released', updated_at_utc = ? WHERE promo_code = ? AND status = 'reserved' AND checkout_session_id = '' AND created_at_utc <= ?`, nowStr, norm, staleUnboundStr); err != nil {
			return fmt.Errorf("promo: release stale unbound: %w", err)
		}
		// Reuse an active unexpired reservation created under the exact same Idempotency-Key.
		if idempotencyKey != "" {
			var existingID, existingSub, existingDisc, existingNet int64
			var existingCode, existingMode, existingSession, existingExp string
			var existingSeats int
			qErr := conn.QueryRowContext(ctx, `SELECT id, promo_code, plan_mode, plan_seats, checkout_session_id, subtotal_cents, discount_cents, net_cents, expires_at_utc
				FROM promo_redemptions
				WHERE account_id = ? AND idempotency_key = ? AND status = 'reserved' AND expires_at_utc > ?
				ORDER BY id DESC LIMIT 1`, accountID, idempotencyKey, nowStr).Scan(&existingID, &existingCode, &existingMode, &existingSeats, &existingSession, &existingSub, &existingDisc, &existingNet, &existingExp)
			if qErr == nil {
				if existingCode != norm {
					return ErrPlanIdempotencyConflict
				}
				p, found, err := getPromoCodeTx(ctx, conn, norm)
				if err != nil {
					return err
				}
				if !found {
					return ErrPromoInvalid
				}
				if err := promoWindowErr(p, now); err != nil {
					return err
				}
				sub, disc, net, err := ComputeUnlimitedPromoDiscount(p, mode, seats)
				if err != nil {
					return err
				}
				if existingMode != mode || existingSeats != seats || existingSub != sub || existingDisc != disc || existingNet != net {
					return ErrPlanIdempotencyConflict
				}
				out = PromoReservation{
					ID:                existingID,
					Code:              p.Code,
					Kind:              p.Kind,
					StripeCoupon:      p.StripeCouponID,
					DiscountBps:       p.DiscountBps,
					Mode:              existingMode,
					Seats:             existingSeats,
					SubtotalCents:     existingSub,
					DiscountCents:     existingDisc,
					NetCents:          existingNet,
					CheckoutSessionID: existingSession,
					ExpiresAtUTC:      existingExp,
					Reused:            true,
				}
				return nil
			}
			if !errors.Is(qErr, sql.ErrNoRows) {
				return fmt.Errorf("promo: idem reservation lookup: %w", qErr)
			}
		}
		// Enforce at most 1 active reservation (bound or within the fresh unbound lease)
		// per (account_id, promo_code) to prevent concurrent over-issuance and multi-tab griefing.
		activeExists, err := hasRow(ctx, conn, "active reservation", `SELECT EXISTS(SELECT 1 FROM promo_redemptions WHERE promo_code = ? AND account_id = ? AND status = 'reserved' AND expires_at_utc > ?)`, norm, accountID, nowStr)
		if err != nil {
			return err
		}
		if activeExists {
			return ErrPromoUsedUp
		}
		p, subtotal, discount, net, err := checkUnlimitedPromoEligibilityTx(ctx, conn, accountID, norm, mode, seats, now)
		if err != nil {
			return err
		}
		res, err := conn.ExecContext(ctx, `INSERT INTO promo_redemptions (promo_code, account_id, rail, applies_to, status, idempotency_key, plan_mode, plan_seats, subtotal_cents, discount_cents, net_cents, expires_at_utc, created_at_utc, updated_at_utc) VALUES (?,?,?,?, 'reserved', ?,?,?,?,?,?,?,?,?)`,
			p.Code, accountID, PromoRailStripeCard, PromoAppliesToUnlimited, idempotencyKey, mode, seats, subtotal, discount, net, expStr, nowStr, nowStr)
		if err != nil {
			return fmt.Errorf("promo: insert reservation: %w", err)
		}
		id, _ := res.LastInsertId()
		out = PromoReservation{
			ID:            id,
			Code:          p.Code,
			Kind:          p.Kind,
			StripeCoupon:  p.StripeCouponID,
			DiscountBps:   p.DiscountBps,
			Mode:          mode,
			Seats:         seats,
			SubtotalCents: subtotal,
			DiscountCents: discount,
			NetCents:      net,
			ExpiresAtUTC:  expStr,
		}
		return nil
	})
	return out, err
}

// BindPromoReservationSession attaches the created Stripe Checkout Session ID to a reservation.
// Re-binding the exact same sessionID is idempotent; binding a different session or a non-reserved row fails.
func (s *Store) BindPromoReservationSession(ctx context.Context, reservationID int64, sessionID string, now time.Time) error {
	sessionID = unlimTrim(sessionID)
	if reservationID <= 0 || !validUnlimitedStripeID(sessionID) {
		return ErrPlanInvalidInput
	}
	nowStr := utcNow(now).Format(promoTSFmt)
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `UPDATE promo_redemptions SET checkout_session_id = ?, updated_at_utc = ? WHERE id = ? AND status = 'reserved' AND (checkout_session_id = '' OR checkout_session_id = ?)`, sessionID, nowStr, reservationID, sessionID)
		if err != nil {
			return fmt.Errorf("promo: bind session: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("promo: bind session rows: %w", err)
		}
		if n != 1 {
			return fmt.Errorf("promo: bind session: reservation %d not bindable to %s", reservationID, sessionID)
		}
		return nil
	})
}

// ReleasePromoReservation releases a reservation by ID (no-op if already redeemed/released).
func (s *Store) ReleasePromoReservation(ctx context.Context, reservationID int64, now time.Time) error {
	if reservationID <= 0 {
		return nil
	}
	nowStr := utcNow(now).Format(promoTSFmt)
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `UPDATE promo_redemptions SET status = 'released', updated_at_utc = ? WHERE id = ? AND status = 'reserved' AND checkout_session_id = ''`, nowStr, reservationID)
		if err != nil {
			return fmt.Errorf("promo: release reservation: %w", err)
		}
		return nil
	})
}

// ReleasePromoReservationBySession releases a reservation when its Stripe Checkout Session expires.
func (s *Store) ReleasePromoReservationBySession(ctx context.Context, sessionID string, now time.Time) error {
	sessionID = unlimTrim(sessionID)
	if !validUnlimitedStripeID(sessionID) {
		return nil
	}
	nowStr := utcNow(now).Format(promoTSFmt)
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		// The <> '' and IN terms repeat idx_promo_redemptions_session's partial
		// predicate so SQLite can use it; status = 'reserved' already implies them.
		_, err := conn.ExecContext(ctx, `UPDATE promo_redemptions SET status = 'released', updated_at_utc = ? WHERE checkout_session_id = ? AND status = 'reserved' AND checkout_session_id <> '' AND status IN ('reserved','redeemed')`, nowStr, sessionID)
		if err != nil {
			return fmt.Errorf("promo: release session: %w", err)
		}
		return nil
	})
}

// redeemUnlimitedPromoTx validates and commits a promo redemption inside
// MintUnlimitedSubscriptionInvoice's BEGIN IMMEDIATE transaction.
// It returns (partnerCodeToAttribute, ok, err); when ok is false (with err == nil),
// the caller records the invoice without a grant so the webhook refunds & cancels.
func redeemUnlimitedPromoTx(ctx context.Context, conn *sql.Conn, in UnlimitedInvoiceInput, kind string, now time.Time) (string, bool, error) {
	if in.CardFingerprint == "" || in.PaymentIntentID == "" || in.AmountCents < UnlimitedPromoMinNetCents {
		return "", false, nil
	}
	norm := NormalizePromoCode(in.PromoCode)
	if norm == "" || in.StripeCouponID == "" {
		return "", false, nil
	}
	p, found, err := getPromoCodeTx(ctx, conn, norm)
	if err != nil || !found || !p.Active {
		return "", false, err
	}
	if p.StripeCouponID != in.StripeCouponID {
		return "", false, nil
	}
	subtotal, discount, net, err := ComputeUnlimitedPromoDiscount(p, kind, in.Agents)
	if err != nil || subtotal != in.SubtotalCents || discount != in.DiscountCents || net != in.AmountCents {
		return "", false, nil
	}
	// Check first_purchase_only unconditionally (even when a reservation exists)
	// so a buyer cannot reserve, buy elsewhere first, and then redeem the reserved checkout.
	if p.FirstPurchaseOnly {
		prior, err := hasPriorPurchaseTx(ctx, conn, in.AccountID)
		if err != nil {
			return "", false, err
		}
		if prior {
			return "", false, nil
		}
	}
	// Check card fingerprint redemption cap (includes voided/clawed_back so refund-and-reuse stays blocked).
	var fpUsed int64
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM promo_redemptions WHERE promo_code = ? AND card_fingerprint = ? AND status IN ('redeemed','voided','clawed_back')`, p.Code, in.CardFingerprint).Scan(&fpUsed); err != nil {
		return "", false, fmt.Errorf("promo: fp cap: %w", err)
	}
	if fpUsed >= p.MaxRedemptionsPerAccount {
		return "", false, nil
	}
	// Enforce partner self-redemption check with incoming card fingerprint included.
	if err := checkPromoPartnerSelfRedeemTx(ctx, conn, p, in.AccountID, in.CardFingerprint); err != nil {
		if errors.Is(err, ErrPromoSelfRedeem) {
			return "", false, nil
		}
		return "", false, err
	}
	// Match reservation strictly by PromoReservationID when tagged so an invoice
	// can never steal another session's reservation (bound, in-flight, or unswept expired).
	nowStr := now.Format(promoTSFmt)
	var resID int64
	hasRes := false
	if in.PromoReservationID > 0 {
		rErr := conn.QueryRowContext(ctx, `SELECT id FROM promo_redemptions WHERE id = ? AND promo_code = ? AND account_id = ? AND status = 'reserved'`, in.PromoReservationID, p.Code, in.AccountID).Scan(&resID)
		if rErr == nil {
			hasRes = true
		} else if !errors.Is(rErr, sql.ErrNoRows) {
			return "", false, fmt.Errorf("promo: reservation lookup: %w", rErr)
		}
	}
	// When no active reservation covers this checkout, enforce the promo start/expiry window strictly.
	if !hasRes {
		if err := promoWindowErr(p, now); err != nil {
			return "", false, nil
		}
	}
	// Re-verify redeemed caps strictly whether or not a reservation row exists.
	totalRed, acctRed, err := countPromoUsageTx(ctx, conn, p.Code, in.AccountID, now, false)
	if err != nil {
		return "", false, err
	}
	if acctRed >= p.MaxRedemptionsPerAccount || (p.MaxRedemptionsTotal != nil && totalRed >= *p.MaxRedemptionsTotal) {
		return "", false, nil
	}
	// D5 vanity partner attribution: only attribute organic accounts with zero prior
	// referrer/partner and zero prior purchases, no checkout referral_code, and passing self-referral checks.
	partnerCodeToAttribute := ""
	if strings.TrimSpace(p.PartnerCode) != "" {
		partnerAcct, enabled, pFound, err := lookupPartnerAccountTx(ctx, conn, p.PartnerCode)
		if err != nil {
			return "", false, err
		}
		if pFound && enabled {
			eligible, err := canAttributeVanityPartnerTx(ctx, conn, partnerAcct, in.AccountID, in.SubscriptionID, in.ReferralCode, in.CardFingerprint)
			if err != nil {
				return "", false, err
			}
			if eligible {
				partnerCodeToAttribute = strings.ToLower(strings.TrimSpace(p.PartnerCode))
			}
		}
	}
	if hasRes {
		if _, err := conn.ExecContext(ctx, `UPDATE promo_redemptions SET status = 'redeemed', source_ref = ?, card_fingerprint = ?, subtotal_cents = ?, discount_cents = ?, net_cents = ?, updated_at_utc = ? WHERE id = ?`,
			in.InvoiceID, in.CardFingerprint, in.SubtotalCents, in.DiscountCents, in.AmountCents, nowStr, resID); err != nil {
			return "", false, fmt.Errorf("promo: mark redeemed: %w", err)
		}
	} else {
		if _, err := conn.ExecContext(ctx, `INSERT INTO promo_redemptions (promo_code, account_id, rail, applies_to, status, plan_mode, plan_seats, source_ref, card_fingerprint, subtotal_cents, discount_cents, net_cents, created_at_utc, updated_at_utc) VALUES (?,?,?,?, 'redeemed', ?,?,?,?,?,?,?,?,?)`,
			p.Code, in.AccountID, PromoRailStripeCard, PromoAppliesToUnlimited, kind, in.Agents, in.InvoiceID, in.CardFingerprint, in.SubtotalCents, in.DiscountCents, in.AmountCents, nowStr, nowStr); err != nil {
			return "", false, fmt.Errorf("promo: insert redeemed: %w", err)
		}
	}
	return partnerCodeToAttribute, true, nil
}

func canAttributeVanityPartnerTx(ctx context.Context, conn *sql.Conn, partnerAcct, buyerAcct, subscriptionID, incomingReferralCode, incomingCardFP string) (bool, error) {
	if unlimTrim(incomingReferralCode) != "" {
		return false, nil
	}
	if unlimTrim(subscriptionID) != "" {
		hasSubRef, err := hasRow(ctx, conn, "sub referral", `SELECT EXISTS(SELECT 1 FROM unlimited_subscriptions WHERE stripe_subscription_id = ? AND referral_code <> '')`, subscriptionID)
		if err != nil || hasSubRef {
			return false, err
		}
	}
	hasAff, err := hasRow(ctx, conn, "affiliate attr", `SELECT EXISTS(SELECT 1 FROM affiliate_attributions WHERE referred_account_id = ?)`, buyerAcct)
	if err != nil || hasAff {
		return false, err
	}
	hasPart, err := hasRow(ctx, conn, "partner attr", `SELECT EXISTS(SELECT 1 FROM partner_attributions WHERE account_id = ?)`, buyerAcct)
	if err != nil || hasPart {
		return false, err
	}
	prior, err := hasPriorPurchaseTx(ctx, conn, buyerAcct)
	if err != nil || prior {
		return false, err
	}
	if reason, err := checkSelfReferralTx(ctx, conn, partnerAcct, buyerAcct); err != nil || reason != "" {
		return false, err
	}
	if incomingCardFP != "" {
		partnerCards, err := accountCardFingerprintsTx(ctx, conn, partnerAcct)
		if err != nil {
			return false, err
		}
		if partnerCards[incomingCardFP] {
			return false, nil
		}
	}
	return true, nil
}

// ValidateCreatePromoCodeInput validates and normalizes a CreatePromoCodeInput
// without mutating storage or calling external APIs.
func ValidateCreatePromoCodeInput(in CreatePromoCodeInput) (PromoCode, error) {
	code := NormalizePromoCode(in.Code)
	if !PromoCodePattern.MatchString(code) {
		return PromoCode{}, ErrPromoInvalid
	}
	kind := strings.ToLower(strings.TrimSpace(in.Kind))
	appliesTo := strings.ToLower(strings.TrimSpace(in.AppliesTo))
	if appliesTo == "" {
		appliesTo = PromoAppliesToUnlimited
	}
	if appliesTo != PromoAppliesToUnlimited && appliesTo != PromoAppliesToPaygTopUp {
		return PromoCode{}, ErrPromoIneligible
	}
	allowedRails, err := normalizeAllowedRailsStrict(in.AllowedRails, appliesTo)
	if err != nil {
		return PromoCode{}, err
	}
	var (
		couponID                                     string
		discountBps, discountCents                   int64
		bonusBps, bonusCredits, minDeposit, maxBonus int64
	)
	switch appliesTo {
	case PromoAppliesToUnlimited:
		couponID = strings.TrimSpace(in.StripeCouponID)
		if couponID == "" || !validUnlimitedStripeID(couponID) {
			return PromoCode{}, ErrPlanInvalidInput
		}
		if in.BonusBps != 0 || in.BonusCredits != 0 || in.MinDepositCredits != 0 || in.MaxBonusCredits != 0 {
			return PromoCode{}, ErrPlanInvalidInput
		}
		discountBps, discountCents = in.DiscountBps, in.DiscountCents
		if kind == PromoKindStripePercentOff {
			if discountCents != 0 || discountBps < 100 || discountBps > UnlimitedPromoMaxDiscountBps || discountBps%100 != 0 {
				return PromoCode{}, ErrPromoDiscountOutOfBounds
			}
			// Ensure even 1-seat monthly stays >= $2.00.
			probe := PromoCode{Kind: kind, AppliesTo: appliesTo, AllowedRails: allowedRails, DiscountBps: discountBps}
			if _, _, _, err := ComputeUnlimitedPromoDiscount(probe, UnlimitedModeMonthly, 1); err != nil {
				return PromoCode{}, err
			}
		} else if kind == PromoKindStripeAmountOff {
			if discountBps != 0 || discountCents <= 0 {
				return PromoCode{}, ErrPromoDiscountOutOfBounds
			}
			// Ensure 1-seat monthly stays <= 90% off and >= $2.00 net.
			probe := PromoCode{Kind: kind, AppliesTo: appliesTo, AllowedRails: allowedRails, DiscountCents: discountCents}
			if _, _, _, err := ComputeUnlimitedPromoDiscount(probe, UnlimitedModeMonthly, 1); err != nil {
				return PromoCode{}, err
			}
		} else {
			return PromoCode{}, ErrPromoIneligible
		}
	case PromoAppliesToPaygTopUp:
		if strings.TrimSpace(in.StripeCouponID) != "" || in.DiscountBps != 0 || in.DiscountCents != 0 {
			return PromoCode{}, ErrPlanInvalidInput
		}
		if in.MinDepositCredits < 0 || in.MaxBonusCredits < 0 {
			return PromoCode{}, ErrPlanInvalidInput
		}
		minDeposit = in.MinDepositCredits
		switch kind {
		case PromoKindBonusPercent:
			if in.BonusCredits != 0 || in.BonusBps <= 0 || in.BonusBps > PaygPromoMaxBonusBps || in.MaxBonusCredits <= 0 {
				return PromoCode{}, ErrPromoDiscountOutOfBounds
			}
			bonusBps = in.BonusBps
			maxBonus = in.MaxBonusCredits
		case PromoKindBonusFixed:
			if in.BonusBps != 0 || in.BonusCredits <= 0 || minDeposit <= 0 || in.BonusCredits > minDeposit {
				return PromoCode{}, ErrPromoDiscountOutOfBounds
			}
			bonusCredits = in.BonusCredits
			maxBonus = in.MaxBonusCredits
			if maxBonus == 0 {
				maxBonus = bonusCredits
			}
			if maxBonus < bonusCredits {
				return PromoCode{}, ErrPromoDiscountOutOfBounds
			}
		default:
			return PromoCode{}, ErrPromoIneligible
		}
	}
	if in.MaxRedemptionsTotal != nil && *in.MaxRedemptionsTotal <= 0 {
		return PromoCode{}, ErrPlanInvalidInput
	}
	maxPerAcct := int64(1)
	if in.MaxRedemptionsPerAccount != nil {
		if *in.MaxRedemptionsPerAccount < 1 {
			return PromoCode{}, ErrPlanInvalidInput
		}
		maxPerAcct = *in.MaxRedemptionsPerAccount
	}
	startsAt := strings.TrimSpace(in.StartsAtUTC)
	expiresAt := strings.TrimSpace(in.ExpiresAtUTC)
	var stTime, exTime time.Time
	if startsAt != "" {
		stTime, err = time.Parse(time.RFC3339, startsAt)
		if err != nil {
			return PromoCode{}, ErrPlanInvalidInput
		}
		startsAt = stTime.UTC().Format(promoTSFmt)
	}
	if expiresAt != "" {
		exTime, err = time.Parse(time.RFC3339, expiresAt)
		if err != nil {
			return PromoCode{}, ErrPlanInvalidInput
		}
		expiresAt = exTime.UTC().Format(promoTSFmt)
	}
	if startsAt != "" && expiresAt != "" && !exTime.After(stTime) {
		return PromoCode{}, ErrPlanInvalidInput
	}
	partnerCode := strings.ToLower(strings.TrimSpace(in.PartnerCode))
	if partnerCode != "" && !unlimitedReferralPattern.MatchString(partnerCode) {
		return PromoCode{}, ErrPlanInvalidInput
	}
	blockSelf := true
	if in.BlockPartnerSelfRedeem != nil && !*in.BlockPartnerSelfRedeem {
		blockSelf = false
	}
	active := true
	if in.Active != nil && !*in.Active {
		active = false
	}
	var maxTotalCopy *int64
	if in.MaxRedemptionsTotal != nil {
		v := *in.MaxRedemptionsTotal
		maxTotalCopy = &v
	}
	return PromoCode{
		Code:                     code,
		Kind:                     kind,
		AppliesTo:                appliesTo,
		AllowedRails:             allowedRails,
		DiscountBps:              discountBps,
		DiscountCents:            discountCents,
		BonusBps:                 bonusBps,
		BonusCredits:             bonusCredits,
		MinDepositCredits:        minDeposit,
		MaxBonusCredits:          maxBonus,
		MaxRedemptionsTotal:      maxTotalCopy,
		MaxRedemptionsPerAccount: maxPerAcct,
		StartsAtUTC:              startsAt,
		ExpiresAtUTC:             expiresAt,
		FirstPurchaseOnly:        in.FirstPurchaseOnly,
		StripeCouponID:           couponID,
		PartnerCode:              partnerCode,
		BlockPartnerSelfRedeem:   blockSelf,
		Active:                   active,
	}, nil
}

// CreatePromoCode creates a new Unlimited Stripe or PAYG crypto promo code definition.
func (s *Store) CreatePromoCode(ctx context.Context, in CreatePromoCodeInput, now time.Time) (PromoCode, error) {
	v, err := ValidateCreatePromoCodeInput(in)
	if err != nil {
		return PromoCode{}, err
	}
	blockSelf := 0
	if v.BlockPartnerSelfRedeem {
		blockSelf = 1
	}
	active := 0
	if v.Active {
		active = 1
	}
	firstOnly := 0
	if v.FirstPurchaseOnly {
		firstOnly = 1
	}
	var maxTotalArg any
	if v.MaxRedemptionsTotal != nil {
		maxTotalArg = *v.MaxRedemptionsTotal
	}
	nowStr := utcNow(now).Format(promoTSFmt)
	var out PromoCode
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `INSERT INTO promo_codes (code, kind, applies_to, allowed_rails, discount_bps, discount_cents, bonus_bps, bonus_credits, min_deposit_credits, max_bonus_credits, max_redemptions_total, max_redemptions_per_account, starts_at_utc, expires_at_utc, first_purchase_only, stripe_coupon_id, partner_code, block_partner_self_redeem, active, created_at_utc, updated_at_utc) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			v.Code, v.Kind, v.AppliesTo, v.AllowedRails, v.DiscountBps, v.DiscountCents, v.BonusBps, v.BonusCredits, v.MinDepositCredits, v.MaxBonusCredits, maxTotalArg, v.MaxRedemptionsPerAccount, v.StartsAtUTC, v.ExpiresAtUTC, firstOnly, v.StripeCouponID, v.PartnerCode, blockSelf, active, nowStr, nowStr)
		if err != nil {
			if isSQLiteUniqueConstraint(err) {
				return ErrPromoDuplicate
			}
			return fmt.Errorf("promo: create: %w", err)
		}
		p, _, err := getPromoCodeTx(ctx, conn, v.Code)
		if err != nil {
			return err
		}
		out = p
		return nil
	})
	return out, err
}

// SetPromoCodeActive enables or disables a promo code.
func (s *Store) SetPromoCodeActive(ctx context.Context, code string, active bool, now time.Time) (PromoCode, error) {
	norm := NormalizePromoCode(code)
	if !PromoCodePattern.MatchString(norm) {
		return PromoCode{}, ErrPromoInvalid
	}
	act := 0
	if active {
		act = 1
	}
	nowStr := utcNow(now).Format(promoTSFmt)
	var out PromoCode
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `UPDATE promo_codes SET active = ?, updated_at_utc = ? WHERE code = ?`, act, nowStr, norm)
		if err != nil {
			return fmt.Errorf("promo: set active: %w", err)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return ErrPromoInvalid
		}
		p, _, err := getPromoCodeTx(ctx, conn, norm)
		if err != nil {
			return err
		}
		out = p
		return nil
	})
	return out, err
}

// ListPromoCodes returns all promo codes ordered newest first.
func (s *Store) ListPromoCodes(ctx context.Context) ([]PromoCode, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+promoCodeSelectCols+` FROM promo_codes ORDER BY created_at_utc DESC, code ASC`)
	if err != nil {
		return nil, fmt.Errorf("promo: list: %w", err)
	}
	defer rows.Close()
	out := []PromoCode{}
	for rows.Next() {
		p, err := scanPromoCode(rows)
		if err != nil {
			return nil, fmt.Errorf("promo: list scan: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetPromoCodeReport returns per-code redemption and revenue metrics.
// Refunded ('voided') and disputed ('clawed_back') rows are excluded from revenue
// sums and redemptions while reported in their own counts.
func (s *Store) GetPromoCodeReport(ctx context.Context, now time.Time) ([]PromoCodeReportRow, error) {
	nowStr := utcNow(now).Format(promoTSFmt)
	rows, err := s.db.QueryContext(ctx, `
SELECT
    p.code,
    p.kind,
    p.active,
    COALESCE(SUM(CASE WHEN r.status = 'redeemed' THEN 1 ELSE 0 END), 0) AS redemptions,
    COALESCE(SUM(CASE WHEN r.status = 'reserved' AND r.expires_at_utc > ? THEN 1 ELSE 0 END), 0) AS reserved,
    COALESCE(SUM(CASE WHEN r.status = 'voided' THEN 1 ELSE 0 END), 0) AS voided,
    COALESCE(SUM(CASE WHEN r.status = 'clawed_back' THEN 1 ELSE 0 END), 0) AS clawed_back,
    COALESCE(SUM(CASE WHEN r.status = 'redeemed' THEN r.subtotal_cents ELSE 0 END), 0) AS gross_cents,
    COALESCE(SUM(CASE WHEN r.status = 'redeemed' THEN r.discount_cents ELSE 0 END), 0) AS discount_cents,
    COALESCE(SUM(CASE WHEN r.status = 'redeemed' THEN r.net_cents ELSE 0 END), 0) AS net_cash_cents,
    COALESCE(SUM(CASE WHEN r.status = 'redeemed' THEN r.bonus_credits ELSE 0 END), 0) AS bonus_credits,
    COALESCE((SELECT SUM(g.bonus_credits) FROM pending_promo_grants g WHERE g.promo_code = p.code AND g.status = 'pending'), 0) AS pending_unlock_credits,
    MAX(COALESCE((SELECT SUM(c.clawed_back_promo_credits + c.charged_to_owed_credits) FROM promo_credit_clawbacks c WHERE c.promo_code = p.code), 0) - COALESCE((SELECT SUM(rv.restored_promo_credits + rv.restored_owed_credits) FROM promo_credit_clawback_reversals rv WHERE rv.promo_code = p.code), 0), 0) AS clawed_back_credits
FROM promo_codes p
LEFT JOIN promo_redemptions r ON r.promo_code = p.code
GROUP BY p.code, p.kind, p.active
ORDER BY p.created_at_utc DESC, p.code ASC`, nowStr)
	if err != nil {
		return nil, fmt.Errorf("promo: report: %w", err)
	}
	defer rows.Close()
	out := []PromoCodeReportRow{}
	for rows.Next() {
		var row PromoCodeReportRow
		var active int
		if err := rows.Scan(&row.Code, &row.Kind, &active, &row.Redemptions, &row.Reserved, &row.Voided, &row.ClawedBack, &row.GrossCents, &row.DiscountCents, &row.NetCashCents, &row.BonusCredits, &row.PendingUnlockCredits, &row.ClawedBackCredits); err != nil {
			return nil, fmt.Errorf("promo: report scan: %w", err)
		}
		row.Active = active != 0
		out = append(out, row)
	}
	return out, rows.Err()
}
