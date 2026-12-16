package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

func TestUpstreamToWSFailoverEligibilityIsolation(t *testing.T) {
	t.Parallel()

	s := &Server{routerBackend: &routerBackendManager{}}
	p := &RuntimePolicy{}
	baseCfg := config.RouterBackendModelConfig{ID: "model-a", AllowSpillover: true}
	subj := usageSubject{AccountID: "acct-1"}

	okReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	if !s.isUpstreamToWSFailoverEligibleWithPolicy(okReq, authResult{}, subj, privacyModePool, baseCfg, p) {
		t.Fatal("baseline allow_spillover pool request should be eligible for upstream->WS failover")
	}

	// AllowSpillover=false refused.
	noSpill := baseCfg
	noSpill.AllowSpillover = false
	if s.isUpstreamToWSFailoverEligibleWithPolicy(okReq, authResult{}, subj, privacyModePool, noSpill, p) {
		t.Fatal("AllowSpillover=false must not fail over to WS")
	}

	// TEE-routed model refused.
	teeCfg := baseCfg
	teeCfg.EHBPEnabled = true
	teeCfg.EHBPUpstreamURL = "https://tee.example.test"
	if s.isUpstreamToWSFailoverEligibleWithPolicy(okReq, authResult{}, subj, privacyModePool, teeCfg, p) {
		t.Fatal("TEE-routed model must never fail over to WS")
	}

	// Privacy/trust/opt-out/pin headers refused.
	for name, hdrs := range map[string]map[string]string{
		"opt-out spillover": {"X-Malibu-Spillover": "false"},
		"trust tee":         {"X-Malibu-Trust": "tee"},
		"trust zdr":         {"X-Malibu-Trust": "zdr"},
		"trust relay-blind": {"X-Malibu-Trust": "relay-blind"},
		"privacy class":     {privacyClassHeader: "confidential"},
		"pinned provider":   {"X-MacProvider-Provider": "p1"},
		"pinned session":    {"X-MacProvider-Session": "s1"},
		"pool select":       {poolSelectHeader: "pool-1"},
		"engine select":     {engineSelectHeader: "native"},
		"swarm":             {swarmIDHeader: "sw-1"},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		if s.isUpstreamToWSFailoverEligibleWithPolicy(req, authResult{}, subj, privacyModePool, baseCfg, p) {
			t.Errorf("%s must not be eligible for upstream->WS failover", name)
		}
	}

	// Non-pool privacy mode and demo/wallet refused.
	if s.isUpstreamToWSFailoverEligibleWithPolicy(okReq, authResult{}, subj, privacyModeRelayBlindRequired, baseCfg, p) {
		t.Fatal("relay_blind_required must not fail over to WS")
	}
	if s.isUpstreamToWSFailoverEligibleWithPolicy(okReq, authResult{Demo: true}, subj, privacyModePool, baseCfg, p) {
		t.Fatal("demo must not fail over to WS")
	}
}

