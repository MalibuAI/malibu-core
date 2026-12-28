package router

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func newRoutedReliabilityCoordMock(t *testing.T) *httptest.Server {
	t.Helper()
	var holdSeq int
	var mu sync.Mutex
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case "/internal/routed-billing/admit":
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			holdSeq++
			holdID := fmt.Sprintf("rh_reliability_%d", holdSeq)
			mu.Unlock()
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID:          holdID,
				AccountID:       req.AccountID,
				RequestID:       req.RequestID,
				Model:           req.Model,
				NormalizedModel: config.NormalizeModelKey(req.Model),
				Funding:         "prepaid",
				Day:             "2026-12-09",
				BoundCredits:    500,
			})
		case "/internal/routed-billing/close":
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 25})
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
}

func TestModelsExposesReasoningEffortsCustomToolsAndCreatedAt(t *testing.T) {
	coordSrv := newRoutedReliabilityCoordMock(t)
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		testRouterBackendConfig(coordSrv.URL, "http://127.0.0.1:1")(cfg)
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{
			{
				ID:              "qwen/qwen-4-35b-a3b-uncensored",
				UpstreamID:      "qwen/qwen-4-35b-a3b-uncensored",
				MaxOutputTokens: 16384,
				ContextWindow:   131072,
				Reasoning:       true,
				Tools:           true,
			},
			{
				ID:              "moonshotai/kimi-k3.1-pro-uncensored",
				UpstreamID:      "moonshotai/kimi-k3.1-pro-uncensored",
				MaxOutputTokens: 16384,
				ContextWindow:   131072,
				Reasoning:       true,
				Tools:           true,
			},
			{
				ID:              "openai/gpt-6.2-astra",
				UpstreamID:      "openai/gpt-6.2-astra",
				MaxOutputTokens: 128000,
				ContextWindow:   400000,
				Reasoning:       true,
				Tools:           true,
				ResponseFormat:  true,
				CreatedAt:       1796000000,
			},
			{
				ID:              "zai-org/glm-5.3-flash-uncensored",
				UpstreamID:      "zai-org/glm-5.3-flash-uncensored",
				MaxOutputTokens: 65536,
				ContextWindow:   131072,
				Reasoning:       true,
				Tools:           true,
			},
		}
	})
	key := createAccountAndKey(t, store, cfg, "acct-caps-metadata")

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/models status=%d body=%s", rec.Code, rec.Body.String())
	}

	var parsed struct {
		Data []struct {
			ID           string `json:"id"`
			Created      int64  `json:"created"`
			Available    bool   `json:"available"`
			Capabilities struct {
				Reasoning                 bool     `json:"reasoning"`
				SupportedReasoningEfforts []string `json:"supported_reasoning_efforts"`
				ReasoningField            string   `json:"reasoning_field"`
				CustomTools               bool     `json:"custom_tools"`
			} `json:"capabilities"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("decode /v1/models: %v", err)
	}
	byID := map[string]int{}
	for i, item := range parsed.Data {
		byID[item.ID] = i
	}

	qwen := parsed.Data[byID["qwen-4-35b-uncensored"]]
	if !qwen.Available || qwen.Capabilities.ReasoningField != "reasoning_content" || !slices.Equal(qwen.Capabilities.SupportedReasoningEfforts, []string{"none", "low", "high", "xhigh", "max"}) {
		t.Fatalf("qwen metadata unexpected: %+v", qwen)
	}
	if qwen.Capabilities.CustomTools {
		t.Fatalf("qwen should not advertise custom_tools: %+v", qwen.Capabilities)
	}

	kimi := parsed.Data[byID["kimi-k3.1-pro-uncensored"]]
	if !kimi.Available || kimi.Capabilities.ReasoningField != "reasoning_content" || !slices.Equal(kimi.Capabilities.SupportedReasoningEfforts, []string{"low", "high", "max"}) {
		t.Fatalf("kimi metadata unexpected: %+v", kimi)
	}

	gpt := parsed.Data[byID["gpt-6.2-astra"]]
	if !gpt.Available || gpt.Capabilities.CustomTools || gpt.Created != 1796000000 || !slices.Equal(gpt.Capabilities.SupportedReasoningEfforts, []string{"none", "low", "medium", "high", "xhigh"}) {
		t.Fatalf("gpt-6.2-astra metadata unexpected: %+v", gpt)
	}

	glm := parsed.Data[byID["glm-5.3-flash-uncensored"]]
	if glm.Created != 1794182400 {
		t.Fatalf("glm-5.3-flash-uncensored created=%d want 1794182400", glm.Created)
	}
}

func TestModelsUpgradesIdleCoordinatorEntryToFullRoutedMetadataAndDisclosure(t *testing.T) {
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{
				"object": "list",
				"data": []any{
					map[string]any{
						"id":                 "zai-org/glm-5.3-flash-uncensored",
						"object":             "model",
						"created":            1794182400,
						"owned_by":           "macprovider",
						"available":          false,
						"provider_count":     0,
						"max_context_tokens": 131072,
						"total_slots":        0,
						"aliases":            []string{"glm-5.3-flash-uncensored"},
						"verification_tier":  "verified",
						"capabilities": map[string]any{
							"tools":           true,
							"reasoning":       true,
							"response_format": true,
							"vision":          false,
							"context_length":  131072,
							"tool_choice":     []string{"auto", "none", "required", "named"},
						},
					},
					map[string]any{
						"id":                 "qwen3.6-35b-a3b",
						"object":             "model",
						"created":            1794355200,
						"owned_by":           "macprovider",
						"available":          false,
						"provider_count":     0,
						"max_context_tokens": 131072,
						"total_slots":        0,
						"capabilities": map[string]any{
							"tools":           true,
							"reasoning":       true,
							"response_format": true,
							"vision":          false,
							"context_length":  131072,
							"tool_choice":     []string{"auto"},
						},
					},
				},
				"tier2": map[string]any{
					"behavioral_safety": map[string]any{
						"state": "enforced",
					},
				},
			})
		case "/internal/routing":
			writeJSON(w, http.StatusOK, map[string]any{
				"sticky": map[string]any{"enabled": false, "ttl_seconds": 1800},
				"tier2": map[string]any{
					"phase": 2,
					"behavioral_safety": map[string]any{
						"active": true,
						"state":  "enforced",
					},
				},
			})
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		testRouterBackendConfig(coordSrv.URL, "http://127.0.0.1:1")(cfg)
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{{
			ID:              "zai-org/glm-5.3-flash-uncensored",
			UpstreamID:      "zai-org/glm-5.3-flash-uncensored",
			Aliases:         []string{"glm-5.3-flash-uncensored"},
			MaxOutputTokens: 65536,
			ContextWindow:   262144,
			Vision:          true,
			Reasoning:       true,
			Tools:           true,
			ResponseFormat:  true,
		}}
	})
	key := createAccountAndKey(t, store, cfg, "acct-idle-upgrade")

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/models status=%d body=%s", rec.Code, rec.Body.String())
	}

	var parsed map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("decode: %v", err)
	}
	data := parsed["data"].([]any)
	byID := map[string]map[string]any{}
	for _, raw := range data {
		m := raw.(map[string]any)
		byID[m["id"].(string)] = m
	}

	glm := byID["glm-5.3-flash-uncensored"]
	if glm["available"] != true || glm["routed"] != true {
		t.Fatalf("idle catalog entry not upgraded to available/routed: %+v", glm)
	}
	if _, hasTier := glm["verification_tier"]; hasTier {
		t.Fatalf("upgraded routed entry must not claim coordinator verification_tier: %+v", glm)
	}
	if int(glm["context_length"].(float64)) != 262144 || int(glm["max_output_tokens"].(float64)) != 65536 {
		t.Fatalf("upgraded routed entry kept stale limits: %+v", glm)
	}
	caps := glm["capabilities"].(map[string]any)
	if caps["vision"] != true {
		t.Fatalf("upgraded routed entry kept stale capabilities: %+v", caps)
	}
	var gotAliases []string
	if rawAliases, ok := glm["aliases"].([]any); ok {
		for _, a := range rawAliases {
			if s, ok := a.(string); ok {
				gotAliases = append(gotAliases, s)
			}
		}
	}
	if !slices.Contains(gotAliases, "zai-org/glm-5.3-flash-uncensored") {
		t.Fatalf("upgraded routed entry lost legacy alias after public ID switch: %+v", glm["aliases"])
	}

	// Remaining idle model (available:false, provider_count:0) must be omitted
	// from /v1/models and must NOT trigger "partial" disclosure.
	if qwenIdle, exists := byID["qwen3.6-35b"]; exists {
		t.Fatalf("non-routed offline zero-provider entry should be omitted from /v1/models: %+v", qwenIdle)
	}
	disc := parsed["tier1_disclosure"].(map[string]any)
	if disc["untrusted_provider_safety"] != "none" {
		t.Fatalf("untrusted_provider_safety=%v, want none when only idle pool rows exist", disc["untrusted_provider_safety"])
	}
}

func TestRoutedReasoningEffortNormalizationAndRejectsInvalid(t *testing.T) {
	var mu sync.Mutex
	var captured []map[string]any
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(raw, &req)
		mu.Lock()
		captured = append(captured, req)
		mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"id":      "chatcmpl_effort",
			"object":  "chat.completion",
			"created": 1796000001,
			"model":   req["model"],
			"choices": []any{map[string]any{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": "ok"},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 5, "completion_tokens": 2, "total_tokens": 7},
		})
	}))
	defer upstreamSrv.Close()

	coordSrv := newRoutedReliabilityCoordMock(t)
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		testRouterBackendConfig(coordSrv.URL, upstreamSrv.URL)(cfg)
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{
			{
				ID:              "qwen/qwen-4-35b-a3b-uncensored",
				UpstreamID:      "qwen/qwen-4-35b-a3b-uncensored",
				MaxOutputTokens: 4096,
				ContextWindow:   65536,
				Reasoning:       true,
			},
			{
				ID:              "moonshotai/kimi-k3.1-pro-uncensored",
				UpstreamID:      "moonshotai/kimi-k3.1-pro-uncensored",
				MaxOutputTokens: 4096,
				ContextWindow:   65536,
				Reasoning:       true,
			},
		}
	})
	key := createAccountAndKey(t, store, cfg, "acct-effort-norm")

	validCases := []struct {
		endpoint string
		body     string
		want     string
	}{
		{
			endpoint: "/v1/chat/completions",
			body:     `{"model":"qwen/qwen-4-35b-a3b-uncensored","reasoning_effort":" MEDIUM ","messages":[{"role":"user","content":"hi"}]}`,
			want:     "high",
		},
		{
			endpoint: "/v1/responses",
			body:     `{"model":"qwen/qwen-4-35b-a3b-uncensored","store":false,"reasoning":{"effort":" MEDIUM "},"input":"hi"}`,
			want:     "high",
		},
		{
			endpoint: "/v1/messages",
			body:     `{"model":"qwen/qwen-4-35b-a3b-uncensored","max_tokens":64,"output_config":{"effort":" MEDIUM "},"messages":[{"role":"user","content":"hi"}]}`,
			want:     "high",
		},
		{
			endpoint: "/v1/chat/completions",
			body:     `{"model":"moonshotai/kimi-k3.1-pro-uncensored","reasoning_effort":"none","messages":[{"role":"user","content":"hi"}]}`,
			want:     "low",
		},
		{
			endpoint: "/v1/chat/completions",
			body:     `{"model":"moonshotai/kimi-k3.1-pro-uncensored","reasoning_effort":"xhigh","messages":[{"role":"user","content":"hi"}]}`,
			want:     "high",
		},
	}

	for i, tc := range validCases {
		var rec *httptest.ResponseRecorder
		switch tc.endpoint {
		case "/v1/responses":
			rec = postResponses(t, h, key, tc.body, nil)
		case "/v1/messages":
			rec = postAnthropicMessages(t, h, key, tc.body, nil)
		default:
			rec = postChat(t, h, key, tc.body, nil)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("case %d status=%d body=%s", i, rec.Code, rec.Body.String())
		}
		mu.Lock()
		gotEffort := captured[i]["reasoning_effort"]
		mu.Unlock()
		if gotEffort != tc.want {
			t.Fatalf("case %d upstream reasoning_effort=%v, want %q", i, gotEffort, tc.want)
		}
	}

	beforeBad := len(captured)
	for _, badBody := range []string{
		`{"model":"qwen/qwen-4-35b-a3b-uncensored","reasoning_effort":123,"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"qwen/qwen-4-35b-a3b-uncensored","reasoning_effort":"   ","messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"qwen/qwen-4-35b-a3b-uncensored","reasoning_effort":"turbo","messages":[{"role":"user","content":"hi"}]}`,
	} {
		rec := postChat(t, h, key, badBody, nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid reasoning_effort %s returned status=%d want 400 body=%s", badBody, rec.Code, rec.Body.String())
		}
	}
	if len(captured) != beforeBad {
		t.Fatalf("invalid reasoning_effort reached upstream %d times", len(captured)-beforeBad)
	}
}

func TestRoutedCustomToolsPassthroughAndStrictGating(t *testing.T) {
	var mu sync.Mutex
	var captured []map[string]any
	var sseMode string
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(raw, &req)
		mu.Lock()
		captured = append(captured, req)
		curSSEMode := sseMode
		mu.Unlock()

		if stream, _ := req["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			switch curSSEMode {
			case "priming":
				// Priming delta with id only before type:"custom".
				_, _ = w.Write([]byte(
					`data: {"id":"chatcmpl_prime","model":"openai/gpt-6.2-astra","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_prime_1"}]},"finish_reason":null}]}` + "\n\n" +
						`data: {"id":"chatcmpl_prime","model":"openai/gpt-6.2-astra","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"type":"custom","custom":{"name":"apply_patch","input":"*** Begin "}}]},"finish_reason":null}]}` + "\n\n" +
						`data: {"id":"chatcmpl_prime","model":"openai/gpt-6.2-astra","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"custom":{"input":"Patch"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}}` + "\n\n" +
						"data: [DONE]\n\n",
				))
			case "wrapper_split_name":
				// Wrapper mode where chunk 1 sends arguments before chunk 2 reveals custom name.
				_, _ = w.Write([]byte(
					`data: {"id":"chatcmpl_wrap_split","model":"glm","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_wrap_1","type":"function","function":{"arguments":"{\"input\":\"*** "}}]},"finish_reason":null}]}` + "\n\n" +
						`data: {"id":"chatcmpl_wrap_split","model":"glm","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"apply_patch","arguments":"Wrapped\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}}` + "\n\n" +
						"data: [DONE]\n\n",
				))
			default:
				_, _ = w.Write([]byte(
					`data: {"id":"chatcmpl_custom_stream","model":"openai/gpt-6.2-astra","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_custom_s1","type":"custom","custom":{"name":"apply_patch","input":"*** Begin "}}]},"finish_reason":null}]}` + "\n\n" +
						`data: {"id":"chatcmpl_custom_stream","model":"openai/gpt-6.2-astra","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"custom":{"input":"Patch"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}}` + "\n\n" +
						"data: [DONE]\n\n",
				))
			}
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id":      "chatcmpl_custom_ns",
			"object":  "chat.completion",
			"created": 1796000002,
			"model":   "openai/gpt-6.2-astra",
			"choices": []any{map[string]any{
				"index": 0,
				"message": map[string]any{
					"role":    "assistant",
					"content": nil,
					"tool_calls": []any{map[string]any{
						"id":   "call_custom_1",
						"type": "custom",
						"custom": map[string]any{
							"name":  "apply_patch",
							"input": "*** Begin Patch\n+ok\n*** End Patch",
						},
					}},
				},
				"finish_reason": "tool_calls",
			}},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 6, "total_tokens": 16},
		})
	}))
	defer upstreamSrv.Close()

	coordServedBody := ""
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"models": []any{}})
		case "/internal/routed-billing/admit":
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "rh_custom_1", AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, NormalizedModel: config.NormalizeModelKey(req.Model),
				Funding: "prepaid", Day: "2026-12-09", BoundCredits: 500,
			})
		case "/internal/routed-billing/close":
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 25})
		case "/v1/chat/completions":
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			coordServedBody = string(raw)
			mu.Unlock()
			var req map[string]any
			_ = json.Unmarshal(raw, &req)
			if stream, _ := req["stream"].(bool); stream {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(
					`data: {"id":"chatcmpl_wrap_split","model":"glm","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_wrap_1","type":"function","function":{"arguments":"{\"input\":\"*** "}}]},"finish_reason":null}]}` + "\n\n" +
						`data: {"id":"chatcmpl_wrap_split","model":"glm","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"apply_patch","arguments":"Wrapped\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}}` + "\n\n" +
						"data: [DONE]\n\n",
				))
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"id": "chatcmpl_coord_wrap", "object": "chat.completion", "created": 1796000003, "model": "openai/gpt-6.2-astra",
				"choices": []any{map[string]any{
					"index": 0, "finish_reason": "tool_calls",
					"message": map[string]any{
						"role": "assistant", "content": nil,
						"tool_calls": []any{map[string]any{
							"id": "call_fn_1", "type": "function",
							"function": map[string]any{"name": "apply_patch", "arguments": `{"input":"via-coord"}`},
						}},
					},
				}},
				"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
			})
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	defer coordSrv.Close()

	customOff := false
	customOn := true
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		testRouterBackendConfig(coordSrv.URL, upstreamSrv.URL)(cfg)
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{
			{
				ID:              "openai/gpt-6.2-astra",
				UpstreamID:      "openai/gpt-6.2-astra",
				AllowSpillover:  true,
				MaxOutputTokens: 128000,
				ContextWindow:   400000,
				Tools:           true,
				CustomTools:     &customOn,
				Reasoning:       true,
				ResponseFormat:  true,
			},
			{
				ID:              "qwen/qwen-4-35b-a3b-uncensored",
				UpstreamID:      "qwen/qwen-4-35b-a3b-uncensored",
				MaxOutputTokens: 16384,
				ContextWindow:   131072,
				Tools:           true,
				CustomTools:     &customOff,
			},
			{
				ID:              "meta-llama/llama-3.1-8b-instruct",
				UpstreamID:      "meta-llama/llama-3.1-8b-instruct",
				MaxOutputTokens: 8192,
				ContextWindow:   131072,
				Tools:           false,
				CustomTools:     &customOff,
			},
		}
	})
	key := createAccountAndKey(t, store, cfg, "acct-custom-tools")

	// 1. Direct POST /v1/chat/completions with ChatCompletionCustomTool + multi-turn custom history.
	chatBody := `{
		"model":"openai/gpt-6.2-astra",
		"tools":[
			{"type":"custom","custom":{"name":"apply_patch","description":"Apply patch","format":{"type":"grammar","grammar":{"syntax":"regex","definition":"^\\*\\*\\*.*"}}}},
			{"type":"custom","custom":{"name":"plain_note","format":{"type":"text"}}}
		],
		"tool_choice":{"type":"custom","custom":{"name":"apply_patch"}},
		"messages":[
			{"role":"user","content":"patch file"},
			{"role":"assistant","content":null,"tool_calls":[{"id":"call_prev","type":"custom","custom":{"name":"plain_note","input":"prev"}}]},
			{"role":"tool","tool_call_id":"call_prev","content":"recorded"}
		]
	}`
	chatRec := postChat(t, h, key, chatBody, nil)
	if chatRec.Code != http.StatusOK {
		t.Fatalf("chat status=%d body=%s", chatRec.Code, chatRec.Body.String())
	}
	var chatOut map[string]any
	if err := json.Unmarshal(chatRec.Body.Bytes(), &chatOut); err != nil {
		t.Fatalf("decode chat response: %v", err)
	}
	tc0 := chatOut["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
	if tc0["type"] != "custom" || tc0["custom"].(map[string]any)["name"] != "apply_patch" {
		t.Fatalf("chat tool_call.custom stripped or corrupted: %#v", tc0)
	}

	// 2. Custom tool rejected on routes with tools:false & on malformed inputs.
	for _, bad := range []string{
		`{"model":"meta-llama/llama-3.1-8b-instruct","tools":[{"type":"custom","custom":{"name":"apply_patch"}}],"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"meta-llama/llama-3.1-8b-instruct","tool_choice":{"type":"custom","custom":{"name":"apply_patch"}},"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"meta-llama/llama-3.1-8b-instruct","messages":[{"role":"user","content":"a"},{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"custom","custom":{"name":"x","input":"y"}}]}]}`,
		`{"model":"qwen/qwen-4-35b-a3b-uncensored","tools":[{"type":"custom","custom":{"name":"bad","format":{"type":"grammar"}}}],"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"qwen/qwen-4-35b-a3b-uncensored","tools":[{"type":"custom","custom":{"description":"missing name"}}],"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"openai/gpt-6.2-astra","tools":[{"type":"custom","custom":{"name":"bad","format":{"type":"grammar"}}}],"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"openai/gpt-6.2-astra","tools":[{"type":"custom","custom":{"description":"missing name"}}],"messages":[{"role":"user","content":"hi"}]}`,
	} {
		rec := postChat(t, h, key, bad, nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("bad custom tool payload returned %d want 400 body=%s", rec.Code, rec.Body.String())
		}
	}

	// 3. Non-streaming POST /v1/responses echoes Responses flat grammar shape & translates native custom tools.
	respBody := `{
		"model":"openai/gpt-6.2-astra",
		"store":false,
		"tools":[{"type":"custom","name":"apply_patch","description":"Apply patch","format":{"type":"grammar","syntax":"regex","definition":"^\\*\\*\\*.*"}}],
		"tool_choice":{"type":"custom","name":"apply_patch"},
		"input":[
			{"type":"message","role":"user","content":"patch it"},
			{"type":"custom_tool_call","call_id":"call_hist_1","name":"apply_patch","input":"old"},
			{"type":"custom_tool_call_output","call_id":"call_hist_1","output":"ok"}
		]
	}`
	respRec := postResponses(t, h, key, respBody, nil)
	if respRec.Code != http.StatusOK {
		t.Fatalf("responses non-stream status=%d body=%s", respRec.Code, respRec.Body.String())
	}
	var respOut map[string]any
	if err := json.Unmarshal(respRec.Body.Bytes(), &respOut); err != nil {
		t.Fatalf("decode responses non-stream: %v", err)
	}
	echoFmt := respOut["tools"].([]any)[0].(map[string]any)["format"].(map[string]any)
	if echoFmt["syntax"] != "regex" || echoFmt["grammar"] != nil {
		t.Fatalf("responses tools echo leaked Chat nested grammar format: %#v", echoFmt)
	}
	if item0 := respOut["output"].([]any)[0].(map[string]any); item0["type"] != "custom_tool_call" || item0["name"] != "apply_patch" {
		t.Fatalf("responses output item unexpected: %#v", item0)
	}

	// 4. Priming chunk before type:"custom" emits NO conflicting function_call events.
	mu.Lock()
	sseMode = "priming"
	mu.Unlock()
	primeRec := postResponses(t, h, key, `{"model":"openai/gpt-6.2-astra","store":false,"stream":true,"tools":[{"type":"custom","name":"apply_patch"}],"input":"prime"}`, nil)
	if primeRec.Code != http.StatusOK {
		t.Fatalf("prime stream status=%d body=%s", primeRec.Code, primeRec.Body.String())
	}
	primeSSE := primeRec.Body.String()
	if strings.Contains(primeSSE, `"type":"function_call"`) || !strings.Contains(primeSSE, `"type":"custom_tool_call"`) || !strings.Contains(primeSSE, `"input":"*** Begin Patch"`) {
		t.Fatalf("priming stream emitted function_call or missed custom_tool_call:\n%s", primeSSE)
	}

	// 5. Hybrid route with active coordinator capacity dispatches to coordinator and
	// wraps custom tool (including nested grammar & split name SSE chunks).
	hybridCoordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{
				"pool": []any{map[string]any{
					"provider_id":      "p-local-1",
					"model_id":         "openai/gpt-6.2-astra",
					"available":        true,
					"routing_eligible": true,
					"slots_free":       1,
					"slots_total":      1,
				}},
			})
		case "/v1/chat/completions":
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			coordServedBody = string(raw)
			mu.Unlock()
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(
				`data: {"id":"chatcmpl_wrap_split","model":"openai/gpt-6.2-astra","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_wrap_1","type":"function","function":{"arguments":"{\"input\":\"*** "}}]},"finish_reason":null}]}` + "\n\n" +
					`data: {"id":"chatcmpl_wrap_split","model":"openai/gpt-6.2-astra","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"name":"apply_patch","arguments":"Wrapped\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}}` + "\n\n" +
					"data: [DONE]\n\n",
			))
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	defer hybridCoordSrv.Close()
	hHybrid, storeHybrid, _, cfgHybrid := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		testRouterBackendConfig(hybridCoordSrv.URL, upstreamSrv.URL)(cfg)
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{{
			ID: "openai/gpt-6.2-astra", UpstreamID: "openai/gpt-6.2-astra",
			AllowSpillover: true, MaxOutputTokens: 128000, ContextWindow: 400000, Tools: true,
		}}
	})
	hybridKey := createAccountAndKey(t, storeHybrid, cfgHybrid, "acct-hybrid-custom")
	coordServedBody = ""
	hybridRec := postResponses(t, hHybrid, hybridKey, `{
		"model":"openai/gpt-6.2-astra",
		"store":false,
		"stream":true,
		"tools":[{"type":"custom","name":"apply_patch","format":{"type":"grammar","grammar":{"syntax":"lark","definition":"start: WORD"}}}],
		"input":"patch via pool"
	}`, nil)
	if hybridRec.Code != http.StatusOK {
		t.Fatalf("hybrid pool_select status=%d body=%s", hybridRec.Code, hybridRec.Body.String())
	}
	mu.Lock()
	gotCoordBody := coordServedBody
	mu.Unlock()
	if !strings.Contains(gotCoordBody, `"type":"function"`) || strings.Contains(gotCoordBody, `"type":"custom"`) || !strings.Contains(gotCoordBody, `start: WORD`) {
		t.Fatalf("hybrid coordinator dispatch must wrap custom tool as function with nested grammar:\n%s", gotCoordBody)
	}
	hybridSSE := hybridRec.Body.String()
	if strings.Contains(hybridSSE, `"type":"function_call"`) || !strings.Contains(hybridSSE, `"input":"*** Wrapped"`) {
		t.Fatalf("wrapper split-name SSE emitted function_call or lost wrapped input:\n%s", hybridSSE)
	}
	// Also verify X-MacProvider-Pool-Select bypasses router_backend before dispatch.
	adapterReq := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	adapterReq.Header.Set("X-MacProvider-Pool-Select", "fast")
	sHybrid := &Server{
		cfg:           cfgHybrid,
		routerBackend: newRouterBackendManager(cfgHybrid.RouterBackend, cfgHybrid.Auth.KeyHashSecret, cfgHybrid.NonStreamRequestTimeout()),
	}
	_, routedWithHeader, _ := sHybrid.willDispatchRouted(adapterReq.Context(), adapterReq, "openai/gpt-6.2-astra")
	if routedWithHeader {
		t.Fatal("X-MacProvider-Pool-Select with allow_spillover must not dispatch to router_backend")
	}

	// 6. Type mismatch on Responses tool_choice returns 400.
	mismatchRec := postResponses(t, h, key, `{
		"model":"openai/gpt-6.2-astra",
		"store":false,
		"tools":[{"type":"function","name":"fn_tool","parameters":{"type":"object"}}],
		"tool_choice":{"type":"custom","name":"fn_tool"},
		"input":"hi"
	}`, nil)
	if mismatchRec.Code != http.StatusBadRequest {
		t.Fatalf("tool_choice mismatch returned status=%d want 400 body=%s", mismatchRec.Code, mismatchRec.Body.String())
	}
}

