package router

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func urlOriginString(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
		return "", errors.New("invalid origin URL")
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

// resolveMeasuredVideoRelayBinding derives the measured Relay origin and bearer
// key for dynamic video_relay_routes without coupling video legs into text
// relay_routes resolution. Empty vm.BaseURL inherits cfg.BaseURL/cfg.APIKey.
func resolveMeasuredVideoRelayBinding(cfg config.RouterBackendConfig, liveBaseModels []config.RouterBackendModelConfig) (origin, apiKey string, err error) {
	var baseOrigin string
	if strings.TrimSpace(cfg.BaseURL) != "" {
		if bo, oerr := urlOriginString(cfg.BaseURL); oerr == nil {
			baseOrigin = bo
		}
	}

	videoOrigins := make(map[string]struct{})
	videoKeysByOrigin := make(map[string]map[string]struct{})
	addVideoLeg := func(rawURL, key string) error {
		trimmedRaw := strings.TrimSpace(rawURL)
		if trimmedRaw == "" {
			rawURL, key = cfg.BaseURL, cfg.APIKey
		} else if _, oerr := urlOriginString(trimmedRaw); oerr != nil {
			return fmt.Errorf("dynamic video_relay_routes cannot resolve relay origin: static video model has invalid base_url: %w", oerr)
		}
		if !isStrictRelayPathURL(rawURL) {
			return nil
		}
		o, oerr := urlOriginString(rawURL)
		if oerr != nil {
			return nil
		}
		videoOrigins[o] = struct{}{}
		if trimmedKey := strings.TrimSpace(key); trimmedKey != "" {
			if videoKeysByOrigin[o] == nil {
				videoKeysByOrigin[o] = make(map[string]struct{})
			}
			videoKeysByOrigin[o][trimmedKey] = struct{}{}
		}
		return nil
	}
	for _, vm := range cfg.VideoModels {
		if aerr := addVideoLeg(vm.BaseURL, vm.APIKey); aerr != nil {
			return "", "", aerr
		}
	}

	var fallbackOrigin, fallbackKey string
	var fallbackErr error
	ensureFallback := func() {
		if fallbackOrigin == "" && fallbackErr == nil {
			fallbackOrigin, fallbackKey, fallbackErr = resolveMeasuredRelayBinding(cfg, liveBaseModels)
		}
	}

	switch {
	case strings.TrimSpace(cfg.RelayBaseURL) != "":
		o, oerr := urlOriginString(cfg.RelayBaseURL)
		if oerr != nil {
			return "", "", fmt.Errorf("router_backend.relay_base_url invalid: %w", oerr)
		}
		origin = o
	case len(videoOrigins) == 1:
		for o := range videoOrigins {
			origin = o
		}
	case len(videoOrigins) > 1:
		return "", "", errors.New("dynamic video_relay_routes cannot resolve relay origin: multiple static /_relay/* video hosts configured; set router_backend.relay_base_url")
	default:
		ensureFallback()
		if fallbackErr != nil {
			return "", "", fallbackErr
		}
		origin = fallbackOrigin
	}

	originKeys := videoKeysByOrigin[origin]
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
		return "", "", errors.New("dynamic video_relay_routes cannot resolve relay key: multiple static /_relay/* video keys configured for relay origin; set router_backend.relay_api_key")
	default:
		ensureFallback()
		if fallbackErr == nil && fallbackOrigin == origin && strings.TrimSpace(fallbackKey) != "" {
			apiKey = strings.TrimSpace(fallbackKey)
		} else if strings.TrimSpace(cfg.APIKey) != "" && origin == baseOrigin {
			apiKey = strings.TrimSpace(cfg.APIKey)
		} else {
			return "", "", errors.New("dynamic video_relay_routes cannot resolve measured relay API key")
		}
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

const (
	maxRetainedVideoKeys  = 64
	maxRetainedVideoTTLs  = 512
	retainedVideoKeyGrace = videoRetention
	retainedVideoTTLGrace = (config.MaxVideoModelTimeoutSeconds * time.Second) + videoNoKeyGrace + 30*time.Minute
)

type retainedVideoKeyEntry struct {
	apiKey    string
	expiresAt time.Time // zero means currently active in mergedVideoModels
}

type retainedVideoTTLEntry struct {
	ttl       int
	expiresAt time.Time // zero means currently active in mergedVideoModels
}

func pruneAndCapRetainedKeys(entries map[string]retainedVideoKeyEntry, now time.Time) {
	for k, e := range entries {
		if !e.expiresAt.IsZero() && !now.Before(e.expiresAt) {
			delete(entries, k)
		}
	}
	if len(entries) <= maxRetainedVideoKeys {
		return
	}
	type candidate struct {
		k   string
		exp time.Time
	}
	retired := make([]candidate, 0, len(entries))
	for k, e := range entries {
		if !e.expiresAt.IsZero() {
			retired = append(retired, candidate{k: k, exp: e.expiresAt})
		}
	}
	sort.Slice(retired, func(i, j int) bool { return retired[i].exp.Before(retired[j].exp) })
	for i := 0; i < len(retired) && len(entries) > maxRetainedVideoKeys; i++ {
		delete(entries, retired[i].k)
	}
}

func pruneAndCapRetainedTTLs(entries map[string]retainedVideoTTLEntry, now time.Time) {
	for k, e := range entries {
		if !e.expiresAt.IsZero() && !now.Before(e.expiresAt) {
			delete(entries, k)
		}
	}
	if len(entries) <= maxRetainedVideoTTLs {
		return
	}
	type candidate struct {
		k   string
		exp time.Time
	}
	retired := make([]candidate, 0, len(entries))
	for k, e := range entries {
		if !e.expiresAt.IsZero() {
			retired = append(retired, candidate{k: k, exp: e.expiresAt})
		}
	}
	sort.Slice(retired, func(i, j int) bool { return retired[i].exp.Before(retired[j].exp) })
	for i := 0; i < len(retired) && len(entries) > maxRetainedVideoTTLs; i++ {
		delete(entries, retired[i].k)
	}
}

func (m *routerBackendManager) recordRetainedVideoMetadataLocked(merged []config.RouterBackendVideoModelConfig, now time.Time) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	activeKeys := make(map[string]string, len(merged))
	activeTTLs := make(map[string]int, len(merged))
	for _, vm := range merged {
		base, key := vm.BaseURL, vm.APIKey
		if strings.TrimSpace(base) == "" {
			base, key = m.cfg.BaseURL, m.cfg.APIKey
		}
		if normBase := config.NormalizeVideoBaseURL(base); normBase != "" && strings.TrimSpace(key) != "" {
			activeKeys[normBase] = key
		}
		if vm.ID != "" {
			activeTTLs[vm.ID] = vm.ContentTTLSeconds
		}
	}

	nextKeys := make(map[string]retainedVideoKeyEntry, len(activeKeys))
	if prev := m.retainedVideoKeys.Load(); prev != nil {
		for k, e := range *prev {
			if _, stillActive := activeKeys[k]; stillActive {
				// Active entry: preserve its boot-time measured key without
				// rebinding in-flight jobs; marked active (zero expiresAt) below.
				nextKeys[k] = retainedVideoKeyEntry{apiKey: e.apiKey}
				continue
			}
			// Only stamp grace on transition from active (zero) -> retired;
			// already-retired entries strictly preserve their original expiry.
			if e.expiresAt.IsZero() {
				e.expiresAt = now.Add(retainedVideoKeyGrace)
			}
			nextKeys[k] = e
		}
	}
	// Keys come strictly from boot-time measured config/env (never signed
	// policy bytes) and ValidateRouterBackendVideoModels enforces a single
	// api_key per normalized base (SPEC-006-R033 item 10).
	for k, key := range activeKeys {
		if prevEntry, exists := nextKeys[k]; exists && prevEntry.apiKey != "" {
			nextKeys[k] = retainedVideoKeyEntry{apiKey: prevEntry.apiKey}
		} else {
			nextKeys[k] = retainedVideoKeyEntry{apiKey: key}
		}
	}

	nextTTLs := make(map[string]retainedVideoTTLEntry, len(activeTTLs))
	if prev := m.retainedVideoTTL.Load(); prev != nil {
		for k, e := range *prev {
			if _, stillActive := activeTTLs[k]; stillActive {
				continue
			}
			// Only stamp grace on transition from active (zero) -> retired;
			// already-retired entries strictly preserve their original expiry.
			if e.expiresAt.IsZero() {
				e.expiresAt = now.Add(retainedVideoTTLGrace)
			}
			nextTTLs[k] = e
		}
	}
	for k, ttl := range activeTTLs {
		nextTTLs[k] = retainedVideoTTLEntry{ttl: ttl}
	}

	pruneAndCapRetainedKeys(nextKeys, now)
	pruneAndCapRetainedTTLs(nextTTLs, now)
	m.retainedVideoKeys.Store(&nextKeys)
	m.retainedVideoTTL.Store(&nextTTLs)
}

// filterDiscoveredModelsExcludingVideo drops discovered text models whose ID or
// alias matches an active dynamic video model so upstream /v1/models discovery
// cannot shadow or split-brain a dynamic video route.
func filterDiscoveredModelsExcludingVideo(
	discovered []config.RouterBackendModelConfig,
	videoModels []config.RouterBackendVideoModelConfig,
	normFn func(string) string,
) []config.RouterBackendModelConfig {
	if len(discovered) == 0 || len(videoModels) == 0 {
		return discovered
	}
	if normFn == nil {
		normFn = config.NormalizeModelKey
	}
	videoExact := make(map[string]struct{}, len(videoModels)*2)
	videoNorm := make(map[string]struct{}, len(videoModels)*2)
	for _, vm := range videoModels {
		for _, tok := range append([]string{vm.ID}, vm.Aliases...) {
			trimmed := strings.TrimSpace(tok)
			if trimmed == "" {
				continue
			}
			videoExact[strings.ToLower(trimmed)] = struct{}{}
			if norm := normFn(trimmed); norm != "" {
				videoNorm[norm] = struct{}{}
			}
		}
	}
	var out []config.RouterBackendModelConfig
	for i, dm := range discovered {
		collides := false
		for _, tok := range append([]string{dm.ID}, dm.Aliases...) {
			trimmed := strings.TrimSpace(tok)
			if trimmed == "" {
				continue
			}
			if _, hit := videoExact[strings.ToLower(trimmed)]; hit {
				collides = true
				break
			}
			if norm := normFn(trimmed); norm != "" {
				if _, hit := videoNorm[norm]; hit {
					collides = true
					break
				}
			}
		}
		if collides {
			if out == nil {
				out = make([]config.RouterBackendModelConfig, 0, len(discovered)-1)
				out = append(out, discovered[:i]...)
			}
			continue
		}
		if out != nil {
			out = append(out, dm)
		}
	}
	if out == nil {
		return discovered
	}
	return out
}

func (m *routerBackendManager) logBlockedDynamicVideoStartFrames(hydrated []config.RouterBackendVideoModelConfig) {
	if len(hydrated) == 0 {
		return
	}
	_, secretOK := m.cfg.VideoBuyerRefKey()
	for _, vm := range hydrated {
		if !vm.InputReference {
			continue
		}
		base := config.NormalizeVideoBaseURL(vm.BaseURL)
		target := m.cfg.IsVideoRelayBase(base)
		switch {
		case target && !secretOK:
			slog.Warn("dynamic video route start frames are refused: buyer reference secret is missing or unusable", "model", vm.ID)
		case !target && config.LooksLikeVideoRelayBase(base):
			slog.Warn("dynamic video route start frames are refused: model base is not listed in video_relay_base_urls", "model", vm.ID)
		}
	}
}

func mergeStaticAndDynamicVideoModels(
	staticModels, hydrated []config.RouterBackendVideoModelConfig,
) []config.RouterBackendVideoModelConfig {
	out := make([]config.RouterBackendVideoModelConfig, 0, len(staticModels)+len(hydrated))
	out = append(out, staticModels...)
	out = append(out, hydrated...)
	return out
}

func filterNonShadowedDynamicVideoRoutes(
	baseModels []config.RouterBackendModelConfig,
	staticVideoModels []config.RouterBackendVideoModelConfig,
	routes []GatewayPolicyVideoRelayRoute,
	pol *RuntimePolicy,
) ([]GatewayPolicyVideoRelayRoute, error) {
	if len(routes) == 0 {
		return nil, nil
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
	staticVideoExact := make(map[string]struct{}, len(staticVideoModels)*2)
	staticVideoNorm := make(map[string]struct{}, len(staticVideoModels)*2)
	for _, vm := range staticVideoModels {
		for _, candidate := range append([]string{vm.ID}, vm.Aliases...) {
			trimmed := strings.TrimSpace(candidate)
			if trimmed == "" {
				continue
			}
			staticVideoExact[strings.ToLower(trimmed)] = struct{}{}
			if norm := normalizeDynamicRelayModel(trimmed, pol); norm != "" {
				staticVideoNorm[norm] = struct{}{}
			}
		}
	}
	out := make([]GatewayPolicyVideoRelayRoute, 0, len(routes))
	for _, d := range routes {
		for _, candidate := range append([]string{d.ID}, d.Aliases...) {
			trimmed := strings.TrimSpace(candidate)
			if trimmed == "" {
				continue
			}
			if owner, hit := sealedExact[strings.ToLower(trimmed)]; hit {
				return nil, fmt.Errorf("dynamic video_relay_routes entry %q collides with sealed TEE route %q", d.ID, owner)
			}
			if norm := normalizeDynamicRelayModel(trimmed, pol); norm != "" {
				if owner, hit := sealedNorm[norm]; hit {
					return nil, fmt.Errorf("dynamic video_relay_routes entry %q collides with sealed TEE route %q under normalization", d.ID, owner)
				}
			}
		}
		shadowed := false
		matchedToken := ""
		for _, candidate := range append([]string{d.ID}, d.Aliases...) {
			trimmed := strings.TrimSpace(candidate)
			if trimmed == "" {
				continue
			}
			if _, hit := staticVideoExact[strings.ToLower(trimmed)]; hit {
				shadowed = true
				matchedToken = trimmed
				break
			}
			if norm := normalizeDynamicRelayModel(trimmed, pol); norm != "" {
				if _, hit := staticVideoNorm[norm]; hit {
					shadowed = true
					matchedToken = trimmed
					break
				}
			}
		}
		if shadowed {
			slog.Warn("dynamic video_relay_routes entry shadowed by static video_models", "id", d.ID, "matched", matchedToken)
			continue
		}
		out = append(out, d)
	}
	return out, nil
}

func hydrateDynamicVideoRelayRouteModels(
	cfg config.RouterBackendConfig,
	baseModels []config.RouterBackendModelConfig,
	nonShadowed []GatewayPolicyVideoRelayRoute,
) ([]config.RouterBackendVideoModelConfig, error) {
	if len(nonShadowed) == 0 {
		return nil, nil
	}
	origin, apiKey, err := resolveMeasuredVideoRelayBinding(cfg, baseModels)
	if err != nil {
		return nil, err
	}
	out := make([]config.RouterBackendVideoModelConfig, 0, len(nonShadowed))
	for _, r := range nonShadowed {
		if _, ok := allowedGatewayPolicyVideoRelayPaths[r.RelayPath]; !ok {
			return nil, fmt.Errorf("dynamic video_relay_routes entry %q uses disallowed relay_path %q", r.ID, r.RelayPath)
		}
		out = append(out, config.RouterBackendVideoModelConfig{
			ID:                 r.ID,
			UpstreamID:         r.UpstreamID,
			Aliases:            append([]string(nil), r.Aliases...),
			OwnedBy:            r.OwnedBy,
			BaseURL:            origin + r.RelayPath,
			APIKey:             apiKey,
			Sizes:              append([]string(nil), r.Sizes...),
			Seconds:            append([]int(nil), r.Seconds...),
			TimeoutSeconds:     r.TimeoutSeconds,
			ContentTTLSeconds:  r.ContentTTLSeconds,
			InputReference:     r.InputReference,
			InputReferenceMode: r.InputReferenceMode,
			EndReference:       r.EndReference,
			VideoInput:         r.VideoInput,
			BuyerRef:           r.BuyerRef,
		})
	}
	return out, nil
}

func validateCombinedVideoModelsWithPolicy(
	cfg config.RouterBackendConfig,
	baseModels, hydratedText []config.RouterBackendModelConfig,
	hydratedVideos []config.RouterBackendVideoModelConfig,
	pol *RuntimePolicy,
) error {
	if len(hydratedVideos) == 0 {
		return nil
	}
	combinedCfg := cfg
	combinedCfg.VideoModels = mergeStaticAndDynamicVideoModels(cfg.VideoModels, hydratedVideos)
	if err := config.ValidateRouterBackendVideoModels(combinedCfg); err != nil {
		return fmt.Errorf("dynamic video_relay_routes validation failed: %w", err)
	}
	textExact := make(map[string]string, (len(baseModels)+len(hydratedText))*2)
	textNorm := make(map[string]string, (len(baseModels)+len(hydratedText))*2)
	for _, tm := range effectiveBaseModels(baseModels, hydratedText) {
		for _, tok := range append([]string{tm.ID}, tm.Aliases...) {
			trimmed := strings.TrimSpace(tok)
			if trimmed == "" {
				continue
			}
			textExact[strings.ToLower(trimmed)] = tm.ID
			if norm := normalizeDynamicRelayModel(trimmed, pol); norm != "" {
				textNorm[norm] = tm.ID
			}
		}
	}
	audioExact := make(map[string]string, len(cfg.AudioModels)*2)
	audioNorm := make(map[string]string, len(cfg.AudioModels)*2)
	for _, am := range cfg.AudioModels {
		for _, tok := range append([]string{am.ID}, am.Aliases...) {
			trimmed := strings.TrimSpace(tok)
			if trimmed == "" {
				continue
			}
			audioExact[strings.ToLower(trimmed)] = am.ID
			if norm := normalizeDynamicRelayModel(trimmed, pol); norm != "" {
				audioNorm[norm] = am.ID
			}
		}
	}
	imageExact := make(map[string]string, len(cfg.ImageModels)*2)
	imageNorm := make(map[string]string, len(cfg.ImageModels)*2)
	for _, im := range cfg.ImageModels {
		for _, tok := range append([]string{im.ID}, im.Aliases...) {
			trimmed := strings.TrimSpace(tok)
			if trimmed == "" {
				continue
			}
			imageExact[strings.ToLower(trimmed)] = im.ID
			if norm := normalizeDynamicRelayModel(trimmed, pol); norm != "" {
				imageNorm[norm] = im.ID
			}
		}
	}
	for _, vm := range hydratedVideos {
		for _, tok := range append([]string{vm.ID}, vm.Aliases...) {
			trimmed := strings.TrimSpace(tok)
			if trimmed == "" {
				continue
			}
			low := strings.ToLower(trimmed)
			if owner, hit := textExact[low]; hit {
				return fmt.Errorf("dynamic video_relay_routes entry %q collides with text model %q", vm.ID, owner)
			}
			if norm := normalizeDynamicRelayModel(trimmed, pol); norm != "" {
				if owner, hit := textNorm[norm]; hit {
					return fmt.Errorf("dynamic video_relay_routes entry %q collides with text model %q under normalization", vm.ID, owner)
				}
				if owner, hit := audioNorm[norm]; hit {
					return fmt.Errorf("dynamic video_relay_routes entry %q collides with audio model %q under normalization", vm.ID, owner)
				}
				if owner, hit := imageNorm[norm]; hit {
					return fmt.Errorf("dynamic video_relay_routes entry %q collides with image model %q under normalization", vm.ID, owner)
				}
			}
			if owner, hit := audioExact[low]; hit {
				return fmt.Errorf("dynamic video_relay_routes entry %q collides with audio model %q", vm.ID, owner)
			}
			if owner, hit := imageExact[low]; hit {
				return fmt.Errorf("dynamic video_relay_routes entry %q collides with image model %q", vm.ID, owner)
			}
			if pol != nil {
				if mappedCanon, inPub := pol.PublicModelIDs[strings.TrimPrefix(low, "malibu/")]; inPub && mappedCanon != vm.ID {
					return fmt.Errorf("dynamic video_relay_routes entry %q collides with public_model_ids entry for %q", vm.ID, mappedCanon)
				}
			}
		}
	}
	return nil
}

// applyDynamicRoutesWithCommit validates both text relay_routes and
// video_relay_routes, hydrates non-shadowed routes, commits the runtime policy
// callback, stores the UNFILTERED dynamic route descriptors (so future snapshot
// removals restore dual-run routes), and atomically swaps routerBackendState
// and mergedVideoModels under a single m.reloadMu hold.
func (m *routerBackendManager) applyDynamicRoutesWithCommit(
	routes []GatewayPolicyRelayRoute,
	videoRoutes []GatewayPolicyVideoRelayRoute,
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
	nonShadowedVideos, err := filterNonShadowedDynamicVideoRoutes(m.baseModels, m.cfg.VideoModels, videoRoutes, pol)
	if err != nil {
		return err
	}
	hydratedVideos, err := hydrateDynamicVideoRelayRouteModels(m.cfg, m.baseModels, nonShadowedVideos)
	if err != nil {
		return err
	}
	if err := validateCombinedVideoModelsWithPolicy(m.cfg, m.baseModels, hydrated, hydratedVideos, pol); err != nil {
		return err
	}

	if commitPolicy != nil {
		commitPolicy()
	}

	m.dynamicRelayRoutes = cloneGatewayPolicyRelayRoutes(routes)
	m.dynamicRelayModels = append([]config.RouterBackendModelConfig(nil), hydrated...)
	m.dynamicVideoRoutes = cloneGatewayPolicyVideoRelayRoutes(videoRoutes)
	m.dynamicVideoModels = append([]config.RouterBackendVideoModelConfig(nil), hydratedVideos...)
	mergedVideos := mergeStaticAndDynamicVideoModels(m.cfg.VideoModels, m.dynamicVideoModels)
	m.recordRetainedVideoMetadataLocked(mergedVideos, now)
	m.mergedVideoModels.Store(&mergedVideos)
	m.logBlockedDynamicVideoStartFrames(m.dynamicVideoModels)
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
	effDisc := filterDiscoveredModelsExcludingVideo(m.discoveredModels, m.dynamicVideoModels, normFn)
	merged, added, hidden := mergeBaseAndDiscoveredModelsBoundedWithNormalize(m.cfg, effBase, effDisc, m.discoveredPresence, normFn)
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
	m.storeStateLocked(next)
	return nil
}
