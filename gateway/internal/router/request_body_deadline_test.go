package router

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// serveInferenceBodyTest serves h on a loopback listener with a flat server
// ReadTimeout far shorter than the uploads the tests send.
func serveInferenceBodyTest(t *testing.T, h http.Handler, readTimeout time.Duration) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: time.Second, ReadTimeout: readTimeout}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().String()
}

// sendTrickledRequest writes the request head, then body in pieces of size
// chunk with gap between them, and reads the response.
func sendTrickledRequest(t *testing.T, addr, path, key, body string, chunk int, gap time.Duration) (*http.Response, []byte, time.Duration) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	head := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", path, addr, key, len(body))
	start := time.Now()
	if _, err := io.WriteString(conn, head); err != nil {
		t.Fatalf("write head: %v", err)
	}
	go func() {
		for i := 0; i < len(body); i += chunk {
			time.Sleep(gap)
			if _, err := io.WriteString(conn, body[i:min(len(body), i+chunk)]); err != nil {
				return
			}
		}
	}()
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, raw, time.Since(start)
}

// A large authenticated upload that keeps sending is read to its end long
// after the server's flat ReadTimeout (#537 acceptance 1).
func TestInferenceUploadMakingProgressOutlivesServerReadTimeout(t *testing.T) {
	const readTimeout = 200 * time.Millisecond
	h, key, gotBody, _ := newPlaintextGzipTestHarness(t, 64<<10,
		WithInferenceBodyReadTimeouts(400*time.Millisecond, 10*time.Second))
	addr := serveInferenceBodyTest(t, h, readTimeout)

	pad := strings.Repeat("x", 2000)
	cases := []struct{ path, body, marker string }{
		{"/v1/chat/completions", `{"model":"model-a","messages":[{"role":"user","content":"slow-chat-marker ` + pad + `"}]}`, "slow-chat-marker"},
		{"/v1/responses", `{"model":"model-a","input":"slow-resp-marker ` + pad + `"}`, "slow-resp-marker"},
		{"/v1/messages", `{"model":"model-a","max_tokens":16,"messages":[{"role":"user","content":"slow-msg-marker ` + pad + `"}]}`, "slow-msg-marker"},
		{"/v1/messages/count_tokens", `{"model":"model-a","messages":[{"role":"user","content":"slow count ` + pad + `"}]}`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			*gotBody = ""
			// About 10 pieces 100ms apart: ~1s, five times the server ReadTimeout.
			resp, raw, took := sendTrickledRequest(t, addr, tc.path, key, tc.body, len(tc.body)/10+1, 100*time.Millisecond)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status=%d want 200 after %s body=%s", resp.StatusCode, took, raw)
			}
			if took < 3*readTimeout {
				t.Fatalf("upload took %s; the test needs it well past the %s server ReadTimeout", took, readTimeout)
			}
			if tc.marker != "" && !strings.Contains(*gotBody, tc.marker) {
				t.Fatalf("upstream body missing marker %q", tc.marker)
			}
		})
	}
}

