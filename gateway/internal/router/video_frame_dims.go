package router

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
)

// Start-frame structure checks (SPEC-006-R033 item 2a). The pixel cap is
// only meaningful if every decoder sees the size the gateway checked, so
// the frame's container is walked and any frame whose headers could be read
// two ways is refused. Only headers are read, never pixels.
//   - JPEG: every segment's length must match its contents exactly (DQT,
//     DHT, DRI, SOF, SOS), only known markers may appear, there is exactly
//     one SOF, and none appears in or between scans before the first EOI.
//     Data after the first EOI (multi-picture, gain-map or motion-photo
//     trailers) is ignored, as decoders ignore it.
//   - PNG: IHDR first, IEND reached, no second IHDR, no APNG chunks.
//   - WebP: simple lossy or lossless, or extended without animation, with
//     exactly one image chunk of the canvas size; the RIFF size must match.

var (
	errFrameInvalid  = errors.New("invalid frame")
	errFrameAnimated = errors.New("animated frame")
)

func chunksReader(chunks [][]byte) io.Reader {
	rs := make([]io.Reader, len(chunks))
	for i, c := range chunks {
		rs[i] = bytes.NewReader(c)
	}
	return io.MultiReader(rs...)
}

func chunksLen(chunks [][]byte) int64 {
	var n int64
	for _, c := range chunks {
		n += int64(len(c))
	}
	return n
}

// frameDimensions returns the frame's width and height, the largest width
// and height of any image a decoder could take from the file (the pixel cap
// applies to those; they differ from the first only for a JPEG with
// appended JPEGs), or errFrameAnimated for an animated image, or
// errFrameInvalid when the structure is malformed or ambiguous.
func frameDimensions(ct string, chunks [][]byte) (width, height, maxW, maxH int, err error) {
	r := bufio.NewReaderSize(chunksReader(chunks), 64<<10)
	switch ct {
	case "image/jpeg":
		w, h, mw, mh, ok := jpegDimensions(r)
		if !ok {
			return 0, 0, 0, 0, errFrameInvalid
		}
		return w, h, mw, mh, nil
	case "image/png":
		width, height, err = pngDimensions(r)
	case "image/webp":
		width, height, err = webpFrameDimensions(r, chunksLen(chunks))
	default:
		err = errFrameInvalid
	}
	if err != nil {
		return 0, 0, 0, 0, err
	}
	return width, height, width, height, nil
}

// ---- JPEG ------------------------------------------------------------------

// The SOF markers Go's decoder supports (baseline, extended, progressive);
// sniffImageChunks also requires image.DecodeConfig to accept the frame.
func isJPEGSOF(m byte) bool { return m >= 0xc0 && m <= 0xcf && m != 0xc4 && m != 0xc8 && m != 0xcc }

func isSupportedSOF(m byte) bool { return m == 0xc0 || m == 0xc1 || m == 0xc2 }

// jpegJunkMax bounds the stray non-0xFF bytes skipped before a marker. Go's
// decoder, libjpeg and ffmpeg all skip them the same way.
const jpegJunkMax = 64

// jpegNextMarker reads the next marker code, skipping fill bytes (0xFF) and
// up to jpegJunkMax stray bytes before it.
func jpegNextMarker(r *bufio.Reader) (byte, bool) {
	for junk := 0; ; junk++ {
		b, err := r.ReadByte()
		if err != nil || junk > jpegJunkMax {
			return 0, false
		}
		if b == 0xff {
			break
		}
	}
	for {
		m, err := r.ReadByte()
		if err != nil {
			return 0, false
		}
		if m != 0xff {
			return m, true
		}
	}
}

// jpegSegment reads a segment's length and payload.
func jpegSegment(r *bufio.Reader) ([]byte, bool) {
	var lb [2]byte
	if _, err := io.ReadFull(r, lb[:]); err != nil {
		return nil, false
	}
	n := int(binary.BigEndian.Uint16(lb[:]))
	if n < 2 {
		return nil, false
	}
	p := make([]byte, n-2)
	if _, err := io.ReadFull(r, p); err != nil {
		return nil, false
	}
	return p, true
}

// jpegTablesValid checks a DQT or DHT payload holds whole tables with no
// slack: a decoder that reads table by table and then scans for the next
// marker would otherwise find markers hidden after the last table.
func jpegTablesValid(m byte, p []byte) bool {
	if len(p) == 0 {
		return false
	}
	for len(p) > 0 {
		switch m {
		case 0xdb: // DQT: Pq (precision) and Tq (id), then 64 entries of 1 or 2 bytes
			pq, tq := p[0]>>4, p[0]&0x0f
			if pq > 1 || tq > 3 {
				return false
			}
			size := 1 + 64*(1+int(pq))
			if len(p) < size {
				return false
			}
			p = p[size:]
		case 0xc4: // DHT: Tc and Th, 16 counts, then the symbols
			tc, th := p[0]>>4, p[0]&0x0f
			if tc > 1 || th > 3 || len(p) < 17 {
				return false
			}
			total := 0
			for _, c := range p[1:17] {
				total += int(c)
			}
			if total > 256 || len(p) < 17+total {
				return false
			}
			p = p[17+total:]
		default:
			return false
		}
	}
	return true
}

