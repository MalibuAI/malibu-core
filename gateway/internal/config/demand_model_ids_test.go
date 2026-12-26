package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// #2530 5.4: every catalog row is demand-known under each accepted spelling,
// matched by NormalizeModelKey; near misses are not.
func TestKnownDemandModelIDMatchesCatalogSpellings(t *testing.T) {
	for _, model := range []string{
		"prism-ml/ternary-bonsai-2-2b-mlx-2bit", "prism-ml/Ternary-Bonsai-2-2B-mlx-2bit",
		"qwen2-vl-2b-instruct", "mlx-community/Qwen2-VL-2B-Instruct-4bit", "qwen/qwen2-vl-2b-instruct",
		"qwen3.6-27b", "qwen/qwen3.6-27b", "QWEN/Qwen3.6-27B", "mlx-community/Qwen3.6-27B-4bit",
		"Hygaard/Sage-S2.1-Flash-oQ4e-mtp", "hygaard/sage-s2.1-flash-oq4e-mtp", "sage-s2.1-flash-oq4e-mtp",
		"glm-5.3-flash", "ZAI-ORG/GLM-5.3-Flash", "google/gemma-4-26b-a4b-it", "google-gemma-4-26b-a4b-it",
		"openai/gpt-6.2-astra", "gpt-6.2-astra", "anthropic/claude-opus-5.5", "anthropic/claude-sonnet-5.5",
		"anthropic/claude-fable-5.2", "google/gemini-4-hydrogen", "gemini-4-hydrogen", "google/gemini-4-neon", "gemini-4-neon", "z-ai/glm-5.3", "z-ai/glm-5.3-flashx", "glm-5.3-flashx", "z-ai/glm-5.4", "z-ai/glm-5.2", "tencent/hy4.1-flash",
		"moonshotai/kimi-k3", "deepseek/deepseek-v4.1-flash", "deepseek/deepseek-v4.1-flash-1214", "deepseek-v4.1-flash-1214", "deepseek/deepseek-v4-pro-0813",
		"moonshotai/kimi-k3.1-pro", "deepseek/deepseek-v4.1-flash-uncensored-tee", "deepseek-v4.1-flash-1214-uncensored-fast", "deepseek-v4.1-flash-1214-uncensored-tee",
		"Qwen/Qwen3-8B", "Qwen/Qwen3-14B", "qwen/qwen3-14b", "Qwen/Qwen3-32B-FP8", "qwen3-32b-fp8",
		"deepseek/deepseek-v4.1-flash-1214-uncensored", "deepseek-v4.1-flash-1214-uncensored",
		"openai/gpt-6.2-sol", "gpt-6.2-sol", "openai/gpt-6.1-sol", "gpt-6.1-sol",
		"openai/gpt-6-astra", "gpt-6-astra", "openai/gpt-5.6-sol", "gpt-5.6-sol",
		"anthropic/claude-sonnet-5", "anthropic/claude-fable-5.1",
		"google/gemini-4-carbon", "gemini-4-carbon", "google/gemini-4-argon", "gemini-4-argon",
		"x-ai/grok-4.7", "xiaomi/mimo-v2.6-pro", "moonshotai/kimi-k3.1-pro-highspeed", "deepseek/deepseek-v4-pro",
		"llama", "test-model",
	} {
		if !KnownDemandModelID(model) {
			t.Errorf("%q must be a known demand model id", model)
		}
	}
	for _, model := range []string{
		"", "unknown_model_id", "qwen3.6-27bx", "prism-ml/ternary-bonsai-2-2b", "qwen2-vl-7b-instruct",
		"zai-org/glm-5.3", "some-org/private-finetune", "qwen/glm-5.3-flash",
	} {
		if KnownDemandModelID(model) {
			t.Errorf("%q must not be a known demand model id", model)
		}
	}
}

// #2530 5.4: the list is pinned to the candidate catalog, so a row added there
// without a demand entry fails here instead of landing in unknown_model_id.
func TestKnownDemandModelIDCoversCandidateCatalog(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "catalog", "autotune", "autotune-candidates.json"))
	if err != nil {
		t.Fatalf("read candidate catalog: %v", err)
	}
	var catalog struct {
		Rows map[string]struct {
			ModelID string `json:"model_id"`
		} `json:"rows"`
	}
	if err := json.Unmarshal(data, &catalog); err != nil || len(catalog.Rows) == 0 {
		t.Fatalf("parse candidate catalog: %v (%d rows)", err, len(catalog.Rows))
	}
	for key, row := range catalog.Rows {
		for _, model := range []string{key, row.ModelID} {
			if !KnownDemandModelID(model) {
				t.Errorf("catalog row %q: %q is not a known demand model id", key, model)
			}
		}
	}
}
