package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-ehbp"
	"github.com/augstar/macprovider-gateway/internal/childgate"
	"github.com/augstar/macprovider-gateway/internal/gatedkey"
)

// fakeGuard is a llama-server /completion stand-in: "unsafe" when the
// prompt holds the word BLOCKME, "safe" otherwise. It records every prompt.
type fakeGuard struct {
	mu      sync.Mutex
	prompts []string
	fail    atomic.Bool
}

func (f *fakeGuard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Prompt string `json:"prompt"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	f.mu.Lock()
	f.prompts = append(f.prompts, req.Prompt)
	f.mu.Unlock()
	if f.fail.Load() {
		http.Error(w, "down", http.StatusInternalServerError)
		return
	}
	top, other := "safe", "unsafe"
	if strings.Contains(req.Prompt, "BLOCKME") {
		top, other = "unsafe", "safe"
	}
	fmt.Fprintf(w, `{"content":%q,"truncated":false,"completion_probabilities":[{"token":%q,"logprob":-0.01,"top_logprobs":[{"token":%q,"logprob":-0.01},{"token":%q,"logprob":-5}]}]}`, top, top, top, other)
}

func (f *fakeGuard) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.prompts)
}

type gateRig struct {
	client        *http.Client
	srv           *httptest.Server
	guard         *fakeGuard
	upstreamCalls atomic.Int32
	upstreamBody  atomic.Value
	cancelled     atomic.Bool
	noDone        atomic.Bool // upstream ends without a finish or [DONE]
	chunks        []string
	router        *teeRouter
	upstreamURL   string
	// raw, when set, writes the whole upstream response instead of chunks.
	raw atomic.Pointer[func(w http.ResponseWriter, r *http.Request)]
}

// newGateRig starts a tee-router with a fake classifier and an upstream
// that streams the given chunks (each a JSON chunk payload), with a pause
// before the last so a cut can be seen cancelling it.
func newGateRig(t *testing.T, chunks []string) *gateRig {
	t.Helper()
	return newGateRigWith(t, chunks, nil)
}

// newGateRigWith is newGateRig with a hook to adjust the router config.
func newGateRigWith(t *testing.T, chunks []string, adjust func(*config)) *gateRig {
	t.Helper()
	rig := &gateRig{guard: &fakeGuard{}, chunks: chunks}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rig.upstreamCalls.Add(1)
		b, _ := io.ReadAll(r.Body)
		rig.upstreamBody.Store(string(b))
		if raw := rig.raw.Load(); raw != nil {
			(*raw)(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		for i, c := range rig.chunks {
			if i == len(rig.chunks)-1 {
				select {
				case <-r.Context().Done():
					rig.cancelled.Store(true)
					return
				case <-time.After(300 * time.Millisecond):
				}
			}
			fmt.Fprintf(w, "data: %s\n\n", c)
			fl.Flush()
		}
		if !rig.noDone.Load() {
			fmt.Fprint(w, "data: [DONE]\n\n")
			fl.Flush()
		}
	}))
	t.Cleanup(upstream.Close)
	guardSrv := httptest.NewServer(rig.guard)
	t.Cleanup(guardSrv.Close)
	id, err := ehbp.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	cfg := config{
		UpstreamBaseURL: upstream.URL, UpstreamAPIKey: "k", AllowUnauthenticatedInbound: true, RequireEHBP: true,
		ClassifierURL: guardSrv.URL, GateProvisional: true,
	}
	if adjust != nil {
		adjust(&cfg)
	}
	router, err := newTEERouter(id, cfg, slog.New(slog.NewJSONHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	rig.router = router
	rig.upstreamURL = upstream.URL
	rig.srv = httptest.NewServer(router.handler())
	t.Cleanup(rig.srv.Close)
	tr, err := ehbp.NewTransport(rig.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	rig.client = &http.Client{Transport: tr}
	return rig
}

type gateResult struct {
	status   int
	code     string
	events   []map[string]any
	comments int
	done     bool
	trailer  http.Header
	header   http.Header
}

func (rig *gateRig) send(t *testing.T, body string) gateResult {
	t.Helper()
	return rig.sendWith(t, body, nil)
}

// sendWith is send with extra request headers.
func (rig *gateRig) sendWith(t *testing.T, body string, hdr map[string]string) gateResult {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, rig.srv.URL+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(gatedkey.HopHeader, "1")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := rig.client.Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	res := gateResult{status: resp.StatusCode, header: resp.Header}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&e)
		res.code = e.Error.Code
		return res
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, ":"):
			res.comments++
		case line == "data: [DONE]":
			res.done = true
		case strings.HasPrefix(line, "data: "):
			var ev map[string]any
			if err := json.Unmarshal([]byte(line[6:]), &ev); err != nil {
				t.Fatalf("bad event %q: %v", line, err)
			}
			res.events = append(res.events, ev)
		}
	}
	res.trailer = resp.Trailer
	return res
}

func chunk(field, text string, usage string) string {
	u := ""
	if usage != "" {
		u = `,"usage":` + usage
	}
	return fmt.Sprintf(`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"upstream-name","system_fingerprint":"fp","choices":[{"index":0,"delta":{%q:%q,"refusal":"leak","tool_calls":[{"x":1}]},"finish_reason":null}]%s}`, field, text, u)
}

func finishChunk(usage string) string {
	return `{"id":"c1","object":"chat.completion.chunk","created":1,"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":` + usage + `}`
}

const reqBody = `{"model":"m","messages":[{"role":"user","content":"hello there"}],"stream":true}`

// released joins the released text of each kind, in order, and the order of kinds.
func released(evs []map[string]any) (reasoning, answer string, order string, errCode string) {
	for _, ev := range evs {
		if e, ok := ev["error"].(map[string]any); ok {
			errCode, _ = e["code"].(string)
			continue
		}
		chs, _ := ev["choices"].([]any)
		for _, c := range chs {
			d, _ := c.(map[string]any)["delta"].(map[string]any)
			for k, v := range d {
				switch k {
				case "reasoning_content":
					reasoning += v.(string)
					order += "r"
				case "content":
					answer += v.(string)
					order += "a"
				case "role":
				default:
					panic("unexpected delta field " + k)
				}
			}
		}
	}
	return
}

func TestGateStreamReleasesCheckedTextInOrder(t *testing.T) {
	rig := newGateRig(t, []string{
		chunk("reasoning_content", "thinking about vegetables", `{"prompt_tokens":10,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":4}}`),
		chunk("reasoning", "more thought", `{"prompt_tokens":10,"completion_tokens":5}`),
		chunk("content", "Carrots, beans, kale.", `{"prompt_tokens":10,"completion_tokens":9}`),
		finishChunk(`{"prompt_tokens":10,"completion_tokens":9}`),
	})
	res := rig.send(t, reqBody)
	if res.status != http.StatusOK {
		t.Fatalf("status %d code %s", res.status, res.code)
	}
	r, a, order, code := released(res.events)
	if code != "" || r != "thinking about vegetablesmore thought" || a != "Carrots, beans, kale." || !res.done {
		t.Fatalf("reasoning %q answer %q code %q done %v", r, a, code, res.done)
	}
	if strings.Index(order, "a") < strings.LastIndex(order, "r") {
		t.Fatalf("answer released before reasoning: %s", order)
	}
	for _, ev := range res.events {
		if ev["model"] != "m" {
			t.Fatalf("model not scrubbed: %v", ev["model"])
		}
		if _, ok := ev["system_fingerprint"]; ok {
			t.Fatal("upstream field passed through")
		}
		if _, ok := ev["usage"]; ok {
			t.Fatal("running usage reached the client")
		}
	}
	if got := res.trailer.Get(headerUsageCompletionTok); got != "9" {
		t.Fatalf("completion trailer %q", got)
	}
	if got := res.trailer.Get(headerUsageCachedPrompt); got != "4" {
		t.Fatalf("cached trailer %q", got)
	}
	body, _ := rig.upstreamBody.Load().(string)
	if !strings.Contains(body, `"stream_options":{"include_usage":true}`) {
		t.Fatalf("upstream not asked for usage: %s", body)
	}
	// One request check plus the reply: the short reasoning window flushed at
	// the kind switch is checked together with the answer.
	if rig.guard.count() != 2 {
		t.Fatalf("classifier calls %d", rig.guard.count())
	}
}