// jpegFrame is what the SOF declares, for checking the scan headers.
type jpegFrame struct {
	marker        byte
	width, height int
	ids           []byte // component ids, in order
}

// jpegSOSValid checks a scan header against its frame: Ns components
// (6 + 2*Ns bytes), each a distinct component of the SOF with table
// selectors up to 3, and spectral/approximation values in range for the
// frame type. A 0xFF byte is never valid in a scan header: a decoder that
// stops reading a bad header early would take it as a marker.
func jpegSOSValid(p []byte, f *jpegFrame) bool {
	if len(p) < 1 || bytes.IndexByte(p, 0xff) >= 0 {
		return false
	}
	ns := int(p[0])
	if ns < 1 || ns > 4 || ns > len(f.ids) || len(p) != 4+2*ns {
		return false
	}
	var seen [256]bool
	for i := 0; i < ns; i++ {
		id, sel := p[1+2*i], p[2+2*i]
		if seen[id] || bytes.IndexByte(f.ids, id) < 0 || sel>>4 > 3 || sel&0x0f > 3 {
			return false
		}
		seen[id] = true
	}
	ss, se, ah, al := p[1+2*ns], p[2+2*ns], p[3+2*ns]>>4, p[3+2*ns]&0x0f
	if f.marker != 0xc2 { // baseline and extended sequential: one full scan per component set
		return ss == 0 && se == 63 && ah == 0 && al == 0
	}
	switch { // progressive
	case se > 63 || ss > se || ah > 13 || al > 13:
		return false
	case ss == 0: // DC scan
		return se == 0
	default: // AC scans carry one component
		return ns == 1
	}
}

// jpegOtherSegment validates a non-SOF, non-SOS segment allowed both
// before and between scans.
func jpegOtherSegment(m byte, p []byte) bool {
	switch {
	case m >= 0xe0 && m <= 0xef, m == 0xfe: // APPn, COM: skipped by length
		return true
	case m == 0xdb, m == 0xc4:
		return jpegTablesValid(m, p)
	case m == 0xdd: // DRI
		return len(p) == 2
	}
	return false // DAC, DNL, DHP, EXP, JPGn, TEM, RSTn, ... before or between scans
}

// jpegMaxImages bounds the JPEGs walked in one file (a multi-picture
// file's primary image and the images appended after it).
const jpegMaxImages = 8

// jpegDimensions walks the primary JPEG and returns its size, and the
// largest width and height over it and any JPEG appended after its EOI
// (multi-picture, gain-map). A decoder that splits a stream at EOI/SOI
// decodes those too, so the pixel cap applies to all of them. Bytes after
// an EOI that do not start a JPEG (after any zero padding) are ignored.
func jpegDimensions(r *bufio.Reader) (width, height, maxW, maxH int, ok bool) {
	for i := 0; i < jpegMaxImages; i++ {
		w, h, eoi, ok := jpegImage(r)
		if !ok {
			return 0, 0, 0, 0, false
		}
		if i == 0 {
			width, height = w, h
		}
		maxW, maxH = max(maxW, w), max(maxH, h)
		if !eoi || !jpegNextIsSOI(r) {
			return width, height, maxW, maxH, true
		}
	}
	return 0, 0, 0, 0, false
}

// jpegNextIsSOI skips zero padding and reports whether a JPEG starts next.
func jpegNextIsSOI(r *bufio.Reader) bool {
	for {
		b, err := r.Peek(1)
		if err != nil || b[0] != 0x00 {
			break
		}
		_, _ = r.Discard(1)
	}
	b, err := r.Peek(2)
	return err == nil && b[0] == 0xff && b[1] == 0xd8
}

