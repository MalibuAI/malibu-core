package router

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

type failOnDoneWriter struct {
	*httptest.ResponseRecorder
	failOnDone bool
	failAfter  int
	writes     int
}

func (w *failOnDoneWriter) Write(p []byte) (int, error) {
	if w.failOnDone && strings.Contains(string(p), "data: [DONE]") {
		return 0, errors.New("client reset on DONE")
	}
	w.writes++
	if w.failAfter > 0 && w.writes >= w.failAfter {
		return 0, errors.New("client reset mid-stream")
	}
	return w.ResponseRecorder.Write(p)
}

func (w *failOnDoneWriter) Flush() {
	w.ResponseRecorder.Flush()
}

func newUseBoundCloseTestHarness(t *testing.T, handler func(w http.ResponseWriter, r *http.Request)) (http.Handler, *Server, string, string, func() []routedBillingCloseRequest) {
	t.Helper()
	var mu sync.Mutex
	var closed []routedBillingCloseRequest
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 0, UnlimitedApplied: true,
				UnlimitedAgents: 1, UnlimitedLane: unlimitedLaneFast,
			})
		case routedBillingClosePath:
			var req routedBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			closed = append(closed, req)
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"settled": true, "charged_credits": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(coordSrv.Close)

	upstreamSrv := httptest.NewServer(http.HandlerFunc(handler))
	t.Cleanup(upstreamSrv.Close)

	var srv *Server
	models := []config.RouterBackendModelConfig{
		{ID: unlimitedTestModel, UpstreamID: unlimitedTestModel, ContextWindow: 128000, MaxOutputTokens: 131072, BaseURL: upstreamSrv.URL, APIKey: "sk-up"},
	}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Settlement.JournalRecoveryGraceSeconds = 10
		c.Quotas.AccountConcurrency = 4
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, BaseURL: upstreamSrv.URL, APIKey: "sk-up", TimeoutSeconds: 10,
			MaxConcurrency: 16, PerModelConcurrency: 8, CacheKeySecret: "usebound-close-secret",
			BreakerFailureThreshold: 2, BreakerCooldownSeconds: 30, Models: models,
		}
	}, func(s *Server) { srv = s })
	key := createAccountAndKey(t, store, cfg, "acct_usebound_close")
	getClosed := func() []routedBillingCloseRequest {
		mu.Lock()
		defer mu.Unlock()
		out := make([]routedBillingCloseRequest, len(closed))
		copy(out, closed)
		return out
	}
	return h, srv, key, upstreamSrv.URL, getClosed
}

