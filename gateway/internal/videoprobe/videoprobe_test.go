package videoprobe

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// ---- MP4 builders -----------------------------------------------------------

func mp4Box(typ string, payload ...[]byte) []byte {
	body := bytes.Join(payload, nil)
	out := make([]byte, 8, 8+len(body))
	binary.BigEndian.PutUint32(out[0:4], uint32(8+len(body)))
	copy(out[4:8], typ)
	return append(out, body...)
}

func mp4LargeBox(typ string, payload []byte) []byte {
	out := make([]byte, 16, 16+len(payload))
	binary.BigEndian.PutUint32(out[0:4], 1)
	copy(out[4:8], typ)
	binary.BigEndian.PutUint64(out[8:16], uint64(16+len(payload)))
	return append(out, payload...)
}

func ftyp(brand string) []byte {
	return mp4Box("ftyp", []byte(brand), []byte{0, 0, 2, 0}, []byte(brand), []byte("mp41"))
}

func u32(v uint32) []byte { b := make([]byte, 4); binary.BigEndian.PutUint32(b, v); return b }
func u64(v uint64) []byte { b := make([]byte, 8); binary.BigEndian.PutUint64(b, v); return b }

func mvhd0(timescale, duration uint32) []byte {
	return mp4Box("mvhd", []byte{0, 0, 0, 0}, u32(0), u32(0), u32(timescale), u32(duration), make([]byte, 80))
}

func mvhd1(timescale uint32, duration uint64) []byte {
	return mp4Box("mvhd", []byte{1, 0, 0, 0}, u64(0), u64(0), u32(timescale), u64(duration), make([]byte, 80))
}

func tkhd0(duration uint32) []byte {
	return mp4Box("tkhd", []byte{0, 0, 0, 3}, u32(0), u32(0), u32(1), u32(0), u32(duration), make([]byte, 60))
}

func mdhd0(timescale, duration uint32) []byte {
	return mp4Box("mdhd", []byte{0, 0, 0, 0}, u32(0), u32(0), u32(timescale), u32(duration), make([]byte, 4))
}

func trak(parts ...[]byte) []byte { return mp4Box("trak", parts...) }

func mdat(n int) []byte { return mp4Box("mdat", make([]byte, n)) }

// stts is a time-to-sample table of (count, delta) pairs.
func stts(pairs ...uint32) []byte {
	body := [][]byte{{0, 0, 0, 0}, u32(uint32(len(pairs) / 2))}
	for _, v := range pairs {
		body = append(body, u32(v))
	}
	return mp4Box("stts", body...)
}

func stsz(count uint32) []byte { return mp4Box("stsz", []byte{0, 0, 0, 0}, u32(0), u32(count)) }

// videoStsd is a sample description with one (empty) avc1 entry.
func videoStsd() []byte { return mp4Box("stsd", u32(0), u32(1), mp4Box("avc1", make([]byte, 78))) }

// chunks is a video stsd, and an stsc and stco placing n samples in one
// chunk (none when n is 0).
func chunks(n uint32) []byte {
	if n == 0 {
		return bytes.Join([][]byte{videoStsd(), mp4Box("stsc", u32(0), u32(0)), mp4Box("stco", u32(0), u32(0))}, nil)
	}
	return bytes.Join([][]byte{videoStsd(), mp4Box("stsc", u32(0), u32(1), u32(1), u32(n), u32(1)), mp4Box("stco", u32(0), u32(1), u32(0))}, nil)
}

// stbl is a sample table whose stts holds (count, delta) pairs and whose
// stsz sizes exactly those samples, all in one chunk.
func stbl(pairs ...uint32) []byte {
	var n uint32
	for i := 0; i+1 < len(pairs); i += 2 {
		n += pairs[i]
	}
	return mp4Box("stbl", stts(pairs...), stsz(n), chunks(n))
}

// mdia is a media box: mdhd at timescale ts, then a sample table.
func mdia(ts, dur uint32, table []byte) []byte {
	return mp4Box("mdia", mdhd0(ts, dur), hdlr("vide"), mp4Box("minf", table))
}

// hdlr is a handler box of the given type.
func hdlr(typ string) []byte { return mp4Box("hdlr", u32(0), u32(0), []byte(typ), make([]byte, 13)) }

// track is a complete trak of ms milliseconds: tkhd, mdhd at 1000 ticks
// per second and one sample of ms ticks.
func track(ms uint32) []byte { return trak(tkhd0(ms), mdia(1000, ms, stbl(1, ms))) }

// moov is a moov box with mvhd (1000 ticks per second) and one track of
// the same length.
func moov(ms uint32) []byte { return mp4Box("moov", mvhd0(1000, ms), track(ms)) }

// mp4File is ftyp + moov + mdat.
func mp4File(ms uint32) []byte {
	return bytes.Join([][]byte{ftyp("isom"), moov(ms), mdat(64)}, nil)
}

func probe(b []byte) (Info, error) { return Probe(bytes.NewReader(b), int64(len(b))) }

func TestProbeMP4(t *testing.T) {
	cases := []struct {
		name string
		file []byte
		want Info
	}{
		{"moov first", mp4File(5200), Info{ContainerMP4, ContentTypeMP4, 5200 * time.Millisecond}},
		{"moov at end", bytes.Join([][]byte{ftyp("isom"), mdat(256), moov(7000)}, nil),
			Info{ContainerMP4, ContentTypeMP4, 7 * time.Second}},
		{"mvhd v1", bytes.Join([][]byte{ftyp("mp42"), mp4Box("moov", mvhd1(90000, 90000*15/2), track(7500)), mdat(8)}, nil),
			Info{ContainerMP4, ContentTypeMP4, 7500 * time.Millisecond}},
		{"quicktime brand", bytes.Join([][]byte{ftyp("qt  "), mp4Box("moov", mvhd0(600, 1800), trak(tkhd0(1800), mdia(1000, 3000, stbl(1, 3000)))), mdat(8)}, nil),
			Info{ContainerMOV, ContentTypeQuickTime, 3 * time.Second}},
		{"64-bit mdat", bytes.Join([][]byte{ftyp("isom"), moov(2000), mp4LargeBox("mdat", make([]byte, 40))}, nil),
			Info{ContainerMP4, ContentTypeMP4, 2 * time.Second}},
		{"size-0 last box", append(bytes.Join([][]byte{ftyp("isom"), moov(3000)}, nil),
			append([]byte{0, 0, 0, 0, 'm', 'd', 'a', 't'}, make([]byte, 20)...)...),
			Info{ContainerMP4, ContentTypeMP4, 3 * time.Second}},
		{"track longer than movie", bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 2000), track(45000)), mdat(8)}, nil),
			Info{ContainerMP4, ContentTypeMP4, 45 * time.Second}},
		{"media longer than movie", bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 2000),
			trak(tkhd0(2000), mdia(48000, 48000*30, stbl(1, 48000*30)))), mdat(8)}, nil),
			Info{ContainerMP4, ContentTypeMP4, 30 * time.Second}},
		// 30 fps video and a second track at 48 kHz whose samples
		// run 0.3 s past the headers: within DurationTolerance, so the
		// stated 5 s is reported.
		{"samples within tolerance", bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 5000),
			trak(tkhd0(5000), mdia(30000, 150000, stbl(150, 1000))),
			trak(tkhd0(5000), mdia(48000, 240000, stbl(248, 1024, 1, 448)))), mdat(8)}, nil),
			Info{ContainerMP4, ContentTypeMP4, 5 * time.Second}},
		{"samples but no header durations", bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 0), trak(tkhd0(0), mdia(1000, 0, stbl(4, 1000)))), mdat(8)}, nil),
			Info{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := probe(tc.file)
			if tc.want == (Info{}) {
				if !errors.Is(err, ErrNoDuration) {
					t.Fatalf("Probe = %+v, %v; want ErrNoDuration", got, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Probe: %v", err)
			}
			if got != tc.want {
				t.Fatalf("Probe = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// Headers are the uploader's word; the media's own timing must agree.
func TestProbeMP4MediaLongerThanStated(t *testing.T) {
	// Headers say 2 s; the sample table holds 45 s (1350 frames of 1/30 s).
	long := bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 2000),
		trak(tkhd0(2000), mdia(30000, 60000, stbl(1350, 1000)))), mdat(1024)}, nil)
	if got, err := probe(long); !errors.Is(err, ErrDurationMismatch) {
		t.Fatalf("stts 45 s under a 2 s header = %+v, %v; want ErrDurationMismatch", got, err)
	}
	// A short track cannot hide a long second track.
	audio := bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 2000), track(2000),
		trak(tkhd0(2000), mdia(48000, 96000, stbl(700, 1024)))), mdat(1024)}, nil)
	if _, err := probe(audio); !errors.Is(err, ErrDurationMismatch) {
		t.Fatalf("15 s second-track samples under 2 s headers: %v, want ErrDurationMismatch", err)
	}
	// Just past the tolerance is refused; at it is accepted.
	at := func(ms uint32) []byte {
		return bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 2000), trak(tkhd0(2000), mdia(1000, 2000, stbl(1, ms)))), mdat(8)}, nil)
	}
	if got, err := probe(at(2500)); err != nil || got.Duration != 2*time.Second {
		t.Fatalf("samples 0.5 s past = %+v, %v; want 2 s", got, err)
	}
	if _, err := probe(at(2501)); !errors.Is(err, ErrDurationMismatch) {
		t.Fatalf("samples 0.501 s past: %v, want ErrDurationMismatch", err)
	}
}

func TestProbeMP4Fragmented(t *testing.T) {
	mehd := mp4Box("mvex", mp4Box("mehd", []byte{0, 0, 0, 0}, u32(45000)))
	moof := mp4Box("moof", mp4Box("mfhd", make([]byte, 8)))
	for name, file := range map[string][]byte{
		"mvhd 2 s, mehd 45 s, fragments": bytes.Join([][]byte{ftyp("iso6"), mp4Box("moov", mvhd0(1000, 2000), track(2000), mehd), moof, mdat(1024)}, nil),
		"mvhd 0, mehd":                   bytes.Join([][]byte{ftyp("iso6"), mp4Box("moov", mvhd0(1000, 0), track(0), mehd), moof, mdat(8)}, nil),
		"fragments without mvex":         bytes.Join([][]byte{ftyp("iso6"), moov(2000), moof, mdat(1024), moof, mdat(1024)}, nil),
		"mvex without fragments":         bytes.Join([][]byte{ftyp("iso6"), mp4Box("moov", mvhd0(1000, 2000), track(2000), mehd), mdat(8)}, nil),
		"mfra":                           bytes.Join([][]byte{ftyp("iso6"), moov(2000), mdat(8), mp4Box("mfra", make([]byte, 8))}, nil),
	} {
		if got, err := probe(file); !errors.Is(err, ErrFragmented) {
			t.Fatalf("%s = %+v, %v; want ErrFragmented", name, got, err)
		}
	}
}

