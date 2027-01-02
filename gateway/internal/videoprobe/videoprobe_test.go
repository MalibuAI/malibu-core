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

// stbl is a sample table whose stts holds (count, delta) pairs and whose
// stsz sizes exactly those samples.
func stbl(pairs ...uint32) []byte {
	var n uint32
	for i := 0; i+1 < len(pairs); i += 2 {
		n += pairs[i]
	}
	return mp4Box("stbl", stts(pairs...), stsz(n))
}

// mdia is a media box: mdhd at timescale ts, then a sample table.
func mdia(ts, dur uint32, table []byte) []byte {
	return mp4Box("mdia", mdhd0(ts, dur), mp4Box("minf", table))
}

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

// ---- WebM builders ----------------------------------------------------------

func ebmlID(id uint32) []byte {
	switch {
	case id >= 0x1000000:
		return []byte{byte(id >> 24), byte(id >> 16), byte(id >> 8), byte(id)}
	case id >= 0x10000:
		return []byte{byte(id >> 16), byte(id >> 8), byte(id)}
	case id >= 0x100:
		return []byte{byte(id >> 8), byte(id)}
	}
	return []byte{byte(id)}
}

// ebmlSize encodes n as an 8-byte vint.
func ebmlSize(n int) []byte {
	b := u64(uint64(n))
	b[0] = 0x01
	return b
}

func ebml(id uint32, payload ...[]byte) []byte {
	body := bytes.Join(payload, nil)
	return bytes.Join([][]byte{ebmlID(id), ebmlSize(len(body)), body}, nil)
}

// ebmlUnknown is an element with the 1-byte "unknown" size 0xFF.
func ebmlUnknown(id uint32, payload ...[]byte) []byte {
	return bytes.Join([][]byte{ebmlID(id), {0xFF}, bytes.Join(payload, nil)}, nil)
}

func webmHeader(docType string) []byte {
	return ebml(ebmlIDHeader, ebml(0x4286, []byte{1}), ebml(ebmlIDDocType, []byte(docType)))
}

func f64(v float64) []byte { return u64(math.Float64bits(v)) }
func f32(v float32) []byte { return u32(math.Float32bits(v)) }

// simpleBlock is a SimpleBlock on track 1 at rel ticks after its Cluster.
func simpleBlock(rel int16) []byte {
	return ebml(ebmlIDSimpleBlock, []byte{0x81, byte(uint16(rel) >> 8), byte(rel), 0x80}, make([]byte, 8))
}

// cluster is a Cluster at tc ticks holding blocks at the rel times.
func cluster(tc uint32, rels ...int16) []byte {
	parts := [][]byte{ebml(ebmlIDTimecode, u32(tc))}
	for _, r := range rels {
		parts = append(parts, simpleBlock(r))
	}
	return ebml(ebmlIDCluster, parts...)
}

// webmTracks is a Tracks element: track 1 is video (no DefaultDuration)
// unless entries are given.
func webmTracks(entries ...[]byte) []byte {
	if len(entries) == 0 {
		entries = [][]byte{trackEntry(1, 1, 0)}
	}
	return ebml(ebmlIDTracks, entries...)
}

// trackEntry is a TrackEntry; defaultDur 0 leaves DefaultDuration out.
func trackEntry(num, typ byte, defaultDur uint64, extra ...[]byte) []byte {
	parts := [][]byte{ebml(ebmlIDTrackNumber, []byte{num}), ebml(ebmlIDTrackType, []byte{typ})}
	if defaultDur != 0 {
		parts = append(parts, ebml(ebmlIDDefaultDur, u64(defaultDur)))
	}
	return ebml(ebmlIDTrackEntry, append(parts, extra...)...)
}

// webmFile is a WebM with the given Info and one Cluster at 0 ms.
func webmFile(info []byte) []byte {
	return bytes.Join([][]byte{webmHeader("webm"), ebml(ebmlIDSegment, ebml(0x114D9B74), info, webmTracks(), cluster(0, 0, 40))}, nil)
}

// webmClusters is a WebM with the given Info and Clusters.
func webmClusters(info []byte, clusters ...[]byte) []byte {
	return bytes.Join([][]byte{webmHeader("webm"), ebml(ebmlIDSegment, append([][]byte{info, webmTracks()}, clusters...)...)}, nil)
}

