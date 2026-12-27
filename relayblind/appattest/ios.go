package appattest

import (
	"crypto/sha256"
	"fmt"
)

// VerifyIOSAttestation applies Apple's App Attest attestation checks for an
// iOS app (Apple's "Validating apps that connect to your server", steps 1-9):
// the chain to the pinned App Attestation Root CA, the nonce extension, the
// key id, the rpIdHash of in.AppID ("<team prefix>.<bundle id>"), a zero
// counter, the AAGUID and the credential id. The two macOS-only checks of
// VerifyAttestation (the SIP and Full Security aclBlob and the Developer ID
// validation category) do not apply to iOS keys and are not made. The
// production AAGUID is always accepted; the development AAGUID only when
// allowDevelopment is true. The fraud-metric receipt is not evaluated and
// Apple is never contacted.
func VerifyIOSAttestation(in AttestationInput, allowDevelopment bool) (AttestedKey, error) {
	if len(in.ClientDataHash) != sha256.Size {
		return AttestedKey{}, fmt.Errorf("%w: clientDataHash", ErrAttestationInvalid)
	}
	return verifyAttestation(in, attestPolicy{anyCategory: true, skipACL: true, allowDevelopmentAAGUID: allowDevelopment})
}