func TestProbeMP4Refusals(t *testing.T) {
	good := mp4File(5000)
	withTrak := func(tr []byte) []byte {
		return bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 5000), tr), mdat(8)}, nil)
	}
	cases := []struct {
		name string
		file []byte
		want error
	}{
		{"no durations", bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 0), trak(tkhd0(0), mdia(1000, 0, stbl()))), mdat(8)}, nil), ErrNoDuration},
		{"unknown mvhd duration", bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, math.MaxUint32), trak(tkhd0(0), mdia(1000, 0, stbl()))), mdat(8)}, nil), ErrNoDuration},
		{"timescale 0", bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(0, 5000), track(5000)), mdat(8)}, nil), ErrMalformed},
		{"mdhd timescale 0", withTrak(trak(tkhd0(5000), mdia(0, 5, stbl(1, 5)))), ErrMalformed},
		{"longer than a day", bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd1(1, 90000), track(5000)), mdat(8)}, nil), ErrMalformed},
		// 2^64/1e9 rounded up: secs*1e9 would wrap to about 0.29 s.
		{"duration that wraps", bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd1(1, 18446744074), trak(tkhd0(0), mdia(1000, 0, stbl()))), mdat(8)}, nil), ErrMalformed},
		{"no tracks", bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 5000)), mdat(8)}, nil), ErrMalformed},
		{"track without stts", withTrak(trak(tkhd0(5000), mdia(1000, 5000, mp4Box("stbl", stsz(0), chunks(0))))), ErrMalformed},
		{"track without stsz", withTrak(trak(tkhd0(5000), mdia(1000, 5000, mp4Box("stbl", stts(1, 5000), chunks(1))))), ErrMalformed},
		{"track without mdhd", withTrak(trak(tkhd0(5000), mp4Box("mdia", mp4Box("minf", stbl(1, 5000))))), ErrMalformed},
		{"stts covers fewer samples than stsz", withTrak(trak(tkhd0(5000), mdia(1000, 5000, mp4Box("stbl", stts(1, 5000), stsz(500), chunks(500))))), ErrMalformed},
		{"stts entry count past the box", withTrak(trak(tkhd0(5000), mdia(1000, 5000, mp4Box("stbl", mp4Box("stts", []byte{0, 0, 0, 0}, u32(9), u32(1), u32(5000)), stsz(1), chunks(1))))), ErrMalformed},
		{"stts entries past its count", withTrak(trak(tkhd0(5000), mdia(1000, 5000, mp4Box("stbl", mp4Box("stts", []byte{0, 0, 0, 0}, u32(0), u32(1), u32(5000)), stsz(0), chunks(0))))), ErrMalformed},
		{"two stts", withTrak(trak(tkhd0(5000), mdia(1000, 5000, mp4Box("stbl", stts(1, 5000), stts(1, 1), stsz(1), chunks(1))))), ErrMalformed},
		{"two mdhd", withTrak(trak(tkhd0(5000), mp4Box("mdia", mdhd0(1000, 5000), mdhd0(1000, 5000), mp4Box("minf", stbl(1, 5000))))), ErrMalformed},
		{"two mdia", withTrak(trak(tkhd0(5000), mdia(1000, 5000, stbl(1, 5000)), mdia(1000, 5000, stbl(1, 5000)))), ErrMalformed},
		{"too many tracks", func() []byte {
			parts := [][]byte{mvhd0(1000, 5000)}
			for i := 0; i <= maxTracks; i++ {
				parts = append(parts, track(5000))
			}
			return bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", parts...), mdat(8)}, nil)
		}(), ErrMalformed},
		{"trailing bytes", append(append([]byte{}, good...), 'x', 'y', 'z'), ErrMalformed},
		{"no moov", bytes.Join([][]byte{ftyp("isom"), mdat(8)}, nil), ErrMalformed},
		{"two moov", bytes.Join([][]byte{ftyp("isom"), moov(5000), moov(5000), mdat(8)}, nil), ErrMalformed},
		{"no mdat", bytes.Join([][]byte{ftyp("isom"), moov(5000)}, nil), ErrMalformed},
		{"empty mdat", bytes.Join([][]byte{ftyp("isom"), moov(5000), mp4Box("mdat")}, nil), ErrMalformed},
		{"no mvhd", bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", track(5000)), mdat(8)}, nil), ErrMalformed},
		{"two mvhd", bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 5000), mvhd0(1000, 1000), track(5000)), mdat(8)}, nil), ErrMalformed},
		{"second ftyp", bytes.Join([][]byte{ftyp("isom"), ftyp("isom"), moov(5000), mdat(8)}, nil), ErrMalformed},
		{"box past the end", append(bytes.Join([][]byte{ftyp("isom"), moov(5000)}, nil), u32(1 << 20)[0], u32(1 << 20)[1], u32(1 << 20)[2], u32(1 << 20)[3], 'm', 'd', 'a', 't'), ErrMalformed},
		{"box smaller than header", append(bytes.Join([][]byte{ftyp("isom"), moov(5000)}, nil), 0, 0, 0, 4, 'm', 'd', 'a', 't'), ErrMalformed},
		{"binary box type", bytes.Join([][]byte{ftyp("isom"), moov(5000), mp4Box("\x00\x01\x02\x03", make([]byte, 4))}, nil), ErrMalformed},
		{"png", append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 64)...), ErrUnknownContainer},
		{"empty", nil, ErrUnknownContainer},
		{"tiny", []byte("ftyp"), ErrUnknownContainer},
		{"too many boxes", func() []byte {
			parts := [][]byte{ftyp("isom"), moov(5000), mdat(8)}
			for i := 0; i < maxTopLevelBoxes; i++ {
				parts = append(parts, mp4Box("free"))
			}
			return bytes.Join(parts, nil)
		}(), ErrMalformed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := probe(tc.file)
			if !errors.Is(err, tc.want) {
				t.Fatalf("Probe = %+v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

func TestProbeTruncatedNeverPasses(t *testing.T) {
	for _, file := range [][]byte{
		mp4File(5000),
		bytes.Join([][]byte{ftyp("isom"), mdat(64), mp4Box("moov", mvhd1(90000, 450000), track(5000))}, nil),
	} {
		for n := 0; n < len(file); n++ {
			if info, err := probe(file[:n]); err == nil {
				t.Fatalf("a file cut to %d of %d bytes passed: %+v", n, len(file), info)
			}
		}
	}
}

// A file that is both a valid MP4 box chain and something else cannot
// pass: trailing data after the last box is refused, and the first box
// must be ftyp.
func TestProbeRefusesPolyglotTail(t *testing.T) {
	zip := []byte("PK\x03\x04\x14\x00\x00\x00\x08\x00")
	if _, err := probe(append(mp4File(5000), zip...)); !errors.Is(err, ErrMalformed) {
		t.Fatalf("MP4 with a trailing archive: %v, want ErrMalformed", err)
	}
	if _, err := probe(append(zip, mp4File(5000)...)); !errors.Is(err, ErrUnknownContainer) {
		t.Fatalf("archive with a trailing MP4: %v, want ErrUnknownContainer", err)
	}
}

// The structure caps keep a crafted 50 MiB file cheap to probe.
func TestProbeWorstCaseIsBounded(t *testing.T) {
	var tracks [][]byte
	for i := 0; i < maxTracks; i++ {
		pairs := make([]uint32, 0, 2*4096)
		for e := 0; e < 4096; e++ {
			pairs = append(pairs, 1, 1)
		}
		tracks = append(tracks, trak(tkhd0(5000), mdia(1000, 5000, stbl(pairs...))))
	}
	f := bytes.Join([][]byte{ftyp("isom"), mdat(8 << 20), mp4Box("moov", append([][]byte{mvhd0(1000, 5000)}, tracks...)...)}, nil)
	start := time.Now()
	if _, err := probe(f); err != nil {
		t.Fatalf("Probe: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("probe took %v", d)
	}
}

func FuzzProbe(f *testing.F) {
	seeds := [][]byte{
		mp4File(5000),
		bytes.Join([][]byte{ftyp("isom"), mdat(32), mp4Box("moov", mvhd1(90000, 450000), trak(tkhd0(5000), mdia(48000, 240000, stbl(234, 1024, 1, 384))))}, nil),
		bytes.Join([][]byte{ftyp("iso6"), mp4Box("moov", mvhd0(1000, 0), track(0), mp4Box("mvex", mp4Box("mehd", []byte{0, 0, 0, 0}, u32(9500)))), mp4Box("moof", make([]byte, 8)), mdat(8)}, nil),
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		info, err := probe(b)
		if err != nil {
			for _, want := range []error{ErrUnknownContainer, ErrMalformed, ErrNoDuration, ErrFragmented, ErrDurationMismatch, ErrUnsupportedTiming, ErrUnsupportedStructure, ErrUnsupportedCodec, ErrNonVideoTrack, ErrNoVideoTrack, ErrTooComplex} {
				if errors.Is(err, want) {
					return
				}
			}
			t.Fatalf("unexpected error type: %v", err)
		}
		if info.Duration <= 0 || info.Duration > MaxDuration {
			t.Fatalf("accepted duration out of range: %v", info.Duration)
		}
		switch info.ContentType {
		case ContentTypeMP4, ContentTypeQuickTime:
		default:
			t.Fatalf("accepted unknown content type %q", info.ContentType)
		}
	})
}

// elst is an edit list of (segment, media_time, rate) entries, version 0.
func elst(entries ...[3]int64) []byte {
	body := [][]byte{{0, 0, 0, 0}, u32(uint32(len(entries)))}
	for _, e := range entries {
		body = append(body, u32(uint32(e[0])), u32(uint32(int32(e[1]))), u32(uint32(e[2])))
	}
	return mp4Box("edts", mp4Box("elst", body...))
}

const rate1 = 1 << 16

// editedFile is an MP4 whose headers say 2 s over a track holding media
// of sampleMs with the given edts.
func editedFile(edts []byte, sampleMs uint32, extra ...[]byte) []byte {
	table := mp4Box("stbl", append([][]byte{stts(1, sampleMs), stsz(1), chunks(1)}, extra...)...)
	return bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 2000),
		trak(tkhd0(2000), edts, mdia(1000, sampleMs, table))), mdat(8)}, nil)
}

// Edit lists can replay or stretch media: only one rate-1 edit (after an
// optional empty lead-in) is accepted, and it is the track's length.
func TestProbeMP4EditLists(t *testing.T) {
	// A stream-copy trim: 6 s of samples (pre-roll included), one 2 s edit.
	if got, err := probe(editedFile(elst([3]int64{2000, 4000, rate1}), 6000)); err != nil || got.Duration != 2*time.Second {
		t.Fatalf("one edit over longer media = %+v, %v; want 2 s", got, err)
	}
	if got, err := probe(editedFile(elst([3]int64{300, -1, rate1}, [3]int64{1700, 0, rate1}), 1700)); err != nil || got.Duration != 2*time.Second {
		t.Fatalf("lead-in and edit = %+v, %v; want 2 s", got, err)
	}
	for name, tc := range map[string]struct {
		file []byte
		want error
	}{
		"22 replays of 2 s":        {editedFile(elst([3]int64{2000, 0, rate1}, [3]int64{2000, 0, rate1}), 2000), ErrUnsupportedTiming},
		"half-speed edit":          {editedFile(elst([3]int64{2000, 0, rate1 / 2}), 2000), ErrUnsupportedTiming},
		"empty edit last":          {editedFile(elst([3]int64{2000, 0, rate1}, [3]int64{2000, -1, rate1}), 2000), ErrUnsupportedTiming},
		"two lead-ins":             {editedFile(elst([3]int64{100, -1, rate1}, [3]int64{100, -1, rate1}, [3]int64{1800, 0, rate1}), 1800), ErrUnsupportedTiming},
		"no entries":               {editedFile(elst(), 2000), ErrUnsupportedTiming},
		"edit past the headers":    {editedFile(elst([3]int64{45000, 0, rate1}), 45000), ErrDurationMismatch},
		"lead-in past the header":  {editedFile(elst([3]int64{30000, -1, rate1}, [3]int64{2000, 0, rate1}), 2000), ErrDurationMismatch},
		"entry count past the box": {editedFile(mp4Box("edts", mp4Box("elst", []byte{0, 0, 0, 0}, u32(3), u32(2000), u32(0), u32(rate1))), 2000), ErrMalformed},
		// Composition offsets delay samples past the headers.
		"ctts 40 s": {editedFile(nil, 2000, mp4Box("ctts", []byte{0, 0, 0, 0}, u32(1), u32(1), u32(40000))), ErrDurationMismatch},
	} {
		if got, err := probe(tc.file); !errors.Is(err, tc.want) {
			t.Fatalf("%s = %+v, %v; want %v", name, got, err, tc.want)
		}
	}
	// A small composition offset (B-frames) is fine.
	if got, err := probe(editedFile(nil, 2000, mp4Box("ctts", []byte{0, 0, 0, 0}, u32(1), u32(1), u32(80)))); err != nil || got.Duration != 2*time.Second {
		t.Fatalf("ctts 80 ms = %+v, %v", got, err)
	}
}

