package config

import (
	"slices"
	"strings"
	"testing"
)

func TestNormalizeRoutedReasoningEffortAndCapabilities(t *testing.T) {
	qwen := RouterBackendModelConfig{
		ID:         "qwen/qwen-4-35b-a3b-uncensored",
		UpstreamID: "qwen/qwen3-next-80b",
		Reasoning:  true,
	}
	wantQwen := []string{"none", "low", "high", "xhigh", "max"}
	if got := qwen.EffectiveSupportedReasoningEfforts(); !slices.Equal(got, wantQwen) {
		t.Fatalf("qwen efforts = %v, want %v", got, wantQwen)
	}
	for in, want := range map[string]string{
		"none":    "none",
		"minimal": "low",
		"low":     "low",
		"medium":  "high",
		"high":    "high",
		"xhigh":   "xhigh",
		"max":     "max",
		"MEDIUM":  "high",
	} {
		if got := NormalizeRoutedReasoningEffort(qwen, in); got != want {
			t.Fatalf("NormalizeRoutedReasoningEffort(qwen, %q) = %q, want %q", in, got, want)
		}
	}

	kimi := RouterBackendModelConfig{
		ID:         "moonshotai/kimi-k3.1-pro-uncensored",
		UpstreamID: "moonshotai/kimi-k2.5",
		Reasoning:  true,
	}
	wantKimi := []string{"low", "high", "max"}
	if got := kimi.EffectiveSupportedReasoningEfforts(); !slices.Equal(got, wantKimi) {
		t.Fatalf("kimi efforts = %v, want %v", got, wantKimi)
	}
	for in, want := range map[string]string{
		"none":    "low",
		"minimal": "low",
		"low":     "low",
		"medium":  "high",
		"high":    "high",
		"xhigh":   "high",
		"max":     "max",
	} {
		if got := NormalizeRoutedReasoningEffort(kimi, in); got != want {
			t.Fatalf("NormalizeRoutedReasoningEffort(kimi, %q) = %q, want %q", in, got, want)
		}
	}

	// Explicit reasoning_effort_map takes precedence over default inference.
	mapped := RouterBackendModelConfig{
		ID:                 "custom/model",
		ReasoningEffortMap: map[string]string{"medium": "low"},
	}
	if got := NormalizeRoutedReasoningEffort(mapped, "medium"); got != "low" {
		t.Fatalf("explicit map medium = %q, want low", got)
	}
	if got := NormalizeRoutedReasoningEffort(mapped, "high"); got != "high" {
		t.Fatalf("unmapped high = %q, want high", got)
	}

	// Unrestricted model leaves values untouched.
	unrestricted := RouterBackendModelConfig{ID: "deepseek/deepseek-v4.1-flash", Reasoning: true}
	if got := NormalizeRoutedReasoningEffort(unrestricted, "medium"); got != "medium" {
		t.Fatalf("unrestricted medium = %q, want medium", got)
	}
}

func TestIsOpenAICustomToolModel(t *testing.T) {
	for _, id := range []string{"openai/gpt-6.2-astra", "gpt-6.2-astra", "openai/gpt-5-mini", "gpt-5"} {
		if !IsOpenAICustomToolModel(id) {
			t.Fatalf("IsOpenAICustomToolModel(%q) = false, want true", id)
		}
	}
	for _, id := range []string{"openai/gpt-oss-20b", "openai/gpt-oss-120b", "zai-org/glm-5.3-flash", "qwen/qwen-4-35b-a3b-uncensored"} {
		if IsOpenAICustomToolModel(id) {
			t.Fatalf("IsOpenAICustomToolModel(%q) = true, want false", id)
		}
	}
	boolFalse := false
	explicitOff := RouterBackendModelConfig{ID: "openai/gpt-6.2-astra", CustomTools: &boolFalse}
	if explicitOff.EffectiveCustomTools() {
		t.Fatal("explicit custom_tools:false must override GPT-5/6 default")
	}
}

func TestValidateRouterBackendDiscoveryEnrichmentAndEfforts(t *testing.T) {
	cfg := validTestConfig()
	enrich := true
	cfg.RouterBackend = RouterBackendConfig{
		Enabled:                 true,
		BaseURL:                 "http://127.0.0.1:8080",
		APIKey:                  "secret",
		TimeoutSeconds:          10,
		MaxConcurrency:          4,
		PerModelConcurrency:     2,
		CacheKeySecret:          "cache-secret",
		BreakerFailureThreshold: 2,
		BreakerCooldownSeconds:  30,
		Discovery: RouterBackendDiscoveryConfig{
			Enabled:            true,
			EnrichStaticModels: &enrich,
		},
		Models: []RouterBackendModelConfig{{
			ID:                        "deepseek/deepseek-v4.1-flash",
			UpstreamID:                "deepseek/deepseek-v4.1-flash",
			MaxOutputTokens:           0,
			ContextWindow:             0,
			Reasoning:                 true,
			SupportedReasoningEfforts: []string{"none", "low", "high", "xhigh", "max"},
			ReasoningEffortMap:        map[string]string{"medium": "high"},
			ReasoningField:            "reasoning_content",
			CreatedAt:                 1794182400,
			DiscoveryEnrich:           &enrich,
		}},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("discovery.enabled should allow omitted limits & new metadata fields, got: %v", err)
	}

	// Without discovery.enabled, omitted limits remain invalid.
	noDisc := cfg
	noDisc.RouterBackend.Discovery.Enabled = false
	if err := noDisc.Validate(); err == nil || !strings.Contains(err.Error(), "max_output_tokens") {
		t.Fatalf("expected max_output_tokens validation error when discovery disabled, got %v", err)
	}

	// Invalid reasoning_field rejected.
	badField := cfg
	badField.RouterBackend.Models = append([]RouterBackendModelConfig(nil), cfg.RouterBackend.Models...)
	badField.RouterBackend.Models[0].ReasoningField = "unknown_field"
	if err := badField.Validate(); err == nil {
		t.Fatal("expected invalid reasoning_field error")
	}

	// Invalid effort level rejected.
	badEffort := cfg
	badEffort.RouterBackend.Models = append([]RouterBackendModelConfig(nil), cfg.RouterBackend.Models...)
	badEffort.RouterBackend.Models[0].SupportedReasoningEfforts = []string{"turbo"}
	if err := badEffort.Validate(); err == nil {
		t.Fatal("expected invalid supported_reasoning_efforts error")
	}
}
