package main

import (
	"context"
	"net/http"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/mediabilling"
	"github.com/rs/zerolog"
)

// newMediaBillingHandler serves /internal/media-billing/* (SPEC-005 §2.1e).
// Prices come from billing.media_rate_card, which boot and every SIGHUP
// reload install on the store.
func newMediaBillingHandler(cfg *config.Config, store *billing.Store, logger zerolog.Logger) http.Handler {
	if store == nil || cfg == nil {
		return nil
	}
	return mediabilling.New(mediabilling.Config{
		GatewayServiceToken: cfg.Auth.GatewayServiceToken,
		Logger:              logger.With().Str("subsystem", "media_billing").Logger(),
	}, store)
}

func withMediaBilling(base http.Handler, handler http.Handler) http.Handler {
	if handler == nil {
		return base
	}
	mux := http.NewServeMux()
	mux.Handle(mediabilling.Prefix, handler)
	mux.Handle("/", base)
	return mux
}

const (
	mediaHoldReaperInterval = 5 * time.Minute
	// mediaHoldReaperAge is well past any gateway job timeout (#66), so the
	// reaper only refunds holds whose job the gateway lost.
	mediaHoldReaperAge   = billing.MediaHoldReapAge
	mediaHoldReaperLimit = 100
)

type mediaHoldReaper interface {
	ReapStaleMediaHolds(context.Context, time.Duration, int, time.Time) (int, error)
}

// startMediaHoldReaper refunds stale active media holds as timed_out.
func startMediaHoldReaper(ctx context.Context, reaper mediaHoldReaper, idle moneySQLiteIdleTracker, logger zerolog.Logger) {
	if reaper == nil {
		return
	}
	startStaleHoldReaper(ctx, "media hold reaper", mediaHoldReaperInterval, func(sweepCtx context.Context, now time.Time) (int, error) {
		return reaper.ReapStaleMediaHolds(sweepCtx, mediaHoldReaperAge, mediaHoldReaperLimit, now)
	}, "refunded stale active media holds as timed_out", idle, logger)
}

// startStaleHoldReaper runs one hold lane's stale-hold sweep every interval,
// yielding while the buyer money path is busy (bounded by the maintenance
// max deferral). It is the one reaper loop the routed and media lanes share.
func startStaleHoldReaper(ctx context.Context, name string, interval time.Duration, sweepFn func(context.Context, time.Time) (int, error), closedMsg string, idle moneySQLiteIdleTracker, logger zerolog.Logger) {
	go func() {
		attempts := newMoneySQLiteMaintenanceAttemptState(time.Now())
		sweep := func() {
			attempts.MarkAttempt(time.Now())
			sweepCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			closed, err := sweepFn(sweepCtx, time.Now().UTC())
			if err != nil && ctx.Err() == nil {
				logger.Error().Err(err).Int("closed", closed).Msg(name + " failed")
				return
			}
			if closed > 0 {
				logger.Info().Int("closed", closed).Msg(closedMsg)
			}
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if shouldYieldMoneySQLiteMaintenance(idle, moneySQLiteMaintenanceMinIdle, attempts, moneySQLiteMaintenanceMaxDeferral, time.Now()) {
					logger.Debug().Msg(name + " skipped during active buyer money-path traffic")
					continue
				}
				sweep()
			}
		}
	}()
}