func TestUnlimitedUseBoundCloseReasonsAndEstimates(t *testing.T) {
	t.Run("done_write_error_is_client_disconnect_without_breaker_strike", func(t *testing.T) {
		h, srv, key, endpoint, getClosed := newUseBoundCloseTestHarness(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello world\"},\"finish_reason\":\"stop\"}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		})
		for i := 0; i < 2; i++ {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+unlimitedTestModel+`","stream":true,"max_tokens":65536,"messages":[{"role":"user","content":"say hello"}]}`))
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Content-Type", "application/json")
			rec := &failOnDoneWriter{ResponseRecorder: httptest.NewRecorder(), failOnDone: true}
			h.ServeHTTP(rec, req)
		}
		closed := getClosed()
		if len(closed) != 2 {
			t.Fatalf("expected 2 closes, got %d", len(closed))
		}
		for i, cl := range closed {
			if !cl.UseBound || !cl.UseBoundObserved || cl.SettleReason != "client_disconnect_without_usage" {
				t.Fatalf("close %d got reason=%q use_bound=%v observed=%v, want client_disconnect_without_usage/true/true", i, cl.SettleReason, cl.UseBound, cl.UseBoundObserved)
			}
			// "hello world" = 11 bytes -> ceil(11/3) = 4 est completion tokens (never 65536).
			if cl.PromptTokens <= 0 || cl.CompletionTokens != 4 {
				t.Fatalf("close %d got prompt=%d comp=%d, want >0 and 4", i, cl.PromptTokens, cl.CompletionTokens)
			}
		}
		if srv.routerBackend.breakerOpen(strings.TrimRight(endpoint, "/"), srv.now()) {
			t.Fatal("downstream [DONE] write errors must not trip the upstream breaker")
		}
	})

	t.Run("stream_byte_cap_exceeded_is_distinct_and_keeps_estimates", func(t *testing.T) {
		var hits atomic.Int32
		bigText := strings.Repeat("a", 16000)
		h, srv, key, endpoint, getClosed := newUseBoundCloseTestHarness(t, func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			chunk := fmt.Sprintf("data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"%s\"}}]}\n\n", bigText)
			// Exceed base 16 MiB stream byte cap cleanly without usage.
			for i := 0; i < 1100; i++ {
				if _, err := io.WriteString(w, chunk); err != nil {
					return
				}
			}
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+unlimitedTestModel+`","stream":true,"max_tokens":4096,"messages":[{"role":"user","content":"go"}]}`))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		closed := getClosed()
		if len(closed) != 1 {
			t.Fatalf("expected 1 close, got %d (hits=%d)", len(closed), hits.Load())
		}
		cl := closed[0]
		if !cl.UseBound || !cl.UseBoundObserved || cl.SettleReason != "stream_byte_cap_exceeded" {
			t.Fatalf("got reason=%q use_bound=%v observed=%v, want stream_byte_cap_exceeded/true/true", cl.SettleReason, cl.UseBound, cl.UseBoundObserved)
		}
		if cl.PromptTokens <= 0 || cl.CompletionTokens != 4096 {
			t.Fatalf("expected prompt>0 and comp clamped to max_tokens=4096, got prompt=%d comp=%d", cl.PromptTokens, cl.CompletionTokens)
		}
		if srv.routerBackend.breakerOpen(strings.TrimRight(endpoint, "/"), srv.now()) {
			t.Fatal("stream_byte_cap_exceeded must not trip upstream breaker")
		}
	})

	t.Run("response_byte_cap_exceeded_is_distinct_from_upstream_read_failed", func(t *testing.T) {
		bigContent := strings.Repeat("b", int(routedMaxResponseBytes)+1024)
		h, _, key, _, getClosed := newUseBoundCloseTestHarness(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"`+bigContent+`"},"finish_reason":"stop"}]}`)
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+unlimitedTestModel+`","stream":false,"max_tokens":131072,"messages":[{"role":"user","content":"big"}]}`))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		closed := getClosed()
		if len(closed) != 1 {
			t.Fatalf("expected 1 close, got %d", len(closed))
		}
		cl := closed[0]
		if !cl.UseBound || !cl.UseBoundObserved || cl.SettleReason != "response_byte_cap_exceeded" {
			t.Fatalf("got reason=%q use_bound=%v observed=%v, want response_byte_cap_exceeded/true/true", cl.SettleReason, cl.UseBound, cl.UseBoundObserved)
		}
		if cl.PromptTokens <= 0 || cl.CompletionTokens != 131072 {
			t.Fatalf("unexpected estimates prompt=%d comp=%d, want >0 and clamped 131072", cl.PromptTokens, cl.CompletionTokens)
		}
	})

	t.Run("completed_without_usage_uses_observed_estimates", func(t *testing.T) {
		h, _, key, _, getClosed := newUseBoundCloseTestHarness(t, func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"abcdef\"},\"finish_reason\":\"stop\"}]}\n\n")
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"abcdefghi"},"finish_reason":"stop"}]}`)
		})
		// Streaming without usage: "abcdef" = 6 bytes -> 2 tokens (not 131072).
		reqS := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+unlimitedTestModel+`","stream":true,"max_tokens":131072,"messages":[{"role":"user","content":"hi"}]}`))
		reqS.Header.Set("Authorization", "Bearer "+key)
		reqS.Header.Set("Content-Type", "application/json")
		reqS.Header.Set("Accept", "text/event-stream")
		h.ServeHTTP(httptest.NewRecorder(), reqS)

		// Non-streaming without usage: "abcdefghi" = 9 bytes -> 3 tokens (not 131072).
		reqN := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+unlimitedTestModel+`","stream":false,"max_tokens":131072,"messages":[{"role":"user","content":"hi"}]}`))
		reqN.Header.Set("Authorization", "Bearer "+key)
		reqN.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(httptest.NewRecorder(), reqN)

		closed := getClosed()
		if len(closed) != 2 {
			t.Fatalf("expected 2 closes, got %d", len(closed))
		}
		if !closed[0].UseBound || !closed[0].UseBoundObserved || closed[0].SettleReason != "completed_without_usage" || closed[0].PromptTokens <= 0 || closed[0].CompletionTokens != 2 {
			t.Fatalf("stream completed_without_usage got %+v, want comp=2 prompt>0 observed=true", closed[0])
		}
		if !closed[1].UseBound || !closed[1].UseBoundObserved || closed[1].SettleReason != "completed_without_usage" || closed[1].PromptTokens <= 0 || closed[1].CompletionTokens != 3 {
			t.Fatalf("non-stream completed_without_usage got %+v, want comp=3 prompt>0 observed=true", closed[1])
		}
	})

	t.Run("mid_stream_client_disconnect_without_usage_uses_delivered_bytes", func(t *testing.T) {
		h, _, key, _, getClosed := newUseBoundCloseTestHarness(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"123456789012\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"more\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		})
		// Fail on the 2nd chunk write: first chunk ("123456789012", 12 bytes) was already counted.
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+unlimitedTestModel+`","stream":true,"max_tokens":131072,"messages":[{"role":"user","content":"stream"}]}`))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		rec := &failOnDoneWriter{ResponseRecorder: httptest.NewRecorder(), failAfter: 2}
		h.ServeHTTP(rec, req)

		closed := getClosed()
		if len(closed) != 1 {
			t.Fatalf("expected 1 close, got %d", len(closed))
		}
		cl := closed[0]
		if !cl.UseBound || !cl.UseBoundObserved || cl.SettleReason != "client_disconnect_without_usage" || cl.PromptTokens <= 0 || cl.CompletionTokens <= 0 || cl.CompletionTokens >= 131072 {
			t.Fatalf("mid-stream disconnect got %+v", cl)
		}
		// "123456789012" is 12 digits: calibrated estimator gives >= 10 tokens (0.9x), not 4 (12/3).
		if cl.CompletionTokens < 10 {
			t.Fatalf("expected calibrated digit estimate >=10, got %d", cl.CompletionTokens)
		}
	})

	t.Run("helper_clamps_and_dense_token_calibration", func(t *testing.T) {
		if got := routedEstimatedCompTokens(0, 0, 100); got != 0 {
			t.Fatalf("got %d, want 0", got)
		}
		if got := routedEstimatedCompTokens(3000, 0, 100); got != 100 {
			t.Fatalf("got %d, want 100", got)
		}
		if got := routedPromptEstimateForClose([]byte(`{"messages":[{"role":"user","content":"hello world"}]}`), 5, config.RouterBackendModelConfig{}); got != 5 {
			t.Fatalf("got %d, want clamped 5", got)
		}
		if got := routedPromptEstimateForClose(nil, 100, config.RouterBackendModelConfig{}); got != 0 {
			t.Fatalf("got %d, want 0", got)
		}
		// Dense digits: 300 digits should estimate >= 270 tokens (0.9x), never ~100 (bytes/3).
		digits := strings.Repeat("1234567890", 30)
		denseBody := []byte(`{"messages":[{"role":"user","content":"` + digits + `"}]}`)
		classEst, ok := promptTokenClassEstimate(denseBody, promptTokenCentralWeights)
		if !ok {
			t.Fatal("expected valid JSON for denseBody")
		}
		if got := routedPromptEstimateForClose(denseBody, 10000, config.RouterBackendModelConfig{}); got < classEst || got < 270 {
			t.Fatalf("dense digit prompt estimate got %d, want >= max(%d, 270)", got, classEst)
		}
		// Dense hex/JSON output.
		hexOut := strings.Repeat("0123456789abcdef", 20)
		hexChunk := []byte(`data: {"choices":[{"delta":{"content":"` + hexOut + `"}}]}`)
		hb, hm := routedTextMetrics(hexChunk)
		if hb != int64(len(hexOut)) {
			t.Fatalf("hex bytes got %d, want %d", hb, len(hexOut))
		}
		if got := routedEstimatedCompTokens(hb, hm, 10000); got < (hm+999)/1000 || got <= hb/3+10 {
			t.Fatalf("dense hex output estimate got %d (milli=%d, bytes=%d)", got, hm, hb)
		}
		// Structured thinking_blocks and reasoning_details must be counted.
		thinkChunk := []byte(`data: {"choices":[{"delta":{"thinking_blocks":[{"type":"thinking","thinking":"` + strings.Repeat("9", 120) + `"}],"reasoning_details":[{"type":"reasoning.text","text":"` + strings.Repeat("8", 120) + `"}]}}]}`)
		tb, tm := routedTextMetrics(thinkChunk)
		if tb < 240 || tm < 200_000 {
			t.Fatalf("structured thinking metrics too low: bytes=%d milli=%d", tb, tm)
		}
		if est := routedEstimatedCompTokens(tb, tm, 10000); est < 200 {
			t.Fatalf("structured thinking est tokens got %d, want >=200", est)
		}
	})

	t.Run("responses_adapter_preserves_stream_output_exceeded_on_trailing_data", func(t *testing.T) {
		a := &responsesAdapter{stream: true, streamTerminal: true, streamOutcome: "stream_output_exceeded"}
		a.handleChatStreamLine(`data: {"choices":[{"delta":{"content":"late"}}]}`)
		if a.streamOutcome != "stream_output_exceeded" {
			t.Fatalf("streamOutcome clobbered to %q, want stream_output_exceeded", a.streamOutcome)
		}
		if a.writeErr == nil {
			t.Fatal("expected writeErr for trailing data after terminal")
		}

		b := &responsesAdapter{stream: true, streamTerminal: true}
		b.handleChatStreamLine(`data: {"choices":[{"delta":{"content":"late"}}]}`)
		if b.streamOutcome != "invalid_provider_response" {
			t.Fatalf("empty streamOutcome got %q, want invalid_provider_response", b.streamOutcome)
		}
	})

	t.Run("anthropic_adapter_error_with_write_err_is_not_client_disconnect", func(t *testing.T) {
		// Direct check: when an adapter records an upstream error alongside writeErr,
		// sseErr != nil must classify it as invalid_provider_response (not client_disconnect).
		for _, code := range []string{"malformed", "stream_truncated", "stream_output_exceeded", "response_byte_cap_exceeded"} {
			out := anthropicStreamOutcomeFromTerminalErrorCode(code)
			switch out {
			case "invalid_provider_response", "stream_truncated", "stream_output_exceeded":
			default:
				t.Fatalf("unexpected anthropicStreamOutcomeFromTerminalErrorCode(%q) = %q", code, out)
			}
		}
		if out := gatewayCleanLengthTruncationSettlementOutcome("response_byte_cap_exceeded"); out != "stream_output_exceeded" {
			t.Fatalf("unexpected length truncation outcome %q", out)
		}
		if out := gatewayCleanLengthTruncationSettlementOutcome("stream_output_exceeded"); out != "stream_output_exceeded" {
			t.Fatalf("unexpected length truncation outcome %q", out)
		}
	})

	t.Run("old_coordinator_compat_and_non_unlimited_gate", func(t *testing.T) {
		var mu sync.Mutex
		var bodies []string
		var first atomic.Int32
		coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/poolz":
				writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
			case routedBillingAdmitPath:
				var req routedBillingAdmitRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
					HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
					Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 1000, UnlimitedApplied: false,
				})
			case routedBillingClosePath:
				raw, _ := io.ReadAll(r.Body)
				mu.Lock()
				bodies = append(bodies, string(raw))
				mu.Unlock()
				if strings.Contains(string(raw), `"use_bound_observed":true`) && first.CompareAndSwap(0, 1) {
					writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"code": "invalid_request_body"}})
					return
				}
				writeJSON(w, http.StatusOK, map[string]any{"settled": true})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(coordSrv.Close)
		srv := &Server{cfg: config.Config{Coordinator: config.CoordinatorConfig{BuyerURL: coordSrv.URL, ServiceToken: "svc-tok"}}}
		if _, err := srv.closeRoutedBillingWithResponse(t.Context(), routedBillingCloseRequest{HoldID: "h1", UseBound: true, UseBoundObserved: true, SettleReason: "completed_without_usage"}); err != nil {
			t.Fatalf("expected 400 invalid_request_body compat retry to succeed, got %v", err)
		}
		// Behavioral check: non-Unlimited hold omits use_bound_observed and sends full bound (1024).
		upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`)
		}))
		t.Cleanup(upstreamSrv.Close)
		h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
			c.Coordinator.BuyerURL = coordSrv.URL
			c.Coordinator.OperatorURL = coordSrv.URL
			c.Coordinator.ServiceToken = "svc-tok"
			c.Settlement.JournalRecoveryGraceSeconds = 10
			c.Quotas.AccountConcurrency = 4
			c.RouterBackend = config.RouterBackendConfig{
				Enabled: true, BaseURL: upstreamSrv.URL, APIKey: "sk-up", TimeoutSeconds: 10,
				MaxConcurrency: 16, PerModelConcurrency: 8, CacheKeySecret: "nonunl-secret",
				BreakerFailureThreshold: 2, BreakerCooldownSeconds: 30,
				Models: []config.RouterBackendModelConfig{{ID: unlimitedTestModel, UpstreamID: unlimitedTestModel, ContextWindow: 128000, MaxOutputTokens: 131072, BaseURL: upstreamSrv.URL, APIKey: "sk-up"}},
			}
		}, func(*Server) {})
		key := createAccountAndKey(t, store, cfg, "acct_usebound_prepaid")
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+unlimitedTestModel+`","stream":false,"max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(httptest.NewRecorder(), req)

		mu.Lock()
		got := append([]string(nil), bodies...)
		mu.Unlock()
		if len(got) != 3 || !strings.Contains(got[0], `"use_bound_observed":true`) || strings.Contains(got[1], `"use_bound_observed"`) {
			t.Fatalf("unexpected compat retry bodies: %v", got)
		}
		var preClose routedBillingCloseRequest
		if err := json.Unmarshal([]byte(got[2]), &preClose); err != nil {
			t.Fatalf("decode prepaid close: %v", err)
		}
		if !preClose.UseBound || preClose.UseBoundObserved || strings.Contains(got[2], `"use_bound_observed"`) || preClose.CompletionTokens != 1024 {
			t.Fatalf("non-unlimited close got %+v raw=%s, want UseBound=true UseBoundObserved=false CompletionTokens=1024", preClose, got[2])
		}
	})

	t.Run("mixed_alnum_and_control_chars_do_not_drop", func(t *testing.T) {
		mixed := "a" + strings.Repeat("0", 1000)
		mixedBody := []byte(`{"messages":[{"role":"user","content":"` + mixed + `"}]}`)
		if got := routedPromptEstimateForClose(mixedBody, 10000, config.RouterBackendModelConfig{}); got < 950 {
			t.Fatalf("mixed alnum prompt estimate got %d, want >=950", got)
		}
		mixedChunk := []byte(`data: {"choices":[{"delta":{"content":"` + mixed + `"}}]}`)
		mb, mm := routedTextMetrics(mixedChunk)
		if got := routedEstimatedCompTokens(mb, mm, 10000); got < 950 {
			t.Fatalf("mixed alnum output estimate got %d, want >=950 (bytes=%d milli=%d)", got, mb, mm)
		}
		ctrlPayload, _ := json.Marshal(strings.Repeat("\x01", 200))
		ctrlBody := []byte(`{"messages":[{"role":"user","content":` + string(ctrlPayload) + `}]}`)
		if got := routedPromptEstimateForClose(ctrlBody, 10000, config.RouterBackendModelConfig{}); got < 180 {
			t.Fatalf("control-char prompt estimate got %d, want >=180", got)
		}
		ctrlChunk := []byte(`data: {"choices":[{"delta":{"content":` + string(ctrlPayload) + `}}]}`)
		cb, cm := routedTextMetrics(ctrlChunk)
		if got := routedEstimatedCompTokens(cb, cm, 10000); got < 180 {
			t.Fatalf("control-char output estimate got %d, want >=180 (bytes=%d milli=%d)", got, cb, cm)
		}
		if got := routedUpstreamFaultOutcome("unexpected_new_outcome"); got != "invalid_provider_response" {
			t.Fatalf("got %q, want invalid_provider_response", got)
		}
		if got := routedUpstreamFaultOutcome("  STREAM_TRUNCATED "); got != "stream_truncated" {
			t.Fatalf("got %q, want stream_truncated", got)
		}
	})

	t.Run("adapter_write_err_assignments_contract", func(t *testing.T) {
		fset := token.NewFileSet()
		for _, fname := range []string{"responses.go", "anthropic_messages.go"} {
			file, err := parser.ParseFile(fset, fname, nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", fname, err)
			}
			checked := 0
			ast.Inspect(file, func(n ast.Node) bool {
				block, ok := n.(*ast.BlockStmt)
				if !ok {
					return true
				}
				setsStreamOutcome := false
				ast.Inspect(block, func(sub ast.Node) bool {
					if as, ok := sub.(*ast.AssignStmt); ok {
						for _, lhs := range as.Lhs {
							if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "streamOutcome" {
								setsStreamOutcome = true
							}
						}
					}
					return true
				})
				for _, st := range block.List {
					as, ok := st.(*ast.AssignStmt)
					if !ok {
						continue
					}
					for _, lhs := range as.Lhs {
						sel, ok := lhs.(*ast.SelectorExpr)
						if !ok || sel.Sel.Name != "writeErr" {
							continue
						}
						checked++
						if setsStreamOutcome {
							continue
						}
						isDownstreamWrite := false
						for _, rhs := range as.Rhs {
							switch r := rhs.(type) {
							case *ast.CallExpr:
								if rsel, ok := r.Fun.(*ast.SelectorExpr); ok && rsel.Sel.Name == "Write" {
									isDownstreamWrite = true
								}
							case *ast.Ident:
								isDownstreamWrite = isDownstreamWrite || r.Name == "err"
							case *ast.SelectorExpr:
								isDownstreamWrite = isDownstreamWrite || r.Sel.Name == "ErrShortWrite"
							}
						}
						if !isDownstreamWrite {
							t.Errorf("%s:%d: writeErr assigned without setting streamOutcome and not a direct downstream write", fname, fset.Position(as.Pos()).Line)
						}
					}
				}
				return true
			})
			if checked == 0 {
				t.Fatalf("expected at least one writeErr assignment in %s", fname)
			}
		}
	})

	t.Run("router_backend_close_reasons_match_coordinator_contract", func(t *testing.T) {
		// Keep in sync with coordinator/internal/billing/unlimited_plan.go.
		upstreamFaultReasons := map[string]bool{
			"invalid_provider_response": true,
			"stream_incomplete":         true,
			"stream_truncated":          true,
			"stream_malformed":          true,
			"upstream_read_failed":      true,
			"upstream_parse_failed":     true,
		}
		billableObservedReasons := map[string]bool{
			"client_disconnect_after_dispatch": true,
			"client_disconnect_without_usage":  true,
			"response_byte_cap_exceeded":       true,
			"stream_byte_cap_exceeded":         true,
			"stream_output_exceeded":           true,
			"completed_without_usage":          true,
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, "router_backend.go", nil, 0)
		if err != nil {
			t.Fatalf("parse router_backend.go: %v", err)
		}
		seenObserved := 0
		seenFault := 0
		seenDynamicFault := 0
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			id, ok := call.Fun.(*ast.Ident)
			if !ok {
				return true
			}
			switch id.Name {
			case "closeHoldObserved", "closeHoldObservedWithVisual":
				if len(call.Args) < 4 {
					return true
				}
				reasonArg := call.Args[len(call.Args)-1]
				if lit, ok := reasonArg.(*ast.BasicLit); ok && lit.Kind == token.STRING {
					reason, _ := strconv.Unquote(lit.Value)
					if !billableObservedReasons[reason] {
						t.Errorf("%s:%d: unexpected billable observed reason %q", id.Name, fset.Position(call.Pos()).Line, reason)
					}
					if upstreamFaultReasons[reason] {
						t.Errorf("%s:%d: upstream-fault reason %q must not set use_bound_observed=true", id.Name, fset.Position(call.Pos()).Line, reason)
					}
					seenObserved++
				}
			case "closeHold", "closeHoldWithVisual":
				useBoundIdx := 3
				if id.Name == "closeHoldWithVisual" {
					useBoundIdx = 4
				}
				if len(call.Args) <= useBoundIdx+1 {
					return true
				}
				ub, ok := call.Args[useBoundIdx].(*ast.Ident)
				if !ok || ub.Name != "true" {
					return true
				}
				reasonArg := call.Args[useBoundIdx+1]
				if lit, ok := reasonArg.(*ast.BasicLit); ok && lit.Kind == token.STRING {
					reason, _ := strconv.Unquote(lit.Value)
					if !upstreamFaultReasons[reason] {
						t.Errorf("%s:%d: non-observed use_bound=true reason %q is not in coordinator upstream-fault allowlist", id.Name, fset.Position(call.Pos()).Line, reason)
					}
					seenFault++
				} else if rc, ok := reasonArg.(*ast.CallExpr); ok {
					rid, ok := rc.Fun.(*ast.Ident)
					if !ok || rid.Name != "routedUpstreamFaultOutcome" {
						t.Errorf("%s:%d: dynamic non-observed use_bound=true reason must be wrapped in routedUpstreamFaultOutcome(...)", id.Name, fset.Position(call.Pos()).Line)
					}
					seenDynamicFault++
				} else {
					t.Errorf("%s:%d: dynamic non-observed use_bound=true reason must be wrapped in routedUpstreamFaultOutcome(...)", id.Name, fset.Position(call.Pos()).Line)
				}
			}
			return true
		})
		if seenObserved == 0 || seenFault == 0 || seenDynamicFault < 2 {
			t.Fatalf("AST scan found too few calls: observed=%d fault=%d dynamicFault=%d", seenObserved, seenFault, seenDynamicFault)
		}
	})
}
