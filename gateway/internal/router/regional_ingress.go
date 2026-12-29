package router

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"strings"
	"sync"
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

	// Bounds for speculative API-key lookups on regional ingress so fake mp_
	// tokens cannot saturate the shared SQLite read-only connection pool.
	maxRegionalBearerLookupBytes = 512
	regionalKeyLookupTimeout     = 500 * time.Millisecond
	regionalKeyLookupMaxInFlight = 2
	regionalNegCacheTTL          = 15 * time.Second
	regionalNegCacheMaxEntries   = 4096
	regionalPosCacheTTL          = 10 * time.Second
	regionalPosCacheMaxEntries   = 4096

	// Switch-hold keys and caps for regional ingress. NUL separators prevent
	// collisions with IP or CIDR strings returned by signupIPKey.
	switchRegionalPrefix             = "regional\x00"
	switchRegionalKeylessClientKey   = "regional\x00keyless"
	switchRegionalKeylessMaxHeld     = 64
	switchRegionalKeylessMaxForwards = 128
	switchRegionalKeylessMaxBodies   = 32 << 20

	// Aggregate regional caps keep regional traffic from exhausting the global
	// switch-hold buffers (512 held / 1024 forwards / 128 MiB bodies).
	switchRegionalMaxHeld     = 384
	switchRegionalMaxForwards = 768
	switchRegionalMaxBodies   = 96 << 20
)

type localAPIKeyValidator interface {
	ValidateAPIKeyHashLocal(ctx context.Context, keyHash []byte) (storage.KeyValidation, bool, error)
}

type regionalNegativeKeyCache struct {
	mu      sync.Mutex
	entries map[[32]byte]time.Time
}

func newRegionalNegativeKeyCache() *regionalNegativeKeyCache {
	return &regionalNegativeKeyCache{entries: make(map[[32]byte]time.Time)}
}

func (c *regionalNegativeKeyCache) has(digest [32]byte, now time.Time) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	exp, ok := c.entries[digest]
	if ok && !now.Before(exp) {
		delete(c.entries, digest)
		ok = false
	}
	c.mu.Unlock()
	return ok
}

func (c *regionalNegativeKeyCache) add(digest [32]byte, now time.Time) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[digest]; !exists && len(c.entries) >= regionalNegCacheMaxEntries {
		for k, exp := range c.entries {
			if !now.Before(exp) {
				delete(c.entries, k)
			}
		}
		for len(c.entries) >= regionalNegCacheMaxEntries {
			var oldestKey [32]byte
			var oldestExp time.Time
			first := true
			for k, exp := range c.entries {
				if first || exp.Before(oldestExp) {
					oldestKey, oldestExp, first = k, exp, false
				}
			}
			delete(c.entries, oldestKey)
		}
	}
	c.entries[digest] = now.Add(regionalNegCacheTTL)
}

type regionalPosEntry struct {
	keyID     string
	accountID string
	expiresAt time.Time
}

type regionalPositiveKeyCache struct {
	mu      sync.Mutex
	entries map[[32]byte]regionalPosEntry
}

func newRegionalPositiveKeyCache() *regionalPositiveKeyCache {
	return &regionalPositiveKeyCache{entries: make(map[[32]byte]regionalPosEntry)}
}

func (c *regionalPositiveKeyCache) get(digest [32]byte, now time.Time) (storage.KeyValidation, bool) {
	if c == nil {
		return storage.KeyValidation{}, false
	}
	c.mu.Lock()
	e, ok := c.entries[digest]
	if ok && !now.Before(e.expiresAt) {
		delete(c.entries, digest)
		ok = false
	}
	c.mu.Unlock()
	if !ok {
		return storage.KeyValidation{}, false
	}
	return storage.KeyValidation{KeyID: e.keyID, AccountID: e.accountID, Active: true}, true
}

func (c *regionalPositiveKeyCache) add(digest [32]byte, v storage.KeyValidation, now time.Time) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[digest]; !exists && len(c.entries) >= regionalPosCacheMaxEntries {
		for k, e := range c.entries {
			if !now.Before(e.expiresAt) {
				delete(c.entries, k)
			}
		}
		for len(c.entries) >= regionalPosCacheMaxEntries {
			var oldestKey [32]byte
			var oldestExp time.Time
			first := true
			for k, e := range c.entries {
				if first || e.expiresAt.Before(oldestExp) {
					oldestKey, oldestExp, first = k, e.expiresAt, false
				}
			}
			delete(c.entries, oldestKey)
		}
	}
	c.entries[digest] = regionalPosEntry{
		keyID:     v.KeyID,
		accountID: v.AccountID,
		expiresAt: now.Add(regionalPosCacheTTL),
	}
}

func isRegionalSwitchKey(key string) bool {
	return strings.HasPrefix(key, switchRegionalPrefix)
}

// isTrustedRegionalIngress reports whether r arrived from a configured trusted
// proxy peer and carries the single exact header value X-Malibu-Ingress: regional.
func (s *Server) isTrustedRegionalIngress(r *http.Request) bool {
	if s == nil || r == nil || !s.requestFromTrustedProxy(r) {
		return false
	}
	vals := r.Header.Values(malibuIngressHeader)
	return len(vals) == 1 && vals[0] == malibuIngressRegional
}

