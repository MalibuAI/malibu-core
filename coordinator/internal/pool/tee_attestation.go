package pool

import (
	"strings"
	"time"
)

// TEEAttestationKindIntelTDX is the only confidential-compute evidence kind
// admission verifies today (Intel TDX, DCAP).
const TEEAttestationKindIntelTDX = "intel_tdx"

// TEEAttestation is a provider session's verified confidential-compute
// evidence: a DCAP-verified Intel TDX quote whose report_data bound KeyID's
// EHBP config and ConfinementSHA256, with measurements on the operator
// allowlist entry MeasurementPin.
type TEEAttestation struct {
	Kind              string    `json:"kind"`
	KeyID             string    `json:"ehbp_key_id"`
	ConfinementSHA256 string    `json:"confinement_sha256"`
	MeasurementPin    string    `json:"measurement_pin"`
	MRTD              string    `json:"mrtd"`
	QuoteVersion      int       `json:"quote_version"`
	VerifiedAt        time.Time `json:"verified_at"`
}

// ConfidentialComputeAttested reports whether the session's current EHBP key
// is the one its verified TEE evidence binds.
func (p Provider) ConfidentialComputeAttested() bool {
	return p.TEEAttestation != nil && p.EHBPKeyID != "" && strings.EqualFold(p.TEEAttestation.KeyID, p.EHBPKeyID)
}

// SetTEEAttestation records verified TEE evidence for the session. It refuses
// (returns false) when the session is gone or its EHBP key is not the key the
// evidence binds.
func (r *Registry) SetTEEAttestation(providerID, assignedID string, att TEEAttestation) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.providers[providerID]
	if p == nil || p.AssignedID != assignedID || p.EHBPKeyID == "" || !strings.EqualFold(p.EHBPKeyID, att.KeyID) {
		return false
	}
	copied := att
	p.TEEAttestation = &copied
	return true
}
