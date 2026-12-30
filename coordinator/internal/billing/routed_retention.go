package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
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

const (
	routedRetentionMetaTable = "routed_retention_meta"
	// routedRetentionPRKWatermark is the highest prepaid_request_keys rowid
	// the walk has passed: every row at or below it was deleted or kept for
	// good (an open hold re-opens nothing below it: open rows stay).
	routedRetentionPRKWatermark = "prepaid_request_keys_rowid"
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
	// deleted; KeptRows were older than the cutoff but still open.
	ScannedRows int64 `json:"scanned_rows"`
	DeletedRows int64 `json:"deleted_rows"`
	KeptRows    int64 `json:"kept_rows"`
	// Watermark is the rowid the walk reached; CaughtUp reports that it met
	// the cutoff (rows younger than it, or the end of the table).
	Watermark int64 `json:"watermark"`
	CaughtUp  bool  `json:"caught_up"`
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
			log.Print(routedRetentionLogLine(report))
			if logf != nil {
				logf(report, err)
			}
		}
	}()
}

func routedRetentionLogLine(r RoutedRetentionReport) string {
	level := "info"
	if r.Error != "" {
		level = "warn"
	}
	return fmt.Sprintf("routed retention: level=%s status=%s cutoff=%s scanned_rows=%d deleted_rows=%d kept_rows=%d watermark=%d caught_up=%t pass_budget_spent=%t batches=%d longest_write_hold_ms=%d contended_batches=%d wal_wait_ms=%d auto_vacuum=%s freelist_before=%d freelist_after=%d pages_reclaimed=%d vacuum_skipped=%q duration_ms=%d reason=%q",
		level, r.Status, r.CutoffUTC, r.ScannedRows, r.DeletedRows, r.KeptRows, r.Watermark, r.CaughtUp, r.PassBudgetSpent, r.Batches, r.LongestWriteHoldMS, r.ContendedBatches, r.WALWaitMS, r.AutoVacuumMode, r.FreelistBefore, r.FreelistAfter, r.PagesReclaimed, r.VacuumSkipped, r.DurationMS, r.Error)
}

