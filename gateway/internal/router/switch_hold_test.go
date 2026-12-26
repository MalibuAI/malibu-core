package router

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/replica"
)

// switchRig is a former primary with its public listener, and the new primary
// behind the real peer channel.
type switchRig struct {
	old, next     *Server
	public        string
	peerAddr      string
	peerServes    atomic.Bool // what the peer reports
	peerOpen      atomic.Bool // whether it takes forwarded requests
	peerClear     atomic.Bool // the peer answers as a standby
	peerForwards  atomic.Bool // and will take forwarded requests
	peerAnswers   atomic.Bool // and store calls of answers
	checkUnfence  func() error
	answers       AnswerHandoff
	persisted     func(fenced, answers bool) error
	ready         func(context.Context) bool // replaces the answer of the two flags above
	demoted       atomic.Bool
	servedByOld   atomic.Int64
	servedByNext  atomic.Int64
	uploadTime    time.Duration    // read deadline of the public listener
	app           http.HandlerFunc // the buyers' handler of both gateways
	forwardClient *http.Client
}

func newSwitchRig(t *testing.T, app http.HandlerFunc, set ...func(*switchRig)) *switchRig {
	t.Helper()
	rig := &switchRig{app: app}
	for _, f := range set {
		f(rig)
	}
	rig.peerOpen.Store(true)
	rig.peerClear.Store(true)
	rig.peerForwards.Store(true)
	id, err := replica.NewPeerIdentity(bytes.Repeat([]byte{7}, replica.SeedBytes))
	if err != nil {
		t.Fatal(err)
	}
	edit := func(cfg *config.Config) {
		cfg.Coordinator.OperatorKey = "op_secret"
		cfg.Features.AnthropicMessagesEnabled = true
	}
	_, rig.next = newReadinessHarness(t, edit, WithReplicationFence(ReplicationFenceHooks{
		Role: "primary",
		Peer: &SwitchPeer{Serving: func(context.Context) bool { return true }},
	}))
	buyers := rig.next.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rig.servedByNext.Add(1)
		w.Header().Set("X-Served-By", "next")
		app(w, r)
	}))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	rig.peerAddr = ln.Addr().String()
	peerSrv := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: replica.Handler(nil, replica.HandlerOptions{
		Forward: rig.next.PeerForwardHandler(buyers, rig.peerOpen.Load),
	})}
	go func() { _ = peerSrv.Serve(tls.NewListener(ln, id.ServerTLS())) }()
	t.Cleanup(func() { _ = peerSrv.Close() })
	rig.forwardClient = &http.Client{Transport: id.ForwardTransport()}

	base := &url.URL{Scheme: "https", Host: rig.peerAddr, Path: replica.ForwardPrefix}
	var admin http.Handler
	admin, rig.old = newReadinessHarness(t, edit, WithReplicationFence(ReplicationFenceHooks{
		Role:             "primary",
		ManagedFrontDoor: true,
		Generations:      func() map[string]string { return map[string]string{"gateway": "abcd1234/5"} },
		CheckFence: func(context.Context) error {
			if !rig.peerClear.Load() {
				return ErrPeerUnclear
			}
			return nil
		},
		CheckUnfence: func(context.Context) error {
			if rig.checkUnfence != nil {
				return rig.checkUnfence()
			}
			return nil
		},
		DemoteReset:  func(context.Context) ([]string, error) { rig.demoted.Store(true); return nil, nil },
		Answers:      rig.answers,
		PersistFence: rig.persisted,
		Peer: &SwitchPeer{
			ForwardURL: base, Transport: id.ForwardTransport(),
			Ready: func(ctx context.Context) (bool, bool) {
				if rig.ready != nil {
					return rig.ready(ctx), false
				}
				return rig.peerClear.Load() && rig.peerForwards.Load(), rig.peerAnswers.Load()
			},
			Serving: func(context.Context) bool { return rig.peerServes.Load() },
		},
	}))
	local := rig.old.middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rig.servedByOld.Add(1)
		w.Header().Set("X-Served-By", "old")
		app(w, r)
	}))
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rig.uploadTime > 0 && r.Method == http.MethodPost && !strings.HasPrefix(r.URL.Path, "/admin/") {
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(rig.uploadTime))
		}
		if strings.HasPrefix(r.URL.Path, "/admin/replication/") || strings.HasPrefix(r.URL.Path, "/internal/") {
			admin.ServeHTTP(w, r)
			return
		}
		local.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	t.Cleanup(rig.old.switchHold.end)
	rig.public = front.URL
	return rig
}

