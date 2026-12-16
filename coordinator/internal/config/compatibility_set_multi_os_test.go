package config_test

import (
	"strings"
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

const (
	appleTargetID = "MalibuAI/malibu-apple:v1.8.50@aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	linuxVLLMSet  = "MalibuAI/malibu-cuda:v0.2.0@bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	linuxVLLMRev  = "MalibuAI/malibu-cuda:v0.1.9@cccccccccccccccccccccccccccccccccccccccc"
	linuxAliasSet = "MalibuAI/malibu-nvidia:v0.1.8@dddddddddddddddddddddddddddddddddddddddd"
)

func multiOSValidConfig() config.Config {
	cfg := config.Default()
	cfg.Auth.OperatorKey = "test-operator-key-0123456789abcdef"
	cfg.Auth.GatewayServiceToken = "test-gateway-token-0123456789abcdef"
	cfg.Coordinator.CompatibilitySetsByRuntimeTarget = map[string]config.RuntimeTargetCompatibilitySetConfig{
		"darwin/arm64/mlx": {
			TargetID:              appleTargetID,
			RequiredBinaryVersion: "1.8.40",
			LatestBinaryVersion:   "1.8.50",
		},
		"linux/amd64/vllm": {
			TargetID:              linuxVLLMSet,
			RevokedIDs:            []string{linuxVLLMRev, linuxAliasSet},
			AcceptedRepositories:  []string{"MalibuAI/malibu-nvidia"},
			RequiredBinaryVersion: "0.2.0",
			LatestBinaryVersion:   "0.2.0",
		},
	}
	return cfg
}

func TestRuntimeTargetKeyAndFamilyParsing(t *testing.T) {
	t.Parallel()
	if osName, arch, fam, ok := config.ParseRuntimeTargetKey("linux/amd64/vllm"); !ok || osName != "linux" || arch != "amd64" || fam != "vllm" {
		t.Fatalf("ParseRuntimeTargetKey(linux/amd64/vllm) = (%q,%q,%q,%v)", osName, arch, fam, ok)
	}
	for _, bad := range []string{"", "linux/amd64", "Linux/amd64/vllm", "linux/x86_64/vllm", "linux/amd64/cuda", " linux/amd64/vllm"} {
		if _, _, _, ok := config.ParseRuntimeTargetKey(bad); ok {
			t.Fatalf("ParseRuntimeTargetKey(%q) unexpectedly succeeded", bad)
		}
	}
	for src, want := range map[string]string{
		"":                  "mlx",
		"mlx_cache":         "mlx",
		"llamacpp_loopback": "llamacpp",
		"vllm_loopback":     "vllm",
		"sglang_loopback":   "sglang",
	} {
		if got, ok := config.RuntimeFamilyFromSource(src); !ok || got != want {
			t.Fatalf("RuntimeFamilyFromSource(%q) = (%q, %v), want (%q, true)", src, got, ok, want)
		}
	}
	if _, ok := config.RuntimeFamilyFromSource("unknown_runtime"); ok {
		t.Fatal("unknown_runtime must fail closed")
	}
}

func TestMultiOSCompatibilitySetResolutionAndFailClosed(t *testing.T) {
	t.Parallel()
	cfg := multiOSValidConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() = %v, want nil", err)
	}

	// Linux vLLM resolves its own target policy, alias repo, and 0.2.0 floor.
	pol, reqVer, latestVer, code := cfg.Coordinator.ResolveCompatibilitySetForTarget("linux", "amd64", "vllm_loopback")
	if code != "" || pol.TargetID != linuxVLLMSet || reqVer != "0.2.0" || latestVer != "0.2.0" {
		t.Fatalf("linux/amd64/vllm = (%+v, %q, %q, %q)", pol, reqVer, latestVer, code)
	}
	if !pol.Accepts(linuxVLLMSet) || !pol.IsUpdateOnly(linuxVLLMRev) || !pol.IsUpdateOnly(linuxAliasSet) {
		t.Fatalf("linux policy verdict unexpected: accepts=%v rev=%v alias=%v", pol.Accepts(linuxVLLMSet), pol.IsUpdateOnly(linuxVLLMRev), pol.IsUpdateOnly(linuxAliasSet))
	}
	// Unlisted foreign repository is rejected even when accepted_repositories is configured.
	const foreignSet = "EvilOrg/fake-cuda:v0.2.0@eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	if got := pol.SessionRejectionCode(foreignSet); got != "compatibility_set_repository_mismatch" {
		t.Fatalf("foreign repo rejection = %q, want compatibility_set_repository_mismatch", got)
	}
	// Cross-target downgrade attempt: an Apple binary claiming linux/amd64/vllm
	// is rejected because the Linux target admits only MalibuAI/malibu-cuda (+ aliases).
	if got := pol.SessionRejectionCode(appleTargetID); got != "compatibility_set_repository_mismatch" {
		t.Fatalf("apple set against linux target = %q, want compatibility_set_repository_mismatch", got)
	}

	// Legacy Apple MLX provider omitting runtime_os/runtime_arch defaults to darwin/arm64/mlx.
	pol, reqVer, _, code = cfg.Coordinator.ResolveCompatibilitySetForTarget("", "", "mlx_cache")
	if code != "" || pol.TargetID != appleTargetID || reqVer != "1.8.40" {
		t.Fatalf("legacy apple mlx = (%+v, %q, %q)", pol, reqVer, code)
	}

	// Non-Apple runtime omitting OS/arch fails closed.
	if _, _, _, code := cfg.Coordinator.ResolveCompatibilitySetForTarget("", "", "vllm_loopback"); code != "runtime_target_required" {
		t.Fatalf("missing OS/arch on vllm = %q, want runtime_target_required", code)
	}

	// Unconfigured target fails closed.
	if _, _, _, code := cfg.Coordinator.ResolveCompatibilitySetForTarget("linux", "amd64", "sglang_loopback"); code != "compatibility_set_target_unsupported" {
		t.Fatalf("unconfigured sglang = %q, want compatibility_set_target_unsupported", code)
	}

	// Invalid OS/arch/runtime fails closed.
	if _, _, _, code := cfg.Coordinator.ResolveCompatibilitySetForTarget("solaris", "amd64", "vllm_loopback"); code != "runtime_target_invalid" {
		t.Fatalf("invalid OS = %q, want runtime_target_invalid", code)
	}
	if _, _, _, code := cfg.Coordinator.ResolveCompatibilitySetForTarget("linux", "", "vllm_loopback"); code != "runtime_target_invalid" {
		t.Fatalf("partial target = %q, want runtime_target_invalid", code)
	}
}

