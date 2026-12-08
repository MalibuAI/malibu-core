package ehbp

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/hpke"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
)

const (
	chunkReadStep            = 64 << 10
	maxConsecutiveEmptyReads = 100
	encryptReadChunkSize     = 8192
)

// ClientError represents an error caused by malformed client input (HTTP 400).
type ClientError struct {
	Err error
}

func (e ClientError) Error() string { return e.Err.Error() }
func (e ClientError) Unwrap() error { return e.Err }

// NewClientError marks err as a client input error.
func NewClientError(err error) error { return ClientError{Err: err} }

// IsClientError reports whether err is caused by malformed client input.
func IsClientError(err error) bool {
	var clientErr ClientError
	return errors.As(err, &clientErr)
}

// KeyConfigError represents a server/client key configuration mismatch (HTTP 422).
type KeyConfigError struct {
	Err error
}

func (e KeyConfigError) Error() string { return e.Err.Error() }
func (e KeyConfigError) Unwrap() error { return e.Err }

// NewKeyConfigError marks err as a stale or mismatched key configuration error.
func NewKeyConfigError(err error) error { return KeyConfigError{Err: err} }

// IsKeyConfigError reports whether err indicates a key configuration mismatch.
func IsKeyConfigError(err error) bool {
	var keyErr KeyConfigError
	return errors.As(err, &keyErr)
}

// Identity holds an HPKE key configuration (public key always; private key on receivers).
type Identity struct {
	keyID uint8
	pk    hpke.PublicKey
	sk    hpke.PrivateKey
	kem   hpke.KEM
	kdf   hpke.KDF
	aead  hpke.AEAD
}

// IdentityStore serializes an Identity keypair to JSON on disk.
type IdentityStore struct {
	KeyID     uint8  `json:"key_id,omitempty"`
	PublicKey []byte `json:"public_key"`
	SecretKey []byte `json:"secret_key"`
	KEM       uint16 `json:"kem"`
	KDF       uint16 `json:"kdf"`
	AEAD      uint16 `json:"aead"`
}

func (i *Identity) KEM() hpke.KEM   { return i.kem }
func (i *Identity) KDF() hpke.KDF   { return i.kdf }
func (i *Identity) AEAD() hpke.AEAD { return i.aead }
func (i *Identity) KeyID() uint8    { return i.keyID }

// NewIdentity generates a new EHBP keypair using DHKEM(X25519)/HKDF-SHA256/AES-256-GCM.
func NewIdentity() (*Identity, error) {
	return NewIdentityWithKeyID(0)
}

// NewIdentityWithKeyID generates a new EHBP keypair with the specified 1-byte RFC 9458 key ID.
func NewIdentityWithKeyID(keyID uint8) (*Identity, error) {
	kem := hpke.DHKEM(ecdh.X25519())
	kdf := hpke.HKDFSHA256()
	aead := hpke.AES256GCM()

	sk, err := kem.GenerateKey()
	if err != nil {
		return nil, Errorf(HPKESetupFailed, "generate key: %w", err)
	}
	return &Identity{
		keyID: keyID,
		pk:    sk.PublicKey(),
		sk:    sk,
		kem:   kem,
		kdf:   kdf,
		aead:  aead,
	}, nil
}

// FromPrivateKeyBytes constructs a full receiving/sending Identity from a raw 32-byte X25519 private key.
func FromPrivateKeyBytes(secretKey []byte, keyID uint8) (*Identity, error) {
	kem := hpke.DHKEM(ecdh.X25519())
	sk, err := kem.NewPrivateKey(secretKey)
	if err != nil {
		return nil, Errorf(InvalidInput, "invalid private key: %w", err)
	}
	return &Identity{
		keyID: keyID,
		pk:    sk.PublicKey(),
		sk:    sk,
		kem:   kem,
		kdf:   hpke.HKDFSHA256(),
		aead:  hpke.AES256GCM(),
	}, nil
}

// FromPublicKeyBytes constructs a public-key-only Identity from raw 32-byte X25519 public key bytes.
func FromPublicKeyBytes(publicKey []byte) (*Identity, error) {
	if len(publicKey) != RequestEncLength {
		return nil, Errorf(InvalidKeyConfig, "public key must be %d bytes, got %d", RequestEncLength, len(publicKey))
	}
	kem := hpke.DHKEM(ecdh.X25519())
	pk, err := kem.NewPublicKey(publicKey)
	if err != nil {
		return nil, Errorf(InvalidKeyConfig, "invalid public key: %w", err)
	}
	return &Identity{
		keyID: 0,
		pk:    pk,
		kem:   kem,
		kdf:   hpke.HKDFSHA256(),
		aead:  hpke.AES256GCM(),
	}, nil
}

// FromPublicKeyHex constructs a public-key-only Identity from a hex-encoded X25519 public key.
func FromPublicKeyHex(publicKeyHex string) (*Identity, error) {
	raw, err := hex.DecodeString(publicKeyHex)
	if err != nil {
		return nil, Errorf(InvalidKeyConfig, "invalid public key hex: %w", err)
	}
	return FromPublicKeyBytes(raw)
}

