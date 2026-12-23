//go:build loadharness

package billing

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/augstar/macprovider-coordinator/internal/sqliteutil"
)

// Opt-in measurement of the nightly evidence retention run against concurrent
// live writes on a file database opened as the coordinator opens it:
//
//	go test -tags loadharness -run TestEvidenceRetentionUnderLiveLoad \
//	  -count=1 -timeout 30m -v ./internal/billing -args -rl.requests=60000
//
// It seeds settled requests, runs RunEvidenceRetention, and meanwhile sends
// live requests on a fixed schedule, drains the audit outbox with its
// production deadline, refreshes the earnings rollup on its production tick,
// and checkpoints the WAL on its production poll. It reports; it fails only
// when a figure retention must preserve changed.
var (
	rlRequests  = flag.Int("rl.requests", 60000, "settled requests to seed")
	rlProviders = flag.Int("rl.providers", 4, "providers")
	rlHours     = flag.Int("rl.hours", 36, "hours the seeded credits span")
	rlLiveRPS   = flag.Int("rl.live-rps", 10, "live requests per second")
	rlBudget    = flag.Duration("rl.budget", 2*time.Minute, "retention run budget (0: no retention, baseline)")
	rlBatch     = flag.Int("rl.batch", 50, "batch_size")
	rlPause     = flag.Duration("rl.pause", 200*time.Millisecond, "batch_pause_ms")
	rlHold      = flag.Duration("rl.hold", 0, "target duration of one delete transaction (0: default)")
	rlSeedDB    = flag.String("rl.seed-db", "", "seeded database: copied when it exists, written when it does not")
	rlDropMarks = flag.Bool("rl.drop-earnings-marks", false, "drop the evidence and tombstone earnings rollup triggers, to isolate their cost")
	rlDir       = flag.String("rl.dir", "", "directory for the database (default: test temp dir)")
)

type loadLatencies struct {
	mu sync.Mutex
	d  []time.Duration
}

func (l *loadLatencies) add(d time.Duration) { l.mu.Lock(); l.d = append(l.d, d); l.mu.Unlock() }

func (l *loadLatencies) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.d) == 0 {
		return "none"
	}
	sort.Slice(l.d, func(i, j int) bool { return l.d[i] < l.d[j] })
	at := func(q float64) time.Duration {
		return l.d[int(q*float64(len(l.d)-1))].Round(100 * time.Microsecond)
	}
	return fmt.Sprintf("n=%d p50=%s p95=%s p99=%s max=%s", len(l.d), at(.5), at(.95), at(.99), at(1))
}

// loadCloner copies one prototype request's rows under new ids.
type loadCloner struct {
	tables []string
	stmts  map[string]string
}

func newLoadCloner(t *testing.T, db *sql.DB, protoRequest string) *loadCloner {
	t.Helper()
	c := &loadCloner{
		tables: []string{"ledger_request_credits", "settlement_route_snapshots", "settlement_attempt_outputs", "settlement_receipt_verdicts"},
		stmts:  map[string]string{},
	}
	for _, table := range c.tables {
		rows, err := db.Query(`SELECT name FROM pragma_table_info('` + table + `')`)
		if err != nil {
			t.Fatal(err)
		}
		var cols, exprs []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatal(err)
			}
			if name == "id" {
				continue
			}
			cols = append(cols, name)
			switch {
			case name == "request_id":
				exprs = append(exprs, "?1")
			case name == "provider_id":
				exprs = append(exprs, "?2")
			case name == "ts_utc" || name == "created_at_utc" || name == "updated_at_utc":
				exprs = append(exprs, "?3")
			default:
				exprs = append(exprs, name)
			}
		}
		if err := rows.Close(); err != nil {
			t.Fatal(err)
		}
		c.stmts[table] = `INSERT INTO ` + table + ` (` + strings.Join(cols, ",") + `) SELECT ` + strings.Join(exprs, ",") +
			` FROM ` + table + ` WHERE request_id = '` + protoRequest + `' AND ?1 <> '' AND ?2 <> '' AND ?3 <> ''`
	}
	return c
}

