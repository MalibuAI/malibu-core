package billing

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

const (
	// PromoKindBonusPercent grants a percentage bonus credit on qualifying PAYG deposits.
	PromoKindBonusPercent = "bonus_percent"
	// PromoKindBonusFixed grants a fixed bonus credit on qualifying PAYG deposits.
	PromoKindBonusFixed = "bonus_fixed"

	// PromoAppliesToPaygTopUp restricts a promo code to PAYG balance top-ups.
	PromoAppliesToPaygTopUp = "payg_topup"

	// PromoRailBaseUSDC is the canonical Base HD USDC deposit rail identifier.
	PromoRailBaseUSDC = "base_usdc"
	// PromoRailTronTRC20 is the canonical Tron TRC-20 USDT deposit rail identifier.
	PromoRailTronTRC20 = "tron_trc20"

	// DefaultCryptoPromoClaimTTL is the lifetime of an anchored crypto promo claim.
	DefaultCryptoPromoClaimTTL = 24 * time.Hour
	// CryptoPromoClaimGraceWindow allows confirmations slightly past claim TTL.
	CryptoPromoClaimGraceWindow = 15 * time.Minute

	// PaygPromoMaxBonusBps caps percentage bonuses at 100% of deposit.
	PaygPromoMaxBonusBps int64 = 10000

	// promoCreditSourcePromoCode is the promo_credit_events.source value for PAYG promo bonuses.
	promoCreditSourcePromoCode = "promo_code"
)

var (
	// ErrPromoMinDepositNotMet indicates the deposit is below min_deposit_credits.
	ErrPromoMinDepositNotMet = errors.New("promo: deposit below minimum required for this code")
	// ErrPromoClaimNotFound indicates no matching pending crypto promo claim exists.
	ErrPromoClaimNotFound = errors.New("promo: pending claim not found")
)

const promoCryptoClaimsDDL = `
CREATE TABLE IF NOT EXISTS promo_crypto_claims (
    claim_id TEXT PRIMARY KEY,
    account_id TEXT NOT NULL,
    promo_code TEXT NOT NULL REFERENCES promo_codes(code),
    rail TEXT NOT NULL CHECK(rail IN ('base_usdc','tron_trc20')),
    base_from_block INTEGER NOT NULL DEFAULT 0,
    tron_created_at_ms INTEGER NOT NULL DEFAULT 0,
    min_deposit_credits INTEGER NOT NULL DEFAULT 0,
    status TEXT NOT NULL CHECK(status IN ('pending','redeemed','expired','cancelled','superseded_by_referral')),
    tx_hash TEXT NOT NULL DEFAULT '',
    bonus_credits INTEGER NOT NULL DEFAULT 0,
    created_at_utc TEXT NOT NULL,
    expires_at_utc TEXT NOT NULL,
    updated_at_utc TEXT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_promo_crypto_claims_active ON promo_crypto_claims(account_id, rail) WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS idx_promo_crypto_claims_acct ON promo_crypto_claims(account_id, created_at_utc);
CREATE INDEX IF NOT EXISTS idx_promo_crypto_claims_code ON promo_crypto_claims(promo_code, status);
`

var paygPromoSchemaWidenings = []schemaCheckWidening{
	{
		table: "promo_codes",
		from:  "CHECK(kind IN ('stripe_percent_off','stripe_amount_off'))",
		to:    "CHECK(kind IN ('stripe_percent_off','stripe_amount_off','bonus_percent','bonus_fixed'))",
	},
	{
		table: "promo_codes",
		from:  "CHECK(applies_to IN ('unlimited'))",
		to:    "CHECK(applies_to IN ('unlimited','payg_topup'))",
	},
	{
		table: "promo_redemptions",
		from:  "CHECK(status IN ('reserved','redeemed','released','voided','clawed_back'))",
		to:    "CHECK(status IN ('reserved','redeemed','released','voided','clawed_back','superseded_by_referral'))",
	},
}