// FromFile loads a persisted JSON identity from filename, or generates and saves one (mode 0600) if absent.
func FromFile(filename string) (*Identity, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		if !os.IsNotExist(err) {
			return nil, err
		}
		id, genErr := NewIdentity()
		if genErr != nil {
			return nil, genErr
		}
		raw, expErr := id.Export()
		if expErr != nil {
			return nil, expErr
		}
		defer clear(raw)
		if wrErr := os.WriteFile(filename, raw, 0600); wrErr != nil {
			return nil, wrErr
		}
		return id, nil
	}
	defer clear(data)
	return Import(data)
}

func (i *Identity) PublicKey() hpke.PublicKey   { return i.pk }
func (i *Identity) PrivateKey() hpke.PrivateKey { return i.sk }

// MarshalPublicKey returns the raw 32-byte X25519 public key.
func (i *Identity) MarshalPublicKey() []byte {
	return slices.Clone(i.pk.Bytes())
}

// MarshalPublicKeyHex returns the lowercase hex public key.
func (i *Identity) MarshalPublicKeyHex() string {
	return hex.EncodeToString(i.pk.Bytes())
}

// MarshalConfig encodes the Identity's public key in RFC 9458 application/ohttp-keys format (37 bytes).
func (i *Identity) MarshalConfig() ([]byte, error) {
	if i == nil || i.pk == nil {
		return nil, Errorf(InvalidKeyConfig, "identity has no public key")
	}
	pkBytes := i.pk.Bytes()
	if len(pkBytes) != RequestEncLength {
		return nil, Errorf(InvalidKeyConfig, "public key length %d != %d", len(pkBytes), RequestEncLength)
	}
	buf := make([]byte, 3+len(pkBytes)+2+4)
	buf[0] = i.keyID
	binary.BigEndian.PutUint16(buf[1:3], i.kem.ID())
	copy(buf[3:3+len(pkBytes)], pkBytes)
	offset := 3 + len(pkBytes)
	binary.BigEndian.PutUint16(buf[offset:offset+2], 4)
	binary.BigEndian.PutUint16(buf[offset+2:offset+4], i.kdf.ID())
	binary.BigEndian.PutUint16(buf[offset+4:offset+6], i.aead.ID())
	return buf, nil
}

// KeyFingerprint returns a compact 16-hex-char SHA-256 fingerprint of the marshaled RFC 9458 config.
func (i *Identity) KeyFingerprint() (string, error) {
	cfg, err := i.MarshalConfig()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(cfg)
	return hex.EncodeToString(sum[:8]), nil
}

// ConfigFingerprint returns a 16-hex-char SHA-256 fingerprint of raw RFC 9458 key configuration bytes.
func ConfigFingerprint(configBytes []byte) string {
	sum := sha256.Sum256(configBytes)
	return hex.EncodeToString(sum[:8])
}

