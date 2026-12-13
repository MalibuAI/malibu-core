package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const (
	malibuSortHeader  = "X-Malibu-Sort"
	maxFallbackModels = 5

	sortModeLatency    = "latency"
	sortModeThroughput = "throughput"
	sortModePrice      = "price"
	sortModePrivacy    = "privacy"
)

type malibuSortContextKey struct{}

func withMalibuSortMode(ctx context.Context, mode string) context.Context {
	if mode == "" {
		return ctx
	}
	return context.WithValue(ctx, malibuSortContextKey{}, mode)
}

func malibuSortModeFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(malibuSortContextKey{}).(string)
	return v
}

// parseMalibuSortHeader validates X-Malibu-Sort fail-closed.
// Absent header returns ("", "", ""). Duplicate, empty, or unknown values
// return a 400 error code and message.
func parseMalibuSortHeader(r *http.Request) (mode, errCode, errMsg string) {
	if r == nil {
		return "", "", ""
	}
	vals := r.Header.Values(malibuSortHeader)
	if len(vals) == 0 {
		return "", "", ""
	}
	if len(vals) > 1 {
		return "", "invalid_sort_header", "X-Malibu-Sort must be provided at most once"
	}
	v := strings.ToLower(strings.TrimSpace(vals[0]))
	switch v {
	case sortModeLatency, sortModeThroughput, sortModePrice, sortModePrivacy:
		return v, "", ""
	default:
		return "", "invalid_sort_header", "X-Malibu-Sort must be one of: latency, throughput, price, privacy"
	}
}

// normalizeCandidateModelID normalizes a buyer-supplied model ID through
// PublicModelIDFor and NormalizeModelKey for deduplication and gating, while
// preserving the trimmed buyer-supplied ID for dispatch and response echo.
func normalizeCandidateModelID(raw string) (canonical, dedupeKey string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", ""
	}
	if config.IsPoolModelID(trimmed) {
		return trimmed, strings.ToLower(trimmed)
	}
	norm := config.NormalizeModelKey(trimmed)
	if norm == "" {
		if pub := config.PublicModelIDFor(trimmed); pub != "" {
			norm = strings.ToLower(pub)
		} else {
			norm = strings.ToLower(trimmed)
		}
	}
	return trimmed, norm
}

// extractChatModelCandidates parses an optional OpenRouter-compatible `models`
// array alongside `model`, validates bounds (1..5 entries) and types
// fail-closed, normalizes each entry through PublicModelIDFor/NormalizeModelKey,
// and deduplicates while preserving buyer preference order.
func extractChatModelCandidates(rawModels json.RawMessage, primaryModel string) ([]string, error) {
	hasModelsField := len(rawModels) > 0
	var parsedModels []string
	if hasModelsField {
		trimmed := bytes.TrimSpace(rawModels)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || trimmed[0] != '[' {
			return nil, errors.New("models must be a non-empty array of model IDs")
		}
		var rawItems []json.RawMessage
		if err := json.Unmarshal(trimmed, &rawItems); err != nil {
			return nil, errors.New("models must be an array of model IDs")
		}
		if len(rawItems) == 0 {
			return nil, errors.New("models must not be empty")
		}
		if len(rawItems) > maxFallbackModels {
			return nil, errors.New("models must contain at most 5 candidates")
		}
		parsedModels = make([]string, 0, len(rawItems))
		for _, item := range rawItems {
			var s string
			if err := json.Unmarshal(item, &s); err != nil {
				return nil, errors.New("models entries must be strings")
			}
			s = strings.TrimSpace(s)
			if s == "" {
				return nil, errors.New("models entries must be non-empty strings")
			}
			parsedModels = append(parsedModels, s)
		}
	}

	rawList := make([]string, 0, 1+len(parsedModels))
	if trimmedPrimary := strings.TrimSpace(primaryModel); trimmedPrimary != "" {
		rawList = append(rawList, trimmedPrimary)
	}
	rawList = append(rawList, parsedModels...)
	if len(rawList) == 0 {
		return nil, errors.New("model is required")
	}

	out := make([]string, 0, len(rawList))
	seen := make(map[string]struct{}, len(rawList))
	for _, raw := range rawList {
		canon, dedupeKey := normalizeCandidateModelID(raw)
		if canon == "" {
			continue
		}
		if _, dup := seen[dedupeKey]; dup {
			continue
		}
		seen[dedupeKey] = struct{}{}
		out = append(out, canon)
	}
	if len(out) == 0 {
		return nil, errors.New("model is required")
	}
	if len(out) > maxModelCandidates {
		return nil, errors.New("model and models together must name at most 5 distinct candidates")
	}
	return out, nil
}

