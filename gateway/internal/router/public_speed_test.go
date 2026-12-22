package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const publicSpeedTestModel = "test-org/speed-model"

type publicSpeedHarness struct {
	h            http.Handler
	srv          *Server
	catalogCalls atomic.Int64
	catalogFail  atomic.Bool
	catalogGate  atomic.Pointer[chan struct{}]
	catalogPanic atomic.Bool
	catalogEmpty atomic.Bool
	catalogJunk  atomic.Bool
	mu           sync.Mutex
	now          time.Time
}

func newPublicSpeedHarness(t *testing.T) *publicSpeedHarness {
	t.Helper()
	e := &publicSpeedHarness{now: time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != plansUpstreamPrefix+"catalog" {
			return responseWithBody(http.StatusNotFound, nil, `{}`), nil
		}
		e.catalogCalls.Add(1)
		if e.catalogPanic.Load() {
			panic("catalog transport panic")
		}
		if gate := e.catalogGate.Load(); gate != nil {
			select {
			case <-*gate:
			case <-r.Context().Done():
			}
		}
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		if e.catalogFail.Load() {
			return responseWithBody(http.StatusInternalServerError, nil, `{"error":"down"}`), nil
		}
		if e.catalogJunk.Load() {
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `<html>not json`), nil
		}
		covered := `["` + publicSpeedTestModel + `"]`
		if e.catalogEmpty.Load() {
			covered = `[]`
		}
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}},
			`{"plans":[],"unlimited":{"covered_models":`+covered+`,"sales_enabled":true}}`), nil
	})}
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.CORS.AllowedOrigins = []string{"https://malibu.tech"}
	}, WithHTTPClient(client), WithNow(func() time.Time {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.now
	}), func(s *Server) { e.srv = s })
	e.h = h
	return e
}

func (e *publicSpeedHarness) advance(d time.Duration) {
	e.mu.Lock()
	e.now = e.now.Add(d)
	e.mu.Unlock()
}

// settle waits until no /v1/speed refresh is in flight.
func (e *publicSpeedHarness) settle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		e.srv.publicSpeed.mu.Lock()
		busy := e.srv.publicSpeed.refreshing != nil
		e.srv.publicSpeed.mu.Unlock()
		if !busy {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("/v1/speed refresh did not finish")
}

// getFresh serves the stale answer once (kicking the refresh), waits for the
// refresh and returns the new answer.
func (e *publicSpeedHarness) getFresh(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	_ = e.get(http.MethodGet)
	e.settle(t)
	return e.get(http.MethodGet)
}

func (e *publicSpeedHarness) clock() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.now
}

// record adds n successful observations: TTFT 100,110,... ms, decode 50,51,... tok/s.
func (e *publicSpeedHarness) record(model string, n int) {
	for i := 0; i < n; i++ {
		e.srv.modelStats.recordCanonical(e.clock(), model, modelStatsObservation{
			Succeeded: true,
			TTFTMs:    100 + int64(i*10),
			DecodeTPS: 50 + float64(i),
		})
	}
}

func (e *publicSpeedHarness) get(method string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/v1/speed", nil)
	req.RemoteAddr = "192.0.2.40:1234"
	req.Header.Set("Origin", "https://malibu.tech")
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func TestPublicSpeedEndpointContractAndZeroLeakage(t *testing.T) {
	e := newPublicSpeedHarness(t)
	e.record(publicSpeedTestModel, 25)
	// Another model's traffic must not move the Unlimited model's numbers.
	for i := 0; i < 30; i++ {
		e.srv.modelStats.recordCanonical(e.clock(), "other-model", modelStatsObservation{Succeeded: true, TTFTMs: 9000, DecodeTPS: 5})
	}

	rec := e.get(http.MethodGet)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/speed status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=60, s-maxage=60, stale-while-revalidate=60" {
		t.Fatalf("Cache-Control=%q", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://malibu.tech" {
		t.Fatalf("Access-Control-Allow-Origin=%q", got)
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Fatalf("Content-Type=%q", got)
	}
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode: %v", err)
	}
	allowed := map[string]bool{"model": true, "median_tok_s": true, "p50_ttft_ms": true, "p95_ttft_ms": true, "window_hours": true, "sample_count": true, "updated_at": true}
	for k := range raw {
		if !allowed[k] {
			t.Fatalf("unexpected key %q in /v1/speed (must carry no account, provider or upstream data)", k)
		}
	}
	// 25 samples, nearest rank: p50 = 13th, p95 = 24th.
	want := map[string]any{
		"model":        publicSpeedTestModel,
		"median_tok_s": float64(62),
		"p50_ttft_ms":  float64(220),
		"p95_ttft_ms":  float64(330),
		"window_hours": float64(24),
		"sample_count": float64(25),
		"updated_at":   "2026-12-17T12:00:00Z",
	}
	for k, v := range want {
		if raw[k] != v {
			t.Fatalf("%s=%v want %v (body=%s)", k, raw[k], v, rec.Body.String())
		}
	}

	if rec := e.get(http.MethodHead); rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Fatalf("HEAD /v1/speed: %d body=%q", rec.Code, rec.Body.String())
	}
	if rec := e.get(http.MethodPost); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /v1/speed: %d", rec.Code)
	}
}

