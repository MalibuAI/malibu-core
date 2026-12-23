package replica

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"path/filepath"
	"sort"
	"strings"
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

// wireHeaderBytes is the fixed part of the v1 response header.
const wireHeaderBytes = 4 + 2 + 16 + 8 + 4 + 4*4

// wireV2HeaderBytes is the fixed part of the v2 response header:
// magic(4) + version(2) + id(16) + gen(8) + epoch(4) + page_size(4) +
// page_count(4) + block_pages(4) + mode(1) + seq(8) + manifest_digest(32).
const wireV2HeaderBytes = 4 + 2 + 16 + 8 + 4 + 4*3 + 1 + 8 + sha256.Size

const (
	maxDeltaHistory = 64
	maxDeltaPages   = 131072
)

// MaxRequestBytes bounds a sync request: room for the base64 hash list of a
// MaxPageCount database at DefaultBlockPages (smaller blocks on a database
// that large do not fit).
const MaxRequestBytes = (MaxPageCount/DefaultBlockPages*32)/3*4 + 64<<10

// SyncRequest is what a follower sends.
type SyncRequest struct {
	Version    int    `json:"v"`
	BlockPages int    `json:"block_pages"`
	Hashes     string `json:"hashes,omitempty"`
	BaseSeq    uint64 `json:"base_seq,omitempty"`
	BaseHash   string `json:"base_hash,omitempty"`
}

func (r SyncRequest) isDelta() bool {
	return r.Version == ProtocolVersionDelta && r.BaseSeq > 0
}

