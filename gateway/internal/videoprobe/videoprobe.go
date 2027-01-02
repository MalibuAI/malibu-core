// Package videoprobe identifies an uploaded video clip's container and
// reads its duration from the container metadata, in pure Go (no ffmpeg).
//
// It is built for untrusted input held in memory: every read is a small,
// bounded ReadAt, every loop has an element cap, and it never panics or
// allocates in proportion to a size field. It accepts only:
//
//   - MP4 and QuickTime MOV: an ftyp box at offset 0, a box chain that
//     covers the file exactly, one moov box and a non-empty mdat box
//     (a header without media data is not a clip). The duration is the
//     longest of the movie header (mvhd), every track header (tkhd) and
//     every media header (mdhd), so a clip cannot state a short movie
//     duration over long tracks. A fragmented file whose mvhd duration is
//     0 uses mvex/mehd; without one it is refused (ErrNoDuration).
//   - WebM: an EBML header with DocType "webm", then one Segment whose
//     Info carries Duration (scaled by TimecodeScale). A Segment without
//     a Duration is refused (ErrNoDuration).
//
// Anything else, including trailing bytes after the last box or element,
// is refused, so a file cannot pass as a video while also being another
// format.
package videoprobe

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"time"
)

// Content types reported for accepted clips.
const (
	ContentTypeMP4       = "video/mp4"
	ContentTypeQuickTime = "video/quicktime"
	ContentTypeWebM      = "video/webm"
)

// Containers reported for accepted clips.
const (
	ContainerMP4  = "mp4"
	ContainerMOV  = "mov"
	ContainerWebM = "webm"
)

// MaxDuration is the longest duration Probe reports; a longer stated
// duration is treated as malformed.
const MaxDuration = 24 * time.Hour

var (
	// ErrUnknownContainer: the bytes are not an MP4, MOV or WebM file.
	ErrUnknownContainer = errors.New("videoprobe: not an MP4, MOV or WebM file")
	// ErrMalformed: the container is recognized but its structure is
	// invalid, truncated or out of bounds.
	ErrMalformed = errors.New("videoprobe: malformed video container")
	// ErrNoDuration: the container states no usable duration (for example
	// a fragmented MP4 without mehd, or a WebM without Info/Duration).
	ErrNoDuration = errors.New("videoprobe: video container states no duration")
)

// Info describes an accepted clip.
type Info struct {
	Container   string
	ContentType string
	Duration    time.Duration
}

const (
	maxTopLevelBoxes = 64
	maxChildBoxes    = 256
	maxTracks        = 16
	maxEBMLElements  = 256
)

// Probe identifies the clip in r (size bytes) and returns its container
// and duration.
func Probe(r io.ReaderAt, size int64) (Info, error) {
	if r == nil || size < 8 {
		return Info{}, ErrUnknownContainer
	}
	var head [8]byte
	if _, err := r.ReadAt(head[:], 0); err != nil {
		return Info{}, ErrUnknownContainer
	}
	switch {
	case string(head[4:8]) == "ftyp":
		return probeMP4(r, size)
	case binary.BigEndian.Uint32(head[0:4]) == ebmlIDHeader:
		return probeWebM(r, size)
	}
	return Info{}, ErrUnknownContainer
}

// readAt reads exactly len(p) bytes at off inside [0, size).
func readAt(r io.ReaderAt, size, off int64, p []byte) error {
	if off < 0 || int64(len(p)) > size || off > size-int64(len(p)) {
		return ErrMalformed
	}
	if n, _ := r.ReadAt(p, off); n == len(p) {
		return nil
	}
	return ErrMalformed
}

// ticksToDuration converts ticks at timescale per second to a Duration.
// ok is false when the result is not within (0, MaxDuration].
func ticksToDuration(ticks, timescale uint64) (time.Duration, bool) {
	if timescale == 0 || ticks == 0 {
		return 0, false
	}
	secs := ticks / timescale
	if secs > uint64(MaxDuration/time.Second) {
		return 0, false
	}
	rem := ticks % timescale
	// rem < timescale <= 2^32 for MP4 (32-bit timescales), so rem*1e9 fits.
	d := time.Duration(secs)*time.Second + time.Duration(rem*uint64(time.Second)/timescale)
	if d <= 0 || d > MaxDuration {
		return 0, false
	}
	return d, true
}