func TestPublicSpeedCachesSixtySecondsAndReusesPlansCatalog(t *testing.T) {
	e := newPublicSpeedHarness(t)
	e.record(publicSpeedTestModel, 20)
	first := e.get(http.MethodGet)
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), `"sample_count":20`) {
		t.Fatalf("first: %d %s", first.Code, first.Body.String())
	}
	e.record(publicSpeedTestModel, 10)
	e.advance(59 * time.Second)
	if again := e.get(http.MethodGet); again.Body.String() != first.Body.String() {
		t.Fatalf("within 60s the cached answer must be served:\nfirst=%s\nagain=%s", first.Body.String(), again.Body.String())
	}
	e.advance(2 * time.Second)
	if stale := e.get(http.MethodGet); stale.Body.String() != first.Body.String() {
		t.Fatalf("an expired answer is served while it refreshes: %s", stale.Body.String())
	}
	e.settle(t)
	fresh := e.get(http.MethodGet)
	if fresh.Code != http.StatusOK || !strings.Contains(fresh.Body.String(), `"sample_count":30`) {
		t.Fatalf("after 60s the answer must be recomputed: %d %s", fresh.Code, fresh.Body.String())
	}
	if n := e.catalogCalls.Load(); n != 1 {
		t.Fatalf("catalog fetches = %d, want 1 (the 5-minute plans catalog cache is reused)", n)
	}
	// GET /v1/plans now serves the catalog the speed lookup cached.
	req := httptest.NewRequest(http.MethodGet, "/v1/plans", nil)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || e.catalogCalls.Load() != 1 {
		t.Fatalf("GET /v1/plans after /v1/speed: %d calls=%d", rec.Code, e.catalogCalls.Load())
	}
}

func TestPublicSpeedOmitsMetricsBelowMinimumSamples(t *testing.T) {
	e := newPublicSpeedHarness(t)
	e.record(publicSpeedTestModel, publicSpeedMinSamples-1)
	rec := e.get(http.MethodGet)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	// Omitted, never 0 or null: the landing page's Number() check then falls
	// back to its static numbers instead of rendering a fake zero.
	for _, k := range []string{"median_tok_s", "p50_ttft_ms", "p95_ttft_ms"} {
		if _, ok := raw[k]; ok {
			t.Fatalf("%s must be omitted below %d samples: %s", k, publicSpeedMinSamples, rec.Body.String())
		}
	}
	if raw["sample_count"] != float64(publicSpeedMinSamples-1) || raw["window_hours"] != float64(24) {
		t.Fatalf("sample_count/window_hours: %s", rec.Body.String())
	}
}

