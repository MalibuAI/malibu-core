package requestlog

import (
	"path/filepath"
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/sqliteutil"
)

// SPEC-002 FR-O5: the money-database cache budget counts the tuned writer
// as one connection. Pin that, and that the cache pragmas reach it.
func TestOpenStoreWithCacheTuningKeepsOneWriterConnection(t *testing.T) {
	store, err := OpenStoreWithManualWALCheckpointAndCache(
		filepath.Join(t.TempDir(), "coordinator.db"),
		sqliteutil.CacheTuning{CacheSizeMiB: 64, MmapSizeMiB: 256},
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if got := store.DB().Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("tuned writer max open connections=%d, want 1", got)
	}
	var cache, mmap int64
	if err := store.DB().QueryRow(`PRAGMA cache_size`).Scan(&cache); err != nil {
		t.Fatal(err)
	}
	if err := store.DB().QueryRow(`PRAGMA mmap_size`).Scan(&mmap); err != nil {
		t.Fatal(err)
	}
	if cache != -64*1024 || mmap != 256<<20 {
		t.Fatalf("writer cache_size=%d mmap_size=%d", cache, mmap)
	}
}
