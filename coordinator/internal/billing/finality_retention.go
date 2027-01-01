package billing

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/sqliteutil"
	"github.com/augstar/macprovider-coordinator/internal/verifiedarchive"
)

// SPEC-022 R-15.12 (Epic #355 P1.5): finality retention. Evidence retention
// (R-15.6) freezes each archived request's settlement finality in
// settlement_evidence_archived_finality, and nothing else ever removes those
// rows. A frozen row answers only a gateway hold that still waits for the
// request's finality. Every gateway lookup is bound (it names the
// reservation's internal request and time), and a bound lookup reaches the
// row only through the request's request_log rows (settlement_finality.go),
// which storage.request_log_retention_days already prunes. An unbound lookup
// reaches it directly; once the row is gone it answers not found, which a
// gateway hold treats as operator review, never as a debit. Rows older than
// billing.finality_retention.retention_days (default 90, never below the
// floor of FinalityRetentionFloorDays) may leave.
//
// This nightly stage, after the ledger rollup and under the same
// single-flight lock, moves such rows out in four steps, each resumable:
//
//  1. Export. It walks the table in rowid order from a persisted cursor and
//     writes every row that was archived before the cutoff, and whose
//     evidence archive is deleted, to a verified archive
//     (settlement-finality-archive-v1). archived_at_utc grows with rowid, so
//     the walk stops at the first younger row, and at a row whose evidence
//     archive is still pending; it never takes the table's highest rowid.
//     The archive record and the cursor commit together.
//  2. Verify. It re-reads the file (checksum, size, counts, every line) and,
//     when billing.retention.offhost_verify_command is set, runs it.
//  3. Mark. One transaction records, for each evidence archive in the file,
//     a per-archive marker (settlement_finality_archive_marks, append-only,
//     with the file's SHA-256) and raises the global
//     finality_pruned_before_utc horizon to the file's cutoff.
//  4. Prune. It streams the verified file and deletes each row by its
//     primary key in short, paced BEGIN IMMEDIATE transactions, only when
//     every column still equals the archived copy, the row is still older
//     than the cutoff (the lower of the file's and the current one), its
//     evidence archive is still deleted, and it is not the table's highest
//     rowid. The first deleting transaction records billing compat contract
//     23.
//
// The no-delete trigger on the table is recreated with a WHEN clause: a
// delete is refused unless the row's evidence archive has a marker and the
// row was archived before the horizon. Only step 4 deletes, and only rows
// of a verified file, so nothing leaves the table unless it is in a
// verified archive.
//
// Tombstones (settlement_evidence_archived_credits) are not touched: they
// are money inputs while their credit exists and leave only with it, in the
// ledger rollup (R-15.11).

const (
	finalityArchiveFormat     = "settlement-finality-archive-v1"
	finalityArchiveNamePrefix = "settlement-finality"
	finalityArchiveTable      = "settlement_evidence_archived_finality"
	finalityArchiveRole       = "detail"

	// Report statuses.
	FinalityRetentionStatusOff               = "off"
	FinalityRetentionStatusNothingDue        = "nothing_due"
	FinalityRetentionStatusPruned            = "pruned"
	FinalityRetentionStatusDisabled          = "disabled"
	FinalityRetentionStatusBudget            = "run_budget_spent"
	FinalityRetentionStatusRefusedFloor      = "refused_below_floor"
	FinalityRetentionStatusDiskLow           = "refused_archive_disk_low"
	FinalityRetentionStatusInvalid           = "refused_archive_invalid"
	FinalityRetentionStatusOffhostUnverified = "refused_offhost_unverified"

	// finalityRetentionScanChunk is the rows one walk read takes.
	finalityRetentionScanChunk = 2000
	// finalityRetentionMaxBatch bounds the rows one delete transaction takes.
	finalityRetentionMaxBatch = 5000
	// finalityRetentionDefaultRunBudget applies when none is set.
	finalityRetentionDefaultRunBudget = time.Hour
)

var (
	errFinalityRetentionFloor    = errors.New("finality retention window is below its floor")
	errFinalityRetentionDisabled = errors.New("finality retention disabled during the run")
	errFinalityRetentionBudget   = errors.New("finality retention run budget spent")
)

// billingCompatContractFinalityRetention is contract 23 (SPEC-022 R-15.12).
const billingCompatContractFinalityRetention = 23

// FinalityRetentionOptions are the effective billing.finality_retention
// settings; the archive and pacing settings are billing.retention's.
type FinalityRetentionOptions struct {
	Enabled bool
	// Retention is how long a frozen row stays after it was archived.
	Retention time.Duration
	// RequestLogRetention is storage.request_log_retention_days and
	// GatewayHoldHorizon billing.finality_retention.gateway_hold_horizon_hours;
	// both set the floor of Retention.
	RequestLogRetention time.Duration
	GatewayHoldHorizon  time.Duration
	ArchiveDir          string
	BatchSize           int
	BatchPause          time.Duration
	// MaxWriteHold is the target duration of one delete transaction (zero:
	// retentionMaxWriteHold).
	MaxWriteHold          time.Duration
	MaxRowsPerArchive     int
	RunBudget             time.Duration
	ArchiveMinFreeBytes   int64
	ArchiveMinFreePercent int
	OffhostVerifier       EvidenceArchiveOffhostVerifier
}

// FinalityRetentionOptionsFromConfig derives the options from coordinator
// config.
func FinalityRetentionOptionsFromConfig(fc config.FinalityRetentionConfig, rc config.BillingRetentionConfig, requestLogRetentionDays int) FinalityRetentionOptions {
	return FinalityRetentionOptions{
		Enabled:               fc.Enabled,
		Retention:             time.Duration(fc.RetentionDays) * 24 * time.Hour,
		RequestLogRetention:   time.Duration(requestLogRetentionDays) * 24 * time.Hour,
		GatewayHoldHorizon:    time.Duration(fc.GatewayHoldHorizonHours) * time.Hour,
		ArchiveDir:            rc.ArchiveDir,
		BatchSize:             rc.BatchSize,
		BatchPause:            time.Duration(rc.BatchPauseMS) * time.Millisecond,
		MaxRowsPerArchive:     fc.MaxRowsPerArchive,
		RunBudget:             time.Duration(fc.RunBudgetMinutes) * time.Minute,
		ArchiveMinFreeBytes:   rc.ArchiveMinFreeBytes,
		ArchiveMinFreePercent: rc.ArchiveMinFreePercent,
		OffhostVerifier:       CommandOffhostVerifier(rc.OffhostVerifyCommand, time.Duration(rc.OffhostVerifyTimeoutSeconds)*time.Second),
	}
}

