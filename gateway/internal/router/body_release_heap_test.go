package router

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// These tests check the memory a committed stream still holds, not only the
// budget counter: the heap in use while the stream is open, after a full
// GC, must not keep a copy of the 16 MiB prompt beyond what it keeps once
// the stream has ended. Before the release also dropped the parsed prompt
// (chatRequest.forgetPrompt), the upstream payload (upstreamPayload) and the
// Anthropic cache hints, each of them kept about one prompt-sized copy for
// the whole stream while the budget already read 0.

const heapTestPromptBytes = 16 << 20

// heapTestSlack allows for allocator noise; one dropped copy is 16 MiB.
const heapTestSlack = 4 << 20

func heapInUse() int64 {
	var m runtime.MemStats
	for range 3 {
		runtime.GC()
	}
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc)
}

// dropReader is a request body that forgets its bytes once read, so the
// client side of the test keeps no copy of the prompt.
type dropReader struct {
	b   []byte
	off int
}

func (d *dropReader) Read(p []byte) (int, error) {
	if d.off >= len(d.b) {
		d.b = nil
		return 0, io.EOF
	}
	n := copy(p, d.b[d.off:])
	d.off += n
	if d.off >= len(d.b) {
		d.b = nil
	}
	return n, nil
}

func heapReleaseLimits(c *config.Config) {
	c.Limits.RequestBodyBytes = 48 << 20
	c.Limits.InflightRequestBodyBytes = 96 << 20
}

// heldPromptBytes streams one request through h and returns the heap the
// open stream holds above what is left once it has ended, and the budget
// it holds while open.
func heldPromptBytes(t *testing.T, h bodyReleaseHarness, up *heldStreamUpstream, path, body string, upstreamMin int) (held, budget int64) {
	t.Helper()
	dr := &dropReader{b: []byte(body)}
	body = ""
	req, _ := http.NewRequest(http.MethodPost, h.gw.URL+path, dr)
	req.ContentLength = int64(len(dr.b))
	req.Header.Set("Authorization", "Bearer "+h.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	br := readFirstEvent(t, resp)
	// The upstream got the whole prompt before the answer was committed.
	if got := up.received(); len(got) != 1 || len(got[0]) < upstreamMin {
		t.Fatalf("upstream got %d requests (first %d bytes), want one carrying the prompt", len(got), func() int {
			if len(got) == 0 {
				return 0
			}
			return len(got[0])
		}())
	}
	up.clearReceived()
	// A /v1/responses stream may send an event (response.created) before
	// the upstream's answer is committed: give the release a moment before
	// measuring. A release that never comes still fails the caller's check.
	for deadline := time.Now().Add(5 * time.Second); h.budgetUsed() >= int64(len(dr.b)) && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	budget = h.budgetUsed()
	during := heapInUse()
	up.release()
	rest, _ := io.ReadAll(br)
	if !bytes.Contains(rest, []byte("[DONE]")) && !bytes.Contains(rest, []byte("message_stop")) && !bytes.Contains(rest, []byte("response.completed")) {
		t.Fatalf("stream did not finish: %q", rest)
	}
	resp.Body.Close()
	waitBudgetUsed(t, h, 0, "after the stream")
	after := heapInUse()
	return during - after, budget
}

func newHeapReleaseHarness(t *testing.T, holdFirst bool) (bodyReleaseHarness, *heldStreamUpstream) {
	t.Helper()
	up := newHeldStreamUpstream(t, nil)
	up.holdFirst = holdFirst
	coord, _, _, _ := newAdaptiveTestCoordServer(t)
	var srv *Server
	hnd, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coord.URL, up.URL)(c)
		heapReleaseLimits(c)
	}, func(s *Server) { srv = s })
	key := createAccountAndKey(t, store, cfg, "acct_heap_release")
	gw := httptest.NewServer(hnd)
	t.Cleanup(gw.Close)
	return bodyReleaseHarness{srv: srv, gw: gw, key: key}, up
}

