package router

import (
	"bytes"
	"encoding/binary"
	"errors"
)

// errAudioMalformed is an audio header no player writes and that different
// decoders read differently, so its length cannot be trusted.
var errAudioMalformed = errors.New("malformed audio header")

// audioFileSeconds measures an uploaded file, in whole seconds rounded up,
// where that takes counting its audio (WAV samples, MP3 and AAC frames).
// 0 means unknown. The length that a FLAC, OGG, WebM or M4A header states is
// not used: chunks of a longer recording often keep the original's, and
// nothing ties it to the audio.
func audioFileSeconds(b []byte, ext string) (int64, error) {
	var samples, rate int64
	switch ext {
	case "wav":
		return wavSeconds(b)
	case "mp3":
		samples, rate = mp3Length(b)
	case "aac":
		samples, rate = adtsLength(b)
	}
	if samples <= 0 || rate <= 0 {
		return 0, nil
	}
	return (samples + rate - 1) / rate, nil
}

// audioMinBytesPerSecond is below the rate of any codec in use, silence
// included. It bounds the hold of a file of unknown length.
const audioMinBytesPerSecond = 32

// wavSeconds uses the sample layout, never the file's own byte-rate field.
func wavSeconds(b []byte) (int64, error) {
	var perSecond int64
	seenFormat := false
	for off := 12; off+8 <= len(b); {
		id := string(b[off : off+4])
		size := int64(binary.LittleEndian.Uint32(b[off+4 : off+8]))
		body := b[off+8:]
		switch id {
		case "fmt ":
			// Decoders disagree on which of two formats applies.
			if seenFormat || size < 16 || int64(len(body)) < size {
				return 0, errAudioMalformed
			}
			seenFormat = true
			tag := binary.LittleEndian.Uint16(body)
			if tag == 0xFFFE && size >= 40 {
				tag = binary.LittleEndian.Uint16(body[24:]) // the real format
			}
			channels := int64(binary.LittleEndian.Uint16(body[2:]))
			rate := int64(binary.LittleEndian.Uint32(body[4:]))
			align := int64(binary.LittleEndian.Uint16(body[12:]))
			bits := int64(binary.LittleEndian.Uint16(body[14:]))
			if tag != 1 && tag != 3 {
				return 0, nil // compressed: the length is not stated
			}
			if channels < 1 || channels > 8 || rate < 4000 || rate > 192000 || bits < 8 || bits > 64 || align != channels*((bits+7)/8) {
				return 0, errAudioMalformed
			}
			perSecond = align * rate
		case "data":
			if perSecond == 0 {
				return 0, errAudioMalformed
			}
			// Streaming writers leave the size as 0 or 0xFFFFFFFF. A size
			// followed by anything but chunks is not believed either.
			if size == 0 || size > int64(len(body)) || !riffChunks(body[size:], size%2) {
				size = int64(len(body))
			}
			return max(1, (size+perSecond-1)/perSecond), nil
		}
		next := int64(off) + 8 + size + size%2
		if next > int64(len(b)) {
			return 0, nil
		}
		off = int(next)
	}
	return 0, nil
}

// riffChunks reports whether b, after pad bytes, is a list of whole chunks
// without more audio.
func riffChunks(b []byte, pad int64) bool {
	if int64(len(b)) <= pad {
		return true
	}
	b = b[pad:]
	for len(b) >= 8 {
		size := int64(binary.LittleEndian.Uint32(b[4:8]))
		size += size % 2
		if bytes.ContainsFunc(b[:4], func(r rune) bool { return r < ' ' || r > '~' }) || string(b[:4]) == "data" || size > int64(len(b))-8 {
			return false
		}
		b = b[8+size:]
	}
	return len(b) == 0
}

var (
	mp3Rates = [4]int64{44100, 48000, 32000, 0}
	// kbit/s for MPEG-1 layers I-III, then MPEG-2/2.5 layer I and II/III.
	mp3Bitrates = [5][16]int{
		{0, 32, 64, 96, 128, 160, 192, 224, 256, 288, 320, 352, 384, 416, 448},
		{0, 32, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320, 384},
		{0, 32, 40, 48, 56, 64, 80, 96, 112, 128, 160, 192, 224, 256, 320},
		{0, 32, 48, 56, 64, 80, 96, 112, 128, 144, 160, 176, 192, 224, 256},
		{0, 8, 16, 24, 32, 40, 48, 56, 64, 80, 96, 112, 128, 144, 160},
	}
	adtsRates = [16]int64{96000, 88200, 64000, 48000, 44100, 32000, 24000, 22050, 16000, 12000, 11025, 8000, 7350}
)

// mp3Length counts the frames. Anything but a tag after the last one means
// the file is not a plain MP3.
func mp3Length(b []byte) (samples, rate int64) {
	if len(b) >= 10 && string(b[:3]) == "ID3" {
		size := 10 + int(b[6]&0x7F)<<21 + int(b[7]&0x7F)<<14 + int(b[8]&0x7F)<<7 + int(b[9]&0x7F)
		if size > len(b) {
			return 0, 0
		}
		// Encoders pad the tag with zeros.
		b = bytes.TrimLeft(b[size:], "\x00")
	}
	for len(b) >= 4 && b[0] == 0xFF && b[1]&0xE0 == 0xE0 {
		version, layer := b[1]>>3&3, b[1]>>1&3 // version 3 = MPEG-1, 2 = 2, 0 = 2.5; layer 3 = I
		r := mp3Rates[b[2]>>2&3]
		if version == 1 || layer == 0 || r == 0 {
			return 0, 0
		}
		table, perFrame := int(3-layer), int64(1152)
		if version != 3 {
			r /= 2
			if version == 0 {
				r /= 2
			}
			if layer == 3 {
				table = 3
			} else {
				table = 4
			}
			if layer == 1 {
				perFrame = 576
			}
		}
		if layer == 3 {
			perFrame = 384
		}
		bitrate, pad := int64(mp3Bitrates[table][b[2]>>4]), int64(b[2]>>1&1)
		if bitrate == 0 || (rate != 0 && r != rate) {
			return 0, 0
		}
		rate = r
		size := perFrame/8*bitrate*1000/r + pad
		if layer == 3 {
			size = (12*bitrate*1000/r + pad) * 4
		}
		samples += perFrame
		if size >= int64(len(b)) {
			return samples, rate
		}
		b = b[size:]
	}
	if len(b) == 0 || bytes.HasPrefix(b, []byte("TAG")) || bytes.HasPrefix(b, []byte("APETAGEX")) || len(bytes.Trim(b, "\x00")) == 0 {
		return samples, rate
	}
	return 0, 0
}

func adtsLength(b []byte) (samples, rate int64) {
	for len(b) >= 7 {
		if b[0] != 0xFF || b[1]&0xF6 != 0xF0 {
			return 0, 0
		}
		r := adtsRates[b[2]>>2&15]
		size := int(b[3]&3)<<11 | int(b[4])<<3 | int(b[5])>>5
		if r == 0 || size < 7 || (rate != 0 && r != rate) {
			return 0, 0
		}
		rate = r
		samples += 1024 * int64(b[6]&3+1)
		if size >= len(b) {
			break
		}
		b = b[size:]
	}
	return samples, rate
}
