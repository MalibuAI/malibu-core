package genesis

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/augstar/macprovider-coordinator/internal/onboarding"
	"github.com/augstar/macprovider-coordinator/internal/pool"
)

const (
	// HardwareClassAppleSilicon identifies verified Apple Silicon nodes (8 GB+ required).
	HardwareClassAppleSilicon = "apple_silicon"
	// HardwareClassNVIDIA identifies verified NVIDIA GPU nodes (16 GB+ required).
	HardwareClassNVIDIA = "nvidia"
	// HardwareClassFLOP identifies pre-indexed anti-wash-filtered FLOP miners.
	HardwareClassFLOP = "flop"

	// MinAppleSiliconRAMGB is the minimum verified unified memory threshold for Season 1 Apple nodes.
	MinAppleSiliconRAMGB = 8
	// MinNVIDIAVRAMGB is the minimum verified GPU VRAM / memory threshold for Season 1 NVIDIA nodes.
	MinNVIDIAVRAMGB = 16
)

var gpuCountRE = regexp.MustCompile(`(?i)^([1-9]\d*)\s*x\s+`)

// VerifiedHardwareInput carries strictly coordinator-verified hardware facts.
// Self-reported provider heartbeat fields (HardwareCapacity.Chip, RAMGB) MUST
// NEVER be passed here.
type VerifiedHardwareInput struct {
	AdmittedChipNormalized string // from coordinator hello-gate / MDM / App Attest
	AdmittedMemoryGB       int    // from coordinator hello-gate / MDM / App Attest
	AttestationTier        string // pool.AttestationTierHardware when hardware-attested
	RuntimeSource          string // session or identity snapshot runtime_source
	PGChipNormalized       string // from Postgres provider_hardware_profiles.chip_normalized WHERE verified = TRUE
	PGMemoryGB             int    // from Postgres provider_hardware_profiles.unified_memory_gb WHERE verified = TRUE
	PGVerified             bool   // true ONLY when provider_hardware_profiles.verified = TRUE
}

// HardwareSpec is the strictly sanitized, privacy-safe hardware view for one node.
type HardwareSpec struct {
	Class    string // apple_silicon | nvidia | ""
	GPUTier  string // e.g. "Apple M4 Max · 128 GB" or "NVIDIA RTX 4090 · 24 GB"
	MemoryGB int
	Attested bool
	Eligible bool
}

// PseudonymizeNodeHandle derives a deterministic, anonymized public handle
// distinct from any internal provider_id, machine name, or wallet address.
func PseudonymizeNodeHandle(providerID string) string {
	sum := sha256.Sum256([]byte("genesis-s1-node:" + strings.TrimSpace(providerID)))
	return "node-" + hex.EncodeToString(sum[:])[:8]
}

