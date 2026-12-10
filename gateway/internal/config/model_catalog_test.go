package config

import (
	"slices"
	"strings"
	"testing"
)

func TestNormalizeRoutedReasoningEffortAndCapabilities(t *testing.T) {
	qwen := RouterBackendModelConfig{
		ID:         "qwen/qwen-4-35b-a3b-uncensored",
		UpstreamID: "upstream/qwen-fixture",
		Reasoning:  true,
	}
	wantQwen := []string{"none", "low", "high", "xhigh", "max"}
	if got := qwen.EffectiveSupportedReasoningEfforts(); !slices.Equal(got, wantQwen) {
		t.Fatalf("qwen efforts = %v, want %v", got, wantQwen)
	}
	if got := qwen.EffectiveReasoningField(); got != "reasoning_content" {
		t.Fatalf("EffectiveReasoningField = %q, want reasoning_content", got)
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
		" low ":   "low",
	} {
		got, ok := NormalizeRoutedReasoningEffort(qwen, in)
		if !ok || got != want {
			t.Fatalf("NormalizeRoutedReasoningEffort(qwen, %q) = (%q, %v), want (%q, true)", in, got, ok, want)
		}
	}
	for _, invalid := range []string{"", "   ", "turbo", "disabled"} {
		if got, ok := NormalizeRoutedReasoningEffort(qwen, invalid); ok || got != "" {
			t.Fatalf("NormalizeRoutedReasoningEffort(qwen, %q) = (%q, %v), want (\"\", false)", invalid, got, ok)
		}
	}

	kimi := RouterBackendModelConfig{
		ID:         "moonshotai/kimi-k3.1-pro-uncensored",
		UpstreamID: "upstream/kimi-fixture",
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
		got, ok := NormalizeRoutedReasoningEffort(kimi, in)
		if !ok || got != want {
			t.Fatalf("NormalizeRoutedReasoningEffort(kimi, %q) = (%q, %v), want (%q, true)", in, got, ok, want)
		}
	}

	// Explicit reasoning_effort_map takes precedence over default inference.
	mapped := RouterBackendModelConfig{
		ID:                 "custom/model",
		ReasoningEffortMap: map[string]string{"medium": "low"},
	}
	if got, ok := NormalizeRoutedReasoningEffort(mapped, "medium"); !ok || got != "low" {
		t.Fatalf("explicit map medium = (%q, %v), want (low, true)", got, ok)
	}
	if got, ok := NormalizeRoutedReasoningEffort(mapped, "high"); !ok || got != "high" {
		t.Fatalf("unmapped high = (%q, %v), want (high, true)", got, ok)
	}

	// DeepSeek V4.1 Flash rejects "medium"; gateway normalizes medium -> high.
	dsFlash := RouterBackendModelConfig{ID: "deepseek/deepseek-v4.1-flash", Reasoning: true}
	if got := dsFlash.EffectiveSupportedReasoningEfforts(); !slices.Equal(got, []string{"none", "low", "high", "max"}) {
		t.Fatalf("deepseek-v4.1-flash efforts = %v", got)
	}
	if got, ok := NormalizeRoutedReasoningEffort(dsFlash, "medium"); !ok || got != "high" {
		t.Fatalf("deepseek-v4.1-flash medium = (%q, %v), want (high, true)", got, ok)
	}

	// Qwen 3.8 27B rejects "high" and "max"; gateway normalizes them to medium.
	qwen38 := RouterBackendModelConfig{ID: "qwen/qwen3.8-27b", Reasoning: true}
	if got := qwen38.EffectiveSupportedReasoningEfforts(); !slices.Equal(got, []string{"none", "low", "medium"}) {
		t.Fatalf("qwen3.8-27b efforts = %v", got)
	}
	for _, in := range []string{"high", "max"} {
		if got, ok := NormalizeRoutedReasoningEffort(qwen38, in); !ok || got != "medium" {
			t.Fatalf("qwen3.8-27b %q = (%q, %v), want (medium, true)", in, got, ok)
		}
	}

	// Unrestricted model leaves valid values untouched and rejects unknown values.
	unrestricted := RouterBackendModelConfig{ID: "z-ai/glm-5.3", Reasoning: true}
	if got, ok := NormalizeRoutedReasoningEffort(unrestricted, "medium"); !ok || got != "medium" {
		t.Fatalf("unrestricted medium = (%q, %v), want (medium, true)", got, ok)
	}
	if got, ok := NormalizeRoutedReasoningEffort(unrestricted, "turbo"); ok || got != "" {
		t.Fatalf("unrestricted invalid effort = (%q, %v), want (\"\", false)", got, ok)
	}

	if got := DefaultCatalogCreatedAt("zai-org/glm-5.3-flash-uncensored"); got != 1794182400 {
		t.Fatalf("DefaultCatalogCreatedAt(glm) = %d, want 1794182400", got)
	}
	if got := DefaultCatalogCreatedAt("openuncensored/inkling-2-mini-uncensored"); got != 1795478400 {
		t.Fatalf("DefaultCatalogCreatedAt(inkling) = %d, want 1795478400", got)
	}
}