// ConfigHandler serves the RFC 9458 key configuration at /.well-known/hpke-keys.
func (i *Identity) ConfigHandler(w http.ResponseWriter, r *http.Request) {
	configs, err := i.MarshalConfig()
	if err != nil {
		http.Error(w, "key configuration unavailable", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", KeysMediaType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(configs)
}

func kemPublicKeySize(kemID uint16) (int, error) {
	switch kemID {
	case 0x0010:
		return 65, nil
	case 0x0011:
		return 97, nil
	case 0x0012:
		return 133, nil
	case 0x0020:
		return 32, nil
	case 0x0021:
		return 56, nil
	default:
		return 0, Errorf(UnsupportedSuite, "unknown KEM ID: 0x%04x", kemID)
	}
}

// UnmarshalPublicConfig parses the first RFC 9458 key config from data into a public Identity.
func UnmarshalPublicConfig(data []byte) (*Identity, error) {
	if len(data) < 3 {
		return nil, Errorf(InvalidKeyConfig, "key config too short")
	}
	keyID := data[0]
	kemID := binary.BigEndian.Uint16(data[1:3])
	if kemID != KEMIDDHKEMX25519 {
		return nil, Errorf(UnsupportedSuite, "unsupported KEM: 0x%04x", kemID)
	}
	kem, err := hpke.NewKEM(kemID)
	if err != nil {
		return nil, Errorf(UnsupportedSuite, "invalid KEM: %w", err)
	}
	pkSize, err := kemPublicKeySize(kemID)
	if err != nil {
		return nil, err
	}
	if len(data) < 3+pkSize+2 {
		return nil, Errorf(InvalidKeyConfig, "truncated key config")
	}
	publicKeyBytes := data[3 : 3+pkSize]
	suitesLen := int(binary.BigEndian.Uint16(data[3+pkSize : 3+pkSize+2]))
	suitesStart := 3 + pkSize + 2
	if len(data) < suitesStart+suitesLen {
		return nil, Errorf(InvalidKeyConfig, "truncated cipher suites")
	}
	if suitesLen == 0 || suitesLen%4 != 0 {
		return nil, Errorf(InvalidKeyConfig, "invalid cipher suites length: %d", suitesLen)
	}

	type suite struct {
		kdf  hpke.KDF
		aead hpke.AEAD
	}
	suites := make([]suite, 0, suitesLen/4)
	for off := 0; off < suitesLen; off += 4 {
		kdfID := binary.BigEndian.Uint16(data[suitesStart+off : suitesStart+off+2])
		aeadID := binary.BigEndian.Uint16(data[suitesStart+off+2 : suitesStart+off+4])
		kdf, kdfErr := hpke.NewKDF(kdfID)
		if kdfErr != nil {
			return nil, Errorf(UnsupportedSuite, "invalid KDF 0x%04x: %w", kdfID, kdfErr)
		}
		aead, aeadErr := hpke.NewAEAD(aeadID)
		if aeadErr != nil {
			return nil, Errorf(UnsupportedSuite, "invalid AEAD 0x%04x: %w", aeadID, aeadErr)
		}
		suites = append(suites, suite{kdf: kdf, aead: aead})
	}

	pk, err := kem.NewPublicKey(publicKeyBytes)
	if err != nil {
		return nil, Errorf(InvalidKeyConfig, "unmarshal public key: %w", err)
	}
	if len(suites) != 1 {
		return nil, Errorf(UnsupportedSuite, "expected exactly one cipher suite, got %d", len(suites))
	}
	if suites[0].kdf.ID() != KDFIDHKDFSHA256 || suites[0].aead.ID() != AEADIDAES256GCM {
		return nil, Errorf(UnsupportedSuite, "unsupported cipher suite: KDF=0x%04x, AEAD=0x%04x",
			suites[0].kdf.ID(), suites[0].aead.ID())
	}

	return &Identity{
		keyID: keyID,
		pk:    pk,
		kem:   kem,
		kdf:   suites[0].kdf,
		aead:  suites[0].aead,
	}, nil
}

// Export serializes the identity keypair as JSON for secure persistence.
func (i *Identity) Export() ([]byte, error) {
	if i == nil || i.pk == nil || i.sk == nil {
		return nil, Errorf(InvalidInput, "identity missing keypair")
	}
	skBytes, err := i.sk.Bytes()
	if err != nil {
		return nil, err
	}
	defer clear(skBytes)
	return json.Marshal(IdentityStore{
		KeyID:     i.keyID,
		PublicKey: i.pk.Bytes(),
		SecretKey: skBytes,
		KEM:       i.kem.ID(),
		KDF:       i.kdf.ID(),
		AEAD:      i.aead.ID(),
	})
}

// Import restores an Identity from JSON produced by Export.
func Import(identityJSONBytes []byte) (*Identity, error) {
	var store *IdentityStore
	if err := json.Unmarshal(identityJSONBytes, &store); err != nil {
		return nil, err
	}
	if store == nil || store.KEM == 0 || store.KDF == 0 || store.AEAD == 0 {
		return nil, Errorf(InvalidKeyConfig, "invalid identity HPKE configuration")
	}
	defer clear(store.SecretKey)
	if store.KEM != KEMIDDHKEMX25519 || store.KDF != KDFIDHKDFSHA256 || store.AEAD != AEADIDAES256GCM {
		return nil, Errorf(UnsupportedSuite, "unsupported HPKE suite in stored identity")
	}
	kem, err := hpke.NewKEM(store.KEM)
	if err != nil {
		return nil, Errorf(UnsupportedSuite, "invalid KEM: %w", err)
	}
	kdf, err := hpke.NewKDF(store.KDF)
	if err != nil {
		return nil, Errorf(UnsupportedSuite, "invalid KDF: %w", err)
	}
	aead, err := hpke.NewAEAD(store.AEAD)
	if err != nil {
		return nil, Errorf(UnsupportedSuite, "invalid AEAD: %w", err)
	}
	pk, err := kem.NewPublicKey(store.PublicKey)
	if err != nil {
		return nil, Errorf(InvalidKeyConfig, "invalid stored public key: %w", err)
	}
	sk, err := kem.NewPrivateKey(store.SecretKey)
	if err != nil {
		return nil, Errorf(InvalidKeyConfig, "invalid stored secret key: %w", err)
	}
	if !bytes.Equal(sk.PublicKey().Bytes(), pk.Bytes()) {
		return nil, Errorf(InvalidKeyConfig, "stored public key does not match private key")
	}
	return &Identity{
		keyID: store.KeyID,
		pk:    pk,
		sk:    sk,
		kem:   kem,
		kdf:   kdf,
		aead:  aead,
	}, nil
}

// StreamingEncryptReader encrypts plaintext bytes from reader into 4-byte-length-prefixed HPKE chunks.
type StreamingEncryptReader struct {
	reader io.Reader
	sender *hpke.Sender
	buffer []byte
	eof    bool
	sealed bool
}

func (r *StreamingEncryptReader) Read(p []byte) (int, error) {
	if r.eof && len(r.buffer) == 0 {
		return 0, io.EOF
	}
	if len(r.buffer) > 0 {
		n := copy(p, r.buffer)
		r.buffer = r.buffer[n:]
		return n, nil
	}
	if len(p) == 0 {
		return 0, nil
	}

	chunkSize := min(encryptReadChunkSize, len(p))
	plaintext := make([]byte, chunkSize)
	var bytesRead int
	var readErr error
	for empty := 0; bytesRead == 0 && !r.eof; empty++ {
		if empty == maxConsecutiveEmptyReads {
			return 0, io.ErrNoProgress
		}
		bytesRead, readErr = r.reader.Read(plaintext)
		if readErr == io.EOF {
			r.eof = true
		} else if readErr != nil {
			return 0, readErr
		}
	}

	if bytesRead == 0 {
		if !r.sealed {
			return 0, Errorf(FramingTruncated, "encrypted upload yielded no plaintext")
		}
		return 0, io.EOF
	}

	encrypted, err := r.sender.Seal(nil, plaintext[:bytesRead])
	if err != nil {
		return 0, Errorf(HPKESetupFailed, "encrypt chunk: %w", err)
	}
	r.sealed = true

	frame := make([]byte, 4+len(encrypted))
	binary.BigEndian.PutUint32(frame[:4], uint32(len(encrypted)))
	copy(frame[4:], encrypted)

	n := copy(p, frame)
	if n < len(frame) {
		r.buffer = frame[n:]
	}
	return n, nil
}

func (r *StreamingEncryptReader) Close() error {
	if closer, ok := r.reader.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

// StreamingDecryptReader incrementally decrypts length-prefixed HPKE request frames.
type StreamingDecryptReader struct {
	reader     io.Reader
	recipient  *hpke.Recipient
	buffer     []byte
	eof        bool
	failure    error
	opened     bool
	hasPayload bool
}

// NewStreamingDecryptReader constructs a request decryptor wrapping reader.
func NewStreamingDecryptReader(reader io.Reader, recipient *hpke.Recipient) *StreamingDecryptReader {
	return &StreamingDecryptReader{
		reader:    reader,
		recipient: recipient,
	}
}

// Err returns the sticky framing or decryption error, if any.
func (r *StreamingDecryptReader) Err() error { return r.failure }

func (r *StreamingDecryptReader) Read(p []byte) (int, error) {
	if r.failure != nil {
		return 0, r.failure
	}
	if len(p) == 0 {
		return 0, nil
	}
	for len(r.buffer) == 0 {
		if err := r.nextFrame(); err != nil {
			return 0, err
		}
	}
	n := copy(p, r.buffer)
	r.buffer = r.buffer[n:]
	return n, nil
}

func (r *StreamingDecryptReader) requireRequestPayload() error {
	for !r.hasPayload && r.failure == nil {
		if err := r.nextFrame(); err != nil {
			return err
		}
	}
	return r.failure
}

func (r *StreamingDecryptReader) nextFrame() error {
	if r.eof {
		return io.EOF
	}
	plain, err := r.openFrame()
	switch err {
	case nil:
		r.opened = true
		r.hasPayload = r.hasPayload || len(plain) > 0
		r.buffer = plain
	case io.EOF:
		r.eof = true
	default:
		r.failure = err
	}
	return err
}

func (r *StreamingDecryptReader) openFrame() ([]byte, error) {
	chunkLenBytes := make([]byte, 4)
	var chunkLen uint32
	var emptyCount int
	for chunkLen == 0 {
		if _, err := io.ReadFull(r.reader, chunkLenBytes); err != nil {
			if err == io.EOF {
				if !r.hasPayload {
					return nil, NewClientError(Errorf(FramingTruncated, "encrypted request ended before any plaintext"))
				}
				return nil, io.EOF
			}
			if err == io.ErrUnexpectedEOF {
				return nil, NewClientError(Errorf(FramingTruncated, "truncated chunk length prefix: %w", err))
			}
			return nil, NewClientError(Errorf(FramingTruncated, "read chunk length: %w", err))
		}
		chunkLen = binary.BigEndian.Uint32(chunkLenBytes)
		if chunkLen == 0 {
			emptyCount++
			if emptyCount > MaxConsecutiveEmptyFrames {
				return nil, NewClientError(Errorf(FramingTruncated, "excessive empty frames"))
			}
		}
	}
	if chunkLen > MaxChunkBytes {
		return nil, NewClientError(Errorf(ChunkTooLarge, "encrypted request chunk exceeds 64 MiB limit"))
	}

	encryptedChunk, err := readChunk(r.reader, chunkLen)
	if err != nil {
		return nil, NewClientError(Errorf(FramingTruncated, "read encrypted chunk: %w", err))
	}

	decryptedChunk, err := r.recipient.Open(nil, encryptedChunk)
	if err != nil {
		perr := Errorf(AEADDecryptFailed, "decrypt chunk: %w", err)
		if r.opened {
			return nil, NewClientError(perr)
		}
		return nil, NewKeyConfigError(perr)
	}
	return decryptedChunk, nil
}

func (r *StreamingDecryptReader) Close() error {
	if closer, ok := r.reader.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

// ResponseContext holds the per-request HPKE state required to encrypt the response.
type ResponseContext struct {
	recipient  *hpke.Recipient
	RequestEnc []byte
	decryptor  *StreamingDecryptReader
}

// DerivedResponseWriter seals HTTP response chunks using derived AES-256-GCM keys.
type DerivedResponseWriter struct {
	http.ResponseWriter
	aead        *ResponseAEAD
	wroteHeader bool
	wroteFrame  bool
	finished    bool
	statusCode  int
}

func (w *DerivedResponseWriter) WriteHeader(statusCode int) {
	if statusCode >= http.StatusContinue && statusCode < http.StatusOK && statusCode != http.StatusSwitchingProtocols {
		if !w.wroteHeader {
			w.ResponseWriter.WriteHeader(statusCode)
		}
		return
	}
	if statusCode == http.StatusNoContent || statusCode == http.StatusResetContent {
		statusCode = http.StatusOK
	}
	if !w.wroteHeader {
		w.ResponseWriter.Header().Del("Content-Length")
		w.statusCode = statusCode
		w.ResponseWriter.WriteHeader(statusCode)
		w.wroteHeader = true
	}
}

func (w *DerivedResponseWriter) Write(data []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if len(data) == 0 {
		return 0, nil
	}
	return w.writeFrame(data)
}

// Finish emits a final authenticated empty-plaintext frame so receivers can
// detect premature stream truncation by an intermediary relay.
func (w *DerivedResponseWriter) Finish() error {
	if w.finished {
		return nil
	}
	w.finished = true
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.statusCode == http.StatusSwitchingProtocols || w.statusCode == http.StatusNotModified {
		return nil
	}
	_, err := w.writeFrame(nil)
	return err
}

func (w *DerivedResponseWriter) writeFrame(data []byte) (int, error) {
	encrypted, err := w.aead.Seal(data, nil)
	if err != nil {
		return 0, err
	}
	frame := make([]byte, 4+len(encrypted))
	binary.BigEndian.PutUint32(frame[:4], uint32(len(encrypted)))
	copy(frame[4:], encrypted)

	if _, err := w.ResponseWriter.Write(frame); err != nil {
		return 0, err
	}
	w.wroteFrame = true
	return len(data), nil
}

func (w *DerivedResponseWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// ValidateEncapsulatedKeyHeader validates the syntax and single-occurrence invariant of Ehbp-Encapsulated-Key.
// Returns (decodedBytes, present, error).
func ValidateEncapsulatedKeyHeader(headers http.Header) ([]byte, bool, error) {
	vals := headers.Values(EncapsulatedKeyHeader)
	if len(vals) == 0 {
		return nil, false, nil
	}
	if len(vals) > 1 {
		return nil, true, NewClientError(Errorf(InvalidEncapsulatedKey, "duplicate %s header", EncapsulatedKeyHeader))
	}
	encapKey, err := hex.DecodeString(vals[0])
	if err != nil {
		return nil, true, NewClientError(Errorf(InvalidEncapsulatedKey, "invalid encapsulated key hex: %w", err))
	}
	if len(encapKey) != RequestEncLength {
		return nil, true, NewClientError(Errorf(InvalidEncapsulatedKey, "encapsulated key must be %d bytes, got %d", RequestEncLength, len(encapKey)))
	}
	return encapKey, true, nil
}

// DecryptRequestWithContext validates Ehbp-Encapsulated-Key and wraps req.Body in a streaming decryptor.
func (i *Identity) DecryptRequestWithContext(req *http.Request) (*ResponseContext, error) {
	if i == nil || i.sk == nil {
		return nil, Errorf(HPKESetupFailed, "identity has no private key")
	}
	vals := req.Header.Values(EncapsulatedKeyHeader)
	if len(vals) == 0 && (req.Body == nil || req.Body == http.NoBody) {
		return nil, nil
	}
	encapKey, present, err := ValidateEncapsulatedKeyHeader(req.Header)
	if err != nil {
		return nil, err
	}
	if !present {
		return nil, NewClientError(Errorf(InvalidEncapsulatedKey, "missing %s header", EncapsulatedKeyHeader))
	}
	if req.Body == nil || req.Body == http.NoBody {
		return nil, NewClientError(Errorf(FramingTruncated, "encrypted request has no body"))
	}

	recipient, err := hpke.NewRecipient(encapKey, i.sk, i.kdf, i.aead, []byte(HPKERequestInfo))
	if err != nil {
		return nil, NewKeyConfigError(Errorf(HPKESetupFailed, "hpke recipient setup: %w", err))
	}

	decryptor := NewStreamingDecryptReader(req.Body, recipient)
	req.Body = decryptor
	req.ContentLength = -1
	req.Header.Del("Content-Length")

	return &ResponseContext{
		recipient:  recipient,
		RequestEnc: encapKey,
		decryptor:  decryptor,
	}, nil
}

// DecryptFullRequestBody decrypts and authenticates all request frames up to maxPlaintextBytes
// before returning plaintext, preventing partial side-effects if trailing frames are tampered.
func (i *Identity) DecryptFullRequestBody(req *http.Request, maxPlaintextBytes int64) ([]byte, *ResponseContext, error) {
	respCtx, err := i.DecryptRequestWithContext(req)
	if err != nil {
		return nil, nil, err
	}
	if respCtx == nil {
		return nil, nil, NewClientError(Errorf(InvalidEncapsulatedKey, "missing %s header", EncapsulatedKeyHeader))
	}
	limited := io.LimitReader(respCtx.decryptor, maxPlaintextBytes+1)
	plaintext, err := io.ReadAll(limited)
	if err != nil {
		if ferr := respCtx.decryptor.Err(); ferr != nil {
			return nil, nil, ferr
		}
		return nil, nil, NewClientError(Errorf(FramingTruncated, "read decrypted body: %w", err))
	}
	if int64(len(plaintext)) > maxPlaintextBytes {
		clear(plaintext)
		return nil, nil, NewClientError(Errorf(ChunkTooLarge, "decrypted request exceeds limit"))
	}
	if len(plaintext) == 0 {
		return nil, nil, NewClientError(Errorf(FramingTruncated, "encrypted request has no plaintext"))
	}
	return plaintext, respCtx, nil
}

// SetupDerivedResponseEncryption derives AES-256-GCM response keys and prepares an encrypted ResponseWriter.
func (i *Identity) SetupDerivedResponseEncryption(w http.ResponseWriter, respCtx *ResponseContext) (*DerivedResponseWriter, error) {
	if respCtx == nil || respCtx.recipient == nil || respCtx.decryptor == nil {
		return nil, Errorf(InvalidInput, "response context requires an encrypted request")
	}
	if err := respCtx.decryptor.requireRequestPayload(); err != nil {
		return nil, err
	}
	exportedSecret, err := respCtx.recipient.Export(ExportLabel, ExportLength)
	if err != nil {
		return nil, Errorf(HPKESetupFailed, "export secret: %w", err)
	}
	defer clear(exportedSecret)
	responseNonce := make([]byte, ResponseNonceLength)
	if _, err := rand.Read(responseNonce); err != nil {
		return nil, fmt.Errorf("generate response nonce: %w", err)
	}
	km, err := DeriveResponseKeys(exportedSecret, respCtx.RequestEnc, responseNonce)
	if err != nil {
		return nil, err
	}
	defer km.Zeroize()
	aead, err := km.NewResponseAEAD()
	if err != nil {
		return nil, err
	}

	w.Header().Set(ResponseNonceHeader, hex.EncodeToString(responseNonce))
	w.Header().Set("Transfer-Encoding", "chunked")
	w.Header().Del("Content-Length")

	return &DerivedResponseWriter{
		ResponseWriter: w,
		aead:           aead,
	}, nil
}

// RequestContext holds the sender HPKE state for decrypting the matching response.
type RequestContext struct {
	Sender     *hpke.Sender
	RequestEnc []byte
}

func peekRequestBody(req *http.Request) error {
	body := req.Body
	closed := make(chan struct{})
	stop := context.AfterFunc(req.Context(), func() {
		_ = body.Close()
		close(closed)
	})
	reader := bufio.NewReaderSize(body, 8192)
	_, err := reader.Peek(1)
	if !stop() {
		<-closed
		return req.Context().Err()
	}
	switch err {
	case nil:
		req.Body = struct {
			io.Reader
			io.Closer
		}{reader, body}
	case io.EOF:
		if err := body.Close(); err != nil {
			return err
		}
		req.Body = http.NoBody
		req.ContentLength = 0
		req.GetBody = nil
		req.TransferEncoding = nil
		req.Header.Del("Content-Length")
		req.Header.Del("Transfer-Encoding")
	default:
		_ = body.Close()
		return err
	}
	return nil
}

// EncryptRequestWithContext wraps non-empty HTTP request bodies with EHBP HPKE encryption.
func (i *Identity) EncryptRequestWithContext(req *http.Request) (*RequestContext, error) {
	if i == nil || i.pk == nil {
		return nil, Errorf(InvalidKeyConfig, "identity has no public key")
	}
	if req.Body != nil && req.Body != http.NoBody && req.ContentLength <= 0 {
		if err := peekRequestBody(req); err != nil {
			return nil, err
		}
	}
	if req.Body == nil || req.Body == http.NoBody {
		return nil, nil
	}

	encapKey, sender, err := hpke.NewSender(i.pk, i.kdf, i.aead, []byte(HPKERequestInfo))
	if err != nil {
		return nil, Errorf(HPKESetupFailed, "hpke sender setup: %w", err)
	}
	req.Header.Set(EncapsulatedKeyHeader, hex.EncodeToString(encapKey))
	req.Header.Set("Transfer-Encoding", "chunked")

	req.Body = &StreamingEncryptReader{
		reader: req.Body,
		sender: sender,
	}
	req.ContentLength = -1
	req.GetBody = nil

	return &RequestContext{
		Sender:     sender,
		RequestEnc: encapKey,
	}, nil
}

// SealBody encrypts an in-memory request body and returns (encapKeyHex, ciphertextBytes, token, err).
func (i *Identity) SealBody(plaintext []byte) (string, []byte, *SessionRecoveryToken, error) {
	if i == nil || i.pk == nil {
		return "", nil, nil, Errorf(InvalidKeyConfig, "identity has no public key")
	}
	if len(plaintext) == 0 {
		return "", nil, nil, Errorf(InvalidInput, "plaintext must not be empty")
	}
	encapKey, sender, err := hpke.NewSender(i.pk, i.kdf, i.aead, []byte(HPKERequestInfo))
	if err != nil {
		return "", nil, nil, Errorf(HPKESetupFailed, "hpke sender setup: %w", err)
	}
	reqCtx := &RequestContext{Sender: sender, RequestEnc: encapKey}
	token, err := ExtractSessionRecoveryToken(reqCtx)
	if err != nil {
		return "", nil, nil, err
	}
	var out bytes.Buffer
	const maxChunk = 16384
	for off := 0; off < len(plaintext); off += maxChunk {
		end := min(off+maxChunk, len(plaintext))
		sealed, err := sender.Seal(nil, plaintext[off:end])
		if err != nil {
			return "", nil, nil, Errorf(HPKESetupFailed, "seal request chunk: %w", err)
		}
		var lenBuf [4]byte
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(sealed)))
		out.Write(lenBuf[:])
		out.Write(sealed)
	}
	return hex.EncodeToString(encapKey), out.Bytes(), token, nil
}

// DecryptResponse decrypts an HTTP response using the HPKE context from EncryptRequestWithContext.
func (ctx *RequestContext) DecryptResponse(resp *http.Response) error {
	if ctx == nil {
		return Errorf(InvalidInput, "request context is nil")
	}
	token, err := ExtractSessionRecoveryToken(ctx)
	if err != nil {
		return err
	}
	return DecryptResponseWithToken(resp, token)
}

func readChunk(r io.Reader, length uint32) ([]byte, error) {
	chunk := make([]byte, 0, min(int(length), chunkReadStep))
	for len(chunk) < int(length) {
		step := min(int(length)-len(chunk), chunkReadStep)
		chunk = slices.Grow(chunk, step)
		n, err := io.ReadFull(r, chunk[len(chunk):len(chunk)+step])
		chunk = chunk[:len(chunk)+n]
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		if err != nil {
			return nil, err
		}
	}
	return chunk, nil
}

// DerivedStreamingDecryptReader incrementally authenticates and decrypts framed response chunks.
type DerivedStreamingDecryptReader struct {
	reader            io.Reader
	aead              *ResponseAEAD
	buffer            []byte
	eof               bool
	terminalErr       error
	requireFrame      bool
	requireFinalFrame bool
	authenticated     bool
	sawFinalFrame     bool
}

// SetRequireFinalFrame configures whether the reader rejects EOF before an
// authenticated zero-length plaintext end-of-stream frame (SPEC-053).
func (r *DerivedStreamingDecryptReader) SetRequireFinalFrame(v bool) {
	r.requireFinalFrame = v
}

func (r *DerivedStreamingDecryptReader) Read(p []byte) (int, error) {
	if r.terminalErr != nil {
		return 0, r.terminalErr
	}
	if r.eof {
		return 0, io.EOF
	}
	if len(r.buffer) > 0 {
		n := copy(p, r.buffer)
		r.buffer = r.buffer[n:]
		return n, nil
	}

	var emptyFrames int
	for {
		var chunkLenBytes [4]byte
		bytesRead, err := io.ReadFull(r.reader, chunkLenBytes[:])
		if err != nil {
			if err == io.EOF && bytesRead == 0 {
				if r.requireFrame && !r.authenticated {
					return 0, r.fail(Errorf(FramingTruncated, "response ended before any authenticated frame"))
				}
				if r.requireFinalFrame && !r.sawFinalFrame {
					return 0, r.fail(Errorf(FramingTruncated, "response stream truncated before authenticated end-of-stream frame"))
				}
				r.eof = true
				return 0, io.EOF
			}
			return 0, r.fail(Errorf(FramingTruncated, "read chunk length: %w", err))
		}

		chunkLen := binary.BigEndian.Uint32(chunkLenBytes[:])
		if chunkLen == 0 {
			emptyFrames++
			if emptyFrames > MaxConsecutiveEmptyFrames {
				return 0, r.fail(Errorf(FramingTruncated, "excessive empty frames"))
			}
			continue
		}
		if chunkLen > MaxChunkBytes {
			return 0, r.fail(Errorf(ChunkTooLarge, "encrypted response chunk exceeds 64 MiB limit"))
		}

		encryptedChunk, err := readChunk(r.reader, chunkLen)
		if err != nil {
			return 0, r.fail(Errorf(FramingTruncated, "read encrypted chunk: %w", err))
		}

		decryptedChunk, err := r.aead.Open(encryptedChunk, nil)
		if err != nil {
			return 0, r.fail(err)
		}
		r.authenticated = true
		if len(decryptedChunk) == 0 {
			// Authenticated zero-length plaintext frame marks end-of-stream.
			// Drain underlying EOF so HTTP chunked trailers are parsed and no
			// trailing unauthenticated bytes follow the sentinel.
			var trailing [1]byte
			emptyReads := 0
			for {
				n, trailErr := r.reader.Read(trailing[:])
				if n > 0 {
					return 0, r.fail(Errorf(FramingTruncated, "unexpected trailing data after authenticated end-of-stream frame"))
				}
				if trailErr == io.EOF {
					break
				}
				if trailErr != nil {
					return 0, r.fail(Errorf(FramingTruncated, "unexpected trailing data after authenticated end-of-stream frame"))
				}
				emptyReads++
				if emptyReads >= maxConsecutiveEmptyReads {
					return 0, r.fail(Errorf(FramingTruncated, "underlying reader failed to reach EOF after end-of-stream frame"))
				}
			}
			r.sawFinalFrame = true
			r.eof = true
			return 0, io.EOF
		}

		n := copy(p, decryptedChunk)
		if n < len(decryptedChunk) {
			r.buffer = decryptedChunk[n:]
		}
		return n, nil
	}
}

func (r *DerivedStreamingDecryptReader) fail(err error) error {
	r.terminalErr = err
	return err
}

func (r *DerivedStreamingDecryptReader) Close() error {
	if closer, ok := r.reader.(io.Closer); ok {
		return closer.Close()
	}
	return nil
}

// SessionRecoveryToken allows stateless response decryption across restarts or worker handoffs.
type SessionRecoveryToken struct {
	ExportedSecret []byte `json:"exportedSecret"`
	RequestEnc     []byte `json:"requestEnc"`
}

// Zeroize overwrites sensitive exported secret material in memory.
func (t *SessionRecoveryToken) Zeroize() {
	if t == nil {
		return
	}
	clear(t.ExportedSecret)
}

// MarshalJSON encodes both 32-byte fields as lowercase hex strings.
func (t *SessionRecoveryToken) MarshalJSON() ([]byte, error) {
	if t == nil {
		return []byte("null"), nil
	}
	return json.Marshal(struct {
		ExportedSecret string `json:"exportedSecret"`
		RequestEnc     string `json:"requestEnc"`
	}{
		ExportedSecret: hex.EncodeToString(t.ExportedSecret),
		RequestEnc:     hex.EncodeToString(t.RequestEnc),
	})
}

// UnmarshalJSON strictly validates hex strings and 32-byte lengths for session recovery tokens.
func (t *SessionRecoveryToken) UnmarshalJSON(data []byte) error {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return Errorf(InvalidToken, "invalid token JSON: %w", err)
	}
	if top == nil {
		return Errorf(InvalidToken, "token JSON must be an object")
	}
	var raw struct {
		ExportedSecret *string `json:"exportedSecret"`
		RequestEnc     *string `json:"requestEnc"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return Errorf(InvalidToken, "invalid token fields: %w", err)
	}
	if raw.ExportedSecret == nil || raw.RequestEnc == nil {
		return Errorf(InvalidToken, "missing exportedSecret or requestEnc")
	}

	var err error
	t.ExportedSecret, err = hex.DecodeString(*raw.ExportedSecret)
	if err != nil {
		return Errorf(InvalidToken, "invalid exportedSecret hex: %w", err)
	}
	t.RequestEnc, err = hex.DecodeString(*raw.RequestEnc)
	if err != nil {
		return Errorf(InvalidToken, "invalid requestEnc hex: %w", err)
	}
	if len(t.ExportedSecret) != ExportLength {
		return Errorf(InvalidToken, "exportedSecret must be %d bytes, got %d", ExportLength, len(t.ExportedSecret))
	}
	if len(t.RequestEnc) != RequestEncLength {
		return Errorf(InvalidToken, "requestEnc must be %d bytes, got %d", RequestEncLength, len(t.RequestEnc))
	}
	return nil
}

// ExtractSessionRecoveryToken exports the HPKE secret ("ehbp response") for response decryption.
func ExtractSessionRecoveryToken(ctx *RequestContext) (*SessionRecoveryToken, error) {
	if ctx == nil || ctx.Sender == nil {
		return nil, Errorf(InvalidInput, "request context is invalid")
	}
	exportedSecret, err := ctx.Sender.Export(ExportLabel, ExportLength)
	if err != nil {
		return nil, Errorf(HPKESetupFailed, "export HPKE secret: %w", err)
	}
	return &SessionRecoveryToken{
		ExportedSecret: exportedSecret,
		RequestEnc:     slices.Clone(ctx.RequestEnc),
	}, nil
}

// NewResponseDecryptReader wraps a response body stream using a SessionRecoveryToken and hex response nonce.
func NewResponseDecryptReader(body io.Reader, responseNonceValues []string, token *SessionRecoveryToken, requireFrame bool) (*DerivedStreamingDecryptReader, error) {
	if token == nil {
		return nil, Errorf(InvalidInput, "session recovery token is nil")
	}
	if len(responseNonceValues) == 0 {
		return nil, Errorf(MissingResponseNonce, "missing %s header", ResponseNonceHeader)
	}
	if len(responseNonceValues) > 1 {
		return nil, Errorf(DuplicateResponseNonce, "duplicate %s header", ResponseNonceHeader)
	}
	if responseNonceValues[0] == "" {
		return nil, Errorf(MissingResponseNonce, "missing %s header", ResponseNonceHeader)
	}
	responseNonce, err := hex.DecodeString(responseNonceValues[0])
	if err != nil {
		return nil, Errorf(InvalidResponseNonce, "invalid response nonce: %w", err)
	}
	if len(responseNonce) != ResponseNonceLength {
		return nil, Errorf(InvalidResponseNonce, "invalid response nonce length: expected %d, got %d",
			ResponseNonceLength, len(responseNonce))
	}
	km, err := DeriveResponseKeys(token.ExportedSecret, token.RequestEnc, responseNonce)
	if err != nil {
		return nil, err
	}
	defer km.Zeroize()
	aead, err := km.NewResponseAEAD()
	if err != nil {
		return nil, err
	}
	return &DerivedStreamingDecryptReader{
		reader:       body,
		aead:         aead,
		requireFrame: requireFrame,
	}, nil
}

// DecryptResponseWithToken replaces resp.Body with an incremental authenticated decryptor.
func DecryptResponseWithToken(resp *http.Response, token *SessionRecoveryToken) error {
	if resp == nil {
		return Errorf(InvalidInput, "response is nil")
	}
	success := resp.StatusCode < http.StatusBadRequest
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusResetContent {
		return Errorf(FramingTruncated, "status %d cannot carry an authenticated frame", resp.StatusCode)
	}
	dr, err := NewResponseDecryptReader(resp.Body, resp.Header.Values(ResponseNonceHeader), token, success)
	if err != nil {
		return err
	}
	resp.Body = dr
	resp.ContentLength = -1
	resp.Header.Del("Content-Length")
	return nil
}
