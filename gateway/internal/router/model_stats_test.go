package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func TestModelStatsMinimumObservationFloorsAndPercentiles(t *testing.T) {
	agg := newModelStatsAggregator()
	base := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)

	// 4 samples: below uptime floor (5) and latency floor (10).
	for i := 0; i < 4; i++ {
		agg.Record(base, modelStatsObservation{
			Model:              "qwen3-8b",
			Succeeded:          true,
			TTFTMs:             100 + int64(i*10),
			DecodeTPS:          80.0,
			PromptTokens:       1000,
			CachedPromptTokens: 500,
		})
	}
	snap := agg.Snapshot(base)
	entry, ok := snap.Models["qwen3-8b"]
	if !ok {
		t.Fatal("expected qwen3-8b entry")
	}
	if entry.SampleCount24h != 4 {
		t.Fatalf("sample_count_24h=%d want 4", entry.SampleCount24h)
	}
	if entry.Uptime24hPct != nil || entry.CacheHitRatePct != nil || entry.TTFTP50Ms != nil || entry.TTFTP95Ms != nil || entry.DecodeTokPerSP50 != nil {
		t.Fatalf("expected all metrics nil below floor, got %+v", entry)
	}

	// 5th sample (a failure): meets uptime floor (5), still below percentile floor (10).
	agg.Record(base, modelStatsObservation{
		Model:     "malibu/qwen3-8b",
		Succeeded: false,
	})
	snap = agg.Snapshot(base)
	entry = snap.Models["qwen3-8b"]
	if entry.SampleCount24h != 5 {
		t.Fatalf("sample_count_24h=%d want 5", entry.SampleCount24h)
	}
	if entry.Uptime24hPct == nil || *entry.Uptime24hPct != 80.0 {
		t.Fatalf("uptime_24h_pct=%v want 80.0", entry.Uptime24hPct)
	}
	if entry.CacheHitRatePct == nil || *entry.CacheHitRatePct != 50.0 {
		t.Fatalf("cache_hit_rate_pct=%v want 50.0", entry.CacheHitRatePct)
	}
	if entry.TTFTP50Ms != nil || entry.TTFTP95Ms != nil || entry.DecodeTokPerSP50 != nil {
		t.Fatalf("expected percentiles nil below 10 latency samples, got %+v", entry)
	}

	// Add 6 more successes (total 10 latency samples: TTFT 100..190, decode 80..89).
	for i := 4; i < 10; i++ {
		agg.Record(base, modelStatsObservation{
			Model:              "qwen3-8b",
			Succeeded:          true,
			TTFTMs:             100 + int64(i*10),
			DecodeTPS:          80.0 + float64(i),
			PromptTokens:       1000,
			CachedPromptTokens: 500,
		})
	}
	snap = agg.Snapshot(base)
	entry = snap.Models["qwen3-8b"]
	if entry.SampleCount24h != 11 {
		t.Fatalf("sample_count_24h=%d want 11", entry.SampleCount24h)
	}
	if entry.TTFTP50Ms == nil || *entry.TTFTP50Ms != 140 {
		t.Fatalf("ttft_p50_ms=%v want 140", entry.TTFTP50Ms)
	}
	if entry.TTFTP95Ms == nil || *entry.TTFTP95Ms != 190 {
		t.Fatalf("ttft_p95_ms=%v want 190", entry.TTFTP95Ms)
	}
	if entry.DecodeTokPerSP50 == nil || *entry.DecodeTokPerSP50 != 84.0 {
		t.Fatalf("decode_tok_per_s_p50=%v want 84.0", entry.DecodeTokPerSP50)
	}
}

