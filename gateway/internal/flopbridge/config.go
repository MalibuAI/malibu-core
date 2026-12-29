package flopbridge

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/augstar/macprovider-gateway/internal/config"
	"gopkg.in/yaml.v3"
)

const (
	// DefaultListenAddr binds strictly to loopback by default so Gateway
	// routes to the local FLOP bridge over trusted host networking.
	DefaultListenAddr = "127.0.0.1:8790"
	// DefaultNetwork targets FLOP testnet until mainnet inference pools open.
	DefaultNetwork = "testnet"
	// DefaultPickerURL points to the public TensorMesh FLOP miner picker.
	DefaultPickerURL = "https://flop.tensornet.app/api/pick"
	// DefaultCatalogURL points to the public Firstset FLOP catalog snapshot.
	DefaultCatalogURL = "https://flop-catalog.firstset.xyz/v1/snapshot.json"
	// DefaultCatalogPickURL points to the public Firstset FLOP miner picker.
	DefaultCatalogPickURL = "https://flop-catalog.firstset.xyz/v1/pick"
	// DefaultFlopMeshMinersURL points to the public FLOPMesh live fleet API.
	DefaultFlopMeshMinersURL = "https://flopmesh.com/api/miners"
	// DefaultFlopMeshNetworkMapURL points to the public FLOPMesh Sybil/network-map API.
	DefaultFlopMeshNetworkMapURL = "https://flopmesh.com/api/network-map"
	// DefaultOfferIndexerURL points to the public FLOP testnet mailbox offer indexer.
	DefaultOfferIndexerURL = "https://mailbox.testnet.flop.network"
	// FlopBridgeUserAgent is sent on outbound discovery HTTP requests to avoid WAF blocks.
	FlopBridgeUserAgent = "malibu-flop-bridge/1.0"
	// DefaultRPCURL points to the public FLOP testnet Substrate WSS endpoint.
	DefaultRPCURL = "wss://testnet.flop.network"
)

var tenPow18 = new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)

// Config configures the OpenAI-compatible FLOP Network upstream bridge.
type Config struct {
	Listen                 string              `yaml:"listen"`
	APIKey                 string              `yaml:"api_key"`
	Network                string              `yaml:"network"`
	RPCURL                 string              `yaml:"rpc_url"`
	BridgeProofSecret      string              `yaml:"bridge_proof_secret"`
	BridgeProofSecretEnv   string              `yaml:"bridge_proof_secret_env"`
	RoutingWeightsURL      string              `yaml:"routing_weights_url"`
	RoutingWeightsToken    string              `yaml:"routing_weights_token"`
	RoutingWeightsTokenEnv string              `yaml:"routing_weights_token_env"`
	Wallet                 WalletConfig        `yaml:"wallet"`
	Picker                 PickerConfig        `yaml:"picker"`
	Catalog                CatalogConfig       `yaml:"catalog"`
	FlopMesh               FlopMeshConfig      `yaml:"flopmesh"`
	StaticMiners           []StaticMinerConfig `yaml:"static_miners"`
	ExcludedMiners         []string            `yaml:"excluded_miners"`
	ExcludedMinersFile     string              `yaml:"excluded_miners_file"`
	Session                SessionConfig       `yaml:"session"`
	Models                 []ModelConfig       `yaml:"models"`
	Runner                 RunnerConfig        `yaml:"runner"`

	BridgeTelemetryURL      string `yaml:"bridge_telemetry_url"`
	BridgeTelemetryToken    string `yaml:"bridge_telemetry_token"`
	BridgeTelemetryTokenEnv string `yaml:"bridge_telemetry_token_env"`
}

// WalletConfig identifies the buyer Substrate keypair used to fund FLOP
// compute channels. Credentials must come from env: refs or protected files.
type WalletConfig struct {
	URI              string `yaml:"uri"`
	KeystorePath     string `yaml:"keystore_path"`
	KeystorePassword string `yaml:"keystore_password"`
	ExpectedAddress  string `yaml:"expected_address"`
}

// PickerConfig configures TensorMesh smart miner selection.
type PickerConfig struct {
	Enabled        *bool  `yaml:"enabled"`
	URL            string `yaml:"url"`
	TimeoutSeconds int    `yaml:"timeout_s"`
}

// IsEnabled returns whether TensorMesh picker lookups are enabled.
func (p PickerConfig) IsEnabled() bool {
	return p.Enabled == nil || *p.Enabled
}

// CatalogConfig configures Firstset pick and snapshot catalog discovery and filtering.
type CatalogConfig struct {
	Enabled           *bool  `yaml:"enabled"`
	URL               string `yaml:"url"`
	PickURL           string `yaml:"pick_url"`
	CacheTTLSeconds   int    `yaml:"cache_ttl_s"`
	TimeoutSeconds    int    `yaml:"timeout_s"`
	MinSettled        int    `yaml:"min_settled"`
	RequireZeroSlash  *bool  `yaml:"require_zero_slashes"`
	MaxOfferProbeRank int    `yaml:"max_offer_probes"`
}

// IsEnabled returns whether catalog snapshot discovery is enabled.
func (c CatalogConfig) IsEnabled() bool {
	return c.Enabled == nil || *c.Enabled
}