// jpegImage walks one JPEG's markers from SOI. Before the first scan it
// requires exactly one supported SOF; after it, entropy-coded data is
// skipped (FF 00 stuffing and RSTn) and any further segment is validated
// the same way until the EOI. A SOF anywhere after the first one is
// refused. eoi reports that the image ended at an EOI rather than at the
// end of the file.
func jpegImage(r *bufio.Reader) (width, height int, eoi, ok bool) {
	var soi [2]byte
	if _, err := io.ReadFull(r, soi[:]); err != nil || soi != [2]byte{0xff, 0xd8} {
		return 0, 0, false, false
	}
	var f *jpegFrame
	for {
		m, ok := jpegNextMarker(r)
		if !ok {
			return 0, 0, false, false // ended before the first scan
		}
		p, ok := jpegSegment(r)
		if !ok {
			return 0, 0, false, false
		}
		switch {
		case isJPEGSOF(m):
			if f != nil || !isSupportedSOF(m) || len(p) < 6 {
				return 0, 0, false, false
			}
			nc := int(p[5])
			if (nc != 1 && nc != 3 && nc != 4) || len(p) != 6+3*nc {
				return 0, 0, false, false
			}
			f = &jpegFrame{marker: m, height: int(binary.BigEndian.Uint16(p[1:3])), width: int(binary.BigEndian.Uint16(p[3:5]))}
			for i := 0; i < nc; i++ {
				id := p[6+3*i]
				if bytes.IndexByte(f.ids, id) >= 0 {
					return 0, 0, false, false
				}
				f.ids = append(f.ids, id)
			}
			if f.width == 0 || f.height == 0 {
				return 0, 0, false, false
			}
		case m == 0xda:
			if f == nil || !jpegSOSValid(p, f) {
				return 0, 0, false, false
			}
			eoi, ok := jpegScansValid(r, f)
			return f.width, f.height, eoi, ok
		case !jpegOtherSegment(m, p):
			return 0, 0, false, false
		}
	}
}

// jpegScansValid reads the scans that follow the first SOS up to the EOI.
// A cut file is accepted (decoders decode what they get, at the size
// already checked); eoi is false then.
func jpegScansValid(r *bufio.Reader, f *jpegFrame) (eoi, ok bool) {
	for {
		b, err := r.ReadByte()
		if err != nil {
			return false, true
		}
		if b != 0xff {
			continue
		}
		m, err := r.ReadByte()
		for err == nil && m == 0xff {
			m, err = r.ReadByte()
		}
		if err != nil {
			return false, true
		}
		switch {
		case m == 0x00, m >= 0xd0 && m <= 0xd7: // stuffing, restart markers
			continue
		case m == 0xd9: // EOI: the image ends here
			return true, true
		case isJPEGSOF(m):
			return false, false
		}
		p, ok := jpegSegment(r)
		if !ok {
			return false, false
		}
		if m == 0xda {
			if !jpegSOSValid(p, f) {
				return false, false
			}
			continue
		}
		if !jpegOtherSegment(m, p) {
			return false, false
		}
	}
}

// ---- PNG -------------------------------------------------------------------

// pngDimensions requires IHDR as the first chunk, refuses a second IHDR,
// refuses the animation chunks (acTL, fcTL) as animated, and requires IEND.
func pngDimensions(r *bufio.Reader) (width, height int, err error) {
	var sig [8]byte
	if _, err := io.ReadFull(r, sig[:]); err != nil || string(sig[:]) != "\x89PNG\r\n\x1a\n" {
		return 0, 0, errFrameInvalid
	}
	first := true
	for {
		var hdr [8]byte
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return 0, 0, errFrameInvalid // cut before IEND
		}
		n := int64(binary.BigEndian.Uint32(hdr[0:4]))
		if n > 1<<31-1 { // PNG's own limit on a chunk length
			return 0, 0, errFrameInvalid
		}
		typ := string(hdr[4:8])
		switch {
		case first && (typ != "IHDR" || n != 13):
			return 0, 0, errFrameInvalid
		case first:
			var p [8]byte
			if _, err := io.ReadFull(r, p[:]); err != nil {
				return 0, 0, errFrameInvalid
			}
			width = int(binary.BigEndian.Uint32(p[0:4]))
			height = int(binary.BigEndian.Uint32(p[4:8]))
			n -= 8
			first = false
		case typ == "acTL", typ == "fcTL":
			return 0, 0, errFrameAnimated
		case typ == "IHDR":
			return 0, 0, errFrameInvalid
		case typ == "IEND":
			if width <= 0 || height <= 0 {
				return 0, 0, errFrameInvalid
			}
			return width, height, nil
		}
		if _, err := r.Discard(int(n) + 4); err != nil { // data + CRC
			return 0, 0, errFrameInvalid
		}
	}
}

// ---- WebP ------------------------------------------------------------------

const (
	webpFlagAnimation = 0x02
	webpChunkHeadMax  = 16
)

type webpChunkStatus int

const (
	webpChunkOK  webpChunkStatus = iota
	webpChunkEnd                 // clean end of file at a chunk boundary
	webpChunkCut                 // a chunk (or its pad byte) runs past the end
)

