package router

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func signRouterSnapshotForTest(t *testing.T, priv ed25519.PrivateKey, keyID string, snap RouterRouteSnapshot) ([]byte, []byte) {
	t.Helper()
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal snapshot: %v", err)
	}
	sig := ed25519.Sign(priv, raw)
	sidecar, err := json.Marshal(routerSnapshotSidecar{
		KeyID:           keyID,
		SignatureBase64: base64.StdEncoding.EncodeToString(sig),
	})
	if err != nil {
		t.Fatalf("marshal sidecar: %v", err)
	}
	return raw, sidecar
}

func TestRouterBackendSignedSnapshotHotReloadAndGuards(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	pubB64 := base64.StdEncoding.EncodeToString(pub)

	dir := t.TempDir()
	snapPath := filepath.Join(dir, "routes.json")
	sigPath := snapPath + ".sig"

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"id": "up1", "object": "chat.completion", "created": 1, "model": "v2-model",
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "ok"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 2, "completion_tokens": 1, "total_tokens": 3},
		})
	}))
	defer up.Close()

	writeSnap := func(snap RouterRouteSnapshot, mutateSig bool) {
		raw, sig := signRouterSnapshotForTest(t, priv, "ops-k1", snap)
		if mutateSig {
			raw = append(raw, ' ')
		}
		if err := os.WriteFile(snapPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(sigPath, sig, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	now := fixedNow().UTC()
	v1 := RouterRouteSnapshot{
		SchemaVersion:           routerSnapshotSchemaV1,
		Version:                 1,
		GeneratedAt:             now.Format(time.RFC3339),
		ExpiresAt:               now.Add(time.Hour).Format(time.RFC3339),
		BreakerFailureThreshold: 3,
		BreakerCooldownSeconds:  45,
		Models: []config.RouterBackendModelConfig{{
			ID: "openai/v1-model", UpstreamID: "openai/v1-model", OwnedBy: "openai",
			MaxOutputTokens: 4096, ContextWindow: 32768, Tools: true,
		}},
	}
	writeSnap(v1, false)

	_, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.RouterBackend = config.RouterBackendConfig{
			Enabled:                 true,
			BaseURL:                 up.URL,
			APIKey:                  "router-secret",
			TimeoutSeconds:          10,
			MaxConcurrency:          4,
			PerModelConcurrency:     2,
			CacheKeySecret:          "cache-secret",
			BreakerFailureThreshold: 2,
			BreakerCooldownSeconds:  30,
			SnapshotPath:            snapPath,
			SnapshotSigPath:         sigPath,
			SnapshotPublicKeys:      map[string]string{"ops-k1": pubB64},
		}
	})
	srv := New(cfg, store, fakeOAuth{}, WithNow(fixedNow))
	h := srv.Handler()

	// Dry-run validates v1 without mutating active state.
	dryReq := httptest.NewRequest(http.MethodPost, "/admin/router-backend/reload?dry_run=1", nil)
	dryReq.Header.Set("Authorization", "Bearer "+cfg.Coordinator.OperatorKey)
	dryRec := httptest.NewRecorder()
	h.ServeHTTP(dryRec, dryReq)
	if dryRec.Code != http.StatusOK {
		t.Fatalf("dry_run status=%d body=%s", dryRec.Code, dryRec.Body.String())
	}
	if st := srv.RouterBackendStatus(); st.SnapshotVersion != 0 {
		t.Fatalf("dry_run mutated active snapshot version to %d", st.SnapshotVersion)
	}

	// Live reload activates v1.
	relReq := httptest.NewRequest(http.MethodPost, "/admin/router-backend/reload", nil)
	relReq.Header.Set("Authorization", "Bearer "+cfg.Coordinator.OperatorKey)
	relRec := httptest.NewRecorder()
	h.ServeHTTP(relRec, relReq)
	if relRec.Code != http.StatusOK {
		t.Fatalf("reload v1 status=%d body=%s", relRec.Code, relRec.Body.String())
	}
	if _, ok := srv.routerBackend.matchModel("openai/v1-model"); !ok {
		t.Fatal("v1-model not active after reload")
	}

	// /healthz surfaces active snapshot version and sha256.
	hzRec := httptest.NewRecorder()
	h.ServeHTTP(hzRec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if hzRec.Code != http.StatusOK || !strings.Contains(hzRec.Body.String(), `"router_snapshot"`) {
		t.Fatalf("/healthz missing router_snapshot: code=%d body=%s", hzRec.Code, hzRec.Body.String())
	}

	// Tampered signature fails closed and keeps v1 active.
	v2Bad := v1
	v2Bad.Version = 2
	writeSnap(v2Bad, true)
	if _, err := srv.ReloadRouterBackendSnapshot(false); err == nil {
		t.Fatal("expected tampered snapshot to fail closed")
	}
	if st := srv.RouterBackendStatus(); st.SnapshotVersion != 1 {
		t.Fatalf("tampered reload changed active version to %d", st.SnapshotVersion)
	}

	// Expired snapshot fails closed.
	v2Exp := v1
	v2Exp.Version = 2
	v2Exp.ExpiresAt = now.Add(-time.Minute).Format(time.RFC3339)
	writeSnap(v2Exp, false)
	if _, err := srv.ReloadRouterBackendSnapshot(false); err == nil {
		t.Fatal("expected expired snapshot to fail closed")
	}

	// Inline api_key secret in snapshot fails closed.
	v2Secret := v1
	v2Secret.Version = 2
	v2Secret.Models = []config.RouterBackendModelConfig{{
		ID: "openai/v2-model", UpstreamID: "openai/v2-model", APIKey: "inline-secret",
		MaxOutputTokens: 4096, ContextWindow: 32768,
	}}
	writeSnap(v2Secret, false)
	if _, err := srv.ReloadRouterBackendSnapshot(false); err == nil {
		t.Fatal("expected inline api_key in snapshot to fail closed")
	}

	// Cross-host base_url without host-side credential must fail closed (prevents api_key exfiltration).
	v2CrossHost := v1
	v2CrossHost.Version = 2
	v2CrossHost.Models = []config.RouterBackendModelConfig{{
		ID: "openai/v2-model", UpstreamID: "openai/v2-model", BaseURL: "https://unrelated.example.invalid/v1",
		MaxOutputTokens: 4096, ContextWindow: 32768,
	}}
	writeSnap(v2CrossHost, false)
	if _, err := srv.ReloadRouterBackendSnapshot(false); err == nil {
		t.Fatal("expected cross-host base_url without host credential to fail closed")
	}

	// Valid v2 activates cleanly; same-version equivocation and rollback to v1 are rejected.
	v2 := v1
	v2.Version = 2
	v2.Models = []config.RouterBackendModelConfig{{
		ID: "openai/v2-model", UpstreamID: "openai/v2-model", OwnedBy: "openai",
		MaxOutputTokens: 8192, ContextWindow: 65536, Vision: true,
	}}
	writeSnap(v2, false)
	st2, err := srv.ReloadRouterBackendSnapshot(false)
	if err != nil || st2.SnapshotVersion != 2 {
		t.Fatalf("reload v2 err=%v status=%+v", err, st2)
	}
	if _, ok := srv.routerBackend.matchModel("openai/v2-model"); !ok {
		t.Fatal("v2-model not active after v2 reload")
	}
	// Identical v2 re-reload is a clean no-op.
	if stSame, err := srv.ReloadRouterBackendSnapshot(false); err != nil || stSame.SnapshotVersion != 2 {
		t.Fatalf("idempotent v2 reload failed: err=%v status=%+v", err, stSame)
	}
	// Same version with different content (equivocation) fails closed.
	v2Equiv := v2
	v2Equiv.Models = []config.RouterBackendModelConfig{{
		ID: "openai/v2-other", UpstreamID: "openai/v2-other", OwnedBy: "openai",
		MaxOutputTokens: 4096, ContextWindow: 32768,
	}}
	writeSnap(v2Equiv, false)
	if _, err := srv.ReloadRouterBackendSnapshot(false); err == nil || !strings.Contains(err.Error(), "equivocation") {
		t.Fatalf("expected same-version equivocation rejection, got %v", err)
	}

	writeSnap(v1, false)
	if _, err := srv.ReloadRouterBackendSnapshot(false); err == nil || !strings.Contains(err.Error(), "rollback") {
		t.Fatalf("expected version rollback rejection, got %v", err)
	}
	if st := srv.RouterBackendStatus(); st.SnapshotVersion != 2 {
		t.Fatalf("rollback changed active version to %d", st.SnapshotVersion)
	}
}

func TestRouterBackendDynamicDiscoveryFilteringAndRateCardParity(t *testing.T) {
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/rate-card":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"version":"rc-disc-1",
				"policy_version":"autotune-policy-v1",
				"generated_at":"2026-12-09T00:00:00Z",
				"rows":{
					"default":{"prompt_rate_per_mtok":1000,"prompt_cache_hit_rate_per_mtok":250,"completion_rate_per_mtok":2000,"provider_share_bps":9000,"global_multiplier_ppm":1000000},
					"gpt-6.2-astra":{"prompt_rate_per_mtok":3990000,"prompt_cache_hit_rate_per_mtok":997500,"completion_rate_per_mtok":11970000,"provider_share_bps":9000,"global_multiplier_ppm":1000000},
					"gemini-4-neon":{"prompt_rate_per_mtok":1850000,"prompt_cache_hit_rate_per_mtok":462500,"completion_rate_per_mtok":5550000,"provider_share_bps":9000,"global_multiplier_ppm":1000000}
				}
			}`))
		case "/v1/rate-card.sig":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"key_id":"k1","alg":"ed25519","signature":"sig"}`))
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case "/internal/routing":
			writeJSON(w, http.StatusOK, map[string]any{"sticky": map[string]any{"enabled": false, "ttl_seconds": 1800}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coord.Close()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			writeJSON(w, http.StatusOK, map[string]any{
				"object": "list",
				"data": []any{
					map[string]any{
						"id":                   "openai/gpt-6.2-astra",
						"owned_by":             "openai",
						"context_length":       128000,
						"top_provider":         map[string]any{"max_completion_tokens": 16384},
						"architecture":         map[string]any{"input_modalities": []string{"text", "image"}},
						"supported_parameters": []string{"tools", "reasoning", "response_format"},
					},
					map[string]any{
						"id":             "google/gemini-4-neon",
						"context_length": 65536,
					},
					map[string]any{
						"id":             "openai/unpriced-model",
						"context_length": 32768,
					},
					map[string]any{
						"id":             "openai/blocked-model",
						"context_length": 32768,
					},
					map[string]any{
						"id":             "pool/secret-tenant/model",
						"context_length": 32768,
					},
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()

	_, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coord.URL
		c.Coordinator.OperatorURL = coord.URL
		c.RouterBackend = config.RouterBackendConfig{
			Enabled:                 true,
			BaseURL:                 upstream.URL,
			APIKey:                  "router-secret",
			TimeoutSeconds:          10,
			MaxConcurrency:          4,
			PerModelConcurrency:     2,
			CacheKeySecret:          "cache-secret",
			BreakerFailureThreshold: 2,
			BreakerCooldownSeconds:  30,
			Discovery: config.RouterBackendDiscoveryConfig{
				Enabled:            true,
				Allowlist:          []string{"openai/*", "google/*"},
				Blocklist:          []string{"openai/blocked-*"},
				RequireRateCardRow: true,
			},
			// Static override for google/gemini-4-neon must win over discovered entry.
			Models: []config.RouterBackendModelConfig{{
				ID: "google/gemini-4-neon", UpstreamID: "google/gemini-4-neon", OwnedBy: "google-static",
				MaxOutputTokens: 4096, ContextWindow: 131072,
			}},
		}
	})
	srv := New(cfg, store, fakeOAuth{}, WithNow(fixedNow))
	h := srv.Handler()
	added, err := srv.RefreshRouterBackendDiscovery(context.Background())
	if err != nil {
		t.Fatalf("RefreshRouterBackendDiscovery: %v", err)
	}
	if added != 1 {
		t.Fatalf("discovered added=%d want 1 (only openai/gpt-6.2-astra)", added)
	}

	astra, ok := srv.routerBackend.matchModel("openai/gpt-6.2-astra")
	if !ok || astra.ContextWindow != 128000 || astra.MaxOutputTokens != 16384 || !astra.Vision || !astra.Tools || !astra.Reasoning || !astra.ResponseFormat {
		t.Fatalf("discovered astra metadata mismatch: ok=%v cfg=%+v", ok, astra)
	}
	neon, ok := srv.routerBackend.matchModel("google/gemini-4-neon")
	if !ok || neon.OwnedBy != "google-static" || neon.ContextWindow != 131072 {
		t.Fatalf("static model should win over discovered duplicate: ok=%v cfg=%+v", ok, neon)
	}
	for _, excluded := range []string{"openai/unpriced-model", "openai/blocked-model", "pool/secret-tenant/model"} {
		if _, found := srv.routerBackend.matchModel(excluded); found {
			t.Fatalf("model %q should have been filtered out of discovery", excluded)
		}
	}

	// Discovered model appears in /v1/models.
	key := createAccountAndKey(t, store, cfg, "acct-disc")
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"openai/gpt-6.2-astra"`) {
		t.Fatalf("/v1/models missing discovered model: code=%d body=%s", rec.Code, rec.Body.String())
	}
}
