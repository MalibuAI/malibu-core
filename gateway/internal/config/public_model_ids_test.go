package config

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"path/filepath"
	"slices"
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
		"glm-5.3-flash":                  "zai-org/glm-5.3-flash",
		"glm-5.3-uncensored":             "zai-org/glm-5.3-uncensored",
		"deepseek-v4.1-flash-uncensored": "deepseek/deepseek-v4.1-flash-uncensored",
		"kimi-k3.1-pro-uncensored":       "moonshotai/kimi-k3.1-pro-uncensored",
		"claude-sonnet-5.5":              "anthropic/claude-sonnet-5.5",
		"qwen3-coder-30b":                "qwen3-coder-30b-a3b-instruct",
		"qwen3.6-35b":                    "qwen3.6-35b-a3b",
		"dolphin-mistral-24b-venice":     "cognitivecomputations/dolphin-mistral-24b-venice-edition",
	}
	for public, want := range cases {
		for _, spelling := range []string{public, "malibu/" + public} {
			if got := NormalizeModelKey(spelling); got != want {
				t.Errorf("NormalizeModelKey(%q) = %q, want %q", spelling, got, want)
			}
		}
	}
	if got := NormalizeModelKey("malibu/pool/abc/model"); got != "malibu/pool/abc/model" {
		t.Errorf("malibu/pool/ must not normalize into the pool namespace: %q", got)
	}
}

func TestPublicModelIDsDoNotChangeLegacyResolution(t *testing.T) {
	legacy := []string{
		"Jundot/GLM-5.3-Flash-oQ4e-mtp", "Solstice-AI/GLM-5.3-Flash-UNCENSORED-mlx-oQ4e-DFlash2",
		"mlx-community/Qwen3-Coder-30B-A3B-Instruct-4bit", "mlx-community/Qwen3-8B-4bit",
		"deepseek/deepseek-v4.1-flash", "deepseek/deepseek-v4.1-flash-uncensored",
		"moonshotai/kimi-k3.1-pro-uncensored", "openai/gpt-6.2-astra", "qwen/qwen-4-35b-a3b-uncensored",
		"zai-org/glm-5.3-uncensored", "anthropic/claude-opus-5.5", "google/gemini-4-neon",
	}
	for alias, target := range exactModelKeyAliases {
		legacy = append(legacy, alias, target)
	}
	for _, id := range legacy {
		if got, want := NormalizeModelKey(id), LegacyNormalizeModelKey(id); got != want {
			t.Errorf("NormalizeModelKey(%q) = %q, legacy %q", id, got, want)
		}
	}
	for model, public := range map[string]string{
		"deepseek/deepseek-v4.1-flash-uncensored": "deepseek-v4.1-flash-uncensored",
		"anthropic/claude-opus-5.5":               "claude-opus-5.5",
	} {
		if aliases := ModelAliases(model); slices.Contains(aliases, public) {
			t.Errorf("ModelAliases(%q) advertises public ID %q before the flip: %v", model, public, aliases)
		}
	}
}