// ---- tests ------------------------------------------------------------------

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
		// 30 fps video and 48 kHz audio whose samples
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
	// A short video track cannot hide a long audio track.
	audio := bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 2000), track(2000),
		trak(tkhd0(2000), mdia(48000, 96000, stbl(700, 1024)))), mdat(1024)}, nil)
	if _, err := probe(audio); !errors.Is(err, ErrDurationMismatch) {
		t.Fatalf("15 s audio samples under 2 s headers: %v, want ErrDurationMismatch", err)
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
		{"track without stts", withTrak(trak(tkhd0(5000), mdia(1000, 5000, mp4Box("stbl", stsz(0))))), ErrMalformed},
		{"track without stsz", withTrak(trak(tkhd0(5000), mdia(1000, 5000, mp4Box("stbl", stts(1, 5000))))), ErrMalformed},
		{"track without mdhd", withTrak(trak(tkhd0(5000), mp4Box("mdia", mp4Box("minf", stbl(1, 5000))))), ErrMalformed},
		{"stts covers fewer samples than stsz", withTrak(trak(tkhd0(5000), mdia(1000, 5000, mp4Box("stbl", stts(1, 5000), stsz(500))))), ErrMalformed},
		{"stts entry count past the box", withTrak(trak(tkhd0(5000), mdia(1000, 5000, mp4Box("stbl", mp4Box("stts", []byte{0, 0, 0, 0}, u32(9), u32(1), u32(5000)), stsz(1))))), ErrMalformed},
		{"stts entries past its count", withTrak(trak(tkhd0(5000), mdia(1000, 5000, mp4Box("stbl", mp4Box("stts", []byte{0, 0, 0, 0}, u32(0), u32(1), u32(5000)), stsz(0))))), ErrMalformed},
		{"two stts", withTrak(trak(tkhd0(5000), mdia(1000, 5000, mp4Box("stbl", stts(1, 5000), stts(1, 1), stsz(1))))), ErrMalformed},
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
		webmClusters(ebml(ebmlIDInfo, ebml(ebmlIDTimecodeScale, u32(1000000)), ebml(ebmlIDDuration, f64(5000))), cluster(0, 0, 40), cluster(4000, 0, 900)),
	} {
		for n := 0; n < len(file); n++ {
			if info, err := probe(file[:n]); err == nil {
				t.Fatalf("a file cut to %d of %d bytes passed: %+v", n, len(file), info)
			}
		}
	}
}

func TestProbeWebM(t *testing.T) {
	cases := []struct {
		name string
		file []byte
		want time.Duration
	}{
		{"float64 duration", webmFile(ebml(ebmlIDInfo, ebml(ebmlIDTimecodeScale, u32(1000000)), ebml(ebmlIDDuration, f64(4200)))), 4200 * time.Millisecond},
		{"float32 duration", webmFile(ebml(ebmlIDInfo, ebml(ebmlIDDuration, f32(12500)))), 12500 * time.Millisecond},
		{"custom timecode scale", webmFile(ebml(ebmlIDInfo, ebml(ebmlIDTimecodeScale, []byte{0x03, 0xE8}), ebml(ebmlIDDuration, f64(6_500_000)))), 6500 * time.Millisecond},
		{"unknown-size segment", bytes.Join([][]byte{webmHeader("webm"), ebmlUnknown(ebmlIDSegment, ebml(ebmlIDInfo, ebml(ebmlIDDuration, f64(3000))), webmTracks(), cluster(0, 0))}, nil), 3 * time.Second},
		{"void before segment", bytes.Join([][]byte{webmHeader("webm"), ebml(ebmlIDVoid, make([]byte, 4)), ebml(ebmlIDSegment, ebml(ebmlIDInfo, ebml(ebmlIDDuration, f64(2000))), webmTracks(), cluster(0, 0))}, nil), 2 * time.Second},
		{"clusters up to the duration", webmClusters(ebml(ebmlIDInfo, ebml(ebmlIDDuration, f64(9000))), cluster(0, 0, 40), cluster(5000, 0, 3960)), 9 * time.Second},
		{"block group within tolerance", webmClusters(ebml(ebmlIDInfo, ebml(ebmlIDDuration, f64(2000))),
			ebml(ebmlIDCluster, ebml(ebmlIDTimecode, u32(1000)), ebml(ebmlIDBlockGroup, ebml(ebmlIDBlock, []byte{0x81, 0x05, 0xDC, 0x80}, make([]byte, 4))))), 2 * time.Second},
		{"default duration counted", webmClusters(ebml(ebmlIDInfo, ebml(ebmlIDDuration, f64(2000))), cluster(0, 0, 1960)), 2 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := probe(tc.file)
			if err != nil {
				t.Fatalf("Probe: %v", err)
			}
			want := Info{ContainerWebM, ContentTypeWebM, tc.want}
			if got != want {
				t.Fatalf("Probe = %+v, want %+v", got, want)
			}
		})
	}
}

