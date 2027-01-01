package router

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const (
	coordModelsReasoningTTL          = 15 * time.Second
	coordModelsReasoningRetryBackoff = 5 * time.Second
)

type resolvedChatCandidate struct {
	rawModel    string
	model       string
	aliasEffort string
	auto        *autoRoutingContext
}

func (s *Server) recordCoordinatorReasoningFromModelsBody(body map[string]any, capturedAt time.Time) {
	if s == nil || body == nil {
		return
	}
	data, _ := body["data"].([]any)
	known := make(map[string]bool, len(data)*2)
	effortsByKey := make(map[string][]string, len(data)*2)
	visionByKey := make(map[string]bool, len(data)*2)

	addKnown := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || config.IsPoolModelID(trimmed) {
			return
		}
		known[strings.ToLower(trimmed)] = true
		if norm := config.NormalizeModelKey(trimmed); norm != "" && !config.IsPoolModelID(norm) {
			known[norm] = true
		}
	}
	addExact := func(raw string, efforts []string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || config.IsPoolModelID(trimmed) {
			return
		}
		lower := strings.ToLower(trimmed)
		if _, exists := effortsByKey[lower]; !exists {
			effortsByKey[lower] = efforts
		}
	}
	addNorm := func(raw string, efforts []string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || config.IsPoolModelID(trimmed) {
			return
		}
		if norm := config.NormalizeModelKey(trimmed); norm != "" && !config.IsPoolModelID(norm) {
			if _, exists := effortsByKey[norm]; !exists {
				effortsByKey[norm] = efforts
			}
		}
	}

	type parsedCoordEntry struct {
		id      string
		aliases []string
		efforts []string
		vision  bool
	}
	entries := make([]parsedCoordEntry, 0, len(data))
	for _, item := range data {
		entry, ok := item.(map[string]any)
		if !ok || entry == nil {
			continue
		}
		id, _ := entry["id"].(string)
		trimmedID := strings.TrimSpace(id)
		if trimmedID == "" || config.IsPoolModelID(trimmedID) {
			continue
		}
		addKnown(trimmedID)
		var aliases []string
		for _, a := range extractModelAliasStrings(entry["aliases"]) {
			addKnown(a)
			aliases = append(aliases, a)
		}
		var efforts []string
		vision := false
		if caps, _ := entry["capabilities"].(map[string]any); caps != nil {
			if v, ok := caps["vision"].(bool); ok {
				vision = v
			}
			if reasoning, _ := caps["reasoning"].(bool); reasoning {
				efforts = extractStringSliceNormalized(caps["supported_reasoning_efforts"])
				if len(efforts) == 0 {
					efforts = config.DefaultAdvertisedReasoningEfforts(trimmedID)
				}
			}
		}
		entries = append(entries, parsedCoordEntry{
			id:      trimmedID,
			aliases: aliases,
			efforts: efforts,
			vision:  vision,
		})
	}

	addVisionExact := func(raw string, vision bool) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || config.IsPoolModelID(trimmed) {
			return
		}
		lower := strings.ToLower(trimmed)
		if _, exists := visionByKey[lower]; !exists {
			visionByKey[lower] = vision
		}
	}
	addVisionNorm := func(raw string, vision bool) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || config.IsPoolModelID(trimmed) {
			return
		}
		if norm := config.NormalizeModelKey(trimmed); norm != "" && !config.IsPoolModelID(norm) {
			if _, exists := visionByKey[norm]; !exists {
				visionByKey[norm] = vision
			}
		}
	}

	// Pass 1: exact model IDs (including explicit non-reasoning models with nil efforts).
	for _, e := range entries {
		addExact(e.id, e.efforts)
		addVisionExact(e.id, e.vision)
	}
	// Pass 2: exact model aliases.
	for _, e := range entries {
		for _, a := range e.aliases {
			addExact(a, e.efforts)
			addVisionExact(a, e.vision)
		}
	}
	// Pass 3: NormalizeModelKey fallbacks only where no exact ID/alias claimed the key.
	for _, e := range entries {
		addNorm(e.id, e.efforts)
		addVisionNorm(e.id, e.vision)
		for _, a := range e.aliases {
			addNorm(a, e.efforts)
			addVisionNorm(a, e.vision)
		}
	}

	s.coordModelsReasoningMu.Lock()
	s.coordModelsKnown = known
	s.coordModelsReasoning = effortsByKey
	s.coordModelsVision = visionByKey
	s.coordModelsReasoningAt = capturedAt
	s.coordModelsReasoningMu.Unlock()
}

