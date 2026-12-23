package router

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const (
	routedTestModel  = "deepseek/deepseek-v4.1-flash-uncensored"
	routedTestJSON   = `{"id":"u","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`
	routedTestStream = "data: {\"id\":\"u\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n" +
		"data: {\"id\":\"u\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n" +
		"data: {\"id\":\"u\",\"object\":\"chat.completion.chunk\",\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":3,\"total_tokens\":10}}\n\ndata: [DONE]\n\n"
)

// scriptedUpstream answers its nth request with the nth status (the last one
// repeats) and records what it received.
type scriptedUpstream struct {
	*httptest.Server
	mu       sync.Mutex
	statuses []int
	bodies   [][]byte
	encoding []string
}

func newScriptedUpstream(t *testing.T, statuses ...int) *scriptedUpstream {
	t.Helper()
	u := &scriptedUpstream{statuses: statuses}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		st := u.statuses[min(len(u.bodies), len(u.statuses)-1)]
		u.bodies = append(u.bodies, body)
		u.encoding = append(u.encoding, r.Header.Get("Content-Encoding"))
		u.mu.Unlock()
		if st != http.StatusOK {
			w.WriteHeader(st)
			_, _ = io.WriteString(w, `{"error":{"message":"private upstream text","code":"request_timeout"}}`)
			return
		}
		if r.Header.Get("Accept") == "text/event-stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, routedTestStream)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, routedTestJSON)
	}))
	t.Cleanup(u.Close)
	return u
}

func (u *scriptedUpstream) hits() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.bodies)
}

type routedUploadHarness struct {
	srv    *Server
	post   func(body string) *httptest.ResponseRecorder
	closes func() []routedBillingCloseRequest
	admits func() int
}

func newRoutedUploadHarness(t *testing.T, mutate func(*config.RouterBackendConfig), targets ...string) routedUploadHarness {
	t.Helper()
	coord, mu, closed, admits := newAdaptiveTestCoordServer(t)
	var srv *Server
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coord.URL, targets[0])(c)
		m := &c.RouterBackend.Models[0]
		if len(targets) > 1 {
			for _, u := range targets {
				m.Upstreams = append(m.Upstreams, config.RouterBackendUpstreamConfig{BaseURL: u, APIKey: "k", UpstreamID: m.UpstreamID})
			}
		}
		if mutate != nil {
			mutate(&c.RouterBackend)
		}
	}, func(s *Server) { srv = s })
	key := createAccountAndKey(t, store, cfg, "acct_routed_upload")
	return routedUploadHarness{
		srv: srv,
		post: func(body string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			return rec
		},
		closes: func() []routedBillingCloseRequest {
			mu.Lock()
			defer mu.Unlock()
			return append([]routedBillingCloseRequest(nil), *closed...)
		},
		admits: func() int {
			mu.Lock()
			defer mu.Unlock()
			return *admits
		},
	}
}

func routedTestBody(stream bool, content string) string {
	s := "false"
	if stream {
		s = "true"
	}
	return `{"model":"` + routedTestModel + `","max_tokens":16,"stream":` + s + `,"messages":[{"role":"user","content":"` + content + `"}]}`
}

// requireOneClose checks that the request took one hold and settled it once.
func (h routedUploadHarness) requireOneClose(t *testing.T, prompt, completion int64) {
	t.Helper()
	closes := h.closes()
	if h.admits() != 1 || len(closes) != 1 {
		t.Fatalf("admits=%d closes=%+v, want one hold closed once", h.admits(), closes)
	}
	if c := closes[0]; c.PromptTokens != prompt || c.CompletionTokens != completion || c.UseBound {
		t.Fatalf("close=%+v, want %d prompt and %d completion tokens", c, prompt, completion)
	}
}

func TestRouted408RetriesTheOnlyTargetOnceUnderOneHold(t *testing.T) {
	for _, stream := range []bool{false, true} {
		up := newScriptedUpstream(t, http.StatusRequestTimeout, http.StatusOK)
		h := newRoutedUploadHarness(t, nil, up.URL)
		rec := h.post(routedTestBody(stream, "hi"))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "hello") {
			t.Fatalf("stream=%v status=%d body=%s", stream, rec.Code, rec.Body)
		}
		if up.hits() != 2 || !bytes.Equal(up.bodies[0], up.bodies[1]) {
			t.Fatalf("stream=%v hits=%d, want the same body sent twice", stream, up.hits())
		}
		h.requireOneClose(t, 7, 3)
	}
}

