package router

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-gateway/internal/notifications"
)

// While a primary with the automatic role hands over, it holds new buyer
// requests instead of refusing them, and sends them to the new primary once
// that one serves. A handoff that is undone serves them here.

// PeerClientIPHeader carries the buyer's address to the peer. It is read on
// the peer listener only, where the sender has proven the peer key.
const PeerClientIPHeader = "X-Malibu-Peer-Client-IP"

const (
	// A held request waits until the end of the window, which starts with the
	// fence and covers the drain and the promotion.
	switchHoldMargin    = 20 * time.Second
	switchHoldMaxWindow = 65 * time.Second

	switchHoldMaxRequests = 512
	switchHoldMaxBody     = 32 << 20
	switchHoldMaxBodies   = 128 << 20
	switchHoldMaxHeader   = 64 << 10
	// switchHoldBodyTime is how long a held request may take to send its body.
	switchHoldBodyTime = 10 * time.Second
	// switchHoldBodyRest is what a body gets that was still being sent when its
	// request went on. The public listener gives every request as much.
	switchHoldBodyRest = 60 * time.Second
	// switchHoldRelayBlind keeps a relay-blind request well inside the 30 s of
	// its route reservation.
	switchHoldRelayBlind = 20 * time.Second

	// switchForwardMax bounds forwards that run at the same time.
	switchForwardMax = 1024

	// One client, an IPv4 address or an IPv6 /64, gets only a part of the above.
	switchClientMaxHeld     = 128
	switchClientMaxBodies   = 64 << 20
	switchClientMaxForwards = 256
	// switchForwardDial is how long a forward tries to reach the peer. Only
	// attempts that made no connection are repeated.
	switchForwardDial  = 5 * time.Second
	switchForwardRetry = 200 * time.Millisecond

	switchPeerPoll     = 200 * time.Millisecond
	switchPeerPollSlow = 2 * time.Second
)

// SwitchPeer is the other gateway of an automatic pair.
type SwitchPeer struct {
	// ForwardURL is the prefix under which the peer takes forwarded requests.
	ForwardURL *url.URL
	// Transport must reach only the verified peer and must not reuse
	// connections: net/http repeats some requests by itself on those.
	Transport http.RoundTripper
	// Ready reports that the peer is a standby that will take forwarded
	// requests once it serves.
	// answers: it will also run the store calls of answers that go on here.
	Ready func(ctx context.Context) (forwards, answers bool)
	// Serving reports that the peer took over these databases and serves.
	Serving func(ctx context.Context) bool
}

// switchClient is what one client uses.
type switchClient struct {
	held, forwards int
	bytes          int64
}

type switchHoldState struct {
	mu   sync.Mutex
	open bool
	// confirming: the fence is lifted, but the peer is asked once more. Held
	// requests stay held until that is decided.
	confirming bool
	clients    map[string]*switchClient
	until      time.Time
	changed    chan struct{} // closed and replaced on every change

	forwarding bool
	closing    bool // no new forwards: the databases are about to go
	stopWatch  context.CancelFunc

	held             int
	bytes            int64
	forwards         int
	regionalHeld     int
	regionalBytes    int64
	regionalForwards int

	total, refused, forwarded int
}

func (h *switchHoldState) wakeLocked() {
	if h.changed != nil {
		close(h.changed)
	}
	h.changed = make(chan struct{})
}

// clientLocked returns the client's entry; dropLocked removes an unused one.
func (h *switchHoldState) clientLocked(key string) *switchClient {
	c := h.clients[key]
	if c == nil {
		if h.clients == nil {
			h.clients = make(map[string]*switchClient)
		}
		c = &switchClient{}
		h.clients[key] = c
	}
	return c
}

func (h *switchHoldState) dropLocked(key string) {
	if c := h.clients[key]; c != nil && *c == (switchClient{}) {
		delete(h.clients, key)
	}
}

func (h *switchHoldState) setConfirming(v bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.confirming = v
}

