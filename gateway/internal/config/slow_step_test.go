package config

import (
	"strings"
	"testing"
)

func TestStorageSlowStepWarnDefaultAndValidation(t *testing.T) {
	cfg := Default()
	if cfg.Storage.SlowStepWarnMS != DefaultSlowStepWarnMS {
		t.Fatalf("default = %d, want %d", cfg.Storage.SlowStepWarnMS, DefaultSlowStepWarnMS)
	}
	for _, tc := range []struct {
		ms int
		ok bool
	}{{0, true}, {500, true}, {MaxSlowStepWarnMS, true}, {-1, false}, {MaxSlowStepWarnMS + 1, false}} {
		c := Default()
		c.Storage.SlowStepWarnMS = tc.ms
		err := c.Validate()
		bad := err != nil && strings.Contains(err.Error(), "slow_step_warn_ms")
		if bad == tc.ok {
			t.Fatalf("slow_step_warn_ms=%d: err = %v, want ok=%v", tc.ms, err, tc.ok)
		}
	}
}
