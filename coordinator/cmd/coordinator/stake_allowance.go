package main

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/prepaid"
	"github.com/augstar/macprovider-coordinator/internal/rewards"
	"github.com/augstar/macprovider-coordinator/internal/stakeallowance"
	prom "github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog"
)

// setupStakeAllowance wires SPEC-050: the stake ledger over the rewards
// database, the daily allowance refresh, and the internal handler. Without a
// rewards database the stake source is unavailable: stake calls answer 503
// and no allowance is granted; the rest of the coordinator is unaffected. It
// also returns the step that releases the stake of a closed account.
func setupStakeAllowance(ctx context.Context, cfg *config.Config, coordinatorDB, rewardsDB *sql.DB, billingStore *billing.Store, logger zerolog.Logger) (http.Handler, []prepaid.ClosureStep) {
	logger = logger.With().Str("subsystem", "stake_allowance").Logger()
	deps := stakeallowance.Deps{
		GatewayServiceToken: cfg.Auth.GatewayServiceToken,
		OwnedProviderIDs:    stakeallowance.OwnedProviderLookup(coordinatorDB),
		PayoutAddresses:     stakeallowance.PayoutAddressLookup(coordinatorDB),
		Logger:              logger,
	}
	if billingStore != nil {
		deps.Allowance = billingStore
	}
	var source billing.AllowanceStakeSource
	var closure []prepaid.ClosureStep
	if rewardsDB != nil {
		ledger, err := rewards.NewStakeLedger(rewardsDB,
			time.Duration(cfg.StakeAllowance.UnlockCooldownHours)*time.Hour,
			stakeallowance.ProviderOwnerLookup(coordinatorDB))
		if err != nil {
			logger.Warn().Err(err).Msg("SPEC-050 stake ledger unavailable")
		} else {
			deps.Ledger = ledger
			closure = append(closure, prepaid.ClosureStep{Name: "stake", Run: ledger.ReleaseAll})
			if billingStore != nil {
				deps.ReleaseIfClosed = releaseStakeIfClosed(billingStore, ledger.ReleaseAll)
			}
			source = stakeSourceAdapter{ledger: ledger}
			installRoutingStakeIdentity(billingStore, ledger, logger)
		}
	} else {
		logger.Warn().Msg("SPEC-050 stake ledger unavailable: malibu_emission.writer_dsn is not set")
	}
	if billingStore != nil {
		startAllowanceRefresher(ctx, billingStore, source, allowancePolicy(cfg.StakeAllowance),
			time.Duration(cfg.StakeAllowance.RefreshCheckIntervalSeconds)*time.Second, logger)
	}
	return stakeallowance.NewHandler(deps), closure
}

// installRoutingStakeIdentity adds the stake ledger as a dispatch ownership
// source (SPEC-002-R008). malibu_emission has no read-only DSN, so the read
// shares the rewards writer pool; billing caches positive identities for the
// process lifetime and bounds each read with RoutingStakeIdentityTimeout, so
// steady-state dispatch only reads Postgres for accounts that have not staked.
// A failed read falls back to the other ownership sources and is logged.
func installRoutingStakeIdentity(billingStore *billing.Store, ledger *rewards.StakeLedger, logger zerolog.Logger) {
	if billingStore == nil || ledger == nil {
		return
	}
	billingStore.SetRoutingStakeIdentityLookup(ledger.AccountStakeIdentity, func(accountID string, err error) {
		// A rewards outage fails every uncached read: log the first and
		// every hundredth so the outage is visible without a line per buyer.
		total := billingStore.RoutingStakeIdentityFallbacks()
		if total != 1 && total%100 != 0 {
			return
		}
		logger.Warn().Err(err).Str("account_id", accountID).Int64("fallbacks_total", total).
			Msg("SPEC-002-R008 stake identity read failed; ownership uses gateway identities, allowance grants and trust-pool owners")
	})
}