func (rig *switchRig) admin(t *testing.T, path, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, rig.public+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer op_secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func (rig *switchRig) fence(t *testing.T) {
	t.Helper()
	if code, body := rig.admin(t, "/admin/replication/fence", `{"drain_timeout_seconds":5}`); code != http.StatusOK {
		t.Fatalf("fence = %d (%s)", code, body)
	}
}

func (rig *switchRig) held() int {
	rig.old.switchHold.mu.Lock()
	defer rig.old.switchHold.mu.Unlock()
	return rig.old.switchHold.held
}

type holdAnswer struct {
	code   int
	body   string
	header http.Header
	err    error
}

func (rig *switchRig) send(req *http.Request) <-chan holdAnswer {
	out := make(chan holdAnswer, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			out <- holdAnswer{err: err}
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		out <- holdAnswer{resp.StatusCode, string(b), resp.Header, err}
	}()
	return out
}

func (rig *switchRig) post(path, body string) *http.Request {
	req, _ := http.NewRequest(http.MethodPost, rig.public+path, strings.NewReader(body))
	return req
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("timed out waiting: %s", what)
}

func wait(t *testing.T, c <-chan holdAnswer) holdAnswer {
	t.Helper()
	select {
	case a := <-c:
		return a
	case <-time.After(15 * time.Second):
		t.Fatal("no answer")
		return holdAnswer{}
	}
}

// echo refuses a body that it could not read to the end, like the API's own
// handlers.
func echo(w http.ResponseWriter, r *http.Request) {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		writeRequestBodyReadError(w, err)
		return
	}
	_, _ = w.Write(append([]byte("echo:"), b...))
}

func TestSwitchHoldServesHereAfterUnfence(t *testing.T) {
	rig := newSwitchRig(t, func(w http.ResponseWriter, r *http.Request) {
		// Handlers bound the body read; a held body was read already, so the
		// bound must not end the request.
		if r.Method == http.MethodPost {
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(50 * time.Millisecond))
		}
		b, _ := io.ReadAll(r.Body)
		select {
		case <-r.Context().Done():
			t.Error("the request ended early")
		case <-time.After(200 * time.Millisecond):
		}
		_, _ = w.Write(append([]byte("echo:"), b...))
	})
	rig.fence(t)
	c := rig.send(rig.post("/v1/chat/completions", "hello"))
	get, _ := http.NewRequest(http.MethodGet, rig.public+"/v1/models", nil)
	c2 := rig.send(get)
	eventually(t, "two held", func() bool { return rig.held() == 2 })
	if n := rig.old.InFlightBuyerRequests(); n != 0 {
		t.Fatalf("held requests count as in flight: %d", n)
	}
	if code, body := rig.admin(t, "/admin/replication/unfence", ""); code != http.StatusOK {
		t.Fatalf("unfence = %d (%s)", code, body)
	}
	for _, a := range []holdAnswer{wait(t, c), wait(t, c2)} {
		if a.err != nil || a.code != http.StatusOK || a.header.Get("X-Served-By") != "old" {
			t.Fatalf("answer after unfence: %+v", a)
		}
	}
	if rig.servedByNext.Load() != 0 {
		t.Fatal("a request went to the peer")
	}
	rig.old.switchHold.mu.Lock()
	held, b, clients := rig.old.switchHold.held, rig.old.switchHold.bytes, len(rig.old.switchHold.clients)
	rig.old.switchHold.mu.Unlock()
	if held != 0 || b != 0 || clients != 0 {
		t.Fatalf("held=%d bytes=%d clients=%d after the hold", held, b, clients)
	}
}

