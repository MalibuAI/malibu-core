package router

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func TestRoutedOpenAIPolish_LogprobsValidation(t *testing.T) {
	modelCfg := config.RouterBackendModelConfig{
		ID:         "deepseek/deepseek-v4.1-flash-1214-uncensored",
		UpstreamID: "deepseek-v4.1-flash-1214-uncensored",
		Tools:      true,
		Reasoning:  true,
	}

	rejectCases := []struct {
		name     string
		body     string
		wantCode string
	}{
		{
			name:     "non-stream logprobs true",
			body:     `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"stream":false,"logprobs":true}`,
			wantCode: "unsupported_parameter",
		},
		{
			name:     "stream logprobs true",
			body:     `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"stream":true,"logprobs":true}`,
			wantCode: "unsupported_parameter",
		},
		{
			name:     "logprobs non-boolean",
			body:     `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"logprobs":"yes"}`,
			wantCode: "invalid_request",
		},
		{
			name:     "top_logprobs without logprobs true",
			body:     `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"top_logprobs":5}`,
			wantCode: "invalid_request",
		},
		{
			name:     "top_logprobs with logprobs false",
			body:     `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"logprobs":false,"top_logprobs":1}`,
			wantCode: "invalid_request",
		},
		{
			name:     "top_logprobs out of range",
			body:     `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"logprobs":true,"top_logprobs":21}`,
			wantCode: "invalid_request",
		},
		{
			name:     "top_logprobs negative",
			body:     `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"logprobs":true,"top_logprobs":-1}`,
			wantCode: "invalid_request",
		},
		{
			name:     "top_logprobs float",
			body:     `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"logprobs":true,"top_logprobs":1.5}`,
			wantCode: "invalid_request",
		},
		{
			name:     "top_logprobs string",
			body:     `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"logprobs":true,"top_logprobs":"3"}`,
			wantCode: "invalid_request",
		},
		{
			name:     "top_logprobs boolean",
			body:     `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"logprobs":true,"top_logprobs":true}`,
			wantCode: "invalid_request",
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			var chat chatRequest
			if err := json.Unmarshal([]byte(tc.body), &chat); err != nil {
				t.Fatalf("unmarshal chat: %v", err)
			}
			_, _, err := buildRoutedRequestPayloadDetailed([]byte(tc.body), chat, modelCfg, modelCfg.UpstreamID, 128, "", nil, "")
			if err == nil {
				t.Fatalf("expected error code %q, got nil", tc.wantCode)
			}
			var clientErr *routedClientRequestError
			if !errors.As(err, &clientErr) {
				t.Fatalf("expected *routedClientRequestError, got %T: %v", err, err)
			}
			if clientErr.code != tc.wantCode {
				t.Fatalf("error code = %q, want %q (msg=%q)", clientErr.code, tc.wantCode, clientErr.message)
			}
		})
	}

	// logprobs: false with absent or null top_logprobs is accepted and not forwarded.
	for _, body := range []string{
		`{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"logprobs":false}`,
		`{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"logprobs":false,"top_logprobs":null}`,
		`{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"logprobs":null,"top_logprobs":null}`,
	} {
		var chat chatRequest
		if err := json.Unmarshal([]byte(body), &chat); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		out, _, err := buildRoutedRequestPayloadDetailed([]byte(body), chat, modelCfg, modelCfg.UpstreamID, 128, "", nil, "")
		if err != nil {
			t.Fatalf("unexpected error for %s: %v", body, err)
		}
		if bytes.Contains(out, []byte("logprobs")) {
			t.Fatalf("expected logprobs omitted from upstream payload, got %s", out)
		}
	}

	// Duplicate / case-folded field names are rejected by validateChatRequestFieldNames.
	for _, body := range []string{
		`{"model":"m","messages":[{"role":"user","content":"hi"}],"Logprobs":true}`,
		`{"model":"m","messages":[{"role":"user","content":"hi"}],"logprobs":false,"logprobs":true}`,
		`{"model":"m","messages":[{"role":"user","content":"hi"}],"top_Logprobs":2}`,
	} {
		if err := validateChatRequestFieldNames([]byte(body)); err == nil {
			t.Fatalf("expected validateChatRequestFieldNames error for %s", body)
		}
	}
}

