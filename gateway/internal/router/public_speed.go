package router

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// GET /v1/speed is the public, unauthenticated speed strip for the Unlimited
// Plan landing page. It reports the rolling 24h median decode rate and the
// p50/p95 time to first token of the Unlimited Plan's covered model.
//
// What the numbers measure: model-wide timings of one served upstream
// attempt of the covered model. They pool every traffic class on that model
// (pay-as-you-go included) and every upstream leg that served it, including
// legs Unlimited traffic may not use. They exclude Unlimited slot waits, the
// slow-lane pace hold (up to paceHoldBudget) and failed failover
// attempts. They are not an Unlimited-only series.
//
// It adds no hot-path work: it reads the bounded in-memory aggregator that
// already feeds GET /v1/stats/models (aggregate reservoirs keyed by public
// model ID only; no prompts, accounts, IPs, providers or upstream hosts). The
// covered model comes from the coordinator's plans catalog
// (unlimited.covered_models), the one owner of the Unlimited model, through
// the gateway's existing 5-minute plans catalog cache. The encoded answer is
// cached for publicSpeedCacheTTL, so public traffic costs one map read and a
// copy per request at most once a minute.
const (
	publicSpeedPath = "/v1/speed"
	// publicSpeedCacheTTL is how long one encoded answer is served.
	publicSpeedCacheTTL = 60 * time.Second
	// publicSpeedErrorCacheTTL bounds coordinator lookups while the covered
	// model cannot be resolved.
	publicSpeedErrorCacheTTL = 15 * time.Second
	// publicSpeedMinSamples is the smallest reservoir that publishes a
	// metric. Below it the metric fields are omitted (never 0), so a client
	// falls back to its static numbers instead of showing a fake zero.
	publicSpeedMinSamples = 20
	// publicSpeedCatalogTimeout bounds the coordinator catalog fetch.
	publicSpeedCatalogTimeout = 2 * time.Second
)

// publicSpeedCache holds the last encoded answer. mu guards the fields only
// and is never held across the coordinator fetch: one refresh runs at a time
// (refreshing), readers that find a stale answer get it at once, and readers
// with no answer yet wait for the refresh or their own cancellation.
type publicSpeedCache struct {
	mu         sync.Mutex
	status     int
	payload    []byte
	expiresAt  time.Time
	refreshing chan struct{}
	// lastModel is the last covered model the catalog named. A failed
	// catalog lookup keeps using it, so a coordinator blip never replaces
	// live numbers with a 503. Guarded by mu.
	lastModel string
}

// publicSpeedResponse is the wire shape fetchLiveSpeedTelemetry reads.
// Metric fields are omitted, not zero, below publicSpeedMinSamples.
type publicSpeedResponse struct {
	Model       string   `json:"model"`
	MedianTokS  *float64 `json:"median_tok_s,omitempty"`
	P50TTFTMs   *int64   `json:"p50_ttft_ms,omitempty"`
	P95TTFTMs   *int64   `json:"p95_ttft_ms,omitempty"`
	WindowHours int      `json:"window_hours"`
	SampleCount int64    `json:"sample_count"`
	UpdatedAt   string   `json:"updated_at"`
}

// modelSpeedSnapshot is one model's 24h successful-request count and its
// copied TTFT and decode reservoirs.
type modelSpeedSnapshot struct {
	successCount  int64
	ttftSamples   []int64
	decodeSamples []int64 // milli-tokens/sec
}

// SpeedSnapshot copies one public model's 24h reservoirs under the read lock.
// Sorting runs in the caller, after the lock is released.
func (a *modelStatsAggregator) SpeedSnapshot(now time.Time, pubID string) modelSpeedSnapshot {
	var out modelSpeedSnapshot
	if a == nil || pubID == "" {
		return out
	}
	currentSlot := modelStatsSlot(now)
	minSlot := currentSlot - modelStatsNumBuckets + 1
	a.mu.RLock()
	defer a.mu.RUnlock()
	series := a.models[pubID]
	if series == nil {
		return out
	}
	for i := range series.buckets {
		b := &series.buckets[i]
		if b.slot == 0 || b.slot < minSlot || b.slot > currentSlot {
			continue
		}
		out.successCount += b.successCount
		out.ttftSamples = append(out.ttftSamples, b.ttftSamples...)
		out.decodeSamples = append(out.decodeSamples, b.decodeTPSSamples...)
	}
	return out
}

