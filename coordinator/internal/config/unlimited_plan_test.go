package config

import "testing"

func TestDefaultUnlimitedPlanConfig(t *testing.T) {
	cfg := DefaultUnlimitedPlanConfig()
	if cfg.SalesEnabled {
		t.Fatal("expected SalesEnabled=false by default")
	}
	if cfg.RevocationEnabled {
		t.Fatal("expected RevocationEnabled=false by default (enable only after every colour reads plan_fee_revocations)")
	}
	if cfg.MaxActiveSubscribers != 50 {
		t.Fatalf("MaxActiveSubscribers=%d, want 50", cfg.MaxActiveSubscribers)
	}
	if cfg.FairUseUnitsPerPeriod != 100_000_000 {
		t.Fatalf("FairUseUnitsPerPeriod=%d, want 100000000", cfg.FairUseUnitsPerPeriod)
	}
	if cfg.FairUseUnitsPerDay != 15_000_000 {
		t.Fatalf("FairUseUnitsPerDay=%d, want 15000000", cfg.FairUseUnitsPerDay)
	}
	if cfg.FairUseInputWeightPPM != 250_000 {
		t.Fatalf("FairUseInputWeightPPM=%d, want 250000", cfg.FairUseInputWeightPPM)
	}
	if cfg.FairUseCachedWeightPPM != 25_000 {
		t.Fatalf("FairUseCachedWeightPPM=%d, want 25000", cfg.FairUseCachedWeightPPM)
	}
}

func TestValidateUnlimitedPlanDailyCap(t *testing.T) {
	valid := []int64{0, 1, 15_000_000, 1_000_000_000_000}
	for _, dayCap := range valid {
		c := Config{UnlimitedPlan: DefaultUnlimitedPlanConfig()}
		c.UnlimitedPlan.FairUseUnitsPerDay = dayCap
		if err := c.validateUnlimitedPlan(); err != nil {
			t.Fatalf("dayCap=%d unexpected err: %v", dayCap, err)
		}
	}
	invalid := []int64{-1, 1_000_000_000_001}
	for _, dayCap := range invalid {
		c := Config{UnlimitedPlan: DefaultUnlimitedPlanConfig()}
		c.UnlimitedPlan.FairUseUnitsPerDay = dayCap
		if err := c.validateUnlimitedPlan(); err == nil {
			t.Fatalf("dayCap=%d expected validation error", dayCap)
		}
	}
}

func TestUnlimitedPlanYAMLPartialAndZeroOverrides(t *testing.T) {
	base := writeYAML(t, "base.yaml", `
auth:
  operator_key: 0123456789abcdefABCDEFghijklmnop
  gateway_service_token: fedcba9876543210PONMLKJIHGFEDCBA
unlimited_plan:
  sales_enabled: true
`)
	cfg, _, err := LoadWithOverlayDigests(base, "")
	if err != nil {
		t.Fatalf("LoadWithOverlayDigests(base): %v", err)
	}
	if cfg.UnlimitedPlan.FairUseUnitsPerDay != 15_000_000 {
		t.Fatalf("omitted fair_use_units_per_day=%d, want 15000000", cfg.UnlimitedPlan.FairUseUnitsPerDay)
	}

	overlayZero := writeYAML(t, "overlay-zero.yaml", `
unlimited_plan:
  fair_use_units_per_day: 0
`)
	cfgZero, _, err := LoadWithOverlayDigests(base, overlayZero)
	if err != nil {
		t.Fatalf("LoadWithOverlayDigests(overlayZero): %v", err)
	}
	if cfgZero.UnlimitedPlan.FairUseUnitsPerDay != 0 || !cfgZero.UnlimitedPlan.SalesEnabled {
		t.Fatalf("explicit zero overlay got %+v", cfgZero.UnlimitedPlan)
	}
	cfgReload, _, err := LoadForSIGHUPReloadWithOverlayDigests(base, overlayZero)
	if err != nil {
		t.Fatalf("LoadForSIGHUPReloadWithOverlayDigests(overlayZero): %v", err)
	}
	if cfgReload.UnlimitedPlan.FairUseUnitsPerDay != 0 || !cfgReload.UnlimitedPlan.SalesEnabled {
		t.Fatalf("reload zero overlay got %+v", cfgReload.UnlimitedPlan)
	}
}
