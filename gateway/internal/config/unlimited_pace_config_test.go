package config

import (
	"strings"
	"testing"
)

func TestUnlimitedPaceMaxWaitConfigValidation(t *testing.T) {
	for _, tc := range []struct {
		secs int
		ok   bool
	}{{0, true}, {210, true}, {MaxUnlimitedPaceMaxWaitSeconds, true}, {-1, false}, {MaxUnlimitedPaceMaxWaitSeconds + 1, false}, {300, false}} {
		rb := RouterBackendConfig{
			Enabled: true, BaseURL: "http://127.0.0.1:1", APIKey: "k", CacheKeySecret: "s", TimeoutSeconds: 10,
			MaxConcurrency: 4, PerModelConcurrency: 2, BreakerFailureThreshold: 3, BreakerCooldownSeconds: 30,
			Models:                      []RouterBackendModelConfig{{ID: "m", UpstreamID: "m", MaxOutputTokens: 1024, ContextWindow: 8192}},
			UnlimitedPaceMaxWaitSeconds: tc.secs,
		}
		err := validateRouterBackendConfig(rb, "")
		if tc.ok && err != nil && strings.Contains(err.Error(), "unlimited_pace_max_wait_s") {
			t.Fatalf("unlimited_pace_max_wait_s=%d refused: %v", tc.secs, err)
		}
		if !tc.ok && (err == nil || !strings.Contains(err.Error(), "unlimited_pace_max_wait_s")) {
			t.Fatalf("unlimited_pace_max_wait_s=%d: err=%v, want refusal", tc.secs, err)
		}
	}
}