// PaygPromoValidationResult is returned by ValidatePaygPromo.
type PaygPromoValidationResult struct {
	Code              string `json:"code"`
	Kind              string `json:"kind"`
	AppliesTo         string `json:"applies_to"`
	Rail              string `json:"rail"`
	DepositCredits    int64  `json:"deposit_credits"`
	BonusCredits      int64  `json:"bonus_credits"`
	BonusBps          int64  `json:"bonus_bps,omitempty"`
	MinDepositCredits int64  `json:"min_deposit_credits"`
	MaxBonusCredits   int64  `json:"max_bonus_credits"`
}

// PromoCryptoClaim represents an anchored PAYG crypto promo claim.
type PromoCryptoClaim struct {
	ClaimID           string `json:"claim_id"`
	AccountID         string `json:"account_id"`
	PromoCode         string `json:"promo_code"`
	Rail              string `json:"rail"`
	BaseFromBlock     uint64 `json:"base_from_block,omitempty"`
	TronCreatedAtMs   int64  `json:"tron_created_at_ms,omitempty"`
	MinDepositCredits int64  `json:"min_deposit_credits"`
	Kind              string `json:"kind,omitempty"`
	BonusBps          int64  `json:"bonus_bps,omitempty"`
	PromoBonusCredits int64  `json:"promo_bonus_credits,omitempty"`
	MaxBonusCredits   int64  `json:"max_bonus_credits,omitempty"`
	Status            string `json:"status"`
	TxHash            string `json:"tx_hash,omitempty"`
	BonusCredits      int64  `json:"bonus_credits,omitempty"`
	CreatedAtUTC      string `json:"created_at_utc"`
	ExpiresAtUTC      string `json:"expires_at_utc"`
	UpdatedAtUTC      string `json:"updated_at_utc"`
}

func (s *Store) ensurePaygPromoSchema(ctx context.Context) error {
	// Additive columns on promo_codes and promo_redemptions for pre-existing Phase 1 DBs.
	addCols := []struct{ table, name, ddl string }{
		{"promo_codes", "bonus_bps", `ALTER TABLE promo_codes ADD COLUMN bonus_bps INTEGER NOT NULL DEFAULT 0`},
		{"promo_codes", "bonus_credits", `ALTER TABLE promo_codes ADD COLUMN bonus_credits INTEGER NOT NULL DEFAULT 0`},
		{"promo_codes", "min_deposit_credits", `ALTER TABLE promo_codes ADD COLUMN min_deposit_credits INTEGER NOT NULL DEFAULT 0`},
		{"promo_codes", "max_bonus_credits", `ALTER TABLE promo_codes ADD COLUMN max_bonus_credits INTEGER NOT NULL DEFAULT 0`},
		{"promo_redemptions", "bonus_credits", `ALTER TABLE promo_redemptions ADD COLUMN bonus_credits INTEGER NOT NULL DEFAULT 0`},
	}
	for _, c := range addCols {
		exists, err := s.columnExists(ctx, c.table, c.name)
		if err != nil {
			return err
		}
		if exists {
			continue
		}
		if err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
			has, err := hasRow(ctx, conn, "chk "+c.table+"."+c.name, `SELECT EXISTS(SELECT 1 FROM pragma_table_info('`+c.table+`') WHERE name=?)`, c.name)
			if err != nil || has {
				return err
			}
			_, err = conn.ExecContext(ctx, c.ddl)
			return err
		}); err != nil {
			return fmt.Errorf("promo payg: add %s.%s: %w", c.table, c.name, err)
		}
	}
	// Widen CHECK constraints without copying tables or bumping compat floor prematurely.
	if err := s.widenSchemaChecks(ctx, paygPromoSchemaWidenings, 0); err != nil {
		return fmt.Errorf("promo payg: widen checks: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, promoCryptoClaimsDDL); err != nil {
		return fmt.Errorf("promo payg: ensure crypto claims: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, promoStripePaygDDL); err != nil {
		return fmt.Errorf("promo payg: ensure stripe payg tables: %w", err)
	}
	return nil
}

func isCryptoPromoRail(rail string) bool {
	return rail == PromoRailBaseUSDC || rail == PromoRailTronTRC20
}

func isPaygPromoRail(rail string) bool {
	return isCryptoPromoRail(rail) || rail == PromoRailStripeCard
}

func normalizeAllowedRailsStrict(raw string, appliesTo string) (string, error) {
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		if appliesTo == PromoAppliesToUnlimited {
			return PromoRailStripeCard, nil
		}
		// stripe_card is opt-in only for PAYG top-up promos (default crypto rails only).
		return PromoRailBaseUSDC + "," + PromoRailTronTRC20, nil
	}
	seen := map[string]bool{}
	out := []string{}
	for _, part := range strings.Split(raw, ",") {
		tok := strings.TrimSpace(part)
		if tok == "" {
			return "", ErrPromoIneligible
		}
		switch appliesTo {
		case PromoAppliesToUnlimited:
			if tok != PromoRailStripeCard {
				return "", ErrPromoIneligible
			}
		case PromoAppliesToPaygTopUp:
			if !isPaygPromoRail(tok) {
				return "", ErrPromoIneligible
			}
		default:
			return "", ErrPromoIneligible
		}
		if !seen[tok] {
			seen[tok] = true
			out = append(out, tok)
		}
	}
	if len(out) == 0 {
		return "", ErrPromoIneligible
	}
	return strings.Join(out, ","), nil
}

