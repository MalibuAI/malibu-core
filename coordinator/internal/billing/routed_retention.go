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
// The job then deletes closed routed_holds rows older than
// billing.routed_retention.holds_retention_days (default 60, at least 46,
// above retention_days) by the same walk, re-check lap and pacing, on cursors
// of their own. A hold goes only when it is closed, both its admission and
// its close are older than the cutoff, its charge exists (same hold_id,
// request_id and account), and no prepaid_request_keys row of its request is
// left. Every admission guard that reads routed_holds by request_id or
// hold_id also reads routed_billing_charges, a repeated close returns the
// charge without the hold, and the partner split reads the member discount
// from the charge (or, for a charge written before that column, from
// routed_charge_member_discounts, which the delete fills), so a deleted hold
// changes no answer (SPEC-005 §2.1d). The hold's
// routed_hold_sellers record stays: that table is append-only. The first
// hold deletion records billing_compat_contract 21: an older coordinator
// would admit a deleted hold's request_id again.
//
// The money record is not touched: routed_billing_charges,
// routed_charge_suppliers, routed_hold_sellers, routed_overdrafts, payments
// and deposits stay (prepaid_ledger_totals is rebuilt from them).
//
// routed_holds and prepaid_request_keys have no INTEGER PRIMARY KEY, so a
// VACUUM may renumber their rowids. VACUUM changes PRAGMA schema_version;
// every pass compares it with the value stored with the cursors and, when it
// changed (a VACUUM, or any schema change), starts every cursor again from 0.
// A cursor above the table's highest rowid starts again too. A restart only
// re-reads the rows the walk kept (deleted rows are gone), and every delete
// re-checks its row, so a reset never deletes a row it should keep.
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
	// routedRetentionHoldsWatermark and routedRetentionHoldsRecheck are the
	// same two cursors over routed_holds.
	routedRetentionHoldsWatermark = "routed_holds_rowid"
	routedRetentionHoldsRecheck   = "routed_holds_recheck_rowid"
	// routedRetentionSchemaVersion is the PRAGMA schema_version the cursors
	// were last valid under (see the file comment).
	routedRetentionSchemaVersion = "cursor_schema_version"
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
	// HoldsEnabled arms the routed_holds part; HoldsRetention is its window.
	HoldsEnabled   bool
	HoldsRetention time.Duration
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
		HoldsEnabled:          rc.HoldsEnabled,
		HoldsRetention:        time.Duration(rc.HoldsRetentionDays) * 24 * time.Hour,
	}
}

// minRoutedRetention is the code floor of the retention window, whatever the
// configuration says: past the 30-day activity window and a monthly key
// budget period.
const minRoutedRetention = time.Duration(config.MinRoutedRetentionDays) * 24 * time.Hour

// minRoutedHoldsRetention is the code floor of the routed_holds window; it is
// also kept one day above the prepaid_request_keys window.
const minRoutedHoldsRetention = time.Duration(config.MinRoutedHoldsRetentionDays) * 24 * time.Hour