// floor is the shortest window the code accepts, whatever the config says.
func (o FinalityRetentionOptions) floor() time.Duration {
	days := int((o.RequestLogRetention + 24*time.Hour - 1) / (24 * time.Hour))
	hours := int((o.GatewayHoldHorizon + time.Hour - 1) / time.Hour)
	return time.Duration(config.FinalityRetentionFloorDays(days, hours)) * 24 * time.Hour
}

// normalized refuses a window below the floor, or an unknown request_log
// retention, and clamps the rest.
func (o FinalityRetentionOptions) normalized() (FinalityRetentionOptions, error) {
	if o.RequestLogRetention <= 0 {
		return o, fmt.Errorf("%w: storage.request_log_retention_days is unknown", errFinalityRetentionFloor)
	}
	if floor := o.floor(); o.Retention < floor {
		return o, fmt.Errorf("%w: retention %s < floor %s", errFinalityRetentionFloor, o.Retention, floor)
	}
	o.BatchSize = min(max(o.BatchSize, 1), finalityRetentionMaxBatch)
	if o.BatchPause < 0 {
		o.BatchPause = 0
	}
	if o.MaxRowsPerArchive < 1 {
		o.MaxRowsPerArchive = 1
	}
	if o.RunBudget <= 0 {
		o.RunBudget = finalityRetentionDefaultRunBudget
	}
	return o, nil
}

// FinalityRetentionReport is one run.
type FinalityRetentionReport struct {
	Status string `json:"status"`
	// CutoffUTC is the run's cutoff: rows archived before it may go.
	CutoffUTC string `json:"cutoff_utc,omitempty"`
	// FloorDays is the floor the run checked the window against.
	FloorDays int `json:"floor_days"`
	// Archives counts archives written; PrunedArchives archives fully
	// pruned.
	Archives       int `json:"archives"`
	PrunedArchives int `json:"pruned_archives"`
	// ExportedRows are rows written to archives; KeptRows rows the walk
	// passed without exporting (their evidence archive failed or is
	// missing, or their time is unreadable); PrunedRows rows deleted;
	// SkippedRows archived rows the delete re-check kept.
	ExportedRows int64 `json:"exported_rows"`
	KeptRows     int64 `json:"kept_rows"`
	PrunedRows   int64 `json:"pruned_rows"`
	SkippedRows  int64 `json:"skipped_rows"`
	// ExportCursor is the rowid the walk reached; CaughtUp reports that it
	// met a younger row, a pending evidence archive, a row whose request
	// still has a request_log row, or the table's end.
	ExportCursor int64 `json:"export_cursor"`
	CaughtUp     bool  `json:"caught_up"`
	CursorsReset bool  `json:"cursor_reset,omitempty"`
	// HorizonUTC is finality_pruned_before_utc after the run.
	HorizonUTC         string `json:"finality_pruned_before_utc,omitempty"`
	ArchiveFile        string `json:"archive_file,omitempty"`
	ArchiveSHA256      string `json:"archive_sha256,omitempty"`
	Batches            int    `json:"batches"`
	LongestWriteHoldMS int64  `json:"longest_write_hold_ms"`
	ContendedBatches   int    `json:"contended_batches"`
	WALWaitMS          int64  `json:"wal_wait_ms"`
	DurationMS         int64  `json:"duration_ms"`
	Error              string `json:"error,omitempty"`
}

// SetFinalityRetentionOptions installs the effective settings (startup and
// SIGHUP). The request_log pruner keeps the retention it started with, so the
// floor keeps the larger of that value and a reloaded one: a reload that
// lowers storage.request_log_retention_days never lowers the floor.
func (s *Store) SetFinalityRetentionOptions(opts FinalityRetentionOptions) {
	if s == nil {
		return
	}
	s.evidenceRetention.mu.Lock()
	defer s.evidenceRetention.mu.Unlock()
	copied := opts
	if prev := s.evidenceRetention.finality; prev != nil && prev.RequestLogRetention > copied.RequestLogRetention {
		copied.RequestLogRetention = prev.RequestLogRetention
	}
	s.evidenceRetention.finality = &copied
}

func (s *Store) finalityRetentionOptions() (FinalityRetentionOptions, bool) {
	s.evidenceRetention.mu.Lock()
	defer s.evidenceRetention.mu.Unlock()
	if s.evidenceRetention.finality == nil {
		return FinalityRetentionOptions{}, false
	}
	return *s.evidenceRetention.finality, true
}

// finalityRetentionLive reports whether the installed options still enable
// the stage: a SIGHUP kill switch stops a run at its next transaction. A
// store with no options installed (tests calling RunFinalityRetention
// directly) counts as enabled.
func (s *Store) finalityRetentionLive() bool {
	opts, ok := s.finalityRetentionOptions()
	return !ok || opts.Enabled
}

// finalityNoDeleteTriggerSQL is the no-delete trigger of the frozen
// finality table: a row may be deleted only when its evidence archive has a
// finality export marker and it was archived before the global horizon.
const finalityNoDeleteTriggerSQL = `CREATE TRIGGER trg_seaf_no_delete
BEFORE DELETE ON settlement_evidence_archived_finality
WHEN NOT EXISTS (SELECT 1 FROM settlement_finality_archive_marks m WHERE m.evidence_archive_id = OLD.archive_id)
  OR NOT EXISTS (SELECT 1 FROM settlement_finality_retention_state st
                  WHERE st.id = 1 AND julianday(OLD.archived_at_utc) < julianday(st.finality_pruned_before_utc))
BEGIN
    SELECT RAISE(ABORT, 'settlement evidence archived finality is permanent');
END`

