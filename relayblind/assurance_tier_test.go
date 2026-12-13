package relayblind

import "testing"

func TestPrivacyAssuranceTiers(t *testing.T) {
	for _, tier := range PrivacyAssuranceTiers() {
		got, ok := ParsePrivacyAssuranceTier(string(tier))
		if !ok || got != tier {
			t.Fatalf("ParsePrivacyAssuranceTier(%q) = %q, %v", tier, got, ok)
		}
	}
	for _, bad := range []string{"", "tee", "code_bound_attested", "APPLE_CODE_BOUND_ATTESTED", "confidential_compute_attested "} {
		if _, ok := ParsePrivacyAssuranceTier(bad); ok {
			t.Fatalf("ParsePrivacyAssuranceTier(%q) accepted", bad)
		}
	}
	if tier, ok := PrivacyAssuranceTierForLabel(PrivacyAssuranceCodeBound); !ok || tier != TierAppleCodeBoundAttested || !tier.Attested() || !tier.UsesApplePosture() {
		t.Fatalf("code-bound label -> %q %v", tier, ok)
	}
	if tier, ok := PrivacyAssuranceTierForLabel(PrivacyAssurance); !ok || tier != TierRelayBlindUnattested || tier.Attested() || tier.UsesApplePosture() {
		t.Fatalf("retired device-bound label -> %q %v", tier, ok)
	}
	if _, ok := PrivacyAssuranceTierForLabel(string(TierConfidentialComputeAttested)); ok {
		t.Fatal("tier names are not SPEC-049 wire labels")
	}
	if !TierConfidentialComputeAttested.Attested() || TierConfidentialComputeAttested.UsesApplePosture() {
		t.Fatal("confidential compute must be attested and must not use the Apple posture")
	}
}
