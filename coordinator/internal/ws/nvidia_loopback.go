package ws

import (
	"context"
	"strings"

	"github.com/augstar/macprovider-coordinator/internal/artifactidentity"
	"github.com/augstar/macprovider-coordinator/internal/autotune"
	"github.com/augstar/macprovider-coordinator/internal/modelidentity"
	"github.com/augstar/macprovider-coordinator/internal/onboarding"
	"github.com/augstar/macprovider-coordinator/internal/pool"
)

const verifiedNVIDIALoopbackRuntimeSource = "llamacpp_loopback"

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

// resolveVerifiedNVIDIALoopbackArtifact resolves a verified, recommendable
// NVIDIA loopback artifact (GGUF / split-GGUF for llamacpp_loopback;
// SafetensorsManifestV1 for vllm_loopback / sglang_loopback) strictly from the
// release-bound artifact identity index without gating on any Apple MLX
// candidate row hash or RAM requirement. Fails closed if the artifact is
// missing, revoked, stale, non-recommendable, disallowed for runtimeSource, or
// has MinRAMGB <= 0.
func (s *Server) resolveVerifiedNVIDIALoopbackArtifact(runtimeSource, modelID, reportedAlg, reportedHash, catalogAdmissionMode, candidateCatalogSHA256 string) (artifactidentity.Member, bool) {
	if s == nil {
		return artifactidentity.Member{}, false
	}
	rt := strings.TrimSpace(runtimeSource)
	if rt == "" {
		rt = verifiedNVIDIALoopbackRuntimeSource
	}
	alg := strings.TrimSpace(reportedAlg)
	hash := strings.ToLower(strings.TrimSpace(reportedHash))
	if !pool.VerifiedNVIDIALoopbackRuntimeAllowsAlgorithm(rt, alg) || !modelidentity.ValidSHA256(hash) {
		return artifactidentity.Member{}, false
	}
	verdict := s.verifyModelIdentity(pool.ModelIdentityRequest{
		ModelID:                modelID,
		ReportedHash:           hash,
		ReportedAlgorithm:      alg,
		CandidateCatalogSHA256: candidateCatalogSHA256,
		CatalogAdmissionMode:   catalogAdmissionMode,
	})
	if verdict.Status != pool.HashStatusVerified || verdict.Artifact == nil {
		return artifactidentity.Member{}, false
	}
	member := verdict.Artifact.Member
	if member.HashAlgorithm != alg ||
		!strings.EqualFold(strings.TrimSpace(member.Hash), hash) ||
		strings.TrimSpace(member.RuntimeStatus) != "recommendable" ||
		member.MinRAMGB <= 0 ||
		!member.AllowsRuntimeSource(rt) {
		return artifactidentity.Member{}, false
	}
	return member, true
}

// checkVerifiedNVIDIALoopbackAdmission evaluates whether an NVIDIA loopback
// session (llamacpp_loopback, vllm_loopback, or sglang_loopback) qualifies to
// bypass SPEC-032 FR-HG8 sandboxing. Every condition is coordinator-verified
// and fail-closed:
//   - runtime_source in {llamacpp_loopback, vllm_loopback, sglang_loopback}
//   - provider has provider_hardware_profiles.verified = TRUE on canonical NVIDIA GPU
//   - model_hash_algorithm matches the runtime source (GGUF/split-GGUF or SafetensorsManifestV1) with valid SHA-256
//   - artifact resolves as verified & recommendable for runtime_source with MinRAMGB > 0
//   - verified artifact fits within verified VRAM (member.MinRAMGB <= profile.UnifiedMemoryGB)
func (s *Server) checkVerifiedNVIDIALoopbackAdmission(hello Hello, catalog *autotune.Catalog) (autotuneAdmissionObservation, bool) {
	if s == nil || s.verifiedHardwareProfiles == nil || catalog == nil {
		return autotuneAdmissionObservation{}, false
	}
	rt := strings.TrimSpace(hello.RuntimeSource)
	if !pool.IsVerifiedNVIDIALoopbackRuntimeSource(rt) {
		return autotuneAdmissionObservation{}, false
	}
	reportedAlg := strings.TrimSpace(hello.ModelHashAlgorithm)
	reportedHash := strings.ToLower(strings.TrimSpace(hello.ModelHash))
	if !pool.VerifiedNVIDIALoopbackRuntimeAllowsAlgorithm(rt, reportedAlg) || !modelidentity.ValidSHA256(reportedHash) {
		return autotuneAdmissionObservation{}, false
	}

	current, compatible := s.autotuneCatalogSnapshot()
	if current == nil {
		current = catalog
	}
	admissionMode, catalogOK := s.catalogAdmissionWithCatalog(hello, current, compatible)
	if !catalogOK || !catalogEnvelopeAdmissionMode(admissionMode) {
		return autotuneAdmissionObservation{}, false
	}

	member, ok := s.resolveVerifiedNVIDIALoopbackArtifact(
		rt,
		hello.ModelID,
		reportedAlg,
		reportedHash,
		admissionMode,
		hello.CandidateCatalogSHA256,
	)
	if !ok {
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
	if !found || !profile.Verified || !onboarding.IsVerifiedNVIDIAHardwareChip(profile.ChipNormalized) || profile.UnifiedMemoryGB <= 0 {
		return autotuneAdmissionObservation{}, false
	}
	if member.MinRAMGB <= 0 || member.MinRAMGB > profile.UnifiedMemoryGB {
		return autotuneAdmissionObservation{}, false
	}

	admittedModelID := member.ModelID
	if row, exists := catalog.Row(member.ModelKey); exists && strings.TrimSpace(row.ModelID) != "" {
		admittedModelID = row.ModelID
	}

	return autotuneAdmissionObservation{
		MaxAdmittedModelKey:    member.ModelKey,
		MaxAdmittedModelID:     admittedModelID,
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
