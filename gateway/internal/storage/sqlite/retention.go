package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Table retention for usage_events and concurrency_reservations (decision
// log Entry 77A, SPEC-006 §14.3a).
//
// Both tables keep a BEFORE DELETE trigger. The trigger now lets a
// delete through only for a row past a fixed floor (35 days for
// usage_events; 8 days, and never an active row, for
// concurrency_reservations); every other delete still aborts. The pruner
// below deletes in short write transactions with a pause between them, off
// the request path, and is off unless the operator turns it on per table.
// A table in dry-run mode is walked the same way but only counted.

const (
	// usageEventsRetentionFloor and concurrencyReservationsRetentionFloor
	// MUST match the '-35 days' / '-8 days' literals in
	// usageEventsNoDeleteTriggerDDL and
	// concurrencyReservationsNoDeleteTriggerDDL.
	usageEventsRetentionFloor             = 35 * 24 * time.Hour
	concurrencyReservationsRetentionFloor = 8 * 24 * time.Hour
	// retentionCutoffSlack keeps the pruner's cutoff strictly below the
	// trigger's, which SQLite computes a moment later at millisecond
	// precision, so a pruner batch never trips the trigger.
	retentionCutoffSlack = time.Minute
	// retentionCutoffLayout matches strftime('%Y-%m-%dT%H:%M:%fZ'), the
	// format the triggers compare created_at against.
	retentionCutoffLayout = "2006-01-02T15:04:05.000Z"

	retentionMaxBatchSize = 1000
)

// ErrRequestIDAlreadySettled is AcquireConcurrency's refusal of a request
// id that already has a usage_events row for the account. Callers treat it
// like any other acquire error (refund the hold, fail the request).
var ErrRequestIDAlreadySettled = errors.New("request id already settled for this account")

// Retention modes, per table.
const (
	RetentionModeOff    = "off"
	RetentionModeDryRun = "dry_run"
	RetentionModeDelete = "delete"
)

const (
	RetentionTableUsageEvents             = "usage_events"
	RetentionTableConcurrencyReservations = "concurrency_reservations"
)

// ValidRetentionMode reports whether mode is a known retention mode.
func ValidRetentionMode(mode string) bool {
	switch mode {
	case RetentionModeOff, RetentionModeDryRun, RetentionModeDelete:
		return true
	}
	return false
}

// UsageEventsRetention and ConcurrencyReservationsRetention are the fixed
// retention floors, exported for config validation and documentation.
func UsageEventsRetention() time.Duration { return usageEventsRetentionFloor }

func ConcurrencyReservationsRetention() time.Duration {
	return concurrencyReservationsRetentionFloor
}

// usageDailyRollupsDDL holds the per-account, per-day totals the usage
// pruner folds each deleted usage_events row into, in the same transaction
// as the delete, so per-day usage history survives the prune (decision log
// Entry 77A). Demo identities are folded into one "demo" account. Nothing
// reads it yet; operators query it directly.
const usageDailyRollupsDDL = `
CREATE TABLE IF NOT EXISTS usage_daily_rollups (
	account_id TEXT NOT NULL,
	window_date TEXT NOT NULL,
	token_source TEXT NOT NULL,
	outcome TEXT NOT NULL,
	request_count INTEGER NOT NULL DEFAULT 0 CHECK (request_count >= 0),
	prompt_tokens INTEGER NOT NULL DEFAULT 0 CHECK (prompt_tokens >= 0),
	completion_tokens INTEGER NOT NULL DEFAULT 0 CHECK (completion_tokens >= 0),
	total_tokens INTEGER NOT NULL DEFAULT 0 CHECK (total_tokens >= 0),
	updated_at TEXT NOT NULL,
	PRIMARY KEY (account_id, window_date, token_source, outcome)
);
`

// ensureRetentionDeleteTriggers replaces the two always-abort delete
// triggers with the floor-guarded ones (same names) and creates
// usage_daily_rollups. It is unversioned (decision log Entry 77A): it
// compares each trigger's stored text with the guarded one, ignoring case
// and whitespace, and rewrites only a trigger that differs, dropping and
// recreating it in one transaction. CREATE TRIGGER IF NOT EXISTS cannot
// change an existing trigger, hence the drop.
func (s *Store) ensureRetentionDeleteTriggers(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, usageDailyRollupsDDL); err != nil {
		return err
	}
	for _, trigger := range []struct{ name, ddl string }{
		{"usage_events_no_delete", usageEventsNoDeleteTriggerDDL},
		{"concurrency_reservations_no_delete", concurrencyReservationsNoDeleteTriggerDDL},
	} {
		var stored string
		err := s.db.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'trigger' AND name = ?`, trigger.name).Scan(&stored)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && normalizeTriggerSQL(stored) == normalizeTriggerSQL(trigger.ddl) {
			continue
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DROP TRIGGER IF EXISTS `+trigger.name); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("retention trigger %s: %w", trigger.name, err)
		}
		if _, err := tx.ExecContext(ctx, trigger.ddl); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("retention trigger %s: %w", trigger.name, err)
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// normalizeTriggerSQL makes trigger text comparable across how SQLite
// stores it (it drops IF NOT EXISTS and the trailing semicolon) and
// whitespace or case differences.
func normalizeTriggerSQL(text string) string {
	text = strings.ToLower(strings.Join(strings.Fields(text), " "))
	text = strings.Replace(text, "create trigger if not exists ", "create trigger ", 1)
	return strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(text), ";"))
}

