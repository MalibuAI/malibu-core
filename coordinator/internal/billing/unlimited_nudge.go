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
	maxUnlimitedNudgeMinAge     = 24 * time.Hour
	maxUnlimitedNudgeMaxAge     = 48 * time.Hour
	defaultUnlimitedNudgeLimit  = 100
	maxUnlimitedNudgeLimit      = 500
)

// UnlimitedZeroUsageTrial is an active, non-canceled Unlimited Plan trial
// with zero recorded Unlimited API requests inside the nudge age window.
type UnlimitedZeroUsageTrial struct {
	AccountID            string `json:"account_id"`
	StripeSubscriptionID string `json:"stripe_subscription_id"`
	CreatedAtUTC         string `json:"created_at_utc"`
	TrialEndMs           int64  `json:"trial_end_ms"`
}

// ListZeroUsageUnlimitedTrials returns active, non-canceled Unlimited Plan
// trials aged [minAge, maxAge] relative to now that have zero rows in
// unlimited_usage with requests > 0. Queries the read-only handle when present
// so it stays off the writer lock.
func (s *Store) ListZeroUsageUnlimitedTrials(ctx context.Context, minAge, maxAge time.Duration, limit int, now time.Time) ([]UnlimitedZeroUsageTrial, error) {
	if minAge <= 0 {
		minAge = defaultUnlimitedNudgeMinAge
	}
	if minAge < minUnlimitedNudgeMinAge {
		minAge = minUnlimitedNudgeMinAge
	}
	if minAge > maxUnlimitedNudgeMinAge {
		minAge = maxUnlimitedNudgeMinAge
	}
	if maxAge <= 0 {
		maxAge = defaultUnlimitedNudgeMaxAge
	}
	if maxAge > maxUnlimitedNudgeMaxAge {
		maxAge = maxUnlimitedNudgeMaxAge
	}
	if maxAge <= minAge {
		return nil, fmt.Errorf("%w: maxAge must exceed minAge", ErrPlanInvalidInput)
	}
	if limit <= 0 {
		limit = defaultUnlimitedNudgeLimit
	}
	if limit > maxUnlimitedNudgeLimit {
		limit = maxUnlimitedNudgeLimit
	}

	nowUTC := now.UTC()
	rows, err := s.reader().QueryContext(ctx, `
		SELECT u.account_id, u.stripe_subscription_id, u.created_at_utc, u.trial_end_ms
		  FROM unlimited_subscriptions u
		 WHERE u.mode = 'trial'
		   AND u.status = 'trialing'
		   AND u.cancel_at_period_end = 0
		   AND u.trial_end_ms > ?
		   AND NOT EXISTS (
		       SELECT 1 FROM unlimited_usage uu
		        WHERE uu.account_id = u.account_id AND uu.requests > 0
		   )
		 ORDER BY u.created_at_utc ASC`,
		nowUTC.UnixMilli(),
	)
	if err != nil {
		return nil, fmt.Errorf("unlimited nudge: query zero-usage trials: %w", err)
	}
	defer rows.Close()

	out := []UnlimitedZeroUsageTrial{}
	for rows.Next() {
		var row UnlimitedZeroUsageTrial
		if err := rows.Scan(&row.AccountID, &row.StripeSubscriptionID, &row.CreatedAtUTC, &row.TrialEndMs); err != nil {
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