// ComputePaygPromoBonus returns the bonus credits granted for a qualifying deposit
// on a PAYG rail, enforcing min_deposit_credits and max_bonus_credits caps.
func ComputePaygPromoBonus(p PromoCode, rail string, depositCredits int64) (int64, error) {
	rail = strings.ToLower(strings.TrimSpace(rail))
	if p.AppliesTo != PromoAppliesToPaygTopUp || !isPaygPromoRail(rail) || !promoRailAllowed(p.AllowedRails, rail) {
		return 0, ErrPromoIneligible
	}
	if depositCredits <= 0 {
		return 0, ErrPlanInvalidInput
	}
	if p.MinDepositCredits > 0 && depositCredits < p.MinDepositCredits {
		return 0, ErrPromoMinDepositNotMet
	}
	var bonus int64
	switch p.Kind {
	case PromoKindBonusPercent:
		if p.BonusBps <= 0 || p.BonusBps > PaygPromoMaxBonusBps || p.MaxBonusCredits <= 0 {
			return 0, ErrPromoDiscountOutOfBounds
		}
		bonus = mulDivInt64(depositCredits, p.BonusBps, 10_000)
		if bonus > p.MaxBonusCredits {
			bonus = p.MaxBonusCredits
		}
	case PromoKindBonusFixed:
		if p.BonusCredits <= 0 || p.MaxBonusCredits <= 0 {
			return 0, ErrPromoDiscountOutOfBounds
		}
		bonus = min(p.BonusCredits, p.MaxBonusCredits)
	default:
		return 0, ErrPromoIneligible
	}
	if bonus <= 0 {
		return 0, ErrPromoDiscountOutOfBounds
	}
	return bonus, nil
}

func checkPaygPromoEligibilityTx(ctx context.Context, q allowanceDB, accountID, rawCode, rail string, depositCredits int64, now time.Time) (PromoCode, int64, error) {
	rail = strings.ToLower(strings.TrimSpace(rail))
	if !isPaygPromoRail(rail) {
		return PromoCode{}, 0, ErrPromoIneligible
	}
	p, found, err := getPromoCodeTx(ctx, q, rawCode)
	if err != nil {
		return PromoCode{}, 0, err
	}
	if !found {
		return PromoCode{}, 0, ErrPromoInvalid
	}
	if err := promoWindowErr(p, now); err != nil {
		return PromoCode{}, 0, err
	}
	if p.AppliesTo != PromoAppliesToPaygTopUp || !promoRailAllowed(p.AllowedRails, rail) {
		return PromoCode{}, 0, ErrPromoIneligible
	}
	var bonus int64
	if depositCredits > 0 {
		bonus, err = ComputePaygPromoBonus(p, rail, depositCredits)
		if err != nil {
			return PromoCode{}, 0, err
		}
	}
	if p.FirstPurchaseOnly {
		prior, err := hasPriorPurchaseTx(ctx, q, accountID)
		if err != nil {
			return PromoCode{}, 0, err
		}
		if prior {
			return PromoCode{}, 0, ErrPromoFirstPurchaseOnly
		}
	}
	if err := checkPromoPartnerSelfRedeemTx(ctx, q, p, accountID, ""); err != nil {
		return PromoCode{}, 0, err
	}
	totalUsed, acctUsed, err := countPromoUsageTx(ctx, q, p.Code, accountID, now, rail == PromoRailStripeCard)
	if err != nil {
		return PromoCode{}, 0, err
	}
	if acctUsed >= p.MaxRedemptionsPerAccount {
		return PromoCode{}, 0, ErrPromoUsedUp
	}
	if p.MaxRedemptionsTotal != nil && totalUsed >= *p.MaxRedemptionsTotal {
		return PromoCode{}, 0, ErrPromoUsedUp
	}
	return p, bonus, nil
}