// A WebM's Duration is the uploader's word; its Clusters must agree.
func TestProbeWebMClustersLongerThanStated(t *testing.T) {
	info := ebml(ebmlIDInfo, ebml(ebmlIDDuration, f64(2000)))
	var clusters [][]byte
	for tc := uint32(0); tc <= 45000; tc += 1000 {
		clusters = append(clusters, cluster(tc, 0))
	}
	if got, err := probe(webmClusters(info, clusters...)); !errors.Is(err, ErrDurationMismatch) {
		t.Fatalf("clusters to 45 s under a 2 s Duration = %+v, %v; want ErrDurationMismatch", got, err)
	}
	// The block timecodes count too, and a custom scale applies to them.
	if _, err := probe(webmClusters(info, cluster(0, 0, 30000))); !errors.Is(err, ErrDurationMismatch) {
		t.Fatalf("a block at 30 s under a 2 s Duration: %v", err)
	}
	blockGroup := ebml(ebmlIDCluster, ebml(ebmlIDTimecode, u32(0)), ebml(ebmlIDBlockGroup, ebml(ebmlIDBlock, []byte{0x81, 0x75, 0x30, 0x80})))
	if _, err := probe(webmClusters(info, blockGroup)); !errors.Is(err, ErrDurationMismatch) {
		t.Fatalf("a BlockGroup block at 30 s under a 2 s Duration: %v", err)
	}
	scaled := ebml(ebmlIDInfo, ebml(ebmlIDTimecodeScale, []byte{0x03, 0xE8}), ebml(ebmlIDDuration, f64(2_000_000)))
	if _, err := probe(webmClusters(scaled, cluster(2_600_000, 0))); !errors.Is(err, ErrDurationMismatch) {
		t.Fatalf("a cluster at 2.6 s (scale 1 us) under 2 s: %v", err)
	}
	coarse := ebml(ebmlIDInfo, ebml(ebmlIDTimecodeScale, u32(10_000_000)), ebml(ebmlIDDuration, f64(200)))
	if _, err := probe(webmClusters(coarse, cluster(300, 0))); !errors.Is(err, ErrDurationMismatch) {
		t.Fatalf("a cluster at 3 s (scale 10 ms) under 2 s: %v", err)
	}
	if got, err := probe(webmClusters(info, cluster(2500, 0))); err != nil || got.Duration != 2*time.Second {
		t.Fatalf("a cluster 0.5 s past = %+v, %v; want 2 s", got, err)
	}
	if _, err := probe(webmClusters(info, cluster(2501, 0))); !errors.Is(err, ErrDurationMismatch) {
		t.Fatalf("a cluster 0.501 s past: %v", err)
	}
}