func TestMultiOSCompatibilitySetValidationRejectsBadConfigs(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		mutate func(*config.Config)
		substr string
	}{
		{
			name: "non-canonical key",
			mutate: func(c *config.Config) {
				c.Coordinator.CompatibilitySetsByRuntimeTarget["Linux/amd64/vllm"] = config.RuntimeTargetCompatibilitySetConfig{TargetID: linuxVLLMSet}
			},
			substr: "invalid runtime target key",
		},
		{
			name: "missing target_id",
			mutate: func(c *config.Config) {
				c.Coordinator.CompatibilitySetsByRuntimeTarget["linux/amd64/sglang"] = config.RuntimeTargetCompatibilitySetConfig{}
			},
			substr: "target_id: required",
		},
		{
			name: "invalid required_binary_version",
			mutate: func(c *config.Config) {
				e := c.Coordinator.CompatibilitySetsByRuntimeTarget["linux/amd64/vllm"]
				e.RequiredBinaryVersion = "not-semver"
				c.Coordinator.CompatibilitySetsByRuntimeTarget["linux/amd64/vllm"] = e
			},
			substr: "required_binary_version",
		},
		{
			name: "missing darwin/arm64/mlx and legacy compatibility_set",
			mutate: func(c *config.Config) {
				delete(c.Coordinator.CompatibilitySetsByRuntimeTarget, "darwin/arm64/mlx")
				c.Coordinator.CompatibilitySet = config.CompatibilitySetConfig{}
			},
			substr: "so legacy Apple MLX providers are not stranded",
		},
		{
			name: "required_binary_version exceeds target_id version",
			mutate: func(c *config.Config) {
				e := c.Coordinator.CompatibilitySetsByRuntimeTarget["linux/amd64/vllm"]
				e.RequiredBinaryVersion = "0.3.0"
				c.Coordinator.CompatibilitySetsByRuntimeTarget["linux/amd64/vllm"] = e
			},
			substr: "must not exceed target_id version",
		},
		{
			name: "latest_binary_version below required_binary_version",
			mutate: func(c *config.Config) {
				e := c.Coordinator.CompatibilitySetsByRuntimeTarget["linux/amd64/vllm"]
				e.RequiredBinaryVersion = "0.2.0"
				e.LatestBinaryVersion = "0.1.9"
				c.Coordinator.CompatibilitySetsByRuntimeTarget["linux/amd64/vllm"] = e
			},
			substr: "must be >= required_binary_version",
		},
		{
			name: "invalid accepted_repositories",
			mutate: func(c *config.Config) {
				e := c.Coordinator.CompatibilitySetsByRuntimeTarget["linux/amd64/vllm"]
				e.AcceptedRepositories = []string{"bad repo"}
				c.Coordinator.CompatibilitySetsByRuntimeTarget["linux/amd64/vllm"] = e
			},
			substr: "accepted_repositories",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := multiOSValidConfig()
			tc.mutate(&cfg)
			if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), tc.substr) {
				t.Fatalf("Validate() = %v, want substring %q", err, tc.substr)
			}
		})
	}
}
