package router

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const (
	autoPinnedModelHeader    = "X-Malibu-Auto-Pinned-Model"
	autoSelectorHeader       = "X-Malibu-Auto-Selector"
	autoReasonHeader         = "X-Malibu-Auto-Reason"
	autoModelHeader          = "X-Malibu-Auto-Model"
	autoConversationIDHeader = "X-Malibu-Auto-Conversation-Id"

	autoRoutingDefaultResolveTimeout = 1500 * time.Millisecond
	autoRoutingModelsFetchTimeout    = 800 * time.Millisecond
	autoRoutingModelsCacheTTL        = 30 * time.Second
	autoRoutingModelsStaleMaxAge     = 5 * time.Minute
	autoRoutingMaxResponseBytes      = 64 << 10
	autoRoutingMaxAllowedModels      = 512
	autoRoutingMaxConvIDBytes        = 256
)

var autoRoutingPresetIDs = map[string]bool{
	"auto":                   true,
	"malibu/auto":            true,
	"malibu/auto-tee":        true,
	"malibu/auto-zdr":        true,
	"malibu/auto-coding":     true,
	"malibu/auto-reasoning":  true,
	"malibu/auto-uncensored": true,
}

var autoRoutingMetricPrefixes = []string{
	"aa:",
	"singularity:",
	"coding:",
	"reasoning:",
	"uncensored:",
}

var autoRoutingKnownReasons = map[string]bool{
	"cold-start":    true,
	"incumbent":     true,
	"evidence-hold": true,
	"switched":      true,
	"cold-repick":   true,
	"region-change": true,
	"failover":      true,
}

type autoRoutingContextKey struct{}

// autoRoutingContext carries the Gateway-validated Layer 2 resolution from
// /_relay/auto/v1/resolve through exact concrete-model Coordinator admission,
// pinned Relay dispatch, and buyer response headers.
type autoRoutingContext struct {
	SelectorCanonical string
	PinnedRelaySlug   string
	Reason            string
	ConversationID    string
	RelayOrigin       string
	RelayAPIKey       string
	PublicModelID     string
}

func withAutoRoutingContext(ctx context.Context, ac *autoRoutingContext) context.Context {
	if ac == nil {
		return ctx
	}
	return context.WithValue(ctx, autoRoutingContextKey{}, ac)
}

func autoRoutingContextFrom(ctx context.Context) *autoRoutingContext {
	if ctx == nil {
		return nil
	}
	ac, _ := ctx.Value(autoRoutingContextKey{}).(*autoRoutingContext)
	return ac
}

func (s *Server) autoRoutingEnabled() bool {
	return s != nil && s.cfg.RouterBackend.Enabled && s.cfg.RouterBackend.AutoRoutingEnabled && s.routerBackend != nil
}

func (s *Server) autoRoutingResolveTimeout() time.Duration {
	if s != nil && s.cfg.RouterBackend.AutoRoutingTimeoutMs > 0 {
		return time.Duration(s.cfg.RouterBackend.AutoRoutingTimeoutMs) * time.Millisecond
	}
	return autoRoutingDefaultResolveTimeout
}

func looksLikeAutoRoutingModel(model string) bool {
	low := strings.ToLower(strings.TrimSpace(model))
	if low == "" {
		return false
	}
	if autoRoutingPresetIDs[low] {
		return true
	}
	for _, prefix := range autoRoutingMetricPrefixes {
		if strings.HasPrefix(low, prefix) {
			return true
		}
	}
	return false
}

func validAutoRoutingReason(r string) bool {
	return autoRoutingKnownReasons[strings.TrimSpace(r)]
}

func autoRoutingRelaySlug(m config.RouterBackendModelConfig) string {
	if u := strings.TrimSpace(m.UpstreamID); u != "" {
		return u
	}
	return strings.TrimSpace(m.ID)
}

func autoRoutingPublicModelID(m config.RouterBackendModelConfig) string {
	if pub := strings.TrimSpace(config.PublicModelIDFor(m.ID)); pub != "" {
		return pub
	}
	return strings.TrimSpace(m.ID)
}

func sanitizeAutoConversationID(raw string) (string, bool) {
	if raw == "" {
		return "", true
	}
	if len(raw) > autoRoutingMaxConvIDBytes || !utf8.ValidString(raw) || strings.TrimSpace(raw) != raw {
		return "", false
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return "", false
		}
	}
	return raw, true
}

