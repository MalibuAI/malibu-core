package config

import (
	"strings"
	"testing"
)

// SPEC-022 R-15.13: the terminal-hold archive is off by default, waits 90
// days, and refuses an age below its floor.
func TestTerminalHoldArchiveDefaultsAndValidation(t *testing.T) {
	def := Default().Billing.Retention.TerminalHolds
	if def.PayableEnabled || def.UnpayableEnabled || def.AfterDays != 90 {
		t.Fatalf("defaults: %+v", def)
	}
	base := validTestConfig()
	if got := TerminalHoldFloorDays(base); got != 60 {
		t.Fatalf("floor at defaults=%d want 60", got)
	}
	long := validTestConfig()
	long.Storage.RequestLogRetentionDays = 80
	if got := TerminalHoldFloorDays(long); got != 87 {
		t.Fatalf("floor with request_log 80=%d want 87", got)
	}
	force := validTestConfig()
	force.Billing.ForceCreditSettlementHoldSeconds = 70*86400 + 1
	if got := TerminalHoldFloorDays(force); got != 71 {
		t.Fatalf("floor with a long force-credit hold=%d want 71", got)
	}
	unpayable := func(c *Config) { c.Billing.Retention.TerminalHolds.UnpayableEnabled = true }
	payable := func(c *Config) { c.Billing.Retention.TerminalHolds.PayableEnabled = true }
	for name, tc := range map[string]struct {
		mutate func(*Config)
		want   string
	}{
		"unpayable accepted": {unpayable, ""},
		"payable accepted":   {payable, ""},
		"under 60":           {func(c *Config) { unpayable(c); c.Billing.Retention.TerminalHolds.AfterDays = 59 }, "after_days must be in [60, 3650]"},
		"floor accepted":     {func(c *Config) { payable(c); c.Billing.Retention.TerminalHolds.AfterDays = 60 }, ""},
		"inside request_log": {func(c *Config) { unpayable(c); c.Storage.RequestLogRetentionDays = 84 }, "after_days must be >= 91"},
		"inside force hold": {func(c *Config) {
			payable(c)
			c.Billing.ForceCreditSettlementHoldSeconds = 100 * 86400
		}, "after_days must be >= 100"},
		// Off: an existing configuration keeps loading.
		"off ignores bounds": {func(c *Config) {
			c.Billing.Retention.TerminalHolds.AfterDays = 0
			c.Storage.RequestLogRetentionDays = 84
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
