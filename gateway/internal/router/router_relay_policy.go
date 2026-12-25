package router

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func urlOriginString(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
		return "", fmt.Errorf("invalid origin URL %q", raw)
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		return scheme + "://" + host + ":" + port, nil
	}
	return scheme + "://" + host, nil
}

func isStrictRelayPathURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	return strings.HasPrefix(u.Path, "/_relay/")
}

// resolveMeasuredRelayBinding derives the measured Relay origin (scheme://host)
// and bearer API key solely from gateway config, live static base models, and
// host environment — never from signed dynamic policy bytes. Keys from static
// legs are bound strictly to legs matching the resolved origin so a bearer is
// never sent across origins.
func resolveMeasuredRelayBinding(cfg config.RouterBackendConfig, liveBaseModels []config.RouterBackendModelConfig) (origin, apiKey string, err error) {
	var baseOrigin string
	if strings.TrimSpace(cfg.BaseURL) != "" {
		if bo, oerr := urlOriginString(cfg.BaseURL); oerr == nil {
			baseOrigin = bo
		}
	}

	scanModels := liveBaseModels
	if len(scanModels) == 0 {
		scanModels = cfg.Models
	}

	relayOrigins := make(map[string]struct{})
	keysByOrigin := make(map[string]map[string]struct{})
	addLeg := func(rawURL, key string) {
		if !isStrictRelayPathURL(rawURL) {
			return
		}
		o, oerr := urlOriginString(rawURL)
		if oerr != nil {
			return
		}
		relayOrigins[o] = struct{}{}
		if trimmedKey := strings.TrimSpace(key); trimmedKey != "" {
			if keysByOrigin[o] == nil {
				keysByOrigin[o] = make(map[string]struct{})
			}
			keysByOrigin[o][trimmedKey] = struct{}{}
		}
	}
	for _, m := range scanModels {
		addLeg(m.BaseURL, m.APIKey)
		for _, u := range m.Upstreams {
			addLeg(u.BaseURL, u.APIKey)
		}
	}

	switch {
	case strings.TrimSpace(cfg.RelayBaseURL) != "":
		o, oerr := urlOriginString(cfg.RelayBaseURL)
		if oerr != nil {
			return "", "", fmt.Errorf("router_backend.relay_base_url invalid: %w", oerr)
		}
		origin = o
	case len(relayOrigins) == 1:
		for o := range relayOrigins {
			origin = o
		}
	case len(relayOrigins) > 1:
		return "", "", errors.New("dynamic relay_routes cannot resolve relay origin: multiple static /_relay/* hosts configured; set router_backend.relay_base_url")
	case baseOrigin != "" && isStrictRelayPathURL(cfg.BaseURL):
		origin = baseOrigin
	default:
		return "", "", errors.New("dynamic relay_routes cannot resolve measured relay origin; set router_backend.relay_base_url")
	}

	originKeys := keysByOrigin[origin]
	switch {
	case strings.TrimSpace(cfg.RelayAPIKey) != "":
		apiKey = strings.TrimSpace(cfg.RelayAPIKey)
	case strings.TrimSpace(os.Getenv("MALIBU_RELAY_API_KEY")) != "":
		apiKey = strings.TrimSpace(os.Getenv("MALIBU_RELAY_API_KEY"))
	case len(originKeys) == 1:
		for k := range originKeys {
			apiKey = k
		}
	case len(originKeys) > 1:
		return "", "", errors.New("dynamic relay_routes cannot resolve relay key: multiple static /_relay/* keys configured for relay origin; set router_backend.relay_api_key")
	case strings.TrimSpace(cfg.APIKey) != "" && origin == baseOrigin:
		apiKey = strings.TrimSpace(cfg.APIKey)
	default:
		return "", "", errors.New("dynamic relay_routes cannot resolve measured relay API key")
	}

	return origin, apiKey, nil
}

func isSealedStaticModel(m config.RouterBackendModelConfig) bool {
	return m.EHBPEnabled || strings.TrimSpace(m.EHBPUpstreamURL) != ""
}

