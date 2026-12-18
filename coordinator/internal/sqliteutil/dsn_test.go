package sqliteutil

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

func TestWithPragmasSetsJournalSizeLimit(t *testing.T) {
	cases := []struct {
		name  string
		build func(string) string
	}{
		{name: "WithPragmas", build: WithPragmas},
		{name: "WithManualWALCheckpointPragmas", build: WithManualWALCheckpointPragmas},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "coordinator.db")
			db, err := sql.Open("sqlite", tc.build(dbPath))
			if err != nil {
				t.Fatalf("open sqlite: %v", err)
			}
			t.Cleanup(func() { _ = db.Close() })

			var limit int64
			if err := db.QueryRow(`PRAGMA journal_size_limit`).Scan(&limit); err != nil {
				t.Fatalf("query PRAGMA journal_size_limit: %v", err)
			}
			if limit != DefaultJournalSizeLimitBytes {
				t.Fatalf("PRAGMA journal_size_limit = %d, want %d", limit, DefaultJournalSizeLimitBytes)
			}
		})
	}
}

func TestWithCacheTuningAppliesPragmasOnEveryConnection(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "coordinator.db")
	tuning := CacheTuning{CacheSizeMiB: 64, MmapSizeMiB: 256}
	writer, err := sql.Open("sqlite", WithCacheTuning(WithManualWALCheckpointPragmas(dbPath), tuning))
	if err != nil {
		t.Fatalf("open writer: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	if _, err := writer.Exec(`CREATE TABLE t (x INTEGER)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	assertCachePragmas(t, writer, -64*1024, 256<<20)

	readerTuning := CacheTuning{CacheSizeMiB: 4, MmapSizeMiB: 256}
	reader, err := sql.Open("sqlite", WithCacheTuning(ReadOnlyDSN(dbPath), readerTuning))
	if err != nil {
		t.Fatalf("open reader: %v", err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	reader.SetMaxOpenConns(2)
	// Hold two connections at once so both are distinct pooled connections.
	ctx := context.Background()
	c1, err := reader.Conn(ctx)
	if err != nil {
		t.Fatalf("conn 1: %v", err)
	}
	defer c1.Close()
	c2, err := reader.Conn(ctx)
	if err != nil {
		t.Fatalf("conn 2: %v", err)
	}
	defer c2.Close()
	for i, c := range []*sql.Conn{c1, c2} {
		var cache, mmap int64
		if err := c.QueryRowContext(ctx, `PRAGMA cache_size`).Scan(&cache); err != nil {
			t.Fatalf("conn %d cache_size: %v", i, err)
		}
		if err := c.QueryRowContext(ctx, `PRAGMA mmap_size`).Scan(&mmap); err != nil {
			t.Fatalf("conn %d mmap_size: %v", i, err)
		}
		if cache != -4*1024 || mmap != 256<<20 {
			t.Fatalf("conn %d cache_size=%d mmap_size=%d", i, cache, mmap)
		}
	}
}

func TestWithCacheTuningZeroKeepsDSN(t *testing.T) {
	dsn := WithPragmas("file:x.db")
	if got := WithCacheTuning(dsn, CacheTuning{}); got != dsn {
		t.Fatalf("zero tuning changed DSN: %q", got)
	}
}

func assertCachePragmas(t *testing.T, db *sql.DB, wantCache, wantMmap int64) {
	t.Helper()
	var cache, mmap int64
	if err := db.QueryRow(`PRAGMA cache_size`).Scan(&cache); err != nil {
		t.Fatalf("PRAGMA cache_size: %v", err)
	}
	if err := db.QueryRow(`PRAGMA mmap_size`).Scan(&mmap); err != nil {
		t.Fatalf("PRAGMA mmap_size: %v", err)
	}
	if cache != wantCache || mmap != wantMmap {
		t.Fatalf("cache_size=%d want %d; mmap_size=%d want %d", cache, wantCache, mmap, wantMmap)
	}
}