func TestProbeWebMRefusals(t *testing.T) {
	info := ebml(ebmlIDInfo, ebml(ebmlIDDuration, f64(5000)))
	cases := []struct {
		name string
		file []byte
		want error
	}{
		{"no duration", webmFile(ebml(ebmlIDInfo, ebml(ebmlIDTimecodeScale, u32(1000000)))), ErrNoDuration},
		{"no info", webmFile(nil), ErrNoDuration},
		{"cluster of unknown size", bytes.Join([][]byte{webmHeader("webm"), ebmlUnknown(ebmlIDSegment, info, webmTracks(), ebmlUnknown(ebmlIDCluster, ebml(ebmlIDTimecode, u32(0))))}, nil), ErrNoDuration},
		{"no cluster", bytes.Join([][]byte{webmHeader("webm"), ebml(ebmlIDSegment, info, webmTracks())}, nil), ErrMalformed},
		{"no tracks, empty cluster", bytes.Join([][]byte{webmHeader("webm"), ebml(ebmlIDSegment, info, ebml(ebmlIDCluster, ebml(ebmlIDTimecode, u32(0))))}, nil), ErrMalformed},
		{"no tracks, empty cluster", bytes.Join([][]byte{webmHeader("webm"), ebml(ebmlIDSegment, info, ebml(ebmlIDCluster, ebml(ebmlIDTimecode, u32(0))))}, nil), ErrMalformed},
		{"no tracks", bytes.Join([][]byte{webmHeader("webm"), ebml(ebmlIDSegment, info, cluster(0, 0))}, nil), ErrMalformed},
		{"tracks after a cluster", bytes.Join([][]byte{webmHeader("webm"), ebml(ebmlIDSegment, info, cluster(0, 0), webmTracks())}, nil), ErrMalformed},
		{"two tracks elements", bytes.Join([][]byte{webmHeader("webm"), ebml(ebmlIDSegment, info, webmTracks(), webmTracks(), cluster(0, 0))}, nil), ErrMalformed},
		{"block on an unknown track", webmClusters(info, ebml(ebmlIDCluster, ebml(ebmlIDTimecode, u32(0)), ebml(ebmlIDSimpleBlock, []byte{0x82, 0, 0, 0x80}))), ErrMalformed},
		{"cluster without timecode", webmClusters(info, ebml(ebmlIDCluster, simpleBlock(0))), ErrMalformed},
		{"cluster with two timecodes", webmClusters(info, ebml(ebmlIDCluster, ebml(ebmlIDTimecode, u32(0)), ebml(ebmlIDTimecode, u32(1)))), ErrMalformed},
		{"short block", webmClusters(info, ebml(ebmlIDCluster, ebml(ebmlIDTimecode, u32(0)), ebml(ebmlIDSimpleBlock, []byte{0x81, 0x00}))), ErrMalformed},
		{"garbage in a cluster", webmClusters(info, ebml(ebmlIDCluster, ebml(ebmlIDTimecode, u32(0)), []byte{0, 0, 0})), ErrMalformed},
		{"info after clusters", bytes.Join([][]byte{webmHeader("webm"), ebml(ebmlIDSegment, webmTracks(), cluster(0, 0, 900), ebml(ebmlIDInfo, ebml(ebmlIDDuration, f64(1000))))}, nil), ErrNoDuration},
		{"two infos", webmClusters(info, ebml(ebmlIDInfo, ebml(ebmlIDDuration, f64(45000))), cluster(0, 0)), ErrMalformed},
		{"matroska doctype", bytes.Join([][]byte{webmHeader("matroska"), ebml(ebmlIDSegment, info)}, nil), ErrUnknownContainer},
		{"nan duration", webmFile(ebml(ebmlIDInfo, ebml(ebmlIDDuration, f64(math.NaN())))), ErrMalformed},
		{"negative duration", webmFile(ebml(ebmlIDInfo, ebml(ebmlIDDuration, f64(-5)))), ErrMalformed},
		{"longer than a day", webmFile(ebml(ebmlIDInfo, ebml(ebmlIDDuration, f64(1e12)))), ErrMalformed},
		{"timecode scale 0", webmFile(ebml(ebmlIDInfo, ebml(ebmlIDTimecodeScale, []byte{0}), ebml(ebmlIDDuration, f64(5)))), ErrMalformed},
		{"odd duration width", webmFile(ebml(ebmlIDInfo, ebml(ebmlIDDuration, []byte{1, 2}))), ErrMalformed},
		{"trailing bytes", append(webmFile(info), 0x42), ErrMalformed},
		{"two segments", bytes.Join([][]byte{webmHeader("webm"), ebml(ebmlIDSegment, info, webmTracks(), cluster(0, 0)), ebml(ebmlIDSegment, info, webmTracks(), cluster(0, 0))}, nil), ErrMalformed},
		{"other top-level element", bytes.Join([][]byte{webmHeader("webm"), ebml(ebmlIDCluster), ebml(ebmlIDSegment, info, webmTracks(), cluster(0, 0))}, nil), ErrMalformed},
		{"no segment", webmHeader("webm"), ErrMalformed},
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
		webmFile(ebml(ebmlIDInfo, ebml(ebmlIDTimecodeScale, u32(1000000)), ebml(ebmlIDDuration, f64(5000)))),
		webmClusters(ebml(ebmlIDInfo, ebml(ebmlIDDuration, f32(3000))), cluster(0, 0, 40), ebml(ebmlIDCluster, ebml(ebmlIDTimecode, u32(1000)), ebml(ebmlIDBlockGroup, ebml(ebmlIDBlock, []byte{0x81, 0x01, 0x00, 0x80})))),
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		info, err := probe(b)
		if err != nil {
			for _, want := range []error{ErrUnknownContainer, ErrMalformed, ErrNoDuration, ErrFragmented, ErrDurationMismatch, ErrUnsupportedTiming} {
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
		case ContentTypeMP4, ContentTypeQuickTime, ContentTypeWebM:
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
	table := mp4Box("stbl", append([][]byte{stts(1, sampleMs), stsz(1)}, extra...)...)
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

// WebM timing the probe cannot measure is refused; block durations and
// laced audio frames count toward the end time.
func TestProbeWebMTrackTiming(t *testing.T) {
	info := ebml(ebmlIDInfo, ebml(ebmlIDDuration, f64(2000)))
	seg := func(tracks []byte, clusters ...[]byte) []byte {
		return bytes.Join([][]byte{webmHeader("webm"), ebml(ebmlIDSegment, append([][]byte{info, tracks}, clusters...)...)}, nil)
	}
	laced := func(track byte, frames byte) []byte {
		return ebml(ebmlIDCluster, ebml(ebmlIDTimecode, u32(0)), ebml(ebmlIDSimpleBlock, []byte{0x80 | track, 0, 0, 0x82, frames - 1}, make([]byte, 8)))
	}
	scaled := func(f float64) []byte { return webmTracks(trackEntry(1, 1, 0, ebml(ebmlIDTrackTimeScale, f64(f)))) }
	for name, tc := range map[string]struct {
		file []byte
		want error
	}{
		"track time scale 22.5": {seg(scaled(22.5), cluster(0, 0)), ErrUnsupportedTiming},
		"track time scale 0.5":  {seg(scaled(0.5), cluster(0, 0)), ErrUnsupportedTiming},
		"laced video":           {seg(webmTracks(), laced(1, 4)), ErrUnsupportedTiming},
		// 200 laced audio frames of 20 ms: 4 s under a 2 s Duration.
		"laced audio past the duration": {seg(webmTracks(trackEntry(1, 1, 0), trackEntry(2, 2, 20_000_000)), laced(2, 200)), ErrDurationMismatch},
		"block duration 30 s": {seg(webmTracks(), ebml(ebmlIDCluster, ebml(ebmlIDTimecode, u32(0)),
			ebml(ebmlIDBlockGroup, ebml(ebmlIDBlock, []byte{0x81, 0, 0, 0}, make([]byte, 4)), ebml(ebmlIDBlockDuration, u32(30000))))), ErrDurationMismatch},
		"default duration 30 s":       {seg(webmTracks(trackEntry(1, 1, 30_000_000_000)), cluster(0, 0)), ErrDurationMismatch},
		"block group without a block": {seg(webmTracks(), ebml(ebmlIDCluster, ebml(ebmlIDTimecode, u32(0)), ebml(ebmlIDBlockGroup, ebml(ebmlIDBlockDuration, u32(10))))), ErrMalformed},
		"track number 0":              {seg(webmTracks(trackEntry(0, 1, 0)), cluster(0, 0)), ErrMalformed},
		"duplicate track number":      {seg(webmTracks(trackEntry(1, 1, 0), trackEntry(1, 2, 0)), cluster(0, 0)), ErrMalformed},
	} {
		if got, err := probe(tc.file); !errors.Is(err, tc.want) {
			t.Fatalf("%s = %+v, %v; want %v", name, got, err, tc.want)
		}
	}
	for name, file := range map[string][]byte{
		"track time scale 1":   seg(scaled(1), cluster(0, 0)),
		"laced audio in range": seg(webmTracks(trackEntry(1, 1, 0), trackEntry(2, 2, 20_000_000)), laced(2, 50)),
		"block duration in range": seg(webmTracks(), ebml(ebmlIDCluster, ebml(ebmlIDTimecode, u32(0)),
			ebml(ebmlIDBlockGroup, ebml(ebmlIDBlock, []byte{0x81, 0, 0, 0}, make([]byte, 4)), ebml(ebmlIDBlockDuration, u32(2000))))),
	} {
		if got, err := probe(file); err != nil || got.Duration != 2*time.Second {
			t.Fatalf("%s = %+v, %v; want 2 s", name, got, err)
		}
	}
}

// Real files written by ffmpeg (testdata/): plain clips and a stream-copy
// trim pass with their real length; an MP4 whose edit list replays 2 s of
// media 22 times (about 44 s decoded) and a WebM with TrackTimecodeScale
// 22.5 (about 45 s decoded) are refused, though their headers and
// ffprobe's format duration say 2 s.
func TestProbeFFmpegFiles(t *testing.T) {
	read := func(name string) []byte {
		t.Helper()
		b, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for name, want := range map[string]time.Duration{
		"base.mp4":  2 * time.Second,
		"base.webm": 2 * time.Second,
	} {
		if got, err := probe(read(name)); err != nil || got.Duration != want {
			t.Fatalf("%s = %+v, %v; want %v", name, got, err, want)
		}
	}
	// ffmpeg -ss 4 -t 2 -c copy of a 10 s clip: ffprobe reports 2.4 s
	// (GOP pre-roll is kept as samples outside the edit).
	if got, err := probe(read("trim.mp4")); err != nil || got.Duration < 2*time.Second || got.Duration > 2500*time.Millisecond {
		t.Fatalf("trim.mp4 = %+v, %v; want about 2.4 s", got, err)
	}
	for _, name := range []string{"elst22.mp4", "tts22.webm"} {
		if got, err := probe(read(name)); !errors.Is(err, ErrUnsupportedTiming) {
			t.Fatalf("%s = %+v, %v; want ErrUnsupportedTiming", name, got, err)
		}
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
		if got, err := probe(insertBox(t, f, tc.payload, tc.path...)); !errors.Is(err, ErrUnsupportedTiming) {
			t.Errorf("%s = %+v, %v; want ErrUnsupportedTiming", name, got, err)
		}
	}
	// Fragment boxes anywhere in moov are fragmented.
	for _, typ := range []string{"mvex", "moof", "traf", "trun", "tfdt", "sidx"} {
		if got, err := probe(insertBox(t, base, mp4Box("udta", mp4Box(typ)), trak...)); !errors.Is(err, ErrFragmented) {
			t.Errorf("%s in udta = %+v, %v; want ErrFragmented", typ, got, err)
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
	if got, err := probe(ext); !errors.Is(err, ErrUnsupportedTiming) {
		t.Fatalf("elst in avc1 = %+v, %v", got, err)
	}
	// A size no demuxer reads is not a box, and a timing box after moov
	// (outside any track) has no effect in ffmpeg. Honest metadata and a
	// second track pass.
	for name, f := range map[string][]byte{
		"elst of size 7":      insertBox(t, withUdta, replayElst(func(int) uint32 { return 7 }), append(trak, "udta")...),
		"ilst with text":      insertBox(t, base, mp4Box("udta", isoMeta(mp4Box("ilst", mp4Box("\xa9too", mp4Box("data", u32(1), u32(0), []byte("Lavf")))))), "moov"),
		"audio and video":     testFile(t, "av.mp4"),
		"elst after the moov": append(append([]byte{}, base...), elst...), // a top-level box
	} {
		if got, err := probe(f); err != nil || got.Duration != 2*time.Second {
			t.Errorf("%s = %+v, %v; want 2 s", name, got, err)
		}
	}
	// The two-track case: an elst in the audio track's minf.
	av := testFile(t, "av.mp4")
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
	if got, err := probe(out); !errors.Is(err, ErrUnsupportedTiming) {
		t.Errorf("elst in the audio track's minf = %+v, %v", got, err)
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
		table := mp4Box("stbl", stts(uint32(len(tc.offsets)), 2000/uint32(len(tc.offsets))), stsz(uint32(len(tc.offsets))), mp4Box("ctts", body...))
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
		if got, err := probe(insertBox(t, base, udta, "moov")); !errors.Is(err, ErrUnsupportedTiming) {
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
	if got, err := probe(f); !errors.Is(err, ErrUnsupportedTiming) {
		t.Fatalf("udta(elst) first in moov = %+v, %v", got, err)
	}
}
