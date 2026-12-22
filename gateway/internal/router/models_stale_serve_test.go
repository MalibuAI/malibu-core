package router

import (
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/outbound"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

// modelsCoordinator is a scripted coordinator for GET /v1/models: it answers
// 200 with a one-model list while up, status (or a malformed listing when
// status is -1) while down, and counts fetches.
type modelsCoordinator struct {
	mu      sync.Mutex
	status  int
	model   string
	fetches atomic.Int64
}

func (c *modelsCoordinator) set(status int, model string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.status, c.model = status, model
}

func (c *modelsCoordinator) client() *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v1/models" {
			return responseWithBody(http.StatusNotFound, nil, `{}`), nil
		}
		c.mu.Lock()
		status, model := c.status, c.model
		c.mu.Unlock()
		// Counted after the status is read, so a waiter on fetches knows
		// which answer this fetch gets.
		c.fetches.Add(1)
		switch {
		case status == -1:
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `not json`), nil
		case status == -2:
			return nil, errors.New("dial tcp: connection refused")
		case status == -3:
			panic("coordinator client panic")
		case status != http.StatusOK:
			return responseWithBody(status, nil, `{"error":"refused"}`), nil
		}
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}},
			`{"object":"list","data":[{"id":"`+model+`","object":"model"}]}`), nil
	})}
}

type stepClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *stepClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newModelsStaleHarness(t *testing.T) (http.Handler, *modelsCoordinator, *stepClock, string) {
	t.Helper()
	coord := &modelsCoordinator{status: http.StatusOK, model: "model-a"}
	clock := &stepClock{now: time.Date(2026, 12, 18, 6, 0, 0, 0, time.UTC)}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
	}, WithHTTPClient(coord.client()), WithNow(clock.Now))
	key := createAccountAndKey(t, store, cfg, "acct_models_stale")
	return h, coord, clock, key
}

func modelsRequest(t *testing.T, h http.Handler, bearer, demo string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("X-Real-IP", "192.0.2.10")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if demo != "" {
		req.Header.Set("X-Demo-Token", demo)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func wantListing(t *testing.T, rec *httptest.ResponseRecorder, model string, stale bool) {
	t.Helper()
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), model) {
		t.Fatalf("status %d body %s, want 200 with %s", rec.Code, rec.Body.String(), model)
	}
	if got := rec.Header().Get("X-Malibu-Stale") == "1"; got != stale {
		t.Fatalf("X-Malibu-Stale = %q, want stale=%v", rec.Header().Get("X-Malibu-Stale"), stale)
	}
	if stale && rec.Header().Get("Age") == "" {
		t.Fatal("stale listing without Age header")
	}
}

