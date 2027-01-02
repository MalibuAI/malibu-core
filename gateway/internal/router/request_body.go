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
	"time"
)

const (
	defaultRequestBodyLimitBytes int64 = 32 << 20
	gzipDecodeChunkBytes               = 32 << 10
	// Gzip request bodies decoded at once, in all and per account. Decoding
	// is charged chunk by chunk to the request-body budget, which bounds the
	// memory; these bound the CPU of many small compressed prompts at once.
	maxConcurrentGzipDecodes = 32
	maxPerAccountGzipDecodes = 8

	requestBodyTimeoutMessage = "Timed out reading request body; retry the request"

	// defaultInferenceBodyIdleTimeout is how long an authenticated inference
	// upload may go without sending a byte. It is never shorter than the
	// server's flat ReadTimeout was for the first byte.
	defaultInferenceBodyIdleTimeout = 60 * time.Second
	// defaultInferenceBodyTotalTimeout caps one authenticated inference upload,
	// however steadily it progresses (32 MiB in 300 s is about 110 KB/s).
	defaultInferenceBodyTotalTimeout = 300 * time.Second
	// inferenceBodyAdmissionReserve is the part of the SPEC-019 admission
	// budget (first byte of the request to coordinator response headers) that
	// a chat upload leaves for parsing and admission. The upload ends with a
	// retryable 408 rather than reaching admission with no time left.
	inferenceBodyAdmissionReserve = 20 * time.Second
	// inferenceBodyDeadlineStep: the read deadline is moved only when it
	// would move by at least this much (or a quarter of the idle bound, if
	// less), not on every Read.
	inferenceBodyDeadlineStep = time.Second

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

// WithInferenceBodyReadTimeouts sets the idle and total bounds of an
// authenticated inference upload (readInferenceRequestBody). Zero or negative
// keeps the default.
func WithInferenceBodyReadTimeouts(idle, total time.Duration) Option {
	return func(s *Server) {
		s.inferenceBodyIdle = idle
		s.inferenceBodyTotal = total
	}
}

func (s *Server) inferenceBodyReadTimeouts() (idle, total time.Duration) {
	idle, total = defaultInferenceBodyIdleTimeout, defaultInferenceBodyTotalTimeout
	if s != nil && s.inferenceBodyIdle > 0 {
		idle = s.inferenceBodyIdle
	}
	if s != nil && s.inferenceBodyTotal > 0 {
		total = s.inferenceBodyTotal
	}
	if idle > total {
		idle = total
	}
	return idle, total
}

// readInferenceRequestBody reads at most limit+1 bytes of an authenticated
// inference request body. In place of the server's flat ReadTimeout (counted
// from the start of the request), the connection's read deadline follows the
// upload: each read that returns bytes moves it to idle from now, never past
// total from the start of the read. A large upload that keeps sending is read
// to its end; one that stops sending times out after idle with
// request_body_timeout. Call it only after the caller is authenticated, so
// unauthenticated clients keep the short server deadlines.
//
// It falls back to a plain read under the server deadline when the writer
// cannot set a read deadline, or when the body was already read in full (a
// held body): net/http then has a background read on the connection, which a
// new deadline would end, cancelling the request's context.
//
// notAfter, when not zero, also caps the deadline (the chat handlers pass the
// end of their admission budget less inferenceBodyAdmissionReserve). When the
// cap leaves less than one idle bound, the read keeps the server deadline: it
// is then never shorter than before.
//
// src is what to read: r.Body itself, or a reader that passes r.Body's reads
// through unchanged (the request-body budget's). It must not read ahead, so
// that the read ending r.Body is the read ending src.
func (s *Server) readInferenceRequestBody(w http.ResponseWriter, r *http.Request, src io.Reader, limit int64, notAfter time.Time) ([]byte, error) {
	if r.Body == nil || src == nil {
		return nil, nil
	}
	if r.Body == http.NoBody {
		return io.ReadAll(io.LimitReader(src, limit+1))
	}
	if hb := heldBodyOf(r); hb != nil && hb.rest == nil {
		return io.ReadAll(io.LimitReader(src, limit+1))
	}
	idle, total := s.inferenceBodyReadTimeouts()
	now := time.Now()
	ceiling := now.Add(total)
	if !notAfter.IsZero() && notAfter.Before(ceiling) {
		ceiling = notAfter
	}
	if ceiling.Sub(now) < idle {
		return io.ReadAll(io.LimitReader(src, limit+1))
	}
	pr := &progressDeadlineReader{
		src:     src,
		rc:      http.NewResponseController(w),
		idle:    idle,
		ceiling: ceiling,
	}
	if !pr.extend(now) {
		return io.ReadAll(io.LimitReader(src, limit+1))
	}
	return io.ReadAll(io.LimitReader(pr, limit+1))
}

// progressDeadlineReader moves the connection's read deadline forward after
// every read that returned bytes without an error. A read that ends the body
// (io.EOF) leaves the deadline alone: net/http has then cleared it and started
// its own background read.
type progressDeadlineReader struct {
	src     io.Reader
	rc      *http.ResponseController
	idle    time.Duration
	ceiling time.Time
	set     time.Time // the deadline last set; zero before the first
}

func (p *progressDeadlineReader) Read(b []byte) (int, error) {
	n, err := p.src.Read(b)
	if n > 0 && err == nil {
		p.extend(time.Now())
	}
	return n, err
}

// extend sets the read deadline to idle plus one step from now, capped at the
// ceiling, and skips moves shorter than a step. The step of slack means a
// skipped move never leaves less than idle: a client always gets at least the
// full idle bound between bytes. It reports false when the writer cannot set
// read deadlines.
func (p *progressDeadlineReader) extend(now time.Time) bool {
	step := min(inferenceBodyDeadlineStep, p.idle/4)
	d := now.Add(p.idle + step)
	if d.After(p.ceiling) {
		d = p.ceiling
	}
	if !p.set.IsZero() && d.Sub(p.set) < step {
		return true
	}
	if err := p.rc.SetReadDeadline(d); err != nil {
		return false
	}
	p.set = d
	return true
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

// setRequestBodyTimeoutHeaders marks a 408 request_body_timeout: the rest of
// the body was not read, so the connection closes, and X-Should-Retry: true
// tells OpenAI and Anthropic SDKs and agent harnesses to send the request
// again (writeError and writeAnthropicMessagesError add Retry-After: 1).
// (shouldRetryHeader is defined in chat_proxy.go.)
func setRequestBodyTimeoutHeaders(h http.Header) {
	h.Set("Connection", "close")
	h.Set(shouldRetryHeader, "true")
}

func writeRequestBodyReadError(w http.ResponseWriter, err error) {
	if isRequestBodyTimeout(err) {
		setRequestBodyTimeoutHeaders(w.Header())
		writeError(w, http.StatusRequestTimeout, "invalid_request_error", "request_body_timeout", requestBodyTimeoutMessage)
		return
	}
	writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Could not read request body")
}

// writeRequestBodyReadErrorWith names its fallback parameter `code` so the
// AST error-code completeness guard inspects literal fallback codes at call sites.
func writeRequestBodyReadErrorWith(w http.ResponseWriter, writeErr func(http.ResponseWriter, int, string, string, string), err error, code, fallbackMsg string) {
	if isRequestBodyTimeout(err) {
		setRequestBodyTimeoutHeaders(w.Header())
		writeErr(w, http.StatusRequestTimeout, "invalid_request_error", "request_body_timeout", requestBodyTimeoutMessage)
		return
	}
	writeErr(w, http.StatusBadRequest, "invalid_request_error", code, fallbackMsg)
}

// readBoundedBody reads a request body of at most maxBytes. When it returns
// false it has written the refusal: 413 request_too_large only for a body over
// maxBytes, 408 request_body_timeout for one that timed out, and 400
// invalid_request_body for one that was cut short.
func readBoundedBody(w http.ResponseWriter, r *http.Request, maxBytes int64) ([]byte, bool) {
	if r.Body == nil {
		return nil, true
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBytes))
	if err == nil {
		return raw, true
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		drainOversizeRequestBody(w, r.Body, maxBytes+1)
		writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
		return nil, false
	}
	writeRequestBodyReadError(w, err)
	return nil, false
}

func writeAnthropicRequestBodyReadError(w http.ResponseWriter, err error) {
	if isRequestBodyTimeout(err) {
		setRequestBodyTimeoutHeaders(w.Header())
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
