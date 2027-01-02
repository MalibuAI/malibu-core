package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const (
	maxDiscoveryModelsBodyBytes     = 4 << 20
	maxDiscoveredModels             = 1024
	maxDiscoveredModelIDLen         = 256
	maxDiscoveredOwnedByLen         = 128
	maxDiscoveryContextWindow       = 4_000_000
	defaultDiscoveryPollSeconds     = 60
	defaultDiscoveryTimeoutSeconds  = 10
	defaultDiscoveryMaxOutputTokens = 8192
	defaultDiscoveryContextWindow   = 32768
	minDiscoveryPollInterval        = 5 * time.Second
)

type upstreamModelsListResponse struct {
	Data []upstreamDiscoveredModel `json:"data"`
}

type upstreamDiscoveredModel struct {
	ID                  string                         `json:"id"`
	Created             int64                          `json:"created"`
	OwnedBy             string                         `json:"owned_by"`
	ContextLength       int                            `json:"context_length"`
	MaxContextTokens    int                            `json:"max_context_tokens"`
	MaxOutputTokens     int64                          `json:"max_output_tokens"`
	SupportedParameters []string                       `json:"supported_parameters"`
	TopProvider         *upstreamDiscoveredTopProvider `json:"top_provider"`
	Architecture        *upstreamDiscoveredArch        `json:"architecture"`
	Capabilities        *upstreamDiscoveredCaps        `json:"capabilities"`
}

type upstreamDiscoveredTopProvider struct {
	ContextLength       int   `json:"context_length"`
	MaxCompletionTokens int64 `json:"max_completion_tokens"`
}

type upstreamDiscoveredArch struct {
	InputModalities []string `json:"input_modalities"`
	Modality        string   `json:"modality"`
}

type upstreamDiscoveredCaps struct {
	ContextLength             int      `json:"context_length"`
	MaxContextToken           int      `json:"max_context_tokens"`
	MaxOutputTokens           int64    `json:"max_output_tokens"`
	Vision                    *bool    `json:"vision"`
	Tools                     *bool    `json:"tools"`
	CustomTools               *bool    `json:"custom_tools"`
	Reasoning                 *bool    `json:"reasoning"`
	SupportedReasoningEfforts []string `json:"supported_reasoning_efforts"`
	ReasoningField            string   `json:"reasoning_field"`
	ResponseFormat            *bool    `json:"response_format"`
}

func discoveryPatternMatches(patterns []string, modelID string) bool {
	idLower := strings.ToLower(strings.TrimSpace(modelID))
	idNorm := config.NormalizeModelKey(modelID)
	for _, raw := range patterns {
		pat := strings.ToLower(strings.TrimSpace(raw))
		if pat == "" {
			continue
		}
		if strings.HasSuffix(pat, "*") {
			prefix := strings.TrimSuffix(pat, "*")
			if strings.HasPrefix(idLower, prefix) || strings.HasPrefix(idNorm, prefix) {
				return true
			}
			continue
		}
		if idLower == pat || idNorm == config.NormalizeModelKey(pat) {
			return true
		}
	}
	return false
}

func hasASCIIControlOrWhitespace(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c == 0x7f {
			return true
		}
	}
	return false
}

func discoveryModelPermitted(cfg config.RouterBackendDiscoveryConfig, modelID string) bool {
	id := strings.TrimSpace(modelID)
	norm := config.NormalizeModelKey(id)
	if id == "" || norm == "" || len(id) > maxDiscoveredModelIDLen || strings.EqualFold(id, "default") || norm == "default" || config.IsPoolModelID(id) || hasASCIIControlOrWhitespace(id) || !isPublicModelID(id) {
		return false
	}
	if len(cfg.Blocklist) > 0 && discoveryPatternMatches(cfg.Blocklist, id) {
		return false
	}
	if len(cfg.Allowlist) > 0 && !discoveryPatternMatches(cfg.Allowlist, id) {
		return false
	}
	return true
}

func normalizeDiscoveryBaseURL(raw string) string {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if strings.HasSuffix(trimmed, "/v1") {
		return strings.TrimSuffix(trimmed, "/v1")
	}
	return trimmed
}