func (s *Store) ensureFinalityRetentionTables(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS settlement_finality_archives (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    file_name TEXT NOT NULL UNIQUE,
    sha256 TEXT NOT NULL CHECK(length(sha256) = 64 AND sha256 NOT GLOB '*[^0-9a-f]*'),
    size_bytes INTEGER NOT NULL CHECK(size_bytes > 0),
    row_count INTEGER NOT NULL CHECK(row_count > 0),
    row_counts_json TEXT NOT NULL,
    cutoff_utc TEXT NOT NULL,
    -- The export cursor before the walk that wrote the file: a failed file
    -- moves the cursor back here, so its rows are exported again.
    walk_from_rowid INTEGER NOT NULL CHECK(walk_from_rowid >= 0),
    status TEXT NOT NULL CHECK(status IN ('exported','verified','pruned','failed')),
    pruned_rows INTEGER NOT NULL DEFAULT 0 CHECK(pruned_rows >= 0),
    last_error TEXT NOT NULL DEFAULT '',
    created_at_utc TEXT NOT NULL,
    updated_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sfa_status ON settlement_finality_archives(status, id);
-- One row per evidence archive whose frozen finality is in a verified
-- finality archive (the first such file). Append-only.
CREATE TABLE IF NOT EXISTS settlement_finality_archive_marks (
    evidence_archive_id INTEGER PRIMARY KEY,
    finality_archive_id INTEGER NOT NULL,
    sha256 TEXT NOT NULL,
    marked_at_utc TEXT NOT NULL
);
CREATE TRIGGER IF NOT EXISTS trg_sfam_immutable
BEFORE UPDATE ON settlement_finality_archive_marks
BEGIN
    SELECT RAISE(ABORT, 'settlement finality archive mark is immutable');
END;
CREATE TRIGGER IF NOT EXISTS trg_sfam_no_delete
BEFORE DELETE ON settlement_finality_archive_marks
BEGIN
    SELECT RAISE(ABORT, 'settlement finality archive mark is permanent');
END;
CREATE TABLE IF NOT EXISTS settlement_finality_retention_state (
    id INTEGER PRIMARY KEY CHECK(id = 1),
    export_cursor_rowid INTEGER NOT NULL DEFAULT 0 CHECK(export_cursor_rowid >= 0),
    cursor_schema_version INTEGER NOT NULL DEFAULT -1,
    -- Rows archived before this time may have been deleted ('' = none).
    finality_pruned_before_utc TEXT NOT NULL DEFAULT '',
    updated_at_utc TEXT NOT NULL
);
CREATE TRIGGER IF NOT EXISTS trg_sfrs_horizon_forward
BEFORE UPDATE OF finality_pruned_before_utc ON settlement_finality_retention_state
WHEN OLD.finality_pruned_before_utc <> ''
 AND (julianday(NEW.finality_pruned_before_utc) IS NULL
      OR julianday(NEW.finality_pruned_before_utc) < julianday(OLD.finality_pruned_before_utc))
BEGIN
    SELECT RAISE(ABORT, 'finality_pruned_before_utc only moves forward');
END;`); err != nil {
		return fmt.Errorf("finality retention: ensure tables: %w", err)
	}
	// Replace the unconditional no-delete trigger only when its text differs,
	// so a restart does not change the schema version.
	var current string
	err := s.db.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'trigger' AND name = 'trg_seaf_no_delete'`).Scan(&current)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("finality retention: read no-delete trigger: %w", err)
	}
	if strings.TrimSpace(current) == finalityNoDeleteTriggerSQL {
		return nil
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := sqliteutil.BeginImmediate(ctx, conn); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			sqliteutil.Rollback(conn)
		}
	}()
	if _, err := conn.ExecContext(ctx, `DROP TRIGGER IF EXISTS trg_seaf_no_delete`); err != nil {
		return fmt.Errorf("finality retention: drop no-delete trigger: %w", err)
	}
	if _, err := conn.ExecContext(ctx, finalityNoDeleteTriggerSQL); err != nil {
		return fmt.Errorf("finality retention: create no-delete trigger: %w", err)
	}
	if err := sqliteutil.Commit(ctx, conn); err != nil {
		return err
	}
	committed = true
	return nil
}

// finalityRetentionWalkSQL reads the rows past the export cursor in rowid
// order: each row, whether it was archived before the cutoff (?1; NULL for
// an unreadable time), its evidence archive's status, and whether request_log
// still holds a row of its request.
const finalityRetentionWalkSQL = `
SELECT f.rowid, f.account_scope_hash, f.request_id, f.archive_id, f.finality_json, f.archived_at_utc,
       julianday(f.archived_at_utc) < julianday(?1),
       COALESCE((SELECT a.status FROM settlement_evidence_archives a WHERE a.id = f.archive_id), ''),
       EXISTS (SELECT 1 FROM request_log rl WHERE rl.request_id = f.request_id)
  FROM settlement_evidence_archived_finality f
 WHERE f.rowid > ?2
 ORDER BY f.rowid
 LIMIT ?3`

// finalityRetentionDeleteSQL deletes one archived row by its primary key
// when every column still equals the archived copy (?1..?5), it was archived
// before the cutoff (?6), it is not the table's highest rowid (deleting that
// one would let SQLite hand its rowid out again, below the export cursor),
// its evidence archive is still deleted, and request_log holds no row of its
// request (a bound lookup reaches the frozen row only through request_log, so
// the row stays while one is left, whatever the configured retention says).
const finalityRetentionDeleteSQL = `
DELETE FROM settlement_evidence_archived_finality
 WHERE account_scope_hash = ?1 AND request_id = ?2
   AND archive_id = ?3 AND finality_json = ?4 AND archived_at_utc = ?5
   AND julianday(archived_at_utc) < julianday(?6)
   AND rowid < (SELECT MAX(rowid) FROM settlement_evidence_archived_finality)
   AND EXISTS (SELECT 1 FROM settlement_evidence_archives a WHERE a.id = ?3 AND a.status = 'deleted')
   AND NOT EXISTS (SELECT 1 FROM request_log rl WHERE rl.request_id = ?2)`

// finalityRetentionPresentSQL tells a row the delete re-check kept from
// one an earlier run already deleted.
const finalityRetentionPresentSQL = `
SELECT COUNT(*) FROM settlement_evidence_archived_finality
 WHERE account_scope_hash = ?1 AND request_id = ?2
   AND archive_id = ?3 AND finality_json = ?4 AND archived_at_utc = ?5`

