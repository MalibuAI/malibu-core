package main

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
	"weak"

	"github.com/augstar/macprovider-ehbp"
)

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

func TestZeroingUpstreamBodyZeroesOnlyAfterReleaseAndLastClose(t *testing.T) {
	buf := []byte("prompt bytes")
	z := newZeroingUpstreamBody(buf)
	r1, err := z.newReader()
	if err != nil {
		t.Fatal(err)
	}
	r2, err := z.newReader() // a transport rewind (GetBody)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(r1)
	if string(got) != "prompt bytes" {
		t.Fatalf("read %q", got)
	}
	_ = r1.Close()
	if allZero(buf) {
		t.Fatal("zeroed before release")
	}
	z.release()
	if allZero(buf) {
		t.Fatal("zeroed while a reader is still open")
	}
	if _, err := z.newReader(); !errors.Is(err, errUpstreamBodyReleased) {
		t.Fatalf("newReader after release: %v", err)
	}
	// The open reader still sees the whole body.
	got, _ = io.ReadAll(r2)
	if string(got) != "prompt bytes" {
		t.Fatalf("second reader read %q", got)
	}
	_ = r2.Close()
	_ = r2.Close() // idempotent: must not drive the count negative
	if !allZero(buf) {
		t.Fatal("not zeroed after release and last close")
	}
	if z.buf != nil || z.open != 0 {
		t.Fatalf("owner still holds the buffer: buf=%v open=%d", z.buf != nil, z.open)
	}
	if _, err := r2.Read(make([]byte, 1)); !errors.Is(err, errUpstreamBodyReadAfterClosed) {
		t.Fatalf("read after close: %v", err)
	}
	z.release() // idempotent
}

func TestZeroingUpstreamBodyReleaseWithNoReaderZeroesNow(t *testing.T) {
	buf := []byte("never sent")
	z := newZeroingUpstreamBody(buf)
	z.release()
	if !allZero(buf) || z.buf != nil {
		t.Fatal("release with no reader must zero and drop the buffer at once")
	}
}

// blockingSSEUpstream serves one SSE event after reading the whole request,
// then holds the stream open until release is closed.
func blockingSSEUpstream(t *testing.T) (srv *httptest.Server, release func()) {
	t.Helper()
	gate := make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(gate) }) }
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-gate:
		case <-r.Context().Done():
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(func() {
		release()
		srv.Close()
	})
	return srv, release
}

func newPlainTestRouter(t *testing.T, upstreamURL string) *teeRouter {
	t.Helper()
	id, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	tr, err := newTEERouter(id, config{
		UpstreamBaseURL:             upstreamURL,
		AllowUnauthenticatedInbound: true,
	}, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("newTEERouter: %v", err)
	}
	return tr
}

func largeStreamRequest() string {
	return `{"model":"m","stream":true,"messages":[{"role":"user","content":"` + strings.Repeat("a", 1<<20) + `"}]}`
}

// openStream posts a streamed request and returns once the first SSE event
// has been relayed, so the stream is open and the upstream is blocked.
func openStream(t *testing.T, url, body string) *http.Response {
	t.Helper()
	resp, err := http.Post(url+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		t.Fatalf("status %d body %s", resp.StatusCode, b)
	}
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "data: ") {
		resp.Body.Close()
		t.Fatalf("first event: %q %v", line, err)
	}
	return resp
}

// captureTransport records, on the handler goroutine as the request is sent,
// whether the plaintext was already zeroed, and keeps the upstream body owner.
type captureTransport struct {
	base       http.RoundTripper
	plain      *[]byte
	plainZero  bool
	owner      *zeroingUpstreamBody
	sawRequest bool
}

func (c *captureTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.sawRequest = true
	c.plainZero = allZero(*c.plain)
	if zr, ok := req.Body.(*zeroingUpstreamReader); ok {
		c.owner = zr.z
	}
	return c.base.RoundTrip(req)
}

