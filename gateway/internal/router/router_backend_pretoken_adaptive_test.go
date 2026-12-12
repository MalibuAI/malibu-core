package router

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func boolPtrTest(v bool) *bool {
	return &v
}

func newAdaptiveTestCoordServer(t *testing.T) (*httptest.Server, *sync.Mutex, *[]routedBillingCloseRequest, *int) {
	t.Helper()
	var mu sync.Mutex
	var closed []routedBillingCloseRequest
	var admits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			admits++
			mu.Unlock()
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID:          "hold-" + req.RequestID,
				AccountID:       req.AccountID,
				RequestID:       req.RequestID,
				Model:           req.Model,
				NormalizedModel: config.NormalizeModelKey(req.Model),
				Funding:         "prepaid",
				Day:             req.Day,
				BoundCredits:    500,
			})
		case routedBillingClosePath:
			var req routedBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			closed = append(closed, req)
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &mu, &closed, &admits
}

func TestPreFirstTokenSSEDeferralFailoverKeepaliveAndErrorStatuses(t *testing.T) {
	var primaryMode atomic.Value
	primaryMode.Store("sse_init_error_after_keepalive")
	var fallbackMode atomic.Value
	fallbackMode.Store("ok_with_keepalive")
	var primaryHits, fallbackHits atomic.Int32

	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		switch primaryMode.Load().(string) {
		case "http_429":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"rate limited upstream secret"}}`)
		case "http_503":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"message":"backend busy"}}`)
		case "sse_init_error_after_keepalive":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, ": VENDOR PROCESSING\n\n")
			_, _ = io.WriteString(w, "data: {\"id\":\"p1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n")
			_, _ = io.WriteString(w, ": keepalive\n\n")
			_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"secret vendor explosion\",\"code\":429}}\n\n")
		case "sse_eof_before_token":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, ": keepalive\n\n")
			_, _ = io.WriteString(w, "data: {\"id\":\"p2\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n")
		case "sse_overflow_metadata":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			for i := 0; i < 6; i++ {
				_, _ = io.WriteString(w, "data: {\"id\":\"p3\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n")
			}
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case "sse_empty_done":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}
	}))
	defer primarySrv.Close()

	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackHits.Add(1)
		switch fallbackMode.Load().(string) {
		case "ok_with_keepalive":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, ": pre-token keepalive\n\n")
			_, _ = io.WriteString(w, "data: {\"id\":\"fb1\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n")
			_, _ = io.WriteString(w, ": mid keepalive\n\n")
			_, _ = io.WriteString(w, "data: {\"id\":\"fb1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"from-fallback\"}}]}\n\n")
			_, _ = io.WriteString(w, ": post-token keepalive\n\n")
			_, _ = io.WriteString(w, "data: {\"id\":\"fb1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":4,\"total_tokens\":15}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case "reasoning_only_chunk":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, ": pre-token keepalive\n\n")
			_, _ = io.WriteString(w, "data: {\"id\":\"r1\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"thinking-step\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"id\":\"r1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"answer\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":4,\"total_tokens\":15}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case "empty_choices_ping_then_token":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"id\":\"e1\",\"choices\":[]}\n\n")
			_, _ = io.WriteString(w, "data: {\"id\":\"e1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"from-fallback\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":4,\"total_tokens\":15}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case "http_429":
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"fallback 429"}}`)
		case "sse_init_error":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, ": keepalive\n\n")
			_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"all broken\"}}\n\n")
		}
	}))
	defer fallbackSrv.Close()

	coordSrv, closedMu, closed, _ := newAdaptiveTestCoordServer(t)

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coordSrv.URL, primarySrv.URL)(c)
		c.RouterBackend.BreakerFailureThreshold = 20
		c.RouterBackend.PreTokenBufferChunks = 3
		c.RouterBackend.Models = []config.RouterBackendModelConfig{{
			ID:              "openai/gpt-6.2-astra",
			UpstreamID:      "openai/gpt-6.2-astra",
			MaxOutputTokens: 2048,
			ContextWindow:   131072,
			Tools:           true,
			Reasoning:       true,
			ResponseFormat:  true,
			Upstreams: []config.RouterBackendUpstreamConfig{
				{BaseURL: primarySrv.URL, APIKey: "pk", UpstreamID: "openai/gpt-6.2-astra"},
				{BaseURL: fallbackSrv.URL, APIKey: "fk", UpstreamID: "openai/gpt-6.2-astra"},
			},
		}}
	})
	key := createAccountAndKey(t, store, cfg, "acct-pretoken")

	postChatSSE := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"openai/gpt-6.2-astra","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Pre-token SSE errors/EOF/overflow/empty-DONE all defer 200 OK, strip
	// keepalives, replay buffered role metadata once fallback emits token, and succeed.
	for _, mode := range []string{
		"sse_init_error_after_keepalive",
		"sse_eof_before_token",
		"sse_overflow_metadata",
		"sse_empty_done",
		"http_503",
	} {
		primaryMode.Store(mode)
		rec := postChatSSE()
		body := rec.Body.String()
		if rec.Code != http.StatusOK {
			t.Fatalf("mode %s expected 200 failover, got %d body=%s", mode, rec.Code, body)
		}
		if strings.Contains(body, "keepalive") || strings.Contains(body, "VENDOR PROCESSING") || strings.Contains(body, "secret vendor") {
			t.Fatalf("mode %s leaked keepalive or pre-token error into stream:\n%s", mode, body)
		}
		if !strings.Contains(body, `"role":"assistant"`) || !strings.Contains(body, `"content":"from-fallback"`) || !strings.Contains(body, "data: [DONE]") {
			t.Fatalf("mode %s missing replayed role chunk, token content, or [DONE]:\n%s", mode, body)
		}
	}

	// 2. Empty choices:[] heartbeat and reasoning_content-only first token work cleanly on /v1/messages & /v1/responses.
	primaryMode.Store("sse_eof_before_token")
	fallbackMode.Store("empty_choices_ping_then_token")
	reqMsgPing := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"openai/gpt-6.2-astra","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	reqMsgPing.Header.Set("Content-Type", "application/json")
	reqMsgPing.Header.Set("X-Api-Key", key)
	reqMsgPing.Header.Set("Anthropic-Version", "2023-06-01")
	recMsgPing := httptest.NewRecorder()
	h.ServeHTTP(recMsgPing, reqMsgPing)
	if recMsgPing.Code != http.StatusOK || !strings.Contains(recMsgPing.Body.String(), "event: message_stop") || !strings.Contains(recMsgPing.Body.String(), "from-fallback") {
		t.Fatalf("/v1/messages pre-token empty choices heartbeat failed: %d body=%s", recMsgPing.Code, recMsgPing.Body.String())
	}

	fallbackMode.Store("reasoning_only_chunk")
	reqRespReasoning := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"openai/gpt-6.2-astra","store":false,"stream":true,"input":"hi"}`))
	reqRespReasoning.Header.Set("Content-Type", "application/json")
	reqRespReasoning.Header.Set("Authorization", "Bearer "+key)
	recRespReasoning := httptest.NewRecorder()
	h.ServeHTTP(recRespReasoning, reqRespReasoning)
	if recRespReasoning.Code != http.StatusOK || !strings.Contains(recRespReasoning.Body.String(), "thinking-step") || !strings.Contains(recRespReasoning.Body.String(), "response.completed") {
		t.Fatalf("/v1/responses reasoning-only first chunk failed: %d body=%s", recRespReasoning.Code, recRespReasoning.Body.String())
	}

	fallbackMode.Store("ok_with_keepalive")
	reqResp := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"openai/gpt-6.2-astra","store":false,"stream":true,"input":"hi"}`))
	reqResp.Header.Set("Content-Type", "application/json")
	reqResp.Header.Set("Authorization", "Bearer "+key)
	recResp := httptest.NewRecorder()
	h.ServeHTTP(recResp, reqResp)
	if recResp.Code != http.StatusOK || !strings.Contains(recResp.Body.String(), "response.completed") || !strings.Contains(recResp.Body.String(), "from-fallback") {
		t.Fatalf("/v1/responses pre-token failover failed: %d body=%s", recResp.Code, recResp.Body.String())
	}

	reqMsg := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"openai/gpt-6.2-astra","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	reqMsg.Header.Set("Content-Type", "application/json")
	reqMsg.Header.Set("X-Api-Key", key)
	reqMsg.Header.Set("Anthropic-Version", "2023-06-01")
	recMsg := httptest.NewRecorder()
	h.ServeHTTP(recMsg, reqMsg)
	if recMsg.Code != http.StatusOK || !strings.Contains(recMsg.Body.String(), "event: message_stop") || !strings.Contains(recMsg.Body.String(), "from-fallback") {
		t.Fatalf("/v1/messages pre-token failover failed: %d body=%s", recMsg.Code, recMsg.Body.String())
	}

	// 3. All upstreams failing pre-token returns canonical HTTP 502 (NOT broken 200 SSE)
	// and settles hold with 0 credits.
	primaryMode.Store("sse_eof_before_token")
	fallbackMode.Store("sse_init_error")
	recAll502 := postChatSSE()
	if recAll502.Code != http.StatusBadGateway {
		t.Fatalf("all-failed pre-token expected HTTP 502, got %d body=%s", recAll502.Code, recAll502.Body.String())
	}
	assertErrorCode(t, recAll502.Body.String(), "routed_backend_unavailable")
	if strings.Contains(recAll502.Body.String(), "all broken") {
		t.Fatalf("all-failed 502 leaked raw upstream message: %s", recAll502.Body.String())
	}

	// 4. First upstream 429 attempt returns scrubbed 502 routed_backend_unavailable (matching #59 sanitization contract)
	// while triggering Retry-After / streak preemptive cooldown; next request sheds cleanly via HTTP 429 routed_backend_busy with Retry-After!
	primaryMode.Store("sse_init_error_after_keepalive")
	fallbackMode.Store("http_429")
	recFirst429 := postChatSSE()
	if recFirst429.Code != http.StatusBadGateway {
		t.Fatalf("attempted 429s expected sanitized HTTP 502, got %d body=%s", recFirst429.Code, recFirst429.Body.String())
	}
	assertErrorCode(t, recFirst429.Body.String(), "routed_backend_unavailable")
	if strings.Contains(recFirst429.Body.String(), "fallback 429") || strings.Contains(recFirst429.Body.String(), "secret vendor") {
		t.Fatalf("429 leaked raw upstream error: %s", recFirst429.Body.String())
	}
	// Trigger primary cooldown too if needed via Retry-After http_429, then verify preemptive 429 shed + Retry-After header.
	primaryMode.Store("http_429")
	_ = postChatSSE()
	recAll429 := postChatSSE()
	if recAll429.Code != http.StatusTooManyRequests || recAll429.Header().Get("Retry-After") == "" {
		t.Fatalf("preemptive cooldown shed expected HTTP 429 with Retry-After, got %d hdr=%v body=%s", recAll429.Code, recAll429.Header(), recAll429.Body.String())
	}
	assertErrorCode(t, recAll429.Body.String(), "routed_backend_busy")

	closedMu.Lock()
	defer closedMu.Unlock()
	if len(*closed) != 11 {
		t.Fatalf("expected 11 closes (preemptive 429 shed avoids hold admit), got %d", len(*closed))
	}
	// First 9 succeeded on fallback with (11, 4). Next 2 attempted failures settled with 0 tokens and UseBound:false.
	for i := 0; i < 9; i++ {
		if (*closed)[i].PromptTokens != 11 || (*closed)[i].CompletionTokens != 4 || (*closed)[i].UseBound || (*closed)[i].SettleReason != "completed" {
			t.Fatalf("close[%d] expected completed (11,4), got %+v", i, (*closed)[i])
		}
	}
	for i := 9; i < 11; i++ {
		if (*closed)[i].PromptTokens != 0 || (*closed)[i].CompletionTokens != 0 || (*closed)[i].UseBound {
			t.Fatalf("all-failed close[%d] must settle 0 credits without UseBound, got %+v", i, (*closed)[i])
		}
	}
}

func TestAdaptiveScoringHysteresisAndPreemptive429Cooldown(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	getNow := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		now = now.Add(d)
		nowMu.Unlock()
	}

	var modeA, modeB atomic.Value
	modeA.Store("ok")
	modeB.Store("ok")
	var hitsA, hitsB atomic.Int32
	var retryAfterA atomic.Value
	retryAfterA.Store("")

	makeSrv := func(name string, mode *atomic.Value, hits *atomic.Int32, ra *atomic.Value) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			switch mode.Load().(string) {
			case "429":
				if ra != nil {
					if hv, _ := ra.Load().(string); hv != "" {
						w.Header().Set("Retry-After", hv)
					}
				}
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"error":"rate limit"}`)
			case "502":
				w.WriteHeader(http.StatusBadGateway)
				_, _ = io.WriteString(w, `{"error":"bad gateway"}`)
			default:
				writeJSON(w, http.StatusOK, map[string]any{
					"id": "up-" + name, "object": "chat.completion", "model": "openai/gpt-6.2-astra",
					"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "from-" + name}, "finish_reason": "stop"}},
					"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 2, "total_tokens": 7},
				})
			}
		}))
	}
	srvA := makeSrv("A", &modeA, &hitsA, &retryAfterA)
	defer srvA.Close()
	srvB := makeSrv("B", &modeB, &hitsB, nil)
	defer srvB.Close()

	coordSrv, _, _, admits := newAdaptiveTestCoordServer(t)

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coordSrv.URL, srvA.URL)(c)
		c.RouterBackend.BreakerFailureThreshold = 5
		c.RouterBackend.RateLimitCooldownSeconds = 10
		c.RouterBackend.Models = []config.RouterBackendModelConfig{{
			ID:              "openai/gpt-6.2-astra",
			UpstreamID:      "openai/gpt-6.2-astra",
			MaxOutputTokens: 2048,
			ContextWindow:   131072,
			Upstreams: []config.RouterBackendUpstreamConfig{
				{BaseURL: srvA.URL, APIKey: "ka", UpstreamID: "openai/gpt-6.2-astra"},
				{BaseURL: srvB.URL, APIKey: "kb", UpstreamID: "openai/gpt-6.2-astra"},
			},
		}}
	}, WithNow(getNow))
	key := createAccountAndKey(t, store, cfg, "acct-adaptive")

	postOnce := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"openai/gpt-6.2-astra","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Small latency delta stays below hysteresis margin -> sticky KV locality keeps hitting A.
	mgr := newRouterBackendManager(cfg.RouterBackend, cfg.Auth.KeyHashSecret, cfg.NonStreamRequestTimeout())
	mCfg := cfg.RouterBackend.Models[0]
	targets := mgr.upstreamsFor(mCfg)
	mgr.recordAdaptiveOutcome(mCfg, srvA.URL, true, 0, 220, getNow())
	mgr.recordAdaptiveOutcome(mCfg, srvA.URL, true, 0, 220, getNow())
	mgr.recordAdaptiveOutcome(mCfg, srvB.URL, true, 0, 150, getNow())
	mgr.recordAdaptiveOutcome(mCfg, srvB.URL, true, 0, 150, getNow())
	ordered, _, _ := mgr.selectTargetsForAttempt(mCfg, targets, getNow())
	if ordered[0].baseURL != srvA.URL {
		t.Fatalf("expected KV hysteresis to keep incumbent A despite tiny latency delta, got %s", ordered[0].baseURL)
	}

	// 2. Once A degrades cleanly (> hysteresis margin), B becomes sticky primary.
	for i := 0; i < 4; i++ {
		mgr.recordAdaptiveOutcome(mCfg, srvA.URL, false, 1.0, 4000, getNow())
	}
	ordered, _, _ = mgr.selectTargetsForAttempt(mCfg, targets, getNow())
	if ordered[0].baseURL != srvB.URL {
		t.Fatalf("expected degraded A to switch sticky primary to B, got %s", ordered[0].baseURL)
	}

	// 3. End-to-end Preemptive 429 cooldown with Retry-After:
	// First request hits A -> A returns 429 Retry-After: 30 -> failover to B succeeds.
	// Second request MUST skip A (0 hits to A) and go directly to B.
	retryAfterA.Store("30")
	modeA.Store("429")
	rec1 := postOnce()
	if rec1.Code != http.StatusOK || !strings.Contains(rec1.Body.String(), "from-B") {
		t.Fatalf("req1 expected failover to B, got %d %s", rec1.Code, rec1.Body.String())
	}
	aHitsAfter1 := hitsA.Load()
	bHitsAfter1 := hitsB.Load()

	rec2 := postOnce()
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), "from-B") {
		t.Fatalf("req2 expected direct route to B while A cooled, got %d %s", rec2.Code, rec2.Body.String())
	}
	if hitsA.Load() != aHitsAfter1 || hitsB.Load() != bHitsAfter1+1 {
		t.Fatalf("expected 0 hits to cooled A (%d -> %d) and +1 to B (%d -> %d)", aHitsAfter1, hitsA.Load(), bHitsAfter1, hitsB.Load())
	}

	// 4. If B ALSO returns 429 (cooldown triggers for B), next request when ALL
	// candidates are in preemptive 429 cooldown returns 429 routed_backend_busy
	// WITHOUT creating a billing hold or hitting upstream servers.
	modeB.Store("429")
	// 2 rapid 429s without Retry-After trigger preemptive cooldown on B (attempted calls sanitize upstream 429 -> 502).
	if rec := postOnce(); rec.Code != http.StatusBadGateway {
		t.Fatalf("expected sanitized 502 on B 429 #1, got %d", rec.Code)
	}
	if rec := postOnce(); rec.Code != http.StatusBadGateway {
		t.Fatalf("expected sanitized 502 on B 429 #2, got %d", rec.Code)
	}
	admitsBeforeCooldownShed := *admits
	hitsABeforeShed := hitsA.Load()
	hitsBBeforeShed := hitsB.Load()
	recShed := postOnce()
	if recShed.Code != http.StatusTooManyRequests {
		t.Fatalf("all-cooled expected HTTP 429, got %d %s", recShed.Code, recShed.Body.String())
	}
	assertErrorCode(t, recShed.Body.String(), "routed_backend_busy")
	if *admits != admitsBeforeCooldownShed || hitsA.Load() != hitsABeforeShed || hitsB.Load() != hitsBBeforeShed {
		t.Fatalf("all-cooled shed must fail before billing admit or upstream hits: admits %d->%d hitsA %d->%d hitsB %d->%d",
			admitsBeforeCooldownShed, *admits, hitsABeforeShed, hitsA.Load(), hitsBBeforeShed, hitsB.Load())
	}

	// 5. Advancing clock past Retry-After + cooldown recovers both upstreams cleanly.
	modeA.Store("ok")
	modeB.Store("ok")
	advance(120 * time.Second)
	recRecovered := postOnce()
	if recRecovered.Code != http.StatusOK {
		t.Fatalf("expected recovery after cooldown expiry, got %d %s", recRecovered.Code, recRecovered.Body.String())
	}
}

