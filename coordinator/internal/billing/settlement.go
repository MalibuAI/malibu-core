package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/sqliteutil"
)

const settlementCatchUpMaxWindowsPerPass = 4

var ErrSettlementCatchUpIncomplete = errors.New("settlement catch-up has more unmarked windows")

// #355 P1.5 follow-up: the settlement quarantine watermark.
//
// The two quarantine sweeps used to re-check every unsettled, unquarantined
// credit before the window end on every run, walking the whole unsettled
// history. They now check only credits above a persisted checked-through id
// (ledger_request_credits.id is AUTOINCREMENT, and the run holds the write
// lock, so a credit committed later always has a larger id).
//
// The watermark moves to just below the first credit above it that this run
// could not check (ts_utc at or after the window end, but one a later window
// can still reach), or to the largest id when there is none. It never moves
// back. A run for an older window therefore leaves later credits above it.
//
// A credit's columns can change after it was checked (a verified receipt
// rewrites its credits and its operator row; a payout void unsettles it).
// Triggers (ensureSettlementQuarantineTables) queue every unsettled,
// unquarantined credit at or below the watermark whose credits, settled
// state, settlement link or operator rows change, in
// ledger_settlement_quarantine_recheck, whatever wrote them. Each run applies
// both checks to the queued credits and empties the queue, so the cost of a
// run follows the credits written since the last one, not the ledger.
const (
	settlementQuarantineWatermarkReadSQL = `SELECT COALESCE((SELECT checked_through_credit_id FROM ledger_settlement_quarantine_watermark WHERE id = 1), 0)`

	// The unary + keeps SQLite on the rowid range instead of
	// idx_lrc_quarantine, which walks every unquarantined credit before the
	// window end.
	settlementQuarantineConflictingSQL = `
UPDATE ledger_request_credits
   SET quarantined = 1,
       quarantine_reason = COALESCE(quarantine_reason, 'conflicting_settlement_id'),
       updated_at_utc = ?
 WHERE id > ?
   AND +ts_utc < ?
   AND settled = 0
   AND settlement_id IS NOT NULL
   AND +quarantined = 0`

	settlementQuarantineSplitSQL = `
UPDATE ledger_request_credits
   SET quarantined = 1,
       quarantine_reason = COALESCE(quarantine_reason, 'operator_split_mismatch'),
       updated_at_utc = ?
 WHERE id > ?
   AND +ts_utc < ?
   AND settled = 0
   AND settlement_id IS NULL
   AND +quarantined = 0
   AND ` + settlementSplitMismatchSQL

	settlementSplitMismatchSQL = `(
       (
           SELECT COUNT(*)
             FROM ledger_operator_credits
            WHERE request_credit_id = ledger_request_credits.id
       ) != 1
       OR (
           SELECT COALESCE(SUM(operator_credits), 0)
             FROM ledger_operator_credits
            WHERE request_credit_id = ledger_request_credits.id
       ) + provider_credits != gross_credits
   )`

	// The first credit above the watermark that the run did not check and a
	// later window can still reach: ts_utc at or after this window's end
	// and before the latest window end a run can be given.
	settlementQuarantineBlockerSQL = `SELECT MIN(id) FROM ledger_request_credits WHERE id > ? AND +ts_utc >= ? AND +ts_utc < ?`

	settlementQuarantineMaxCreditSQL = `SELECT COALESCE(MAX(id), 0) FROM ledger_request_credits`

	settlementQuarantineWatermarkWriteSQL = `
INSERT INTO ledger_settlement_quarantine_watermark (id, checked_through_credit_id, updated_at_utc)
VALUES (1, ?, ?)
ON CONFLICT(id) DO UPDATE SET
    checked_through_credit_id = MAX(checked_through_credit_id, excluded.checked_through_credit_id),
    updated_at_utc = excluded.updated_at_utc`

	// The recheck queue: both checks over the credits queued since the last
	// run, keyed by id (the queue is bounded by the credits written since).
	settlementQuarantineRecheckConflictingSQL = `
UPDATE ledger_request_credits
   SET quarantined = 1,
       quarantine_reason = COALESCE(quarantine_reason, 'conflicting_settlement_id'),
       updated_at_utc = ?
 WHERE id IN (SELECT request_credit_id FROM ledger_settlement_quarantine_recheck)
   AND settled = 0
   AND settlement_id IS NOT NULL
   AND +quarantined = 0`

	settlementQuarantineRecheckSplitSQL = `
UPDATE ledger_request_credits
   SET quarantined = 1,
       quarantine_reason = COALESCE(quarantine_reason, 'operator_split_mismatch'),
       updated_at_utc = ?
 WHERE id IN (SELECT request_credit_id FROM ledger_settlement_quarantine_recheck)
   AND settled = 0
   AND settlement_id IS NULL
   AND +quarantined = 0
   AND ` + settlementSplitMismatchSQL

	settlementQuarantineRecheckClearSQL = `DELETE FROM ledger_settlement_quarantine_recheck`

	settlementQuarantineBlockerTSSQL = `SELECT ts_utc FROM ledger_request_credits WHERE id = ?`
)

