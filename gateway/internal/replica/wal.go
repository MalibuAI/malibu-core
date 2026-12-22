package replica

import (
	"bufio"
	"encoding/binary"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	walMagicLE         uint32 = 0x377f0682
	walMagicBE         uint32 = 0x377f0683
	walFormatVersion   uint32 = 3007000
	walHeaderSize             = 32
	walFrameHeaderSize        = 24
	maxWALScanFrames          = 65536
	maxWALScanBytes    int64  = 64 << 20 // 64 MiB per-scan I/O cap
)

// walAnchor captures the verified position of the last committed frame in a
// SQLite WAL file. Every field is immutable once read; scanWALDelta checks
// both header salts/checkpoint sequence and the anchor frame itself before
// trusting any newer frame.
type walAnchor struct {
	valid         bool
	bigEndian     bool
	pageSize      int
	checkpointSeq uint32
	salt1         uint32
	salt2         uint32
	frameCount    int
	cksum0        uint32
	cksum1        uint32
	rawHeader     [walHeaderSize]byte
}

// walChecksum matches SQLite's cumulative WAL checksum (wal.c walChecksumBytes).
func walChecksum(bigEndian bool, data []byte, s0, s1 uint32) (uint32, uint32) {
	if bigEndian {
		for i := 0; i+8 <= len(data); i += 8 {
			s0 += binary.BigEndian.Uint32(data[i:i+4]) + s1
			s1 += binary.BigEndian.Uint32(data[i+4:i+8]) + s0
		}
		return s0, s1
	}
	for i := 0; i+8 <= len(data); i += 8 {
		s0 += binary.LittleEndian.Uint32(data[i:i+4]) + s1
		s1 += binary.LittleEndian.Uint32(data[i+4:i+8]) + s0
	}
	return s0, s1
}

type walHeader struct {
	bigEndian     bool
	pageSize      int
	checkpointSeq uint32
	salt1         uint32
	salt2         uint32
	cksum0        uint32
	cksum1        uint32
	raw           [walHeaderSize]byte
}

func parseWALHeader(raw [walHeaderSize]byte) (walHeader, bool) {
	var h walHeader
	magic := binary.BigEndian.Uint32(raw[0:4])
	switch magic {
	case walMagicLE:
		h.bigEndian = false
	case walMagicBE:
		h.bigEndian = true
	default:
		return h, false
	}
	if binary.BigEndian.Uint32(raw[4:8]) != walFormatVersion {
		return h, false
	}
	ps := int(binary.BigEndian.Uint32(raw[8:12]))
	if ps < 512 || ps > MaxPageSize || ps&(ps-1) != 0 {
		return h, false
	}
	h.pageSize = ps
	h.checkpointSeq = binary.BigEndian.Uint32(raw[12:16])
	h.salt1 = binary.BigEndian.Uint32(raw[16:20])
	h.salt2 = binary.BigEndian.Uint32(raw[20:24])
	want0 := binary.BigEndian.Uint32(raw[24:28])
	want1 := binary.BigEndian.Uint32(raw[28:32])
	got0, got1 := walChecksum(h.bigEndian, raw[0:24], 0, 0)
	if got0 != want0 || got1 != want1 {
		return h, false
	}
	h.cksum0 = want0
	h.cksum1 = want1
	h.raw = raw
	return h, true
}

func openWALRegular(walPath string) (*os.File, int64, bool) {
	f, err := os.OpenFile(walPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, 0, false
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, 0, false
	}
	return f, fi.Size(), true
}

func readWALHeaderAt0(f *os.File) ([walHeaderSize]byte, bool) {
	var raw [walHeaderSize]byte
	n, err := f.ReadAt(raw[:], 0)
	if err != nil || n != walHeaderSize {
		return raw, false
	}
	return raw, true
}

