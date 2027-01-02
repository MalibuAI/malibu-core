package requestlog

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// #355 P1.5 follow-up: a request_log whose schema cannot be read reports every key
// unknown, with its error, instead of failing MigrationState.
func TestMigrationStateUnreadableSchemaReportsUnknown(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "coordinator.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE keep (id INTEGER PRIMARY KEY)`,
		`PRAGMA writable_schema = ON`,
		`INSERT INTO sqlite_master (type, name, tbl_name, rootpage, sql) VALUES ('table', 'request_log', 'request_log', 0, 'CREATE VIRTUAL TABLE request_log USING no_such_module()')`,
		`PRAGMA writable_schema = OFF`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	_ = db.Close()
	store, err := OpenStoreReadOnly(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	status, err := store.MigrationState(context.Background())
	if err != nil {
		t.Fatalf("MigrationState err=%v, want per-key unknown", err)
	}
	if status.Aggregate != "unknown" || len(status.Keys) != len(migrationKeyDefs) {
		t.Fatalf("aggregate=%q keys=%d want unknown over %d keys", status.Aggregate, len(status.Keys), len(migrationKeyDefs))
	}
	for _, k := range status.Keys {
		if k.State != "unknown" || k.Error == "" || k.ColumnsPresent || k.IndexPresent {
			t.Fatalf("key %+v want unknown with an error", k)
		}
	}
}

func TestFoldMigrationState(t *testing.T) {
	for _, tc := range []struct{ agg, key, want string }{
		{"indexed", "indexed", "indexed"},
		{"indexed", "unindexed", "unindexed"},
		{"unindexed", "unknown", "unknown"},
		{"unknown", "unindexed", "unknown"},
		{"unknown", "legacy", "legacy"},
		{"legacy", "unknown", "legacy"},
		{"indexed", "bogus", "unknown"},
	} {
		if got := FoldMigrationState(tc.agg, tc.key); got != tc.want {
			t.Errorf("FoldMigrationState(%q, %q)=%q want %q", tc.agg, tc.key, got, tc.want)
		}
	}
}
