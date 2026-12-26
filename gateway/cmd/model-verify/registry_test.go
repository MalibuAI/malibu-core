package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const validModelTOML = `id = "acme/widget-1"
public_id = "widget-one"
display_name = "Widget 1"
owned_by = "acme"
created = 1790000000
aliases = ["widget-1"]
context_window = 131072
max_output_tokens = 32768
trust_tier = "routed"
uncensored = false
status = "active"

[capabilities]
vision = true
tools = true
custom_tools = false
reasoning = true
supported_reasoning_efforts = ["low", "medium", "high"]
reasoning_effort_map = { minimal = "low" }
reasoning_field = "reasoning_content"
response_format = true
`

const testRateCard = `{"rows":{"default":{},"widget-1":{},"acme/gadget-2":{}}}`

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func fixtureRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeFile(t, root, "catalog/models/acme/widget-1.toml", validModelTOML)
	gadget := strings.NewReplacer(
		`id = "acme/widget-1"`, `id = "acme/gadget-2"`,
		`public_id = "widget-one"`, `public_id = "gadget-two"`,
		`display_name = "Widget 1"`, `display_name = "Gadget 2"`,
		`aliases = ["widget-1"]`, `aliases = []`,
		`trust_tier = "routed"`, `trust_tier = "apple_silicon"`,
	).Replace(validModelTOML)
	writeFile(t, root, "catalog/models/acme/gadget-2.toml", gadget)
	writeFile(t, root, "catalog/static/rate-card.json", testRateCard)
	return root
}

func loadAndValidate(t *testing.T, root string) []error {
	t.Helper()
	reg, errs := LoadRegistry(root)
	errs = append(errs, ValidateRegistry(reg, time.Now())...)
	rows, err := LoadRateCardRowKeys(filepath.Join(root, "catalog/static/rate-card.json"))
	if err != nil {
		t.Fatal(err)
	}
	errs = append(errs, ValidateRateCardParity(reg, rows)...)
	return append(errs, ValidatePublicIDs(reg, rows)...)
}

func requireErrContaining(t *testing.T, errs []error, want string) {
	t.Helper()
	for _, e := range errs {
		if strings.Contains(e.Error(), want) {
			return
		}
	}
	t.Fatalf("expected an error containing %q, got %v", want, errs)
}

// TestRepositoryRegistryIsValid runs the full offline gate over the real
// catalog/models tree, including generated artifact drift.
func TestRepositoryRegistryIsValid(t *testing.T) {
	root, err := findRoot(".")
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr strings.Builder
	if code := run([]string{"-root", root}, &stdout, &stderr); code != 0 {
		t.Fatalf("model-verify exit %d\nstdout:\n%s\nstderr:\n%s", code, stdout.String(), stderr.String())
	}
}

func TestFixtureRegistryValid(t *testing.T) {
	if errs := loadAndValidate(t, fixtureRoot(t)); len(errs) != 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
}

