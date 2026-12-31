package router

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/flopbridge"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

func testRouterBackendConfig(coordinatorURL, upstreamURL string) func(*config.Config) {
	return func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = coordinatorURL
		cfg.Coordinator.OperatorURL = coordinatorURL
		cfg.Settlement.JournalRecoveryGraceSeconds = 10
		cfg.Features.AnthropicMessagesEnabled = true
		cfg.Features.ResponsesAPIEnabled = true
		cfg.RouterBackend = config.RouterBackendConfig{
			Enabled:                 true,
			BaseURL:                 upstreamURL,
			APIKey:                  "router-secret-key",
			TimeoutSeconds:          10,
			MaxConcurrency:          4,
			PerModelConcurrency:     2,
			CacheKeySecret:          "router-cache-secret",
			BreakerFailureThreshold: 2,
			BreakerCooldownSeconds:  30,
			Models: []config.RouterBackendModelConfig{
				{
					ID:              "deepseek/deepseek-v4.1-flash-uncensored",
					UpstreamID:      "deepseek/deepseek-v4.1-flash-uncensored",
					OwnedBy:         "deepseek",
					MaxOutputTokens: 2048,
					ContextWindow:   131072,
					Reasoning:       true,
					Tools:           true,
					ResponseFormat:  true,
				},
			},
		}
	}
}

func TestRouterBackendModelsMergeAndStatusCoordinatorOnly(t *testing.T) {
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{
				"object": "list",
				"data": []any{
					map[string]any{"id": "qwen/qwen3-8b", "object": "model", "owned_by": "macprovider"},
				},
			})
		case "/internal/routing":
			writeJSON(w, http.StatusOK, map[string]any{"sticky": map[string]any{"enabled": false, "ttl_seconds": 1800}})
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, testRouterBackendConfig(coordSrv.URL, "http://127.0.0.1:1"))
	key := createAccountAndKey(t, store, cfg, "acct-models")

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/models status=%d body=%s", rec.Code, rec.Body.String())
	}
	var modelsBody map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &modelsBody); err != nil {
		t.Fatal(err)
	}
	data, _ := modelsBody["data"].([]any)
	if len(data) != 2 {
		t.Fatalf("expected 2 merged models, got %d (%s)", len(data), rec.Body.String())
	}
	var foundRouted bool
	for _, item := range data {
		m, _ := item.(map[string]any)
		if m["id"] == "deepseek-v4.1-flash-uncensored" && m["routed"] == true {
			foundRouted = true
			if maxOut, _ := m["max_output_tokens"].(float64); int64(maxOut) != 2048 {
				t.Fatalf("routed max_output_tokens=%v, want 2048", m["max_output_tokens"])
			}
		}
	}
	if !foundRouted {
		t.Fatalf("routed model missing from /v1/models: %s", rec.Body.String())
	}
	disc, _ := modelsBody["tier1_disclosure"].(map[string]any)
	if rb, _ := disc["routed_backend"].(map[string]any); rb == nil || rb["plaintext_to_router"] != true || rb["receipts"] != "none" {
		t.Fatalf("missing routed_backend disclosure: %v", disc["routed_backend"])
	}

	// /v1/status stays coordinator-only (does not list router-only models).
	stReq := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	stRec := httptest.NewRecorder()
	h.ServeHTTP(stRec, stReq)
	if stRec.Code != http.StatusOK {
		t.Fatalf("/v1/status status=%d body=%s", stRec.Code, stRec.Body.String())
	}
	if strings.Contains(stRec.Body.String(), "deepseek-v4.1-flash-uncensored") {
		t.Fatalf("/v1/status must stay coordinator-only: %s", stRec.Body.String())
	}
}

func TestRouterBackendRefusalsAndFailClosedBilling(t *testing.T) {
	var upstreamHits atomic.Int32
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		http.Error(w, "should not be called", http.StatusInternalServerError)
	}))
	defer upstreamSrv.Close()

	var admitStatus atomic.Int32
	var admitCode atomic.Value
	var admitKeyID atomic.Value
	admitStatus.Store(http.StatusNotFound)
	admitCode.Store("not_found")
	admitKeyID.Store("")

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/routed-billing/admit":
			var admit routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&admit)
			admitKeyID.Store(admit.KeyID)
			st := int(admitStatus.Load())
			code, _ := admitCode.Load().(string)
			writeJSON(w, st, map[string]any{"error": map[string]string{"type": "error", "code": code, "message": code}})
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coordSrv.URL, upstreamSrv.URL)(c)
		c.Auth.WholesaleAccountIDs = []string{"acct-wholesale"}
	})
	normalKey := createAccountAndKey(t, store, cfg, "acct-normal")
	wholesaleKey := createAccountAndKey(t, store, cfg, "acct-wholesale")
	demoMgr := auth.NewDemoManager(cfg.Auth.Demo.SigningSecret)
	demoTok, _, err := demoMgr.Issue("192.0.2.10", fixedNow(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	routedReq := func(path, bearer, demo, privacy string) *httptest.ResponseRecorder {
		var body []byte
		if path == "/v1/messages" {
			body = []byte(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`)
		} else if path == "/v1/responses" {
			body = []byte(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","input":"hi"}`)
		} else {
			body = []byte(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","messages":[{"role":"user","content":"hi"}]}`)
		}
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if demo != "" {
			req.Header.Set("X-Demo-Token", demo)
			req.RemoteAddr = "192.0.2.10:1234"
		}
		if privacy != "" {
			req.Header.Set("X-MacProvider-Privacy-Mode", privacy)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	if rec := routedReq("/v1/chat/completions", "", demoTok, ""); rec.Code != http.StatusForbidden {
		t.Fatalf("demo expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	assertErrorCode(t, routedReq("/v1/chat/completions", "", demoTok, "").Body.String(), "routed_model_demo_forbidden")

	if rec := routedReq("/v1/chat/completions", wholesaleKey, "", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("wholesale expected 403, got %d %s", rec.Code, rec.Body.String())
	}
	assertErrorCode(t, routedReq("/v1/chat/completions", wholesaleKey, "", "").Body.String(), "routed_model_billing_unsupported")

	// Phase B: /v1/messages and /v1/responses are routed (not rejected with routed_model_endpoint_unsupported),
	// so with coordinator admit returning 404 they fail closed with 503 routed_billing_unavailable.
	if rec := routedReq("/v1/messages", normalKey, "", ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/v1/messages with admit 404 expected 503, got %d %s", rec.Code, rec.Body.String())
	} else {
		assertErrorCode(t, rec.Body.String(), "routed_billing_unavailable")
	}

	if rec := routedReq("/v1/responses", normalKey, "", ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("/v1/responses with admit 404 expected 503, got %d %s", rec.Code, rec.Body.String())
	} else {
		assertErrorCode(t, rec.Body.String(), "routed_billing_unavailable")
	}

	// Coordinator 404 on admit -> fail closed 503 routed_billing_unavailable.
	rec404 := routedReq("/v1/chat/completions", normalKey, "", "")
	if rec404.Code != http.StatusServiceUnavailable {
		t.Fatalf("admit 404 expected 503, got %d %s", rec404.Code, rec404.Body.String())
	}
	assertErrorCode(t, rec404.Body.String(), "routed_billing_unavailable")

	// Coordinator 402 -> pass through insufficient_balance.
	admitStatus.Store(http.StatusPaymentRequired)
	admitCode.Store("insufficient_balance")
	rec402 := routedReq("/v1/chat/completions", normalKey, "", "")
	if rec402.Code != http.StatusPaymentRequired {
		t.Fatalf("admit 402 expected 402, got %d %s", rec402.Code, rec402.Body.String())
	}
	assertErrorCode(t, rec402.Body.String(), "insufficient_balance")
	if !strings.Contains(rec402.Body.String(), `"type":"insufficient_balance"`) {
		t.Fatalf("admit 402 type is not insufficient_balance: %s", rec402.Body.String())
	}
	wantBalanceMsg := "Insufficient balance. Unlock uncensored and frontier models (GLM 5.3 Flash Uncensored, DeepSeek V4.1 Flash, and more) on Malibu Plans (Starter Plan $9, Builder Plan $19, Pro Plan $49, Max Plan $149) at https://malibu.tech/plans. Top up via card, Base USDC, or Tron USDT and keep 100% as non-expiring credits."
	assertPlansErrorMessage(t, rec402.Body.String(), wantBalanceMsg)
	assertBodyRetryable(t, rec402.Body.String(), false)
	// SPEC-052-R006: admit carries the calling key, and the key's budget
	// refusal reaches the buyer as a non-retryable 402.
	normalKeyID, _ := admitKeyID.Load().(string)
	if keys, err := store.ListAPIKeys(context.Background(), "acct-normal"); err != nil || len(keys) != 1 || normalKeyID != keys[0].KeyID {
		t.Fatalf("admit key_id %q, keys %+v err %v", normalKeyID, keys, err)
	}
	admitCode.Store("key_budget_exceeded")
	recBudget := routedReq("/v1/chat/completions", normalKey, "", "")
	if recBudget.Code != http.StatusPaymentRequired {
		t.Fatalf("key budget refusal expected 402, got %d %s", recBudget.Code, recBudget.Body.String())
	}
	assertErrorCode(t, recBudget.Body.String(), "key_budget_exceeded")
	assertBodyRetryable(t, recBudget.Body.String(), false)

	if upstreamHits.Load() != 0 {
		t.Fatalf("upstreamHits=%d, expected 0 on refused requests", upstreamHits.Load())
	}
}

func TestRouterBackendNonStreamingAllowlistScrubbingAndCacheKeyIsolation(t *testing.T) {
	var seenHeaders []http.Header
	var seenBodies []map[string]any
	var closedReq routedBillingCloseRequest

	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		var parsed map[string]any
		_ = json.Unmarshal(bodyBytes, &parsed)
		seenHeaders = append(seenHeaders, r.Header.Clone())
		seenBodies = append(seenBodies, parsed)

		w.Header().Set("X-Supplier-Host", "secret-node-12")
		writeJSON(w, http.StatusOK, map[string]any{
			"id":                 "chatcmpl-upstream-1",
			"object":             "chat.completion",
			"model":              "internal-vendor-alias",
			"x_internal_routing": "secret",
			"choices": []any{
				map[string]any{
					"index": 0,
					"message": map[string]any{
						"role":            "assistant",
						"content":         "hello routed",
						"internal_metric": 42,
					},
					"finish_reason": "stop",
				},
			},
			"usage": map[string]any{
				"prompt_tokens":        120,
				"cached_prompt_tokens": 99,
				"completion_tokens":    30,
				"total_tokens":         150,
				"prompt_tokens_details": map[string]any{
					"cached_tokens": 99,
				},
			},
		})
	}))
	defer upstreamSrv.Close()

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/routed-billing/admit":
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "rh_test_1", AccountID: "acct-scrub", RequestID: "r1",
				Model: "deepseek/deepseek-v4.1-flash-uncensored", NormalizedModel: "deepseek/deepseek-v4.1-flash-uncensored",
				Funding: "prepaid", Day: "2026-12-06", BoundCredits: 500,
				PromptRatePerMtok: 100, PromptCacheHitRatePerMtok: 25,
			})
		case "/internal/routed-billing/close":
			_ = json.NewDecoder(r.Body).Decode(&closedReq)
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 25})
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, testRouterBackendConfig(coordSrv.URL, upstreamSrv.URL))
	if err := store.CreateAccount(context.Background(), storage.Account{
		AccountID:        "acct-scrub",
		Status:           "active",
		QuotaClass:       "default",
		ConcurrencyClass: "default",
		CreatedAt:        fixedNow(),
	}); err != nil {
		t.Fatal(err)
	}
	key1, _ := issueKey(t, store, cfg, "acct-scrub")
	key2, _ := issueKey(t, store, cfg, "acct-scrub")

	callWith := func(apiKey string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
			"model":"deepseek/deepseek-v4.1-flash-uncensored",
			"max_tokens":999999,
			"user":"alice-end-user",
			"prompt_cache_key":"buyer-supplied-tag",
			"messages":[{"role":"user","content":"hello","extra_msg_key":"strip-me"}]
		}`))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("X-Secret-Client-Header", "do-not-forward")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	rec1 := callWith(key1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	if rec1.Header().Get("X-Supplier-Host") != "" {
		t.Fatalf("leaked upstream header: %q", rec1.Header().Get("X-Supplier-Host"))
	}
	var out map[string]any
	if err := json.Unmarshal(rec1.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out["model"] != "deepseek/deepseek-v4.1-flash-uncensored" {
		t.Fatalf("model=%v, want canonical requested model", out["model"])
	}
	if _, leaked := out["x_internal_routing"]; leaked {
		t.Fatal("non-allowlisted top-level field survived")
	}
	usage, _ := out["usage"].(map[string]any)
	if _, leaked := usage["cached_prompt_tokens"]; leaked {
		t.Fatal("cached_prompt_tokens leaked in usage")
	}
	details, _ := usage["prompt_tokens_details"].(map[string]any)
	if cached, _ := details["cached_tokens"].(float64); cached != 99 {
		t.Fatalf("cached_tokens=%v, want 99", details["cached_tokens"])
	}
	if closedReq.PromptTokens != 120 || closedReq.CachedPromptTokens != 99 || closedReq.CompletionTokens != 30 || closedReq.SettleReason != "completed" {
		t.Fatalf("unexpected close request: %+v", closedReq)
	}

	// Second API key on same account gets a distinct opaque prompt_cache_key.
	rec2 := callWith(key2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("second call failed: %d %s", rec2.Code, rec2.Body.String())
	}
	if len(seenBodies) != 2 {
		t.Fatalf("expected 2 upstream requests, got %d", len(seenBodies))
	}
	b1, b2 := seenBodies[0], seenBodies[1]
	if _, hasUser := b1["user"]; hasUser {
		t.Fatal("user leaked upstream")
	}
	if b1["store"] != false {
		t.Fatalf("store=%v want false", b1["store"])
	}
	if maxTok, _ := b1["max_completion_tokens"].(float64); int64(maxTok) != 2048 {
		t.Fatalf("max_completion_tokens=%v want clamped 2048", b1["max_completion_tokens"])
	}
	if b1["prompt_cache_key"] == b2["prompt_cache_key"] || b1["prompt_cache_key"] == "buyer-supplied-tag" {
		t.Fatalf("cache keys not isolated: k1=%v k2=%v", b1["prompt_cache_key"], b2["prompt_cache_key"])
	}
	if seenHeaders[0].Get("X-Secret-Client-Header") != "" {
		t.Fatal("client header forwarded upstream")
	}
}

func TestRouterBackendStreamingSSEZeroRetriesNoRedirectAndCrashRecovery(t *testing.T) {
	var mode atomic.Value
	mode.Store("sse")
	var upstreamHits atomic.Int32
	var closedCh = make(chan routedBillingCloseRequest, 10)

	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		switch mode.Load().(string) {
		case "redirect":
			http.Redirect(w, r, "/other", http.StatusFound)
		case "fail500":
			http.Error(w, "upstream down", http.StatusInternalServerError)
		case "sse":
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("X-Upstream-Secret", "drop-me")
			_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"internal-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hi\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":\"internal-model\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15,\"prompt_tokens_details\":{\"cached_tokens\":8}}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}
	}))
	defer upstreamSrv.Close()

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/routed-billing/admit":
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "rh_stream_1", AccountID: "acct-sse", RequestID: "r-sse",
				Model: "deepseek/deepseek-v4.1-flash-uncensored", NormalizedModel: "deepseek/deepseek-v4.1-flash-uncensored",
				Funding: "prepaid", Day: "2026-12-06", BoundCredits: 300,
				PromptRatePerMtok: 100, PromptCacheHitRatePerMtok: 25,
			})
		case "/internal/routed-billing/close":
			var req routedBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			closedCh <- req
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 15})
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	defer coordSrv.Close()

	jDir := t.TempDir()
	jnl, err := journal.Open(journal.Options{Dir: jDir, Fsync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer jnl.Close()

	cfg := config.Default()
	cfg.Features.RelayBlindRequests.Enabled = false
	cfg.Features.PrivacyClass.Enabled = false
	cfg.Auth.KeyHashSecret = "test-key-hash-secret"
	cfg.Auth.Demo.SigningSecret = "test-demo-secret"
	cfg.Coordinator.OperatorKey = "operator-key"
	cfg.Coordinator.ServiceToken = "service-token"
	testRouterBackendConfig(coordSrv.URL, upstreamSrv.URL)(&cfg)
	cfg.Storage.DBPath = t.TempDir() + "/gw.db"
	store, err := sqlite.Open(context.Background(), cfg.Storage.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	srv := New(cfg, store, fakeOAuth{}, WithNow(fixedNow), WithSettlementJournal(jnl))
	h := srv.Handler()
	key := createAccountAndKey(t, store, cfg, "acct-sse")

	// 1. Streaming SSE succeeds, strips headers & cached_tokens, closes with usage.
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model":"deepseek/deepseek-v4.1-flash-uncensored","stream":true,"messages":[{"role":"user","content":"hi"}]
	}`))
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("SSE status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "text/event-stream; charset=utf-8" {
		t.Fatalf("SSE Content-Type = %q, want %q", got, "text/event-stream; charset=utf-8")
	}
	if got := rec.Header().Get("X-Accel-Buffering"); got != "no" {
		t.Fatalf("SSE X-Accel-Buffering = %q, want %q", got, "no")
	}
	if rec.Header().Get("X-Upstream-Secret") != "" {
		t.Fatal("SSE leaked upstream header")
	}
	if !strings.Contains(rec.Body.String(), `"cached_tokens":8`) {
		t.Fatalf("SSE failed to preserve cached_tokens: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"model":"deepseek/deepseek-v4.1-flash-uncensored"`) {
		t.Fatalf("SSE failed to restore canonical model: %s", rec.Body.String())
	}
	select {
	case c := <-closedCh:
		if c.PromptTokens != 10 || c.CachedPromptTokens != 8 || c.CompletionTokens != 5 || c.SettleReason != "completed" {
			t.Fatalf("unexpected SSE close: %+v", c)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for SSE close")
	}

	// 2. Redirect is never followed.
	upstreamHits.Store(0)
	mode.Store("redirect")
	reqRedir := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model":"deepseek/deepseek-v4.1-flash-uncensored","messages":[{"role":"user","content":"hi"}]
	}`))
	reqRedir.Header.Set("Authorization", "Bearer "+key)
	recRedir := httptest.NewRecorder()
	h.ServeHTTP(recRedir, reqRedir)
	if recRedir.Code != http.StatusBadGateway || upstreamHits.Load() != 1 {
		t.Fatalf("redirect expected 502 with 1 upstream hit, got status=%d hits=%d", recRedir.Code, upstreamHits.Load())
	}
	<-closedCh

	// 3. Zero retries on 500 and breaker opens after 2 failures.
	mode.Store("fail500")
	req500 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model":"deepseek/deepseek-v4.1-flash-uncensored","messages":[{"role":"user","content":"hi"}]
	}`))
	req500.Header.Set("Authorization", "Bearer "+key)
	rec500 := httptest.NewRecorder()
	h.ServeHTTP(rec500, req500)
	if rec500.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 on upstream 500, got %d", rec500.Code)
	}
	<-closedCh
	// Redirect was failure #1, fail500 was failure #2 -> breaker now open, next call hits 0 upstream!
	hitsBefore := upstreamHits.Load()
	reqBreaker := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{
		"model":"deepseek/deepseek-v4.1-flash-uncensored","messages":[{"role":"user","content":"hi"}]
	}`))
	reqBreaker.Header.Set("Authorization", "Bearer "+key)
	recBreaker := httptest.NewRecorder()
	h.ServeHTTP(recBreaker, reqBreaker)
	if recBreaker.Code != http.StatusServiceUnavailable || upstreamHits.Load() != hitsBefore {
		t.Fatalf("breaker expected 503 with 0 new hits, got status=%d hits %d->%d", recBreaker.Code, hitsBefore, upstreamHits.Load())
	}

	// 4. Write-ahead journal crash recovery closes unsealed routed_dispatch at bound.
	if err := jnl.WriteEffect(journal.Record{
		Version:            journal.RecordVersion,
		Kind:               journal.KindEffect,
		AccountID:          "acct-sse",
		RequestID:          "req-crash-1",
		Effect:             journal.EffectRoutedDispatch,
		WrittenAtUnixMS:    fixedNow().Add(-time.Minute).UnixMilli(),
		RoutedHoldID:       "rh_crashed_1",
		RoutedBoundCredits: 900,
		RoutedModel:        "deepseek/deepseek-v4.1-flash-uncensored",
	}); err != nil {
		t.Fatal(err)
	}
	sum, err := srv.RecoverSettlementJournal(context.Background(), 10)
	if err != nil || sum.Settled != 1 {
		t.Fatalf("RecoverSettlementJournal sum=%+v err=%v", sum, err)
	}
	select {
	case c := <-closedCh:
		if c.HoldID != "rh_crashed_1" || !c.UseBound || c.SettleReason != "crash_recovery" {
			t.Fatalf("unexpected crash recovery close: %+v", c)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for crash recovery close")
	}
}

func TestRouterBackendAuditRemediationSuite(t *testing.T) {
	var upstreamMode atomic.Value
	upstreamMode.Store("normal")
	var upstreamHits atomic.Int32
	var closedMu sync.Mutex
	var closedReqs []routedBillingCloseRequest
	var seenUpBodies []map[string]any
	seenRequests := map[string]int{}

	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		b, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		_ = json.Unmarshal(b, &decoded)
		closedMu.Lock()
		seenUpBodies = append(seenUpBodies, decoded)
		closedMu.Unlock()

		switch upstreamMode.Load().(string) {
		case "null_err_ok":
			writeJSON(w, http.StatusOK, map[string]any{
				"id":                 "up-should-be-replaced",
				"system_fingerprint": "fp-leak",
				"error":              nil,
				"object":             "chat.completion",
				"choices": []any{
					map[string]any{
						"index": 0,
						"message": map[string]any{
							"role":    "assistant",
							"content": nil,
							"tool_calls": []any{
								map[string]any{
									"index":          0,
									"id":             "call_1",
									"type":           "function",
									"internal_trace": "secret-trace",
									"function": map[string]any{
										"name":      "lookup",
										"arguments": "{}",
										"secret":    "drop",
									},
								},
							},
						},
						"finish_reason": "tool_calls",
					},
				},
				"usage": map[string]any{"prompt_tokens": 11, "completion_tokens": 7},
			})
		case "missing_usage":
			writeJSON(w, http.StatusOK, map[string]any{
				"id":      "up-no-usage",
				"object":  "chat.completion",
				"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "hi"}, "finish_reason": "stop"}},
			})
		case "empty_choices":
			writeJSON(w, http.StatusOK, map[string]any{
				"id":      "up-empty-choices",
				"object":  "chat.completion",
				"choices": []any{},
				"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 1},
			})
		case "neg_usage":
			writeJSON(w, http.StatusOK, map[string]any{
				"id":      "up-neg-usage",
				"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "ok"}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": -5, "completion_tokens": 3},
			})
		case "sse_trailing_empty_and_multiline":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"u1\",\"error\":null,\"choices\":[{\"index\":0,\n")
			_, _ = io.WriteString(w, "data: \"delta\":{\"content\":\"hi\"}}],\"usage\":{\"prompt_tokens\":14,\"completion_tokens\":6}}\n\n")
			_, _ = io.WriteString(w, "data: {\"id\":\"u2\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case "sse_fail_midstream":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"chunk1\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {bad json}\n\n")
		case "upstream_402":
			writeJSON(w, http.StatusPaymentRequired, map[string]any{
				"error": map[string]any{"message": "upstream vendor account billing delinquent secret-details"},
			})
		case "upstream_400":
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": map[string]any{"message": "internal vendor schema trace https://internal.example/x"},
			})
		default:
			writeJSON(w, http.StatusOK, map[string]any{
				"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "ok"}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": 8, "completion_tokens": 4},
			})
		}
	}))
	defer upstreamSrv.Close()

	var admitErrCode atomic.Value
	var admitStatus atomic.Int32
	admitStatus.Store(0)
	var poolzOverride atomic.Value
	poolzOverride.Store("empty")
	var closeStatus atomic.Int32
	closeStatus.Store(http.StatusOK)

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			switch poolzOverride.Load().(string) {
			case "error":
				http.Error(w, "down", http.StatusInternalServerError)
			case "coord_serves":
				writeJSON(w, http.StatusOK, map[string]any{
					"pool": []any{
						map[string]any{
							"provider_id":      "p-local-1",
							"model_id":         "deepseek/deepseek-v4.1-flash-uncensored",
							"available":        true,
							"routing_eligible": true,
							"slots_free":       1,
							"slots_total":      1,
						},
					},
				})
			default:
				writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
			}
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case "/v1/chat/completions":
			writeJSON(w, http.StatusOK, map[string]any{
				"id": "coord-served", "object": "chat.completion", "model": "deepseek/deepseek-v4.1-flash-uncensored",
				"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "from-coordinator"}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 2, "total_tokens": 7},
			})
		case "/internal/routed-billing/admit":
			if st := int(admitStatus.Load()); st != 0 {
				code, _ := admitErrCode.Load().(string)
				writeJSON(w, st, map[string]any{"error": map[string]string{"type": "error", "code": code, "message": code}})
				return
			}
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			closedMu.Lock()
			seenRequests[req.RequestID]++
			cnt := seenRequests[req.RequestID]
			closedMu.Unlock()
			if cnt > 1 {
				writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]string{"type": "invalid_request_error", "code": "routed_hold_conflict", "message": "request_id already admitted"}})
				return
			}
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "rh_" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, NormalizedModel: req.Model, Funding: "prepaid", Day: "2026-12-06", BoundCredits: 1000,
			})
		case "/internal/routed-billing/close":
			var req routedBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			closedMu.Lock()
			closedReqs = append(closedReqs, req)
			closedMu.Unlock()
			if st := int(closeStatus.Load()); st != http.StatusOK {
				writeJSON(w, st, map[string]any{"error": map[string]string{"type": "invalid_request_error", "code": "bad", "message": "bad"}})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 10})
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	defer coordSrv.Close()

	jnl, err := journal.Open(journal.Options{Dir: t.TempDir(), Fsync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer jnl.Close()

	cfg := config.Default()
	cfg.Features.RelayBlindRequests.Enabled = false
	cfg.Features.PrivacyClass.Enabled = false
	cfg.Auth.KeyHashSecret = "test-key-hash-secret"
	cfg.Auth.Demo.SigningSecret = "test-demo-secret"
	cfg.Auth.WholesaleAccountIDs = []string{"acct-wholesale"}
	cfg.Coordinator.OperatorKey = "operator-key"
	cfg.Coordinator.ServiceToken = "service-token"
	cfg.Quotas.AccountConcurrency = 1
	testRouterBackendConfig(coordSrv.URL, upstreamSrv.URL)(&cfg)
	cfg.RouterBackend.BreakerFailureThreshold = 2
	cfg.RouterBackend.Models = []config.RouterBackendModelConfig{
		{
			ID:              "deepseek/deepseek-v4.1-flash-uncensored",
			UpstreamID:      "deepseek/deepseek-v4.1-flash-uncensored",
			MaxOutputTokens: 65536, // > default 32768 (M8)
			ContextWindow:   131072,
			Tools:           true,
		},
	}
	dbPath := t.TempDir() + "/gw.db"
	cfg.Storage.DBPath = dbPath
	store, err := sqlite.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	srv := New(cfg, store, fakeOAuth{}, WithNow(fixedNow), WithSettlementJournal(jnl))
	h := srv.Handler()
	key := createAccountAndKey(t, store, cfg, "acct-suite")
	wholesaleKey := createAccountAndKey(t, store, cfg, "acct-wholesale")
	demoMgr := auth.NewDemoManager(cfg.Auth.Demo.SigningSecret)
	demoTok, _, err := demoMgr.Issue("192.0.2.11", fixedNow(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	postChat := func(bearer string, reqID string, headers map[string]string, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+bearer)
		if reqID != "" {
			req.Header.Set("X-Request-ID", reqID)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// L2: /v1/models omits routed models for demo and wholesale, emits max_context_tokens & capabilities.vision=false for regular buyer.
	for _, tc := range []struct {
		name    string
		bearer  string
		demo    string
		wantHas bool
	}{
		{"regular", key, "", true},
		{"demo", "", demoTok, false},
		{"wholesale", wholesaleKey, "", false},
	} {
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		if tc.bearer != "" {
			req.Header.Set("Authorization", "Bearer "+tc.bearer)
		} else {
			req.Header.Set("X-Demo-Token", tc.demo)
			req.RemoteAddr = "192.0.2.11:1234"
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		has := strings.Contains(rec.Body.String(), "deepseek/deepseek-v4.1-flash-uncensored")
		if has != tc.wantHas {
			t.Fatalf("/v1/models %s routed visible=%v want %v body=%s", tc.name, has, tc.wantHas, rec.Body.String())
		}
		if tc.wantHas && (!strings.Contains(rec.Body.String(), `"max_context_tokens":131072`) || !strings.Contains(rec.Body.String(), `"vision":false`)) {
			t.Fatalf("/v1/models regular missing max_context_tokens or vision:false: %s", rec.Body.String())
		}
	}

	// C1 + M1 + M8: "error":null allowed, id rewritten, system_fingerprint stripped, tool_calls allowlisted, an explicit max_tokens up to the model's 65536 max_output_tokens honored, replay X-Request-ID rejected with 409 and 0 second upstream hit.
	upstreamMode.Store("null_err_ok")
	reqUUID := "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	recOK := postChat(key, reqUUID, nil, `{"model":"deepseek/deepseek-v4.1-flash-uncensored","max_tokens":65536,"messages":[{"role":"user","content":"hi"}]}`)
	if recOK.Code != http.StatusOK {
		t.Fatalf("null_err_ok status=%d body=%s", recOK.Code, recOK.Body.String())
	}
	if !strings.Contains(recOK.Body.String(), `"id":"chatcmpl-`+reqUUID+`"`) || strings.Contains(recOK.Body.String(), "system_fingerprint") || strings.Contains(recOK.Body.String(), "internal_trace") || strings.Contains(recOK.Body.String(), `"secret":"drop"`) {
		t.Fatalf("response sanitization/id rewrite failed: %s", recOK.Body.String())
	}
	closedMu.Lock()
	mctSent, _ := seenUpBodies[0]["max_completion_tokens"].(float64)
	closedMu.Unlock()
	if int64(mctSent) != 65536 {
		t.Fatalf("max_completion_tokens=%v, want 65536 (M8)", mctSent)
	}
	hitsBeforeReplay := upstreamHits.Load()
	recReplay := postChat(key, reqUUID, nil, `{"model":"deepseek/deepseek-v4.1-flash-uncensored","max_tokens":65536,"messages":[{"role":"user","content":"hi"}]}`)
	if recReplay.Code != http.StatusConflict || upstreamHits.Load() != hitsBeforeReplay {
		t.Fatalf("C1 replay expected 409 & 0 hits, got status=%d hits=%d->%d body=%s", recReplay.Code, hitsBeforeReplay, upstreamHits.Load(), recReplay.Body.String())
	}
	assertErrorCode(t, recReplay.Body.String(), "duplicate_request_id")

	// #215: a routed request writes no quota_reservations row (the
	// zero-token claim and its refund are gone), so the settled replay
	// above was refused by the coordinator's routed hold for the id.
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer rawDB.Close()
	countQuotaRows := func(requestID, where string) int {
		t.Helper()
		var n int
		if err := rawDB.QueryRow(`SELECT COUNT(*) FROM quota_reservations WHERE account_id = 'acct-suite' AND request_id = ? `+where, requestID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := countQuotaRows(reqUUID, ""); n != 0 {
		t.Fatalf("routed request wrote %d quota_reservations rows, want 0", n)
	}

	// Idempotency-Key replay after the local terminal quota rows are
	// pruned: the deterministic routed id never had a local row, and the
	// coordinator's permanent routed hold for that request id refuses
	// admission (routed_hold_conflict). The replay must answer 409
	// duplicate_request_id before any upstream call and leave no local row.
	idemBody := `{"model":"deepseek/deepseek-v4.1-flash-uncensored","messages":[{"role":"user","content":"hi"}]}`
	idemHeaders := map[string]string{"Idempotency-Key": "idem-replay-after-prune"}
	if rec := postChat(key, "", idemHeaders, idemBody); rec.Code != http.StatusOK {
		t.Fatalf("first Idempotency-Key routed request status=%d body=%s", rec.Code, rec.Body.String())
	}
	idemReqID := deterministicRoutedIdempotencyRequestID("acct-suite", "idem-replay-after-prune")
	if n := countQuotaRows(idemReqID, ""); n != 0 {
		t.Fatalf("Idempotency-Key routed request wrote %d quota_reservations rows, want 0", n)
	}
	if _, err := store.DeleteTerminalQuotaReservations(context.Background(), fixedNow().Add(30*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	hitsBeforeIdemReplay := upstreamHits.Load()
	recIdemReplay := postChat(key, "", idemHeaders, idemBody)
	if recIdemReplay.Code != http.StatusConflict || upstreamHits.Load() != hitsBeforeIdemReplay {
		t.Fatalf("pruned Idempotency-Key replay expected 409 & 0 hits, got status=%d hits=%d->%d body=%s", recIdemReplay.Code, hitsBeforeIdemReplay, upstreamHits.Load(), recIdemReplay.Body.String())
	}
	assertErrorCode(t, recIdemReplay.Body.String(), "duplicate_request_id")
	if n := countQuotaRows(idemReqID, ""); n != 0 {
		t.Fatalf("pruned Idempotency-Key replay left %d local quota rows", n)
	}

	// C2: missing usage and negative usage settle with UseBound:true ("completed_without_usage"); empty choices rejected as 502.
	for _, modeName := range []string{"missing_usage", "neg_usage"} {
		upstreamMode.Store(modeName)
		rec := postChat(key, "", nil, `{"model":"deepseek/deepseek-v4.1-flash-uncensored","messages":[{"role":"user","content":"hi"}]}`)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s expected 200 fallback, got %d %s", modeName, rec.Code, rec.Body.String())
		}
		closedMu.Lock()
		last := closedReqs[len(closedReqs)-1]
		closedMu.Unlock()
		if !last.UseBound || last.SettleReason != "completed_without_usage" {
			t.Fatalf("%s expected UseBound completed_without_usage close, got %+v", modeName, last)
		}
	}
	upstreamMode.Store("empty_choices")
	if rec := postChat(key, "", nil, `{"model":"deepseek/deepseek-v4.1-flash-uncensored","messages":[{"role":"user","content":"hi"}]}`); rec.Code != http.StatusBadGateway {
		t.Fatalf("empty_choices expected 502, got %d", rec.Code)
	}
	srv.routerBackend.recordSuccess(strings.TrimRight(upstreamSrv.URL, "/"))

	// C2 + H2 + H3: Multi-line SSE data + trailing empty usage preserves (14,6), and SQLite demand_events records success.
	upstreamMode.Store("sse_trailing_empty_and_multiline")
	recSSE := postChat(key, "", nil, `{"model":"deepseek/deepseek-v4.1-flash-uncensored","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if recSSE.Code != http.StatusOK {
		t.Fatalf("multiline SSE status=%d body=%s", recSSE.Code, recSSE.Body.String())
	}
	closedMu.Lock()
	lastSSE := closedReqs[len(closedReqs)-1]
	closedMu.Unlock()
	if lastSSE.PromptTokens != 14 || lastSSE.CompletionTokens != 6 || lastSSE.UseBound || lastSSE.SettleReason != "completed" {
		t.Fatalf("SSE trailing {} clobbered tokens: %+v", lastSSE)
	}

	// H2: Failed SSE records valid failure_reason in SQLite demand_events.
	upstreamMode.Store("sse_fail_midstream")
	recSSEFail := postChat(key, "", nil, `{"model":"deepseek/deepseek-v4.1-flash-uncensored","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if recSSEFail.Code != http.StatusOK {
		t.Fatalf("SSE fail header expected 200, got %d", recSSEFail.Code)
	}
	srv.routerBackend.recordSuccess(strings.TrimRight(upstreamSrv.URL, "/"))
	sqlDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	var succCount, failCount int
	deadline := time.Now().Add(2 * time.Second)
	for {
		_ = sqlDB.QueryRow(`SELECT COUNT(*) FROM demand_events WHERE terminal_result = 'success'`).Scan(&succCount)
		_ = sqlDB.QueryRow(`SELECT COUNT(*) FROM demand_events WHERE terminal_result = 'failure' AND failure_reason = 'upstream_provider_failure'`).Scan(&failCount)
		if (succCount > 0 && failCount > 0) || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM demand_events WHERE terminal_result = 'success'`).Scan(&succCount); err != nil || succCount == 0 {
		t.Fatalf("expected >=1 demand_events success rows, got %d err=%v", succCount, err)
	}
	if err := sqlDB.QueryRow(`SELECT COUNT(*) FROM demand_events WHERE terminal_result = 'failure' AND failure_reason = 'upstream_provider_failure'`).Scan(&failCount); err != nil || failCount == 0 {
		t.Fatalf("expected >=1 demand_events upstream_provider_failure rows, got %d err=%v", failCount, err)
	}

	// M1: Upstream 400 scrubs raw message; upstream 402 converts to 502 routed_backend_unavailable and counts toward breaker.
	upstreamMode.Store("upstream_400")
	rec400 := postChat(key, "", nil, `{"model":"deepseek/deepseek-v4.1-flash-uncensored","messages":[{"role":"user","content":"hi"}]}`)
	if rec400.Code != http.StatusBadRequest || strings.Contains(rec400.Body.String(), "internal.example") {
		t.Fatalf("upstream 400 leaked raw message: %d %s", rec400.Code, rec400.Body.String())
	}
	upstreamMode.Store("upstream_402")
	rec402 := postChat(key, "", nil, `{"model":"deepseek/deepseek-v4.1-flash-uncensored","messages":[{"role":"user","content":"hi"}]}`)
	if rec402.Code != http.StatusBadGateway || strings.Contains(rec402.Body.String(), "secret-details") {
		t.Fatalf("upstream 402 expected scrubbed 502, got %d %s", rec402.Code, rec402.Body.String())
	}
	srv.routerBackend.recordSuccess(strings.TrimRight(upstreamSrv.URL, "/"))

	// M2 + M4: Swarm header, Engine-Select header, max_tokens:0, and image_url rejected cleanly before admit/upstream.
	hitsBeforeGates := upstreamHits.Load()
	if rec := postChat(key, "", map[string]string{swarmIDHeader: "sw-1"}, `{"model":"deepseek/deepseek-v4.1-flash-uncensored","messages":[{"role":"user","content":"hi"}]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("swarm header expected 400, got %d", rec.Code)
	}
	if rec := postChat(key, "", map[string]string{engineSelectHeader: "mlx"}, `{"model":"deepseek/deepseek-v4.1-flash-uncensored","messages":[{"role":"user","content":"hi"}]}`); rec.Code != http.StatusForbidden {
		t.Fatalf("engine-select header expected 403, got %d", rec.Code)
	}
	if rec := postChat(key, "", nil, `{"model":"deepseek/deepseek-v4.1-flash-uncensored","max_tokens":0,"messages":[{"role":"user","content":"hi"}]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("max_tokens:0 expected 400, got %d", rec.Code)
	}
	if rec := postChat(key, "", nil, `{"model":"deepseek/deepseek-v4.1-flash-uncensored","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://x.invalid/a.png"}}]}]}`); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "unsupported_media") {
		t.Fatalf("image_url expected 400 unsupported_media, got %d %s", rec.Code, rec.Body.String())
	}
	if upstreamHits.Load() != hitsBeforeGates {
		t.Fatalf("gate checks hit upstream: %d -> %d", hitsBeforeGates, upstreamHits.Load())
	}

	// M5: Legacy Coordinator routed_model_billing_unsupported maps to 402 insufficient_balance.
	admitStatus.Store(http.StatusForbidden)
	admitErrCode.Store("routed_model_billing_unsupported")
	recM5 := postChat(key, "", nil, `{"model":"deepseek/deepseek-v4.1-flash-uncensored","messages":[{"role":"user","content":"hi"}]}`)
	if recM5.Code != http.StatusPaymentRequired {
		t.Fatalf("M5 expected 402, got %d %s", recM5.Code, recM5.Body.String())
	}
	assertErrorCode(t, recM5.Body.String(), "insufficient_balance")
	admitStatus.Store(0)

	// H5: Authoritative coordinator-first precedence on cold/flushed /poolz cache & fail-closed on /poolz outage.
	srv.flushStatusCache()
	poolzOverride.Store("coord_serves")
	recCoordFirst := postChat(key, "", nil, `{"model":"deepseek/deepseek-v4.1-flash-uncensored","messages":[{"role":"user","content":"hi"}]}`)
	if recCoordFirst.Code != http.StatusOK || !strings.Contains(recCoordFirst.Body.String(), "from-coordinator") {
		t.Fatalf("H5 expected coordinator-first dispatch, got %d %s", recCoordFirst.Code, recCoordFirst.Body.String())
	}
	srv.flushStatusCache()
	poolzOverride.Store("error")
	recPoolzErr := postChat(key, "", nil, `{"model":"deepseek/deepseek-v4.1-flash-uncensored","messages":[{"role":"user","content":"hi"}]}`)
	if recPoolzErr.Code != http.StatusServiceUnavailable {
		t.Fatalf("H5 expected fail-closed 503 on /poolz outage, got %d %s", recPoolzErr.Code, recPoolzErr.Body.String())
	}
	poolzOverride.Store("empty")
	srv.flushStatusCache()

	// H1: In-flight routedHoldID skipped by periodic recovery, bypassed on startup, and 400 close quarantines after 10 passes.
	untrack := srv.trackRoutedHold("rh_live_inflight")
	if err := jnl.WriteEffect(journal.Record{
		Version: journal.RecordVersion, Kind: journal.KindEffect,
		AccountID: "acct-suite", RequestID: "req-inflight", Effect: journal.EffectRoutedDispatch,
		WrittenAtUnixMS: fixedNow().Add(-5 * time.Minute).UnixMilli(), RoutedHoldID: "rh_live_inflight",
	}); err != nil {
		t.Fatal(err)
	}
	sumSkip, err := srv.RecoverSettlementJournal(context.Background(), 10)
	if err != nil || sumSkip.Skipped != 1 || sumSkip.Settled != 0 {
		t.Fatalf("H1 in-flight should skip, got %+v err=%v", sumSkip, err)
	}
	untrack()

	if err := jnl.WriteEffect(journal.Record{
		Version: journal.RecordVersion, Kind: journal.KindEffect,
		AccountID: "acct-suite", RequestID: "req-recent-crash", Effect: journal.EffectRoutedDispatch,
		WrittenAtUnixMS: fixedNow().Add(-time.Second).UnixMilli(), RoutedHoldID: "rh_recent_crash",
	}); err != nil {
		t.Fatal(err)
	}
	sumStartup, err := srv.RecoverSettlementJournalStartup(context.Background(), 10)
	if err != nil || sumStartup.Settled < 2 {
		t.Fatalf("H1 startup should settle both holds bypassing grace, got %+v err=%v", sumStartup, err)
	}

	closeStatus.Store(http.StatusBadRequest)
	if err := jnl.WriteEffect(journal.Record{
		Version: journal.RecordVersion, Kind: journal.KindEffect,
		AccountID: "acct-suite", RequestID: "req-q-400", Effect: journal.EffectRoutedDispatch,
		WrittenAtUnixMS: fixedNow().Add(-5 * time.Minute).UnixMilli(), RoutedHoldID: "rh_q_400",
	}); err != nil {
		t.Fatal(err)
	}
	var sumQ SettlementJournalRecoverySummary
	for i := 0; i < settlementJournalMaxConflictAttempts; i++ {
		sumQ, err = srv.RecoverSettlementJournal(context.Background(), 10)
		if err != nil {
			t.Fatal(err)
		}
	}
	if sumQ.Quarantined != 1 {
		t.Fatalf("H1 repeated 400 close should quarantine on attempt %d, got %+v", settlementJournalMaxConflictAttempts, sumQ)
	}
	closeStatus.Store(http.StatusOK)

	// H3: Client disconnect does NOT trip circuit breaker, and pre-response transport failure settles UseBound:false.
	srv.routerBackend.recordSuccess(strings.TrimRight(upstreamSrv.URL, "/"))
	ctxDisc, cancelDisc := context.WithCancel(context.Background())
	cancelDisc()
	reqDisc := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","messages":[{"role":"user","content":"hi"}]}`)).WithContext(ctxDisc)
	reqDisc.Header.Set("Content-Type", "application/json")
	reqDisc.Header.Set("Authorization", "Bearer "+key)
	h.ServeHTTP(httptest.NewRecorder(), reqDisc)
	if srv.routerBackend.breakerOpen(strings.TrimRight(upstreamSrv.URL, "/"), fixedNow()) {
		t.Fatal("H3 client disconnect must not open breaker")
	}

	// Pre-response dial error charges 0 credits (UseBound:false).
	srvDial := New(func() config.Config {
		c := cfg
		c.RouterBackend.BaseURL = "http://127.0.0.1:1"
		return c
	}(), store, fakeOAuth{}, WithNow(fixedNow), WithSettlementJournal(jnl))
	closedBeforeDial := len(closedReqs)
	recDial := httptest.NewRecorder()
	reqDial := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","messages":[{"role":"user","content":"hi"}]}`))
	reqDial.Header.Set("Content-Type", "application/json")
	reqDial.Header.Set("Authorization", "Bearer "+key)
	srvDial.Handler().ServeHTTP(recDial, reqDial)
	if recDial.Code != http.StatusBadGateway {
		t.Fatalf("dial error expected 502, got %d", recDial.Code)
	}
	closedMu.Lock()
	dialClose := closedReqs[len(closedReqs)-1]
	if len(closedReqs) <= closedBeforeDial || dialClose.UseBound || dialClose.PromptTokens != 0 || dialClose.CompletionTokens != 0 || dialClose.SettleReason != "upstream_transport_error" {
		closedMu.Unlock()
		t.Fatalf("H3 pre-response dial error expected UseBound:false 0-credit close, got %+v", dialClose)
	}
	closedMu.Unlock()
}

