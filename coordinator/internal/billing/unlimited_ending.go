package billing

import (
	"context"
	"fmt"
	"time"
)

const (
	// maxUnlimitedEndingWindow keeps the reminder inside the renewal window.
	maxUnlimitedEndingWindow = PlanRenewalWindow
	maxUnlimitedEndingLimit  = 500
)

// UnlimitedEndingPeriod is a paid Unlimited period that ends soon and does not
// renew by itself.
type UnlimitedEndingPeriod struct {
	ID           int64  `json:"id"`
	AccountID    string `json:"account_id"`
	PeriodEndUTC string `json:"period_end_utc"`
	Seats        int    `json:"seats"`
	PriceCredits int64  `json:"price_credits"`
}

// The last three conditions are a second copy of planRenewalAllowedQ
// (renewal_locks.go) over many accounts: change both together.
const unlimitedEndingPeriodsSQL = `
SELECT id, account_id, period_end_ms, agents
  FROM plan_fee_charges
 WHERE id > ?1 AND tier = 'unlimited' AND funding = ?2
   AND period_start_ms <= ?3 AND period_end_ms > ?3 AND period_end_ms <= ?4
   AND ` + unrevokedFeeSQL + `
   AND NOT EXISTS (SELECT 1 FROM plan_fee_charges l
        WHERE l.account_id = plan_fee_charges.account_id AND l.tier = 'unlimited' AND l.period_end_ms > plan_fee_charges.period_end_ms
          AND NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id = l.id))
   AND NOT EXISTS (SELECT 1 FROM unlimited_subscriptions u
        WHERE u.account_id = plan_fee_charges.account_id AND u.status IN (` + unlimitedLiveStatusSQL + `))
   AND NOT EXISTS (SELECT 1 FROM plan_renewal_locks k
        WHERE k.account_id = plan_fee_charges.account_id AND k.plan = 'unlimited' AND k.released_at_utc = '' AND ` + lockCountsSQL + `)
   AND NOT EXISTS (SELECT 1 FROM subscription_bans b
        WHERE b.account_id = plan_fee_charges.account_id AND b.released_at_utc = '')
   AND NOT (` + banMatchingOnSQL + ` AND EXISTS (` + activeBanMatchSQL + ` AND m.account_id = plan_fee_charges.account_id))
 ORDER BY id LIMIT ?5`

// ListUnlimitedEndingPeriods returns, by ascending id above afterID, the
// periods bought from balance that end within the window and have no later
// period or card subscription behind them. It is empty while sales are closed or
// the wallet payment is off, since the reminder offers it.
func (s *Store) ListUnlimitedEndingPeriods(ctx context.Context, within time.Duration, afterID int64, limit int, now time.Time) ([]UnlimitedEndingPeriod, error) {
	if within <= 0 || within > maxUnlimitedEndingWindow || afterID < 0 || limit < 1 || limit > maxUnlimitedEndingLimit {
		return nil, ErrPlanInvalidInput
	}
	out := []UnlimitedEndingPeriod{}
	if cfg := s.unlimitedPlanConfig(); !cfg.SalesEnabled || !cfg.WalletOpen() {
		return out, nil
	}
	nowMs := now.UTC().UnixMilli()
	rows, err := s.reader().QueryContext(ctx, unlimitedEndingPeriodsSQL, afterID, UnlimitedFundingBalance, nowMs, nowMs+within.Milliseconds(), limit)
	if err != nil {
		return nil, fmt.Errorf("unlimited plan: ending periods: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var p UnlimitedEndingPeriod
		var endMs int64
		if err := rows.Scan(&p.ID, &p.AccountID, &endMs, &p.Seats); err != nil {
			return nil, fmt.Errorf("unlimited plan: scan ending period: %w", err)
		}
		p.PeriodEndUTC = time.UnixMilli(endMs).UTC().Format(time.RFC3339)
		p.PriceCredits = UnlimitedPriceFor(p.Seats)
		out = append(out, p)
	}
	return out, rows.Err()
}
