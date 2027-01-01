package billing

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/poolmanifest"
	"github.com/augstar/macprovider-coordinator/internal/sqliteutil"
)

type RecoverInput struct {
	ScanFrom time.Time
	ScanTo   time.Time
	Source   string
}

const (
	recoverLedgerBatchRows          = 128
	recoverLedgerFailUpdateAttempts = 3

	// recoverLedgerPauseReserveBudgets is how many recoverLedgerBatchBudget
	// of the caller's deadline must be left to start another batch: one
	// batch is at most three bounded steps (read, attestation, write), plus
	// one checkpoint write. With less left the loop checkpoints and pauses
	// (ErrRecoveryBudgetExhausted) instead of failing mid-batch on the
	// deadline, so the caller can tell a budget pause from a failure and
	// resume in a later slice (the startup scan does).
	recoverLedgerPauseReserveBudgets = 4
)

var (
	ErrRecoveryInProgress = errors.New("ledger recovery already in progress")

	// ErrRecoveryBudgetExhausted reports that the caller's deadline (the
	// 30s startup scan budget) arrived before the run finished. The run's
	// cursor and stats were checkpointed first, so the next startup scan or
	// nightly reconcile resumes it where it stopped.
	ErrRecoveryBudgetExhausted = errors.New("ledger recovery paused: caller budget exhausted; resumes from checkpoint")

	// recoverLedgerLeaseTTL is the recovery run lease duration. It is a var so
	// tests can exercise mid-run lease renewal quickly; production never writes it.
	recoverLedgerLeaseTTL = 15 * time.Second

	// recoverLedgerBatchBudget bounds the run claim, each recovery batch and
	// each failure-marking attempt. It is a var only so -race test builds can
	// widen it (recovery_race_test.go); production never writes it.
	recoverLedgerBatchBudget = 2 * time.Second

	// recoverLedgerCheckpointBatches bounds how many consecutive clean batches
	// may skip a write transaction before a durable cursor/lease checkpoint is
	// forced.
	recoverLedgerCheckpointBatches = 8

	// recoverLedgerBatchYield pauses cooperatively between recovery batches so
	// background scans do not starve live SQLite writers.
	recoverLedgerBatchYield = 25 * time.Millisecond

	// recoverLedgerFailRetryBackoff spaces bounded retries of the deferred
	// status='failed' update when SQLite is transiently contended.
	recoverLedgerFailRetryBackoff = 100 * time.Millisecond

	recoverLedgerAfterClaimForTest    func()
	recoverLedgerBudgetLowForTest     func(phase string) bool
	recoverLedgerAfterBatchForTest    func(phase string, rows int, cursor int64) error
	recoverLedgerBeforeWriteTxForTest func(phase string, checkpointOnly bool) error
)

type recoveryRun struct {
	id             int64
	owner          string
	phase          string
	orphanCursor   recoveryCursor
	requestCursor  recoveryCursor
	stats          recoveryStats
	leaseExpiresAt time.Time
}

type recoveryCursor struct {
	tsUTC string
	id    int64
}

type recoveryStats struct {
	scanned         int64
	created         int64
	quarantined     int64
	buyerEquivalent int64
	providerGross   int64
}

func (s recoveryStats) add(other recoveryStats) recoveryStats {
	s.scanned += other.scanned
	s.created += other.created
	s.quarantined += other.quarantined
	s.buyerEquivalent += other.buyerEquivalent
	s.providerGross += other.providerGross
	return s
}

func (s *Store) RecoverLedger(ctx context.Context, in RecoverInput) (retErr error) {
	if in.Source == "" {
		in.Source = "startup_scan"
	}
	requested := in
	claimCtx, cancelClaim := context.WithTimeout(ctx, recoverLedgerBatchBudget)
	run, in, err := s.acquireRecoveryRun(claimCtx, in)
	cancelClaim()
	if err != nil {
		return err
	}
	defer func() {
		if retErr == nil {
			return
		}
		s.markRecoveryRunFailed(run, retErr)
	}()
	if recoverLedgerAfterClaimForTest != nil {
		recoverLedgerAfterClaimForTest()
	}

	orphanUncheckpointed := 0
	orphanFloorLogged := false
	var orphanFloorSeen time.Time
	for run.phase == "orphan" {
		if recoveryBudgetLow(ctx, "orphan") {
			if orphanUncheckpointed > 0 {
				if err := s.checkpointRecoveryOrphanPause(ctx, in, &run); err != nil {
					return err
				}
			}
			return ErrRecoveryBudgetExhausted
		}
		// The pruner keeps moving, so the floor is taken again per batch; it
		// never moves back within one run.
		floorCtx, cancelFloor := context.WithTimeout(ctx, recoverLedgerBatchBudget)
		orphanIn, floor, err := s.orphanScanInput(floorCtx, in, time.Now().UTC(), orphanFloorSeen)
		cancelFloor()
		if err != nil {
			return err
		}
		if floor.at.After(orphanFloorSeen) {
			orphanFloorSeen = floor.at
		}
		if floor.clamped && !orphanFloorLogged {
			orphanFloorLogged = true
			s.logOrphanScanFloor(in, orphanIn, floor)
		}
		batchBegan := time.Now()
		batchCtx, cancel := context.WithTimeout(ctx, recoverLedgerBatchBudget)
		ids, next, hasMore, err := s.nextRecoveryIDs(batchCtx, "ledger_request_credits", "ts_utc", run.orphanCursor, orphanIn)
		sqliteutil.ObserveSlowStep("ledger_recovery_orphan_ids", time.Since(batchBegan), int64(len(ids)))
		if err != nil {
			cancel()
			sqliteutil.ObserveSlowStep("ledger_recovery_orphan_batch", time.Since(batchBegan), -1)
			return err
		}
		scanBegan := time.Now()
		candidates, err := s.findOrphanCandidatesReadOnly(batchCtx, ids)
		cancel()
		sqliteutil.ObserveSlowStep("ledger_recovery_orphan_scan", time.Since(scanBegan), int64(len(ids)))
		if err != nil {
			sqliteutil.ObserveSlowStep("ledger_recovery_orphan_batch", time.Since(batchBegan), int64(len(ids)))
			return err
		}
		checkpointDue := len(candidates) > 0 || !hasMore || orphanUncheckpointed+1 >= recoverLedgerCheckpointBatches || recoveryLeaseNeedsRenew(run.leaseExpiresAt)
		if checkpointDue {
			if recoverLedgerBeforeWriteTxForTest != nil {
				if err := recoverLedgerBeforeWriteTxForTest("orphan", len(candidates) == 0); err != nil {
					return err
				}
			}
			writeCtx, cancelWrite, err := newRecoveryWriteContext(ctx, run.leaseExpiresAt)
			if err != nil {
				return err
			}
			writeBegan := time.Now()
			affected, leaseExpiresAt, err := s.recoverOrphanBatch(writeCtx, in, run, candidates, next, hasMore)
			cancelWrite()
			sqliteutil.ObserveSlowStep("ledger_recovery_orphan_write", time.Since(writeBegan), int64(len(candidates)))
			if err != nil {
				sqliteutil.ObserveSlowStep("ledger_recovery_orphan_batch", time.Since(batchBegan), int64(len(ids)))
				return err
			}
			run.stats.quarantined += affected
			run.leaseExpiresAt = leaseExpiresAt
			orphanUncheckpointed = 0
		} else {
			orphanUncheckpointed++
		}
		run.orphanCursor = next
		if !hasMore {
			run.phase = "request"
		}
		sqliteutil.ObserveSlowStep("ledger_recovery_orphan_batch", time.Since(batchBegan), int64(len(ids)))
		if recoverLedgerAfterBatchForTest != nil {
			if err := recoverLedgerAfterBatchForTest("orphan", len(ids), run.orphanCursor.id); err != nil {
				return err
			}
		}
		if hasMore || run.phase == "request" {
			if err := waitRecoveryBatchYield(ctx); err != nil {
				return err
			}
		}
	}

	var pendingStats recoveryStats
	requestUncheckpointed := 0
	for run.phase == "request" {
		if recoveryBudgetLow(ctx, "request") {
			if requestUncheckpointed > 0 {
				writeCtx, cancelWrite, err := newRecoveryWriteContext(ctx, run.leaseExpiresAt)
				if err != nil {
					return err
				}
				leaseExpiresAt, err := s.checkpointRecoveryRequestTx(writeCtx, run, pendingStats, run.requestCursor, true)
				cancelWrite()
				if err != nil {
					return err
				}
				run.stats = run.stats.add(pendingStats)
				run.leaseExpiresAt = leaseExpiresAt
			}
			return ErrRecoveryBudgetExhausted
		}
		batchBegan := time.Now()
		batchCtx, cancel := context.WithTimeout(ctx, recoverLedgerBatchBudget)
		ids, next, hasMore, err := s.nextRecoveryIDs(batchCtx, "request_log", "ts_utc", run.requestCursor, in)
		sqliteutil.ObserveSlowStep("ledger_recovery_request_ids", time.Since(batchBegan), int64(len(ids)))
		if err != nil {
			cancel()
			sqliteutil.ObserveSlowStep("ledger_recovery_request_batch", time.Since(batchBegan), -1)
			return err
		}
		prefilterBegan := time.Now()
		cleanStats, dirtyIDs, err := s.prefilterLedgerRequestBatch(batchCtx, in, ids)
		cancel()
		sqliteutil.ObserveSlowStep("ledger_recovery_request_prefilter", time.Since(prefilterBegan), int64(len(ids)))
		if err != nil {
			sqliteutil.ObserveSlowStep("ledger_recovery_request_batch", time.Since(batchBegan), int64(len(ids)))
			return err
		}
		batchPending := pendingStats.add(cleanStats)
		if len(dirtyIDs) > 0 {
			attestCtx, cancelAttest, err := newRecoveryWriteContext(ctx, run.leaseExpiresAt)
			if err != nil {
				return err
			}
			attestBegan := time.Now()
			poolAttested, err := s.recoveryPoolAttestedRoutes(attestCtx, dirtyIDs)
			cancelAttest()
			sqliteutil.ObserveSlowStep("ledger_recovery_request_attest", time.Since(attestBegan), int64(len(dirtyIDs)))
			if err != nil {
				sqliteutil.ObserveSlowStep("ledger_recovery_request_batch", time.Since(batchBegan), int64(len(ids)))
				return err
			}
			if recoverLedgerBeforeWriteTxForTest != nil {
				if err := recoverLedgerBeforeWriteTxForTest("request", false); err != nil {
					return err
				}
			}
			writeCtx, cancelWrite, err := newRecoveryWriteContext(ctx, run.leaseExpiresAt)
			if err != nil {
				return err
			}
			writeBegan := time.Now()
			stats, leaseExpiresAt, err := s.recoverLedgerRequestBatch(writeCtx, in, dirtyIDs, next, poolAttested, run, batchPending, hasMore)
			cancelWrite()
			sqliteutil.ObserveSlowStep("ledger_recovery_request_write", time.Since(writeBegan), int64(len(dirtyIDs)))
			if err != nil {
				sqliteutil.ObserveSlowStep("ledger_recovery_request_batch", time.Since(batchBegan), int64(len(ids)))
				return err
			}
			run.stats = run.stats.add(batchPending).add(stats)
			run.leaseExpiresAt = leaseExpiresAt
			pendingStats = recoveryStats{}
			requestUncheckpointed = 0
		} else {
			checkpointDue := !hasMore || requestUncheckpointed+1 >= recoverLedgerCheckpointBatches || recoveryLeaseNeedsRenew(run.leaseExpiresAt)
			if checkpointDue {
				if recoverLedgerBeforeWriteTxForTest != nil {
					if err := recoverLedgerBeforeWriteTxForTest("request", true); err != nil {
						return err
					}
				}
				writeCtx, cancelWrite, err := newRecoveryWriteContext(ctx, run.leaseExpiresAt)
				if err != nil {
					return err
				}
				checkpointBegan := time.Now()
				leaseExpiresAt, err := s.checkpointRecoveryRequestTx(writeCtx, run, batchPending, next, hasMore)
				cancelWrite()
				sqliteutil.ObserveSlowStep("ledger_recovery_request_checkpoint", time.Since(checkpointBegan), -1)
				if err != nil {
					sqliteutil.ObserveSlowStep("ledger_recovery_request_batch", time.Since(batchBegan), int64(len(ids)))
					return err
				}
				run.stats = run.stats.add(batchPending)
				run.leaseExpiresAt = leaseExpiresAt
				pendingStats = recoveryStats{}
				requestUncheckpointed = 0
			} else {
				pendingStats = batchPending
				requestUncheckpointed++
			}
		}
		run.requestCursor = next
		if !hasMore {
			run.phase = "complete"
		}
		sqliteutil.ObserveSlowStep("ledger_recovery_request_batch", time.Since(batchBegan), int64(len(ids)))
		if recoverLedgerAfterBatchForTest != nil {
			if err := recoverLedgerAfterBatchForTest("request", len(ids), run.requestCursor.id); err != nil {
				return err
			}
		}
		if hasMore {
			if err := waitRecoveryBatchYield(ctx); err != nil {
				return err
			}
		}
	}
	if in.Source != requested.Source || !in.ScanFrom.Equal(requested.ScanFrom) || !in.ScanTo.Equal(requested.ScanTo) {
		// A scheduled invocation first drains the durable cursor from an older
		// failed/crashed run, then covers the newly requested moving window.
		// Too little budget left to start it: pause before claiming a run.
		if recoveryBudgetLow(ctx, "orphan") {
			return ErrRecoveryBudgetExhausted
		}
		return s.RecoverLedger(ctx, requested)
	}
	return nil
}

// recoverOrphanRetentionMargin keeps the orphan scan this far inside the
// request_log window, so a credit whose request_log rows the pruner is about
// to delete is not read as an orphan.
const recoverOrphanRetentionMargin = 24 * time.Hour

// orphanScanFloor is the lower bound orphanScanInput applied to one orphan
// batch: at is the floor (zero when retention is unknown), source names what
// set it, and clamped reports whether it raised the window start.
type orphanScanFloor struct {
	at      time.Time
	source  string
	clamped bool
}

const (
	orphanFloorSourceRetention     = "retention"
	orphanFloorSourceOldestLog     = "request_log_oldest"
	orphanFloorSourcePreviousBatch = "previous_batch"
)

