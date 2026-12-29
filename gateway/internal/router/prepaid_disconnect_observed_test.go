package router

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func newPrepaidDisconnectTestHarness(t *testing.T, admitMutator func(*routedBillingAdmitResponse), upstreamHandler func(http.ResponseWriter, *http.Request)) (http.Handler, string, func() []routedBillingCloseRequest) {
	t.Helper()
	var mu sync.Mutex
	var closed []routedBillingCloseRequest
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			resp := routedBillingAdmitResponse{
				HoldID:                    "hold-" + req.RequestID,
				AccountID:                 req.AccountID,
				RequestID:                 req.RequestID,
				Model:                     req.Model,
				Funding:                   "prepaid",
				Day:                       req.Day,
				MaxOutputTokens:           req.MaxOutputTokensBound,
				BoundCredits:              100_000,
				PromptRatePerMtok:         1_000_000,
				PromptCacheHitRatePerMtok: 100_000,
				CompletionRateMtok:        2_000_000,
				GlobalMultiplierPPM:       1_000_000,
			}
			if admitMutator != nil {
				admitMutator(&resp)
			}
			writeJSON(w, http.StatusOK, resp)
		case routedBillingClosePath:
			var req routedBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			closed = append(closed, req)
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"settled": true, "gross_credits": 100})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(coordSrv.Close)

	upstreamSrv := httptest.NewServer(http.HandlerFunc(upstreamHandler))
	t.Cleanup(upstreamSrv.Close)

	models := []config.RouterBackendModelConfig{
		{
			ID:              unlimitedTestModel,
			UpstreamID:      unlimitedTestModel,
			ContextWindow:   128000,
			MaxOutputTokens: 65536,
			Reasoning:       true,
			Tools:           true,
			BaseURL:         upstreamSrv.URL,
			APIKey:          "sk-up",
		},
	}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Settlement.JournalRecoveryGraceSeconds = 10
		c.Quotas.AccountConcurrency = 4
		c.RouterBackend = config.RouterBackendConfig{
			Enabled:                 true,
			BaseURL:                 upstreamSrv.URL,
			APIKey:                  "sk-up",
			TimeoutSeconds:          10,
			MaxConcurrency:          16,
			PerModelConcurrency:     8,
			CacheKeySecret:          "prepaid-disc-secret",
			BreakerFailureThreshold: 2,
			BreakerCooldownSeconds:  30,
			Models:                  models,
		}
	}, func(*Server) {})
	key := createAccountAndKey(t, store, cfg, "acct_prepaid_disc")
	getClosed := func() []routedBillingCloseRequest {
		mu.Lock()
		defer mu.Unlock()
		out := make([]routedBillingCloseRequest, len(closed))
		copy(out, closed)
		return out
	}
	return h, key, getClosed
}

