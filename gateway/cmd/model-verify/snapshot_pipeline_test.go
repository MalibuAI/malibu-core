package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// decodeSnapshotStrict decodes a generated snapshot body the way the gateway
// does: unknown fields are rejected.
func decodeSnapshotStrict(t *testing.T, raw []byte) routerSnapshotDoc {
	t.Helper()
	var doc routerSnapshotDoc
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("strict snapshot decode: %v\n%s", err, raw)
	}
	return doc
}

// zdr and ehbp_enclave_cache are host-side route facts: they must survive
// topology JSON -> snapshot -> decoded gateway config, stay absent when the
// topology omits them, and the topology decoder must still reject unknown keys.
func TestBuildRouterSnapshotCarriesZDRAndEnclaveCache(t *testing.T) {
	reg, errs := LoadRegistry(fixtureRoot(t))
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	opts := snapshotOptions{Version: 9, GeneratedAt: "2026-12-10T00:00:00Z"}

	set := `{"routes":{"acme/widget-1":{"upstream_id":"vendor-widget","base_url":"https://up.example.test/v1","zdr":true,` +
		`"ehbp_enabled":true,"ehbp_upstream_url":"https://tee.example.test","ehbp_enclave_cache":true}}}`
	out, _, err := BuildRouterSnapshot(reg, []byte(set), opts)
	if err != nil {
		t.Fatal(err)
	}
	doc := decodeSnapshotStrict(t, out)
	if len(doc.Models) != 1 {
		t.Fatalf("models = %d", len(doc.Models))
	}
	m := doc.Models[0]
	if !m.ZDR || !m.EHBPEnclaveCache || !m.EHBPEnabled || m.BaseURL != "https://up.example.test/v1" {
		t.Fatalf("snapshot dropped zdr/ehbp_enclave_cache: %+v", m)
	}
	// The decoded model must pass the gateway's model validator (credential
	// hydration and host pairing are re-checked by the gateway at load).
	if err := config.ValidateRouterBackendModels(config.RouterBackendConfig{}, doc.Models); err != nil {
		t.Fatalf("gateway rejects generated snapshot model: %v", err)
	}

	absent := `{"routes":{"acme/widget-1":{"upstream_id":"vendor-widget","upstreams":[{"base_url":"https://up.example.test/v1","zdr":true}]}}}`
	out, _, err = BuildRouterSnapshot(reg, []byte(absent), opts)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), `"ehbp_enclave_cache"`) {
		t.Fatalf("absent ehbp_enclave_cache must stay absent: %s", out)
	}
	doc = decodeSnapshotStrict(t, out)
	m = doc.Models[0]
	if m.ZDR || m.EHBPEnclaveCache {
		t.Fatalf("absent model-level flags must decode false: %+v", m)
	}
	if len(m.Upstreams) != 1 || !m.Upstreams[0].ZDR {
		t.Fatalf("per-upstream zdr must still round-trip: %+v", m.Upstreams)
	}

	bad := map[string][2]string{
		"unknown key":                    {`{"routes":{"acme/widget-1":{"upstream_id":"x","base_url":"https://up.example.test","zdr_all":true}}}`, "unknown field"},
		"zdr with upstreams":             {`{"routes":{"acme/widget-1":{"zdr":true,"upstreams":[{"base_url":"https://up.example.test"}]}}}`, "zdr applies only"},
		"zdr without base_url":           {`{"routes":{"acme/widget-1":{"upstream_id":"x","zdr":true}}}`, "zdr applies only"},
		"enclave cache without ehbp":     {`{"routes":{"acme/widget-1":{"upstream_id":"x","base_url":"https://up.example.test","ehbp_enclave_cache":true}}}`, "ehbp_enclave_cache requires"},
		"enclave cache without ehbp url": {`{"routes":{"acme/widget-1":{"upstream_id":"x","base_url":"https://up.example.test","ehbp_enabled":true,"ehbp_enclave_cache":true}}}`, "ehbp_enclave_cache requires"},
	}
	for name, tc := range bad {
		_, _, err := BuildRouterSnapshot(reg, []byte(tc[0]), opts)
		if err == nil || !strings.Contains(err.Error(), tc[1]) {
			t.Errorf("%s: want error containing %q, got %v", name, tc[1], err)
		}
	}
}

// The committed router-snapshot-metadata.json is public: it must carry no
// upstream URL, host, upstream id, or credential, only model metadata.
func TestRepositoryRouterMetadataIsURLFree(t *testing.T) {
	root, err := findRoot(".")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, distDir, routerMetadataFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{"://", "http:", "https:"} {
		if bytes.Contains(bytes.ToLower(raw), []byte(needle)) {
			t.Fatalf("%s must not contain a URL (%q)", routerMetadataFile, needle)
		}
	}
	var doc routerMetadataDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	for _, m := range doc.Models {
		for _, k := range []string{"base_url", "upstreams", "upstream_id", "api_key", "ehbp_inbound_token", "ehbp_upstream_url", "zdr", "ehbp_enclave_cache", "ehbp_enabled"} {
			if _, ok := m[k]; ok {
				t.Fatalf("%s model %v must not carry host-side key %q", routerMetadataFile, m["id"], k)
			}
		}
	}
	if doc.SchemaVersion != routerMetadataSchema || doc.TargetSchemaVersion != routerSnapshotSchemaV1 || len(doc.Models) == 0 {
		t.Fatalf("unexpected metadata header: %s %s %d", doc.SchemaVersion, doc.TargetSchemaVersion, len(doc.Models))
	}
}