func TestRoutedCommittedStreamHoldsNoPromptCopy(t *testing.T) {
	cases := heapTestCases()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, up := newHeapReleaseHarness(t, false)
			upstreamMin := heapTestPromptBytes
			if tc.minBudget < 0 {
				// The large field may not be sent upstream.
				upstreamMin = 0
			}
			held, budget := heldPromptBytes(t, h, up, tc.path, tc.body, upstreamMin)
			if tc.minBudget >= 0 && (budget < tc.minBudget || budget > tc.minBudget+64<<10) {
				t.Fatalf("open stream holds %d budget bytes, want %d to %d (what the answer keeps, not the prompt)", budget, tc.minBudget, tc.minBudget+64<<10)
			}
			if held > budget+heapTestSlack {
				t.Fatalf("open stream holds %d MiB more heap than after it ended but charges %d bytes: a prompt copy is still reachable uncharged", held>>20, budget)
			}
		})
	}
}

type heapTestCase struct {
	name, path, body string
	// minBudget is what a committed stream keeps charged (to 64 KiB more);
	// -1 checks only that the heap it holds is charged.
	minBudget int64
}

func heapTestCases() []heapTestCase {
	prompt := strings.Repeat("a", heapTestPromptBytes)
	return []heapTestCase{
		{"chat", "/v1/chat/completions", routedTestBody(true, prompt), 0},
		{"messages", "/v1/messages", `{"model":"` + routedTestModel + `","max_tokens":16,"stream":true,` +
			`"system":[{"type":"text","text":"` + prompt[:heapTestPromptBytes/2] + `","cache_control":{"type":"ephemeral"}}],` +
			`"messages":[{"role":"user","content":[{"type":"text","text":"` + prompt[:heapTestPromptBytes/2] + `","cache_control":{"type":"ephemeral"}}]}]}`, 0},
		{"responses", "/v1/responses", `{"model":"` + routedTestModel + `","stream":true,"input":"` + prompt + `"}`, 0},
		// The instructions are echoed in the answer, so they stay held and
		// charged; the input is not.
		{"responses_instructions", "/v1/responses", `{"model":"` + routedTestModel + `","stream":true,"instructions":"` + prompt[:1<<20] + `","input":"` + prompt + `"}`, 1 << 20},
		// Fields that are not the prompt stay charged, whatever their size.
		{"chat_large_user", "/v1/chat/completions", `{"model":"` + routedTestModel + `","max_tokens":16,"stream":true,"user":"` + prompt[:4<<20] + `","messages":[{"role":"user","content":"` + prompt + `"}]}`, 4 << 20},
		{"chat_large_response_format", "/v1/chat/completions", `{"model":"` + routedTestModel + `","max_tokens":16,"stream":true,"response_format":{"type":"json_schema","json_schema":{"name":"x","schema":{"type":"object","description":"` + prompt + `"}}},"messages":[{"role":"user","content":"hi"}]}`, -1},
		{"chat_large_stream_options", "/v1/chat/completions", `{"model":"` + routedTestModel + `","max_tokens":16,"stream":true,"stream_options":{"include_usage":true,"x":"` + prompt + `"},"messages":[{"role":"user","content":"hi"}]}`, -1},
		{"messages_large_stop_sequences", "/v1/messages", `{"model":"` + routedTestModel + `","max_tokens":16,"stream":true,"stop_sequences":["` + prompt[:heapTestPromptBytes/2] + `"],"messages":[{"role":"user","content":"hi"}]}`, -1},
		{"messages_large_tools", "/v1/messages", `{"model":"` + routedTestModel + `","max_tokens":16,"stream":true,"tools":[{"name":"f","description":"` + prompt + `","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`, -1},
		{"responses_large_text_format", "/v1/responses", `{"model":"` + routedTestModel + `","stream":true,"input":"hi","text":{"format":{"type":"json_schema","name":"x","schema":{"type":"object","description":"` + prompt + `"}}}}`, -1},
		{"responses_large_user", "/v1/responses", `{"model":"` + routedTestModel + `","stream":true,"input":"hi","user":"` + prompt + `"}`, -1},
		{"responses_input_items", "/v1/responses", `{"model":"` + routedTestModel + `","stream":true,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"` + prompt + `"}]}]}`, 0},
		// Rewrites made after the body is read are new copies and charged.
		{"chat_reasoning_rewrite", "/v1/chat/completions", `{"model":"` + routedTestModel + `","max_tokens":16,"stream":true,"reasoning":{"effort":"low"},"messages":[{"role":"user","content":"` + prompt + `"}]}`, -1},
		{"chat_tool_call_id_rewrite", "/v1/chat/completions", `{"model":"` + routedTestModel + `","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"` + prompt + `"},` +
			`{"role":"assistant","content":null,"tool_calls":[{"id":"toolu_1","type":"function","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"toolu_1","content":"ok"}]}`, -1},
		// Fields kept decoded are charged for their decoded size, not their
		// JSON text.
		{"responses_text_format_many_values", "/v1/responses", `{"model":"` + routedTestModel + `","stream":true,"input":"hi","text":{"format":{"type":"json_schema","name":"x","schema":{"type":"object","x":[` + manyJSONValues("{}", 1<<20) + `]}}}}`, -1},
		{"responses_many_tools", "/v1/responses", `{"model":"` + routedTestModel + `","stream":true,"input":"hi","tools":[` + manyTools(4<<20) + `]}`, -1},
		{"messages_many_stop_sequences", "/v1/messages", `{"model":"` + routedTestModel + `","max_tokens":16,"stream":true,"stop_sequences":[` + manyJSONValues(`"a"`, 1<<20) + `],"messages":[{"role":"user","content":"hi"}]}`, -1},
		{"messages_claude_code_shape", "/v1/messages", claudeCodeShapedBody(heapTestPromptBytes), -1},
		{"messages_many_cache_blocks", "/v1/messages", `{"model":"` + routedTestModel + `","max_tokens":16,"stream":true,"system":[` + manyJSONValues(`{"type":"text","text":"a","cache_control":{"type":"ephemeral"}}`, 4<<20) + `],"messages":[{"role":"user","content":"hi"}]}`, -1},
	}
}