func TestRouted408OnEveryAttemptIsRetryable502AndUncharged(t *testing.T) {
	up := newScriptedUpstream(t, http.StatusRequestTimeout)
	h := newRoutedUploadHarness(t, func(rb *config.RouterBackendConfig) { rb.BreakerFailureThreshold = 1 }, up.URL)
	rec := h.post(routedTestBody(true, "hi"))
	body := rec.Body.String()
	if rec.Code != http.StatusBadGateway || !strings.Contains(body, `"routed_backend_unavailable"`) || !strings.Contains(body, `"retryable":true`) {
		t.Fatalf("status=%d body=%s", rec.Code, body)
	}
	if strings.Contains(body, "private upstream text") || strings.Contains(body, "408") {
		t.Fatalf("upstream detail reached the buyer: %s", body)
	}
	if up.hits() != 2 {
		t.Fatalf("hits=%d, want 2", up.hits())
	}
	h.requireOneClose(t, 0, 0)
	if h.srv.routerBackend.breakerOpen(up.URL, h.srv.now().UTC()) {
		t.Fatal("upload timeouts opened the breaker for all traffic")
	}
}

func TestRouted408FailsOverToTheNextTarget(t *testing.T) {
	first := newScriptedUpstream(t, http.StatusRequestTimeout)
	second := newScriptedUpstream(t, http.StatusOK)
	h := newRoutedUploadHarness(t, nil, first.URL, second.URL)
	rec := h.post(routedTestBody(true, "hi"))
	if rec.Code != http.StatusOK || first.hits() != 1 || second.hits() != 1 {
		t.Fatalf("status=%d hits=%d/%d body=%s", rec.Code, first.hits(), second.hits(), rec.Body)
	}
	h.requireOneClose(t, 7, 3)
}

func TestRouted408OnAllTargetsStopsAfterOneExtraAttempt(t *testing.T) {
	first := newScriptedUpstream(t, http.StatusRequestTimeout)
	second := newScriptedUpstream(t, http.StatusRequestTimeout)
	h := newRoutedUploadHarness(t, nil, first.URL, second.URL)
	rec := h.post(routedTestBody(false, "hi"))
	if rec.Code != http.StatusBadGateway || first.hits() != 1 || second.hits() != 2 {
		t.Fatalf("status=%d hits=%d/%d", rec.Code, first.hits(), second.hits())
	}
	h.requireOneClose(t, 0, 0)
}

// A backend that answers 408 during the upload and closes at once usually
// shows up as a failed write. That counts as the same upload timeout.
func TestRoutedUploadCutOffMidBodyIsRetriedWithoutBreakerStrike(t *testing.T) {
	for _, hedged := range []bool{false, true} {
		var conns atomic.Int32
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				conns.Add(1)
				_, _ = io.ReadFull(c, make([]byte, 32<<10))
				_, _ = io.WriteString(c, "HTTP/1.1 408 Request Timeout\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
				_ = c.(*net.TCPConn).SetLinger(0)
				_ = c.Close()
			}
		}()
		cutting := "http://" + ln.Addr().String()
		targets := []string{cutting}
		want := int32(2)
		if hedged {
			other := newScriptedUpstream(t, http.StatusOK)
			targets = append(targets, other.URL)
			want = 1
		}
		h := newRoutedUploadHarness(t, func(rb *config.RouterBackendConfig) {
			rb.BreakerFailureThreshold = 1
			if hedged {
				rb.HedgedRacingDelayMs = 5000
			}
		}, targets...)
		rec := h.post(routedTestBody(true, strings.Repeat("large prompt text ", 200<<10)))
		wantStatus := http.StatusBadGateway
		if hedged {
			wantStatus = http.StatusOK
		}
		if rec.Code != wantStatus || conns.Load() != want {
			t.Fatalf("hedged=%v status=%d attempts=%d, want %d and %d", hedged, rec.Code, conns.Load(), wantStatus, want)
		}
		if h.srv.routerBackend.breakerOpen(cutting, h.srv.now().UTC()) {
			t.Fatalf("hedged=%v: a cut-off upload opened the breaker", hedged)
		}
		if h.admits() != 1 || len(h.closes()) != 1 {
			t.Fatalf("hedged=%v admits=%d closes=%d", hedged, h.admits(), len(h.closes()))
		}
	}
}