func TestRegistryRejections(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(string) string
		relPath string
		want    string
	}{
		{"unknown key", func(s string) string { return s + "\n[extra]\nfoo = 1\n" }, "", "unknown keys"},
		{"missing required key", func(s string) string { return strings.Replace(s, "uncensored = false\n", "", 1) }, "", `required key "uncensored"`},
		{"missing public_id", func(s string) string { return strings.Replace(s, "public_id = \"widget-one\"\n", "", 1) }, "", `required key "public_id"`},
		{"public_id with namespace", func(s string) string {
			return strings.Replace(s, `public_id = "widget-one"`, `public_id = "acme/widget-1"`, 1)
		}, "", "public_id \"acme/widget-1\" must match"},
		{"public_id uppercase", func(s string) string {
			return strings.Replace(s, `public_id = "widget-one"`, `public_id = "Widget-1"`, 1)
		}, "", "must match"},
		{"public_id quant suffix", func(s string) string {
			return strings.Replace(s, `public_id = "widget-one"`, `public_id = "widget-1-4bit"`, 1)
		}, "", "must not end in"},
		{"public_id shadows another model", func(s string) string {
			return strings.Replace(s, `public_id = "widget-one"`, `public_id = "gadget-two"`, 1)
		}, "", "collides with"},
		{"public_id shadows existing identity", func(s string) string {
			return strings.Replace(s, `public_id = "widget-one"`, `public_id = "widget-1"`, 1)
		}, "", "is an existing identity"},
		{"missing capability key", func(s string) string { return strings.Replace(s, "custom_tools = false\n", "", 1) }, "", `"capabilities.custom_tools"`},
		{"wrong path", nil, "catalog/models/other/widget-1.toml", "file must live at"},
		{"reasoning without efforts", func(s string) string {
			s = strings.Replace(s, `supported_reasoning_efforts = ["low", "medium", "high"]`, `supported_reasoning_efforts = []`, 1)
			return strings.Replace(s, `reasoning_effort_map = { minimal = "low" }`, `reasoning_effort_map = {}`, 1)
		}, "", "requires non-empty supported_reasoning_efforts"},
		{"reasoning without field", func(s string) string {
			return strings.Replace(s, `reasoning_field = "reasoning_content"`, `reasoning_field = ""`, 1)
		}, "", "requires reasoning_field"},
		{"non-reasoning with efforts", func(s string) string { return strings.Replace(s, "reasoning = true", "reasoning = false", 1) }, "", "reasoning=false forbids"},
		{"effort map targets unsupported", func(s string) string {
			return strings.Replace(s, `{ minimal = "low" }`, `{ minimal = "max" }`, 1)
		}, "", "must target a supported_reasoning_efforts value"},
		{"invalid effort", func(s string) string { return strings.Replace(s, `"medium"`, `"turbo"`, 1) }, "", "supported_reasoning_efforts value"},
		{"custom tools without tools", func(s string) string {
			s = strings.Replace(s, "custom_tools = false", "custom_tools = true", 1)
			return strings.Replace(s, "tools = true\n", "tools = false\n", 1)
		}, "", "custom_tools=true requires tools=true"},
		{"max output above context", func(s string) string {
			return strings.Replace(s, "max_output_tokens = 32768", "max_output_tokens = 262144", 1)
		}, "", "exceeds context_window"},
		{"bad trust tier", func(s string) string { return strings.Replace(s, `"routed"`, `"cloud"`, 1) }, "", "trust_tier"},
		{"created in ms", func(s string) string { return strings.Replace(s, "1790000000", "1790000000000", 1) }, "", "Unix timestamp in seconds"},
		{"url in display name", func(s string) string {
			return strings.Replace(s, `"Widget 1"`, `"Widget https://192.0.2.1"`, 1)
		}, "", "public-safety"},
		{"credential-like alias", func(s string) string {
			return strings.Replace(s, `aliases = ["widget-1"]`, `aliases = ["sk-abcdefghijklmnop", "widget-1"]`, 1)
		}, "", "looks like a credential"},
		{"unsorted aliases", func(s string) string {
			return strings.Replace(s, `aliases = ["widget-1"]`, `aliases = ["widget-1", "a-widget"]`, 1)
		}, "", "aliases must be sorted"},
		{"non-ascii alias", func(s string) string {
			return strings.Replace(s, `aliases = ["widget-1"]`, `aliases = ["widget\u200b-1"]`, 1)
		}, "", "ASCII only"},
		{"duplicate alias", func(s string) string {
			return strings.Replace(s, `aliases = ["widget-1"]`, `aliases = ["widget-1", "widget-1"]`, 1)
		}, "", "listed twice"},
		{"efforts out of order", func(s string) string {
			return strings.Replace(s, `["low", "medium", "high"]`, `["high", "low", "medium"]`, 1)
		}, "", "canonical order"},
		{"huge context", func(s string) string {
			return strings.Replace(s, "context_window = 131072", "context_window = 999999999", 1)
		}, "", "context_window must be in"},
		{"probe override too small", func(s string) string {
			return s + "\n[probe]\nmax_prompt_tokens = 20\nreason = \"harmony template system prompt\"\n"
		}, "", "probe.max_prompt_tokens"},
		{"verification without evidence url", func(s string) string {
			return s + "\n[verification]\nverified_at = \"2026-12-01T00:00:00Z\"\nprobe_evidence = \"trust me\"\nclaims_sha256 = \"00\"\n"
		}, "", "probe_evidence must be"},
		{"serving without quantization", func(s string) string {
			return s + "\n[serving]\nprecision_source = \"declared\"\n"
		}, "", "[serving] requires quantization"},
		{"serving bad quantization", func(s string) string {
			return s + "\n[serving]\nquantization = \"fp6\"\n"
		}, "", "serving.quantization \"fp6\""},
		{"serving concrete without source", func(s string) string {
			return s + "\n[serving]\nquantization = \"fp8\"\n"
		}, "", "requires precision_source"},
		{"serving source without concrete value", func(s string) string {
			return s + "\n[serving]\nquantization = \"unknown\"\nprecision_source = \"declared\"\n"
		}, "", "requires a concrete quantization"},
		{"serving bad source", func(s string) string {
			return s + "\n[serving]\nquantization = \"fp8\"\nprecision_source = \"measured\"\n"
		}, "", "must be declared or published_weights"},
		{"serving mixed without list", func(s string) string {
			return s + "\n[serving]\nquantization = \"mixed\"\n"
		}, "", "requires at least two"},
		{"serving list without mixed", func(s string) string {
			return s + "\n[serving]\nquantization = \"unknown\"\nquantizations = [\"fp8\", \"unknown\"]\n"
		}, "", "only allowed with"},
		{"serving mixed unsorted", func(s string) string {
			return s + "\n[serving]\nquantization = \"mixed\"\nquantizations = [\"unknown\", \"fp8\"]\n"
		}, "", "must be sorted"},
		{"serving on apple silicon", func(s string) string {
			s = strings.Replace(s, `trust_tier = "routed"`, `trust_tier = "apple_silicon"`, 1)
			return s + "\n[serving]\nquantization = \"unknown\"\n"
		}, "", "only for routed and tee"},
		{"serving unknown key", func(s string) string {
			return s + "\n[serving]\nquantization = \"unknown\"\nsupplier = \"x\"\n"
		}, "", "unknown keys serving.supplier"},
		{"serving base_checkpoint is not a registry key", func(s string) string {
			return s + "\n[serving]\nquantization = \"unknown\"\nbase_checkpoint = \"Qwen/Qwen4-35B-A3B\"\n"
		}, "", "unknown keys serving.base_checkpoint"},
		{"verification non-UTC datetime", func(s string) string {
			return s + "\n[verification]\nverified_at = \"2026-12-01T08:00:00+08:00\"\nprobe_evidence = \"https://github.com/MalibuAI/malibu-core/actions/runs/1\"\nclaims_sha256 = \"00\"\n"
		}, "", "UTC RFC 3339"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := fixtureRoot(t)
			content := validModelTOML
			if tc.mutate != nil {
				content = tc.mutate(content)
			}
			if tc.relPath != "" {
				if err := os.Remove(filepath.Join(root, "catalog/models/acme/widget-1.toml")); err != nil {
					t.Fatal(err)
				}
				writeFile(t, root, tc.relPath, content)
			} else {
				writeFile(t, root, "catalog/models/acme/widget-1.toml", content)
			}
			requireErrContaining(t, loadAndValidate(t, root), tc.want)
		})
	}
}

