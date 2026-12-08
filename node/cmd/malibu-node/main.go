// Command malibu-node is the unified Malibu provider daemon supporting Linux
// NVIDIA (llama-server) and future Apple Silicon (mlx-uds) backends with
// Season 1 Genesis Nodes telemetry.
package main

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/MalibuAI/malibu-core/node/internal/backend/llamaserver"
	"github.com/MalibuAI/malibu-core/node/internal/config"
	"github.com/MalibuAI/malibu-core/node/internal/confinement"
	"github.com/MalibuAI/malibu-core/node/internal/telemetry/nvidia"
	"github.com/MalibuAI/malibu-core/node/internal/ws"
)

var (
	// Version and Commit are overridden at build time via -ldflags -X.
	Version = "0.1.0-dev"
	Commit  = "unknown"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	globalFlags := flag.NewFlagSet("malibu-node", flag.ContinueOnError)
	globalFlags.SetOutput(stderr)
	var configPath string
	globalFlags.StringVar(&configPath, "config", "", "path to malibu-node YAML config file")
	globalFlags.Usage = func() {
		fmt.Fprintf(stderr, "Usage: malibu-node [--config <path>] <command> [flags]\n\n")
		fmt.Fprintf(stderr, "Commands:\n")
		fmt.Fprintf(stderr, "  serve     Start the provider daemon and connect to the coordinator\n")
		fmt.Fprintf(stderr, "  doctor    Inspect backend health, models, and NVIDIA Genesis telemetry\n")
		fmt.Fprintf(stderr, "  version   Print malibu-node version information\n")
	}

	if err := globalFlags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	rest := globalFlags.Args()
	if len(rest) == 0 {
		globalFlags.Usage()
		return 2
	}

	cmd := rest[0]
	cmdArgs := rest[1:]

	switch cmd {
	case "version":
		fmt.Fprintf(stdout, "malibu-node %s (%s)\n", Version, Commit)
		return 0
	case "doctor":
		return runDoctor(ctx, configPath, cmdArgs, stdout, stderr)
	case "serve":
		return runServe(ctx, configPath, cmdArgs, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n", cmd)
		globalFlags.Usage()
		return 2
	}
}

func runDoctor(ctx context.Context, globalConfigPath string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := globalConfigPath
	var asJSON bool
	fs.StringVar(&configPath, "config", globalConfigPath, "path to malibu-node YAML config file")
	fs.BoolVar(&asJSON, "json", false, "output diagnostic report as JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	cfg, err := config.Load(configPath)
	if err != nil {
		fmt.Fprintf(stderr, "config error: %v\n", err)
		return 1
	}

	type doctorReport struct {
		Version         string                   `json:"version"`
		Backend         string                   `json:"backend"`
		CoordinatorURL  string                   `json:"coordinator_url"`
		BackendURL      string                   `json:"backend_url,omitempty"`
		BackendHealthy  bool                     `json:"backend_healthy"`
		BackendStatus   string                   `json:"backend_status,omitempty"`
		BackendError    string                   `json:"backend_error,omitempty"`
		Models          []llamaserver.ModelInfo  `json:"models,omitempty"`
		Props           *llamaserver.ServerProps `json:"props,omitempty"`
		NvidiaTelemetry *nvidia.Telemetry        `json:"nvidia_telemetry,omitempty"`
		NvidiaError     string                   `json:"nvidia_error,omitempty"`
	}

	report := doctorReport{
		Version:        Version,
		Backend:        cfg.Backend,
		CoordinatorURL: cfg.CoordinatorURL,
		BackendURL:     cfg.LlamaServerURL,
	}

	if cfg.GPUTelemetry.Enabled {
		det := nvidia.NewDetector(nvidia.WithBinaryPath(cfg.GPUTelemetry.NvidiaSMIPath))
		tel, err := det.Detect(ctx)
		if err != nil {
			report.NvidiaError = err.Error()
		} else {
			report.NvidiaTelemetry = tel
		}
	}

	healthy := false
	switch cfg.Backend {
	case config.BackendLlamaServer:
		client, err := llamaserver.NewClient(cfg.LlamaServerURL)
		if err != nil {
			report.BackendError = err.Error()
		} else {
			hs, err := client.Health(ctx)
			if hs != nil {
				report.BackendHealthy = hs.OK
				report.BackendStatus = hs.Status
			}
			if err != nil {
				report.BackendError = err.Error()
			} else {
				healthy = hs != nil && hs.OK
			}
			if models, err := client.Models(ctx); err == nil {
				report.Models = models
			}
			if props, err := client.Props(ctx); err == nil {
				report.Props = props
			}
		}
	case config.BackendMLXUDS:
		report.BackendError = "mlx-uds backend is not yet implemented in this build"
	}

	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(report)
	} else {
		fmt.Fprintf(stdout, "malibu-node doctor (%s)\n", Version)
		fmt.Fprintf(stdout, "  coordinator: %s\n", report.CoordinatorURL)
		fmt.Fprintf(stdout, "  backend:     %s (%s)\n", report.Backend, report.BackendURL)
		if report.BackendHealthy {
			fmt.Fprintf(stdout, "  health:      OK (%s)\n", report.BackendStatus)
		} else {
			fmt.Fprintf(stdout, "  health:      UNHEALTHY (%s)\n", report.BackendError)
		}
		if len(report.Models) > 0 {
			ids := make([]string, 0, len(report.Models))
			for _, m := range report.Models {
				ids = append(ids, m.ID)
			}
			fmt.Fprintf(stdout, "  models:      %s\n", strings.Join(ids, ", "))
		}
		if report.Props != nil {
			fmt.Fprintf(stdout, "  slots/n_ctx: %d / %d\n", report.Props.TotalSlots, report.Props.ContextTokens)
		}
		if report.NvidiaTelemetry != nil {
			t := report.NvidiaTelemetry
			fmt.Fprintf(stdout, "  gpu:         %s (%d GB VRAM, count=%d, driver=%s, genesis_eligible=%v)\n",
				t.GPUModel, t.VRAMGB, t.GPUCount, t.DriverVersion, t.GenesisEligible)
		} else if report.NvidiaError != "" {
			fmt.Fprintf(stdout, "  gpu:         not detected (%s)\n", report.NvidiaError)
		}
	}

	if !healthy {
		return 1
	}
	return 0
}

func runServe(ctx context.Context, globalConfigPath string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := globalConfigPath
	var zdrConfinementFlag bool
	fs.StringVar(&configPath, "config", globalConfigPath, "path to malibu-node YAML config file")
	fs.BoolVar(&zdrConfinementFlag, "zdr-confinement", false, "enforce Tier 1 Confined ZDR OS sandboxing (Linux prctl + Landlock + loopback-only backend)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	logger := log.New(stderr, "malibu-node: ", log.LstdFlags)

	cfg, err := config.Load(configPath)
	if err != nil {
		logger.Printf("config error: %v", err)
		return 1
	}
	if zdrConfinementFlag {
		cfg.ZDRConfinement.Enabled = true
		cfg.ZDRConfinement.RequireLandlock = true
	}

	if cfg.Backend != config.BackendLlamaServer {
		logger.Printf("backend %q is not yet implemented in this build (use %q)", cfg.Backend, config.BackendLlamaServer)
		return 1
	}
	if cfg.ZDRConfinement.Enabled {
		if err := confinement.ValidateLoopbackEndpoint(cfg.LlamaServerURL); err != nil {
			logger.Printf("zdr confinement error: %v", err)
			return 1
		}
	}

	backendClient, err := llamaserver.NewClient(cfg.LlamaServerURL)
	if err != nil {
		logger.Printf("backend init error: %v", err)
		return 1
	}

	wsClientCfg, err := buildServeClientConfig(ctx, cfg, backendClient, logger)
	if err != nil {
		logger.Printf("serve init error: %v", err)
		return 1
	}

	wsClient, err := ws.NewClient(wsClientCfg, backendClient)
	if err != nil {
		logger.Printf("ws client init error: %v", err)
		return 1
	}

	if cfg.ZDRConfinement.Enabled {
		roPaths := cfg.ZDRConfinement.ReadOnlyPaths
		if len(roPaths) == 0 {
			for _, candidate := range []string{
				"/etc/ssl",
				"/etc/ca-certificates",
				"/usr/share/ca-certificates",
				"/etc/pki",
				"/etc/resolv.conf",
				"/run/systemd/resolve",
				"/etc/hosts",
				"/etc/nsswitch.conf",
				"/etc/localtime",
				"/etc/services",
				"/proc/meminfo",
			} {
				if _, statErr := os.Stat(candidate); statErr == nil {
					roPaths = append(roPaths, candidate)
				}
			}
		}
		if err := confinement.Enforce(confinement.Policy{
			Name:                 "malibu-node",
			ReadOnlyPaths:        roPaths,
			RequireLandlock:      cfg.ZDRConfinement.RequireLandlock,
			RequireOSConfinement: true,
		}); err != nil {
			logger.Printf("zdr confinement enforcement failed: %v", err)
			return 1
		}
		logger.Printf("Tier 1 Confined ZDR OS confinement active (require_landlock=%v)", cfg.ZDRConfinement.RequireLandlock)
	}

	fmt.Fprintf(stdout, "malibu-node %s serving model=%s backend=%s coordinator=%s\n",
		Version, wsClientCfg.Hello.ModelID, cfg.Backend, wsClientCfg.WSURL)
	if err := wsClient.RunWithReconnect(ctx); err != nil {
		logger.Printf("serve error: %v", err)
		return 1
	}
	return 0
}

func buildServeClientConfig(ctx context.Context, cfg config.Config, backendClient *llamaserver.Client, logger *log.Logger) (ws.ClientConfig, error) {
	if hs, err := backendClient.Health(ctx); err != nil {
		return ws.ClientConfig{}, fmt.Errorf("llama-server health check failed: %w", err)
	} else {
		logger.Printf("llama-server healthy (%s) at %s", hs.Status, cfg.LlamaServerURL)
	}

	modelID := cfg.ModelID
	modelParamsB := cfg.ModelParamsB
	if models, err := backendClient.Models(ctx); err == nil && len(models) > 0 {
		if modelID == "" {
			modelID = models[0].ID
		}
		if modelParamsB == 0 && models[0].Params > 0 {
			modelParamsB = models[0].Params / 1e9
		}
	}
	if modelID == "" {
		return ws.ClientConfig{}, errors.New("model_id is required (set in config or ensure llama-server /v1/models returns a model)")
	}

	maxCtx := cfg.MaxContextTokens
	maxConc := cfg.MaxConcurrency
	modelHash := cfg.ModelHash
	modelHashAlgorithm := cfg.ModelHashAlgorithm
	if props, err := backendClient.Props(ctx); err == nil {
		if props.ContextTokens > 0 && cfg.MaxContextTokens == config.DefaultMaxContextTokens {
			maxCtx = props.ContextTokens
		}
		if props.TotalSlots > 0 && props.TotalSlots < maxConc {
			maxConc = props.TotalSlots
		}
		if modelHash == "" && props.ModelPath != "" {
			if computed, hashErr := sha256FileHex(props.ModelPath); hashErr == nil {
				modelHash = computed
				if modelHashAlgorithm == "" {
					modelHashAlgorithm = "macprovider.gguf-file.v1"
				}
				logger.Printf("computed GGUF SHA-256 for %s: %s", props.ModelPath, modelHash)
			}
		}
	}
	if modelHash != "" && modelHashAlgorithm == "" {
		modelHashAlgorithm = "macprovider.gguf-file.v1"
	}

	receiptKey, generatedReceiptKey, err := config.LoadOrGenerateEd25519Key(cfg.ReceiptKey, cfg.ReceiptKeyFile)
	if err != nil {
		return ws.ClientConfig{}, fmt.Errorf("load receipt signing key: %w", err)
	}
	if generatedReceiptKey && cfg.ReceiptKeyFile == "" && cfg.ReceiptKey == "" {
		logger.Printf("no receipt_key or receipt_key_file configured; generated ephemeral Ed25519 signing key")
	}
	if keyID, err := ws.ReceiptKeyID(receiptKey.Public().(ed25519.PublicKey)); err == nil {
		logger.Printf("receipt signing key ready: %s", keyID)
	}

	identityKey := receiptKey
	if cfg.IdentityKey != "" || cfg.IdentityKeyFile != "" {
		identityKey, _, err = config.LoadOrGenerateEd25519Key(cfg.IdentityKey, cfg.IdentityKeyFile)
		if err != nil {
			return ws.ClientConfig{}, fmt.Errorf("load identity signing key: %w", err)
		}
	}

	var hwSummary *ws.HardwareSummary
	ramGB := systemRAMGB()
	if cfg.GPUTelemetry.Enabled {
		det := nvidia.NewDetector(nvidia.WithBinaryPath(cfg.GPUTelemetry.NvidiaSMIPath))
		if tel, err := det.Detect(ctx); err == nil {
			logger.Printf("detected NVIDIA GPU: %s (%d GB VRAM, driver=%s, genesis_eligible=%v)",
				tel.GPUModel, tel.VRAMGB, tel.DriverVersion, tel.GenesisEligible)
			hwSummary = &ws.HardwareSummary{
				Chip:           tel.ChipSummary,
				HardwareVendor: tel.HardwareVendor,
				GPUModel:       tel.GPUModel,
				VRAMGB:         tel.VRAMGB,
				GPUCount:       tel.GPUCount,
				DriverVersion:  tel.DriverVersion,
			}
			if tel.VRAMGB > 0 {
				ramGB = tel.VRAMGB
			}
		} else {
			logger.Printf("NVIDIA telemetry unavailable: %v", err)
		}
	}

	hostname, _ := os.Hostname()
	if hostname == "" {
		hostname = "malibu-node"
	}
	providerID := cfg.ProviderID
	if providerID == "" {
		providerID = hostname
	}

	wsURL, err := cfg.CoordinatorWSURL()
	if err != nil {
		return ws.ClientConfig{}, fmt.Errorf("coordinator URL error: %w", err)
	}

	binaryVersion := cfg.BinaryVersion
	if binaryVersion == "" {
		binaryVersion = Version
	}

	catRelease, catPolicy, catSHA, catSigner, catRow, hasCatalog := cfg.CatalogEnvelope()
	if !hasCatalog {
		if fetched, fetchErr := fetchCatalogEnvelope(ctx, cfg.CoordinatorURL, modelID); fetchErr == nil {
			catRelease = fetched.ReleaseID
			catPolicy = fetched.PolicyVersion
			catSHA = fetched.CandidateSHA256
			catSigner = fetched.SignerKeyID
			catRow = fetched.RowIdentity
			logger.Printf("loaded catalog envelope release=%s row=%s", catRelease, catRow)
		} else {
			logger.Printf("catalog envelope unavailable (continuing without catalog metadata): %v", fetchErr)
		}
	}

	return ws.ClientConfig{
		WSURL:             wsURL,
		ProviderToken:     cfg.ProviderToken,
		UseAuthV2:         true,
		ReceiptKey:        receiptKey,
		IdentityKey:       identityKey,
		HeartbeatInterval: cfg.HeartbeatInterval,
		Logger:            logger,
		Hello: ws.Hello{
			Type:                   "hello",
			Version:                2,
			Tier:                   1,
			ProviderID:             providerID,
			Hostname:               hostname,
			ModelID:                modelID,
			ModelHash:              modelHash,
			ModelHashAlgorithm:     modelHashAlgorithm,
			RuntimeSource:          cfg.RuntimeSource(),
			ModelParamsB:           modelParamsB,
			RAMGB:                  ramGB,
			MaxContextTokens:       maxCtx,
			MaxConcurrency:         maxConc,
			ThroughputTPSEstimate:  0,
			BinaryVersion:          binaryVersion,
			CatalogReleaseID:       catRelease,
			CatalogPolicyVersion:   catPolicy,
			CandidateCatalogSHA256: catSHA,
			CatalogSignerKeyID:     catSigner,
			CandidateRowIdentity:   catRow,
			CompatibilitySetID:     cfg.CompatibilitySetID,
			ReferralCode:           cfg.InviteCode,
			HardwareSummary:        hwSummary,
		},
		OnConnected: func(ack ws.HelloAck) {
			logger.Printf("connected to coordinator: assigned_id=%s auth_state=%s encrypted_leg=%v heartbeat_interval_s=%d",
				ack.AssignedID, ack.AuthState, ack.EncryptedLegEnabled, ack.HeartbeatIntervalS)
		},
	}, nil
}

func systemRAMGB() int {
	raw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	var kb int
	_, _ = fmt.Sscanf(string(raw), "MemTotal: %d kB", &kb)
	return kb >> 20
}
