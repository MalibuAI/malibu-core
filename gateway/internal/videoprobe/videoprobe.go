// Package videoprobe identifies an uploaded video clip's container and
// reads its duration from the container metadata, in pure Go (no ffmpeg).
// It accepts MP4 and QuickTime MOV only.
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
//
// Headers are written by the uploader, so the stated duration is checked
// against the media's own timing: for an MP4 track, its single edit
// (edts/elst) when it has one, else the sum of its stts sample durations
// plus its widest ctts composition offsets (positive and negative). A
// clip whose media runs longer than
// it states by more than DurationTolerance is refused
// (ErrDurationMismatch), so the reported duration is never more than
// DurationTolerance short of the media. An edit list that can replay or
// stretch media is refused (ErrUnsupportedTiming), and so is any box a
// demuxer could read as timing outside the checked layout: at the top
// level, or anywhere in moov outside its canonical place
// (ErrUnsupportedStructure, checkTimingPlacement).
//
// Anything else, including trailing bytes after the last box,
// is refused, so a file cannot pass as a video while also being another
// format.
package videoprobe

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"slices"
	"time"
)

// Content types reported for accepted clips.
const (
	ContentTypeMP4       = "video/mp4"
	ContentTypeQuickTime = "video/quicktime"
)

// Containers reported for accepted clips.
const (
	ContainerMP4 = "mp4"
	ContainerMOV = "mov"
)

// MaxDuration is the longest duration Probe reports; a longer stated
// duration is treated as malformed.
const MaxDuration = 24 * time.Hour

// DurationTolerance is how far the media's own timing may run past the
// stated duration (rounding, a last frame's length, audio priming) before
// the clip is refused with ErrDurationMismatch.
const DurationTolerance = 500 * time.Millisecond

