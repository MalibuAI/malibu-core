package router

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/jpeg"
	"net/http"
	"strings"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// ---- crafted inputs (synthetic, built in memory) ------------------------

func riffWebP(chunks ...[]byte) []byte {
	body := []byte("WEBP")
	for _, c := range chunks {
		body = append(body, c...)
	}
	out := []byte("RIFF")
	out = binary.LittleEndian.AppendUint32(out, uint32(len(body)))
	return append(out, body...)
}

func webpChunk(typ string, payload []byte) []byte {
	c := append([]byte(typ), binary.LittleEndian.AppendUint32(nil, uint32(len(payload)))...)
	c = append(c, payload...)
	if len(payload)%2 == 1 {
		c = append(c, 0)
	}
	return c
}

func vp8Payload(w, h int) []byte {
	p := []byte{0x10, 0x02, 0x00, 0x9d, 0x01, 0x2a}
	p = binary.LittleEndian.AppendUint16(p, uint16(w))
	p = binary.LittleEndian.AppendUint16(p, uint16(h))
	return append(p, make([]byte, 20)...)
}

func vp8lPayload(w, h int) []byte {
	bits := uint32(w-1) | uint32(h-1)<<14
	return append([]byte{0x2f}, append(binary.LittleEndian.AppendUint32(nil, bits), make([]byte, 11)...)...)
}

func vp8xPayload(flags byte, w, h int) []byte {
	p := []byte{flags, 0, 0, 0}
	le24 := func(v int) []byte { return []byte{byte(v), byte(v >> 8), byte(v >> 16)} }
	p = append(p, le24(w-1)...)
	return append(p, le24(h-1)...)
}

func pngChunk(typ string, data []byte) []byte {
	c := binary.BigEndian.AppendUint32(nil, uint32(len(data)))
	td := append([]byte(typ), data...)
	c = append(c, td...)
	return binary.BigEndian.AppendUint32(c, crc32.ChecksumIEEE(td))
}

func ihdr(w, h int) []byte {
	d := binary.BigEndian.AppendUint32(nil, uint32(w))
	d = binary.BigEndian.AppendUint32(d, uint32(h))
	return pngChunk("IHDR", append(d, 8, 0, 0, 0, 0)) // 8-bit gray
}

// splicePNG inserts extra chunks right after IHDR of a real PNG.
func splicePNG(t *testing.T, base []byte, extra ...[]byte) []byte {
	t.Helper()
	at := 8 + 8 + 13 + 4
	out := append([]byte(nil), base[:at]...)
	for _, e := range extra {
		out = append(out, e...)
	}
	return append(out, base[at:]...)
}

