package billing

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/augstar/macprovider-coordinator/internal/sqliteutil"
)

// The live-read statements take every gap as one bound JSON array. Each gap
// must still be an index range on both sides: a missing upper bound would
// read the provider's history from each gap's start to the end.
func TestEarningsLiveReadStatementsSeekEachGap(t *testing.T) {
	db := openBillingSchemaForPlanTest(t)
	bounds, err := earningsGapsJSON([]earningsGap{{hi: "2026-12-01T00"}, {lo: "2026-12-01T01", hi: "2026-12-01T05"}, {lo: "2026-12-01T06"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, query, want string
	}{
		{"payable", earningsLivePayableSQL, "SEARCH lrc USING INDEX idx_lrc_provider_ts (provider_id=? AND ts_utc>? AND ts_utc<?)"},
		{"fault", earningsLiveFaultSQL, "SEARCH c USING INDEX idx_lrc_provider_ts (provider_id=? AND ts_utc>? AND ts_utc<?)"},
		{"rollup", earningsLiveRollupSQL, "SEARCH r USING INDEX idx_lsr_provider_hour (provider_id=? AND hour_utc>? AND hour_utc<?)"},
	} {
		plan := explainBillingPlan(t, db, tc.query, bounds, "provider-a")
		if !strings.Contains(plan, tc.want) {
			t.Fatalf("%s live read does not seek each gap on both sides:\n%s", tc.name, plan)
		}
		if !strings.HasPrefix(plan, "SCAN g VIRTUAL TABLE") {
			t.Fatalf("%s live read must drive from the gap list:\n%s", tc.name, plan)
		}
		for _, line := range strings.Split(plan, "\n") {
			if strings.HasPrefix(line, "SCAN ") && !strings.HasPrefix(line, "SCAN g ") {
				t.Fatalf("%s live read scans a table:\n%s", tc.name, plan)
			}
		}
	}
	for _, tc := range []struct{ name, query string }{
		{"clean hours", earningsCleanHoursSQL},
		{"cached cells", earningsCachedCellsSQL},
	} {
		var plan string
		if tc.query == earningsCleanHoursSQL {
			plan = explainBillingPlan(t, db, tc.query, 1, "2026-12-01T00:00:00.000Z", "provider-a")
		} else {
			plan = explainBillingPlan(t, db, tc.query, "provider-a")
		}
		if !strings.Contains(plan, "USING PRIMARY KEY (provider_id=?)") {
			t.Fatalf("%s read does not seek the provider's primary key range:\n%s", tc.name, plan)
		}
	}
}

// Unbounded gap sides must select exactly what omitting the predicate did.
func TestEarningsGapsJSONBounds(t *testing.T) {
	got, err := earningsGapsJSON([]earningsGap{{}, {lo: "2026-12-01T01", hi: "2026-12-01T05"}})
	if err != nil {
		t.Fatal(err)
	}
	want := `[["",null,"",null],["2026-12-01T01:00:00.000000000Z","2026-12-01T05:00:00.000000000Z","2026-12-01T01","2026-12-01T05"]]`
	if got != want {
		t.Fatalf("gaps json=%s want %s", got, want)
	}
}

// Cached and dirty hours interleave at random, so one read has many gaps,
// including a leading and a trailing one. The rollup path must equal the
// view for every window, before and after a drain.
func TestProviderEarningsRollupManyGapsMatchView(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	createAuditLogForTest(t, store.db)
	rng := rand.New(rand.NewSource(42))
	start := time.Date(2026, 9, 10, 0, 0, 0, 0, time.UTC)
	models := []string{"m-a", "m-b", "m-c"}
	n := 0
	for h := 0; h < 7*24; h++ {
		if rng.Intn(3) == 0 {
			continue // hours with no rows at all
		}
		for i := 0; i < 1+rng.Intn(3); i++ {
			c := rollupCredit{
				requestID: fmt.Sprintf("g-%d", n),
				provider:  []string{"p-a", "p-b"}[rng.Intn(2)],
				ts:        sqliteTimeText(start.Add(time.Duration(h)*time.Hour + time.Duration(rng.Intn(3600))*time.Second)),
				model:     models[rng.Intn(len(models))],
				credits:   int64(1 + rng.Intn(100)),
			}
			if rng.Intn(7) == 0 {
				c.fault = "breaker_qualifying"
			}
			if rng.Intn(9) == 0 {
				c.quarantined = true
			}
			insertRollupCredit(t, store.db, c)
			n++
		}
	}
	providers := []string{"p-a", "p-b", "p-none"}
	wins := rollupTestWindows(time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC))
	wins = append(wins, rollupTestWindows(time.Date(2026, 9, 12, 0, 0, 0, 0, time.UTC))...)
	drainRollup(t, store)
	for round := 0; round < 4; round++ {
		// Dirty a random third of the credits' hours, always including the
		// first and the last hour so the leading and trailing gaps are read.
		if _, err := store.db.Exec(`
UPDATE ledger_request_credits SET provider_credits = provider_credits + 1
 WHERE abs(random()) % 3 = 0
    OR ts_utc = (SELECT MIN(ts_utc) FROM ledger_request_credits)
    OR ts_utc = (SELECT MAX(ts_utc) FROM ledger_request_credits)`); err != nil {
			t.Fatal(err)
		}
		dirty := scalar(t, store.db, `SELECT COUNT(*) FROM provider_earnings_rollup_buckets WHERE gen != computed_gen`)
		clean := scalar(t, store.db, `SELECT COUNT(*) FROM provider_earnings_rollup_buckets WHERE gen = computed_gen`)
		if dirty < 10 || clean < 10 {
			t.Fatalf("round %d: want interleaved hours, dirty=%d clean=%d", round, dirty, clean)
		}
		checkRollupMatchesView(t, store, providers, wins)
		drainRollup(t, store)
		checkRollupMatchesView(t, store, providers, wins)
	}
}

// Without a separate read pool, the billing store reads on its one-connection
// writer pool. Preparing a statement while a read transaction holds that
// connection would wait forever, so a read must finish and later reads must
// use the cache.
func TestProviderEarningsReadStatementCacheOnSingleConnectionPool(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	if got := store.reader().Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("fixture pool max open connections=%d, want the single-connection writer pool", got)
	}
	insertRollupCredit(t, store.db, rollupCredit{requestID: "c-1", provider: "p", ts: "2026-09-16T01:00:00.000000000Z", model: "m", credits: 5})
	drainRollup(t, store)
	insertRollupCredit(t, store.db, rollupCredit{requestID: "c-2", provider: "p", ts: "2026-09-16T03:00:00.000000000Z", model: "m", credits: 7})
	win := rollupTestWindows(time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC))[0]
	for i := 0; i < 3; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		got, ok, err := store.providerEarningsFromRollup(ctx, "p", win)
		cancel()
		if err != nil || !ok {
			t.Fatalf("read %d: ok=%v err=%v", i, ok, err)
		}
		if got.total != 12 {
			t.Fatalf("read %d: total=%d want 12", i, got.total)
		}
	}
	store.readStmts.mu.Lock()
	defer store.readStmts.mu.Unlock()
	for _, q := range []string{earningsLivePayableSQL, earningsLiveFaultSQL, earningsLiveRollupSQL, earningsCleanHoursSQL, earningsCachedCellsSQL} {
		if _, ok := store.readStmts.m[readStmtKey{db: store.reader(), query: q}]; !ok {
			t.Fatalf("statement not cached after repeated reads:\n%s", q)
		}
	}
}

