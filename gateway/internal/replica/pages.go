// Package replica keeps a standby copy of a gateway SQLite database in step
// with the primary's, page by page, over the peer channel.
//
// One pass works like sqlite3_rsync:
//
//  1. The follower (standby) hashes its own copy in blocks of BlockPages pages,
//     read through the sqlite_dbpage virtual table, and sends the hashes.
//  2. The source (primary) opens one read transaction, so everything it sends
//     comes from a single consistent snapshot. It hashes its blocks the same
//     way, then streams its page size, page count and block hashes, followed by
//     every page of every block whose hash differs.
//  3. The follower writes those pages through sqlite_dbpage in one write
//     transaction, truncates to the source's page count, and writes page 1
//     last. Before it commits, it re-hashes the whole copy inside that
//     transaction. If any block differs from the source's hashes, it rolls
//     back, so the copy only ever moves from one source snapshot to another.
//
// A copy being followed must not be open anywhere else: a connection that is
// already open can keep serving pages it cached before a pass. The follower
// opens a fresh connection for every pass and closes it afterwards.
package replica

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"hash"
)

const (
	// ProtocolVersion is the peer sync protocol spoken by this build.
	ProtocolVersion = 1
	// DefaultBlockPages is the number of pages per hashed block (256 KiB at
	// the default 4 KiB page size).
	DefaultBlockPages = 64
	// MaxBlockPages bounds a requested block size.
	MaxBlockPages = 4096
	// MaxPageSize is SQLite's largest page size.
	MaxPageSize = 65536
	// MaxPageCount bounds a database this package will copy (64 GiB at 4 KiB
	// pages); it caps the hash list and the stream a peer may send.
	MaxPageCount = 1 << 24
)

var errBadSnapshot = errors.New("replica: database snapshot is not usable")

// Manifest describes one consistent snapshot of a database.
type Manifest struct {
	PageSize   int
	PageCount  int
	BlockPages int
	Hashes     [][sha256.Size]byte
}

// blocks returns the number of blocks for pageCount pages.
func blocks(pageCount, blockPages int) int {
	if pageCount == 0 {
		return 0
	}
	return (pageCount + blockPages - 1) / blockPages
}

// blockRange returns the first and last page (1-based, inclusive) of block i.
func blockRange(i, blockPages, pageCount int) (int, int) {
	first := i*blockPages + 1
	last := first + blockPages - 1
	if last > pageCount {
		last = pageCount
	}
	return first, last
}

// hashPage adds a page to a block hash. On page 1 the file change counter
// (header bytes 24-27) and version-valid-for (92-95) are hashed as zero: they
// are per-file bookkeeping that each copy's own commits advance, not
// database content.
func hashPage(h hash.Hash, pgno int, data []byte) {
	if pgno != 1 || len(data) < 100 {
		h.Write(data)
		return
	}
	var zero [4]byte
	h.Write(data[:24])
	h.Write(zero[:])
	h.Write(data[28:92])
	h.Write(zero[:])
	h.Write(data[96:])
}

// queryer is the part of *sql.Conn and *sql.Tx this package reads through.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// pageGeometry reads the page size and page count of the main database.
func pageGeometry(ctx context.Context, q queryer) (int, int, error) {
	var size, count int
	if err := q.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&size); err != nil {
		return 0, 0, fmt.Errorf("replica: read page_size: %w", err)
	}
	if err := q.QueryRowContext(ctx, `PRAGMA page_count`).Scan(&count); err != nil {
		return 0, 0, fmt.Errorf("replica: read page_count: %w", err)
	}
	if size < 512 || size > MaxPageSize || size&(size-1) != 0 || count < 0 || count > MaxPageCount {
		return 0, 0, fmt.Errorf("%w: page_size %d, page_count %d", errBadSnapshot, size, count)
	}
	return size, count, nil
}

// readManifest hashes every block of the database q reads. The caller holds
// the transaction that pins the snapshot, so geometry and pages agree.
func readManifest(ctx context.Context, q queryer, blockPages int) (Manifest, error) {
	size, count, err := pageGeometry(ctx, q)
	if err != nil {
		return Manifest{}, err
	}
	m := Manifest{PageSize: size, PageCount: count, BlockPages: blockPages}
	m.Hashes = make([][sha256.Size]byte, blocks(count, blockPages))
	if count == 0 {
		return m, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT pgno, data FROM sqlite_dbpage WHERE pgno <= ? ORDER BY pgno`, count)
	if err != nil {
		return Manifest{}, fmt.Errorf("replica: read pages: %w", err)
	}
	defer rows.Close()
	want := 1
	h := sha256.New()
	for rows.Next() {
		var pgno int
		var data []byte
		if err := rows.Scan(&pgno, &data); err != nil {
			return Manifest{}, fmt.Errorf("replica: scan page: %w", err)
		}
		if pgno != want || len(data) != size {
			return Manifest{}, fmt.Errorf("%w: page %d (want %d) has %d bytes", errBadSnapshot, pgno, want, len(data))
		}
		hashPage(h, pgno, data)
		if pgno%blockPages == 0 || pgno == count {
			copy(m.Hashes[(pgno-1)/blockPages][:], h.Sum(nil))
			h.Reset()
		}
		want++
	}
	if err := rows.Err(); err != nil {
		return Manifest{}, fmt.Errorf("replica: read pages: %w", err)
	}
	if want != count+1 {
		return Manifest{}, fmt.Errorf("%w: read %d of %d pages", errBadSnapshot, want-1, count)
	}
	return m, nil
}