// readWALAnchor scans walPath from frame 0 and returns the anchor at the last
// verified committed frame. If the WAL is absent, empty, malformed, exceeds
// maxWALScanFrames/maxWALScanBytes, or changes while reading, it returns valid=false.
// wantPageSize, when > 0, requires the WAL header's page size to match.
func readWALAnchor(walPath string, wantPageSize int) walAnchor {
	return readWALAnchorFrom(walPath, walAnchor{}, wantPageSize)
}

// readWALAnchorFrom advances an existing anchor incrementally when the WAL
// header and anchor frame still match; otherwise it scans from frame 0.
func readWALAnchorFrom(walPath string, prev walAnchor, wantPageSize int) walAnchor {
	return readWALAnchorFromOpts(walPath, prev, wantPageSize, false)
}

// readSafeWALAnchorFrom returns an anchor that lags the latest committed frame
// in walPath by one transaction. In SQLite WAL mode (wal.c: sqlite3WalFrames),
// the writer executes sqlite3OsWrite -> sqlite3OsSync (fdatasync) ->
// walIndexWriteHdr (publishing mxFrame in -shm) while holding WAL_WRITE_LOCK.
// Because at most one transaction (the latest commit in -wal) can be inside
// fdatasync before walIndexWriteHdr completes, lagging by one commit guarantees
// every frame up to the returned anchor is already visible to a subsequent
// BeginTx snapshot without opening -shm directly.
//
// The file size is taken before the header here, unlike in followWALOnce. That
// is safe for an anchor: a size that is too small only gives an earlier one,
// and everything after it is read again.
func readSafeWALAnchorFrom(walPath string, prev walAnchor, wantPageSize int) walAnchor {
	return readWALAnchorFromOpts(walPath, prev, wantPageSize, true)
}