func TestRoutedOpenAIPolish_ReasoningTokensPassthroughAndFallback(t *testing.T) {
	// 1. output_tokens_details.reasoning_tokens is passed through as completion_tokens_details.reasoning_tokens.
	clean, _, _, _, c, ok := scrubRoutedUsageDetailed(json.RawMessage(`{"prompt_tokens":10,"completion_tokens":20,"output_tokens_details":{"reasoning_tokens":15}}`))
	if !ok || c != 20 {
		t.Fatalf("scrub failed: ok=%v c=%d", ok, c)
	}
	details, _ := clean["completion_tokens_details"].(map[string]any)
	if details["reasoning_tokens"] != int64(15) {
		t.Fatalf("want reasoning_tokens=15, got %#v", clean["completion_tokens_details"])
	}

	// 2. Non-stream: 100% reasoning (empty content, omitted reasoning_tokens) sets reasoning_tokens = completion_tokens.
	rawAllReasoning := `{"id":"u1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"","reasoning_content":"deep thought"},"finish_reason":"length"}],"usage":{"prompt_tokens":12,"completion_tokens":350,"total_tokens":362}}`
	outBytes, _, _, _, cTok, hasUsage, _, err := normalizeRoutedCompletionJSONWithCustomTools([]byte(rawAllReasoning), "deepseek-v4.1-flash-1214-uncensored", "gw1", false, nil)
	if err != nil || !hasUsage || cTok != 350 {
		t.Fatalf("normalize failed: err=%v hasUsage=%v cTok=%d", err, hasUsage, cTok)
	}
	var outDoc map[string]any
	if err := json.Unmarshal(outBytes, &outDoc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	outUsage := outDoc["usage"].(map[string]any)
	outDetails, _ := outUsage["completion_tokens_details"].(map[string]any)
	if outDetails["reasoning_tokens"] != float64(350) {
		t.Fatalf("want fallback reasoning_tokens=350, got %#v", outUsage)
	}

	// 3. Non-stream: mixed reasoning + visible content MUST NOT fabricate partial reasoning_tokens.
	rawMixed := `{"id":"u2","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"answer","reasoning_content":"thought"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":50,"total_tokens":62}}`
	mixedBytes, _, _, _, _, _, _, err := normalizeRoutedCompletionJSONWithCustomTools([]byte(rawMixed), "deepseek-v4.1-flash-1214-uncensored", "gw2", false, nil)
	if err != nil {
		t.Fatalf("normalize mixed: %v", err)
	}
	var mixedDoc map[string]any
	if err := json.Unmarshal(mixedBytes, &mixedDoc); err != nil {
		t.Fatalf("unmarshal mixed: %v", err)
	}
	if _, fabricated := mixedDoc["usage"].(map[string]any)["completion_tokens_details"]; fabricated {
		t.Fatalf("must not fabricate reasoning_tokens when visible content exists: %#v", mixedDoc["usage"])
	}

	// 4. Streaming: all-reasoning stream gets completion_tokens_details.reasoning_tokens = completion_tokens on usage chunk.
	sseAllReasoning := strings.Join([]string{
		`data: {"id":"s1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"thinking..."}}]}`,
		``,
		`data: {"id":"s1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"length"}],"usage":{"prompt_tokens":10,"completion_tokens":400,"total_tokens":410}}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")
	rec := httptest.NewRecorder()
	lr := &io.LimitedReader{R: strings.NewReader(sseAllReasoning), N: 1 << 20}
	_, _, _, gotComp, sawUsage, _, cleanEOF, err := relayRoutedSSEScannerWithFilter(
		context.Background(), rec, rec, bufio.NewScanner(lr), lr,
		"deepseek-v4.1-flash-1214-uncensored", "gw3", 1024,
		0, 0, 0, 0, false, false, false, nil,
	)
	if err != nil || !sawUsage || !cleanEOF || gotComp != 400 {
		t.Fatalf("sse failed: err=%v sawUsage=%v cleanEOF=%v comp=%d", err, sawUsage, cleanEOF, gotComp)
	}
	if !strings.Contains(rec.Body.String(), `"completion_tokens_details":{"reasoning_tokens":400}`) {
		t.Fatalf("expected fallback reasoning_tokens=400 in SSE body, got %s", rec.Body.String())
	}

	// 5. Streaming: mixed reasoning + visible content MUST NOT fabricate reasoning_tokens.
	sseMixed := strings.Join([]string{
		`data: {"id":"s2","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"thinking"}}]}`,
		``,
		`data: {"id":"s2","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"OK"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":20,"total_tokens":30}}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")
	rec2 := httptest.NewRecorder()
	lr2 := &io.LimitedReader{R: strings.NewReader(sseMixed), N: 1 << 20}
	if _, _, _, _, _, _, _, err := relayRoutedSSEScannerWithFilter(
		context.Background(), rec2, rec2, bufio.NewScanner(lr2), lr2,
		"deepseek-v4.1-flash-1214-uncensored", "gw4", 1024,
		0, 0, 0, 0, false, false, false, nil,
	); err != nil {
		t.Fatalf("sse mixed failed: %v", err)
	}
	if strings.Contains(rec2.Body.String(), "completion_tokens_details") {
		t.Fatalf("must not fabricate reasoning_tokens on mixed SSE stream: %s", rec2.Body.String())
	}
}

func TestRoutedOpenAIPolish_DeepSeekReasoningEffortNone(t *testing.T) {
	modelCfg := config.RouterBackendModelConfig{
		ID:                        "deepseek/deepseek-v4.1-flash-1214-uncensored",
		UpstreamID:                "deepseek-v4.1-flash-1214-uncensored",
		Reasoning:                 true,
		SupportedReasoningEfforts: []string{"none", "low", "medium", "high"},
	}
	body := `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"Reply OK"}],"reasoning_effort":"none","max_tokens":64}`
	var chat chatRequest
	if err := json.Unmarshal([]byte(body), &chat); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	out, _, err := buildRoutedRequestPayloadDetailed([]byte(body), chat, modelCfg, modelCfg.UpstreamID, 64, "", nil, "")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("unmarshal out: %v", err)
	}
	if parsed["reasoning_effort"] != "none" {
		t.Fatalf("reasoning_effort = %v, want none", parsed["reasoning_effort"])
	}
}
