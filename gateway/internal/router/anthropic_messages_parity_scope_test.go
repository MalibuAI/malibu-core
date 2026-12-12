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

// count_tokens accepts a body that names only the `models` list, as
// /v1/messages does.
func TestCountTokensAcceptsModelsOnlyBody(t *testing.T) {
	if _, terr := estimateAnthropicCountTokens([]byte(`{"models":["anthropic/claude-sonnet-4-5","openai/gpt-6.2-astra"],"messages":[{"role":"user","content":"hi"}]}`)); terr != nil {
		t.Fatalf("models-only body rejected: %+v", terr)
	}
	if _, terr := estimateAnthropicCountTokens([]byte(`{"messages":[{"role":"user","content":"hi"}]}`)); terr == nil {
		t.Fatal("body without model or models must be rejected")
	}
}

func claudeHintsFor(t *testing.T, system string, messages string) *anthropicNativeHints {
	t.Helper()
	var msgs []anthropicInputMessage
	if err := json.Unmarshal([]byte(messages), &msgs); err != nil {
		t.Fatal(err)
	}
	sysCount := 0
	if system != "" {
		sysCount = 1
	}
	return extractAnthropicNativeHints(json.RawMessage(system), nil, msgs, sysCount)
}

// Explicit prompt caching on Claude upstreams is shared account-wide, so
// cache_control is forwarded only behind a per-credential salt placed first.
func TestApplyAnthropicNativeHintsIsolatesPromptCachePerCredential(t *testing.T) {
	hints := claudeHintsFor(t, `[{"type":"text","text":"sys","cache_control":{"type":"ephemeral","ttl":"1h"}}]`,
		`[{"role":"user","content":[{"type":"text","text":"q","cache_control":{"type":"ephemeral"}}]}]`)
	if hints == nil {
		t.Fatal("expected hints")
	}
	build := func(salt string) string {
		out := map[string]any{"messages": []map[string]any{
			{"role": "system", "content": "sys"},
			{"role": "user", "content": "q"},
		}}
		applyAnthropicNativeHints(out, hints, salt)
		b, _ := json.Marshal(out)
		return string(b)
	}
	a, b := build("rk_credential_a"), build("rk_credential_b")
	if !strings.HasPrefix(a, `{"messages":[{"content":[{"text":"[cache scope `) {
		t.Fatalf("salt must be the first system block: %s", a)
	}
	if a == b {
		t.Fatal("two credentials must get different cacheable prefixes")
	}
	if !strings.Contains(a, `"cache_control"`) || strings.Contains(a, `"ttl"`) {
		t.Fatalf("breakpoints must be kept without ttl: %s", a)
	}
	if strings.Contains(a, "rk_credential_a") {
		t.Fatalf("salt text must not reveal the derived key: %s", a)
	}
	unscoped := build("")
	if strings.Contains(unscoped, `"cache_control"`) || strings.Contains(unscoped, "cache scope") {
		t.Fatalf("without a credential scope cache_control must be removed: %s", unscoped)
	}
	if !strings.Contains(unscoped, `"sys"`) || !strings.Contains(unscoped, `"q"`) {
		t.Fatalf("stripping must keep text: %s", unscoped)
	}
	if anthropicCacheSaltFor("", "rk_x") != "" || anthropicCacheSaltFor("key:k1", "rk_x") != "rk_x" {
		t.Fatal("salt is derived only for a scoped credential")
	}
}

// A thinking block with no signature (e.g. from a non-Claude turn) is
// rejected by Claude, so that message keeps the reasoning_content fallback.
func TestExtractAnthropicNativeHintsDropsUnsignedThinking(t *testing.T) {
	unsigned := claudeHintsFor(t, "", `[{"role":"user","content":"q"},{"role":"assistant","content":[{"type":"thinking","thinking":"t","signature":""},{"type":"text","text":"a"}]}]`)
	if unsigned != nil && len(unsigned.assistantThinkingBlocks) > 0 {
		t.Fatalf("unsigned thinking must not be forwarded: %+v", unsigned.assistantThinkingBlocks)
	}
	redacted := claudeHintsFor(t, "", `[{"role":"user","content":"q"},{"role":"assistant","content":[{"type":"thinking","thinking":"t","signature":"sig"},{"type":"redacted_thinking","data":""},{"type":"text","text":"a"}]}]`)
	if redacted != nil && len(redacted.assistantThinkingBlocks) > 0 {
		t.Fatalf("a message with empty redacted_thinking must forward no thinking blocks: %+v", redacted.assistantThinkingBlocks)
	}
	signed := claudeHintsFor(t, "", `[{"role":"user","content":"q"},{"role":"assistant","content":[{"type":"thinking","thinking":"t","signature":"sig"},{"type":"text","text":"a"}]}]`)
	if signed == nil || len(signed.assistantThinkingBlocks[1]) != 1 {
		t.Fatalf("signed thinking must be forwarded: %+v", signed)
	}
}

// The passthrough is decided by the upstream id alone and can be switched off
// per route.
func TestRoutedPayloadAnthropicNativeGate(t *testing.T) {
	hints := claudeHintsFor(t, `[{"type":"text","text":"sys","cache_control":{"type":"ephemeral"}}]`, `[{"role":"user","content":"q"}]`)
	raw := []byte(`{"model":"anthropic/claude-sonnet-4-5","messages":[{"role":"system","content":"sys"},{"role":"user","content":"q"}]}`)
	var chat chatRequest
	if err := json.Unmarshal(raw, &chat); err != nil {
		t.Fatal(err)
	}
	cfg := config.RouterBackendModelConfig{ID: "anthropic/claude-sonnet-4-5", UpstreamID: "anthropic/claude-sonnet-4-5", MaxOutputTokens: 1024, ContextWindow: 32768}
	build := func(cfg config.RouterBackendModelConfig, upstream string) string {
		b, err := buildRoutedRequestPayloadWithHints(raw, chat, cfg, upstream, 128, "rk_k", hints, "rk_k")
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if !strings.Contains(build(cfg, "anthropic/claude-sonnet-4-5"), "cache_control") {
		t.Fatal("Claude upstream should receive cache_control")
	}
	if strings.Contains(build(cfg, "openai/gpt-6.2-astra"), "cache_control") {
		t.Fatal("non-Claude failover leg of a claude catalog model must not receive native fields")
	}
	off := cfg
	off.DisableAnthropicNative = true
	if strings.Contains(build(off, "anthropic/claude-sonnet-4-5"), "cache_control") {
		t.Fatal("disable_anthropic_native must turn the passthrough off")
	}
}
