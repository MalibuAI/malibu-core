package router

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func TestScrubRoutedUpstreamErrorWithBody(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		wantStatus int
		wantType   string
		wantCode   string
		wantMsg    string
	}{
		{
			name:       "400 context_length_exceeded canonical prefix strips extra prose",
			status:     http.StatusBadRequest,
			body:       `{"error":{"message":"This model's maximum context length is 1000000 tokens. Your request has about 1050000 tokens. Reduce the length of the messages.","type":"invalid_request_error","param":"messages","code":"context_length_exceeded"}}`,
			wantStatus: http.StatusBadRequest,
			wantType:   "invalid_request_error",
			wantCode:   "context_length_exceeded",
			wantMsg:    "This model's maximum context length is 1000000 tokens.",
		},
		{
			name:       "413 context_exceeds_capacity normalized to 400 context_length_exceeded",
			status:     http.StatusRequestEntityTooLarge,
			body:       `{"error":{"message":"This model's maximum context length is 128000 tokens.","code":"context_exceeds_capacity"}}`,
			wantStatus: http.StatusBadRequest,
			wantType:   "invalid_request_error",
			wantCode:   "context_length_exceeded",
			wantMsg:    "This model's maximum context length is 128000 tokens.",
		},
		{
			name:       "unrecognized message with context_length_exceeded uses safe generic message",
			status:     http.StatusBadRequest,
			body:       `{"error":{"message":"internal upstream detail leaked secret","code":"context_length_exceeded"}}`,
			wantStatus: http.StatusBadRequest,
			wantType:   "invalid_request_error",
			wantCode:   "context_length_exceeded",
			wantMsg:    "Request exceeds the model's maximum context length.",
		},
		{
			name:       "overflowing integer uses safe generic message",
			status:     http.StatusBadRequest,
			body:       `{"error":{"message":"This model's maximum context length is 99999999999999999999 tokens.","code":"context_length_exceeded"}}`,
			wantStatus: http.StatusBadRequest,
			wantType:   "invalid_request_error",
			wantCode:   "context_length_exceeded",
			wantMsg:    "Request exceeds the model's maximum context length.",
		},
		{
			name:       "zero token limit uses safe generic message",
			status:     http.StatusBadRequest,
			body:       `{"error":{"message":"This model's maximum context length is 0 tokens.","code":"context_length_exceeded"}}`,
			wantStatus: http.StatusBadRequest,
			wantType:   "invalid_request_error",
			wantCode:   "context_length_exceeded",
			wantMsg:    "Request exceeds the model's maximum context length.",
		},
		{
			name:       "non-400/413 status 422 is not rewritten to context_length_exceeded",
			status:     http.StatusUnprocessableEntity,
			body:       `{"error":{"message":"This model's maximum context length is 128000 tokens.","code":"context_length_exceeded"}}`,
			wantStatus: http.StatusUnprocessableEntity,
			wantType:   "invalid_request_error",
			wantCode:   "routed_backend_error",
			wantMsg:    "Invalid request. Please check your parameters and try again.",
		},
		{
			name:       "non-400/413 status 500 is scrubbed to 502",
			status:     http.StatusInternalServerError,
			body:       `{"error":{"code":"context_length_exceeded"}}`,
			wantStatus: http.StatusBadGateway,
			wantType:   "api_error",
			wantCode:   "routed_backend_unavailable",
			wantMsg:    "Service temporarily unavailable. Please try again shortly.",
		},
		{
			name:       "non-400/413 status 502 is scrubbed to 502",
			status:     http.StatusBadGateway,
			body:       `{"error":{"code":"context_length_exceeded"}}`,
			wantStatus: http.StatusBadGateway,
			wantType:   "api_error",
			wantCode:   "routed_backend_unavailable",
			wantMsg:    "Service temporarily unavailable. Please try again shortly.",
		},
		{
			name:       "non-400/413 status 503 is scrubbed to 502",
			status:     http.StatusServiceUnavailable,
			body:       `{"error":{"code":"context_length_exceeded"}}`,
			wantStatus: http.StatusBadGateway,
			wantType:   "api_error",
			wantCode:   "routed_backend_unavailable",
			wantMsg:    "Service temporarily unavailable. Please try again shortly.",
		},
		{
			name:       "generic 400 stays routed_backend_error",
			status:     http.StatusBadRequest,
			body:       `{"error":{"code":"invalid_request","message":"bad param foo"}}`,
			wantStatus: http.StatusBadRequest,
			wantType:   "invalid_request_error",
			wantCode:   "routed_backend_error",
			wantMsg:    "Invalid request. Please check your parameters and try again.",
		},
		{
			name:       "400 image_input_unsupported normalized to canonical 400 unsupported_media",
			status:     http.StatusBadRequest,
			body:       `{"error":{"code":"image_input_unsupported","message":"secret upstream detail"}}`,
			wantStatus: http.StatusBadRequest,
			wantType:   "invalid_request_error",
			wantCode:   "unsupported_media",
			wantMsg:    "Image input is not supported for this model.",
		},
		{
			name:       "422 image_input_unsupported normalized to canonical 400 unsupported_media",
			status:     http.StatusUnprocessableEntity,
			body:       `{"error":{"code":" image_input_unsupported ","message":"secret upstream detail"}}`,
			wantStatus: http.StatusBadRequest,
			wantType:   "invalid_request_error",
			wantCode:   "unsupported_media",
			wantMsg:    "Image input is not supported for this model.",
		},
		{
			name:       "400 unsupported_media normalized to canonical 400 unsupported_media without raw message",
			status:     http.StatusBadRequest,
			body:       `{"error":{"code":"unsupported_media","message":"secret upstream detail"}}`,
			wantStatus: http.StatusBadRequest,
			wantType:   "invalid_request_error",
			wantCode:   "unsupported_media",
			wantMsg:    "Image input is not supported for this model.",
		},
		{
			name:       "500 image_input_unsupported scrubbed to 502",
			status:     http.StatusInternalServerError,
			body:       `{"error":{"code":"image_input_unsupported","message":"secret upstream detail"}}`,
			wantStatus: http.StatusBadGateway,
			wantType:   "api_error",
			wantCode:   "routed_backend_unavailable",
			wantMsg:    "Service temporarily unavailable. Please try again shortly.",
		},
		{
			name:       "502 image_input_unsupported scrubbed to 502",
			status:     http.StatusBadGateway,
			body:       `{"error":{"code":"image_input_unsupported","message":"secret upstream detail"}}`,
			wantStatus: http.StatusBadGateway,
			wantType:   "api_error",
			wantCode:   "routed_backend_unavailable",
			wantMsg:    "Service temporarily unavailable. Please try again shortly.",
		},
		{
			name:       "503 image_input_unsupported scrubbed to 502",
			status:     http.StatusServiceUnavailable,
			body:       `{"error":{"code":"image_input_unsupported","message":"secret upstream detail"}}`,
			wantStatus: http.StatusBadGateway,
			wantType:   "api_error",
			wantCode:   "routed_backend_unavailable",
			wantMsg:    "Service temporarily unavailable. Please try again shortly.",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st, typ, code, msg := scrubRoutedUpstreamErrorWithBody(tc.status, []byte(tc.body))
			if st != tc.wantStatus || typ != tc.wantType || code != tc.wantCode || msg != tc.wantMsg {
				t.Fatalf("got (%d, %q, %q, %q), want (%d, %q, %q, %q)", st, typ, code, msg, tc.wantStatus, tc.wantType, tc.wantCode, tc.wantMsg)
			}
		})
	}
}

