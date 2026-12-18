package sqlite

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// Rows here are timed against the real clock: the triggers compare with
// SQLite's 'now', so a fixed test clock would not exercise them.

func insertUsageRow(t *testing.T, store *Store, accountID, requestID, windowDate, source, outcome, createdAt string, prompt, completion int64) {
	t.Helper()
	if _, err := store.db.Exec(`INSERT INTO usage_events(request_id, account_id, window_date, prompt_tokens, completion_tokens, total_tokens, token_source, outcome, created_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`, requestID, accountID, windowDate, prompt, completion, prompt+completion, source, outcome, createdAt); err != nil {
		t.Fatalf("insert usage %s: %v", requestID, err)
	}
}

func insertConcurrencyRow(t *testing.T, store *Store, accountID, requestID, status, createdAt string) {
	t.Helper()
	if _, err := store.db.Exec(`INSERT INTO concurrency_reservations(account_id, request_id, status, expires_at, created_at)
		VALUES(?, ?, ?, ?, ?)`, accountID, requestID, status, createdAt, createdAt); err != nil {
		t.Fatalf("insert concurrency %s: %v", requestID, err)
	}
}

func countRows(t *testing.T, store *Store, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := store.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func TestRetentionTriggerFloorUsageEvents(t *testing.T) {
	store := newTestStore(t)
	now := time.Now().UTC()
	old := now.Add(-usageEventsRetentionFloor - time.Hour)
	young := now.Add(-usageEventsRetentionFloor + time.Hour)
	cases := []struct {
		id, createdAt string
		deletable     bool
	}{
		{"old-nano", old.Format(time.RFC3339Nano), true},
		{"old-seconds", old.Truncate(time.Second).Format(time.RFC3339Nano), true},
		{"old-millis", old.Format("2006-01-02T15:04:05.000Z"), true},
		{"young-nano", young.Format(time.RFC3339Nano), false},
		{"young-seconds", young.Truncate(time.Second).Format(time.RFC3339Nano), false},
		{"now", encodeTime(now), false},
		{"empty", "", false},
		{"offset", old.Format("2006-01-02T15:04:05+00:00"), false},
		{"garbage", "yesterday", false},
	}
	for _, c := range cases {
		insertUsageRow(t, store, "acct", c.id, old.Format("2006-01-02"), "provider_reported", "success", c.createdAt, 1, 1)
	}
	for _, c := range cases {
		_, err := store.db.Exec(`DELETE FROM usage_events WHERE request_id = ?`, c.id)
		if c.deletable && err != nil {
			t.Errorf("%s (%q): delete past the floor failed: %v", c.id, c.createdAt, err)
		}
		if !c.deletable && (err == nil || !strings.Contains(err.Error(), "retention floor")) {
			t.Errorf("%s (%q): delete inside the floor or malformed: err=%v, want trigger abort", c.id, c.createdAt, err)
		}
	}
	if _, err := store.db.Exec(`UPDATE usage_events SET outcome = 'x'`); err == nil {
		t.Fatal("usage_events UPDATE succeeded; no-update trigger lost")
	}
}

func TestRetentionTriggerFloorConcurrencyReservations(t *testing.T) {
	store := newTestStore(t)
	now := time.Now().UTC()
	old := encodeTime(now.Add(-concurrencyReservationsRetentionFloor - time.Hour))
	young := encodeTime(now.Add(-concurrencyReservationsRetentionFloor + time.Hour))
	cases := []struct {
		id, status, createdAt string
		deletable             bool
	}{
		{"old-released", "released", old, true},
		{"old-expired", "expired", old, true},
		{"old-active", "active", old, false},
		{"young-released", "released", young, false},
		{"malformed", "released", "", false},
	}
	for _, c := range cases {
		insertConcurrencyRow(t, store, "acct", c.id, c.status, c.createdAt)
	}
	for _, c := range cases {
		_, err := store.db.Exec(`DELETE FROM concurrency_reservations WHERE request_id = ?`, c.id)
		if c.deletable != (err == nil) {
			t.Errorf("%s: deletable=%v err=%v", c.id, c.deletable, err)
		}
	}
}

// The trigger's cutoff text and the pruner's must order the same way, so
// a row the pruner selects is always one the trigger lets through.
func TestRetentionCutoffMatchesTriggerFormat(t *testing.T) {
	store := newTestStore(t)
	var sqliteNow string
	if err := store.db.QueryRow(`SELECT strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '-35 days')`).Scan(&sqliteNow); err != nil {
		t.Fatal(err)
	}
	goCutoff := retentionCutoff(time.Now().UTC(), usageEventsRetentionFloor)
	if len(goCutoff) != len(sqliteNow) {
		t.Fatalf("cutoff layouts differ: go %q sqlite %q", goCutoff, sqliteNow)
	}
	if goCutoff >= sqliteNow {
		t.Fatalf("pruner cutoff %q not below trigger cutoff %q", goCutoff, sqliteNow)
	}
}

// legacyDeleteTriggers are the always-abort delete triggers of the
// previous release, as its schemaSQL / usageEventsAuxiliaryDDL wrote them.
var legacyDeleteTriggers = []string{
	`CREATE TRIGGER IF NOT EXISTS usage_events_no_delete BEFORE DELETE ON usage_events
BEGIN
	SELECT RAISE(ABORT, 'usage_events are append-only');
END;`,
	`CREATE TRIGGER IF NOT EXISTS concurrency_reservations_no_delete BEFORE DELETE ON concurrency_reservations
BEGIN
	SELECT RAISE(ABORT, 'concurrency_reservations cannot be deleted');
END;`,
}

func deleteTriggerCount(t *testing.T, store *Store, table string) int64 {
	t.Helper()
	return countRows(t, store, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger' AND tbl_name = ? AND sql LIKE '%BEFORE DELETE%'`, table)
}

// Migrate twice on a new database: nothing changes and each table has
// exactly one delete trigger.
func TestRetentionMigrateTwiceIsANoOp(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	before := triggerSQL(t, store)
	var schemaBefore string
	if err := store.db.QueryRow(`SELECT group_concat(type || name || COALESCE(sql, ''), '|') FROM (SELECT * FROM sqlite_master ORDER BY name)`).Scan(&schemaBefore); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	var schemaAfter string
	if err := store.db.QueryRow(`SELECT group_concat(type || name || COALESCE(sql, ''), '|') FROM (SELECT * FROM sqlite_master ORDER BY name)`).Scan(&schemaAfter); err != nil {
		t.Fatal(err)
	}
	if schemaAfter != schemaBefore || triggerSQL(t, store) != before {
		t.Fatal("second Migrate changed the schema")
	}
	for _, table := range []string{"usage_events", "concurrency_reservations"} {
		if n := deleteTriggerCount(t, store, table); n != 1 {
			t.Fatalf("%s has %d delete triggers, want 1", table, n)
		}
	}
	if n := countRows(t, store, `SELECT MAX(version) FROM schema_migrations`); n != maxKnownSchemaVersion || maxKnownSchemaVersion != 19 {
		t.Fatalf("schema version = %d (max %d), want unchanged 19", n, maxKnownSchemaVersion)
	}
}

// The text check ignores whitespace and case, so a trigger stored with
// different spacing is not rewritten on every start.
func TestNormalizeTriggerSQLIgnoresWhitespaceAndCase(t *testing.T) {
	stored := strings.ToUpper(strings.ReplaceAll(usageEventsNoDeleteTriggerDDL, "\n", "\n\t  "))
	stored = strings.Replace(stored, "IF NOT EXISTS ", "", 1)
	stored = strings.TrimSuffix(strings.TrimSpace(stored), ";")
	if normalizeTriggerSQL(stored) != normalizeTriggerSQL(usageEventsNoDeleteTriggerDDL) {
		t.Fatalf("normalized texts differ:\n%s\n%s", normalizeTriggerSQL(stored), normalizeTriggerSQL(usageEventsNoDeleteTriggerDDL))
	}
	if normalizeTriggerSQL(legacyDeleteTriggers[0]) == normalizeTriggerSQL(usageEventsNoDeleteTriggerDDL) {
		t.Fatal("legacy trigger normalized equal to the guarded one")
	}
	// A reformatted stored trigger is left alone by Migrate.
	store := newTestStore(t)
	for _, stmt := range []string{`DROP TRIGGER usage_events_no_delete`, strings.ReplaceAll(usageEventsNoDeleteTriggerDDL, "\n", "\n    ")} {
		if _, err := store.db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	var spaced string
	_ = store.db.QueryRow(`SELECT sql FROM sqlite_master WHERE name = 'usage_events_no_delete'`).Scan(&spaced)
	if err := store.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	var after string
	_ = store.db.QueryRow(`SELECT sql FROM sqlite_master WHERE name = 'usage_events_no_delete'`).Scan(&after)
	if after != spaced {
		t.Fatal("Migrate rewrote a trigger that differed only in whitespace")
	}
}

// An old-style database with the always-abort triggers is upgraded to
// the guarded ones, with the same text as a fresh install.
func TestRetentionMigrationReplacesLegacyTriggers(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	fresh := triggerSQL(t, store)
	stmts := []string{`DROP TRIGGER usage_events_no_delete`, `DROP TRIGGER concurrency_reservations_no_delete`, `DROP TABLE usage_daily_rollups`}
	stmts = append(stmts, legacyDeleteTriggers...)
	for _, stmt := range stmts {
		if _, err := store.db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	old := encodeTime(time.Now().UTC().Add(-40 * 24 * time.Hour))
	insertUsageRow(t, store, "acct", "r1", "2026-01-01", "provider_reported", "success", old, 1, 1)
	if _, err := store.db.Exec(`DELETE FROM usage_events WHERE request_id = 'r1'`); err == nil {
		t.Fatal("legacy trigger let a delete through")
	}
	if err := store.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if got := triggerSQL(t, store); got != fresh {
		t.Fatalf("migrated trigger text differs from a fresh install:\n%s\nwant\n%s", got, fresh)
	}
	if n := countRows(t, store, `SELECT COUNT(*) FROM sqlite_master WHERE name = 'usage_daily_rollups'`); n != 1 {
		t.Fatal("rollup table not created")
	}
	if _, err := store.db.Exec(`DELETE FROM usage_events WHERE request_id = 'r1'`); err != nil {
		t.Fatalf("delete past the floor after migration: %v", err)
	}
}

// The previous release's Migrate DDL run against an upgraded database
// (an older binary after a rollback): its CREATE TRIGGER IF NOT EXISTS
// adds no second trigger and does not restore the always-abort one, and
// its reads and writes still work.
func TestPreviousReleaseDDLOnUpgradedDatabase(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	guarded := triggerSQL(t, store)
	// The previous release's schemaSQL and usageEventsAuxiliaryDDL as a
	// whole, with the old trigger text substituted in.
	prevSchema := strings.Replace(schemaSQL, concurrencyReservationsNoDeleteTriggerDDL, "\n"+legacyDeleteTriggers[1]+"\n", 1)
	prevAux := strings.Replace(usageEventsAuxiliaryDDL, usageEventsNoDeleteTriggerDDL, "\n"+legacyDeleteTriggers[0]+"\n", 1)
	if prevSchema == schemaSQL || prevAux == usageEventsAuxiliaryDDL {
		t.Fatal("could not build the previous release's DDL")
	}
	for _, ddl := range []string{prevSchema, usageEventsTableDDL, prevAux} {
		if _, err := store.db.ExecContext(ctx, ddl); err != nil {
			t.Fatalf("previous DDL: %v", err)
		}
	}
	if got := triggerSQL(t, store); got != guarded {
		t.Fatal("previous release's DDL replaced the guarded triggers")
	}
	for _, table := range []string{"usage_events", "concurrency_reservations"} {
		if n := deleteTriggerCount(t, store, table); n != 1 {
			t.Fatalf("%s has %d delete triggers, want 1", table, n)
		}
	}
	// Ordinary reads and writes of the older binary still work.
	if _, err := store.AcquireConcurrency(ctx, storage.ConcurrencyRequest{AccountID: "a", RequestID: "r", Limit: 5}); err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if err := store.ReleaseConcurrency(ctx, "a", "r", time.Now().UTC()); err != nil {
		t.Fatalf("release: %v", err)
	}
	insertUsageRow(t, store, "a", "r", time.Now().UTC().Format("2006-01-02"), "provider_reported", "success", encodeTime(time.Now().UTC()), 3, 4)
	used, _, err := store.DailyUsage(ctx, "a", time.Now().UTC().Format("2006-01-02"))
	if err != nil || used != 7 {
		t.Fatalf("DailyUsage = %d, %v", used, err)
	}
	// A young row still cannot be deleted.
	if _, err := store.db.Exec(`DELETE FROM usage_events WHERE request_id = 'r'`); err == nil {
		t.Fatal("young usage row deleted")
	}
}

func triggerSQL(t *testing.T, store *Store) string {
	t.Helper()
	rows, err := store.db.Query(`SELECT name, sql FROM sqlite_master WHERE type = 'trigger' AND name IN ('usage_events_no_delete', 'concurrency_reservations_no_delete') ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var name, sql string
		if err := rows.Scan(&name, &sql); err != nil {
			t.Fatal(err)
		}
		b.WriteString(name + ": " + sql + "\n")
	}
	if !strings.Contains(b.String(), "-35 days") || !strings.Contains(b.String(), "-8 days") {
		t.Fatalf("guarded triggers missing:\n%s", b.String())
	}
	return b.String()
}

func TestRetentionConcurrencyReservationsDryRunAndDelete(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	old := encodeTime(now.Add(-concurrencyReservationsRetentionFloor - 2*time.Hour))
	young := encodeTime(now.Add(-concurrencyReservationsRetentionFloor + time.Hour))
	insertConcurrencyRow(t, store, "a", "old-released", "released", old)
	insertConcurrencyRow(t, store, "a", "old-expired", "expired", old)
	insertConcurrencyRow(t, store, "a", "old-active", "active", old)
	insertConcurrencyRow(t, store, "a", "old-held", "released", old)
	insertConcurrencyRow(t, store, "a", "young", "released", young)
	// An active quota hold of the same request keeps its concurrency row.
	if _, err := store.db.Exec(`INSERT INTO quota_reservations(account_id, request_id, window_date, reserved_tokens, status, expires_at, created_at)
		VALUES('a', 'old-held', '2026-01-01', 10, 'active', ?, ?)`, old, old); err != nil {
		t.Fatal(err)
	}
	opts := RetentionOptions{ConcurrencyReservationsMode: RetentionModeDryRun, BatchSize: 2}
	res := store.RetentionPass(ctx, opts, now)
	if res[0].Err != nil || res[0].Eligible != 2 || res[0].Deleted != 0 {
		t.Fatalf("dry run = %+v, want 2 eligible", res[0])
	}
	if n := countRows(t, store, `SELECT COUNT(*) FROM concurrency_reservations`); n != 5 {
		t.Fatalf("dry run deleted rows: %d left", n)
	}
	opts.ConcurrencyReservationsMode = RetentionModeDelete
	res = store.RetentionPass(ctx, opts, now)
	if res[0].Err != nil || res[0].Deleted != 2 {
		t.Fatalf("delete = %+v, want 2", res[0])
	}
	if n := countRows(t, store, `SELECT COUNT(*) FROM concurrency_reservations WHERE request_id IN ('old-released', 'old-expired')`); n != 0 {
		t.Fatalf("%d finished old rows left", n)
	}
	if n := countRows(t, store, `SELECT COUNT(*) FROM concurrency_reservations`); n != 3 {
		t.Fatalf("rows left = %d, want 3 (active, held, young)", n)
	}
	res = store.RetentionPass(ctx, opts, now)
	if res[0].Err != nil || res[0].Deleted != 0 {
		t.Fatalf("second pass = %+v", res[0])
	}
	metrics := store.RetentionMetricsPrometheus()
	for _, want := range []string{
		`gateway_retention_rows_deleted_total{table="concurrency_reservations"} 2`,
		`gateway_retention_mode{table="concurrency_reservations",mode="delete"} 1`,
		`gateway_retention_mode{table="usage_events",mode="off"} 1`,
		`gateway_sqlite_freelist_pages `,
		`gateway_sqlite_db_size_bytes `,
		`gateway_sqlite_auto_vacuum `,
	} {
		if !strings.Contains(metrics, want) {
			t.Errorf("metrics missing %q:\n%s", want, metrics)
		}
	}
}

func TestRetentionConcurrencyWalkStopsAtYoungRowsAndHonoursCap(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	old := encodeTime(now.Add(-concurrencyReservationsRetentionFloor - time.Hour))
	for i := 0; i < 7; i++ {
		insertConcurrencyRow(t, store, "a", "old-"+string(rune('a'+i)), "released", old)
	}
	insertConcurrencyRow(t, store, "a", "young", "released", encodeTime(now))
	res := store.RetentionPass(ctx, RetentionOptions{ConcurrencyReservationsMode: RetentionModeDelete, BatchSize: 2, MaxRowsPerPass: 4}, now)
	if res[0].Err != nil || res[0].Deleted != 4 {
		t.Fatalf("capped pass = %+v, want 4 deleted", res[0])
	}
	res = store.RetentionPass(ctx, RetentionOptions{ConcurrencyReservationsMode: RetentionModeDelete, BatchSize: 2}, now)
	if res[0].Err != nil || res[0].Deleted != 3 {
		t.Fatalf("second pass = %+v, want 3", res[0])
	}
	if n := countRows(t, store, `SELECT COUNT(*) FROM concurrency_reservations`); n != 1 {
		t.Fatalf("rows left = %d, want the young one", n)
	}
}

func TestRetentionUsageEventsRollupAndDayBoundary(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	floor := now.Add(-usageEventsRetentionFloor)
	// Day boundary: rows just past the pruner cutoff go, rows inside the
	// slack or the floor stay.
	justOld := encodeTime(floor.Add(-retentionCutoffSlack - time.Second))
	inSlack := encodeTime(floor.Add(-retentionCutoffSlack / 2))
	justYoung := encodeTime(floor.Add(time.Second))
	day1 := floor.Add(-48 * time.Hour)
	day2 := floor.Add(-24 * time.Hour)
	insertUsageRow(t, store, "a", "a1", day1.Format("2006-01-02"), "provider_reported", "success", encodeTime(day1), 10, 5)
	insertUsageRow(t, store, "a", "a2", day1.Format("2006-01-02"), "provider_reported", "success", encodeTime(day1.Add(time.Minute)), 20, 7)
	insertUsageRow(t, store, "a", "a3", day1.Format("2006-01-02"), "gateway_estimated", "success", encodeTime(day1.Add(2*time.Minute)), 3, 0)
	insertUsageRow(t, store, "a", "a4", day2.Format("2006-01-02"), "provider_reported", "client_disconnect", encodeTime(day2), 4, 1)
	insertUsageRow(t, store, "b", "b1", day1.Format("2006-01-02"), "provider_reported", "success", encodeTime(day1.Add(3*time.Minute)), 100, 50)
	insertUsageRow(t, store, "b", "edge-old", floor.Format("2006-01-02"), "provider_reported", "success", justOld, 1, 1)
	insertUsageRow(t, store, "b", "edge-slack", floor.Format("2006-01-02"), "provider_reported", "success", inSlack, 1, 1)
	insertUsageRow(t, store, "b", "edge-young", floor.Format("2006-01-02"), "provider_reported", "success", justYoung, 1, 1)
	insertUsageRow(t, store, "b", "today", now.Format("2006-01-02"), "provider_reported", "success", encodeTime(now), 1, 1)

	res := store.RetentionPass(ctx, RetentionOptions{UsageEventsMode: RetentionModeDryRun, BatchSize: 2}, now)
	if res[1].Err != nil || res[1].Eligible < 5 || res[1].Eligible > 6 {
		t.Fatalf("dry run = %+v, want about 6 eligible", res[1])
	}
	if n := countRows(t, store, `SELECT COUNT(*) FROM usage_daily_rollups`); n != 0 {
		t.Fatalf("dry run wrote %d rollups", n)
	}
	res = store.RetentionPass(ctx, RetentionOptions{UsageEventsMode: RetentionModeDelete, BatchSize: 2}, now)
	if res[1].Err != nil || res[1].Deleted != 6 {
		t.Fatalf("delete = %+v, want 6", res[1])
	}
	var left []string
	rows, err := store.db.Query(`SELECT request_id FROM usage_events ORDER BY request_id`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		left = append(left, id)
	}
	rows.Close()
	if strings.Join(left, ",") != "edge-slack,edge-young,today" {
		t.Fatalf("rows left = %v", left)
	}
	type rollup struct{ n, p, c, total int64 }
	get := func(account, day, source, outcome string) rollup {
		var r rollup
		if err := store.db.QueryRow(`SELECT request_count, prompt_tokens, completion_tokens, total_tokens FROM usage_daily_rollups
			WHERE account_id = ? AND window_date = ? AND token_source = ? AND outcome = ?`, account, day, source, outcome).Scan(&r.n, &r.p, &r.c, &r.total); err != nil {
			t.Fatalf("rollup %s %s %s %s: %v", account, day, source, outcome, err)
		}
		return r
	}
	if r := get("a", day1.Format("2006-01-02"), "provider_reported", "success"); r != (rollup{2, 30, 12, 42}) {
		t.Errorf("a day1 provider = %+v", r)
	}
	if r := get("a", day1.Format("2006-01-02"), "gateway_estimated", "success"); r != (rollup{1, 3, 0, 3}) {
		t.Errorf("a day1 estimated = %+v", r)
	}
	if r := get("a", day2.Format("2006-01-02"), "provider_reported", "client_disconnect"); r != (rollup{1, 4, 1, 5}) {
		t.Errorf("a day2 = %+v", r)
	}
	if r := get("b", day1.Format("2006-01-02"), "provider_reported", "success"); r != (rollup{1, 100, 50, 150}) {
		t.Errorf("b day1 = %+v", r)
	}
	if r := get("b", floor.Format("2006-01-02"), "provider_reported", "success"); r != (rollup{1, 1, 1, 2}) {
		t.Errorf("b edge = %+v", r)
	}
	if n := countRows(t, store, `SELECT COUNT(*) FROM usage_daily_rollups`); n != 5 {
		t.Fatalf("rollup rows = %d, want 5", n)
	}
	// A later pass folds into the same rollup rows.
	insertUsageRow(t, store, "a", "a5", day1.Format("2006-01-02"), "provider_reported", "success", encodeTime(day1.Add(time.Hour)), 1, 1)
	res = store.RetentionPass(ctx, RetentionOptions{UsageEventsMode: RetentionModeDelete}, now)
	if res[1].Err != nil || res[1].Deleted != 1 {
		t.Fatalf("late pass = %+v", res[1])
	}
	if r := get("a", day1.Format("2006-01-02"), "provider_reported", "success"); r != (rollup{3, 31, 13, 44}) {
		t.Errorf("a day1 after late row = %+v", r)
	}
	if !strings.Contains(store.RetentionMetricsPrometheus(), `gateway_retention_rows_deleted_total{table="usage_events"} 7`) {
		t.Errorf("metrics:\n%s", store.RetentionMetricsPrometheus())
	}
}

func TestRetentionUsageEventsCapAndOffMode(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	old := now.Add(-usageEventsRetentionFloor - 24*time.Hour)
	for i := 0; i < 5; i++ {
		insertUsageRow(t, store, "a", "r"+string(rune('0'+i)), old.Format("2006-01-02"), "provider_reported", "success", encodeTime(old.Add(time.Duration(i)*time.Second)), 1, 1)
	}
	res := store.RetentionPass(ctx, RetentionOptions{}, now)
	if res[0].Deleted+res[1].Deleted+res[1].Eligible != 0 {
		t.Fatalf("off mode acted: %+v", res)
	}
	res = store.RetentionPass(ctx, RetentionOptions{UsageEventsMode: RetentionModeDelete, BatchSize: 2, MaxRowsPerPass: 2}, now)
	if res[1].Err != nil || res[1].Deleted != 2 {
		t.Fatalf("capped pass = %+v", res[1])
	}
	if n := countRows(t, store, `SELECT COUNT(*) FROM usage_events`); n != 3 {
		t.Fatalf("rows left = %d", n)
	}
	// The oldest rows go first.
	if n := countRows(t, store, `SELECT COUNT(*) FROM usage_events WHERE request_id IN ('r0', 'r1')`); n != 0 {
		t.Fatal("cap deleted the wrong rows")
	}
}

func TestRetentionPassStopsOnCancel(t *testing.T) {
	store := newTestStore(t)
	now := time.Now().UTC()
	old := now.Add(-usageEventsRetentionFloor - 24*time.Hour)
	for i := 0; i < 6; i++ {
		insertUsageRow(t, store, "a", "r"+string(rune('0'+i)), old.Format("2006-01-02"), "provider_reported", "success", encodeTime(old), 1, 1)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res := store.RetentionPass(ctx, RetentionOptions{UsageEventsMode: RetentionModeDelete, BatchSize: 2, BatchPause: time.Hour}, now)
	if res[1].Err == nil {
		t.Fatalf("cancelled pass reported no error: %+v", res[1])
	}
	if strings.Contains(store.RetentionMetricsPrometheus(), `gateway_retention_errors_total{table="usage_events"} 1`) {
		t.Fatal("a cancelled pass counted as a pruner error")
	}
}

// A request id whose concurrency row was pruned stays refused while its
// usage row is kept, so a replay is not served and then left unsettled.
func TestAcquireConcurrencyRefusesSettledRequestIDAfterPrune(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	old := encodeTime(now.Add(-concurrencyReservationsRetentionFloor - time.Hour))
	insertConcurrencyRow(t, store, "a", "settled", "released", old)
	insertUsageRow(t, store, "a", "settled", "2026-01-01", "provider_reported", "success", old, 1, 1)
	insertConcurrencyRow(t, store, "a", "failed", "released", old)
	res := store.RetentionPass(ctx, RetentionOptions{ConcurrencyReservationsMode: RetentionModeDelete}, now)
	if res[0].Err != nil || res[0].Deleted != 2 {
		t.Fatalf("prune = %+v", res[0])
	}
	_, err := store.AcquireConcurrency(ctx, storage.ConcurrencyRequest{AccountID: "a", RequestID: "settled", Limit: 10})
	if !errors.Is(err, storage.ErrRequestIDAlreadySettled) {
		t.Fatalf("replayed settled id: err = %v, want ErrRequestIDAlreadySettled", err)
	}
	// Another account may use the same id, and an id that never settled
	// is a new request.
	if _, err := store.AcquireConcurrency(ctx, storage.ConcurrencyRequest{AccountID: "b", RequestID: "settled", Limit: 10}); err != nil {
		t.Fatalf("other account: %v", err)
	}
	if _, err := store.AcquireConcurrency(ctx, storage.ConcurrencyRequest{AccountID: "a", RequestID: "failed", Limit: 10}); err != nil {
		t.Fatalf("unsettled id: %v", err)
	}
}

func TestRetentionUsageRollupFoldsDemoIdentities(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	old := now.Add(-usageEventsRetentionFloor - 24*time.Hour)
	day := old.Format("2006-01-02")
	insertUsageRow(t, store, "demo:203.0.113.7", "d1", day, "provider_reported", "success", encodeTime(old), 2, 3)
	insertUsageRow(t, store, "demo:198.51.100.9", "d2", day, "provider_reported", "success", encodeTime(old.Add(time.Second)), 4, 5)
	res := store.RetentionPass(ctx, RetentionOptions{UsageEventsMode: RetentionModeDelete}, now)
	if res[1].Err != nil || res[1].Deleted != 2 {
		t.Fatalf("pass = %+v", res[1])
	}
	if n := countRows(t, store, `SELECT COUNT(*) FROM usage_daily_rollups WHERE account_id LIKE 'demo:%'`); n != 0 {
		t.Fatalf("%d rollup rows hold a demo IP", n)
	}
	if n := countRows(t, store, `SELECT request_count FROM usage_daily_rollups WHERE account_id = 'demo'`); n != 2 {
		t.Fatalf("demo rollup requests = %d", n)
	}
}

// Old rows that must be kept at the front of the table do not stall the
// walk: a capped pass resumes where the last one stopped.
func TestRetentionConcurrencyWalkResumesPastKeptRows(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	now := time.Now().UTC()
	old := encodeTime(now.Add(-concurrencyReservationsRetentionFloor - time.Hour))
	for i := 0; i < 6; i++ {
		insertConcurrencyRow(t, store, "a", fmt.Sprintf("active-%d", i), "active", old)
	}
	for i := 0; i < 3; i++ {
		insertConcurrencyRow(t, store, "a", fmt.Sprintf("done-%d", i), "released", old)
	}
	opts := RetentionOptions{ConcurrencyReservationsMode: RetentionModeDelete, BatchSize: 2, MaxRowsPerPass: 4}
	var deleted int64
	for pass := 0; pass < 4; pass++ {
		res := store.RetentionPass(ctx, opts, now)
		if res[0].Err != nil {
			t.Fatal(res[0].Err)
		}
		deleted += res[0].Deleted
	}
	if deleted != 3 {
		t.Fatalf("deleted %d over four capped passes, want the 3 finished rows", deleted)
	}
	if n := countRows(t, store, `SELECT COUNT(*) FROM concurrency_reservations WHERE status = 'active'`); n != 6 {
		t.Fatalf("active rows left = %d", n)
	}
}
