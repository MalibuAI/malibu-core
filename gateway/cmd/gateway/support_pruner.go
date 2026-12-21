package main

import (
	"context"
	"log/slog"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// supportVisitorPruner deletes unclaimed visitor support threads.
type supportVisitorPruner interface {
	PruneVisitorSupportTickets(ctx context.Context, idleBefore, humanIdleBefore time.Time, batch int) (int64, error)
}

const (
	supportVisitorPruneBatch      = 200
	supportVisitorPruneMaxBatches = 50
	// Threads a human still owns are kept this many times longer.
	supportVisitorHumanRetentionFactor = 3
)

// supportVisitorPrunePause spaces batches so the pruner never holds the
// single writer for long stretches.
var supportVisitorPrunePause = 100 * time.Millisecond

// runSupportVisitorPruner deletes anonymous web chat threads that were never
// claimed by an account and have not been updated for retention_days, so
// public chat cannot grow the database without bound.
func runSupportVisitorPruner(ctx context.Context, store supportVisitorPruner, cfg config.SupportConfig, interval time.Duration, guard ...func() (func(), bool)) {
	days := cfg.VisitorRetentionDays
	if days <= 0 {
		days = config.DefaultSupportVisitorRetentionDays
	}
	if interval <= 0 {
		interval = time.Hour
	}
	var enter func() (func(), bool)
	if len(guard) > 0 {
		enter = guard[0]
	}
	prune := func() {
		if enter != nil {
			leave, ok := enter()
			if !ok {
				return
			}
			defer leave()
		}
		now := time.Now().UTC()
		cutoff := now.Add(-time.Duration(days) * 24 * time.Hour)
		humanCutoff := now.Add(-time.Duration(days*supportVisitorHumanRetentionFactor) * 24 * time.Hour)
		var total int64
		for i := 0; i < supportVisitorPruneMaxBatches; i++ {
			if i > 0 {
				select {
				case <-ctx.Done():
					return
				case <-time.After(supportVisitorPrunePause):
				}
			}
			n, err := store.PruneVisitorSupportTickets(ctx, cutoff, humanCutoff, supportVisitorPruneBatch)
			if err != nil {
				slog.Warn("support visitor thread prune failed", "error", err)
				break
			}
			total += n
			if n < supportVisitorPruneBatch || ctx.Err() != nil {
				break
			}
		}
		if total > 0 {
			slog.Info("idle visitor support threads pruned", "count", total, "retention_days", days)
		}
	}
	prune()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			prune()
		}
	}
}
