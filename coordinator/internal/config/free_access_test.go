package config

import "testing"

func TestFreeAccessConfigValidation(t *testing.T) {
	if d := DefaultFreeAccessConfig(); d.Enabled || d.Model != DefaultFreeAccessModel || d.PerAccountDailyRequests != 200 || d.GlobalDailyRequests != 90_000 {
		t.Fatalf("defaults: %+v", d)
	}
	ok := DefaultFreeAccessConfig()
	ok.Enabled = true
	for _, tc := range []struct {
		mut  func(*FreeAccessConfig)
		want bool
	}{
		{func(c *FreeAccessConfig) {}, true},
		{func(c *FreeAccessConfig) { c.Enabled = false; c.PerAccountDailyRequests = 0 }, true},
		{func(c *FreeAccessConfig) { c.Model = "" }, false},
		{func(c *FreeAccessConfig) { c.Model = "deepseek-v4.1-flash-1214" }, false},
		{func(c *FreeAccessConfig) { c.Model = "Bad-Model-free" }, false},
		{func(c *FreeAccessConfig) { c.PerAccountDailyRequests = 0 }, false},
		{func(c *FreeAccessConfig) { c.GlobalDailyRequests = -1 }, false},
		{func(c *FreeAccessConfig) { c.GlobalDailyRequests = 20_000_000 }, false},
	} {
		c := Config{FreeAccess: ok}
		tc.mut(&c.FreeAccess)
		if err := c.validateFreeAccess(); (err == nil) != tc.want {
			t.Fatalf("%+v: want ok=%v, got %v", c.FreeAccess, tc.want, err)
		}
	}
}

func TestFreeAccessMultiModelConfigAndDefaults(t *testing.T) {
	if FreeAccessTierRank(FreeAccessTierTestDrive) != 1 ||
		FreeAccessTierRank(FreeAccessTierEntryPaid) != 2 ||
		FreeAccessTierRank(FreeAccessTierProPlus) != 3 ||
		FreeAccessTierRank("unknown") != 0 {
		t.Fatal("unexpected tier ranks")
	}
	legacy := DefaultFreeAccessConfig()
	effLegacy := legacy.EffectiveModels()
	if len(effLegacy) != 1 || effLegacy[0].Model != DefaultFreeAccessModel || effLegacy[0].MinTier != FreeAccessTierEntryPaid || effLegacy[0].GlobalDailyRequests != DefaultFreeAccessGlobalDaily {
		t.Fatalf("legacy EffectiveModels: %+v", effLegacy)
	}
	tiers := legacy.EffectiveTiers()
	if tiers.TestDrive.PerAccountDailyRequests != 25 || tiers.TestDrive.GlobalDailyRequests != 5_000 ||
		tiers.EntryPaid.PerAccountDailyRequests != 100 || tiers.EntryPaid.GlobalDailyRequests != 15_000 ||
		tiers.ProPlus.PerAccountDailyRequests != 250 || tiers.ProPlus.GlobalDailyRequests != 25_000 ||
		tiers.EntryPaidMinDepositCredits != 5_000_000 {
		t.Fatalf("unexpected default tiers: %+v", tiers)
	}

	base := FreeAccessConfig{
		Enabled: true,
		Models: []FreeAccessModelConfig{
			{Model: "alpha-free", PaidModel: "alpha", MinTier: FreeAccessTierTestDrive, GlobalDailyRequests: 1000},
			{Model: "beta-free", PaidModel: "beta", MinTier: "", GlobalDailyRequests: 2000},
		},
	}
	if err := (Config{FreeAccess: base}).validateFreeAccess(); err != nil {
		t.Fatalf("valid multi-model config rejected: %v", err)
	}
	if m, ok := base.LookupModel("malibu/ALPHA-FREE"); !ok || m.Model != "alpha-free" || m.MinTier != FreeAccessTierTestDrive {
		t.Fatalf("LookupModel(malibu/ALPHA-FREE): ok=%v m=%+v", ok, m)
	}
	if m, ok := base.LookupModel("beta-free"); !ok || m.MinTier != FreeAccessTierEntryPaid {
		t.Fatalf("empty min_tier must default to entry_paid: ok=%v m=%+v", ok, m)
	}

	for _, tc := range []struct {
		name string
		mut  func(*FreeAccessConfig)
	}{
		{"duplicate", func(c *FreeAccessConfig) {
			c.Models = append(c.Models, FreeAccessModelConfig{Model: "alpha-free", MinTier: FreeAccessTierProPlus, GlobalDailyRequests: 100})
		}},
		{"bad_suffix", func(c *FreeAccessConfig) { c.Models[0].Model = "alpha" }},
		{"uppercase", func(c *FreeAccessConfig) { c.Models[0].Model = "Alpha-free" }},
		{"bad_tier", func(c *FreeAccessConfig) { c.Models[0].MinTier = "gold" }},
		{"zero_model_cap_enabled", func(c *FreeAccessConfig) { c.Models[0].GlobalDailyRequests = 0 }},
		{"negative_deposit", func(c *FreeAccessConfig) { c.Tiers.EntryPaidMinDepositCredits = -1 }},
		{"negative_tier_cap", func(c *FreeAccessConfig) { c.Tiers.TestDrive.PerAccountDailyRequests = -1 }},
		{"excessive_tier_cap", func(c *FreeAccessConfig) { c.Tiers.ProPlus.GlobalDailyRequests = 20_000_000 }},
		{"paid_model_free_suffix", func(c *FreeAccessConfig) { c.Models[0].PaidModel = "alpha-free" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := base
			c.Models = append([]FreeAccessModelConfig(nil), base.Models...)
			tc.mut(&c)
			if err := (Config{FreeAccess: c}).validateFreeAccess(); err == nil {
				t.Fatalf("case %s should fail validation", tc.name)
			}
		})
	}
}