func (o RoutedRetentionOptions) normalized() RoutedRetentionOptions {
	if o.Retention < minRoutedRetention {
		o.Retention = minRoutedRetention
	}
	if o.HoldsRetention < minRoutedHoldsRetention {
		o.HoldsRetention = minRoutedHoldsRetention
	}
	if o.HoldsRetention <= o.Retention {
		o.HoldsRetention = o.Retention + 24*time.Hour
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
	// Holds* are the same figures for routed_holds; HoldsSkipped says why
	// that part did not run or stopped ("disabled"; "budget spent" when the
	// prepaid_request_keys part used the pass budget; "prepaid_request_keys
	// part failed"; "error" when the routed_holds part failed, in which case
	// the vacuum step still runs and Error carries the failure).
	HoldsCutoffUTC          string `json:"holds_cutoff_utc,omitempty"`
	HoldsScannedRows        int64  `json:"holds_scanned_rows"`
	HoldsDeletedRows        int64  `json:"holds_deleted_rows"`
	HoldsKeptRows           int64  `json:"holds_kept_rows"`
	HoldsWatermark          int64  `json:"holds_watermark"`
	HoldsCaughtUp           bool   `json:"holds_caught_up"`
	HoldsRecheckedRows      int64  `json:"holds_rechecked_rows"`
	HoldsRecheckDeletedRows int64  `json:"holds_recheck_deleted_rows"`
	HoldsRecheckLapDone     bool   `json:"holds_recheck_lap_done"`
	HoldsSkipped            string `json:"holds_skipped,omitempty"`
	// CursorsReset reports that the pass started every cursor from 0
	// because PRAGMA schema_version changed (see the file comment).
	CursorsReset bool `json:"cursors_reset,omitempty"`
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
	return fmt.Sprintf("routed retention: level=%s status=%s cutoff=%s scanned_rows=%d deleted_rows=%d kept_rows=%d watermark=%d caught_up=%t rechecked_rows=%d recheck_deleted_rows=%d recheck_lap_done=%t holds_cutoff=%s holds_scanned_rows=%d holds_deleted_rows=%d holds_kept_rows=%d holds_watermark=%d holds_caught_up=%t holds_rechecked_rows=%d holds_recheck_deleted_rows=%d holds_recheck_lap_done=%t holds_skipped=%q cursors_reset=%t pass_budget_spent=%t batches=%d longest_write_hold_ms=%d contended_batches=%d wal_wait_ms=%d auto_vacuum=%s freelist_before=%d freelist_after=%d pages_reclaimed=%d vacuum_skipped=%q vacuum_error=%q duration_ms=%d reason=%q",
		level, r.Status, r.CutoffUTC, r.ScannedRows, r.DeletedRows, r.KeptRows, r.Watermark, r.CaughtUp, r.RecheckedRows, r.RecheckDeletedRows, r.RecheckLapDone, r.HoldsCutoffUTC, r.HoldsScannedRows, r.HoldsDeletedRows, r.HoldsKeptRows, r.HoldsWatermark, r.HoldsCaughtUp, r.HoldsRecheckedRows, r.HoldsRecheckDeletedRows, r.HoldsRecheckLapDone, r.HoldsSkipped, r.CursorsReset, r.PassBudgetSpent, r.Batches, r.LongestWriteHoldMS, r.ContendedBatches, r.WALWaitMS, r.AutoVacuumMode, r.FreelistBefore, r.FreelistAfter, r.PagesReclaimed, r.VacuumSkipped, r.VacuumError, r.DurationMS, r.Error)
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
	if report.CursorsReset, err = s.routedRetentionCheckCursors(ctx); err != nil {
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
	// holdsErr is a routed_holds failure that is not the budget or the kill
	// switch: the pass still releases pages, then reports it. A batch that
	// found the schema changed (errRoutedRetentionCursorsReset) has reset every
	// cursor and ends the walks of this pass.
	var holdsErr error
	err = s.routedRetentionDeletePRK(ctx, pacer, cutoff, deadline, &report)
	if errors.Is(err, errRoutedRetentionCursorsReset) {
		report.CursorsReset, report.HoldsSkipped, report.Watermark, err = true, "cursors reset", 0, nil
	} else if err == nil {
		err = r.routedRetentionHoldsPart(ctx, pacer, opts, now, deadline, &report)
		if errors.Is(err, errRoutedRetentionCursorsReset) {
			report.CursorsReset, report.Watermark, report.HoldsWatermark, err = true, 0, 0, nil
		}
		if err != nil && !errors.Is(err, errRoutedRetentionBudget) && !errors.Is(err, errRoutedRetentionDisabled) {
			holdsErr, err = err, nil
			report.HoldsSkipped = "error"
		}
	} else if errors.Is(err, errRoutedRetentionBudget) {
		report.HoldsSkipped = "budget spent"
	} else if !errors.Is(err, errRoutedRetentionDisabled) {
		report.HoldsSkipped = "prepaid_request_keys part failed"
	}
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
		return report, holdsErr
	}
	if disabled := routedRetentionVacuum(ctx, s.db, opts, r.stillEnabled, &report); disabled {
		report.Status = RoutedRetentionStatusDisabled
		return report, holdsErr
	}
	if holdsErr != nil {
		return report, holdsErr
	}
	report.Status = RoutedRetentionStatusDone
	return report, nil
}

// routedRetentionForceSpent, set only by tests, makes a batch on the named
// cursor report its write budget spent before the next row.
var routedRetentionForceSpent func(cursorName string) bool

var (
	errRoutedRetentionBudget = errors.New("routed retention pass budget spent")
	// errRoutedRetentionCursorsReset ends a pass whose batch found the schema
	// changed and reset every cursor.
	errRoutedRetentionCursorsReset = errors.New("routed retention cursors reset mid-pass")
	errRoutedRetentionDisabled     = errors.New("routed retention disabled during the pass")
	// errRoutedRetentionHoldsDisabled ends only the routed_holds part.
	errRoutedRetentionHoldsDisabled = errors.New("routed hold retention disabled during the pass")
)

// stillHoldsEnabled is stillEnabled for the routed_holds part: its own
// switch, holds_enabled, stops it at its next transaction.
func (r *RoutedRetention) stillHoldsEnabled() bool {
	opts, ok := r.options()
	return !ok || (opts.Enabled && opts.HoldsEnabled)
}

// routedRetentionHoldsPart runs the routed_holds walk with the pass budget
// the prepaid_request_keys walk left.
func (r *RoutedRetention) routedRetentionHoldsPart(ctx context.Context, pacer *retentionPacer, opts RoutedRetentionOptions, now, deadline time.Time, report *RoutedRetentionReport) error {
	if !opts.HoldsEnabled || !r.stillHoldsEnabled() {
		report.HoldsSkipped = "disabled"
		return nil
	}
	cutoff := now.Add(-opts.HoldsRetention)
	report.HoldsCutoffUTC = sqliteTimeText(cutoff)
	outer := pacer.mayRun
	defer func() { pacer.mayRun = outer }()
	pacer.mayRun = func() error {
		if outer != nil {
			if err := outer(); err != nil {
				return err
			}
		}
		if !r.stillHoldsEnabled() {
			return errRoutedRetentionHoldsDisabled
		}
		return nil
	}
	err := r.store.routedRetentionDeleteHolds(ctx, pacer, cutoff, deadline, report)
	if errors.Is(err, errRoutedRetentionHoldsDisabled) {
		report.HoldsSkipped = "disabled"
		return nil
	}
	return err
}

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
	v, _, err := routedRetentionMetaValue(ctx, q, name)
	return v, err
}