// Real files written by ffmpeg (testdata/): a plain clip and a stream-copy
// trim pass with their real length; an MP4 whose edit list replays 2 s of
// media 22 times (about 44 s decoded) is refused, though its headers and
// ffprobe's format duration say 2 s. WebM is not accepted.
func TestProbeFFmpegFiles(t *testing.T) {
	read := func(name string) []byte {
		t.Helper()
		b, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if got, err := probe(read("base.mp4")); err != nil || got.Duration != 2*time.Second {
		t.Fatalf("base.mp4 = %+v, %v; want 2 s", got, err)
	}
	if got, err := probe(read("base.webm")); !errors.Is(err, ErrUnknownContainer) {
		t.Fatalf("base.webm = %+v, %v; want ErrUnknownContainer", got, err)
	}
	// ffmpeg -ss 4 -t 2 -c copy of a 10 s clip: ffprobe reports 2.4 s
	// (GOP pre-roll is kept as samples outside the edit).
	if got, err := probe(read("trim.mp4")); err != nil || got.Duration < 2*time.Second || got.Duration > 2500*time.Millisecond {
		t.Fatalf("trim.mp4 = %+v, %v; want about 2.4 s", got, err)
	}
	if got, err := probe(read("elst22.mp4")); !errors.Is(err, ErrUnsupportedTiming) {
		t.Fatalf("elst22.mp4 = %+v, %v; want ErrUnsupportedTiming", got, err)
	}
}

// ---- timing box placement -------------------------------------------------

// testFile reads testdata/name.
func testFile(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// boxChain returns the offsets and sizes of the boxes along path (32-bit
// sizes only, as ffmpeg writes them), starting at the top level.
func boxChain(t *testing.T, f []byte, path ...string) [][2]int {
	t.Helper()
	var chain [][2]int
	off, end := 0, len(f)
	for _, want := range path {
		found := false
		for off+8 <= end {
			n := int(binary.BigEndian.Uint32(f[off:]))
			if string(f[off+4:off+8]) == want {
				chain = append(chain, [2]int{off, n})
				off, end, found = off+8, off+n, true
				break
			}
			off += n
		}
		if !found {
			t.Fatalf("no %v", path)
		}
	}
	return chain
}

// insertBox appends payload at the end of the container at path and fixes
// the sizes along the way. moov follows mdat in ffmpeg's default layout,
// so no chunk offset moves.
func insertBox(t *testing.T, f []byte, payload []byte, path ...string) []byte {
	t.Helper()
	chain := boxChain(t, f, path...)
	last := chain[len(chain)-1]
	if mdat := boxChain(t, f, "mdat")[0]; mdat[0] > last[0] {
		t.Fatal("moov before mdat")
	}
	at := last[0] + last[1]
	out := append(append(append([]byte{}, f[:at]...), payload...), f[at:]...)
	for _, c := range chain {
		binary.BigEndian.PutUint32(out[c[0]:], uint32(c[1]+len(payload)))
	}
	return out
}

// replayElst is an edit list that plays the base clip's 2 s of media 22
// times (44 s).
func replayElst(size func(int) uint32) []byte {
	body := [][]byte{{0, 0, 0, 0}, u32(22)}
	for i := 0; i < 22; i++ {
		body = append(body, u32(2000), u32(0), u32(rate1))
	}
	b := mp4Box("elst", body...)
	if size != nil {
		binary.BigEndian.PutUint32(b, size(len(b)))
	}
	return b
}

// iso and qt meta boxes, with the handler ffmpeg looks for.
func isoMeta(children ...[]byte) []byte {
	return mp4Box("meta", append([][]byte{{0, 0, 0, 0}, mp4Box("hdlr", make([]byte, 8), []byte("mdir"), make([]byte, 13))}, children...)...)
}

func qtMeta(children ...[]byte) []byte {
	return mp4Box("meta", append([][]byte{mp4Box("hdlr", make([]byte, 8), []byte("mdta"), make([]byte, 13))}, children...)...)
}

// Every timing box outside its canonical place, at any depth, is refused:
// ffmpeg's mov demuxer applies an elst (or edts, mdhd, stts ...) found by
// type under trak, mdia, minf, dinf, stbl, udta, meta, ilst, tref, sinf,
// schi, wave or a sample entry's extensions to the current track. Every
// elst and edts placement below was checked against ffmpeg 8.1.1 on
// testdata/base.mp4: it demuxes 440 packets (44 s) where the clip has 20.
// The other types are refused by the same rule (a real cmov can hide a
// whole 45 s track behind a 2 s dummy); the stubs here only pin it.
func TestProbeMP4TimingPlacement(t *testing.T) {
	base := testFile(t, "base.mp4")
	if got, err := probe(base); err != nil || got.Duration != 2*time.Second {
		t.Fatalf("base = %+v, %v", got, err)
	}
	elst := replayElst(nil)
	edts := mp4Box("edts", elst)
	trak := []string{"moov", "trak"}
	mdia := append(trak, "mdia")
	minf := append(mdia, "minf")
	stbl := append(minf, "stbl")
	dinf := append(minf, "dinf")
	cases := map[string]struct {
		payload []byte
		path    []string
	}{
		"elst in trak":                {elst, trak},
		"elst in mdia":                {elst, mdia},
		"elst in minf":                {elst, minf},
		"elst in dinf":                {elst, dinf},
		"elst in stbl":                {elst, stbl},
		"edts in mdia":                {edts, mdia},
		"edts in minf":                {edts, minf},
		"edts in stbl":                {edts, stbl},
		"edts in dinf":                {edts, dinf},
		"edts in edts":                {edts, append(trak, "edts")},
		"elst in trak/udta":           {mp4Box("udta", elst), trak},
		"edts in trak/udta":           {mp4Box("udta", edts), trak},
		"elst in minf/udta":           {mp4Box("udta", elst), minf},
		"elst in dinf/udta":           {mp4Box("udta", elst), dinf},
		"elst in iso meta":            {isoMeta(elst), trak},
		"elst in qt meta":             {qtMeta(elst), trak},
		"elst in udta/meta/ilst":      {mp4Box("udta", isoMeta(mp4Box("ilst", elst))), trak},
		"elst in tref":                {mp4Box("tref", elst), trak},
		"elst in stbl/sinf":           {mp4Box("sinf", elst), stbl},
		"elst in stbl/schi":           {mp4Box("schi", elst), stbl},
		"elst in stbl/wave":           {mp4Box("wave", elst), stbl},
		"elst sized past its parent":  {replayElst(func(n int) uint32 { return uint32(n + 100000) }), append(trak, "udta")},
		"elst of size 0 (to the end)": {replayElst(func(int) uint32 { return 0 }), append(trak, "udta")},
		"a second mdhd in minf":       {mp4Box("mdhd", make([]byte, 24)), minf},
		"a second stts in dinf":       {stts(1, 44000), dinf},
		"trak in trak":                {mp4Box("trak"), trak},
		"mvhd in trak":                {mvhd0(1000, 44000), trak},
		"ctts in minf":                {mp4Box("ctts", []byte{0, 0, 0, 0}, u32(0)), minf},
		"stsz in mdia":                {stsz(0), mdia},
		"tkhd in mdia":                {tkhd0(44000), mdia},
		"moov in moov/udta":           {mp4Box("udta", mp4Box("moov")), []string{"moov"}},
		"cmov (compressed movie)":     {mp4Box("cmov", mp4Box("dcom", []byte("zlib")), mp4Box("cmvd", u32(8), []byte{0x78, 0x9c, 3, 0, 0, 0, 0, 1})), []string{"moov"}},
		"rmra (reference movie)":      {mp4Box("rmra"), []string{"moov"}},
	}
	// The udta the size cases sit in.
	withUdta := insertBox(t, base, mp4Box("udta"), trak...)
	for name, tc := range cases {
		f := base
		if len(tc.path) == 3 && tc.path[2] == "udta" {
			f = withUdta
		}
		if got, err := probe(insertBox(t, f, tc.payload, tc.path...)); !errors.Is(err, ErrUnsupportedStructure) {
			t.Errorf("%s = %+v, %v; want ErrUnsupportedStructure", name, got, err)
		}
	}
	// Fragment boxes anywhere in moov but as mvex directly under it (a
	// fragmented file) are refused as structure.
	for _, typ := range []string{"mvex", "moof", "traf", "trun", "tfdt", "sidx", "trex", "tfhd", "mehd", "hoov"} {
		if got, err := probe(insertBox(t, base, mp4Box("udta", mp4Box(typ)), trak...)); !errors.Is(err, ErrUnsupportedStructure) {
			t.Errorf("%s in udta = %+v, %v; want ErrUnsupportedStructure", typ, got, err)
		}
	}
	// An elst inside the video sample entry's extensions (after avc1's
	// fixed fields), which a box walk of stsd does not reach.
	chain := boxChain(t, base, "moov", "trak", "mdia", "minf", "stbl", "stsd")
	stsd := chain[len(chain)-1]
	entry := stsd[0] + 16
	if string(base[entry+4:entry+8]) != "avc1" {
		t.Fatal("no avc1 entry")
	}
	n := int(binary.BigEndian.Uint32(base[entry:]))
	ext := append(append(append([]byte{}, base[:entry+n]...), elst...), base[entry+n:]...)
	binary.BigEndian.PutUint32(ext[entry:], uint32(n+len(elst)))
	for _, c := range chain {
		binary.BigEndian.PutUint32(ext[c[0]:], uint32(c[1]+len(elst)))
	}
	// The entry allowlist refuses it before the placement scan.
	if got, err := probe(ext); !errors.Is(err, ErrUnsupportedCodec) {
		t.Fatalf("elst in avc1 = %+v, %v", got, err)
	}
	// A size no demuxer reads is not a box. Honest metadata and a second
	// track pass.
	for name, f := range map[string][]byte{
		"elst of size 7":   insertBox(t, withUdta, replayElst(func(int) uint32 { return 7 }), append(trak, "udta")...),
		"ilst with text":   insertBox(t, base, mp4Box("udta", isoMeta(mp4Box("ilst", mp4Box("\xa9too", mp4Box("data", u32(1), u32(0), []byte("Lavf")))))), "moov"),
		"two video tracks": testFile(t, "vv.mp4"),
	} {
		if got, err := probe(f); err != nil || got.Duration != 2*time.Second {
			t.Errorf("%s = %+v, %v; want 2 s", name, got, err)
		}
	}
	// The two-track case: an elst in the second track's minf.
	av := testFile(t, "vv.mp4")
	moov := boxChain(t, av, "moov")[0]
	first := boxChain(t, av, "moov", "trak")[1]
	second := first[0] + first[1]
	if string(av[second+4:second+8]) != "trak" {
		t.Fatal("no second trak")
	}
	var aMinf [2]int
	for _, c := range boxChain(t, av[second:], "trak", "mdia", "minf") {
		aMinf = [2]int{second + c[0], c[1]}
	}
	at := aMinf[0] + aMinf[1]
	out := append(append(append([]byte{}, av[:at]...), elst...), av[at:]...)
	for _, c := range [][2]int{moov, {second, int(binary.BigEndian.Uint32(av[second:]))}, aMinf} {
		binary.BigEndian.PutUint32(out[c[0]:], uint32(c[1]+len(elst)))
	}
	// mdia too.
	aMdia := boxChain(t, av[second:], "trak", "mdia")[1]
	binary.BigEndian.PutUint32(out[second+aMdia[0]:], uint32(aMdia[1]+len(elst)))
	if got, err := probe(out); !errors.Is(err, ErrUnsupportedStructure) {
		t.Errorf("elst in the second track's minf = %+v, %v", got, err)
	}
}

// Negative composition offsets show samples before 0: the span counts
// them. negcts40.mp4 gives its first sample -40 s under
// 2 s headers; ffmpeg decodes about 42 s.
func TestProbeMP4NegativeComposition(t *testing.T) {
	if got, err := probe(testFile(t, "negcts40.mp4")); !errors.Is(err, ErrDurationMismatch) {
		t.Fatalf("negcts40.mp4 = %+v, %v", got, err)
	}
	for name, tc := range map[string]struct {
		version byte
		offsets []int32
		want    error
	}{
		// 450 samples squeezed into 2 s, spread back over 45 s.
		"spread -43 s":          {1, []int32{-43000, -20000, 0}, ErrDurationMismatch},
		"v0 read as signed":     {0, []int32{-40000}, ErrDurationMismatch},
		"positive and negative": {1, []int32{100, -100}, nil},
		"small negative":        {1, []int32{-80}, nil},
	} {
		body := [][]byte{{tc.version, 0, 0, 0}, u32(uint32(len(tc.offsets)))}
		for _, o := range tc.offsets {
			body = append(body, u32(1), u32(uint32(o)))
		}
		table := mp4Box("stbl", stts(uint32(len(tc.offsets)), 2000/uint32(len(tc.offsets))), stsz(uint32(len(tc.offsets))), chunks(uint32(len(tc.offsets))), mp4Box("ctts", body...))
		f := bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 2000), trak(tkhd0(2000), mdia(1000, 2000, table))), mdat(8)}, nil)
		if got, err := probe(f); !errors.Is(err, tc.want) {
			t.Fatalf("%s = %+v, %v; want %v", name, got, err, tc.want)
		}
	}
}

