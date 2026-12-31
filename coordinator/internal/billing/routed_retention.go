package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"sync"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/sqliteutil"
)

// Epic #355 routed retention. prepaid_request_keys keeps one row per prepaid
// request for the SPEC-052-R006 key budgets. A row matters only while the
// request's cost can still change: while one of its holds is open. Once every
// hold closed, the key's running spend (prepaid_key_budgets.spent_credits)
// already holds the request's cost, and a charged cost never changes again
// (the charge tables are append-only). The row is then read only by the
// activity views, which never reach back more than 30 days (and no further
// than storage.request_log_retention_days), and by a key reset, which only
// rebases rows whose hold is still open.
//
// This job deletes such rows once they are older than
// billing.routed_retention.retention_days (default 45, at least 35), walking the table in rowid order from a
// persisted watermark in short, paced BEGIN IMMEDIATE transactions, and then
// releases free pages with bounded incremental_vacuum steps. Every deletion
// re-checks, in the delete transaction, that the row is closed and that no
// hold of the request is open, so a row is never deleted while it can still
// count toward a key.
//
// The money record is not touched: routed_billing_charges,
// routed_charge_suppliers, routed_holds, payments, deposits and overdrafts
// stay (prepaid_ledger_totals is rebuilt from them, and routed_holds is the
// request_id admission guard).
//
// The job shares the evidence retention single-flight lock, so its vacuum
// step never overlaps the nightly retention's.

// The job's cursors live in routed_retention_meta (name TEXT PRIMARY KEY,
// value INTEGER). Its SQL names the table literally, so the schema checker
// and the query-plan gate can read every statement.
const (
	// routedRetentionPRKWatermark is the highest prepaid_request_keys rowid
	// the walk has passed: every row at or below it was deleted or kept
	// because a hold of its request was still open.
	routedRetentionPRKWatermark = "prepaid_request_keys_rowid"
	// routedRetentionPRKRecheck is the re-check lap's cursor over the rows
	// at or below the watermark: the ones the walk kept because a hold was
	// still open. A row whose hold has since closed is deleted on the lap.
	routedRetentionPRKRecheck = "prepaid_request_keys_recheck_rowid"
	// routedRetentionMaxScanPerTx bounds the rows one transaction reads,
	// deleted or not, so a long run of kept rows cannot hold the writer.
	routedRetentionMaxScanPerTx = 5000
)

// RoutedRetentionOptions are the effective billing.routed_retention settings.
type RoutedRetentionOptions struct {
	Enabled               bool
	Retention             time.Duration
	Interval              time.Duration
	PassBudget            time.Duration
	BatchSize             int
	BatchPause            time.Duration
	VacuumMaxPagesPerPass int
	VacuumKeepFreePages   int64
	VacuumBudget          time.Duration
	// MaxWriteHold is the target duration of one transaction (zero:
	// retentionMaxWriteHold).
	MaxWriteHold time.Duration
}

// RoutedRetentionOptionsFromConfig derives the options from coordinator config.
func RoutedRetentionOptionsFromConfig(rc config.RoutedRetentionConfig) RoutedRetentionOptions {
	return RoutedRetentionOptions{
		Enabled:               rc.Enabled,
		Retention:             time.Duration(rc.RetentionDays) * 24 * time.Hour,
		Interval:              time.Duration(rc.IntervalSeconds) * time.Second,
		PassBudget:            time.Duration(rc.PassBudgetSeconds) * time.Second,
		BatchSize:             rc.BatchSize,
		BatchPause:            time.Duration(rc.BatchPauseMS) * time.Millisecond,
		VacuumMaxPagesPerPass: rc.VacuumMaxPagesPerPass,
		VacuumKeepFreePages:   int64(rc.VacuumKeepFreePages),
		VacuumBudget:          time.Duration(rc.VacuumBudgetSeconds) * time.Second,
	}
}

// minRoutedRetention is the code floor of the retention window, whatever the
// configuration says: past the 30-day activity window and a monthly key
// budget period.
const minRoutedRetention = time.Duration(config.MinRoutedRetentionDays) * 24 * time.Hour

