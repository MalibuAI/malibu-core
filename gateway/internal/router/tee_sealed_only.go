package router

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/gatedkey"
)

// With features.ehbp.tee_sealed_only on, a "-tee" model is served only sealed (EHBP, RFC 9458) to its attested TEE
// route, never as plain HTTPS and never by any other leg, whatever trust
// header the client sends. The gateway is measured code, but the models
// YAML that says which models are TEE-routed is not measured; so the slug
// itself is the commitment: a model whose id, alias or requested name ends
// in "-tee" must be TEE-routed, and a plaintext request for it is refused
// before any routing decision. Only buyer-facing names count: upstream_id
// is the backend's own model name (a backend may call a model "-TEE" while
// the route is a plain, non-TEE product), so it does not make a route
// TEE-only; an explicit TEE route (ehbp_enabled with ehbp_upstream_url)
// does, whatever its names.
const (
	teeSlugSuffix         = "-tee"
	errCodeEHBPRequired   = "ehbp_required"
	errCodeTEERouteAbsent = "tee_route_unavailable"
)

func isTEESlug(model string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(model)), teeSlugSuffix)
}

// modelConfigIsTEEOnly reports whether m must be served only by its TEE route:
// it is TEE-routed, or its id or an alias ends in "-tee". upstream_id is not
// considered (see above).
func modelConfigIsTEEOnly(m config.RouterBackendModelConfig) bool {
	if isTEERoutedModel(m) || isTEESlug(m.ID) {
		return true
	}
	for _, a := range m.Aliases {
		if isTEESlug(a) {
			return true
		}
	}
	return false
}

// teeSealedOnlyEnabled reports whether features.ehbp.tee_sealed_only is on.
func (s *Server) teeSealedOnlyEnabled() bool {
	return s != nil && s.cfg.Features.EHBP.TEESealedOnly
}

// modelEntryRequiresEHBP reports whether a listed GET /v1/models ID refuses
// plaintext requests with 400 ehbp_required when features.ehbp.enabled is on.
// Reuses the same pure (no-I/O) checks as modelRequiresSealedTEE without
// calling resolveReasoningModelAlias, which may fetch coordinator metadata.
func (s *Server) modelEntryRequiresEHBP(id string) bool {
	if s == nil || !s.cfg.Features.EHBP.Enabled {
		return false
	}
	if s.resolvesToGatedModelNoIO(id) {
		return true
	}
	if !s.teeSealedOnlyEnabled() {
		return false
	}
	if isTEESlug(id) {
		return true
	}
	if s.routerBackend != nil {
		if m, ok := s.routerBackend.matchModel(id); ok && modelConfigIsTEEOnly(m) {
			return true
		}
	}
	return false
}

// modelRequiresSealedTEE reports whether a plaintext request for model must be
// refused: features.ehbp.tee_sealed_only is on and the name is a -tee slug,
// or it resolves (directly or through a reasoning alias) to a TEE-only route.
func (s *Server) modelRequiresSealedTEE(ctx context.Context, model string) bool {
	// A gated-key model is served only by its tee-router route, whatever
	// the sealed-only setting or the models configuration says.
	if s.resolvesToGatedModel(ctx, model) {
		return true
	}
	if !s.teeSealedOnlyEnabled() {
		return false
	}
	if isTEESlug(model) {
		return true
	}
	if s == nil || s.routerBackend == nil {
		return false
	}
	if m, ok := s.routerBackend.matchModel(model); ok && modelConfigIsTEEOnly(m) {
		return true
	}
	if base, _, ok := s.resolveReasoningModelAlias(ctx, model); ok {
		if isTEESlug(base) {
			return true
		}
		if m, ok := s.routerBackend.matchModel(base); ok && modelConfigIsTEEOnly(m) {
			return true
		}
	}
	return false
}

func writeEHBPRequired(w http.ResponseWriter) {
	writeError(w, http.StatusBadRequest, "invalid_request_error", errCodeEHBPRequired, "This model is served only over EHBP, sealed to its attested TEE; plain HTTPS requests are refused")
}

// upstreamAttestedFromTEERouter reports whether tee-router served the response
// through a verified GPU-TEE backend and named the evidence.
func upstreamAttestedFromTEERouter(h http.Header) (string, bool) {
	if strings.TrimSpace(h.Get(teeRouterUpstreamAttestationHeader)) != teeRouterUpstreamAttestedValue {
		return "", false
	}
	digest := strings.TrimSpace(h.Get(teeRouterUpstreamEvidenceHeader))
	if _, ok := parseUpstreamEvidenceDigest(digest); !ok {
		return "", false
	}
	return digest, true
}

const (
	teeRouterUpstreamAttestationHeader = "X-Malibu-Upstream-Attestation"
	teeRouterUpstreamEvidenceHeader    = "X-Malibu-Upstream-Evidence"
	teeRouterUpstreamAttestedValue     = "gpu-tee-attested"
	upstreamEvidencePathPrefix         = "/v1/ehbp/upstream-evidence/"
	upstreamEvidenceMaxBytes           = 1 << 20
	upstreamEvidenceTimeout            = 10 * time.Second
)

