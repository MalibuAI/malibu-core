package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func TestLooseModelKey(t *testing.T) {
	same := [][2]string{
		{"z-ai/glm-5.3", "glm-5.3"},
		{"qwen-3-8-27b", "qwen3.8-27b"},
		{"qwen-3-8-27b", "qwen/qwen3.8-27b"},
		{"Vendor/DeepSeek-V4-Flash", "deepseek-v4-flash"},
	}
	for _, p := range same {
		if a, b := looseModelKey(p[0]), looseModelKey(p[1]); a != b || a == "" {
			t.Errorf("looseModelKey(%q)=%q, looseModelKey(%q)=%q: want equal", p[0], a, p[1], b)
		}
	}
	distinct := [][2]string{
		{"llama-3.1-8b", "llama-3-18b"},
		{"glm-5.3", "glm-5.3-flash"},
		{"qwen3.8-27b", "qwen3.8-27b-uncensored"},
		{"deepseek-v4-flash", "deepseek-v4.1-flash"},
	}
	for _, p := range distinct {
		if looseModelKey(p[0]) == looseModelKey(p[1]) {
			t.Errorf("%q and %q must not collide (%q)", p[0], p[1], looseModelKey(p[0]))
		}
	}
	if looseModelKey(" -/. ") != "" {
		t.Error("punctuation-only id must give an empty key")
	}
}

func TestMergeBaseAndDiscoveredModelsBoundedHidesCatalogDuplicates(t *testing.T) {
	base := []config.RouterBackendModelConfig{
		{ID: "z-ai/glm-5.3", UpstreamID: "relay/glm-5.3-0801", Aliases: []string{"glm-5.3"}, MaxOutputTokens: 131072, ContextWindow: 1048576},
		{ID: "qwen/qwen3.8-27b", UpstreamID: "qwen3.8-27b", MaxOutputTokens: 65536, ContextWindow: 262144,
			Upstreams: []config.RouterBackendUpstreamConfig{{BaseURL: "https://a.example.test", UpstreamID: "acme/q38-27b"}}},
	}
	disc := func(id string) config.RouterBackendModelConfig {
		return config.RouterBackendModelConfig{ID: id, UpstreamID: id, MaxOutputTokens: 32768, ContextWindow: 131072}
	}
	discovered := []config.RouterBackendModelConfig{
		disc("zhipu/glm-5.3"),           // org-prefixed alias slug
		disc("qwen-3-8-27b"),            // hyphenated alias slug
		disc("relay/glm-5.3-0801"),      // base upstream_id listed as its own model
		disc("acme/q38-27b"),            // per-upstream upstream_id
		disc("relay-only/unique-model"), // relay-only, no catalog twin
		disc("z-ai/glm-5.3-flash"),      // distinct catalog family member, not cataloged here
	}

	merged, added := mergeBaseAndDiscoveredModelsBounded(base, discovered, nil, config.RouterBackendDiscoveryConfig{})
	ids := map[string]bool{}
	for _, m := range merged {
		ids[m.ID] = true
	}
	if added != 2 || len(merged) != 4 || !ids["relay-only/unique-model"] || !ids["z-ai/glm-5.3-flash"] {
		t.Fatalf("default must hide only catalog duplicates: added=%d ids=%v", added, ids)
	}
	for _, hidden := range []string{"zhipu/glm-5.3", "qwen-3-8-27b", "relay/glm-5.3-0801", "acme/q38-27b"} {
		if ids[hidden] {
			t.Fatalf("%s duplicates a catalog model and must be hidden", hidden)
		}
	}
	if merged[0].ContextWindow != 1048576 || merged[1].ContextWindow != 262144 {
		t.Fatalf("base metadata must stay authoritative: %+v", merged[:2])
	}

	off := false
	merged, added = mergeBaseAndDiscoveredModelsBounded(base, discovered, nil, config.RouterBackendDiscoveryConfig{HideCatalogDuplicates: &off})
	legacy, legacyAdded := mergeBaseAndDiscoveredModelsWithPresence(base, discovered, nil, false)
	if added != legacyAdded || len(merged) != len(legacy) {
		t.Fatalf("knob off must equal the unbounded merge: %d/%d vs %d/%d", added, len(merged), legacyAdded, len(legacy))
	}
}

