package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func TestRoutedOpenAIPolish_LogprobsValidation(t *testing.T) {
	modelCfg := config.RouterBackendModelConfig{
		ID:         "deepseek/deepseek-v4.1-flash-1214-uncensored",
		UpstreamID: "deepseek-v4.1-flash-1214-uncensored",
		Tools:      true,
		Reasoning:  true,
	}
	otherModelCfg := config.RouterBackendModelConfig{
		ID:         "openai/gpt-5",
		UpstreamID: "gpt-5",
		Tools:      true,
		Reasoning:  true,
	}
	boolTrue := true
	boolFalse := false
	optedInOtherCfg := otherModelCfg
	optedInOtherCfg.Logprobs = &boolTrue
	optedOut1214Cfg := modelCfg
	optedOut1214Cfg.Logprobs = &boolFalse

	rejectCases := []struct {
		name     string
		cfg      config.RouterBackendModelConfig
		body     string
		wantCode string
	}{
		{
			name:     "non-stream logprobs true without cap",
			cfg:      modelCfg,
			body:     `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"stream":false,"logprobs":true}`,
			wantCode: "invalid_request",
		},
		{
			name:     "non-stream logprobs true with cap above 512",
			cfg:      modelCfg,
			body:     `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"stream":false,"logprobs":true,"max_tokens":1024}`,
			wantCode: "invalid_request",
		},
		{
			name:     "other model stream logprobs true rejected",
			cfg:      otherModelCfg,
			body:     `{"model":"gpt-5","messages":[{"role":"user","content":"hi"}],"stream":true,"logprobs":true}`,
			wantCode: "unsupported_parameter",
		},
		{
			name:     "other model bounded non-stream logprobs true rejected",
			cfg:      otherModelCfg,
			body:     `{"model":"gpt-5","messages":[{"role":"user","content":"hi"}],"stream":false,"logprobs":true,"max_tokens":64}`,
			wantCode: "unsupported_parameter",
		},
		{
			name:     "opted-out 1214 model rejects logprobs true",
			cfg:      optedOut1214Cfg,
			body:     `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"stream":true,"logprobs":true}`,
			wantCode: "unsupported_parameter",
		},
		{
			name:     "logprobs non-boolean",
			cfg:      modelCfg,
			body:     `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"logprobs":"yes"}`,
			wantCode: "invalid_request",
		},
		{
			name:     "top_logprobs without logprobs true",
			cfg:      modelCfg,
			body:     `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"top_logprobs":5}`,
			wantCode: "invalid_request",
		},
		{
			name:     "top_logprobs with logprobs false",
			cfg:      modelCfg,
			body:     `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"logprobs":false,"top_logprobs":1}`,
			wantCode: "invalid_request",
		},
		{
			name:     "top_logprobs out of range",
			cfg:      modelCfg,
			body:     `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"logprobs":true,"top_logprobs":21}`,
			wantCode: "invalid_request",
		},
		{
			name:     "top_logprobs negative",
			cfg:      modelCfg,
			body:     `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"logprobs":true,"top_logprobs":-1}`,
			wantCode: "invalid_request",
		},
		{
			name:     "top_logprobs float",
			cfg:      modelCfg,
			body:     `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"logprobs":true,"top_logprobs":1.5}`,
			wantCode: "invalid_request",
		},
		{
			name:     "top_logprobs string",
			cfg:      modelCfg,
			body:     `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"logprobs":true,"top_logprobs":"3"}`,
			wantCode: "invalid_request",
		},
		{
			name:     "top_logprobs boolean",
			cfg:      modelCfg,
			body:     `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"logprobs":true,"top_logprobs":true}`,
			wantCode: "invalid_request",
		},
		{
			name:     "top_logprobs scientific notation",
			cfg:      modelCfg,
			body:     `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"logprobs":true,"top_logprobs":1e1}`,
			wantCode: "invalid_request",
		},
		{
			name:     "top_logprobs negative zero",
			cfg:      modelCfg,
			body:     `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"logprobs":true,"top_logprobs":-0}`,
			wantCode: "invalid_request",
		},
		{
			name:     "top_logprobs overflow",
			cfg:      modelCfg,
			body:     `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"logprobs":true,"top_logprobs":18446744073709551616}`,
			wantCode: "invalid_request",
		},
		{
			name:     "non-stream logprobs true with null max_tokens",
			cfg:      modelCfg,
			body:     `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"stream":false,"logprobs":true,"max_tokens":null}`,
			wantCode: "invalid_request",
		},
		{
			name:     "non-stream logprobs true with invalid max_tokens",
			cfg:      modelCfg,
			body:     `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"stream":false,"logprobs":true,"max_tokens":128,"max_completion_tokens":0}`,
			wantCode: "invalid_request",
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			var chat chatRequest
			if err := json.Unmarshal([]byte(tc.body), &chat); err != nil {
				t.Fatalf("unmarshal chat: %v", err)
			}
			_, _, err := buildRoutedRequestPayloadDetailed([]byte(tc.body), chat, tc.cfg, tc.cfg.UpstreamID, 128, "", nil, "")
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

	allowCases := []struct {
		name       string
		cfg        config.RouterBackendModelConfig
		body       string
		wantTopSet bool
		wantTopVal float64
	}{
		{
			name: "1214 stream logprobs true with null top_logprobs",
			cfg:  modelCfg,
			body: `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"stream":true,"logprobs":true,"top_logprobs":null}`,
		},
		{
			name:       "1214 stream logprobs true with top_logprobs 0",
			cfg:        modelCfg,
			body:       `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"stream":true,"logprobs":true,"top_logprobs":0}`,
			wantTopSet: true,
			wantTopVal: 0,
		},
		{
			name:       "1214 stream logprobs true with top_logprobs 20",
			cfg:        modelCfg,
			body:       `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"stream":true,"logprobs":true,"top_logprobs":20}`,
			wantTopSet: true,
			wantTopVal: 20,
		},
		{
			name:       "1214 bounded non-stream max_tokens 256",
			cfg:        modelCfg,
			body:       `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"stream":false,"logprobs":true,"top_logprobs":5,"max_tokens":256}`,
			wantTopSet: true,
			wantTopVal: 5,
		},
		{
			name: "1214 bounded non-stream max_tokens 512",
			cfg:  modelCfg,
			body: `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"stream":false,"logprobs":true,"max_tokens":512}`,
		},
		{
			name: "1214 bounded non-stream uses min of max_tokens and max_completion_tokens",
			cfg:  modelCfg,
			body: `{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"stream":false,"logprobs":true,"max_tokens":1024,"max_completion_tokens":256}`,
		},
		{
			name: "explicit opt-in model allows stream logprobs",
			cfg:  optedInOtherCfg,
			body: `{"model":"gpt-5","messages":[{"role":"user","content":"hi"}],"stream":true,"logprobs":true}`,
		},
	}

	for _, tc := range allowCases {
		t.Run(tc.name, func(t *testing.T) {
			var chat chatRequest
			if err := json.Unmarshal([]byte(tc.body), &chat); err != nil {
				t.Fatalf("unmarshal chat: %v", err)
			}
			out, _, err := buildRoutedRequestPayloadDetailed([]byte(tc.body), chat, tc.cfg, tc.cfg.UpstreamID, 128, "", nil, "")
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			var decoded map[string]any
			if err := json.Unmarshal(out, &decoded); err != nil {
				t.Fatalf("unmarshal out: %v", err)
			}
			if decoded["logprobs"] != true {
				t.Fatalf("expected outbound logprobs=true, got %v", decoded["logprobs"])
			}
			gotTop, hasTop := decoded["top_logprobs"]
			if hasTop != tc.wantTopSet {
				t.Fatalf("outbound top_logprobs present=%v, want %v (%s)", hasTop, tc.wantTopSet, out)
			}
			if tc.wantTopSet && gotTop != tc.wantTopVal {
				t.Fatalf("outbound top_logprobs=%v, want %v", gotTop, tc.wantTopVal)
			}
			if strings.Contains(tc.body, `"stream":false`) {
				mct, _ := decoded["max_completion_tokens"].(float64)
				if mct <= 0 || mct > routedMaxNonStreamLogprobsTokens {
					t.Fatalf("expected outbound max_completion_tokens in 1..%d for non-stream logprobs, got %v", routedMaxNonStreamLogprobsTokens, decoded["max_completion_tokens"])
				}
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

func TestRoutedOpenAIPolish_LogprobsChoiceSanitization(t *testing.T) {
	// Build 25 top_logprobs entries to confirm the sanitizer caps at 20.
	tops := make([]string, 0, 25)
	for i := 0; i < 25; i++ {
		tops = append(tops, `{"token":"t","logprob":-0.5,"bytes":[116],"extra":"drop"}`)
	}
	rawChoices := json.RawMessage(`[{
		"index": 0,
		"finish_reason": "stop",
		"message": {"role": "assistant", "content": "hi"},
		"logprobs": {
			"forged_provider": "upstream-secret",
			"refusal": [{"token":"no","logprob":-1.0}],
			"content": [
				{
					"token": "hi",
					"logprob": -0.1,
					"bytes": [104, 105],
					"metadata": {"leak": true},
					"top_logprobs": [` + strings.Join(tops, ",") + `]
				},
				{
					"token": "ok",
					"logprob": -0.2,
					"bytes": null
				},
				{
					"token": "bad_bytes",
					"logprob": -0.3,
					"bytes": [256]
				},
				{
					"token": "bad_lp",
					"logprob": 1e309
				}
			]
		}
	}]`)

	// When allowLogprobs=false, logprobs is completely omitted.
	omitted, _, _, _, err := rebuildAllowlistedChoicesWithMeta(rawChoices, false, false, false)
	if err != nil {
		t.Fatalf("rebuild allowLogprobs=false: %v", err)
	}
	if _, exists := omitted[0]["logprobs"]; exists {
		t.Fatalf("expected logprobs omitted when allowLogprobs=false, got %#v", omitted[0]["logprobs"])
	}

	// When allowLogprobs=true, valid fields are kept and forged/extra/invalid entries are stripped.
	sanitized, _, _, _, err := rebuildAllowlistedChoicesWithMeta(rawChoices, false, false, true)
	if err != nil {
		t.Fatalf("rebuild allowLogprobs=true: %v", err)
	}
	lp, ok := sanitized[0]["logprobs"].(map[string]any)
	if !ok {
		t.Fatalf("expected sanitized logprobs map, got %#v", sanitized[0]["logprobs"])
	}
	if len(lp) != 1 {
		t.Fatalf("expected only content key in logprobs, got %#v", lp)
	}
	content, ok := lp["content"].([]map[string]any)
	if !ok || len(content) != 3 {
		t.Fatalf("expected 3 valid content entries (bad_lp dropped), got %#v", lp["content"])
	}
	if _, exists := content[0]["metadata"]; exists {
		t.Fatalf("expected metadata stripped from content[0]: %#v", content[0])
	}
	if bs, ok := content[0]["bytes"].([]int); !ok || len(bs) != 2 || bs[0] != 104 || bs[1] != 105 {
		t.Fatalf("expected clean bytes [104 105], got %#v", content[0]["bytes"])
	}
	gotTops, ok := content[0]["top_logprobs"].([]map[string]any)
	if !ok || len(gotTops) != 20 {
		t.Fatalf("expected top_logprobs capped at 20, got %#v", content[0]["top_logprobs"])
	}
	if _, exists := gotTops[0]["extra"]; exists {
		t.Fatalf("expected extra key stripped from top_logprobs[0]: %#v", gotTops[0])
	}
	if val, exists := content[1]["bytes"]; !exists || val != nil {
		t.Fatalf("expected bytes: null preserved on content[1], got exists=%v val=%#v", exists, val)
	}
	if _, exists := content[2]["bytes"]; exists {
		t.Fatalf("expected out-of-range bytes dropped on content[2], got %#v", content[2])
	}

	// Verify null coercion is rejected, oversized bytes dropped, positive bogus logprobs dropped,
	// all-invalid content omitted, and genuine empty content preserved.
	edgeChoices := json.RawMessage(`[{
		"index": 0,
		"finish_reason": "stop",
		"message": {"role": "assistant", "content": ""},
		"logprobs": {
			"content": [
				{"token": null, "logprob": -0.1},
				{"token": "ok", "logprob": null},
				{"token": "pos", "logprob": 1e308},
				{"token": "tiny_pos", "logprob": 1e-7, "bytes": [104, null, 105]},
				{"token": "big_bytes", "logprob": -0.5, "bytes": [` + strings.TrimSuffix(strings.Repeat("65,", routedMaxLogprobsBytesLen+1), ",") + `]}
			]
		}
	}]`)
	edgeOut, edgeHasContent, _, _, err := rebuildAllowlistedChoicesWithMeta(edgeChoices, false, false, true)
	if err != nil {
		t.Fatalf("rebuild edge choices: %v", err)
	}
	if edgeHasContent {
		t.Fatalf("logprobs alone must not mark hasContent=true")
	}
	edgeLP, ok := edgeOut[0]["logprobs"].(map[string]any)
	if !ok {
		t.Fatalf("expected sanitized edge logprobs, got %#v", edgeOut[0]["logprobs"])
	}
	edgeContent, ok := edgeLP["content"].([]map[string]any)
	if !ok || len(edgeContent) != 2 {
		t.Fatalf("expected 2 surviving entries (tiny_pos, big_bytes), got %#v", edgeLP["content"])
	}
	if _, exists := edgeContent[0]["bytes"]; exists {
		t.Fatalf("expected bytes containing null to be dropped, got %#v", edgeContent[0])
	}
	if _, exists := edgeContent[1]["bytes"]; exists {
		t.Fatalf("expected oversized bytes array to be dropped, got %#v", edgeContent[1])
	}

	allInvalid := json.RawMessage(`[{"index":0,"message":{"role":"assistant","content":"hi"},"logprobs":{"content":[{"token":null,"logprob":-0.1},{"token":"x","logprob":null}]}}]`)
	allInvOut, _, _, _, err := rebuildAllowlistedChoicesWithMeta(allInvalid, false, false, true)
	if err != nil {
		t.Fatalf("rebuild all-invalid: %v", err)
	}
	if _, exists := allInvOut[0]["logprobs"]; exists {
		t.Fatalf("expected logprobs omitted when all entries invalid, got %#v", allInvOut[0]["logprobs"])
	}

	emptyContent := json.RawMessage(`[{"index":0,"message":{"role":"assistant","content":"hi"},"logprobs":{"content":[]}}]`)
	emptyOut, _, _, _, err := rebuildAllowlistedChoicesWithMeta(emptyContent, false, false, true)
	if err != nil {
		t.Fatalf("rebuild empty content: %v", err)
	}
	if emptyLP, ok := emptyOut[0]["logprobs"].(map[string]any); !ok || len(emptyLP["content"].([]map[string]any)) != 0 {
		t.Fatalf("expected empty content preserved, got %#v", emptyOut[0]["logprobs"])
	}

	// Defense-in-depth: non-stream logprobs rejected if maxCompletionTokens arg exceeds 512.
	modelCfg := config.RouterBackendModelConfig{
		ID:         "deepseek/deepseek-v4.1-flash-1214-uncensored",
		UpstreamID: "deepseek-v4.1-flash-1214-uncensored",
	}
	rawReq := []byte(`{"model":"deepseek-v4.1-flash-1214-uncensored","messages":[{"role":"user","content":"hi"}],"stream":false,"logprobs":true,"max_tokens":256}`)
	var chat chatRequest
	if err := json.Unmarshal(rawReq, &chat); err != nil {
		t.Fatalf("unmarshal req: %v", err)
	}
	if _, _, err := buildRoutedRequestPayloadDetailed(rawReq, chat, modelCfg, modelCfg.UpstreamID, 1024, "", nil, ""); err == nil {
		t.Fatalf("expected rejection when effective maxCompletionTokens > 512")
	}

	// EffectiveLogprobs / IsLogprobsModel checks.
	if !config.IsLogprobsModel("malibu/DeepSeek/DeepSeek-V4.1-Flash-1214-Uncensored") {
		t.Fatalf("expected case/prefix-insensitive match for 1214-uncensored")
	}
	if config.IsLogprobsModel("deepseek/deepseek-v4.1-flash") || config.IsLogprobsModel("openai/gpt-5") {
		t.Fatalf("unexpected default logprobs support on non-1214 model")
	}
}

func TestRoutedOpenAIPolish_LogprobsStreamingAndCustomToolFilter(t *testing.T) {
	// Non-stream wrapper preserves sanitized logprobs when allowLogprobs=true and omits when false.
	rawComp := []byte(`{"id":"u1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"hi"},"logprobs":{"provider":"leak","content":[{"token":"hi","logprob":-0.1,"bytes":[104,105],"x":"drop"}]}}],"usage":{"prompt_tokens":5,"completion_tokens":1}}`)
	withLP, _, _, _, _, _, _, _, err := normalizeRoutedCompletionJSONFullWithLogprobs(rawComp, "m", "gw1", false, true, nil)
	if err != nil {
		t.Fatalf("non-stream withLP: %v", err)
	}
	if !bytes.Contains(withLP, []byte(`"logprobs":{"content":[{"bytes":[104,105],"logprob":-0.1,"token":"hi"}]}`)) {
		t.Fatalf("unexpected sanitized non-stream logprobs: %s", withLP)
	}
	withoutLP, _, _, _, _, _, _, _, err := normalizeRoutedCompletionJSONFullWithLogprobs(rawComp, "m", "gw1", false, false, nil)
	if err != nil {
		t.Fatalf("non-stream withoutLP: %v", err)
	}
	if bytes.Contains(withoutLP, []byte(`logprobs`)) {
		t.Fatalf("expected logprobs omitted when allowLogprobs=false: %s", withoutLP)
	}

	// Streaming pre-token probe + relay preserves logprobs when allowLogprobs=true and omits when false.
	sse := strings.Join([]string{
		`data: {"id":"s1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"},"logprobs":{"bad":"k","content":[{"token":"hi","logprob":-0.2,"bytes":[104,105]}]}}]}`,
		``,
		`data: {"id":"s1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"!"},"logprobs":{"content":[{"token":"!","logprob":-0.3,"bytes":[33]}]}}]}`,
		``,
		`data: {"id":"s1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2}}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")
	pre, err := probeRoutedSSEPreTokenWithLogprobs(
		context.Background(), io.NopCloser(strings.NewReader(sse)),
		5*time.Second, time.Now(), "deepseek-v4.1-flash-1214-uncensored", "gws1",
		256, 1<<20, 16, 65536, false, false, true,
	)
	if err != nil {
		t.Fatalf("probe with logprobs: %v", err)
	}
	if !bytes.Contains(pre.firstChunk, []byte(`"logprobs":{"content":[{"bytes":[104,105],"logprob":-0.2,"token":"hi"}]}`)) {
		t.Fatalf("expected sanitized logprobs in firstChunk: %s", pre.firstChunk)
	}
	rec := httptest.NewRecorder()
	if _, _, _, _, _, _, _, err := relayRoutedSSEScannerWithCacheWriteAndLogprobs(
		context.Background(), rec, rec, pre.scanner, pre.lr,
		"deepseek-v4.1-flash-1214-uncensored", "gws1", 256,
		pre.promptTok, pre.cachedPromptTok, pre.visualTok, pre.compTok,
		pre.sawUsage, pre.hasContent, false, true,
		pre.sawReasoningDelta, pre.sawVisibleDelta, pre.sawFinishReason, nil, nil,
	); err != nil {
		t.Fatalf("relay with logprobs: %v", err)
	}
	if !strings.Contains(rec.Body.String(), `"logprobs":{"content":[{"bytes":[33],"logprob":-0.3,"token":"!"}]}`) {
		t.Fatalf("expected sanitized logprobs in relayed chunk: %s", rec.Body.String())
	}

	preNo, err := probeRoutedSSEPreTokenWithLogprobs(
		context.Background(), io.NopCloser(strings.NewReader(sse)),
		5*time.Second, time.Now(), "deepseek-v4.1-flash-1214-uncensored", "gws2",
		256, 1<<20, 16, 65536, false, false, false,
	)
	if err != nil {
		t.Fatalf("probe without logprobs: %v", err)
	}
	if bytes.Contains(preNo.firstChunk, []byte(`logprobs`)) {
		t.Fatalf("expected logprobs omitted in firstChunk when allowLogprobs=false: %s", preNo.firstChunk)
	}

	// Emulated custom tool stream filter keeps logprobs on buffered chunks and attaches them to deltaPreChunk on finish split.
	filter := newRoutedCustomToolStreamFilter(map[string]bool{"apply_patch": true}, routedMaxStreamBytes)
	c1 := []byte(`{"id":"ct1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"apply_patch","arguments":"{\"input\":\"x\"}"}}]},"logprobs":{"content":[{"token":"a","logprob":-0.1}]}}]}`)
	out1, err := filter.ProcessChunk(c1)
	if err != nil {
		t.Fatalf("filter c1: %v", err)
	}
	if len(out1) != 1 || !bytes.Contains(out1[0], []byte(`"logprobs"`)) {
		t.Fatalf("expected logprobs preserved on buffered emulated tool chunk, got %q", out1)
	}
	c2 := []byte(`{"id":"ct1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"done"},"finish_reason":"tool_calls","logprobs":{"content":[{"token":"done","logprob":-0.2}]}}]}`)
	out2, err := filter.ProcessChunk(c2)
	if err != nil {
		t.Fatalf("filter c2: %v", err)
	}
	if len(out2) != 3 {
		t.Fatalf("expected 3 split chunks (delta, flushed tool call, finish), got %d: %q", len(out2), out2)
	}
	if !bytes.Contains(out2[0], []byte(`"logprobs"`)) || bytes.Contains(out2[2], []byte(`"logprobs"`)) {
		t.Fatalf("expected logprobs attached to deltaPreChunk and removed from trailing finish chunk: %q", out2)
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
		context.Background(), rec, rec, newStreamLineReader(lr, routedMaxSSELineBytes), lr,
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
		context.Background(), rec2, rec2, newStreamLineReader(lr2, routedMaxSSELineBytes), lr2,
		"deepseek-v4.1-flash-1214-uncensored", "gw4", 1024,
		0, 0, 0, 0, false, false, false, nil,
	); err != nil {
		t.Fatalf("sse mixed failed: %v", err)
	}
	if strings.Contains(rec2.Body.String(), "completion_tokens_details") {
		t.Fatalf("must not fabricate reasoning_tokens on mixed SSE stream: %s", rec2.Body.String())
	}

	// 6. Negative & clamped output_tokens_details.reasoning_tokens.
	negClean, _, _, _, _, negOk := scrubRoutedUsageDetailed(json.RawMessage(`{"prompt_tokens":5,"completion_tokens":20,"output_tokens_details":{"reasoning_tokens":-3}}`))
	if !negOk {
		t.Fatalf("neg scrub failed")
	}
	if _, has := negClean["completion_tokens_details"]; has {
		t.Fatalf("negative reasoning_tokens must be ignored: %#v", negClean)
	}
	clampClean, _, _, _, _, clampOk := scrubRoutedUsageDetailed(json.RawMessage(`{"prompt_tokens":5,"completion_tokens":20,"output_tokens_details":{"reasoning_tokens":999}}`))
	if !clampOk || clampClean["completion_tokens_details"].(map[string]any)["reasoning_tokens"] != int64(20) {
		t.Fatalf("oversized reasoning_tokens must clamp to completion_tokens: %#v", clampClean)
	}

	// 7. Non-stream multi-choice: choice 0 reasoning-only + choice 1 visible content MUST NOT fabricate.
	rawMulti := `{"id":"u3","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"","reasoning_content":"r"},"finish_reason":"length"},{"index":1,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":30,"total_tokens":35}}`
	multiBytes, _, _, _, _, _, _, err := normalizeRoutedCompletionJSONWithCustomTools([]byte(rawMulti), "deepseek-v4.1-flash-1214-uncensored", "gw5", false, nil)
	if err != nil {
		t.Fatalf("normalize multi: %v", err)
	}
	if bytes.Contains(multiBytes, []byte("completion_tokens_details")) {
		t.Fatalf("must not fabricate reasoning_tokens on mixed multi-choice response: %s", multiBytes)
	}

	// 8. Intermediate usage chunk before finish_reason followed by visible content MUST NOT fabricate.
	sseEarlyUsage := strings.Join([]string{
		`data: {"id":"s3","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"thinking"}}]}`,
		``,
		`data: {"id":"s3","object":"chat.completion.chunk","created":1,"model":"m","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":50,"total_tokens":60}}`,
		``,
		`data: {"id":"s3","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"content":"answer"},"finish_reason":"stop"}]}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")
	recEarly := httptest.NewRecorder()
	lrEarly := &io.LimitedReader{R: strings.NewReader(sseEarlyUsage), N: 1 << 20}
	if _, _, _, _, _, _, _, err := relayRoutedSSEScannerWithFilter(
		context.Background(), recEarly, recEarly, newStreamLineReader(lrEarly, routedMaxSSELineBytes), lrEarly,
		"deepseek-v4.1-flash-1214-uncensored", "gw6", 1024,
		0, 0, 0, 0, false, false, false, nil,
	); err != nil {
		t.Fatalf("sse early usage failed: %v", err)
	}
	if strings.Contains(recEarly.Body.String(), "completion_tokens_details") {
		t.Fatalf("must not fabricate reasoning_tokens on non-terminal usage chunk: %s", recEarly.Body.String())
	}

	// 9. End-to-end probeRoutedSSEPreToken -> relayRoutedSSEScannerWithVisibility:
	//    (a) reasoning in firstChunk + terminal usage in relay -> MUST emit reasoning_tokens.
	ssePreAllReasoning := strings.Join([]string{
		`data: {"id":"p1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"deep"}}]}`,
		``,
		`data: {"id":"p1","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"length"}],"usage":{"prompt_tokens":10,"completion_tokens":400,"total_tokens":410}}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")
	preRes, err := probeRoutedSSEPreToken(
		context.Background(), io.NopCloser(strings.NewReader(ssePreAllReasoning)),
		5*time.Second, time.Now(), "deepseek-v4.1-flash-1214-uncensored", "gp1",
		1024, 1<<20, 16, 65536, false, false,
	)
	if err != nil {
		t.Fatalf("probe all-reasoning: %v", err)
	}
	if !preRes.sawReasoningDelta || preRes.sawVisibleDelta {
		t.Fatalf("unexpected pre-token visibility flags: reasoning=%v visible=%v", preRes.sawReasoningDelta, preRes.sawVisibleDelta)
	}
	recP1 := httptest.NewRecorder()
	if _, _, _, _, _, _, _, err := relayRoutedSSEScannerWithVisibility(
		context.Background(), recP1, recP1, preRes.scanner, preRes.lr,
		"deepseek-v4.1-flash-1214-uncensored", "gp1", 1024,
		preRes.promptTok, preRes.cachedPromptTok, preRes.visualTok, preRes.compTok,
		preRes.sawUsage, preRes.hasContent, false,
		preRes.sawReasoningDelta, preRes.sawVisibleDelta, preRes.sawFinishReason, nil,
	); err != nil {
		t.Fatalf("relay after probe: %v", err)
	}
	if !strings.Contains(recP1.Body.String(), `"completion_tokens_details":{"reasoning_tokens":400}`) {
		t.Fatalf("expected reasoning_tokens=400 across pre-token handoff, got %s", recP1.Body.String())
	}

	//    (b) visible content in firstChunk + reasoning later + usage -> MUST NOT fabricate.
	ssePreMixed := strings.Join([]string{
		`data: {"id":"p2","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"}}]}`,
		``,
		`data: {"id":"p2","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"reasoning_content":"note"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":40,"total_tokens":50}}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")
	preRes2, err := probeRoutedSSEPreToken(
		context.Background(), io.NopCloser(strings.NewReader(ssePreMixed)),
		5*time.Second, time.Now(), "deepseek-v4.1-flash-1214-uncensored", "gp2",
		1024, 1<<20, 16, 65536, false, false,
	)
	if err != nil {
		t.Fatalf("probe mixed: %v", err)
	}
	if !preRes2.sawVisibleDelta {
		t.Fatalf("expected sawVisibleDelta=true from firstChunk")
	}
	recP2 := httptest.NewRecorder()
	if _, _, _, _, _, _, _, err := relayRoutedSSEScannerWithVisibility(
		context.Background(), recP2, recP2, preRes2.scanner, preRes2.lr,
		"deepseek-v4.1-flash-1214-uncensored", "gp2", 1024,
		preRes2.promptTok, preRes2.cachedPromptTok, preRes2.visualTok, preRes2.compTok,
		preRes2.sawUsage, preRes2.hasContent, false,
		preRes2.sawReasoningDelta, preRes2.sawVisibleDelta, preRes2.sawFinishReason, nil,
	); err != nil {
		t.Fatalf("relay mixed after probe: %v", err)
	}
	if strings.Contains(recP2.Body.String(), "completion_tokens_details") {
		t.Fatalf("must not fabricate reasoning_tokens when visible delta arrived in firstChunk: %s", recP2.Body.String())
	}

	//    (c) single-chunk reasoning + finish_reason + usage inside pre-token firstChunk -> MUST emit reasoning_tokens.
	ssePreSingle := strings.Join([]string{
		`data: {"id":"p3","object":"chat.completion.chunk","created":1,"model":"m","choices":[{"index":0,"delta":{"role":"assistant","reasoning_content":"only"},"finish_reason":"length"}],"usage":{"prompt_tokens":8,"completion_tokens":120,"total_tokens":128}}`,
		``,
		`data: [DONE]`,
		``,
	}, "\n")
	preRes3, err := probeRoutedSSEPreToken(
		context.Background(), io.NopCloser(strings.NewReader(ssePreSingle)),
		5*time.Second, time.Now(), "deepseek-v4.1-flash-1214-uncensored", "gp3",
		1024, 1<<20, 16, 65536, false, false,
	)
	if err != nil {
		t.Fatalf("probe single: %v", err)
	}
	if !bytes.Contains(preRes3.firstChunk, []byte(`"completion_tokens_details":{"reasoning_tokens":120}`)) {
		t.Fatalf("expected reasoning_tokens=120 inside single pre-token firstChunk, got %s", preRes3.firstChunk)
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
