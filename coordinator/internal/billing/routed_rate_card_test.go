package billing

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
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
		"x-ai/grok-4.7": routedEntry,
	}

	if got := RateFor(native, "default"); got.PromptCreditsPerMtok != 100 {
		t.Fatalf("RateFor(default) = %+v, want 100", got)
	}
	if got := RateForWithRouted(native, routed, "qwen3-8b"); got.PromptCreditsPerMtok != 500 {
		t.Fatalf("native model = %+v, want 500", got)
	}
	if got := RateForWithRouted(native, routed, "grok-4.7"); got.PromptCreditsPerMtok != 120000 || got.EffectivePromptCacheHitCreditsPerMtok() != 30000 {
		t.Fatalf("routed model = %+v, want 120000/30000", got)
	}
	if got := RateForWithRouted(native, routed, "malibu/grok-4.7"); got.PromptCreditsPerMtok != 120000 {
		t.Fatalf("malibu/-prefixed routed model = %+v, want 120000", got)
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

func TestRoutedRateCardSnapshotSettlementRoundtrip(t *testing.T) {
	reqStore, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "billing.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reqStore.Close() }()
	store, err := NewStore(reqStore.DB())
	if err != nil {
		t.Fatal(err)
	}
	rewards := RewardsConfig{
		GlobalMultiplier: 1.0,
		ProviderShare:    0.9,
		RateCard: map[string]RateCardEntry{
			"default": {PromptCreditsPerMtok: 100, CompletionCreditsPerMtok: 200},
		},
	}
	routedEntry := RateCardEntry{
		PromptCreditsPerMtok:     120000,
		CompletionCreditsPerMtok: 600000,
	}
	routedEntry.SetPromptCacheHitCreditsPerMtok(30000)
	routed := config.RoutedRateCard{"x-ai/grok-4.7": routedEntry}

	eff := EffectiveRewardsConfig(rewards, routed)
	snapID, err := store.InsertConfigSnapshot(t.Context(), eff, time.Unix(1700000000, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	snapRewards, mul, share, err := snapshotByIDQueryer(t.Context(), store.db, snapID)
	if err != nil {
		t.Fatal(err)
	}
	resolved := RateFor(snapRewards.RateCard, "grok-4.7")
	if resolved.PromptCreditsPerMtok != 120000 || resolved.EffectivePromptCacheHitCreditsPerMtok() != 30000 || resolved.CompletionCreditsPerMtok != 600000 {
		t.Fatalf("snapshot resolved = %+v, want routed rates", resolved)
	}
	if gotPrefixed := RateFor(snapRewards.RateCard, "malibu/grok-4.7"); gotPrefixed != resolved {
		t.Fatalf("snapshot RateFor(malibu/grok-4.7) = %+v, want %+v", gotPrefixed, resolved)
	}

	// Parity check: RateForWithRouted == RateFor(EffectiveRewardsConfig(...).RateCard) across all query forms.
	for _, query := range []string{
		"default", "qwen3-8b", "grok-4.7", "malibu/grok-4.7", "x-ai/grok-4.7", "unknown-model",
	} {
		gotLive := RateForWithRouted(rewards.RateCard, routed, query)
		gotMerged := RateFor(eff.RateCard, query)
		if gotLive != gotMerged {
			t.Fatalf("parity mismatch for %q: RateForWithRouted=%+v RateFor(merged)=%+v", query, gotLive, gotMerged)
		}
	}
	p, c := int64(1_000_000), int64(500_000)
	cached := int64(500_000)
	billed := ComputeCreditsWithCache(&p, &cached, &c, nil, UsageProviderReported, FaultNone, resolved, mul, share)
	// 500k uncached * 120k + 500k cached * 30k + 500k comp * 600k = 60k + 15k + 300k = 375k
	if billed.GrossCredits != 375000 {
		t.Fatalf("billed gross = %d, want 375000", billed.GrossCredits)
	}
}
