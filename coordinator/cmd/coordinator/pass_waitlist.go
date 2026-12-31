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
	phases := map[string]string{} // the phase last logged for each tier
	startStaleHoldReaper(ctx, "pass waitlist job", passWaitlistInterval, func(runCtx context.Context, now time.Time) (int, error) {
		run, err := p.RunPassWaitlist(runCtx, now)
		for _, o := range run.Sales {
			sub.Info().Str("tier", o.Tier).Int("seats", o.Seats).Int("waitlist_seats", o.LineSeats).Msg("pass sale started")
			if o.Seats < o.Planned {
				sub.Warn().Str("tier", o.Tier).Int("seats", o.Seats).Int("planned", o.Planned).Msg("pass sale is smaller than planned: not enough free seats")
			}
		}
		for _, st := range run.States {
			phase := st.Phase
			if st.SoldOut {
				phase = "sold_out"
			}
			if phases[st.Tier] == phase {
				continue
			}
			phases[st.Tier] = phase
			if phase == billing.PassSaleWaiting {
				sub.Warn().Str("tier", st.Tier).Msg("pass sale is due but cannot start: no free seat")
				continue
			}
			sub.Info().Str("tier", st.Tier).Str("phase", phase).Int("seats", st.Seats).Int("sold", st.Sold).Msg("pass sale phase")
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
