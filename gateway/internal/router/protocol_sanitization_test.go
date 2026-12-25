package router

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func TestDefaultConfigMountsMessagesAndResponsesEndpoints(t *testing.T) {
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
	}, WithHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := `{"id":"chatcmpl_default","object":"chat.completion","created":1,"model":"llama","usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8},"choices":[{"index":0,"message":{"role":"assistant","content":"ready"},"finish_reason":"stop"}]}`
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, body), nil
	})}))
	key := createAccountAndKey(t, store, cfg, "acct_default_adapters_on")

	msgRec := postAnthropicMessages(t, h, key, `{"model":"llama","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if msgRec.Code != http.StatusOK {
		t.Fatalf("/v1/messages default status=%d body=%s", msgRec.Code, msgRec.Body.String())
	}
	respRec := postResponses(t, h, key, `{"model":"llama","store":false,"input":"hi"}`, nil)
	if respRec.Code != http.StatusOK {
		t.Fatalf("/v1/responses default status=%d body=%s", respRec.Code, respRec.Body.String())
	}
}

func TestAnthropicMessagesOutputConfigStructuredOutputs(t *testing.T) {
	var sentBodies []map[string]any
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read upstream body: %v", err)
		}
		var reqObj map[string]any
		if err := json.Unmarshal(raw, &reqObj); err != nil {
			t.Fatalf("decode upstream body: %v", err)
		}
		sentBodies = append(sentBodies, reqObj)
		if stream, _ := reqObj["stream"].(bool); stream {
			sse := "data: {\"id\":\"chatcmpl_so\",\"model\":\"claude\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"{\\\"answer\\\":42}\"},\"finish_reason\":null}]}\n\n" +
				"data: {\"id\":\"chatcmpl_so\",\"model\":\"claude\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":6,\"completion_tokens\":5,\"total_tokens\":11}}\n\n" +
				"data: [DONE]\n\n"
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream"}}, sse), nil
		}
		body := `{"id":"chatcmpl_so","object":"chat.completion","created":1,"model":"claude","usage":{"prompt_tokens":6,"completion_tokens":5,"total_tokens":11},"choices":[{"index":0,"message":{"role":"assistant","content":"{\"answer\":42}"},"finish_reason":"stop"}]}`
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, body), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_anthropic_structured")

	payload := `{
		"model":"claude",
		"max_tokens":64,
		"thinking":{"type":"adaptive"},
		"output_config":{
			"effort":"high",
			"format":{
				"type":"json_schema",
				"name":"math_answer",
				"strict":true,
				"schema":{"type":"object","properties":{"answer":{"type":"integer"}},"required":["answer"],"additionalProperties":false}
			}
		},
		"messages":[{"role":"user","content":"Return answer 42"}]
	}`
	rec := postAnthropicMessages(t, h, key, payload, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("non-stream status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(sentBodies) != 1 {
		t.Fatalf("upstream calls=%d want 1", len(sentBodies))
	}
	rf, _ := sentBodies[0]["response_format"].(map[string]any)
	js, _ := rf["json_schema"].(map[string]any)
	if rf["type"] != "json_schema" || js["name"] != "math_answer" || js["strict"] != true {
		t.Fatalf("unexpected translated response_format: %#v", sentBodies[0]["response_format"])
	}
	if sentBodies[0]["reasoning_effort"] != "high" {
		t.Fatalf("reasoning_effort=%v want high", sentBodies[0]["reasoning_effort"])
	}

	streamPayload := strings.Replace(payload, `"model":"claude"`, `"model":"claude","stream":true`, 1)
	streamRec := postAnthropicMessages(t, h, key, streamPayload, nil)
	if streamRec.Code != http.StatusOK || !strings.Contains(streamRec.Body.String(), `"text":"{\"answer\":42}"`) {
		t.Fatalf("stream structured output failed status=%d body=%s", streamRec.Code, streamRec.Body.String())
	}

	badRec := postAnthropicMessages(t, h, key, `{"model":"claude","max_tokens":16,"output_config":{"format":{"type":"json_schema"}},"messages":[{"role":"user","content":"hi"}]}`, nil)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("missing schema status=%d want 400 body=%s", badRec.Code, badRec.Body.String())
	}
}

func TestRoutedReasoningFieldNormalizedAndErrorSanitized(t *testing.T) {
	fail429 := false
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail429 {
			w.Header().Set("Server", "vendor-proxy-internal")
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "<html>429 from http://10.42.0.9:8080/internal</html>")
			return
		}
		var reqObj map[string]any
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &reqObj)
		if stream, _ := reqObj["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"cmpl_rt\",\"model\":\"internal\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning\":\"step 1 \"},\"finish_reason\":null}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"id\":\"cmpl_rt\",\"model\":\"internal\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"\",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"ping\",\"arguments\":\"{\\\"k\\\":\"}}]},\"finish_reason\":null}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"id\":\"cmpl_rt\",\"model\":\"internal\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"\\\"v\\\"}\"}}]},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":8,\"total_tokens\":18,\"completion_tokens_details\":{\"reasoning_tokens\":3}}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"cmpl_rt","object":"chat.completion","created":1,"model":"internal","usage":{"prompt_tokens":10,"completion_tokens":8,"total_tokens":18,"completion_tokens_details":{"reasoning_tokens":3}},"choices":[{"index":0,"message":{"role":"assistant","reasoning":"think first","content":"done"},"finish_reason":"stop"}]}`)
	}))
	defer upstream.Close()

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 1000,
			})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coordSrv.URL, upstream.URL)(c)
		c.RouterBackend.Models[0].Reasoning = true
		c.RouterBackend.Models[0].Tools = true
		c.RouterBackend.Models[0].ResponseFormat = true
	})
	key := createAccountAndKey(t, store, cfg, "acct_routed_reasoning")

	// /v1/messages non-stream thinking block + structured output from routed `reasoning` field.
	mNS := postAnthropicMessages(t, h, key, `{"model":"deepseek/deepseek-v4.1-flash-uncensored","max_tokens":64,"thinking":{"type":"enabled","budget_tokens":1024},"output_config":{"format":{"type":"json_object"}},"messages":[{"role":"user","content":"hi"}]}`, nil)
	if mNS.Code != http.StatusOK || !strings.Contains(mNS.Body.String(), `"type":"thinking"`) || !strings.Contains(mNS.Body.String(), `"thinking":"think first"`) {
		t.Fatalf("/v1/messages routed reasoning failed status=%d body=%s", mNS.Code, mNS.Body.String())
	}

	// /v1/messages stream thinking + tool_use deltas.
	mS := postAnthropicMessages(t, h, key, `{"model":"deepseek/deepseek-v4.1-flash-uncensored","max_tokens":64,"stream":true,"thinking":{"type":"enabled","budget_tokens":1024},"tools":[{"name":"ping","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`, nil)
	if mS.Code != http.StatusOK || !strings.Contains(mS.Body.String(), `"thinking_delta"`) || !strings.Contains(mS.Body.String(), `"input_json_delta"`) {
		t.Fatalf("/v1/messages stream routed reasoning+tools failed status=%d body=%s", mS.Code, mS.Body.String())
	}

	// /v1/responses stream reasoning item + function_call deltas + reasoning_tokens usage.
	rS := postResponses(t, h, key, `{"model":"deepseek/deepseek-v4.1-flash-uncensored","store":false,"stream":true,"tools":[{"type":"function","name":"ping","parameters":{"type":"object"}}],"input":"hi"}`, nil)
	if rS.Code != http.StatusOK || !strings.Contains(rS.Body.String(), `"response.reasoning_text.delta"`) || !strings.Contains(rS.Body.String(), `"response.function_call_arguments.delta"`) || !strings.Contains(rS.Body.String(), `"reasoning_tokens":3`) {
		t.Fatalf("/v1/responses stream routed reasoning+tools failed status=%d body=%s", rS.Code, rS.Body.String())
	}

	// Routed upstream 429 HTML error is sanitized cleanly on /v1/messages and /v1/responses.
	fail429 = true
	for _, tc := range []struct {
		ep  string
		rec *httptest.ResponseRecorder
	}{
		{"messages", postAnthropicMessages(t, h, key, `{"model":"deepseek/deepseek-v4.1-flash-uncensored","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`, nil)},
		{"responses", postResponses(t, h, key, `{"model":"deepseek/deepseek-v4.1-flash-uncensored","store":false,"input":"hi"}`, nil)},
	} {
		if tc.rec.Code != http.StatusBadGateway {
			t.Fatalf("%s routed 429 status=%d want 502 body=%s", tc.ep, tc.rec.Code, tc.rec.Body.String())
		}
		if strings.Contains(tc.rec.Body.String(), "10.42.0.9") || tc.rec.Header().Get("Server") != "" {
			t.Fatalf("%s routed 429 leaked upstream info headers=%v body=%s", tc.ep, tc.rec.Header(), tc.rec.Body.String())
		}
		assertErrorCode(t, tc.rec.Body.String(), "routed_backend_unavailable")
	}
}

