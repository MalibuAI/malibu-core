// Package videoprobe identifies an uploaded video clip's container and
// reads its duration from the container metadata, in pure Go (no ffmpeg).
// It accepts MP4 and QuickTime MOV only.
//
// It is built for untrusted input held in memory: every read is a small,
// bounded ReadAt, every loop has an element cap, it never panics or
// allocates in proportion to a size field, and a call stops after
// maxProbeTime (ErrTooComplex). It accepts only:
//
//   - MP4 and QuickTime MOV: an ftyp box at offset 0, a box chain that
//     covers the file exactly, one moov box and a non-empty mdat box
//     (a header without media data is not a clip). The stated duration is
//     the longest of the movie header (mvhd), every track header (tkhd)
//     and every media header (mdhd). Every track must carry a sample
//     table whose time-to-sample entries (stts) cover as many samples as
//     its size table (stsz/stz2), and whose chunks (stsc over stco/co64)
//     hold exactly those samples. The top level holds only ftyp, moov,
//     mdat, free, skip, wide and one XMP uuid. A fragmented file (a moof
//     or mfra box, or moov/mvex) is refused (ErrFragmented): its length
//     lives in the fragments, not in a header.
//
// Headers are written by the uploader, so the stated duration is checked
// against the media's own timing: for an MP4 track, its single edit
// (edts/elst) when it has one, else the sum of its stts sample durations
// plus its widest ctts composition offsets (positive and negative). The
// samples after an edit's start may not outlast the edit either (a
// remux that drops the edit plays them), and the media before it may
// not run past the edit's length by more than PreRollAllowance
// (ErrPreRoll, which wraps ErrDurationMismatch). Each track has one
// sample description. An audio track must be AAC (LC, or HE with SBR
// or PS) or uncompressed PCM, and the length it decodes to (samples per
// frame over the rate in its AudioSpecificConfig or sample entry) may
// not outlast its stts; other audio codecs, whose rate or frame length
// lives in the bitstream, are refused (ErrUnsupportedCodec), as are
// unknown video formats. A clip whose media runs longer
// than it states by more than DurationTolerance is refused
// (ErrDurationMismatch), so the reported duration is never more than
// DurationTolerance short of the media. An edit list that can replay or
// stretch media is refused (ErrUnsupportedTiming), and so is any box a
// demuxer could read as timing outside the checked layout: at the top
// level, or anywhere in moov outside its canonical place
// (ErrUnsupportedStructure, checkTimingPlacement; ErrMetadataBoxName
// when the box name lies in udta or meta, as in a title).
//
// Anything else, including trailing bytes after the last box,
// is refused, so a file cannot pass as a video while also being another
// format.
package videoprobe

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"math/bits"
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
	// ErrPreRoll: an edit starts so far into its media that a remux
	// dropping the edit (to MKV or TS) plays far more than the edit. It
	// wraps ErrDurationMismatch.
	ErrPreRoll = fmt.Errorf("%w: too much media before the edit", ErrDurationMismatch)
	// ErrUnsupportedCodec: a track whose decoded length the probe cannot
	// check from the container: audio other than AAC (LC, HE, HEv2) and
	// uncompressed PCM, or a sample format it does not know.
	ErrUnsupportedCodec = errors.New("videoprobe: a track uses a codec whose length cannot be checked")
	// ErrMetadataBoxName: an ErrUnsupportedStructure whose box type lies
	// in metadata (udta or meta), as in a title holding a box name.
	ErrMetadataBoxName = fmt.Errorf("%w: a box name in metadata", ErrUnsupportedStructure)
	// ErrTooComplex: checking the file took longer than maxProbeTime.
	ErrTooComplex = errors.New("videoprobe: the file took too long to check")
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
	// maxTextRanges bounds the metadata strings the placement scan
	// skips; past it, the rest are scanned like any other bytes.
	maxTextRanges = 1024
	// PreRollAllowance is how far into its media a single edit may start
	// beyond the edit's own length: a stream-copy trim keeps up to one
	// GOP before its cut, which a remux that drops the edit plays.
	PreRollAllowance = 10 * time.Second
)

