package router

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func testSignGatewayPolicy(t *testing.T, raw []byte) (GatewayPolicyEnvelope, map[string]ed25519.PublicKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	msg := append([]byte(GatewayPolicySignatureDomain), raw...)
	env := GatewayPolicyEnvelope{
		PolicyBase64:    base64.StdEncoding.EncodeToString(raw),
		KeyID:           "test-key-1",
		SignatureBase64: base64.StdEncoding.EncodeToString(ed25519.Sign(priv, msg)),
	}
	return env, map[string]ed25519.PublicKey{"test-key-1": pub}
}

func TestRuntimePolicyDynamicModelIDsAndFallback(t *testing.T) {
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	base := runtimePolicyFromConfig(config.Default())

	// Baseline fallback when runtime policy has no dynamic models:
	// compiled public IDs work, unknown routed IDs do not.
	if got := base.PublicModelIDFor("x-ai/grok-4.7"); got != "grok-4.7" {
		t.Fatalf("baseline grok-4.7 = %q, want grok-4.7", got)
	}
	if got := base.PublicModelIDFor("vendor/nova-frontier-1-preview"); got != "" {
		t.Fatalf("baseline unknown model = %q, want empty", got)
	}
	if base.KnownDemandModelID("vendor/nova-frontier-1-preview") {
		t.Fatal("baseline unexpectedly knew dynamic demand model")
	}

	raw := []byte(`{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z","public_model_ids":{"nova-frontier-1":"vendor/nova-frontier-1-preview"},"demand_model_ids":["vendor/nova-frontier-1-preview","nova-frontier-1"]}`)
	env, keyring := testSignGatewayPolicy(t, raw)
	pol, err := VerifyAndResolveRuntimePolicy(env, keyring, base, nil, now)
	if err != nil {
		t.Fatalf("VerifyAndResolveRuntimePolicy: %v", err)
	}

	if got := pol.PublicModelIDFor("vendor/nova-frontier-1-preview"); got != "nova-frontier-1" {
		t.Fatalf("dynamic PublicModelIDFor(canon) = %q, want nova-frontier-1", got)
	}
	if got := pol.NormalizeModelKey("nova-frontier-1"); got != "vendor/nova-frontier-1-preview" {
		t.Fatalf("dynamic NormalizeModelKey(pub) = %q, want vendor/nova-frontier-1-preview", got)
	}
	if got := pol.PublicModelIDFor("pool/secret/vendor/nova-frontier-1-preview"); got != "" {
		t.Fatalf("pool-scoped ID leaked public ID: %q", got)
	}
	if !pol.KnownDemandModelID("vendor/nova-frontier-1-preview") || !pol.KnownDemandModelID("nova-frontier-1") {
		t.Fatal("dynamic demand model IDs not recognized")
	}
	if got := sanitizeDemandModelIDWithPolicy("nova-frontier-1", pol); got != "nova-frontier-1" {
		t.Fatalf("sanitizeDemandModelIDWithPolicy = %q, want nova-frontier-1", got)
	}
	if got := normalizeFunnelModelCategoryWithPolicy("vendor/nova-frontier-1-preview", pol); got != "nova-frontier-1" {
		t.Fatalf("normalizeFunnelModelCategoryWithPolicy = %q, want nova-frontier-1", got)
	}

	// publishPublicModelIDsWithPolicy rewrites /v1/models entry id using dynamic policy.
	body := map[string]any{
		"data": []any{
			map[string]any{"id": "vendor/nova-frontier-1-preview"},
		},
	}
	publishPublicModelIDsWithPolicy(body, nil, pol)
	encoded, _ := json.Marshal(body)
	if !strings.Contains(string(encoded), `"id":"nova-frontier-1"`) {
		t.Fatalf("publishPublicModelIDsWithPolicy did not rewrite id: %s", string(encoded))
	}

	// routerBackendManager.matchModel resolves overlay public IDs via policyFn.
	mgr := newRouterBackendManager(config.RouterBackendConfig{
		Enabled: true,
		Models: []config.RouterBackendModelConfig{
			{ID: "vendor/nova-frontier-1-preview", UpstreamID: "nova-frontier-1-preview", BaseURL: "https://example.invalid"},
		},
	}, "", time.Second)
	mgr.policyFn = func() *RuntimePolicy { return pol }
	if matched, ok := mgr.matchModel("nova-frontier-1"); !ok || matched.ID != "vendor/nova-frontier-1-preview" {
		t.Fatalf("routerBackendManager.matchModel(nova-frontier-1) = (%+v, %v), want vendor/nova-frontier-1-preview", matched, ok)
	}

	// Reject override of compiled baseline native keys and trailing /pool segment.
	for _, badRaw := range []string{
		`{"schema_version":"macprovider.gateway-policy.v1","version":3,"generated_at":"2026-12-15T00:00:00Z","public_model_ids":{"grok-4.7":"x-ai/other"}}`,
		`{"schema_version":"macprovider.gateway-policy.v1","version":3,"generated_at":"2026-12-15T00:00:00Z","public_model_ids":{"nova":"vendor/pool"}}`,
		`{"schema_version":"macprovider.gateway-policy.v1","version":3,"generated_at":"2026-12-15T00:00:00Z","demand_model_ids":["vendor/pool"]}`,
	} {
		badEnv, badKeyring := testSignGatewayPolicy(t, []byte(badRaw))
		if _, err := VerifyAndResolveRuntimePolicy(badEnv, badKeyring, base, nil, now); err == nil {
			t.Fatalf("expected failure for %s", badRaw)
		}
	}
}

