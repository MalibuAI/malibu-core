package billing

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/computeintegrity"
)

// Every write to evidence rows, tombstones, or holds that changes the payable
// view must mark its hour, in any order: after each random write the rollup
// (current hours from the cache, marked hours live) must equal the view.
func TestEarningsTriggersMarkEveryViewChangeAroundArchival(t *testing.T) {
	ctx := context.Background()
	f := newRetentionFixture(t, false)
	db := f.store.db
	provider := f.base.ProviderID
	credits := []string{"first", "a", "b", "c"}
	for _, id := range credits {
		f.seed(t, id)
	}
	for _, table := range []string{"settlement_route_snapshots", "settlement_receipt_verdicts", "settlement_attempt_outputs"} {
		if _, err := db.Exec(`CREATE TABLE copy_` + table + ` AS SELECT * FROM ` + table); err != nil {
			t.Fatal(err)
		}
	}
	wins := rollupTestWindows(f.windowStart.AddDate(0, 0, 8))
	total := func() int64 {
		return scalar(t, db, `SELECT COALESCE(SUM(provider_credits), 0) FROM spec022_payable_request_credits WHERE provider_id = ?`, provider)
	}
	dirty := func() int64 {
		return scalar(t, db, `SELECT COUNT(*) FROM provider_earnings_rollup_buckets WHERE gen != computed_gen`)
	}
	insertTestEvidenceArchive(t, f.store)
	drainRollup(t, f.store)
	rng := rand.New(rand.NewSource(1))
	changes, skipped := 0, 0
	applied, changed := map[string]int{}, map[string]int{}
	for i := 0; i < 900; i++ {
		id := f.inputs[credits[rng.Intn(len(credits))]].RequestID
		table := []string{"settlement_route_snapshots", "settlement_receipt_verdicts", "settlement_attempt_outputs"}[rng.Intn(3)]
		var name, stmt string
		args := []any{id}
		switch rng.Intn(10) {
		case 0, 1:
			name, stmt = "delete", `DELETE FROM `+table+` WHERE request_id = ?`
		case 2, 3:
			name, stmt = "restore", `INSERT OR REPLACE INTO `+table+` SELECT * FROM copy_`+table+` WHERE request_id = ?`
		case 4:
			name, stmt = "served-model", `INSERT OR REPLACE INTO settlement_route_snapshots SELECT * FROM copy_settlement_route_snapshots WHERE request_id = ?`
			if _, err := db.Exec(`UPDATE copy_settlement_route_snapshots SET served_model_dispatch = 1 - served_model_dispatch WHERE request_id = ?`, id); err != nil {
				t.Fatal(err)
			}
		case 5:
			// Rare, so credits spend time on both sides of archival.
			if rng.Intn(6) != 0 {
				continue
			}
			name, stmt = "tombstone", `
INSERT OR IGNORE INTO settlement_evidence_archived_credits (request_credit_id, request_id, archive_id, spec022_verified, archived_at_utc, pool_id)
SELECT id, request_id, 1, 1, '2026-01-01T00:00:00.000000000Z', '' FROM ledger_request_credits WHERE request_id = ?`
		case 6:
			name = "hold"
			end := f.windowEnd
			if _, err := f.store.OpenComputeIntegrityHold(ctx, provider, "another-model", computeintegrity.HoldKindFailure, f.windowStart, &end, "test", end); err != nil {
				t.Fatal(err)
			}
		case 8:
			// An UPDATE that keeps the row but stops it from counting, or undoes that.
			name, table = "update", "settlement_attempt_outputs"
			stmt = `UPDATE settlement_attempt_outputs SET overlapping_or_duplicate = 1 - overlapping_or_duplicate WHERE request_id = ?`
		case 9:
			// A REPLACE that takes the row id of another credit's row deletes that row.
			// Route snapshots reject every UPDATE.
			name, table = "steal-id", []string{"settlement_receipt_verdicts", "settlement_attempt_outputs"}[rng.Intn(2)]
			other := f.inputs[credits[rng.Intn(len(credits))]].RequestID
			stmt, args = `UPDATE OR REPLACE `+table+` SET id = COALESCE((SELECT id FROM `+table+` WHERE request_id = ?), id) WHERE request_id = ?`, []any{other, id}
		case 7:
			name, stmt, args = "release", `UPDATE compute_integrity_earnings_holds SET status = 'released', released_at_utc = '2026-01-01T00:00:00.000000000Z' WHERE status = 'held'`, nil
		}
		before := total()
		if name == "hold" {
			before = -1
		} else if _, err := db.Exec(stmt, args...); err != nil {
			t.Fatalf("step %d %s %s: %v", i, name, table, err)
		}
		applied[name]++
		if before >= 0 && total() != before {
			changes++
			changed[name]++
			if dirty() == 0 {
				t.Fatalf("step %d: %s of %s changed the payable view and marked no hour", i, name, table)
			}
		} else if dirty() == 0 {
			skipped++
		}
		checkRollupMatchesView(t, f.store, []string{provider}, wins)
		drainRollup(t, f.store)
	}
	t.Logf("%d view changes, %d unmarked writes; applied %v, changed the view %v", changes, skipped, applied, changed)
	for _, name := range []string{"delete", "restore", "served-model", "tombstone", "release", "update", "steal-id"} {
		if changed[name] == 0 {
			t.Errorf("no %s changed the view: the run proves nothing about it", name)
		}
	}
	if skipped < 20 {
		t.Errorf("only %d writes left every hour current", skipped)
	}
}