func extractRegionalCandidateToken(r *http.Request) (string, bool) {
	authVals := r.Header.Values("Authorization")
	xAPIVals := r.Header.Values("X-Api-Key")
	if len(authVals) == 1 && len(xAPIVals) == 0 {
		tok, ok := extractBearerToken(authVals[0])
		return tok, ok
	}
	// Anthropic SDK clients send X-Api-Key on /v1/messages*.
	if len(authVals) == 0 && len(xAPIVals) == 1 &&
		(r.URL.Path == "/v1/messages" || r.URL.Path == "/v1/messages/count_tokens") {
		tok := strings.TrimSpace(xAPIVals[0])
		return tok, tok != ""
	}
	return "", false
}

// resolveVerifiedRegionalKey authenticates a single buyer API key for regional
// rate-limit and switch-hold bucketing. Unverified, seller, wallet-session,
// revoked, blocked, inactive, ambiguous, non-local handoff, or contended
// lookups return false so callers fall back to the shared bounded keyless
// regional bucket instead of trusting client strings or stalling SQLite/RPCs.
func (s *Server) resolveVerifiedRegionalKey(r *http.Request) (storage.KeyValidation, bool) {
	if s == nil || r == nil {
		return storage.KeyValidation{}, false
	}
	// Never trigger a cross-machine handoff RPC for speculative bucketing.
	if s.replicationFence.hooks.Answers != nil && s.replicationFence.hooks.Answers.HandedOver() {
		return storage.KeyValidation{}, false
	}
	token, ok := extractRegionalCandidateToken(r)
	if !ok || token == "" || len(token) > maxRegionalBearerLookupBytes {
		return storage.KeyValidation{}, false
	}
	if sellermarket.IsSellerAPIKey(token) || strings.HasPrefix(token, walletSessionBearerPrefix) {
		return storage.KeyValidation{}, false
	}
	if prefix := s.keyMgr.Prefix(); prefix != "" && !strings.HasPrefix(token, prefix) {
		return storage.KeyValidation{}, false
	}
	store := s.readStore()
	if store == nil {
		return storage.KeyValidation{}, false
	}
	now := s.now()
	keyHash := s.keyMgr.Hash(token)
	digest := sha256.Sum256(keyHash)
	if v, ok := s.regionalPosCache.get(digest, now); ok {
		return v, true
	}
	if s.regionalNegCache.has(digest, now) {
		return storage.KeyValidation{}, false
	}
	if s.regionalKeyLookupSem != nil {
		select {
		case s.regionalKeyLookupSem <- struct{}{}:
			defer func() { <-s.regionalKeyLookupSem }()
		default:
			return storage.KeyValidation{}, false
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), regionalKeyLookupTimeout)
	defer cancel()
	var (
		v   storage.KeyValidation
		err error
	)
	if lv, ok := store.(localAPIKeyValidator); ok {
		var isLocal bool
		v, isLocal, err = lv.ValidateAPIKeyHashLocal(ctx, keyHash)
		if !isLocal {
			return storage.KeyValidation{}, false
		}
	} else {
		v, err = store.ValidateAPIKeyHash(ctx, keyHash)
	}
	if err != nil {
		// Cache only permanent missing-key lookups; transient DB/context errors
		// must never downgrade valid buyers into the keyless bucket.
		if errors.Is(err, storage.ErrNotFound) {
			s.regionalNegCache.add(digest, s.now())
		}
		return storage.KeyValidation{}, false
	}
	if !v.Active || v.KeyStatus == "revoked" || v.AccountStatus == "blocked" ||
		(v.KeyID == "" && v.AccountID == "") {
		if v.KeyStatus == "revoked" {
			s.regionalNegCache.add(digest, s.now())
		}
		return storage.KeyValidation{}, false
	}
	s.regionalPosCache.add(digest, v, s.now())
	return v, true
}

// publicReadRateDecision applies rate limits for /v1/ehbp/attestation,
// /v1/ehbp/upstream-evidence/*, and keyless /v1/models. Main-site behavior
// (absent or untrusted X-Malibu-Ingress) stays on s.publicStatsLimits per IP.
// Trusted regional ingress uses isolated limiters so main-site IP churn and
// regional key churn cannot evict each other or the fixed keyless buckets.
func (s *Server) publicReadRateDecision(r *http.Request, path, verifiedKeyID string, now time.Time) publicStatsRateDecision {
	if s == nil {
		return publicStatsRateDecision{Admitted: true}
	}
	if s.isTrustedRegionalIngress(r) {
		if verifiedKeyID != "" {
			lim := s.regionalStatsLimits
			if lim == nil {
				return publicStatsRateDecision{Admitted: true}
			}
			return lim.allowWithLimit("regional\x00key\x00"+verifiedKeyID+"\x00"+path, now, publicStatsRPM)
		}
		lim := s.regionalKeylessLimits
		if lim == nil {
			return publicStatsRateDecision{Admitted: true}
		}
		limit := publicStatsRPM
		switch path {
		case ehbpAttestationPath:
			limit = regionalAttestationKeylessRPM
		case "/v1/models":
			limit = regionalPublicModelsKeylessRPM
		}
		return lim.allowWithLimit("regional\x00keyless\x00"+path, now, limit)
	}
	if s.publicStatsLimits == nil {
		return publicStatsRateDecision{Admitted: true}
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