func readWALAnchorFromOpts(walPath string, prev walAnchor, wantPageSize int, lagOneCommit bool) walAnchor {
	f, fileSize, ok := openWALRegular(walPath)
	if !ok {
		return walAnchor{}
	}
	defer f.Close()
	if fileSize < walHeaderSize {
		return walAnchor{}
	}
	raw, ok := readWALHeaderAt0(f)
	if !ok {
		return walAnchor{}
	}
	h, ok := parseWALHeader(raw)
	if !ok {
		return walAnchor{}
	}
	if wantPageSize > 0 && h.pageSize != wantPageSize {
		return walAnchor{}
	}
	frameSize := int64(walFrameHeaderSize + h.pageSize)
	totalFrames64 := (fileSize - walHeaderSize) / frameSize
	if totalFrames64 < 0 || totalFrames64 > maxWALScanFrames {
		return walAnchor{}
	}
	totalFrames := int(totalFrames64)

	startIdx := 0
	s0, s1 := h.cksum0, h.cksum1
	lastCommitCount := 0
	lastCommit0, lastCommit1 := h.cksum0, h.cksum1
	prevCommitCount := 0
	prevCommit0, prevCommit1 := h.cksum0, h.cksum1
	var fhdr [walFrameHeaderSize]byte

	if prev.valid && prev.rawHeader == raw && prev.bigEndian == h.bigEndian &&
		prev.pageSize == h.pageSize && prev.checkpointSeq == h.checkpointSeq &&
		prev.salt1 == h.salt1 && prev.salt2 == h.salt2 && totalFrames >= prev.frameCount {
		anchorOK := prev.frameCount == 0
		if !anchorOK {
			off := int64(walHeaderSize) + int64(prev.frameCount-1)*frameSize
			n, err := f.ReadAt(fhdr[:], off)
			anchorOK = err == nil && n == walFrameHeaderSize &&
				binary.BigEndian.Uint32(fhdr[8:12]) == prev.salt1 &&
				binary.BigEndian.Uint32(fhdr[12:16]) == prev.salt2 &&
				binary.BigEndian.Uint32(fhdr[16:20]) == prev.cksum0 &&
				binary.BigEndian.Uint32(fhdr[20:24]) == prev.cksum1
		}
		if anchorOK {
			startIdx = prev.frameCount
			s0, s1 = prev.cksum0, prev.cksum1
			lastCommitCount = prev.frameCount
			lastCommit0, lastCommit1 = prev.cksum0, prev.cksum1
			prevCommitCount = prev.frameCount
			prevCommit0, prevCommit1 = prev.cksum0, prev.cksum1
		}
	}
	if int64(totalFrames-startIdx)*frameSize > maxWALScanBytes {
		return walAnchor{}
	}
	startOff := int64(walHeaderSize) + int64(startIdx)*frameSize
	if _, err := f.Seek(startOff, io.SeekStart); err != nil {
		return walAnchor{}
	}

	data := make([]byte, h.pageSize)
	for idx := startIdx; idx < totalFrames; idx++ {
		if _, err := io.ReadFull(f, fhdr[:]); err != nil {
			break
		}
		if _, err := io.ReadFull(f, data); err != nil {
			break
		}
		salt1 := binary.BigEndian.Uint32(fhdr[8:12])
		salt2 := binary.BigEndian.Uint32(fhdr[12:16])
		if salt1 != h.salt1 || salt2 != h.salt2 {
			break
		}
		want0 := binary.BigEndian.Uint32(fhdr[16:20])
		want1 := binary.BigEndian.Uint32(fhdr[20:24])
		s0, s1 = walChecksum(h.bigEndian, fhdr[0:8], s0, s1)
		s0, s1 = walChecksum(h.bigEndian, data, s0, s1)
		if s0 != want0 || s1 != want1 {
			break
		}
		pgno := binary.BigEndian.Uint32(fhdr[0:4])
		if pgno == 0 || pgno > MaxPageCount {
			break
		}
		if dbSize := binary.BigEndian.Uint32(fhdr[4:8]); dbSize > 0 {
			prevCommitCount, prevCommit0, prevCommit1 = lastCommitCount, lastCommit0, lastCommit1
			lastCommitCount = idx + 1
			lastCommit0, lastCommit1 = s0, s1
		}
	}

	rawAfter, ok := readWALHeaderAt0(f)
	if !ok || rawAfter != raw {
		return walAnchor{}
	}
	outCount, out0, out1 := lastCommitCount, lastCommit0, lastCommit1
	if lagOneCommit {
		outCount, out0, out1 = prevCommitCount, prevCommit0, prevCommit1
	}
	return walAnchor{
		valid:         true,
		bigEndian:     h.bigEndian,
		pageSize:      h.pageSize,
		checkpointSeq: h.checkpointSeq,
		salt1:         h.salt1,
		salt2:         h.salt2,
		frameCount:    outCount,
		cksum0:        out0,
		cksum1:        out1,
		rawHeader:     raw,
	}
}

// walLoss says why the pages changed since an anchor cannot be proven. The
// values are fixed: they label a metric. Empty means proven.
type walLoss string

const (
	lossRestart     walLoss = "restart"     // the WAL restarted more than once, or while it was read
	lossOverwritten walLoss = "overwritten" // the anchor's own frame is gone
	lossCut         walLoss = "cut"         // the file ends before the anchor or inside the old generation
	lossTooLarge    walLoss = "too_large"   // more to read or to remember than the limits allow
	lossReadError   walLoss = "read_error"  // the file is missing or not readable as this database's WAL
	lossGeometry    walLoss = "geometry"    // the database shrank, grew too much, or the block size changed
	lossPassFailed  walLoss = "pass_failed" // a pass failed and the source starts over
)

var walLosses = []walLoss{lossRestart, lossOverwritten, lossCut, lossTooLarge, lossReadError, lossGeometry, lossPassFailed}

// followWAL returns the unique page numbers committed to walPath after anchor
// `from`, the anchor at the last verified commit, and a safe anchor one commit
// earlier (see readSafeWALAnchorFrom). It follows one WAL restart after `from`;
// see followWALOnce for why that cannot miss a page. Anything it cannot prove
// complete returns a loss, so the caller falls back to a full manifest hash.
func followWAL(walPath string, from walAnchor) (dirty []int, last, safe walAnchor, loss walLoss) {
	loss = lossReadError
	// A restart while scanning shows as a changed header or a short read: scan
	// again, now across it.
	for attempt := 0; from.valid && attempt < 3; attempt++ {
		dirty, last, safe, loss = followWALOnce(walPath, from)
		if loss == "" {
			return dirty, last, safe, ""
		}
		if loss == lossTooLarge {
			break
		}
	}
	return nil, walAnchor{}, walAnchor{}, loss
}

