package router

import (
	"container/list"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const (
	routedScoreWindowCap          = 32
	routedScoreWindowTTL          = 5 * time.Minute
	routedScoreHalfLife           = 60 * time.Second
	defaultAdaptiveHysteresis     = 0.08
	defaultRateLimitCooldown      = 15 * time.Second
	maxRateLimitCooldown          = 60 * time.Second
	maxRateLimitRetryAfter        = 120 * time.Second
	rateLimitStreakResetWindow    = 60 * time.Second
	defaultTTFTBucketCount        = 4
	defaultTTFTBucketCap          = 128
	defaultTTFTMinLearnSamples    = 5
	defaultTTFTMinCutoffMs        = 500
	defaultPreTokenBufferChunks   = 16
	defaultPreTokenBufferBytes    = 128 << 10
	maxPreTokenKeepaliveBytes     = 64 << 10
	routedPrefixAffinityMaxCap    = 4096
	routedPrefixAffinityTTL       = 30 * time.Minute
	defaultRoutedLegSaturationCap = 8
)

var (
	errRoutedPreTokenEOF            = errors.New("routed SSE ended before first token")
	errRoutedPreTokenBufferOverflow = errors.New("routed SSE exceeded pre-token metadata buffer")
	errRoutedPreTokenTimeout        = errors.New("routed SSE timed out waiting for first token")
)

type routedOutcomeSample struct {
	at           time.Time
	ok           bool
	penalty      float64
	latencyMs    float64
	tokensPerSec float64
}

type routedTTFTBucket struct {
	samples [defaultTTFTBucketCap]float64
	head    int
	count   int
}

func (b *routedTTFTBucket) add(ms float64) {
	if math.IsNaN(ms) || ms < 1 {
		ms = 1
	}
	if ms > 120000 {
		ms = 120000
	}
	b.samples[b.head] = ms
	b.head = (b.head + 1) % len(b.samples)
	if b.count < len(b.samples) {
		b.count++
	}
}

func (b *routedTTFTBucket) snapshot() []float64 {
	if b == nil || b.count == 0 {
		return nil
	}
	out := make([]float64, b.count)
	copy(out, b.samples[:b.count])
	return out
}

type routedEndpointWindow struct {
	outcomes [routedScoreWindowCap]routedOutcomeSample
	head     int
	count    int
	buckets  [defaultTTFTBucketCount]*routedTTFTBucket
}

func (w *routedEndpointWindow) addOutcome(s routedOutcomeSample) {
	w.outcomes[w.head] = s
	w.head = (w.head + 1) % len(w.outcomes)
	if w.count < len(w.outcomes) {
		w.count++
	}
}

type routedModelAdaptiveState struct {
	stickyPrimary string
	endpoints     map[string]*routedEndpointWindow
}

func isRoutedFailoverStatus(statusCode int, multiUpstream bool) bool {
	return statusCode >= 500 ||
		statusCode == http.StatusTooManyRequests ||
		statusCode == http.StatusRequestTimeout ||
		statusCode == http.StatusUnauthorized ||
		statusCode == http.StatusPaymentRequired ||
		statusCode == http.StatusForbidden ||
		(statusCode > http.StatusOK && statusCode < 400) ||
		(multiUpstream && statusCode == http.StatusNotFound)
}

func (m *routerBackendManager) currentBreakerParams() (int, time.Duration) {
	threshold := max(m.cfg.BreakerFailureThreshold, 1)
	cooldown := time.Duration(max(m.cfg.BreakerCooldownSeconds, 1)) * time.Second
	if st := m.currentState(); st != nil {
		if st.breakerThresh > 0 {
			threshold = st.breakerThresh
		}
		if st.breakerCooldown > 0 {
			cooldown = st.breakerCooldown
		}
	}
	return threshold, cooldown
}

func (m *routerBackendManager) effectiveRateLimitCooldown() time.Duration {
	if m != nil && m.cfg.RateLimitCooldownSeconds > 0 {
		return time.Duration(m.cfg.RateLimitCooldownSeconds) * time.Second
	}
	return defaultRateLimitCooldown
}

func (m *routerBackendManager) effectiveHysteresisMargin() float64 {
	if m != nil && m.cfg.AdaptiveHysteresisMargin > 0 {
		return m.cfg.AdaptiveHysteresisMargin
	}
	return defaultAdaptiveHysteresis
}

func (m *routerBackendManager) effectivePreTokenLimits() (int, int) {
	chunks := defaultPreTokenBufferChunks
	byteCap := defaultPreTokenBufferBytes
	if m != nil {
		if m.cfg.PreTokenBufferChunks > 0 {
			chunks = m.cfg.PreTokenBufferChunks
		}
		if m.cfg.PreTokenBufferBytes > 0 {
			byteCap = m.cfg.PreTokenBufferBytes
		}
	}
	return chunks, byteCap
}

func parseRetryAfterDuration(headerVal string, now time.Time) time.Duration {
	raw := strings.TrimSpace(headerVal)
	if raw == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if secs <= 0 {
			return 0
		}
		maxSecs := int64(maxRateLimitRetryAfter / time.Second)
		if secs >= maxSecs {
			return maxRateLimitRetryAfter
		}
		return time.Duration(secs) * time.Second
	}
	if until, err := http.ParseTime(raw); err == nil {
		d := until.Sub(now)
		if d <= 0 {
			return 0
		}
		if d > maxRateLimitRetryAfter {
			return maxRateLimitRetryAfter
		}
		return d
	}
	return 0
}

func (m *routerBackendManager) rateLimitCooldownOpen(endpoint string, now time.Time) bool {
	if m == nil {
		return false
	}
	m.breakerMu.Lock()
	defer m.breakerMu.Unlock()
	st := m.breakers[endpoint]
	return st != nil && !st.rateLimitUntil.IsZero() && now.Before(st.rateLimitUntil)
}

func (m *routerBackendManager) earliestRateLimitRetryAfterSeconds(modelCfg config.RouterBackendModelConfig, now time.Time) int {
	if m == nil {
		return 0
	}
	eligible := m.filterEligibleTargets(modelCfg, m.upstreamsFor(modelCfg))
	m.breakerMu.Lock()
	defer m.breakerMu.Unlock()
	var minRem time.Duration
	for _, t := range eligible {
		st := m.breakers[t.baseURL]
		if st == nil || st.rateLimitUntil.IsZero() || !now.Before(st.rateLimitUntil) {
			continue
		}
		if !st.openUntil.IsZero() && now.Before(st.openUntil) {
			continue
		}
		rem := st.rateLimitUntil.Sub(now)
		if minRem == 0 || rem < minRem {
			minRem = rem
		}
	}
	if minRem <= 0 {
		return 0
	}
	secs := int((minRem + time.Second - 1) / time.Second)
	if secs < 1 {
		return 1
	}
	return secs
}