func jpegOfSize(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewGray(image.Rect(0, 0, w, h)), nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// jpegMarkerAt finds the first FF <m> marker in a JPEG's header.
func jpegMarkerAt(t *testing.T, b []byte, m byte) int {
	t.Helper()
	i := bytes.Index(b, []byte{0xff, m})
	if i < 0 {
		t.Fatalf("marker %x not found", m)
	}
	return i
}

func sof0(w, h int) []byte {
	seg := []byte{0xff, 0xc0, 0x00, 0x0b, 8}
	seg = binary.BigEndian.AppendUint16(seg, uint16(h))
	seg = binary.BigEndian.AppendUint16(seg, uint16(w))
	return append(seg, 1, 1, 0x11, 0)
}

func sniffOne(b []byte) (string, int, int, bool) {
	// Split into two chunks so the walkers cross a chunk boundary.
	mid := len(b) / 2
	return sniffImageChunks([][]byte{b[:mid], b[mid:]})
}

// ---- tests ---------------------------------------------------------------

func TestFrameStructureAcceptsPlainFrames(t *testing.T) {
	for name, c := range map[string]struct {
		b    []byte
		ct   string
		w, h int
	}{
		"png":        {pngOfSize(t, 40, 30), "image/png", 40, 30},
		"jpeg":       {jpegOfSize(t, 48, 32), "image/jpeg", 48, 32},
		"webp vp8":   {riffWebP(webpChunk("VP8 ", vp8Payload(5120, 2560))), "image/webp", 5120, 2560},
		"webp vp8l":  {riffWebP(webpChunk("VP8L", vp8lPayload(300, 4000))), "image/webp", 300, 4000},
		"webp vp8x":  {riffWebP(webpChunk("VP8X", vp8xPayload(0x10, 640, 480)), webpChunk("ALPH", []byte{0, 1, 2}), webpChunk("VP8 ", vp8Payload(640, 480))), "image/webp", 640, 480},
		"webp vp8xl": {riffWebP(webpChunk("VP8X", vp8xPayload(0, 64, 64)), webpChunk("ICCP", make([]byte, 40)), webpChunk("VP8L", vp8lPayload(64, 64))), "image/webp", 64, 64},
	} {
		ct, w, h, ok := sniffOne(c.b)
		if !ok || ct != c.ct || w != c.w || h != c.h {
			t.Errorf("%s: %q %dx%d ok=%v, want %s %dx%d", name, ct, w, h, ok, c.ct, c.w, c.h)
		}
	}
}

func TestFrameStructureRefusesAmbiguousFrames(t *testing.T) {
	big := jpegOfSize(t, 64, 64)
	at := jpegMarkerAt(t, big, 0xc0)
	twoSOF := append(append(append([]byte(nil), big[:at]...), sof0(8, 8)...), big[at:]...)
	sofInScan := append([]byte(nil), big[:len(big)-2]...)
	sofInScan = append(append(sofInScan, sof0(9000, 9000)...), 0xff, 0xd9)
	zeroHeight := append([]byte(nil), big...)
	binary.BigEndian.PutUint16(zeroHeight[at+5:at+7], 0)
	noSOF := append(append([]byte(nil), big[:at]...), big[at+2+int(binary.BigEndian.Uint16(big[at+2:at+4])):]...)

	png := pngOfSize(t, 8, 8)
	acTL := pngChunk("acTL", []byte{0, 0, 0, 1, 0, 0, 0, 0})
	notFirst := append(append([]byte(nil), png[:8]...), append(pngChunk("tEXt", []byte("k\x00v")), png[8:]...)...)
	cut := png[:len(png)-12] // no IEND

	for name, b := range map[string][]byte{
		"jpeg fake small SOF before the real one": twoSOF,
		"jpeg SOF inside the scan data":           sofInScan,
		"jpeg zero height (DNL)":                  zeroHeight,
		"jpeg without SOF":                        noSOF,
		"png second IHDR":                         splicePNG(t, png, ihdr(9000, 9000)),
		"png APNG acTL":                           splicePNG(t, png, acTL),
		"png fcTL":                                splicePNG(t, png, pngChunk("fcTL", make([]byte, 26))),
		"png IHDR not first":                      notFirst,
		"png without IEND":                        cut,
		"webp VP8X small canvas, large VP8":       riffWebP(webpChunk("VP8X", vp8xPayload(0, 100, 100)), webpChunk("VP8 ", vp8Payload(9000, 9000))),
		"webp VP8X small canvas, large VP8L":      riffWebP(webpChunk("VP8X", vp8xPayload(0, 100, 100)), webpChunk("VP8L", vp8lPayload(9000, 9000))),
		"webp animated VP8X":                      riffWebP(webpChunk("VP8X", vp8xPayload(webpFlagAnimation, 64, 64)), webpChunk("VP8 ", vp8Payload(64, 64))),
		"webp ANIM chunk":                         riffWebP(webpChunk("VP8X", vp8xPayload(0, 64, 64)), webpChunk("ANIM", make([]byte, 6)), webpChunk("VP8 ", vp8Payload(64, 64))),
		"webp VP8X without image":                 riffWebP(webpChunk("VP8X", vp8xPayload(0, 64, 64)), webpChunk("EXIF", make([]byte, 8))),
		"webp VP8 without start code":             riffWebP(webpChunk("VP8 ", append([]byte{0, 0, 0, 0, 0, 0}, make([]byte, 20)...))),
		"webp truncated chunk":                    riffWebP(webpChunk("VP8X", vp8xPayload(0, 64, 64)))[:24],
	} {
		if ct, w, h, ok := sniffOne(b); ok {
			t.Errorf("%s: accepted as %s %dx%d", name, ct, w, h)
		}
	}
}

func TestVideoStartFrameCraftedLargeFrameRefused(t *testing.T) {
	vr := inputRefRig(t, "")
	frame := riffWebP(webpChunk("VP8X", vp8xPayload(0, 100, 100)), webpChunk("VP8 ", vp8Payload(9000, 9000)))
	rec := vr.createWithFrame(t, frame)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "valid PNG, JPEG or WebP") {
		t.Fatalf("crafted frame: %d %s", rec.Code, rec.Body.String())
	}
	if len(vr.up.creates) != 0 {
		t.Fatalf("crafted frame reached the upstream: %d", len(vr.up.creates))
	}
	// A plain lossy WebP over the cap is refused by the cap itself.
	rec = vr.createWithFrame(t, riffWebP(webpChunk("VP8 ", vp8Payload(config.DefaultVideoInputReferenceMaxDimension+1, 16))))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "at most 4096x4096 pixels") {
		t.Fatalf("large VP8: %d %s", rec.Code, rec.Body.String())
	}
}

