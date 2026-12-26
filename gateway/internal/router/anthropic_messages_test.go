package router

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func TestAnthropicMessagesRouteIsFeatureFlaggedOff(t *testing.T) {
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Features.AnthropicMessagesEnabled = false
	})

	resp := postAnthropicMessages(t, h, "", `{"model":"claude","max_tokens":1,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.Code != http.StatusNotFound {
		t.Fatalf("status=%d want 404 body=%s", resp.Code, resp.Body.String())
	}
}

func TestAnthropicMessagesNonStreamingTranslatesThroughBilledChatPath(t *testing.T) {
	var upstreamHits int
	var upstreamBody map[string]any
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		upstreamHits++
		if r.URL.Path != "/v1/chat/completions" {
			t.Fatalf("upstream path=%s want /v1/chat/completions", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&upstreamBody); err != nil {
			t.Fatalf("decode upstream request: %v", err)
		}
		body := `{"id":"chatcmpl_123","object":"chat.completion","created":1,"model":"claude-3-5-sonnet-latest","service_tier":"default",` +
			`"usage":{"prompt_tokens":5,"completion_tokens":7,"total_tokens":12},` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":"done","tool_calls":[{"id":"toolu_lookup","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"mac\"}"}}]},"finish_reason":"tool_calls"}]}`
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, body), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_nonstream")

	reqBody := `{
		"model":"claude-3-5-sonnet-latest",
		"max_tokens":32,
		"system":[{"type":"text","text":"system prompt"}],
		"messages":[{"role":"user","content":[{"type":"text","text":"hello"}]}],
		"tools":[{"type":"custom","name":"lookup","description":"Lookup things","input_schema":{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}}],
		"tool_choice":{"type":"tool","name":"lookup","disable_parallel_tool_use":true},
		"metadata":{"user_id":"u"},
		"stop_sequences":["STOP"],
		"temperature":0.2
	}`
	resp := postAnthropicMessages(t, h, "", reqBody, map[string]string{"X-Api-Key": key})
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	if upstreamHits != 1 {
		t.Fatalf("upstream hits=%d want 1", upstreamHits)
	}
	assertChatRequestField(t, upstreamBody, "model", "claude-3-5-sonnet-latest")
	assertChatRequestField(t, upstreamBody, "max_tokens", float64(32))
	assertChatRequestField(t, upstreamBody, "stream", false)
	assertChatRequestField(t, upstreamBody, "temperature", float64(0.2))
	if stop, _ := upstreamBody["stop"].([]any); len(stop) != 1 || stop[0] != "STOP" {
		t.Fatalf("translated stop=%v want [STOP]", upstreamBody["stop"])
	}
	messages, _ := upstreamBody["messages"].([]any)
	if len(messages) != 2 {
		t.Fatalf("messages=%v want system+user", upstreamBody["messages"])
	}
	if messages[0].(map[string]any)["role"] != "system" || messages[0].(map[string]any)["content"] != "system prompt" {
		t.Fatalf("system message not translated: %v", messages[0])
	}
	tools, _ := upstreamBody["tools"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["type"] != "function" {
		t.Fatalf("tools not translated: %v", upstreamBody["tools"])
	}
	choice := upstreamBody["tool_choice"].(map[string]any)
	if choice["type"] != "function" || choice["function"].(map[string]any)["name"] != "lookup" {
		t.Fatalf("tool_choice not translated: %v", choice)
	}
	assertChatRequestField(t, upstreamBody, "parallel_tool_calls", false)
	if _, ok := upstreamBody["metadata"]; ok {
		t.Fatalf("metadata was forwarded to chat request: %v", upstreamBody["metadata"])
	}

	var anth map[string]any
	if err := json.Unmarshal(resp.Body.Bytes(), &anth); err != nil {
		t.Fatalf("anthropic response json: %v body=%s", err, resp.Body.String())
	}
	if anth["type"] != "message" || anth["role"] != "assistant" || anth["stop_reason"] != "tool_use" {
		t.Fatalf("unexpected Anthropic response envelope: %v", anth)
	}
	content, _ := anth["content"].([]any)
	if len(content) != 2 || content[0].(map[string]any)["type"] != "text" || content[1].(map[string]any)["type"] != "tool_use" {
		t.Fatalf("unexpected Anthropic content blocks: %v", anth["content"])
	}
	usage := anth["usage"].(map[string]any)
	if usage["input_tokens"] != float64(5) || usage["output_tokens"] != float64(7) {
		t.Fatalf("usage=%v want 5/7", usage)
	}
	snap := gatewaySettlementSnapshot(t, dbPath, "acct_anthropic_nonstream")
	if snap.usageRows != 1 || snap.settledRows != 1 || snap.activeRows != 0 {
		t.Fatalf("settlement snapshot=%+v want one settled usage row", snap)
	}
}

func TestAnthropicMessagesNonStreamingIncludesMatchedStopSequence(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"id":"chatcmpl_stopseq","object":"chat.completion","created":1,"model":"claude",` +
			`"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5},` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"stop_sequence","stop_sequence":"STOP"}]}`
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, body), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_nonstream_stop_sequence")

	resp := postAnthropicMessages(t, h, "", `{"model":"claude","max_tokens":8,"stop_sequences":["STOP"],"messages":[{"role":"user","content":"hi"}]}`, map[string]string{"X-Api-Key": key})
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	var anth map[string]any
	if err := json.Unmarshal(resp.Body.Bytes(), &anth); err != nil {
		t.Fatalf("anthropic response json: %v body=%s", err, resp.Body.String())
	}
	if anth["stop_reason"] != "stop_sequence" || anth["stop_sequence"] != "STOP" {
		t.Fatalf("stop reason/sequence=%v/%v want stop_sequence/STOP body=%s", anth["stop_reason"], anth["stop_sequence"], resp.Body.String())
	}
}

func TestAnthropicMessagesNonStreamingInfersStopSequenceFromStopSuffix(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"id":"chatcmpl_stopseq_suffix","object":"chat.completion","created":1,"model":"claude",` +
			`"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5},` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":"doneSTOP"},"finish_reason":"stop"}]}`
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, body), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_nonstream_stop_suffix")

	resp := postAnthropicMessages(t, h, "", `{"model":"claude","max_tokens":8,"stop_sequences":["STOP"],"messages":[{"role":"user","content":"hi"}]}`, map[string]string{"X-Api-Key": key})
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	var anth map[string]any
	if err := json.Unmarshal(resp.Body.Bytes(), &anth); err != nil {
		t.Fatalf("anthropic response json: %v body=%s", err, resp.Body.String())
	}
	if anth["stop_reason"] != "stop_sequence" || anth["stop_sequence"] != "STOP" {
		t.Fatalf("stop reason/sequence=%v/%v want stop_sequence/STOP body=%s", anth["stop_reason"], anth["stop_sequence"], resp.Body.String())
	}
	content, _ := anth["content"].([]any)
	if len(content) != 1 || content[0].(map[string]any)["text"] != "done" {
		t.Fatalf("content=%v want text without stop sequence", anth["content"])
	}
}

func TestAnthropicMessagesRejectsUnsupportedFeaturesBeforeReservation(t *testing.T) {
	var upstreamHits int
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		upstreamHits++
		return responseWithBody(http.StatusOK, nil, `{}`), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_reject")

	for name, tc := range map[string]struct {
		body string
		want string
	}{
		"document":        {`{"model":"claude","max_tokens":8,"messages":[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"abc"}}]}]}`, "document content is not supported"},
		"assistant_image": {`{"model":"claude","max_tokens":8,"messages":[{"role":"assistant","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"abc"}}]}]}`, "not supported"},
		"bad_image_mime":  {`{"model":"claude","max_tokens":8,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/svg+xml","data":"abc"}}]}]}`, "media_type"},
		"empty thinking":  {`{"model":"claude","max_tokens":8,"thinking":{},"messages":[{"role":"user","content":"hi"}]}`, "thinking.type must be enabled, disabled or adaptive"},
		"top_k":           {`{"model":"claude","max_tokens":8,"top_k":5,"messages":[{"role":"user","content":"hi"}]}`, "top_k is not supported"},
		"tool_choice scalar": {`{"model":"claude","max_tokens":8,"tool_choice":"auto","messages":[{"role":"user","content":"hi"}]}`,
			"tool_choice must be an object"},
		"bad user text": {`{"model":"claude","max_tokens":8,"messages":[{"role":"user","content":[{"type":"text","text":7}]}]}`, "text must be a string"},
		"bad assistant text": {`{"model":"claude","max_tokens":8,"messages":[{"role":"assistant","content":[{"type":"text","text":7},{"type":"tool_use","id":"toolu_a","name":"lookup","input":{}}]}]}`,
			"text must be a string"},
		"bad system text": {`{"model":"claude","max_tokens":8,"system":[{"type":"text","text":7}],"messages":[{"role":"user","content":"hi"}]}`, "text must be a string"},
		"scalar tool input": {`{"model":"claude","max_tokens":8,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"toolu_a","name":"lookup","input":7}]}]}`,
			"input must be an object"},
		"array tool input": {`{"model":"claude","max_tokens":8,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"toolu_a","name":"lookup","input":[]}]}]}`,
			"input must be an object"},
		"hosted tool type": {`{"model":"claude","max_tokens":8,"tools":[{"type":"web_search_20250305","name":"web_search","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`,
			"web_search_20250305"},
		"hosted tool with extra fields": {`{"model":"claude","max_tokens":8,"tools":[{"type":"web_search_20250305","name":"web_search","max_uses":3}],"messages":[{"role":"user","content":"hi"}]}`,
			"web_search_20250305"},
		"code execution tool": {`{"model":"claude","max_tokens":8,"tools":[{"type":"code_execution_20250522","name":"code_execution"}],"messages":[{"role":"user","content":"hi"}]}`,
			"code_execution_20250522"},
		"numeric model": {`{"model":7,"max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`,
			"model must be a string"},
		"string max tokens": {`{"model":"claude","max_tokens":"8","messages":[{"role":"user","content":"hi"}]}`,
			"max_tokens must be an integer"},
		"fractional max tokens": {`{"model":"claude","max_tokens":8.5,"messages":[{"role":"user","content":"hi"}]}`,
			"max_tokens must be an integer"},
		"string stream": {`{"model":"claude","max_tokens":8,"stream":"true","messages":[{"role":"user","content":"hi"}]}`,
			"stream must be a boolean"},
		"string temperature": {`{"model":"claude","max_tokens":8,"temperature":"0.2","messages":[{"role":"user","content":"hi"}]}`,
			"temperature must be a number"},
		"string top_p": {`{"model":"claude","max_tokens":8,"top_p":"0.9","messages":[{"role":"user","content":"hi"}]}`,
			"top_p must be a number"},
		"scalar stop sequences": {`{"model":"claude","max_tokens":8,"stop_sequences":"STOP","messages":[{"role":"user","content":"hi"}]}`,
			"stop_sequences must be an array of strings"},
		"numeric stop sequence": {`{"model":"claude","max_tokens":8,"stop_sequences":[7],"messages":[{"role":"user","content":"hi"}]}`,
			"stop_sequences[0] must be a string"},
		"numeric tool choice type": {`{"model":"claude","max_tokens":8,"tool_choice":{"type":7},"messages":[{"role":"user","content":"hi"}]}`,
			"tool_choice.type must be a string"},
		"numeric tool choice name": {`{"model":"claude","max_tokens":8,"tool_choice":{"type":"tool","name":7},"messages":[{"role":"user","content":"hi"}]}`,
			"tool_choice.name must be a string"},
		"numeric tool description": {`{"model":"claude","max_tokens":8,"tools":[{"name":"lookup","description":7,"input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`,
			"tools[0].description must be a string"},
		"scalar tool schema": {`{"model":"claude","max_tokens":8,"tools":[{"name":"lookup","input_schema":"object"}],"messages":[{"role":"user","content":"hi"}]}`,
			"tools[0].input_schema must be an object"},
		"string tool_result is_error": {`{"model":"claude","max_tokens":8,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_a","is_error":"true","content":"failed"}]}]}`,
			"messages[0].content[0].is_error must be a boolean"},
	} {
		t.Run(name, func(t *testing.T) {
			resp := postAnthropicMessages(t, h, key, tc.body, nil)
			if resp.Code != http.StatusBadRequest {
				t.Fatalf("status=%d want 400 body=%s", resp.Code, resp.Body.String())
			}
			if !strings.Contains(resp.Body.String(), `"type":"error"`) || !strings.Contains(resp.Body.String(), tc.want) {
				t.Fatalf("unexpected Anthropic error body=%s want %q", resp.Body.String(), tc.want)
			}
			wantCode := map[string]string{
				"hosted tool type":              "unsupported_tool_type",
				"hosted tool with extra fields": "unsupported_tool_type",
				"code execution tool":           "unsupported_tool_type",
			}[name]
			if wantCode == "" {
				wantCode = "unsupported_content_shape"
			}
			if !strings.Contains(resp.Body.String(), `"code":"`+wantCode+`"`) || !strings.Contains(resp.Body.String(), `"retryable":false`) {
				t.Fatalf("error missing code/retryable metadata: %s", resp.Body.String())
			}
			if wantCode == "unsupported_tool_type" && !strings.Contains(resp.Body.String(), `"param":"tools[0].type"`) {
				t.Fatalf("unsupported_tool_type error missing param: %s", resp.Body.String())
			}
		})
	}
	if upstreamHits != 0 {
		t.Fatalf("unsupported request reached upstream %d times", upstreamHits)
	}
	snap := gatewaySettlementSnapshot(t, dbPath, "acct_anthropic_reject")
	if snap.usageRows != 0 || snap.settledRows != 0 || snap.activeRows != 0 {
		t.Fatalf("unsupported request touched settlement state: %+v", snap)
	}
}

func TestAnthropicMessagesAcceptsTextCacheControlAndZeroMaxTokens(t *testing.T) {
	var capturedBody map[string]any
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if err := json.NewDecoder(r.Body).Decode(&capturedBody); err != nil {
			t.Fatalf("decode upstream request: %v", err)
		}
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{
			"id":"chatcmpl_cache_control_zero",
			"object":"chat.completion",
			"created":1,
			"model":"claude",
			"usage":{"prompt_tokens":5,"completion_tokens":0,"total_tokens":5},
			"choices":[{"index":0,"message":{"role":"assistant","content":""},"finish_reason":"stop"}]
		}`), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_cache_control_zero")

	body := `{"model":"claude","max_tokens":0,"service_tier":"standard_only","tools":[{"name":"lookup","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral"}}],"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}]}`
	resp := postAnthropicMessages(t, h, key, body, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	if got := capturedBody["max_tokens"]; got != float64(0) {
		t.Fatalf("translated max_tokens=%v want 0", got)
	}
	if _, ok := capturedBody["service_tier"]; ok {
		t.Fatalf("translated request unexpectedly preserved Anthropic service_tier: %v", capturedBody)
	}
	tools := capturedBody["tools"].([]any)
	fn := tools[0].(map[string]any)["function"].(map[string]any)
	if fn["name"] != "lookup" {
		t.Fatalf("translated tool=%v want lookup", tools[0])
	}
	messages := capturedBody["messages"].([]any)
	if got := messages[0].(map[string]any)["content"]; got != "hi" {
		t.Fatalf("translated message content=%v want cache_control ignored and text preserved", got)
	}
}

func TestAnthropicMessagesRejectsMalformedToolResultBeforeReservation(t *testing.T) {
	var upstreamHits int
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		upstreamHits++
		return responseWithBody(http.StatusOK, nil, `{}`), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_bad_tool_result")

	for name, body := range map[string]string{
		"non-object array entry": `{"model":"claude","max_tokens":8,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_a","content":["dropped"]}]}]}`,
		"missing text string":    `{"model":"claude","max_tokens":8,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_a","content":[{"type":"text","text":7}]}]}]}`,
		"object content":         `{"model":"claude","max_tokens":8,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_a","content":{"x":1}}]}]}`,
		"number content":         `{"model":"claude","max_tokens":8,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_a","content":7}]}]}`,
		"bool content":           `{"model":"claude","max_tokens":8,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_a","content":true}]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			resp := postAnthropicMessages(t, h, key, body, nil)
			if resp.Code != http.StatusBadRequest {
				t.Fatalf("status=%d want 400 body=%s", resp.Code, resp.Body.String())
			}
			if !strings.Contains(resp.Body.String(), `"code":"unsupported_content_shape"`) || !strings.Contains(resp.Body.String(), `"retryable":false`) {
				t.Fatalf("unexpected error body=%s", resp.Body.String())
			}
		})
	}
	if upstreamHits != 0 {
		t.Fatalf("malformed tool_result reached upstream %d times", upstreamHits)
	}
	snap := gatewaySettlementSnapshot(t, dbPath, "acct_anthropic_bad_tool_result")
	if snap.usageRows != 0 || snap.settledRows != 0 || snap.activeRows != 0 {
		t.Fatalf("malformed tool_result touched settlement state: %+v", snap)
	}
}

func TestAnthropicMessagesNonStreamingInvalidProviderResponseSettlesParsedUsage(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"id":"chatcmpl_bad_tool_args","object":"chat.completion","created":1,"model":"claude",` +
			`"usage":{"prompt_tokens":5,"completion_tokens":7,"total_tokens":12},` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":"","tool_calls":[{"id":"toolu_bad","type":"function","function":{"name":"lookup","arguments":"[1,2]"}}]},"finish_reason":"tool_calls"}]}`
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, body), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_bad_provider")

	body := `{"model":"claude","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
	resp := postAnthropicMessages(t, h, key, body, nil)
	if resp.Code != http.StatusBadGateway {
		t.Fatalf("status=%d want 502 body=%s", resp.Code, resp.Body.String())
	}
	if !strings.Contains(resp.Body.String(), `"type":"error"`) || !strings.Contains(resp.Body.String(), "invalid response") {
		t.Fatalf("unexpected error body=%s", resp.Body.String())
	}
	if !strings.Contains(resp.Body.String(), `"code":"invalid_provider_response"`) || !strings.Contains(resp.Body.String(), `"retryable":true`) {
		t.Fatalf("error missing provider retry metadata: %s", resp.Body.String())
	}
	outcome, source, completion, prompt := usageEventOutcomeAndTokens(t, dbPath, "acct_anthropic_bad_provider")
	if outcome != "invalid_provider_response" || source != "provider_reported" || completion != 7 || prompt != 5 {
		t.Fatalf("usage outcome/source/completion/prompt=%s/%s/%d/%d want invalid_provider_response/provider_reported/7/5", outcome, source, completion, prompt)
	}
}

func TestAnthropicMessagesNonStreamingRejectsToolFinishWithoutToolCalls(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"id":"chatcmpl_tool_finish_empty","object":"chat.completion","created":1,"model":"claude",` +
			`"usage":{"prompt_tokens":5,"completion_tokens":7,"total_tokens":12},` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":"done"},"finish_reason":"tool_calls"}]}`
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, body), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_tool_finish_empty")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.Code != http.StatusBadGateway {
		t.Fatalf("status=%d want 502 body=%s", resp.Code, resp.Body.String())
	}
	if !strings.Contains(resp.Body.String(), `"code":"invalid_provider_response"`) {
		t.Fatalf("unexpected error body=%s", resp.Body.String())
	}
	outcome, source, completion, prompt := usageEventOutcomeAndTokens(t, dbPath, "acct_anthropic_tool_finish_empty")
	if outcome != "invalid_provider_response" || source != "provider_reported" || completion != 7 || prompt != 5 {
		t.Fatalf("usage outcome/source/completion/prompt=%s/%s/%d/%d want invalid_provider_response/provider_reported/7/5", outcome, source, completion, prompt)
	}
}

