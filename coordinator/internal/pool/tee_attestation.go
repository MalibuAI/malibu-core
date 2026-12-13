package pool

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"strings"
	"time"

	"github.com/augstar/macprovider-relayblind"
)

// TEEAttestationKindIntelTDX is the only confidential-compute evidence kind
// admission verifies today (Intel TDX, DCAP).
const TEEAttestationKindIntelTDX = "intel_tdx"

// TEETCBStatusNotEvaluated records that admission checked the quote's
// signature chain to the pinned Intel root but not the platform TCB level,
// QE identity or PCK revocation against fresh Intel collateral. An
// attestation with this status MUST NOT feed routing, buyer surfaces or
// rewards (SPEC-054-R007).
const TEETCBStatusNotEvaluated = "not_evaluated"

// TEEAttestation is a provider session's verified confidential-compute
// evidence: a DCAP-verified Intel TDX quote whose report_data bound the EHBP
// config with SHA-256 KeyConfigSHA256 (fingerprint KeyID) and
// ConfinementSHA256, with measurements and confinement on the operator
// allowlist entry MeasurementPin.
type TEEAttestation struct {
	Kind              string
	KeyID             string
	KeyConfigSHA256   [32]byte
	ConfinementSHA256 string
	MeasurementPin    string
	MRTD              string
	QuoteVersion      int
	TCBStatus         string
	VerifiedAt        time.Time
}

func ehbpConfigDigestMatches(att *TEEAttestation, keyID string, config []byte) bool {
	if att == nil || keyID == "" || len(config) == 0 || !strings.EqualFold(att.KeyID, keyID) {
		return false
	}
	sum := sha256.Sum256(config)
	return subtle.ConstantTimeCompare(sum[:], att.KeyConfigSHA256[:]) == 1
}

// KeyConfigSHA256Hex is the hex SHA-256 of the bound EHBP key config.
func (a TEEAttestation) KeyConfigSHA256Hex() string {
	return hex.EncodeToString(a.KeyConfigSHA256[:])
}

// ConfidentialComputeAttested reports whether the session's current EHBP key
// config is, byte for byte, the one its verified TEE evidence binds. The
// truncated KeyID alone is not enough: two configs may share it.
func (p Provider) ConfidentialComputeAttested() bool {
	return ehbpConfigDigestMatches(p.TEEAttestation, p.EHBPKeyID, p.EHBPKeyConfig)
}

// PrivacyAssuranceTier is the one derivation of a session's privacy-assurance
// tier (malibu-core#40, SPEC-054-R008). applePostureLabel is the session's
// verified Apple posture label from the privacy authority ("" when none).
// Confidential-compute evidence bound to the current EHBP key wins, then the
// code-bound Apple posture; anything else is relay_blind_unattested. It is
// operator state only and is not yet a routing input.
func (p Provider) PrivacyAssuranceTier(applePostureLabel string) relayblind.PrivacyAssuranceTier {
	if p.ConfidentialComputeAttested() {
		return relayblind.TierConfidentialComputeAttested
	}
	if tier, ok := relayblind.PrivacyAssuranceTierForLabel(applePostureLabel); ok {
		return tier
	}
	return relayblind.TierRelayBlindUnattested
}

// SetTEEAttestation records verified TEE evidence for the session. It refuses
// (returns false) when the session is gone, its EHBP key config is not the
// config the evidence binds, or it is no longer eligible (sandboxed, verified
// loopback, credential-bypassed, or not bearer-validated).
func (r *Registry) SetTEEAttestation(providerID, assignedID string, att TEEAttestation) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.providers[providerID]
	if p == nil || p.AssignedID != assignedID || !ehbpConfigDigestMatches(&att, p.EHBPKeyID, p.EHBPKeyConfig) {
		return false
	}
	// Re-check eligibility under the registry lock: the session may have been
	// sandboxed between admission and recording (golden provider-onboarding
	// TEEAttestationRequiresOnlineActiveToken).
	if p.AdmissionSandboxed || p.VerifiedNVIDIALoopback || p.AdmissionSandboxCredentialBypassed ||
		(p.AuthState != "" && p.AuthState != AuthBearerValidated) {
		return false
	}
	copied := att
	p.TEEAttestation = &copied
	return true
}
