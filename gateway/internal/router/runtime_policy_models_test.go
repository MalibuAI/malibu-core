package router

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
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