// manyTools is about size bytes of function tools with distinct names.
func manyTools(size int) string {
	var b strings.Builder
	for i := 0; b.Len() < size; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"type":"function","name":"f` + strconv.Itoa(i) + `","parameters":{}}`)
	}
	return b.String()
}

// claudeCodeShapedBody is about size bytes of a long agent conversation:
// many turns of short text blocks, a cache breakpoint only on the system
// prompt and the last turn, so the cache hints keep little of it.
func claudeCodeShapedBody(size int) string {
	var b strings.Builder
	b.WriteString(`{"model":"` + routedTestModel + `","max_tokens":16,"stream":true,"system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral"}}],"messages":[`)
	turn := strings.Repeat("b", 200)
	for i := 0; b.Len() < size; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		b.WriteString(`{"role":"` + role + `","content":[{"type":"text","text":"` + turn + `"},{"type":"text","text":"` + turn + `"}]},`)
	}
	b.WriteString(`{"role":"user","content":[{"type":"text","text":"last","cache_control":{"type":"ephemeral"}}]}]}`)
	return b.String()
}

// manyJSONValues repeats v, comma-separated, to about size bytes.
func manyJSONValues(v string, size int) string {
	n := max(size/(len(v)+1), 1)
	return strings.TrimSuffix(strings.Repeat(v+",", n), ",")
}

// Before the upstream answers, the heap a request holds above what is left
// once it has ended stays within what it charges to the request-body
// budget: the body and every copy made of it are charged, not only the body.
func TestRoutedPrefillChargesPromptCopies(t *testing.T) {
	for _, tc := range heapTestCases() {
		t.Run(tc.name, func(t *testing.T) {
			h, up := newHeapReleaseHarness(t, true)
			dr := &dropReader{b: []byte(tc.body)}
			req, _ := http.NewRequest(http.MethodPost, h.gw.URL+tc.path, dr)
			req.ContentLength = int64(len(dr.b))
			req.Header.Set("Authorization", "Bearer "+h.key)
			req.Header.Set("Content-Type", "application/json")
			done := make(chan []byte, 1)
			go func() {
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					done <- nil
					return
				}
				b, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				done <- b
			}()
			deadline := time.Now().Add(30 * time.Second)
			for len(up.received()) == 0 {
				select {
				case b := <-done:
					t.Fatalf("request ended before the upstream got it: %.300s", b)
				default:
				}
				if time.Now().After(deadline) {
					t.Fatal("upstream never got the request")
				}
				time.Sleep(5 * time.Millisecond)
			}
			up.clearReceived()
			budget := h.budgetUsed()
			during := heapInUse()
			up.release()
			if b := <-done; b == nil {
				t.Fatal("request failed")
			}
			waitBudgetUsed(t, h, 0, "after the request")
			after := heapInUse()
			held := during - after
			if budget < 2*int64(len(tc.body)) {
				t.Fatalf("prefill charges %d bytes for a %d byte body: its copies are not charged", budget, len(tc.body))
			}
			if held > budget+heapTestSlack {
				t.Fatalf("prefill holds %d MiB but charges %d MiB", held>>20, budget>>20)
			}
			// Cache hints that keep little of a long conversation are not
			// charged for the whole of it.
			if tc.name == "messages_claude_code_shape" && budget > held+held/4+heapTestSlack {
				t.Fatalf("prefill charges %d MiB but holds %d MiB: cache hints charged for more than they keep", budget>>20, held>>20)
			}
			t.Logf("prefill budget=%dMiB held=%dMiB body=%dMiB", budget>>20, held>>20, len(tc.body)>>20)
		})
	}
}

func TestEHBPCommittedStreamHoldsNoPromptCopy(t *testing.T) {
	eh := newEHBPReleaseHarness(t, heapReleaseLimits, 40<<20)
	prompt := strings.Repeat("a", heapTestPromptBytes)
	a := eh.post(prompt)
	defer a.Body.Close()
	br := readFirstEvent(t, a)
	waitBudgetUsed(t, eh.bodyReleaseHarness, 0, "sealed stream open")
	if eh.promptSeen.Load() != 1 {
		t.Fatalf("TEE decrypted the intact prompt %d times, want 1", eh.promptSeen.Load())
	}
	eh.want.Store(nil)
	prompt = ""
	during := heapInUse()
	eh.releaseTEE()
	finishStream(t, br)
	a.Body.Close()
	after := heapInUse()
	if during-after > heapTestSlack {
		t.Fatalf("open sealed stream holds %d MiB more heap than after it ended: a prompt copy is still reachable", (during-after)>>20)
	}
}

// A seller-served stream commits through the same point: it keeps no copy of
// the prompt either (the seller request's payload is an upstreamPayload).
func TestSellerCommittedStreamHoldsNoPromptCopy(t *testing.T) {
	e := newSellerTestEnv(t, heapReleaseLimits)
	e.sellerMode.Store("hold")
	gw := httptest.NewServer(e.h)
	t.Cleanup(gw.Close)
	dr := &dropReader{b: []byte(`{"model":"` + sellerTestModel + `","max_tokens":256,"stream":true,"messages":[{"role":"user","content":"` + strings.Repeat("a", heapTestPromptBytes) + `"}]}`)}
	req, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions", dr)
	req.ContentLength = int64(len(dr.b))
	req.Header.Set("Authorization", "Bearer "+e.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get(sellerSupplierHeader) != "marketplace" {
		t.Fatalf("stream not served by the seller: status %d, supplier %q", resp.StatusCode, resp.Header.Get(sellerSupplierHeader))
	}
	br := readFirstEvent(t, resp)
	e.mu.Lock()
	e.sellerBodies = nil
	e.mu.Unlock()
	during := heapInUse()
	close(e.sellerGate)
	rest, _ := io.ReadAll(br)
	if !bytes.Contains(rest, []byte("[DONE]")) {
		t.Fatalf("stream did not finish: %q", rest)
	}
	resp.Body.Close()
	after := heapInUse()
	if during-after > heapTestSlack {
		t.Fatalf("seller-served open stream holds %d MiB more heap than after it ended: a prompt copy is still reachable", (during-after)>>20)
	}
}

// A pool (coordinator) request is charged for the copies it holds: its body
// and the fields parsed from it, not for an upstream payload it never
// builds (it sends the body itself). Once its stream is committed it is
// released like a routed stream, and keeps no copy of the prompt.
func TestPoolRequestChargeMatchesHeldCopies(t *testing.T) {
	for _, path := range []string{"/v1/chat/completions", "/v1/messages", "/v1/responses"} {
		for _, prefill := range []bool{true, false} {
			t.Run(path+map[bool]string{true: "_prefill", false: "_streaming"}[prefill], func(t *testing.T) {
				gate := make(chan struct{})
				got := make(chan struct{}, 1)
				coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/v1/chat/completions":
						io.Copy(io.Discard, r.Body)
						got <- struct{}{}
						if prefill {
							<-gate
						}
						w.Header().Set("Content-Type", "text/event-stream")
						io.WriteString(w, `data: {"id":"c1","object":"chat.completion.chunk","model":"llama","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"}}]}`+"\n\n")
						w.(http.Flusher).Flush()
						if !prefill {
							<-gate
						}
						io.WriteString(w, `data: {"id":"c1","object":"chat.completion.chunk","model":"llama","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`+"\n\n")
						io.WriteString(w, "data: [DONE]\n\n")
					case "/poolz":
						writeJSON(w, 200, map[string]any{"pool": []any{}})
					case "/v1/models":
						writeJSON(w, 200, map[string]any{"object": "list", "data": []any{}})
					default:
						writeJSON(w, 200, map[string]any{})
					}
				}))
				t.Cleanup(coord.Close)
				up := newHeldStreamUpstream(t, nil)
				var srv *Server
				hnd, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
					testRouterBackendConfig(coord.URL, up.URL)(c)
					heapReleaseLimits(c)
					c.Quotas.AccountDailyTokens = 1 << 40
				}, func(s *Server) { srv = s })
				key := createAccountAndKey(t, store, cfg, "acct_pool_charge")
				gw := httptest.NewServer(hnd)
				t.Cleanup(gw.Close)
				h := bodyReleaseHarness{srv: srv, gw: gw, key: key}
				p := strings.Repeat("a", heapTestPromptBytes)
				var body string
				switch path {
				case "/v1/chat/completions":
					body = `{"model":"llama","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"` + p + `"}]}`
				case "/v1/messages":
					body = `{"model":"llama","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"` + p + `"}]}`
				default:
					body = `{"model":"llama","stream":true,"input":"` + p + `"}`
				}
				dr := &dropReader{b: []byte(body)}
				n := int64(len(body))
				body = ""
				req, _ := http.NewRequest(http.MethodPost, gw.URL+path, dr)
				req.ContentLength = n
				req.Header.Set("Authorization", "Bearer "+key)
				req.Header.Set("Content-Type", "application/json")
				type res struct {
					resp *http.Response
					err  error
				}
				rc := make(chan res, 1)
				go func() { r, e := http.DefaultClient.Do(req); rc <- res{r, e} }()
				var resp *http.Response
				select {
				case <-got:
				case r := <-rc:
					b, _ := io.ReadAll(r.resp.Body)
					t.Fatalf("no coordinator call: %d %s", r.resp.StatusCode, b[:min(len(b), 300)])
				case <-time.After(10 * time.Second):
					t.Fatal("timeout")
				}
				if !prefill {
					r := <-rc
					resp = r.resp
					br := bufio.NewReader(resp.Body)
					line, _ := br.ReadString('\n')
					_ = line
					defer resp.Body.Close()
				}
				time.Sleep(50 * time.Millisecond)
				budget := h.budgetUsed()
				during := heapInUse()
				close(gate)
				if prefill {
					r := <-rc
					resp = r.resp
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				waitBudgetUsed(t, h, 0, "after")
				after := heapInUse()
				held := during - after
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("pool request status %d", resp.StatusCode)
				}
				if held > budget+heapTestSlack {
					t.Fatalf("pool request holds %d MiB but charges %d MiB", held>>20, budget>>20)
				}
				// The charge is the body and the copies the pool path makes:
				// the parsed fields (about one body) and, behind an adapter,
				// its chat body (one more). An upstream payload copy, which
				// only routed and seller requests build, would add one more.
				copies := int64(2)
				if path != "/v1/chat/completions" {
					copies = 3
				}
				if !prefill && budget > 64<<10 {
					t.Fatalf("committed pool stream still charges %d bytes: its body was not released", budget)
				}
				if budget > copies*n+heapTestSlack {
					t.Fatalf("pool request charges %d MiB for a %d MiB body, want at most %dx: charged for a copy it does not make", budget>>20, n>>20, copies)
				}
			})
		}
	}
}