func TestUnlimitedRoutedContextLengthExceededNotMaskedAs503(t *testing.T) {
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"This model's maximum context length is 1000000 tokens. Your request has about 1050000 tokens. Reduce the length of the messages.","type":"invalid_request_error","param":"messages","code":"context_length_exceeded"}}`)
	}))
	defer upstreamSrv.Close()

	var mu sync.Mutex
	var closes []routedBillingCloseRequest
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 0, UnlimitedApplied: true,
			})
		case routedBillingClosePath:
			var req routedBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			closes = append(closes, req)
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"settled": true, "charged_credits": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer coordSrv.Close()

	var srv *Server
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Settlement.JournalRecoveryGraceSeconds = 10
		c.Quotas.AccountConcurrency = 8
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, BaseURL: upstreamSrv.URL, APIKey: "sk-up", TimeoutSeconds: 10,
			MaxConcurrency: 16, PerModelConcurrency: 8, CacheKeySecret: "ctx-len-secret",
			BreakerFailureThreshold: 1, BreakerCooldownSeconds: 30,
			Models: []config.RouterBackendModelConfig{
				{ID: unlimitedTestModel, UpstreamID: unlimitedTestModel, ContextWindow: 1000000, MaxOutputTokens: 4096, BaseURL: upstreamSrv.URL, APIKey: "sk-up"},
			},
		}
	}, func(s *Server) { srv = s })
	key := createAccountAndKey(t, store, cfg, "acct_unl_ctxlen")

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+unlimitedTestModel+`","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s, want 400", rec.Code, rec.Body.String())
	}
	var env struct {
		Error struct {
			Type      string `json:"type"`
			Code      string `json:"code"`
			Message   string `json:"message"`
			Retryable *bool  `json:"retryable"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal error body: %v (%s)", err, rec.Body.String())
	}
	if env.Error.Type != "invalid_request_error" || env.Error.Code != "context_length_exceeded" || env.Error.Retryable == nil || *env.Error.Retryable {
		t.Fatalf("unexpected error envelope: %+v", env.Error)
	}
	if env.Error.Message != "This model's maximum context length is 1000000 tokens." {
		t.Fatalf("unexpected error message: %q", env.Error.Message)
	}
	if srv.routerBackend.breakerOpen(upstreamSrv.URL, srv.now().UTC()) {
		t.Fatal("400 context_length_exceeded must not trip target breaker")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(closes) != 1 || closes[0].SettleReason != "upstream_rejected" || closes[0].PromptTokens != 0 || closes[0].CompletionTokens != 0 {
		t.Fatalf("unexpected closes: %+v", closes)
	}
}

func TestUnlimitedRoutedNonFailover4xxNotMaskedAs503(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		wantStatus int
	}{
		{name: "generic 400", status: http.StatusBadRequest, wantStatus: http.StatusBadRequest},
		{name: "generic 422", status: http.StatusUnprocessableEntity, wantStatus: http.StatusUnprocessableEntity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, `{"error":{"message":"invalid param","code":"bad_param"}}`)
			}))
			defer upstreamSrv.Close()

			coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/poolz":
					writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
				case routedBillingAdmitPath:
					var req routedBillingAdmitRequest
					_ = json.NewDecoder(r.Body).Decode(&req)
					writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
						HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
						Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 0, UnlimitedApplied: true,
					})
				case routedBillingClosePath:
					writeJSON(w, http.StatusOK, map[string]any{"settled": true, "charged_credits": 0})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer coordSrv.Close()

			h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
				c.Coordinator.BuyerURL = coordSrv.URL
				c.Coordinator.OperatorURL = coordSrv.URL
				c.Coordinator.ServiceToken = "svc-tok"
				c.Settlement.JournalRecoveryGraceSeconds = 10
				c.Quotas.AccountConcurrency = 8
				c.RouterBackend = config.RouterBackendConfig{
					Enabled: true, BaseURL: upstreamSrv.URL, APIKey: "sk-up", TimeoutSeconds: 10,
					MaxConcurrency: 16, PerModelConcurrency: 8, CacheKeySecret: "non-failover-4xx-secret",
					Models: []config.RouterBackendModelConfig{
						{ID: unlimitedTestModel, UpstreamID: unlimitedTestModel, ContextWindow: 128000, MaxOutputTokens: 4096, BaseURL: upstreamSrv.URL, APIKey: "sk-up"},
					},
				}
			}, func(*Server) {})
			key := createAccountAndKey(t, store, cfg, "acct_unl_4xx")

			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+unlimitedTestModel+`","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus || !strings.Contains(rec.Body.String(), "routed_backend_error") {
				t.Fatalf("got status=%d body=%s, want %d routed_backend_error", rec.Code, rec.Body.String(), tc.wantStatus)
			}
			if strings.Contains(rec.Body.String(), "unlimited_capacity_unavailable") {
				t.Fatalf("must not mask %d as unlimited_capacity_unavailable: %s", tc.status, rec.Body.String())
			}
		})
	}
}

