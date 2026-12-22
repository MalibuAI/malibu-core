package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// A transaction is charged for the time it keeps the connection, not for the
// time it waited for it, and under the name of the function that opened it.
func TestWriteHoldsChargeTheHolderNotTheWaiter(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	store := newTestStore(t)
	<-store.backfillDone // Open's backfill writes too
	holder, err := store.beginImmediate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	waits, _ := store.WriteConnWaits()
	done := make(chan error, 1)
	go func() { done <- openAndRollBack(ctx, store) }()
	for n := waits; n == waits; n, _ = store.WriteConnWaits() {
		if ctx.Err() != nil {
			t.Fatal("the second transaction never waited")
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(2 * slowWriteHold)
	holder.Rollback()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	h := heldBy(store, "TestWriteHoldsChargeTheHolderNotTheWaiter")
	if h.slow != 1 || h.bodyMax < 2*slowWriteHold {
		t.Fatalf("holder = %+v", h)
	}
	// Counting the wait would put it at 2*slowWriteHold or more.
	if w := heldBy(store, "openAndRollBack"); w.total <= 0 || w.total >= 2*slowWriteHold {
		t.Fatalf("waiter = %+v", w)
	}
}

func openAndRollBack(ctx context.Context, store *Store) error {
	tx, err := store.beginImmediate(ctx)
	if err != nil {
		return err
	}
	tx.Rollback()
	return nil
}

func heldBy(store *Store, op string) writeHold {
	store.writeHolds.mu.Lock()
	defer store.writeHolds.mu.Unlock()
	if h := store.writeHolds.ops[op]; h != nil {
		return *h
	}
	return writeHold{}
}

// A BEGIN that gives up on another process's write lock kept the connection
// all that time.
func TestWriteHoldsRecordAFailedBegin(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "gateway.db")
	store, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	<-store.backfillDone // Open's backfill writes too
	other, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	conn, err := other.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout = 5000; BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if err := openAndRollBack(short, store); err == nil {
		t.Fatal("BEGIN IMMEDIATE succeeded under another connection's write lock")
	}
	if h := heldBy(store, "openAndRollBack"); h.beginMax < 100*time.Millisecond || h.total < h.beginMax {
		t.Fatalf("failed begin = %+v", h)
	}
}

func TestWriteHoldsTimeTheBatchInsertAndCheckpoint(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	if err := store.BatchInsertDemandEvents(ctx, []storage.DemandEvent{{
		RequestID: "req_hold", BuyerHash: "b", TrafficClass: "paid", RequestedModel: "llama", TerminalResult: "success", CreatedAt: fixedTime(),
	}}); err != nil {
		t.Fatal(err)
	}
	if err := store.checkpointDemandPruneWALPassive(ctx); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"BatchInsertDemandEvents", "checkpointDemandPruneWALPassive"} {
		if h := heldBy(store, op); h.total <= 0 {
			t.Errorf("%s = %+v", op, h)
		}
	}
}

func TestWriteHoldsPrometheus(t *testing.T) {
	store := &Store{}
	store.writeHolds.record("Op", 100*time.Millisecond, 400*time.Millisecond, 200*time.Millisecond)
	store.writeHolds.record("Op", 0, time.Millisecond, time.Millisecond)
	out := store.WriteHoldsPrometheus()
	for _, want := range []string{
		`gateway_db_write_hold_max_seconds{op="Op",phase="begin"} 0.100000`,
		`gateway_db_write_hold_max_seconds{op="Op",phase="body"} 0.400000`,
		`gateway_db_write_hold_max_seconds{op="Op",phase="end"} 0.200000`,
		`gateway_db_write_hold_seconds_total{op="Op"} 0.702000`,
		`gateway_db_write_hold_slow_total{op="Op"} 1`,
	} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("missing %s in:\n%s", want, out)
		}
	}
}
