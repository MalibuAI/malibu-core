package router

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func TestReasoningModelSuffixAliasesEndToEnd(t *testing.T) {
	var (
		mu                   sync.Mutex
		upstreamReqs         []map[string]any
		coordChatReqs        []map[string]any
		admitModels          []string
		admitMaxOutputTokens []int64
		failFirstRouted      bool
	)

	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(raw, &req)
		reqModel, _ := req["model"].(string)
		mu.Lock()
		upstreamReqs = append(upstreamReqs, req)
		shouldFail := failFirstRouted && strings.Contains(strings.ToLower(reqModel), "claude-opus-5.5")
		mu.Unlock()

		if shouldFail {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "temporary"})
			return
		}
		msg := map[string]any{"role": "assistant", "content": "ok"}
		if req["reasoning_effort"] != nil {
			msg["reasoning_content"] = "step1"
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id":      "chatcmpl_alias_routed",
			"object":  "chat.completion",
			"created": 1796000200,
			"model":   reqModel,
			"choices": []any{map[string]any{
				"index":         0,
				"finish_reason": "stop",
				"message":       msg,
			}},
			"usage": map[string]any{"prompt_tokens": 8, "completion_tokens": 4, "total_tokens": 12},
		})
	}))
	defer upstreamSrv.Close()

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{
				"object": "list",
				"data": []any{
					// Normalized-key collision canary: "qwen/qwen3.8-27b-free" normalizes to "qwen3.8-27b"
					// and appears first; exact entry "qwen3.8-27b" below must keep its own efforts.
					map[string]any{
						"id":       "qwen/qwen3.8-27b-free",
						"object":   "model",
						"owned_by": "macprovider",
						"capabilities": map[string]any{
							"tools":                       true,
							"reasoning":                   true,
							"response_format":             true,
							"vision":                      false,
							"context_length":              65536,
							"tool_choice":                 []any{"auto"},
							"supported_reasoning_efforts": []any{"high"},
						},
					},
					map[string]any{
						"id":       "qwen3.8-27b",
						"object":   "model",
						"owned_by": "macprovider",
						"aliases":  []any{"qwen/qwen3.8-27b"},
						"capabilities": map[string]any{
							"tools":                       true,
							"reasoning":                   true,
							"response_format":             true,
							"vision":                      false,
							"context_length":              65536,
							"tool_choice":                 []any{"auto", "none", "required", "named"},
							"supported_reasoning_efforts": []any{"none", "low", "medium"},
						},
					},
				},
			})
		case "/v1/rate-card":
			writeJSON(w, http.StatusOK, map[string]any{
				"usd_per_million_credits": 1.0,
				"rows": map[string]any{
					"qwen3.8-27b": map[string]any{
						"prompt_rate_per_mtok":     1000000,
						"completion_rate_per_mtok": 1000000,
						"global_multiplier_ppm":    1000000,
					},
				},
			})
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{
				"models": []any{
					map[string]any{
						"id":             "qwen3.8-27b",
						"available":      true,
						"provider_count": 1,
					},
				},
			})
		case "/internal/routed-billing/admit":
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			admitModels = append(admitModels, req.Model)
			admitMaxOutputTokens = append(admitMaxOutputTokens, req.MaxOutputTokensBound)
			mu.Unlock()
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "rh_alias_1", AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, NormalizedModel: config.NormalizeModelKey(req.Model),
				Funding: "prepaid", Day: "2026-12-15", BoundCredits: 500,
			})
		case "/internal/routed-billing/close":
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 25})
		case "/v1/chat/completions":
			raw, _ := io.ReadAll(r.Body)
			var req map[string]any
			_ = json.Unmarshal(raw, &req)
			mu.Lock()
			coordChatReqs = append(coordChatReqs, req)
			mu.Unlock()
			if reqModel, _ := req["model"].(string); reqModel != "qwen3.8-27b" {
				writeJSON(w, http.StatusNotFound, map[string]any{
					"error": map[string]any{
						"type":    "invalid_request_error",
						"code":    "model_not_found",
						"message": "unknown model",
					},
				})
				return
			}
			w.Header().Set("X-MacProvider-Receipt", "r_coord_1")
			writeJSON(w, http.StatusOK, map[string]any{
				"id":      "chatcmpl_coord_alias",
				"object":  "chat.completion",
				"created": 1796000201,
				"model":   req["model"],
				"choices": []any{map[string]any{
					"index":         0,
					"finish_reason": "stop",
					"message":       map[string]any{"role": "assistant", "content": "coord ok"},
				}},
				"usage": map[string]any{"prompt_tokens": 8, "completion_tokens": 4, "total_tokens": 12},
			})
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		testRouterBackendConfig(coordSrv.URL, upstreamSrv.URL)(cfg)
		cfg.Features.AnthropicMessagesEnabled = true
		cfg.Features.EHBP.Enabled = true
		cfg.Limits.ModelMaxOutputTokens = map[string]int64{
			"anthropic/claude-opus-5.5": 65536,
		}
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{
			{
				ID:                        "anthropic/claude-opus-5.5",
				UpstreamID:                "anthropic/claude-opus-5.5",
				Aliases:                   []string{"claude-opus-5.5"},
				MaxOutputTokens:           65536,
				ContextWindow:             200000,
				Tools:                     true,
				Reasoning:                 true,
				SupportedReasoningEfforts: []string{"low", "medium", "high"},
			},
			{
				ID:                        "openai/gpt-6.2-astra",
				UpstreamID:                "openai/gpt-6.2-astra",
				Aliases:                   []string{"gpt-6.2-astra"},
				MaxOutputTokens:           128000,
				ContextWindow:             400000,
				Tools:                     true,
				Reasoning:                 true,
				SupportedReasoningEfforts: []string{"none", "low", "medium", "high", "xhigh"},
			},
			{
				ID:                        "deepseek/deepseek-v4.1-flash",
				UpstreamID:                "deepseek/deepseek-v4.1-flash",
				Aliases:                   []string{"deepseek-v4.1-flash"},
				MaxOutputTokens:           32768,
				ContextWindow:             131072,
				Tools:                     true,
				Reasoning:                 true,
				SupportedReasoningEfforts: []string{"none", "low", "high", "max"},
			},
			{
				ID:                        "deepseek/deepseek-v4.1-flash-uncensored",
				UpstreamID:                "deepseek/deepseek-v4.1-flash-uncensored",
				Aliases:                   []string{"deepseek-v4.1-flash-uncensored"},
				MaxOutputTokens:           32768,
				ContextWindow:             131072,
				Tools:                     true,
				Reasoning:                 true,
				SupportedReasoningEfforts: []string{"none", "low", "medium", "high"},
			},
			{
				ID:                        "deepseek/deepseek-v4.1-flash-uncensored-tee",
				UpstreamID:                "deepseek/deepseek-v4.1-flash-uncensored-tee",
				MaxOutputTokens:           32768,
				ContextWindow:             131072,
				Tools:                     true,
				Reasoning:                 true,
				SupportedReasoningEfforts: []string{"low", "medium", "high"},
				EHBPEnabled:               true,
				EHBPUpstreamURL:           upstreamSrv.URL,
				ZDR:                       true,
			},
			{
				ID:              "meta-llama/llama-3.1-8b-instruct",
				UpstreamID:      "meta-llama/llama-3.1-8b-instruct",
				Aliases:         []string{"llama-3.1-8b-instruct"},
				MaxOutputTokens: 8192,
				ContextWindow:   131072,
				Tools:           false,
				Reasoning:       false,
			},
			{
				ID:              "custom/foo",
				UpstreamID:      "custom/foo",
				MaxOutputTokens: 8192,
				ContextWindow:   32768,
				Reasoning:       true,
			},
			{
				ID:              "custom/foo-high",
				UpstreamID:      "custom/foo-high",
				MaxOutputTokens: 8192,
				ContextWindow:   32768,
				Reasoning:       false,
			},
		}
	})
	key := createAccountAndKey(t, store, cfg, "acct-reasoning-aliases")

	// 1. Routed Chat Completions suffixes resolve to base model + exact reasoning_effort.
	for _, tc := range []struct {
		model       string
		wantUpModel string
		wantEffort  string
		wantAdmit   string
	}{
		{"claude-opus-5.5-low", "anthropic/claude-opus-5.5", "low", "anthropic/claude-opus-5.5"},
		{"claude-opus-5.5-medium", "anthropic/claude-opus-5.5", "medium", "anthropic/claude-opus-5.5"},
		{"anthropic/claude-opus-5.5-high", "anthropic/claude-opus-5.5", "high", "anthropic/claude-opus-5.5"},
		{"malibu/gpt-6.2-astra-xhigh", "openai/gpt-6.2-astra", "xhigh", "openai/gpt-6.2-astra"},
		{"gpt-6.2-astra-none", "openai/gpt-6.2-astra", "none", "openai/gpt-6.2-astra"},
	} {
		rec := postChat(t, h, key, `{"model":"`+tc.model+`","messages":[{"role":"user","content":"hi"}]}`, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("model %q returned %d: %s", tc.model, rec.Code, rec.Body.String())
		}
		mu.Lock()
		gotUp := upstreamReqs[len(upstreamReqs)-1]
		gotAdmit := admitModels[len(admitModels)-1]
		mu.Unlock()
		if gotUp["model"] != tc.wantUpModel || gotUp["reasoning_effort"] != tc.wantEffort {
			t.Fatalf("model %q -> upstream=(model=%v, reasoning_effort=%v), want=(%s, %s)", tc.model, gotUp["model"], gotUp["reasoning_effort"], tc.wantUpModel, tc.wantEffort)
		}
		if gotAdmit != tc.wantAdmit {
			t.Fatalf("model %q -> admit model=%q, want %q", tc.model, gotAdmit, tc.wantAdmit)
		}
	}

	// 2. Unsupported suffix & non-reasoning model do not resolve.
	for _, unsupported := range []string{"claude-opus-5.5-xhigh", "llama-3.1-8b-instruct-high"} {
		rec := postChat(t, h, key, `{"model":"`+unsupported+`","messages":[{"role":"user","content":"hi"}]}`, nil)
		if rec.Code == http.StatusOK {
			t.Fatalf("expected unsupported alias %q to fail, got 200: %s", unsupported, rec.Body.String())
		}
	}

	// 3. Exact model ID wins over suffix stripping ("custom/foo-high" with Reasoning:false).
	exactRec := postChat(t, h, key, `{"model":"custom/foo-high","messages":[{"role":"user","content":"hi"}]}`, nil)
	if exactRec.Code != http.StatusOK {
		t.Fatalf("exact custom/foo-high failed: %d %s", exactRec.Code, exactRec.Body.String())
	}
	mu.Lock()
	exactUp := upstreamReqs[len(upstreamReqs)-1]
	mu.Unlock()
	if exactUp["model"] != "custom/foo-high" || exactUp["reasoning_effort"] != nil {
		t.Fatalf("exact model ID must win cleanly, got %#v", exactUp)
	}

	// 4. Explicit reasoning_effort conflict returns 400; matching explicit effort succeeds.
	conflictRec := postChat(t, h, key, `{"model":"claude-opus-5.5-high","reasoning_effort":"low","messages":[{"role":"user","content":"hi"}]}`, nil)
	if conflictRec.Code != http.StatusBadRequest || !strings.Contains(conflictRec.Body.String(), "conflicts with explicit reasoning_effort") {
		t.Fatalf("expected 400 conflict, got %d %s", conflictRec.Code, conflictRec.Body.String())
	}
	matchRec := postChat(t, h, key, `{"model":"claude-opus-5.5-high","reasoning_effort":"high","messages":[{"role":"user","content":"hi"}]}`, nil)
	if matchRec.Code != http.StatusOK {
		t.Fatalf("matching explicit reasoning_effort failed: %d %s", matchRec.Code, matchRec.Body.String())
	}
	emptyEffRec := postChat(t, h, key, `{"model":"claude-opus-5.5-high","reasoning_effort":"","messages":[{"role":"user","content":"hi"}]}`, nil)
	if emptyEffRec.Code != http.StatusBadRequest || !strings.Contains(emptyEffRec.Body.String(), "non-empty string") {
		t.Fatalf("expected 400 on explicit empty reasoning_effort, got %d %s", emptyEffRec.Code, emptyEffRec.Body.String())
	}

	// 5. /v1/responses injects alias effort when omitted and rejects conflicting reasoning.effort.
	respOK := postResponses(t, h, key, `{"model":"claude-opus-5.5-high","store":false,"input":"hi"}`, nil)
	if respOK.Code != http.StatusOK {
		t.Fatalf("/v1/responses alias failed: %d %s", respOK.Code, respOK.Body.String())
	}
	mu.Lock()
	respUp := upstreamReqs[len(upstreamReqs)-1]
	mu.Unlock()
	if respUp["model"] != "anthropic/claude-opus-5.5" || respUp["reasoning_effort"] != "high" {
		t.Fatalf("/v1/responses upstream unexpected: %#v", respUp)
	}
	respConflict := postResponses(t, h, key, `{"model":"claude-opus-5.5-high","store":false,"reasoning":{"effort":"low"},"input":"hi"}`, nil)
	if respConflict.Code != http.StatusBadRequest {
		t.Fatalf("/v1/responses conflict returned %d want 400: %s", respConflict.Code, respConflict.Body.String())
	}

	// 6. /v1/messages injects alias effort when thinking omitted and rejects conflicting thinking/output_config.
	msgReq := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-opus-5.5-high","max_tokens":128,"messages":[{"role":"user","content":"hi"}]}`))
	msgReq.Header.Set("Authorization", "Bearer "+key)
	msgReq.Header.Set("Content-Type", "application/json")
	msgRec := httptest.NewRecorder()
	h.ServeHTTP(msgRec, msgReq)
	if msgRec.Code != http.StatusOK {
		t.Fatalf("/v1/messages alias failed: %d %s", msgRec.Code, msgRec.Body.String())
	}
	mu.Lock()
	msgUp := upstreamReqs[len(upstreamReqs)-1]
	mu.Unlock()
	if msgUp["model"] != "anthropic/claude-opus-5.5" || msgUp["reasoning_effort"] != "high" {
		t.Fatalf("/v1/messages upstream unexpected: %#v", msgUp)
	}
	msgConflictReq := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-opus-5.5-high","max_tokens":128,"thinking":{"type":"disabled"},"messages":[{"role":"user","content":"hi"}]}`))
	msgConflictReq.Header.Set("Authorization", "Bearer "+key)
	msgConflictReq.Header.Set("Content-Type", "application/json")
	msgConflictRec := httptest.NewRecorder()
	h.ServeHTTP(msgConflictRec, msgConflictReq)
	if msgConflictRec.Code != http.StatusBadRequest || !strings.Contains(msgConflictRec.Body.String(), "invalid_request") {
		t.Fatalf("/v1/messages conflict returned %d want 400 invalid_request: %s", msgConflictRec.Code, msgConflictRec.Body.String())
	}
	// /v1/messages with thinking.type="adaptive" (and no explicit output_config.effort)
	// adopts non-medium alias effort cleanly while preserving thinking blocks.
	msgAdaptiveReq := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-opus-5.5-high","max_tokens":128,"thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"hi"}]}`))
	msgAdaptiveReq.Header.Set("Authorization", "Bearer "+key)
	msgAdaptiveReq.Header.Set("Content-Type", "application/json")
	msgAdaptiveRec := httptest.NewRecorder()
	h.ServeHTTP(msgAdaptiveRec, msgAdaptiveReq)
	if msgAdaptiveRec.Code != http.StatusOK || !strings.Contains(msgAdaptiveRec.Body.String(), `"type":"thinking"`) {
		t.Fatalf("/v1/messages adaptive thinking alias failed: %d %s", msgAdaptiveRec.Code, msgAdaptiveRec.Body.String())
	}
	mu.Lock()
	msgAdaptiveUp := upstreamReqs[len(upstreamReqs)-1]
	mu.Unlock()
	if msgAdaptiveUp["model"] != "anthropic/claude-opus-5.5" || msgAdaptiveUp["reasoning_effort"] != "high" {
		t.Fatalf("/v1/messages adaptive upstream unexpected: %#v", msgAdaptiveUp)
	}
	// Explicit output_config.effort paired with adaptive lets the alias suffix win:
	// Claude Code always sends thinking.type=adaptive with output_config.effort=high.
	msgAdaptiveConflictReq := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-opus-5.5-high","max_tokens":128,"thinking":{"type":"adaptive","display":"omitted"},"output_config":{"effort":"low"},"messages":[{"role":"user","content":"hi"}]}`))
	msgAdaptiveConflictReq.Header.Set("Authorization", "Bearer "+key)
	msgAdaptiveConflictReq.Header.Set("Content-Type", "application/json")
	msgAdaptiveConflictRec := httptest.NewRecorder()
	h.ServeHTTP(msgAdaptiveConflictRec, msgAdaptiveConflictReq)
	if msgAdaptiveConflictRec.Code != http.StatusOK || !strings.Contains(msgAdaptiveConflictRec.Body.String(), `"type":"thinking"`) {
		t.Fatalf("/v1/messages adaptive+output_config alias override failed: %d %s", msgAdaptiveConflictRec.Code, msgAdaptiveConflictRec.Body.String())
	}
	mu.Lock()
	msgAdaptiveConflictUp := upstreamReqs[len(upstreamReqs)-1]
	mu.Unlock()
	if msgAdaptiveConflictUp["model"] != "anthropic/claude-opus-5.5" || msgAdaptiveConflictUp["reasoning_effort"] != "high" {
		t.Fatalf("/v1/messages adaptive+output_config alias upstream unexpected: %#v", msgAdaptiveConflictUp)
	}
	// Claude Code shape: model alias suffix wins over its fixed adaptive+high request.
	msgClaudeCodeReq := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"deepseek-v4.1-flash-uncensored-medium","max_tokens":128,"thinking":{"type":"adaptive","display":"omitted"},"output_config":{"effort":"high"},"messages":[{"role":"user","content":"hi"}]}`))
	msgClaudeCodeReq.Header.Set("Authorization", "Bearer "+key)
	msgClaudeCodeReq.Header.Set("Content-Type", "application/json")
	msgClaudeCodeRec := httptest.NewRecorder()
	h.ServeHTTP(msgClaudeCodeRec, msgClaudeCodeReq)
	if msgClaudeCodeRec.Code != http.StatusOK || !strings.Contains(msgClaudeCodeRec.Body.String(), `"type":"thinking"`) {
		t.Fatalf("/v1/messages Claude Code alias override failed: %d %s", msgClaudeCodeRec.Code, msgClaudeCodeRec.Body.String())
	}
	mu.Lock()
	msgClaudeCodeUp := upstreamReqs[len(upstreamReqs)-1]
	mu.Unlock()
	if msgClaudeCodeUp["model"] != "deepseek/deepseek-v4.1-flash-uncensored" || msgClaudeCodeUp["reasoning_effort"] != "medium" {
		t.Fatalf("/v1/messages Claude Code alias upstream unexpected: %#v", msgClaudeCodeUp)
	}

	// 7. models[] fallback array carries distinct per-candidate alias efforts on failover.
	mu.Lock()
	failFirstRouted = true
	mu.Unlock()
	fbRec := postChat(t, h, key, `{"model":"claude-opus-5.5-high","models":["deepseek-v4.1-flash-low"],"messages":[{"role":"user","content":"hi"}]}`, nil)
	mu.Lock()
	failFirstRouted = false
	fbUp := upstreamReqs[len(upstreamReqs)-1]
	mu.Unlock()
	if fbRec.Code != http.StatusOK {
		t.Fatalf("models[] fallback with aliases failed: %d %s", fbRec.Code, fbRec.Body.String())
	}
	if fbUp["model"] != "deepseek/deepseek-v4.1-flash" || fbUp["reasoning_effort"] != "low" {
		t.Fatalf("fallback candidate effort lost: %#v", fbUp)
	}

	// 8. Coordinator fleet model alias ("qwen3.8-27b-low") resolves via coordinator /v1/models capabilities.
	coordRec := postChat(t, h, key, `{"model":"qwen3.8-27b-low","messages":[{"role":"user","content":"hi"}]}`, nil)
	if coordRec.Code != http.StatusOK {
		t.Fatalf("coordinator fleet alias failed: %d %s", coordRec.Code, coordRec.Body.String())
	}
	mu.Lock()
	gotCoord := coordChatReqs[len(coordChatReqs)-1]
	mu.Unlock()
	if gotCoord["model"] != "qwen3.8-27b" || gotCoord["reasoning_effort"] != "low" {
		t.Fatalf("coordinator alias req unexpected: %#v", gotCoord)
	}
	// Unsupported coordinator suffix ("qwen3.8-27b-high") does NOT resolve via alias (fails closed),
	// even though "qwen/qwen3.8-27b-free" earlier in /v1/models advertises "high".
	mu.Lock()
	badCoordCount := len(coordChatReqs)
	mu.Unlock()
	badCoordRec := postChat(t, h, key, `{"model":"qwen3.8-27b-high","messages":[{"role":"user","content":"hi"}]}`, nil)
	if badCoordRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unsupported coordinator suffix qwen3.8-27b-high, got %d %s", badCoordRec.Code, badCoordRec.Body.String())
	}
	mu.Lock()
	if len(coordChatReqs) != badCoordCount+1 {
		mu.Unlock()
		t.Fatalf("expected 1 unstripped coordinator attempt, got delta %d", len(coordChatReqs)-badCoordCount)
	}
	lastCoord := coordChatReqs[len(coordChatReqs)-1]
	mu.Unlock()
	if lastCoord["model"] != "qwen3.8-27b-high" || lastCoord["reasoning_effort"] != nil {
		t.Fatalf("unsupported coordinator suffix must not strip or inject effort, got %#v", lastCoord)
	}

	// 9. X-Malibu-Trust: tee/zdr preserves supported aliasEffort and fails closed when -tee sibling lacks effort.
	teeRec := postChat(t, h, key, `{"model":"deepseek/deepseek-v4.1-flash-uncensored-high","messages":[{"role":"user","content":"hi"}]}`, map[string]string{
		"X-Malibu-Trust": "tee",
	})
	if teeRec.Code != http.StatusOK {
		t.Fatalf("X-Malibu-Trust: tee with alias failed: %d %s", teeRec.Code, teeRec.Body.String())
	}
	mu.Lock()
	teeUp := upstreamReqs[len(upstreamReqs)-1]
	mu.Unlock()
	if teeUp["model"] != "deepseek/deepseek-v4.1-flash-uncensored-tee" || teeUp["reasoning_effort"] != "high" {
		t.Fatalf("TEE sibling lost alias effort: %#v", teeUp)
	}
	zdrRec := postChat(t, h, key, `{"model":"deepseek/deepseek-v4.1-flash-uncensored-high","messages":[{"role":"user","content":"hi"}]}`, map[string]string{
		"X-Malibu-Trust": "zdr",
	})
	if zdrRec.Code != http.StatusOK {
		t.Fatalf("X-Malibu-Trust: zdr with alias failed: %d %s", zdrRec.Code, zdrRec.Body.String())
	}
	mu.Lock()
	zdrUp := upstreamReqs[len(upstreamReqs)-1]
	mu.Unlock()
	if zdrUp["model"] != "deepseek/deepseek-v4.1-flash-uncensored-tee" || zdrUp["reasoning_effort"] != "high" {
		t.Fatalf("ZDR sibling lost alias effort: %#v", zdrUp)
	}
	teeUnsupportedRec := postChat(t, h, key, `{"model":"deepseek/deepseek-v4.1-flash-uncensored-none","messages":[{"role":"user","content":"hi"}]}`, map[string]string{
		"X-Malibu-Trust": "tee",
	})
	if teeUnsupportedRec.Code != http.StatusBadRequest || !strings.Contains(teeUnsupportedRec.Body.String(), privacyModeUnsatisfied) {
		t.Fatalf("X-Malibu-Trust: tee with sibling-unsupported effort expected 400 privacy_mode_unsatisfied, got %d %s", teeUnsupportedRec.Code, teeUnsupportedRec.Body.String())
	}

	// 10. Per-key AllowedModels & ModelMaxOutputTokens enforce base model rules cleanly.
	restrictedSecret, restrictedSummary := issueKey(t, store, cfg, "acct-reasoning-aliases")
	if err := store.SetAPIKeyAllowedModels(t.Context(), restrictedSummary.KeyID, []string{"openai/gpt-6.2-astra"}, "standard", fixedNow()); err != nil {
		t.Fatalf("SetAPIKeyAllowedModels: %v", err)
	}
	deniedRec := postChat(t, h, restrictedSecret, `{"model":"claude-opus-5.5-high","messages":[{"role":"user","content":"hi"}]}`, nil)
	if deniedRec.Code != http.StatusForbidden || !strings.Contains(deniedRec.Body.String(), "model_not_allowed_for_key") {
		t.Fatalf("expected 403 model_not_allowed_for_key for restricted key, got %d %s", deniedRec.Code, deniedRec.Body.String())
	}
	allowedRec := postChat(t, h, restrictedSecret, `{"model":"gpt-6.2-astra-high","messages":[{"role":"user","content":"hi"}]}`, nil)
	if allowedRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for allowed base model alias on restricted key, got %d %s", allowedRec.Code, allowedRec.Body.String())
	}
	cappedRec := postChat(t, h, key, `{"model":"claude-opus-5.5-high","max_tokens":90000,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if cappedRec.Code != http.StatusOK {
		t.Fatalf("expected 200 clamped request for claude-opus-5.5-high, got %d %s", cappedRec.Code, cappedRec.Body.String())
	}
	mu.Lock()
	gotMaxOut := admitMaxOutputTokens[len(admitMaxOutputTokens)-1]
	mu.Unlock()
	if gotMaxOut != 65536 {
		t.Fatalf("expected base ModelMaxOutputTokens clamp (65536) for claude-opus-5.5-high max_tokens=90000, got %d", gotMaxOut)
	}

	// 11. GET /v1/models default vs ?include_reasoning_aliases=true (cache non-mutation check).
	defaultModelsReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	defaultModelsRec := httptest.NewRecorder()
	h.ServeHTTP(defaultModelsRec, defaultModelsReq)
	if defaultModelsRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/models failed: %d %s", defaultModelsRec.Code, defaultModelsRec.Body.String())
	}
	var defBody map[string]any
	if err := json.Unmarshal(defaultModelsRec.Body.Bytes(), &defBody); err != nil {
		t.Fatalf("unmarshal default models: %v", err)
	}
	defData := defBody["data"].([]any)
	defaultCount := len(defData)
	foundClaudesAliasMap := false
	for _, item := range defData {
		m := item.(map[string]any)
		if m["id"] == "anthropic/claude-opus-5.5" || m["id"] == "claude-opus-5.5" {
			caps, _ := m["capabilities"].(map[string]any)
			ra, _ := caps["reasoning_aliases"].(map[string]any)
			highAlias, _ := ra["high"].(string)
			lowAlias, _ := ra["low"].(string)
			if highAlias != "" && lowAlias != "" {
				foundClaudesAliasMap = true
			}
		}
	}
	if !foundClaudesAliasMap {
		t.Fatalf("expected capabilities.reasoning_aliases on claude-opus-5.5 in default /v1/models: %s", defaultModelsRec.Body.String())
	}

	expReq := httptest.NewRequest(http.MethodGet, "/v1/models?include_reasoning_aliases=true", nil)
	expRec := httptest.NewRecorder()
	h.ServeHTTP(expRec, expReq)
	if expRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/models?include_reasoning_aliases=true failed: %d %s", expRec.Code, expRec.Body.String())
	}
	var expBody map[string]any
	_ = json.Unmarshal(expRec.Body.Bytes(), &expBody)
	expData := expBody["data"].([]any)
	if len(expData) <= defaultCount {
		t.Fatalf("expected expanded /v1/models entries > %d, got %d", defaultCount, len(expData))
	}
	foundExpandedHigh := false
	for _, item := range expData {
		m := item.(map[string]any)
		if id, _ := m["id"].(string); strings.HasSuffix(id, "claude-opus-5.5-high") {
			aliasOf, _ := m["alias_of"].(string)
			if m["default_reasoning_effort"] == "high" && aliasOf != "" {
				foundExpandedHigh = true
			}
		}
	}
	if !foundExpandedHigh {
		t.Fatalf("expected expanded claude-opus-5.5-high entry in ?include_reasoning_aliases=true response: %s", expRec.Body.String())
	}

	// Re-fetch default /v1/models to confirm cached default payload was NOT mutated by the expanded request.
	defaultAgainRec := httptest.NewRecorder()
	h.ServeHTTP(defaultAgainRec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	var againBody map[string]any
	_ = json.Unmarshal(defaultAgainRec.Body.Bytes(), &againBody)
	if got := len(againBody["data"].([]any)); got != defaultCount {
		t.Fatalf("public /v1/models cache mutated after ?include_reasoning_aliases=true: got %d entries, want %d", got, defaultCount)
	}

	// 12. Hosted Swarm with max_total_usd_micro > 0 resolves rate-card pricing via canonical base model.
	swarmReq := httptest.NewRequest(http.MethodPost, "/v1/swarm/completions", strings.NewReader(`{"swarm_type":"SequentialWorkflow","task":"hi","max_total_usd_micro":1000000,"agents":[{"agent_name":"reasoner","model_name":"qwen3.8-27b-low","system_prompt":"be brief"}]}`))
	swarmReq.Header.Set("Authorization", "Bearer "+key)
	swarmReq.Header.Set("Content-Type", "application/json")
	swarmRec := httptest.NewRecorder()
	h.ServeHTTP(swarmRec, swarmReq)
	if swarmRec.Code != http.StatusOK {
		t.Fatalf("swarm dollar-capped alias failed: %d %s", swarmRec.Code, swarmRec.Body.String())
	}
	mu.Lock()
	swarmCoord := coordChatReqs[len(coordChatReqs)-1]
	mu.Unlock()
	if swarmCoord["model"] != "qwen3.8-27b" || swarmCoord["reasoning_effort"] != "low" {
		t.Fatalf("swarm seat coordinator unexpected: %#v", swarmCoord)
	}
}