// begin opens the hold. Called before the fence is set, so no request sees
// the fence without it. A repeated fence call moves the end of the window for
// new requests; those already held keep theirs.
func (h *switchHoldState) begin(window time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.open {
		h.total, h.refused, h.forwarded = 0, 0, 0
	}
	h.open, h.until = true, time.Now().Add(min(window, switchHoldMaxWindow))
	h.wakeLocked()
}

func (h *switchHoldState) isOpen() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.open
}

// end stops holding and forwarding. Held requests look at the fence again.
func (h *switchHoldState) end() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopWatch != nil {
		h.stopWatch()
		h.stopWatch = nil
	}
	h.confirming = false
	if !h.open && !h.forwarding {
		return
	}
	slog.Info("replication handoff: hold ended", "held_now", h.held, "held_total", h.total, "refused", h.refused, "forwarded", h.forwarded)
	h.open, h.forwarding = false, false
	h.wakeLocked()
}

// EndSwitchHold refuses the held requests: the process is shutting down.
func (s *Server) EndSwitchHold() {
	h := &s.switchHold
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.open {
		h.open = false
		h.wakeLocked()
	}
}

// watchSwitchPeer turns forwarding on once the peer serves. It starts with a
// drained fence, before which no peer can take over.
func (s *Server) watchSwitchPeer() {
	peer := s.replicationFence.hooks.Peer
	if peer == nil {
		return
	}
	h := &s.switchHold
	ctx, cancel := context.WithCancel(context.Background())
	h.mu.Lock()
	if h.stopWatch != nil {
		h.stopWatch()
	}
	h.stopWatch = cancel
	until := h.until
	h.mu.Unlock()
	go func() {
		for {
			if peer.Serving(ctx) {
				s.handOverAnswers()
				h.mu.Lock()
				if ctx.Err() == nil { // end cancels under the same lock
					h.forwarding = true
					h.wakeLocked()
					slog.Info("replication handoff: the peer serves; forwarding", "held", h.held)
				}
				h.mu.Unlock()
				return
			}
			wait := switchPeerPoll
			if time.Now().After(until) {
				wait = switchPeerPollSlow
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		}
	}()
}

type switchAnswer int

const (
	switchRefuse switchAnswer = iota
	switchServe               // look at the fence again
	switchForward
	switchGone // the client left, or was answered
)

// holdable reports whether a fenced request may wait or be forwarded.
func holdable(r *http.Request) bool {
	path := r.URL.Path
	return strings.HasPrefix(path, "/") && r.Method != http.MethodConnect &&
		!strings.HasPrefix(path, "/admin/") && !strings.HasPrefix(path, "/internal/") &&
		// A session through this gateway would be cut when it steps back.
		r.Header.Get("Upgrade") == "" &&
		// One hop only.
		!peerForwarded(r)
}

// awaitSwitch decides about a request that met the fence. With switchForward
// the caller owns one forward on the returned client key and must pass it to
// forwardToPeer (which calls leaveForward with that exact key).
func (s *Server) awaitSwitch(w http.ResponseWriter, r *http.Request) (switchAnswer, string) {
	if s.replicationFence.hooks.Peer == nil || !holdable(r) {
		return switchRefuse, ""
	}
	h := &s.switchHold
	// Reject oversized or closed/saturated switch-hold requests before any
	// speculative regional key lookup touches HMAC/SQLite.
	if headerBytes(r) > switchHoldMaxHeader {
		h.mu.Lock()
		h.refused++
		h.mu.Unlock()
		return switchRefuse, ""
	}
	h.mu.Lock()
	if s.replicationFence.open() {
		h.mu.Unlock()
		return switchServe, ""
	}
	isTrustedReg := s.isTrustedRegionalIngress(r)
	if h.closing || (!h.open && !h.forwarding) ||
		(h.forwarding && (h.forwards >= switchForwardMax || (isTrustedReg && h.regionalForwards >= switchRegionalMaxForwards))) ||
		(!h.forwarding && (h.held >= switchHoldMaxRequests || (isTrustedReg && h.regionalHeld >= switchRegionalMaxHeld))) {
		h.refused++
		h.mu.Unlock()
		return switchRefuse, ""
	}
	h.mu.Unlock()

	key := s.switchClientKey(r)
	isRegional := isRegionalSwitchKey(key)
	maxHeld, maxForwards, _ := switchClientLimits(key)
	h.mu.Lock()
	placed, until := false, time.Time{}
	leave := func(a switchAnswer) (switchAnswer, string) { // called with h.mu
		if placed {
			h.held--
			if isRegional {
				h.regionalHeld--
			}
			h.clientLocked(key).held--
		}
		if a == switchRefuse {
			h.refused++
		}
		h.dropLocked(key)
		h.mu.Unlock()
		return a, key
	}
	for {
		if s.replicationFence.open() && !(placed && h.confirming) {
			return leave(switchServe)
		}
		if h.forwarding {
			c := h.clientLocked(key)
			if h.closing || h.forwards >= switchForwardMax ||
				(isRegional && h.regionalForwards >= switchRegionalMaxForwards) ||
				c.forwards >= maxForwards {
				return leave(switchRefuse)
			}
			c.forwards++
			h.forwards++
			if isRegional {
				h.regionalForwards++
			}
			h.forwarded++
			return leave(switchForward)
		}
		if !placed {
			until = h.until
		}
		left := time.Until(until)
		if !h.open || h.closing || left <= 0 {
			return leave(switchRefuse)
		}
		if !placed {
			c := h.clientLocked(key)
			if h.held >= switchHoldMaxRequests ||
				(isRegional && h.regionalHeld >= switchRegionalMaxHeld) ||
				c.held >= maxHeld || headerBytes(r) > switchHoldMaxHeader {
				return leave(switchRefuse)
			}
			placed = true
			start := time.Now()
			h.held++
			if isRegional {
				h.regionalHeld++
			}
			c.held++
			h.total++
			h.mu.Unlock()
			// net/http notices a client that left only once the body was read.
			err := s.bufferHeldBody(w, r, key, until)
			relayBlind := err == nil && heldRelayBlind(r)
			h.mu.Lock()
			if errors.Is(err, errHoldRefused) {
				return leave(switchRefuse)
			}
			if limit := start.Add(switchHoldRelayBlind); relayBlind && limit.Before(until) {
				until = limit
			}
			if err != nil {
				a, k := leave(switchGone)
				s.writeHeldBodyError(w, r, err)
				return a, k
			}
			continue
		}
		changed := h.changed
		h.mu.Unlock()
		timer := time.NewTimer(left)
		gone := false
		select {
		case <-changed:
		case <-timer.C:
		case <-r.Context().Done():
			gone = true
		}
		timer.Stop()
		h.mu.Lock()
		if gone {
			// It may still read, after it closed only its own side.
			a, k := leave(switchGone)
			s.writeReplicationFenced(w, r)
			return a, k
		}
	}
}

// switchClientKey is the client that the bounds for one client count.
// On trusted regional ingress, authenticated buyer API keys are bucketed by
// verified account ID (falling back to key ID), while keyless/unauthenticated
// regional requests share one smaller bounded regional bucket.
func (s *Server) switchClientKey(r *http.Request) string {
	if s.isTrustedRegionalIngress(r) {
		if v, ok := s.resolveVerifiedRegionalKey(r); ok {
			if v.AccountID != "" {
				return "regional\x00acct\x00" + v.AccountID
			}
			if v.KeyID != "" {
				return "regional\x00key\x00" + v.KeyID
			}
		}
		return switchRegionalKeylessClientKey
	}
	return signupIPKey(s.clientIP(r))
}

func headerBytes(r *http.Request) int {
	n := len(r.RequestURI) + len(r.Host)
	for k, vs := range r.Header {
		for _, v := range vs {
			n += len(k) + len(v)
		}
	}
	return n
}

func (s *Server) leaveForward(key string) {
	h := &s.switchHold
	h.mu.Lock()
	defer h.mu.Unlock()
	h.forwards--
	if isRegionalSwitchKey(key) {
		h.regionalForwards--
	}
	h.clientLocked(key).forwards--
	h.dropLocked(key)
}

var errHoldRefused = errors.New("the request body cannot be held")

const switchHoldChunk = 32 << 10

// bufferHeldBody reads the body into memory, within the bounds. When the
// request can go on before the body is complete, the rest stays with the
// client's connection. When the hold ends without that, reading stops at once.
func (s *Server) bufferHeldBody(w http.ResponseWriter, r *http.Request, key string, until time.Time) error {
	if heldBodyOf(r) != nil || r.Body == nil || r.Body == http.NoBody {
		return nil
	}
	if r.ContentLength > switchHoldMaxBody {
		return errHoldRefused
	}
	h := &s.switchHold
	rc := http.NewResponseController(w)
	if limit := time.Now().Add(switchHoldBodyTime); limit.Before(until) {
		until = limit
	}
	_ = rc.SetReadDeadline(until)
	stop, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		for {
			h.mu.Lock()
			changed, over := h.changed, s.holdOverLocked()
			h.mu.Unlock()
			if over {
				_ = rc.SetReadDeadline(time.Unix(1, 0))
				return
			}
			select {
			case <-changed:
			case <-stop:
				return
			}
		}
	}()
	b := &heldBody{hold: h, key: key}
	err := b.fill(r, s.switchGoesOn)
	close(stop)
	<-stopped
	if err != nil {
		b.release()
		if isRequestBodyTimeout(err) || errors.Is(err, errHoldRefused) {
			w.Header().Set("Connection", "close") // the rest was not read
			return errHoldRefused
		}
		return err
	}
	if b.rest != nil {
		_ = rc.SetReadDeadline(time.Now().Add(switchHoldBodyRest))
	} else {
		r.ContentLength = b.size
		r.TransferEncoding = nil
	}
	r.Body = b
	return nil
}

