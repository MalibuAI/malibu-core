package replica

import (
	"encoding/binary"
	"io"
	"os"
	"sort"
	"syscall"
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

// scanWALDelta returns the sorted unique page numbers committed to walPath
// after anchor `from`, plus the new anchor at the last verified commit frame.
// Any salt change, checkpoint reset, anchor mismatch, checksum error, frame
// limit overflow, or concurrent header change returns ok=false so the caller
// falls back to a full manifest hash.
func scanWALDelta(walPath string, from walAnchor) ([]int, walAnchor, bool) {
	if !from.valid {
		return nil, walAnchor{}, false
	}
	f, fileSize, ok := openWALRegular(walPath)
	if !ok {
		return nil, walAnchor{}, false
	}
	defer f.Close()
	if fileSize < walHeaderSize {
		return nil, walAnchor{}, false
	}
	raw, ok := readWALHeaderAt0(f)
	if !ok || raw != from.rawHeader {
		return nil, walAnchor{}, false
	}
	h, ok := parseWALHeader(raw)
	if !ok || h.bigEndian != from.bigEndian || h.pageSize != from.pageSize ||
		h.checkpointSeq != from.checkpointSeq || h.salt1 != from.salt1 || h.salt2 != from.salt2 {
		return nil, walAnchor{}, false
	}
	frameSize := int64(walFrameHeaderSize + h.pageSize)
	totalFrames64 := (fileSize - walHeaderSize) / frameSize
	if totalFrames64 < int64(from.frameCount) || totalFrames64 > maxWALScanFrames {
		return nil, walAnchor{}, false
	}
	totalFrames := int(totalFrames64)
	if int64(totalFrames-from.frameCount)*frameSize > maxWALScanBytes {
		return nil, walAnchor{}, false
	}
	var fhdr [walFrameHeaderSize]byte
	if from.frameCount > 0 {
		off := int64(walHeaderSize) + int64(from.frameCount-1)*frameSize
		n, err := f.ReadAt(fhdr[:], off)
		if err != nil || n != walFrameHeaderSize {
			return nil, walAnchor{}, false
		}
		if binary.BigEndian.Uint32(fhdr[8:12]) != from.salt1 ||
			binary.BigEndian.Uint32(fhdr[12:16]) != from.salt2 ||
			binary.BigEndian.Uint32(fhdr[16:20]) != from.cksum0 ||
			binary.BigEndian.Uint32(fhdr[20:24]) != from.cksum1 {
			return nil, walAnchor{}, false
		}
	}
	startOff := int64(walHeaderSize) + int64(from.frameCount)*frameSize
	if _, err := f.Seek(startOff, io.SeekStart); err != nil {
		return nil, walAnchor{}, false
	}

	data := make([]byte, h.pageSize)
	s0, s1 := from.cksum0, from.cksum1
	lastCommitCount := from.frameCount
	lastCommit0, lastCommit1 := from.cksum0, from.cksum1
	dirtySet := make(map[int]struct{})
	var pending []int

	for idx := from.frameCount; idx < totalFrames; idx++ {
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
		pending = append(pending, int(pgno))
		if dbSize := binary.BigEndian.Uint32(fhdr[4:8]); dbSize > 0 {
			for _, p := range pending {
				dirtySet[p] = struct{}{}
			}
			pending = pending[:0]
			lastCommitCount = idx + 1
			lastCommit0, lastCommit1 = s0, s1
		}
	}

	rawAfter, ok := readWALHeaderAt0(f)
	if !ok || rawAfter != raw {
		return nil, walAnchor{}, false
	}
	dirty := make([]int, 0, len(dirtySet))
	for p := range dirtySet {
		dirty = append(dirty, p)
	}
	sort.Ints(dirty)
	return dirty, walAnchor{
		valid:         true,
		bigEndian:     h.bigEndian,
		pageSize:      h.pageSize,
		checkpointSeq: h.checkpointSeq,
		salt1:         h.salt1,
		salt2:         h.salt2,
		frameCount:    lastCommitCount,
		cksum0:        lastCommit0,
		cksum1:        lastCommit1,
		rawHeader:     raw,
	}, true
}