// webpFrameDimensions accepts a simple lossy (VP8) or lossless (VP8L) file
// holding only its image chunk, and an extended (VP8X) file that is not
// animated and holds exactly one image chunk of the canvas size. The RIFF
// size must match the file exactly, and every chunk must be complete,
// including its pad byte.
func webpFrameDimensions(r *bufio.Reader, total int64) (width, height int, err error) {
	var riff [12]byte
	if _, err := io.ReadFull(r, riff[:]); err != nil || string(riff[0:4]) != "RIFF" || string(riff[8:12]) != "WEBP" {
		return 0, 0, errFrameInvalid
	}
	if int64(binary.LittleEndian.Uint32(riff[4:8]))+8 != total {
		return 0, 0, errFrameInvalid
	}
	typ, payload, st := webpNextChunk(r)
	if st != webpChunkOK {
		return 0, 0, errFrameInvalid
	}
	switch typ {
	case "VP8 ", "VP8L":
		w, h, ok := webpImageDimensions(typ, payload)
		if !ok {
			return 0, 0, errFrameInvalid
		}
		if _, _, st := webpNextChunk(r); st != webpChunkEnd {
			return 0, 0, errFrameInvalid // simple format holds one chunk
		}
		return w, h, nil
	case "VP8X":
	default:
		return 0, 0, errFrameInvalid
	}
	if len(payload) < 10 {
		return 0, 0, errFrameInvalid
	}
	if payload[0]&webpFlagAnimation != 0 {
		return 0, 0, errFrameAnimated
	}
	le24 := func(i int) int { return int(payload[i]) | int(payload[i+1])<<8 | int(payload[i+2])<<16 }
	cw, ch := le24(4)+1, le24(7)+1
	images := 0
	for {
		typ, payload, st := webpNextChunk(r)
		if st == webpChunkCut {
			return 0, 0, errFrameInvalid
		}
		if st == webpChunkEnd {
			break
		}
		switch typ {
		case "ANIM", "ANMF":
			return 0, 0, errFrameAnimated
		case "VP8X":
			return 0, 0, errFrameInvalid
		case "VP8 ", "VP8L":
			images++
			w, h, ok := webpImageDimensions(typ, payload)
			if !ok || images > 1 || w != cw || h != ch {
				return 0, 0, errFrameInvalid
			}
		}
		// ICCP, ALPH, EXIF, XMP and unknown chunks are skipped.
	}
	if images != 1 {
		return 0, 0, errFrameInvalid
	}
	return cw, ch, nil
}

func webpImageDimensions(typ string, p []byte) (int, int, bool) {
	if typ == "VP8 " {
		return vp8Dimensions(p)
	}
	return vp8lDimensions(p)
}

// webpNextChunk reads one RIFF chunk: its type and up to webpChunkHeadMax
// bytes of its payload; the rest and the pad byte are skipped.
func webpNextChunk(r *bufio.Reader) (typ string, head []byte, st webpChunkStatus) {
	if _, err := r.Peek(1); err == io.EOF {
		return "", nil, webpChunkEnd
	}
	var hdr [8]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return "", nil, webpChunkCut
	}
	n := int(binary.LittleEndian.Uint32(hdr[4:8]))
	k := min(n, webpChunkHeadMax)
	head = make([]byte, k)
	if _, err := io.ReadFull(r, head); err != nil {
		return "", nil, webpChunkCut
	}
	if _, err := r.Discard(n - k + n%2); err != nil {
		return "", nil, webpChunkCut
	}
	return string(hdr[0:4]), head, webpChunkOK
}

// vp8Dimensions reads a lossy keyframe header: frame tag (3 bytes: bit 0
// clear for a keyframe, version up to 3, show_frame set), start code
// 9d 01 2a, then 14-bit width and height.
func vp8Dimensions(p []byte) (width, height int, ok bool) {
	if len(p) < 10 || p[0]&1 != 0 || (p[0]>>1)&7 > 3 || p[0]&0x10 == 0 || p[3] != 0x9d || p[4] != 0x01 || p[5] != 0x2a {
		return 0, 0, false
	}
	width = int(binary.LittleEndian.Uint16(p[6:8])) & 0x3fff
	height = int(binary.LittleEndian.Uint16(p[8:10])) & 0x3fff
	return width, height, width > 0 && height > 0
}

// vp8lDimensions reads a lossless header: signature 0x2f, 14-bit width-1
// and height-1, the alpha hint bit, and a 3-bit version that must be 0.
func vp8lDimensions(p []byte) (width, height int, ok bool) {
	if len(p) < 5 || p[0] != 0x2f {
		return 0, 0, false
	}
	bits := binary.LittleEndian.Uint32(p[1:5])
	if bits>>29 != 0 {
		return 0, 0, false
	}
	return int(bits&0x3fff) + 1, int((bits>>14)&0x3fff) + 1, true
}
