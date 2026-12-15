package router

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func TestMalibuPrefixRouterCapabilitiesParity(t *testing.T) {
	rbCfg := config.RouterBackendConfig{
		Enabled: true,
		BaseURL: "https://upstream.example/v1",
		APIKey:  "test-key",
		Models: []config.RouterBackendModelConfig{
			{
				ID:         "anthropic/claude-sonnet-5.5",
				UpstreamID: "anthropic/claude-sonnet-5.5",
				Vision:     true,
				Tools:      true,
				Reasoning:  true,
			},
			{
				ID:         "deepseek/deepseek-v4.1-flash",
				UpstreamID: "deepseek/deepseek-v4.1-flash",
				Tools:      true,
				Reasoning:  true,
			},
			{
				ID:         "openai/gpt-6.2-astra",
				UpstreamID: "openai/gpt-6.2-astra",
				Tools:      true,
				Reasoning:  true,
			},
			{
				ID:         "openai/gpt-5.4",
				UpstreamID: "openai/gpt-5.4",
				Tools:      true,
				Reasoning:  true,
			},
		},
		ImageModels: []config.RouterBackendImageModelConfig{
			{
				ID:         "gpt-image-1",
				UpstreamID: "gpt-image-1",
				Aliases:    []string{"openai/gpt-image-1"},
				Sizes:      []string{"1024x1024"},
				Qualities:  []string{"standard"},
				MaxImages:  1,
			},
		},
		VideoModels: []config.RouterBackendVideoModelConfig{
			{
				ID:         "sora-2",
				UpstreamID: "sora-2",
				Aliases:    []string{"openai/sora-2"},
				Sizes:      []string{"1280x720"},
				Seconds:    []int{4},
			},
		},
	}
	mgr := newRouterBackendManager(rbCfg, "test-secret", 0)
	srv := &Server{routerBackend: mgr}

	t.Run("RoutedVisionAndCapabilitiesMatch", func(t *testing.T) {
		for _, pair := range [][2]string{
			{"claude-sonnet-5.5", "malibu/claude-sonnet-5.5"},
			{"anthropic/claude-sonnet-5.5", "malibu/anthropic/claude-sonnet-5.5"},
			{"deepseek-v4.1-flash", "malibu/deepseek-v4.1-flash"},
			{"deepseek/deepseek-v4.1-flash", "malibu/deepseek/deepseek-v4.1-flash"},
			{"gpt-6.2-astra", "malibu/gpt-6.2-astra"},
			{"openai/gpt-6.2-astra", "malibu/openai/gpt-6.2-astra"},
			{"gpt-5.4", "malibu/gpt-5.4"},
			{"openai/gpt-5.4", "malibu/openai/gpt-5.4"},
		} {
			baseCfg, baseOK := mgr.matchModel(pair[0])
			prefCfg, prefOK := mgr.matchModel(pair[1])
			if !baseOK || !prefOK {
				t.Fatalf("matchModel(%q)=%v, matchModel(%q)=%v; want both true", pair[0], baseOK, pair[1], prefOK)
			}
			if prefCfg.ID != baseCfg.ID || prefCfg.Vision != baseCfg.Vision || prefCfg.EffectiveCustomTools() != baseCfg.EffectiveCustomTools() {
				t.Errorf("capability mismatch between %q and %q: %+v vs %+v", pair[0], pair[1], baseCfg, prefCfg)
			}
		}

		// Vision payload accepted identically for malibu/claude-sonnet-5.5.
		visionBody := []byte(`{"model":"malibu/claude-sonnet-5.5","messages":[{"role":"user","content":[{"type":"text","text":"describe"},{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="}}]}]}`)
		m, ok := mgr.matchModel("malibu/claude-sonnet-5.5")
		if !ok || !m.Vision {
			t.Fatalf("expected vision-enabled claude-sonnet-5.5 route, got ok=%v vision=%v", ok, m.Vision)
		}
		if _, err := buildRoutedRequestPayload(visionBody, chatRequest{Model: "malibu/claude-sonnet-5.5"}, m, m.UpstreamID, 256, "rk_test"); err != nil {
			t.Fatalf("expected vision payload to succeed for malibu/claude-sonnet-5.5, got %v", err)
		}
	})

	t.Run("RoutedReasoningAndCustomToolsWithMalibuModelID", func(t *testing.T) {
		// DeepSeek restrictive reasoning_effort ("medium" -> "high").
		dsBody := []byte(`{"model":"malibu/deepseek-v4.1-flash","reasoning_effort":"medium","messages":[{"role":"user","content":"hi"}]}`)
		dsModel := config.RouterBackendModelConfig{ID: "malibu/deepseek-v4.1-flash", UpstreamID: "malibu/deepseek-v4.1-flash", Reasoning: true}
		outBytes, err := buildRoutedRequestPayload(dsBody, chatRequest{Model: dsModel.ID}, dsModel, dsModel.UpstreamID, 256, "rk_test")
		if err != nil {
			t.Fatalf("buildRoutedRequestPayload(deepseek) error: %v", err)
		}
		var out map[string]any
		if err := json.Unmarshal(outBytes, &out); err != nil {
			t.Fatal(err)
		}
		if out["reasoning_effort"] != "high" {
			t.Errorf("reasoning_effort = %v, want high", out["reasoning_effort"])
		}

		// GPT-6.2-astra promotes reasoning_effort=none with tools to low, and rejects custom tools.
		astraToolsBody := []byte(`{"model":"malibu/gpt-6.2-astra","reasoning_effort":"none","tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}],"messages":[{"role":"user","content":"hi"}]}`)
		astraModel := config.RouterBackendModelConfig{ID: "malibu/gpt-6.2-astra", UpstreamID: "malibu/gpt-6.2-astra", Tools: true, Reasoning: true}
		outBytes, err = buildRoutedRequestPayload(astraToolsBody, chatRequest{Model: astraModel.ID}, astraModel, astraModel.UpstreamID, 256, "rk_test")
		if err != nil {
			t.Fatalf("buildRoutedRequestPayload(gpt-6.2-astra) error: %v", err)
		}
		out = nil
		if err := json.Unmarshal(outBytes, &out); err != nil {
			t.Fatal(err)
		}
		if out["reasoning_effort"] != "low" {
			t.Errorf("gpt-6.2-astra tools reasoning_effort = %v, want low", out["reasoning_effort"])
		}

		// Custom tools on Tools:true, CustomTools:false (malibu/gpt-6.2-astra) emulate
		// to function(input), while Tools:false routes still reject, and custom_tools:true passes through.
		customToolBody := []byte(`{"model":"malibu/gpt-6.2-astra","tools":[{"type":"custom","custom":{"name":"patch","description":"apply patch"}}],"messages":[{"role":"user","content":"hi"}]}`)
		emulatedOut, emulatedNames, err := buildRoutedRequestPayloadDetailed(customToolBody, chatRequest{Model: astraModel.ID}, astraModel, astraModel.UpstreamID, 256, "rk_test", nil, "")
		if err != nil {
			t.Fatalf("expected custom tool emulation for malibu/gpt-6.2-astra, got %v", err)
		}
		if !emulatedNames["patch"] || !strings.Contains(string(emulatedOut), `"type":"function"`) || strings.Contains(string(emulatedOut), `"type":"custom"`) {
			t.Fatalf("expected emulated function tool for malibu/gpt-6.2-astra, got emulated=%v body=%s", emulatedNames, string(emulatedOut))
		}

		noToolsModel := config.RouterBackendModelConfig{ID: "malibu/no-tools", UpstreamID: "malibu/no-tools", Tools: false}
		if _, err := buildRoutedRequestPayload(customToolBody, chatRequest{Model: noToolsModel.ID}, noToolsModel, noToolsModel.UpstreamID, 256, "rk_test"); err == nil {
			t.Fatal("expected custom tool rejection for Tools:false route")
		}

		gpt54Model := config.RouterBackendModelConfig{ID: "malibu/gpt-5.4", UpstreamID: "malibu/gpt-5.4", Tools: true, Reasoning: true}
		if _, err := buildRoutedRequestPayload(customToolBody, chatRequest{Model: gpt54Model.ID}, gpt54Model, gpt54Model.UpstreamID, 256, "rk_test"); err != nil {
			t.Fatalf("expected custom tool passthrough for malibu/gpt-5.4, got %v", err)
		}
	})

	t.Run("OpenRouterToolFamilyParity", func(t *testing.T) {
		for _, tc := range []struct {
			base     string
			prefixed string
			want     bool
		}{
			{"daisyrose-27b", "malibu/daisyrose-27b", true},
			{"radixark/daisyrose-27b", "malibu/radixark/daisyrose-27b", true},
			{"sage-s2.1-flash", "malibu/sage-s2.1-flash", true},
			{"hygaard/sage-s2.1-flash-oq4e-mtp", "malibu/hygaard/sage-s2.1-flash-oq4e-mtp", true},
			{"deepseek-v4.1-flash", "malibu/deepseek-v4.1-flash", true},
			{"mlx-community/Qwen2-VL-2B-Instruct-4bit", "malibu/mlx-community/Qwen2-VL-2B-Instruct-4bit", false},
		} {
			if got := openRouterToolFamilyModel(tc.base); got != tc.want {
				t.Errorf("openRouterToolFamilyModel(%q) = %v, want %v", tc.base, got, tc.want)
			}
			if got := openRouterToolFamilyModel(tc.prefixed); got != tc.want {
				t.Errorf("openRouterToolFamilyModel(%q) = %v, want %v", tc.prefixed, got, tc.want)
			}
		}
	})

	t.Run("MediaModelLookupParity", func(t *testing.T) {
		for _, id := range []string{"gpt-image-1", "malibu/gpt-image-1", "openai/gpt-image-1", "malibu/openai/gpt-image-1"} {
			m, ok := srv.matchImageModel(id)
			if !ok || m.ID != "gpt-image-1" {
				t.Errorf("matchImageModel(%q) = (%q, %v), want (gpt-image-1, true)", id, m.ID, ok)
			}
		}
		if _, ok := srv.matchImageModel("malibu/pool/gpt-image-1"); ok {
			t.Error("matchImageModel must reject pool-scoped malibu/ id")
		}

		for _, id := range []string{"sora-2", "malibu/sora-2", "openai/sora-2", "malibu/openai/sora-2"} {
			m, ok := srv.matchVideoModel(id)
			if !ok || m.ID != "sora-2" {
				t.Errorf("matchVideoModel(%q) = (%q, %v), want (sora-2, true)", id, m.ID, ok)
			}
		}
		if _, ok := srv.matchVideoModel("malibu/pool/sora-2"); ok {
			t.Error("matchVideoModel must reject pool-scoped malibu/ id")
		}
	})

	t.Run("ServingContextAndRateCardMetadataLookup", func(t *testing.T) {
		serving := map[string]int{
			"mlx-community/Qwen3.6-35B-A3B-4bit": 131072,
			"pool/private-model":                 65536,
		}
		for _, id := range []string{
			"mlx-community/Qwen3.6-35B-A3B-4bit",
			"qwen3.6-35b",
			"malibu/qwen3.6-35b",
			"malibu/mlx-community/Qwen3.6-35B-A3B-4bit",
		} {
			if got := servingMaxContextTokensForModel(serving, id); got != 131072 {
				t.Errorf("servingMaxContextTokensForModel(%q) = %d, want 131072", id, got)
			}
		}
		if got := servingMaxContextTokensForModel(serving, "malibu/pool/private-model"); got != 0 {
			t.Errorf("servingMaxContextTokensForModel(malibu/pool/private-model) = %d, want 0", got)
		}

		if got, ok := expectedDecodeTokensPerSecond("malibu/qwen3-32b"); !ok || got != 0.25 {
			t.Errorf("expectedDecodeTokensPerSecond(malibu/qwen3-32b) = (%v, %v), want (0.25, true)", got, ok)
		}
		if got, ok := expectedDecodeTokensPerSecond("malibu/dolphin-mistral-24b-venice"); !ok || got != 0.5 {
			t.Errorf("expectedDecodeTokensPerSecond(malibu/dolphin-mistral-24b-venice) = (%v, %v), want (0.5, true)", got, ok)
		}

		cache := &publicRateCardDerivedCache{
			exact: map[string]json.RawMessage{
				"anthropic/claude-sonnet-5.5": json.RawMessage(`{"prompt_rate_per_mtok":3000}`),
			},
			lower: map[string]publicRateCardIndexedRow{
				"anthropic/claude-sonnet-5.5": {key: "anthropic/claude-sonnet-5.5", row: json.RawMessage(`{"prompt_rate_per_mtok":3000}`)},
			},
			norm: map[string]publicRateCardIndexedRow{
				"anthropic/claude-sonnet-5.5": {key: "anthropic/claude-sonnet-5.5", row: json.RawMessage(`{"prompt_rate_per_mtok":3000}`)},
			},
		}
		for _, id := range []string{"claude-sonnet-5.5", "malibu/claude-sonnet-5.5", "anthropic/claude-sonnet-5.5", "malibu/anthropic/claude-sonnet-5.5"} {
			key, _, ok := srv.lookupPublicRateCardRowCached(cache, id)
			if !ok || key != "anthropic/claude-sonnet-5.5" {
				t.Errorf("lookupPublicRateCardRowCached(%q) = (%q, %v), want (anthropic/claude-sonnet-5.5, true)", id, key, ok)
			}
		}
	})
}
