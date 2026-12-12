package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// /v1/chat/completions keeps its response shape: upstream structured thinking
// (thinking_blocks, reasoning_details) is consumed only by the /v1/messages
// adapter and never forwarded to chat-completions buyers.
func TestRoutedChatCompletionsDoesNotExposeStructuredThinking(t *testing.T) {
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case "/internal/routing":
			writeJSON(w, http.StatusOK, map[string]any{"sticky": map[string]any{"enabled": false, "ttl_seconds": 1800}})
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{HoldID: "hold-1", BoundCredits: 1000, Funding: "prepaid", Day: req.Day})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordSrv.Close()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"id": "up", "object": "chat.completion", "created": 1700000000, "model": "anthropic/claude-sonnet-4-5",
			"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{
				"role": "assistant", "content": "answer",
				"thinking_blocks":   []any{map[string]any{"type": "thinking", "thinking": "private", "signature": "sig_secret"}},
				"reasoning_details": []any{map[string]any{"type": "reasoning.encrypted", "data": "enc_secret"}},
			}}},
			"usage": map[string]any{"prompt_tokens": 5, "completion_tokens": 2, "total_tokens": 7},
		})
	}))
	defer up.Close()
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = coordSrv.URL
		cfg.Coordinator.OperatorURL = coordSrv.URL
		cfg.RouterBackend.Enabled = true
		cfg.RouterBackend.TimeoutSeconds = 5
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{{
			ID: "anthropic/claude-sonnet-4-5", UpstreamID: "anthropic/claude-sonnet-4-5", BaseURL: up.URL,
			MaxOutputTokens: 1024, ContextWindow: 32768,
		}}
	})
	key := createAccountAndKey(t, store, cfg, "acct-chat-thinking-scope")
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"anthropic/claude-sonnet-4-5","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "answer") {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, leaked := range []string{"thinking_blocks", "reasoning_details", "sig_secret", "enc_secret"} {
		if strings.Contains(rec.Body.String(), leaked) {
			t.Fatalf("chat completions response exposes %q: %s", leaked, rec.Body.String())
		}
	}
}

// A body valid for /v1/messages, including the `models` fallback list, is
// also accepted by /v1/messages/count_tokens.
func TestCountTokensAcceptsModelsFallbackList(t *testing.T) {
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = "http://coordinator.test"
		c.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusInternalServerError, nil, "should never dispatch"), nil
	})}))
	key := createAccountAndKey(t, store, cfg, "acct_count_tokens_models")
	req := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(
		`{"model":"anthropic/claude-sonnet-4-5","models":["anthropic/claude-sonnet-4-5","openai/gpt-6.2-astra"],"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", key)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "input_tokens") {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
}
