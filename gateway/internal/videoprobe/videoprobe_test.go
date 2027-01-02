package videoprobe

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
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

// mp4File is ftyp + moov(mvhd 1000 ticks/s) + mdat.
func mp4File(ms uint32) []byte {
	return bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, ms)), mdat(64)}, nil)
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

func webmFile(info []byte) []byte {
	return bytes.Join([][]byte{webmHeader("webm"), ebml(ebmlIDSegment, ebml(0x114D9B74), info, ebml(0x1F43B675, make([]byte, 32)))}, nil)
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
		{"moov at end", bytes.Join([][]byte{ftyp("isom"), mdat(256), mp4Box("moov", mvhd0(1000, 7000))}, nil),
			Info{ContainerMP4, ContentTypeMP4, 7 * time.Second}},
		{"mvhd v1", bytes.Join([][]byte{ftyp("mp42"), mp4Box("moov", mvhd1(90000, 90000*15/2)), mdat(8)}, nil),
			Info{ContainerMP4, ContentTypeMP4, 7500 * time.Millisecond}},
		{"quicktime brand", bytes.Join([][]byte{ftyp("qt  "), mp4Box("moov", mvhd0(600, 1800)), mdat(8)}, nil),
			Info{ContainerMOV, ContentTypeQuickTime, 3 * time.Second}},
		{"64-bit mdat", bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 2000)), mp4LargeBox("mdat", make([]byte, 40))}, nil),
			Info{ContainerMP4, ContentTypeMP4, 2 * time.Second}},
		{"size-0 last box", append(bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 3000))}, nil),
			append([]byte{0, 0, 0, 0, 'm', 'd', 'a', 't'}, make([]byte, 20)...)...),
			Info{ContainerMP4, ContentTypeMP4, 3 * time.Second}},
		{"track longer than movie", bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 2000), trak(tkhd0(45000))), mdat(8)}, nil),
			Info{ContainerMP4, ContentTypeMP4, 45 * time.Second}},
		{"media longer than movie", bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 2000), trak(tkhd0(2000), mp4Box("mdia", mdhd0(48000, 48000*30)))), mdat(8)}, nil),
			Info{ContainerMP4, ContentTypeMP4, 30 * time.Second}},
		{"fragmented with mehd", bytes.Join([][]byte{ftyp("iso6"), mp4Box("moov", mvhd0(1000, 0), mp4Box("mvex", mp4Box("mehd", []byte{0, 0, 0, 0}, u32(9500)))), mp4Box("moof", make([]byte, 8)), mdat(8)}, nil),
			Info{ContainerMP4, ContentTypeMP4, 9500 * time.Millisecond}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := probe(tc.file)
			if err != nil {
				t.Fatalf("Probe: %v", err)
			}
			if got != tc.want {
				t.Fatalf("Probe = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestProbeMP4Refusals(t *testing.T) {
	good := mp4File(5000)
	cases := []struct {
		name string
		file []byte
		want error
	}{
		{"fragmented without mehd", bytes.Join([][]byte{ftyp("iso6"), mp4Box("moov", mvhd0(1000, 0)), mdat(8)}, nil), ErrNoDuration},
		{"unknown mvhd duration", bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, math.MaxUint32)), mdat(8)}, nil), ErrNoDuration},
		{"timescale 0", bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(0, 5000)), mdat(8)}, nil), ErrMalformed},
		{"mdhd timescale 0", bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 5000), trak(mp4Box("mdia", mdhd0(0, 5)))), mdat(8)}, nil), ErrMalformed},
		{"longer than a day", bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd1(1, 90000)), mdat(8)}, nil), ErrMalformed},
		{"trailing bytes", append(append([]byte{}, good...), 'x', 'y', 'z'), ErrMalformed},
		{"no moov", bytes.Join([][]byte{ftyp("isom"), mdat(8)}, nil), ErrMalformed},
		{"two moov", bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 5000)), mp4Box("moov", mvhd0(1000, 5000)), mdat(8)}, nil), ErrMalformed},
		{"no mdat", bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 5000))}, nil), ErrMalformed},
		{"empty mdat", bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 5000)), mp4Box("mdat")}, nil), ErrMalformed},
		{"no mvhd", bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", trak(tkhd0(5000))), mdat(8)}, nil), ErrMalformed},
		{"two mvhd", bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 5000), mvhd0(1000, 1000)), mdat(8)}, nil), ErrMalformed},
		{"second ftyp", bytes.Join([][]byte{ftyp("isom"), ftyp("isom"), mp4Box("moov", mvhd0(1000, 5000)), mdat(8)}, nil), ErrMalformed},
		{"box past the end", append(bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 5000))}, nil), u32(1 << 20)[0], u32(1 << 20)[1], u32(1 << 20)[2], u32(1 << 20)[3], 'm', 'd', 'a', 't'), ErrMalformed},
		{"box smaller than header", append(bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 5000))}, nil), 0, 0, 0, 4, 'm', 'd', 'a', 't'), ErrMalformed},
		{"binary box type", bytes.Join([][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 5000)), mp4Box("\x00\x01\x02\x03", make([]byte, 4))}, nil), ErrMalformed},
		{"png", append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 64)...), ErrUnknownContainer},
		{"empty", nil, ErrUnknownContainer},
		{"tiny", []byte("ftyp"), ErrUnknownContainer},
		{"too many boxes", func() []byte {
			parts := [][]byte{ftyp("isom"), mp4Box("moov", mvhd0(1000, 5000)), mdat(8)}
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
		bytes.Join([][]byte{ftyp("isom"), mdat(64), mp4Box("moov", mvhd1(90000, 450000), trak(tkhd0(5000)))}, nil),
		webmFile(ebml(ebmlIDInfo, ebml(ebmlIDTimecodeScale, u32(1000000)), ebml(ebmlIDDuration, f64(5000)))),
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
		{"unknown-size segment", bytes.Join([][]byte{webmHeader("webm"), ebmlUnknown(ebmlIDSegment, ebml(ebmlIDInfo, ebml(ebmlIDDuration, f64(3000))), ebmlUnknown(0x1F43B675, make([]byte, 16)))}, nil), 3 * time.Second},
		{"void before segment", bytes.Join([][]byte{webmHeader("webm"), ebml(ebmlIDVoid, make([]byte, 4)), ebml(ebmlIDSegment, ebml(ebmlIDInfo, ebml(ebmlIDDuration, f64(2000))))}, nil), 2 * time.Second},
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

func TestProbeWebMRefusals(t *testing.T) {
	info := ebml(ebmlIDInfo, ebml(ebmlIDDuration, f64(5000)))
	cases := []struct {
		name string
		file []byte
		want error
	}{
		{"no duration", webmFile(ebml(ebmlIDInfo, ebml(ebmlIDTimecodeScale, u32(1000000)))), ErrNoDuration},
		{"no info", webmFile(nil), ErrNoDuration},
		{"cluster of unknown size before info", bytes.Join([][]byte{webmHeader("webm"), ebmlUnknown(ebmlIDSegment, ebmlUnknown(0x1F43B675, make([]byte, 8)))}, nil), ErrNoDuration},
		{"matroska doctype", bytes.Join([][]byte{webmHeader("matroska"), ebml(ebmlIDSegment, info)}, nil), ErrUnknownContainer},
		{"nan duration", webmFile(ebml(ebmlIDInfo, ebml(ebmlIDDuration, f64(math.NaN())))), ErrMalformed},
		{"negative duration", webmFile(ebml(ebmlIDInfo, ebml(ebmlIDDuration, f64(-5)))), ErrMalformed},
		{"longer than a day", webmFile(ebml(ebmlIDInfo, ebml(ebmlIDDuration, f64(1e12)))), ErrMalformed},
		{"timecode scale 0", webmFile(ebml(ebmlIDInfo, ebml(ebmlIDTimecodeScale, []byte{0}), ebml(ebmlIDDuration, f64(5)))), ErrMalformed},
		{"odd duration width", webmFile(ebml(ebmlIDInfo, ebml(ebmlIDDuration, []byte{1, 2}))), ErrMalformed},
		{"trailing bytes", append(webmFile(info), 0x42), ErrMalformed},
		{"two segments", bytes.Join([][]byte{webmHeader("webm"), ebml(ebmlIDSegment, info), ebml(ebmlIDSegment, info)}, nil), ErrMalformed},
		{"other top-level element", bytes.Join([][]byte{webmHeader("webm"), ebml(0x1F43B675), ebml(ebmlIDSegment, info)}, nil), ErrMalformed},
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

func FuzzProbe(f *testing.F) {
	seeds := [][]byte{
		mp4File(5000),
		bytes.Join([][]byte{ftyp("isom"), mdat(32), mp4Box("moov", mvhd1(90000, 450000), trak(tkhd0(5000), mp4Box("mdia", mdhd0(48000, 240000))))}, nil),
		bytes.Join([][]byte{ftyp("iso6"), mp4Box("moov", mvhd0(1000, 0), mp4Box("mvex", mp4Box("mehd", []byte{0, 0, 0, 0}, u32(9500))))}, nil),
		webmFile(ebml(ebmlIDInfo, ebml(ebmlIDTimecodeScale, u32(1000000)), ebml(ebmlIDDuration, f64(5000)))),
		bytes.Join([][]byte{webmHeader("webm"), ebmlUnknown(ebmlIDSegment, ebml(ebmlIDInfo, ebml(ebmlIDDuration, f32(3000))))}, nil),
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		info, err := probe(b)
		if err != nil {
			if !errors.Is(err, ErrUnknownContainer) && !errors.Is(err, ErrMalformed) && !errors.Is(err, ErrNoDuration) {
				t.Fatalf("unexpected error type: %v", err)
			}
			return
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