func TestUpstreamErrorSanitizationAcrossEndpoints(t *testing.T) {
	sensitiveLeak := "http://10.42.0.9:8080/opt/vllm/worker.py sk-secret1234567890"
	cases := []struct {
		name          string
		status        int
		headers       http.Header
		body          string
		wantCode      string
		wantStatus    int
		checkRetry429 bool
	}{
		{
			name:   "html_502",
			status: http.StatusBadGateway,
			headers: http.Header{
				"Content-Type":    []string{"text/html"},
				"Server":          []string{"upstream-nginx-internal"},
				"Via":             []string{"1.1 internal-proxy.local"},
				"X-Upstream-Host": []string{"10.0.0.5"},
				"Set-Cookie":      []string{"session=internal"},
			},
			body:       `<html><body><h1>502 Bad Gateway</h1><p>` + sensitiveLeak + `</p></body></html>`,
			wantCode:   "upstream_provider_error",
			wantStatus: http.StatusBadGateway,
		},
		{
			name:   "vendor_429_raw_json",
			status: http.StatusTooManyRequests,
			headers: http.Header{
				"Content-Type": []string{"application/json"},
				"X-Backend-Id": []string{"vendor-pool-east"},
			},
			body:          `{"error":{"type":"VendorLimit","code":"vendor_rate_limit","message":"Vendor API throttled ` + sensitiveLeak + `","stack":"goroutine 1"},"internal_trace":"secret"}`,
			wantCode:      "rate_limited",
			wantStatus:    http.StatusTooManyRequests,
			checkRetry429: true,
		},
		{
			name:       "error_internal_with_unsafe_url",
			status:     http.StatusBadGateway,
			headers:    http.Header{"Content-Type": []string{"application/json"}, "X-Powered-By": []string{"VendorGateway"}},
			body:       `{"error":{"type":"api_error","code":"error_internal","message":"dial tcp 10.9.8.7:8000: connection refused at https://secret-vendor.invalid/v1","trace":"panic"}}`,
			wantCode:   "error_internal",
			wantStatus: http.StatusBadGateway,
		},
		{
			name:       "coord_400_with_internal_details",
			status:     http.StatusBadRequest,
			headers:    http.Header{"Content-Type": []string{"application/json"}},
			body:       `{"error":{"type":"invalid_request_error","code":"invalid_request","message":"failed at /opt/runtime/handler.go:42 on 192.168.1.50","extra":"leak"}}`,
			wantCode:   "invalid_request",
			wantStatus: http.StatusBadRequest,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return responseWithBody(tc.status, tc.headers.Clone(), tc.body), nil
			})}
			h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
				cfg.Coordinator.BuyerURL = "http://coordinator.test"
			}, WithHTTPClient(client))
			key := createAccountAndKey(t, store, cfg, "acct_err_sanitize_"+tc.name)

			chatRec := postChat(t, h, key, `{"model":"llama","messages":[{"role":"user","content":"hi"}]}`, nil)
			respRec := postResponses(t, h, key, `{"model":"llama","store":false,"input":"hi"}`, nil)
			msgRec := postAnthropicMessages(t, h, key, `{"model":"claude","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, nil)

			for ep, rec := range map[string]*httptest.ResponseRecorder{
				"chat":      chatRec,
				"responses": respRec,
				"messages":  msgRec,
			} {
				if rec.Code != tc.wantStatus {
					t.Fatalf("%s status=%d want %d body=%s", ep, rec.Code, tc.wantStatus, rec.Body.String())
				}
				bodyStr := rec.Body.String()
				for _, forbidden := range []string{"10.42.0.9", "10.9.8.7", "192.168.1.50", "/opt/", "worker.py", "sk-secret", "secret-vendor.invalid", "<html", "internal_trace", "goroutine", `"stack"`, `"trace"`, `"extra"`} {
					if strings.Contains(bodyStr, forbidden) {
						t.Fatalf("%s leaked %q in body: %s", ep, forbidden, bodyStr)
					}
				}
				for _, hdr := range []string{"Server", "Via", "X-Upstream-Host", "Set-Cookie", "X-Backend-Id", "X-Powered-By"} {
					if got := rec.Header().Get(hdr); got != "" {
						t.Fatalf("%s leaked upstream header %s=%q", ep, hdr, got)
					}
				}
				assertErrorCode(t, bodyStr, tc.wantCode)
				if tc.checkRetry429 {
					if !strings.Contains(bodyStr, `"retryable":true`) {
						t.Fatalf("%s 429 missing retryable:true body=%s", ep, bodyStr)
					}
				}
			}
		})
	}
}

func TestStreamErrorSanitizationOnMessagesAndResponses(t *testing.T) {
	for _, tc := range []struct {
		name      string
		frame     string
		wantCodes map[string]string
	}{
		{
			name:  "unknown_vendor_code",
			frame: `{"error":{"type":"vendor_fault","code":"VendorCrash","message":"dial tcp 10.1.2.3:9000 /opt/server.go:99 sk-secretkey99999","extra":"drop"}}`,
			wantCodes: map[string]string{
				"responses": `"code":"stream_malformed"`,
				"messages":  `"code":"stream_malformed"`,
			},
		},
		{
			name:  "canonical_provider_error_with_raw_details",
			frame: `{"error":{"type":"api_error","code":"provider_error","message":"dial tcp 10.1.2.3:9000 /opt/server.go:99 sk-secretkey99999","retryable":true}}`,
			wantCodes: map[string]string{
				"responses": `"code":"upstream_provider_error"`,
				"messages":  `"code":"upstream_provider_error"`,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := "data: " + tc.frame + "\n\n" + "data: [DONE]\n\n"
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream"}}, stream), nil
			})}
			h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
				cfg.Coordinator.BuyerURL = "http://coordinator.test"
			}, WithHTTPClient(client))
			key := createAccountAndKey(t, store, cfg, "acct_stream_err_sanitize_"+tc.name)

			respRec := postResponses(t, h, key, `{"model":"llama","store":false,"stream":true,"input":"hi"}`, nil)
			msgRec := postAnthropicMessages(t, h, key, `{"model":"claude","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)

			for ep, body := range map[string]string{
				"responses": respRec.Body.String(),
				"messages":  msgRec.Body.String(),
			} {
				for _, forbidden := range []string{"VendorCrash", "vendor_fault", "10.1.2.3", "/opt/server.go", "sk-secretkey"} {
					if strings.Contains(body, forbidden) {
						t.Fatalf("%s stream leaked %q:\n%s", ep, forbidden, body)
					}
				}
				if !strings.Contains(body, tc.wantCodes[ep]) {
					t.Fatalf("%s stream missing canonical error %s:\n%s", ep, tc.wantCodes[ep], body)
				}
			}
		})
	}
}

