// Package config loads and validates malibu-node YAML and environment configuration.
package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	// BackendLlamaServer routes inference to a local OpenAI-compatible llama-server instance.
	BackendLlamaServer = "llama-server"
	// BackendMLXUDS routes inference to a local Apple Silicon MLX Unix domain socket runtime.
	BackendMLXUDS = "mlx-uds"

	DefaultCoordinatorURL   = "https://coordinator.malibu.tech"
	DefaultLlamaServerURL   = "http://127.0.0.1:8080"
	DefaultMaxContextTokens = 32768
	DefaultMaxConcurrency   = 4
	DefaultHeartbeatSeconds = 5
	DefaultNvidiaSMIPath    = "nvidia-smi"
)

// GPUTelemetryConfig controls local GPU hardware telemetry detection.
type GPUTelemetryConfig struct {
	Enabled       bool   `yaml:"enabled"`
	NvidiaSMIPath string `yaml:"nvidia_smi_path"`
}

// Config is the runtime configuration for malibu-node.
type Config struct {
	CoordinatorURL     string             `yaml:"coordinator_url"`
	ProviderID         string             `yaml:"provider_id"`
	ProviderToken      string             `yaml:"provider_token"`
	CompatibilitySetID string             `yaml:"compatibility_set_id"`
	BinaryVersion      string             `yaml:"binary_version"`
	InviteCode         string             `yaml:"invite_code"`
	Backend           string             `yaml:"backend"`
	LlamaServerURL    string             `yaml:"llama_server_url"`
	MLXUDSPath        string             `yaml:"mlx_uds_path"`
	ModelID            string             `yaml:"model_id"`
	ModelHash          string             `yaml:"model_hash"`
	ModelHashAlgorithm string             `yaml:"model_hash_algorithm"`
	ModelParamsB       float64            `yaml:"model_params_b"`
	MaxContextTokens  int                `yaml:"max_context_tokens"`
	MaxConcurrency    int                `yaml:"max_concurrency"`
	HeartbeatInterval time.Duration      `yaml:"heartbeat_interval"`
	GPUTelemetry      GPUTelemetryConfig `yaml:"gpu_telemetry"`
}

// Default returns a Config populated with safe defaults.
func Default() Config {
	return Config{
		CoordinatorURL:    DefaultCoordinatorURL,
		Backend:           BackendLlamaServer,
		LlamaServerURL:    DefaultLlamaServerURL,
		MaxContextTokens:  DefaultMaxContextTokens,
		MaxConcurrency:    DefaultMaxConcurrency,
		HeartbeatInterval: DefaultHeartbeatSeconds * time.Second,
		GPUTelemetry: GPUTelemetryConfig{
			Enabled:       true,
			NvidiaSMIPath: DefaultNvidiaSMIPath,
		},
	}
}