func TestIsOpenAICustomToolModel(t *testing.T) {
	for _, id := range []string{"openai/gpt-6.2-astra", "gpt-6.2-astra", "openai/gpt-5-mini", "gpt-5"} {
		if !IsOpenAIGPT5Or6Model(id) {
			t.Fatalf("IsOpenAIGPT5Or6Model(%q) = false, want true", id)
		}
	}
	for _, id := range []string{"openai/gpt-5-mini", "gpt-5"} {
		if !IsOpenAICustomToolModel(id) {
			t.Fatalf("IsOpenAICustomToolModel(%q) = false, want true", id)
		}
	}
	for _, id := range []string{"openai/gpt-6.2-astra", "gpt-6.2-astra", "openai/gpt-oss-20b", "openai/gpt-oss-120b", "zai-org/glm-5.3-flash", "qwen/qwen-4-35b-a3b-uncensored"} {
		if IsOpenAICustomToolModel(id) {
			t.Fatalf("IsOpenAICustomToolModel(%q) = true, want false", id)
		}
	}
	boolFalse := false
	explicitOff := RouterBackendModelConfig{ID: "openai/gpt-5", CustomTools: &boolFalse}
	if explicitOff.EffectiveCustomTools() {
		t.Fatal("explicit custom_tools:false must override GPT-5 default")
	}
	boolTrue := true
	explicitOn := RouterBackendModelConfig{ID: "openai/gpt-6.2-astra", CustomTools: &boolTrue}
	if !explicitOn.EffectiveCustomTools() {
		t.Fatal("explicit custom_tools:true must override default")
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

	// Non-canonical reasoning_field rejected.
	badField := cfg
	badField.RouterBackend.Models = append([]RouterBackendModelConfig(nil), cfg.RouterBackend.Models...)
	badField.RouterBackend.Models[0].ReasoningField = "reasoning"
	if err := badField.Validate(); err == nil {
		t.Fatal("expected non-canonical reasoning_field error")
	}

	// Invalid effort level rejected.
	badEffort := cfg
	badEffort.RouterBackend.Models = append([]RouterBackendModelConfig(nil), cfg.RouterBackend.Models...)
	badEffort.RouterBackend.Models[0].SupportedReasoningEfforts = []string{"turbo"}
	if err := badEffort.Validate(); err == nil {
		t.Fatal("expected invalid supported_reasoning_efforts error")
	}

	// Case-colliding reasoning_effort_map keys rejected.
	collideMap := cfg
	collideMap.RouterBackend.Models = append([]RouterBackendModelConfig(nil), cfg.RouterBackend.Models...)
	collideMap.RouterBackend.Models[0].ReasoningEffortMap = map[string]string{"medium": "high", "Medium": "low"}
	if err := collideMap.Validate(); err == nil || !strings.Contains(err.Error(), "colliding key") {
		t.Fatalf("expected colliding key error, got %v", err)
	}

	// Map target outside supported_reasoning_efforts rejected.
	badTarget := cfg
	badTarget.RouterBackend.Models = append([]RouterBackendModelConfig(nil), cfg.RouterBackend.Models...)
	badTarget.RouterBackend.Models[0].ReasoningEffortMap = map[string]string{"minimal": "medium"}
	if err := badTarget.Validate(); err == nil || !strings.Contains(err.Error(), "supported_reasoning_efforts") {
		t.Fatalf("expected unsupported target error, got %v", err)
	}
}