func (o RoutedRetentionOptions) normalized() RoutedRetentionOptions {
	if o.Retention < minRoutedRetention {
		o.Retention = minRoutedRetention
	}
	if o.Interval <= 0 {
		o.Interval = 15 * time.Minute
	}
	if o.PassBudget <= 0 {
		o.PassBudget = time.Minute
	}
	o.BatchSize = min(max(o.BatchSize, 1), routedRetentionMaxScanPerTx)
	if o.BatchPause < 0 {
		o.BatchPause = 0
	}
	if o.VacuumMaxPagesPerPass < 0 {
		o.VacuumMaxPagesPerPass = 0
	}
	if o.VacuumKeepFreePages < 0 {
		o.VacuumKeepFreePages = 0
	}
	if o.VacuumBudget <= 0 {
		o.VacuumBudget = time.Minute
	}
	return o
}

// RoutedRetentionReport is one pass.
type RoutedRetentionReport struct {
	Status string `json:"status"`
	// CutoffUTC is the pass's cutoff: rows created before it may go.
	CutoffUTC string `json:"cutoff_utc"`
	// ScannedRows and DeletedRows count prepaid_request_keys rows read and
	// deleted by the main walk; KeptRows are rows the walk passed without
	// deleting them: a hold still open, or the table's newest row, which is
	// always kept (an idle table reports 1 every pass).
	ScannedRows int64 `json:"scanned_rows"`
	DeletedRows int64 `json:"deleted_rows"`
	KeptRows    int64 `json:"kept_rows"`
	// Watermark is the rowid the walk reached; CaughtUp reports that it met
	// the cutoff (rows younger than it, or the end of the table).
	Watermark int64 `json:"watermark"`
	CaughtUp  bool  `json:"caught_up"`
	// RecheckedRows and RecheckDeletedRows are the re-check lap's rows read
	// and deleted (they are in ScannedRows and DeletedRows too);
	// RecheckLapDone reports that the pass finished a lap.
	RecheckedRows      int64 `json:"rechecked_rows"`
	RecheckDeletedRows int64 `json:"recheck_deleted_rows"`
	RecheckLapDone     bool  `json:"recheck_lap_done"`
	// PassBudgetSpent reports that the pass stopped on its time budget.
	PassBudgetSpent    bool  `json:"pass_budget_spent"`
	Batches            int   `json:"batches"`
	LongestWriteHoldMS int64 `json:"longest_write_hold_ms"`
	ContendedBatches   int   `json:"contended_batches"`
	WALWaitMS          int64 `json:"wal_wait_ms"`
	// Vacuum: auto_vacuum mode, free pages before and after, pages released.
	AutoVacuumMode string `json:"auto_vacuum_mode"`
	FreelistBefore int64  `json:"freelist_pages_before"`
	FreelistAfter  int64  `json:"freelist_pages_after"`
	PagesReclaimed int64  `json:"pages_reclaimed"`
	VacuumSkipped  string `json:"vacuum_skipped,omitempty"`
	VacuumError    string `json:"vacuum_error,omitempty"`
	DurationMS     int64  `json:"duration_ms"`
	Error          string `json:"error,omitempty"`
}

const (
	RoutedRetentionStatusDone     = "done"
	RoutedRetentionStatusDisabled = "disabled"
	RoutedRetentionStatusBusy     = "busy"
	RoutedRetentionStatusError    = "error"
)

// RoutedRetention runs the job for one billing store.
type RoutedRetention struct {
	store *Store

	mu   sync.Mutex
	opts *RoutedRetentionOptions
}

// NewRoutedRetention returns the job for store; SetOptions arms it.
func NewRoutedRetention(store *Store) *RoutedRetention {
	return &RoutedRetention{store: store}
}

// SetOptions installs options (startup and SIGHUP).
func (r *RoutedRetention) SetOptions(opts RoutedRetentionOptions) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	copied := opts
	r.opts = &copied
}

func (r *RoutedRetention) options() (RoutedRetentionOptions, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.opts == nil {
		return RoutedRetentionOptions{}, false
	}
	return *r.opts, true
}

