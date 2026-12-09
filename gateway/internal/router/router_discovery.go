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
	ContextLength   int  `json:"context_length"`
	MaxContextToken int  `json:"max_context_tokens"`
	Vision          bool `json:"vision"`
	Tools           bool `json:"tools"`
	Reasoning       bool `json:"reasoning"`
	ResponseFormat  bool `json:"response_format"`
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

func discoveryModelPermitted(cfg config.RouterBackendDiscoveryConfig, modelID string) bool {
	id := strings.TrimSpace(modelID)
	norm := config.NormalizeModelKey(id)
	if id == "" || norm == "" || strings.EqualFold(id, "default") || norm == "default" || config.IsPoolModelID(id) || strings.ContainsAny(id, " \t\r\n") {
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

func convertDiscoveredModel(raw upstreamDiscoveredModel, src config.RouterBackendDiscoverySourceConfig, discCfg config.RouterBackendDiscoveryConfig) config.RouterBackendModelConfig {
	id := strings.TrimSpace(raw.ID)
	ownedBy := strings.TrimSpace(raw.OwnedBy)
	if ownedBy == "" {
		ownedBy = strings.TrimSpace(src.OwnedBy)
	}
	if ownedBy == "" {
		if slash := strings.IndexByte(id, '/'); slash > 0 {
			ownedBy = id[:slash]
		} else {
			ownedBy = "macprovider"
		}
	}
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
	if ctxLen <= 0 {
		if discCfg.DefaultContextWindow > 0 {
			ctxLen = discCfg.DefaultContextWindow
		} else {
			ctxLen = defaultDiscoveryContextWindow
		}
	}

	maxOut := raw.MaxOutputTokens
	if maxOut <= 0 && raw.TopProvider != nil && raw.TopProvider.MaxCompletionTokens > 0 {
		maxOut = raw.TopProvider.MaxCompletionTokens
	}
	if maxOut <= 0 {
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
	if raw.Capabilities != nil {
		vision = raw.Capabilities.Vision
		tools = raw.Capabilities.Tools
		reasoning = raw.Capabilities.Reasoning
		responseFormat = raw.Capabilities.ResponseFormat
	}
	if !vision && raw.Architecture != nil {
		for _, mod := range raw.Architecture.InputModalities {
			if strings.EqualFold(strings.TrimSpace(mod), "image") {
				vision = true
				break
			}
		}
		if !vision && strings.Contains(strings.ToLower(raw.Architecture.Modality), "image") {
			vision = true
		}
	}
	for _, p := range raw.SupportedParameters {
		switch strings.ToLower(strings.TrimSpace(p)) {
		case "tools", "tool_choice":
			tools = true
		case "reasoning", "reasoning_effort", "include_reasoning":
			reasoning = true
		case "response_format", "structured_outputs":
			responseFormat = true
		}
	}

	return config.RouterBackendModelConfig{
		ID:                   id,
		UpstreamID:           id,
		OwnedBy:              ownedBy,
		BaseURL:              strings.TrimSpace(src.BaseURL),
		APIKey:               strings.TrimSpace(src.APIKey),
		HeaderTimeoutSeconds: src.HeaderTimeoutSeconds,
		AllowSpillover:       src.AllowSpillover,
		MaxOutputTokens:      maxOut,
		ContextWindow:        ctxLen,
		Vision:               vision,
		Reasoning:            reasoning,
		Tools:                tools,
		ResponseFormat:       responseFormat,
	}
}

func (s *Server) fetchDiscoveredModelsFromSource(ctx context.Context, client *http.Client, src config.RouterBackendDiscoverySourceConfig, discCfg config.RouterBackendDiscoveryConfig) ([]config.RouterBackendModelConfig, error) {
	endpoint, err := discoveryModelsURL(src.BaseURL)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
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
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("discovery endpoint returned HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDiscoveryModelsBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > maxDiscoveryModelsBodyBytes {
		return nil, fmt.Errorf("discovery response exceeds %d bytes", maxDiscoveryModelsBodyBytes)
	}
	var parsed upstreamModelsListResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode discovery response: %w", err)
	}
	out := make([]config.RouterBackendModelConfig, 0, len(parsed.Data))
	for _, raw := range parsed.Data {
		if !discoveryModelPermitted(discCfg, raw.ID) {
			continue
		}
		out = append(out, convertDiscoveredModel(raw, src, discCfg))
	}
	return out, nil
}

func (s *Server) loadPublicRateCardCacheForDiscovery(ctx context.Context) (*publicRateCardDerivedCache, bool) {
	if cached, ok := s.lookupPublicFeed(publicRateCardPath); ok {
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

	discoveredByNorm := make(map[string]config.RouterBackendModelConfig)
	var firstErr error
	succeededSources := 0
	for _, src := range sources {
		models, err := s.fetchDiscoveredModelsFromSource(reqCtx, client, src, discCfg)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		succeededSources++
		for _, m := range models {
			if rateCache != nil {
				if _, _, hasPrice := s.lookupPublicRateCardRowCached(rateCache, m.ID); !hasPrice {
					continue
				}
			}
			norm := config.NormalizeModelKey(m.ID)
			if _, exists := discoveredByNorm[norm]; !exists {
				discoveredByNorm[norm] = m
			}
		}
	}
	if succeededSources == 0 {
		if firstErr != nil {
			return 0, firstErr
		}
		return 0, errors.New("no discovery sources configured")
	}

	discovered := make([]config.RouterBackendModelConfig, 0, len(discoveredByNorm))
	for _, m := range discoveredByNorm {
		discovered = append(discovered, m)
	}
	sort.Slice(discovered, func(i, j int) bool {
		return discovered[i].ID < discovered[j].ID
	})

	mgr.reloadMu.Lock()
	mgr.discoveredModels = discovered
	cur := mgr.state.Load()
	var prevSem map[string]chan struct{}
	var snapVer int64
	var snapSHA string
	thresh := max(mgr.cfg.BreakerFailureThreshold, 1)
	cooldown := time.Duration(max(mgr.cfg.BreakerCooldownSeconds, 1)) * time.Second
	if cur != nil {
		prevSem = cur.modelSem
		snapVer = cur.snapshotVersion
		snapSHA = cur.snapshotSHA256
		if cur.breakerThresh > 0 {
			thresh = cur.breakerThresh
		}
		if cur.breakerCooldown > 0 {
			cooldown = cur.breakerCooldown
		}
	}
	merged, added := mergeBaseAndDiscoveredModels(mgr.baseModels, discovered)
	next := buildRouterBackendState(
		merged,
		max(mgr.cfg.PerModelConcurrency, 1),
		prevSem,
		thresh,
		cooldown,
		snapVer,
		snapSHA,
		added,
		s.now().UTC(),
	)
	mgr.state.Store(next)
	mgr.reloadMu.Unlock()

	s.invalidateDerivedRateCardCache()
	return added, nil
}
