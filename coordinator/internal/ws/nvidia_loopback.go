package ws

import (
	"context"
	"regexp"
	"strings"

	"github.com/augstar/macprovider-coordinator/internal/autotune"
	"github.com/augstar/macprovider-coordinator/internal/modelidentity"
	"github.com/augstar/macprovider-coordinator/internal/onboarding"
	"github.com/augstar/macprovider-coordinator/internal/pool"
)

const verifiedNVIDIALoopbackRuntimeSource = "llamacpp_loopback"

var verifiedNVIDIAChipSKURE = regexp.MustCompile(`(?i)\b(?:rtx\s*(?:pro\s*)?\d{4}(?:\s*(?:ti|super|ada))?|l40s?|l4|a100|a40|a10|a6000|h200|h100|b200|b100|gh200|gb200|t4)\b`)

// VerifiedHardwareProfileChecker looks up coordinator-verified hardware
// profiles backed by provider_hardware_profiles (verified = TRUE).
type VerifiedHardwareProfileChecker interface {
	LookupVerifiedHardwareProfile(ctx context.Context, providerID string) (onboarding.VerifiedHardwareProfile, bool, error)
}

// WithVerifiedHardwareProfileChecker installs the coordinator-verified
// hardware profile authority used to admit verified NVIDIA llamacpp_loopback
// sessions and revalidate them in the trust sweep.
func WithVerifiedHardwareProfileChecker(checker VerifiedHardwareProfileChecker) Option {
	return func(s *Server) {
		s.verifiedHardwareProfiles = checker
	}
}

func isVerifiedNVIDIAChipNormalized(chipNormalized string) bool {
	lower := strings.ToLower(strings.TrimSpace(chipNormalized))
	if lower == "" {
		return false
	}
	if strings.Contains(lower, "apple silicon") || strings.Contains(lower, "apple m") {
		return false
	}
	return strings.Contains(lower, "nvidia") ||
		strings.Contains(lower, "geforce") ||
		strings.Contains(lower, "quadro") ||
		strings.Contains(lower, "tesla") ||
		verifiedNVIDIAChipSKURE.MatchString(lower)
}

// checkVerifiedNVIDIALoopbackAdmission evaluates whether a llamacpp_loopback
// session qualifies to bypass SPEC-032 FR-HG8 sandboxing. Every condition is
// coordinator-verified and fail-closed:
//   - runtime_source == "llamacpp_loopback"
//   - provider has provider_hardware_profiles.verified = TRUE on canonical NVIDIA GPU
//   - model_hash_algorithm == "macprovider.gguf-file.v1" with valid SHA-256
//   - artifact resolves as verified & recommendable for llamacpp_loopback
//   - catalog row fits within verified VRAM (profile.UnifiedMemoryGB >= row.MinRAMGB)
func (s *Server) checkVerifiedNVIDIALoopbackAdmission(hello Hello, catalog *autotune.Catalog) (autotuneAdmissionObservation, bool) {
	if s == nil || s.verifiedHardwareProfiles == nil || catalog == nil {
		return autotuneAdmissionObservation{}, false
	}
	if strings.TrimSpace(hello.RuntimeSource) != verifiedNVIDIALoopbackRuntimeSource {
		return autotuneAdmissionObservation{}, false
	}
	reportedAlg := strings.TrimSpace(hello.ModelHashAlgorithm)
	reportedHash := strings.ToLower(strings.TrimSpace(hello.ModelHash))
	if reportedAlg != modelidentity.GGUFFileV1 || !modelidentity.ValidSHA256(reportedHash) {
		return autotuneAdmissionObservation{}, false
	}

	_, compatible := s.autotuneCatalogSnapshot()
	admissionMode, catalogOK := s.catalogAdmissionWithCatalog(hello, catalog, compatible)
	if !catalogOK || !catalogEnvelopeAdmissionMode(admissionMode) {
		return autotuneAdmissionObservation{}, false
	}

	claimedKey, claimedRow, ok := catalog.HighestClaimedTier(hello.ModelID)
	if !ok || strings.TrimSpace(claimedRow.RuntimeStatus) != "recommendable" {
		return autotuneAdmissionObservation{}, false
	}

	verdict := s.verifyModelIdentity(pool.ModelIdentityRequest{
		ModelID:                hello.ModelID,
		ExpectedHash:           strings.TrimSpace(claimedRow.ModelSHA256),
		ReportedHash:           reportedHash,
		ReportedAlgorithm:      reportedAlg,
		CandidateCatalogSHA256: hello.CandidateCatalogSHA256,
		CatalogAdmissionMode:   admissionMode,
	})
	if verdict.Status != pool.HashStatusVerified || verdict.Artifact == nil {
		return autotuneAdmissionObservation{}, false
	}
	member := verdict.Artifact.Member
	if member.HashAlgorithm != modelidentity.GGUFFileV1 ||
		!strings.EqualFold(strings.TrimSpace(member.Hash), reportedHash) ||
		strings.TrimSpace(member.RuntimeStatus) != "recommendable" ||
		!member.AllowsRuntimeSource(verifiedNVIDIALoopbackRuntimeSource) {
		return autotuneAdmissionObservation{}, false
	}

	ctx, cancel := context.WithTimeout(context.Background(), autotuneEvidenceLookupTimeout)
	defer cancel()
	profile, found, err := s.verifiedHardwareProfiles.LookupVerifiedHardwareProfile(ctx, hello.ProviderID)
	if err != nil {
		s.log.Warn().
			Err(err).
			Str("provider_id", hello.ProviderID).
			Msg("verified hardware profile lookup failed for llamacpp_loopback")
		return autotuneAdmissionObservation{}, false
	}
	if !found || !profile.Verified || !isVerifiedNVIDIAChipNormalized(profile.ChipNormalized) || profile.UnifiedMemoryGB <= 0 {
		return autotuneAdmissionObservation{}, false
	}
	if claimedRow.MinRAMGB > profile.UnifiedMemoryGB {
		return autotuneAdmissionObservation{}, false
	}

	return autotuneAdmissionObservation{
		MaxAdmittedModelKey:    claimedKey,
		MaxAdmittedModelID:     claimedRow.ModelID,
		MaxAdmittedMinRAMGB:    profile.UnifiedMemoryGB,
		Sandboxed:              false,
		VerifiedNVIDIALoopback: true,
		AdmittedTuple: onboarding.AdmittedTuple{
			ProviderID:      hello.ProviderID,
			ChipNormalized:  profile.ChipNormalized,
			UnifiedMemoryGB: profile.UnifiedMemoryGB,
		},
	}, true
}