// End-to-end: catalog/models TOML + host topology JSON -> model-verify
// -snapshot-routes -> a private, unsigned router-snapshot.v1 file that keeps
// catalog metadata for every routed model the topology covers.
func TestSnapshotRoutesPipelineFromRepositoryCatalog(t *testing.T) {
	root, err := findRoot(".")
	if err != nil {
		t.Fatal(err)
	}
	reg, errs := LoadRegistry(root)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	// Route every active router-backed model, including ones that discovery
	// would otherwise list with default limits.
	routes := map[string]any{}
	for _, m := range reg.Models {
		if m.Routed() && m.Status == statusActive {
			routes[m.ID] = map[string]any{
				"upstream_id": "relay-" + strings.ReplaceAll(m.ID, "/", "-"),
				"upstreams":   []any{map[string]any{"base_url": "https://relay.example.test/v1"}},
			}
		}
	}
	topoRaw, err := json.Marshal(map[string]any{"breaker_failure_threshold": 3, "routes": routes})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	topoPath := filepath.Join(dir, "routes.json")
	outPath := filepath.Join(dir, "snapshot.json")
	if err := os.WriteFile(topoPath, topoRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr strings.Builder
	code := run([]string{
		"-root", root,
		"-snapshot-routes", topoPath,
		"-snapshot-out", outPath,
		"-snapshot-version", "42",
		"-snapshot-generated-at", "2026-12-10T00:00:00Z",
		"-snapshot-expires-at", "2026-12-17T00:00:00Z",
	}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
	}
	if strings.Contains(stderr.String(), "has no route") {
		t.Fatalf("full topology must leave no active routed model unrouted: %s", stderr.String())
	}
	st, err := os.Stat(outPath)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("snapshot file mode = %v, want 0600", st.Mode().Perm())
	}
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	doc := decodeSnapshotStrict(t, raw)
	if doc.SchemaVersion != routerSnapshotSchemaV1 || doc.Version != 42 || doc.ExpiresAt != "2026-12-17T00:00:00Z" || doc.BreakerFailureThreshold != 3 {
		t.Fatalf("snapshot header = %s v%d exp=%s", doc.SchemaVersion, doc.Version, doc.ExpiresAt)
	}
	if len(doc.Models) != len(routes) {
		t.Fatalf("snapshot models = %d, want %d", len(doc.Models), len(routes))
	}
	byID := map[string]config.RouterBackendModelConfig{}
	for _, m := range doc.Models {
		byID[m.ID] = m
	}
	for _, m := range reg.Models {
		if !m.Routed() || m.Status != statusActive {
			continue
		}
		got, ok := byID[m.ID]
		if !ok {
			t.Fatalf("snapshot missing %s", m.ID)
		}
		if got.ContextWindow != m.ContextWindow || got.MaxOutputTokens != m.MaxOutputTokens || got.OwnedBy != m.OwnedBy {
			t.Fatalf("%s lost catalog metadata: ctx=%d max=%d owned_by=%q", m.ID, got.ContextWindow, got.MaxOutputTokens, got.OwnedBy)
		}
		if got.DiscoveryEnrich == nil || *got.DiscoveryEnrich {
			t.Fatalf("%s must pin discovery_enrich=false so discovery cannot overwrite catalog metadata", m.ID)
		}
	}

	// A partial topology (one route) still succeeds but names each uncovered
	// active routed model.
	var routedIDs []string
	for _, m := range reg.Models {
		if m.Routed() && m.Status == statusActive {
			routedIDs = append(routedIDs, m.ID)
		}
	}
	if len(routedIDs) < 2 {
		t.Skip("repository catalog has fewer than two active routed models")
	}
	partial := `{"routes":{"` + routedIDs[0] + `":{"upstream_id":"x","upstreams":[{"base_url":"https://relay.example.test/v1"}]}}}`
	if err := os.WriteFile(topoPath, []byte(partial), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"-root", root, "-snapshot-routes", topoPath, "-snapshot-out", outPath, "-snapshot-version", "43", "-snapshot-generated-at", "2026-12-10T00:00:00Z"}, &stdout, &stderr); code != 0 {
		t.Fatalf("partial topology exit %d: %s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), `"`+routedIDs[1]+`" has no route`) {
		t.Fatalf("partial topology must name unrouted catalog models: %s", stderr.String())
	}
}