func parseUpstreamEvidenceDigest(s string) ([32]byte, bool) {
	var out [32]byte
	hexPart, ok := strings.CutPrefix(s, "sha256:")
	if !ok || len(hexPart) != 64 || strings.ToLower(hexPart) != hexPart {
		return out, false
	}
	b, err := hex.DecodeString(hexPart)
	if err != nil {
		return out, false
	}
	copy(out[:], b)
	return out, true
}

// handleUpstreamEvidence passes GET /v1/ehbp/upstream-evidence/sha256:<hex>
// through to the TEE route's tee-router (selected like /v1/ehbp/attestation).
// It needs a Malibu API key.
// The bundle is content-addressed: the gateway checks its hash before
// relaying it, and the client must check it again.
func (s *Server) handleUpstreamEvidence(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !s.cfg.Features.EHBP.Enabled {
		writeError(w, http.StatusNotFound, "not_found", "ehbp_disabled", "EHBP is disabled")
		return
	}
	// The bundle identifies the backend platform; only API-key holders (the
	// buyers who received a digest) may fetch it.
	validation, ok := s.requireBearer(w, r)
	if !ok {
		return
	}
	digestStr := strings.TrimPrefix(r.URL.Path, upstreamEvidencePathPrefix)
	digest, ok := parseUpstreamEvidenceDigest(digestStr)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_evidence_digest", "Evidence digest must be sha256:<64 lowercase hex>")
		return
	}
	if s.publicStatsLimits != nil || s.regionalStatsLimits != nil || s.regionalKeylessLimits != nil {
		decision := s.publicReadRateDecision(r, upstreamEvidencePathPrefix, validation.KeyID, s.now())
		if !decision.Admitted {
			w.Header().Set("Retry-After", strconv.Itoa(max(1, decision.RetryAfterSeconds)))
			writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many evidence requests")
			return
		}
	}
	m, isTEE, err := s.matchEHBPTEEModel(r.Context(), ehbpInboundModel(r))
	if err != nil {
		writeServiceUnavailable(w, r, writeError)
		return
	}
	if !isTEE {
		writeError(w, http.StatusNotFound, "not_found", "upstream_evidence_route_absent", "No TEE EHBP model is configured for this model")
		return
	}
	status, body, err := s.fetchUpstreamEvidence(r.Context(), m, digestStr)
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "upstream_evidence_unavailable", "Verification evidence unavailable")
		return
	}
	if status == http.StatusNotFound {
		writeError(w, http.StatusNotFound, "not_found", "upstream_evidence_not_found", "Evidence is no longer held; it is kept for one hour after last use")
		return
	}
	sum := sha256.Sum256(body)
	if subtle.ConstantTimeCompare(sum[:], digest[:]) != 1 {
		writeError(w, http.StatusBadGateway, "api_error", "upstream_evidence_unavailable", "Verification evidence unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// fetchUpstreamEvidence returns (200, body) or (404, nil); anything else is
// an error.
func (s *Server) fetchUpstreamEvidence(ctx context.Context, m config.RouterBackendModelConfig, digest string) (int, []byte, error) {
	reqCtx, cancel := context.WithTimeout(ctx, upstreamEvidenceTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, strings.TrimRight(m.EHBPUpstreamURL, "/")+upstreamEvidencePathPrefix+digest, nil)
	if err != nil {
		return 0, nil, err
	}
	if token := strings.TrimSpace(m.EHBPInboundToken); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := s.ehbpNoRedirectClient().Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return http.StatusNotFound, nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return 0, nil, errEHBPAttestationUpstream
	}
	if mt, _, mtErr := mime.ParseMediaType(resp.Header.Get("Content-Type")); mtErr != nil || mt != "application/json" {
		return 0, nil, errEHBPAttestationUpstream
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, upstreamEvidenceMaxBytes+1))
	if err != nil || len(body) > upstreamEvidenceMaxBytes {
		return 0, nil, errEHBPAttestationUpstream
	}
	return http.StatusOK, body, nil
}

// resolvesToGatedModelNoIO checks the gated-key model list using only local
// in-memory state (never calling resolveReasoningModelAlias or doing network I/O).
func (s *Server) resolvesToGatedModelNoIO(model string) bool {
	if gatedkey.ModelListed(model) {
		return true
	}
	if s == nil {
		return false
	}
	if s.routerBackend != nil {
		if m, ok := s.routerBackend.matchModel(model); ok && gatedkey.ModelListed(m.ID) {
			return true
		}
	}
	// An effort suffix on a listed id counts even when no route or
	// coordinator listing would resolve it.
	if base, _, ok := config.ParseReasoningEffortAlias(model); ok && gatedkey.ModelListed(base) {
		return true
	}
	return false
}

// resolvesToGatedModel reports whether model names a gated-key model
// directly, through a models-configuration alias, or through a reasoning
// alias. Such a model is served only by its tee-router route.
func (s *Server) resolvesToGatedModel(ctx context.Context, model string) bool {
	if s.resolvesToGatedModelNoIO(model) {
		return true
	}
	if s == nil {
		return false
	}
	if base, _, ok := s.resolveReasoningModelAlias(ctx, model); ok {
		if gatedkey.ModelListed(base) {
			return true
		}
		if s.routerBackend != nil {
			if m, ok := s.routerBackend.matchModel(base); ok && gatedkey.ModelListed(m.ID) {
				return true
			}
		}
	}
	return false
}