func parseBaseHash(s string) ([sha256.Size]byte, bool) {
	var out [sha256.Size]byte
	if len(s) != 2*sha256.Size {
		return out, false
	}
	n, err := hex.Decode(out[:], []byte(s))
	return out, err == nil && n == sha256.Size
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
	if req.Version != ProtocolVersion && req.Version != ProtocolVersionDelta {
		return req, nil, fmt.Errorf("replica: protocol version %d not supported (this build speaks %d and %d)", req.Version, ProtocolVersion, ProtocolVersionDelta)
	}
	if req.BlockPages < 1 || req.BlockPages > MaxBlockPages {
		return req, nil, fmt.Errorf("replica: block_pages %d outside [1, %d]", req.BlockPages, MaxBlockPages)
	}
	if req.Version == ProtocolVersion {
		if req.BaseSeq != 0 || req.BaseHash != "" {
			return req, nil, errors.New("replica: base_seq/base_hash require protocol version 2")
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
	// Protocol v2: either fast-delta (BaseSeq > 0, BaseHash hex, no Hashes)
	// or full block-diff (BaseSeq == 0, BaseHash empty, Hashes present).
	if req.BaseSeq > 0 {
		if req.Hashes != "" {
			return req, nil, errors.New("replica: delta request must not include hashes")
		}
		if _, ok := parseBaseHash(req.BaseHash); !ok {
			return req, nil, errors.New("replica: delta request requires 64-hex base_hash")
		}
		return req, nil, nil
	}
	if req.BaseHash != "" {
		return req, nil, errors.New("replica: base_hash requires positive base_seq")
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

// ErrNeedFullSync tells a v2 delta follower that the source cannot compute a
// page delta from its base_seq/base_hash and it must send full block hashes.
var ErrNeedFullSync = errors.New("replica: follower must send full block hashes")

// ErrSourceBusy means the source is already serving a pass; the caller
// answers 503 and the follower retries at its next interval.
var ErrSourceBusy = errors.New("replica: source is serving another pass")

// ErrCoolingDown means the source hashed its whole database recently and
// rests before hashing it again (see HashRest); the follower retries at its
// next interval.
var ErrCoolingDown = errors.New("replica: source is resting between full hashes")

// HashRest bounds the source's hashing load: after hashing the whole
// database in d, it serves no pass that needs another full hash for
// HashRest*d, and after an expensive incremental pass of d no pass that needs
// to hash anything for HashRest*d. Streaming to the follower costs little but
// keeps the snapshot open, so it adds a rest of its own length. The two budgets are separate: each kind takes at most 1/(1+HashRest)
// of the time (10% at the default 9), both together about 20%. Full hashes are
// rare while WAL tracking holds. The share is larger when a pass takes longer
// than MaxHashRest/HashRest, because the rest is capped. A large, busy
// database is therefore copied less often than the follower's interval.
var HashRest = 9

// MaxHashRest caps one rest, so a single slow pass (disk contention) cannot
// stop the copy for long. A pass longer than MaxHashRest/HashRest (33 s)
// therefore takes more than its share of the time.
const MaxHashRest = 5 * time.Minute

// maxIncrementalRest caps the rest after an incremental pass. Scattered writes
// touch most blocks, so such a pass can cost nearly as much as a full hash; a
// long rest would leave the copy minutes behind and the next pass larger.
const maxIncrementalRest = 2 * time.Minute

// fullHashInterval is how long a source relies on WAL tracking before it hashes
// the whole database again.
const fullHashInterval = time.Hour

// ErrEmptySource means the source database has no pages yet.
var ErrEmptySource = errors.New("replica: source database has no pages yet")

// Source serves one database file to followers. It opens its own read-only
// handle per pass, so it never takes the writer's connection, and serves one
// pass at a time (a second concurrent request gets ErrSourceBusy instead of
// waiting).
type deltaEntry struct {
	seq          uint64
	manifestHash [sha256.Size]byte
	pageCount    int
	dirtyPages   []int
}

type Source struct {
	path string
	id   Identity
	mu   sync.Mutex

	// A read-only connection kept across passes (it holds no lock between
	// them) and the manifest of the last pass: PRAGMA data_version on the
	// same connection changes whenever another connection has committed,
	// so an unchanged database is not hashed again. When WAL-frame tracking
	// succeeds across commits, only dirty blocks are re-hashed.
	db           *sql.DB
	conn         *sql.Conn
	cached       Manifest
	cachedVer    int64
	haveCache    bool
	wal          walTracker
	seq          uint64
	cachedHash   [sha256.Size]byte
	deltas       []deltaEntry
	deltaPages   int
	fullHashes   int // manifests computed (for tests)
	hashEnd      time.Time
	hashTook     time.Duration
	incrHashEnd  time.Time
	incrHashTook time.Duration
	fullAt       time.Time // when everything was last hashed

	statsMu        sync.RWMutex
	statHashTook   time.Duration
	statHashEnd    time.Time
	statHashes     int
	statIncrTook   time.Duration
	statIncrEnd    time.Time
	statIncrPasses int
	statOpenLast   time.Duration
	statOpenMax    time.Duration
	statMismatches int
	inFlight       atomic.Bool
	fenced         atomic.Bool
}

// IsBusy reports whether this source is currently serving a pass.
func (s *Source) IsBusy() bool {
	return s.inFlight.Load()
}

// SetFenced marks the source as fenced for a planned handoff. While fenced,
// serve bypasses HashRest cooldown so the final catch-up pass completes
// immediately even after heavy write churn.
func (s *Source) SetFenced(fenced bool) {
	s.fenced.Store(fenced)
}

// IsFenced reports whether this source is currently fenced for handoff.
func (s *Source) IsFenced() bool {
	return s.fenced.Load()
}

// Identity returns the source's replication identity.
func (s *Source) Identity() Identity {
	return s.id
}

// HashStats returns the most recent full-hash duration, completion time, and
// total number of full hashes computed since this Source was created.
func (s *Source) HashStats() (lastDuration time.Duration, lastEnd time.Time, fullHashes int) {
	s.statsMu.RLock()
	defer s.statsMu.RUnlock()
	return s.statHashTook, s.statHashEnd, s.statHashes
}

// IncrementalStats returns the most recent WAL-tracked incremental hash
// duration, completion time, and total incremental passes since start.
func (s *Source) IncrementalStats() (lastDuration time.Duration, lastEnd time.Time, passes int) {
	s.statsMu.RLock()
	defer s.statsMu.RUnlock()
	return s.statIncrTook, s.statIncrEnd, s.statIncrPasses
}

// TrackingStats describes the WAL tracking and the snapshots of a Source.
type TrackingStats struct {
	// Tracking is whether the next pass can be incremental.
	Tracking bool
	// Losses counts lost tracking since start by reason; every reason is present.
	Losses map[string]uint64
	// Mismatches counts periodic full hashes that disagreed with the tracked
	// manifest: a changed page was missed.
	Mismatches int
	// SnapshotLast and SnapshotLongest are how long passes held their read
	// snapshot, streaming included.
	SnapshotLast, SnapshotLongest time.Duration
}

// TrackingStats returns the current tracking state and counters.
func (s *Source) TrackingStats() TrackingStats {
	st := TrackingStats{Losses: make(map[string]uint64, len(walLosses))}
	s.wal.mu.Lock()
	st.Tracking = s.wal.covers
	for _, why := range walLosses {
		st.Losses[string(why)] = s.wal.losses[why]
	}
	s.wal.mu.Unlock()
	s.statsMu.RLock()
	defer s.statsMu.RUnlock()
	st.Mismatches, st.SnapshotLast, st.SnapshotLongest = s.statMismatches, s.statOpenLast, s.statOpenMax
	return st
}

// SampleWAL reads new WAL frames now. Whoever checkpoints the database outside
// the writer should call it just before each checkpoint, since a completed one
// lets the next commit restart the WAL.
func (s *Source) SampleWAL() { s.wal.sampleOnce() }

// NewSource returns a Source for the SQLite database at path, serving it
// under the given identity (from StartGeneration).
func NewSource(path string, id Identity) *Source {
	return &Source{path: path, id: id, wal: walTracker{path: path + "-wal"}}
}

var readOnlyDSNPathEscaper = strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23")

func readOnlyDSN(path string) string {
	v := url.Values{}
	v.Add("mode", "ro")
	v.Add("_pragma", "query_only(1)")
	v.Add("_pragma", "busy_timeout=5000")
	return "file:" + readOnlyDSNPathEscaper.Replace(path) + "?" + v.Encode()
}

// Serve writes one v1 pass for a follower whose copy has the given block hashes.
// Everything written comes from one read transaction. ErrSourceBusy and
// ErrEmptySource are returned before anything is written.
func (s *Source) Serve(ctx context.Context, w io.Writer, blockPages int, theirs [][sha256.Size]byte) error {
	return s.ServeWithRequest(ctx, w, SyncRequest{Version: ProtocolVersion, BlockPages: blockPages}, theirs)
}

// ServeWithRequest serves either a v1 block-diff pass, a v2 full block-diff
// pass, or a v2 WAL-tracked page-delta pass from a single read snapshot.
func (s *Source) ServeWithRequest(ctx context.Context, w io.Writer, req SyncRequest, theirs [][sha256.Size]byte) error {
	if !s.mu.TryLock() {
		return ErrSourceBusy
	}
	s.inFlight.Store(true)
	defer func() {
		s.inFlight.Store(false)
		s.mu.Unlock()
	}()
	err := s.serve(ctx, w, req, theirs)
	if err != nil && !errors.Is(err, ErrEmptySource) && !errors.Is(err, ErrCoolingDown) && !errors.Is(err, ErrNeedFullSync) {
		s.passFailed(ctx, err)
	}
	return err
}

// passFailed drops the connection after a failed pass, and everything known
// about the database with it, so the next pass hashes it again. A pass that was
// only canceled keeps the cached manifest, its deltas and the tracked pages:
// they change together, after the last step that can fail, so they still match.
func (s *Source) passFailed(ctx context.Context, err error) {
	if ctx.Err() != nil && !errors.Is(err, errBadSnapshot) && s.haveCache && s.wal.tracking() {
		// database/sql drops a connection whose transaction was canceled, and
		// data_version belongs to that connection; -1 matches none, so the next
		// pass goes by the tracked pages.
		_, _ = s.conn.Close(), s.db.Close()
		s.db, s.conn = nil, nil
		if s.openConn(context.WithoutCancel(ctx)) == nil {
			s.haveCache, s.cachedVer = true, -1
			return
		}
	}
	s.wal.closeLost(lossPassFailed)
	s.closeConn()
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
	s.wal.close()
	s.deltas = nil
	s.deltaPages = 0
}

func (s *Source) resetDeltas(m Manifest) {
	s.seq++
	s.cachedHash = manifestDigest(m)
	s.deltas = []deltaEntry{{
		seq:          s.seq,
		manifestHash: s.cachedHash,
		pageCount:    m.PageCount,
	}}
	s.deltaPages = 0
}

func (s *Source) appendDelta(m Manifest, dirtyPages []int) {
	s.seq++
	s.cachedHash = manifestDigest(m)
	cp := append([]int(nil), dirtyPages...)
	s.deltas = append(s.deltas, deltaEntry{
		seq:          s.seq,
		manifestHash: s.cachedHash,
		pageCount:    m.PageCount,
		dirtyPages:   cp,
	})
	s.deltaPages += len(cp)
	// Always retain at least the latest entry so an up-to-date follower can
	// verify (seq, manifestHash).
	for len(s.deltas) > 1 && (len(s.deltas) > maxDeltaHistory || s.deltaPages > maxDeltaPages) {
		s.deltaPages -= len(s.deltas[1].dirtyPages)
		s.deltas = s.deltas[1:]
	}
	if len(s.deltas) > 0 {
		s.deltas[0].dirtyPages = nil
	}
}

func (s *Source) deltaSince(baseSeq uint64, baseHash [sha256.Size]byte, blockPages int) ([]int, bool) {
	if !s.haveCache || s.cached.BlockPages != blockPages || len(s.deltas) == 0 {
		return nil, false
	}
	baseIdx := -1
	for i := range s.deltas {
		if s.deltas[i].seq == baseSeq {
			if s.deltas[i].manifestHash != baseHash {
				return nil, false
			}
			baseIdx = i
			break
		}
	}
	if baseIdx < 0 {
		return nil, false
	}
	if baseIdx == len(s.deltas)-1 {
		return nil, true
	}
	prevCount := s.deltas[baseIdx].pageCount
	set := make(map[int]struct{})
	for i := baseIdx + 1; i < len(s.deltas); i++ {
		if s.deltas[i].pageCount < prevCount {
			return nil, false // DB shrank since baseSeq
		}
		prevCount = s.deltas[i].pageCount
		for _, p := range s.deltas[i].dirtyPages {
			if p >= 1 && p <= s.cached.PageCount {
				set[p] = struct{}{}
			}
		}
	}
	out := make([]int, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Ints(out)
	return out, true
}

func (s *Source) tryIncremental(ctx context.Context, tx *sql.Tx, size, count, blockPages int) (Manifest, []int, int, bool, error) {
	if !s.haveCache || blockPages != s.cached.BlockPages || size != s.cached.PageSize || count < s.cached.PageCount {
		return Manifest{}, nil, 0, false, nil
	}
	// Read while tx holds SQLite's read-mark so every commit visible to tx is
	// guaranteed to lie at or before the scanned tail.
	walDirty, walOK := s.wal.changed()
	if !walOK {
		return Manifest{}, nil, 0, false, nil
	}
	dirtyPageSet := make(map[int]struct{}, len(walDirty))
	dirtyBlockSet := make(map[int]struct{})
	for _, pg := range walDirty {
		if pg >= 1 && pg <= count {
			dirtyPageSet[pg] = struct{}{}
			dirtyBlockSet[(pg-1)/blockPages] = struct{}{}
		}
	}
	if count > s.cached.PageCount {
		if count-s.cached.PageCount > maxWALScanFrames {
			return Manifest{}, nil, 0, false, nil
		}
		// Page 1 carries dbSize (bytes 28..31); mark it dirty defensively on growth.
		dirtyPageSet[1] = struct{}{}
		dirtyBlockSet[0] = struct{}{}
		// Re-hash the old last block (its trailing page count may have grown)
		// and mark every newly added page dirty.
		if s.cached.PageCount > 0 {
			dirtyBlockSet[(s.cached.PageCount-1)/blockPages] = struct{}{}
		}
		for pg := s.cached.PageCount + 1; pg <= count; pg++ {
			dirtyPageSet[pg] = struct{}{}
			dirtyBlockSet[(pg-1)/blockPages] = struct{}{}
		}
	}
	if len(s.cached.Hashes) == 0 {
		return Manifest{}, nil, 0, false, nil
	}
	dirtyBlocks := make([]int, 0, len(dirtyBlockSet))
	for bi := range dirtyBlockSet {
		dirtyBlocks = append(dirtyBlocks, bi)
	}
	sort.Ints(dirtyBlocks)

	nextHashes := make([][sha256.Size]byte, blocks(count, blockPages))
	copy(nextHashes, s.cached.Hashes)
	for _, bi := range dirtyBlocks {
		h, err := hashBlock(ctx, tx, bi, blockPages, size, count)
		if err != nil {
			return Manifest{}, nil, 0, false, err
		}
		nextHashes[bi] = h
	}
	oldLastBlock := -1
	if count > s.cached.PageCount && s.cached.PageCount > 0 {
		oldLastBlock = (s.cached.PageCount - 1) / blockPages
	}
	dirtyPages := make([]int, 0, len(dirtyPageSet))
	for pg := range dirtyPageSet {
		bi := (pg - 1) / blockPages
		// Skip pages from unchanged blocks so the 1-commit anchor lag does not
		// emit redundant wire pages for commits already reflected in s.cached.
		if pg <= s.cached.PageCount && bi < len(s.cached.Hashes) && bi != oldLastBlock && nextHashes[bi] == s.cached.Hashes[bi] {
			continue
		}
		dirtyPages = append(dirtyPages, pg)
	}
	sort.Ints(dirtyPages)
	return Manifest{
		PageSize:   size,
		PageCount:  count,
		BlockPages: blockPages,
		Hashes:     nextHashes,
	}, dirtyPages, len(dirtyBlocks), true, nil
}

func (s *Source) openConn(ctx context.Context) error {
	if s.conn != nil {
		return nil
	}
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
	return nil
}

func restFor(took time.Duration) time.Duration {
	return min(time.Duration(HashRest)*took, MaxHashRest)
}

func incrementalRestFor(took time.Duration) time.Duration {
	return min(restFor(took), maxIncrementalRest)
}

// snapshotClosed sets the rests after a pass that held its snapshot for open.
// Hashing rests HashRest times its length. The remaining time, mostly streaming
// to the follower, rests its own length: an open snapshot keeps the WAL from
// restarting, and this leaves the WAL as long to restart as it was held up.
// After a full hash only the time beyond the hash rests incremental passes, so
// the follower's immediate second request is served.
func (s *Source) snapshotClosed(open, walTook, hashed time.Duration, full, wide, served bool) {
	now := time.Now()
	stream := (open - hashed) / time.Duration(max(HashRest, 1)) // restFor multiplies it again
	spent, rest := walTook+open, walTook+hashed+stream
	if full {
		// A canceled hash does not shorten the rest an earlier one earned.
		if took := hashed + stream; !now.Add(restFor(took)).Before(s.hashEnd.Add(restFor(s.hashTook))) {
			s.hashEnd, s.hashTook = now, took
		}
		spent, rest = walTook+open-hashed, walTook+stream
	}
	if (spent >= 250*time.Millisecond || wide) && now.Add(incrementalRestFor(rest)).After(s.incrHashEnd.Add(incrementalRestFor(s.incrHashTook))) {
		s.incrHashEnd, s.incrHashTook = now, rest
	}
	if served {
		s.statsMu.Lock()
		s.statOpenLast, s.statOpenMax = open, max(s.statOpenMax, open)
		s.statsMu.Unlock()
	}
}

// hashAll hashes the whole snapshot tx reads and caches the result. If the
// tracked pages give a manifest of the same snapshot, the two are compared: a
// difference means that tracking missed a page, and is counted and logged.
func (s *Source) hashAll(ctx context.Context, tx *sql.Tx, size, count, blockPages int, ver int64) (Manifest, error) {
	tracked, dirtyPages, _, usedIncr, err := s.tryIncremental(ctx, tx, size, count, blockPages)
	if err != nil {
		return Manifest{}, err
	}
	began := time.Now()
	full, err := readManifest(ctx, tx, blockPages)
	if err != nil {
		return Manifest{}, err
	}
	now := time.Now()
	differ := 0
	if usedIncr {
		for i := range full.Hashes {
			if tracked.Hashes[i] != full.Hashes[i] {
				differ++
			}
		}
	}
	s.fullAt = now
	s.incrHashEnd, s.incrHashTook = time.Time{}, 0
	s.fullHashes++
	s.statsMu.Lock()
	s.statHashEnd, s.statHashTook, s.statHashes = now, now.Sub(began), s.fullHashes
	if differ > 0 {
		s.statMismatches++
	}
	s.statsMu.Unlock()
	if differ > 0 {
		slog.Error("replica: a full hash disagrees with the tracked pages; a change was missed and is repaired now", "db", filepath.Base(s.path), "blocks", differ)
	}
	s.cached, s.cachedVer, s.haveCache = full, ver, true
	s.wal.commit(size)
	if usedIncr && differ == 0 {
		s.appendDelta(full, dirtyPages) // followers of the tracked manifest go on with deltas
	} else {
		s.resetDeltas(full)
	}
	return full, nil
}

// FullHash hashes the whole database, unless that was done within maxAge and
// every change since is tracked, and repairs the cached manifest if tracking missed a page. The primary calls it
// before it fences for a handoff, because the fenced final pass leaves the
// periodic full hash out. It waits for a running pass, and does not rest.
func (s *Source) FullHash(ctx context.Context, maxAge time.Duration) error {
	for !s.mu.TryLock() {
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", ErrSourceBusy, ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
	s.inFlight.Store(true)
	defer func() {
		s.inFlight.Store(false)
		s.mu.Unlock()
	}()
	if s.haveCache && s.wal.tracking() && time.Since(s.fullAt) < maxAge {
		return nil
	}
	err := s.fullHash(ctx)
	if err != nil {
		s.passFailed(ctx, err)
	}
	return err
}

func (s *Source) fullHash(ctx context.Context) error {
	if err := s.openConn(ctx); err != nil {
		return err
	}
	blockPages, wantPageSize := DefaultBlockPages, 0
	if s.haveCache {
		blockPages, wantPageSize = s.cached.BlockPages, s.cached.PageSize
	}
	s.wal.mark(wantPageSize) // strictly before BeginTx, see serve
	defer s.wal.abort()
	opened := time.Now()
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
	_, err = s.hashAll(ctx, tx, size, count, blockPages, ver)
	_ = tx.Rollback()
	open := time.Since(opened)
	s.snapshotClosed(open, 0, open, true, false, true)
	return err
}

func (s *Source) serve(ctx context.Context, w io.Writer, req SyncRequest, theirs [][sha256.Size]byte) error {
	blockPages := req.BlockPages
	isDelta := req.isDelta()
	var baseHash [sha256.Size]byte
	if isDelta {
		var ok bool
		baseHash, ok = parseBaseHash(req.BaseHash)
		if !ok {
			return ErrNeedFullSync
		}
		// Reject cold-cache or unserviceable delta requests immediately before
		// reading WAL or hashing so a stale follower does not trigger cooldown
		// or replace s.cached for another blockPages.
		if !s.haveCache {
			return ErrNeedFullSync
		}
		if _, ok := s.deltaSince(req.BaseSeq, baseHash, blockPages); !ok {
			return ErrNeedFullSync
		}
	}
	if err := s.openConn(ctx); err != nil {
		return err
	}
	wantPageSize := 0
	if s.haveCache {
		wantPageSize = s.cached.PageSize
	}
	fenced := s.fenced.Load()
	fullResting := !fenced && s.hashTook > 0 && time.Since(s.hashEnd) < restFor(s.hashTook)
	incrResting := !fenced && s.incrHashTook > 0 && time.Since(s.incrHashEnd) < incrementalRestFor(s.incrHashTook)
	// The WAL is the only record of what changed, so everything is hashed
	// again once in a while in case it ever misses a page. This does not
	// depend on new commits. A fenced source leaves it out to keep the handoff
	// short; FullHash ran before the fence.
	aged := !fenced && !fullResting && !incrResting && s.haveCache && time.Since(s.fullAt) >= fullHashInterval
	// Mark the WAL strictly BEFORE BeginTx (lagging one commit so any
	// in-flight fdatasync before walIndexWriteHdr is never skipped).
	// Skip it while resting on incremental passes, or while resting on full
	// hashes without tracking to follow incrementally.
	var walTook time.Duration
	if !incrResting && (!fullResting || (s.haveCache && s.wal.tracking())) {
		walStart := time.Now()
		s.wal.mark(wantPageSize)
		walTook = time.Since(walStart)
	}
	defer s.wal.abort()

	var hashed time.Duration // spent hashing
	var full bool            // everything was hashed
	var wide bool            // an incremental pass over many blocks
	opened := time.Now()
	tx, err := s.conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("replica: begin snapshot: %w", err)
	}
	defer func() {
		_ = tx.Rollback()
		s.snapshotClosed(time.Since(opened), walTook, hashed, full, wide, !errors.Is(err, ErrCoolingDown))
	}()
	size, count, err := pageGeometry(ctx, tx) // starts the snapshot
	if err != nil {
		return err
	}
	var ver int64
	if err := tx.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&ver); err != nil {
		return fmt.Errorf("replica: read data_version: %w", err)
	}
	var ours Manifest
	if !aged && s.haveCache && ver == s.cachedVer && s.cached.BlockPages == blockPages && s.cached.PageSize == size && s.cached.PageCount == count {
		ours = s.cached
	} else {
		if incrResting || (fullResting && (!s.haveCache || !s.wal.tracking())) {
			err = ErrCoolingDown
			return err
		}
		began := time.Now()
		var dirtyPages []int
		var dirtyBlocks int
		var usedIncr bool
		if !aged {
			ours, dirtyPages, dirtyBlocks, usedIncr, err = s.tryIncremental(ctx, tx, size, count, blockPages)
			hashed = time.Since(began)
			if err != nil {
				return err
			}
		}
		switch {
		case usedIncr:
			s.statsMu.Lock()
			s.statIncrEnd, s.statIncrTook = time.Now(), time.Since(began)
			s.statIncrPasses++
			s.statsMu.Unlock()
			wide = dirtyBlocks > len(ours.Hashes)/10
			s.cached, s.cachedVer, s.haveCache = ours, ver, true
			s.wal.commit(size)
			s.appendDelta(ours, dirtyPages)
		case fullResting:
			// Drop tracking that cannot help so later polls during
			// fullResting return ErrCoolingDown without reading the WAL.
			s.wal.closeLost(lossGeometry)
			err = ErrCoolingDown
			return err
		default:
			began = time.Now()
			ours, err = s.hashAll(ctx, tx, size, count, blockPages, ver)
			hashed, full = time.Since(began), true // a failed one costs the same
			if err != nil {
				return err
			}
		}
	}
	if ours.PageCount == 0 {
		return ErrEmptySource
	}
	bw := bufio.NewWriterSize(w, 256<<10)
	if req.Version == ProtocolVersion {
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

	// Protocol v2 fast-delta (mode 1).
	if isDelta {
		dirtyPages, ok := s.deltaSince(req.BaseSeq, baseHash, blockPages)
		if !ok {
			return ErrNeedFullSync
		}
		touchedSet := make(map[int]struct{})
		for _, pg := range dirtyPages {
			touchedSet[(pg-1)/ours.BlockPages] = struct{}{}
		}
		touchedBlocks := make([]int, 0, len(touchedSet))
		for bi := range touchedSet {
			touchedBlocks = append(touchedBlocks, bi)
		}
		sort.Ints(touchedBlocks)

		hdr := make([]byte, 0, wireV2HeaderBytes)
		hdr = append(hdr, wireMagic[:]...)
		hdr = binary.BigEndian.AppendUint16(hdr, ProtocolVersionDelta)
		hdr = append(hdr, s.id.ID[:]...)
		hdr = binary.BigEndian.AppendUint64(hdr, s.id.Generation)
		hdr = binary.BigEndian.AppendUint32(hdr, s.id.Epoch)
		hdr = binary.BigEndian.AppendUint32(hdr, uint32(ours.PageSize))
		hdr = binary.BigEndian.AppendUint32(hdr, uint32(ours.PageCount))
		hdr = binary.BigEndian.AppendUint32(hdr, uint32(ours.BlockPages))
		hdr = append(hdr, wireModePageDelta)
		hdr = binary.BigEndian.AppendUint64(hdr, s.seq)
		hdr = append(hdr, s.cachedHash[:]...)
		if _, err := bw.Write(hdr); err != nil {
			return err
		}
		var num [4]byte
		binary.BigEndian.PutUint32(num[:], uint32(len(touchedBlocks)))
		if _, err := bw.Write(num[:]); err != nil {
			return err
		}
		for _, bi := range touchedBlocks {
			binary.BigEndian.PutUint32(num[:], uint32(bi))
			if _, err := bw.Write(num[:]); err != nil {
				return err
			}
			if _, err := bw.Write(ours.Hashes[bi][:]); err != nil {
				return err
			}
		}
		binary.BigEndian.PutUint32(num[:], uint32(len(dirtyPages)))
		if _, err := bw.Write(num[:]); err != nil {
			return err
		}
		if len(dirtyPages) > 0 {
			if err := writePageList(ctx, tx, bw, dirtyPages, ours.PageSize); err != nil {
				return err
			}
		}
		var end [4]byte
		if _, err := bw.Write(end[:]); err != nil {
			return err
		}
		return bw.Flush()
	}

	// Protocol v2 full block-diff (mode 0).
	hdr := make([]byte, 0, wireV2HeaderBytes)
	hdr = append(hdr, wireMagic[:]...)
	hdr = binary.BigEndian.AppendUint16(hdr, ProtocolVersionDelta)
	hdr = append(hdr, s.id.ID[:]...)
	hdr = binary.BigEndian.AppendUint64(hdr, s.id.Generation)
	hdr = binary.BigEndian.AppendUint32(hdr, s.id.Epoch)
	hdr = binary.BigEndian.AppendUint32(hdr, uint32(ours.PageSize))
	hdr = binary.BigEndian.AppendUint32(hdr, uint32(ours.PageCount))
	hdr = binary.BigEndian.AppendUint32(hdr, uint32(ours.BlockPages))
	hdr = append(hdr, wireModeBlockDiff)
	hdr = binary.BigEndian.AppendUint64(hdr, s.seq)
	hdr = append(hdr, s.cachedHash[:]...)
	if _, err := bw.Write(hdr); err != nil {
		return err
	}
	var num [4]byte
	binary.BigEndian.PutUint32(num[:], uint32(len(ours.Hashes)))
	if _, err := bw.Write(num[:]); err != nil {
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

// writePageList streams individual sorted unique page numbers in contiguous
// runs from sqlite_dbpage.
func writePageList(ctx context.Context, tx *sql.Tx, w io.Writer, pages []int, pageSize int) error {
	for i := 0; i < len(pages); {
		first := pages[i]
		last := first
		j := i + 1
		for j < len(pages) && pages[j] == last+1 {
			last = pages[j]
			j++
		}
		if err := writeFrames(ctx, tx, w, first, last, pageSize); err != nil {
			return err
		}
		i = j
	}
	return nil
}

func writeFrames(ctx context.Context, tx *sql.Tx, w io.Writer, first, last, pageSize int) error {
	rows, err := queryPages(ctx, tx, first, last)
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
