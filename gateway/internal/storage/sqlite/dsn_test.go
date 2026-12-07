package sqlite

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

func TestSQLiteDSNSetsJournalSizeLimitAndAutoVacuumIncremental(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "gateway.db")
	db, err := sql.Open("sqlite", sqliteDSN(dbPath))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if _, err := db.Exec(`CREATE TABLE probe (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("create table: %v", err)
	}

	var limit int64
	if err := db.QueryRow(`PRAGMA journal_size_limit`).Scan(&limit); err != nil {
		t.Fatalf("query PRAGMA journal_size_limit: %v", err)
	}
	if limit != defaultJournalSizeLimitBytes {
		t.Fatalf("PRAGMA journal_size_limit = %d, want %d", limit, defaultJournalSizeLimitBytes)
	}

	var autoVacuum int
	if err := db.QueryRow(`PRAGMA auto_vacuum`).Scan(&autoVacuum); err != nil {
		t.Fatalf("query PRAGMA auto_vacuum: %v", err)
	}
	// SQLite PRAGMA auto_vacuum: 0 = NONE, 1 = FULL, 2 = INCREMENTAL.
	if autoVacuum != 2 {
		t.Fatalf("PRAGMA auto_vacuum = %d, want 2 (INCREMENTAL)", autoVacuum)
	}
}

func TestSQLiteDSNSafeOnExistingAutoVacuumNoneDB(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy-gateway.db")
	legacyDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open legacy sqlite: %v", err)
	}
	if _, err := legacyDB.Exec(`PRAGMA auto_vacuum = NONE; CREATE TABLE legacy (id INTEGER PRIMARY KEY);`); err != nil {
		_ = legacyDB.Close()
		t.Fatalf("seed legacy db: %v", err)
	}
	if err := legacyDB.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	db, err := sql.Open("sqlite", sqliteDSN(dbPath))
	if err != nil {
		t.Fatalf("reopen with sqliteDSN: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	var limit int64
	if err := db.QueryRow(`PRAGMA journal_size_limit`).Scan(&limit); err != nil {
		t.Fatalf("query PRAGMA journal_size_limit: %v", err)
	}
	if limit != defaultJournalSizeLimitBytes {
		t.Fatalf("PRAGMA journal_size_limit = %d, want %d", limit, defaultJournalSizeLimitBytes)
	}
}
