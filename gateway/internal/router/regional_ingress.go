package router

import (
	"net/http"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/sellermarket"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

const (
	// malibuIngressHeader is stripped by Caddy on the main and ops sites and
	// unconditionally set to malibuIngressRegional on the regional API site.
	// The gateway trusts it only when the peer IP is in proxy.trusted_cidrs.
	malibuIngressHeader   = "X-Malibu-Ingress"
	malibuIngressRegional = "regional"

	// Keyless regional read budgets are higher than the per-IP default (60 RPM)
	// because all buyers behind the regional L4 proxy share one peer IP, while
	// remaining bounded so abuse still returns 429 with Retry-After. Both
	// endpoints are backed by short-TTL in-memory caches/coalescers.
	regionalAttestationKeylessRPM  = 600
	regionalPublicModelsKeylessRPM = 600

	// Bounded bearer length before HMAC/DB lookup on public regional endpoints.
	maxRegionalBearerLookupBytes = 512

	// Switch-hold client key for keyless or unauthenticated regional requests.
	// Uses NUL separators so it can never collide with an IP or CIDR string.
	switchRegionalKeylessClientKey   = "regional\x00keyless"
	switchRegionalKeylessMaxHeld     = 64
	switchRegionalKeylessMaxForwards = 128
	switchRegionalKeylessMaxBodies   = 32 << 20
)

// isTrustedRegionalIngress reports whether r arrived from a configured trusted
// proxy peer and carries the single exact header value X-Malibu-Ingress: regional.
func (s *Server) isTrustedRegionalIngress(r *http.Request) bool {
	if s == nil || r == nil || !s.requestFromTrustedProxy(r) {
		return false
	}
	vals := r.Header.Values(malibuIngressHeader)
	return len(vals) == 1 && vals[0] == malibuIngressRegional
}

// resolveVerifiedRegionalKey authenticates a single Authorization: Bearer API
// key for regional rate-limit and switch-hold bucketing. Unverified, seller,
// wallet-session, revoked, blocked, inactive, or ambiguous tokens return false
// so callers fall back to the shared bounded keyless regional bucket instead of
// trusting client-supplied strings.
func (s *Server) resolveVerifiedRegionalKey(r *http.Request) (storage.KeyValidation, bool) {
	if s == nil || r == nil {
		return storage.KeyValidation{}, false
	}
	authVals := r.Header.Values("Authorization")
	if len(authVals) != 1 {
		return storage.KeyValidation{}, false
	}
	token, ok := extractBearerToken(authVals[0])
	if !ok || token == "" || len(token) > maxRegionalBearerLookupBytes {
		return storage.KeyValidation{}, false
	}
	if sellermarket.IsSellerAPIKey(token) || strings.HasPrefix(token, walletSessionBearerPrefix) {
		return storage.KeyValidation{}, false
	}
	store := s.readStore()
	if store == nil {
		return storage.KeyValidation{}, false
	}
	v, err := s.keyMgr.Validate(r.Context(), store, token)
	if err != nil || !v.Active || v.KeyStatus == "revoked" || v.AccountStatus == "blocked" {
		return storage.KeyValidation{}, false
	}
	if v.KeyID == "" && v.AccountID == "" {
		return storage.KeyValidation{}, false
	}
	return v, true
}

// publicReadRateDecision applies publicStatsLimits for /v1/ehbp/attestation,
// /v1/ehbp/upstream-evidence/*, and keyless /v1/models. On the main site
// (untrusted or absent X-Malibu-Ingress), behavior is unchanged (per-IP, 60 RPM).
// On trusted regional ingress, authenticated keys get their own 60 RPM bucket
// keyed by verified KeyID, and keyless/unverified requests share a bounded
// higher keyless regional bucket.
func (s *Server) publicReadRateDecision(r *http.Request, path, verifiedKeyID string, now time.Time) publicStatsRateDecision {
	if s == nil || s.publicStatsLimits == nil {
		return publicStatsRateDecision{Admitted: true}
	}
	if s.isTrustedRegionalIngress(r) {
		if verifiedKeyID != "" {
			return s.publicStatsLimits.allowWithLimit("regional\x00key\x00"+verifiedKeyID+"\x00"+path, now, publicStatsRPM)
		}
		limit := publicStatsRPM
		switch path {
		case ehbpAttestationPath:
			limit = regionalAttestationKeylessRPM
		case "/v1/models":
			limit = regionalPublicModelsKeylessRPM
		}
		return s.publicStatsLimits.allowWithLimit("regional\x00keyless\x00"+path, now, limit)
	}
	ip := s.clientIP(r)
	if ip == "" {
		ip = "unknown"
	}
	return s.publicStatsLimits.allow(ip+"|"+path, now)
}

func switchClientLimits(key string) (maxHeld, maxForwards int, maxBodies int64) {
	if key == switchRegionalKeylessClientKey {
		return switchRegionalKeylessMaxHeld, switchRegionalKeylessMaxForwards, switchRegionalKeylessMaxBodies
	}
	return switchClientMaxHeld, switchClientMaxForwards, switchClientMaxBodies
}
