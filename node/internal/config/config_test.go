package config

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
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

func TestParseAndLoadOrGenerateEd25519KeyFormats(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	pemBytes, err := MarshalEd25519PrivateKeyPEM(priv)
	if err != nil {
		t.Fatalf("MarshalEd25519PrivateKeyPEM: %v", err)
	}
	seed := priv.Seed()
	formats := map[string]string{
		"pkcs8_pem":   string(pemBytes),
		"hex_64":      hex.EncodeToString(priv),
		"hex_seed_0x": "0x" + hex.EncodeToString(seed),
		"base64_64":   base64.StdEncoding.EncodeToString(priv),
		"base64_seed": base64.RawStdEncoding.EncodeToString(seed),
	}
	for name, enc := range formats {
		t.Run(name, func(t *testing.T) {
			parsed, err := ParseEd25519PrivateKey(enc)
			if err != nil {
				t.Fatalf("ParseEd25519PrivateKey(%s): %v", name, err)
			}
			if !bytes.Equal(parsed.Public().(ed25519.PublicKey), pub) {
				t.Fatalf("parsed public key mismatch for %s", name)
			}
		})
	}

	keyFile := filepath.Join(t.TempDir(), "keys", "receipt.pem")
	generatedKey, generated, err := LoadOrGenerateEd25519Key("", keyFile)
	if err != nil {
		t.Fatalf("LoadOrGenerateEd25519Key(create): %v", err)
	}
	if !generated {
		t.Fatalf("generated = false on first call, want true")
	}
	info, err := os.Stat(keyFile)
	if err != nil {
		t.Fatalf("stat generated key file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode = %v, want 0600", info.Mode().Perm())
	}
	reloaded, generatedAgain, err := LoadOrGenerateEd25519Key("", keyFile)
	if err != nil {
		t.Fatalf("LoadOrGenerateEd25519Key(reload): %v", err)
	}
	if generatedAgain {
		t.Fatalf("generatedAgain = true on existing key file, want false")
	}
	if !bytes.Equal(reloaded, generatedKey) {
		t.Fatalf("reloaded key differs from generated key")
	}
}

func TestConfigKeyAndCatalogValidation(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	cfgPath := filepath.Join(t.TempDir(), "node.yaml")
	yamlBody := `
coordinator_url: https://coordinator.malibu.tech
model_id: qwen2.5-32b-instruct-q4
model_hash: aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
receipt_key: ` + hex.EncodeToString(priv) + `
catalog_release_id: rel-1
catalog_policy_version: pol-1
catalog_candidate_sha256: bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb
catalog_signer_key_id: signer-1
catalog_row_identity: cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc
`
	if err := os.WriteFile(cfgPath, []byte(yamlBody), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := LoadWithEnv(cfgPath, func(k string) (string, bool) { return "", false })
	if err != nil {
		t.Fatalf("LoadWithEnv(): %v", err)
	}
	if cfg.ModelHashAlgorithm != "macprovider.gguf-file.v1" {
		t.Fatalf("ModelHashAlgorithm = %q, want macprovider.gguf-file.v1", cfg.ModelHashAlgorithm)
	}
	if _, _, _, _, _, ok := cfg.CatalogEnvelope(); !ok {
		t.Fatalf("CatalogEnvelope() ok = false, want true")
	}

	partial := Default()
	partial.CatalogReleaseID = "rel-1"
	if err := partial.Validate(); err == nil {
		t.Fatalf("Validate() succeeded with partial catalog envelope, want error")
	}
}

func TestZDRConfinementConfig(t *testing.T) {
	cfg, err := LoadWithEnv("", func(k string) (string, bool) {
		switch k {
		case "MALIBU_ZDR_CONFINEMENT":
			return "true", true
		case "MALIBU_ZDR_REQUIRE_LANDLOCK":
			return "true", true
		case "MALIBU_LLAMA_SERVER_URL":
			return "http://127.0.0.1:8080", true
		default:
			return "", false
		}
	})
	if err != nil {
		t.Fatalf("LoadWithEnv(loopback + zdr): %v", err)
	}
	if !cfg.ZDRConfinement.Enabled || !cfg.ZDRConfinement.RequireLandlock {
		t.Fatalf("expected ZDR confinement and require_landlock enabled, got %+v", cfg.ZDRConfinement)
	}

	_, err = LoadWithEnv("", func(k string) (string, bool) {
		switch k {
		case "MALIBU_ZDR_CONFINEMENT":
			return "true", true
		case "MALIBU_LLAMA_SERVER_URL":
			return "http://192.0.2.10:8080", true
		default:
			return "", false
		}
	})
	if err == nil {
		t.Fatalf("expected non-loopback llama_server_url to fail validation when zdr_confinement is enabled")
	}
}