// The prompt is zeroed and dropped while the streamed answer is still being
// relayed: plainBody before the upstream call, preparedBody once the
// transport has finished with it. Before this change both stayed intact
// until the stream ended.
func TestTEERouterZeroesRequestBuffersWhileStreamOpen(t *testing.T) {
	upstream, release := blockingSSEUpstream(t)
	tr := newPlainTestRouter(t, upstream.URL)
	var plain, prepared []byte
	testHookRequestBuffers = func(p, q []byte) { plain, prepared = p, q }
	t.Cleanup(func() { testHookRequestBuffers = nil })
	ct := &captureTransport{base: tr.client.Transport, plain: &plain}
	tr.client.Transport = ct
	srv := httptest.NewServer(tr.handler())
	defer srv.Close()

	resp := openStream(t, srv.URL, largeStreamRequest())
	defer resp.Body.Close()

	if !ct.sawRequest || len(plain) < 1<<20 || len(prepared) < 1<<20 {
		t.Fatalf("hook/transport not reached: sent=%v plain=%d prepared=%d", ct.sawRequest, len(plain), len(prepared))
	}
	if !ct.plainZero {
		t.Fatal("plainBody was not zeroed before the upstream call")
	}
	if ct.owner == nil {
		// Nothing can be zeroing the body then; it is only written when the
		// handler returns, so reading it here is race-free.
		if !allZero(prepared) {
			t.Fatal("preparedBody still intact while the stream is open (not owned by a zeroingUpstreamBody)")
		}
		t.Fatal("upstream request body is not owned by a zeroingUpstreamBody")
	}
	// The zeroing runs under the owner's lock (in release or in the
	// transport's Close), so reading under it is race-free.
	deadline := time.Now().Add(5 * time.Second)
	for {
		ct.owner.mu.Lock()
		done := ct.owner.buf == nil && allZero(prepared)
		ct.owner.mu.Unlock()
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("preparedBody still intact while the stream is open")
		}
		time.Sleep(5 * time.Millisecond)
	}
	release()
	rest, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(rest), "[DONE]") {
		t.Fatalf("stream did not finish: %q", rest)
	}
}

// No reference to either buffer survives while the stream is open, so the
// garbage collector can reclaim them. Before this change, defer
// clear(plainBody) and defer clear(preparedBody) evaluated their argument at
// defer time and pinned both arrays until the handler returned.
func TestTEERouterDropsRequestBuffersWhileStreamOpen(t *testing.T) {
	upstream, release := blockingSSEUpstream(t)
	tr := newPlainTestRouter(t, upstream.URL)
	var wPlain, wPrepared weak.Pointer[byte]
	var hooked bool
	testHookRequestBuffers = func(p, q []byte) {
		hooked = len(p) > 0 && len(q) > 0
		if hooked {
			wPlain, wPrepared = weak.Make(&p[0]), weak.Make(&q[0])
		}
	}
	t.Cleanup(func() { testHookRequestBuffers = nil })
	srv := httptest.NewServer(tr.handler())
	defer srv.Close()

	resp := openStream(t, srv.URL, largeStreamRequest())
	defer resp.Body.Close()
	if !hooked {
		t.Fatal("hook not reached")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		runtime.GC()
		if wPlain.Value() == nil && wPrepared.Value() == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("request buffers still reachable while the stream is open: plain=%v prepared=%v",
				wPlain.Value() != nil, wPrepared.Value() != nil)
		}
		time.Sleep(5 * time.Millisecond)
	}
	release()
	_, _ = io.ReadAll(resp.Body)
}