func TestStandardRoutedCooledThen400NotMaskedAs429(t *testing.T) {
	cooledSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer cooledSrv.Close()

	ctxSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"This model's maximum context length is 200000 tokens. Your request has about 250000 tokens.","code":"context_length_exceeded"}}`)
	}))
	defer ctxSrv.Close()

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 1000,
			})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"settled": true, "charged_credits": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer coordSrv.Close()

	var srv *Server
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Settlement.JournalRecoveryGraceSeconds = 10
		c.Quotas.AccountConcurrency = 8
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, TimeoutSeconds: 10,
			MaxConcurrency: 16, PerModelConcurrency: 8, CacheKeySecret: "cooled-400-secret",
			Models: []config.RouterBackendModelConfig{
				{
					ID: paygTestModel, UpstreamID: paygTestModel, ContextWindow: 200000, MaxOutputTokens: 4096,
					Upstreams: []config.RouterBackendUpstreamConfig{
						{BaseURL: cooledSrv.URL, APIKey: "sk-0", UpstreamID: paygTestModel},
						{BaseURL: ctxSrv.URL, APIKey: "sk-1", UpstreamID: paygTestModel},
					},
				},
			},
		}
	}, func(s *Server) { srv = s })
	srv.routerBackend.recordRateLimit(cooledSrv.URL, time.Now().UTC(), 60*time.Second, false)
	key := createAccountAndKey(t, store, cfg, "acct_std_cooled_400")

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+paygTestModel+`","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "context_length_exceeded") {
		t.Fatalf("got status=%d body=%s, want 400 context_length_exceeded", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "This model's maximum context length is 200000 tokens.") {
		t.Fatalf("expected canonical token limit message, got %s", rec.Body.String())
	}
}

