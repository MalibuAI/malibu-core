package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

type autoRoutingHarness struct {
	h   http.Handler
	srv *Server
	cfg config.Config
	key string

	mu             sync.Mutex
	admits         []routedBillingAdmitRequest
	closes         []routedBillingCloseRequest
	resolveCalls   []map[string]any
	resolveRefs    []string
	resolveStatus  int
	resolveResp    map[string]any
	chatHeaders    []http.Header
	chatModels     []string
	failFirstChat  bool
	chatCount      int
	modelsStatus   int
	modelsResp     map[string]any
	modelsHitCount int
	sseMode        bool
}

func newAutoRoutingHarness(t *testing.T, enabled bool) *autoRoutingHarness {
	t.Helper()
	e := &autoRoutingHarness{
		resolveStatus: http.StatusOK,
		resolveResp: map[string]any{
			"selected_model":     "claude-sonnet-5.5",
			"fallback_model":     "gemini-4-neon",
			"reason":             "cold-start",
			"selector_canonical": "aa:50:cheapest",
		},
		modelsStatus: http.StatusOK,
		modelsResp: map[string]any{
			"object": "list",
			"data": []any{
				map[string]any{
					"id":                  "malibu/auto",
					"object":              "model",
					"owned_by":            "malibu",
					"auto_routing_preset": true,
					"selector_target":     "aa:45:balanced",
				},
			},
		},
	}

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			e.mu.Lock()
			e.admits = append(e.admits, req)
			e.mu.Unlock()
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID:                    "hold-" + req.RequestID,
				AccountID:                 req.AccountID,
				RequestID:                 req.RequestID,
				Model:                     req.Model,
				NormalizedModel:           req.Model,
				Funding:                   "prepaid",
				Day:                       req.Day,
				BoundCredits:              1000,
				PromptRatePerMtok:         100,
				PromptCacheHitRatePerMtok: 10,
				CompletionRateMtok:        200,
				GlobalMultiplierPPM:       1_000_000,
			})
		case routedBillingClosePath:
			var req routedBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			e.mu.Lock()
			e.closes = append(e.closes, req)
			e.mu.Unlock()
			writeJSON(w, http.StatusOK, routedBillingCloseResponse{
				HoldID:       req.HoldID,
				GrossCredits: 10,
				SettleReason: req.SettleReason,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(coordSrv.Close)

	relaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/_relay/auto/v1/models":
			e.mu.Lock()
			st := e.modelsStatus
			body := e.modelsResp
			e.modelsHitCount++
			e.mu.Unlock()
			writeJSON(w, st, body)
		case "/_relay/auto/v1/resolve":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			e.mu.Lock()
			e.resolveCalls = append(e.resolveCalls, body)
			e.resolveRefs = append(e.resolveRefs, r.Header.Get(freeAccessAccountRefHeader))
			st := e.resolveStatus
			resp := e.resolveResp
			e.mu.Unlock()
			writeJSON(w, st, resp)
		case "/_relay/auto/v1/chat/completions":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			m, _ := body["model"].(string)
			e.mu.Lock()
			e.chatHeaders = append(e.chatHeaders, r.Header.Clone())
			e.chatModels = append(e.chatModels, m)
			e.chatCount++
			attempt := e.chatCount
			shouldFail := e.failFirstChat && attempt == 1
			sse := e.sseMode
			e.mu.Unlock()
			if shouldFail {
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{
					"error": map[string]any{"type": "server_error", "code": "auto_no_available_offers", "message": "temp down"},
				})
				return
			}
			w.Header().Set(autoModelHeader, m)
			w.Header().Set(autoReasonHeader, r.Header.Get(autoReasonHeader))
			if sse {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"model\":\"" + m + "\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"}}]}\n\n"))
				_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"model\":\"" + m + "\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":2,\"total_tokens\":12}}\n\n"))
				_, _ = w.Write([]byte("data: [DONE]\n\n"))
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"id":      "chatcmpl-1",
				"object":  "chat.completion",
				"model":   m,
				"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "ok"}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 2, "total_tokens": 12},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(relaySrv.Close)

	models := []config.RouterBackendModelConfig{
		{
			ID: "anthropic/claude-sonnet-5.5", UpstreamID: "claude-sonnet-5.5",
			ContextWindow: 200000, MaxOutputTokens: 8192, BaseURL: relaySrv.URL + "/_relay/claude", APIKey: "sk-relay",
		},
		{
			ID: "google/gemini-4-neon", UpstreamID: "gemini-4-neon",
			ContextWindow: 200000, MaxOutputTokens: 8192, BaseURL: relaySrv.URL + "/_relay/gemini", APIKey: "sk-relay",
			Upstreams: []config.RouterBackendUpstreamConfig{
				{BaseURL: relaySrv.URL + "/_relay/gemini", UpstreamID: "gemini-4-neon", ZDR: true},
			},
		},
	}

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Settlement.JournalRecoveryGraceSeconds = 10
		c.Quotas.AccountConcurrency = 8
		c.RouterBackend = config.RouterBackendConfig{
			Enabled:                  true,
			AutoRoutingEnabled:       enabled,
			AutoRoutingTimeoutMs:     1500,
			BaseURL:                  relaySrv.URL + "/_relay/text",
			APIKey:                   "sk-relay",
			RelayBaseURL:             relaySrv.URL,
			RelayAPIKey:              "sk-relay",
			TimeoutSeconds:           10,
			MaxConcurrency:           16,
			PerModelConcurrency:      8,
			CacheKeySecret:           "auto-cache-secret",
			BreakerFailureThreshold:  2,
			BreakerCooldownSeconds:   30,
			RateLimitCooldownSeconds: 30,
			Models:                   models,
		}
	}, func(s *Server) { e.srv = s })
	e.h = h
	e.cfg = cfg
	e.key = createAccountAndKey(t, store, cfg, "acct_auto")
	return e
}