func extractAutoConversationIDFromBody(rawBody []byte) (string, bool, bool) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(rawBody, &top); err != nil {
		return "", false, false
	}
	raw, exists := top["conversation_id"]
	if !exists || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return "", false, true
	}
	var cid string
	if err := json.Unmarshal(raw, &cid); err != nil {
		return "", true, false
	}
	clean, ok := sanitizeAutoConversationID(cid)
	return clean, true, ok
}

// stampAutoRoutingResponseHeaders emits buyer-visible X-Malibu-Auto-* headers
// after a 2xx pinned auto-routing response.
func stampAutoRoutingResponseHeaders(dst, upstream http.Header, ac *autoRoutingContext) {
	if dst == nil || ac == nil {
		return
	}
	reason := ac.Reason
	if upstream != nil {
		if upReason := strings.TrimSpace(upstream.Get(autoReasonHeader)); validAutoRoutingReason(upReason) {
			reason = upReason
		}
	}
	if validAutoRoutingReason(reason) {
		dst.Set(autoReasonHeader, reason)
	}
	if ac.PublicModelID != "" {
		dst.Set(autoModelHeader, ac.PublicModelID)
	}
}

func (s *Server) autoRoutingRelayBinding() (origin, apiKey string, err error) {
	return resolveMeasuredRelayBinding(s.cfg.RouterBackend, s.routerBackend.baseModels)
}

func (s *Server) autoRoutingAllowedRelayModels(
	p *RuntimePolicy,
	authn authResult,
	trustTier string,
	sortMode string,
	now time.Time,
) (allowedSlugs []string, bySlug map[string]config.RouterBackendModelConfig, anyExcluded bool) {
	st := s.routerBackend.currentState()
	if st == nil {
		return nil, nil, false
	}
	bySlug = make(map[string]config.RouterBackendModelConfig, len(st.ordered))
	var keyAllow []string
	if authn.Bearer != nil {
		keyAllow = authn.Bearer.AllowedModels
	}
	for _, m := range st.ordered {
		if m.FreeAccess {
			continue
		}
		if isSealedStaticModel(m) {
			continue
		}
		if s.routerBackend.allBreakersOpen(m, now) {
			continue
		}
		if len(keyAllow) > 0 && !keyModelAllowedWithPolicy(keyAllow, m.ID, p) {
			anyExcluded = true
			continue
		}
		rawTargets := s.routerBackend.upstreamsFor(m)
		hasRelayTarget := false
		for _, t := range rawTargets {
			if isStrictRelayPathURL(t.baseURL) {
				hasRelayTarget = true
				break
			}
		}
		if !hasRelayTarget {
			continue
		}
		if trustTier != trustTierStandard {
			if _, ok := s.trustTargets(trustTier, m, rawTargets); !ok {
				anyExcluded = true
				continue
			}
		}
		if sortMode == sortModePrivacy {
			if !s.cfg.Features.EHBP.Enabled || len(privacyTargets(m, rawTargets)) == 0 {
				anyExcluded = true
				continue
			}
		}
		slug := autoRoutingRelaySlug(m)
		if slug == "" || len(slug) > 128 {
			continue
		}
		if _, exists := bySlug[slug]; exists {
			continue
		}
		bySlug[slug] = m
		allowedSlugs = append(allowedSlugs, slug)
	}
	sort.Strings(allowedSlugs)
	if len(allowedSlugs) > autoRoutingMaxAllowedModels {
		allowedSlugs = allowedSlugs[:autoRoutingMaxAllowedModels]
		trimmed := make(map[string]config.RouterBackendModelConfig, len(allowedSlugs))
		for _, slug := range allowedSlugs {
			trimmed[slug] = bySlug[slug]
		}
		bySlug = trimmed
	}
	return allowedSlugs, bySlug, anyExcluded
}

type relayAutoResolveResponse struct {
	SelectedModel     string `json:"selected_model"`
	FallbackModel     string `json:"fallback_model"`
	Reason            string `json:"reason"`
	SelectorCanonical string `json:"selector_canonical"`
}

type relayAutoErrorEnvelope struct {
	Error struct {
		Status  int            `json:"status"`
		Type    string         `json:"type"`
		Code    string         `json:"code"`
		Message string         `json:"message"`
		Details map[string]any `json:"details,omitempty"`
	} `json:"error"`
}

