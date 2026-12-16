package router

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// X-Malibu-Trust (SPEC-006 §5.4.7, malibu-core#40) selects a trust tier
// orthogonally to the model id, so an unmodified OpenAI or Anthropic SDK can
// ask for a tier with one header:
//
//   - standard: today's routing (absent header means standard).
//   - zdr: only routed legs an operator flagged zdr: true, or the model's
//     attested TEE route. Never the provider fleet.
//   - relay-blind: the SPEC-049 privacy class (X-MacProvider-Privacy-Mode:
//     relay_blind_required). A plaintext body fails closed.
//   - tee: only the model's attested TEE route; a base model id resolves to
//     its "-tee" route. Never the fleet, never a non-TEE leg.
//
// Every tier other than standard fails closed with 400
// privacy_mode_unsatisfied rather than routing outside the tier.
const (
	malibuTrustHeader = "X-Malibu-Trust"

	trustTierStandard   = "standard"
	trustTierZDR        = "zdr"
	trustTierRelayBlind = "relay-blind"
	trustTierTEE        = "tee"

	invalidTrustHeader = "invalid_trust_header"
	teeModelSuffix     = "-tee"
)

type malibuTrustContextKey struct{}

func withTrustTier(ctx context.Context, tier string) context.Context {
	if tier == "" || tier == trustTierStandard {
		return ctx
	}
	return context.WithValue(ctx, malibuTrustContextKey{}, tier)
}

func trustTierFromContext(ctx context.Context) string {
	if ctx == nil {
		return trustTierStandard
	}
	if v, _ := ctx.Value(malibuTrustContextKey{}).(string); v != "" {
		return v
	}
	return trustTierStandard
}

// trustTierRequiresRoutedTier reports whether the tier may only be served by
// gateway routed legs (never the provider fleet or the coordinator).
func trustTierRequiresRoutedTier(tier string) bool {
	return tier == trustTierTEE || tier == trustTierZDR
}

// normalizeDefaultTrustTier validates a per-API-key default_trust_tier value.
// Empty string normalizes to "standard". Unknown values fail closed.
func normalizeDefaultTrustTier(raw string) (string, bool) {
	switch raw {
	case "", trustTierStandard:
		return trustTierStandard, true
	case trustTierZDR, trustTierRelayBlind, trustTierTEE:
		return raw, true
	default:
		return "", false
	}
}

// parseExplicitMalibuTrustHeader validates X-Malibu-Trust fail-closed and
// reports whether the header was explicitly supplied on the request.
func parseExplicitMalibuTrustHeader(r *http.Request) (tier string, present bool, errCode, errMsg string) {
	if r == nil {
		return trustTierStandard, false, "", ""
	}
	vals := r.Header.Values(malibuTrustHeader)
	if len(vals) == 0 {
		return trustTierStandard, false, "", ""
	}
	if len(vals) > 1 {
		return "", true, invalidTrustHeader, "X-Malibu-Trust must be provided at most once"
	}
	switch v := strings.ToLower(strings.TrimSpace(vals[0])); v {
	case trustTierStandard, trustTierZDR, trustTierRelayBlind, trustTierTEE:
		return v, true, "", ""
	default:
		return "", true, invalidTrustHeader, "X-Malibu-Trust must be one of: standard, zdr, relay-blind, tee"
	}
}

// parseMalibuTrustHeader validates X-Malibu-Trust fail-closed. Absent returns
// standard. A repeated, empty or unknown value is 400 invalid_trust_header.
func parseMalibuTrustHeader(r *http.Request) (tier, errCode, errMsg string) {
	tier, _, errCode, errMsg = parseExplicitMalibuTrustHeader(r)
	return tier, errCode, errMsg
}