// finalityRetentionMarkSQL records the per-evidence-archive marker.
const finalityRetentionMarkSQL = `
INSERT INTO settlement_finality_archive_marks (evidence_archive_id, finality_archive_id, sha256, marked_at_utc)
VALUES (?, ?, ?, ?)
ON CONFLICT(evidence_archive_id) DO NOTHING`

type finalityArchiveRecord struct {
	id            int64
	fileName      string
	status        string
	cutoff        time.Time
	walkFromRowid int64
	manifest      verifiedarchive.Manifest
}

// RunFinalityRetention resumes or writes a finality archive, verifies it,
// marks it and deletes its rows, repeating until nothing is due, a refusal
// stops it, or the run budget is spent. It shares the evidence retention
// single-flight lock.
func (s *Store) RunFinalityRetention(ctx context.Context, opts FinalityRetentionOptions) (report FinalityRetentionReport, err error) {
	if !opts.Enabled {
		return FinalityRetentionReport{Status: FinalityRetentionStatusOff}, nil
	}
	if !s.evidenceRetentionRun.TryLock() {
		return FinalityRetentionReport{}, ErrEvidenceRetentionBusy
	}
	defer s.evidenceRetentionRun.Unlock()
	began := time.Now()
	report = FinalityRetentionReport{Status: FinalityRetentionStatusNothingDue, FloorDays: int(opts.floor() / (24 * time.Hour))}
	var pacer *retentionPacer
	defer func() {
		if pacer != nil {
			report.Batches = pacer.batches
			report.LongestWriteHoldMS = pacer.longestHold.Milliseconds()
			report.ContendedBatches = pacer.contendedBatches
			report.WALWaitMS = pacer.walWaited.Milliseconds()
		}
		if h, herr := s.finalityRetentionHorizon(context.WithoutCancel(ctx)); herr == nil {
			report.HorizonUTC = h
		}
		report.DurationMS = time.Since(began).Milliseconds()
		if err != nil {
			report.Error = err.Error()
		}
	}()
	opts, err = opts.normalized()
	if err != nil {
		report.Status = FinalityRetentionStatusRefusedFloor
		return report, err
	}
	if opts.ArchiveDir == "" {
		if opts.ArchiveDir, err = s.defaultEvidenceArchiveDir(ctx); err != nil {
			return report, err
		}
	}
	now := s.nowUTC()
	cutoff := now.Add(-opts.Retention)
	report.CutoffUTC = sqliteTimeText(cutoff)
	deadline := now.Add(opts.RunBudget)
	pacer = newRetentionPacer(ctx, s.db, "finality_retention", opts.MaxWriteHold, opts.BatchPause, opts.BatchSize)
	mayRun := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !s.nowUTC().Before(deadline) {
			return errFinalityRetentionBudget
		}
		if !s.finalityRetentionLive() {
			return errFinalityRetentionDisabled
		}
		return nil
	}
	pacer.mayRun = mayRun
	// finish maps the run's stop errors to statuses.
	finish := func(err error) (FinalityRetentionReport, error) {
		switch {
		case errors.Is(err, errFinalityRetentionBudget):
			report.Status = FinalityRetentionStatusBudget
			return report, nil
		case errors.Is(err, errFinalityRetentionDisabled):
			report.Status = FinalityRetentionStatusDisabled
			return report, nil
		}
		return report, err
	}
	for {
		if err := mayRun(); err != nil {
			return finish(err)
		}
		archive, err := s.pendingFinalityArchive(ctx)
		if err != nil {
			return report, err
		}
		if archive == nil {
			free, total, err := archiveFilesystemSpaceFunc(opts.ArchiveDir)
			if err != nil {
				return report, err
			}
			if reason := verifiedarchive.BelowFloor(free, total, opts.ArchiveMinFreeBytes, opts.ArchiveMinFreePercent); reason != "" {
				report.Status = FinalityRetentionStatusDiskLow
				report.Error = reason
				return report, nil
			}
			// A window raised by a reload since the run began applies at once.
			exportCutoff := cutoff
			if cur, ok := s.finalityRetentionOptions(); ok && cur.Retention > opts.Retention {
				exportCutoff = s.nowUTC().Add(-cur.Retention)
			}
			archive, err = s.exportFinalityArchive(ctx, opts, exportCutoff, deadline, &report)
			if errors.Is(err, errEvidenceArchiveDiskLow) {
				report.Status = FinalityRetentionStatusDiskLow
				report.Error = err.Error()
				return report, nil
			}
			if err != nil {
				return finish(err)
			}
			if archive == nil {
				return report, nil
			}
			report.Archives++
		}
		report.ArchiveFile, report.ArchiveSHA256 = archive.fileName, archive.manifest.SHA256
		if err := mayRun(); err != nil {
			return finish(err)
		}
		path := filepath.Join(opts.ArchiveDir, archive.fileName)
		verified, evidenceArchives, verr := verifyFinalityArchive(path, archive.manifest)
		if verr != nil {
			report.Status = FinalityRetentionStatusInvalid
			return report, errors.Join(verr, s.refuseFinalityArchive(context.WithoutCancel(ctx), archive, verr))
		}
		if err := mayRun(); err != nil {
			return finish(err)
		}
		if archive.status == "exported" {
			if opts.OffhostVerifier != nil {
				if oerr := opts.OffhostVerifier(ctx, verified.Path, verified.Manifest.SHA256); oerr != nil {
					report.Status = FinalityRetentionStatusOffhostUnverified
					report.Error = oerr.Error()
					_ = s.setFinalityArchiveStatus(context.WithoutCancel(ctx), archive.id, "exported", oerr.Error())
					return report, nil
				}
			}
			if err := mayRun(); err != nil {
				return finish(err)
			}
			if err := s.markFinalityArchive(ctx, archive, evidenceArchives); err != nil {
				return report, err
			}
		}
		pruned, skipped, err := s.pruneFinalityArchive(ctx, pacer, opts, archive, verified, deadline, mayRun)
		report.PrunedRows += pruned
		report.SkippedRows += skipped
		if err != nil {
			if errors.Is(err, verifiedarchive.ErrInvalid) {
				report.Status = FinalityRetentionStatusInvalid
				return report, errors.Join(err, s.refuseFinalityArchive(context.WithoutCancel(ctx), archive, err))
			}
			return finish(err)
		}
		if err := s.finishFinalityArchive(ctx, archive, skipped); err != nil {
			return report, err
		}
		report.PrunedArchives++
		report.Status = FinalityRetentionStatusPruned
		if skipped > 0 {
			// The cursor moved back over rows the re-check kept: end the run,
			// so it does not export the same rows again at once.
			return report, nil
		}
	}
}

