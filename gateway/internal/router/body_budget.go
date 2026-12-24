package router

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
)

// Process-wide memory budgets for request and response bytes the gateway
// holds in memory for the life of a request (SPEC-006 v0.9.188).
//
// A chat request body is read whole and kept until the request ends, which
// for a stream can be minutes; an image edit holds up to 32 MiB of uploads
// for the length of the job. Per-request limits bound one request, not their
// sum: 256 routed slots at the 32 MiB body limit would hold 8 GiB. The
// request-body budget bounds the sum of body bytes every in-flight request
// holds (limits.inflight_request_body_bytes). Bytes are charged as they
// arrive, never from a declared Content-Length, so a client that declares a
// large body and sends nothing holds nothing. A gzip body is charged at its
// decoded size, chunk by chunk as it is decoded (the compressed bytes count
// too until decoding ends). Once the process holds more than half the budget, an account
// (all demo identities together count as one) whose requests hold a quarter
// of it gets no more for a request while its other requests hold bytes, so
// one tenant cannot fill it; below half, no share applies. A request whose
// next bytes do not fit is refused with a retryable 503 gateway_busy and
// returns what it held; requests whose body is already read are never
// affected. Both limits look only at what other requests hold, so a request
// alone on the gateway always fits and a single request is never stopped by
// its account's share: a body within the per-request limit is never refused
// for good. Image uploads, held for the
// whole job, have their own budget of a third of that setting with the same
// rules, so long image jobs never take room from chat.
//
// The id-less dedupe capture (statusWriter / responsesAdapter) keeps up to
// 1 MiB of each winning response so an identical retry can be replayed. Its
// in-flight total is bounded the same way; a capture that does not fit
// stops capturing exactly as an oversize response already does (the
// request id mapping survives as a body-less stub), so the buyer sees the
// answer unchanged.

const (
	// dedupeCaptureInflightMaxBytes bounds the dedupe capture buffers of all
	// in-flight requests together (32 full-size captures).
	dedupeCaptureInflightMaxBytes = 32 << 20
)

// byteBudget is a non-blocking counting budget of bytes, optionally with a
// per-key share.
type byteBudget struct {
	limit int64
	// perKey bounds what one key holds; 0 means no per-key bound.
	perKey  int64
	mu      sync.Mutex
	byKey   map[string]int64
	used    atomic.Int64 // written under mu; read lock-free by metrics
	refused atomic.Uint64
}

func newByteBudget(limit int64) *byteBudget {
	return &byteBudget{limit: limit}
}

// newKeyedByteBudget is a budget where one key holds at most limit/4.
func newKeyedByteBudget(limit int64) *byteBudget {
	return &byteBudget{limit: limit, perKey: limit / 4, byKey: make(map[string]int64)}
}

func (b *byteBudget) unlimited() bool { return b == nil || b.limit <= 0 }