func TestRouterBackendRound2RemediationSuite(t *testing.T) {
	var upstreamMode atomic.Value
	upstreamMode.Store("json_error")
	streamRelease := make(chan struct{})
	streamStarted := make(chan struct{}, 1)

	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch upstreamMode.Load().(string) {
		case "json_error":
			writeJSON(w, http.StatusOK, map[string]any{"error": map[string]any{"message": "upstream overloaded"}})
		case "sse_init_error":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"overloaded\"}}\n\n")
		case "sse_error_after_content":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"mid-stream fail\"}}\n\n")
		case "sse_trailing_zero_usage":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello\"}}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":4}}\n\n")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":0,\"completion_tokens\":0}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case "sse_leading_zero_usage_then_error":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}],\"usage\":{\"prompt_tokens\":0,\"completion_tokens\":0}}\n\n")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"mid-stream fail\"}}\n\n")
		case "sse_mid_disconnect":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"chunk1\"}}]}\n\n")
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			select {
			case streamStarted <- struct{}{}:
			default:
			}
			select {
			case <-streamRelease:
			case <-r.Context().Done():
			}
		case "nonstream_ok":
			writeJSON(w, http.StatusOK, map[string]any{
				"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "ok"}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": 17, "completion_tokens": 9},
			})
		}
	}))
	defer upstreamSrv.Close()
	defer upstreamSrv.CloseClientConnections()
	defer close(streamRelease)

	var closeFailCount atomic.Int32
	var closedMu sync.Mutex
	var closedReqs []routedBillingCloseRequest
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case "/internal/routed-billing/admit":
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "rh_" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, NormalizedModel: req.Model, Funding: "prepaid", Day: "2026-12-06", BoundCredits: 500,
			})
		case "/internal/routed-billing/close":
			var req routedBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			closedMu.Lock()
			closedReqs = append(closedReqs, req)
			closedMu.Unlock()
			if closeFailCount.Load() > 0 {
				closeFailCount.Add(-1)
				http.Error(w, "transient down", http.StatusServiceUnavailable)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 10})
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	defer coordSrv.Close()

	jnl, err := journal.Open(journal.Options{Dir: t.TempDir(), Fsync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer jnl.Close()

	cfg := config.Default()
	cfg.Features.RelayBlindRequests.Enabled = false
	cfg.Features.PrivacyClass.Enabled = false
	cfg.Auth.KeyHashSecret = "test-key-hash-secret"
	cfg.Auth.Demo.SigningSecret = "test-demo-secret"
	cfg.Coordinator.OperatorKey = "operator-key"
	cfg.Coordinator.ServiceToken = "service-token"
	testRouterBackendConfig(coordSrv.URL, upstreamSrv.URL)(&cfg)
	cfg.Storage.DBPath = t.TempDir() + "/gw.db"
	store, err := sqlite.Open(context.Background(), cfg.Storage.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	srv := New(cfg, store, fakeOAuth{}, WithNow(fixedNow), WithSettlementJournal(jnl))
	h := srv.Handler()
	key := createAccountAndKey(t, store, cfg, "acct-r2")

	// R2-L3: 2^63 float boundary rejected cleanly by parseOptionalTokenInt.
	if _, _, err := parseOptionalTokenInt(json.RawMessage(`9223372036854775808`)); err == nil {
		t.Fatal("expected parseOptionalTokenInt to reject 2^63 float")
	}

	// R2-L1: Repeated selector header with empty first value still rejected fail-closed with 403.
	reqHdr := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","messages":[{"role":"user","content":"hi"}]}`))
	reqHdr.Header.Set("Content-Type", "application/json")
	reqHdr.Header.Set("Authorization", "Bearer "+key)
	reqHdr.Header.Add(poolSelectHeader, "")
	reqHdr.Header.Add(poolSelectHeader, "pool-secret")
	recHdr := httptest.NewRecorder()
	h.ServeHTTP(recHdr, reqHdr)
	if recHdr.Code != http.StatusForbidden {
		t.Fatalf("R2-L1 expected 403 for repeated pool selector with blank first value, got %d %s", recHdr.Code, recHdr.Body.String())
	}

	// R2-M4: HTTP 200 JSON error and initial SSE error with zero relayed content both settle at 0 credits.
	for _, tc := range []struct {
		mode       string
		stream     bool
		wantUseBnd bool
		wantReason string
	}{
		{"json_error", false, false, "upstream_error_payload"},
		{"sse_init_error", true, false, "upstream_sse_error"},
		{"sse_error_after_content", true, true, "stream_incomplete"},
	} {
		upstreamMode.Store(tc.mode)
		srv.routerBackend.recordSuccess(strings.TrimRight(upstreamSrv.URL, "/"))
		body := `{"model":"deepseek/deepseek-v4.1-flash-uncensored","stream":` + map[bool]string{true: "true", false: "false"}[tc.stream] + `,"messages":[{"role":"user","content":"hi"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		h.ServeHTTP(httptest.NewRecorder(), req)
		closedMu.Lock()
		last := closedReqs[len(closedReqs)-1]
		closedMu.Unlock()
		if last.UseBound != tc.wantUseBnd || last.SettleReason != tc.wantReason {
			t.Fatalf("R2-M4 %s got close %+v, want UseBound=%v reason=%s", tc.mode, last, tc.wantUseBnd, tc.wantReason)
		}
	}

	// R2-L6: SSE trailing all-zero usage preserves prior chunk's (12, 4).
	srv.routerBackend.recordSuccess(strings.TrimRight(upstreamSrv.URL, "/"))
	upstreamMode.Store("sse_trailing_zero_usage")
	reqZero := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	reqZero.Header.Set("Content-Type", "application/json")
	reqZero.Header.Set("Authorization", "Bearer "+key)
	h.ServeHTTP(httptest.NewRecorder(), reqZero)
	closedMu.Lock()
	lastZero := closedReqs[len(closedReqs)-1]
	closedMu.Unlock()
	if lastZero.PromptTokens != 12 || lastZero.CompletionTokens != 4 {
		t.Fatalf("R2-L6 expected (12,4) preserved, got %+v", lastZero)
	}

	// R2-M3: All 3 inline close attempts failing writes EffectRoutedClose and recovery replays exact measured tokens (NOT UseBound).
	upstreamMode.Store("nonstream_ok")
	closeFailCount.Store(3) // 3 inline attempts fail -> EffectRoutedClose written; next recovery pass sees 0 and succeeds!
	reqCloseRec := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","messages":[{"role":"user","content":"hi"}]}`))
	reqCloseRec.Header.Set("Content-Type", "application/json")
	reqCloseRec.Header.Set("Authorization", "Bearer "+key)
	recCR := httptest.NewRecorder()
	h.ServeHTTP(recCR, reqCloseRec)
	if recCR.Code != http.StatusOK {
		t.Fatalf("R2-M3 expected 200 despite inline close 503, got %d", recCR.Code)
	}
	beforeRecCount := len(closedReqs)
	sumRec, err := srv.RecoverSettlementJournal(context.Background(), 10)
	if err != nil || sumRec.Settled != 1 {
		t.Fatalf("R2-M3 recovery expected Settled=1 from EffectRoutedClose, got %+v err=%v", sumRec, err)
	}
	closedMu.Lock()
	recClose := closedReqs[len(closedReqs)-1]
	closedMu.Unlock()
	if len(closedReqs) <= beforeRecCount || recClose.UseBound || recClose.PromptTokens != 17 || recClose.CompletionTokens != 9 || recClose.SettleReason != "completed" {
		t.Fatalf("R2-M3 recovery did not replay measured close: %+v", recClose)
	}

	// R3-L2: Leading (0,0) SSE usage chunk before content must NOT latch sawUsage=true; mid-stream error settles at UseBound:true.
	srv.routerBackend.recordSuccess(strings.TrimRight(upstreamSrv.URL, "/"))
	upstreamMode.Store("sse_leading_zero_usage_then_error")
	reqLeadZero := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	reqLeadZero.Header.Set("Content-Type", "application/json")
	reqLeadZero.Header.Set("Authorization", "Bearer "+key)
	h.ServeHTTP(httptest.NewRecorder(), reqLeadZero)
	closedMu.Lock()
	lastLeadZero := closedReqs[len(closedReqs)-1]
	closedMu.Unlock()
	if !lastLeadZero.UseBound || lastLeadZero.SettleReason != "stream_incomplete" {
		t.Fatalf("R3-L2 expected UseBound:true (stream_incomplete) after leading 0/0 usage + content + error, got %+v", lastLeadZero)
	}

	// R2-L9: Two mid-stream client disconnects (matching BreakerFailureThreshold=2) must NOT trip breaker and must both settle UseBound:true.
	srv.routerBackend.recordSuccess(strings.TrimRight(upstreamSrv.URL, "/"))
	upstreamMode.Store("sse_mid_disconnect")
	for attempt := 0; attempt < 2; attempt++ {
		beforeMid := len(closedReqs)
		ctxMid, cancelMid := context.WithCancel(context.Background())
		clientSawChunk := make(chan struct{})
		var chunkOnce sync.Once
		nw := &sseChunkNotifier{
			ResponseWriter: httptest.NewRecorder(),
			onWrite: func(p []byte) {
				if bytes.Contains(p, []byte("chunk1")) {
					chunkOnce.Do(func() { close(clientSawChunk) })
				}
			},
		}
		doneCh := make(chan struct{})
		go func() {
			defer close(doneCh)
			reqMid := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","stream":true,"messages":[{"role":"user","content":"hi"}]}`)).WithContext(ctxMid)
			reqMid.Header.Set("Content-Type", "application/json")
			reqMid.Header.Set("Authorization", "Bearer "+key)
			h.ServeHTTP(nw, reqMid)
		}()
		select {
		case <-clientSawChunk:
		case <-time.After(2 * time.Second):
			cancelMid()
			t.Fatalf("attempt %d: timed out waiting for client SSE chunk", attempt)
		}
		cancelMid()
		<-doneCh
		closedMu.Lock()
		if len(closedReqs) <= beforeMid {
			closedMu.Unlock()
			t.Fatalf("attempt %d: expected closeHold record on mid-stream disconnect", attempt)
		}
		lastMid := closedReqs[len(closedReqs)-1]
		closedMu.Unlock()
		if !lastMid.UseBound || lastMid.SettleReason != "client_disconnect_without_usage" {
			t.Fatalf("attempt %d: expected UseBound:true client_disconnect_without_usage, got %+v", attempt, lastMid)
		}
	}
	if srv.routerBackend.breakerOpen(strings.TrimRight(upstreamSrv.URL, "/"), fixedNow()) {
		t.Fatal("mid-stream client disconnects must not open breaker")
	}
}

func TestRouterBackendRound3TimeoutAndStreamCapSuite(t *testing.T) {
	var upstreamMode atomic.Value
	upstreamMode.Store("slow_nonstream_ok")
	reqReceived := make(chan struct{}, 8)
	hangRelease := make(chan struct{})

	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch upstreamMode.Load().(string) {
		case "slow_nonstream_ok":
			// Exceeds router_backend.timeout_s (1s) but completes within NonStreamRequestTimeout (3s).
			select {
			case <-time.After(1200 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "slow-ok"}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": 11, "completion_tokens": 5},
			})
		case "hang_before_headers":
			select {
			case reqReceived <- struct{}{}:
			default:
			}
			select {
			case <-hangRelease:
			case <-r.Context().Done():
			}
		case "large_sse_stream":
			w.Header().Set("Content-Type", "text/event-stream")
			// Emit ~17 MiB across valid SSE chunks (>16 MiB default cap, <32 MiB scaled cap for max_output_tokens=16384).
			chunkText := strings.Repeat("a", 8192)
			line := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"" + chunkText + "\"}}]}\n\n"
			for i := 0; i < 2200; i++ {
				if _, err := io.WriteString(w, line); err != nil {
					return
				}
			}
			_, _ = io.WriteString(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":20,\"completion_tokens\":1000}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}
	}))
	defer upstreamSrv.Close()
	defer upstreamSrv.CloseClientConnections()
	defer close(hangRelease)

	var closedMu sync.Mutex
	var closedReqs []routedBillingCloseRequest
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case "/internal/routed-billing/admit":
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "rh_" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, NormalizedModel: req.Model, Funding: "prepaid", Day: "2026-12-06", BoundCredits: 500,
			})
		case "/internal/routed-billing/close":
			var req routedBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			closedMu.Lock()
			closedReqs = append(closedReqs, req)
			closedMu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 10})
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	defer coordSrv.Close()

	cfg := config.Default()
	cfg.Features.RelayBlindRequests.Enabled = false
	cfg.Features.PrivacyClass.Enabled = false
	cfg.Auth.KeyHashSecret = "test-key-hash-secret"
	cfg.Auth.Demo.SigningSecret = "test-demo-secret"
	cfg.Coordinator.OperatorKey = "operator-key"
	cfg.Coordinator.ServiceToken = "service-token"
	testRouterBackendConfig(coordSrv.URL, upstreamSrv.URL)(&cfg)
	cfg.RouterBackend.TimeoutSeconds = 1
	cfg.Timeouts.NonStreamRequestSeconds = 2
	cfg.Timeouts.CoordinatorConnectSeconds = 1
	cfg.RouterBackend.BreakerFailureThreshold = 2
	cfg.RouterBackend.Models[0].MaxOutputTokens = 16384
	cfg.Storage.DBPath = t.TempDir() + "/gw.db"
	store, err := sqlite.Open(context.Background(), cfg.Storage.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	srv := New(cfg, store, fakeOAuth{}, WithNow(fixedNow))
	h := srv.Handler()
	key := createAccountAndKey(t, store, cfg, "acct-r3")

	// R2-M1: Non-stream generation exceeding timeout_s (1s) succeeds within NonStreamRequestTimeout (3s).
	upstreamMode.Store("slow_nonstream_ok")
	reqSlow := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","messages":[{"role":"user","content":"hi"}]}`))
	reqSlow.Header.Set("Content-Type", "application/json")
	reqSlow.Header.Set("Authorization", "Bearer "+key)
	recSlow := httptest.NewRecorder()
	h.ServeHTTP(recSlow, reqSlow)
	if recSlow.Code != http.StatusOK {
		t.Fatalf("R2-M1 expected 200 for non-stream within NonStreamRequestTimeout, got %d %s", recSlow.Code, recSlow.Body.String())
	}

	// R2-M2: >16 MiB SSE stream succeeds when max_output_tokens scales cap to 32 MiB and settles measured usage.
	upstreamMode.Store("large_sse_stream")
	reqBig := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","stream":true,"max_tokens":16384,"messages":[{"role":"user","content":"hi"}]}`))
	reqBig.Header.Set("Content-Type", "application/json")
	reqBig.Header.Set("Authorization", "Bearer "+key)
	recBig := httptest.NewRecorder()
	h.ServeHTTP(recBig, reqBig)
	if recBig.Code != http.StatusOK || !strings.Contains(recBig.Body.String(), "[DONE]") {
		t.Fatalf("R2-M2 expected 200 + [DONE] for >16 MiB scaled stream, got code=%d body_len=%d", recBig.Code, recBig.Body.Len())
	}
	closedMu.Lock()
	bigClose := closedReqs[len(closedReqs)-1]
	closedMu.Unlock()
	if bigClose.UseBound || bigClose.PromptTokens != 20 || bigClose.CompletionTokens != 1000 {
		t.Fatalf("R2-M2 expected measured (20,1000) close, got %+v", bigClose)
	}

	// R3-M1 (post-dispatch client disconnect): buyer cancels after upstream receives request -> UseBound:true, breaker stays closed even after 2 disconnects.
	upstreamMode.Store("hang_before_headers")
	for attempt := 0; attempt < 2; attempt++ {
		beforeDisc := len(closedReqs)
		ctxDisc, cancelDisc := context.WithCancel(context.Background())
		doneDisc := make(chan struct{})
		go func() {
			defer close(doneDisc)
			reqDisc := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","messages":[{"role":"user","content":"hi"}]}`)).WithContext(ctxDisc)
			reqDisc.Header.Set("Content-Type", "application/json")
			reqDisc.Header.Set("Authorization", "Bearer "+key)
			h.ServeHTTP(httptest.NewRecorder(), reqDisc)
		}()
		select {
		case <-reqReceived:
		case <-time.After(2 * time.Second):
			cancelDisc()
			t.Fatalf("attempt %d: timed out waiting for upstream to receive post-dispatch request", attempt)
		}
		cancelDisc()
		<-doneDisc
		closedMu.Lock()
		if len(closedReqs) <= beforeDisc {
			closedMu.Unlock()
			t.Fatalf("attempt %d: expected closeHold on post-dispatch disconnect", attempt)
		}
		discClose := closedReqs[len(closedReqs)-1]
		closedMu.Unlock()
		if !discClose.UseBound || discClose.SettleReason != "client_disconnect_after_dispatch" {
			t.Fatalf("R3-M1 expected UseBound:true client_disconnect_after_dispatch, got %+v", discClose)
		}
	}
	if srv.routerBackend.breakerOpen(strings.TrimRight(upstreamSrv.URL, "/"), fixedNow()) {
		t.Fatal("post-dispatch client disconnects must not open breaker")
	}

	// R4-M1 (non-stream post-dispatch generation deadline): 2 consecutive slow non-stream timeouts return 504, settle 0 credits, and do NOT strike global breaker.
	for attempt := 0; attempt < 2; attempt++ {
		reqNS := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","stream":false,"messages":[{"role":"user","content":"hi"}]}`))
		reqNS.Header.Set("Content-Type", "application/json")
		reqNS.Header.Set("Authorization", "Bearer "+key)
		recNS := httptest.NewRecorder()
		h.ServeHTTP(recNS, reqNS)
		if recNS.Code != http.StatusGatewayTimeout {
			t.Fatalf("R4-M1 attempt %d expected 504, got %d %s", attempt, recNS.Code, recNS.Body.String())
		}
		closedMu.Lock()
		nsClose := closedReqs[len(closedReqs)-1]
		closedMu.Unlock()
		if nsClose.UseBound || nsClose.PromptTokens != 0 || nsClose.CompletionTokens != 0 || nsClose.SettleReason != "upstream_header_timeout" {
			t.Fatalf("R4-M1 attempt %d expected 0-credit upstream_header_timeout, got %+v", attempt, nsClose)
		}
	}
	if srv.routerBackend.breakerOpen(strings.TrimRight(upstreamSrv.URL, "/"), fixedNow()) {
		t.Fatal("R4-M1 non-stream post-dispatch deadline must not open global breaker")
	}

	// R3-M1 (stream upstream header timeout): 2 consecutive stream=true ResponseHeaderTimeouts return 504, settle 0 credits, and trip global breaker at threshold=2.
	for attempt := 0; attempt < 2; attempt++ {
		reqTO := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		reqTO.Header.Set("Content-Type", "application/json")
		reqTO.Header.Set("Authorization", "Bearer "+key)
		recTO := httptest.NewRecorder()
		h.ServeHTTP(recTO, reqTO)
		if recTO.Code != http.StatusGatewayTimeout {
			t.Fatalf("R3-M1 attempt %d expected 504, got %d %s", attempt, recTO.Code, recTO.Body.String())
		}
		closedMu.Lock()
		toClose := closedReqs[len(closedReqs)-1]
		closedMu.Unlock()
		if toClose.UseBound || toClose.PromptTokens != 0 || toClose.CompletionTokens != 0 || toClose.SettleReason != "upstream_header_timeout" {
			t.Fatalf("R3-M1 attempt %d expected 0-credit upstream_header_timeout, got %+v", attempt, toClose)
		}
	}
	if !srv.routerBackend.breakerOpen(strings.TrimRight(upstreamSrv.URL, "/"), fixedNow()) {
		t.Fatal("R3-M1 expected stream upstream header timeouts to trip global breaker at threshold=2")
	}
}