func (m *routerBackendManager) recordRateLimit(endpoint string, now time.Time, retryAfter time.Duration, strikeBreaker bool) {
	if m == nil {
		return
	}
	threshold, breakerCooldown := m.currentBreakerParams()
	rateLimitThresh := 2
	if threshold == 1 {
		rateLimitThresh = 1
	}
	baseCooldown := m.effectiveRateLimitCooldown()

	m.breakerMu.Lock()
	defer m.breakerMu.Unlock()
	st := m.breakerState(endpoint)
	if !st.last429At.IsZero() && now.Sub(st.last429At) > rateLimitStreakResetWindow {
		st.rateLimitStreak = 0
	}
	st.last429At = now
	st.rateLimitStreak++

	if retryAfter > 0 {
		if until := now.Add(retryAfter); until.After(st.rateLimitUntil) {
			st.rateLimitUntil = until
		}
	} else if st.rateLimitStreak >= rateLimitThresh {
		shift := min(st.rateLimitStreak-rateLimitThresh, 3)
		cooldown := baseCooldown * time.Duration(1<<shift)
		maxCap := max(baseCooldown*4, maxRateLimitCooldown)
		if cooldown > maxCap {
			cooldown = maxCap
		}
		if until := now.Add(cooldown); until.After(st.rateLimitUntil) {
			st.rateLimitUntil = until
		}
	}

	if strikeBreaker {
		st.failures++
		if st.failures >= threshold {
			st.openUntil = now.Add(breakerCooldown)
		}
	}
}

func targetUpstreamConfig(target routedUpstreamTarget) config.RouterBackendUpstreamConfig {
	return config.RouterBackendUpstreamConfig{
		BaseURL:              target.baseURL,
		APIKey:               target.apiKey,
		UpstreamID:           target.upstreamID,
		HeaderTimeoutSeconds: int(target.headerTimeout / time.Second),
		EquivalentGroup:      target.equivalentGroup,
		VerifiedEquivalent:   target.verifiedEquiv,
	}
}

func areTargetsModelEquivalent(modelCfg config.RouterBackendModelConfig, a, b routedUpstreamTarget) bool {
	return config.UpstreamsEquivalent(modelCfg, targetUpstreamConfig(a), targetUpstreamConfig(b))
}

func (m *routerBackendManager) filterEligibleTargets(modelCfg config.RouterBackendModelConfig, rawTargets []routedUpstreamTarget) []routedUpstreamTarget {
	if len(rawTargets) <= 1 {
		return rawTargets
	}
	primary := rawTargets[0]
	strict := m != nil && m.cfg.StrictEquivalenceGating != nil && *m.cfg.StrictEquivalenceGating
	hasPrimaryGroup := strings.TrimSpace(primary.equivalentGroup) != ""
	out := make([]routedUpstreamTarget, 0, len(rawTargets))
	out = append(out, primary)
	for _, cand := range rawTargets[1:] {
		if cand.verifiedEquiv != nil && !*cand.verifiedEquiv {
			continue
		}
		hasCandGroup := strings.TrimSpace(cand.equivalentGroup) != ""
		if (hasPrimaryGroup || hasCandGroup) &&
			!strings.EqualFold(strings.TrimSpace(primary.equivalentGroup), strings.TrimSpace(cand.equivalentGroup)) {
			continue
		}
		if strict && !areTargetsModelEquivalent(modelCfg, primary, cand) {
			continue
		}
		out = append(out, cand)
	}
	return out
}

func promptSizeBucket(promptTokens int64) int {
	switch {
	case promptTokens <= 1024:
		return 0
	case promptTokens <= 8192:
		return 1
	case promptTokens <= 32768:
		return 2
	default:
		return 3
	}
}

func computeLearnedTTFTCutoffMs(samples []float64) (float64, bool) {
	if len(samples) < defaultTTFTMinLearnSamples {
		return 0, false
	}
	var sum float64
	for _, x := range samples {
		sum += x
	}
	n := float64(len(samples))
	mean := sum / n
	var sq float64
	for _, x := range samples {
		d := x - mean
		sq += d * d
	}
	sigma := math.Sqrt(sq / n)
	sorted := append([]float64(nil), samples...)
	sort.Float64s(sorted)
	p99Idx := int(math.Ceil(0.99*n)) - 1
	if p99Idx < 0 {
		p99Idx = 0
	}
	if p99Idx >= len(sorted) {
		p99Idx = len(sorted) - 1
	}
	p99 := sorted[p99Idx]
	return math.Max(mean+3.0*sigma, p99) + 1000.0, true
}

func (m *routerBackendManager) adaptiveModelStateLocked(modelKey string) *routedModelAdaptiveState {
	if m.adaptive == nil {
		m.adaptive = make(map[string]*routedModelAdaptiveState)
	}
	st, ok := m.adaptive[modelKey]
	if !ok {
		st = &routedModelAdaptiveState{
			endpoints: make(map[string]*routedEndpointWindow),
		}
		m.adaptive[modelKey] = st
	}
	return st
}

func (m *routerBackendManager) adaptiveEndpointLocked(modelKey, endpoint string) *routedEndpointWindow {
	st := m.adaptiveModelStateLocked(modelKey)
	win, ok := st.endpoints[endpoint]
	if !ok {
		win = &routedEndpointWindow{}
		st.endpoints[endpoint] = win
	}
	return win
}

func (m *routerBackendManager) recordAdaptiveOutcome(modelCfg config.RouterBackendModelConfig, endpoint string, ok bool, penalty, latencyMs float64, now time.Time) {
	if m == nil || endpoint == "" {
		return
	}
	if math.IsNaN(penalty) || math.IsInf(penalty, 0) || penalty < 0 {
		penalty = 0
	}
	if math.IsNaN(latencyMs) || math.IsInf(latencyMs, 0) || latencyMs < 0 {
		latencyMs = 0
	}
	m.recordAdaptiveOutcomeWithTPS(modelCfg, endpoint, ok, penalty, latencyMs, 0, now)
}

func (m *routerBackendManager) recordAdaptiveOutcomeWithTPS(modelCfg config.RouterBackendModelConfig, endpoint string, ok bool, penalty, latencyMs, tokensPerSec float64, now time.Time) {
	if m == nil || endpoint == "" {
		return
	}
	if math.IsNaN(latencyMs) || math.IsInf(latencyMs, 0) || latencyMs < 0 {
		latencyMs = 0
	}
	if math.IsNaN(tokensPerSec) || math.IsInf(tokensPerSec, 0) || tokensPerSec < 0 {
		tokensPerSec = 0
	}
	modelKey := config.NormalizeModelKey(modelCfg.ID)
	if modelKey == "" {
		modelKey = strings.ToLower(strings.TrimSpace(modelCfg.ID))
	}
	m.adaptiveMu.Lock()
	win := m.adaptiveEndpointLocked(modelKey, endpoint)
	win.addOutcome(routedOutcomeSample{
		at:           now,
		ok:           ok,
		penalty:      penalty,
		latencyMs:    latencyMs,
		tokensPerSec: tokensPerSec,
	})
	m.adaptiveMu.Unlock()
}

func (m *routerBackendManager) recordTTFT(modelCfg config.RouterBackendModelConfig, endpoint string, promptTokens int64, ttft time.Duration, now time.Time) {
	if m == nil || endpoint == "" {
		return
	}
	modelKey := config.NormalizeModelKey(modelCfg.ID)
	if modelKey == "" {
		modelKey = strings.ToLower(strings.TrimSpace(modelCfg.ID))
	}
	ms := float64(ttft) / float64(time.Millisecond)
	if math.IsNaN(ms) || ms < 1 {
		ms = 1
	}
	bucketIdx := promptSizeBucket(promptTokens)
	m.adaptiveMu.Lock()
	win := m.adaptiveEndpointLocked(modelKey, endpoint)
	b := win.buckets[bucketIdx]
	if b == nil {
		b = &routedTTFTBucket{}
		win.buckets[bucketIdx] = b
	}
	b.add(ms)
	_ = now
	m.adaptiveMu.Unlock()
}

