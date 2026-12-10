package dbimport

// Streaming AEAD container for a one-time gateway.db transfer.
//
// # FORMAT (version 1)
//
//	header (53 bytes, all integers big-endian):
//	  magic          8 bytes  "MALIBUDB"
//	  version        1 byte   1
//	  chunk size     4 bytes  65536 (the only value version 1 accepts)
//	  plaintext len  8 bytes
//	  plaintext sha 32 bytes  SHA-256 of the whole plaintext
//	chunks:
//	  AES-256-GCM(key, nonce, plaintext[i*chunk : (i+1)*chunk], aad)
//	  every chunk but the last carries exactly chunk-size plaintext bytes;
//	  the last carries 0..chunk-size bytes and is sealed with final=1.
//
// nonce = 96-bit big-endian chunk index, starting at 0.
// aad   = header bytes || uint64 chunk index || final flag byte (0 or 1).
//
// # NONCE SAFETY
//
// The nonce is a plain counter, which is safe only because every export
// draws a fresh random 256-bit key (Export never accepts a caller key). One
// key therefore seals exactly one stream, and inside that stream the counter
// never repeats. Never reuse a key across two encryptions.
//
// # WHAT DECRYPTION REJECTS
//
//   - a bad magic, version or chunk size;
//   - any chunk failing authentication: a flipped bit, a reordered or
//     duplicated chunk (the index is in the AAD), an edited header (the
//     header is in the AAD of every chunk);
//   - truncation: the stream must end with a chunk sealed final=1, and a
//     non-final chunk cannot be re-labelled final;
//   - bytes after the final chunk;
//   - a total length or SHA-256 that differs from the header.
//
// Memory stays bounded: one chunk of ciphertext and one of plaintext.

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io"
)

const (
	formatMagic   = "MALIBUDB"
	formatVersion = 1
	// ChunkSize is the plaintext size of every non-final chunk.
	ChunkSize = 64 << 10
	// KeySize is the AES-256 key length.
	KeySize = 32
	// HeaderSize is the encoded header length.
	HeaderSize = len(formatMagic) + 1 + 4 + 8 + sha256.Size
	tagSize    = 16
)

// ErrFormat is wrapped by every decryption failure.
var ErrFormat = errors.New("encrypted database stream rejected")

// Header is the decoded stream header.
type Header struct {
	ChunkSize      uint32
	PlaintextBytes uint64
	SHA256         [sha256.Size]byte
}

func (h Header) encode() []byte {
	out := make([]byte, 0, HeaderSize)
	out = append(out, formatMagic...)
	out = append(out, formatVersion)
	out = binary.BigEndian.AppendUint32(out, h.ChunkSize)
	out = binary.BigEndian.AppendUint64(out, h.PlaintextBytes)
	out = append(out, h.SHA256[:]...)
	return out
}

func decodeHeader(raw []byte) (Header, error) {
	if len(raw) != HeaderSize {
		return Header{}, fmt.Errorf("%w: short header", ErrFormat)
	}
	if string(raw[:len(formatMagic)]) != formatMagic {
		return Header{}, fmt.Errorf("%w: bad magic", ErrFormat)
	}
	off := len(formatMagic)
	if raw[off] != formatVersion {
		return Header{}, fmt.Errorf("%w: unsupported version %d", ErrFormat, raw[off])
	}
	off++
	h := Header{ChunkSize: binary.BigEndian.Uint32(raw[off:])}
	off += 4
	if h.ChunkSize != ChunkSize {
		return Header{}, fmt.Errorf("%w: unsupported chunk size %d", ErrFormat, h.ChunkSize)
	}
	h.PlaintextBytes = binary.BigEndian.Uint64(raw[off:])
	off += 8
	copy(h.SHA256[:], raw[off:])
	return h, nil
}

// CiphertextSize is the exact stream length for a plaintext of n bytes.
func CiphertextSize(n uint64) uint64 {
	chunks := n / ChunkSize
	if n%ChunkSize != 0 || n == 0 {
		chunks++
	}
	return uint64(HeaderSize) + n + chunks*tagSize
}

func newGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("encryption key must be %d bytes", KeySize)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func chunkNonce(index uint64) []byte {
	nonce := make([]byte, 12)
	binary.BigEndian.PutUint64(nonce[4:], index)
	return nonce
}

func chunkAAD(header []byte, index uint64, final bool) []byte {
	aad := make([]byte, 0, len(header)+9)
	aad = append(aad, header...)
	aad = binary.BigEndian.AppendUint64(aad, index)
	if final {
		return append(aad, 1)
	}
	return append(aad, 0)
}

// readChunk fills buf from r. It reports the bytes read and whether r is
// exhausted afterwards (the chunk just read is the last one). A short read is
// always the last chunk; a full read peeks one byte to decide.
func readChunk(r *bufio.Reader, buf []byte) (int, bool, error) {
	n, err := io.ReadFull(r, buf)
	switch {
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return n, true, nil
	case err != nil:
		return n, false, err
	}
	if _, err := r.Peek(1); err != nil {
		if errors.Is(err, io.EOF) {
			return n, true, nil
		}
		return n, false, err
	}
	return n, false, nil
}