// walOpenedHook, set by tests only, runs after the WAL file is opened and
// before its header is read.
var walOpenedHook atomic.Pointer[func(walPath string)]

// followWALOnce is one attempt of followWAL.
//
// A restart (wal.c: walRestartHdr) adds one to salt1, picks a new salt2 and
// writes the next generation over the file from its first frame on, in order.
// So while the header is exactly one restart past `from`, and the anchor's own
// frame is still in place after the scan, nothing at or beyond that frame was
// overwritten: the rest of the old generation is still in the file and is read
// first. The restart happened after its last commit, so that rest is complete.
// Two restarts, an overwritten anchor frame, or a file cut short
// (journal_size_limit, TRUNCATE) inside that rest are refused.
func followWALOnce(walPath string, from walAnchor) (dirty []int, last, safe walAnchor, loss walLoss) {
	fail := func(l walLoss) ([]int, walAnchor, walAnchor, walLoss) { return nil, walAnchor{}, walAnchor{}, l }
	f, _, ok := openWALRegular(walPath)
	if !ok {
		return fail(lossReadError)
	}
	defer f.Close()
	if hook := walOpenedHook.Load(); hook != nil {
		(*hook)(walPath)
	}
	raw, headerOK := readWALHeaderAt0(f)
	// The size must be taken after the header. Every frame of a generation is
	// in the file before the next generation's header is, so this size covers
	// all of the old one; an earlier size could end before its last commits and
	// look like its end.
	fi, err := f.Stat()
	if err != nil {
		return fail(lossReadError)
	}
	fileSize := fi.Size()
	if fileSize < walHeaderSize {
		return fail(lossCut)
	}
	h, ok := parseWALHeader(raw)
	if !headerOK || !ok || h.bigEndian != from.bigEndian || h.pageSize != from.pageSize {
		return fail(lossReadError)
	}
	restarted := raw != from.rawHeader
	if restarted && h.salt1 != from.salt1+1 {
		return fail(lossRestart)
	}
	if restarted && from.frameCount == 0 {
		return fail(lossOverwritten) // no frame of the old generation to vouch for the rest
	}
	dirtySet := make(map[int]struct{})
	if last, safe, loss = scanWALFrames(f, fileSize, from, restarted, dirtySet); loss != "" {
		return fail(loss)
	}
	if !walAnchorInPlace(f, from) {
		return fail(lossOverwritten)
	}
	if restarted {
		// The old generation's last commit was visible to readers before the
		// restart, so the new generation's start is a safe anchor.
		start := walAnchor{
			valid: true, bigEndian: h.bigEndian, pageSize: h.pageSize, checkpointSeq: h.checkpointSeq,
			salt1: h.salt1, salt2: h.salt2, cksum0: h.cksum0, cksum1: h.cksum1, rawHeader: raw,
		}
		if last, safe, loss = scanWALFrames(f, fileSize, start, false, dirtySet); loss != "" {
			return fail(loss)
		}
	}
	if rawAfter, ok := readWALHeaderAt0(f); !ok || rawAfter != raw {
		return fail(lossRestart)
	}
	dirty = make([]int, 0, len(dirtySet))
	for p := range dirtySet {
		dirty = append(dirty, p)
	}
	sort.Ints(dirty)
	return dirty, last, safe, ""
}