type timeoutWriteConn struct {
	net.Conn
	left int
}

func (c *timeoutWriteConn) Write(p []byte) (int, error) {
	if c.left -= len(p); c.left < 0 {
		return 0, &net.OpError{Op: "write", Net: "tcp", Err: syscall.ETIMEDOUT}
	}
	return c.Conn.Write(p)
}

// A connection the network gives up on during the upload reports a timeout,
// but it is a cut-off upload and not a slow backend.
func TestRoutedUploadNetworkTimeoutIsRetriedWithoutBreakerStrike(t *testing.T) {
	up := newScriptedUpstream(t, http.StatusOK)
	h := newRoutedUploadHarness(t, func(rb *config.RouterBackendConfig) { rb.BreakerFailureThreshold = 1 }, up.URL)
	var dials atomic.Int32
	h.srv.routerBackend.client.Transport.(*http.Transport).DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err == nil && dials.Add(1) == 1 {
			c = &timeoutWriteConn{Conn: c, left: 32 << 10}
		}
		return c, err
	}
	rec := h.post(routedTestBody(true, strings.Repeat("large prompt text ", 20<<10)))
	if rec.Code != http.StatusOK || dials.Load() != 2 {
		t.Fatalf("status=%d dials=%d body=%s", rec.Code, dials.Load(), rec.Body)
	}
	if h.srv.routerBackend.breakerOpen(up.URL, h.srv.now().UTC()) {
		t.Fatal("a network timeout during the upload opened the breaker")
	}
	h.requireOneClose(t, 7, 3)
}

// A backend that cannot be reached at all still trips the breaker.
func TestRoutedDialFailureStillStrikesTheBreaker(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	down := "http://" + ln.Addr().String()
	_ = ln.Close()
	h := newRoutedUploadHarness(t, func(rb *config.RouterBackendConfig) { rb.BreakerFailureThreshold = 1 }, down)
	if rec := h.post(routedTestBody(true, "hi")); rec.Code != http.StatusBadGateway {
		t.Fatalf("status=%d", rec.Code)
	}
	if !h.srv.routerBackend.breakerOpen(down, h.srv.now().UTC()) {
		t.Fatal("dial failure did not strike the breaker")
	}
}

// Streams end for the buyer at [DONE], before the end of the HTTP response.
// The connection must survive that, also over TLS and when the end lags.
func TestRoutedStreamsReuseTheirConnection(t *testing.T) {
	var opened atomic.Int32
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, routedTestStream)
		w.(http.Flusher).Flush()
		time.Sleep(2 * time.Millisecond)
	}))
	up.EnableHTTP2 = true
	up.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			opened.Add(1)
		}
	}
	up.StartTLS()
	defer up.Close()
	h := newRoutedUploadHarness(t, nil, up.URL)
	h.srv.routerBackend.client.Transport.(*http.Transport).TLSClientConfig = up.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	h.srv.routerBackend.client.Transport.(*http.Transport).TLSClientConfig.NextProtos = nil
	const n = 10
	for i := 0; i < n; i++ {
		if rec := h.post(routedTestBody(true, "hi")); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "[DONE]") {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body)
		}
	}
	// A loaded machine may miss the drain time once or twice.
	if got := opened.Load(); got > n/2 {
		t.Fatalf("%d streams opened %d connections", n, got)
	}
}

// A backend that never ends its response cannot hold the request.
func TestRoutedStreamDrainIsBounded(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, routedTestStream)
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer up.Close()
	defer close(release)
	h := newRoutedUploadHarness(t, nil, up.URL)
	start := time.Now()
	if rec := h.post(routedTestBody(true, "hi")); rec.Code != http.StatusOK {
		t.Fatalf("status=%d", rec.Code)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("request held for %s", d)
	}
	h.requireOneClose(t, 7, 3)
}

