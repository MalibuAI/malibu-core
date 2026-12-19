package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"
)

// quota_daily_usage is the running paid-quota use of each (account, UTC
// day): the sum of usage_events.total_tokens of the day, less the events
// whose reservation is SPEC-050 allowance-funded (SPEC-050-R007). It is the
// value dailyUsageTx used to compute with an aggregate over every event of
// the account's day, which ran inside ReserveQuota's write transaction and
// grew with the day's request count (#215).
//
// Triggers keep it equal to that aggregate after every write to either
// table: an inserted or deleted event counts unless an allowance
// reservation exists for it, and a reservation that becomes, stops being,
// or is inserted or deleted as allowance-funded moves its event's tokens
// off or back onto the day.
//
// Install and backfill. The existing events are added in the background,
// in short write transactions, so a large usage_events never holds the
// single writer for long (a second gateway may be serving from the same
// file during a blue/green swap). quota_daily_usage_backfill holds one row
// while that runs: max_rowid, the highest usage_events rowid when the
// triggers were installed, and cursor, the rowid up to which the existing
// events have been added. An event is covered when its rowid is at most
// cursor or above max_rowid. The triggers apply a change only to a covered
// event, and each backfill batch adds the then-current state of the next
// rowid range under the write lock, so every event is counted exactly once
// whichever comes first. While the row exists dailyUsageTx uses the
// aggregate; the last batch deletes the row.
//
// It is unversioned, like usage_daily_rollups: ensureQuotaDailyUsage
// compares the stored trigger text with the text below and reinstalls when
// a trigger is missing or differs. A normal start writes nothing. An older
// binary leaves the triggers in place and they keep the table current while
// it runs. A table-rebuild migration drops the triggers before it renames
// either table (dropQuotaDailyUsageTriggersTx), so Migrate reinstalls.
const quotaDailyUsageTableDDL = `CREATE TABLE IF NOT EXISTS quota_daily_usage (
	account_id TEXT NOT NULL,
	window_date TEXT NOT NULL,
	used_tokens INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (account_id, window_date)
) WITHOUT ROWID`

const quotaDailyUsageBackfillDDL = `CREATE TABLE IF NOT EXISTS quota_daily_usage_backfill (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	cursor INTEGER NOT NULL,
	max_rowid INTEGER NOT NULL
)`

type quotaDailyUsageTrigger struct{ name, ddl string }