// settlementQuarantineRecheckWhen is the trigger condition: the credit is at
// or below the watermark (a credit above it is swept anyway) and can still
// settle.
const settlementQuarantineRecheckBelowWatermark = `(SELECT checked_through_credit_id FROM ledger_settlement_quarantine_watermark WHERE id = 1)`

// settlementQuarantineSchemaSQL is the watermark, its recheck queue and the
// triggers that fill the queue. All additive: an older binary never reads
// the tables, and its writes only queue credits that the next run of this
// binary rechecks. Each trigger first compares the credit id with the
// watermark, so a hot-path insert (a new credit, above it) costs one
// primary-key read of the single watermark row.
const settlementQuarantineSchemaSQL = `
CREATE TABLE IF NOT EXISTS ledger_settlement_quarantine_watermark (
    id INTEGER PRIMARY KEY CHECK(id = 1),
    checked_through_credit_id INTEGER NOT NULL CHECK(checked_through_credit_id >= 0),
    updated_at_utc TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS ledger_settlement_quarantine_recheck (
    request_credit_id INTEGER PRIMARY KEY
);
CREATE TRIGGER IF NOT EXISTS trg_lrc_settlement_quarantine_recheck
AFTER UPDATE OF gross_credits, provider_credits, settled, settlement_id, quarantined ON ledger_request_credits
WHEN NEW.id <= ` + settlementQuarantineRecheckBelowWatermark + `
 AND NEW.settled = 0 AND NEW.quarantined = 0
BEGIN
    INSERT OR IGNORE INTO ledger_settlement_quarantine_recheck (request_credit_id) VALUES (NEW.id);
END;
CREATE TRIGGER IF NOT EXISTS trg_loc_settlement_quarantine_recheck_insert
AFTER INSERT ON ledger_operator_credits
WHEN NEW.request_credit_id <= ` + settlementQuarantineRecheckBelowWatermark + `
 AND EXISTS (SELECT 1 FROM ledger_request_credits c WHERE c.id = NEW.request_credit_id AND c.settled = 0 AND c.quarantined = 0)
BEGIN
    INSERT OR IGNORE INTO ledger_settlement_quarantine_recheck (request_credit_id) VALUES (NEW.request_credit_id);
END;
CREATE TRIGGER IF NOT EXISTS trg_loc_settlement_quarantine_recheck_update
AFTER UPDATE ON ledger_operator_credits
WHEN NEW.request_credit_id <= ` + settlementQuarantineRecheckBelowWatermark + `
 AND EXISTS (SELECT 1 FROM ledger_request_credits c WHERE c.id = NEW.request_credit_id AND c.settled = 0 AND c.quarantined = 0)
BEGIN
    INSERT OR IGNORE INTO ledger_settlement_quarantine_recheck (request_credit_id) VALUES (NEW.request_credit_id);
END;
CREATE TRIGGER IF NOT EXISTS trg_loc_settlement_quarantine_recheck_update_old
AFTER UPDATE OF request_credit_id ON ledger_operator_credits
WHEN OLD.request_credit_id <= ` + settlementQuarantineRecheckBelowWatermark + `
 AND EXISTS (SELECT 1 FROM ledger_request_credits c WHERE c.id = OLD.request_credit_id AND c.settled = 0 AND c.quarantined = 0)
BEGIN
    INSERT OR IGNORE INTO ledger_settlement_quarantine_recheck (request_credit_id) VALUES (OLD.request_credit_id);
END;
CREATE TRIGGER IF NOT EXISTS trg_loc_settlement_quarantine_recheck_delete
AFTER DELETE ON ledger_operator_credits
WHEN OLD.request_credit_id <= ` + settlementQuarantineRecheckBelowWatermark + `
 AND EXISTS (SELECT 1 FROM ledger_request_credits c WHERE c.id = OLD.request_credit_id AND c.settled = 0 AND c.quarantined = 0)
BEGIN
    INSERT OR IGNORE INTO ledger_settlement_quarantine_recheck (request_credit_id) VALUES (OLD.request_credit_id);
END;`

