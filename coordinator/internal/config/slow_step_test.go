package config

import (
	"strings"
	"testing"
)

func TestSlowStepWarnDefaultAndValidation(t *testing.T) {
	cfg := validTestConfig()
	if cfg.Billing.SlowStepWarnMS != 500 {
		t.Fatalf("default slow_step_warn_ms = %d, want 500", cfg.Billing.SlowStepWarnMS)
	}
	for _, ok := range []int{0, 1, MaxSlowStepWarnMS} {
		cfg := validTestConfig()
		cfg.Billing.SlowStepWarnMS = ok
		if err := cfg.Validate(); err != nil {
			t.Fatalf("%d rejected: %v", ok, err)
		}
	}
	for _, bad := range []int{-1, MaxSlowStepWarnMS + 1} {
		cfg := validTestConfig()
		cfg.Billing.SlowStepWarnMS = bad
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "slow_step_warn_ms") {
			t.Fatalf("%d: err=%v", bad, err)
		}
	}
}