// The byte scan reads moov in 64 KiB blocks: a type field that straddles
// a block boundary is still found.
func TestProbeMP4TimingScanBlockEdges(t *testing.T) {
	base := testFile(t, "base.mp4")
	moov := boxChain(t, base, "moov")[0]
	body, end := moov[0]+8, moov[0]+moov[1]
	for rel := (64 << 10) - 4; rel <= (64<<10)+1; rel++ {
		// udta(free(pad), elst): the elst type field lands at body+rel.
		pad := body + rel - end - 20
		udta := mp4Box("udta", mp4Box("free", make([]byte, pad)), replayElst(nil))
		if got, err := probe(insertBox(t, base, udta, "moov")); !errors.Is(err, ErrUnsupportedStructure) {
			t.Errorf("elst type at moov body + %d = %+v, %v", rel, got, err)
		}
	}
}

// A timing box as moov's first child, before mvhd, is found too.
func TestProbeMP4TimingFirstInMoov(t *testing.T) {
	base := testFile(t, "base.mp4")
	moov := boxChain(t, base, "moov")[0]
	udta := mp4Box("udta", replayElst(nil))
	at := moov[0] + 8
	f := append(append(append([]byte{}, base[:at]...), udta...), base[at:]...)
	binary.BigEndian.PutUint32(f[moov[0]:], uint32(moov[1]+len(udta)))
	if got, err := probe(f); !errors.Is(err, ErrUnsupportedStructure) {
		t.Fatalf("udta(elst) first in moov = %+v, %v", got, err)
	}
}

// Only ftyp, moov, mdat, free, skip and wide may sit at the top level:
// ffmpeg applies a top-level trak (a second stream that default selection
// picks), udta holding fragment boxes (547 KB decoding to 33 min), hoov
// whose first child is mvhd (read as moov) and cmov to the movie.
func TestProbeMP4TopLevel(t *testing.T) {
	base := testFile(t, "base.mp4")
	fast := testFile(t, "fast.mp4") // moov before mdat
	for name, f := range map[string][]byte{"base.mp4": base, "fast.mp4": fast} {
		if got, err := probe(f); err != nil || got.Duration != 2*time.Second {
			t.Fatalf("%s = %+v, %v", name, got, err)
		}
	}
	moovOf := func(f []byte) []byte {
		c := boxChain(t, f, "moov")[0]
		return f[c[0] : c[0]+c[1]]
	}
	// A 45 s track: base's trak with every duration scaled.
	long := func() []byte {
		c := boxChain(t, base, "moov", "trak")[1]
		return append([]byte{}, base[c[0]:c[0]+c[1]]...)
	}()
	traf := mp4Box("traf", mp4Box("tfhd", make([]byte, 8)), mp4Box("trun", []byte{0, 0, 0, 0}, u32(0)))
	var trafs [][]byte
	for i := 0; i < 1000; i++ {
		trafs = append(trafs, traf)
	}
	hidden := bytes.Replace(moovOf(base), []byte("moov"), []byte("hoov"), 1)
	cmov := mp4Box("cmov", mp4Box("dcom", []byte("zlib")), mp4Box("cmvd", u32(8), []byte{0x78, 0x9c, 3, 0, 0, 0, 0, 1}))
	for name, f := range map[string][]byte{
		"udta with trex and 1000 traf": append(append([]byte{}, base...), mp4Box("udta", append([][]byte{mp4Box("trex", make([]byte, 24))}, trafs...)...)...),
		"hoov before moov":             insertTop(t, base, "mdat", hidden),
		"cmov before moov":             insertTop(t, base, "mdat", cmov),
		"trak after moov":              append(append([]byte{}, base...), long...),
		"trak after a second mdat":     append(append(append([]byte{}, base...), mdat(64)...), long...),
		"trak after mdat (faststart)":  append(append([]byte{}, fast...), long...),
		"trex and traf at top level":   append(append(append([]byte{}, base...), mp4Box("trex", make([]byte, 24))...), traf...),
		"mvex at top level":            append(append([]byte{}, base...), mp4Box("mvex", mp4Box("trex", make([]byte, 24)))...),
		"elst at top level":            append(append([]byte{}, base...), replayElst(nil)...),
		"uuid":                         append(append([]byte{}, base...), mp4Box("uuid", make([]byte, 16))...),
		"meta":                         append(append([]byte{}, base...), isoMeta()...),
		"free hiding a moov":           insertTop(t, base, "mdat", mp4Box("free", moovOf(base))),
		"free opening with mvhd":       insertTop(t, base, "mdat", mp4Box("free", mvhd0(1000, 45000))),
		"skip hiding cmov":             insertTop(t, base, "mdat", mp4Box("skip", cmov)),
		"wide opening with trak":       insertTop(t, base, "mdat", mp4Box("wide", long)),
	} {
		if got, err := probe(f); !errors.Is(err, ErrUnsupportedStructure) {
			t.Errorf("%s = %+v, %v; want ErrUnsupportedStructure", name, got, err)
		}
	}
	// Ordinary padding passes.
	for name, f := range map[string][]byte{
		"free with zeros": insertTop(t, base, "mdat", mp4Box("free", make([]byte, 64))),
		"skip":            insertTop(t, base, "mdat", mp4Box("skip", []byte("padding"))),
		"wide (empty)":    insertTop(t, base, "mdat", mp4Box("wide")),
	} {
		if got, err := probe(f); err != nil || got.Duration != 2*time.Second {
			t.Errorf("%s = %+v, %v", name, got, err)
		}
	}
}

// insertTop inserts a top-level box before the first box of type before,
// shifting every stco chunk offset past the insertion point.
func insertTop(t *testing.T, f []byte, before string, payload []byte) []byte {
	t.Helper()
	at := boxChain(t, f, before)[0][0]
	out := append(append(append([]byte{}, f[:at]...), payload...), f[at:]...)
	// Shift every stco entry that points past the insertion.
	for off := 0; ; {
		i := bytes.Index(out[off:], []byte("stco"))
		if i < 0 {
			break
		}
		p := off + i + 4
		n := int(binary.BigEndian.Uint32(out[p+4:]))
		for e := 0; e < n; e++ {
			v := binary.BigEndian.Uint32(out[p+8+4*e:])
			if int(v) >= at {
				binary.BigEndian.PutUint32(out[p+8+4*e:], v+uint32(len(payload)))
			}
		}
		off = p
	}
	return out
}

// QuickTime udta strings (types starting with 0xA9) are read as strings,
// never as boxes, so box names inside them ("trakt", "traffic") do not
// refuse a clip; ffmpeg 8.1.1 applies nothing hidden there, not even a
// whole elst, an hdlr plus elst or a data box holding one. iTunes ilst
// values are scanned: ffmpeg parses an item of type meta as boxes, from
// an hdlr word inside its data value, so an elst there replaces the
// track's own. Anything else in udta is scanned too.
func TestProbeMP4MetadataText(t *testing.T) {
	base := testFile(t, "base.mp4")
	item := func(typ, text string) []byte {
		return mp4Box(typ, mp4Box("data", u32(1), u32(0), []byte(text)))
	}
	qtString := func(typ string, text []byte) []byte {
		return mp4Box(typ, []byte{byte(len(text) >> 8), byte(len(text)), 0x55, 0xC4}, text)
	}
	elst := replayElst(nil)
	hdlr := mp4Box("hdlr", make([]byte, 8), []byte("mdir"), make([]byte, 13))
	for name, udta := range map[string][]byte{
		"QuickTime comment trakt":        mp4Box("udta", qtString("\xa9cmt", []byte("shot on the trakt set")), qtString("\xa9des", []byte("stuck in traffic"))),
		"elst inside a QuickTime string": mp4Box("udta", qtString("\xa9nam", elst)),
		"hdlr and elst in a string":      mp4Box("udta", qtString("\xa9xyz", append(append(make([]byte, 4), hdlr...), elst...))),
		"data box with elst in a string": mp4Box("udta", mp4Box("\xa9nam", mp4Box("data", u32(1), u32(0), elst))),
		// ffmpeg reads an ilst text value only as a string.
		"elst inside an ilst data value": mp4Box("udta", isoMeta(mp4Box("ilst", mp4Box("\xa9nam", mp4Box("data", u32(1), u32(0), elst))))),
		"ilst title Belstaff":            mp4Box("udta", isoMeta(mp4Box("ilst", item("\xa9nam", "Belstaff jacket review")))),
		"QuickTime meta text traf":       mp4Box("udta", qtMeta(mp4Box("ilst", item("\xa9nam", "traffic")))),
	} {
		for _, path := range [][]string{{"moov"}, {"moov", "trak"}} {
			if got, err := probe(insertBox(t, base, udta, path...)); err != nil || got.Duration != 2*time.Second {
				t.Errorf("%s in %v = %+v, %v; want 2 s", name, path, got, err)
			}
		}
	}
	for name, udta := range map[string][]byte{
		// ffmpeg parses this item's value as boxes: 2 s billed, 45 s
		// decoded.
		"elst behind hdlr in a meta item": mp4Box("udta", isoMeta(mp4Box("ilst", mp4Box("meta", mp4Box("data", u32(1), u32(0), append(append([]byte{}, hdlr...), elst...)))))),
		"elst in an ilst item":            mp4Box("udta", isoMeta(mp4Box("ilst", mp4Box("\xa9nam", mp4Box("data", u32(1), u32(0), []byte("x")), elst)))),
		"name atom traffic":               mp4Box("udta", mp4Box("name", []byte("traffic"))),
	} {
		// In udta, the buyer is told the metadata is at fault.
		if got, err := probe(insertBox(t, base, udta, "moov", "trak")); !errors.Is(err, ErrMetadataBoxName) {
			t.Errorf("%s = %+v, %v; want ErrMetadataBoxName", name, got, err)
		}
	}
	// The same box name outside metadata is not reported as metadata.
	if _, err := probe(insertBox(t, base, mp4Box("free", replayElst(nil)), "moov", "trak")); !errors.Is(err, ErrUnsupportedStructure) || errors.Is(err, ErrMetadataBoxName) {
		t.Errorf("elst in a free box in trak: %v; want ErrUnsupportedStructure, not metadata", err)
	}
	// A title in an ilst without box names passes.
	if got, err := probe(insertBox(t, base, mp4Box("udta", isoMeta(mp4Box("ilst", item("\xa9nam", "holiday video")))), "moov", "trak")); err != nil || got.Duration != 2*time.Second {
		t.Errorf("plain ilst title = %+v, %v", got, err)
	}
}

