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

func (hs *routedCacheWriteHarness) upstreamBodies() []string {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	return append([]string(nil), hs.bodies...)
}

func claudeCacheWriteUpstream(stream bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !stream {
			writeJSON(w, http.StatusOK, map[string]any{
				"id": "chatcmpl-cw", "object": "chat.completion", "model": "anthropic/claude-sonnet-4-5",
				"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "ok"}, "finish_reason": "stop"}},
				"usage": map[string]any{
					"prompt_tokens": 1000, "completion_tokens": 40,
					"prompt_tokens_details": map[string]any{"cached_tokens": 500, "cache_write_tokens": 300},
				},
			})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"id\":\"c\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":40,\"prompt_tokens_details\":{\"cached_tokens\":500,\"cache_write_tokens\":300}}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}
}

func anthropicCacheBody(model string, stream, withCache bool) string {
	s := "false"
	if stream {
		s = "true"
	}
	cc := ""
	if withCache {
		cc = `,"cache_control":{"type":"ephemeral"}`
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
	rec := postAnthropicMessages(t, hs.h, "", anthropicCacheBody("anthropic/claude-sonnet-4-5", false, false), map[string]string{"X-Api-Key": hs.key})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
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
	if bodies := hs.upstreamBodies(); len(bodies) != 1 || strings.Contains(bodies[0], "cache_control") {
		t.Fatalf("upstream bodies=%q, want one without cache_control", bodies)
	}
}

func TestRoutedCacheWriteDropRebuildFailsClosed(t *testing.T) {
	orig := buildRoutedPayloadForCacheDrop
	buildRoutedPayloadForCacheDrop = func(_ []byte, _ chatRequest, _ config.RouterBackendModelConfig, _ string, _ int64, _ string, _ *anthropicNativeHints, _ string) ([]byte, map[string]bool, error) {
		return nil, nil, errors.New("injected rebuild failure")
	}
	t.Cleanup(func() { buildRoutedPayloadForCacheDrop = orig })

	hs := newRoutedCacheWriteHarness(t, 0, claudeCacheWriteUpstream(false))
	rec := postAnthropicMessages(t, hs.h, "", anthropicCacheBody("anthropic/claude-sonnet-4-5", false, true), map[string]string{"X-Api-Key": hs.key})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d want 503 body=%s", rec.Code, rec.Body.String())
	}
	if hs.upstream.Load() != 0 {
		t.Fatalf("upstream hit %d times, want 0 when rebuild fails", hs.upstream.Load())
	}
	_, closes := hs.snapshot()
	if len(closes) != 1 || closes[0].SettleReason != "cache_write_rebuild_failed" {
		t.Fatalf("closes=%+v, want one pre-dispatch cancel with cache_write_rebuild_failed", closes)
	}
}

func TestRoutedCacheWriteStrictCoordinatorCompat(t *testing.T) {
	beforeDrops := routedCloseCompatCacheWriteDrops.Load()
	hs := newRoutedCacheWriteHarness(t, 1_250_000, claudeCacheWriteUpstream(false))
	hs.strictAdmit = true
	rec := postAnthropicMessages(t, hs.h, "", anthropicCacheBody("anthropic/claude-sonnet-4-5", false, true), map[string]string{"X-Api-Key": hs.key})
	if rec.Code != http.StatusOK {
		t.Fatalf("strict admit: status=%d body=%s", rec.Code, rec.Body.String())
	}
	admits, closes := hs.snapshot()
	if len(admits) != 2 || !admits[0].CacheWrite || admits[1].CacheWrite {
		t.Fatalf("admits=%+v, want cache_write then a retry without it", admits)
	}
	if len(closes) != 1 || closes[0].CacheWritePromptTokens != 0 {
		t.Fatalf("closes=%+v", closes)
	}
	if bodies := hs.upstreamBodies(); len(bodies) != 1 || strings.Contains(bodies[0], "cache_control") {
		t.Fatalf("upstream bodies=%q, want one without cache_control", bodies)
	}

	hs = newRoutedCacheWriteHarness(t, 1_250_000, claudeCacheWriteUpstream(false))
	hs.strictClose = true
	rec = postAnthropicMessages(t, hs.h, "", anthropicCacheBody("anthropic/claude-sonnet-4-5", false, true), map[string]string{"X-Api-Key": hs.key})
	if rec.Code != http.StatusOK {
		t.Fatalf("strict close: status=%d body=%s", rec.Code, rec.Body.String())
	}
	_, closes = hs.snapshot()
	if len(closes) != 2 || closes[0].CacheWritePromptTokens != 300 || closes[1].CacheWritePromptTokens != 0 {
		t.Fatalf("closes=%+v, want write=300 then a retry without it", closes)
	}
	if got := routedCloseCompatCacheWriteDrops.Load() - beforeDrops; got != 1 {
		t.Fatalf("routedCloseCompatCacheWriteDrops delta=%d, want 1", got)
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

func testCacheWritePPM(req routedBillingAdmitRequest) int64 {
	if req.CacheWrite {
		return 1_250_000
	}
	return 0
}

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
