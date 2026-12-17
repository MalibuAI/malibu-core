package router

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// X-Malibu-TEE (malibu-core#294) tells the buyer, on every response served by
// a model's attested TEE route, what the request crossed. It is a list of
// key=value pairs separated by "; ", always in this order:
//
//	ehbp=rfc9458 | ehbp=none
//	    Whether the request and response bodies were sealed end to end with
//	    RFC 9458 EHBP (SPEC-054), or travelled as plain HTTPS.
//	attestation=client-verify
//	    The TEE route publishes an Intel TDX attestation bundle at
//	    /v1/ehbp/attestation. The gateway never claims that it is verified
//	    (SPEC-054 §1, A1): only a client that checks the quote and event log
//	    itself may treat it as verified. Client SDKs that do so may rewrite
//	    this pair to attestation=verified locally.
//	upstream=tls-unmeasured
//	    Inside the enclave the decrypted request is forwarded over TLS to an
//	    inference host whose code is not measured. This is the only value
//	    until GPU-TEE attestation (malibu-core#18) is live; the reserved
//	    value is upstream=gpu-tee-attested.
//
// The header carries no host names, supplier names or other identifiers.
// Responses from any other route never carry it, and an upstream copy is
// dropped (isUpstreamMalibuResponseHeaderDropped).
const malibuTEEHeader = "X-Malibu-TEE"

const (
	malibuTEESealed   = "ehbp=rfc9458"
	malibuTEEUnsealed = "ehbp=none"
	malibuTEETail     = "; attestation=client-verify; upstream=tls-unmeasured"
)

// malibuTEEHeaderValue returns the X-Malibu-TEE value for a TEE-route
// response; sealed reports whether the body was EHBP-encrypted.
func malibuTEEHeaderValue(sealed bool) string {
	if sealed {
		return malibuTEESealed + malibuTEETail
	}
	return malibuTEEUnsealed + malibuTEETail
}

// isTEERouteLeg reports whether baseURL is a leg of modelCfg's TEE route: the
// model is TEE-routed and the leg has the scheme and host of its EHBP
// upstream (the same test privacyTargets applies).
func isTEERouteLeg(modelCfg config.RouterBackendModelConfig, baseURL string) bool {
	if !isTEERoutedModel(modelCfg) {
		return false
	}
	teeURL, err := url.Parse(strings.TrimSpace(modelCfg.EHBPUpstreamURL))
	if err != nil || teeURL.Host == "" {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Scheme, teeURL.Scheme) && strings.EqualFold(u.Host, teeURL.Host)
}

// stampRoutedMalibuTEEHeader sets X-Malibu-TEE: ehbp=none on a plaintext
// routed response when the leg that served it is the model's TEE route, and
// removes any stale copy otherwise. Seller-served responses never qualify.
func (s *Server) stampRoutedMalibuTEEHeader(h http.Header, modelCfg config.RouterBackendModelConfig, endpoint string, sellerServed bool) {
	if h == nil {
		return
	}
	if s != nil && s.cfg.Features.EHBP.Enabled && !sellerServed && isTEERouteLeg(modelCfg, endpoint) {
		h.Set(malibuTEEHeader, malibuTEEHeaderValue(false))
		return
	}
	h.Del(malibuTEEHeader)
}
