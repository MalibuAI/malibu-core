package replica

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"sync"
	"sync/atomic"
	"time"
)

// Wire format of one pass (all integers big-endian).
//
// Request (JSON): {"v":1,"block_pages":N,"hashes":"<base64 of the follower's
// block hashes, 32 bytes each, in block order>"}.
//
// Response (binary):
//
//	magic "MGPR", uint16 version,
//	16-byte source database ID, uint64 source generation, uint32 epoch,
//	uint32 page_size, uint32 page_count, uint32 block_pages, uint32 n_hashes,
//	n_hashes x 32-byte block hashes (the source snapshot),
//	frames: uint32 pgno (> 0) + page_size bytes, in strictly increasing pgno,
//	uint32 0 (end).
//
// A frame is sent for every page of every block whose hash differs from the
// follower's, or that the follower does not have.

var wireMagic = [4]byte{'M', 'G', 'P', 'R'}

// wireHeaderBytes is the fixed part of the response header.
const wireHeaderBytes = 4 + 2 + 16 + 8 + 4 + 4*4

// MaxRequestBytes bounds a sync request: room for the base64 hash list of a
// MaxPageCount database at DefaultBlockPages (smaller blocks on a database
// that large do not fit).
const MaxRequestBytes = (MaxPageCount/DefaultBlockPages*32)/3*4 + 64<<10

// SyncRequest is what a follower sends.
type SyncRequest struct {
	Version    int    `json:"v"`
	BlockPages int    `json:"block_pages"`
	Hashes     string `json:"hashes"`
}

func encodeHashes(h [][sha256.Size]byte) string {
	buf := make([]byte, 0, len(h)*sha256.Size)
	for _, x := range h {
		buf = append(buf, x[:]...)
	}
	return base64.StdEncoding.EncodeToString(buf)
}

func decodeHashes(s string) ([][sha256.Size]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(raw)%sha256.Size != 0 {
		return nil, errors.New("replica: hashes must be base64 of 32-byte blocks")
	}
	out := make([][sha256.Size]byte, len(raw)/sha256.Size)
	for i := range out {
		copy(out[i][:], raw[i*sha256.Size:])
	}
	return out, nil
}

// ParseSyncRequest reads and validates a follower request (at most
// MaxRequestBytes).
func ParseSyncRequest(r io.Reader) (SyncRequest, [][sha256.Size]byte, error) {
	var req SyncRequest
	dec := json.NewDecoder(io.LimitReader(r, MaxRequestBytes+1))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return req, nil, fmt.Errorf("replica: bad sync request: %w", err)
	}
	if req.Version != ProtocolVersion {
		return req, nil, fmt.Errorf("replica: protocol version %d not supported (this build speaks %d)", req.Version, ProtocolVersion)
	}
	if req.BlockPages < 1 || req.BlockPages > MaxBlockPages {
		return req, nil, fmt.Errorf("replica: block_pages %d outside [1, %d]", req.BlockPages, MaxBlockPages)
	}
	hashes, err := decodeHashes(req.Hashes)
	if err != nil {
		return req, nil, err
	}
	if len(hashes) > blocks(MaxPageCount, req.BlockPages) {
		return req, nil, errors.New("replica: too many block hashes")
	}
	return req, hashes, nil
}

// ErrSourceBusy means the source is already serving a pass; the caller
// answers 503 and the follower retries at its next interval.
var ErrSourceBusy = errors.New("replica: source is serving another pass")

// ErrCoolingDown means the source hashed its whole database recently and
// rests before hashing it again (see HashRest); the follower retries at its
// next interval.
var ErrCoolingDown = errors.New("replica: source is resting between full hashes")

// HashRest bounds the source's hashing load: after hashing the whole
// database in d, it serves no pass that needs another full hash for
// HashRest*d, so hashing takes at most 1/(1+HashRest) of the time (10% at
// the default 9) and the read snapshot a hash holds is short of most of the
// time. A large, busy database is therefore copied less often than the
// follower's interval.
var HashRest = 9