func TestHedgedRouted408OnBothTargetsGetsOneMoreAttempt(t *testing.T) {
	first := newScriptedUpstream(t, http.StatusRequestTimeout, http.StatusOK)
	second := newScriptedUpstream(t, http.StatusRequestTimeout, http.StatusOK)
	h := newRoutedUploadHarness(t, func(rb *config.RouterBackendConfig) { rb.HedgedRacingDelayMs = 5000 }, first.URL, second.URL)
	rec := h.post(routedTestBody(true, "hi"))
	if rec.Code != http.StatusOK || first.hits()+second.hits() != 3 {
		t.Fatalf("status=%d hits=%d/%d body=%s", rec.Code, first.hits(), second.hits(), rec.Body)
	}
	h.requireOneClose(t, 7, 3)
	prom := h.srv.routedSlotsPrometheus()
	for _, want := range []string{"gateway_routed_upload_timeouts_total 2\n", "gateway_routed_upload_retries_total 1\n", "gateway_routed_request_gzip_total{outcome=\"applied\"} 0\n"} {
		if !strings.Contains(prom, want) {
			t.Fatalf("metrics lack %q:\n%s", want, prom)
		}
	}
}

func TestHedgedRouted408UsesTheOtherTarget(t *testing.T) {
	first := newScriptedUpstream(t, http.StatusRequestTimeout)
	second := newScriptedUpstream(t, http.StatusOK)
	h := newRoutedUploadHarness(t, func(rb *config.RouterBackendConfig) { rb.HedgedRacingDelayMs = 5000 }, first.URL, second.URL)
	rec := h.post(routedTestBody(true, "hi"))
	if rec.Code != http.StatusOK || first.hits() != 1 || second.hits() != 1 {
		t.Fatalf("status=%d hits=%d/%d body=%s", rec.Code, first.hits(), second.hits(), rec.Body)
	}
	h.requireOneClose(t, 7, 3)
}

// A definite rejection is still sent once and keeps its status.
func TestRoutedClientRejectionsAreNotRetried(t *testing.T) {
	for _, st := range []int{http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType, http.StatusUnprocessableEntity} {
		up := newScriptedUpstream(t, st)
		h := newRoutedUploadHarness(t, nil, up.URL)
		rec := h.post(routedTestBody(false, "hi"))
		if rec.Code != st || up.hits() != 1 || !strings.Contains(rec.Body.String(), `"retryable":false`) {
			t.Fatalf("upstream %d: status=%d hits=%d body=%s", st, rec.Code, up.hits(), rec.Body)
		}
		h.requireOneClose(t, 0, 0)
	}
}

// Once content reached the buyer, an upstream timeout ends the stream.
func TestRoutedTimeoutAfterFirstByteIsNotRetried(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"u\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n")
		w.(http.Flusher).Flush()
		_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"timeout\",\"code\":408}}\n\n")
	}))
	defer up.Close()
	h := newRoutedUploadHarness(t, nil, up.URL)
	rec := h.post(routedTestBody(true, "hi"))
	if hits.Load() != 1 || strings.Count(rec.Body.String(), "partial") != 1 {
		t.Fatalf("hits=%d body=%s", hits.Load(), rec.Body)
	}
	if h.admits() != 1 || len(h.closes()) != 1 {
		t.Fatalf("admits=%d closes=%d", h.admits(), len(h.closes()))
	}
}