func TestSanitizedErrorSecurityBoundaries(t *testing.T) {
	// 1. Untrusted upstream 401/403 must remap to 502 upstream_provider_error.
	for _, st := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		outStatus, outBody := sanitizeUpstreamErrorResponse(st, []byte(`{"error":{"code":"invalid_api_key","message":"Bad key sk-1234567890"}}`), false, false)
		if outStatus != http.StatusBadGateway {
			t.Fatalf("status=%d -> outStatus=%d want 502 body=%s", st, outStatus, string(outBody))
		}
		assertErrorCode(t, string(outBody), "upstream_provider_error")
		if strings.Contains(string(outBody), "sk-123") || strings.Contains(string(outBody), "invalid_api_key") {
			t.Fatalf("401/403 leaked secret/code: %s", string(outBody))
		}
	}

	// 2. HTTP 422 preserves status cleanly.
	outStatus422, outBody422 := sanitizeUpstreamErrorResponse(http.StatusUnprocessableEntity, []byte(`{"error":{"code":"vendor_weird","message":"bad payload"}}`), false, false)
	if outStatus422 != http.StatusUnprocessableEntity {
		t.Fatalf("422 outStatus=%d want 422 body=%s", outStatus422, string(outBody422))
	}

	// 3. Permanent codes must clamp retryable to false even if upstream sends true.
	_, permBody := sanitizeUpstreamErrorResponse(http.StatusBadRequest, []byte(`{"error":{"code":"invalid_request","message":"missing model","retryable":true}}`), false, false)
	if !strings.Contains(string(permBody), `"retryable":false`) {
		t.Fatalf("permanent code did not clamp retryable=false: %s", string(permBody))
	}

	// 4. URLs, IPv6, localhost, bidi/control chars, and prefixed secrets are scrubbed from messages.
	unsafeMessages := []string{
		"failed calling ws://internal-worker:8080/v1",
		"see https://malibu.tech?token=secret123",
		"see https://malibu.tech#fragsecret",
		"see https://malibu.tech:8443/internal",
		"dial [::1]:8080 failed",
		"dial 2001:db8::1 failed",
		"connect localhost failed",
		"bearer my_super_secret_token_value",
		"key mps_1234567890abcdef rejected",
		"jwt eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjMifQ rejected",
		"line1\x0berror",
		"rtl\u202espoof",
	}
	for _, msg := range unsafeMessages {
		payload, _ := json.Marshal(map[string]any{
			"error": map[string]any{"code": "model_not_found", "message": msg},
		})
		_, scrubbed := sanitizeUpstreamErrorResponse(http.StatusNotFound, payload, false, false)
		if string(scrubbed) == "" || strings.Contains(string(scrubbed), "secret") || strings.Contains(string(scrubbed), "::1") || strings.Contains(string(scrubbed), "localhost") || strings.Contains(string(scrubbed), "mps_") || strings.Contains(string(scrubbed), "eyJ") || strings.Contains(string(scrubbed), "\x0b") || strings.Contains(string(scrubbed), "\u202e") {
			t.Fatalf("unsafe message %q was not scrubbed: %s", msg, string(scrubbed))
		}
	}

	// Clean safe malibu.tech URL is preserved on allowlisted codes.
	_, safeURLBody := sanitizeUpstreamErrorResponse(http.StatusPaymentRequired, []byte(`{"error":{"code":"insufficient_balance","message":"Top up at https://console.malibu.tech/billing"}}`), false, false)
	if !strings.Contains(string(safeURLBody), "https://console.malibu.tech/billing") {
		t.Fatalf("expected clean malibu.tech URL preserved, got: %s", string(safeURLBody))
	}

	// 5. Usage map rejects non-numeric/negative usage while keeping valid integer cached token counts.
	_, badUsageBody := sanitizeUpstreamErrorResponse(http.StatusUnprocessableEntity, []byte(`{"error":{"code":"tool_calls_dropped"},"usage":{"prompt_tokens":-5,"secret":"leak"}}`), true, true)
	if strings.Contains(string(badUsageBody), `"usage"`) || strings.Contains(string(badUsageBody), "secret") {
		t.Fatalf("invalid negative/extra usage leaked: %s", string(badUsageBody))
	}
	_, goodUsageBody := sanitizeUpstreamErrorResponse(http.StatusUnprocessableEntity, []byte(`{"error":{"code":"tool_calls_dropped"},"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10,"cached_prompt_tokens":4,"prompt_tokens_details":{"cached_tokens":4}}}`), true, true)
	if !strings.Contains(string(goodUsageBody), `"cached_prompt_tokens":4`) {
		t.Fatalf("expected valid cached usage preserved, got: %s", string(goodUsageBody))
	}
}