func TestModelStatsRolling24hExpiryAndBoundedReservoir(t *testing.T) {
	agg := newModelStatsAggregator()
	base := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)

	// Record 500 samples into a single 15m bucket; reservoir must stay capped at modelStatsBucketSampleCap.
	for i := 0; i < 500; i++ {
		agg.Record(base, modelStatsObservation{
			Model:              "qwen3-8b",
			Succeeded:          true,
			TTFTMs:             120 + int64(i%50),
			DecodeTPS:          75.5,
			PromptTokens:       200,
			CachedPromptTokens: 100,
		})
	}
	series := agg.models["qwen3-8b"]
	b := &series.buckets[modelStatsBucketIndex(modelStatsSlot(base))]
	if len(b.ttftSamples) != modelStatsBucketSampleCap {
		t.Fatalf("ttftSamples len=%d want %d", len(b.ttftSamples), modelStatsBucketSampleCap)
	}
	if len(b.decodeTPSSamples) != modelStatsBucketSampleCap {
		t.Fatalf("decodeTPSSamples len=%d want %d", len(b.decodeTPSSamples), modelStatsBucketSampleCap)
	}

	// 23h45m later: still inside rolling 24h window.
	inWindow := base.Add(23*time.Hour + 45*time.Minute)
	if snap := agg.Snapshot(inWindow); snap.Models["qwen3-8b"].SampleCount24h != 500 {
		t.Fatalf("expected 500 samples inside 24h window, got %d", snap.Models["qwen3-8b"].SampleCount24h)
	}

	// 24h later: bucket has rolled out of the 24h window.
	expired := base.Add(24 * time.Hour)
	if snap := agg.Snapshot(expired); len(snap.Models) != 0 {
		t.Fatalf("expected empty models after 24h expiry, got %+v", snap.Models)
	}
}

func TestModelStatsRejectsPrivatePoolAndUnknownModels(t *testing.T) {
	agg := newModelStatsAggregator()
	now := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)

	rejected := []string{
		"",
		"pool/acme/qwen3-8b",
		"pool/private-cluster/secret-model",
		"unknown-internal-slug-xyz",
		"private-vendor/secret-endpoint",
	}
	for _, m := range rejected {
		for i := 0; i < 12; i++ {
			agg.Record(now, modelStatsObservation{
				Model:     m,
				Succeeded: true,
				TTFTMs:    100,
				DecodeTPS: 50,
			})
		}
	}
	// Aliases and vendor-prefixed canonical models must collapse to clean public IDs.
	for i := 0; i < 10; i++ {
		agg.Record(now, modelStatsObservation{
			Model:     "mlx-community/Qwen3-8B-4bit",
			Succeeded: true,
			TTFTMs:    210,
			DecodeTPS: 62.5,
		})
	}
	snap := agg.Snapshot(now)
	if len(snap.Models) != 1 {
		t.Fatalf("expected exactly 1 public model, got %+v", snap.Models)
	}
	if _, ok := snap.Models["qwen3-8b"]; !ok {
		t.Fatalf("expected canonical public ID qwen3-8b, got keys %+v", snap.Models)
	}
}

