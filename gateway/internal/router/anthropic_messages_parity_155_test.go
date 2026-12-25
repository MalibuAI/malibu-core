package router

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func newRoutedParityTestHarness(t *testing.T, models []config.RouterBackendModelConfig, upstreamHandler http.HandlerFunc) (http.Handler, string, func() []routedBillingCloseRequest) {
	t.Helper()
	var (
		closedMu sync.Mutex
		closed   []routedBillingCloseRequest
	)
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 1000,
				PromptCacheWritePPM: testCacheWritePPM(req),
			})
		case routedBillingClosePath:
			var req routedBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			closedMu.Lock()
			closed = append(closed, req)
			closedMu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"settled": true, "charged_credits": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(coordSrv.Close)

	upstreamSrv := httptest.NewServer(upstreamHandler)
	t.Cleanup(upstreamSrv.Close)

	for i := range models {
		models[i].BaseURL = upstreamSrv.URL
		models[i].APIKey = "sk-test-upstream"
		if models[i].MaxOutputTokens == 0 {
			models[i].MaxOutputTokens = 4096
		}
	}

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Settlement.JournalRecoveryGraceSeconds = 10
		c.Features.AnthropicMessagesEnabled = true
		c.Features.ResponsesAPIEnabled = true
		c.RouterBackend = config.RouterBackendConfig{
			Enabled:                 true,
			BaseURL:                 upstreamSrv.URL,
			APIKey:                  "sk-test-upstream",
			TimeoutSeconds:          10,
			MaxConcurrency:          8,
			PerModelConcurrency:     4,
			CacheKeySecret:          "router-cache-secret-155",
			BreakerFailureThreshold: 10,
			BreakerCooldownSeconds:  30,
			Models:                  models,
		}
	})
	key := createAccountAndKey(t, store, cfg, "acct_parity_155")
	getClosed := func() []routedBillingCloseRequest {
		closedMu.Lock()
		defer closedMu.Unlock()
		out := make([]routedBillingCloseRequest, len(closed))
		copy(out, closed)
		return out
	}
	return h, key, getClosed
}

