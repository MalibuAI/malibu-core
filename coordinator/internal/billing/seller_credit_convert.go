package billing

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// MinSellerCreditConvertCredits is the $0.01 minimum conversion (10,000 micro-USD).
	MinSellerCreditConvertCredits int64 = 10_000
	// SellerWalletAccountPrefix matches gateway/internal/sellermarket.SellerWalletAccountPrefix
	// for synthetic wallet-only SIWE seller accounts that have no buyer API key.
	SellerWalletAccountPrefix = "seller_wallet_"

	maxSellerConvertIdempotencyKeyLen = 128
)

var (
	ErrSellerCreditConvertRequiresConsole     = errors.New("seller_credit_convert_requires_console_account")
	ErrSellerCreditConvertMinimumNotMet       = errors.New("seller_credit_convert_minimum_not_met")
	ErrSellerCreditConvertIdempotencyConflict = errors.New("seller_credit_convert_idempotency_conflict")
)

// SellerCreditConversion is one immutable conversion of matured seller earnings
// into non-withdrawable, non-expiring buyer inference credits (SPEC-005 Appendix H.2).
type SellerCreditConversion struct {
	ConversionID    string `json:"conversion_id"`
	SellerAccountID string `json:"seller_account_id"`
	AmountCredits   int64  `json:"amount_credits"`
	PromoGrantID    string `json:"promo_grant_id"`
	IdempotencyKey  string `json:"idempotency_key"`
	CreatedAtUTC    string `json:"created_at_utc"`
}

func sellerCreditConversionDDL() []string {
	const q, idx, tr = `CREATE TABLE IF NOT EXISTS `, `CREATE INDEX IF NOT EXISTS `, `CREATE TRIGGER IF NOT EXISTS `
	return []string{
		q + `seller_credit_conversions (conversion_id TEXT PRIMARY KEY,seller_account_id TEXT NOT NULL,idempotency_key TEXT NOT NULL,amount_credits INTEGER NOT NULL CHECK(amount_credits>0),promo_grant_id TEXT NOT NULL UNIQUE,created_at_utc TEXT NOT NULL,UNIQUE(seller_account_id,idempotency_key))`,
		idx + `idx_seller_credit_conversions_account ON seller_credit_conversions(seller_account_id,created_at_utc DESC)`,
		tr + `seller_credit_conversions_no_update BEFORE UPDATE ON seller_credit_conversions BEGIN SELECT RAISE(ABORT,'seller_credit_conversions append-only'); END`,
		tr + `seller_credit_conversions_no_delete BEFORE DELETE ON seller_credit_conversions BEGIN SELECT RAISE(ABORT,'seller_credit_conversions append-only'); END`,
	}
}

func validSellerConvertIdempotencyKey(k string) bool {
	if len(k) == 0 || len(k) > maxSellerConvertIdempotencyKeyLen {
		return false
	}
	for i := 0; i < len(k); i++ {
		if k[i] < 0x21 || k[i] > 0x7e {
			return false
		}
	}
	return true
}

func isBuyerCapableSellerAccount(sa string) bool {
	if sa == "" {
		return false
	}
	if strings.HasPrefix(strings.ToLower(sa), SellerWalletAccountPrefix) {
		return false
	}
	return true
}

func newSellerConversionID() (string, error) {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", slErr("conversion id", err)
	}
	return "scv_" + hex.EncodeToString(raw[:]), nil
}

// ConvertSellerCredits atomically converts matured, unvoided available seller
// earnings into non-withdrawable, non-expiring buyer inference credits in
// promo_credit_balances on the same buyer-capable account (SPEC-005 Appendix H.2).
//
// Deterministic check order:
//  1. Input validation (seller_account_id, idempotency_key, amount_credits >= 0)
//  2. Buyer-capable account guard (rejects synthetic seller_wallet_* accounts)
//  3. Idempotency replay lookup (returns stored row even if frozen later; 409 on amount mismatch)
//  4. Freeze guard (423 seller_frozen)
//  5. Resolve amount (0 -> all available matured credits)
//  6. Sufficiency (409) and minimum $0.01 (400)
func (s *Store) ConvertSellerCredits(ctx context.Context, sellerAccountID, idempotencyKey string, amountCredits int64, now time.Time) (SellerCreditConversion, error) {
	sa := strings.TrimSpace(sellerAccountID)
	idem := strings.TrimSpace(idempotencyKey)
	if sa == "" || !validSellerConvertIdempotencyKey(idem) || amountCredits < 0 {
		return SellerCreditConversion{}, ErrSellerLedgerInvalid
	}
	if !isBuyerCapableSellerAccount(sa) {
		return SellerCreditConversion{}, ErrSellerCreditConvertRequiresConsole
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	var out SellerCreditConversion
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		// Step 3: Idempotency replay lookup before freeze check.
		var existing SellerCreditConversion
		err := conn.QueryRowContext(ctx, `
SELECT conversion_id, seller_account_id, amount_credits, promo_grant_id, idempotency_key, created_at_utc
  FROM seller_credit_conversions
 WHERE seller_account_id = ?1 AND idempotency_key = ?2`, sa, idem).Scan(
			&existing.ConversionID, &existing.SellerAccountID, &existing.AmountCredits,
			&existing.PromoGrantID, &existing.IdempotencyKey, &existing.CreatedAtUTC,
		)
		if err == nil {
			if amountCredits > 0 && amountCredits != existing.AmountCredits {
				return ErrSellerCreditConvertIdempotencyConflict
			}
			out = existing
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return slErr("conversion replay lookup", err)
		}

		// Step 4: Freeze guard.
		acct, err := getSellerAccountTx(ctx, conn, sa)
		if err != nil {
			return err
		}
		if acct.Frozen {
			return ErrSellerFrozen
		}

		// Step 5 & 6: Canonical available matured balance, sufficiency, and minimum.
		bal, err := sellerBalancesFullTx(ctx, conn, sa, now)
		if err != nil {
			return err
		}
		resolved := amountCredits
		if resolved == 0 {
			resolved = bal.Available
		}
		if bal.Available <= 0 || resolved > bal.Available {
			return ErrSellerPayoutInsufficientAvailable
		}
		if resolved < MinSellerCreditConvertCredits {
			return ErrSellerCreditConvertMinimumNotMet
		}

		convID, err := newSellerConversionID()
		if err != nil {
			return err
		}
		promoRef := "seller_conv:" + convID
		stamp := formatSellerLedgerTime(now)
		if _, err := conn.ExecContext(ctx, `
INSERT INTO seller_credit_conversions (conversion_id, seller_account_id, idempotency_key, amount_credits, promo_grant_id, created_at_utc)
VALUES (?, ?, ?, ?, ?, ?)`, convID, sa, idem, resolved, promoRef, stamp); err != nil {
			return slErr("insert conversion", err)
		}
		metaBytes, _ := json.Marshal(map[string]any{
			"conversion_id":   convID,
			"idempotency_key": idem,
			"amount_credits":  resolved,
		})
		granted, err := grantPromoCreditsTx(ctx, conn, sa, "seller_credit_convert", resolved, promoRef, string(metaBytes), now)
		if err != nil {
			return slErr("grant promo credits", err)
		}
		if !granted {
			return fmt.Errorf("%w: duplicate promo grant ref %s", ErrSellerLedgerInvariant, promoRef)
		}
		out = SellerCreditConversion{
			ConversionID:    convID,
			SellerAccountID: sa,
			AmountCredits:   resolved,
			PromoGrantID:    promoRef,
			IdempotencyKey:  idem,
			CreatedAtUTC:    stamp,
		}
		return nil
	})
	return out, err
}