// Many metadata strings cannot make the scan quadratic: at most
// maxTextRanges strings are skipped, the rest are scanned, and the
// skipped ones are searched in order. Every string here holds box-sized
// trak words that reach the range check.
func TestProbeMP4TextRangesBounded(t *testing.T) {
	base := testFile(t, "base.mp4")
	file := func(strings, words int) []byte {
		str := mp4Box("\xa9nam", u32(0), bytes.Repeat([]byte("\x00\x00\x00\x10trak"), words))
		var udtas [][]byte
		for left := strings; left > 0; left -= maxChildBoxes {
			udtas = append(udtas, mp4Box("udta", bytes.Repeat(str, min(left, maxChildBoxes))))
		}
		return insertBox(t, base, bytes.Join(udtas, nil), "moov")
	}
	start := time.Now()
	if got, err := probe(file(maxTextRanges, 200)); err != nil || got.Duration != 2*time.Second {
		t.Fatalf("%d strings = %+v, %v; want 2 s", maxTextRanges, got, err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("probe of %d strings took %v", maxTextRanges, d)
	}
	if got, err := probe(file(maxTextRanges+1, 1)); !errors.Is(err, ErrUnsupportedStructure) {
		t.Fatalf("%d strings = %+v, %v; want the string past the cap scanned", maxTextRanges+1, got, err)
	}
}

// A probe past maxProbeTime stops with ErrTooComplex.
func TestProbeDeadline(t *testing.T) {
	old := maxProbeTime
	t.Cleanup(func() { maxProbeTime = old })
	maxProbeTime = -time.Second
	if got, err := probe(testFile(t, "base.mp4")); !errors.Is(err, ErrTooComplex) {
		t.Fatalf("Probe past the deadline = %+v, %v; want ErrTooComplex", got, err)
	}
}

// ffmpeg reads a PCM track (one stts entry of delta 1) by chunk: stsc
// samples per chunk over stco's chunks. Those must hold exactly the
// samples stsz sizes, or a 2 s header plays 45 s of audio.
func TestProbeMP4ChunkTable(t *testing.T) {
	pcm := func(chunkTable []byte) []byte {
		table := mp4Box("stbl", videoStsd(), stts(96000, 1), stsz(96000), chunkTable)
		return bytes.Join([][]byte{ftyp("qt  "), mp4Box("moov", mvhd0(1000, 2000), trak(tkhd0(2000), mdia(48000, 96000, table))), mdat(64)}, nil)
	}
	stsc := func(entries ...uint32) []byte {
		return mp4Box("stsc", append([][]byte{u32(0), u32(uint32(len(entries) / 3))}, func() (b [][]byte) {
			for _, e := range entries {
				b = append(b, u32(e))
			}
			return
		}()...)...)
	}
	stco := func(n int) []byte { return mp4Box("stco", u32(0), u32(uint32(n)), make([]byte, 4*n)) }
	co64 := func(n int) []byte { return mp4Box("co64", u32(0), u32(uint32(n)), make([]byte, 8*n)) }
	for name, tc := range map[string]struct {
		table []byte
		want  error
	}{
		"48 chunks of 2000":           {bytes.Join([][]byte{stsc(1, 2000, 1), stco(48)}, nil), nil},
		"runs of 4000 then 1000":      {bytes.Join([][]byte{stsc(1, 4000, 1, 21, 1000, 1), stco(36)}, nil), nil},
		"co64":                        {bytes.Join([][]byte{stsc(1, 2000, 1), co64(48)}, nil), nil},
		"chunks hold 45 s":            {bytes.Join([][]byte{stsc(1, 45000, 1), stco(48)}, nil), ErrMalformed},
		"a last run too long":         {bytes.Join([][]byte{stsc(1, 2000, 1, 48, 90000, 1), stco(48)}, nil), ErrMalformed},
		"first chunk not 1":           {bytes.Join([][]byte{stsc(2, 2000, 1), stco(49)}, nil), ErrMalformed}, // 48 runs of 2000 all the same
		"first chunks not rising":     {bytes.Join([][]byte{stsc(1, 2000, 1, 1, 2000, 1), stco(48)}, nil), ErrMalformed},
		"first chunk past the chunks": {bytes.Join([][]byte{stsc(1, 2000, 1, 49, 2000, 1), stco(48)}, nil), ErrMalformed},
		"no stsc":                     {stco(48), ErrMalformed},
		"no stco":                     {stsc(1, 2000, 1), ErrMalformed},
		"two stco":                    {bytes.Join([][]byte{stsc(1, 2000, 1), stco(48), co64(48)}, nil), ErrMalformed},
	} {
		got, err := probe(pcm(tc.table))
		if tc.want == nil && (err != nil || got.Duration != 2*time.Second) {
			t.Errorf("%s = %+v, %v; want 2 s", name, got, err)
		}
		if tc.want != nil && !errors.Is(err, tc.want) {
			t.Errorf("%s = %+v, %v; want %v", name, got, err, tc.want)
		}
	}
	// A stray chunk table is a placement refusal like any timing box.
	if got, err := probe(insertBox(t, testFile(t, "base.mp4"), mp4Box("udta", mp4Box("stsc", u32(0), u32(0))), "moov", "trak")); !errors.Is(err, ErrUnsupportedStructure) {
		t.Errorf("stray stsc = %+v, %v", got, err)
	}
}

// Samples may precede a single edit (a trim's pre-roll) but not run past
// its end by more than DurationTolerance: ffmpeg -c copy drops the edit's
// end and plays them.
func TestProbeMP4EditTail(t *testing.T) {
	// One edit of 2 s starting at media time mt, over samples of total ms.
	file := func(mt int32, sampleMs uint32, extra ...[]byte) []byte {
		return editedFile(elst([3]int64{2000, int64(mt), 1 << 16}), sampleMs, extra...)
	}
	// A composition offset delays the samples past the edit too.
	ctts := mp4Box("ctts", u32(0), u32(1), u32(1), u32(1000))
	if got, err := probe(file(0, 2000, ctts)); !errors.Is(err, ErrDurationMismatch) {
		t.Errorf("a 1 s composition offset past the edit = %+v, %v; want ErrDurationMismatch", got, err)
	}
	for name, tc := range map[string]struct {
		mt   int32
		ms   uint32
		want error
	}{
		"samples match the edit":        {0, 2000, nil},
		"tail within the tolerance":     {0, 2500, nil},
		"pre-roll before the edit":      {4000, 6000, nil},
		"pre-roll and a tolerated tail": {4000, 6500, nil},
		"tail past the tolerance":       {0, 2501, ErrDurationMismatch},
		"43 s hidden past the edit":     {0, 45000, ErrDurationMismatch},
		"pre-roll and a hidden tail":    {4000, 9000, ErrDurationMismatch},
		// A stream-copy trim keeps up to a GOP before its cut: allowed up
		// to PreRollAllowance beyond the edit's length.
		"pre-roll at the allowance":    {12000, 14000, nil},
		"pre-roll past the allowance":  {13000, 15000, ErrPreRoll},
		"598 s of pre-roll before 2 s": {598000, 600000, ErrPreRoll},
		"pre-roll at the tolerance":    {12500, 14500, nil},
		"pre-roll 1 ms past it":        {12501, 14501, ErrPreRoll},
		"pre-roll past 24 h":           {math.MaxInt32, 2000, ErrPreRoll},
	} {
		got, err := probe(file(tc.mt, tc.ms))
		if tc.want == nil && (err != nil || got.Duration != 2*time.Second) {
			t.Errorf("%s = %+v, %v; want 2 s", name, got, err)
		}
		if tc.want != nil && !errors.Is(err, tc.want) {
			t.Errorf("%s = %+v, %v; want %v", name, got, err, tc.want)
		}
	}
}

// One top-level XMP uuid (exiftool, Adobe) passes: ffmpeg skips it
// whatever it holds (checked with an elst, a trak and a whole moov
// inside). Any other uuid, or a second XMP box, is refused.
func TestProbeMP4TopLevelXMP(t *testing.T) {
	base := testFile(t, "base.mp4")
	xmp := func(payload []byte) []byte { return mp4Box("uuid", xmpUUID[:], payload) }
	moovC := boxChain(t, base, "moov")[0]
	moov := base[moovC[0] : moovC[0]+moovC[1]]
	for name, f := range map[string][]byte{
		"XMP packet at the end": append(append([]byte{}, base...), xmp([]byte("<x:xmpmeta xmlns:x=\"adobe:ns:meta/\"/>"))...),
		"XMP before mdat":       insertTop(t, base, "mdat", xmp([]byte("<x:xmpmeta/>"))),
		"XMP holding a moov":    append(append([]byte{}, base...), xmp(moov)...),
		"XMP holding an elst":   append(append([]byte{}, base...), xmp(replayElst(nil))...),
	} {
		if got, err := probe(f); err != nil || got.Duration != 2*time.Second {
			t.Errorf("%s = %+v, %v; want 2 s", name, got, err)
		}
	}
	other := append([]byte{}, xmpUUID[:]...)
	other[15] ^= 1
	for name, f := range map[string][]byte{
		"another uuid":  append(append([]byte{}, base...), mp4Box("uuid", other, []byte("x"))...),
		"two XMP boxes": append(append(append([]byte{}, base...), xmp(nil)...), xmp(nil)...),
		"a short uuid":  append(append([]byte{}, base...), mp4Box("uuid", xmpUUID[:15])...),
	} {
		if got, err := probe(f); !errors.Is(err, ErrUnsupportedStructure) {
			t.Errorf("%s = %+v, %v; want ErrUnsupportedStructure", name, got, err)
		}
	}
}

// chunkTable is an stsc and stco placing n samples in one chunk.
func chunkTable(n uint32) []byte {
	return bytes.Join([][]byte{mp4Box("stsc", u32(0), u32(1), u32(1), u32(n), u32(1)), mp4Box("stco", u32(0), u32(1), u32(0))}, nil)
}

// esdsBox is an esds whose decoder configuration has the given
// objectTypeIndication and stream type.
func esdsBox(oti, streamType byte) []byte {
	dcd := []byte{4, 13, oti, streamType<<2 | 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	return mp4Box("esds", u32(0), append([]byte{3, byte(3 + len(dcd)), 0, 1, 0}, dcd...))
}

// handlerBox is an hdlr box with a QuickTime component type and subtype.
func handlerBox(ctype, sub string) []byte {
	return mp4Box("hdlr", u32(0), []byte(ctype), []byte(sub), make([]byte, 13))
}

// A track's media type comes from every hdlr ffmpeg finds in the trak
// (the last wins), so an hdlr outside mdia may only be a QuickTime data
// handler in minf or a metadata handler opening a meta box.
func TestProbeMP4HandlerPlacement(t *testing.T) {
	base := testFile(t, "base.mp4")
	soun := handlerBox("dhlr", "soun")
	for name, f := range map[string][]byte{
		"data handler url in minf":  insertBox(t, base, handlerBox("dhlr", "url "), "moov", "trak", "mdia", "minf"),
		"data handler alis in minf": insertBox(t, base, handlerBox("dhlr", "alis"), "moov", "trak", "mdia", "minf"),
		"mdir meta in moov udta":    insertBox(t, base, mp4Box("udta", isoMeta()), "moov"),
		"mdir meta in trak udta":    insertBox(t, base, mp4Box("udta", isoMeta()), "moov", "trak"),
		"QuickTime mdta meta":       insertBox(t, base, qtMeta(), "moov"),
		"mdta meta in trak":         insertBox(t, base, qtMeta(), "moov", "trak"),
	} {
		if got, err := probe(f); err != nil || got.Duration != 2*time.Second {
			t.Errorf("%s = %+v, %v; want 2 s", name, got, err)
		}
	}
	for name, f := range map[string][]byte{
		"soun in minf, after stbl": insertBox(t, base, soun, "moov", "trak", "mdia", "minf"),
		"soun in minf > dinf":      insertBox(t, base, soun, "moov", "trak", "mdia", "minf", "dinf"),
		"soun at the end of trak":  insertBox(t, base, soun, "moov", "trak"),
		"soun in stbl":             insertBox(t, base, soun, "moov", "trak", "mdia", "minf", "stbl"),
		"soun in a trak udta meta": insertBox(t, base, mp4Box("udta", mp4Box("meta", u32(0), soun)), "moov", "trak"),
		"soun after a meta's mdir": insertBox(t, base, mp4Box("udta", isoMeta(soun)), "moov", "trak"),
		"soun in a free box":       insertBox(t, base, mp4Box("free", soun), "moov", "trak"),
		"vide in minf":             insertBox(t, base, handlerBox("dhlr", "vide"), "moov", "trak", "mdia", "minf"),
		"url without dhlr in minf": insertBox(t, base, handlerBox("mhlr", "url "), "moov", "trak", "mdia", "minf"),
		"subp meta handler":        insertBox(t, base, mp4Box("udta", mp4Box("meta", u32(0), handlerBox("mhlr", "subp"))), "moov"),
	} {
		if got, err := probe(f); !errors.Is(err, ErrUnsupportedStructure) {
			t.Errorf("%s = %+v, %v; want ErrUnsupportedStructure", name, got, err)
		}
	}
	// A second handler in mdia is malformed.
	if _, err := probe(insertBox(t, base, handlerBox("mhlr", "soun"), "moov", "trak", "mdia")); !errors.Is(err, ErrMalformed) {
		t.Errorf("second hdlr in mdia: %v; want ErrMalformed", err)
	}
}

// wfexBox is a wfex box holding a WAVEFORMATEX for 48 kHz mono 16-bit
// PCM; ffmpeg 8.1.1 then reads the track as PCM audio.
func wfexBox() []byte {
	w := make([]byte, 18)
	binary.LittleEndian.PutUint16(w[0:], 1)
	binary.LittleEndian.PutUint16(w[2:], 1)
	binary.LittleEndian.PutUint32(w[4:], 48000)
	binary.LittleEndian.PutUint32(w[8:], 96000)
	binary.LittleEndian.PutUint16(w[12:], 2)
	binary.LittleEndian.PutUint16(w[14:], 16)
	return mp4Box("wfex", w)
}

// A wfex box anywhere in moov can retype a track as PCM; it has no
// canonical place. Sound entry extensions do not belong in a video
// entry.
func TestProbeMP4WaveFormat(t *testing.T) {
	base := testFile(t, "base.mp4")
	for name, f := range map[string][]byte{
		"wfex in mdia":       insertBox(t, base, wfexBox(), "moov", "trak", "mdia"),
		"wfex in minf":       insertBox(t, base, wfexBox(), "moov", "trak", "mdia", "minf"),
		"wfex in dinf":       insertBox(t, base, wfexBox(), "moov", "trak", "mdia", "minf", "dinf"),
		"wfex in stbl":       insertBox(t, base, wfexBox(), "moov", "trak", "mdia", "minf", "stbl"),
		"wfex at trak end":   insertBox(t, base, wfexBox(), "moov", "trak"),
		"wfex in trak udta":  insertBox(t, base, mp4Box("udta", wfexBox()), "moov", "trak"),
		"wfex at moov end":   insertBox(t, base, wfexBox(), "moov"),
		"wfex in a free box": insertBox(t, base, mp4Box("free", wfexBox()), "moov", "trak"),
	} {
		if got, err := probe(f); !errors.Is(err, ErrUnsupportedStructure) {
			t.Errorf("%s = %+v, %v; want ErrUnsupportedStructure", name, got, err)
		}
	}
	avc1 := func(ext ...[]byte) []byte {
		return mp4Box("stsd", u32(0), u32(1), mp4Box("avc1", append([][]byte{make([]byte, 78)}, ext...)...))
	}
	if got, err := probe(secondTrack([][]byte{hdlr("vide")}, avc1(mp4Box("btrt", make([]byte, 12))))); err != nil || got.Duration != 2*time.Second {
		t.Errorf("avc1 with btrt = %+v, %v; want 2 s", got, err)
	}
	// Sound entry extensions are outside the video entry allowlist.
	for _, typ := range []string{"wfex", "wave", "frma", "enda", "chan", "chnl", "srat", "dac3", "dec3", "dac4", "dfLa", "dOps", "alac", "pcmC", "ddts", "dmlp", "iacb", "SA3D"} {
		ext := mp4Box(typ, make([]byte, 20))
		if typ == "wfex" {
			ext = wfexBox()
		}
		if got, err := probe(secondTrack([][]byte{hdlr("vide")}, avc1(ext))); !errors.Is(err, ErrUnsupportedCodec) {
			t.Errorf("%s in avc1 = %+v, %v; want ErrUnsupportedCodec", typ, got, err)
		}
	}
}

// A clip with only audio has no video track: that is what the buyer is
// told, rather than to remove the audio.
func TestProbeMP4AudioOnly(t *testing.T) {
	m := mp4Box("mdia", mdhd0(1000, 2000), hdlr("soun"), mp4Box("minf", mp4Box("stbl",
		mp4Box("stsd", u32(0), u32(1), mp4Box("mp4a", make([]byte, 28))), stts(1, 2000), stsz(1), chunkTable(1))))
	f := bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 2000), trak(tkhd0(2000), m)), mdat(8)}, nil)
	if got, err := probe(f); !errors.Is(err, ErrNoVideoTrack) {
		t.Errorf("audio only = %+v, %v; want ErrNoVideoTrack", got, err)
	}
	// Audio and a subtitle track, in either order: the non-audio track
	// is named, since removing it (-map 0:v) drops the audio too.
	sub := mp4Box("mdia", mdhd0(1000, 2000), hdlr("subt"), mp4Box("minf", mp4Box("stbl",
		mp4Box("stsd", u32(0), u32(1), mp4Box("tx3g", make([]byte, 30))), stts(1, 2000), stsz(1), chunkTable(1))))
	for name, order := range map[string][][]byte{
		"audio then subtitles": {trak(tkhd0(2000), m), trak(tkhd0(2000), sub)},
		"subtitles then audio": {trak(tkhd0(2000), sub), trak(tkhd0(2000), m)},
	} {
		f := bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", append([][]byte{mvhd0(1000, 2000), track(2000)}, order...)...), mdat(8)}, nil)
		if got, err := probe(f); !errors.Is(err, ErrNonVideoTrack) || errors.Is(err, ErrAudioTrack) {
			t.Errorf("%s = %+v, %v; want ErrNonVideoTrack, not audio", name, got, err)
		}
	}
	// With a video track, the audio track is named.
	f = bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 2000), trak(tkhd0(2000), m), track(2000)), mdat(8)}, nil)
	if got, err := probe(f); !errors.Is(err, ErrAudioTrack) {
		t.Errorf("audio before video = %+v, %v; want ErrAudioTrack", got, err)
	}
}