func TestFreeAccessRateCardCrossValidation(t *testing.T) {
	pos := RateCardEntry{PromptCreditsPerMtok: 100, CompletionCreditsPerMtok: 200}
	zero := RateCardEntry{PromptCreditsPerMtok: 0, CompletionCreditsPerMtok: 200}
	rates := map[string]RateCardEntry{
		"default":                           pos,
		"deepseek/deepseek-v4.1-flash-1214": pos,
		"deepseek/deepseek-v4.1-flash":      pos,
		"org-a/zero-model":                  zero,
	}
	routed := RoutedRateCard{
		"routed-only": {PromptCreditsPerMtok: 100, CompletionCreditsPerMtok: 200},
	}

	valid := Config{
		FreeAccess: FreeAccessConfig{
			Enabled: true,
			Models: []FreeAccessModelConfig{
				{Model: "deepseek-v4.1-flash-1214-free", MinTier: FreeAccessTierTestDrive, GlobalDailyRequests: 100},
				{Model: "deepseek-v4.1-flash-1017-free", PaidModel: "deepseek-v4.1-flash", MinTier: FreeAccessTierEntryPaid, GlobalDailyRequests: 100},
				{Model: "routed-only-free", MinTier: FreeAccessTierProPlus, GlobalDailyRequests: 100},
			},
		},
		Rewards: RewardsConfig{RateCard: rates},
		Billing: BillingConfig{RoutedRateCard: routed},
	}
	if err := valid.validateFreeAccess(); err != nil {
		t.Fatalf("valid cross-validated config failed: %v", err)
	}

	for _, tc := range []struct {
		name string
		cfg  Config
	}{
		{"unpriced", Config{
			FreeAccess: FreeAccessConfig{Enabled: true, Models: []FreeAccessModelConfig{{Model: "missing-free", GlobalDailyRequests: 10}}},
			Rewards:    RewardsConfig{RateCard: rates},
		}},
		{"default_only", Config{
			FreeAccess: FreeAccessConfig{Enabled: true, Models: []FreeAccessModelConfig{{Model: "alpha-free", GlobalDailyRequests: 10}}},
			Rewards:    RewardsConfig{RateCard: map[string]RateCardEntry{"default": pos}},
		}},
		{"zero_rate", Config{
			FreeAccess: FreeAccessConfig{Enabled: true, Models: []FreeAccessModelConfig{{Model: "zero-model-free", GlobalDailyRequests: 10}}},
			Rewards:    RewardsConfig{RateCard: rates},
		}},
		{"mismatched_namespace", Config{
			FreeAccess: FreeAccessConfig{Enabled: true, Models: []FreeAccessModelConfig{{Model: "x-free", PaidModel: "org-b/deepseek-v4.1-flash", GlobalDailyRequests: 10}}},
			Rewards:    RewardsConfig{RateCard: rates},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.cfg.validateFreeAccess(); err == nil {
				t.Fatalf("case %s should fail rate-card cross-validation", tc.name)
			}
		})
	}
}