func (s *Store) finalityRetentionHorizon(ctx context.Context) (string, error) {
	var h string
	err := s.reader().QueryRowContext(ctx, `SELECT finality_pruned_before_utc FROM settlement_finality_retention_state WHERE id = 1`).Scan(&h)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return h, err
}

// pendingFinalityArchive returns the oldest archive that is not pruned or
// failed, so an interrupted run resumes it instead of writing another.
func (s *Store) pendingFinalityArchive(ctx context.Context) (*finalityArchiveRecord, error) {
	var rec finalityArchiveRecord
	var countsJSON, cutoffText string
	err := s.db.QueryRowContext(ctx, `
SELECT id, file_name, status, sha256, size_bytes, row_count, row_counts_json, cutoff_utc, walk_from_rowid, created_at_utc
  FROM settlement_finality_archives
 WHERE status IN ('exported', 'verified')
 ORDER BY id
 LIMIT 1`).Scan(&rec.id, &rec.fileName, &rec.status, &rec.manifest.SHA256, &rec.manifest.SizeBytes, &rec.manifest.RequestCount,
		&countsJSON, &cutoffText, &rec.walkFromRowid, &rec.manifest.CreatedAtUTC)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(countsJSON), &rec.manifest.RowCounts); err != nil {
		return nil, err
	}
	if rec.cutoff, err = time.Parse(time.RFC3339Nano, cutoffText); err != nil {
		return nil, fmt.Errorf("finality archive %d: cutoff %q: %w", rec.id, cutoffText, err)
	}
	rec.manifest.Format = finalityArchiveFormat
	rec.manifest.ArchiveFile = rec.fileName
	rec.manifest.CutoffWindowEndUTC = cutoffText
	return &rec, nil
}

func (s *Store) setFinalityArchiveStatus(ctx context.Context, id int64, status, lastError string) error {
	if len(lastError) > 1000 {
		lastError = lastError[:1000]
	}
	_, err := s.db.ExecContext(ctx, `
UPDATE settlement_finality_archives SET status = ?, last_error = ?, updated_at_utc = ? WHERE id = ?`,
		status, lastError, sqliteTimeText(s.nowUTC()), id)
	return err
}

