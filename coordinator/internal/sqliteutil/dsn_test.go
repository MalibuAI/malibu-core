package sqliteutil

import (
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
