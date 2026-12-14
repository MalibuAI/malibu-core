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

// ensureCryptoHeadroomRowTx loads the account's persisted unspent crypto pool
// (creating and lazily seeding it from pre-migration balances on first access).
func ensureCryptoHeadroomRowTx(ctx context.Context, conn *sql.Conn, accountID string, excludedNewCryptoCredits, currentChargeAlreadyInSpent int64) (remaining int64, cryptoPaid int64, hasStripe bool, alreadyAttribs int64, bal PrepaidBalance, err error) {
	hasStripe, bal, cryptoPaid, alreadyAttribs, err = cryptoHeadroomQueryTx(ctx, conn, accountID)
	if err != nil {
		return 0, 0, false, 0, PrepaidBalance{}, err
	}
	err = conn.QueryRowContext(ctx, `SELECT remaining_credits FROM prepaid_crypto_headroom WHERE account_id = ?`, accountID).Scan(&remaining)
	if err == nil {
		return remaining, cryptoPaid, hasStripe, alreadyAttribs, bal, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, 0, false, 0, PrepaidBalance{}, fmt.Errorf("billing: lookup crypto headroom: %w", err)
	}
	priorCrypto := max(cryptoPaid-excludedNewCryptoCredits, 0)
	priorSpent := max(bal.SpentCredits-currentChargeAlreadyInSpent, 0)
	priorConsumed := max(priorSpent, alreadyAttribs)
	seed := max(priorCrypto-priorConsumed, 0)
	if _, err := conn.ExecContext(ctx, `
INSERT INTO prepaid_crypto_headroom (account_id, remaining_credits) VALUES (?, ?)
ON CONFLICT(account_id) DO NOTHING`, accountID, seed); err != nil {
		return 0, 0, false, 0, PrepaidBalance{}, fmt.Errorf("billing: seed crypto headroom: %w", err)
	}
	if err := conn.QueryRowContext(ctx, `SELECT remaining_credits FROM prepaid_crypto_headroom WHERE account_id = ?`, accountID).Scan(&remaining); err != nil {
		return 0, 0, false, 0, PrepaidBalance{}, fmt.Errorf("billing: reload seeded crypto headroom: %w", err)
	}
	return remaining, cryptoPaid, hasStripe, alreadyAttribs, bal, nil
}

// creditCryptoHeadroomTx adds a confirmed non-Stripe crypto deposit to unspent crypto headroom.
// Stripe card deposits MUST NOT call this helper.
func creditCryptoHeadroomTx(ctx context.Context, conn *sql.Conn, accountID string, amountCredits int64) error {
	if amountCredits <= 0 {
		return nil
	}
	if _, _, _, _, _, err := ensureCryptoHeadroomRowTx(ctx, conn, accountID, amountCredits, 0); err != nil {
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
	if usdcSpend <= 0 {
		return 0, nil
	}
	remaining, cryptoPaid, _, alreadyAttribs, _, err := ensureCryptoHeadroomRowTx(ctx, conn, accountID, 0, usdcSpend)
	if err != nil {
		return 0, err
	}
	reserved, err := reservedCryptoOnlyMediaHoldsTx(ctx, conn, accountID)
	if err != nil {
		return 0, err
	}
	unreservedRemaining := max(remaining-reserved, 0)
	consumed := min(unreservedRemaining, usdcSpend)
	if consumed > 0 {
		if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_crypto_headroom
   SET remaining_credits = MAX(remaining_credits - ?, 0)
 WHERE account_id = ?`, consumed, accountID); err != nil {
			return 0, fmt.Errorf("billing: debit crypto headroom: %w", err)
		}
	}
	attribRemaining := max(cryptoPaid-alreadyAttribs-reserved, 0)
	return min(consumed, attribRemaining), nil
}