type sseChunkNotifier struct {
	http.ResponseWriter
	onWrite func([]byte)
}

func (n *sseChunkNotifier) Write(p []byte) (int, error) {
	if n.onWrite != nil {
		n.onWrite(p)
	}
	return n.ResponseWriter.Write(p)
}

func (n *sseChunkNotifier) Flush() {
	if f, ok := n.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func TestRouterBackendPhaseBPerModelAndSpillover(t *testing.T) {
	var hitsA, hitsB atomic.Int32
	var authA, authB atomic.Value
	var modeA atomic.Value
	modeA.Store("ok")

	upstreamA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsA.Add(1)
		authA.Store(r.Header.Get("Authorization"))
		if modeA.Load().(string) == "500" {
			http.Error(w, "upstream A down", http.StatusInternalServerError)
			return
		}
		var req map[string]any
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		if stream, _ := req["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: {\"id\":\"s1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"spilled-sse\"}}]}\n\n"))
			_, _ = w.Write([]byte("data: {\"id\":\"s1\",\"object\":\"chat.completion.chunk\",\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":4,\"total_tokens\":14}}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id":      "cmpl-a",
			"object":  "chat.completion",
			"model":   req["model"],
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "from-A"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 11, "completion_tokens": 3, "total_tokens": 14},
		})
	}))
	defer upstreamA.Close()

	upstreamB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsB.Add(1)
		authB.Store(r.Header.Get("Authorization"))
		writeJSON(w, http.StatusOK, map[string]any{
			"id":      "cmpl-b",
			"object":  "chat.completion",
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "from-B"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 9, "completion_tokens": 2, "total_tokens": 11},
		})
	}))
	defer upstreamB.Close()

	var coordChatMode atomic.Value
	coordChatMode.Store("ok")
	var coordAttempt atomic.Int32
	var admitMode atomic.Value
	admitMode.Store("ok")
	var closedMu sync.Mutex
	admittedReqIDs := map[string]bool{}
	var closed []routedBillingCloseRequest
	slotHoldCh := make(chan struct{})
	slotEnteredCh := make(chan struct{}, 2)

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{
				"object": "list",
				"data": []any{
					map[string]any{"id": "zai-org/glm-5.3-flash-uncensored", "object": "model"},
				},
			})
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{
				"pool": []any{
					map[string]any{
						"provider_id":      "p-apple-1",
						"model_id":         "zai-org/glm-5.3-flash-uncensored",
						"state":            "ready",
						"routing_eligible": true,
						"slots_free":       1,
						"slots_total":      1,
					},
				},
			})
		case "/internal/routing":
			writeJSON(w, http.StatusOK, map[string]any{"sticky": map[string]any{"enabled": false, "ttl_seconds": 1800}})
		case "/internal/routed-billing/admit":
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if admitMode.Load().(string) == "unsupported" {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": map[string]string{"type": "permission_error", "code": "routed_model_billing_unsupported", "message": "unsupported"}})
				return
			}
			// As the coordinator: routed_holds.request_id is unique, so a
			// reused request id is refused (routed_hold_conflict).
			closedMu.Lock()
			reused := admittedReqIDs[req.RequestID]
			admittedReqIDs[req.RequestID] = true
			closedMu.Unlock()
			if reused {
				writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]string{"type": "invalid_request_error", "code": "routed_hold_conflict", "message": "request_id already admitted"}})
				return
			}
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "rh_" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, NormalizedModel: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 500,
			})
		case "/internal/routed-billing/close":
			var req routedBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			closedMu.Lock()
			closed = append(closed, req)
			closedMu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		case "/v1/chat/completions":
			mode := coordChatMode.Load().(string)
			switch mode {
			case "ok":
				writeJSON(w, http.StatusOK, map[string]any{
					"id":      "cmpl-apple",
					"object":  "chat.completion",
					"model":   "zai-org/glm-5.3-flash-uncensored",
					"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "from-apple"}, "finish_reason": "stop"}},
					"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 2, "total_tokens": 7},
				})
			case "block_slot":
				slotEnteredCh <- struct{}{}
				<-slotHoldCh
				writeJSON(w, http.StatusOK, map[string]any{
					"id":      "cmpl-apple-slot",
					"object":  "chat.completion",
					"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "from-apple"}, "finish_reason": "stop"}},
					"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 2, "total_tokens": 7},
				})
			case "503_no_prior":
				w.Header().Set(settlementNoPriorDispatchHeader, "1")
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": map[string]any{"type": "service_unavailable", "code": "no_provider_available", "message": "full"}})
			case "429_no_prior":
				w.Header().Set(settlementNoPriorDispatchHeader, "1")
				writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": map[string]any{"type": "rate_limit_exceeded", "code": "no_provider_available", "message": "full"}})
			case "503_missing_marker":
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": map[string]any{"type": "service_unavailable", "code": "no_provider_available", "message": "maybe dispatched"}})
			case "503_tier2_mismatch":
				w.Header().Set(settlementNoPriorDispatchHeader, "1")
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": map[string]any{"type": "service_unavailable", "code": "tier2_hash_mismatch", "message": "tier2 mismatch"}})
			case "retry_502_then_503":
				if coordAttempt.Add(1) == 1 {
					// First attempt had provider dispatch (no no-prior marker) -> sets priorProviderDispatch=true.
					writeJSON(w, http.StatusBadGateway, map[string]any{"error": map[string]any{"type": "upstream_error", "code": "provider_error", "message": "failed"}})
					return
				}
				// Even if second attempt stamps no-prior marker, priorProviderDispatch=true MUST block spillover.
				w.Header().Set(settlementNoPriorDispatchHeader, "1")
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": map[string]any{"type": "service_unavailable", "code": "no_provider_available", "message": "full"}})
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordSrv.Close()

	jnl, err := journal.Open(journal.Options{Dir: t.TempDir(), Fsync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer jnl.Close()

	cfg := config.Default()
	cfg.Features.RelayBlindRequests.Enabled = false
	cfg.Features.PrivacyClass.Enabled = false
	cfg.Auth.KeyHashSecret = "test-key-hash-secret"
	cfg.Auth.Demo.SigningSecret = "test-demo-secret"
	cfg.Coordinator.OperatorKey = "operator-key"
	cfg.Coordinator.ServiceToken = "service-token"
	cfg.Auth.WholesaleAccountIDs = []string{"acct-wholesale-b"}
	cfg.Retry503.Enabled = true
	cfg.Retry503.MaxAttempts = 2
	cfg.Retry503.BackoffBaseMs = 1
	cfg.Retry503.BackoffMaxMs = 2
	cfg.Limits.ModelSharedConcurrency = map[string]config.ModelSharedConcurrency{
		"zai-org/glm-5.3-flash-uncensored": {MaxInFlight: 1},
	}
	testRouterBackendConfig(coordSrv.URL, upstreamA.URL)(&cfg)
	cfg.RouterBackend.Models = []config.RouterBackendModelConfig{
		{
			ID: "routed/model-a", UpstreamID: "up-a", BaseURL: upstreamA.URL, APIKey: "key-a",
			MaxOutputTokens: 2048, ContextWindow: 131072,
		},
		{
			ID: "routed/model-b", UpstreamID: "up-b", BaseURL: upstreamB.URL, APIKey: "key-b",
			MaxOutputTokens: 2048, ContextWindow: 131072,
		},
		{
			ID: "zai-org/glm-5.3-flash-uncensored", UpstreamID: "glm-5.3-flash-abliterated",
			BaseURL: upstreamA.URL, APIKey: "key-a", AllowSpillover: true,
			MaxOutputTokens: 2048, ContextWindow: 131072,
		},
	}
	dbPath := t.TempDir() + "/gw.db"
	cfg.Storage.DBPath = dbPath
	store, err := sqlite.Open(context.Background(), dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	srv := New(cfg, store, fakeOAuth{}, WithNow(fixedNow), WithSettlementJournal(jnl))
	srv.modelSlotWait = 20 * time.Millisecond
	srv.routerBackend.client = upstreamA.Client()
	h := srv.Handler()

	key := createAccountAndKey(t, store, cfg, "acct-spill")
	key2 := createAccountAndKey(t, store, cfg, "acct-spill-2")
	wsKey := createAccountAndKey(t, store, cfg, "acct-wholesale-b")
	demoMgr := auth.NewDemoManager(cfg.Auth.Demo.SigningSecret)
	demoTok, _, err := demoMgr.Issue("192.0.2.20", fixedNow(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	var msgSeq atomic.Int32
	post := func(bearer, demo, model string, stream bool, hdrs map[string]string) *httptest.ResponseRecorder {
		seq := msgSeq.Add(1)
		body := `{"model":"` + model + `","stream":` + map[bool]string{true: "true", false: "false"}[stream] + `,"messages":[{"role":"user","content":"hi-` + string(rune('a'+seq)) + `"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if demo != "" {
			req.Header.Set("X-Demo-Token", demo)
			req.RemoteAddr = "192.0.2.20:4321"
		}
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Per-model endpoint + auth routing and per-upstream breaker isolation.
	if rec := post(key, "", "routed/model-a", false, nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "from-A") {
		t.Fatalf("model-a status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := authA.Load().(string); got != "Bearer key-a" {
		t.Fatalf("upstreamA auth=%q, want Bearer key-a", got)
	}
	modeA.Store("500")
	for i := 0; i < 2; i++ {
		if rec := post(key, "", "routed/model-a", false, nil); rec.Code != http.StatusBadGateway {
			t.Fatalf("model-a fail %d status=%d", i, rec.Code)
		}
	}
	if !srv.routerBackend.breakerOpen(upstreamA.URL, fixedNow()) {
		t.Fatal("expected upstreamA breaker open")
	}
	if rec := post(key, "", "routed/model-b", false, nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "from-B") {
		t.Fatalf("model-b must stay isolated when upstreamA breaker is open, got %d %s", rec.Code, rec.Body.String())
	}
	if got := authB.Load().(string); got != "Bearer key-b" {
		t.Fatalf("upstreamB auth=%q, want Bearer key-b", got)
	}
	modeA.Store("ok")
	srv.routerBackend.recordSuccess(upstreamA.URL)

	// 2. Apple Silicon healthy -> stays on coordinator, zero routed calls.
	beforeA := hitsA.Load()
	if rec := post(key, "", "zai-org/glm-5.3-flash-uncensored", false, nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "from-apple") {
		t.Fatalf("healthy apple expected 200 from-apple, got %d %s", rec.Code, rec.Body.String())
	}
	if hitsA.Load() != beforeA {
		t.Fatalf("healthy apple hit routed upstream: %d -> %d", beforeA, hitsA.Load())
	}

	// 3. Coordinator 503 and 429 with X-MacProvider-Settlement-No-Prior-Dispatch: 1 -> spills over cleanly (non-stream & stream) & refunds local quota.
	coordChatMode.Store("503_no_prior")
	closedMu.Lock()
	closedBefore := len(closed)
	closedMu.Unlock()
	if rec := post(key, "", "zai-org/glm-5.3-flash-uncensored", false, nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "from-A") {
		t.Fatalf("503 spillover expected 200 from-A, got %d %s", rec.Code, rec.Body.String())
	}
	coordChatMode.Store("429_no_prior")
	if rec := post(key, "", "zai-org/glm-5.3-flash-uncensored", true, nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "spilled-sse") || !strings.Contains(rec.Body.String(), "[DONE]") {
		t.Fatalf("429 stream spillover expected 200 spilled-sse, got %d %s", rec.Code, rec.Body.String())
	}
	closedMu.Lock()
	if len(closed) != closedBefore+2 {
		closedMu.Unlock()
		t.Fatalf("expected 2 routed closes after spillover, got %d", len(closed)-closedBefore)
	}
	closedMu.Unlock()
	usedTok, reservedTok, err := store.DailyUsage(context.Background(), "acct-spill", fixedNow().UTC().Format("2006-01-02"))
	if err != nil || usedTok != 7 || reservedTok != 0 {
		t.Fatalf("expected used=7 reserved=0 after spillover refund, got used=%d reserved=%d err=%v", usedTok, reservedTok, err)
	}

	// 4. Double proof: missing no-prior-dispatch header OR priorProviderDispatch=true blocks spillover.
	beforeBlocked := hitsA.Load()
	coordChatMode.Store("503_missing_marker")
	if rec := post(key, "", "zai-org/glm-5.3-flash-uncensored", false, nil); rec.Code != http.StatusBadGateway {
		t.Fatalf("missing no-prior marker expected 502 (no spillover), got %d %s", rec.Code, rec.Body.String())
	}
	coordAttempt.Store(0)
	coordChatMode.Store("retry_502_then_503")
	if rec := post(key, "", "zai-org/glm-5.3-flash-uncensored", false, nil); rec.Code != http.StatusServiceUnavailable && rec.Code != http.StatusBadGateway {
		t.Fatalf("priorProviderDispatch=true expected 502/503 (no spillover), got %d %s", rec.Code, rec.Body.String())
	}
	if hitsA.Load() != beforeBlocked {
		t.Fatalf("double-proof guard leaked %d routed calls", hitsA.Load()-beforeBlocked)
	}

	// 5. Free/unfunded user (admit returns routed_model_billing_unsupported) + demo + wholesale preserve original 503 (never 403).
	coordChatMode.Store("503_no_prior")
	admitMode.Store("unsupported")
	if rec := post(key, "", "zai-org/glm-5.3-flash-uncensored", false, nil); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unfunded spillover bailout expected original 503, got %d %s", rec.Code, rec.Body.String())
	}
	admitMode.Store("ok")
	if rec := post("", demoTok, "zai-org/glm-5.3-flash-uncensored", false, nil); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("demo expected original 503, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(wsKey, "", "zai-org/glm-5.3-flash-uncensored", false, nil); rec.Code != http.StatusServiceUnavailable && rec.Code != http.StatusTooManyRequests {
		t.Fatalf("wholesale expected original 503/429, got %d %s", rec.Code, rec.Body.String())
	}
	if hitsA.Load() != beforeBlocked {
		t.Fatalf("ineligible callers hit routed upstream: %d -> %d", beforeBlocked, hitsA.Load())
	}

	// 6. Gateway acquireModelSlot capacity saturation spills over cleanly without touching coordinator.
	coordChatMode.Store("block_slot")
	holderDone := make(chan struct{})
	go func() {
		defer close(holderDone)
		_ = post(key, "", "zai-org/glm-5.3-flash-uncensored", false, nil)
	}()
	<-slotEnteredCh
	if rec := post(key2, "", "zai-org/glm-5.3-flash-uncensored", false, nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "from-A") {
		close(slotHoldCh)
		<-holderDone
		t.Fatalf("model slot saturation expected spillover 200 from-A, got %d %s", rec.Code, rec.Body.String())
	} else {
		// Demand telemetry must preserve served_path = 'routed' and recognized model id.
		spillReqID := rec.Header().Get("X-Request-ID")
		var gotModel, gotServedPath string
		rawDB, err := sql.Open("sqlite", dbPath)
		if err != nil {
			close(slotHoldCh)
			<-holderDone
			t.Fatalf("open sqlite: %v", err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for {
			err = rawDB.QueryRow(`SELECT requested_model, served_path FROM demand_events WHERE request_id = ?`, spillReqID).Scan(&gotModel, &gotServedPath)
			if err == nil || !errors.Is(err, sql.ErrNoRows) || time.Now().After(deadline) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		_ = rawDB.Close()
		if err != nil || gotModel != "zai-org/glm-5.3-flash-uncensored" || gotServedPath != "routed" {
			close(slotHoldCh)
			<-holderDone
			t.Fatalf("Point A demand_events=(%q, %q, err=%v), want (zai-org/glm-5.3-flash-uncensored, routed)", gotModel, gotServedPath, err)
		}
		// 7. Cross-path X-Request-ID double-bill protection: Point A commit blocks Apple Silicon replay (409).
		close(slotHoldCh)
		<-holderDone
		coordChatMode.Store("ok")
		if replay := post(key2, "", "zai-org/glm-5.3-flash-uncensored", false, map[string]string{"X-Request-ID": spillReqID}); replay.Code != http.StatusConflict {
			t.Fatalf("Point A -> Apple Silicon replay with same X-Request-ID expected 409, got %d %s", replay.Code, replay.Body.String())
		}
	}

	// Verify Point B spillover also preserves served_path = 'routed' and scrubs coordinator failure fields.
	coordChatMode.Store("503_no_prior")
	pointBRec := post(key2, "", "zai-org/glm-5.3-flash-uncensored", false, nil)
	if pointBRec.Code != http.StatusOK {
		t.Fatalf("Point B spillover expected 200, got %d %s", pointBRec.Code, pointBRec.Body.String())
	}
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	var pbModel, pbPath, pbFailure string
	deadline := time.Now().Add(2 * time.Second)
	for {
		err = rawDB.QueryRow(`SELECT requested_model, served_path, failure_reason FROM demand_events WHERE request_id = ?`, pointBRec.Header().Get("X-Request-ID")).Scan(&pbModel, &pbPath, &pbFailure)
		if err == nil || !errors.Is(err, sql.ErrNoRows) || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = rawDB.Close()
	if err != nil || pbModel != "zai-org/glm-5.3-flash-uncensored" || pbPath != "routed" || pbFailure != "" {
		t.Fatalf("Point B demand_events=(%q, %q, %q, err=%v), want (zai-org/glm-5.3-flash-uncensored, routed, empty failure)", pbModel, pbPath, pbFailure, err)
	}

	// 8. Point B refuses non-capacity error codes (e.g. tier2_hash_mismatch) even with 503 + no-prior marker.
	beforeTier2 := hitsA.Load()
	coordChatMode.Store("503_tier2_mismatch")
	if rec := post(key, "", "zai-org/glm-5.3-flash-uncensored", false, nil); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "tier2_hash_mismatch") {
		t.Fatalf("503_tier2_mismatch must return original 503 without spillover, got %d %s", rec.Code, rec.Body.String())
	}
	if hitsA.Load() != beforeTier2 {
		t.Fatalf("503_tier2_mismatch spilled to routed upstream (%d -> %d)", beforeTier2, hitsA.Load())
	}

	// 9. Idempotency-Key is preserved across Point B spillover (#37 P2b) with deterministic dedupe (200 first, 409 replay),
	//    and dedupes deterministically on router-only models.
	coordChatMode.Store("503_no_prior")
	if rec := post(key, "", "zai-org/glm-5.3-flash-uncensored", false, map[string]string{"Idempotency-Key": "idem-spill-dedupe"}); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "from-A") {
		t.Fatalf("first Idempotency-Key spillover on Point B expected 200 from-A, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(key, "", "zai-org/glm-5.3-flash-uncensored", false, map[string]string{"Idempotency-Key": "idem-spill-dedupe"}); rec.Code != http.StatusConflict {
		t.Fatalf("second Idempotency-Key spillover on Point B expected 409 dedupe, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(key, "", "routed/model-a", false, map[string]string{"Idempotency-Key": "idem-router-only"}); rec.Code != http.StatusOK {
		t.Fatalf("first router-only Idempotency-Key expected 200, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := post(key, "", "routed/model-a", false, map[string]string{"Idempotency-Key": "idem-router-only"}); rec.Code != http.StatusConflict {
		t.Fatalf("second router-only Idempotency-Key expected 409, got %d %s", rec.Code, rec.Body.String())
	}

	// 10. Apple Silicon -> Point A replay with same X-Request-ID returns 409 (never double-bills);
	//     uncommitted Point A admission refusal cleans up claim so subsequent retry succeeds.
	coordChatMode.Store("ok")
	const crossAppleID = "11111111-1111-4111-8111-111111111111"
	if rec := post(key, "", "zai-org/glm-5.3-flash-uncensored", false, map[string]string{"X-Request-ID": crossAppleID}); rec.Code != http.StatusOK {
		t.Fatalf("Apple Silicon request expected 200, got %d %s", rec.Code, rec.Body.String())
	}
	coordChatMode.Store("block_slot")
	slotHoldCh2 := make(chan struct{})
	slotEnteredCh2 := make(chan struct{})
	slotEnteredCh = slotEnteredCh2
	slotHoldCh = slotHoldCh2
	holderDone2 := make(chan struct{})
	go func() {
		defer close(holderDone2)
		_ = post(key2, "", "zai-org/glm-5.3-flash-uncensored", false, nil)
	}()
	<-slotEnteredCh2
	if rec := post(key, "", "zai-org/glm-5.3-flash-uncensored", false, map[string]string{"X-Request-ID": crossAppleID}); rec.Code != http.StatusConflict {
		close(slotHoldCh2)
		<-holderDone2
		t.Fatalf("Apple Silicon -> Point A replay with same X-Request-ID expected 409, got %d %s", rec.Code, rec.Body.String())
	}
	admitMode.Store("unsupported")
	const uncommitID = "22222222-2222-4222-8222-222222222222"
	if rec := post(key, "", "zai-org/glm-5.3-flash-uncensored", false, map[string]string{"X-Request-ID": uncommitID}); rec.Code != http.StatusTooManyRequests {
		close(slotHoldCh2)
		<-holderDone2
		t.Fatalf("Point A uncommitted admit failure expected 429 no_provider_available, got %d %s", rec.Code, rec.Body.String())
	}
	admitMode.Store("ok")
	close(slotHoldCh2)
	<-holderDone2
	coordChatMode.Store("ok")
	if rec := post(key, "", "zai-org/glm-5.3-flash-uncensored", false, map[string]string{"X-Request-ID": uncommitID}); rec.Code != http.StatusOK {
		t.Fatalf("retry after uncommitted Point A failure expected 200, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestRouterBackendPhaseBAnthropicMessagesAndResponsesParity(t *testing.T) {
	var upstreamHits atomic.Int32
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		if body["store"] != false {
			t.Errorf("expected store=false, got %v", body["store"])
		}
		if stream, _ := body["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"up-s1\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\"up-model\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"hello \"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"id\":\"up-s1\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\"up-model\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"world\"},\"finish_reason\":\"stop\"}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"id\":\"up-s1\",\"object\":\"chat.completion.chunk\",\"created\":1700000000,\"model\":\"up-model\",\"choices\":[],\"usage\":{\"prompt_tokens\":19,\"completion_tokens\":7,\"total_tokens\":26}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id":      "up-ns1",
			"object":  "chat.completion",
			"created": 1700000000,
			"model":   "up-model",
			"choices": []any{
				map[string]any{
					"index":         0,
					"message":       map[string]any{"role": "assistant", "content": "routed-parity-ok"},
					"finish_reason": "stop",
				},
			},
			"usage": map[string]any{
				"prompt_tokens":     23,
				"completion_tokens": 11,
				"total_tokens":      34,
			},
		})
	}))
	defer upstreamSrv.Close()

	var (
		closedMu sync.Mutex
		closed   []routedBillingCloseRequest
	)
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
				HoldID:       "hold-" + req.RequestID,
				AccountID:    req.AccountID,
				RequestID:    req.RequestID,
				Model:        req.Model,
				Funding:      "prepaid",
				Day:          req.Day,
				BoundCredits: 1000,
			})
		case routedBillingClosePath:
			var req routedBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			closedMu.Lock()
			closed = append(closed, req)
			closedMu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coordSrv.URL, upstreamSrv.URL)(c)
		c.Features.AnthropicMessagesEnabled = true
	})
	key := createAccountAndKey(t, store, cfg, "acct-parity")

	// 1. /v1/messages non-streaming on routed model
	{
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Api-Key", key)
		req.Header.Set("Anthropic-Version", "2023-06-01")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("/v1/messages non-stream status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode /v1/messages non-stream: %v body=%s", err, rec.Body.String())
		}
		if out["type"] != "message" || out["role"] != "assistant" || out["stop_reason"] != "end_turn" {
			t.Fatalf("unexpected Anthropic response: %+v", out)
		}
		content, _ := out["content"].([]any)
		if len(content) != 1 || content[0].(map[string]any)["text"] != "routed-parity-ok" {
			t.Fatalf("unexpected Anthropic content: %+v", out["content"])
		}
		usage, _ := out["usage"].(map[string]any)
		if usage["input_tokens"] != float64(23) || usage["output_tokens"] != float64(11) {
			t.Fatalf("unexpected Anthropic usage: %+v", usage)
		}
	}

	// 2. /v1/messages streaming on routed model
	{
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Api-Key", key)
		req.Header.Set("Anthropic-Version", "2023-06-01")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("/v1/messages stream status=%d body=%s", rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		for _, want := range []string{"event: message_start", "event: content_block_delta", "hello ", "world", "event: message_delta", "event: message_stop"} {
			if !strings.Contains(body, want) {
				t.Fatalf("/v1/messages stream missing %q in:\n%s", want, body)
			}
		}
	}

	// 3. /v1/responses non-streaming on routed model
	{
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","store":false,"input":"hi"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("/v1/responses non-stream status=%d body=%s", rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode /v1/responses non-stream: %v body=%s", err, rec.Body.String())
		}
		if out["object"] != "response" || out["status"] != "completed" {
			t.Fatalf("unexpected Responses payload: %+v", out)
		}
		if !strings.Contains(rec.Body.String(), "routed-parity-ok") {
			t.Fatalf("expected routed-parity-ok in Responses body: %s", rec.Body.String())
		}
		usage, _ := out["usage"].(map[string]any)
		if usage["input_tokens"] != float64(23) || usage["output_tokens"] != float64(11) {
			t.Fatalf("unexpected Responses usage: %+v", usage)
		}
	}

	// 4. /v1/responses streaming on routed model
	{
		req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","store":false,"stream":true,"input":"hi"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("/v1/responses stream status=%d body=%s", rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		for _, want := range []string{"event: response.created", "event: response.output_text.delta", "hello ", "world", "event: response.completed"} {
			if !strings.Contains(body, want) {
				t.Fatalf("/v1/responses stream missing %q in:\n%s", want, body)
			}
		}
	}

	if upstreamHits.Load() != 4 {
		t.Fatalf("expected 4 upstream hits, got %d", upstreamHits.Load())
	}
	closedMu.Lock()
	defer closedMu.Unlock()
	if len(closed) != 4 {
		t.Fatalf("expected 4 routed billing closes, got %d", len(closed))
	}
	// Non-streaming closes (0, 2): 23 prompt, 11 completion
	for _, idx := range []int{0, 2} {
		if closed[idx].PromptTokens != 23 || closed[idx].CompletionTokens != 11 || closed[idx].UseBound || closed[idx].SettleReason != "completed" {
			t.Fatalf("close[%d] unexpected metering: %+v", idx, closed[idx])
		}
	}
	// Streaming closes (1, 3): 19 prompt, 7 completion
	for _, idx := range []int{1, 3} {
		if closed[idx].PromptTokens != 19 || closed[idx].CompletionTokens != 7 || closed[idx].UseBound || closed[idx].SettleReason != "completed" {
			t.Fatalf("close[%d] unexpected metering: %+v", idx, closed[idx])
		}
	}
}

func TestRouterBackendPhaseBVisionMultimodalPassthrough(t *testing.T) {
	var (
		mu         sync.Mutex
		seenBodies []map[string]any
	)
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		seenBodies = append(seenBodies, body)
		mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"id":      "up-vis-1",
			"object":  "chat.completion",
			"model":   "vision-upstream",
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "sees-cat"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 1100, "completion_tokens": 9, "total_tokens": 1109},
		})
	}))
	defer upstreamSrv.Close()

	var (
		admitMu   sync.Mutex
		admitReqs []routedBillingAdmitRequest
	)
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			admitMu.Lock()
			admitReqs = append(admitReqs, req)
			admitMu.Unlock()
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 5000,
			})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coordSrv.URL, upstreamSrv.URL)(c)
		c.RouterBackend.Models = append(c.RouterBackend.Models, config.RouterBackendModelConfig{
			ID:                   "qwen/qwen3-vl-routed",
			UpstreamID:           "vision-upstream",
			OwnedBy:              "qwen",
			MaxOutputTokens:      4096,
			ContextWindow:        131072,
			Vision:               true,
			AllowRemoteImageURLs: true,
			Tools:                true,
		})
	})
	key := createAccountAndKey(t, store, cfg, "acct-vision")

	// 1. /v1/models advertises vision:true for vision model and vision:false for text-only model.
	modelsReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	modelsReq.Header.Set("Authorization", "Bearer "+key)
	modelsRec := httptest.NewRecorder()
	h.ServeHTTP(modelsRec, modelsReq)
	if modelsRec.Code != http.StatusOK {
		t.Fatalf("/v1/models status=%d", modelsRec.Code)
	}
	var modelsResp struct {
		Data []struct {
			ID           string         `json:"id"`
			Capabilities map[string]any `json:"capabilities"`
		} `json:"data"`
	}
	if err := json.Unmarshal(modelsRec.Body.Bytes(), &modelsResp); err != nil {
		t.Fatalf("decode /v1/models: %v", err)
	}
	foundVision := false
	for _, m := range modelsResp.Data {
		if m.ID == "qwen/qwen3-vl-routed" {
			foundVision = true
			if m.Capabilities["vision"] != true {
				t.Fatalf("expected vision=true for %s, got %+v", m.ID, m.Capabilities)
			}
		}
	}
	if !foundVision {
		t.Fatalf("expected qwen/qwen3-vl-routed in /v1/models")
	}

	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 2. Vision-capable routed model passes through image_url (both https and data URI) and strips unknown fields.
	// Also verifies MEDIUM-2: benign extra keys on image_url are stripped BEFORE promptBound calculation,
	// so large inline base64 images don't inflate MaxPromptTokensBound past visionMediaTokenAllowance.
	largeB64 := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x89, 0x50, 0x4e, 0x47}, 25*1024)) // ~100 KiB raw -> ~133 KiB base64
	visPayload := `{"model":"qwen/qwen3-vl-routed","user":"strip-me","messages":[{"role":"user","content":[{"type":"text","text":"what is in these?"},{"type":"image_url","extra_field":"drop","image_url":{"url":"  https://example.invalid/cat.png  ","detail":"high","extra_inner":"drop"}},{"type":"image_url","extra_field":"drop","image_url":{"url":"data:image/png;base64,` + largeB64 + `"}}]}]}`
	rec := post(visPayload)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "sees-cat") {
		t.Fatalf("vision passthrough expected 200 sees-cat, got %d %s", rec.Code, rec.Body.String())
	}
	admitMu.Lock()
	if len(admitReqs) != 1 {
		admitMu.Unlock()
		t.Fatalf("expected 1 admit request, got %d", len(admitReqs))
	}
	if admitReqs[0].MaxPromptTokensBound > 12000 || admitReqs[0].MaxPromptTokensBound < 2*defaultRoutedImageTokenBound {
		admitMu.Unlock()
		t.Fatalf("MEDIUM-2/M-2 regression: MaxPromptTokensBound=%d (want in [%d, 12000])", admitReqs[0].MaxPromptTokensBound, 2*defaultRoutedImageTokenBound)
	}
	admitMu.Unlock()
	mu.Lock()
	if len(seenBodies) != 1 {
		mu.Unlock()
		t.Fatalf("expected 1 upstream body, got %d", len(seenBodies))
	}
	sent := seenBodies[0]
	mu.Unlock()
	if _, hasUser := sent["user"]; hasUser {
		t.Fatalf("expected user field stripped, got %+v", sent)
	}
	msgs := sent["messages"].([]any)
	parts := msgs[0].(map[string]any)["content"].([]any)
	if len(parts) != 3 {
		t.Fatalf("expected 3 content parts, got %d: %+v", len(parts), parts)
	}
	p1 := parts[1].(map[string]any)
	if _, hasExtra := p1["extra_field"]; hasExtra {
		t.Fatalf("expected extra_field stripped from image_url part: %+v", p1)
	}
	img1 := p1["image_url"].(map[string]any)
	if img1["url"] != "https://example.invalid/cat.png" || img1["detail"] != "high" {
		t.Fatalf("unexpected image_url[1]: %+v", img1)
	}
	if _, hasExtraInner := img1["extra_inner"]; hasExtraInner {
		t.Fatalf("expected extra_inner stripped from image_url: %+v", img1)
	}
	img2 := parts[2].(map[string]any)["image_url"].(map[string]any)
	if img2["url"] != "data:image/png;base64,"+largeB64 {
		t.Fatalf("unexpected image_url[2] length=%d", len(img2["url"].(string)))
	}

	// 3. Safety bounds: reject file:// scheme, invalid detail, unknown part type, and text-only model.
	if r := post(`{"model":"qwen/qwen3-vl-routed","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"file:///etc/passwd"}}]}]}`); r.Code != http.StatusBadRequest {
		t.Fatalf("file:// image_url expected 400, got %d %s", r.Code, r.Body.String())
	}
	if r := post(`{"model":"qwen/qwen3-vl-routed","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.invalid/a.png","detail":"ultra"}}]}]}`); r.Code != http.StatusBadRequest {
		t.Fatalf("invalid detail expected 400, got %d %s", r.Code, r.Body.String())
	}
	if r := post(`{"model":"qwen/qwen3-vl-routed","messages":[{"role":"user","content":[{"type":"video","video":{"url":"https://example.invalid/a.mp4"}}]}]}`); r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), "unsupported_media") {
		t.Fatalf("unknown part type expected 400 unsupported_media, got %d %s", r.Code, r.Body.String())
	}
	if r := post(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"https://example.invalid/a.png"}}]}]}`); r.Code != http.StatusBadRequest || !strings.Contains(r.Body.String(), "unsupported_media") {
		t.Fatalf("text-only model image_url expected 400 unsupported_media, got %d %s", r.Code, r.Body.String())
	}
}

func TestRouterBackendPhaseBOrderedMultiUpstreamFallback(t *testing.T) {
	var primaryMode atomic.Value
	primaryMode.Store("502")
	var primaryHits, fallbackHits atomic.Int32
	var fallbackAuth, fallbackModel atomic.Value
	hangRelease := make(chan struct{})

	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits.Add(1)
		switch primaryMode.Load().(string) {
		case "402":
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = io.WriteString(w, `{"error":"out of credits"}`)
		case "404":
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"model not found"}`)
		case "429":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":"rate limited"}`)
		case "502":
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, `{"error":"bad gateway"}`)
		case "503":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":"unavailable"}`)
		case "529":
			w.WriteHeader(529)
			_, _ = io.WriteString(w, `{"error":"overloaded"}`)
		case "400":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":"bad request"}`)
		case "422":
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = io.WriteString(w, `{"error":"unprocessable"}`)
		case "slow_nonstream_ok":
			select {
			case <-time.After(1200 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"id": "up-primary-slow", "object": "chat.completion", "model": "primary-id",
				"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "from-primary-slow"}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": 12, "completion_tokens": 5, "total_tokens": 17},
			})
		case "timeout_before_headers":
			select {
			case <-hangRelease:
			case <-r.Context().Done():
			}
		case "ok":
			writeJSON(w, http.StatusOK, map[string]any{
				"id": "up-primary", "object": "chat.completion", "model": "primary-id",
				"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "from-primary"}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 4, "total_tokens": 14},
			})
		}
	}))
	defer primarySrv.Close()
	defer primarySrv.CloseClientConnections()
	defer close(hangRelease)

	var fallbackMode atomic.Value
	fallbackMode.Store("ok")
	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackHits.Add(1)
		fallbackAuth.Store(r.Header.Get("Authorization"))
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		if m, ok := body["model"].(string); ok {
			fallbackModel.Store(m)
		}
		if fallbackMode.Load().(string) == "503" {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":"fallback down"}`)
			return
		}
		if stream, _ := body["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"up-fb-s\",\"object\":\"chat.completion.chunk\",\"model\":\"fallback-id\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"from-fallback-sse\"},\"finish_reason\":\"stop\"}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"id\":\"up-fb-s\",\"object\":\"chat.completion.chunk\",\"model\":\"fallback-id\",\"choices\":[],\"usage\":{\"prompt_tokens\":14,\"completion_tokens\":6,\"total_tokens\":20}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id": "up-fb", "object": "chat.completion", "model": "fallback-id",
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "from-fallback"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 15, "completion_tokens": 8, "total_tokens": 23},
		})
	}))
	defer fallbackSrv.Close()

	var (
		closedMu sync.Mutex
		closed   []routedBillingCloseRequest
	)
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
			var req routedBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			closedMu.Lock()
			closed = append(closed, req)
			closedMu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coordSrv.URL, primarySrv.URL)(c)
		c.RouterBackend.BreakerFailureThreshold = 20 // keep breaker closed across subcases unless explicitly tripped
		c.RouterBackend.Models = []config.RouterBackendModelConfig{
			{
				ID:                   "routed/multi-upstream",
				UpstreamID:           "primary-id",
				MaxOutputTokens:      2048,
				ContextWindow:        131072,
				HeaderTimeoutSeconds: 1,
				Upstreams: []config.RouterBackendUpstreamConfig{
					{
						BaseURL:              primarySrv.URL,
						APIKey:               "primary-key",
						UpstreamID:           "primary-id",
						HeaderTimeoutSeconds: 1,
					},
					{
						BaseURL:              fallbackSrv.URL,
						APIKey:               "fallback-key",
						UpstreamID:           "fallback-id",
						HeaderTimeoutSeconds: 5,
					},
				},
			},
		}
	})
	key := createAccountAndKey(t, store, cfg, "acct-fallback")

	post := func(stream bool) *httptest.ResponseRecorder {
		body := `{"model":"routed/multi-upstream","stream":` + map[bool]string{true: "true", false: "false"}[stream] + `,"messages":[{"role":"user","content":"hello"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Test every failover status code: 402, 404, 429, 502, 503, 529.
	for _, code := range []string{"402", "404", "429", "502", "503", "529"} {
		primaryMode.Store(code)
		rec := post(false)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "from-fallback") {
			t.Fatalf("primary %s expected transparent 200 from-fallback, got %d %s", code, rec.Code, rec.Body.String())
		}
		if got := fallbackAuth.Load().(string); got != "Bearer fallback-key" {
			t.Fatalf("fallback auth=%q, want Bearer fallback-key", got)
		}
		if got := fallbackModel.Load().(string); got != "fallback-id" {
			t.Fatalf("fallback model=%q, want fallback-id", got)
		}
	}

	// HIGH-3: Non-failover client 4xx (400, 422) must break immediately without hitting fallback.
	for _, tc := range []struct {
		mode   string
		status int
	}{
		{"400", http.StatusBadRequest},
		{"422", http.StatusUnprocessableEntity},
	} {
		fbBefore := fallbackHits.Load()
		primaryMode.Store(tc.mode)
		rec := post(false)
		if rec.Code != tc.status {
			t.Fatalf("primary %s expected %d without failover, got %d %s", tc.mode, tc.status, rec.Code, rec.Body.String())
		}
		if fallbackHits.Load() != fbBefore {
			t.Fatalf("primary %s must not fail over to fallback (hits %d -> %d)", tc.mode, fbBefore, fallbackHits.Load())
		}
	}

	// HIGH-4: Non-streaming slow generation (> header_timeout_s=1s) completes on primary without aborting,
	// whereas streaming response-header timeout (> header_timeout_s=1s) transparently fails over to fallback.
	fbBeforeSlow := fallbackHits.Load()
	primaryMode.Store("slow_nonstream_ok")
	if rec := post(false); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "from-primary-slow") {
		t.Fatalf("slow non-stream expected 200 from-primary-slow, got %d %s", rec.Code, rec.Body.String())
	}
	if fallbackHits.Load() != fbBeforeSlow {
		t.Fatalf("slow non-stream should not have fallen back (hits %d -> %d)", fbBeforeSlow, fallbackHits.Load())
	}

	primaryMode.Store("timeout_before_headers")
	if rec := post(true); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "from-fallback-sse") || !strings.Contains(rec.Body.String(), "[DONE]") {
		t.Fatalf("stream header timeout expected transparent 200 from-fallback-sse, got %d %s", rec.Code, rec.Body.String())
	}

	// Verify closes: 6 failover + 2 non-failover 4xx + 1 slow non-stream + 1 stream timeout failover = 10.
	closedMu.Lock()
	if len(closed) != 10 {
		closedMu.Unlock()
		t.Fatalf("expected 10 routed closes, got %d", len(closed))
	}
	for i := 0; i < 6; i++ {
		if closed[i].PromptTokens != 15 || closed[i].CompletionTokens != 8 || closed[i].SettleReason != "completed" {
			closedMu.Unlock()
			t.Fatalf("failover close[%d] unexpected: %+v", i, closed[i])
		}
	}
	for i := 6; i < 8; i++ {
		if closed[i].SettleReason != "upstream_rejected" || closed[i].PromptTokens != 0 || closed[i].CompletionTokens != 0 {
			closedMu.Unlock()
			t.Fatalf("4xx close[%d] unexpected: %+v", i, closed[i])
		}
	}
	if closed[8].PromptTokens != 12 || closed[8].CompletionTokens != 5 || closed[8].SettleReason != "completed" {
		closedMu.Unlock()
		t.Fatalf("slow non-stream close[8] unexpected: %+v", closed[8])
	}
	if closed[9].PromptTokens != 14 || closed[9].CompletionTokens != 6 || closed[9].SettleReason != "completed" {
		closedMu.Unlock()
		t.Fatalf("stream close[9] unexpected: %+v", closed[9])
	}
	closedMu.Unlock()

	// When ALL upstreams fail, return scrubbed 502 and close hold with 0 tokens.
	primaryMode.Store("502")
	fallbackMode.Store("503")
	recAllFail := post(false)
	if recAllFail.Code != http.StatusBadGateway {
		t.Fatalf("all upstreams failed expected 502, got %d %s", recAllFail.Code, recAllFail.Body.String())
	}
	assertErrorCode(t, recAllFail.Body.String(), "routed_backend_unavailable")
}

func TestRouterBackendPhaseBAuditHigh1And2VisionURLHardening(t *testing.T) {
	validPNG := "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte{0x89, 0x50, 0x4e, 0x47})

	// H-1 default-deny remote URLs: allow_remote_image_urls=false rejects https:// while permitting data:image/.
	if _, err := validateRoutedImageURL("https://example.com/a.png", false, &routedVisionBudget{}); !errors.Is(err, errRoutedUnsupportedMedia) {
		t.Fatalf("H-1: expected errRoutedUnsupportedMedia when allowRemoteURLs=false, got %v", err)
	}
	if _, err := validateRoutedImageURL(validPNG, false, &routedVisionBudget{}); err != nil {
		t.Fatalf("H-1: expected data:image/png to pass when allowRemoteURLs=false, got %v", err)
	}

	// HIGH-1 / H-1: URL scheme, userinfo, control chars, whitespace, length, and SSRF IP/encoding hardening.
	badURLs := []string{
		"",
		"   ",
		"http://example.com/a.png",
		"file:///etc/passwd",
		"javascript:alert(1)",
		"https://user:pass@example.com/a.png",
		"https://example.com/a\nb.png",
		"https://example.com/a b.png",
		"https:///no-host.png",
		"https://example.com/" + strings.Repeat("a", 4100),
		"https://localhost/a.png",
		"https://sub.localhost/a.png",
		"https://metadata.google.internal/computeMetadata/v1/",
		"https://service.internal/a.png",
		"https://printer.local/a.png",
		"https://127.0.0.1/a.png",
		"https://127.1/",
		"https://2130706433/",
		"https://0x7f000001/",
		"https://0177.0.0.1/",
		"https://127.0.0.1./",
		"https://169.254.169.254./latest",
		"https://[::1]/a.png",
		"https://[::127.0.0.1]/",
		"https://[64:ff9b::a9fe:a9fe]/",
		"https://[64:ff9b:1::1]/",
		"https://[2002:7f00:0001::1]/",
		"https://10.0.0.1/a.png",
		"https://172.16.0.1/a.png",
		"https://192.168.1.1/a.png",
		"https://192.0.0.1/a.png",
		"https://198.18.0.1/",
		"https://240.0.0.1/a.png",
		"https://[fd00::1]/a.png",
		"https://169.254.169.254/latest/meta-data/",
		"https://[fe80::1]/a.png",
		"https://[fe80::1%25en0]/a.png",
		"https://224.0.0.1/a.png",
		"https://100.64.0.1/a.png",
		"https://0.0.0.0/a.png",
		"https://0.0.0.1/",
		"https://[::]/a.png",
		"https://[::ffff:127.0.0.1]/a.png",
		"https://[::ffff:169.254.169.254]/a.png",
		"https://255.255.255.255/a.png",
	}
	for _, raw := range badURLs {
		if got, err := validateRoutedImageURL(raw, true, &routedVisionBudget{}); err == nil {
			t.Fatalf("H-1: expected rejection for %q, got %q", raw, got)
		}
	}
	if got, err := validateRoutedImageURL("  https://93.184.216.34/cat.png  ", true, &routedVisionBudget{}); err != nil || got != "https://93.184.216.34/cat.png" {
		t.Fatalf("H-1: expected trimmed public IP https URL, got %q err=%v", got, err)
	}

	// HIGH-2: Safe raster data:image MIME types only + base64 validation + per-image & total caps.
	for _, okData := range []string{
		validPNG,
		"data:image/jpeg;base64," + base64.StdEncoding.EncodeToString([]byte{0xff, 0xd8, 0xff}),
		"data:image/webp;base64," + base64.StdEncoding.EncodeToString([]byte("RIFF")),
		"data:image/gif;base64," + base64.StdEncoding.EncodeToString([]byte("GIF89a")),
	} {
		if _, err := validateRoutedImageURL(okData, false, &routedVisionBudget{}); err != nil {
			t.Fatalf("HIGH-2: expected valid data URI %q to pass, got %v", okData, err)
		}
	}
	badDataURIs := []string{
		"data:image/svg+xml;base64," + base64.StdEncoding.EncodeToString([]byte("<svg/>")),
		"data:image/png,raw-not-base64",
		"data:image/png;base64,!!!not-valid-base64!!!",
		"data:image/png;base64,",
		"data:text/html;base64," + base64.StdEncoding.EncodeToString([]byte("<h1>hi</h1>")),
	}
	for _, bad := range badDataURIs {
		if _, err := validateRoutedImageURL(bad, false, &routedVisionBudget{}); err == nil {
			t.Fatalf("HIGH-2: expected rejection for data URI %q", bad)
		}
	}

	// Per-image > 4 MiB decoded rejected.
	over4MiB := "data:image/png;base64," + base64.StdEncoding.EncodeToString(make([]byte, (4<<20)+1))
	if _, err := validateRoutedImageURL(over4MiB, false, &routedVisionBudget{}); err == nil {
		t.Fatal("HIGH-2: expected rejection for >4 MiB decoded data:image")
	}

	// Total decoded data:image across request > 32 MiB rejected (9 x 3.5 MiB = 31.5 MiB allowed, 10th rejected).
	threePointFiveMiB := "data:image/png;base64," + base64.StdEncoding.EncodeToString(make([]byte, 3500*1024))
	budget := &routedVisionBudget{}
	for i := 0; i < 9; i++ {
		if _, err := validateRoutedImageURL(threePointFiveMiB, false, budget); err != nil {
			t.Fatalf("HIGH-2: image %d under 32 MiB total failed: %v", i, err)
		}
	}
	if _, err := validateRoutedImageURL(threePointFiveMiB, false, budget); err == nil {
		t.Fatal("HIGH-2: expected 10th 3.5 MiB image (>32 MiB total) to be rejected")
	}

	// Total image_url count across ALL messages: 100 allowed, > 100 rejected.
	makeImageMsgs := func(count int) json.RawMessage {
		var msgs []map[string]any
		for i := 0; i < count; i++ {
			msgs = append(msgs, map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "image_url", "image_url": map[string]any{"url": validPNG}},
				},
			})
		}
		rawMsgs, _ := json.Marshal(msgs)
		return rawMsgs
	}
	if _, err := rebuildAllowlistedMessages(makeImageMsgs(100), true, false); err != nil {
		t.Fatalf("expected 100 total image_url parts across messages to pass, got %v", err)
	}
	if _, err := rebuildAllowlistedMessages(makeImageMsgs(101), true, false); err == nil {
		t.Fatal("HIGH-2: expected >100 total image_url parts across messages to be rejected")
	}

	// Message content parts cap: 128 allowed, 129 rejected.
	makeTextParts := func(count int) json.RawMessage {
		parts := make([]any, 0, count)
		for i := 0; i < count; i++ {
			parts = append(parts, map[string]any{"type": "text", "text": "p"})
		}
		rawMsgs, _ := json.Marshal([]map[string]any{{"role": "user", "content": parts}})
		return rawMsgs
	}
	if _, err := rebuildAllowlistedMessages(makeTextParts(128), true, false); err != nil {
		t.Fatalf("expected 128 content parts to pass, got %v", err)
	}
	if _, err := rebuildAllowlistedMessages(makeTextParts(129), true, false); err == nil {
		t.Fatal("expected 129 content parts to be rejected")
	}

	// M-2: 16 detail:"high" images on vision:true with image_token_bound:4096 reserve >= 16 * 4096 prompt tokens.
	makeMultiImageBody := func(count int) []byte {
		var parts []map[string]any
		for i := 0; i < count; i++ {
			parts = append(parts, map[string]any{
				"type":      "image_url",
				"image_url": map[string]any{"url": validPNG, "detail": "high"},
			})
		}
		b, _ := json.Marshal(map[string]any{
			"model":    "qwen/qwen3-vl-routed",
			"messages": []any{map[string]any{"role": "user", "content": parts}},
		})
		return b
	}
	sixteenBody := makeMultiImageBody(16)
	bound := routedPromptBound(sixteenBody, config.RouterBackendModelConfig{
		ID:              "qwen/qwen3-vl-routed",
		Vision:          true,
		ImageTokenBound: 4096,
	})
	if bound < 16*4096 {
		t.Fatalf("M-2: expected routedPromptBound >= %d for 16 high-detail images, got %d", 16*4096, bound)
	}

	// Multi-turn 100 images against 200k ContextWindow must not over-hold 409,600 tokens.
	hundredBody := makeMultiImageBody(100)
	bounded200k := routedPromptBound(hundredBody, config.RouterBackendModelConfig{
		ID:            "anthropic/claude-opus-5.5",
		Vision:        true,
		ContextWindow: 200000,
	})
	if bounded200k > 200000 || bounded200k < 100*visionMediaTokenAllowance {
		t.Fatalf("expected 100-image routedPromptBound capped within 200000 (got %d)", bounded200k)
	}
}

func TestRouterBackendPhaseBAuditHigh5AndMed1StreamValidationAndZeroUsage(t *testing.T) {
	var mode atomic.Value
	mode.Store("invalid_mid_stream")
	var upstreamHits atomic.Int32
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		switch mode.Load().(string) {
		case "invalid_mid_stream":
			// First valid delta commits HTTP 200; subsequent 2-choice chunk violates Anthropic single-choice stream invariant mid-stream.
			_, _ = io.WriteString(w, "data: {\"id\":\"s1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"first\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: {\"id\":\"s1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"a\"}},{\"index\":1,\"delta\":{\"content\":\"b\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case "missing_finish_reason":
			// Ends with [DONE] but never emitted finish_reason -> adapter.hasStreamInvalid() after [DONE].
			_, _ = io.WriteString(w, "data: {\"id\":\"s2\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case "zero_usage_then_done":
			// Emits intermediate zero usage chunk and never sends real usage -> MEDIUM-1 must omit zero usage so fallback usage populates.
			_, _ = io.WriteString(w, "data: {\"id\":\"s3\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}],\"usage\":{\"prompt_tokens\":0,\"completion_tokens\":0,\"total_tokens\":0}}\n\n")
			_, _ = io.WriteString(w, "data: {\"id\":\"s3\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}
	}))
	defer upstreamSrv.Close()

	var (
		closedMu sync.Mutex
		closed   []routedBillingCloseRequest
	)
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
			closedMu.Lock()
			closed = append(closed, req)
			closedMu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coordSrv.URL, upstreamSrv.URL)(c)
		c.RouterBackend.BreakerFailureThreshold = 2
	})
	key := createAccountAndKey(t, store, cfg, "acct-audit5")

	postMessages := func(handler http.Handler, apiKey string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Api-Key", apiKey)
		req.Header.Set("Anthropic-Version", "2023-06-01")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// HIGH-5a: mid-stream invalid chunk -> recordFailure + invalid_provider_response.
	mode.Store("invalid_mid_stream")
	rec1 := postMessages(h, key)
	if !strings.Contains(rec1.Body.String(), "invalid_provider_response") {
		t.Fatalf("HIGH-5a expected invalid_provider_response SSE error, got: %s", rec1.Body.String())
	}

	// HIGH-5b: missing finish_reason caught on [DONE] -> recordFailure (opens breaker at threshold=2) + invalid_provider_response.
	mode.Store("missing_finish_reason")
	rec2 := postMessages(h, key)
	if !strings.Contains(rec2.Body.String(), "invalid_provider_response") {
		t.Fatalf("HIGH-5b expected invalid_provider_response SSE error, got: %s", rec2.Body.String())
	}
	hitsBeforeBreakerCheck := upstreamHits.Load()
	recBreaker := postMessages(h, key)
	if recBreaker.Code != http.StatusServiceUnavailable || upstreamHits.Load() != hitsBeforeBreakerCheck {
		t.Fatalf("HIGH-5: expected open breaker (503, 0 upstream hits) after 2 invalid_provider_response streams, got %d hits %d->%d body=%s",
			recBreaker.Code, hitsBeforeBreakerCheck, upstreamHits.Load(), recBreaker.Body.String())
	}

	// Fresh harness for MEDIUM-1 zero-usage suppression test.
	h2, store2, _, cfg2 := newTestHarnessConfig(t, fakeOAuth{}, testRouterBackendConfig(coordSrv.URL, upstreamSrv.URL))
	key2 := createAccountAndKey(t, store2, cfg2, "acct-med1")
	mode.Store("zero_usage_then_done")
	rec3 := postMessages(h2, key2)
	if !strings.Contains(rec3.Body.String(), "event: message_stop") || !strings.Contains(rec3.Body.String(), `"output_tokens":64`) {
		t.Fatalf("MEDIUM-1 expected fallback output_tokens=64 on /v1/messages, got: %s", rec3.Body.String())
	}

	reqResp := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","store":false,"stream":true,"max_output_tokens":64,"input":"hi"}`))
	reqResp.Header.Set("Content-Type", "application/json")
	reqResp.Header.Set("Authorization", "Bearer "+key2)
	rec4 := httptest.NewRecorder()
	h2.ServeHTTP(rec4, reqResp)
	if !strings.Contains(rec4.Body.String(), "event: response.completed") || !strings.Contains(rec4.Body.String(), `"output_tokens":64`) {
		t.Fatalf("MEDIUM-1 expected fallback output_tokens=64 on /v1/responses, got: %s", rec4.Body.String())
	}

	closedMu.Lock()
	defer closedMu.Unlock()
	if len(closed) != 4 {
		t.Fatalf("expected 4 closes, got %d", len(closed))
	}
	if closed[0].SettleReason != "invalid_provider_response" || closed[1].SettleReason != "invalid_provider_response" {
		t.Fatalf("HIGH-5 expected invalid_provider_response settle reasons, got %+v and %+v", closed[0], closed[1])
	}
	if closed[2].SettleReason != "completed_without_usage" || closed[3].SettleReason != "completed_without_usage" {
		t.Fatalf("MEDIUM-1 expected completed_without_usage settle reasons, got %+v and %+v", closed[2], closed[3])
	}
}