func (m *routerBackendManager) effectiveTTFTCutoff(modelCfg config.RouterBackendModelConfig, target routedUpstreamTarget, hasEquivalentFallback bool, promptTokens int64) time.Duration {
	ceiling := target.headerTimeout
	if m != nil && m.cfg.TTFTMaxCutoffMs > 0 {
		cfgMax := time.Duration(m.cfg.TTFTMaxCutoffMs) * time.Millisecond
		if ceiling <= 0 || cfgMax < ceiling {
			ceiling = cfgMax
		}
	}
	// Do not impose an artificial 15s TTFT ceiling on single-upstream or
	// discovered routes with header_timeout_s == 0 when no equivalent fallback
	// exists to fail over to.
	if !hasEquivalentFallback || m == nil {
		return ceiling
	}
	if ceiling <= 0 {
		ceiling = defaultRoutedUpstreamHeaderTimer
	}

	modelKey := config.NormalizeModelKey(modelCfg.ID)
	if modelKey == "" {
		modelKey = strings.ToLower(strings.TrimSpace(modelCfg.ID))
	}
	bucketIdx := promptSizeBucket(promptTokens)
	m.adaptiveMu.Lock()
	var samples []float64
	if st := m.adaptive[modelKey]; st != nil {
		if win := st.endpoints[target.baseURL]; win != nil {
			samples = win.buckets[bucketIdx].snapshot()
		}
	}
	m.adaptiveMu.Unlock()

	cutoffMs, learned := computeLearnedTTFTCutoffMs(samples)
	if !learned {
		return ceiling
	}
	minFloorMs := float64(defaultTTFTMinCutoffMs)
	if m.cfg.TTFTMinCutoffMs > 0 {
		minFloorMs = float64(m.cfg.TTFTMinCutoffMs)
	}
	if cutoffMs < minFloorMs {
		cutoffMs = minFloorMs
	}
	maxCeilingMs := float64(ceiling) / float64(time.Millisecond)
	if cutoffMs > maxCeilingMs {
		cutoffMs = maxCeilingMs
	}
	return time.Duration(cutoffMs) * time.Millisecond
}

func scoreEndpointWindow(win *routedEndpointWindow, now time.Time) (score float64, sampleCount int) {
	if win == nil || win.count == 0 {
		return 0.90, 0
	}
	var totalW, okW, penaltySum, latWSum, latW float64
	halfLifeSec := routedScoreHalfLife.Seconds()
	for i := 0; i < win.count; i++ {
		s := win.outcomes[i]
		age := now.Sub(s.at)
		if age > routedScoreWindowTTL {
			continue
		}
		if age < 0 {
			age = 0
		}
		w := math.Exp(-age.Seconds() / halfLifeSec)
		totalW += w
		if s.ok {
			okW += w
			if !math.IsNaN(s.latencyMs) && s.latencyMs > 0 {
				latWSum += w * s.latencyMs
				latW += w
			}
		} else if !math.IsNaN(s.penalty) && s.penalty > 0 {
			penaltySum += w * s.penalty
		}
		sampleCount++
	}
	if sampleCount == 0 {
		return 0.90, 0
	}
	const priorOK = 2.0
	const priorTotal = 2.0
	successRate := (okW + priorOK) / (totalW + priorTotal)
	latencyFactor := 1.0
	if latW > 0 {
		avgLat := latWSum / latW
		latencyFactor = 1.0 / (1.0 + avgLat/2000.0)
	}
	denom := totalW
	if denom < 1.0 {
		denom = 1.0
	}
	recentPenalty := penaltySum / denom * 0.65
	if recentPenalty > 0.75 {
		recentPenalty = 0.75
	}
	score = 0.65*successRate + 0.25*latencyFactor - recentPenalty
	if math.IsNaN(score) || score < 0 {
		score = 0
	}
	if score > 1 {
		score = 1
	}
	return score, sampleCount
}

type scoredCandidate struct {
	target      routedUpstreamTarget
	origIdx     int
	score       float64
	sampleCount int
	equivalent  bool
}

func (m *routerBackendManager) checkEligibleAvailability(modelCfg config.RouterBackendModelConfig, rawTargets []routedUpstreamTarget, now time.Time) (eligible, active []routedUpstreamTarget, allBroken, allRateLimited bool) {
	eligible = m.filterEligibleTargets(modelCfg, rawTargets)
	if len(eligible) == 0 {
		return eligible, nil, true, false
	}
	nonBroken := make([]routedUpstreamTarget, 0, len(eligible))
	for _, t := range eligible {
		if !m.breakerOpen(t.baseURL, now) {
			nonBroken = append(nonBroken, t)
		}
	}
	if len(nonBroken) == 0 {
		return eligible, nil, true, false
	}
	active = make([]routedUpstreamTarget, 0, len(nonBroken))
	for _, t := range nonBroken {
		if !m.rateLimitCooldownOpen(t.baseURL, now) {
			active = append(active, t)
		}
	}
	if len(active) == 0 {
		return eligible, nil, false, true
	}
	return eligible, active, false, false
}

func (m *routerBackendManager) selectTargetsForAttempt(modelCfg config.RouterBackendModelConfig, rawTargets []routedUpstreamTarget, now time.Time) (candidates []routedUpstreamTarget, allBroken bool, allRateLimited bool) {
	return m.selectTargetsForAttemptWithOptions(modelCfg, rawTargets, now, "", "")
}

