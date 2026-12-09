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
				"messages":  `"code":"upstream_provider_error"`,
			},
		},
		{
			name:  "canonical_provider_error_with_raw_details",
			frame: `{"error":{"type":"api_error","code":"provider_error","message":"dial tcp 10.1.2.3:9000 /opt/server.go:99 sk-secretkey99999","retryable":true}}`,
			wantCodes: map[string]string{
				"responses": `"code":"upstream_provider_error"`,
				"messages":  `"code":"provider_error"`,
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