// Every return before the stream still zeroes both buffers.
func TestTEERouterZeroesRequestBuffersOnEarlyReturns(t *testing.T) {
	t.Run("upstream unreachable", func(t *testing.T) {
		dead := httptest.NewServer(http.NotFoundHandler())
		deadURL := dead.URL
		dead.Close()
		tr := newPlainTestRouter(t, deadURL)
		var plain, prepared []byte
		testHookRequestBuffers = func(p, q []byte) { plain, prepared = p, q }
		t.Cleanup(func() { testHookRequestBuffers = nil })
		srv := httptest.NewServer(tr.handler())
		defer srv.Close()
		resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(largeStreamRequest()))
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("status %d", resp.StatusCode)
		}
		// The transport closes the body before Do returns its error, or
		// shortly after; the handler's release then zeroes it.
		waitZero(t, &plain, &prepared)
	})
	t.Run("refused after preparation", func(t *testing.T) {
		upstream, _ := blockingSSEUpstream(t)
		tr := newPlainTestRouter(t, upstream.URL)
		var plain, prepared []byte
		testHookRequestBuffers = func(p, q []byte) { plain, prepared = p, q }
		t.Cleanup(func() { testHookRequestBuffers = nil })
		srv := httptest.NewServer(tr.handler())
		defer srv.Close()
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions",
			strings.NewReader(`{"model":"m","stream":false,"messages":[{"role":"user","content":"`+strings.Repeat("b", 4096)+`"}]}`))
		req.Header.Set(headerRequireStream, "1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("status %d", resp.StatusCode)
		}
		waitZero(t, &plain, &prepared)
	})
}

// waitZero waits until both buffers read as zero. The handler zeroes them
// before writing its response, which the client has read (socket I/O orders
// the two for the race detector); the poll only covers a transport Close that
// lands after the response.
func waitZero(t *testing.T, bufs ...*[]byte) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		ok := true
		for _, b := range bufs {
			if len(*b) == 0 || !allZero(*b) {
				ok = false
			}
		}
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("request buffers not zeroed after an early return")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The attested adapter must not retain Body after Do returns, so tee-router
// zeroes the prompt as soon as Do returns, before relaying the stream.
func TestAttestedUpstreamZeroesPromptWhileStreamOpen(t *testing.T) {
	tr := newAttestedTestRouter(t, attestedConfig())
	srv := httptest.NewServer(withInbound(tr.handler()))
	defer srv.Close()
	pr, pw := io.Pipe()
	defer pw.Close()
	setFakeMode("streamhold")
	fakeAttestedState.Lock()
	fakeAttestedState.streamBody = pr
	fakeAttestedState.heldBody = nil
	fakeAttestedState.Unlock()
	t.Cleanup(func() {
		fakeAttestedState.Lock()
		fakeAttestedState.streamBody, fakeAttestedState.heldBody = nil, nil
		fakeAttestedState.Unlock()
	})

	transport, err := ehbp.NewTransport(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: transport}
	body := `{"model":"backend-model","stream":true,"messages":[{"role":"user","content":"` + strings.Repeat("c", 64<<10) + `"}]}`
	go func() {
		_, _ = io.WriteString(pw, "data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
	}()
	resp, err := client.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d body %s", resp.StatusCode, b)
	}
	br := bufio.NewReader(resp.Body)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("reading stream: %v", err)
		}
		if strings.HasPrefix(line, "data: ") {
			break
		}
	}
	// The first event was relayed after Do returned, so the zeroing (on the
	// handler goroutine, before the relay) is ordered before this read.
	fakeAttestedState.Lock()
	held := fakeAttestedState.heldBody
	fakeAttestedState.Unlock()
	if len(held) < 64<<10 {
		t.Fatalf("adapter saw %d body bytes", len(held))
	}
	if !allZero(held) {
		t.Fatal("prompt handed to the attested adapter is still intact while the stream is open")
	}
	_, _ = io.WriteString(pw, "data: [DONE]\n\n")
	_ = pw.Close()
	rest, _ := io.ReadAll(br)
	if !bytes.Contains(rest, []byte("[DONE]")) {
		t.Fatalf("stream did not finish: %q", rest)
	}
}
