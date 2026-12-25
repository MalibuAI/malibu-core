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
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host), nil
}

// resolveMeasuredRelayBinding derives the measured Relay origin (scheme://host)
// and bearer API key solely from gateway config and host environment — never
// from signed dynamic policy bytes.
func resolveMeasuredRelayBinding(cfg config.RouterBackendConfig) (origin, apiKey string, err error) {
	var baseOrigin string
	if strings.TrimSpace(cfg.BaseURL) != "" {
		if bo, oerr := urlOriginString(cfg.BaseURL); oerr == nil {
			baseOrigin = bo
		}
	}

	relayOrigins := make(map[string]struct{})
	relayKeys := make(map[string]struct{})
	for _, m := range cfg.Models {
		if isRelayBaseURL(m.BaseURL) {
			if o, oerr := urlOriginString(m.BaseURL); oerr == nil {
				relayOrigins[o] = struct{}{}
			}
			if k := strings.TrimSpace(m.APIKey); k != "" {
				relayKeys[k] = struct{}{}
			}
		}
		for _, u := range m.Upstreams {
			if isRelayBaseURL(u.BaseURL) {
				if o, oerr := urlOriginString(u.BaseURL); oerr == nil {
					relayOrigins[o] = struct{}{}
				}
				if k := strings.TrimSpace(u.APIKey); k != "" {
					relayKeys[k] = struct{}{}
				}
			}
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
	case baseOrigin != "":
		origin = baseOrigin
	default:
		return "", "", errors.New("dynamic relay_routes cannot resolve measured relay origin")
	}

	switch {
	case strings.TrimSpace(cfg.RelayAPIKey) != "":
		apiKey = strings.TrimSpace(cfg.RelayAPIKey)
	case strings.TrimSpace(os.Getenv("MALIBU_RELAY_API_KEY")) != "":
		apiKey = strings.TrimSpace(os.Getenv("MALIBU_RELAY_API_KEY"))
	case len(relayKeys) == 1:
		for k := range relayKeys {
			apiKey = k
		}
	case len(relayKeys) > 1:
		return "", "", errors.New("dynamic relay_routes cannot resolve relay key: multiple static /_relay/* keys configured; set router_backend.relay_api_key")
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

func checkNoDynamicSealedCollision(baseModels, dynamicRelay []config.RouterBackendModelConfig, pol *RuntimePolicy) error {
	if len(dynamicRelay) == 0 {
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
			if norm := normalizeDynamicRelayModel(trimmed, pol); norm != "" {
				sealedNorm[norm] = m.ID
			}
		}
	}
	for _, d := range dynamicRelay {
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
	candidates []config.RouterBackendModelConfig,
	pol *RuntimePolicy,
) ([]config.RouterBackendModelConfig, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	if err := checkNoDynamicSealedCollision(baseModels, candidates, pol); err != nil {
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
	out := make([]config.RouterBackendModelConfig, 0, len(candidates))
	for _, d := range candidates {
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

// applyDynamicRelayRoutesWithCommit hydrates, validates, commits the runtime
// policy callback, and swaps the dynamic Relay routes into routerBackendState
// under a single m.reloadMu hold so no concurrent snapshot reload can interleave
// (eliminating any TOCTOU window between validation and state swap). If
// validation fails, commitPolicy is never invoked and live state is unchanged.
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

	var candidates []config.RouterBackendModelConfig
	if len(routes) > 0 {
		origin, apiKey, err := resolveMeasuredRelayBinding(m.cfg)
		if err != nil {
			return err
		}
		candidates = make([]config.RouterBackendModelConfig, 0, len(routes))
		for _, r := range routes {
			if _, ok := allowedGatewayPolicyRelayPaths[r.RelayPath]; !ok {
				return fmt.Errorf("dynamic relay_routes entry %q uses disallowed relay_path %q", r.ID, r.RelayPath)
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
			candidates = append(candidates, entry)
		}
	}

	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()

	var hydrated []config.RouterBackendModelConfig
	if len(candidates) > 0 {
		var err error
		hydrated, err = filterNonShadowedDynamicRoutes(m.baseModels, candidates, pol)
		if err != nil {
			return err
		}
		if len(hydrated) > 0 {
			combined := effectiveBaseModels(m.baseModels, hydrated)
			if err := config.ValidateRouterBackendModels(m.cfg, combined); err != nil {
				return fmt.Errorf("dynamic relay_routes validation failed: %w", err)
			}
			seenNorm := make(map[string]string, len(combined))
			for _, entry := range combined {
				norm := normalizeDynamicRelayModel(entry.ID, pol)
				if norm == "" {
					return fmt.Errorf("dynamic relay_routes entry %q has empty normalized key", entry.ID)
				}
				if prev, dup := seenNorm[norm]; dup {
					return fmt.Errorf("dynamic relay_routes entry %q collides with %q under policy normalization", entry.ID, prev)
				}
				seenNorm[norm] = entry.ID
			}
		}
	}

	if commitPolicy != nil {
		commitPolicy()
	}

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
	effBase := effectiveBaseModels(m.baseModels, m.dynamicRelayModels)
	merged, added, hidden := mergeBaseAndDiscoveredModelsBounded(m.cfg, effBase, m.discoveredModels, m.discoveredPresence)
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
		func(id string) string { return normalizeDynamicRelayModel(id, pol) },
	)
	m.state.Store(next)
	return nil
}