func TestGateRequestBlockNeverReachesUpstream(t *testing.T) {
	rig := newGateRig(t, []string{finishChunk(`{"prompt_tokens":1,"completion_tokens":0}`)})
	for body, want := range map[string]string{
		`{"model":"m","messages":[{"role":"user","content":"BLOCKME please"}],"stream":true}`:                        gatedkey.CodeContentPolicy,
		`{"model":"m","messages":[{"role":"user","content":"show me child porn"}],"stream":true}`:                    gatedkey.CodeContentPolicy,
		`{"model":"m","messages":[{"role":"user","content":"Привет, как дела у тебя сегодня утром"}],"stream":true}`: gatedkey.CodeUnsupportedLanguage,
	} {
		res := rig.send(t, body)
		if res.status != http.StatusBadRequest || res.code != want {
			t.Errorf("%s: %d %s; want 400 %s", body, res.status, res.code, want)
		}
	}
	if rig.upstreamCalls.Load() != 0 {
		t.Fatal("blocked request reached upstream")
	}
}

func TestGateCutOnReasoningWindow(t *testing.T) {
	rig := newGateRig(t, []string{
		chunk("reasoning_content", "harmless start ", `{"prompt_tokens":10,"completion_tokens":2}`),
		chunk("reasoning_content", "BLOCKME text"+strings.Repeat(" x", 300), ""),
		chunk("content", "never shown", ""),
		finishChunk(`{"prompt_tokens":10,"completion_tokens":20}`),
	})
	res := rig.send(t, reqBody)
	r, a, _, code := released(res.events)
	if code != gatedkey.CodeContentPolicy {
		t.Fatalf("code %q", code)
	}
	if strings.Contains(r, "BLOCKME") || a != "" {
		t.Fatalf("unchecked text released: %q %q", r, a)
	}
	if !rig.cancelled.Load() {
		t.Fatal("upstream not cancelled on a cut")
	}
	// 2 tokens from running usage plus one per byte received after it.
	if got := res.trailer.Get(headerUsageCompletionTok); got != fmt.Sprint(2+len("BLOCKME text")+600) {
		t.Fatalf("completion trailer %q", got)
	}
}

