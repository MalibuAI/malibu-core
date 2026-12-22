package billing

import (
	"context"
	"os"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
)

func TestPlansRoutedOnlyFleetHotPathAndDigestParity(t *testing.T) {
	raw, err := os.ReadFile("../../dist/coordinator.yaml")
	if err != nil {
		t.Fatalf("read dist/coordinator.yaml: %v", err)
	}
	var doc struct {
		Rewards struct {
			GlobalMultiplier float64                  `yaml:"global_multiplier"`
			ProviderShare    float64                  `yaml:"provider_share"`
			RateCard         map[string]RateCardEntry `yaml:"rate_card"`
		} `yaml:"rewards"`
		Billing struct {
			RoutedRateCard config.RoutedRateCard `yaml:"routed_rate_card"`
		} `yaml:"billing"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse dist/coordinator.yaml: %v", err)
	}

	movedKeys := []string{
		"deepseek/deepseek-v4.1-flash",
		"deepseek/deepseek-v4.1-flash-uncensored",
		"deepseek/deepseek-v4.1-flash-uncensored-tee",
		"qwen-4-35b-a3b-uncensored",
	}

	// Post-step-2 shape: all four routed models live only in
	// billing.routed_rate_card and are absent from rewards.rate_card.
	for _, key := range movedKeys {
		if _, inRewards := doc.Rewards.RateCard[key]; inRewards {
			t.Fatalf("dist/coordinator.yaml rewards.rate_card still contains %q after step 2", key)
		}
		if _, inRouted := doc.Billing.RoutedRateCard[key]; !inRouted {
			t.Fatalf("dist/coordinator.yaml billing.routed_rate_card missing %q", key)
		}
	}

	// Compare the post-step-2 merged table digest against the hypothetical
	// pre-step-2 table where those four rows sat in rewards.rate_card.
	preMoveCard := make(map[string]RateCardEntry, len(doc.Rewards.RateCard)+len(movedKeys))
	for k, v := range doc.Rewards.RateCard {
		preMoveCard[k] = v
	}
	for _, key := range movedKeys {
		preMoveCard[key] = doc.Billing.RoutedRateCard[key]
	}
	beforeRewards := RewardsConfig{
		GlobalMultiplier: doc.Rewards.GlobalMultiplier,
		ProviderShare:    doc.Rewards.ProviderShare,
		RateCard:         preMoveCard,
	}
	beforeDigest, err := RateTableDigest(EffectiveRewardsConfig(beforeRewards, doc.Billing.RoutedRateCard))
	if err != nil {
		t.Fatalf("RateTableDigest(before): %v", err)
	}

	afterRewards := RewardsConfig{
		GlobalMultiplier: doc.Rewards.GlobalMultiplier,
		ProviderShare:    doc.Rewards.ProviderShare,
		RateCard:         doc.Rewards.RateCard,
	}
	mergedAfter := EffectiveRewardsConfig(afterRewards, doc.Billing.RoutedRateCard)
	afterDigest, err := RateTableDigest(mergedAfter)
	if err != nil {
		t.Fatalf("RateTableDigest(after): %v", err)
	}
	if beforeDigest != afterDigest {
		t.Fatalf("moving four rows to billing.routed_rate_card changed RateTableDigest: %s -> %s", beforeDigest, afterDigest)
	}

	ctx := context.Background()
	reqLog, store := newRequestAndBillingStores(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

	snapID, err := store.InsertConfigSnapshot(ctx, mergedAfter, now)
	if err != nil {
		t.Fatalf("InsertConfigSnapshot: %v", err)
	}

	const model = "deepseek/deepseek-v4.1-flash"
	resolvedRate := RateForArtifactWithRouted(afterRewards.RateCard, doc.Billing.RoutedRateCard, "", model)
	if !config.RoutedRateCardEntryIdentical(resolvedRate, doc.Billing.RoutedRateCard[model]) {
		t.Fatalf("RateForArtifactWithRouted(%q) = %+v, want %+v", model, resolvedRate, doc.Billing.RoutedRateCard[model])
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