// insertAt returns b with ins inserted at offset i.
func insertAt(b []byte, i int, ins ...[]byte) []byte {
	out := append([]byte(nil), b[:i]...)
	for _, x := range ins {
		out = append(out, x...)
	}
	return append(out, b[i:]...)
}

func jpegSegmentBytes(m byte, payload []byte) []byte {
	seg := []byte{0xff, m}
	seg = binary.BigEndian.AppendUint16(seg, uint16(len(payload)+2))
	return append(seg, payload...)
}

func TestFrameStructureJPEGSegmentLengths(t *testing.T) {
	big := jpegOfSize(t, 64, 64)
	at := jpegMarkerAt(t, big, 0xc0)
	sofLen := 2 + int(binary.BigEndian.Uint16(big[at+2:at+4]))
	withoutSOF := append(append([]byte(nil), big[:at]...), big[at+sofLen:]...)
	table := append([]byte{0x00}, make([]byte, 64)...) // one 8-bit table

	// A visible small SOF, then a DQT whose slack after one valid table
	// carries a large SOF: decoders that read table by table would find it.
	dqtLeftover := insertAt(withoutSOF, at, sof0(8, 8), jpegSegmentBytes(0xdb, append(append([]byte(nil), table...), sof0(9000, 9000)...)))
	// The same with a DHT: one table of 1 symbol, then slack.
	dht := append(append([]byte{0x00}, append([]byte{1}, make([]byte, 15)...)...), 0x00)
	dhtLeftover := insertAt(big, at, jpegSegmentBytes(0xc4, append(append([]byte(nil), dht...), 1, 2, 3)))
	sos := jpegMarkerAt(t, big, 0xda)
	sosLong := append([]byte(nil), big...)
	binary.BigEndian.PutUint16(sosLong[sos+2:sos+4], binary.BigEndian.Uint16(big[sos+2:sos+4])+2)
	for name, b := range map[string][]byte{
		"DQT slack hides a large SOF":   dqtLeftover,
		"DHT slack":                     dhtLeftover,
		"DQT precision 2":               insertAt(big, at, jpegSegmentBytes(0xdb, append([]byte{0x20}, make([]byte, 64)...))),
		"DQT short table":               insertAt(big, at, jpegSegmentBytes(0xdb, append([]byte{0x01}, make([]byte, 63)...))),
		"DRI wrong length":              insertAt(big, at, jpegSegmentBytes(0xdd, []byte{0, 4, 0})),
		"DAC before the scan":           insertAt(big, at, jpegSegmentBytes(0xcc, []byte{0, 0})),
		"DNL before the scan":           insertAt(big, at, jpegSegmentBytes(0xdc, []byte{0, 8})),
		"SOS header length mismatch":    sosLong,
		"SOF length mismatch":           insertAt(withoutSOF, at, jpegSegmentBytes(0xc0, append(sof0(64, 64)[4:], sof0(9000, 9000)[4:7]...))), // Nc=1 but 3 extra bytes
		"arithmetic SOF (unsupported)":  insertAt(withoutSOF, at, append([]byte{0xff, 0xc9}, sof0(64, 64)[2:]...)),
		"SOF between progressive scans": insertAt(big, len(big)-2, jpegSegmentBytes(0xc4, dht), sof0(9000, 9000)),
	} {
		if ct, w, h, ok := sniffOne(b); ok {
			t.Errorf("%s: accepted as %s %dx%d", name, ct, w, h)
		}
	}
	// A valid extra DQT and a DRI of the right length are fine.
	ok := insertAt(big, at, jpegSegmentBytes(0xdb, append(append([]byte(nil), table...), append([]byte{0x11}, make([]byte, 128)...)...)), jpegSegmentBytes(0xdd, []byte{0, 0}))
	if _, w, h, good := sniffOne(ok); !good || w != 64 || h != 64 {
		t.Fatalf("valid tables refused: %dx%d %v", w, h, good)
	}
}