// Load reads defaults, overlays an optional YAML file at path, applies
// MALIBU_* environment variable overrides, and validates the result.
func Load(path string) (Config, error) {
	cfg := Default()
	if strings.TrimSpace(path) != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return Config{}, fmt.Errorf("read config %s: %w", path, err)
		}
		if err := yaml.Unmarshal(raw, &cfg); err != nil {
			return Config{}, fmt.Errorf("parse config %s: %w", path, err)
		}
	}
	if err := applyEnv(&cfg, os.LookupEnv); err != nil {
		return Config{}, err
	}
	normalize(&cfg)
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// LoadWithEnv is identical to Load but accepts a custom env lookup function for testing.
func LoadWithEnv(path string, lookup func(string) (string, bool)) (Config, error) {
	cfg := Default()
	if strings.TrimSpace(path) != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return Config{}, fmt.Errorf("read config %s: %w", path, err)
		}
		if err := yaml.Unmarshal(raw, &cfg); err != nil {
			return Config{}, fmt.Errorf("parse config %s: %w", path, err)
		}
	}
	if err := applyEnv(&cfg, lookup); err != nil {
		return Config{}, err
	}
	normalize(&cfg)
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func applyEnv(cfg *Config, lookup func(string) (string, bool)) error {
	if v, ok := lookup("MALIBU_COORDINATOR_URL"); ok && strings.TrimSpace(v) != "" {
		cfg.CoordinatorURL = strings.TrimSpace(v)
	}
	if v, ok := lookup("MALIBU_PROVIDER_ID"); ok && strings.TrimSpace(v) != "" {
		cfg.ProviderID = strings.TrimSpace(v)
	}
	if v, ok := lookup("MALIBU_PROVIDER_TOKEN"); ok && strings.TrimSpace(v) != "" {
		cfg.ProviderToken = strings.TrimSpace(v)
	}
	if v, ok := lookup("MALIBU_COMPATIBILITY_SET_ID"); ok && strings.TrimSpace(v) != "" {
		cfg.CompatibilitySetID = strings.TrimSpace(v)
	}
	if v, ok := lookup("MALIBU_BINARY_VERSION"); ok && strings.TrimSpace(v) != "" {
		cfg.BinaryVersion = strings.TrimSpace(v)
	}
	if v, ok := lookup("MALIBU_INVITE_CODE"); ok && strings.TrimSpace(v) != "" {
		cfg.InviteCode = strings.TrimSpace(v)
	}
	if v, ok := lookup("MALIBU_BACKEND"); ok && strings.TrimSpace(v) != "" {
		cfg.Backend = strings.TrimSpace(v)
	}
	if v, ok := lookup("MALIBU_LLAMA_SERVER_URL"); ok && strings.TrimSpace(v) != "" {
		cfg.LlamaServerURL = strings.TrimSpace(v)
	}
	if v, ok := lookup("MALIBU_MLX_UDS_PATH"); ok && strings.TrimSpace(v) != "" {
		cfg.MLXUDSPath = strings.TrimSpace(v)
	}
	if v, ok := lookup("MALIBU_MODEL_ID"); ok && strings.TrimSpace(v) != "" {
		cfg.ModelID = strings.TrimSpace(v)
	}
	if v, ok := lookup("MALIBU_MODEL_HASH"); ok && strings.TrimSpace(v) != "" {
		cfg.ModelHash = strings.TrimSpace(v)
	}
	if v, ok := lookup("MALIBU_MODEL_HASH_ALGORITHM"); ok && strings.TrimSpace(v) != "" {
		cfg.ModelHashAlgorithm = strings.TrimSpace(v)
	}
	if v, ok := lookup("MALIBU_MODEL_PARAMS_B"); ok && strings.TrimSpace(v) != "" {
		n, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			return fmt.Errorf("invalid MALIBU_MODEL_PARAMS_B %q: %w", v, err)
		}
		cfg.ModelParamsB = n
	}
	if v, ok := lookup("MALIBU_MAX_CONTEXT_TOKENS"); ok && strings.TrimSpace(v) != "" {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("invalid MALIBU_MAX_CONTEXT_TOKENS %q: %w", v, err)
		}
		cfg.MaxContextTokens = n
	}
	if v, ok := lookup("MALIBU_MAX_CONCURRENCY"); ok && strings.TrimSpace(v) != "" {
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("invalid MALIBU_MAX_CONCURRENCY %q: %w", v, err)
		}
		cfg.MaxConcurrency = n
	}
	if v, ok := lookup("MALIBU_HEARTBEAT_INTERVAL"); ok && strings.TrimSpace(v) != "" {
		d, err := time.ParseDuration(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("invalid MALIBU_HEARTBEAT_INTERVAL %q: %w", v, err)
		}
		cfg.HeartbeatInterval = d
	}
	if v, ok := lookup("MALIBU_GPU_TELEMETRY_ENABLED"); ok && strings.TrimSpace(v) != "" {
		b, err := strconv.ParseBool(strings.TrimSpace(v))
		if err != nil {
			return fmt.Errorf("invalid MALIBU_GPU_TELEMETRY_ENABLED %q: %w", v, err)
		}
		cfg.GPUTelemetry.Enabled = b
	}
	if v, ok := lookup("MALIBU_NVIDIA_SMI_PATH"); ok && strings.TrimSpace(v) != "" {
		cfg.GPUTelemetry.NvidiaSMIPath = strings.TrimSpace(v)
	}
	return nil
}

