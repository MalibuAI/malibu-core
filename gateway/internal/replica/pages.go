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
//     transaction, sets the size to the source's page count, and writes page 1
//     last. Before it commits, every changed block must have arrived whole
//     and hash to the source's block hash; blocks the source did not send
//     already hashed equal when the pass began. Any other stream rolls back.
//  4. After the commit, the follower re-hashes the whole copy through a fresh
//     connection. A flag file (UnverifiedSuffix) is present from before the
//     write until a pass verifies, so a copy without the flag is exactly one
//     source snapshot.
//
// Every pass also carries the source's identity (a random ID kept next to
// the primary's database) and generation (bumped each time a primary
// starts). The follower records both in its marker and refuses a different
// ID or an older generation, so a fresh or restored database on the primary
// side never silently replaces a good copy.
//
// Trust: both peers derive one key from a shared seed and accept only that
// key (and, while a seed is rotated, the other seed's: AcceptAlso). Any
// holder of the seed can read the whole database or act as a source, so the
// seed must be delivered as a secret and the peer port must reach the
// standby only. A source also bounds what one peer can hold: one pass per
// database, a stall deadline, a minimum read rate and a pass time limit.
//
// A copy being followed must not be open anywhere else: a connection that is
// already open can keep serving pages it cached before a pass. The follower
// opens a fresh connection for every pass, holds an exclusive lock on the
// copy for the pass, and closes both afterwards.
package replica

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
)

const (
	// ProtocolVersion is the v1 block-diff peer sync protocol.
	ProtocolVersion = 1
	// ProtocolVersionDelta is the v2 protocol adding WAL-tracked page-delta sync.
	ProtocolVersionDelta = 2
	// wireModeBlockDiff sends full block hashes and all pages of differing blocks.
	wireModeBlockDiff uint8 = 0
	// wireModePageDelta sends only updated block hashes and individually dirty pages.
	wireModePageDelta uint8 = 1
	// DefaultBlockPages is the number of pages per hashed block (256 KiB at
	// the default 4 KiB page size).
	DefaultBlockPages = 64
	// MaxBlockPages bounds a requested block size.
	MaxBlockPages = 4096
	// MaxPageSize is SQLite's largest page size.
	MaxPageSize = 65536
	// MaxPageCount bounds the page count of a database this package will
	// copy; it caps the hash list a peer may send.
	MaxPageCount = 1 << 24
	// MaxDatabaseBytes bounds the size of a database this package will copy
	// (and so the stream a peer may send).
	MaxDatabaseBytes = 64 << 30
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

// hashPage adds a page to a block hash. On page 1 three header fields are
// hashed as zero: the file change counter (bytes 24-27), version-valid-for
// (92-95) and the SQLite version that last wrote the page (96-99). Each
// copy's own commits rewrite them; they are not database content.
func hashPage(h hash.Hash, pgno int, data []byte) {
	if pgno != 1 || len(data) < 100 {
		h.Write(data)
		return
	}
	var zero [8]byte
	h.Write(data[:24])
	h.Write(zero[:4])
	h.Write(data[28:92])
	h.Write(zero[:8])
	h.Write(data[100:])
}

// lockBytePage is the page that holds SQLite's lock bytes (offset 1 GiB).
func lockBytePage(pageSize int) int { return (1 << 30 / pageSize) + 1 }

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
	if size < 512 || size > MaxPageSize || size&(size-1) != 0 || count < 0 || count > MaxPageCount || int64(count)*int64(size) > MaxDatabaseBytes {
		return 0, 0, fmt.Errorf("%w: page_size %d, page_count %d", errBadSnapshot, size, count)
	}
	return size, count, nil
}

// queryPages reads pages first to last in order. sqlite_dbpage can seek only on
// pgno = x: with a range condition every query walks all page numbers of the
// database, so a range is read as one lookup per page.
func queryPages(ctx context.Context, q queryer, first, last int) (*sql.Rows, error) {
	return q.QueryContext(ctx, `WITH RECURSIVE n(i) AS (SELECT ?1 UNION ALL SELECT i + 1 FROM n WHERE i < ?2)
		SELECT p.pgno, p.data FROM n CROSS JOIN sqlite_dbpage AS p ON p.pgno = n.i`, first, last)
}

// testHookPageHashed, when set, runs after each page of a full hash.
var testHookPageHashed func(pgno int)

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
		if testHookPageHashed != nil {
			testHookPageHashed(pgno)
		}
		if err := ctx.Err(); err != nil {
			return Manifest{}, fmt.Errorf("replica: read pages: %w", err)
		}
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

// manifestDigest commits to a manifest's geometry and every block hash.
func manifestDigest(m Manifest) [sha256.Size]byte {
	h := sha256.New()
	var buf [12]byte
	binary.BigEndian.PutUint32(buf[0:4], uint32(m.PageSize))
	binary.BigEndian.PutUint32(buf[4:8], uint32(m.PageCount))
	binary.BigEndian.PutUint32(buf[8:12], uint32(m.BlockPages))
	h.Write(buf[:])
	for i := range m.Hashes {
		h.Write(m.Hashes[i][:])
	}
	var out [sha256.Size]byte
	copy(out[:], h.Sum(nil))
	return out
}

// hashBlock computes the block hash for block index bi in the snapshot q reads.
func hashBlock(ctx context.Context, q queryer, bi, blockPages, pageSize, pageCount int) ([sha256.Size]byte, error) {
	first, last := blockRange(bi, blockPages, pageCount)
	rows, err := queryPages(ctx, q, first, last)
	if err != nil {
		return [sha256.Size]byte{}, fmt.Errorf("replica: read block %d: %w", bi, err)
	}
	defer rows.Close()
	want := first
	h := sha256.New()
	for rows.Next() {
		var pgno int
		var data []byte
		if err := rows.Scan(&pgno, &data); err != nil {
			return [sha256.Size]byte{}, fmt.Errorf("replica: scan block %d page: %w", bi, err)
		}
		if pgno != want || len(data) != pageSize {
			return [sha256.Size]byte{}, fmt.Errorf("%w: page %d (want %d) has %d bytes", errBadSnapshot, pgno, want, len(data))
		}
		hashPage(h, pgno, data)
		want++
	}
	if err := rows.Err(); err != nil {
		return [sha256.Size]byte{}, fmt.Errorf("replica: read block %d: %w", bi, err)
	}
	if want != last+1 {
		return [sha256.Size]byte{}, fmt.Errorf("%w: block %d incomplete (%d..%d)", errBadSnapshot, bi, first, last)
	}
	var out [sha256.Size]byte
	copy(out[:], h.Sum(nil))
	return out, nil
}