// maxProbeTime bounds one Probe call; past it, Probe returns
// ErrTooComplex. A variable for tests.
var maxProbeTime = 5 * time.Second

// xmpUUID is the uuid box type of XMP metadata (ISO/IEC 14496-12 and the
// XMP specification), which demuxers skip as opaque.
var xmpUUID = [16]byte{0xBE, 0x7A, 0xCF, 0xCB, 0x97, 0xA9, 0x42, 0xE8, 0x9C, 0x71, 0x99, 0x94, 0x91, 0xE3, 0xAF, 0xAC}

// deadlineReader fails every read after end, so a crafted file cannot
// keep a probe busy: every loop in the probe reads as it goes.
type deadlineReader struct {
	r   io.ReaderAt
	end time.Time
}

var errProbeDeadline = errors.New("videoprobe: deadline")

func (d deadlineReader) ReadAt(p []byte, off int64) (int, error) {
	if time.Now().After(d.end) {
		return 0, errProbeDeadline
	}
	return d.r.ReadAt(p, off)
}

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
		return probeMP4(deadlineReader{r: r, end: time.Now().Add(maxProbeTime)}, size)
	}
	return Info{}, ErrUnknownContainer
}

// readAt reads exactly len(p) bytes at off inside [0, size).
func readAt(r io.ReaderAt, size, off int64, p []byte) error {
	if off < 0 || int64(len(p)) > size || off > size-int64(len(p)) {
		return ErrMalformed
	}
	n, err := r.ReadAt(p, off)
	if n == len(p) {
		return nil
	}
	if errors.Is(err, errProbeDeadline) {
		return ErrTooComplex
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
	haveMdat, haveXMP := false, false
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
		case "uuid":
			// One XMP box (exiftool, Adobe), which ffmpeg skips whatever
			// it holds; any other uuid is refused.
			var u [16]byte
			if haveXMP || b.end-b.bodyStart < 16 {
				return Info{}, ErrUnsupportedStructure
			}
			if err := readAt(r, size, b.bodyStart, u[:]); err != nil {
				return Info{}, err
			}
			if u != xmpUUID {
				return Info{}, ErrUnsupportedStructure
			}
			haveXMP = true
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

// sttsEntryCount returns an stts box's entry count (already checked by
// sttsTicks).
func sttsEntryCount(r io.ReaderAt, size int64, b box) uint64 {
	var h [8]byte
	if readAt(r, size, b.bodyStart, h[:]) != nil {
		return 0
	}
	return uint64(binary.BigEndian.Uint32(h[4:8]))
}

// stcoCount reads the chunk count of a chunk offset box (stco or co64)
// and checks that its entries fill it.
func stcoCount(r io.ReaderAt, size int64, b box) (uint64, error) {
	var h [8]byte // version/flags, entry_count
	if b.end-b.bodyStart < 8 {
		return 0, ErrMalformed
	}
	if err := readAt(r, size, b.bodyStart, h[:]); err != nil {
		return 0, err
	}
	n := int64(binary.BigEndian.Uint32(h[4:8]))
	entry := int64(4)
	if b.typ == "co64" {
		entry = 8
	}
	if h[0] != 0 || b.end-b.bodyStart-8 != n*entry {
		return 0, ErrMalformed
	}
	return uint64(n), nil
}

// stscSamples returns how many samples a sample-to-chunk box (stsc)
// places in chunks chunks. First chunks must start at 1, rise strictly
// and lie within the chunk count.
func stscSamples(r io.ReaderAt, size int64, b box, chunks uint64) (uint64, error) {
	var h [8]byte // version/flags, entry_count
	if b.end-b.bodyStart < 8 {
		return 0, ErrMalformed
	}
	if err := readAt(r, size, b.bodyStart, h[:]); err != nil {
		return 0, err
	}
	n := int64(binary.BigEndian.Uint32(h[4:8]))
	if h[0] != 0 || n > maxSttsEntries || b.end-b.bodyStart-8 != n*12 {
		return 0, ErrMalformed
	}
	if n == 0 {
		if chunks != 0 {
			return 0, ErrMalformed
		}
		return 0, nil
	}
	var (
		buf          [12 * 512]byte
		total        uint64
		prevFirst    uint64
		prevPerChunk uint64
		off          = b.bodyStart + 8
		first        = true
		remain       = n
		addRun       = func(chunksInRun, perChunk uint64) bool {
			p := chunksInRun * perChunk // both < 2^32
			if total > math.MaxUint64-p {
				return false
			}
			total += p
			return true
		}
	)
	for remain > 0 {
		k := min(remain, int64(len(buf)/12))
		if err := readAt(r, size, off, buf[:k*12]); err != nil {
			return 0, err
		}
		for e := int64(0); e < k; e++ {
			fc := uint64(binary.BigEndian.Uint32(buf[e*12:]))
			pc := uint64(binary.BigEndian.Uint32(buf[e*12+4:]))
			switch {
			case first && fc != 1, !first && fc <= prevFirst, fc > chunks:
				return 0, ErrMalformed
			}
			if !first && !addRun(fc-prevFirst, prevPerChunk) {
				return 0, ErrMalformed
			}
			prevFirst, prevPerChunk, first = fc, pc, false
		}
		off += k * 12
		remain -= k
	}
	if !addRun(chunks+1-prevFirst, prevPerChunk) {
		return 0, ErrMalformed
	}
	return total, nil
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
	mediaTime     uint64 // the edit's start, in the media timescale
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
				ed.mediaTime = uint64(mediaTime)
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
	haveStsc, haveStco  bool
	sttsEntries         uint64
	stsd                box
	haveStsd            bool
	stscSamples         uint64
	chunks              uint64
	stsc                box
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
						tt.sttsEntries = sttsEntryCount(r, size, t)
					case "stsd":
						if err := once(&tt.haveStsd); err != nil {
							return err
						}
						tt.stsd = t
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
					case "stsc":
						if err := once(&tt.haveStsc); err != nil {
							return err
						}
						tt.stsc = t // read once the chunk count is known
					case "stco", "co64":
						if err := once(&tt.haveStco); err != nil {
							return err
						}
						tt.chunks, err = stcoCount(r, size, t)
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
		// extraCanonical: type offsets of esds boxes in their sample
		// entries, canonical for the placement scan.
		extraCanonical []int64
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
			// whose timing covers every sample it sizes, and whose chunks
			// hold exactly those samples: ffmpeg reads a PCM track (one
			// stts entry of delta 1) by chunk, from stsc and stco.
			if !tt.haveMdhd || !tt.haveStts || !tt.haveStsz || !tt.haveStsc || !tt.haveStco || !tt.haveStsd || tt.sttsSamples != tt.stszSamples {
				return ErrMalformed
			}
			esds, err := checkSampleEntry(r, size, &tt)
			if err != nil {
				return err
			}
			extraCanonical = append(extraCanonical, esds...)
			n, err := stscSamples(r, size, tt.stsc, tt.chunks)
			if err != nil {
				return err
			}
			if n != tt.stszSamples {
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
	if err := checkTimingPlacement(r, size, moov, extraCanonical); err != nil {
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
			// Samples may precede the edit (a trim's pre-roll, up to
			// PreRollAllowance past the edit's length) but not run far
			// past it: a remux that drops the edit plays them all.
			if tt.edit.mediaTime > 0 {
				pre, ok := ticksToDuration(tt.edit.mediaTime, tt.mediaTS)
				if !ok {
					return 0, ErrPreRoll
				}
				seg, _ := ticksToDuration(tt.edit.segment, movieTS)
				if pre > seg+PreRollAllowance+DurationTolerance {
					return 0, ErrPreRoll
				}
			}
			if tt.cttsMax > math.MaxUint64-tt.sttsTicks {
				return 0, ErrMalformed
			}
			if end := tt.sttsTicks + tt.cttsMax; end > tt.edit.mediaTime {
				tail, ok := ticksToDuration(end-tt.edit.mediaTime, tt.mediaTS)
				if !ok {
					return 0, ErrMalformed
				}
				seg, _ := ticksToDuration(tt.edit.segment, movieTS)
				if tail > seg+DurationTolerance {
					return 0, ErrDurationMismatch
				}
			}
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
//	moov > trak > {tkhd, edts > elst, mdia > {mdhd, minf > stbl > {stsd, stts, ctts, stsz | stz2, stsc, stco | co64}}}
//
// plus the esds of an AAC sample entry (checkSampleEntry)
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
		"stsc": true, "stco": true, "co64": true, "stsd": true, "esds": true,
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
	stbl := map[string]func(box) error{"stts": nil, "ctts": nil, "stsz": nil, "stz2": nil, "stsc": nil, "stco": nil, "co64": nil, "stsd": nil}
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
func checkTimingPlacement(r io.ReaderAt, size int64, moov box, extra []int64) error {
	canonical, err := canonicalTimingBoxes(r, size, moov)
	if err != nil {
		return err
	}
	for _, off := range extra {
		canonical[off] = true
	}
	text, meta := textPayloads(r, size, moov)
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
			if i < 4 {
				continue // the size field would lie before moov's payload
			}
			if v := binary.BigEndian.Uint32(buf[i-4 : i]); v != 0 && v != 1 && v < 8 {
				continue // no demuxer reads a box of this size
			}
			off := from + i
			if canonical[off] || inRanges(text, off) {
				continue
			}
			if inRanges(meta, off) {
				return ErrMetadataBoxName
			}
			return ErrUnsupportedStructure
		}
	}
	return nil
}

// textPayloads returns the byte ranges of metadata text that demuxers
// read as strings, never as boxes: the strings of QuickTime udta atoms
// whose type starts with 0xA9, after their 2-byte length and language
// (ffmpeg 8.1.1 applies nothing hidden there). It looks only in
// moov > udta and moov > trak > udta. iTunes ilst values are not
// skipped: ffmpeg parses some item types (meta) as boxes. A box the walk
// cannot read ends the search in that container, and past maxTextRanges
// nothing more is skipped; what is not skipped is scanned. The ranges
// are in file order and do not overlap. meta holds the udta and meta
// boxes it walked, so that a hit there can be reported as metadata.
func textPayloads(r io.ReaderAt, size int64, moov box) (out, meta [][2]int64) {
	walk := func(parent box, fn func(box)) {
		off := parent.bodyStart
		for i := 0; off < parent.end && i < maxChildBoxes && len(out) < maxTextRanges; i++ {
			b, err := nextAnyBox(r, size, off, parent.end)
			if err != nil {
				return
			}
			fn(b)
			off = b.end
		}
	}
	udta := func(u box) {
		meta = append(meta, [2]int64{u.typeOff, u.end})
		walk(u, func(c box) {
			if c.typ[0] == 0xA9 && c.end-c.bodyStart >= 4 {
				out = append(out, [2]int64{c.bodyStart + 4, c.end})
			}
		})
	}
	walk(moov, func(b box) {
		switch b.typ {
		case "udta":
			udta(b)
		case "meta":
			meta = append(meta, [2]int64{b.typeOff, b.end})
		case "trak":
			walk(b, func(c box) {
				switch c.typ {
				case "udta":
					udta(c)
				case "meta":
					meta = append(meta, [2]int64{c.typeOff, c.end})
				}
			})
		}
	})
	return out, meta
}

// inRanges reports whether a 4-byte type at off lies inside one of the
// sorted, disjoint ranges.
func inRanges(ranges [][2]int64, off int64) bool {
	i, _ := slices.BinarySearchFunc(ranges, off, func(rg [2]int64, off int64) int {
		if rg[1] <= off {
			return -1
		}
		return 1
	})
	return i < len(ranges) && off >= ranges[i][0] && off+4 <= ranges[i][1]
}

// Sample entry formats by what the probe does with them. Video and
// timed-text formats carry their timing in stts alone. AAC and PCM audio
// decode at a rate from the sample entry, checked against stts. Any
// other format (AC-3, E-AC-3, Opus, ALAC, FLAC, MP3, ...) carries its
// rate or frame length in the bitstream, which the probe does not read,
// so a track in it is refused.
var (
	videoFormats = map[string]bool{
		"avc1": true, "avc3": true, "hvc1": true, "hev1": true, "dvh1": true, "dvhe": true, "dva1": true, "dvav": true,
		"mp4v": true, "vp08": true, "vp09": true, "av01": true, "jpeg": true, "mjpa": true, "mjpb": true, "png ": true,
		"apch": true, "apcn": true, "apcs": true, "apco": true, "ap4h": true, "ap4x": true, "s263": true, "h263": true,
	}
	timedFormats = map[string]bool{"tmcd": true, "tx3g": true, "text": true, "c608": true, "c708": true, "wvtt": true, "stpp": true, "mebx": true}
	pcmFormats   = map[string]bool{"twos": true, "sowt": true, "in24": true, "in32": true, "fl32": true, "fl64": true}
)

// aacSampleRates is the MPEG-4 sampling frequency index table.
var aacSampleRates = [13]uint32{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350}

// checkSampleEntry reads a track's single sample description and, for
// audio, checks that the rate it decodes at agrees with its stts: the
// decoded length (samples times samples per frame, over the rate) may
// not run past the track's sample span by more than DurationTolerance.
// It returns the type offsets of the esds boxes it read, which are
// canonical for the placement scan.
func checkSampleEntry(r io.ReaderAt, size int64, tt *trackTiming) ([]int64, error) {
	var h [16]byte // version/flags, entry_count, first entry size and format
	if tt.stsd.end-tt.stsd.bodyStart < 16 {
		return nil, ErrMalformed
	}
	if err := readAt(r, size, tt.stsd.bodyStart, h[:]); err != nil {
		return nil, err
	}
	// One entry, stsd version 0: ffmpeg's reading of the audio fields
	// depends on the stsd version.
	if h[0] != 0 || binary.BigEndian.Uint32(h[4:8]) != 1 {
		return nil, ErrUnsupportedCodec
	}
	entry, err := nextAnyBox(r, size, tt.stsd.bodyStart+8, tt.stsd.end)
	if err != nil || entry.end != tt.stsd.end {
		return nil, ErrMalformed
	}
	format := string(entry.typ[:])
	switch {
	case videoFormats[format]:
		return videoEsds(r, size, entry), nil
	case timedFormats[format]:
		return nil, nil
	case format == "mp4a":
		return checkAAC(r, size, tt, entry)
	case pcmFormats[format]:
		return nil, checkPCM(r, size, tt, entry)
	}
	return nil, ErrUnsupportedCodec
}

// videoEsds returns the type offset of the esds in a video sample entry
// (MPEG-4 Part 2 keeps its decoder configuration there), or nothing if
// the entry has none or its extension boxes do not parse.
func videoEsds(r io.ReaderAt, size int64, entry box) []int64 {
	var out []int64
	off := entry.bodyStart + 78 // the visual sample entry fields
	for i := 0; off < entry.end && i < maxChildBoxes; i++ {
		b, err := nextAnyBox(r, size, off, entry.end)
		if err != nil {
			return nil
		}
		if b.typ == "esds" {
			out = append(out, b.typeOff)
		}
		off = b.end
	}
	if len(out) > 1 {
		return nil
	}
	return out
}

// audioEntry reads a sound sample entry's version, 16.16 rate and where
// its extension boxes start.
func audioEntry(r io.ReaderAt, size int64, entry box) (version uint16, rate uint32, spf uint32, ext int64, err error) {
	var a [32]byte // reserved+dref (8), version .. rate (20), v1 samples per packet (4)
	if entry.end-entry.bodyStart < 28 {
		return 0, 0, 0, 0, ErrMalformed
	}
	n := min(int64(len(a)), entry.end-entry.bodyStart)
	if err := readAt(r, size, entry.bodyStart, a[:n]); err != nil {
		return 0, 0, 0, 0, err
	}
	version = binary.BigEndian.Uint16(a[8:10])
	rate = binary.BigEndian.Uint32(a[24:28]) >> 16
	ext = entry.bodyStart + 28
	switch version {
	case 0:
	case 1:
		ext += 16
		if n >= 32 {
			spf = binary.BigEndian.Uint32(a[28:32])
		}
	case 2:
		ext += 36
	default:
		return 0, 0, 0, 0, ErrUnsupportedCodec
	}
	if ext > entry.end {
		return 0, 0, 0, 0, ErrMalformed
	}
	return version, rate, spf, ext, nil
}

// trackSpan is a track's sample span in its own timescale: stts plus the
// widest composition offsets.
func trackSpan(tt *trackTiming) (time.Duration, error) {
	if tt.cttsMax > math.MaxUint64-tt.sttsTicks {
		return 0, ErrMalformed
	}
	t := tt.sttsTicks + tt.cttsMax
	if t == 0 {
		return 0, nil
	}
	d, ok := ticksToDuration(t, tt.mediaTS)
	if !ok {
		return 0, ErrMalformed
	}
	return d, nil
}

// checkDecodedLength refuses a track whose decoded length (samples
// frames of perFrame samples at rate per second) runs past its sample
// span.
func checkDecodedLength(tt *trackTiming, perFrame, rate uint64) error {
	if rate == 0 {
		return ErrUnsupportedCodec
	}
	hi, lo := bits.Mul64(tt.sttsSamples, perFrame)
	if hi != 0 {
		return ErrMalformed
	}
	span, err := trackSpan(tt)
	if err != nil {
		return err
	}
	if lo == 0 {
		return nil
	}
	decoded, ok := ticksToDuration(lo, rate)
	if !ok {
		return ErrDurationMismatch
	}
	if decoded > span+DurationTolerance {
		return ErrDurationMismatch
	}
	return nil
}

// checkPCM checks uncompressed PCM: ffmpeg decodes one sample per stts
// sample at the sample entry's rate. Only a version 0 or 1 entry of one
// sample per packet is accepted (a version 2 entry's rate is read only
// in some files).
func checkPCM(r io.ReaderAt, size int64, tt *trackTiming, entry box) error {
	version, rate, spf, _, err := audioEntry(r, size, entry)
	if err != nil {
		return err
	}
	// ffmpeg reads PCM chunk by chunk only when stts is one entry of
	// delta 1; otherwise each stsz sample is a packet of any length.
	if version == 2 || spf > 1 || tt.sttsEntries != 1 || tt.sttsTicks != tt.sttsSamples {
		return ErrUnsupportedCodec
	}
	return checkDecodedLength(tt, 1, uint64(rate))
}

// checkAAC finds the single esds of an mp4a sample entry (directly in
// it, or in its QuickTime wave box) and checks its AudioSpecificConfig:
// AAC Main, LC, SSR or LTP, optionally wrapped in SBR or PS, decodes
// 1024 (or 960) samples a frame at the core rate, however SBR is
// signalled.
func checkAAC(r io.ReaderAt, size int64, tt *trackTiming, entry box) ([]int64, error) {
	_, _, _, ext, err := audioEntry(r, size, entry)
	if err != nil {
		return nil, err
	}
	var esds []box
	walk := func(parent box, start int64, fn func(box)) error {
		off := start
		for i := 0; off < parent.end; i++ {
			if i >= maxChildBoxes {
				return ErrMalformed
			}
			b, err := nextAnyBox(r, size, off, parent.end)
			if err != nil {
				return err
			}
			fn(b)
			off = b.end
		}
		return nil
	}
	var inner error
	err = walk(entry, ext, func(b box) {
		switch b.typ {
		case "esds":
			esds = append(esds, b)
		case "wave":
			if e := walk(b, b.bodyStart, func(c box) {
				if c.typ == "esds" {
					esds = append(esds, c)
				}
			}); e != nil {
				inner = e
			}
		}
	})
	if err == nil {
		err = inner
	}
	if err != nil {
		return nil, err
	}
	if len(esds) != 1 {
		return nil, ErrUnsupportedCodec
	}
	core, frame, err := readAACConfig(r, size, esds[0])
	if err != nil {
		return nil, err
	}
	if err := checkDecodedLength(tt, frame, uint64(core)); err != nil {
		return nil, err
	}
	return []int64{esds[0].typeOff}, nil
}

// readAACConfig parses an esds box down to its AudioSpecificConfig and
// returns the core sampling rate and samples per frame.
func readAACConfig(r io.ReaderAt, size int64, esds box) (core uint32, frame uint64, err error) {
	n := esds.end - esds.bodyStart
	if n < 4 || n > 512 {
		return 0, 0, ErrUnsupportedCodec
	}
	var buf [512]byte
	b := buf[:n]
	if err := readAt(r, size, esds.bodyStart, b); err != nil {
		return 0, 0, err
	}
	p := 4 // version and flags
	descr := func(want byte) (int, bool) {
		if p >= len(b) || b[p] != want {
			return 0, false
		}
		p++
		l := 0
		for i := 0; i < 4; i++ {
			if p >= len(b) {
				return 0, false
			}
			c := b[p]
			p++
			l = l<<7 | int(c&0x7f)
			if c&0x80 == 0 {
				break
			}
		}
		if l > len(b)-p {
			return 0, false
		}
		return l, true
	}
	if _, ok := descr(3); !ok || p+3 > len(b) {
		return 0, 0, ErrUnsupportedCodec
	}
	flags := b[p+2]
	p += 3
	if flags&0x80 != 0 {
		p += 2
	}
	if flags&0x40 != 0 {
		if p >= len(b) {
			return 0, 0, ErrUnsupportedCodec
		}
		p += 1 + int(b[p])
	}
	if flags&0x20 != 0 {
		p += 2
	}
	if _, ok := descr(4); !ok || p+13 > len(b) {
		return 0, 0, ErrUnsupportedCodec
	}
	switch b[p] { // objectTypeIndication: MPEG-4 audio or MPEG-2 AAC
	case 0x40, 0x66, 0x67, 0x68:
	default:
		return 0, 0, ErrUnsupportedCodec
	}
	p += 13
	l, ok := descr(5)
	if !ok || l < 2 {
		return 0, 0, ErrUnsupportedCodec
	}
	br := bitReader{b: b[p : p+l]}
	objectType := func() uint32 {
		t := br.read(5)
		if t == 31 {
			t = 32 + br.read(6)
		}
		return t
	}
	rate := func() uint32 {
		i := br.read(4)
		if i == 15 {
			return br.read(24)
		}
		if int(i) < len(aacSampleRates) {
			return aacSampleRates[i]
		}
		return 0
	}
	aot := objectType()
	core = rate()
	br.read(4) // channel configuration
	if aot == 5 || aot == 29 {
		rate() // the SBR output rate: twice the core rate's frame
		aot = objectType()
	}
	if aot < 1 || aot > 4 || core == 0 {
		return 0, 0, ErrUnsupportedCodec
	}
	frame = 1024
	if br.read(1) == 1 {
		frame = 960
	}
	if br.err {
		return 0, 0, ErrUnsupportedCodec
	}
	return core, frame, nil
}

// bitReader reads big-endian bit fields; past the end it sets err.
type bitReader struct {
	b   []byte
	pos int
	err bool
}

func (br *bitReader) read(n int) uint32 {
	var v uint32
	for i := 0; i < n; i++ {
		if br.pos >= len(br.b)*8 {
			br.err = true
			return 0
		}
		v = v<<1 | uint32(br.b[br.pos/8]>>(7-br.pos%8)&1)
		br.pos++
	}
	return v
}