func TestAliasCollisions(t *testing.T) {
	root := fixtureRoot(t)
	gadgetPath := "catalog/models/acme/gadget-2.toml"
	raw, err := os.ReadFile(filepath.Join(root, gadgetPath))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, gadgetPath, strings.Replace(string(raw), `aliases = []`, `aliases = ["Widget-1"]`, 1))
	requireErrContaining(t, loadAndValidate(t, root), `alias "widget-1" collides with acme/gadget-2`)

	root = fixtureRoot(t)
	writeFile(t, root, gadgetPath, strings.Replace(string(raw), `aliases = []`, `aliases = ["acme/widget-1"]`, 1))
	requireErrContaining(t, loadAndValidate(t, root), "collides with acme/widget-1")
}

func TestLayoutRejections(t *testing.T) {
	root := fixtureRoot(t)
	writeFile(t, root, "catalog/models/acme/nested/deep.toml", validModelTOML)
	writeFile(t, root, "catalog/models/stray.json", "{}")
	if err := os.Symlink(filepath.Join(root, "catalog/models/acme/widget-1.toml"), filepath.Join(root, "catalog/models/acme/link.toml")); err != nil {
		t.Fatal(err)
	}
	errs := loadAndValidate(t, root)
	requireErrContaining(t, errs, "unexpected directory")
	requireErrContaining(t, errs, "stray.json: unexpected file")
	requireErrContaining(t, errs, "symlinks are not allowed")
}

