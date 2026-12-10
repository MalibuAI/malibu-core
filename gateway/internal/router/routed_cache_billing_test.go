package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestScrubRoutedUsageExtractionAndBounds(t *testing.T) {
	t.Run("openai_prompt_tokens_details", func(t *testing.T) {
		out, p, cached, c, ok := scrubRoutedUsage(json.RawMessage(`{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120,"prompt_tokens_details":{"cached_tokens":80}}`))
		if !ok || p != 100 || cached != 80 || c != 20 {
			t.Fatalf("unexpected result: ok=%v p=%d cached=%d c=%d out=%v", ok, p, cached, c, out)
		}
		details, _ := out["prompt_tokens_details"].(map[string]any)
		if details["cached_tokens"] != int64(80) {
			t.Fatalf("cached_tokens=%v, want 80", details["cached_tokens"])
		}
	})

	t.Run("deepseek_prompt_cache_hit_tokens_fallback", func(t *testing.T) {
		out, p, cached, c, ok := scrubRoutedUsage(json.RawMessage(`{"prompt_tokens":100,"completion_tokens":10,"prompt_cache_hit_tokens":64}`))
		if !ok || p != 100 || cached != 64 || c != 10 {
			t.Fatalf("unexpected result: ok=%v p=%d cached=%d c=%d", ok, p, cached, c)
		}
		details, _ := out["prompt_tokens_details"].(map[string]any)
		if details["cached_tokens"] != int64(64) {
			t.Fatalf("cached_tokens=%v, want 64", details["cached_tokens"])
		}
	})

	t.Run("anthropic_cache_read_input_tokens_fallback", func(t *testing.T) {
		out, p, cached, c, ok := scrubRoutedUsage(json.RawMessage(`{"prompt_tokens":50,"completion_tokens":15,"cache_read_input_tokens":40}`))
		if !ok || p != 50 || cached != 40 || c != 15 {
			t.Fatalf("unexpected result: ok=%v p=%d cached=%d c=%d", ok, p, cached, c)
		}
		details, _ := out["prompt_tokens_details"].(map[string]any)
		if details["cached_tokens"] != int64(40) {
			t.Fatalf("cached_tokens=%v, want 40", details["cached_tokens"])
		}
	})

	t.Run("negative_and_overflow_clamped", func(t *testing.T) {
		outNeg, p, cached, _, ok := scrubRoutedUsage(json.RawMessage(`{"prompt_tokens":50,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":-5}}`))
		if !ok || p != 50 || cached != 0 {
			t.Fatalf("expected negative cached_tokens ignored, got ok=%v p=%d cached=%d", ok, p, cached)
		}
		detailsNeg, _ := outNeg["prompt_tokens_details"].(map[string]any)
		if detailsNeg["cached_tokens"] != int64(0) {
			t.Fatalf("cached_tokens=%v, want 0", detailsNeg["cached_tokens"])
		}

		outOver, p, cached, _, ok := scrubRoutedUsage(json.RawMessage(`{"prompt_tokens":50,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":500}}`))
		if !ok || p != 50 || cached != 50 {
			t.Fatalf("expected overflow cached_tokens clamped to 50, got ok=%v p=%d cached=%d", ok, p, cached)
		}
		detailsOver, _ := outOver["prompt_tokens_details"].(map[string]any)
		if detailsOver["cached_tokens"] != int64(50) {
			t.Fatalf("cached_tokens=%v, want 50", detailsOver["cached_tokens"])
		}
	})
}