func waitFetches(t *testing.T, coord *modelsCoordinator, want int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for coord.fetches.Load() < want {
		if time.Now().After(deadline) {
			t.Fatalf("fetches = %d, want %d", coord.fetches.Load(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPublicModelsServesLastGoodWhileCoordinatorDown(t *testing.T) {
	for _, down := range []int{http.StatusServiceUnavailable, http.StatusInternalServerError, -2} {
		h, coord, clock, _ := newModelsStaleHarness(t)
		wantListing(t, modelsRequest(t, h, "", ""), "model-a", false)

		coord.set(down, "")
		clock.Advance(publicModelsCacheTTL + time.Second)
		rec := modelsRequest(t, h, "", "")
		wantListing(t, rec, "model-a", true)
		if age := rec.Header().Get("Age"); age != "6" {
			t.Fatalf("down=%d: Age = %q, want 6", down, age)
		}

		// While down, callers get the last good listing at once and the
		// coordinator is not asked again before the backoff passes.
		fetches := coord.fetches.Load()
		clock.Advance(publicModelsFailBackoff / 2)
		wantListing(t, modelsRequest(t, h, "", ""), "model-a", true)
		if got := coord.fetches.Load(); got != fetches {
			t.Fatalf("down=%d: fetches during backoff = %d, want %d", down, got, fetches)
		}

		// After the backoff a caller still gets the listing at once; one
		// background refetch picks up the recovery.
		coord.set(http.StatusOK, "model-b")
		clock.Advance(publicModelsFailBackoff)
		wantListing(t, modelsRequest(t, h, "", ""), "model-a", true)
		waitFetches(t, coord, fetches+1)
		deadline := time.Now().Add(5 * time.Second)
		for {
			rec := modelsRequest(t, h, "", "")
			if strings.Contains(rec.Body.String(), "model-b") {
				wantListing(t, rec, "model-b", false)
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("down=%d: listing never recovered: %s", down, rec.Body.String())
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
}

func TestPublicModelsRefusalsFailClosed(t *testing.T) {
	for _, refusal := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusTooManyRequests, -1} {
		h, coord, clock, key := newModelsStaleHarness(t)
		wantListing(t, modelsRequest(t, h, "", ""), "model-a", false)

		coord.set(refusal, "")
		clock.Advance(publicModelsCacheTTL + time.Second)
		if rec := modelsRequest(t, h, "", ""); rec.Code != http.StatusBadGateway {
			t.Fatalf("refusal %d: public status %d, want 502", refusal, rec.Code)
		}
		if rec := modelsRequest(t, h, key, ""); rec.Code != http.StatusBadGateway {
			t.Fatalf("refusal %d: authenticated status %d, want 502", refusal, rec.Code)
		}
	}
}

func TestPublicModelsStaleServeEndsAfterWindow(t *testing.T) {
	h, coord, clock, _ := newModelsStaleHarness(t)
	wantListing(t, modelsRequest(t, h, "", ""), "model-a", false)

	coord.set(http.StatusServiceUnavailable, "")
	clock.Advance(time.Minute)
	wantListing(t, modelsRequest(t, h, "", ""), "model-a", true)
	clock.Advance(publicModelsStaleServeWindow)
	if rec := modelsRequest(t, h, "", ""); rec.Code != http.StatusBadGateway {
		t.Fatalf("status %d after the window, want 502", rec.Code)
	}
}

func TestPublicModelsWithoutLastGoodStillFails(t *testing.T) {
	h, coord, _, _ := newModelsStaleHarness(t)
	coord.set(http.StatusServiceUnavailable, "")
	if rec := modelsRequest(t, h, "", ""); rec.Code != http.StatusBadGateway {
		t.Fatalf("status %d, want 502", rec.Code)
	}
}

func TestAuthenticatedModelsFallsBackToLastGoodPublicListing(t *testing.T) {
	h, coord, clock, key := newModelsStaleHarness(t)
	wantListing(t, modelsRequest(t, h, "", ""), "model-a", false)

	coord.set(http.StatusServiceUnavailable, "")
	clock.Advance(time.Minute)
	wantListing(t, modelsRequest(t, h, key, ""), "model-a", true)

	// Once the coordinator is known down, authenticated listings are answered
	// without another coordinator attempt until the backoff passes.
	fetches := coord.fetches.Load()
	wantListing(t, modelsRequest(t, h, key, ""), "model-a", true)
	if got := coord.fetches.Load(); got != fetches {
		t.Fatalf("authenticated fetches while down = %d, want %d", got, fetches)
	}

	clock.Advance(publicModelsStaleServeWindow)
	if rec := modelsRequest(t, h, key, ""); rec.Code != http.StatusBadGateway {
		t.Fatalf("status %d after the window, want 502", rec.Code)
	}
}

func TestDemoModelsGetNoStaleFallback(t *testing.T) {
	h, coord, clock, _ := newModelsStaleHarness(t)
	demo := issueDemoToken(t, h, "192.0.2.11")
	wantListing(t, modelsRequest(t, h, "", ""), "model-a", false)

	coord.set(http.StatusServiceUnavailable, "")
	clock.Advance(time.Minute)
	wantListing(t, modelsRequest(t, h, "", ""), "model-a", true)
	if rec := modelsRequest(t, h, "", demo); rec.Code == http.StatusOK || rec.Header().Get("X-Malibu-Stale") != "" {
		t.Fatalf("demo got status %d stale=%q, want no stale fallback", rec.Code, rec.Header().Get("X-Malibu-Stale"))
	}
}

func TestPublicModelsStaleCountersOnMetrics(t *testing.T) {
	h, coord, clock, _ := newModelsStaleHarness(t)
	wantListing(t, modelsRequest(t, h, "", ""), "model-a", false)
	coord.set(http.StatusServiceUnavailable, "")
	clock.Advance(time.Minute)
	wantListing(t, modelsRequest(t, h, "", ""), "model-a", true)
	wantListing(t, modelsRequest(t, h, "", ""), "model-a", true)

	req := httptest.NewRequest(http.MethodGet, "/admin/metrics", nil)
	req.RemoteAddr = "198.51.100.7:4000"
	req.Header.Set("Authorization", "Bearer operator-key")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	body := rec.Body.String()
	for _, want := range []string{"gateway_public_models_fetch_errors_total 1\n", "gateway_public_models_stale_served_total 2\n"} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics lack %q:\n%s", want, body)
		}
	}
}

// countingTransport records how many times it was wrapped and used.
type countingTransport struct {
	base  http.RoundTripper
	calls atomic.Int64
}

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.calls.Add(1)
	return c.base.RoundTrip(r)
}

func TestCoordinatorBillingTransportWrapperWrapsBillingClient(t *testing.T) {
	for _, withTLS := range []bool{false, true} {
		var seenBase http.RoundTripper
		var wrapped *countingTransport
		wrap := func(base http.RoundTripper) http.RoundTripper {
			seenBase = base
			wrapped = &countingTransport{base: base}
			return wrapped
		}
		opts := []Option{WithCoordinatorBillingTransportWrapper(wrap)}
		if withTLS {
			opts = append(opts, WithCoordinatorTLSConfig(&tls.Config{MinVersion: tls.VersionTLS12}))
		}
		cfg := config.Default()
		cfg.Auth.KeyHashSecret = "test-key-hash-secret"
		cfg.Coordinator.ServiceToken = "service-token"
		cfg.Storage.DBPath = filepath.Join(t.TempDir(), "gateway.db")
		cfg.RouterBackend = config.RouterBackendConfig{Enabled: true, BaseURL: "http://127.0.0.1:1", TimeoutSeconds: 5, MaxConcurrency: 1, PerModelConcurrency: 1}
		store, err := sqlite.Open(context.Background(), cfg.Storage.DBPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		s := New(cfg, store, fakeOAuth{}, append(opts, WithNow(fixedNow))...)
		if wrapped == nil {
			t.Fatalf("tls=%v: wrapper not applied", withTLS)
		}
		if withTLS && seenBase == http.DefaultTransport {
			t.Fatalf("tls=%v: wrapper got the default transport instead of the client-certificate transport", withTLS)
		}
		if !withTLS {
			base, ok := seenBase.(*http.Transport)
			if !ok || base == http.DefaultTransport || base.MaxIdleConnsPerHost != outbound.MaxIdleConnsPerHost {
				t.Fatalf("tls=%v: wrapper base = %T, want the pooled billing transport", withTLS, seenBase)
			}
		}
		if s.coordinatorBillingTransport != wrapped {
			t.Fatalf("tls=%v: billing transport not wrapped", withTLS)
		}
		if s.routerBackend == nil || s.routerBackend.billingClient == nil {
			t.Fatalf("tls=%v: no routed billing client", withTLS)
		}
		if s.routerBackend.billingClient.Transport != wrapped {
			t.Fatalf("tls=%v: routed billing client not wrapped", withTLS)
		}
		if s.routerBackend.billingClient.Timeout != routedBillingTimeout {
			t.Fatalf("tls=%v: billing client timeout changed", withTLS)
		}
	}
}

func TestPublicModelsBackgroundRefetchPanicDoesNotCrash(t *testing.T) {
	h, coord, clock, _ := newModelsStaleHarness(t)
	wantListing(t, modelsRequest(t, h, "", ""), "model-a", false)
	coord.set(http.StatusServiceUnavailable, "")
	clock.Advance(time.Minute)
	wantListing(t, modelsRequest(t, h, "", ""), "model-a", true)

	// The next refetch runs on its own goroutine and panics; the process
	// survives and callers keep getting the last good listing.
	fetches := coord.fetches.Load()
	coord.set(-3, "")
	clock.Advance(publicModelsFailBackoff)
	wantListing(t, modelsRequest(t, h, "", ""), "model-a", true)
	waitFetches(t, coord, fetches+1)
	coord.set(http.StatusOK, "model-b")
	clock.Advance(publicModelsFailBackoff)
	deadline := time.Now().Add(5 * time.Second)
	for {
		rec := modelsRequest(t, h, "", "")
		if strings.Contains(rec.Body.String(), "model-b") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("listing never recovered after a panicking refetch: %d %s", rec.Code, rec.Body.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}