func TestSwitchHoldBounds(t *testing.T) {
	rig := newSwitchRig(t, echo)
	h := &rig.old.switchHold
	refused := func(what string, req *http.Request) {
		t.Helper()
		a := wait(t, rig.send(req))
		if a.code != http.StatusServiceUnavailable || a.header.Get("Retry-After") != "2" || !strings.Contains(a.body, "replication_fenced") {
			t.Fatalf("%s: %+v", what, a)
		}
	}
	rig.fence(t)
	set := func(f func()) { h.mu.Lock(); f(); h.mu.Unlock() }

	set(func() { h.held = switchHoldMaxRequests })
	refused("count", rig.post("/v1/chat/completions", "x"))
	set(func() { h.held = 0; h.bytes = switchHoldMaxBodies })
	refused("all bodies", rig.post("/v1/chat/completions", "x"))
	set(func() { h.bytes = 0 })

	client := func(c switchClient) { set(func() { h.clients = map[string]*switchClient{"127.0.0.1": &c} }) }
	client(switchClient{held: switchClientMaxHeld})
	refused("one client's count", rig.post("/v1/chat/completions", "x"))
	client(switchClient{bytes: switchClientMaxBodies})
	refused("one client's bodies", rig.post("/v1/chat/completions", "x"))
	set(func() { h.clients = nil })

	fat := rig.post("/v1/chat/completions", "x")
	fat.Header.Set("X-Fat", strings.Repeat("a", switchHoldMaxHeader))
	refused("headers", fat)

	big := rig.post("/v1/chat/completions", "x")
	big.Body, big.ContentLength = io.NopCloser(io.LimitReader(zeroes{}, switchHoldMaxBody+1)), -1
	refused("one body", big)
	up := rig.post("/v1/realtime", "")
	up.Header.Set("Connection", "Upgrade")
	up.Header.Set("Upgrade", "websocket")
	refused("upgrade", up)
	refused("admin", rig.post("/admin/settlement/reconcile", ""))

	set(func() { h.until = time.Now().Add(150 * time.Millisecond) })
	start := time.Now()
	refused("time", rig.post("/v1/chat/completions", "x"))
	if d := time.Since(start); d < 100*time.Millisecond || d > 3*time.Second {
		t.Fatalf("held for %v", d)
	}
	refused("after the window", rig.post("/v1/chat/completions", "x"))

	set(func() { h.until = time.Now().Add(time.Minute) })
	ctx, cancel := context.WithCancel(context.Background())
	c := rig.send(rig.post("/v1/chat/completions", "x").WithContext(ctx))
	eventually(t, "held", func() bool { return rig.held() == 1 })
	cancel()
	if a := wait(t, c); a.err == nil {
		t.Fatalf("cancelled request answered: %+v", a)
	}
	eventually(t, "the place is free", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.held == 0 && h.bytes == 0
	})

	c = rig.send(rig.post("/v1/chat/completions", "x"))
	eventually(t, "held", func() bool { return rig.held() == 1 })
	rig.old.EndSwitchHold()
	if a := wait(t, c); a.code != http.StatusServiceUnavailable {
		t.Fatalf("at shutdown: %+v", a)
	}
	if rig.servedByOld.Load()+rig.servedByNext.Load() != 0 {
		t.Fatal("a refused request was served")
	}
}

type zeroes struct{}

func (zeroes) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// Without a peer that can take over nothing is held.
func TestSwitchHoldNeedsAStandby(t *testing.T) {
	rig := newSwitchRig(t, echo)
	check := func(what string) {
		t.Helper()
		rig.fence(t)
		start := time.Now()
		if a := wait(t, rig.send(rig.post("/v1/chat/completions", "x"))); a.code != http.StatusServiceUnavailable || time.Since(start) > 2*time.Second {
			t.Fatalf("%s: %+v after %v", what, a, time.Since(start))
		}
	}
	rig.peerClear.Store(false)
	check("no answer")
	if code, body := rig.admin(t, "/admin/replication/unfence", ""); code != http.StatusOK {
		t.Fatalf("unfence = %d (%s)", code, body)
	}
	rig.peerClear.Store(true)
	rig.peerForwards.Store(false)
	check("a standby that takes no forwards")
}

func TestSwitchForwardsHeldAndLateRequests(t *testing.T) {
	type seen struct {
		ip, path, raw, query, host, proto, uri string
		header                                 http.Header
	}
	var mu sync.Mutex
	var got []seen
	var rig *switchRig
	rig = newSwitchRig(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = append(got, seen{rig.next.clientIP(r), r.URL.Path, r.URL.EscapedPath(), r.URL.RawQuery, r.Host, r.Header.Get("X-Forwarded-Proto"), r.RequestURI, r.Header.Clone()})
		mu.Unlock()
		if rig.next.InFlightBuyerRequests() != 1 {
			t.Error("a forwarded request is not in flight on the new primary")
		}
		w.Header().Set(privacyClassHeader, "c1")
		echo(w, r)
	})
	rig.fence(t)
	req := rig.post("/v1/a%2Fb//c?x=1;y=%20", "held")
	req.Host = "api.example.com"
	req.Header.Set("Authorization", "Bearer k")
	req.Header.Set(PeerClientIPHeader, "203.0.113.9") // a buyer's copy counts for nothing
	req.Header.Set("X-Forwarded-For", "203.0.113.8")
	req.Header.Set("X-Real-IP", "203.0.113.7")
	req.Header.Set("Connection", "X-Hop")
	req.Header.Set("X-Hop", "1")
	c := rig.send(req)
	eventually(t, "held", func() bool { return rig.held() == 1 })
	rig.peerServes.Store(true)
	a := wait(t, c)
	if a.err != nil || a.code != http.StatusOK || a.body != "echo:held" || a.header.Get("X-Served-By") != "next" {
		t.Fatalf("held request: %+v", a)
	}
	if n := len(a.header.Values("X-Request-ID")); n != 1 {
		t.Fatalf("%d X-Request-ID headers", n)
	}
	if n := len(a.header.Values("X-Malibu-Privacy-Class")); n != 1 {
		t.Fatalf("%d mirrored headers", n)
	}
	s := got[0]
	wantIP := "127.0.0.1"
	if rig.old.requestFromTrustedProxy(&http.Request{RemoteAddr: "127.0.0.1:1"}) {
		wantIP = "203.0.113.7"
	}
	if s.ip != wantIP || s.raw != "/v1/a%2Fb//c" || s.query != "x=1;y=%20" || s.host != "api.example.com" || s.proto != "https" || s.uri != "/v1/a%2Fb//c?x=1;y=%20" {
		t.Fatalf("the peer saw %+v", s)
	}
	if s.header.Get(PeerClientIPHeader) != "" || s.header.Get("X-Hop") != "" || s.header.Get("X-Forwarded-For") != wantIP || s.header.Get("Authorization") != "Bearer k" {
		t.Fatalf("the peer saw headers %v", s.header)
	}

	// A late arrival is not buffered.
	if a = wait(t, rig.send(rig.post("/v1/chat/completions", "late"))); a.code != http.StatusOK || a.body != "echo:late" {
		t.Fatalf("late request: %+v", a)
	}
	if a = wait(t, rig.send(rig.post("/admin/settlement/reconcile", ""))); a.code != http.StatusServiceUnavailable {
		t.Fatalf("admin route: %+v", a)
	}
	if rig.servedByOld.Load() != 0 || rig.servedByNext.Load() != 2 {
		t.Fatalf("served old=%d next=%d", rig.servedByOld.Load(), rig.servedByNext.Load())
	}

	// One hop: a fenced peer refuses, and neither holds nor forwards again.
	rig.next.SetReplicationFenced(true)
	start := time.Now()
	if a = wait(t, rig.send(rig.post("/v1/chat/completions", "x"))); a.code != http.StatusServiceUnavailable || time.Since(start) > 2*time.Second {
		t.Fatalf("fenced peer: %+v", a)
	}
	rig.next.SetReplicationFenced(false)
	rig.peerOpen.Store(false)
	if a = wait(t, rig.send(rig.post("/v1/chat/completions", "x"))); a.code != http.StatusServiceUnavailable {
		t.Fatalf("closed peer: %+v", a)
	}
}