func (c *loadCloner) insert(ctx context.Context, e evidenceExecer, requestID, provider string, ts time.Time) error {
	for _, table := range c.tables {
		if _, err := e.ExecContext(ctx, c.stmts[table], requestID, provider, sqliteTimeText(ts)); err != nil {
			return fmt.Errorf("%s: %w", table, err)
		}
	}
	return nil
}

type discardAuditSink struct{ n atomic.Int64 }

func (d *discardAuditSink) InsertSettlementReceiptOutbox(context.Context, time.Time, string, string, string, int64) (bool, error) {
	d.n.Add(1)
	return true, nil
}

func TestEvidenceRetentionUnderLiveLoad(t *testing.T) {
	ctx := context.Background()
	dir := *rlDir
	if dir == "" {
		dir = t.TempDir()
	}
	path := filepath.Join(dir, "load.db")
	seeded := false
	if *rlSeedDB != "" {
		if raw, err := os.Open(*rlSeedDB); err == nil {
			out, err := os.Create(path)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.Copy(out, raw); err != nil {
				t.Fatal(err)
			}
			_ = raw.Close()
			if err := out.Close(); err != nil {
				t.Fatal(err)
			}
			seeded = true
		}
	}
	reqStore, err := requestlog.OpenStoreWithManualWALCheckpointAndCache(path, sqliteutil.CacheTuning{CacheSizeMiB: 64, MmapSizeMiB: 256})
	if err != nil {
		t.Fatal(err)
	}
	defer reqStore.Close()
	store, err := NewStore(reqStore.DB())
	if err != nil {
		t.Fatal(err)
	}
	fixtures := loadSettlementVerifierFixtures(t)
	tuple := firstSettlementTupleWithTerminal(t, fixtures, "normal_done")
	base := settlementVerifierInputFromFixture(t, fixtures, tuple, decodeSettlementVerifierPubkey(t, fixtures.ProviderReceiptPubkeyB64))
	base.RouteSnapshot.RouteSnapshotMode = RouteSnapshotModeEnforce
	if !seeded {
		seedSettlementReceiptEvidence(t, store, base)
		insertSPEC022ReceiptBoundLedgerCredit(t, store.db, base, 0)
		markSPEC022ReceiptVerified(t, store.db, base)
	}
	windowStart, windowEnd := settlementWindowForInput(base)
	started := time.Now()
	fakeStart := windowEnd.AddDate(0, 0, 40)
	store.now = func() time.Time { return fakeStart.Add(time.Since(started)) }

	cloner := newLoadCloner(t, store.db, base.RequestID)
	providers := make([]string, *rlProviders)
	for i := range providers {
		providers[i] = fmt.Sprintf("load-provider-%02d", i)
	}
	const chunk = 2000
	for lo := 0; !seeded && lo < *rlRequests; lo += chunk {
		if err := sqliteutil.Transact(ctx, store.db, func(ctx context.Context, conn *sql.Conn) error {
			for i := lo; i < min(lo+chunk, *rlRequests); i++ {
				ts := windowStart.Add(time.Duration(float64(i) / float64(*rlRequests) * float64(*rlHours) * float64(time.Hour)))
				if err := cloner.insert(ctx, conn, fmt.Sprintf("%08x-load-%08d", uint32(i)*2654435761, i), providers[i%len(providers)], ts); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	readStore, err := requestlog.OpenStoreReadOnlyWithCache(path, sqliteutil.CacheTuning{CacheSizeMiB: 4, MmapSizeMiB: 256})
	if err != nil {
		t.Fatal(err)
	}
	defer readStore.Close()
	readStore.DB().SetMaxOpenConns(4)
	readStore.DB().SetMaxIdleConns(4)
	store.SetReadDB(readStore.DB())
	for {
		pass, err := store.RefreshProviderEarningsRollup(ctx, DefaultProviderEarningsRollupLimit)
		if err != nil {
			t.Fatal(err)
		}
		if !pass.More && pass.Recomputed == 0 && pass.SlowOrFailed == 0 {
			break
		}
	}
	ckpt, err := sql.Open("sqlite", sqliteutil.WithManualWALCheckpointPragmas(path))
	if err != nil {
		t.Fatal(err)
	}
	defer ckpt.Close()
	ckpt.SetMaxOpenConns(1)
	if err := sqliteutil.RunWALCheckpoint(ctx, ckpt, "", nil); err != nil {
		t.Fatal(err)
	}
	if *rlSeedDB != "" && !seeded {
		if _, err := store.db.Exec(`VACUUM INTO ?`, *rlSeedDB); err != nil {
			t.Fatal(err)
		}
	}
	if *rlDropMarks {
		for _, tr := range providerEarningsRollupTriggers() {
			for _, table := range []string{"_seac_", "_srs_", "_srv_", "_sao_"} {
				if strings.Contains(tr.name, table) {
					if _, err := store.db.Exec(`DROP TRIGGER ` + tr.name); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
	}
	st, _ := os.Stat(path)
	t.Logf("seeded %d requests in %s, database %d MiB", *rlRequests, time.Since(started).Round(time.Second), st.Size()>>20)

	payable := func() string {
		out := ""
		for _, p := range providers {
			var n, sum int64
			if err := readStore.DB().QueryRow(`SELECT COUNT(*), COALESCE(SUM(provider_credits), 0) FROM spec022_payable_request_credits WHERE provider_id = ? AND ts_utc < ?`, p, sqliteTimeText(windowEnd)).Scan(&n, &sum); err != nil {
				t.Fatal(err)
			}
			out += fmt.Sprintf("%s:%d:%d ", p, n, sum)
		}
		return out
	}
	before := payable()

	runCtx, stop := context.WithCancel(ctx)
	var wg sync.WaitGroup
	var live, drains loadLatencies
	var liveFail, drainDeadline, drainRuns, recomputed, conflicts, slow, walMax atomic.Int64
	every := func(d time.Duration, fn func(i int)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tick := time.NewTicker(d)
			defer tick.Stop()
			for i := 0; ; i++ {
				select {
				case <-runCtx.Done():
					return
				case <-tick.C:
					fn(i)
				}
			}
		}()
	}
	// Live requests are open loop: latency counts from the scheduled send.
	every(time.Second/time.Duration(*rlLiveRPS), func(i int) {
		sent := time.Now()
		wg.Add(1)
		go func() {
			defer wg.Done()
			provider, id := providers[i%len(providers)], fmt.Sprintf("%08x-live-%08d", uint32(i)*2654435761, i)
			err := sqliteutil.Transact(ctx, store.db, func(ctx context.Context, conn *sql.Conn) error {
				if err := cloner.insert(ctx, conn, id, provider, store.nowUTC()); err != nil {
					return err
				}
				_, err := conn.ExecContext(ctx, `
INSERT INTO settlement_receipt_audit_outbox (settlement_receipt_verdict_id, event_type, account_scope_hash, request_id, attempt_n, provider_id, attempted_received_at_unix_ms, idempotency_status, created_at_utc)
SELECT id, 'settlement_receipt_verdict', account_scope_hash, request_id, attempt_n, provider_id, received_at_unix_ms, 'first_terminal', created_at_utc
  FROM settlement_receipt_verdicts WHERE account_scope_hash = ? AND request_id = ?`, SettlementAccountScopeHash(base.AccountScope), id)
				return err
			})
			if err != nil {
				liveFail.Add(1)
				t.Logf("live write: %v", err)
			}
			live.add(time.Since(sent))
		}()
	})
	sink := &discardAuditSink{}
	every(250*time.Millisecond, func(int) {
		c, cancel := context.WithTimeout(runCtx, 200*time.Millisecond)
		defer cancel()
		at := time.Now()
		_, err := store.DrainSettlementReceiptAuditOutbox(c, sink, 20)
		drainRuns.Add(1)
		drains.add(time.Since(at))
		if err != nil && runCtx.Err() == nil {
			if errors.Is(err, context.DeadlineExceeded) || c.Err() != nil {
				drainDeadline.Add(1)
			} else {
				t.Logf("drain: %v", err)
			}
		}
	})
	every(5*time.Second, func(int) {
		c, cancel := context.WithTimeout(runCtx, time.Second)
		defer cancel()
		for c.Err() == nil {
			pass, err := store.RefreshProviderEarningsRollup(c, DefaultProviderEarningsRollupLimit)
			if err != nil {
				return
			}
			recomputed.Add(int64(pass.Recomputed))
			conflicts.Add(int64(pass.Conflicts))
			slow.Add(int64(pass.SlowOrFailed))
			if !pass.More {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	every(100*time.Millisecond, func(int) {
		walMax.Store(max(walMax.Load(), sqliteutil.WALFileSize(path)))
	})
	checkpointing := time.Now()
	every(30*time.Second, func(int) {
		size := sqliteutil.WALFileSize(path)
		_ = sqliteutil.SetBusyTimeout(ctx, ckpt, 100*time.Millisecond)
		res, err := sqliteutil.RunWALCheckpointMode(ctx, ckpt, "", nil, sqliteutil.WALCheckpointPassive)
		t.Logf("checkpoint at %s: wal=%d MiB busy=%d log=%d copied=%d err=%v", time.Since(checkpointing).Round(time.Second), size>>20, res.Busy, res.LogPages, res.CheckpointedPages, err)
		if err == nil && res.Busy == 0 && res.LogPages == res.CheckpointedPages && size > sqliteutil.WALTruncateBytes {
			res, err = sqliteutil.RunWALCheckpointMode(ctx, ckpt, "", nil, sqliteutil.WALCheckpointTruncate)
			t.Logf("truncate: busy=%d err=%v wal=%d MiB", res.Busy, err, sqliteutil.WALFileSize(path)>>20)
		}
	})

	waited := store.db.Stats()
	at := time.Now()
	var report EvidenceRetentionReport
	if *rlBudget > 0 {
		opts := retentionTestOptions(filepath.Join(dir, "archive"), nil)
		opts.BatchSize, opts.BatchPause, opts.RunBudget, opts.MaxWriteHold = *rlBatch, *rlPause, *rlBudget, *rlHold
		opts.MaxRequestsPerArchive, opts.MaxScanRowsPerRun = 20000, 5000000
		report, err = store.RunEvidenceRetention(ctx, opts)
		if err != nil {
			t.Error(err)
		}
	} else {
		time.Sleep(time.Minute)
	}
	elapsed := time.Since(at)
	after := store.db.Stats()
	stop()
	wg.Wait()
	t.Logf("retention: status=%s stop=%s deleted=%d batches=%d elapsed=%s (%.0f requests/s)", report.Status, report.StopReason, report.DeletedRequests, report.DeleteBatches, elapsed.Round(time.Second), float64(report.DeletedRequests)/elapsed.Seconds())
	t.Logf("live writes: %s failed=%d", live.String(), liveFail.Load())
	t.Logf("audit drain: %s deadline_exceeded=%d/%d", drains.String(), drainDeadline.Load(), drainRuns.Load())
	t.Logf("earnings rollup: recomputed=%d conflicts=%d slow_or_failed=%d", recomputed.Load(), conflicts.Load(), slow.Load())
	t.Logf("writer pool: waits=%d waited=%s; wal_max=%d MiB", after.WaitCount-waited.WaitCount, (after.WaitDuration - waited.WaitDuration).Round(time.Millisecond), walMax.Load()>>20)
	if got := payable(); got != before {
		t.Fatalf("payable credits changed:\nbefore %s\nafter  %s", before, got)
	}
}