func TestUpstreamToWSFailoverSingleSettlementAndNoPingPong(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	fixedNow := func() time.Time { return now }

	var upstreamHits atomic.Int32
	var coordChatHits atomic.Int32
	var coordSawIdemKey atomic.Value
	var lastCloseBody atomic.Value
	var closeStatus atomic.Int32
	closeStatus.Store(http.StatusOK)
	var coordChatStatus atomic.Int32
	coordChatStatus.Store(http.StatusOK)
	var upstreamStreamPartial atomic.Bool

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		if upstreamStreamPartial.Load() {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("data: {\"id\":\"s1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"partial\"}}]}\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			// Abort mid-stream without [DONE].
			return
		}
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":{"message":"upstream down"}}`))
	}))
	defer upstream.Close()

	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			// Advertise empty pool so willDispatchRouted initially sends to routed upstream.
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"providers":[],"models":{}}`))
		case "/v1/models":
			// Advertise empty list so willDispatchRouted initially sends to routed upstream.
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
		case "/internal/routed-billing/admit":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"hold_id":"hold-1","max_output_tokens":2048}`))
		case "/internal/routed-billing/close":
			var cb routedBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&cb)
			lastCloseBody.Store(cb)
			st := int(closeStatus.Load())
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(st)
			if st == http.StatusOK {
				_, _ = w.Write([]byte(`{"status":"closed","gross_credits":0}`))
			} else {
				_, _ = w.Write([]byte(`{"error":{"code":"close_failed"}}`))
			}
		case "/v1/chat/completions":
			coordChatHits.Add(1)
			coordSawIdemKey.Store(r.Header.Get("Idempotency-Key"))
			if int(coordChatStatus.Load()) == http.StatusServiceUnavailable {
				w.Header().Set(settlementNoPriorDispatchHeader, "1")
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"error":{"code":"no_provider_available","message":"none"}}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"ws-ok","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"from-ws"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer coord.Close()

	jnl, err := journal.Open(journal.Options{Dir: t.TempDir(), Fsync: true})
	if err != nil {
		t.Fatal(err)
	}
	defer jnl.Close()

	cfg := config.Default()
	cfg.Coordinator.OperatorKey = "operator-key"
	cfg.Coordinator.ServiceToken = "service-token"
	cfg.Features.RelayBlindRequests.Enabled = false
	cfg.Features.PrivacyClass.Enabled = false
	cfg.Auth.KeyHashSecret = "test-key-hash-secret"
	cfg.Auth.Demo.SigningSecret = "test-demo-secret"
	cfg.Storage.DBPath = t.TempDir() + "/gw.db"
	testRouterBackendConfig(coord.URL, upstream.URL)(&cfg)
	cfg.RouterBackend.BreakerFailureThreshold = 10
	cfg.RouterBackend.Models = []config.RouterBackendModelConfig{{
		ID:              "hybrid/model-a",
		UpstreamID:      "hybrid/model-a",
		BaseURL:         upstream.URL,
		APIKey:          "key-a",
		AllowSpillover:  true,
		MaxOutputTokens: 2048,
		ContextWindow:   32768,
	}}
	store, err := sqlite.Open(context.Background(), cfg.Storage.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	srv := New(cfg, store, fakeOAuth{}, WithNow(fixedNow), WithSettlementJournal(jnl))
	srv.routerBackend.client = upstream.Client()
	h := srv.Handler()
	key := createAccountAndKey(t, store, cfg, "acct-bidir")

	post := func(idem string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{
			"model":    "hybrid/model-a",
			"messages": []map[string]string{{"role": "user", "content": "hi"}},
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		if idem != "" {
			req.Header.Set("Idempotency-Key", idem)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Upstream 502 + confirmed zero-bound close -> fails over cleanly to WS pool and preserves Idempotency-Key.
	rec := post("idem-up-to-ws-1")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "from-ws") {
		t.Fatalf("upstream->WS failover status=%d body=%s", rec.Code, rec.Body.String())
	}
	if cb, ok := lastCloseBody.Load().(routedBillingCloseRequest); !ok || cb.UseBound || cb.PromptTokens != 0 || cb.CompletionTokens != 0 {
		t.Fatalf("routed close before WS failover must be zero-token non-bound, got %+v", cb)
	}
	if got, _ := coordSawIdemKey.Load().(string); got != "idem-up-to-ws-1" {
		t.Fatalf("coordinator saw Idempotency-Key=%q, want idem-up-to-ws-1", got)
	}
	if upstreamHits.Load() != 1 || coordChatHits.Load() != 1 {
		t.Fatalf("hits upstream=%d coord=%d, want 1/1", upstreamHits.Load(), coordChatHits.Load())
	}

	// 2. Ambiguous routed close (500) -> fail closed (502), zero WS coordinator hits (no double charge!).
	upstreamHits.Store(0)
	coordChatHits.Store(0)
	closeStatus.Store(http.StatusInternalServerError)
	rec = post("idem-ambiguous-close")
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("ambiguous close expected 502 fail-closed, got %d %s", rec.Code, rec.Body.String())
	}
	if coordChatHits.Load() != 0 {
		t.Fatalf("ambiguous close must not fail over to WS pool, got coordHits=%d", coordChatHits.Load())
	}

	// 3. No ping-pong loop: upstream 502 (confirmed zero close) -> WS 503 No-Prior-Dispatch -> stops (upstream hit once).
	upstreamHits.Store(0)
	coordChatHits.Store(0)
	closeStatus.Store(http.StatusOK)
	coordChatStatus.Store(http.StatusServiceUnavailable)
	rec = post("idem-no-loop")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("both lanes down expected 503, got %d %s", rec.Code, rec.Body.String())
	}
	if upstreamHits.Load() != 1 || coordChatHits.Load() != 1 {
		t.Fatalf("ping-pong detected: upstreamHits=%d coordChatHits=%d, want 1/1", upstreamHits.Load(), coordChatHits.Load())
	}

	// 4. Zero failover after SSE start: partial stream from upstream must NEVER fail over to WS pool.
	upstreamHits.Store(0)
	coordChatHits.Store(0)
	upstreamStreamPartial.Store(true)
	coordChatStatus.Store(http.StatusOK)
	streamBody, _ := json.Marshal(map[string]any{
		"model":    "hybrid/model-a",
		"stream":   true,
		"messages": []map[string]string{{"role": "user", "content": "hi"}},
	})
	streamReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(streamBody)))
	streamReq.Header.Set("Content-Type", "application/json")
	streamReq.Header.Set("Authorization", "Bearer "+key)
	streamRec := httptest.NewRecorder()
	h.ServeHTTP(streamRec, streamReq)
	if coordChatHits.Load() != 0 {
		t.Fatalf("partial SSE stream must never fail over to WS pool, got coordChatHits=%d", coordChatHits.Load())
	}
	if !strings.Contains(streamRec.Body.String(), "partial") {
		t.Fatalf("partial SSE chunk missing from response: %s", streamRec.Body.String())
	}
}