// MustHaveZeroSlashes returns whether slashed miners are excluded.
func (c CatalogConfig) MustHaveZeroSlashes() bool {
	return c.RequireZeroSlash == nil || *c.RequireZeroSlash
}

// FlopMeshConfig configures FLOPMesh live fleet discovery and pubkey-only
// Sybil/closed-loop exclusion via network-map. Enabled by default when the
// flopmesh section is omitted (matching picker and catalog); set enabled: false
// to opt out. When a custom miners_url is set, network_map_url is not
// defaulted automatically so custom deployments opt into Sybil fetching
// explicitly (mirroring catalog.url / catalog.pick_url).
type FlopMeshConfig struct {
	Enabled           *bool  `yaml:"enabled"`
	MinersURL         string `yaml:"miners_url"`
	NetworkMapURL     string `yaml:"network_map_url"`
	CacheTTLSeconds   int    `yaml:"cache_ttl_s"`
	NetworkMapTTLSecs int    `yaml:"network_map_ttl_s"`
	TimeoutSeconds    int    `yaml:"timeout_s"`
	MaxOfferProbeRank int    `yaml:"max_offer_probes"`
}

// IsEnabled returns whether FLOPMesh fleet discovery and network-map Sybil filtering are enabled.
func (f FlopMeshConfig) IsEnabled() bool {
	return f.Enabled == nil || *f.Enabled
}

// StaticMinerConfig defines a manual fallback miner entry.
type StaticMinerConfig struct {
	Miner    string   `yaml:"miner"`
	Endpoint string   `yaml:"endpoint"`
	Models   []string `yaml:"models"`
}

// SessionConfig bounds channel escrow, fee spike protection, wallet balance
// safety floors, per-request token limits, queue depth, and retries.
type SessionConfig struct {
	Via                   string     `yaml:"via"`
	EscrowFLOP            float64    `yaml:"escrow_flop"`
	MaxEscrowFLOP         float64    `yaml:"max_escrow_flop"`
	BalanceFloorFLOP      float64    `yaml:"balance_floor_flop"`
	MaxFeeMultiplier      float64    `yaml:"max_fee_multiplier"`
	MaxTokens             int        `yaml:"max_tokens"`
	TimeoutSeconds        int        `yaml:"timeout_s"`
	OfferProbeTimeoutSecs int        `yaml:"offer_probe_timeout_s"`
	OfferIndexerURL       string     `yaml:"offer_indexer_url"`
	BadMinerTTLSeconds    int        `yaml:"bad_miner_ttl_s"`
	MaxAttempts           int        `yaml:"max_attempts"`
	MaxQueueDepth         int        `yaml:"max_queue_depth"`
	Pool                  PoolConfig `yaml:"pool"`
}

// PoolConfig configures opt-in persistent LongSession channel reuse via pool_worker.mjs.
// In production with pool.enabled: true, set journal_dir to a persistent owner-only
// directory (the default os.TempDir() fallback may be wiped across reboots).
type PoolConfig struct {
	Enabled                bool     `yaml:"enabled"`
	ScriptPath             string   `yaml:"script_path"`
	JournalDir             string   `yaml:"journal_dir"`
	IndexerURL             string   `yaml:"indexer_url"`
	WindowSeconds          int      `yaml:"window_seconds"`
	MinOfferWindowSeconds  int      `yaml:"min_offer_window_seconds"`
	MaxLockSeconds         int      `yaml:"max_lock_seconds"`
	MaxChannelFLOP         float64  `yaml:"max_channel_flop"`
	BudgetFLOP             float64  `yaml:"budget_flop"`
	IdleTTLSeconds         int      `yaml:"idle_ttl_s"`
	MaxTurnsPerSession     int      `yaml:"max_turns_per_session"`
	MaxSessions            int      `yaml:"max_sessions"`
	MaxConcurrency         int      `yaml:"max_concurrency"`
	PrewarmModels          []string `yaml:"prewarm_models"`
	PrewarmIntervalSeconds int      `yaml:"prewarm_interval_s"`
	PrewarmMaxOpensPerHour int      `yaml:"prewarm_max_opens_per_hour"`
}

// ModelConfig exposes an OpenAI model ID mapped to a canonical FLOP model ID.
type ModelConfig struct {
	ID         string `yaml:"id"`
	UpstreamID string `yaml:"upstream_id"`
	MaxTokens  int    `yaml:"max_tokens"`
}

// RunnerConfig configures execution of the direct-session worker subprocess.
type RunnerConfig struct {
	NodeBinary          string `yaml:"node_binary"`
	ScriptPath          string `yaml:"script_path"`
	AllowLoopbackMiners bool   `yaml:"allow_loopback_miners"`
}

