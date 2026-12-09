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

	qwen := parsed.Data[byID["qwen/qwen-4-35b-a3b-uncensored"]]
	if !qwen.Available || qwen.Capabilities.ReasoningField != "reasoning_content" || !slices.Equal(qwen.Capabilities.SupportedReasoningEfforts, []string{"none", "low", "high", "xhigh", "max"}) {
		t.Fatalf("qwen metadata unexpected: %+v", qwen)
	}
	if qwen.Capabilities.CustomTools {
		t.Fatalf("qwen should not advertise custom_tools: %+v", qwen.Capabilities)
	}

	kimi := parsed.Data[byID["moonshotai/kimi-k3.1-pro-uncensored"]]
	if !kimi.Available || kimi.Capabilities.ReasoningField != "reasoning_content" || !slices.Equal(kimi.Capabilities.SupportedReasoningEfforts, []string{"low", "high", "max"}) {
		t.Fatalf("kimi metadata unexpected: %+v", kimi)
	}

	gpt := parsed.Data[byID["openai/gpt-6.2-astra"]]
	if !gpt.Available || !gpt.Capabilities.CustomTools || gpt.Created != 1796000000 || !slices.Equal(gpt.Capabilities.SupportedReasoningEfforts, []string{"none", "low", "medium", "high", "xhigh"}) {
		t.Fatalf("gpt-6.2-astra metadata unexpected: %+v", gpt)
	}

	glm := parsed.Data[byID["zai-org/glm-5.3-flash-uncensored"]]
	if glm.Created != 1794182400 {
		t.Fatalf("glm-5.3-flash-uncensored created=%d want 1794182400", glm.Created)
	}
}

func TestRoutedReasoningEffortNormalizationChatAndResponses(t *testing.T) {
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

	cases := []struct {
		endpoint string
		body     string
		want     string
	}{
		{
			endpoint: "/v1/chat/completions",
			body:     `{"model":"qwen/qwen-4-35b-a3b-uncensored","reasoning_effort":"medium","messages":[{"role":"user","content":"hi"}]}`,
			want:     "high",
		},
		{
			endpoint: "/v1/responses",
			body:     `{"model":"qwen/qwen-4-35b-a3b-uncensored","store":false,"reasoning":{"effort":"medium"},"input":"hi"}`,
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

	for i, tc := range cases {
		var rec *httptest.ResponseRecorder
		if tc.endpoint == "/v1/responses" {
			rec = postResponses(t, h, key, tc.body, nil)
		} else {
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
}

func TestRoutedCustomToolsPassthroughChatAndResponses(t *testing.T) {
	var mu sync.Mutex
	var captured []map[string]any
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(raw, &req)
		mu.Lock()
		captured = append(captured, req)
		mu.Unlock()

		if stream, _ := req["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(
				`data: {"id":"chatcmpl_custom_stream","model":"openai/gpt-6.2-astra","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_custom_s1","type":"custom","custom":{"name":"apply_patch","input":"*** Begin "}}]},"finish_reason":null}]}` + "\n\n" +
					`data: {"id":"chatcmpl_custom_stream","model":"openai/gpt-6.2-astra","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"custom":{"input":"Patch"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14}}` + "\n\n" +
					"data: [DONE]\n\n",
			))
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

	coordSrv := newRoutedReliabilityCoordMock(t)
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		testRouterBackendConfig(coordSrv.URL, upstreamSrv.URL)(cfg)
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{{
			ID:              "openai/gpt-6.2-astra",
			UpstreamID:      "openai/gpt-6.2-astra",
			MaxOutputTokens: 128000,
			ContextWindow:   400000,
			Tools:           true,
			Reasoning:       true,
			ResponseFormat:  true,
		}}
	})
	key := createAccountAndKey(t, store, cfg, "acct-custom-tools")

	// 1. Direct POST /v1/chat/completions with ChatCompletionCustomTool (regex grammar) + multi-turn custom history.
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
	choices := chatOut["choices"].([]any)
	msg := choices[0].(map[string]any)["message"].(map[string]any)
	toolCalls := msg["tool_calls"].([]any)
	tc0 := toolCalls[0].(map[string]any)
	if tc0["type"] != "custom" {
		t.Fatalf("chat tool_call type=%v want custom", tc0["type"])
	}
	customOut, _ := tc0["custom"].(map[string]any)
	if customOut["name"] != "apply_patch" || !strings.Contains(customOut["input"].(string), "*** Begin Patch") {
		t.Fatalf("chat tool_call.custom stripped or corrupted: %#v", tc0)
	}

	// Verify multi-turn custom tool_calls survived in upstream messages.
	mu.Lock()
	upReq0 := captured[0]
	mu.Unlock()
	upMsgs := upReq0["messages"].([]any)
	assistantHist := upMsgs[1].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)
	if assistantHist["type"] != "custom" || assistantHist["custom"].(map[string]any)["input"] != "prev" {
		t.Fatalf("multi-turn custom tool_call not preserved upstream: %#v", assistantHist)
	}

	// 2. Non-streaming POST /v1/responses passes native ChatCompletionCustomTool and returns custom_tool_call.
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
	mu.Lock()
	upRespReq := captured[1]
	mu.Unlock()
	upTools := upRespReq["tools"].([]any)
	upTool0 := upTools[0].(map[string]any)
	if upTool0["type"] != "custom" {
		t.Fatalf("responses native custom tool flattened unexpectedly: %#v", upTool0)
	}
	upCustom := upTool0["custom"].(map[string]any)
	upGrammar := upCustom["format"].(map[string]any)["grammar"].(map[string]any)
	if upCustom["name"] != "apply_patch" || upGrammar["syntax"] != "regex" {
		t.Fatalf("responses native custom tool format wrong: %#v", upTool0)
	}
	upChoice := upRespReq["tool_choice"].(map[string]any)
	if upChoice["type"] != "custom" || upChoice["custom"].(map[string]any)["name"] != "apply_patch" {
		t.Fatalf("responses native tool_choice wrong: %#v", upChoice)
	}
	upRespMsgs := upRespReq["messages"].([]any)
	if histCustom := upRespMsgs[1].(map[string]any)["tool_calls"].([]any)[0].(map[string]any); histCustom["type"] != "custom" || histCustom["custom"].(map[string]any)["input"] != "old" {
		t.Fatalf("responses custom_tool_call history not mapped to native custom tool_call: %#v", histCustom)
	}
	var respOut map[string]any
	if err := json.Unmarshal(respRec.Body.Bytes(), &respOut); err != nil {
		t.Fatalf("decode responses non-stream: %v", err)
	}
	respItems := respOut["output"].([]any)
	item0 := respItems[0].(map[string]any)
	if item0["type"] != "custom_tool_call" || item0["name"] != "apply_patch" || !strings.Contains(item0["input"].(string), "*** End Patch") {
		t.Fatalf("responses output item unexpected: %#v", item0)
	}

	// 3. Streaming POST /v1/responses accumulates delta.tool_calls[].custom.input cleanly.
	streamRespBody := `{
		"model":"openai/gpt-6.2-astra",
		"store":false,
		"stream":true,
		"tools":[{"type":"custom","name":"apply_patch"}],
		"input":"patch stream"
	}`
	streamRec := postResponses(t, h, key, streamRespBody, nil)
	if streamRec.Code != http.StatusOK {
		t.Fatalf("responses stream status=%d body=%s", streamRec.Code, streamRec.Body.String())
	}
	sseText := streamRec.Body.String()
	if !strings.Contains(sseText, `"type":"custom_tool_call"`) || !strings.Contains(sseText, `"input":"*** Begin Patch"`) {
		t.Fatalf("responses stream missing native custom_tool_call output:\n%s", sseText)
	}
}

