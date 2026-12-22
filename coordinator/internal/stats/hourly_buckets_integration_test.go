//go:build integration

package stats_test

// Hourly bucket read path (migration 037, rollup/buckets.go).
//
// The bucket path must return exactly what the raw-row query returns, for
// every window shape the rollup uses, whether hours are clean, dirty, or
// partly drained, and across inserts, corrections, hour moves and deletes.

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand"
	"reflect"
	"testing"
	"time"

	statsrollup "github.com/augstar/macprovider-coordinator/internal/stats/rollup"
)

type bucketWindow struct {
	name     string
	lo, hi   *time.Time
	provider string
}

func tp(t time.Time) *time.Time { return &t }

func seedBucketLedger(t *testing.T, db *sql.DB, rng *rand.Rand, base time.Time, n int) {
	t.Helper()
	providers := []string{"p_a", "p_b", "p_c", "p_unauth"}
	sources := []string{"provider_reported", "provider_reported", "byte_estimated", "null_error"}
	for i := 0; i < n; i++ {
		// Spread over ~9 days with sub-second offsets, some exactly on
		// hour boundaries.
		ts := base.Add(time.Duration(rng.Int63n(int64(9 * 24 * time.Hour)))).Truncate(time.Microsecond)
		if i%17 == 0 {
			ts = ts.Truncate(time.Hour)
		}
		usage := sources[rng.Intn(len(sources))]
		var completion, estimated sql.NullInt64
		switch usage {
		case "provider_reported":
			completion = sql.NullInt64{Int64: rng.Int63n(500), Valid: true}
		case "byte_estimated":
			estimated = sql.NullInt64{Int64: rng.Int63n(500), Valid: true}
		}
		fault := "none"
		if i%23 == 0 {
			fault = "breaker_qualifying"
		}
		credits := rng.Int63n(10_000)
		if usage == "null_error" {
			credits = 0
		}
		if _, err := db.ExecContext(context.Background(), `
            INSERT INTO ledger_request_credits
                (request_id, attempt_n, provider_id, ts_utc, prompt_tokens, completion_tokens,
                 estimated_completion_tokens, usage_source, provider_credits, fault_flag, quarantined)
            VALUES ($1, 0, $2, $3, $4, $5, $6, $7, $8, $9, $10)
        `, fmt.Sprintf("req-%d", i), providers[rng.Intn(len(providers))], ts,
			rng.Int63n(1000), completion, estimated, usage, credits, fault, i%29 == 0); err != nil {
			t.Fatalf("seed ledger %d: %v", i, err)
		}
	}
}

// seedDuplicateRequests adds requests with several ledger rows (retries):
// same provider across an hour boundary, two providers in one hour, two
// providers across days, one qualifying + one faulted, three attempts, and
// a multi-row request whose second row is on an unauthenticated provider.
func seedDuplicateRequests(t *testing.T, db *sql.DB) {
	t.Helper()
	rows := []struct {
		req      string
		attempt  int
		provider string
		ts       string
		fault    string
	}{
		{"dup-hour", 0, "p_a", "2026-11-03 10:59:59.999999+00", "none"},
		{"dup-hour", 1, "p_a", "2026-11-03 11:00:00+00", "none"},
		{"dup-prov", 0, "p_a", "2026-11-03 12:10:00+00", "none"},
		{"dup-prov", 1, "p_b", "2026-11-03 12:20:00+00", "none"},
		{"dup-day", 0, "p_b", "2026-11-04 23:59:30+00", "none"},
		{"dup-day", 1, "p_c", "2026-11-05 00:00:30+00", "none"},
		{"dup-fault", 0, "p_a", "2026-11-06 08:00:00+00", "breaker_qualifying"},
		{"dup-fault", 1, "p_b", "2026-11-06 09:30:00+00", "none"},
		{"dup-three", 0, "p_c", "2026-11-07 01:00:00+00", "none"},
		{"dup-three", 1, "p_a", "2026-11-07 03:00:00+00", "none"},
		{"dup-three", 2, "p_c", "2026-11-07 05:00:00+00", "none"},
		{"dup-unauth", 0, "p_unauth", "2026-11-08 02:00:00+00", "none"},
		{"dup-unauth", 1, "p_b", "2026-11-08 02:30:00+00", "none"},
	}
	for _, r := range rows {
		if _, err := db.ExecContext(context.Background(), `
            INSERT INTO ledger_request_credits
                (request_id, attempt_n, provider_id, ts_utc, prompt_tokens, completion_tokens, provider_credits, fault_flag)
            VALUES ($1, $2, $3, $4, 7, 11, 13, $5)`, r.req, r.attempt, r.provider, r.ts, r.fault); err != nil {
			t.Fatalf("seed duplicate %s/%d: %v", r.req, r.attempt, err)
		}
	}
}