// secondTrack is a 2 s file whose second track has the given mdia
// children before minf and the given stbl boxes before stts.
func secondTrack(mdiaHead [][]byte, stsd ...[]byte) []byte {
	table := mp4Box("stbl", append(append([][]byte{}, stsd...), stts(1, 2000), stsz(1), chunkTable(1))...)
	m := mp4Box("mdia", append(append([][]byte{mdhd0(1000, 2000)}, mdiaHead...), mp4Box("minf", table))...)
	return bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 2000), track(2000), trak(tkhd0(2000), m)), mdat(8)}, nil)
}

func TestProbeMP4VideoOnly(t *testing.T) {
	entry := func(format string, n int) []byte { return mp4Box(format, make([]byte, n)) }
	stsd := func(entries ...[]byte) []byte {
		return mp4Box("stsd", u32(0), u32(uint32(len(entries))), bytes.Join(entries, nil))
	}
	avc1, tmcd := stsd(entry("avc1", 78)), stsd(entry("tmcd", 26))
	h := func(typs ...string) [][]byte {
		var out [][]byte
		for _, typ := range typs {
			out = append(out, hdlr(typ))
		}
		return out
	}
	// ffmpeg's own file with AAC audio.
	if got, err := probe(testFile(t, "av.mp4")); !errors.Is(err, ErrAudioTrack) {
		t.Errorf("av.mp4 = %+v, %v; want ErrAudioTrack", got, err)
	}
	for name, tc := range map[string]struct {
		file []byte
		want error
	}{
		"second video track":         {secondTrack(h("vide"), avc1), nil},
		"timecode track":             {secondTrack(h("tmcd"), tmcd), nil},
		"MPEG-4 video with its esds": {secondTrack(h("vide"), stsd(mp4Box("mp4v", make([]byte, 78), esdsBox(0x20, 0x04)))), nil},
		"MPEG-2 video in mp4v":       {secondTrack(h("vide"), stsd(mp4Box("mp4v", make([]byte, 78), esdsBox(0x61, 0x04)))), nil},
		"mp4v carrying AAC":          {secondTrack(h("vide"), stsd(mp4Box("mp4v", make([]byte, 78), esdsBox(0x40, 0x05)))), ErrUnsupportedCodec},
		"mp4v with an AAC OTI":       {secondTrack(h("vide"), stsd(mp4Box("mp4v", make([]byte, 78), esdsBox(0x40, 0x04)))), ErrUnsupportedCodec},
		"mp4v carrying MP3":          {secondTrack(h("vide"), stsd(mp4Box("mp4v", make([]byte, 78), esdsBox(0x6B, 0x04)))), ErrUnsupportedCodec},
		"mp4v, unknown OTI":          {secondTrack(h("vide"), stsd(mp4Box("mp4v", make([]byte, 78), esdsBox(0x99, 0x04)))), ErrUnsupportedCodec},
		"mp4v, audio stream type":    {secondTrack(h("vide"), stsd(mp4Box("mp4v", make([]byte, 78), esdsBox(0x20, 0x05)))), ErrUnsupportedCodec},
		"mp4v, no decoder config":    {secondTrack(h("vide"), stsd(mp4Box("mp4v", make([]byte, 78), mp4Box("esds", u32(0), []byte{3, 5, 0, 1, 0, 6, 1, 2})))), ErrUnsupportedCodec},
		"mp4v, esds not parseable":   {secondTrack(h("vide"), stsd(mp4Box("mp4v", make([]byte, 78), mp4Box("esds", make([]byte, 20))))), ErrUnsupportedCodec},
		"hdlr in the sample entry":   {secondTrack(h("vide"), stsd(mp4Box("avc1", make([]byte, 78), handlerBox("dhlr", "soun")))), ErrUnsupportedCodec},
		"timecode track alone":       {bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 2000), trak(tkhd0(2000), mp4Box("mdia", mdhd0(1000, 2000), hdlr("tmcd"), mp4Box("minf", mp4Box("stbl", tmcd, stts(1, 2000), stsz(1), chunkTable(1)))))), mdat(8)}, nil), ErrNoVideoTrack},
		"sound track":                {secondTrack(h("soun"), stsd(entry("mp4a", 28))), ErrAudioTrack},
		"sound track with avc1":      {secondTrack(h("soun"), avc1), ErrAudioTrack},
		"subtitle track":             {secondTrack(h("subt"), stsd(entry("tx3g", 30))), ErrNonVideoTrack},
		"text track":                 {secondTrack(h("text"), stsd(entry("text", 30))), ErrNonVideoTrack},
		"sbtl track":                 {secondTrack(h("sbtl"), stsd(entry("tx3g", 30))), ErrNonVideoTrack},
		"closed captions":            {secondTrack(h("clcp"), stsd(entry("c608", 8))), ErrNonVideoTrack},
		"metadata track":             {secondTrack(h("meta"), stsd(entry("mebx", 8))), ErrNonVideoTrack},
		"hint track":                 {secondTrack(h("hint"), stsd(entry("rtp ", 8))), ErrNonVideoTrack},
		"AAC in a video track":       {secondTrack(h("vide"), stsd(entry("mp4a", 28))), ErrUnsupportedCodec},
		"unknown video format":       {secondTrack(h("vide"), stsd(entry("xyz1", 78))), ErrUnsupportedCodec},
		"timecode track with avc1":   {secondTrack(h("tmcd"), avc1), ErrUnsupportedCodec},
		"two sample descriptions":    {secondTrack(h("vide"), stsd(entry("avc1", 78), entry("avc1", 78))), ErrUnsupportedCodec},
		"stsd version 1":             {secondTrack(h("vide"), mp4Box("stsd", []byte{1, 0, 0, 0}, u32(1), entry("avc1", 78))), ErrUnsupportedCodec},
		"entry short of stsd":        {secondTrack(h("vide"), mp4Box("stsd", u32(0), u32(1), entry("avc1", 78), make([]byte, 8))), ErrMalformed},
		"two stsd boxes":             {secondTrack(h("vide"), avc1, avc1), ErrMalformed},
		"no stsd":                    {secondTrack(h("vide")), ErrMalformed},
		"no hdlr":                    {secondTrack(nil, avc1), ErrMalformed},
		"two hdlr":                   {secondTrack(h("vide", "vide"), avc1), ErrMalformed},
		"short hdlr":                 {secondTrack([][]byte{mp4Box("hdlr", u32(0), u32(0))}, avc1), ErrMalformed},
	} {
		got, err := probe(tc.file)
		if tc.want == nil && (err != nil || got.Duration != 2*time.Second) {
			t.Errorf("%s = %+v, %v; want 2 s", name, got, err)
		}
		if tc.want != nil && !errors.Is(err, tc.want) {
			t.Errorf("%s = %+v, %v; want %v", name, got, err, tc.want)
		}
		// Only a sound track is reported as audio.
		if tc.want == ErrNonVideoTrack && errors.Is(err, ErrAudioTrack) {
			t.Errorf("%s = %v; reported as an audio track", name, err)
		}
	}
	// An esds outside a sample entry (ffmpeg reads it wherever it is) is
	// refused by the placement scan.
	hidden := secondTrack(h("vide"), avc1, mp4Box("esds", make([]byte, 20)))
	if _, err := probe(hidden); !errors.Is(err, ErrUnsupportedStructure) {
		t.Errorf("esds in stbl: %v; want ErrUnsupportedStructure", err)
	}
}

