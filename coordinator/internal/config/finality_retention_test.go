package config

import (
	"strings"
	"testing"
)

// SPEC-022 R-15.12: finality retention is off by default, keeps 90 days, and
// refuses a window below max(35 days, request_log retention + 8 days,
// gateway hold horizon).
func TestFinalityRetentionDefaultsAndValidation(t *testing.T) {
	def := Default().Billing.FinalityRetention
	if def.Enabled || def.RetentionDays != 90 || def.GatewayHoldHorizonHours != 48 || def.MaxRowsPerArchive != 100000 || def.RunBudgetMinutes != 60 {
		t.Fatalf("defaults: %+v", def)
	}
	if got := FinalityRetentionFloorDays(14, 48); got != 35 {
		t.Fatalf("floor at production defaults=%d want 35", got)
	}
	if got := FinalityRetentionFloorDays(60, 48); got != 68 {
		t.Fatalf("floor with request_log 60=%d want 68", got)
	}
	if got := FinalityRetentionFloorDays(14, 40*24+1); got != 41 {
		t.Fatalf("floor with a long gateway horizon=%d want 41", got)
	}
	on := func(c *Config) { c.Billing.FinalityRetention.Enabled = true }
	for name, tc := range map[string]struct {
		mutate func(*Config)
		want   string
	}{
		"enabled accepted":   {on, ""},
		"under 35":           {func(c *Config) { on(c); c.Billing.FinalityRetention.RetentionDays = 34 }, "retention_days must be in [35, 3650]"},
		"floor accepted":     {func(c *Config) { on(c); c.Billing.FinalityRetention.RetentionDays = 35 }, ""},
		"inside request_log": {func(c *Config) { on(c); c.Storage.RequestLogRetentionDays = 83 }, "retention_days must be >= 91"},
		"inside gateway":     {func(c *Config) { on(c); c.Billing.FinalityRetention.GatewayHoldHorizonHours = 91 * 24 }, "retention_days must be >= 91"},
		"zero horizon":       {func(c *Config) { on(c); c.Billing.FinalityRetention.GatewayHoldHorizonHours = 0 }, "gateway_hold_horizon_hours"},
		"zero rows":          {func(c *Config) { on(c); c.Billing.FinalityRetention.MaxRowsPerArchive = 0 }, "max_rows_per_archive"},
		"zero budget":        {func(c *Config) { on(c); c.Billing.FinalityRetention.RunBudgetMinutes = 0 }, "run_budget_minutes"},
		// Off: an existing configuration keeps loading.
		"off ignores bounds": {func(c *Config) {
			c.Billing.FinalityRetention.RetentionDays = 0
			c.Storage.RequestLogRetentionDays = 83
		}, ""},
	} {
		cfg := validTestConfig()
		tc.mutate(&cfg)
		err := cfg.Validate()
		if tc.want == "" {
			if err != nil {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err=%v want %q", name, err, tc.want)
		}
	}
}
