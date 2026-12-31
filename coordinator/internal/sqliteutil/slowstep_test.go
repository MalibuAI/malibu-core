package sqliteutil

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"
)

type slowStepRecord struct {
	op         string
	d          time.Duration
	rows       int64
	suppressed int64
}

func newTestSlowStepLogger(threshold time.Duration) (*SlowStepLogger, *[]slowStepRecord, *time.Time) {
	var got []slowStepRecord
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	l := NewSlowStepLogger(threshold, func(op string, d time.Duration, rows, suppressed int64) {
		got = append(got, slowStepRecord{op, d, rows, suppressed})
	})
	l.now = func() time.Time { return now }
	return l, &got, &now
}

func TestSlowStepThreshold(t *testing.T) {
	l, got, _ := newTestSlowStepLogger(500 * time.Millisecond)
	if l.Observe("op", 499*time.Millisecond, 1) {
		t.Fatal("below threshold logged")
	}
	if !l.Observe("op", 500*time.Millisecond, 7) {
		t.Fatal("at threshold did not log")
	}
	if len(*got) != 1 || (*got)[0] != (slowStepRecord{"op", 500 * time.Millisecond, 7, 0}) {
		t.Fatalf("got %+v", *got)
	}
	if l.Observe("", time.Hour, 1) {
		t.Fatal("empty op logged")
	}
	l.SetThreshold(0)
	if l.Observe("other", time.Hour, 1) {
		t.Fatal("disabled logger logged")
	}
	l.SetThreshold(2 * time.Second)
	if l.Threshold() != 2*time.Second || l.Observe("other", time.Second, 1) || !l.Observe("other", 3*time.Second, 1) {
		t.Fatal("raised threshold not applied")
	}
}

func TestSlowStepRateLimitPerOperation(t *testing.T) {
	l, got, now := newTestSlowStepLogger(time.Millisecond)
	if !l.Observe("a", time.Second, 1) {
		t.Fatal("first warning suppressed")
	}
	for i := 0; i < 5; i++ {
		*now = now.Add(10 * time.Second)
		if l.Observe("a", time.Second, 1) {
			t.Fatalf("warning %d inside the interval logged", i)
		}
	}
	if !l.Observe("b", time.Second, 2) {
		t.Fatal("another operation is rate-limited by the first")
	}
	*now = now.Add(10 * time.Second) // 60s after the first warning
	if !l.Observe("a", 2*time.Second, 3) {
		t.Fatal("warning after the interval suppressed")
	}
	last := (*got)[len(*got)-1]
	if last.op != "a" || last.suppressed != 5 || last.rows != 3 {
		t.Fatalf("last = %+v, want op a with 5 suppressed", last)
	}
	if len(*got) != 3 {
		t.Fatalf("got %d warnings, want 3", len(*got))
	}
}

func TestSlowStepOperationStateBounded(t *testing.T) {
	l, got, _ := newTestSlowStepLogger(time.Millisecond)
	for i := 0; i < slowStepMaxOps+10; i++ {
		l.Observe(fmt.Sprintf("op%d", i), time.Second, 1)
	}
	if len(l.state) > slowStepMaxOps+1 {
		t.Fatalf("state grew to %d", len(l.state))
	}
	// The overflow bucket logged once and then rate-limits.
	if n := len(*got); n != slowStepMaxOps+1 {
		t.Fatalf("got %d warnings, want %d", n, slowStepMaxOps+1)
	}
}

func TestTransactObservedFeedsSlowStep(t *testing.T) {
	l, got, _ := newTestSlowStepLogger(time.Nanosecond)
	prev := slowSteps.Swap(l)
	t.Cleanup(func() { slowSteps.Store(prev) })
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if err := TransactObserved(context.Background(), db, "unit_component", nil, func(ctx context.Context, c *sql.Conn) error {
		_, err := c.ExecContext(ctx, `CREATE TABLE t(x)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := Transact(context.Background(), db, func(context.Context, *sql.Conn) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if len(*got) != 1 || (*got)[0].op != "unit_component" || (*got)[0].rows != -1 {
		t.Fatalf("got %+v, want one unit_component warning", *got)
	}
}

func TestObserveSlowStepCallerNamesCaller(t *testing.T) {
	var got []string
	l := NewSlowStepLogger(time.Nanosecond, func(op string, _ time.Duration, _ int64, _ int64) { got = append(got, op) })
	prev := slowSteps.Swap(l)
	t.Cleanup(func() { slowSteps.Store(prev) })
	slowStepCallerHelper()
	if len(got) != 1 || got[0] != "TestObserveSlowStepCallerNamesCaller" {
		t.Fatalf("ops = %v, want the helper's caller", got)
	}
	l.SetThreshold(time.Hour)
	slowStepCallerHelper()
	if len(got) != 1 {
		t.Fatalf("fast step logged: %v", got)
	}
}

// slowStepCallerHelper stands in for a shared transaction helper.
func slowStepCallerHelper() {
	defer ObserveSlowStepCaller(1, time.Now().Add(-time.Millisecond), -1)
}