var (
	// ErrUnknownContainer: the bytes are not an MP4 or MOV file.
	ErrUnknownContainer = errors.New("videoprobe: not an MP4 or MOV file")
	// ErrMalformed: the container is recognized but its structure is
	// invalid, truncated or out of bounds.
	ErrMalformed = errors.New("videoprobe: malformed video container")
	// ErrNoDuration: the container states no usable duration.
	ErrNoDuration = errors.New("videoprobe: video container states no duration")
	// ErrFragmented: a fragmented MP4, whose length is only in its
	// fragments.
	ErrFragmented = errors.New("videoprobe: fragmented MP4 is not supported")
	// ErrDurationMismatch: the media's own timing runs past the stated
	// duration by more than DurationTolerance.
	ErrDurationMismatch = errors.New("videoprobe: media runs longer than the stated duration")
	// ErrUnsupportedTiming: an edit list the probe does not measure and
	// that would replay or stretch playback: anything but one rate-1
	// edit after an optional empty lead-in.
	ErrUnsupportedTiming = errors.New("videoprobe: unsupported edit list")
	// ErrUnsupportedStructure: a box outside the layout the probe checks,
	// which a demuxer could read as timing or a second movie: a top-level
	// box other than ftyp, moov, mdat, free, skip and wide (or a free box
	// that opens with a movie box), or a timing, fragment or compressed
	// movie box anywhere in moov outside its canonical place.
	ErrUnsupportedStructure = errors.New("videoprobe: unsupported MP4 structure (a box outside the standard layout)")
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
	// maxSttsEntries bounds one track's time-to-sample table (8 bytes an
	// entry); a variable-frame-rate 15 s clip needs a few thousand.
	maxSttsEntries = 1 << 18
	// maxEditEntries: an empty lead-in plus one edit.
	maxEditEntries = 2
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

// nextBox reads the box header at off, which must lie inside [off, limit),
// and requires a printable type.
func nextBox(r io.ReaderAt, size, off, limit int64) (box, error) {
	b, err := nextAnyBox(r, size, off, limit)
	if err != nil {
		return box{}, err
	}
	for i := 0; i < 4; i++ {
		if c := b.typ[i]; c < 0x20 || c > 0x7e {
			return box{}, ErrMalformed
		}
	}
	return b, nil
}

// nextAnyBox is nextBox for metadata, whose types may hold any byte
// (QuickTime and iTunes tags start with 0xA9).
func nextAnyBox(r io.ReaderAt, size, off, limit int64) (box, error) {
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
		// Only these boxes may sit at the top level: a demuxer applies a
		// top-level trak, udta (holding fragments), cmov or hoov to the
		// movie.
		switch b.typ {
		case "ftyp":
		case "moof", "mfra":
			return Info{}, ErrFragmented
		case "mdat":
			if b.end > b.bodyStart {
				haveMdat = true
			}
		case "moov":
			if moov != nil {
				return Info{}, ErrMalformed
			}
			bb := b
			moov = &bb
		case "free", "skip", "wide":
			// ffmpeg reads a movie hidden in a free box.
			if err := checkFreeBox(r, size, b); err != nil {
				return Info{}, err
			}
		default:
			return Info{}, ErrUnsupportedStructure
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
		case "mvex":
			return ErrFragmented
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
// or a sample entry's extensions to the current track), clamp an
// oversized child to its parent instead of skipping it, and inflate a
// compressed moov (cmov). So the probe refuses every timing box outside
// its canonical place:
//
//	moov > mvhd
//	moov > trak > {tkhd, edts > elst, mdia > {mdhd, minf > stbl > {stts, ctts, stsz | stz2}}}
//
// and every fragment or compressed-movie box in moov, with
// ErrUnsupportedStructure. Boxes can hide in payloads the probe does not
// parse (sample entries, metadata), so moov's payload is scanned byte by
// byte: an occurrence of one of placementTypes whose size field is 0, 1
// or at least 8 (a box a demuxer would read) is refused unless it is a
// canonical box or lies in metadata text (textPayloads).
var (
	placementTypes = map[string]bool{
		"mvhd": true, "trak": true, "tkhd": true, "edts": true, "elst": true, "mdia": true, "mdhd": true,
		"minf": true, "stbl": true, "stts": true, "ctts": true, "stsz": true, "stz2": true, "moov": true,
		"mvex": true, "moof": true, "traf": true, "trun": true, "tfdt": true, "sidx": true, "mfra": true,
		"trex": true, "tfhd": true, "mehd": true, "hoov": true, "cmov": true, "rmra": true,
	}
	// placementSorted holds placementTypes as big-endian words, sorted.
	placementSorted = func() (w []uint32) {
		for t := range placementTypes {
			w = append(w, binary.BigEndian.Uint32([]byte(t)))
		}
		slices.Sort(w)
		return w
	}()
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

// isPlacementType reports whether the big-endian word v is one of
// placementTypes.
func isPlacementType(v uint32) bool {
	_, ok := slices.BinarySearch(placementSorted, v)
	return ok
}

// checkFreeBox refuses a top-level free, skip or wide box whose payload
// opens with a movie box (ffmpeg reads a moov hidden there).
func checkFreeBox(r io.ReaderAt, size int64, b box) error {
	if b.end-b.bodyStart < 8 {
		return nil
	}
	var h [8]byte
	if err := readAt(r, size, b.bodyStart, h[:]); err != nil {
		return err
	}
	if placementTypes[string(h[4:8])] {
		return ErrUnsupportedStructure
	}
	return nil
}

// checkTimingPlacement scans moov's payload for timing box types outside
// their canonical places (see placementTypes), skipping only the text
// payloads of metadata atoms (textPayloads), which demuxers read as
// strings.
func checkTimingPlacement(r io.ReaderAt, size int64, moov box) error {
	canonical, err := canonicalTimingBoxes(r, size, moov)
	if err != nil {
		return err
	}
	text := textPayloads(r, size, moov)
	const block = 64 << 10
	// buf holds 4 bytes before the block (a type's size field) and 3
	// after (a type that straddles the block's end).
	var buf [4 + block + 3]byte
	for base := moov.bodyStart; base < moov.end; base += block {
		from := max(base-4, moov.bodyStart)
		n := min(base+block+3, moov.end) - from
		if err := readAt(r, size, from, buf[:n]); err != nil {
			return err
		}
		lead := base - from // 0 for the first block, else 4
		for i := lead; i+4 <= n && i < lead+block; i++ {
			if !placementFirst[buf[i]] || !isPlacementType(binary.BigEndian.Uint32(buf[i:i+4])) {
				continue
			}
			off := from + i
			if i < 4 || canonical[off] || inRanges(text, off) {
				continue // i < 4: the size field would lie before moov's payload
			}
			if v := binary.BigEndian.Uint32(buf[i-4 : i]); v != 0 && v != 1 && v < 8 {
				continue // no demuxer reads a box of this size
			}
			return ErrUnsupportedStructure
		}
	}
	return nil
}

// textPayloads returns the byte ranges of metadata text that demuxers
// read as strings, never as boxes: the value of each data atom under
// udta > meta > ilst > item, and the strings of QuickTime udta atoms
// whose type starts with 0xA9 (after their 2-byte length and language).
// It looks only in moov > udta and moov > trak > udta, and only where
// its walk and a demuxer's must agree on every box boundary; a box it
// cannot walk ends the search in that container, so the ranges it
// misses are simply scanned.
func textPayloads(r io.ReaderAt, size int64, moov box) [][2]int64 {
	var out [][2]int64
	walk := func(parent box, start int64, fn func(box) bool) {
		off := start
		for i := 0; off < parent.end && i < maxChildBoxes; i++ {
			b, err := nextAnyBox(r, size, off, parent.end)
			if err != nil || !fn(b) {
				return
			}
			off = b.end
		}
	}
	udta := func(u box) {
		walk(u, u.bodyStart, func(c box) bool {
			switch {
			case c.typ[0] == 0xA9 && c.end-c.bodyStart >= 4:
				out = append(out, [2]int64{c.bodyStart + 4, c.end})
			case c.typ == "meta":
				// An ISO meta (version and flags 0) whose first child is
				// hdlr: ffmpeg finds hdlr at the same offset.
				var h [12]byte
				if c.end-c.bodyStart < 12 || readAt(r, size, c.bodyStart, h[:]) != nil ||
					binary.BigEndian.Uint32(h[0:4]) != 0 || string(h[8:12]) != "hdlr" {
					return true
				}
				walk(c, c.bodyStart+4, func(m box) bool {
					if m.typ == "ilst" {
						walk(m, m.bodyStart, func(item box) bool {
							walk(item, item.bodyStart, func(d box) bool {
								if d.typ == "data" && d.end-d.bodyStart >= 8 {
									out = append(out, [2]int64{d.bodyStart + 8, d.end})
								}
								return true
							})
							return true
						})
					}
					return true
				})
			}
			return true
		})
	}
	walk(moov, moov.bodyStart, func(b box) bool {
		switch b.typ {
		case "udta":
			udta(b)
		case "trak":
			walk(b, b.bodyStart, func(c box) bool {
				if c.typ == "udta" {
					udta(c)
				}
				return true
			})
		}
		return true
	})
	return out
}

// inRanges reports whether a 4-byte type at off lies inside one range.
func inRanges(ranges [][2]int64, off int64) bool {
	for _, rg := range ranges {
		if off >= rg[0] && off+4 <= rg[1] {
			return true
		}
	}
	return false
}