// DefaultConfig returns a secure baseline configuration using public FLOP
// testnet endpoints and no embedded credentials.
func DefaultConfig() Config {
	boolTrue := true
	boolTrue2 := true
	boolTrue3 := true
	boolTrue4 := true
	return Config{
		Listen:  DefaultListenAddr,
		Network: DefaultNetwork,
		RPCURL:  DefaultRPCURL,
		Picker: PickerConfig{
			Enabled:        &boolTrue,
			URL:            DefaultPickerURL,
			TimeoutSeconds: 8,
		},
		Catalog: CatalogConfig{
			Enabled:           &boolTrue2,
			URL:               DefaultCatalogURL,
			PickURL:           DefaultCatalogPickURL,
			CacheTTLSeconds:   60,
			TimeoutSeconds:    10,
			MinSettled:        3,
			RequireZeroSlash:  &boolTrue3,
			MaxOfferProbeRank: 6,
		},
		FlopMesh: FlopMeshConfig{
			Enabled:           &boolTrue4,
			MinersURL:         DefaultFlopMeshMinersURL,
			NetworkMapURL:     DefaultFlopMeshNetworkMapURL,
			CacheTTLSeconds:   60,
			NetworkMapTTLSecs: 600,
			TimeoutSeconds:    10,
			MaxOfferProbeRank: 6,
		},
		Session: SessionConfig{
			Via:                   "auto",
			EscrowFLOP:            5.0,
			MaxEscrowFLOP:         10.0,
			BalanceFloorFLOP:      50.0,
			MaxFeeMultiplier:      1.5,
			MaxTokens:             2048,
			TimeoutSeconds:        360,
			OfferProbeTimeoutSecs: 4,
			BadMinerTTLSeconds:    3600,
			MaxAttempts:           2,
			MaxQueueDepth:         8,
			Pool: PoolConfig{
				Enabled:                false,
				JournalDir:             filepath.Join(os.TempDir(), "flop-bridge-journal"),
				WindowSeconds:          1800,
				MinOfferWindowSeconds:  600,
				MaxLockSeconds:         14400,
				MaxChannelFLOP:         10.0,
				BudgetFLOP:             500.0,
				IdleTTLSeconds:         900,
				MaxTurnsPerSession:     20,
				MaxSessions:            3,
				MaxConcurrency:         3,
				PrewarmIntervalSeconds: 60,
				PrewarmMaxOpensPerHour: 4,
			},
		},
		Models: []ModelConfig{
			{ID: "Qwen/Qwen3-14B", UpstreamID: "qwen/qwen3-14b", MaxTokens: 4096},
			{ID: "Qwen/Qwen3-8B", UpstreamID: "qwen/qwen3-8b", MaxTokens: 4096},
			{ID: "Qwen/Qwen3-32B-FP8", UpstreamID: "qwen/qwen3-32b-fp8", MaxTokens: 4096},
		},
		Runner: RunnerConfig{
			NodeBinary: "node",
		},
	}
}

// LoadConfig reads a YAML config file strictly (rejecting unknown keys),
// resolves env: references, fills missing defaults, and validates all fields.
func LoadConfig(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read flop-bridge config: %w", err)
	}
	cfg := DefaultConfig()
	// Reset slice defaults when file declares models explicitly, and detect
	// omitted/null/zero session.max_queue_depth or session.pool.max_concurrency
	// so ApplyDefaults derives pool-aware defaults without breaking legacy YAML.
	var probe struct {
		Models  []ModelConfig `yaml:"models"`
		Session struct {
			MaxQueueDepth *int `yaml:"max_queue_depth"`
			Pool          struct {
				MaxConcurrency *int `yaml:"max_concurrency"`
			} `yaml:"pool"`
		} `yaml:"session"`
	}
	if err := yaml.Unmarshal(data, &probe); err != nil {
		return Config{}, fmt.Errorf("parse flop-bridge config: %w", err)
	}
	if len(probe.Models) > 0 {
		cfg.Models = nil
	}
	if probe.Session.MaxQueueDepth == nil {
		cfg.Session.MaxQueueDepth = 0
	}
	if probe.Session.Pool.MaxConcurrency == nil {
		cfg.Session.Pool.MaxConcurrency = 0
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("decode flop-bridge config: %w", err)
	}
	if err := cfg.ResolveEnv(); err != nil {
		return Config{}, err
	}
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// ResolveEnv resolves any "env:VAR_NAME" secret fields from process env.
func (c *Config) ResolveEnv() error {
	var err error
	if c.APIKey, err = resolveEnvValue("api_key", c.APIKey); err != nil {
		return err
	}
	if c.Wallet.URI, err = resolveEnvValue("wallet.uri", c.Wallet.URI); err != nil {
		return err
	}
	if c.Wallet.KeystorePassword, err = resolveEnvValue("wallet.keystore_password", c.Wallet.KeystorePassword); err != nil {
		return err
	}
	if c.BridgeProofSecret, err = resolveSecretWithOptionalEnv("bridge_proof_secret", "bridge_proof_secret_env", c.BridgeProofSecret, c.BridgeProofSecretEnv); err != nil {
		return err
	}
	if c.BridgeTelemetryURL, err = resolveEnvValue("bridge_telemetry_url", c.BridgeTelemetryURL); err != nil {
		return err
	}
	if c.BridgeTelemetryToken, err = resolveSecretWithOptionalEnv("bridge_telemetry_token", "bridge_telemetry_token_env", c.BridgeTelemetryToken, c.BridgeTelemetryTokenEnv); err != nil {
		return err
	}
	if c.RoutingWeightsToken, err = resolveSecretWithOptionalEnv("routing_weights_token", "routing_weights_token_env", c.RoutingWeightsToken, c.RoutingWeightsTokenEnv); err != nil {
		return err
	}
	return nil
}