// resolveRequestTrustTier resolves the effective trust tier for a request per
// SPEC-006 §5.4.7 and SPEC-052-R006: an explicit X-Malibu-Trust header
// overrides the key's default_trust_tier for that request (including explicit
// "standard" — default_trust_tier is a per-key default for headerless SDK
// requests, not a mandatory floor; keyRotationBlocked prevents a rotation from
// silently dropping a non-standard default). When X-Malibu-Trust is absent on
// an authenticated bearer key request, the key's default_trust_tier is applied
// (syncing from the coordinator fail-closed with 503 if the mirror is unsynced).
func (s *Server) resolveRequestTrustTier(r *http.Request, bearer *storage.KeyValidation) (tier string, status int, errType, errCode, errMsg string) {
	tier, present, code, msg := parseExplicitMalibuTrustHeader(r)
	if code != "" {
		return "", http.StatusBadRequest, "invalid_request_error", code, msg
	}
	if present {
		return tier, 0, "", "", ""
	}
	if bearer == nil || bearer.KeyID == "" {
		return trustTierStandard, 0, "", "", ""
	}
	if err := s.syncKeyAllowedModels(r.Context(), bearer, requestID(r)); err != nil {
		return "", http.StatusServiceUnavailable, "service_unavailable", "key_budgets_unavailable", "Key budgets are unavailable; retry shortly"
	}
	normTier, ok := normalizeDefaultTrustTier(bearer.DefaultTrustTier)
	if !ok {
		return "", http.StatusServiceUnavailable, "service_unavailable", "key_budgets_unavailable", "Key budgets are unavailable; retry shortly"
	}
	return normTier, 0, "", "", ""
}

// reconcileTrustWithPrivacyMode maps relay-blind onto the SPEC-006-R019
// privacy mode and refuses a contradicting explicit privacy mode or sort.
// It returns the request to continue with, or an error code and message.
func reconcileTrustWithPrivacyMode(r *http.Request, tier, sortMode string) (*http.Request, string, string) {
	mode := strings.ToLower(strings.TrimSpace(r.Header.Get(privacyModeHeader)))
	explicitNonPool := mode != "" && mode != privacyModePool
	switch tier {
	case trustTierRelayBlind:
		if explicitNonPool && mode != privacyModeRelayBlindRequired {
			return r, invalidTrustHeader, "X-Malibu-Trust: relay-blind conflicts with X-MacProvider-Privacy-Mode"
		}
		if sortMode == sortModePrivacy {
			return r, invalidTrustHeader, "X-Malibu-Trust: relay-blind conflicts with X-Malibu-Sort: privacy"
		}
		if mode != privacyModeRelayBlindRequired {
			r = r.Clone(r.Context())
			r.Header.Set(privacyModeHeader, privacyModeRelayBlindRequired)
		}
	case trustTierTEE, trustTierZDR:
		if explicitNonPool {
			return r, invalidTrustHeader, "X-Malibu-Trust: " + tier + " conflicts with X-MacProvider-Privacy-Mode"
		}
	}
	return r, "", ""
}

// teeRouteFor returns the attested TEE route serving model: model itself when
// it is a TEE route, else its "-tee" sibling when that is one.
func (s *Server) teeRouteFor(model string) (string, bool) {
	model = strings.TrimSpace(model)
	if model == "" {
		return "", false
	}
	if s.teeRouteServable(model) {
		return model, true
	}
	if strings.HasSuffix(strings.ToLower(model), teeModelSuffix) || s.routerBackend == nil {
		return "", false
	}
	// The sibling is the canonical id of the buyer's model plus "-tee" and
	// must match a route of exactly that id: alias normalisation must not
	// resolve it to (and bill) another entry's TEE route.
	// A base the router does not serve is canonicalised only through the
	// exact public-id table and one stripped "malibu/" prefix, never the full
	// alias normalisation.
	base := model
	if baseCfg, ok := s.routerBackend.matchModel(model); ok {
		base = strings.TrimSpace(baseCfg.ID)
	} else if config.IsPoolModelID(config.StripMalibuModelPrefix(model)) {
		return "", false
	} else if key, ok := s.policy().CatalogKeyForPublicModelID(model); ok {
		base = key
	} else {
		base = strings.TrimPrefix(strings.TrimSpace(model), "malibu/")
	}
	sibling := base + teeModelSuffix
	sibCfg, ok := s.routerBackend.matchModel(sibling)
	if !ok || !strings.EqualFold(strings.TrimSpace(sibCfg.ID), sibling) || !s.teeRouteServable(sibCfg.ID) {
		return "", false
	}
	return sibCfg.ID, true
}