// An upload that stops sending times out at the idle bound, not at the total
// ceiling, with a retryable 408 (#537 acceptance 2 and 3).
func TestInferenceUploadStalledTimesOutAtIdleBound(t *testing.T) {
	const idle = 300 * time.Millisecond
	h, key, _, _ := newPlaintextGzipTestHarness(t, 64<<10,
		WithInferenceBodyReadTimeouts(idle, 10*time.Second))
	addr := serveInferenceBodyTest(t, h, 5*time.Second)

	for _, ep := range []struct {
		path      string
		anthropic bool
	}{
		{"/v1/chat/completions", false},
		{"/v1/responses", false},
		{"/v1/messages", true},
		{"/v1/messages/count_tokens", true},
	} {
		t.Run(ep.path, func(t *testing.T) {
			// The head promises 1024 bytes; only a few arrive, then nothing.
			body := `{"model":"model-a"` + strings.Repeat(" ", 1006)
			conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
			head := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n", ep.path, addr, key, len(body))
			start := time.Now()
			if _, err := io.WriteString(conn, head+body[:18]); err != nil {
				t.Fatalf("write: %v", err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatalf("read response: %v", err)
			}
			raw, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			took := time.Since(start)
			if resp.StatusCode != http.StatusRequestTimeout {
				t.Fatalf("status=%d want 408 body=%s", resp.StatusCode, raw)
			}
			if took < idle-50*time.Millisecond || took > 3*time.Second {
				t.Fatalf("stalled upload answered after %s, want about the %s idle bound", took, idle)
			}
			if resp.Header.Get("X-Should-Retry") != "true" || resp.Header.Get("Retry-After") != "1" || !resp.Close {
				t.Fatalf("headers=%v close=%v", resp.Header, resp.Close)
			}
			if ep.anthropic {
				assertAnthropicErrorEnvelope(t, raw, "request_body_timeout", true)
			} else {
				assertOpenAIErrorEnvelope(t, raw, "request_body_timeout", true)
			}
		})
	}
}

// An upload that keeps sending, but past the total ceiling, still ends with
// a 408: progress extends the deadline only up to the ceiling.
func TestInferenceUploadStopsAtTotalCeiling(t *testing.T) {
	const total = 600 * time.Millisecond
	h, key, _, _ := newPlaintextGzipTestHarness(t, 64<<10,
		WithInferenceBodyReadTimeouts(300*time.Millisecond, total))
	addr := serveInferenceBodyTest(t, h, 5*time.Second)

	body := `{"model":"model-a","messages":[{"role":"user","content":"` + strings.Repeat("y", 400) + `"}]}`
	// 40 pieces 100ms apart: 4s of steady progress, far past the ceiling.
	resp, raw, took := sendTrickledRequest(t, addr, "/v1/chat/completions", key, body, len(body)/40+1, 100*time.Millisecond)
	if resp.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("status=%d want 408 body=%s", resp.StatusCode, raw)
	}
	if took < total-50*time.Millisecond || took > 3*time.Second {
		t.Fatalf("answered after %s, want about the %s ceiling", took, total)
	}
	assertOpenAIErrorEnvelope(t, raw, "request_body_timeout", true)
}

type deadlineRecorder struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
	err       error
}

func (d *deadlineRecorder) SetReadDeadline(t time.Time) error {
	if d.err != nil {
		return d.err
	}
	d.deadlines = append(d.deadlines, t)
	return nil
}

type stepReader struct {
	steps []string
	final error
}

func (s *stepReader) Read(p []byte) (int, error) {
	if len(s.steps) == 0 {
		return 0, s.final
	}
	n := copy(p, s.steps[0])
	s.steps = s.steps[1:]
	if len(s.steps) == 0 && s.final == io.EOF {
		return n, io.EOF // the last bytes come with io.EOF, as net/http does
	}
	return n, nil
}

