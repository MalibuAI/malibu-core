package router

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"io"
)

// Start-frame structure checks (SPEC-006-R033 item 2a). The pixel cap is
// only meaningful if every decoder sees the size the gateway checked, so
// the frame's container is walked and any frame whose headers could be read
// two ways is refused: a JPEG with more than one SOF, a PNG with a second
// IHDR or animation chunks, an animated WebP, or an extended WebP whose
// canvas differs from its image. Only headers are read, never pixels.

func chunksReader(chunks [][]byte) io.Reader {
	rs := make([]io.Reader, len(chunks))
	for i, c := range chunks {
		rs[i] = bytes.NewReader(c)
	}
	return io.MultiReader(rs...)
}

// frameDimensions returns the frame's single width and height, or false
// when the structure is malformed or ambiguous.
func frameDimensions(ct string, chunks [][]byte) (width, height int, ok bool) {
	r := bufio.NewReaderSize(chunksReader(chunks), 64<<10)
	switch ct {
	case "image/jpeg":
		return jpegDimensions(r)
	case "image/png":
		return pngDimensions(r)
	case "image/webp":
		return webpFrameDimensions(r)
	}
	return 0, 0, false
}

func isJPEGSOF(m byte) bool {
	return m >= 0xc0 && m <= 0xcf && m != 0xc4 && m != 0xc8 && m != 0xcc
}

// jpegDimensions walks the markers from SOI to the first SOS and requires
// exactly one SOF with non-zero dimensions; the entropy-coded data after
// it must carry no further SOF (0xFF bytes in scan data are stuffed as
// FF 00, so FF followed by a SOF code is a real marker).
func jpegDimensions(r *bufio.Reader) (width, height int, ok bool) {
	var soi [2]byte
	if _, err := io.ReadFull(r, soi[:]); err != nil || soi != [2]byte{0xff, 0xd8} {
		return 0, 0, false
	}
	sofs := 0
	for {
		b, err := r.ReadByte()
		if err != nil || b != 0xff {
			return 0, 0, false
		}
		m := byte(0xff)
		for m == 0xff { // fill bytes
			if m, err = r.ReadByte(); err != nil {
				return 0, 0, false
			}
		}
		switch {
		case m == 0x01 || (m >= 0xd0 && m <= 0xd7):
			continue // no length
		case m == 0xd8 || m == 0xd9 || m == 0x00:
			return 0, 0, false // SOI again, EOI before any scan, or a stuffed byte
		}
		var lb [2]byte
		if _, err := io.ReadFull(r, lb[:]); err != nil {
			return 0, 0, false
		}
		n := int(binary.BigEndian.Uint16(lb[:]))
		if n < 2 {
			return 0, 0, false
		}
		if m == 0xda { // SOS: the header is done
			if sofs != 1 || width == 0 || height == 0 {
				return 0, 0, false
			}
			if jpegSOFInScan(r) {
				return 0, 0, false
			}
			return width, height, true
		}
		if isJPEGSOF(m) {
			sofs++
			if sofs > 1 || n < 8 {
				return 0, 0, false
			}
			var p [5]byte
			if _, err := io.ReadFull(r, p[:]); err != nil {
				return 0, 0, false
			}
			height = int(binary.BigEndian.Uint16(p[1:3]))
			width = int(binary.BigEndian.Uint16(p[3:5]))
			n -= 5
		}
		if _, err := r.Discard(n - 2); err != nil {
			return 0, 0, false
		}
	}
}

// jpegSOFInScan reports a SOF marker anywhere after the first SOS.
func jpegSOFInScan(r *bufio.Reader) bool {
	prevFF := false
	for {
		b, err := r.ReadByte()
		if err != nil {
			return false
		}
		if prevFF && isJPEGSOF(b) {
			return true
		}
		prevFF = b == 0xff
	}
}

