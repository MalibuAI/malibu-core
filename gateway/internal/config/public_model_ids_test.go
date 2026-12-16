package config

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

var coordinatorPublicIDsPath = filepath.Join("..", "..", "..", "coordinator", "internal", "billing", "public_model_ids_gen.go")

// model-verify generates both copies of the #117 public ID table; this fails
// if one is edited or regenerated without the other.
func TestPublicModelIDsMatchCoordinator(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), coordinatorPublicIDsPath, nil, 0)
	if err != nil {
		t.Fatalf("parse coordinator public ID table: %v", err)
	}
	coordinator := map[string]string{}
	found := false
	ast.Inspect(file, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok || len(spec.Names) != 1 || spec.Names[0].Name != "publicModelIDs" || len(spec.Values) != 1 {
			return true
		}
		lit, ok := spec.Values[0].(*ast.CompositeLit)
		if !ok {
			t.Fatal("coordinator publicModelIDs is not a map literal")
		}
		found = true
		for _, elt := range lit.Elts {
			kv := elt.(*ast.KeyValueExpr)
			coordinator[unquote(t, kv.Key)] = unquote(t, kv.Value)
		}
		return true
	})
	if !found || len(coordinator) == 0 {
		t.Fatal("coordinator publicModelIDs not found")
	}
	if !maps.Equal(coordinator, publicModelIDs) {
		t.Fatalf("gateway and coordinator public ID tables differ (run: make model-registry-generate)\ngateway: %v\ncoordinator: %v", publicModelIDs, coordinator)
	}
}

func TestPublicModelIDsResolveToCatalogKeys(t *testing.T) {
	cases := map[string]string{
		"glm-5.3-flash":                       "zai-org/glm-5.3-flash",
		"glm-5.3-uncensored":                  "zai-org/glm-5.3-uncensored",
		"deepseek-v4.1-flash-1214":            "deepseek/deepseek-v4.1-flash-1214",
		"deepseek-v4.1-flash-uncensored":      "deepseek/deepseek-v4.1-flash-uncensored",
		"kimi-k3.1-pro-uncensored":            "moonshotai/kimi-k3.1-pro-uncensored",
		"claude-sonnet-5.5":                   "anthropic/claude-sonnet-5.5",
		"qwen3-coder-30b":                     "qwen3-coder-30b-a3b-instruct",
		"qwen3.6-35b":                         "qwen3.6-35b-a3b",
		"dolphin-mistral-24b-venice":          "cognitivecomputations/dolphin-mistral-24b-venice-edition",
		"deepseek-v4.1-flash-1214-uncensored": "deepseek/deepseek-v4.1-flash-1214-uncensored",
		"gpt-6.2-sol":                         "gpt-6.2-sol",
		"gemini-4-carbon":                     "gemini-4-carbon",
		"grok-4.7":                            "x-ai/grok-4.7",
		"mimo-v2.6-pro":                       "xiaomi/mimo-v2.6-pro",
		"glm-5.2":                             "z-ai/glm-5.2",
	}
	for public, want := range cases {
		for _, spelling := range []string{public, "malibu/" + public} {
			if got := NormalizeModelKey(spelling); got != want {
				t.Errorf("NormalizeModelKey(%q) = %q, want %q", spelling, got, want)
			}
		}
	}
	for _, spelling := range []string{"malibu/pool/abc/model", "MALIBU/pool/abc/model", "malibu/qwen/pool/abc/model", "malibu/mlx-community/pool/abc/model", "malibu/openai/pool/abc/model"} {
		if got := NormalizeModelKey(spelling); strings.HasPrefix(got, "pool/") {
			t.Errorf("%q must not normalize into the pool namespace: %q", spelling, got)
		}
	}
}

