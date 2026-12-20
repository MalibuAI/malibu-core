package billing

import (
	"context"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
)

func TestPlansRoutedOnlyFleetHotPathAndDigestParity(t *testing.T) {
	ctx := context.Background()
	reqLog, store := newRequestAndBillingStores(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	makeEntry := func(prompt, cacheHit, completion int64) RateCardEntry {
		e := RateCardEntry{
			PromptCreditsPerMtok:     prompt,
			CompletionCreditsPerMtok: completion,
		}
		e.SetPromptCacheHitCreditsPerMtok(cacheHit)
		return e
	}

	fourRows := map[string]RateCardEntry{
		"deepseek/deepseek-v4.1-flash":                makeEntry(42_000, 2_500, 175_000),
		"deepseek/deepseek-v4.1-flash-uncensored":     makeEntry(150_000, 30_000, 560_000),
		"deepseek/deepseek-v4.1-flash-uncensored-tee": makeEntry(450_000, 60_000, 1_790_000),
		"qwen-4-35b-a3b-uncensored":                   makeEntry(120_000, 30_000, 720_000),
	}

	defaultRow := makeEntry(13_500, 3_375, 27_000)

	// Before move: all four rows in rewards.rate_card.
	beforeRewards := RewardsConfig{
		GlobalMultiplier: 1.0,
		ProviderShare:    0.90,
		RateCard:         map[string]RateCardEntry{"default": defaultRow},
	}
	for k, v := range fourRows {
		beforeRewards.RateCard[k] = v
	}
	// After move: none of the four rows in rewards.rate_card; all four in billing.routed_rate_card.
	afterRewards := RewardsConfig{
		GlobalMultiplier: 1.0,
		ProviderShare:    0.90,
		RateCard:         map[string]RateCardEntry{"default": defaultRow},
	}
	routed := make(config.RoutedRateCard, len(fourRows))
	for k, v := range fourRows {
		routed[k] = v
	}

	beforeDigest, err := RateTableDigest(beforeRewards)
	if err != nil {
		t.Fatalf("RateTableDigest(before): %v", err)
	}
	mergedAfter := EffectiveRewardsConfig(afterRewards, routed)
	afterDigest, err := RateTableDigest(mergedAfter)
	if err != nil {
		t.Fatalf("RateTableDigest(after): %v", err)
	}
	if beforeDigest != afterDigest {
		t.Fatalf("moving four rows to billing.routed_rate_card changed RateTableDigest: %s -> %s", beforeDigest, afterDigest)
	}

	snapID, err := store.InsertConfigSnapshot(ctx, mergedAfter, now)
	if err != nil {
		t.Fatalf("InsertConfigSnapshot: %v", err)
	}

	const model = "deepseek/deepseek-v4.1-flash"
	resolvedRate := RateForArtifactWithRouted(afterRewards.RateCard, routed, "", model)
	if resolvedRate != fourRows[model] {
		t.Fatalf("RateForArtifactWithRouted(%q) = %+v, want %+v", model, resolvedRate, fourRows[model])
	}

	seedAdditionalPrepaidDeposit(t, store, "acct_routed_fleet_t2", "nonce_rf_t2", 30_000_000, now)
	if _, err := store.SubscribePlan(ctx, "acct_routed_fleet_t2", "builder", false, now); err != nil {
		t.Fatalf("SubscribePlan(builder): %v", err)
	}

	authAcct, err := requestlog.NewAuthenticatedAccount("acct_routed_fleet_t2")
	if err != nil {
		t.Fatalf("NewAuthenticatedAccount: %v", err)
	}
	promptTok := int64(1_000_000)
	compTok := int64(1_000_000)
	attemptZero := 0
	if err := store.WriteHotPathForAccount(ctx, reqLog, authAcct, requestlog.Row{
		RequestID:          "req_routed_fleet_t2",
		AttemptN:           &attemptZero,
		ProviderAssignedID: "prov_rf_t2",
		Model:              model,
		Status:             200,
		TSUtc:              now.Add(time.Minute),
		PromptTokens:       &promptTok,
		CompletionTokens:   &compTok,
	}, HotPathInput{
		RequestID:          "req_routed_fleet_t2",
		AttemptN:           0,
		ProviderAssignedID: "prov_rf_t2",
		ProviderID:         "prov_rf_t2",
		Model:              model,
		Status:             200,
		TSUtc:              now.Add(time.Minute),
		PromptTokens:       &promptTok,
		CompletionTokens:   &compTok,
		ConfigSnapshotID:   snapID,
		RateEntry:          resolvedRate,
		MultiplierPPM:      globalMultiplierDenom,
		ProviderShareBps:   9000,
	}); err != nil {
		t.Fatalf("WriteHotPathForAccount: %v", err)
	}

	var gross, promptRate, compRate int64
	if err := store.db.QueryRowContext(ctx, `
SELECT gross_credits, prompt_rate_per_mtok, completion_rate_per_mtok
  FROM ledger_request_credits WHERE request_id = ?`, "req_routed_fleet_t2").Scan(&gross, &promptRate, &compRate); err != nil {
		t.Fatalf("query ledger_request_credits: %v", err)
	}
	// Builder T2 wholesale for deepseek/deepseek-v4.1-flash is 14_000 / 105_000.
	if promptRate != 14_000 || compRate != 105_000 || gross != 119_000 {
		t.Fatalf("fleet wholesale from routed-only card = prompt:%d comp:%d gross:%d, want 14000/105000/119000", promptRate, compRate, gross)
	}
}