func TestSwitchForwardStreamsAndCancels(t *testing.T) {
	next, ended := make(chan struct{}), make(chan struct{})
	rig := newSwitchRig(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: 1\n")
		_ = http.NewResponseController(w).Flush()
		<-next
		_, _ = io.WriteString(w, "data: 2\n")
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
		close(ended)
	})
	rig.peerServes.Store(true)
	rig.fence(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resp, err := http.DefaultClient.Do(rig.post("/v1/chat/completions", "{}").WithContext(ctx))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)
	if l, err := br.ReadString('\n'); err != nil || l != "data: 1\n" { // before the rest exists
		t.Fatalf("first event %q, %v", l, err)
	}
	close(next)
	if l, err := br.ReadString('\n'); err != nil || l != "data: 2\n" {
		t.Fatalf("second event %q, %v", l, err)
	}

	// demote-reset waits for the running answer, and starts no new forward.
	done := make(chan int, 1)
	go func() {
		code, _ := rig.admin(t, "/admin/replication/demote-reset", `{"confirm":"reset-fenced-primary","expected_generations":{"gateway":"abcd1234/5"}}`)
		done <- code
	}()
	eventually(t, "demoting", rig.old.ReplicationDemotingOrDemoted)
	if _, err := http.Get(rig.public + FrontDoorPath); err != nil {
		t.Fatal(err)
	}
	eventually(t, "closing", func() bool {
		rig.old.switchHold.mu.Lock()
		defer rig.old.switchHold.mu.Unlock()
		return rig.old.switchHold.closing
	})
	if a := wait(t, rig.send(rig.post("/v1/chat/completions", "x"))); a.code != http.StatusServiceUnavailable {
		t.Fatalf("a new forward during demote-reset: %+v", a)
	}
	time.Sleep(100 * time.Millisecond)
	if rig.demoted.Load() {
		t.Fatal("the databases were closed under a running forward")
	}
	req := httptest.NewRequest(http.MethodGet, "/admin/replication/status", nil)
	req.Header.Set("Authorization", "Bearer op_secret")
	rr := httptest.NewRecorder()
	rig.old.handleAdminReplicationStatus(rr, req)
	if !strings.Contains(rr.Body.String(), `"demote_running":true`) {
		t.Fatalf("status: %s", rr.Body)
	}
	cancel()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the peer did not see the client leave")
	}
	if code := <-done; code != http.StatusOK || !rig.demoted.Load() {
		t.Fatalf("demote-reset = %d", code)
	}
}

