package config

import (
	"strings"
	"testing"
	"time"
)

func TestPassPlanDefaultsAndValidation(t *testing.T) {
	cfg := DefaultPassPlanConfig()
	if cfg.SalesEnabled || cfg.WaitlistEnabled || cfg.RevocationEnabled {
		t.Fatalf("expected Pass sales/waitlist/revocation disabled by default, got %+v", cfg)
	}
	if len(cfg.Radar.BlockedBINs) != 0 {
		t.Fatalf("expected empty default blocked_bins, got %v", cfg.Radar.BlockedBINs)
	}
	if !cfg.Radar.Require3DS || !cfg.Radar.DisableWallets || !cfg.Radar.BlockPrepaidFunding {
		t.Fatalf("expected Radar defenses enabled by default, got %+v", cfg.Radar)
	}
	if cfg.Radar.PaymentMethodConfigurationID != "" {
		t.Fatalf("expected empty default payment_method_configuration_id, got %q", cfg.Radar.PaymentMethodConfigurationID)
	}
	if cfg.Tiers.Pass.MaxActiveSubscribers != 20 || cfg.Tiers.PassPlus.MaxActiveSubscribers != 20 {
		t.Fatalf("unexpected default subscriber caps: %d / %d", cfg.Tiers.Pass.MaxActiveSubscribers, cfg.Tiers.PassPlus.MaxActiveSubscribers)
	}
	if cfg.Tiers.Pass.PriceCents != 499 || cfg.Tiers.PassPlus.PriceCents != 999 {
		t.Fatalf("unexpected default prices: %d / %d", cfg.Tiers.Pass.PriceCents, cfg.Tiers.PassPlus.PriceCents)
	}
	if cfg.Tiers.Pass.MaxConcurrentSlots != 2 || cfg.Tiers.PassPlus.MaxConcurrentSlots != 3 {
		t.Fatalf("unexpected default slots: %d / %d", cfg.Tiers.Pass.MaxConcurrentSlots, cfg.Tiers.PassPlus.MaxConcurrentSlots)
	}
	if cfg.Tiers.Pass.RPMLimit != 30 || cfg.Tiers.PassPlus.RPMLimit != 60 {
		t.Fatalf("unexpected default RPM limits: %d / %d", cfg.Tiers.Pass.RPMLimit, cfg.Tiers.PassPlus.RPMLimit)
	}
	if cfg.ReputationGate.MinGitHubAgeDays != 180 || cfg.ReputationGate.MinSettledPAYGCredits != 5_000_000 || cfg.ReputationGate.MinAccountAgeDays != 14 {
		t.Fatalf("unexpected default reputation gate: %+v", cfg.ReputationGate)
	}
	if cfg.AbusePacing.Enabled || cfg.AbusePacing.SoftPaceUnitsPerHour != 750_000 || cfg.AbusePacing.DeepPaceUnitsPerHour != 250_000 ||
		cfg.AbusePacing.SharedSubnetMaxPoints != 25 || cfg.AbusePacing.TelemetryRetentionHours != 48 || cfg.AbusePacing.ScorerIntervalSeconds != 900 || !cfg.AbusePacing.AutoNonRenewOnDeep {
		t.Fatalf("unexpected default abuse pacing settings: %+v", cfg.AbusePacing)
	}

	full := Config{PassPlan: cfg}
	if err := full.validatePassPlan(); err != nil {
		t.Fatalf("default Pass config should validate: %v", err)
	}
	for _, validPMC := range []string{"", "pmc_1AbCdEf123", "  pmc_1AbCdEf123  "} {
		c := Config{PassPlan: DefaultPassPlanConfig()}
		c.PassPlan.Radar.PaymentMethodConfigurationID = validPMC
		if err := c.validatePassPlan(); err != nil {
			t.Fatalf("expected valid payment_method_configuration_id %q: %v", validPMC, err)
		}
	}

	badCases := []struct {
		name string
		mut  func(*PassPlanConfig)
	}{
		{"bad model char", func(p *PassPlanConfig) { p.Model = "bad model!" }},
		{"bad price id", func(p *PassPlanConfig) { p.Tiers.Pass.StripePriceID = "not_a_price" }},
		{"zero price", func(p *PassPlanConfig) { p.Tiers.PassPlus.PriceCents = 0 }},
		{"zero slots", func(p *PassPlanConfig) { p.Tiers.Pass.MaxConcurrentSlots = 0 }},
		{"same radar lists", func(p *PassPlanConfig) {
			p.Radar.ActiveCardListID = "rsl_same123"
			p.Radar.BannedCardListID = "rsl_same123"
		}},
		{"bad radar list", func(p *PassPlanConfig) { p.Radar.ActiveCardListID = "invalid_list" }},
		{"pmc card", func(p *PassPlanConfig) { p.Radar.PaymentMethodConfigurationID = "card" }},
		{"pmc empty suffix", func(p *PassPlanConfig) { p.Radar.PaymentMethodConfigurationID = "pmc_" }},
		{"pmc wrong prefix", func(p *PassPlanConfig) { p.Radar.PaymentMethodConfigurationID = "pm_123" }},
		{"pmc internal whitespace", func(p *PassPlanConfig) { p.Radar.PaymentMethodConfigurationID = "pmc_123 456" }},
		{"pmc embedded newline", func(p *PassPlanConfig) { p.Radar.PaymentMethodConfigurationID = "pmc_123\n456" }},
		{"pmc over max length", func(p *PassPlanConfig) { p.Radar.PaymentMethodConfigurationID = "pmc_" + strings.Repeat("a", 97) }},
		{"pmc bad char", func(p *PassPlanConfig) { p.Radar.PaymentMethodConfigurationID = "pmc_123-abc!" }},
		{"short bin", func(p *PassPlanConfig) { p.Radar.BlockedBINs = []string{"1234"} }},
		{"alpha bin", func(p *PassPlanConfig) { p.Radar.BlockedBINs = []string{"41111a"} }},
		{"bad weight", func(p *PassPlanConfig) { p.Tiers.Pass.FairUseInputWeightPPM = 1_000_001 }},
		{"subnet pts over 25", func(p *PassPlanConfig) { p.AbusePacing.SharedSubnetMaxPoints = 26 }},
		{"retention under 24h", func(p *PassPlanConfig) { p.AbusePacing.TelemetryRetentionHours = 12 }},
		{"retention over 72h", func(p *PassPlanConfig) { p.AbusePacing.TelemetryRetentionHours = 96 }},
		{"deep threshold le soft", func(p *PassPlanConfig) {
			p.AbusePacing.SoftScoreThreshold = 60
			p.AbusePacing.DeepScoreThreshold = 60
		}},
		{"deep pace gt soft pace", func(p *PassPlanConfig) {
			p.AbusePacing.SoftPaceUnitsPerHour = 100_000
			p.AbusePacing.DeepPaceUnitsPerHour = 200_000
		}},
		{"negative tier soft pace", func(p *PassPlanConfig) { p.AbusePacing.SoftPaceUnitsPerHourByTier.Pass = -1 }},
		{"unknown nonstop mode", func(p *PassPlanConfig) { p.AbusePacing.Nonstop.Mode = "on" }},
		{"nonstop without a minimum usage for a tier", func(p *PassPlanConfig) {
			p.AbusePacing.Nonstop = PassNonstopConfig{Mode: PassNonstopEnforce, MinRequestsPerHour: 2, MinActiveHours: 4, ConsecutiveDays: 2, MinUnitsPerDay: PassUnitsByTier{Pass: 1}, ReleaseDays: 2, RepeatWindowDays: 9}
		}},
		{"unknown non-renewal mode", func(p *PassPlanConfig) { p.AbusePacing.Nonstop.NonRenewal.Mode = "on" }},
		{"non-renewal without dates", func(p *PassPlanConfig) { p.AbusePacing.Nonstop.NonRenewal.Mode = PassNonstopDryRun }},
		{"non-renewal dates in the wrong order", func(p *PassPlanConfig) {
			p.AbusePacing.Nonstop.NonRenewal = PassNonstopNonRenewalConfig{Mode: PassNonstopEnforce, TermsFrom: "2026-11-05T00:00:00Z", EarlierPassesFrom: "2026-11-04T00:00:00Z"}
		}},
		{"nonstop without limits", func(p *PassPlanConfig) { p.AbusePacing.Nonstop.Mode = PassNonstopDryRun }},
		{"nonstop rolling limit over window", func(p *PassPlanConfig) {
			p.AbusePacing.Nonstop = PassNonstopConfig{Mode: PassNonstopEnforce, MinRequestsPerHour: 2, MinActiveHours: 4, ConsecutiveDays: 2, MinUnitsPerDay: PassUnitsByTier{Pass: 1, PassPlus: 1}, ReleaseDays: 2, RepeatWindowDays: 9, RollingHours: 5, RollingMinActiveHours: 6}
		}},
		{"line without places", func(p *PassPlanConfig) { p.Line.PlacesPerFriend = 0 }},
		{"sale without hours", func(p *PassPlanConfig) { p.Line.Sale.LineHours = 0 }},
		{"sale with a bad time", func(p *PassPlanConfig) {
			p.Line.Sale.StartsAt, p.Line.Sale.Pass.OpenSeats = "2027-01-21", 5
		}},
		{"sale without seats", func(p *PassPlanConfig) { p.Line.Sale.StartsAt = "2027-01-21T15:00:00Z" }},
		{"sale larger than the tier", func(p *PassPlanConfig) {
			p.Line.Enabled = true
			p.Line.Sale.StartsAt, p.Line.Sale.Pass = "2027-01-21T15:00:00Z", PassSaleSeats{WaitlistSeats: 15, OpenSeats: 6}
		}},
		{"scorer interval too low", func(p *PassPlanConfig) { p.AbusePacing.ScorerIntervalSeconds = 10 }},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			c := Config{PassPlan: DefaultPassPlanConfig()}
			tc.mut(&c.PassPlan)
			if err := c.validatePassPlan(); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestPassPlanCloneIsDeep(t *testing.T) {
	orig := DefaultPassPlanConfig()
	orig.Radar.BlockedBINs = []string{"000000"}
	cloned := orig.Clone()
	cloned.Radar.BlockedBINs[0] = "999999"
	if orig.Radar.BlockedBINs[0] != "000000" {
		t.Fatalf("clone mutated original slice: %v", orig.Radar.BlockedBINs)
	}
	if !strings.EqualFold(orig.Model, cloned.Model) {
		t.Fatalf("model mismatch after clone")
	}
}

func TestPassSaleConfig(t *testing.T) {
	p := DefaultPassPlanConfig()
	if _, ok := p.Line.Sale.Start(); ok || p.Line.Enabled {
		t.Fatal("a sale is planned by default")
	}
	p.Line.Sale.StartsAt = "2027-01-21T16:00:00+01:00"
	p.Line.Sale.Pass, p.Line.Sale.PassPlus.OpenSeats = PassSaleSeats{WaitlistSeats: 70, OpenSeats: 30}, 5
	// The size matters only while the line is on.
	if err := (Config{PassPlan: p}).validatePassPlan(); err != nil {
		t.Fatal(err)
	}
	p.Line.Enabled, p.Tiers.Pass.MaxActiveSubscribers = true, 100
	if err := (Config{PassPlan: p}).validatePassPlan(); err != nil {
		t.Fatal(err)
	}
	if at, ok := p.Line.Sale.Start(); !ok || at.Format(time.RFC3339) != "2027-01-21T15:00:00Z" {
		t.Fatalf("%v %v", at, ok)
	}
	if p.Line.Sale.Tier(PassTierStandard).WaitlistSeats != 70 || p.Line.Sale.Tier(PassTierPlus).OpenSeats != 5 {
		t.Fatalf("%+v", p.Line.Sale)
	}
}