func buildPublicSpeedResponse(model string, snap modelSpeedSnapshot, now time.Time) publicSpeedResponse {
	resp := publicSpeedResponse{
		Model:       model,
		WindowHours: int(modelStatsWindow / time.Hour),
		SampleCount: snap.successCount,
		UpdatedAt:   now.UTC().Format(time.RFC3339),
	}
	if len(snap.ttftSamples) >= publicSpeedMinSamples {
		slices.Sort(snap.ttftSamples)
		p50 := percentileInt64(snap.ttftSamples, 0.50)
		p95 := percentileInt64(snap.ttftSamples, 0.95)
		resp.P50TTFTMs = &p50
		resp.P95TTFTMs = &p95
	}
	if len(snap.decodeSamples) >= publicSpeedMinSamples {
		slices.Sort(snap.decodeSamples)
		tps := round1(float64(percentileInt64(snap.decodeSamples, 0.50)) / 1000.0)
		if !math.IsNaN(tps) && tps > 0 {
			resp.MedianTokS = &tps
		}
	}
	return resp
}

func (s *Server) handlePublicSpeed(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !s.admitPublicStatsFeed(w, r, publicSpeedPath) {
		return
	}
	status, payload, shared := s.publicSpeedPayload(r.Context())
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Vary", "Accept-Encoding, Origin")
	switch {
	case !shared:
		// This reader stopped waiting; no edge may keep its answer.
		setNoStoreHeaders(h)
	case status == http.StatusOK:
		h.Set("Cache-Control", "public, max-age=60, s-maxage=60, stale-while-revalidate=60")
	default:
		h.Set("Cache-Control", "public, max-age=15, s-maxage=15")
	}
	if status != http.StatusOK {
		setGatewayRetryAfter(w, status, publicSpeedUnavailableCode, gatewayRetryable(publicSpeedUnavailableCode))
	}
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(payload)
}

// publicSpeedPayload returns the cached encoded answer, refreshing it at
// most once per TTL with a single in-flight refresh. While it runs, a stale
// answer is served; a reader with none waits for it or for its own context.
// shared is false only for a reader that stopped waiting: its 503 is its own
// and must not be cached by anyone.
func (s *Server) publicSpeedPayload(ctx context.Context) (status int, payload []byte, shared bool) {
	c := &s.publicSpeed
	c.mu.Lock()
	if len(c.payload) > 0 && s.now().Before(c.expiresAt) {
		status, payload = c.status, c.payload
		c.mu.Unlock()
		return status, payload, true
	}
	done := c.refreshing
	if done == nil {
		done = make(chan struct{})
		c.refreshing = done
		go s.refreshPublicSpeed(done)
	}
	if len(c.payload) > 0 {
		status, payload = c.status, c.payload
		c.mu.Unlock()
		return status, payload, true
	}
	c.mu.Unlock()
	select {
	case <-done:
		c.mu.Lock()
		defer c.mu.Unlock()
		if len(c.payload) == 0 {
			return http.StatusServiceUnavailable, publicSpeedUnavailable(), false
		}
		return c.status, c.payload, true
	case <-ctx.Done():
		return http.StatusServiceUnavailable, publicSpeedUnavailable(), false
	}
}

// refreshPublicSpeed computes one answer outside the cache lock, on its own
// context: the answer is shared, so no reader's cancellation or values reach
// it. A panic stores the unavailable answer instead of crashing the gateway
// or leaving waiters hanging.
func (s *Server) refreshPublicSpeed(done chan struct{}) {
	status, payload, ttl := http.StatusServiceUnavailable, publicSpeedUnavailable(), publicSpeedErrorCacheTTL
	defer func() {
		if rec := recover(); rec != nil {
			slog.Error("public speed refresh panicked", "panic", rec)
			status, payload, ttl = http.StatusServiceUnavailable, publicSpeedUnavailable(), publicSpeedErrorCacheTTL
		}
		c := &s.publicSpeed
		c.mu.Lock()
		c.status, c.payload, c.expiresAt = status, payload, s.now().Add(ttl)
		c.refreshing = nil
		c.mu.Unlock()
		close(done)
	}()
	status, payload, ttl = s.computePublicSpeed(context.Background(), s.now())
}

func (s *Server) computePublicSpeed(ctx context.Context, now time.Time) (int, []byte, time.Duration) {
	model, fetched := s.unlimitedSpeedModel(ctx)
	switch {
	case !fetched:
		// The catalog could not be read: keep the last covered model.
		s.publicSpeed.mu.Lock()
		model = s.publicSpeed.lastModel
		s.publicSpeed.mu.Unlock()
	default:
		// The catalog answered; an empty covered_models means no model is
		// covered, so nothing is published.
		s.publicSpeed.mu.Lock()
		s.publicSpeed.lastModel = model
		s.publicSpeed.mu.Unlock()
	}
	if model == "" {
		return http.StatusServiceUnavailable, publicSpeedUnavailable(), publicSpeedErrorCacheTTL
	}
	pubID := s.policy().PublicModelIDFor(model)
	if pubID == "" {
		pubID = model
	}
	payload, err := json.Marshal(buildPublicSpeedResponse(pubID, s.modelStats.SpeedSnapshot(now, pubID), now))
	if err != nil {
		return http.StatusServiceUnavailable, publicSpeedUnavailable(), publicSpeedErrorCacheTTL
	}
	return http.StatusOK, append(payload, '\n'), publicSpeedCacheTTL
}

