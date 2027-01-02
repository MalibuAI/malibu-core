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
// against the media's own timing: for an MP4 track, its single edit
// (edts/elst) when it has one, else the sum of its stts sample durations
// plus its widest ctts composition offsets (positive and negative); for a WebM, the latest Block
// end (Cluster Timecode plus Block timecode, plus BlockDuration or the
// track's DefaultDuration per frame). A clip whose media runs longer than
// it states by more than DurationTolerance is refused
// (ErrDurationMismatch), so the reported duration is never more than
// DurationTolerance short of the media. Timing that can replay or stretch
// media is refused outright (ErrUnsupportedTiming), and so is any MP4
// timing box outside its canonical place, wherever in moov it hides
// (checkTimingPlacement).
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
	// ErrUnsupportedTiming: timing the probe does not measure and would
	// stretch playback: an MP4 edit list other than one rate-1 edit
	// (after an optional empty lead-in), an MP4 timing box outside its
	// canonical place or a compressed movie, a WebM TrackTimecodeScale
	// other than 1, or laced WebM video.
	ErrUnsupportedTiming = errors.New("videoprobe: unsupported container timing (edit list, track time scale or laced video)")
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
	// maxEditEntries: an empty lead-in plus one edit.
	maxEditEntries = 2
	// maxWebMTracks bounds a WebM's TrackEntry elements.
	maxWebMTracks = 16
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
	typeOff   int64 // offset of the type field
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
	b := box{typ: string(h[4:8]), typeOff: off + 4, bodyStart: off + 8}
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

// cttsMax returns how far a composition offset table can widen a track's
// presentation span, in the media timescale: its largest positive offset
// (samples shown later) plus its largest negative one (samples shown
// before 0). Offsets are signed in either version, as demuxers read them.
func cttsMax(r io.ReaderAt, size int64, b box) (uint64, error) {
	var h [8]byte // version/flags, entry_count
	if b.end-b.bodyStart < 8 {
		return 0, ErrMalformed
	}
	if err := readAt(r, size, b.bodyStart, h[:]); err != nil {
		return 0, err
	}
	n := int64(binary.BigEndian.Uint32(h[4:8]))
	if h[0] > 1 || n > maxSttsEntries || b.end-b.bodyStart-8 != n*8 {
		return 0, ErrMalformed
	}
	var (
		buf       [8 * 512]byte
		most, neg uint64
	)
	off := b.bodyStart + 8
	for n > 0 {
		k := min(n, int64(len(buf)/8))
		if err := readAt(r, size, off, buf[:k*8]); err != nil {
			return 0, err
		}
		for e := int64(0); e < k; e++ {
			v := int64(int32(binary.BigEndian.Uint32(buf[e*8+4:])))
			if v < 0 {
				neg = max(neg, uint64(-v))
			} else {
				most = max(most, uint64(v))
			}
		}
		off += k * 8
		n -= k
	}
	return most + neg, nil // each is below 2^32
}

// trackEdit is a track's supported edit list: an optional empty lead-in
// and one rate-1 edit, both in the movie timescale. segment 0 plays the
// media to its end.
type trackEdit struct {
	lead, segment uint64
}

// readEdits reads edts/elst. It accepts only an optional empty edit
// (media_time -1) followed by one edit at media rate 1; anything else
// can replay or stretch the media.
func readEdits(r io.ReaderAt, size int64, edts box) (*trackEdit, error) {
	var (
		seen bool
		ed   trackEdit
	)
	err := children(r, size, edts, func(b box) error {
		if b.typ != "elst" {
			return nil
		}
		if err := once(&seen); err != nil {
			return err
		}
		var h [8]byte // version/flags, entry_count
		if b.end-b.bodyStart < 8 {
			return ErrMalformed
		}
		if err := readAt(r, size, b.bodyStart, h[:]); err != nil {
			return err
		}
		entry := int64(12)
		if h[0] == 1 {
			entry = 20
		} else if h[0] != 0 {
			return ErrMalformed
		}
		n := int64(binary.BigEndian.Uint32(h[4:8]))
		if b.end-b.bodyStart-8 != n*entry {
			return ErrMalformed
		}
		if n < 1 || n > maxEditEntries {
			return ErrUnsupportedTiming
		}
		for i := int64(0); i < n; i++ {
			var e [20]byte
			if err := readAt(r, size, b.bodyStart+8+i*entry, e[:entry]); err != nil {
				return err
			}
			var seg uint64
			var mediaTime int64
			var rate []byte
			if entry == 12 {
				seg = uint64(binary.BigEndian.Uint32(e[0:4]))
				mediaTime = int64(int32(binary.BigEndian.Uint32(e[4:8])))
				rate = e[8:12]
			} else {
				seg = binary.BigEndian.Uint64(e[0:8])
				mediaTime = int64(binary.BigEndian.Uint64(e[8:16]))
				rate = e[16:20]
			}
			last := i == n-1
			switch {
			case !last && mediaTime == -1:
				ed.lead = seg // the empty lead-in
			case last && mediaTime >= 0 && binary.BigEndian.Uint32(rate) == 1<<16:
				ed.segment = seg
			default:
				return ErrUnsupportedTiming
			}
		}
		return nil
	})
	if err != nil || !seen {
		return nil, err
	}
	return &ed, nil
}