func gunzip(t *testing.T, b []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRelayRequestGzip(t *testing.T) {
	large := strings.Repeat("large prompt text ", 8<<10)
	noise := make([]byte, 128<<10)
	_, _ = rand.Read(noise)
	on := func(rb *config.RouterBackendConfig) { rb.RelayRequestGzip = true }
	for _, tc := range []struct {
		name    string
		mutate  func(*config.RouterBackendConfig)
		path    string
		content string
		want    string
	}{
		{"off by default", nil, "/_relay/text", large, ""},
		{"large body to a relay", on, "/_relay/text", large, "gzip"},
		{"small body", on, "/_relay/text", "hi", ""},
		{"not a relay", on, "/other", large, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := newScriptedUpstream(t, http.StatusOK)
			h := newRoutedUploadHarness(t, tc.mutate, up.URL+tc.path)
			rec := h.post(routedTestBody(false, tc.content))
			if rec.Code != http.StatusOK || up.hits() != 1 || up.encoding[0] != tc.want {
				t.Fatalf("status=%d hits=%d encoding=%q", rec.Code, up.hits(), up.encoding)
			}
			body := up.bodies[0]
			if tc.want == "gzip" {
				if len(body) > len(tc.content)/4 {
					t.Fatalf("compressed to %d of %d bytes", len(body), len(tc.content))
				}
				body = gunzip(t, body)
			}
			if !bytes.Contains(body, []byte(tc.content)) {
				t.Fatal("prompt did not arrive intact")
			}
			h.requireOneClose(t, 7, 3)
		})
	}

	t.Run("request keeps its identity body", func(t *testing.T) {
		m := newRouterBackendManager(config.RouterBackendConfig{Enabled: true, BaseURL: "http://127.0.0.1:1", TimeoutSeconds: 5, RelayRequestGzip: true}, "secret", 30*time.Second)
		target := routedUpstreamTarget{baseURL: "http://127.0.0.1:1/_relay/text"}
		encoding := func(body []byte) string {
			req, err := newRoutedChatRequest(context.Background(), target, body, false, nil)
			if err != nil {
				t.Fatal(err)
			}
			m.gzipRelayRequest(req, target, body)
			sent, _ := io.ReadAll(req.Body)
			if int64(len(sent)) != req.ContentLength {
				t.Fatalf("content length %d, body %d", req.ContentLength, len(sent))
			}
			enc := req.Header.Get("Content-Encoding")
			if enc == "" && !bytes.Equal(sent, body) {
				t.Fatal("identity body changed")
			}
			return enc
		}
		if got := encoding([]byte(large)); got != "gzip" {
			t.Fatalf("control: encoding %q", got)
		}
		if got := encoding(noise); got != "" {
			t.Fatalf("incompressible body: encoding %q", got)
		}
		if got := encoding(make([]byte, routedGzipMaxBytes+1)); got != "" {
			t.Fatalf("oversized body: encoding %q", got)
		}
		for i := 0; i < cap(m.requestGzipSlots); i++ {
			m.requestGzipSlots <- struct{}{}
		}
		if got := encoding([]byte(large)); got != "" {
			t.Fatalf("slots busy: encoding %q", got)
		}
	})
}

// A relay that refuses the compressed body gets no uncompressed second copy;
// a 408 repeats the same compressed body under the same hold.
func TestRelayRequestGzipRefusalAndRetry(t *testing.T) {
	on := func(rb *config.RouterBackendConfig) { rb.RelayRequestGzip = true }
	body := routedTestBody(false, base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("abc"), 40<<10)))

	refusing := newScriptedUpstream(t, http.StatusUnsupportedMediaType)
	h := newRoutedUploadHarness(t, on, refusing.URL+"/_relay/text")
	if rec := h.post(body); rec.Code != http.StatusUnsupportedMediaType || refusing.hits() != 1 || refusing.encoding[0] != "gzip" {
		t.Fatalf("status=%d hits=%d encoding=%v", rec.Code, refusing.hits(), refusing.encoding)
	}
	h.requireOneClose(t, 0, 0)

	slow := newScriptedUpstream(t, http.StatusRequestTimeout, http.StatusOK)
	h = newRoutedUploadHarness(t, on, slow.URL+"/_relay/text")
	if rec := h.post(body); rec.Code != http.StatusOK || slow.hits() != 2 || slow.encoding[1] != "gzip" || !bytes.Equal(slow.bodies[0], slow.bodies[1]) {
		t.Fatalf("status=%d hits=%d encoding=%v", rec.Code, slow.hits(), slow.encoding)
	}
	h.requireOneClose(t, 7, 3)
}

func TestRelayRequestGzipNeverTouchesSealedBodies(t *testing.T) {
	up := newScriptedUpstream(t, http.StatusOK)
	h := newRoutedUploadHarness(t, func(rb *config.RouterBackendConfig) { rb.RelayRequestGzip = true }, up.URL+"/_relay/text")
	sealed := bytes.Repeat([]byte{0}, 256<<10)
	var wrote atomic.Bool
	in := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	resp, err := h.srv.forwardEHBPToTEE(context.Background(), in, config.RouterBackendModelConfig{ID: "m", EHBPUpstreamURL: up.URL + "/_relay/tee"}, "chat", 16, sealed, &wrote, "")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if up.encoding[0] != "" || !bytes.Equal(up.bodies[0], sealed) {
		t.Fatalf("sealed body changed: encoding=%q len=%d", up.encoding[0], len(up.bodies[0]))
	}
}