// RunPass deletes eligible rows until the walk meets the cutoff or the pass
// budget is spent, then runs the bounded vacuum step. It returns status busy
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
	pacer := newRetentionPacer(ctx, s.db, opts.MaxWriteHold, opts.BatchPause, opts.BatchSize)
	deadline := began.Add(opts.PassBudget)
	pacer.mayRun = func() error {
		if !time.Now().Before(deadline) {
			return errRoutedRetentionBudget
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
	if err != nil {
		return report, err
	}
	routedRetentionVacuum(ctx, s.db, opts, &report)
	report.Status = RoutedRetentionStatusDone
	return report, nil
}

var errRoutedRetentionBudget = errors.New("routed retention pass budget spent")

func (s *Store) ensureRoutedRetentionSchema(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS `+routedRetentionMetaTable+` (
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
	err := q.QueryRowContext(ctx, `SELECT value FROM `+routedRetentionMetaTable+` WHERE name = ?`, name).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return v, err
}

// prkRetentionEligibleSQL is the delete-time re-check of one
// prepaid_request_keys row (alias prk): closed, older than the cutoff (?1,
// unix ns), and no hold of the request open, by the same rule as
// requestHasOpenHoldTx.
const prkRetentionEligibleSQL = `prk.open_hold = 0
   AND prk.created_unix_ns < ?1
   AND NOT EXISTS (SELECT 1 FROM prepaid_holds ph
                    WHERE ph.account_id = prk.account_id AND ph.request_id = prk.request_id AND ph.status <> 'charged')
   AND NOT EXISTS (SELECT 1 FROM promo_credit_holds pch
                    WHERE pch.account_id = prk.account_id AND pch.request_id = prk.request_id
                      AND pch.source_type = 'fleet' AND pch.status <> 'charged')
   AND NOT EXISTS (SELECT 1 FROM routed_holds rh LEFT JOIN routed_billing_charges rc ON rc.hold_id = rh.hold_id
                    WHERE rh.account_id = prk.account_id AND rh.request_id = prk.request_id
                      AND rh.funding = 'prepaid' AND rc.hold_id IS NULL)
   AND NOT EXISTS (SELECT 1 FROM media_holds mh LEFT JOIN media_billing_charges mc ON mc.hold_id = mh.hold_id
                    WHERE mh.account_id = prk.account_id AND mh.request_id = prk.request_id
                      AND mh.funding = 'prepaid' AND mc.hold_id IS NULL)`

// routedRetentionDeletePRK walks prepaid_request_keys from the watermark.
func (s *Store) routedRetentionDeletePRK(ctx context.Context, pacer *retentionPacer, cutoff, deadline time.Time, report *RoutedRetentionReport) error {
	cutoffNS := cutoff.UnixNano()
	for {
		if !time.Now().Before(deadline) {
			return errRoutedRetentionBudget
		}
		if err := pacer.wait(ctx, time.Until(deadline)); err != nil {
			return err
		}
		if !time.Now().Before(deadline) {
			return errRoutedRetentionBudget
		}
		caughtUp, err := s.routedRetentionPRKBatch(ctx, pacer, cutoffNS, report)
		if err != nil {
			return err
		}
		if caughtUp {
			report.CaughtUp = true
			return nil
		}
	}
}

// routedRetentionPRKBatch is one transaction: it reads up to pacer.size rows
// past the watermark in rowid order, deletes the eligible ones, and moves the
// watermark past every row it decided on. It stops at the first row created
// at or after the cutoff: the rows after it are younger (rowids grow with
// inserts), and the next pass resumes there.
func (s *Store) routedRetentionPRKBatch(ctx context.Context, pacer *retentionPacer, cutoffNS int64, report *RoutedRetentionReport) (caughtUp bool, err error) {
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
	watermark, err := routedRetentionWatermark(ctx, conn, routedRetentionPRKWatermark)
	if err != nil {
		return false, fmt.Errorf("routed retention: read watermark: %w", err)
	}
	limit := min(max(pacer.size, 1), routedRetentionMaxScanPerTx)
	type row struct {
		rowid   int64
		created int64
	}
	rows, err := conn.QueryContext(ctx, `SELECT rowid, created_unix_ns FROM prepaid_request_keys WHERE rowid > ? ORDER BY rowid LIMIT ?`, watermark, limit)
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
	if len(batch) < limit {
		caughtUp = true
	}
	next := watermark
	var deleted, kept int64
	for _, r := range batch {
		if r.created >= cutoffNS {
			caughtUp = true
			break
		}
		if hold.spent(handled) {
			caughtUp = false
			break
		}
		handled++
		res, err := conn.ExecContext(ctx, `DELETE FROM prepaid_request_keys AS prk WHERE prk.rowid = ?2 AND `+prkRetentionEligibleSQL, cutoffNS, r.rowid)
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
	if next > watermark {
		if _, err := conn.ExecContext(ctx, `
INSERT INTO `+routedRetentionMetaTable+` (name, value) VALUES (?, ?)
ON CONFLICT(name) DO UPDATE SET value = excluded.value`, routedRetentionPRKWatermark, next); err != nil {
			return false, fmt.Errorf("routed retention: store watermark: %w", err)
		}
	}
	if err := sqliteutil.Commit(ctx, conn); err != nil {
		return false, err
	}
	committed = true
	report.ScannedRows += int64(handled)
	report.DeletedRows += deleted
	report.KeptRows += kept
	report.Watermark = next
	return caughtUp, nil
}

// routedRetentionVacuum releases free pages above the keep-free reserve in
// paced incremental_vacuum steps, within the vacuum budget. It never runs a
// full VACUUM and does nothing outside auto_vacuum=INCREMENTAL.
func routedRetentionVacuum(ctx context.Context, db *sql.DB, opts RoutedRetentionOptions, report *RoutedRetentionReport) {
	var mode int
	if err := db.QueryRowContext(ctx, `PRAGMA auto_vacuum`).Scan(&mode); err != nil {
		report.AutoVacuumMode, report.VacuumSkipped = "unknown", "auto_vacuum mode unreadable"
		return
	}
	switch mode {
	case 0:
		report.AutoVacuumMode = "none"
	case 1:
		report.AutoVacuumMode = "full"
	case 2:
		report.AutoVacuumMode = "incremental"
	default:
		report.AutoVacuumMode = fmt.Sprintf("unknown(%d)", mode)
	}
	if err := db.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&report.FreelistBefore); err != nil {
		report.VacuumSkipped = "freelist_count unreadable"
		return
	}
	report.FreelistAfter = report.FreelistBefore
	switch {
	case mode != 2:
		report.VacuumSkipped = "auto_vacuum is not INCREMENTAL"
		return
	case opts.VacuumMaxPagesPerPass == 0:
		report.VacuumSkipped = "disabled"
		return
	case report.FreelistBefore <= opts.VacuumKeepFreePages:
		report.VacuumSkipped = "below keep-free reserve"
		return
	}
	want := min(report.FreelistBefore-opts.VacuumKeepFreePages, int64(opts.VacuumMaxPagesPerPass))
	pacer := newRetentionPacer(ctx, db, opts.MaxWriteHold, opts.BatchPause, int(want))
	pacer.size = min(retentionFirstPages, pacer.maxBatch)
	// The vacuum's own deadline: vacuumPages stops at it between steps.
	_, _ = vacuumPages(ctx, db, pacer, int(want), time.Now().Add(opts.VacuumBudget))
	if err := db.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&report.FreelistAfter); err == nil {
		report.PagesReclaimed = max(report.FreelistBefore-report.FreelistAfter, 0)
	}
}