func TestStructuredReasoningAndStrictOutputConfigValidation(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var reqObj map[string]any
		_ = json.NewDecoder(r.Body).Decode(&reqObj)
		if stream, _ := reqObj["stream"].(bool); stream {
			sse := "data: {\"id\":\"chatcmpl_sr\",\"model\":\"claude\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning\":[{\"type\":\"thinking\",\"text\":\"step one \"}]},\"finish_reason\":null}]}\n\n" +
				"data: {\"id\":\"chatcmpl_sr\",\"model\":\"claude\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":4,\"completion_tokens\":2,\"total_tokens\":6}}\n\n" +
				"data: [DONE]\n\n"
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream"}}, sse), nil
		}
		body := `{"id":"chatcmpl_sr","object":"chat.completion","created":1,"model":"claude","usage":{"prompt_tokens":4,"completion_tokens":2,"total_tokens":6},"choices":[{"index":0,"message":{"role":"assistant","reasoning":{"summary":[{"summary_text":"structured thought"}]},"content":"ok"},"finish_reason":"stop"}]}`
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, body), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_struct_reasoning_strict")

	// Non-stream structured `reasoning` object works on both /v1/messages and /v1/responses.
	mRec := postAnthropicMessages(t, h, key, `{"model":"claude","max_tokens":32,"thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"hi"}]}`, nil)
	if mRec.Code != http.StatusOK || !strings.Contains(mRec.Body.String(), `"thinking":"structured thought"`) {
		t.Fatalf("/v1/messages structured reasoning failed: status=%d body=%s", mRec.Code, mRec.Body.String())
	}
	rRec := postResponses(t, h, key, `{"model":"llama","store":false,"input":"hi"}`, nil)
	if rRec.Code != http.StatusOK || !strings.Contains(rRec.Body.String(), `"structured thought"`) {
		t.Fatalf("/v1/responses structured reasoning failed: status=%d body=%s", rRec.Code, rRec.Body.String())
	}

	// Stream array `reasoning` works on /v1/messages & /v1/responses.
	msRec := postAnthropicMessages(t, h, key, `{"model":"claude","max_tokens":32,"stream":true,"thinking":{"type":"enabled","budget_tokens":1024},"messages":[{"role":"user","content":"hi"}]}`, nil)
	if msRec.Code != http.StatusOK || !strings.Contains(msRec.Body.String(), `"thinking":"step one "`) {
		t.Fatalf("/v1/messages stream array reasoning failed: status=%d body=%s", msRec.Code, msRec.Body.String())
	}
	rsRec := postResponses(t, h, key, `{"model":"llama","store":false,"stream":true,"input":"hi"}`, nil)
	if rsRec.Code != http.StatusOK || !strings.Contains(rsRec.Body.String(), `"step one "`) {
		t.Fatalf("/v1/responses stream array reasoning failed: status=%d body=%s", rsRec.Code, rsRec.Body.String())
	}

	// Strict validation on /v1/messages output_config / output_format and /v1/responses text.format.
	for _, badMsg := range []string{
		`{"model":"claude","max_tokens":16,"thinking":{"type":"disabled"},"output_config":{"effort":"high"},"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"claude","max_tokens":16,"output_config":{"format":{"type":"json_object"}},"output_format":{"type":"json_schema","schema":{"type":"object"}},"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"claude","max_tokens":16,"output_config":{"format":{"type":"json_schema","schema":{"type":"object"},"unknown":1}},"messages":[{"role":"user","content":"hi"}]}`,
		`{"model":"claude","max_tokens":16,"output_config":{"format":{"type":"json_schema","schema":{"type":"object"},"strict":"yes"}},"messages":[{"role":"user","content":"hi"}]}`,
	} {
		rec := postAnthropicMessages(t, h, key, badMsg, nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for invalid messages payload %s, got %d body=%s", badMsg, rec.Code, rec.Body.String())
		}
	}

	for _, badResp := range []string{
		`{"model":"llama","store":false,"text":{"format":{"type":"json_schema","name":123,"schema":{"type":"object"}}},"input":"hi"}`,
		`{"model":"llama","store":false,"text":{"format":{"type":"json_schema","name":"x","schema":{"type":"object"},"strict":"true"}},"input":"hi"}`,
		`{"model":"llama","store":false,"text":{"format":{"type":"json_object","extra":true}},"input":"hi"}`,
	} {
		rec := postResponses(t, h, key, badResp, nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for invalid responses payload %s, got %d body=%s", badResp, rec.Code, rec.Body.String())
		}
	}
}