func TestHedgedStream400ContextLengthExceededPreserved(t *testing.T) {
	pSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"This model's maximum context length is 262144 tokens. Extra detail here.","code":"context_length_exceeded"}}`)
	}))
	defer pSrv.Close()

	sSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"This model's maximum context length is 262144 tokens. Extra detail here.","code":"context_length_exceeded"}}`)
	}))
	defer sSrv.Close()

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 1000,
			})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"settled": true, "charged_credits": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Settlement.JournalRecoveryGraceSeconds = 10
		c.Quotas.AccountConcurrency = 8
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, TimeoutSeconds: 10, HedgedRacingDelayMs: 10,
			MaxConcurrency: 16, PerModelConcurrency: 8, CacheKeySecret: "hedged-400-secret",
			Models: []config.RouterBackendModelConfig{
				{
					ID: paygTestModel, UpstreamID: paygTestModel, ContextWindow: 262144, MaxOutputTokens: 4096,
					Upstreams: []config.RouterBackendUpstreamConfig{
						{BaseURL: pSrv.URL, APIKey: "sk-p", UpstreamID: paygTestModel},
						{BaseURL: sSrv.URL, APIKey: "sk-s", UpstreamID: paygTestModel},
					},
				},
			},
		}
	}, func(*Server) {})
	key := createAccountAndKey(t, store, cfg, "acct_hedged_400")

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+paygTestModel+`","stream":true,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "context_length_exceeded") {
		t.Fatalf("got status=%d body=%s, want 400 context_length_exceeded", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "This model's maximum context length is 262144 tokens.") {
		t.Fatalf("expected canonical token limit message, got %s", rec.Body.String())
	}
}

func TestHedgedStream502And400ContextLengthRecords502AndReturns400(t *testing.T) {
	bothArrived := make(chan struct{})
	var arrivals atomic.Int32
	signalArrival := func() {
		if arrivals.Add(1) == 2 {
			close(bothArrived)
		}
		select {
		case <-bothArrived:
		case <-time.After(2 * time.Second):
		}
	}

	pSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		signalArrival()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = io.WriteString(w, `{"error":{"message":"bad gateway"}}`)
	}))
	defer pSrv.Close()

	sSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		signalArrival()
		time.Sleep(15 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"This model's maximum context length is 262144 tokens. Too long.","code":"context_length_exceeded"}}`)
	}))
	defer sSrv.Close()

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 1000,
			})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"settled": true, "charged_credits": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer coordSrv.Close()

	var srv *Server
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Settlement.JournalRecoveryGraceSeconds = 10
		c.Quotas.AccountConcurrency = 8
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, TimeoutSeconds: 10, HedgedRacingDelayMs: 5,
			MaxConcurrency: 16, PerModelConcurrency: 8,
			BreakerFailureThreshold: 1, BreakerCooldownSeconds: 60,
			CacheKeySecret: "hedged-502-400-secret",
			Models: []config.RouterBackendModelConfig{
				{
					ID: paygTestModel, UpstreamID: paygTestModel, ContextWindow: 262144, MaxOutputTokens: 4096,
					Upstreams: []config.RouterBackendUpstreamConfig{
						{BaseURL: pSrv.URL, APIKey: "sk-p", UpstreamID: paygTestModel},
						{BaseURL: sSrv.URL, APIKey: "sk-s", UpstreamID: paygTestModel},
					},
				},
			},
		}
	}, func(s *Server) { srv = s })
	key := createAccountAndKey(t, store, cfg, "acct_hedged_502_400")

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+paygTestModel+`","stream":true,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "context_length_exceeded") {
		t.Fatalf("got status=%d body=%s, want 400 context_length_exceeded", rec.Code, rec.Body.String())
	}
	var env struct {
		Error struct {
			Retryable *bool `json:"retryable"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("unmarshal error body: %v (%s)", err, rec.Body.String())
	}
	if env.Error.Retryable == nil || *env.Error.Retryable {
		t.Fatalf("expected retryable=false, got %+v", env.Error.Retryable)
	}
	now := srv.now().UTC()
	if !srv.routerBackend.breakerOpen(pSrv.URL, now) {
		t.Fatal("expected primary 502 sibling failure to trip primary breaker")
	}
	if srv.routerBackend.breakerOpen(sSrv.URL, now) {
		t.Fatal("secondary 400 context_length_exceeded must not trip secondary breaker")
	}
}

func TestHedgedStreamSSEProbeErrAnd400ContextLengthPreserves400(t *testing.T) {
	bothArrived := make(chan struct{})
	var arrivals atomic.Int32
	signalArrival := func() {
		if arrivals.Add(1) == 2 {
			close(bothArrived)
		}
		select {
		case <-bothArrived:
		case <-time.After(2 * time.Second):
		}
	}

	pSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		signalArrival()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"upstream stream failed\",\"type\":\"server_error\"}}\n\n")
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
	}))
	defer pSrv.Close()

	sSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		signalArrival()
		time.Sleep(15 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"This model's maximum context length is 262144 tokens. Too long.","code":"context_length_exceeded"}}`)
	}))
	defer sSrv.Close()

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 1000,
			})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"settled": true, "charged_credits": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer coordSrv.Close()

	var srv *Server
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Settlement.JournalRecoveryGraceSeconds = 10
		c.Quotas.AccountConcurrency = 8
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, TimeoutSeconds: 10, HedgedRacingDelayMs: 5,
			MaxConcurrency: 16, PerModelConcurrency: 8,
			BreakerFailureThreshold: 1, BreakerCooldownSeconds: 60,
			CacheKeySecret: "hedged-sse-err-400-secret",
			Models: []config.RouterBackendModelConfig{
				{
					ID: paygTestModel, UpstreamID: paygTestModel, ContextWindow: 262144, MaxOutputTokens: 4096,
					Upstreams: []config.RouterBackendUpstreamConfig{
						{BaseURL: pSrv.URL, APIKey: "sk-p", UpstreamID: paygTestModel},
						{BaseURL: sSrv.URL, APIKey: "sk-s", UpstreamID: paygTestModel},
					},
				},
			},
		}
	}, func(s *Server) { srv = s })
	key := createAccountAndKey(t, store, cfg, "acct_hedged_sse_err_400")

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+paygTestModel+`","stream":true,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "context_length_exceeded") {
		t.Fatalf("got status=%d body=%s, want 400 context_length_exceeded", rec.Code, rec.Body.String())
	}
	now := srv.now().UTC()
	if !srv.routerBackend.breakerOpen(pSrv.URL, now) {
		t.Fatal("expected primary SSE probe error sibling failure to trip primary breaker")
	}
	if srv.routerBackend.breakerOpen(sSrv.URL, now) {
		t.Fatal("secondary 400 context_length_exceeded must not trip secondary breaker")
	}
}