func TestDiscoveryEnrichesOmittedAndOptedInStaticModels(t *testing.T) {
	enrichTrue := true
	enrichFalse := false
	discovered := []config.RouterBackendModelConfig{{
		ID:                        "deepseek/deepseek-v4.1-flash",
		UpstreamID:                "deepseek/deepseek-v4.1-flash",
		MaxOutputTokens:           131072,
		ContextWindow:             1000000,
		Tools:                     true,
		Reasoning:                 true,
		ResponseFormat:            true,
		Vision:                    true,
		SupportedReasoningEfforts: []string{"none", "low", "high"},
		ReasoningField:            "reasoning_content",
		CreatedAt:                 1795000000,
	}, {
		ID:              "openai/gpt-6.2-astra",
		UpstreamID:      "openai/gpt-6.2-astra",
		MaxOutputTokens: 128000,
		ContextWindow:   400000,
		Tools:           true,
		Reasoning:       true,
		ResponseFormat:  true,
		CustomTools:     &enrichTrue,
		CreatedAt:       1796000000,
	}}

	base := []config.RouterBackendModelConfig{
		// 1. Skeleton route omitting limits & capabilities -> auto-populated.
		{
			ID:         "deepseek/deepseek-v4.1-flash",
			UpstreamID: "deepseek/deepseek-v4.1-flash",
			Aliases:    []string{"deepseek-v4.1-flash"},
		},
		// 2. Stale limits with discovery_enrich:true -> refreshed.
		{
			ID:              "openai/gpt-6.2-astra",
			UpstreamID:      "gpt-6.2-astra",
			MaxOutputTokens: 16384,
			ContextWindow:   200000,
			DiscoveryEnrich: &enrichTrue,
		},
	}

	merged, added := mergeBaseAndDiscoveredModelsWithEnrich(base, discovered, false)
	if added != 0 || len(merged) != 2 {
		t.Fatalf("merged=%d added=%d, want 2 and 0", len(merged), added)
	}
	if merged[0].ContextWindow != 1000000 || merged[0].MaxOutputTokens != 131072 || !merged[0].Tools || !merged[0].Reasoning || !merged[0].ResponseFormat || !merged[0].Vision || merged[0].CreatedAt != 1795000000 {
		t.Fatalf("omitted static model not enriched: %+v", merged[0])
	}
	if merged[1].ContextWindow != 400000 || merged[1].MaxOutputTokens != 128000 || !merged[1].EffectiveCustomTools() || merged[1].CreatedAt != 1796000000 {
		t.Fatalf("opted-in stale static model not refreshed: %+v", merged[1])
	}

	// Explicit discovery_enrich:false keeps omitted limits & manual limits untouched.
	noMutate := []config.RouterBackendModelConfig{{
		ID:              "deepseek/deepseek-v4.1-flash",
		UpstreamID:      "deepseek/deepseek-v4.1-flash",
		DiscoveryEnrich: &enrichFalse,
	}}
	keptOptOut, _ := mergeBaseAndDiscoveredModelsWithEnrich(noMutate, discovered, true)
	if keptOptOut[0].ContextWindow != 0 || keptOptOut[0].MaxOutputTokens != 0 || keptOptOut[0].Tools {
		t.Fatalf("explicit discovery_enrich:false mutated static route: %+v", keptOptOut[0])
	}

	// Minimal OpenAI /v1/models discovery response (no limits, no capabilities) with
	// enrich_static_models:true must NOT wipe explicit static limits or booleans.
	minimalRaw := upstreamDiscoveredModel{ID: "deepseek/deepseek-v4.1-flash", OwnedBy: "deepseek", Created: 1795000001}
	minModel, minPres := convertDiscoveredModelWithPresence(minimalRaw, config.RouterBackendDiscoverySourceConfig{BaseURL: "https://router.example"}, config.RouterBackendDiscoveryConfig{})
	if minPres.ContextWindow || minPres.MaxOutput || minPres.Tools || minPres.Reasoning || minPres.ResponseFormat || minPres.Vision {
		t.Fatalf("minimal OpenAI model unexpectedly marked fields explicit: %+v", minPres)
	}
	staticExplicit := []config.RouterBackendModelConfig{{
		ID:              "deepseek/deepseek-v4.1-flash",
		UpstreamID:      "deepseek/deepseek-v4.1-flash",
		MaxOutputTokens: 131072,
		ContextWindow:   1000000,
		Tools:           true,
		Reasoning:       true,
		ResponseFormat:  true,
		Vision:          true,
	}}
	minMerged, _ := mergeBaseAndDiscoveredModelsWithPresence(
		staticExplicit,
		[]config.RouterBackendModelConfig{minModel},
		map[string]discoveredFieldPresence{"deepseek/deepseek-v4.1-flash": minPres},
		true,
	)
	if minMerged[0].ContextWindow != 1000000 || minMerged[0].MaxOutputTokens != 131072 || !minMerged[0].Tools || !minMerged[0].Reasoning || !minMerged[0].ResponseFormat || !minMerged[0].Vision || minMerged[0].CreatedAt != 1795000001 {
		t.Fatalf("minimal discovery wiped static limits or capabilities: %+v", minMerged[0])
	}

	// Discovery rejects unsafe IDs containing query/delimiter characters and dedups efforts.
	if discoveryModelPermitted(config.RouterBackendDiscoveryConfig{}, "bad?id=1") {
		t.Fatal("discoveryModelPermitted must reject non-public model ID characters")
	}
	withCaps, capsPres := convertDiscoveredModelWithPresence(upstreamDiscoveredModel{
		ID: "openai/gpt-6.2-astra",
		Capabilities: &upstreamDiscoveredCaps{
			CustomTools:               &enrichTrue,
			SupportedReasoningEfforts: []string{"low", "LOW", "high"},
		},
	}, config.RouterBackendDiscoverySourceConfig{BaseURL: "https://router.example"}, config.RouterBackendDiscoveryConfig{})
	if !capsPres.CustomTools || !slices.Equal(withCaps.SupportedReasoningEfforts, []string{"low", "high"}) {
		t.Fatalf("discovery capability parsing unexpected: model=%+v pres=%+v", withCaps, capsPres)
	}

	// Pre-discovery effectiveRouterMaxOutputTokens uses Discovery.DefaultMaxOutputTokens.
	_, _, _, discCfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		testRouterBackendConfig("http://127.0.0.1:1", "http://127.0.0.1:1")(cfg)
		cfg.RouterBackend.Discovery.Enabled = true
		cfg.RouterBackend.Discovery.DefaultMaxOutputTokens = 16384
	})
	srv := &Server{cfg: discCfg}
	if got := srv.effectiveRouterMaxOutputTokens(config.RouterBackendModelConfig{ID: "pending/model"}, false); got != 16384 {
		t.Fatalf("pre-discovery DefaultMaxOutputTokens=%d, want 16384", got)
	}
}

