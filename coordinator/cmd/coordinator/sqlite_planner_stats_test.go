package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/augstar/macprovider-coordinator/internal/sqliteutil"
	"github.com/rs/zerolog"
)

func fastPlannerStatsConfig() plannerStatsConfig {
	return plannerStatsConfig{
		FirstDelay:    10 * time.Millisecond,
		Interval:      time.Hour,
		Retry:         20 * time.Millisecond,
		LockWait:      10 * time.Millisecond,
		Timeout:       time.Second,
		MaxDeferral:   time.Hour,
		AnalysisLimit: 100,
	}
}

func waitForCalls(t *testing.T, calls *atomic.Int64, want int64, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for calls.Load() < want && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := calls.Load(); got < want {
		t.Fatalf("runs=%d want at least %d", got, want)
	}
}

// One run after the first delay, then nothing until the interval; the
// configured lock wait and analysis limit reach the runner.
func TestPlannerStatsOptimizerRunsOnceThenWaitsForInterval(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int64
	cfg := fastPlannerStatsConfig()
	startPlannerStatsOptimizer(ctx, func(_ context.Context, lockWait time.Duration, limit int) error {
		if lockWait != cfg.LockWait || limit != cfg.AnalysisLimit {
			t.Errorf("runner got lockWait=%s limit=%d", lockWait, limit)
		}
		calls.Add(1)
		return nil
	}, nil, zerolog.Nop(), cfg)
	waitForCalls(t, &calls, 1, time.Second)
	time.Sleep(100 * time.Millisecond)
	if got := calls.Load(); got != 1 {
		t.Fatalf("runs=%d before the interval, want 1", got)
	}
}

// A busy write lock retries after Retry, not after the full interval.
func TestPlannerStatsOptimizerRetriesWhenBusy(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int64
	startPlannerStatsOptimizer(ctx, func(context.Context, time.Duration, int) error {
		if calls.Add(1) < 3 {
			return fmt.Errorf("%w: test", sqliteutil.ErrPlannerStatsBusy)
		}
		return nil
	}, nil, zerolog.Nop(), fastPlannerStatsConfig())
	waitForCalls(t, &calls, 3, 2*time.Second)
	time.Sleep(100 * time.Millisecond)
	if got := calls.Load(); got != 3 {
		t.Fatalf("runs=%d after success, want 3", got)
	}
}

// Under money-path traffic the job yields until MaxDeferral has passed since
// its last attempt, then runs anyway.
func TestPlannerStatsOptimizerYieldsToTrafficUpToMaxDeferral(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls atomic.Int64
	cfg := fastPlannerStatsConfig()
	cfg.MaxDeferral = 200 * time.Millisecond
	start := time.Now()
	startPlannerStatsOptimizer(ctx, func(context.Context, time.Duration, int) error {
		calls.Add(1)
		return nil
	}, busyIdleTracker{}, zerolog.Nop(), cfg)
	waitForCalls(t, &calls, 1, 2*time.Second)
	if elapsed := time.Since(start); elapsed < cfg.MaxDeferral {
		t.Fatalf("ran after %s under traffic, want at least %s", elapsed, cfg.MaxDeferral)
	}
}

// A failed run waits for the interval; cancelling ctx stops the loop.
func TestPlannerStatsOptimizerFailureWaitsAndStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var calls atomic.Int64
	startPlannerStatsOptimizer(ctx, func(context.Context, time.Duration, int) error {
		calls.Add(1)
		return errors.New("boom")
	}, nil, zerolog.Nop(), fastPlannerStatsConfig())
	waitForCalls(t, &calls, 1, time.Second)
	time.Sleep(100 * time.Millisecond)
	if got := calls.Load(); got != 1 {
		t.Fatalf("runs=%d after a failure, want 1 until the interval", got)
	}
	cancel()
}

// The production runner works on the coordinator's own database pool.
func TestSQLitePlannerStatsRunnerOnCoordinatorStore(t *testing.T) {
	store, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "coordinator.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if err := sqlitePlannerStatsRunner(store.DB())(context.Background(), 100*time.Millisecond, sqliteutil.DefaultPlannerStatsAnalysisLimit); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := store.DB().QueryRow(`SELECT COUNT(*) FROM request_log`).Scan(&n); err != nil {
		t.Fatalf("store unusable after the run: %v", err)
	}
}
