package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

// A hybrid (AllowSpillover) model with zero local providers online
// must stay on the local pool path when the caller sends
// X-Malibu-Spillover: false. It must answer no_provider_available, never
// 403 routed_model_billing_unsupported, and never reach the routed upstream.
func TestSpilloverOptOutKeepsHybridModelOnLocalPoolWithZeroProviders(t *testing.T) {
	var upstreamHits, admitHits, coordChatHits, poolzHits atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"up","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"from-upstream"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`))
	}))
	defer upstream.Close()

	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			poolzHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"providers":[],"models":{}}`))
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
		case "/internal/routed-billing/admit":
			admitHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"hold_id":"hold-1","max_output_tokens":2048}`))
		case "/internal/routed-billing/close":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"closed","gross_credits":0}`))
		case "/v1/chat/completions":
			coordChatHits.Add(1)
			w.Header().Set(settlementNoPriorDispatchHeader, "1")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":"no_provider_available","message":"no provider online"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer coord.Close()

	const wholesaleAccount = "acct-644-wholesale"
	cfg := config.Default()
	cfg.Coordinator.OperatorKey = "operator-key"
	cfg.Coordinator.ServiceToken = "service-token"
	cfg.Features.RelayBlindRequests.Enabled = false
	cfg.Features.PrivacyClass.Enabled = false
	cfg.Auth.KeyHashSecret = "test-key-hash-secret"
	cfg.Auth.Demo.SigningSecret = "test-demo-secret"
	cfg.Storage.DBPath = t.TempDir() + "/gw.db"
	testRouterBackendConfig(coord.URL, upstream.URL)(&cfg)
	cfg.Auth.WholesaleAccountIDs = []string{wholesaleAccount}
	cfg.RouterBackend.Models = []config.RouterBackendModelConfig{
		{
			ID:              "hybrid/model-644",
			UpstreamID:      "hybrid/model-644",
			BaseURL:         upstream.URL,
			APIKey:          "key-a",
			AllowSpillover:  true,
			MaxOutputTokens: 2048,
			ContextWindow:   32768,
		},
		{
			ID:              "routed/only-644",
			UpstreamID:      "routed/only-644",
			BaseURL:         upstream.URL,
			APIKey:          "key-b",
			AllowSpillover:  false,
			MaxOutputTokens: 2048,
			ContextWindow:   32768,
		},
	}
	store, err := sqlite.Open(context.Background(), cfg.Storage.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	srv := New(cfg, store, fakeOAuth{}, WithNow(fixedNow))
	srv.routerBackend.client = upstream.Client()
	h := srv.Handler()
	wholesaleKey := createAccountAndKey(t, store, cfg, wholesaleAccount)
	retailKey := createAccountAndKey(t, store, cfg, "acct-644-retail")

	post := func(key, model string, hdr map[string]string) *httptest.ResponseRecorder {
		body, _ := json.Marshal(map[string]any{
			"model":    model,
			"messages": []map[string]string{{"role": "user", "content": "hi"}},
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+key)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	reset := func() {
		upstreamHits.Store(0)
		admitHits.Store(0)
		coordChatHits.Store(0)
	}
	optOut := map[string]string{spilloverOptInHeader: "false"}

	// Control: without the opt-out, a wholesale key on a hybrid model with an
	// empty pool goes to the routed lane, which refuses wholesale keys. This
	// is the path the fix must keep opted-out callers away from.
	reset()
	rec := post(wholesaleKey, "hybrid/model-644", nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("control wholesale (no opt-out) status=%d body=%s", rec.Code, rec.Body.String())
	}
	assertErrorCode(t, rec.Body.String(), "routed_model_billing_unsupported")

	// X-Malibu-Spillover: false stays local (no_provider_available) for both
	// wholesale and retail keys.
	for name, key := range map[string]string{"wholesale": wholesaleKey, "retail": retailKey} {
		reset()
		rec = post(key, "hybrid/model-644", optOut)
		// The gateway surfaces the pool's no_provider_available as a retryable
		// 429 (or 503); either way it is local capacity, never a 403.
		if rec.Code != http.StatusTooManyRequests && rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s opt-out status=%d body=%s", name, rec.Code, rec.Body.String())
		}
		assertErrorCode(t, rec.Body.String(), "no_provider_available")
		if upstreamHits.Load() != 0 || admitHits.Load() != 0 {
			t.Fatalf("%s opt-out reached routed lane: upstream=%d admits=%d", name, upstreamHits.Load(), admitHits.Load())
		}
		if coordChatHits.Load() == 0 {
			t.Fatalf("%s opt-out never reached the local pool", name)
		}
	}

	// Non-hybrid routed-only model is unaffected by the opt-out header: it is
	// still served by its routed upstream and never by the local pool.
	reset()
	rec = post(retailKey, "routed/only-644", optOut)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "from-upstream") {
		t.Fatalf("routed-only opt-out status=%d body=%s", rec.Code, rec.Body.String())
	}
	if upstreamHits.Load() != 1 || coordChatHits.Load() != 0 {
		t.Fatalf("routed-only opt-out hits upstream=%d coord=%d, want 1/0", upstreamHits.Load(), coordChatHits.Load())
	}
}

func TestWillDispatchRoutedSpilloverOptOut(t *testing.T) {
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/poolz":
			_, _ = w.Write([]byte(`{"providers":[],"models":{}}`))
		case "/v1/models":
			_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer coord.Close()

	cfg := config.Default()
	cfg.Coordinator.OperatorKey = "operator-key"
	cfg.Auth.KeyHashSecret = "test-key-hash-secret"
	cfg.Auth.Demo.SigningSecret = "test-demo-secret"
	cfg.Storage.DBPath = t.TempDir() + "/gw.db"
	testRouterBackendConfig(coord.URL, "https://upstream.invalid")(&cfg)
	cfg.RouterBackend.Models = []config.RouterBackendModelConfig{
		{ID: "hybrid/m", UpstreamID: "hybrid/m", BaseURL: "https://upstream.invalid", APIKey: "k", AllowSpillover: true},
		{ID: "routed/m", UpstreamID: "routed/m", BaseURL: "https://upstream.invalid", APIKey: "k"},
		{ID: "tee/m", UpstreamID: "tee/m", BaseURL: "https://upstream.invalid", APIKey: "k", AllowSpillover: true,
			EHBPEnabled: true, EHBPUpstreamURL: "https://tee.invalid"},
	}
	store, err := sqlite.Open(context.Background(), cfg.Storage.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	srv := New(cfg, store, fakeOAuth{}, WithNow(fixedNow))

	cases := []struct {
		model      string
		values     []string
		trustTier  string
		wantRouted bool
	}{
		{"hybrid/m", nil, "", true},              // empty pool, no opt-out: routed
		{"hybrid/m", []string{"true"}, "", true}, // explicit allow: routed
		{"hybrid/m", []string{""}, "", true},     // empty value counts as allow
		// tee is served only by routed legs; the opt-out never moves it.
		{"hybrid/m", []string{"false"}, trustTierTEE, true},
		{"hybrid/m", []string{"false"}, trustTierZDR, true},
		// A TEE-routed model dispatches only to its TEE route.
		{"tee/m", []string{"false"}, "", true},
		// A free-access spelling is served only by the free path; free-access
		// configs never carry allow_spillover, so the opt-out cannot move it.
		{"hybrid/m-free", []string{"false"}, "", true},
		{"hybrid/m", []string{"false"}, "", false}, // opt-out: local pool
		{"hybrid/m", []string{"0"}, "", false},
		{"hybrid/m", []string{"true", "true"}, "", false}, // repeated header is a refusal
		{"routed/m", []string{"false"}, "", true},         // routed-only: unaffected
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		for _, v := range tc.values {
			req.Header.Add(spilloverOptInHeader, v)
		}
		if tc.trustTier != "" {
			req = req.WithContext(withTrustTier(req.Context(), tc.trustTier))
		}
		_, routed, err := srv.willDispatchRouted(context.Background(), req, tc.model)
		if err != nil {
			t.Fatalf("%s %v %s: err=%v", tc.model, tc.values, tc.trustTier, err)
		}
		if routed != tc.wantRouted {
			t.Errorf("%s %v %s: routed=%v want %v", tc.model, tc.values, tc.trustTier, routed, tc.wantRouted)
		}
	}
}