// ensureSettlementQuarantineTables creates the watermark, its recheck queue
// and their triggers at startup.
func (s *Store) ensureSettlementQuarantineTables(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, settlementQuarantineSchemaSQL); err != nil {
		return fmt.Errorf("settlement quarantine watermark schema: %w", err)
	}
	return nil
}

// settlementLatestWindowEnd is the latest window end sqliteTimeText can
// write: a credit at or after it is never before any window end.
var settlementLatestWindowEnd = sqliteTimeText(time.Date(9999, 12, 31, 23, 59, 59, 999999999, time.UTC))

// runSettlementQuarantineSweepsTx runs the two quarantine sweeps over the
// credits above the watermark and moves the watermark, inside the
// settlement's write transaction.
func runSettlementQuarantineSweepsTx(ctx context.Context, conn *sql.Conn, now string, windowEnd time.Time) error {
	end := sqliteTimeText(windowEnd)
	var checkedThrough int64
	if err := conn.QueryRowContext(ctx, settlementQuarantineWatermarkReadSQL).Scan(&checkedThrough); err != nil {
		return fmt.Errorf("settlement quarantine watermark: %w", err)
	}
	began := time.Now()
	res, err := conn.ExecContext(ctx, settlementQuarantineConflictingSQL, now, checkedThrough, end)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil {
		sqliteutil.ObserveSlowStep("settlement_quarantine_conflicting_settlement_id", time.Since(began), n)
	}
	began = time.Now()
	res, err = conn.ExecContext(ctx, settlementQuarantineSplitSQL, now, checkedThrough, end)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil {
		sqliteutil.ObserveSlowStep("settlement_quarantine_operator_split_mismatch", time.Since(began), n)
	}
	began = time.Now()
	res, err = conn.ExecContext(ctx, settlementQuarantineRecheckConflictingSQL, now)
	if err != nil {
		return err
	}
	rechecked, _ := res.RowsAffected()
	res, err = conn.ExecContext(ctx, settlementQuarantineRecheckSplitSQL, now)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err == nil {
		rechecked += n
	}
	res, err = conn.ExecContext(ctx, settlementQuarantineRecheckClearSQL)
	if err != nil {
		return err
	}
	queued, _ := res.RowsAffected()
	sqliteutil.ObserveSlowStep("settlement_quarantine_recheck_queue", time.Since(began), queued)
	var blocker sql.NullInt64
	if err := conn.QueryRowContext(ctx, settlementQuarantineBlockerSQL, checkedThrough, end, settlementLatestWindowEnd).Scan(&blocker); err != nil {
		return fmt.Errorf("settlement quarantine watermark: %w", err)
	}
	var maxID int64
	if err := conn.QueryRowContext(ctx, settlementQuarantineMaxCreditSQL).Scan(&maxID); err != nil {
		return fmt.Errorf("settlement quarantine watermark: %w", err)
	}
	next := maxID
	var blockerTS string
	if blocker.Valid {
		next = blocker.Int64 - 1
		if err := conn.QueryRowContext(ctx, settlementQuarantineBlockerTSSQL, blocker.Int64).Scan(&blockerTS); err != nil {
			return fmt.Errorf("settlement quarantine watermark: %w", err)
		}
	}
	next = max(next, checkedThrough)
	// A credit stamped in the future (a clock step) holds the watermark back
	// until a window end passes it, and every run sweeps the credits above
	// it again: say so.
	lag := maxID - next
	attrs := []any{"checked_through_credit_id", next, "max_credit_id", maxID, "lag_credits", lag,
		"recheck_queued", queued, "recheck_quarantined", rechecked, "window_end_utc", end}
	if blocker.Valid {
		attrs = append(attrs, "blocker_credit_id", blocker.Int64, "blocker_ts_utc", blockerTS)
	}
	if blocker.Valid && blockerTS > sqliteTimeText(time.Now().Add(24*time.Hour)) {
		slog.Warn("settlement quarantine watermark held back by a credit stamped in the future", attrs...)
	} else {
		slog.Info("settlement quarantine watermark", attrs...)
	}
	if next <= checkedThrough {
		return nil
	}
	if _, err := conn.ExecContext(ctx, settlementQuarantineWatermarkWriteSQL, next, now); err != nil {
		return fmt.Errorf("settlement quarantine watermark: %w", err)
	}
	return nil
}