// teeRouteServable reports whether model is an attested TEE route that has at
// least one leg the tee filter would keep, so a models array drops (rather
// than aborts on) a TEE route with no servable leg.
func (s *Server) teeRouteServable(model string) bool {
	if !s.isAttestedTEERoute(model) || s.routerBackend == nil {
		return false
	}
	modelCfg, ok := s.routerBackend.matchModel(model)
	if !ok {
		return false
	}
	_, ok = s.trustTargets(trustTierTEE, modelCfg, s.routerBackend.upstreamsFor(modelCfg))
	return ok
}

// zdrRouteFor returns the route serving model under zdr: model itself when it
// has a zdr-eligible leg, else its attested "-tee" route.
func (s *Server) zdrRouteFor(model string) (string, bool) {
	model = strings.TrimSpace(model)
	if model == "" || s == nil || s.routerBackend == nil {
		return "", false
	}
	if modelCfg, ok := s.routerBackend.matchModel(model); ok {
		if _, ok := s.trustTargets(trustTierZDR, modelCfg, s.routerBackend.upstreamsFor(modelCfg)); ok {
			return model, true
		}
	}
	return s.teeRouteFor(model)
}

// filterTrustCandidates maps each candidate onto the route that serves it in
// tier and drops candidates with none. Standard and relay-blind are unchanged.
func (s *Server) filterTrustCandidates(candidates []string, tier string) []string {
	resolved := make([]resolvedChatCandidate, len(candidates))
	for i, cand := range candidates {
		resolved[i] = resolvedChatCandidate{rawModel: cand, model: cand}
	}
	filtered := s.filterTrustResolvedCandidates(resolved, tier)
	out := make([]string, len(filtered))
	for i, cand := range filtered {
		out[i] = cand.model
	}
	return out
}

// zdrTargets keeps the legs an operator flagged zdr: true plus, when EHBP is
// enabled, the model's TEE route legs. Nothing qualifies by default.
func (s *Server) zdrTargets(modelCfg config.RouterBackendModelConfig, targets []routedUpstreamTarget) []routedUpstreamTarget {
	var teeHost *url.URL
	if s != nil && s.cfg.Features.EHBP.Enabled && isTEERoutedModel(modelCfg) {
		if u, err := url.Parse(strings.TrimSpace(modelCfg.EHBPUpstreamURL)); err == nil && u.Host != "" {
			teeHost = u
		}
	}
	out := make([]routedUpstreamTarget, 0, len(targets))
	for _, t := range targets {
		if t.zdr {
			out = append(out, t)
			continue
		}
		if teeHost == nil {
			continue
		}
		if u, err := url.Parse(t.baseURL); err == nil && strings.EqualFold(u.Scheme, teeHost.Scheme) && strings.EqualFold(u.Host, teeHost.Host) {
			out = append(out, t)
		}
	}
	return out
}

// trustTargets applies the tier's leg filter. ok is false when the tier
// leaves no leg (the caller refuses with privacy_mode_unsatisfied).
func (s *Server) trustTargets(tier string, modelCfg config.RouterBackendModelConfig, targets []routedUpstreamTarget) ([]routedUpstreamTarget, bool) {
	switch tier {
	case trustTierTEE:
		if !s.cfg.Features.EHBP.Enabled {
			return nil, false
		}
		out := privacyTargets(modelCfg, s.trustEquivalentTargets(trustTierTEE, modelCfg, targets))
		return out, len(out) > 0
	case trustTierZDR:
		// A zdr-flagged leg may use the router's looser model equivalence; an
		// unflagged leg qualifies only through the TEE host, and then only
		// under the strict tee equivalence (same upstream as the primary).
		strict := make(map[string]bool)
		for _, t := range s.trustEquivalentTargets(trustTierTEE, modelCfg, targets) {
			strict[t.baseURL+"\x00"+t.upstreamID] = true
		}
		var out []routedUpstreamTarget
		for _, t := range s.zdrTargets(modelCfg, s.trustEquivalentTargets(trustTierZDR, modelCfg, targets)) {
			if t.zdr || strict[t.baseURL+"\x00"+t.upstreamID] {
				out = append(out, t)
			}
		}
		return out, len(out) > 0
	}
	return targets, true
}

