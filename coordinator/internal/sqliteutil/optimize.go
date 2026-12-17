package sqliteutil

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// DefaultPlannerStatsAnalysisLimit is the PRAGMA analysis_limit used by
// OptimizePlannerStats: ANALYZE samples about this many rows of each index
// instead of reading every row, so a run costs roughly the same however large
// the tables are. SQLite recommends 100 to 1000.
const DefaultPlannerStatsAnalysisLimit = 400

// ErrPlannerStatsBusy means another connection held the write lock longer
// than the lock wait; a later run tries again.
var ErrPlannerStatsBusy = errors.New("sqliteutil: planner stats: database busy")

// OptimizePlannerStats runs PRAGMA optimize on one connection of db so the
// query planner has sqlite_stat1 statistics. Mask 0x10002 lets SQLite check
// every table, not only those this connection has queried, and run ANALYZE on
// the ones it judges stale: tables never analyzed, and tables whose size moved
// a lot since their last analysis. analysisLimit bounds each ANALYZE (see
// DefaultPlannerStatsAnalysisLimit).
//
// ANALYZE writes sqlite_stat1 and so takes the write lock. The connection's
// busy_timeout is lowered to lockWait for the run, so the job gives up
// (ErrPlannerStatsBusy) instead of queueing behind application writes. The
// connection's busy_timeout and analysis_limit are restored before it returns
// to the pool; a connection whose settings cannot be restored is discarded.
func OptimizePlannerStats(ctx context.Context, db *sql.DB, lockWait time.Duration, analysisLimit int) (err error) {
	if db == nil {
		return fmt.Errorf("sqliteutil: nil db")
	}
	if analysisLimit <= 0 {
		analysisLimit = DefaultPlannerStatsAnalysisLimit
	}
	waitMS := lockWait.Milliseconds()
	if waitMS < 1 {
		waitMS = 1
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var prevBusy, prevLimit int64
	if err := conn.QueryRowContext(ctx, `PRAGMA busy_timeout`).Scan(&prevBusy); err != nil {
		return err
	}
	if err := conn.QueryRowContext(ctx, `PRAGMA analysis_limit`).Scan(&prevLimit); err != nil {
		return err
	}
	defer func() {
		restore := context.Background()
		_, berr := conn.ExecContext(restore, `PRAGMA busy_timeout = `+strconv.FormatInt(prevBusy, 10))
		_, lerr := conn.ExecContext(restore, `PRAGMA analysis_limit = `+strconv.FormatInt(prevLimit, 10))
		if rerr := errors.Join(berr, lerr); rerr != nil {
			discard(conn)
			if err == nil {
				err = rerr
			}
		}
	}()
	// Set only once the restore is in place.
	if _, err := conn.ExecContext(ctx, `PRAGMA busy_timeout = `+strconv.FormatInt(waitMS, 10)); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA analysis_limit = `+strconv.Itoa(analysisLimit)); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA optimize = 0x10002`); err != nil {
		msg := err.Error()
		if strings.Contains(msg, "database is locked") || strings.Contains(msg, "database table is locked") || strings.Contains(msg, "SQLITE_BUSY") {
			return fmt.Errorf("%w: %v", ErrPlannerStatsBusy, err)
		}
		return err
	}
	return nil
}
