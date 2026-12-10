package buyer

import (
	mrand "math/rand"
	"net/http"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/pool"
	"github.com/augstar/macprovider-coordinator/internal/routing"
)

const (
	internalPrefixCacheHeader = "X-MacProvider-Internal-Conv-Cache"

	defaultPrefixAffinityTTL        = 30 * time.Minute
	defaultPrefixAffinityMaxEntries = 10000
	maxInternalPrefixKeyLen         = 256
)

func hasPrivacyRoutingHeader(headers http.Header) bool {
	if headers == nil {
		return false
	}
	if len(headers.Values(privacyClassHeader)) > 0 {
		return true
	}
	return strings.TrimSpace(headers.Get(relayBlindExecutionAuthorizationHeader)) != ""
}

func prefixAffinityKey(headers http.Header, model string) (string, bool) {
	if headers == nil || hasPrivacyRoutingHeader(headers) {
		return "", false
	}
	raw := strings.TrimSpace(headers.Get(internalPrefixCacheHeader))
	if !strings.HasPrefix(raw, "conv:") || len(raw) <= len("conv:") || len(raw) > maxInternalPrefixKeyLen {
		return "", false
	}
	modelScope := strings.ToLower(strings.TrimSpace(model))
	if modelScope == "" {
		return "", false
	}
	return raw + "\n" + modelScope, true
}

func (s *Server) prefixSaturationConfig() routing.SaturationConfig {
	return routing.SaturationConfig{
		MaxQueuedPrefillTokens: s.prefixSaturationPrefillTokens,
	}
}

func prefixP2CRNG(requestID, dailyKey string) *mrand.Rand {
	if dailyKey == "" {
		dailyKey = defaultDailyKey()
	}
	// Derive a deterministic stream distinct from tiebreak/phase draws by
	// domain-separating the seed input with a fixed prefix.
	seed := seedForRequestWithKey("p2c:"+requestID, dailyKey)
	return mrand.New(mrand.NewSource(seed))
}

// applyPrefixAffinity implements sticky-until-saturated prefix routing with
// Power-of-Two-Choices (P2C) spillover for auto-prefix-keyed requests
// (X-MacProvider-Internal-Conv-Cache).
//
// It never adds or removes candidates, never touches SPEC-004 sticky_result
// semantics, fails closed on missing/mismatched account attribution, and skips
// hard-pinned or privacy/relay-blind requests.
//
// Returns the reordered candidate slice, a non-empty outcome reason when prefix
// routing participated (e.g. "prefix_sticky_hit", "prefix_spillover_p2c",
// "prefix_failover_p2c", "prefix_cold_p2c", "prefix_single_candidate"), and
// empty string when inactive or no prefix key was supplied.
func (s *Server) applyPrefixAffinity(requestID string, headers http.Header, model string, candidates []pool.Provider, dailyKey string, view *objectiveView) ([]pool.Provider, string) {
	if !s.prefixAffinityEnabled || s.prefixAffinityMap == nil || hasPinnedRoute(headers) || len(candidates) == 0 {
		return candidates, ""
	}
	key, ok := prefixAffinityKey(headers, model)
	if !ok {
		return candidates, ""
	}
	reqAccount := strings.TrimSpace(headers.Get("X-MacProvider-Account"))
	if reqAccount == "" {
		return candidates, ""
	}

	var hasPreferred bool
	var matchPreferred func(pool.Provider) bool
	if res := s.prefixAffinityMap.Lookup(key); res.Hit {
		entry := res.Entry
		// Defense-in-depth: never honor an affinity record whose account
		// attribution does not match the gateway-authenticated caller.
		if entry.AccountID == "" || entry.AccountID == reqAccount {
			hasPreferred = true
			matchPreferred = func(c pool.Provider) bool {
				return c.ProviderID == entry.ProviderID && stickyServedMatch(c, entry.ServedModelID)
			}
		}
	}

	decision := routing.OrderPrefixP2C(
		candidates,
		hasPreferred,
		matchPreferred,
		s.prefixSaturationConfig(),
		view.routingWeights(s),
		prefixP2CRNG(requestID, dailyKey),
	)
	return candidates, string(decision.Outcome)
}

// applyPrefixSpilloverP2C runs Power-of-Two-Choices spillover among healthy
// non-saturated candidates when an explicit SPEC-004 sticky provider was
// bypassed due to saturation. Hard-pinned and privacy-scoped requests are
// never reordered.
func (s *Server) applyPrefixSpilloverP2C(requestID string, headers http.Header, candidates []pool.Provider, dailyKey string, view *objectiveView) ([]pool.Provider, string) {
	if !s.prefixAffinityEnabled || hasPinnedRoute(headers) || hasPrivacyRoutingHeader(headers) || len(candidates) == 0 {
		return candidates, ""
	}
	decision := routing.OrderPrefixP2C(
		candidates,
		false,
		nil,
		s.prefixSaturationConfig(),
		view.routingWeights(s),
		prefixP2CRNG(requestID, dailyKey),
	)
	if decision.Outcome == "" {
		return candidates, ""
	}
	if decision.SaturatedCount > 0 {
		return candidates, string(routing.PrefixOutcomeSpilloverP2C)
	}
	return candidates, string(decision.Outcome)
}

// prefixAffinityStore records the committed (provider, served_model) for a
// prefix-keyed request after successful execution. Safe to call on every
// commit; no-op when prefix affinity is disabled, header is absent, or the
// request is pinned/privacy-scoped.
func (s *Server) prefixAffinityStore(headers http.Header, provider pool.Provider, modelScope string) {
	if !s.prefixAffinityEnabled || s.prefixAffinityMap == nil || hasPinnedRoute(headers) {
		return
	}
	key, ok := prefixAffinityKey(headers, modelScope)
	if !ok {
		return
	}
	accountID := strings.TrimSpace(headers.Get("X-MacProvider-Account"))
	if accountID == "" {
		return
	}
	mismatch := s.prefixAffinityMap.UpdateServed(key, accountID, provider.ProviderID, provider.ServedModelID, modelScope)
	if mismatch && s.stickyMismatchLimiter.allow(key) {
		s.log.Warn().
			Str("event", "prefix_affinity_account_mismatch").
			Str("provider_id", provider.ProviderID).
			Str("model_scope", modelScope).
			Msg("prefixAffinityMap.Update refused refresh: account_id mismatch (existing entry attribution preserved)")
	}
}