func routedRetentionMetaValue(ctx context.Context, q allowanceDB, name string) (int64, bool, error) {
	var v int64
	err := q.QueryRowContext(ctx, `SELECT value FROM routed_retention_meta WHERE name = ?`, name).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	return v, err == nil, err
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

// routedHoldRetentionEligibleSQL is the delete-time re-check of one
// routed_holds row (alias rh): closed, admitted and closed before the cutoff
// (?1, time text; timestamps compare as julianday, never as text, and an
// unreadable one keeps the row), not the table's highest rowid (as for
// prepaid_request_keys), its charge stored under the same hold_id, request_id
// and account (the admission guards and the idempotent close read it), and
// no prepaid_request_keys row of its request left (the key-budget views join
// the request's holds while that row exists).
const routedHoldRetentionEligibleSQL = `rh.status = 'closed'
   AND julianday(rh.created_at) < julianday(?1)
   AND julianday(rh.closed_at) < julianday(?1)
   AND rh.rowid < (SELECT MAX(rowid) FROM routed_holds)
   AND EXISTS (SELECT 1 FROM routed_billing_charges rc
                WHERE rc.hold_id = rh.hold_id AND rc.request_id = rh.request_id AND rc.account_id = rh.account_id)
   AND NOT EXISTS (SELECT 1 FROM prepaid_request_keys prk
                    WHERE prk.account_id = rh.account_id AND prk.request_id = rh.request_id)`

// routedHoldRetentionKeepDiscountSQL copies a deleted hold's member discount
// to routed_charge_member_discounts when its charge was written before
// routed_billing_charges.member_discount_bps existed (NULL there), in the
// transaction that deletes the hold, so the partner split reads the same
// discount for that charge after the hold is gone. ?1 hold_id, ?2 discount.
const routedHoldRetentionKeepDiscountSQL = `
INSERT INTO routed_charge_member_discounts (hold_id, member_discount_bps)
SELECT ?1, ?2
 WHERE ?2 > 0
   AND EXISTS (SELECT 1 FROM routed_billing_charges WHERE hold_id = ?1 AND member_discount_bps IS NULL)
ON CONFLICT(hold_id) DO NOTHING`

// routedRetentionRow is one row a walk read: its rowid and whether it was
// created at or after the cutoff.
type routedRetentionRow struct {
	rowid int64
	young bool
}

// routedRetentionTable is one table the job walks.
type routedRetentionTable struct {
	watermark, recheck string
	// maxRowid reads the table's highest rowid (NULL when empty).
	maxRowid string
	// scan reads up to limit rows with cursor < rowid <= bound, in rowid
	// order.
	scan func(ctx context.Context, conn *sql.Conn, cursor, bound int64, limit int) ([]routedRetentionRow, error)
	// del deletes the row when it is still eligible and reports whether it
	// did; it runs in the batch's transaction.
	del func(ctx context.Context, conn *sql.Conn, rowid int64) (bool, error)
	// afterDelete, when set, runs in a transaction that deleted a row,
	// before the commit.
	afterDelete func(ctx context.Context, conn *sql.Conn) error
}

// routedRetentionCounts are one table's figures in a pass.
type routedRetentionCounts struct {
	scanned, deleted, kept, watermark int64
	caughtUp                          bool
	rechecked, recheckDeleted         int64
	lapDone                           bool
}

func (s *Store) prkRetentionTable(cutoff time.Time) routedRetentionTable {
	cutoffNS := cutoff.UnixNano()
	cutoffText := sqliteTimeText(time.Unix(0, cutoffNS))
	return routedRetentionTable{
		watermark: routedRetentionPRKWatermark,
		recheck:   routedRetentionPRKRecheck,
		maxRowid:  `SELECT MAX(rowid) FROM prepaid_request_keys`,
		scan: func(ctx context.Context, conn *sql.Conn, cursor, bound int64, limit int) ([]routedRetentionRow, error) {
			rows, err := conn.QueryContext(ctx, `SELECT rowid, created_unix_ns FROM prepaid_request_keys WHERE rowid > ? AND rowid <= ? ORDER BY rowid LIMIT ?`, cursor, bound, limit)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			var out []routedRetentionRow
			for rows.Next() {
				var rowid, created int64
				if err := rows.Scan(&rowid, &created); err != nil {
					return nil, err
				}
				out = append(out, routedRetentionRow{rowid: rowid, young: created >= cutoffNS})
			}
			return out, rows.Err()
		},
		del: func(ctx context.Context, conn *sql.Conn, rowid int64) (bool, error) {
			res, err := conn.ExecContext(ctx, `DELETE FROM prepaid_request_keys AS prk WHERE prk.rowid = ?2 AND `+prkRetentionEligibleSQL, cutoffNS, rowid, cutoffText)
			if err != nil {
				return false, err
			}
			n, _ := res.RowsAffected()
			return n > 0, nil
		},
	}
}

func (s *Store) holdsRetentionTable(cutoff time.Time) routedRetentionTable {
	cutoffText := sqliteTimeText(cutoff)
	return routedRetentionTable{
		watermark: routedRetentionHoldsWatermark,
		recheck:   routedRetentionHoldsRecheck,
		maxRowid:  `SELECT MAX(rowid) FROM routed_holds`,
		scan: func(ctx context.Context, conn *sql.Conn, cursor, bound int64, limit int) ([]routedRetentionRow, error) {
			// young is NULL for an unreadable created_at: the walk passes
			// the row and the delete's re-check keeps it.
			rows, err := conn.QueryContext(ctx, `SELECT rowid, julianday(created_at) >= julianday(?) FROM routed_holds WHERE rowid > ? AND rowid <= ? ORDER BY rowid LIMIT ?`, cutoffText, cursor, bound, limit)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			var out []routedRetentionRow
			for rows.Next() {
				var rowid int64
				var young sql.NullInt64
				if err := rows.Scan(&rowid, &young); err != nil {
					return nil, err
				}
				out = append(out, routedRetentionRow{rowid: rowid, young: young.Valid && young.Int64 != 0})
			}
			return out, rows.Err()
		},
		del: func(ctx context.Context, conn *sql.Conn, rowid int64) (bool, error) {
			var holdID string
			var discount int64
			err := conn.QueryRowContext(ctx, `DELETE FROM routed_holds AS rh WHERE rh.rowid = ?2 AND `+routedHoldRetentionEligibleSQL+`
RETURNING hold_id, member_discount_bps`, cutoffText, rowid).Scan(&holdID, &discount)
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			if _, err := conn.ExecContext(ctx, routedHoldRetentionKeepDiscountSQL, holdID, discount); err != nil {
				return false, fmt.Errorf("keep member discount: %w", err)
			}
			return true, nil
		},
		afterDelete: func(ctx context.Context, conn *sql.Conn) error {
			return recordBillingCompatFloorExec(ctx, conn, billingCompatContractRoutedHoldRetention)
		},
	}
}

// routedRetentionDeletePRK runs the walk over prepaid_request_keys.
func (s *Store) routedRetentionDeletePRK(ctx context.Context, pacer *retentionPacer, cutoff, deadline time.Time, report *RoutedRetentionReport) error {
	var c routedRetentionCounts
	err := s.routedRetentionWalk(ctx, pacer, s.prkRetentionTable(cutoff), deadline, &c)
	report.ScannedRows += c.scanned
	report.DeletedRows += c.deleted
	report.KeptRows += c.kept
	report.Watermark = c.watermark
	report.CaughtUp = c.caughtUp
	report.RecheckedRows += c.rechecked
	report.RecheckDeletedRows += c.recheckDeleted
	report.RecheckLapDone = c.lapDone
	return err
}

// routedRetentionDeleteHolds runs the walk over routed_holds.
func (s *Store) routedRetentionDeleteHolds(ctx context.Context, pacer *retentionPacer, cutoff, deadline time.Time, report *RoutedRetentionReport) error {
	var c routedRetentionCounts
	err := s.routedRetentionWalk(ctx, pacer, s.holdsRetentionTable(cutoff), deadline, &c)
	report.HoldsScannedRows += c.scanned
	report.HoldsDeletedRows += c.deleted
	report.HoldsKeptRows += c.kept
	report.HoldsWatermark = c.watermark
	report.HoldsCaughtUp = c.caughtUp
	report.HoldsRecheckedRows += c.rechecked
	report.HoldsRecheckDeletedRows += c.recheckDeleted
	report.HoldsRecheckLapDone = c.lapDone
	return err
}

// routedRetentionWalk walks a table from its watermark until it meets the
// cutoff, then, with the budget left, re-checks the rows the walk kept on a
// lap of their own below the watermark, so a row that became eligible later
// is collected too.
func (s *Store) routedRetentionWalk(ctx context.Context, pacer *retentionPacer, t routedRetentionTable, deadline time.Time, c *routedRetentionCounts) error {
	if pacer.mayRun == nil {
		pacer.mayRun = func() error { return nil }
	}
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
			done, err := s.routedRetentionBatch(ctx, pacer, t, cursor, upper, c)
			if err != nil || done {
				return done, err
			}
		}
	}
	if _, err := walk(t.watermark, 0); err != nil {
		return err
	}
	c.caughtUp = true
	if c.watermark <= 0 {
		return nil
	}
	lapDone, err := walk(t.recheck, c.watermark)
	c.lapDone = lapDone
	return err
}

