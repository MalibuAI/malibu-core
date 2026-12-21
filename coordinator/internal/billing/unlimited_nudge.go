package billing

import (
	"context"
	"fmt"
	"time"
)

const (
	defaultUnlimitedNudgeMinAge = 2 * time.Hour
	defaultUnlimitedNudgeMaxAge = 18 * time.Hour
	minUnlimitedNudgeMinAge     = 5 * time.Minute
	maxUnlimitedNudgeMaxAge     = 48 * time.Hour
	maxUnlimitedNudgeMinAge     = maxUnlimitedNudgeMaxAge - time.Minute
	defaultUnlimitedNudgeLimit  = 100
	maxUnlimitedNudgeLimit      = 500
)

// UnlimitedZeroUsageTrial is an active, non-canceled Unlimited Plan trial
// with zero recorded Unlimited API requests inside the nudge age window.
type UnlimitedZeroUsageTrial struct {
	ID                   int64  `json:"id"`
	AccountID            string `json:"account_id"`
	StripeSubscriptionID string `json:"stripe_subscription_id"`
	CreatedAtUTC         string `json:"created_at_utc"`
	TrialEndMs           int64  `json:"trial_end_ms"`
}

// ListZeroUsageUnlimitedTrials returns active, non-canceled Unlimited Plan
// trials with u.id > afterID aged [minAge, maxAge] relative to now that have
// zero rows in unlimited_usage with requests > 0. Rows are ordered
// monotonically by u.id ASC for stable keyset pagination (avoiding RFC3339Nano
// sub-second string sort inversion). Queries the read-only handle when present
// so it stays off the writer lock.
func (s *Store) ListZeroUsageUnlimitedTrials(ctx context.Context, minAge, maxAge time.Duration, afterID int64, limit int, now time.Time) ([]UnlimitedZeroUsageTrial, error) {
	if afterID < 0 {
		return nil, fmt.Errorf("%w: afterID must be non-negative", ErrPlanInvalidInput)
	}
	if minAge == 0 {
		minAge = defaultUnlimitedNudgeMinAge
	}
	if minAge < minUnlimitedNudgeMinAge || minAge > maxUnlimitedNudgeMinAge {
		return nil, fmt.Errorf("%w: minAge must be between %s and %s", ErrPlanInvalidInput, minUnlimitedNudgeMinAge, maxUnlimitedNudgeMinAge)
	}
	if maxAge == 0 {
		maxAge = defaultUnlimitedNudgeMaxAge
	}
	if maxAge <= minAge || maxAge > maxUnlimitedNudgeMaxAge {
		return nil, fmt.Errorf("%w: maxAge must exceed minAge and be at most %s", ErrPlanInvalidInput, maxUnlimitedNudgeMaxAge)
	}
	if limit <= 0 {
		limit = defaultUnlimitedNudgeLimit
	}
	if limit > maxUnlimitedNudgeLimit {
		limit = maxUnlimitedNudgeLimit
	}

	nowUTC := now.UTC()
	// Coarse SQL bounds include a ±2s buffer to stay safe across RFC3339Nano
	// fractional-second ASCII ordering ('.' < 'Z'); exact age filtering runs in Go.
	oldestSQL := nowUTC.Add(-maxAge - 2*time.Second).Format(time.RFC3339)
	newestSQL := nowUTC.Add(-minAge + 2*time.Second).Format(time.RFC3339)
	sqlLimit := limit * 2
	if sqlLimit > 1000 {
		sqlLimit = 1000
	}
	trialDurationMs := int64(UnlimitedTrialDuration / time.Millisecond)

	rows, err := s.reader().QueryContext(ctx, `
		SELECT u.id, u.account_id, u.stripe_subscription_id, u.created_at_utc, u.trial_end_ms
		  FROM unlimited_subscriptions u
		 WHERE u.id > ?
		   AND u.mode = 'trial'
		   AND u.status = 'trialing'
		   AND u.cancel_at_period_end = 0
		   AND u.trial_end_ms > ?
		   AND u.created_at_utc >= ?
		   AND u.created_at_utc <= ?
		   AND NOT EXISTS (
		       SELECT 1 FROM unlimited_usage uu
		        WHERE uu.account_id = u.account_id
		          AND uu.requests > 0
		          AND uu.period_start_ms >= CASE
		              WHEN u.current_period_start_ms > 0 THEN u.current_period_start_ms
		              ELSE u.trial_end_ms - ?
		          END
		   )
		 ORDER BY u.id ASC
		 LIMIT ?`,
		afterID,
		nowUTC.UnixMilli(),
		oldestSQL,
		newestSQL,
		trialDurationMs,
		sqlLimit,
	)
	if err != nil {
		return nil, fmt.Errorf("unlimited nudge: query zero-usage trials: %w", err)
	}
	defer rows.Close()

	out := []UnlimitedZeroUsageTrial{}
	for rows.Next() {
		var row UnlimitedZeroUsageTrial
		if err := rows.Scan(&row.ID, &row.AccountID, &row.StripeSubscriptionID, &row.CreatedAtUTC, &row.TrialEndMs); err != nil {
			return nil, fmt.Errorf("unlimited nudge: scan zero-usage trial: %w", err)
		}
		createdAt, err := time.Parse(unlimTSFmt, row.CreatedAtUTC)
		if err != nil {
			continue
		}
		age := nowUTC.Sub(createdAt.UTC())
		if age < minAge || age > maxAge {
			continue
		}
		out = append(out, row)
		if len(out) >= limit {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("unlimited nudge: iterate zero-usage trials: %w", err)
	}
	return out, nil
}
