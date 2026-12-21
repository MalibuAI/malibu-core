package conversions

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/rs/zerolog"
)

// OutboxStore is the billing.Store surface used by Dispatcher.
type OutboxStore interface {
	ClaimDueAdConversionOutbox(ctx context.Context, now time.Time, leaseDuration time.Duration, limit int) ([]billing.AdConversionEvent, error)
	MarkAdConversionSent(ctx context.Context, id int64, now time.Time) error
	MarkAdConversionRetryOrDead(ctx context.Context, id int64, errMsg string, permanent bool, nextAttemptAt time.Time, maxAttempts int, now time.Time) error
}

// Dispatcher asynchronously delivers queued server-side ad conversions with
// lease claiming, bounded retries, and exponential backoff.
type Dispatcher struct {
	cfg        Config
	store      OutboxStore
	logger     zerolog.Logger
	httpClient *http.Client
	now        func() time.Time

	mu                 sync.Mutex
	cachedGoogleToken  string
	cachedGoogleExpiry time.Time
}

func NewDispatcher(cfg Config, store OutboxStore, logger zerolog.Logger) *Dispatcher {
	return &Dispatcher{
		cfg:        cfg,
		store:      store,
		logger:     logger,
		httpClient: &http.Client{Timeout: cfg.httpTimeout()},
		now:        time.Now,
	}
}

func (d *Dispatcher) Run(ctx context.Context) {
	if !d.cfg.AnyEnabled() || d.store == nil {
		return
	}
	ticker := time.NewTicker(d.cfg.pollInterval())
	defer ticker.Stop()
	d.DispatchOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			d.DispatchOnce(ctx)
		}
	}
}

func backoffDelay(attempts int) time.Duration {
	if attempts < 1 {
		attempts = 1
	}
	shift := attempts - 1
	if shift > 10 {
		shift = 10
	}
	delay := time.Duration(30<<shift) * time.Second
	if delay > time.Hour {
		delay = time.Hour
	}
	return delay
}

func (d *Dispatcher) DispatchOnce(ctx context.Context) {
	if !d.cfg.AnyEnabled() || d.store == nil {
		return
	}
	now := d.now().UTC()
	rows, err := d.store.ClaimDueAdConversionOutbox(ctx, now, d.cfg.leaseTTL(), d.cfg.batchSize())
	if err != nil {
		d.logger.Warn().Err(err).Msg("ad conversions: claim due outbox failed")
		return
	}
	for _, ev := range rows {
		if ctx.Err() != nil {
			return
		}
		var (
			permanent bool
			sendErr   error
		)
		switch ev.Provider {
		case ProviderMeta:
			permanent, sendErr = d.sendMeta(ctx, []byte(ev.PayloadJSON))
		case ProviderReddit:
			permanent, sendErr = d.sendReddit(ctx, []byte(ev.PayloadJSON))
		case ProviderGoogle:
			permanent, sendErr = d.sendGoogle(ctx, []byte(ev.PayloadJSON))
		default:
			permanent, sendErr = true, fmt.Errorf("unknown provider %q", ev.Provider)
		}

		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		finNow := d.now().UTC()
		if sendErr == nil {
			if err := d.store.MarkAdConversionSent(writeCtx, ev.ID, finNow); err != nil {
				d.logger.Warn().Err(err).Int64("outbox_id", ev.ID).Str("provider", ev.Provider).Msg("ad conversions: mark sent failed")
			}
		} else {
			nextAt := finNow.Add(backoffDelay(ev.Attempts))
			if err := d.store.MarkAdConversionRetryOrDead(writeCtx, ev.ID, sendErr.Error(), permanent, nextAt, d.cfg.maxAttempts(), finNow); err != nil {
				d.logger.Warn().Err(err).Int64("outbox_id", ev.ID).Str("provider", ev.Provider).Msg("ad conversions: mark retry/dead failed")
			} else {
				d.logger.Warn().
					Int64("outbox_id", ev.ID).
					Str("provider", ev.Provider).
					Str("event_name", ev.EventName).
					Int("attempts", ev.Attempts).
					Bool("permanent", permanent).
					Msg("ad conversions: delivery failed")
			}
		}
		cancel()
	}
}