// A routed stream that a full pool spilled over to (Point B) keeps no copy of
// the prompt once committed: the pool request it outlives lets go of its
// payload too.
func TestPointBSpilloverStreamHoldsNoPromptCopy(t *testing.T) {
	var coordChats atomic.Int32
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/chat/completions":
			io.Copy(io.Discard, r.Body)
			coordChats.Add(1)
			w.Header().Set(settlementNoPriorDispatchHeader, "1")
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": map[string]any{"type": "service_unavailable", "code": "no_provider_available", "message": "full"}})
		case "/poolz":
			writeJSON(w, 200, map[string]any{"pool": []any{map[string]any{"provider_id": "p1", "model_id": "zai-org/glm-5.3-flash-uncensored", "available": true, "routing_eligible": true, "slots_free": 1, "slots_total": 1}}})
		case "/v1/models":
			writeJSON(w, 200, map[string]any{"object": "list", "data": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID, Model: req.Model, NormalizedModel: config.NormalizeModelKey(req.Model), Funding: "prepaid", Day: req.Day, BoundCredits: 500})
		default:
			writeJSON(w, 200, map[string]any{"ok": true})
		}
	}))
	t.Cleanup(coord.Close)
	up := newHeldStreamUpstream(t, nil)
	var srv *Server
	hnd, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coord.URL, up.URL)(c)
		heapReleaseLimits(c)
		c.Quotas.AccountDailyTokens = 1 << 40
		c.Retry503.Enabled = false
		c.RouterBackend.Models = append(c.RouterBackend.Models, config.RouterBackendModelConfig{
			ID: "zai-org/glm-5.3-flash-uncensored", UpstreamID: "glm", BaseURL: up.URL, APIKey: "k", AllowSpillover: true,
			MaxOutputTokens: 2048, ContextWindow: 1 << 30,
		})
	}, func(s *Server) { srv = s })
	key := createAccountAndKey(t, store, cfg, "acct_point_b")
	gw := httptest.NewServer(hnd)
	t.Cleanup(gw.Close)
	h := bodyReleaseHarness{srv: srv, gw: gw, key: key}
	held, budget := heldPromptBytes(t, h, up, "/v1/chat/completions", `{"model":"zai-org/glm-5.3-flash-uncensored","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"`+strings.Repeat("a", heapTestPromptBytes)+`"}]}`, heapTestPromptBytes)
	if coordChats.Load() == 0 {
		t.Fatal("the request never tried the pool: not a spillover")
	}
	if held > budget+heapTestSlack {
		t.Fatalf("spillover stream holds %d MiB more heap than after it ended but charges %d bytes: a prompt copy is still reachable", held>>20, budget)
	}
}

