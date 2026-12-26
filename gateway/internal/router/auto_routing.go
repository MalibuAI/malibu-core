package router

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/outbound"
)

const (
	autoPinnedModelHeader    = "X-Malibu-Auto-Pinned-Model"
	autoSelectorHeader       = "X-Malibu-Auto-Selector"
	autoReasonHeader         = "X-Malibu-Auto-Reason"
	autoModelHeader          = "X-Malibu-Auto-Model"
	autoConversationIDHeader = "X-Malibu-Auto-Conversation-Id"

	autoRoutingDefaultResolveTimeout     = 1500 * time.Millisecond
	autoRoutingModelsFetchTimeout        = 800 * time.Millisecond
	autoRoutingModelsCacheTTL            = 30 * time.Second
	autoRoutingModelsFailureBackoff      = 10 * time.Second
	autoRoutingModelsStaleMaxAge         = 5 * time.Minute
	autoRoutingMaxResponseBytes          = 64 << 10
	autoRoutingMaxResolveBodyBytes       = 1 << 20
	autoRoutingMaxSelectorCanonicalBytes = 256
	autoRoutingMaxAllowedModels          = 512
	autoRoutingMaxConvIDBytes            = 256
	autoRoutingMaxPresets                = 16
	autoRoutingMaxSelectorTargetLen      = 128
)