func TestGeneratedDeltaStringBytesCountsCustomToolInput(t *testing.T) {
	delta := json.RawMessage(`{"tool_calls":[{"index":0,"id":"call_1","type":"custom","custom":{"name":"apply_patch","input":"patch-body"}}]}`)
	n, ok := generatedDeltaStringBytes(delta)
	if !ok || n != int64(len("patch-body")) {
		t.Fatalf("generatedDeltaStringBytes=(%d, %v), want (%d, true)", n, ok, len("patch-body"))
	}
}

func TestPartialCapabilitiesDoNotWipeStaticAndPruneEffortMap(t *testing.T) {
	var rawDisc upstreamDiscoveredModel
	if err := json.Unmarshal([]byte(`{
		"id": "deepseek/deepseek-v4.1-flash",
		"capabilities": {
			"max_output_tokens": 32768,
			"supported_reasoning_efforts": ["medium", "high"]
		}
	}`), &rawDisc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	disc, pres := convertDiscoveredModelWithPresence(
		rawDisc,
		config.RouterBackendDiscoverySourceConfig{BaseURL: "https://router.example"},
		config.RouterBackendDiscoveryConfig{},
	)
	if pres.Vision || pres.Tools || pres.Reasoning || pres.ResponseFormat || !pres.MaxOutput {
		t.Fatalf("partial capabilities set wrong presence flags: %+v", pres)
	}
	static := []config.RouterBackendModelConfig{{
		ID:                        "deepseek/deepseek-v4.1-flash",
		UpstreamID:                "deepseek/deepseek-v4.1-flash",
		ContextWindow:             1000000,
		MaxOutputTokens:           65536,
		Vision:                    true,
		Tools:                     true,
		Reasoning:                 true,
		ResponseFormat:            true,
		SupportedReasoningEfforts: []string{"low", "medium", "high"},
		ReasoningEffortMap:        map[string]string{"fast": "low", "deep": "high"},
	}}
	merged, _ := mergeBaseAndDiscoveredModelsWithPresence(
		static,
		[]config.RouterBackendModelConfig{disc},
		map[string]discoveredFieldPresence{"deepseek/deepseek-v4.1-flash": pres},
		true,
	)
	if !merged[0].Vision || !merged[0].Tools || !merged[0].Reasoning || !merged[0].ResponseFormat || merged[0].MaxOutputTokens != 32768 {
		t.Fatalf("partial capabilities wiped static booleans: %+v", merged[0])
	}
	if _, staleKept := merged[0].ReasoningEffortMap["fast"]; staleKept || merged[0].ReasoningEffortMap["deep"] != "high" {
		t.Fatalf("expected stale effort mapping removed and valid mapping retained: %+v", merged[0].ReasoningEffortMap)
	}
}

func TestWillDispatchRoutedMatchesCanonicalIDForAliases(t *testing.T) {
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/poolz" {
			writeJSON(w, http.StatusOK, map[string]any{
				"pool": []any{map[string]any{
					"provider_id":      "p-1",
					"model_id":         "kimi-k3.1-pro-uncensored",
					"available":        true,
					"routing_eligible": true,
					"slots_free":       1,
					"slots_total":      1,
				}},
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
	}))
	defer coordSrv.Close()

	_, _, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		testRouterBackendConfig(coordSrv.URL, "http://127.0.0.1:1")(cfg)
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{{
			ID:             "kimi-k3.1-pro-uncensored",
			UpstreamID:     "kimi-k3.1-pro-uncensored",
			Aliases:        []string{"moonshotai/kimi-k3.1-pro-uncensored"},
			AllowSpillover: true,
		}}
	})
	s := &Server{
		cfg:           cfg,
		client:        coordSrv.Client(),
		now:           time.Now,
		routerBackend: newRouterBackendManager(cfg.RouterBackend, cfg.Auth.KeyHashSecret, cfg.NonStreamRequestTimeout()),
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	_, routed, err := s.willDispatchRouted(req.Context(), req, "moonshotai/kimi-k3.1-pro-uncensored")
	if err != nil {
		t.Fatalf("willDispatchRouted err=%v", err)
	}
	if routed {
		t.Fatal("alias request must recognize canonical coordinator pool availability via modelCfg.ID")
	}
}