func resolveSecretWithOptionalEnv(field, envField, raw, envName string) (string, error) {
	trimmedRaw := strings.TrimSpace(raw)
	trimmedEnv := strings.TrimSpace(envName)
	if trimmedRaw != "" && trimmedEnv != "" {
		return "", fmt.Errorf("specify only one of %s or %s", field, envField)
	}
	if trimmedEnv != "" {
		val, ok := os.LookupEnv(trimmedEnv)
		if !ok || strings.TrimSpace(val) == "" {
			return "", fmt.Errorf("%s: env var %s is unset or empty", envField, trimmedEnv)
		}
		return val, nil
	}
	return resolveEnvValue(field, raw)
}

func resolveEnvValue(field, raw string) (string, error) {
	if !strings.HasPrefix(raw, "env:") {
		return raw, nil
	}
	name := strings.TrimSpace(strings.TrimPrefix(raw, "env:"))
	if name == "" {
		return "", fmt.Errorf("%s: empty env variable name", field)
	}
	val, ok := os.LookupEnv(name)
	if !ok || strings.TrimSpace(val) == "" {
		return "", fmt.Errorf("%s: env var %s is unset or empty", field, name)
	}
	return val, nil
}

// ApplyDefaults populates omitted optional configuration values cleanly.
func (c *Config) ApplyDefaults() {
	def := DefaultConfig()
	if strings.TrimSpace(c.Listen) == "" {
		c.Listen = def.Listen
	}
	if strings.TrimSpace(c.Network) == "" {
		c.Network = def.Network
	}
	if strings.TrimSpace(c.RPCURL) == "" {
		switch strings.ToLower(strings.TrimSpace(c.Network)) {
		case "local":
			c.RPCURL = "ws://127.0.0.1:9944"
		default:
			c.RPCURL = def.RPCURL
		}
	}
	if strings.TrimSpace(c.Picker.URL) == "" {
		c.Picker.URL = def.Picker.URL
	}
	if c.Picker.TimeoutSeconds == 0 {
		c.Picker.TimeoutSeconds = def.Picker.TimeoutSeconds
	}
	if strings.TrimSpace(c.Catalog.URL) == "" {
		c.Catalog.URL = def.Catalog.URL
		if strings.TrimSpace(c.Catalog.PickURL) == "" {
			c.Catalog.PickURL = def.Catalog.PickURL
		}
	}
	if c.Catalog.CacheTTLSeconds == 0 {
		c.Catalog.CacheTTLSeconds = def.Catalog.CacheTTLSeconds
	}
	if c.Catalog.TimeoutSeconds == 0 {
		c.Catalog.TimeoutSeconds = def.Catalog.TimeoutSeconds
	}
	if c.Catalog.MinSettled == 0 {
		c.Catalog.MinSettled = def.Catalog.MinSettled
	}
	if c.Catalog.MaxOfferProbeRank == 0 {
		c.Catalog.MaxOfferProbeRank = def.Catalog.MaxOfferProbeRank
	}
	if strings.TrimSpace(c.FlopMesh.MinersURL) == "" {
		c.FlopMesh.MinersURL = def.FlopMesh.MinersURL
		if strings.TrimSpace(c.FlopMesh.NetworkMapURL) == "" {
			c.FlopMesh.NetworkMapURL = def.FlopMesh.NetworkMapURL
		}
	}
	if c.FlopMesh.CacheTTLSeconds == 0 {
		c.FlopMesh.CacheTTLSeconds = def.FlopMesh.CacheTTLSeconds
	}
	if c.FlopMesh.NetworkMapTTLSecs == 0 {
		c.FlopMesh.NetworkMapTTLSecs = def.FlopMesh.NetworkMapTTLSecs
	}
	if c.FlopMesh.TimeoutSeconds == 0 {
		c.FlopMesh.TimeoutSeconds = def.FlopMesh.TimeoutSeconds
	}
	if c.FlopMesh.MaxOfferProbeRank == 0 {
		c.FlopMesh.MaxOfferProbeRank = def.FlopMesh.MaxOfferProbeRank
	}
	if strings.TrimSpace(c.Session.Via) == "" {
		c.Session.Via = def.Session.Via
	}
	if c.Session.EscrowFLOP == 0 {
		c.Session.EscrowFLOP = def.Session.EscrowFLOP
	}
	if c.Session.MaxEscrowFLOP == 0 {
		c.Session.MaxEscrowFLOP = math.Max(def.Session.MaxEscrowFLOP, c.Session.EscrowFLOP)
	}
	if c.Session.MaxFeeMultiplier == 0 {
		c.Session.MaxFeeMultiplier = def.Session.MaxFeeMultiplier
	}
	if c.Session.MaxTokens == 0 {
		c.Session.MaxTokens = def.Session.MaxTokens
	}
	if c.Session.TimeoutSeconds == 0 {
		c.Session.TimeoutSeconds = def.Session.TimeoutSeconds
	}
	if c.Session.OfferProbeTimeoutSecs == 0 {
		c.Session.OfferProbeTimeoutSecs = def.Session.OfferProbeTimeoutSecs
	}
	if strings.TrimSpace(c.Session.OfferIndexerURL) == "" && strings.EqualFold(strings.TrimSpace(c.Network), "testnet") {
		c.Session.OfferIndexerURL = DefaultOfferIndexerURL
	}
	if c.Session.BadMinerTTLSeconds == 0 {
		c.Session.BadMinerTTLSeconds = def.Session.BadMinerTTLSeconds
	}
	if c.Session.MaxAttempts == 0 {
		c.Session.MaxAttempts = def.Session.MaxAttempts
	}
	maxQueueUnset := c.Session.MaxQueueDepth == 0
	if maxQueueUnset {
		c.Session.MaxQueueDepth = def.Session.MaxQueueDepth
	}
	if strings.TrimSpace(c.Session.Pool.JournalDir) == "" {
		c.Session.Pool.JournalDir = def.Session.Pool.JournalDir
	}
	if c.Session.Pool.WindowSeconds == 0 {
		c.Session.Pool.WindowSeconds = def.Session.Pool.WindowSeconds
	}
	if c.Session.Pool.MinOfferWindowSeconds == 0 {
		c.Session.Pool.MinOfferWindowSeconds = def.Session.Pool.MinOfferWindowSeconds
	}
	if c.Session.Pool.MaxLockSeconds == 0 {
		c.Session.Pool.MaxLockSeconds = def.Session.Pool.MaxLockSeconds
	}
	if c.Session.Pool.MaxChannelFLOP == 0 {
		c.Session.Pool.MaxChannelFLOP = math.Max(10.0, c.Session.EscrowFLOP)
	}
	if c.Session.Pool.BudgetFLOP == 0 {
		c.Session.Pool.BudgetFLOP = math.Max(def.Session.Pool.BudgetFLOP, c.Session.Pool.MaxChannelFLOP)
	}
	if c.Session.Pool.IdleTTLSeconds == 0 {
		c.Session.Pool.IdleTTLSeconds = def.Session.Pool.IdleTTLSeconds
	}
	if c.Session.Pool.MaxTurnsPerSession == 0 {
		c.Session.Pool.MaxTurnsPerSession = def.Session.Pool.MaxTurnsPerSession
	}
	if c.Session.Pool.MaxSessions == 0 {
		c.Session.Pool.MaxSessions = def.Session.Pool.MaxSessions
	}
	if c.Session.Pool.MaxConcurrency == 0 {
		c.Session.Pool.MaxConcurrency = c.Session.Pool.MaxSessions
		if !maxQueueUnset && c.Session.MaxQueueDepth > 0 && c.Session.Pool.MaxConcurrency > c.Session.MaxQueueDepth {
			c.Session.Pool.MaxConcurrency = c.Session.MaxQueueDepth
		}
	}
	if maxQueueUnset && c.Session.Pool.Enabled && c.Session.MaxQueueDepth < c.Session.Pool.MaxConcurrency {
		c.Session.MaxQueueDepth = c.Session.Pool.MaxConcurrency
	}
	if c.Session.Pool.PrewarmIntervalSeconds == 0 {
		c.Session.Pool.PrewarmIntervalSeconds = def.Session.Pool.PrewarmIntervalSeconds
	}
	if c.Session.Pool.PrewarmMaxOpensPerHour == 0 {
		c.Session.Pool.PrewarmMaxOpensPerHour = def.Session.Pool.PrewarmMaxOpensPerHour
	}
	if len(c.Models) == 0 {
		c.Models = append([]ModelConfig(nil), def.Models...)
	}
	if strings.TrimSpace(c.Runner.NodeBinary) == "" {
		c.Runner.NodeBinary = def.Runner.NodeBinary
	}
}