// holdOverLocked: held requests can only be refused now. Called with h.mu.
func (s *Server) holdOverLocked() bool {
	h := &s.switchHold
	return h.closing || !h.open && !h.forwarding && s.ReplicationFenced()
}

// switchGoesOn: a held request can be served or forwarded now.
func (s *Server) switchGoesOn() bool {
	h := &s.switchHold
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.forwarding && !h.closing || !s.ReplicationFenced() && !h.confirming
}

// heldBody gives its share of the bodies' bound back once it was read, or with
// releaseHeldBody.
type heldBody struct {
	hold   *switchHoldState
	key    string
	chunks [][]byte
	size   int64
	rest   io.ReadCloser // what the client still sends; nil after its end

	mu       sync.Mutex
	reserved int64
}

func (b *heldBody) fill(r *http.Request, goesOn func() bool) error {
	for {
		last := len(b.chunks) - 1
		if last < 0 || len(b.chunks[last]) == cap(b.chunks[last]) {
			n := int64(switchHoldChunk)
			if r.ContentLength >= 0 {
				n = max(1, min(n, r.ContentLength-b.size)) // 1: to see the end
			}
			if !b.reserve(n) {
				return errHoldRefused
			}
			b.chunks = append(b.chunks, make([]byte, 0, n))
			last++
		}
		c := b.chunks[last]
		n, err := r.Body.Read(c[len(c):cap(c)])
		b.chunks[last] = c[:len(c)+n]
		if b.size += int64(n); b.size > switchHoldMaxBody {
			return errHoldRefused
		}
		if err == io.EOF {
			_ = r.Body.Close()
			return nil
		}
		if err != nil {
			return err
		}
		if goesOn() {
			b.rest = r.Body
			return nil
		}
	}
}