// One account's request cannot take the request-body budget from the
// others: fields the adapters drop are not charged, and a request whose
// kept fields would take more than one request may hold is refused with
// 413 instead of admitted because it is alone. Either way a small request
// from another account still gets through.
func TestOneRequestCannotTakeTheBodyBudget(t *testing.T) {
	objs := strings.TrimSuffix(strings.Repeat("{},", (3<<19)/3), ",") // 1.5 MiB of values
	m := routedTestModel
	for _, tc := range []struct {
		name, body string
		status     int
		path       string
	}{
		{"dropped_metadata", `{"model":"` + m + `","stream":true,"input":"hi","metadata":{"x":[` + objs + `]}}`, http.StatusOK, ""},
		{"kept_tool_choice", `{"model":"` + m + `","stream":true,"input":"hi","tools":[{"type":"function","name":"f","parameters":{}}],"tool_choice":{"type":"function","name":"f","x":[` + objs + `]}}`, http.StatusRequestEntityTooLarge, ""},
		// Under one request's bound (48 MiB) but costing more decoded than
		// the largest body the route accepts (4 MiB).
		{"kept_tool_choice_over_body_limit", `{"model":"` + m + `","stream":true,"input":"hi","tools":[{"type":"function","name":"f","parameters":{}}],"tool_choice":{"type":"function","name":"f","x":[` + strings.TrimSuffix(strings.Repeat("{},", (1<<18)/3), ",") + `]}}`, http.StatusRequestEntityTooLarge, ""},
		// /v1/messages keeps stop sequences and the cache-control blocks
		// (its cache hints), each costed decoded: over the body limit.
		{"messages_kept_stop_sequences", `{"model":"` + m + `","max_tokens":16,"stream":true,"stop_sequences":[` + manyJSONValues(`"a"`, 256<<10) + `],"messages":[{"role":"user","content":"hi"}]}`, http.StatusRequestEntityTooLarge, "/v1/messages"},
		{"messages_kept_cache_hints", `{"model":"` + m + `","max_tokens":16,"stream":true,"system":[` + manyJSONValues(`{"type":"text","text":"a","cache_control":{"type":"ephemeral"}}`, 512<<10) + `],"messages":[{"role":"user","content":"hi"}]}`, http.StatusRequestEntityTooLarge, "/v1/messages"},
		{"kept_text_format", `{"model":"` + m + `","stream":true,"input":"hi","text":{"format":{"type":"json_schema","name":"x","schema":{"type":"object","x":[` + objs + `]}}}}`, http.StatusRequestEntityTooLarge, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := newHeldStreamUpstream(t, nil)
			coord, _, _, _ := newAdaptiveTestCoordServer(t)
			var srv *Server
			hnd, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
				testRouterBackendConfig(coord.URL, up.URL)(c)
				// One request may hold max(96/2, 4*4) = 48 MiB.
				c.Limits.RequestBodyBytes = 4 << 20
				c.Limits.InflightRequestBodyBytes = 96 << 20
			}, func(s *Server) { srv = s })
			keyA := createAccountAndKey(t, store, cfg, "acct_large")
			keyB := createAccountAndKey(t, store, cfg, "acct_small")
			gw := httptest.NewServer(hnd)
			t.Cleanup(gw.Close)
			h := bodyReleaseHarness{srv: srv, gw: gw, key: keyA}
			path := tc.path
			if path == "" {
				path = "/v1/responses"
			}
			a := postBearerJSON(t, gw.URL+path, keyA, tc.body)
			defer a.Body.Close()
			if a.StatusCode != tc.status {
				b, _ := io.ReadAll(io.LimitReader(a.Body, 300))
				t.Fatalf("large request status %d, want %d: %s", a.StatusCode, tc.status, b)
			}
			if tc.status == http.StatusOK {
				readFirstEvent(t, a)
				// That event may come before the commit, see heldPromptBytes.
				for deadline := time.Now().Add(5 * time.Second); h.budgetUsed() > 1<<20; time.Sleep(5 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatalf("committed stream keeps %d bytes charged for fields the adapter dropped", h.budgetUsed())
					}
				}
			} else {
				waitBudgetUsed(t, h, 0, "after a refused request")
			}
			b := postBearerJSON(t, gw.URL+"/v1/chat/completions", keyB, `{"model":"`+m+`","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hello"}]}`)
			defer b.Body.Close()
			if b.StatusCode != http.StatusOK {
				msg, _ := io.ReadAll(io.LimitReader(b.Body, 300))
				t.Fatalf("other account's small request: status %d %s", b.StatusCode, msg)
			}
		})
	}
}