// releaseStakeIfClosed releases the stake of a closed account. If that or the
// check fails, it schedules the closure again, so that the closure worker
// releases it. Scheduling changes nothing for an account that is not closed.
func releaseStakeIfClosed(billingStore *billing.Store, release func(context.Context, string) error) func(context.Context, string) (bool, error) {
	return func(ctx context.Context, accountID string) (bool, error) {
		again := func(err error) error {
			// The failed step may have used up the deadline.
			dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer cancel()
			return errors.Join(err, billingStore.DeferAccountClosure(dctx, accountID, "stake", time.Now().UTC()))
		}
		closed, err := billingStore.AccountClosed(ctx, accountID)
		if err != nil {
			return false, again(err)
		}
		if !closed {
			return false, nil
		}
		releaseCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if err := release(releaseCtx, accountID); err != nil {
			return true, again(err)
		}
		return true, nil
	}
}

func allowancePolicy(c config.StakeAllowanceConfig) billing.AllowancePolicy {
	return billing.AllowancePolicy{
		DailyBudgetCredits:        c.DailyBudgetCredits,
		CreditsPerMALIBU:          c.CreditsPerMALIBU,
		PerAccountDailyCapCredits: c.PerAccountDailyCapCredits,
		MinStakeAge:               time.Duration(c.MinStakeAgeHours) * time.Hour,
	}
}

// stakeSourceAdapter presents the rewards stake ledger as billing's
// SPEC-050-R001 stake source.
type stakeSourceAdapter struct {
	ledger *rewards.StakeLedger
}

func (a stakeSourceAdapter) Name() string { return a.ledger.Name() }

func (a stakeSourceAdapter) EarningStakes(ctx context.Context, dayStart time.Time, minAge time.Duration) ([]billing.AllowanceStake, error) {
	stakes, err := a.ledger.EarningStakes(ctx, dayStart, minAge)
	if err != nil {
		return nil, err
	}
	out := make([]billing.AllowanceStake, 0, len(stakes))
	for _, s := range stakes {
		out = append(out, billing.AllowanceStake{AccountID: s.AccountID, GitHubUserID: s.GitHubUserID, Units: s.Units})
	}
	return out, nil
}

// startAllowanceRefresher records each UTC day's allowance at the first check
// after 00:00 UTC (SPEC-050-R005), renews this process's allowance lease,
// and closes allowance holds whose process stopped renewing (SPEC-050-R008). A run that fails is retried at the next check; a day
// already recorded is left unchanged.
func startAllowanceRefresher(ctx context.Context, store *billing.Store, source billing.AllowanceStakeSource, policy billing.AllowancePolicy, interval time.Duration, logger zerolog.Logger) {
	if interval <= 0 {
		interval = time.Minute
	}
	go func() {
		tick := func() {
			tickCtx, cancel := context.WithTimeout(ctx, interval)
			defer cancel()
			if err := store.RenewAllowanceProcessLease(tickCtx, time.Now().UTC()); err != nil {
				logger.Warn().Err(err).Msg("allowance process lease renewal failed")
			}
			// A hold is reaped only when its process missed three lease
			// renewals, so an overlapping process is never reaped.
			if closed, err := store.ReapAllowanceReservations(tickCtx, time.Now().UTC(), 3*interval); err != nil {
				logger.Warn().Err(err).Msg("allowance reservation reaper failed")
			} else if closed > 0 {
				logger.Info().Int64("closed", closed).Msg("stale allowance holds closed")
			}
			// The per-(account, day) allowance totals are a cache of sums;
			// days past the keep window are never read on the admit path.
			if pruned, err := store.PruneAllowanceDayTotals(tickCtx, time.Now().UTC(), 5000); err != nil {
				logger.Warn().Err(err).Msg("allowance day totals prune failed")
			} else if pruned > 0 {
				logger.Debug().Int64("pruned", pruned).Msg("allowance day totals pruned")
			}
			created, totals, err := store.RefreshAllowanceDay(tickCtx, time.Now().UTC(), source, policy)
			switch {
			case errors.Is(err, billing.ErrAllowanceStakeSourceUnavailable):
				logger.Debug().Msg("allowance refresh skipped: stake source unavailable")
			case err != nil:
				if tickCtx.Err() == nil {
					logger.Warn().Err(err).Msg("allowance refresh failed; retrying at next check")
				}
			case created:
				logger.Info().
					Int64("total_stake_units", totals.TotalStakeUnits).
					Int64("total_raw_credits", totals.TotalRawCredits).
					Int64("total_granted_credits", totals.TotalGrantedCredits).
					Int64("scale_ppm", totals.ScalePPM).
					Msg("allowance refresh recorded")
			}
		}
		tick()
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				tick()
			}
		}
	}()
}