func TestFrameStructureJPEGHonestUploads(t *testing.T) {
	small := jpegOfSize(t, 64, 48)
	large := jpegOfSize(t, 640, 480)
	trailer := make([]byte, 64<<10)
	for i := range trailer {
		trailer[i] = byte((i * 2654435761) >> 13) // deterministic noise
	}
	copy(trailer[100:], sof0(9000, 9000)) // and a SOF-looking sequence
	if !bytes.Contains(trailer, []byte{0xff, 0xc0}) {
		t.Fatal("trailer has no FF C0 pair; the test would prove nothing")
	}
	at := jpegMarkerAt(t, small, 0xc0)
	for name, b := range map[string][]byte{
		"random bytes after EOI (motion photo)": append(append([]byte(nil), small...), trailer...),
		"zeros after EOI":                       append(append([]byte(nil), small...), make([]byte, 1000)...),
		"stray bytes between segments":          insertAt(small, at, []byte{0x00, 0x00}),
		"fill bytes before a marker":            insertAt(small, at, []byte{0xff, 0xff}),
		"APP segment holding a thumbnail":       insertAt(small, at, jpegSegmentBytes(0xe1, append([]byte("Exif\x00\x00"), large...))),
	} {
		ct, w, h, ok := sniffOne(b)
		if !ok || ct != "image/jpeg" || w != 64 || h != 48 {
			t.Errorf("%s: %q %dx%d ok=%v, want 64x48", name, ct, w, h, ok)
		}
	}
	// Anything after the EOI (a second picture, after any stray byte, a
	// gain map, a video) is cut off: only the first image is kept.
	for name, b := range map[string][]byte{
		"second JPEG after EOI":            append(append([]byte(nil), small...), large...),
		"second JPEG after one stray byte": append(append(append([]byte(nil), small...), 0x01), large...),
		"second JPEG after zero padding":   append(append(append([]byte(nil), small...), make([]byte, 16)...), large...),
		"malformed JPEG after EOI":         append(append([]byte(nil), small...), 0xff, 0xd8, 0xff, 0xc0, 0x00),
	} {
		ct, w, h, frame, err := sniffStartFrame([][]byte{b[:len(b)/3], b[len(b)/3:]})
		if err != nil || ct != "image/jpeg" || w != 64 || h != 48 || !bytes.Equal(bytes.Join(frame, nil), small) {
			t.Errorf("%s: %q %dx%d err=%v kept %d bytes, want 64x48 and %d bytes", name, ct, w, h, err, len(bytes.Join(frame, nil)), len(small))
		}
	}
	if _, _, _, ok := sniffOne(insertAt(small, at, make([]byte, jpegJunkMax+2))); ok {
		t.Fatal("unbounded junk accepted")
	}
}

