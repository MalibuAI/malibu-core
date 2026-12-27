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

// Scoped support grants: narrowly bounded bonus credit and Unlimited Plan
// grants issued through the Gateway's support.grant_token surface. Server-side
// caps live inside the immediate SQLite transaction so multiple isolates or
// compromised edge credentials cannot exceed the configured bounds.
const (
	// SupportMaxCreditGrantUSD caps a single support bonus credit grant.
	SupportMaxCreditGrantUSD int64 = 25
	// SupportDailyCreditGrantLimitUSD caps rolling 24h support credit grants across all accounts.
	SupportDailyCreditGrantLimitUSD int64 = 100
	// SupportDailyUnlimitedGrantLimit caps rolling 24h support Unlimited grants across all accounts.
	SupportDailyUnlimitedGrantLimit int = 5

	supportCreditGrantEventKeyPrefix = "support_grant:"
	supportCreditGrantEventKeyUpper  = "support_grant;"
	supportUnlimitedGrantKeyPrefix   = "supgrant:"
	supportUnlimitedGrantKeyUpper    = "supgrant;"
)

// ErrSupportGrantDailyLimitExceeded indicates the rolling 24h support grant budget is exhausted.
var ErrSupportGrantDailyLimitExceeded = errors.New("billing: daily support grant limit reached")

// GrantSupportCredits adds free, non-withdrawable bonus credit subject to
// SupportMaxCreditGrantUSD per call and SupportDailyCreditGrantLimitUSD per rolling 24h window.
// Replays of an existing idempotency key never count against or fail the daily cap.
func (s *Store) GrantSupportCredits(ctx context.Context, in GrantCreditsInput, now time.Time) (GrantCreditsResult, error) {
	in.AccountID = strings.TrimSpace(in.AccountID)
	in.Note = strings.TrimSpace(in.Note)
	in.IdempotencyKey = strings.TrimSpace(in.IdempotencyKey)
	if !unlimitedAccountIDPattern.MatchString(in.AccountID) || !validAccountFreezeNote(in.Note) ||
		in.AmountUSD < 1 || in.AmountUSD > SupportMaxCreditGrantUSD ||
		in.IdempotencyKey == "" || len(in.IdempotencyKey) > maxCreditGrantKeyLen {
		return GrantCreditsResult{}, ErrCreditGrantInvalid
	}
	amount := in.AmountUSD * usdcBaseUnitsPerUSDC
	metaBytes, err := json.Marshal(creditGrantMetadata{Note: in.Note})
	if err != nil {
		return GrantCreditsResult{}, fmt.Errorf("support credit grant: metadata: %w", err)
	}
	eventKey := fmt.Sprintf("%s%d:%s:%s", supportCreditGrantEventKeyPrefix, len(in.AccountID), in.AccountID, in.IdempotencyKey)
	now = utcNow(now)
	cutoff := now.Add(-24 * time.Hour).Format(time.RFC3339Nano)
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
				return fmt.Errorf("support credit grant: stored metadata: %w", err)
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

		var usedCredits int64
		if err := conn.QueryRowContext(ctx, `
SELECT COALESCE(SUM(amount_credits), 0)
  FROM promo_credit_events
 WHERE idempotency_key >= ?
   AND idempotency_key < ?
   AND source = ?
   AND COALESCE(julianday(created_at_utc), 1e30) >= julianday(?)`,
			supportCreditGrantEventKeyPrefix, supportCreditGrantEventKeyUpper, promoCreditSourceAdmin, cutoff,
		).Scan(&usedCredits); err != nil {
			return fmt.Errorf("support credit grant: daily cap check: %w", err)
		}
		if usedCredits > SupportDailyCreditGrantLimitUSD*usdcBaseUnitsPerUSDC-amount {
			return ErrSupportGrantDailyLimitExceeded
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
			return fmt.Errorf("support credit grant: %w", err)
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

// GrantSupportUnlimited grants one free 30-day, one-seat Unlimited Plan period
// subject to SupportDailyUnlimitedGrantLimit per rolling 24h window.
// Replays of an existing idempotency key never count against or fail the daily cap.
func (s *Store) GrantSupportUnlimited(ctx context.Context, in GrantUnlimitedInput, now time.Time) (GrantUnlimitedResult, error) {
	return s.grantUnlimitedWithPrefix(ctx, in, supportUnlimitedGrantKeyPrefix, supportUnlimitedGrantKeyUpper, SupportDailyUnlimitedGrantLimit, now)
}