// finishFinalityArchive marks an archive pruned. When the delete re-check
// kept any of its rows that are still present (the window was raised since
// the export, or a request_log row came back), the export cursor moves back
// to where the archive's walk started, in the same transaction, so rows it
// kept are exported again once they are due.
func (s *Store) finishFinalityArchive(ctx context.Context, archive *finalityArchiveRecord, skipped int64) error {
	stamp := sqliteTimeText(s.nowUTC())
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE settlement_finality_archives SET status = 'pruned', last_error = '', updated_at_utc = ? WHERE id = ?`, stamp, archive.id); err != nil {
		return err
	}
	if skipped > 0 {
		if _, err := tx.ExecContext(ctx, `
UPDATE settlement_finality_retention_state
   SET export_cursor_rowid = MIN(export_cursor_rowid, ?), updated_at_utc = ?
 WHERE id = 1`, archive.walkFromRowid, stamp); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// refuseFinalityArchive handles an archive that failed verification. An
// archive still exported has deleted nothing and has no marks: it is marked
// failed and its rows are exported again. A verified archive may already
// have deleted rows (it is then their only copy besides any off-host one),
// and the error may be transient (the file briefly unreadable, the archive
// directory changed): it stays verified with the error recorded, and every
// run refuses it until an operator restores the file.
func (s *Store) refuseFinalityArchive(ctx context.Context, archive *finalityArchiveRecord, cause error) error {
	if archive.status != "exported" {
		return s.setFinalityArchiveStatus(ctx, archive.id, archive.status, cause.Error())
	}
	return s.failFinalityArchive(ctx, archive, cause)
}

// failFinalityArchive marks an archive failed and moves the export cursor
// back to where its walk started, so its rows are exported again. Only an
// archive that deleted nothing is failed (refuseFinalityArchive).
func (s *Store) failFinalityArchive(ctx context.Context, archive *finalityArchiveRecord, cause error) error {
	msg := cause.Error()
	if len(msg) > 1000 {
		msg = msg[:1000]
	}
	stamp := sqliteTimeText(s.nowUTC())
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE settlement_finality_archives SET status = 'failed', last_error = ?, updated_at_utc = ? WHERE id = ?`, msg, stamp, archive.id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE settlement_finality_retention_state
   SET export_cursor_rowid = MIN(export_cursor_rowid, ?), updated_at_utc = ?
 WHERE id = 1`, archive.walkFromRowid, stamp); err != nil {
		return err
	}
	return tx.Commit()
}

// finalityRow is one row of the frozen finality table.
type finalityRow struct {
	scopeHash, requestID, finalityJSON, archivedAt string
	archiveID                                      int64
}

func (r finalityRow) archiveRow() archiveRow {
	return archiveRow{
		"account_scope_hash": r.scopeHash,
		"request_id":         r.requestID,
		"archive_id":         r.archiveID,
		"finality_json":      r.finalityJSON,
		"archived_at_utc":    r.archivedAt,
	}
}

// exportFinalityArchive walks the table from the export cursor and writes
// the rows due to a new archive. The archive record and the cursor commit in
// one transaction. It returns nil when nothing is due (the cursor may still
// have moved past kept rows).
func (s *Store) exportFinalityArchive(ctx context.Context, opts FinalityRetentionOptions, cutoff, deadline time.Time, report *FinalityRetentionReport) (*finalityArchiveRecord, error) {
	var version int64
	if err := s.db.QueryRowContext(ctx, `PRAGMA schema_version`).Scan(&version); err != nil {
		return nil, fmt.Errorf("finality retention: schema version: %w", err)
	}
	var cursor, storedVersion int64
	err := s.db.QueryRowContext(ctx, `SELECT export_cursor_rowid, cursor_schema_version FROM settlement_finality_retention_state WHERE id = 1`).Scan(&cursor, &storedVersion)
	if errors.Is(err, sql.ErrNoRows) {
		cursor, storedVersion = 0, -1
	} else if err != nil {
		return nil, err
	}
	if storedVersion == -1 {
		cursor = 0
	} else if storedVersion != version {
		// A VACUUM (or any schema change) may have renumbered the rowids: the
		// walk starts again from 0. It only re-reads rows still present, and
		// every delete re-checks its row.
		cursor = 0
		report.CursorsReset = true
	}
	walkFrom := cursor
	var maxRowid sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(rowid) FROM settlement_evidence_archived_finality`).Scan(&maxRowid); err != nil {
		return nil, fmt.Errorf("finality retention: max rowid: %w", err)
	}
	cutoffText := sqliteTimeText(cutoff)
	var w *verifiedarchive.Writer
	abort := func() { w.Abort() }
	spaceGuard := func() error {
		free, total, err := archiveFilesystemSpaceFunc(opts.ArchiveDir)
		if err != nil {
			return err
		}
		if reason := verifiedarchive.BelowFloor(free, total, opts.ArchiveMinFreeBytes, opts.ArchiveMinFreePercent); reason != "" {
			return fmt.Errorf("%w: %s", errEvidenceArchiveDiskLow, reason)
		}
		return nil
	}
	exported := 0
	next := cursor
	done, budgetStop := false, false
	for !done && exported < opts.MaxRowsPerArchive {
		if err := ctx.Err(); err != nil {
			abort()
			return nil, err
		}
		if !s.finalityRetentionLive() {
			abort()
			return nil, errFinalityRetentionDisabled
		}
		if !s.nowUTC().Before(deadline) {
			// A long run of kept rows: write what the walk has, and go on
			// from here next run.
			budgetStop = true
			break
		}
		rows, err := s.reader().QueryContext(ctx, finalityRetentionWalkSQL, cutoffText, next, min(finalityRetentionScanChunk, opts.MaxRowsPerArchive-exported))
		if err != nil {
			abort()
			return nil, fmt.Errorf("finality retention: walk: %w", err)
		}
		type walked struct {
			rowid  int64
			row    finalityRow
			old    sql.NullInt64
			status string
			logged bool
		}
		var batch []walked
		for rows.Next() {
			var x walked
			if err := rows.Scan(&x.rowid, &x.row.scopeHash, &x.row.requestID, &x.row.archiveID, &x.row.finalityJSON, &x.row.archivedAt, &x.old, &x.status, &x.logged); err != nil {
				rows.Close()
				abort()
				return nil, err
			}
			batch = append(batch, x)
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			abort()
			return nil, err
		}
		if len(batch) == 0 {
			done = true
			break
		}
		for _, x := range batch {
			if x.rowid >= maxRowid.Int64 {
				// The table's highest rowid stays (see finalityRetentionDeleteSQL).
				done = true
				break
			}
			if x.old.Valid && x.old.Int64 == 0 {
				// archived_at_utc grows with rowid: every row after it is younger.
				done = true
				break
			}
			if x.status == evidenceArchiveStatusExported || x.status == evidenceArchiveStatusOffhostVerified {
				// Its evidence archive is still being deleted: wait for it.
				done = true
				break
			}
			if x.logged {
				// request_log still holds the request (its prune lags): wait
				// for it rather than pass the row.
				done = true
				break
			}
			if !x.old.Valid || x.status != evidenceArchiveStatusDeleted {
				// An unreadable time, or an evidence archive that failed or is
				// missing: the row stays hot for good.
				report.KeptRows++
				next = x.rowid
				continue
			}
			if w == nil {
				if w, err = verifiedarchive.NewWriter(opts.ArchiveDir, finalityArchiveNamePrefix, finalityArchiveFormat, s.nowUTC(), cutoffText); err != nil {
					return nil, err
				}
				w.SetSpaceGuard(evidenceArchiveSpaceCheckBytes, spaceGuard)
			}
			if err := w.WriteGroup(x.row.scopeHash+"/"+x.row.requestID, nil, []verifiedarchive.TableRows{
				archiveTableRows(finalityArchiveTable, finalityArchiveRole, []archiveRow{x.row.archiveRow()}),
			}); err != nil {
				abort()
				return nil, err
			}
			exported++
			next = x.rowid
			if exported >= opts.MaxRowsPerArchive {
				break
			}
		}
	}
	report.CaughtUp = done
	var manifest verifiedarchive.Manifest
	recorded := false
	if w != nil {
		var finalPath string
		if manifest, finalPath, err = w.Finish(); err != nil {
			return nil, err
		}
		// A file whose record does not commit is removed, so no archive
		// lies in the directory without a record (its rows are exported
		// again next run).
		defer func() {
			if !recorded {
				_ = os.Remove(finalPath + verifiedarchive.ManifestSuffix)
				_ = os.Remove(finalPath)
			}
		}()
	}
	// The record and the cursor commit together, under the write lock, where
	// the schema version is read again.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err := sqliteutil.BeginImmediate(ctx, conn); err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			sqliteutil.Rollback(conn)
		}
	}()
	var nowVersion int64
	if err := conn.QueryRowContext(ctx, `PRAGMA schema_version`).Scan(&nowVersion); err != nil {
		return nil, err
	}
	store := next
	if nowVersion != version {
		store = 0
	}
	report.ExportCursor = store
	stamp := sqliteTimeText(s.nowUTC())
	if _, err := conn.ExecContext(ctx, `
INSERT INTO settlement_finality_retention_state (id, export_cursor_rowid, cursor_schema_version, updated_at_utc) VALUES (1, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET export_cursor_rowid = excluded.export_cursor_rowid,
    cursor_schema_version = excluded.cursor_schema_version, updated_at_utc = excluded.updated_at_utc`, store, nowVersion, stamp); err != nil {
		return nil, err
	}
	var rec *finalityArchiveRecord
	if w != nil {
		countsJSON, err := json.Marshal(manifest.RowCounts)
		if err != nil {
			return nil, err
		}
		res, err := conn.ExecContext(ctx, `
INSERT INTO settlement_finality_archives (
    file_name, sha256, size_bytes, row_count, row_counts_json, cutoff_utc, walk_from_rowid,
    status, created_at_utc, updated_at_utc
) VALUES (?, ?, ?, ?, ?, ?, ?, 'exported', ?, ?)`,
			manifest.ArchiveFile, manifest.SHA256, manifest.SizeBytes, manifest.RequestCount, string(countsJSON),
			cutoffText, walkFrom, manifest.CreatedAtUTC, stamp)
		if err != nil {
			return nil, err
		}
		id, err := res.LastInsertId()
		if err != nil {
			return nil, err
		}
		rec = &finalityArchiveRecord{id: id, fileName: manifest.ArchiveFile, status: "exported", cutoff: cutoff, walkFromRowid: walkFrom, manifest: manifest}
	}
	if err := sqliteutil.Commit(ctx, conn); err != nil {
		return nil, err
	}
	committed = true
	recorded = true
	if rec != nil {
		report.ExportedRows += int64(rec.manifest.RequestCount)
	} else if budgetStop {
		return nil, errFinalityRetentionBudget
	}
	return rec, nil
}

