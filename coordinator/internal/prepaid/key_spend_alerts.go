package prepaid

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/webhook"
)

// KeySpendAlertStore is the async per-key spend-alert delivery surface of
// billing.Store (SPEC-052-R006).
type KeySpendAlertStore interface {
	SetKeySpendAlertNotifier(fn func())
	PendingKeySpendAlerts(ctx context.Context, limit int, now time.Time) ([]billing.KeySpendAlert, error)
	ClaimKeySpendAlert(ctx context.Context, a billing.KeySpendAlert, claimLease time.Duration, now time.Time) (bool, error)
	RecordKeySpendAlertOutcome(ctx context.Context, a billing.KeySpendAlert, delivered, exhausted bool, result string, nextRetryAt, now time.Time) error
	PruneKeySpendAlerts(ctx context.Context, cutoff time.Time) (int64, error)
}

const (
	EventKeyBudgetThreshold = "key.budget_threshold"

	keySpendAlertSweepInterval = 15 * time.Second
	keySpendAlertSweepBudget   = 30 * time.Second
	keySpendAlertBatch         = 100
	keySpendAlertWorkers       = 8
	keySpendAlertMaxAttempts   = 5
	keySpendAlertClaimLease    = 30 * time.Second
	keySpendAlertMaxBackoff    = 15 * time.Minute
)

func keySpendAlertBackoff(attempts int) time.Duration {
	d := 10 * time.Second
	for i := 1; i < attempts && d < keySpendAlertMaxBackoff; i++ {
		d *= 4
	}
	return min(d, keySpendAlertMaxBackoff)
}

// runKeySpendAlerts delivers queued per-key spend alerts asynchronously on a
// bounded worker pool until ctx ends.
func (s *Service) runKeySpendAlerts(ctx context.Context, store KeySpendAlertStore) {
	wake := make(chan struct{}, 1)
	store.SetKeySpendAlertNotifier(func() {
		select {
		case wake <- struct{}{}:
		default:
		}
	})
	defer store.SetKeySpendAlertNotifier(nil)

	t := time.NewTicker(keySpendAlertSweepInterval)
	defer t.Stop()
	for {
		s.sweepKeySpendAlerts(ctx, store)
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-t.C:
		}
	}
}

func (s *Service) sweepKeySpendAlerts(ctx context.Context, store KeySpendAlertStore) {
	sweepCtx, cancel := context.WithTimeout(ctx, keySpendAlertSweepBudget)
	defer cancel()
	s.pruneKeySpendAlerts(sweepCtx, store)
	alerts, err := store.PendingKeySpendAlerts(sweepCtx, keySpendAlertBatch, s.now().UTC())
	if err != nil {
		if sweepCtx.Err() == nil {
			s.cfg.Logger.Warn().Err(err).Msg("key spend alert sweep failed; retrying")
		}
		return
	}
	if len(alerts) == 0 {
		return
	}
	jobs := make(chan billing.KeySpendAlert)
	var wg sync.WaitGroup
	workers := min(keySpendAlertWorkers, len(alerts))
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for a := range jobs {
				s.processKeySpendAlert(sweepCtx, store, a)
			}
		}()
	}
	for _, a := range alerts {
		select {
		case jobs <- a:
		case <-sweepCtx.Done():
		}
		if sweepCtx.Err() != nil {
			break
		}
	}
	close(jobs)
	wg.Wait()
}

// keySpendAlertRetention keeps delivered and failed alerts this long.
const keySpendAlertRetention = 90 * 24 * time.Hour

// pruneKeySpendAlerts deletes old finished alerts at most once an hour.
func (s *Service) pruneKeySpendAlerts(ctx context.Context, store KeySpendAlertStore) {
	now := s.now().UTC()
	last := s.keySpendAlertLastPrune.Load()
	if last != 0 && now.Sub(time.Unix(0, last)) < time.Hour {
		return
	}
	if !s.keySpendAlertLastPrune.CompareAndSwap(last, now.UnixNano()) {
		return
	}
	if n, err := store.PruneKeySpendAlerts(ctx, now.Add(-keySpendAlertRetention)); err != nil {
		s.cfg.Logger.Warn().Err(err).Msg("key spend alert prune failed")
	} else if n > 0 {
		s.cfg.Logger.Info().Int64("pruned", n).Msg("key spend alerts pruned")
	}
}

func (s *Service) processKeySpendAlert(ctx context.Context, store KeySpendAlertStore, a billing.KeySpendAlert) {
	now := s.now().UTC()
	if a.WebhookURL == "" || a.SigningSecret == "" {
		recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = store.RecordKeySpendAlertOutcome(recordCtx, a, false, true, "webhook_cleared", time.Time{}, now)
		return
	}
	won, err := store.ClaimKeySpendAlert(ctx, a, keySpendAlertClaimLease, now)
	if err != nil || !won {
		return
	}
	attemptNum := a.Attempts + 1
	// The claim advanced attempts; the outcome write is guarded on it so a
	// worker whose claim lease expired cannot overwrite a newer outcome.
	a.Attempts = attemptNum
	deliverCtx := context.WithoutCancel(ctx)
	res := s.deliverKeySpendAlert(deliverCtx, a, now)
	exhausted := !res.Delivered && attemptNum >= keySpendAlertMaxAttempts
	var nextRetry time.Time
	if !res.Delivered && !exhausted {
		nextRetry = now.Add(keySpendAlertBackoff(attemptNum))
	}
	recordCtx, cancel := context.WithTimeout(deliverCtx, 5*time.Second)
	defer cancel()
	if err := store.RecordKeySpendAlertOutcome(recordCtx, a, res.Delivered, exhausted, res.String(), nextRetry, now); err != nil {
		s.cfg.Logger.Warn().Err(err).Msg("key spend alert outcome not stored")
	}
	if !res.Delivered {
		event := s.cfg.Logger.Info()
		if exhausted {
			event = s.cfg.Logger.Warn()
		}
		event.
			Str("account_id", a.AccountID).
			Str("key_id", a.KeyID).
			Int("threshold_pct", a.ThresholdPct).
			Int("attempt", attemptNum).
			Str("result", res.String()).
			Bool("exhausted", exhausted).
			Msg("key spend alert not delivered")
	}
}

func (s *Service) deliverKeySpendAlert(ctx context.Context, a billing.KeySpendAlert, now time.Time) webhook.Result {
	createdAt := a.CreatedAt
	if createdAt.IsZero() {
		createdAt = now
	}
	payload := map[string]any{
		"id":              a.EventID,
		"type":            EventKeyBudgetThreshold,
		"created_at":      createdAt.UTC().Format(time.RFC3339),
		"account_id":      a.AccountID,
		"key_id":          a.KeyID,
		"budget_credits":  a.BudgetCredits,
		"spent_credits":   a.SpentCredits,
		"threshold_pct":   a.ThresholdPct,
		"budget_interval": a.BudgetInterval,
	}
	if a.BudgetInterval != "" && a.BudgetInterval != billing.BudgetIntervalNone {
		payload["budget_period_start"] = a.BudgetPeriodStart
	}
	body, _ := json.Marshal(payload)
	return s.webhookClient().Post(ctx, a.WebhookURL, a.SigningSecret, EventKeyBudgetThreshold, a.EventID, body, now)
}

var _ KeySpendAlertStore = (*billing.Store)(nil)
