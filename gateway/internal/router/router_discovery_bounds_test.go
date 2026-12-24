package router

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func TestRelayDuplicateKey(t *testing.T) {
	same := [][2]string{
		{"z-ai/glm-5.3", "glm-5.3"},
		{"qwen-3-8-27b", "qwen3.8-27b"},
		{"qwen-3-8-27b", "qwen/qwen3.8-27b"},
		{"Vendor/DeepSeek-V4-Flash", "deepseek-v4-flash"},
	}
	for _, p := range same {
		if a, b := relayDuplicateKey(p[0]), relayDuplicateKey(p[1]); a != b || a == "" {
			t.Errorf("relayDuplicateKey(%q)=%q, relayDuplicateKey(%q)=%q: want equal", p[0], a, p[1], b)
		}
	}
	distinct := [][2]string{
		{"llama-3.1-8b", "llama-3-18b"},
		{"glm-5.3", "glm-5.3-flash"},
		{"qwen3.8-27b", "qwen3.8-27b-uncensored"},
		{"deepseek-v4-flash", "deepseek-v4.1-flash"},
		{"command-r+", "command-r"},
	}
	for _, p := range distinct {
		if a, b := relayDuplicateKey(p[0]), relayDuplicateKey(p[1]); a == b && a != "" {
			t.Errorf("%q and %q must not collide (%q)", p[0], p[1], a)
		}
	}
	for _, id := range []string{" -/. ", "command-r+", "acme/glm-5.3-\u4e2d\u6587", "glm@5.3", "gl\u043c-5.3"} {
		if k := relayDuplicateKey(id); k != "" {
			t.Errorf("relayDuplicateKey(%q)=%q, want empty (never a duplicate)", id, k)
		}
	}
}

func idSet(models []config.RouterBackendModelConfig) map[string]bool {
	ids := make(map[string]bool, len(models))
	for _, m := range models {
		ids[m.ID] = true
	}
	return ids
}

