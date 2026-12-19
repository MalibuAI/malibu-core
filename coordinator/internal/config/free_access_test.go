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