func mapRelayAutoError(httpStatus int, raw relayAutoErrorEnvelope) (status int, errType, code, msg string, details map[string]any) {
	c := strings.TrimSpace(raw.Error.Code)
	switch c {
	case "auto_invalid_selector":
		return http.StatusBadRequest, "invalid_request_error", c, "Invalid auto-routing selector or preset", raw.Error.Details
	case "auto_model_not_calibrated":
		return http.StatusUnprocessableEntity, "invalid_request_error", c, "Requested auto-routing metric is not calibrated", raw.Error.Details
	case "auto_no_model_in_range":
		return http.StatusUnprocessableEntity, "invalid_request_error", c, "No calibrated models satisfy the requested intelligence floor", raw.Error.Details
	case "auto_over_price_cap":
		return http.StatusUnprocessableEntity, "invalid_request_error", c, "No qualifying model fits within the requested price cap", raw.Error.Details
	case "auto_excluded_by_settings":
		return http.StatusUnprocessableEntity, "invalid_request_error", c, "All qualifying models are excluded by account or key settings", raw.Error.Details
	case "auto_no_available_offers":
		st := http.StatusServiceUnavailable
		et := "server_error"
		if httpStatus == http.StatusUnprocessableEntity {
			st = http.StatusUnprocessableEntity
			et = "invalid_request_error"
		}
		return st, et, c, "No healthy models currently satisfy this selector", raw.Error.Details
	case "auto_model_index_unavailable":
		return http.StatusServiceUnavailable, "server_error", c, "Auto-routing benchmark index is temporarily unavailable", nil
	case "auto_routing_disabled":
		return http.StatusServiceUnavailable, "server_error", c, "Auto-routing is currently disabled", nil
	case "auto_routing_shadow_only":
		return http.StatusServiceUnavailable, "server_error", c, "Auto-routing is running in shadow mode", nil
	case "invalid_request":
		return http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid auto-routing request", nil
	default:
		return http.StatusServiceUnavailable, "server_error", "auto_routing_unavailable", "Auto-routing is temporarily unavailable", nil
	}
}

func writeAutoRoutingError(w http.ResponseWriter, status int, errType, code, msg string, details map[string]any) {
	if len(details) == 0 {
		writeError(w, status, errType, code, msg)
		return
	}
	retryable := gatewayRetryable(code)
	setGatewayRetryAfter(w, status, code, retryable)
	payload := map[string]any{
		"message":   msg,
		"type":      errType,
		"param":     nil,
		"code":      code,
		"retryable": retryable,
		"details":   details,
	}
	writeJSON(w, status, map[string]any{"error": payload})
}

func autoNoRedirect(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

func (s *Server) callRelayAutoResolve(
	ctx context.Context,
	origin string,
	apiKey string,
	accountRef string,
	reqBody []byte,
) (relayAutoResolveResponse, int, relayAutoErrorEnvelope, error) {
	var okResp relayAutoResolveResponse
	var errEnv relayAutoErrorEnvelope
	reqCtx, cancel := context.WithTimeout(ctx, s.autoRoutingResolveTimeout())
	defer cancel()
	urlStr := strings.TrimRight(origin, "/") + "/_relay/auto/v1/resolve"
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, urlStr, bytes.NewReader(reqBody))
	if err != nil {
		return okResp, 0, errEnv, err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if accountRef != "" {
		req.Header.Set(freeAccessAccountRefHeader, accountRef)
	}
	client := &http.Client{Timeout: s.autoRoutingResolveTimeout(), CheckRedirect: autoNoRedirect}
	resp, err := client.Do(req)
	if err != nil {
		return okResp, 0, errEnv, err
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, autoRoutingMaxResponseBytes))
	if readErr != nil {
		return okResp, resp.StatusCode, errEnv, readErr
	}
	if resp.StatusCode != http.StatusOK {
		_ = json.Unmarshal(raw, &errEnv)
		return okResp, resp.StatusCode, errEnv, nil
	}
	if err := json.Unmarshal(raw, &okResp); err != nil {
		return okResp, resp.StatusCode, errEnv, err
	}
	return okResp, http.StatusOK, errEnv, nil
}