// Start runs a pass every interval until ctx ends. The first pass waits one
// interval, so a restart never adds work to startup.
func (r *RoutedRetention) Start(ctx context.Context, logf func(RoutedRetentionReport, error)) {
	if r == nil || r.store == nil {
		return
	}
	go func() {
		for {
			interval := 15 * time.Minute
			if opts, ok := r.options(); ok {
				interval = opts.normalized().Interval
			}
			if err := sleepContext(ctx, interval); err != nil {
				return
			}
			opts, ok := r.options()
			if !ok || !opts.Enabled {
				continue
			}
			report, err := r.RunPass(ctx, opts)
			if report.Status == RoutedRetentionStatusBusy {
				continue
			}
			if logf == nil {
				log.Print(routedRetentionLogLine(report))
			} else {
				logf(report, err)
			}
		}
	}()
}

func routedRetentionLogLine(r RoutedRetentionReport) string {
	level := "info"
	if r.Error != "" || r.VacuumError != "" {
		level = "warn"
	}
	return fmt.Sprintf("routed retention: level=%s status=%s cutoff=%s scanned_rows=%d deleted_rows=%d kept_rows=%d watermark=%d caught_up=%t rechecked_rows=%d recheck_deleted_rows=%d recheck_lap_done=%t pass_budget_spent=%t batches=%d longest_write_hold_ms=%d contended_batches=%d wal_wait_ms=%d auto_vacuum=%s freelist_before=%d freelist_after=%d pages_reclaimed=%d vacuum_skipped=%q vacuum_error=%q duration_ms=%d reason=%q",
		level, r.Status, r.CutoffUTC, r.ScannedRows, r.DeletedRows, r.KeptRows, r.Watermark, r.CaughtUp, r.RecheckedRows, r.RecheckDeletedRows, r.RecheckLapDone, r.PassBudgetSpent, r.Batches, r.LongestWriteHoldMS, r.ContendedBatches, r.WALWaitMS, r.AutoVacuumMode, r.FreelistBefore, r.FreelistAfter, r.PagesReclaimed, r.VacuumSkipped, r.VacuumError, r.DurationMS, r.Error)
}

// RunPass deletes eligible rows until the walk meets the cutoff and the
// re-check lap ends, or the pass budget is spent, then runs the bounded vacuum
// step, which has its own budget: a pass holds the shared lock for at most
// pass_budget_seconds + vacuum_budget_seconds (two minutes by default). The
// vacuum runs after a spent budget too, so the file shrinks while a backlog
// drains. It returns status busy
// without doing anything while evidence retention or the ledger rollup runs.
func (r *RoutedRetention) RunPass(ctx context.Context, opts RoutedRetentionOptions) (report RoutedRetentionReport, err error) {
	s := r.store
	if !opts.Enabled {
		return RoutedRetentionReport{Status: RoutedRetentionStatusDisabled}, nil
	}
	if !s.evidenceRetentionRun.TryLock() {
		return RoutedRetentionReport{Status: RoutedRetentionStatusBusy}, nil
	}
	defer s.evidenceRetentionRun.Unlock()
	opts = opts.normalized()
	began := time.Now()
	defer func() {
		report.DurationMS = time.Since(began).Milliseconds()
		if err != nil {
			report.Status = RoutedRetentionStatusError
			report.Error = err.Error()
		}
	}()
	now := s.nowUTC()
	cutoff := now.Add(-opts.Retention)
	report.CutoffUTC = sqliteTimeText(cutoff)
	if err := s.ensureRoutedRetentionSchema(ctx); err != nil {
		return report, err
	}
	pacer := newRetentionPacer(ctx, s.db, "routed_retention", opts.MaxWriteHold, opts.BatchPause, opts.BatchSize)
	deadline := began.Add(opts.PassBudget)
	pacer.mayRun = func() error {
		if !time.Now().Before(deadline) {
			return errRoutedRetentionBudget
		}
		if !r.stillEnabled() {
			return errRoutedRetentionDisabled
		}
		return nil
	}
	err = s.routedRetentionDeletePRK(ctx, pacer, cutoff, deadline, &report)
	report.Batches = pacer.batches
	report.LongestWriteHoldMS = pacer.longestHold.Milliseconds()
	report.ContendedBatches = pacer.contendedBatches
	report.WALWaitMS = pacer.walWaited.Milliseconds()
	if errors.Is(err, errRoutedRetentionBudget) {
		report.PassBudgetSpent, err = true, nil
	}
	if errors.Is(err, errRoutedRetentionDisabled) {
		report.Status = RoutedRetentionStatusDisabled
		return report, nil
	}
	if err != nil {
		return report, err
	}
	if !r.stillEnabled() {
		report.Status = RoutedRetentionStatusDisabled
		return report, nil
	}
	if disabled := routedRetentionVacuum(ctx, s.db, opts, r.stillEnabled, &report); disabled {
		report.Status = RoutedRetentionStatusDisabled
		return report, nil
	}
	report.Status = RoutedRetentionStatusDone
	return report, nil
}

