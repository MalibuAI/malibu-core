// Package videoprobe identifies an uploaded video clip's container and
// reads its duration from the container metadata, in pure Go (no ffmpeg).
//
// It is built for untrusted input held in memory: every read is a small,
// bounded ReadAt, every loop has an element cap, and it never panics or
// allocates in proportion to a size field. It accepts only:
//
//   - MP4 and QuickTime MOV: an ftyp box at offset 0, a box chain that
//     covers the file exactly, one moov box and a non-empty mdat box
//     (a header without media data is not a clip). The stated duration is
//     the longest of the movie header (mvhd), every track header (tkhd)
//     and every media header (mdhd). Every track must carry a sample
//     table whose time-to-sample entries (stts) cover as many samples as
//     its size table (stsz/stz2). A fragmented file (a moof or mfra box,
//     or moov/mvex) is refused (ErrFragmented): its length lives in the
//     fragments, not in a header.
//   - WebM: an EBML header with DocType "webm", then one Segment with one
//     Info carrying Duration (scaled by TimecodeScale) and at least one
//     Cluster, all of known size. A Segment without a Duration, or with an
//     unknown-size child (a live recording), is refused (ErrNoDuration).
//
// Headers are written by the uploader, so the stated duration is checked
// against the media's own timing: the sum of each MP4 track's stts sample
// durations, and the latest WebM Cluster and Block timecode. A clip whose
// media runs longer than it states by more than DurationTolerance is
// refused (ErrDurationMismatch), so the reported duration is never more
// than DurationTolerance short of the media.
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
	"math/bits"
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

// DurationTolerance is how far the media's own timing may run past the
// stated duration (rounding, a last frame's length, audio priming) before
// the clip is refused with ErrDurationMismatch.
const DurationTolerance = 500 * time.Millisecond

