package billing

import (
	"context"
	"database/sql"
	"path/filepath"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/sqliteutil"
)

// SPEC-022 R-15.5 pacing. Retention, the ledger rollup, and incremental
// vacuum share the database's one writer connection with every live money
// write, and background writers give up after 200 ms. The pacer keeps each
// retention transaction near a target duration, leaves the connection free between transactions, pauses
// longer when a live write had to wait for one, and stops writing while the
// WAL is above the size at which the checkpointer truncates it.
const (
	// retentionMaxWriteHold is the target duration of one transaction. A
	// single request is never split, so one large request can exceed it.
	retentionMaxWriteHold = 50 * time.Millisecond
	// retentionFirstBatch sizes a run's first transaction; retentionFirstPages
	// does the same for incremental vacuum, in pages.
	retentionFirstBatch = 5
	retentionFirstPages = 128
	// retentionIdlePauseFactor bounds the pause after a transaction no live
	// write waited for to this multiple of its duration.
	retentionIdlePauseFactor = 2
	// retentionWALWaitMax bounds one wait for the WAL to shrink, and
	// retentionWALWaitRetry is how long the pacer writes on after a wait that
	// ran out: a reader can pin the WAL for longer than retention may stall.
	// Above retentionWALHardFactor times the limit it never writes on.
	retentionWALWaitMax    = time.Minute
	retentionWALWaitRetry  = 5 * time.Minute
	retentionWALPoll       = 250 * time.Millisecond
	retentionWALHardFactor = 4
)

// retentionPacer paces one run. It is used by one goroutine.
type retentionPacer struct {
	db       *sql.DB
	now      func() time.Time
	sleep    func(context.Context, time.Duration) error
	maxHold  time.Duration
	pause    time.Duration
	maxBatch int
	// mayRun, when set, ends a long wait for the WAL early: it fails once the
	// job is disabled or out of time.
	mayRun func() error
	// op names the job in slow-step warnings (a constant, never an id).
	op string

	walPath     string
	walLimit    int64
	walWaitMax  time.Duration
	walNoWaitTo time.Time

	size      int // items (requests, or vacuum pages) the next transaction asks for
	lastHold  time.Duration
	contended bool

	longestHold      time.Duration
	batches          int
	contendedBatches int
	walWaited        time.Duration
}

func newRetentionPacer(ctx context.Context, db *sql.DB, op string, maxHold, pause time.Duration, maxBatch int) *retentionPacer {
	p := &retentionPacer{
		db: db, op: op, now: time.Now, sleep: sleepContext, maxHold: maxHold, pause: pause, maxBatch: max(maxBatch, 1),
		walLimit: sqliteutil.WALTruncateBytes, walWaitMax: retentionWALWaitMax,
	}
	p.size = min(retentionFirstBatch, p.maxBatch)
	if p.maxHold <= 0 {
		p.maxHold = retentionMaxWriteHold
	}
	// Without a database file (in-memory, or unreadable) there is no WAL to
	// watch.
	if file, err := mainDatabaseFile(ctx, db); err == nil && filepath.IsAbs(file) {
		p.walPath = file
	}
	return p
}

// wait runs before each transaction: it pauses after the previous one, then
// waits for an oversized WAL to shrink, for at most the run's remaining
// budget.
func (p *retentionPacer) wait(ctx context.Context, remaining time.Duration) error {
	if p.batches > 0 {
		pause := p.pause
		if !p.contended {
			pause = min(pause, retentionIdlePauseFactor*p.lastHold)
		}
		if err := p.sleep(ctx, pause); err != nil {
			return err
		}
	}
	size := p.walSize()
	hard := size > retentionWALHardFactor*p.walLimit
	if size <= p.walLimit || (!hard && p.now().Before(p.walNoWaitTo)) {
		return ctx.Err()
	}
	began := p.now()
	defer func() { p.walWaited += p.now().Sub(began) }()
	for p.now().Sub(began) < remaining && (hard || p.now().Sub(began) < p.walWaitMax) {
		if err := p.sleep(ctx, retentionWALPoll); err != nil {
			return err
		}
		if p.mayRun != nil {
			if err := p.mayRun(); err != nil {
				return err
			}
		}
		size = p.walSize()
		if size <= p.walLimit {
			return nil
		}
		hard = size > retentionWALHardFactor*p.walLimit
	}
	p.walNoWaitTo = p.now().Add(retentionWALWaitRetry)
	return nil
}

func (p *retentionPacer) walSize() int64 {
	if p.walPath == "" {
		return 0
	}
	return sqliteutil.WALFileSize(p.walPath)
}

// retentionHoldTimer measures one transaction, from the moment it owns the
// writer connection.
type retentionHoldTimer struct {
	p     *retentionPacer
	began time.Time
	waits int64
}

// begin is called when the transaction owns the writer connection.
func (p *retentionPacer) begin() retentionHoldTimer {
	return retentionHoldTimer{p: p, began: p.now(), waits: p.db.Stats().WaitCount}
}

// spent reports whether a transaction that already handled n requests should
// commit now instead of taking another.
func (h retentionHoldTimer) spent(n int) bool {
	return n > 0 && h.p.now().Sub(h.began) >= h.p.maxHold
}

// end records a finished transaction of n items and sizes the next one: twice
// as many after one that stayed inside the target duration, half as many after
// one that took more than twice as long. A transaction of requests also stops
// itself at the target (see spent).
// Any caller that queued for the writer connection meanwhile counts as
// contention; writers on another handle to the same file, which wait inside
// SQLite, are not seen, so the count is a lower bound.
func (h retentionHoldTimer) end(n int) {
	p := h.p
	p.batches++
	p.lastHold = p.now().Sub(h.began)
	p.longestHold = max(p.longestHold, p.lastHold)
	p.contended = p.db.Stats().WaitCount > h.waits
	if p.contended {
		p.contendedBatches++
	}
	// The transaction held the writer for lastHold: warn when that is slow
	// (rate-limited; job name, duration and item count only).
	sqliteutil.ObserveSlowStep(p.op, p.lastHold, int64(n))
	switch {
	case p.lastHold < p.maxHold:
		p.size = min(max(2*n, 1), p.maxBatch)
	case p.lastHold < 2*p.maxHold:
		p.size = max(n, 1)
	default:
		p.size = max(n/2, 1)
	}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// mainDatabaseFile is the path of the main database file, "" when it has none.
func mainDatabaseFile(ctx context.Context, db *sql.DB) (string, error) {
	rows, err := db.QueryContext(ctx, `PRAGMA database_list`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	path := ""
	for rows.Next() {
		var seq int
		var name, file string
		if err := rows.Scan(&seq, &name, &file); err != nil {
			return "", err
		}
		if name == "main" {
			path = file
		}
	}
	return path, rows.Err()
}
