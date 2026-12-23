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

func TestMalibuPrefixCapabilityParity(t *testing.T) {
	t.Run("StripMalibuModelPrefix", func(t *testing.T) {
		cases := []struct {
			in   string
			want string
		}{
			{"malibu/claude-sonnet-5.5", "claude-sonnet-5.5"},
			{"  MALIBU/GPT-6.2-ASTRA  ", "gpt-6.2-astra"},
			{"malibu/openai/gpt-5.4", "openai/gpt-5.4"},
			{"malibu/malibu/gpt-5.4", "malibu/gpt-5.4"},
			{"deepseek-v4.1-flash", "deepseek-v4.1-flash"},
		}
		for _, tc := range cases {
			if got := StripMalibuModelPrefix(tc.in); got != tc.want {
				t.Errorf("StripMalibuModelPrefix(%q) = %q, want %q", tc.in, got, tc.want)
			}
		}
	})

	t.Run("OpenAIGPT5Or6AndCustomTools", func(t *testing.T) {
		pairs := []struct {
			base        string
			prefixed    string
			wantGPT5Or6 bool
			wantCustom  bool
			wantEfforts []string
		}{
			{"gpt-6.2-astra", "malibu/gpt-6.2-astra", true, false, []string{"none", "low", "medium", "high", "xhigh"}},
			{"openai/gpt-6.2-astra", "malibu/openai/gpt-6.2-astra", true, false, []string{"none", "low", "medium", "high", "xhigh"}},
			{"gpt-5.4", "malibu/gpt-5.4", true, true, []string{"none", "low", "medium", "high", "xhigh"}},
			{"openai/gpt-5.4", "malibu/openai/gpt-5.4", true, true, []string{"none", "low", "medium", "high", "xhigh"}},
			{"gpt-oss-120b", "malibu/gpt-oss-120b", false, false, []string{"low", "medium", "high"}},
			{"openai/gpt-oss-120b", "malibu/openai/gpt-oss-120b", false, false, []string{"low", "medium", "high"}},
			{"claude-sonnet-5.5", "malibu/claude-sonnet-5.5", false, false, []string{"low", "medium", "high"}},
			{"anthropic/claude-sonnet-5.5", "malibu/anthropic/claude-sonnet-5.5", false, false, []string{"low", "medium", "high"}},
		}
		for _, tc := range pairs {
			if got := IsOpenAIGPT5Or6Model(tc.base); got != tc.wantGPT5Or6 {
				t.Errorf("IsOpenAIGPT5Or6Model(%q) = %v, want %v", tc.base, got, tc.wantGPT5Or6)
			}
			if got := IsOpenAIGPT5Or6Model(tc.prefixed); got != tc.wantGPT5Or6 {
				t.Errorf("IsOpenAIGPT5Or6Model(%q) = %v, want %v", tc.prefixed, got, tc.wantGPT5Or6)
			}
			if got := IsOpenAICustomToolModel(tc.base); got != tc.wantCustom {
				t.Errorf("IsOpenAICustomToolModel(%q) = %v, want %v", tc.base, got, tc.wantCustom)
			}
			if got := IsOpenAICustomToolModel(tc.prefixed); got != tc.wantCustom {
				t.Errorf("IsOpenAICustomToolModel(%q) = %v, want %v", tc.prefixed, got, tc.wantCustom)
			}
			if got := DefaultAdvertisedReasoningEfforts(tc.prefixed); !slices.Equal(got, tc.wantEfforts) {
				t.Errorf("DefaultAdvertisedReasoningEfforts(%q) = %v, want %v", tc.prefixed, got, tc.wantEfforts)
			}
			mBase := RouterBackendModelConfig{ID: tc.base, UpstreamID: tc.base}
			mPrefixed := RouterBackendModelConfig{ID: tc.prefixed, UpstreamID: tc.prefixed}
			if mPrefixed.EffectiveCustomTools() != mBase.EffectiveCustomTools() {
				t.Errorf("EffectiveCustomTools(%q) = %v, want %v", tc.prefixed, mPrefixed.EffectiveCustomTools(), mBase.EffectiveCustomTools())
			}
			if !slices.Equal(mPrefixed.EffectiveSupportedReasoningEfforts(), mBase.EffectiveSupportedReasoningEfforts()) {
				t.Errorf("EffectiveSupportedReasoningEfforts(%q) = %v, want %v", tc.prefixed, mPrefixed.EffectiveSupportedReasoningEfforts(), mBase.EffectiveSupportedReasoningEfforts())
			}
		}
		// Only one leading malibu/ prefix is stripped.
		if IsOpenAIGPT5Or6Model("malibu/malibu/gpt-5.4") {
			t.Fatal("double malibu/ prefix must not match GPT-5/6")
		}
		if IsOpenAICustomToolModel("malibu/malibu/gpt-5.4") {
			t.Fatal("double malibu/ prefix must not match OpenAI custom tools")
		}
	})

	t.Run("RestrictiveReasoningEffortsAndNormalization", func(t *testing.T) {
		pairs := []struct {
			base     string
			prefixed string
			want     []string
		}{
			{"deepseek-v4.1-flash", "malibu/deepseek-v4.1-flash", []string{"none", "low", "high", "max"}},
			{"deepseek/deepseek-v4.1-flash", "malibu/deepseek/deepseek-v4.1-flash", []string{"none", "low", "high", "max"}},
			{"qwen-4-35b-uncensored", "malibu/qwen-4-35b-uncensored", []string{"none", "low", "high", "xhigh", "max"}},
			{"qwen/qwen-4-35b-a3b-uncensored", "malibu/qwen/qwen-4-35b-a3b-uncensored", []string{"none", "low", "high", "xhigh", "max"}},
			{"kimi-k3.1-pro-uncensored", "malibu/kimi-k3.1-pro-uncensored", []string{"low", "high", "max"}},
			{"moonshotai/kimi-k3.1-pro-uncensored", "malibu/moonshotai/kimi-k3.1-pro-uncensored", []string{"low", "high", "max"}},
			{"qwen3.8-27b", "malibu/qwen3.8-27b", []string{"none", "low", "medium"}},
			{"qwen/qwen3.8-27b", "malibu/qwen/qwen3.8-27b", []string{"none", "low", "medium"}},
		}
		for _, tc := range pairs {
			if got := RestrictiveReasoningEfforts(tc.base); !slices.Equal(got, tc.want) {
				t.Errorf("RestrictiveReasoningEfforts(%q) = %v, want %v", tc.base, got, tc.want)
			}
			if got := RestrictiveReasoningEfforts(tc.prefixed); !slices.Equal(got, tc.want) {
				t.Errorf("RestrictiveReasoningEfforts(%q) = %v, want %v", tc.prefixed, got, tc.want)
			}
			baseEff, baseOK := NormalizeRoutedReasoningEffort(RouterBackendModelConfig{ID: tc.base}, "medium")
			prefEff, prefOK := NormalizeRoutedReasoningEffort(RouterBackendModelConfig{ID: tc.prefixed}, "medium")
			if baseOK != prefOK || baseEff != prefEff {
				t.Errorf("NormalizeRoutedReasoningEffort(%q, medium) = (%q,%v), want (%q,%v)", tc.prefixed, prefEff, prefOK, baseEff, baseOK)
			}
		}
	})

	t.Run("MetadataAndLimits", func(t *testing.T) {
		for _, pair := range [][2]string{
			{"glm-5.3-flash", "malibu/glm-5.3-flash"},
			{"zai-org/glm-5.3-flash", "malibu/zai-org/glm-5.3-flash"},
			{"deepseek-v4-flash", "malibu/deepseek-v4-flash"},
			{"deepseek/deepseek-v4-flash", "malibu/deepseek/deepseek-v4-flash"},
		} {
			want := DefaultCatalogCreatedAt(pair[0])
			if want == 0 {
				t.Fatalf("expected non-zero created_at for %q", pair[0])
			}
			if got := DefaultCatalogCreatedAt(pair[1]); got != want {
				t.Errorf("DefaultCatalogCreatedAt(%q) = %d, want %d", pair[1], got, want)
			}
		}

		limits := LimitsConfig{
			MaxTokensPerRequest: 4096,
			ModelMaxOutputTokens: map[string]int64{
				"anthropic/claude-sonnet-5.5":  16384,
				"deepseek/deepseek-v4.1-flash": 8192,
			},
		}
		for _, pair := range [][2]string{
			{"claude-sonnet-5.5", "malibu/claude-sonnet-5.5"},
			{"anthropic/claude-sonnet-5.5", "malibu/anthropic/claude-sonnet-5.5"},
			{"deepseek-v4.1-flash", "malibu/deepseek-v4.1-flash"},
			{"deepseek/deepseek-v4.1-flash", "malibu/deepseek/deepseek-v4.1-flash"},
		} {
			if got, want := limits.MaxOutputTokensForModel(pair[1]), limits.MaxOutputTokensForModel(pair[0]); got != want {
				t.Errorf("MaxOutputTokensForModel(%q) = %d, want %d", pair[1], got, want)
			}
		}
	})
}

