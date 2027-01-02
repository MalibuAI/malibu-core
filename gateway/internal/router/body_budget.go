package router

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"sync/atomic"
	"weak"
)

// Process-wide memory budgets for request and response bytes the gateway
// holds in memory for the life of a request (SPEC-006 v0.9.188).
//
// A chat request body is read whole and kept until the request can no longer
// send it again: for a routed or sealed (EHBP) TEE stream, until the winning
// upstream answer is committed to the client (see requestBodyRelease), else
// until the request ends; an image edit holds up to 32 MiB of uploads for the
// length of the job. Per-request limits bound one request, not their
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
// whole job, have their own budget of a third of that setting (at most
// 64 MiB) with the same rules, so long image jobs never take room from chat.
//
// The id-less dedupe capture (statusWriter / responsesAdapter) keeps up to
// 1 MiB of each winning response so an identical retry can be replayed. Its
// in-flight total is bounded the same way; a capture that does not fit
// stops capturing exactly as an oversize response already does (the
// request id mapping survives as a body-less stub), so the buyer sees the
// answer unchanged.

// imageBodyBudgetMaxBytes caps the image upload budget at what it was under
// the former 192 MiB default, so raising the chat budget (whose bodies are
// now given back when a stream commits) does not also raise the memory long
// image jobs may hold.
const imageBodyBudgetMaxBytes = 64 << 20

// imageBodyBudgetBytes is the image upload budget: a third of the chat
// request-body budget, at most imageBodyBudgetMaxBytes.
func imageBodyBudgetBytes(inflightRequestBodyBytes int64) int64 {
	return min(inflightRequestBodyBytes/3, imageBodyBudgetMaxBytes)
}

// sealedBodyBudgetMaxBytes caps the sealed (EHBP) body budget at the former
// 192 MiB default. tee-router holds each sealed body until its upstream
// answers, under a memory limit this change does not raise, so raising the
// chat budget must not raise the sealed bytes in flight to it.
const sealedBodyBudgetMaxBytes = 192 << 20

// sealedBodyBudgetBytes is the sealed (EHBP) body budget: the chat
// request-body budget, at most sealedBodyBudgetMaxBytes. A sealed body is
// charged to both; both are released when its stream commits.
func sealedBodyBudgetBytes(inflightRequestBodyBytes int64) int64 {
	return min(inflightRequestBodyBytes, sealedBodyBudgetMaxBytes)
}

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
	perKey int64
	// maxHold bounds what one request may be charged for its body and the
	// fields parsed from it, even alone (budgetHold.fits): one whose decoded
	// fields would take more is refused with 413, not admitted for being
	// first. Later copies are of the body's own bytes and are not bounded
	// by it. 0 means no bound.
	maxHold int64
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
		// The share weighs the key's other requests in full and this
		// request's own bytes at most half a share, so one large request
		// (a body with its copies can exceed a share) is not refused just
		// because the same key has another small request in flight.
		k := b.byKey[key]
		if others := k - held; others > 0 && others+min(held+n, b.perKey/2) > b.perKey && cur+n > b.limit/2 {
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

// budgetHold is one request's share of a byteBudget. Its methods are safe
// for concurrent use, so an early release (requestBodyRelease) and the
// request's deferred release can never return the same bytes twice.
type budgetHold struct {
	b   *byteBudget
	key string
	mu  sync.Mutex
	// held is guarded by mu.
	held int64
	// refused records that an acquire failed, so callers can tell a
	// budget refusal from other read errors. Guarded by mu: hedge legs and
	// the gzip relay charge copies to the same hold.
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
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.acquireLocked(n)
}

func (h *budgetHold) acquireLocked(n int64) bool {
	if !h.b.tryAcquire(h.key, h.held, n) {
		h.refused = true
		return false
	}
	if !h.b.unlimited() {
		h.held += n
	}
	return true
}

// grow grows the hold by n bytes, or records a refusal (acquire under the
// name used by copies charged after the body was read).
func (h *budgetHold) grow(n int64) bool { return h.acquire(n) }

// growTo grows the hold to total bytes if it holds less.
func (h *budgetHold) growTo(total int64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if total <= h.held {
		return true
	}
	return h.acquireLocked(total - h.held)
}

// requestHoldBodyCopies is how many times the largest allowed body one
// request may always hold: the body, the parsed fields, a translated body
// and an upstream payload.
const requestHoldBodyCopies = 4

// fits reports whether a hold of total bytes is within the budget's bound on
// one request's parsed charge (maxHold, and never less than
// requestHoldBodyCopies times bodyLimit, the largest body the runtime policy
// accepts, nor more than the whole budget): one that does not fit is refused
// however idle the budget.
func (h *budgetHold) fits(total, bodyLimit int64) bool {
	if h == nil || h.b == nil || h.b.maxHold <= 0 {
		return true
	}
	return total <= min(max(h.b.maxHold, requestHoldBodyCopies*bodyLimit), h.b.limit)
}

// heldBytes is what the hold has charged to the budget.
func (h *budgetHold) heldBytes() int64 {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.held
}

// shrinkTo returns everything above n bytes to the budget.
func (h *budgetHold) shrinkTo(n int64) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.held <= n {
		return
	}
	if n < 0 {
		n = 0
	}
	h.b.release(h.key, h.held-n)
	h.held = n
}