func (s *Server) coordinatorModelSupportsVision(raw string) (vision bool, known bool) {
	if s == nil {
		return false, false
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false, false
	}
	lower := strings.ToLower(trimmed)
	norm := config.NormalizeModelKey(trimmed)
	s.coordModelsReasoningMu.RLock()
	defer s.coordModelsReasoningMu.RUnlock()
	if v, ok := s.coordModelsVision[lower]; ok {
		return v, true
	}
	if norm != "" {
		if v, ok := s.coordModelsVision[norm]; ok {
			return v, true
		}
	}
	return false, false
}

func (s *Server) isCoordinatorReasoningKnownExact(raw string) bool {
	if s == nil {
		return false
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	norm := config.NormalizeModelKey(trimmed)
	s.coordModelsReasoningMu.RLock()
	defer s.coordModelsReasoningMu.RUnlock()
	return s.coordModelsKnown[lower] || (norm != "" && s.coordModelsKnown[norm])
}

func (s *Server) coordModelsCacheFreshOrBackedOff(now time.Time) bool {
	s.coordModelsReasoningMu.RLock()
	defer s.coordModelsReasoningMu.RUnlock()
	if !s.coordModelsReasoningAt.IsZero() && now.Sub(s.coordModelsReasoningAt) < coordModelsReasoningTTL {
		return true
	}
	if !s.coordModelsReasoningAttemptAt.IsZero() && now.Sub(s.coordModelsReasoningAttemptAt) < coordModelsReasoningRetryBackoff {
		return true
	}
	return false
}

func (s *Server) markCoordModelsRefreshAttempt(attemptAt time.Time) {
	s.coordModelsReasoningMu.Lock()
	s.coordModelsReasoningAttemptAt = attemptAt
	s.coordModelsReasoningMu.Unlock()
}

func (s *Server) ensureCoordinatorReasoningCache(ctx context.Context) {
	if s == nil || s.client == nil || ctx.Err() != nil {
		return
	}
	if strings.TrimSpace(s.coordinatorBuyerURL()) == "" {
		return
	}
	if s.coordModelsCacheFreshOrBackedOff(s.now()) {
		return
	}
	s.coordModelsReasoningRefreshMu.Lock()
	defer s.coordModelsReasoningRefreshMu.Unlock()

	if ctx.Err() != nil || s.coordModelsCacheFreshOrBackedOff(s.now()) {
		return
	}
	s.markCoordModelsRefreshAttempt(s.now())

	reqCtx, cancel := context.WithTimeout(ctx, s.coordinatorModelsTimeout())
	defer cancel()
	upReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, strings.TrimRight(s.coordinatorBuyerURL(), "/")+"/v1/models", nil)
	if err != nil {
		return
	}
	resp, err := s.client.Do(upReq)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return
	}
	rawBody, err := io.ReadAll(io.LimitReader(resp.Body, maxModelsUpstreamBytes+1))
	if err != nil || int64(len(rawBody)) > maxModelsUpstreamBytes {
		return
	}
	var body map[string]any
	if err := json.Unmarshal(rawBody, &body); err != nil || body == nil {
		return
	}
	sanitizeModelsResponse(body, "")
	s.recordCoordinatorReasoningFromModelsBody(body, s.now())
}