// orphanScanInput bounds the orphan phase to credits whose request_log rows
// still exist (SPEC-005 §2.1b, as the admin reconcile does). A failed run is
// resumed with the window it started with; once that window reaches past
// storage.request_log_retention_days, a credit there has lost its
// request_log rows to retention, not to a missing request, and must not be
// quarantined as missing_request_log. Unknown retention (zero) leaves the
// window as it is.
//
// The floor is also never before the oldest request_log row actually
// present: a credit older than every surviving request_log row cannot have
// one, so it is not read as an orphan. This covers raising
// request_log_retention_days, which moves the retention floor back across
// rows the shorter retention already pruned. The pruner (and the wholesale
// fold, with the same cutoff) deletes oldest-first, so after a raise nothing
// near the oldest row is still being deleted. The bound holds only while no
// row older than the last prune cutoff survives. Stragglers lower the
// minimum: an account request whose attempts straddle the cutoff (the fold
// keeps the whole request while any row is young, the pruner still deletes
// the account-less rows around it) and restored rows. The floor then falls
// back toward the retention floor, never below it, so a raise can still
// expose credits a few seconds before the old cutoff; origin/main exposed
// the whole gap. An empty
// request_log carries no such mark and leaves the retention floor alone.
// prev is the floor an earlier batch of the same run applied: the floor
// never moves back within a run, even if an older request_log row appears
// later.
func (s *Store) orphanScanInput(ctx context.Context, in RecoverInput, now, prev time.Time) (RecoverInput, orphanScanFloor, error) {
	keep := time.Duration(s.requestLogRetention.Load())
	if keep <= recoverOrphanRetentionMargin {
		return in, orphanScanFloor{}, nil
	}
	floor := orphanScanFloor{at: now.Add(-keep + recoverOrphanRetentionMargin), source: orphanFloorSourceRetention}
	oldest, ok, err := s.oldestRequestLogTS(ctx)
	if err != nil {
		return in, orphanScanFloor{}, err
	}
	if ok {
		if oldest.After(floor.at) {
			floor.at, floor.source = oldest, orphanFloorSourceOldestLog
		}
	}
	if prev.After(floor.at) {
		floor.at, floor.source = prev, orphanFloorSourcePreviousBatch
	}
	if !in.ScanFrom.Before(floor.at) {
		return in, floor, nil
	}
	in.ScanFrom = floor.at
	floor.clamped = true
	return in, floor, nil
}

// recoverOrphanOldestLogProbes bounds how many malformed ts_utc values
// oldestRequestLogTS steps over before it gives up on the oldest-row floor.
const recoverOrphanOldestLogProbes = 8

// oldestRequestLogTS returns the ts_utc of the oldest request_log row, read
// as an index min-seek on idx_request_log_ts_utc. A value that does not parse
// as written (legacy or corrupt rows, which sort lexically; surrounding
// whitespace counts as corrupt, since it would sort first yet parse to any
// time) is stepped over, up to recoverOrphanOldestLogProbes values; ok is
// false when the table is empty or no parseable value was found, and the
// caller then keeps the retention floor alone, as before this bound existed.
// request_log writes fixed-width UTC text, which sorts in time order; a
// legacy value that sorts out of order can only raise the floor.
func (s *Store) oldestRequestLogTS(ctx context.Context) (time.Time, bool, error) {
	var raw sql.NullString
	if err := s.reader().QueryRowContext(ctx, oldestRequestLogTSSQL).Scan(&raw); err != nil {
		return time.Time{}, false, err
	}
	for probe := 0; raw.Valid; probe++ {
		if probe == recoverOrphanOldestLogProbes {
			warnOrphanFloorProbesExhausted()
			break
		}
		if ts, err := time.Parse(time.RFC3339Nano, raw.String); err == nil {
			return ts.UTC(), true, nil
		}
		prev := raw.String
		raw = sql.NullString{}
		if err := s.reader().QueryRowContext(ctx, oldestRequestLogTSAfterSQL, prev).Scan(&raw); err != nil {
			return time.Time{}, false, err
		}
	}
	return time.Time{}, false, nil
}

// orphanFloorProbeWarnEvery rate-limits the probe-exhaustion Warn: the floor
// is taken once per orphan batch, and the same malformed rows would
// otherwise warn on every batch of a run.
const orphanFloorProbeWarnEvery = time.Hour

var orphanFloorProbeWarnedAt atomic.Int64

func warnOrphanFloorProbesExhausted() {
	now := time.Now().UnixNano()
	last := orphanFloorProbeWarnedAt.Load()
	if last != 0 && now-last < int64(orphanFloorProbeWarnEvery) {
		return
	}
	if !orphanFloorProbeWarnedAt.CompareAndSwap(last, now) {
		return
	}
	slog.Warn("ledger recovery orphan floor: oldest request_log timestamps do not parse; keeping the retention floor",
		"probes", recoverOrphanOldestLogProbes)
}

const (
	oldestRequestLogTSSQL      = `SELECT MIN(ts_utc) FROM request_log`
	oldestRequestLogTSAfterSQL = `SELECT MIN(ts_utc) FROM request_log WHERE ts_utc > ?`
)

// recoverOrphanFloorLogSlack is how far past recovery_grace_seconds the
// orphan floor may raise a window start and still log at Info: the nightly
// window ends recovery_grace_seconds before the run starts, so with
// request_log_retention_days = nightly window + 1 day every nightly run is
// raised by about that much, plus the seconds between computing the window
// and the first batch.
const recoverOrphanFloorLogSlack = 15 * time.Minute

// logOrphanScanFloor reports that the orphan floor raised the window start.
// A raise within recovery_grace_seconds plus recoverOrphanFloorLogSlack is
// the expected nightly shape and logs at Info; a larger one (a resumed old
// window, a raised retention) stays a Warn.
func (s *Store) logOrphanScanFloor(in, orphanIn RecoverInput, floor orphanScanFloor) {
	shift := orphanIn.ScanFrom.Sub(in.ScanFrom)
	grace := time.Duration(s.SettlementConfig(SettlementConfig{}).RecoveryGraceSeconds) * time.Second
	level := orphanScanFloorLogLevel(shift, grace)
	slog.Log(context.Background(), level, "ledger recovery orphan scan starts inside the request_log window",
		"source", in.Source,
		"window_start", sqliteTimeText(in.ScanFrom),
		"orphan_scan_start", sqliteTimeText(orphanIn.ScanFrom),
		"floor_source", floor.source,
		"shift_seconds", int64(shift/time.Second))
}

func orphanScanFloorLogLevel(shift, grace time.Duration) slog.Level {
	if grace < 0 {
		grace = 0
	}
	if shift <= grace+recoverOrphanFloorLogSlack {
		return slog.LevelInfo
	}
	return slog.LevelWarn
}

// recoveryBudgetLow reports whether the caller's deadline leaves less than
// recoverLedgerPauseReserveBudgets batch budgets: too little to run one more batch and still
// checkpoint it. A context without a deadline (nightly, admin) never pauses.
func recoveryBudgetLow(ctx context.Context, phase string) bool {
	if recoverLedgerBudgetLowForTest != nil && recoverLedgerBudgetLowForTest(phase) {
		return true
	}
	deadline, ok := ctx.Deadline()
	return ok && time.Until(deadline) < recoverLedgerPauseReserveBudgets*recoverLedgerBatchBudget
}

// checkpointRecoveryOrphanPause durably records the orphan cursor of batches
// that found no candidates and were not yet checkpointed, before the run
// pauses on the caller's budget. It writes through recoverOrphanBatch with
// no candidates, exactly as a periodic orphan checkpoint does.
func (s *Store) checkpointRecoveryOrphanPause(ctx context.Context, in RecoverInput, run *recoveryRun) error {
	writeCtx, cancelWrite, err := newRecoveryWriteContext(ctx, run.leaseExpiresAt)
	if err != nil {
		return err
	}
	defer cancelWrite()
	_, leaseExpiresAt, err := s.recoverOrphanBatch(writeCtx, in, *run, nil, run.orphanCursor, true)
	if err != nil {
		return err
	}
	run.leaseExpiresAt = leaseExpiresAt
	return nil
}

// observeRecoveryLookup reports one request-phase lookup that took longer
// than the slow-step threshold (sqliteutil.ObserveSlowStep), so a slow
// query shows up by name instead of only as a batch deadline. Steps nest:
// a slow lookup also slows its prefilter or write step and its batch, which
// then warn under their own names; rows is -1 (a single-row lookup).
func observeRecoveryLookup(op string, began time.Time) {
	sqliteutil.ObserveSlowStep(op, time.Since(began), -1)
}

// newRecoveryWriteContext bounds a write-phase operation to at most
// recoverLedgerBatchBudget and at least 1s before leaseExpiresAt. When <=1s
// remains it returns ErrRecoveryInProgress without running markRecoveryRunFailed:
// letting the <=1s lease expire is strictly faster than retrying a ~6.3s
// cleanup UPDATE against a contended DB.
func newRecoveryWriteContext(parent context.Context, leaseExpiresAt time.Time) (context.Context, context.CancelFunc, error) {
	budget := recoverLedgerBatchBudget
	if !leaseExpiresAt.IsZero() {
		remaining := time.Until(leaseExpiresAt) - time.Second
		if remaining <= 0 {
			return nil, nil, ErrRecoveryInProgress
		}
		if remaining < budget {
			budget = remaining
		}
	}
	ctx, cancel := context.WithTimeout(parent, budget)
	return ctx, cancel, nil
}

func recoveryLeaseNeedsRenew(leaseExpiresAt time.Time) bool {
	if leaseExpiresAt.IsZero() {
		return true
	}
	margin := recoverLedgerLeaseTTL / 2
	minMargin := recoverLedgerBatchBudget
	if recoverLedgerBatchYield > 0 {
		minMargin += recoverLedgerBatchYield
	}
	if minMargin > margin {
		margin = minMargin
	}
	return time.Until(leaseExpiresAt) <= margin
}

