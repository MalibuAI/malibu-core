package router

import (
	"net/http"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// X-Malibu-TEE (malibu-core#294) tells the buyer, on every response served by
// a model's attested TEE route, what the request crossed. It is a list of
// key=value pairs separated by "; ". Version 1 sends, in this order:
//
//	v=1
//	    Grammar version. Clients MUST ignore unknown keys and unknown values
//	    and MUST NOT depend on the order of the pairs after v.
//	ehbp=rfc9458 | ehbp=none
//	    Whether the request and response bodies were sealed end to end with
//	    RFC 9458 EHBP (SPEC-054), or travelled as plain HTTPS.
//	attestation=client-verify | attestation=none
//	    client-verify (sealed only): the body was encrypted to a key bound to
//	    the route's Intel TDX attestation at /v1/ehbp/attestation, so a
//	    client that checks the quote and event log itself learns where its
//	    plaintext could be read. The gateway never claims that it is
//	    verified (SPEC-054 §1, A1). none (plain HTTPS): the plaintext crossed
//	    the gateway, so the route's attestation says nothing about this
//	    request's path.
//	upstream=tls-unmeasured | upstream=gpu-tee-attested
//	    tls-unmeasured: inside the enclave the decrypted request is forwarded
//	    over TLS to an inference host whose code is not measured.
//	    gpu-tee-attested (sealed only, malibu-core#18): tee-router sent the
//	    request, encrypted, only to a backend instance whose CPU TEE quote
//	    and GPU evidence it verified against the measured upstream policy
//	    with a fresh nonce. The response then also carries
//	    X-Malibu-Upstream-Evidence: sha256:<hex>, and the same digest inside
//	    the sealed body; GET /v1/ehbp/upstream-evidence/sha256:<hex> returns
//	    the evidence so the client can verify the backend hop itself.
//
// The header carries no host names, supplier names or other identifiers.
// Responses from any other route never carry it, and an upstream copy is
// dropped (isUpstreamMalibuResponseHeaderDropped).
const malibuTEEHeader = "X-Malibu-TEE"

const (
	malibuTEESealed            = "v=1; ehbp=rfc9458; attestation=client-verify; upstream=tls-unmeasured"
	malibuTEESealedGPUAttested = "v=1; ehbp=rfc9458; attestation=client-verify; upstream=gpu-tee-attested"
	malibuTEEUnsealed          = "v=1; ehbp=none; attestation=none; upstream=tls-unmeasured"
)

// malibuTEEHeaderValue returns the X-Malibu-TEE value for a TEE-route
// response; sealed reports whether the body was EHBP-encrypted.
func malibuTEEHeaderValue(sealed bool) string {
	return malibuTEEHeaderValueFor(sealed, false)
}

// malibuTEEHeaderValueFor is malibuTEEHeaderValue with the upstream hop:
// upstreamAttested counts only for a sealed response.
func malibuTEEHeaderValueFor(sealed, upstreamAttested bool) string {
	if sealed && upstreamAttested {
		return malibuTEESealedGPUAttested
	}
	if sealed {
		return malibuTEESealed
	}
	return malibuTEEUnsealed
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