func effectiveBaseModels(baseModels, dynamicRelay []config.RouterBackendModelConfig) []config.RouterBackendModelConfig {
	if len(dynamicRelay) == 0 {
		return baseModels
	}
	out := make([]config.RouterBackendModelConfig, 0, len(baseModels)+len(dynamicRelay))
	out = append(out, baseModels...)
	out = append(out, dynamicRelay...)
	return out
}

func normalizeDynamicRelayModel(id string, pol *RuntimePolicy) string {
	if pol != nil {
		return pol.NormalizeModelKey(id)
	}
	return config.NormalizeModelKey(id)
}

func checkNoPolicySealedCollision(baseModels []config.RouterBackendModelConfig, routes []GatewayPolicyRelayRoute, pol *RuntimePolicy) error {
	if len(routes) == 0 && (pol == nil || len(pol.PublicModelIDs) == 0) {
		return nil
	}
	sealedExact := make(map[string]string)
	sealedNorm := make(map[string]string)
	for _, m := range baseModels {
		if !isSealedStaticModel(m) {
			continue
		}
		for _, candidate := range append([]string{m.ID}, m.Aliases...) {
			trimmed := strings.TrimSpace(candidate)
			if trimmed == "" {
				continue
			}
			sealedExact[strings.ToLower(trimmed)] = m.ID
			if norm := config.NormalizeModelKey(trimmed); norm != "" {
				sealedNorm[norm] = m.ID
			}
		}
	}
	if len(sealedExact) == 0 && len(sealedNorm) == 0 {
		return nil
	}
	if pol != nil {
		for pub, canon := range pol.PublicModelIDs {
			lowCanon := strings.ToLower(strings.TrimSpace(canon))
			if owner, hit := sealedExact[lowCanon]; hit {
				return fmt.Errorf("dynamic public_model_ids[%q] cannot target sealed TEE route %q", pub, owner)
			}
			if norm := config.NormalizeModelKey(canon); norm != "" {
				if owner, hit := sealedNorm[norm]; hit {
					return fmt.Errorf("dynamic public_model_ids[%q] cannot target sealed TEE route %q", pub, owner)
				}
			}
			lowPub := strings.ToLower(strings.TrimSpace(pub))
			if owner, hit := sealedExact[lowPub]; hit {
				return fmt.Errorf("dynamic public_model_ids[%q] collides with sealed TEE route %q", pub, owner)
			}
			if norm := config.NormalizeModelKey(pub); norm != "" {
				if owner, hit := sealedNorm[norm]; hit {
					return fmt.Errorf("dynamic public_model_ids[%q] collides with sealed TEE route %q", pub, owner)
				}
			}
		}
	}
	for _, d := range routes {
		for _, candidate := range append([]string{d.ID}, d.Aliases...) {
			trimmed := strings.TrimSpace(candidate)
			if trimmed == "" {
				continue
			}
			if owner, hit := sealedExact[strings.ToLower(trimmed)]; hit {
				return fmt.Errorf("dynamic relay route %q collides with sealed TEE route %q", d.ID, owner)
			}
			if norm := normalizeDynamicRelayModel(trimmed, pol); norm != "" {
				if owner, hit := sealedNorm[norm]; hit {
					return fmt.Errorf("dynamic relay route %q collides with sealed TEE route %q under normalization", d.ID, owner)
				}
			}
		}
	}
	return nil
}