// RetentionOptions configures one retention pass.
type RetentionOptions struct {
	UsageEventsMode             string
	ConcurrencyReservationsMode string
	// BatchSize is the rows per write transaction (default 250, max 1000).
	BatchSize int
	// BatchPause separates write transactions so admissions waiting on the
	// single write connection run between them.
	BatchPause time.Duration
	// MaxRowsPerPass caps the work of one pass per table, so a backlog
	// drains over several passes instead of one long one: usage_events
	// stops after this many rows deleted (or counted); concurrency_reservations
	// stops after this many rows scanned.
	MaxRowsPerPass int64
}

func (o RetentionOptions) normalized() RetentionOptions {
	if o.BatchSize <= 0 {
		o.BatchSize = 250
	}
	if o.BatchSize > retentionMaxBatchSize {
		o.BatchSize = retentionMaxBatchSize
	}
	if o.BatchPause < 0 {
		o.BatchPause = 0
	}
	if o.MaxRowsPerPass <= 0 {
		o.MaxRowsPerPass = 100_000
	}
	if o.UsageEventsMode == "" {
		o.UsageEventsMode = RetentionModeOff
	}
	if o.ConcurrencyReservationsMode == "" {
		o.ConcurrencyReservationsMode = RetentionModeOff
	}
	return o
}

// RetentionTableResult is the outcome of one table's pass.
type RetentionTableResult struct {
	Table   string
	Mode    string
	Deleted int64
	// Eligible is the rows a dry-run pass found past the floor (capped by
	// MaxRowsPerPass); zero in delete mode.
	Eligible int64
	Err      error
}

// RetentionPass runs one pass over both tables at wall time now, then
// refreshes the retention metrics. Each table runs only in its own mode;
// an error in one table does not stop the other.
func (s *Store) RetentionPass(ctx context.Context, opts RetentionOptions, now time.Time) []RetentionTableResult {
	opts = opts.normalized()
	s.retentionPassMu.Lock()
	defer s.retentionPassMu.Unlock()
	results := []RetentionTableResult{
		s.retentionConcurrencyReservations(ctx, opts, now),
		s.retentionUsageEvents(ctx, opts, now),
	}
	if results[0].Deleted+results[1].Deleted > 0 {
		// Copy the pass's WAL frames back while the writer is idle; PASSIVE
		// never waits on readers or writers. A failure leaves it to the
		// auto-checkpoint.
		checkpointCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), demandPruneTruncatedCheckpointTimeout)
		_ = s.checkpointDemandPruneWALPassive(checkpointCtx)
		cancel()
	}
	s.retention.record(results, now)
	s.refreshRetentionStorageStats(ctx)
	return results
}

func retentionCutoff(now time.Time, floor time.Duration) string {
	return now.UTC().Add(-floor - retentionCutoffSlack).Format(retentionCutoffLayout)
}

// --- concurrency_reservations -------------------------------------------

// The table has no created_at index, so the pass walks rowid windows from
// the start; rows are inserted in time order, so the walk stops at the
// first window whose oldest row is inside the floor.