func TestMergeBaseAndDiscoveredModelsBoundedHidesCatalogDuplicates(t *testing.T) {
	const relayURL = "https://relay.example.test/v1"
	rb := config.RouterBackendConfig{BaseURL: relayURL}
	base := []config.RouterBackendModelConfig{
		// Plaintext leg on the relay (router base_url): its upstream_id is the relay's own name.
		{ID: "z-ai/glm-5.3", UpstreamID: "relay/glm-5.3-0801", Aliases: []string{"glm-5.3"}, MaxOutputTokens: 131072, ContextWindow: 1048576},
		{ID: "qwen/qwen3.8-27b", UpstreamID: "qwen3.8-27b", MaxOutputTokens: 65536, ContextWindow: 262144,
			Upstreams: []config.RouterBackendUpstreamConfig{
				{BaseURL: "https://relay.example.test", UpstreamID: "acme/q38-27b"},
				{BaseURL: "https://other-host.example.test/v1", UpstreamID: "other/q38-dense"},
			}},
		// EHBP route: upstream_id is the enclave's model name, not a relay slug.
		{ID: "deepseek/deepseek-v4.1-flash-tee", UpstreamID: "deepseek-v4.1-flash", MaxOutputTokens: 8192, ContextWindow: 131072,
			EHBPEnabled: true, EHBPUpstreamURL: "https://tee.example.test"},
	}
	disc := func(id string) config.RouterBackendModelConfig {
		return config.RouterBackendModelConfig{ID: id, UpstreamID: id, MaxOutputTokens: 32768, ContextWindow: 131072}
	}
	discovered := []config.RouterBackendModelConfig{
		disc("zhipu/glm-5.3"),           // org-prefixed alias slug
		disc("qwen-3-8-27b"),            // hyphenated alias slug
		disc("relay/glm-5.3-0801"),      // relay leg's upstream_id listed as its own model
		disc("acme/q38-27b"),            // relay upstream leg's upstream_id
		disc("other/q38-dense"),         // upstream_id on a non-relay host: different namespace
		disc("deepseek-v4.1-flash"),     // EHBP upstream_id: distinct plaintext relay product
		disc("relay-only/unique-model"), // relay-only, no catalog twin
		disc("z-ai/glm-5.3-flash"),      // distinct model
		disc("command-r+"),              // never treated as a duplicate
	}
	wantHidden := []string{"zhipu/glm-5.3", "qwen-3-8-27b", "relay/glm-5.3-0801", "acme/q38-27b"}

	merged, added, hidden := mergeBaseAndDiscoveredModelsBounded(rb, base, discovered, nil)
	ids := idSet(merged)
	if added != len(discovered)-len(wantHidden) || len(merged) != len(base)+added {
		t.Fatalf("added=%d merged=%d hidden=%v", added, len(merged), hidden)
	}
	for _, id := range wantHidden {
		if ids[id] {
			t.Fatalf("%s duplicates a configured model and must be hidden", id)
		}
	}
	for _, id := range []string{"other/q38-dense", "deepseek-v4.1-flash", "relay-only/unique-model", "z-ai/glm-5.3-flash", "command-r+"} {
		if !ids[id] {
			t.Fatalf("%s must stay listed: %v", id, ids)
		}
	}
	if strings.Join(hidden, ",") != strings.Join(wantHidden, ",") {
		t.Fatalf("hidden=%v want %v", hidden, wantHidden)
	}
	if merged[0].ContextWindow != 1048576 || merged[1].ContextWindow != 262144 {
		t.Fatalf("base metadata must stay authoritative: %+v", merged[:2])
	}

	// keep_catalog_duplicates keeps matching ids listed (normalized spelling
	// too) and does not restrict anything else.
	rbKeep := rb
	rbKeep.Discovery.KeepCatalogDuplicates = []string{"QWEN-3-8-27B"}
	merged, _, hidden = mergeBaseAndDiscoveredModelsBounded(rbKeep, base, discovered, nil)
	if ids := idSet(merged); !ids["qwen-3-8-27b"] || ids["zhipu/glm-5.3"] || !ids["relay-only/unique-model"] || len(hidden) != len(wantHidden)-1 {
		t.Fatalf("keep_catalog_duplicates must keep only that id: hidden=%v", hidden)
	}

	// With discovery.sources set, only legs on a source are relay legs: the
	// router base_url leg of z-ai/glm-5.3 no longer counts, the source leg of
	// qwen/qwen3.8-27b does (case and /v1 differences ignored).
	rbSrc := rb
	rbSrc.Discovery.Sources = []config.RouterBackendDiscoverySourceConfig{{BaseURL: "HTTPS://RELAY.EXAMPLE.TEST/V1/"}}
	rbSrc.BaseURL = "https://router-default.example.test"
	merged, _, hidden = mergeBaseAndDiscoveredModelsBounded(rbSrc, base, discovered, nil)
	if ids := idSet(merged); !ids["relay/glm-5.3-0801"] || ids["acme/q38-27b"] {
		t.Fatalf("sources must scope upstream-id matching: hidden=%v", hidden)
	}

	// Knob off: identical to the previous merge, ids included.
	off := false
	rbOff := rb
	rbOff.Discovery.HideCatalogDuplicates = &off
	merged, added, hidden = mergeBaseAndDiscoveredModelsBounded(rbOff, base, discovered, nil)
	legacy, legacyAdded := mergeBaseAndDiscoveredModelsWithPresence(base, discovered, nil, false)
	if added != legacyAdded || len(hidden) != 0 || len(merged) != len(legacy) {
		t.Fatalf("knob off must equal the previous merge: %d/%d vs %d/%d", added, len(merged), legacyAdded, len(legacy))
	}
	for i := range merged {
		if merged[i].ID != legacy[i].ID {
			t.Fatalf("knob off order/ids differ at %d: %s vs %s", i, merged[i].ID, legacy[i].ID)
		}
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

// A model that arrives only through a signed snapshot also anchors its alias
// slugs: once the snapshot loads (dry-run counts and live state), a relay
// alias that discovery had listed is dropped.
func TestRouterBackendSnapshotReloadHidesDiscoveredAliasSlugs(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{
				map[string]any{"id": "qwen-3-8-27b", "context_length": 131072},
				map[string]any{"id": "relay-only/unique-model", "context_length": 65536},
			}})
			return
		}
		http.NotFound(w, r)
	}))
	defer relay.Close()

	dir := t.TempDir()
	snapPath := filepath.Join(dir, "routes.json")
	now := fixedNow().UTC()
	raw, sig := signRouterSnapshotForTest(t, priv, "ops-k1", RouterRouteSnapshot{
		SchemaVersion: routerSnapshotSchemaV1,
		Version:       1,
		GeneratedAt:   now.Format(time.RFC3339),
		ExpiresAt:     now.Add(time.Hour).Format(time.RFC3339),
		Models: []config.RouterBackendModelConfig{{
			ID: "qwen/qwen3.8-27b", UpstreamID: "qwen/qwen3.8-27b", Aliases: []string{"qwen3.8-27b"}, OwnedBy: "qwen",
			MaxOutputTokens: 65536, ContextWindow: 262144,
		}},
	})
	if err := os.WriteFile(snapPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(snapPath+".sig", sig, 0o600); err != nil {
		t.Fatal(err)
	}

	_, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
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
			SnapshotPath:            snapPath,
			SnapshotSigPath:         snapPath + ".sig",
			SnapshotPublicKeys:      map[string]string{"ops-k1": base64.StdEncoding.EncodeToString(pub)},
			Discovery:               config.RouterBackendDiscoveryConfig{Enabled: true},
		}
	})
	srv := New(cfg, store, fakeOAuth{}, WithNow(fixedNow))
	if _, err := srv.RefreshRouterBackendDiscovery(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, ok := srv.routerBackend.matchModel("qwen-3-8-27b"); !ok {
		t.Fatal("before the snapshot loads, the relay slug has no catalog twin and stays listed")
	}

	st, err := srv.ReloadRouterBackendSnapshot(true)
	if err != nil {
		t.Fatal(err)
	}
	if st.DiscoveredCount != 1 || st.ModelsCount != 2 || st.HiddenDuplicates != 1 {
		t.Fatalf("dry-run counts must exclude the hidden alias slug: models=%d discovered=%d", st.ModelsCount, st.DiscoveredCount)
	}
	if st, err := srv.ReloadRouterBackendSnapshot(false); err != nil || st.HiddenDuplicates != 1 {
		t.Fatalf("live reload: err=%v hidden_duplicates=%d", err, st.HiddenDuplicates)
	}
	if _, ok := srv.routerBackend.matchModel("qwen-3-8-27b"); ok {
		t.Fatal("after the snapshot loads, the relay alias slug must be hidden")
	}
	for _, id := range []string{"qwen/qwen3.8-27b", "relay-only/unique-model"} {
		if _, ok := srv.routerBackend.matchModel(id); !ok {
			t.Fatalf("%s must be active", id)
		}
	}
}