func (b *heldBody) reserve(n int64) bool {
	b.hold.mu.Lock()
	defer b.hold.mu.Unlock()
	isRegional := isRegionalSwitchKey(b.key)
	_, _, maxBodies := switchClientLimits(b.key)
	c := b.hold.clientLocked(b.key)
	if b.hold.bytes+n > switchHoldMaxBodies ||
		(isRegional && b.hold.regionalBytes+n > switchRegionalMaxBodies) ||
		c.bytes+n > maxBodies {
		return false
	}
	b.hold.bytes += n
	if isRegional {
		b.hold.regionalBytes += n
	}
	c.bytes += n
	b.mu.Lock()
	b.reserved += n
	b.mu.Unlock()
	return true
}

func (b *heldBody) release() {
	b.mu.Lock()
	n := b.reserved
	b.reserved = 0
	b.mu.Unlock()
	if n > 0 {
		b.hold.mu.Lock()
		b.hold.bytes -= n
		if isRegionalSwitchKey(b.key) {
			b.hold.regionalBytes -= n
		}
		b.hold.clientLocked(b.key).bytes -= n
		b.hold.dropLocked(b.key)
		b.hold.mu.Unlock()
	}
}

func (b *heldBody) Read(p []byte) (int, error) {
	for len(b.chunks) > 0 {
		if len(b.chunks[0]) == 0 {
			b.chunks = b.chunks[1:]
			continue
		}
		n := copy(p, b.chunks[0])
		b.chunks[0] = b.chunks[0][n:]
		return n, nil
	}
	b.chunks = nil
	b.release()
	if b.rest != nil {
		return b.rest.Read(p)
	}
	return 0, io.EOF
}

