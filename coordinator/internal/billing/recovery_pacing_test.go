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

	// Pin store.db's sole writer connection with BEGIN IMMEDIATE across clean
	// pre-filter batches; if nextRecoveryIDs or either pre-filter touched s.db
	// instead of s.reader(), they would block until batch budget expiry.
	store.db.SetMaxOpenConns(1)

	origYield := recoverLedgerBatchYield
	origBudget := recoverLedgerBatchBudget
	recoverLedgerBatchYield = 0
	recoverLedgerBatchBudget = 500 * time.Millisecond
	var lockConn *sql.Conn
	orphanPinned, requestPinned := false, false
	orphanReleased, requestReleased := false, false
	pinWriter := func(phase string) {
		if lockConn != nil {
			return
		}
		c, err := store.db.Conn(ctx)
		if err != nil {
			t.Errorf("pin store.db conn (%s): %v", phase, err)
			return
		}
		if _, err := c.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
			_ = c.Close()
			t.Errorf("pin store.db BEGIN IMMEDIATE (%s): %v", phase, err)
			return
		}
		lockConn = c
		if phase == "orphan" {
			orphanPinned = true
		} else {
			requestPinned = true
		}
	}
	releaseWriter := func(phase string) {
		if lockConn == nil {
			return
		}
		_, _ = lockConn.ExecContext(context.Background(), `ROLLBACK`)
		_ = lockConn.Close()
		lockConn = nil
		if phase == "orphan" {
			orphanReleased = true
		} else if phase == "request" {
			requestReleased = true
		}
	}
	t.Cleanup(func() {
		releaseWriter("cleanup")
		recoverLedgerBatchYield = origYield
		recoverLedgerBatchBudget = origBudget
		recoverLedgerAfterClaimForTest = nil
		recoverLedgerAfterBatchForTest = nil
		recoverLedgerBeforeWriteTxForTest = nil
	})
	recoverLedgerAfterClaimForTest = func() {
		pinWriter("orphan")
	}
	recoverLedgerAfterBatchForTest = func(phase string, _ int, _ int64) error {
		if phase == "orphan" {
			pinWriter("request")
		}
		return nil
	}
	mutating := 0
	recoverLedgerBeforeWriteTxForTest = func(phase string, checkpointOnly bool) error {
		if !checkpointOnly {
			mutating++
		}
		releaseWriter(phase)
		return nil
	}
	if err := store.RecoverLedger(ctx, in); err != nil {
		t.Fatalf("RecoverLedger with readDB: %v", err)
	}
	if !orphanPinned || !orphanReleased || !requestPinned || !requestReleased {
		t.Fatalf("expected writer pinned/released in both phases: orphan=(%v,%v) request=(%v,%v)", orphanPinned, orphanReleased, requestPinned, requestReleased)
	}
	if mutating != 0 {
		t.Fatalf("mutating write txs=%d want 0", mutating)
	}
	if got := scalar(t, store.db, `SELECT request_log_rows_scanned FROM ledger_reconciliation_runs ORDER BY id DESC LIMIT 1`); got != int64(recoverLedgerBatchRows+2) {
		t.Fatalf("scanned=%d want %d", got, recoverLedgerBatchRows+2)
	}
}