func TestHedgedStream429And400ContextLengthRecords429AndReturns400(t *testing.T) {
	bothArrived := make(chan struct{})
	var arrivals atomic.Int32
	signalArrival := func() {
		if arrivals.Add(1) == 2 {
			close(bothArrived)
		}
		select {
		case <-bothArrived:
		case <-time.After(2 * time.Second):
		}
	}

	pSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		signalArrival()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, `{"error":{"message":"rate limited"}}`)
	}))
	defer pSrv.Close()

	sSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		signalArrival()
		time.Sleep(15 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"This model's maximum context length is 262144 tokens. Too long.","code":"context_length_exceeded"}}`)
	}))
	defer sSrv.Close()

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 1000,
			})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"settled": true, "charged_credits": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer coordSrv.Close()

	var srv *Server
	modelCfg := config.RouterBackendModelConfig{
		ID: paygTestModel, UpstreamID: paygTestModel, ContextWindow: 262144, MaxOutputTokens: 4096,
		Upstreams: []config.RouterBackendUpstreamConfig{
			{BaseURL: pSrv.URL, APIKey: "sk-p", UpstreamID: paygTestModel},
			{BaseURL: sSrv.URL, APIKey: "sk-s", UpstreamID: paygTestModel},
		},
	}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Settlement.JournalRecoveryGraceSeconds = 10
		c.Quotas.AccountConcurrency = 8
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, TimeoutSeconds: 10, HedgedRacingDelayMs: 5,
			MaxConcurrency: 16, PerModelConcurrency: 8,
			BreakerFailureThreshold: 1, BreakerCooldownSeconds: 60,
			CacheKeySecret: "hedged-429-400-secret",
			Models:         []config.RouterBackendModelConfig{modelCfg},
		}
	}, func(s *Server) { srv = s })
	key := createAccountAndKey(t, store, cfg, "acct_hedged_429_400")

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+paygTestModel+`","stream":true,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "context_length_exceeded") {
		t.Fatalf("got status=%d body=%s, want 400 context_length_exceeded", rec.Code, rec.Body.String())
	}
	now := srv.now().UTC()
	srv.routerBackend.breakerMu.Lock()
	pState := srv.routerBackend.breakers[pSrv.URL]
	pCooled := pState != nil && now.Before(pState.rateLimitUntil)
	srv.routerBackend.breakerMu.Unlock()
	if !pCooled {
		t.Fatalf("expected primary 429 rateLimitUntil after now, got %+v", pState)
	}
	if srv.routerBackend.breakerOpen(sSrv.URL, now) {
		t.Fatal("secondary 400 context_length_exceeded must not trip secondary breaker")
	}
}

func TestHedgedStream422And400ContextLengthPrefersContextLength(t *testing.T) {
	bothArrived := make(chan struct{})
	var arrivals atomic.Int32
	signalArrival := func() {
		if arrivals.Add(1) == 2 {
			close(bothArrived)
		}
		select {
		case <-bothArrived:
		case <-time.After(2 * time.Second):
		}
	}

	pSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		signalArrival()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = io.WriteString(w, `{"error":{"message":"unprocessable"}}`)
	}))
	defer pSrv.Close()

	sSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		signalArrival()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"This model's maximum context length is 262144 tokens. Too long.","code":"context_length_exceeded"}}`)
	}))
	defer sSrv.Close()

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 1000,
			})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"settled": true, "charged_credits": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Settlement.JournalRecoveryGraceSeconds = 10
		c.Quotas.AccountConcurrency = 8
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, TimeoutSeconds: 10, HedgedRacingDelayMs: 5,
			MaxConcurrency: 16, PerModelConcurrency: 8,
			CacheKeySecret: "hedged-422-400-secret",
			Models: []config.RouterBackendModelConfig{
				{
					ID: paygTestModel, UpstreamID: paygTestModel, ContextWindow: 262144, MaxOutputTokens: 4096,
					Upstreams: []config.RouterBackendUpstreamConfig{
						{BaseURL: pSrv.URL, APIKey: "sk-p", UpstreamID: paygTestModel},
						{BaseURL: sSrv.URL, APIKey: "sk-s", UpstreamID: paygTestModel},
					},
				},
			},
		}
	}, func(*Server) {})
	key := createAccountAndKey(t, store, cfg, "acct_hedged_422_400")

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+paygTestModel+`","stream":true,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "context_length_exceeded") {
		t.Fatalf("got status=%d body=%s, want 400 context_length_exceeded", rec.Code, rec.Body.String())
	}
}