// resolveReasoningModelAlias resolves an optional "-<effort>" reasoning alias suffix
// against exact routed/coordinator model IDs (exact matches always win) and
// supported reasoning levels for the underlying base model.
func (s *Server) resolveReasoningModelAlias(ctx context.Context, rawModel string) (baseModel string, effort string, resolved bool) {
	trimmed := strings.TrimSpace(rawModel)
	if trimmed == "" || s == nil {
		return trimmed, "", false
	}
	// Exact routed model ID or alias always takes precedence over suffix stripping.
	if s.routerBackend != nil {
		if _, exact := s.routerBackend.matchModel(trimmed); exact {
			return trimmed, "", false
		}
	}
	base, eff, ok := config.ParseReasoningEffortAlias(trimmed)
	if !ok {
		return trimmed, "", false
	}
	// Populate coordinator cache before suffix stripping so an exact coordinator
	// model ID ending in "-<effort>" is never shadowed by a routed base model.
	s.ensureCoordinatorReasoningCache(ctx)
	if s.isCoordinatorReasoningKnownExact(trimmed) {
		return trimmed, "", false
	}
	// Routed backend lookup first (O(1), zero network I/O).
	if s.routerBackend != nil {
		if modelCfg, found := s.routerBackend.matchModel(base); found {
			if config.ModelSupportsReasoningEffortAlias(modelCfg, eff) {
				return base, eff, true
			}
			return trimmed, "", false
		}
	}
	// Coordinator fleet lookup.
	s.coordModelsReasoningMu.RLock()
	defer s.coordModelsReasoningMu.RUnlock()

	var efforts []string
	baseLower := strings.ToLower(base)
	baseNorm := config.NormalizeModelKey(base)
	if list, ok := s.coordModelsReasoning[baseLower]; ok {
		efforts = list
	} else if baseNorm != "" {
		if list, ok := s.coordModelsReasoning[baseNorm]; ok {
			efforts = list
		}
	}
	for _, supported := range efforts {
		if supported == eff {
			return base, eff, true
		}
	}
	return trimmed, "", false
}

func (s *Server) resolveCandidateModelsWithReasoning(ctx context.Context, rawCandidates []string) []resolvedChatCandidate {
	out := make([]resolvedChatCandidate, 0, len(rawCandidates))
	for _, rawCand := range rawCandidates {
		trimmed := strings.TrimSpace(rawCand)
		if trimmed == "" {
			continue
		}
		if base, eff, ok := s.resolveReasoningModelAlias(ctx, trimmed); ok {
			out = append(out, resolvedChatCandidate{
				rawModel:    trimmed,
				model:       base,
				aliasEffort: eff,
			})
			continue
		}
		out = append(out, resolvedChatCandidate{
			rawModel: trimmed,
			model:    trimmed,
		})
	}
	return out
}

func (s *Server) filterPrivacyResolvedCandidates(cands []resolvedChatCandidate) []resolvedChatCandidate {
	if len(cands) == 0 {
		return nil
	}
	filtered := make([]resolvedChatCandidate, 0, len(cands))
	for _, cand := range cands {
		if s.isAttestedTEERoute(cand.model) {
			filtered = append(filtered, cand)
		}
	}
	return filtered
}

func (s *Server) filterTrustResolvedCandidates(cands []resolvedChatCandidate, tier string) []resolvedChatCandidate {
	var resolve func(string) (string, bool)
	switch tier {
	case trustTierTEE:
		resolve = s.teeRouteFor
	case trustTierZDR:
		resolve = s.zdrRouteFor
	default:
		return cands
	}
	out := make([]resolvedChatCandidate, 0, len(cands))
	seen := make(map[string]struct{}, len(cands))
	for _, cand := range cands {
		route, ok := resolve(cand.model)
		if !ok {
			continue
		}
		if cand.aliasEffort != "" && route != cand.model && s != nil && s.routerBackend != nil {
			if siblingCfg, found := s.routerBackend.matchModel(route); !found || !config.ModelSupportsReasoningEffortAlias(siblingCfg, cand.aliasEffort) {
				continue
			}
		}
		key := strings.ToLower(strings.TrimSpace(route)) + "\x00" + cand.aliasEffort
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		cand.model = route
		out = append(out, cand)
	}
	return out
}

