package config

import "testing"

func TestVideoInputRateCardValidateLookupAndDigest(t *testing.T) {
	includedFalse := false
	good := VideoInputRateCard{
		"google/gemini-2.5-pro": {
			PricingMode:        VideoInputPricingModePerSecond,
			CreditsPerSecond:   500,
			MaxDurationSeconds: 600,
		},
		"qwen/qwen3-vl-routed": {
			PricingMode:     VideoInputPricingModePerFrame,
			CreditsPerFrame: 250,
			MaxFrames:       300,
			FramesPerSecond: 2,
		},
		"openai/gpt-5-vision": {
			PricingMode:                  VideoInputPricingModeVisualTokens,
			CreditsPerMtok:               200_000,
			MaxVisualTokens:              2_000_000,
			TokensPerFrame:               256,
			VisualTokensIncludedInPrompt: &includedFalse,
		},
	}
	if err := good.Validate(); err != nil {
		t.Fatalf("good VideoInputRateCard rejected: %v", err)
	}
	if d := good.Digest(); len(d) != 64 || d != good.Digest() || d == (VideoInputRateCard{}).Digest() {
		t.Fatalf("unexpected digest: %q", d)
	}

	key, entry, ok := good.Lookup("  Google/Gemini-2.5-Pro ")
	if !ok || key != "google/gemini-2.5-pro" || entry.CreditsPerSecond != 500 || !entry.EffectiveVisualTokensIncludedInPrompt() {
		t.Fatalf("Lookup(gemini) = (%q, %+v, %v)", key, entry, ok)
	}
	_, vEntry, ok := good.Lookup("openai/gpt-5-vision")
	if !ok || vEntry.EffectiveVisualTokensIncludedInPrompt() {
		t.Fatalf("expected VisualTokensIncludedInPrompt=false, got %+v ok=%v", vEntry, ok)
	}
	if _, _, ok := good.Lookup("default"); ok {
		t.Fatal("default lookup must fail closed")
	}
	if _, _, ok := good.Lookup("unpriced/model"); ok {
		t.Fatal("unpriced model lookup must fail closed")
	}

	cloned := good.Clone()
	*cloned["openai/gpt-5-vision"].VisualTokensIncludedInPrompt = true
	if good["openai/gpt-5-vision"].EffectiveVisualTokensIncludedInPrompt() {
		t.Fatal("Clone did not deep-copy VisualTokensIncludedInPrompt pointer")
	}

	bad := map[string]VideoInputRateCard{
		"default_key": {
			"default": {PricingMode: VideoInputPricingModePerSecond, CreditsPerSecond: 100, MaxDurationSeconds: 60},
		},
		"uppercase_key": {
			"Google/Gemini": {PricingMode: VideoInputPricingModePerSecond, CreditsPerSecond: 100, MaxDurationSeconds: 60},
		},
		"invalid_mode": {
			"m1": {PricingMode: "per_byte", CreditsPerSecond: 100, MaxDurationSeconds: 60},
		},
		"per_second_missing_cap": {
			"m1": {PricingMode: VideoInputPricingModePerSecond, CreditsPerSecond: 100},
		},
		"per_second_mixed_rate": {
			"m1": {PricingMode: VideoInputPricingModePerSecond, CreditsPerSecond: 100, CreditsPerFrame: 10, MaxDurationSeconds: 60},
		},
		"per_frame_zero_rate": {
			"m1": {PricingMode: VideoInputPricingModePerFrame, CreditsPerFrame: 0, MaxFrames: 60},
		},
		"per_frame_over_cap": {
			"m1": {PricingMode: VideoInputPricingModePerFrame, CreditsPerFrame: 10, MaxFrames: MaxVideoInputFrames + 1},
		},
		"visual_tokens_missing_cap": {
			"m1": {PricingMode: VideoInputPricingModeVisualTokens, CreditsPerMtok: 1000},
		},
		"visual_tokens_over_unit_cap": {
			"m1": {PricingMode: VideoInputPricingModeVisualTokens, CreditsPerMtok: MaxVideoInputUnitCredits + 1, MaxVisualTokens: 1000},
		},
		"negative_fps": {
			"m1": {PricingMode: VideoInputPricingModePerFrame, CreditsPerFrame: 10, MaxFrames: 60, FramesPerSecond: -1},
		},
	}
	for name, card := range bad {
		if err := card.Validate(); err == nil {
			t.Errorf("bad card %s unexpectedly passed Validate", name)
		}
	}
}