// A request whose connection breaks after it was sent is never sent again.
func TestSwitchForwardNeverSendsTwice(t *testing.T) {
	rig := newSwitchRig(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		panic(http.ErrAbortHandler)
	})
	rig.peerServes.Store(true)
	rig.fence(t)
	eventually(t, "forwarding", func() bool { return rig.old.switchHoldStatus()["forwarding"] == true })
	get, _ := http.NewRequest(http.MethodGet, rig.public+"/v1/models", nil)
	post := rig.post("/v1/chat/completions", "x")
	post.Header.Set("Idempotency-Key", "k")
	msg := rig.post("/v1/messages", "x")
	for i, req := range []*http.Request{get, post, msg} {
		a := wait(t, rig.send(req))
		if a.code != http.StatusBadGateway || !strings.Contains(a.body, "replication_forward_failed") || !strings.Contains(a.body, `"retryable":false`) {
			t.Fatalf("%s: %+v", req.Method, a)
		}
		if a.header.Get("X-Should-Retry") != "false" {
			t.Fatalf("%s: SDKs would send it again: %v", req.Method, a.header)
		}
		if anthropic := strings.HasPrefix(a.body, `{"type":"error"`) || strings.Contains(a.body, `"type":"error"`); anthropic != (req == msg) {
			t.Fatalf("%s: error shape %s", req.URL.Path, a.body)
		}
		if n := rig.servedByNext.Load(); n != int64(i+1) {
			t.Fatalf("%s: the peer got %d requests", req.Method, n)
		}
	}
}

type failingDials struct {
	fail atomic.Int64
	next http.RoundTripper
}

func (f *failingDials) RoundTrip(r *http.Request) (*http.Response, error) {
	if f.fail.Add(-1) >= 0 {
		if r.Body != nil {
			_ = r.Body.Close() // as net/http does
		}
		return nil, errors.New("connection refused")
	}
	return f.next.RoundTrip(r)
}

func TestSwitchForwardRepeatsFailedDials(t *testing.T) {
	rig := newSwitchRig(t, echo)
	peer := rig.old.replicationFence.hooks.Peer
	dials := &failingDials{next: peer.Transport}
	dials.fail.Store(2)
	peer.Transport = dials
	rig.fence(t)
	c := rig.send(rig.post("/v1/chat/completions", "body"))
	eventually(t, "held", func() bool { return rig.held() == 1 })
	rig.peerServes.Store(true)
	if a := wait(t, c); a.code != http.StatusOK || a.body != "echo:body" {
		t.Fatalf("answer: %+v", a)
	}
	dials.fail.Store(1 << 30)
	if a := wait(t, rig.send(rig.post("/v1/chat/completions", "body"))); a.code != http.StatusServiceUnavailable || a.header.Get("Retry-After") != "2" {
		t.Fatalf("peer gone: %+v", a)
	}
}

func TestPeerForwardHandlerRefuses(t *testing.T) {
	rig := newSwitchRig(t, echo)
	do := func(path, ip, upgrade string) int {
		req, _ := http.NewRequest(http.MethodGet, "https://"+rig.peerAddr+replica.ForwardPrefix+path, nil)
		if ip != "" {
			req.Header.Set(PeerClientIPHeader, ip)
		}
		if upgrade != "" {
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", upgrade)
		}
		resp, err := rig.forwardClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for _, path := range []string{"/admin/replication/status", "/internal/front-door", "/healthz", "/readyz", "/metrics", "/v1/status"} {
		if code := do(path, "203.0.113.9", ""); code != http.StatusNotFound {
			t.Errorf("%s = %d", path, code)
		}
	}
	if code := do("/v1/models", "", ""); code != http.StatusNotFound {
		t.Errorf("no client address = %d", code)
	}
	if code := do("/v1/realtime", "203.0.113.9", "websocket"); code != http.StatusNotFound {
		t.Errorf("upgrade = %d", code)
	}
	if rig.servedByNext.Load() != 0 {
		t.Error("a refused request was served")
	}
	if code := do("/v1/models", "203.0.113.9", ""); code != http.StatusOK {
		t.Errorf("a buyer route = %d", code)
	}
	// Not without the peer key.
	plain := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}} //nolint:gosec // test
	if resp, err := plain.Get("https://" + rig.peerAddr + replica.ForwardPrefix + "/v1/models"); err == nil {
		resp.Body.Close()
		t.Error("the peer listener answered a client without the key")
	}
}

// The fence may come back at the end of an unfence. The requests held until
// then stay held, and go to the peer that took over.
func TestSwitchHoldOutlivesARefence(t *testing.T) {
	rig := newSwitchRig(t, echo)
	rig.fence(t)
	c := rig.send(rig.post("/v1/chat/completions", "held"))
	eventually(t, "held", func() bool { return rig.held() == 1 })
	calls := 0
	rig.checkUnfence = func() error {
		if calls++; calls == 1 {
			return nil
		}
		if rig.old.ReplicationFenced() {
			t.Error("the second check runs with the fence still up")
		}
		// Whatever wakes the held request now must not let it go.
		rig.old.switchHold.mu.Lock()
		rig.old.switchHold.wakeLocked()
		rig.old.switchHold.mu.Unlock()
		time.Sleep(100 * time.Millisecond)
		if rig.held() != 1 {
			t.Error("the request was let go before the second check passed")
		}
		rig.peerServes.Store(true)
		return errors.New("the peer took over")
	}
	if code, body := rig.admin(t, "/admin/replication/unfence", ""); code != http.StatusConflict {
		t.Fatalf("unfence = %d (%s)", code, body)
	}
	if a := wait(t, c); a.code != http.StatusOK || a.header.Get("X-Served-By") != "next" || rig.servedByOld.Load() != 0 {
		t.Fatalf("answer: %+v", a)
	}
}