func (s *Server) resolveAutoRoutingForRequest(
	w http.ResponseWriter,
	r *http.Request,
	upCtx context.Context,
	p *RuntimePolicy,
	authn authResult,
	subject usageSubject,
	trustTier string,
	sortMode string,
	body []byte,
	chat chatRequest,
	demand *demandTelemetryState,
) ([]resolvedChatCandidate, bool) {
	if authn.Demo {
		demand.markGatewayFailure(http.StatusForbidden, "auto_excluded_by_settings")
		writeError(w, http.StatusForbidden, "permission_error", "auto_excluded_by_settings", "Auto-routing selectors require an authenticated account")
		return nil, true
	}
	if len(chat.Candidates) > 1 || len(chat.Models) > 1 {
		demand.markGatewayFailure(http.StatusBadRequest, "invalid_request")
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Auto-routing selectors cannot be combined with a models fallback array")
		return nil, true
	}
	if authn.Bearer != nil {
		if err := s.syncKeyAllowedModels(r.Context(), authn.Bearer, requestID(r)); err != nil {
			writeKeyBudgetsUnavailable(w)
			return nil, true
		}
	}
	convID, hasConvID, convOK := extractAutoConversationIDFromBody(body)
	if hasConvID && !convOK {
		demand.markGatewayFailure(http.StatusBadRequest, "invalid_request")
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid conversation_id")
		return nil, true
	}
	origin, apiKey, bindErr := s.autoRoutingRelayBinding()
	if bindErr != nil {
		slog.Warn("auto-routing relay binding unavailable", "error", bindErr)
		demand.markGatewayFailure(http.StatusServiceUnavailable, "auto_routing_unavailable")
		writeError(w, http.StatusServiceUnavailable, "server_error", "auto_routing_unavailable", "Auto-routing is temporarily unavailable")
		return nil, true
	}
	allowedSlugs, bySlug, _ := s.autoRoutingAllowedRelayModels(p, authn, trustTier, sortMode, s.now().UTC())
	var payloadMap map[string]any
	if err := json.Unmarshal(body, &payloadMap); err != nil || payloadMap == nil {
		demand.markGatewayFailure(http.StatusBadRequest, "invalid_request")
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Malformed JSON request body")
		return nil, true
	}
	if allowedSlugs == nil {
		allowedSlugs = []string{}
	}
	payloadMap["allowed_models"] = allowedSlugs
	resolveBody, err := json.Marshal(payloadMap)
	if err != nil {
		demand.markGatewayFailure(http.StatusBadRequest, "invalid_request")
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Could not encode auto-routing request")
		return nil, true
	}
	accountRef := ""
	if subject.AccountID != "" && !strings.HasPrefix(subject.AccountID, "demo:") {
		accountRef = s.routerBackend.freeAccessAccountRef(subject.AccountID)
	}
	resolved, statusCode, errEnv, callErr := s.callRelayAutoResolve(upCtx, origin, apiKey, accountRef, resolveBody)
	if callErr != nil {
		slog.Warn("auto-routing resolve failed", "request_id", requestID(r), "error", callErr)
		demand.markGatewayFailure(http.StatusServiceUnavailable, "auto_routing_unavailable")
		writeError(w, http.StatusServiceUnavailable, "server_error", "auto_routing_unavailable", "Auto-routing is temporarily unavailable")
		return nil, true
	}
	if statusCode != http.StatusOK {
		st, et, code, msg, details := mapRelayAutoError(statusCode, errEnv)
		demand.markGatewayFailure(st, code)
		writeAutoRoutingError(w, st, et, code, msg, details)
		return nil, true
	}
	primaryCfg, ok := bySlug[strings.TrimSpace(resolved.SelectedModel)]
	if !ok || !validAutoRoutingReason(resolved.Reason) || strings.TrimSpace(resolved.SelectorCanonical) == "" {
		slog.Warn("auto-routing resolve returned unmapped or invalid model",
			"request_id", requestID(r), "selected_model", resolved.SelectedModel, "reason", resolved.Reason)
		demand.markGatewayFailure(http.StatusServiceUnavailable, "auto_routing_unavailable")
		writeError(w, http.StatusServiceUnavailable, "server_error", "auto_routing_unavailable", "Auto-routing is temporarily unavailable")
		return nil, true
	}
	out := []resolvedChatCandidate{
		{
			rawModel: chat.Model,
			model:    primaryCfg.ID,
			auto: &autoRoutingContext{
				SelectorCanonical: strings.TrimSpace(resolved.SelectorCanonical),
				PinnedRelaySlug:   strings.TrimSpace(resolved.SelectedModel),
				Reason:            strings.TrimSpace(resolved.Reason),
				ConversationID:    convID,
				RelayOrigin:       origin,
				RelayAPIKey:       apiKey,
				PublicModelID:     autoRoutingPublicModelID(primaryCfg),
			},
		},
	}
	fbSlug := strings.TrimSpace(resolved.FallbackModel)
	if fbSlug != "" && fbSlug != strings.TrimSpace(resolved.SelectedModel) {
		if fbCfg, exists := bySlug[fbSlug]; exists && fbCfg.ID != primaryCfg.ID {
			out = append(out, resolvedChatCandidate{
				rawModel: chat.Model,
				model:    fbCfg.ID,
				auto: &autoRoutingContext{
					SelectorCanonical: strings.TrimSpace(resolved.SelectorCanonical),
					PinnedRelaySlug:   fbSlug,
					Reason:            "failover",
					ConversationID:    convID,
					RelayOrigin:       origin,
					RelayAPIKey:       apiKey,
					PublicModelID:     autoRoutingPublicModelID(fbCfg),
				},
			})
		}
	}
	return out, false
}