// Args: rowid cursor, window size. Returns rows in window, last rowid,
// oldest created_at in the window.
const concurrencyRetentionWindowSQL = `
		SELECT COUNT(*), COALESCE(MAX(rowid), 0), COALESCE(MIN(created_at), '')
		FROM (
			SELECT rowid, created_at FROM concurrency_reservations
			WHERE rowid > ?
			ORDER BY rowid
			LIMIT ?
		)`

// concurrencyRetentionEligibleWhere selects finished rows past the cutoff
// that no active quota hold of the same request still references. Args:
// window first rowid (exclusive), window last rowid, cutoff.
const concurrencyRetentionEligibleWhere = `
		rowid > ? AND rowid <= ?
		AND status IN ('released', 'expired')
		AND created_at < ?
		AND created_at GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9]*Z'
		AND NOT EXISTS (
			SELECT 1 FROM quota_reservations q
			WHERE q.account_id = concurrency_reservations.account_id
				AND q.request_id = concurrency_reservations.request_id
				AND q.status = 'active'
		)`

const deleteConcurrencyRetentionWindowSQL = `DELETE FROM concurrency_reservations WHERE` + concurrencyRetentionEligibleWhere

const countConcurrencyRetentionWindowSQL = `SELECT COUNT(*) FROM concurrency_reservations WHERE` + concurrencyRetentionEligibleWhere

func (s *Store) retentionConcurrencyReservations(ctx context.Context, opts RetentionOptions, now time.Time) RetentionTableResult {
	result := RetentionTableResult{Table: RetentionTableConcurrencyReservations, Mode: opts.ConcurrencyReservationsMode}
	if result.Mode == RetentionModeOff {
		return result
	}
	dryRun := result.Mode == RetentionModeDryRun
	cutoff := retentionCutoff(now, concurrencyReservationsRetentionFloor)
	limit := int64(opts.BatchSize)
	// A pass that hits the cap resumes where it stopped, so old rows that
	// must be kept at the front cannot use up every pass's budget; a walk
	// that reaches young rows starts from the front again next time.
	cursor := s.retentionConcurrencyCursor[boolIndex(dryRun)]
	var scanned int64
	defer func() { s.retentionConcurrencyCursor[boolIndex(dryRun)] = cursor }()
	for scanned < opts.MaxRowsPerPass {
		window := limit
		if remaining := opts.MaxRowsPerPass - scanned; remaining < window {
			window = remaining
		}
		n, last, done, err := s.concurrencyRetentionWindow(ctx, cursor, cutoff, window, dryRun)
		if dryRun {
			result.Eligible += n
		} else {
			result.Deleted += n
		}
		if err != nil {
			result.Err = err
			return result
		}
		if done {
			cursor = 0
			return result
		}
		scanned += window
		cursor = last
		if err := sleepCtx(ctx, opts.BatchPause); err != nil {
			result.Err = err
			return result
		}
	}
	return result
}

func (s *Store) concurrencyRetentionWindow(ctx context.Context, cursor int64, cutoff string, limit int64, dryRun bool) (n, last int64, done bool, err error) {
	if dryRun {
		var count int64
		var oldest string
		if err := s.db.QueryRowContext(ctx, concurrencyRetentionWindowSQL, cursor, limit).Scan(&count, &last, &oldest); err != nil {
			return 0, cursor, true, err
		}
		if count == 0 {
			return 0, cursor, true, nil
		}
		if err := s.db.QueryRowContext(ctx, countConcurrencyRetentionWindowSQL, cursor, last, cutoff).Scan(&n); err != nil {
			return 0, cursor, true, err
		}
		return n, last, count < limit || oldest >= cutoff, nil
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return 0, cursor, true, err
	}
	defer tx.Rollback()
	var count int64
	var oldest string
	if err := tx.QueryRowContext(ctx, concurrencyRetentionWindowSQL, cursor, limit).Scan(&count, &last, &oldest); err != nil {
		return 0, cursor, true, err
	}
	if count == 0 {
		return 0, cursor, true, nil
	}
	res, err := tx.ExecContext(ctx, deleteConcurrencyRetentionWindowSQL, cursor, last, cutoff)
	if err != nil {
		return 0, cursor, true, err
	}
	if n, err = res.RowsAffected(); err != nil {
		return 0, cursor, true, err
	}
	if err := tx.Commit(); err != nil {
		return 0, cursor, true, err
	}
	return n, last, count < limit || oldest >= cutoff, nil
}