// ---- MP4 / MOV ------------------------------------------------------------

type box struct {
	typ       string
	bodyStart int64 // offset of the payload
	end       int64 // offset just past the box
}

// nextBox reads the box header at off, which must lie inside [off, limit).
func nextBox(r io.ReaderAt, size, off, limit int64) (box, error) {
	var h [8]byte
	if limit-off < 8 {
		return box{}, ErrMalformed
	}
	if err := readAt(r, size, off, h[:]); err != nil {
		return box{}, err
	}
	b := box{typ: string(h[4:8]), bodyStart: off + 8}
	n := int64(binary.BigEndian.Uint32(h[0:4]))
	switch n {
	case 0: // extends to the end of the enclosing range
		b.end = limit
	case 1: // 64-bit size follows
		var ext [8]byte
		if limit-off < 16 {
			return box{}, ErrMalformed
		}
		if err := readAt(r, size, off+8, ext[:]); err != nil {
			return box{}, err
		}
		u := binary.BigEndian.Uint64(ext[:])
		if u > uint64(limit-off) {
			return box{}, ErrMalformed
		}
		b.bodyStart = off + 16
		b.end = off + int64(u)
	default:
		if n > limit-off {
			return box{}, ErrMalformed
		}
		b.end = off + n
	}
	if b.end < b.bodyStart {
		return box{}, ErrMalformed
	}
	for i := 0; i < 4; i++ {
		c := h[4+i]
		if c < 0x20 || c > 0x7e {
			return box{}, ErrMalformed
		}
	}
	return b, nil
}

func probeMP4(r io.ReaderAt, size int64) (Info, error) {
	info := Info{Container: ContainerMP4, ContentType: ContentTypeMP4}
	var moov *box
	haveMdat := false
	off := int64(0)
	for i := 0; off < size; i++ {
		if i >= maxTopLevelBoxes {
			return Info{}, ErrMalformed
		}
		b, err := nextBox(r, size, off, size)
		if err != nil {
			return Info{}, err
		}
		if i == 0 {
			if b.typ != "ftyp" || b.end-b.bodyStart < 8 {
				return Info{}, ErrMalformed
			}
			var brand [4]byte
			if err := readAt(r, size, b.bodyStart, brand[:]); err != nil {
				return Info{}, err
			}
			if string(brand[:]) == "qt  " {
				info.Container, info.ContentType = ContainerMOV, ContentTypeQuickTime
			}
		} else if b.typ == "ftyp" {
			return Info{}, ErrMalformed
		}
		if b.typ == "mdat" && b.end > b.bodyStart {
			haveMdat = true
		}
		if b.typ == "moov" {
			if moov != nil {
				return Info{}, ErrMalformed
			}
			bb := b
			moov = &bb
		}
		off = b.end
	}
	if off != size || moov == nil || !haveMdat {
		return Info{}, ErrMalformed
	}
	d, err := moovDuration(r, size, *moov)
	if err != nil {
		return Info{}, err
	}
	info.Duration = d
	return info, nil
}

// children iterates the child boxes of parent, calling fn for each. The
// children must cover the parent's payload exactly.
func children(r io.ReaderAt, size int64, parent box, fn func(box) error) error {
	off := parent.bodyStart
	for i := 0; off < parent.end; i++ {
		if i >= maxChildBoxes {
			return ErrMalformed
		}
		b, err := nextBox(r, size, off, parent.end)
		if err != nil {
			return err
		}
		if err := fn(b); err != nil {
			return err
		}
		off = b.end
	}
	if off != parent.end {
		return ErrMalformed
	}
	return nil
}

// fullBoxTimes reads a version 0/1 header (mvhd, mdhd) and returns its
// timescale and duration. unknown reports the all-ones "unknown" value.
func fullBoxTimes(r io.ReaderAt, size int64, b box) (timescale, duration uint64, unknown bool, err error) {
	var vf [4]byte
	if err := readAt(r, size, b.bodyStart, vf[:]); err != nil {
		return 0, 0, false, err
	}
	switch vf[0] {
	case 0:
		var p [16]byte // creation, modification, timescale, duration
		if b.end-b.bodyStart < 4+16 {
			return 0, 0, false, ErrMalformed
		}
		if err := readAt(r, size, b.bodyStart+4, p[:]); err != nil {
			return 0, 0, false, err
		}
		ts := uint64(binary.BigEndian.Uint32(p[8:12]))
		d := binary.BigEndian.Uint32(p[12:16])
		return ts, uint64(d), d == math.MaxUint32, nil
	case 1:
		var p [28]byte // creation(8), modification(8), timescale(4), duration(8)
		if b.end-b.bodyStart < 4+28 {
			return 0, 0, false, ErrMalformed
		}
		if err := readAt(r, size, b.bodyStart+4, p[:]); err != nil {
			return 0, 0, false, err
		}
		ts := uint64(binary.BigEndian.Uint32(p[16:20]))
		d := binary.BigEndian.Uint64(p[20:28])
		return ts, d, d == math.MaxUint64, nil
	}
	return 0, 0, false, ErrMalformed
}