func (e *autoRoutingHarness) postChat(body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+e.key)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func TestAutoRoutingDisabledSkipsPresetAndResolve(t *testing.T) {
	e := newAutoRoutingHarness(t, false)
	modelsBody := map[string]any{"data": []any{}}
	e.srv.mergeRouterBackendModels(modelsBody, "", false)
	data, _ := modelsBody["data"].([]any)
	for _, raw := range data {
		if m, ok := raw.(map[string]any); ok && m["id"] == "malibu/auto" {
			t.Fatalf("did not expect malibu/auto when AutoRoutingEnabled is false")
		}
	}
	rec := e.postChat(`{"model":"aa:50:cheapest","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if len(e.resolveCalls) != 0 {
		t.Fatalf("expected 0 resolve calls when disabled, got %d", len(e.resolveCalls))
	}
	if rec.Code == http.StatusOK {
		t.Fatalf("expected non-200 when auto routing disabled")
	}
}

func TestAutoRoutingInboundHeaderStrip(t *testing.T) {
	for _, hdr := range []string{
		"X-Malibu-Auto-Pinned-Model",
		"X-Malibu-Auto-Selector",
		"X-Malibu-Auto-Reason",
		"X-Malibu-Auto-Model",
		"X-Malibu-Auto-Conversation-Id",
	} {
		if !isInternalMacProviderHeader(hdr) {
			t.Errorf("expected %s to be stripped as internal header", hdr)
		}
	}
}

func TestAutoRoutingHappyPathNonStreamAndSSE(t *testing.T) {
	e := newAutoRoutingHarness(t, true)
	// Non-streaming
	rec := e.postChat(
		`{"model":"aa:50:cheapest","conversation_id":"conv-1","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`,
		map[string]string{"X-Malibu-Auto-Pinned-Model": "spoofed-model"},
	)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get(autoModelHeader); got != "claude-sonnet-5.5" {
		t.Fatalf("X-Malibu-Auto-Model=%q, want claude-sonnet-5.5", got)
	}
	if got := rec.Header().Get(autoReasonHeader); got != "cold-start" {
		t.Fatalf("X-Malibu-Auto-Reason=%q, want cold-start", got)
	}
	if len(e.resolveCalls) != 1 || e.resolveRefs[0] == "" {
		t.Fatalf("expected 1 resolve call with account ref, got calls=%d ref=%q", len(e.resolveCalls), e.resolveRefs)
	}
	if len(e.admits) != 1 || e.admits[0].Model != "anthropic/claude-sonnet-5.5" {
		t.Fatalf("expected coordinator admit for concrete model, got %+v", e.admits)
	}
	if len(e.closes) != 1 {
		t.Fatalf("expected 1 close, got %d", len(e.closes))
	}
	if len(e.chatModels) != 1 || e.chatModels[0] != "claude-sonnet-5.5" {
		t.Fatalf("expected pinned relay body model claude-sonnet-5.5, got %v", e.chatModels)
	}
	if got := e.chatHeaders[0].Get(autoPinnedModelHeader); got != "claude-sonnet-5.5" {
		t.Fatalf("relay pinned header=%q", got)
	}
	if got := e.chatHeaders[0].Get(autoConversationIDHeader); got != "conv-1" {
		t.Fatalf("relay conversation header=%q", got)
	}

	// Streaming SSE
	e.mu.Lock()
	e.sseMode = true
	e.resolveResp = map[string]any{
		"selected_model":     "claude-sonnet-5.5",
		"fallback_model":     "gemini-4-neon",
		"reason":             "incumbent",
		"selector_canonical": "aa:50:cheapest",
	}
	e.mu.Unlock()
	srec := e.postChat(`{"model":"aa:50:cheapest","conversation_id":"conv-1","stream":true,"max_tokens":16,"messages":[{"role":"user","content":"turn2"}]}`, nil)
	if srec.Code != http.StatusOK {
		t.Fatalf("sse status=%d body=%s", srec.Code, srec.Body.String())
	}
	if got := srec.Header().Get(autoReasonHeader); got != "incumbent" {
		t.Fatalf("sse X-Malibu-Auto-Reason=%q, want incumbent", got)
	}
	if !strings.Contains(srec.Body.String(), "[DONE]") {
		t.Fatalf("expected SSE [DONE], got %q", srec.Body.String())
	}
}

func TestAutoRoutingPreByteFailoverAndIdempotencyClamp(t *testing.T) {
	e := newAutoRoutingHarness(t, true)
	e.mu.Lock()
	e.failFirstChat = true
	e.mu.Unlock()
	rec := e.postChat(`{"model":"aa:50:cheapest","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected failover 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	if len(e.admits) != 2 || e.admits[0].Model != "anthropic/claude-sonnet-5.5" || e.admits[1].Model != "google/gemini-4-neon" {
		t.Fatalf("expected 2 concrete admits across primary and fallback, got %+v", e.admits)
	}
	if got := rec.Header().Get(autoReasonHeader); got != "failover" {
		t.Fatalf("X-Malibu-Auto-Reason=%q, want failover", got)
	}
	if got := rec.Header().Get(autoModelHeader); got != "gemini-4-neon" {
		t.Fatalf("X-Malibu-Auto-Model=%q, want gemini-4-neon", got)
	}
	if got := e.chatHeaders[1].Get(autoReasonHeader); got != "failover" {
		t.Fatalf("expected second relay dispatch header failover, got %q", got)
	}

	// Idempotency-Key clamps fallback to 1 attempt
	e2 := newAutoRoutingHarness(t, true)
	e2.mu.Lock()
	e2.failFirstChat = true
	e2.mu.Unlock()
	rec2 := e2.postChat(
		`{"model":"aa:50:cheapest","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`,
		map[string]string{"Idempotency-Key": "idem-auto-1"},
	)
	if rec2.Code == http.StatusOK {
		t.Fatalf("expected idempotent single attempt to fail without failover")
	}
	if len(e2.admits) != 1 {
		t.Fatalf("expected exactly 1 admit with Idempotency-Key, got %d", len(e2.admits))
	}
}

func TestAutoRoutingZeroChargeErrorsAndTrustFilter(t *testing.T) {
	e := newAutoRoutingHarness(t, true)
	cases := []struct {
		status int
		code   string
		wantSt int
	}{
		{http.StatusUnprocessableEntity, "auto_over_price_cap", http.StatusUnprocessableEntity},
		{http.StatusUnprocessableEntity, "auto_model_not_calibrated", http.StatusUnprocessableEntity},
		{http.StatusUnprocessableEntity, "auto_no_model_in_range", http.StatusUnprocessableEntity},
		{http.StatusUnprocessableEntity, "auto_excluded_by_settings", http.StatusUnprocessableEntity},
		{http.StatusBadRequest, "auto_invalid_selector", http.StatusBadRequest},
		{http.StatusServiceUnavailable, "auto_routing_disabled", http.StatusServiceUnavailable},
	}
	for _, tc := range cases {
		e.mu.Lock()
		e.resolveStatus = tc.status
		e.resolveResp = map[string]any{"error": map[string]any{"status": tc.status, "type": "invalid_request_error", "code": tc.code, "message": "x", "details": map[string]any{"k": "v"}}}
		e.mu.Unlock()
		rec := e.postChat(`{"model":"aa:50:0.01","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
		if rec.Code != tc.wantSt || !strings.Contains(rec.Body.String(), tc.code) {
			t.Fatalf("code=%s got status=%d body=%s", tc.code, rec.Code, rec.Body.String())
		}
	}
	if len(e.admits) != 0 {
		t.Fatalf("expected 0 coordinator admits on resolve errors, got %d", len(e.admits))
	}

	// Unmapped selected_model fails closed 503 with 0 admits
	e.mu.Lock()
	e.resolveStatus = http.StatusOK
	e.resolveResp = map[string]any{"selected_model": "unknown-model", "reason": "cold-start", "selector_canonical": "aa:50"}
	e.mu.Unlock()
	recUnmapped := e.postChat(`{"model":"aa:50","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if recUnmapped.Code != http.StatusServiceUnavailable || !strings.Contains(recUnmapped.Body.String(), "auto_routing_unavailable") {
		t.Fatalf("expected 503 auto_routing_unavailable, got %d body=%s", recUnmapped.Code, recUnmapped.Body.String())
	}
	if len(e.admits) != 0 {
		t.Fatalf("expected 0 coordinator admits on unmapped model, got %d", len(e.admits))
	}

	// Multi-model array with selector rejected 400
	recMulti := e.postChat(`{"models":["aa:50","claude-sonnet-5.5"],"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if recMulti.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for selector in models[], got %d body=%s", recMulti.Code, recMulti.Body.String())
	}

	// X-Malibu-Trust: zdr restricts allowed_models sent to /v1/resolve
	e.mu.Lock()
	e.resolveStatus = http.StatusOK
	e.resolveResp = map[string]any{"selected_model": "gemini-4-neon", "reason": "cold-start", "selector_canonical": "aa:50+zdr"}
	e.resolveCalls = nil
	e.mu.Unlock()
	recZDR := e.postChat(`{"model":"aa:50+zdr","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, map[string]string{"X-Malibu-Trust": "zdr"})
	if recZDR.Code != http.StatusOK {
		t.Fatalf("zdr status=%d body=%s", recZDR.Code, recZDR.Body.String())
	}
	allowed, _ := e.resolveCalls[0]["allowed_models"].([]any)
	if len(allowed) != 1 || allowed[0] != "gemini-4-neon" {
		t.Fatalf("expected only gemini-4-neon under zdr, got %v", allowed)
	}
}

func TestAutoRoutingModelsCacheAndFailSoft(t *testing.T) {
	e := newAutoRoutingHarness(t, true)
	body1 := map[string]any{"data": []any{}}
	e.srv.mergeRouterBackendModels(body1, "", false)
	found := false
	for _, raw := range body1["data"].([]any) {
		if m, ok := raw.(map[string]any); ok && m["id"] == "malibu/auto" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected malibu/auto in merged /v1/models: %+v", body1["data"])
	}
	// Second call hits cache (no extra Relay fetch)
	body2 := map[string]any{"data": []any{}}
	e.srv.mergeRouterBackendModels(body2, "", false)
	if e.modelsHitCount != 1 {
		t.Fatalf("expected cached /v1/models fetch count 1, got %d", e.modelsHitCount)
	}
	// Demo callers never see auto presets
	bodyDemo := map[string]any{"data": []any{}}
	e.srv.mergeRouterBackendModels(bodyDemo, "", true)
	for _, raw := range bodyDemo["data"].([]any) {
		if m, ok := raw.(map[string]any); ok && m["id"] == "malibu/auto" {
			t.Fatalf("demo caller must not see malibu/auto")
		}
	}
}