// --- usage_events -------------------------------------------------------

// usage_events has idx_usage_created_at, so each batch takes the oldest
// rows past the cutoff straight from the index; a deleted batch is gone,
// so the next batch starts at the front again. A row inserted late with an
// old created_at is still found.

// Args: cutoff, limit.
const selectUsageRetentionBatchSQL = `
		SELECT rowid, account_id, window_date, token_source, outcome,
			prompt_tokens, completion_tokens, total_tokens
		FROM usage_events
		WHERE created_at < ?
			AND created_at GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9]*Z'
		ORDER BY created_at
		LIMIT ?`

// Args: cutoff, created_at the previous dry-run batch ended at, limit.
const countUsageRetentionBatchSQL = `
		SELECT COUNT(*), COALESCE(MAX(created_at), '')
		FROM (
			SELECT created_at FROM usage_events
			WHERE created_at < ?
				AND created_at > ?
				AND created_at GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9]*Z'
			ORDER BY created_at
			LIMIT ?
		)`

const upsertUsageDailyRollupSQL = `
		INSERT INTO usage_daily_rollups(account_id, window_date, token_source, outcome,
			request_count, prompt_tokens, completion_tokens, total_tokens, updated_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(account_id, window_date, token_source, outcome) DO UPDATE SET
			request_count = request_count + excluded.request_count,
			prompt_tokens = prompt_tokens + excluded.prompt_tokens,
			completion_tokens = completion_tokens + excluded.completion_tokens,
			total_tokens = total_tokens + excluded.total_tokens,
			updated_at = excluded.updated_at`

type usageRollupKey struct {
	accountID, windowDate, tokenSource, outcome string
}

type usageRollupTotals struct {
	requests, prompt, completion, total int64
}

func (s *Store) retentionUsageEvents(ctx context.Context, opts RetentionOptions, now time.Time) RetentionTableResult {
	result := RetentionTableResult{Table: RetentionTableUsageEvents, Mode: opts.UsageEventsMode}
	if result.Mode == RetentionModeOff {
		return result
	}
	cutoff := retentionCutoff(now, usageEventsRetentionFloor)
	limit := int64(opts.BatchSize)
	if result.Mode == RetentionModeDryRun {
		// Walk the index by created_at in batches. Rows sharing the
		// created_at a batch ends on are skipped by the next batch, so the
		// count can be slightly low, which a dry run tolerates.
		after := ""
		for result.Eligible < opts.MaxRowsPerPass {
			batch := min(limit, opts.MaxRowsPerPass-result.Eligible)
			var n int64
			var lastCreated string
			if err := s.db.QueryRowContext(ctx, countUsageRetentionBatchSQL, cutoff, after, batch).Scan(&n, &lastCreated); err != nil {
				result.Err = err
				return result
			}
			result.Eligible += n
			if n < batch {
				return result
			}
			after = lastCreated
			if err := sleepCtx(ctx, opts.BatchPause); err != nil {
				result.Err = err
				return result
			}
		}
		return result
	}
	for result.Deleted < opts.MaxRowsPerPass {
		batch := min(limit, opts.MaxRowsPerPass-result.Deleted)
		n, err := s.deleteUsageRetentionBatch(ctx, cutoff, batch, now)
		result.Deleted += n
		if err != nil {
			result.Err = err
			return result
		}
		if n < batch {
			return result
		}
		if err := sleepCtx(ctx, opts.BatchPause); err != nil {
			result.Err = err
			return result
		}
	}
	return result
}