func seedBucketRouted(t *testing.T, db *sql.DB, rng *rand.Rand, base time.Time, n int) {
	t.Helper()
	reasons := []string{"completed", "completed", "stream_error_with_usage", "client_disconnect_with_usage", "upstream_error"}
	for i := 0; i < n; i++ {
		ts := base.Add(time.Duration(rng.Int63n(int64(9 * 24 * time.Hour)))).Truncate(time.Microsecond)
		if _, err := db.ExecContext(context.Background(), `
            INSERT INTO routed_billing_charges
                (sqlite_charge_id, hold_id, request_id, model, normalized_model, funding, day,
                 prompt_tokens, completion_tokens, gross_credits, settle_reason, charged_at)
            VALUES ($1, $2, $3, 'm', 'm', 'prepaid', $4, $5, $6, $7, $8, $9)
        `, i+1, fmt.Sprintf("hold-%d", i), fmt.Sprintf("rreq-%d", i), ts.Format("2006-01-02"),
			rng.Int63n(1000), rng.Int63n(1000), rng.Int63n(1000), reasons[rng.Intn(len(reasons))], ts); err != nil {
			t.Fatalf("seed routed %d: %v", i, err)
		}
	}
}

func bucketWindows(base time.Time) []bucketWindow {
	now := base.Add(9 * 24 * time.Hour)
	odd := base.Add(37*time.Hour + 13*time.Minute + 7*time.Second + 250*time.Millisecond)
	return []bucketWindow{
		{name: "all history", lo: nil, hi: nil},
		{name: "since odd second", lo: tp(odd), hi: nil},
		{name: "24h ending mid-hour", lo: tp(now.Add(-24*time.Hour - 17*time.Minute)), hi: tp(now.Add(-17 * time.Minute))},
		{name: "7d", lo: tp(now.Add(-7 * 24 * time.Hour)), hi: tp(now)},
		{name: "within one hour", lo: tp(odd), hi: tp(odd.Add(20 * time.Minute))},
		{name: "exact hours", lo: tp(base.Add(5 * time.Hour)), hi: tp(base.Add(53 * time.Hour))},
		{name: "upper only", lo: nil, hi: tp(odd)},
		{name: "one provider 30d", lo: tp(now.Add(-30 * 24 * time.Hour)), hi: tp(now), provider: "p_b"},
		{name: "unauthenticated provider", lo: nil, hi: nil, provider: "p_unauth"},
	}
}

func assertBucketsMatchRaw(t *testing.T, db *sql.DB, base time.Time, label string) {
	t.Helper()
	ctx := context.Background()
	for _, src := range []string{"lrc", "routed"} {
		for _, group := range []string{"total", "provider", "day"} {
			for _, w := range bucketWindows(base) {
				raw, err := statsrollup.WindowAggregatesForTest(ctx, db, src, group, w.lo, w.hi, w.provider, false)
				if err != nil {
					t.Fatalf("%s %s/%s/%s raw: %v", label, src, group, w.name, err)
				}
				bucketed, err := statsrollup.WindowAggregatesForTest(ctx, db, src, group, w.lo, w.hi, w.provider, true)
				if err != nil {
					t.Fatalf("%s %s/%s/%s buckets: %v", label, src, group, w.name, err)
				}
				if src == "routed" {
					// Routed buckets keep no first/last timestamps; the
					// rollup reads only counts and tokens for routed.
					for _, m := range []map[string]statsrollup.WindowAggForTest{raw, bucketed} {
						for k, v := range m {
							v.FirstTS, v.LastTS = nil, nil
							m[k] = v
						}
					}
				}
				if !reflect.DeepEqual(raw, bucketed) {
					t.Fatalf("%s %s/%s/%s: buckets differ from raw\nraw:     %+v\nbuckets: %+v", label, src, group, w.name, raw, bucketed)
				}
			}
		}
	}
}

