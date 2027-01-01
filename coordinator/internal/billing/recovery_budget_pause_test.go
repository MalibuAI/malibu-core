package billing

import (
	"context"
	"errors"
	"testing"
	"time"
)

// The startup scan's 30s deadline must pause the run at a
// checkpoint, not fail it mid-batch and redo the uncheckpointed clean
// batches on the next run.

func TestRecoverLedgerBudgetPauseCheckpointsRequestCursorAndResumes(t *testing.T) {
	ctx := context.Background()
	reqStore, store := newRequestAndBillingStores(t)
	rowCount := 2*recoverLedgerBatchRows + 4
	in := seedCleanRecoveryFixture(t, reqStore, store, rowCount)

	origYield := recoverLedgerBatchYield
	recoverLedgerBatchYield = 0
	requestBatches := 0
	var cursorAfterFirst int64
	t.Cleanup(func() {
		recoverLedgerBatchYield = origYield
		recoverLedgerAfterBatchForTest = nil
		recoverLedgerBudgetLowForTest = nil
	})
	recoverLedgerAfterBatchForTest = func(phase string, _ int, cursor int64) error {
		if phase == "request" {
			requestBatches++
			if requestBatches == 1 {
				cursorAfterFirst = cursor
			}
		}
		return nil
	}
	// The budget runs low after the first clean request batch, which is not
	// checkpointed on its own (recoverLedgerCheckpointBatches > 1).
	recoverLedgerBudgetLowForTest = func(phase string) bool { return phase == "request" && requestBatches >= 1 }

	if err := store.RecoverLedger(ctx, in); !errors.Is(err, ErrRecoveryBudgetExhausted) {
		t.Fatalf("RecoverLedger err=%v want ErrRecoveryBudgetExhausted", err)
	}
	if requestBatches != 1 || cursorAfterFirst == 0 {
		t.Fatalf("request batches=%d cursor=%d want 1 batch with a cursor", requestBatches, cursorAfterFirst)
	}
	var status, phase string
	var cursorID, scanned int64
	if err := store.db.QueryRow(`
SELECT status, recovery_phase, recovery_request_cursor_id, request_log_rows_scanned
  FROM ledger_reconciliation_runs ORDER BY id DESC LIMIT 1`).Scan(&status, &phase, &cursorID, &scanned); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || phase != "request" || cursorID != cursorAfterFirst || scanned != int64(recoverLedgerBatchRows) {
		t.Fatalf("after pause: status=%q phase=%q cursor=%d scanned=%d want failed/request/%d/%d", status, phase, cursorID, scanned, cursorAfterFirst, recoverLedgerBatchRows)
	}

	recoverLedgerBudgetLowForTest = nil
	requestBatches = 0
	if err := store.RecoverLedger(ctx, in); err != nil {
		t.Fatalf("resumed RecoverLedger: %v", err)
	}
	if requestBatches != 2 {
		t.Fatalf("resumed request batches=%d want 2 (the paused batch is not redone)", requestBatches)
	}
	wantGross := scalar(t, store.db, `SELECT COALESCE(SUM(gross_credits), 0) FROM ledger_request_credits`)
	var buyerEq, providerGross int64
	if err := store.db.QueryRow(`
SELECT status, recovery_phase, request_log_rows_scanned, buyer_equivalent_credits, provider_gross_credits
  FROM ledger_reconciliation_runs ORDER BY id DESC LIMIT 1`).Scan(&status, &phase, &scanned, &buyerEq, &providerGross); err != nil {
		t.Fatal(err)
	}
	if status != "complete" || phase != "complete" || scanned != int64(rowCount) || buyerEq != wantGross || providerGross != wantGross {
		t.Fatalf("after resume: status=%q phase=%q scanned=%d buyer=%d provider=%d want complete/complete/%d/%d/%d", status, phase, scanned, buyerEq, providerGross, rowCount, wantGross, wantGross)
	}
}

func TestRecoverLedgerBudgetPauseCheckpointsOrphanCursor(t *testing.T) {
	ctx := context.Background()
	reqStore, store := newRequestAndBillingStores(t)
	in := seedCleanRecoveryFixture(t, reqStore, store, 2*recoverLedgerBatchRows+4)

	origYield := recoverLedgerBatchYield
	recoverLedgerBatchYield = 0
	orphanBatches := 0
	var cursorAfterFirst int64
	t.Cleanup(func() {
		recoverLedgerBatchYield = origYield
		recoverLedgerAfterBatchForTest = nil
		recoverLedgerBudgetLowForTest = nil
	})
	recoverLedgerAfterBatchForTest = func(phase string, _ int, cursor int64) error {
		if phase == "orphan" {
			orphanBatches++
			if orphanBatches == 1 {
				cursorAfterFirst = cursor
			}
		}
		return nil
	}
	recoverLedgerBudgetLowForTest = func(phase string) bool { return phase == "orphan" && orphanBatches >= 1 }

	if err := store.RecoverLedger(ctx, in); !errors.Is(err, ErrRecoveryBudgetExhausted) {
		t.Fatalf("RecoverLedger err=%v want ErrRecoveryBudgetExhausted", err)
	}
	var status, phase string
	var cursorID int64
	if err := store.db.QueryRow(`
SELECT status, recovery_phase, recovery_orphan_cursor_id
  FROM ledger_reconciliation_runs ORDER BY id DESC LIMIT 1`).Scan(&status, &phase, &cursorID); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || phase != "orphan" || cursorID == 0 || cursorID != cursorAfterFirst {
		t.Fatalf("after pause: status=%q phase=%q cursor=%d want failed/orphan/%d", status, phase, cursorID, cursorAfterFirst)
	}
	recoverLedgerBudgetLowForTest = nil
	orphanBatches = 0
	if err := store.RecoverLedger(ctx, in); err != nil {
		t.Fatalf("resumed RecoverLedger: %v", err)
	}
	// The fixture has one credit per request_log row; the first orphan batch
	// is not rescanned after the pause.
	if wantBatches := (2*recoverLedgerBatchRows + 4 - recoverLedgerBatchRows + recoverLedgerBatchRows - 1) / recoverLedgerBatchRows; orphanBatches != wantBatches {
		t.Fatalf("resumed orphan batches=%d want %d", orphanBatches, wantBatches)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_reconciliation_runs WHERE status = 'complete'`); got != 1 {
		t.Fatalf("complete runs=%d want 1", got)
	}
}

func TestRecoverLedgerPausesBeforeCallerDeadline(t *testing.T) {
	reqStore, store := newRequestAndBillingStores(t)
	in := seedCleanRecoveryFixture(t, reqStore, store, 4)
	// Less than the pause reserve is left: the run claims, then pauses
	// before its first batch instead of running into the deadline.
	ctx, cancel := context.WithTimeout(context.Background(), recoverLedgerPauseReserveBudgets*recoverLedgerBatchBudget-time.Second)
	defer cancel()
	if err := store.RecoverLedger(ctx, in); !errors.Is(err, ErrRecoveryBudgetExhausted) {
		t.Fatalf("RecoverLedger err=%v want ErrRecoveryBudgetExhausted", err)
	}
	if err := store.RecoverLedger(context.Background(), in); err != nil {
		t.Fatalf("resumed RecoverLedger: %v", err)
	}
}