// maxModelCandidates caps the distinct candidates of one request (`model`
// plus `models`), bounding fan-out to five dispatch attempts.
const maxModelCandidates = 5

// rewriteBodyForCandidateModel rewrites the JSON request body to target a
// single candidate model and removes any `models` fallback array so upstream
// coordinator/provider validation sees a standard single-model request.
func rewriteBodyForCandidateModel(body []byte, candidateModel string) ([]byte, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return nil, err
	}
	encodedModel, err := json.Marshal(candidateModel)
	if err != nil {
		return nil, err
	}
	obj["model"] = encodedModel
	delete(obj, "models")
	return json.Marshal(obj)
}

func (s *Server) isAttestedTEERoute(model string) bool {
	if s == nil || s.routerBackend == nil {
		return false
	}
	if !s.cfg.Features.EHBP.Enabled {
		return false
	}
	modelCfg, ok := s.routerBackend.matchModel(model)
	return ok && isTEERoutedModel(modelCfg)
}

// privacyTargets keeps only the upstream legs served by the model's TEE
// route (same scheme and host as its EHBP upstream). Under
// X-Malibu-Sort: privacy a plaintext prompt must never reach another leg,
// including verified-equivalent failover legs.
func privacyTargets(modelCfg config.RouterBackendModelConfig, targets []routedUpstreamTarget) []routedUpstreamTarget {
	if !isTEERoutedModel(modelCfg) {
		return nil
	}
	teeURL, err := url.Parse(strings.TrimSpace(modelCfg.EHBPUpstreamURL))
	if err != nil || teeURL.Host == "" {
		return nil
	}
	out := make([]routedUpstreamTarget, 0, len(targets))
	for _, t := range targets {
		u, err := url.Parse(t.baseURL)
		if err != nil {
			continue
		}
		if strings.EqualFold(u.Scheme, teeURL.Scheme) && strings.EqualFold(u.Host, teeURL.Host) {
			out = append(out, t)
		}
	}
	return out
}

func (s *Server) filterPrivacyCandidates(candidates []string) []string {
	if len(candidates) == 0 {
		return nil
	}
	filtered := make([]string, 0, len(candidates))
	for _, cand := range candidates {
		if s.isAttestedTEERoute(cand) {
			filtered = append(filtered, cand)
		}
	}
	return filtered
}

func (s *Server) sortCandidateModels(ctx context.Context, candidates []string, sortMode string) []string {
	if len(candidates) <= 1 || sortMode == "" || sortMode == sortModePrivacy {
		return candidates
	}
	type rankedCandidate struct {
		model string
		score float64
		idx   int
	}
	var rateCache *publicRateCardDerivedCache
	if sortMode == sortModePrice {
		if rc, ok := s.loadPublicRateCardCacheForDiscovery(ctx); ok {
			rateCache = rc
		}
	}
	ranked := make([]rankedCandidate, len(candidates))
	for i, cand := range candidates {
		score := 0.0
		switch sortMode {
		case sortModePrice:
			score = s.candidateModelPriceRank(rateCache, cand)
		case sortModeLatency:
			score = s.candidateModelLatencyRank(cand)
		case sortModeThroughput:
			score = s.candidateModelThroughputRank(cand)
		}
		ranked[i] = rankedCandidate{model: cand, score: score, idx: i}
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if sortMode == sortModeThroughput {
			if math.Abs(ranked[i].score-ranked[j].score) > 1e-9 {
				return ranked[i].score > ranked[j].score
			}
			return ranked[i].idx < ranked[j].idx
		}
		// price and latency: lower is better; +Inf sorts last.
		if ranked[i].score != ranked[j].score {
			return ranked[i].score < ranked[j].score
		}
		return ranked[i].idx < ranked[j].idx
	})
	out := make([]string, len(ranked))
	for i, r := range ranked {
		out[i] = r.model
	}
	return out
}

