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
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		if e.catalogFail.Load() {
			return responseWithBody(http.StatusInternalServerError, nil, `{"error":"down"}`), nil
		}
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}},
			`{"plans":[],"unlimited":{"covered_models":["`+publicSpeedTestModel+`"],"sales_enabled":true}}`), nil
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
	if rec := e.get(http.MethodGet); rec.Code != http.StatusOK {
		t.Fatalf("after recovery: %d %s", rec.Code, rec.Body.String())
	}
}

func TestPublicSpeedWindowExpiresOldSamples(t *testing.T) {
	e := newPublicSpeedHarness(t)
	e.record(publicSpeedTestModel, 25)
	e.advance(modelStatsWindow + modelStatsBucketDuration)
	rec := e.get(http.MethodGet)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"sample_count":0`) || strings.Contains(rec.Body.String(), "median_tok_s") {
		t.Fatalf("samples older than 24h must not count: %s", rec.Body.String())
	}
}

func TestUnlimitedCoveredModel(t *testing.T) {
	for _, tc := range []struct {
		in, want string
	}{
		{`{"unlimited":{"covered_models":["a/b","c/d"]}}`, "a/b"},
		{`{"unlimited":{"covered_models":["  ","c/d"]}}`, "c/d"},
		{`{"unlimited":{"covered_models":[]}}`, ""},
		{`{"plans":[]}`, ""},
		{`not json`, ""},
	} {
		if got := unlimitedCoveredModel([]byte(tc.in)); got != tc.want {
			t.Fatalf("unlimitedCoveredModel(%s)=%q want %q", tc.in, got, tc.want)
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
