package main

import (
	"context"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/rs/zerolog"
)

// passNonstopInterval is short because each run also stores the slow lane's
// refusals. The rule itself acts once per closed UTC day.
const passNonstopInterval = time.Minute

type passNonstopRunner interface {
	RunPassNonstop(ctx context.Context, now time.Time) (billing.PassNonstopRun, error)
}

// startPassNonstopJob applies the nonstop-use rule to Malibu Passes (SPEC-005
// §2.1l). It does nothing while pass_plan.abuse_pacing.nonstop.mode is off.
func startPassNonstopJob(ctx context.Context, p passNonstopRunner, idle moneySQLiteIdleTracker, logger zerolog.Logger) {
	if p == nil {
		return
	}
	sub := logger.With().Str("subsystem", "pass_nonstop").Logger()
	startStaleHoldReaper(ctx, "pass nonstop job", passNonstopInterval, func(runCtx context.Context, now time.Time) (int, error) {
		run, err := p.RunPassNonstop(runCtx, now)
		for _, d := range run.Decisions {
			if d.NonRenewal != "" {
				sub.Warn().Str("account_id", d.AccountID).Str("tier", d.Tier).Str("non_renewal", d.NonRenewal).Msg("pass nonstop second detection")
			}
			sub.Info().Str("account_id", d.AccountID).Str("tier", d.Tier).
				Str("day", time.UnixMilli(d.DayStartMs).UTC().Format(time.DateOnly)).
				Bool("dry_run", d.DryRun).Str("action", d.Action).
				Int("active_hours", d.ActiveHours).Int("activity_hours", d.ActivityHours).
				Int("rolling_active_hours", d.RollingActiveHours).Bool("rolling_match", d.RollingMatch).
				Int64("requests", d.Requests).Int64("refused_requests", d.Refused).Int64("fair_use_units", d.Units).
				Msg("pass nonstop decision")
		}
		if run.Evaluated > 0 {
			sub.Info().Int("evaluated", run.Evaluated).Msg("pass nonstop day evaluated")
		}
		return 0, err
	}, "", idle, sub)
}
