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

// Operator credit grants (SPEC-005 §2.1h): free, non-withdrawable inference
// credit. A grant is an ordinary promo_credit_events row with source
// admin_grant, so spending, holds and balance reads treat it like any other
// bonus credit, and purchase, sales, referral and partner-share reads never
// see money that was not paid.

const (
	// MaxCreditGrantUSD bounds one grant, so a typing mistake stays small.
	MaxCreditGrantUSD int64 = 100

	promoCreditSourceAdmin    = "admin_grant"
	maxCreditGrantKeyLen      = 128
	creditGrantEventKeyPrefix = "admin_grant:"
)

var (
	// ErrCreditGrantInvalid means a missing or malformed field.
	ErrCreditGrantInvalid = errors.New("billing: invalid credit grant")
	// ErrCreditGrantUnknownAccount means the account is closed or no sign-in
	// or account record is found for it, so the ID may be mistyped or deleted.
	ErrCreditGrantUnknownAccount = errors.New("billing: no active account or sign-in record is found for this account")
	// ErrCreditGrantBlocked refuses a grant to an account that is frozen, has
	// an open Stripe dispute or owes a clawback.
	ErrCreditGrantBlocked = errors.New("billing: credit grant blocked by account freeze, stripe dispute or clawback")
	// ErrCreditGrantKeyConflict means the key already made a grant with
	// another amount or note.
	ErrCreditGrantKeyConflict = errors.New("billing: credit grant idempotency key already used")
)

// GrantCreditsInput asks for one free credit grant.
type GrantCreditsInput struct {
	AccountID string
	// AmountUSD is whole US dollars, 1 to MaxCreditGrantUSD.
	AmountUSD int64
	// Note says why the credit is given (1 to 500 characters).
	Note string
	// IdempotencyKey is required, so a repeated call never grants twice.
	IdempotencyKey string
}

// GrantCreditsResult reports the grant and the bonus credit now spendable.
type GrantCreditsResult struct {
	AccountID     string `json:"account_id"`
	GrantID       int64  `json:"grant_id"`
	AmountUSD     int64  `json:"amount_usd"`
	AmountCredits int64  `json:"amount_credits"`
	CreatedAtUTC  string `json:"created_at_utc"`
	// Replayed means the key had already made this grant.
	Replayed bool `json:"replayed"`
	// BonusAvailableCredits is all bonus credit the account can spend now,
	// 0 while it is frozen, disputed or owes a clawback.
	BonusAvailableCredits int64 `json:"bonus_available_credits"`
}

type creditGrantMetadata struct {
	Note string `json:"note"`
}

// GrantCredits adds free bonus credit to one account. It moves no money and
// cannot be withdrawn. Reusing an idempotency key on the same account with
// another amount or note returns ErrCreditGrantKeyConflict.
func (s *Store) GrantCredits(ctx context.Context, in GrantCreditsInput, now time.Time) (GrantCreditsResult, error) {
	in.AccountID, in.Note, in.IdempotencyKey = strings.TrimSpace(in.AccountID), strings.TrimSpace(in.Note), strings.TrimSpace(in.IdempotencyKey)
	if !unlimitedAccountIDPattern.MatchString(in.AccountID) || !validAccountFreezeNote(in.Note) ||
		in.AmountUSD < 1 || in.AmountUSD > MaxCreditGrantUSD ||
		in.IdempotencyKey == "" || len(in.IdempotencyKey) > maxCreditGrantKeyLen {
		return GrantCreditsResult{}, ErrCreditGrantInvalid
	}
	amount := in.AmountUSD * usdcBaseUnitsPerUSDC
	metaBytes, err := json.Marshal(creditGrantMetadata{Note: in.Note})
	if err != nil {
		return GrantCreditsResult{}, fmt.Errorf("credit grant: metadata: %w", err)
	}
	// The event key is unique across accounts, so the length keeps
	// (account, key) pairs distinct when either contains a colon.
	eventKey := fmt.Sprintf("%s%d:%s:%s", creditGrantEventKeyPrefix, len(in.AccountID), in.AccountID, in.IdempotencyKey)
	now = utcNow(now)
	out := GrantCreditsResult{AccountID: in.AccountID, AmountUSD: in.AmountUSD, AmountCredits: amount}
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		finish := func() error {
			var gotAmount int64
			var gotMeta string
			if err := conn.QueryRowContext(ctx, `
SELECT id, amount_credits, metadata_json, created_at_utc
  FROM promo_credit_events WHERE idempotency_key = ?`, eventKey).Scan(&out.GrantID, &gotAmount, &gotMeta, &out.CreatedAtUTC); err != nil {
				return err
			}
			var meta creditGrantMetadata
			if err := json.Unmarshal([]byte(gotMeta), &meta); err != nil {
				return fmt.Errorf("credit grant: stored metadata: %w", err)
			}
			if gotAmount != amount || meta.Note != in.Note {
				return ErrCreditGrantKeyConflict
			}
			bal, err := prepaidBalance(ctx, conn, in.AccountID)
			if err != nil {
				return err
			}
			if !bal.StripeBlocked() {
				out.BonusAvailableCredits = bal.PromoAvailable()
			}
			return nil
		}
		err := finish()
		if err == nil {
			out.Replayed = true
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}

		known, err := accountHasSignInTx(ctx, conn, in.AccountID)
		if err != nil {
			return err
		}
		if !known {
			return ErrCreditGrantUnknownAccount
		}
		bal, err := prepaidBalance(ctx, conn, in.AccountID)
		if err != nil {
			return err
		}
		if bal.StripeBlocked() {
			return ErrCreditGrantBlocked
		}
		added, err := grantPromoCreditsTx(ctx, conn, in.AccountID, promoCreditSourceAdmin, amount, eventKey, string(metaBytes), now)
		if err != nil {
			return fmt.Errorf("credit grant: %w", err)
		}
		if !added {
			return ErrCreditGrantKeyConflict
		}
		return finish()
	})
	if err != nil {
		return GrantCreditsResult{}, err
	}
	return out, nil
}
