package sqlite

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// legacyDailyUsageUsedSQL is the pre-#215 paid-quota usage query, kept as
// the reference the new query must match row for row.
const legacyDailyUsageUsedSQL = `
		SELECT COALESCE(SUM(total_tokens), 0)
		FROM usage_events
		WHERE account_id = ? AND window_date = ?
		  AND NOT EXISTS (
		      SELECT 1 FROM quota_reservations qr
		       WHERE qr.account_id = usage_events.account_id
		         AND qr.request_id = usage_events.request_id
		         AND qr.funding_source = 'allowance')`

func seedDailyUsage(t testing.TB, s *Store, account, day string, n, allowanceEvery int) {
	t.Helper()
	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	created := encodeTime(time.Now().UTC())
	for i := 0; i < n; i++ {
		reqID := fmt.Sprintf("%s-%s-req-%d", account, day, i)
		funding := "quota"
		if allowanceEvery > 0 && i%allowanceEvery == 0 {
			funding = "allowance"
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO quota_reservations(account_id, request_id, window_date, reserved_tokens, settled_tokens, status, expires_at, created_at, funding_source)
			VALUES(?, ?, ?, 100, 100, 'settled', ?, ?, ?)`, account, reqID, day, created, created, funding); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO usage_events(request_id, account_id, window_date, prompt_tokens, completion_tokens, total_tokens, token_source, outcome, created_at)
			VALUES(?, ?, ?, 60, 40, 100, 'provider_reported', 'completed', ?)`, reqID, account, day, created); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestDailyUsagePerfReport(t *testing.T) {
	if os.Getenv("GATEWAY_DAILY_USAGE_PERF") == "" {
		t.Skip("set GATEWAY_DAILY_USAGE_PERF=1 to run")
	}
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "perf.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	finishQuotaDailyUsageBackfill(t, s)
	const day = "2026-12-19"
	seedDailyUsage(t, s, "acct-hot", day, 100_000, 50)
	seedDailyUsage(t, s, "acct-other", day, 20_000, 0)
	seedDailyUsage(t, s, "acct-hot", "2026-12-18", 50_000, 0)
	if _, err := s.db.ExecContext(ctx, `ANALYZE`); err != nil {
		t.Fatal(err)
	}
	const iters = 50
	start := time.Now()
	var legacy int64
	for i := 0; i < iters; i++ {
		if err := s.db.QueryRowContext(ctx, legacyDailyUsageUsedSQL, "acct-hot", day).Scan(&legacy); err != nil {
			t.Fatal(err)
		}
	}
	legacyDur := time.Since(start) / iters
	start = time.Now()
	var used, reserved int64
	for i := 0; i < iters; i++ {
		used, reserved, err = dailyUsageTx(ctx, s.db, "acct-hot", day)
		if err != nil {
			t.Fatal(err)
		}
	}
	newDur := time.Since(start) / iters
	if used != legacy || reserved != 0 {
		t.Fatalf("used=%d legacy=%d reserved=%d", used, legacy, reserved)
	}
	t.Logf("100k-row account-day: legacy used query %v/call, dailyUsageTx %v/call (used=%d)", legacyDur, newDur, used)
}

func legacyDailyUsed(t *testing.T, s *Store, account, day string) int64 {
	t.Helper()
	var v int64
	if err := s.db.QueryRow(legacyDailyUsageUsedSQL, account, day).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// finishQuotaDailyUsageBackfill runs the backfill to its end in the test's
// goroutine (the one Open started may still be running; both take the
// write lock per batch, so they never overlap).
func finishQuotaDailyUsageBackfill(t testing.TB, s *Store) {
	t.Helper()
	if err := s.runQuotaDailyUsageBackfill(context.Background(), 1<<40, 0); err != nil {
		t.Fatal(err)
	}
}

func backfillPending(t testing.TB, s *Store) bool {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM quota_daily_usage_backfill`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n > 0
}

// assertDailyUsageMatchesLegacy checks dailyUsageTx against the legacy
// aggregate and, once no backfill is pending, the stored running total
// itself (dailyUsageTx answers with the aggregate while one is).
func assertDailyUsageMatchesLegacy(t *testing.T, s *Store, accounts, days []string, step string) {
	t.Helper()
	pending := backfillPending(t, s)
	for _, a := range accounts {
		for _, d := range days {
			want := legacyDailyUsed(t, s, a, d)
			got, _, err := dailyUsageTx(context.Background(), s.db, a, d)
			if err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Fatalf("%s: dailyUsage(%s,%s)=%d, legacy aggregate=%d", step, a, d, got, want)
			}
			if pending {
				continue
			}
			var stored int64
			if err := s.db.QueryRow(`SELECT COALESCE((SELECT used_tokens FROM quota_daily_usage WHERE account_id = ? AND window_date = ?), 0)`, a, d).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if stored != want {
				t.Fatalf("%s: quota_daily_usage(%s,%s)=%d, legacy aggregate=%d", step, a, d, stored, want)
			}
		}
	}
}

// randomQuotaWrites drives random writes to usage_events and
// quota_reservations through every path that changes the paid-quota use:
// event insert and delete, allowance reservation insert before or after
// its event, funding flips both ways, reservation delete. after runs after
// each write.
func randomQuotaWrites(t *testing.T, s *Store, seed int64, steps int, accounts, days []string, after func(step int, op string)) {
	t.Helper()
	ctx := context.Background()
	rng := rand.New(rand.NewSource(seed))
	created := encodeTime(time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC))
	type key struct{ account, request string }
	// Start from every row already stored, so writes also hit events a
	// running backfill has not reached yet.
	load := func(table string) []key {
		t.Helper()
		rows, err := s.db.Query(`SELECT account_id, request_id FROM ` + table + ` ORDER BY rowid`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []key
		for rows.Next() {
			var k key
			if err := rows.Scan(&k.account, &k.request); err != nil {
				t.Fatal(err)
			}
			out = append(out, k)
		}
		return out
	}
	events, reservations := load("usage_events"), load("quota_reservations")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := s.db.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for step := 0; step < steps; step++ {
		account := accounts[rng.Intn(len(accounts))]
		day := days[rng.Intn(len(days))]
		reqID := fmt.Sprintf("r-%d-%d", seed, step)
		funding := "quota"
		if rng.Intn(3) == 0 {
			funding = "allowance"
		}
		var op string
		switch n := rng.Intn(10); {
		case n < 3: // reservation then event (the settle order)
			op = "reserve+event"
			exec(`INSERT INTO quota_reservations(account_id, request_id, window_date, reserved_tokens, status, expires_at, created_at, funding_source)
				VALUES(?, ?, ?, 10, 'settled', ?, ?, ?)`, account, reqID, day, created, created, funding)
			reservations = append(reservations, key{account, reqID})
			exec(`INSERT INTO usage_events(request_id, account_id, window_date, prompt_tokens, completion_tokens, total_tokens, token_source, outcome, created_at)
				VALUES(?, ?, ?, 1, 1, ?, 'provider_reported', 'completed', ?)`, reqID, account, day, rng.Intn(500), created)
			events = append(events, key{account, reqID})
		case n < 5: // event without reservation, or before it
			op = "event"
			exec(`INSERT INTO usage_events(request_id, account_id, window_date, prompt_tokens, completion_tokens, total_tokens, token_source, outcome, created_at)
				VALUES(?, ?, ?, 1, 1, ?, 'provider_reported', 'completed', ?)`, reqID, account, day, rng.Intn(500), created)
			events = append(events, key{account, reqID})
		case n < 6 && len(events) > 0: // late reservation for an existing event
			op = "late-reserve"
			e := events[rng.Intn(len(events))]
			exec(`INSERT OR IGNORE INTO quota_reservations(account_id, request_id, window_date, reserved_tokens, status, expires_at, created_at, funding_source)
				VALUES(?, ?, ?, 10, 'settled', ?, ?, ?)`, e.account, e.request, day, created, created, funding)
			reservations = append(reservations, e)
		case n < 8 && len(reservations) > 0: // funding flip (MarkReservationFundingSource)
			op = "flip"
			r := reservations[rng.Intn(len(reservations))]
			if err := s.MarkReservationFundingSource(ctx, r.account, r.request, funding); err != nil && !errors.Is(err, storage.ErrReservationNotFound) {
				t.Fatal(err)
			}
		case n < 9 && len(reservations) > 0: // reservation prune
			op = "reservation-delete"
			i := rng.Intn(len(reservations))
			r := reservations[i]
			exec(`DELETE FROM quota_reservations WHERE account_id = ? AND request_id = ?`, r.account, r.request)
			reservations = append(reservations[:i], reservations[i+1:]...)
		case len(events) > 0: // usage retention delete
			op = "event-delete"
			i := rng.Intn(len(events))
			e := events[i]
			exec(`DELETE FROM usage_events WHERE account_id = ? AND request_id = ?`, e.account, e.request)
			events = append(events[:i], events[i+1:]...)
		default:
			continue
		}
		after(step, op)
	}
}

func openForQuotaDailyUsageTest(t *testing.T, name string) *Store {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), name))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	// Stop the backfill goroutine Open started: these tests drive the
	// backfill themselves, and a goroutine scheduled late would otherwise
	// finish a range a test set up on purpose (Close stops it again, a no-op).
	s.stopQuotaDailyUsageBackfill()
	finishQuotaDailyUsageBackfill(t, s)
	// Retention deletes are floor-guarded by a trigger; the running total
	// must follow any delete, so lift the guard for these tests.
	if _, err := s.db.Exec(`DROP TRIGGER usage_events_no_delete`); err != nil {
		t.Fatal(err)
	}
	return s
}

var (
	quotaTestAccounts = []string{"acct-a", "acct-b", "acct-c"}
	quotaTestDays     = []string{"2026-12-17", "2026-12-18", "2026-12-19"}
	quotaCheckAccts   = append(append([]string{}, quotaTestAccounts...), "acct-none")
	quotaCheckDays    = append(append([]string{}, quotaTestDays...), "2026-12-20")
)

// TestDailyUsageRunningTotalMatchesLegacyAggregate checks, after every
// random write, that the running total equals the legacy aggregate for
// every account and day, including untouched ones.
func TestDailyUsageRunningTotalMatchesLegacyAggregate(t *testing.T) {
	s := openForQuotaDailyUsageTest(t, "eq.db")
	randomQuotaWrites(t, s, 215, 1500, quotaTestAccounts, quotaTestDays, func(step int, op string) {
		assertDailyUsageMatchesLegacy(t, s, quotaCheckAccts, quotaCheckDays, fmt.Sprintf("step %d %s", step, op))
	})
}

// TestQuotaDailyUsageBackfillInterleavedWithWrites installs the triggers on
// a database that already holds events (as on the first start after
// upgrade) and runs the backfill a few rows at a time between random
// writes, including deletes, funding flips and late reservations of events
// not yet backfilled. dailyUsageTx must equal the aggregate throughout and
// the stored total once the backfill ends.
func TestQuotaDailyUsageBackfillInterleavedWithWrites(t *testing.T) {
	ctx := context.Background()
	for _, seed := range []int64{1, 2, 3} {
		s := openForQuotaDailyUsageTest(t, fmt.Sprintf("bf-%d.db", seed))
		// Existing data, then a reinstall as on the first start.
		randomQuotaWrites(t, s, seed*100, 600, quotaTestAccounts, quotaTestDays, func(int, string) {})
		if _, err := s.db.Exec(`DROP TRIGGER quota_daily_usage_event_insert`); err != nil {
			t.Fatal(err)
		}
		if err := s.ensureQuotaDailyUsage(ctx); err != nil {
			t.Fatal(err)
		}
		if !backfillPending(t, s) {
			t.Fatal("reinstall left no backfill pending")
		}
		// Deleting the highest events makes SQLite hand their rowids to the
		// next inserts, so new events land inside the range the backfill
		// still has to read and must be left to it.
		if _, err := s.db.Exec(`DELETE FROM usage_events WHERE rowid IN (SELECT rowid FROM usage_events ORDER BY rowid DESC LIMIT 20)`); err != nil {
			t.Fatal(err)
		}
		finished := false
		randomQuotaWrites(t, s, seed, 600, quotaTestAccounts, quotaTestDays, func(step int, op string) {
			if !finished && step%3 == 0 {
				done, err := s.backfillQuotaDailyUsageBatch(ctx, 7)
				if err != nil {
					t.Fatal(err)
				}
				finished = done
			}
			assertDailyUsageMatchesLegacy(t, s, quotaCheckAccts, quotaCheckDays, fmt.Sprintf("seed %d step %d %s", seed, step, op))
		})
		finishQuotaDailyUsageBackfill(t, s)
		if backfillPending(t, s) {
			t.Fatal("backfill still pending")
		}
		assertDailyUsageMatchesLegacy(t, s, quotaCheckAccts, quotaCheckDays, fmt.Sprintf("seed %d after backfill", seed))
		// And it stays equal under further writes.
		randomQuotaWrites(t, s, seed+1000, 300, quotaTestAccounts, quotaTestDays, func(step int, op string) {
			assertDailyUsageMatchesLegacy(t, s, quotaCheckAccts, quotaCheckDays, fmt.Sprintf("seed %d post step %d %s", seed, step, op))
		})
	}
}

// TestQuotaDailyUsageRebuildsWhenTriggersMissingOrChanged checks that Migrate
// reinstalls and the backfill recomputes the running total when a trigger
// is missing or its text differs, and that a start with current triggers
// writes nothing.
func TestQuotaDailyUsageRebuildsWhenTriggersMissingOrChanged(t *testing.T) {
	ctx := context.Background()
	s := openForQuotaDailyUsageTest(t, "rebuild.db")
	seedDailyUsage(t, s, "acct-r", "2026-12-19", 300, 7)
	want := legacyDailyUsed(t, s, "acct-r", "2026-12-19")
	stored := func() int64 {
		t.Helper()
		var v int64
		if err := s.db.QueryRow(`SELECT COALESCE((SELECT used_tokens FROM quota_daily_usage WHERE account_id = 'acct-r' AND window_date = '2026-12-19'), 0)`).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if got := stored(); got != want {
		t.Fatalf("running total %d want %d", got, want)
	}
	// A DB from before the running total: no triggers, stale rows.
	for _, trigger := range quotaDailyUsageTriggers {
		if _, err := s.db.Exec(`DROP TRIGGER ` + trigger.name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(`UPDATE quota_daily_usage SET used_tokens = 1`); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := dailyUsageTx(ctx, s.db, "acct-r", "2026-12-19"); got != want {
		t.Fatalf("during backfill used=%d want %d", got, want)
	}
	finishQuotaDailyUsageBackfill(t, s)
	if got := stored(); got != want {
		t.Fatalf("after rebuild running total=%d want %d", got, want)
	}
	// A changed trigger body is replaced and the table recomputed.
	if _, err := s.db.Exec(`DROP TRIGGER quota_daily_usage_event_insert`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER quota_daily_usage_event_insert AFTER INSERT ON usage_events BEGIN SELECT 1; END`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE quota_daily_usage SET used_tokens = 2`); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	finishQuotaDailyUsageBackfill(t, s)
	if got := stored(); got != want {
		t.Fatalf("after changed-trigger rebuild running total=%d want %d", got, want)
	}
	// Current triggers: Migrate writes nothing (a planted value survives).
	if _, err := s.db.Exec(`UPDATE quota_daily_usage SET used_tokens = 3`); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if backfillPending(t, s) || stored() != 3 {
		t.Fatalf("Migrate reinstalled a current table: pending=%v used=%d", backfillPending(t, s), stored())
	}
}

// TestQuotaDailyUsageRebuildPerfReport times the first start after the
// upgrade on a large database. Set GATEWAY_REBUILD_ROWS (for example
// 5000000) to run it: every usage event gets a reservation row (one in fifty
// allowance-funded), spread over 5,000 accounts and 35 days. It reports the
// install transaction, the backfill's total and longest batch, and a later
// start.
func TestQuotaDailyUsageRebuildPerfReport(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("GATEWAY_REBUILD_ROWS"))
	if n <= 0 {
		t.Skip("set GATEWAY_REBUILD_ROWS to run")
	}
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "rebuild-perf.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	finishQuotaDailyUsageBackfill(t, s)
	for _, trigger := range quotaDailyUsageTriggers {
		if _, err := s.db.Exec(`DROP TRIGGER ` + trigger.name); err != nil {
			t.Fatal(err)
		}
	}
	seedStart := time.Now()
	created := encodeTime(time.Now().UTC())
	if _, err := s.db.Exec(`
		WITH RECURSIVE seq(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM seq WHERE i + 1 < ?)
		INSERT INTO quota_reservations(account_id, request_id, window_date, reserved_tokens, settled_tokens, status, expires_at, created_at, funding_source)
		SELECT 'acct-' || (i % 5000), 'req-' || i, date('2026-11-15', '+' || ((i / 5000) % 35) || ' days'), 100, 100, 'settled', ?, ?,
		       CASE WHEN i % 50 = 0 THEN 'allowance' ELSE 'quota' END
		  FROM seq`, n, created, created); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`
		INSERT INTO usage_events(request_id, account_id, window_date, prompt_tokens, completion_tokens, total_tokens, token_source, outcome, created_at)
		SELECT request_id, account_id, window_date, 60, 40, 100, 'provider_reported', 'completed', ?
		  FROM quota_reservations`, created); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`ANALYZE`); err != nil {
		t.Fatal(err)
	}
	seeded := time.Since(seedStart)
	start := time.Now()
	if err := s.ensureQuotaDailyUsage(ctx); err != nil {
		t.Fatal(err)
	}
	install := time.Since(start)
	start = time.Now()
	var longest time.Duration
	batches := 0
	for {
		b := time.Now()
		done, err := s.backfillQuotaDailyUsageBatch(ctx, quotaDailyUsageBackfillBatchRows)
		if err != nil {
			t.Fatal(err)
		}
		batches++
		longest = max(longest, time.Since(b))
		if done {
			break
		}
	}
	backfill := time.Since(start)
	start = time.Now()
	if err := s.ensureQuotaDailyUsage(ctx); err != nil {
		t.Fatal(err)
	}
	steady := time.Since(start)
	var groups int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM quota_daily_usage`).Scan(&groups); err != nil {
		t.Fatal(err)
	}
	assertDailyUsageMatchesLegacy(t, s, []string{"acct-0", "acct-49", "acct-4999"}, []string{"2026-11-15", "2026-12-19"}, "rebuild")
	t.Logf("%d usage_events (+%d reservations): seed %v; install transaction %v; backfill %v in %d batches of %d rows, longest batch %v (pauses of %v between batches not included); %d account-days; later starts %v",
		n, n, seeded.Round(time.Millisecond), install.Round(time.Microsecond), backfill.Round(time.Millisecond), batches,
		quotaDailyUsageBackfillBatchRows, longest.Round(time.Millisecond), quotaDailyUsageBackfillPause, groups, steady.Round(time.Microsecond))
}

// TestQuotaDailyUsageDropMarksPending checks that a table rebuild's trigger
// drop sends every reader back to the aggregate until the next start, that
// no backfill advances meanwhile, and that the reinstall recomputes it.
func TestQuotaDailyUsageDropMarksPending(t *testing.T) {
	ctx := context.Background()
	s := openForQuotaDailyUsageTest(t, "drop.db")
	seedDailyUsage(t, s, "acct-a", "2026-12-19", 50, 4)
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := dropQuotaDailyUsageTriggersTx(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// A write the triggers no longer see.
	if _, err := s.db.Exec(`INSERT INTO usage_events(request_id, account_id, window_date, prompt_tokens, completion_tokens, total_tokens, token_source, outcome, created_at)
		VALUES('late-1', 'acct-a', '2026-12-19', 1, 1, 777, 'provider_reported', 'completed', ?)`, encodeTime(time.Now().UTC())); err != nil {
		t.Fatal(err)
	}
	if !backfillPending(t, s) {
		t.Fatal("drop left no pending marker")
	}
	assertDailyUsageMatchesLegacy(t, s, quotaCheckAccts, []string{"2026-12-19"}, "after drop")
	if _, err := s.backfillQuotaDailyUsageBatch(ctx, 10); !errors.Is(err, errQuotaDailyUsageTriggersMissing) {
		t.Fatalf("backfill with triggers missing: err=%v", err)
	}
	if err := s.ensureQuotaDailyUsage(ctx); err != nil {
		t.Fatal(err)
	}
	finishQuotaDailyUsageBackfill(t, s)
	assertDailyUsageMatchesLegacy(t, s, quotaCheckAccts, []string{"2026-12-19"}, "after reinstall")
}

// TestQuotaDailyUsagePendingAtStartRestarts checks that a backfill left
// unfinished is restarted from the beginning, not resumed from a cursor
// that may no longer name the same rows.
func TestQuotaDailyUsagePendingAtStartRestarts(t *testing.T) {
	ctx := context.Background()
	s := openForQuotaDailyUsageTest(t, "restart.db")
	seedDailyUsage(t, s, "acct-a", "2026-12-19", 40, 3)
	// A pending range whose cursor and partial total are wrong.
	for _, stmt := range []string{
		`INSERT INTO quota_daily_usage_backfill(id, cursor, max_rowid) VALUES(1, 30, 40)`,
		`UPDATE quota_daily_usage SET used_tokens = used_tokens + 12345`,
	} {
		if _, err := s.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ensureQuotaDailyUsage(ctx); err != nil {
		t.Fatal(err)
	}
	var cursor int64
	if err := s.db.QueryRow(`SELECT cursor FROM quota_daily_usage_backfill`).Scan(&cursor); err != nil || cursor != 0 {
		t.Fatalf("cursor=%d err=%v, want a fresh range", cursor, err)
	}
	finishQuotaDailyUsageBackfill(t, s)
	assertDailyUsageMatchesLegacy(t, s, quotaCheckAccts, []string{"2026-12-19"}, "after restart")
}

// TestQuotaDailyUsageReservationKeyUpdate covers the update trigger for a
// change of account_id or request_id (no gateway path does this today).
func TestQuotaDailyUsageReservationKeyUpdate(t *testing.T) {
	s := openForQuotaDailyUsageTest(t, "keyupd.db")
	created := encodeTime(time.Now().UTC())
	for _, ev := range []struct {
		acct, req string
		tokens    int
	}{{"acct-a", "r1", 100}, {"acct-a", "r2", 50}, {"acct-b", "r2", 30}} {
		if _, err := s.db.Exec(`INSERT INTO usage_events(request_id, account_id, window_date, prompt_tokens, completion_tokens, total_tokens, token_source, outcome, created_at)
			VALUES(?, ?, '2026-12-19', 1, 1, ?, 'provider_reported', 'completed', ?)`, ev.req, ev.acct, ev.tokens, created); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(`INSERT INTO quota_reservations(account_id, request_id, window_date, reserved_tokens, status, expires_at, created_at, funding_source)
		VALUES('acct-a', 'r1', '2026-12-19', 10, 'settled', ?, ?, 'allowance')`, created, created); err != nil {
		t.Fatal(err)
	}
	accts, days := []string{"acct-a", "acct-b"}, []string{"2026-12-19"}
	assertDailyUsageMatchesLegacy(t, s, accts, days, "allowance on r1")
	for _, stmt := range []string{
		`UPDATE quota_reservations SET request_id = 'r2' WHERE account_id = 'acct-a' AND request_id = 'r1'`,
		`UPDATE quota_reservations SET account_id = 'acct-b' WHERE account_id = 'acct-a' AND request_id = 'r2'`,
		`UPDATE quota_reservations SET account_id = 'acct-a', request_id = 'r1' WHERE account_id = 'acct-b' AND request_id = 'r2'`,
	} {
		if _, err := s.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
		assertDailyUsageMatchesLegacy(t, s, accts, days, stmt)
	}
}
