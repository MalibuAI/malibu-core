package sqliteutil

import (
	"fmt"
	"net/url"
	"strings"
)

// DefaultJournalSizeLimitBytes bounds SQLite's persisted -wal file size (64 MiB)
// after checkpoints so a transient write spike does not pin disk space forever.
const DefaultJournalSizeLimitBytes = 64 << 20

// WithPragmas builds a modernc.org/sqlite DSN with the project's standard
// pragma set (busy_timeout, foreign_keys, WAL, synchronous=FULL,
// journal_size_limit=64MiB).
//
// ARCH-5: this helper deliberately mirrors the gateway SQLite DSN shape while
// remaining coordinator-owned. The duplication is intentional — coordinator
// and gateway are deployed as independent Go modules, and introducing a shared
// library would re-couple them on every DSN tweak. The 2026-06-10
// repo audit (ARCH-5) records the conscious-debt reasoning.
//
// SPEC-016 §3.1 requires synchronous=FULL on every connection
// touching provider_payout_addresses or payout_attempts. Because
// the coordinator shares one *sql.DB handle across requestlog,
// billing, audit, and payout (SPEC-016 §4.8a / §4.8b same-DB
// pins make the shared handle structurally necessary), the DSN
// is the only place to set the per-connection pragma. The prior
// value was NORMAL; the change carries a non-trivial write-
// throughput cost on every billing/requestlog INSERT, and is
// called out explicitly in SPEC-016 IMPL Step 1 audit prompt.
func WithPragmas(path string) string {
	values := url.Values{}
	for _, pragma := range []string{
		"busy_timeout=5000",
		"foreign_keys=1",
		"journal_mode(WAL)",
		"synchronous(FULL)",
		"journal_size_limit=67108864",
	} {
		values.Add("_pragma", pragma)
	}
	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	return path + separator + values.Encode()
}

// WithManualWALCheckpointPragmas disables SQLite's autocheckpoint for a DB
// handle whose owner starts an explicit off-hot-path checkpoint loop.
func WithManualWALCheckpointPragmas(path string) string {
	base := WithPragmas(path)
	values := url.Values{}
	values.Add("_pragma", "wal_autocheckpoint(0)")
	separator := "?"
	if strings.Contains(base, "?") {
		separator = "&"
	}
	return base + separator + values.Encode()
}

// ReadOnlyDSN builds a strictly read-only modernc.org/sqlite DSN.
// Opens with mode=ro and applies PRAGMA query_only=ON at connection
// init via a pragma — no journal_mode toggle, no synchronous toggle,
// no writable connection. SPEC-002 v1.5.1 R-2 / issue #197 R3 code:
// used by `coordinator migrate-indexes --check` so the read-only
// introspection never persists journal-mode metadata or runs ALTER
// TABLE on a legacy DB.
func ReadOnlyDSN(path string) string {
	values := url.Values{}
	values.Set("mode", "ro")
	for _, pragma := range []string{
		"busy_timeout=5000",
		"query_only(true)",
	} {
		values.Add("_pragma", pragma)
	}
	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	return path + separator + values.Encode()
}

// CacheTuning sets SQLite's per-connection page cache (cache_size) and
// memory-mapped I/O window (mmap_size), SPEC-002 FR-O5. cache_size is
// private to each connection and grows only as pages are touched. mmap_size
// maps the database file into the process: SQLite reads pages through the
// mapping (writes still go through the WAL), so mapped pages are the file's
// shared, reclaimable OS page cache, counted once however many connections
// map them. With mmap on, an I/O error on a mapped page stops the process
// (SIGBUS) rather than returning an error. Defaults live in config.Default().
// A zero CacheSizeMiB keeps SQLite's
// built-in default (about 2 MiB); a zero MmapSizeMiB disables mmap (SQLite's
// default).
type CacheTuning struct {
	CacheSizeMiB int
	MmapSizeMiB  int
}

// WithCacheTuning appends cache_size and mmap_size pragmas to a DSN built by
// WithPragmas, WithManualWALCheckpointPragmas or ReadOnlyDSN. modernc applies
// _pragma values on every new connection, so each pooled connection gets the
// same limits.
func WithCacheTuning(dsn string, tuning CacheTuning) string {
	values := url.Values{}
	if tuning.CacheSizeMiB > 0 {
		// A negative cache_size is a size in KiB rather than a page count, so
		// the limit does not depend on page_size.
		values.Add("_pragma", fmt.Sprintf("cache_size(%d)", -int64(tuning.CacheSizeMiB)*1024))
	}
	if tuning.MmapSizeMiB > 0 {
		values.Add("_pragma", fmt.Sprintf("mmap_size(%d)", int64(tuning.MmapSizeMiB)<<20))
	}
	if len(values) == 0 {
		return dsn
	}
	separator := "?"
	if strings.Contains(dsn, "?") {
		separator = "&"
	}
	return dsn + separator + values.Encode()
}