// The cache never holds more than readStmtCacheMax statements; past it,
// queries keep running unprepared.
func TestReadStmtCacheIsBounded(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	for round := 0; round < 2; round++ {
		tx, err := store.beginCachedRead(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < readStmtCacheMax+10; i++ {
			var v int
			if err := tx.QueryRowContext(ctx, fmt.Sprintf("SELECT %d", i)).Scan(&v); err != nil || v != i {
				t.Fatalf("query %d: v=%d err=%v", i, v, err)
			}
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
	store.readStmts.mu.Lock()
	defer store.readStmts.mu.Unlock()
	if got := len(store.readStmts.m) + len(store.readStmts.wanted); got > readStmtCacheMax {
		t.Fatalf("cache holds %d statements, max %d", got, readStmtCacheMax)
	}
	if len(store.readStmts.m) != readStmtCacheMax {
		t.Fatalf("cache prepared %d statements, want it filled to %d", len(store.readStmts.m), readStmtCacheMax)
	}
}

// Settled rollups across many gaps: the multi-gap statement must return,
// per hour and model, what an independent per-gap query with the old
// omitted-predicate bounds returns, including the open leading and trailing
// gaps.
func TestEarningsLiveRollupReadAcrossGapsMatchesPerGapQuery(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	rng := rand.New(rand.NewSource(9))
	start := time.Date(2026, 9, 10, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 300; i++ {
		hour := earningsHourKey(start.Add(time.Duration(rng.Intn(96)) * time.Hour))
		fault := "none"
		if rng.Intn(4) == 0 {
			fault = "breaker_qualifying"
		}
		n := int64(1 + rng.Intn(5))
		if _, err := store.db.Exec(`
INSERT OR IGNORE INTO ledger_settled_rollups(settlement_id, provider_id, hour_utc, model, fault_flag, credit_count, gross_credits, provider_credits, operator_credits, min_ts_utc, max_ts_utc)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?)`, i, []string{"p-a", "p-b"}[rng.Intn(2)], hour, []string{"m-a", "m-b"}[rng.Intn(2)], fault, n, 10*n, 9*n, hour+":00:00Z", hour+":59:59Z"); err != nil {
			t.Fatal(err)
		}
	}
	// Clean hours at random; gaps are the runs between them.
	var gaps []earningsGap
	lo := ""
	for h := 0; h < 96; h++ {
		if rng.Intn(3) != 0 {
			continue
		}
		hour := earningsHourKey(start.Add(time.Duration(h) * time.Hour))
		if lo != hour {
			gaps = append(gaps, earningsGap{lo: lo, hi: hour})
		}
		lo = earningsHourKey(start.Add(time.Duration(h+1) * time.Hour))
	}
	gaps = append(gaps, earningsGap{lo: lo})
	if len(gaps) < 10 || gaps[0].lo != "" || gaps[len(gaps)-1].hi != "" {
		t.Fatalf("fixture gaps not interleaved: %d", len(gaps))
	}
	ctx := context.Background()
	for _, provider := range []string{"p-a", "p-b", "p-none"} {
		got, err := computeEarningsBucketsInGaps(ctx, store.db, provider, gaps)
		if err != nil {
			t.Fatal(err)
		}
		want := earningsBuckets{}
		for _, g := range gaps {
			q := `SELECT hour_utc, model, SUM(credit_count), SUM(provider_credits), SUM(CASE WHEN fault_flag != 'none' THEN credit_count ELSE 0 END) FROM ledger_settled_rollups WHERE provider_id = ?`
			args := []any{provider}
			if g.lo != "" {
				q += ` AND hour_utc >= ?`
				args = append(args, g.lo)
			}
			if g.hi != "" {
				q += ` AND hour_utc < ?`
				args = append(args, g.hi)
			}
			rows, err := store.db.Query(q+` GROUP BY 1, 2`, args...)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var hour, model string
				var a earningsBucketAgg
				if err := rows.Scan(&hour, &model, &a.payableCount, &a.payableCredits, &a.faultCount); err != nil {
					t.Fatal(err)
				}
				want.add(hour, model, func(x *earningsBucketAgg) { *x = a })
			}
			if err := rows.Close(); err != nil {
				t.Fatal(err)
			}
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Fatalf("%s: multi-gap rollup read=%v per-gap=%v", provider, got, want)
		}
		if provider != "p-none" && len(want) == 0 {
			t.Fatalf("%s: fixture put no rollups in any gap", provider)
		}
	}
}

// Production reads go through a read-only pool of several connections
// (SetReadDB). Reads on that pool must equal the view and use the cache.
func TestProviderEarningsReadStatementCacheOnReadOnlyPool(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pool.db")
	reqStore, err := requestlog.OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reqStore.Close() })
	store, err := NewStore(reqStore.DB())
	if err != nil {
		t.Fatal(err)
	}
	readDB, err := sql.Open("sqlite", sqliteutil.ReadOnlyDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = readDB.Close() })
	readDB.SetMaxOpenConns(4)
	store.SetReadDB(readDB)
	for i := 0; i < 24; i += 2 {
		insertRollupCredit(t, store.db, rollupCredit{requestID: fmt.Sprintf("r-%d", i), provider: "p", ts: sqliteTimeText(time.Date(2026, 9, 16, i, 5, 0, 0, time.UTC)), model: "m", credits: int64(i + 1)})
	}
	drainRollup(t, store)
	insertRollupCredit(t, store.db, rollupCredit{requestID: "late", provider: "p", ts: "2026-09-16T07:00:00.000000000Z", model: "m", credits: 100})
	wins := rollupTestWindows(time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC))
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				if _, ok, err := store.providerEarningsFromRollup(context.Background(), "p", wins[0]); err != nil || !ok {
					t.Errorf("concurrent read: ok=%v err=%v", ok, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	checkRollupMatchesView(t, store, []string{"p"}, wins)
	store.readStmts.mu.Lock()
	defer store.readStmts.mu.Unlock()
	if _, ok := store.readStmts.m[readStmtKey{db: readDB, query: earningsLivePayableSQL}]; !ok {
		t.Fatal("live payable statement not cached on the read pool")
	}
}

// A clean bucket at the last four-digit hour makes the next hour sort before
// every other hour, so the gaps would overlap. The read must fall back to the
// view instead of counting a row twice.
func TestProviderEarningsRollupLastHourBucketFallsBack(t *testing.T) {
	ctx := context.Background()
	_, store := newRequestAndBillingStores(t)
	createAuditLogForTest(t, store.db)
	insertRollupCredit(t, store.db, rollupCredit{requestID: "a", provider: "p", ts: "2026-12-01T05:10:00.000000000Z", model: "m", credits: 7})
	id := insertRollupCredit(t, store.db, rollupCredit{requestID: "z", provider: "p", ts: "9999-12-31T23:10:00.000000000Z", model: "m", credits: 3})
	drainRollup(t, store)
	if _, err := store.db.Exec(`UPDATE ledger_request_credits SET ts_utc = '2026-12-01T05:20:00.000000000Z' WHERE id = ?`, id); err != nil {
		t.Fatalf("move credit: %v", err)
	}
	drainRollup(t, store)
	if _, err := store.db.Exec(`UPDATE ledger_request_credits SET provider_credits = provider_credits + 1 WHERE request_id = 'a'`); err != nil {
		t.Fatalf("dirty hour: %v", err)
	}
	win := earningsWindows{week: time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC), today: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	got, ok, err := store.providerEarningsFromRollup(ctx, "p", win)
	if err != nil {
		t.Fatalf("rollup read: %v", err)
	}
	want, err := viewEarningsReference(ctx, store.db, "p", win)
	if err != nil {
		t.Fatalf("view read: %v", err)
	}
	if ok && !reflect.DeepEqual(got, want) {
		t.Fatalf("rollup %+v differs from view %+v", got, want)
	}
}