func TestRecordPublicModelStatsExcludesClientErrorsPoolAndSuppressed(t *testing.T) {
	now := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)
	s := &Server{modelStats: newModelStatsAggregator()}

	// 1. Native streaming success with timing & cache hits.
	for i := 0; i < 5; i++ {
		st := newDemandTelemetryState(now.Add(-500*time.Millisecond), "req-native")
		st.setRequest(chatRequest{Model: "qwen3-8b", Stream: true}, "", "", 128)
		st.setTokenUsage(tokenUsage{PromptTokens: 1000, CachedPromptTokens: 600, CompletionTokens: 80})
		st.markTerminalOutcome(1000, 80, "ok", true)
		timing := newGatewayPhaseTiming(now.Add(-500 * time.Millisecond))
		timing.markFirstToken(now.Add(-350 * time.Millisecond)) // 150ms TTFT
		timing.providerDecodeMS = 400                           // 200 tok/s
		st.setTiming(timing, now)
		s.recordPublicModelStats(st, timing, http.StatusOK, now)
	}

	// 2. Buyer 4xx errors (400, 401, 402, 429) and client_disconnect must NOT penalize uptime.
	for _, code := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusTooManyRequests} {
		st := newDemandTelemetryState(now, "req-4xx")
		st.setRequest(chatRequest{Model: "qwen3-8b"}, "", "", 128)
		st.markGatewayFailure(code, "invalid_request")
		s.recordPublicModelStats(st, nil, code, now)
	}
	disconnect := newDemandTelemetryState(now, "req-disc")
	disconnect.setRequest(chatRequest{Model: "qwen3-8b", Stream: true}, "", "", 128)
	disconnect.markTerminalOutcome(0, 0, "client_disconnect", true)
	s.recordPublicModelStats(disconnect, nil, http.StatusOK, now)

	// 3. Pool-scoped and suppressed requests must be ignored.
	poolReq := newDemandTelemetryState(now, "req-pool")
	poolReq.setRequest(chatRequest{Model: "qwen3-8b"}, "private-pool-1", "", 128)
	poolReq.markTerminalOutcome(100, 50, "ok", true)
	s.recordPublicModelStats(poolReq, nil, http.StatusOK, now)

	suppressedReq := newDemandTelemetryState(now, "req-sup")
	suppressedReq.setRequest(chatRequest{Model: "qwen3-8b"}, "", "", 128)
	suppressedReq.suppress()
	suppressedReq.markTerminalOutcome(100, 50, "ok", true)
	s.recordPublicModelStats(suppressedReq, nil, http.StatusOK, now)

	// 4. Routed streaming success + 502 failure.
	for i := 0; i < 4; i++ {
		st := newDemandTelemetryState(now.Add(-600*time.Millisecond), "req-routed")
		st.setRoutedPath("routed")
		st.setRequest(chatRequest{Model: "gpt-6.2-astra", Stream: true}, "", "", 128)
		st.setRoutedStats(200*time.Millisecond, 500*time.Millisecond, 250, true)
		st.markTerminalOutcome(1000, 50, "ok", true)
		s.recordPublicModelStats(st, nil, http.StatusOK, now)
	}
	routedFail := newDemandTelemetryState(now, "req-routed-fail")
	routedFail.setRoutedPath("routed")
	routedFail.setRequest(chatRequest{Model: "gpt-6.2-astra", Stream: true}, "", "", 128)
	routedFail.markGatewayFailure(http.StatusBadGateway, "routed_backend_unavailable")
	s.recordPublicModelStats(routedFail, nil, http.StatusBadGateway, now)

	snap := s.modelStats.Snapshot(now)

	qwen := snap.Models["qwen3-8b"]
	if qwen.SampleCount24h != 5 {
		t.Fatalf("qwen3-8b sample_count_24h=%d want 5 (4xx/disconnect/pool/suppressed excluded)", qwen.SampleCount24h)
	}
	if qwen.Uptime24hPct == nil || *qwen.Uptime24hPct != 100.0 {
		t.Fatalf("qwen3-8b uptime_24h_pct=%v want 100.0", qwen.Uptime24hPct)
	}
	if qwen.CacheHitRatePct == nil || *qwen.CacheHitRatePct != 60.0 {
		t.Fatalf("qwen3-8b cache_hit_rate_pct=%v want 60.0", qwen.CacheHitRatePct)
	}

	routed := snap.Models["gpt-6.2-astra"]
	if routed.SampleCount24h != 5 {
		t.Fatalf("gpt-6.2-astra sample_count_24h=%d want 5", routed.SampleCount24h)
	}
	if routed.Uptime24hPct == nil || *routed.Uptime24hPct != 80.0 {
		t.Fatalf("gpt-6.2-astra uptime_24h_pct=%v want 80.0", routed.Uptime24hPct)
	}
	if routed.CacheHitRatePct == nil || *routed.CacheHitRatePct != 25.0 {
		t.Fatalf("gpt-6.2-astra cache_hit_rate_pct=%v want 25.0", routed.CacheHitRatePct)
	}
}