func TestRateCardParity(t *testing.T) {
	root := fixtureRoot(t)
	writeFile(t, root, "catalog/static/rate-card.json", `{"rows":{"default":{},"acme/gadget-2":{},"ghost/model":{}}}`)
	errs := loadAndValidate(t, root)
	requireErrContaining(t, errs, `active model "acme/widget-1" has no rate-card row`)
	requireErrContaining(t, errs, `rate card row "ghost/model" maps to no registry model`)

	// Deprecated models may drop pricing; flagged orphans pass.
	raw, _ := os.ReadFile(filepath.Join(root, "catalog/models/acme/widget-1.toml"))
	writeFile(t, root, "catalog/models/acme/widget-1.toml", strings.Replace(string(raw), `status = "active"`, `status = "deprecated"`, 1))
	writeFile(t, root, "catalog/models/rate-card-orphans.toml", "[[orphan]]\nid = \"ghost/model\"\nreason = \"not served by GET /v1/models\"\n")
	if errs := loadAndValidate(t, root); len(errs) != 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}

	// Stale and resolvable orphans are flagged.
	writeFile(t, root, "catalog/models/rate-card-orphans.toml", "[[orphan]]\nid = \"gone/model\"\nreason = \"not served by GET /v1/models\"\n\n[[orphan]]\nid = \"acme/gadget-2\"\nreason = \"not served by GET /v1/models\"\n")
	errs = loadAndValidate(t, root)
	requireErrContaining(t, errs, `orphan "gone/model" is no longer in the rate card`)
	requireErrContaining(t, errs, `orphan "acme/gadget-2" resolves to registry model`)
}

func TestArtifactsDeterministicAndDriftChecked(t *testing.T) {
	root := fixtureRoot(t)
	reg, errs := LoadRegistry(root)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	a1, err := Artifacts(reg)
	if err != nil {
		t.Fatal(err)
	}
	a2, _ := Artifacts(reg)
	if !reflect.DeepEqual(a1, a2) {
		t.Fatal("artifacts are not deterministic")
	}
	if errs := CheckArtifacts(root, a1); len(errs) != 7 {
		t.Fatalf("missing artifacts must be reported, got %v", errs)
	}
	if err := WriteArtifacts(root, a1); err != nil {
		t.Fatal(err)
	}
	if errs := CheckArtifacts(root, a1); len(errs) != 0 {
		t.Fatalf("unexpected drift: %v", errs)
	}
	writeFile(t, root, "catalog/dist/verified-models.json", "{}\n")
	requireErrContaining(t, CheckArtifacts(root, a1), "out of date")
	writeFile(t, root, "coordinator/internal/billing/public_model_ids_gen.go", "package billing\n")
	requireErrContaining(t, CheckArtifacts(root, a1), "public_model_ids_gen.go is out of date")
	if !strings.Contains(string(a1[publicIDLockFile]), `"gadget-two": "acme/gadget-2"`) {
		t.Fatalf("lock missing fixture entry:\n%s", a1[publicIDLockFile])
	}
	if !strings.Contains(string(a1["gateway/internal/config/public_model_ids_gen.go"]), `"gadget-two": "acme/gadget-2"`) {
		t.Fatalf("generated public ID table missing fixture entry:\n%s", a1["gateway/internal/config/public_model_ids_gen.go"])
	}
	writeFile(t, root, "catalog/dist/extra.json", "{}\n")
	requireErrContaining(t, CheckArtifacts(root, a1), "extra.json is not generated")
	_ = os.Remove(filepath.Join(root, "catalog/dist/extra.json"))

	// Symlinked artifacts are refused for both check and write.
	target := filepath.Join(root, "outside.txt")
	writeFile(t, root, "outside.txt", "keep me")
	vmPath := filepath.Join(root, "catalog/dist/verified-models.json")
	_ = os.Remove(vmPath)
	if err := os.Symlink(target, vmPath); err != nil {
		t.Fatal(err)
	}
	requireErrContaining(t, CheckArtifacts(root, a1), "symlinks are not allowed")
	if err := WriteArtifacts(root, a1); err == nil {
		t.Fatal("WriteArtifacts must refuse a symlinked artifact")
	}
	if got, _ := os.ReadFile(target); string(got) != "keep me" {
		t.Fatal("symlink target was overwritten")
	}

	var vm verifiedModelsDoc
	if err := json.Unmarshal(a1["catalog/dist/verified-models.json"], &vm); err != nil {
		t.Fatal(err)
	}
	if len(vm.Models) != 2 || vm.Models[0].ID != "acme/gadget-2" || vm.Models[0].Verification.Status != "unverified" {
		t.Fatalf("verified models must include every model sorted by id: %+v", vm.Models)
	}
}

func routeConfigJSONKeys() map[string]bool {
	keys := map[string]bool{}
	rt := reflect.TypeOf(config.RouterBackendModelConfig{})
	for i := 0; i < rt.NumField(); i++ {
		name := strings.Split(rt.Field(i).Tag.Get("json"), ",")[0]
		if name != "" && name != "-" {
			keys[name] = true
		}
	}
	return keys
}