func TestRouted400WithUnlimitedCapacityCodeStays400(t *testing.T) {
	for _, unlimited := range []bool{false, true} {
		name := "standard"
		if unlimited {
			name = "unlimited"
		}
		t.Run(name, func(t *testing.T) {
			upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"code":"unlimited_capacity_unavailable","message":"spoofed"}}`)
			}))
			defer upstreamSrv.Close()

			coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/poolz":
					writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
				case routedBillingAdmitPath:
					var req routedBillingAdmitRequest
					_ = json.NewDecoder(r.Body).Decode(&req)
					bound := int64(1000)
					if unlimited {
						bound = 0
					}
					writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
						HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
						Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: bound, UnlimitedApplied: unlimited,
					})
				case routedBillingClosePath:
					writeJSON(w, http.StatusOK, map[string]any{"settled": true, "charged_credits": 0})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer coordSrv.Close()

			model := paygTestModel
			if unlimited {
				model = unlimitedTestModel
			}
			h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
				c.Coordinator.BuyerURL = coordSrv.URL
				c.Coordinator.OperatorURL = coordSrv.URL
				c.Coordinator.ServiceToken = "svc-tok"
				c.Settlement.JournalRecoveryGraceSeconds = 10
				c.Quotas.AccountConcurrency = 8
				c.RouterBackend = config.RouterBackendConfig{
					Enabled: true, BaseURL: upstreamSrv.URL, APIKey: "sk-up", TimeoutSeconds: 10,
					MaxConcurrency: 16, PerModelConcurrency: 8, CacheKeySecret: "spoofed-400-secret",
					Models: []config.RouterBackendModelConfig{
						{ID: model, UpstreamID: model, ContextWindow: 128000, MaxOutputTokens: 4096, BaseURL: upstreamSrv.URL, APIKey: "sk-up"},
					},
				}
			}, func(*Server) {})
			key := createAccountAndKey(t, store, cfg, "acct_spoofed_400_"+name)

			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "routed_backend_error") {
				t.Fatalf("got status=%d body=%s, want 400 routed_backend_error", rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "unlimited_capacity_unavailable") {
				t.Fatalf("must not treat 400 as unlimited_capacity_unavailable: %s", rec.Body.String())
			}
		})
	}
}

func TestAllowWSFailoverDoesNotSpill400ContextLengthExceeded(t *testing.T) {
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"This model's maximum context length is 128000 tokens. Too long.","code":"context_length_exceeded"}}`)
	}))
	defer upstreamSrv.Close()

	var wsDispatched atomic.Int32
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case "/v1/chat/completions":
			wsDispatched.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 1000,
			})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"settled": true, "charged_credits": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Settlement.JournalRecoveryGraceSeconds = 10
		c.Quotas.AccountConcurrency = 8
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, BaseURL: upstreamSrv.URL, APIKey: "sk-up", TimeoutSeconds: 10,
			MaxConcurrency: 16, PerModelConcurrency: 8, CacheKeySecret: "spillover-400-secret",
			Models: []config.RouterBackendModelConfig{
				{ID: paygTestModel, UpstreamID: paygTestModel, ContextWindow: 128000, MaxOutputTokens: 4096, AllowSpillover: true, BaseURL: upstreamSrv.URL, APIKey: "sk-up"},
			},
		}
	}, func(*Server) {})
	key := createAccountAndKey(t, store, cfg, "acct_spill_400")

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+paygTestModel+`","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if got := wsDispatched.Load(); got != 0 {
		t.Fatalf("expected 0 WS dispatches on deterministic 400, got %d", got)
	}
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "context_length_exceeded") {
		t.Fatalf("got status=%d body=%s, want 400 context_length_exceeded", rec.Code, rec.Body.String())
	}
}

func TestUnlimited503CapacityUnavailableStillReturns503(t *testing.T) {
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"code":"unlimited_capacity_unavailable","message":"Unlimited plan capacity is temporarily unavailable"}}`)
	}))
	defer upstreamSrv.Close()

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 0, UnlimitedApplied: true,
			})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"settled": true, "charged_credits": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer coordSrv.Close()

	var srv *Server
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Settlement.JournalRecoveryGraceSeconds = 10
		c.Quotas.AccountConcurrency = 8
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, BaseURL: upstreamSrv.URL, APIKey: "sk-up", TimeoutSeconds: 10,
			MaxConcurrency: 16, PerModelConcurrency: 8, BreakerFailureThreshold: 1, BreakerCooldownSeconds: 60,
			CacheKeySecret: "unlimited-503-secret",
			Models: []config.RouterBackendModelConfig{
				{ID: unlimitedTestModel, UpstreamID: unlimitedTestModel, ContextWindow: 128000, MaxOutputTokens: 4096, BaseURL: upstreamSrv.URL, APIKey: "sk-up"},
			},
		}
	}, func(s *Server) { srv = s })
	key := createAccountAndKey(t, store, cfg, "acct_unlimited_503")

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+unlimitedTestModel+`","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "unlimited_capacity_unavailable") {
		t.Fatalf("got status=%d body=%s, want 503 unlimited_capacity_unavailable", rec.Code, rec.Body.String())
	}
	if srv.routerBackend.breakerOpen(upstreamSrv.URL, srv.now().UTC()) {
		t.Fatal("genuine unlimited_capacity_unavailable 503 must not trip target breaker")
	}
}

func TestRoutedImageInputUnsupportedSanitizedE2E(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		freeAccess bool
	}{
		{name: "paid 400", status: http.StatusBadRequest},
		{name: "paid 422", status: http.StatusUnprocessableEntity},
		{name: "free 400", status: http.StatusBadRequest, freeAccess: true},
		{name: "free 422", status: http.StatusUnprocessableEntity, freeAccess: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, `{"error":{"code":"image_input_unsupported","message":"secret upstream detail","retryable":true}}`)
			}))
			defer upstreamSrv.Close()

			var mu sync.Mutex
			var closes []routedBillingCloseRequest
			coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/poolz":
					writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
				case routedBillingAdmitPath:
					var req routedBillingAdmitRequest
					_ = json.NewDecoder(r.Body).Decode(&req)
					bound := int64(500)
					if req.FreeAccess {
						bound = 0
					}
					writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
						HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
						Model: req.Model, Funding: "prepaid", Day: req.Day,
						BoundCredits: bound, FreeAccessApplied: req.FreeAccess,
					})
				case routedBillingClosePath:
					var req routedBillingCloseRequest
					_ = json.NewDecoder(r.Body).Decode(&req)
					mu.Lock()
					closes = append(closes, req)
					mu.Unlock()
					writeJSON(w, http.StatusOK, map[string]any{"settled": true, "gross_credits": 0})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer coordSrv.Close()

			modelID := paygTestModel
			var srv *Server
			h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
				c.Coordinator.BuyerURL = coordSrv.URL
				c.Coordinator.OperatorURL = coordSrv.URL
				c.Coordinator.ServiceToken = "svc-tok"
				c.Settlement.JournalRecoveryGraceSeconds = 10
				c.Quotas.AccountConcurrency = 8
				c.RouterBackend = config.RouterBackendConfig{
					Enabled: true, BaseURL: upstreamSrv.URL + "/_relay/or", APIKey: "sk-up", TimeoutSeconds: 10,
					MaxConcurrency: 16, PerModelConcurrency: 8, BreakerFailureThreshold: 1, BreakerCooldownSeconds: 60,
					CacheKeySecret: "img-unsupported-secret",
					Models: []config.RouterBackendModelConfig{{
						ID: paygTestModel, UpstreamID: paygTestModel, ContextWindow: 128000, MaxOutputTokens: 4096,
						Vision: true, BaseURL: upstreamSrv.URL + "/_relay/or", APIKey: "sk-up",
					}},
					FreeAccess: config.RouterBackendFreeAccessConfig{
						Enabled: tc.freeAccess,
						Models: []config.RouterBackendFreeAccessModelConfig{{
							ModelID:     paygTestModel + "-free",
							PaidModelID: paygTestModel,
							UpstreamID:  paygTestModel + "-free",
							MinTier:     config.FreeAccessTierEntryPaid,
						}},
					},
				}
			}, func(s *Server) { srv = s })
			if tc.freeAccess {
				modelID = paygTestModel + "-free"
			}
			key := createAccountAndKey(t, store, cfg, "acct_img_unsupported")

			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+modelID+`","max_tokens":16,"messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}}]}]}`))
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "secret upstream detail") {
				t.Fatalf("response leaked raw upstream message: %s", rec.Body.String())
			}
			var env struct {
				Error struct {
					Type      string `json:"type"`
					Code      string `json:"code"`
					Message   string `json:"message"`
					Retryable *bool  `json:"retryable"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
				t.Fatalf("decode error envelope: %v; body=%s", err, rec.Body.String())
			}
			if env.Error.Type != "invalid_request_error" || env.Error.Code != "unsupported_media" || env.Error.Message != unsupportedImageInputMessage {
				t.Fatalf("unexpected error envelope: %+v", env.Error)
			}
			if env.Error.Retryable == nil || *env.Error.Retryable {
				t.Fatalf("retryable = %v, want false", env.Error.Retryable)
			}
			if srv.routerBackend.breakerOpen(upstreamSrv.URL+"/_relay/or", srv.now().UTC()) {
				t.Fatal("image_input_unsupported must not trip upstream circuit breaker")
			}
			mu.Lock()
			gotCloses := append([]routedBillingCloseRequest(nil), closes...)
			mu.Unlock()
			if len(gotCloses) != 1 {
				t.Fatalf("expected 1 billing close, got %d", len(gotCloses))
			}
			if gotCloses[0].PromptTokens != 0 || gotCloses[0].CompletionTokens != 0 || gotCloses[0].UseBound {
				t.Fatalf("expected zero-charge close, got %+v", gotCloses[0])
			}
		})
	}
}