func (m *routerBackendManager) selectTargetsForAttemptWithOptions(
	modelCfg config.RouterBackendModelConfig,
	rawTargets []routedUpstreamTarget,
	now time.Time,
	sortMode string,
	prefixKey string,
) (candidates []routedUpstreamTarget, allBroken bool, allRateLimited bool) {
	eligible, active, allBroken, allRateLimited := m.checkEligibleAvailability(modelCfg, rawTargets, now)
	if allBroken || allRateLimited {
		return nil, allBroken, allRateLimited
	}
	if len(active) <= 1 {
		return active, false, false
	}

	canonicalAnchor := eligible[0]
	modelKey := config.NormalizeModelKey(modelCfg.ID)
	if modelKey == "" {
		modelKey = strings.ToLower(strings.TrimSpace(modelCfg.ID))
	}

	if sortMode == sortModeLatency || sortMode == sortModeThroughput {
		return m.orderTargetsBySortMode(modelCfg, modelKey, canonicalAnchor, active, now, sortMode, prefixKey), false, false
	}

	var stickyPrefixURL string
	var hasStickyPrefix bool
	if prefixKey != "" {
		if targetURL, ok := m.prefixAffinityLookup(prefixKey, now); ok {
			stickyPrefixURL = targetURL
			hasStickyPrefix = true
		}
	}

	if !m.cfg.EffectiveAdaptiveScoring() {
		if hasStickyPrefix {
			return m.applyStickyPrefixPromotion(modelCfg, canonicalAnchor, active, stickyPrefixURL, len(rawTargets)), false, false
		}
		return active, false, false
	}

	margin := m.effectiveHysteresisMargin()

	// Score and reorder under adaptiveMu; the deferred unlock also covers a panic.
	ordered, scoredOK := func() ([]routedUpstreamTarget, bool) {
		m.adaptiveMu.Lock()
		defer m.adaptiveMu.Unlock()
		st := m.adaptiveModelStateLocked(modelKey)

		scored := make([]scoredCandidate, len(active))
		equivIndices := make([]int, 0, len(active))
		for i, t := range active {
			sc, cnt := scoreEndpointWindow(st.endpoints[t.baseURL], now)
			eq := areTargetsModelEquivalent(modelCfg, canonicalAnchor, t)
			scored[i] = scoredCandidate{
				target:      t,
				origIdx:     i,
				score:       sc,
				sampleCount: cnt,
				equivalent:  eq,
			}
			if eq {
				equivIndices = append(equivIndices, i)
			}
		}

		// Only verified model-equivalent targets may become or remain stickyPrimary so
		// temporary primary outages never hijack sticky state onto a non-equivalent fallback.
		if len(equivIndices) == 0 {
			return nil, false
		}

		incumbentIdx := equivIndices[0]
		stickyPresent := false
		if st.stickyPrimary != "" {
			for _, idx := range equivIndices {
				if active[idx].baseURL == st.stickyPrimary {
					incumbentIdx = idx
					stickyPresent = true
					break
				}
			}
		}

		winnerIdx := incumbentIdx
		incScore := scored[incumbentIdx].score
		incSamples := scored[incumbentIdx].sampleCount
		bestOtherIdx := -1
		bestOtherScore := -1.0
		for _, idx := range equivIndices {
			if idx == incumbentIdx {
				continue
			}
			if scored[idx].score > bestOtherScore+1e-9 {
				bestOtherScore = scored[idx].score
				bestOtherIdx = idx
			}
		}
		if bestOtherIdx >= 0 {
			switchAllowed := (!stickyPresent && st.stickyPrimary != "" && scored[bestOtherIdx].score > incScore) ||
				(scored[bestOtherIdx].sampleCount >= 1 && incSamples >= 2 && scored[bestOtherIdx].score > incScore+margin)
			if switchAllowed {
				winnerIdx = bestOtherIdx
			}
		}
		st.stickyPrimary = scored[winnerIdx].target.baseURL

		winner := scored[winnerIdx]
		equivRest := make([]scoredCandidate, 0, len(equivIndices))
		nonEquivRest := make([]scoredCandidate, 0, len(scored))
		for i, sc := range scored {
			if i == winnerIdx {
				continue
			}
			if sc.equivalent {
				equivRest = append(equivRest, sc)
			} else {
				nonEquivRest = append(nonEquivRest, sc)
			}
		}
		sort.SliceStable(equivRest, func(i, j int) bool {
			if math.Abs(equivRest[i].score-equivRest[j].score) > 1e-9 {
				return equivRest[i].score > equivRest[j].score
			}
			return equivRest[i].origIdx < equivRest[j].origIdx
		})
		ordered := make([]routedUpstreamTarget, 0, len(scored))
		ordered = append(ordered, winner.target)
		for _, sc := range equivRest {
			ordered = append(ordered, sc.target)
		}
		for _, sc := range nonEquivRest {
			ordered = append(ordered, sc.target)
		}
		return ordered, true
	}()
	if !scoredOK {
		return active, false, false
	}

	if hasStickyPrefix {
		return m.applyStickyPrefixPromotion(modelCfg, canonicalAnchor, ordered, stickyPrefixURL, len(rawTargets)), false, false
	}
	return ordered, false, false
}

func endpointMetricsWindow(w *routedEndpointWindow, now time.Time) (avgLatencyMs float64, hasLat bool, avgTPS float64, hasTPS bool) {
	if w == nil || w.count == 0 {
		return 0, false, 0, false
	}
	var latW, latSum, tpsW, tpsSum float64
	for i := 0; i < w.count; i++ {
		s := w.outcomes[i]
		if s.at.IsZero() {
			continue
		}
		age := now.Sub(s.at)
		if age > routedScoreWindowTTL {
			continue
		}
		if age < 0 {
			age = 0
		}
		weight := math.Exp(-math.Ln2 * float64(age) / float64(routedScoreHalfLife))
		if s.ok && s.latencyMs > 0 {
			latW += weight
			latSum += weight * s.latencyMs
		}
		if s.ok && s.tokensPerSec > 0 {
			tpsW += weight
			tpsSum += weight * s.tokensPerSec
		}
	}
	if latW > 0 {
		avgLatencyMs = latSum / latW
		hasLat = true
	}
	if tpsW > 0 {
		avgTPS = tpsSum / tpsW
		hasTPS = true
	}
	return avgLatencyMs, hasLat, avgTPS, hasTPS
}

func (m *routerBackendManager) orderTargetsBySortMode(
	modelCfg config.RouterBackendModelConfig,
	modelKey string,
	canonicalAnchor routedUpstreamTarget,
	active []routedUpstreamTarget,
	now time.Time,
	sortMode string,
	prefixKey string,
) []routedUpstreamTarget {
	type sortEntry struct {
		target     routedUpstreamTarget
		origIdx    int
		equivalent bool
		hasMetric  bool
		metric     float64
		score      float64
	}
	var stickyPrefixURL string
	if prefixKey != "" {
		if url, ok := m.prefixAffinityLookup(prefixKey, now); ok {
			stickyPrefixURL = url
		}
	}
	m.adaptiveMu.Lock()
	st := m.adaptiveModelStateLocked(modelKey)
	entries := make([]sortEntry, len(active))
	for i, t := range active {
		win := st.endpoints[t.baseURL]
		sc, _ := scoreEndpointWindow(win, now)
		avgLat, hasLat, avgTPS, hasTPS := endpointMetricsWindow(win, now)
		entry := sortEntry{
			target:     t,
			origIdx:    i,
			equivalent: areTargetsModelEquivalent(modelCfg, canonicalAnchor, t),
			score:      sc,
		}
		if sortMode == sortModeLatency {
			entry.hasMetric = hasLat
			entry.metric = avgLat
		} else {
			entry.hasMetric = hasTPS
			entry.metric = avgTPS
		}
		entries[i] = entry
	}
	m.adaptiveMu.Unlock()

	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].equivalent != entries[j].equivalent {
			return entries[i].equivalent
		}
		if entries[i].hasMetric != entries[j].hasMetric {
			return entries[i].hasMetric
		}
		if entries[i].hasMetric && entries[j].hasMetric {
			if math.Abs(entries[i].metric-entries[j].metric) > 1e-9 {
				if sortMode == sortModeLatency {
					return entries[i].metric < entries[j].metric
				}
				return entries[i].metric > entries[j].metric
			}
		}
		if stickyPrefixURL != "" {
			iSticky := entries[i].target.baseURL == stickyPrefixURL
			jSticky := entries[j].target.baseURL == stickyPrefixURL
			if iSticky != jSticky {
				return iSticky
			}
		}
		if math.Abs(entries[i].score-entries[j].score) > 1e-9 {
			return entries[i].score > entries[j].score
		}
		return entries[i].origIdx < entries[j].origIdx
	})
	out := make([]routedUpstreamTarget, len(entries))
	for i, e := range entries {
		out[i] = e.target
	}
	return out
}