func finalityKnownTable(table string) bool { return table == finalityArchiveTable }

// verifyFinalityArchive re-reads the archive against its manifest and
// returns its group digests and the evidence archives its rows belong to.
// Every group must hold exactly one finality row.
func verifyFinalityArchive(path string, manifest verifiedarchive.Manifest) (verifiedarchive.Verified, []int64, error) {
	digests := map[string][32]byte{}
	archives := map[int64]bool{}
	err := verifiedarchive.Stream(path, manifest, finalityKnownTable, func(g verifiedarchive.Group) error {
		row, err := finalityRowFromGroup(g)
		if err != nil {
			return err
		}
		digests[g.ID] = g.Digest
		archives[row.archiveID] = true
		return nil
	})
	if err != nil {
		return verifiedarchive.Verified{}, nil, err
	}
	ids := make([]int64, 0, len(archives))
	for id := range archives {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return verifiedarchive.Verified{Path: path, Manifest: manifest, Digests: digests}, ids, nil
}

func finalityRowFromGroup(g verifiedarchive.Group) (finalityRow, error) {
	rows := g.Rows[finalityArchiveTable]
	if len(rows) != 1 || len(g.Rows) != 1 {
		return finalityRow{}, fmt.Errorf("%w: finality group %q holds %d rows", verifiedarchive.ErrInvalid, g.ID, len(rows))
	}
	r := archiveRow(rows[0])
	var out finalityRow
	var ok [5]bool
	out.scopeHash, ok[0] = r.str("account_scope_hash")
	out.requestID, ok[1] = r.str("request_id")
	out.archiveID, ok[2] = r.int64("archive_id")
	out.finalityJSON, ok[3] = r.str("finality_json")
	out.archivedAt, ok[4] = r.str("archived_at_utc")
	for _, v := range ok {
		if !v {
			return finalityRow{}, fmt.Errorf("%w: finality group %q has a missing or mistyped column", verifiedarchive.ErrInvalid, g.ID)
		}
	}
	if len(r) != 5 || g.ID != out.scopeHash+"/"+out.requestID {
		return finalityRow{}, fmt.Errorf("%w: finality group %q does not match its row", verifiedarchive.ErrInvalid, g.ID)
	}
	return out, nil
}

// markFinalityArchive records the verified archive: a marker for each of its
// evidence archives, the horizon raised to its cutoff, and status verified,
// in one transaction.
func (s *Store) markFinalityArchive(ctx context.Context, archive *finalityArchiveRecord, evidenceArchives []int64) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := sqliteutil.BeginImmediate(ctx, conn); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			sqliteutil.Rollback(conn)
		}
	}()
	stamp := sqliteTimeText(s.nowUTC())
	for _, id := range evidenceArchives {
		if _, err := conn.ExecContext(ctx, finalityRetentionMarkSQL, id, archive.id, archive.manifest.SHA256, stamp); err != nil {
			return fmt.Errorf("finality retention: mark evidence archive %d: %w", id, err)
		}
	}
	horizon := sqliteTimeText(archive.cutoff)
	if _, err := conn.ExecContext(ctx, `
INSERT INTO settlement_finality_retention_state (id, finality_pruned_before_utc, updated_at_utc) VALUES (1, ?1, ?2)
ON CONFLICT(id) DO UPDATE SET
    finality_pruned_before_utc = CASE
        WHEN finality_pruned_before_utc = '' OR julianday(finality_pruned_before_utc) < julianday(?1) THEN ?1
        ELSE finality_pruned_before_utc END,
    updated_at_utc = ?2`, horizon, stamp); err != nil {
		return fmt.Errorf("finality retention: raise horizon: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `UPDATE settlement_finality_archives SET status = 'verified', last_error = '', updated_at_utc = ? WHERE id = ?`, stamp, archive.id); err != nil {
		return err
	}
	if err := sqliteutil.Commit(ctx, conn); err != nil {
		return err
	}
	committed = true
	archive.status = "verified"
	return nil
}

// pruneFinalityArchive streams the verified archive and deletes its rows in
// paced transactions. It returns the rows deleted and the rows the re-check
// kept; rows an earlier run already deleted count as neither.
func (s *Store) pruneFinalityArchive(ctx context.Context, pacer *retentionPacer, opts FinalityRetentionOptions, archive *finalityArchiveRecord, verified verifiedarchive.Verified, deadline time.Time, mayRun func() error) (int64, int64, error) {
	var pruned, skipped int64
	var batch []finalityRow
	run := func() error {
		for len(batch) > 0 {
			if err := mayRun(); err != nil {
				return err
			}
			if err := pacer.wait(ctx, deadline.Sub(s.nowUTC())); err != nil {
				return err
			}
			if err := mayRun(); err != nil {
				return err
			}
			// The cutoff is the lower of the archive's and the current one, so
			// a window raised since the export deletes nothing it now keeps.
			cutoff := archive.cutoff
			if cur, ok := s.finalityRetentionOptions(); ok && cur.Retention > 0 {
				if c := s.nowUTC().Add(-max(cur.Retention, opts.Retention)); c.Before(cutoff) {
					cutoff = c
				}
			}
			chunk := batch[:min(len(batch), max(pacer.size, 1))]
			handled, deleted, gone, err := s.pruneFinalityBatch(ctx, pacer, archive.id, chunk, cutoff)
			if err != nil {
				return err
			}
			pruned += deleted
			skipped += int64(handled) - deleted - gone
			batch = batch[handled:]
		}
		return nil
	}
	err := verifiedarchive.Stream(verified.Path, verified.Manifest, finalityKnownTable, func(g verifiedarchive.Group) error {
		if want, ok := verified.Digests[g.ID]; !ok || want != g.Digest {
			return fmt.Errorf("%w: finality row %q changed since verification", verifiedarchive.ErrInvalid, g.ID)
		}
		row, err := finalityRowFromGroup(g)
		if err != nil {
			return err
		}
		batch = append(batch, row)
		if len(batch) >= opts.BatchSize {
			return run()
		}
		return nil
	})
	if err != nil {
		return pruned, skipped, err
	}
	return pruned, skipped, run()
}

