package router

import (
	"encoding/json"
	"math"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const (
	modelStatsWindow            = 24 * time.Hour
	modelStatsWindowSeconds     = 86400
	modelStatsBucketDuration    = 15 * time.Minute
	modelStatsNumBuckets        = 96 // 96 * 15m = 24h
	modelStatsBucketSampleCap   = 64 // bounded reservoir per 15m bucket per metric
	modelStatsMaxModels         = 512
	modelStatsMinUptimeSamples  = 5
	modelStatsMinLatencySamples = 10
	modelStatsMaxTTFTMs         = 600_000
	modelStatsMaxDecodeTPS      = servingMaxOutputTPS
	modelStatsMinDecodeDuration = servingMinOutputWindow
	modelStatsCacheTTL          = 30 * time.Second
)

// modelStatsObservation holds aggregate-only, ZDR-safe telemetry from a single
// buyer inference request. No prompts, completions, account IDs, IPs, upstream
// hostnames, or provider IDs are accepted or stored.
type modelStatsObservation struct {
	Model              string
	Succeeded          bool
	ExcludeFromUptime  bool
	TTFTMs             int64
	DecodeTPS          float64
	PromptTokens       int64
	CachedPromptTokens int64
}

type modelStatsBucket struct {
	slot               int64
	totalEligible      int64
	successCount       int64
	promptTokens       int64
	cachedPromptTokens int64
	ttftSamples        []int64
	ttftSeen           uint64
	decodeTPSSamples   []int64 // milli-tokens/sec
	decodeTPSSeen      uint64
}

type modelStatsSeries struct {
	lastSlot int64
	buckets  [modelStatsNumBuckets]modelStatsBucket
}

// modelStatsAggregator is a bounded, lock-safe, in-memory rolling 24h
// per-model telemetry aggregator keyed strictly by canonical public model ID.
// Memory is O(models * buckets * sampleCap) and cannot grow unbounded.
type modelStatsAggregator struct {
	mu            sync.RWMutex
	models        map[string]*modelStatsSeries
	rng           uint64
	cacheMu       sync.Mutex
	cachedPayload []byte
	cachedAt      time.Time
}

type publicModelStatsMinSamples struct {
	Uptime      int `json:"uptime"`
	Percentiles int `json:"percentiles"`
}

type publicModelStatsEntry struct {
	TTFTP50Ms        *int64   `json:"ttft_p50_ms"`
	TTFTP95Ms        *int64   `json:"ttft_p95_ms"`
	DecodeTokPerSP50 *float64 `json:"decode_tok_per_s_p50"`
	Uptime24hPct     *float64 `json:"uptime_24h_pct"`
	CacheHitRatePct  *float64 `json:"cache_hit_rate_pct"`
	SampleCount24h   int64    `json:"sample_count_24h"`
}

type publicModelStatsResponse struct {
	WindowSeconds int                              `json:"window_seconds"`
	UpdatedAt     string                           `json:"updated_at"`
	MinSamples    publicModelStatsMinSamples       `json:"min_samples"`
	Models        map[string]publicModelStatsEntry `json:"models"`
}

func newModelStatsAggregator() *modelStatsAggregator {
	return &modelStatsAggregator{
		models: make(map[string]*modelStatsSeries),
		rng:    0x9e3779b97f4a7c15,
	}
}

func emptyPublicModelStatsResponse(now time.Time) publicModelStatsResponse {
	return publicModelStatsResponse{
		WindowSeconds: modelStatsWindowSeconds,
		UpdatedAt:     now.UTC().Format(time.RFC3339),
		MinSamples: publicModelStatsMinSamples{
			Uptime:      modelStatsMinUptimeSamples,
			Percentiles: modelStatsMinLatencySamples,
		},
		Models: make(map[string]publicModelStatsEntry),
	}
}

func modelStatsSlot(now time.Time) int64 {
	return now.UTC().Unix() / int64(modelStatsBucketDuration/time.Second)
}

func modelStatsBucketIndex(slot int64) int {
	idx := int(slot % modelStatsNumBuckets)
	if idx < 0 {
		idx += modelStatsNumBuckets
	}
	return idx
}

func (a *modelStatsAggregator) nextUint64Locked() uint64 {
	x := a.rng
	if x == 0 {
		x = 0x9e3779b97f4a7c15
	}
	x ^= x >> 12
	x ^= x << 25
	x ^= x >> 27
	a.rng = x
	return x * 2685821657736338717
}

func (a *modelStatsAggregator) addSampleLocked(samples *[]int64, seen *uint64, value int64) {
	*seen++
	if len(*samples) < modelStatsBucketSampleCap {
		*samples = append(*samples, value)
		return
	}
	idx := a.nextUint64Locked() % (*seen)
	if idx < modelStatsBucketSampleCap {
		(*samples)[idx] = value
	}
}

// Record ingests one aggregate-only observation into the rolling 24h window.
// Models without a registered canonical public model ID (including pool/
// private models and unknown slugs) and client-error observations are ignored.
func (a *modelStatsAggregator) Record(now time.Time, obs modelStatsObservation) {
	a.RecordWithPolicy(now, nil, obs)
}

// RecordWithPolicy resolves obs.Model using both compiled baseline IDs and any
// active signed RuntimePolicy public_model_ids overlay.
func (a *modelStatsAggregator) RecordWithPolicy(now time.Time, pol *RuntimePolicy, obs modelStatsObservation) {
	if a == nil || obs.ExcludeFromUptime {
		return
	}
	pubID := pol.PublicModelIDFor(obs.Model)
	if pubID == "" {
		return
	}
	a.recordCanonical(now, pubID, obs)
}

func (a *modelStatsAggregator) recordCanonical(now time.Time, pubID string, obs modelStatsObservation) {
	if a == nil || obs.ExcludeFromUptime || pubID == "" {
		return
	}
	slot := modelStatsSlot(now)
	idx := modelStatsBucketIndex(slot)

	a.mu.Lock()
	defer a.mu.Unlock()

	series := a.models[pubID]
	if series == nil {
		if len(a.models) >= modelStatsMaxModels {
			minSlot := slot - modelStatsNumBuckets + 1
			for k, existing := range a.models {
				if existing.lastSlot < minSlot {
					delete(a.models, k)
				}
			}
			if len(a.models) >= modelStatsMaxModels {
				return
			}
		}
		series = &modelStatsSeries{}
		a.models[pubID] = series
	}
	if slot > series.lastSlot {
		series.lastSlot = slot
	}
	b := &series.buckets[idx]
	if b.slot != slot {
		*b = modelStatsBucket{slot: slot}
	}
	b.totalEligible++
	if !obs.Succeeded {
		return
	}
	b.successCount++
	if obs.PromptTokens > 0 {
		b.promptTokens += obs.PromptTokens
		cached := obs.CachedPromptTokens
		if cached < 0 {
			cached = 0
		} else if cached > obs.PromptTokens {
			cached = obs.PromptTokens
		}
		b.cachedPromptTokens += cached
	}
	if obs.TTFTMs > 0 && obs.TTFTMs <= modelStatsMaxTTFTMs {
		a.addSampleLocked(&b.ttftSamples, &b.ttftSeen, obs.TTFTMs)
	}
	if obs.DecodeTPS > 0 && !math.IsNaN(obs.DecodeTPS) && !math.IsInf(obs.DecodeTPS, 0) {
		tps := math.Min(obs.DecodeTPS, modelStatsMaxDecodeTPS)
		milli := int64(math.Round(tps * 1000.0))
		if milli > 0 {
			a.addSampleLocked(&b.decodeTPSSamples, &b.decodeTPSSeen, milli)
		}
	}
}

// Snapshot computes the rolling 24h per-model telemetry payload at now.
// Raw bucket counters and reservoir slices are copied under the read lock;
// sorting and percentile calculation run after releasing the lock so Record
// on the inference path is never blocked by sorting.
func (a *modelStatsAggregator) Snapshot(now time.Time) publicModelStatsResponse {
	resp := emptyPublicModelStatsResponse(now)
	if a == nil {
		return resp
	}
	currentSlot := modelStatsSlot(now)
	minSlot := currentSlot - modelStatsNumBuckets + 1

	type modelSnapshotRaw struct {
		pubID              string
		totalEligible      int64
		successCount       int64
		promptTokens       int64
		cachedPromptTokens int64
		ttftSamples        []int64
		decodeSamples      []int64
	}

	a.mu.RLock()
	rawList := make([]modelSnapshotRaw, 0, len(a.models))
	for pubID, series := range a.models {
		var raw modelSnapshotRaw
		raw.pubID = pubID
		for i := range series.buckets {
			b := &series.buckets[i]
			if b.slot == 0 || b.slot < minSlot || b.slot > currentSlot {
				continue
			}
			raw.totalEligible += b.totalEligible
			raw.successCount += b.successCount
			raw.promptTokens += b.promptTokens
			raw.cachedPromptTokens += b.cachedPromptTokens
			if len(b.ttftSamples) > 0 {
				raw.ttftSamples = append(raw.ttftSamples, b.ttftSamples...)
			}
			if len(b.decodeTPSSamples) > 0 {
				raw.decodeSamples = append(raw.decodeSamples, b.decodeTPSSamples...)
			}
		}
		if raw.totalEligible > 0 {
			rawList = append(rawList, raw)
		}
	}
	a.mu.RUnlock()

	for i := range rawList {
		raw := &rawList[i]
		entry := publicModelStatsEntry{
			SampleCount24h: raw.totalEligible,
		}
		if raw.totalEligible >= modelStatsMinUptimeSamples {
			uptime := clampPct(round2(float64(raw.successCount) * 100.0 / float64(raw.totalEligible)))
			entry.Uptime24hPct = &uptime
			if raw.promptTokens > 0 {
				cacheHit := clampPct(round2(float64(raw.cachedPromptTokens) * 100.0 / float64(raw.promptTokens)))
				entry.CacheHitRatePct = &cacheHit
			}
		}
		if len(raw.ttftSamples) >= modelStatsMinLatencySamples {
			slices.Sort(raw.ttftSamples)
			p50 := percentileInt64(raw.ttftSamples, 0.50)
			p95 := percentileInt64(raw.ttftSamples, 0.95)
			entry.TTFTP50Ms = &p50
			entry.TTFTP95Ms = &p95
		}
		if len(raw.decodeSamples) >= modelStatsMinLatencySamples {
			slices.Sort(raw.decodeSamples)
			p50Milli := percentileInt64(raw.decodeSamples, 0.50)
			tps := round1(float64(p50Milli) / 1000.0)
			entry.DecodeTokPerSP50 = &tps
		}
		resp.Models[raw.pubID] = entry
	}
	return resp
}

// SnapshotJSON returns the marshaled JSON payload for GET /v1/stats/models,
// caching the encoded response for modelStatsCacheTTL (30s) so concurrent
// unauthenticated readers do not recompute and re-sort reservoirs per request.
func (a *modelStatsAggregator) SnapshotJSON(now time.Time) ([]byte, error) {
	if a == nil {
		payload, err := json.Marshal(emptyPublicModelStatsResponse(now))
		if err != nil {
			return nil, err
		}
		return append(payload, '\n'), nil
	}
	a.cacheMu.Lock()
	defer a.cacheMu.Unlock()
	if len(a.cachedPayload) > 0 && !now.Before(a.cachedAt) && now.Sub(a.cachedAt) < modelStatsCacheTTL {
		return a.cachedPayload, nil
	}
	payload, err := json.Marshal(a.Snapshot(now))
	if err != nil {
		return nil, err
	}
	payload = append(payload, '\n')
	a.cachedPayload = payload
	a.cachedAt = now
	return payload, nil
}

func percentileInt64(sorted []int64, q float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(math.Ceil(q*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func round1(v float64) float64 {
	return math.Round(v*10.0) / 10.0
}

func round2(v float64) float64 {
	return math.Round(v*100.0) / 100.0
}

func clampPct(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 100 {
		return 100
	}
	return v
}

func (s *Server) recordPublicModelStats(state *demandTelemetryState, timing *gatewayPhaseTiming, status int, now time.Time) {
	if s == nil || s.modelStats == nil || state == nil || status == 0 {
		return
	}
	state.mu.Lock()
	suppressed := state.suppressed
	poolScoped := state.poolScoped || state.poolID != ""
	requestedModel := state.requestedModel
	routedModel := state.routedModel
	terminal := state.terminalResult
	servedPath := state.serving.servedPath
	promptTokens := state.promptTokens
	cachedPromptTokens := state.cachedPromptTokens
	completionTokens := state.completionTokens
	ttftMs := state.timeToFirstTokenMs
	outputTPSMilli := state.outputTPSMilliTokens
	servingTPSMilli := state.serving.outputTPSMilliTokens
	routedTTFTMs := state.routedTTFTMs
	routedDecodeMs := state.routedDecodeDurationMs
	routedCachedTokens := state.routedCachedPromptTokens
	routedUsageObserved := state.routedUsageObserved
	nativeUsageObserved := state.verifiedUsageComplete || state.tokenUsageObserved
	state.mu.Unlock()

	if suppressed || poolScoped {
		return
	}
	if config.IsPoolModelID(requestedModel) || config.IsPoolModelID(routedModel) {
		return
	}
	pol := s.policy()
	pubID := pol.PublicModelIDFor(routedModel)
	if pubID == "" {
		pubID = pol.PublicModelIDFor(requestedModel)
	}
	if pubID == "" {
		return
	}

	if terminal == "" {
		terminal, _ = demandTerminalFromStatus(status)
	}
	// Do not penalize buyer 4xx errors (400/401/402/403/404/429/etc.) or
	// client disconnects/cancellations as model downtime.
	if terminal == "cancellation" || terminal == "client_disconnect" || (status >= 400 && status < 500) {
		return
	}

	succeeded := status >= 200 && status < 300 && terminal == "success"
	obs := modelStatsObservation{
		Succeeded: succeeded,
	}
	if succeeded {
		if servedPath == "routed" {
			obs.TTFTMs = routedTTFTMs
			if routedUsageObserved {
				obs.PromptTokens = promptTokens
				obs.CachedPromptTokens = routedCachedTokens
				if completionTokens > 0 && routedDecodeMs >= modelStatsMinDecodeDuration.Milliseconds() {
					obs.DecodeTPS = float64(completionTokens) / (float64(routedDecodeMs) / 1000.0)
				}
			}
		} else {
			obs.TTFTMs = ttftMs
			if nativeUsageObserved {
				obs.PromptTokens = promptTokens
				obs.CachedPromptTokens = cachedPromptTokens
			}
			switch {
			case outputTPSMilli > 0:
				obs.DecodeTPS = float64(outputTPSMilli) / 1000.0
			case servingTPSMilli != nil && *servingTPSMilli > 0:
				obs.DecodeTPS = float64(*servingTPSMilli) / 1000.0
			case timing != nil && !timing.firstTokenAt.IsZero() && completionTokens > 0:
				if decodeDur := now.Sub(timing.firstTokenAt); decodeDur >= modelStatsMinDecodeDuration {
					obs.DecodeTPS = float64(completionTokens) / decodeDur.Seconds()
				}
			}
		}
	}
	s.modelStats.recordCanonical(now, pubID, obs)
}

func (s *Server) handlePublicStatsModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !s.admitPublicStatsFeed(w, r, publicStatsModelsPath) {
		return
	}
	payload, err := s.modelStats.SnapshotJSON(s.now())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "api_error", "internal_error", "Failed to encode model stats")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=30")
	w.Header().Set("Vary", "Accept-Encoding, Origin")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(payload)
}