// release returns the whole hold. Safe to call more than once, and from
// more than one goroutine: the bytes are returned exactly once.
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
		if !bb.h.b.unlimited() && !bb.h.growTo(bb.read) {
			return n, errRequestBodyBudget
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

// requestBodyRelease lets the code that commits a streamed answer give back
// the request body early. A chat request's body (and the copies made from it
// for translation and the upstream payload) would otherwise stay in memory,
// and charged to the request-body budget, until the stream ends, which for a
// coding agent's 1 MB prompt is seconds to minutes of holding memory no
// longer needed. Once the winning upstream answer has been committed to the
// client (a 2xx status written), nothing can send the body again: no retry,
// hedge, seller or model fallback, routed-to-pool failover or spillover runs
// after a commit. At that point the routed stream, the coordinator (pool)
// stream and the sealed (EHBP) TEE stream call release, which returns the request's budget hold and runs the
// drops that the frames holding the body registered, in reverse order.
//
// The drops forget the body slices, the prompt fields of the parsed request
// (chatRequest.forgetPrompt) and the upstream payload of every attempt
// (upstreamPayload). The hold shrinks to the request bytes that stay live
// for the rest of the stream (retain): the request's fields other than the
// prompt, such as the instructions and tools a Responses answer echoes.
//
// release only drops references; it never zeroes a buffer, because a
// cancelled hedge attempt or the transport may still be reading its own
// slice of it. The request's deferred budget release stays as the safety
// net on every other path (release is idempotent).
type requestBodyRelease struct {
	mu       sync.Mutex
	released bool
	drops    []func()
	retained int64
	// hold is the request's request-body budget hold, which copies made
	// after the body was read are charged to (chargeCopy).
	hold *budgetHold
}

// chargeCopy charges n more bytes, a copy of the body made after the body
// was read (a rewrite, a hedge leg's own payload, a gzip copy), to the
// request's hold. It reports false when the budget refuses them; the
// caller then does without the copy or refuses the request. After release
// nothing is charged (no copy is made then).
func (rel *requestBodyRelease) chargeCopy(n int64) bool {
	if rel == nil || n <= 0 {
		return true
	}
	rel.mu.Lock()
	hold, released := rel.hold, rel.released
	rel.mu.Unlock()
	if hold == nil || released {
		return true
	}
	return hold.grow(n)
}

// retain records n request bytes that stay live after release.
func (rel *requestBodyRelease) retain(n int64) {
	if rel == nil || n <= 0 {
		return
	}
	rel.mu.Lock()
	rel.retained += n
	rel.mu.Unlock()
}

// retainedBytes is the sum of retain.
func (rel *requestBodyRelease) retainedBytes() int64 {
	if rel == nil {
		return 0
	}
	rel.mu.Lock()
	defer rel.mu.Unlock()
	return rel.retained
}

type requestBodyReleaseKey struct{}

// withRequestBodyRelease attaches a fresh release to ctx.
func withRequestBodyRelease(ctx context.Context) (context.Context, *requestBodyRelease) {
	rel := &requestBodyRelease{}
	return context.WithValue(ctx, requestBodyReleaseKey{}, rel), rel
}

// requestBodyReleaseFrom returns the request's release, or nil (then every
// method is a no-op).
func requestBodyReleaseFrom(ctx context.Context) *requestBodyRelease {
	rel, _ := ctx.Value(requestBodyReleaseKey{}).(*requestBodyRelease)
	return rel
}

// onRelease registers a drop to run at release. A frame registers one to
// forget the body slices it holds across a call that may commit a stream;
// the frame must not read them after such a call has committed. A drop
// registered after release runs at once.
func (rel *requestBodyRelease) onRelease(drop func()) {
	if rel == nil || drop == nil {
		return
	}
	rel.mu.Lock()
	if rel.released {
		rel.mu.Unlock()
		drop()
		return
	}
	rel.drops = append(rel.drops, drop)
	rel.mu.Unlock()
}

// release runs the registered drops once. Call it only once the answer is
// committed and no attempt can send the body again.
func (rel *requestBodyRelease) release() {
	if rel == nil {
		return
	}
	rel.mu.Lock()
	if rel.released {
		rel.mu.Unlock()
		return
	}
	rel.released = true
	drops := rel.drops
	rel.drops = nil
	rel.mu.Unlock()
	for i := len(drops) - 1; i >= 0; i-- {
		drops[i]()
	}
}

// releaseRequestBody releases the request body of ctx's request, if any.
func releaseRequestBody(ctx context.Context) { requestBodyReleaseFrom(ctx).release() }

// decodedJSONValueBytes is what one JSON value is charged when a field is
// kept decoded into Go maps, slices and interfaces (an adapter's tools,
// text format, stop sequences, cache hints) rather than as raw bytes: a
// small map or boxed value costs far more than its JSON text.
const decodedJSONValueBytes = 128

// jsonValueCount bounds the number of values b decodes into: it counts the
// structural characters outside strings ('{', '[', ',', ':').
func jsonValueCount(b []byte) int64 {
	var n int64
	inString, escaped := false, false
	for _, c := range b {
		if inString {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{', '[', ',', ':':
			n++
		}
	}
	return n
}

// decodedJSONBytes is what keeping b decoded is charged: its bytes plus
// decodedJSONValueBytes for each value.
func decodedJSONBytes(b []byte) int64 {
	return int64(len(b)) + decodedJSONValueBytes*jsonValueCount(b)
}

// errUpstreamPayloadReleased is returned by a GetBody rewind after release.
// No rewind runs then: net/http rewinds only before a response exists.
var errUpstreamPayloadReleased = errors.New("upstream request payload already released")

// upstreamPayload is the payload of one upstream request. The response keeps
// its request, and so its body, reachable for the whole stream; at release
// the payload lets go of its bytes so a committed stream no longer pins them.
//
// Every body reader is a *bytes.Reader (wrapped by io.NopCloser or, for
// EHBP, the EOF tracker as before), so net/http sends the request exactly as
// it did with a plain bytes.Reader body. A reader is emptied (Reset(nil))
// only once the transport has written the whole request (WroteRequest
// without error), so it is never reset while the transport reads it: that
// callback runs after the last read, on the writing goroutine, and hands
// over under mu. A request whose write never completes keeps its payload
// until the request ends.
type upstreamPayload struct {
	mu       sync.Mutex
	b        []byte
	readers  []*bytes.Reader
	wrap     func(*bytes.Reader) io.ReadCloser
	written  bool
	released bool
}

type upstreamPayloadKey struct{}

// withUpstreamPayload returns ctx with a new, empty payload that the request
// built from ctx will carry, and the trace that tells it when the request
// is written. A release registered on ctx's request reaches the payload
// through a weak pointer, so a failed attempt's payload is freed as soon as
// the attempt ends.
func withUpstreamPayload(ctx context.Context) (context.Context, *upstreamPayload) {
	p := &upstreamPayload{}
	ctx = context.WithValue(ctx, upstreamPayloadKey{}, p)
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				p.wrote()
			}
		},
	})
	if rel := requestBodyReleaseFrom(ctx); rel != nil {
		wp := weak.Make(p)
		rel.onRelease(func() {
			if p := wp.Value(); p != nil {
				p.release()
			}
		})
	}
	return ctx, p
}