func TestChatSSEAndAdapterStreamErrorDedupePoisoning(t *testing.T) {
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		sse := "data: {\"id\":\"chatcmpl_err\",\"model\":\"llama\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"},\"finish_reason\":null}]}\n\n" +
			"data: {\"error\":{\"code\":\"vendor_internal_explode\",\"message\":\"dial tcp 10.9.9.9:8080 failed\"}}\n\n"
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream"}}, sse), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_stream_poison")

	// Chat SSE error frame must be sanitized and NOT leak upstream IP/code.
	c1 := postChat(t, h, key, `{"model":"llama","stream":true,"messages":[{"role":"user","content":"c1"}]}`, nil)
	if strings.Contains(c1.Body.String(), "10.9.9.9") || strings.Contains(c1.Body.String(), "vendor_internal_explode") {
		t.Fatalf("chat SSE leaked upstream error: %s", c1.Body.String())
	}

	// Responses SSE failure must poison id-less dedupe so a retry dispatches again (calls increments).
	before := calls
	r1 := postResponses(t, h, key, `{"model":"llama","store":false,"stream":true,"input":"same_retry_prompt"}`, nil)
	r2 := postResponses(t, h, key, `{"model":"llama","store":false,"stream":true,"input":"same_retry_prompt"}`, nil)
	if !strings.Contains(r1.Body.String(), "response.failed") {
		t.Fatalf("expected response.failed, got: %s", r1.Body.String())
	}
	if calls != before+2 {
		t.Fatalf("expected failed stream not to cache in idlessDedupe (calls=%d, want %d; r2=%s)", calls, before+2, r2.Body.String())
	}

	// Messages SSE failure must also poison id-less dedupe so a retry dispatches again.
	beforeMsg := calls
	m1 := postAnthropicMessages(t, h, key, `{"model":"claude","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"same_msg_retry"}]}`, nil)
	m2 := postAnthropicMessages(t, h, key, `{"model":"claude","max_tokens":16,"stream":true,"messages":[{"role":"user","content":"same_msg_retry"}]}`, nil)
	if !strings.Contains(m1.Body.String(), `"type":"error"`) {
		t.Fatalf("expected SSE error event, got: %s", m1.Body.String())
	}
	if calls != beforeMsg+2 {
		t.Fatalf("expected failed messages stream not to cache in idlessDedupe (calls=%d, want %d; m2=%s)", calls, beforeMsg+2, m2.Body.String())
	}
}