func TestHedgedStream422ImageInputUnsupportedPrefersUnsupportedMedia(t *testing.T) {
	for _, tc := range []struct {
		name              string
		primaryStatus     int
		primaryBody       string
		wantPrimaryBroken bool
	}{
		{
			name:              "generic 422 primary vs 422 image_input_unsupported secondary",
			primaryStatus:     http.StatusUnprocessableEntity,
			primaryBody:       `{"error":{"message":"generic unprocessable"}}`,
			wantPrimaryBroken: false,
		},
		{
			name:              "502 primary vs 422 image_input_unsupported secondary preserves breaker strike",
			primaryStatus:     http.StatusBadGateway,
			primaryBody:       `{"error":{"message":"upstream boom"}}`,
			wantPrimaryBroken: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bothArrived := make(chan struct{})
			var arrivals atomic.Int32
			signalArrival := func() {
				if arrivals.Add(1) == 2 {
					close(bothArrived)
				}
				select {
				case <-bothArrived:
				case <-time.After(2 * time.Second):
				}
			}

			pSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				signalArrival()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.primaryStatus)
				_, _ = io.WriteString(w, tc.primaryBody)
			}))
			defer pSrv.Close()

			sSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				signalArrival()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = io.WriteString(w, `{"error":{"code":"image_input_unsupported","message":"secret upstream detail","retryable":true}}`)
			}))
			defer sSrv.Close()

			var mu sync.Mutex
			var closes []routedBillingCloseRequest
			coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/poolz":
					writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
				case routedBillingAdmitPath:
					var req routedBillingAdmitRequest
					_ = json.NewDecoder(r.Body).Decode(&req)
					writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
						HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
						Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 1000,
					})
				case routedBillingClosePath:
					var req routedBillingCloseRequest
					_ = json.NewDecoder(r.Body).Decode(&req)
					mu.Lock()
					closes = append(closes, req)
					mu.Unlock()
					writeJSON(w, http.StatusOK, map[string]any{"settled": true, "charged_credits": 0})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer coordSrv.Close()

			var srv *Server
			h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
				c.Coordinator.BuyerURL = coordSrv.URL
				c.Coordinator.OperatorURL = coordSrv.URL
				c.Coordinator.ServiceToken = "svc-tok"
				c.Settlement.JournalRecoveryGraceSeconds = 10
				c.Quotas.AccountConcurrency = 8
				c.RouterBackend = config.RouterBackendConfig{
					Enabled: true, TimeoutSeconds: 10, HedgedRacingDelayMs: 5,
					MaxConcurrency: 16, PerModelConcurrency: 8, BreakerFailureThreshold: 1, BreakerCooldownSeconds: 60,
					CacheKeySecret: "hedged-422-img-secret",
					Models: []config.RouterBackendModelConfig{{
						ID: paygTestModel, UpstreamID: paygTestModel, ContextWindow: 262144, MaxOutputTokens: 4096,
						Vision: true,
						Upstreams: []config.RouterBackendUpstreamConfig{
							{BaseURL: pSrv.URL, APIKey: "sk-p", UpstreamID: paygTestModel},
							{BaseURL: sSrv.URL, APIKey: "sk-s", UpstreamID: paygTestModel},
						},
					}},
				}
			}, func(s *Server) { srv = s })
			// The first 422 cancels the other leg. Both answers must arrive
			// whichever is first, so the legs ignore that cancel here.
			var answers atomic.Int32
			client := srv.routerBackend.clientForAttempt(defaultRoutedUpstreamHeaderTimer, true)
			base := client.Transport
			client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				resp, err := base.RoundTrip(r.WithContext(context.WithoutCancel(r.Context())))
				if err == nil {
					answers.Add(1)
				}
				return resp, err
			})
			key := createAccountAndKey(t, store, cfg, "acct_hedged_422_img")

			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+paygTestModel+`","stream":true,"max_tokens":16,"messages":[{"role":"user","content":[{"type":"text","text":"hi"},{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}}]}]}`))
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if n := answers.Load(); n != 2 {
				t.Fatalf("%d upstream answers, want 2", n)
			}
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "secret upstream detail") {
				t.Fatalf("response leaked raw upstream message: %s", rec.Body.String())
			}
			var env struct {
				Error struct {
					Type      string `json:"type"`
					Code      string `json:"code"`
					Message   string `json:"message"`
					Retryable *bool  `json:"retryable"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
				t.Fatalf("decode error envelope: %v; body=%s", err, rec.Body.String())
			}
			if env.Error.Type != "invalid_request_error" || env.Error.Code != "unsupported_media" || env.Error.Message != unsupportedImageInputMessage {
				t.Fatalf("unexpected error envelope: %+v", env.Error)
			}
			if env.Error.Retryable == nil || *env.Error.Retryable {
				t.Fatalf("retryable = %v, want false", env.Error.Retryable)
			}
			if srv.routerBackend.breakerOpen(sSrv.URL, srv.now().UTC()) {
				t.Fatal("secondary 422 image_input_unsupported must not trip secondary breaker")
			}
			if gotBroken := srv.routerBackend.breakerOpen(pSrv.URL, srv.now().UTC()); gotBroken != tc.wantPrimaryBroken {
				t.Fatalf("primary breakerOpen = %v, want %v", gotBroken, tc.wantPrimaryBroken)
			}
			mu.Lock()
			gotCloses := append([]routedBillingCloseRequest(nil), closes...)
			mu.Unlock()
			if len(gotCloses) != 1 || gotCloses[0].PromptTokens != 0 || gotCloses[0].CompletionTokens != 0 || gotCloses[0].UseBound {
				t.Fatalf("expected single zero-charge close, got %+v", gotCloses)
			}
		})
	}
}