func TestRouterBackendPhaseBAuditRound2ExpiredUpCtxAndStrict200(t *testing.T) {
	var primaryMode atomic.Value
	primaryMode.Store("hang")
	var fallbackHits atomic.Int32
	hangRelease := make(chan struct{})

	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch primaryMode.Load().(string) {
		case "hang":
			select {
			case <-hangRelease:
			case <-r.Context().Done():
			}
		case "502":
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, `{"error":"bad gateway"}`)
		case "202":
			w.WriteHeader(http.StatusAccepted)
		case "204":
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer primarySrv.Close()
	defer primarySrv.CloseClientConnections()
	defer close(hangRelease)

	fallbackSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fallbackHits.Add(1)
		writeJSON(w, http.StatusOK, map[string]any{
			"id": "up-fb-r2", "object": "chat.completion", "model": "fallback-id",
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "from-fallback-r2"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 4, "total_tokens": 14},
		})
	}))
	defer fallbackSrv.Close()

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
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coordSrv.URL, primarySrv.URL)(c)
		c.Timeouts.NonStreamRequestSeconds = 1
		c.RouterBackend.TimeoutSeconds = 1
		c.RouterBackend.BreakerFailureThreshold = 1
		c.RouterBackend.BreakerCooldownSeconds = 60
		c.RouterBackend.Models = []config.RouterBackendModelConfig{
			{
				ID:              "routed/r2-multi",
				UpstreamID:      "primary-id",
				MaxOutputTokens: 2048,
				ContextWindow:   131072,
				Upstreams: []config.RouterBackendUpstreamConfig{
					{BaseURL: primarySrv.URL, APIKey: "key-1", UpstreamID: "primary-id", HeaderTimeoutSeconds: 5},
					{BaseURL: fallbackSrv.URL, APIKey: "key-2", UpstreamID: "fallback-id", HeaderTimeoutSeconds: 5},
				},
			},
		}
	})
	key := createAccountAndKey(t, store, cfg, "acct-r2")

	post := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"routed/r2-multi","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// M-1: Primary hangs past shared 1s upCtx deadline -> returns 504, fallback gets 0 hits,
	// and fallback's breaker stays CLOSED even with BreakerFailureThreshold=1.
	primaryMode.Store("hang")
	rec1 := post()
	if rec1.Code != http.StatusGatewayTimeout {
		t.Fatalf("M-1 expected 504 on expired upCtx, got %d %s", rec1.Code, rec1.Body.String())
	}
	if fallbackHits.Load() != 0 {
		t.Fatalf("M-1 expected 0 fallback hits after upCtx expired, got %d", fallbackHits.Load())
	}

	// Next request with primary returning 502 must succeed via fallback (proving fallback breaker stayed CLOSED).
	primaryMode.Store("502")
	rec2 := post()
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), "from-fallback-r2") {
		t.Fatalf("M-1 expected fallback to remain healthy and return 200, got %d %s", rec2.Code, rec2.Body.String())
	}

	// LOW-1: Strict 200 OK — unexpected 202/204 from primary must NOT be treated as 200 OK;
	// use a fresh harness so primary breaker is closed.
	h2, store2, _, cfg2 := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coordSrv.URL, primarySrv.URL)(c)
		c.RouterBackend.BreakerFailureThreshold = 10
		c.RouterBackend.Models = []config.RouterBackendModelConfig{
			{
				ID:              "routed/r2-strict200",
				UpstreamID:      "primary-id",
				MaxOutputTokens: 2048,
				ContextWindow:   131072,
				Upstreams: []config.RouterBackendUpstreamConfig{
					{BaseURL: primarySrv.URL, APIKey: "key-1", UpstreamID: "primary-id"},
					{BaseURL: fallbackSrv.URL, APIKey: "key-2", UpstreamID: "fallback-id"},
				},
			},
		}
	})
	key2 := createAccountAndKey(t, store2, cfg2, "acct-r2-strict200")
	for _, code := range []string{"202", "204"} {
		primaryMode.Store(code)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"routed/r2-strict200","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key2)
		rec := httptest.NewRecorder()
		h2.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "from-fallback-r2") {
			t.Fatalf("LOW-1 primary %s expected transparent failover to fallback 200, got %d %s", code, rec.Code, rec.Body.String())
		}
	}
}