func TestRecoverLedgerMixedCleanAndDirtyBatchesFlushPendingStats(t *testing.T) {
	ctx := context.Background()
	reqStore, store := newRequestAndBillingStores(t)
	cleanCount := recoverLedgerBatchRows + 2
	in := seedCleanRecoveryFixture(t, reqStore, store, cleanCount)
	// Add 1 dirty (missing credit) row at the end of batch 2 so batch 1 is
	// clean (uncheckpointed) and batch 2 is mixed (clean + 1 dirty row).
	input, row := testHotPathInput(t, store)
	stamp := time.Unix(7200, 0).UTC()
	row.RequestID = "mixed-dirty-tail"
	row.ProviderAssignedID = "mixed-dirty-assigned"
	row.TSUtc = stamp
	input.RequestID = row.RequestID
	input.ProviderAssignedID = row.ProviderAssignedID
	input.TSUtc = stamp
	if err := store.WriteRequestLogWithIdentity(ctx, reqStore, row, input); err != nil {
		t.Fatal(err)
	}

	origYield := recoverLedgerBatchYield
	origCheckpoint := recoverLedgerCheckpointBatches
	recoverLedgerBatchYield = 0
	recoverLedgerCheckpointBatches = 8
	t.Cleanup(func() {
		recoverLedgerBatchYield = origYield
		recoverLedgerCheckpointBatches = origCheckpoint
		recoverLedgerBeforeWriteTxForTest = nil
	})
	mutatingRequest := 0
	recoverLedgerBeforeWriteTxForTest = func(phase string, checkpointOnly bool) error {
		if phase == "request" && !checkpointOnly {
			mutatingRequest++
		}
		return nil
	}
	if err := store.RecoverLedger(ctx, in); err != nil {
		t.Fatalf("RecoverLedger: %v", err)
	}
	if mutatingRequest != 1 {
		t.Fatalf("mutating request write txs=%d want 1", mutatingRequest)
	}
	var scanned, created, quarantined, buyerEq, providerGross, delta int64
	if err := store.db.QueryRow(`
SELECT request_log_rows_scanned, missing_credit_rows_created, orphan_credit_rows_quarantined,
       buyer_equivalent_credits, provider_gross_credits, reconciliation_delta_credits
  FROM ledger_reconciliation_runs
 ORDER BY id DESC LIMIT 1`).Scan(&scanned, &created, &quarantined, &buyerEq, &providerGross, &delta); err != nil {
		t.Fatal(err)
	}
	wantRows := int64(cleanCount + 1)
	wantGross := scalar(t, store.db, `SELECT COALESCE(SUM(gross_credits), 0) FROM ledger_request_credits`)
	if scanned != wantRows || created != 1 || quarantined != 0 {
		t.Fatalf("stats scanned=%d created=%d quarantined=%d want %d/1/0", scanned, created, quarantined, wantRows)
	}
	if buyerEq != wantGross || providerGross != wantGross || delta != 0 || wantGross <= 0 {
		t.Fatalf("gross buyer=%d provider=%d delta=%d want=%d (>0)", buyerEq, providerGross, delta, wantGross)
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
	// Separate writable handle used to hold an exclusive BEGIN IMMEDIATE lock;
	// attempt 1 on store.db fails when recoverLedgerBatchBudget (120ms) expires
	// before the external lock is released.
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

func TestPrefilterLedgerRequestBatchQuarantineReasonParity(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, store *Store, reqID string)
	}{
		{
			name: "unparseable_ts_utc",
			mutate: func(t *testing.T, store *Store, reqID string) {
				if _, err := store.db.Exec(`UPDATE request_log SET ts_utc = 'not-a-timestamp' WHERE request_id = ?`, reqID); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "invalid_usage_tokens",
			mutate: func(t *testing.T, store *Store, reqID string) {
				if _, err := store.db.Exec(`UPDATE request_log SET prompt_tokens = -1 WHERE request_id = ?`, reqID); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "invalid_cached_prompt_tokens",
			mutate: func(t *testing.T, store *Store, reqID string) {
				if _, err := store.db.Exec(`UPDATE request_log SET cached_prompt_tokens = prompt_tokens + 10 WHERE request_id = ?`, reqID); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "cache_quarantine_reason",
			mutate: func(t *testing.T, store *Store, reqID string) {
				if _, err := store.db.Exec(`UPDATE request_log SET cache_quarantine_reason = 'ambiguous_cache' WHERE request_id = ?`, reqID); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "missing_config_snapshot",
			mutate: func(t *testing.T, store *Store, reqID string) {
				if _, err := store.db.Exec(`UPDATE ledger_provider_identity_snapshots SET config_snapshot_id = 999999 WHERE request_id = ?`, reqID); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range cases {
		for _, settled := range []bool{false, true} {
			sub := fmt.Sprintf("%s/settled=%v", tc.name, settled)
			t.Run(sub, func(t *testing.T) {
				ctx := context.Background()
				reqStore, store := newRequestAndBillingStores(t)
				input, row := testHotPathInput(t, store)
				stamp := time.Unix(7200, 0).UTC()
				row.RequestID = "qparity-" + tc.name
				row.ProviderAssignedID = "qparity-assigned"
				row.TSUtc = stamp
				input.RequestID = row.RequestID
				input.ProviderAssignedID = row.ProviderAssignedID
				input.TSUtc = stamp
				if err := store.WriteHotPath(ctx, reqStore, row, input); err != nil {
					t.Fatal(err)
				}
				if settled {
					if _, err := store.db.Exec(`UPDATE ledger_request_credits SET settled = 1 WHERE request_id = ?`, row.RequestID); err != nil {
						t.Fatal(err)
					}
				}
				tc.mutate(t, store, row.RequestID)
				rlID := scalar(t, store.db, `SELECT id FROM request_log WHERE request_id = ?`, row.RequestID)
				stats, dirtyIDs, err := store.prefilterLedgerRequestBatch(ctx, RecoverInput{
					ScanFrom: stamp.Add(-time.Second),
					ScanTo:   stamp.Add(time.Second),
					Source:   "nightly_reconcile",
				}, []int64{rlID})
				if err != nil {
					t.Fatalf("prefilterLedgerRequestBatch: %v", err)
				}
				if settled {
					if len(dirtyIDs) != 0 || stats.scanned != 1 || stats.buyerEquivalent != 0 || stats.providerGross != 0 {
						t.Fatalf("settled row: dirtyIDs=%v stats=%+v want []/scanned=1 zeros", dirtyIDs, stats)
					}
					return
				}
				if len(dirtyIDs) != 1 || dirtyIDs[0] != rlID {
					t.Fatalf("unsettled row: dirtyIDs=%v want [%d]", dirtyIDs, rlID)
				}
			})
		}
	}

	// Missing provider identity must always route through dirtyIDs so the
	// write path preserves insertQuarantineTx + quarantined++ semantics.
	t.Run("missing_provider_identity_always_dirty", func(t *testing.T) {
		ctx := context.Background()
		reqStore, store := newRequestAndBillingStores(t)
		input, row := testHotPathInput(t, store)
		stamp := time.Unix(7200, 0).UTC()
		row.RequestID = "qparity-missing-identity"
		row.ProviderAssignedID = "qparity-missing-assigned"
		row.TSUtc = stamp
		input.RequestID = row.RequestID
		input.ProviderAssignedID = row.ProviderAssignedID
		input.TSUtc = stamp
		if err := store.WriteRequestLogWithIdentity(ctx, reqStore, row, input); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`DELETE FROM ledger_provider_identity_snapshots WHERE request_id = ?`, row.RequestID); err != nil {
			t.Fatal(err)
		}
		rlID := scalar(t, store.db, `SELECT id FROM request_log WHERE request_id = ?`, row.RequestID)
		_, dirtyIDs, err := store.prefilterLedgerRequestBatch(ctx, RecoverInput{
			ScanFrom: stamp.Add(-time.Second),
			ScanTo:   stamp.Add(time.Second),
			Source:   "nightly_reconcile",
		}, []int64{rlID})
		if err != nil {
			t.Fatalf("prefilterLedgerRequestBatch: %v", err)
		}
		if len(dirtyIDs) != 1 || dirtyIDs[0] != rlID {
			t.Fatalf("missing identity dirtyIDs=%v want [%d]", dirtyIDs, rlID)
		}
		if err := store.RecoverLedger(ctx, RecoverInput{
			ScanFrom: stamp.Add(-time.Second),
			ScanTo:   stamp.Add(time.Second),
			Source:   "nightly_reconcile",
		}); err != nil {
			t.Fatalf("RecoverLedger: %v", err)
		}
		if got := scalar(t, store.db, `SELECT quarantined FROM ledger_request_credits WHERE request_id = ?`, row.RequestID); got != 1 {
			t.Fatalf("missing identity credit quarantined=%d want 1", got)
		}
	})
}

func TestRecoverLedgerRequestPreFilterTOCTOURowBecomesIneligible(t *testing.T) {
	ctx := context.Background()
	reqStore, store := newRequestAndBillingStores(t)
	input, row := testHotPathInput(t, store)
	stamp := time.Unix(7200, 0).UTC()
	row.RequestID = "req-toctou-ineligible"
	row.ProviderAssignedID = "req-toctou-ineligible-assigned"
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
			if _, err := store.db.Exec(`UPDATE request_log SET status = 503 WHERE request_id = ?`, row.RequestID); err != nil {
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
		t.Fatal("expected request write tx hook")
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_request_credits WHERE request_id = ?`, row.RequestID); got != 0 {
		t.Fatalf("ineligible row credits=%d want 0", got)
	}
	var status string
	var scanned, created, quarantined int64
	if err := store.db.QueryRow(`
SELECT status, request_log_rows_scanned, missing_credit_rows_created, orphan_credit_rows_quarantined
  FROM ledger_reconciliation_runs ORDER BY id DESC LIMIT 1`).Scan(&status, &scanned, &created, &quarantined); err != nil {
		t.Fatal(err)
	}
	if status != "complete" || scanned != 0 || created != 0 || quarantined != 0 {
		t.Fatalf("status=%q scanned=%d created=%d quarantined=%d want complete/0/0/0", status, scanned, created, quarantined)
	}
}

func TestPrefilterLedgerRequestBatchPoolModelExistingCreditParity(t *testing.T) {
	ctx := context.Background()
	reqStore, store := newRequestAndBillingStores(t)
	input, row := testHotPathInput(t, store)
	stamp := time.Unix(7200, 0).UTC()
	row.RequestID = "pool-parity-req"
	row.ProviderAssignedID = "pool-parity-assigned"
	row.Model = "pool/QpsclmzwdJaWJTk3zowcXQ/creator-mlx"
	row.TSUtc = stamp
	input.RequestID = row.RequestID
	input.ProviderAssignedID = row.ProviderAssignedID
	input.Model = row.Model
	input.TSUtc = stamp
	// Seed the existing credit at the rate card's "default" entry so deleting
	// the poolmanifest.IsPoolModelID rate-zeroing branch turns this test red.
	input.RateEntry = RateFor(testRewards().RateCard, "default")
	if err := store.WriteRequestLogWithIdentity(ctx, reqStore, row, input); err != nil {
		t.Fatal(err)
	}
	// Seed a non-zero, unquarantined credit row for a pool/ model without a
	// pool_manifest route to confirm prefilter routes it through dirtyIDs
	// identically to the write path.
	insertValidLedgerCreditForTest(t, ctx, store, input)
	rlID := scalar(t, store.db, `SELECT id FROM request_log WHERE request_id = ?`, row.RequestID)
	in := RecoverInput{ScanFrom: stamp.Add(-time.Second), ScanTo: stamp.Add(time.Second), Source: "nightly_reconcile"}

	// Non-zero existing credit for a pool/ model without a pool_manifest route
	// mismatches the zeroed rate entry and must be routed through dirtyIDs.
	_, dirtyIDs, err := store.prefilterLedgerRequestBatch(ctx, in, []int64{rlID})
	if err != nil {
		t.Fatalf("prefilter non-zero pool credit: %v", err)
	}
	if len(dirtyIDs) != 1 || dirtyIDs[0] != rlID {
		t.Fatalf("non-zero pool credit dirtyIDs=%v want [%d]", dirtyIDs, rlID)
	}

	// RecoverLedger quarantines it; a subsequent prefilter pass treats the
	// quarantined row as a clean no-op with zero gross totals.
	if err := store.RecoverLedger(ctx, in); err != nil {
		t.Fatalf("RecoverLedger: %v", err)
	}
	if got := scalar(t, store.db, `SELECT quarantined FROM ledger_request_credits WHERE request_id = 'pool-parity-req'`); got != 1 {
		t.Fatalf("pool credit quarantined=%d want 1", got)
	}
	stats, dirtyIDs, err := store.prefilterLedgerRequestBatch(ctx, in, []int64{rlID})
	if err != nil {
		t.Fatalf("prefilter quarantined pool credit: %v", err)
	}
	if len(dirtyIDs) != 0 || stats.scanned != 1 || stats.buyerEquivalent != 0 || stats.providerGross != 0 {
		t.Fatalf("quarantined pool credit stats=%+v dirtyIDs=%v want scanned=1 zeros []", stats, dirtyIDs)
	}
}

func TestNewRecoveryWriteContextFailsFastNearExpiry(t *testing.T) {
	if _, _, err := newRecoveryWriteContext(context.Background(), time.Now().UTC().Add(500*time.Millisecond)); !errors.Is(err, ErrRecoveryInProgress) {
		t.Fatalf("expected ErrRecoveryInProgress when <=1s remaining, got %v", err)
	}
	if _, _, err := newRecoveryWriteContext(context.Background(), time.Now().UTC().Add(-time.Second)); !errors.Is(err, ErrRecoveryInProgress) {
		t.Fatalf("expected ErrRecoveryInProgress when lease expired, got %v", err)
	}
	ctx, cancel, err := newRecoveryWriteContext(context.Background(), time.Now().UTC().Add(3*time.Second))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	defer cancel()
	if _, ok := ctx.Deadline(); !ok {
		t.Fatal("expected deadline on recovery write context")
	}
}

func TestRecoverLedgerCleanBatchUncheckpointedFailureResumesWithoutDoubleCount(t *testing.T) {
	ctx := context.Background()
	reqStore, store := newRequestAndBillingStores(t)
	rowCount := 2*recoverLedgerBatchRows + 4
	in := seedCleanRecoveryFixture(t, reqStore, store, rowCount)

	origYield := recoverLedgerBatchYield
	origCheckpoint := recoverLedgerCheckpointBatches
	recoverLedgerBatchYield = 0
	recoverLedgerCheckpointBatches = 8
	t.Cleanup(func() {
		recoverLedgerBatchYield = origYield
		recoverLedgerCheckpointBatches = origCheckpoint
		recoverLedgerAfterBatchForTest = nil
	})

	injected := errors.New("injected failure after uncheckpointed clean batch")
	failedOnce := false
	recoverLedgerAfterBatchForTest = func(phase string, _ int, _ int64) error {
		if phase == "request" && !failedOnce {
			failedOnce = true
			return injected
		}
		return nil
	}

	if err := store.RecoverLedger(ctx, in); !errors.Is(err, injected) {
		t.Fatalf("RecoverLedger err=%v want injected error", err)
	}
	var status, phase string
	var cursorID, scanned, buyerEq, providerGross int64
	if err := store.db.QueryRow(`
SELECT status, recovery_phase, recovery_request_cursor_id,
       request_log_rows_scanned, buyer_equivalent_credits, provider_gross_credits
  FROM ledger_reconciliation_runs ORDER BY id DESC LIMIT 1`).Scan(&status, &phase, &cursorID, &scanned, &buyerEq, &providerGross); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || phase != "request" || cursorID != 0 || scanned != 0 || buyerEq != 0 || providerGross != 0 {
		t.Fatalf("after uncheckpointed fail: status=%q phase=%q cursor=%d scanned=%d buyer=%d provider=%d want failed/request/0/0/0/0", status, phase, cursorID, scanned, buyerEq, providerGross)
	}

	recoverLedgerAfterBatchForTest = nil
	if err := store.RecoverLedger(ctx, in); err != nil {
		t.Fatalf("resumed RecoverLedger: %v", err)
	}
	wantGross := scalar(t, store.db, `SELECT COALESCE(SUM(gross_credits), 0) FROM ledger_request_credits`)
	if err := store.db.QueryRow(`
SELECT status, recovery_phase, request_log_rows_scanned, buyer_equivalent_credits, provider_gross_credits
  FROM ledger_reconciliation_runs ORDER BY id DESC LIMIT 1`).Scan(&status, &phase, &scanned, &buyerEq, &providerGross); err != nil {
		t.Fatal(err)
	}
	if status != "complete" || phase != "complete" || scanned != int64(rowCount) || buyerEq != wantGross || providerGross != wantGross {
		t.Fatalf("after resume: status=%q phase=%q scanned=%d buyer=%d provider=%d want complete/complete/%d/%d/%d", status, phase, scanned, buyerEq, providerGross, rowCount, wantGross, wantGross)
	}
}

func TestRecoverLedgerCleanBatchMutationCaughtOnNextReconcile(t *testing.T) {
	ctx := context.Background()
	reqStore, store := newRequestAndBillingStores(t)
	rowCount := recoverLedgerBatchRows + 2
	in := seedCleanRecoveryFixture(t, reqStore, store, rowCount)

	origYield := recoverLedgerBatchYield
	origCheckpoint := recoverLedgerCheckpointBatches
	recoverLedgerBatchYield = 0
	recoverLedgerCheckpointBatches = 8
	t.Cleanup(func() {
		recoverLedgerBatchYield = origYield
		recoverLedgerCheckpointBatches = origCheckpoint
		recoverLedgerAfterBatchForTest = nil
	})

	mutated := false
	recoverLedgerAfterBatchForTest = func(phase string, _ int, _ int64) error {
		if phase == "request" && !mutated {
			mutated = true
			// Mutate a row from batch 1 after batch 1's clean read snapshot
			// and before batch 2 commits the checkpoint.
			if _, err := store.db.Exec(`UPDATE ledger_request_credits SET gross_credits = gross_credits + 1 WHERE request_id = 'clean-recovery-0000'`); err != nil {
				return err
			}
		}
		return nil
	}
	if err := store.RecoverLedger(ctx, in); err != nil {
		t.Fatalf("first RecoverLedger: %v", err)
	}
	if !mutated {
		t.Fatal("expected mutation hook to run")
	}

	// Next reconcile pass catches and quarantines the post-snapshot mutation.
	recoverLedgerAfterBatchForTest = nil
	if err := store.RecoverLedger(ctx, in); err != nil {
		t.Fatalf("second RecoverLedger: %v", err)
	}
	if got := scalar(t, store.db, `SELECT quarantined FROM ledger_request_credits WHERE request_id = 'clean-recovery-0000'`); got != 1 {
		t.Fatalf("mutated row quarantined=%d want 1 on subsequent reconcile", got)
	}
}

func TestRecoverLedgerLeaseRenewalCheckpointsCleanBatchesEarly(t *testing.T) {
	ctx := context.Background()
	reqStore, store := newRequestAndBillingStores(t)
	rowCount := 2*recoverLedgerBatchRows + 1
	in := seedCleanRecoveryFixture(t, reqStore, store, rowCount)

	origTTL := recoverLedgerLeaseTTL
	origBudget := recoverLedgerBatchBudget
	origYield := recoverLedgerBatchYield
	origCheckpoint := recoverLedgerCheckpointBatches
	recoverLedgerLeaseTTL = 5 * time.Second
	recoverLedgerBatchBudget = 1 * time.Second
	recoverLedgerBatchYield = 0
	recoverLedgerCheckpointBatches = 100
	t.Cleanup(func() {
		recoverLedgerLeaseTTL = origTTL
		recoverLedgerBatchBudget = origBudget
		recoverLedgerBatchYield = origYield
		recoverLedgerCheckpointBatches = origCheckpoint
		recoverLedgerAfterBatchForTest = nil
		recoverLedgerBeforeWriteTxForTest = nil
	})

	if !recoveryLeaseNeedsRenew(time.Now().UTC().Add(recoverLedgerLeaseTTL/2 - time.Millisecond)) {
		t.Fatal("expected recoveryLeaseNeedsRenew=true within renewal margin")
	}
	if recoveryLeaseNeedsRenew(time.Now().UTC().Add(recoverLedgerLeaseTTL)) {
		t.Fatal("expected recoveryLeaseNeedsRenew=false on fresh lease")
	}
	// Check yield is included when batchBudget + yield exceeds TTL/2.
	recoverLedgerLeaseTTL = 15 * time.Second
	recoverLedgerBatchBudget = 10 * time.Second
	recoverLedgerBatchYield = 25 * time.Millisecond
	if !recoveryLeaseNeedsRenew(time.Now().UTC().Add(10*time.Second + 10*time.Millisecond)) {
		t.Fatal("expected recoveryLeaseNeedsRenew=true when remaining <= batchBudget + yield")
	}

	// Now run a real 3-batch clean request scan where batch 1 pauses into the
	// renewal margin (TTL=5s, margin=2.5s, remaining ~2.45s > 1s fail-fast
	// floor) and confirm batch 2 triggers an early mid-run checkpoint before
	// batch 3 commits final completion.
	recoverLedgerLeaseTTL = 5 * time.Second
	recoverLedgerBatchBudget = 1 * time.Second
	recoverLedgerBatchYield = 0
	sleptOnce := false
	recoverLedgerAfterBatchForTest = func(phase string, _ int, _ int64) error {
		if phase == "request" && !sleptOnce {
			sleptOnce = true
			time.Sleep(2550 * time.Millisecond)
		}
		return nil
	}
	checkpoints := 0
	recoverLedgerBeforeWriteTxForTest = func(phase string, checkpointOnly bool) error {
		if phase == "request" && checkpointOnly {
			checkpoints++
		}
		return nil
	}
	if err := store.RecoverLedger(ctx, in); err != nil {
		t.Fatalf("RecoverLedger: %v", err)
	}
	if !sleptOnce {
		t.Fatal("expected mid-run sleep hook to execute")
	}
	if checkpoints != 2 {
		t.Fatalf("request checkpoints=%d want 2 (1 early lease renewal + 1 final completion)", checkpoints)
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