// deleteUsageRetentionBatch folds up to limit of the oldest rows past the
// cutoff into usage_daily_rollups and deletes them, in one write
// transaction: the rollup and the delete commit together or not at all.
func (s *Store) deleteUsageRetentionBatch(ctx context.Context, cutoff string, limit int64, now time.Time) (int64, error) {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, selectUsageRetentionBatchSQL, cutoff, limit)
	if err != nil {
		return 0, err
	}
	var rowids []any
	totals := map[usageRollupKey]*usageRollupTotals{}
	var order []usageRollupKey
	for rows.Next() {
		var rowid, prompt, completion, total int64
		var key usageRollupKey
		if err := rows.Scan(&rowid, &key.accountID, &key.windowDate, &key.tokenSource, &key.outcome, &prompt, &completion, &total); err != nil {
			rows.Close()
			return 0, err
		}
		rowids = append(rowids, rowid)
		key.accountID = rollupAccountID(key.accountID)
		t, ok := totals[key]
		if !ok {
			t = &usageRollupTotals{}
			totals[key] = t
			order = append(order, key)
		}
		t.requests++
		t.prompt += prompt
		t.completion += completion
		t.total += total
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, err
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if len(rowids) == 0 {
		return 0, nil
	}
	updatedAt := encodeTime(now.UTC())
	for _, key := range order {
		t := totals[key]
		if _, err := tx.ExecContext(ctx, upsertUsageDailyRollupSQL,
			key.accountID, key.windowDate, key.tokenSource, key.outcome,
			t.requests, t.prompt, t.completion, t.total, updatedAt); err != nil {
			return 0, fmt.Errorf("usage rollup: %w", err)
		}
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM usage_events WHERE rowid IN (`+placeholders(len(rowids))+`)`, rowids...)
	if err != nil {
		return 0, err
	}
	deleted, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if deleted != int64(len(rowids)) {
		// The rollup above counted rows the delete did not remove; roll
		// both back rather than commit totals that disagree.
		return 0, fmt.Errorf("usage retention: deleted %d of %d selected rows", deleted, len(rowids))
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return deleted, nil
}

// rollupAccountID folds every demo identity ("demo:" + client IP) into
// one "demo" account, so the long-kept rollups hold no client address.
func rollupAccountID(accountID string) string {
	if strings.HasPrefix(accountID, "demo:") {
		return "demo"
	}
	return accountID
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?, ", n-1) + "?"
}

func sleepCtx(ctx context.Context, d time.Duration) error {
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

// --- metrics ------------------------------------------------------------

type retentionTableStats struct {
	mode               string
	deletedTotal       int64
	eligibleLast       int64
	errorsTotal        int64
	lastPassUnix       int64
	oldestRetainedUnix int64
}

type retentionMetrics struct {
	mu            sync.Mutex
	tables        map[string]*retentionTableStats
	pageSize      int64
	pageCount     int64
	freelistPages int64
	autoVacuum    int64
	storageKnown  bool
}

func (m *retentionMetrics) table(name string) *retentionTableStats {
	if m.tables == nil {
		m.tables = map[string]*retentionTableStats{}
	}
	t, ok := m.tables[name]
	if !ok {
		t = &retentionTableStats{mode: RetentionModeOff}
		m.tables[name] = t
	}
	return t
}

func (m *retentionMetrics) record(results []RetentionTableResult, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range results {
		t := m.table(r.Table)
		t.mode = r.Mode
		t.deletedTotal += r.Deleted
		if r.Mode == RetentionModeDryRun {
			t.eligibleLast = r.Eligible
		} else {
			t.eligibleLast = 0
		}
		if r.Err != nil && !errors.Is(r.Err, context.Canceled) {
			t.errorsTotal++
		}
		if r.Mode != RetentionModeOff {
			t.lastPassUnix = now.Unix()
		}
	}
}

// refreshRetentionStorageStats reads the oldest retained created_at of
// each table and the file's page counts. Failures leave the last values.
func (s *Store) refreshRetentionStorageStats(ctx context.Context) {
	oldest := map[string]string{}
	var usageOldest, concurrencyOldest string
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MIN(created_at), '') FROM usage_events WHERE created_at GLOB '[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]T[0-9][0-9]:[0-9][0-9]:[0-9][0-9]*Z'`).Scan(&usageOldest); err == nil {
		oldest[RetentionTableUsageEvents] = usageOldest
	}
	// No created_at index: the first row by rowid is the oldest inserted.
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT created_at FROM concurrency_reservations ORDER BY rowid LIMIT 1), '')`).Scan(&concurrencyOldest); err == nil {
		oldest[RetentionTableConcurrencyReservations] = concurrencyOldest
	}
	var pageSize, pageCount, freelist, autoVacuum int64
	storageOK := s.db.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize) == nil &&
		s.db.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&pageCount) == nil &&
		s.db.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&freelist) == nil &&
		s.db.QueryRowContext(ctx, `PRAGMA auto_vacuum`).Scan(&autoVacuum) == nil

	s.retention.mu.Lock()
	defer s.retention.mu.Unlock()
	for table, value := range oldest {
		t := s.retention.table(table)
		if value == "" {
			t.oldestRetainedUnix = 0
			continue
		}
		if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
			t.oldestRetainedUnix = parsed.Unix()
		}
	}
	if storageOK {
		s.retention.pageSize, s.retention.pageCount = pageSize, pageCount
		s.retention.freelistPages, s.retention.autoVacuum = freelist, autoVacuum
		s.retention.storageKnown = true
	}
}

// SetRetentionModes records the configured modes for the metrics before
// the first pass runs.
func (s *Store) SetRetentionModes(opts RetentionOptions) {
	opts = opts.normalized()
	s.retention.mu.Lock()
	defer s.retention.mu.Unlock()
	s.retention.table(RetentionTableConcurrencyReservations).mode = opts.ConcurrencyReservationsMode
	s.retention.table(RetentionTableUsageEvents).mode = opts.UsageEventsMode
}

// RetentionMetricsPrometheus renders the retention and file-size metrics
// from the last pass. It runs no query.
func (s *Store) RetentionMetricsPrometheus() string {
	m := &s.retention
	m.mu.Lock()
	defer m.mu.Unlock()
	var b strings.Builder
	tables := []string{RetentionTableConcurrencyReservations, RetentionTableUsageEvents}
	b.WriteString("# HELP gateway_retention_mode Retention mode per table (1 on the active mode).\n# TYPE gateway_retention_mode gauge\n")
	for _, name := range tables {
		t := m.table(name)
		for _, mode := range []string{RetentionModeOff, RetentionModeDryRun, RetentionModeDelete} {
			v := 0
			if t.mode == mode {
				v = 1
			}
			fmt.Fprintf(&b, "gateway_retention_mode{table=%q,mode=%q} %d\n", name, mode, v)
		}
	}
	write := func(metric, help, typ string, value func(*retentionTableStats) int64) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n", metric, help, metric, typ)
		for _, name := range tables {
			fmt.Fprintf(&b, "%s{table=%q} %d\n", metric, name, value(m.table(name)))
		}
	}
	write("gateway_retention_rows_deleted_total", "Rows the retention pruner deleted.", "counter", func(t *retentionTableStats) int64 { return t.deletedTotal })
	write("gateway_retention_dry_run_eligible_rows", "Rows the last dry-run pass found past the retention floor (capped per pass).", "gauge", func(t *retentionTableStats) int64 { return t.eligibleLast })
	write("gateway_retention_errors_total", "Retention passes that ended in an error.", "counter", func(t *retentionTableStats) int64 { return t.errorsTotal })
	write("gateway_retention_last_pass_timestamp_seconds", "Unix time of the last retention pass (0 if none ran).", "gauge", func(t *retentionTableStats) int64 { return t.lastPassUnix })
	write("gateway_retention_oldest_retained_created_at_seconds", "Unix time of the oldest retained row's created_at (0 if empty or unknown).", "gauge", func(t *retentionTableStats) int64 { return t.oldestRetainedUnix })
	if m.storageKnown {
		fmt.Fprintf(&b, "# HELP gateway_sqlite_db_size_bytes Database file size as page_count * page_size.\n# TYPE gateway_sqlite_db_size_bytes gauge\ngateway_sqlite_db_size_bytes %d\n", m.pageCount*m.pageSize)
		fmt.Fprintf(&b, "# HELP gateway_sqlite_freelist_pages Free pages in the database file, reused before it grows.\n# TYPE gateway_sqlite_freelist_pages gauge\ngateway_sqlite_freelist_pages %d\n", m.freelistPages)
		fmt.Fprintf(&b, "# HELP gateway_sqlite_auto_vacuum PRAGMA auto_vacuum (0 none, 1 full, 2 incremental).\n# TYPE gateway_sqlite_auto_vacuum gauge\ngateway_sqlite_auto_vacuum %d\n", m.autoVacuum)
	}
	return b.String()
}

func boolIndex(b bool) int {
	if b {
		return 1
	}
	return 0
}