func (m *routerBackendManager) applyStickyPrefixPromotion(
	modelCfg config.RouterBackendModelConfig,
	canonicalAnchor routedUpstreamTarget,
	ordered []routedUpstreamTarget,
	stickyURL string,
	numRawTargets int,
) []routedUpstreamTarget {
	if len(ordered) <= 1 || stickyURL == "" {
		return ordered
	}
	stickyIdx := -1
	hasUnsaturatedOther := false
	for i, t := range ordered {
		if !areTargetsModelEquivalent(modelCfg, canonicalAnchor, t) {
			continue
		}
		if t.baseURL == stickyURL {
			stickyIdx = i
		} else if !m.isLegSaturated(modelCfg, t.baseURL, numRawTargets) {
			hasUnsaturatedOther = true
		}
	}
	if stickyIdx < 0 {
		return ordered
	}
	// Keep sticky leg first when unsaturated (or when all other equivalent legs
	// are also saturated). Spill over when sticky leg is saturated and a healthy
	// unsaturated equivalent leg is available.
	if m.isLegSaturated(modelCfg, stickyURL, numRawTargets) && hasUnsaturatedOther {
		out := make([]routedUpstreamTarget, 0, len(ordered))
		for i, t := range ordered {
			if i != stickyIdx && areTargetsModelEquivalent(modelCfg, canonicalAnchor, t) && !m.isLegSaturated(modelCfg, t.baseURL, numRawTargets) {
				out = append(out, t)
			}
		}
		for i, t := range ordered {
			if i != stickyIdx && (!areTargetsModelEquivalent(modelCfg, canonicalAnchor, t) || m.isLegSaturated(modelCfg, t.baseURL, numRawTargets)) {
				out = append(out, t)
			}
		}
		out = append(out, ordered[stickyIdx])
		return out
	}
	if stickyIdx == 0 {
		return ordered
	}
	out := make([]routedUpstreamTarget, 0, len(ordered))
	out = append(out, ordered[stickyIdx])
	out = append(out, ordered[:stickyIdx]...)
	out = append(out, ordered[stickyIdx+1:]...)
	return out
}

func (m *routerBackendManager) modelLatencyMs(model string) (float64, bool) {
	if m == nil {
		return 0, false
	}
	modelCfg, ok := m.matchModel(model)
	if !ok {
		return 0, false
	}
	now := time.Now().UTC()
	_, active, allBroken, allCooled := m.checkEligibleAvailability(modelCfg, m.upstreamsFor(modelCfg), now)
	if allBroken || allCooled || len(active) == 0 {
		return 0, false
	}
	modelKey := config.NormalizeModelKey(modelCfg.ID)
	if modelKey == "" {
		modelKey = strings.ToLower(strings.TrimSpace(modelCfg.ID))
	}
	m.adaptiveMu.Lock()
	defer m.adaptiveMu.Unlock()
	st := m.adaptive[modelKey]
	if st == nil {
		return 0, false
	}
	best := math.Inf(1)
	found := false
	for _, t := range active {
		if lat, ok, _, _ := endpointMetricsWindow(st.endpoints[t.baseURL], now); ok && lat < best {
			best = lat
			found = true
		}
	}
	return best, found
}

func (m *routerBackendManager) modelThroughputTPS(model string) (float64, bool) {
	if m == nil {
		return 0, false
	}
	modelCfg, ok := m.matchModel(model)
	if !ok {
		return 0, false
	}
	now := time.Now().UTC()
	_, active, allBroken, allCooled := m.checkEligibleAvailability(modelCfg, m.upstreamsFor(modelCfg), now)
	if allBroken || allCooled || len(active) == 0 {
		return 0, false
	}
	modelKey := config.NormalizeModelKey(modelCfg.ID)
	if modelKey == "" {
		modelKey = strings.ToLower(strings.TrimSpace(modelCfg.ID))
	}
	m.adaptiveMu.Lock()
	defer m.adaptiveMu.Unlock()
	st := m.adaptive[modelKey]
	if st == nil {
		return 0, false
	}
	best := -1.0
	found := false
	for _, t := range active {
		if _, _, tps, ok := endpointMetricsWindow(st.endpoints[t.baseURL], now); ok && tps > best {
			best = tps
			found = true
		}
	}
	return best, found
}

func (m *routerBackendManager) legSaturationLimit(modelCfg config.RouterBackendModelConfig, numTargets int) int {
	_ = modelCfg
	if m != nil && m.cfg.PerModelConcurrency > 0 && numTargets > 1 {
		if capPerLeg := m.cfg.PerModelConcurrency / numTargets; capPerLeg >= 1 {
			return capPerLeg
		}
		return 1
	}
	return defaultRoutedLegSaturationCap
}

func (m *routerBackendManager) acquireLegInFlight(baseURL string) func() {
	if m == nil || baseURL == "" {
		return func() {}
	}
	m.legInFlightMu.Lock()
	if m.legInFlight == nil {
		m.legInFlight = make(map[string]int)
	}
	m.legInFlight[baseURL]++
	m.legInFlightMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			m.legInFlightMu.Lock()
			if cur := m.legInFlight[baseURL]; cur <= 1 {
				delete(m.legInFlight, baseURL)
			} else {
				m.legInFlight[baseURL] = cur - 1
			}
			m.legInFlightMu.Unlock()
		})
	}
}

func (m *routerBackendManager) legInFlightCount(baseURL string) int {
	if m == nil || baseURL == "" {
		return 0
	}
	m.legInFlightMu.Lock()
	defer m.legInFlightMu.Unlock()
	return m.legInFlight[baseURL]
}

func (m *routerBackendManager) isLegSaturated(modelCfg config.RouterBackendModelConfig, baseURL string, numTargets int) bool {
	return m.legInFlightCount(baseURL) >= m.legSaturationLimit(modelCfg, numTargets)
}

type routedPrefixAffinityEntry struct {
	key      string
	baseURL  string
	lastUsed time.Time
}

// routedPrefixAffinityMap is a bounded TTL/capacity LRU map binding opaque
// conversation/prefix hashes to upstream routed leg URLs. Zero prompt text is
// ever stored.
type routedPrefixAffinityMap struct {
	mu      sync.Mutex
	maxCap  int
	ttl     time.Duration
	entries map[string]*list.Element
	lru     *list.List
}

func newRoutedPrefixAffinityMap(maxCap int, ttl time.Duration) *routedPrefixAffinityMap {
	if maxCap <= 0 {
		maxCap = routedPrefixAffinityMaxCap
	}
	if ttl <= 0 {
		ttl = routedPrefixAffinityTTL
	}
	return &routedPrefixAffinityMap{
		maxCap:  maxCap,
		ttl:     ttl,
		entries: make(map[string]*list.Element, min(maxCap, 256)),
		lru:     list.New(),
	}
}