// slowBody sends its first part at once and the rest when told.
func slowBody(first, rest string) (io.Reader, func()) {
	pr, pw := io.Pipe()
	next := make(chan struct{})
	go func() {
		_, _ = io.WriteString(pw, first)
		<-next
		_, _ = io.WriteString(pw, rest)
		_ = pw.Close()
	}()
	return pr, sync.OnceFunc(func() { close(next) })
}

func (rig *switchRig) heldBytes() int64 {
	rig.old.switchHold.mu.Lock()
	defer rig.old.switchHold.mu.Unlock()
	return rig.old.switchHold.bytes
}

// A request goes on although its body is still being sent, and one that can
// only be refused does not wait for its body.
func TestSwitchHoldDuringAnUpload(t *testing.T) {
	first, rest := strings.Repeat("a", 40<<10), strings.Repeat("b", 100<<10)
	for _, forward := range []bool{false, true} {
		rig := newSwitchRig(t, echo)
		rig.fence(t)
		body, more := slowBody(first, rest)
		req, _ := http.NewRequest(http.MethodPost, rig.public+"/v1/chat/completions", body)
		c := rig.send(req)
		eventually(t, "a part is held", func() bool { return rig.heldBytes() == 2*switchHoldChunk }) // whole chunks count
		if forward {
			rig.peerServes.Store(true)
			eventually(t, "forwarding", func() bool { return rig.old.switchHoldStatus()["forwarding"] == true })
		} else if code, b := rig.admin(t, "/admin/replication/unfence", ""); code != http.StatusOK {
			t.Fatalf("unfence = %d (%s)", code, b)
		}
		more()
		if a := wait(t, c); a.code != http.StatusOK || a.body != "echo:"+first+rest || (a.header.Get("X-Served-By") == "next") != forward {
			t.Fatalf("forward=%t: %d, %d bytes, %v", forward, a.code, len(a.body), a.err)
		}
		if rig.heldBytes() != 0 {
			t.Fatalf("%d bytes still count", rig.heldBytes())
		}
	}

	rig := newSwitchRig(t, echo)
	rig.fence(t)
	body, more := slowBody(first, rest)
	defer more()
	req, _ := http.NewRequest(http.MethodPost, rig.public+"/v1/chat/completions", body)
	c := rig.send(req)
	eventually(t, "a part is held", func() bool { return rig.heldBytes() > 0 })
	start := time.Now()
	rig.old.EndSwitchHold()
	if a := wait(t, c); a.err == nil && a.code != http.StatusServiceUnavailable || time.Since(start) > 3*time.Second {
		t.Fatalf("%+v after %v", a, time.Since(start))
	}
	eventually(t, "the place is free", func() bool { return rig.held() == 0 && rig.heldBytes() == 0 })
}

// rawPost sends headers and a part of the body and returns the status line
// that comes back.
func rawPost(t *testing.T, public, headers, part string, hangUp bool) string {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(public, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, "POST /v1/chat/completions HTTP/1.1\r\nHost: x\r\n"+headers+"\r\n"+part)
	if hangUp {
		_ = conn.(*net.TCPConn).CloseWrite()
	}
	_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	b, _ := io.ReadAll(conn)
	return string(b)
}

func TestSwitchHoldBoundsTheUploadTime(t *testing.T) {
	t.Parallel()
	rig := newSwitchRig(t, echo)
	rig.fence(t)
	start := time.Now()
	got := rawPost(t, rig.public, "Content-Length: 100\r\n", "part", false)
	if d := time.Since(start); !strings.Contains(got, " 503 ") || d < switchHoldBodyTime-time.Second || d > switchHoldBodyTime+3*time.Second {
		t.Fatalf("after %v: %q", d, got)
	}
}

// The client's broken body is the client's error, not an unknown outcome.
func TestSwitchForwardWithABrokenBody(t *testing.T) {
	rig := newSwitchRig(t, echo)
	rig.peerServes.Store(true)
	rig.fence(t)
	eventually(t, "forwarding", func() bool { return rig.old.switchHoldStatus()["forwarding"] == true })
	got := rawPost(t, rig.public, "Transfer-Encoding: chunked\r\n", "4\r\npart\r\nzz\r\n", false)
	if !strings.Contains(got, " 400 ") || !strings.Contains(got, "invalid_request_body") {
		t.Fatalf("answer: %q", got)
	}
}