func postBearerJSON(t *testing.T, url, key, body string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// A failover onto a target with another upstream id builds that target's
// own payload while the primary's stays live: before the target answers,
// the heap the request holds stays within its charge.
func TestRoutedFailoverRebuildIsCharged(t *testing.T) {
	first := newHeldStreamUpstream(t, func(int) int { return http.StatusBadGateway })
	second := newHeldStreamUpstream(t, nil)
	second.holdFirst = true
	coord, _, _, _ := newAdaptiveTestCoordServer(t)
	var srv *Server
	hnd, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coord.URL, first.URL)(c)
		heapReleaseLimits(c)
		m := &c.RouterBackend.Models[0]
		m.Upstreams = []config.RouterBackendUpstreamConfig{
			{BaseURL: first.URL, APIKey: "k", UpstreamID: m.UpstreamID},
			{BaseURL: second.URL, APIKey: "k", UpstreamID: m.UpstreamID + "-other"},
		}
	}, func(s *Server) { srv = s })
	key := createAccountAndKey(t, store, cfg, "acct_failover_rebuild")
	gw := httptest.NewServer(hnd)
	t.Cleanup(gw.Close)
	h := bodyReleaseHarness{srv: srv, gw: gw, key: key}
	body := routedTestBody(true, strings.Repeat("a", heapTestPromptBytes))
	dr := &dropReader{b: []byte(body)}
	body = ""
	req, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions", dr)
	req.ContentLength = int64(len(dr.b))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	done := make(chan []byte, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- nil
			return
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		done <- b
	}()
	deadline := time.Now().Add(30 * time.Second)
	for len(second.received()) == 0 {
		select {
		case b := <-done:
			t.Fatalf("request ended before the failover target got it: %.300s", b)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("failover target never got the request")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(first.received()) == 0 {
		t.Fatal("the primary was never tried: not a failover")
	}
	first.clearReceived()
	second.clearReceived()
	budget := h.budgetUsed()
	during := heapInUse()
	second.release()
	if b := <-done; b == nil {
		t.Fatal("request failed")
	}
	waitBudgetUsed(t, h, 0, "after the request")
	held := during - heapInUse()
	if held > budget+heapTestSlack {
		t.Fatalf("failover prefill holds %d MiB but charges %d MiB: the rebuilt payload is not charged", held>>20, budget>>20)
	}
}
