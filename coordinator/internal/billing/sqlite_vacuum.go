package billing

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// vacuumPolicy bounds one incremental vacuum run: steps of StepPages pages,
// at most MaxSteps of them, never below KeepFree free pages, within Budget,
// each write transaction paced by the retention pacer (MaxHold, Pause).
type vacuumPolicy struct {
	StepPages int
	MaxSteps  int
	KeepFree  int64
	Budget    time.Duration
	MaxHold   time.Duration
	Pause     time.Duration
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
}

// boundedIncrementalVacuum is the one incremental vacuum loop of the
// coordinator billing database, shared by the nightly evidence retention and
// the routed retention job (which never run at once: they share
// evidenceRetentionRun). It never runs a full VACUUM and releases nothing
// outside auto_vacuum=INCREMENTAL; callers report the mode.
func boundedIncrementalVacuum(ctx context.Context, db *sql.DB, p vacuumPolicy) vacuumOutcome {
	var out vacuumOutcome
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
	pacer := newRetentionPacer(ctx, db, "incremental_vacuum", p.MaxHold, p.Pause, p.StepPages)
	pacer.size = min(retentionFirstPages, pacer.maxBatch)
	until := time.Now().Add(p.Budget)
	for out.Steps < p.MaxSteps {
		if ctx.Err() != nil || out.FreelistAfter <= p.KeepFree {
			break
		}
		n := int(min(int64(p.StepPages), out.FreelistAfter-p.KeepFree))
		done, err := vacuumPages(ctx, db, pacer, n, until)
		if err != nil {
			out.Err = err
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
