package main

import (
	"context"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/rs/zerolog"
)

const passWaitlistInterval = time.Minute

type passWaitlistRunner interface {
	RunPassWaitlist(ctx context.Context, now time.Time) (billing.PassWaitlistRun, error)
}

// startPassWaitlistJob runs the Malibu Pass sales and the line for them
// (SPEC-005 §2.1m). It does nothing while pass_plan.waitlist_line is off.
func startPassWaitlistJob(ctx context.Context, p passWaitlistRunner, idle moneySQLiteIdleTracker, logger zerolog.Logger) {
	if p == nil {
		return
	}
	sub := logger.With().Str("subsystem", "pass_waitlist").Logger()
	startStaleHoldReaper(ctx, "pass waitlist job", passWaitlistInterval, func(runCtx context.Context, now time.Time) (int, error) {
		run, err := p.RunPassWaitlist(runCtx, now)
		for _, o := range run.Sales {
			sub.Info().Str("tier", o.Tier).Int("seats", o.Seats).Int("waitlist_seats", o.LineSeats).Msg("pass sale started")
		}
		for _, o := range run.Offers {
			sub.Info().Str("account_id", o.AccountID).Str("tier", o.Tier).Msg("pass seat held for the waitlist")
		}
		if run.Missed > 0 {
			sub.Info().Int("missed", run.Missed).Msg("pass seats not taken in time")
		}
		return 0, err
	}, "", idle, sub)
}
