package config

import "testing"

func TestRouterBackendOfflineAdmitDefaultsAndValidation(t *testing.T) {
	d := Default().RouterBackend.OfflineAdmit
	if d.Enabled || d.MaxCreditsPerAccount != 1_000_000 || d.BalancePercent != 10 || d.SnapshotMaxAgeSeconds != 900 ||
		d.MaxOpenHoldsPerAccount != 500 || d.MaxOpenHoldsTotal != 50_000 || d.MaxPromptTokensBound != 128_000 ||
		d.RecoveryBatchLimit != 2000 || d.RecoveryConcurrency != 4 || d.RecoveryMaxPerSecond != 50 {
		t.Fatalf("defaults %+v", d)
	}
	if err := validateRouterBackendOfflineAdmit(RouterBackendOfflineAdmitConfig{}); err != nil {
		t.Fatalf("off config rejected: %v", err)
	}
	on := d
	on.Enabled = true
	if err := validateRouterBackendOfflineAdmit(on); err != nil {
		t.Fatalf("default on rejected: %v", err)
	}
	for _, bad := range []func(*RouterBackendOfflineAdmitConfig){
		func(c *RouterBackendOfflineAdmitConfig) { c.MaxCreditsPerAccount = 0 },
		func(c *RouterBackendOfflineAdmitConfig) { c.MaxCreditsPerAccount = 1_000_000_001 },
		func(c *RouterBackendOfflineAdmitConfig) { c.BalancePercent = 0 },
		func(c *RouterBackendOfflineAdmitConfig) { c.BalancePercent = 101 },
		func(c *RouterBackendOfflineAdmitConfig) { c.SnapshotMaxAgeSeconds = 0 },
		func(c *RouterBackendOfflineAdmitConfig) { c.SnapshotMaxAgeSeconds = 86401 },
		func(c *RouterBackendOfflineAdmitConfig) { c.MaxOpenHoldsPerAccount = 0 },
		func(c *RouterBackendOfflineAdmitConfig) { c.MaxOpenHoldsPerAccount = 10_001 },
		func(c *RouterBackendOfflineAdmitConfig) { c.MaxOpenHoldsTotal = 0 },
		func(c *RouterBackendOfflineAdmitConfig) { c.MaxOpenHoldsTotal = 1_000_001 },
		func(c *RouterBackendOfflineAdmitConfig) { c.MaxPromptTokensBound = 0 },
		func(c *RouterBackendOfflineAdmitConfig) { c.MaxPromptTokensBound = 10_000_001 },
		func(c *RouterBackendOfflineAdmitConfig) { c.RecoveryBatchLimit = -1 },
		func(c *RouterBackendOfflineAdmitConfig) { c.RecoveryBatchLimit = 100_001 },
		func(c *RouterBackendOfflineAdmitConfig) { c.RecoveryConcurrency = 33 },
		func(c *RouterBackendOfflineAdmitConfig) { c.RecoveryMaxPerSecond = 1001 },
	} {
		c := on
		bad(&c)
		if err := validateRouterBackendOfflineAdmit(c); err == nil {
			t.Fatalf("accepted %+v", c)
		}
	}
}