// walAnchorInPlace reports whether the anchor's own frame is still in the file.
func walAnchorInPlace(f *os.File, a walAnchor) bool {
	if a.frameCount == 0 {
		return true
	}
	var fhdr [walFrameHeaderSize]byte
	off := int64(walHeaderSize) + int64(a.frameCount-1)*int64(walFrameHeaderSize+a.pageSize)
	n, err := f.ReadAt(fhdr[:], off)
	return err == nil && n == walFrameHeaderSize &&
		binary.BigEndian.Uint32(fhdr[8:12]) == a.salt1 &&
		binary.BigEndian.Uint32(fhdr[12:16]) == a.salt2 &&
		binary.BigEndian.Uint32(fhdr[16:20]) == a.cksum0 &&
		binary.BigEndian.Uint32(fhdr[20:24]) == a.cksum1
}

// scanWALFrames adds to dirty the pages of every commit of from's generation
// after `from`, and returns the anchors of the last commit and the one before
// it. It stops at the end of the file or at a frame that is not the
// generation's next one. A partial last frame is one being written (not
// committed yet), but in an ended generation it means the file was cut. A
// failed read or more than maxWALScanBytes is refused too.
func scanWALFrames(f *os.File, fileSize int64, from walAnchor, ended bool, dirty map[int]struct{}) (last, safe walAnchor, loss walLoss) {
	frameSize := int64(walFrameHeaderSize + from.pageSize)
	off := int64(walHeaderSize) + int64(from.frameCount)*frameSize
	last, safe = from, from
	if fileSize < off {
		return last, safe, lossCut
	}
	limit := off + maxWALScanBytes
	r := bufio.NewReaderSize(io.NewSectionReader(f, off, fileSize-off), 256<<10)
	buf := make([]byte, frameSize)
	s0, s1 := from.cksum0, from.cksum1
	var pending []int
	for n := from.frameCount + 1; ; n++ {
		if off+frameSize > fileSize {
			if ended && off != fileSize {
				return last, safe, lossCut
			}
			return last, safe, ""
		}
		if off+frameSize > limit {
			return last, safe, lossTooLarge
		}
		if _, err := io.ReadFull(r, buf); err != nil {
			return last, safe, lossReadError
		}
		off += frameSize
		fhdr, data := buf[:walFrameHeaderSize], buf[walFrameHeaderSize:]
		if binary.BigEndian.Uint32(fhdr[8:12]) != from.salt1 || binary.BigEndian.Uint32(fhdr[12:16]) != from.salt2 {
			return last, safe, ""
		}
		s0, s1 = walChecksum(from.bigEndian, fhdr[0:8], s0, s1)
		s0, s1 = walChecksum(from.bigEndian, data, s0, s1)
		if s0 != binary.BigEndian.Uint32(fhdr[16:20]) || s1 != binary.BigEndian.Uint32(fhdr[20:24]) {
			return last, safe, ""
		}
		pgno := binary.BigEndian.Uint32(fhdr[0:4])
		if pgno == 0 || pgno > MaxPageCount {
			return last, safe, lossReadError
		}
		pending = append(pending, int(pgno))
		if binary.BigEndian.Uint32(fhdr[4:8]) > 0 { // a commit
			for _, p := range pending {
				dirty[p] = struct{}{}
			}
			pending = pending[:0]
			safe = last
			last.frameCount, last.cksum0, last.cksum1 = n, s0, s1
		}
	}
}

// walSampleInterval is how often a source reads new WAL frames between passes.
// Tracking survives one WAL restart per interval, as long as the new
// generation is still shorter than the part of the old one already read. Any
// completed checkpoint lets the next commit restart the WAL, so checkpoints
// more frequent than the threshold's can lose tracking at any write rate;
// Source.SampleWAL lets whoever runs them sample first.
const walSampleInterval = 2 * time.Second

// walTracker collects the pages committed since the source's cached manifest,
// so a delta survives WAL restarts between two passes. It only reads the WAL
// file: it takes no SQLite lock and no database connection, and never delays a
// checkpoint.
type walTracker struct {
	path string

	mu  sync.Mutex
	pos walAnchor // safe: every commit up to it is visible to a new snapshot
	// dirty holds every page committed after the cached manifest's snapshot
	// (when covers), next every page committed after the running pass's mark.
	dirty, next map[int]struct{}
	covers      bool
	stop        chan struct{} // of the running sampler, nil when there is none
	losses      map[walLoss]uint64
}

