package sqlite

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"testing"
	"time"
)

// TestRetentionDeleteCost measures the pruner's write-transaction cost with
// the production driver and DSN (modernc, secure_delete=ON, WAL,
// synchronous=NORMAL). It is skipped unless RETENTION_COST_ROWS is set, e.g.
//
//	RETENTION_COST_ROWS=200000 GOMAXPROCS=1 go test ./internal/storage/sqlite/ -run TestRetentionDeleteCost -v
//
// It seeds that many old rows in each table plus a quarter as many young
// ones, then times every batch of a full delete pass.
func TestRetentionDeleteCost(t *testing.T) {
	raw := os.Getenv("RETENTION_COST_ROWS")
	if raw == "" {
		t.Skip("set RETENTION_COST_ROWS to run")
	}
	rows, err := strconv.Atoi(raw)
	if err != nil || rows <= 0 {
		t.Fatalf("RETENTION_COST_ROWS=%q", raw)
	}
	batch := int64(250)
	if v := os.Getenv("RETENTION_COST_BATCH"); v != "" {
		n, _ := strconv.Atoi(v)
		batch = int64(n)
	}
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC()
	seed(t, store, rows, now)

	usageCutoff := retentionCutoff(now, usageEventsRetentionFloor)
	var usage []time.Duration
	for {
		started := time.Now()
		n, err := store.deleteUsageRetentionBatch(ctx, usageCutoff, batch, now)
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
		usage = append(usage, time.Since(started))
	}
	concurrencyCutoff := retentionCutoff(now, concurrencyReservationsRetentionFloor)
	var concurrency []time.Duration
	var cursor int64
	for {
		started := time.Now()
		_, last, done, err := store.concurrencyRetentionWindow(ctx, cursor, concurrencyCutoff, batch, false)
		if err != nil {
			t.Fatal(err)
		}
		concurrency = append(concurrency, time.Since(started))
		if done {
			break
		}
		cursor = last
	}
	report(t, "usage_events", usage, batch)
	report(t, "concurrency_reservations", concurrency, batch)
}

func seed(t *testing.T, store *Store, rows int, now time.Time) {
	t.Helper()
	tx, err := store.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	usageStmt, err := tx.Prepare(`INSERT INTO usage_events(request_id, account_id, window_date, prompt_tokens, completion_tokens, total_tokens, token_source, outcome, requested_privacy_mode, effective_privacy_outcome, created_at)
		VALUES(?, ?, ?, ?, ?, ?, 'provider_reported', 'success', 'standard', 'standard', ?)`)
	if err != nil {
		t.Fatal(err)
	}
	concStmt, err := tx.Prepare(`INSERT INTO concurrency_reservations(account_id, request_id, status, expires_at, created_at, released_at) VALUES(?, ?, ?, ?, ?, ?)`)
	if err != nil {
		t.Fatal(err)
	}
	total := rows + rows/4
	start := now.Add(-usageEventsRetentionFloor - 30*24*time.Hour)
	step := (now.Sub(start) - usageEventsRetentionFloor + 30*24*time.Hour) / time.Duration(rows)
	for i := 0; i < total; i++ {
		created := start.Add(time.Duration(i) * step)
		if i >= rows {
			created = now.Add(-time.Duration(total-i) * time.Second)
		}
		account := fmt.Sprintf("acct_%06d", i%5000)
		request := fmt.Sprintf("req_%032x", i)
		ts := encodeTime(created)
		if _, err := usageStmt.Exec(request, account, created.Format("2006-01-02"), 500, 200, 700, ts); err != nil {
			t.Fatal(err)
		}
		concCreated := created
		if i < rows {
			concCreated = now.Add(-concurrencyReservationsRetentionFloor - time.Duration(rows-i)*time.Second)
		}
		cts := encodeTime(concCreated)
		if _, err := concStmt.Exec(account, request, "released", cts, cts, cts); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func report(t *testing.T, table string, d []time.Duration, batch int64) {
	t.Helper()
	if len(d) == 0 {
		t.Logf("%s: no batches", table)
		return
	}
	sorted := append([]time.Duration(nil), d...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	var sum time.Duration
	for _, v := range d {
		sum += v
	}
	pct := func(p float64) time.Duration { return sorted[int(p*float64(len(sorted)-1))] }
	t.Logf("%s: batches=%d batch=%d p50=%s p90=%s p99=%s max=%s per_row=%s",
		table, len(d), batch, pct(0.5), pct(0.9), pct(0.99), sorted[len(sorted)-1], sum/time.Duration(int64(len(d))*batch))
}