// The router snapshot decoder uses DisallowUnknownFields, so every emitted
// key must be a gateway route field and no secret/topology key may appear.
func TestRouterMetadataIsSnapshotCompatibleAndSecretFree(t *testing.T) {
	reg, errs := LoadRegistry(fixtureRoot(t))
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	raw, err := BuildRouterMetadata(reg)
	if err != nil {
		t.Fatal(err)
	}
	var doc routerMetadataDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.TargetSchemaVersion != routerSnapshotSchemaV1 {
		t.Fatalf("target schema = %q", doc.TargetSchemaVersion)
	}
	if len(doc.Models) != 1 || doc.Models[0]["id"] != "acme/widget-1" {
		t.Fatalf("only router-backed models belong in router metadata: %v", doc.Models)
	}
	allowed := routeConfigJSONKeys()
	for k := range doc.Models[0] {
		if !allowed[k] {
			t.Fatalf("emitted key %q is not a gateway route field", k)
		}
		switch k {
		case "api_key", "ehbp_inbound_token", "base_url", "upstreams", "ehbp_upstream_url", "upstream_id":
			t.Fatalf("router metadata must not carry %q", k)
		}
	}
	if doc.Models[0]["discovery_enrich"] != false || doc.Models[0]["custom_tools"] != false {
		t.Fatalf("registry metadata must pin discovery_enrich=false and explicit custom_tools: %v", doc.Models[0])
	}
}

