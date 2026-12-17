package billing

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
	"testing"
	"time"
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

// The coordinator's billing store runs on a one-connection pool. Preparing a
// statement while a read transaction holds that connection would wait
// forever, so a read must finish and later reads must use the cache.
func TestProviderEarningsReadStatementCacheOnSingleConnectionPool(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	if got := store.reader().Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("fixture pool max open connections=%d, want the production single connection", got)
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