var quotaDailyUsageTriggers = []quotaDailyUsageTrigger{
	{"quota_daily_usage_event_insert", `CREATE TRIGGER quota_daily_usage_event_insert AFTER INSERT ON usage_events
WHEN NOT EXISTS (
		SELECT 1 FROM quota_reservations qr
		 WHERE qr.account_id = NEW.account_id
		   AND qr.request_id = NEW.request_id
		   AND qr.funding_source = 'allowance')
	AND NOT EXISTS (
		SELECT 1 FROM quota_daily_usage_backfill b
		 WHERE NEW.rowid > b.cursor AND NEW.rowid <= b.max_rowid)
BEGIN
	INSERT INTO quota_daily_usage(account_id, window_date, used_tokens)
	VALUES (NEW.account_id, NEW.window_date, NEW.total_tokens)
	ON CONFLICT(account_id, window_date) DO UPDATE SET used_tokens = used_tokens + excluded.used_tokens;
END`},
	{"quota_daily_usage_event_delete", `CREATE TRIGGER quota_daily_usage_event_delete AFTER DELETE ON usage_events
WHEN NOT EXISTS (
		SELECT 1 FROM quota_reservations qr
		 WHERE qr.account_id = OLD.account_id
		   AND qr.request_id = OLD.request_id
		   AND qr.funding_source = 'allowance')
	AND NOT EXISTS (
		SELECT 1 FROM quota_daily_usage_backfill b
		 WHERE OLD.rowid > b.cursor AND OLD.rowid <= b.max_rowid)
BEGIN
	UPDATE quota_daily_usage SET used_tokens = used_tokens - OLD.total_tokens
	 WHERE account_id = OLD.account_id AND window_date = OLD.window_date;
	DELETE FROM quota_daily_usage
	 WHERE account_id = OLD.account_id AND window_date = OLD.window_date AND used_tokens = 0;
END`},
	{"quota_daily_usage_reservation_insert", `CREATE TRIGGER quota_daily_usage_reservation_insert AFTER INSERT ON quota_reservations
WHEN NEW.funding_source = 'allowance'
BEGIN
	INSERT INTO quota_daily_usage(account_id, window_date, used_tokens)
	SELECT ue.account_id, ue.window_date, -ue.total_tokens FROM usage_events ue
	 WHERE ue.account_id = NEW.account_id AND ue.request_id = NEW.request_id
	   AND NOT EXISTS (SELECT 1 FROM quota_daily_usage_backfill b WHERE ue.rowid > b.cursor AND ue.rowid <= b.max_rowid)
	ON CONFLICT(account_id, window_date) DO UPDATE SET used_tokens = used_tokens + excluded.used_tokens;
END`},
	{"quota_daily_usage_reservation_delete", `CREATE TRIGGER quota_daily_usage_reservation_delete AFTER DELETE ON quota_reservations
WHEN OLD.funding_source = 'allowance'
BEGIN
	INSERT INTO quota_daily_usage(account_id, window_date, used_tokens)
	SELECT ue.account_id, ue.window_date, ue.total_tokens FROM usage_events ue
	 WHERE ue.account_id = OLD.account_id AND ue.request_id = OLD.request_id
	   AND NOT EXISTS (SELECT 1 FROM quota_daily_usage_backfill b WHERE ue.rowid > b.cursor AND ue.rowid <= b.max_rowid)
	ON CONFLICT(account_id, window_date) DO UPDATE SET used_tokens = used_tokens + excluded.used_tokens;
END`},
	{"quota_daily_usage_reservation_update", `CREATE TRIGGER quota_daily_usage_reservation_update AFTER UPDATE OF account_id, request_id, funding_source ON quota_reservations
WHEN OLD.funding_source = 'allowance' OR NEW.funding_source = 'allowance'
BEGIN
	INSERT INTO quota_daily_usage(account_id, window_date, used_tokens)
	SELECT ue.account_id, ue.window_date, ue.total_tokens FROM usage_events ue
	 WHERE OLD.funding_source = 'allowance' AND ue.account_id = OLD.account_id AND ue.request_id = OLD.request_id
	   AND NOT EXISTS (SELECT 1 FROM quota_daily_usage_backfill b WHERE ue.rowid > b.cursor AND ue.rowid <= b.max_rowid)
	ON CONFLICT(account_id, window_date) DO UPDATE SET used_tokens = used_tokens + excluded.used_tokens;
	INSERT INTO quota_daily_usage(account_id, window_date, used_tokens)
	SELECT ue.account_id, ue.window_date, -ue.total_tokens FROM usage_events ue
	 WHERE NEW.funding_source = 'allowance' AND ue.account_id = NEW.account_id AND ue.request_id = NEW.request_id
	   AND NOT EXISTS (SELECT 1 FROM quota_daily_usage_backfill b WHERE ue.rowid > b.cursor AND ue.rowid <= b.max_rowid)
	ON CONFLICT(account_id, window_date) DO UPDATE SET used_tokens = used_tokens + excluded.used_tokens;
END`},
}