// End to end through discovery and /v1/models: relay alias slugs of a
// configured model stay off the public list, relay-only models stay on it,
// and during relay downtime the configured model stays listed and answers
// 503 (breaker open), never 404.
func TestRouterBackendDiscoveryHidesAliasSlugsAndAnchorsCatalogModels(t *testing.T) {
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case "/internal/routing":
			writeJSON(w, http.StatusOK, map[string]any{"sticky": map[string]any{"enabled": false, "ttl_seconds": 1800}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coord.Close()

	var relayDown atomic.Bool
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if relayDown.Load() {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		if r.URL.Path == "/v1/models" {
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{
				map[string]any{"id": "zhipu/glm-5.3", "context_length": 131072},
				map[string]any{"id": "qwen-3-8-27b", "context_length": 131072},
				map[string]any{"id": "relay-only/unique-model", "context_length": 65536},
			}})
			return
		}
		http.NotFound(w, r)
	}))
	defer relay.Close()

	_, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coord.URL
		c.Coordinator.OperatorURL = coord.URL
		c.RouterBackend = config.RouterBackendConfig{
			Enabled:                 true,
			BaseURL:                 relay.URL,
			APIKey:                  "router-secret",
			TimeoutSeconds:          10,
			MaxConcurrency:          4,
			PerModelConcurrency:     2,
			CacheKeySecret:          "cache-secret",
			BreakerFailureThreshold: 2,
			BreakerCooldownSeconds:  30,
			Discovery:               config.RouterBackendDiscoveryConfig{Enabled: true},
			Models: []config.RouterBackendModelConfig{
				{ID: "z-ai/glm-5.3", UpstreamID: "z-ai/glm-5.3", Aliases: []string{"glm-5.3"}, OwnedBy: "z-ai", MaxOutputTokens: 131072, ContextWindow: 1048576},
				{ID: "qwen/qwen3.8-27b", UpstreamID: "qwen/qwen3.8-27b", Aliases: []string{"qwen3.8-27b"}, OwnedBy: "qwen", MaxOutputTokens: 65536, ContextWindow: 262144},
			},
		}
	})
	srv := New(cfg, store, fakeOAuth{}, WithNow(fixedNow))
	h := srv.Handler()
	added, err := srv.RefreshRouterBackendDiscovery(context.Background())
	if err != nil {
		t.Fatalf("RefreshRouterBackendDiscovery: %v", err)
	}
	if added != 1 {
		t.Fatalf("added=%d, want 1 (only relay-only/unique-model)", added)
	}

	key := createAccountAndKey(t, store, cfg, "acct-bounds")
	listModels := func() string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("/v1/models code=%d body=%s", rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	body := listModels()
	for _, hidden := range []string{`"zhipu/glm-5.3"`, `"qwen-3-8-27b"`} {
		if strings.Contains(body, hidden) {
			t.Fatalf("/v1/models must not list alias slug %s: %s", hidden, body)
		}
	}
	for _, want := range []string{`"relay-only/unique-model"`, `"z-ai/glm-5.3"`, `"qwen/qwen3.8-27b"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("/v1/models missing %s: %s", want, body)
		}
	}
	if _, found := srv.routerBackend.matchModel("qwen-3-8-27b"); found {
		t.Fatal("hidden alias slug must not be routable as its own model")
	}

	// Relay goes down: discovery fails, the configured models stay listed.
	relayDown.Store(true)
	if _, err := srv.RefreshRouterBackendDiscovery(context.Background()); err == nil {
		t.Fatal("discovery against a down relay must report an error")
	}
	body = listModels()
	if !strings.Contains(body, `"z-ai/glm-5.3"`) || !strings.Contains(body, `"qwen/qwen3.8-27b"`) {
		t.Fatalf("configured models must stay listed during relay downtime: %s", body)
	}
	endpoint := strings.TrimRight(relay.URL, "/")
	for i := 0; i < 2; i++ {
		srv.routerBackend.recordFailure(endpoint, fixedNow())
	}
	if !srv.routerBackend.breakerOpen(endpoint, fixedNow()) {
		t.Fatal("breaker should be open after threshold failures")
	}
	chat := func(model string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := chat("glm-5.3"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("catalog model during relay downtime: got %d, want 503: %s", rec.Code, rec.Body.String())
	}
	// Contrast: a name no route answers to is a 404, not a 503.
	if rec := chat("qwen-3-8-27b"); rec.Code != http.StatusNotFound {
		t.Fatalf("hidden alias slug must not route: got %d, want 404: %s", rec.Code, rec.Body.String())
	}
}