func (b *heldBody) Close() error {
	b.release()
	if b.rest != nil {
		return b.rest.Close()
	}
	return nil
}

// releaseHeldBody ends the share of a request that did not read its body to
// the end. net/http closes only the body it made.
func releaseHeldBody(b *heldBody) {
	if b != nil {
		b.release()
	}
}

// heldBodyOf returns the body that bufferHeldBody left, or nil.
func heldBodyOf(r *http.Request) *heldBody {
	b, _ := r.Body.(*heldBody)
	return b
}

// heldRelayBlind reports a request that carries a relay-blind envelope.
func heldRelayBlind(r *http.Request) bool {
	const sentinel = "relay-blind-request-"
	b := heldBodyOf(r)
	if b == nil {
		return false
	}
	var edge []byte // the end of what came before
	for _, c := range b.chunks {
		if bytes.Contains(c, []byte(sentinel)) || bytes.Contains(append(edge, c[:min(len(c), len(sentinel))]...), []byte(sentinel)) {
			return true
		}
		edge = append(edge, c[max(0, len(c)-len(sentinel)):]...)
		edge = append([]byte(nil), edge[max(0, len(edge)-len(sentinel)):]...)
	}
	return false
}

func (s *Server) writeHeldBodyError(w http.ResponseWriter, r *http.Request, err error) {
	if s.anthropicRoute(r) {
		writeAnthropicRequestBodyReadError(w, err)
		return
	}
	writeRequestBodyReadError(w, err)
}

func (s *Server) anthropicRoute(r *http.Request) bool {
	return (r.URL.Path == "/v1/messages" || r.URL.Path == "/v1/messages/count_tokens") && s.cfg.Features.AnthropicMessagesEnabled
}