// ValidatePaygPromo checks buyer eligibility for a PAYG crypto promo code.
// Passing depositCredits == 0 previews eligibility and promo parameters without
// computing a concrete bonus amount.
func (s *Store) ValidatePaygPromo(ctx context.Context, accountID, code, rail string, depositCredits int64, now time.Time) (PaygPromoValidationResult, error) {
	accountID = unlimTrim(accountID)
	if !unlimitedAccountIDPattern.MatchString(accountID) || depositCredits < 0 {
		return PaygPromoValidationResult{}, ErrPlanInvalidInput
	}
	now = utcNow(now)
	p, bonus, err := checkPaygPromoEligibilityTx(ctx, s.db, accountID, code, rail, depositCredits, now)
	if err != nil {
		return PaygPromoValidationResult{}, err
	}
	return PaygPromoValidationResult{
		Code:              p.Code,
		Kind:              p.Kind,
		AppliesTo:         p.AppliesTo,
		Rail:              strings.ToLower(strings.TrimSpace(rail)),
		DepositCredits:    depositCredits,
		BonusCredits:      bonus,
		BonusBps:          p.BonusBps,
		MinDepositCredits: p.MinDepositCredits,
		MaxBonusCredits:   p.MaxBonusCredits,
	}, nil
}

func newPromoClaimID() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("promo claim id: %w", err)
	}
	return "pclaim_" + hex.EncodeToString(b[:]), nil
}