// tracking reports whether the pages changed since the cached manifest are known.
func (t *walTracker) tracking() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.covers
}

// mark is called strictly before a pass opens its snapshot: whatever commits
// after it, and the last commit before it (which may not be visible yet), is
// kept for the pass after this one.
func (t *walTracker) mark(wantPageSize int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	ok := t.advance()
	if ok && wantPageSize > 0 && t.pos.pageSize != wantPageSize {
		t.lose(lossGeometry)
		ok = false
	}
	if !ok {
		t.pos = readSafeWALAnchorFrom(t.path, walAnchor{}, wantPageSize)
	}
	t.next = make(map[int]struct{})
}

// changed returns the pages changed since the cached manifest, up to at least
// the snapshot the caller holds open.
func (t *walTracker) changed() ([]int, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.covers || !t.advance() || !t.covers {
		return nil, false
	}
	out := make([]int, 0, len(t.dirty))
	for p := range t.dirty {
		out = append(out, p)
	}
	return out, true
}

// commit makes the running pass's snapshot the cached manifest and keeps
// sampling from it.
func (t *walTracker) commit(pageSize int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case !t.pos.valid || t.next == nil:
		t.drop() // lost during the pass, and counted then
		return
	case t.pos.pageSize != pageSize:
		t.lose(lossGeometry)
		return
	}
	t.dirty, t.next, t.covers = t.next, nil, true
	if t.stop == nil {
		t.stop = make(chan struct{})
		go t.sample(t.stop)
	}
}

// abort ends a pass that did not replace the cached manifest.
func (t *walTracker) abort() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.next = nil
}

func (t *walTracker) close() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.drop()
}

func (t *walTracker) closeLost(why walLoss) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.lose(why)
}

// lose drops everything and records why. t.mu is held.
func (t *walTracker) lose(why walLoss) {
	t.uncover(why)
	t.drop()
}

// uncover gives up the pages changed since the cached manifest, so the next
// pass hashes the whole database. The position and the running pass's mark
// stay: the caller must have proven them. t.mu is held.
func (t *walTracker) uncover(why walLoss) {
	if !t.covers {
		return
	}
	t.dirty, t.covers = nil, false
	if t.losses == nil {
		t.losses = make(map[walLoss]uint64)
	}
	t.losses[why]++
	slog.Warn("replica: WAL tracking lost; the next pass that is not deferred hashes the whole database", "db", filepath.Base(strings.TrimSuffix(t.path, "-wal")), "reason", string(why))
}

// drop forgets everything and ends the sampler. t.mu is held.
func (t *walTracker) drop() {
	if t.stop != nil {
		close(t.stop)
	}
	t.pos, t.dirty, t.next, t.covers, t.stop = walAnchor{}, nil, nil, false, nil
}

// advance reads the WAL from pos on and reports whether it saw every commit.
// If it cannot prove that, it drops everything, the running pass's mark
// included. If only the page sets got too large, the position is still proven
// and stays. t.mu is held.
func (t *walTracker) advance() bool {
	if !t.pos.valid {
		return false
	}
	pages, _, safe, loss := followWAL(t.path, t.pos)
	if loss != "" {
		t.lose(loss)
		return false
	}
	t.pos = safe
	for _, p := range pages {
		if t.covers {
			t.dirty[p] = struct{}{}
		}
		if t.next != nil {
			t.next[p] = struct{}{}
		}
	}
	if len(t.next) > maxDeltaPages {
		t.uncover(lossTooLarge)
		t.next = nil
	}
	if len(t.dirty) > maxDeltaPages {
		t.uncover(lossTooLarge)
	}
	return true
}

// sampleOnce reads new frames if anything needs them.
func (t *walTracker) sampleOnce() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.covers || t.next != nil {
		t.advance()
	}
}

func (t *walTracker) sample(stop chan struct{}) {
	tick := time.NewTicker(walSampleInterval)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case <-tick.C:
			t.sampleOnce()
		}
	}
}