func TestProbeMP4ChunkOffsetsFillBox(t *testing.T) {
	// Two samples of 1 s, one per chunk; stco counts two chunks.
	file := func(stco []byte) []byte {
		table := mp4Box("stbl", videoStsd(), stts(2, 1000), stsz(2),
			mp4Box("stsc", u32(0), u32(1), u32(1), u32(1), u32(1)), stco)
		return bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 2000), trak(tkhd0(2000), mdia(1000, 2000, table))), mdat(8)}, nil)
	}
	if got, err := probe(file(mp4Box("stco", u32(0), u32(2), u32(0), u32(0)))); err != nil || got.Duration != 2*time.Second {
		t.Fatalf("two entries = %+v, %v; want 2 s", got, err)
	}
	for name, stco := range map[string][]byte{
		"one entry for two chunks": mp4Box("stco", u32(0), u32(2), u32(0)),
		"three entries for two":    mp4Box("stco", u32(0), u32(2), u32(0), u32(0), u32(0)),
		"co64 one entry for two":   mp4Box("co64", u32(0), u32(2), u64(0)),
	} {
		if _, err := probe(file(stco)); !errors.Is(err, ErrMalformed) {
			t.Errorf("%s: %v; want ErrMalformed", name, err)
		}
	}
}

// Every box type the ffmpeg 8.1.x mov demuxer applies wherever it sits
// (placementTypes) is refused outside its checked place, iacb included:
// ffmpeg writes IAMF audio parameters into the last stream from an iacb
// anywhere in moov.
func TestProbeMP4PlacementTypesAnywhere(t *testing.T) {
	base := testFile(t, "base.mp4")
	iacb := mp4Box("iacb", []byte{1, 20}, make([]byte, 20))
	for name, f := range map[string][]byte{
		"iacb at trak end":  insertBox(t, base, iacb, "moov", "trak"),
		"iacb at stbl end":  insertBox(t, base, iacb, "moov", "trak", "mdia", "minf", "stbl"),
		"iacb at moov end":  insertBox(t, base, iacb, "moov"),
		"iacb in trak udta": insertBox(t, base, mp4Box("udta", iacb), "moov", "trak"),
		"mdat in trak":      insertBox(t, base, mdat(16), "moov", "trak"),
		"mdat in minf":      insertBox(t, base, mdat(16), "moov", "trak", "mdia", "minf"),
		"colr at moov end":  insertBox(t, base, mp4Box("colr", []byte("nclx"), make([]byte, 7)), "moov"),
		"dref at trak end":  insertBox(t, base, mp4Box("dref", u32(0), u32(0)), "moov", "trak"),
		"chap reference":    insertBox(t, base, mp4Box("tref", mp4Box("chap", u32(1))), "moov", "trak"),
	} {
		if got, err := probe(f); !errors.Is(err, ErrUnsupportedStructure) {
			t.Errorf("%s = %+v, %v; want ErrUnsupportedStructure", name, got, err)
		}
	}
	for typ := range placementTypes {
		ext := mp4Box(typ, make([]byte, 16))
		for _, path := range [][]string{{"moov"}, {"moov", "trak"}, {"moov", "trak", "mdia", "minf", "stbl"}} {
			if got, err := probe(insertBox(t, base, ext, path...)); err == nil {
				t.Errorf("%q at the end of %v = %+v; want a refusal", typ, path, got)
			}
		}
	}
}

// Metadata that ffmpeg reads only as text or as a cover picture passes
// even when it spells a scanned box name: an XMP_ packet in udta and an
// iTunes cover item. The same words elsewhere in udta are refused.
func TestProbeMP4MetadataWords(t *testing.T) {
	base := testFile(t, "base.mp4")
	xmp := mp4Box("XMP_", []byte(`<x:xmpmeta><stEvt:changed>/</stEvt:changed><dc:title>chapter, calendar, wave, iacb</dc:title></x:xmpmeta>`))
	cover := isoMeta(mp4Box("ilst", mp4Box("covr", mp4Box("data", u32(13), u32(0), make([]byte, 16)))))
	for name, f := range map[string][]byte{
		"XMP_ in moov udta": insertBox(t, base, mp4Box("udta", xmp), "moov"),
		"XMP_ in trak udta": insertBox(t, base, mp4Box("udta", xmp), "moov", "trak"),
		"cover art":         insertBox(t, base, mp4Box("udta", cover), "moov"),
	} {
		if got, err := probe(f); err != nil || got.Duration != 2*time.Second {
			t.Errorf("%s = %+v, %v; want 2 s", name, got, err)
		}
	}
	// Outside udta the packet is not text to ffmpeg, and a udta child it
	// parses as a box is not text either.
	for name, f := range map[string][]byte{
		"XMP_ in trak":      insertBox(t, base, xmp, "moov", "trak"),
		"iacb after XMP_":   insertBox(t, base, mp4Box("udta", xmp, mp4Box("iacb", make([]byte, 8))), "moov"),
		"iacb in udta XMPx": insertBox(t, base, mp4Box("udta", mp4Box("XMPx", mp4Box("iacb", make([]byte, 8)))), "moov"),
		"iacb in udta free": insertBox(t, base, mp4Box("udta", mp4Box("free", mp4Box("iacb", make([]byte, 8)))), "moov"),
	} {
		if got, err := probe(f); !errors.Is(err, ErrUnsupportedStructure) {
			t.Errorf("%s = %+v, %v; want ErrUnsupportedStructure", name, got, err)
		}
	}
}

// A video sample entry may carry only the extensions in
// videoEntryChildren, with no nesting.
func TestProbeMP4VideoEntryChildren(t *testing.T) {
	entry := func(format string, ext ...[]byte) []byte {
		return mp4Box("stsd", u32(0), u32(1), mp4Box(format, append([][]byte{make([]byte, 78)}, ext...)...))
	}
	file := func(stsd []byte) []byte { return secondTrack([][]byte{hdlr("vide")}, stsd) }
	box := func(typ string, n int) []byte { return mp4Box(typ, make([]byte, n)) }
	iacb := mp4Box("iacb", []byte{1, 20}, make([]byte, 20))
	ipod := mp4Box("uuid", ipodUUID[:], u32(0))
	for name, tc := range map[string]struct {
		file []byte
		want error
	}{
		"avcC, btrt, pasp, colr":  {file(entry("avc1", box("avcC", 16), box("btrt", 12), box("pasp", 8), mp4Box("colr", []byte("nclx"), make([]byte, 7)))), nil},
		"hvcC with Dolby Vision":  {file(entry("hvc1", box("hvcC", 23), box("dvcC", 24))), nil},
		"ProRes with colr, fiel":  {file(entry("apcn", mp4Box("colr", []byte("nclc"), make([]byte, 6)), box("fiel", 2), box("pasp", 8))), nil},
		"H.263 with d263":         {file(entry("h263", box("d263", 7))), nil},
		"ipod uuid":               {file(entry("avc1", box("avcC", 16), ipod, box("pasp", 8))), nil},
		"zero terminator":         {file(entry("avc1", box("avcC", 16), make([]byte, 4))), nil},
		"other uuid":              {file(entry("avc1", box("avcC", 16), mp4Box("uuid", make([]byte, 20)))), ErrUnsupportedCodec},
		"nonzero tail":            {file(entry("avc1", box("avcC", 16), []byte{0, 0, 0, 1})), ErrUnsupportedCodec},
		"unknown child":           {file(entry("avc1", box("avcC", 16), box("abcd", 8))), ErrUnsupportedCodec},
		"iacb in avc1":            {file(entry("avc1", iacb)), ErrUnsupportedCodec},
		"iacb in jpeg":            {file(entry("jpeg", box("fiel", 2), iacb)), ErrUnsupportedCodec},
		"iacb in ProRes":          {file(entry("apcn", iacb)), ErrUnsupportedCodec},
		"iacb in entry sinf":      {file(entry("avc1", box("avcC", 16), mp4Box("sinf", iacb))), ErrUnsupportedCodec},
		"iacb in entry sinf/schi": {file(entry("avc1", mp4Box("sinf", mp4Box("schi", iacb)))), ErrUnsupportedCodec},
		"empty sinf":              {file(entry("avc1", box("sinf", 0))), ErrUnsupportedCodec},
		"wave with btrt":          {file(entry("avc1", mp4Box("wave", box("btrt", 12)))), ErrUnsupportedCodec},
		"two esds":                {file(entry("mp4v", esdsBox(0x20, 0x04), esdsBox(0x20, 0x04))), ErrUnsupportedCodec},
	} {
		got, err := probe(tc.file)
		if tc.want == nil && (err != nil || got.Duration != 2*time.Second) {
			t.Errorf("%s = %+v, %v; want 2 s", name, got, err)
		}
		if tc.want != nil && !errors.Is(err, tc.want) {
			t.Errorf("%s = %+v, %v; want %v", name, got, err, tc.want)
		}
	}
}

