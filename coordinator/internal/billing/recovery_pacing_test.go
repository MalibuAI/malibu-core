package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/augstar/macprovider-coordinator/internal/sqliteutil"
)

func TestRecoverLedgerCleanBatchesSkipWriteTransactionsAndCheckpoint(t *testing.T) {
	ctx := context.Background()
	reqStore, store := newRequestAndBillingStores(t)
	rowCount := 4*recoverLedgerBatchRows + 3
	in := seedCleanRecoveryFixture(t, reqStore, store, rowCount)

	origYield := recoverLedgerBatchYield
	origCheckpoint := recoverLedgerCheckpointBatches
	recoverLedgerBatchYield = 0
	recoverLedgerCheckpointBatches = 2
	t.Cleanup(func() {
		recoverLedgerBatchYield = origYield
		recoverLedgerCheckpointBatches = origCheckpoint
		recoverLedgerBeforeWriteTxForTest = nil
	})

	type writeCall struct {
		phase          string
		checkpointOnly bool
	}
	var calls []writeCall
	recoverLedgerBeforeWriteTxForTest = func(phase string, checkpointOnly bool) error {
		calls = append(calls, writeCall{phase: phase, checkpointOnly: checkpointOnly})
		return nil
	}

	if err := store.RecoverLedger(ctx, in); err != nil {
		t.Fatalf("RecoverLedger: %v", err)
	}

	mutating := map[string]int{}
	checkpoints := map[string]int{}
	for _, c := range calls {
		if c.checkpointOnly {
			checkpoints[c.phase]++
		} else {
			mutating[c.phase]++
		}
	}
	if mutating["orphan"] != 0 || mutating["request"] != 0 {
		t.Fatalf("unexpected mutating write transactions on clean window: %+v", mutating)
	}
	// 5 batches per phase with checkpoint every 2 batches => batches 2, 4, 5 checkpoint = 3.
	for _, phase := range []string{"orphan", "request"} {
		if checkpoints[phase] != 3 {
			t.Fatalf("%s checkpoint-only write tx count=%d want 3 (all calls=%+v)", phase, checkpoints[phase], calls)
		}
	}

	var status, phase string
	var scanned, created, quarantined, buyerEq, providerGross, delta int64
	if err := store.db.QueryRow(`
SELECT status, recovery_phase, request_log_rows_scanned, missing_credit_rows_created,
       orphan_credit_rows_quarantined, buyer_equivalent_credits, provider_gross_credits,
       reconciliation_delta_credits
  FROM ledger_reconciliation_runs
 ORDER BY id DESC LIMIT 1`).Scan(&status, &phase, &scanned, &created, &quarantined, &buyerEq, &providerGross, &delta); err != nil {
		t.Fatal(err)
	}
	if status != "complete" || phase != "complete" {
		t.Fatalf("run status=%q phase=%q want complete/complete", status, phase)
	}
	if scanned != int64(rowCount) || created != 0 || quarantined != 0 {
		t.Fatalf("stats scanned=%d created=%d quarantined=%d want %d/0/0", scanned, created, quarantined, rowCount)
	}
	wantGross := scalar(t, store.db, `SELECT COALESCE(SUM(gross_credits), 0) FROM ledger_request_credits`)
	if buyerEq != wantGross || providerGross != wantGross || delta != 0 || wantGross <= 0 {
		t.Fatalf("gross stats buyer=%d provider=%d delta=%d want=%d (>0)", buyerEq, providerGross, delta, wantGross)
	}
}