type flopMockRunner struct {
	mu    sync.Mutex
	calls []flopbridge.SessionRequest
}

func (f *flopMockRunner) RunDirectSession(ctx context.Context, req flopbridge.SessionRequest) (flopbridge.SessionResult, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	f.mu.Unlock()
	return flopbridge.SessionResult{
		Reply:            "flop-reply:" + req.Candidate.Model,
		FinishReason:     "stop",
		PromptTokens:     22,
		CompletionTokens: 6,
	}, nil
}

func TestRouterBackend_FLOPBridgeEndToEnd(t *testing.T) {
	var pub14, pub8, pub32 [32]byte
	for i := 0; i < 32; i++ {
		pub14[i] = byte(10 + i)
		pub8[i] = byte(50 + i)
		pub32[i] = byte(90 + i)
	}
	miner14, err := flopbridge.EncodeSS58(42, pub14)
	if err != nil {
		t.Fatal(err)
	}
	miner8, err := flopbridge.EncodeSS58(42, pub8)
	if err != nil {
		t.Fatal(err)
	}
	miner32, err := flopbridge.EncodeSS58(42, pub32)
	if err != nil {
		t.Fatal(err)
	}

	offerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"offer":          map[string]any{"minEscrow": "5000000000000000000"},
			"minerSignature": "0x01",
		})
	}))
	defer offerSrv.Close()

	catalogSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"miners": []map[string]any{
				{
					"account":     miner14,
					"status":      "ok",
					"active":      true,
					"keyBinding":  map[string]any{"status": "bound"},
					"model":       "qwen/qwen3-14b",
					"minEscrow":   "5000000000000000000",
					"uptime":      map[string]any{"ready24h": 1.0},
					"reliability": map[string]any{"settled": 90, "slashes": 0},
					"endpoints":   []map[string]any{{"origin": offerSrv.URL, "status": "ok"}},
				},
				{
					"account":     miner8,
					"status":      "ok",
					"active":      true,
					"keyBinding":  map[string]any{"status": "bound"},
					"model":       "qwen/qwen3-8b",
					"minEscrow":   "5000000000000000000",
					"uptime":      map[string]any{"ready24h": 1.0},
					"reliability": map[string]any{"settled": 85, "slashes": 0},
					"endpoints":   []map[string]any{{"origin": offerSrv.URL, "status": "ok"}},
				},
				{
					"account":     miner32,
					"status":      "ok",
					"active":      true,
					"keyBinding":  map[string]any{"status": "bound"},
					"model":       "qwen/qwen3-32b-fp8",
					"minEscrow":   "5000000000000000000",
					"uptime":      map[string]any{"ready24h": 1.0},
					"reliability": map[string]any{"settled": 40, "slashes": 0},
					"endpoints":   []map[string]any{{"origin": offerSrv.URL, "status": "ok"}},
				},
			},
		})
	}))
	defer catalogSrv.Close()

	bridgeCfg := flopbridge.DefaultConfig()
	bridgeCfg.APIKey = "flop-bridge-secret"
	bridgeCfg.Network = "local"
	bridgeCfg.RPCURL = "ws://127.0.0.1:9944"
	bridgeCfg.Wallet = flopbridge.WalletConfig{URI: "//Alice"}
	bridgeCfg.Runner.AllowLoopbackMiners = true
	pickerFalse := false
	bridgeCfg.Picker = flopbridge.PickerConfig{Enabled: &pickerFalse}
	bridgeCfg.FlopMesh = flopbridge.FlopMeshConfig{Enabled: &pickerFalse}
	bridgeCfg.Catalog.URL = catalogSrv.URL
	bridgeCfg.Catalog.PickURL = ""
	bridgeCfg.Catalog.TimeoutSeconds = 5

	mockRunner := &flopMockRunner{}
	bridgeHandler, err := flopbridge.NewServer(bridgeCfg, mockRunner, flopbridge.NewSafeHTTPClient(5*time.Second, true), nil)
	if err != nil {
		t.Fatalf("flopbridge.NewServer: %v", err)
	}
	bridgeSrv := httptest.NewServer(bridgeHandler)
	defer bridgeSrv.Close()

	var closeMu sync.Mutex
	var closes []map[string]any
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{
				"object": "list",
				"data":   []any{map[string]any{"id": "Qwen/Qwen3-8B", "object": "model", "owned_by": "Qwen"}},
			})
		case "/internal/routing":
			writeJSON(w, http.StatusOK, map[string]any{"sticky": map[string]any{"enabled": false, "ttl_seconds": 1800}})
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case "/v1/chat/completions":
			w.Header().Set("X-MacProvider-Settlement-No-Prior-Dispatch", "1")
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": map[string]any{"code": "no_providers", "message": "busy"}})
		case "/internal/routed-billing/admit":
			var reqBody map[string]any
			_ = json.NewDecoder(r.Body).Decode(&reqBody)
			model, _ := reqBody["model"].(string)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID:          "rh_flop_1",
				AccountID:       "acct-flop-e2e",
				RequestID:       "req-flop-1",
				Model:           model,
				NormalizedModel: strings.ToLower(model),
				Funding:         "prepaid",
				Day:             "2026-12-08",
				BoundCredits:    500,
			})
		case "/internal/routed-billing/close":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			closeMu.Lock()
			closes = append(closes, body)
			closeMu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 10})
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coordSrv.URL, bridgeSrv.URL)(c)
		c.RouterBackend.APIKey = "flop-bridge-secret"
		c.RouterBackend.TimeoutSeconds = 30
		c.RouterBackend.Models = []config.RouterBackendModelConfig{
			{
				ID:              "Qwen/Qwen3-14B",
				UpstreamID:      "qwen/qwen3-14b",
				OwnedBy:         "Qwen",
				MaxOutputTokens: 4096,
				ContextWindow:   40960,
				Reasoning:       true,
				Tools:           true,
			},
			{
				ID:              "Qwen/Qwen3-8B",
				UpstreamID:      "qwen/qwen3-8b",
				OwnedBy:         "Qwen",
				AllowSpillover:  true,
				MaxOutputTokens: 4096,
				ContextWindow:   40960,
				Reasoning:       true,
				Tools:           true,
			},
			{
				ID:              "Qwen/Qwen3-32B-FP8",
				UpstreamID:      "qwen/qwen3-32b-fp8",
				OwnedBy:         "Qwen",
				MaxOutputTokens: 4096,
				ContextWindow:   40960,
				Upstreams: []config.RouterBackendUpstreamConfig{
					{BaseURL: bridgeSrv.URL, APIKey: "flop-bridge-secret", UpstreamID: "qwen/qwen3-32b-fp8", HeaderTimeoutSeconds: 30},
				},
			},
		}
	})
	key := createAccountAndKey(t, store, cfg, "acct-flop-e2e")

	callChat := func(model string, stream bool) *httptest.ResponseRecorder {
		payload := `{"model":"` + model + `","messages":[{"role":"user","content":"ping"}],"stream":` + map[bool]string{true: "true", false: "false"}[stream] + `}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Direct FLOP-only model non-stream.
	r14 := callChat("Qwen/Qwen3-14B", false)
	if r14.Code != http.StatusOK || !strings.Contains(r14.Body.String(), "flop-reply:qwen/qwen3-14b") {
		t.Fatalf("Qwen/Qwen3-14B expected 200 FLOP reply, got %d %s", r14.Code, r14.Body.String())
	}
	// 2. Hybrid model spills cleanly from busy Mac pool -> FLOP Network.
	r8 := callChat("Qwen/Qwen3-8B", false)
	if r8.Code != http.StatusOK || !strings.Contains(r8.Body.String(), "flop-reply:qwen/qwen3-8b") {
		t.Fatalf("Qwen/Qwen3-8B spillover expected 200 FLOP reply, got %d %s", r8.Code, r8.Body.String())
	}
	// 3. Explicit upstreams[] + SSE stream.
	r32 := callChat("Qwen/Qwen3-32B-FP8", true)
	if r32.Code != http.StatusOK || !strings.Contains(r32.Body.String(), "flop-reply:qwen/qwen3-32b-fp8") || !strings.Contains(r32.Body.String(), "[DONE]") {
		t.Fatalf("Qwen/Qwen3-32B-FP8 stream expected 200 SSE + [DONE], got %d %s", r32.Code, r32.Body.String())
	}

	closeMu.Lock()
	defer closeMu.Unlock()
	if len(closes) != 3 {
		t.Fatalf("expected 3 routed billing settlements, got %d", len(closes))
	}
}

func TestRouterFlopProofStrippedAndSubmittedAsync(t *testing.T) {
	var pub [32]byte
	for i := range pub {
		pub[i] = byte(21 + i)
	}
	minerAddr, err := flopbridge.EncodeSS58(42, pub)
	if err != nil {
		t.Fatal(err)
	}

	offerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"offer":          map[string]any{"minEscrow": "5000000000000000000"},
			"minerSignature": "0x01",
		})
	}))
	defer offerSrv.Close()

	catalogSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"miners": []map[string]any{{
				"account":     minerAddr,
				"status":      "ok",
				"active":      true,
				"keyBinding":  map[string]any{"status": "bound"},
				"model":       "qwen/qwen3-14b",
				"minEscrow":   "5000000000000000000",
				"uptime":      map[string]any{"ready24h": 1.0},
				"reliability": map[string]any{"settled": 100, "slashes": 0},
				"endpoints":   []map[string]any{{"origin": offerSrv.URL, "status": "ok"}},
			}},
		})
	}))
	defer catalogSrv.Close()

	bridgeCfg := flopbridge.DefaultConfig()
	bridgeCfg.APIKey = "flop-bridge-secret"
	bridgeCfg.Network = "local"
	bridgeCfg.RPCURL = "ws://127.0.0.1:9944"
	bridgeCfg.BridgeProofSecret = "bridge-proof-secret"
	bridgeCfg.Wallet = flopbridge.WalletConfig{URI: "//Alice"}
	bridgeCfg.Runner.AllowLoopbackMiners = true
	pickerFalse := false
	bridgeCfg.Picker = flopbridge.PickerConfig{Enabled: &pickerFalse}
	bridgeCfg.FlopMesh = flopbridge.FlopMeshConfig{Enabled: &pickerFalse}
	bridgeCfg.Catalog.URL = catalogSrv.URL
	bridgeCfg.Catalog.PickURL = ""
	bridgeCfg.Catalog.TimeoutSeconds = 5

	var omitUsage atomic.Bool
	proofRunner := &proofMockRunner{}
	bridgeHandler, err := flopbridge.NewServer(bridgeCfg, proofRunner, flopbridge.NewSafeHTTPClient(5*time.Second, true), nil)
	if err != nil {
		t.Fatalf("flopbridge.NewServer: %v", err)
	}
	// Wrap bridgeHandler to also inject an extra X-Malibu-Flop-Debug header to test prefix stripping,
	// and optionally omit usage from the JSON response to exercise completed_without_usage.
	wrappedBridge := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Malibu-Flop-Debug", "must-be-stripped")
		if omitUsage.Load() {
			rec := httptest.NewRecorder()
			bridgeHandler.ServeHTTP(rec, r)
			for k, vals := range rec.Header() {
				for _, v := range vals {
					w.Header().Add(k, v)
				}
			}
			var bodyMap map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &bodyMap)
			delete(bodyMap, "usage")
			w.WriteHeader(rec.Code)
			_ = json.NewEncoder(w).Encode(bodyMap)
			return
		}
		bridgeHandler.ServeHTTP(w, r)
	})
	bridgeSrv := httptest.NewServer(wrappedBridge)
	defer bridgeSrv.Close()

	type submittedProof struct {
		Auth      string
		RequestID string `json:"request_id"`
		HoldID    string `json:"hold_id"`
		Proof     string `json:"proof"`
		Model     string `json:"model"`
	}
	submittedCh := make(chan submittedProof, 8)
	var slowSubmit atomic.Bool
	var holdSeq atomic.Int32

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case "/internal/routing":
			writeJSON(w, http.StatusOK, map[string]any{"sticky": map[string]any{"enabled": false, "ttl_seconds": 1800}})
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case "/internal/routed-billing/admit":
			n := holdSeq.Add(1)
			var reqBody map[string]any
			_ = json.NewDecoder(r.Body).Decode(&reqBody)
			model, _ := reqBody["model"].(string)
			reqID, _ := reqBody["request_id"].(string)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID:          fmt.Sprintf("rh_proof_%d", n),
				AccountID:       "acct-flop-proof",
				RequestID:       reqID,
				Model:           model,
				NormalizedModel: strings.ToLower(model),
				Funding:         "prepaid",
				Day:             "2026-12-09",
				BoundCredits:    500,
			})
		case "/internal/routed-billing/close":
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 25})
		case "/internal/flop/routed-execution":
			if slowSubmit.Load() {
				time.Sleep(150 * time.Millisecond)
			}
			var sub submittedProof
			_ = json.NewDecoder(r.Body).Decode(&sub)
			sub.Auth = r.Header.Get("Authorization")
			submittedCh <- sub
			writeJSON(w, http.StatusOK, map[string]any{"awarded_points_micro": 125000})
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coordSrv.URL, bridgeSrv.URL)(c)
		c.RouterBackend.APIKey = "flop-bridge-secret"
		c.RouterBackend.TimeoutSeconds = 30
		c.RouterBackend.FlopProofEnabled = true
		c.RouterBackend.Models = []config.RouterBackendModelConfig{{
			ID:              "Qwen/Qwen3-14B",
			UpstreamID:      "qwen/qwen3-14b",
			OwnedBy:         "Qwen",
			MaxOutputTokens: 4096,
			ContextWindow:   40960,
		}}
	})
	key := createAccountAndKey(t, store, cfg, "acct-flop-proof")

	// 1. Non-streaming with slow coordinator proof endpoint: buyer response must return
	// immediately (< 100ms) while proof is delivered asynchronously and X-Malibu-Flop-* headers are stripped.
	slowSubmit.Store(true)
	start := time.Now()
	req1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"Qwen/Qwen3-14B","messages":[{"role":"user","content":"hi"}]}`))
	req1.Header.Set("Content-Type", "application/json")
	req1.Header.Set("Authorization", "Bearer "+key)
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req1)
	elapsed := time.Since(start)
	if rec1.Code != http.StatusOK {
		t.Fatalf("non-stream status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	if elapsed >= 150*time.Millisecond {
		t.Fatalf("expected non-blocking proof submit, buyer response took %v", elapsed)
	}
	for k := range rec1.Header() {
		if strings.HasPrefix(strings.ToLower(k), "x-malibu-flop-") {
			t.Fatalf("leaked X-Malibu-Flop header to buyer: %s", k)
		}
	}
	wantReqID1 := rec1.Header().Get("X-Request-ID")
	select {
	case sub := <-submittedCh:
		if sub.Auth != "Bearer "+cfg.Coordinator.UpstreamCoordinatorBearer() ||
			wantReqID1 == "" ||
			sub.RequestID != wantReqID1 ||
			sub.HoldID != "rh_proof_1" ||
			sub.Model != "Qwen/Qwen3-14B" ||
			sub.Proof == "" {
			t.Fatalf("unexpected non-stream proof submission: %+v (wantReqID=%q)", sub, wantReqID1)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async non-stream proof submission")
	}

	// 2. Streaming SSE path also strips X-Malibu-Flop-* headers and submits proof asynchronously.
	slowSubmit.Store(false)
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"Qwen/Qwen3-14B","messages":[{"role":"user","content":"stream"}],"stream":true}`))
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set("Authorization", "Bearer "+key)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), "[DONE]") {
		t.Fatalf("stream status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	for k := range rec2.Header() {
		if strings.HasPrefix(strings.ToLower(k), "x-malibu-flop-") {
			t.Fatalf("leaked X-Malibu-Flop header to streaming buyer: %s", k)
		}
	}
	wantReqID2 := rec2.Header().Get("X-Request-ID")
	select {
	case sub := <-submittedCh:
		if wantReqID2 == "" || sub.RequestID != wantReqID2 || sub.HoldID != "rh_proof_2" || sub.Proof == "" {
			t.Fatalf("unexpected stream proof submission: %+v (wantReqID=%q)", sub, wantReqID2)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async stream proof submission")
	}

	// 3. When usage is omitted (completed_without_usage), proof must NOT be submitted.
	omitUsage.Store(true)
	req3 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"Qwen/Qwen3-14B","messages":[{"role":"user","content":"no usage"}]}`))
	req3.Header.Set("Content-Type", "application/json")
	req3.Header.Set("Authorization", "Bearer "+key)
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("no-usage status=%d body=%s", rec3.Code, rec3.Body.String())
	}
	select {
	case unexpected := <-submittedCh:
		t.Fatalf("expected no proof submission on completed_without_usage, got %+v", unexpected)
	case <-time.After(80 * time.Millisecond):
	}
}

