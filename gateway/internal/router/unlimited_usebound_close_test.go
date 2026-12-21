package router

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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
			if !cl.UseBound || cl.SettleReason != "client_disconnect_without_usage" {
				t.Fatalf("close %d got reason=%q use_bound=%v, want client_disconnect_without_usage/true", i, cl.SettleReason, cl.UseBound)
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
		if !cl.UseBound || cl.SettleReason != "stream_byte_cap_exceeded" {
			t.Fatalf("got reason=%q use_bound=%v, want stream_byte_cap_exceeded/true", cl.SettleReason, cl.UseBound)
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
		if !cl.UseBound || cl.SettleReason != "response_byte_cap_exceeded" {
			t.Fatalf("got reason=%q use_bound=%v, want response_byte_cap_exceeded/true", cl.SettleReason, cl.UseBound)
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
		if !closed[0].UseBound || closed[0].SettleReason != "completed_without_usage" || closed[0].PromptTokens <= 0 || closed[0].CompletionTokens != 2 {
			t.Fatalf("stream completed_without_usage got %+v, want comp=2 prompt>0", closed[0])
		}
		if !closed[1].UseBound || closed[1].SettleReason != "completed_without_usage" || closed[1].PromptTokens <= 0 || closed[1].CompletionTokens != 3 {
			t.Fatalf("non-stream completed_without_usage got %+v, want comp=3 prompt>0", closed[1])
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
		if !cl.UseBound || cl.SettleReason != "client_disconnect_without_usage" || cl.PromptTokens <= 0 || cl.CompletionTokens <= 0 || cl.CompletionTokens >= 131072 {
			t.Fatalf("mid-stream disconnect got %+v", cl)
		}
	})

	t.Run("helper_clamps", func(t *testing.T) {
		if got := routedEstimatedCompTokens(0, 100); got != 0 {
			t.Fatalf("got %d, want 0", got)
		}
		if got := routedEstimatedCompTokens(3000, 100); got != 100 {
			t.Fatalf("got %d, want 100", got)
		}
		if got := routedPromptEstimateForClose([]byte(`{"messages":[{"role":"user","content":"hello world"}]}`), 5, config.RouterBackendModelConfig{}); got != 5 {
			t.Fatalf("got %d, want clamped 5", got)
		}
		if got := routedPromptEstimateForClose(nil, 100, config.RouterBackendModelConfig{}); got != 0 {
			t.Fatalf("got %d, want 0", got)
		}
	})
}