func (p *routedPrefixAffinityMap) Lookup(key string, now time.Time) (string, bool) {
	if p == nil || key == "" {
		return "", false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	elem, ok := p.entries[key]
	if !ok {
		return "", false
	}
	ent := elem.Value.(*routedPrefixAffinityEntry)
	if now.Sub(ent.lastUsed) > p.ttl {
		p.lru.Remove(elem)
		delete(p.entries, key)
		return "", false
	}
	ent.lastUsed = now
	p.lru.MoveToFront(elem)
	return ent.baseURL, true
}

func (p *routedPrefixAffinityMap) Store(key, baseURL string, now time.Time) {
	if p == nil || key == "" || baseURL == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if elem, ok := p.entries[key]; ok {
		ent := elem.Value.(*routedPrefixAffinityEntry)
		ent.baseURL = baseURL
		ent.lastUsed = now
		p.lru.MoveToFront(elem)
		return
	}
	for p.lru.Len() >= p.maxCap {
		back := p.lru.Back()
		if back == nil {
			break
		}
		evicted := back.Value.(*routedPrefixAffinityEntry)
		p.lru.Remove(back)
		delete(p.entries, evicted.key)
	}
	elem := p.lru.PushFront(&routedPrefixAffinityEntry{
		key:      key,
		baseURL:  baseURL,
		lastUsed: now,
	})
	p.entries[key] = elem
}

func (p *routedPrefixAffinityMap) Len() int {
	if p == nil {
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lru.Len()
}

func (m *routerBackendManager) ensurePrefixAffinityMap() *routedPrefixAffinityMap {
	m.prefixAffinityOnce.Do(func() {
		if m.prefixAffinity == nil {
			m.prefixAffinity = newRoutedPrefixAffinityMap(routedPrefixAffinityMaxCap, routedPrefixAffinityTTL)
		}
	})
	return m.prefixAffinity
}

func (m *routerBackendManager) prefixAffinityLookup(key string, now time.Time) (string, bool) {
	if m == nil || key == "" {
		return "", false
	}
	return m.ensurePrefixAffinityMap().Lookup(key, now)
}

func (m *routerBackendManager) storePrefixAffinity(key, baseURL string, now time.Time) {
	if m == nil || key == "" || baseURL == "" {
		return
	}
	m.ensurePrefixAffinityMap().Store(key, baseURL, now)
}

func (m *routerBackendManager) prefixAffinityKeyForRequest(subject usageSubject, modelCfg config.RouterBackendModelConfig, r *http.Request, chat chatRequest) string {
	if m == nil || len(chat.Messages) == 0 {
		return ""
	}
	tag, ok := prefixConversationTag(chat.Messages, chat.Tools)
	if !ok {
		return ""
	}
	cacheKey := promptCacheKeyString(chat.PromptCacheKey)
	if r != nil {
		if adapter := responsesAdapterFromContext(r.Context()); adapter != nil && adapter.promptCacheKey != "" {
			cacheKey = adapter.promptCacheKey
		}
		if adapter := anthropicMessagesAdapterFromContext(r.Context()); adapter != nil && adapter.promptCacheKey != "" {
			cacheKey = adapter.promptCacheKey
		}
	}
	tag = partitionPrefixConversationTagByEndUser(partitionPrefixConversationTag(tag, cacheKey), promptCacheKeyString(chat.User))
	modelKey := config.NormalizeModelKey(modelCfg.ID)
	if modelKey == "" {
		modelKey = strings.ToLower(strings.TrimSpace(modelCfg.ID))
	}
	mac := hmac.New(sha256.New, m.cacheSecret)
	for _, field := range []string{"routed-prefix-affinity-v1", subject.AccountID, subject.CacheScope, modelKey, tag} {
		mac.Write([]byte(field))
		mac.Write([]byte{0})
	}
	return hex.EncodeToString(mac.Sum(nil))
}

type routedPreTokenProbeResult struct {
	bufferedChunks    [][]byte
	firstChunk        []byte
	promptTok         int64
	cachedPromptTok   int64
	cacheCreationTok  int64
	visualTok         int64
	compTok           int64
	sawUsage          bool
	overOutputCap     bool
	hasContent        bool
	sawReasoningDelta bool
	sawVisibleDelta   bool
	sawFinishReason   bool
	scanner           *streamLineReader
	lr                *io.LimitedReader
	ttft              time.Duration
	isRateLimitError  bool
	isSSEError        bool
	isTTFTTimeout     bool
}

func probeRoutedSSEPreToken(
	upCtx context.Context,
	body io.ReadCloser,
	ttftCutoff time.Duration,
	wallStart time.Time,
	canonicalModel, gatewayRespID string,
	maxOutputTokens, maxStreamBytes int64,
	maxBufferedChunks, maxBufferedBytes int,
	anthropicSingleChoice bool,
	keepStructuredThinking bool,
) (routedPreTokenProbeResult, error) {
	return probeRoutedSSEPreTokenWithLogprobs(
		upCtx, body, ttftCutoff, wallStart, canonicalModel, gatewayRespID,
		maxOutputTokens, maxStreamBytes, maxBufferedChunks, maxBufferedBytes,
		anthropicSingleChoice, keepStructuredThinking, false,
	)
}

func probeRoutedSSEPreTokenWithLogprobs(
	upCtx context.Context,
	body io.ReadCloser,
	ttftCutoff time.Duration,
	wallStart time.Time,
	canonicalModel, gatewayRespID string,
	maxOutputTokens, maxStreamBytes int64,
	maxBufferedChunks, maxBufferedBytes int,
	anthropicSingleChoice bool,
	keepStructuredThinking bool,
	allowLogprobs bool,
) (routedPreTokenProbeResult, error) {
	if maxStreamBytes <= 0 {
		maxStreamBytes = routedMaxStreamBytes
	}
	if maxBufferedChunks <= 0 {
		maxBufferedChunks = defaultPreTokenBufferChunks
	}
	if maxBufferedBytes <= 0 {
		maxBufferedBytes = defaultPreTokenBufferBytes
	}

	var res routedPreTokenProbeResult
	res.lr = &io.LimitedReader{R: body, N: maxStreamBytes + 1}
	res.scanner = newStreamLineReader(res.lr, routedMaxSSELineBytes)

	var timedOut atomic.Bool
	stopWatcher := make(chan struct{})
	watcherDone := make(chan struct{})
	var timer *time.Timer
	if ttftCutoff > 0 {
		remaining := ttftCutoff - time.Since(wallStart)
		if remaining <= 0 {
			close(stopWatcher)
			close(watcherDone)
			res.isTTFTTimeout = true
			return res, errRoutedPreTokenTimeout
		}
		timer = time.NewTimer(remaining)
	}
	if timer != nil || upCtx != nil {
		go func() {
			defer close(watcherDone)
			var timerCh <-chan time.Time
			if timer != nil {
				timerCh = timer.C
			}
			var ctxDone <-chan struct{}
			if upCtx != nil {
				ctxDone = upCtx.Done()
			}
			select {
			case <-timerCh:
				timedOut.Store(true)
				_ = body.Close()
			case <-ctxDone:
				_ = body.Close()
			case <-stopWatcher:
			}
		}()
	} else {
		close(watcherDone)
	}
	stopAndJoinWatcher := func() {
		if timer != nil {
			timer.Stop()
		}
		close(stopWatcher)
		<-watcherDone
	}

	var dataLines []string
	var pendingDataBytes int
	var bufferedBytes int
	var commentBytes int
	var watcherStopped bool
	finishStopWatcher := func() {
		if !watcherStopped {
			watcherStopped = true
			stopAndJoinWatcher()
		}
	}

	flushPreTokenEvent := func() (committed bool, err error) {
		if len(dataLines) == 0 {
			return false, nil
		}
		payload := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		pendingDataBytes = 0
		if payload == "" {
			return false, nil
		}
		if payload == "[DONE]" {
			res.scanner = nil
			return false, errRoutedPreTokenEOF
		}
		meta, parseErr := normalizeRoutedSSEChunkWithStateAndLogprobs([]byte(payload), canonicalModel, gatewayRespID, keepStructuredThinking, allowLogprobs, res.sawReasoningDelta, res.sawVisibleDelta, res.sawFinishReason)
		if parseErr != nil {
			return false, parseErr
		}
		if meta.hasReasoningDelta {
			res.sawReasoningDelta = true
		}
		if meta.hasVisibleDelta {
			res.sawVisibleDelta = true
		}
		if meta.finishReason != "" {
			res.sawFinishReason = true
		}
		if meta.errStatus != 0 {
			res.isSSEError = true
			if meta.errStatus == http.StatusTooManyRequests {
				res.isRateLimitError = true
			}
			return false, errRoutedUpstreamErrorPayload
		}
		if anthropicSingleChoice {
			if meta.choiceCount > 1 {
				return false, errRoutedStreamAdapterInvalid
			}
			if meta.finishReason != "" {
				if _, err := anthropicStopReasonStrict(meta.finishReason, meta.hasToolCalls); err != nil {
					return false, errRoutedStreamAdapterInvalid
				}
			}
		}
		if meta.hasUsage && (meta.promptTok > 0 || meta.compTok > 0) {
			if meta.promptTok > res.promptTok {
				res.promptTok = meta.promptTok
			}
			if meta.cachedPromptTok > res.cachedPromptTok {
				res.cachedPromptTok = meta.cachedPromptTok
			}
			if res.cachedPromptTok > res.promptTok {
				res.cachedPromptTok = res.promptTok
			}
			if meta.cacheCreationTok > res.cacheCreationTok {
				res.cacheCreationTok = meta.cacheCreationTok
			}
			if res.cacheCreationTok > res.promptTok-res.cachedPromptTok {
				res.cacheCreationTok = res.promptTok - res.cachedPromptTok
			}
			if meta.visualTok > res.visualTok {
				res.visualTok = meta.visualTok
			}
			if meta.compTok > res.compTok {
				res.compTok = meta.compTok
			}
			if maxOutputTokens > 0 && meta.compTok > maxOutputTokens {
				res.overOutputCap = true
				res.compTok = maxOutputTokens
			}
			res.sawUsage = true
		}
		if meta.hasContent {
			res.hasContent = true
		}
		// Empty choices: [] without usage is a metadata heartbeat; drop pre-token
		// so downstream adapters never choke on an empty non-usage frame after 200 commit.
		if meta.choiceCount == 0 && !meta.hasUsage && !meta.hasContent && meta.finishReason == "" {
			return false, nil
		}
		if meta.hasContent || meta.finishReason != "" {
			// Stop and join timer watcher BEFORE accepting the stream so a racing
			// TTFT timeout cannot close body after returning it to caller.
			finishStopWatcher()
			if timedOut.Load() {
				res.isTTFTTimeout = true
				return false, errRoutedPreTokenTimeout
			}
			if upCtx != nil && upCtx.Err() != nil {
				return false, upCtx.Err()
			}
			res.firstChunk = meta.cleanChunk
			res.ttft = time.Since(wallStart)
			return true, nil
		}
		if len(res.bufferedChunks) >= maxBufferedChunks || bufferedBytes+len(meta.cleanChunk) > maxBufferedBytes {
			return false, errRoutedPreTokenBufferOverflow
		}
		res.bufferedChunks = append(res.bufferedChunks, meta.cleanChunk)
		bufferedBytes += len(meta.cleanChunk)
		return false, nil
	}

	var scanErr error
	for {
		rawLine, readErr := res.scanner.ReadLine()
		if readErr != nil && readErr != io.EOF {
			scanErr = readErr
			break
		}
		if readErr == io.EOF && len(rawLine) == 0 {
			break
		}
		if timedOut.Load() {
			finishStopWatcher()
			res.isTTFTTimeout = true
			return res, errRoutedPreTokenTimeout
		}
		if upCtx != nil && upCtx.Err() != nil {
			finishStopWatcher()
			return res, upCtx.Err()
		}
		if res.lr.N <= 0 {
			finishStopWatcher()
			return res, errRoutedStreamByteCap
		}
		line := strings.TrimRight(string(rawLine), "\r\n")
		if line == "" {
			committed, fErr := flushPreTokenEvent()
			if fErr != nil {
				finishStopWatcher()
				return res, fErr
			}
			if committed {
				return res, nil
			}
			if readErr == io.EOF {
				break
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			commentBytes += len(line) + 1
			if commentBytes > maxPreTokenKeepaliveBytes {
				finishStopWatcher()
				return res, errRoutedPreTokenBufferOverflow
			}
			if readErr == io.EOF {
				break
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			val := strings.TrimPrefix(line, "data:")
			val = strings.TrimPrefix(val, " ")
			pendingDataBytes += len(val) + 1
			if bufferedBytes+pendingDataBytes > maxBufferedBytes {
				finishStopWatcher()
				return res, errRoutedPreTokenBufferOverflow
			}
			dataLines = append(dataLines, val)
			if readErr == io.EOF {
				break
			}
			continue
		}
		commentBytes += len(line) + 1
		if commentBytes > maxPreTokenKeepaliveBytes {
			finishStopWatcher()
			return res, errRoutedPreTokenBufferOverflow
		}
		if readErr == io.EOF {
			break
		}
	}

	finishStopWatcher()
	if timedOut.Load() {
		res.isTTFTTimeout = true
		return res, errRoutedPreTokenTimeout
	}
	if upCtx != nil && upCtx.Err() != nil {
		return res, upCtx.Err()
	}
	if scanErr != nil {
		return res, scanErr
	}
	if res.lr.N <= 0 {
		return res, errRoutedStreamByteCap
	}
	committed, fErr := flushPreTokenEvent()
	if fErr != nil {
		return res, fErr
	}
	if committed {
		return res, nil
	}
	return res, errRoutedPreTokenEOF
}

type hedgedStreamOutcome struct {
	target          routedUpstreamTarget
	resp            *http.Response
	probe           routedPreTokenProbeResult
	reqErr          error
	httpStatus      int
	errBody         []byte
	retryAfter      time.Duration
	probeErr        error
	elapsed         time.Duration
	wroteRequest    bool
	upstreamStarted bool
}

// tryHedgedStreamPair races primary against a strictly verified model-equivalent
// secondary upstream if primary does not produce a meaningful first token within
// hedgeDelay. Non-equivalent targets are never hedged. Returns cancelWin for caller
// cleanup after streaming completes so the winning request context stays alive
// until resp.Body finishes.
func (s *Server) tryHedgedStreamPair(
	upCtx context.Context,
	r *http.Request,
	rawBody []byte,
	remoteImageCache map[string]string,
	chat chatRequest,
	modelCfg config.RouterBackendModelConfig,
	primary, secondary routedUpstreamTarget,
	primaryBody []byte,
	primaryUpstreamID string,
	effectiveMaxTokens int64,
	maxStreamBytes int64,
	cacheScope string,
	// cacheSalt gives the prompt-cache salt for an attempt's cache key
	// ("" when the hold froze no cache-write rate, so no breakpoint is
	// forwarded).
	cacheSalt func(cacheKey string) string,
	now time.Time,
	hedgeDelay time.Duration,
	gatewayRespID string,
	ttftPrimary, ttftSecondary time.Duration,
	anthropicSingleChoice bool,
	hasHedgedResult *bool,
) (win *hedgedStreamOutcome, cancelWin func(), failPrimary, failSecondary *hedgedStreamOutcome) {
	if !areTargetsModelEquivalent(modelCfg, primary, secondary) {
		*hasHedgedResult = false
		return nil, nil, nil, nil
	}
	*hasHedgedResult = true

	maxBufChunks, maxBufBytes := s.routerBackend.effectivePreTokenLimits()

	runAttempt := func(ctx context.Context, target routedUpstreamTarget, ttft time.Duration) *hedgedStreamOutcome {
		out := &hedgedStreamOutcome{target: target}
		start := time.Now()
		bodyBytes := primaryBody
		if target.upstreamID != primaryUpstreamID {
			var nativeHints *anthropicNativeHints
			if adapter := anthropicMessagesAdapterFromContext(r.Context()); adapter != nil {
				nativeHints = adapter.nativeHints.Load()
			}
			attemptCacheKey := s.routerBackend.cacheKeyFor(cacheScope, target.upstreamID, now)
			rebuilt, err := buildRoutedRequestPayloadWithHints(rawBody, chat, modelCfg, target.upstreamID, effectiveMaxTokens, attemptCacheKey, nativeHints, cacheSalt(attemptCacheKey))
			if err == nil && modelCfg.EffectiveInlineRemoteImageURLs() {
				rebuilt, err = applyCachedRoutedRemoteImages(rebuilt, remoteImageCache)
			}
			if err == nil && !modelCfg.AllowRemoteImageURLs {
				err = assertNoRawRemoteImageURLs(rebuilt)
			}
			if err == nil && !requestBodyReleaseFrom(r.Context()).chargeCopy(int64(len(rebuilt))) {
				// This leg's own payload does not fit the request-body
				// budget: the leg is not sent, the other one runs alone.
				err = errRequestBodyBudget
			}
			if err != nil {
				out.reqErr = err
				return out
			}
			bodyBytes = rebuilt
		}
		client := s.routerBackend.client
		if target.headerTimeout > 0 {
			client = s.routerBackend.clientForAttempt(target.headerTimeout, true)
		}
		var sent routedSendState
		req, err := newRoutedChatRequest(ctx, target, bodyBytes, true, &sent)
		if err != nil {
			out.reqErr = err
			return out
		}
		s.routerBackend.gzipRelayRequest(req, target, bodyBytes)
		resp, doErr := client.Do(req)
		out.wroteRequest = sent.wrote.Load()
		out.elapsed = time.Since(start)
		if doErr != nil {
			if ctx.Err() == nil && sent.interrupted() {
				out.httpStatus = http.StatusRequestTimeout
				return out
			}
			out.reqErr = doErr
			return out
		}
		if resp.StatusCode != http.StatusOK {
			out.httpStatus = resp.StatusCode
			out.retryAfter = parseRetryAfterDuration(resp.Header.Get("Retry-After"), s.now().UTC())
			if resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusRequestEntityTooLarge || resp.StatusCode == http.StatusUnprocessableEntity {
				out.errBody, _ = io.ReadAll(io.LimitReader(resp.Body, 64<<10))
			} else {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			}
			_ = resp.Body.Close()
			return out
		}
		out.upstreamStarted = true
		allowLogprobs := modelCfg.EffectiveLogprobs() && routedPayloadRequestsLogprobs(bodyBytes)
		probeRes, probeErr := probeRoutedSSEPreTokenWithLogprobs(
			ctx,
			resp.Body,
			ttft,
			start,
			chat.Model,
			gatewayRespID,
			effectiveMaxTokens,
			maxStreamBytes,
			maxBufChunks,
			maxBufBytes,
			anthropicSingleChoice,
			anthropicSingleChoice && !modelCfg.DisableAnthropicNative && config.IsAnthropicClaudeModel(target.upstreamID),
			allowLogprobs,
		)
		out.elapsed = time.Since(start)
		if probeErr != nil {
			_ = resp.Body.Close()
			out.probe = probeRes
			out.probeErr = probeErr
			return out
		}
		out.resp = resp
		out.probe = probeRes
		return out
	}

	chPrimary := make(chan *hedgedStreamOutcome, 1)
	chSecondary := make(chan *hedgedStreamOutcome, 1)
	var wg sync.WaitGroup

	ctxPrimary, cancelPrimary := context.WithCancel(upCtx)
	wg.Add(1)
	go func() {
		defer wg.Done()
		chPrimary <- runAttempt(ctxPrimary, primary, ttftPrimary)
	}()

	ctxSecondary, cancelSecondary := context.WithCancel(upCtx)
	secondaryLaunched := false
	launchSecondary := func() {
		if secondaryLaunched || upCtx.Err() != nil {
			return
		}
		secondaryLaunched = true
		wg.Add(1)
		go func() {
			defer wg.Done()
			chSecondary <- runAttempt(ctxSecondary, secondary, ttftSecondary)
		}()
	}

	hedgeTimer := time.NewTimer(hedgeDelay)
	defer hedgeTimer.Stop()

	closeIdleResp := func(o *hedgedStreamOutcome) {
		if o != nil && o.resp != nil {
			_ = o.resp.Body.Close()
			o.resp = nil
		}
	}

	var pOut, sOut *hedgedStreamOutcome
	for pOut == nil || (secondaryLaunched && sOut == nil) {
		select {
		case res := <-chPrimary:
			pOut = res
			if res.resp != nil {
				cancelSecondary()
				if secondaryLaunched && sOut == nil {
					sOut = <-chSecondary
				}
				closeIdleResp(sOut)
				wg.Wait()
				if sOut != nil && errors.Is(sOut.reqErr, context.Canceled) {
					sOut = nil
				}
				return res, cancelPrimary, nil, sOut
			}
			if res.httpStatus != 0 && !isRoutedFailoverStatus(res.httpStatus, true) {
				cancelSecondary()
				if secondaryLaunched && sOut == nil {
					sOut = <-chSecondary
				}
				closeIdleResp(sOut)
				wg.Wait()
				cancelPrimary()
				return nil, nil, pOut, sOut
			}
			if !secondaryLaunched && upCtx.Err() == nil && r.Context().Err() == nil {
				hedgeTimer.Stop()
				launchSecondary()
			}
		case res := <-chSecondary:
			sOut = res
			if res.resp != nil {
				cancelPrimary()
				if pOut == nil {
					pOut = <-chPrimary
				}
				closeIdleResp(pOut)
				wg.Wait()
				if pOut != nil && errors.Is(pOut.reqErr, context.Canceled) {
					pOut = nil
				}
				return res, cancelSecondary, pOut, nil
			}
			if res.httpStatus != 0 && !isRoutedFailoverStatus(res.httpStatus, true) {
				cancelPrimary()
				if pOut == nil {
					pOut = <-chPrimary
				}
				closeIdleResp(pOut)
				wg.Wait()
				cancelSecondary()
				return nil, nil, pOut, sOut
			}
		case <-hedgeTimer.C:
			launchSecondary()
		case <-upCtx.Done():
			cancelPrimary()
			cancelSecondary()
			wg.Wait()
			if pOut == nil {
				select {
				case pOut = <-chPrimary:
				default:
				}
			}
			if sOut == nil && secondaryLaunched {
				select {
				case sOut = <-chSecondary:
				default:
				}
			}
			closeIdleResp(pOut)
			closeIdleResp(sOut)
			return nil, nil, pOut, sOut
		}
	}
	wg.Wait()
	cancelPrimary()
	cancelSecondary()
	return nil, nil, pOut, sOut
}

func sseErrorStatusCode(raw json.RawMessage) int {
	var errObj map[string]any
	if json.Unmarshal(raw, &errObj) != nil {
		return http.StatusBadGateway
	}
	if codeVal, ok := errObj["code"].(float64); ok && int(codeVal) >= 400 {
		return int(codeVal)
	}
	if stVal, ok := errObj["status"].(float64); ok && int(stVal) >= 400 {
		return int(stVal)
	}
	if codeStr, ok := errObj["code"].(string); ok {
		low := strings.ToLower(strings.TrimSpace(codeStr))
		if low == "429" || low == "rate_limit_exceeded" || strings.Contains(low, "rate_limit") {
			return http.StatusTooManyRequests
		}
	}
	if typeStr, ok := errObj["type"].(string); ok {
		low := strings.ToLower(strings.TrimSpace(typeStr))
		if low == "rate_limit_exceeded" || strings.Contains(low, "rate_limit") {
			return http.StatusTooManyRequests
		}
	}
	return http.StatusBadGateway
}