// tkhdDuration reads a track header's duration (in the movie timescale).
func tkhdDuration(r io.ReaderAt, size int64, b box) (duration uint64, unknown bool, err error) {
	var vf [4]byte
	if err := readAt(r, size, b.bodyStart, vf[:]); err != nil {
		return 0, false, err
	}
	switch vf[0] {
	case 0:
		var p [20]byte // creation, modification, track_id, reserved, duration
		if b.end-b.bodyStart < 4+20 {
			return 0, false, ErrMalformed
		}
		if err := readAt(r, size, b.bodyStart+4, p[:]); err != nil {
			return 0, false, err
		}
		d := binary.BigEndian.Uint32(p[16:20])
		return uint64(d), d == math.MaxUint32, nil
	case 1:
		var p [32]byte // creation(8), modification(8), track_id(4), reserved(4), duration(8)
		if b.end-b.bodyStart < 4+32 {
			return 0, false, ErrMalformed
		}
		if err := readAt(r, size, b.bodyStart+4, p[:]); err != nil {
			return 0, false, err
		}
		d := binary.BigEndian.Uint64(p[24:32])
		return d, d == math.MaxUint64, nil
	}
	return 0, false, ErrMalformed
}

// mehdDuration reads a movie extends header's fragment duration.
func mehdDuration(r io.ReaderAt, size int64, b box) (uint64, error) {
	var vf [4]byte
	if err := readAt(r, size, b.bodyStart, vf[:]); err != nil {
		return 0, err
	}
	switch vf[0] {
	case 0:
		var p [4]byte
		if err := readAt(r, size, b.bodyStart+4, p[:]); err != nil {
			return 0, err
		}
		return uint64(binary.BigEndian.Uint32(p[:])), nil
	case 1:
		var p [8]byte
		if err := readAt(r, size, b.bodyStart+4, p[:]); err != nil {
			return 0, err
		}
		return binary.BigEndian.Uint64(p[:]), nil
	}
	return 0, ErrMalformed
}