var autoRoutingPresetIDs = map[string]bool{
	"auto":                   true,
	"malibu/auto":            true,
	"malibu/auto-tee":        true,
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

var autoPresetIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9/._-]{0,63}$`)
var autoRelaySlugPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)

var autoAllowedDetailKeysByCode = map[string]map[string]bool{
	"auto_model_not_calibrated": {
		"metric": true,
	},
	"auto_no_model_in_range": {
		"metric":              true,
		"floor":               true,
		"max_available_score": true,
	},
	"auto_over_price_cap": {
		"cap_usd_per_1m":                true,
		"cheapest_qualifying_model":     true,
		"cheapest_effective_usd_per_1m": true,
	},
	"auto_excluded_by_settings": {
		"metric":         true,
		"floor":          true,
		"excluded_count": true,
	},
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
	HeaderTimeout     time.Duration
	ZDR               bool
	RequireZDR        bool
}

type autoAllowedModelEntry struct {
	cfg           config.RouterBackendModelConfig
	relaySlug     string
	headerTimeout time.Duration
	zdr           bool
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

func autoSelectorPresetBase(low string) string {
	end := len(low)
	if idx := strings.IndexByte(low, '+'); idx != -1 && idx < end {
		end = idx
	}
	if idx := strings.IndexByte(low, ':'); idx != -1 && idx < end {
		end = idx
	}
	return low[:end]
}

func hasSelectorModifier(low, mod string) bool {
	needle := "+" + mod
	offset := 0
	for {
		idx := strings.Index(low[offset:], needle)
		if idx == -1 {
			return false
		}
		after := offset + idx + len(needle)
		if after == len(low) || low[after] == '+' || low[after] == ':' {
			return true
		}
		offset += idx + 1
	}
}

func looksLikeAutoRoutingModel(model string) bool {
	low := strings.ToLower(strings.TrimSpace(model))
	if low == "" {
		return false
	}
	if autoRoutingPresetIDs[autoSelectorPresetBase(low)] {
		return true
	}
	for _, prefix := range autoRoutingMetricPrefixes {
		if strings.HasPrefix(low, prefix) {
			return true
		}
	}
	return false
}

func selectorRequestsTEE(model string) bool {
	low := strings.ToLower(strings.TrimSpace(model))
	return autoSelectorPresetBase(low) == "malibu/auto-tee" || hasSelectorModifier(low, "tee")
}

func selectorRequestsZDR(model string) bool {
	low := strings.ToLower(strings.TrimSpace(model))
	return hasSelectorModifier(low, "zdr")
}

// enforceZDRInSelector ensures X-Malibu-Trust: zdr is enforced inside Relay's
// Layer 2 selector, not just Gateway's allowed_models list.
func enforceZDRInSelector(model string) string {
	trimmed := strings.TrimSpace(model)
	low := strings.ToLower(trimmed)
	if hasSelectorModifier(low, "zdr") {
		return trimmed
	}
	for _, obj := range []string{":cheapest", ":balanced", ":fastest"} {
		if strings.HasSuffix(low, obj) {
			return trimmed[:len(trimmed)-len(obj)] + "+zdr" + trimmed[len(trimmed)-len(obj):]
		}
	}
	return trimmed + "+zdr"
}

func validAutoRoutingReason(r string) bool {
	return autoRoutingKnownReasons[strings.TrimSpace(r)]
}

func autoRoutingPublicModelID(m config.RouterBackendModelConfig) string {
	if pub := strings.TrimSpace(config.PublicModelIDFor(m.ID)); pub != "" {
		return pub
	}
	return strings.TrimSpace(m.ID)
}

func sanitizeAutoConversationID(raw string) (string, bool) {
	if raw == "" || len(raw) > autoRoutingMaxConvIDBytes || !utf8.ValidString(raw) || strings.TrimSpace(raw) != raw {
		return "", false
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) ||
			r == 0x2028 || r == 0x2029 || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) {
			return "", false
		}
	}
	return raw, true
}

// extractAutoConversationIDFromBody strictly scans top-level JSON object keys
// so duplicate or case-variant conversation_id keys fail closed with 400.
func extractAutoConversationIDFromBody(rawBody []byte) (string, bool, bool) {
	dec := json.NewDecoder(bytes.NewReader(rawBody))
	tok, err := dec.Token()
	if err != nil {
		return "", false, false
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return "", false, false
	}
	var seen bool
	var raw json.RawMessage
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return "", false, false
		}
		key, ok := keyTok.(string)
		if !ok {
			return "", false, false
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return "", false, false
		}
		if strings.EqualFold(key, "conversation_id") {
			if key != "conversation_id" || seen {
				return "", true, false
			}
			seen = true
			raw = val
		}
	}
	endTok, err := dec.Token()
	if err != nil {
		return "", false, false
	}
	if d, ok := endTok.(json.Delim); !ok || d != '}' {
		return "", false, false
	}
	if !seen || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return "", false, true
	}
	var cid string
	if err := json.Unmarshal(raw, &cid); err != nil {
		return "", true, false
	}
	clean, ok := sanitizeAutoConversationID(cid)
	return clean, true, ok
}

func safeDataURLBase64Prefix(inner []byte) []byte {
	const marker = ";base64,"
	if len(inner) < 5+len(marker) {
		return nil
	}
	limit := len(inner)
	if limit > 96 {
		limit = 96
	}
	prefix := inner[:limit]
	idx := bytes.Index(bytes.ToLower(prefix), []byte(marker))
	if idx < 5 {
		return nil
	}
	for _, b := range inner[5:idx] {
		isSafe := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') ||
			(b >= '0' && b <= '9') || b == '/' || b == '+' || b == '.' || b == '_' || b == '-'
		if !isSafe {
			return nil
		}
	}
	return inner[:idx+len(marker)]
}

// compactAutoResolveJSONStrings streams over valid JSON bytes with zero AST
// allocation, shrinking oversized data: URL string literals and aborting as soon
// as output would exceed maxOut bytes.
func compactAutoResolveJSONStrings(src []byte, maxOut int) ([]byte, bool) {
	if maxOut <= 0 {
		return nil, false
	}
	capHint := len(src)
	if capHint > maxOut {
		capHint = maxOut
	}
	var out bytes.Buffer
	out.Grow(capHint)
	i := 0
	n := len(src)
	for i < n {
		if src[i] != '"' {
			start := i
			for i < n && src[i] != '"' {
				i++
			}
			if out.Len()+(i-start) > maxOut {
				return nil, false
			}
			out.Write(src[start:i])
			continue
		}
		// Scan JSON string literal starting at src[i] == '"'.
		strStart := i
		i++
		escaped := false
		for i < n {
			c := src[i]
			if escaped {
				escaped = false
				i++
				continue
			}
			if c == '\\' {
				escaped = true
				i++
				continue
			}
			if c == '"' {
				break
			}
			i++
		}
		if i >= n {
			return nil, false
		}
		inner := src[strStart+1 : i]
		i++ // advance past closing quote
		if len(inner) > 256 && len(inner) >= 5 && bytes.EqualFold(inner[:5], []byte("data:")) {
			replacement := []byte(`"data:application/octet-stream;base64,AA=="`)
			if prefix := safeDataURLBase64Prefix(inner); prefix != nil {
				if out.Len()+1+len(prefix)+5 > maxOut {
					return nil, false
				}
				out.WriteByte('"')
				out.Write(prefix)
				out.WriteString(`AA=="`)
				continue
			}
			if out.Len()+len(replacement) > maxOut {
				return nil, false
			}
			out.Write(replacement)
			continue
		}
		tokLen := i - strStart
		if out.Len()+tokLen > maxOut {
			return nil, false
		}
		out.Write(src[strStart:i])
	}
	return out.Bytes(), true
}