func TestDiscoveryEnrichesOmittedAndOptedInStaticModels(t *testing.T) {
	enrichTrue := true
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
	if !slices.Equal(merged[0].SupportedReasoningEfforts, []string{"none", "low", "high"}) || merged[0].ReasoningField != "reasoning_content" {
		t.Fatalf("omitted static reasoning metadata not enriched: %+v", merged[0])
	}
	if merged[1].ContextWindow != 400000 || merged[1].MaxOutputTokens != 128000 || !merged[1].EffectiveCustomTools() || merged[1].CreatedAt != 1796000000 {
		t.Fatalf("opted-in stale static model not refreshed: %+v", merged[1])
	}

	// Global enrich_static_models:true refreshes even without per-model flag,
	// while explicit discovery_enrich:false preserves manual limits.
	enrichFalse := false
	baseNoFlag := []config.RouterBackendModelConfig{
		{ID: "deepseek/deepseek-v4.1-flash", UpstreamID: "deepseek/deepseek-v4.1-flash", MaxOutputTokens: 16384, ContextWindow: 131072},
		{ID: "openai/gpt-6.2-astra", UpstreamID: "openai/gpt-6.2-astra", MaxOutputTokens: 16384, ContextWindow: 200000, DiscoveryEnrich: &enrichFalse},
	}
	globalMerged, _ := mergeBaseAndDiscoveredModelsWithEnrich(baseNoFlag, discovered, true)
	if globalMerged[0].ContextWindow != 1000000 || globalMerged[0].MaxOutputTokens != 131072 {
		t.Fatalf("global enrich_static_models failed to refresh stale route: %+v", globalMerged[0])
	}
	if globalMerged[1].ContextWindow != 200000 || globalMerged[1].MaxOutputTokens != 16384 {
		t.Fatalf("explicit discovery_enrich:false should keep manual limits: %+v", globalMerged[1])
	}
}

func TestGeneratedDeltaStringBytesCountsCustomToolInput(t *testing.T) {
	delta := json.RawMessage(`{"tool_calls":[{"index":0,"id":"call_1","type":"custom","custom":{"name":"apply_patch","input":"patch-body"}}]}`)
	n, ok := generatedDeltaStringBytes(delta)
	if !ok || n != int64(len("patch-body")) {
		t.Fatalf("generatedDeltaStringBytes=(%d, %v), want (%d, true)", n, ok, len("patch-body"))
	}
}