// filterNonShadowedDynamicRoutes keeps dynamic routes that do not collide with
// sealed TEE routes (error) or static non-sealed routes (skipped for dual-run).
func filterNonShadowedDynamicRoutes(
	baseModels []config.RouterBackendModelConfig,
	routes []GatewayPolicyRelayRoute,
	pol *RuntimePolicy,
) ([]GatewayPolicyRelayRoute, error) {
	if len(routes) == 0 {
		return nil, checkNoPolicySealedCollision(baseModels, nil, pol)
	}
	if err := checkNoPolicySealedCollision(baseModels, routes, pol); err != nil {
		return nil, err
	}
	staticExact := make(map[string]struct{})
	staticNorm := make(map[string]struct{})
	for _, m := range baseModels {
		for _, candidate := range append([]string{m.ID}, m.Aliases...) {
			trimmed := strings.TrimSpace(candidate)
			if trimmed == "" {
				continue
			}
			staticExact[strings.ToLower(trimmed)] = struct{}{}
			if norm := normalizeDynamicRelayModel(trimmed, pol); norm != "" {
				staticNorm[norm] = struct{}{}
			}
		}
	}
	out := make([]GatewayPolicyRelayRoute, 0, len(routes))
	for _, d := range routes {
		shadowed := false
		for _, candidate := range append([]string{d.ID}, d.Aliases...) {
			trimmed := strings.TrimSpace(candidate)
			if trimmed == "" {
				continue
			}
			if _, hit := staticExact[strings.ToLower(trimmed)]; hit {
				shadowed = true
				break
			}
			if norm := normalizeDynamicRelayModel(trimmed, pol); norm != "" {
				if _, hit := staticNorm[norm]; hit {
					shadowed = true
					break
				}
			}
		}
		if shadowed {
			continue
		}
		out = append(out, d)
	}
	return out, nil
}

func hydrateDynamicRelayRouteModels(
	cfg config.RouterBackendConfig,
	baseModels []config.RouterBackendModelConfig,
	nonShadowed []GatewayPolicyRelayRoute,
) ([]config.RouterBackendModelConfig, error) {
	if len(nonShadowed) == 0 {
		return nil, nil
	}
	origin, apiKey, err := resolveMeasuredRelayBinding(cfg, baseModels)
	if err != nil {
		return nil, err
	}
	out := make([]config.RouterBackendModelConfig, 0, len(nonShadowed))
	for _, r := range nonShadowed {
		if _, ok := allowedGatewayPolicyRelayPaths[r.RelayPath]; !ok {
			return nil, fmt.Errorf("dynamic relay_routes entry %q uses disallowed relay_path %q", r.ID, r.RelayPath)
		}
		entry := config.RouterBackendModelConfig{
			ID:                        r.ID,
			UpstreamID:                r.UpstreamID,
			Aliases:                   append([]string(nil), r.Aliases...),
			OwnedBy:                   r.OwnedBy,
			BaseURL:                   origin + r.RelayPath,
			APIKey:                    apiKey,
			HeaderTimeoutSeconds:      r.HeaderTimeoutSeconds,
			MaxOutputTokens:           r.MaxOutputTokens,
			ContextWindow:             r.ContextWindow,
			Vision:                    r.Vision,
			Reasoning:                 r.Reasoning,
			SupportedReasoningEfforts: append([]string(nil), r.SupportedReasoningEfforts...),
			ReasoningField:            r.ReasoningField,
			Tools:                     r.Tools,
			ResponseFormat:            r.ResponseFormat,
			CreatedAt:                 r.CreatedAt,
			DisableAnthropicNative:    r.DisableAnthropicNative,
			ZDR:                       r.ZDR,
		}
		if r.ReasoningEffortMap != nil {
			entry.ReasoningEffortMap = make(map[string]string, len(r.ReasoningEffortMap))
			for k, v := range r.ReasoningEffortMap {
				entry.ReasoningEffortMap[k] = v
			}
		}
		if r.CustomTools != nil {
			v := *r.CustomTools
			entry.CustomTools = &v
		}
		if r.InlineRemoteImageURLs != nil {
			v := *r.InlineRemoteImageURLs
			entry.InlineRemoteImageURLs = &v
		}
		out = append(out, entry)
	}
	return out, nil
}