func TestRecoverLedgerCleanBatchesUseReadDBForPreFilter(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "reconcile-ro.db")
	reqStore, err := requestlog.OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reqStore.Close() })
	store, err := NewStore(reqStore.DB())
	if err != nil {
		t.Fatal(err)
	}
	readDB, err := sql.Open("sqlite", sqliteutil.ReadOnlyDSN(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	readDB.SetMaxOpenConns(2)
	t.Cleanup(func() { _ = readDB.Close() })
	store.SetReadDB(readDB)

	in := seedCleanRecoveryFixture(t, reqStore, store, recoverLedgerBatchRows+2)

	origYield := recoverLedgerBatchYield
	recoverLedgerBatchYield = 0
	t.Cleanup(func() {
		recoverLedgerBatchYield = origYield
		recoverLedgerBeforeWriteTxForTest = nil
	})
	mutating := 0
	recoverLedgerBeforeWriteTxForTest = func(_ string, checkpointOnly bool) error {
		if !checkpointOnly {
			mutating++
		}
		return nil
	}
	if err := store.RecoverLedger(ctx, in); err != nil {
		t.Fatalf("RecoverLedger with readDB: %v", err)
	}
	if mutating != 0 {
		t.Fatalf("mutating write txs=%d want 0", mutating)
	}
	if got := scalar(t, store.db, `SELECT request_log_rows_scanned FROM ledger_reconciliation_runs ORDER BY id DESC LIMIT 1`); got != int64(recoverLedgerBatchRows+2) {
		t.Fatalf("scanned=%d want %d", got, recoverLedgerBatchRows+2)
	}
}

func TestRecoverLedgerOrphanPreFilterTOCTOUAvoidsFalseQuarantine(t *testing.T) {
	ctx := context.Background()
	reqStore, store := newRequestAndBillingStores(t)
	input, row := testHotPathInput(t, store)
	stamp := time.Unix(7200, 0).UTC()
	row.RequestID = "orphan-toctou-req"
	row.ProviderAssignedID = "orphan-toctou-assigned"
	row.TSUtc = stamp
	input.RequestID = row.RequestID
	input.ProviderAssignedID = row.ProviderAssignedID
	input.TSUtc = stamp
	// Seed only the valid credit row (without request_log/identity snapshot)
	// so the read-only pre-filter identifies it as an orphan.
	insertValidLedgerCreditForTest(t, ctx, store, input)

	origYield := recoverLedgerBatchYield
	recoverLedgerBatchYield = 0
	t.Cleanup(func() {
		recoverLedgerBatchYield = origYield
		recoverLedgerBeforeWriteTxForTest = nil
	})
	injected := false
	recoverLedgerBeforeWriteTxForTest = func(phase string, checkpointOnly bool) error {
		if phase == "orphan" && !checkpointOnly && !injected {
			injected = true
			// Concurrent writer commits matching request_log + identity snapshot
			// after the read-only pre-filter and before the write tx begins.
			if err := store.WriteRequestLogWithIdentity(ctx, reqStore, row, input); err != nil {
				return err
			}
		}
		return nil
	}

	in := RecoverInput{ScanFrom: stamp.Add(-time.Second), ScanTo: stamp.Add(time.Second), Source: "nightly_reconcile"}
	if err := store.RecoverLedger(ctx, in); err != nil {
		t.Fatalf("RecoverLedger: %v", err)
	}
	if !injected {
		t.Fatal("expected orphan pre-filter to trigger write tx hook")
	}
	if got := scalar(t, store.db, `SELECT quarantined FROM ledger_request_credits WHERE request_id = 'orphan-toctou-req'`); got != 0 {
		t.Fatalf("credit row quarantined=%d want 0 (false quarantine)", got)
	}
	if got := scalar(t, store.db, `SELECT orphan_credit_rows_quarantined FROM ledger_reconciliation_runs ORDER BY id DESC LIMIT 1`); got != 0 {
		t.Fatalf("orphan_credit_rows_quarantined=%d want 0", got)
	}
}

func TestRecoverLedgerRequestPreFilterTOCTOUAvoidsDuplicateCredit(t *testing.T) {
	ctx := context.Background()
	reqStore, store := newRequestAndBillingStores(t)
	input, row := testHotPathInput(t, store)
	stamp := time.Unix(7200, 0).UTC()
	row.RequestID = "req-toctou-req"
	row.ProviderAssignedID = "req-toctou-assigned"
	row.TSUtc = stamp
	input.RequestID = row.RequestID
	input.ProviderAssignedID = row.ProviderAssignedID
	input.TSUtc = stamp
	if err := store.WriteRequestLogWithIdentity(ctx, reqStore, row, input); err != nil {
		t.Fatal(err)
	}

	origYield := recoverLedgerBatchYield
	recoverLedgerBatchYield = 0
	t.Cleanup(func() {
		recoverLedgerBatchYield = origYield
		recoverLedgerBeforeWriteTxForTest = nil
	})
	injected := false
	recoverLedgerBeforeWriteTxForTest = func(phase string, checkpointOnly bool) error {
		if phase == "request" && !checkpointOnly && !injected {
			injected = true
			// Concurrent hot-path writer commits the valid credit row before
			// recovery opens its write tx.
			now := time.Now().UTC().Format(time.RFC3339Nano)
			result := ComputeCreditsWithCache(input.PromptTokens, input.CachedPromptTokens, input.CompletionTokens, input.EstimatedCompTokens, usageFor(input.ErrorCode, input.EstimatedCompTokens), FaultNone, input.RateEntry, input.MultiplierPPM, input.ProviderShareBps)
			tx, err := store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: false})
			if err != nil {
				return err
			}
			id, err := insertRequestCreditTx(ctx, tx, input, result, "hot_path", now, false, "")
			if err != nil {
				_ = tx.Rollback()
				return err
			}
			if err := insertOperatorCreditTx(ctx, tx, id, input, result, now); err != nil {
				_ = tx.Rollback()
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
		}
		return nil
	}

	in := RecoverInput{ScanFrom: stamp.Add(-time.Second), ScanTo: stamp.Add(time.Second), Source: "nightly_reconcile"}
	if err := store.RecoverLedger(ctx, in); err != nil {
		t.Fatalf("RecoverLedger: %v", err)
	}
	if !injected {
		t.Fatal("expected request pre-filter to trigger write tx hook")
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_request_credits WHERE request_id = 'req-toctou-req'`); got != 1 {
		t.Fatalf("credit rows=%d want 1 (no duplicate)", got)
	}
	var created, buyerEq, providerGross int64
	if err := store.db.QueryRow(`
SELECT missing_credit_rows_created, buyer_equivalent_credits, provider_gross_credits
  FROM ledger_reconciliation_runs
 ORDER BY id DESC LIMIT 1`).Scan(&created, &buyerEq, &providerGross); err != nil {
		t.Fatal(err)
	}
	wantGross := scalar(t, store.db, `SELECT gross_credits FROM ledger_request_credits WHERE request_id = 'req-toctou-req'`)
	if created != 0 || buyerEq != wantGross || providerGross != wantGross || wantGross <= 0 {
		t.Fatalf("stats created=%d buyer=%d provider=%d want 0/%d/%d", created, buyerEq, providerGross, wantGross, wantGross)
	}
}

func TestRecoverLedgerBatchYieldRespectsContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reqStore, store := newRequestAndBillingStores(t)
	in := seedCleanRecoveryFixture(t, reqStore, store, recoverLedgerBatchRows+1)

	origYield := recoverLedgerBatchYield
	recoverLedgerBatchYield = 5 * time.Second
	t.Cleanup(func() {
		recoverLedgerBatchYield = origYield
		recoverLedgerAfterBatchForTest = nil
	})
	recoverLedgerAfterBatchForTest = func(phase string, _ int, _ int64) error {
		if phase == "orphan" {
			cancel()
		}
		return nil
	}

	started := time.Now()
	err := store.RecoverLedger(ctx, in)
	elapsed := time.Since(started)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RecoverLedger err=%v want context.Canceled", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("RecoverLedger cancellation took %s, expected prompt exit", elapsed)
	}
	var status, owner string
	if err := store.db.QueryRow(`
SELECT status, COALESCE(recovery_lease_owner, '')
  FROM ledger_reconciliation_runs
 ORDER BY id DESC LIMIT 1`).Scan(&status, &owner); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || owner != "" {
		t.Fatalf("canceled run status=%q owner=%q want failed and cleared", status, owner)
	}
}

func TestMarkRecoveryRunFailedRetriesTransientWriteLock(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "fail-retry.db")
	reqStore, err := requestlog.OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reqStore.Close() })
	store, err := NewStore(reqStore.DB())
	if err != nil {
		t.Fatal(err)
	}
	// Separate writable handle with zero busy_timeout so attempt 1 fails
	// quickly while the external lock is held.
	lockDB, err := sql.Open("sqlite", dbPath+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout=0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lockDB.Close() })

	origBudget := recoverLedgerBatchBudget
	origBackoff := recoverLedgerFailRetryBackoff
	recoverLedgerBatchBudget = 120 * time.Millisecond
	recoverLedgerFailRetryBackoff = 25 * time.Millisecond
	t.Cleanup(func() {
		recoverLedgerBatchBudget = origBudget
		recoverLedgerFailRetryBackoff = origBackoff
	})

	stamp := time.Unix(7200, 0).UTC()
	run, _, err := store.acquireRecoveryRun(ctx, RecoverInput{
		ScanFrom: stamp.Add(-time.Second),
		ScanTo:   stamp.Add(time.Second),
		Source:   "nightly_reconcile",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Verify lease ownership mismatch is never clobbered.
	wrongOwner := run
	wrongOwner.owner = "other-owner"
	store.markRecoveryRunFailed(wrongOwner, errors.New("should not apply"))
	var status, owner string
	if err := store.db.QueryRow(`SELECT status, COALESCE(recovery_lease_owner, '') FROM ledger_reconciliation_runs WHERE id = ?`, run.id).Scan(&status, &owner); err != nil {
		t.Fatal(err)
	}
	if status != "running" || owner != run.owner {
		t.Fatalf("wrong owner mutated run: status=%q owner=%q want running/%q", status, owner, run.owner)
	}

	// Hold an exclusive write lock past attempt 1's budget, then release it.
	lockConn, err := lockDB.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lockConn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		_ = lockConn.Close()
		t.Fatal(err)
	}
	go func() {
		time.Sleep(180 * time.Millisecond)
		_, _ = lockConn.ExecContext(context.Background(), `ROLLBACK`)
		_ = lockConn.Close()
	}()

	store.markRecoveryRunFailed(run, errors.New("transient batch timeout"))

	var errText string
	if err := store.db.QueryRow(`
SELECT status, COALESCE(error, ''), COALESCE(recovery_lease_owner, '')
  FROM ledger_reconciliation_runs
 WHERE id = ?`, run.id).Scan(&status, &errText, &owner); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || owner != "" || errText != "transient batch timeout" {
		t.Fatalf("after retry status=%q owner=%q err=%q want failed/empty/transient batch timeout", status, owner, errText)
	}
}

func insertValidLedgerCreditForTest(t *testing.T, ctx context.Context, store *Store, input HotPathInput) {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	result := ComputeCreditsWithCache(input.PromptTokens, input.CachedPromptTokens, input.CompletionTokens, input.EstimatedCompTokens, usageFor(input.ErrorCode, input.EstimatedCompTokens), FaultNone, input.RateEntry, input.MultiplierPPM, input.ProviderShareBps)
	tx, err := store.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: false})
	if err != nil {
		t.Fatal(err)
	}
	id, err := insertRequestCreditTx(ctx, tx, input, result, "hot_path", now, false, "")
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := insertOperatorCreditTx(ctx, tx, id, input, result, now); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func seedCleanRecoveryFixture(t *testing.T, reqStore *requestlog.Store, store *Store, count int) RecoverInput {
	t.Helper()
	input, row := testHotPathInput(t, store)
	stamp := time.Unix(7200, 0).UTC()
	for i := 0; i < count; i++ {
		requestID := fmt.Sprintf("clean-recovery-%04d", i)
		assignedID := fmt.Sprintf("clean-assigned-%04d", i)
		itemRow := row
		itemRow.RequestID = requestID
		itemRow.ProviderAssignedID = assignedID
		itemRow.TSUtc = stamp
		itemInput := input
		itemInput.RequestID = requestID
		itemInput.ProviderAssignedID = assignedID
		itemInput.TSUtc = stamp
		if err := store.WriteHotPath(context.Background(), reqStore, itemRow, itemInput); err != nil {
			t.Fatalf("seed clean hot-path row %d: %v", i, err)
		}
	}
	return RecoverInput{ScanFrom: stamp.Add(-time.Second), ScanTo: stamp.Add(time.Second), Source: "nightly_reconcile"}
}
