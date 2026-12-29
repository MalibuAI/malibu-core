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
	if cfg.Model != "deepseek/deepseek-v4.1-flash" {
		t.Fatalf("Model=%q, want deepseek/deepseek-v4.1-flash", cfg.Model)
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
	if cfg.SlowLaneStartUnitsPerHour != 0 || cfg.SlowLaneFloorUnitsPerHour != 18_000 || cfg.SlowLaneDecayStepUnits != 500_000 {
		t.Fatalf("slow lane defaults = %d/%d/%d, want 0/18000/500000",
			cfg.SlowLaneStartUnitsPerHour, cfg.SlowLaneFloorUnitsPerHour, cfg.SlowLaneDecayStepUnits)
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

func TestValidateUnlimitedPlanDailyResetMode(t *testing.T) {
	for _, mode := range []string{"", "fixed", "rolling"} {
		c := Config{UnlimitedPlan: DefaultUnlimitedPlanConfig()}
		c.UnlimitedPlan.DailyResetMode = mode
		if err := c.validateUnlimitedPlan(); err != nil {
			t.Fatalf("mode=%q unexpected err: %v", mode, err)
		}
	}
	for _, mode := range []string{"FIXED", "Rolling", " fixed", "daily", "utc_midnight"} {
		c := Config{UnlimitedPlan: DefaultUnlimitedPlanConfig()}
		c.UnlimitedPlan.DailyResetMode = mode
		if err := c.validateUnlimitedPlan(); err == nil {
			t.Fatalf("mode=%q expected validation error", mode)
		}
	}
	base := writeYAML(t, "base-reset.yaml", `
auth:
  operator_key: 0123456789abcdefABCDEFghijklmnop
  gateway_service_token: fedcba9876543210PONMLKJIHGFEDCBA
unlimited_plan:
  sales_enabled: true
  daily_reset_mode: rolling
`)
	cfg, _, err := LoadWithOverlayDigests(base, "")
	if err != nil {
		t.Fatalf("LoadWithOverlayDigests: %v", err)
	}
	if cfg.UnlimitedPlan.DailyResetMode != "rolling" {
		t.Fatalf("DailyResetMode=%q, want rolling", cfg.UnlimitedPlan.DailyResetMode)
	}
	baseFixed := writeYAML(t, "base-reset-fixed.yaml", `
auth:
  operator_key: 0123456789abcdefABCDEFghijklmnop
  gateway_service_token: fedcba9876543210PONMLKJIHGFEDCBA
unlimited_plan:
  sales_enabled: true
  daily_reset_mode: fixed
`)
	cfgFixed, _, err := LoadWithOverlayDigests(baseFixed, "")
	if err != nil {
		t.Fatalf("LoadWithOverlayDigests(fixed): %v", err)
	}
	if cfgFixed.UnlimitedPlan.DailyResetMode != "fixed" {
		t.Fatalf("DailyResetMode=%q, want fixed", cfgFixed.UnlimitedPlan.DailyResetMode)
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
  model: deepseek/deepseek-v4.1-flash-1214
  fair_use_units_per_period: 0
  fair_use_units_per_day: 0
`)
	cfgZero, _, err := LoadWithOverlayDigests(base, overlayZero)
	if err != nil {
		t.Fatalf("LoadWithOverlayDigests(overlayZero): %v", err)
	}
	if cfgZero.UnlimitedPlan.Model != "deepseek/deepseek-v4.1-flash-1214" || cfgZero.UnlimitedPlan.FairUseUnitsPerPeriod != 0 || cfgZero.UnlimitedPlan.FairUseUnitsPerDay != 0 || !cfgZero.UnlimitedPlan.SalesEnabled {
		t.Fatalf("explicit zero/model overlay got %+v", cfgZero.UnlimitedPlan)
	}
	cfgReload, _, err := LoadForSIGHUPReloadWithOverlayDigests(base, overlayZero)
	if err != nil {
		t.Fatalf("LoadForSIGHUPReloadWithOverlayDigests(overlayZero): %v", err)
	}
	if cfgReload.UnlimitedPlan.FairUseUnitsPerDay != 0 || !cfgReload.UnlimitedPlan.SalesEnabled {
		t.Fatalf("reload zero overlay got %+v", cfgReload.UnlimitedPlan)
	}
}

func TestValidateUnlimitedPlanSlowLaneAndModel(t *testing.T) {
	enabled := func(u *UnlimitedPlanConfig) { u.SlowLaneStartUnitsPerHour = 100_000 }
	ok := []func(*UnlimitedPlanConfig){
		func(u *UnlimitedPlanConfig) {},
		enabled,
		func(u *UnlimitedPlanConfig) { enabled(u); u.SlowLaneFloorUnitsPerHour = u.SlowLaneStartUnitsPerHour },
		func(u *UnlimitedPlanConfig) { u.FairUseUnitsPerPeriod = 0 },
	}
	for i, mut := range ok {
		c := Config{UnlimitedPlan: DefaultUnlimitedPlanConfig()}
		mut(&c.UnlimitedPlan)
		if err := c.validateUnlimitedPlan(); err != nil {
			t.Fatalf("case %d: unexpected err %v", i, err)
		}
	}
	bad := []func(*UnlimitedPlanConfig){
		func(u *UnlimitedPlanConfig) { enabled(u); u.SlowLaneFloorUnitsPerHour = 0 },
		func(u *UnlimitedPlanConfig) {
			enabled(u)
			u.SlowLaneFloorUnitsPerHour = u.SlowLaneStartUnitsPerHour + 1
		},
		func(u *UnlimitedPlanConfig) { enabled(u); u.SlowLaneDecayStepUnits = 0 },
		func(u *UnlimitedPlanConfig) { u.SlowLaneStartUnitsPerHour = -1 },
		func(u *UnlimitedPlanConfig) { u.FairUseUnitsPerPeriod = -1 },
		func(u *UnlimitedPlanConfig) { u.Model = "deepseek v4.1" },
		func(u *UnlimitedPlanConfig) { u.Model = string(make([]byte, 129)) },
	}
	for i, mut := range bad {
		c := Config{UnlimitedPlan: DefaultUnlimitedPlanConfig()}
		mut(&c.UnlimitedPlan)
		if err := c.validateUnlimitedPlan(); err == nil {
			t.Fatalf("case %d: expected validation error", i)
		}
	}
}

func TestValidateUnlimitedPlanSlowLaneBucket(t *testing.T) {
	def := DefaultUnlimitedPlanConfig()
	if def.SlowLaneCloseDebitCapS != 0 || def.SlowLaneDeferredMaxUnits != DefaultSlowLaneDeferredMaxUnits {
		t.Fatalf("deferral defaults: cap %d deferred max %d", def.SlowLaneCloseDebitCapS, def.SlowLaneDeferredMaxUnits)
	}
	if def.SlowLaneBurstUnits != 0 || def.SlowLaneInflightPerSeat != 1 || def.SlowLaneProvisionalMinUnits != 4_000 ||
		def.SlowLaneProvisionalMaxUnits != 150_000 || def.SlowLaneMaxReportedWaitS != 3_600 {
		t.Fatalf("bucket defaults must keep the legacy clock: %+v", def)
	}
	for _, tc := range []struct {
		name string
		mut  func(*UnlimitedPlanConfig)
		ok   bool
	}{
		{"defaults", func(*UnlimitedPlanConfig) {}, true},
		{"rollout", func(u *UnlimitedPlanConfig) { u.SlowLaneBurstUnits, u.SlowLaneInflightPerSeat = 100_000, 2 }, true},
		{"negative burst", func(u *UnlimitedPlanConfig) { u.SlowLaneBurstUnits = -1 }, false},
		{"inflight 0", func(u *UnlimitedPlanConfig) { u.SlowLaneInflightPerSeat = 0 }, false},
		{"inflight 1", func(u *UnlimitedPlanConfig) { u.SlowLaneInflightPerSeat = 1 }, true},
		{"inflight 3", func(u *UnlimitedPlanConfig) { u.SlowLaneBurstUnits, u.SlowLaneInflightPerSeat = 1, 3 }, true},
		{"inflight 5", func(u *UnlimitedPlanConfig) { u.SlowLaneBurstUnits, u.SlowLaneInflightPerSeat = 1, 5 }, true},
		{"inflight 6", func(u *UnlimitedPlanConfig) { u.SlowLaneBurstUnits, u.SlowLaneInflightPerSeat = 1, 6 }, false},
		{"inflight at max", func(u *UnlimitedPlanConfig) {
			u.SlowLaneBurstUnits, u.SlowLaneInflightPerSeat = 1, MaxSlowLaneInflightPerSeat
		}, true},
		{"inflight above max", func(u *UnlimitedPlanConfig) {
			u.SlowLaneBurstUnits, u.SlowLaneInflightPerSeat = 1, MaxSlowLaneInflightPerSeat+1
		}, false},
		{"inflight 2 without bucket", func(u *UnlimitedPlanConfig) { u.SlowLaneInflightPerSeat = 2 }, false},
		{"inflight 5 without bucket", func(u *UnlimitedPlanConfig) { u.SlowLaneInflightPerSeat = 5 }, false},
		{"provisional min 0", func(u *UnlimitedPlanConfig) { u.SlowLaneProvisionalMinUnits = 0 }, false},
		{"provisional min above max", func(u *UnlimitedPlanConfig) { u.SlowLaneProvisionalMinUnits = 200_000 }, false},
		{"reported wait 0", func(u *UnlimitedPlanConfig) { u.SlowLaneMaxReportedWaitS = 0 }, false},
		{"reported wait above 1h", func(u *UnlimitedPlanConfig) { u.SlowLaneMaxReportedWaitS = 3_601 }, false},
		{"debit cap with bucket", func(u *UnlimitedPlanConfig) {
			u.SlowLaneBurstUnits, u.SlowLaneInflightPerSeat, u.SlowLaneCloseDebitCapS = 100_000, 2, 210
		}, true},
		{"debit cap without bucket", func(u *UnlimitedPlanConfig) { u.SlowLaneCloseDebitCapS = 210 }, false},
		{"negative debit cap", func(u *UnlimitedPlanConfig) { u.SlowLaneBurstUnits, u.SlowLaneCloseDebitCapS = 1, -1 }, false},
		{"debit cap at the largest hold", func(u *UnlimitedPlanConfig) { u.SlowLaneBurstUnits, u.SlowLaneCloseDebitCapS = 1, 240 }, true},
		{"debit cap above the largest hold", func(u *UnlimitedPlanConfig) { u.SlowLaneBurstUnits, u.SlowLaneCloseDebitCapS = 1, 241 }, false},
		{"deferred max 0 means default", func(u *UnlimitedPlanConfig) { u.SlowLaneDeferredMaxUnits = 0 }, true},
		{"negative deferred max", func(u *UnlimitedPlanConfig) { u.SlowLaneDeferredMaxUnits = -1 }, false},
		{"deferred max too large", func(u *UnlimitedPlanConfig) { u.SlowLaneDeferredMaxUnits = 1_000_000_000_001 }, false},
	} {
		c := Config{UnlimitedPlan: DefaultUnlimitedPlanConfig()}
		tc.mut(&c.UnlimitedPlan)
		if err := c.validateUnlimitedPlan(); (err == nil) != tc.ok {
			t.Fatalf("%s: err = %v, want ok=%v", tc.name, err, tc.ok)
		}
	}
}