func (s *Server) sortResolvedCandidateModels(ctx context.Context, cands []resolvedChatCandidate, sortMode string) []resolvedChatCandidate {
	if len(cands) <= 1 || sortMode == "" || sortMode == sortModePrivacy {
		return cands
	}
	type rankedCand struct {
		cand  resolvedChatCandidate
		score float64
		idx   int
	}
	var rateCache *publicRateCardDerivedCache
	if sortMode == sortModePrice {
		if rc, ok := s.loadPublicRateCardCacheForDiscovery(ctx); ok {
			rateCache = rc
		}
	}
	ranked := make([]rankedCand, len(cands))
	for i, cand := range cands {
		score := 0.0
		switch sortMode {
		case sortModePrice:
			score = s.candidateModelPriceRank(rateCache, cand.model)
		case sortModeLatency:
			score = s.candidateModelLatencyRank(cand.model)
		case sortModeThroughput:
			score = s.candidateModelThroughputRank(cand.model)
		}
		ranked[i] = rankedCand{cand: cand, score: score, idx: i}
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if sortMode == sortModeThroughput {
			if math.Abs(ranked[i].score-ranked[j].score) > 1e-9 {
				return ranked[i].score > ranked[j].score
			}
			return ranked[i].idx < ranked[j].idx
		}
		if ranked[i].score != ranked[j].score {
			return ranked[i].score < ranked[j].score
		}
		return ranked[i].idx < ranked[j].idx
	})
	out := make([]resolvedChatCandidate, len(ranked))
	for i, r := range ranked {
		out[i] = r.cand
	}
	return out
}

func rewriteBodyForCandidateModelWithReasoning(body []byte, candidateModel, aliasEffort string, allowAliasEffortOverride bool) ([]byte, error) {
	if _, err := validateRequestFieldNames(body, "reasoning_effort", "thinking", "reasoning"); err != nil {
		return nil, &routedClientRequestError{
			code:    "invalid_request",
			message: err.Error(),
		}
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		return nil, err
	}
	if obj == nil {
		return nil, &routedClientRequestError{
			code:    "invalid_request",
			message: "request body must be a JSON object",
		}
	}
	encodedModel, err := json.Marshal(candidateModel)
	if err != nil {
		return nil, err
	}
	obj["model"] = encodedModel
	delete(obj, "models")

	if aliasEffort != "" {
		normAlias := strings.ToLower(strings.TrimSpace(aliasEffort))
		ctrl, err := extractChatReasoningEffortControls(obj)
		if err != nil {
			return nil, err
		}
		if ctrl.present && ctrl.effort != normAlias && !allowAliasEffortOverride && !(ctrl.defaulted && normAlias != "none") {
			if ctrl.source == "reasoning_effort" {
				return nil, &routedClientRequestError{
					code:    "invalid_request",
					message: fmt.Sprintf("model alias reasoning effort %q conflicts with explicit reasoning_effort %q", normAlias, ctrl.effort),
				}
			}
			return nil, &routedClientRequestError{
				code:    "invalid_request",
				message: fmt.Sprintf("model alias reasoning effort %q conflicts with explicit %s %q", normAlias, ctrl.source, ctrl.effort),
			}
		}
		encodedEff, err := json.Marshal(normAlias)
		if err != nil {
			return nil, err
		}
		obj["reasoning_effort"] = encodedEff
		// Always drop raw thinking/reasoning keys (including null, {}, or
		// metadata-only objects such as {"summary":"auto"}) so OpenAI-compatible
		// upstreams never receive unknown top-level parameters.
		delete(obj, "thinking")
		delete(obj, "reasoning")
	} else if _, hasThinking := obj["thinking"]; hasThinking || hasMapKey(obj, "reasoning") {
		ctrl, err := extractChatReasoningEffortControls(obj)
		if err != nil {
			return nil, err
		}
		if ctrl.present {
			encodedEff, err := json.Marshal(ctrl.effort)
			if err != nil {
				return nil, err
			}
			obj["reasoning_effort"] = encodedEff
		}
		// Intentionally drop raw thinking/reasoning even when ctrl.present is
		// false (null, {}, or metadata-only {"summary":"auto"}) so outbound
		// OpenAI-compatible payloads never carry raw thinking/reasoning fields.
		delete(obj, "thinking")
		delete(obj, "reasoning")
	}
	return json.Marshal(obj)
}