// routedRetentionForceSpent, set only by tests, makes a batch on the named
// cursor report its write budget spent before the next row.
var routedRetentionForceSpent func(cursorName string) bool

var (
	errRoutedRetentionBudget   = errors.New("routed retention pass budget spent")
	errRoutedRetentionDisabled = errors.New("routed retention disabled during the pass")
)

// stillEnabled reports whether the installed options still enable the job:
// a SIGHUP kill switch stops a pass at its next transaction. A job with no
// options installed (tests calling RunPass directly) counts as enabled.
func (r *RoutedRetention) stillEnabled() bool {
	opts, ok := r.options()
	return !ok || opts.Enabled
}

func (s *Store) ensureRoutedRetentionSchema(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS routed_retention_meta (
    name TEXT PRIMARY KEY,
    value INTEGER NOT NULL
) WITHOUT ROWID`)
	if err != nil {
		return fmt.Errorf("routed retention: ensure meta table: %w", err)
	}
	return nil
}

func routedRetentionWatermark(ctx context.Context, q allowanceDB, name string) (int64, error) {
	var v int64
	err := q.QueryRowContext(ctx, `SELECT value FROM routed_retention_meta WHERE name = ?`, name).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return v, err
}

// prkRetentionEligibleSQL is the delete-time re-check of one
// prepaid_request_keys row (alias prk): closed, created before the cutoff
// (?1, unix ns), not the table's highest rowid (deleting that one would let
// SQLite hand its rowid out again, below the watermark), and no hold of the
// request open, by the same rule as requestHasOpenHoldTx. A fleet hold
// re-opened under the same request id after the cutoff (?3, time text) keeps
// the row too: its age counts from the last admission, not the first.
const prkRetentionEligibleSQL = `prk.open_hold = 0
   AND prk.created_unix_ns < ?1
   AND prk.rowid < (SELECT MAX(rowid) FROM prepaid_request_keys)
   AND NOT EXISTS (SELECT 1 FROM prepaid_holds ph
                    WHERE ph.account_id = prk.account_id AND ph.request_id = prk.request_id
                      AND (ph.status <> 'charged' OR julianday(ph.created_at_utc) >= julianday(?3)
                           OR julianday(ph.created_at_utc) IS NULL))
   AND NOT EXISTS (SELECT 1 FROM promo_credit_holds pch
                    WHERE pch.account_id = prk.account_id AND pch.request_id = prk.request_id
                      AND pch.source_type = 'fleet' AND pch.status <> 'charged')
   AND NOT EXISTS (SELECT 1 FROM routed_holds rh LEFT JOIN routed_billing_charges rc ON rc.hold_id = rh.hold_id
                    WHERE rh.account_id = prk.account_id AND rh.request_id = prk.request_id
                      AND rh.funding = 'prepaid' AND rc.hold_id IS NULL)
   AND NOT EXISTS (SELECT 1 FROM media_holds mh LEFT JOIN media_billing_charges mc ON mc.hold_id = mh.hold_id
                    WHERE mh.account_id = prk.account_id AND mh.request_id = prk.request_id
                      AND mh.funding = 'prepaid' AND mc.hold_id IS NULL)`

// routedRetentionDeletePRK walks prepaid_request_keys from the watermark
// until it meets the cutoff, then, with the budget left, re-checks the rows
// the walk kept (still open then) on a lap of their own below the watermark,
// so a row whose hold closed later is collected too.
func (s *Store) routedRetentionDeletePRK(ctx context.Context, pacer *retentionPacer, cutoff, deadline time.Time, report *RoutedRetentionReport) error {
	if pacer.mayRun == nil {
		pacer.mayRun = func() error { return nil }
	}
	cutoffNS := cutoff.UnixNano()
	walk := func(cursor string, upper int64) (bool, error) {
		for {
			if !time.Now().Before(deadline) {
				return false, errRoutedRetentionBudget
			}
			if err := pacer.wait(ctx, time.Until(deadline)); err != nil {
				return false, err
			}
			if err := pacer.mayRun(); err != nil {
				return false, err
			}
			done, err := s.routedRetentionPRKBatch(ctx, pacer, cutoffNS, cursor, upper, report)
			if err != nil || done {
				return done, err
			}
		}
	}
	if _, err := walk(routedRetentionPRKWatermark, 0); err != nil {
		return err
	}
	report.CaughtUp = true
	if report.Watermark <= 0 {
		return nil
	}
	lapDone, err := walk(routedRetentionPRKRecheck, report.Watermark)
	report.RecheckLapDone = lapDone
	return err
}

// routedRetentionPRKBatch is one transaction over the rows past the cursor
// named cursorName, in rowid order: it reads up to pacer.size of them,
// deletes the eligible ones, and moves the cursor past every row it decided
// on.
//
// With upper == 0 it is the main walk: it stops at the first row created at
// or after the cutoff (rowids grow with inserts, so the rows after it are
// younger) and the next pass resumes there; the cursor is the watermark.
// With upper > 0 it is the re-check lap over the rows at or below upper, the
// watermark: every row there is one the walk kept. A finished lap resets its
// cursor, so the next pass starts a new lap.
func (s *Store) routedRetentionPRKBatch(ctx context.Context, pacer *retentionPacer, cutoffNS int64, cursorName string, upper int64, report *RoutedRetentionReport) (done bool, err error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	hold := pacer.begin()
	handled := 0
	defer func() { hold.end(handled) }()
	if err := sqliteutil.BeginImmediate(ctx, conn); err != nil {
		return false, err
	}
	committed := false
	defer func() {
		if !committed {
			sqliteutil.Rollback(conn)
		}
	}()
	cursor, err := routedRetentionWatermark(ctx, conn, cursorName)
	if err != nil {
		return false, fmt.Errorf("routed retention: read cursor: %w", err)
	}
	limit := min(max(pacer.size, 1), routedRetentionMaxScanPerTx)
	type row struct {
		rowid   int64
		created int64
	}
	bound := upper
	if bound <= 0 {
		bound = math.MaxInt64
	}
	rows, err := conn.QueryContext(ctx, `SELECT rowid, created_unix_ns FROM prepaid_request_keys WHERE rowid > ? AND rowid <= ? ORDER BY rowid LIMIT ?`, cursor, bound, limit)
	if err != nil {
		return false, fmt.Errorf("routed retention: scan: %w", err)
	}
	var batch []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.rowid, &r.created); err != nil {
			rows.Close()
			return false, err
		}
		batch = append(batch, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	done = len(batch) < limit
	next := cursor
	var deleted, kept int64
	for _, r := range batch {
		if upper <= 0 && r.created >= cutoffNS {
			done = true
			break
		}
		if hold.spent(handled) || (routedRetentionForceSpent != nil && routedRetentionForceSpent(cursorName)) {
			done = false
			break
		}
		handled++
		res, err := conn.ExecContext(ctx, `DELETE FROM prepaid_request_keys AS prk WHERE prk.rowid = ?2 AND `+prkRetentionEligibleSQL, cutoffNS, r.rowid, sqliteTimeText(time.Unix(0, cutoffNS)))
		if err != nil {
			return false, fmt.Errorf("routed retention: delete: %w", err)
		}
		n, _ := res.RowsAffected()
		if n > 0 {
			deleted += n
		} else {
			kept++
		}
		next = r.rowid
	}
	if handled == 0 && !done {
		// A batch that handled no row (not reachable today: hold.spent(0) is
		// false and limit >= 1) leaves every cursor where it was and ends the
		// pass as budget spent; it never marks a lap finished.
		return false, errRoutedRetentionBudget
	}
	store := next
	if upper > 0 && done {
		store = 0 // lap finished: the next pass starts a new one
	}
	if store != cursor {
		if _, err := conn.ExecContext(ctx, `
INSERT INTO routed_retention_meta (name, value) VALUES (?, ?)
ON CONFLICT(name) DO UPDATE SET value = excluded.value`, cursorName, store); err != nil {
			return false, fmt.Errorf("routed retention: store cursor: %w", err)
		}
	}
	if err := sqliteutil.Commit(ctx, conn); err != nil {
		return false, err
	}
	committed = true
	report.ScannedRows += int64(handled)
	report.DeletedRows += deleted
	if upper > 0 {
		report.RecheckedRows += int64(handled)
		report.RecheckDeletedRows += deleted
	} else {
		report.KeptRows += kept
		report.Watermark = next
	}
	return done, nil
}

// routedRetentionVacuum releases free pages above the keep-free reserve, at
// most VacuumMaxPagesPerPass per pass, within the vacuum budget, through the
// shared boundedIncrementalVacuum. Unlike the nightly run, which drains the
// freelist, it leaves the reserve: it runs every interval, and request_log's
// hourly prune frees pages that its inserts reuse.
//
// A SIGHUP kill switch (stillEnabled false) stops the vacuum before its next
// transaction; routedRetentionVacuum then reports true and records no vacuum
// error. The vacuum's pacer figures join the delete phase's in the report:
// the longest write hold is the larger of the two; batches, contended
// batches and WAL wait are summed.
func routedRetentionVacuum(ctx context.Context, db *sql.DB, opts RoutedRetentionOptions, stillEnabled func() bool, report *RoutedRetentionReport) (disabled bool) {
	out := boundedIncrementalVacuum(ctx, db, vacuumPolicy{
		StepPages: opts.VacuumMaxPagesPerPass,
		MaxSteps:  1,
		KeepFree:  opts.VacuumKeepFreePages,
		Budget:    opts.VacuumBudget,
		MaxHold:   opts.MaxWriteHold,
		Pause:     opts.BatchPause,
		MayRun: func() error {
			if stillEnabled != nil && !stillEnabled() {
				return errRoutedRetentionDisabled
			}
			return nil
		},
	})
	report.AutoVacuumMode = out.ModeName
	report.FreelistBefore, report.FreelistAfter = out.FreelistBefore, out.FreelistAfter
	report.PagesReclaimed = max(out.FreelistBefore-out.FreelistAfter, 0)
	report.Batches += out.Batches
	report.LongestWriteHoldMS = max(report.LongestWriteHoldMS, out.LongestHold.Milliseconds())
	report.ContendedBatches += out.ContendedBatches
	report.WALWaitMS += out.WALWaited.Milliseconds()
	switch {
	case errors.Is(out.Err, errRoutedRetentionDisabled):
		disabled = true
	case out.Err != nil && ctx.Err() == nil:
		// A shutdown (ctx ended) is not a vacuum error.
		report.VacuumError = out.Err.Error()
	}
	switch {
	case out.ModeUnreadable:
		report.VacuumSkipped = "auto_vacuum mode unreadable"
	case out.Mode != 2:
		report.VacuumSkipped = "auto_vacuum is not INCREMENTAL"
	case opts.VacuumMaxPagesPerPass == 0:
		report.VacuumSkipped = "disabled"
	case out.FreelistBefore <= opts.VacuumKeepFreePages:
		report.VacuumSkipped = "below keep-free reserve"
	}
	return disabled
}
