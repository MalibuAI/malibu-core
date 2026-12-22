package sqlite

import (
	"net/url"
	"strings"
)

// defaultJournalSizeLimitBytes bounds SQLite's persisted -wal file size (64 MiB)
// after checkpoints so a transient write spike does not pin disk space forever.
const defaultJournalSizeLimitBytes = 64 << 20

// sqliteDSN builds a modernc.org/sqlite DSN with the project's standard
// pragma set (busy_timeout, foreign_keys, auto_vacuum=INCREMENTAL, WAL,
// synchronous=NORMAL, secure_delete=ON, journal_size_limit=64MiB,
// cache_size=-16MiB, mmap_size=64MiB). Private page cache is capped at
// 48 MiB worst case across 1 writer (-16384 KiB) + 8 read-only connections
// (-4096 KiB each); mmap is shared file-backed OS page cache.
//
// auto_vacuum(INCREMENTAL) is applied before journal_mode(WAL) so brand-new
// databases initialize with incremental auto-vacuum enabled; on existing
// databases it is a safe no-op until the next VACUUM.
//
// ARCH-5: this helper mirrors the coordinator SQLite helper where the
// deployment constraints match. The duplication is intentional: gateway and
// coordinator are independent Go modules, and introducing a shared library
// would re-couple them on every DSN tweak. The 2026-06-10 repo audit
// (ARCH-5) records the conscious-debt reasoning.
func sqliteDSN(path string) string {
	values := url.Values{}
	for _, pragma := range []string{
		"busy_timeout=5000",
		"foreign_keys=1",
		"auto_vacuum(INCREMENTAL)",
		"journal_mode(WAL)",
		"synchronous(NORMAL)",
		"secure_delete(ON)",
		"journal_size_limit=67108864",
		"cache_size(-16384)",
		"mmap_size(67108864)",
	} {
		values.Add("_pragma", pragma)
	}
	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	return path + separator + values.Encode()
}

// sqliteReadOnlyDSN returns a read-only DSN for the same file in WAL mode.
// Used by Open's `OpenReadOnly` counterpart (M2-4 / PERF-4) so the gateway
// can route GET-only handlers (explorer, usage) through a separate handle
// with a larger conn cap, while the primary handle stays capped at 1 to
// serialize `BEGIN IMMEDIATE` writes.
//
// modernc.org/sqlite parses the standard `mode=ro` URI parameter for
// open-time read-only intent. We also assert `query_only=1` as a
// per-connection pragma so every connection in the pool is locked into
// read mode at the SQLite engine level (defense in depth against an
// accidental write routed through readStore()).
func sqliteReadOnlyDSN(path string) string {
	values := url.Values{}
	values.Add("mode", "ro")
	for _, pragma := range []string{
		"busy_timeout=5000",
		"foreign_keys=1",
		// journal_mode is set by the primary writer; the read handle
		// follows. synchronous pinned to NORMAL for parity.
		"synchronous(NORMAL)",
		"query_only(1)",
		"cache_size(-4096)",
		"mmap_size(67108864)",
	} {
		values.Add("_pragma", pragma)
	}
	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	return path + separator + values.Encode()
}