// CreateCryptoPromoClaim anchors a pending PAYG promo claim to the current
// chain height (base_usdc) or timestamp (tron_trc20). Pending claims do not
// reserve against max_redemptions_total; caps are enforced atomically at deposit settlement.
func (s *Store) CreateCryptoPromoClaim(ctx context.Context, accountID, code, rail string, baseFromBlock uint64, tronCreatedAtMs int64, ttl time.Duration, now time.Time) (PromoCryptoClaim, error) {
	accountID = unlimTrim(accountID)
	rail = strings.ToLower(strings.TrimSpace(rail))
	if !unlimitedAccountIDPattern.MatchString(accountID) {
		return PromoCryptoClaim{}, ErrPlanInvalidInput
	}
	if rail == PromoRailBaseUSDC {
		if baseFromBlock == 0 || baseFromBlock > math.MaxInt64 {
			return PromoCryptoClaim{}, ErrPlanInvalidInput
		}
		tronCreatedAtMs = 0
	} else if rail == PromoRailTronTRC20 {
		if tronCreatedAtMs <= 0 {
			return PromoCryptoClaim{}, ErrPlanInvalidInput
		}
		baseFromBlock = 0
	} else {
		return PromoCryptoClaim{}, ErrPromoIneligible
	}
	if ttl <= 0 {
		ttl = DefaultCryptoPromoClaimTTL
	}
	now = utcNow(now)
	nowStr := now.Format(promoTSFmt)
	expStr := now.Add(ttl).Format(promoTSFmt)
	norm := NormalizePromoCode(code)
	if !PromoCodePattern.MatchString(norm) {
		return PromoCryptoClaim{}, ErrPromoInvalid
	}

	var out PromoCryptoClaim
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		// Expire stale pending claims for (account_id, rail) first.
		if _, err := conn.ExecContext(ctx, `UPDATE promo_crypto_claims SET status = 'expired', updated_at_utc = ? WHERE account_id = ? AND rail = ? AND status = 'pending' AND expires_at_utc <= ?`,
			nowStr, accountID, rail, nowStr); err != nil {
			return fmt.Errorf("promo claim: expire stale: %w", err)
		}
		p, _, err := checkPaygPromoEligibilityTx(ctx, conn, accountID, norm, rail, 0, now)
		if err != nil {
			return err
		}
		claimExp := now.Add(ttl)
		if p.ExpiresAtUTC != "" {
			if pExp, parseErr := time.Parse(time.RFC3339, p.ExpiresAtUTC); parseErr == nil && pExp.Before(claimExp) {
				claimExp = pExp
			}
		}
		expStr = claimExp.Format(promoTSFmt)
		// Idempotent replay: return existing pending claim with its original anchor.
		var cur PromoCryptoClaim
		var curBase int64
		qErr := conn.QueryRowContext(ctx, `SELECT claim_id, account_id, promo_code, rail, base_from_block, tron_created_at_ms, min_deposit_credits, status, tx_hash, bonus_credits, created_at_utc, expires_at_utc, updated_at_utc
			FROM promo_crypto_claims
			WHERE account_id = ? AND rail = ? AND status = 'pending'`, accountID, rail).
			Scan(&cur.ClaimID, &cur.AccountID, &cur.PromoCode, &cur.Rail, &curBase, &cur.TronCreatedAtMs, &cur.MinDepositCredits, &cur.Status, &cur.TxHash, &cur.BonusCredits, &cur.CreatedAtUTC, &cur.ExpiresAtUTC, &cur.UpdatedAtUTC)
		if qErr == nil {
			cur.BaseFromBlock = uint64(max(curBase, 0))
			cur.Kind = p.Kind
			cur.BonusBps = p.BonusBps
			cur.PromoBonusCredits = p.BonusCredits
			cur.MaxBonusCredits = p.MaxBonusCredits
			if cur.PromoCode == p.Code {
				out = cur
				return nil
			}
			// Replace pending claim for a different promo code on the same rail.
			if _, err := conn.ExecContext(ctx, `UPDATE promo_crypto_claims SET status = 'cancelled', updated_at_utc = ? WHERE claim_id = ? AND status = 'pending'`, nowStr, cur.ClaimID); err != nil {
				return fmt.Errorf("promo claim: cancel prior: %w", err)
			}
		} else if !errors.Is(qErr, sql.ErrNoRows) {
			return fmt.Errorf("promo claim: lookup pending: %w", qErr)
		}
		claimID, err := newPromoClaimID()
		if err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO promo_crypto_claims (claim_id, account_id, promo_code, rail, base_from_block, tron_created_at_ms, min_deposit_credits, status, created_at_utc, expires_at_utc, updated_at_utc) VALUES (?,?,?,?,?,?,?, 'pending', ?,?,?)`,
			claimID, accountID, p.Code, rail, int64(baseFromBlock), tronCreatedAtMs, p.MinDepositCredits, nowStr, expStr, nowStr); err != nil {
			return fmt.Errorf("promo claim: insert: %w", err)
		}
		out = PromoCryptoClaim{
			ClaimID:           claimID,
			AccountID:         accountID,
			PromoCode:         p.Code,
			Rail:              rail,
			BaseFromBlock:     baseFromBlock,
			TronCreatedAtMs:   tronCreatedAtMs,
			MinDepositCredits: p.MinDepositCredits,
			Kind:              p.Kind,
			BonusBps:          p.BonusBps,
			PromoBonusCredits: p.BonusCredits,
			MaxBonusCredits:   p.MaxBonusCredits,
			Status:            "pending",
			CreatedAtUTC:      nowStr,
			ExpiresAtUTC:      expStr,
			UpdatedAtUTC:      nowStr,
		}
		return nil
	})
	return out, err
}

// ListActiveCryptoPromoClaims returns unexpired pending crypto promo claims for an account.
func (s *Store) ListActiveCryptoPromoClaims(ctx context.Context, accountID string, now time.Time) ([]PromoCryptoClaim, error) {
	accountID = unlimTrim(accountID)
	if !unlimitedAccountIDPattern.MatchString(accountID) {
		return nil, ErrPlanInvalidInput
	}
	nowStr := utcNow(now).Format(promoTSFmt)
	rows, err := s.db.QueryContext(ctx, `
SELECT c.claim_id, c.account_id, c.promo_code, c.rail, c.base_from_block, c.tron_created_at_ms,
       c.min_deposit_credits, c.status, c.tx_hash, c.bonus_credits, c.created_at_utc, c.expires_at_utc, c.updated_at_utc,
       p.kind, p.bonus_bps, p.bonus_credits, p.max_bonus_credits
FROM promo_crypto_claims c
JOIN promo_codes p ON p.code = c.promo_code
WHERE c.account_id = ? AND c.status = 'pending' AND c.expires_at_utc > ? AND p.active = 1
ORDER BY c.created_at_utc DESC`, accountID, nowStr)
	if err != nil {
		return nil, fmt.Errorf("promo claim: list active: %w", err)
	}
	defer rows.Close()
	out := []PromoCryptoClaim{}
	for rows.Next() {
		var c PromoCryptoClaim
		var base int64
		if err := rows.Scan(&c.ClaimID, &c.AccountID, &c.PromoCode, &c.Rail, &base, &c.TronCreatedAtMs,
			&c.MinDepositCredits, &c.Status, &c.TxHash, &c.BonusCredits, &c.CreatedAtUTC, &c.ExpiresAtUTC, &c.UpdatedAtUTC,
			&c.Kind, &c.BonusBps, &c.PromoBonusCredits, &c.MaxBonusCredits); err != nil {
			return nil, fmt.Errorf("promo claim: list scan: %w", err)
		}
		c.BaseFromBlock = uint64(max(base, 0))
		out = append(out, c)
	}
	return out, rows.Err()
}

// CancelCryptoPromoClaim cancels a pending crypto promo claim owned by accountID.
func (s *Store) CancelCryptoPromoClaim(ctx context.Context, accountID, claimID string, now time.Time) error {
	accountID = unlimTrim(accountID)
	claimID = unlimTrim(claimID)
	if !unlimitedAccountIDPattern.MatchString(accountID) || claimID == "" {
		return ErrPlanInvalidInput
	}
	nowStr := utcNow(now).Format(promoTSFmt)
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `UPDATE promo_crypto_claims SET status = 'cancelled', updated_at_utc = ? WHERE claim_id = ? AND account_id = ? AND status = 'pending'`, nowStr, claimID, accountID)
		if err != nil {
			return fmt.Errorf("promo claim: cancel: %w", err)
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return ErrPromoClaimNotFound
		}
		return nil
	})
}

func checkPromoPartnerWalletSelfRedeemTx(ctx context.Context, conn *sql.Conn, p PromoCode, accountID, payerAddr string) error {
	if err := checkPromoPartnerSelfRedeemTx(ctx, conn, p, accountID, ""); err != nil {
		return err
	}
	if !p.BlockPartnerSelfRedeem || strings.TrimSpace(p.PartnerCode) == "" || strings.TrimSpace(payerAddr) == "" {
		return nil
	}
	partnerAcct, _, found, err := lookupPartnerAccountTx(ctx, conn, p.PartnerCode)
	if err != nil || !found {
		return err
	}
	refWallets, err := accountVerifiedWalletsTx(ctx, conn, partnerAcct)
	if err != nil {
		return err
	}
	if walletMatchesSet(refWallets, payerAddr) {
		return ErrPromoSelfRedeem
	}
	return nil
}

// settleCryptoDepositBonusesTx evaluates both an anchored crypto promo claim and
// referral first-deposit bonus inside the deposit's BEGIN IMMEDIATE transaction,
// enforcing D5: max(promoBonus, refBonus), never stacked.
func settleCryptoDepositBonusesTx(
	ctx context.Context,
	conn *sql.Conn,
	affCfg config.AffiliateConfig,
	accountID, rail, payer, txHashKey string,
	depositCredits int64,
	blockNumber uint64,
	blockTimestampMs int64,
	priorPurchase bool,
	now time.Time,
) (int64, error) {
	refBonus, hasRefAttr, err := previewReferralFirstDepositBonusTx(ctx, conn, affCfg, accountID, payer, depositCredits)
	if err != nil {
		return 0, err
	}

	nowStr := now.UTC().Format(promoTSFmt)
	var claimID, claimCode, claimExpStr string
	var claimBase, claimTronMs, claimMin int64
	hasClaim := false
	cErr := conn.QueryRowContext(ctx, `SELECT claim_id, promo_code, base_from_block, tron_created_at_ms, min_deposit_credits, expires_at_utc
		FROM promo_crypto_claims
		WHERE account_id = ? AND rail = ? AND status = 'pending'`, accountID, rail).
		Scan(&claimID, &claimCode, &claimBase, &claimTronMs, &claimMin, &claimExpStr)
	if cErr == nil {
		hasClaim = true
	} else if !errors.Is(cErr, sql.ErrNoRows) {
		return 0, fmt.Errorf("promo claim: settle lookup: %w", cErr)
	}

	var promo PromoCode
	var promoBonus int64
	if hasClaim {
		expTime, parseErr := time.Parse(time.RFC3339, claimExpStr)
		expired := false
		anchorOK := false
		if parseErr != nil {
			expired = true
		} else {
			graceEnd := expTime.Add(CryptoPromoClaimGraceWindow)
			switch rail {
			case PromoRailBaseUSDC:
				if now.After(graceEnd) {
					expired = true
				} else if blockNumber > uint64(max(claimBase, 0)) {
					anchorOK = true
				}
			case PromoRailTronTRC20:
				if blockTimestampMs > 0 {
					if blockTimestampMs > graceEnd.UnixMilli() {
						expired = true
					} else if blockTimestampMs > claimTronMs {
						anchorOK = true
					}
				} else if now.After(graceEnd) {
					expired = true
				}
			}
		}
		if expired {
			if _, err := conn.ExecContext(ctx, `UPDATE promo_crypto_claims SET status = 'expired', updated_at_utc = ? WHERE claim_id = ? AND status = 'pending'`, nowStr, claimID); err != nil {
				return 0, fmt.Errorf("promo claim: mark expired: %w", err)
			}
			hasClaim = false
		} else if anchorOK && depositCredits >= claimMin {
			p, found, err := getPromoCodeTx(ctx, conn, claimCode)
			if err != nil {
				return 0, err
			}
			eligible := found && p.Active && p.AppliesTo == PromoAppliesToPaygTopUp && promoRailAllowed(p.AllowedRails, rail)
			if eligible && p.StartsAtUTC != "" {
				st, parseErr := time.Parse(time.RFC3339, p.StartsAtUTC)
				if parseErr != nil || now.Before(st) {
					eligible = false
				}
			}
			if eligible && p.ExpiresAtUTC != "" {
				ex, parseErr := time.Parse(time.RFC3339, p.ExpiresAtUTC)
				if parseErr != nil {
					eligible = false
				} else {
					exGrace := ex.Add(CryptoPromoClaimGraceWindow)
					if rail == PromoRailTronTRC20 && blockTimestampMs > 0 {
						if blockTimestampMs > exGrace.UnixMilli() {
							eligible = false
						}
					} else if now.After(exGrace) {
						eligible = false
					}
				}
			}
			if eligible && p.FirstPurchaseOnly && priorPurchase {
				eligible = false
			}
			if eligible {
				if err := checkPromoPartnerWalletSelfRedeemTx(ctx, conn, p, accountID, payer); err != nil {
					if !errors.Is(err, ErrPromoSelfRedeem) {
						return 0, err
					}
					eligible = false
				}
			}
			if eligible {
				totalUsed, acctUsed, err := countPromoUsageTx(ctx, conn, p.Code, accountID, now, false)
				if err != nil {
					return 0, err
				}
				if acctUsed >= p.MaxRedemptionsPerAccount || (p.MaxRedemptionsTotal != nil && totalUsed >= *p.MaxRedemptionsTotal) {
					eligible = false
				}
			}
			if eligible {
				if b, err := ComputePaygPromoBonus(p, rail, depositCredits); err == nil && b > 0 {
					promo = p
					promoBonus = b
				}
			}
		}
	}

	// D5: award strictly max(promoBonus, refBonus), never stacked.
	if promoBonus > 0 && promoBonus >= refBonus {
		metaBytes, _ := json.Marshal(map[string]any{
			"promo_code":      promo.Code,
			"rail":            rail,
			"tx_hash":         txHashKey,
			"deposit_credits": depositCredits,
		})
		idemKey := "promo_crypto:" + rail + ":" + txHashKey
		added, err := grantPromoCreditsTx(ctx, conn, accountID, promoCreditSourcePromoCode, promoBonus, idemKey, string(metaBytes), now)
		if err != nil {
			return 0, err
		}
		if !added {
			return 0, nil
		}
		if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractPaygPromos); err != nil {
			return 0, fmt.Errorf("promo payg: compat floor: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `UPDATE promo_crypto_claims SET status = 'redeemed', tx_hash = ?, bonus_credits = ?, updated_at_utc = ? WHERE claim_id = ? AND status = 'pending'`,
			txHashKey, promoBonus, nowStr, claimID); err != nil {
			return 0, fmt.Errorf("promo claim: mark redeemed: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO promo_redemptions (promo_code, account_id, rail, applies_to, status, source_ref, bonus_credits, created_at_utc, updated_at_utc) VALUES (?,?,?,?, 'redeemed', ?,?,?,?)`,
			promo.Code, accountID, rail, PromoAppliesToPaygTopUp, txHashKey, promoBonus, nowStr, nowStr); err != nil {
			return 0, fmt.Errorf("promo payg: insert redemption: %w", err)
		}
		if hasRefAttr {
			if _, err := conn.ExecContext(ctx, `UPDATE affiliate_attributions SET first_deposit_bonus_granted = 1 WHERE referred_account_id = ?`, accountID); err != nil {
				return 0, fmt.Errorf("promo payg: mark ref bonus consumed: %w", err)
			}
		}
		// D5 vanity partner attribution: organic accounts only, strict first-touch.
		if !priorPurchase && strings.TrimSpace(promo.PartnerCode) != "" {
			if err := maybeAttributeVanityPartnerCryptoTx(ctx, conn, promo.PartnerCode, accountID, payer, now); err != nil {
				return 0, err
			}
		}
		return promoBonus, nil
	}

	if refBonus > 0 {
		grantedRef, err := maybeGrantReferralFirstDepositBonusTx(ctx, conn, affCfg, accountID, payer, depositCredits, now)
		if err != nil {
			return 0, err
		}
		if promoBonus > 0 && hasClaim && grantedRef > 0 {
			if _, err := conn.ExecContext(ctx, `UPDATE promo_crypto_claims SET status = 'superseded_by_referral', tx_hash = ?, updated_at_utc = ? WHERE claim_id = ? AND status = 'pending'`,
				txHashKey, nowStr, claimID); err != nil {
				return 0, fmt.Errorf("promo claim: mark superseded: %w", err)
			}
		}
		return grantedRef, nil
	}
	return 0, nil
}