func TestPublicStatsModelsEndpointHTTPContractAndZeroLeakage(t *testing.T) {
	fixed := time.Date(2026, 4, 20, 15, 30, 0, 0, time.UTC)
	var srv *Server
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.CORS.AllowedOrigins = []string{"https://malibu.tech"}
	}, WithNow(func() time.Time { return fixed }), func(s *Server) { srv = s })

	for i := 0; i < 12; i++ {
		srv.modelStats.Record(fixed, modelStatsObservation{
			Model:              "mlx-community/Qwen3-8B-4bit",
			Succeeded:          true,
			TTFTMs:             150 + int64(i*5),
			DecodeTPS:          92.4,
			PromptTokens:       500,
			CachedPromptTokens: 200,
		})
	}

	// Unauthenticated GET with allowed CORS origin.
	req := httptest.NewRequest(http.MethodGet, "/v1/stats/models", nil)
	req.RemoteAddr = "192.0.2.25:1234"
	req.Header.Set("Origin", "https://malibu.tech")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/stats/models status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=30" {
		t.Fatalf("Cache-Control=%q want %q", got, "public, max-age=30")
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Fatalf("Content-Type=%q want application/json", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://malibu.tech" {
		t.Fatalf("Access-Control-Allow-Origin=%q want https://malibu.tech", got)
	}

	// Verify exact JSON schema and zero leakage of private/upstream/provider fields.
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	allowedTopKeys := map[string]bool{
		"window_seconds": true,
		"updated_at":     true,
		"min_samples":    true,
		"models":         true,
	}
	for k := range raw {
		if !allowedTopKeys[k] {
			t.Fatalf("unexpected top-level key in /v1/stats/models: %q", k)
		}
	}
	if got := raw["window_seconds"]; got != float64(86400) {
		t.Fatalf("window_seconds=%v want 86400", got)
	}
	if got := raw["updated_at"]; got != fixed.Format(time.RFC3339) {
		t.Fatalf("updated_at=%v want %s", got, fixed.Format(time.RFC3339))
	}

	modelsMap, ok := raw["models"].(map[string]any)
	if !ok {
		t.Fatalf("models field not an object: %T", raw["models"])
	}
	if _, hasRawSlug := modelsMap["mlx-community/Qwen3-8B-4bit"]; hasRawSlug {
		t.Fatal("raw artifact slug leaked into /v1/stats/models")
	}
	qwenRaw, ok := modelsMap["qwen3-8b"].(map[string]any)
	if !ok {
		t.Fatalf("expected canonical qwen3-8b entry, got %+v", modelsMap)
	}
	allowedEntryKeys := map[string]bool{
		"ttft_p50_ms":          true,
		"ttft_p95_ms":          true,
		"decode_tok_per_s_p50": true,
		"uptime_24h_pct":       true,
		"cache_hit_rate_pct":   true,
		"sample_count_24h":     true,
	}
	for k := range qwenRaw {
		if !allowedEntryKeys[k] {
			t.Fatalf("unexpected model entry key: %q", k)
		}
	}
	bodyLower := strings.ToLower(rec.Body.String())
	for _, forbidden := range []string{"provider", "upstream", "supplier", "hostname", "account", "pool/", "mlx-community"} {
		if strings.Contains(bodyLower, forbidden) {
			t.Fatalf("forbidden token %q found in /v1/stats/models payload: %s", forbidden, rec.Body.String())
		}
	}

	// HEAD returns 200 with empty body.
	headReq := httptest.NewRequest(http.MethodHead, "/v1/stats/models", nil)
	headReq.RemoteAddr = "192.0.2.25:1234"
	headRec := httptest.NewRecorder()
	h.ServeHTTP(headRec, headReq)
	if headRec.Code != http.StatusOK || headRec.Body.Len() != 0 {
		t.Fatalf("HEAD status=%d bodyLen=%d want 200/0", headRec.Code, headRec.Body.Len())
	}

	// POST returns 405 Method Not Allowed.
	postReq := httptest.NewRequest(http.MethodPost, "/v1/stats/models", nil)
	postReq.RemoteAddr = "192.0.2.25:1234"
	postRec := httptest.NewRecorder()
	h.ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status=%d want 405", postRec.Code)
	}

	// CORS preflight OPTIONS returns 204 with allowed methods.
	optReq := httptest.NewRequest(http.MethodOptions, "/v1/stats/models", nil)
	optReq.Header.Set("Origin", "https://malibu.tech")
	optReq.Header.Set("Access-Control-Request-Method", http.MethodGet)
	optRec := httptest.NewRecorder()
	h.ServeHTTP(optRec, optReq)
	if optRec.Code != http.StatusNoContent {
		t.Fatalf("OPTIONS status=%d want 204", optRec.Code)
	}
	if got := optRec.Header().Get("Access-Control-Allow-Origin"); got != "https://malibu.tech" {
		t.Fatalf("OPTIONS Access-Control-Allow-Origin=%q want https://malibu.tech", got)
	}
}

