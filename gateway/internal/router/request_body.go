package router

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
)

const (
	defaultRequestBodyLimitBytes int64 = 32 << 20
	gzipDecodeChunkBytes               = 32 << 10
	maxConcurrentGzipDecodes           = 4
	maxPerAccountGzipDecodes           = 2

	requestBodyTimeoutMessage = "Timed out reading request body; retry the request"

	unsupportedPlaintextContentEncodingMessage = "Unsupported Content-Encoding; send no Content-Encoding header, identity, or a single gzip encoding."
	unsupportedIdentityContentEncodingMessage  = "Unsupported Content-Encoding for this request type; send Content-Encoding: identity or omit the header."
)

var (
	errRequestBodyTooLarge    = errors.New("request body too large")
	errInvalidGzipRequestBody = errors.New("invalid gzip request body")
)

func (s *Server) acquireGzipDecodeSlot(accountID string) (func(), bool) {
	if s == nil {
		return func() {}, true
	}
	s.gzipDecodeMu.Lock()
	if s.gzipDecodeInFlight >= maxConcurrentGzipDecodes ||
		(accountID != "" && s.gzipDecodeByAccount[accountID] >= maxPerAccountGzipDecodes) {
		s.gzipDecodeMu.Unlock()
		return nil, false
	}
	s.gzipDecodeInFlight++
	if accountID != "" {
		if s.gzipDecodeByAccount == nil {
			s.gzipDecodeByAccount = make(map[string]int)
		}
		s.gzipDecodeByAccount[accountID]++
	}
	s.gzipDecodeMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.gzipDecodeMu.Lock()
			s.gzipDecodeInFlight--
			if accountID != "" {
				if s.gzipDecodeByAccount[accountID] <= 1 {
					delete(s.gzipDecodeByAccount, accountID)
				} else {
					s.gzipDecodeByAccount[accountID]--
				}
			}
			s.gzipDecodeMu.Unlock()
		})
	}, true
}

func isRequestBodyTimeout(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func writeRequestBodyReadError(w http.ResponseWriter, err error) {
	if isRequestBodyTimeout(err) {
		w.Header().Set("Connection", "close")
		writeError(w, http.StatusRequestTimeout, "invalid_request_error", "request_body_timeout", requestBodyTimeoutMessage)
		return
	}
	writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Could not read request body")
}

// writeRequestBodyReadErrorWith names its fallback parameter `code` so the
// AST error-code completeness guard inspects literal fallback codes at call sites.
func writeRequestBodyReadErrorWith(w http.ResponseWriter, writeErr func(http.ResponseWriter, int, string, string, string), err error, code, fallbackMsg string) {
	if isRequestBodyTimeout(err) {
		w.Header().Set("Connection", "close")
		writeErr(w, http.StatusRequestTimeout, "invalid_request_error", "request_body_timeout", requestBodyTimeoutMessage)
		return
	}
	writeErr(w, http.StatusBadRequest, "invalid_request_error", code, fallbackMsg)
}

func writeAnthropicRequestBodyReadError(w http.ResponseWriter, err error) {
	if isRequestBodyTimeout(err) {
		w.Header().Set("Connection", "close")
		writeAnthropicMessagesError(w, http.StatusRequestTimeout, "invalid_request_error", "request_body_timeout", requestBodyTimeoutMessage)
		return
	}
	writeAnthropicMessagesError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Could not read request body")
}

// parseContentEncoding accepts an absent header, a single "identity" token, or
// a single "gzip" token (case-insensitive ASCII, trimmed of HTTP OWS only).
// Stacked encodings, duplicate headers, parameters, and non-ASCII whitespace
// are rejected.
func parseContentEncoding(values []string) (string, bool) {
	if len(values) == 0 {
		return "identity", true
	}
	if len(values) != 1 {
		return "", false
	}
	raw := trimHTTPOWS(values[0])
	if len(raw) != len("gzip") && len(raw) != len("identity") {
		return "", false
	}
	var buf [len("identity")]byte
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		} else if c < 'a' || c > 'z' {
			return "", false
		}
		buf[i] = c
	}
	switch string(buf[:len(raw)]) {
	case "identity":
		return "identity", true
	case "gzip":
		return "gzip", true
	default:
		return "", false
	}
}

func trimHTTPOWS(s string) string {
	start := 0
	for start < len(s) && (s[start] == ' ' || s[start] == '\t') {
		start++
	}
	end := len(s)
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t') {
		end--
	}
	return s[start:end]
}

// contentEncodingSupported allows only absent or single "identity" encoding
// (used for EHBP, relay-blind, and wallet-session-signed requests).
func contentEncodingSupported(values []string) bool {
	enc, ok := parseContentEncoding(values)
	return ok && enc == "identity"
}

// decodeGzipRequestBody decompresses a single-member gzip payload with a
// strict output cap. It rejects empty bodies, multi-member streams, trailing
// bytes, and corrupt framing with errInvalidGzipRequestBody, and stops
// immediately with errRequestBodyTooLarge once decompressed bytes exceed
// maxDecompressed.
func decodeGzipRequestBody(compressed []byte, maxDecompressed int64) ([]byte, error) {
	return decodeGzipRequestBodyCharged(compressed, maxDecompressed, nil)
}

// decodeGzipRequestBodyCharged is decodeGzipRequestBody that calls charge
// with each decoded chunk's length before keeping it; when charge reports
// false it stops and returns errRequestBodyBudget, so the decoded bytes
// kept never pass what charge admitted (body_budget.go). A nil charge
// admits everything.
func decodeGzipRequestBodyCharged(compressed []byte, maxDecompressed int64, charge func(int64) bool) ([]byte, error) {
	if len(compressed) == 0 {
		return nil, errInvalidGzipRequestBody
	}
	if maxDecompressed <= 0 {
		maxDecompressed = defaultRequestBodyLimitBytes
	}
	// bytes.Reader implements io.ByteReader, so gzip.NewReader does not wrap
	// it in a bufio.Reader or read ahead past the member trailer.
	cr := bytes.NewReader(compressed)
	gz, err := gzip.NewReader(cr)
	if err != nil {
		return nil, errInvalidGzipRequestBody
	}
	gz.Multistream(false)
	defer func() { _ = gz.Close() }()

	initCap := int64(len(compressed)) * 2
	if initCap > 256<<10 {
		initCap = 256 << 10
	}
	if initCap > maxDecompressed {
		initCap = maxDecompressed
	}
	out := make([]byte, 0, initCap)
	buf := make([]byte, gzipDecodeChunkBytes)
	for {
		remaining := maxDecompressed - int64(len(out))
		toRead := int64(len(buf))
		if remaining < toRead {
			toRead = remaining + 1
		}
		n, readErr := gz.Read(buf[:toRead])
		if n > 0 {
			if int64(n) > remaining {
				return nil, errRequestBodyTooLarge
			}
			if charge != nil && !charge(int64(n)) {
				return nil, errRequestBodyBudget
			}
			out = append(out, buf[:n]...)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return nil, errInvalidGzipRequestBody
		}
	}
	if err := gz.Close(); err != nil {
		return nil, errInvalidGzipRequestBody
	}
	if cr.Len() != 0 {
		return nil, errInvalidGzipRequestBody
	}
	return out, nil
}
