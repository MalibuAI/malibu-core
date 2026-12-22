package router

import (
	"fmt"
	"strings"
	"sync/atomic"
	"time"
)

// backgroundStep names one step of the periodic settlement work. The set is
// fixed: a step is a metric label, never an account or request ID.
type backgroundStep int

const (
	stepJournalScan backgroundStep = iota
	stepStaleDispatchArms
	stepStaleClaims
	stepJournalPrune
	stepListDueHolds
	stepReconcileHolds
	stepBacklogStats
	stepPeerSweep
	backgroundStepCount
)

var backgroundStepNames = [backgroundStepCount]string{
	stepJournalScan:       "journal_scan",
	stepStaleDispatchArms: "stale_dispatch_arms",
	stepStaleClaims:       "stale_claims",
	stepJournalPrune:      "journal_prune",
	stepListDueHolds:      "list_due_holds",
	stepReconcileHolds:    "reconcile_holds",
	stepBacklogStats:      "backlog_stats",
	stepPeerSweep:         "peer_sweep",
}

// backgroundStepTimes keeps the last and the longest duration of each step.
// A duration includes any wait for a database connection, so a long step can
// be the one that waited; gateway_db_write_hold_* times the holders. A
// reconcile pass an operator starts is timed too.
type backgroundStepTimes struct {
	last [backgroundStepCount]atomic.Int64
	max  [backgroundStepCount]atomic.Int64
}

func (b *backgroundStepTimes) record(step backgroundStep, d time.Duration) {
	b.last[step].Store(int64(d))
	for {
		cur := b.max[step].Load()
		if int64(d) <= cur || b.max[step].CompareAndSwap(cur, int64(d)) {
			return
		}
	}
}

// since records the time from start; use it as `defer b.since(step, time.Now())`.
func (b *backgroundStepTimes) since(step backgroundStep, start time.Time) {
	b.record(step, time.Since(start))
}

func (b *backgroundStepTimes) prometheus() string {
	var out strings.Builder
	write := func(name, help string, values *[backgroundStepCount]atomic.Int64) {
		fmt.Fprintf(&out, "# HELP %s %s\n# TYPE %s gauge\n", name, help, name)
		for step, label := range backgroundStepNames {
			fmt.Fprintf(&out, "%s{step=%q} %.6f\n", name, label, time.Duration(values[step].Load()).Seconds())
		}
	}
	write("gateway_background_step_last_seconds",
		"Duration of the last run of a settlement background step, connection waits included.", &b.last)
	write("gateway_background_step_max_seconds",
		"Longest run of a settlement background step since the process started, connection waits included.", &b.max)
	return out.String()
}

// RecordPeerSweep records the duration of one periodic dead-peer sweep, which
// cmd/gateway runs.
func (s *Server) RecordPeerSweep(d time.Duration) {
	s.backgroundSteps.record(stepPeerSweep, d)
}