func TestAnthropicMessagesNonStreamingToolArgumentsNullBecomesEmptyInput(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"id":"chatcmpl_null_args","object":"chat.completion","created":1,"model":"claude",` +
			`"usage":{"prompt_tokens":5,"completion_tokens":7,"total_tokens":12},` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":"","tool_calls":[{"id":"toolu_null","type":"function","function":{"name":"lookup","arguments":"null"}}]},"finish_reason":"tool_calls"}]}`
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, body), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_null_args")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	var anth map[string]any
	if err := json.Unmarshal(resp.Body.Bytes(), &anth); err != nil {
		t.Fatalf("anthropic response json: %v body=%s", err, resp.Body.String())
	}
	content := anth["content"].([]any)
	toolUse := content[0].(map[string]any)
	input, ok := toolUse["input"].(map[string]any)
	if !ok || input == nil || len(input) != 0 {
		t.Fatalf("tool_use input=%#v want empty object", toolUse["input"])
	}
}

func TestAnthropicMessagesNonStreamingLengthTakesPrecedenceOverToolUse(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"id":"chatcmpl_tool_length","object":"chat.completion","created":1,"model":"claude",` +
			`"usage":{"prompt_tokens":5,"completion_tokens":7,"total_tokens":12},` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":"","tool_calls":[{"id":"toolu_len","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"mac\"}"}}]},"finish_reason":"length"}]}`
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, body), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_tool_length")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	var anth map[string]any
	if err := json.Unmarshal(resp.Body.Bytes(), &anth); err != nil {
		t.Fatalf("anthropic response json: %v body=%s", err, resp.Body.String())
	}
	if anth["stop_reason"] != "max_tokens" {
		t.Fatalf("stop_reason=%v want max_tokens body=%s", anth["stop_reason"], resp.Body.String())
	}
	if !strings.Contains(resp.Body.String(), `"type":"tool_use"`) {
		t.Fatalf("tool_use block missing body=%s", resp.Body.String())
	}
}

func TestAnthropicMessagesNonStreamingContentFilterMapsToRefusal(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"id":"chatcmpl_content_filter","object":"chat.completion","created":1,"model":"claude",` +
			`"usage":{"prompt_tokens":5,"completion_tokens":7,"total_tokens":12},` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":null,"refusal":"cannot comply"},"finish_reason":"content_filter"}]}`
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, body), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_content_filter")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	var anth map[string]any
	if err := json.Unmarshal(resp.Body.Bytes(), &anth); err != nil {
		t.Fatalf("anthropic response json: %v body=%s", err, resp.Body.String())
	}
	if anth["stop_reason"] != "refusal" {
		t.Fatalf("stop_reason=%v want refusal body=%s", anth["stop_reason"], resp.Body.String())
	}
	content := anth["content"].([]any)
	text := content[0].(map[string]any)["text"]
	if text != "cannot comply" {
		t.Fatalf("refusal text=%v want visible refusal body=%s", text, resp.Body.String())
	}
}

func TestAnthropicMessagesNonStreamingInvalidProviderResponsePreservesVerifiedFinality(t *testing.T) {
	finality := settlementFinalityTrailerForTest("enforce", settlementPolicyVersion, "verified", "valid", "true", "receipt_verified")
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"id":"chatcmpl_bad_verified","object":"chat.completion","created":1,"model":"claude",` +
			`"usage":{"prompt_tokens":5,"completion_tokens":7,"total_tokens":12},` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":"","unsupported_output":"hidden"},"finish_reason":"stop"}]}`
		h := http.Header{"Content-Type": []string{"application/json"}}
		for key, values := range finality {
			h[key] = values
		}
		return responseWithBody(http.StatusOK, h, body), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_bad_verified_finality")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.Code != http.StatusBadGateway {
		t.Fatalf("status=%d want 502 body=%s", resp.Code, resp.Body.String())
	}
	snap := gatewaySettlementSnapshot(t, dbPath, "acct_anthropic_bad_verified_finality")
	if snap.usageRows != 0 || snap.activeRows != 1 || snap.settledRows != 0 || snap.refundedRows != 0 {
		t.Fatalf("settlement snapshot=%+v want coordinator finality hold without facade debit", snap)
	}
}

func TestAnthropicMessagesNonStreamingRejectsChoiceLessProviderError(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"id":"chatcmpl_error_200","model":"claude","usage":{"prompt_tokens":5,"completion_tokens":7,"total_tokens":12},` +
			`"error":{"message":"provider failed","type":"api_error","code":"upstream_provider_error"}}`
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, body), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_200_error")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.Code != http.StatusBadGateway {
		t.Fatalf("status=%d want 502 body=%s", resp.Code, resp.Body.String())
	}
	outcome, source, completion, prompt := usageEventOutcomeAndTokens(t, dbPath, "acct_anthropic_200_error")
	if outcome != "invalid_provider_response" || source != "provider_reported" || completion != 7 || prompt != 5 {
		t.Fatalf("usage outcome/source/completion/prompt=%s/%s/%d/%d want invalid_provider_response/provider_reported/7/5", outcome, source, completion, prompt)
	}
}

func TestAnthropicMessagesNonStreamingDuplicateProviderKeysSettleParsedUsage(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"id":"chatcmpl_dup","object":"chat.completion","object":"chat.completion.chunk","model":"claude",` +
			`"usage":{"prompt_tokens":5,"completion_tokens":7,"total_tokens":12},` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":"ambiguous"},"finish_reason":"stop"}]}`
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, body), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_dup_provider")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.Code != http.StatusBadGateway {
		t.Fatalf("status=%d want 502 body=%s", resp.Code, resp.Body.String())
	}
	outcome, source, completion, prompt := usageEventOutcomeAndTokens(t, dbPath, "acct_anthropic_dup_provider")
	if outcome != "invalid_provider_response" || source != "provider_reported" || completion != 7 || prompt != 5 {
		t.Fatalf("usage outcome/source/completion/prompt=%s/%s/%d/%d want invalid_provider_response/provider_reported/7/5", outcome, source, completion, prompt)
	}
}

func TestAnthropicMessagesNonStreamingProviderRefusalMapsToText(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"id":"chatcmpl_refusal","object":"chat.completion","created":1,"model":"claude",` +
			`"usage":{"prompt_tokens":5,"completion_tokens":7,"total_tokens":12},` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":null,"refusal":"no"},"finish_reason":"stop"}]}`
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, body), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_refusal_provider")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	var anth map[string]any
	if err := json.Unmarshal(resp.Body.Bytes(), &anth); err != nil {
		t.Fatalf("anthropic response json: %v body=%s", err, resp.Body.String())
	}
	if anth["stop_reason"] != "refusal" {
		t.Fatalf("stop_reason=%v want refusal body=%s", anth["stop_reason"], resp.Body.String())
	}
	content := anth["content"].([]any)
	text := content[0].(map[string]any)["text"]
	if text != "no" {
		t.Fatalf("refusal text=%v want visible refusal body=%s", text, resp.Body.String())
	}
	outcome, source, completion, prompt := usageEventOutcomeAndTokens(t, dbPath, "acct_anthropic_refusal_provider")
	if outcome != "ok" || source != "provider_reported" || completion != 7 || prompt != 5 {
		t.Fatalf("usage outcome/source/completion/prompt=%s/%s/%d/%d want ok/provider_reported/7/5", outcome, source, completion, prompt)
	}
}

func TestAnthropicMessagesNonStreamingRejectsToolCallWithoutName(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"id":"chatcmpl_bad_tool_name","object":"chat.completion","created":1,"model":"claude",` +
			`"usage":{"prompt_tokens":5,"completion_tokens":7,"total_tokens":12},` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":"","tool_calls":[{"id":"toolu_bad","type":"function","function":{"arguments":"{\"q\":\"mac\"}"}}]},"finish_reason":"tool_calls"}]}`
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, body), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_bad_tool_name")

	body := `{"model":"claude","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
	resp := postAnthropicMessages(t, h, key, body, nil)
	if resp.Code != http.StatusBadGateway {
		t.Fatalf("status=%d want 502 body=%s", resp.Code, resp.Body.String())
	}
	if !strings.Contains(resp.Body.String(), `"code":"invalid_provider_response"`) || !strings.Contains(resp.Body.String(), `"retryable":true`) {
		t.Fatalf("unexpected error body=%s", resp.Body.String())
	}
	outcome, source, completion, prompt := usageEventOutcomeAndTokens(t, dbPath, "acct_anthropic_bad_tool_name")
	if outcome != "invalid_provider_response" || source != "provider_reported" || completion != 7 || prompt != 5 {
		t.Fatalf("usage outcome/source/completion/prompt=%s/%s/%d/%d want invalid_provider_response/provider_reported/7/5", outcome, source, completion, prompt)
	}
}

func TestAnthropicMessagesNonStreamingRejectsMissingOrDuplicateToolCallID(t *testing.T) {
	for name, providerBody := range map[string]string{
		"missing id": `{"id":"chatcmpl_bad_tool_id","object":"chat.completion","created":1,"model":"claude",` +
			`"usage":{"prompt_tokens":5,"completion_tokens":7,"total_tokens":12},` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":"","tool_calls":[{"type":"function","function":{"name":"lookup","arguments":"{\"q\":\"mac\"}"}}]},"finish_reason":"tool_calls"}]}`,
		"duplicate id": `{"id":"chatcmpl_dup_tool_id","object":"chat.completion","created":1,"model":"claude",` +
			`"usage":{"prompt_tokens":5,"completion_tokens":7,"total_tokens":12},` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":"","tool_calls":[{"id":"toolu_dup","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"mac\"}"}},{"id":"toolu_dup","type":"function","function":{"name":"write","arguments":"{\"path\":\"/tmp/a\"}"}}]},"finish_reason":"tool_calls"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, providerBody), nil
			})}
			h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
				cfg.Coordinator.BuyerURL = "http://coordinator.test"
				cfg.Features.AnthropicMessagesEnabled = true
			}, WithHTTPClient(client))
			accountID := "acct_anthropic_bad_tool_id_" + strings.ReplaceAll(name, " ", "_")
			key := createAccountAndKey(t, store, cfg, accountID)

			resp := postAnthropicMessages(t, h, key, `{"model":"claude","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
			if resp.Code != http.StatusBadGateway {
				t.Fatalf("status=%d want 502 body=%s", resp.Code, resp.Body.String())
			}
			outcome, source, completion, prompt := usageEventOutcomeAndTokens(t, dbPath, accountID)
			if outcome != "invalid_provider_response" || source != "provider_reported" || completion != 7 || prompt != 5 {
				t.Fatalf("usage outcome/source/completion/prompt=%s/%s/%d/%d want invalid_provider_response/provider_reported/7/5", outcome, source, completion, prompt)
			}
		})
	}
}

func TestAnthropicMessagesToolResultErrorFlagReachesUpstreamAsText(t *testing.T) {
	var upstreamBody map[string]any
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if err := json.NewDecoder(r.Body).Decode(&upstreamBody); err != nil {
			t.Fatalf("decode upstream request: %v", err)
		}
		body := `{"id":"chatcmpl_tool_error","object":"chat.completion","created":1,"model":"claude",` +
			`"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6},` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, body), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_tool_error")

	body := `{"model":"claude","max_tokens":16,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_a","is_error":true,"content":"failed"}]}]}`
	resp := postAnthropicMessages(t, h, key, body, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	messages, _ := upstreamBody["messages"].([]any)
	if len(messages) != 1 || messages[0].(map[string]any)["role"] != "tool" || !strings.Contains(messages[0].(map[string]any)["content"].(string), "Tool error: failed") {
		t.Fatalf("tool_result is_error not preserved in upstream text: %v", upstreamBody["messages"])
	}
}

func TestAnthropicMessagesNonStreamingPreservesWhitespaceOnlyText(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"id":"chatcmpl_whitespace","object":"chat.completion","created":1,"model":"claude",` +
			`"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6},` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":" \n "},"finish_reason":"stop"}]}`
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, body), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_whitespace")

	body := `{"model":"claude","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
	resp := postAnthropicMessages(t, h, key, body, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	var anth struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &anth); err != nil {
		t.Fatalf("decode response: %v body=%s", err, resp.Body.String())
	}
	if len(anth.Content) != 1 || anth.Content[0].Type != "text" || anth.Content[0].Text != " \n " {
		t.Fatalf("content=%+v want one preserved whitespace text block", anth.Content)
	}
}

func TestAnthropicMessagesNonStreamingStripsThinkBlocks(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"id":"chatcmpl_think","object":"chat.completion","created":1,"model":"claude",` +
			`"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8},` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":"<think>hidden</think> visible <think>unterminated"},"finish_reason":"length"}]}`
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, body), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_nonstream_think")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	body := resp.Body.String()
	if strings.Contains(body, "hidden") || strings.Contains(body, "unterminated") || strings.Contains(body, "<think") {
		t.Fatalf("think block leaked into Anthropic response:\n%s", body)
	}
	if !strings.Contains(body, "visible") || !strings.Contains(body, `"stop_reason":"max_tokens"`) {
		t.Fatalf("visible answer or max_tokens terminal missing:\n%s", body)
	}
}

func TestAnthropicMessagesNonStreamingRejectsReasoningContentArray(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"id":"chatcmpl_reasoning_array","object":"chat.completion","created":1,"model":"claude",` +
			`"usage":{"prompt_tokens":5,"completion_tokens":7,"total_tokens":12},` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":[{"type":"reasoning","text":"hidden chain of thought"},{"type":"text","text":"visible"}]},"finish_reason":"stop"}]}`
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, body), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_reasoning_array")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.Code != http.StatusBadGateway {
		t.Fatalf("status=%d want 502 body=%s", resp.Code, resp.Body.String())
	}
	if strings.Contains(resp.Body.String(), "hidden chain of thought") || !strings.Contains(resp.Body.String(), `"code":"invalid_provider_response"`) {
		t.Fatalf("reasoning array content leaked or wrong error:\n%s", resp.Body.String())
	}
	outcome, source, completion, prompt := usageEventOutcomeAndTokens(t, dbPath, "acct_anthropic_reasoning_array")
	if outcome != "invalid_provider_response" || source != "provider_reported" || completion != 7 || prompt != 5 {
		t.Fatalf("usage outcome/source/completion/prompt=%s/%s/%d/%d want invalid_provider_response/provider_reported/7/5", outcome, source, completion, prompt)
	}
}

func TestAnthropicMessagesRejectsDemoTokenBeforeSharedChatAuth(t *testing.T) {
	var upstreamHits int
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		upstreamHits++
		return responseWithBody(http.StatusOK, nil, `{}`), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_demo_reject")

	body := `{"model":"claude","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`
	for name, headers := range map[string]map[string]string{
		"demo only":        {"X-Demo-Token": "demo-token"},
		"bearer and demo":  {"X-Demo-Token": "demo-token", "Authorization": "Bearer " + key},
		"x-api-key demo":   {"X-Demo-Token": "demo-token", "X-Api-Key": key},
		"lowercase header": {"x-demo-token": "demo-token"},
	} {
		t.Run(name, func(t *testing.T) {
			resp := postAnthropicMessages(t, h, "", body, headers)
			if resp.Code != http.StatusUnauthorized {
				t.Fatalf("status=%d want 401 body=%s", resp.Code, resp.Body.String())
			}
			if !strings.Contains(resp.Body.String(), "X-Demo-Token is not supported") {
				t.Fatalf("unexpected body=%s", resp.Body.String())
			}
		})
	}
	if upstreamHits != 0 {
		t.Fatalf("demo-token requests reached upstream %d times", upstreamHits)
	}
	snap := gatewaySettlementSnapshot(t, dbPath, "acct_anthropic_demo_reject")
	if snap.usageRows != 0 || snap.settledRows != 0 || snap.activeRows != 0 {
		t.Fatalf("demo-token requests touched settlement state: %+v", snap)
	}
}

