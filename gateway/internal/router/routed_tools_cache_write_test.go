package router

import (
	"encoding/json"
	"errors"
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

func TestRoutedToolsRefuseNonFunctionTypes(t *testing.T) {
	for name, raw := range map[string]string{
		"web_search":          `[{"type":"web_search"}]`,
		"dated web search":    `[{"type":"web_search_20250305","name":"web_search","max_uses":5}]`,
		"code execution":      `[{"type":"code_execution"}]`,
		"file search":         `[{"type":"file_search","vector_store_ids":["vs_1"]}]`,
		"google search shape": `[{"google_search":{}}]`,
		"vendor search":       `[{"type":"vendor:web_search"}]`,
		"after a function":    `[{"type":"function","function":{"name":"f"}},{"type":"web_search_preview"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			var tools any
			if err := json.Unmarshal([]byte(raw), &tools); err != nil {
				t.Fatal(err)
			}
			_, _, _, err := validateAndNormalizeRoutedToolsWithEmulation(tools, false, true)
			var cre *routedClientRequestError
			if !errors.As(err, &cre) || cre.code != "unsupported_tool_type" {
				t.Fatalf("err=%v, want unsupported_tool_type", err)
			}
		})
	}
	var tools any
	_ = json.Unmarshal([]byte(`["web_search"]`), &tools)
	_, _, _, err := validateAndNormalizeRoutedToolsWithEmulation(tools, false, true)
	var cre *routedClientRequestError
	if !errors.As(err, &cre) || cre.code != "invalid_tools" {
		t.Fatalf("scalar tool: err=%v, want invalid_tools", err)
	}
}

func TestRoutedFunctionToolsRebuiltFromAllowlist(t *testing.T) {
	var tools any
	if err := json.Unmarshal([]byte(`[
		{"type":"function","function":{"name":"lookup","description":"d","parameters":{"type":"object"},"strict":true,"cache_control":{"type":"ephemeral"},"x_extra":1},"web_search_options":{},"cache_control":{"type":"ephemeral"}},
		{"type":"Function","name":"flat","parameters":{"type":"object"}},
		{"function":{"name":"typeless"}}
	]`), &tools); err != nil {
		t.Fatal(err)
	}
	out, _, declared, err := validateAndNormalizeRoutedToolsWithEmulation(tools, false, true)
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	got, _ := json.Marshal(out)
	want := `[{"function":{"description":"d","name":"lookup","parameters":{"type":"object"},"strict":true},"type":"function"},{"function":{"name":"flat","parameters":{"type":"object"}},"type":"function"},{"function":{"name":"typeless"},"type":"function"}]`
	if string(got) != want {
		t.Fatalf("tools=%s\nwant %s", got, want)
	}
	if !declared["lookup"] || !declared["flat"] || !declared["typeless"] {
		t.Fatalf("declared=%v", declared)
	}
	for name, raw := range map[string]string{
		"no name":        `[{"type":"function","function":{"parameters":{}}}]`,
		"bad parameters": `[{"type":"function","function":{"name":"f","parameters":"object"}}]`,
		"bad strict":     `[{"type":"function","function":{"name":"f","strict":"yes"}}]`,
		"bad function":   `[{"type":"function","function":"f"}]`,
	} {
		var bad any
		_ = json.Unmarshal([]byte(raw), &bad)
		_, _, _, err := validateAndNormalizeRoutedToolsWithEmulation(bad, false, true)
		var cre *routedClientRequestError
		if !errors.As(err, &cre) || cre.code != "invalid_tools" {
			t.Fatalf("%s: err=%v, want invalid_tools", name, err)
		}
	}
}

func TestRoutedToolChoiceAllowlist(t *testing.T) {
	for _, ok := range []string{`"auto"`, `"none"`, `"required"`, `"Auto"`, `{"function":{"name":"f"}}`} {
		var v any
		_ = json.Unmarshal([]byte(ok), &v)
		if _, _, err := validateAndNormalizeRoutedToolChoiceWithEmulation(v, false, true); err != nil {
			t.Fatalf("%s: %v", ok, err)
		}
	}
	var named any
	_ = json.Unmarshal([]byte(`{"type":"function","function":{"name":"lookup","extra":1},"web_search_options":{}}`), &named)
	out, _, err := validateAndNormalizeRoutedToolChoiceWithEmulation(named, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := json.Marshal(out); string(got) != `{"function":{"name":"lookup"},"type":"function"}` {
		t.Fatalf("named choice=%s", got)
	}
	for raw, code := range map[string]string{
		`{"type":"web_search"}`:               "unsupported_tool_type",
		`{"type":"allowed_tools","tools":[]}`: "unsupported_tool_type",
		`{"type":"function"}`:                 "invalid_tool_choice",
		`{"custom_x":{}}`:                     "invalid_tool_choice",
		`"any"`:                               "invalid_tool_choice",
		`7`:                                   "invalid_tool_choice",
		`{"type":"function","function":{"name":7}}`: "invalid_tool_choice",
	} {
		var v any
		_ = json.Unmarshal([]byte(raw), &v)
		_, _, err := validateAndNormalizeRoutedToolChoiceWithEmulation(v, false, true)
		var cre *routedClientRequestError
		if !errors.As(err, &cre) || cre.code != code {
			t.Fatalf("%s: err=%v, want %s", raw, err, code)
		}
	}
}

// routedCacheWriteHarness is a routed gateway whose coordinator mock records
// admit and close bodies and answers admits with writePPM.
type routedCacheWriteHarness struct {
	h        http.Handler
	key      string
	mu       sync.Mutex
	admits   []routedBillingAdmitRequest
	closes   []routedBillingCloseRequest
	upstream atomic.Int64
	// strictAdmit / strictClose answer like a coordinator that predates
	// cache-write pricing: 400 invalid_request_body on the new fields.
	strictAdmit bool
	strictClose bool
	bodies      []string
}

func newRoutedCacheWriteHarness(t *testing.T, writePPM int64, upstreamHandler http.HandlerFunc) *routedCacheWriteHarness {
	t.Helper()
	hs := &routedCacheWriteHarness{}
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			hs.mu.Lock()
			hs.admits = append(hs.admits, req)
			strict := hs.strictAdmit
			hs.mu.Unlock()
			if strict && req.CacheWrite {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": "invalid_request_body", "message": "unknown field"}})
				return
			}
			resp := routedBillingAdmitResponse{
				HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 100000,
				PromptRatePerMtok: 100, PromptCacheHitRatePerMtok: 10, CompletionRateMtok: 500, GlobalMultiplierPPM: 1_000_000,
			}
			if req.CacheWrite {
				resp.PromptCacheWritePPM = writePPM
			}
			writeJSON(w, http.StatusOK, resp)
		case routedBillingClosePath:
			var req routedBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			hs.mu.Lock()
			hs.closes = append(hs.closes, req)
			strict := hs.strictClose
			hs.mu.Unlock()
			if strict && req.CacheWritePromptTokens != 0 {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": "invalid_request_body", "message": "unknown field"}})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 1})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(coordSrv.Close)
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hs.upstream.Add(1)
		body, _ := io.ReadAll(r.Body)
		hs.mu.Lock()
		hs.bodies = append(hs.bodies, string(body))
		hs.mu.Unlock()
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		upstreamHandler(w, r)
	}))
	t.Cleanup(upstreamSrv.Close)
	models := []config.RouterBackendModelConfig{
		{ID: "anthropic/claude-sonnet-4-5", UpstreamID: "anthropic/claude-sonnet-4-5", Tools: true, ContextWindow: 200000, MaxOutputTokens: 4096, BaseURL: upstreamSrv.URL, APIKey: "sk-test-upstream"},
		{ID: "deepseek/deepseek-v4.1-flash-uncensored", UpstreamID: "deepseek/deepseek-v4.1-flash-uncensored", Tools: true, ContextWindow: 128000, MaxOutputTokens: 4096, BaseURL: upstreamSrv.URL, APIKey: "sk-test-upstream"},
	}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Features.AnthropicMessagesEnabled = true
		c.RouterBackend = config.RouterBackendConfig{
			Enabled:                 true,
			BaseURL:                 upstreamSrv.URL,
			APIKey:                  "sk-test-upstream",
			TimeoutSeconds:          10,
			MaxConcurrency:          8,
			PerModelConcurrency:     4,
			CacheKeySecret:          "router-cache-secret-cw",
			BreakerFailureThreshold: 10,
			BreakerCooldownSeconds:  30,
			Models:                  models,
		}
	})
	hs.h = h
	hs.key = createAccountAndKey(t, store, cfg, "acct_cache_write")
	return hs
}

func (hs *routedCacheWriteHarness) snapshot() ([]routedBillingAdmitRequest, []routedBillingCloseRequest) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	return append([]routedBillingAdmitRequest(nil), hs.admits...), append([]routedBillingCloseRequest(nil), hs.closes...)
}

const claudeCacheWriteUsage = `{"prompt_tokens":1000,"completion_tokens":40,"total_tokens":1040,"cache_creation_input_tokens":300,"cache_read_input_tokens":500}`

func claudeCacheWriteUpstream(stream bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if stream {
			w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
			for _, c := range []string{
				`data: {"id":"c1","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":null}]}`,
				`data: {"id":"c1","model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
				`data: {"id":"c1","model":"m","choices":[],"usage":` + claudeCacheWriteUsage + `}`,
				`data: [DONE]`,
			} {
				_, _ = io.WriteString(w, c+"\n\n")
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","model":"m","usage":`+claudeCacheWriteUsage+`,"choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`)
	}
}

func anthropicCacheBody(model string, stream, cacheControl bool) string {
	cc := ""
	if cacheControl {
		cc = `,"cache_control":{"type":"ephemeral"}`
	}
	s := "false"
	if stream {
		s = "true"
	}
	return `{"model":"` + model + `","max_tokens":64,"stream":` + s + `,"system":[{"type":"text","text":"long system prompt"` + cc + `}],"messages":[{"role":"user","content":"hi"}]}`
}

func TestRoutedCacheWriteAdmitAndClose(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "non_stream"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			hs := newRoutedCacheWriteHarness(t, 1_250_000, claudeCacheWriteUpstream(stream))
			rec := postAnthropicMessages(t, hs.h, "", anthropicCacheBody("anthropic/claude-sonnet-4-5", stream, true), map[string]string{"X-Api-Key": hs.key})
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			admits, closes := hs.snapshot()
			if len(admits) != 1 || !admits[0].CacheWrite {
				t.Fatalf("admits=%+v, want one with cache_write", admits)
			}
			if len(closes) != 1 {
				t.Fatalf("closes=%+v", closes)
			}
			c := closes[0]
			if c.PromptTokens != 1000 || c.CachedPromptTokens != 500 || c.CacheWritePromptTokens != 300 || c.CompletionTokens != 40 {
				t.Fatalf("close=%+v, want prompt=1000 cached=500 write=300 completion=40", c)
			}
		})
	}
}

func TestRoutedCacheWriteNotClaimedWithoutBreakpoints(t *testing.T) {
	hs := newRoutedCacheWriteHarness(t, 1_250_000, claudeCacheWriteUpstream(false))
	// No breakpoints: the admit does not ask for cache_write, and a
	// reported cache write is not sent at close (it prices as prompt).
	rec := postAnthropicMessages(t, hs.h, "", anthropicCacheBody("anthropic/claude-sonnet-4-5", false, false), map[string]string{"X-Api-Key": hs.key})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Breakpoints on a non-Claude route are stripped: no cache_write either.
	rec = postAnthropicMessages(t, hs.h, "", anthropicCacheBody("deepseek/deepseek-v4.1-flash-uncensored", false, true), map[string]string{"X-Api-Key": hs.key})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	admits, closes := hs.snapshot()
	if len(admits) != 2 || len(closes) != 2 {
		t.Fatalf("admits=%d closes=%d", len(admits), len(closes))
	}
	for i := range admits {
		if admits[i].CacheWrite || closes[i].CacheWritePromptTokens != 0 {
			t.Fatalf("request %d: admit=%+v close=%+v, want no cache write", i, admits[i], closes[i])
		}
	}
}

func TestRoutedCacheWriteOmittedWhenCoordinatorReturnsNoMultiple(t *testing.T) {
	hs := newRoutedCacheWriteHarness(t, 0, claudeCacheWriteUpstream(false))
	rec := postAnthropicMessages(t, hs.h, "", anthropicCacheBody("anthropic/claude-sonnet-4-5", false, true), map[string]string{"X-Api-Key": hs.key})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	admits, closes := hs.snapshot()
	if len(admits) != 1 || !admits[0].CacheWrite || len(closes) != 1 || closes[0].CacheWritePromptTokens != 0 {
		t.Fatalf("admits=%+v closes=%+v", admits, closes)
	}
	// No rate was frozen, so no breakpoint reaches the upstream.
	if bodies := hs.upstreamBodies(); len(bodies) != 1 || strings.Contains(bodies[0], "cache_control") {
		t.Fatalf("upstream bodies=%q, want one without cache_control", bodies)
	}
}

func (hs *routedCacheWriteHarness) upstreamBodies() []string {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	return append([]string(nil), hs.bodies...)
}

func TestRoutedCacheWriteStrictCoordinatorCompat(t *testing.T) {
	// Admit: an older coordinator refuses cache_write; the gateway admits
	// again without it and forwards no breakpoint.
	hs := newRoutedCacheWriteHarness(t, 1_250_000, claudeCacheWriteUpstream(false))
	hs.strictAdmit = true
	rec := postAnthropicMessages(t, hs.h, "", anthropicCacheBody("anthropic/claude-sonnet-4-5", false, true), map[string]string{"X-Api-Key": hs.key})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	admits, closes := hs.snapshot()
	if len(admits) != 2 || !admits[0].CacheWrite || admits[1].CacheWrite || admits[0].HoldID == admits[1].HoldID {
		t.Fatalf("admits=%+v, want cache_write then a fresh admit without it", admits)
	}
	if len(closes) != 1 || closes[0].CacheWritePromptTokens != 0 {
		t.Fatalf("closes=%+v", closes)
	}
	if bodies := hs.upstreamBodies(); len(bodies) != 1 || strings.Contains(bodies[0], "cache_control") {
		t.Fatalf("upstream bodies=%q, want one without cache_control", bodies)
	}
	// With breakpoints kept, the request is forwarded with them.
	hs2 := newRoutedCacheWriteHarness(t, 1_250_000, claudeCacheWriteUpstream(false))
	rec = postAnthropicMessages(t, hs2.h, "", anthropicCacheBody("anthropic/claude-sonnet-4-5", false, true), map[string]string{"X-Api-Key": hs2.key})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if bodies := hs2.upstreamBodies(); len(bodies) != 1 || !strings.Contains(bodies[0], "cache_control") {
		t.Fatalf("upstream bodies=%q, want breakpoints forwarded", bodies)
	}
	// Close: a coordinator rolled back after the admit refuses
	// cache_write_prompt_tokens; the close is sent again without it.
	hs3 := newRoutedCacheWriteHarness(t, 1_250_000, claudeCacheWriteUpstream(false))
	hs3.strictClose = true
	rec = postAnthropicMessages(t, hs3.h, "", anthropicCacheBody("anthropic/claude-sonnet-4-5", false, true), map[string]string{"X-Api-Key": hs3.key})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	_, closes = hs3.snapshot()
	if len(closes) != 2 || closes[0].CacheWritePromptTokens != 300 || closes[1].CacheWritePromptTokens != 0 || closes[1].PromptTokens != 1000 {
		t.Fatalf("closes=%+v, want write=300 then a retry without it", closes)
	}
}

func TestRoutedChatRefusesHostedToolBeforeAdmit(t *testing.T) {
	hs := newRoutedCacheWriteHarness(t, 0, claudeCacheWriteUpstream(false))
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"web_search"}]}`))
	req.Header.Set("Authorization", "Bearer "+hs.key)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	hs.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"unsupported_tool_type"`) {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	admits, closes := hs.snapshot()
	if len(admits) != 0 || len(closes) != 0 || hs.upstream.Load() != 0 {
		t.Fatalf("refused request reached billing or upstream: admits=%d closes=%d upstream=%d", len(admits), len(closes), hs.upstream.Load())
	}
}

func TestRoutedCloseCacheWriteTokens(t *testing.T) {
	for _, tc := range []struct{ write, prompt, cached, ppm, want int64 }{
		{300, 1000, 500, 1_250_000, 300},
		{300, 1000, 800, 1_250_000, 200},
		{300, 1000, 500, 0, 0},
		{-5, 1000, 0, 1_250_000, 0},
		{300, 100, 200, 1_250_000, 0},
	} {
		if got := routedCloseCacheWriteTokens(tc.write, tc.prompt, tc.cached, tc.ppm); got != tc.want {
			t.Fatalf("%+v: got %d", tc, got)
		}
	}
}

// testCacheWritePPM answers a coordinator mock's admit as the coordinator
// does: a cache_write admit freezes the default cache-write multiple.
func testCacheWritePPM(req routedBillingAdmitRequest) int64 {
	if req.CacheWrite {
		return 1_250_000
	}
	return 0
}

// TestRoutedCacheWriteHedgedTargetFollowsFrozenRate: with hedged racing,
// the second target's body is built separately; on a hold that froze no
// cache-write rate it must carry no breakpoint either.
func TestRoutedCacheWriteHedgedTargetFollowsFrozenRate(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	record := func(r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
	}
	stream := claudeCacheWriteUpstream(true)
	pSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record(r)
		select {
		case <-r.Context().Done():
			return
		case <-time.After(2 * time.Second):
		}
		stream(w, r)
	}))
	defer pSrv.Close()
	sSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record(r)
		stream(w, r)
	}))
	defer sSrv.Close()
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			// No prompt_cache_write_ppm: the hold froze no write rate.
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 100000,
				PromptRatePerMtok: 100, CompletionRateMtok: 500, GlobalMultiplierPPM: 1_000_000,
			})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 1})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer coordSrv.Close()
	const model = "anthropic/claude-sonnet-4-5"
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Features.AnthropicMessagesEnabled = true
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, TimeoutSeconds: 10, HedgedRacingDelayMs: 20,
			MaxConcurrency: 16, PerModelConcurrency: 8, CacheKeySecret: "hedged-cw-secret",
			Models: []config.RouterBackendModelConfig{{
				ID: model, UpstreamID: model, Tools: true, ContextWindow: 200000, MaxOutputTokens: 4096,
				Upstreams: []config.RouterBackendUpstreamConfig{
					// A different upstream id makes the hedge rebuild the
					// second body instead of reusing the primary one.
					{BaseURL: pSrv.URL, APIKey: "sk-p", UpstreamID: model, EquivalentGroup: "sonnet"},
					{BaseURL: sSrv.URL, APIKey: "sk-s", UpstreamID: "anthropic/claude-sonnet-4.5", EquivalentGroup: "sonnet"},
				},
			}},
		}
	})
	key := createAccountAndKey(t, store, cfg, "acct_hedged_cw")
	rec := postAnthropicMessages(t, h, "", anthropicCacheBody(model, true, true), map[string]string{"X-Api-Key": key})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) < 2 {
		t.Fatalf("hedge did not reach the second target: %d upstream bodies", len(bodies))
	}
	for i, b := range bodies {
		if strings.Contains(b, "cache_control") {
			t.Fatalf("upstream body %d carries cache_control on a hold without a write rate: %s", i, b)
		}
	}
}