func TestRoutedCacheBillingEndToEndEndpoints(t *testing.T) {
	var mu sync.Mutex
	var nextUsage map[string]any
	var closedReqs []routedBillingCloseRequest

	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		u := nextUsage
		mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"id":     "chatcmpl-cache-e2e",
			"object": "chat.completion",
			"model":  "internal-model",
			"choices": []any{
				map[string]any{
					"index":         0,
					"message":       map[string]any{"role": "assistant", "content": "ok"},
					"finish_reason": "stop",
				},
			},
			"usage": u,
		})
	}))
	defer upstreamSrv.Close()

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/routed-billing/admit":
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "rh_cache_e2e", AccountID: "acct-cache-e2e", RequestID: "r1",
				Model: "deepseek/deepseek-v4.1-flash-uncensored", NormalizedModel: "deepseek/deepseek-v4.1-flash-uncensored",
				Funding: "prepaid", Day: "2026-12-09", BoundCredits: 500,
				// A current coordinator returns the hold's cache-hit rate; the
				// gateway sends cached_prompt_tokens only when it is nonzero.
				PromptRatePerMtok: 100, PromptCacheHitRatePerMtok: 25,
			})
		case "/internal/routed-billing/close":
			var req routedBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			closedReqs = append(closedReqs, req)
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 10})
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, testRouterBackendConfig(coordSrv.URL, upstreamSrv.URL))
	if err := store.CreateAccount(context.Background(), storage.Account{
		AccountID:        "acct-cache-e2e",
		Status:           "active",
		QuotaClass:       "default",
		ConcurrencyClass: "default",
		CreatedAt:        fixedNow(),
	}); err != nil {
		t.Fatal(err)
	}
	key, _ := issueKey(t, store, cfg, "acct-cache-e2e")

	// 1. DeepSeek /v1/chat/completions with prompt_cache_hit_tokens.
	mu.Lock()
	nextUsage = map[string]any{"prompt_tokens": 100, "completion_tokens": 20, "prompt_cache_hit_tokens": 90}
	mu.Unlock()
	reqChat := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model":"deepseek/deepseek-v4.1-flash-uncensored",
		"messages":[{"role":"user","content":"hi"}]
	}`))
	reqChat.Header.Set("Authorization", "Bearer "+key)
	recChat := httptest.NewRecorder()
	h.ServeHTTP(recChat, reqChat)
	if recChat.Code != http.StatusOK {
		t.Fatalf("chat status=%d body=%s", recChat.Code, recChat.Body.String())
	}
	if !strings.Contains(recChat.Body.String(), `"cached_tokens":90`) {
		t.Fatalf("chat response missing cached_tokens:90: %s", recChat.Body.String())
	}

	// 2. Anthropic /v1/messages with cache_read_input_tokens.
	mu.Lock()
	nextUsage = map[string]any{"prompt_tokens": 100, "completion_tokens": 20, "cache_read_input_tokens": 75}
	mu.Unlock()
	reqMsg := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{
		"model":"deepseek/deepseek-v4.1-flash-uncensored",
		"max_tokens":128,
		"messages":[{"role":"user","content":"hi"}]
	}`))
	reqMsg.Header.Set("Authorization", "Bearer "+key)
	reqMsg.Header.Set("x-api-key", key)
	recMsg := httptest.NewRecorder()
	h.ServeHTTP(recMsg, reqMsg)
	if recMsg.Code != http.StatusOK {
		t.Fatalf("messages status=%d body=%s", recMsg.Code, recMsg.Body.String())
	}
	var msgOut struct {
		Usage map[string]int64 `json:"usage"`
	}
	if err := json.Unmarshal(recMsg.Body.Bytes(), &msgOut); err != nil {
		t.Fatal(err)
	}
	if msgOut.Usage["input_tokens"] != 25 || msgOut.Usage["cache_read_input_tokens"] != 75 || msgOut.Usage["output_tokens"] != 20 {
		t.Fatalf("unexpected /v1/messages usage: %+v", msgOut.Usage)
	}

	// 3. OpenAI /v1/responses with adversarial cached_tokens > prompt_tokens (clamped to prompt_tokens).
	mu.Lock()
	nextUsage = map[string]any{
		"prompt_tokens":     60,
		"completion_tokens": 10,
		"prompt_tokens_details": map[string]any{
			"cached_tokens": 999,
		},
	}
	mu.Unlock()
	reqResp := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{
		"model":"deepseek/deepseek-v4.1-flash-uncensored",
		"input":"hi"
	}`))
	reqResp.Header.Set("Authorization", "Bearer "+key)
	recResp := httptest.NewRecorder()
	h.ServeHTTP(recResp, reqResp)
	if recResp.Code != http.StatusOK {
		t.Fatalf("responses status=%d body=%s", recResp.Code, recResp.Body.String())
	}
	if !strings.Contains(recResp.Body.String(), `"cached_tokens":60`) {
		t.Fatalf("responses did not clamp cached_tokens to 60: %s", recResp.Body.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if len(closedReqs) != 3 {
		t.Fatalf("expected 3 close requests, got %d", len(closedReqs))
	}
	if closedReqs[0].CachedPromptTokens != 90 || closedReqs[1].CachedPromptTokens != 75 || closedReqs[2].CachedPromptTokens != 60 {
		t.Fatalf("unexpected close CachedPromptTokens: %+v", closedReqs)
	}
}