// #117 requirement 1, pinned against main: every legacy model ID in the
// golden corpus (catalog ids and aliases, exact aliases, rate-card rows, the
// live GET /v1/models snapshot, models.dev ids, and their case, namespace and
// suffix variants) resolves exactly as it did before public IDs existed. Only
// an input that is exactly a public ID may resolve differently.
func TestModelKeyGoldenCorpusUnchanged(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "test", "fixtures", "model-key-golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Cases map[string]string `json:"cases"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Cases) < 500 {
		t.Fatalf("golden corpus too small: %d", len(doc.Cases))
	}
	exempt := 0
	for in, want := range doc.Cases {
		if _, public := publicModelIDs[publicModelIDKey(in)]; public {
			exempt++
			continue
		}
		if got := NormalizeModelKey(in); got != want {
			t.Errorf("NormalizeModelKey(%q) = %q, main returned %q", in, got, want)
		}
	}
	if exempt == 0 {
		t.Fatal("expected the corpus to contain bare public IDs")
	}
	// Look-alike spellings never fold onto a public ID's catalog key: the
	// table matches the exact public spelling only.
	for in, want := range map[string]string{
		"mlx-community/Kimi-K3-4bit":   "kimi-k3",
		"Qwen/Qwen3.5-35B":             "qwen3.5-35b",
		"google/gemma-4-26b":           "gemma-4-26b",
		"qwen/claude-opus-5.5":         "claude-opus-5.5",
		"z-ai/glm-5.3-uncensored":      "z-ai/glm-5.3-uncensored",
		"kimi-k3-free":                 "kimi-k3",
		"malibu/mlx-community/kimi-k3": "kimi-k3",
	} {
		if got := NormalizeModelKey(in); got != want {
			t.Errorf("NormalizeModelKey(%q) = %q, want unchanged %q", in, got, want)
		}
	}
	for key, target := range publicModelIDs {
		if strings.ContainsAny(key, "/ ") || key != strings.ToLower(key) {
			t.Errorf("public key %q is not a bare lowercase ID", key)
		}
		if _, isExact := exactModelKeyAliases[key]; isExact {
			t.Errorf("public key %q shadows an exact alias", key)
		}
		if NormalizeModelKeyWithoutPublicIDs(target) != target || NormalizeModelKey(target) != target {
			t.Errorf("public target %q is not a fixed point", target)
		}
	}
}

func TestModelAliasesIncludesPublicModelIDs(t *testing.T) {
	for model, public := range map[string]string{
		"deepseek/deepseek-v4.1-flash-uncensored": "deepseek-v4.1-flash-uncensored",
		"anthropic/claude-opus-5.5":               "claude-opus-5.5",
		"z-ai/glm-5.3-flash":                      "glm-5.3-flash",
	} {
		if aliases := ModelAliases(model); !slices.Contains(aliases, public) {
			t.Errorf("ModelAliases(%q) missing public ID %q: %v", model, public, aliases)
		}
	}
}

func TestPublicModelIDFor(t *testing.T) {
	cases := map[string]string{
		"Solstice-AI/GLM-5.3-Flash-UNCENSORED-mlx-oQ4e-DFlash2": "glm-5.3-flash-uncensored",
		"zai-org/glm-5.3-flash":                                 "glm-5.3-flash",
		"z-ai/glm-5.3-flash":                                    "glm-5.3-flash",
		"mlx-community/Qwen3-8B-4bit":                           "qwen3-8b",
		"mlx-community/Llama-3.2-3B-Instruct-4bit":              "llama-3.2-3b-instruct",
		"deepseek/deepseek-v4.1-flash-uncensored":               "deepseek-v4.1-flash-uncensored",
		"deepseek/deepseek-v4.1-flash-uncensored-tee":           "deepseek-v4.1-flash-uncensored-tee",
		"qwen/qwen-4-35b-a3b-uncensored":                        "qwen-4-35b-uncensored",
		"qwen/qwen3-coder-30b-a3b-instruct":                     "qwen3-coder-30b",
		"malibu/deepseek-v4.1-flash-uncensored":                 "deepseek-v4.1-flash-uncensored",
		"pool/abc/qwen3-8b":                                     "",
		"custom/unregistered-model":                             "",
	}
	for in, want := range cases {
		if got := PublicModelIDFor(in); got != want {
			t.Errorf("PublicModelIDFor(%q) = %q, want %q", in, got, want)
		}
	}
}