func TestAdversarialSanitizationAndParityEdgeCases(t *testing.T) {
	// 1. Glued IPv6, prefixed URLs, protocol-relative URLs, JSON pointer param vs OS path.
	for _, msg := range []string{
		"peer=fd00::1 failed",
		"upstream=[fd00::dead:beef]:8443 reset",
		"cidr=fd00::/48 denied",
		"addr:fe80::1%eth0 timeout",
		"redis_master:6379 down",
		"coord_prod_1:8080 timeout",
		"url_https://vendor.invalid/trace",
		"_https://vendor.invalid/trace",
		"see //vendor.invalid/internal",
		"see //vendor.invalid next",
		"see //vendor.invalid, failed",
		"err;//vendor.invalid/leak",
		"see //metadata/latest",
	} {
		if isSafeUpstreamErrorMessage(msg) {
			t.Fatalf("expected unsafe message rejected: %q", msg)
		}
	}
	if got := sanitizeErrorParam("/age"); got != "/age" {
		t.Fatalf("expected JSON pointer /age preserved, got %v", got)
	}
	for _, badParam := range []string{"/etc/passwd", "/opt/secret", "../secret", "//host/share", "/dev/shm/key", "/proc/self/environ", "/run/secrets/db", "/srv_cache/a"} {
		if got := sanitizeErrorParam(badParam); got != nil {
			t.Fatalf("expected unsafe param %q rejected, got %v", badParam, got)
		}
	}

	// 2. Coordinator permanent codes clamp retryable=true to false, and stream sanitizer blocks auth/admin codes.
	for _, code := range []string{"tool_calls_dropped", "json_schema_validation_failed", "json_schema_too_deep", "invalid_tool_choice", "pool_no_eligible_member", "model_not_found", "response_byte_cap_exceeded"} {
		payload, _ := json.Marshal(map[string]any{
			"error": map[string]any{"code": code, "message": "safe failure", "retryable": true},
		})
		_, body := sanitizeUpstreamErrorResponse(http.StatusBadGateway, payload, false, false)
		if !strings.Contains(string(body), `"retryable":false`) {
			t.Fatalf("permanent code %q allowed retryable=true: %s", code, string(body))
		}
	}
	for _, authOrAdminCode := range []string{"invalid_api_key", "admin_state_write_failed", "wallet_session_signature_invalid"} {
		safeCode, _, _, _ := sanitizeStreamErrorFields(authOrAdminCode, "authentication_error", "spoofed detail", nil)
		if safeCode != "upstream_provider_error" {
			t.Fatalf("stream sanitizer accepted gateway-only code %q as %q", authOrAdminCode, safeCode)
		}
	}

	// 3. SPEC-019 pass-through SSE sanitizer ALWAYS scrubs macprovider blobs, retryable=true on permanent codes, opaque messages, and extra fields.
	forged := `{"error":{"message":"dial tcp 10.2.3.4:9000","type":"upstream_provider_error","code":"malformed_json_response","retryable":true,"macprovider":{"secret":"Bearer sk-leak"},"secret_trace":"leak"}}`
	scrubbed := string(sanitizeChatSSEErrorLine(forged, "malformed_json_response"))
	for _, forbidden := range []string{"10.2.3.4", "secret_trace", "macprovider", "sk-leak", `"retryable":true`} {
		if strings.Contains(scrubbed, forbidden) {
			t.Fatalf("forged SSE frame leaked %q: %s", forbidden, scrubbed)
		}
	}
	if !strings.Contains(scrubbed, `"code":"malformed_json_response"`) || !strings.Contains(scrubbed, `"retryable":false`) {
		t.Fatalf("forged SSE frame missing canonical code/retryable=false: %s", scrubbed)
	}
	timeoutSSE := string(sanitizeChatSSEErrorLine(`{"error":{"code":"provider_timeout","type":"api_error","message":"vendor internal timeout on host","macprovider":{"host":"10.0.0.5"}}}`, "provider_timeout"))
	if strings.Contains(timeoutSSE, "vendor internal") || strings.Contains(timeoutSSE, "macprovider") || !strings.Contains(timeoutSSE, `"message":"Request timed out. Please try again."`) {
		t.Fatalf("opaque provider_timeout SSE was not sanitized to canonical copy: %s", timeoutSSE)
	}

	// 4. Routed rebuildAllowlistedChoices normalizes structured `reasoning` object/array.
	choices, hasContent, err := rebuildAllowlistedChoices(
		json.RawMessage(`[{"index":0,"finish_reason":"stop","message":{"role":"assistant","reasoning":{"summary":[{"summary_text":"stepA"},{"text":"stepB"}]},"content":""}}]`),
		false,
	)
	if err != nil || !hasContent || len(choices) != 1 || choices[0]["message"].(map[string]any)["reasoning_content"] != "stepAstepB" {
		t.Fatalf("structured reasoning not extracted in rebuildAllowlistedChoices: err=%v hasContent=%v choices=%#v", err, hasContent, choices)
	}

	// 5. Context overflow SSE poisons idlessDedupe, mixed trailing EOF frame on /v1/responses does not settle ok, and strict validation rejects invalid reasoning/thinking/verbosity shapes.
	ctxCalls := 0
	var mode string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		ctxCalls++
		switch mode {
		case "ctx_overflow":
			sse := "data: {\"error\":{\"code\":\"context_exceeds_capacity\",\"message\":\"too long\"}}\n\n"
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream"}}, sse), nil
		case "unterminated_mixed_eof":
			// Mixed choices + error with NO trailing newline before EOF.
			sse := `data: {"choices":[{"delta":{"content":"x"}}],"error":{"message":"boom","code":"error_internal"}}`
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream"}}, sse), nil
		default:
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"id":"c1","object":"chat.completion","created":1,"model":"llama","usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2},"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`), nil
		}
	})}
	h, store, dbPath, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
	}, WithHTTPClient(client))
	key := createAccountAndKey(t, store, cfg, "acct_adv_parity")

	mode = "ctx_overflow"
	_ = postChat(t, h, key, `{"model":"llama","stream":true,"messages":[{"role":"user","content":"overflow_retry"}]}`, nil)
	_ = postChat(t, h, key, `{"model":"llama","stream":true,"messages":[{"role":"user","content":"overflow_retry"}]}`, nil)
	if ctxCalls != 2 {
		t.Fatalf("context_exceeds_capacity stream should poison idlessDedupe (calls=%d want 2)", ctxCalls)
	}

	mode = "unterminated_mixed_eof"
	rMixed := postResponses(t, h, key, `{"model":"llama","store":false,"stream":true,"input":"mixed_eof"}`, nil)
	if !strings.Contains(rMixed.Body.String(), "response.failed") {
		t.Fatalf("expected response.failed for unterminated mixed EOF frame, got: %s", rMixed.Body.String())
	}
	assertNoUsageOutcome(t, dbPath, "acct_adv_parity", "ok")

	mode = "normal"
	for _, bad := range []struct {
		ep   string
		body string
	}{
		{"responses", `{"model":"llama","store":false,"reasoning":"high","input":"hi"}`},
		{"responses", `{"model":"llama","store":false,"reasoning":{"effort":"ultra"},"input":"hi"}`},
		{"responses", `{"model":"llama","store":false,"reasoning":{"summary":123},"input":"hi"}`},
		{"responses", `{"model":"llama","store":false,"text":{"unknown":1},"input":"hi"}`},
		{"responses", `{"model":"llama","store":false,"text":{"verbosity":123},"input":"hi"}`},
		{"messages", `{"model":"claude","max_tokens":16,"thinking":{"type":"enabled","budget_tokens":-5},"messages":[{"role":"user","content":"hi"}]}`},
		{"messages", `{"model":"claude","max_tokens":16,"thinking":{"type":"disabled","budget_tokens":1024},"messages":[{"role":"user","content":"hi"}]}`},
		{"messages", `{"model":"claude","max_tokens":16,"thinking":{"type":"enabled","display":123},"messages":[{"role":"user","content":"hi"}]}`},
		{"messages", `{"model":"claude","max_tokens":16,"thinking":{"type":"enabled","budget_tokens":20000},"output_config":{"effort":"low"},"messages":[{"role":"user","content":"hi"}]}`},
	} {
		var rec *httptest.ResponseRecorder
		if bad.ep == "responses" {
			rec = postResponses(t, h, key, bad.body, nil)
		} else {
			rec = postAnthropicMessages(t, h, key, bad.body, nil)
		}
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s invalid payload %s returned status=%d want 400 body=%s", bad.ep, bad.body, rec.Code, rec.Body.String())
		}
	}
}