func TestPromptBucketedTTFTCutoffAndFastFailover(t *testing.T) {
	// Direct formula check: <5 samples unlearned; >=5 computes max(mean+3sigma, p99)+1000ms.
	if _, ok := computeLearnedTTFTCutoffMs([]float64{10, 20, 30, 40}); ok {
		t.Fatal("expected computeLearnedTTFTCutoffMs=false with <5 samples")
	}
	samples := []float64{100, 100, 100, 100, 100}
	if cutoff, ok := computeLearnedTTFTCutoffMs(samples); !ok || math.Abs(cutoff-1100.0) > 1e-6 {
		t.Fatalf("uniform samples cutoff=(%v,%v), want (1100,true)", cutoff, ok)
	}
	skewed := []float64{10, 10, 10, 10, 10, 10, 10, 10, 10, 500}
	cutoffSkew, ok := computeLearnedTTFTCutoffMs(skewed)
	if !ok || cutoffSkew < 1400 || cutoffSkew > 1700 {
		t.Fatalf("expected max(mean+3sigma,p99)+1000 in ~1500ms range, got %v ok=%v", cutoffSkew, ok)
	}

	var primaryHang atomic.Bool
	hangRelease := make(chan struct{})
	defer close(hangRelease)
	var primaryHits, backupHits atomic.Int32

	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if primaryHang.Load() {
			_, _ = io.WriteString(w, ": stalled keepalive\n\n")
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			select {
			case <-hangRelease:
			case <-r.Context().Done():
			}
			return
		}
		_, _ = io.WriteString(w, "data: {\"id\":\"p\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"fast-p\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"id\":\"p\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":8,\"completion_tokens\":2,\"total_tokens\":10}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer primarySrv.Close()
	defer primarySrv.CloseClientConnections()

	backupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backupHits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"id\":\"b\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"from-backup-after-ttft\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"id\":\"b\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":8,\"completion_tokens\":4,\"total_tokens\":12}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer backupSrv.Close()

	coordSrv, closedMu, closed, _ := newAdaptiveTestCoordServer(t)

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coordSrv.URL, primarySrv.URL)(c)
		c.RouterBackend.HeaderTimeoutSeconds = 12
		c.RouterBackend.BreakerFailureThreshold = 20
		c.RouterBackend.Models = []config.RouterBackendModelConfig{{
			ID:                   "openai/gpt-6.2-astra",
			UpstreamID:           "openai/gpt-6.2-astra",
			MaxOutputTokens:      2048,
			ContextWindow:        131072,
			HeaderTimeoutSeconds: 12,
			Upstreams: []config.RouterBackendUpstreamConfig{
				{BaseURL: primarySrv.URL, APIKey: "kp", UpstreamID: "openai/gpt-6.2-astra", HeaderTimeoutSeconds: 12},
				{BaseURL: backupSrv.URL, APIKey: "kb", UpstreamID: "openai/gpt-6.2-astra", HeaderTimeoutSeconds: 12},
			},
		}}
	})
	key := createAccountAndKey(t, store, cfg, "acct-ttft")

	// Train bucket 0 (short prompt <= 1024 tokens) with 5 fast primary responses (~1.01s cutoff).
	for i := 0; i < 5; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"openai/gpt-6.2-astra","stream":true,"messages":[{"role":"user","content":"short"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "fast-p") {
			t.Fatalf("warmup %d failed: %d %s", i, rec.Code, rec.Body.String())
		}
	}

	// Now hang primary on a short-bucket prompt -> learned TTFT cutoff (~1.0s)
	// must abort long before 12s header_timeout_s and fail over transparently to backup.
	primaryHang.Store(true)
	start := time.Now()
	reqHang := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"openai/gpt-6.2-astra","stream":true,"messages":[{"role":"user","content":"short-hung"}]}`))
	reqHang.Header.Set("Content-Type", "application/json")
	reqHang.Header.Set("Authorization", "Bearer "+key)
	recHang := httptest.NewRecorder()
	h.ServeHTTP(recHang, reqHang)
	elapsed := time.Since(start)
	if recHang.Code != http.StatusOK || !strings.Contains(recHang.Body.String(), "from-backup-after-ttft") {
		t.Fatalf("hung TTFT failover failed: %d %s", recHang.Code, recHang.Body.String())
	}
	if elapsed > 4*time.Second {
		t.Fatalf("learned TTFT cutoff took too long (%v); expected ~1s abort well under 12s timeout", elapsed)
	}
	if backupHits.Load() != 1 {
		t.Fatalf("expected 1 backup hit after TTFT failover, got %d", backupHits.Load())
	}

	// Medium prompt bucket (>1024 tokens) has 0 samples so cutoff stays 12s (independent bucket).
	mgr := newRouterBackendManager(cfg.RouterBackend, cfg.Auth.KeyHashSecret, cfg.NonStreamRequestTimeout())
	for i := 0; i < 6; i++ {
		mgr.recordTTFT(cfg.RouterBackend.Models[0], primarySrv.URL, 100, 15*time.Millisecond, time.Now())
	}
	shortCutoff := mgr.effectiveTTFTCutoff(cfg.RouterBackend.Models[0], mgr.upstreamsFor(cfg.RouterBackend.Models[0])[0], true, 100)
	medCutoff := mgr.effectiveTTFTCutoff(cfg.RouterBackend.Models[0], mgr.upstreamsFor(cfg.RouterBackend.Models[0])[0], true, 4096)
	if shortCutoff > 2*time.Second || medCutoff != 12*time.Second {
		t.Fatalf("expected short learned (~1s) and medium unlearned (12s), got short=%v med=%v", shortCutoff, medCutoff)
	}

	closedMu.Lock()
	if len(*closed) != 6 || (*closed)[5].CompletionTokens != 4 || (*closed)[5].SettleReason != "completed" {
		closedMu.Unlock()
		t.Fatalf("unexpected billing closes: %+v", *closed)
	}
	closedMu.Unlock()
}

func TestStrictModelEquivalenceGatingAndHedgedRacing(t *testing.T) {
	// 1. Verify UpstreamsEquivalent + config validation rules.
	m := config.RouterBackendModelConfig{ID: "openai/gpt-6.2-astra", UpstreamID: "openai/gpt-6.2-astra"}
	uCanon := config.RouterBackendUpstreamConfig{BaseURL: "https://a.example", UpstreamID: "openai/gpt-6.2-astra"}
	uAlias := config.RouterBackendUpstreamConfig{BaseURL: "https://b.example", UpstreamID: "gpt-6.2-astra"}
	uOther := config.RouterBackendUpstreamConfig{BaseURL: "https://c.example", UpstreamID: "qwen/qwen-4-35b-a3b-uncensored"}
	uOptOut := config.RouterBackendUpstreamConfig{BaseURL: "https://d.example", UpstreamID: "openai/gpt-6.2-astra", VerifiedEquivalent: boolPtrTest(false)}
	uGrpA := config.RouterBackendUpstreamConfig{BaseURL: "https://e.example", UpstreamID: "alt-a", EquivalentGroup: "astra-fp8", VerifiedEquivalent: boolPtrTest(true)}
	uGrpA2 := config.RouterBackendUpstreamConfig{BaseURL: "https://f.example", UpstreamID: "alt-b", EquivalentGroup: "ASTRA-FP8"}
	uGrpB := config.RouterBackendUpstreamConfig{BaseURL: "https://g.example", UpstreamID: "alt-c", EquivalentGroup: "astra-bf16"}

	if !config.UpstreamsEquivalent(m, uCanon, uAlias) {
		t.Fatal("expected canonical and normalized alias upstream IDs to be model-equivalent")
	}
	if config.UpstreamsEquivalent(m, uCanon, uOther) {
		t.Fatal("expected distinct model families not to be model-equivalent")
	}
	if config.UpstreamsEquivalent(m, uCanon, uOptOut) {
		t.Fatal("expected VerifiedEquivalent:false to reject equivalence")
	}
	if !config.UpstreamsEquivalent(m, uGrpA, uGrpA2) || config.UpstreamsEquivalent(m, uGrpA, uGrpB) {
		t.Fatal("expected EquivalentGroup matching/mismatching parity")
	}

	// 2. Non-equivalent pair must NOT promote secondary in adaptive scoring, MUST NOT
	// tighten TTFT early abort, MUST NOT be included when StrictEquivalenceGating=true,
	// and MUST NOT launch hedged secondary requests.
	var hedgeNonEquivHits atomic.Int32
	slowPrimary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(120 * time.Millisecond)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"id\":\"sp\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"slow-primary\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"id\":\"sp\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":6,\"completion_tokens\":3,\"total_tokens\":9}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer slowPrimary.Close()
	nonEquivSec := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hedgeNonEquivHits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"id\":\"ns\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"wrong-model\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer nonEquivSec.Close()

	coordSrv, _, _, _ := newAdaptiveTestCoordServer(t)

	// (a) Non-equivalent hedged config: secondary must get 0 hits; adaptive keeps primary first.
	hNonEq, storeNE, _, cfgNE := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coordSrv.URL, slowPrimary.URL)(c)
		c.RouterBackend.HedgedRacingDelayMs = 20
		c.RouterBackend.Models = []config.RouterBackendModelConfig{{
			ID: "openai/gpt-6.2-astra", UpstreamID: "openai/gpt-6.2-astra",
			MaxOutputTokens: 2048, ContextWindow: 131072,
			Upstreams: []config.RouterBackendUpstreamConfig{
				{BaseURL: slowPrimary.URL, APIKey: "k1", UpstreamID: "openai/gpt-6.2-astra", HeaderTimeoutSeconds: 5},
				{BaseURL: nonEquivSec.URL, APIKey: "k2", UpstreamID: "qwen/qwen-4-35b-a3b-uncensored", HeaderTimeoutSeconds: 5},
			},
		}}
	})
	keyNE := createAccountAndKey(t, storeNE, cfgNE, "acct-ne")
	mgrNE := newRouterBackendManager(cfgNE.RouterBackend, cfgNE.Auth.KeyHashSecret, cfgNE.NonStreamRequestTimeout())
	for i := 0; i < 6; i++ {
		mgrNE.recordTTFT(cfgNE.RouterBackend.Models[0], slowPrimary.URL, 100, 5*time.Millisecond, time.Now())
		mgrNE.recordAdaptiveOutcome(cfgNE.RouterBackend.Models[0], slowPrimary.URL, false, 1.0, 500, time.Now())
		mgrNE.recordAdaptiveOutcome(cfgNE.RouterBackend.Models[0], nonEquivSec.URL, true, 0, 5, time.Now())
	}
	orderedNE, _, _ := mgrNE.selectTargetsForAttempt(cfgNE.RouterBackend.Models[0], mgrNE.upstreamsFor(cfgNE.RouterBackend.Models[0]), time.Now())
	if orderedNE[0].baseURL != slowPrimary.URL {
		t.Fatalf("adaptive scorer promoted non-equivalent upstream: %+v", orderedNE)
	}
	if ttftNE := mgrNE.effectiveTTFTCutoff(cfgNE.RouterBackend.Models[0], orderedNE[0], false, 100); ttftNE != 5*time.Second {
		t.Fatalf("expected full 5s header timeout without equivalent fallback, got %v", ttftNE)
	}

	// StrictEquivalenceGating:true drops non-equivalent target from fallback list entirely.
	cfgStrict := cfgNE
	cfgStrict.RouterBackend.StrictEquivalenceGating = boolPtrTest(true)
	mgrStrict := newRouterBackendManager(cfgStrict.RouterBackend, cfgStrict.Auth.KeyHashSecret, cfgStrict.NonStreamRequestTimeout())
	if got := mgrStrict.filterEligibleTargets(cfgStrict.RouterBackend.Models[0], mgrStrict.upstreamsFor(cfgStrict.RouterBackend.Models[0])); len(got) != 1 {
		t.Fatalf("StrictEquivalenceGating expected non-equivalent target filtered out, got %d", len(got))
	}

	reqNE := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"openai/gpt-6.2-astra","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	reqNE.Header.Set("Content-Type", "application/json")
	reqNE.Header.Set("Authorization", "Bearer "+keyNE)
	recNE := httptest.NewRecorder()
	hNonEq.ServeHTTP(recNE, reqNE)
	if recNE.Code != http.StatusOK || !strings.Contains(recNE.Body.String(), "slow-primary") || hedgeNonEquivHits.Load() != 0 {
		t.Fatalf("non-equivalent pair must not hedge-race: code=%d hits=%d body=%s", recNE.Code, hedgeNonEquivHits.Load(), recNE.Body.String())
	}

	// (b) Verified equivalent pair with HedgedRacingDelayMs=20 races and delivers
	// multi-chunk live SSE stream without cancelling winning request context (C-1).
	fastMultiChunk := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		_, _ = io.WriteString(w, "data: {\"id\":\"fe\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"fast-hedged-chunk1 \"}}]}\n\n")
		if fl != nil {
			fl.Flush()
		}
		time.Sleep(25 * time.Millisecond)
		_, _ = io.WriteString(w, "data: {\"id\":\"fe\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"chunk2\"}}]}\n\n")
		if fl != nil {
			fl.Flush()
		}
		time.Sleep(25 * time.Millisecond)
		_, _ = io.WriteString(w, "data: {\"id\":\"fe\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":6,\"completion_tokens\":4,\"total_tokens\":10}}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer fastMultiChunk.Close()

	hEq, storeEq, _, cfgEq := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coordSrv.URL, slowPrimary.URL)(c)
		c.RouterBackend.HedgedRacingDelayMs = 20
		c.RouterBackend.Models = []config.RouterBackendModelConfig{{
			ID: "openai/gpt-6.2-astra", UpstreamID: "openai/gpt-6.2-astra",
			MaxOutputTokens: 2048, ContextWindow: 131072,
			Upstreams: []config.RouterBackendUpstreamConfig{
				{BaseURL: slowPrimary.URL, APIKey: "k1", UpstreamID: "openai/gpt-6.2-astra", HeaderTimeoutSeconds: 5},
				{BaseURL: fastMultiChunk.URL, APIKey: "k2", UpstreamID: "gpt-6.2-astra", HeaderTimeoutSeconds: 5},
			},
		}}
	})
	keyEq := createAccountAndKey(t, storeEq, cfgEq, "acct-eq")
	reqEq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"openai/gpt-6.2-astra","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	reqEq.Header.Set("Content-Type", "application/json")
	reqEq.Header.Set("Authorization", "Bearer "+keyEq)
	recEq := httptest.NewRecorder()
	hEq.ServeHTTP(recEq, reqEq)
	if recEq.Code != http.StatusOK || !strings.Contains(recEq.Body.String(), "fast-hedged-chunk1 ") || !strings.Contains(recEq.Body.String(), "chunk2") || !strings.Contains(recEq.Body.String(), "data: [DONE]") {
		t.Fatalf("equivalent multi-chunk hedged race failed/truncated: %d %s", recEq.Code, recEq.Body.String())
	}

	// (c) Validate invalid adaptive/TTFT config rejection.
	badCfg := cfgEq
	badCfg.RouterBackend.TTFTMinCutoffMs = 2000
	badCfg.RouterBackend.TTFTMaxCutoffMs = 1000
	if err := badCfg.Validate(); err == nil || !strings.Contains(fmt.Sprint(err), "ttft_min_cutoff_ms") {
		t.Fatalf("expected invalid TTFT min > max config error, got %v", err)
	}
}

func TestAuditEdgeCasesStickyNonEquivSingleHeaderAndHedgedParity(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	// 1. Non-equivalent fallback must not hijack stickyPrimary during temporary outage of U0,
	// and U2 (equiv) stays ahead of U1 (non-equiv) while U0 recovers to primary on return.
	mMixed := config.RouterBackendModelConfig{
		ID:              "openai/gpt-6.2-astra",
		UpstreamID:      "openai/gpt-6.2-astra",
		MaxOutputTokens: 2048,
		ContextWindow:   131072,
		Upstreams: []config.RouterBackendUpstreamConfig{
			{BaseURL: "https://u0.example", APIKey: "k", UpstreamID: "openai/gpt-6.2-astra"},
			{BaseURL: "https://u1.example", APIKey: "k", UpstreamID: "qwen/qwen-4-35b-a3b-uncensored"},
			{BaseURL: "https://u2.example", APIKey: "k", UpstreamID: "gpt-6.2-astra"},
		},
	}
	baseCfg := config.RouterBackendConfig{Enabled: true, BreakerFailureThreshold: 1, BreakerCooldownSeconds: 30}
	mgr := newRouterBackendManager(baseCfg, "sec", 30*time.Second)
	rawTargets := mgr.upstreamsFor(mMixed)
	// Trip breaker on U0 temporarily.
	mgr.recordFailure("https://u0.example", now)
	ordOutage, _, _ := mgr.selectTargetsForAttempt(mMixed, rawTargets, now)
	if len(ordOutage) != 2 || ordOutage[0].baseURL != "https://u2.example" || ordOutage[1].baseURL != "https://u1.example" {
		t.Fatalf("expected equivalent U2 ahead of non-equivalent U1 while U0 down, got %+v", ordOutage)
	}
	// Trip U2 too so only non-equivalent U1 stays active -> stickyPrimary must NOT latch onto U1!
	mgr.recordFailure("https://u2.example", now)
	ordOnlyNonEquiv, _, _ := mgr.selectTargetsForAttempt(mMixed, rawTargets, now)
	if len(ordOnlyNonEquiv) != 1 || ordOnlyNonEquiv[0].baseURL != "https://u1.example" {
		t.Fatalf("expected only U1 active, got %+v", ordOnlyNonEquiv)
	}
	// Recover U0 -> must reclaim primary cleanly, not remain stuck behind U1!
	mgr.recordSuccess("https://u0.example")
	ordRec, _, _ := mgr.selectTargetsForAttempt(mMixed, rawTargets, now)
	if ordRec[0].baseURL != "https://u0.example" {
		t.Fatalf("recovered equivalent U0 blocked by non-equivalent sticky hijack: %+v", ordRec)
	}

	// 2. allBreakersOpen respects filterEligibleTargets (StrictEquivalenceGating / VerifiedEquivalent:false).
	cfgStrict := baseCfg
	cfgStrict.StrictEquivalenceGating = boolPtrTest(true)
	mgrStrict := newRouterBackendManager(cfgStrict, "sec", 30*time.Second)
	mgrStrict.recordFailure("https://u0.example", now)
	mgrStrict.recordSuccess("https://u2.example")
	if mgrStrict.allBreakersOpen(mMixed, now) {
		t.Fatal("expected allBreakersOpen=false when equivalent U2 is healthy")
	}
	mgrStrict.recordFailure("https://u2.example", now)
	if !mgrStrict.allBreakersOpen(mMixed, now) {
		t.Fatal("expected allBreakersOpen=true when all eligible equivalent upstreams broken (even if filtered U1 closed)")
	}

	// 3. Single-upstream / discovered route (header_timeout_s == 0) must NOT get 15s TTFT cap
	// when !hasEquivalentFallback, and TTFTMaxCutoffMs > 15000 must be honored cleanly.
	cfgNoHeader := baseCfg
	mgrSingle := newRouterBackendManager(cfgNoHeader, "sec", 30*time.Second)
	singleTarget := routedUpstreamTarget{baseURL: "https://single.example", upstreamID: "openai/gpt-6.2-astra", headerTimeout: 0}
	if d := mgrSingle.effectiveTTFTCutoff(mMixed, singleTarget, false, 100); d != 0 {
		t.Fatalf("single-upstream unset header_timeout expected 0 cutoff, got %v", d)
	}
	cfgLargeCap := baseCfg
	cfgLargeCap.TTFTMaxCutoffMs = 45000
	mgrLargeCap := newRouterBackendManager(cfgLargeCap, "sec", 30*time.Second)
	if d := mgrLargeCap.effectiveTTFTCutoff(mMixed, singleTarget, false, 100); d != 45*time.Second {
		t.Fatalf("expected TTFTMaxCutoffMs=45000 honored without 15s clip, got %v", d)
	}

	// 4. parseRetryAfterDuration integer overflow guard + PreTokenBufferBytes overflow + overOutputCap early stop.
	if got := parseRetryAfterDuration("92233720370", now); got != maxRateLimitRetryAfter {
		t.Fatalf("huge Retry-After expected %v, got %v", maxRateLimitRetryAfter, got)
	}
	byteStream := io.NopCloser(strings.NewReader("data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"tok\"}}]}\n\n"))
	if _, err := probeRoutedSSEPreToken(context.Background(), byteStream, time.Second, time.Now(), "openai/gpt-6.2-astra", "chatcmpl-1", 10, 1024, 16, 20, false, false); err == nil {
		t.Fatal("expected PreTokenBufferBytes overflow error when maxBufferedBytes=20")
	}

	// Verify overOutputCap early-stop when first token chunk already exceeds maxOutputTokens.
	bigUsageStream := io.NopCloser(strings.NewReader(
		"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":99}}\n\n" +
			"data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"extra\"}}]}\n\n" +
			"data: [DONE]\n\n",
	))
	probeRes, err := probeRoutedSSEPreToken(context.Background(), bigUsageStream, time.Second, time.Now(), "openai/gpt-6.2-astra", "chatcmpl-2", 10, 8192, 16, 1024, false, false)
	if err != nil || !probeRes.overOutputCap || probeRes.compTok != 10 {
		t.Fatalf("expected overOutputCap=true and compTok=10, got over=%v compTok=%d err=%v", probeRes.overOutputCap, probeRes.compTok, err)
	}

	// 5. Hedged pair client 413 rejection returns 413 immediately without hitting secondary or tripping breaker.
	var hedgeSecHits atomic.Int32
	srv413 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		_, _ = io.WriteString(w, `{"error":"too big"}`)
	}))
	defer srv413.Close()
	srvSec := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hedgeSecHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srvSec.Close()
	coordSrv, _, _, _ := newAdaptiveTestCoordServer(t)
	h413, st413, _, cfg413 := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coordSrv.URL, srv413.URL)(c)
		c.RouterBackend.HedgedRacingDelayMs = 50
		c.RouterBackend.Models = []config.RouterBackendModelConfig{{
			ID: "openai/gpt-6.2-astra", UpstreamID: "openai/gpt-6.2-astra",
			MaxOutputTokens: 2048, ContextWindow: 131072,
			Upstreams: []config.RouterBackendUpstreamConfig{
				{BaseURL: srv413.URL, APIKey: "k1", UpstreamID: "openai/gpt-6.2-astra", HeaderTimeoutSeconds: 5},
				{BaseURL: srvSec.URL, APIKey: "k2", UpstreamID: "openai/gpt-6.2-astra", HeaderTimeoutSeconds: 5},
			},
		}}
	})
	key413 := createAccountAndKey(t, st413, cfg413, "acct-413")
	req413 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"openai/gpt-6.2-astra","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req413.Header.Set("Content-Type", "application/json")
	req413.Header.Set("Authorization", "Bearer "+key413)
	rec413 := httptest.NewRecorder()
	h413.ServeHTTP(rec413, req413)
	if rec413.Code != http.StatusRequestEntityTooLarge || hedgeSecHits.Load() != 0 {
		t.Fatalf("hedged 413 expected 413 with 0 secondary hits, got %d hits=%d body=%s", rec413.Code, hedgeSecHits.Load(), rec413.Body.String())
	}

	// 6. Hedged secondary non-failover 400 short-circuit cancels slow primary without striking primary's breaker or adaptive score.
	var slowPriCalls atomic.Int32
	slowPriSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := slowPriCalls.Add(1)
		if n == 1 {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(400 * time.Millisecond):
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"id\":\"p\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"pri-ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer slowPriSrv.Close()
	badSecSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"invalid request"}`)
	}))
	defer badSecSrv.Close()
	coordSec400, _, _, _ := newAdaptiveTestCoordServer(t)
	hSec400, stSec400, _, cfgSec400 := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coordSec400.URL, slowPriSrv.URL)(c)
		c.RouterBackend.BreakerFailureThreshold = 1
		c.RouterBackend.BreakerCooldownSeconds = 30
		c.RouterBackend.HedgedRacingDelayMs = 15
		c.RouterBackend.Models = []config.RouterBackendModelConfig{{
			ID: "openai/gpt-6.2-astra", UpstreamID: "openai/gpt-6.2-astra",
			MaxOutputTokens: 2048, ContextWindow: 131072,
			Upstreams: []config.RouterBackendUpstreamConfig{
				{BaseURL: slowPriSrv.URL, APIKey: "k1", UpstreamID: "openai/gpt-6.2-astra", HeaderTimeoutSeconds: 5},
				{BaseURL: badSecSrv.URL, APIKey: "k2", UpstreamID: "openai/gpt-6.2-astra", HeaderTimeoutSeconds: 5},
			},
		}}
	})
	keySec400 := createAccountAndKey(t, stSec400, cfgSec400, "acct-sec400")
	reqSec400 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"openai/gpt-6.2-astra","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	reqSec400.Header.Set("Content-Type", "application/json")
	reqSec400.Header.Set("Authorization", "Bearer "+keySec400)
	recSec400 := httptest.NewRecorder()
	hSec400.ServeHTTP(recSec400, reqSec400)
	if recSec400.Code != http.StatusBadRequest {
		t.Fatalf("hedged secondary 400 expected 400, got %d body=%s", recSec400.Code, recSec400.Body.String())
	}
	// Follow-up request must still find primary breaker closed and win cleanly without 30s cooldown.
	reqFollow := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"openai/gpt-6.2-astra","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	reqFollow.Header.Set("Content-Type", "application/json")
	reqFollow.Header.Set("Authorization", "Bearer "+keySec400)
	recFollow := httptest.NewRecorder()
	hSec400.ServeHTTP(recFollow, reqFollow)
	if recFollow.Code != http.StatusOK || !strings.Contains(recFollow.Body.String(), "pri-ok") {
		t.Fatalf("primary breaker should remain closed after sibling 4xx cancel; got %d body=%s", recFollow.Code, recFollow.Body.String())
	}

	// 7. Anthropic /v1/messages pre-token multi-choice chunk fails over cleanly instead of committing 200 and charging UseBound=true.
	multiChoiceSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"id\":\"mc1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a\"}},{\"index\":1,\"delta\":{\"content\":\"b\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer multiChoiceSrv.Close()
	singleChoiceSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"id\":\"sc1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"safe-msg\"}}]}\n\n"+
			"data: {\"id\":\"sc1\",\"choices\":[{\"index\":0,\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":2}}\n\n"+
			"data: [DONE]\n\n")
	}))
	defer singleChoiceSrv.Close()
	coordMsg, msgMu, msgClosed, _ := newAdaptiveTestCoordServer(t)
	hMsg, stMsg, _, cfgMsg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coordMsg.URL, multiChoiceSrv.URL)(c)
		c.RouterBackend.Models = []config.RouterBackendModelConfig{{
			ID: "openai/gpt-6.2-astra", UpstreamID: "openai/gpt-6.2-astra",
			MaxOutputTokens: 2048, ContextWindow: 131072,
			Upstreams: []config.RouterBackendUpstreamConfig{
				{BaseURL: multiChoiceSrv.URL, APIKey: "k1", UpstreamID: "openai/gpt-6.2-astra"},
				{BaseURL: singleChoiceSrv.URL, APIKey: "k2", UpstreamID: "openai/gpt-6.2-astra"},
			},
		}}
	})
	keyMsg := createAccountAndKey(t, stMsg, cfgMsg, "acct-msg-multichoice")
	reqMsg := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"openai/gpt-6.2-astra","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	reqMsg.Header.Set("Content-Type", "application/json")
	reqMsg.Header.Set("Authorization", "Bearer "+keyMsg)
	recMsg := httptest.NewRecorder()
	hMsg.ServeHTTP(recMsg, reqMsg)
	if recMsg.Code != http.StatusOK || !strings.Contains(recMsg.Body.String(), "safe-msg") {
		t.Fatalf("/v1/messages multi-choice pre-token failover expected 200 with safe-msg, got %d body=%s", recMsg.Code, recMsg.Body.String())
	}
	msgMu.Lock()
	lastMsgClose := (*msgClosed)[len(*msgClosed)-1]
	msgMu.Unlock()
	if lastMsgClose.UseBound {
		t.Fatalf("expected UseBound=false clean settlement on /v1/messages failover, got %+v", lastMsgClose)
	}

	// Single multi-choice upstream must fail pre-token with 502 and zero-credit close (UseBound=false).
	coordMsgOnly, msgOnlyMu, msgOnlyClosed, _ := newAdaptiveTestCoordServer(t)
	hMsgOnly, stMsgOnly, _, cfgMsgOnly := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coordMsgOnly.URL, multiChoiceSrv.URL)(c)
		c.RouterBackend.Models = []config.RouterBackendModelConfig{{
			ID: "openai/gpt-6.2-astra", UpstreamID: "openai/gpt-6.2-astra",
			MaxOutputTokens: 2048, ContextWindow: 131072,
			Upstreams: []config.RouterBackendUpstreamConfig{{BaseURL: multiChoiceSrv.URL, APIKey: "k1", UpstreamID: "openai/gpt-6.2-astra"}},
		}}
	})
	keyMsgOnly := createAccountAndKey(t, stMsgOnly, cfgMsgOnly, "acct-msg-only-mc")
	reqMsgOnly := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"openai/gpt-6.2-astra","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	reqMsgOnly.Header.Set("Content-Type", "application/json")
	reqMsgOnly.Header.Set("Authorization", "Bearer "+keyMsgOnly)
	recMsgOnly := httptest.NewRecorder()
	hMsgOnly.ServeHTTP(recMsgOnly, reqMsgOnly)
	if recMsgOnly.Code != http.StatusBadGateway {
		t.Fatalf("/v1/messages single multi-choice expected 502, got %d body=%s", recMsgOnly.Code, recMsgOnly.Body.String())
	}
	msgOnlyMu.Lock()
	lastOnlyClose := (*msgOnlyClosed)[len(*msgOnlyClosed)-1]
	msgOnlyMu.Unlock()
	if lastOnlyClose.UseBound {
		t.Fatalf("expected UseBound=false when single multi-choice upstream fails pre-token, got %+v", lastOnlyClose)
	}

	// 8. earliestRateLimitRetryAfterSeconds ignores hard-broken (breakerOpen) upstreams.
	mgrRetry := newRouterBackendManager(baseCfg, "sec", 30*time.Second)
	mgrRetry.breakerMu.Lock()
	stBroken := mgrRetry.breakerState("https://u0.example")
	stBroken.openUntil = now.Add(30 * time.Second)
	stBroken.rateLimitUntil = now.Add(2 * time.Second)
	stCool := mgrRetry.breakerState("https://u2.example")
	stCool.rateLimitUntil = now.Add(18 * time.Second)
	mgrRetry.breakerMu.Unlock()
	if got := mgrRetry.earliestRateLimitRetryAfterSeconds(mMixed, now); got != 18 {
		t.Fatalf("expected Retry-After to skip broken upstream and return 18, got %d", got)
	}
}
