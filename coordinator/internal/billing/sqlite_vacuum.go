package billing

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// retentionMaxVacuumPagesPerTx caps the pages one PRAGMA incremental_vacuum
// transaction releases (1 MiB of 4 KiB pages), whatever StepPages and the
// pacer's growth say. Each such transaction is one atomic write on the
// database's only writer connection; on a file larger than RAM a much larger
// one can stall live hold admission and close for its whole duration.
const retentionMaxVacuumPagesPerTx = 256

// vacuumPolicy bounds one incremental vacuum run: steps of StepPages pages,
// at most MaxSteps of them, never below KeepFree free pages, within Budget,
// each write transaction paced by the retention pacer (MaxHold, Pause) and
// at most retentionMaxVacuumPagesPerTx pages. MayRun, when set, is asked
// before every transaction (and during WAL waits); an error ends the run
// with that error in vacuumOutcome.Err.
type vacuumPolicy struct {
	StepPages int
	MaxSteps  int
	KeepFree  int64
	Budget    time.Duration
	MaxHold   time.Duration
	Pause     time.Duration
	MayRun    func() error
}

// vacuumOutcome is what boundedIncrementalVacuum did.
type vacuumOutcome struct {
	Mode           int
	ModeName       string
	ModeUnreadable bool
	FreelistBefore int64
	FreelistAfter  int64
	Steps          int
	Err            error
	// Pacer figures of the vacuum transactions: how many, the longest one, how many a
	// live write waited for, and the time spent waiting for the WAL.
	Batches          int
	LongestHold      time.Duration
	ContendedBatches int
	WALWaited        time.Duration
}

// boundedIncrementalVacuum is the one incremental vacuum loop of the
// coordinator billing database, shared by the nightly evidence retention and
// the routed retention job (which never run at once: they share
// evidenceRetentionRun). It never runs a full VACUUM and releases nothing
// outside auto_vacuum=INCREMENTAL; callers report the mode.
func boundedIncrementalVacuum(ctx context.Context, db *sql.DB, p vacuumPolicy) (out vacuumOutcome) {
	if err := db.QueryRowContext(ctx, `PRAGMA auto_vacuum`).Scan(&out.Mode); err != nil {
		out.ModeName, out.ModeUnreadable, out.Mode = "unknown", true, -1
		return out
	}
	switch out.Mode {
	case 0:
		out.ModeName = "none"
	case 1:
		out.ModeName = "full"
	case 2:
		out.ModeName = "incremental"
	default:
		out.ModeName = fmt.Sprintf("unknown(%d)", out.Mode)
	}
	_ = db.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&out.FreelistBefore)
	out.FreelistAfter = out.FreelistBefore
	if out.Mode != 2 || p.StepPages <= 0 {
		return out
	}
	pacer := newRetentionPacer(ctx, db, "incremental_vacuum", p.MaxHold, p.Pause, min(p.StepPages, retentionMaxVacuumPagesPerTx))
	pacer.size = min(retentionFirstPages, pacer.maxBatch)
	pacer.mayRun = p.MayRun
	defer func() {
		out.Batches = pacer.batches
		out.LongestHold = pacer.longestHold
		out.ContendedBatches = pacer.contendedBatches
		out.WALWaited = pacer.walWaited
	}()
	until := time.Now().Add(p.Budget)
	for out.Steps < p.MaxSteps {
		if ctx.Err() != nil || out.FreelistAfter <= p.KeepFree {
			break
		}
		n := int(min(int64(p.StepPages), out.FreelistAfter-p.KeepFree))
		done, err := vacuumPages(ctx, db, pacer, n, until)
		if err != nil {
			out.Err = err
			// Transactions before the failing one (or the kill switch) did
			// commit: report the freelist as it is now.
			if ctx.Err() == nil {
				_ = db.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&out.FreelistAfter)
			}
			break
		}
		if done {
			out.Steps++
		}
		if err := db.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&out.FreelistAfter); err != nil {
			break
		}
		if !done {
			break
		}
	}
	return out
}