// The ES_Descriptor is read the way ffmpeg reads it: each optional field
// its flags name is skipped before the decoder configuration. Each case
// pairs a layout that passes only when the skip is right with one where
// only a wrong skip finds a visual configuration.
func TestProbeMP4ESDescriptor(t *testing.T) {
	visual := []byte{4, 13, 0x20, 0x04<<2 | 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	decoy := []byte{4, 13, 0x20, 0x04<<2 | 1} // a configuration at the wrong offset
	es := func(length []byte, flags byte, rest ...[]byte) []byte {
		body := append(append(append([]byte{3}, length...), 0, 1, flags), bytes.Join(rest, nil)...)
		return mp4Box("esds", u32(0), body)
	}
	file := func(esds []byte) []byte {
		return secondTrack([][]byte{hdlr("vide")}, mp4Box("stsd", u32(0), u32(1), mp4Box("mp4v", make([]byte, 78), esds)))
	}
	for name, tc := range map[string]struct {
		esds []byte
		ok   bool
	}{
		"dependsOn skipped":        {es([]byte{20}, 0x80, []byte{0xff, 0xff}, visual), true},
		"dependsOn not read":       {es([]byte{20}, 0x80, decoy[:2], decoy[2:]), false},
		"URL skipped":              {es([]byte{21}, 0x40, []byte{2, 0xff, 0xff}, visual), true},
		"URL length only skipped":  {es([]byte{21}, 0x40, []byte{2}, decoy[:2], decoy[2:]), false},
		"OCR stream skipped":       {es([]byte{20}, 0x20, []byte{0xff, 0xff}, visual), true},
		"OCR stream not read":      {es([]byte{20}, 0x20, decoy[:2], decoy[2:]), false},
		"all three skipped":        {es([]byte{24}, 0xe0, []byte{0xff, 0xff, 1, 0xff, 0xff, 0xff}, visual), true},
		"four-byte lengths":        {es([]byte{0x80, 0x80, 0x80, 18}, 0, []byte{4, 0x80, 0x80, 0x80, 13}, visual[2:]), true},
		"not an ES_Descriptor":     {mp4Box("esds", u32(0), []byte{5, 18, 0, 1, 0}, visual), false},
		"truncated ES_Descriptor":  {mp4Box("esds", u32(0), []byte{3, 5, 0, 1}), false},
		"truncated after the URL":  {es([]byte{5}, 0x40, []byte{9}), false},
		"decoder config truncated": {es([]byte{5}, 0, []byte{4, 13, 0x20}), false},
	} {
		got, err := probe(file(tc.esds))
		if tc.ok && (err != nil || got.Duration != 2*time.Second) {
			t.Errorf("%s = %+v, %v; want 2 s", name, got, err)
		}
		if !tc.ok && !errors.Is(err, ErrUnsupportedCodec) {
			t.Errorf("%s = %+v, %v; want ErrUnsupportedCodec", name, got, err)
		}
	}
}

// iTunes and mdta values that ffmpeg reads only as text pass whatever
// words they hold; anything ffmpeg may parse as boxes stays scanned.
func TestProbeMP4IlstValues(t *testing.T) {
	base := testFile(t, "base.mp4")
	value := func(typ uint32, text []byte) []byte { return mp4Box("data", u32(typ), u32(0), text) }
	item := func(typ, text string) []byte { return mp4Box(typ, value(1, []byte(text))) }
	mdtaMeta := func(keys []string, items ...[]byte) []byte {
		var k [][]byte
		for _, key := range keys {
			k = append(k, mp4Box("mdta", []byte(key)))
		}
		return qtMeta(mp4Box("keys", u32(0), u32(uint32(len(keys))), bytes.Join(k, nil)), mp4Box("ilst", items...))
	}
	elst := replayElst(nil)
	titles := []string{"My channel intro", "Calendar promo", "Ocean wave", "Palace tour", "Legendary",
		"the next chapter", "currency exchange", "agenda", "microwave test", "Episode about the calendar"}
	for _, title := range titles {
		for name, udta := range map[string][]byte{
			"ilst title":       mp4Box("udta", isoMeta(mp4Box("ilst", item("\xa9nam", title), item("desc", title)))),
			"ilst UTF-16":      mp4Box("udta", isoMeta(mp4Box("ilst", mp4Box("\xa9cmt", value(2, []byte(title)))))),
			"QuickTime meta":   mp4Box("udta", qtMeta(mp4Box("ilst", item("\xa9nam", title)))),
			"mdta comment":     mdtaMeta([]string{"com.apple.quicktime.comment"}, mp4Box("\x00\x00\x00\x01", value(1, []byte(title)))),
			"mdta in udta":     mp4Box("udta", mdtaMeta([]string{"com.apple.quicktime.title"}, mp4Box("\x00\x00\x00\x01", value(1, []byte(title))))),
			"cover and title":  mp4Box("udta", isoMeta(mp4Box("ilst", mp4Box("covr", value(14, make([]byte, 16))), item("\xa9nam", title)))),
			"title after mdta": mdtaMeta([]string{"com.apple.quicktime.title"}, mp4Box("\x00\x00\x00\x01", value(1, []byte("x"+title)))),
		} {
			for _, path := range [][]string{{"moov"}, {"moov", "trak"}} {
				if name == "cover and title" && len(path) == 2 {
					continue
				}
				if got, err := probe(insertBox(t, base, udta, path...)); err != nil || got.Duration != 2*time.Second {
					t.Errorf("%s %q in %v = %+v, %v; want 2 s", name, title, path, got, err)
				}
			}
		}
	}
	// Still scanned: an item type ffmpeg parses as a box (the hidden elst
	// behind an item named meta, or wide), covr, other value types, a
	// value that does not exactly fill its item or has a 0 or 64-bit
	// size, a text value after the first child, an ilst outside a meta,
	// and a meta walked from a misplaced hdlr.
	hdlr := mp4Box("hdlr", make([]byte, 8), []byte("mdir"), make([]byte, 13))
	hidden := append(append([]byte{}, hdlr...), elst...)
	dataLarge := append(append(u32(1), []byte("data")...), u64(uint64(16+8+len(elst)))...)
	dataLarge = append(append(dataLarge, u32(1)...), append(u32(0), elst...)...)
	dataZero := append(append(u32(0), []byte("data")...), append(append(u32(1), u32(0)...), elst...)...)
	for name, f := range map[string][]byte{
		"meta item":            insertBox(t, base, mp4Box("udta", isoMeta(mp4Box("ilst", mp4Box("meta", value(1, hidden))))), "moov"),
		"meta item in mdta":    insertBox(t, base, mdtaMeta([]string{"k"}, mp4Box("meta", value(1, hidden))), "moov"),
		"wide item":            insertBox(t, base, mp4Box("udta", isoMeta(mp4Box("ilst", mp4Box("wide", value(1, elst))))), "moov"),
		"covr text":            insertBox(t, base, mp4Box("udta", isoMeta(mp4Box("ilst", mp4Box("covr", value(1, elst))))), "moov"),
		"value type 0":         insertBox(t, base, mp4Box("udta", isoMeta(mp4Box("ilst", mp4Box("\xa9nam", value(0, elst))))), "moov"),
		"value type 4":         insertBox(t, base, mp4Box("udta", isoMeta(mp4Box("ilst", mp4Box("\xa9nam", value(4, elst))))), "moov"),
		"JPEG value":           insertBox(t, base, mp4Box("udta", isoMeta(mp4Box("ilst", mp4Box("\xa9nam", value(13, elst))))), "moov"),
		"trailing bytes":       insertBox(t, base, mp4Box("udta", isoMeta(mp4Box("ilst", mp4Box("\xa9nam", value(1, []byte("a")), elst)))), "moov"),
		"value size 0":         insertBox(t, base, mp4Box("udta", isoMeta(mp4Box("ilst", mp4Box("\xa9nam", dataZero)))), "moov"),
		"value 64-bit size":    insertBox(t, base, mp4Box("udta", isoMeta(mp4Box("ilst", mp4Box("\xa9nam", dataLarge)))), "moov"),
		"second data child":    insertBox(t, base, mp4Box("udta", isoMeta(mp4Box("ilst", mp4Box("\xa9nam", mp4Box("name", []byte("x")), value(1, elst))))), "moov"),
		"ilst in udta":         insertBox(t, base, mp4Box("udta", mp4Box("ilst", item("\xa9nam", "channel"))), "moov"),
		"ilst in minf":         insertBox(t, base, mp4Box("ilst", item("\xa9nam", "x")), "moov", "trak", "mdia", "minf"),
		"value then padding":   insertBox(t, base, mp4Box("udta", isoMeta(mp4Box("ilst", mp4Box("\xa9nam", value(1, elst), make([]byte, 4))))), "moov"),
		"64-bit item":          insertBox(t, base, mp4Box("udta", isoMeta(mp4Box("ilst", mp4LargeBox("\xa9nam", value(1, elst))))), "moov"),
		"elst item after text": insertBox(t, base, mp4Box("udta", isoMeta(mp4Box("ilst", item("\xa9nam", "a"), elst))), "moov"),
		"hdlr tag as version":  insertBox(t, base, mp4Box("udta", mp4Box("meta", []byte("hdlr"), hdlr, mp4Box("ilst", item("\xa9nam", "channel")))), "moov"),
		"hdlr at meta offset":  insertBox(t, base, mp4Box("udta", mp4Box("meta", make([]byte, 8), hdlr, mp4Box("ilst", item("\xa9nam", "channel")))), "moov"),
	} {
		if got, err := probe(f); !errors.Is(err, ErrUnsupportedStructure) {
			t.Errorf("%s = %+v, %v; want ErrUnsupportedStructure", name, got, err)
		}
	}
	// A picture item in a trak's metadata: ffmpeg adds the picture stream
	// mid-trak and applies the trak's later boxes to it. At movie level
	// it passes.
	cover := mp4Box("udta", isoMeta(mp4Box("ilst", mp4Box("covr", value(13, make([]byte, 16))))))
	artwork := mdtaMeta([]string{"com.apple.quicktime.artwork"}, mp4Box("\x00\x00\x00\x01", value(14, make([]byte, 16))))
	for name, f := range map[string][]byte{
		"cover in trak udta":   insertBox(t, base, cover, "moov", "trak"),
		"artwork in trak meta": insertBox(t, base, artwork, "moov", "trak"),
		"JPEG artwork in trak": insertBox(t, base, mdtaMeta([]string{"k"}, mp4Box("\x00\x00\x00\x01", value(13, make([]byte, 16)))), "moov", "trak"),
		"BMP artwork in trak":  insertBox(t, base, mdtaMeta([]string{"k"}, mp4Box("\x00\x00\x00\x01", value(27, make([]byte, 16)))), "moov", "trak"),
		"covr of no image":     insertBox(t, base, mp4Box("udta", isoMeta(mp4Box("ilst", mp4Box("covr", value(1, nil))))), "moov", "trak"),
	} {
		if got, err := probe(f); !errors.Is(err, ErrUnsupportedStructure) {
			t.Errorf("%s = %+v, %v; want ErrUnsupportedStructure", name, got, err)
		}
	}
	for name, f := range map[string][]byte{
		"cover in moov udta":   insertBox(t, base, cover, "moov"),
		"artwork in moov meta": insertBox(t, base, artwork, "moov"),
	} {
		if got, err := probe(f); err != nil || got.Duration != 2*time.Second {
			t.Errorf("%s = %+v, %v; want 2 s", name, got, err)
		}
	}
}