func TestFrameStructureWebPStrictness(t *testing.T) {
	interframe := vp8Payload(64, 64)
	interframe[0] |= 1
	version := vp8lPayload(64, 64)
	version[4] |= 0x20 // version bits
	short := riffWebP(webpChunk("VP8 ", vp8Payload(64, 64)))
	binary.LittleEndian.PutUint32(short[4:8], binary.LittleEndian.Uint32(short[4:8])-4)
	for name, b := range map[string][]byte{
		"VP8 interframe":                riffWebP(webpChunk("VP8 ", interframe)),
		"VP8L version not 0":            riffWebP(webpChunk("VP8L", version)),
		"RIFF size shorter than chunks": short,
		"simple VP8 then a chunk":       riffWebP(webpChunk("VP8 ", vp8Payload(64, 64)), webpChunk("EXIF", make([]byte, 4))),
		"simple VP8 then VP8X":          riffWebP(webpChunk("VP8 ", vp8Payload(64, 64)), webpChunk("VP8X", vp8xPayload(0, 9000, 9000))),
		"VP8X with two images":          riffWebP(webpChunk("VP8X", vp8xPayload(0, 64, 64)), webpChunk("VP8 ", vp8Payload(64, 64)), webpChunk("VP8 ", vp8Payload(64, 64))),
	} {
		if ct, w, h, ok := sniffOne(b); ok {
			t.Errorf("%s: accepted as %s %dx%d", name, ct, w, h)
		}
	}
	// Still image, then an animation frame: refused as animated.
	stillThenANMF := riffWebP(webpChunk("VP8X", vp8xPayload(0, 64, 64)), webpChunk("VP8 ", vp8Payload(64, 64)), webpChunk("ANMF", make([]byte, 24)))
	if _, _, _, _, err := sniffStartFrame([][]byte{stillThenANMF}); err != errFrameAnimated {
		t.Fatalf("still then ANMF: %v", err)
	}
	// An odd-sized chunk with its pad byte is fine; without it, it is not.
	odd := riffWebP(webpChunk("VP8L", append(vp8lPayload(64, 64), 0)))
	if _, w, _, ok := sniffOne(odd); !ok || w != 64 {
		t.Fatalf("odd chunk with pad byte refused")
	}
	noPad := append([]byte(nil), odd[:len(odd)-1]...)
	binary.LittleEndian.PutUint32(noPad[4:8], uint32(len(noPad)-8))
	plusOne := append([]byte(nil), riffWebP(webpChunk("VP8 ", vp8Payload(64, 64)))...)
	binary.LittleEndian.PutUint32(plusOne[4:8], binary.LittleEndian.Uint32(plusOne[4:8])+1)
	cutTrailer := append(riffWebP(webpChunk("VP8X", vp8xPayload(0, 64, 64)), webpChunk("VP8 ", vp8Payload(64, 64))), []byte("EXIF\xff\xff\x00\x00")...)
	cutTrailer = append(cutTrailer, make([]byte, 16)...)
	binary.LittleEndian.PutUint32(cutTrailer[4:8], uint32(len(cutTrailer)-8))
	noShow := vp8Payload(64, 64)
	noShow[0] &^= 0x10
	version7 := vp8Payload(64, 64)
	version7[0] |= 7 << 1
	for name, b := range map[string][]byte{
		"odd chunk without pad byte":  noPad,
		"RIFF size one past the file": plusOne,
		"chunk cut short at the end":  cutTrailer,
		"VP8 frame not shown":         riffWebP(webpChunk("VP8 ", noShow)),
		"VP8 version 7":               riffWebP(webpChunk("VP8 ", version7)),
	} {
		if ct, w, h, ok := sniffOne(b); ok {
			t.Errorf("%s: accepted as %s %dx%d", name, ct, w, h)
		}
	}
}