func TestModelStatsConcurrentRecordAndSnapshot(t *testing.T) {
	agg := newModelStatsAggregator()
	base := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				now := base.Add(time.Duration(i%10) * time.Minute)
				agg.Record(now, modelStatsObservation{
					Model:              "qwen3-8b",
					Succeeded:          i%10 != 0,
					TTFTMs:             100 + int64((id*i)%100),
					DecodeTPS:          50.0 + float64(i%40),
					PromptTokens:       500,
					CachedPromptTokens: 200,
				})
				if i%25 == 0 {
					_ = agg.Snapshot(now)
				}
			}
		}(g)
	}
	wg.Wait()

	snap := agg.Snapshot(base.Add(10 * time.Minute))
	if got := snap.Models["qwen3-8b"].SampleCount24h; got != 1600 {
		t.Fatalf("sample_count_24h=%d want 1600", got)
	}
}

func TestPublicModelIDForUsedInModelStats(t *testing.T) {
	if got := config.PublicModelIDFor("pool/secret/qwen3-8b"); got != "" {
		t.Fatalf("expected empty public ID for pool model, got %q", got)
	}
}

func TestRecordPublicModelStatsAliasAndNonStreamingRoutedOmitMixedTimings(t *testing.T) {
	now := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)
	s := &Server{modelStats: newModelStatsAggregator()}

	// Non-streaming routed requests record uptime and cache-hit rate without
	// mixing prefill+decode wall time into TTFT or decode tok/s.
	for i := 0; i < 12; i++ {
		st := newDemandTelemetryState(now.Add(-2*time.Second), "req-routed-nonstream")
		st.setRoutedPath("routed")
		st.setRequest(chatRequest{Model: "malibu/qwen3-8b", Stream: false}, "", "", 128)
		st.setRoutedStats(0, 0, 400, true)
		st.markTerminalOutcome(1000, 100, "ok", true)
		s.recordPublicModelStats(st, nil, http.StatusOK, now)
	}
	// A completed_without_usage routed response must not bias cache_hit_rate_pct
	// with estimated prompt tokens.
	noUsage := newDemandTelemetryState(now.Add(-1*time.Second), "req-routed-no-usage")
	noUsage.setRoutedPath("routed")
	noUsage.setRequest(chatRequest{Model: "malibu/qwen3-8b", Stream: false}, "", "", 128)
	noUsage.setRoutedStats(0, 0, 0, false)
	noUsage.markTerminalOutcome(10000, 128, "ok", true)
	s.recordPublicModelStats(noUsage, nil, http.StatusOK, now)

	// A native response without observed/verified usage must likewise not bias
	// cache_hit_rate_pct with estimated prompt tokens.
	nativeNoUsage := newDemandTelemetryState(now.Add(-1*time.Second), "req-native-no-usage")
	nativeNoUsage.setRequest(chatRequest{Model: "qwen3-8b", Stream: false}, "", "", 128)
	nativeNoUsage.markTerminalOutcome(10000, 128, "ok", true)
	s.recordPublicModelStats(nativeNoUsage, nil, http.StatusOK, now)

	snap := s.modelStats.Snapshot(now)
	entry, ok := snap.Models["qwen3-8b"]
	if !ok {
		t.Fatalf("expected canonical qwen3-8b entry from malibu/qwen3-8b alias, got %+v", snap.Models)
	}
	if entry.SampleCount24h != 14 {
		t.Fatalf("sample_count_24h=%d want 14", entry.SampleCount24h)
	}
	if entry.Uptime24hPct == nil || *entry.Uptime24hPct != 100.0 {
		t.Fatalf("uptime_24h_pct=%v want 100.0", entry.Uptime24hPct)
	}
	if entry.CacheHitRatePct == nil || *entry.CacheHitRatePct != 40.0 {
		t.Fatalf("cache_hit_rate_pct=%v want 40.0", entry.CacheHitRatePct)
	}
	if entry.TTFTP50Ms != nil || entry.TTFTP95Ms != nil || entry.DecodeTokPerSP50 != nil {
		t.Fatalf("expected nil TTFT/decode percentiles for non-streaming routed requests, got %+v", entry)
	}
}