func withStakeAllowance(base, stake http.Handler) http.Handler {
	if stake == nil {
		return base
	}
	mux := http.NewServeMux()
	mux.Handle(stakeallowance.Prefix, stake)
	mux.Handle("/", base)
	return mux
}

// registerAllowanceDayTotalsMetrics exposes how allowance balances were
// answered: from the O(1) per-(account, day) totals row, by seeding it inside
// an admit transaction, or by the full sums on a read path with no row. A
// steady state is almost all hits; seeds track first admits per account and
// day; fallbacks count only days with a grant on read paths, so a rising
// hits/(hits+seeds+fallbacks) gap is the signal, not no_grant traffic.
func registerAllowanceDayTotalsMetrics(reg prom.Registerer) {
	counter := func(name, help string, read func(billing.AllowanceDayTotalsStats) uint64) {
		reg.MustRegister(prom.NewCounterFunc(prom.CounterOpts{Name: name, Help: help}, func() float64 {
			return float64(read(billing.AllowanceDayTotalsCounters()))
		}))
	}
	counter("coordinator_allowance_day_totals_hits_total",
		"Allowance balances answered from the per-(account, day) totals row.",
		func(s billing.AllowanceDayTotalsStats) uint64 { return s.Hits })
	counter("coordinator_allowance_day_totals_seeds_total",
		"Per-(account, day) allowance totals rows seeded from the sums inside an admit transaction.",
		func(s billing.AllowanceDayTotalsStats) uint64 { return s.Seeds })
	counter("coordinator_allowance_day_totals_fallbacks_total",
		"Allowance balances for a day with a grant answered by the full sums because no totals row existed (read paths only; admits seed instead).",
		func(s billing.AllowanceDayTotalsStats) uint64 { return s.Fallbacks })
	counter("coordinator_allowance_day_totals_no_grant_total",
		"Allowance balances for a day without a grant, answered by empty index-range sums (ordinary prepaid traffic; not a cache miss).",
		func(s billing.AllowanceDayTotalsStats) uint64 { return s.NoGrant })
	counter("coordinator_allowance_day_totals_pruned_total",
		"Per-(account, day) allowance totals rows pruned past the keep window.",
		func(s billing.AllowanceDayTotalsStats) uint64 { return s.Pruned })
}

// registerMoneyDBSizeMetrics exposes the on-disk size of the money database
// and its WAL, read by stat at scrape time (no SQL, no lock), so disk growth
// can be alerted on before it fills the volume.
func registerMoneyDBSizeMetrics(reg prom.Registerer, dbPath string) {
	if dbPath == "" {
		return
	}
	gauge := func(name, help, path string) {
		reg.MustRegister(prom.NewGaugeFunc(prom.GaugeOpts{Name: name, Help: help}, func() float64 {
			fi, err := os.Stat(path)
			if err != nil {
				return 0
			}
			return float64(fi.Size())
		}))
	}
	gauge("coordinator_money_db_size_bytes", "Size in bytes of the coordinator money SQLite database file.", dbPath)
	gauge("coordinator_money_db_wal_size_bytes", "Size in bytes of the coordinator money SQLite WAL file (0 when absent).", dbPath+"-wal")
}
