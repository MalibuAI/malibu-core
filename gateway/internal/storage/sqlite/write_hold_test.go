package sqlite

import (
	"context"
	"strings"
	"testing"
	"time"
)

// A transaction is charged for the time it keeps the connection, not for the
// time it waited for it, and under the name of the function that opened it.
func TestWriteHoldsChargeTheHolderNotTheWaiter(t *testing.T) {
	ctx := context.Background()
	store := newTestStore(t)
	createWalletSession(t, store, "acct_hold", "ws_hold", 100, 50)
	if _, err := store.AdmitWalletSessionInference(ctx, walletAdmission("acct_hold", "ws_hold", "req_hold", 20)); err != nil {
		t.Fatal(err)
	}
	holder, err := store.beginImmediate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	waits, _ := store.WriteConnWaits()
	done := make(chan error, 1)
	go func() {
		_, err := store.RefundStaleWalletSessionClaims(ctx, fixedTime().Add(time.Second), fixedTime().Add(2*time.Second))
		done <- err
	}()
	for {
		if n, _ := store.WriteConnWaits(); n > waits {
			break
		}
		time.Sleep(time.Millisecond)
	}
	time.Sleep(slowWriteHold)
	holder.Rollback()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	store.writeHolds.mu.Lock()
	defer store.writeHolds.mu.Unlock()
	h := store.writeHolds.ops["TestWriteHoldsChargeTheHolderNotTheWaiter"]
	if h == nil || h.slow != 1 || h.bodyMax < slowWriteHold {
		t.Fatalf("holder = %+v, ops = %v", h, store.writeHolds.ops)
	}
	w := store.writeHolds.ops["RefundStaleWalletSessionClaims"]
	if w == nil || w.total <= 0 || w.bodyMax >= h.bodyMax {
		t.Fatalf("waiter = %+v, holder = %+v", w, h)
	}
}

func TestWriteHoldsPrometheus(t *testing.T) {
	store := &Store{}
	store.writeHolds.record("Op", 400*time.Millisecond, 200*time.Millisecond)
	store.writeHolds.record("Op", time.Millisecond, time.Millisecond)
	out := store.WriteHoldsPrometheus()
	for _, want := range []string{
		`gateway_db_write_hold_max_seconds{op="Op",phase="body"} 0.400000`,
		`gateway_db_write_hold_max_seconds{op="Op",phase="end"} 0.200000`,
		`gateway_db_write_hold_seconds_total{op="Op"} 0.602000`,
		`gateway_db_write_hold_slow_total{op="Op"} 1`,
	} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("missing %s in:\n%s", want, out)
		}
	}
}