type proofMockRunner struct{}

func (p *proofMockRunner) RunDirectSession(_ context.Context, req flopbridge.SessionRequest) (flopbridge.SessionResult, error) {
	return flopbridge.SessionResult{
		Reply:            "proof-ok:" + req.Candidate.Model,
		FinishReason:     "stop",
		PromptTokens:     18,
		CompletionTokens: 7,
		ChannelID:        "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		SettleTx:         "0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		FlopGN:           42.0,
	}, nil
}

func TestRouterBackendModelsSchemaParityDisclosureBreakerAndSpilloverGuard(t *testing.T) {
	var coordSpillHits atomic.Int32
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{
				"object": "list",
				"data": []any{
					map[string]any{
						"id":                 "meta-llama/llama-3.2-3b-instruct",
						"object":             "model",
						"created":            1716768000,
						"owned_by":           "macprovider",
						"aliases":            []any{"llama-3.2-3b-instruct"},
						"max_context_tokens": 32768,
						"hash_verified":      true,
						"hash_verification": map[string]any{
							"status":                      "all",
							"verified_provider_count":     1,
							"uncatalogued_provider_count": 0,
							"mismatch_provider_count":     0,
							"invalid_provider_count":      0,
							"catalogued":                  true,
						},
						"supported_parameters": []any{"frequency_penalty", "max_tokens", "presence_penalty", "seed", "stop", "temperature", "top_p"},
						"capabilities": map[string]any{
							"tools":           false,
							"tool_choice":     []any{},
							"reasoning":       false,
							"response_format": false,
							"vision":          false,
							"context_length":  32768,
							"ehbp":            true,
						},
					},
				},
				"tier2": map[string]any{"phase": 1, "model_hash": map[string]any{"active": true, "state": "all", "require_verified": true, "catalog_available": true}},
			})
		case "/internal/routing":
			writeJSON(w, http.StatusOK, map[string]any{
				"sticky": map[string]any{"enabled": false, "ttl_seconds": 1800},
				"tier2": map[string]any{
					"phase":         1,
					"model_hash":    map[string]any{"active": true, "state": "all"},
					"encrypted_leg": map[string]any{"state": "all", "scope": "coordinator_to_provider_only", "encrypted_provider_count": 1},
				},
			})
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{
				"pool": []map[string]any{
					{"model_id": "meta-llama/llama-3.2-3b-instruct", "state": "ready", "slots_free": 1, "slots_total": 1, "max_context_tokens": 32768, "auth_state": "bearer_validated"},
				},
			})
		case "/internal/routed-billing/admit":
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "rh_parity_1", AccountID: "acct-parity", RequestID: "r1",
				Model: "openai/gpt-6.2-astra", NormalizedModel: "gpt-6.2-astra",
				Funding: "prepaid", Day: "2026-12-07", BoundCredits: 500,
			})
		case "/internal/routed-billing/close":
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 25})
		case "/v1/chat/completions":
			coordSpillHits.Add(1)
			w.Header().Set(settlementNoPriorDispatchHeader, "1")
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": map[string]any{"type": "service_unavailable", "code": "no_provider_available", "message": "busy"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordSrv.Close()

	var upstreamHits atomic.Int32
	upPrimary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer upPrimary.Close()
	upBackup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		writeJSON(w, http.StatusOK, map[string]any{
			"id": "up2", "object": "chat.completion", "created": 1, "model": "spilled",
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "backup-ok"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 2, "total_tokens": 7},
		})
	}))
	defer upBackup.Close()
	upDown := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer upDown.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Features.EHBP.Enabled = false
		c.RouterBackend = config.RouterBackendConfig{
			Enabled:                 true,
			BaseURL:                 upPrimary.URL,
			APIKey:                  "router-secret",
			TimeoutSeconds:          10,
			MaxConcurrency:          4,
			PerModelConcurrency:     2,
			CacheKeySecret:          "cache-secret",
			BreakerFailureThreshold: 1,
			BreakerCooldownSeconds:  60,
			Models: []config.RouterBackendModelConfig{
				{
					ID:              "openai/gpt-6.2-astra",
					UpstreamID:      "openai/gpt-6.2-astra",
					OwnedBy:         "openai",
					Aliases:         []string{"astra-alias"},
					AllowSpillover:  true,
					MaxOutputTokens: 4096,
					ContextWindow:   256, // Small context window to verify spillover guard.
					Vision:          true,
					Reasoning:       true,
					Tools:           true,
					ResponseFormat:  true,
					EHBPEnabled:     true, // EHBP feature is disabled on gateway, so ehbp capability must still be omitted.
					Upstreams: []config.RouterBackendUpstreamConfig{
						{BaseURL: upPrimary.URL, APIKey: "router-secret", UpstreamID: "openai/gpt-6.2-astra"},
						{BaseURL: upBackup.URL, APIKey: "router-secret", UpstreamID: "openai/gpt-6.2-astra"},
					},
				},
				{
					ID:              "down/breaker-open-route",
					UpstreamID:      "down/breaker-open-route",
					BaseURL:         upDown.URL,
					APIKey:          "router-secret",
					MaxOutputTokens: 2048,
					ContextWindow:   8192,
				},
				{
					ID:              "meta-llama/llama-3.2-3b-instruct",
					UpstreamID:      "meta-llama/llama-3.2-3b-instruct",
					BaseURL:         upBackup.URL,
					APIKey:          "router-secret",
					AllowSpillover:  true,
					MaxOutputTokens: 2048,
					ContextWindow:   256, // Small context window & non-vision to verify spillover guards.
					Vision:          false,
				},
			},
		}
	})
	key := createAccountAndKey(t, store, cfg, "acct-parity")

	// Trip breaker on down-route (single upstream) AND on only primary upstream for gpt-6.2-astra.
	postBody := func(model string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
			fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]}`, model),
		))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}
	if rec := postBody("down/breaker-open-route"); rec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 tripping down-route breaker, got %d %s", rec.Code, rec.Body.String())
	}
	// Reset coordinator hits after failing direct call -> spillover check later expects 0 upstream hits.
	if rec := postBody("openai/gpt-6.2-astra"); rec.Code != http.StatusOK {
		t.Fatalf("expected failover to backup upstream 200, got %d %s", rec.Code, rec.Body.String())
	}
	// Configured alias must also route directly to the routed model.
	if rec := postBody("astra-alias"); rec.Code != http.StatusOK {
		t.Fatalf("expected configured alias astra-alias to route 200, got %d %s", rec.Code, rec.Body.String())
	}
	upstreamHits.Store(0)
	coordSpillHits.Store(0)

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/models status=%d body=%s", rec.Code, rec.Body.String())
	}

	var parsed map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("decode /v1/models: %v", err)
	}
	data, _ := parsed["data"].([]any)
	byID := map[string]map[string]any{}
	for _, raw := range data {
		entry, _ := raw.(map[string]any)
		if id, _ := entry["id"].(string); id != "" {
			byID[id] = entry
		}
	}
	if _, exists := byID["down/breaker-open-route"]; exists {
		t.Fatalf("breaker-open routed model leaked in /v1/models: %s", rec.Body.String())
	}
	routed, ok := byID["gpt-6.2-astra"]
	if !ok {
		t.Fatalf("partial-breaker routed model missing from /v1/models: %s", rec.Body.String())
	}
	if created, _ := routed["created"].(float64); int64(created) <= 0 {
		t.Fatalf("routed created=%v want >0", routed["created"])
	}
	if ctxLen, _ := routed["context_length"].(float64); int(ctxLen) != 256 {
		t.Fatalf("routed context_length=%v want 256", routed["context_length"])
	}
	routedCaps, _ := routed["capabilities"].(map[string]any)
	if _, hasEHBP := routedCaps["ehbp"]; hasEHBP {
		t.Fatalf("routed capabilities.ehbp should be omitted when gateway EHBP is disabled: %+v", routedCaps)
	}
	tcModes, _ := routedCaps["tool_choice"].([]any)
	if len(tcModes) != 4 {
		t.Fatalf("routed capabilities.tool_choice=%v want 4 modes", routedCaps["tool_choice"])
	}
	params, _ := routed["supported_parameters"].([]any)
	if len(params) != 12 {
		t.Fatalf("routed supported_parameters=%v want 12 entries", params)
	}
	aliases, _ := routed["aliases"].([]any)
	if len(aliases) < 2 {
		t.Fatalf("routed aliases=%v want configured alias + normalized alias", aliases)
	}

	poolEntry := byID["llama-3.2-3b-instruct"]
	if poolEntry == nil {
		t.Fatalf("pool model missing: %+v", byID)
	}
	if poolCtx, _ := poolEntry["context_length"].(float64); int(poolCtx) != 32768 {
		t.Fatalf("pool context_length=%v want 32768", poolEntry["context_length"])
	}
	poolCaps, _ := poolEntry["capabilities"].(map[string]any)
	if _, hasEHBP := poolCaps["ehbp"]; hasEHBP {
		t.Fatalf("pool capabilities.ehbp leaked when gateway EHBP disabled: %+v", poolCaps)
	}
	if _, hasMaxCtx := poolCaps["max_context_tokens"]; !hasMaxCtx {
		t.Fatalf("pool capabilities missing max_context_tokens: %+v", poolCaps)
	}

	// Tier-1 disclosure must never claim "all" while unverified routed models exist.
	disc, _ := parsed["tier1_disclosure"].(map[string]any)
	if disc["model_hash_verified"] != "partial" {
		t.Fatalf("model_hash_verified=%v want partial when pool verified + routed unverified", disc["model_hash_verified"])
	}
	if disc["provider_leg_encryption"] != "partial" {
		t.Fatalf("provider_leg_encryption=%v want partial when routed models present", disc["provider_leg_encryption"])
	}

	// Large prompt > routed ContextWindow (256) must NOT spill over to router_backend.
	largePrompt := strings.Repeat("word ", 600) // ~3000 bytes -> ~750 estimated tokens > 256 ContextWindow
	bigReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		fmt.Sprintf(`{"model":"meta-llama/llama-3.2-3b-instruct","messages":[{"role":"user","content":%q}]}`, largePrompt),
	))
	bigReq.Header.Set("Content-Type", "application/json")
	bigReq.Header.Set("Authorization", "Bearer "+key)
	bigRec := httptest.NewRecorder()
	h.ServeHTTP(bigRec, bigReq)
	if bigRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("oversized prompt should not spill over onto 256-ctx route, got status=%d body=%s", bigRec.Code, bigRec.Body.String())
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("oversized spillover hit upstream %d times, want 0", upstreamHits.Load())
	}
	if coordSpillHits.Load() != 1 {
		t.Fatalf("expected coordinator attempt on blocked spillover, hits=%d", coordSpillHits.Load())
	}

	// Vision request must NOT spill over onto a non-vision routed model.
	visReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(
		`{"model":"meta-llama/llama-3.2-3b-instruct","messages":[{"role":"user","content":[{"type":"text","text":"hi"},{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}}]}]}`,
	))
	visReq.Header.Set("Content-Type", "application/json")
	visReq.Header.Set("Authorization", "Bearer "+key)
	visRec := httptest.NewRecorder()
	h.ServeHTTP(visRec, visReq)
	if visRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("vision request should not spill over onto non-vision route, got status=%d body=%s", visRec.Code, visRec.Body.String())
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("vision spillover hit non-vision upstream %d times, want 0", upstreamHits.Load())
	}
}

func TestTier2DisclosureRoutedOnlyDowngradesAllDimensions(t *testing.T) {
	for _, tc := range []struct {
		state     string
		hasRouted bool
		hasPool   bool
		want      string
	}{
		{"all", true, false, "none"},
		{"partial", true, false, "none"},
		{"enforced", true, false, "none"},
		{"all", true, true, "partial"},
		{"enforced", true, true, "partial"},
		{"partial", true, true, "partial"},
		{"none", true, false, "none"},
		{"unsupported", true, false, "unsupported"},
		{"all", false, true, "all"},
	} {
		if got := downgradeDisclosureStateForRouted(tc.state, tc.hasRouted, tc.hasPool); got != tc.want {
			t.Fatalf("downgradeDisclosureStateForRouted(%q, routed=%v, pool=%v)=%q want %q", tc.state, tc.hasRouted, tc.hasPool, got, tc.want)
		}
	}
}

func TestRoutedBillingBalanceClampRetryAndEnforcement(t *testing.T) {
	var (
		mu               sync.Mutex
		admitReqs        []routedBillingAdmitRequest
		closeReqs        []routedBillingCloseRequest
		upBodies         []map[string]any
		clampMode        atomic.Value
		firstCode        atomic.Value
		failOnce         atomic.Bool
		failAstraAll     atomic.Bool
		close429Once     atomic.Bool
		closeRetryStatus atomic.Int32
		upstreamHit      atomic.Int64
	)
	clampMode.Store("clamp")
	firstCode.Store("insufficient_balance")

	failPrimary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		_ = json.Unmarshal(raw, &decoded)
		mu.Lock()
		upBodies = append(upBodies, decoded)
		mu.Unlock()
		if failAstraAll.Load() || failOnce.Swap(false) {
			writeError(w, http.StatusBadGateway, "server_error", "bad_gateway", "primary down")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id": "up-pri", "object": "chat.completion", "created": 1700000000, "model": "openai/gpt-6.2-astra",
			"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": "ok"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 2},
		})
	}))
	t.Cleanup(failPrimary.Close)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		upstreamHit.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		_ = json.Unmarshal(raw, &decoded)
		mu.Lock()
		upBodies = append(upBodies, decoded)
		mu.Unlock()
		if m, _ := decoded["model"].(string); strings.HasPrefix(m, "openai/gpt-6.2-astra") && failAstraAll.Load() {
			writeError(w, http.StatusBadGateway, "server_error", "bad_gateway", "astra down")
			return
		}
		if s, _ := decoded["stream"].(bool); s {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"id\":\"up-s\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id": "up-1", "object": "chat.completion", "created": 1700000000, "model": "openai/gpt-6.2-astra",
			"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": "ok"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 2},
		})
	}))
	t.Cleanup(upstream.Close)

	type legacyAdmitReq struct {
		AccountID            string `json:"account_id"`
		RequestID            string `json:"request_id"`
		Model                string `json:"model"`
		Funding              string `json:"funding"`
		Day                  string `json:"day"`
		MaxPromptTokensBound int64  `json:"max_prompt_tokens_bound"`
		MaxOutputTokensBound int64  `json:"max_output_tokens_bound"`
		KeyID                string `json:"key_id,omitempty"`
	}
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			raw, _ := io.ReadAll(r.Body)
			var req routedBillingAdmitRequest
			_ = json.Unmarshal(raw, &req)
			mu.Lock()
			admitReqs = append(admitReqs, req)
			mu.Unlock()
			mode, _ := clampMode.Load().(string)
			if req.Model == "openai/gpt-6.2-mini" {
				writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
					HoldID: "rh_mini_" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
					Model: req.Model, NormalizedModel: "gpt-6.2-mini", Funding: "prepaid", Day: req.Day,
					MaxOutputTokens: req.MaxOutputTokensBound, BoundCredits: 10_000,
				})
				return
			}
			if !req.ClampOutputTokens {
				fc, _ := firstCode.Load().(string)
				switch fc {
				case "attempt1_500":
					writeError(w, http.StatusInternalServerError, "server_error", "internal_error", "attempt1 boom")
				case "allowance_exhausted":
					writeError(w, http.StatusTooManyRequests, "insufficient_quota", "allowance_exhausted", "Daily stake allowance exhausted")
				case "key_budget_exceeded":
					writeError(w, http.StatusPaymentRequired, "insufficient_quota", "key_budget_exceeded", "Key budget exceeded")
				default:
					writeError(w, http.StatusPaymentRequired, "insufficient_balance", "insufficient_balance", "Insufficient prepaid balance")
				}
				return
			}
			switch mode {
			case "old_coordinator_400":
				dec := json.NewDecoder(bytes.NewReader(raw))
				dec.DisallowUnknownFields()
				if dec.Decode(new(legacyAdmitReq)) != nil {
					writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Invalid JSON request body")
					return
				}
			case "retry_500":
				writeError(w, http.StatusInternalServerError, "server_error", "internal_error", "boom")
			case "invalid_zero_bound":
				writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
					HoldID: "rh_bad_zero", AccountID: req.AccountID, RequestID: req.RequestID,
					Model: req.Model, NormalizedModel: "gpt-6.2-astra", Funding: "prepaid", Day: req.Day,
					MaxOutputTokens: 0, BoundCredits: 100,
				})
			case "invalid_over_bound":
				writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
					HoldID: "rh_bad_over", AccountID: req.AccountID, RequestID: req.RequestID,
					Model: req.Model, NormalizedModel: "gpt-6.2-astra", Funding: "prepaid", Day: req.Day,
					MaxOutputTokens: req.MaxOutputTokensBound + 1, BoundCredits: 100,
				})
			default:
				holdID := req.HoldID
				if holdID == "" {
					holdID = "rh_clamped_" + req.RequestID
				}
				writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
					HoldID: holdID, AccountID: req.AccountID, RequestID: req.RequestID,
					Model: req.Model, NormalizedModel: "gpt-6.2-astra", Funding: "prepaid", Day: req.Day,
					MaxOutputTokens: 4096, BoundCredits: 500_000,
				})
			}
		case routedBillingClosePath:
			var req routedBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			closeReqs = append(closeReqs, req)
			mu.Unlock()
			if close429Once.Swap(false) {
				writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "rate_limited", "slow down")
				return
			}
			if st := int(closeRetryStatus.Load()); st != 0 {
				if st == http.StatusNotFound {
					writeError(w, st, "server_error", "routed_hold_not_found", "retry later")
				} else {
					writeError(w, st, "invalid_request_error", "bad_close_request", "cannot close inline")
				}
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 0})
		default:
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		}
	}))
	t.Cleanup(coord.Close)

	jnl, err := journal.Open(journal.Options{Dir: t.TempDir(), Fsync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer jnl.Close()

	h, st, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coord.URL
		c.Coordinator.OperatorURL = coord.URL
		c.Features.ResponsesAPIEnabled = true
		c.RouterBackend.Enabled = true
		c.RouterBackend.TimeoutSeconds = 5
		c.RouterBackend.Models = []config.RouterBackendModelConfig{
			{
				ID: "openai/gpt-6.2-astra", UpstreamID: "openai/gpt-6.2-astra",
				MaxOutputTokens: 128000, ContextWindow: 400000,
				Upstreams: []config.RouterBackendUpstreamConfig{
					{BaseURL: failPrimary.URL, APIKey: "k1", UpstreamID: "openai/gpt-6.2-astra-pri"},
					{BaseURL: upstream.URL, APIKey: "k2", UpstreamID: "openai/gpt-6.2-astra-bak"},
				},
			},
			{
				ID: "openai/gpt-6.2-mini", UpstreamID: "openai/gpt-6.2-mini",
				MaxOutputTokens: 16384, ContextWindow: 128000,
				Upstreams: []config.RouterBackendUpstreamConfig{
					{BaseURL: upstream.URL, APIKey: "k3", UpstreamID: "openai/gpt-6.2-mini"},
				},
			},
		}
	}, WithSettlementJournal(jnl))
	key := createAccountAndKey(t, st, cfg, "acct-clamp-gw")

	postWithHeaders := func(path, body string, hdrs map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	post := func(path, body string) *httptest.ResponseRecorder {
		return postWithHeaders(path, body, nil)
	}

	// 1. Failover leg + /v1/chat/completions omitting max_tokens clamps to 4096 on both legs.
	failOnce.Store(true)
	if rec := post("/v1/chat/completions", `{"model":"openai/gpt-6.2-astra","messages":[{"role":"user","content":"hi"}]}`); rec.Code != http.StatusOK {
		t.Fatalf("chat clamped status=%d body=%s", rec.Code, rec.Body.String())
	}
	// 2. /v1/responses non-stream and stream (missing usage) echo clamped max_output_tokens=4096 and settle at 4096.
	recResp := post("/v1/responses", `{"model":"openai/gpt-6.2-astra","store":false,"input":"hi"}`)
	if recResp.Code != http.StatusOK || !strings.Contains(recResp.Body.String(), `"max_output_tokens":4096`) {
		t.Fatalf("responses clamped status=%d body=%s", recResp.Code, recResp.Body.String())
	}
	recStream := post("/v1/responses", `{"model":"openai/gpt-6.2-astra","store":false,"stream":true,"input":"hi"}`)
	if recStream.Code != http.StatusOK || !strings.Contains(recStream.Body.String(), `"max_output_tokens":4096`) || !strings.Contains(recStream.Body.String(), `"output_tokens":4096`) {
		t.Fatalf("responses stream clamped status=%d body=%s", recStream.Code, recStream.Body.String())
	}
	mu.Lock()
	if len(admitReqs) != 6 || !routedHoldIDPattern.MatchString(admitReqs[0].HoldID) || admitReqs[0].ClampOutputTokens ||
		!admitReqs[1].ClampOutputTokens || !strings.HasPrefix(admitReqs[1].HoldID, "rh_") || admitReqs[1].HoldID == admitReqs[0].HoldID ||
		admitReqs[0].RequestID != admitReqs[1].RequestID {
		t.Fatalf("unexpected admit retry sequence: %+v", admitReqs)
	}
	for i, b := range upBodies {
		if mct, _ := b["max_completion_tokens"].(float64); int64(mct) != 4096 {
			t.Fatalf("upstream[%d] max_completion_tokens=%v want 4096", i, b["max_completion_tokens"])
		}
	}
	lastClose := closeReqs[len(closeReqs)-1]
	if !lastClose.UseBound || lastClose.CompletionTokens != 4096 {
		t.Fatalf("stream missing-usage close=%+v want UseBound=true CompletionTokens=4096", lastClose)
	}
	mu.Unlock()

	// 3. allowance_exhausted and key_budget_exceeded initial refusals also retry with ClampOutputTokens=true.
	for _, code := range []string{"allowance_exhausted", "key_budget_exceeded"} {
		firstCode.Store(code)
		if rec := post("/v1/chat/completions", `{"model":"openai/gpt-6.2-astra","messages":[{"role":"user","content":"hi"}]}`); rec.Code != http.StatusOK {
			t.Fatalf("%s clamped retry status=%d body=%s", code, rec.Code, rec.Body.String())
		}
	}
	firstCode.Store("insufficient_balance")

	// 4. Rolling-deploy compatibility: strict DisallowUnknownFields 400 on retry preserves 402 insufficient_balance.
	hitsBefore := upstreamHit.Load()
	clampMode.Store("old_coordinator_400")
	recOld := post("/v1/chat/completions", `{"model":"openai/gpt-6.2-astra","messages":[{"role":"user","content":"hi"}]}`)
	if recOld.Code != http.StatusPaymentRequired {
		t.Fatalf("old coordinator 400 fallback expected 402, got %d body=%s", recOld.Code, recOld.Body.String())
	}
	assertErrorCode(t, recOld.Body.String(), "insufficient_balance")

	// 5. Ambiguous retry 500 cancels by generated HoldID at zero credits and returns 503.
	clampMode.Store("retry_500")
	mu.Lock()
	closesBefore := len(closeReqs)
	admitBefore5 := len(admitReqs)
	mu.Unlock()
	rec500 := post("/v1/chat/completions", `{"model":"openai/gpt-6.2-astra","messages":[{"role":"user","content":"hi"}]}`)
	if rec500.Code != http.StatusServiceUnavailable {
		t.Fatalf("retry 500 expected 503, got %d body=%s", rec500.Code, rec500.Body.String())
	}
	mu.Lock()
	if len(closeReqs) <= closesBefore || len(admitReqs) <= admitBefore5+1 {
		mu.Unlock()
		t.Fatalf("expected close and admit retry calls: closes=%d admits=%d", len(closeReqs), len(admitReqs))
	}
	ambigHoldID := admitReqs[len(admitReqs)-1].HoldID
	ambig := closeReqs[len(closeReqs)-1]
	if ambigHoldID == "" || ambig.HoldID != ambigHoldID || ambig.UseBound || ambig.SettleReason != "admit_retry_ambiguous" {
		t.Fatalf("expected zero-credit cancel by clampHoldID %q, got %+v", ambigHoldID, ambig)
	}
	mu.Unlock()

	// 6. Fail-closed guard: invalid clamped MaxOutputTokens (0 or > requested) closes hold at 0 and returns 503.
	for _, mode := range []string{"invalid_zero_bound", "invalid_over_bound"} {
		clampMode.Store(mode)
		mu.Lock()
		closesBefore := len(closeReqs)
		mu.Unlock()
		recBad := post("/v1/chat/completions", `{"model":"openai/gpt-6.2-astra","messages":[{"role":"user","content":"hi"}]}`)
		if recBad.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s expected 503, got %d body=%s", mode, recBad.Code, recBad.Body.String())
		}
		assertErrorCode(t, recBad.Body.String(), "routed_billing_unavailable")
		mu.Lock()
		if len(closeReqs) != closesBefore+1 || closeReqs[len(closeReqs)-1].SettleReason != "invalid_clamped_admit" || closeReqs[len(closeReqs)-1].UseBound {
			t.Fatalf("%s expected zero-credit close invalid_clamped_admit, got %+v", mode, closeReqs)
		}
		mu.Unlock()
		if upstreamHit.Load() != hitsBefore {
			t.Fatalf("%s hit upstream", mode)
		}
	}

	// 7. Attempt 1 500 sends 0 closes and journals one zero cancel of its own hold id
	// (journalAmbiguousAdmitCancel, sent by recovery after the grace window); Attempt 2 500 + close 503/404 journals
	// EffectRoutedClose by clampHoldID (skipped within grace window, safe across X-Request-ID reuse),
	// while empty RoutedHoldID still quarantines.
	firstCode.Store("attempt1_500")
	mu.Lock()
	closesBefore = len(closeReqs)
	mu.Unlock()
	if rec := post("/v1/chat/completions", `{"model":"openai/gpt-6.2-astra","messages":[{"role":"user","content":"hi"}]}`); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("attempt1_500 expected 503, got %d", rec.Code)
	}
	mu.Lock()
	if len(closeReqs) != closesBefore {
		mu.Unlock()
		t.Fatalf("attempt1_500 must not send close or journal, got %d new closes", len(closeReqs)-closesBefore)
	}
	mu.Unlock()
	firstCode.Store("insufficient_balance")

	recSrv := New(cfg, st, fakeOAuth{}, WithNow(fixedNow), WithSettlementJournal(jnl))
	defer recSrv.StopBackgroundLoops()

	const (
		reqIDAmbig503 = "00000000-0000-4000-8000-000000000503"
		reqIDAmbig404 = "00000000-0000-4000-8000-000000000404"
	)
	clampMode.Store("retry_500")
	closeRetryStatus.Store(http.StatusServiceUnavailable)
	if rec := postWithHeaders("/v1/chat/completions", `{"model":"openai/gpt-6.2-astra","messages":[{"role":"user","content":"hi"}]}`, map[string]string{"X-Request-ID": reqIDAmbig503}); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("retry_500 + close 503 expected 503, got %d", rec.Code)
	}
	closeRetryStatus.Store(http.StatusNotFound)
	if rec := postWithHeaders("/v1/chat/completions", `{"model":"openai/gpt-6.2-astra","messages":[{"role":"user","content":"hi"}]}`, map[string]string{"X-Request-ID": reqIDAmbig404}); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("retry_500 + close 404 expected 503, got %d", rec.Code)
	}
	mu.Lock()
	ambig404Admit := admitReqs[len(admitReqs)-1]
	ambig404HoldID := ambig404Admit.HoldID
	if ambig404Admit.RequestID != reqIDAmbig404 {
		mu.Unlock()
		t.Fatalf("expected X-Request-ID %q preserved on admit, got %q", reqIDAmbig404, ambig404Admit.RequestID)
	}
	mu.Unlock()
	closeRetryStatus.Store(0)

	// Periodic, startup, and peer recovery within grace all skip admit_retry_ambiguous entries rather than sealing on 404 early.
	sumPeriodic, err := recSrv.RecoverSettlementJournal(context.Background(), 10)
	if err != nil || sumPeriodic.Skipped < 2 || sumPeriodic.Settled != 0 {
		t.Fatalf("periodic recovery within grace expected Skipped>=2 Settled=0, got %+v err=%v", sumPeriodic, err)
	}
	sumStartupGrace, err := recSrv.RecoverSettlementJournalStartup(context.Background(), 10)
	if err != nil || sumStartupGrace.Skipped < 2 || sumStartupGrace.Settled != 0 {
		t.Fatalf("startup recovery within grace expected Skipped>=2 Settled=0, got %+v err=%v", sumStartupGrace, err)
	}
	sumPeerGrace, err := recSrv.RecoverPeerSettlementJournal(context.Background(), jnl, 10)
	if err != nil || sumPeerGrace.Skipped < 2 || sumPeerGrace.Settled != 0 {
		t.Fatalf("peer recovery within grace expected Skipped>=2 Settled=0, got %+v err=%v", sumPeerGrace, err)
	}
	// Buyer retry reusing X-Request-ID=reqIDAmbig404 receives the same RequestID with a distinct HoldID != ambig404HoldID,
	// and when its inline close fails (503 -> writes EffectRoutedClose), the hold-scoped admit_retry_ambiguous key never shadows it.
	clampMode.Store("clamp")
	closeRetryStatus.Store(http.StatusServiceUnavailable)
	if rec := postWithHeaders("/v1/chat/completions", `{"model":"openai/gpt-6.2-astra","messages":[{"role":"user","content":"hi"}]}`, map[string]string{"X-Request-ID": reqIDAmbig404}); rec.Code != http.StatusOK {
		t.Fatalf("reused X-Request-ID retry failed: %d body=%s", rec.Code, rec.Body.String())
	}
	closeRetryStatus.Store(0)
	mu.Lock()
	retryAdmit := admitReqs[len(admitReqs)-1]
	retryHoldID := retryAdmit.HoldID
	closesBeforeRec := len(closeReqs)
	if retryAdmit.RequestID != reqIDAmbig404 || retryHoldID == "" || retryHoldID == ambig404HoldID {
		mu.Unlock()
		t.Fatalf("expected same RequestID %q with distinct HoldID vs %q, got admit=%+v", reqIDAmbig404, ambig404HoldID, retryAdmit)
	}
	mu.Unlock()

	if err := jnl.WriteEffect(journal.Record{
		Version: journal.RecordVersion, Kind: journal.KindEffect,
		AccountID: "acct-clamp-gw", RequestID: "req-missing-hold", Effect: journal.EffectRoutedClose,
		WrittenAtUnixMS: fixedNow().UnixMilli(), RoutedSettleReason: "completed",
	}); err != nil {
		t.Fatal(err)
	}
	recSrvAfterGrace := New(cfg, st, fakeOAuth{}, WithNow(func() time.Time { return fixedNow().Add(5 * time.Minute) }), WithSettlementJournal(jnl))
	defer recSrvAfterGrace.StopBackgroundLoops()
	sumRec, err := recSrvAfterGrace.RecoverSettlementJournal(context.Background(), 10)
	// Settled: the attempt-1 500 zero cancel, the two attempt-2 cancels and the retry's close.
	if err != nil || sumRec.Settled != 4 || sumRec.Quarantined != 1 {
		t.Fatalf("post-grace journal recovery ambiguous(503+404)+retry+missing: got %+v err=%v", sumRec, err)
	}
	mu.Lock()
	foundRetryRedrive := false
	for _, c := range closeReqs[closesBeforeRec:] {
		if c.HoldID == retryHoldID && c.PromptTokens == 10 && c.CompletionTokens == 2 && c.SettleReason == "completed" {
			foundRetryRedrive = true
			break
		}
	}
	mu.Unlock()
	if !foundRetryRedrive {
		t.Fatalf("expected measured journal close redrive for retryHoldID %q", retryHoldID)
	}

	// 8. /v1/responses models fallback resets clamped max_output_tokens before Candidate 2.
	clampMode.Store("clamp")
	failAstraAll.Store(true)
	recFB := post("/v1/responses", `{"models":["openai/gpt-6.2-astra","openai/gpt-6.2-mini"],"max_output_tokens":8192,"store":false,"input":"hi"}`)
	failAstraAll.Store(false)
	if recFB.Code != http.StatusOK || !strings.Contains(recFB.Body.String(), `"max_output_tokens":8192`) {
		t.Fatalf("responses fallback must restore max_output_tokens=8192, got %d body=%s", recFB.Code, recFB.Body.String())
	}

	// 9. cancelPreDispatchRoutedHold retries transient 429 once (2 closes, 0 journal writes),
	// whereas terminal non-404/409 4xx (e.g. 400) breaks after 1 close attempt and journals EffectRoutedClose.
	clampMode.Store("retry_500")
	close429Once.Store(true)
	mu.Lock()
	closesBefore429 := len(closeReqs)
	mu.Unlock()
	const reqIDCancel429 = "00000000-0000-4000-8000-000000000429"
	if rec := postWithHeaders("/v1/chat/completions", `{"model":"openai/gpt-6.2-astra","messages":[{"role":"user","content":"hi"}]}`, map[string]string{"X-Request-ID": reqIDCancel429}); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("retry_500 + close 429 expected 503, got %d", rec.Code)
	}
	mu.Lock()
	gotCloses429 := len(closeReqs) - closesBefore429
	mu.Unlock()
	if gotCloses429 != 2 {
		t.Fatalf("cancelPreDispatchRoutedHold on transient 429 expected 2 close attempts, got %d", gotCloses429)
	}
	if scanAfter429, err := jnl.Scan(); err != nil {
		t.Fatal(err)
	} else {
		for _, r := range scanAfter429.Unsealed {
			if strings.HasPrefix(r.RequestID, reqIDCancel429+":hold:") {
				t.Fatalf("succeeded 429 retry must not leave pending journal record: %+v", r)
			}
		}
	}

	closeRetryStatus.Store(http.StatusBadRequest)
	mu.Lock()
	closesBefore400 := len(closeReqs)
	mu.Unlock()
	const reqIDCancel400 = "00000000-0000-4000-8000-000000000400"
	if rec := postWithHeaders("/v1/chat/completions", `{"model":"openai/gpt-6.2-astra","messages":[{"role":"user","content":"hi"}]}`, map[string]string{"X-Request-ID": reqIDCancel400}); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("retry_500 + close 400 expected 503, got %d", rec.Code)
	}
	closeRetryStatus.Store(0)
	mu.Lock()
	gotCloses400 := len(closeReqs) - closesBefore400
	mu.Unlock()
	if gotCloses400 != 1 {
		t.Fatalf("cancelPreDispatchRoutedHold on terminal 400 expected 1 close attempt, got %d", gotCloses400)
	}
	scanAfter400, err := jnl.Scan()
	if err != nil {
		t.Fatal(err)
	}
	found400Journal := false
	for _, r := range scanAfter400.Unsealed {
		if strings.HasPrefix(r.RequestID, reqIDCancel400+":hold:") && r.Effect == journal.EffectRoutedClose && r.RoutedSettleReason == "admit_retry_ambiguous" {
			found400Journal = true
			break
		}
	}
	if !found400Journal {
		t.Fatalf("terminal 400 cancel must journal EffectRoutedClose, got unsealed=%+v", scanAfter400.Unsealed)
	}
}

func TestMergeRouterBackendModelsHidesOfflineAndOmitsHybridLocalCaps(t *testing.T) {
	now := time.Date(2026, 12, 28, 7, 0, 0, 0, time.UTC)
	mkServer := func(enabled bool) *Server {
		cfg := config.Config{
			RouterBackend: config.RouterBackendConfig{
				Enabled:                 enabled,
				BaseURL:                 "https://router.example",
				APIKey:                  "test-key",
				BreakerFailureThreshold: 1,
				BreakerCooldownSeconds:  60,
				Models: []config.RouterBackendModelConfig{
					{
						ID:              "org/upgraded-model",
						UpstreamID:      "org/upgraded-model",
						MaxOutputTokens: 4096,
						ContextWindow:   65536,
					},
					{
						ID:              "org/hybrid-healthy",
						UpstreamID:      "org/hybrid-healthy",
						MaxOutputTokens: 4096,
						ContextWindow:   65536,
					},
					{
						ID:              "org/hybrid-broken",
						UpstreamID:      "org/hybrid-broken",
						BaseURL:         "https://broken-hybrid.example",
						MaxOutputTokens: 4096,
						ContextWindow:   65536,
					},
					{
						ID:              "org/live-alias-target",
						UpstreamID:      "org/live-alias-target",
						Aliases:         []string{"shared-offline-alias"},
						MaxOutputTokens: 4096,
						ContextWindow:   65536,
					},
				},
			},
		}
		mgr := newRouterBackendManager(cfg.RouterBackend, "secret", 5*time.Second)
		if mgr != nil {
			mgr.recordFailure("https://broken-hybrid.example", now)
		}
		return &Server{
			cfg:           cfg,
			routerBackend: mgr,
			createdAt:     now.Unix(),
			now:           func() time.Time { return now },
		}
	}

	makeBody := func() (map[string]any, map[string]any) {
		hybridHealthy := map[string]any{
			"id":                   "org/hybrid-healthy",
			"object":               "model",
			"available":            true,
			"provider_count":       float64(1),
			"ready_provider_count": float64(1),
			"total_slots":          float64(8),
			"slots_free":           float64(4),
			"context_length":       float64(131072),
		}
		return map[string]any{
			"object": "list",
			"data": []any{
				map[string]any{
					"id":             "org/offline-no-fallback",
					"object":         "model",
					"available":      false,
					"provider_count": float64(0),
					"total_slots":    float64(0),
					"aliases":        []any{"shared-offline-alias"},
				},
				map[string]any{
					"id":             "org/offline-with-provider",
					"object":         "model",
					"available":      false,
					"provider_count": float64(1),
					"total_slots":    float64(2),
				},
				map[string]any{
					"id":             "org/upgraded-model",
					"object":         "model",
					"available":      false,
					"provider_count": float64(0),
					"total_slots":    float64(0),
				},
				hybridHealthy,
				map[string]any{
					"id":                   "org/hybrid-broken",
					"object":               "model",
					"available":            true,
					"provider_count":       float64(2),
					"ready_provider_count": float64(2),
					"total_slots":          float64(6),
					"slots_free":           float64(3),
				},
			},
		}, hybridHealthy
	}

	indexByID := func(body map[string]any) map[string]map[string]any {
		out := map[string]map[string]any{}
		for _, raw := range body["data"].([]any) {
			m := raw.(map[string]any)
			out[m["id"].(string)] = m
		}
		return out
	}

	// Default buyer/public /v1/models (poolID == "", router_backend enabled).
	srv := mkServer(true)
	body, origHybridHealthy := makeBody()
	srv.mergeRouterBackendModels(body, "", false)
	byID := indexByID(body)

	// 1. Offline zero-provider entry with no routed fallback is omitted, and its alias does not block live routed entries.
	if _, exists := byID["org/offline-no-fallback"]; exists {
		t.Fatalf("expected offline zero-provider entry to be omitted: %+v", byID["org/offline-no-fallback"])
	}
	liveAliasTarget := byID["org/live-alias-target"]
	if liveAliasTarget == nil {
		t.Fatalf("expected org/live-alias-target to be present: %+v", byID)
	}
	var gotAliases []string
	if rawAliases, ok := liveAliasTarget["aliases"].([]string); ok {
		gotAliases = rawAliases
	} else if rawAliases, ok := liveAliasTarget["aliases"].([]any); ok {
		for _, a := range rawAliases {
			if s, ok := a.(string); ok {
				gotAliases = append(gotAliases, s)
			}
		}
	}
	if !slices.Contains(gotAliases, "shared-offline-alias") {
		t.Fatalf("omitted offline entry alias blocked live routed entry: %+v", liveAliasTarget["aliases"])
	}
	// Non-zero provider count with available:false is preserved.
	if offWithProv, exists := byID["org/offline-with-provider"]; !exists || offWithProv["provider_count"] != float64(1) {
		t.Fatalf("expected offline entry with provider_count>0 to remain intact: %+v", offWithProv)
	}

	// 2. Offline zero-provider entry with healthy routed fallback is upgraded to available/routed.
	upgraded := byID["org/upgraded-model"]
	if upgraded == nil || upgraded["available"] != true || upgraded["routed"] != true {
		t.Fatalf("expected offline entry with healthy fallback to be upgraded: %+v", upgraded)
	}

	// 3. Active hybrid entry matched to healthy routed model omits local-only capacity fields without mutating caller map.
	hybrid := byID["org/hybrid-healthy"]
	if hybrid == nil || hybrid["available"] != true || hybrid["context_length"] != float64(131072) {
		t.Fatalf("expected active hybrid entry to keep available and non-cap fields: %+v", hybrid)
	}
	for _, field := range []string{"provider_count", "ready_provider_count", "total_slots", "slots_free"} {
		if _, exists := hybrid[field]; exists {
			t.Fatalf("expected hybrid entry with healthy fallback to omit %s: %+v", field, hybrid)
		}
		if _, exists := origHybridHealthy[field]; !exists {
			t.Fatalf("mergeRouterBackendModels mutated caller-owned map field %s", field)
		}
	}

	// 4. Active hybrid entry whose routed breakers are all open retains local capacity fields.
	broken := byID["org/hybrid-broken"]
	if broken == nil || broken["provider_count"] != float64(2) || broken["ready_provider_count"] != float64(2) || broken["total_slots"] != float64(6) || broken["slots_free"] != float64(3) {
		t.Fatalf("expected hybrid entry with all breakers open to retain local capacity fields: %+v", broken)
	}

	// 5. Explicit poolID != "" and router_backend.enabled == false remain unchanged.
	poolBody, _ := makeBody()
	srv.mergeRouterBackendModels(poolBody, "pool-123", false)
	poolByID := indexByID(poolBody)
	if _, exists := poolByID["org/offline-no-fallback"]; !exists {
		t.Fatalf("pool-selected /v1/models must keep offline coordinator entries")
	}
	if poolByID["org/hybrid-healthy"]["provider_count"] != float64(1) || poolByID["org/hybrid-healthy"]["total_slots"] != float64(8) {
		t.Fatalf("pool-selected /v1/models must keep local capacity fields: %+v", poolByID["org/hybrid-healthy"])
	}

	disabledSrv := mkServer(false)
	disabledBody, _ := makeBody()
	disabledSrv.mergeRouterBackendModels(disabledBody, "", false)
	disabledByID := indexByID(disabledBody)
	if _, exists := disabledByID["org/offline-no-fallback"]; !exists {
		t.Fatalf("disabled router_backend must keep offline coordinator entries")
	}
	if disabledByID["org/hybrid-healthy"]["provider_count"] != float64(1) || disabledByID["org/hybrid-healthy"]["total_slots"] != float64(8) {
		t.Fatalf("disabled router_backend must keep local capacity fields: %+v", disabledByID["org/hybrid-healthy"])
	}
}

func TestMergeRouterBackendModelsEdgeCasesRound2(t *testing.T) {
	now := time.Date(2026, 12, 28, 7, 0, 0, 0, time.UTC)
	cfg := config.Config{
		RouterBackend: config.RouterBackendConfig{
			Enabled:                 true,
			BaseURL:                 "https://router.example",
			APIKey:                  "test-key",
			BreakerFailureThreshold: 1,
			BreakerCooldownSeconds:  60,
			Models: []config.RouterBackendModelConfig{
				{ID: "org/dup", UpstreamID: "org/dup", MaxOutputTokens: 4096, ContextWindow: 65536},
				{ID: "malibu/norm-model", UpstreamID: "malibu/norm-model", MaxOutputTokens: 4096, ContextWindow: 65536},
				{ID: "org/offline-broken", UpstreamID: "org/offline-broken", BaseURL: "https://broken.example", MaxOutputTokens: 4096, ContextWindow: 65536},
				{ID: "org/alias-thief", UpstreamID: "org/alias-thief", Aliases: []string{"org/offline-broken"}, MaxOutputTokens: 4096, ContextWindow: 65536},
				{ID: "org/no-avail-field", UpstreamID: "org/no-avail-field", MaxOutputTokens: 4096, ContextWindow: 65536},
			},
		},
	}
	mgr := newRouterBackendManager(cfg.RouterBackend, "secret", 5*time.Second)
	mgr.recordFailure("https://broken.example", now)
	srv := &Server{
		cfg:           cfg,
		routerBackend: mgr,
		createdAt:     now.Unix(),
		now:           func() time.Time { return now },
	}

	classEntry := map[string]any{
		"id":             "fast-class",
		"object":         "model",
		"objective":      "fast",
		"available":      false,
		"provider_count": float64(0),
		"total_slots":    float64(0),
		"members":        []any{"Org/Dup", "org/offline-broken"},
	}
	origData := []any{
		classEntry,
		map[string]any{"id": "org/offline-missing-count", "object": "model", "available": false},
		map[string]any{"id": "org/offline-str-count", "object": "model", "available": false, "provider_count": "0"},
		map[string]any{"id": "org/offline-frac-count", "object": "model", "available": false, "provider_count": 0.5},
		map[string]any{"id": "org/offline-uint64-count", "object": "model", "available": false, "provider_count": uint64(2)},
		map[string]any{"id": "org/offline-broken", "object": "model", "available": false, "provider_count": float64(0)},
		map[string]any{"id": "Org/Dup", "object": "model", "available": true, "provider_count": float64(2), "total_slots": float64(4)},
		map[string]any{"id": "org/dup", "object": "model", "available": false, "provider_count": float64(0)},
		map[string]any{"id": "mlx-community/norm-model-4bit", "object": "model", "available": false, "provider_count": float64(0)},
		map[string]any{"id": "openai/norm-model-8bit", "object": "model", "available": true, "provider_count": float64(3), "total_slots": float64(9)},
		map[string]any{"id": "org/no-avail-field", "object": "model", "provider_count": float64(1), "total_slots": float64(5)},
	}
	origFirstID := origData[0].(map[string]any)["id"]
	origDataCap := append([]any(nil), origData...)
	body := map[string]any{"object": "list", "data": origData}
	srv.mergeRouterBackendModels(body, "", false)

	// Input slice backing array must not be modified.
	for i := range origDataCap {
		if origData[i].(map[string]any)["id"] != origDataCap[i].(map[string]any)["id"] {
			t.Fatalf("caller input slice mutated at index %d", i)
		}
	}
	if origData[0].(map[string]any)["id"] != origFirstID {
		t.Fatal("caller input class entry id mutated")
	}

	data := body["data"].([]any)
	byID := map[string]map[string]any{}
	counts := map[string]int{}
	for _, raw := range data {
		m := raw.(map[string]any)
		id := m["id"].(string)
		byID[id] = m
		counts[strings.ToLower(id)]++
	}

	// 1. Routing-class entry preserved and dangling offline member pruned without mutating caller map.
	gotClass := byID["fast-class"]
	if gotClass == nil {
		t.Fatalf("expected routing-class entry to be preserved: %+v", byID)
	}
	if gotMembers := extractStringSlice(gotClass["members"]); !slices.Equal(gotMembers, []string{"Org/Dup"}) {
		t.Fatalf("expected fast-class members pruned to [Org/Dup], got %+v", gotClass["members"])
	}
	if origMembers := extractStringSlice(classEntry["members"]); len(origMembers) != 2 {
		t.Fatalf("caller-owned class entry members mutated: %+v", origMembers)
	}

	// 2. Missing/malformed/non-integer/uint64 provider_count entries are preserved.
	for _, keepID := range []string{
		"org/offline-missing-count",
		"org/offline-str-count",
		"org/offline-frac-count",
		"org/offline-uint64-count",
	} {
		if _, exists := byID[keepID]; !exists {
			t.Fatalf("expected %s to be preserved when provider_count is not explicit integer 0", keepID)
		}
	}

	// 3. Offline zero-provider entry with all breakers open is omitted, and its primary ID stays reserved.
	if _, exists := byID["org/offline-broken"]; exists {
		t.Fatalf("expected offline entry with all breakers open to be omitted: %+v", byID["org/offline-broken"])
	}
	if thief := byID["org/alias-thief"]; thief == nil {
		t.Fatal("expected org/alias-thief to be present")
	} else if slices.ContainsFunc(extractStringSlice(thief["aliases"]), func(a string) bool { return strings.EqualFold(a, "org/offline-broken") }) {
		t.Fatalf("alias-thief claimed broken primary id org/offline-broken: %+v", thief["aliases"])
	}

	// 4. Duplicate active+offline sharing lowercase ID emits ONE active row with caps stripped.
	if counts["org/dup"] != 1 {
		t.Fatalf("expected 1 org/dup entry, got %d (%+v)", counts["org/dup"], byID)
	}
	if dup := byID["Org/Dup"]; dup == nil || dup["provider_count"] != nil || dup["total_slots"] != nil {
		t.Fatalf("expected Org/Dup to have local caps stripped: %+v", dup)
	}

	// 5. Duplicate offline+active sharing normalized ID omits offline row and strips active row caps.
	if _, exists := byID["mlx-community/norm-model-4bit"]; exists {
		t.Fatalf("expected duplicate offline mlx-community/norm-model-4bit to be omitted")
	}
	if normB := byID["openai/norm-model-8bit"]; normB == nil || normB["provider_count"] != nil || normB["total_slots"] != nil {
		t.Fatalf("expected openai/norm-model-8bit to have local caps stripped: %+v", normB)
	}

	// 6. Active hybrid entry with omitted available field strips local caps.
	if noAvail := byID["org/no-avail-field"]; noAvail == nil || noAvail["provider_count"] != nil || noAvail["total_slots"] != nil {
		t.Fatalf("expected org/no-avail-field to have local caps stripped: %+v", noAvail)
	}
}

func TestChatReasoningEffortControlsPayloadAndFiltering(t *testing.T) {
	reasoningCfg := config.RouterBackendModelConfig{
		ID:                        "deepseek/deepseek-v4.1-flash-uncensored",
		UpstreamID:                "deepseek/deepseek-v4.1-flash-uncensored",
		MaxOutputTokens:           32768,
		ContextWindow:             131072,
		Tools:                     true,
		Reasoning:                 true,
		SupportedReasoningEfforts: []string{"none", "low", "medium", "high"},
	}
	mappedCfg := config.RouterBackendModelConfig{
		ID:                        "custom/mapped-reasoner",
		UpstreamID:                "custom/mapped-reasoner",
		MaxOutputTokens:           16384,
		ContextWindow:             131072,
		Tools:                     true,
		Reasoning:                 true,
		SupportedReasoningEfforts: []string{"low", "medium", "high"},
		ReasoningEffortMap:        map[string]string{"none": "low"},
	}
	nonReasoningCfg := config.RouterBackendModelConfig{
		ID:              "meta-llama/llama-3.1-8b-instruct",
		UpstreamID:      "meta-llama/llama-3.1-8b-instruct",
		MaxOutputTokens: 8192,
		ContextWindow:   131072,
		Reasoning:       false,
	}
	gpt6Cfg := config.RouterBackendModelConfig{
		ID:                        "openai/gpt-6.2-astra",
		UpstreamID:                "openai/gpt-6.2-astra",
		MaxOutputTokens:           65536,
		ContextWindow:             200000,
		Tools:                     true,
		Reasoning:                 true,
		SupportedReasoningEfforts: []string{"none", "low", "medium", "high", "xhigh"},
	}

	t.Run("valid mappings emit only canonical reasoning_effort", func(t *testing.T) {
		cases := []struct {
			name       string
			cfg        config.RouterBackendModelConfig
			extra      string
			wantSet    bool
			wantEffort string
		}{
			{name: "thinking disabled", cfg: reasoningCfg, extra: `,"thinking":{"type":"disabled"}`, wantSet: true, wantEffort: "none"},
			{name: "thinking disabled null budget", cfg: reasoningCfg, extra: `,"thinking":{"type":"disabled","budget_tokens":null}`, wantSet: true, wantEffort: "none"},
			{name: "thinking disabled zero budget", cfg: reasoningCfg, extra: `,"thinking":{"type":"disabled","budget_tokens":0}`, wantSet: true, wantEffort: "none"},
			{name: "thinking disabled display", cfg: reasoningCfg, extra: `,"thinking":{"type":"disabled","display":"omitted"}`, wantSet: true, wantEffort: "none"},
			{name: "thinking false", cfg: reasoningCfg, extra: `,"thinking":false`, wantSet: true, wantEffort: "none"},
			{name: "thinking true", cfg: reasoningCfg, extra: `,"thinking":true`, wantSet: true, wantEffort: "medium"},
			{name: "thinking null", cfg: reasoningCfg, extra: `,"thinking":null`, wantSet: false},
			{name: "thinking enabled no budget", cfg: reasoningCfg, extra: `,"thinking":{"type":"enabled"}`, wantSet: true, wantEffort: "medium"},
			{name: "thinking enabled budget 0", cfg: reasoningCfg, extra: `,"thinking":{"type":"enabled","budget_tokens":0}`, wantSet: true, wantEffort: "none"},
			{name: "thinking enabled budget 1024", cfg: reasoningCfg, extra: `,"thinking":{"type":"enabled","budget_tokens":1024}`, wantSet: true, wantEffort: "medium"},
			{name: "thinking enabled budget 16384", cfg: reasoningCfg, extra: `,"thinking":{"type":"enabled","budget_tokens":16384}`, wantSet: true, wantEffort: "high"},
			{name: "thinking adaptive", cfg: reasoningCfg, extra: `,"thinking":{"type":"adaptive"}`, wantSet: true, wantEffort: "medium"},
			{name: "reasoning enabled false", cfg: reasoningCfg, extra: `,"reasoning":{"enabled":false}`, wantSet: true, wantEffort: "none"},
			{name: "reasoning false", cfg: reasoningCfg, extra: `,"reasoning":false`, wantSet: true, wantEffort: "none"},
			{name: "reasoning true", cfg: reasoningCfg, extra: `,"reasoning":true`, wantSet: true, wantEffort: "medium"},
			{name: "reasoning null", cfg: reasoningCfg, extra: `,"reasoning":null`, wantSet: false},
			{name: "reasoning effort off", cfg: reasoningCfg, extra: `,"reasoning":{"effort":"off"}`, wantSet: true, wantEffort: "none"},
			{name: "reasoning effort none", cfg: reasoningCfg, extra: `,"reasoning":{"effort":"none"}`, wantSet: true, wantEffort: "none"},
			{name: "reasoning effort high", cfg: reasoningCfg, extra: `,"reasoning":{"effort":"HIGH","exclude":true,"summary":"auto"}`, wantSet: true, wantEffort: "high"},
			{name: "reasoning max_tokens 0", cfg: reasoningCfg, extra: `,"reasoning":{"max_tokens":0}`, wantSet: true, wantEffort: "none"},
			{name: "reasoning max_tokens 1024", cfg: reasoningCfg, extra: `,"reasoning":{"max_tokens":1024}`, wantSet: true, wantEffort: "medium"},
			{name: "reasoning max_tokens 16384", cfg: reasoningCfg, extra: `,"reasoning":{"max_tokens":16384}`, wantSet: true, wantEffort: "high"},
			{name: "reasoning enabled true max_tokens 16384", cfg: reasoningCfg, extra: `,"reasoning":{"enabled":true,"max_tokens":16384}`, wantSet: true, wantEffort: "high"},
			{name: "reasoning enabled true no budget", cfg: reasoningCfg, extra: `,"reasoning":{"enabled":true}`, wantSet: true, wantEffort: "medium"},
			{name: "reasoning effort beats max_tokens", cfg: reasoningCfg, extra: `,"reasoning":{"enabled":true,"effort":"low","max_tokens":16384}`, wantSet: true, wantEffort: "low"},
			{name: "reasoning summary only", cfg: reasoningCfg, extra: `,"reasoning":{"summary":"auto","exclude":true}`, wantSet: false},
			{name: "reasoning stale preset disabled with high effort", cfg: reasoningCfg, extra: `,"reasoning":{"enabled":false,"effort":"high"}`, wantSet: true, wantEffort: "none"},
			{name: "reasoning stale preset disabled with max_tokens", cfg: reasoningCfg, extra: `,"reasoning":{"enabled":false,"max_tokens":16384}`, wantSet: true, wantEffort: "none"},
			{name: "reasoning max_tokens 0 overrides enabled and effort", cfg: reasoningCfg, extra: `,"reasoning":{"enabled":true,"effort":"high","max_tokens":0}`, wantSet: true, wantEffort: "none"},
			{name: "reasoning effort off overrides enabled and max_tokens", cfg: reasoningCfg, extra: `,"reasoning":{"enabled":true,"effort":"off","max_tokens":16384}`, wantSet: true, wantEffort: "none"},
			{name: "agreeing controls all off", cfg: reasoningCfg, extra: `,"reasoning_effort":"none","thinking":{"type":"disabled"},"reasoning":{"enabled":false}`, wantSet: true, wantEffort: "none"},
			{name: "agreeing controls all high", cfg: reasoningCfg, extra: `,"reasoning_effort":"HIGH","thinking":{"type":"enabled","budget_tokens":20000},"reasoning":{"effort":"high"}`, wantSet: true, wantEffort: "high"},
			{name: "reasoning_effort_map none to low via thinking", cfg: mappedCfg, extra: `,"thinking":{"type":"disabled"}`, wantSet: true, wantEffort: "low"},
			{name: "reasoning_effort_map none to low via reasoning", cfg: mappedCfg, extra: `,"reasoning":{"enabled":false}`, wantSet: true, wantEffort: "low"},
			{name: "non-reasoning model allows thinking disabled", cfg: nonReasoningCfg, extra: `,"thinking":{"type":"disabled"}`, wantSet: true, wantEffort: "none"},
			{name: "non-reasoning model allows reasoning enabled false", cfg: nonReasoningCfg, extra: `,"reasoning":{"enabled":false}`, wantSet: true, wantEffort: "none"},
			{name: "gpt-6 tool promotion guard with thinking disabled", cfg: gpt6Cfg, extra: `,"thinking":{"type":"disabled"},"tools":[{"type":"function","function":{"name":"ping","parameters":{"type":"object"}}}]`, wantSet: true, wantEffort: "low"},
			{name: "gpt-6 tool promotion guard with reasoning disabled", cfg: gpt6Cfg, extra: `,"reasoning":{"enabled":false},"tools":[{"type":"function","function":{"name":"ping","parameters":{"type":"object"}}}]`, wantSet: true, wantEffort: "low"},
			{name: "gpt-6 without tools keeps none", cfg: gpt6Cfg, extra: `,"thinking":{"type":"disabled"}`, wantSet: true, wantEffort: "none"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				raw := []byte(`{"model":"` + tc.cfg.ID + `","messages":[{"role":"user","content":"hi"}]` + tc.extra + `}`)
				outBytes, _, err := buildRoutedRequestPayloadDetailed(raw, chatRequest{Model: tc.cfg.ID}, tc.cfg, tc.cfg.UpstreamID, 256, "", nil, "")
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				var out map[string]any
				if err := json.Unmarshal(outBytes, &out); err != nil {
					t.Fatalf("unmarshal outbound payload: %v", err)
				}
				if _, leaked := out["thinking"]; leaked {
					t.Fatalf("raw thinking key leaked onto outbound payload: %s", outBytes)
				}
				if _, leaked := out["reasoning"]; leaked {
					t.Fatalf("raw reasoning key leaked onto outbound payload: %s", outBytes)
				}
				got, hasEff := out["reasoning_effort"]
				if hasEff != tc.wantSet {
					t.Fatalf("reasoning_effort present=%v (val=%v), want %v (payload=%s)", hasEff, got, tc.wantSet, outBytes)
				}
				if tc.wantSet && got != tc.wantEffort {
					t.Fatalf("reasoning_effort=%v, want %q", got, tc.wantEffort)
				}
			})
		}
	})

	t.Run("conflicts and malformed inputs return 400 invalid_request", func(t *testing.T) {
		badCases := []struct {
			name  string
			extra string
		}{
			{name: "reasoning_effort vs thinking disabled", extra: `,"reasoning_effort":"high","thinking":{"type":"disabled"}`},
			{name: "reasoning_effort vs reasoning disabled", extra: `,"reasoning_effort":"low","reasoning":{"enabled":false}`},
			{name: "thinking vs reasoning conflict", extra: `,"thinking":{"type":"enabled","budget_tokens":1024},"reasoning":{"effort":"high"}`},
			{name: "thinking disabled with positive budget", extra: `,"thinking":{"type":"disabled","budget_tokens":100}`},
			{name: "thinking disabled with negative budget", extra: `,"thinking":{"type":"disabled","budget_tokens":-1}`},
			{name: "thinking enabled with negative budget", extra: `,"thinking":{"type":"enabled","budget_tokens":-5}`},
			{name: "thinking enabled with float budget", extra: `,"thinking":{"type":"enabled","budget_tokens":1024.5}`},
			{name: "thinking enabled with string budget", extra: `,"thinking":{"type":"enabled","budget_tokens":"1024"}`},
			{name: "thinking enabled with negative zero budget", extra: `,"thinking":{"type":"enabled","budget_tokens":-0}`},
			{name: "thinking enabled with scientific budget", extra: `,"thinking":{"type":"enabled","budget_tokens":1e3}`},
			{name: "thinking enabled with int64 overflow budget", extra: `,"thinking":{"type":"enabled","budget_tokens":99999999999999999999}`},
			{name: "thinking adaptive with zero budget", extra: `,"thinking":{"type":"adaptive","budget_tokens":0}`},
			{name: "thinking adaptive with positive budget", extra: `,"thinking":{"type":"adaptive","budget_tokens":16384}`},
			{name: "thinking string type", extra: `,"thinking":"disabled"`},
			{name: "thinking array", extra: `,"thinking":[]`},
			{name: "thinking missing type", extra: `,"thinking":{}`},
			{name: "thinking unknown type", extra: `,"thinking":{"type":"auto"}`},
			{name: "thinking unknown key", extra: `,"thinking":{"type":"disabled","extra":true}`},
			{name: "thinking non-string display", extra: `,"thinking":{"type":"enabled","display":123}`},
			{name: "thinking duplicate keys", extra: `,"thinking":{"type":"disabled","type":"enabled"}`},
			{name: "reasoning string", extra: `,"reasoning":"off"`},
			{name: "reasoning array", extra: `,"reasoning":[]`},
			{name: "reasoning unknown key", extra: `,"reasoning":{"enabled":false,"foo":"bar"}`},
			{name: "reasoning non-bool enabled", extra: `,"reasoning":{"enabled":"false"}`},
			{name: "reasoning non-string effort", extra: `,"reasoning":{"effort":123}`},
			{name: "reasoning empty effort", extra: `,"reasoning":{"effort":"   "}`},
			{name: "reasoning invalid effort", extra: `,"reasoning":{"effort":"turbo"}`},
			{name: "reasoning disabled with invalid effort", extra: `,"reasoning":{"enabled":false,"effort":"turbo"}`},
			{name: "reasoning negative max_tokens", extra: `,"reasoning":{"max_tokens":-1}`},
			{name: "reasoning float max_tokens", extra: `,"reasoning":{"max_tokens":12.5}`},
			{name: "reasoning string max_tokens", extra: `,"reasoning":{"max_tokens":"1024"}`},
			{name: "reasoning non-bool exclude", extra: `,"reasoning":{"exclude":"yes"}`},
			{name: "reasoning non-string summary", extra: `,"reasoning":{"summary":true}`},
			{name: "reasoning duplicate keys", extra: `,"reasoning":{"enabled":false,"enabled":true}`},
		}
		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				raw := []byte(`{"model":"` + reasoningCfg.ID + `","messages":[{"role":"user","content":"hi"}]` + tc.extra + `}`)
				_, _, err := buildRoutedRequestPayloadDetailed(raw, chatRequest{Model: reasoningCfg.ID}, reasoningCfg, reasoningCfg.UpstreamID, 256, "", nil, "")
				var reqErr *routedClientRequestError
				if !errors.As(err, &reqErr) || reqErr.code != "invalid_request" {
					t.Fatalf("expected routedClientRequestError(invalid_request), got %#v", err)
				}
				if spilloverBodyCompatible(reasoningCfg, 10, raw) {
					t.Fatalf("expected spilloverBodyCompatible to reject malformed/conflicting body")
				}
			})
		}
	})

	t.Run("spilloverBodyCompatible honors non-reasoning and reasoning_effort_map", func(t *testing.T) {
		if !spilloverBodyCompatible(nonReasoningCfg, 10, []byte(`{"model":"m","messages":[],"thinking":{"type":"disabled"}}`)) {
			t.Fatalf("non-reasoning model should allow thinking disabled")
		}
		if !spilloverBodyCompatible(nonReasoningCfg, 10, []byte(`{"model":"m","messages":[],"reasoning":{"enabled":false}}`)) {
			t.Fatalf("non-reasoning model should allow reasoning enabled=false")
		}
		if spilloverBodyCompatible(nonReasoningCfg, 10, []byte(`{"model":"m","messages":[],"thinking":{"type":"enabled"}}`)) {
			t.Fatalf("non-reasoning model must reject thinking enabled")
		}
		if spilloverBodyCompatible(nonReasoningCfg, 10, []byte(`{"model":"m","messages":[],"reasoning":{"effort":"high"}}`)) {
			t.Fatalf("non-reasoning model must reject reasoning effort=high")
		}
		if spilloverBodyCompatible(nonReasoningCfg, 10, []byte(`{"model":"m","messages":[],"reasoning":{"max_tokens":1024}}`)) {
			t.Fatalf("non-reasoning model must reject reasoning max_tokens=1024")
		}
		if !spilloverBodyCompatible(mappedCfg, 10, []byte(`{"model":"m","messages":[],"thinking":{"type":"disabled"}}`)) {
			t.Fatalf("mapped model should allow thinking disabled (maps none->low in payload)")
		}
		if !spilloverBodyCompatible(mappedCfg, 10, []byte(`{"model":"m","messages":[],"reasoning":{"enabled":false}}`)) {
			t.Fatalf("mapped model should allow reasoning enabled=false (maps none->low in payload)")
		}
		if spilloverBodyCompatible(mappedCfg, 10, []byte(`{"model":"m","messages":[],"reasoning":{"effort":"xhigh"}}`)) {
			t.Fatalf("mapped model must reject unsupported reasoning effort=xhigh")
		}
		mappedMedCfg := config.RouterBackendModelConfig{
			ID:                        "custom/mapped-med",
			UpstreamID:                "custom/mapped-med",
			MaxOutputTokens:           16384,
			ContextWindow:             131072,
			Reasoning:                 true,
			SupportedReasoningEfforts: []string{"low", "high"},
			ReasoningEffortMap:        map[string]string{"medium": "low"},
		}
		if !spilloverBodyCompatible(mappedMedCfg, 10, []byte(`{"model":"m","messages":[],"thinking":{"type":"enabled"}}`)) {
			t.Fatalf("mapped model should allow thinking enabled when medium is in reasoning_effort_map")
		}
		mandatoryReasonerCfg := config.RouterBackendModelConfig{
			ID:                        "moonshotai/kimi-k3.1-pro-uncensored",
			UpstreamID:                "moonshotai/kimi-k3.1-pro-uncensored",
			MaxOutputTokens:           16384,
			ContextWindow:             131072,
			Reasoning:                 true,
			SupportedReasoningEfforts: []string{"low", "high", "max"},
		}
		if spilloverBodyCompatible(mandatoryReasonerCfg, 10, []byte(`{"model":"m","messages":[],"thinking":{"type":"disabled"}}`)) {
			t.Fatalf("mandatory reasoning model without none/map must reject thinking disabled on spillover")
		}
		if spilloverBodyCompatible(mandatoryReasonerCfg, 10, []byte(`{"model":"m","messages":[],"reasoning":{"enabled":false}}`)) {
			t.Fatalf("mandatory reasoning model without none/map must reject reasoning enabled=false on spillover")
		}
		// Direct routed buildRoutedRequestPayloadDetailed rejects non-"none" controls on non-reasoning models.
		for _, extra := range []string{
			`,"thinking":{"type":"enabled","budget_tokens":16384}`,
			`,"reasoning":{"effort":"high"}`,
			`,"reasoning_effort":"medium"`,
		} {
			raw := []byte(`{"model":"` + nonReasoningCfg.ID + `","messages":[{"role":"user","content":"hi"}]` + extra + `}`)
			if _, _, err := buildRoutedRequestPayloadDetailed(raw, chatRequest{Model: nonReasoningCfg.ID}, nonReasoningCfg, nonReasoningCfg.UpstreamID, 256, "", nil, ""); err == nil {
				t.Fatalf("expected non-reasoning model to reject %s", extra)
			}
		}
		// Unsupported top-level reasoning_effort returns unsupported_parameter even when paired with thinking/reasoning.
		for _, extra := range []string{
			`,"reasoning_effort":"off","thinking":{"type":"disabled"}`,
			`,"reasoning_effort":"turbo","reasoning":{"enabled":false}`,
		} {
			raw := []byte(`{"model":"` + reasoningCfg.ID + `","messages":[{"role":"user","content":"hi"}]` + extra + `}`)
			_, _, err := buildRoutedRequestPayloadDetailed(raw, chatRequest{Model: reasoningCfg.ID}, reasoningCfg, reasoningCfg.UpstreamID, 256, "", nil, "")
			var reqErr *routedClientRequestError
			if !errors.As(err, &reqErr) || reqErr.code != "unsupported_parameter" {
				t.Fatalf("expected unsupported_parameter for %s, got %#v", extra, err)
			}
		}
		// Direct strict int parser check for non-JSON leading plus literal.
		if _, err := parseStrictNonNegativeInt64Field(json.RawMessage(`+1024`), "thinking.budget_tokens"); err == nil {
			t.Fatalf("expected parseStrictNonNegativeInt64Field to reject +1024")
		}
		// Top-level duplicate, Unicode-escaped, and case-variant keys rejected by validateChatRequestFieldNames.
		for _, body := range []string{
			`{"model":"m","messages":[],"thinking":{"type":"disabled"},"thinking":{"type":"enabled","budget_tokens":32768}}`,
			`{"model":"m","messages":[],"\u0074hinking":{"type":"disabled"},"thinking":{"type":"enabled"}}`,
			`{"model":"m","messages":[],"reasoning":{"enabled":false},"reasoning":{"effort":"high"}}`,
			`{"model":"m","messages":[],"reasoning_effort":"none","reasoning_effort":"high"}`,
			`{"model":"m","messages":[],"Thinking":{"type":"disabled"}}`,
			`{"model":"m","messages":[],"REASONING":{"enabled":false}}`,
			`{"model":"m","messages":[],"Reasoning_Effort":"high"}`,
		} {
			if err := validateChatRequestFieldNames([]byte(body)); err == nil {
				t.Fatalf("expected validateChatRequestFieldNames error for %s", body)
			}
		}
	})
}