// routedRetentionBatch is one transaction over the rows past the cursor
// named cursorName, in rowid order: it reads up to pacer.size of them,
// deletes the eligible ones, and moves the cursor past every row it decided
// on.
//
// With upper == 0 it is the main walk: it stops at the first row created at
// or after the cutoff (rowids grow with inserts, so the rows after it are
// younger) and the next pass resumes there; the cursor is the watermark.
// With upper > 0 it is the re-check lap over the rows at or below upper, the
// watermark: every row there is one the walk kept. A finished lap resets its
// cursor, so the next pass starts a new lap. A cursor above the table's
// highest rowid (a VACUUM renumbered the rows, or the newest row was
// deleted) starts from 0 again.
func (s *Store) routedRetentionBatch(ctx context.Context, pacer *retentionPacer, t routedRetentionTable, cursorName string, upper int64, c *routedRetentionCounts) (done bool, err error) {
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
	// The schema version is checked again under this batch's write lock: a
	// VACUUM since the pass began may have renumbered the rows. Then every
	// cursor starts from 0 in this transaction and the pass ends; the next
	// pass walks from rowid 0.
	var version int64
	if err := conn.QueryRowContext(ctx, `PRAGMA schema_version`).Scan(&version); err != nil {
		return false, fmt.Errorf("routed retention: schema version: %w", err)
	}
	if marker, found, err := routedRetentionMetaValue(ctx, conn, routedRetentionSchemaVersion); err != nil {
		return false, fmt.Errorf("routed retention: read schema version: %w", err)
	} else if !found || marker != version {
		if err := routedRetentionResetCursorsTx(ctx, conn, version); err != nil {
			return false, err
		}
		if err := sqliteutil.Commit(ctx, conn); err != nil {
			return false, err
		}
		committed = true
		return false, errRoutedRetentionCursorsReset
	}
	cursor, err := routedRetentionWatermark(ctx, conn, cursorName)
	if err != nil {
		return false, fmt.Errorf("routed retention: read cursor: %w", err)
	}
	stored := cursor
	if cursor > 0 {
		var maxRowid sql.NullInt64
		if err := conn.QueryRowContext(ctx, t.maxRowid).Scan(&maxRowid); err != nil {
			return false, fmt.Errorf("routed retention: max rowid: %w", err)
		}
		if cursor > maxRowid.Int64 {
			cursor = 0
		}
	}
	limit := min(max(pacer.size, 1), routedRetentionMaxScanPerTx)
	bound := upper
	if bound <= 0 {
		bound = math.MaxInt64
	}
	batch, err := t.scan(ctx, conn, cursor, bound, limit)
	if err != nil {
		return false, fmt.Errorf("routed retention: scan: %w", err)
	}
	done = len(batch) < limit
	next := cursor
	var deleted, kept int64
	for _, r := range batch {
		if upper <= 0 && r.young {
			done = true
			break
		}
		if hold.spent(handled) || (routedRetentionForceSpent != nil && routedRetentionForceSpent(cursorName)) {
			done = false
			break
		}
		handled++
		ok, err := t.del(ctx, conn, r.rowid)
		if err != nil {
			return false, fmt.Errorf("routed retention: delete: %w", err)
		}
		if ok {
			deleted++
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
	if deleted > 0 && t.afterDelete != nil {
		if err := t.afterDelete(ctx, conn); err != nil {
			return false, fmt.Errorf("routed retention: after delete: %w", err)
		}
	}
	store := next
	if upper > 0 && done {
		store = 0 // lap finished: the next pass starts a new one
	}
	if store != stored {
		if err := routedRetentionStoreCursor(ctx, conn, cursorName, store); err != nil {
			return false, err
		}
	}
	if err := sqliteutil.Commit(ctx, conn); err != nil {
		return false, err
	}
	committed = true
	c.scanned += int64(handled)
	c.deleted += deleted
	if upper > 0 {
		c.rechecked += int64(handled)
		c.recheckDeleted += deleted
	} else {
		c.kept += kept
		c.watermark = next
	}
	return done, nil
}

func routedRetentionStoreCursor(ctx context.Context, conn *sql.Conn, name string, value int64) error {
	if _, err := conn.ExecContext(ctx, `
INSERT INTO routed_retention_meta (name, value) VALUES (?, ?)
ON CONFLICT(name) DO UPDATE SET value = excluded.value`, name, value); err != nil {
		return fmt.Errorf("routed retention: store cursor: %w", err)
	}
	return nil
}

// routedRetentionCheckCursors starts every cursor from 0 when PRAGMA
// schema_version differs from the value stored with them (a VACUUM may have
// renumbered the rowids they point at) and stores the current value. It
// reports whether it reset them. It writes nothing when the value is
// unchanged.
func (s *Store) routedRetentionCheckCursors(ctx context.Context) (bool, error) {
	var version int64
	if err := s.db.QueryRowContext(ctx, `PRAGMA schema_version`).Scan(&version); err != nil {
		return false, fmt.Errorf("routed retention: schema version: %w", err)
	}
	stored, found, err := routedRetentionMetaValue(ctx, s.db, routedRetentionSchemaVersion)
	if err != nil {
		return false, fmt.Errorf("routed retention: read schema version: %w", err)
	}
	if found && stored == version {
		return false, nil
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	if err := sqliteutil.BeginImmediate(ctx, conn); err != nil {
		return false, err
	}
	committed := false
	defer func() {
		if !committed {
			sqliteutil.Rollback(conn)
		}
	}()
	// Re-read under the write lock: the schema may have changed since.
	if err := conn.QueryRowContext(ctx, `PRAGMA schema_version`).Scan(&version); err != nil {
		return false, fmt.Errorf("routed retention: schema version: %w", err)
	}
	if err := routedRetentionResetCursorsTx(ctx, conn, version); err != nil {
		return false, err
	}
	if err := sqliteutil.Commit(ctx, conn); err != nil {
		return false, err
	}
	committed = true
	return true, nil
}

// routedRetentionResetCursorsTx starts every cursor from 0 and stores the
// schema version they now belong to, inside the caller's write transaction.
func routedRetentionResetCursorsTx(ctx context.Context, conn *sql.Conn, version int64) error {
	for _, name := range []string{routedRetentionPRKWatermark, routedRetentionPRKRecheck, routedRetentionHoldsWatermark, routedRetentionHoldsRecheck} {
		if err := routedRetentionStoreCursor(ctx, conn, name, 0); err != nil {
			return err
		}
	}
	return routedRetentionStoreCursor(ctx, conn, routedRetentionSchemaVersion, version)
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
