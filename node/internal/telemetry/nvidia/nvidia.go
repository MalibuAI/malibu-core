// Package nvidia detects local NVIDIA GPU hardware via nvidia-smi and formats
// telemetry matching the Malibu Coordinator Season 1 Genesis Nodes schema.
package nvidia

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const (
	// HardwareVendorNVIDIA is the canonical hardware_vendor identifier for Season 1 Genesis Nodes.
	HardwareVendorNVIDIA = "nvidia"
	// MinGenesisVRAMGB is the minimum verified VRAM floor for Season 1 NVIDIA Genesis Nodes.
	MinGenesisVRAMGB = 16
	// MaxChipSummaryBytes bounds the coordinator HardwareSummary.Chip string.
	MaxChipSummaryBytes = 120
	defaultTimeout      = 3 * time.Second
)

// QueryArgs are the exact nvidia-smi flags used to query GPU hardware telemetry.
var QueryArgs = []string{
	"--query-gpu=name,memory.total,driver_version,uuid",
	"--format=csv,noheader,nounits",
}

// ErrNoGPU is returned when nvidia-smi reports no usable GPU entries.
var ErrNoGPU = errors.New("no NVIDIA GPUs detected")

// Runner abstracts command execution so NVIDIA detection can be unit tested on
// platforms without nvidia-smi (such as macOS or CPU-only CI runners).
type Runner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// ExecRunner executes commands via os/exec.
type ExecRunner struct{}

// Run executes name with args using exec.CommandContext.
func (ExecRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).Output()
}

// GPUDevice describes one physical NVIDIA GPU reported by nvidia-smi.
type GPUDevice struct {
	Name          string `json:"name"`
	VRAMMiB       int    `json:"vram_mib"`
	VRAMGB        int    `json:"vram_gb"`
	DriverVersion string `json:"driver_version"`
	UUIDHash      string `json:"uuid_hash,omitempty"`
}

// Telemetry holds normalized NVIDIA GPU telemetry matching the coordinator's
// Season 1 Genesis Nodes schema.
type Telemetry struct {
	HardwareVendor  string      `json:"hardware_vendor"`
	GPUModel        string      `json:"gpu_model"`
	ChipSummary     string      `json:"chip_summary"`
	VRAMGB          int         `json:"vram_gb"`
	GPUCount        int         `json:"gpu_count"`
	DriverVersion   string      `json:"driver_version"`
	GenesisEligible bool        `json:"genesis_eligible"`
	Devices         []GPUDevice `json:"devices,omitempty"`
}

// Detector queries local NVIDIA hardware using a configurable Runner.
type Detector struct {
	runner     Runner
	binaryPath string
	timeout    time.Duration
}

// Option configures a Detector.
type Option func(*Detector)

// WithRunner overrides the command runner (used for unit tests).
func WithRunner(r Runner) Option {
	return func(d *Detector) {
		if r != nil {
			d.runner = r
		}
	}
}

// WithBinaryPath overrides the nvidia-smi executable path.
func WithBinaryPath(path string) Option {
	return func(d *Detector) {
		if strings.TrimSpace(path) != "" {
			d.binaryPath = strings.TrimSpace(path)
		}
	}
}

// WithTimeout overrides the nvidia-smi execution timeout.
func WithTimeout(timeout time.Duration) Option {
	return func(d *Detector) {
		if timeout > 0 {
			d.timeout = timeout
		}
	}
}

// NewDetector constructs an NVIDIA GPU telemetry detector.
func NewDetector(opts ...Option) *Detector {
	d := &Detector{
		runner:     ExecRunner{},
		binaryPath: "nvidia-smi",
		timeout:    defaultTimeout,
	}
	for _, opt := range opts {
		opt(d)
	}
	return d
}

// Detect runs nvidia-smi and parses the returned CSV into Telemetry.
func (d *Detector) Detect(ctx context.Context) (*Telemetry, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, cancel := context.WithTimeout(ctx, d.timeout)
	defer cancel()

	out, err := d.runner.Run(runCtx, d.binaryPath, QueryArgs...)
	if err != nil {
		return nil, fmt.Errorf("run %s: %w", d.binaryPath, err)
	}
	return ParseCSV(string(out))
}

// ParseCSV parses output from:
// nvidia-smi --query-gpu=name,memory.total,driver_version,uuid --format=csv,noheader,nounits
func ParseCSV(raw string) (*Telemetry, error) {
	var devices []GPUDevice
	var totalMiB int
	var driverVersion string

	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Split(line, ",")
		if len(parts) < 3 {
			continue
		}
		name := sanitizeField(parts[0])
		mib, err := parseMiB(parts[1])
		if name == "" || err != nil || mib <= 0 {
			continue
		}
		drv := sanitizeField(parts[2])
		if driverVersion == "" && drv != "" {
			driverVersion = drv
		}
		var uuidHash string
		if len(parts) >= 4 {
			if rawUUID := strings.TrimSpace(parts[3]); rawUUID != "" {
				sum := sha256.Sum256([]byte(rawUUID))
				uuidHash = hex.EncodeToString(sum[:8])
			}
		}
		vramGB := int(math.Round(float64(mib) / 1024.0))
		devices = append(devices, GPUDevice{
			Name:          name,
			VRAMMiB:       mib,
			VRAMGB:        vramGB,
			DriverVersion: drv,
			UUIDHash:      uuidHash,
		})
		totalMiB += mib
	}

	if len(devices) == 0 {
		return nil, ErrNoGPU
	}

	totalVRAMGB := int(math.Round(float64(totalMiB) / 1024.0))
	gpuModel := formatGPUModel(devices)
	chipSummary := formatChipSummary(gpuModel, totalVRAMGB)

	return &Telemetry{
		HardwareVendor:  HardwareVendorNVIDIA,
		GPUModel:        gpuModel,
		ChipSummary:     chipSummary,
		VRAMGB:          totalVRAMGB,
		GPUCount:        len(devices),
		DriverVersion:   driverVersion,
		GenesisEligible: totalVRAMGB >= MinGenesisVRAMGB,
		Devices:         devices,
	}, nil
}

func parseMiB(s string) (int, error) {
	s = strings.TrimSpace(s)
	if n, err := strconv.Atoi(s); err == nil {
		return n, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, err
	}
	return int(math.Round(f)), nil
}

func sanitizeField(s string) string {
	s = strings.TrimSpace(s)
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

func formatGPUModel(devices []GPUDevice) string {
	first := devices[0].Name
	if len(devices) == 1 {
		return first
	}
	return fmt.Sprintf("%dx %s", len(devices), first)
}

func formatChipSummary(gpuModel string, totalVRAMGB int) string {
	label := gpuModel
	if totalVRAMGB > 0 {
		label = fmt.Sprintf("%s %dGB", label, totalVRAMGB)
	}
	if len(label) > MaxChipSummaryBytes {
		label = label[:MaxChipSummaryBytes]
	}
	return label
}