// tryAcquire grows a request's hold of held bytes by n, charged to key, if
// they fit. Both limits look only at what other requests hold: a request
// that alone holds everything held always fits the total; the share applies
// only once the process holds more than half the budget, and only when
// other requests of the same key hold bytes, so a single request is never
// stopped by its share. A nil or unlimited (limit <= 0) budget always
// admits.
func (b *byteBudget) tryAcquire(key string, held, n int64) bool {
	if b.unlimited() || n <= 0 {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	cur := b.used.Load()
	if cur-held > 0 && cur+n > b.limit {
		b.refused.Add(1)
		return false
	}
	if b.perKey > 0 {
		if k := b.byKey[key]; k-held > 0 && k+n > b.perKey && cur+n > b.limit/2 {
			b.refused.Add(1)
			return false
		}
		b.byKey[key] += n
	}
	b.used.Store(cur + n)
	return true
}

func (b *byteBudget) release(key string, n int64) {
	if b.unlimited() || n <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.perKey > 0 {
		if k := b.byKey[key] - n; k > 0 {
			b.byKey[key] = k
		} else {
			delete(b.byKey, key)
		}
	}
	b.used.Store(b.used.Load() - n)
}

// dedupeCaptureBudget is shared by every Server in the process: the memory
// it bounds is the process's.
var dedupeCaptureBudget = newByteBudget(dedupeCaptureInflightMaxBytes)

// budgetHold is one request's share of a byteBudget. Not safe for concurrent
// use; one request goroutine owns it.
type budgetHold struct {
	b    *byteBudget
	key  string
	held int64
	// refused records that an acquire failed, so callers can tell a
	// budget refusal from other read errors.
	refused bool
}

// bodyBudgetKey is the budget share a request is charged to: its account,
// or one share for all demo identities together (a demo identity is an IP,
// which a client can multiply).
func bodyBudgetKey(accountID string, demo bool) string {
	if demo {
		return "demo"
	}
	return accountID
}

// newHold starts a hold charged to key (an account id; "" for none).
func (b *byteBudget) newHold(key string) *budgetHold { return &budgetHold{b: b, key: key} }

// acquire grows the hold by n bytes, or records a refusal.
func (h *budgetHold) acquire(n int64) bool {
	if h == nil || n <= 0 {
		return true
	}
	if !h.b.tryAcquire(h.key, h.held, n) {
		h.refused = true
		return false
	}
	if !h.b.unlimited() {
		h.held += n
	}
	return true
}

// shrinkTo returns everything above n bytes to the budget.
func (h *budgetHold) shrinkTo(n int64) {
	if h == nil || h.held <= n {
		return
	}
	if n < 0 {
		n = 0
	}
	h.b.release(h.key, h.held-n)
	h.held = n
}

// release returns the whole hold. Safe to call more than once.
func (h *budgetHold) release() { h.shrinkTo(0) }

// errRequestBodyBudget is returned by a budgeted body reader once the
// process-wide request-body budget refuses more bytes.
var errRequestBodyBudget = errors.New("gateway request body budget exhausted")

// budgetedBody charges every byte read from r to the hold.
type budgetedBody struct {
	r    io.Reader
	c    io.Closer
	h    *budgetHold
	read int64
}

func (bb *budgetedBody) Read(p []byte) (int, error) {
	n, err := bb.r.Read(p)
	if n > 0 {
		bb.read += int64(n)
		if !bb.h.b.unlimited() && bb.read > bb.h.held {
			if !bb.h.acquire(bb.read - bb.h.held) {
				return n, errRequestBodyBudget
			}
		}
	}
	return n, err
}

func (bb *budgetedBody) Close() error {
	if bb.c == nil {
		return nil
	}
	return bb.c.Close()
}

// reader wraps body so the bytes read from it are charged to h.
func (h *budgetHold) reader(body io.ReadCloser) io.ReadCloser {
	return &budgetedBody{r: body, c: body, h: h}
}

// writeGatewayBusy refuses a request the request-body budget cannot hold.
// The connection is closed: the rest of the body is not read.
func writeGatewayBusy(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	w.Header().Set("Connection", "close")
	writeError(w, http.StatusServiceUnavailable, "server_error", "gateway_busy",
		"The gateway is holding too many request bodies right now. Retry shortly.")
}

func (s *Server) bodyBudgetPrometheus() string {
	var b strings.Builder
	rb := s.requestBodyBudget
	limit, used, refused := int64(0), int64(0), uint64(0)
	if rb != nil {
		limit, used, refused = rb.limit, rb.used.Load(), rb.refused.Load()
	}
	b.WriteString("# HELP gateway_request_body_budget_bytes Process-wide budget for request-body bytes held by in-flight requests (limits.inflight_request_body_bytes).\n")
	b.WriteString("# TYPE gateway_request_body_budget_bytes gauge\n")
	fmt.Fprintf(&b, "gateway_request_body_budget_bytes %d\n", limit)
	b.WriteString("# HELP gateway_request_body_inflight_bytes Request-body bytes currently held by in-flight requests.\n")
	b.WriteString("# TYPE gateway_request_body_inflight_bytes gauge\n")
	fmt.Fprintf(&b, "gateway_request_body_inflight_bytes %d\n", used)
	b.WriteString("# HELP gateway_request_body_budget_refused_total Requests refused with 503 gateway_busy because the request-body budget was full.\n")
	b.WriteString("# TYPE gateway_request_body_budget_refused_total counter\n")
	fmt.Fprintf(&b, "gateway_request_body_budget_refused_total %d\n", refused)
	ib := s.imageBodyBudget
	ilimit, iused, irefused := int64(0), int64(0), uint64(0)
	if ib != nil {
		ilimit, iused, irefused = ib.limit, ib.used.Load(), ib.refused.Load()
	}
	b.WriteString("# HELP gateway_image_body_budget_bytes Process-wide budget for image upload bytes held by in-flight image jobs (a third of limits.inflight_request_body_bytes).\n")
	b.WriteString("# TYPE gateway_image_body_budget_bytes gauge\n")
	fmt.Fprintf(&b, "gateway_image_body_budget_bytes %d\n", ilimit)
	b.WriteString("# HELP gateway_image_body_inflight_bytes Image upload bytes currently held by in-flight image jobs.\n")
	b.WriteString("# TYPE gateway_image_body_inflight_bytes gauge\n")
	fmt.Fprintf(&b, "gateway_image_body_inflight_bytes %d\n", iused)
	b.WriteString("# HELP gateway_image_body_budget_refused_total Image requests refused with 503 gateway_busy because the image body budget was full.\n")
	b.WriteString("# TYPE gateway_image_body_budget_refused_total counter\n")
	fmt.Fprintf(&b, "gateway_image_body_budget_refused_total %d\n", irefused)
	b.WriteString("# HELP gateway_dedupe_capture_inflight_bytes Bytes of id-less dedupe response captures held by in-flight requests.\n")
	b.WriteString("# TYPE gateway_dedupe_capture_inflight_bytes gauge\n")
	fmt.Fprintf(&b, "gateway_dedupe_capture_inflight_bytes %d\n", dedupeCaptureBudget.used.Load())
	b.WriteString("# HELP gateway_dedupe_capture_budget_overflows_total Dedupe captures stopped because the in-flight capture budget was full (the response is delivered; only its replay copy is skipped).\n")
	b.WriteString("# TYPE gateway_dedupe_capture_budget_overflows_total counter\n")
	fmt.Fprintf(&b, "gateway_dedupe_capture_budget_overflows_total %d\n", dedupeCaptureBudget.refused.Load())
	return b.String()
}
