package nvidia

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

type fakeRunner struct {
	gotName string
	gotArgs []string
	out     []byte
	err     error
}

func (f *fakeRunner) Run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.gotName = name
	f.gotArgs = append([]string(nil), args...)
	return f.out, f.err
}

func TestDetectSingleRTX4090(t *testing.T) {
	rawUUID := "GPU-12345678-aaaa-bbbb-cccc-1234567890ab"
	runner := &fakeRunner{
		out: []byte("NVIDIA GeForce RTX 4090, 24564, 550.54.14, " + rawUUID + "\n"),
	}
	det := NewDetector(WithRunner(runner), WithBinaryPath("/usr/bin/nvidia-smi"))

	tel, err := det.Detect(context.Background())
	if err != nil {
		t.Fatalf("Detect() error = %v", err)
	}
	if runner.gotName != "/usr/bin/nvidia-smi" {
		t.Fatalf("binary = %q, want /usr/bin/nvidia-smi", runner.gotName)
	}
	if !slices.Equal(runner.gotArgs, QueryArgs) {
		t.Fatalf("args = %v, want %v", runner.gotArgs, QueryArgs)
	}
	if tel.HardwareVendor != HardwareVendorNVIDIA {
		t.Fatalf("HardwareVendor = %q, want %q", tel.HardwareVendor, HardwareVendorNVIDIA)
	}
	if tel.GPUModel != "NVIDIA GeForce RTX 4090" {
		t.Fatalf("GPUModel = %q", tel.GPUModel)
	}
	if tel.ChipSummary != "NVIDIA GeForce RTX 4090 24GB" {
		t.Fatalf("ChipSummary = %q", tel.ChipSummary)
	}
	if tel.VRAMGB != 24 {
		t.Fatalf("VRAMGB = %d, want 24", tel.VRAMGB)
	}
	if tel.GPUCount != 1 {
		t.Fatalf("GPUCount = %d, want 1", tel.GPUCount)
	}
	if tel.DriverVersion != "550.54.14" {
		t.Fatalf("DriverVersion = %q, want 550.54.14", tel.DriverVersion)
	}
	if !tel.GenesisEligible {
		t.Fatal("GenesisEligible = false, want true for 24 GB VRAM")
	}
	if len(tel.Devices) != 1 || tel.Devices[0].UUIDHash == "" || strings.Contains(tel.Devices[0].UUIDHash, "GPU-") {
		t.Fatalf("unexpected Devices = %+v", tel.Devices)
	}
}

func TestDetectMultiGPUH100(t *testing.T) {
	csv := strings.Join([]string{
		"NVIDIA H100 80GB HBM3, 81559, 550.90.07, GPU-aaa",
		"NVIDIA H100 80GB HBM3, 81559, 550.90.07, GPU-bbb",
		"NVIDIA H100 80GB HBM3, 81559, 550.90.07, GPU-ccc",
		"NVIDIA H100 80GB HBM3, 81559, 550.90.07, GPU-ddd",
	}, "\n")

	tel, err := ParseCSV(csv)
	if err != nil {
		t.Fatalf("ParseCSV() error = %v", err)
	}
	if tel.HardwareVendor != "nvidia" {
		t.Fatalf("HardwareVendor = %q", tel.HardwareVendor)
	}
	if tel.GPUCount != 4 {
		t.Fatalf("GPUCount = %d, want 4", tel.GPUCount)
	}
	if tel.GPUModel != "4x NVIDIA H100 80GB HBM3" {
		t.Fatalf("GPUModel = %q", tel.GPUModel)
	}
	if tel.VRAMGB != 319 {
		t.Fatalf("VRAMGB = %d, want 319", tel.VRAMGB)
	}
	if tel.ChipSummary != "4x NVIDIA H100 80GB HBM3 319GB" {
		t.Fatalf("ChipSummary = %q", tel.ChipSummary)
	}
	if !tel.GenesisEligible {
		t.Fatal("GenesisEligible = false, want true")
	}
}

func TestDetectSubThresholdVRAMNotGenesisEligible(t *testing.T) {
	tel, err := ParseCSV("NVIDIA GeForce RTX 3060, 12288, 535.183.01, GPU-123\n")
	if err != nil {
		t.Fatalf("ParseCSV() error = %v", err)
	}
	if tel.VRAMGB != 12 {
		t.Fatalf("VRAMGB = %d, want 12", tel.VRAMGB)
	}
	if tel.GenesisEligible {
		t.Fatal("GenesisEligible = true, want false for 12 GB VRAM (< 16 GB floor)")
	}
}

func TestDetectErrorsAndEmptyOutput(t *testing.T) {
	runner := &fakeRunner{err: errors.New("executable file not found")}
	det := NewDetector(WithRunner(runner))
	if _, err := det.Detect(context.Background()); err == nil {
		t.Fatal("Detect() = nil, want error when nvidia-smi fails")
	}

	if _, err := ParseCSV("   \n\nnot-enough-columns\n"); !errors.Is(err, ErrNoGPU) {
		t.Fatalf("ParseCSV(empty) err = %v, want ErrNoGPU", err)
	}
}

func TestParseCSVSanitizesControlCharsAndCapsLength(t *testing.T) {
	longName := "NVIDIA " + strings.Repeat("A", 140) + "\x07"
	tel, err := ParseCSV(longName + ", 24576, 560.35.03\x1b, GPU-xyz\n")
	if err != nil {
		t.Fatalf("ParseCSV() error = %v", err)
	}
	if len(tel.ChipSummary) > MaxChipSummaryBytes {
		t.Fatalf("len(ChipSummary) = %d, want <= %d", len(tel.ChipSummary), MaxChipSummaryBytes)
	}
	if strings.ContainsAny(tel.DriverVersion, "\x1b\x07") {
		t.Fatalf("DriverVersion contains control chars: %q", tel.DriverVersion)
	}
}
