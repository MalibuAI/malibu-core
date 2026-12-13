package relayblind

// PrivacyAssuranceTier is the hardware-independent privacy assurance a
// provider session has proven (malibu-core#40). It is orthogonal to the
// SPEC-049 wire labels (PrivacyAssurance, PrivacyAssuranceCodeBound), which
// stay byte-identical on the wire for existing buyers, CLIs and proxies.
//
// Each tier names the evidence that backs it, so no tier implies a platform:
//   - apple_code_bound_attested: SPEC-049 code-bound posture (Apple App
//     Attest, Secure Enclave key, signed cdhash allowlist). The only tier that
//     uses PostureStatement, whose macOS fields (cdhash, team ID, SIP,
//     hardened runtime, native_mlx runtime source) are Apple-tier evidence.
//   - confidential_compute_attested: an Intel TDX quote, DCAP-verified to the
//     pinned Intel root, whose report_data binds the session's EHBP key and
//     confinement profile, with TD measurements on an operator allowlist.
//     GPU confidential-computing evidence is not accepted yet; a claim of it
//     fails closed.
//   - relay_blind_unattested: relay-blind envelopes reach a provider whose
//     runtime is not attested. Relays cannot read content; the provider can.
type PrivacyAssuranceTier string

const (
	TierAppleCodeBoundAttested      PrivacyAssuranceTier = "apple_code_bound_attested"
	TierConfidentialComputeAttested PrivacyAssuranceTier = "confidential_compute_attested"
	TierRelayBlindUnattested        PrivacyAssuranceTier = "relay_blind_unattested"
	ApplePostureRuntimeSource                            = PrivacyRuntimeSource
)

// PrivacyAssuranceTiers lists every tier, strongest evidence first.
func PrivacyAssuranceTiers() []PrivacyAssuranceTier {
	return []PrivacyAssuranceTier{TierAppleCodeBoundAttested, TierConfidentialComputeAttested, TierRelayBlindUnattested}
}

// ParsePrivacyAssuranceTier accepts exactly one of the canonical tier names.
func ParsePrivacyAssuranceTier(value string) (PrivacyAssuranceTier, bool) {
	switch t := PrivacyAssuranceTier(value); t {
	case TierAppleCodeBoundAttested, TierConfidentialComputeAttested, TierRelayBlindUnattested:
		return t, true
	}
	return "", false
}

// PrivacyAssuranceTierForLabel maps a SPEC-049 wire label to its tier. The
// retired device-bound self-attested label proves nothing about the runtime,
// so it maps to relay_blind_unattested.
func PrivacyAssuranceTierForLabel(label string) (PrivacyAssuranceTier, bool) {
	switch label {
	case PrivacyAssuranceCodeBound:
		return TierAppleCodeBoundAttested, true
	case PrivacyAssurance:
		return TierRelayBlindUnattested, true
	}
	return "", false
}

// Attested reports whether the tier is backed by verified runtime evidence.
func (t PrivacyAssuranceTier) Attested() bool {
	return t == TierAppleCodeBoundAttested || t == TierConfidentialComputeAttested
}

// UsesApplePosture reports whether the tier's evidence is the SPEC-049
// PostureStatement. Only the Apple tier does; callers must not apply the
// posture's macOS checks to any other tier, nor accept a posture for one.
func (t PrivacyAssuranceTier) UsesApplePosture() bool {
	return t == TierAppleCodeBoundAttested
}