// quotaDailyUsageBackfillBatchSQL adds the events of one rowid range with
// the aggregate dailyUsageTx used to run per call. Args: low (exclusive),
// high (inclusive).
const quotaDailyUsageBackfillBatchSQL = `
	INSERT INTO quota_daily_usage(account_id, window_date, used_tokens)
	SELECT account_id, window_date, SUM(total_tokens)
	  FROM usage_events
	 WHERE rowid > ? AND rowid <= ?
	   AND NOT EXISTS (
		SELECT 1 FROM quota_reservations qr
		 WHERE qr.account_id = usage_events.account_id
		   AND qr.request_id = usage_events.request_id
		   AND qr.funding_source = 'allowance')
	 GROUP BY account_id, window_date
	ON CONFLICT(account_id, window_date) DO UPDATE SET used_tokens = used_tokens + excluded.used_tokens`

const (
	quotaDailyUsageBackfillBatchRows = 20000
	quotaDailyUsageBackfillPause     = 25 * time.Millisecond
)

// dropQuotaDailyUsageTriggersTx drops the running total's triggers inside a
// table-rebuild migration, right before it renames or drops usage_events or
// quota_reservations. The triggers on each table name the other, and SQLite
// refuses an ALTER TABLE ... RENAME while any trigger names a missing table,
// so a rebuild must not run with them in place. Only a rebuild drops them:
// a normal start leaves them untouched, so writes from a second gateway
// sharing the database (blue/green) are never missed.
//
// In the same transaction it marks the total as pending, so every reader
// (including another gateway still serving) sums usage_events until the
// next start reinstalls the triggers and recomputes the table. A backfill
// does not advance while the triggers are missing.
func dropQuotaDailyUsageTriggersTx(ctx context.Context, tx interface {
	execer
	queryer
}) error {
	for _, trigger := range quotaDailyUsageTriggers {
		if _, err := tx.ExecContext(ctx, `DROP TRIGGER IF EXISTS `+trigger.name); err != nil {
			return err
		}
	}
	var tables int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'quota_daily_usage_backfill'`).Scan(&tables); err != nil || tables == 0 {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO quota_daily_usage_backfill(id, cursor, max_rowid) VALUES(1, 0, 0)`)
	return err
}

// errQuotaDailyUsageTriggersMissing stops a backfill while a table rebuild
// has dropped the triggers; the next start reinstalls them.
var errQuotaDailyUsageTriggersMissing = errors.New("quota_daily_usage triggers missing; waiting for reinstall at next start")

// ensureQuotaDailyUsage runs last in Migrate. When both tables and every
// trigger are present with the expected text and no backfill is pending,
// nothing is written. Otherwise (first start, a table rebuild dropped them,
// the text differs, or a backfill was left unfinished) one short write
// transaction empties the table, records the backfill range and installs
// the triggers; runQuotaDailyUsageBackfill then adds the existing events.
// An unfinished backfill restarts from the beginning rather than resuming:
// its cursor is a rowid, and a VACUUM while the gateway was stopped may
// have renumbered them.
func (s *Store) ensureQuotaDailyUsage(ctx context.Context) error {
	if current, err := s.quotaDailyUsageComplete(ctx, s.db); err != nil || current {
		return err
	}
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Re-check under the write lock: another opener may have finished it.
	if current, err := s.quotaDailyUsageComplete(ctx, tx); err != nil || current {
		return err
	}
	for _, ddl := range []string{quotaDailyUsageTableDDL, quotaDailyUsageBackfillDDL} {
		if _, err := tx.ExecContext(ctx, ddl); err != nil {
			return err
		}
	}
	if err := dropQuotaDailyUsageTriggersTx(ctx, tx); err != nil {
		return err
	}
	for _, stmt := range []string{
		`DELETE FROM quota_daily_usage`,
		`DELETE FROM quota_daily_usage_backfill`,
		`INSERT INTO quota_daily_usage_backfill(id, cursor, max_rowid)
		 SELECT 1, 0, COALESCE(MAX(rowid), 0) FROM usage_events`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	for _, trigger := range quotaDailyUsageTriggers {
		if _, err := tx.ExecContext(ctx, trigger.ddl); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	slog.Info("quota_daily_usage installed; recomputing in the background")
	return nil
}

// backfillQuotaDailyUsageBatch adds the next rowid range and advances the
// cursor, deleting the backfill row with the last range. It reports
// whether the backfill is finished.
func (s *Store) backfillQuotaDailyUsageBatch(ctx context.Context, batchRows int64) (bool, error) {
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var cursor, maxRowID int64
	err = tx.QueryRowContext(ctx, `SELECT cursor, max_rowid FROM quota_daily_usage_backfill WHERE id = 1`).Scan(&cursor, &maxRowID)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	var triggers int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger' AND name LIKE 'quota\_daily\_usage\_%' ESCAPE '\'`).Scan(&triggers); err != nil {
		return false, err
	}
	if triggers != len(quotaDailyUsageTriggers) {
		return false, errQuotaDailyUsageTriggersMissing
	}
	high := min(cursor+batchRows, maxRowID)
	if high > cursor {
		if _, err := tx.ExecContext(ctx, quotaDailyUsageBackfillBatchSQL, cursor, high); err != nil {
			return false, err
		}
	}
	done := high >= maxRowID
	if done {
		_, err = tx.ExecContext(ctx, `DELETE FROM quota_daily_usage_backfill`)
	} else {
		_, err = tx.ExecContext(ctx, `UPDATE quota_daily_usage_backfill SET cursor = ? WHERE id = 1`, high)
	}
	if err != nil {
		return false, err
	}
	return done, tx.Commit()
}

// runQuotaDailyUsageBackfill adds every remaining range, pausing between
// write transactions so other writers run between them.
func (s *Store) runQuotaDailyUsageBackfill(ctx context.Context, batchRows int64, pause time.Duration) error {
	for {
		done, err := s.backfillQuotaDailyUsageBatch(ctx, batchRows)
		if err != nil || done {
			return err
		}
		if pause > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(pause):
			}
		}
	}
}