func TestAnthropicMessagesKillSwitchUsesAnthropicErrorShape(t *testing.T) {
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.KillSwitch.AllPublicAPI = true
		cfg.Features.AnthropicMessagesEnabled = true
	})

	resp := postAnthropicMessages(t, h, "", `{"model":"claude","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d want 503 body=%s", resp.Code, resp.Body.String())
	}
	if !strings.Contains(resp.Body.String(), `"type":"error"`) || !strings.Contains(resp.Body.String(), `"code":"public_api_paused"`) || !strings.Contains(resp.Body.String(), `"retryable":true`) {
		t.Fatalf("unexpected Anthropic pause body=%s", resp.Body.String())
	}
}

func TestAnthropicMessagesStreamingEOFCompletesAnthropicMessage(t *testing.T) {
	stream := `data: {"id":"chatcmpl_eof","model":"claude-stream","choices":[{"delta":{"content":"done"},"finish_reason":null}]}`
	stream += "\n\n" + `data: {"id":"chatcmpl_eof","choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`
	stream += "\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_stream_eof")

	body := `{"model":"claude-stream","max_tokens":128,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	resp := postAnthropicMessages(t, h, key, body, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	got := resp.Body.String()
	if strings.Count(got, "event: message_stop") != 1 {
		t.Fatalf("message_stop count=%d want 1\n%s", strings.Count(got, "event: message_stop"), got)
	}
	if !strings.Contains(got, `"stop_reason":"end_turn"`) || !strings.Contains(got, `"output_tokens":4`) {
		t.Fatalf("stream did not emit final message_delta with usage:\n%s", got)
	}
	start := anthropicStreamPayloadForEvent(t, got, "message_start")
	msg, _ := start["message"].(map[string]any)
	usage, _ := msg["usage"].(map[string]any)
	if usage["input_tokens"] == nil || usage["input_tokens"] == float64(0) {
		t.Fatalf("message_start usage=%v want nonzero input_tokens estimate\n%s", usage, got)
	}
}

func TestAnthropicMessagesStreamingIncludesMatchedStopSequence(t *testing.T) {
	stream := `data: {"id":"chatcmpl_stream_stopseq","model":"claude-stream","choices":[{"delta":{"content":"done"},"finish_reason":null}]}`
	stream += "\n\n" + `data: {"id":"chatcmpl_stream_stopseq","choices":[{"delta":{},"finish_reason":"stop_sequence","stop_sequence":"STOP"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`
	stream += "\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_stream_stop_sequence")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude-stream","max_tokens":16,"stream":true,"stop_sequences":["STOP"],"messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	got := resp.Body.String()
	delta := anthropicStreamPayloadForEvent(t, got, "message_delta")
	payload, _ := delta["delta"].(map[string]any)
	if payload["stop_reason"] != "stop_sequence" || payload["stop_sequence"] != "STOP" {
		t.Fatalf("stream stop reason/sequence=%v/%v want stop_sequence/STOP\n%s", payload["stop_reason"], payload["stop_sequence"], got)
	}
}

func TestAnthropicMessagesStreamingInfersStopSequenceFromStopSuffix(t *testing.T) {
	stream := `data: {"id":"chatcmpl_stream_stop_suffix","model":"claude-stream","choices":[{"delta":{"content":"do"},"finish_reason":null}]}`
	stream += "\n\n" + `data: {"id":"chatcmpl_stream_stop_suffix","choices":[{"delta":{"content":"neST"},"finish_reason":null}]}`
	stream += "\n\n" + `data: {"id":"chatcmpl_stream_stop_suffix","choices":[{"delta":{"content":"OP"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`
	stream += "\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_stream_stop_suffix")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude-stream","max_tokens":16,"stream":true,"stop_sequences":["STOP"],"messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	got := resp.Body.String()
	delta := anthropicStreamPayloadForEvent(t, got, "message_delta")
	payload, _ := delta["delta"].(map[string]any)
	if payload["stop_reason"] != "stop_sequence" || payload["stop_sequence"] != "STOP" {
		t.Fatalf("stream stop reason/sequence=%v/%v want stop_sequence/STOP\n%s", payload["stop_reason"], payload["stop_sequence"], got)
	}
	if text := strings.Join(anthropicTextDeltas(t, got), ""); text != "done" {
		t.Fatalf("stream text=%q want done\n%s", text, got)
	}
}

func TestAnthropicMessagesStreamingWithoutUsageReportsFallbackSettlementUsage(t *testing.T) {
	stream := `data: {"id":"chatcmpl_no_usage","model":"claude-stream","choices":[{"delta":{"content":"done"},"finish_reason":null}]}`
	stream += "\n\n" + `data: {"id":"chatcmpl_no_usage","choices":[{"delta":{},"finish_reason":"stop"}]}`
	stream += "\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_stream_no_usage")

	body := `{"model":"claude-stream","max_tokens":128,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	resp := postAnthropicMessages(t, h, key, body, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	got := resp.Body.String()
	delta := anthropicStreamPayloadForEvent(t, got, "message_delta")
	usage, _ := delta["usage"].(map[string]any)
	if usage["input_tokens"] == nil || usage["input_tokens"] == float64(0) || usage["output_tokens"] == nil || usage["output_tokens"] == float64(0) {
		t.Fatalf("message_delta usage=%v want nonzero fallback usage\n%s", usage, got)
	}
	outcome, source, completion, prompt := usageEventOutcomeAndTokens(t, dbPath, "acct_anthropic_stream_no_usage")
	if outcome != "unverified_streaming" || source != "gateway_estimated" || completion <= 0 || prompt <= 0 {
		t.Fatalf("usage outcome/source/completion/prompt=%s/%s/%d/%d want unverified_streaming/gateway_estimated/nonzero", outcome, source, completion, prompt)
	}
	if usage["input_tokens"] != float64(prompt) || usage["output_tokens"] != float64(completion) {
		t.Fatalf("visible usage=%v settlement prompt/completion=%d/%d", usage, prompt, completion)
	}
}

func TestAnthropicMessagesStreamingDoneWithoutUsageReportsVisibleFallbackUsage(t *testing.T) {
	stream := `data: {"id":"chatcmpl_done_no_usage","model":"claude-stream","choices":[{"delta":{"content":"done"},"finish_reason":null}]}`
	stream += "\n\n" + `data: {"id":"chatcmpl_done_no_usage","choices":[{"delta":{},"finish_reason":"stop"}]}`
	stream += "\n\ndata: [DONE]\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_stream_done_no_usage")

	body := `{"model":"claude-stream","max_tokens":128,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	resp := postAnthropicMessages(t, h, key, body, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	got := resp.Body.String()
	delta := anthropicStreamPayloadForEvent(t, got, "message_delta")
	usage, _ := delta["usage"].(map[string]any)
	if usage["input_tokens"] == nil || usage["input_tokens"] == float64(0) || usage["output_tokens"] == nil || usage["output_tokens"] == float64(0) {
		t.Fatalf("message_delta usage=%v want nonzero fallback usage before [DONE] stop\n%s", usage, got)
	}
	outcome, source, completion, prompt := usageEventOutcomeAndTokens(t, dbPath, "acct_anthropic_stream_done_no_usage")
	if outcome != "unverified_streaming" || source != "gateway_estimated" || completion <= 0 || prompt <= 0 {
		t.Fatalf("usage outcome/source/completion/prompt=%s/%s/%d/%d want unverified_streaming/gateway_estimated/nonzero", outcome, source, completion, prompt)
	}
	if usage["input_tokens"] != float64(prompt) || usage["output_tokens"] != float64(completion) {
		t.Fatalf("visible usage=%v settlement prompt/completion=%d/%d", usage, prompt, completion)
	}
}

func TestAnthropicMessagesStreamingStripsThinkBlocks(t *testing.T) {
	stream := `data: {"id":"chatcmpl_stream_think","model":"claude-stream","choices":[{"delta":{"content":"<thi"},"finish_reason":null}]}`
	stream += "\n\n" + `data: {"id":"chatcmpl_stream_think","choices":[{"delta":{"content":"nk>hidden"},"finish_reason":null}]}`
	stream += "\n\n" + `data: {"id":"chatcmpl_stream_think","choices":[{"delta":{"content":"</think> visible <think>trailing"},"finish_reason":"length"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`
	stream += "\n\ndata: [DONE]\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_stream_think")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude-stream","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	body := resp.Body.String()
	if strings.Contains(body, "hidden") || strings.Contains(body, "trailing") || strings.Contains(body, "<think") {
		t.Fatalf("think block leaked into Anthropic stream:\n%s", body)
	}
	if !strings.Contains(body, `"text":" visible "`) || !strings.Contains(body, `"stop_reason":"max_tokens"`) || !strings.Contains(body, "event: message_stop") {
		t.Fatalf("visible stream delta or max_tokens terminal missing:\n%s", body)
	}
}

func TestAnthropicMessagesStreamingTerminalOutputExceededEmitsMessageStop(t *testing.T) {
	stream := `data: {"id":"chatcmpl_stream_cap","model":"claude-stream","choices":[{"delta":{"content":"partial"},"finish_reason":null}]}`
	stream += "\n\n" + `data: {"error":{"message":"cap hit","type":"api_error","code":"stream_output_exceeded","retryable":true}}`
	stream += "\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_stream_output_exceeded_terminal")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude-stream","max_tokens":8,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	body := resp.Body.String()
	if strings.Contains(body, "event: error") || strings.Contains(body, `"code":"stream_output_exceeded"`) {
		t.Fatalf("terminal output-exceeded frame emitted Anthropic error:\n%s", body)
	}
	if !strings.Contains(body, `"stop_reason":"max_tokens"`) || !strings.Contains(body, "event: message_stop") {
		t.Fatalf("terminal output-exceeded frame did not close as max_tokens:\n%s", body)
	}
	delta := anthropicStreamPayloadForEvent(t, body, "message_delta")
	usage, _ := delta["usage"].(map[string]any)
	outcome, source, completion, prompt := usageEventOutcomeAndTokens(t, dbPath, "acct_anthropic_stream_output_exceeded_terminal")
	if outcome != "stream_output_exceeded" || source != "gateway_estimated" || completion <= 0 || prompt <= 0 {
		t.Fatalf("usage outcome/source/completion/prompt=%s/%s/%d/%d want stream_output_exceeded/gateway_estimated/nonzero", outcome, source, completion, prompt)
	}
	if usage["input_tokens"] != float64(prompt) || usage["output_tokens"] != float64(completion) {
		t.Fatalf("visible usage=%v settlement prompt/completion=%d/%d", usage, prompt, completion)
	}
}

func TestAnthropicMessagesStreamingTerminalResponseByteCapExceededRetryReplays(t *testing.T) {
	var upstreamHits int
	stream := `data: {"id":"chatcmpl_stream_response_byte_cap","model":"claude-stream","choices":[{"delta":{"content":"partial"},"finish_reason":null}]}`
	stream += "\n\n" + `data: {"error":{"message":"cap hit","type":"api_error","code":"response_byte_cap_exceeded","retryable":true}}`
	stream += "\n\ndata: [DONE]\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		upstreamHits++
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_response_byte_cap_replay")

	body := `{"model":"claude-stream","max_tokens":8,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	first := postAnthropicMessages(t, h, key, body, nil)
	second := postAnthropicMessages(t, h, key, body, nil)
	if first.Code != http.StatusOK || second.Code != http.StatusOK {
		t.Fatalf("codes first=%d second=%d bodies:\n%s\n%s", first.Code, second.Code, first.Body.String(), second.Body.String())
	}
	if second.Header().Get(idlessDedupeHeader) != idlessDedupeHeaderValue {
		t.Fatalf("second response did not replay; header=%q body=%s", second.Header().Get(idlessDedupeHeader), second.Body.String())
	}
	if upstreamHits != 1 {
		t.Fatalf("upstream hits=%d want 1", upstreamHits)
	}
	if first.Body.String() != second.Body.String() {
		t.Fatalf("replayed byte-cap stream differs:\nfirst=%s\nsecond=%s", first.Body.String(), second.Body.String())
	}
	if strings.Contains(second.Body.String(), "event: error") || strings.Contains(second.Body.String(), `"code":"response_byte_cap_exceeded"`) ||
		!strings.Contains(second.Body.String(), `"stop_reason":"max_tokens"`) || !strings.Contains(second.Body.String(), "event: message_stop") {
		t.Fatalf("replayed byte-cap stream was not a clean max_tokens terminal:\n%s", second.Body.String())
	}
	snap := gatewaySettlementSnapshot(t, dbPath, "acct_anthropic_response_byte_cap_replay")
	if snap.usageRows != 1 || snap.settledRows != 1 || snap.refundedRows != 0 || snap.activeRows != 0 {
		t.Fatalf("settlement snapshot=%+v want one settled usage row and no refund", snap)
	}
}

func TestAnthropicMessagesStreamingTerminalTruncatedEmitsError(t *testing.T) {
	stream := `data: {"id":"chatcmpl_stream_truncated_terminal","model":"claude-stream","choices":[{"delta":{"content":"partial"},"finish_reason":null}]}`
	stream += "\n\n" + `data: {"error":{"message":"line too large","type":"api_error","code":"stream_truncated","retryable":true}}`
	stream += "\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_stream_truncated_terminal")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude-stream","max_tokens":8,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	body := resp.Body.String()
	if !strings.Contains(body, "event: error") || !strings.Contains(body, `"code":"stream_truncated"`) || !strings.Contains(body, "event: message_stop") {
		t.Fatalf("stream_truncated terminal did not emit Anthropic error + close:\n%s", body)
	}
	if strings.Contains(body, `"stop_reason":"max_tokens"`) {
		t.Fatalf("stream_truncated terminal was misclassified as max_tokens:\n%s", body)
	}
	outcome, source, _, _ := usageEventOutcomeAndTokens(t, dbPath, "acct_anthropic_stream_truncated_terminal")
	if outcome != "stream_truncated" || source != "gateway_estimated" {
		t.Fatalf("usage outcome/source=%s/%s want stream_truncated/gateway_estimated", outcome, source)
	}
}

func TestAnthropicMessagesStreamingGatewayOutputExceededRetryReplays(t *testing.T) {
	var upstreamHits int
	stream := `data: {"id":"chatcmpl_gateway_cap","model":"claude-stream","choices":[{"delta":{"content":"visible "},"finish_reason":null}]}`
	stream += "\n\n" + `data: {"id":"chatcmpl_gateway_cap","choices":[{"delta":{"content":"overflow"},"finish_reason":null}]}`
	stream += "\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		upstreamHits++
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_gateway_cap_replay")

	body := `{"model":"claude-stream","max_tokens":1,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	first := postAnthropicMessages(t, h, key, body, nil)
	second := postAnthropicMessages(t, h, key, body, nil)
	if first.Code != http.StatusOK || second.Code != http.StatusOK {
		t.Fatalf("codes first=%d second=%d bodies:\n%s\n%s", first.Code, second.Code, first.Body.String(), second.Body.String())
	}
	if second.Header().Get("X-MacProvider-Dedupe") != "replay" {
		t.Fatalf("second response did not replay; header=%q body=%s", second.Header().Get("X-MacProvider-Dedupe"), second.Body.String())
	}
	if upstreamHits != 1 {
		t.Fatalf("upstream hits=%d want 1", upstreamHits)
	}
	if first.Body.String() != second.Body.String() {
		t.Fatalf("replayed cap stream differs:\nfirst=%s\nsecond=%s", first.Body.String(), second.Body.String())
	}
	if strings.Contains(second.Body.String(), "event: error") || !strings.Contains(second.Body.String(), `"stop_reason":"max_tokens"`) || !strings.Contains(second.Body.String(), "event: message_stop") {
		t.Fatalf("replayed cap stream was not a clean max_tokens terminal:\n%s", second.Body.String())
	}
	delta := anthropicStreamPayloadForEvent(t, second.Body.String(), "message_delta")
	usage, _ := delta["usage"].(map[string]any)
	outcome, source, completion, prompt := usageEventOutcomeAndTokens(t, dbPath, "acct_anthropic_gateway_cap_replay")
	if outcome != "stream_output_exceeded" || source != "gateway_estimated" || completion <= 0 || prompt <= 0 {
		t.Fatalf("usage outcome/source/completion/prompt=%s/%s/%d/%d want stream_output_exceeded/gateway_estimated/nonzero", outcome, source, completion, prompt)
	}
	if usage["output_tokens"] != float64(completion) || usage["output_tokens"] == float64(0) {
		t.Fatalf("visible usage=%v settlement completion=%d want nonzero match", usage, completion)
	}
	snap := gatewaySettlementSnapshot(t, dbPath, "acct_anthropic_gateway_cap_replay")
	if snap.usageRows != 1 || snap.settledRows != 1 || snap.activeRows != 0 {
		t.Fatalf("settlement snapshot=%+v want one settled usage row", snap)
	}
}

func TestAnthropicMessagesStreamingContentFilterMapsToRefusal(t *testing.T) {
	stream := `data: {"id":"chatcmpl_stream_content_filter","model":"claude-stream","choices":[{"delta":{"content":"cannot comply"},"finish_reason":null}]}`
	stream += "\n\n" + `data: {"id":"chatcmpl_stream_content_filter","choices":[{"delta":{},"finish_reason":"content_filter"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`
	stream += "\n\ndata: [DONE]\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_stream_content_filter")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude-stream","max_tokens":8,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	body := resp.Body.String()
	if strings.Contains(body, "event: error") || !strings.Contains(body, `"stop_reason":"refusal"`) || !strings.Contains(body, "event: message_stop") {
		t.Fatalf("content_filter stream did not close as refusal:\n%s", body)
	}
}

func TestAnthropicMessagesStreamingUnknownTerminalErrorSettlesInvalidProviderResponse(t *testing.T) {
	stream := `data: {"id":"chatcmpl_unknown_terminal","model":"claude-stream","choices":[{"delta":{"content":"partial"},"finish_reason":null}]}`
	stream += "\n\n" + `data: {"error":{"message":"provider failed","type":"api_error","code":"upstream_provider_error","retryable":true}}`
	stream += "\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_stream_unknown_terminal")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude-stream","max_tokens":8,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	body := resp.Body.String()
	if !strings.Contains(body, "event: error") || !strings.Contains(body, `"code":"upstream_provider_error"`) || !strings.Contains(body, `"stop_reason":"end_turn"`) || !strings.Contains(body, "event: message_stop") {
		t.Fatalf("unknown terminal error did not close Anthropic stream:\n%s", body)
	}
	outcome, source, _, _ := usageEventOutcomeAndTokens(t, dbPath, "acct_anthropic_stream_unknown_terminal")
	if outcome != "invalid_provider_response" || source != "gateway_estimated" {
		t.Fatalf("usage outcome/source=%s/%s want invalid_provider_response/gateway_estimated", outcome, source)
	}
}

func TestAnthropicMessagesStreamingEOFWithoutFinishReasonFailsClosedWithMessageStop(t *testing.T) {
	stream := `data: {"id":"chatcmpl_truncated","model":"claude-stream","choices":[{"delta":{"content":"partial"},"finish_reason":null}]}`
	stream += "\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_stream_truncated")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude-stream","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	body := resp.Body.String()
	if !strings.Contains(body, "event: error") || !strings.Contains(body, `"code":"invalid_provider_response"`) || !strings.Contains(body, "event: message_stop") {
		t.Fatalf("truncated stream did not emit Anthropic error terminal:\n%s", body)
	}
	outcome, source, _, _ := usageEventOutcomeAndTokens(t, dbPath, "acct_anthropic_stream_truncated")
	if outcome != "invalid_provider_response" || source != "gateway_estimated" {
		t.Fatalf("usage outcome/source=%s/%s want invalid_provider_response/gateway_estimated", outcome, source)
	}
}

func TestAnthropicMessagesStreamingEOFIdlessReplayReturnsCompleteAnthropicBody(t *testing.T) {
	var upstreamHits int
	stream := `data: {"id":"chatcmpl_eof_replay","model":"claude-stream","choices":[{"delta":{"content":"done"},"finish_reason":null}]}`
	stream += "\n\n" + `data: {"id":"chatcmpl_eof_replay","choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`
	stream += "\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		upstreamHits++
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_stream_eof_replay")

	body := `{"model":"claude-stream","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	first := postAnthropicMessages(t, h, key, body, nil)
	second := postAnthropicMessages(t, h, key, body, nil)
	if first.Code != http.StatusOK || second.Code != http.StatusOK {
		t.Fatalf("codes first=%d second=%d bodies:\n%s\n%s", first.Code, second.Code, first.Body.String(), second.Body.String())
	}
	if second.Header().Get("X-MacProvider-Dedupe") != "replay" {
		t.Fatalf("second response did not replay; header=%q", second.Header().Get("X-MacProvider-Dedupe"))
	}
	if upstreamHits != 1 {
		t.Fatalf("upstream hits=%d want 1", upstreamHits)
	}
	if first.Body.String() != second.Body.String() {
		t.Fatalf("replayed EOF stream differs:\nfirst=%s\nsecond=%s", first.Body.String(), second.Body.String())
	}
	if !strings.Contains(second.Body.String(), "event: message_stop") || !strings.Contains(second.Body.String(), `"type":"message_delta"`) {
		t.Fatalf("replay did not include synthesized terminal Anthropic events:\n%s", second.Body.String())
	}
}

func TestAnthropicMessagesStreamingTranslatesEventsAndSettles(t *testing.T) {
	stream := `data: {"id":"chatcmpl_stream","model":"claude-stream","choices":[{"delta":{"content":"hi"},"finish_reason":null}]}`
	stream += "\n\n" + `data: {"id":"chatcmpl_stream","choices":[{"delta":{"tool_calls":[{"index":0,"id":"toolu_1","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"mac\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`
	stream += "\n\ndata: [DONE]\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v1/chat/completions" {
			t.Fatalf("upstream path=%s want chat completions", r.URL.Path)
		}
		var upstream map[string]any
		if err := json.NewDecoder(r.Body).Decode(&upstream); err != nil {
			t.Fatalf("decode upstream request: %v", err)
		}
		if upstream["stream"] != true {
			t.Fatalf("translated stream=%v want true", upstream["stream"])
		}
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_stream")

	body := `{"model":"claude-stream","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	resp := postAnthropicMessages(t, h, key, body, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	got := resp.Body.String()
	for _, want := range []string{
		"event: message_start",
		"event: content_block_start",
		`"type":"text_delta"`,
		`"text":"hi"`,
		`"type":"input_json_delta"`,
		`"partial_json":"{\"q\":\"mac\"}"`,
		`"stop_reason":"tool_use"`,
		"event: message_stop",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("stream missing %q\n%s", want, got)
		}
	}
	snap := gatewaySettlementSnapshot(t, dbPath, "acct_anthropic_stream")
	if snap.usageRows != 1 || snap.settledRows != 1 {
		t.Fatalf("settlement snapshot=%+v want one settled usage row", snap)
	}
}

func TestAnthropicMessagesStreamingLengthTakesPrecedenceOverToolUse(t *testing.T) {
	stream := `data: {"id":"chatcmpl_stream_tool_length","model":"claude-stream","choices":[{"delta":{"tool_calls":[{"index":0,"id":"toolu_len","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"mac\"}"}}]},"finish_reason":"length"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`
	stream += "\n\ndata: [DONE]\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_stream_tool_length")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude-stream","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	body := resp.Body.String()
	if !strings.Contains(body, `"stop_reason":"max_tokens"`) || strings.Contains(body, `"stop_reason":"tool_use"`) {
		t.Fatalf("length finish did not take precedence over tool_use:\n%s", body)
	}
	if !strings.Contains(body, `"type":"tool_use"`) || !strings.Contains(body, "event: message_stop") {
		t.Fatalf("tool_use block or terminal missing:\n%s", body)
	}
}

func TestAnthropicMessagesStreamingAllowsEmptyInitialToolArguments(t *testing.T) {
	stream := `data: {"id":"chatcmpl_empty_args","model":"claude-stream","choices":[{"delta":{"tool_calls":[{"index":0,"id":"toolu_empty","type":"function","function":{"name":"lookup","arguments":""}}]},"finish_reason":null}]}`
	stream += "\n\n" + `data: {"id":"chatcmpl_empty_args","choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"q\":\"mac\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`
	stream += "\n\ndata: [DONE]\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_empty_initial_tool_args")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude-stream","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	body := resp.Body.String()
	if strings.Contains(body, "event: error") || strings.Contains(body, `"code":"invalid_provider_response"`) {
		t.Fatalf("empty initial tool arguments were rejected:\n%s", body)
	}
	if !strings.Contains(body, `"type":"tool_use"`) || !strings.Contains(body, `"partial_json":"{\"q\":\"mac\"}"`) || !strings.Contains(body, `"stop_reason":"tool_use"`) {
		t.Fatalf("tool stream missing expected Anthropic events:\n%s", body)
	}
}

func TestAnthropicMessagesStreamingKeepsStableIndexesForMultipleToolCalls(t *testing.T) {
	stream := `data: {"id":"chatcmpl_multi_tools","model":"claude-stream","choices":[{"delta":{"tool_calls":[` +
		`{"index":0,"id":"toolu_a","type":"function","function":{"name":"lookup"}},` +
		`{"index":1,"id":"toolu_b","type":"function","function":{"name":"write"}}]},"finish_reason":null}]}`
	stream += "\n\n" + `data: {"id":"chatcmpl_multi_tools","choices":[{"delta":{"tool_calls":[` +
		`{"index":0,"function":{"arguments":"{\"q\":\"mac\"}"}},` +
		`{"index":1,"function":{"arguments":"{\"path\":\"/tmp/a\"}"}}]},"finish_reason":"tool_calls"}],` +
		`"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`
	stream += "\n\ndata: [DONE]\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_multi_tool_stream")

	body := `{"model":"claude-stream","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	resp := postAnthropicMessages(t, h, key, body, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	deltas := anthropicInputJSONDeltasByPartial(t, resp.Body.String())
	if deltas[`{"q":"mac"}`] != 0 {
		t.Fatalf("first tool delta index=%d want 0\n%s", deltas[`{"q":"mac"}`], resp.Body.String())
	}
	if deltas[`{"path":"/tmp/a"}`] != 1 {
		t.Fatalf("second tool delta index=%d want 1\n%s", deltas[`{"path":"/tmp/a"}`], resp.Body.String())
	}
}

func TestAnthropicMessagesStreamingBuffersToolCallUntilNameArrives(t *testing.T) {
	stream := `data: {"id":"chatcmpl_split_tool","model":"claude-stream","choices":[{"delta":{"tool_calls":[{"index":0,"id":"toolu_split","type":"function"}]},"finish_reason":null}]}`
	stream += "\n\n" + `data: {"id":"chatcmpl_split_tool","choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"q\":"}}]},"finish_reason":null}]}`
	stream += "\n\n" + `data: {"id":"chatcmpl_split_tool","choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"lookup"}}]},"finish_reason":null}]}`
	stream += "\n\n" + `data: {"id":"chatcmpl_split_tool","choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"mac\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`
	stream += "\n\ndata: [DONE]\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_split_tool_stream")

	body := `{"model":"claude-stream","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	resp := postAnthropicMessages(t, h, key, body, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	got := resp.Body.String()
	if strings.Contains(got, `"name":""`) {
		t.Fatalf("tool block opened before name arrived:\n%s", got)
	}
	if !strings.Contains(got, `"name":"lookup"`) || !strings.Contains(got, `"partial_json":"{\"q\":"`) || !strings.Contains(got, `"partial_json":"\"mac\"}"`) {
		t.Fatalf("split tool call did not flush named block and buffered arguments:\n%s", got)
	}
}

func TestAnthropicMessagesStreamingRejectsLegacyFunctionCallDelta(t *testing.T) {
	stream := `data: {"id":"chatcmpl_function_call","model":"claude-stream","choices":[{"delta":{"function_call":{"name":"lookup","arguments":"{\"q\":\"mac\"}"}},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`
	stream += "\n\ndata: [DONE]\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_stream_function_call")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude-stream","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	body := resp.Body.String()
	if !strings.Contains(body, "event: error") || !strings.Contains(body, `"code":"invalid_provider_response"`) {
		t.Fatalf("legacy function_call stream did not fail closed:\n%s", body)
	}
	outcome, source, _, _ := usageEventOutcomeAndTokens(t, dbPath, "acct_anthropic_stream_function_call")
	if outcome != "invalid_provider_response" || source != "gateway_estimated" {
		t.Fatalf("usage outcome/source=%s/%s want invalid_provider_response/gateway_estimated", outcome, source)
	}
}

func TestAnthropicMessagesStreamingRejectsToolFinishWithoutToolCalls(t *testing.T) {
	stream := `data: {"id":"chatcmpl_stream_tool_finish_empty","model":"claude-stream","choices":[{"delta":{"content":"done"},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`
	stream += "\n\ndata: [DONE]\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_stream_tool_finish_empty")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude-stream","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	body := resp.Body.String()
	if !strings.Contains(body, "event: error") || !strings.Contains(body, `"code":"invalid_provider_response"`) {
		t.Fatalf("tool_calls finish without tool calls did not fail closed:\n%s", body)
	}
	outcome, source, _, _ := usageEventOutcomeAndTokens(t, dbPath, "acct_anthropic_stream_tool_finish_empty")
	if outcome != "invalid_provider_response" || source != "gateway_estimated" {
		t.Fatalf("usage outcome/source=%s/%s want invalid_provider_response/gateway_estimated", outcome, source)
	}
}

func TestAnthropicMessagesStreamingRejectsIncompleteToolCall(t *testing.T) {
	stream := `data: {"id":"chatcmpl_incomplete_tool","model":"claude-stream","choices":[{"delta":{"tool_calls":[{"index":0,"id":"toolu_incomplete","type":"function","function":{"arguments":"{\"q\":\"mac\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`
	stream += "\n\ndata: [DONE]\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_stream_incomplete_tool")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude-stream","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	body := resp.Body.String()
	if !strings.Contains(body, "event: error") || !strings.Contains(body, `"code":"invalid_provider_response"`) {
		t.Fatalf("incomplete tool stream did not fail closed:\n%s", body)
	}
	outcome, source, _, _ := usageEventOutcomeAndTokens(t, dbPath, "acct_anthropic_stream_incomplete_tool")
	if outcome != "invalid_provider_response" || source != "gateway_estimated" {
		t.Fatalf("usage outcome/source=%s/%s want invalid_provider_response/gateway_estimated", outcome, source)
	}
}

func TestAnthropicMessagesStreamingRejectsInvalidToolArguments(t *testing.T) {
	stream := `data: {"id":"chatcmpl_bad_tool_json","model":"claude-stream","choices":[{"delta":{"tool_calls":[{"index":0,"id":"toolu_bad_json","type":"function","function":{"name":"lookup","arguments":"[1,2]"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`
	stream += "\n\ndata: [DONE]\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_stream_bad_tool_json")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude-stream","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	body := resp.Body.String()
	if !strings.Contains(body, "event: error") || !strings.Contains(body, `"code":"invalid_provider_response"`) {
		t.Fatalf("invalid tool JSON stream did not fail closed:\n%s", body)
	}
	outcome, source, _, _ := usageEventOutcomeAndTokens(t, dbPath, "acct_anthropic_stream_bad_tool_json")
	if outcome != "invalid_provider_response" || source != "gateway_estimated" {
		t.Fatalf("usage outcome/source=%s/%s want invalid_provider_response/gateway_estimated", outcome, source)
	}
}

func TestAnthropicMessagesStreamingRejectsMissingDuplicateOrChangedToolID(t *testing.T) {
	for name, stream := range map[string]string{
		"missing id":   `data: {"id":"chatcmpl_missing_stream_id","model":"claude-stream","choices":[{"delta":{"tool_calls":[{"index":0,"type":"function","function":{"name":"lookup","arguments":"{\"q\":\"mac\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}` + "\n\ndata: [DONE]\n\n",
		"duplicate id": `data: {"id":"chatcmpl_dup_stream_id","model":"claude-stream","choices":[{"delta":{"tool_calls":[{"index":0,"id":"toolu_dup","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"mac\"}"}},{"index":1,"id":"toolu_dup","type":"function","function":{"name":"write","arguments":"{\"path\":\"/tmp/a\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}` + "\n\ndata: [DONE]\n\n",
		"changed id before open": `data: {"id":"chatcmpl_change_stream_id","model":"claude-stream","choices":[{"delta":{"tool_calls":[{"index":0,"id":"toolu_a","type":"function","function":{"arguments":"{\"q\":"}}]},"finish_reason":null}]}` +
			"\n\n" + `data: {"id":"chatcmpl_change_stream_id","choices":[{"delta":{"tool_calls":[{"index":0,"id":"toolu_b","function":{"name":"lookup","arguments":"\"mac\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}` +
			"\n\ndata: [DONE]\n\n",
	} {
		t.Run(name, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
			})}
			h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
				cfg.Coordinator.BuyerURL = "http://coordinator.test"
				cfg.Features.AnthropicMessagesEnabled = true
			}, WithHTTPClient(client))
			accountID := "acct_anthropic_stream_tool_id_" + strings.ReplaceAll(name, " ", "_")
			key := createAccountAndKey(t, store, cfg, accountID)

			resp := postAnthropicMessages(t, h, key, `{"model":"claude-stream","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
			body := resp.Body.String()
			if !strings.Contains(body, "event: error") || !strings.Contains(body, `"code":"invalid_provider_response"`) {
				t.Fatalf("tool id stream did not fail closed:\n%s", body)
			}
			outcome, source, _, _ := usageEventOutcomeAndTokens(t, dbPath, accountID)
			if outcome != "invalid_provider_response" || source != "gateway_estimated" {
				t.Fatalf("usage outcome/source=%s/%s want invalid_provider_response/gateway_estimated", outcome, source)
			}
		})
	}
}

func TestAnthropicMessagesStreamingTerminalErrorRefundsInsteadOfSettling(t *testing.T) {
	stream := `data: {"error":{"message":"timeout","type":"api_error","code":"provider_timeout","retryable":true}}`
	stream += "\n\ndata: [DONE]\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_stream_terminal_error")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude-stream","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	body := resp.Body.String()
	if !strings.Contains(body, "event: error") || !strings.Contains(body, `"code":"provider_timeout"`) {
		t.Fatalf("terminal error not translated:\n%s", body)
	}
	if !strings.Contains(body, "event: message_stop") {
		t.Fatalf("terminal error did not close Anthropic stream:\n%s", body)
	}
	snap := gatewaySettlementSnapshot(t, dbPath, "acct_anthropic_stream_terminal_error")
	if snap.usageRows != 0 || snap.settledRows != 0 || snap.activeRows != 0 {
		t.Fatalf("terminal stream error touched settlement state: %+v", snap)
	}
}

func TestAnthropicMessagesStreamingRefusalMapsToText(t *testing.T) {
	stream := `data: {"id":"chatcmpl_refusal","model":"claude-stream","choices":[{"delta":{"refusal":"no"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`
	stream += "\n\ndata: [DONE]\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_stream_refusal")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude-stream","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	body := resp.Body.String()
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, body)
	}
	if strings.Contains(body, "event: error") || !strings.Contains(body, `"text":"no"`) || !strings.Contains(body, `"stop_reason":"refusal"`) || !strings.Contains(body, "event: message_stop") {
		t.Fatalf("refusal stream did not translate to visible refusal terminal:\n%s", body)
	}
	outcome, source, completion, prompt := usageEventOutcomeAndTokens(t, dbPath, "acct_anthropic_stream_refusal")
	if outcome != "unverified_streaming" || source != "provider_reported" || completion != 4 || prompt != 3 {
		t.Fatalf("usage outcome/source/completion/prompt=%s/%s/%d/%d want unverified_streaming/provider_reported/4/3", outcome, source, completion, prompt)
	}
}

func TestAnthropicMessagesStreamingInvalidProviderResponsePreservesVerifiedFinality(t *testing.T) {
	stream := `data: {"id":"chatcmpl_refusal_verified","model":"claude-stream","choices":[{"delta":{"unsupported_output":"no"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":7,"total_tokens":12}}`
	stream += "\n\ndata: [DONE]\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		h := http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}
		h.Set("Trailer", strings.Join(settlementFinalityHeaderNamesForTest(), ", "))
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     h,
			Body:       io.NopCloser(strings.NewReader(stream)),
			Trailer:    settlementFinalityTrailerForTest("enforce", settlementPolicyVersion, "verified", "valid", "true", "receipt_verified"),
		}, nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_stream_bad_verified_finality")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude-stream","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	if !strings.Contains(resp.Body.String(), "event: error") || !strings.Contains(resp.Body.String(), `"code":"invalid_provider_response"`) {
		t.Fatalf("stream did not fail closed:\n%s", resp.Body.String())
	}
	snap := gatewaySettlementSnapshot(t, dbPath, "acct_anthropic_stream_bad_verified_finality")
	if snap.usageRows != 0 || snap.activeRows != 1 || snap.settledRows != 0 || snap.refundedRows != 0 {
		t.Fatalf("settlement snapshot=%+v want coordinator finality hold without facade debit", snap)
	}
}

func TestAnthropicMessagesStreamingRejectsContentAfterFinishReason(t *testing.T) {
	stream := `data: {"id":"chatcmpl_after_finish","model":"claude-stream","choices":[{"delta":{},"finish_reason":"stop"}]}`
	stream += "\n\n" + `data: {"id":"chatcmpl_after_finish","choices":[{"delta":{"content":"late"},"finish_reason":null}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`
	stream += "\n\ndata: [DONE]\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_stream_after_finish")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude-stream","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	body := resp.Body.String()
	if !strings.Contains(body, "event: error") || !strings.Contains(body, `"code":"invalid_provider_response"`) {
		t.Fatalf("post-finish content stream did not fail closed:\n%s", body)
	}
	outcome, source, _, _ := usageEventOutcomeAndTokens(t, dbPath, "acct_anthropic_stream_after_finish")
	if outcome != "invalid_provider_response" || source != "gateway_estimated" {
		t.Fatalf("usage outcome/source=%s/%s want invalid_provider_response/gateway_estimated", outcome, source)
	}
}

func TestAnthropicMessagesStreamingRejectsDuplicateKeyChunk(t *testing.T) {
	stream := `data: {"id":"chatcmpl_dup_stream","model":"claude-stream","choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}],"choices":[{"delta":{"content":"hidden"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`
	stream += "\n\ndata: [DONE]\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_stream_dup_key")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude-stream","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	body := resp.Body.String()
	if !strings.Contains(body, "event: error") || !strings.Contains(body, `"code":"invalid_provider_response"`) {
		t.Fatalf("duplicate-key stream did not fail closed:\n%s", body)
	}
	outcome, source, _, _ := usageEventOutcomeAndTokens(t, dbPath, "acct_anthropic_stream_dup_key")
	if outcome != "invalid_provider_response" || source != "gateway_estimated" {
		t.Fatalf("usage outcome/source=%s/%s want invalid_provider_response/gateway_estimated", outcome, source)
	}
}

func TestAnthropicMessagesStreamingRejectsMultipleChoices(t *testing.T) {
	stream := `data: {"id":"chatcmpl_multi_choice","model":"claude-stream","choices":[{"delta":{"content":"visible"},"finish_reason":"stop"},{"delta":{"content":"hidden"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`
	stream += "\n\ndata: [DONE]\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_stream_multi_choice")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude-stream","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	body := resp.Body.String()
	if !strings.Contains(body, "event: error") || !strings.Contains(body, `"code":"invalid_provider_response"`) {
		t.Fatalf("multi-choice stream did not fail closed:\n%s", body)
	}
	outcome, source, _, _ := usageEventOutcomeAndTokens(t, dbPath, "acct_anthropic_stream_multi_choice")
	if outcome != "invalid_provider_response" || source != "gateway_estimated" {
		t.Fatalf("usage outcome/source=%s/%s want invalid_provider_response/gateway_estimated", outcome, source)
	}
}

func TestAnthropicMessagesStreamingRejectsLateToolDeltaAfterBlockStop(t *testing.T) {
	stream := `data: {"id":"chatcmpl_late_tool","model":"claude-stream","choices":[{"delta":{"tool_calls":[{"index":0,"id":"toolu_late","type":"function","function":{"name":"lookup","arguments":"{\"q\":\"mac\"}"}}]},"finish_reason":null}]}`
	stream += "\n\n" + `data: {"id":"chatcmpl_late_tool","choices":[{"delta":{"content":"after tool"},"finish_reason":null}]}`
	stream += "\n\n" + `data: {"id":"chatcmpl_late_tool","choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":" "}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`
	stream += "\n\ndata: [DONE]\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_stream_late_tool")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude-stream","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	body := resp.Body.String()
	if !strings.Contains(body, "event: error") || !strings.Contains(body, `"code":"invalid_provider_response"`) {
		t.Fatalf("late tool delta stream did not fail closed:\n%s", body)
	}
	outcome, source, _, _ := usageEventOutcomeAndTokens(t, dbPath, "acct_anthropic_stream_late_tool")
	if outcome != "invalid_provider_response" || source != "gateway_estimated" {
		t.Fatalf("usage outcome/source=%s/%s want invalid_provider_response/gateway_estimated", outcome, source)
	}
}

func TestAnthropicMessagesStreamingDoneIgnoresPostTerminalFrames(t *testing.T) {
	stream := `data: {"id":"chatcmpl_done","model":"claude-stream","choices":[{"delta":{"content":"ok"},"finish_reason":null}]}`
	stream += "\n\n" + `data: {"id":"chatcmpl_done","choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`
	stream += "\n\ndata: [DONE]\n\n"
	stream += `data: {"id":"chatcmpl_done","choices":[{"delta":{"content":"hidden"},"finish_reason":"stop"}],"usage":{"prompt_tokens":30,"completion_tokens":40,"total_tokens":70}}`
	stream += "\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_stream_done")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude-stream","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	body := resp.Body.String()
	if strings.Contains(body, "hidden") || !strings.Contains(body, "event: message_stop") {
		t.Fatalf("post-terminal frames affected Anthropic response:\n%s", body)
	}
	outcome, source, completion, prompt := usageEventOutcomeAndTokens(t, dbPath, "acct_anthropic_stream_done")
	if outcome != "unverified_streaming" || source != "provider_reported" || completion != 4 || prompt != 3 {
		t.Fatalf("usage outcome/source/completion/prompt=%s/%s/%d/%d want unverified_streaming/provider_reported/4/3", outcome, source, completion, prompt)
	}
}

func TestAnthropicMessagesStreamingRejectsMixedErrorFrame(t *testing.T) {
	stream := `data: {"id":123,"model":"claude-stream","error":{"message":"ignore mixed error","type":"api_error","code":"upstream_provider_error"},"choices":[{"delta":{"content":"ok"},"finish_reason":null}]}`
	stream += "\n\n" + `data: {"id":123,"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`
	stream += "\n\ndata: [DONE]\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_mixed_error")

	body := `{"model":"claude-stream","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
	resp := postAnthropicMessages(t, h, key, body, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	if !strings.Contains(resp.Body.String(), "event: error") || !strings.Contains(resp.Body.String(), `"code":"invalid_provider_response"`) {
		t.Fatalf("mixed error frame did not fail closed:\n%s", resp.Body.String())
	}
	outcome, source, completion, prompt := usageEventOutcomeAndTokens(t, dbPath, "acct_anthropic_mixed_error")
	if outcome != "invalid_provider_response" || source != "gateway_estimated" || completion < 0 || prompt <= 0 {
		t.Fatalf("usage outcome/source/completion/prompt=%s/%s/%d/%d want invalid_provider_response/gateway_estimated/nonnegative/nonzero", outcome, source, completion, prompt)
	}
}

func TestAnthropicMessagesIdlessReplayReturnsAnthropicBody(t *testing.T) {
	var upstreamHits int
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		upstreamHits++
		body := `{"id":"chatcmpl_replay","object":"chat.completion","created":1,"model":"claude",` +
			`"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5},` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":"cached"},"finish_reason":"stop"}]}`
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, body), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_replay")

	body := `{"model":"claude","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`
	first := postAnthropicMessages(t, h, key, body, nil)
	second := postAnthropicMessages(t, h, key, body, nil)
	if first.Code != http.StatusOK || second.Code != http.StatusOK {
		t.Fatalf("codes first=%d second=%d bodies:\n%s\n%s", first.Code, second.Code, first.Body.String(), second.Body.String())
	}
	if second.Header().Get("X-MacProvider-Dedupe") != "replay" {
		t.Fatalf("second response did not replay; header=%q", second.Header().Get("X-MacProvider-Dedupe"))
	}
	if upstreamHits != 1 {
		t.Fatalf("upstream hits=%d want 1", upstreamHits)
	}
	if first.Body.String() != second.Body.String() {
		t.Fatalf("replayed transformed body differs:\nfirst=%s\nsecond=%s", first.Body.String(), second.Body.String())
	}
	if strings.Contains(second.Body.String(), "chat.completion") || !strings.Contains(second.Body.String(), `"type":"message"`) {
		t.Fatalf("replay cached OpenAI-shaped body instead of Anthropic body: %s", second.Body.String())
	}
}

func TestAnthropicMessagesIdlessDedupeUsesOriginalRequestBody(t *testing.T) {
	var upstreamHits int
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		upstreamHits++
		body := `{"id":"chatcmpl_original_body","object":"chat.completion","created":1,"model":"claude",` +
			`"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5},` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, body), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_original_body_dedupe")

	firstBody := `{"model":"claude","max_tokens":8,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_a","is_error":true,"content":"failed"}]}]}`
	secondBody := `{"model":"claude","max_tokens":8,"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_a","content":"Tool error: failed"}]}]}`
	first := postAnthropicMessages(t, h, key, firstBody, nil)
	second := postAnthropicMessages(t, h, key, secondBody, nil)
	if first.Code != http.StatusOK || second.Code != http.StatusOK {
		t.Fatalf("codes first=%d second=%d bodies:\n%s\n%s", first.Code, second.Code, first.Body.String(), second.Body.String())
	}
	if second.Header().Get("X-MacProvider-Dedupe") == "replay" {
		t.Fatalf("second response replayed despite distinct original Anthropic request body")
	}
	if upstreamHits != 2 {
		t.Fatalf("upstream hits=%d want 2", upstreamHits)
	}
}

func TestAnthropicMessagesIdlessBodylessFallbackErrorIsAnthropicShaped(t *testing.T) {
	large := strings.Repeat("x", idlessDedupeMaxEntryBytes+1024)
	var upstreamHits int
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		upstreamHits++
		body := `{"id":"chatcmpl_large_replay","object":"chat.completion","created":1,"model":"claude",` +
			`"usage":{"prompt_tokens":2,"completion_tokens":3,"total_tokens":5},` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":` + strconv.Quote(large) + `},"finish_reason":"stop"}]}`
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, body), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_bodyless_replay")

	body := `{"model":"claude","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`
	first := postAnthropicMessages(t, h, key, body, nil)
	second := postAnthropicMessages(t, h, key, body, nil)
	if first.Code != http.StatusOK {
		firstBody := first.Body.String()
		if len(firstBody) > 256 {
			firstBody = firstBody[:256]
		}
		t.Fatalf("first status=%d body prefix=%q", first.Code, firstBody)
	}
	if second.Code != http.StatusConflict {
		t.Fatalf("second status=%d want 409 body=%s", second.Code, second.Body.String())
	}
	if !strings.Contains(second.Body.String(), `"type":"error"`) || !strings.Contains(second.Body.String(), `"code":"duplicate_request_id"`) {
		t.Fatalf("bodyless fallback did not use Anthropic error shape: %s", second.Body.String())
	}
	if upstreamHits != 1 {
		t.Fatalf("upstream hits=%d want 1", upstreamHits)
	}
}

func TestAnthropicMessagesSettlementDisclosureIsFlagScoped(t *testing.T) {
	base := makeVerifiedModelSettlementDisclosure(false, false)
	if containsString(base.IncludedPaidEntrypoints, "POST /v1/messages") {
		t.Fatalf("base disclosure unexpectedly includes /v1/messages: %+v", base.IncludedPaidEntrypoints)
	}
	enabled := makeVerifiedModelSettlementDisclosure(false, true)
	if !containsString(enabled.IncludedPaidEntrypoints, "POST /v1/messages") {
		t.Fatalf("enabled disclosure missing /v1/messages: %+v", enabled.IncludedPaidEntrypoints)
	}
}

func postAnthropicMessages(t *testing.T, h http.Handler, bearer, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	return resp
}

func assertChatRequestField(t *testing.T, body map[string]any, field string, want any) {
	t.Helper()
	if got := body[field]; got != want {
		t.Fatalf("translated %s=%v want %v in body=%v", field, got, want, body)
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func anthropicInputJSONDeltasByPartial(t *testing.T, stream string) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, line := range strings.Split(stream, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data: ") || !strings.Contains(line, `"input_json_delta"`) {
			continue
		}
		var payload struct {
			Index int `json:"index"`
			Delta struct {
				Type        string `json:"type"`
				PartialJSON string `json:"partial_json"`
			} `json:"delta"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &payload); err != nil {
			t.Fatalf("decode delta payload %q: %v", line, err)
		}
		if payload.Delta.Type == "input_json_delta" {
			out[payload.Delta.PartialJSON] = payload.Index
		}
	}
	return out
}

func anthropicTextDeltas(t *testing.T, stream string) []string {
	t.Helper()
	var out []string
	for _, line := range strings.Split(stream, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data: ") || !strings.Contains(line, `"text_delta"`) {
			continue
		}
		var payload struct {
			Delta struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"delta"`
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &payload); err != nil {
			t.Fatalf("decode text delta payload %q: %v", line, err)
		}
		if payload.Delta.Type == "text_delta" {
			out = append(out, payload.Delta.Text)
		}
	}
	return out
}

func anthropicStreamPayloadForEvent(t *testing.T, stream, event string) map[string]any {
	t.Helper()
	lines := strings.Split(stream, "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) != "event: "+event {
			continue
		}
		if i+1 >= len(lines) || !strings.HasPrefix(strings.TrimSpace(lines[i+1]), "data: ") {
			t.Fatalf("event %q missing data line in stream:\n%s", event, stream)
		}
		var payload map[string]any
		raw := strings.TrimPrefix(strings.TrimSpace(lines[i+1]), "data: ")
		if err := json.Unmarshal([]byte(raw), &payload); err != nil {
			t.Fatalf("decode %q payload: %v raw=%s", event, err, raw)
		}
		return payload
	}
	t.Fatalf("event %q not found in stream:\n%s", event, stream)
	return nil
}

func TestAnthropicMessagesToolResultRequestTranslation(t *testing.T) {
	var upstreamBody map[string]any
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read upstream body: %v", err)
		}
		if err := json.Unmarshal(raw, &upstreamBody); err != nil {
			t.Fatalf("decode upstream body: %v raw=%s", err, string(raw))
		}
		body := `{"id":"chatcmpl_tools","object":"chat.completion","created":1,"model":"claude",` +
			`"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6},` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, body), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_tools")

	body := `{"model":"claude","max_tokens":16,"messages":[
		{"role":"assistant","content":[{"type":"tool_use","id":"toolu_a","name":"lookup","input":{"q":"mac"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_a","content":[{"type":"text","text":"result"}]}]}
	]}`
	resp := postAnthropicMessages(t, h, key, body, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	messages, _ := upstreamBody["messages"].([]any)
	if len(messages) != 2 {
		t.Fatalf("translated messages=%v want assistant+tool", upstreamBody["messages"])
	}
	assistant := messages[0].(map[string]any)
	toolCalls := assistant["tool_calls"].([]any)
	assistantID, _ := toolCalls[0].(map[string]any)["id"].(string)
	if assistant["role"] != "assistant" || !spec018RequestAcceptedToolCallID(assistantID) {
		t.Fatalf("assistant tool_use translation wrong: %v", assistant)
	}
	tool := messages[1].(map[string]any)
	toolID, _ := tool["tool_call_id"].(string)
	if tool["role"] != "tool" || toolID != assistantID || tool["content"] != "result" {
		t.Fatalf("tool_result translation wrong: %v", tool)
	}
	if assistantID == "toolu_a" {
		t.Fatalf("anthropic toolu_a leaked to coordinator: %v", tool)
	}
}

// Quota refusals typed insufficient_quota (SPEC-006 v0.9.82) keep the
// Anthropic rate_limit_error type, allowance_exhausted included.
func TestAnthropicErrorTypeFromOpenAIInsufficientQuota(t *testing.T) {
	for _, code := range []string{"quota_exhausted", "allowance_exhausted"} {
		if got := anthropicErrorTypeFromOpenAI("insufficient_quota", code); got != "rate_limit_error" {
			t.Fatalf("%s: got %q, want rate_limit_error", code, got)
		}
	}
}

func TestAnthropicMessagesTranslatesUserImageBlocks(t *testing.T) {
	var upstreamBody map[string]any
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if err := json.NewDecoder(r.Body).Decode(&upstreamBody); err != nil {
			t.Fatalf("decode upstream request: %v", err)
		}
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{
			"id":"chatcmpl_anth_img",
			"object":"chat.completion",
			"created":1782864000,
			"model":"claude",
			"usage":{"prompt_tokens":10,"completion_tokens":4,"total_tokens":14},
			"choices":[{"index":0,"message":{"role":"assistant","content":"looks good"},"finish_reason":"stop"}]
		}`), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_img")

	body := `{
		"model":"claude",
		"max_tokens":16,
		"messages":[{"role":"user","content":[
			{"type":"text","text":"describe"},
			{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}},
			{"type":"image","source":{"type":"url","url":"https://example.com/pic.jpg"}}
		]}]
	}`
	resp := postAnthropicMessages(t, h, key, body, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	msgs, _ := upstreamBody["messages"].([]any)
	if len(msgs) != 1 {
		t.Fatalf("messages=%v, want 1", upstreamBody["messages"])
	}
	parts, _ := msgs[0].(map[string]any)["content"].([]any)
	if len(parts) != 3 {
		t.Fatalf("parts=%v, want 3 ordered parts", parts)
	}
	if parts[0].(map[string]any)["type"] != "text" || parts[0].(map[string]any)["text"] != "describe" {
		t.Fatalf("part[0]=%v", parts[0])
	}
	img1 := parts[1].(map[string]any)["image_url"].(map[string]any)["url"]
	img2 := parts[2].(map[string]any)["image_url"].(map[string]any)["url"]
	if img1 != "data:image/png;base64,iVBORw0KGgo=" || img2 != "https://example.com/pic.jpg" {
		t.Fatalf("unexpected translated image URLs: %v, %v", img1, img2)
	}
}

func TestAnthropicMessagesRejectsMalformedBase64AndUnsafeImageURLs(t *testing.T) {
	called := false
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		called = true
		return responseWithBody(http.StatusOK, nil, `{}`), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_img_validate")
	cases := []struct {
		name string
		src  string
	}{
		{"invalid_base64", `{"type":"base64","media_type":"image/png","data":"!!!not-base64!!!"}`},
		{"file_scheme", `{"type":"url","url":"file:///etc/passwd"}`},
		{"http_scheme", `{"type":"url","url":"http://example.com/a.png"}`},
		{"metadata_ip", `{"type":"url","url":"https://169.254.169.254/latest/meta-data/"}`},
		{"svg_data_url", `{"type":"url","url":"data:image/svg+xml;base64,PHN2Zy8+"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			called = false
			body := `{"model":"claude","max_tokens":16,"messages":[{"role":"user","content":[{"type":"image","source":` + tc.src + `}]}]}`
			resp := postAnthropicMessages(t, h, key, body, nil)
			if resp.Code != http.StatusBadRequest || called {
				t.Fatalf("status=%d called=%v body=%s", resp.Code, called, resp.Body.String())
			}
		})
	}
}

func TestAnthropicMessagesTranslatesToolResultImagesForVisionModels(t *testing.T) {
	var upstreamBodies []map[string]any
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/v1/models":
			body, _ := json.Marshal(map[string]any{
				"object": "list",
				"data": []any{
					map[string]any{
						"id": "claude",
						"capabilities": map[string]any{
							"tools":           true,
							"reasoning":       false,
							"response_format": true,
							"vision":          true,
							"context_length":  128000,
							"tool_choice":     []string{"auto", "none"},
						},
					},
				},
			})
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, string(body)), nil
		case "/v1/chat/completions":
			raw, _ := io.ReadAll(r.Body)
			var decoded map[string]any
			_ = json.Unmarshal(raw, &decoded)
			upstreamBodies = append(upstreamBodies, decoded)
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"id":"chatcmpl_tr_img","object":"chat.completion","created":1,"model":"claude","usage":{"prompt_tokens":12,"completion_tokens":4,"total_tokens":16},"choices":[{"index":0,"message":{"role":"assistant","content":"saw image"},"finish_reason":"stop"}]}`), nil
		default:
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{}`), nil
		}
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_tool_img")

	t.Run("image_only_base64_and_url", func(t *testing.T) {
		upstreamBodies = nil
		body := `{
			"model":"claude",
			"max_tokens":16,
			"messages":[
				{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"view","input":{}}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[
					{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"iVBORw0KGgo="}},
					{"type":"image","source":{"type":"url","url":"https://example.com/snap.webp"}}
				]}]}
			]
		}`
		resp := postAnthropicMessages(t, h, key, body, nil)
		if resp.Code != http.StatusOK || len(upstreamBodies) != 1 {
			t.Fatalf("status=%d hits=%d body=%s", resp.Code, len(upstreamBodies), resp.Body.String())
		}
		msgs := upstreamBodies[0]["messages"].([]any)
		if len(msgs) != 3 {
			t.Fatalf("len(msgs)=%d want 3: %#v", len(msgs), msgs)
		}
		toolMsg := msgs[1].(map[string]any)
		if toolMsg["role"] != "tool" || toolMsg["content"] != "[Tool returned 2 images; attached in the following user message]" {
			t.Fatalf("toolMsg=%v", toolMsg)
		}
		userMsg := msgs[2].(map[string]any)
		if userMsg["role"] != "user" {
			t.Fatalf("userMsg=%v", userMsg)
		}
		parts := userMsg["content"].([]any)
		if len(parts) != 2 {
			t.Fatalf("parts=%v want 2", parts)
		}
		if parts[0].(map[string]any)["image_url"].(map[string]any)["url"] != "data:image/jpeg;base64,iVBORw0KGgo=" {
			t.Fatalf("part0=%v", parts[0])
		}
		if parts[1].(map[string]any)["image_url"].(map[string]any)["url"] != "https://example.com/snap.webp" {
			t.Fatalf("part1=%v", parts[1])
		}
	})

	t.Run("mixed_text_and_is_error_with_png_gif", func(t *testing.T) {
		upstreamBodies = nil
		body := `{
			"model":"claude",
			"max_tokens":16,
			"messages":[
				{"role":"assistant","content":[
					{"type":"tool_use","id":"toolu_1","name":"view","input":{}},
					{"type":"tool_use","id":"toolu_2","name":"failview","input":{}}
				]},
				{"role":"user","content":[
					{"type":"tool_result","tool_use_id":"toolu_1","content":[
						{"type":"text","text":"caption"},
						{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}
					]},
					{"type":"tool_result","tool_use_id":"toolu_2","is_error":true,"content":[
						{"type":"image","source":{"type":"base64","media_type":"image/gif","data":"R0lGODlhAQABAAAAACw="}}
					]}
				]}
			]
		}`
		resp := postAnthropicMessages(t, h, key, body, nil)
		if resp.Code != http.StatusOK || len(upstreamBodies) != 1 {
			t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
		}
		msgs := upstreamBodies[0]["messages"].([]any)
		if len(msgs) != 4 {
			t.Fatalf("len(msgs)=%d want 4 (assistant + 2 contiguous tool + 1 user): %#v", len(msgs), msgs)
		}
		if msgs[1].(map[string]any)["role"] != "tool" || msgs[1].(map[string]any)["content"] != "caption" {
			t.Fatalf("msg[1]=%v", msgs[1])
		}
		if msgs[2].(map[string]any)["role"] != "tool" || msgs[2].(map[string]any)["content"] != "Tool error: [Tool returned 1 image; attached in the following user message]" {
			t.Fatalf("msg[2]=%v", msgs[2])
		}
		if msgs[3].(map[string]any)["role"] != "user" {
			t.Fatalf("msg[3]=%v", msgs[3])
		}
		if len(msgs[3].(map[string]any)["content"].([]any)) != 2 {
			t.Fatalf("expected 2 attached images in trailing user message: %v", msgs[3])
		}
	})

	t.Run("sibling_tool_results_and_empty_text_stay_contiguous_then_followup_text", func(t *testing.T) {
		upstreamBodies = nil
		body := `{
			"model":"claude",
			"max_tokens":16,
			"messages":[
				{"role":"assistant","content":[
					{"type":"tool_use","id":"toolu_1","name":"view","input":{}},
					{"type":"tool_use","id":"toolu_2","name":"pwd","input":{}}
				]},
				{"role":"user","content":[
					{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]},
					{"type":"text","text":""},
					{"type":"tool_result","tool_use_id":"toolu_2","content":"/tmp"},
					{"type":"text","text":"follow up"}
				]}
			]
		}`
		resp := postAnthropicMessages(t, h, key, body, nil)
		if resp.Code != http.StatusOK || len(upstreamBodies) != 1 {
			t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
		}
		msgs := upstreamBodies[0]["messages"].([]any)
		if len(msgs) != 4 {
			t.Fatalf("len(msgs)=%d want 4: %#v", len(msgs), msgs)
		}
		if msgs[1].(map[string]any)["role"] != "tool" || msgs[2].(map[string]any)["role"] != "tool" || msgs[2].(map[string]any)["content"] != "/tmp" {
			t.Fatalf("expected contiguous tool messages, got %#v", msgs)
		}
		parts := msgs[3].(map[string]any)["content"].([]any)
		if len(parts) != 2 || parts[0].(map[string]any)["type"] != "image_url" || parts[1].(map[string]any)["text"] != "follow up" {
			t.Fatalf("unexpected trailing user parts: %#v", parts)
		}
	})
}

func TestAnthropicMessagesToolResultImagesForTextOnlyAndVisionRoutedModels(t *testing.T) {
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
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{HoldID: "hold-" + req.RequestID, BoundCredits: 1000, Funding: "prepaid", Day: req.Day, PromptCacheWritePPM: testCacheWritePPM(req)})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordSrv.Close()

	var upstreamBody map[string]any
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		upstreamBody = nil
		_ = json.Unmarshal(raw, &upstreamBody)
		writeJSON(w, http.StatusOK, map[string]any{
			"id": "up", "object": "chat.completion", "created": 1700000000, "model": "upstream-model",
			"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "ok"}}},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 2, "total_tokens": 12},
		})
	}))
	defer up.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = coordSrv.URL
		cfg.Coordinator.OperatorURL = coordSrv.URL
		cfg.Features.AnthropicMessagesEnabled = true
		cfg.RouterBackend.Enabled = true
		cfg.RouterBackend.TimeoutSeconds = 5
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{
			{
				ID: "deepseek/deepseek-v4.1-flash-1214", UpstreamID: "deepseek/deepseek-v4.1-flash-1214",
				BaseURL: up.URL, MaxOutputTokens: 1024, ContextWindow: 32768, Vision: false, AllowRemoteImageURLs: false,
			},
			{
				ID: "anthropic/claude-sonnet-5.5", UpstreamID: "anthropic/claude-sonnet-5.5",
				BaseURL: up.URL, MaxOutputTokens: 1024, ContextWindow: 32768, Vision: true, AllowRemoteImageURLs: true,
			},
		}
	})
	key := createAccountAndKey(t, store, cfg, "acct_routed_tool_img")

	toolImgPayload := `{
		"model":"deepseek/deepseek-v4.1-flash-1214",
		"max_tokens":16,
		"messages":[
			{"role":"assistant","content":[{"type":"tool_use","id":"toolu_read_1","name":"Read","input":{"file_path":"a.png"}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_read_1","content":[
				{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}
			]}]}
		]
	}`
	resp := postAnthropicMessages(t, h, key, toolImgPayload, nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("text-only routed tool_result image status=%d body=%s", resp.Code, resp.Body.String())
	}
	rawUp, _ := json.Marshal(upstreamBody)
	if strings.Contains(string(rawUp), `"image_url"`) {
		t.Fatalf("text-only upstream payload must not contain image_url: %s", string(rawUp))
	}
	msgs := upstreamBody["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("expected exactly 2 messages (no synthetic user msg), got %d: %s", len(msgs), string(rawUp))
	}
	if msgs[1].(map[string]any)["role"] != "tool" || msgs[1].(map[string]any)["content"] != anthropicOmittedToolResultImagePlaceholder {
		t.Fatalf("msg[1]=%v", msgs[1])
	}

	// Top-level user image on text-only model must still fail with 400 unsupported_media.
	topLevelImg := `{"model":"deepseek/deepseek-v4.1-flash-1214","max_tokens":16,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}]}`
	topResp := postAnthropicMessages(t, h, key, topLevelImg, nil)
	if topResp.Code != http.StatusBadRequest || !strings.Contains(topResp.Body.String(), "unsupported_media") {
		t.Fatalf("expected 400 unsupported_media for top-level image on text-only model, got %d body=%s", topResp.Code, topResp.Body.String())
	}

	// count_tokens omits vision media allowance for text-only model, keeps it for vision model.
	countTokens := func(body string) int64 {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Api-Key", key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("count_tokens status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out struct {
			InputTokens int64 `json:"input_tokens"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.InputTokens
	}
	textOnlyTokens := countTokens(toolImgPayload)
	visionPayload := strings.Replace(toolImgPayload, "deepseek/deepseek-v4.1-flash-1214", "anthropic/claude-sonnet-5.5", 1)
	visionTokens := countTokens(visionPayload)
	if visionTokens-textOnlyTokens < 900 {
		t.Fatalf("expected vision count_tokens (%d) to include image allowance vs text-only (%d)", visionTokens, textOnlyTokens)
	}
}

func TestAnthropicMessagesRejectsMalformedAndUnsafeToolResultImages(t *testing.T) {
	var upstreamHits int
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		upstreamHits++
		return responseWithBody(http.StatusOK, nil, `{}`), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
		cfg.RouterBackend.Enabled = true
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{{
			ID: "deepseek/deepseek-v4.1-flash-1214", UpstreamID: "deepseek/deepseek-v4.1-flash-1214",
			BaseURL: "http://unused.invalid", MaxOutputTokens: 1024, ContextWindow: 32768, Vision: false,
		}}
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_bad_tool_img")

	cases := []struct {
		name  string
		model string
		tr    string
	}{
		{"invalid_base64", "claude", `[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"!!!bad!!!"}}]`},
		{"invalid_base64_text_only", "deepseek/deepseek-v4.1-flash-1214", `[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"!!!bad!!!"}}]`},
		{"svg_mime", "claude", `[{"type":"image","source":{"type":"base64","media_type":"image/svg+xml","data":"PHN2Zy8+"}}]`},
		{"unknown_image_key", "claude", `[{"type":"image","extra":1,"source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]`},
		{"unknown_source_key", "claude", `[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo=","extra":"x"}}]`},
		{"file_scheme", "claude", `[{"type":"image","source":{"type":"url","url":"file:///etc/passwd"}}]`},
		{"http_scheme", "claude", `[{"type":"image","source":{"type":"url","url":"http://example.com/a.png"}}]`},
		{"metadata_ip", "claude", `[{"type":"image","source":{"type":"url","url":"https://169.254.169.254/latest/meta-data/"}}]`},
		{"document_block", "claude", `[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"abc"}}]`},
		{"missing_type", "claude", `[{"text":"hello"}]`},
		{"missing_text", "claude", `[{"type":"text"}]`},
		{"bad_cache_control", "claude", `[{"type":"image","cache_control":{"type":"persistent"},"source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"model":` + strconv.Quote(tc.model) + `,"max_tokens":16,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"view","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + tc.tr + `}]}]}`
			resp := postAnthropicMessages(t, h, key, body, nil)
			if resp.Code != http.StatusBadRequest {
				t.Fatalf("status=%d want 400 body=%s", resp.Code, resp.Body.String())
			}
		})
	}

	// Exceeding routedMaxImagePartsPerRequest inside tool_result fails closed.
	var manyImgs []string
	for i := 0; i <= routedMaxImagePartsPerRequest; i++ {
		manyImgs = append(manyImgs, `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}`)
	}
	tooManyBody := `{"model":"deepseek/deepseek-v4.1-flash-1214","max_tokens":16,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"view","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[` + strings.Join(manyImgs, ",") + `]}]}]}`
	resp := postAnthropicMessages(t, h, key, tooManyBody, nil)
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("too many tool_result images status=%d body=%s", resp.Code, resp.Body.String())
	}

	// Top-level user images and tool_result images share the 100-image request count cap.
	var top50, tr51 []string
	for i := 0; i < 50; i++ {
		top50 = append(top50, `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}`)
	}
	for i := 0; i < 51; i++ {
		tr51 = append(tr51, `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}`)
	}
	sharedCountBody := `{"model":"deepseek/deepseek-v4.1-flash-1214","max_tokens":16,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"view","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[` + strings.Join(tr51, ",") + `]},` + strings.Join(top50, ",") + `]}]}`
	respSharedCount := postAnthropicMessages(t, h, key, sharedCountBody, nil)
	if respSharedCount.Code != http.StatusBadRequest || !strings.Contains(respSharedCount.Body.String(), "exceeds maximum of") {
		t.Fatalf("shared count cap status=%d body=%s", respSharedCount.Code, respSharedCount.Body.String())
	}

	if upstreamHits != 0 {
		t.Fatalf("invalid tool_result image reached upstream %d times", upstreamHits)
	}
	snap := gatewaySettlementSnapshot(t, dbPath, "acct_anthropic_bad_tool_img")
	if snap.usageRows != 0 || snap.settledRows != 0 || snap.activeRows != 0 {
		t.Fatalf("invalid tool_result image touched settlement state: %+v", snap)
	}

	// Top-level user images and tool_result images share the 32 MiB total decoded data-image byte cap.
	t.Run("shared_total_data_bytes_cap_top_level_and_tool_result", func(t *testing.T) {
		var byteUpstreamHits int
		bClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			byteUpstreamHits++
			return responseWithBody(http.StatusOK, nil, `{}`), nil
		})}
		hb, sb, dbBytes, cfgb := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
			cfg.Coordinator.BuyerURL = "http://coordinator.test"
			cfg.Features.AnthropicMessagesEnabled = true
			cfg.Limits.RequestBodyBytes = 64 << 20
			cfg.RouterBackend.Enabled = true
			cfg.RouterBackend.Models = []config.RouterBackendModelConfig{{
				ID: "anthropic/claude-sonnet-5.5", UpstreamID: "anthropic/claude-sonnet-5.5",
				BaseURL: "http://unused.invalid", MaxOutputTokens: 1024, ContextWindow: 32768, Vision: true,
			}}
		}, WithHTTPClient(bClient))
		keyb := createAccountAndKey(t, sb, cfgb, "acct_anthropic_shared_img_bytes")
		// 9 images x 3.8 MiB decoded (< 4 MiB per-image limit) = 34.2 MiB > 32 MiB shared request limit.
		chunkB64 := base64.StdEncoding.EncodeToString(make([]byte, (38*1024*1024)/10))
		imgBlock := `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + chunkB64 + `"}}`
		var top4, tr5 []string
		for i := 0; i < 4; i++ {
			top4 = append(top4, imgBlock)
		}
		for i := 0; i < 5; i++ {
			tr5 = append(tr5, imgBlock)
		}
		byteCapBody := `{"model":"anthropic/claude-sonnet-5.5","max_tokens":16,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"view","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[` + strings.Join(tr5, ",") + `]},` + strings.Join(top4, ",") + `]}]}`
		respBytes := postAnthropicMessages(t, hb, keyb, byteCapBody, nil)
		if respBytes.Code != http.StatusBadRequest || !strings.Contains(respBytes.Body.String(), "request size limit") {
			t.Fatalf("shared decoded byte cap status=%d body=%s", respBytes.Code, respBytes.Body.String())
		}
		if byteUpstreamHits != 0 {
			t.Fatalf("byte-cap failure reached upstream %d times", byteUpstreamHits)
		}
		byteSnap := gatewaySettlementSnapshot(t, dbBytes, "acct_anthropic_shared_img_bytes")
		if byteSnap.usageRows != 0 || byteSnap.settledRows != 0 || byteSnap.activeRows != 0 {
			t.Fatalf("byte-cap failure touched settlement state: %+v", byteSnap)
		}
	})
}