func discoveryModelsURL(baseURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("invalid discovery base_url %q", baseURL)
	}
	p := strings.TrimRight(u.Path, "/")
	if strings.HasSuffix(p, "/v1") {
		u.Path = p + "/models"
	} else {
		u.Path = p + "/v1/models"
	}
	u.RawQuery = ""
	u.Fragment = ""
	return u.String(), nil
}

func convertDiscoveredModelWithPresence(raw upstreamDiscoveredModel, src config.RouterBackendDiscoverySourceConfig, discCfg config.RouterBackendDiscoveryConfig) (config.RouterBackendModelConfig, discoveredFieldPresence) {
	id := strings.TrimSpace(raw.ID)
	ownedBy := strings.TrimSpace(raw.OwnedBy)
	if ownedBy == "" {
		ownedBy = strings.TrimSpace(src.OwnedBy)
	}
	ownedBy = normalizeLegacyOwnedBy(ownedBy)
	if ownedBy == "" {
		if slash := strings.IndexByte(id, '/'); slash > 0 {
			ownedBy = id[:slash]
		} else {
			ownedBy = "malibu"
		}
	}
	if len(ownedBy) > maxDiscoveredOwnedByLen {
		ownedBy = ownedBy[:maxDiscoveredOwnedByLen]
	}
	var pres discoveredFieldPresence
	ctxLen := raw.ContextLength
	if ctxLen <= 0 {
		ctxLen = raw.MaxContextTokens
	}
	if ctxLen <= 0 && raw.Capabilities != nil {
		if raw.Capabilities.ContextLength > 0 {
			ctxLen = raw.Capabilities.ContextLength
		} else if raw.Capabilities.MaxContextToken > 0 {
			ctxLen = raw.Capabilities.MaxContextToken
		}
	}
	if ctxLen <= 0 && raw.TopProvider != nil && raw.TopProvider.ContextLength > 0 {
		ctxLen = raw.TopProvider.ContextLength
	}
	if ctxLen > 0 {
		pres.ContextWindow = true
	} else {
		if discCfg.DefaultContextWindow > 0 {
			ctxLen = discCfg.DefaultContextWindow
		} else {
			ctxLen = defaultDiscoveryContextWindow
		}
	}
	if ctxLen > maxDiscoveryContextWindow {
		ctxLen = maxDiscoveryContextWindow
	}

	maxOut := raw.MaxOutputTokens
	if maxOut <= 0 && raw.Capabilities != nil && raw.Capabilities.MaxOutputTokens > 0 {
		maxOut = raw.Capabilities.MaxOutputTokens
	}
	if maxOut <= 0 && raw.TopProvider != nil && raw.TopProvider.MaxCompletionTokens > 0 {
		maxOut = raw.TopProvider.MaxCompletionTokens
	}
	if maxOut > 0 {
		pres.MaxOutput = true
	} else {
		if discCfg.DefaultMaxOutputTokens > 0 {
			maxOut = discCfg.DefaultMaxOutputTokens
		} else {
			maxOut = defaultDiscoveryMaxOutputTokens
		}
	}
	if maxOut > config.ModelMaxOutputTokensCeiling {
		maxOut = config.ModelMaxOutputTokensCeiling
	}

	var vision, tools, reasoning, responseFormat bool
	var customToolsPtr *bool
	var supportedEfforts []string
	seenEfforts := make(map[string]struct{})
	if raw.Capabilities != nil {
		if raw.Capabilities.Vision != nil {
			vision = *raw.Capabilities.Vision
			pres.Vision = true
		}
		if raw.Capabilities.Tools != nil {
			tools = *raw.Capabilities.Tools
			pres.Tools = true
		}
		if raw.Capabilities.Reasoning != nil {
			reasoning = *raw.Capabilities.Reasoning
			pres.Reasoning = true
		}
		if raw.Capabilities.ResponseFormat != nil {
			responseFormat = *raw.Capabilities.ResponseFormat
			pres.ResponseFormat = true
		}
		if raw.Capabilities.CustomTools != nil {
			v := *raw.Capabilities.CustomTools
			customToolsPtr = &v
			pres.CustomTools = true
		}
		for _, rawEffort := range raw.Capabilities.SupportedReasoningEfforts {
			if config.ValidReasoningEffortValue(rawEffort) {
				norm := strings.ToLower(strings.TrimSpace(rawEffort))
				if _, dup := seenEfforts[norm]; !dup {
					seenEfforts[norm] = struct{}{}
					supportedEfforts = append(supportedEfforts, norm)
				}
			}
		}
	}
	if !pres.Vision && raw.Architecture != nil {
		for _, mod := range raw.Architecture.InputModalities {
			if strings.EqualFold(strings.TrimSpace(mod), "image") {
				vision = true
				pres.Vision = true
				break
			}
		}
		if !vision && strings.Contains(strings.ToLower(raw.Architecture.Modality), "image") {
			vision = true
			pres.Vision = true
		}
	}
	for _, p := range raw.SupportedParameters {
		switch strings.ToLower(strings.TrimSpace(p)) {
		case "tools", "tool_choice":
			tools = true
			pres.Tools = true
		case "custom_tools":
			if !pres.CustomTools {
				t := true
				customToolsPtr = &t
				pres.CustomTools = true
			}
		case "reasoning", "reasoning_effort", "include_reasoning":
			reasoning = true
			pres.Reasoning = true
		case "response_format", "structured_outputs":
			responseFormat = true
			pres.ResponseFormat = true
		}
	}

	inlineRemoteImages := vision
	return config.RouterBackendModelConfig{
		ID:                        id,
		UpstreamID:                id,
		OwnedBy:                   ownedBy,
		BaseURL:                   normalizeDiscoveryBaseURL(src.BaseURL),
		APIKey:                    strings.TrimSpace(src.APIKey),
		HeaderTimeoutSeconds:      src.HeaderTimeoutSeconds,
		AllowSpillover:            src.AllowSpillover,
		MaxOutputTokens:           maxOut,
		ContextWindow:             ctxLen,
		Vision:                    vision,
		InlineRemoteImageURLs:     &inlineRemoteImages,
		Reasoning:                 reasoning,
		SupportedReasoningEfforts: supportedEfforts,
		ReasoningField:            "",
		Tools:                     tools,
		CustomTools:               customToolsPtr,
		ResponseFormat:            responseFormat,
		CreatedAt:                 raw.Created,
	}, pres
}