// The optional malibu/ prefix (#117 decision): "malibu/" + any legacy ID in
// the golden corpus resolves exactly like that ID, except that it never
// resolves into pool/.
func TestMalibuPrefixResolvesLikeLegacyID(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "test", "fixtures", "model-key-golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Cases map[string]string `json:"cases"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	checked := 0
	for in := range doc.Cases {
		if in != strings.TrimSpace(in) || strings.HasPrefix(strings.ToLower(in), "malibu/") {
			continue
		}
		got, want := NormalizeModelKey("malibu/"+in), NormalizeModelKey(in)
		if strings.HasPrefix(NormalizeModelKeyWithoutPublicIDs(in), "pool/") {
			if strings.HasPrefix(got, "pool/") {
				t.Errorf("NormalizeModelKey(%q) = %q, must not resolve into pool/", "malibu/"+in, got)
			}
			continue
		}
		if got != want {
			t.Errorf("NormalizeModelKey(%q) = %q, want %q (as %q)", "malibu/"+in, got, want, in)
		}
		checked++
	}
	if checked < 500 {
		t.Fatalf("too few malibu/ cases checked: %d", checked)
	}
}

// Any "pool" path segment is reserved, matching the coordinator gate.
func TestIsPoolModelIDReservesPoolSegment(t *testing.T) {
	for _, in := range []string{"pool/x", "qwen/pool/x", "malibu/pool/x", "malibu/qwen/pool/x", "mlx-community/qwen/pool/x", "acme/pool/x", "Qwen/Pool/x"} {
		if !IsPoolModelID(in) {
			t.Errorf("IsPoolModelID(%q) = false", in)
		}
	}
	for _, in := range []string{"qwen/qwen3-8b", "pool-party/model", "acme/pooled-x", "deepseek/deepseek-v4.1-flash"} {
		if IsPoolModelID(in) {
			t.Errorf("IsPoolModelID(%q) = true", in)
		}
	}
}

func TestOverlayModelIDAndDemandHelpers(t *testing.T) {
	if !HasCompiledPublicModelID("grok-4.7") || HasCompiledPublicModelID("nova-frontier-1") {
		t.Fatal("HasCompiledPublicModelID mismatch")
	}
	pubToCanon := map[string]string{"nova-frontier-1": "vendor/nova-frontier-1-preview"}
	canonToPub := map[string]string{"vendor/nova-frontier-1-preview": "nova-frontier-1"}
	demandSet := map[string]struct{}{"vendor/nova-frontier-1-preview": {}}

	if got := NormalizeModelKeyWithOverlay("malibu/nova-frontier-1", pubToCanon); got != "vendor/nova-frontier-1-preview" {
		t.Fatalf("NormalizeModelKeyWithOverlay = %q, want vendor/nova-frontier-1-preview", got)
	}
	if got := PublicModelIDForWithOverlay("vendor/nova-frontier-1-preview", pubToCanon, canonToPub); got != "nova-frontier-1" {
		t.Fatalf("PublicModelIDForWithOverlay(canon) = %q, want nova-frontier-1", got)
	}
	if got := PublicModelIDForWithOverlay("pool/acct/vendor/nova-frontier-1-preview", pubToCanon, canonToPub); got != "" {
		t.Fatalf("PublicModelIDForWithOverlay(pool) = %q, want empty", got)
	}
	if got := PublicModelIDForWithOverlay("x-ai/grok-4.7", pubToCanon, canonToPub); got != "grok-4.7" {
		t.Fatalf("PublicModelIDForWithOverlay(compiled) = %q, want grok-4.7", got)
	}
	if !KnownDemandModelIDWithOverlay("nova-frontier-1", demandSet, pubToCanon) {
		t.Fatal("KnownDemandModelIDWithOverlay did not match overlay public id")
	}
}
