package config

import (
	"strings"
	"testing"
)

func TestDefaultOmittedMaxOutputTokensConfig(t *testing.T) {
	if got := (RouterBackendConfig{}).EffectiveDefaultOmittedMaxOutputTokens(); got != 16384 {
		t.Fatalf("unset default = %d, want 16384", got)
	}
	if got := (RouterBackendConfig{DefaultOmittedMaxOutputTokens: 8192}).EffectiveDefaultOmittedMaxOutputTokens(); got != 8192 {
		t.Fatalf("configured default = %d, want 8192", got)
	}
	for _, tc := range []struct {
		v  int64
		ok bool
	}{{0, true}, {1, true}, {16384, true}, {ModelMaxOutputTokensCeiling, true}, {-1, false}, {ModelMaxOutputTokensCeiling + 1, false}} {
		rb := RouterBackendConfig{
			Enabled: true, BaseURL: "http://127.0.0.1:1", APIKey: "k", CacheKeySecret: "s", TimeoutSeconds: 10,
			MaxConcurrency: 4, PerModelConcurrency: 2, BreakerFailureThreshold: 3, BreakerCooldownSeconds: 30,
			Models:                        []RouterBackendModelConfig{{ID: "m", UpstreamID: "m", MaxOutputTokens: 1024, ContextWindow: 8192}},
			DefaultOmittedMaxOutputTokens: tc.v,
		}
		err := validateRouterBackendConfig(rb, "")
		if tc.ok && err != nil && strings.Contains(err.Error(), "default_omitted_max_output_tokens") {
			t.Fatalf("default_omitted_max_output_tokens=%d refused: %v", tc.v, err)
		}
		if !tc.ok && (err == nil || !strings.Contains(err.Error(), "default_omitted_max_output_tokens")) {
			t.Fatalf("default_omitted_max_output_tokens=%d: err=%v, want refusal", tc.v, err)
		}
	}
}