// Validate checks every field fail-closed and loads excluded SS58 pubkeys.
func (c Config) Validate() error {
	if strings.TrimSpace(c.APIKey) == "" {
		return errors.New("api_key is required")
	}
	host, port, err := net.SplitHostPort(strings.TrimSpace(c.Listen))
	if err != nil || port == "" || host == "" {
		return fmt.Errorf("listen must be host:port, got %q", c.Listen)
	}
	if _, err := strconv.Atoi(port); err != nil {
		return fmt.Errorf("listen port must be numeric: %w", err)
	}
	switch strings.ToLower(strings.TrimSpace(c.Network)) {
	case "testnet", "mainnet", "devnet", "local":
	default:
		return fmt.Errorf("unsupported network %q", c.Network)
	}
	if _, err := ValidateWSURL(c.RPCURL, c.Runner.AllowLoopbackMiners); err != nil {
		return fmt.Errorf("rpc_url: %w", err)
	}
	if rawWeightsURL := strings.TrimSpace(c.RoutingWeightsURL); rawWeightsURL != "" {
		allowLoopback := c.Runner.AllowLoopbackMiners || isLoopbackEndpointURL(rawWeightsURL)
		if _, err := ValidateEndpointURL(rawWeightsURL, allowLoopback); err != nil {
			return fmt.Errorf("routing_weights_url: %w", err)
		}
	}
	if u := strings.TrimSpace(c.BridgeTelemetryURL); u != "" {
		if _, err := ValidateEndpointURL(u, c.Runner.AllowLoopbackMiners || isLoopbackEndpointURL(u)); err != nil {
			return fmt.Errorf("bridge_telemetry_url: %w", err)
		}
		if strings.TrimSpace(c.BridgeProofSecret) == "" {
			return errors.New("bridge_proof_secret is required when bridge_telemetry_url is configured")
		}
	}
	if err := c.validateWallet(); err != nil {
		return err
	}
	if err := c.validateDiscovery(); err != nil {
		return err
	}
	if _, err := c.ExcludedPubkeys(); err != nil {
		return err
	}
	if err := c.validateSession(); err != nil {
		return err
	}
	if len(c.Models) == 0 {
		return errors.New("models must contain at least one model")
	}
	seenModels := make(map[string]struct{}, len(c.Models))
	for i, m := range c.Models {
		id := strings.TrimSpace(m.ID)
		up := strings.TrimSpace(m.UpstreamID)
		if id == "" || up == "" {
			return fmt.Errorf("models[%d] requires non-empty id and upstream_id", i)
		}
		key := config.NormalizeModelKey(id)
		if _, dup := seenModels[key]; dup {
			return fmt.Errorf("duplicate normalized model key for %q", id)
		}
		seenModels[key] = struct{}{}
		if m.MaxTokens < 0 || m.MaxTokens > 32768 {
			return fmt.Errorf("models[%d].max_tokens must be between 0 and 32768", i)
		}
	}
	return nil
}

