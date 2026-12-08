package ehbp

import (
	"errors"
	"fmt"
	"strings"
)

const (
	// EncapsulatedKeyHeader contains the hex-encoded HPKE encapsulated key for requests.
	EncapsulatedKeyHeader = "Ehbp-Encapsulated-Key"

	// ResponseNonceHeader contains the hex-encoded random nonce for response key derivation.
	ResponseNonceHeader = "Ehbp-Response-Nonce"

	// KeysMediaType is the RFC 9458 media type for HPKE/OHTTP key configurations.
	KeysMediaType = "application/ohttp-keys"

	// KeysPath is the standard well-known discovery path for EHBP key configurations.
	KeysPath = "/.well-known/hpke-keys"

	// ProblemJSONMediaType is the media type for RFC 9457 / RFC 7807 problem details.
	ProblemJSONMediaType = "application/problem+json"

	// KeyConfigProblemType identifies EHBP key configuration mismatch responses (HTTP 422).
	KeyConfigProblemType = "urn:ietf:params:ehbp:error:key-config"

	// Pinned HPKE ciphersuite identifiers per EHBP SPEC Section 3.2.
	KEMIDDHKEMX25519 uint16 = 0x0020
	KDFIDHKDFSHA256  uint16 = 0x0001
	AEADIDAES256GCM  uint16 = 0x0002

	// MaxChunkBytes bounds a single framed request or response chunk before allocation.
	MaxChunkBytes uint32 = 64 << 20

	// MaxDiscoveryBytes bounds key-configuration discovery HTTP responses.
	MaxDiscoveryBytes int64 = 64 << 10

	// MaxConsecutiveEmptyFrames bounds empty zero-length frames skipped in sequence.
	MaxConsecutiveEmptyFrames = 100000
)

// Code is the canonical, cross-SDK error classification string (EHBP SPEC Section 5.5).
type Code string

const (
	InvalidKeyConfig       Code = "INVALID_KEY_CONFIG"
	UnsupportedSuite       Code = "UNSUPPORTED_SUITE"
	InvalidEncapsulatedKey Code = "INVALID_ENCAPSULATED_KEY"
	HPKESetupFailed        Code = "HPKE_SETUP_FAILED"
	MissingResponseNonce   Code = "MISSING_RESPONSE_NONCE"
	UnexpectedRedirect     Code = "UNEXPECTED_REDIRECT"
	InvalidResponseNonce   Code = "INVALID_RESPONSE_NONCE"
	DuplicateResponseNonce Code = "DUPLICATE_RESPONSE_NONCE"
	KeyConfigMismatch      Code = "KEY_CONFIG_MISMATCH"
	FramingTruncated       Code = "FRAMING_TRUNCATED"
	ChunkTooLarge          Code = "CHUNK_TOO_LARGE"
	AEADDecryptFailed      Code = "AEAD_DECRYPT_FAILED"
	SequenceOverflow       Code = "SEQUENCE_OVERFLOW"
	InvalidToken           Code = "INVALID_TOKEN"
	InvalidInput           Code = "INVALID_INPUT"
)

// Error pairs a canonical Code with its underlying cause.
type Error struct {
	Code Code
	Err  error
}

func (e *Error) Error() string {
	if e.Err == nil {
		return string(e.Code)
	}
	return string(e.Code) + ": " + e.Err.Error()
}

func (e *Error) Unwrap() error {
	return e.Err
}

// Is allows errors.Is matching against &Error{Code: ...}.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	return ok && t != nil && t.Code == e.Code
}

// Errorf constructs a coded EHBP error.
func Errorf(code Code, format string, args ...any) error {
	return &Error{Code: code, Err: fmt.Errorf(format, args...)}
}

// CodeOf returns the canonical Code in err's chain, or "" if none is present.
func CodeOf(err error) Code {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

// IsReservedHeaderName reports whether name is controlled exclusively by EHBP framing.
func IsReservedHeaderName(name string) bool {
	return strings.EqualFold(name, EncapsulatedKeyHeader) ||
		strings.EqualFold(name, ResponseNonceHeader)
}