func (s *Server) candidateModelPriceRank(rateCache *publicRateCardDerivedCache, model string) float64 {
	norm := config.NormalizeModelKey(model)
	if strings.HasSuffix(strings.ToLower(strings.TrimSpace(model)), "-free") || strings.HasSuffix(norm, "-free") {
		return 0
	}
	if s == nil || rateCache == nil {
		return math.Inf(1)
	}
	_, rawRow, ok := s.lookupPublicRateCardRowCached(rateCache, model)
	if !ok {
		return math.Inf(1)
	}
	var row struct {
		PromptRatePerMtok     float64 `json:"prompt_rate_per_mtok"`
		CompletionRatePerMtok float64 `json:"completion_rate_per_mtok"`
		GlobalMultiplierPPM   float64 `json:"global_multiplier_ppm"`
	}
	if err := json.Unmarshal(rawRow, &row); err != nil {
		return math.Inf(1)
	}
	mult := 1.0
	if row.GlobalMultiplierPPM > 0 {
		mult = row.GlobalMultiplierPPM / 1_000_000.0
	}
	return (row.PromptRatePerMtok + row.CompletionRatePerMtok) * mult
}

func (s *Server) candidateModelLatencyRank(model string) float64 {
	if s != nil && s.routerBackend != nil {
		if lat, ok := s.routerBackend.modelLatencyMs(model); ok {
			return lat
		}
	}
	return math.Inf(1)
}

func (s *Server) candidateModelThroughputRank(model string) float64 {
	if s != nil && s.routerBackend != nil {
		if tps, ok := s.routerBackend.modelThroughputTPS(model); ok {
			return tps
		}
	}
	if tps, ok := expectedDecodeTokensPerSecond(model); ok && tps > 0 {
		return tps
	}
	return -1
}

// fallbackAttemptWriter intercepts a single candidate's HTTP response during
// `models: [...]` fallback execution. It commits directly to dst as soon as a
// 2xx status or response body is written (preventing any fallback once
// streaming or response bytes have begun), and buffers non-2xx pre-stream
// error responses so retryable failures can fall back cleanly.
// fallbackAttemptLedger records what one `models` candidate attempt did to
// billing. The next candidate may run only if this attempt provably left the
// buyer uncharged: it never entered the coordinator lane (whose settlement
// finality the gateway cannot unwind), and any routed hold it opened was
// closed at zero tokens without use_bound.
type fallbackAttemptLedger struct {
	mu                 sync.Mutex
	coordinatorLane    bool
	billed             bool
	freeQuotaExhausted bool
}

type fallbackAttemptLedgerKey struct{}

func withFallbackAttemptLedger(ctx context.Context) (context.Context, *fallbackAttemptLedger) {
	l := &fallbackAttemptLedger{}
	return context.WithValue(ctx, fallbackAttemptLedgerKey{}, l), l
}

func fallbackAttemptLedgerFrom(r *http.Request) *fallbackAttemptLedger {
	if r == nil {
		return nil
	}
	l, _ := r.Context().Value(fallbackAttemptLedgerKey{}).(*fallbackAttemptLedger)
	return l
}

// markFallbackCoordinatorLane records that the attempt reserved quota for
// the coordinator lane.
func markFallbackCoordinatorLane(r *http.Request) {
	if l := fallbackAttemptLedgerFrom(r); l != nil {
		l.mu.Lock()
		l.coordinatorLane = true
		l.mu.Unlock()
	}
}

// markFallbackBilled records a non-zero, bound, or unconfirmed settlement.
func markFallbackBilled(r *http.Request) {
	if l := fallbackAttemptLedgerFrom(r); l != nil {
		l.mu.Lock()
		l.billed = true
		l.mu.Unlock()
	}
}

// markFallbackFreeQuotaExhausted records that a free-tier daily quota refusal
// happened before any quota reservation or coordinator dispatch (proven
// uncharged), permitting fallback to a subsequent paid candidate in models.
func markFallbackFreeQuotaExhausted(r *http.Request) {
	if l := fallbackAttemptLedgerFrom(r); l != nil {
		l.mu.Lock()
		l.freeQuotaExhausted = true
		l.mu.Unlock()
	}
}

func (l *fallbackAttemptLedger) provenUncharged() bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return !l.coordinatorLane && !l.billed
}

func (l *fallbackAttemptLedger) canFallbackOnFreeQuotaExhausted() bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return !l.coordinatorLane && !l.billed && l.freeQuotaExhausted
}

// fallbackBufferedBodyCap bounds the buffered body of a non-final attempt.
const fallbackBufferedBodyCap = 64 << 10