// The deadline moves after reads that return bytes, never past the ceiling,
// and not at all on the read that ends the body: net/http has then started
// its background read, which a new deadline would end.
func TestReadInferenceRequestBodyDeadlines(t *testing.T) {
	s := &Server{inferenceBodyIdle: 2 * time.Second, inferenceBodyTotal: 3 * time.Second}
	w := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	r.Body = io.NopCloser(&stepReader{steps: []string{"ab", "cd", "ef"}, final: io.EOF})
	start := time.Now()
	body, err := s.readInferenceRequestBody(w, r, r.Body, 1<<10, time.Time{})
	if err != nil || string(body) != "abcdef" {
		t.Fatalf("body=%q err=%v", body, err)
	}
	// The first deadline is set before reading; reads within a second of it
	// do not move it, and the read with io.EOF does not either.
	if len(w.deadlines) != 1 {
		t.Fatalf("deadlines=%v want exactly the initial one", w.deadlines)
	}
	// Idle 2s plus one step of slack (min(1s, 2s/4) = 500ms).
	if d := w.deadlines[0].Sub(start); d < 2*time.Second+time.Second/2 || d > 3*time.Second {
		t.Fatalf("initial deadline %s from start, want the 2s idle bound plus a 500ms step", d)
	}
	// A move shorter than the step is skipped, yet still leaves at least idle.
	pr0 := &progressDeadlineReader{rc: http.NewResponseController(w), idle: 400 * time.Millisecond, ceiling: start.Add(time.Hour)}
	w.deadlines = nil
	pr0.extend(start)
	pr0.extend(start.Add(90 * time.Millisecond))
	if len(w.deadlines) != 1 || w.deadlines[0].Sub(start.Add(90*time.Millisecond)) < 400*time.Millisecond {
		t.Fatalf("deadlines=%v: a skipped move left less than the idle bound", w.deadlines)
	}

	// The ceiling caps the deadline.
	pr := &progressDeadlineReader{rc: http.NewResponseController(w), idle: time.Minute, ceiling: start.Add(5 * time.Second)}
	w.deadlines = nil
	pr.extend(start)
	if len(w.deadlines) != 1 || !w.deadlines[0].Equal(start.Add(5*time.Second)) {
		t.Fatalf("deadlines=%v want the ceiling", w.deadlines)
	}
	pr.extend(start.Add(3 * time.Second))
	if len(w.deadlines) != 1 {
		t.Fatalf("deadline moved past the ceiling: %v", w.deadlines)
	}

	// A writer without read deadlines reads under the server deadline.
	nw := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder(), err: http.ErrNotSupported}
	r = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("plain"))
	if body, err := s.readInferenceRequestBody(nw, r, r.Body, 1<<10, time.Time{}); err != nil || string(body) != "plain" {
		t.Fatalf("unsupported writer body=%q err=%v", body, err)
	}

	// A body held in full is read without touching the deadline.
	w.deadlines = nil
	r = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	r.Body = &heldBody{chunks: [][]byte{[]byte("held")}}
	if body, err := s.readInferenceRequestBody(w, r, r.Body, 1<<10, time.Time{}); err != nil || string(body) != "held" {
		t.Fatalf("held body=%q err=%v", body, err)
	}
	if len(w.deadlines) != 0 {
		t.Fatalf("held body set deadlines %v", w.deadlines)
	}

	// A read error is returned as is.
	r = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	boom := errors.New("boom")
	r.Body = io.NopCloser(&stepReader{steps: []string{"a"}, final: boom})
	if _, err := s.readInferenceRequestBody(w, r, r.Body, 1<<10, time.Time{}); !errors.Is(err, boom) {
		t.Fatalf("err=%v want boom", err)
	}
}

// notAfter caps the deadline below the total ceiling; a cap shorter than one
// idle bound leaves the server deadline alone.
func TestReadInferenceRequestBodyNotAfter(t *testing.T) {
	s := &Server{inferenceBodyIdle: 2 * time.Second, inferenceBodyTotal: time.Minute}
	w := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("x"))
	notAfter := time.Now().Add(10 * time.Second)
	if body, err := s.readInferenceRequestBody(w, r, r.Body, 1<<10, notAfter); err != nil || string(body) != "x" {
		t.Fatalf("body=%q err=%v", body, err)
	}
	// The initial deadline is idle plus a step from now, well before notAfter.
	if len(w.deadlines) != 1 || w.deadlines[0].After(notAfter) {
		t.Fatalf("deadlines=%v want one deadline no later than notAfter %v", w.deadlines, notAfter)
	}
	// With notAfter sooner than total, the reader's ceiling is notAfter.
	w.deadlines = nil
	s2 := &Server{inferenceBodyIdle: 2 * time.Second, inferenceBodyTotal: time.Hour}
	soon := time.Now().Add(2200 * time.Millisecond) // past idle (2s), before idle plus a step (2.5s)
	r = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("z"))
	if _, err := s2.readInferenceRequestBody(w, r, r.Body, 1<<10, soon); err != nil {
		t.Fatal(err)
	}
	if len(w.deadlines) != 1 || !w.deadlines[0].Equal(soon) {
		t.Fatalf("deadlines=%v want the notAfter cap %v", w.deadlines, soon)
	}
	pr := &progressDeadlineReader{rc: http.NewResponseController(w), idle: time.Minute, ceiling: notAfter}
	w.deadlines = nil
	pr.extend(time.Now())
	if len(w.deadlines) != 1 || !w.deadlines[0].Equal(notAfter) {
		t.Fatalf("deadlines=%v want notAfter", w.deadlines)
	}

	w.deadlines = nil
	r = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader("y"))
	if body, err := s.readInferenceRequestBody(w, r, r.Body, 1<<10, time.Now().Add(time.Second)); err != nil || string(body) != "y" {
		t.Fatalf("body=%q err=%v", body, err)
	}
	if len(w.deadlines) != 0 {
		t.Fatalf("short cap set deadlines %v", w.deadlines)
	}
}