// pngDimensions requires IHDR as the first chunk, refuses a second IHDR
// and the animation chunks (acTL, fcTL) anywhere, and requires IEND.
func pngDimensions(r *bufio.Reader) (width, height int, ok bool) {
	var sig [8]byte
	if _, err := io.ReadFull(r, sig[:]); err != nil || string(sig[:]) != "\x89PNG\r\n\x1a\n" {
		return 0, 0, false
	}
	first := true
	for {
		var hdr [8]byte
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return 0, 0, false // cut before IEND
		}
		n := int64(binary.BigEndian.Uint32(hdr[0:4]))
		typ := string(hdr[4:8])
		switch {
		case first && (typ != "IHDR" || n != 13):
			return 0, 0, false
		case first:
			var p [8]byte
			if _, err := io.ReadFull(r, p[:]); err != nil {
				return 0, 0, false
			}
			width = int(binary.BigEndian.Uint32(p[0:4]))
			height = int(binary.BigEndian.Uint32(p[4:8]))
			n -= 8
			first = false
		case typ == "IHDR", typ == "acTL", typ == "fcTL":
			return 0, 0, false
		case typ == "IEND":
			return width, height, width > 0 && height > 0
		}
		if _, err := r.Discard(int(n) + 4); err != nil { // data + CRC
			return 0, 0, false
		}
	}
}

const (
	webpFlagAnimation = 0x02
	webpChunkHeadMax  = 16
)

// webpFrameDimensions accepts simple lossy (VP8) and lossless (VP8L)
// files, and extended (VP8X) files that are not animated and whose image
// chunk has the canvas size.
func webpFrameDimensions(r *bufio.Reader) (width, height int, ok bool) {
	var riff [12]byte
	if _, err := io.ReadFull(r, riff[:]); err != nil || string(riff[0:4]) != "RIFF" || string(riff[8:12]) != "WEBP" {
		return 0, 0, false
	}
	typ, payload, ok := webpNextChunk(r)
	if !ok {
		return 0, 0, false
	}
	switch typ {
	case "VP8 ":
		return vp8Dimensions(payload)
	case "VP8L":
		return vp8lDimensions(payload)
	case "VP8X":
	default:
		return 0, 0, false
	}
	if len(payload) < 10 || payload[0]&webpFlagAnimation != 0 {
		return 0, 0, false
	}
	le24 := func(i int) int { return int(payload[i]) | int(payload[i+1])<<8 | int(payload[i+2])<<16 }
	cw, chh := le24(4)+1, le24(7)+1
	for {
		typ, payload, ok := webpNextChunk(r)
		if !ok {
			return 0, 0, false // no image chunk
		}
		var w, h int
		switch typ {
		case "ANIM", "ANMF", "VP8X":
			return 0, 0, false
		case "VP8 ":
			w, h, ok = vp8Dimensions(payload)
		case "VP8L":
			w, h, ok = vp8lDimensions(payload)
		default:
			continue // ICCP, ALPH, EXIF, XMP and unknown chunks
		}
		if !ok || w != cw || h != chh {
			return 0, 0, false
		}
		return w, h, true
	}
}

// webpNextChunk reads one complete RIFF chunk: its type and up to
// webpChunkHeadMax bytes of its payload; the rest (and the pad byte) is
// skipped. A chunk cut short by the end of the file is refused.
func webpNextChunk(r *bufio.Reader) (typ string, head []byte, ok bool) {
	var hdr [8]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return "", nil, false
	}
	n := int(binary.LittleEndian.Uint32(hdr[4:8]))
	k := min(n, webpChunkHeadMax)
	head = make([]byte, k)
	if _, err := io.ReadFull(r, head); err != nil {
		return "", nil, false
	}
	skip := n - k
	if _, err := r.Discard(skip); err != nil {
		return "", nil, false
	}
	if n%2 == 1 {
		// The pad byte may be missing at the very end of a file.
		_, _ = r.Discard(1)
	}
	return string(hdr[0:4]), head, true
}

// vp8Dimensions reads a lossy bitstream header: frame tag (3 bytes), start
// code 9d 01 2a, then 14-bit width and height.
func vp8Dimensions(p []byte) (width, height int, ok bool) {
	if len(p) < 10 || p[3] != 0x9d || p[4] != 0x01 || p[5] != 0x2a {
		return 0, 0, false
	}
	width = int(binary.LittleEndian.Uint16(p[6:8])) & 0x3fff
	height = int(binary.LittleEndian.Uint16(p[8:10])) & 0x3fff
	return width, height, width > 0 && height > 0
}

// vp8lDimensions reads a lossless bitstream header: signature 0x2f, then
// 14-bit width-1 and height-1.
func vp8lDimensions(p []byte) (width, height int, ok bool) {
	if len(p) < 5 || p[0] != 0x2f {
		return 0, 0, false
	}
	bits := binary.LittleEndian.Uint32(p[1:5])
	return int(bits&0x3fff) + 1, int((bits>>14)&0x3fff) + 1, true
}