func TestPublicSpeedCatalogUnavailableIs503AndBounded(t *testing.T) {
	e := newPublicSpeedHarness(t)
	e.catalogFail.Store(true)
	e.record(publicSpeedTestModel, 25)
	rec := e.get(http.MethodGet)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "speed_unavailable") {
		t.Fatalf("catalog down: %d %s", rec.Code, rec.Body.String())
	}
	var env struct {
		Error map[string]any `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("503 body: %v", err)
	}
	if env.Error["retryable"] != true || env.Error["type"] != "api_error" || env.Error["code"] != "speed_unavailable" {
		t.Fatalf("503 must use the writeError envelope with retryable=true: %s", rec.Body.String())
	}
	if _, ok := env.Error["param"]; !ok {
		t.Fatalf("503 envelope must carry param: %s", rec.Body.String())
	}
	if rec.Header().Get("Retry-After") == "" || !gatewayRetryable("speed_unavailable") {
		t.Fatalf("speed_unavailable must be retryable with Retry-After: %v", rec.Header())
	}
	if strings.Contains(rec.Body.String(), "coordinator") {
		t.Fatalf("error must not name internal services: %s", rec.Body.String())
	}
	for i := 0; i < 5; i++ {
		_ = e.get(http.MethodGet)
	}
	if n := e.catalogCalls.Load(); n != 1 {
		t.Fatalf("catalog fetches while down = %d, want 1 (error answer is cached)", n)
	}
	e.catalogFail.Store(false)
	e.advance(publicSpeedErrorCacheTTL + time.Second)
	if rec := e.getFresh(t); rec.Code != http.StatusOK {
		t.Fatalf("after recovery: %d %s", rec.Code, rec.Body.String())
	}
}

func TestPublicSpeedWindowExpiresOldSamples(t *testing.T) {
	e := newPublicSpeedHarness(t)
	e.record(publicSpeedTestModel, 25)
	e.advance(modelStatsWindow + modelStatsBucketDuration)
	rec := e.getFresh(t)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"sample_count":0`) || strings.Contains(rec.Body.String(), "median_tok_s") {
		t.Fatalf("samples older than 24h must not count: %s", rec.Body.String())
	}
}