func TestModelStatsSnapshotJSONCacheTTL(t *testing.T) {
	agg := newModelStatsAggregator()
	base := time.Date(2026, 4, 20, 12, 0, 0, 0, time.UTC)

	first, err := agg.SnapshotJSON(base)
	if err != nil {
		t.Fatalf("SnapshotJSON first: %v", err)
	}
	// Record after caching; within 30s TTL, cached payload is returned.
	agg.Record(base.Add(5*time.Second), modelStatsObservation{
		Model:     "qwen3-8b",
		Succeeded: true,
	})
	withinTTL, err := agg.SnapshotJSON(base.Add(10 * time.Second))
	if err != nil {
		t.Fatalf("SnapshotJSON withinTTL: %v", err)
	}
	if string(withinTTL) != string(first) {
		t.Fatalf("expected cached payload within 30s TTL")
	}
	// After 30s TTL, fresh payload reflects the new observation.
	afterTTL, err := agg.SnapshotJSON(base.Add(modelStatsCacheTTL))
	if err != nil {
		t.Fatalf("SnapshotJSON afterTTL: %v", err)
	}
	if !strings.Contains(string(afterTTL), `"qwen3-8b"`) {
		t.Fatalf("expected refreshed payload after TTL to include qwen3-8b, got %s", string(afterTTL))
	}
}

func TestPublicStatsModelsRecordsMessagesAndResponsesEndToEnd(t *testing.T) {
	fixed := time.Date(2026, 4, 20, 16, 0, 0, 0, time.UTC)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v1/chat/completions" {
			return responseWithBody(http.StatusNotFound, nil, `{"error":"unexpected"}`), nil
		}
		body := `{"id":"chatcmpl_e2e","object":"chat.completion","created":1,"model":"qwen3-8b",` +
			`"usage":{"prompt_tokens":100,"completion_tokens":20,"total_tokens":120},` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`
		return responseWithBody(http.StatusOK, http.Header{
			"Content-Type":                   []string{"application/json"},
			"X-MacProvider-Model":            []string{"qwen3-8b"},
			phaseTimingProviderPrefillHeader: []string{"120"},
			phaseTimingProviderDecodeHeader:  []string{"250"},
		}, body), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Features.AnthropicMessagesEnabled = true
		cfg.Features.ResponsesAPIEnabled = true
	}, WithHTTPClient(client), WithNow(func() time.Time { return fixed }))
	key := createAccountAndKey(t, store, cfg, "acct_stats_e2e")

	// Send 3 distinct requests through /v1/messages.
	for i := 0; i < 3; i++ {
		body := `{"model":"qwen3-8b","max_tokens":32,"messages":[{"role":"user","content":"msg-` + string(rune('0'+i)) + `"}]}`
		resp := postAnthropicMessages(t, h, "", body, map[string]string{"X-Api-Key": key})
		if resp.Code != http.StatusOK {
			t.Fatalf("/v1/messages[%d] status=%d body=%s", i, resp.Code, resp.Body.String())
		}
	}

	// Send 2 distinct requests through /v1/responses.
	for i := 0; i < 2; i++ {
		body := `{"model":"qwen3-8b","input":"resp-` + string(rune('0'+i)) + `","max_output_tokens":32}`
		resp := postResponses(t, h, key, body, nil)
		if resp.Code != http.StatusOK {
			t.Fatalf("/v1/responses[%d] status=%d body=%s", i, resp.Code, resp.Body.String())
		}
	}

	// Verify GET /v1/stats/models reflects all 5 end-to-end observations.
	req := httptest.NewRequest(http.MethodGet, "/v1/stats/models", nil)
	req.RemoteAddr = "192.0.2.99:1234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/stats/models status=%d body=%s", rec.Code, rec.Body.String())
	}
	var got publicModelStatsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal /v1/stats/models: %v", err)
	}
	entry, ok := got.Models["qwen3-8b"]
	if !ok {
		t.Fatalf("expected qwen3-8b in /v1/stats/models, got %+v", got.Models)
	}
	if entry.SampleCount24h != 5 {
		t.Fatalf("qwen3-8b sample_count_24h=%d want 5 (3 /v1/messages + 2 /v1/responses)", entry.SampleCount24h)
	}
	if entry.Uptime24hPct == nil || *entry.Uptime24hPct != 100.0 {
		t.Fatalf("qwen3-8b uptime_24h_pct=%v want 100.0", entry.Uptime24hPct)
	}
}
