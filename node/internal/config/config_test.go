package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDefaultConfigIsValid(t *testing.T) {
	cfg := Default()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Default().Validate() = %v, want nil", err)
	}
	if cfg.Backend != BackendLlamaServer {
		t.Fatalf("Backend = %q, want %q", cfg.Backend, BackendLlamaServer)
	}
	if cfg.RuntimeSource() != "llamacpp_loopback" {
		t.Fatalf("RuntimeSource() = %q, want llamacpp_loopback", cfg.RuntimeSource())
	}
	wsURL, err := cfg.CoordinatorWSURL()
	if err != nil {
		t.Fatalf("CoordinatorWSURL() error = %v", err)
	}
	if wsURL != "wss://coordinator.malibu.tech/ws/provider" {
		t.Fatalf("CoordinatorWSURL() = %q", wsURL)
	}
}

func TestLoadYAMLAndEnvOverrides(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "node.yaml")
	yamlBody := `
coordinator_url: https://coordinator.malibu.tech
provider_id: prov-nvidia-01
provider_token: yaml-token
invite_code: GENESIS-2026
backend: llama-server
llama_server_url: http://127.0.0.1:9090/
model_id: qwen2.5-32b-instruct-q4
model_params_b: 32.5
max_context_tokens: 65536
max_concurrency: 8
heartbeat_interval: 10s
gpu_telemetry:
  enabled: true
  nvidia_smi_path: /usr/bin/nvidia-smi
`
	if err := os.WriteFile(cfgPath, []byte(yamlBody), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	env := map[string]string{
		"MALIBU_PROVIDER_TOKEN":  "env-token-override",
		"MALIBU_MAX_CONCURRENCY": "6",
	}
	cfg, err := LoadWithEnv(cfgPath, func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	})
	if err != nil {
		t.Fatalf("LoadWithEnv() error = %v", err)
	}
	if cfg.ProviderToken != "env-token-override" {
		t.Fatalf("ProviderToken = %q, want env-token-override", cfg.ProviderToken)
	}
	if cfg.MaxConcurrency != 6 {
		t.Fatalf("MaxConcurrency = %d, want 6", cfg.MaxConcurrency)
	}
	if cfg.LlamaServerURL != "http://127.0.0.1:9090" {
		t.Fatalf("LlamaServerURL = %q, want trimmed URL", cfg.LlamaServerURL)
	}
	if cfg.InviteCode != "GENESIS-2026" {
		t.Fatalf("InviteCode = %q, want GENESIS-2026", cfg.InviteCode)
	}
	if cfg.HeartbeatInterval != 10*time.Second {
		t.Fatalf("HeartbeatInterval = %s, want 10s", cfg.HeartbeatInterval)
	}
	if cfg.GPUTelemetry.NvidiaSMIPath != "/usr/bin/nvidia-smi" {
		t.Fatalf("NvidiaSMIPath = %q", cfg.GPUTelemetry.NvidiaSMIPath)
	}
}

func TestValidateRejectsInvalidConfigs(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
	}{
		{
			name:   "non-loopback http coordinator",
			mutate: func(c *Config) { c.CoordinatorURL = "http://coordinator.example.com" },
		},
		{
			name:   "unsupported backend",
			mutate: func(c *Config) { c.Backend = "ollama" },
		},
		{
			name: "mlx-uds without socket path",
			mutate: func(c *Config) {
				c.Backend = BackendMLXUDS
				c.MLXUDSPath = ""
			},
		},
		{
			name:   "zero concurrency",
			mutate: func(c *Config) { c.MaxConcurrency = 0 },
		},
		{
			name:   "provider_id with slash",
			mutate: func(c *Config) { c.ProviderID = "bad/id" },
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Default()
			tc.mutate(&cfg)
			if err := cfg.Validate(); err == nil {
				t.Fatalf("Validate() succeeded for %s, want error", tc.name)
			}
		})
	}
}

func TestLoopbackCoordinatorHTTPAllowed(t *testing.T) {
	cfg := Default()
	cfg.CoordinatorURL = "http://127.0.0.1:8443"
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() = %v, want nil for loopback", err)
	}
	wsURL, err := cfg.CoordinatorWSURL()
	if err != nil {
		t.Fatalf("CoordinatorWSURL() = %v", err)
	}
	if wsURL != "ws://127.0.0.1:8443/ws/provider" {
		t.Fatalf("CoordinatorWSURL() = %q", wsURL)
	}
}