func (s *Server) fetchDiscoveredModelsFromSource(ctx context.Context, client *http.Client, src config.RouterBackendDiscoverySourceConfig, discCfg config.RouterBackendDiscoveryConfig) ([]config.RouterBackendModelConfig, map[string]discoveredFieldPresence, error) {
	endpoint, err := discoveryModelsURL(src.BaseURL)
	if err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Accept", "application/json")
	apiKey := strings.TrimSpace(src.APIKey)
	if apiKey == "" && s.routerBackend != nil {
		apiKey = strings.TrimSpace(s.routerBackend.cfg.APIKey)
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("discovery endpoint returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDiscoveryModelsBodyBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if int64(len(body)) > maxDiscoveryModelsBodyBytes {
		return nil, nil, fmt.Errorf("discovery response exceeds %d bytes", maxDiscoveryModelsBodyBytes)
	}
	var parsed upstreamModelsListResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, nil, fmt.Errorf("decode discovery response: %w", err)
	}
	out := make([]config.RouterBackendModelConfig, 0, min(len(parsed.Data), maxDiscoveredModels))
	presMap := make(map[string]discoveredFieldPresence, min(len(parsed.Data), maxDiscoveredModels))
	for _, raw := range parsed.Data {
		if len(out) >= maxDiscoveredModels {
			break
		}
		if !discoveryModelPermitted(discCfg, raw.ID) {
			continue
		}
		m, pres := convertDiscoveredModelWithPresence(raw, src, discCfg)
		out = append(out, m)
		presMap[strings.ToLower(strings.TrimSpace(m.ID))] = pres
	}
	return out, presMap, nil
}