func (c Config) validateWallet() error {
	hasURI := strings.TrimSpace(c.Wallet.URI) != ""
	hasKeystore := strings.TrimSpace(c.Wallet.KeystorePath) != ""
	if !hasURI && !hasKeystore {
		return errors.New("wallet.uri or wallet.keystore_path is required")
	}
	if hasURI && hasKeystore {
		return errors.New("specify only one of wallet.uri or wallet.keystore_path")
	}
	if hasKeystore && strings.TrimSpace(c.Wallet.KeystorePassword) == "" {
		return errors.New("wallet.keystore_password is required when wallet.keystore_path is set")
	}
	if addr := strings.TrimSpace(c.Wallet.ExpectedAddress); addr != "" {
		if _, _, err := DecodeSS58(addr); err != nil {
			return fmt.Errorf("wallet.expected_address: %w", err)
		}
	}
	return nil
}

func (c Config) validateDiscovery() error {
	if c.Picker.IsEnabled() {
		if _, err := ValidateEndpointURL(c.Picker.URL, c.Runner.AllowLoopbackMiners); err != nil {
			return fmt.Errorf("picker.url: %w", err)
		}
		if c.Picker.TimeoutSeconds <= 0 || c.Picker.TimeoutSeconds > 60 {
			return errors.New("picker.timeout_s must be between 1 and 60")
		}
	}
	if c.Catalog.IsEnabled() {
		if _, err := ValidateEndpointURL(c.Catalog.URL, c.Runner.AllowLoopbackMiners); err != nil {
			return fmt.Errorf("catalog.url: %w", err)
		}
		if strings.TrimSpace(c.Catalog.PickURL) != "" {
			if _, err := ValidateEndpointURL(c.Catalog.PickURL, c.Runner.AllowLoopbackMiners); err != nil {
				return fmt.Errorf("catalog.pick_url: %w", err)
			}
		}
		if c.Catalog.CacheTTLSeconds < 0 || c.Catalog.CacheTTLSeconds > 3600 {
			return errors.New("catalog.cache_ttl_s must be between 0 and 3600")
		}
		if c.Catalog.TimeoutSeconds <= 0 || c.Catalog.TimeoutSeconds > 60 {
			return errors.New("catalog.timeout_s must be between 1 and 60")
		}
		if c.Catalog.MinSettled < 0 {
			return errors.New("catalog.min_settled must be non-negative")
		}
		if c.Catalog.MaxOfferProbeRank < 1 || c.Catalog.MaxOfferProbeRank > 25 {
			return errors.New("catalog.max_offer_probes must be between 1 and 25")
		}
	}
	if c.FlopMesh.IsEnabled() {
		if _, err := ValidateEndpointURL(c.FlopMesh.MinersURL, c.Runner.AllowLoopbackMiners); err != nil {
			return fmt.Errorf("flopmesh.miners_url: %w", err)
		}
		if strings.TrimSpace(c.FlopMesh.NetworkMapURL) != "" {
			if _, err := ValidateEndpointURL(c.FlopMesh.NetworkMapURL, c.Runner.AllowLoopbackMiners); err != nil {
				return fmt.Errorf("flopmesh.network_map_url: %w", err)
			}
		}
		if c.FlopMesh.CacheTTLSeconds < 0 || c.FlopMesh.CacheTTLSeconds > 3600 {
			return errors.New("flopmesh.cache_ttl_s must be between 0 and 3600")
		}
		if c.FlopMesh.NetworkMapTTLSecs < 0 || c.FlopMesh.NetworkMapTTLSecs > 86400 {
			return errors.New("flopmesh.network_map_ttl_s must be between 0 and 86400")
		}
		if c.FlopMesh.TimeoutSeconds <= 0 || c.FlopMesh.TimeoutSeconds > 60 {
			return errors.New("flopmesh.timeout_s must be between 1 and 60")
		}
		if c.FlopMesh.MaxOfferProbeRank < 1 || c.FlopMesh.MaxOfferProbeRank > 25 {
			return errors.New("flopmesh.max_offer_probes must be between 1 and 25")
		}
	}
	if !c.Picker.IsEnabled() && !c.Catalog.IsEnabled() && !c.FlopMesh.IsEnabled() && len(c.StaticMiners) == 0 {
		return errors.New("enable picker, catalog, flopmesh, or static_miners")
	}
	for i, sm := range c.StaticMiners {
		if _, _, err := DecodeSS58(sm.Miner); err != nil {
			return fmt.Errorf("static_miners[%d].miner: %w", i, err)
		}
		if _, err := ValidateEndpointURL(sm.Endpoint, c.Runner.AllowLoopbackMiners); err != nil {
			return fmt.Errorf("static_miners[%d].endpoint: %w", i, err)
		}
	}
	return nil
}