func (s *Store) RunSettlement(ctx context.Context, cfg SettlementConfig, windowStart, windowEnd time.Time) error {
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
	// The configuration is read under the write lock: a reload stores its new
	// values before it applies them, so a run never puts older periods back.
	// The cadence stays the one the caller's window was built from.
	cadenceDays := cfg.CadenceDays
	cfg = s.SettlementConfig(cfg)
	cfg.CadenceDays = cadenceDays
	now := sqliteTimeText(time.Now().UTC())
	snapshotAtUTC := now
	if err := applySettlementMaturityTx(ctx, conn, cfg); err != nil {
		return err
	}
	defer func() {
		_, _ = conn.ExecContext(context.Background(), `DROP TABLE IF EXISTS temp.settlement_eligible_request_credits`)
	}()
	if err := runSettlementQuarantineSweepsTx(ctx, conn, now, windowEnd); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `
CREATE TEMP TABLE IF NOT EXISTS settlement_eligible_request_credits (
    id INTEGER PRIMARY KEY,
    provider_id TEXT NOT NULL
);
DELETE FROM settlement_eligible_request_credits;`); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `
INSERT INTO settlement_eligible_request_credits (id, provider_id)
SELECT lrc.id, lrc.provider_id
  FROM ledger_request_credits lrc
 WHERE `+sqliteTimeBefore("lrc.ts_utc")+`
   AND lrc.settled = 0
   AND lrc.settlement_id IS NULL
   AND (
       lrc.quarantined = 0
       OR EXISTS (
           SELECT 1
             FROM ledger_quarantine_resolutions lqr
            WHERE lqr.request_credit_id = lrc.id
              AND lqr.id = (
                  SELECT latest.id
                    FROM ledger_quarantine_resolutions latest
                   WHERE latest.request_credit_id = lrc.id
                   ORDER BY latest.created_at_utc DESC, latest.id DESC
                   LIMIT 1
              )
              AND lqr.resolution_kind = 'force_credit'
              AND lqr.force_credit_matures_at_utc IS NOT NULL
              AND lqr.force_credit_matures_at_utc <= ?
       )
   )
   AND (
       COALESCE(lrc.settlement_policy_mode, 'legacy') IN ('legacy', 'observe')
       -- SPEC-022 v0.4.5 R-15.6: a credit whose evidence retention archived
       -- before it settled is selected through its tombstone, as the payable
       -- view selects it.
       OR EXISTS (
           SELECT 1
             FROM settlement_evidence_archived_credits archived
            WHERE archived.request_credit_id = lrc.id
       )
       OR (
           lrc.settlement_policy_mode = 'enforce'
           AND lrc.settlement_account_scope_hash IS NOT NULL
           AND lrc.settlement_policy_version IS NOT NULL
           AND EXISTS (
               SELECT 1
                 FROM settlement_route_snapshots srs
                 JOIN settlement_receipt_verdicts srv
                   ON srv.account_scope_hash = lrc.settlement_account_scope_hash
                  AND srv.request_id = srs.request_id
                  AND srv.attempt_n = srs.attempt_n
                  AND srv.provider_id = srs.provider_id
                  AND srv.route_snapshot_digest = srs.route_snapshot_digest
                 JOIN settlement_attempt_outputs sao
                   ON sao.account_scope = srs.account_scope
                  AND sao.request_id = srs.request_id
                  AND sao.attempt_n = srs.attempt_n
                  AND sao.provider_id = srs.provider_id
                WHERE srs.request_id = lrc.request_id
                  AND srs.attempt_n = lrc.attempt_n
                  AND srs.provider_id = lrc.provider_id
                  AND srs.route_snapshot_mode = 'enforce'
                  AND srs.route_snapshot_policy_version = lrc.settlement_policy_version
                  AND srv.route_snapshot_mode = 'enforce'
                  AND srv.route_snapshot_policy_version = lrc.settlement_policy_version
                  AND srv.closed = 1
                  AND `+payableSettlementOutcomeSQL("srv", "srs")+`
                  AND sao.overlapping_or_duplicate = 0
           )
       )
   )
   -- SPEC-022 R-16: held compute-integrity holds stay out of settlement.
   AND `+computeIntegrityHoldExclusionSQL("lrc")+`
   -- SPEC-005 §7.9: a credit that has not matured waits for a later run.
   AND `+settlementMaturityPredicateSQL("lrc", "?")+`
   -- Running a window again adds nothing that matured after its payout row,
   -- and no card-funded credit: the end of a hold leaves no time to compare.
   AND NOT EXISTS (
       SELECT 1
         FROM ledger_payout_ready lpr
        WHERE lpr.provider_id = lrc.provider_id
          AND lpr.window_start_utc = ?
          AND lpr.window_end_utc = ?
          AND (`+settlementAgeImmatureSQL("lrc", "lpr.created_at_utc")+`
               OR EXISTS (SELECT 1 FROM card_funded_request_credits cfr WHERE cfr.request_credit_id = lrc.id))
   )
   AND NOT EXISTS (
       SELECT 1
         FROM ledger_payout_ready lpr
         JOIN ledger_quarantine_resolutions lqr
           ON lqr.request_credit_id = lrc.id
        WHERE lpr.provider_id = lrc.provider_id
          AND lpr.window_start_utc = ?
          AND lpr.window_end_utc = ?
          AND lqr.id = (
              SELECT latest.id
                FROM ledger_quarantine_resolutions latest
               WHERE latest.request_credit_id = lrc.id
               ORDER BY latest.created_at_utc DESC, latest.id DESC
               LIMIT 1
          )
          AND lqr.resolution_kind = 'force_credit'
          AND lqr.force_credit_matures_at_utc IS NOT NULL
          AND lqr.force_credit_matures_at_utc > lpr.created_at_utc
   )`,
		sqliteTimeText(windowEnd),
		snapshotAtUTC,
		snapshotAtUTC,
		sqliteTimeText(windowStart),
		sqliteTimeText(windowEnd),
		sqliteTimeText(windowStart),
		sqliteTimeText(windowEnd),
	); err != nil {
		return err
	}
	// SPEC-005 §7.10: credits released from a voided row met the minimum once, so
	// a provider with such a credit settles below it too, but never for nothing.
	rows, err := conn.QueryContext(ctx, `
SELECT lrc.provider_id, COUNT(*), SUM(lrc.gross_credits), SUM(lrc.provider_credits), SUM(lrc.gross_credits - lrc.provider_credits)
  FROM ledger_request_credits lrc
  JOIN settlement_eligible_request_credits eligible ON eligible.id = lrc.id
 GROUP BY lrc.provider_id
HAVING SUM(provider_credits) >= ?
    OR (SUM(provider_credits) > 0 AND lrc.provider_id IN (
       SELECT released.provider_id
         FROM ledger_payout_void_releases r
        CROSS JOIN settlement_eligible_request_credits released ON released.id = r.request_credit_id))`,
		cfg.MinPayoutCredits,
	)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var providerID string
		var count, gross, providerCredits, operatorCredits int64
		if err := rows.Scan(&providerID, &count, &gross, &providerCredits, &operatorCredits); err != nil {
			return err
		}
		// The row records the minimum it was settled under.
		minPayout := cfg.MinPayoutCredits
		if providerCredits < minPayout {
			minPayout = 0
		}
		key := providerID + "|" + sqliteTimeText(windowStart) + "|" + sqliteTimeText(windowEnd)
		res, err := conn.ExecContext(ctx, `
INSERT INTO ledger_payout_ready (
    provider_id, window_start_utc, window_end_utc, cadence_days, source_credit_count,
    gross_credits, provider_credits, operator_credits, min_payout_credits,
    payout_currency, payout_external_id, status, idempotency_key, created_at_utc
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, NULL, 'ready', ?, ?)
ON CONFLICT(idempotency_key) DO UPDATE SET
    source_credit_count = source_credit_count + excluded.source_credit_count,
    gross_credits = gross_credits + excluded.gross_credits,
    provider_credits = provider_credits + excluded.provider_credits,
    operator_credits = operator_credits + excluded.operator_credits
WHERE ledger_payout_ready.status = 'ready'`,
			providerID,
			sqliteTimeText(windowStart),
			sqliteTimeText(windowEnd),
			cfg.CadenceDays,
			count,
			gross,
			providerCredits,
			operatorCredits,
			minPayout,
			key,
			now,
		)
		if err != nil {
			return err
		}
		var settlementID int64
		var payoutStatus string
		err = conn.QueryRowContext(ctx, `SELECT id, status FROM ledger_payout_ready WHERE idempotency_key = ?`, key).Scan(&settlementID, &payoutStatus)
		if err != nil {
			return err
		}
		if payoutStatus != "ready" {
			continue
		}
		if affected, _ := res.RowsAffected(); affected == 0 {
			continue
		}
		if _, err := conn.ExecContext(ctx, `
UPDATE ledger_request_credits
   SET settled = 1, settlement_id = ?, updated_at_utc = ?
 WHERE provider_id = ?
   AND id IN (SELECT id FROM settlement_eligible_request_credits WHERE provider_id = ?)`,
			settlementID,
			now,
			providerID,
			providerID,
		); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `
INSERT INTO ledger_settlement_windows (
    window_start_utc, window_end_utc, cadence_days, completed_at_utc
) VALUES (?, ?, ?, ?)
ON CONFLICT(window_start_utc, window_end_utc, cadence_days) DO UPDATE SET
    completed_at_utc = excluded.completed_at_utc`,
		sqliteTimeText(windowStart), sqliteTimeText(windowEnd), cfg.CadenceDays, now,
	); err != nil {
		return err
	}
	if err := sqliteutil.Commit(ctx, conn); err != nil {
		return err
	}
	committed = true
	return nil
}