// A chat upload ends with a retryable 408 before the SPEC-019 admission
// budget (counted from the first byte of the request) runs out, even while it
// keeps sending.
func TestInferenceUploadEndsBeforeAdmissionBudget(t *testing.T) {
	// 23s admission less the 20s reserve: the upload may last about 3s.
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Timeouts.CoordinatorConnectSeconds = 1
		cfg.Timeouts.CoordinatorAdmissionSeconds = 23
	}, WithHTTPClient(noopClient()), WithInferenceBodyReadTimeouts(300*time.Millisecond, 30*time.Second))
	key := createAccountAndKey(t, store, cfg, "acct_admission_cap")
	// The server deadline (7s) is far from the cap, so a fallback to it would
	// show in the timing below.
	addr := serveInferenceBodyTest(t, h, 7*time.Second)
	body := `{"model":"model-a","messages":[{"role":"user","content":"` + strings.Repeat("z", 800) + `"}]}`
	// 80 pieces 100ms apart: 8s of steady progress.
	resp, raw, took := sendTrickledRequest(t, addr, "/v1/chat/completions", key, body, len(body)/80+1, 100*time.Millisecond)
	if resp.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("status=%d want 408 body=%s", resp.StatusCode, raw)
	}
	if took < 2*time.Second || took > 5*time.Second {
		t.Fatalf("answered after %s, want about 3s (admission budget less the reserve)", took)
	}
	if resp.Header.Get("X-Should-Retry") != "true" {
		t.Fatalf("X-Should-Retry=%q want true", resp.Header.Get("X-Should-Retry"))
	}
	assertOpenAIErrorEnvelope(t, raw, "request_body_timeout", true)
}

// After a trickled chunked upload, a response that takes longer than the idle
// bound still completes: no deadline is left on the connection once the body
// ended, so net/http's background read does not cancel the request context.
func TestInferenceUploadResponseOutlivesIdleBound(t *testing.T) {
	const idle = 300 * time.Millisecond
	upstreamCtxErr := make(chan error, 1)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/poolz") {
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{
				"pool":[{"model_id":"model-a","state":"ready","slots_free":1,"slots_total":1,"max_context_tokens":4096,"auth_state":"bearer_validated"}]
			}`), nil
		}
		if strings.HasSuffix(r.URL.Path, "/v1/models") {
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"object":"list","data":[{"id":"model-a"}]}`), nil
		}
		_, _ = io.ReadAll(r.Body)
		select {
		case <-time.After(4 * idle):
			upstreamCtxErr <- nil
		case <-r.Context().Done():
			upstreamCtxErr <- r.Context().Err()
			return nil, r.Context().Err()
		}
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{
			"id":"chatcmpl_slow","object":"chat.completion","model":"model-a",
			"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7},
			"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]
		}`), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, nil, WithHTTPClient(client), WithInferenceBodyReadTimeouts(idle, 10*time.Second))
	key := createAccountAndKey(t, store, cfg, "acct_slow_response")
	addr := serveInferenceBodyTest(t, h, 5*time.Second)

	body := `{"model":"model-a","messages":[{"role":"user","content":"` + strings.Repeat("c", 600) + `"}]}`
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	head := fmt.Sprintf("POST /v1/chat/completions HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nContent-Type: application/json\r\nTransfer-Encoding: chunked\r\n\r\n", addr, key)
	if _, err := io.WriteString(conn, head); err != nil {
		t.Fatalf("write head: %v", err)
	}
	go func() {
		for i := 0; i < len(body); i += 100 {
			time.Sleep(100 * time.Millisecond)
			part := body[i:min(len(body), i+100)]
			if _, err := fmt.Fprintf(conn, "%x\r\n%s\r\n", len(part), part); err != nil {
				return
			}
		}
		_, _ = io.WriteString(conn, "0\r\n\r\n")
	}()
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d want 200 body=%s", resp.StatusCode, raw)
	}
	select {
	case err := <-upstreamCtxErr:
		if err != nil {
			t.Fatalf("upstream request context ended: %v", err)
		}
	default:
		t.Fatal("upstream was not called")
	}
}