func hasMapKey(m map[string]json.RawMessage, k string) bool {
	_, ok := m[k]
	return ok
}

func extractModelAliasStrings(raw any) []string {
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					out = append(out, trimmed)
				}
			}
		}
		return out
	default:
		return nil
	}
}

func extractStringSliceNormalized(raw any) []string {
	rawItems := extractModelAliasStrings(raw)
	if len(rawItems) == 0 {
		return nil
	}
	out := make([]string, 0, len(rawItems))
	seen := make(map[string]struct{}, len(rawItems))
	for _, item := range rawItems {
		eff := strings.ToLower(strings.TrimSpace(item))
		if !config.ValidReasoningEffortValue(eff) {
			continue
		}
		if _, dup := seen[eff]; dup {
			continue
		}
		seen[eff] = struct{}{}
		out = append(out, eff)
	}
	return out
}

func collectModelsResponseKnownIDs(data []any) map[string]bool {
	known := make(map[string]bool, len(data)*4)
	addKnown := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || config.IsPoolModelID(trimmed) {
			return
		}
		known[strings.ToLower(trimmed)] = true
		if norm := config.NormalizeModelKey(trimmed); norm != "" && !config.IsPoolModelID(norm) {
			known[norm] = true
		}
	}
	for _, item := range data {
		entry, ok := item.(map[string]any)
		if !ok || entry == nil {
			continue
		}
		if id, _ := entry["id"].(string); id != "" {
			addKnown(id)
		}
		for _, a := range extractModelAliasStrings(entry["aliases"]) {
			addKnown(a)
		}
	}
	return known
}

func modelsResponseAliasCollides(knownIDs, emittedLower map[string]bool, cand string) bool {
	trimmed := strings.TrimSpace(cand)
	if trimmed == "" {
		return true
	}
	lower := strings.ToLower(trimmed)
	if knownIDs[lower] || (emittedLower != nil && emittedLower[lower]) {
		return true
	}
	if norm := config.NormalizeModelKey(trimmed); norm != "" && knownIDs[norm] {
		return true
	}
	return false
}

// annotateModelReasoningAliases attaches capabilities.reasoning_aliases to
// reasoning-capable entries in GET /v1/models without expanding data[] length.
func annotateModelReasoningAliases(body map[string]any) {
	if body == nil {
		return
	}
	data, ok := body["data"].([]any)
	if !ok || len(data) == 0 {
		return
	}
	existingIDs := collectModelsResponseKnownIDs(data)
	for _, item := range data {
		entry, ok := item.(map[string]any)
		if !ok || entry == nil {
			continue
		}
		id, _ := entry["id"].(string)
		trimmedID := strings.TrimSpace(id)
		if trimmedID == "" || config.IsPoolModelID(trimmedID) {
			continue
		}
		caps, _ := entry["capabilities"].(map[string]any)
		if caps == nil {
			continue
		}
		reasoning, _ := caps["reasoning"].(bool)
		if !reasoning {
			continue
		}
		efforts := extractStringSliceNormalized(caps["supported_reasoning_efforts"])
		if len(efforts) == 0 {
			efforts = config.DefaultAdvertisedReasoningEfforts(trimmedID)
		}
		if len(efforts) == 0 {
			continue
		}
		aliasMap := make(map[string]string, len(efforts))
		for _, eff := range efforts {
			aliasID := trimmedID + "-" + eff
			if modelsResponseAliasCollides(existingIDs, nil, aliasID) {
				continue
			}
			aliasMap[eff] = aliasID
		}
		if len(aliasMap) > 0 {
			caps["reasoning_aliases"] = aliasMap
		}
	}
}

