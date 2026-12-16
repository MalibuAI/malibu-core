package config_test

import (
	"strings"
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

func seamValidatableConfig() config.Config {
	cfg := config.Default()
	cfg.Auth.OperatorKey = "test-operator-key"
	cfg.Auth.GatewayServiceToken = "test-gateway-service-token"
	return cfg
}

// The ceiling default must be a real number, not the Go zero value — a 0
// default would ship the clamp disabled and silently reproduce issue #764.
func TestDefaultMaxConcurrencyCeilingIsSet(t *testing.T) {
	if got := config.Default().Pool.MaxConcurrencyCeiling; got != 32 {
		t.Fatalf("Default().Pool.MaxConcurrencyCeiling = %d, want 32", got)
	}
}

func TestValidateMaxConcurrencyCeiling(t *testing.T) {
	cfg := seamValidatableConfig()
	cfg.Pool.MaxConcurrencyCeiling = -1
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "pool.max_concurrency_ceiling") {
		t.Fatalf("Validate() = %v, want a max_concurrency_ceiling error", err)
	}

	// 0 is the documented escape hatch back to pre-#764 behavior.
	cfg.Pool.MaxConcurrencyCeiling = 0
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() with ceiling 0 = %v, want nil (0 disables the clamp)", err)
	}

	cfg.Pool.MaxConcurrencyCeiling = 16
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() with ceiling 16 = %v, want nil", err)
	}
}

func TestMaxConcurrencyCeilingByRuntimeDefaultsAndValidation(t *testing.T) {
	def := config.Default().Pool
	if got := def.EffectiveMaxConcurrencyCeiling(""); got != 32 {
		t.Fatalf("default runtime ceiling = %d, want 32", got)
	}
	if got := def.EffectiveMaxConcurrencyCeiling("mlx_cache"); got != 32 {
		t.Fatalf("mlx_cache ceiling = %d, want 32", got)
	}
	if got := def.EffectiveMaxConcurrencyCeiling("vllm_loopback"); got != 128 {
		t.Fatalf("vllm_loopback ceiling = %d, want 128", got)
	}
	if got := def.EffectiveMaxConcurrencyCeiling("SGLANG_LOOPBACK"); got != 128 {
		t.Fatalf("SGLANG_LOOPBACK ceiling = %d, want 128", got)
	}

	cfg := seamValidatableConfig()
	cfg.Pool.MaxConcurrencyCeilingByRuntime = map[string]int{"vllm_loopback": -1}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "max_concurrency_ceiling_by_runtime") {
		t.Fatalf("Validate() negative runtime ceiling = %v, want error", err)
	}

	cfg = seamValidatableConfig()
	cfg.Pool.MaxConcurrencyCeilingByRuntime = map[string]int{"  ": 64}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "keys must be non-empty") {
		t.Fatalf("Validate() blank runtime key = %v, want error", err)
	}

	cfg = seamValidatableConfig()
	cfg.Pool.MaxConcurrencyCeilingByRuntime = map[string]int{"vllm_loopback": 64, "VLLM_LOOPBACK": 128}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "duplicate runtime key") {
		t.Fatalf("Validate() duplicate runtime key = %v, want error", err)
	}

	cfg = seamValidatableConfig()
	cfg.Pool.MaxConcurrencyCeilingByRuntime = map[string]int{"vllm_loopback": 0, "sglang_loopback": 256}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() valid runtime ceilings = %v, want nil", err)
	}
}

// Issue #765 dormancy: the quarantine must be off by default and must not be
// configurable without the drift evaluator that produces its verdict.
func TestQuarantineMissingBenchmarkDefaultsOffAndRequiresDriftEnabled(t *testing.T) {
	if config.Default().ProofOfWeights.TelemetryDrift.QuarantineMissingBenchmark {
		t.Fatal("telemetry_drift.quarantine_missing_benchmark must default to false")
	}
	if config.Default().ProofOfWeights.TelemetryDrift.Enabled {
		t.Fatal("telemetry_drift.enabled must default to false")
	}

	cfg := seamValidatableConfig()
	cfg.ProofOfWeights.TelemetryDrift.QuarantineMissingBenchmark = true
	err := cfg.Validate()
	if err == nil || !strings.Contains(err.Error(), "quarantine_missing_benchmark requires telemetry_drift.enabled") {
		t.Fatalf("Validate() = %v, want the quarantine/enabled coupling error", err)
	}
}