// startQuotaDailyUsageBackfill runs the backfill in the background until
// it finishes or Close; until then dailyUsageTx uses the aggregate. A failed
// batch is retried after a pause, and a restart resumes from the cursor.
func (s *Store) startQuotaDailyUsageBackfill() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	s.backfillCancel, s.backfillDone = cancel, done
	go func() {
		defer close(done)
		var pending int
		_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM quota_daily_usage_backfill`).Scan(&pending)
		for {
			err := s.runQuotaDailyUsageBackfill(ctx, quotaDailyUsageBackfillBatchRows, quotaDailyUsageBackfillPause)
			if ctx.Err() != nil {
				return
			}
			if err == nil {
				if pending > 0 {
					slog.Info("quota_daily_usage recompute finished")
				}
				return
			}
			slog.Warn("quota_daily_usage backfill batch failed; retrying", "error", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
		}
	}()
}

func (s *Store) stopQuotaDailyUsageBackfill() {
	if s.backfillCancel != nil {
		s.backfillCancel()
		<-s.backfillDone
	}
}

// quotaDailyUsageComplete reports whether the triggers are current and no
// backfill is pending.
func (s *Store) quotaDailyUsageComplete(ctx context.Context, q queryer) (bool, error) {
	current, err := s.quotaDailyUsageTriggersCurrent(ctx, q)
	if err != nil || !current {
		return false, err
	}
	var pending int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM quota_daily_usage_backfill`).Scan(&pending); err != nil {
		return false, err
	}
	return pending == 0, nil
}

func (s *Store) quotaDailyUsageTriggersCurrent(ctx context.Context, q queryer) (bool, error) {
	var tables int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN ('quota_daily_usage', 'quota_daily_usage_backfill')`).Scan(&tables); err != nil || tables != 2 {
		return false, err
	}
	for _, trigger := range quotaDailyUsageTriggers {
		var stored string
		err := q.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type = 'trigger' AND name = ?`, trigger.name).Scan(&stored)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if normalizeTriggerSQL(stored) != normalizeTriggerSQL(trigger.ddl) {
			return false, nil
		}
	}
	return true, nil
}