func TestAnthropicNativeHintsSyncWithToolResultImages(t *testing.T) {
	var messages []anthropicInputMessage
	rawMsgs := `[
		{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"view","input":{}}]},
		{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"toolu_1","cache_control":{"type":"ephemeral"},"content":[{"type":"image","cache_control":{"type":"ephemeral"},"source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]},
			{"type":"text","text":"describe screenshot","cache_control":{"type":"ephemeral"}}
		]},
		{"role":"assistant","content":[{"type":"thinking","thinking":"hmm","signature":"sig_123"},{"type":"text","text":"next"}]},
		{"role":"user","content":[{"type":"text","text":"ok","cache_control":{"type":"ephemeral"}}]}
	]`
	if err := json.Unmarshal([]byte(rawMsgs), &messages); err != nil {
		t.Fatal(err)
	}
	chatMsgs, err := anthropicMessagesToChatMessages(messages, true)
	if err != nil {
		t.Fatal(err)
	}
	// Expected translated indices: 0=assistant(tool_use), 1=tool(toolu_1), 2=user(image_url + text), 3=assistant(thinking), 4=user("ok")
	if len(chatMsgs) != 5 {
		t.Fatalf("len(chatMsgs)=%d want 5: %#v", len(chatMsgs), chatMsgs)
	}
	hints := extractAnthropicNativeHintsWithOptions(nil, nil, messages, 0, true)
	if hints == nil {
		t.Fatal("expected native hints")
	}
	out := map[string]any{"messages": chatMsgs}
	applyAnthropicNativeHints(out, hints, "salt-secret")
	applied := out["messages"].([]map[string]any)
	// System cache scope was prepended at index 0, shifting all message indices by +1.
	if applied[0]["role"] != "system" {
		t.Fatalf("expected system salt at idx 0: %#v", applied[0])
	}
	if _, ok := applied[2]["content"].([]map[string]any); !ok {
		t.Fatalf("expected cache_control structured content on tool message idx 2: %#v", applied[2])
	}
	// Multimodal user message (now idx 3) MUST retain its image_url part, not be overwritten by text-only hint!
	imgUserParts, ok := applied[3]["content"].([]map[string]any)
	if !ok || len(imgUserParts) != 2 || imgUserParts[0]["type"] != "image_url" {
		t.Fatalf("multimodal user message lost image_url after applyAnthropicNativeHints: %#v", applied[3])
	}
	// Assistant thinking message (now idx 4) must receive thinking_blocks at exact index!
	if _, ok := applied[4]["thinking_blocks"]; !ok {
		t.Fatalf("assistant thinking_blocks landed on wrong index: %#v", applied)
	}
	// Final user message (now idx 5) must retain cache_control text block!
	finalUserBlocks, ok := applied[5]["content"].([]map[string]any)
	if !ok || finalUserBlocks[0]["cache_control"] == nil {
		t.Fatalf("final user message missing cache_control: %#v", applied[5])
	}

	// Empty-only trailing user text alongside tool_result (text-only omitted mode)
	// must NOT advance chatIdx in extractAnthropicNativeHintsWithOptions.
	var emptyTextMsgs []anthropicInputMessage
	rawEmptyTextMsgs := `[
		{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"view","input":{}}]},
		{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]},
			{"type":"text","text":""}
		]},
		{"role":"assistant","content":[{"type":"thinking","thinking":"hmm","signature":"sig_empty"},{"type":"text","text":"next"}]},
		{"role":"user","content":[{"type":"text","text":"after","cache_control":{"type":"ephemeral"}}]}
	]`
	if err := json.Unmarshal([]byte(rawEmptyTextMsgs), &emptyTextMsgs); err != nil {
		t.Fatal(err)
	}
	emptyChatMsgs, err := anthropicMessagesToChatMessages(emptyTextMsgs, false)
	if err != nil {
		t.Fatal(err)
	}
	// Expected: 0=assistant(tool_use), 1=tool(toolu_1 omitted placeholder), 2=assistant(thinking), 3=user("after")
	if len(emptyChatMsgs) != 4 {
		t.Fatalf("len(emptyChatMsgs)=%d want 4: %#v", len(emptyChatMsgs), emptyChatMsgs)
	}
	emptyHints := extractAnthropicNativeHintsWithOptions(nil, nil, emptyTextMsgs, 0, false)
	if emptyHints == nil {
		t.Fatal("expected native hints for empty-text tool_result sequence")
	}
	emptyOut := map[string]any{"messages": emptyChatMsgs}
	applyAnthropicNativeHints(emptyOut, emptyHints, "salt-empty")
	emptyApplied := emptyOut["messages"].([]map[string]any)
	// System salt prepended -> assistant at idx 3 gets thinking_blocks, user at idx 4 gets cache_control.
	if _, ok := emptyApplied[3]["thinking_blocks"]; !ok {
		t.Fatalf("assistant thinking_blocks shifted on empty text block: %#v", emptyApplied)
	}
	afterBlocks, ok := emptyApplied[4]["content"].([]map[string]any)
	if !ok || afterBlocks[0]["cache_control"] == nil {
		t.Fatalf("final user cache_control shifted on empty text block: %#v", emptyApplied)
	}
}