func (c Config) validateSession() error {
	switch strings.ToLower(strings.TrimSpace(c.Session.Via)) {
	case "auto", "force", "offer":
	default:
		return fmt.Errorf("session.via must be auto, force, or offer, got %q", c.Session.Via)
	}
	if math.IsNaN(c.Session.EscrowFLOP) || c.Session.EscrowFLOP <= 0 {
		return errors.New("session.escrow_flop must be positive")
	}
	if math.IsNaN(c.Session.MaxEscrowFLOP) || c.Session.MaxEscrowFLOP < c.Session.EscrowFLOP {
		return errors.New("session.max_escrow_flop must be >= session.escrow_flop")
	}
	if math.IsNaN(c.Session.BalanceFloorFLOP) || c.Session.BalanceFloorFLOP < 0 {
		return errors.New("session.balance_floor_flop must be >= 0")
	}
	if math.IsNaN(c.Session.MaxFeeMultiplier) || c.Session.MaxFeeMultiplier < 1.0 {
		return errors.New("session.max_fee_multiplier must be >= 1.0")
	}
	if c.Session.MaxTokens <= 0 || c.Session.MaxTokens > 32768 {
		return errors.New("session.max_tokens must be between 1 and 32768")
	}
	if c.Session.TimeoutSeconds <= 0 || c.Session.TimeoutSeconds > 600 {
		return errors.New("session.timeout_s must be between 1 and 600")
	}
	if c.Session.OfferProbeTimeoutSecs <= 0 || c.Session.OfferProbeTimeoutSecs > 30 {
		return errors.New("session.offer_probe_timeout_s must be between 1 and 30")
	}
	if rawOfferIndexerURL := strings.TrimSpace(c.Session.OfferIndexerURL); rawOfferIndexerURL != "" {
		if _, err := ValidateEndpointURL(rawOfferIndexerURL, c.Runner.AllowLoopbackMiners); err != nil {
			return fmt.Errorf("session.offer_indexer_url: %w", err)
		}
	}
	if c.Session.BadMinerTTLSeconds < 0 || c.Session.BadMinerTTLSeconds > 86400 {
		return errors.New("session.bad_miner_ttl_s must be between 0 and 86400")
	}
	if c.Session.MaxAttempts < 1 || c.Session.MaxAttempts > 5 {
		return errors.New("session.max_attempts must be between 1 and 5")
	}
	if c.Session.MaxQueueDepth < 1 || c.Session.MaxQueueDepth > 128 {
		return errors.New("session.max_queue_depth must be between 1 and 128")
	}
	if !c.Session.Pool.Enabled && len(c.Session.Pool.PrewarmModels) > 0 {
		return errors.New("session.pool.prewarm_models requires session.pool.enabled: true")
	}
	if c.Session.Pool.Enabled {
		p := c.Session.Pool
		if rawIndexerURL := strings.TrimSpace(p.IndexerURL); rawIndexerURL != "" {
			if _, err := ValidateEndpointURL(rawIndexerURL, c.Runner.AllowLoopbackMiners); err != nil {
				return fmt.Errorf("session.pool.indexer_url: %w", err)
			}
		}
		if p.WindowSeconds <= 0 || p.WindowSeconds > 86400 {
			return errors.New("session.pool.window_seconds must be between 1 and 86400")
		}
		if p.MinOfferWindowSeconds <= 0 || p.MinOfferWindowSeconds > p.WindowSeconds {
			return errors.New("session.pool.min_offer_window_seconds must be between 1 and session.pool.window_seconds")
		}
		if p.MinOfferWindowSeconds <= c.Session.TimeoutSeconds {
			return errors.New("session.pool.min_offer_window_seconds must exceed session.timeout_s")
		}
		if p.MaxLockSeconds < p.WindowSeconds || p.MaxLockSeconds > 86400 {
			return errors.New("session.pool.max_lock_seconds must be between session.pool.window_seconds and 86400")
		}
		if math.IsNaN(p.MaxChannelFLOP) || math.IsInf(p.MaxChannelFLOP, 0) || p.MaxChannelFLOP < c.Session.EscrowFLOP {
			return errors.New("session.pool.max_channel_flop must be >= session.escrow_flop")
		}
		if math.IsNaN(p.BudgetFLOP) || math.IsInf(p.BudgetFLOP, 0) || p.BudgetFLOP < p.MaxChannelFLOP {
			return errors.New("session.pool.budget_flop must be >= session.pool.max_channel_flop")
		}
		if p.IdleTTLSeconds <= 0 || p.IdleTTLSeconds > 86400 {
			return errors.New("session.pool.idle_ttl_s must be between 1 and 86400")
		}
		if p.MaxTurnsPerSession < 1 || p.MaxTurnsPerSession > 1000 {
			return errors.New("session.pool.max_turns_per_session must be between 1 and 1000")
		}
		if p.MaxSessions < 1 || p.MaxSessions > 32 {
			return errors.New("session.pool.max_sessions must be between 1 and 32")
		}
		if p.MaxConcurrency < 1 || p.MaxConcurrency > p.MaxSessions {
			return errors.New("session.pool.max_concurrency must be between 1 and session.pool.max_sessions")
		}
		if c.Session.MaxQueueDepth < p.MaxConcurrency {
			return errors.New("session.max_queue_depth must be >= session.pool.max_concurrency")
		}
		if len(p.PrewarmModels) > 0 {
			for i, raw := range p.PrewarmModels {
				if strings.TrimSpace(raw) == "" {
					return fmt.Errorf("session.pool.prewarm_models[%d] must be non-empty", i)
				}
				if _, ok := c.ResolveModel(raw); !ok {
					return fmt.Errorf("session.pool.prewarm_models[%d] references unknown model %q", i, raw)
				}
			}
			if p.PrewarmIntervalSeconds < 15 || p.PrewarmIntervalSeconds > 3600 {
				return errors.New("session.pool.prewarm_interval_s must be between 15 and 3600")
			}
			if p.PrewarmMaxOpensPerHour < 1 || p.PrewarmMaxOpensPerHour > 30 {
				return errors.New("session.pool.prewarm_max_opens_per_hour must be between 1 and 30")
			}
		}
	}
	return nil
}