var (
	// ErrUnknownContainer: the bytes are not an MP4, MOV or WebM file.
	ErrUnknownContainer = errors.New("videoprobe: not an MP4, MOV or WebM file")
	// ErrMalformed: the container is recognized but its structure is
	// invalid, truncated or out of bounds.
	ErrMalformed = errors.New("videoprobe: malformed video container")
	// ErrNoDuration: the container states no usable duration (for example
	// a fragmented MP4 without mehd, or a WebM without Info/Duration).
	ErrNoDuration = errors.New("videoprobe: video container states no duration")
	// ErrFragmented: a fragmented MP4, whose length is only in its
	// fragments.
	ErrFragmented = errors.New("videoprobe: fragmented MP4 is not supported")
	// ErrDurationMismatch: the media's own timing runs past the stated
	// duration by more than DurationTolerance.
	ErrDurationMismatch = errors.New("videoprobe: media runs longer than the stated duration")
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
	// maxSttsEntries bounds one track's time-to-sample table (8 bytes an
	// entry); a variable-frame-rate 15 s clip needs a few thousand.
	maxSttsEntries = 1 << 18
	// maxSegmentChildren and maxClusterChildren bound the WebM walk;
	// maxWebMElements bounds every element it reads in a Segment.
	maxSegmentChildren = 8192
	maxClusterChildren = 8192
	maxWebMElements    = 1 << 17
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
		if b.typ == "moof" || b.typ == "mfra" {
			return Info{}, ErrFragmented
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

// sttsTicks sums a time-to-sample table: the samples it covers and their
// total duration in the media timescale.
func sttsTicks(r io.ReaderAt, size int64, b box) (samples, ticks uint64, err error) {
	var h [8]byte // version/flags, entry_count
	if b.end-b.bodyStart < 8 {
		return 0, 0, ErrMalformed
	}
	if err := readAt(r, size, b.bodyStart, h[:]); err != nil {
		return 0, 0, err
	}
	n := int64(binary.BigEndian.Uint32(h[4:8]))
	if h[0] != 0 || n > maxSttsEntries || b.end-b.bodyStart-8 != n*8 {
		return 0, 0, ErrMalformed
	}
	var buf [8 * 512]byte
	off := b.bodyStart + 8
	for n > 0 {
		k := min(n, int64(len(buf)/8))
		if err := readAt(r, size, off, buf[:k*8]); err != nil {
			return 0, 0, err
		}
		for e := int64(0); e < k; e++ {
			count := uint64(binary.BigEndian.Uint32(buf[e*8:]))
			delta := uint64(binary.BigEndian.Uint32(buf[e*8+4:]))
			p := count * delta // both < 2^32, so no overflow
			if ticks > math.MaxUint64-p {
				return 0, 0, ErrMalformed
			}
			samples += count
			ticks += p
		}
		off += k * 8
		n -= k
	}
	return samples, ticks, nil
}

// stszCount reads the sample count of a sample size box (stsz or stz2).
func stszCount(r io.ReaderAt, size int64, b box) (uint64, error) {
	var h [12]byte // version/flags, sample_size or field_size, sample_count
	if b.end-b.bodyStart < 12 {
		return 0, ErrMalformed
	}
	if err := readAt(r, size, b.bodyStart, h[:]); err != nil {
		return 0, err
	}
	return uint64(binary.BigEndian.Uint32(h[8:12])), nil
}

// trackTiming is one trak's media header and sample table.
type trackTiming struct {
	mediaTS, mediaTicks uint64 // mdhd timescale and duration (0 unknown)
	haveMdhd            bool
	haveStts, haveStsz  bool
	sttsSamples         uint64
	sttsTicks           uint64
	stszSamples         uint64
}

// once returns ErrMalformed when seen is already set, else sets it.
func once(seen *bool) error {
	if *seen {
		return ErrMalformed
	}
	*seen = true
	return nil
}

// readTrackMedia reads a trak's mdia: mdhd and minf/stbl/{stts, stsz|stz2}.
func readTrackMedia(r io.ReaderAt, size int64, mdia box, tt *trackTiming) error {
	var haveMinf bool
	return children(r, size, mdia, func(m box) error {
		switch m.typ {
		case "mdhd":
			if err := once(&tt.haveMdhd); err != nil {
				return err
			}
			ts, d, unknown, err := fullBoxTimes(r, size, m)
			if err != nil {
				return err
			}
			if ts == 0 {
				return ErrMalformed
			}
			tt.mediaTS = ts
			if !unknown {
				tt.mediaTicks = d
			}
		case "minf":
			if err := once(&haveMinf); err != nil {
				return err
			}
			var haveStbl bool
			return children(r, size, m, func(n box) error {
				if n.typ != "stbl" {
					return nil
				}
				if err := once(&haveStbl); err != nil {
					return err
				}
				return children(r, size, n, func(t box) error {
					var err error
					switch t.typ {
					case "stts":
						if err := once(&tt.haveStts); err != nil {
							return err
						}
						tt.sttsSamples, tt.sttsTicks, err = sttsTicks(r, size, t)
					case "stsz", "stz2":
						if err := once(&tt.haveStsz); err != nil {
							return err
						}
						tt.stszSamples, err = stszCount(r, size, t)
					}
					return err
				})
			})
		}
		return nil
	})
}

func moovDuration(r io.ReaderAt, size int64, moov box) (time.Duration, error) {
	var (
		haveMvhd   bool
		movieTS    uint64
		movieTicks uint64
		trackTicks []uint64 // tkhd durations, movie timescale
		tracks     []trackTiming
	)
	err := children(r, size, moov, func(b box) error {
		switch b.typ {
		case "mvhd":
			if err := once(&haveMvhd); err != nil {
				return err
			}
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
			return ErrFragmented
		case "trak":
			if len(tracks) >= maxTracks {
				return ErrMalformed
			}
			var tt trackTiming
			var haveTkhd, haveMdia bool
			err := children(r, size, b, func(c box) error {
				switch c.typ {
				case "tkhd":
					if err := once(&haveTkhd); err != nil {
						return err
					}
					d, unknown, err := tkhdDuration(r, size, c)
					if err != nil {
						return err
					}
					if !unknown {
						trackTicks = append(trackTicks, d)
					}
				case "mdia":
					if err := once(&haveMdia); err != nil {
						return err
					}
					return readTrackMedia(r, size, c, &tt)
				}
				return nil
			})
			if err != nil {
				return err
			}
			// Every track needs its media timescale and a sample table
			// whose timing covers every sample it sizes.
			if !tt.haveMdhd || !tt.haveStts || !tt.haveStsz || tt.sttsSamples != tt.stszSamples {
				return ErrMalformed
			}
			tracks = append(tracks, tt)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if !haveMvhd || len(tracks) == 0 {
		return 0, ErrMalformed
	}
	// The stated duration: the longest header.
	var stated time.Duration
	ticks := append([]uint64{movieTicks}, trackTicks...)
	for _, t := range ticks {
		if t == 0 {
			continue
		}
		d, ok := ticksToDuration(t, movieTS)
		if !ok {
			return 0, ErrMalformed
		}
		stated = max(stated, d)
	}
	// The media's own timing: each track's sample durations.
	var media time.Duration
	for _, tt := range tracks {
		if tt.mediaTicks != 0 {
			d, ok := ticksToDuration(tt.mediaTicks, tt.mediaTS)
			if !ok {
				return 0, ErrMalformed
			}
			stated = max(stated, d)
		}
		if tt.sttsTicks != 0 {
			d, ok := ticksToDuration(tt.sttsTicks, tt.mediaTS)
			if !ok {
				return 0, ErrMalformed
			}
			media = max(media, d)
		}
	}
	if stated == 0 {
		return 0, ErrNoDuration
	}
	if media > stated+DurationTolerance {
		return 0, ErrDurationMismatch
	}
	return stated, nil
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
	ebmlIDCluster        = 0x1F43B675
	ebmlIDTimecode       = 0xE7
	ebmlIDSimpleBlock    = 0xA3
	ebmlIDBlockGroup     = 0xA0
	ebmlIDBlock          = 0xA1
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

// segmentDuration reads Segment/Info's Duration x TimecodeScale and
// checks it against the Clusters: the latest Cluster Timecode plus Block
// timecode may not run past it by more than DurationTolerance. Every
// Segment child must have a known size: a live recording (unknown-size
// Clusters) has no trustworthy length.
func segmentDuration(r io.ReaderAt, size int64, seg element) (time.Duration, error) {
	var (
		info     *element
		clusters int
		lastTick uint64 // latest block time, in TimecodeScale ticks
		budget   = maxWebMElements
	)
	off := seg.dataStart
	for i := 0; off < seg.end; i++ {
		if i >= maxSegmentChildren {
			return 0, ErrMalformed
		}
		e, err := nextElement(r, size, off, seg.end)
		if err != nil {
			return 0, err
		}
		if e.unknown {
			return 0, ErrNoDuration
		}
		switch e.id {
		case ebmlIDInfo:
			if info != nil {
				return 0, ErrMalformed
			}
			ee := e
			info = &ee
		case ebmlIDCluster:
			clusters++
			end, err := clusterEnd(r, size, e, &budget)
			if err != nil {
				return 0, err
			}
			lastTick = max(lastTick, end)
		}
		off = e.end
	}
	if info == nil {
		return 0, ErrNoDuration
	}
	d, scale, err := infoDuration(r, size, *info)
	if err != nil {
		return 0, err
	}
	if clusters == 0 {
		return 0, ErrMalformed
	}
	hi, ns := bits.Mul64(lastTick, scale)
	if hi != 0 || ns > uint64(MaxDuration) {
		return 0, ErrDurationMismatch
	}
	if time.Duration(ns) > d+DurationTolerance {
		return 0, ErrDurationMismatch
	}
	return d, nil
}

// clusterEnd returns a Cluster's latest block time in TimecodeScale ticks:
// its Timecode plus the largest timecode of its SimpleBlocks and Blocks.
func clusterEnd(r io.ReaderAt, size int64, cl element, budget *int) (uint64, error) {
	var (
		tc     uint64
		haveTC bool
		rel    int64
	)
	blockRel := func(e element) error {
		// A Block starts with the track number (a vint), then a signed
		// 16-bit timecode relative to the Cluster's.
		_, n, _, err := readVint(r, size, e.dataStart, e.end, false)
		if err != nil {
			return err
		}
		var t [2]byte
		if e.end-e.dataStart < int64(n)+2 {
			return ErrMalformed
		}
		if err := readAt(r, size, e.dataStart+int64(n), t[:]); err != nil {
			return err
		}
		rel = max(rel, int64(int16(binary.BigEndian.Uint16(t[:]))))
		return nil
	}
	walk := func(parent element, fn func(element) error) error {
		off := parent.dataStart
		for i := 0; off < parent.end; i++ {
			*budget--
			if i >= maxClusterChildren || *budget < 0 {
				return ErrMalformed
			}
			e, err := nextElement(r, size, off, parent.end)
			if err != nil || e.unknown {
				return ErrMalformed
			}
			if err := fn(e); err != nil {
				return err
			}
			off = e.end
		}
		return nil
	}
	err := walk(cl, func(e element) error {
		switch e.id {
		case ebmlIDTimecode:
			n := e.end - e.dataStart
			if haveTC || n < 1 || n > 8 {
				return ErrMalformed
			}
			var buf [8]byte
			if err := readAt(r, size, e.dataStart, buf[8-n:]); err != nil {
				return err
			}
			tc, haveTC = binary.BigEndian.Uint64(buf[:]), true
		case ebmlIDSimpleBlock:
			return blockRel(e)
		case ebmlIDBlockGroup:
			return walk(e, func(b element) error {
				if b.id == ebmlIDBlock {
					return blockRel(b)
				}
				return nil
			})
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if !haveTC || tc > math.MaxUint64-uint64(rel) {
		return 0, ErrMalformed
	}
	return tc + uint64(rel), nil
}

func infoDuration(r io.ReaderAt, size int64, info element) (time.Duration, uint64, error) {
	scale := uint64(defaultTimecodeScale)
	var (
		dur     float64
		haveDur bool
	)
	off := info.dataStart
	for i := 0; off < info.end; i++ {
		if i >= maxEBMLElements {
			return 0, 0, ErrMalformed
		}
		e, err := nextElement(r, size, off, info.end)
		if err != nil || e.unknown {
			return 0, 0, ErrMalformed
		}
		n := e.end - e.dataStart
		switch e.id {
		case ebmlIDTimecodeScale:
			if n < 1 || n > 8 {
				return 0, 0, ErrMalformed
			}
			var buf [8]byte
			if err := readAt(r, size, e.dataStart, buf[8-n:]); err != nil {
				return 0, 0, err
			}
			scale = binary.BigEndian.Uint64(buf[:])
			if scale == 0 {
				return 0, 0, ErrMalformed
			}
		case ebmlIDDuration:
			switch n {
			case 4:
				var buf [4]byte
				if err := readAt(r, size, e.dataStart, buf[:]); err != nil {
					return 0, 0, err
				}
				dur = float64(math.Float32frombits(binary.BigEndian.Uint32(buf[:])))
			case 8:
				var buf [8]byte
				if err := readAt(r, size, e.dataStart, buf[:]); err != nil {
					return 0, 0, err
				}
				dur = math.Float64frombits(binary.BigEndian.Uint64(buf[:]))
			default:
				return 0, 0, ErrMalformed
			}
			haveDur = true
		}
		off = e.end
	}
	if off != info.end {
		return 0, 0, ErrMalformed
	}
	if !haveDur {
		return 0, 0, ErrNoDuration
	}
	ns := dur * float64(scale)
	if math.IsNaN(ns) || math.IsInf(ns, 0) || ns <= 0 || ns > float64(MaxDuration) {
		return 0, 0, ErrMalformed
	}
	// A positive duration under one nanosecond truncates to 0.
	d := time.Duration(ns)
	if d <= 0 {
		return 0, 0, ErrMalformed
	}
	return d, scale, nil
}