func dirtyCount(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM stats_rollup_hourly_dirty`).Scan(&n); err != nil {
		t.Fatalf("count dirty: %v", err)
	}
	return n
}

func TestHourlyBucketsMatchRaw(t *testing.T) {
	fx, adminDB := setupRollupFixture(t)
	rdb := rollupDB(t, fx)
	ctx := context.Background()
	seedProviderTokens(t, adminDB, "p_a", "p_b", "p_c")
	seedRevokedProviderToken(t, adminDB, "p_a", "old")

	for _, src := range []string{"lrc", "routed"} {
		ok, err := statsrollup.BucketsReadyForTest(ctx, rdb, src)
		if err != nil || !ok {
			t.Fatalf("buckets not ready for %s: ok=%v err=%v", src, ok, err)
		}
	}

	rng := rand.New(rand.NewSource(17))
	base := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	seedBucketLedger(t, adminDB, rng, base, 1500)
	seedDuplicateRequests(t, adminDB)
	seedBucketRouted(t, adminDB, rng, base, 400)

	var multi int
	if err := adminDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM stats_lrc_multi_requests`).Scan(&multi); err != nil {
		t.Fatalf("count multi-row requests: %v", err)
	}
	// dup-hour, dup-prov, dup-day, dup-three, dup-unauth (dup-fault has one qualifying row).
	if multi != 5 {
		t.Fatalf("multi-row requests = %d, want 5", multi)
	}

	// Every hour dirty: the bucket path reads all of it raw.
	assertBucketsMatchRaw(t, rdb, base, "all dirty")

	// Partly drained: a mix of clean buckets and dirty hours.
	if _, err := statsrollup.RefreshDirtyHoursForTest(ctx, rdb, 60); err != nil {
		t.Fatalf("partial refresh: %v", err)
	}
	assertBucketsMatchRaw(t, rdb, base, "partly drained")

	// Fully drained: buckets only (plus edges).
	if _, err := statsrollup.RefreshDirtyHoursForTest(ctx, rdb, 100_000); err != nil {
		t.Fatalf("full refresh: %v", err)
	}
	if n := dirtyCount(t, rdb); n != 0 {
		t.Fatalf("dirty hours after full refresh = %d, want 0", n)
	}
	assertBucketsMatchRaw(t, rdb, base, "clean")

	// Corrections on clean hours: quarantine flip, token correction, hour
	// move, delete, a newly authenticated provider, and a late insert.
	for _, stmt := range []string{
		`UPDATE ledger_request_credits SET quarantined = TRUE WHERE request_id = 'req-3'`,
		`UPDATE ledger_request_credits SET completion_tokens = 9999, usage_source = 'provider_reported' WHERE request_id = 'req-5'`,
		`UPDATE ledger_request_credits SET ts_utc = ts_utc + INTERVAL '50 hours' WHERE request_id = 'req-7'`,
		`DELETE FROM ledger_request_credits WHERE request_id = 'req-11'`,
		`UPDATE ledger_request_credits SET fault_flag = 'none' WHERE request_id = 'req-23'`,
		`INSERT INTO ledger_request_credits (request_id, attempt_n, provider_id, ts_utc, prompt_tokens, completion_tokens, provider_credits)
         VALUES ('req-late', 0, 'p_c', '2026-11-02 03:00:00.5+00', 10, 20, 30)`,
		`INSERT INTO provider_tokens (token_hash, provider_id) VALUES ('hash-p_unauth', 'p_unauth')`,
		// single -> multi (a retry lands later in another hour, another provider)
		`INSERT INTO ledger_request_credits (request_id, attempt_n, provider_id, ts_utc, prompt_tokens, completion_tokens, provider_credits)
         SELECT request_id, 1, 'p_b', ts_utc + INTERVAL '3 hours', 1, 1, 1 FROM ledger_request_credits WHERE request_id = 'req-17'`,
		// multi -> single (one attempt quarantined)
		`UPDATE ledger_request_credits SET quarantined = TRUE WHERE request_id = 'dup-prov' AND attempt_n = 1`,
		// single -> multi by fault clearing
		`UPDATE ledger_request_credits SET fault_flag = 'none' WHERE request_id = 'dup-fault'`,
		// multi -> single by delete
		`DELETE FROM ledger_request_credits WHERE request_id = 'dup-three' AND attempt_n = 2`,
		// request_id change merges two requests
		`UPDATE ledger_request_credits SET request_id = 'dup-hour' WHERE request_id = 'req-19'`,
		`UPDATE routed_billing_charges SET settle_reason = 'completed', completion_tokens = 7 WHERE sqlite_charge_id = 3`,
		`DELETE FROM routed_billing_charges WHERE sqlite_charge_id = 4`,
	} {
		if _, err := adminDB.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("correction %q: %v", stmt, err)
		}
	}
	if n := dirtyCount(t, rdb); n == 0 {
		t.Fatal("corrections marked no hour dirty")
	}
	assertBucketsMatchRaw(t, rdb, base, "after corrections, dirty")
	if _, err := statsrollup.RefreshDirtyHoursForTest(ctx, rdb, 100_000); err != nil {
		t.Fatalf("refresh after corrections: %v", err)
	}
	assertBucketsMatchRaw(t, rdb, base, "after corrections, clean")

	// An update that touches no bucketed column must not mark anything.
	if _, err := adminDB.ExecContext(ctx, `UPDATE ledger_request_credits SET updated_at_utc = now() WHERE request_id = 'req-13'`); err != nil {
		t.Fatalf("irrelevant update: %v", err)
	}
	if n := dirtyCount(t, rdb); n != 0 {
		t.Fatalf("irrelevant update marked %d hours dirty", n)
	}

	// Concurrent refreshers of the same hours serialise instead of failing.
	if _, err := adminDB.ExecContext(ctx, `UPDATE ledger_request_credits SET prompt_tokens = prompt_tokens + 1 WHERE request_id LIKE 'req-%'`); err != nil {
		t.Fatalf("touch all hours: %v", err)
	}
	errs := make(chan error, 4)
	for i := 0; i < 4; i++ {
		go func() {
			_, err := statsrollup.RefreshDirtyHoursForTest(ctx, rdb, 100_000)
			errs <- err
		}()
	}
	for i := 0; i < 4; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent refresh: %v", err)
		}
	}
	assertBucketsMatchRaw(t, rdb, base, "after concurrent refresh")

	// A definition-version mismatch disables buckets (raw path).
	if _, err := adminDB.ExecContext(ctx, `UPDATE stats_rollup_hourly_meta SET definition_version = 999 WHERE source = 'routed'`); err != nil {
		t.Fatalf("bump meta: %v", err)
	}
	if ok, err := statsrollup.BucketsReadyForTest(ctx, rdb, "routed"); err != nil || ok {
		t.Fatalf("buckets ready with version mismatch: ok=%v err=%v", ok, err)
	}
	if _, err := adminDB.ExecContext(ctx, `UPDATE stats_rollup_hourly_meta SET definition_version = 1 WHERE source = 'routed'`); err != nil {
		t.Fatalf("restore meta: %v", err)
	}

	// TRUNCATE clears derived state, so buckets never outlive their rows.
	if _, err := adminDB.ExecContext(ctx, `TRUNCATE routed_billing_charges`); err != nil {
		t.Fatalf("truncate routed: %v", err)
	}
	assertBucketsMatchRaw(t, rdb, base, "after routed truncate")

	// Without the triggers the rollup must fall back to raw rows.
	if _, err := adminDB.ExecContext(ctx, `DROP TRIGGER stats_lrc_hourly_dirty_upd ON ledger_request_credits`); err != nil {
		t.Fatalf("drop trigger: %v", err)
	}
	ok, err := statsrollup.BucketsReadyForTest(ctx, rdb, "lrc")
	if err != nil || ok {
		t.Fatalf("buckets ready without trigger: ok=%v err=%v", ok, err)
	}
	if n, err := statsrollup.RefreshDirtyHoursForTest(ctx, rdb, 10); err != nil {
		t.Fatalf("refresh with lrc buckets off: %v (n=%d)", err, n)
	}
}