// An upload that times out, or whose client half-closes, ends the request's
// context. It must still get an answer, never an empty 200.
func TestSwitchForwardAnswersAFailedUpload(t *testing.T) {
	rig := newSwitchRig(t, echo)
	rig.uploadTime = 150 * time.Millisecond
	rig.peerServes.Store(true)
	rig.fence(t)
	eventually(t, "forwarding", func() bool { return rig.old.switchHoldStatus()["forwarding"] == true })
	var wg sync.WaitGroup
	for _, tc := range []struct {
		headers, part string
		hangUp        bool
		want          string
	}{
		{"Content-Length: 100\r\n", "part", false, " 408 "},
		{"Transfer-Encoding: chunked\r\n", "4\r\npart\r\n", false, " 408 "},
		{"Content-Length: 100\r\n", "part", true, "HTTP/1.1 40"}, // 400, or 408 when the deadline came first
	} {
		for range 25 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if got := rawPost(t, rig.public, tc.headers, tc.part, tc.hangUp); !strings.Contains(got, tc.want) {
					t.Errorf("%q, hung up %t: %q", tc.headers, tc.hangUp, got)
				}
			}()
		}
	}
	wg.Wait()
}

// The peer sees only a cut connection when an upload fails, and its answer can
// arrive before the transport reports the failed read. The client still gets
// the reason; every other answer of the peer passes.
func TestSwitchForwardWhenThePeerAnswersAFailedUpload(t *testing.T) {
	const peer = "from the peer"
	for _, tc := range []struct {
		name, headers, part string
		hangUp              bool
		peer                int
		status, body        string
	}{
		{"timeout", "Content-Length: 100\r\n", "part", false, 400, " 408 ", "request_body_timeout"},
		{"chunked timeout", "Transfer-Encoding: chunked\r\n", "4\r\npart\r\n", false, 400, " 408 ", "request_body_timeout"},
		{"half-closed", "Content-Length: 100\r\n", "part", true, 400, " 400 ", "invalid_request_body"},
		{"whole body", "Connection: close\r\nContent-Length: 4\r\n", "part", false, 400, " 400 ", peer},
		{"the peer acted", "Content-Length: 100\r\n", "part", false, 200, " 200 ", peer},
		{"the peer refused", "Content-Length: 100\r\n", "part", false, 401, " 401 ", peer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newSwitchRig(t, echo)
			if !tc.hangUp { // its end must come first
				rig.uploadTime = 150 * time.Millisecond
			}
			rig.old.replicationFence.hooks.Peer.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				_, _ = io.Copy(io.Discard, r.Body)
				return &http.Response{
					StatusCode: tc.peer, ProtoMajor: 1, ProtoMinor: 1, Request: r,
					Header: http.Header{}, Body: io.NopCloser(strings.NewReader(peer)), ContentLength: -1,
				}, nil
			})
			rig.peerServes.Store(true)
			rig.fence(t)
			eventually(t, "forwarding", func() bool { return rig.old.switchHoldStatus()["forwarding"] == true })
			got := rawPost(t, rig.public, tc.headers, tc.part, tc.hangUp)
			if !strings.Contains(got, tc.status) || !strings.Contains(got, tc.body) || strings.Contains(got, peer) != (tc.body == peer) {
				t.Errorf("%q", got)
			}
		})
	}
}

// A held request whose client closed only its own side was not processed.
func TestSwitchHoldAnswersAHalfClosedClient(t *testing.T) {
	rig := newSwitchRig(t, echo)
	rig.fence(t)
	got := rawPost(t, rig.public, "Content-Length: 4\r\n", "body", true)
	if !strings.Contains(got, " 503 ") || !strings.Contains(got, "replication_fenced") {
		t.Fatalf("answer: %q", got)
	}
}

func TestSwitchForwardClientBound(t *testing.T) {
	rig := newSwitchRig(t, echo)
	rig.peerServes.Store(true)
	rig.fence(t)
	eventually(t, "forwarding", func() bool { return rig.old.switchHoldStatus()["forwarding"] == true })
	h := &rig.old.switchHold
	h.mu.Lock()
	h.clients = map[string]*switchClient{"127.0.0.1": {forwards: switchClientMaxForwards}}
	h.mu.Unlock()
	if a := wait(t, rig.send(rig.post("/v1/chat/completions", "x"))); a.code != http.StatusServiceUnavailable {
		t.Fatalf("answer: %+v", a)
	}
	h.mu.Lock()
	h.clients = nil
	h.mu.Unlock()
	if a := wait(t, rig.send(rig.post("/v1/chat/completions", "x"))); a.code != http.StatusOK {
		t.Fatalf("answer: %+v", a)
	}
	eventually(t, "no entry is left", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return len(h.clients) == 0 })
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "[2001:db8:1:2:3::4]:5"
	if got := rig.old.switchClientKey(r); got != "2001:db8:1:2::/64" {
		t.Fatalf("IPv6 key = %q", got)
	}
}