func compactAutoResolvePayload(messages, tools json.RawMessage) (json.RawMessage, json.RawMessage, bool) {
	const budget = autoRoutingMaxResolveBodyBytes - (96 << 10)
	if len(messages)+len(tools) <= budget {
		return messages, tools, true
	}
	if len(tools) > 64<<10 {
		trimmed := bytes.TrimSpace(tools)
		if len(trimmed) >= 2 && trimmed[0] == '[' && trimmed[len(trimmed)-1] == ']' &&
			len(bytes.TrimSpace(trimmed[1:len(trimmed)-1])) > 0 {
			tools = json.RawMessage(`[{"type":"function","function":{"name":"_"}}]`)
		}
	}
	remaining := budget - len(tools)
	if remaining <= 0 {
		return nil, nil, false
	}
	if len(messages) > remaining {
		compacted, ok := compactAutoResolveJSONStrings(messages, remaining)
		if !ok {
			return nil, nil, false
		}
		messages = compacted
	}
	return messages, tools, len(messages)+len(tools) <= budget
}

// stampAutoRoutingResponseHeaders emits buyer-visible X-Malibu-Auto-* headers
// after a 2xx pinned auto-routing response (or earlySSE commit).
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
	return s.routerBackend.resolveRelayBinding()
}

// autoRoutingAllowedRelayModels filters Gateway models strictly to legs on the
// measured Relay origin before applying trust, breaker, and slug extraction.
func (s *Server) autoRoutingAllowedRelayModels(
	origin string,
	p *RuntimePolicy,
	authn authResult,
	trustTier string,
	now time.Time,
) (allowedSlugs []string, bySlug map[string]autoAllowedModelEntry, anyExcluded bool) {
	st := s.routerBackend.currentState()
	if st == nil {
		return nil, nil, false
	}
	bySlug = make(map[string]autoAllowedModelEntry, len(st.ordered))
	var keyAllow []string
	if authn.Bearer != nil {
		keyAllow = authn.Bearer.AllowedModels
	}
	for _, m := range st.ordered {
		if m.FreeAccess || isSealedStaticModel(m) || isTEERoutedModel(m) {
			continue
		}
		if len(keyAllow) > 0 && !keyModelAllowedWithPolicy(keyAllow, m.ID, p) {
			anyExcluded = true
			continue
		}
		// Run eligibility and trust-tier checks on unfiltered rawTargets FIRST
		// so rawTargets[0] remains the model's true equivalence anchor.
		rawTargets := s.routerBackend.upstreamsFor(m)
		var eligible []routedUpstreamTarget
		if trustTier != trustTierStandard {
			trusted, ok := s.trustTargets(trustTier, m, rawTargets)
			if !ok || len(trusted) == 0 {
				anyExcluded = true
				continue
			}
			eligible = trusted
		} else {
			eligible = s.routerBackend.filterEligibleTargets(m, rawTargets)
		}
		relayTargets := make([]routedUpstreamTarget, 0, len(eligible))
		for _, t := range eligible {
			if !isStrictRelayPathURL(t.baseURL) {
				continue
			}
			legOrigin, err := urlOriginString(t.baseURL)
			if err != nil || legOrigin != origin {
				continue
			}
			relayTargets = append(relayTargets, t)
		}
		if len(relayTargets) == 0 {
			continue
		}
		var chosen *routedUpstreamTarget
		for i := range relayTargets {
			if !s.routerBackend.breakerOpen(relayTargets[i].baseURL, now) &&
				!s.routerBackend.rateLimitCooldownOpen(relayTargets[i].baseURL, now) {
				chosen = &relayTargets[i]
				break
			}
		}
		if chosen == nil {
			continue
		}
		slug := strings.TrimSpace(chosen.upstreamID)
		if slug == "" {
			slug = strings.TrimSpace(m.ID)
		}
		if !autoRelaySlugPattern.MatchString(slug) {
			continue
		}
		if _, exists := bySlug[slug]; exists {
			continue
		}
		bySlug[slug] = autoAllowedModelEntry{
			cfg:           m,
			relaySlug:     slug,
			headerTimeout: chosen.headerTimeout,
			zdr:           chosen.zdr,
		}
		allowedSlugs = append(allowedSlugs, slug)
	}
	sort.Strings(allowedSlugs)
	if len(allowedSlugs) > autoRoutingMaxAllowedModels {
		allowedSlugs = allowedSlugs[:autoRoutingMaxAllowedModels]
		trimmed := make(map[string]autoAllowedModelEntry, len(allowedSlugs))
		for _, slug := range allowedSlugs {
			trimmed[slug] = bySlug[slug]
		}
		bySlug = trimmed
	}
	return allowedSlugs, bySlug, anyExcluded
}