func TestResponsesSSEUnnamedToolCallAndCustomValidationParity(t *testing.T) {
	// Exercise responsesInputToChatMessages and validate non-string description
	// consistency across coordinator (!nativeCustom) and routed custom tools.
	msgs, err := responsesInputToChatMessages(nil, json.RawMessage(`"hello"`))
	if err != nil || len(msgs) != 1 || msgs[0]["content"] != "hello" {
		t.Fatalf("responsesInputToChatMessages unexpected: msgs=%+v err=%v", msgs, err)
	}
	if _, transErr := convertResponsesToolsToChatTools([]map[string]any{{
		"type":        "custom",
		"name":        "apply_patch",
		"description": 123,
	}}, false); transErr == nil {
		t.Fatal("expected non-string custom tool description error when !nativeCustom")
	}

	// Verify an unnamed function_call delta before [DONE] allocates a fresh
	// non-colliding output_index and emits response.output_item.added first.
	rec := httptest.NewRecorder()
	adapter := newResponsesAdapter(rec, "resp_unnamed", time.Now)
	adapter.stream = true
	adapter.model = "test-model"
	adapter.WriteHeader(http.StatusOK)
	adapter.handleChatStreamLine(`data: {"id":"c1","model":"test-model","choices":[{"index":0,"delta":{"content":"hi"}}]}`)
	adapter.handleChatStreamLine(`data: {"id":"c1","model":"test-model","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_un","type":"function","function":{"arguments":"{\"a\":1}"}}]},"finish_reason":"tool_calls"}]}`)
	adapter.handleChatStreamLine(`data: [DONE]`)
	adapter.finish()
	sse := rec.Body.String()
	addedIdx := strings.Index(sse, `"id":"fc_call_un"`)
	deltaIdx := strings.Index(sse, `"type":"response.function_call_arguments.delta"`)
	argsDoneIdx := strings.Index(sse, `"type":"response.function_call_arguments.done"`)
	if addedIdx < 0 || deltaIdx < addedIdx || argsDoneIdx < deltaIdx {
		t.Fatalf("expected output_item.added -> delta -> function_call_arguments.done:\n%s", sse)
	}
	if !strings.Contains(sse, `"output_index":1`) {
		t.Fatalf("expected non-colliding output_index 1 for deferred tool call:\n%s", sse)
	}
}