func TestBuildRouterSnapshot(t *testing.T) {
	reg, errs := LoadRegistry(fixtureRoot(t))
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	opts := snapshotOptions{Version: 7, GeneratedAt: "2026-12-10T00:00:00Z"}
	good := `{"breaker_failure_threshold":3,"routes":{"acme/widget-1":{"upstream_id":"vendor-widget","upstreams":[{"base_url":"https://up.example.test/v1"}]}}}`
	out, unrouted, err := BuildRouterSnapshot(reg, []byte(good), opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(unrouted) != 0 {
		t.Fatalf("unrouted = %v", unrouted)
	}
	var snap map[string]json.RawMessage
	if err := json.Unmarshal(out, &snap); err != nil {
		t.Fatal(err)
	}
	var models []map[string]any
	if err := json.Unmarshal(snap["models"], &models); err != nil {
		t.Fatal(err)
	}
	allowed := routeConfigJSONKeys()
	for k := range models[0] {
		if !allowed[k] {
			t.Fatalf("snapshot model key %q unknown to gateway", k)
		}
	}
	if models[0]["context_window"] != float64(131072) || models[0]["upstream_id"] != "vendor-widget" {
		t.Fatalf("snapshot must merge registry metadata with topology: %v", models[0])
	}
	if strings.Contains(string(out), "api_key") {
		t.Fatal("snapshot must not contain api_key")
	}

	bad := map[string]string{
		"metadata key in topology": `{"routes":{"acme/widget-1":{"upstream_id":"x","context_window":1}}}`,
		"inline api key":           `{"routes":{"acme/widget-1":{"upstreams":[{"base_url":"https://up.example.test","api_key":"k"}]}}}`,
		"unknown model":            `{"routes":{"acme/ghost":{"upstream_id":"x"}}}`,
		"apple silicon model":      `{"routes":{"acme/gadget-2":{"upstream_id":"x"}}}`,
		"no upstream":              `{"routes":{"acme/widget-1":{}}}`,
		"userinfo url":             `{"routes":{"acme/widget-1":{"upstream_id":"x","base_url":"https://u:p@up.example.test"}}}`,
		"trailing data":            `{"routes":{"acme/widget-1":{"upstream_id":"x"}}} {}`,
	}
	for name, topo := range bad {
		if _, _, err := BuildRouterSnapshot(reg, []byte(topo), opts); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
	if _, _, err := BuildRouterSnapshot(reg, []byte(good), snapshotOptions{Version: 0, GeneratedAt: opts.GeneratedAt}); err == nil {
		t.Error("version 0 must be rejected")
	}
}

func TestStampVerificationBindsClaims(t *testing.T) {
	root := fixtureRoot(t)
	reg, errs := LoadRegistry(root)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	var widget Model
	for _, m := range reg.Models {
		if m.ID == "acme/widget-1" {
			widget = m
		}
	}
	report := probeReport{SchemaVersion: probeReportSchema, FinishedAt: "2026-12-10T00:00:00Z", Models: []modelReport{
		{ID: "acme/widget-1", Result: resultPass, ClaimsSHA256: ClaimsSHA256(widget)},
		{ID: "acme/gadget-2", Result: resultPass, ClaimsSHA256: strings.Repeat("0", 64)},
	}}
	raw, _ := json.Marshal(report)
	if _, _, err := StampVerification(root, reg, raw, "https://example.test/run/1"); err == nil {
		t.Fatal("non-Actions evidence URL must be refused")
	}
	url := "https://github.com/MalibuAI/malibu-core/actions/runs/42"
	stamped, refused, err := StampVerification(root, reg, raw, url)
	if err != nil || len(stamped) != 1 || len(refused) != 1 || refused[0] != "acme/gadget-2" {
		t.Fatalf("stamped=%v refused=%v err=%v", stamped, refused, err)
	}
	if errs := loadAndValidate(t, root); len(errs) != 0 {
		t.Fatalf("stamped registry must validate: %v", errs)
	}
	// Re-stamping replaces the block instead of appending a second one.
	if _, _, err := StampVerification(root, reg, raw, url); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(root, "catalog/models/acme/widget-1.toml"))
	if strings.Count(string(b), "[verification]") != 1 {
		t.Fatalf("expected exactly one [verification] block:\n%s", b)
	}
	// Any claim change invalidates the block.
	writeFile(t, root, "catalog/models/acme/widget-1.toml", strings.Replace(string(b), "max_output_tokens = 32768", "max_output_tokens = 65536", 1))
	requireErrContaining(t, loadAndValidate(t, root), "claims changed since verification")
}

func TestStampVerificationAcceptsAdvisoryCreatedMismatch(t *testing.T) {
	root := fixtureRoot(t)
	reg, errs := LoadRegistry(root)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	var widget Model
	for _, m := range reg.Models {
		if m.ID == "acme/widget-1" {
			widget = m
		}
	}
	report := probeReport{SchemaVersion: probeReportSchema, FinishedAt: "2026-12-10T00:00:00Z", Models: []modelReport{
		{
			ID:           "acme/widget-1",
			Result:       resultPass,
			ClaimsSHA256: ClaimsSHA256(widget),
			Checks: []checkResult{
				{Name: "metadata_parity", Pass: true},
				{Name: "created_parity", Pass: false, Advisory: true, Detail: "created registry=1790000000 live=1790012345"},
			},
		},
	}}
	raw, _ := json.Marshal(report)
	stamped, refused, err := StampVerification(root, reg, raw, "https://github.com/MalibuAI/malibu-core/actions/runs/42")
	if err != nil || len(stamped) != 1 || stamped[0] != "acme/widget-1" || len(refused) != 0 {
		t.Fatalf("stamped=%v refused=%v err=%v", stamped, refused, err)
	}
	if errs := loadAndValidate(t, root); len(errs) != 0 {
		t.Fatalf("stamped registry must validate: %v", errs)
	}
}

func TestStampVerificationRefusesTEEModels(t *testing.T) {
	root := fixtureRoot(t)
	reg, errs := LoadRegistry(root)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	var tee Model
	for i := range reg.Models {
		if reg.Models[i].ID == "acme/widget-1" {
			reg.Models[i].TrustTier = trustTierTEE
			tee = reg.Models[i]
		}
	}
	report := probeReport{SchemaVersion: probeReportSchema, FinishedAt: "2026-12-10T00:00:00Z", Models: []modelReport{
		{ID: tee.ID, Result: resultPass, ClaimsSHA256: ClaimsSHA256(tee)},
	}}
	raw, _ := json.Marshal(report)
	stamped, refused, err := StampVerification(root, reg, raw, "https://github.com/MalibuAI/malibu-core/actions/runs/42")
	if err != nil || len(stamped) != 0 || len(refused) != 1 || refused[0] != tee.ID {
		t.Fatalf("a gate-only TEE pass must not be stamped: stamped=%v refused=%v err=%v", stamped, refused, err)
	}
	b, _ := os.ReadFile(filepath.Join(root, "catalog/models/acme/widget-1.toml"))
	if strings.Contains(string(b), "[verification]") {
		t.Fatal("TEE model file must not gain a [verification] block")
	}
}

// #117: a public ID is permanent. Once locked it keeps its catalog key after
// its model drops it, and it cannot be reassigned to another model.
func TestPublicIDLockIsAppendOnly(t *testing.T) {
	root := fixtureRoot(t)
	reg, errs := LoadRegistry(root)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	arts, err := Artifacts(reg)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteArtifacts(root, arts); err != nil {
		t.Fatal(err)
	}

	// Renaming widget's public ID keeps the old one, still on widget.
	raw, _ := os.ReadFile(filepath.Join(root, "catalog/models/acme/widget-1.toml"))
	writeFile(t, root, "catalog/models/acme/widget-1.toml", strings.Replace(string(raw), `public_id = "widget-one"`, `public_id = "widget-uno"`, 1))
	if errs := loadAndValidate(t, root); len(errs) != 0 {
		t.Fatalf("renaming a public ID must be allowed: %v", errs)
	}
	reg, _ = LoadRegistry(root)
	table := publicIDTable(reg)
	if table["widget-one"] != "acme/widget-1" || table["widget-uno"] != "acme/widget-1" {
		t.Fatalf("retired public ID dropped: %v", table)
	}

	// Reassigning the retired ID to gadget is refused.
	raw, _ = os.ReadFile(filepath.Join(root, "catalog/models/acme/gadget-2.toml"))
	writeFile(t, root, "catalog/models/acme/gadget-2.toml", strings.Replace(string(raw), `public_id = "gadget-two"`, `public_id = "widget-one"`, 1))
	requireErrContaining(t, loadAndValidate(t, root), "cannot be reassigned")
}

func TestCheckPublicIDLockAppendOnly(t *testing.T) {
	base := map[string]string{"widget-one": "acme/widget-1", "gadget-two": "acme/gadget-2"}
	if errs := CheckPublicIDLockAppendOnly(base, map[string]string{"widget-one": "acme/widget-1", "gadget-two": "acme/gadget-2", "new-one": "acme/new-1"}); len(errs) != 0 {
		t.Fatalf("appending must pass: %v", errs)
	}
	requireErrContaining(t, CheckPublicIDLockAppendOnly(base, map[string]string{"widget-one": "acme/widget-1"}), `"gadget-two" was removed`)
	requireErrContaining(t, CheckPublicIDLockAppendOnly(base, map[string]string{"widget-one": "acme/other", "gadget-two": "acme/gadget-2"}), "cannot be reassigned")

	root := fixtureRoot(t)
	reg, _ := LoadRegistry(root)
	arts, err := Artifacts(reg)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteArtifacts(root, arts); err != nil {
		t.Fatal(err)
	}
	basePath := filepath.Join(t.TempDir(), "base.json")
	if err := os.WriteFile(basePath, arts[publicIDLockFile], 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr strings.Builder
	if code := run([]string{"-root", root, "-lock-base", basePath}, &stdout, &stderr); code != 0 {
		t.Fatalf("unchanged lock must pass: %s", stderr.String())
	}
	writeFile(t, root, publicIDLockFile, "{\"schema_version\":\"malibu.public-model-ids-lock.v1\",\"comment\":\"\",\"public_ids\":{}}\n")
	stderr.Reset()
	if code := run([]string{"-root", root, "-lock-base", basePath}, &stdout, &stderr); code == 0 || !strings.Contains(stderr.String(), "was removed") {
		t.Fatalf("emptied lock must fail: %d %s", code, stderr.String())
	}
}

// A route can switch the Anthropic-native passthrough off in the signed
// topology.
func TestBuildRouterSnapshotCarriesDisableAnthropicNative(t *testing.T) {
	reg, errs := LoadRegistry(fixtureRoot(t))
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	opts := snapshotOptions{Version: 7, GeneratedAt: "2026-12-10T00:00:00Z"}
	topo := `{"routes":{"acme/widget-1":{"upstream_id":"vendor-widget","disable_anthropic_native":true,"upstreams":[{"base_url":"https://up.example.test/v1"}]}}}`
	out, _, err := BuildRouterSnapshot(reg, []byte(topo), opts)
	if err != nil {
		t.Fatal(err)
	}
	var snap struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(out, &snap); err != nil {
		t.Fatal(err)
	}
	if len(snap.Models) != 1 || snap.Models[0]["disable_anthropic_native"] != true {
		t.Fatalf("snapshot must carry disable_anthropic_native: %s", out)
	}
}

// [serving] is supplier-declared, not probe-verified: it must not change the
// claims hash, and it is published in verified-models.json.
func TestServingIsPublishedButNotPartOfClaims(t *testing.T) {
	root := fixtureRoot(t)
	reg, errs := LoadRegistry(root)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	before := ""
	for _, m := range reg.Models {
		if m.ID == "acme/widget-1" {
			before = ClaimsSHA256(m)
		}
	}
	writeFile(t, root, "catalog/models/acme/widget-1.toml", validModelTOML+
		"\n[serving]\nquantization = \"mixed\"\nquantizations = [\"fp8\", \"unknown\"]\n")
	if errs := loadAndValidate(t, root); len(errs) != 0 {
		t.Fatalf("mixed serving must validate: %v", errs)
	}
	reg, _ = LoadRegistry(root)
	var widget Model
	for _, m := range reg.Models {
		if m.ID == "acme/widget-1" {
			widget = m
		}
	}
	if got := ClaimsSHA256(widget); got != before {
		t.Fatalf("serving changed claims hash: %s != %s", got, before)
	}
	raw, err := BuildVerifiedModels(reg)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Models []struct {
			ID      string          `json:"id"`
			Serving *map[string]any `json:"serving"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	for _, m := range doc.Models {
		switch m.ID {
		case "acme/widget-1":
			if m.Serving == nil {
				t.Fatal("widget-1 serving missing from verified-models.json")
			}
			want := map[string]any{"quantization": "mixed", "quantizations": []any{"fp8", "unknown"}, "precision_source": "unknown"}
			if !reflect.DeepEqual(*m.Serving, want) {
				t.Fatalf("serving = %v, want %v", *m.Serving, want)
			}
		default:
			if m.Serving != nil {
				t.Fatalf("%s: serving must be omitted when not declared", m.ID)
			}
		}
	}
	// The gateway's /v1/models table carries the same values: the mixed list
	// only for mixed, and no row for a model without [serving].
	gen, err := BuildServingPrecisionGo(reg)
	if err != nil {
		t.Fatal(err)
	}
	wantRow := `"acme/widget-1": {Quantization: "mixed", Quantizations: []string{"fp8", "unknown"}, PrecisionSource: "unknown"},`
	if !strings.Contains(string(gen), wantRow) {
		t.Fatalf("generated serving table missing %s:\n%s", wantRow, gen)
	}
	if strings.Count(string(gen), "Quantization:") != 1 {
		t.Fatalf("generated serving table must list only models with [serving]:\n%s", gen)
	}

	writeFile(t, root, "catalog/models/acme/widget-1.toml", validModelTOML+
		"\n[serving]\nquantization = \"fp8\"\nprecision_source = \"published_weights\"\n")
	if errs := loadAndValidate(t, root); len(errs) != 0 {
		t.Fatalf("concrete serving must validate: %v", errs)
	}
	reg, _ = LoadRegistry(root)
	gen, err = BuildServingPrecisionGo(reg)
	if err != nil {
		t.Fatal(err)
	}
	wantRow = `"acme/widget-1": {Quantization: "fp8", PrecisionSource: "published_weights"},`
	if !strings.Contains(string(gen), wantRow) {
		t.Fatalf("generated serving table missing %s:\n%s", wantRow, gen)
	}
}

// TestRepositoryServingPublishedAsDocumented checks the committed feed, not a
// fixture: every catalog model with [serving] appears in verified-models.json
// with the same quantization, and precision_source is the TOML value or the
// output-only default "unknown".
func TestRepositoryServingPublishedAsDocumented(t *testing.T) {
	root, err := findRoot(".")
	if err != nil {
		t.Fatal(err)
	}
	reg, errs := LoadRegistry(root)
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	raw, err := os.ReadFile(filepath.Join(root, "catalog", "dist", "verified-models.json"))
	if err != nil {
		t.Fatal(err)
	}
	var feed struct {
		Models []struct {
			ID      string         `json:"id"`
			Serving map[string]any `json:"serving"`
		} `json:"models"`
	}
	if err := json.Unmarshal(raw, &feed); err != nil {
		t.Fatal(err)
	}
	published := map[string]map[string]any{}
	for _, m := range feed.Models {
		if m.Serving != nil {
			published[m.ID] = m.Serving
		}
	}
	checked := 0
	for _, m := range reg.Models {
		if m.Serving == nil {
			continue
		}
		got, ok := published[m.ID]
		if !ok {
			continue // not in the verified feed (not verified yet)
		}
		checked++
		if got["quantization"] != m.Serving.Quantization {
			t.Errorf("%s: published quantization %v, TOML %q", m.ID, got["quantization"], m.Serving.Quantization)
		}
		want := m.Serving.PrecisionSource
		if want == "" {
			want = "unknown"
		}
		if got["precision_source"] != want {
			t.Errorf("%s: published precision_source %v, want %q", m.ID, got["precision_source"], want)
		}
	}
	if checked == 0 {
		t.Fatal("no published [serving] entries checked")
	}
}
