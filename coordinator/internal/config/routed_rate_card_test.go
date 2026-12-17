package config

import (
	"strings"
	"testing"
)

func TestRoutedRateCardValidateAndDigest(t *testing.T) {
	good := RoutedRateCard{
		"grok-4.7": {
			PromptCreditsPerMtok:         120000,
			PromptCacheHitCreditsPerMtok: 30000,
			CompletionCreditsPerMtok:     600000,
			promptCacheHitRateSet:        true,
		},
		"deepseek-v4.1-flash-1214": {
			PromptCreditsPerMtok:     50000,
			CompletionCreditsPerMtok: 200000,
		},
	}
	if err := good.Validate(); err != nil {
		t.Fatalf("valid routed rate card rejected: %v", err)
	}
	if d := good.Digest(); len(d) != 64 || d != good.Digest() || d == (RoutedRateCard{}).Digest() {
		t.Fatalf("unexpected digest %q", d)
	}
	if cp := good.Clone(); len(cp) != len(good) || cp["grok-4.7"] != good["grok-4.7"] {
		t.Fatalf("clone mismatch: %+v", cp)
	}

	bad := map[string]RoutedRateCard{
		"empty key":           {"": {PromptCreditsPerMtok: 10, CompletionCreditsPerMtok: 20}},
		"default key":         {"default": {PromptCreditsPerMtok: 10, CompletionCreditsPerMtok: 20}},
		"uppercase key":       {"Grok-4.7": {PromptCreditsPerMtok: 10, CompletionCreditsPerMtok: 20}},
		"padded key":          {" grok-4.7": {PromptCreditsPerMtok: 10, CompletionCreditsPerMtok: 20}},
		"malibu prefix":       {"malibu/grok-4.7": {PromptCreditsPerMtok: 10, CompletionCreditsPerMtok: 20}},
		"overlong key":        {strings.Repeat("a", 257): {PromptCreditsPerMtok: 10, CompletionCreditsPerMtok: 20}},
		"negative prompt":     {"grok-4.7": {PromptCreditsPerMtok: -1, CompletionCreditsPerMtok: 20}},
		"negative completion": {"grok-4.7": {PromptCreditsPerMtok: 10, CompletionCreditsPerMtok: -1}},
		"negative cache": {
			"grok-4.7": {
				PromptCreditsPerMtok:         10,
				PromptCacheHitCreditsPerMtok: -1,
				CompletionCreditsPerMtok:     20,
				promptCacheHitRateSet:        true,
			},
		},
		"cache exceeds prompt": {
			"grok-4.7": {
				PromptCreditsPerMtok:         10,
				PromptCacheHitCreditsPerMtok: 11,
				CompletionCreditsPerMtok:     20,
				promptCacheHitRateSet:        true,
			},
		},
	}
	for name, card := range bad {
		if err := card.Validate(); err == nil || !strings.Contains(err.Error(), "billing.routed_rate_card") {
			t.Fatalf("%s: expected billing.routed_rate_card error, got %v", name, err)
		}
	}

	cfg := Default()
	cfg.Auth.OperatorKey = "test-operator-key-0000000000000000"
	cfg.Auth.GatewayServiceToken = "0000000000000000aaaaaaaaaaaaaaaa"
	cfg.Rewards.RateCard["qwen3-8b"] = RateCardEntry{PromptCreditsPerMtok: 500, CompletionCreditsPerMtok: 1000}
	cfg.Billing.RoutedRateCard = RoutedRateCard{
		"qwen3-8b": {PromptCreditsPerMtok: 999, CompletionCreditsPerMtok: 1998},
	}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "collides with rewards.rate_card") {
		t.Fatalf("expected rewards.rate_card collision error, got %v", err)
	}

	// An identical row under the same key is the tolerated first step of a
	// routed migration.
	cfg.Billing.RoutedRateCard = RoutedRateCard{
		"qwen3-8b": {PromptCreditsPerMtok: 500, CompletionCreditsPerMtok: 1000},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("identical rewards overlap rejected: %v", err)
	}
	// Spelling the cache-hit rate on one side only is not identical.
	cfg.Billing.RoutedRateCard = RoutedRateCard{
		"qwen3-8b": {PromptCreditsPerMtok: 500, PromptCacheHitCreditsPerMtok: 500, CompletionCreditsPerMtok: 1000, promptCacheHitRateSet: true},
	}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "collides with rewards.rate_card") {
		t.Fatalf("expected collision for implicit/explicit cache-hit overlap, got %v", err)
	}
	// A malibu/-prefixed rewards key is never an identical overlap.
	delete(cfg.Rewards.RateCard, "qwen3-8b")
	cfg.Rewards.RateCard["malibu/qwen3-8b"] = RateCardEntry{PromptCreditsPerMtok: 500, CompletionCreditsPerMtok: 1000}
	cfg.Billing.RoutedRateCard = RoutedRateCard{
		"qwen3-8b": {PromptCreditsPerMtok: 500, CompletionCreditsPerMtok: 1000},
	}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "collides with rewards.rate_card") {
		t.Fatalf("expected collision with malibu/-prefixed rewards key, got %v", err)
	}
	// Both qwen3-8b and malibu/qwen3-8b claim the token: refused on every
	// run, whatever the map iteration order.
	cfg.Rewards.RateCard["qwen3-8b"] = RateCardEntry{PromptCreditsPerMtok: 500, CompletionCreditsPerMtok: 1000}
	for i := 0; i < 50; i++ {
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "collides with rewards.rate_card") {
			t.Fatalf("run %d: expected deterministic collision with two claimants, got %v", i, err)
		}
	}
}