// finalityRetentionAfterBatchHook, set only by tests, runs after each
// committed delete transaction.
var finalityRetentionAfterBatchHook func()

// pruneFinalityBatch deletes rows from the front of batch in one
// transaction, which it commits early once the pacer's target duration is
// spent. It returns how many rows it handled (at least one), deleted, and
// found already gone (deleted by an earlier, interrupted run).
func (s *Store) pruneFinalityBatch(ctx context.Context, pacer *retentionPacer, archiveID int64, batch []finalityRow, cutoff time.Time) (int, int64, int64, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return 0, 0, 0, err
	}
	defer conn.Close()
	hold := pacer.begin()
	handled := 0
	defer func() { hold.end(handled) }()
	if err := sqliteutil.BeginImmediate(ctx, conn); err != nil {
		return 0, 0, 0, err
	}
	committed := false
	defer func() {
		if !committed {
			sqliteutil.Rollback(conn)
		}
	}()
	cutoffText := sqliteTimeText(cutoff)
	var deleted, gone int64
	for _, r := range batch {
		if hold.spent(handled) {
			break
		}
		handled++
		res, err := conn.ExecContext(ctx, finalityRetentionDeleteSQL, r.scopeHash, r.requestID, r.archiveID, r.finalityJSON, r.archivedAt, cutoffText)
		if err != nil {
			return 0, 0, 0, fmt.Errorf("finality retention: delete: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, 0, 0, err
		}
		if n == 0 {
			// A row an earlier, interrupted run already deleted is done, not
			// kept: only a row that is still present counts as skipped.
			var present int
			if err := conn.QueryRowContext(ctx, finalityRetentionPresentSQL, r.scopeHash, r.requestID, r.archiveID, r.finalityJSON, r.archivedAt).Scan(&present); err != nil {
				return 0, 0, 0, fmt.Errorf("finality retention: presence check: %w", err)
			}
			if present == 0 {
				gone++
			}
		}
		deleted += n
	}
	if deleted > 0 {
		// SPEC-022 R-15.12 contract 23: frozen finality rows leave the
		// database; a contract-22 binary's specs and tools treat them as
		// permanent.
		if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractFinalityRetention); err != nil {
			return 0, 0, 0, err
		}
		if _, err := conn.ExecContext(ctx, `
UPDATE settlement_finality_archives SET pruned_rows = pruned_rows + ?, updated_at_utc = ? WHERE id = ?`,
			deleted, sqliteTimeText(s.nowUTC()), archiveID); err != nil {
			return 0, 0, 0, err
		}
	}
	if err := sqliteutil.Commit(ctx, conn); err != nil {
		return 0, 0, 0, err
	}
	committed = true
	if finalityRetentionAfterBatchHook != nil {
		finalityRetentionAfterBatchHook()
	}
	return handled, deleted, gone, nil
}

// finalityRetentionLogLine is the nightly run's log line.
func finalityRetentionLogLine(r FinalityRetentionReport) string {
	level := "info"
	if r.Error != "" {
		level = "warn"
	}
	return fmt.Sprintf("finality retention: level=%s status=%s cutoff=%s floor_days=%d archives=%d pruned_archives=%d exported_rows=%d kept_rows=%d pruned_rows=%d skipped_rows=%d export_cursor=%d caught_up=%t cursor_reset=%t finality_pruned_before=%s batches=%d longest_write_hold_ms=%d contended_batches=%d wal_wait_ms=%d duration_ms=%d archive_sha256=%s reason=%q",
		level, r.Status, r.CutoffUTC, r.FloorDays, r.Archives, r.PrunedArchives, r.ExportedRows, r.KeptRows, r.PrunedRows, r.SkippedRows, r.ExportCursor, r.CaughtUp, r.CursorsReset, r.HorizonUTC, r.Batches, r.LongestWriteHoldMS, r.ContendedBatches, r.WALWaitMS, r.DurationMS, r.ArchiveSHA256, r.Error)
}

// runNightlyFinalityRetention is the nightly stage after the ledger rollup.
func (s *Store) runNightlyFinalityRetention(ctx context.Context, logf func(FinalityRetentionReport, error)) {
	var report FinalityRetentionReport
	ran := false
	err := waitWhileRetentionBusy(ctx, time.Minute, func() (err error) {
		opts, ok := s.finalityRetentionOptions()
		if ran = ok && opts.Enabled; ran {
			report, err = s.RunFinalityRetention(ctx, opts)
		}
		return err
	})
	if !ran {
		return
	}
	if logf != nil {
		logf(report, err)
		return
	}
	log.Print(finalityRetentionLogLine(report))
}

// VerifyFinalityArchiveFile re-verifies a finality archive against its
// sidecar manifest (operator procedure).
func VerifyFinalityArchiveFile(archivePath string) (EvidenceArchiveManifest, error) {
	manifest, err := verifiedarchive.ReadManifest(archivePath)
	if err != nil {
		return EvidenceArchiveManifest{}, err
	}
	if manifest.Format != finalityArchiveFormat {
		return EvidenceArchiveManifest{}, fmt.Errorf("%w: manifest format %q", verifiedarchive.ErrInvalid, manifest.Format)
	}
	if _, _, err := verifyFinalityArchive(archivePath, manifest); err != nil {
		return EvidenceArchiveManifest{}, err
	}
	return manifest, nil
}