func TestHeldRelayBlind(t *testing.T) {
	const sentinel = "relay-blind-request-"
	for _, tc := range []struct {
		chunks []string
		want   bool
	}{
		{nil, false},
		{[]string{"{}"}, false},
		{[]string{"x" + sentinel + "v1"}, true},
		{[]string{strings.Repeat("x", 50) + sentinel[:7], sentinel[7:] + "v1"}, true},
		{[]string{sentinel[:3], sentinel[3:5], sentinel[5:]}, true},
		{[]string{sentinel[:7], "-", sentinel[7:]}, false},
	} {
		b := &heldBody{}
		for _, c := range tc.chunks {
			b.chunks = append(b.chunks, []byte(c))
		}
		if got := heldRelayBlind(&http.Request{Body: b}); got != tc.want {
			t.Errorf("%q = %t", tc.chunks, got)
		}
	}
}

// A relay-blind request must reach its gateway before its reservation ends.
func TestSwitchHoldRelayBlindIsShort(t *testing.T) {
	t.Parallel()
	rig := newSwitchRig(t, echo)
	rig.fence(t)
	start := time.Now()
	c := rig.send(rig.post("/v1/chat/completions", `{"version":"relay-blind-request-v1"}`))
	plain := rig.send(rig.post("/v1/chat/completions", `{}`))
	select {
	case a := <-c:
		if d := time.Since(start); a.code != http.StatusServiceUnavailable || d < switchHoldRelayBlind-time.Second {
			t.Fatalf("after %v: %+v", d, a)
		}
	case <-plain:
		t.Fatal("the plain request ended first")
	case <-time.After(switchHoldRelayBlind + 3*time.Second):
		t.Fatal("still held")
	}
}

// A primary that shuts down waits for forwarded requests, which its public
// listener does not know.
func TestDrainBuyerRequestsWaitsForForwarded(t *testing.T) {
	started, next := make(chan struct{}), make(chan struct{})
	rig := newSwitchRig(t, func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-next
		echo(w, r)
	})
	rig.peerServes.Store(true)
	rig.fence(t)
	c := rig.send(rig.post("/v1/chat/completions", "x"))
	<-started
	rig.next.MarkNotReady()
	short, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	rig.next.DrainBuyerRequests(short) // bounded
	if short.Err() == nil {
		t.Fatal("returned under a running request")
	}
	done := make(chan struct{})
	go func() { rig.next.DrainBuyerRequests(context.Background()); close(done) }()
	close(next)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the drain does not end")
	}
	if a := wait(t, c); a.code != http.StatusOK {
		t.Fatalf("answer: %+v", a)
	}
}

// One missed answer of the peer does not turn holding off, and a fence that refuses instead of holding says so.
func TestSwitchHoldAsksThePeerAgain(t *testing.T) {
	rig := newSwitchRig(t, echo)
	for _, tc := range []struct {
		answers []bool
		held    bool
	}{{[]bool{false, true}, true}, {[]bool{false, false}, false}} {
		var asked atomic.Int64
		rig.ready = func(context.Context) bool {
			n := int(asked.Add(1))
			return n <= len(tc.answers) && tc.answers[n-1]
		}
		code, body := rig.admin(t, "/admin/replication/fence", `{"drain_timeout_seconds":5}`)
		if code != http.StatusOK || rig.old.switchHold.isOpen() != tc.held || strings.Contains(body, "refused during this fence") == tc.held {
			t.Fatalf("%v: fence = %d (%s), holds = %v", tc.answers, code, body, rig.old.switchHold.isOpen())
		}
		if code, body := rig.admin(t, "/admin/replication/unfence", ""); code != http.StatusOK {
			t.Fatalf("unfence = %d (%s)", code, body)
		}
	}
}

// A caller that leaves while the peer is asked leaves no fence behind.
func TestFenceCallerLeavesDuringThePeerCheck(t *testing.T) {
	rig := newSwitchRig(t, echo)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	left := make(chan struct{})
	rig.ready = func(ctx context.Context) bool {
		cancel()
		<-ctx.Done()
		close(left)
		return false
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, rig.public+"/admin/replication/fence", strings.NewReader(`{"drain_timeout_seconds":5}`))
	req.Header.Set("Authorization", "Bearer op_secret")
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
		t.Fatal("the caller did not leave")
	}
	<-left
	for end := time.Now().Add(300 * time.Millisecond); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if rig.old.ReplicationFenced() {
			t.Fatal("fenced behind the caller's back")
		}
	}
	if a := wait(t, rig.send(rig.post("/v1/chat/completions", "x"))); a.code != http.StatusOK {
		t.Fatalf("after the caller left: %+v", a)
	}
}