func waitRecoveryBatchYield(ctx context.Context) error {
	if recoverLedgerBatchYield <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(recoverLedgerBatchYield)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// markRecoveryRunFailed marks run as failed and releases its lease using a
// bounded context.Background() retry loop (at most 3 attempts totaling
// ~3*recoverLedgerBatchBudget + 300ms) so transient SQLite lock contention
// after a timed-out batch does not leave the run stranded in 'running'.
func (s *Store) markRecoveryRunFailed(run recoveryRun, cause error) {
	if cause == nil || run.phase == "complete" || errors.Is(cause, ErrRecoveryInProgress) {
		return
	}
	errMsg := cause.Error()
	var lastErr error
	for attempt := 0; attempt < recoverLedgerFailUpdateAttempts; attempt++ {
		if attempt > 0 && recoverLedgerFailRetryBackoff > 0 {
			backoff := recoverLedgerFailRetryBackoff * time.Duration(attempt)
			timer := time.NewTimer(backoff)
			<-timer.C
			timer.Stop()
		}
		failCtx, cancelFail := context.WithTimeout(context.Background(), recoverLedgerBatchBudget)
		_, err := s.db.ExecContext(failCtx, `
UPDATE ledger_reconciliation_runs
   SET status = 'failed', error = ?, finished_at_utc = ?,
       recovery_lease_owner = NULL, recovery_lease_expires_at_utc = NULL
 WHERE id = ? AND recovery_lease_owner = ? AND status = 'running'`,
			errMsg,
			time.Now().UTC().Format(time.RFC3339Nano),
			run.id,
			run.owner,
		)
		cancelFail()
		if err == nil {
			return
		}
		lastErr = err
		if errors.Is(err, sql.ErrConnDone) {
			break
		}
	}
	if lastErr != nil {
		logBillingJobError("recovery_mark_failed", lastErr, time.Time{}, time.Time{})
	}
}

func (s *Store) acquireRecoveryRun(ctx context.Context, in RecoverInput) (recoveryRun, RecoverInput, error) {
	ownerBytes := make([]byte, 16)
	if _, err := rand.Read(ownerBytes); err != nil {
		return recoveryRun{}, in, fmt.Errorf("recovery lease owner: %w", err)
	}
	owner := hex.EncodeToString(ownerBytes)
	now := time.Now().UTC()
	leaseExpiresAt := now.Add(recoverLedgerLeaseTTL)
	leaseExpires := leaseExpiresAt.Format(time.RFC3339Nano)
	var run recoveryRun
	err := sqliteutil.Transact(ctx, s.db, func(ctx context.Context, conn *sql.Conn) error {
		var activeID int64
		err := conn.QueryRowContext(ctx, `
SELECT id
  FROM ledger_reconciliation_runs
 WHERE status='running'
   AND run_type IN ('startup_scan','nightly_reconcile','admin_reconcile')
   AND recovery_lease_expires_at_utc IS NOT NULL
   AND julianday(recovery_lease_expires_at_utc) > julianday(?)
 ORDER BY id DESC LIMIT 1`, now.Format(time.RFC3339Nano)).Scan(&activeID)
		if err == nil {
			return ErrRecoveryInProgress
		}
		if err != sql.ErrNoRows {
			return err
		}

		fromUTC := sqliteTimeText(in.ScanFrom)
		toUTC := sqliteTimeText(in.ScanTo)
		var resumedSource, resumedFromUTC, resumedToUTC string
		err = conn.QueryRowContext(ctx, `
SELECT id, run_type, from_utc, to_utc, recovery_phase,
       recovery_orphan_cursor_ts_utc, recovery_orphan_cursor_id,
       recovery_request_cursor_ts_utc, recovery_request_cursor_id,
       request_log_rows_scanned, missing_credit_rows_created,
       orphan_credit_rows_quarantined, buyer_equivalent_credits, provider_gross_credits
  FROM ledger_reconciliation_runs
 WHERE run_type IN ('startup_scan','nightly_reconcile','admin_reconcile')
   AND status IN ('running','failed') AND recovery_phase != 'complete'
 ORDER BY id ASC LIMIT 1`).Scan(
			&run.id, &resumedSource, &resumedFromUTC, &resumedToUTC, &run.phase,
			&run.orphanCursor.tsUTC, &run.orphanCursor.id,
			&run.requestCursor.tsUTC, &run.requestCursor.id,
			&run.stats.scanned, &run.stats.created, &run.stats.quarantined,
			&run.stats.buyerEquivalent, &run.stats.providerGross,
		)
		if err != nil && err != sql.ErrNoRows {
			return err
		}
		if err == nil {
			resumedFrom, parseErr := time.Parse(time.RFC3339Nano, resumedFromUTC)
			if parseErr != nil {
				return fmt.Errorf("parse recovery resume from_utc: %w", parseErr)
			}
			resumedTo, parseErr := time.Parse(time.RFC3339Nano, resumedToUTC)
			if parseErr != nil {
				return fmt.Errorf("parse recovery resume to_utc: %w", parseErr)
			}
			in.Source, in.ScanFrom, in.ScanTo = resumedSource, resumedFrom.UTC(), resumedTo.UTC()
			res, err := conn.ExecContext(ctx, `
UPDATE ledger_reconciliation_runs
   SET status='running', error=NULL, finished_at_utc=NULL,
       recovery_lease_owner=?, recovery_lease_expires_at_utc=?
 WHERE id=? AND (status='failed' OR recovery_lease_expires_at_utc IS NULL
                  OR julianday(recovery_lease_expires_at_utc) <= julianday(?))`,
				owner, leaseExpires, run.id, now.Format(time.RFC3339Nano))
			if err != nil {
				return err
			}
			claimed, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if claimed != 1 {
				return ErrRecoveryInProgress
			}
			run.owner = owner
			run.leaseExpiresAt = leaseExpiresAt
			return nil
		}

		res, err := conn.ExecContext(ctx, `
INSERT INTO ledger_reconciliation_runs (
    run_type, from_utc, to_utc, request_log_rows_scanned,
    missing_credit_rows_created, orphan_credit_rows_quarantined,
    buyer_equivalent_credits, provider_gross_credits,
    reconciliation_delta_credits, started_at_utc, finished_at_utc, status,
	    error, recovery_phase, recovery_orphan_cursor_ts_utc, recovery_orphan_cursor_id,
	    recovery_request_cursor_ts_utc, recovery_request_cursor_id,
	    recovery_lease_owner, recovery_lease_expires_at_utc, created_at_utc
) VALUES (?, ?, ?, 0, 0, 0, 0, 0, 0, ?, NULL, 'running', NULL,
	          'orphan', ?, 0, ?, 0, ?, ?, ?)`,
			in.Source, fromUTC, toUTC, now.Format(time.RFC3339Nano),
			fromUTC, fromUTC, owner, leaseExpires, now.Format(time.RFC3339Nano),
		)
		if err != nil {
			return err
		}
		run.id, err = res.LastInsertId()
		if err != nil {
			return err
		}
		run.owner = owner
		run.phase = "orphan"
		run.orphanCursor.tsUTC = fromUTC
		run.requestCursor.tsUTC = fromUTC
		run.leaseExpiresAt = leaseExpiresAt
		return nil
	})
	return run, in, err
}

func (s *Store) nextRecoveryIDs(ctx context.Context, table, timeColumn string, cursor recoveryCursor, in RecoverInput) ([]int64, recoveryCursor, bool, error) {
	index := ""
	switch table {
	case "ledger_request_credits":
		index = "idx_lrc_recovery_ts_id"
	case "request_log":
		index = "idx_request_log_recovery_ts_id"
	default:
		return nil, cursor, false, fmt.Errorf("unsupported recovery table %q", table)
	}
	if cursor.tsUTC == "" {
		cursor.tsUTC = sqliteTimeText(in.ScanFrom)
	} else if cursor.id == 0 {
		// A zero-ID cursor is a scan boundary (including legacy migration
		// state), not a selected row. Canonicalize that boundary once. Cursors
		// copied from selected rows must remain byte-exact so even malformed
		// historical timestamps advance lexically instead of being reselected.
		parsed, err := time.Parse(time.RFC3339Nano, cursor.tsUTC)
		if err != nil {
			return nil, cursor, false, fmt.Errorf("parse recovery cursor timestamp: %w", err)
		}
		cursor.tsUTC = sqliteTimeText(parsed)
	}
	query := `SELECT id, ` + timeColumn + ` FROM ` + table + ` INDEXED BY ` + index +
		` WHERE ` + sqliteTimeRange(timeColumn) + ` AND (` + timeColumn + `, id) > (?, ?) ORDER BY ` + timeColumn + `, id LIMIT ?`
	rows, err := s.reader().QueryContext(ctx, query, sqliteTimeText(in.ScanFrom), sqliteTimeText(in.ScanTo), cursor.tsUTC, cursor.id, recoverLedgerBatchRows+1)
	if err != nil {
		return nil, cursor, false, err
	}
	defer rows.Close()
	ids := make([]int64, 0, recoverLedgerBatchRows+1)
	cursors := make([]recoveryCursor, 0, recoverLedgerBatchRows+1)
	for rows.Next() {
		var next recoveryCursor
		if err := rows.Scan(&next.id, &next.tsUTC); err != nil {
			return nil, cursor, false, err
		}
		ids = append(ids, next.id)
		cursors = append(cursors, next)
	}
	if err := rows.Err(); err != nil {
		return nil, cursor, false, err
	}
	hasMore := len(ids) > recoverLedgerBatchRows
	if hasMore {
		ids = ids[:recoverLedgerBatchRows]
		cursors = cursors[:recoverLedgerBatchRows]
	}
	if len(cursors) > 0 {
		cursor = cursors[len(cursors)-1]
	}
	return ids, cursor, hasMore, nil
}

func recoveryIDClause(ids []int64) (string, []any) {
	if len(ids) == 0 {
		return "NULL", nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	return strings.Join(placeholders, ","), args
}

// orphanCandidatePredicateSQL bounds the orphan scan to one batch of
// credit ids. The unary + keeps the planner on the INTEGER PRIMARY KEY
// lookup of the id list: without statistics it otherwise picks
// idx_lrc_quarantine's quarantined = 0 prefix, which walks every credit
// that was never quarantined; on a large ledger one batch then outlasts
// recoverLedgerBatchBudget and fails the whole run.
func orphanCandidatePredicateSQL(clause string) string {
	return `
 WHERE +quarantined = 0
   AND settled = 0
   AND settlement_id IS NULL
   AND id IN (` + clause + `)
   AND NOT EXISTS (
       SELECT 1
         FROM request_log rl
         JOIN ledger_provider_identity_snapshots lpis
           ON lpis.request_id = rl.request_id
          AND lpis.provider_assigned_id = rl.provider_assigned_id
          AND lpis.attempt_n = ledger_request_credits.attempt_n
          AND lpis.provider_id = ledger_request_credits.provider_id
        WHERE rl.request_id = ledger_request_credits.request_id
          AND ` + requestLogAttemptOrdinalSQL("rl") + ` = ledger_request_credits.attempt_n
   )`
}

func (s *Store) findOrphanCandidatesReadOnly(ctx context.Context, ids []int64) ([]int64, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	tx, err := s.reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	clause, args := recoveryIDClause(ids)
	rows, err := tx.QueryContext(ctx, `SELECT id FROM ledger_request_credits`+orphanCandidatePredicateSQL(clause), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var candidates []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		candidates = append(candidates, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return candidates, nil
}

func (s *Store) recoverOrphanBatch(ctx context.Context, in RecoverInput, run recoveryRun, candidates []int64, next recoveryCursor, hasMore bool) (int64, time.Time, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: false})
	if err != nil {
		return 0, time.Time{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := verifyRecoveryLeaseTx(ctx, tx, run); err != nil {
		return 0, time.Time{}, err
	}
	now := time.Now().UTC()
	leaseExpiresAt := now.Add(recoverLedgerLeaseTTL)
	var affected int64
	if len(candidates) > 0 {
		clause, args := recoveryIDClause(candidates)
		updateArgs := []any{now.Format(time.RFC3339Nano)}
		updateArgs = append(updateArgs, args...)
		orphanRes, err := tx.ExecContext(ctx, `
UPDATE ledger_request_credits
   SET quarantined = 1,
       quarantine_reason = COALESCE(quarantine_reason, 'missing_request_log'),
       updated_at_utc = ?`+orphanCandidatePredicateSQL(clause), updateArgs...)
		if err != nil {
			return 0, time.Time{}, err
		}
		affected, err = orphanRes.RowsAffected()
		if err != nil {
			return 0, time.Time{}, err
		}
	}
	phase := "orphan"
	if !hasMore {
		phase = "request"
	}
	res, err := tx.ExecContext(ctx, `
UPDATE ledger_reconciliation_runs
   SET recovery_phase=?, recovery_orphan_cursor_ts_utc=?, recovery_orphan_cursor_id=?,
       orphan_credit_rows_quarantined=?, recovery_lease_expires_at_utc=?
 WHERE id=? AND recovery_lease_owner=? AND status='running'`,
		phase, next.tsUTC, next.id, run.stats.quarantined+affected,
		leaseExpiresAt.Format(time.RFC3339Nano), run.id, run.owner)
	if err != nil {
		return 0, time.Time{}, err
	}
	if err := requireRecoveryLeaseUpdate(res); err != nil {
		return 0, time.Time{}, err
	}
	if err := tx.Commit(); err != nil {
		return 0, time.Time{}, err
	}
	return affected, leaseExpiresAt, nil
}

type recoveryRequestRow struct {
	rlID                         int64
	tsText                       string
	requestID                    string
	accountID                    sql.NullString
	model                        string
	assignedID                   string
	prompt                       sql.NullInt64
	cached                       sql.NullInt64
	completion                   sql.NullInt64
	estimated                    sql.NullInt64
	status                       int
	stream                       int
	errorCode                    sql.NullString
	cacheQuarantineReason        sql.NullString
	retried                      int
	privacyMode                  string
	privacyOutcome               string
	positiveVerificationExcluded int
	rewardsExcluded              int
	attemptN                     int
}

// SPEC-002 v1.5.0 / issue #211 money-path defense-in-depth: the
// orphan-detection subquery and the `prior` / `same` counts scope by
// (account_id, request_id) using SQLite `IS` semantics so all three
// reconciliation sites (hotpath.go, this file, endpoints.go admin
// reconcile) compute the same attempt ordinal. Note that rl.request_id is
// coordinator-internal (server-minted UUID v4); the buyer-supplied collision
// class lives on external_request_id and is addressed by the composite
// (account_id, external_request_id) reconciliation key. NULL-account_id
// legacy rows cluster with NULL-account_id rows only — backwards-compatible
// with pre-v1.5.0 single-account behavior.
func queryRecoveryRequestRows(ctx context.Context, q settlementReceiptCreditSyncDB, ids []int64) ([]recoveryRequestRow, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	began := time.Now()
	var fetched int64 = -1
	defer func() { sqliteutil.ObserveSlowStep("ledger_recovery_request_rows", time.Since(began), fetched) }()
	clause, queryArgs := recoveryIDClause(ids)
	rows, err := q.QueryContext(ctx, `
SELECT rl.id, rl.ts_utc, rl.request_id, rl.account_id, rl.model, rl.provider_assigned_id,
       rl.prompt_tokens, rl.cached_prompt_tokens, rl.completion_tokens, rl.estimated_completion_tokens,
       rl.status, rl.stream, rl.error_code, rl.cache_quarantine_reason,
       rl.retried, rl.requested_privacy_mode, rl.effective_privacy_outcome,
       rl.positive_verification_excluded, rl.rewards_excluded,
       -- SPEC-002 v1.5.2 / SPEC-005 v0.3.3 (issue #168): prefer
       -- persisted rl.attempt_n when non-NULL; fall back to the
       -- v0.3.1 id-ASC derivation for legacy NULL rows during the
       -- rollout window. Both paths compute identical ordinals.
       `+requestLogAttemptOrdinalSQL("rl")+` AS attempt_n
  FROM request_log rl
	 WHERE rl.id IN (`+clause+`)
	   AND rl.provider_assigned_id IS NOT NULL
	   AND rl.status != 503
	 ORDER BY rl.ts_utc, rl.id`, queryArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]recoveryRequestRow, 0, len(ids))
	for rows.Next() {
		var r recoveryRequestRow
		if err := rows.Scan(
			&r.rlID, &r.tsText, &r.requestID, &r.accountID, &r.model, &r.assignedID,
			&r.prompt, &r.cached, &r.completion, &r.estimated,
			&r.status, &r.stream, &r.errorCode, &r.cacheQuarantineReason,
			&r.retried, &r.privacyMode, &r.privacyOutcome,
			&r.positiveVerificationExcluded, &r.rewardsExcluded, &r.attemptN,
		); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	fetched = int64(len(out))
	return out, nil
}

func recoveryInvalidUsageReason(row recoveryRequestRow) string {
	if invalidRecoveryToken(row.prompt) || invalidRecoveryEstimate(row.estimated) || invalidRecoveryCompletion(row.completion, row.estimated) {
		return "invalid_usage_tokens"
	}
	if invalidRecoveryCached(row.prompt, row.cached) {
		return "invalid_cached_prompt_tokens"
	}
	return ""
}

func lookupRecoveryProviderIdentityQueryer(ctx context.Context, q snapshotQueryer, row recoveryRequestRow) (string, sql.NullInt64, sql.NullInt64, sql.NullString, error) {
	defer observeRecoveryLookup("ledger_recovery_lookup_provider_identity", time.Now())
	var providerID string
	var identityConfigSnapshotID, providerReportedPrompt sql.NullInt64
	var identityRuntimeSource sql.NullString
	err := q.QueryRowContext(ctx, `
	SELECT provider_id, config_snapshot_id, provider_reported_prompt_tokens, runtime_source FROM ledger_provider_identity_snapshots
	 WHERE request_id = ? AND attempt_n = ? AND provider_assigned_id = ?
		 ORDER BY id DESC LIMIT 1`, row.requestID, row.attemptN, row.assignedID).Scan(&providerID, &identityConfigSnapshotID, &providerReportedPrompt, &identityRuntimeSource)
	return providerID, identityConfigSnapshotID, providerReportedPrompt, identityRuntimeSource, err
}

func resolveRecoverySnapshotQueryer(ctx context.Context, q snapshotQueryer, row recoveryRequestRow, ts time.Time, identityConfigSnapshotID sql.NullInt64) (int64, RewardsConfig, int64, int64, bool, error) {
	defer observeRecoveryLookup("ledger_recovery_lookup_config_snapshot", time.Now())
	// Use the caller's queryer — at MaxOpenConns(1), calling s.snapshotAt
	// (which uses s.db) while a tx pins the only connection would deadlock.
	// Issue #21 / ARCH-3.
	return resolveRecoverySnapshotFrom(ctx, queryerRecoverySnapshots{q: q}, row, ts, identityConfigSnapshotID)
}

// recoverySnapshotSource reads ledger_config_snapshots for
// resolveRecoverySnapshotFrom: directly per call (queryerRecoverySnapshots,
// the write path) or through the prefilter's per-batch cache.
type recoverySnapshotSource interface {
	snapshotByID(ctx context.Context, id int64) (RewardsConfig, int64, int64, error)
	snapshotAt(ctx context.Context, ts time.Time) (int64, RewardsConfig, int64, int64, error)
}

type queryerRecoverySnapshots struct{ q snapshotQueryer }

func (s queryerRecoverySnapshots) snapshotByID(ctx context.Context, id int64) (RewardsConfig, int64, int64, error) {
	return snapshotByIDQueryer(ctx, s.q, id)
}

func (s queryerRecoverySnapshots) snapshotAt(ctx context.Context, ts time.Time) (int64, RewardsConfig, int64, int64, error) {
	return snapshotAtQueryer(ctx, s.q, ts)
}

// resolveRecoverySnapshotFrom is the one snapshot-selection rule of the
// prefilter and the write path.
func resolveRecoverySnapshotFrom(ctx context.Context, src recoverySnapshotSource, row recoveryRequestRow, ts time.Time, identityConfigSnapshotID sql.NullInt64) (int64, RewardsConfig, int64, int64, bool, error) {
	cacheProvenanceRequired := row.cached.Valid && row.cached.Int64 > 0 && row.attemptN == 0
	if identityConfigSnapshotID.Valid {
		snapshotID := identityConfigSnapshotID.Int64
		rewards, multiplier, share, err := src.snapshotByID(ctx, snapshotID)
		return snapshotID, rewards, multiplier, share, cacheProvenanceRequired, err
	}
	if cacheProvenanceRequired {
		return 0, RewardsConfig{}, 0, 0, true, ErrNoSnapshot
	}
	snapshotID, rewards, multiplier, share, err := src.snapshotAt(ctx, ts)
	return snapshotID, rewards, multiplier, share, false, err
}

func buildRecoveryHotPathInput(row recoveryRequestRow, ts time.Time, providerID string, providerReportedPrompt sql.NullInt64, snapshotID int64, rewards RewardsConfig, rateEntry RateCardEntry, multiplier, share int64, settlementHash, settlementMode, settlementVersion string) (HotPathInput, BilledRow) {
	var pp, cachedP, cp, ep *int64
	if row.prompt.Valid {
		v := row.prompt.Int64
		pp = &v
	}
	reportedPP := pp
	if providerReportedPrompt.Valid {
		v := providerReportedPrompt.Int64
		reportedPP = &v
	}
	if row.cached.Valid && row.attemptN == 0 {
		v := row.cached.Int64
		cachedP = &v
	}
	if row.completion.Valid {
		v := row.completion.Int64
		cp = &v
	}
	if row.estimated.Valid {
		v := row.estimated.Int64
		ep = &v
	}
	input := HotPathInput{
		RequestID:                    row.requestID,
		AttemptN:                     row.attemptN,
		ProviderAssignedID:           row.assignedID,
		ProviderID:                   providerID,
		Model:                        row.model,
		Status:                       row.status,
		Stream:                       row.stream == 1,
		TSUtc:                        ts,
		PromptTokens:                 pp,
		ProviderReportedPromptTokens: reportedPP,
		CachedPromptTokens:           cachedP,
		CompletionTokens:             cp,
		EstimatedCompTokens:          ep,
		ErrorCode:                    row.errorCode.String,
		FaultFlag:                    FaultNone,
		ConfigSnapshotID:             snapshotID,
		RateEntry:                    rateEntry,
		RateCard:                     rewards.RateCard,
		MultiplierPPM:                multiplier,
		ProviderShareBps:             share,
		SettlementAccountScopeHash:   settlementHash,
		SettlementPolicyMode:         settlementMode,
		SettlementPolicyVersion:      settlementVersion,
		RequestedPrivacyMode:         row.privacyMode,
		EffectivePrivacyOutcome:      row.privacyOutcome,
		PositiveVerificationExcluded: row.positiveVerificationExcluded == 1,
		RewardsExcluded:              row.rewardsExcluded == 1,
	}
	result := ComputeCreditsWithCache(pp, cachedP, cp, ep, usageFor(row.errorCode.String, ep), FaultNone, input.RateEntry, multiplier, share)
	return input, result
}

// prefilterLedgerRequestBatch evaluates one request_log batch inside a
// read-only transaction and partitions it into verified-clean summary stats
// and dirty request_log IDs that require re-verification and mutation inside a
// write transaction. Clean rows carry point-in-time stats from the read-only
// snapshot (matching the prior per-batch commit semantics); dirty rows are
// re-queried and re-verified authoritatively inside recoverLedgerRequestBatch
// (so rows that become ineligible, e.g. status=503, are not credited, and
// rows already inserted concurrently are not duplicated). Missing provider
// identities, mismatches, and settled mismatch errors are always routed
// through dirtyIDs so the write path preserves exact quarantine/error
// semantics and TOCTOU safety.
//
// The per-row reads (provider identity, config snapshot, settlement route
// snapshot, existing credit and its evidence) are loaded for the whole batch
// up front (loadRecoveryPrefilterLookups) in the same read-only transaction,
// so a batch costs a fixed number of indexed queries instead of several per
// row. Anything the batch load cannot answer exactly routes the row to
// dirtyIDs.
func (s *Store) prefilterLedgerRequestBatch(ctx context.Context, in RecoverInput, ids []int64) (recoveryStats, []int64, error) {
	if len(ids) == 0 {
		return recoveryStats{}, nil, nil
	}
	tx, err := s.reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return recoveryStats{}, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	return s.prefilterLedgerRequestRows(ctx, tx, in, ids)
}

// prefilterLedgerRequestRows is prefilterLedgerRequestBatch inside the
// caller's read-only transaction q.
func (s *Store) prefilterLedgerRequestRows(ctx context.Context, q settlementReceiptCreditSyncDB, in RecoverInput, ids []int64) (recoveryStats, []int64, error) {
	rows, err := queryRecoveryRequestRows(ctx, q, ids)
	if err != nil {
		return recoveryStats{}, nil, err
	}
	lookups, err := loadRecoveryPrefilterLookups(ctx, q, rows)
	if err != nil {
		return recoveryStats{}, nil, err
	}
	var stats recoveryStats
	var dirtyIDs []int64
	for _, row := range rows {
		quarantineNoop := func() (bool, error) {
			mutable, err := hasMutableLedgerRowForRequestAttemptQueryer(ctx, q, row.requestID, row.attemptN, row.assignedID)
			if err != nil || mutable {
				return false, err
			}
			exists, err := ledgerRowExistsForRequestAttemptQueryer(ctx, q, row.requestID, row.attemptN, row.assignedID)
			if err != nil {
				return false, err
			}
			return exists, nil
		}
		ts, err := time.Parse(time.RFC3339Nano, row.tsText)
		if err != nil {
			noop, qErr := quarantineNoop()
			if qErr != nil {
				return recoveryStats{}, nil, qErr
			}
			if !noop {
				dirtyIDs = append(dirtyIDs, row.rlID)
				continue
			}
			stats.scanned++
			continue
		}
		if recoveryInvalidUsageReason(row) != "" {
			noop, qErr := quarantineNoop()
			if qErr != nil {
				return recoveryStats{}, nil, qErr
			}
			if !noop {
				dirtyIDs = append(dirtyIDs, row.rlID)
				continue
			}
			stats.scanned++
			continue
		}
		identity, found := lookups.identity(row)
		if !found {
			// Preserve existing insertQuarantineTx + quarantined++ semantics on
			// missing provider identity by deferring to the write path.
			dirtyIDs = append(dirtyIDs, row.rlID)
			continue
		}
		providerID, identityConfigSnapshotID, providerReportedPrompt := identity.providerID, identity.configSnapshotID, identity.reportedPrompt
		if row.cacheQuarantineReason.Valid && row.cacheQuarantineReason.String != "" {
			noop, qErr := quarantineNoop()
			if qErr != nil {
				return recoveryStats{}, nil, qErr
			}
			if !noop {
				dirtyIDs = append(dirtyIDs, row.rlID)
				continue
			}
			stats.scanned++
			continue
		}
		snapshotID, rewards, multiplier, share, _, err := resolveRecoverySnapshotFrom(ctx, lookups.snapshots, row, ts, identityConfigSnapshotID)
		if err != nil {
			if !errors.Is(err, ErrNoSnapshot) {
				return recoveryStats{}, nil, err
			}
			noop, qErr := quarantineNoop()
			if qErr != nil {
				return recoveryStats{}, nil, qErr
			}
			if !noop {
				dirtyIDs = append(dirtyIDs, row.rlID)
				continue
			}
			stats.scanned++
			continue
		}
		attemptID := SettlementReceiptIdentity{
			AccountScope: AccountScopeForSettlement(row.accountID.String),
			RequestID:    row.requestID,
			AttemptN:     int64(row.attemptN),
			ProviderID:   providerID,
		}
		settlementHash, settlementMode, settlementVersion, resolved := lookups.settlementPolicy(attemptID, row.accountID.String)
		if !resolved {
			dirtyIDs = append(dirtyIDs, row.rlID)
			continue
		}
		rateEntry := RateFor(rewards.RateCard, row.model)
		isPool := false
		if poolRoute, _, isPoolRoute := lookups.poolManifestRoute(ctx, q, attemptID); isPoolRoute || poolmanifest.IsPoolModelID(row.model) {
			isPool = true
			rateEntry = RateCardEntry{}
			if isPoolRoute {
				rateEntry, _ = poolRoute.PoolModelRateEntry()
				multiplier, share, snapshotID, _ = poolRoute.PoolModelEconomics()
			}
		}
		input, result := buildRecoveryHotPathInput(row, ts, providerID, providerReportedPrompt, snapshotID, rewards, rateEntry, multiplier, share, settlementHash, settlementMode, settlementVersion)
		input.PoolManifestRoute = isPool
		input.LongContextPrefillTiers = s.LongContextPrefillTiers()
		_, actualGross, expectedGross, exists, mismatch, settledMismatchErr, err := lookups.inspectExistingCredit(ctx, input, result)
		if errors.Is(err, errRecoveryPrefilterUnresolved) {
			dirtyIDs = append(dirtyIDs, row.rlID)
			continue
		}
		if err != nil {
			return recoveryStats{}, nil, err
		}
		// poolManifestBillable and recoveredLoopbackAttemptBillable only gate
		// creation of missing rows (!exists) in recoverLedgerRequestBatch;
		// existing credits take the early `if exists { ...; continue }` path.
		if !exists || mismatch || settledMismatchErr != nil {
			dirtyIDs = append(dirtyIDs, row.rlID)
			continue
		}
		stats.scanned++
		stats.buyerEquivalent += expectedGross
		stats.providerGross += actualGross
	}
	return stats, dirtyIDs, nil
}

func (s *Store) checkpointRecoveryRequestTx(ctx context.Context, run recoveryRun, pending recoveryStats, next recoveryCursor, hasMore bool) (time.Time, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: false})
	if err != nil {
		return time.Time{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := verifyRecoveryLeaseTx(ctx, tx, run); err != nil {
		return time.Time{}, err
	}
	nowTime := time.Now().UTC()
	now := nowTime.Format(time.RFC3339Nano)
	cumulative := run.stats.add(pending)
	leaseExpiresAt := nowTime.Add(recoverLedgerLeaseTTL)
	phase, status := "request", "running"
	var finishedAt, leaseOwner, leaseExpires any = nil, run.owner, leaseExpiresAt.Format(time.RFC3339Nano)
	if !hasMore {
		phase, status = "complete", "complete"
		finishedAt = now
		leaseOwner, leaseExpires = nil, nil
	}
	res, err := tx.ExecContext(ctx, `
UPDATE ledger_reconciliation_runs
   SET request_log_rows_scanned = ?,
       missing_credit_rows_created = ?,
       orphan_credit_rows_quarantined = ?,
       buyer_equivalent_credits = ?,
       provider_gross_credits = ?,
       reconciliation_delta_credits = ?,
       recovery_request_cursor_ts_utc = ?, recovery_request_cursor_id = ?,
       recovery_phase = ?, status = ?,
       finished_at_utc = ?, recovery_lease_owner = ?, recovery_lease_expires_at_utc = ?
 WHERE id = ? AND recovery_lease_owner = ? AND status = 'running'`,
		cumulative.scanned,
		cumulative.created,
		cumulative.quarantined,
		cumulative.buyerEquivalent,
		cumulative.providerGross,
		cumulative.providerGross-cumulative.buyerEquivalent,
		next.tsUTC, next.id, phase, status, finishedAt, leaseOwner, leaseExpires, run.id, run.owner,
	)
	if err != nil {
		return time.Time{}, err
	}
	if err := requireRecoveryLeaseUpdate(res); err != nil {
		return time.Time{}, err
	}
	if err := tx.Commit(); err != nil {
		return time.Time{}, err
	}
	return leaseExpiresAt, nil
}

func (s *Store) recoverLedgerRequestBatch(ctx context.Context, in RecoverInput, ids []int64, next recoveryCursor, poolAttested map[SettlementReceiptIdentity]recoveryPoolAttestation, run recoveryRun, pending recoveryStats, hasMore bool) (recoveryStats, time.Time, error) {
	// SPEC-022-R012.3 and the R006 label are decided before the transaction
	// opens: the durable pool authority reads this same database.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: false})
	if err != nil {
		return recoveryStats{}, time.Time{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := verifyRecoveryLeaseTx(ctx, tx, run); err != nil {
		return recoveryStats{}, time.Time{}, err
	}
	nowTime := time.Now().UTC()
	now := nowTime.Format(time.RFC3339Nano)
	requestRows, err := queryRecoveryRequestRows(ctx, tx, ids)
	if err != nil {
		return recoveryStats{}, time.Time{}, err
	}
	scanned, created, quarantined := int64(0), int64(0), int64(0)
	buyerEquivalent, providerGross := int64(0), int64(0)
	for _, row := range requestRows {
		scanned++
		ts, err := time.Parse(time.RFC3339Nano, row.tsText)
		if err != nil {
			// Unparseable ts_utc must not select a rate-card snapshot from
			// wall-clock now — that is nondeterministic across recovery runs.
			affected, qErr := quarantineExistingLedgerForRequestAttemptTx(ctx, tx, row.requestID, row.attemptN, row.assignedID, "unparseable_ts_utc", now)
			if qErr != nil {
				return recoveryStats{}, time.Time{}, qErr
			}
			if affected == 0 {
				exists, existsErr := ledgerRowExistsForRequestAttemptQueryer(ctx, tx, row.requestID, row.attemptN, row.assignedID)
				if existsErr != nil {
					return recoveryStats{}, time.Time{}, existsErr
				}
				if !exists {
					if insErr := insertQuarantineTx(ctx, tx, row.requestID, row.attemptN, unresolvedProviderID(row.assignedID), row.assignedID, time.Unix(0, 0).UTC(), row.model, row.status, row.stream == 1, nil, nil, nil, row.errorCode.String, in.Source, "unparseable_ts_utc", now); insErr != nil {
						return recoveryStats{}, time.Time{}, insErr
					}
					quarantined++
				}
			}
			quarantined += affected
			continue
		}
		invalidReason := recoveryInvalidUsageReason(row)
		if invalidReason != "" {
			affected, err := quarantineExistingLedgerForRequestAttemptTx(ctx, tx, row.requestID, row.attemptN, row.assignedID, invalidReason, now)
			if err != nil {
				return recoveryStats{}, time.Time{}, err
			}
			if affected == 0 {
				exists, err := ledgerRowExistsForRequestAttemptQueryer(ctx, tx, row.requestID, row.attemptN, row.assignedID)
				if err != nil {
					return recoveryStats{}, time.Time{}, err
				}
				if !exists {
					if err := insertQuarantineTx(ctx, tx, row.requestID, row.attemptN, unresolvedProviderID(row.assignedID), row.assignedID, ts, row.model, row.status, row.stream == 1, nil, nil, nil, row.errorCode.String, in.Source, invalidReason, now); err != nil {
						return recoveryStats{}, time.Time{}, err
					}
					quarantined++
				}
			}
			quarantined += affected
			continue
		}
		// SPEC-005 v0.3.3 / SPEC-002 v1.5.2 (issue #168) quarantine
		// rule: with persisted monotonic attempt_n (or its byte-
		// identical id-ASC fallback for legacy NULL rows), row 3+
		// receives a stable distinct ordinal and is credited normally.
		// The v0.3.1 "attemptN > 1 || sameRequestCount > 2" trigger is
		// removed. The only remaining quarantine class is
		// attempt_n == 1 with retried == 0 — legitimate-retry-
		// without-explicit-marker that cannot be safely
		// distinguished from a buggy duplicate INSERT.
		ambiguousAttempt := row.attemptN == 1 && row.retried == 0
		providerID, identityConfigSnapshotID, providerReportedPrompt, identityRuntimeSource, err := lookupRecoveryProviderIdentityQueryer(ctx, tx, row)
		if err != nil {
			reason := "missing_provider_identity"
			if ambiguousAttempt {
				reason = "ambiguous_attempt_n"
			}
			if err := insertQuarantineTx(ctx, tx, row.requestID, row.attemptN, unresolvedProviderID(row.assignedID), row.assignedID, ts, row.model, row.status, row.stream == 1, ppFromNull(row.prompt), cpFromNull(row.completion), intPtrFromNull(row.estimated), row.errorCode.String, in.Source, reason, now); err != nil {
				return recoveryStats{}, time.Time{}, err
			}
			quarantined++
			continue
		}
		if row.cacheQuarantineReason.Valid && row.cacheQuarantineReason.String != "" {
			affected, err := quarantineExistingLedgerForRequestAttemptTx(ctx, tx, row.requestID, row.attemptN, row.assignedID, row.cacheQuarantineReason.String, now)
			if err != nil {
				return recoveryStats{}, time.Time{}, err
			}
			if affected == 0 {
				exists, err := ledgerRowExistsForRequestAttemptQueryer(ctx, tx, row.requestID, row.attemptN, row.assignedID)
				if err != nil {
					return recoveryStats{}, time.Time{}, err
				}
				if !exists {
					if err := insertQuarantineTx(ctx, tx, row.requestID, row.attemptN, providerID, row.assignedID, ts, row.model, row.status, row.stream == 1, ppFromNull(row.prompt), cpFromNull(row.completion), intPtrFromNull(row.estimated), row.errorCode.String, in.Source, row.cacheQuarantineReason.String, now); err != nil {
						return recoveryStats{}, time.Time{}, err
					}
					quarantined++
				}
			}
			quarantined += affected
			continue
		}
		snapshotID, rewards, multiplier, share, cacheProvenanceRequired, err := resolveRecoverySnapshotQueryer(ctx, tx, row, ts, identityConfigSnapshotID)
		if err != nil {
			reason := "missing_config_snapshot"
			if cacheProvenanceRequired {
				reason = "missing_cache_config_snapshot"
			}
			affected, quarantineErr := quarantineExistingLedgerForRequestAttemptTx(ctx, tx, row.requestID, row.attemptN, row.assignedID, reason, now)
			if quarantineErr != nil {
				return recoveryStats{}, time.Time{}, quarantineErr
			}
			if affected == 0 {
				exists, existsErr := ledgerRowExistsForRequestAttemptQueryer(ctx, tx, row.requestID, row.attemptN, row.assignedID)
				if existsErr != nil {
					return recoveryStats{}, time.Time{}, existsErr
				}
				if !exists {
					if err := insertQuarantineTx(ctx, tx, row.requestID, row.attemptN, providerID, row.assignedID, ts, row.model, row.status, row.stream == 1, ppFromNull(row.prompt), cpFromNull(row.completion), intPtrFromNull(row.estimated), row.errorCode.String, in.Source, reason, now); err != nil {
						return recoveryStats{}, time.Time{}, err
					}
					quarantined++
				}
			}
			quarantined += affected
			continue
		}
		settlementHash, settlementMode, settlementVersion, err := recoveredSettlementPolicyTx(ctx, tx, row.requestID, row.attemptN, providerID, row.accountID.String)
		if err != nil {
			return recoveryStats{}, time.Time{}, err
		}
		// SPEC-005-R015 / SPEC-022-R013: a pool-model attempt is priced only
		// from its route snapshot's signed entry rates (never RateFor or the
		// default row) and is billable only behind the pre-read pool_manifest
		// decision whose fence still holds in this transaction.
		attemptID := SettlementReceiptIdentity{
			AccountScope: AccountScopeForSettlement(row.accountID.String),
			RequestID:    row.requestID,
			AttemptN:     int64(row.attemptN),
			ProviderID:   providerID,
		}
		rateEntry := RateFor(rewards.RateCard, row.model)
		isPool := false
		poolManifestBillable := true
		// fenceHeld records that this transaction already read the pool
		// fence for the attempt, so the loopback rule below does not read it
		// again (one fence read per attempt in the writer transaction).
		fenceHeld := false
		if poolRoute, poolRouteHash, isPoolRoute := recoveredPoolManifestRouteQueryer(ctx, tx, attemptID); isPoolRoute || poolmanifest.IsPoolModelID(row.model) {
			isPool = true
			poolManifestBillable = false
			rateEntry = RateCardEntry{}
			if isPoolRoute {
				rateEntry, _ = poolRoute.PoolModelRateEntry()
				// SPEC-005-R015: the multiplier, share, and config
				// generation frozen at dispatch, never a later snapshot.
				multiplier, share, snapshotID, _ = poolRoute.PoolModelEconomics()
				if verified, ok := poolAttested[attemptID]; ok && verified.routeHash == poolRouteHash && verified.poolManifest {
					poolManifestBillable = s.poolAttestationFenceHolds(ctx, tx, &verified.fence)
					fenceHeld = poolManifestBillable
				}
			}
		}
		input, result := buildRecoveryHotPathInput(row, ts, providerID, providerReportedPrompt, snapshotID, rewards, rateEntry, multiplier, share, settlementHash, settlementMode, settlementVersion)
		input.PoolManifestRoute = isPool
		input.LongContextPrefillTiers = s.LongContextPrefillTiers()
		// SPEC-005 v0.3.3 / SPEC-002 v1.5.2 (issue #168): the v0.3.1
		// "attemptN > 1 unconditionally quarantines" branch is removed.
		// With persisted monotonic attempt_n (or its byte-identical
		// id-ASC fallback for legacy NULL rows), row 3+ has a stable
		// distinct ordinal and is credited normally. The ambiguousAttempt
		// flag above already captures the remaining quarantine class
		// (attempt_n==1 with retried==0) and was applied earlier in the
		// branch that resolved provider identity.
		actualGross, expectedGross, exists, mismatch, err := reconcileExistingCreditTx(ctx, tx, input, result, now)
		if err != nil {
			return recoveryStats{}, time.Time{}, err
		}
		if exists {
			buyerEquivalent += expectedGross
			providerGross += actualGross
			if mismatch {
				quarantined++
			}
			continue
		}
		if ambiguousAttempt {
			if err := insertQuarantineTx(ctx, tx, row.requestID, row.attemptN, providerID, row.assignedID, ts, row.model, row.status, row.stream == 1, input.PromptTokens, input.CompletionTokens, input.EstimatedCompTokens, row.errorCode.String, in.Source, "ambiguous_attempt_n", now); err != nil {
				return recoveryStats{}, time.Time{}, err
			}
			quarantined++
			continue
		}
		if !poolManifestBillable {
			if _, err := insertRequestCreditTx(ctx, tx, input, zeroCredits(result), in.Source, now, true, PoolManifestRouteNotSettlementEligible); err != nil {
				return recoveryStats{}, time.Time{}, err
			}
			quarantined++
			continue
		}
		// The hot path's SPEC-047-R003(iv) / SPEC-022-R012 loopback rule
		// holds for a re-created row too: never a byte-estimated credit.
		if !s.recoveredLoopbackAttemptBillable(ctx, tx, identityRuntimeSource, attemptID, input.PromptTokens, input.ProviderReportedPromptTokens, input.CompletionTokens, poolAttested, fenceHeld) {
			if _, err := insertRequestCreditTx(ctx, tx, input, zeroCredits(result), in.Source, now, true, LoopbackRuntimeNotSettlementEligible); err != nil {
				return recoveryStats{}, time.Time{}, err
			}
			quarantined++
			continue
		}
		if !isPool && row.accountID.Valid && strings.TrimSpace(row.accountID.String) != "" {
			if mp, ok, err := s.memberPricingTx(ctx, tx, strings.TrimSpace(row.accountID.String), NormalizeModelKey(row.model), ts); err != nil {
				return recoveryStats{}, time.Time{}, err
			} else if ok {
				if chosenRate, chosenMult, applied, _ := applyMemberPricing(input.RateEntry, input.MultiplierPPM, mp); applied {
					input.RateEntry = chosenRate
					input.MultiplierPPM = chosenMult
					input.MemberPricingApplied = true
					input.PrefillMultiplierPPM = globalMultiplierDenom
					if input.PromptTokens != nil && len(input.LongContextPrefillTiers) > 0 {
						if mult := ResolveLongContextPrefillMultiplierPPM(*input.PromptTokens, input.LongContextPrefillTiers); mult > globalMultiplierDenom {
							input.PrefillMultiplierPPM = mult
							input.RateEntry = ApplyLongContextPrefillTier(input.RateEntry, *input.PromptTokens, input.LongContextPrefillTiers)
						}
					}
					result = ComputeCreditsWithCache(input.PromptTokens, input.CachedPromptTokens, input.CompletionTokens, input.EstimatedCompTokens, usageFor(row.errorCode.String, input.EstimatedCompTokens), FaultNone, input.RateEntry, input.MultiplierPPM, share)
				}
			}
		}
		id, err := insertRequestCreditTx(ctx, tx, input, result, in.Source, now, false, "")
		if err != nil {
			return recoveryStats{}, time.Time{}, err
		}
		if err := insertOperatorCreditTx(ctx, tx, id, input, result, now); err != nil {
			return recoveryStats{}, time.Time{}, err
		}
		reason, err := s.syncVerifiedReceiptLedgerCreditForAttemptTx(ctx, tx, row.requestID, int64(row.attemptN), providerID)
		if err != nil {
			return recoveryStats{}, time.Time{}, err
		}
		created++
		if reason == "" {
			buyerEquivalent += result.GrossCredits
			providerGross += result.GrossCredits
		} else {
			quarantined++
		}
	}
	stats := recoveryStats{
		scanned:         scanned,
		created:         created,
		quarantined:     quarantined,
		buyerEquivalent: buyerEquivalent,
		providerGross:   providerGross,
	}
	cumulative := run.stats.add(pending).add(stats)
	leaseExpiresAt := nowTime.Add(recoverLedgerLeaseTTL)
	phase, status := "request", "running"
	var finishedAt, leaseOwner, leaseExpires any = nil, run.owner, leaseExpiresAt.Format(time.RFC3339Nano)
	if !hasMore {
		phase, status = "complete", "complete"
		finishedAt = now
		leaseOwner, leaseExpires = nil, nil
	}
	res, err := tx.ExecContext(ctx, `
UPDATE ledger_reconciliation_runs
   SET request_log_rows_scanned = ?,
       missing_credit_rows_created = ?,
       orphan_credit_rows_quarantined = ?,
       buyer_equivalent_credits = ?,
       provider_gross_credits = ?,
       reconciliation_delta_credits = ?,
       recovery_request_cursor_ts_utc = ?, recovery_request_cursor_id = ?,
       recovery_phase = ?, status = ?,
       finished_at_utc = ?, recovery_lease_owner = ?, recovery_lease_expires_at_utc = ?
 WHERE id = ? AND recovery_lease_owner = ? AND status = 'running'`,
		cumulative.scanned,
		cumulative.created,
		cumulative.quarantined,
		cumulative.buyerEquivalent,
		cumulative.providerGross,
		cumulative.providerGross-cumulative.buyerEquivalent,
		next.tsUTC, next.id, phase, status, finishedAt, leaseOwner, leaseExpires, run.id, run.owner,
	)
	if err != nil {
		return recoveryStats{}, time.Time{}, err
	}
	if err := requireRecoveryLeaseUpdate(res); err != nil {
		return recoveryStats{}, time.Time{}, err
	}
	if err := tx.Commit(); err != nil {
		return recoveryStats{}, time.Time{}, err
	}
	return stats, leaseExpiresAt, nil
}

func verifyRecoveryLeaseTx(ctx context.Context, tx *sql.Tx, run recoveryRun) error {
	var owner, status string
	if err := tx.QueryRowContext(ctx, `
SELECT COALESCE(recovery_lease_owner, ''), status
  FROM ledger_reconciliation_runs
	WHERE id=?
	  AND recovery_lease_expires_at_utc IS NOT NULL
	  AND julianday(recovery_lease_expires_at_utc) > julianday(?)`, run.id, sqliteTimeText(time.Now().UTC())).Scan(&owner, &status); err != nil {
		if err == sql.ErrNoRows {
			return ErrRecoveryInProgress
		}
		return err
	}
	if owner != run.owner || status != "running" {
		return ErrRecoveryInProgress
	}
	return nil
}

func requireRecoveryLeaseUpdate(res sql.Result) error {
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrRecoveryInProgress
	}
	return nil
}

// recoveredLoopbackAttemptBillable applies the hot path's loopback rule to a
// ledger row recovery re-creates, failing closed on every unknown:
//   - a recorded native runtime ("" or mlx_cache) is billable as before;
//   - a recorded loopback runtime is billable only with the runtime's reported
//     prompt and completion tokens, when recoveryPoolAttestedRoutes verified
//     SPEC-022-R012.3 and the R006 label for this attempt before the
//     transaction and the route snapshot read here is still that digest;
//   - anything else, including a row written before runtime_source existed
//     (NULL) and an unrecognised runtime, is never billable.
func (s *Store) recoveredLoopbackAttemptBillable(ctx context.Context, tx *sql.Tx, runtimeSource sql.NullString, id SettlementReceiptIdentity, prompt, reportedPrompt, completion *int64, poolAttested map[SettlementReceiptIdentity]recoveryPoolAttestation, fenceHeld bool) bool {
	if !runtimeSource.Valid {
		return false
	}
	if IsNativeRuntimeSource(runtimeSource.String) {
		return true
	}
	if !IsLoopbackRuntimeSource(runtimeSource.String) || prompt == nil || completion == nil {
		return false
	}
	if verified, ok := poolAttested[id]; ok {
		route, routeHash, err := loadSettlementRouteSnapshotConn(ctx, tx, id)
		if err != nil || routeHash != verified.routeHash || route.RuntimeSource != runtimeSource.String {
			return false
		}
		// Loopback usage is billable only behind a bound receipt, which the
		// recorder evidences as a pool_operator_attested attempt output.
		if !poolAttestedAttemptOutputRecorded(ctx, tx, id) {
			return false
		}
		// The pool state the pre-read decided on must still hold inside this
		// transaction (already read for a pool_manifest route).
		return fenceHeld || s.poolAttestationFenceHolds(ctx, tx, &verified.fence)
	}
	if IsVerifiedNVIDIALoopbackRuntimeSource(runtimeSource.String) {
		return verifiedNVIDIALoopbackRecoverableTx(ctx, tx, id, runtimeSource.String, prompt, reportedPrompt, completion)
	}
	return false
}

func verifiedNVIDIALoopbackRecoverableTx(ctx context.Context, tx *sql.Tx, id SettlementReceiptIdentity, runtimeSource string, prompt, reportedPrompt, completion *int64) bool {
	route, _, err := loadSettlementRouteSnapshotConn(ctx, tx, id)
	if err != nil {
		return false
	}
	if route.RouteSnapshotMode != RouteSnapshotModeEnforce ||
		route.PoolID != "" ||
		route.RuntimeSource != "" ||
		!VerifiedNVIDIALoopbackRuntimeAllowsAlgorithm(runtimeSource, route.ExpectedCatalogModelHashAlgorithm) ||
		route.ArtifactID == "" ||
		route.ArtifactHashAlgorithm != route.ExpectedCatalogModelHashAlgorithm ||
		route.ArtifactFeedSHA256 == "" ||
		route.ArtifactFeedSignerKeyID == "" ||
		route.ArtifactCandidateCatalogSHA256 == "" {
		return false
	}
	var verdictClosed int
	var verdictOutcome string
	err = tx.QueryRowContext(ctx, `
SELECT closed, settlement_outcome
  FROM settlement_receipt_verdicts
 WHERE account_scope_hash = ? AND request_id = ? AND attempt_n = ? AND provider_id = ?`,
		SettlementAccountScopeHash(id.AccountScope), id.RequestID, id.AttemptN, id.ProviderID,
	).Scan(&verdictClosed, &verdictOutcome)
	if err != nil && err != sql.ErrNoRows {
		return false
	}
	if err == nil && verdictClosed == 1 && verdictOutcome != SettlementOutcomeVerified && verdictOutcome != SettlementOutcomeZeroSettled {
		return false
	}
	var usageJSON, usageSource string
	err = tx.QueryRowContext(ctx, `
SELECT usage_canonical_json, usage_source
  FROM settlement_attempt_outputs
 WHERE account_scope = ? AND request_id = ? AND attempt_n = ? AND provider_id = ?`,
		id.AccountScope, id.RequestID, id.AttemptN, id.ProviderID,
	).Scan(&usageJSON, &usageSource)
	if err == sql.ErrNoRows {
		err = tx.QueryRowContext(ctx, `
SELECT usage_canonical_json, usage_source
  FROM settlement_attempt_output_journal
 WHERE account_scope = ? AND request_id = ? AND attempt_n = ? AND provider_id = ?`,
			id.AccountScope, id.RequestID, id.AttemptN, id.ProviderID,
		).Scan(&usageJSON, &usageSource)
	}
	if err != nil || usageSource != UsageSourceCoordinatorObserved {
		return false
	}
	var usage settlementUsageV04
	if err := json.Unmarshal([]byte(usageJSON), &usage); err != nil {
		return false
	}
	wantPrompt := *prompt
	if reportedPrompt != nil {
		wantPrompt = *reportedPrompt
	}
	return (usage.ObservedInputTokens == wantPrompt || usage.ObservedInputTokens == *prompt) &&
		usage.ObservedOutputTokens == *completion
}

// recoveryPoolAttestation is one pre-read pool_operator_attested decision:
// the route snapshot digest and the pool fence it was made against.
type recoveryPoolAttestation struct {
	routeHash string
	fence     PoolAttestationFence
	// poolManifest is set when the route is a verified SPEC-022-R013
	// pool_manifest route (native, or loopback and attested).
	poolManifest bool
}

// recoveredPoolManifestRouteQueryer loads an attempt's route snapshot through q
// and reports whether it is a pool_manifest route. A missing or unreadable
// snapshot is not one (the pool/ model-id rule still fails it closed).
func recoveredPoolManifestRouteQueryer(ctx context.Context, q settlementReceiptCreditSyncDB, id SettlementReceiptIdentity) (RouteSnapshot, string, bool) {
	defer observeRecoveryLookup("ledger_recovery_lookup_pool_route", time.Now())
	route, routeHash, err := loadSettlementRouteSnapshotConn(ctx, q, id)
	if err != nil || !route.PoolManifestSourced() {
		return RouteSnapshot{}, "", false
	}
	return route, routeHash, true
}

// recoveryPoolAttestedRoutes finds, outside any transaction, the loopback
// attempts in one bounded recovery batch that have no ledger row and whose route
// snapshot satisfies SPEC-022-R012: every R-12.1 member for the recorded
// runtime, enforce mode, the durable pool authority (R-12.3), and a verified
// R006 label against the settlement-time pool view. It returns the snapshot
// digest each was verified against. Any attempt that cannot be verified is
// left out, so recovery zero-bills it.
func (s *Store) recoveryPoolAttestedRoutes(ctx context.Context, ids []int64) (map[SettlementReceiptIdentity]recoveryPoolAttestation, error) {
	clause, args := recoveryIDClause(ids)
	rows, err := s.db.QueryContext(ctx, `
SELECT DISTINCT COALESCE(rl.account_id, ''), lpis.request_id, lpis.attempt_n, lpis.provider_id, lpis.runtime_source
  FROM ledger_provider_identity_snapshots lpis
  JOIN request_log rl
    ON rl.request_id = lpis.request_id
   AND rl.provider_assigned_id = lpis.provider_assigned_id
	 WHERE rl.id IN (`+clause+`)
	   AND lpis.runtime_source IN ('ollama_loopback','lmstudio_loopback','llamacpp_loopback','openai_compatible_loopback','mlxlm_loopback','omlx_loopback','tensorfold_loopback','vllm_loopback','sglang_loopback')
   AND NOT EXISTS (
       SELECT 1 FROM ledger_request_credits lrc
        WHERE lrc.request_id = lpis.request_id
          AND lrc.attempt_n = lpis.attempt_n
          AND lrc.provider_id = lpis.provider_id
	   )`, args...)
	if err != nil {
		return nil, err
	}
	type candidate struct {
		id            SettlementReceiptIdentity
		runtimeSource string
	}
	var candidates []candidate
	for rows.Next() {
		var accountID string
		var c candidate
		if err := rows.Scan(&accountID, &c.id.RequestID, &c.id.AttemptN, &c.id.ProviderID, &c.runtimeSource); err != nil {
			_ = rows.Close()
			return nil, err
		}
		c.id.AccountScope = AccountScopeForSettlement(accountID)
		candidates = append(candidates, c)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	verified := make(map[SettlementReceiptIdentity]recoveryPoolAttestation, len(candidates))
	for _, c := range candidates {
		var route RouteSnapshot
		var routeHash string
		if err := sqliteutil.TransactObserved(ctx, s.db, "ledger_recovery", s.sqliteMetric, func(ctx context.Context, conn *sql.Conn) error {
			var err error
			route, routeHash, err = loadSettlementRouteSnapshotConn(ctx, conn, c.id)
			return err
		}); err != nil {
			continue
		}
		if route.RuntimeSource != c.runtimeSource || route.RouteSnapshotMode != RouteSnapshotModeEnforce || !poolOperatorAttestationSnapshotComplete(route) {
			continue
		}
		if !poolAttestedAttemptOutputRecorded(ctx, s.db, c.id) {
			continue
		}
		// The fence pins the route-time claim; the ledger transaction
		// re-evaluates it against the durable revocation records.
		fence, ok := s.PoolAttestationFenceFor(ctx, route)
		if !ok || !PoolAttestationFenceMatchesRoute(fence, route) {
			continue
		}
		if err := s.PoolOperatorAttestationEligible(ctx, route); err != nil {
			continue
		}
		if !PoolOperatorAttestedLabelVerified(route, routeHash, s.settlementPoolLabels(route.PoolID, routeHash)) {
			continue
		}
		verified[c.id] = recoveryPoolAttestation{routeHash: routeHash, fence: *fence, poolManifest: route.PoolManifestSourced()}
	}
	if err := s.recoveryNativePoolManifestRoutes(ctx, ids, verified); err != nil {
		return nil, err
	}
	return verified, nil
}

// recoveryNativePoolManifestRoutes pre-reads, outside any transaction, the
// natively served (mlx_cache) pool attempts in the window that have no
// ledger row and verifies each SPEC-022-R013 pool_manifest route against the
// durable pool records and the settlement-time label. Unverified attempts
// are left out and recovery zero-bills them.
func (s *Store) recoveryNativePoolManifestRoutes(ctx context.Context, ids []int64, verified map[SettlementReceiptIdentity]recoveryPoolAttestation) error {
	clause, args := recoveryIDClause(ids)
	rows, err := s.db.QueryContext(ctx, `
SELECT DISTINCT srs.account_scope, srs.request_id, srs.attempt_n, srs.provider_id
  FROM settlement_route_snapshots srs
  JOIN ledger_provider_identity_snapshots lpis
    ON lpis.request_id = srs.request_id
   AND lpis.attempt_n = srs.attempt_n
   AND lpis.provider_id = srs.provider_id
  JOIN request_log rl
    ON rl.request_id = lpis.request_id
   AND rl.provider_assigned_id = lpis.provider_assigned_id
	 WHERE rl.id IN (`+clause+`)
   AND srs.pool_id IS NOT NULL
   AND COALESCE(lpis.runtime_source, '') IN ('', 'mlx_cache')
   AND NOT EXISTS (
       SELECT 1 FROM ledger_request_credits lrc
        WHERE lrc.request_id = srs.request_id
          AND lrc.attempt_n = srs.attempt_n
          AND lrc.provider_id = srs.provider_id
	   )`, args...)
	if err != nil {
		return err
	}
	var candidates []SettlementReceiptIdentity
	for rows.Next() {
		var id SettlementReceiptIdentity
		if err := rows.Scan(&id.AccountScope, &id.RequestID, &id.AttemptN, &id.ProviderID); err != nil {
			_ = rows.Close()
			return err
		}
		candidates = append(candidates, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	for _, id := range candidates {
		var route RouteSnapshot
		var routeHash string
		if err := sqliteutil.TransactObserved(ctx, s.db, "ledger_recovery", s.sqliteMetric, func(ctx context.Context, conn *sql.Conn) error {
			var err error
			route, routeHash, err = loadSettlementRouteSnapshotConn(ctx, conn, id)
			return err
		}); err != nil {
			continue
		}
		if !route.PoolManifestSourced() || route.RuntimeSource != "" {
			continue
		}
		fence, ok := s.PoolAttestationFenceFor(ctx, route)
		if !ok || !PoolAttestationFenceMatchesRoute(fence, route) {
			continue
		}
		if err := s.PoolManifestRouteEligible(ctx, route); err != nil {
			continue
		}
		if !PoolOperatorAttestedLabelVerified(route, routeHash, s.settlementPoolLabels(route.PoolID, routeHash)) {
			continue
		}
		verified[id] = recoveryPoolAttestation{routeHash: routeHash, fence: *fence, poolManifest: true}
	}
	return nil
}

func (s *Store) StartStartupScan(ctx context.Context, cfg SettlementConfig, now time.Time) error {
	to := now.UTC().Add(-time.Duration(cfg.RecoveryGraceSeconds) * time.Second)
	from := to.Add(-time.Duration(cfg.StartupReconcileWindowHours) * time.Hour)
	return s.RecoverLedger(ctx, RecoverInput{ScanFrom: from, ScanTo: to, Source: "startup_scan"})
}

func recoveredSettlementPolicyTx(ctx context.Context, q snapshotQueryer, requestID string, attemptN int, providerID, accountID string) (string, string, string, error) {
	defer observeRecoveryLookup("ledger_recovery_lookup_settlement_policy", time.Now())
	var accountScope, mode, version string
	err := q.QueryRowContext(ctx, `
SELECT account_scope, route_snapshot_mode, route_snapshot_policy_version
  FROM settlement_route_snapshots
 WHERE account_scope = ?
   AND request_id = ? AND attempt_n = ? AND provider_id = ?
 ORDER BY id DESC
 LIMIT 1`, AccountScopeForSettlement(accountID), requestID, attemptN, providerID).Scan(&accountScope, &mode, &version)
	if err != nil && err != sql.ErrNoRows {
		return "", "", "", err
	}
	hash, policyMode, policyVersion := settlementPolicyFromRoute(err == nil, accountScope, mode, version, accountID)
	return hash, policyMode, policyVersion, nil
}

// settlementPolicyFromRoute maps an attempt's settlement route snapshot
// columns (found false: it has none) to its settlement policy, for
// recoveredSettlementPolicyTx and the prefilter's batch.
func settlementPolicyFromRoute(found bool, accountScope, mode, version, accountID string) (string, string, string) {
	if found {
		return SettlementAccountScopeHash(accountScope), settlementPolicyModeOrLegacy(mode), version
	}
	return SettlementAccountScopeHashForAccountID(accountID), "legacy", ""
}

func (s *Store) StartNightlyReconcile(ctx context.Context, cfg SettlementConfig) {
	s.SetSettlementConfig(cfg)
	go func() {
		for {
			now := time.Now().UTC()
			next := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
			timer := time.NewTimer(time.Until(next))
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
				cfg := s.SettlementConfig(cfg)
				if !cfg.JobEnabled {
					continue
				}
				to := time.Now().UTC().Add(-time.Duration(cfg.RecoveryGraceSeconds) * time.Second)
				from := to.AddDate(0, 0, -cfg.NightlyReconcileWindowDays)
				if err := s.RecoverLedger(ctx, RecoverInput{ScanFrom: from, ScanTo: to, Source: "nightly_reconcile"}); err != nil {
					logBillingJobError("nightly_reconcile", err, from, to)
				}
			}
		}
	}()
}

func insertQuarantineTx(ctx context.Context, tx *sql.Tx, requestID string, attemptN int, providerID, assignedID string, ts time.Time, model string, status int, stream bool, promptTokens, completionTokens, estimatedCompletionTokens *int64, errorCode, source, reason, now string) error {
	usage := usageFor(errorCode, estimatedCompletionTokens)
	fault := FaultNone
	if usage == UsageNullError {
		fault = FaultNullUsageError
	}
	_, err := tx.ExecContext(ctx, `
INSERT OR IGNORE INTO ledger_request_credits (
    request_id, attempt_n, provider_id, provider_assigned_id, ts_utc, model,
    status, stream, prompt_tokens, completion_tokens, estimated_completion_tokens,
    usage_source, prompt_rate_per_mtok, completion_rate_per_mtok,
    global_multiplier_ppm, gross_credits, provider_share_bps, provider_credits,
    fault_flag, recovery_source, created_at_utc, quarantined, quarantine_reason
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, 0, 0, 0, 0, ?, ?, ?, 1, ?)`,
		requestID,
		attemptN,
		providerID,
		nullString(assignedID),
		sqliteTimeText(ts),
		model,
		status,
		boolInt(stream),
		nullInt64(promptTokens),
		nullInt64(completionTokens),
		nullInt64(estimatedCompletionTokens),
		usage,
		fault,
		source,
		now,
		reason,
	)
	return err
}

func reconcileExistingCreditTx(ctx context.Context, tx *sql.Tx, input HotPathInput, expected BilledRow, now string) (int64, int64, bool, bool, error) {
	id, gross, expectedGross, exists, mismatch, settledMismatchErr, err := inspectExistingCreditQueryer(ctx, tx, input, expected)
	if err != nil {
		return 0, 0, exists, false, err
	}
	if settledMismatchErr != nil {
		return gross, expectedGross, true, false, settledMismatchErr
	}
	if mismatch {
		if _, err := tx.ExecContext(ctx, `
UPDATE ledger_request_credits
   SET quarantined = 1,
       quarantine_reason = COALESCE(quarantine_reason, 'reconciliation_mismatch'),
       updated_at_utc = ?
 WHERE id = ?`, now, id); err != nil {
			return 0, 0, true, false, err
		}
	}
	return gross, expectedGross, exists, mismatch, nil
}

// existingCreditRow is the ledger_request_credits row an existing-credit
// inspection compares against; scanDest lists its columns in the order the
// existing-credit SELECTs return them.
type existingCreditRow struct {
	id, gross, providerCredits int64
	usageSource                string
	cached, estimated          sql.NullInt64
	promptRate, completionRate int64
	multiplier, share          int64
	faultFlag                  string
	quarantined, settled       int
	settlementID               sql.NullInt64
	policyMode                 string
	memberApplied              int
	rowCacheRate               sql.NullInt64
	prefillMultPPM             int64
}

func (r *existingCreditRow) scanDest() []any {
	return []any{&r.id, &r.gross, &r.providerCredits, &r.usageSource, &r.cached, &r.estimated, &r.promptRate, &r.completionRate, &r.multiplier, &r.share, &r.faultFlag, &r.quarantined, &r.settled, &r.settlementID, &r.policyMode, &r.memberApplied, &r.rowCacheRate, &r.prefillMultPPM}
}

// existingCreditEvidence answers the further reads an existing-credit
// inspection makes about one credit: directly per call
// (queryerCreditEvidence, the write path) or from the prefilter's batch.
type existingCreditEvidence interface {
	operatorCredits(ctx context.Context, requestCreditID int64) (sql.NullInt64, int64, error)
	receiptUsage(ctx context.Context, requestCreditID int64) (string, bool, error)
	evidenceArchived(ctx context.Context, requestCreditID int64) (bool, error)
}

type queryerCreditEvidence struct{ q snapshotQueryer }

func (e queryerCreditEvidence) operatorCredits(ctx context.Context, requestCreditID int64) (sql.NullInt64, int64, error) {
	var operatorCredits sql.NullInt64
	var operatorRows int64
	err := e.q.QueryRowContext(ctx, `SELECT COALESCE(SUM(operator_credits), 0), COUNT(*) FROM ledger_operator_credits WHERE request_credit_id = ?`, requestCreditID).Scan(&operatorCredits, &operatorRows)
	return operatorCredits, operatorRows, err
}

func (e queryerCreditEvidence) receiptUsage(ctx context.Context, requestCreditID int64) (string, bool, error) {
	return queryVerifiedReceiptUsage(ctx, e.q, requestCreditID)
}

func (e queryerCreditEvidence) evidenceArchived(ctx context.Context, requestCreditID int64) (bool, error) {
	return creditEvidenceArchivedTx(ctx, e.q, requestCreditID)
}

func inspectExistingCreditQueryer(ctx context.Context, q snapshotQueryer, input HotPathInput, expected BilledRow) (int64, int64, int64, bool, bool, error, error) {
	defer observeRecoveryLookup("ledger_recovery_lookup_existing_credit", time.Now())
	var row existingCreditRow
	err := q.QueryRowContext(ctx, `
SELECT id, gross_credits, provider_credits, usage_source, cached_prompt_tokens, estimated_completion_tokens,
       prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm,
       provider_share_bps, fault_flag, quarantined, settled, settlement_id,
       COALESCE(settlement_policy_mode, 'legacy'),
       COALESCE(member_pricing_applied, 0),
       prompt_cache_hit_rate_per_mtok,
       COALESCE(prefill_multiplier_ppm, 1000000)
  FROM ledger_request_credits
 WHERE request_id = ? AND attempt_n = ? AND provider_id = ?
 LIMIT 1`, input.RequestID, input.AttemptN, input.ProviderID).Scan(row.scanDest()...)
	if err == sql.ErrNoRows {
		return 0, 0, 0, false, false, nil, nil
	}
	if err != nil {
		return 0, 0, 0, false, false, nil, err
	}
	return inspectExistingCreditRow(ctx, queryerCreditEvidence{q: q}, row, input, expected)
}

// inspectExistingCreditRow is the one existing-credit comparison of the
// prefilter and the write path, given the credit row and its evidence.
func inspectExistingCreditRow(ctx context.Context, ev existingCreditEvidence, row existingCreditRow, input HotPathInput, expected BilledRow) (int64, int64, int64, bool, bool, error, error) {
	id, gross, providerCredits, promptRate, completionRate, multiplier, share := row.id, row.gross, row.providerCredits, row.promptRate, row.completionRate, row.multiplier, row.share
	usageSource, faultFlag, policyMode := row.usageSource, row.faultFlag, row.policyMode
	cached, estimated := row.cached, row.estimated
	quarantined, settled, memberApplied := row.quarantined, row.settled, row.memberApplied
	settlementID, rowCacheRate := row.settlementID, row.rowCacheRate
	prefillMultPPM := row.prefillMultPPM
	if quarantined == 1 {
		return id, 0, 0, true, false, nil, nil
	}
	isMemberRow := memberApplied == 1 && !input.PoolManifestRoute && !poolmanifest.IsPoolModelID(input.Model)
	summaryExpected := expected
	rowRecomputed := expected
	recomputeRateEntry := input.RateEntry
	recomputeMultiplier := input.MultiplierPPM
	var receiptMemberRate *RateCardEntry
	usesCachedDiscount := cached.Valid && cached.Int64 > 0
	if isMemberRow {
		recomputeRateEntry = RateCardEntry{
			PromptCreditsPerMtok:     promptRate,
			CompletionCreditsPerMtok: completionRate,
		}
		if rowCacheRate.Valid {
			recomputeRateEntry.SetPromptCacheHitCreditsPerMtok(rowCacheRate.Int64)
		}
		recomputeMultiplier = multiplier
		receiptMemberRate = &recomputeRateEntry
	} else if !usesCachedDiscount {
		recomputeRateEntry = RateCardEntry{
			PromptCreditsPerMtok:     promptRate,
			CompletionCreditsPerMtok: completionRate,
		}
	}
	allowByteEstimated := usageSource == UsageByteEstimated && input.CompletionTokens == nil && estimated.Valid
	if allowByteEstimated {
		if isMemberRow {
			summaryExpected = ComputeCreditsWithCache(input.PromptTokens, input.CachedPromptTokens, input.CompletionTokens, intPtrFromNull(estimated), usageSource, faultFlag, recomputeRateEntry, recomputeMultiplier, input.ProviderShareBps)
			expected = summaryExpected
		} else {
			summaryExpected = ComputeCreditsWithCache(input.PromptTokens, input.CachedPromptTokens, input.CompletionTokens, intPtrFromNull(estimated), usageSource, faultFlag, input.RateEntry, input.MultiplierPPM, input.ProviderShareBps)
		}
		rowRecomputed = ComputeCreditsWithCache(input.PromptTokens, input.CachedPromptTokens, input.CompletionTokens, intPtrFromNull(estimated), usageSource, faultFlag, recomputeRateEntry, recomputeMultiplier, input.ProviderShareBps)
	} else {
		rowRecomputed = ComputeCreditsWithCache(input.PromptTokens, input.CachedPromptTokens, input.CompletionTokens, input.EstimatedCompTokens, usageSource, faultFlag, recomputeRateEntry, recomputeMultiplier, input.ProviderShareBps)
		if isMemberRow {
			summaryExpected = rowRecomputed
			expected = rowRecomputed
		}
	}
	operatorCredits, operatorRows, err := ev.operatorCredits(ctx, id)
	if err != nil {
		return id, 0, 0, true, false, nil, err
	}
	contractMismatch := memberContractMismatch(input, isMemberRow, usesCachedDiscount, promptRate, completionRate, multiplier, share, prefillMultPPM, rowCacheRate)
	usageJSON, hasUsage, err := ev.receiptUsage(ctx, id)
	if err != nil {
		return id, 0, 0, true, false, nil, err
	}
	receiptExpected, hasVerifiedReceipt, err := verifiedReceiptExpectedFromUsage(usageJSON, hasUsage, input, cached, estimated, promptRate, completionRate, multiplier, share, faultFlag, receiptMemberRate)
	if err != nil {
		return id, 0, 0, true, false, nil, err
	}
	if !hasVerifiedReceipt && (settled == 1 || settlementID.Valid || policyMode == RouteSnapshotModeEnforce) {
		archived, err := ev.evidenceArchived(ctx, id)
		if err != nil {
			return id, 0, 0, true, false, nil, err
		}
		if archived {
			// SPEC-022 R-15.6: retention archived this credit's
			// receipt-bound evidence; the ledger row stands and the archive
			// is its rederivation source (R-15.7). Since v0.4.5 that holds
			// for an unsettled enforce credit too, whose money columns are
			// immutable once tombstoned. Other unsettled credits never
			// depended on evidence and reconcile from request_log as before.
			return id, gross, gross, true, false, nil, nil
		}
	}
	if hasVerifiedReceipt {
		summaryExpected = receiptExpected
		rowRecomputed = receiptExpected
		expected = receiptExpected
		contractMismatch = memberContractMismatch(input, isMemberRow, usesCachedDiscount, promptRate, completionRate, multiplier, share, prefillMultPPM, rowCacheRate)
	} else if faultFlag == FaultBreakerQualifying {
		// request_log does not persist breaker qualification. Existing hot-path
		// credits do, so recovery must preserve that ledger-side fault contract
		// instead of comparing it to the request-log-only FaultNone default.
		summaryExpected = rowRecomputed
		expected = rowRecomputed
	}
	if allowByteEstimated {
		contractMismatch = contractMismatch || usageSource != UsageByteEstimated || invalidBillableTokenCount(estimated.Int64)
	} else {
		contractMismatch = contractMismatch || usageSource != expected.UsageSource || faultFlag != expected.FaultFlag
	}
	mismatch := rowRecomputed.GrossCredits != gross ||
		rowRecomputed.ProviderCredits != providerCredits ||
		rowRecomputed.FaultFlag != faultFlag ||
		!nullInt64MatchesPtr(cached, input.CachedPromptTokens) ||
		contractMismatch ||
		operatorRows != 1 ||
		providerCredits+operatorCredits.Int64 != gross
	if mismatch && (settled == 1 || settlementID.Valid) {
		return id, gross, summaryExpected.GrossCredits, true, false, fmt.Errorf("ledger mismatch on settled credit request_id=%s attempt_n=%d provider_id=%s", input.RequestID, input.AttemptN, input.ProviderID), nil
	}
	return id, gross, summaryExpected.GrossCredits, true, mismatch, nil, nil
}

func creditEvidenceArchivedTx(ctx context.Context, q snapshotQueryer, requestCreditID int64) (bool, error) {
	var n int
	// A never-payable marker (R-15.13) counts too: its row is frozen.
	err := q.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM settlement_evidence_archived_credits WHERE request_credit_id = ?) + (SELECT COUNT(*) FROM settlement_evidence_archived_unpayable_credits WHERE request_credit_id = ?)`, requestCreditID, requestCreditID).Scan(&n)
	return n > 0, err
}

func memberRateBoundsMatch(
	baseRate RateCardEntry,
	snapshotMultiplier, snapshotShare int64,
	prefillMultPPM int64,
	promptRate, completionRate, rowMultiplier, rowShare int64,
	rowCacheRate sql.NullInt64,
) bool {
	if rowShare != snapshotShare || rowMultiplier != globalMultiplierDenom || !rowCacheRate.Valid || prefillMultPPM < globalMultiplierDenom {
		return false
	}
	basePrompt := scaleRateByMultiplierPPM(baseRate.PromptCreditsPerMtok, snapshotMultiplier)
	baseCompletion := scaleRateByMultiplierPPM(baseRate.CompletionCreditsPerMtok, snapshotMultiplier)
	baseCache := scaleRateByMultiplierPPM(baseRate.EffectivePromptCacheHitCreditsPerMtok(), snapshotMultiplier)
	maxPrompt, maxCache := basePrompt, baseCache
	if prefillMultPPM > globalMultiplierDenom {
		num, ok := checkedMul(basePrompt, prefillMultPPM)
		if !ok {
			return false
		}
		maxPrompt = RoundHalfEven(num, globalMultiplierDenom)
		if baseCache > 0 {
			cNum, ok := checkedMul(baseCache, prefillMultPPM)
			if !ok {
				return false
			}
			scaledCache := RoundHalfEven(cNum, globalMultiplierDenom)
			if scaledCache > maxPrompt {
				scaledCache = maxPrompt
			}
			maxCache = scaledCache
		}
	}
	if promptRate <= 0 || promptRate > maxPrompt || completionRate <= 0 || completionRate > baseCompletion {
		return false
	}
	if rowCacheRate.Int64 < 0 || rowCacheRate.Int64 > min(maxCache, promptRate) {
		return false
	}
	if baseCache > 0 && rowCacheRate.Int64 == 0 {
		return false
	}
	return true
}

func memberContractMismatch(input HotPathInput, isMemberRow, usesCachedDiscount bool, promptRate, completionRate, multiplier, share, prefillMultPPM int64, rowCacheRate sql.NullInt64) bool {
	if isMemberRow {
		return !memberRateBoundsMatch(input.RateEntry, input.MultiplierPPM, input.ProviderShareBps, prefillMultPPM, promptRate, completionRate, multiplier, share, rowCacheRate)
	}
	if share != input.ProviderShareBps || multiplier != input.MultiplierPPM {
		return true
	}
	if usesCachedDiscount {
		return promptRate != input.RateEntry.PromptCreditsPerMtok || completionRate != input.RateEntry.CompletionCreditsPerMtok
	}
	return !recoveryRateContractMatches(input, promptRate, completionRate)
}

// verifiedReceiptExpectedCreditTx preserves the *sql.Tx signature used by
// relay_blind_settlement_money_test.go while sharing the queryer helper.
func verifiedReceiptExpectedCreditTx(ctx context.Context, tx *sql.Tx, requestCreditID int64, input HotPathInput, cached, ceiling sql.NullInt64, promptRate, completionRate, multiplier, share int64, faultFlag string, memberRate *RateCardEntry) (BilledRow, bool, error) {
	return verifiedReceiptExpectedCreditQueryer(ctx, tx, requestCreditID, input, cached, ceiling, promptRate, completionRate, multiplier, share, faultFlag, memberRate)
}

// verifiedReceiptExpectedCreditQueryer is the credit the verified-receipt sync
// produced for a row. ceiling is the row's stored completion estimate: the
// sync (and a SPEC-005 §7.5b ceiling restatement) keeps it only when it
// clamped or the row is a zero-credit breaker fault, so re-pricing against it reproduces the stored credit.
func verifiedReceiptExpectedCreditQueryer(ctx context.Context, q snapshotQueryer, requestCreditID int64, input HotPathInput, cached, ceiling sql.NullInt64, promptRate, completionRate, multiplier, share int64, faultFlag string, memberRate *RateCardEntry) (BilledRow, bool, error) {
	usageJSON, ok, err := queryVerifiedReceiptUsage(ctx, q, requestCreditID)
	if err != nil {
		return BilledRow{}, false, err
	}
	return verifiedReceiptExpectedFromUsage(usageJSON, ok, input, cached, ceiling, promptRate, completionRate, multiplier, share, faultFlag, memberRate)
}

// queryVerifiedReceiptUsage reads the receipt-bound usage of one credit; ok
// is false when the credit has none.
func queryVerifiedReceiptUsage(ctx context.Context, q snapshotQueryer, requestCreditID int64) (string, bool, error) {
	var usageJSON string
	err := q.QueryRowContext(ctx, `
SELECT sao.usage_canonical_json
  FROM ledger_request_credits lrc
  JOIN settlement_receipt_verdicts srv
    ON srv.account_scope_hash = lrc.settlement_account_scope_hash
   AND srv.request_id = lrc.request_id
   AND srv.attempt_n = lrc.attempt_n
   AND srv.provider_id = lrc.provider_id
   AND srv.route_snapshot_mode = 'enforce'
   AND srv.route_snapshot_policy_version = lrc.settlement_policy_version
   AND srv.closed = 1
  JOIN settlement_route_snapshots srs
    ON srs.request_id = lrc.request_id
   AND srs.attempt_n = lrc.attempt_n
   AND srs.provider_id = lrc.provider_id
   AND srs.route_snapshot_digest = srv.route_snapshot_digest
   AND srs.route_snapshot_mode = 'enforce'
   AND srs.route_snapshot_policy_version = lrc.settlement_policy_version
  JOIN settlement_attempt_outputs sao
    ON sao.account_scope = srs.account_scope
   AND sao.request_id = srs.request_id
   AND sao.attempt_n = srs.attempt_n
   AND sao.provider_id = srs.provider_id
   AND sao.overlapping_or_duplicate = 0
 WHERE lrc.id = ?
   AND `+payableSettlementOutcomeSQL("srv", "srs")+`
   AND lrc.settlement_policy_mode = 'enforce'
   AND lrc.settlement_account_scope_hash IS NOT NULL
   AND lrc.settlement_policy_version IS NOT NULL
 LIMIT 1`, requestCreditID).Scan(&usageJSON)
	if err != nil {
		if err == sql.ErrNoRows {
			return "", false, nil
		}
		return "", false, err
	}
	return usageJSON, true, nil
}

// verifiedReceiptExpectedFromUsage prices the receipt-bound usage usageJSON
// (ok false: the credit has none) as verifiedReceiptExpectedCreditQueryer
// documents.
func verifiedReceiptExpectedFromUsage(usageJSON string, ok bool, input HotPathInput, cached, ceiling sql.NullInt64, promptRate, completionRate, multiplier, share int64, faultFlag string, memberRate *RateCardEntry) (BilledRow, bool, error) {
	if !ok {
		return BilledRow{}, false, nil
	}
	var usage settlementUsageV04
	if err := json.Unmarshal([]byte(usageJSON), &usage); err != nil {
		return BilledRow{}, false, fmt.Errorf("decode settlement receipt-bound usage: %w", err)
	}
	chargedPrompt := usage.BillableInputTokens
	if input.PromptTokens != nil && chargedPrompt > *input.PromptTokens {
		chargedPrompt = *input.PromptTokens
	}
	completion := usage.BillableOutputTokens
	rateEntry := RateCardEntry{PromptCreditsPerMtok: promptRate, CompletionCreditsPerMtok: completionRate}
	var cachedPrompt *int64
	if cached.Valid && cached.Int64 > 0 {
		if cached.Int64 > chargedPrompt {
			return BilledRow{}, false, nil
		}
		cachedPrompt = &cached.Int64
		if memberRate != nil {
			rateEntry = *memberRate
		} else {
			rateEntry = input.RateEntry
		}
	}
	return ComputeCreditsWithCache(&chargedPrompt, cachedPrompt, &completion, intPtrFromNull(ceiling), UsageProviderReported, faultFlag, rateEntry, multiplier, share), true, nil
}

func recoveryRateContractMatches(input HotPathInput, promptRate, completionRate int64) bool {
	if rateEntryMatches(input.RateEntry, promptRate, completionRate) {
		return true
	}
	return recoveryLegacyDefaultRateMatches(input, promptRate, completionRate)
}

// recoveryLegacyDefaultRateCutoffUTC bounds the served-alias/default-rate
// compatibility carve-out to rows created before the catalog-alias resolver
// rollout. Read-only Pearl evidence on 2026-08-05 showed the affected
// mlx-community Llama rows ended at 05:11Z; the origin/main resolver commit
// followed at 05:21Z.
var recoveryLegacyDefaultRateCutoffUTC = time.Date(2026, 8, 5, 5, 21, 11, 0, time.UTC)

// The `default` rate those pre-cutoff rows were billed at. It is fixed here
// because the live `default` row moves with later releases (the 2026-11-30
// market reprice set it to the rule-8 minimum), and a pre-cutoff receipt must
// keep matching the rate it was actually billed at.
const (
	recoveryLegacyDefaultPromptCreditsPerMtok     int64 = 500000
	recoveryLegacyDefaultCompletionCreditsPerMtok int64 = 1000000
)

func recoveryLegacyDefaultRateMatches(input HotPathInput, promptRate, completionRate int64) bool {
	if input.RateCard == nil {
		return false
	}
	if !input.TSUtc.Before(recoveryLegacyDefaultRateCutoffUTC) {
		return false
	}
	if !legacyServedAliasDefaultFallbackModel(input.Model) {
		return false
	}
	if _, ok := input.RateCard[input.Model]; ok {
		return false
	}
	lowerModel := strings.ToLower(strings.TrimSpace(input.Model))
	if _, ok := input.RateCard[lowerModel]; ok {
		return false
	}
	normalizedModel := NormalizeModelKey(input.Model)
	if normalizedModel != "" {
		if _, ok := input.RateCard[normalizedModel]; ok {
			return false
		}
	}
	return promptRate == recoveryLegacyDefaultPromptCreditsPerMtok &&
		completionRate == recoveryLegacyDefaultCompletionCreditsPerMtok
}

func legacyServedAliasDefaultFallbackModel(model string) bool {
	key := strings.ToLower(strings.TrimSpace(model))
	namespace := ""
	if slash := strings.IndexByte(key, '/'); slash >= 0 {
		namespace = key[:slash]
		key = key[slash+1:]
	}
	for _, suffix := range []string{"-mxfp4-q8", "-4bit", "-8bit"} {
		key = strings.TrimSuffix(key, suffix)
	}
	return namespace == "mlx-community" && strings.HasPrefix(key, "llama-")
}

func rateEntryMatches(entry RateCardEntry, promptRate, completionRate int64) bool {
	return entry.PromptCreditsPerMtok == promptRate &&
		entry.CompletionCreditsPerMtok == completionRate
}

// requestAttemptMatchPredicateSQL is the single WHERE predicate shared by
// ledgerRowExistsForRequestAttemptQueryer,
// hasMutableLedgerRowForRequestAttemptQueryer, and
// quarantineExistingLedgerForRequestAttemptTx so pre-filter no-op checks and
// write-path quarantine updates can never drift.
const requestAttemptMatchPredicateSQL = `request_id = ?
   AND attempt_n = ?
   AND (
       provider_assigned_id = ?
       OR provider_id IN (
           SELECT provider_id
             FROM ledger_provider_identity_snapshots
            WHERE request_id = ?
              AND attempt_n = ?
              AND provider_assigned_id = ?
       )
   )`

func ledgerRowExistsForRequestAttemptQueryer(ctx context.Context, q snapshotQueryer, requestID string, attemptN int, assignedID string) (bool, error) {
	defer observeRecoveryLookup("ledger_recovery_lookup_ledger_row_exists", time.Now())
	var exists int
	err := q.QueryRowContext(ctx, `
SELECT EXISTS(
    SELECT 1
      FROM ledger_request_credits
     WHERE `+requestAttemptMatchPredicateSQL+`
)`, requestID, attemptN, assignedID, requestID, attemptN, assignedID).Scan(&exists)
	if err != nil {
		return false, err
	}
	return exists == 1, nil
}

// hasMutableLedgerRowForRequestAttemptQueryer: the unary + keeps the planner
// on the (request_id, attempt_n) key instead of idx_lrc_quarantine's
// quarantined = 0 prefix, as in quarantineExistingLedgerForRequestAttemptTx.
func hasMutableLedgerRowForRequestAttemptQueryer(ctx context.Context, q snapshotQueryer, requestID string, attemptN int, assignedID string) (bool, error) {
	var exists int
	err := q.QueryRowContext(ctx, `
SELECT EXISTS(
    SELECT 1
      FROM ledger_request_credits
     WHERE +quarantined = 0
       AND settled = 0
       AND settlement_id IS NULL
       AND `+requestAttemptMatchPredicateSQL+`
)`, requestID, attemptN, assignedID, requestID, attemptN, assignedID).Scan(&exists)
	if err != nil {
		return false, err
	}
	return exists == 1, nil
}

// quarantineExistingLedgerForRequestAttemptTx runs inside the recovery write
// transaction. The unary + keeps the planner off idx_lrc_quarantine, whose
// quarantined = 0 prefix matches nearly every credit when there are no
// statistics; the (request_id, attempt_n) key bounds the update.
func quarantineExistingLedgerForRequestAttemptTx(ctx context.Context, tx *sql.Tx, requestID string, attemptN int, assignedID, reason, now string) (int64, error) {
	res, err := tx.ExecContext(ctx, `
UPDATE ledger_request_credits
   SET quarantined = 1,
       quarantine_reason = COALESCE(quarantine_reason, ?),
       updated_at_utc = ?
 WHERE +quarantined = 0
   AND settled = 0
   AND settlement_id IS NULL
   AND `+requestAttemptMatchPredicateSQL, reason, now, requestID, attemptN, assignedID, requestID, attemptN, assignedID)
	if err != nil {
		return 0, err
	}
	affected, _ := res.RowsAffected()
	return affected, nil
}

func invalidRecoveryToken(v sql.NullInt64) bool {
	return v.Valid && invalidBillableTokenCount(v.Int64)
}

func invalidRecoveryEstimate(v sql.NullInt64) bool {
	return v.Valid && invalidBillableTokenCount(v.Int64)
}

func invalidRecoveryCompletion(completion, estimated sql.NullInt64) bool {
	if !completion.Valid {
		return false
	}
	if completion.Int64 < 0 {
		return true
	}
	if completion.Int64 <= maxBillableTokens {
		return false
	}
	return !estimated.Valid || invalidRecoveryEstimate(estimated)
}

func invalidRecoveryCached(prompt, cached sql.NullInt64) bool {
	if !cached.Valid {
		return false
	}
	if invalidBillableTokenCount(cached.Int64) {
		return true
	}
	return cached.Int64 > 0 && (!prompt.Valid || cached.Int64 > prompt.Int64)
}

func intPtrFromNull(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	out := v.Int64
	return &out
}

func nullInt64MatchesPtr(v sql.NullInt64, p *int64) bool {
	if !v.Valid {
		return p == nil
	}
	return p != nil && v.Int64 == *p
}

func unresolvedProviderID(assignedID string) string {
	if assignedID == "" {
		return "__unresolved__"
	}
	return "__unresolved__:" + assignedID
}

func ppFromNull(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	out := v.Int64
	return &out
}

func cpFromNull(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	out := v.Int64
	return &out
}
