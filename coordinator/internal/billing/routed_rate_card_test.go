package billing

import (
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

func TestRateForWithRouted(t *testing.T) {
	native := map[string]RateCardEntry{
		"default":  {PromptCreditsPerMtok: 100, CompletionCreditsPerMtok: 200},
		"qwen3-8b": {PromptCreditsPerMtok: 500, CompletionCreditsPerMtok: 1000},
	}
	routedEntry := RateCardEntry{
		PromptCreditsPerMtok:     120000,
		CompletionCreditsPerMtok: 600000,
	}
	routedEntry.SetPromptCacheHitCreditsPerMtok(30000)
	routed := config.RoutedRateCard{
		"grok-4.7": routedEntry,
	}

	if got := RateForWithRouted(native, routed, "qwen3-8b"); got.PromptCreditsPerMtok != 500 {
		t.Fatalf("native model = %+v, want 500", got)
	}
	if got := RateForWithRouted(native, routed, "grok-4.7"); got.PromptCreditsPerMtok != 120000 || got.EffectivePromptCacheHitCreditsPerMtok() != 30000 {
		t.Fatalf("routed model = %+v, want 120000/30000", got)
	}
	if got := RateForWithRouted(native, routed, "Grok-4.7"); got.PromptCreditsPerMtok != 120000 {
		t.Fatalf("case-folded routed model = %+v, want 120000", got)
	}
	if got := RateForWithRouted(native, routed, "unknown-model"); got.PromptCreditsPerMtok != 100 {
		t.Fatalf("unknown model = %+v, want default 100", got)
	}

	// Native rewards.rate_card wins if a key exists in both during cutover.
	routedShadow := config.RoutedRateCard{
		"qwen3-8b": {PromptCreditsPerMtok: 999, CompletionCreditsPerMtok: 999},
	}
	if got := RateForWithRouted(native, routedShadow, "qwen3-8b"); got.PromptCreditsPerMtok != 500 {
		t.Fatalf("native precedence = %+v, want 500", got)
	}
}

func TestEffectiveRewardsConfigDoesNotMutateInputs(t *testing.T) {
	rewards := RewardsConfig{
		GlobalMultiplier: 1.0,
		ProviderShare:    0.9,
		RateCard: map[string]RateCardEntry{
			"default":  {PromptCreditsPerMtok: 100, CompletionCreditsPerMtok: 200},
			"qwen3-8b": {PromptCreditsPerMtok: 500, CompletionCreditsPerMtok: 1000},
		},
	}
	routed := config.RoutedRateCard{
		"grok-4.7": {PromptCreditsPerMtok: 120000, CompletionCreditsPerMtok: 600000},
		"qwen3-8b": {PromptCreditsPerMtok: 999, CompletionCreditsPerMtok: 999},
	}
	eff := EffectiveRewardsConfig(rewards, routed)
	if len(rewards.RateCard) != 2 {
		t.Fatalf("input rewards mutated: %d", len(rewards.RateCard))
	}
	if eff.RateCard["qwen3-8b"].PromptCreditsPerMtok != 500 {
		t.Fatalf("native entry overwritten: %+v", eff.RateCard["qwen3-8b"])
	}
	if eff.RateCard["grok-4.7"].PromptCreditsPerMtok != 120000 {
		t.Fatalf("routed entry missing: %+v", eff.RateCard["grok-4.7"])
	}
}