func validateCombinedModelsWithPolicy(
	cfg config.RouterBackendConfig,
	baseModels, hydrated []config.RouterBackendModelConfig,
	pol *RuntimePolicy,
) error {
	if len(hydrated) == 0 {
		return nil
	}
	combined := effectiveBaseModels(baseModels, hydrated)
	if err := config.ValidateRouterBackendModels(cfg, combined); err != nil {
		return fmt.Errorf("dynamic relay_routes validation failed: %w", err)
	}
	seenExact := make(map[string]string, len(combined)*2)
	seenNorm := make(map[string]string, len(combined)*2)
	for _, entry := range combined {
		idLow := strings.ToLower(strings.TrimSpace(entry.ID))
		norm := normalizeDynamicRelayModel(entry.ID, pol)
		if idLow == "" || norm == "" {
			return fmt.Errorf("dynamic relay_routes entry %q has empty normalized key", entry.ID)
		}
		if prev, dup := seenExact[idLow]; dup {
			return fmt.Errorf("dynamic relay_routes entry %q duplicates %q", entry.ID, prev)
		}
		if prev, dup := seenNorm[norm]; dup {
			return fmt.Errorf("dynamic relay_routes entry %q collides with %q under policy normalization", entry.ID, prev)
		}
		seenExact[idLow] = entry.ID
		seenNorm[norm] = entry.ID
	}
	for _, entry := range combined {
		owner := entry.ID
		for _, rawAlias := range entry.Aliases {
			alias := strings.TrimSpace(rawAlias)
			if alias == "" {
				continue
			}
			aLow := strings.ToLower(alias)
			aNorm := normalizeDynamicRelayModel(alias, pol)
			if prev, dup := seenExact[aLow]; dup && prev != owner {
				return fmt.Errorf("dynamic relay_routes alias %q on %q collides with %q", alias, owner, prev)
			}
			if aNorm != "" {
				if prev, dup := seenNorm[aNorm]; dup && prev != owner {
					return fmt.Errorf("dynamic relay_routes alias %q on %q collides with %q under policy normalization", alias, owner, prev)
				}
				seenNorm[aNorm] = owner
			}
			seenExact[aLow] = owner
		}
	}
	return nil
}

// applyDynamicRelayRoutesWithCommit validates, hydrates non-shadowed routes,
// commits the runtime policy callback, stores the UNFILTERED dynamic route
// descriptors (so future snapshot removals restore dual-run routes), and swaps
// routerBackendState under a single m.reloadMu hold.
func (m *routerBackendManager) applyDynamicRelayRoutesWithCommit(
	routes []GatewayPolicyRelayRoute,
	pol *RuntimePolicy,
	now time.Time,
	commitPolicy func(),
) error {
	if m == nil {
		if commitPolicy != nil {
			commitPolicy()
		}
		return nil
	}

	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()

	nonShadowed, err := filterNonShadowedDynamicRoutes(m.baseModels, routes, pol)
	if err != nil {
		return err
	}
	hydrated, err := hydrateDynamicRelayRouteModels(m.cfg, m.baseModels, nonShadowed)
	if err != nil {
		return err
	}
	if err := validateCombinedModelsWithPolicy(m.cfg, m.baseModels, hydrated, pol); err != nil {
		return err
	}

	if commitPolicy != nil {
		commitPolicy()
	}

	m.dynamicRelayRoutes = cloneGatewayPolicyRelayRoutes(routes)
	m.dynamicRelayModels = append([]config.RouterBackendModelConfig(nil), hydrated...)
	cur := m.state.Load()
	var prevSlots map[string]*routedModelSlots
	var snapVer int64
	var snapSHA string
	thresh := max(m.cfg.BreakerFailureThreshold, 1)
	cooldown := time.Duration(max(m.cfg.BreakerCooldownSeconds, 1)) * time.Second
	if cur != nil {
		prevSlots = cur.modelSlots
		snapVer = cur.snapshotVersion
		snapSHA = cur.snapshotSHA256
		if cur.breakerThresh > 0 {
			thresh = cur.breakerThresh
		}
		if cur.breakerCooldown > 0 {
			cooldown = cur.breakerCooldown
		}
	}
	normFn := func(id string) string { return normalizeDynamicRelayModel(id, pol) }
	effBase := effectiveBaseModels(m.baseModels, m.dynamicRelayModels)
	merged, added, hidden := mergeBaseAndDiscoveredModelsBoundedWithNormalize(m.cfg, effBase, m.discoveredModels, m.discoveredPresence, normFn)
	m.logHiddenDiscoveryDuplicates(hidden)
	next := buildRouterBackendStateWithNormalize(
		merged,
		max(m.cfg.PerModelConcurrency, 1),
		prevSlots,
		thresh,
		cooldown,
		snapVer,
		snapSHA,
		added,
		now.UTC(),
		normFn,
	)
	m.state.Store(next)
	return nil
}