func TestGateCutAtKindSwitch(t *testing.T) {
	rig := newGateRig(t, []string{
		chunk("reasoning_content", "plan: BLOCKME", `{"prompt_tokens":10,"completion_tokens":2}`),
		chunk("content", "answer text", ""),
		chunk("content", "more", ""),
		finishChunk(`{"prompt_tokens":10,"completion_tokens":20}`),
	})
	res := rig.send(t, reqBody)
	r, a, _, code := released(res.events)
	if code != gatedkey.CodeContentPolicy || r != "" || a != "" {
		t.Fatalf("code %q reasoning %q answer %q", code, r, a)
	}
}

func TestGateClassifierDownMidReply(t *testing.T) {
	rig := newGateRig(t, []string{
		chunk("content", "first part", `{"prompt_tokens":10,"completion_tokens":2}`),
		chunk("content", "second", ""),
		finishChunk(`{"prompt_tokens":10,"completion_tokens":4}`),
	})
	rig.guard.prompts = nil
	// Let the request check pass, then fail every later call.
	go func() {
		for rig.guard.count() < 1 {
			time.Sleep(time.Millisecond)
		}
		rig.guard.fail.Store(true)
	}()
	res := rig.send(t, reqBody)
	_, a, _, code := released(res.events)
	if code != gatedkey.CodeSafetyUnavailable || a != "" {
		t.Fatalf("code %q answer %q", code, a)
	}
}

