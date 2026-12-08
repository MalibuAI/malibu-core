package ehbp

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
)

const (
	// HPKERequestInfo provides domain separation for HPKE sender/recipient setup.
	HPKERequestInfo = "ehbp request"
	// ResponseKeyLabel is the HKDF-Expand info label for response AEAD keys.
	ResponseKeyLabel = "key"
	// ResponseNonceLabel is the HKDF-Expand info label for response AEAD nonces.
	ResponseNonceLabel = "nonce"
	// ExportLabel is the HPKE Export context string for response key derivation.
	ExportLabel = "ehbp response"

	ExportLength        = 32
	RequestEncLength    = 32
	ResponseNonceLength = 32
	AES256KeyLength     = 32
	AESGCMNonceLength   = 12
)

// ResponseKeyMaterial holds the derived AES-256-GCM key and 12-byte nonce base.
type ResponseKeyMaterial struct {
	Key       []byte
	NonceBase []byte
}

// DeriveResponseKeys derives response AEAD key material per EHBP / RFC 9458:
//
//	salt       = concat(requestEnc, responseNonce)
//	prk        = HKDF-Extract(salt, exportedSecret)
//	key        = HKDF-Expand(prk, "key", 32)
//	nonce_base = HKDF-Expand(prk, "nonce", 12)
func DeriveResponseKeys(exportedSecret, requestEnc, responseNonce []byte) (*ResponseKeyMaterial, error) {
	if len(exportedSecret) != ExportLength {
		return nil, Errorf(InvalidInput, "exported secret must be %d bytes, got %d", ExportLength, len(exportedSecret))
	}
	if len(requestEnc) != RequestEncLength {
		return nil, Errorf(InvalidInput, "request enc must be %d bytes, got %d", RequestEncLength, len(requestEnc))
	}
	if len(responseNonce) != ResponseNonceLength {
		return nil, Errorf(InvalidInput, "response nonce must be %d bytes, got %d", ResponseNonceLength, len(responseNonce))
	}

	salt := make([]byte, len(requestEnc)+len(responseNonce))
	defer clear(salt)
	copy(salt, requestEnc)
	copy(salt[len(requestEnc):], responseNonce)

	prk, err := hkdf.Extract(sha256.New, exportedSecret, salt)
	if err != nil {
		return nil, Errorf(HPKESetupFailed, "hkdf extract: %w", err)
	}
	defer clear(prk)

	key, err := hkdf.Expand(sha256.New, prk, ResponseKeyLabel, AES256KeyLength)
	if err != nil {
		return nil, Errorf(HPKESetupFailed, "derive response key: %w", err)
	}

	nonceBase, err := hkdf.Expand(sha256.New, prk, ResponseNonceLabel, AESGCMNonceLength)
	if err != nil {
		clear(key)
		return nil, Errorf(HPKESetupFailed, "derive response nonce: %w", err)
	}

	return &ResponseKeyMaterial{
		Key:       key,
		NonceBase: nonceBase,
	}, nil
}

// Zeroize overwrites derived key and nonce material in memory.
func (km *ResponseKeyMaterial) Zeroize() {
	if km == nil {
		return
	}
	clear(km.Key)
	clear(km.NonceBase)
}

// ResponseAEAD wraps AES-256-GCM with monotonic sequence-based nonce computation.
type ResponseAEAD struct {
	aead      cipher.AEAD
	nonceBase [AESGCMNonceLength]byte
	seq       uint64
}

// NewResponseAEAD builds an authenticated AES-256-GCM instance from derived key material.
func (km *ResponseKeyMaterial) NewResponseAEAD() (*ResponseAEAD, error) {
	if km == nil || len(km.Key) != AES256KeyLength || len(km.NonceBase) != AESGCMNonceLength {
		return nil, Errorf(InvalidInput, "invalid response key material")
	}
	block, err := aes.NewCipher(km.Key)
	if err != nil {
		return nil, Errorf(HPKESetupFailed, "create aes cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, Errorf(HPKESetupFailed, "create gcm cipher: %w", err)
	}
	out := &ResponseAEAD{
		aead: aead,
	}
	copy(out.nonceBase[:], km.NonceBase)
	return out, nil
}

// Seal encrypts plaintext using the current sequence nonce and increments seq.
func (r *ResponseAEAD) Seal(plaintext, aad []byte) ([]byte, error) {
	if r.seq == ^uint64(0) {
		return nil, Errorf(SequenceOverflow, "response chunk sequence overflow")
	}
	nonce := r.nonceForSeq(r.seq)
	r.seq++
	return r.aead.Seal(nil, nonce, plaintext, aad), nil
}

// Open decrypts ciphertext using the current sequence nonce and increments seq on success.
func (r *ResponseAEAD) Open(ciphertext, aad []byte) ([]byte, error) {
	if r.seq == ^uint64(0) {
		return nil, Errorf(SequenceOverflow, "response chunk sequence overflow")
	}
	nonce := r.nonceForSeq(r.seq)
	plaintext, err := r.aead.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return nil, Errorf(AEADDecryptFailed, "decrypt chunk: %w", err)
	}
	r.seq++
	return plaintext, nil
}

// OpenWithSeq decrypts ciphertext at an explicit sequence number without advancing seq.
func (r *ResponseAEAD) OpenWithSeq(seq uint64, ciphertext, aad []byte) ([]byte, error) {
	nonce := r.nonceForSeq(seq)
	plaintext, err := r.aead.Open(nil, nonce, ciphertext, aad)
	if err != nil {
		return nil, Errorf(AEADDecryptFailed, "decrypt chunk: %w", err)
	}
	return plaintext, nil
}

// NonceForSeq returns the 12-byte nonce computed for sequence number seq.
func (r *ResponseAEAD) NonceForSeq(seq uint64) []byte {
	return r.nonceForSeq(seq)
}

func (r *ResponseAEAD) nonceForSeq(seq uint64) []byte {
	nonce := make([]byte, AESGCMNonceLength)
	copy(nonce, r.nonceBase[:])
	for i := range 8 {
		nonce[AESGCMNonceLength-1-i] ^= byte(seq >> (i * 8))
	}
	return nonce
}

// NonceSize returns the underlying AEAD nonce length.
func (r *ResponseAEAD) NonceSize() int {
	return r.aead.NonceSize()
}

// Overhead returns the AEAD tag overhead in bytes.
func (r *ResponseAEAD) Overhead() int {
	return r.aead.Overhead()
}

// Seq returns the next sequence number.
func (r *ResponseAEAD) Seq() uint64 {
	return r.seq
}