// NormalizeHardware classifies and sanitizes hardware strictly from
// coordinator-verified attestation or verified provider_hardware_profiles rows.
// Unverified/self-reported chip strings and self-reported host RAM are ignored
// so neither fake NVIDIA claims nor inflated Apple RAM can win Genesis slots.
func NormalizeHardware(in VerifiedHardwareInput) HardwareSpec {
	hwAttested := in.AttestationTier == pool.AttestationTierHardware
	pgVerified := in.PGVerified

	// Fail closed: without coordinator-verified attestation or a verified
	// Postgres hardware profile, a node is never eligible for Season 1 Genesis.
	if !hwAttested && !pgVerified {
		return HardwareSpec{}
	}

	// Only read chip and memory from verified sources.
	var verifiedChip string
	var verifiedMem int
	switch {
	case hwAttested && in.AdmittedMemoryGB > 0:
		verifiedChip = strings.TrimSpace(in.AdmittedChipNormalized)
		verifiedMem = in.AdmittedMemoryGB
		if verifiedChip == "" && pgVerified {
			verifiedChip = strings.TrimSpace(in.PGChipNormalized)
		}
	case pgVerified:
		verifiedChip = strings.TrimSpace(in.PGChipNormalized)
		verifiedMem = in.PGMemoryGB
		if verifiedChip == "" && hwAttested {
			verifiedChip = strings.TrimSpace(in.AdmittedChipNormalized)
		}
	case hwAttested:
		// Hardware-attested session with no verified memory tuple cannot meet a memory floor.
		verifiedChip = strings.TrimSpace(in.AdmittedChipNormalized)
		verifiedMem = 0
	}

	lowerRuntime := strings.ToLower(strings.TrimSpace(in.RuntimeSource))

	_, _, hasAppleMatch := onboarding.ParseAppleSiliconChip(verifiedChip)
	hasNVIDIAMatch := onboarding.IsVerifiedNVIDIAHardwareChip(verifiedChip)
	isLoopbackNVIDIA := isNVIDIALoopbackRuntime(lowerRuntime)

	spec := HardwareSpec{
		MemoryGB: max(verifiedMem, 0),
		Attested: true,
	}

	switch {
	case hasAppleMatch && !hasNVIDIAMatch:
		spec.Class = HardwareClassAppleSilicon
		chipLabel := sanitizeAppleChipLabel(verifiedChip)
		if spec.MemoryGB > 0 {
			spec.GPUTier = fmt.Sprintf("%s · %d GB", chipLabel, spec.MemoryGB)
		} else {
			spec.GPUTier = chipLabel
		}
		spec.Eligible = spec.MemoryGB >= MinAppleSiliconRAMGB

	case hasNVIDIAMatch || (isLoopbackNVIDIA && pgVerified):
		spec.Class = HardwareClassNVIDIA
		gpuLabel := sanitizeNVIDIAGPULabel(verifiedChip)
		if spec.MemoryGB > 0 {
			spec.GPUTier = fmt.Sprintf("%s · %d GB", gpuLabel, spec.MemoryGB)
		} else {
			spec.GPUTier = gpuLabel
		}
		spec.Eligible = spec.MemoryGB >= MinNVIDIAVRAMGB

	default:
		spec.Attested = false
	}

	return spec
}

func isNVIDIALoopbackRuntime(lowerRuntime string) bool {
	switch lowerRuntime {
	case "llamacpp_loopback", "tensorfold_loopback", "vllm_loopback":
		return true
	default:
		return false
	}
}

func sanitizeAppleChipLabel(raw string) string {
	gen, variant, ok := onboarding.ParseAppleSiliconChip(raw)
	if !ok || gen == "" {
		return "Apple Silicon"
	}
	model := "M" + gen
	if variant != "" {
		return "Apple " + model + " " + capitalizeWord(variant)
	}
	return "Apple " + model
}

func sanitizeNVIDIAGPULabel(raw string) string {
	trimmed := strings.TrimSpace(raw)
	prefix := ""
	if cm := gpuCountRE.FindStringSubmatch(trimmed); len(cm) == 2 {
		if n, err := strconv.Atoi(cm[1]); err == nil && n > 1 && n <= 16 {
			prefix = fmt.Sprintf("%dx ", n)
		}
	}
	sku := onboarding.ExtractVerifiedNVIDIASKU(trimmed)
	if sku == "" {
		return prefix + "NVIDIA GPU"
	}
	words := strings.Fields(sku)
	for i, w := range words {
		lw := strings.ToLower(w)
		switch lw {
		case "rtx", "l40s", "l40", "l4", "a100", "a40", "a10", "a6000", "h200", "h100", "b200", "b100", "gh200", "gb200", "t4":
			words[i] = strings.ToUpper(lw)
		case "ti", "ada", "pro", "super":
			words[i] = capitalizeWord(lw)
		default:
			words[i] = w
		}
	}
	return prefix + "NVIDIA " + strings.Join(words, " ")
}

func capitalizeWord(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return ""
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