// upstreamPayloadFrom returns the payload of the request built from ctx.
func upstreamPayloadFrom(ctx context.Context) *upstreamPayload {
	p, _ := ctx.Value(upstreamPayloadKey{}).(*upstreamPayload)
	return p
}

// set makes b the body of req (Body, GetBody, ContentLength), replacing any
// payload set before. wrap, when set, wraps each body reader.
func (p *upstreamPayload) set(req *http.Request, b []byte, wrap func(*bytes.Reader) io.ReadCloser) {
	p.mu.Lock()
	defer p.mu.Unlock()
	// A replaced payload was never handed to the transport.
	for _, r := range p.readers {
		r.Reset(nil)
	}
	p.b, p.readers, p.wrap = b, nil, wrap
	if len(b) == 0 {
		req.Body, req.GetBody, req.ContentLength = http.NoBody, nil, 0
		return
	}
	req.Body = p.openLocked()
	req.GetBody = p.reopen
	req.ContentLength = int64(len(b))
}

func (p *upstreamPayload) openLocked() io.ReadCloser {
	r := bytes.NewReader(p.b)
	p.readers = append(p.readers, r)
	if p.wrap != nil {
		return p.wrap(r)
	}
	return io.NopCloser(r)
}

// reopen is the request's GetBody.
func (p *upstreamPayload) reopen() (io.ReadCloser, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.b == nil {
		return nil, errUpstreamPayloadReleased
	}
	// A rewind starts a new write.
	p.written = false
	return p.openLocked(), nil
}