func TestUnlimitedCoveredModel(t *testing.T) {
	for _, tc := range []struct {
		in, want string
		ok       bool
	}{
		{`{"unlimited":{"covered_models":["a/b","c/d"]}}`, "a/b", true},
		{`{"unlimited":{"covered_models":["  ","c/d"]}}`, "c/d", true},
		{`{"unlimited":{"covered_models":[]}}`, "", true},
		{`{"plans":[]}`, "", true},
		{`not json`, "", false},
	} {
		if got, ok := unlimitedCoveredModel([]byte(tc.in)); got != tc.want || ok != tc.ok {
			t.Fatalf("unlimitedCoveredModel(%s)=(%q,%v) want (%q,%v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestPublicSpeedCanceledReaderDoesNotCacheOutage(t *testing.T) {
	e := newPublicSpeedHarness(t)
	e.record(publicSpeedTestModel, 25)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest(http.MethodGet, "/v1/speed", nil).WithContext(ctx)
	req.RemoteAddr = "192.0.2.41:1234"
	e.h.ServeHTTP(httptest.NewRecorder(), req)
	if rec := e.get(http.MethodGet); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "median_tok_s") {
		t.Fatalf("a canceled first reader must not cache an outage: %d %s", rec.Code, rec.Body.String())
	}
}

func TestPublicSpeedSlowCatalogNeverBlocksReadersOnTheCacheLock(t *testing.T) {
	e := newPublicSpeedHarness(t)
	e.record(publicSpeedTestModel, 25)
	gate := make(chan struct{})
	e.catalogGate.Store(&gate)

	// Cold cache, slow catalog: concurrent readers share one fetch, and a
	// reader whose context ends stops waiting at once with an uncached 503.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	req := httptest.NewRequest(http.MethodGet, "/v1/speed", nil).WithContext(ctx)
	req.RemoteAddr = "192.0.2.42:1234"
	start := time.Now()
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || time.Since(start) > time.Second {
		t.Fatalf("canceled reader during slow fetch: %d after %s", rec.Code, time.Since(start))
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("a canceled reader's 503 must not be cacheable by an edge: Cache-Control=%q", got)
	}
	var wg sync.WaitGroup
	codes := make(chan int, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes <- e.get(http.MethodGet).Code
		}()
	}
	time.Sleep(20 * time.Millisecond)
	close(gate)
	wg.Wait()
	close(codes)
	for code := range codes {
		if code != http.StatusOK {
			t.Fatalf("waiting reader got %d", code)
		}
	}
	if n := e.catalogCalls.Load(); n != 1 {
		t.Fatalf("catalog fetches = %d, want 1 shared refresh", n)
	}

	// Warm cache, catalog expired and slow again: readers get the stale
	// answer immediately instead of queueing behind the refresh.
	first := e.get(http.MethodGet)
	slow := make(chan struct{})
	e.catalogGate.Store(&slow)
	e.advance(plansCatalogCacheTTL + time.Second)
	for i := 0; i < 5; i++ {
		start := time.Now()
		rec := e.get(http.MethodGet)
		if rec.Code != http.StatusOK || rec.Body.String() != first.Body.String() || time.Since(start) > 200*time.Millisecond {
			t.Fatalf("stale read during slow refresh: %d after %s", rec.Code, time.Since(start))
		}
	}
	close(slow)
	e.settle(t)
	if n := e.catalogCalls.Load(); n != 2 {
		t.Fatalf("catalog fetches = %d, want 2 (one per expired catalog)", n)
	}
}

func TestPublicSpeedRefreshPanicIsContainedAndReleasesWaiters(t *testing.T) {
	e := newPublicSpeedHarness(t)
	e.record(publicSpeedTestModel, 25)
	e.catalogPanic.Store(true)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- e.get(http.MethodGet) }()
	select {
	case rec := <-done:
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "speed_unavailable") {
			t.Fatalf("panicking refresh: %d %s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Cache-Control"); got != "public, max-age=15, s-maxage=15" {
			t.Fatalf("panicking refresh answer Cache-Control=%q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a panicking refresh left the waiter hanging")
	}
	e.settle(t)
	e.catalogPanic.Store(false)
	e.advance(publicSpeedErrorCacheTTL + time.Second)
	if rec := e.getFresh(t); rec.Code != http.StatusOK {
		t.Fatalf("after the panic the next refresh must recover: %d %s", rec.Code, rec.Body.String())
	}
}

func TestPublicSpeedCatalogBlipKeepsLiveNumbers(t *testing.T) {
	e := newPublicSpeedHarness(t)
	e.record(publicSpeedTestModel, 20)
	if rec := e.get(http.MethodGet); rec.Code != http.StatusOK {
		t.Fatalf("warm: %d %s", rec.Code, rec.Body.String())
	}
	// The plans catalog cache expires and the coordinator is down: the
	// refresh keeps the last covered model and still publishes fresh numbers.
	e.catalogFail.Store(true)
	e.record(publicSpeedTestModel, 5)
	e.advance(plansCatalogCacheTTL + time.Second)
	rec := e.getFresh(t)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"sample_count":25`) {
		t.Fatalf("a catalog failure must not replace live numbers with a 503: %d %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=60, s-maxage=60, stale-while-revalidate=60" {
		t.Fatalf("Cache-Control=%q", got)
	}
	if n := e.catalogCalls.Load(); n != 2 {
		t.Fatalf("catalog fetches = %d, want 2", n)
	}
}

func TestPublicSpeedEmptyCoveredModelsPublishesNothing(t *testing.T) {
	e := newPublicSpeedHarness(t)
	e.record(publicSpeedTestModel, 25)
	if rec := e.get(http.MethodGet); rec.Code != http.StatusOK {
		t.Fatalf("warm: %d %s", rec.Code, rec.Body.String())
	}
	// The catalog answers 200 but covers no model: the last model is not
	// reused, so no model and no metrics are published.
	e.catalogEmpty.Store(true)
	e.advance(plansCatalogCacheTTL + time.Second)
	rec := e.getFresh(t)
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "median_tok_s") || strings.Contains(rec.Body.String(), publicSpeedTestModel) {
		t.Fatalf("empty covered_models must publish no model or metrics: %d %s", rec.Code, rec.Body.String())
	}
	// A later fetch failure must not resurrect the old model either.
	e.catalogEmpty.Store(false)
	e.catalogFail.Store(true)
	e.advance(plansCatalogCacheTTL + time.Second)
	if rec := e.getFresh(t); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("after an empty catalog, a failed fetch must not reuse the old model: %d %s", rec.Code, rec.Body.String())
	}
}

func TestPublicSpeedUnparseableCatalogIsNotCachedForPlans(t *testing.T) {
	e := newPublicSpeedHarness(t)
	e.record(publicSpeedTestModel, 25)
	if rec := e.get(http.MethodGet); rec.Code != http.StatusOK {
		t.Fatalf("warm: %d %s", rec.Code, rec.Body.String())
	}
	// A 200 with an unparseable body is a failed read: the last model keeps
	// the numbers live, and the junk never reaches the GET /v1/plans cache.
	e.catalogJunk.Store(true)
	e.advance(plansCatalogCacheTTL + time.Second)
	if rec := e.getFresh(t); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "median_tok_s") {
		t.Fatalf("unparseable catalog must keep the last model: %d %s", rec.Code, rec.Body.String())
	}
	e.srv.plansCatalogMu.RLock()
	cached := string(e.srv.plansCatalogPayload)
	e.srv.plansCatalogMu.RUnlock()
	if strings.Contains(cached, "not json") {
		t.Fatalf("unparseable catalog was written to the shared plans cache: %q", cached)
	}
}