// ExcludedPubkeys decodes all excluded SS58 addresses (inline and from file)
// into a canonical 32-byte public-key lookup table so matches hold across any
// Substrate SS58 prefix encoding.
func (c Config) ExcludedPubkeys() (map[[32]byte]struct{}, error) {
	out := make(map[[32]byte]struct{})
	for i, raw := range c.ExcludedMiners {
		_, pub, err := DecodeSS58(raw)
		if err != nil {
			return nil, fmt.Errorf("excluded_miners[%d]: %w", i, err)
		}
		out[pub] = struct{}{}
	}
	if path := strings.TrimSpace(c.ExcludedMinersFile); path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read excluded_miners_file: %w", err)
		}
		parsed, err := ParsePubkeyList(string(raw))
		if err != nil {
			return nil, fmt.Errorf("excluded_miners_file: %w", err)
		}
		for pub := range parsed {
			out[pub] = struct{}{}
		}
	}
	return out, nil
}

// ResolveModel finds the configured model mapping matching either an exact
// ID/upstream ID or canonical NormalizeModelKey alias.
func (c Config) ResolveModel(requested string) (ModelConfig, bool) {
	req := strings.TrimSpace(requested)
	if req == "" {
		return ModelConfig{}, false
	}
	for _, m := range c.Models {
		if strings.EqualFold(req, m.ID) || strings.EqualFold(req, m.UpstreamID) {
			return m, true
		}
	}
	reqKey := config.NormalizeModelKey(req)
	if reqKey == "" {
		return ModelConfig{}, false
	}
	for _, m := range c.Models {
		if config.NormalizeModelKey(m.ID) == reqKey || config.NormalizeModelKey(m.UpstreamID) == reqKey {
			return m, true
		}
	}
	return ModelConfig{}, false
}

// FlopDecimalToWei converts a decimal FLOP amount cleanly into base 10^-18 units
// without float64 integer overflow.
func FlopDecimalToWei(flop float64) (*big.Int, error) {
	if math.IsNaN(flop) || math.IsInf(flop, 0) || flop < 0 {
		return nil, fmt.Errorf("invalid FLOP amount %v", flop)
	}
	s := strconv.FormatFloat(flop, 'f', 6, 64)
	return ParseDecimalWei(s)
}

// ParseDecimalWei parses a non-negative decimal FLOP string into 1e18 base units.
func ParseDecimalWei(raw string) (*big.Int, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("empty decimal FLOP amount")
	}
	if strings.HasPrefix(s, "-") {
		return nil, fmt.Errorf("negative FLOP amount %q", s)
	}
	wholePart := s
	fracPart := ""
	if dot := strings.IndexByte(s, '.'); dot >= 0 {
		wholePart = s[:dot]
		fracPart = s[dot+1:]
	}
	if wholePart == "" {
		wholePart = "0"
	}
	if len(fracPart) > 18 {
		fracPart = fracPart[:18]
	}
	fracPart += strings.Repeat("0", 18-len(fracPart))
	combined := wholePart + fracPart
	out, ok := new(big.Int).SetString(combined, 10)
	if !ok || out.Sign() < 0 {
		return nil, fmt.Errorf("invalid decimal FLOP amount %q", s)
	}
	return out, nil
}

// ParseWeiString parses a base-unit (10^-18 FLOP) integer string as found in
// Firstset catalog `minEscrow` and miner `/session/offer` payloads.
func ParseWeiString(raw string) (*big.Int, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, errors.New("empty wei string")
	}
	out, ok := new(big.Int).SetString(s, 10)
	if !ok || out.Sign() < 0 {
		return nil, fmt.Errorf("invalid wei string %q", s)
	}
	return out, nil
}

// WeiToFLOPFloat converts 1e18 base units back into a float64 FLOP figure for
// passing numeric escrow hints to the direct session runner.
func WeiToFLOPFloat(wei *big.Int) float64 {
	if wei == nil || wei.Sign() <= 0 {
		return 0
	}
	r := new(big.Rat).SetFrac(wei, tenPow18)
	f, _ := r.Float64()
	return f
}