func TestParseAndSupportReasoningEffortAlias(t *testing.T) {
	validCases := []struct {
		in     string
		base   string
		effort string
	}{
		{"claude-opus-5.5-high", "claude-opus-5.5", "high"},
		{"anthropic/claude-opus-5.5-low", "anthropic/claude-opus-5.5", "low"},
		{"malibu/gpt-6.2-astra-xhigh", "malibu/gpt-6.2-astra", "xhigh"},
		{"deepseek-v4.1-flash-uncensored-tee-max", "deepseek-v4.1-flash-uncensored-tee", "max"},
		{"claude-opus-5.5-MEDIUM", "claude-opus-5.5", "medium"},
	}
	for _, tc := range validCases {
		base, eff, ok := ParseReasoningEffortAlias(tc.in)
		if !ok || base != tc.base || eff != tc.effort {
			t.Errorf("ParseReasoningEffortAlias(%q) = (%q, %q, %v), want (%q, %q, true)", tc.in, base, eff, ok, tc.base, tc.effort)
		}
	}
	for _, bad := range []string{
		"",
		"claude-opus-5.5",
		"claude-opus-5.5 -high",
		"claude-opus-5.5- high",
		"gpt-6.2-astra-turbo",
		"anthropic/-high",
		"-low",
		"pool/p1/claude-opus-5.5-high",
		"malibu/pool/p1/model-low",
	} {
		if base, eff, ok := ParseReasoningEffortAlias(bad); ok {
			t.Errorf("ParseReasoningEffortAlias(%q) = (%q, %q, true), want false", bad, base, eff)
		}
	}

	m := RouterBackendModelConfig{
		ID:                        "anthropic/claude-opus-5.5",
		Reasoning:                 true,
		SupportedReasoningEfforts: []string{"low", "medium", "high"},
		ReasoningEffortMap:        map[string]string{"minimal": "low"},
	}
	for _, okEff := range []string{"low", "medium", "high", "MINIMAL"} {
		if !ModelSupportsReasoningEffortAlias(m, okEff) {
			t.Errorf("ModelSupportsReasoningEffortAlias(%q) = false, want true", okEff)
		}
	}
	for _, badEff := range []string{"xhigh", "max", "none", "turbo"} {
		if ModelSupportsReasoningEffortAlias(m, badEff) {
			t.Errorf("ModelSupportsReasoningEffortAlias(%q) = true, want false", badEff)
		}
	}
	noReasoning := m
	noReasoning.Reasoning = false
	if ModelSupportsReasoningEffortAlias(noReasoning, "high") {
		t.Fatal("ModelSupportsReasoningEffortAlias must be false when Reasoning=false")
	}
}