type fallbackAttemptWriter struct {
	dst       http.ResponseWriter
	header    http.Header
	status    int
	committed bool
	buf       bytes.Buffer
}

func newFallbackAttemptWriter(dst http.ResponseWriter) *fallbackAttemptWriter {
	return &fallbackAttemptWriter{
		dst:    dst,
		header: make(http.Header),
	}
}

func (w *fallbackAttemptWriter) Header() http.Header {
	if w.committed {
		return w.dst.Header()
	}
	return w.header
}

func (w *fallbackAttemptWriter) WriteHeader(code int) {
	if w.committed {
		return
	}
	w.status = code
	if code >= 200 && code < 300 {
		w.commit(code)
	}
}

func (w *fallbackAttemptWriter) Write(p []byte) (int, error) {
	if w.committed {
		return w.dst.Write(p)
	}
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.status >= 200 && w.status < 300 {
		w.commit(w.status)
		return w.dst.Write(p)
	}
	if room := fallbackBufferedBodyCap - w.buf.Len(); room > 0 {
		if len(p) > room {
			w.buf.Write(p[:room])
		} else {
			w.buf.Write(p)
		}
	}
	return len(p), nil
}

func (w *fallbackAttemptWriter) Flush() {
	if w.committed {
		if fl, ok := w.dst.(http.Flusher); ok {
			fl.Flush()
		}
	}
}

func (w *fallbackAttemptWriter) commit(code int) {
	if w.committed {
		return
	}
	w.committed = true
	w.copyHeadersToDst()
	w.dst.WriteHeader(code)
}

// copyHeadersToDst copies the attempt's headers onto the real response. Vary
// is merged so the middleware's auth-mode Vary values survive.
func (w *fallbackAttemptWriter) copyHeadersToDst() {
	dstH := w.dst.Header()
	for k, vals := range w.header {
		if k == "Vary" {
			dstH[k] = append(dstH[k], vals...)
			continue
		}
		dstH[k] = append([]string(nil), vals...)
	}
}

func (w *fallbackAttemptWriter) flushBufferedToDst() {
	if w.committed {
		return
	}
	code := w.status
	if code == 0 {
		code = http.StatusInternalServerError
	}
	w.committed = true
	w.copyHeadersToDst()
	w.dst.WriteHeader(code)
	if w.buf.Len() > 0 {
		_, _ = w.dst.Write(w.buf.Bytes())
	}
}

func (w *fallbackAttemptWriter) errorCode() string {
	if w.buf.Len() == 0 {
		return ""
	}
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.buf.Bytes(), &env); err == nil {
		return env.Error.Code
	}
	return ""
}

// shouldRetryPreStreamFallback reports whether a buffered non-2xx pre-stream
// failure should fall back to the next candidate in `models: [...]`.
func (w *fallbackAttemptWriter) shouldRetryPreStreamFallback(ctx, upCtx context.Context, ledger *fallbackAttemptLedger) bool {
	if w.committed || (ctx != nil && ctx.Err() != nil) || (upCtx != nil && upCtx.Err() != nil) {
		return false
	}
	// Money first: fall back only when this attempt provably charged nothing.
	if !ledger.provenUncharged() {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(w.header.Get("X-Should-Retry")), "false") {
		return false
	}
	if w.status == 0 {
		return true
	}
	code := w.errorCode()
	if code == "quota_exhausted" {
		return ledger.canFallbackOnFreeQuotaExhausted()
	}
	switch code {
	case "allowance_exhausted", "duplicate_request_id", "wallet_session_storage_conflict",
		"wallet_session_admission_failed", "wallet_session_rate_limited",
		"invalid_request", "invalid_request_body", "invalid_sort_header", "invalid_trust_header", "zdr_stateful_unsupported", "enclave_cache_route_unsupported",
		"n_must_be_1", "unsupported_sampling_parameter", "invalid_conversation_tag",
		"settlement_failed", "privacy_mode_unsatisfied", "tool_calls_dropped", "routed_billing_unavailable",
		"quota_reservation_failed", "request_timeout", "provider_timeout":
		return false
	}
	if w.status == http.StatusTooManyRequests || w.status >= http.StatusInternalServerError {
		return true
	}
	switch code {
	case "routed_model_demo_forbidden", "routed_model_wallet_session_forbidden",
		"video_input_requires_paid_account",
		"routed_backend_unavailable", "routed_backend_busy", "no_provider_available":
		return true
	}
	return false
}
