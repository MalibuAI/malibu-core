package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

const cryptoHeadroomSchema = `
CREATE TABLE IF NOT EXISTS prepaid_crypto_headroom (
	account_id TEXT PRIMARY KEY,
	remaining_credits INTEGER NOT NULL DEFAULT 0 CHECK(remaining_credits >= 0)
);`

func (s *Store) ensureCryptoHeadroomTables(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, cryptoHeadroomSchema); err != nil {
		return fmt.Errorf("billing: ensure prepaid_crypto_headroom: %w", err)
	}
	return nil
}

// cryptoAttribution carries the two account-history sums used to cap how much
// settled spend may be attributed to crypto deposits (affiliate commission and
// supplier earnings): credited non-Stripe deposits, and spend already
// attributed to affiliates or suppliers.
type cryptoAttribution struct {
	cryptoPaid     int64
	alreadyAttribs int64
}

// ensureCryptoHeadroomRowTx loads the account's persisted unspent crypto pool
// (creating and lazily seeding it from pre-migration balances on first access).
//
// Once the prepaid_crypto_headroom row exists, the seed inputs (Stripe deposit
// flag and full prepaid balance, which re-sums the account's charge history)
// are not needed, so they are only read on the seeding path. needAttribution
// asks for the attribution sums; attr is filled on every path when it is set
// and is always zero when it is not.
func ensureCryptoHeadroomRowTx(ctx context.Context, conn *sql.Conn, accountID string, excludedNewCryptoCredits, currentChargeAlreadyInSpent int64, needAttribution bool) (remaining int64, attr cryptoAttribution, err error) {
	err = conn.QueryRowContext(ctx, `SELECT remaining_credits FROM prepaid_crypto_headroom WHERE account_id = ?`, accountID).Scan(&remaining)
	if err == nil {
		if needAttribution {
			if attr, err = cryptoAttributionTx(ctx, conn, accountID); err != nil {
				return 0, cryptoAttribution{}, err
			}
		}
		return remaining, attr, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, cryptoAttribution{}, fmt.Errorf("billing: lookup crypto headroom: %w", err)
	}
	_, bal, cryptoPaid, alreadyAttribs, err := cryptoHeadroomQueryTx(ctx, conn, accountID)
	if err != nil {
		return 0, cryptoAttribution{}, err
	}
	if needAttribution {
		attr = cryptoAttribution{cryptoPaid: cryptoPaid, alreadyAttribs: alreadyAttribs}
	}
	seed := cryptoHeadroomSeed(cryptoPaid, bal.SpentCredits, alreadyAttribs, excludedNewCryptoCredits, currentChargeAlreadyInSpent)
	if _, err := conn.ExecContext(ctx, `
INSERT INTO prepaid_crypto_headroom (account_id, remaining_credits) VALUES (?, ?)
ON CONFLICT(account_id) DO NOTHING`, accountID, seed); err != nil {
		return 0, cryptoAttribution{}, fmt.Errorf("billing: seed crypto headroom: %w", err)
	}
	if err := conn.QueryRowContext(ctx, `SELECT remaining_credits FROM prepaid_crypto_headroom WHERE account_id = ?`, accountID).Scan(&remaining); err != nil {
		return 0, cryptoAttribution{}, fmt.Errorf("billing: reload seeded crypto headroom: %w", err)
	}
	return remaining, attr, nil
}

// cryptoHeadroomSeed is the one formula for an account's unspent crypto
// headroom derived from history: credited non-Stripe deposits (less a deposit
// being credited right now) minus the larger of prior prepaid spend (less a
// charge already counted in spent) and spend already attributed to affiliates
// or suppliers, floored at zero.
func cryptoHeadroomSeed(cryptoPaid, spentCredits, alreadyAttribs, excludedNewCryptoCredits, currentChargeAlreadyInSpent int64) int64 {
	priorCrypto := max(cryptoPaid-excludedNewCryptoCredits, 0)
	priorSpent := max(spentCredits-currentChargeAlreadyInSpent, 0)
	priorConsumed := max(priorSpent, alreadyAttribs)
	return max(priorCrypto-priorConsumed, 0)
}

// creditCryptoHeadroomTx adds a confirmed non-Stripe crypto deposit to unspent crypto headroom.
// Stripe card deposits MUST NOT call this helper.
func creditCryptoHeadroomTx(ctx context.Context, conn *sql.Conn, accountID string, amountCredits int64) error {
	if amountCredits <= 0 {
		return nil
	}
	if _, _, err := ensureCryptoHeadroomRowTx(ctx, conn, accountID, amountCredits, 0, false); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_crypto_headroom
   SET remaining_credits = remaining_credits + ?
 WHERE account_id = ?`, amountCredits, accountID); err != nil {
		return fmt.Errorf("billing: credit crypto headroom: %w", err)
	}
	return nil
}

// reservedCryptoOnlyMediaHoldsTx returns total active prepaid media holds
// marked crypto_only = 1 for accountID so non-crypto settlements never drain
// prepaid_crypto_headroom needed to settle those in-flight holds.
func reservedCryptoOnlyMediaHoldsTx(ctx context.Context, q allowanceDB, accountID string) (int64, error) {
	var reserved int64
	if err := q.QueryRowContext(ctx, `
SELECT COALESCE(SUM(bound_credits), 0)
  FROM media_holds
 WHERE account_id = ?
   AND funding = 'prepaid'
   AND status = 'active'
   AND crypto_only = 1`, accountID).Scan(&reserved); err != nil {
		return 0, fmt.Errorf("billing: reserved crypto media holds: %w", err)
	}
	return reserved, nil
}

// debitCryptoHeadroomTx atomically consumes up to usdcSpend from unspent,
// unreserved crypto headroom once per settled non-promo USDC charge inside the
// caller's write transaction, so prior Stripe-funded spend before a later
// crypto deposit never exhausts the new crypto pool and active crypto_only
// holds cannot be drained by concurrent non-crypto settlements.
func debitCryptoHeadroomTx(ctx context.Context, conn *sql.Conn, accountID string, usdcSpend int64) (int64, error) {
	_, eligible, err := debitCryptoHeadroomSplitTx(ctx, conn, accountID, usdcSpend)
	return eligible, err
}

// debitCryptoHeadroomSplitTx is debitCryptoHeadroomTx that also returns the
// crypto consumed. The rest of usdcSpend was not paid from crypto deposits.
func debitCryptoHeadroomSplitTx(ctx context.Context, conn *sql.Conn, accountID string, usdcSpend int64) (consumed, eligible int64, err error) {
	if usdcSpend <= 0 {
		return 0, 0, nil
	}
	remaining, attr, err := ensureCryptoHeadroomRowTx(ctx, conn, accountID, 0, usdcSpend, true)
	if err != nil {
		return 0, 0, err
	}
	reserved, err := reservedCryptoOnlyHoldsTx(ctx, conn, accountID)
	if err != nil {
		return 0, 0, err
	}
	unreservedRemaining := max(remaining-reserved, 0)
	consumed = min(unreservedRemaining, usdcSpend)
	if consumed > 0 {
		if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_crypto_headroom
   SET remaining_credits = MAX(remaining_credits - ?, 0)
 WHERE account_id = ?`, consumed, accountID); err != nil {
			return 0, 0, fmt.Errorf("billing: debit crypto headroom: %w", err)
		}
	}
	attribRemaining := max(attr.cryptoPaid-attr.alreadyAttribs-reserved, 0)
	return consumed, min(consumed, attribRemaining), nil
}