func TestPrepaidDisconnectObservedClose(t *testing.T) {
	t.Run("streaming_disconnect_with_content_reasoning_and_tool_calls", func(t *testing.T) {
		h, key, getClosed := newPrepaidDisconnectTestHarness(t, nil, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"reasoning_content\":\"thinking step by step\",\"thinking_blocks\":[{\"type\":\"thinking\",\"thinking\":\"deep thought\"}],\"content\":\"hello world\",\"tool_calls\":[{\"index\":0,\"id\":\"call_1\",\"type\":\"function\",\"function\":{\"name\":\"lookup\",\"arguments\":\"{\\\"q\\\":\\\"abc\\\"}\"}}]}}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		})
		body := `{"model":"` + unlimitedTestModel + `","stream":true,"max_tokens":65536,"messages":[{"role":"user","content":"use a tool and explain"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		// Fail write on [DONE] after delivering the partial chunk.
		rec := &failOnDoneWriter{ResponseRecorder: httptest.NewRecorder(), failOnDone: true}
		h.ServeHTTP(rec, req)

		closed := getClosed()
		if len(closed) != 1 {
			t.Fatalf("expected 1 close, got %d", len(closed))
		}
		cl := closed[0]
		if !cl.UseBound || !cl.UseBoundObserved || cl.SettleReason != "client_disconnect_without_usage" {
			t.Fatalf("got %+v, want UseBound=true UseBoundObserved=true reason=client_disconnect_without_usage", cl)
		}
		if cl.CachedPromptTokens != 0 {
			t.Fatalf("CachedPromptTokens=%d, want 0", cl.CachedPromptTokens)
		}
		// Must cover content + reasoning + thinking + tool calls (> content alone = 4) and stay << 65536.
		if cl.PromptTokens <= 0 || cl.CompletionTokens <= 15 || cl.CompletionTokens >= 1000 {
			t.Fatalf("unexpected token estimates: prompt=%d comp=%d", cl.PromptTokens, cl.CompletionTokens)
		}
	})

	t.Run("disconnect_after_dispatch_sends_prompt_only_observed", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		started := make(chan struct{})
		release := make(chan struct{})
		h, key, getClosed := newPrepaidDisconnectTestHarness(t, nil, func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-release
		})
		body := `{"model":"` + unlimitedTestModel + `","stream":true,"max_tokens":65536,"messages":[{"role":"user","content":"hello prompt"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.ServeHTTP(httptest.NewRecorder(), req)
		}()
		<-started
		cancel()
		<-done
		close(release)

		closed := getClosed()
		if len(closed) != 1 {
			t.Fatalf("expected 1 close, got %d", len(closed))
		}
		cl := closed[0]
		if !cl.UseBound || !cl.UseBoundObserved || cl.SettleReason != "client_disconnect_after_dispatch" {
			t.Fatalf("got %+v, want UseBound=true UseBoundObserved=true reason=client_disconnect_after_dispatch", cl)
		}
		if cl.PromptTokens <= 0 || cl.CachedPromptTokens != 0 || cl.CompletionTokens != 0 {
			t.Fatalf("got prompt=%d cached=%d comp=%d, want >0/0/0", cl.PromptTokens, cl.CachedPromptTokens, cl.CompletionTokens)
		}
	})

	t.Run("cache_heavy_prompt_disconnect_forces_zero_cached", func(t *testing.T) {
		h, key, getClosed := newPrepaidDisconnectTestHarness(t, func(r *routedBillingAdmitResponse) {
			r.PromptCacheHitRatePerMtok = 50_000
		}, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		})
		bigSys := strings.Repeat("cached prefix text ", 200)
		body := `{"model":"` + unlimitedTestModel + `","stream":true,"max_tokens":4096,"messages":[{"role":"system","content":"` + bigSys + `"},{"role":"user","content":"ping"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(&failOnDoneWriter{ResponseRecorder: httptest.NewRecorder(), failOnDone: true}, req)

		closed := getClosed()
		if len(closed) != 1 {
			t.Fatalf("expected 1 close, got %d", len(closed))
		}
		if !closed[0].UseBoundObserved || closed[0].CachedPromptTokens != 0 || closed[0].PromptTokens <= 0 {
			t.Fatalf("unexpected cache-heavy close: %+v", closed[0])
		}
	})

	t.Run("allowance_and_completed_without_usage_stay_unobserved", func(t *testing.T) {
		// Allowance disconnect: UseBoundObserved must stay false.
		hAllow, keyAllow, getClosedAllow := newPrepaidDisconnectTestHarness(t, func(r *routedBillingAdmitResponse) {
			r.Funding = "allowance"
		}, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+unlimitedTestModel+`","stream":true,"max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+keyAllow)
		req.Header.Set("Content-Type", "application/json")
		hAllow.ServeHTTP(&failOnDoneWriter{ResponseRecorder: httptest.NewRecorder(), failOnDone: true}, req)

		closedAllow := getClosedAllow()
		if len(closedAllow) != 1 || !closedAllow[0].UseBound || closedAllow[0].UseBoundObserved {
			t.Fatalf("allowance disconnect must stay unobserved: %+v", closedAllow)
		}

		// Free-access disconnect: UseBoundObserved must stay false.
		var freeMu sync.Mutex
		var freeCloses []routedBillingCloseRequest
		freeCoord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/poolz":
				writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
			case routedBillingAdmitPath:
				var req routedBillingAdmitRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
					HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
					Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 0, FreeAccessApplied: true,
				})
			case routedBillingClosePath:
				var req routedBillingCloseRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				freeMu.Lock()
				freeCloses = append(freeCloses, req)
				freeMu.Unlock()
				writeJSON(w, http.StatusOK, map[string]any{"settled": true, "gross_credits": 0})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(freeCoord.Close)
		freeRelay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		t.Cleanup(freeRelay.Close)
		freeRelayURL := freeRelay.URL + "/_relay/text"
		hFree, storeFree, _, cfgFree := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
			c.Coordinator.BuyerURL = freeCoord.URL
			c.Coordinator.OperatorURL = freeCoord.URL
			c.Coordinator.ServiceToken = "svc-tok"
			c.Settlement.JournalRecoveryGraceSeconds = 10
			c.Quotas.AccountConcurrency = 8
			c.RouterBackend = config.RouterBackendConfig{
				Enabled: true, BaseURL: freeRelay.URL, APIKey: "sk-up", TimeoutSeconds: 10,
				MaxConcurrency: 16, PerModelConcurrency: 8, CacheKeySecret: "free-disc-secret",
				BreakerFailureThreshold: 2, BreakerCooldownSeconds: 30,
				Models: []config.RouterBackendModelConfig{{
					ID: freeTestPaidModel, UpstreamID: freeTestPaidUpstream, ContextWindow: 128000, MaxOutputTokens: 4096, APIKey: "sk-up",
					Upstreams: []config.RouterBackendUpstreamConfig{{BaseURL: freeRelayURL, UpstreamID: freeTestPaidUpstream}},
				}},
				FreeAccess: config.RouterBackendFreeAccessConfig{Enabled: true},
			}
		}, func(*Server) {})
		keyFree := createAccountAndKey(t, storeFree, cfgFree, "acct_free_disc")
		reqFree := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+freeTestModel+`","stream":true,"max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`))
		reqFree.Header.Set("Authorization", "Bearer "+keyFree)
		reqFree.Header.Set("Content-Type", "application/json")
		hFree.ServeHTTP(&failOnDoneWriter{ResponseRecorder: httptest.NewRecorder(), failOnDone: true}, reqFree)

		freeMu.Lock()
		closedFree := append([]routedBillingCloseRequest(nil), freeCloses...)
		freeMu.Unlock()
		if len(closedFree) != 1 || !closedFree[0].UseBound || closedFree[0].UseBoundObserved {
			t.Fatalf("free-access disconnect must stay unobserved: %+v", closedFree)
		}

		// Prepaid completed_without_usage: UseBoundObserved must stay false.
		hComp, keyComp, getClosedComp := newPrepaidDisconnectTestHarness(t, nil, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`)
		})
		req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+unlimitedTestModel+`","stream":false,"max_tokens":1024,"messages":[{"role":"user","content":"hi"}]}`))
		req2.Header.Set("Authorization", "Bearer "+keyComp)
		req2.Header.Set("Content-Type", "application/json")
		hComp.ServeHTTP(httptest.NewRecorder(), req2)

		closedComp := getClosedComp()
		if len(closedComp) != 1 || !closedComp[0].UseBound || closedComp[0].UseBoundObserved || closedComp[0].SettleReason != "completed_without_usage" {
			t.Fatalf("prepaid completed_without_usage must stay unobserved: %+v", closedComp)
		}
	})

	t.Run("seller_close_attribution_mirrors_observed_and_fail_closed", func(t *testing.T) {
		sv := &sellerServed{
			attributable:            true,
			recordedOfferID:         "offer-1",
			recordedSellerAccountID: "acct-seller",
			recordedPayoutAddress:   "0x1111111111111111111111111111111111111111",
		}
		sv.lease.Offer.CostMultiplierBps = 8000
		admit := routedBillingAdmitResponse{
			BoundCredits:              100_000,
			PromptRatePerMtok:         1_000_000,
			PromptCacheHitRatePerMtok: 100_000,
			CompletionRateMtok:        2_000_000,
			GlobalMultiplierPPM:       1_000_000,
		}
		reqObs := routedBillingCloseRequest{
			PromptTokens: 1_000, CachedPromptTokens: 900, CompletionTokens: 50,
			UseBound: true, UseBoundObserved: true, SettleReason: "client_disconnect_without_usage",
		}
		sellerCloseAttribution(&reqObs, sv, admit, 50_000, 50_000)
		// Uncached gross = 1000*1 + 50*2 = 1100 (NOT 100000 bound).
		wantObs := sv.lease.Offer.SellerEarnedCredits(1_100)
		if reqObs.SellerEarnedCredits != wantObs || reqObs.SellerEarnedCredits >= sv.lease.Offer.SellerEarnedCredits(100_000) {
			t.Fatalf("observed seller quote = %d, want %d (< bound quote)", reqObs.SellerEarnedCredits, wantObs)
		}

		reqZero := routedBillingCloseRequest{
			PromptTokens: 0, CompletionTokens: 0,
			UseBound: true, UseBoundObserved: true, SettleReason: "client_disconnect_without_usage",
		}
		sellerCloseAttribution(&reqZero, sv, admit, 50_000, 50_000)
		wantZero := sv.lease.Offer.SellerEarnedCredits(100_000)
		if reqZero.SellerEarnedCredits != wantZero {
			t.Fatalf("observed (0,0) seller quote = %d, want fail-closed bound quote %d", reqZero.SellerEarnedCredits, wantZero)
		}
	})

	t.Run("non_streaming_disconnect_fails_closed_unobserved", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		started := make(chan struct{})
		release := make(chan struct{})
		h, key, getClosed := newPrepaidDisconnectTestHarness(t, nil, func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-release
		})
		body := `{"model":"` + unlimitedTestModel + `","stream":false,"max_tokens":65536,"messages":[{"role":"user","content":"hi"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.ServeHTTP(httptest.NewRecorder(), req)
		}()
		<-started
		cancel()
		<-done
		close(release)

		closed := getClosed()
		if len(closed) != 1 || !closed[0].UseBound || closed[0].UseBoundObserved {
			t.Fatalf("non-streaming disconnect must fail closed unobserved, got %+v", closed)
		}
	})

	t.Run("upper_weights_prevent_rare_utf8_and_punct_undercount", func(t *testing.T) {
		punct := strings.Repeat("!", 1000)
		body := []byte(`{"messages":[{"role":"user","content":"` + punct + `"}]}`)
		estPrepaid := routedPromptEstimateForPrepaidDisconnect(body, 10000, config.RouterBackendModelConfig{})
		estUnl := routedPromptEstimateForClose(body, 10000, config.RouterBackendModelConfig{})
		if estPrepaid < 1000 || estPrepaid <= estUnl {
			t.Fatalf("prepaid estimate (%d) must be >= 1000 and exceed unlimited close estimate (%d)", estPrepaid, estUnl)
		}
		probe := routedPreTokenProbeResult{
			bufferedChunks: [][]byte{[]byte(`data: {"choices":[{"delta":{"reasoning_content":"` + punct + `"}}]}`)},
		}
		if got := probeObservedCompTokens(probe, 10000); got < 1000 {
			t.Fatalf("probeObservedCompTokens got %d, want >= 1000", got)
		}
	})
}