// publicSpeedUnavailableCode is retryable in gatewayRetryableByCode.
const publicSpeedUnavailableCode = "speed_unavailable"

// publicSpeedUnavailable is the 503 body in writeError's envelope (message,
// type, param, code, retryable), encoded once so it can be cached.
func publicSpeedUnavailable() []byte {
	payload, _ := json.Marshal(map[string]any{"error": map[string]any{
		"message":   "Speed telemetry is temporarily unavailable",
		"type":      "api_error",
		"param":     nil,
		"code":      publicSpeedUnavailableCode,
		"retryable": gatewayRetryable(publicSpeedUnavailableCode),
	}})
	return append(payload, '\n')
}

// unlimitedSpeedModel resolves the Unlimited Plan's covered model from the
// plans catalog, reusing (and refreshing) the GET /v1/plans catalog cache.
// fetched is false only when the catalog could not be read; a read catalog
// that names no model returns ("", true).
func (s *Server) unlimitedSpeedModel(ctx context.Context) (model string, fetched bool) {
	now := s.now()
	s.plansCatalogMu.RLock()
	cached := s.plansCatalogPayload
	fresh := len(cached) > 0 && now.Before(s.plansCatalogExpiresAt)
	s.plansCatalogMu.RUnlock()
	if !fresh {
		payload, ok := s.fetchPlansCatalog(ctx)
		if !ok {
			return "", false
		}
		// Only a catalog that parses goes into the cache GET /v1/plans
		// serves; an unparseable 200 counts as a failed read.
		model, ok := unlimitedCoveredModel(payload)
		if !ok {
			return "", false
		}
		// Another writer (GET /v1/plans) may have refreshed the cache during
		// the fetch: keep its fresher entry rather than overwrite it.
		fetchedAt := s.now()
		s.plansCatalogMu.Lock()
		if len(s.plansCatalogPayload) > 0 && fetchedAt.Before(s.plansCatalogExpiresAt) {
			cached = s.plansCatalogPayload
		} else {
			s.plansCatalogPayload = payload
			s.plansCatalogExpiresAt = fetchedAt.Add(plansCatalogTTL(payload, fetchedAt))
			cached = nil
		}
		s.plansCatalogMu.Unlock()
		if cached == nil {
			return model, true
		}
	}
	return unlimitedCoveredModel(cached)
}

// fetchPlansCatalog detaches from the caller's cancellation: the answer is
// shared through the cache, so one disconnecting reader must not turn it into
// a cached 503 for everyone.
func (s *Server) fetchPlansCatalog(ctx context.Context) ([]byte, bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), publicSpeedCatalogTimeout)
	defer cancel()
	target := strings.TrimRight(s.coordinatorBuyerURL(), "/") + plansUpstreamPrefix + "catalog"
	upReq, err := newInternalUpstreamRequest(ctx, http.MethodGet, target, plansUpstreamPrefix, nil)
	if err != nil {
		return nil, false
	}
	upReq.Header.Set("Authorization", "Bearer "+s.cfg.Coordinator.UpstreamCoordinatorBearer())
	resp, err := s.client.Do(upReq)
	if err != nil {
		return nil, false
	}
	defer func() { _ = resp.Body.Close() }()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, stakeProxyMaxResult+1))
	if err != nil || len(payload) > stakeProxyMaxResult || resp.StatusCode != http.StatusOK {
		return nil, false
	}
	return payload, true
}

// unlimitedCoveredModel returns the first non-empty covered model of the
// catalog's Unlimited entry ("" if none). ok is false when the catalog does
// not parse, which counts as a failed read.
func unlimitedCoveredModel(catalog []byte) (model string, ok bool) {
	var parsed struct {
		Unlimited struct {
			CoveredModels []string `json:"covered_models"`
		} `json:"unlimited"`
	}
	if err := json.Unmarshal(catalog, &parsed); err != nil {
		return "", false
	}
	for _, m := range parsed.Unlimited.CoveredModels {
		if m = strings.TrimSpace(m); m != "" {
			return m, true
		}
	}
	return "", true
}
