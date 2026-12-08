// Command malibu-node is the unified Malibu provider daemon supporting Linux
// NVIDIA (llama-server) and future Apple Silicon (mlx-uds) backends with
// Season 1 Genesis Nodes telemetry.
package main

import (
	"context"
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
	fs.StringVar(&configPath, "config", globalConfigPath, "path to malibu-node YAML config file")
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

	if cfg.Backend != config.BackendLlamaServer {
		logger.Printf("backend %q is not yet implemented in this build (use %q)", cfg.Backend, config.BackendLlamaServer)
		return 1
	}

	backendClient, err := llamaserver.NewClient(cfg.LlamaServerURL)
	if err != nil {
		logger.Printf("backend init error: %v", err)
		return 1
	}

	if hs, err := backendClient.Health(ctx); err != nil {
		logger.Printf("llama-server health check failed: %v", err)
		return 1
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
		logger.Printf("model_id is required (set in config or ensure llama-server /v1/models returns a model)")
		return 1
	}

	maxCtx := cfg.MaxContextTokens
	maxConc := cfg.MaxConcurrency
	if props, err := backendClient.Props(ctx); err == nil {
		if props.ContextTokens > 0 && cfg.MaxContextTokens == config.DefaultMaxContextTokens {
			maxCtx = props.ContextTokens
		}
		if props.TotalSlots > 0 && props.TotalSlots < maxConc {
			maxConc = props.TotalSlots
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
		logger.Printf("coordinator URL error: %v", err)
		return 1
	}

	binaryVersion := cfg.BinaryVersion
	if binaryVersion == "" {
		binaryVersion = Version
	}

	wsClient, err := ws.NewClient(ws.ClientConfig{
		WSURL:             wsURL,
		ProviderToken:     cfg.ProviderToken,
		HeartbeatInterval: cfg.HeartbeatInterval,
		Logger:            logger,
		Hello: ws.Hello{
			Type:                  "hello",
			Version:               1,
			Tier:                  1,
			ProviderID:            providerID,
			Hostname:              hostname,
			ModelID:               modelID,
			ModelHash:             cfg.ModelHash,
			ModelHashAlgorithm:    cfg.ModelHashAlgorithm,
			RuntimeSource:         cfg.RuntimeSource(),
			ModelParamsB:          modelParamsB,
			RAMGB:                 ramGB,
			MaxContextTokens:      maxCtx,
			MaxConcurrency:        maxConc,
			ThroughputTPSEstimate: 0,
			BinaryVersion:         binaryVersion,
			CompatibilitySetID:    cfg.CompatibilitySetID,
			ReferralCode:          cfg.InviteCode,
			HardwareSummary:       hwSummary,
		},
		OnConnected: func(ack ws.HelloAck) {
			logger.Printf("connected to coordinator: assigned_id=%s auth_state=%s heartbeat_interval_s=%d",
				ack.AssignedID, ack.AuthState, ack.HeartbeatIntervalS)
		},
	}, backendClient)
	if err != nil {
		logger.Printf("ws client init error: %v", err)
		return 1
	}

	fmt.Fprintf(stdout, "malibu-node %s serving model=%s backend=%s coordinator=%s\n",
		Version, modelID, cfg.Backend, wsURL)
	if err := wsClient.RunWithReconnect(ctx); err != nil {
		logger.Printf("serve error: %v", err)
		return 1
	}
	return 0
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