// MaxHashRest caps one rest, so a single slow hash (disk contention) cannot
// stop the copy for long.
const MaxHashRest = 5 * time.Minute

// ErrEmptySource means the source database has no pages yet.
var ErrEmptySource = errors.New("replica: source database has no pages yet")

// Source serves one database file to followers. It opens its own read-only
// handle per pass, so it never takes the writer's connection, and serves one
// pass at a time (a second concurrent request gets ErrSourceBusy instead of
// waiting).
type Source struct {
	path string
	id   Identity
	mu   sync.Mutex

	// A read-only connection kept across passes (it holds no lock between
	// them) and the manifest of the last pass: PRAGMA data_version on the
	// same connection changes whenever another connection has committed,
	// so an unchanged database is not hashed again.
	db         *sql.DB
	conn       *sql.Conn
	cached     Manifest
	cachedVer  int64
	haveCache  bool
	fullHashes int // manifests computed (for tests)
	hashEnd    time.Time
	hashTook   time.Duration

	statsMu      sync.RWMutex
	statHashTook time.Duration
	statHashEnd  time.Time
	statHashes   int
	inFlight     atomic.Bool
}

// IsBusy reports whether this source is currently serving a pass.
func (s *Source) IsBusy() bool {
	return s.inFlight.Load()
}

// HashStats returns the most recent full-hash duration, completion time, and
// total number of full hashes computed since this Source was created.
func (s *Source) HashStats() (lastDuration time.Duration, lastEnd time.Time, fullHashes int) {
	s.statsMu.RLock()
	defer s.statsMu.RUnlock()
	return s.statHashTook, s.statHashEnd, s.statHashes
}

// NewSource returns a Source for the SQLite database at path, serving it
// under the given identity (from StartGeneration).
func NewSource(path string, id Identity) *Source { return &Source{path: path, id: id} }

func readOnlyDSN(path string) string {
	v := url.Values{}
	v.Add("mode", "ro")
	v.Add("_pragma", "busy_timeout=5000")
	return "file:" + path + "?" + v.Encode()
}

// Serve writes one pass for a follower whose copy has the given block hashes.
// Everything written comes from one read transaction. ErrSourceBusy and
// ErrEmptySource are returned before anything is written.
func (s *Source) Serve(ctx context.Context, w io.Writer, blockPages int, theirs [][sha256.Size]byte) error {
	if !s.mu.TryLock() {
		return ErrSourceBusy
	}
	s.inFlight.Store(true)
	defer func() {
		s.inFlight.Store(false)
		s.mu.Unlock()
	}()
	err := s.serve(ctx, w, blockPages, theirs)
	if err != nil && !errors.Is(err, ErrEmptySource) && !errors.Is(err, ErrCoolingDown) {
		s.closeConn() // reopen, and rehash, on the next pass
	}
	return err
}

// Close releases the source's connection. It waits at most a few seconds
// for a running pass (whose connection the caller has already closed).
func (s *Source) Close() error {
	for deadline := time.Now().Add(5 * time.Second); !s.mu.TryLock(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			return ErrSourceBusy
		}
	}
	defer s.mu.Unlock()
	s.closeConn()
	return nil
}

func (s *Source) closeConn() {
	if s.conn != nil {
		_ = s.conn.Close()
	}
	if s.db != nil {
		_ = s.db.Close()
	}
	s.db, s.conn, s.haveCache = nil, nil, false
}

