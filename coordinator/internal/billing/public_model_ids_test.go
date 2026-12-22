package billing

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/poolmanifest"
)

// #117: the approved public IDs resolve to their catalog keys, with or
// without a client's "malibu/" provider prefix.
func TestPublicModelIDsResolveToCatalogKeys(t *testing.T) {
	cases := map[string]string{
		"glm-5.3-flash":                       "zai-org/glm-5.3-flash",
		"glm-5.3-flash-uncensored":            "zai-org/glm-5.3-flash-uncensored",
		"glm-5.3-uncensored":                  "zai-org/glm-5.3-uncensored",
		"deepseek-v4.1-flash":                 "deepseek/deepseek-v4.1-flash",
		"deepseek-v4.1-flash-1214":            "deepseek/deepseek-v4.1-flash-1214",
		"deepseek-v4.1-flash-uncensored":      "deepseek/deepseek-v4.1-flash-uncensored",
		"deepseek-v4.1-flash-uncensored-tee":  "deepseek/deepseek-v4.1-flash-uncensored-tee",
		"kimi-k3.1-pro":                       "moonshotai/kimi-k3.1-pro",
		"claude-opus-5.5":                     "anthropic/claude-opus-5.5",
		"gpt-6.2-astra":                       "gpt-6.2-astra",
		"qwen3-coder-30b":                     "qwen3-coder-30b-a3b-instruct",
		"qwen-4-35b-uncensored":               "qwen-4-35b-a3b-uncensored",
		"gemma-4-26b":                         "google-gemma-4-26b-a4b-it",
		"nemotron-3.5-bolt-74b":               "nemotron-3.5-bolt-74b-a9b",
		"qwen3-8b":                            "qwen3-8b",
		"llama-3.2-3b-instruct":               "meta-llama/llama-3.2-3b-instruct",
		"deepseek-v4.1-flash-1214-uncensored": "deepseek/deepseek-v4.1-flash-1214-uncensored",
		"gpt-6.2-sol":                         "gpt-6.2-sol",
		"gemini-4-carbon":                     "gemini-4-carbon",
		"grok-4.7":                            "x-ai/grok-4.7",
		"mimo-v2.6-pro":                       "xiaomi/mimo-v2.6-pro",
		"glm-5.2":                             "z-ai/glm-5.2",
	}
	for _, spelling := range []string{"malibu/pool/abc/model", "MALIBU/pool/abc/model", "malibu/qwen/pool/abc/model", "malibu/mlx-community/pool/abc/model", "malibu/openai/pool/abc/model"} {
		if got := NormalizeModelKey(spelling); strings.HasPrefix(got, "pool/") {
			t.Errorf("%q must not normalize into the pool namespace: %q", spelling, got)
		}
	}
	for public, want := range cases {
		for _, spelling := range []string{public, "malibu/" + public, "Malibu/" + public} {
			if got := NormalizeModelKey(spelling); got != want {
				t.Errorf("NormalizeModelKey(%q) = %q, want %q", spelling, got, want)
			}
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
		if normalizeModelKeyWithoutPublicIDs(target) != target || NormalizeModelKey(target) != target {
			t.Errorf("public target %q is not a fixed point", target)
		}
	}
}

// Phase A is accept-only: public IDs are not advertised as aliases yet, so
// GET /v1/models output is unchanged.
func TestPublicModelIDsNotListedAsAliases(t *testing.T) {
	for model, public := range map[string]string{
		"deepseek/deepseek-v4.1-flash-uncensored":         "deepseek-v4.1-flash-uncensored",
		"moonshotai/kimi-k3.1-pro":                        "kimi-k3.1-pro",
		"mlx-community/Qwen3-Coder-30B-A3B-Instruct-4bit": "qwen3-coder-30b",
	} {
		if aliases := ModelAliases(model); slices.Contains(aliases, public) {
			t.Errorf("ModelAliases(%q) advertises public ID %q: %v", model, public, aliases)
		}
	}
	if !ModelsEquivalent("qwen3-coder-30b", "mlx-community/Qwen3-Coder-30B-A3B-Instruct-4bit") {
		t.Error("public ID does not match the served artifact")
	}
	if ModelsEquivalent("qwen3-coder-30b", "qwen/qwen3-30b-a3b-instruct-2507") {
		t.Error("public ID matches a different model")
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
		if strings.HasPrefix(normalizeModelKeyWithoutPublicIDs(in), "pool/") {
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

// Only declared free SKUs bill $0 on a wholesale statement: an id ending in
// -free that resolves to a declared free model. Any other id ending in -free
// bills as its paid model.
func TestIsWholesaleFreeSKUOnlyDeclaredSKUs(t *testing.T) {
	for _, in := range []string{
		"mlx-community/Llama-3.2-3B-Instruct-4bit-free", " MLX-COMMUNITY/llama-3.2-3b-instruct-4bit-free ",
		"llama-3.2-3b-instruct-free", "malibu/mlx-community/llama-3.2-3b-instruct-4bit-free", "meta-llama/llama-3.2-3b-instruct-free",
	} {
		if !IsWholesaleFreeSKU(in) {
			t.Errorf("IsWholesaleFreeSKU(%q) = false, want declared free SKU", in)
		}
	}
	for _, in := range []string{
		"mlx-community/Llama-3.2-3B-Instruct-4bit", "meta-llama/llama-3.2-3b-instruct", "anthropic/claude-opus-5.5-free", "claude-opus-5.5-free",
		"deepseek/deepseek-v4.1-flash-uncensored-free", "mlx-community/Qwen3-8B-4bit-free", "-free", "",
	} {
		if IsWholesaleFreeSKU(in) {
			t.Errorf("IsWholesaleFreeSKU(%q) = true, want paid", in)
		}
	}
}

// The coordinator pool gate covers every spelling NormalizeModelKey folds
// into pool/, so no alias reaches a pool model past it.
func TestPoolGateCoversNormalizedPoolSpellings(t *testing.T) {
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
	inputs := []string{"pool/x", "POOL/x", " pool/x", "qwen/pool/x", "openai/pool/x", "mlx-community/pool/x", "google/pool/x",
		"meta-llama/pool/x", "nvidia/pool/x", "Qwen/Pool/x", "qwen/pool/x-free", "qwen/pool/x-4bit", "malibu/pool/x",
		"malibu/qwen/pool/x", "mlx-community/qwen/pool/x", "qwen/ pool /x", "acme/pool/x"}
	for in := range doc.Cases {
		inputs = append(inputs, in, "qwen/"+in, "pool/"+in)
	}
	for _, in := range inputs {
		if strings.HasPrefix(NormalizeModelKey(in), "pool/") && !poolmanifest.IsPoolModelID(in) {
			t.Errorf("NormalizeModelKey(%q) = %q but the pool gate misses it", in, NormalizeModelKey(in))
		}
	}
	for in := range doc.Cases {
		if poolmanifest.IsPoolModelID(in) {
			t.Errorf("legacy model %q gated as a pool id", in)
		}
	}
}
