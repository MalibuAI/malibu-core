package billing

import (
	"slices"
	"testing"
)

// #117: the approved public IDs resolve to their catalog keys, with or
// without a client's "malibu/" provider prefix.
func TestPublicModelIDsResolveToCatalogKeys(t *testing.T) {
	cases := map[string]string{
		"glm-5.3-flash":                      "zai-org/glm-5.3-flash",
		"glm-5.3-flash-uncensored":           "zai-org/glm-5.3-flash-uncensored",
		"glm-5.3-uncensored":                 "zai-org/glm-5.3-uncensored",
		"deepseek-v4.1-flash":                "deepseek/deepseek-v4.1-flash",
		"deepseek-v4.1-flash-uncensored":     "deepseek/deepseek-v4.1-flash-uncensored",
		"deepseek-v4.1-flash-uncensored-tee": "deepseek/deepseek-v4.1-flash-uncensored-tee",
		"kimi-k3.1-pro":                      "moonshotai/kimi-k3.1-pro",
		"claude-opus-5.5":                    "anthropic/claude-opus-5.5",
		"gpt-6.2-astra":                      "gpt-6.2-astra",
		"qwen3-coder-30b":                    "qwen3-coder-30b-a3b-instruct",
		"qwen-4-35b-uncensored":              "qwen-4-35b-a3b-uncensored",
		"gemma-4-26b":                        "google-gemma-4-26b-a4b-it",
		"nemotron-3.5-bolt-74b":              "nemotron-3.5-bolt-74b-a9b",
		"qwen3-8b":                           "qwen3-8b",
		"llama-3.2-3b-instruct":              "meta-llama/llama-3.2-3b-instruct",
	}
	if got := NormalizeModelKey("malibu/pool/abc/model"); got != "malibu/pool/abc/model" {
		t.Errorf("malibu/pool/ must not normalize into the pool namespace: %q", got)
	}
	for public, want := range cases {
		for _, spelling := range []string{public, "malibu/" + public, "Malibu/" + public} {
			if got := NormalizeModelKey(spelling); got != want {
				t.Errorf("NormalizeModelKey(%q) = %q, want %q", spelling, got, want)
			}
		}
	}
}

// #117 requirement 1: the public table never changes how an existing ID
// resolves. Every generated key is outside the legacy identity space.
func TestPublicModelIDsDoNotChangeLegacyResolution(t *testing.T) {
	legacy := []string{
		"Jundot/GLM-5.3-Flash-oQ4e-mtp", "Solstice-AI/GLM-5.3-Flash-UNCENSORED-mlx-oQ4e-DFlash2",
		"grant-ai/GLM-5.3-Flash-Abliterated-MLX-4bit", "mlx-community/Qwen3-Coder-30B-A3B-Instruct-4bit",
		"mlx-community/Qwen3-8B-4bit", "mlx-community/Llama-3.2-3B-Instruct-4bit",
		"deepseek/deepseek-v4.1-flash", "deepseek/deepseek-v4.1-flash-uncensored",
		"moonshotai/kimi-k3.1-pro-uncensored", "openai/gpt-6.2-astra", "qwen/qwen-4-35b-a3b-uncensored",
		"zai-org/glm-5.3-flash", "z-ai/glm-5.3-flash", "glm-5.3-flash-uncensored",
		"tensorfold/deepseek-v4-flash-0731-mxfp4-mlx", "autisticaf/huihui-qwen3.8-27b-abliterated-mlx",
		"openai/gpt-oss-20b", "mlx-community/gpt-oss-20b-MXFP4-Q8", "qwen3-coder-30b-a3b-instruct-free",
	}
	for alias, target := range exactModelKeyAliases {
		legacy = append(legacy, alias, target)
	}
	for _, id := range legacy {
		if got, want := NormalizeModelKey(id), legacyNormalizeModelKey(id); got != want {
			t.Errorf("NormalizeModelKey(%q) = %q, legacy %q", id, got, want)
		}
	}
	for key, target := range publicModelIDs {
		if legacyNormalizeModelKey(key) != key {
			t.Errorf("public key %q is not a legacy normalized form", key)
		}
		if _, isExact := exactModelKeyAliases[key]; isExact {
			t.Errorf("public key %q shadows an exact alias", key)
		}
		if legacyNormalizeModelKey(target) != target || NormalizeModelKey(target) != target {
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