func TestAnthropicMessagesStreamingAllowsTruncatedToolArgsOnLength(t *testing.T) {
	stream := `data: {"id":"chatcmpl_len_tool","model":"claude-stream","choices":[{"delta":{"tool_calls":[{"index":0,"id":"toolu_len","type":"function","function":{"name":"write_file","arguments":"{\"path\":\"a.go\",\"content\":\"half"}}]},"finish_reason":"length"}],"usage":{"prompt_tokens":10,"completion_tokens":4096,"total_tokens":4106}}`
	stream += "\n\ndata: [DONE]\n\n"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_stream_len_tool")

	resp := postAnthropicMessages(t, h, key, `{"model":"claude-stream","max_tokens":4096,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	body := resp.Body.String()
	if strings.Contains(body, "event: error") {
		t.Fatalf("finish_reason=length truncated tool args should not emit event: error:\n%s", body)
	}
	if !strings.Contains(body, `"stop_reason":"max_tokens"`) || !strings.Contains(body, "event: message_stop") {
		t.Fatalf("expected stop_reason max_tokens + message_stop:\n%s", body)
	}
	outcome, source, _, _ := usageEventOutcomeAndTokens(t, dbPath, "acct_anthropic_stream_len_tool")
	if outcome == "invalid_provider_response" || source != "provider_reported" {
		t.Fatalf("usage outcome/source=%s/%s", outcome, source)
	}
}

func TestAnthropicMessagesStreamingLengthStillRejectsInvalidEarlierOrNonObjectToolArgs(t *testing.T) {
	cases := map[string]string{
		"non_object":                 `data: {"id":"c1","model":"m","choices":[{"delta":{"tool_calls":[{"index":0,"id":"toolu_arr","type":"function","function":{"name":"lookup","arguments":"[1,2"}}]},"finish_reason":"length"}]}` + "\n\ndata: [DONE]\n\n",
		"earlier_invalid":            `data: {"id":"c2","model":"m","choices":[{"delta":{"tool_calls":[{"index":0,"id":"toolu_0","type":"function","function":{"name":"lookup","arguments":"{bad"}},{"index":1,"id":"toolu_1","type":"function","function":{"name":"lookup2","arguments":"{\"ok\":1"}}]},"finish_reason":"length"}]}` + "\n\ndata: [DONE]\n\n",
		"truncated_under_tool_calls": `data: {"id":"c3","model":"m","choices":[{"delta":{"tool_calls":[{"index":0,"id":"toolu_tc","type":"function","function":{"name":"lookup","arguments":"{\"ok\":1"}}]},"finish_reason":"tool_calls"}]}` + "\n\ndata: [DONE]\n\n",
	}
	for name, stream := range cases {
		t.Run(name, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
			})}
			h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
				cfg.Coordinator.BuyerURL = "http://coordinator.test"
				cfg.Features.AnthropicMessagesEnabled = true
			}, WithHTTPClient(client))
			key := createAccountAndKey(t, store, cfg, "acct_len_strict_"+name)
			resp := postAnthropicMessages(t, h, key, `{"model":"m","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
			if !strings.Contains(resp.Body.String(), "event: error") || !strings.Contains(resp.Body.String(), `"code":"invalid_provider_response"`) {
				t.Fatalf("expected invalid_provider_response for %s:\n%s", name, resp.Body.String())
			}
		})
	}
}

