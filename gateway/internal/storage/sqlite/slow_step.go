package sqlite

import (
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// Slow-step warnings (AGENTS.md "SQLite Hygiene", Epic #355). A maintenance
// or prune step on gateway.db that takes longer than the threshold
// logs one warning, long before any watchdog fires. The warning carries only
// the operation name (a call-site constant), the duration and a row count:
// never ids, keys, accounts or SQL arguments.
const (
	// DefaultSlowStepThreshold is the threshold until SetSlowStepThreshold
	// is called.
	DefaultSlowStepThreshold = 500 * time.Millisecond
	// SlowStepLogInterval is the longest rate at which one operation logs.
	SlowStepLogInterval = time.Minute
	// slowStepMaxOps bounds the per-operation state. Operation names are
	// constants, so this is never reached in practice; past it, unseen
	// operations share one bucket.
	slowStepMaxOps     = 256
	slowStepOverflowOp = "other"
)

// SlowStepLogger rate-limits slow-step warnings to one per operation per
// interval. The zero value is not usable; use NewSlowStepLogger.
type SlowStepLogger struct {
	threshold atomic.Int64 // nanoseconds; <= 0 disables
	interval  time.Duration
	now       func() time.Time
	emit      func(op string, d time.Duration, rows int64, suppressed int64)

	mu    sync.Mutex
	state map[string]*slowStepState
}

type slowStepState struct {
	last       time.Time
	suppressed int64
}

// NewSlowStepLogger returns a logger with the given threshold that writes
// through emit (slog.Warn when nil).
func NewSlowStepLogger(threshold time.Duration, emit func(op string, d time.Duration, rows int64, suppressed int64)) *SlowStepLogger {
	if emit == nil {
		emit = slogSlowStep
	}
	l := &SlowStepLogger{interval: SlowStepLogInterval, now: time.Now, emit: emit, state: map[string]*slowStepState{}}
	l.threshold.Store(int64(threshold))
	return l
}

// SetThreshold changes the threshold; zero or negative turns warnings off.
func (l *SlowStepLogger) SetThreshold(d time.Duration) { l.threshold.Store(int64(d)) }

// Threshold is the current threshold.
func (l *SlowStepLogger) Threshold() time.Duration { return time.Duration(l.threshold.Load()) }

// Observe records one finished step of op that took d and touched rows rows
// (negative when unknown). It reports whether a warning was written.
func (l *SlowStepLogger) Observe(op string, d time.Duration, rows int64) bool {
	threshold := time.Duration(l.threshold.Load())
	if threshold <= 0 || d < threshold || op == "" {
		return false
	}
	now := l.now()
	l.mu.Lock()
	st, ok := l.state[op]
	if !ok {
		if len(l.state) >= slowStepMaxOps {
			op = slowStepOverflowOp
			st = l.state[op]
		}
		if st == nil {
			st = &slowStepState{}
			l.state[op] = st
		}
	}
	if !st.last.IsZero() && now.Sub(st.last) < l.interval {
		st.suppressed++
		l.mu.Unlock()
		return false
	}
	suppressed := st.suppressed
	st.last, st.suppressed = now, 0
	l.mu.Unlock()
	l.emit(op, d, rows, suppressed)
	return true
}

func slogSlowStep(op string, d time.Duration, rows int64, suppressed int64) {
	slog.Warn("sqlite_slow_step",
		"event", "sqlite_slow_step",
		"op", op,
		"duration_ms", d.Milliseconds(),
		"rows", rows,
		"suppressed_since_last", suppressed,
	)
}

var slowSteps atomic.Pointer[SlowStepLogger]

func init() { slowSteps.Store(NewSlowStepLogger(DefaultSlowStepThreshold, nil)) }

// SetSlowStepThreshold sets the process-wide slow-step threshold (config
// storage.slow_step_warn_ms); zero turns the warnings off.
func SetSlowStepThreshold(d time.Duration) { slowSteps.Load().SetThreshold(d) }

// ObserveSlowStep reports one write step to the process-wide logger. op must
// be a call-site constant; rows is a count (negative when unknown).
func ObserveSlowStep(op string, d time.Duration, rows int64) {
	slowSteps.Load().Observe(op, d, rows)
}
