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

// The host gateway.yaml can switch the passthrough off for a snapshot route,
// but cannot switch it back on.
func TestHydrateSnapshotKeepsDisableAnthropicNative(t *testing.T) {
	snap := []config.RouterBackendModelConfig{{ID: "anthropic/claude-sonnet-4-5"}, {ID: "anthropic/claude-opus-4-5", DisableAnthropicNative: true}}
	host := []config.RouterBackendModelConfig{{ID: "anthropic/claude-sonnet-4-5", DisableAnthropicNative: true}, {ID: "anthropic/claude-opus-4-5"}}
	out := hydrateSnapshotModelCredentials(host, snap)
	if !out[0].DisableAnthropicNative || !out[1].DisableAnthropicNative {
		t.Fatalf("disable flag must survive hydration from either side: %+v", out)
	}
}

// Tool-level cache_control is never forwarded on any routed surface.
func TestRoutedToolsDropCacheControl(t *testing.T) {
	raw := []any{map[string]any{"type": "function", "cache_control": map[string]any{"type": "ephemeral"},
		"function": map[string]any{"name": "f", "parameters": map[string]any{}, "cache_control": map[string]any{"type": "ephemeral"}}}}
	out, err := validateAndNormalizeRoutedTools(raw, false)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(out)
	if strings.Contains(string(b), "cache_control") || !strings.Contains(string(b), `"name":"f"`) {
		t.Fatalf("tools must drop cache_control and keep the function: %s", b)
	}
	if strings.Contains(mustMarshal(t, raw), "cache_control") == false {
		t.Fatal("input tools must not be mutated")
	}
}

func mustMarshal(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// With no system message, the salt becomes a new leading system message.
func TestAnthropicCacheSaltWithoutSystemMessage(t *testing.T) {
	hints := claudeHintsFor(t, "", `[{"role":"user","content":[{"type":"text","text":"q","cache_control":{"type":"ephemeral"}}]}]`)
	out := map[string]any{"messages": []map[string]any{{"role": "user", "content": "q"}}}
	applyAnthropicNativeHints(out, hints, "rk_a")
	msgs := out["messages"].([]map[string]any)
	if len(msgs) != 2 || msgs[0]["role"] != "system" || !strings.Contains(mustMarshal(t, msgs[1]), "cache_control") {
		t.Fatalf("salt must lead as a system message and the user breakpoint stay on the user message: %s", mustMarshal(t, msgs))
	}
}

// cache_control on thinking blocks is never forwarded, and alone does not
// trigger the salt.
func TestThinkingBlocksNeverCarryCacheControl(t *testing.T) {
	hints := claudeHintsFor(t, "", `[{"role":"user","content":"q"},{"role":"assistant","content":[{"type":"thinking","thinking":"t","signature":"sig","cache_control":{"type":"ephemeral"}},{"type":"text","text":"a"}]}]`)
	out := map[string]any{"messages": []map[string]any{{"role": "user", "content": "q"}, {"role": "assistant", "content": "a"}}}
	applyAnthropicNativeHints(out, hints, "rk_a")
	b := mustMarshal(t, out)
	if strings.Contains(b, "cache_control") || strings.Contains(b, "cache scope") || !strings.Contains(b, `"signature":"sig"`) {
		t.Fatalf("thinking must be forwarded without cache_control or salt: %s", b)
	}
}

// A provider resending the full signature must not corrupt it.
func TestAppendThinkingSignatureDoesNotDuplicate(t *testing.T) {
	a := newAnthropicMessagesAdapter(nil, "", nil)
	a.appendThinkingSignature("a")
	a.appendThinkingSignature("ab")
	if a.thinkingSignature != "aab" {
		t.Fatalf("short chunks must append: %q", a.thinkingSignature)
	}
	full := "EqQBCkYIBhgCIkCsignaturepart"
	b := newAnthropicMessagesAdapter(nil, "", nil)
	b.appendThinkingSignature(full[:20])
	b.appendThinkingSignature(full[20:])
	if b.thinkingSignature != full {
		t.Fatalf("chunked signature = %q", b.thinkingSignature)
	}
	b.appendThinkingSignature(full)
	if b.thinkingSignature != full {
		t.Fatalf("repeated full signature = %q", b.thinkingSignature)
	}
}

// Structured thinking from a non-Claude upstream never reaches /v1/messages
// buyers as signed or redacted blocks.
func TestNonClaudeLegDoesNotSurfaceStructuredThinking(t *testing.T) {
	body := []byte(`{"id":"x","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"hi","reasoning_signature":"sig","reasoning_details":[{"type":"reasoning.encrypted","data":"blob"}]}}]}`)
	clean, _, _, _, _, _, _, err := normalizeRoutedCompletionJSONDetailed(body, "m", "id", config.IsAnthropicClaudeModel("openai/gpt-6.2-astra"))
	if err != nil {
		t.Fatal(err)
	}
	for _, leaked := range []string{"reasoning_details", "blob", "reasoning_signature"} {
		if strings.Contains(string(clean), leaked) {
			t.Fatalf("non-Claude leg leaked %q: %s", leaked, clean)
		}
	}
	keep, _, _, _, _, _, _, err := normalizeRoutedCompletionJSONDetailed(body, "m", "id", config.IsAnthropicClaudeModel("anthropic/claude-sonnet-4-5"))
	if err != nil || !strings.Contains(string(keep), "reasoning_details") {
		t.Fatalf("Claude leg must keep structured thinking: %s %v", keep, err)
	}
}

// Signatures and redacted reasoning are surfaced only when the routed lane
// marked the serving upstream as Claude; fleet providers never get them through.
func TestAdapterStructuredThinkingOffByDefault(t *testing.T) {
	body := []byte(`{"id":"x","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"hi","reasoning_content":"plain","reasoning_signature":"sig","thinking_blocks":[{"type":"redacted_thinking","data":"blob"}]}}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	a := newAnthropicMessagesAdapter(nil, "id", nil)
	a.thinkingRequested = true
	out, err := a.translateNonStreamingResponse(body)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "blob") || strings.Contains(string(out), "redacted_thinking") || strings.Contains(string(out), `"sig"`) {
		t.Fatalf("fleet response must not surface structured thinking: %s", out)
	}
	if !strings.Contains(string(out), "plain") {
		t.Fatalf("plain reasoning must still be returned: %s", out)
	}
	a2 := newAnthropicMessagesAdapter(nil, "id", nil)
	a2.thinkingRequested = true
	a2.structuredThinkingAllowed = true
	out2, err := a2.translateNonStreamingResponse(body)
	if err != nil || !strings.Contains(string(out2), "redacted_thinking") {
		t.Fatalf("Claude leg must surface structured thinking: %s %v", out2, err)
	}
}

// Claude rejects cache_control on empty text, including empty tool results.
func TestEmptyTextNeverCarriesCacheControl(t *testing.T) {
	hints := claudeHintsFor(t, "", `[{"role":"user","content":"q"},{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"f","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"","cache_control":{"type":"ephemeral"}},{"type":"text","text":"","cache_control":{"type":"ephemeral"}}]}]`)
	if hints != nil && len(hints.msgCacheControls) > 0 {
		t.Fatalf("empty text / tool_result must not keep cache_control: %+v", hints.msgCacheControls)
	}
}
