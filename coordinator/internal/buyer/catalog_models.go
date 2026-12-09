package buyer

import (
	"sort"
	"strings"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/pool"
)

type catalogIdleModelSpec struct {
	ID             string
	Created        int64
	ContextLength  int
	Tools          bool
	Reasoning      bool
	ResponseFormat bool
	Vision         bool
}

// catalogIdleModelSpecs defines the public dynamic Mac-pool models that remain
// discoverable with available:false on /v1/models when priced on the
// coordinator rate card even while zero providers are currently online.
var catalogIdleModelSpecs = map[string]catalogIdleModelSpec{
	"zai-org/glm-5.3-flash-uncensored": {
		ID:             "zai-org/glm-5.3-flash-uncensored",
		Created:        1794182400,
		ContextLength:  131072,
		Tools:          true,
		Reasoning:      true,
		ResponseFormat: true,
	},
	"zai-org/glm-5.3-flash": {
		ID:             "zai-org/glm-5.3-flash",
		Created:        1794182400,
		ContextLength:  131072,
		Tools:          true,
		Reasoning:      true,
		ResponseFormat: true,
	},
	"openuncensored/inkling-2-mini-uncensored": {
		ID:             "openuncensored/inkling-2-mini-uncensored",
		Created:        1795478400,
		ContextLength:  131072,
		Tools:          true,
		Reasoning:      true,
		ResponseFormat: true,
	},
	"thinkingmachines/inkling-2-mini": {
		ID:             "thinkingmachines/inkling-2-mini",
		Created:        1795478400,
		ContextLength:  131072,
		Tools:          true,
		Reasoning:      true,
		ResponseFormat: true,
	},
	"deepseek/deepseek-v4-flash": {
		ID:             "deepseek/deepseek-v4-flash",
		Created:        1785456000,
		ContextLength:  131072,
		Tools:          true,
		Reasoning:      true,
		ResponseFormat: true,
	},
	"deepseek/deepseek-v4-flash-abliterated": {
		ID:             "deepseek/deepseek-v4-flash-abliterated",
		Created:        1796342400,
		ContextLength:  131072,
		Tools:          true,
		Reasoning:      true,
		ResponseFormat: true,
	},
	"qwen3.6-35b-a3b": {
		ID:             "qwen3.6-35b-a3b",
		Created:        1794355200,
		ContextLength:  131072,
		Tools:          true,
		Reasoning:      true,
		ResponseFormat: true,
	},
	"qwen3.8-27b": {
		ID:             "qwen3.8-27b",
		Created:        1794355200,
		ContextLength:  131072,
		Tools:          true,
		Reasoning:      true,
		ResponseFormat: true,
	},
	"qwen3.8-27b-uncensored": {
		ID:             "qwen3.8-27b-uncensored",
		Created:        1796342400,
		ContextLength:  131072,
		Tools:          true,
		Reasoning:      false,
		ResponseFormat: true,
	},
}

func catalogModelCreatedAt(model string, fallback int64) int64 {
	norm := billing.NormalizeModelKey(model)
	if spec, ok := catalogIdleModelSpecs[norm]; ok && spec.Created > 0 {
		return spec.Created
	}
	return fallback
}

func appendIdleRateCardCatalogModels(
	data []modelEntry,
	poolProviders []pool.Provider,
	rewards config.RewardsConfig,
	applyUX func(*modelEntry),
) []modelEntry {
	if len(rewards.RateCard) == 0 {
		return data
	}
	presentNorm := make(map[string]struct{}, len(data))
	for _, entry := range data {
		presentNorm[billing.NormalizeModelKey(entry.ID)] = struct{}{}
		for _, alias := range entry.Aliases {
			presentNorm[billing.NormalizeModelKey(alias)] = struct{}{}
		}
	}
	for _, p := range poolProviders {
		// Never surface catalog placeholders for models present in the pool as
		// non-settlement BYOM or excluded pool entries.
		if strings.TrimSpace(p.ModelID) != "" {
			presentNorm[billing.NormalizeModelKey(p.ModelID)] = struct{}{}
		}
	}
	keys := make([]string, 0, len(rewards.RateCard))
	for k := range rewards.RateCard {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, rateKey := range keys {
		row := rewards.RateCard[rateKey]
		if row.PromptCreditsPerMtok <= 0 && row.CompletionCreditsPerMtok <= 0 {
			continue
		}
		norm := billing.NormalizeModelKey(rateKey)
		if norm == "" || norm == "default" {
			continue
		}
		if _, exists := presentNorm[norm]; exists {
			continue
		}
		spec, ok := catalogIdleModelSpecs[norm]
		if !ok {
			continue
		}
		caps := &modelCapabilities{
			Tools:          spec.Tools,
			Reasoning:      spec.Reasoning,
			ResponseFormat: spec.ResponseFormat,
			Vision:         spec.Vision,
			ContextLength:  spec.ContextLength,
		}
		if spec.Tools {
			caps.ToolChoice = []string{"auto", "none", "required", "named"}
		} else {
			caps.ToolChoice = []string{}
		}
		entry := modelEntry{
			ID:               spec.ID,
			Object:           "model",
			Created:          spec.Created,
			OwnedBy:          "macprovider",
			Available:        false,
			ProviderCount:    0,
			MaxContextTokens: spec.ContextLength,
			TotalSlots:       0,
			ComputeIntegrity: unavailableModelComputeIntegrityStatus(),
			Aliases:          billing.ModelAliases(spec.ID),
			Capabilities:     caps,
			VerificationTier: pool.VerificationTierVerified,
		}
		if applyUX != nil {
			applyUX(&entry)
		}
		finishModelCapabilities(&entry)
		presentNorm[norm] = struct{}{}
		data = append(data, entry)
	}
	return data
}