func (p *upstreamPayload) wrote() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.written = true
	p.dropLocked()
}

func (p *upstreamPayload) release() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.released = true
	p.dropLocked()
}

func (p *upstreamPayload) dropLocked() {
	if !p.released || !p.written {
		return
	}
	for _, r := range p.readers {
		r.Reset(nil)
	}
	p.b, p.readers = nil, nil
}

// writeRequestTooLarge refuses a request whose body and its copies would
// take more than one request may hold (byteBudget.maxHold).
func writeRequestTooLarge(w http.ResponseWriter) {
	writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large",
		"Request is too large to process: reduce the size of its tools, schemas or other fields.")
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
	b.WriteString("# HELP gateway_image_body_budget_bytes Process-wide budget for image upload bytes held by in-flight image jobs (a third of limits.inflight_request_body_bytes, at most 64 MiB).\n")
	b.WriteString("# TYPE gateway_image_body_budget_bytes gauge\n")
	fmt.Fprintf(&b, "gateway_image_body_budget_bytes %d\n", ilimit)
	b.WriteString("# HELP gateway_image_body_inflight_bytes Image upload bytes currently held by in-flight image jobs.\n")
	b.WriteString("# TYPE gateway_image_body_inflight_bytes gauge\n")
	fmt.Fprintf(&b, "gateway_image_body_inflight_bytes %d\n", iused)
	b.WriteString("# HELP gateway_image_body_budget_refused_total Image requests refused with 503 gateway_busy because the image body budget was full.\n")
	b.WriteString("# TYPE gateway_image_body_budget_refused_total counter\n")
	fmt.Fprintf(&b, "gateway_image_body_budget_refused_total %d\n", irefused)
	sb := s.sealedBodyBudget
	slimit, sused, srefused := int64(0), int64(0), uint64(0)
	if sb != nil {
		slimit, sused, srefused = sb.limit, sb.used.Load(), sb.refused.Load()
	}
	b.WriteString("# HELP gateway_sealed_body_budget_bytes Process-wide budget for sealed (EHBP) request-body bytes held by in-flight requests (limits.inflight_request_body_bytes, at most 192 MiB).\n")
	b.WriteString("# TYPE gateway_sealed_body_budget_bytes gauge\n")
	fmt.Fprintf(&b, "gateway_sealed_body_budget_bytes %d\n", slimit)
	b.WriteString("# HELP gateway_sealed_body_inflight_bytes Sealed (EHBP) request-body bytes currently held by in-flight requests.\n")
	b.WriteString("# TYPE gateway_sealed_body_inflight_bytes gauge\n")
	fmt.Fprintf(&b, "gateway_sealed_body_inflight_bytes %d\n", sused)
	b.WriteString("# HELP gateway_sealed_body_budget_refused_total Sealed (EHBP) requests refused with 503 gateway_busy because the sealed body budget was full.\n")
	b.WriteString("# TYPE gateway_sealed_body_budget_refused_total counter\n")
	fmt.Fprintf(&b, "gateway_sealed_body_budget_refused_total %d\n", srefused)
	b.WriteString("# HELP gateway_dedupe_capture_inflight_bytes Bytes of id-less dedupe response captures held by in-flight requests.\n")
	b.WriteString("# TYPE gateway_dedupe_capture_inflight_bytes gauge\n")
	fmt.Fprintf(&b, "gateway_dedupe_capture_inflight_bytes %d\n", dedupeCaptureBudget.used.Load())
	b.WriteString("# HELP gateway_dedupe_capture_budget_overflows_total Dedupe captures stopped because the in-flight capture budget was full (the response is delivered; only its replay copy is skipped).\n")
	b.WriteString("# TYPE gateway_dedupe_capture_budget_overflows_total counter\n")
	fmt.Fprintf(&b, "gateway_dedupe_capture_budget_overflows_total %d\n", dedupeCaptureBudget.refused.Load())
	return b.String()
}
