package main

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/sqliteutil"
	"github.com/rs/zerolog"
)

// The coordinator database has never had sqlite_stat1, so SQLite plans every
// query from built-in guesses. The hot reads are pinned by plan tests that
// run without statistics; those tests also pass with statistics present.
// PRAGMA optimize gathers them with a bounded ANALYZE (analysis_limit) and
// afterwards re-analyzes only tables whose size moved a lot, so a run costs
// about the same however large the database grows.
type plannerStatsConfig struct {
	// FirstDelay lets startup work (index builds, backfills) settle first.
	FirstDelay time.Duration
	Interval   time.Duration
	// Retry is the wait after a run that yielded to traffic or found the
	// write lock busy.
	Retry time.Duration
	// LockWait bounds how long ANALYZE waits for the write lock held by
	// another connection.
	LockWait time.Duration
	Timeout  time.Duration
	// MaxDeferral bounds how long the job yields to money-path traffic.
	MaxDeferral   time.Duration
	AnalysisLimit int
}

func defaultPlannerStatsConfig() plannerStatsConfig {
	return plannerStatsConfig{
		FirstDelay:    10 * time.Minute,
		Interval:      6 * time.Hour,
		Retry:         5 * time.Minute,
		LockWait:      100 * time.Millisecond,
		Timeout:       time.Minute,
		MaxDeferral:   30 * time.Minute,
		AnalysisLimit: sqliteutil.DefaultPlannerStatsAnalysisLimit,
	}
}

type plannerStatsRunner func(ctx context.Context, lockWait time.Duration, analysisLimit int) error

func sqlitePlannerStatsRunner(db *sql.DB) plannerStatsRunner {
	return func(ctx context.Context, lockWait time.Duration, analysisLimit int) error {
		return sqliteutil.OptimizePlannerStats(ctx, db, lockWait, analysisLimit)
	}
}

// startPlannerStatsOptimizer runs PRAGMA optimize on the coordinator
// database: once after FirstDelay, then every Interval. It yields to
// money-path traffic like the other maintenance jobs (at most MaxDeferral).
func startPlannerStatsOptimizer(ctx context.Context, run plannerStatsRunner, idle moneySQLiteIdleTracker, logger zerolog.Logger, cfg plannerStatsConfig) {
	if run == nil || cfg.Interval <= 0 {
		return
	}
	go func() {
		attempts := newMoneySQLiteMaintenanceAttemptState(time.Now())
		timer := time.NewTimer(cfg.FirstDelay)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			now := time.Now()
			if shouldYieldMoneySQLiteMaintenance(idle, moneySQLiteMaintenanceMinIdle, attempts, cfg.MaxDeferral, now) {
				timer.Reset(cfg.Retry)
				continue
			}
			attempts.MarkAttempt(now)
			runCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
			err := run(runCtx, cfg.LockWait, cfg.AnalysisLimit)
			cancel()
			next := cfg.Interval
			switch {
			case err == nil:
				logger.Info().Dur("duration", time.Since(now)).Msg("sqlite planner statistics refreshed")
			case ctx.Err() != nil:
				return
			case errors.Is(err, sqliteutil.ErrPlannerStatsBusy):
				logger.Debug().Err(err).Msg("sqlite planner statistics refresh deferred: write lock busy")
				next = cfg.Retry
			default:
				logger.Warn().Err(err).Dur("duration", time.Since(now)).Msg("sqlite planner statistics refresh failed")
			}
			timer.Reset(next)
		}
	}()
}