func TestVideoStartFrameAnimatedMessage(t *testing.T) {
	vr := inputRefRig(t, "")
	apng := splicePNG(t, pngOfSize(t, 8, 8), pngChunk("acTL", []byte{0, 0, 0, 1, 0, 0, 0, 0}))
	anim := riffWebP(webpChunk("VP8X", vp8xPayload(webpFlagAnimation, 64, 64)), webpChunk("ANIM", make([]byte, 6)))
	for name, b := range map[string][]byte{"apng": apng, "animated webp": anim} {
		rec := vr.createWithFrame(t, b)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "must be a still PNG, JPEG or WebP image") {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
	}
}

// Between scans, segments are skipped by their length: SOF-looking bytes
// inside a COM or APPn body are data, while a real SOF marker is refused.
func TestFrameStructureJPEGBetweenScans(t *testing.T) {
	base := jpegOfSize(t, 64, 48)
	eoi := len(base) - 2
	dht := append(append([]byte{0x00}, append([]byte{1}, make([]byte, 15)...)...), 0x00)
	sos := []byte{1, 1, 0x00, 0, 63, 0}                      // one component, then Ss Se AhAl
	scan := []byte{0x12, 0xff, 0x00, 0x34, 0xff, 0xd0, 0x56} // data with stuffing and RST0
	com := jpegSegmentBytes(0xfe, sof0(9000, 9000))
	app := jpegSegmentBytes(0xe2, append([]byte("MPF\x00"), sof0(9000, 9000)...))
	multi := insertAt(base, eoi, jpegSegmentBytes(0xc4, dht), jpegSegmentBytes(0xda, sos), scan,
		com, app, jpegSegmentBytes(0xda, sos), scan)
	for name, b := range map[string][]byte{
		"multi-scan with COM and APP between scans": multi,
		"multi-scan then MPO picture after EOI":     append(append([]byte(nil), multi...), jpegOfSize(t, 32, 24)...),
	} {
		if ct, w, h, ok := sniffOne(b); !ok || ct != "image/jpeg" || w != 64 || h != 48 {
			t.Errorf("%s: %q %dx%d ok=%v", name, ct, w, h, ok)
		}
	}
	for name, b := range map[string][]byte{
		"real SOF between scans":          insertAt(base, eoi, jpegSegmentBytes(0xda, sos), scan, sof0(9000, 9000)),
		"bad SOS header between scans":    insertAt(base, eoi, jpegSegmentBytes(0xda, sos[:5])),
		"COM length past the end of file": append(append([]byte(nil), base[:eoi]...), 0xff, 0xfe, 0x40, 0x00, 1, 2),
	} {
		if _, w, h, ok := sniffOne(b); ok {
			t.Errorf("%s: accepted %dx%d", name, w, h)
		}
	}
}

