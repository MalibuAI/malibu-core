package config

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestRoutedLateAdmitDefaultsAndValidation(t *testing.T) {
	cfg := validTestConfig()
	if got := cfg.RoutedBilling.LateAdmit; got.Enabled || got.MaxCredits != 1_000_000 {
		t.Fatalf("late admit defaults = %+v (want off, $1 cap)", got)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("defaults: %v", err)
	}
	for _, bad := range []int64{0, -1, maxRoutedLateAdmitMaxCredits + 1} {
		c := validTestConfig()
		c.RoutedBilling.LateAdmit.MaxCredits = bad
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "routed_billing.late_admit.max_credits") {
			t.Fatalf("max_credits=%d: %v", bad, err)
		}
	}
	c := DefaultRoutedBillingConfig()
	if err := yaml.Unmarshal([]byte("late_admit:\n  enabled: true\n"), &c); err != nil {
		t.Fatal(err)
	}
	if !c.LateAdmit.Enabled || c.LateAdmit.MaxCredits != DefaultRoutedLateAdmitMaxCredits {
		t.Fatalf("partial yaml keeps the default cap: %+v", c.LateAdmit)
	}
}