func TestDeepSeekV41Flash1214ReasoningEfforts(t *testing.T) {
	want := []string{"none", "low", "medium", "high", "max"}
	matchingIDs := []string{
		"deepseek/deepseek-v4.1-flash-1214",
		"deepseek-v4.1-flash-1214",
		"malibu/deepseek-v4.1-flash-1214",
		"malibu/deepseek/deepseek-v4.1-flash-1214",
		"deepseek/deepseek-v4.1-flash-1214-uncensored",
		"deepseek-v4.1-flash-1214-uncensored",
		"malibu/deepseek-v4.1-flash-1214-uncensored",
		"malibu/deepseek/deepseek-v4.1-flash-1214-uncensored",
	}
	for _, id := range matchingIDs {
		if got := DefaultAdvertisedReasoningEfforts(id); !slices.Equal(got, want) {
			t.Errorf("DefaultAdvertisedReasoningEfforts(%q) = %v, want %v", id, got, want)
		}
		m := RouterBackendModelConfig{ID: id, Reasoning: true}
		if got := m.EffectiveSupportedReasoningEfforts(); !slices.Equal(got, want) {
			t.Errorf("EffectiveSupportedReasoningEfforts(%q) = %v, want %v", id, got, want)
		}
		if got := RestrictiveReasoningEfforts(id); got != nil {
			t.Errorf("RestrictiveReasoningEfforts(%q) = %v, want nil", id, got)
		}
		mExplicit := RouterBackendModelConfig{ID: id, Reasoning: true, SupportedReasoningEfforts: want}
		for _, eff := range want {
			if got, ok := NormalizeRoutedReasoningEffort(m, eff); !ok || got != eff {
				t.Errorf("NormalizeRoutedReasoningEffort(unset, %q, %q) = (%q, %v), want (%q, true)", id, eff, got, ok, eff)
			}
			if got, ok := NormalizeRoutedReasoningEffort(mExplicit, eff); !ok || got != eff {
				t.Errorf("NormalizeRoutedReasoningEffort(explicit, %q, %q) = (%q, %v), want (%q, true)", id, eff, got, ok, eff)
			}
		}
	}

	aliasModel := RouterBackendModelConfig{ID: "deepseek/deepseek-v4.1-flash-1214", Reasoning: true}
	for _, eff := range want {
		if !ModelSupportsReasoningEffortAlias(aliasModel, eff) {
			t.Errorf("ModelSupportsReasoningEffortAlias(%q) = false, want true", eff)
		}
	}

	defaultWant := []string{"low", "medium", "high"}
	nonMatchingIDs := []string{
		"deepseek-v4.1-flash-1214-uncensored-tee",
		"deepseek-v4.1-flash-1214-uncensored-fast",
		"deepseek-v4.1-flash-1214-free",
		"malibu/malibu/deepseek-v4.1-flash-1214",
	}
	for _, id := range nonMatchingIDs {
		if got := DefaultAdvertisedReasoningEfforts(id); !slices.Equal(got, defaultWant) {
			t.Errorf("DefaultAdvertisedReasoningEfforts(%q) = %v, want %v", id, got, defaultWant)
		}
		m := RouterBackendModelConfig{ID: id, Reasoning: true}
		if got := m.EffectiveSupportedReasoningEfforts(); !slices.Equal(got, defaultWant) {
			t.Errorf("EffectiveSupportedReasoningEfforts(%q) = %v, want %v", id, got, defaultWant)
		}
	}
}
