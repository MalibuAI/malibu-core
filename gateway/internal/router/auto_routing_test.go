package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

type autoRoutingHarness struct {
	h        http.Handler
	srv      *Server
	store    *sqlite.Store
	cfg      config.Config
	key      string
	relayURL string
	otherURL string

	mu               sync.Mutex
	admits           []routedBillingAdmitRequest
	closes           []routedBillingCloseRequest
	unlimitedApplied bool
	unlimitedAgents  int
	resolveCalls     []map[string]any
	resolveRefs      []string
	resolveStatus    int
	resolveResp      map[string]any
	chatHeaders      []http.Header
	chatModels       []string
	failFirstChat    bool
	failChatStatus   int
	failChatCode     string
	chatCount        int
	modelsStatus     int
	modelsResp       map[string]any
	modelsHitCount   int
	sseMode          bool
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
		failChatStatus: http.StatusServiceUnavailable,
		failChatCode:   "auto_no_available_offers",
		modelsStatus:   http.StatusOK,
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
			unlimited := e.unlimitedApplied
			agents := e.unlimitedAgents
			e.mu.Unlock()
			resp := routedBillingAdmitResponse{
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
			}
			if unlimited {
				resp.UnlimitedApplied = true
				resp.UnlimitedAgents = agents
				resp.BoundCredits = 0
			}
			writeJSON(w, http.StatusOK, resp)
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
			failSt := e.failChatStatus
			failCode := e.failChatCode
			sse := e.sseMode
			e.mu.Unlock()
			if shouldFail {
				writeJSON(w, failSt, map[string]any{
					"error": map[string]any{"type": "server_error", "code": failCode, "message": "temp down"},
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

	otherRelaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(otherRelaySrv.Close)

	e.relayURL = relaySrv.URL
	e.otherURL = otherRelaySrv.URL

	models := []config.RouterBackendModelConfig{
		{
			ID: "anthropic/claude-sonnet-5.5", UpstreamID: "claude-sonnet-5.5",
			ContextWindow: 200000, MaxOutputTokens: 8192, Vision: true, BaseURL: relaySrv.URL + "/_relay/claude", APIKey: "sk-relay",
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
	e.store = store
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

	// Client-supplied UUID X-Request-ID also clamps fallback to 1 attempt.
	e3 := newAutoRoutingHarness(t, true)
	e3.mu.Lock()
	e3.failFirstChat = true
	e3.mu.Unlock()
	rec3 := e3.postChat(
		`{"model":"aa:50:cheapest","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`,
		map[string]string{"X-Request-ID": "11111111-2222-4333-8444-555555555555"},
	)
	if rec3.Code == http.StatusOK || len(e3.admits) != 1 {
		t.Fatalf("expected single attempt failure with client UUID X-Request-ID, got status=%d admits=%d", rec3.Code, len(e3.admits))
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

	// X-Malibu-Trust: zdr restricts allowed_models sent to /v1/resolve and requires modifiers.zdr confirmation.
	e.mu.Lock()
	e.resolveStatus = http.StatusOK
	e.resolveResp = map[string]any{
		"selected_model":     "gemini-4-neon",
		"reason":             "cold-start",
		"selector_canonical": "aa:50+zdr",
		"modifiers":          map[string]any{"zdr": true},
	}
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
	// Verify sanitizeAutoErrorDetails strips unknown keys and keeps allowlisted scalars.
	if got := sanitizeAutoErrorDetails("auto_over_price_cap", map[string]any{
		"cap_usd_per_1m": "1.50",
		"k":              "v",
		"nested":         map[string]any{"a": 1},
	}); len(got) != 1 || got["cap_usd_per_1m"] != "1.50" {
		t.Fatalf("unexpected sanitized details: %+v", got)
	}
}

func TestAutoRoutingSelectorHelpers(t *testing.T) {
	for _, m := range []string{
		"auto", "malibu/auto", "malibu/auto:fastest", "auto+zdr",
		"malibu/auto-coding+tools:cheapest", "malibu/auto-tee:fastest", "aa:50:cheapest",
	} {
		if !looksLikeAutoRoutingModel(m) {
			t.Errorf("looksLikeAutoRoutingModel(%q) = false, want true", m)
		}
	}
	for _, m := range []string{"deepseek/deepseek-v4.1-flash:fastest", "gpt-6.2-astra", ""} {
		if looksLikeAutoRoutingModel(m) {
			t.Errorf("looksLikeAutoRoutingModel(%q) = true, want false", m)
		}
	}
	for _, m := range []string{"malibu/auto-tee", "malibu/auto-tee:fastest", "aa:50+tee:cheapest", "malibu/auto+tee"} {
		if !selectorRequestsTEE(m) {
			t.Errorf("selectorRequestsTEE(%q) = false, want true", m)
		}
	}
	if selectorRequestsTEE("aa:50+teeth:cheapest") {
		t.Errorf("selectorRequestsTEE must match full modifier tokens only")
	}
	zdrCases := map[string]string{
		"malibu/auto":                "malibu/auto+zdr",
		"malibu/auto-coding:fastest": "malibu/auto-coding+zdr:fastest",
		"aa:50:1.50:cheapest":        "aa:50:1.50+zdr:cheapest",
		"aa:50+zdr:fastest":          "aa:50+zdr:fastest",
	}
	for in, want := range zdrCases {
		if got := enforceZDRInSelector(in); got != want {
			t.Errorf("enforceZDRInSelector(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAutoRoutingMixedLegZDRAndCrossOriginExcluded(t *testing.T) {
	e := newAutoRoutingHarness(t, true)
	// Inject a mixed-leg model (non-relay ZDR + non-ZDR relay) and a cross-origin relay model.
	extra := []config.RouterBackendModelConfig{
		{
			ID: "mixed/zdr-leak", UpstreamID: "zdr-leak",
			ContextWindow: 128000, MaxOutputTokens: 4096, BaseURL: e.otherURL + "/direct", APIKey: "sk-other",
			Upstreams: []config.RouterBackendUpstreamConfig{
				{BaseURL: e.otherURL + "/direct", UpstreamID: "zdr-leak", ZDR: true},
				{BaseURL: e.relayURL + "/_relay/mixed", UpstreamID: "zdr-leak", ZDR: false},
			},
		},
		{
			ID: "other/cross-origin", UpstreamID: "cross-origin",
			ContextWindow: 128000, MaxOutputTokens: 4096, BaseURL: e.otherURL + "/_relay/other", APIKey: "sk-other",
			Upstreams: []config.RouterBackendUpstreamConfig{
				{BaseURL: e.otherURL + "/_relay/other", UpstreamID: "cross-origin", ZDR: true},
			},
		},
	}
	e.srv.routerBackend.reloadMu.Lock()
	st := e.srv.routerBackend.currentState()
	next := *st
	next.ordered = append(append([]config.RouterBackendModelConfig(nil), st.ordered...), extra...)
	e.srv.routerBackend.state.Store(&next)
	e.srv.routerBackend.reloadMu.Unlock()

	e.mu.Lock()
	e.resolveStatus = http.StatusOK
	e.resolveResp = map[string]any{
		"selected_model":     "gemini-4-neon",
		"reason":             "cold-start",
		"selector_canonical": "malibu/auto+zdr:balanced",
		"modifiers":          map[string]any{"zdr": true},
	}
	e.resolveCalls = nil
	e.mu.Unlock()
	rec := e.postChat(`{"model":"malibu/auto","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, map[string]string{"X-Malibu-Trust": "zdr"})
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := e.resolveCalls[0]["model"]; got != "malibu/auto+zdr" {
		t.Fatalf("expected ZDR-enforced selector malibu/auto+zdr, got %v", got)
	}
	allowed, _ := e.resolveCalls[0]["allowed_models"].([]any)
	if len(allowed) != 1 || allowed[0] != "gemini-4-neon" {
		t.Fatalf("expected only gemini-4-neon, got %v", allowed)
	}

	// Missing modifiers.zdr confirmation fails closed 503 with 0 admits.
	e.mu.Lock()
	e.resolveResp = map[string]any{
		"selected_model":     "gemini-4-neon",
		"reason":             "cold-start",
		"selector_canonical": "aa:50:balanced",
	}
	admitsBefore := len(e.admits)
	e.mu.Unlock()
	recMissing := e.postChat(`{"model":"malibu/auto","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, map[string]string{"X-Malibu-Trust": "zdr"})
	if recMissing.Code != http.StatusServiceUnavailable || len(e.admits) != admitsBefore {
		t.Fatalf("expected 503 with 0 new admits when modifiers.zdr missing, got %d body=%s", recMissing.Code, recMissing.Body.String())
	}
}

func TestAutoRoutingTEERefusalsAndPreResolveFastFails(t *testing.T) {
	e := newAutoRoutingHarness(t, true)
	teeCases := []struct {
		body string
		hdr  map[string]string
	}{
		{`{"model":"malibu/auto","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, map[string]string{"X-Malibu-Trust": "tee"}},
		{`{"model":"malibu/auto","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, map[string]string{"X-Malibu-Sort": "privacy"}},
		{`{"model":"malibu/auto-tee","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil},
		{`{"model":"malibu/auto-tee:fastest","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil},
		{`{"model":"aa:50+tee:cheapest","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil},
	}
	for _, tc := range teeCases {
		rec := e.postChat(tc.body, tc.hdr)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), privacyModeUnsatisfied) {
			t.Fatalf("expected 400 %s for body=%s hdr=%v, got %d body=%s", privacyModeUnsatisfied, tc.body, tc.hdr, rec.Code, rec.Body.String())
		}
	}
	if len(e.resolveCalls) != 0 || len(e.admits) != 0 {
		t.Fatalf("expected 0 resolve and 0 admit calls for TEE refusals")
	}

	// WalletSession refused pre-resolve 403.
	recWS := httptest.NewRecorder()
	reqWS := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"aa:50","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	reqWS.Header.Set("Content-Type", "application/json")
	demand := newDemandTelemetryState(sNowUTC(e.srv), "req-ws")
	_, handled := e.srv.resolveAutoRoutingForRequest(
		recWS, reqWS, reqWS.Context(), e.srv.policy(),
		authResult{WalletSession: &walletSessionAuth{}}, usageSubject{AccountID: "acct_ws"},
		"", trustTierStandard, "", nil, []byte(`{"model":"aa:50","messages":[{"role":"user","content":"hi"}]}`),
		chatRequest{Model: "aa:50"}, demand,
	)
	if !handled || recWS.Code != http.StatusForbidden || !strings.Contains(recWS.Body.String(), "routed_model_wallet_session_forbidden") {
		t.Fatalf("expected 403 routed_model_wallet_session_forbidden, got handled=%v status=%d body=%s", handled, recWS.Code, recWS.Body.String())
	}

	// Empty allowedSlugs due to key AllowedModels fast-fails 422 auto_excluded_by_settings with 0 resolve calls.
	restrictedKey, summary := issueKey(t, e.store, e.cfg, "acct_auto")
	if err := e.store.SetAPIKeyAllowedModels(t.Context(), summary.KeyID, []string{"some/unrelated-model"}, "standard", fixedNow()); err != nil {
		t.Fatalf("SetAPIKeyAllowedModels: %v", err)
	}
	reqExcl := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"aa:50","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	reqExcl.Header.Set("Authorization", "Bearer "+restrictedKey)
	reqExcl.Header.Set("Content-Type", "application/json")
	recExcl := httptest.NewRecorder()
	e.h.ServeHTTP(recExcl, reqExcl)
	if recExcl.Code != http.StatusUnprocessableEntity || !strings.Contains(recExcl.Body.String(), "auto_excluded_by_settings") {
		t.Fatalf("expected 422 auto_excluded_by_settings, got %d body=%s", recExcl.Code, recExcl.Body.String())
	}
	if len(e.resolveCalls) != 0 {
		t.Fatalf("expected 0 resolve calls when allowedSlugs empty due to settings")
	}

	// Empty allowedSlugs due to open breakers fast-fails 503 auto_no_available_offers with 0 resolve calls.
	now := e.srv.now().UTC()
	for _, u := range []string{e.relayURL + "/_relay/claude", e.relayURL + "/_relay/gemini"} {
		e.srv.routerBackend.recordFailure(u, now)
		e.srv.routerBackend.recordFailure(u, now)
	}
	recDown := e.postChat(`{"model":"aa:50","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if recDown.Code != http.StatusServiceUnavailable || !strings.Contains(recDown.Body.String(), "auto_no_available_offers") {
		t.Fatalf("expected 503 auto_no_available_offers, got %d body=%s", recDown.Code, recDown.Body.String())
	}
	if len(e.resolveCalls) != 0 {
		t.Fatalf("expected 0 resolve calls when all breakers open")
	}
}

func sNowUTC(s *Server) time.Time { return s.now().UTC() }

func TestAutoRoutingExplicitResolvePayloadAndBreakerExemption(t *testing.T) {
	e := newAutoRoutingHarness(t, true)
	rec := e.postChat(`{"model":"aa:50:cheapest","conversation_id":"conv-clean","allowed_model\u017f":["evil"],"extra_key":123,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	call := e.resolveCalls[0]
	if call["conversation_id"] != "conv-clean" {
		t.Fatalf("expected conversation_id=conv-clean, got %v", call["conversation_id"])
	}
	if _, leaked := call["allowed_model\u017f"]; leaked {
		t.Fatalf("unicode-confusable key leaked to /resolve: %+v", call)
	}
	if _, leaked := call["extra_key"]; leaked {
		t.Fatalf("arbitrary buyer key leaked to /resolve: %+v", call)
	}

	// Repeated 503 failures on /_relay/auto must not trip the shared /_relay/auto breaker.
	e.mu.Lock()
	e.failFirstChat = true
	e.resolveResp = map[string]any{
		"selected_model":     "claude-sonnet-5.5",
		"reason":             "cold-start",
		"selector_canonical": "aa:50:cheapest",
	}
	e.mu.Unlock()
	for i := 0; i < 3; i++ {
		e.mu.Lock()
		e.chatCount = 0
		e.mu.Unlock()
		_ = e.postChat(`{"model":"aa:50:cheapest","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
	}
	if e.srv.routerBackend.breakerOpen(e.relayURL+"/_relay/auto", e.srv.now().UTC()) {
		t.Fatalf("shared /_relay/auto breaker must not open on auto-routed failures")
	}

	// Relay 422 auto_over_price_cap on dispatch surfaces cleanly.
	e.mu.Lock()
	e.chatCount = 0
	e.failFirstChat = true
	e.failChatStatus = http.StatusUnprocessableEntity
	e.failChatCode = "auto_over_price_cap"
	e.mu.Unlock()
	rec422 := e.postChat(`{"model":"aa:50:cheapest","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec422.Code != http.StatusUnprocessableEntity || !strings.Contains(rec422.Body.String(), "auto_over_price_cap") {
		t.Fatalf("expected 422 auto_over_price_cap, got %d body=%s", rec422.Code, rec422.Body.String())
	}
}

func TestAutoRoutingUnlimitedAndEarlySSEHeaders(t *testing.T) {
	e := newAutoRoutingHarness(t, true)
	e.mu.Lock()
	e.unlimitedApplied = true
	e.unlimitedAgents = 2
	e.sseMode = true
	e.mu.Unlock()
	rec := e.postChat(`{"model":"aa:50:cheapest","stream":true,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("unlimited auto status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := e.chatHeaders[0].Get(autoPinnedModelHeader); got != "claude-sonnet-5.5" {
		t.Fatalf("expected pinned header claude-sonnet-5.5, got %q", got)
	}
	if got := e.chatHeaders[0].Get(trafficClassHeader); got != trafficClassUnlimited {
		t.Fatalf("expected traffic class unlimited, got %q", got)
	}
	if got := rec.Header().Get(autoModelHeader); got != "claude-sonnet-5.5" {
		t.Fatalf("expected X-Malibu-Auto-Model=claude-sonnet-5.5, got %q", got)
	}
	if got := rec.Header().Get(autoReasonHeader); got != "cold-start" {
		t.Fatalf("expected X-Malibu-Auto-Reason=cold-start, got %q", got)
	}

	// Verify earlySSEHold.commit() stamps X-Malibu-Auto-* headers before WriteHeader(200).
	rw := httptest.NewRecorder()
	ctx := withAutoRoutingContext(t.Context(), &autoRoutingContext{
		PublicModelID: "claude-sonnet-5.5",
		Reason:        "incumbent",
	})
	hold := &earlySSEHold{w: rw, ctx: ctx}
	hold.commit()
	if got := rw.Header().Get(autoModelHeader); got != "claude-sonnet-5.5" {
		t.Fatalf("earlySSE X-Malibu-Auto-Model=%q, want claude-sonnet-5.5", got)
	}
	if got := rw.Header().Get(autoReasonHeader); got != "incumbent" {
		t.Fatalf("earlySSE X-Malibu-Auto-Reason=%q, want incumbent", got)
	}

	// Relay 503 auto_no_available_offers under Unlimited maps to 503 unlimited_capacity_unavailable.
	e.mu.Lock()
	e.chatCount = 0
	e.failFirstChat = true
	e.failChatStatus = http.StatusServiceUnavailable
	e.failChatCode = "auto_no_available_offers"
	e.resolveResp = map[string]any{
		"selected_model":     "claude-sonnet-5.5",
		"reason":             "cold-start",
		"selector_canonical": "aa:50:cheapest",
	}
	e.mu.Unlock()
	rec503 := e.postChat(`{"model":"aa:50:cheapest","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec503.Code != http.StatusServiceUnavailable || !strings.Contains(rec503.Body.String(), "unlimited_capacity_unavailable") {
		t.Fatalf("expected 503 unlimited_capacity_unavailable, got %d body=%s", rec503.Code, rec503.Body.String())
	}
}

func TestAutoRoutingModelsCacheAndFailSoft(t *testing.T) {
	e := newAutoRoutingHarness(t, true)
	// Invalid/non-malibu/auto preset IDs are filtered out.
	e.mu.Lock()
	e.modelsResp = map[string]any{
		"object": "list",
		"data": []any{
			map[string]any{"id": "malibu/auto", "object": "model", "owned_by": "malibu", "auto_routing_preset": true, "selector_target": "aa:45:balanced"},
			map[string]any{"id": "evil/auto", "object": "model", "owned_by": "malibu", "auto_routing_preset": true, "selector_target": "aa:45:balanced"},
			map[string]any{"id": "malibu/auto BAD!", "object": "model", "owned_by": "malibu", "auto_routing_preset": true, "selector_target": "aa:45:balanced"},
		},
	}
	e.mu.Unlock()
	body1 := map[string]any{"data": []any{}}
	e.srv.mergeRouterBackendModels(body1, "", false)
	found := false
	for _, raw := range body1["data"].([]any) {
		if m, ok := raw.(map[string]any); ok {
			if m["id"] == "malibu/auto" {
				found = true
			}
			if m["id"] == "evil/auto" || m["id"] == "malibu/auto BAD!" {
				t.Fatalf("invalid preset leaked into /v1/models: %+v", m)
			}
		}
	}
	if !found {
		t.Fatalf("expected malibu/auto in merged /v1/models: %+v", body1["data"])
	}
	// Second call hits cache (no extra Relay fetch)
	body2 := map[string]any{"data": []any{}}
	e.srv.mergeRouterBackendModels(body2, "", false)
	e.mu.Lock()
	hits1 := e.modelsHitCount
	e.mu.Unlock()
	if hits1 != 1 {
		t.Fatalf("expected cached /v1/models fetch count 1, got %d", hits1)
	}
	// Demo callers never see auto presets
	bodyDemo := map[string]any{"data": []any{}}
	e.srv.mergeRouterBackendModels(bodyDemo, "", true)
	for _, raw := range bodyDemo["data"].([]any) {
		if m, ok := raw.(map[string]any); ok && m["id"] == "malibu/auto" {
			t.Fatalf("demo caller must not see malibu/auto")
		}
	}

	// Failure backoff: 500 from Relay prevents immediate re-fetch for 10s.
	e2 := newAutoRoutingHarness(t, true)
	e2.mu.Lock()
	e2.modelsStatus = http.StatusInternalServerError
	e2.mu.Unlock()
	e2.srv.mergeRouterBackendModels(map[string]any{"data": []any{}}, "", false)
	e2.srv.mergeRouterBackendModels(map[string]any{"data": []any{}}, "", false)
	e2.mu.Lock()
	hits2 := e2.modelsHitCount
	e2.mu.Unlock()
	if hits2 != 1 {
		t.Fatalf("expected 1 Relay /models fetch during failure backoff, got %d", hits2)
	}
}

func TestAutoRoutingRound3Regressions(t *testing.T) {
	// 1. Non-existent malibu/auto-zdr is not recognized as a built-in preset.
	if looksLikeAutoRoutingModel("malibu/auto-zdr") {
		t.Fatalf("malibu/auto-zdr must not be recognized as a built-in preset")
	}

	// 2. Non-relay primary + non-equivalent ZDR secondary relay leg excluded under both standard and zdr,
	//    and invalid Relay slug chars are skipped cleanly from allowed_models.
	e := newAutoRoutingHarness(t, true)
	falseVal := false
	extra := []config.RouterBackendModelConfig{
		{
			ID: "equiv/mismatch", UpstreamID: "mismatch-primary",
			ContextWindow: 128000, MaxOutputTokens: 4096, BaseURL: e.otherURL + "/direct", APIKey: "sk-other",
			Upstreams: []config.RouterBackendUpstreamConfig{
				{BaseURL: e.otherURL + "/direct", UpstreamID: "mismatch-primary", ZDR: true, EquivalentGroup: "g1"},
				{BaseURL: e.relayURL + "/_relay/mismatch", UpstreamID: "mismatch-secondary", ZDR: true, EquivalentGroup: "g2", VerifiedEquivalent: &falseVal},
			},
		},
		{
			ID: "bad/slug-chars", UpstreamID: "bad@slug",
			ContextWindow: 128000, MaxOutputTokens: 4096, BaseURL: e.relayURL + "/_relay/bad", APIKey: "sk-relay",
		},
		{
			ID: "bad/leading-dot", UpstreamID: ".leading-dot",
			ContextWindow: 128000, MaxOutputTokens: 4096, BaseURL: e.relayURL + "/_relay/dot", APIKey: "sk-relay",
		},
	}
	e.srv.routerBackend.reloadMu.Lock()
	st := e.srv.routerBackend.currentState()
	next := *st
	next.ordered = append(append([]config.RouterBackendModelConfig(nil), st.ordered...), extra...)
	e.srv.routerBackend.state.Store(&next)
	e.srv.routerBackend.reloadMu.Unlock()

	for _, hdr := range []map[string]string{nil, {"X-Malibu-Trust": "zdr"}} {
		e.mu.Lock()
		e.resolveCalls = nil
		e.resolveResp = map[string]any{
			"selected_model":     "gemini-4-neon",
			"reason":             "cold-start",
			"selector_canonical": "aa:50+zdr:balanced",
			"modifiers":          map[string]any{"zdr": true},
		}
		e.mu.Unlock()
		rec := e.postChat(`{"model":"aa:50+zdr","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, hdr)
		if rec.Code != http.StatusOK {
			t.Fatalf("hdr=%v status=%d body=%s", hdr, rec.Code, rec.Body.String())
		}
		allowed, _ := e.resolveCalls[0]["allowed_models"].([]any)
		if len(allowed) != 1 || allowed[0] != "gemini-4-neon" {
			t.Fatalf("hdr=%v expected only gemini-4-neon (no non-equivalent/bad-slug leak), got %v", hdr, allowed)
		}
	}

	// 3. Explicit aa:50+zdr without X-Malibu-Trust: zdr still requires modifiers.zdr confirmation.
	e.mu.Lock()
	e.resolveResp = map[string]any{
		"selected_model":     "gemini-4-neon",
		"reason":             "cold-start",
		"selector_canonical": "aa:50:balanced",
	}
	admitsBefore := len(e.admits)
	e.mu.Unlock()
	recNoZDR := e.postChat(`{"model":"aa:50+zdr","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if recNoZDR.Code != http.StatusServiceUnavailable || len(e.admits) != admitsBefore {
		t.Fatalf("expected 503 with 0 new admits when +zdr lacks modifiers.zdr, got %d body=%s", recNoZDR.Code, recNoZDR.Body.String())
	}

	// 4. Auto-routed 200 success never writes synthetic /_relay/auto URL into prefixAffinity or breaker state.
	e.mu.Lock()
	e.resolveResp = map[string]any{
		"selected_model":     "claude-sonnet-5.5",
		"reason":             "cold-start",
		"selector_canonical": "aa:50:cheapest",
	}
	e.mu.Unlock()
	recOK := e.postChat(`{"model":"aa:50:cheapest","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if recOK.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", recOK.Code, recOK.Body.String())
	}
	autoURL := e.relayURL + "/_relay/auto"
	e.srv.routerBackend.breakerMu.Lock()
	_, inBreakers := e.srv.routerBackend.breakers[autoURL]
	e.srv.routerBackend.breakerMu.Unlock()
	if inBreakers {
		t.Fatalf("synthetic %s leaked into breakers map", autoURL)
	}
	if pa := e.srv.routerBackend.prefixAffinity; pa != nil {
		pa.mu.Lock()
		for k, elem := range pa.entries {
			ent := elem.Value.(*routedPrefixAffinityEntry)
			if ent.baseURL == autoURL {
				pa.mu.Unlock()
				t.Fatalf("synthetic %s leaked into prefixAffinity[%q]", autoURL, k)
			}
		}
		pa.mu.Unlock()
	}

	// 5. Duplicate, case-variant, empty, and BiDi conversation_id rejected 400 with 0 resolve/admit calls.
	e2 := newAutoRoutingHarness(t, true)
	for _, body := range []string{
		`{"model":"aa:50","conversation_id":"bad\u0000","conversation_id":"ok","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"aa:50","Conversation_ID":"abc","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"aa:50","conversation_id":"","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`,
		"{\"model\":\"aa:50\",\"conversation_id\":\"bad\u202eid\",\"max_tokens\":16,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}",
	} {
		rec := e2.postChat(body, nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for body=%q, got %d body=%s", body, rec.Code, rec.Body.String())
		}
	}
	if len(e2.resolveCalls) != 0 || len(e2.admits) != 0 {
		t.Fatalf("expected 0 resolve and 0 admit calls for invalid conversation_id")
	}

	// 6. Large multimodal data: URL compacted before POSTing to /resolve; uncompactable >1 MiB text rejected 400.
	bigData := "data:image/png;base64," + strings.Repeat("A", 1<<20+4096)
	recMM := e2.postChat(`{"model":"aa:50:cheapest","max_tokens":16,"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"`+bigData+`"}}]}]}`, nil)
	if recMM.Code != http.StatusOK {
		t.Fatalf("expected compacted multimodal auto-route 200, got %d body=%s", recMM.Code, recMM.Body.String())
	}
	rawMsgs, _ := json.Marshal(e2.resolveCalls[0]["messages"])
	if !strings.Contains(string(rawMsgs), "data:image/png;base64,AA==") || len(rawMsgs) > 1024 {
		t.Fatalf("expected compacted data URL in /resolve payload, got len=%d", len(rawMsgs))
	}
	bigText := strings.Repeat("x", autoRoutingMaxResolveBodyBytes+4096)
	e2.mu.Lock()
	e2.resolveCalls = nil
	e2.mu.Unlock()
	recBig := e2.postChat(`{"model":"aa:50:cheapest","max_tokens":16,"messages":[{"role":"user","content":"`+bigText+`"}]}`, nil)
	if recBig.Code != http.StatusBadRequest || len(e2.resolveCalls) != 0 {
		t.Fatalf("expected 400 with 0 resolve calls for oversized text payload, got %d calls=%d", recBig.Code, len(e2.resolveCalls))
	}
	// Dense non-data JSON elements over budget abort cleanly without AST allocation.
	denseMsgs := json.RawMessage("[" + strings.Repeat("{},", 350_000) + "{}]")
	if _, _, ok := compactAutoResolvePayload(denseMsgs, nil); ok {
		t.Fatalf("expected dense oversized messages payload to fail budget check")
	}
	// Oversized selector model rejected with 400 auto_invalid_selector before marshaling /resolve payload.
	recSel := e2.postChat(`{"model":"aa:`+strings.Repeat("5", 200)+`","messages":[{"role":"user","content":"hi"}]}`, nil)
	if recSel.Code != http.StatusBadRequest || !strings.Contains(recSel.Body.String(), "auto_invalid_selector") || len(e2.resolveCalls) != 0 {
		t.Fatalf("expected 400 auto_invalid_selector with 0 resolve calls for oversized selector, got %d calls=%d body=%s", recSel.Code, len(e2.resolveCalls), recSel.Body.String())
	}
	// Oversized scalar max_completion_tokens rejected before marshaling /resolve payload.
	recMCT := e2.postChat(`{"model":"aa:50:cheapest","max_completion_tokens":"`+strings.Repeat("1", 300)+`","messages":[{"role":"user","content":"hi"}]}`, nil)
	if recMCT.Code != http.StatusBadRequest || len(e2.resolveCalls) != 0 {
		t.Fatalf("expected 400 with 0 resolve calls for oversized max_completion_tokens, got %d calls=%d", recMCT.Code, len(e2.resolveCalls))
	}

	// 7. auto_routing_disabled on dispatch does not retry fallback candidate (only 1 admit).
	e3 := newAutoRoutingHarness(t, true)
	e3.mu.Lock()
	e3.failFirstChat = true
	e3.failChatStatus = http.StatusServiceUnavailable
	e3.failChatCode = "auto_routing_disabled"
	e3.mu.Unlock()
	recDisabled := e3.postChat(`{"model":"aa:50:cheapest","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if recDisabled.Code != http.StatusServiceUnavailable || !strings.Contains(recDisabled.Body.String(), "auto_routing_disabled") {
		t.Fatalf("expected 503 auto_routing_disabled, got %d body=%s", recDisabled.Code, recDisabled.Body.String())
	}
	if len(e3.admits) != 1 {
		t.Fatalf("expected exactly 1 admit (no fallback retry on auto_routing_disabled), got %d", len(e3.admits))
	}
}