func TestAnthropicMessagesStreamingIgnoresNoOpTrailingDeltaAfterFinishReason(t *testing.T) {
	cases := map[string]string{
		"empty_content_and_assistant_role": `data: {"id":"c_noop1","model":"m","choices":[{"delta":{"content":"hello"},"finish_reason":"stop"}]}` +
			"\n\n" + `data: {"id":"c_noop1","choices":[{"delta":{"role":"assistant","content":""},"finish_reason":null}],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}` +
			"\n\ndata: [DONE]\n\n",
		"nulls_and_empty_slices": `data: {"id":"c_noop2","model":"m","choices":[{"delta":{"content":"hello"},"finish_reason":"stop"}]}` +
			"\n\n" + `data: {"id":"c_noop2","choices":[{"delta":{"content":null,"reasoning_content":"","tool_calls":[]},"finish_reason":null}],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}` +
			"\n\ndata: [DONE]\n\n",
	}
	for name, stream := range cases {
		t.Run(name, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
			})}
			h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
				cfg.Coordinator.BuyerURL = "http://coordinator.test"
				cfg.Features.AnthropicMessagesEnabled = true
			}, WithHTTPClient(client))
			key := createAccountAndKey(t, store, cfg, "acct_noop_"+name)
			resp := postAnthropicMessages(t, h, key, `{"model":"m","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
			body := resp.Body.String()
			if strings.Contains(body, "event: error") || !strings.Contains(body, `"output_tokens":3`) {
				t.Fatalf("expected clean stream with usage output_tokens=3 for %s:\n%s", name, body)
			}
			outcome, source, comp, prompt := usageEventOutcomeAndTokens(t, dbPath, "acct_noop_"+name)
			if outcome == "invalid_provider_response" || source != "provider_reported" || comp != 3 || prompt != 5 {
				t.Fatalf("unexpected usage=%s/%s/%d/%d", outcome, source, comp, prompt)
			}
		})
	}

	// Non-empty trailing delta or invalid role after finish_reason must still fail closed.
	for name, trailingDelta := range map[string]string{
		"whitespace_content": `{"content":" "}`,
		"late_reasoning":     `{"reasoning_content":"late"}`,
		"non_assistant_role": `{"role":"user"}`,
	} {
		t.Run("rejects_"+name, func(t *testing.T) {
			stream := `data: {"id":"c_bad","model":"m","choices":[{"delta":{"content":"hi"},"finish_reason":"stop"}]}` +
				"\n\n" + `data: {"id":"c_bad","choices":[{"delta":` + trailingDelta + `,"finish_reason":null}]}` +
				"\n\ndata: [DONE]\n\n"
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
			})}
			h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
				cfg.Coordinator.BuyerURL = "http://coordinator.test"
				cfg.Features.AnthropicMessagesEnabled = true
			}, WithHTTPClient(client))
			key := createAccountAndKey(t, store, cfg, "acct_noop_bad_"+name)
			resp := postAnthropicMessages(t, h, key, `{"model":"m","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
			if !strings.Contains(resp.Body.String(), "event: error") || !strings.Contains(resp.Body.String(), `"code":"invalid_provider_response"`) {
				t.Fatalf("expected invalid_provider_response for %s:\n%s", name, resp.Body.String())
			}
		})
	}
}