// An archived credit that was not payable from its own evidence becomes
// payable by its tombstone, so that insert marks the hour.
func TestTombstoneOfUnpayableCreditMarksItsEarningsHour(t *testing.T) {
	f := newRetentionFixture(t, false)
	in := f.seed(t, "first")
	db := f.store.db
	if _, err := db.Exec(`DELETE FROM settlement_attempt_outputs WHERE request_id = ?`, in.RequestID); err != nil {
		t.Fatal(err)
	}
	insertTestEvidenceArchive(t, f.store)
	drainRollup(t, f.store)
	if _, err := db.Exec(`
INSERT INTO settlement_evidence_archived_credits (request_credit_id, request_id, archive_id, spec022_verified, archived_at_utc, pool_id)
VALUES (?, ?, 1, 0, '2026-01-01T00:00:00.000000000Z', '')`, f.creditID(t, "first"), in.RequestID); err != nil {
		t.Fatal(err)
	}
	if n := scalar(t, db, `SELECT COUNT(*) FROM provider_earnings_rollup_buckets WHERE gen != computed_gen`); n != 1 {
		t.Fatalf("marked hours=%d want 1", n)
	}
}

// The release before this trigger set recorded this definition for the same
// view. Its triggers marked a superset, so the upgrade keeps every cached hour;
// a missing trigger still resets.
func TestProviderEarningsRollupTriggerUpgradeKeepsCachedHours(t *testing.T) {
	const v4Fingerprint = "1485bdfdd83478208f1b8b0e14ab31cca22b51309bfd37432cc4c2386396595f"
	for _, tc := range []struct {
		name, before string
		reset        int64
	}{
		{name: "upgrade"},
		{name: "missing trigger", before: `DROP TRIGGER trg_per_srv_update`, reset: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reqStore, store := newRequestAndBillingStores(t)
			insertRollupCredit(t, store.db, rollupCredit{requestID: "r", provider: "p", ts: "2026-09-16T05:00:00.000000000Z", model: "m", credits: 10})
			drainRollup(t, store)
			var viewSQL string
			if err := store.db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='view' AND name='` + payableCreditsView + `'`).Scan(&viewSQL); err != nil {
				t.Fatal(err)
			}
			markAll := providerEarningsRollupTriggerSet(false)
			if got := earningsRollupDigest(4, viewSQL, markAll); got != v4Fingerprint {
				t.Fatalf("derived fingerprint=%s, want the one version 4 stores", got)
			}
			for _, tr := range markAll {
				if _, err := store.db.Exec(`DROP TRIGGER ` + tr.name + `; ` + tr.ddl); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := store.db.Exec(`UPDATE provider_earnings_rollup_state SET fingerprint = ?;`+tc.before, v4Fingerprint); err != nil {
				t.Fatal(err)
			}
			epoch := scalar(t, store.db, `SELECT epoch FROM provider_earnings_rollup_state`)
			restarted, err := NewStore(reqStore.DB())
			if err != nil {
				t.Fatal(err)
			}
			if got := scalar(t, store.db, `SELECT epoch FROM provider_earnings_rollup_state`); got != epoch+tc.reset {
				t.Fatalf("epoch %d -> %d, want +%d", epoch, got, tc.reset)
			}
			for _, tr := range providerEarningsRollupTriggers() {
				var ddl string
				if err := store.db.QueryRow(`SELECT sql FROM sqlite_master WHERE type='trigger' AND name = ?`, tr.name).Scan(&ddl); err != nil || ddl != tr.ddl {
					t.Fatalf("trigger %s not upgraded: %v", tr.name, err)
				}
			}
			drainRollup(t, restarted)
			checkRollupMatchesView(t, restarted, []string{"p"}, rollupTestWindows(time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC)))
		})
	}
}

// A transaction that has spent its target duration commits, and the rest of
// the batch follows in further transactions, for both jobs: the first asks for
// all four requests and stops after one.
func TestRetentionSplitsBatchesThatHoldTheWriterTooLong(t *testing.T) {
	ctx := context.Background()
	f := newRetentionFixture(t, true)
	for _, id := range []string{"first", "a", "b", "c", "d"} {
		f.seed(t, id)
	}
	if n, err := f.store.MirrorPendingRouteSnapshots(ctx, 100); err != nil || n != 5 {
		t.Fatalf("mirror n=%d err=%v", n, err)
	}
	f.settle(t)
	payable := scalar(t, f.store.db, `SELECT SUM(provider_credits) FROM spec022_payable_request_credits`)
	opts := retentionTestOptions(t.TempDir(), nil)
	opts.BatchSize, opts.MaxWriteHold = 50, time.Nanosecond
	report, err := f.store.RunEvidenceRetention(ctx, opts)
	if err != nil || report.DeletedRequests != 4 || report.DeleteBatches != 4 || report.RouteJournalDeletedRows != 4 {
		t.Fatalf("report=%+v err=%v, want one request per transaction", report, err)
	}
	if got := scalar(t, f.store.db, `SELECT SUM(provider_credits) FROM spec022_payable_request_credits`); got != payable {
		t.Fatalf("payable=%d want %d", got, payable)
	}
	f.addLaterWindows(t, 6)
	f.payAll(t)
	rollupOpts := ledgerRollupTestOptions(t.TempDir())
	rollupOpts.BatchSize, rollupOpts.MaxWriteHold = 50, time.Nanosecond
	rolled, err := f.store.RunLedgerRollup(ctx, rollupOpts)
	if err != nil || rolled.RolledRequests != 4 || rolled.Batches != 4 {
		t.Fatalf("rollup=%+v err=%v", rolled, err)
	}
}

// fakePacer is a pacer whose clock only moves when it sleeps; slept collects
// each sleep.
func fakePacer(t *testing.T, store *Store, maxHold, pause time.Duration, maxBatch int) (p *retentionPacer, clock *time.Time, slept *[]time.Duration) {
	t.Helper()
	p = newRetentionPacer(context.Background(), store.db, "test", maxHold, pause, maxBatch)
	p.walPath = ""
	clock, slept = new(time.Time), new([]time.Duration)
	*clock = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	p.now = func() time.Time { return *clock }
	p.sleep = func(ctx context.Context, d time.Duration) error {
		*clock = clock.Add(d)
		*slept = append(*slept, d)
		return ctx.Err()
	}
	return p, clock, slept
}

func TestRetentionPacerSizesTransactions(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	p, clock, _ := fakePacer(t, store, 50*time.Millisecond, 0, 50)
	if p.size != 5 {
		t.Fatalf("first transaction=%d requests want 5", p.size)
	}
	for _, step := range []struct {
		hold    time.Duration
		n, want int
	}{
		{10 * time.Millisecond, 5, 10}, // room left: ask for twice as many
		{40 * time.Millisecond, 10, 20},
		{49 * time.Millisecond, 40, 50}, // never above batch_size
		{60 * time.Millisecond, 7, 7},   // stopped itself at the target
		{time.Second, 7, 3},             // far over
		{time.Second, 1, 1},             // one request is never split
		{26 * time.Millisecond, 1, 2},   // and it recovers
	} {
		h := p.begin()
		if h.spent(1) {
			t.Fatal("spent before any time passed")
		}
		*clock = clock.Add(step.hold)
		if h.spent(0) || h.spent(1) != (step.hold >= 50*time.Millisecond) {
			t.Fatalf("hold %s: spent(0)=%v spent(1)=%v", step.hold, h.spent(0), h.spent(1))
		}
		h.end(step.n)
		if p.size != step.want {
			t.Fatalf("after %d requests in %s: size=%d want %d", step.n, step.hold, p.size, step.want)
		}
	}
	if p.longestHold != time.Second {
		t.Fatalf("longest hold=%s", p.longestHold)
	}
}

// The pause is batch_pause_ms after a transaction a live write waited for and
// follows the transaction's own duration otherwise.
func TestRetentionPacerBacksOffWhenALiveWriteWaits(t *testing.T) {
	ctx := context.Background()
	_, store := newRequestAndBillingStores(t)
	store.db.SetMaxOpenConns(1)
	const pause = 200 * time.Millisecond
	p, clock, slept := fakePacer(t, store, 0, pause, 50)
	wait := func(want ...time.Duration) {
		t.Helper()
		*slept = nil
		if err := p.wait(ctx, time.Hour); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(*slept, want) {
			t.Fatalf("slept %v want %v", *slept, want)
		}
	}
	wait() // nothing before the first transaction
	h := p.begin()
	*clock = clock.Add(30 * time.Millisecond)
	h.end(1)
	if p.contended {
		t.Fatal("uncontended transaction counted as contended")
	}
	wait(60 * time.Millisecond)
	conn, err := store.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	h = p.begin()
	waits := store.db.Stats().WaitCount
	done := make(chan error, 1)
	go func() { _, err := store.db.Exec(`SELECT 1`); done <- err }()
	for store.db.Stats().WaitCount == waits {
		time.Sleep(time.Millisecond)
	}
	*clock = clock.Add(30 * time.Millisecond)
	h.end(1)
	conn.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !p.contended || p.contendedBatches != 1 {
		t.Fatal("a queued live write was not seen")
	}
	wait(pause)
}

// No transaction starts while the WAL is oversized. A WAL that stays oversized
// only delays the run, until it is several times too large.
func TestRetentionPacerWaitsForTheWALToShrink(t *testing.T) {
	ctx := context.Background()
	_, store := newRequestAndBillingStores(t)
	path := filepath.Join(t.TempDir(), "db")
	for _, tc := range []struct {
		name            string
		size, shrinkAt  int // WAL bytes; the sleep after which it shrinks (0: never)
		recentTimeout   bool
		remaining, want time.Duration
	}{
		{name: "at the limit", size: 10, remaining: time.Hour},
		{name: "shrinks", size: 11, shrinkAt: 3, remaining: time.Hour, want: 3 * retentionWALPoll},
		{name: "stays oversized", size: 11, remaining: time.Hour, want: retentionWALWaitMax},
		{name: "soon after a wait that ran out", size: 11, recentTimeout: true, remaining: time.Hour},
		{name: "budget ends first", size: 11, remaining: 2 * time.Second, want: 2 * time.Second},
		{name: "far too large", size: 41, recentTimeout: true, remaining: time.Hour, want: time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, clock, _ := fakePacer(t, store, 0, 0, 1)
			p.walPath, p.walLimit = path, 10
			write := func(n int) {
				t.Helper()
				if err := os.WriteFile(path+"-wal", make([]byte, n), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			write(tc.size)
			if tc.recentTimeout {
				p.walNoWaitTo = clock.Add(time.Minute)
			}
			sleep, n := p.sleep, 0
			p.sleep = func(ctx context.Context, d time.Duration) error {
				if n++; n == tc.shrinkAt {
					write(0)
				}
				return sleep(ctx, d)
			}
			if err := p.wait(ctx, tc.remaining); err != nil || p.walWaited != tc.want {
				t.Fatalf("waited %s want %s err=%v", p.walWaited, tc.want, err)
			}
			if tc.name != "stays oversized" {
				return
			}
			if err := p.wait(ctx, tc.remaining); err != nil || p.walWaited != tc.want {
				t.Fatalf("waited again right after a wait that ran out: %s err=%v", p.walWaited, err)
			}
			p.walNoWaitTo = time.Time{}
			p.mayRun = func() error { return ErrEvidenceRetentionDisabled }
			if err := p.wait(ctx, tc.remaining); !errors.Is(err, ErrEvidenceRetentionDisabled) || p.walWaited != tc.want+retentionWALPoll {
				t.Fatalf("a disabled job kept waiting: %s err=%v", p.walWaited, err)
			}
			canceled, cancel := context.WithCancel(ctx)
			cancel()
			if err := p.wait(canceled, tc.remaining); err == nil {
				t.Fatal("a cancelled run kept waiting")
			}
		})
	}
}

func TestRetentionPacerWatchesTheMainDatabaseWAL(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	want, err := mainDatabaseFile(context.Background(), store.db)
	if err != nil {
		t.Fatal(err)
	}
	p := newRetentionPacer(context.Background(), store.db, "test", 0, 0, 1)
	if p.walPath != want || p.maxHold != retentionMaxWriteHold {
		t.Fatalf("pacer=%s want WAL of %q and the default hold", fmt.Sprintf("%+v", p), want)
	}
}

// insertTestEvidenceArchive records archive 1, which test tombstones reference.
func insertTestEvidenceArchive(t *testing.T, store *Store) {
	t.Helper()
	if _, err := store.db.Exec(`
INSERT INTO settlement_evidence_archives (id, file_name, sha256, size_bytes, request_count, row_counts_json, cutoff_window_end_utc, status, created_at_utc, updated_at_utc)
VALUES (1, 'a.jsonl.gz', ?, 1, 1, '{}', '', 'deleted', '', '')`, strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
}

// A run in progress delays the nightly run instead of cancelling it.
func TestNightlyRetentionWaitsForARunInProgress(t *testing.T) {
	f := newRetentionFixture(t, false)
	f.store.evidenceRetentionRun.Lock()
	calls := 0
	err := waitWhileRetentionBusy(context.Background(), time.Microsecond, func() error {
		if calls++; calls == 3 {
			f.store.evidenceRetentionRun.Unlock()
		}
		_, err := f.store.RunEvidenceRetention(context.Background(), retentionTestOptions(t.TempDir(), nil))
		return err
	})
	if err != nil || calls != 3 {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
	f.store.evidenceRetentionRun.Lock()
	defer f.store.evidenceRetentionRun.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	err = waitWhileRetentionBusy(ctx, time.Hour, func() error {
		cancel()
		_, err := f.store.RunEvidenceRetention(ctx, retentionTestOptions(t.TempDir(), nil))
		return err
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("shutdown did not end the wait: %v", err)
	}
}