// trustEquivalentTargets keeps only legs that serve the model the buyer is
// billed for, judged against the model's real primary leg BEFORE any tier
// filter: the usual equivalence gate (verified_equivalent, equivalent_group,
// strict gating), and then the primary itself or a leg with the primary's
// upstream_id; under zdr also any leg the router's own model equivalence
// accepts. Under tee verified_equivalent alone is not enough: it asserts
// equal output, not that the leg runs inside the TEE. Filtering by
// tier first would let a non-equivalent leg on the right host become the
// primary and serve (and bill) as the requested model.
func (s *Server) trustEquivalentTargets(tier string, modelCfg config.RouterBackendModelConfig, targets []routedUpstreamTarget) []routedUpstreamTarget {
	if len(targets) == 0 {
		return nil
	}
	var eligible []routedUpstreamTarget
	if s != nil && s.routerBackend != nil {
		eligible = s.routerBackend.filterEligibleTargets(modelCfg, targets)
	} else {
		eligible = (*routerBackendManager)(nil).filterEligibleTargets(modelCfg, targets)
	}
	primary := targets[0]
	out := make([]routedUpstreamTarget, 0, len(eligible))
	for i, t := range eligible {
		sameUpstream := strings.EqualFold(strings.TrimSpace(t.upstreamID), strings.TrimSpace(primary.upstreamID))
		switch {
		case i == 0, sameUpstream:
			out = append(out, t)
		case tier == trustTierZDR && areTargetsModelEquivalent(modelCfg, primary, t):
			out = append(out, t)
		}
	}
	return out
}

func trustTierUnsatisfiedMessage(tier string) string {
	switch tier {
	case trustTierTEE:
		return "X-Malibu-Trust: tee requires an attested TEE route for the requested model"
	case trustTierZDR:
		return "X-Malibu-Trust: zdr requires a zero-data-retention route for the requested model"
	case trustTierRelayBlind:
		return "X-Malibu-Trust: relay-blind requires a relay-blind privacy-class envelope"
	}
	return "Requested trust tier is unavailable for this request"
}

// refuseTrustTierForFleet refuses a request whose effective trust tier (from
// X-Malibu-Trust or the authenticated key's default_trust_tier in context) may
// not reach the provider fleet (tee, zdr, or an invalid header). Its sole
// production caller is dispatchRelayBlindChat (invoked from
// handleChatCompletions after resolveRequestTrustTier + withTrustTier). It
// writes the refusal and returns false; standard and relay-blind return true.
func refuseTrustTierForFleet(w http.ResponseWriter, r *http.Request) bool {
	tier, present, code, msg := parseExplicitMalibuTrustHeader(r)
	if code != "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", code, msg)
		return false
	}
	if !present && r != nil {
		tier = trustTierFromContext(r.Context())
	}
	if trustTierRequiresRoutedTier(tier) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", privacyModeUnsatisfied, trustTierUnsatisfiedMessage(tier))
		return false
	}
	return true
}

// refuseMediaTrustTier enforces X-Malibu-Trust and the authenticated
// key's default_trust_tier on the media lanes, which have no TEE,
// zero-data-retention or relay-blind route: only standard proceeds.
// It writes the refusal and returns false otherwise.
func (s *Server) refuseMediaTrustTier(w http.ResponseWriter, r *http.Request, bearer *storage.KeyValidation) bool {
	tier, status, errType, code, msg := s.resolveRequestTrustTier(r, bearer)
	if code != "" {
		writeError(w, status, errType, code, msg)
		return false
	}
	if tier != trustTierStandard {
		writeError(w, http.StatusBadRequest, "invalid_request_error", privacyModeUnsatisfied, "X-Malibu-Trust: "+tier+" is not available for media generation")
		return false
	}
	return true
}