func moovDuration(r io.ReaderAt, size int64, moov box) (time.Duration, error) {
	var (
		haveMvhd   bool
		movieTS    uint64
		movieTicks uint64
		mehdTicks  uint64
		trackTicks []uint64        // tkhd durations, movie timescale
		mediaDurs  []time.Duration // mdhd durations, converted
		tracks     int
	)
	err := children(r, size, moov, func(b box) error {
		switch b.typ {
		case "mvhd":
			if haveMvhd {
				return ErrMalformed
			}
			haveMvhd = true
			ts, d, unknown, err := fullBoxTimes(r, size, b)
			if err != nil {
				return err
			}
			if ts == 0 {
				return ErrMalformed
			}
			movieTS = ts
			if !unknown {
				movieTicks = d
			}
		case "mvex":
			return children(r, size, b, func(c box) error {
				if c.typ != "mehd" {
					return nil
				}
				d, err := mehdDuration(r, size, c)
				if err != nil {
					return err
				}
				mehdTicks = d
				return nil
			})
		case "trak":
			tracks++
			if tracks > maxTracks {
				return ErrMalformed
			}
			return children(r, size, b, func(c box) error {
				switch c.typ {
				case "tkhd":
					d, unknown, err := tkhdDuration(r, size, c)
					if err != nil {
						return err
					}
					if !unknown {
						trackTicks = append(trackTicks, d)
					}
				case "mdia":
					return children(r, size, c, func(m box) error {
						if m.typ != "mdhd" {
							return nil
						}
						ts, d, unknown, err := fullBoxTimes(r, size, m)
						if err != nil {
							return err
						}
						if ts == 0 {
							return ErrMalformed
						}
						if unknown || d == 0 {
							return nil
						}
						md, ok := ticksToDuration(d, ts)
						if !ok {
							return ErrMalformed
						}
						mediaDurs = append(mediaDurs, md)
						return nil
					})
				}
				return nil
			})
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if !haveMvhd {
		return 0, ErrMalformed
	}
	ticks := movieTicks
	if ticks == 0 {
		ticks = mehdTicks
	}
	if ticks == 0 {
		return 0, ErrNoDuration
	}
	best, ok := ticksToDuration(ticks, movieTS)
	if !ok {
		return 0, ErrMalformed
	}
	for _, t := range trackTicks {
		if t == 0 {
			continue
		}
		d, ok := ticksToDuration(t, movieTS)
		if !ok {
			return 0, ErrMalformed
		}
		best = max(best, d)
	}
	for _, d := range mediaDurs {
		best = max(best, d)
	}
	return best, nil
}

// ---- WebM -----------------------------------------------------------------

const (
	ebmlIDHeader         = 0x1A45DFA3
	ebmlIDDocType        = 0x4282
	ebmlIDSegment        = 0x18538067
	ebmlIDInfo           = 0x1549A966
	ebmlIDTimecodeScale  = 0x2AD7B1
	ebmlIDDuration       = 0x4489
	ebmlIDVoid           = 0xEC
	defaultTimecodeScale = 1_000_000 // ns per tick
)

type element struct {
	id        uint32
	dataStart int64
	end       int64 // an unknown size resolves to the enclosing bound
	unknown   bool
}

// readVint reads an EBML variable-length integer at off. keepMarker keeps
// the length-marker bit (element IDs); otherwise it is cleared (sizes).
// allOnes reports a size whose value bits are all ones ("unknown").
func readVint(r io.ReaderAt, size, off, limit int64, keepMarker bool) (val uint64, n int, allOnes bool, err error) {
	var first [1]byte
	if off >= limit {
		return 0, 0, false, ErrMalformed
	}
	if err := readAt(r, size, off, first[:]); err != nil {
		return 0, 0, false, err
	}
	b := first[0]
	if b == 0 {
		return 0, 0, false, ErrMalformed
	}
	n = 1
	for mask := byte(0x80); b&mask == 0; mask >>= 1 {
		n++
	}
	if n > 8 || int64(n) > limit-off {
		return 0, 0, false, ErrMalformed
	}
	var buf [8]byte
	if err := readAt(r, size, off, buf[:n]); err != nil {
		return 0, 0, false, err
	}
	if !keepMarker {
		buf[0] &^= byte(0x80) >> (n - 1)
	}
	for i := 0; i < n; i++ {
		val = val<<8 | uint64(buf[i])
	}
	if !keepMarker {
		allOnes = val == (uint64(1)<<(7*n))-1
	}
	return val, n, allOnes, nil
}

// nextElement reads the element header at off inside [off, limit).
func nextElement(r io.ReaderAt, size, off, limit int64) (element, error) {
	id, idLen, _, err := readVint(r, size, off, limit, true)
	if err != nil {
		return element{}, err
	}
	if idLen > 4 {
		return element{}, ErrMalformed
	}
	sz, szLen, unknown, err := readVint(r, size, off+int64(idLen), limit, false)
	if err != nil {
		return element{}, err
	}
	e := element{id: uint32(id), dataStart: off + int64(idLen) + int64(szLen)}
	if unknown {
		e.unknown = true
		e.end = limit
		return e, nil
	}
	if sz > uint64(limit-e.dataStart) {
		return element{}, ErrMalformed
	}
	e.end = e.dataStart + int64(sz)
	return e, nil
}

func probeWebM(r io.ReaderAt, size int64) (Info, error) {
	hdr, err := nextElement(r, size, 0, size)
	if err != nil || hdr.id != ebmlIDHeader || hdr.unknown {
		return Info{}, ErrMalformed
	}
	docType := ""
	off := hdr.dataStart
	for i := 0; off < hdr.end; i++ {
		if i >= maxEBMLElements {
			return Info{}, ErrMalformed
		}
		e, err := nextElement(r, size, off, hdr.end)
		if err != nil || e.unknown {
			return Info{}, ErrMalformed
		}
		if e.id == ebmlIDDocType {
			if e.end-e.dataStart > 16 {
				return Info{}, ErrMalformed
			}
			buf := make([]byte, e.end-e.dataStart)
			if err := readAt(r, size, e.dataStart, buf); err != nil {
				return Info{}, err
			}
			for len(buf) > 0 && buf[len(buf)-1] == 0 {
				buf = buf[:len(buf)-1]
			}
			docType = string(buf)
		}
		off = e.end
	}
	if off != hdr.end || docType != "webm" {
		return Info{}, ErrUnknownContainer
	}
	// Top level after the header: Void elements, then exactly one Segment
	// reaching the end of the file.
	var seg *element
	for i := 0; off < size; i++ {
		if i >= maxEBMLElements {
			return Info{}, ErrMalformed
		}
		e, err := nextElement(r, size, off, size)
		if err != nil {
			return Info{}, err
		}
		switch e.id {
		case ebmlIDVoid:
			if e.unknown {
				return Info{}, ErrMalformed
			}
		case ebmlIDSegment:
			if seg != nil {
				return Info{}, ErrMalformed
			}
			ee := e
			seg = &ee
		default:
			return Info{}, ErrMalformed
		}
		off = e.end
	}
	if seg == nil || off != size {
		return Info{}, ErrMalformed
	}
	d, err := segmentDuration(r, size, *seg)
	if err != nil {
		return Info{}, err
	}
	return Info{Container: ContainerWebM, ContentType: ContentTypeWebM, Duration: d}, nil
}

// segmentDuration finds Segment/Info and reads Duration x TimecodeScale.
// Info must come before any unknown-size child (a live Cluster), since the
// scan cannot skip past one.
func segmentDuration(r io.ReaderAt, size int64, seg element) (time.Duration, error) {
	off := seg.dataStart
	for i := 0; off < seg.end; i++ {
		if i >= maxEBMLElements {
			return 0, ErrNoDuration
		}
		e, err := nextElement(r, size, off, seg.end)
		if err != nil {
			return 0, err
		}
		if e.id == ebmlIDInfo {
			if e.unknown {
				return 0, ErrMalformed
			}
			return infoDuration(r, size, e)
		}
		if e.unknown {
			return 0, ErrNoDuration
		}
		off = e.end
	}
	return 0, ErrNoDuration
}

func infoDuration(r io.ReaderAt, size int64, info element) (time.Duration, error) {
	scale := uint64(defaultTimecodeScale)
	var (
		dur     float64
		haveDur bool
	)
	off := info.dataStart
	for i := 0; off < info.end; i++ {
		if i >= maxEBMLElements {
			return 0, ErrMalformed
		}
		e, err := nextElement(r, size, off, info.end)
		if err != nil || e.unknown {
			return 0, ErrMalformed
		}
		n := e.end - e.dataStart
		switch e.id {
		case ebmlIDTimecodeScale:
			if n < 1 || n > 8 {
				return 0, ErrMalformed
			}
			var buf [8]byte
			if err := readAt(r, size, e.dataStart, buf[8-n:]); err != nil {
				return 0, err
			}
			scale = binary.BigEndian.Uint64(buf[:])
			if scale == 0 {
				return 0, ErrMalformed
			}
		case ebmlIDDuration:
			switch n {
			case 4:
				var buf [4]byte
				if err := readAt(r, size, e.dataStart, buf[:]); err != nil {
					return 0, err
				}
				dur = float64(math.Float32frombits(binary.BigEndian.Uint32(buf[:])))
			case 8:
				var buf [8]byte
				if err := readAt(r, size, e.dataStart, buf[:]); err != nil {
					return 0, err
				}
				dur = math.Float64frombits(binary.BigEndian.Uint64(buf[:]))
			default:
				return 0, ErrMalformed
			}
			haveDur = true
		}
		off = e.end
	}
	if off != info.end {
		return 0, ErrMalformed
	}
	if !haveDur {
		return 0, ErrNoDuration
	}
	ns := dur * float64(scale)
	if math.IsNaN(ns) || math.IsInf(ns, 0) || ns <= 0 || ns > float64(MaxDuration) {
		return 0, ErrMalformed
	}
	// A positive duration under one nanosecond truncates to 0.
	d := time.Duration(ns)
	if d <= 0 {
		return 0, ErrMalformed
	}
	return d, nil
}