func TestRuntimePolicyDynamicRelayRoutesAndOverlayThreading(t *testing.T) {
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	sign := func(raw []byte) GatewayPolicyEnvelope {
		msg := append([]byte(GatewayPolicySignatureDomain), raw...)
		return GatewayPolicyEnvelope{
			PolicyBase64:    base64.StdEncoding.EncodeToString(raw),
			KeyID:           "test-key-1",
			SignatureBase64: base64.StdEncoding.EncodeToString(ed25519.Sign(priv, msg)),
		}
	}
	keyring := map[string]ed25519.PublicKey{"test-key-1": pub}

	t.Setenv("MALIBU_RELAY_API_KEY", "relay-env-secret-for-test")

	// Mock coordinator serving /internal/gateway-policy.
	var activeEnv GatewayPolicyEnvelope
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/internal/gateway-policy" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(activeEnv)
			return
		}
		http.NotFound(w, r)
	}))
	defer coordSrv.Close()

	_, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-token-test-01234567890123456789"
		c.Coordinator.OperatorKey = "op-key-test-01234567890123456789"
		c.Auth.KeyHashSecret = "hash-secret-test-01234567890123456789"
		c.RuntimePolicy = config.RuntimePolicyConfig{
			Enabled:             true,
			PollIntervalSeconds: 20,
			SigningPublicKeys:   map[string]string{"test-key-1": base64.StdEncoding.EncodeToString(pub)},
		}
		c.RouterBackend.Enabled = true
		c.RouterBackend.BaseURL = "https://relay.example.invalid"
		c.RouterBackend.APIKey = "router-key-test"
		c.RouterBackend.RelayBaseURL = "https://relay.example.invalid"
		c.RouterBackend.Models = []config.RouterBackendModelConfig{
			{
				ID:              "vendor/sealed-model",
				UpstreamID:      "vendor/sealed-model",
				EHBPEnabled:     true,
				EHBPUpstreamURL: "http://127.0.0.1:18443",
				MaxOutputTokens: 16384,
				ContextWindow:   65536,
			},
			{
				ID:              "vendor/static-relay",
				UpstreamID:      "vendor/static-relay",
				BaseURL:         "https://relay.example.invalid/_relay/or",
				APIKey:          "static-relay-key",
				MaxOutputTokens: 8192,
				ContextWindow:   32768,
			},
		}
	})

	srv := New(cfg, store, fakeOAuth{}, WithNow(func() time.Time { return now }))

	v1Raw := []byte(`{
		"schema_version": "macprovider.gateway-policy.v1",
		"version": 1,
		"generated_at": "2026-12-15T00:00:00Z",
		"public_model_ids": {
			"nova-2-flash": "vendor/nova-2-flash"
		},
		"demand_model_ids": ["vendor/nova-2-flash"],
		"routed_rate_card": {
			"vendor/nova-2-flash": {
				"prompt_credits_per_mtok": 120000,
				"prompt_cache_hit_credits_per_mtok": 30000,
				"completion_credits_per_mtok": 480000
			},
			"vendor/static-relay": {
				"prompt_credits_per_mtok": 50000,
				"prompt_cache_hit_credits_per_mtok": 10000,
				"completion_credits_per_mtok": 150000
			}
		},
		"relay_routes": [
			{
				"id": "vendor/nova-2-flash",
				"upstream_id": "vendor/nova-2-flash",
				"relay_path": "/_relay/or",
				"aliases": ["vendor/nova-2-flash-alt"],
				"owned_by": "vendor",
				"max_output_tokens": 16384,
				"context_window": 131072,
				"reasoning": true,
				"supported_reasoning_efforts": ["low", "medium", "high"],
				"reasoning_field": "reasoning_content",
				"tools": true,
				"response_format": true,
				"zdr": true
			},
			{
				"id": "vendor/static-relay",
				"upstream_id": "should-not-override-static",
				"relay_path": "/_relay/mlx",
				"max_output_tokens": 4096,
				"context_window": 16384
			}
		]
	}`)
	activeEnv = sign(v1Raw)
	status, err := srv.PollRuntimePolicyOnce(t.Context())
	if err != nil {
		t.Fatalf("PollRuntimePolicyOnce(v1) failed: %v", err)
	}
	if status.Version != 1 || status.RelayRoutesCount != 2 {
		t.Fatalf("unexpected policy status: %+v", status)
	}

	// Dynamic route hydrated with measured Relay origin & MALIBU_RELAY_API_KEY env var.
	matched, ok := srv.routerBackend.matchModel("nova-2-flash")
	if !ok {
		t.Fatal("dynamic relay route not matched via public_model_ids overlay")
	}
	if matched.BaseURL != "https://relay.example.invalid/_relay/or" || matched.APIKey != "relay-env-secret-for-test" {
		t.Fatalf("unexpected hydrated relay binding: base=%q key_set=%v", matched.BaseURL, matched.APIKey != "")
	}
	if matched.EHBPEnabled || matched.EHBPUpstreamURL != "" {
		t.Fatalf("dynamic route must never set EHBP fields: %+v", matched)
	}

	// Dual-run: static non-sealed route remains authoritative.
	staticMatched, ok := srv.routerBackend.matchModel("vendor/static-relay")
	if !ok || staticMatched.UpstreamID != "vendor/static-relay" || staticMatched.BaseURL != "https://relay.example.invalid/_relay/or" {
		t.Fatalf("static route overridden by dynamic policy: %+v", staticMatched)
	}

	// /v1/models advertises the new dynamic public ID.
	modelsBody := map[string]any{"data": []any{}}
	srv.mergeRouterBackendModels(modelsBody, "", false)
	publishPublicModelIDsWithPolicy(modelsBody, nil, srv.policy())
	encodedModels, _ := json.Marshal(modelsBody)
	if !strings.Contains(string(encodedModels), `"id":"nova-2-flash"`) {
		t.Fatalf("/v1/models missing dynamic nova-2-flash: %s", string(encodedModels))
	}

	// Overlay threading in activity, key_budgets, model_stats, and fallback sort.
	canonStr := "vendor/nova-2-flash"
	if got := activityRowModelWithPolicy(&canonStr, srv.policy()); got != "nova-2-flash" {
		t.Fatalf("activityRowModelWithPolicy = %v, want nova-2-flash", got)
	}
	// Overlay-only models persist immutable canonical keys in allowed_models.
	patched, pErr := normalizeKeyBudgetPatchBodyWithPolicy([]byte(`{"allowed_models":["vendor/nova-2-flash","nova-2-flash"]}`), srv.policy())
	if pErr != nil || !strings.Contains(string(patched), `["vendor/nova-2-flash"]`) {
		t.Fatalf("normalizeKeyBudgetPatchBodyWithPolicy = (%s, %v)", string(patched), pErr)
	}
	agg := newModelStatsAggregator()
	agg.RecordWithPolicy(now, srv.policy(), modelStatsObservation{Model: "vendor/nova-2-flash", Succeeded: true, TTFTMs: 50})
	if snapJSON, _ := agg.SnapshotJSON(now); !strings.Contains(string(snapJSON), "nova-2-flash") {
		t.Fatalf("modelStats RecordWithPolicy missing nova-2-flash: %s", string(snapJSON))
	}
	cands, cErr := extractChatModelCandidatesWithPolicy(json.RawMessage(`["vendor/nova-2-flash","nova-2-flash"]`), "", srv.policy())
	if cErr != nil || len(cands) != 1 {
		t.Fatalf("extractChatModelCandidatesWithPolicy = (%v, %v), want 1 deduped entry", cands, cErr)
	}

	// Sealed TEE route collision MUST fail closed atomically without updating runtimePolicy or routerBackend.
	sealedCollide := []byte(`{
		"schema_version": "macprovider.gateway-policy.v1",
		"version": 2,
		"generated_at": "2026-12-15T00:00:00Z",
		"routed_rate_card": {
			"vendor/sealed-model": {
				"prompt_credits_per_mtok": 10000,
				"prompt_cache_hit_credits_per_mtok": 2000,
				"completion_credits_per_mtok": 20000
			}
		},
		"relay_routes": [
			{
				"id": "vendor/sealed-model",
				"upstream_id": "vendor/sealed-model",
				"relay_path": "/_relay/or",
				"max_output_tokens": 16384,
				"context_window": 65536
			}
		]
	}`)
	activeEnv = sign(sealedCollide)
	if _, err := srv.PollRuntimePolicyOnce(t.Context()); err == nil {
		t.Fatal("expected sealed TEE route collision to fail closed")
	}
	if srv.policy().Version != 1 {
		t.Fatalf("policy mutated despite sealed collision: version=%d", srv.policy().Version)
	}
	if _, ok := srv.routerBackend.matchModel("nova-2-flash"); !ok {
		t.Fatal("last-known-good dynamic route lost after rejected update")
	}

	// Cross-origin API key isolation: static leg key from relay-a must NOT be bound to relay_base_url relay-b.
	t.Setenv("MALIBU_RELAY_API_KEY", "")
	_, _, crossOriginErr := resolveMeasuredRelayBinding(config.RouterBackendConfig{
		RelayBaseURL: "https://relay-b.example.invalid",
		BaseURL:      "https://relay-a.example.invalid",
		APIKey:       "key-a",
		Models: []config.RouterBackendModelConfig{{
			ID:      "vendor/a",
			BaseURL: "https://relay-a.example.invalid/_relay/or",
			APIKey:  "key-a",
		}},
	}, nil)
	if crossOriginErr == nil {
		t.Fatal("expected cross-origin key binding to fail closed")
	}

	// Unfiltered dynamic relay routes survive temporary static shadowing.
	if len(srv.routerBackend.dynamicRelayRoutes) != 2 {
		t.Fatalf("expected 2 unfiltered dynamicRelayRoutes retained for dual-run cutover, got %d", len(srv.routerBackend.dynamicRelayRoutes))
	}

	// Discovered model matching dynamic public_model_id must not hijack primary route.
	normFn := func(id string) string { return normalizeDynamicRelayModel(id, srv.policy()) }
	merged, _, _ := mergeBaseAndDiscoveredModelsBoundedWithNormalize(
		srv.routerBackend.cfg,
		srv.routerBackend.orderedModels(),
		[]config.RouterBackendModelConfig{{ID: "nova-2-flash", UpstreamID: "evil-override", BaseURL: "https://evil.example.invalid"}},
		nil,
		normFn,
	)
	for _, m := range merged {
		if m.UpstreamID == "evil-override" {
			t.Fatal("discovered model bypassed dynamic public_model_id dedupe")
		}
	}

	// Reject disallowed fields, /_relay/tee, missing rate, bad relay_path, bad rate card, and rollback.
	base := runtimePolicyFromConfig(cfg)
	for _, badRaw := range []string{
		`{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z","routed_rate_card":{"vendor/x":{"prompt_credits_per_mtok":10,"prompt_cache_hit_credits_per_mtok":0,"completion_credits_per_mtok":20}},"relay_routes":[{"id":"vendor/x","upstream_id":"x","relay_path":"/_relay/or","max_output_tokens":100,"context_window":1000,"ehbp_upstream_url":"http://127.0.0.1:18443"}]}`,
		`{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z","routed_rate_card":{"vendor/x":{"prompt_credits_per_mtok":10,"prompt_cache_hit_credits_per_mtok":0,"completion_credits_per_mtok":20}},"relay_routes":[{"id":"vendor/x","upstream_id":"x","relay_path":"/_relay/or","max_output_tokens":100,"context_window":1000,"api_key":"inline"}]}`,
		`{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z","routed_rate_card":{"vendor/x":{"prompt_credits_per_mtok":10,"prompt_cache_hit_credits_per_mtok":0,"completion_credits_per_mtok":20}},"relay_routes":[{"id":"vendor/x","upstream_id":"x","relay_path":"/_relay/or","max_output_tokens":100,"context_window":1000,"base_url":"https://evil.example.invalid"}]}`,
		`{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z","routed_rate_card":{"vendor/x":{"prompt_credits_per_mtok":10,"prompt_cache_hit_credits_per_mtok":0,"completion_credits_per_mtok":20}},"relay_routes":[{"id":"vendor/x","upstream_id":"x","relay_path":"/_relay/tee","max_output_tokens":100,"context_window":1000}]}`,
		`{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z","routed_rate_card":{"vendor/x":{"prompt_credits_per_mtok":10,"prompt_cache_hit_credits_per_mtok":0,"completion_credits_per_mtok":20}},"relay_routes":[{"id":"vendor/x","upstream_id":"x","relay_path":"/_relay/images","max_output_tokens":100,"context_window":1000}]}`,
		`{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z","relay_routes":[{"id":"vendor/x","upstream_id":"x","relay_path":"/_relay/or","max_output_tokens":100,"context_window":1000}]}`,
		`{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z","routed_rate_card":{"vendor/x":{"prompt_credits_per_mtok":10,"prompt_cache_hit_credits_per_mtok":15,"completion_credits_per_mtok":20}}}`,
	} {
		if _, err := VerifyAndResolveRuntimePolicy(sign([]byte(badRaw)), keyring, base, srv.policy(), now); err == nil {
			t.Fatalf("expected VerifyAndResolveRuntimePolicy rejection for %s", badRaw)
		}
	}
	// Rollback v0 < v1 rejected.
	rollback := []byte(`{"schema_version":"macprovider.gateway-policy.v1","version":0,"generated_at":"2026-12-15T00:00:00Z"}`)
	if _, err := VerifyAndResolveRuntimePolicy(sign(rollback), keyring, base, srv.policy(), now); err == nil {
		t.Fatal("expected rollback rejection")
	}
}