func TestAnthropicMessagesToolResultImagesMixedFallbackTrustAndCoordinator(t *testing.T) {
	var coordChatHits int
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case "/internal/routing":
			writeJSON(w, http.StatusOK, map[string]any{"sticky": map[string]any{"enabled": false, "ttl_seconds": 1800}})
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case "/v1/chat/completions":
			coordChatHits++
			raw, _ := io.ReadAll(r.Body)
			if strings.Contains(string(raw), `"image_url"`) {
				http.Error(w, "coordinator must not receive image_url", http.StatusBadRequest)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"id": "coord-ok", "object": "chat.completion", "created": 1700000000, "model": "coord/text-model",
				"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "coord ok"}}},
				"usage":   map[string]any{"prompt_tokens": 8, "completion_tokens": 2, "total_tokens": 10},
			})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{HoldID: "hold-" + req.RequestID, BoundCredits: 1000, Funding: "prepaid", Day: req.Day, PromptCacheWritePPM: testCacheWritePPM(req)})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordSrv.Close()

	var seenUpstreams []map[string]any
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		_ = json.Unmarshal(raw, &decoded)
		seenUpstreams = append(seenUpstreams, decoded)
		if decoded["model"] == "anthropic/claude-sonnet-5.5" {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{
				"error": map[string]any{"type": "server_error", "code": "upstream_busy", "message": "busy", "retryable": true},
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id": "up-ok", "object": "chat.completion", "created": 1700000000, "model": decoded["model"],
			"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "ok"}}},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 2, "total_tokens": 12},
		})
	}))
	defer up.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = coordSrv.URL
		cfg.Coordinator.OperatorURL = coordSrv.URL
		cfg.Features.AnthropicMessagesEnabled = true
		cfg.Features.EHBP.Enabled = true
		cfg.RouterBackend.Enabled = true
		cfg.RouterBackend.TimeoutSeconds = 5
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{
			{
				ID: "anthropic/claude-sonnet-5.5", UpstreamID: "anthropic/claude-sonnet-5.5",
				BaseURL: up.URL, MaxOutputTokens: 1024, ContextWindow: 32768, Vision: true,
			},
			{
				ID: "anthropic/claude-sonnet-5.5-tee", UpstreamID: "anthropic/claude-sonnet-5.5-tee",
				BaseURL: up.URL, MaxOutputTokens: 1024, ContextWindow: 32768, Vision: false,
				EHBPEnabled: true, EHBPUpstreamURL: up.URL,
				Upstreams: []config.RouterBackendUpstreamConfig{{BaseURL: up.URL}},
			},
			{
				ID: "deepseek/deepseek-v4.1-flash-1214", UpstreamID: "deepseek/deepseek-v4.1-flash-1214",
				BaseURL: up.URL, MaxOutputTokens: 1024, ContextWindow: 32768, Vision: false,
			},
			{
				ID: "qwen/qwen3-text", UpstreamID: "qwen/qwen3-text",
				BaseURL: up.URL, MaxOutputTokens: 1024, ContextWindow: 32768, Vision: false,
			},
		}
	})
	key := createAccountAndKey(t, store, cfg, "acct_mixed_fallback_trust")

	t.Run("vision_primary_fallback_to_text_only", func(t *testing.T) {
		seenUpstreams = nil
		body := `{
			"model":"anthropic/claude-sonnet-5.5",
			"models":["anthropic/claude-sonnet-5.5","deepseek/deepseek-v4.1-flash-1214"],
			"max_tokens":32,
			"messages":[
				{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"view","input":{}}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}]}
			]
		}`
		resp := postAnthropicMessages(t, h, key, body, nil)
		if resp.Code != http.StatusOK {
			t.Fatalf("fallback status=%d body=%s", resp.Code, resp.Body.String())
		}
		if len(seenUpstreams) != 2 {
			t.Fatalf("expected 2 upstream attempts (vision fail -> text-only ok), got %d", len(seenUpstreams))
		}
		raw1, _ := json.Marshal(seenUpstreams[0])
		raw2, _ := json.Marshal(seenUpstreams[1])
		if !strings.Contains(string(raw1), `"image_url"`) {
			t.Fatalf("attempt 0 (vision) missing image_url: %s", raw1)
		}
		if strings.Contains(string(raw2), `"image_url"`) || !strings.Contains(string(raw2), anthropicOmittedToolResultImagePlaceholder) {
			t.Fatalf("attempt 1 (text-only fallback) did not omit tool image: %s", raw2)
		}
	})

	t.Run("three_candidate_vision_to_two_text_only_keeps_sync", func(t *testing.T) {
		up3Hits := 0
		up3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			up3Hits++
			raw, _ := io.ReadAll(r.Body)
			var decoded map[string]any
			_ = json.Unmarshal(raw, &decoded)
			if decoded["model"] == "anthropic/claude-sonnet-5.5" || decoded["model"] == "deepseek/deepseek-v4.1-flash-1214" {
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{
					"error": map[string]any{"type": "server_error", "code": "upstream_busy", "message": "busy", "retryable": true},
				})
				return
			}
			if strings.Contains(string(raw), `"image_url"`) {
				http.Error(w, "third candidate must not receive stale image_url", http.StatusBadRequest)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"id": "up3-ok", "object": "chat.completion", "created": 1700000000, "model": decoded["model"],
				"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "third ok"}}},
				"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 2, "total_tokens": 12},
			})
		}))
		defer up3.Close()
		h3, store3, _, cfg3 := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
			cfg.Coordinator.BuyerURL = coordSrv.URL
			cfg.Coordinator.OperatorURL = coordSrv.URL
			cfg.Features.AnthropicMessagesEnabled = true
			cfg.RouterBackend.Enabled = true
			cfg.RouterBackend.TimeoutSeconds = 5
			cfg.RouterBackend.Models = []config.RouterBackendModelConfig{
				{ID: "anthropic/claude-sonnet-5.5", UpstreamID: "anthropic/claude-sonnet-5.5", BaseURL: up3.URL, MaxOutputTokens: 1024, ContextWindow: 32768, Vision: true},
				{ID: "deepseek/deepseek-v4.1-flash-1214", UpstreamID: "deepseek/deepseek-v4.1-flash-1214", BaseURL: up3.URL, MaxOutputTokens: 1024, ContextWindow: 32768, Vision: false},
				{ID: "qwen/qwen3-text", UpstreamID: "qwen/qwen3-text", BaseURL: up3.URL, MaxOutputTokens: 1024, ContextWindow: 32768, Vision: false},
			}
		})
		key3 := createAccountAndKey(t, store3, cfg3, "acct_three_cand_fallback")
		body := `{
			"model":"anthropic/claude-sonnet-5.5",
			"models":["anthropic/claude-sonnet-5.5","deepseek/deepseek-v4.1-flash-1214","qwen/qwen3-text"],
			"max_tokens":32,
			"messages":[
				{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"view","input":{}}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}]}
			]
		}`
		resp := postAnthropicMessages(t, h3, key3, body, nil)
		if resp.Code != http.StatusOK || up3Hits != 3 {
			t.Fatalf("3-cand fallback status=%d hits=%d body=%s", resp.Code, up3Hits, resp.Body.String())
		}
	})

	t.Run("three_candidate_vision_text_vision_restores_image_hints_and_stop_sequences", func(t *testing.T) {
		var attempts []map[string]any
		upVTV := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			var decoded map[string]any
			_ = json.Unmarshal(raw, &decoded)
			attempts = append(attempts, decoded)
			if decoded["model"] != "anthropic/claude-sonnet-4.6" {
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{
					"error": map[string]any{"type": "server_error", "code": "upstream_busy", "message": "busy", "retryable": true},
				})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"id": "vtv-ok", "object": "chat.completion", "created": 1700000000, "model": decoded["model"],
				"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "done STOP_SEQ"}}},
				"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 2, "total_tokens": 12},
			})
		}))
		defer upVTV.Close()
		hv, sv, _, cfgv := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
			cfg.Coordinator.BuyerURL = coordSrv.URL
			cfg.Coordinator.OperatorURL = coordSrv.URL
			cfg.Features.AnthropicMessagesEnabled = true
			cfg.RouterBackend.Enabled = true
			cfg.RouterBackend.TimeoutSeconds = 5
			cfg.RouterBackend.Models = []config.RouterBackendModelConfig{
				{ID: "anthropic/claude-sonnet-5.5", UpstreamID: "anthropic/claude-sonnet-5.5", BaseURL: upVTV.URL, APIKey: "k1", MaxOutputTokens: 1024, ContextWindow: 32768, Vision: true},
				{ID: "deepseek/deepseek-v4.1-flash-1214", UpstreamID: "deepseek/deepseek-v4.1-flash-1214", BaseURL: upVTV.URL, APIKey: "k2", MaxOutputTokens: 1024, ContextWindow: 32768, Vision: false},
				{ID: "anthropic/claude-sonnet-4.6", UpstreamID: "anthropic/claude-sonnet-4.6", BaseURL: upVTV.URL, APIKey: "k3", MaxOutputTokens: 1024, ContextWindow: 32768, Vision: true},
			}
		})
		kv := createAccountAndKey(t, sv, cfgv, "acct_vtv_fallback")
		body := `{
			"model":"anthropic/claude-sonnet-5.5",
			"models":["anthropic/claude-sonnet-5.5","deepseek/deepseek-v4.1-flash-1214","anthropic/claude-sonnet-4.6"],
			"max_tokens":32,
			"stop_sequences":["STOP_SEQ"],
			"messages":[
				{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"view","input":{}}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","cache_control":{"type":"ephemeral"},"content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}]}
			]
		}`
		resp := postAnthropicMessages(t, hv, kv, body, nil)
		if resp.Code != http.StatusOK || len(attempts) != 3 {
			t.Fatalf("vtv fallback status=%d attempts=%d body=%s", resp.Code, len(attempts), resp.Body.String())
		}
		raw0, _ := json.Marshal(attempts[0])
		raw1, _ := json.Marshal(attempts[1])
		raw2, _ := json.Marshal(attempts[2])
		if !strings.Contains(string(raw0), `"image_url"`) {
			t.Fatalf("candidate 0 (vision) missing image_url: %s", raw0)
		}
		if strings.Contains(string(raw1), `"image_url"`) || !strings.Contains(string(raw1), anthropicOmittedToolResultImagePlaceholder) {
			t.Fatalf("candidate 1 (text-only) must omit tool image: %s", raw1)
		}
		if !strings.Contains(string(raw2), `"image_url"`) || strings.Contains(string(raw2), anthropicOmittedToolResultImagePlaceholder) {
			t.Fatalf("candidate 2 (vision restore) must restore image_url without omitted placeholder: %s", raw2)
		}
		if !strings.Contains(string(raw2), `"cache_control"`) {
			t.Fatalf("candidate 2 (Claude vision) lost cache_control native hints: %s", raw2)
		}
		if !strings.Contains(resp.Body.String(), `"stop_reason":"stop_sequence"`) || !strings.Contains(resp.Body.String(), `"stop_sequence":"STOP_SEQ"`) {
			t.Fatalf("expected adapter.stopSequences to remain active on winning candidate: %s", resp.Body.String())
		}
	})

	t.Run("trust_tee_rewrite_to_text_only_sibling", func(t *testing.T) {
		seenUpstreams = nil
		body := `{
			"model":"anthropic/claude-sonnet-5.5",
			"max_tokens":32,
			"messages":[
				{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"view","input":{}}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}]}
			]
		}`
		resp := postAnthropicMessages(t, h, key, body, map[string]string{malibuTrustHeader: "tee"})
		if resp.Code != http.StatusOK || len(seenUpstreams) != 1 {
			t.Fatalf("trust tee rewrite status=%d upstreams=%d body=%s", resp.Code, len(seenUpstreams), resp.Body.String())
		}
		if seenUpstreams[0]["model"] != "anthropic/claude-sonnet-5.5-tee" {
			t.Fatalf("expected -tee sibling model, got %v", seenUpstreams[0]["model"])
		}
		rawUp, _ := json.Marshal(seenUpstreams[0])
		if strings.Contains(string(rawUp), `"image_url"`) {
			t.Fatalf("-tee text-only sibling must not receive image_url: %s", rawUp)
		}
	})

	t.Run("coordinator_fleet_omits_tool_result_images", func(t *testing.T) {
		coordChatHits = 0
		body := `{
			"model":"coord/text-model",
			"max_tokens":32,
			"tools":[{"name":"view","input_schema":{"type":"object"}}],
			"messages":[
				{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"view","input":{}}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}]}
			]
		}`
		resp := postAnthropicMessages(t, h, key, body, nil)
		if resp.Code != http.StatusOK || coordChatHits != 1 {
			t.Fatalf("coordinator status=%d hits=%d body=%s", resp.Code, coordChatHits, resp.Body.String())
		}
	})

	t.Run("coordinator_cold_cache_preserves_vision_without_tools_and_matches_count_tokens", func(t *testing.T) {
		var sawCoordImage, sawCoordOmitted bool
		coordVisSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/models":
				writeJSON(w, http.StatusOK, map[string]any{
					"object": "list",
					"data": []any{
						map[string]any{
							"id": "coord/vision-model",
							"capabilities": map[string]any{
								"tools":                       true,
								"reasoning":                   true,
								"response_format":             false,
								"vision":                      true,
								"context_length":              32768,
								"tool_choice":                 []string{"auto", "none"},
								"supported_reasoning_efforts": []string{"high"},
							},
						},
					},
				})
			case "/internal/routing":
				writeJSON(w, http.StatusOK, map[string]any{"sticky": map[string]any{"enabled": false, "ttl_seconds": 1800}})
			case "/poolz":
				writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
			case "/v1/chat/completions":
				raw, _ := io.ReadAll(r.Body)
				if strings.Contains(string(raw), `"image_url"`) {
					sawCoordImage = true
				}
				if strings.Contains(string(raw), anthropicOmittedToolResultImagePlaceholder) {
					sawCoordOmitted = true
				}
				writeJSON(w, http.StatusOK, map[string]any{
					"id": "coord-vis-ok", "object": "chat.completion", "created": 1700000000, "model": "coord/vision-model",
					"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "ok"}}},
					"usage":   map[string]any{"prompt_tokens": 8, "completion_tokens": 2, "total_tokens": 10},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer coordVisSrv.Close()
		hv, sv, _, cfgv := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
			cfg.Coordinator.BuyerURL = coordVisSrv.URL
			cfg.Coordinator.OperatorURL = coordVisSrv.URL
			cfg.Features.AnthropicMessagesEnabled = true
			cfg.RouterBackend.Enabled = true
		})
		kv := createAccountAndKey(t, sv, cfgv, "acct_coord_cold_vision")

		bodyNoTools := `{
			"model":"coord/vision-model",
			"max_tokens":32,
			"messages":[
				{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"view","input":{}}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}]}
			]
		}`
		reqCT := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(bodyNoTools))
		reqCT.Header.Set("Content-Type", "application/json")
		reqCT.Header.Set("X-Api-Key", kv)
		recCT := httptest.NewRecorder()
		hv.ServeHTTP(recCT, reqCT)
		if recCT.Code != http.StatusOK {
			t.Fatalf("cold count_tokens status=%d body=%s", recCT.Code, recCT.Body.String())
		}
		var ctNoTools struct {
			InputTokens int64 `json:"input_tokens"`
		}
		_ = json.Unmarshal(recCT.Body.Bytes(), &ctNoTools)
		if ctNoTools.InputTokens < 900 {
			t.Fatalf("cold count_tokens without tools should include vision allowance: %d", ctNoTools.InputTokens)
		}
		respNoTools := postAnthropicMessages(t, hv, kv, bodyNoTools, nil)
		if respNoTools.Code != http.StatusOK || !sawCoordImage {
			t.Fatalf("no-tools status=%d sawCoordImage=%v body=%s", respNoTools.Code, sawCoordImage, respNoTools.Body.String())
		}

		bodyWithTools := `{
			"model":"coord/vision-model-high",
			"max_tokens":32,
			"tools":[{"name":"view","input_schema":{"type":"object"}}],
			"messages":[
				{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"view","input":{}}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}]}
			]
		}`
		respWithTools := postAnthropicMessages(t, hv, kv, bodyWithTools, nil)
		if respWithTools.Code != http.StatusOK || !sawCoordOmitted {
			t.Fatalf("with-tools status=%d sawCoordOmitted=%v body=%s", respWithTools.Code, sawCoordOmitted, respWithTools.Body.String())
		}
		// count_tokens matches the real with-tools request by excluding image token allowance.
		reqCTWithTools := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(bodyWithTools))
		reqCTWithTools.Header.Set("Content-Type", "application/json")
		reqCTWithTools.Header.Set("X-Api-Key", kv)
		recCTWithTools := httptest.NewRecorder()
		hv.ServeHTTP(recCTWithTools, reqCTWithTools)
		if recCTWithTools.Code != http.StatusOK {
			t.Fatalf("with-tools count_tokens status=%d body=%s", recCTWithTools.Code, recCTWithTools.Body.String())
		}
		var ctWithTools struct {
			InputTokens int64 `json:"input_tokens"`
		}
		_ = json.Unmarshal(recCTWithTools.Body.Bytes(), &ctWithTools)
		if ctWithTools.InputTokens >= 900 {
			t.Fatalf("with-tools count_tokens should omit coordinator image allowance (got %d)", ctWithTools.InputTokens)
		}
	})

	t.Run("unknown_coordinator_model_fails_closed_even_without_router_backend", func(t *testing.T) {
		var sawOmittedWithoutBackend bool
		coordUnknownSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/models":
				writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
			case "/internal/routing":
				writeJSON(w, http.StatusOK, map[string]any{"sticky": map[string]any{"enabled": false, "ttl_seconds": 1800}})
			case "/poolz":
				writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
			case "/v1/chat/completions":
				raw, _ := io.ReadAll(r.Body)
				if strings.Contains(string(raw), `"image_url"`) {
					http.Error(w, "unknown coordinator model must omit image_url", http.StatusBadRequest)
					return
				}
				if strings.Contains(string(raw), anthropicOmittedToolResultImagePlaceholder) {
					sawOmittedWithoutBackend = true
				}
				writeJSON(w, http.StatusOK, map[string]any{
					"id": "coord-unknown-ok", "object": "chat.completion", "created": 1700000000, "model": "coord/unknown",
					"choices": []any{map[string]any{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": "ok"}}},
					"usage":   map[string]any{"prompt_tokens": 8, "completion_tokens": 2, "total_tokens": 10},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer coordUnknownSrv.Close()
		hu, su, _, cfgu := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
			cfg.Coordinator.BuyerURL = coordUnknownSrv.URL
			cfg.Coordinator.OperatorURL = coordUnknownSrv.URL
			cfg.Features.AnthropicMessagesEnabled = true
			cfg.RouterBackend.Enabled = false
		})
		ku := createAccountAndKey(t, su, cfgu, "acct_unknown_no_rb")
		body := `{
			"model":"coord/unknown",
			"max_tokens":32,
			"messages":[
				{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"view","input":{}}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}]}
			]
		}`
		reqCT := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(body))
		reqCT.Header.Set("Content-Type", "application/json")
		reqCT.Header.Set("X-Api-Key", ku)
		recCT := httptest.NewRecorder()
		hu.ServeHTTP(recCT, reqCT)
		if recCT.Code != http.StatusOK {
			t.Fatalf("unknown model count_tokens status=%d body=%s", recCT.Code, recCT.Body.String())
		}
		var ct struct {
			InputTokens int64 `json:"input_tokens"`
		}
		_ = json.Unmarshal(recCT.Body.Bytes(), &ct)
		if ct.InputTokens >= 900 {
			t.Fatalf("unknown coordinator model count_tokens should fail closed without image allowance: %d", ct.InputTokens)
		}
		resp := postAnthropicMessages(t, hu, ku, body, nil)
		if resp.Code != http.StatusOK || !sawOmittedWithoutBackend {
			t.Fatalf("unknown model without routerBackend status=%d sawOmitted=%v body=%s", resp.Code, sawOmittedWithoutBackend, resp.Body.String())
		}
	})
}