// trackTiming is one trak's media header, sample table and edit.
type trackTiming struct {
	mediaTS, mediaTicks uint64 // mdhd timescale and duration (0 unknown)
	haveMdhd            bool
	haveStts, haveStsz  bool
	haveCtts            bool
	sttsSamples         uint64
	sttsTicks           uint64
	stszSamples         uint64
	cttsMax             uint64
	edit                *trackEdit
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
					case "ctts":
						if err := once(&tt.haveCtts); err != nil {
							return err
						}
						tt.cttsMax, err = cttsMax(r, size, t)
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
		case "trak":
			if len(tracks) >= maxTracks {
				return ErrMalformed
			}
			var tt trackTiming
			var haveTkhd, haveMdia, haveEdts bool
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
				case "edts":
					if err := once(&haveEdts); err != nil {
						return err
					}
					ed, err := readEdits(r, size, c)
					if err != nil {
						return err
					}
					tt.edit = ed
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
	if err := checkTimingPlacement(r, size, moov); err != nil {
		return 0, err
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
	// The media's own timing. An edited track plays its edit (a trimmed
	// clip keeps pre-roll samples outside it); any other track plays its
	// samples, delayed by at most its largest composition offset.
	var media time.Duration
	for _, tt := range tracks {
		if tt.edit != nil && tt.edit.segment != 0 {
			if tt.edit.lead > math.MaxUint64-tt.edit.segment {
				return 0, ErrMalformed
			}
			d, ok := ticksToDuration(tt.edit.lead+tt.edit.segment, movieTS)
			if !ok {
				return 0, ErrMalformed
			}
			media = max(media, d)
			continue
		}
		if tt.mediaTicks != 0 {
			d, ok := ticksToDuration(tt.mediaTicks, tt.mediaTS)
			if !ok {
				return 0, ErrMalformed
			}
			stated = max(stated, d)
		}
		ticks := tt.sttsTicks
		if tt.cttsMax > math.MaxUint64-ticks {
			return 0, ErrMalformed
		}
		ticks += tt.cttsMax
		if tt.edit != nil {
			// An edit to the media's end, after a lead-in.
			lead, ok := ticksToDuration(tt.edit.lead, movieTS)
			if tt.edit.lead != 0 && !ok {
				return 0, ErrMalformed
			}
			if ticks != 0 {
				d, ok := ticksToDuration(ticks, tt.mediaTS)
				if !ok {
					return 0, ErrMalformed
				}
				media = max(media, lead+d)
			}
			continue
		}
		if ticks != 0 {
			d, ok := ticksToDuration(ticks, tt.mediaTS)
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

// Demuxers look timing boxes up by type wherever they appear inside moov
// (ffmpeg's mov demuxer applies an elst found in udta, tref, sinf, wave
// or a sample entry's extensions to the current track), and a compressed
// moov (cmov) hides a whole second movie. So the probe refuses every
// timing box outside its canonical place:
//
//	moov > mvhd
//	moov > trak > {tkhd, edts > elst, mdia > {mdhd, minf > stbl > {stts, ctts, stsz | stz2}}}
//
// and the fragment and compressed-movie types of placementTypes anywhere
// in moov. Because boxes can hide inside payloads the probe does not parse
// (sample entries, metadata) and demuxers clamp an oversized child to its
// parent, moov's payload is scanned byte by byte: any occurrence of one
// of these types whose preceding size field is 0, 1 or at least 8 (a box
// a demuxer would read), other than the canonical boxes, is refused.
const (
	placementCanonical = iota + 1
	placementFragmented
	placementForbidden
)

var (
	placementTypes = map[string]int{
		"mvhd": placementCanonical, "trak": placementCanonical, "tkhd": placementCanonical,
		"edts": placementCanonical, "elst": placementCanonical, "mdia": placementCanonical,
		"mdhd": placementCanonical, "minf": placementCanonical, "stbl": placementCanonical,
		"stts": placementCanonical, "ctts": placementCanonical, "stsz": placementCanonical,
		"stz2": placementCanonical, "moov": placementCanonical,
		"mvex": placementFragmented, "moof": placementFragmented, "traf": placementFragmented,
		"trun": placementFragmented, "tfdt": placementFragmented, "sidx": placementFragmented,
		"mfra": placementFragmented,
		"cmov": placementForbidden, "rmra": placementForbidden,
	}
	// placementFirst marks the first bytes of placementTypes.
	placementFirst = func() (f [256]bool) {
		for t := range placementTypes {
			f[t[0]] = true
		}
		return f
	}()
)

// canonicalTimingBoxes returns the type-field offsets of the timing boxes
// in their canonical places. moov has already passed moovDuration's walk.
func canonicalTimingBoxes(r io.ReaderAt, size int64, moov box) (map[int64]bool, error) {
	seen := map[int64]bool{}
	var walk func(parent box, want map[string]func(box) error) error
	walk = func(parent box, want map[string]func(box) error) error {
		return children(r, size, parent, func(b box) error {
			next, ok := want[b.typ]
			if !ok {
				return nil
			}
			seen[b.typeOff] = true
			if next == nil {
				return nil
			}
			return next(b)
		})
	}
	stbl := map[string]func(box) error{"stts": nil, "ctts": nil, "stsz": nil, "stz2": nil}
	minf := map[string]func(box) error{"stbl": func(b box) error { return walk(b, stbl) }}
	mdia := map[string]func(box) error{"mdhd": nil, "minf": func(b box) error { return walk(b, minf) }}
	edts := map[string]func(box) error{"elst": nil}
	trak := map[string]func(box) error{
		"tkhd": nil,
		"edts": func(b box) error { return walk(b, edts) },
		"mdia": func(b box) error { return walk(b, mdia) },
	}
	top := map[string]func(box) error{"mvhd": nil, "trak": func(b box) error { return walk(b, trak) }}
	return seen, walk(moov, top)
}

// checkTimingPlacement scans moov's payload for timing box types outside
// their canonical places (see placementTypes).
func checkTimingPlacement(r io.ReaderAt, size int64, moov box) error {
	canonical, err := canonicalTimingBoxes(r, size, moov)
	if err != nil {
		return err
	}
	const block = 64 << 10
	var buf [block + 3]byte
	for base := moov.bodyStart; base < moov.end; base += block {
		n := min(int64(len(buf)), moov.end-base)
		if err := readAt(r, size, base, buf[:n]); err != nil {
			return err
		}
		for i := int64(0); i+4 <= n && i < block; i++ {
			if !placementFirst[buf[i]] {
				continue
			}
			kind := placementTypes[string(buf[i:i+4])]
			if kind == 0 {
				continue
			}
			off := base + i
			if off-4 < moov.bodyStart || canonical[off] {
				continue
			}
			var sz [4]byte
			if err := readAt(r, size, off-4, sz[:]); err != nil {
				return err
			}
			if v := binary.BigEndian.Uint32(sz[:]); v != 0 && v != 1 && v < 8 {
				continue // no demuxer reads a box of this size
			}
			if kind == placementFragmented {
				return ErrFragmented
			}
			return ErrUnsupportedTiming
		}
	}
	return nil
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
	ebmlIDBlockDuration  = 0x9B
	ebmlIDTracks         = 0x1654AE6B
	ebmlIDTrackEntry     = 0xAE
	ebmlIDTrackNumber    = 0xD7
	ebmlIDTrackType      = 0x83
	ebmlIDDefaultDur     = 0x23E383
	ebmlIDTrackTimeScale = 0x23314F
	webmTrackTypeVideo   = 1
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

// webmTrack is what the Block walk needs from a TrackEntry.
type webmTrack struct {
	video           bool
	defaultDuration uint64 // ns per frame, 0 unknown
}

// segmentDuration reads Segment/Info's Duration x TimecodeScale and
// checks it against the Blocks: the latest Block end may not run past it
// by more than DurationTolerance. Info and Tracks must come before the
// first Cluster, and every Segment child must have a known size: a live
// recording (unknown-size Clusters) has no trustworthy length.
func segmentDuration(r io.ReaderAt, size int64, seg element) (time.Duration, error) {
	var (
		stated   time.Duration
		scale    uint64
		haveInfo bool
		tracks   map[uint64]webmTrack
		clusters int
		lastEnd  uint64 // latest block end, ns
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
			if haveInfo {
				return 0, ErrMalformed
			}
			haveInfo = true
			if stated, scale, err = infoDuration(r, size, e); err != nil {
				return 0, err
			}
		case ebmlIDTracks:
			if tracks != nil {
				return 0, ErrMalformed
			}
			if tracks, err = readWebMTracks(r, size, e); err != nil {
				return 0, err
			}
		case ebmlIDCluster:
			if !haveInfo {
				return 0, ErrNoDuration
			}
			if tracks == nil {
				return 0, ErrMalformed
			}
			clusters++
			end, err := clusterEnd(r, size, e, scale, tracks, &budget)
			if err != nil {
				return 0, err
			}
			lastEnd = max(lastEnd, end)
		}
		off = e.end
	}
	if !haveInfo {
		return 0, ErrNoDuration
	}
	if clusters == 0 {
		return 0, ErrMalformed
	}
	if lastEnd > uint64(MaxDuration) || time.Duration(lastEnd) > stated+DurationTolerance {
		return 0, ErrDurationMismatch
	}
	return stated, nil
}

// readWebMUint reads an unsigned integer element's value.
func readWebMUint(r io.ReaderAt, size int64, e element) (uint64, error) {
	n := e.end - e.dataStart
	if n < 1 || n > 8 {
		return 0, ErrMalformed
	}
	var buf [8]byte
	if err := readAt(r, size, e.dataStart, buf[8-n:]); err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint64(buf[:]), nil
}

// readWebMFloat reads a 4- or 8-byte float element's value.
func readWebMFloat(r io.ReaderAt, size int64, e element) (float64, error) {
	switch e.end - e.dataStart {
	case 4:
		var buf [4]byte
		if err := readAt(r, size, e.dataStart, buf[:]); err != nil {
			return 0, err
		}
		return float64(math.Float32frombits(binary.BigEndian.Uint32(buf[:]))), nil
	case 8:
		var buf [8]byte
		if err := readAt(r, size, e.dataStart, buf[:]); err != nil {
			return 0, err
		}
		return math.Float64frombits(binary.BigEndian.Uint64(buf[:])), nil
	}
	return 0, ErrMalformed
}

// walkElements calls fn for each known-size child of parent, charging
// budget per element.
func walkElements(r io.ReaderAt, size int64, parent element, limit int, budget *int, fn func(element) error) error {
	off := parent.dataStart
	for i := 0; off < parent.end; i++ {
		*budget--
		if i >= limit || *budget < 0 {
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

// readWebMTracks reads each TrackEntry's number, type and DefaultDuration,
// refusing a TrackTimecodeScale other than 1 (it stretches block times).
func readWebMTracks(r io.ReaderAt, size int64, tracks element) (map[uint64]webmTrack, error) {
	out := map[uint64]webmTrack{}
	budget := maxEBMLElements * maxWebMTracks
	err := walkElements(r, size, tracks, maxWebMTracks*2, &budget, func(te element) error {
		if te.id != ebmlIDTrackEntry {
			return nil
		}
		if len(out) >= maxWebMTracks {
			return ErrMalformed
		}
		var (
			num uint64
			t   webmTrack
		)
		err := walkElements(r, size, te, maxEBMLElements, &budget, func(c element) error {
			var err error
			switch c.id {
			case ebmlIDTrackNumber:
				num, err = readWebMUint(r, size, c)
			case ebmlIDTrackType:
				var typ uint64
				typ, err = readWebMUint(r, size, c)
				t.video = typ == webmTrackTypeVideo
			case ebmlIDDefaultDur:
				t.defaultDuration, err = readWebMUint(r, size, c)
				if err == nil && t.defaultDuration > uint64(MaxDuration) {
					err = ErrMalformed
				}
			case ebmlIDTrackTimeScale:
				var f float64
				if f, err = readWebMFloat(r, size, c); err == nil && f != 1 {
					err = ErrUnsupportedTiming
				}
			}
			return err
		})
		if err != nil {
			return err
		}
		if num == 0 {
			return ErrMalformed
		}
		if _, dup := out[num]; dup {
			return ErrMalformed
		}
		out[num] = t
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, ErrMalformed
	}
	return out, nil
}

// clusterEnd returns a Cluster's latest block end in ns: the Cluster's
// Timecode plus the block's timecode, scaled, plus its BlockDuration or
// its frames x the track's DefaultDuration. Laced video is refused: its
// frames carry no timecodes of their own.
func clusterEnd(r io.ReaderAt, size int64, cl element, scale uint64, tracks map[uint64]webmTrack, budget *int) (uint64, error) {
	var (
		tc     uint64
		haveTC bool
		last   uint64
	)
	// blockEnd reads a SimpleBlock or Block header: the track number (a
	// vint), a signed 16-bit timecode relative to the Cluster's, flags,
	// and with lacing the frame count - 1. blockDur is a BlockDuration in
	// ticks, or 0.
	type block struct {
		rel    int64
		frames uint64
		track  webmTrack
	}
	var pending []block
	readBlock := func(e element) (block, error) {
		num, n, _, err := readVint(r, size, e.dataStart, e.end, false)
		if err != nil {
			return block{}, err
		}
		var h [4]byte // timecode(2), flags, lace count
		if e.end-e.dataStart < int64(n)+3 {
			return block{}, ErrMalformed
		}
		if err := readAt(r, size, e.dataStart+int64(n), h[:3]); err != nil {
			return block{}, err
		}
		t, ok := tracks[num]
		if !ok {
			return block{}, ErrMalformed
		}
		b := block{rel: int64(int16(binary.BigEndian.Uint16(h[:2]))), frames: 1, track: t}
		if h[2]&0x06 != 0 {
			if t.video {
				return block{}, ErrUnsupportedTiming
			}
			if e.end-e.dataStart < int64(n)+4 {
				return block{}, ErrMalformed
			}
			if err := readAt(r, size, e.dataStart+int64(n)+3, h[3:4]); err != nil {
				return block{}, err
			}
			b.frames = uint64(h[3]) + 1
		}
		return b, nil
	}
	end := func(b block, durTicks uint64) error {
		if b.rel < 0 {
			b.rel = 0
		}
		start := tc + uint64(b.rel)
		if start < tc {
			return ErrMalformed
		}
		hi, ns := bits.Mul64(start, scale)
		if hi != 0 {
			return ErrDurationMismatch
		}
		var dur uint64
		if durTicks != 0 {
			h2, d := bits.Mul64(durTicks, scale)
			if h2 != 0 {
				return ErrDurationMismatch
			}
			dur = d
		} else {
			h2, d := bits.Mul64(b.frames, b.track.defaultDuration)
			if h2 != 0 {
				return ErrDurationMismatch
			}
			dur = d
		}
		if ns > math.MaxUint64-dur {
			return ErrDurationMismatch
		}
		last = max(last, ns+dur)
		return nil
	}
	type groupBlock struct {
		b   block
		dur uint64
	}
	var groups []groupBlock
	err := walkElements(r, size, cl, maxClusterChildren, budget, func(e element) error {
		switch e.id {
		case ebmlIDTimecode:
			if haveTC {
				return ErrMalformed
			}
			v, err := readWebMUint(r, size, e)
			if err != nil {
				return err
			}
			tc, haveTC = v, true
		case ebmlIDSimpleBlock:
			b, err := readBlock(e)
			if err != nil {
				return err
			}
			pending = append(pending, b)
		case ebmlIDBlockGroup:
			var (
				gb      groupBlock
				haveBlk bool
			)
			err := walkElements(r, size, e, maxEBMLElements, budget, func(c element) error {
				var err error
				switch c.id {
				case ebmlIDBlock:
					if haveBlk {
						return ErrMalformed
					}
					haveBlk = true
					gb.b, err = readBlock(c)
				case ebmlIDBlockDuration:
					gb.dur, err = readWebMUint(r, size, c)
				}
				return err
			})
			if err != nil {
				return err
			}
			if !haveBlk {
				return ErrMalformed
			}
			groups = append(groups, gb)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if !haveTC {
		return 0, ErrMalformed
	}
	for _, b := range pending {
		if err := end(b, 0); err != nil {
			return 0, err
		}
	}
	for _, g := range groups {
		if err := end(g.b, g.dur); err != nil {
			return 0, err
		}
	}
	return last, nil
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