func TestOpenAICustomToolModelPromotesNoneEffortWithTools(t *testing.T) {
	modelCfg := config.RouterBackendModelConfig{
		ID:              "openai/gpt-6.2-astra",
		UpstreamID:      "openai/gpt-6.2-astra",
		ContextWindow:   400000,
		MaxOutputTokens: 128000,
		Reasoning:       true,
		Tools:           true,
	}
	withTools := []byte(`{"model":"openai/gpt-6.2-astra","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"none","tools":[{"type":"function","function":{"name":"ping","parameters":{"type":"object"}}}]}`)
	outWithTools, err := buildRoutedRequestPayload(withTools, chatRequest{Model: modelCfg.ID}, modelCfg, modelCfg.UpstreamID, 256, "ck")
	if err != nil {
		t.Fatalf("buildRoutedRequestPayload(withTools): %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(outWithTools, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["reasoning_effort"] != "low" {
		t.Fatalf("reasoning_effort with tools = %v, want low", parsed["reasoning_effort"])
	}

	withoutTools := []byte(`{"model":"openai/gpt-6.2-astra","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"none"}`)
	outNoTools, err := buildRoutedRequestPayload(withoutTools, chatRequest{Model: modelCfg.ID}, modelCfg, modelCfg.UpstreamID, 256, "ck")
	if err != nil {
		t.Fatalf("buildRoutedRequestPayload(withoutTools): %v", err)
	}
	parsed = nil
	if err := json.Unmarshal(outNoTools, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["reasoning_effort"] != "none" {
		t.Fatalf("reasoning_effort without tools = %v, want none", parsed["reasoning_effort"])
	}

	emptyTools := []byte(`{"model":"openai/gpt-6.2-astra","messages":[{"role":"user","content":"hi"}],"reasoning_effort":"none","tools":[]}`)
	outEmptyTools, err := buildRoutedRequestPayload(emptyTools, chatRequest{Model: modelCfg.ID}, modelCfg, modelCfg.UpstreamID, 256, "ck")
	if err != nil {
		t.Fatalf("buildRoutedRequestPayload(emptyTools): %v", err)
	}
	parsed = nil
	if err := json.Unmarshal(outEmptyTools, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["reasoning_effort"] != "none" {
		t.Fatalf("reasoning_effort with empty tools = %v, want none", parsed["reasoning_effort"])
	}

	upperNone := []byte(`{"model":"openai/gpt-6.2-astra","messages":[{"role":"user","content":"hi"}],"reasoning_effort":" NONE ","tools":[{"type":"function","function":{"name":"ping","parameters":{"type":"object"}}}]}`)
	outUpperNone, err := buildRoutedRequestPayload(upperNone, chatRequest{Model: modelCfg.ID}, modelCfg, modelCfg.UpstreamID, 256, "ck")
	if err != nil {
		t.Fatalf("buildRoutedRequestPayload(upperNone): %v", err)
	}
	parsed = nil
	if err := json.Unmarshal(outUpperNone, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed["reasoning_effort"] != "low" {
		t.Fatalf("reasoning_effort with uppercase NONE + tools = %v, want low", parsed["reasoning_effort"])
	}
}
