package config

import "testing"

func TestRateCardPromptCacheWriteMultiplier(t *testing.T) {
	if got := (RateCardEntry{PromptCreditsPerMtok: 1000}).PromptCacheWriteMultiplierPPM(); got != 1_250_000 {
		t.Fatalf("priced row: got %d want 1250000", got)
	}
	if got := (RateCardEntry{}).PromptCacheWriteMultiplierPPM(); got != 0 {
		t.Fatalf("unpriced row: got %d want 0", got)
	}
}