func shouldIncludeReasoningAliases(r *http.Request) bool {
	if r == nil || r.URL == nil {
		return false
	}
	val := strings.TrimSpace(r.URL.Query().Get("include_reasoning_aliases"))
	return val == "1" || strings.EqualFold(val, "true")
}

func (s *Server) maybeExpandModelsPayloadForRequest(r *http.Request, payload []byte) []byte {
	if !shouldIncludeReasoningAliases(r) {
		return payload
	}
	return expandModelsPayloadWithReasoningAliases(payload)
}

func expandModelsPayloadWithReasoningAliases(payload []byte) []byte {
	var body map[string]any
	if err := json.Unmarshal(payload, &body); err != nil || body == nil {
		return payload
	}
	data, ok := body["data"].([]any)
	if !ok || len(data) == 0 {
		return payload
	}
	existingIDs := collectModelsResponseKnownIDs(data)
	emittedLower := make(map[string]bool, len(data)*2)
	expanded := make([]any, 0, len(data)*2)
	expanded = append(expanded, data...)

	for _, item := range data {
		entry, ok := item.(map[string]any)
		if !ok || entry == nil {
			continue
		}
		baseID, _ := entry["id"].(string)
		baseID = strings.TrimSpace(baseID)
		if baseID == "" || config.IsPoolModelID(baseID) {
			continue
		}
		caps, _ := entry["capabilities"].(map[string]any)
		if caps == nil {
			continue
		}
		reasoning, _ := caps["reasoning"].(bool)
		if !reasoning {
			continue
		}
		efforts := extractStringSliceNormalized(caps["supported_reasoning_efforts"])
		if len(efforts) == 0 {
			efforts = config.DefaultAdvertisedReasoningEfforts(baseID)
		}
		if len(efforts) == 0 {
			continue
		}
		baseAliases := extractModelAliasStrings(entry["aliases"])
		for _, eff := range efforts {
			aliasID := baseID + "-" + eff
			lowerAliasID := strings.ToLower(aliasID)
			if modelsResponseAliasCollides(existingIDs, emittedLower, aliasID) {
				continue
			}
			emittedLower[lowerAliasID] = true

			clone := make(map[string]any, len(entry)+2)
			for k, v := range entry {
				if k == "aliases" {
					continue
				}
				if k == "capabilities" {
					if origCaps, ok := v.(map[string]any); ok {
						capsClone := make(map[string]any, len(origCaps))
						for ck, cv := range origCaps {
							if ck != "reasoning_aliases" {
								capsClone[ck] = cv
							}
						}
						clone["capabilities"] = capsClone
						continue
					}
				}
				clone[k] = v
			}
			clone["id"] = aliasID
			clone["alias_of"] = baseID
			clone["default_reasoning_effort"] = eff

			var suffixedAliases []string
			for _, a := range baseAliases {
				suffixed := a + "-" + eff
				lowerSuffixed := strings.ToLower(suffixed)
				if modelsResponseAliasCollides(existingIDs, emittedLower, suffixed) || strings.EqualFold(suffixed, aliasID) {
					continue
				}
				emittedLower[lowerSuffixed] = true
				suffixedAliases = append(suffixedAliases, suffixed)
			}
			if len(suffixedAliases) > 0 {
				clone["aliases"] = suffixedAliases
			} else {
				clone["aliases"] = []string{}
			}
			expanded = append(expanded, clone)
		}
	}
	body["data"] = expanded
	encoded, err := json.Marshal(body)
	if err != nil {
		return payload
	}
	return encoded
}