func TestReasoningModelSuffixAliasesThinkingAndReasoningControls(t *testing.T) {
	var (
		mu           sync.Mutex
		upstreamReqs []map[string]any
	)
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(raw, &req)
		mu.Lock()
		upstreamReqs = append(upstreamReqs, req)
		mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"id":      "chatcmpl_alias_thinking_ctrl",
			"object":  "chat.completion",
			"created": 1796000200,
			"model":   req["model"],
			"choices": []any{map[string]any{
				"index":         0,
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": "ok"},
			}},
			"usage": map[string]any{"prompt_tokens": 8, "completion_tokens": 4, "total_tokens": 12},
		})
	}))
	defer upstreamSrv.Close()

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/routed-billing/admit":
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "rh_alias_ctrl", AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, NormalizedModel: config.NormalizeModelKey(req.Model),
				Funding: "prepaid", Day: "2026-12-15", BoundCredits: 500,
			})
		case "/internal/routed-billing/close":
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 25})
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		testRouterBackendConfig(coordSrv.URL, upstreamSrv.URL)(cfg)
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{
			{
				ID:                        "anthropic/claude-opus-5.5",
				UpstreamID:                "anthropic/claude-opus-5.5",
				Aliases:                   []string{"claude-opus-5.5"},
				MaxOutputTokens:           65536,
				ContextWindow:             200000,
				Tools:                     true,
				Reasoning:                 true,
				SupportedReasoningEfforts: []string{"low", "medium", "high"},
			},
			{
				ID:                        "openai/gpt-6.2-astra",
				UpstreamID:                "openai/gpt-6.2-astra",
				Aliases:                   []string{"gpt-6.2-astra"},
				MaxOutputTokens:           128000,
				ContextWindow:             400000,
				Tools:                     true,
				Reasoning:                 true,
				SupportedReasoningEfforts: []string{"none", "low", "medium", "high", "xhigh"},
			},
		}
	})
	key := createAccountAndKey(t, store, cfg, "acct-reasoning-alias-ctrls")

	for _, tc := range []struct {
		name string
		body string
	}{
		{"thinking disabled vs -high alias", `{"model":"claude-opus-5.5-high","thinking":{"type":"disabled"},"messages":[{"role":"user","content":"hi"}]}`},
		{"reasoning disabled vs -high alias", `{"model":"claude-opus-5.5-high","reasoning":{"enabled":false},"messages":[{"role":"user","content":"hi"}]}`},
		{"reasoning stale preset vs -high alias", `{"model":"claude-opus-5.5-high","reasoning":{"enabled":false,"effort":"high"},"messages":[{"role":"user","content":"hi"}]}`},
		{"thinking budget 0 vs -high alias", `{"model":"claude-opus-5.5-high","thinking":{"type":"enabled","budget_tokens":0},"messages":[{"role":"user","content":"hi"}]}`},
		{"reasoning max_tokens 0 vs -high alias", `{"model":"claude-opus-5.5-high","reasoning":{"max_tokens":0},"messages":[{"role":"user","content":"hi"}]}`},
		{"reasoning effort off vs -high alias", `{"model":"claude-opus-5.5-high","reasoning":{"effort":"off"},"messages":[{"role":"user","content":"hi"}]}`},
	} {
		rec := postChat(t, h, key, tc.body, nil)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_request") || !strings.Contains(rec.Body.String(), "conflicts with explicit") {
			t.Fatalf("%s: expected 400 invalid_request conflict, got %d %s", tc.name, rec.Code, rec.Body.String())
		}
	}

	for _, tc := range []struct {
		name string
		body string
	}{
		{"matching -none alias with thinking disabled", `{"model":"gpt-6.2-astra-none","thinking":{"type":"disabled"},"messages":[{"role":"user","content":"hi"}]}`},
		{"matching -none alias with stale reasoning disabled", `{"model":"gpt-6.2-astra-none","reasoning":{"enabled":false,"effort":"high"},"messages":[{"role":"user","content":"hi"}]}`},
	} {
		rec := postChat(t, h, key, tc.body, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s failed: %d %s", tc.name, rec.Code, rec.Body.String())
		}
		mu.Lock()
		up := upstreamReqs[len(upstreamReqs)-1]
		mu.Unlock()
		if up["reasoning_effort"] != "none" || up["thinking"] != nil || up["reasoning"] != nil {
			t.Fatalf("%s leaked raw control or wrong effort: %#v", tc.name, up)
		}
	}

	// Matching coordinator alias with thinking/reasoning off strips raw keys before dispatch.
	rewrittenAlias, rwErr := rewriteBodyForCandidateModelWithReasoning(
		[]byte(`{"model":"qwen3.8-27b-none","thinking":{"type":"disabled"},"reasoning":{"enabled":false},"messages":[{"role":"user","content":"hi"}]}`),
		"qwen3.8-27b", "none", false,
	)
	if rwErr != nil {
		t.Fatalf("rewriteBodyForCandidateModelWithReasoning matching off failed: %v", rwErr)
	}
	var rewrittenObj map[string]any
	if err := json.Unmarshal(rewrittenAlias, &rewrittenObj); err != nil {
		t.Fatalf("unmarshal rewritten alias: %v", err)
	}
	if rewrittenObj["reasoning_effort"] != "none" || rewrittenObj["thinking"] != nil || rewrittenObj["reasoning"] != nil {
		t.Fatalf("rewritten alias unexpected: %#v", rewrittenObj)
	}

	// allowAliasEffortOverride clears raw thinking/reasoning after overriding effort.
	overriddenAlias, ovErr := rewriteBodyForCandidateModelWithReasoning(
		[]byte(`{"model":"claude-opus-5.5-high","thinking":{"type":"adaptive"},"messages":[{"role":"user","content":"hi"}]}`),
		"anthropic/claude-opus-5.5", "high", true,
	)
	if ovErr != nil {
		t.Fatalf("rewriteBodyForCandidateModelWithReasoning override failed: %v", ovErr)
	}
	var overriddenObj map[string]any
	if err := json.Unmarshal(overriddenAlias, &overriddenObj); err != nil {
		t.Fatalf("unmarshal overridden alias: %v", err)
	}
	if overriddenObj["reasoning_effort"] != "high" || overriddenObj["thinking"] != nil || overriddenObj["reasoning"] != nil {
		t.Fatalf("overridden alias unexpected: %#v", overriddenObj)
	}

	// Non-alias candidate rewrite normalizes and strips thinking/reasoning for mixed models[] fallback.
	noAliasRewritten, naErr := rewriteBodyForCandidateModelWithReasoning(
		[]byte(`{"model":"qwen3.8-27b","thinking":{"type":"disabled"},"messages":[{"role":"user","content":"hi"}]}`),
		"qwen3.8-27b", "", false,
	)
	if naErr != nil {
		t.Fatalf("rewriteBodyForCandidateModelWithReasoning non-alias failed: %v", naErr)
	}
	var noAliasObj map[string]any
	if err := json.Unmarshal(noAliasRewritten, &noAliasObj); err != nil {
		t.Fatalf("unmarshal non-alias rewritten: %v", err)
	}
	if noAliasObj["reasoning_effort"] != "none" || noAliasObj["thinking"] != nil || noAliasObj["reasoning"] != nil {
		t.Fatalf("non-alias rewritten unexpected: %#v", noAliasObj)
	}

	// Single-model non-alias routed request with thinking/reasoning strips raw keys and emits canonical reasoning_effort.
	singleRec := postChat(t, h, key, `{"model":"openai/gpt-6.2-astra","thinking":{"type":"disabled"},"messages":[{"role":"user","content":"hi"}]}`, nil)
	if singleRec.Code != http.StatusOK {
		t.Fatalf("single-model non-alias thinking disabled failed: %d %s", singleRec.Code, singleRec.Body.String())
	}
	mu.Lock()
	singleUp := upstreamReqs[len(upstreamReqs)-1]
	mu.Unlock()
	if singleUp["reasoning_effort"] != "none" || singleUp["thinking"] != nil || singleUp["reasoning"] != nil {
		t.Fatalf("single-model non-alias thinking disabled leaked raw keys or wrong effort: %#v", singleUp)
	}
	if !bodyHasTopLevelChatReasoningControlKeys([]byte(`{"model":"qwen3.8-27b","\u0074hinking":{"type":"disabled"},"messages":[]}`)) {
		t.Fatalf("expected bodyHasTopLevelChatReasoningControlKeys to detect Unicode-escaped thinking key")
	}
	if !bodyHasTopLevelChatReasoningControlKeys([]byte(`{"model":"qwen3.8-27b","reasoning":{"enabled":false},"messages":[]}`)) {
		t.Fatalf("expected bodyHasTopLevelChatReasoningControlKeys to detect reasoning key")
	}
	if bodyHasTopLevelChatReasoningControlKeys([]byte(`{"model":"qwen3.8-27b","messages":[{"role":"user","content":"thinking"}]}`)) {
		t.Fatalf("expected bodyHasTopLevelChatReasoningControlKeys to ignore plain message content")
	}

	// Duplicate and case-variant top-level reasoning/thinking keys rejected defensively.
	for _, bad := range []string{
		`{"model":"claude-opus-5.5-high","thinking":{"type":"disabled"},"thinking":{"type":"enabled"},"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"claude-opus-5.5-high","Thinking":{"type":"disabled"},"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"gpt-6.2-astra-none","Reasoning_Effort":"high","messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"gpt-6.2-astra-none","reasoning_effort":"high","reasoning_effort":"none","messages":[{"role":"user","content":"hi"}]}`,
	} {
		if _, err := rewriteBodyForCandidateModelWithReasoning([]byte(bad), "openai/gpt-6.2-astra", "none", false); err == nil {
			t.Fatalf("expected rewriteBodyForCandidateModelWithReasoning to reject %s", bad)
		}
	}
}