func (s *Server) loadPublicRateCardCacheForDiscovery(ctx context.Context) (*publicRateCardDerivedCache, bool) {
	if cached, ok := s.lookupPublicFeed(publicRateCardMergedKey); ok {
		return s.derivedRateCardCache(cached.body)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, publicRateCardPath, nil)
	if err != nil {
		return nil, false
	}
	_, rawBody, ok, _ := s.resolveRateCardBody(req)
	if !ok {
		return nil, false
	}
	return s.derivedRateCardCache(rawBody)
}

// RefreshRouterBackendDiscovery polls configured upstream /v1/models endpoints,
// applies allowlist/blocklist and optional rate-card pricing parity filters,
// merges healthy discovered models after static/snapshot models, and atomically
// swaps the live routerBackendState (issue #74 Part B).
func (s *Server) RefreshRouterBackendDiscovery(ctx context.Context) (int, error) {
	if s == nil || s.routerBackend == nil || !s.routerBackend.cfg.Discovery.Enabled {
		return 0, nil
	}
	mgr := s.routerBackend
	discCfg := mgr.cfg.Discovery
	sources := discCfg.Sources
	if len(sources) == 0 {
		sources = []config.RouterBackendDiscoverySourceConfig{{
			BaseURL: mgr.cfg.BaseURL,
			APIKey:  mgr.cfg.APIKey,
		}}
	}
	timeout := time.Duration(discCfg.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = defaultDiscoveryTimeoutSeconds * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client := &http.Client{
		Timeout: timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	var rateCache *publicRateCardDerivedCache
	if discCfg.RequireRateCardRow {
		rc, ok := s.loadPublicRateCardCacheForDiscovery(reqCtx)
		if !ok {
			return 0, errors.New("rate-card unavailable for discovery pricing parity check")
		}
		rateCache = rc
	}

	type sourceFetchResult struct {
		key        string
		models     []config.RouterBackendModelConfig
		presence   map[string]discoveredFieldPresence
		freeVision []discoveredFreeVisionEntry
		ok         bool
	}
	results := make([]sourceFetchResult, 0, len(sources))
	var firstErr error
	succeededSources := 0
	for i, src := range sources {
		srcKey := fmt.Sprintf("%d:%s", i, normalizeDiscoveryBaseURL(src.BaseURL))
		models, presMap, err := s.fetchDiscoveredModelsFromSource(reqCtx, client, src, discCfg)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			results = append(results, sourceFetchResult{key: srcKey, ok: false})
			continue
		}
		succeededSources++
		filtered := make([]config.RouterBackendModelConfig, 0, len(models))
		var freeVision []discoveredFreeVisionEntry
		for _, m := range models {
			lowerID := strings.ToLower(strings.TrimSpace(m.ID))
			if strings.HasSuffix(config.StripMalibuModelPrefix(m.ID), "-free") {
				if p, ok := presMap[lowerID]; ok && p.Vision {
					freeVision = append(freeVision, discoveredFreeVisionEntry{id: m.ID, vision: m.Vision})
				}
			}
			if rateCache != nil {
				if _, _, hasPrice := s.lookupPublicRateCardRowCached(rateCache, m.ID); !hasPrice {
					continue
				}
			}
			filtered = append(filtered, m)
		}
		results = append(results, sourceFetchResult{key: srcKey, models: filtered, presence: presMap, freeVision: freeVision, ok: true})
	}
	if succeededSources == 0 {
		if firstErr != nil {
			return 0, firstErr
		}
		return 0, errors.New("no discovery sources configured")
	}

	mgr.reloadMu.Lock()
	if mgr.discoveredBySource == nil {
		mgr.discoveredBySource = make(map[string][]config.RouterBackendModelConfig, len(sources))
	}
	if mgr.discoveredPresenceSrc == nil {
		mgr.discoveredPresenceSrc = make(map[string]map[string]discoveredFieldPresence, len(sources))
	}
	if mgr.discoveredFreeVisionSrc == nil {
		mgr.discoveredFreeVisionSrc = make(map[string][]discoveredFreeVisionEntry, len(sources))
	}
	for _, res := range results {
		if res.ok {
			mgr.discoveredBySource[res.key] = res.models
			mgr.discoveredPresenceSrc[res.key] = res.presence
			mgr.discoveredFreeVisionSrc[res.key] = res.freeVision
		}
	}
	pol := mgr.currentPolicy()
	normFn := func(id string) string { return normalizeDynamicRelayModel(id, pol) }
	discoveredByNorm := make(map[string]config.RouterBackendModelConfig)
	mergedPresence := make(map[string]discoveredFieldPresence)
	freeVisionBuilder := newFreeDiscoveredVisionBuilder()
	for _, res := range results {
		// Record explicit vision flags reported for -free spellings even if
		// RequireRateCardRow filtered them out of discoveredBySource.
		for _, fv := range mgr.discoveredFreeVisionSrc[res.key] {
			if mgr.isFreeAccessSpelling(fv.id, normFn(fv.id)) {
				freeVisionBuilder.add(fv.id, fv.vision)
			}
		}
		srcPres := mgr.discoveredPresenceSrc[res.key]
		for _, m := range mgr.discoveredBySource[res.key] {
			norm := normFn(m.ID)
			// A discovered -free spelling of the free access paid model
			// normalizes onto the paid key; first-seen must never let it
			// replace (or enrich) the paid entry. The free route is built
			// from the paid entry instead (free_access.go), with explicit
			// vision capability narrowed via freeDiscoveredVision.
			if mgr.isFreeAccessSpelling(m.ID, norm) {
				if srcPres != nil {
					lowerID := strings.ToLower(strings.TrimSpace(m.ID))
					if p, ok := srcPres[lowerID]; ok && p.Vision {
						freeVisionBuilder.add(m.ID, m.Vision)
					}
				}
				continue
			}
			if len(discoveredByNorm) >= maxDiscoveredModels {
				continue
			}
			if _, exists := discoveredByNorm[norm]; !exists {
				discoveredByNorm[norm] = m
				if srcPres != nil {
					lowerID := strings.ToLower(strings.TrimSpace(m.ID))
					if p, ok := srcPres[lowerID]; ok {
						mergedPresence[lowerID] = p
					}
				}
			}
		}
	}
	discovered := make([]config.RouterBackendModelConfig, 0, len(discoveredByNorm))
	for _, m := range discoveredByNorm {
		discovered = append(discovered, m)
	}
	sort.Slice(discovered, func(i, j int) bool {
		return discovered[i].ID < discovered[j].ID
	})

	mgr.discoveredModels = discovered
	mgr.discoveredPresence = mergedPresence
	mgr.freeDiscoveredVision = freeVisionBuilder.build()
	cur := mgr.state.Load()
	var prevSlots map[string]*routedModelSlots
	var snapVer int64
	var snapSHA string
	thresh := max(mgr.cfg.BreakerFailureThreshold, 1)
	cooldown := time.Duration(max(mgr.cfg.BreakerCooldownSeconds, 1)) * time.Second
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
	effBase := effectiveBaseModels(mgr.baseModels, mgr.dynamicRelayModels)
	effDisc := filterDiscoveredModelsExcludingVideo(discovered, mgr.dynamicVideoModels, normFn)
	merged, added, hidden := mergeBaseAndDiscoveredModelsBoundedWithNormalize(mgr.cfg, effBase, effDisc, mgr.discoveredPresence, normFn)
	mgr.logHiddenDiscoveryDuplicates(hidden)
	next := buildRouterBackendStateWithNormalize(
		merged,
		max(mgr.cfg.PerModelConcurrency, 1),
		prevSlots,
		thresh,
		cooldown,
		snapVer,
		snapSHA,
		added,
		s.now().UTC(),
		normFn,
	)
	mgr.storeStateLocked(next)
	mgr.reloadMu.Unlock()

	s.invalidateDerivedRateCardCache()
	return added, firstErr
}