type autoModelsCacheEntry struct {
	ID             string `json:"id"`
	SelectorTarget string `json:"selector_target"`
}

type autoModelsCacheState struct {
	mu        sync.Mutex
	fetching  bool
	fetchedAt time.Time
	entries   []autoModelsCacheEntry
}

func (s *Server) fetchRelayAutoModels(ctx context.Context, origin, apiKey string) ([]autoModelsCacheEntry, error) {
	reqCtx, cancel := context.WithTimeout(ctx, autoRoutingModelsFetchTimeout)
	defer cancel()
	urlStr := strings.TrimRight(origin, "/") + "/_relay/auto/v1/models"
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, urlStr, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Accept", "application/json")
	client := &http.Client{Timeout: autoRoutingModelsFetchTimeout, CheckRedirect: autoNoRedirect}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, http.ErrNotSupported
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, autoRoutingMaxResponseBytes))
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Data []struct {
			ID                string `json:"id"`
			AutoRoutingPreset bool   `json:"auto_routing_preset"`
			SelectorTarget    string `json:"selector_target"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}
	out := make([]autoModelsCacheEntry, 0, len(parsed.Data))
	for _, item := range parsed.Data {
		id := strings.TrimSpace(item.ID)
		if !item.AutoRoutingPreset || !strings.HasPrefix(id, "malibu/auto") || len(id) > 64 {
			continue
		}
		out = append(out, autoModelsCacheEntry{
			ID:             id,
			SelectorTarget: strings.TrimSpace(item.SelectorTarget),
		})
	}
	return out, nil
}

func (s *Server) autoRoutingModelEntries(created int64, isDemo bool, seenExactLower map[string]bool) []map[string]any {
	if isDemo || !s.autoRoutingEnabled() {
		return nil
	}
	now := s.now().UTC()
	cache := &s.autoModelsCache
	cache.mu.Lock()
	fresh := !cache.fetchedAt.IsZero() && now.Sub(cache.fetchedAt) < autoRoutingModelsCacheTTL
	if fresh || cache.fetching {
		var snapshot []autoModelsCacheEntry
		if !cache.fetchedAt.IsZero() && now.Sub(cache.fetchedAt) < autoRoutingModelsStaleMaxAge {
			snapshot = append([]autoModelsCacheEntry(nil), cache.entries...)
		}
		cache.mu.Unlock()
		return formatAutoModelEntries(snapshot, created, seenExactLower)
	}
	cache.fetching = true
	var stale []autoModelsCacheEntry
	if !cache.fetchedAt.IsZero() && now.Sub(cache.fetchedAt) < autoRoutingModelsStaleMaxAge {
		stale = append([]autoModelsCacheEntry(nil), cache.entries...)
	}
	cache.mu.Unlock()

	origin, apiKey, bindErr := s.autoRoutingRelayBinding()
	var fetched []autoModelsCacheEntry
	var fetchErr error
	if bindErr != nil {
		fetchErr = bindErr
	} else {
		fetched, fetchErr = s.fetchRelayAutoModels(context.Background(), origin, apiKey)
	}

	cache.mu.Lock()
	cache.fetching = false
	if fetchErr == nil {
		cache.entries = fetched
		cache.fetchedAt = now
		snapshot := append([]autoModelsCacheEntry(nil), fetched...)
		cache.mu.Unlock()
		return formatAutoModelEntries(snapshot, created, seenExactLower)
	}
	cache.mu.Unlock()
	return formatAutoModelEntries(stale, created, seenExactLower)
}

func formatAutoModelEntries(entries []autoModelsCacheEntry, created int64, seenExactLower map[string]bool) []map[string]any {
	if len(entries) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		low := strings.ToLower(e.ID)
		if seenExactLower[low] {
			continue
		}
		seenExactLower[low] = true
		entry := map[string]any{
			"id":                  e.ID,
			"object":              "model",
			"created":             created,
			"owned_by":            "malibu",
			"auto_routing_preset": true,
		}
		if e.SelectorTarget != "" {
			entry["selector_target"] = e.SelectorTarget
		}
		out = append(out, entry)
	}
	return out
}