// forwardToPeer sends a request that this gateway never began to process to
// the new primary, and streams the answer back. w is the plain writer: the
// peer has already applied this gateway's response rules.
func (s *Server) forwardToPeer(w http.ResponseWriter, r *http.Request, clientKey string) {
	defer s.leaveForward(clientKey)
	peer := s.replicationFence.hooks.Peer
	clientIP := s.clientIP(r)
	body := &clientBody{ReadCloser: r.Body}
	if r.Body != nil && r.Body != http.NoBody {
		r.Body = body
	}
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			base := peer.ForwardURL
			pr.Out.URL.Scheme, pr.Out.URL.Host = base.Scheme, base.Host
			pr.Out.URL.Path = base.Path + pr.In.URL.Path
			pr.Out.URL.RawPath = base.Path + pr.In.URL.EscapedPath()
			pr.Out.URL.RawQuery = pr.In.URL.RawQuery
			pr.Out.Host = pr.In.Host
			pr.Out.Header.Del("X-Real-IP")
			pr.Out.Header.Del(malibuIngressHeader)
			pr.Out.Header.Del("Expect")
			pr.Out.Header.Set(PeerClientIPHeader, clientIP)
		},
		Transport:     &dialRetryTransport{next: peer.Transport},
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			// A cut upload reaches the peer as a cut connection, and the peer's
			// 400 for that can come back before the transport reports the failed
			// read. Only this gateway knows why the upload ended: a timeout is a
			// 408, which clients send again. Any other answer stands, because the
			// peer may have acted without reading the whole body.
			if resp.StatusCode == http.StatusBadRequest {
				if err := body.failed(); err != nil {
					return err // to ErrorHandler
				}
			}
			// The peer sets its own.
			w.Header().Del("X-Request-ID")
			return nil
		},
		// Not with the request it gets, which has the path at the peer.
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			// First: a failed read of the client's body also ends the context.
			if readErr := body.failed(); readErr != nil {
				// The peer never got a whole request.
				s.writeHeldBodyError(w, r, readErr)
				return
			}
			if errors.Is(err, errPeerNotReached) {
				slog.Warn("replication handoff: the peer was not reached", "path", logSafePath(r.URL.Path), "error", err)
				s.writeReplicationFenced(w, r)
				return
			}
			// Also when the client seems to have left. Without an answer
			// net/http would send an empty 200.
			level := slog.LevelError
			if r.Context().Err() != nil {
				level = slog.LevelInfo
			}
			slog.Log(context.Background(), level, "replication handoff: a forwarded request failed", "path", logSafePath(r.URL.Path), "error", err)
			s.writeForwardFailed(w, r)
		},
		ErrorLog: slog.NewLogLogger(slog.Default().Handler(), slog.LevelWarn),
	}
	proxy.ServeHTTP(w, r)
}

func (s *Server) writeForwardFailed(w http.ResponseWriter, r *http.Request) {
	// The status alone would make the SDKs send it again.
	w.Header().Set(shouldRetryHeader, "false")
	const message = "The connection was lost while the API was handing over to another instance. The request may have been processed."
	if s.anthropicRoute(r) {
		writeAnthropicMessagesError(w, http.StatusBadGateway, "server_error", "replication_forward_failed", message)
		return
	}
	writeError(w, http.StatusBadGateway, "server_error", "replication_forward_failed", message)
}

// clientBody remembers why the client's body could not be read.
type clientBody struct {
	io.ReadCloser
	mu      sync.Mutex
	reading int
	closed  bool
	err     error
}