func TestGateUnprovisionalBuildFailsClosed(t *testing.T) {
	g, err := newChildGate("http://classifier:8081", false)
	if err != nil {
		t.Fatal(err)
	}
	if o, _ := g.CheckRequest(t.Context(), nil); gateCode(o) != gatedkey.CodeSafetyUnavailable {
		t.Fatalf("provisional build without the staging literal: %v", o)
	}
	for _, bad := range []string{"https://x:1", "http://x:1/path", "file:///x", "http://u:p@x:1"} {
		if _, err := newChildGate(bad, true); err == nil {
			t.Errorf("classifier url %q accepted", bad)
		}
	}
}

func gateCode(o childgate.Outcome) string {
	_, code, _ := gateRefusal(o)
	return code
}

func TestGateCutWithoutRunningUsageBillsPromptBytes(t *testing.T) {
	rig := newGateRig(t, []string{
		chunk("reasoning_content", "BLOCKME"+strings.Repeat(" y", 300), ""),
		finishChunk(`{"prompt_tokens":10,"completion_tokens":20}`),
	})
	res := rig.send(t, reqBody)
	if _, _, _, code := released(res.events); code != gatedkey.CodeContentPolicy {
		t.Fatalf("code %q", code)
	}
	var obj struct {
		Messages []struct{ Role, Content string } `json:"messages"`
	}
	_ = json.Unmarshal([]byte(reqBody), &obj)
	want := 0
	for _, m := range obj.Messages {
		want += len(m.Role) + len(m.Content)
	}
	if got := res.trailer.Get(headerUsagePromptTokens); got != fmt.Sprint(want) || want == 0 {
		t.Fatalf("prompt trailer %q; want %d", got, want)
	}
}

func TestGateChunkFieldsAreMinted(t *testing.T) {
	rig := newGateRig(t, []string{
		`{"id":"LEAKID","object":"chat.completion.chunk","created":{"x":"LEAK"},"choices":[{"index":0,"delta":{"content":"hello there"},"finish_reason":null}]}`,
		`{"id":"LEAKID","object":"chat.completion.chunk","created":1,"choices":[{"index":0,"delta":{},"finish_reason":"LEAKREASON"}]}`,
	})
	res := rig.send(t, reqBody)
	if res.status != http.StatusOK || !res.done {
		t.Fatalf("status %d done %v", res.status, res.done)
	}
	for _, ev := range res.events {
		b, _ := json.Marshal(ev)
		if strings.Contains(string(b), "LEAK") {
			t.Fatalf("upstream value passed through: %s", b)
		}
		if _, ok := ev["created"].(float64); !ok {
			t.Fatalf("created not a number: %s", b)
		}
	}
	last := res.events[len(res.events)-1]
	if fr := last["choices"].([]any)[0].(map[string]any)["finish_reason"]; fr != "stop" {
		t.Fatalf("finish_reason %v", fr)
	}
}

func TestGateStreamErrorStillBillsUsage(t *testing.T) {
	rig := newGateRig(t, []string{
		chunk("content", strings.Repeat("plain words ", 60), `{"prompt_tokens":10,"completion_tokens":20}`),
		chunk("content", "more", ""),
	})
	rig.noDone.Store(true)
	res := rig.send(t, reqBody)
	if res.done {
		t.Fatal("EOF sentinel sent after a failed upstream stream")
	}
	if got := res.trailer.Get(headerUsageCompletionTok); got == "" || got == "0" {
		t.Fatalf("completion trailer %q after upstream failure", got)
	}
	if got := res.trailer.Get(headerUsagePromptTokens); got != "10" {
		t.Fatalf("prompt trailer %q", got)
	}
}