// Encrypt streams src into dst under key. The caller supplies the plaintext
// length and SHA-256 (they go in the header, which precedes the chunks);
// Encrypt re-measures both while streaming and fails if src disagrees, so a
// source that changed between the hash pass and this pass cannot produce a
// stream whose header lies.
func Encrypt(dst io.Writer, src io.Reader, key []byte, plaintextBytes uint64, sum [sha256.Size]byte) error {
	gcm, err := newGCM(key)
	if err != nil {
		return err
	}
	header := Header{ChunkSize: ChunkSize, PlaintextBytes: plaintextBytes, SHA256: sum}.encode()
	if _, err := dst.Write(header); err != nil {
		return err
	}
	r := bufio.NewReaderSize(src, ChunkSize+1)
	plain := make([]byte, ChunkSize)
	sealed := make([]byte, 0, ChunkSize+tagSize)
	hasher := sha256.New()
	var total uint64
	for index := uint64(0); ; index++ {
		n, final, err := readChunk(r, plain)
		if err != nil {
			return err
		}
		hasher.Write(plain[:n])
		total += uint64(n)
		sealed = gcm.Seal(sealed[:0], chunkNonce(index), plain[:n], chunkAAD(header, index, final))
		if _, err := dst.Write(sealed); err != nil {
			return err
		}
		if final {
			break
		}
	}
	if total != plaintextBytes {
		return fmt.Errorf("plaintext changed while encrypting: %d bytes, header says %d", total, plaintextBytes)
	}
	if subtle.ConstantTimeCompare(hasher.Sum(nil), sum[:]) != 1 {
		return errors.New("plaintext changed while encrypting: sha256 differs from header")
	}
	return nil
}

// DecryptOptions tunes Decrypt.
type DecryptOptions struct {
	// OnHeader runs after the header parses and before any plaintext is
	// written (free-space checks). The header is not authenticated yet: it
	// is authenticated by the first chunk.
	OnHeader func(Header) error
}

// Decrypt verifies and streams the plaintext of src into dst. On any error
// dst may hold a partial plaintext of chunks that each authenticated; the
// caller must discard it. The returned header is valid only when err is nil.
func Decrypt(dst io.Writer, src io.Reader, key []byte, opts DecryptOptions) (Header, error) {
	gcm, err := newGCM(key)
	if err != nil {
		return Header{}, err
	}
	r := bufio.NewReaderSize(src, ChunkSize+tagSize+1)
	rawHeader := make([]byte, HeaderSize)
	if _, err := io.ReadFull(r, rawHeader); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return Header{}, fmt.Errorf("%w: short header", ErrFormat)
		}
		return Header{}, err
	}
	header, err := decodeHeader(rawHeader)
	if err != nil {
		return Header{}, err
	}
	if opts.OnHeader != nil {
		if err := opts.OnHeader(header); err != nil {
			return Header{}, err
		}
	}
	sealed := make([]byte, ChunkSize+tagSize)
	plain := make([]byte, 0, ChunkSize)
	var hasher hash.Hash = sha256.New()
	var total uint64
	for index := uint64(0); ; index++ {
		n, final, err := readChunk(r, sealed)
		if err != nil {
			return Header{}, err
		}
		if n < tagSize {
			// Nothing left that could be a chunk: the final chunk is
			// missing (truncated at a boundary) or the tail is torn.
			return Header{}, fmt.Errorf("%w: truncated (chunk %d missing or short)", ErrFormat, index)
		}
		plain, err = gcm.Open(plain[:0], chunkNonce(index), sealed[:n], chunkAAD(rawHeader, index, final))
		if err != nil {
			return Header{}, fmt.Errorf("%w: chunk %d failed authentication", ErrFormat, index)
		}
		if !final && len(plain) != ChunkSize {
			return Header{}, fmt.Errorf("%w: short non-final chunk %d", ErrFormat, index)
		}
		total += uint64(len(plain))
		if total > header.PlaintextBytes {
			return Header{}, fmt.Errorf("%w: plaintext longer than header length", ErrFormat)
		}
		hasher.Write(plain)
		if _, err := dst.Write(plain); err != nil {
			return Header{}, err
		}
		if final {
			break
		}
	}
	// readChunk only reports final at EOF, so nothing follows the final
	// chunk; this re-check keeps the property local and obvious.
	if _, err := r.Peek(1); !errors.Is(err, io.EOF) {
		return Header{}, fmt.Errorf("%w: bytes after the final chunk", ErrFormat)
	}
	if total != header.PlaintextBytes {
		return Header{}, fmt.Errorf("%w: plaintext length %d differs from header %d", ErrFormat, total, header.PlaintextBytes)
	}
	if subtle.ConstantTimeCompare(hasher.Sum(nil), header.SHA256[:]) != 1 {
		return Header{}, fmt.Errorf("%w: plaintext sha256 differs from header", ErrFormat)
	}
	return header, nil
}