func normalize(cfg *Config) {
	cfg.CoordinatorURL = strings.TrimRight(strings.TrimSpace(cfg.CoordinatorURL), "/")
	cfg.ProviderID = strings.TrimSpace(cfg.ProviderID)
	cfg.ProviderToken = strings.TrimSpace(cfg.ProviderToken)
	cfg.CompatibilitySetID = strings.TrimSpace(cfg.CompatibilitySetID)
	cfg.BinaryVersion = strings.TrimSpace(cfg.BinaryVersion)
	cfg.InviteCode = strings.TrimSpace(cfg.InviteCode)
	cfg.Backend = strings.ToLower(strings.TrimSpace(cfg.Backend))
	cfg.LlamaServerURL = strings.TrimRight(strings.TrimSpace(cfg.LlamaServerURL), "/")
	cfg.MLXUDSPath = strings.TrimSpace(cfg.MLXUDSPath)
	cfg.ModelID = strings.TrimSpace(cfg.ModelID)
	cfg.ModelHash = strings.ToLower(strings.TrimSpace(cfg.ModelHash))
	cfg.ModelHashAlgorithm = strings.TrimSpace(cfg.ModelHashAlgorithm)
	if cfg.GPUTelemetry.NvidiaSMIPath == "" {
		cfg.GPUTelemetry.NvidiaSMIPath = DefaultNvidiaSMIPath
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = DefaultHeartbeatSeconds * time.Second
	}
}

// Validate checks that the configuration is coherent and safe.
func (c Config) Validate() error {
	if c.CoordinatorURL == "" {
		return errors.New("coordinator_url is required")
	}
	cu, err := url.Parse(c.CoordinatorURL)
	if err != nil || cu.Host == "" {
		return fmt.Errorf("invalid coordinator_url %q", c.CoordinatorURL)
	}
	switch cu.Scheme {
	case "https", "wss":
	case "http", "ws":
		if !isLoopbackHost(cu.Hostname()) {
			return fmt.Errorf("coordinator_url %q must use https/wss for non-loopback hosts", c.CoordinatorURL)
		}
	default:
		return fmt.Errorf("coordinator_url %q has unsupported scheme %q", c.CoordinatorURL, cu.Scheme)
	}

	if c.ProviderID != "" {
		if strings.Contains(c.ProviderID, "/") || containsControlChar(c.ProviderID) {
			return fmt.Errorf("invalid provider_id %q: must not contain '/' or control characters", c.ProviderID)
		}
	}

	switch c.Backend {
	case BackendLlamaServer:
		if c.LlamaServerURL == "" {
			return errors.New("llama_server_url is required when backend is llama-server")
		}
		lu, err := url.Parse(c.LlamaServerURL)
		if err != nil || lu.Host == "" || (lu.Scheme != "http" && lu.Scheme != "https") {
			return fmt.Errorf("invalid llama_server_url %q", c.LlamaServerURL)
		}
	case BackendMLXUDS:
		if c.MLXUDSPath == "" {
			return errors.New("mlx_uds_path is required when backend is mlx-uds")
		}
	default:
		return fmt.Errorf("unsupported backend %q (want %q or %q)", c.Backend, BackendLlamaServer, BackendMLXUDS)
	}

	if c.MaxConcurrency < 1 {
		return fmt.Errorf("max_concurrency must be >= 1, got %d", c.MaxConcurrency)
	}
	if c.MaxContextTokens < 1 {
		return fmt.Errorf("max_context_tokens must be >= 1, got %d", c.MaxContextTokens)
	}
	if c.ModelParamsB < 0 {
		return fmt.Errorf("model_params_b must be >= 0, got %v", c.ModelParamsB)
	}
	return nil
}

// RuntimeSource returns the coordinator runtime_source identifier for this backend.
func (c Config) RuntimeSource() string {
	switch c.Backend {
	case BackendMLXUDS:
		return "mlx_uds"
	default:
		return "llamacpp_loopback"
	}
}

// CoordinatorWSURL derives the WebSocket provider endpoint URL from CoordinatorURL.
func (c Config) CoordinatorWSURL() (string, error) {
	u, err := url.Parse(c.CoordinatorURL)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid coordinator_url %q", c.CoordinatorURL)
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	case "wss", "ws":
	default:
		return "", fmt.Errorf("unsupported coordinator_url scheme %q", u.Scheme)
	}
	u.Path = strings.TrimRight(u.Path, "/") + "/ws/provider"
	return u.String(), nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func containsControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}