func (s *Store) StartWeeklySettlement(ctx context.Context, cfg SettlementConfig) {
	s.SetSettlementConfig(cfg)
	go func() {
		for {
			now := time.Now().UTC()
			cfg := s.SettlementConfig(cfg)
			catchupFailed := false
			if cfg.JobEnabled {
				if err := s.RunMissedSettlements(ctx, cfg, now); err != nil {
					end := PreviousOrCurrentMondayUTC(now)
					logBillingJobError("weekly_settlement_catchup", err, end.AddDate(0, 0, -cfg.CadenceDays), end)
					catchupFailed = true
				}
			}
			next := NextMondayUTC(now)
			wakeAt := next
			if catchupFailed {
				// A transient catch-up failure must not defer the missed window
				// for another week. Retry through the same durable marker path.
				wakeAt = now.Add(time.Minute)
			}
			timer := time.NewTimer(time.Until(wakeAt))
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
				if catchupFailed {
					continue
				}
				cfg := s.SettlementConfig(cfg)
				if !cfg.JobEnabled {
					continue
				}
				end := next
				start := end.AddDate(0, 0, -cfg.CadenceDays)
				if err := s.RunSettlement(ctx, cfg, start, end); err != nil {
					logBillingJobError("weekly_settlement", err, start, end)
				}
			}
		}
	}()
}