// A scan header must match its frame: no 0xFF byte (a decoder that stops
// reading a bad header early would take FF C0 there as a SOF), components
// that are distinct and present in the SOF, and baseline scan parameters.
func TestFrameStructureJPEGScanHeader(t *testing.T) {
	base := jpegOfSize(t, 64, 48) // three components, ids 1, 2, 3
	sos := jpegMarkerAt(t, base, 0xda)
	eoi := len(base) - 2
	scan := []byte{0x12, 0x34}
	// Ns=1 naming component 9 (not in the SOF), then a hidden SOF in the
	// header bytes a decoder that gives up on the header would scan.
	hidden := []byte{1, 9, 0xff, 0xc0, 0x00, 0x11}
	withHeader := func(p []byte) []byte {
		n := 2 + int(binary.BigEndian.Uint16(base[sos+2:sos+4]))
		return insertAt(append(append([]byte(nil), base[:sos]...), base[sos+n:]...), sos, jpegSegmentBytes(0xda, p))
	}
	ns4 := []byte{4, 1, 0x00, 2, 0x11, 3, 0x11, 4, 0x11, 0, 63, 0}
	for name, b := range map[string][]byte{
		"hidden SOF in the first scan header":  withHeader(hidden),
		"hidden SOF in a header between scans": insertAt(base, eoi, jpegSegmentBytes(0xda, hidden), scan),
		"0xFF table selector":                  withHeader([]byte{1, 1, 0xff, 0, 63, 0}),
		"Ns=4 on a three-component image":      withHeader(ns4),
		"component not in the SOF":             withHeader([]byte{1, 7, 0x00, 0, 63, 0}),
		"repeated component":                   withHeader([]byte{2, 1, 0x00, 1, 0x00, 0, 63, 0}),
		"table selector 4":                     withHeader([]byte{1, 1, 0x40, 0, 63, 0}),
		"baseline spectral selection 0..5":     withHeader([]byte{1, 1, 0x00, 0, 5, 0}),
		"baseline successive approximation":    withHeader([]byte{1, 1, 0x00, 0, 63, 0x10}),
	} {
		if _, w, h, ok := sniffOne(b); ok {
			t.Errorf("%s: accepted %dx%d", name, w, h)
		}
	}
	f := &jpegFrame{marker: 0xc2, ids: []byte{1, 2, 3}}
	for _, c := range []struct {
		p    []byte
		want bool
	}{
		{[]byte{3, 1, 0x00, 2, 0x00, 3, 0x00, 0, 0, 0x01}, true}, // DC first scan
		{[]byte{1, 1, 0x00, 1, 5, 0x02}, true},                   // AC band
		{[]byte{1, 1, 0x00, 0, 63, 0x00}, false},                 // DC scan with Se != 0
		{[]byte{2, 1, 0x00, 2, 0x00, 1, 63, 0x00}, false},        // AC scan with two components
		{[]byte{1, 1, 0x00, 6, 5, 0x00}, false},                  // Ss > Se
		{[]byte{1, 1, 0x00, 1, 63, 0xe0}, false},                 // Ah 14
	} {
		if got := jpegSOSValid(c.p, f); got != c.want {
			t.Errorf("progressive %x: %v, want %v", c.p, got, c.want)
		}
	}
}

func TestFrameStructurePNGChunkLengthLimit(t *testing.T) {
	b := pngOfSize(t, 8, 8)
	at := bytes.Index(b, []byte("IDAT")) - 4
	huge := append([]byte(nil), b...)
	binary.BigEndian.PutUint32(huge[at:at+4], 1<<31)
	if _, _, _, ok := sniffOne(huge); ok {
		t.Fatal("chunk length past 2^31-1 accepted")
	}
}

// A PNG keeps only its bytes up to IEND and its CRC; a PNG appended after it
// is cut off. A PNG whose IEND has no CRC is refused.
func TestFrameStructurePNGKeepsOnlyTheFirstImage(t *testing.T) {
	small, large := pngOfSize(t, 8, 8), pngOfSize(t, 640, 480)
	for name, b := range map[string][]byte{
		"PNG after IEND": append(append([]byte(nil), small...), large...),
		"trailing bytes": append(append([]byte(nil), small...), "trailer"...),
	} {
		ct, w, h, frame, err := sniffStartFrame([][]byte{b})
		if err != nil || ct != "image/png" || w != 8 || h != 8 || !bytes.Equal(bytes.Join(frame, nil), small) {
			t.Errorf("%s: %q %dx%d err=%v kept %d bytes, want %d", name, ct, w, h, err, len(bytes.Join(frame, nil)), len(small))
		}
	}
	if _, _, _, ok := sniffOne(small[:len(small)-2]); ok {
		t.Fatal("IEND without its CRC accepted")
	}
	// The stored frame is the same slices, not a copy.
	b := append(append([]byte(nil), small...), large...)
	_, _, _, frame, _ := sniffStartFrame([][]byte{b})
	if len(frame) != 1 || &frame[0][0] != &b[0] {
		t.Fatal("frame was copied")
	}
}

func TestFrameStructureDHTSymbolFF(t *testing.T) {
	base := jpegOfSize(t, 64, 48)
	at := jpegMarkerAt(t, base, 0xc0)
	dht := append(append([]byte{0x00}, append([]byte{1}, make([]byte, 15)...)...), 0xff)
	if _, _, _, ok := sniffOne(insertAt(base, at, jpegSegmentBytes(0xc4, dht))); ok {
		t.Fatal("DHT with a 0xFF symbol accepted")
	}
}