func (b *clientBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	before := !b.closed
	b.reading++
	b.mu.Unlock()
	n, err := b.ReadCloser.Read(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.reading--
	// A read that fails ends the request's context first, and with that the
	// transport may close the body before the read returns.
	if err != nil && err != io.EOF && before && !errors.Is(err, http.ErrBodyReadAfterClose) && b.err == nil {
		b.err = err
	}
	return n, err
}

func (b *clientBody) Close() error {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	return b.ReadCloser.Close()
}

// failed returns the error of the client's body. A read that is just failing
// gets a moment to say so.
func (b *clientBody) failed() error {
	for end := time.Now().Add(clientBodyFailWait); ; time.Sleep(time.Millisecond) {
		b.mu.Lock()
		err, reading := b.err, b.reading
		b.mu.Unlock()
		if err != nil || reading == 0 || time.Now().After(end) {
			return err
		}
	}
}

const clientBodyFailWait = 200 * time.Millisecond

var errPeerNotReached = errors.New("no connection to the peer")

// dialRetryTransport repeats an attempt only while no connection to the peer
// was made, so no request is ever sent twice.
type dialRetryTransport struct{ next http.RoundTripper }

func (t *dialRetryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	body := req.Body
	closeBody := func() {
		if body != nil {
			_ = body.Close()
		}
	}
	until := time.Now().Add(switchForwardDial)
	for {
		connected := make(chan struct{})
		var once sync.Once
		ctx := httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
			GotConn: func(httptrace.GotConnInfo) { once.Do(func() { close(connected) }) },
		})
		out := req.Clone(ctx)
		if body != nil {
			// A failed dial closes the body without reading it.
			out.Body = &lateCloseBody{ReadCloser: body, sent: connected}
		}
		resp, err := t.next.RoundTrip(out)
		if err == nil {
			return resp, nil
		}
		select {
		case <-connected:
			closeBody()
			return nil, err
		default:
		}
		if req.Context().Err() != nil {
			closeBody()
			return nil, err
		}
		if time.Now().After(until) {
			closeBody()
			return nil, errors.Join(errPeerNotReached, err)
		}
		select {
		case <-req.Context().Done():
		case <-time.After(switchForwardRetry):
		}
	}
}

// lateCloseBody passes a Close on only after a connection was made.
type lateCloseBody struct {
	io.ReadCloser
	sent <-chan struct{}
}

func (b *lateCloseBody) Close() error {
	select {
	case <-b.sent:
		return b.ReadCloser.Close()
	default:
		return nil
	}
}

// RefuseForward answers forwarded requests on a gateway that does not serve.
func RefuseForward(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/v1/messages" || r.URL.Path == "/v1/messages/count_tokens" {
		writeAnthropicMessagesError(w, http.StatusServiceUnavailable, "server_error", "replication_fenced", replicationFencedMessage)
		return
	}
	writeError(w, http.StatusServiceUnavailable, "server_error", "replication_fenced", replicationFencedMessage)
}

type peerForwardedKey struct{}

func peerForwarded(r *http.Request) bool {
	v, _ := r.Context().Value(peerForwardedKey{}).(bool)
	return v
}

// PeerForwardHandler serves requests that the former primary forwards. Mount
// it only on the peer listener: it trusts the sender for the buyer's address.
// buyers is this gateway's public handler; open tells whether it serves yet.
func (s *Server) PeerForwardHandler(buyers http.Handler, open func() bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clientIP := r.Header.Get(PeerClientIPHeader)
		ip := net.ParseIP(clientIP)
		ctx := context.WithValue(r.Context(), peerForwardedKey{}, true)
		if ip == nil || !holdable(r) || operationalPath(r.URL.Path) && r.URL.Path != notifications.UnsubscribePath || fenceExemptRequest(r) {
			http.NotFound(w, r)
			return
		}
		r = r.WithContext(ctx)
		if !open() || s.NotReady() || s.ReplicationFenced() {
			s.writeReplicationFenced(w, r)
			return
		}
		r.Header.Del(PeerClientIPHeader)
		r.Header.Del(malibuIngressHeader)
		r.Header.Set("X-Real-IP", clientIP)
		r.Header.Set("X-Forwarded-For", clientIP)
		r.Header.Set("X-Forwarded-Proto", "https")
		r.RemoteAddr = net.JoinHostPort(clientIP, "0")
		r.RequestURI = r.URL.RequestURI()
		r.TLS = nil
		buyers.ServeHTTP(w, r)
	})
}

func (s *Server) switchHoldStatus() map[string]any {
	h := &s.switchHold
	h.mu.Lock()
	defer h.mu.Unlock()
	return map[string]any{
		"held": h.held, "held_bytes": h.bytes, "forwarding": h.forwarding, "forwards": h.forwards,
		"held_total": h.total, "refused": h.refused, "forwarded_total": h.forwarded,
	}
}
