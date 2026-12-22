package sqlite

import (
	"context"
	"path/filepath"
	"testing"
)

func TestSetWALAutoCheckpointBounds(t *testing.T) {
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "g.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for pages, ok := range map[int]bool{99: false, 100: true, 4000: true, 65536: true, 65537: false} {
		if err := st.SetWALAutoCheckpoint(ctx, pages); (err == nil) != ok {
			t.Errorf("%d pages: err = %v, want ok=%v", pages, err, ok)
		}
	}
	st.db.SetMaxIdleConns(0) // every statement gets a new connection
	for _, tc := range [][2]int64{{4000, 64 << 20}, {65536, 65536 * 4120 * 5 / 4}} {
		if err := st.SetWALAutoCheckpoint(ctx, int(tc[0])); err != nil {
			t.Fatal(err)
		}
		var pages, limit int64
		if err := st.db.QueryRow(`PRAGMA wal_autocheckpoint`).Scan(&pages); err != nil {
			t.Fatal(err)
		}
		if err := st.db.QueryRow(`PRAGMA journal_size_limit`).Scan(&limit); err != nil {
			t.Fatal(err)
		}
		if pages != tc[0] || limit != tc[1] {
			t.Errorf("wal_autocheckpoint %d, journal_size_limit %d; want %v", pages, limit, tc)
		}
	}
}