// MalibuAI/malibu-core#155 Req 1: cache_control preservation for native Claude
// routes, clean stripping for OpenAI-compatible routes, and accurate
// cache_creation_input_tokens + cache_read_input_tokens reporting in both
// non-streaming and streaming (message_start + message_delta) responses.
func TestAnthropicMessagesParity155_CacheControlAndUsage(t *testing.T) {
	var (
		mu             sync.Mutex
		capturedBodies []map[string]any
		streamMode     atomic.Bool
	)
	models := []config.RouterBackendModelConfig{
		{ID: "anthropic/claude-sonnet-4-5", UpstreamID: "anthropic/claude-sonnet-4-5", Tools: true, Reasoning: true, ContextWindow: 200000},
		{ID: "deepseek/deepseek-v4.1-flash-uncensored", UpstreamID: "deepseek/deepseek-v4.1-flash-uncensored", Tools: true, Reasoning: true, ContextWindow: 128000},
	}
	h, key, _ := newRoutedParityTestHarness(t, models, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		capturedBodies = append(capturedBodies, body)
		mu.Unlock()

		if streamMode.Load() {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			flusher, _ := w.(http.Flusher)
			chunks := []string{
				`data: {"id":"chatcmpl_cc_s","model":"anthropic/claude-sonnet-4-5","usage":{"prompt_tokens":1000,"completion_tokens":0,"total_tokens":1000,"cache_creation_input_tokens":300,"cache_read_input_tokens":500},"choices":[{"index":0,"delta":{"role":"assistant","content":"cached "},"finish_reason":null}]}`,
				`data: {"id":"chatcmpl_cc_s","model":"anthropic/claude-sonnet-4-5","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}`,
				`data: {"id":"chatcmpl_cc_s","model":"anthropic/claude-sonnet-4-5","choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":25,"total_tokens":1025,"cache_creation_input_tokens":300,"cache_read_input_tokens":500}}`,
				`data: [DONE]`,
			}
			for _, c := range chunks {
				_, _ = io.WriteString(w, c+"\n\n")
				if flusher != nil {
					flusher.Flush()
				}
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"chatcmpl_cc_ns",
			"object":"chat.completion",
			"model":"anthropic/claude-sonnet-4-5",
			"usage":{"prompt_tokens":1000,"completion_tokens":40,"total_tokens":1040,"cache_creation_input_tokens":300,"cache_read_input_tokens":500},
			"choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]
		}`))
	})

	reqBodyFor := func(model string, stream bool) string {
		streamVal := "false"
		if stream {
			streamVal = "true"
		}
		return `{
			"model":"` + model + `",
			"max_tokens":128,
			"stream":` + streamVal + `,
			"system":[
				{"type":"text","text":"You are Claude Code.","cache_control":{"type":"ephemeral","ttl":"1h"}},
				{"type":"text","text":" Be concise."}
			],
			"tools":[
				{"name":"read_file","description":"Read file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}},"cache_control":{"type":"ephemeral"}}
			],
			"messages":[
				{"role":"user","content":[{"type":"text","text":"Inspect main.go","cache_control":{"type":"ephemeral"}}]}
			]
		}`
	}

	// 1. Native Claude route non-streaming: preserves cache_control & surfaces cache_creation + cache_read usage.
	streamMode.Store(false)
	recClaude := postAnthropicMessages(t, h, "", reqBodyFor("anthropic/claude-sonnet-4-5", false), map[string]string{"X-Api-Key": key})
	if recClaude.Code != http.StatusOK {
		t.Fatalf("claude non-stream status=%d body=%s", recClaude.Code, recClaude.Body.String())
	}
	var nsResp struct {
		Usage map[string]float64 `json:"usage"`
	}
	if err := json.Unmarshal(recClaude.Body.Bytes(), &nsResp); err != nil {
		t.Fatalf("decode claude non-stream: %v", err)
	}
	if nsResp.Usage["input_tokens"] != 200 || nsResp.Usage["cache_creation_input_tokens"] != 300 || nsResp.Usage["cache_read_input_tokens"] != 500 || nsResp.Usage["output_tokens"] != 40 {
		t.Fatalf("claude non-stream usage=%v want input=200 cache_creation=300 cache_read=500 output=40", nsResp.Usage)
	}

	// 2. Native Claude route streaming: surfaces cache_creation + cache_read in message_start and message_delta.
	streamMode.Store(true)
	recClaudeStream := postAnthropicMessages(t, h, "", reqBodyFor("anthropic/claude-sonnet-4-5", true), map[string]string{"X-Api-Key": key})
	if recClaudeStream.Code != http.StatusOK {
		t.Fatalf("claude stream status=%d body=%s", recClaudeStream.Code, recClaudeStream.Body.String())
	}
	msgStart := anthropicStreamPayloadForEvent(t, recClaudeStream.Body.String(), "message_start")
	startMsg := msgStart["message"].(map[string]any)
	startUsage := startMsg["usage"].(map[string]any)
	if startUsage["input_tokens"] != float64(200) || startUsage["cache_creation_input_tokens"] != float64(300) || startUsage["cache_read_input_tokens"] != float64(500) {
		t.Fatalf("message_start usage=%v want input=200 cache_creation=300 cache_read=500", startUsage)
	}
	msgDelta := anthropicStreamPayloadForEvent(t, recClaudeStream.Body.String(), "message_delta")
	deltaUsage := msgDelta["usage"].(map[string]any)
	if deltaUsage["input_tokens"] != float64(200) || deltaUsage["cache_creation_input_tokens"] != float64(300) || deltaUsage["cache_read_input_tokens"] != float64(500) || deltaUsage["output_tokens"] != float64(25) {
		t.Fatalf("message_delta usage=%v want input=200 cache_creation=300 cache_read=500 output=25", deltaUsage)
	}

	// 3. OpenAI-compatible non-Claude route: strips cache_control cleanly without dropping text.
	streamMode.Store(false)
	recDS := postAnthropicMessages(t, h, "", reqBodyFor("deepseek/deepseek-v4.1-flash-uncensored", false), map[string]string{"X-Api-Key": key})
	if recDS.Code != http.StatusOK {
		t.Fatalf("deepseek non-stream status=%d body=%s", recDS.Code, recDS.Body.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(capturedBodies) != 3 {
		t.Fatalf("captured %d upstream bodies, want 3", len(capturedBodies))
	}
	claudeJSON := mustJSON(t, capturedBodies[0])
	if !strings.Contains(claudeJSON, `"cache_control"`) {
		t.Fatalf("claude upstream body must preserve cache_control markers: %s", claudeJSON)
	}
	// Breakpoints use the upstream default TTL: a buyer "1h" is not forwarded.
	if strings.Contains(claudeJSON, `"ttl"`) {
		t.Fatalf("claude upstream body must not forward cache_control ttl: %s", claudeJSON)
	}
	// Per-credential isolation: the first system block is the cache-scope salt.
	if !strings.Contains(claudeJSON, `"messages":[{"content":[{"text":"[cache scope `) {
		t.Fatalf("claude upstream body must lead with the per-credential cache salt: %s", claudeJSON)
	}
	dsJSON := mustJSON(t, capturedBodies[2])
	if strings.Contains(dsJSON, `"cache_control"`) {
		t.Fatalf("non-claude upstream body must strip cache_control: %s", dsJSON)
	}
	if !strings.Contains(dsJSON, "You are Claude Code. Be concise.") || !strings.Contains(dsJSON, "Inspect main.go") {
		t.Fatalf("non-claude upstream body dropped message text: %s", dsJSON)
	}

	// 4. Invalid cache_control rejected before billing.
	badRec := postAnthropicMessages(t, h, "", `{"model":"anthropic/claude-sonnet-4-5","max_tokens":16,"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"invalid"}}]}]}`, map[string]string{"X-Api-Key": key})
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("invalid cache_control status=%d want 400 body=%s", badRec.Code, badRec.Body.String())
	}
}

// MalibuAI/malibu-core#155 Reqs 2 & 3: Multi-turn Claude Code session with
// thinking + signature + redacted_thinking + parallel tool_use (including empty
// {} input) + multi-tool_result (including is_error) across Claude and GLM.
func TestAnthropicMessagesParity155_ThinkingSignatureMultiTurnToolLoop(t *testing.T) {
	var (
		mu             sync.Mutex
		capturedBodies []map[string]any
		turn           atomic.Int32
	)
	models := []config.RouterBackendModelConfig{
		{ID: "anthropic/claude-sonnet-4-5", UpstreamID: "anthropic/claude-sonnet-4-5", Tools: true, Reasoning: true, ContextWindow: 200000},
		{ID: "z-ai/glm-5.3", UpstreamID: "z-ai/glm-5.3", Tools: true, Reasoning: true, ContextWindow: 128000},
	}
	h, key, _ := newRoutedParityTestHarness(t, models, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		capturedBodies = append(capturedBodies, body)
		mu.Unlock()

		if turn.Load() == 1 {
			// Turn 1 streaming: thinking with signature + redacted_thinking + 2 parallel tool_use (second has empty {}).
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			flusher, _ := w.(http.Flusher)
			frames := []string{
				`data: {"id":"chatcmpl_t1","model":"anthropic/claude-sonnet-4-5","choices":[{"index":0,"delta":{"role":"assistant","reasoning_details":[{"type":"reasoning.text","text":"Inspecting repo."}]},"finish_reason":null}]}`,
				`data: {"id":"chatcmpl_t1","model":"anthropic/claude-sonnet-4-5","choices":[{"index":0,"delta":{"reasoning_details":[{"type":"reasoning.text","signature":"sig_turn1_verified"}]},"finish_reason":null}]}`,
				`data: {"id":"chatcmpl_t1","model":"anthropic/claude-sonnet-4-5","choices":[{"index":0,"delta":{"reasoning_details":[{"type":"reasoning.encrypted","data":"enc_blob_turn1"}]},"finish_reason":null}]}`,
				`data: {"id":"chatcmpl_t1","model":"anthropic/claude-sonnet-4-5","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"toolu_read_1","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"main.go\"}"}}]},"finish_reason":null}]}`,
				`data: {"id":"chatcmpl_t1","model":"anthropic/claude-sonnet-4-5","choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"id":"toolu_pwd_2","type":"function","function":{"name":"pwd","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`,
				`data: {"id":"chatcmpl_t1","model":"anthropic/claude-sonnet-4-5","choices":[],"usage":{"prompt_tokens":120,"completion_tokens":35,"total_tokens":155}}`,
				`data: [DONE]`,
			}
			for _, f := range frames {
				_, _ = io.WriteString(w, f+"\n\n")
				if flusher != nil {
					flusher.Flush()
				}
			}
			return
		}
		// Turn 2 non-streaming response.
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"id":"chatcmpl_t2",
			"object":"chat.completion",
			"model":"anthropic/claude-sonnet-4-5",
			"usage":{"prompt_tokens":220,"completion_tokens":20,"total_tokens":240},
			"choices":[{"index":0,"message":{"role":"assistant","content":"Fixed.","thinking_blocks":[{"type":"thinking","thinking":"Verified error.","signature":"sig_turn2"}]},"finish_reason":"stop"}]
		}`))
	})

	// Turn 1: streaming with thinking enabled.
	turn.Store(1)
	rec1 := postAnthropicMessages(t, h, "", `{
		"model":"anthropic/claude-sonnet-4-5",
		"max_tokens":256,
		"stream":true,
		"thinking":{"type":"enabled","budget_tokens":2048},
		"tools":[
			{"name":"read_file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}},
			{"name":"pwd","input_schema":{"type":"object"}}
		],
		"messages":[{"role":"user","content":"Check main.go and cwd"}]
	}`, map[string]string{"X-Api-Key": key})
	if rec1.Code != http.StatusOK {
		t.Fatalf("turn 1 status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	sse1 := rec1.Body.String()
	for _, want := range []string{
		`"index":0`,
		`"type":"thinking"`,
		`"thinking":"Inspecting repo."`,
		`"signature":"sig_turn1_verified"`,
		`"index":1`,
		`"type":"redacted_thinking"`,
		`"data":"enc_blob_turn1"`,
		`"index":2`,
		`"id":"toolu_read_1"`,
		`"index":3`,
		`"id":"toolu_pwd_2"`,
		`"stop_reason":"tool_use"`,
	} {
		if !strings.Contains(sse1, want) {
			t.Fatalf("turn 1 SSE missing %q:\n%s", want, sse1)
		}
	}

	// Turn 2: multi-turn echo with thinking + signature + redacted_thinking + parallel tool_use + parallel tool_result (including is_error).
	turn.Store(2)
	turn2Body := func(model string) string {
		return `{
			"model":"` + model + `",
			"max_tokens":256,
			"thinking":{"type":"enabled","budget_tokens":2048},
			"tools":[
				{"name":"read_file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}},
				{"name":"pwd","input_schema":{"type":"object"}}
			],
			"messages":[
				{"role":"user","content":"Check main.go and cwd"},
				{"role":"assistant","content":[
					{"type":"thinking","thinking":"Inspecting repo.","signature":"sig_turn1_verified"},
					{"type":"redacted_thinking","data":"enc_blob_turn1"},
					{"type":"tool_use","id":"toolu_read_1","name":"read_file","input":{"path":"main.go"}},
					{"type":"tool_use","id":"toolu_pwd_2","name":"pwd","input":{}}
				]},
				{"role":"user","content":[
					{"type":"tool_result","tool_use_id":"toolu_read_1","is_error":true,"content":"ENOENT"},
					{"type":"tool_result","tool_use_id":"toolu_pwd_2","content":"/workspace"},
					{"type":"text","text":"Please continue."}
				]}
			]
		}`
	}

	// 2a. On Claude route: signatures & redacted_thinking preserved in thinking_blocks.
	rec2Claude := postAnthropicMessages(t, h, "", turn2Body("anthropic/claude-sonnet-4-5"), map[string]string{"X-Api-Key": key})
	if rec2Claude.Code != http.StatusOK {
		t.Fatalf("turn 2 claude status=%d body=%s", rec2Claude.Code, rec2Claude.Body.String())
	}
	var t2Out struct {
		Content []map[string]any `json:"content"`
	}
	if err := json.Unmarshal(rec2Claude.Body.Bytes(), &t2Out); err != nil {
		t.Fatalf("decode turn 2: %v", err)
	}
	if len(t2Out.Content) != 2 || t2Out.Content[0]["type"] != "thinking" || t2Out.Content[0]["signature"] != "sig_turn2" || t2Out.Content[1]["text"] != "Fixed." {
		t.Fatalf("turn 2 content=%v want thinking(sig_turn2) + text(Fixed.)", t2Out.Content)
	}

	// 2b. On GLM route: reasoning_content preserved, redacted_thinking opaque data NOT leaked, parallel tools + tool_results preserved.
	rec2GLM := postAnthropicMessages(t, h, "", turn2Body("z-ai/glm-5.3"), map[string]string{"X-Api-Key": key})
	if rec2GLM.Code != http.StatusOK {
		t.Fatalf("turn 2 glm status=%d body=%s", rec2GLM.Code, rec2GLM.Body.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(capturedBodies) != 3 {
		t.Fatalf("captured %d upstream bodies, want 3", len(capturedBodies))
	}
	assertPairedParallelTools := func(label string, body map[string]any) {
		t.Helper()
		msgs, _ := body["messages"].([]any)
		if len(msgs) != 5 {
			t.Fatalf("%s: expected 5 chat messages (user, assistant, tool, tool, user), got %d: %s", label, len(msgs), mustJSON(t, body))
		}
		asst := msgs[1].(map[string]any)
		tcs := asst["tool_calls"].([]any)
		if len(tcs) != 2 {
			t.Fatalf("%s: expected 2 parallel tool_calls, got %d", label, len(tcs))
		}
		tc0 := tcs[0].(map[string]any)
		tc1 := tcs[1].(map[string]any)
		id0, _ := tc0["id"].(string)
		id1, _ := tc1["id"].(string)
		if id0 == "" || id1 == "" || id0 == id1 {
			t.Fatalf("%s: invalid parallel tool_call ids: %q, %q", label, id0, id1)
		}
		if fn1 := tc1["function"].(map[string]any); fn1["name"] != "pwd" || fn1["arguments"] != "{}" {
			t.Fatalf("%s: empty-input parallel tool_call corrupted: %v", label, fn1)
		}
		tool0 := msgs[2].(map[string]any)
		tool1 := msgs[3].(map[string]any)
		if tool0["role"] != "tool" || tool0["tool_call_id"] != id0 || tool0["content"] != "Tool error: ENOENT" {
			t.Fatalf("%s: tool_result[0] mismatch: %v (want id=%s)", label, tool0, id0)
		}
		if tool1["role"] != "tool" || tool1["tool_call_id"] != id1 || tool1["content"] != "/workspace" {
			t.Fatalf("%s: tool_result[1] mismatch: %v (want id=%s)", label, tool1, id1)
		}
	}
	assertPairedParallelTools("claude", capturedBodies[1])
	assertPairedParallelTools("glm", capturedBodies[2])

	claudeTurn2JSON := mustJSON(t, capturedBodies[1])
	for _, want := range []string{`"thinking_blocks"`, `"sig_turn1_verified"`, `"enc_blob_turn1"`, `"Please continue."`} {
		if !strings.Contains(claudeTurn2JSON, want) {
			t.Fatalf("claude turn 2 upstream missing %q: %s", want, claudeTurn2JSON)
		}
	}
	glmTurn2JSON := mustJSON(t, capturedBodies[2])
	if strings.Contains(glmTurn2JSON, "enc_blob_turn1") || strings.Contains(glmTurn2JSON, "thinking_blocks") {
		t.Fatalf("non-claude turn 2 upstream must not receive redacted_thinking or thinking_blocks: %s", glmTurn2JSON)
	}
	if !strings.Contains(glmTurn2JSON, `"reasoning_content":"Inspecting repo."`) {
		t.Fatalf("glm turn 2 upstream missing reasoning_content: %s", glmTurn2JSON)
	}
}

// MalibuAI/malibu-core#155 Req 3: tool_choice parity (auto, any, none, named tool).
func TestAnthropicMessagesParity155_ToolChoiceParity(t *testing.T) {
	cases := []struct {
		name           string
		toolChoiceJSON string
		wantChatChoice any
		wantParallel   *bool
		wantGuaranteed bool
	}{
		{"auto", `{"type":"auto"}`, "auto", nil, false},
		{"any", `{"type":"any"}`, "required", nil, true},
		{"none", `{"type":"none"}`, "none", nil, false},
		{"named_tool_disable_parallel", `{"type":"tool","name":"exec","disable_parallel_tool_use":true}`, map[string]any{"type": "function", "function": map[string]any{"name": "exec"}}, func() *bool { b := false; return &b }(), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			adapter := newAnthropicMessagesAdapter(httptest.NewRecorder(), "req_tc_"+tc.name, nil)
			reqBody := `{"model":"z-ai/glm-5.3","max_tokens":64,"tools":[{"name":"exec","input_schema":{"type":"object"}}],"tool_choice":` + tc.toolChoiceJSON + `,"messages":[{"role":"user","content":"run"}]}`
			translated, tErr := adapter.translateRequest(nil, []byte(reqBody))
			if tErr != nil {
				t.Fatalf("translateRequest error: %v", tErr)
			}
			if adapter.guaranteedToolSelection != tc.wantGuaranteed {
				t.Fatalf("guaranteedToolSelection=%v want %v", adapter.guaranteedToolSelection, tc.wantGuaranteed)
			}
			var got map[string]any
			if err := json.Unmarshal(translated, &got); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if mustJSON(t, got["tool_choice"]) != mustJSON(t, tc.wantChatChoice) {
				t.Fatalf("tool_choice=%v want %v", got["tool_choice"], tc.wantChatChoice)
			}
			if tc.wantParallel != nil {
				if got["parallel_tool_calls"] != *tc.wantParallel {
					t.Fatalf("parallel_tool_calls=%v want %v", got["parallel_tool_calls"], *tc.wantParallel)
				}
			}
		})
	}
}

// MalibuAI/malibu-core#155 Req 4: POST /v1/messages/count_tokens compatibility.
func TestCountTokens_AnthropicParity155(t *testing.T) {
	var upstreamHits atomic.Int32
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = "http://coordinator.test"
		c.Features.AnthropicMessagesEnabled = true
		c.Limits.RequestBodyBytes = 4096
	}, WithHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		upstreamHits.Add(1)
		return responseWithBody(http.StatusInternalServerError, nil, "should never dispatch"), nil
	})}))
	key := createAccountAndKey(t, store, cfg, "acct_count_tokens_155")

	postCount := func(body string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Unauthenticated -> 401 Anthropic error.
	recUnauth := postCount(`{"model":"anthropic/claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}]}`, nil)
	if recUnauth.Code != http.StatusUnauthorized || !strings.Contains(recUnauth.Body.String(), `"type":"error"`) {
		t.Fatalf("unauth status=%d body=%s", recUnauth.Code, recUnauth.Body.String())
	}

	// 2. X-Demo-Token rejected -> 401 Anthropic error.
	recDemo := postCount(`{"model":"anthropic/claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}]}`, map[string]string{"X-Demo-Token": "demo-tok"})
	if recDemo.Code != http.StatusUnauthorized || !strings.Contains(recDemo.Body.String(), `"invalid_demo_token"`) {
		t.Fatalf("demo status=%d body=%s", recDemo.Code, recDemo.Body.String())
	}

	// 3. Oversized body -> 413 Anthropic error.
	bigBody := `{"model":"anthropic/claude-sonnet-4-5","messages":[{"role":"user","content":"` + strings.Repeat("a", 5000) + `"}]}`
	recBig := postCount(bigBody, map[string]string{"X-Api-Key": key})
	if recBig.Code != http.StatusRequestEntityTooLarge || !strings.Contains(recBig.Body.String(), `"request_too_large"`) {
		t.Fatalf("oversized status=%d body=%s", recBig.Code, recBig.Body.String())
	}

	// 4. Deterministic count without max_tokens, increasing with system + tools + thinking + redacted_thinking.
	smallBody := `{"model":"anthropic/claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}]}`
	recSmall1 := postCount(smallBody, map[string]string{"X-Api-Key": key})
	recSmall2 := postCount(smallBody, map[string]string{"Authorization": "Bearer " + key})
	if recSmall1.Code != http.StatusOK || recSmall2.Code != http.StatusOK {
		t.Fatalf("small status=%d/%d body=%s", recSmall1.Code, recSmall2.Code, recSmall1.Body.String())
	}
	var outSmall1, outSmall2 struct {
		InputTokens int64 `json:"input_tokens"`
	}
	_ = json.Unmarshal(recSmall1.Body.Bytes(), &outSmall1)
	_ = json.Unmarshal(recSmall2.Body.Bytes(), &outSmall2)
	if outSmall1.InputTokens <= 0 || outSmall1.InputTokens != outSmall2.InputTokens {
		t.Fatalf("expected deterministic positive input_tokens, got %d vs %d", outSmall1.InputTokens, outSmall2.InputTokens)
	}

	richBody := `{
		"model":"anthropic/claude-sonnet-4-5",
		"system":[{"type":"text","text":"You are Claude Code, a software engineering agent.","cache_control":{"type":"ephemeral"}}],
		"thinking":{"type":"enabled","budget_tokens":4096},
		"tools":[{"name":"bash","description":"Execute shell commands","input_schema":{"type":"object","properties":{"command":{"type":"string"}}}}],
		"messages":[
			{"role":"user","content":"Run tests"},
			{"role":"assistant","content":[
				{"type":"thinking","thinking":"I should run go test on the router package.","signature":"sig_1"},
				{"type":"redacted_thinking","data":"` + strings.Repeat("R", 120) + `"},
				{"type":"tool_use","id":"toolu_1","name":"bash","input":{"command":"go test ./..."}}
			]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"PASS"}]}
		]
	}`
	recRich := postCount(richBody, map[string]string{"X-Api-Key": key})
	if recRich.Code != http.StatusOK {
		t.Fatalf("rich status=%d body=%s", recRich.Code, recRich.Body.String())
	}
	var outRich struct {
		InputTokens int64 `json:"input_tokens"`
	}
	_ = json.Unmarshal(recRich.Body.Bytes(), &outRich)
	if outRich.InputTokens <= outSmall1.InputTokens {
		t.Fatalf("rich input_tokens=%d should exceed small input_tokens=%d", outRich.InputTokens, outSmall1.InputTokens)
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("count_tokens must not dispatch upstream or billing, got %d hits", upstreamHits.Load())
	}

	// 5. Feature-gated: 404 when AnthropicMessagesEnabled is false.
	hOff, storeOff, _, cfgOff := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = "http://coordinator.test"
		c.Features.AnthropicMessagesEnabled = false
	})
	keyOff := createAccountAndKey(t, storeOff, cfgOff, "acct_count_tokens_off")
	reqOff := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(smallBody))
	reqOff.Header.Set("Content-Type", "application/json")
	reqOff.Header.Set("X-Api-Key", keyOff)
	recOff := httptest.NewRecorder()
	hOff.ServeHTTP(recOff, reqOff)
	if recOff.Code != http.StatusNotFound {
		t.Fatalf("disabled count_tokens expected 404, got %d body=%s", recOff.Code, recOff.Body.String())
	}
}

// MalibuAI/malibu-core#155 Req 5a & 5b: Routed streaming emits Anthropic
// `event: ping` keepalives during long pauses and maps mid-stream failures into
// valid Anthropic SSE `event: error` frames.
func TestAnthropicMessagesParity155_RoutedStreamPingAndMidStreamError(t *testing.T) {
	prev := wholesaleKeepaliveInterval
	wholesaleKeepaliveInterval = 35 * time.Millisecond
	t.Cleanup(func() { wholesaleKeepaliveInterval = prev })

	var mode atomic.Value
	mode.Store("slow_ping")
	models := []config.RouterBackendModelConfig{
		{ID: "anthropic/claude-sonnet-4-5", UpstreamID: "anthropic/claude-sonnet-4-5", Tools: true, Reasoning: true, ContextWindow: 200000},
	}
	h, key, _ := newRoutedParityTestHarness(t, models, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		flusher, _ := w.(http.Flusher)
		switch mode.Load().(string) {
		case "slow_ping":
			_, _ = io.WriteString(w, `data: {"id":"chatcmpl_ping","model":"anthropic/claude-sonnet-4-5","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"thinking..."}}]}`+"\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(120 * time.Millisecond)
			_, _ = io.WriteString(w, `data: {"id":"chatcmpl_ping","model":"anthropic/claude-sonnet-4-5","choices":[{"index":0,"delta":{"content":"done"},"finish_reason":"stop"}]}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"id":"chatcmpl_ping","model":"anthropic/claude-sonnet-4-5","choices":[],"usage":{"prompt_tokens":20,"completion_tokens":5,"total_tokens":25}}`+"\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			if flusher != nil {
				flusher.Flush()
			}
		case "mid_stream_error":
			_, _ = io.WriteString(w, `data: {"id":"chatcmpl_err","model":"anthropic/claude-sonnet-4-5","choices":[{"index":0,"delta":{"role":"assistant","content":"partial"}}]}`+"\n\n")
			if flusher != nil {
				flusher.Flush()
			}
			// Upstream disconnects without [DONE].
		}
	})

	// 1. Long thinking pause emits valid Anthropic SSE ping keepalives.
	recPing := postAnthropicMessages(t, h, "", `{"model":"anthropic/claude-sonnet-4-5","max_tokens":64,"stream":true,"thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"solve"}]}`, map[string]string{"X-Api-Key": key})
	if recPing.Code != http.StatusOK {
		t.Fatalf("slow_ping status=%d body=%s", recPing.Code, recPing.Body.String())
	}
	pingBody := recPing.Body.String()
	if !strings.Contains(pingBody, "event: ping\ndata: {\"type\":\"ping\"}\n\n") {
		t.Fatalf("expected Anthropic SSE ping keepalive during routed thinking pause:\n%s", pingBody)
	}
	if !strings.Contains(pingBody, "event: message_stop") {
		t.Fatalf("expected clean message_stop after ping:\n%s", pingBody)
	}

	// 2. Mid-stream upstream disconnect maps cleanly to Anthropic SSE `event: error`.
	mode.Store("mid_stream_error")
	recErr := postAnthropicMessages(t, h, "", `{"model":"anthropic/claude-sonnet-4-5","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, map[string]string{"X-Api-Key": key})
	if recErr.Code != http.StatusOK {
		t.Fatalf("mid_stream_error status=%d body=%s", recErr.Code, recErr.Body.String())
	}
	errPayload := anthropicStreamPayloadForEvent(t, recErr.Body.String(), "error")
	errObj, _ := errPayload["error"].(map[string]any)
	if errPayload["type"] != "error" || errObj["code"] != "routed_backend_unavailable" || errObj["type"] != "overloaded_error" {
		t.Fatalf("unexpected mid-stream Anthropic SSE error frame: %v\nraw:\n%s", errPayload, recErr.Body.String())
	}
}

// MalibuAI/malibu-core#155 Req 5c: Zero-charge refund guard (UseBound=false)
// when an upstream stream aborts or terminates with zero tokens and zero
// emitted content blocks before first content delivery.
func TestAnthropicMessagesParity155_ZeroChargeEmptyStreamRefund(t *testing.T) {
	var mode atomic.Value
	models := []config.RouterBackendModelConfig{
		{ID: "anthropic/claude-sonnet-4-5", UpstreamID: "anthropic/claude-sonnet-4-5", Tools: true, Reasoning: true, ContextWindow: 200000},
	}
	h, key, getClosed := newRoutedParityTestHarness(t, models, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		flusher, _ := w.(http.Flusher)
		switch mode.Load().(string) {
		case "empty_finish_then_drop":
			_, _ = io.WriteString(w, `data: {"id":"chatcmpl_e1","model":"anthropic/claude-sonnet-4-5","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n")
		case "empty_finish_then_done":
			_, _ = io.WriteString(w, `data: {"id":"chatcmpl_e2","model":"anthropic/claude-sonnet-4-5","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`+"\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case "hidden_reasoning_then_drop":
			_, _ = io.WriteString(w, `data: {"id":"chatcmpl_e3","model":"anthropic/claude-sonnet-4-5","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"hidden"}}]}`+"\n\n")
		}
		if flusher != nil {
			flusher.Flush()
		}
	})

	for i, tc := range []string{"empty_finish_then_drop", "empty_finish_then_done", "hidden_reasoning_then_drop"} {
		t.Run(tc, func(t *testing.T) {
			mode.Store(tc)
			rec := postAnthropicMessages(t, h, "", `{"model":"anthropic/claude-sonnet-4-5","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, map[string]string{"X-Api-Key": key})
			if rec.Code != http.StatusOK {
				t.Fatalf("%s status=%d body=%s", tc, rec.Code, rec.Body.String())
			}
			closed := getClosed()
			if len(closed) != i+1 {
				t.Fatalf("%s expected %d close(s), got %d", tc, i+1, len(closed))
			}
			c := closed[i]
			if c.UseBound {
				t.Fatalf("%s MUST refund with UseBound=false on empty zero-token stream, got %+v", tc, c)
			}
			if c.PromptTokens != 0 || c.CompletionTokens != 0 {
				t.Fatalf("%s expected zero billed tokens on empty stream refund, got %+v", tc, c)
			}
		})
	}
}