// TestHourlyBucketRefreshWaitsForWriter checks the lock handshake: a writer
// that marked an hour dirty and has not committed makes the refresh of that
// hour wait, and the refreshed bucket then includes the writer's row.
func TestHourlyBucketRefreshWaitsForWriter(t *testing.T) {
	fx, adminDB := setupRollupFixture(t)
	rdb := rollupDB(t, fx)
	ctx := context.Background()
	seedProviderTokens(t, adminDB, "p_a")
	hour := time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)
	seedLedgerRow(t, adminDB, "p_a", hour.Add(5*time.Minute), 1, 2, 3)

	writer, err := adminDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin writer: %v", err)
	}
	defer writer.Rollback()
	if _, err := writer.ExecContext(ctx, `
        INSERT INTO ledger_request_credits (request_id, attempt_n, provider_id, ts_utc, prompt_tokens, completion_tokens, provider_credits)
        VALUES ('req-writer', 0, 'p_a', $1, 100, 200, 300)`, hour.Add(30*time.Minute)); err != nil {
		t.Fatalf("writer insert: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := statsrollup.RefreshDirtyHoursForTest(ctx, rdb, 10)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("refresh finished while the writer held the dirty-row lock (err=%v)", err)
	case <-time.After(500 * time.Millisecond):
	}
	if err := writer.Commit(); err != nil {
		t.Fatalf("writer commit: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("refresh: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("refresh did not finish after the writer committed")
	}

	var requests, prompt, credits int64
	if err := adminDB.QueryRowContext(ctx, `
        SELECT requests, prompt_tokens, provider_credits FROM stats_lrc_hourly
         WHERE hour_start = $1 AND provider_id = 'p_a'`, hour).Scan(&requests, &prompt, &credits); err != nil {
		t.Fatalf("read bucket: %v", err)
	}
	if requests != 2 || prompt != 101 || credits != 303 {
		t.Fatalf("bucket = (%d requests, %d prompt, %d credits), want (2, 101, 303)", requests, prompt, credits)
	}
	if n := dirtyCount(t, adminDB); n != 0 {
		t.Fatalf("dirty hours after refresh = %d, want 0", n)
	}
}

// TestHourlyBucketRefreshWaitsForLockOnlyWriter covers the writer whose
// dirty mark is a no-op update (its transaction started before the existing
// dirty row's marked_at): ON CONFLICT DO UPDATE ... WHERE false still locks
// the row, so the refresh must wait for it too.
func TestHourlyBucketRefreshWaitsForLockOnlyWriter(t *testing.T) {
	fx, adminDB := setupRollupFixture(t)
	rdb := rollupDB(t, fx)
	ctx := context.Background()
	seedProviderTokens(t, adminDB, "p_a")
	hour := time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC)

	writer, err := adminDB.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin writer: %v", err)
	}
	defer writer.Rollback()
	// Pin the writer's now() before the later dirty mark.
	if _, err := writer.ExecContext(ctx, `SELECT now()`); err != nil {
		t.Fatalf("writer snapshot: %v", err)
	}
	time.Sleep(20 * time.Millisecond)
	seedLedgerRow(t, adminDB, "p_a", hour.Add(5*time.Minute), 1, 2, 3) // newer marked_at, committed
	if _, err := writer.ExecContext(ctx, `
        INSERT INTO ledger_request_credits (request_id, attempt_n, provider_id, ts_utc, prompt_tokens, completion_tokens, provider_credits)
        VALUES ('req-lock-only', 0, 'p_a', $1, 100, 200, 300)`, hour.Add(30*time.Minute)); err != nil {
		t.Fatalf("writer insert: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := statsrollup.RefreshDirtyHoursForTest(ctx, rdb, 10)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("refresh finished while a lock-only writer held the dirty row (err=%v)", err)
	case <-time.After(500 * time.Millisecond):
	}
	if err := writer.Commit(); err != nil {
		t.Fatalf("writer commit: %v", err)
	}
	if err := <-done; err != nil {
		t.Fatalf("refresh: %v", err)
	}
	var requests, prompt int64
	if err := adminDB.QueryRowContext(ctx, `
        SELECT requests, prompt_tokens FROM stats_lrc_hourly WHERE hour_start = $1 AND provider_id = 'p_a'`, hour).Scan(&requests, &prompt); err != nil {
		t.Fatalf("read bucket: %v", err)
	}
	if requests != 2 || prompt != 101 {
		t.Fatalf("bucket = (%d requests, %d prompt), want (2, 101)", requests, prompt)
	}
}