func TestAnthropicMessagesInterleavedToolResultAndTextStaysContiguous(t *testing.T) {
	var messages []anthropicInputMessage
	rawMsgs := `[
		{"role":"assistant","content":[
			{"type":"tool_use","id":"toolu_1","name":"view1","input":{}},
			{"type":"tool_use","id":"toolu_2","name":"view2","input":{}}
		]},
		{"role":"user","content":[
			{"type":"text","text":"pre "},
			{"type":"tool_result","tool_use_id":"toolu_1","cache_control":{"type":"ephemeral"},"content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]},
			{"type":"text","text":" "},
			{"type":"tool_result","tool_use_id":"toolu_2","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]},
			{"type":"text","text":"post","cache_control":{"type":"ephemeral"}}
		]},
		{"role":"assistant","content":[{"type":"thinking","thinking":"hmm","signature":"sig_abc"},{"type":"text","text":"done"}]}
	]`
	if err := json.Unmarshal([]byte(rawMsgs), &messages); err != nil {
		t.Fatal(err)
	}
	chatMsgs, err := anthropicMessagesToChatMessages(messages, true)
	if err != nil {
		t.Fatal(err)
	}
	// Expected: 0=assistant, 1=tool(toolu_1), 2=tool(toolu_2), 3=user([img1, img2, "pre ", " ", "post"]), 4=assistant(thinking)
	if len(chatMsgs) != 5 {
		t.Fatalf("len(chatMsgs)=%d want 5: %#v", len(chatMsgs), chatMsgs)
	}
	if chatMsgs[1]["role"] != "tool" || chatMsgs[2]["role"] != "tool" {
		t.Fatalf("tool messages not contiguous: %#v", chatMsgs)
	}
	if chatMsgs[3]["role"] != "user" {
		t.Fatalf("expected trailing user message at idx 3, got %#v", chatMsgs[3])
	}
	parts := chatMsgs[3]["content"].([]map[string]any)
	if len(parts) != 5 || parts[0]["type"] != "image_url" || parts[1]["type"] != "image_url" || parts[2]["text"] != "pre " {
		t.Fatalf("unexpected trailing user parts: %#v", parts)
	}
	hints := extractAnthropicNativeHintsWithOptions(nil, nil, messages, 0, true)
	if hints == nil {
		t.Fatal("expected native hints")
	}
	out := map[string]any{"messages": chatMsgs}
	applyAnthropicNativeHints(out, hints, "salt")
	applied := out["messages"].([]map[string]any)
	// System salt prepended -> assistant at idx 5 must receive thinking_blocks.
	if _, ok := applied[5]["thinking_blocks"]; !ok {
		t.Fatalf("assistant thinking_blocks landed on wrong index: %#v", applied)
	}
}

func TestAnthropicMessagesTruncatedJSONValidationAndNonStreamingLengthParity(t *testing.T) {
	// Strict truncated JSON validator cases.
	for name, tc := range map[string]struct {
		raw  string
		want bool
	}{
		"valid_truncated_string":     {`{"path":"a.go","content":"half`, true},
		"valid_truncated_nested":     {`{"nested":{"k":1,"arr":[true,`, true},
		"valid_truncated_after_key":  {`{"a":1,"b":`, true},
		"valid_truncated_keyword":    {`{"a":tr`, true},
		"invalid_syntax":             {`{bad: json`, false},
		"invalid_value_close":        {`{"a":}`, false},
		"duplicate_key_truncated":    {`{"a":1,"a":2`, false},
		"duplicate_key_complete":     {`{"a":1,"a":2}`, false},
		"nested_duplicate_truncated": {`{"o":{"x":1,"x":2`, false},
		"concatenated_objects":       {`{"a":1}{"b":2}`, false},
		"trailing_garbage":           {`{"a":1} trailing`, false},
	} {
		t.Run("trunc_"+name, func(t *testing.T) {
			if got := anthropicRawIsTruncatedJSONObjectNoDuplicate([]byte(tc.raw)); got != tc.want {
				t.Fatalf("anthropicRawIsTruncatedJSONObjectNoDuplicate(%q)=%v want %v", tc.raw, got, tc.want)
			}
		})
	}

	// Streaming rejects malformed syntax / duplicate keys / concatenated objects even under finish_reason="length",
	// and rejects a closed malformed tool call followed by text + length.
	for name, stream := range map[string]string{
		"bad_prefix": `data: {"id":"c1","model":"m","choices":[{"delta":{"tool_calls":[{"index":0,"id":"toolu_1","type":"function","function":{"name":"f","arguments":"{bad"}}]},"finish_reason":"length"}]}` + "\n\ndata: [DONE]\n\n",
		"dup_keys":   `data: {"id":"c2","model":"m","choices":[{"delta":{"tool_calls":[{"index":0,"id":"toolu_1","type":"function","function":{"name":"f","arguments":"{\"a\":1,\"a\":2"}}]},"finish_reason":"length"}]}` + "\n\ndata: [DONE]\n\n",
		"trailing":   `data: {"id":"c3","model":"m","choices":[{"delta":{"tool_calls":[{"index":0,"id":"toolu_1","type":"function","function":{"name":"f","arguments":"{\"a\":1} junk"}}]},"finish_reason":"length"}]}` + "\n\ndata: [DONE]\n\n",
		"closed_tool_then_text": `data: {"id":"c4","model":"m","choices":[{"delta":{"tool_calls":[{"index":0,"id":"toolu_1","type":"function","function":{"name":"f","arguments":"{\"a\":1"}}]},"finish_reason":null}]}` +
			"\n\n" + `data: {"id":"c4","choices":[{"delta":{"content":"some text"},"finish_reason":"length"}]}` + "\n\ndata: [DONE]\n\n",
	} {
		t.Run("stream_rejects_"+name, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
			})}
			h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
				cfg.Coordinator.BuyerURL = "http://coordinator.test"
				cfg.Features.AnthropicMessagesEnabled = true
			}, WithHTTPClient(client))
			key := createAccountAndKey(t, store, cfg, "acct_trunc_reject_"+name)
			resp := postAnthropicMessages(t, h, key, `{"model":"m","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
			if !strings.Contains(resp.Body.String(), "event: error") || !strings.Contains(resp.Body.String(), `"code":"invalid_provider_response"`) {
				t.Fatalf("expected invalid_provider_response for %s:\n%s", name, resp.Body.String())
			}
		})
	}

	// Non-streaming finish_reason="length" with truncated final tool call drops incomplete trailing tool_use and returns stop_reason=max_tokens.
	t.Run("non_streaming_length_truncated_tool_call", func(t *testing.T) {
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{
				"id":"chatcmpl_ns_len","object":"chat.completion","created":1,"model":"m",
				"usage":{"prompt_tokens":10,"completion_tokens":4096,"total_tokens":4106},
				"choices":[{"index":0,"finish_reason":"length","message":{
					"role":"assistant","content":"working on it",
					"tool_calls":[
						{"id":"toolu_ok","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"main.go\"}"}},
						{"id":"toolu_cut","type":"function","function":{"name":"write_file","arguments":"{\"path\":\"a.go\",\"content\":\"half"}}
					]
				}}]
			}`), nil
		})}
		h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
			cfg.Coordinator.BuyerURL = "http://coordinator.test"
			cfg.Features.AnthropicMessagesEnabled = true
		}, WithHTTPClient(client))
		key := createAccountAndKey(t, store, cfg, "acct_ns_len_trunc")
		resp := postAnthropicMessages(t, h, key, `{"model":"m","max_tokens":4096,"messages":[{"role":"user","content":"hi"}]}`, nil)
		if resp.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
		}
		var out struct {
			StopReason string           `json:"stop_reason"`
			Content    []map[string]any `json:"content"`
		}
		if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if out.StopReason != "max_tokens" {
			t.Fatalf("stop_reason=%q want max_tokens", out.StopReason)
		}
		if len(out.Content) != 2 || out.Content[0]["text"] != "working on it" || out.Content[1]["id"] != "toolu_ok" {
			t.Fatalf("expected text + complete tool_use only (incomplete trailing dropped): %#v", out.Content)
		}
		outcome, _, comp, _ := usageEventOutcomeAndTokens(t, dbPath, "acct_ns_len_trunc")
		if outcome == "invalid_provider_response" || comp != 4096 {
			t.Fatalf("unexpected usage outcome=%s comp=%d", outcome, comp)
		}
	})

	// Non-streaming finish_reason="length" when the ONLY tool call is truncated and no text exists returns stop_reason=max_tokens and empty content array.
	t.Run("non_streaming_length_single_truncated_tool_call_only", func(t *testing.T) {
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{
				"id":"chatcmpl_ns_len_only","object":"chat.completion","created":1,"model":"m",
				"usage":{"prompt_tokens":10,"completion_tokens":4096,"total_tokens":4106},
				"choices":[{"index":0,"finish_reason":"length","message":{
					"role":"assistant","content":"",
					"tool_calls":[
						{"id":"toolu_cut_only","type":"function","function":{"name":"write_file","arguments":"{\"path\":\"a.go\",\"content\":\"half"}}
					]
				}}]
			}`), nil
		})}
		h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
			cfg.Coordinator.BuyerURL = "http://coordinator.test"
			cfg.Features.AnthropicMessagesEnabled = true
		}, WithHTTPClient(client))
		key := createAccountAndKey(t, store, cfg, "acct_ns_len_only_trunc")
		resp := postAnthropicMessages(t, h, key, `{"model":"m","max_tokens":4096,"messages":[{"role":"user","content":"hi"}]}`, nil)
		if resp.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
		}
		var out struct {
			StopReason string           `json:"stop_reason"`
			Content    []map[string]any `json:"content"`
		}
		if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if out.StopReason != "max_tokens" {
			t.Fatalf("stop_reason=%q want max_tokens", out.StopReason)
		}
		if out.Content == nil || len(out.Content) != 0 {
			t.Fatalf("expected empty content slice [] when sole tool call truncated, got %#v", out.Content)
		}
		outcome, _, comp, _ := usageEventOutcomeAndTokens(t, dbPath, "acct_ns_len_only_trunc")
		if outcome == "invalid_provider_response" || comp != 4096 {
			t.Fatalf("unexpected usage outcome=%s comp=%d", outcome, comp)
		}
	})

	// Trailing no-op chunk after finish_reason="stop_sequence" cannot overwrite stop_sequence.
	t.Run("trailing_noop_cannot_overwrite_stop_sequence", func(t *testing.T) {
		stream := `data: {"id":"c_seq","model":"m","choices":[{"delta":{"content":"hi"},"finish_reason":"stop_sequence","stop_sequence":"END"}]}` +
			"\n\n" + `data: {"id":"c_seq","choices":[{"delta":{"role":"assistant","content":""},"finish_reason":null,"stop_sequence":"HIJACK"}],"usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6}}` +
			"\n\ndata: [DONE]\n\n"
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream; charset=utf-8"}}, stream), nil
		})}
		h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
			cfg.Coordinator.BuyerURL = "http://coordinator.test"
			cfg.Features.AnthropicMessagesEnabled = true
		}, WithHTTPClient(client))
		key := createAccountAndKey(t, store, cfg, "acct_stop_seq_guard")
		resp := postAnthropicMessages(t, h, key, `{"model":"m","max_tokens":32,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
		body := resp.Body.String()
		if strings.Contains(body, "HIJACK") || !strings.Contains(body, `"stop_sequence":"END"`) {
			t.Fatalf("stop_sequence overwritten or missing END:\n%s", body)
		}
	})
}

func TestAnthropicMessagesTextBlockCitations(t *testing.T) {
	var upstreamBody string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v1/chat/completions" {
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"object":"list","data":[]}`), nil
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read upstream body: %v", err)
		}
		upstreamBody = string(raw)
		body := `{"id":"chatcmpl_cite","object":"chat.completion","created":1,"model":"claude-3-5-sonnet-latest",` +
			`"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8},` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, body), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_citations")

	postCountTokens := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/messages/count_tokens", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Api-Key", key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	assertAccepted := func(t *testing.T, body string) {
		t.Helper()
		upstreamBody = ""
		resp := postAnthropicMessages(t, h, key, body, nil)
		if resp.Code != http.StatusOK {
			t.Fatalf("/v1/messages status=%d want 200 body=%s", resp.Code, resp.Body.String())
		}
		if upstreamBody == "" {
			t.Fatal("expected upstream request body to be captured")
		}
		if strings.Contains(upstreamBody, "citations") {
			t.Fatalf("forwarded OpenAI payload must omit citations, got: %s", upstreamBody)
		}
		ct := postCountTokens(body)
		if ct.Code != http.StatusOK {
			t.Fatalf("/v1/messages/count_tokens status=%d want 200 body=%s", ct.Code, ct.Body.String())
		}
	}

	assertRejected := func(t *testing.T, body, wantSubstr string) {
		t.Helper()
		for _, tc := range []struct {
			name string
			rec  *httptest.ResponseRecorder
		}{
			{"messages", postAnthropicMessages(t, h, key, body, nil)},
			{"count_tokens", postCountTokens(body)},
		} {
			if tc.rec.Code != http.StatusBadRequest {
				t.Fatalf("%s status=%d want 400 body=%s", tc.name, tc.rec.Code, tc.rec.Body.String())
			}
			var errEnv struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(tc.rec.Body.Bytes(), &errEnv); err != nil {
				t.Fatalf("%s decode error body=%s err=%v", tc.name, tc.rec.Body.String(), err)
			}
			if errEnv.Error.Code != "unsupported_content_shape" {
				t.Fatalf("%s code=%q want unsupported_content_shape body=%s", tc.name, errEnv.Error.Code, tc.rec.Body.String())
			}
			if wantSubstr != "" && !strings.Contains(errEnv.Error.Message, wantSubstr) {
				t.Fatalf("%s message=%q want substring %q", tc.name, errEnv.Error.Message, wantSubstr)
			}
		}
	}

	t.Run("assistant_replayed_citations_accepted_and_stripped", func(t *testing.T) {
		body := `{
			"model":"claude-3-5-sonnet-latest",
			"max_tokens":16,
			"system":[{"type":"text","text":"sys","cache_control":{"type":"ephemeral"},"citations":null}],
			"messages":[
				{"role":"user","content":[{"type":"text","text":"ask","citations":null}]},
				{"role":"assistant","content":[{"type":"text","text":"cited reply","cache_control":{"type":"ephemeral"},"citations":[{"type":"char_location","cited_text":"foo","document_index":0,"start_char_index":0,"end_char_index":3}]}]},
				{"role":"user","content":[{"type":"text","text":"follow up","cache_control":{"type":"ephemeral"}}]}
			]
		}`
		assertAccepted(t, body)

		// Verify native Claude hints also omit citations while preserving text and cache_control.
		var parsed struct {
			System   json.RawMessage         `json:"system"`
			Messages []anthropicInputMessage `json:"messages"`
		}
		if err := json.Unmarshal([]byte(body), &parsed); err != nil {
			t.Fatal(err)
		}
		hints := extractAnthropicNativeHintsWithOptions(parsed.System, nil, parsed.Messages, 1, false)
		if hints == nil {
			t.Fatal("expected native hints to be extracted")
		}
		if len(hints.systemBlocks) != 1 {
			t.Fatalf("len(systemBlocks)=%d want 1", len(hints.systemBlocks))
		}
		if len(hints.msgCacheControls) != 2 {
			t.Fatalf("len(msgCacheControls)=%d want 2", len(hints.msgCacheControls))
		}
		out := map[string]any{
			"messages": []map[string]any{
				{"role": "system", "content": "sys"},
				{"role": "user", "content": "ask"},
				{"role": "assistant", "content": "cited reply"},
				{"role": "user", "content": "follow up"},
			},
		}
		applyAnthropicNativeHints(out, hints, "salt-test")
		encodedOut, err := json.Marshal(out)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(encodedOut), "citations") {
			t.Fatalf("native Claude payload must omit citations, got: %s", string(encodedOut))
		}
		if !strings.Contains(string(encodedOut), "cited reply") || !strings.Contains(string(encodedOut), "cache_control") {
			t.Fatalf("native Claude payload must preserve text and cache_control, got: %s", string(encodedOut))
		}
		for _, b := range hints.systemBlocks {
			if _, has := b["citations"]; has {
				t.Fatalf("system native hint retained citations: %v", b)
			}
		}
		for idx, h := range hints.msgCacheControls {
			for _, b := range h.blocks {
				if _, has := b["citations"]; has {
					t.Fatalf("msg[%d] native hint retained citations: %v", idx, b)
				}
			}
		}
	})

	t.Run("assistant_empty_and_null_citations_accepted", func(t *testing.T) {
		for _, citeVal := range []string{`[]`, `null`, `  null `} {
			body := `{"model":"claude-3-5-sonnet-latest","max_tokens":16,"messages":[` +
				`{"role":"user","content":"hi"},` +
				`{"role":" assistant ","content":[{"type":"text","text":"prev","citations":` + citeVal + `}]},` +
				`{"role":"user","content":"next"}]}`
			assertAccepted(t, body)
		}
	})

	t.Run("assistant_malformed_citations_rejected", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			val  string
			want string
		}{
			{"string", `"bad"`, "messages[1].content[0].citations must be an array of objects"},
			{"object", `{"enabled":true}`, "messages[1].content[0].citations must be an array of objects"},
			{"array_string", `["not-an-object"]`, "messages[1].content[0].citations[0] must be an object"},
			{"array_null", `[null]`, "messages[1].content[0].citations[0] must be an object"},
			{"array_nested", `[[]]`, "messages[1].content[0].citations[0] must be an object"},
			{"array_number", `[1]`, "messages[1].content[0].citations[0] must be an object"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				body := `{"model":"claude-3-5-sonnet-latest","max_tokens":16,"messages":[` +
					`{"role":"user","content":"hi"},` +
					`{"role":"assistant","content":[{"type":"text","text":"prev","citations":` + tc.val + `}]},` +
					`{"role":"user","content":"next"}]}`
				assertRejected(t, body, tc.want)
			})
		}
	})

	t.Run("non_assistant_citations_null_accepted", func(t *testing.T) {
		body := `{
			"model":"claude-3-5-sonnet-latest",
			"max_tokens":16,
			"system":[{"type":"text","text":"top sys","citations":null}],
			"messages":[
				{"role":"system","content":[{"type":"text","text":"mid sys","citations":null}]},
				{"role":"user","content":[{"type":"text","text":"hi","citations":null}]},
				{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[
					{"type":"text","text":"ok","citations":null},
					{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}
				]}]}
			]
		}`
		assertAccepted(t, body)
	})

	t.Run("non_assistant_non_null_citations_rejected", func(t *testing.T) {
		for _, tcVal := range []struct {
			label string
			val   string
		}{
			{"object", `{"enabled":true}`},
			{"array_obj", `[{"type":"char_location"}]`},
			{"empty_array", `[]`},
		} {
			cases := []struct {
				name string
				body string
				want string
			}{
				{
					name: "user",
					body: `{"model":"claude-3-5-sonnet-latest","max_tokens":16,"messages":[{"role":"user","content":[{"type":"text","text":"hi","citations":` + tcVal.val + `}]}]}`,
					want: "messages[0].content[0].citations is not supported",
				},
				{
					name: "top_system",
					body: `{"model":"claude-3-5-sonnet-latest","max_tokens":16,"system":[{"type":"text","text":"sys","citations":` + tcVal.val + `}],"messages":[{"role":"user","content":"hi"}]}`,
					want: "system[0].citations is not supported",
				},
				{
					name: "role_system",
					body: `{"model":"claude-3-5-sonnet-latest","max_tokens":16,"messages":[{"role":"system","content":[{"type":"text","text":"sys","citations":` + tcVal.val + `}]},{"role":"user","content":"hi"}]}`,
					want: "messages[0].content[0].citations is not supported",
				},
				{
					name: "tool_result",
					body: `{"model":"claude-3-5-sonnet-latest","max_tokens":16,"messages":[` +
						`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{}}]},` +
						`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"ok","citations":` + tcVal.val + `}]}]}]}`,
					want: "messages[1].content[0].content[0].citations is not supported",
				},
			}
			for _, tc := range cases {
				t.Run(tc.name+"_"+tcVal.label, func(t *testing.T) {
					assertRejected(t, tc.body, tc.want)
				})
			}
		}
	})
}
