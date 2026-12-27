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