func (s *Source) serve(ctx context.Context, w io.Writer, blockPages int, theirs [][sha256.Size]byte) error {
	if s.conn == nil {
		db, err := sql.Open("sqlite", readOnlyDSN(s.path))
		if err != nil {
			return err
		}
		db.SetMaxOpenConns(1)
		conn, err := db.Conn(ctx)
		if err != nil {
			_ = db.Close()
			return err
		}
		s.db, s.conn, s.haveCache = db, conn, false
	}
	tx, err := s.conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("replica: begin snapshot: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	size, count, err := pageGeometry(ctx, tx) // starts the snapshot
	if err != nil {
		return err
	}
	var ver int64
	if err := tx.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&ver); err != nil {
		return fmt.Errorf("replica: read data_version: %w", err)
	}
	var ours Manifest
	if s.haveCache && ver == s.cachedVer && s.cached.BlockPages == blockPages && s.cached.PageSize == size && s.cached.PageCount == count {
		ours = s.cached
	} else {
		if s.hashTook > 0 && time.Since(s.hashEnd) < min(time.Duration(HashRest)*s.hashTook, MaxHashRest) {
			return ErrCoolingDown
		}
		began := time.Now()
		if ours, err = readManifest(ctx, tx, blockPages); err != nil {
			return err
		}
		s.hashEnd, s.hashTook = time.Now(), time.Since(began)
		s.fullHashes++
		s.statsMu.Lock()
		s.statHashEnd, s.statHashTook, s.statHashes = s.hashEnd, s.hashTook, s.fullHashes
		s.statsMu.Unlock()
		s.cached, s.cachedVer, s.haveCache = ours, ver, true
	}
	if ours.PageCount == 0 {
		return ErrEmptySource
	}
	bw := bufio.NewWriterSize(w, 256<<10)
	hdr := make([]byte, 0, wireHeaderBytes)
	hdr = append(hdr, wireMagic[:]...)
	hdr = binary.BigEndian.AppendUint16(hdr, ProtocolVersion)
	hdr = append(hdr, s.id.ID[:]...)
	hdr = binary.BigEndian.AppendUint64(hdr, s.id.Generation)
	hdr = binary.BigEndian.AppendUint32(hdr, s.id.Epoch)
	hdr = binary.BigEndian.AppendUint32(hdr, uint32(ours.PageSize))
	hdr = binary.BigEndian.AppendUint32(hdr, uint32(ours.PageCount))
	hdr = binary.BigEndian.AppendUint32(hdr, uint32(ours.BlockPages))
	hdr = binary.BigEndian.AppendUint32(hdr, uint32(len(ours.Hashes)))
	if _, err := bw.Write(hdr); err != nil {
		return err
	}
	for _, h := range ours.Hashes {
		if _, err := bw.Write(h[:]); err != nil {
			return err
		}
	}
	for i, h := range ours.Hashes {
		if i < len(theirs) && theirs[i] == h {
			continue
		}
		first, last := blockRange(i, ours.BlockPages, ours.PageCount)
		if err := writeFrames(ctx, tx, bw, first, last, ours.PageSize); err != nil {
			return err
		}
	}
	var end [4]byte
	if _, err := bw.Write(end[:]); err != nil {
		return err
	}
	return bw.Flush()
}

func writeFrames(ctx context.Context, tx *sql.Tx, w io.Writer, first, last, pageSize int) error {
	rows, err := tx.QueryContext(ctx, `SELECT pgno, data FROM sqlite_dbpage WHERE pgno BETWEEN ? AND ? ORDER BY pgno`, first, last)
	if err != nil {
		return fmt.Errorf("replica: read pages: %w", err)
	}
	defer rows.Close()
	want := first
	var num [4]byte
	for rows.Next() {
		var pgno int
		var data []byte
		if err := rows.Scan(&pgno, &data); err != nil {
			return err
		}
		if pgno != want || len(data) != pageSize {
			return fmt.Errorf("%w: page %d (want %d) has %d bytes", errBadSnapshot, pgno, want, len(data))
		}
		binary.BigEndian.PutUint32(num[:], uint32(pgno))
		if _, err := w.Write(num[:]); err != nil {
			return err
		}
		if _, err := w.Write(data); err != nil {
			return err
		}
		want++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if want != last+1 {
		return fmt.Errorf("%w: pages %d-%d incomplete", errBadSnapshot, first, last)
	}
	return nil
}