func maybeAttributeVanityPartnerCryptoTx(ctx context.Context, conn *sql.Conn, partnerCode, buyerAcct, payerAddr string, now time.Time) error {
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
	if strings.TrimSpace(payerAddr) != "" {
		refWallets, err := accountVerifiedWalletsTx(ctx, conn, partnerAcct)
		if err != nil {
			return err
		}
		if walletMatchesSet(refWallets, payerAddr) {
			return nil
		}
	}
	var shareBps, termDays int64
	if err := conn.QueryRowContext(ctx, `SELECT unlimited_share_bps, attribution_term_days FROM partners WHERE code = ?`, code).Scan(&shareBps, &termDays); err != nil {
		return fmt.Errorf("promo payg: partner terms: %w", err)
	}
	attrAt := now.UTC().Format(promoTSFmt)
	expAt := now.UTC().AddDate(0, 0, int(termDays)).Format(promoTSFmt)
	if _, err := conn.ExecContext(ctx, `INSERT OR IGNORE INTO partner_attributions (account_id, partner_code, source, share_bps, attributed_at_utc, expires_at_utc, blocked_reason, created_at_utc) VALUES (?,?, 'checkout', ?,?,?, '', ?)`,
		buyerAcct, code, shareBps, attrAt, expAt, attrAt); err != nil {
		return fmt.Errorf("promo payg: insert partner attribution: %w", err)
	}
	return nil
}