// RunMissedSettlements completes unmarked closed cadence windows in
// chronological order. A pass is capped so historical replay cannot monopolize
// the SQLite writer; ErrSettlementCatchUpIncomplete makes the scheduler retry
// after one minute through the same durable markers.
func (s *Store) RunMissedSettlements(ctx context.Context, cfg SettlementConfig, now time.Time) error {
	if cfg.CadenceDays <= 0 {
		return fmt.Errorf("settlement cadence_days must be positive")
	}
	latestEnd := PreviousOrCurrentMondayUTC(now)
	var oldestCreditText, firstMarkerText sql.NullString
	if err := s.reader().QueryRowContext(ctx, `
SELECT (SELECT MIN(ts_utc) FROM ledger_request_credits WHERE ts_utc < ?),
       (SELECT MIN(window_end_utc) FROM ledger_settlement_windows WHERE cadence_days = ?)`,
		sqliteTimeText(latestEnd), cfg.CadenceDays).Scan(&oldestCreditText, &firstMarkerText); err != nil {
		return err
	}
	nextEnd := latestEnd
	if oldestCreditText.Valid && oldestCreditText.String != "" {
		oldest, err := time.Parse(time.RFC3339Nano, oldestCreditText.String)
		if err != nil {
			return fmt.Errorf("parse oldest ledger credit timestamp: %w", err)
		}
		daysBack := int(latestEnd.Sub(oldest.UTC()).Hours() / 24)
		windowsBack := daysBack / cfg.CadenceDays
		nextEnd = latestEnd.AddDate(0, 0, -windowsBack*cfg.CadenceDays)
		if !nextEnd.After(oldest.UTC()) {
			nextEnd = nextEnd.AddDate(0, 0, cfg.CadenceDays)
		}
	}
	if firstMarkerText.Valid && firstMarkerText.String != "" {
		firstMarker, err := time.Parse(time.RFC3339Nano, firstMarkerText.String)
		if err != nil {
			return fmt.Errorf("parse first settlement window marker: %w", err)
		}
		if firstMarker.UTC().Before(nextEnd) {
			nextEnd = firstMarker.UTC()
		}
	}
	processed := 0
	for !nextEnd.After(latestEnd) {
		// A reload during the pass takes effect at the next window.
		current := s.SettlementConfig(cfg)
		if cfg.JobEnabled && !current.JobEnabled {
			return nil
		}
		if current.CadenceDays != cfg.CadenceDays {
			return ErrSettlementCatchUpIncomplete
		}
		cfg = current
		var marked int
		err := s.reader().QueryRowContext(ctx, `
SELECT 1 FROM ledger_settlement_windows
 WHERE window_start_utc=? AND window_end_utc=? AND cadence_days=?`,
			sqliteTimeText(nextEnd.AddDate(0, 0, -cfg.CadenceDays)), sqliteTimeText(nextEnd), cfg.CadenceDays).Scan(&marked)
		if err == nil {
			nextEnd = nextEnd.AddDate(0, 0, cfg.CadenceDays)
			continue
		}
		if err != sql.ErrNoRows {
			return err
		}
		if processed >= settlementCatchUpMaxWindowsPerPass {
			return ErrSettlementCatchUpIncomplete
		}
		start := nextEnd.AddDate(0, 0, -cfg.CadenceDays)
		if err := s.RunSettlement(ctx, cfg, start, nextEnd); err != nil {
			return err
		}
		processed++
		nextEnd = nextEnd.AddDate(0, 0, cfg.CadenceDays)
	}
	return nil
}

func PreviousOrCurrentMondayUTC(t time.Time) time.Time {
	return NextMondayUTC(t).AddDate(0, 0, -7)
}

func NextMondayUTC(t time.Time) time.Time {
	t = t.UTC()
	day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
	days := (int(time.Monday) - int(day.Weekday()) + 7) % 7
	if days == 0 && !t.Before(day) {
		days = 7
	}
	return day.AddDate(0, 0, days)
}

func logBillingJobError(job string, err error, windowStart, windowEnd time.Time) {
	if err == nil {
		return
	}
	slog.Error("billing background job failed",
		"job", job,
		"err", err,
		"window_start", sqliteTimeText(windowStart),
		"window_end", sqliteTimeText(windowEnd),
	)
}