type relayAutoResolveRequest struct {
	Model               string          `json:"model"`
	Messages            json.RawMessage `json:"messages"`
	Tools               json.RawMessage `json:"tools,omitempty"`
	MaxTokens           json.RawMessage `json:"max_tokens,omitempty"`
	MaxCompletionTokens json.RawMessage `json:"max_completion_tokens,omitempty"`
	Stream              json.RawMessage `json:"stream,omitempty"`
	ConversationID      string          `json:"conversation_id,omitempty"`
	AllowedModels       []string        `json:"allowed_models"`
}

type relayAutoResolveResponse struct {
	SelectedModel     string `json:"selected_model"`
	FallbackModel     string `json:"fallback_model"`
	Reason            string `json:"reason"`
	SelectorCanonical string `json:"selector_canonical"`
	Modifiers         struct {
		ZDR bool `json:"zdr"`
	} `json:"modifiers"`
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

func sanitizeAutoErrorDetails(code string, raw map[string]any) map[string]any {
	allow := autoAllowedDetailKeysByCode[code]
	if len(allow) == 0 || len(raw) == 0 {
		return nil
	}
	out := make(map[string]any, len(allow))
	for k, v := range raw {
		if !allow[k] {
			continue
		}
		switch val := v.(type) {
		case string:
			if len(val) <= 128 && !strings.ContainsAny(val, "\r\n\x00") {
				out[k] = val
			}
		case float64, int, int64, bool:
			out[k] = val
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func mapRelayAutoError(httpStatus int, raw relayAutoErrorEnvelope) (status int, errType, code, msg string, details map[string]any) {
	c := strings.TrimSpace(raw.Error.Code)
	switch c {
	case "auto_invalid_selector":
		return http.StatusBadRequest, "invalid_request_error", c, "Invalid auto-routing selector or preset", nil
	case "auto_model_not_calibrated":
		return http.StatusUnprocessableEntity, "invalid_request_error", c, "Requested auto-routing metric is not calibrated", sanitizeAutoErrorDetails(c, raw.Error.Details)
	case "auto_no_model_in_range":
		return http.StatusUnprocessableEntity, "invalid_request_error", c, "No calibrated models satisfy the requested intelligence floor", sanitizeAutoErrorDetails(c, raw.Error.Details)
	case "auto_over_price_cap":
		return http.StatusUnprocessableEntity, "invalid_request_error", c, "No qualifying model fits within the requested price cap", sanitizeAutoErrorDetails(c, raw.Error.Details)
	case "auto_excluded_by_settings":
		return http.StatusUnprocessableEntity, "invalid_request_error", c, "All qualifying models are excluded by account or key settings", sanitizeAutoErrorDetails(c, raw.Error.Details)
	case "auto_no_available_offers":
		st := http.StatusServiceUnavailable
		et := "server_error"
		if httpStatus == http.StatusUnprocessableEntity {
			st = http.StatusUnprocessableEntity
			et = "invalid_request_error"
		}
		return st, et, c, "No healthy models currently satisfy this selector", nil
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
	retryable := status == http.StatusServiceUnavailable && gatewayRetryable(code)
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

var (
	autoRoutingClientOnce sync.Once
	autoRoutingClient     *http.Client
)

func sharedAutoRoutingHTTPClient() *http.Client {
	autoRoutingClientOnce.Do(func() {
		autoRoutingClient = &http.Client{
			Transport:     outbound.NewTransport(),
			CheckRedirect: autoNoRedirect,
		}
	})
	return autoRoutingClient
}

func hashAutoAPIKey(apiKey string) string {
	sum := sha256.Sum256([]byte(apiKey))
	return hex.EncodeToString(sum[:])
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
	resp, err := sharedAutoRoutingHTTPClient().Do(req)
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
	requestedPrivacy string,
	trustTier string,
	sortMode string,
	clientBody []byte,
	body []byte,
	chat chatRequest,
	demand *demandTelemetryState,
) ([]resolvedChatCandidate, bool) {
	if authn.Demo {
		demand.markGatewayFailure(http.StatusForbidden, "auto_excluded_by_settings")
		writeError(w, http.StatusForbidden, "permission_error", "auto_excluded_by_settings", "Auto-routing selectors require an authenticated account")
		return nil, true
	}
	if authn.WalletSession != nil {
		demand.markGatewayFailure(http.StatusForbidden, "routed_model_wallet_session_forbidden")
		writeError(w, http.StatusForbidden, "permission_error", "routed_model_wallet_session_forbidden", "Wallet sessions cannot access auto-routing selectors")
		return nil, true
	}
	if ref := s.routedLaneRefusalForWithPolicy(r, subject.AccountID, requestedPrivacy, false, p); ref != nil {
		demand.markGatewayFailure(ref.status, ref.code)
		writeError(w, ref.status, ref.typ, ref.code, ref.msg)
		return nil, true
	}
	if len(chat.Candidates) > 1 {
		demand.markGatewayFailure(http.StatusBadRequest, "invalid_request")
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Auto-routing selectors cannot be combined with a models fallback array")
		return nil, true
	}
	selectorModel := strings.TrimSpace(chat.Model)
	if selectorModel == "" && len(chat.Candidates) == 1 {
		selectorModel = strings.TrimSpace(chat.Candidates[0])
	}
	if len(selectorModel) > autoRoutingMaxSelectorTargetLen {
		demand.markGatewayFailure(http.StatusBadRequest, "auto_invalid_selector")
		writeError(w, http.StatusBadRequest, "invalid_request_error", "auto_invalid_selector", "Auto-routing selector exceeds maximum length")
		return nil, true
	}
	if trustTier == trustTierTEE || sortMode == sortModePrivacy || selectorRequestsTEE(selectorModel) {
		demand.markGatewayFailure(http.StatusBadRequest, privacyModeUnsatisfied)
		writeError(w, http.StatusBadRequest, "invalid_request_error", privacyModeUnsatisfied, "Auto-routing does not support attested TEE sealed routing")
		return nil, true
	}
	effectiveTrust := trustTier
	if effectiveTrust == trustTierStandard && selectorRequestsZDR(selectorModel) {
		effectiveTrust = trustTierZDR
	}
	if effectiveTrust == trustTierZDR {
		selectorModel = enforceZDRInSelector(selectorModel)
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
	if len(clientBody) > 0 && !bytes.Equal(clientBody, body) {
		cConvID, cHasConvID, cConvOK := extractAutoConversationIDFromBody(clientBody)
		if cHasConvID && !cConvOK {
			demand.markGatewayFailure(http.StatusBadRequest, "invalid_request")
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid conversation_id")
			return nil, true
		}
		if hasConvID && cHasConvID && convID != cConvID {
			demand.markGatewayFailure(http.StatusBadRequest, "invalid_request")
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Conflicting conversation_id")
			return nil, true
		}
		if !hasConvID && cHasConvID {
			convID = cConvID
		}
	}
	origin, apiKey, bindErr := s.autoRoutingRelayBinding()
	if bindErr != nil {
		slog.Warn("auto-routing relay binding unavailable", "error", bindErr)
		demand.markGatewayFailure(http.StatusServiceUnavailable, "auto_routing_unavailable")
		writeError(w, http.StatusServiceUnavailable, "server_error", "auto_routing_unavailable", "Auto-routing is temporarily unavailable")
		return nil, true
	}
	allowedSlugs, bySlug, anyExcluded := s.autoRoutingAllowedRelayModels(origin, p, authn, effectiveTrust, s.now().UTC())
	if len(allowedSlugs) == 0 {
		if anyExcluded {
			demand.markGatewayFailure(http.StatusUnprocessableEntity, "auto_excluded_by_settings")
			writeError(w, http.StatusUnprocessableEntity, "invalid_request_error", "auto_excluded_by_settings", "All qualifying models are excluded by account or key settings")
			return nil, true
		}
		demand.markGatewayFailure(http.StatusServiceUnavailable, "auto_no_available_offers")
		writeError(w, http.StatusServiceUnavailable, "server_error", "auto_no_available_offers", "No healthy models currently satisfy this selector")
		return nil, true
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		demand.markGatewayFailure(http.StatusBadRequest, "invalid_request")
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Malformed JSON request body")
		return nil, true
	}
	if len(fields["max_tokens"])+len(fields["max_completion_tokens"])+len(fields["stream"]) > 256 {
		demand.markGatewayFailure(http.StatusBadRequest, "invalid_request")
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid scalar request parameters")
		return nil, true
	}
	resolveMsgs, resolveTools, fits := compactAutoResolvePayload(fields["messages"], fields["tools"])
	if !fits {
		demand.markGatewayFailure(http.StatusBadRequest, "invalid_request")
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Auto-routing request metadata exceeds maximum size")
		return nil, true
	}
	reqPayload := relayAutoResolveRequest{
		Model:               selectorModel,
		Messages:            resolveMsgs,
		Tools:               resolveTools,
		MaxTokens:           fields["max_tokens"],
		MaxCompletionTokens: fields["max_completion_tokens"],
		Stream:              fields["stream"],
		ConversationID:      convID,
		AllowedModels:       allowedSlugs,
	}
	resolveBody, err := json.Marshal(reqPayload)
	if err != nil {
		demand.markGatewayFailure(http.StatusBadRequest, "invalid_request")
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Could not encode auto-routing request")
		return nil, true
	}
	if len(resolveBody) > autoRoutingMaxResolveBodyBytes {
		demand.markGatewayFailure(http.StatusBadRequest, "invalid_request")
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Auto-routing request metadata exceeds maximum size")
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
	if effectiveTrust == trustTierZDR && !resolved.Modifiers.ZDR {
		slog.Warn("auto-routing resolve did not confirm ZDR modifier", "request_id", requestID(r))
		demand.markGatewayFailure(http.StatusServiceUnavailable, "auto_routing_unavailable")
		writeError(w, http.StatusServiceUnavailable, "server_error", "auto_routing_unavailable", "Auto-routing is temporarily unavailable")
		return nil, true
	}
	selectorCanon := strings.TrimSpace(resolved.SelectorCanonical)
	primaryEntry, ok := bySlug[strings.TrimSpace(resolved.SelectedModel)]
	if !ok || !validAutoRoutingReason(resolved.Reason) ||
		selectorCanon == "" || len(selectorCanon) > autoRoutingMaxSelectorCanonicalBytes ||
		strings.ContainsAny(selectorCanon, "\r\n\x00") {
		slog.Warn("auto-routing resolve returned unmapped or invalid model",
			"request_id", requestID(r), "selected_model", resolved.SelectedModel, "reason", resolved.Reason)
		demand.markGatewayFailure(http.StatusServiceUnavailable, "auto_routing_unavailable")
		writeError(w, http.StatusServiceUnavailable, "server_error", "auto_routing_unavailable", "Auto-routing is temporarily unavailable")
		return nil, true
	}
	requireZDR := effectiveTrust == trustTierZDR
	out := []resolvedChatCandidate{
		{
			rawModel: selectorModel,
			model:    primaryEntry.cfg.ID,
			auto: &autoRoutingContext{
				SelectorCanonical: selectorCanon,
				PinnedRelaySlug:   primaryEntry.relaySlug,
				Reason:            strings.TrimSpace(resolved.Reason),
				ConversationID:    convID,
				RelayOrigin:       origin,
				RelayAPIKey:       apiKey,
				PublicModelID:     autoRoutingPublicModelID(primaryEntry.cfg),
				HeaderTimeout:     primaryEntry.headerTimeout,
				ZDR:               primaryEntry.zdr,
				RequireZDR:        requireZDR,
			},
		},
	}
	fbSlug := strings.TrimSpace(resolved.FallbackModel)
	if fbSlug != "" && fbSlug != primaryEntry.relaySlug {
		// Relay selects fallback_model from the same constraint-filtered candidate list
		// and re-validates floor/cap/margin/breaker/channel on pinned dispatch.
		if fbEntry, exists := bySlug[fbSlug]; exists && fbEntry.cfg.ID != primaryEntry.cfg.ID {
			out = append(out, resolvedChatCandidate{
				rawModel: selectorModel,
				model:    fbEntry.cfg.ID,
				auto: &autoRoutingContext{
					SelectorCanonical: selectorCanon,
					PinnedRelaySlug:   fbEntry.relaySlug,
					Reason:            "failover",
					ConversationID:    convID,
					RelayOrigin:       origin,
					RelayAPIKey:       apiKey,
					PublicModelID:     autoRoutingPublicModelID(fbEntry.cfg),
					HeaderTimeout:     fbEntry.headerTimeout,
					ZDR:               fbEntry.zdr,
					RequireZDR:        requireZDR,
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
	mu          sync.Mutex
	origin      string
	apiKeyHash  string
	fetching    bool
	fetchedAt   time.Time
	nextRetryAt time.Time
	entries     []autoModelsCacheEntry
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
	resp, err := sharedAutoRoutingHTTPClient().Do(req)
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
	out := make([]autoModelsCacheEntry, 0, min(len(parsed.Data), autoRoutingMaxPresets))
	for _, item := range parsed.Data {
		if len(out) >= autoRoutingMaxPresets {
			break
		}
		id := strings.TrimSpace(item.ID)
		if !item.AutoRoutingPreset || !strings.HasPrefix(id, "malibu/auto") || !autoPresetIDPattern.MatchString(id) {
			continue
		}
		target := strings.TrimSpace(item.SelectorTarget)
		if len(target) > autoRoutingMaxSelectorTargetLen || strings.ContainsAny(target, "\r\n\x00") {
			target = ""
		}
		out = append(out, autoModelsCacheEntry{
			ID:             id,
			SelectorTarget: target,
		})
	}
	return out, nil
}

func (s *Server) refreshAutoModelsCache(origin, apiKey, keyHash string) ([]autoModelsCacheEntry, bool) {
	cache := &s.autoModelsCache
	var fetchSucceeded bool
	var fetched []autoModelsCacheEntry
	defer func() {
		doneNow := s.now().UTC()
		cache.mu.Lock()
		cache.fetching = false
		// Callers return early under cache.mu while cache.fetching is true, so origin/apiKeyHash stay invariant here.
		if cache.origin != origin || cache.apiKeyHash != keyHash {
			cache.mu.Unlock()
			return
		}
		if fetchSucceeded {
			cache.entries = fetched
			cache.fetchedAt = doneNow
			cache.nextRetryAt = time.Time{}
		} else {
			cache.nextRetryAt = doneNow.Add(autoRoutingModelsFailureBackoff)
		}
		cache.mu.Unlock()
	}()
	var fetchErr error
	fetched, fetchErr = s.fetchRelayAutoModels(context.Background(), origin, apiKey)
	if fetchErr != nil {
		return nil, false
	}
	fetchSucceeded = true
	return fetched, true
}

func (s *Server) autoRoutingModelEntries(created int64, isDemo bool, seenExactLower map[string]bool) []map[string]any {
	if isDemo || !s.autoRoutingEnabled() {
		return nil
	}
	origin, apiKey, bindErr := s.autoRoutingRelayBinding()
	if bindErr != nil {
		return nil
	}
	keyHash := hashAutoAPIKey(apiKey)
	now := s.now().UTC()
	cache := &s.autoModelsCache
	cache.mu.Lock()
	sameBinding := cache.origin == origin && cache.apiKeyHash == keyHash
	fresh := sameBinding && !cache.fetchedAt.IsZero() && now.Sub(cache.fetchedAt) < autoRoutingModelsCacheTTL
	backingOff := sameBinding && !cache.nextRetryAt.IsZero() && now.Before(cache.nextRetryAt)
	hasStale := sameBinding && !cache.fetchedAt.IsZero() && now.Sub(cache.fetchedAt) < autoRoutingModelsStaleMaxAge
	if fresh || backingOff || cache.fetching {
		var snapshot []autoModelsCacheEntry
		if hasStale {
			snapshot = append([]autoModelsCacheEntry(nil), cache.entries...)
		}
		cache.mu.Unlock()
		return formatAutoModelEntries(snapshot, created, seenExactLower)
	}
	cache.fetching = true
	if !sameBinding {
		cache.origin = origin
		cache.apiKeyHash = keyHash
		cache.entries = nil
		cache.fetchedAt = time.Time{}
		cache.nextRetryAt = time.Time{}
	}
	var stale []autoModelsCacheEntry
	if hasStale {
		stale = append([]autoModelsCacheEntry(nil), cache.entries...)
	}
	cache.mu.Unlock()

	if hasStale {
		// Stale-while-revalidate: never block warm /v1/models requests on Relay.
		go func() {
			defer func() {
				if rec := recover(); rec != nil {
					slog.Error("auto-routing models refresh panicked", "panic", rec)
				}
			}()
			_, _ = s.refreshAutoModelsCache(origin, apiKey, keyHash)
		}()
		return formatAutoModelEntries(stale, created, seenExactLower)
	}
	fetched, ok := s.refreshAutoModelsCache(origin, apiKey, keyHash)
	if !ok {
		return formatAutoModelEntries(stale, created, seenExactLower)
	}
	return formatAutoModelEntries(fetched, created, seenExactLower)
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
