package router

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const (
	testRateCardBody                = `{"version":"abc123","policy_version":"autotune-policy-v1","rows":{}}` + "\n"
	testRateCardSig                 = `{"key_id":"test","signature":"deadbeef"}` + "\n"
	testStatsBody                   = `{"generated_at":"2026-08-16T00:00:00Z","network":{"tokens_served_total":1}}` + "\n"
	testStatsRoutabilityBody        = `{"generated_at":"2026-08-16T00:00:00Z","summary":{"state":"operational"}}` + "\n"
	testStatsProvidersBody          = `{"generated_at":"2026-08-16T00:00:00Z","providers":[]}` + "\n"
	testStatsGenesisLeaderboardBody = `{"season":1,"generated_at":"2026-08-16T00:00:00Z","summary":{"genesis_slots_total":100,"genesis_slots_claimed":0},"nodes":[]}` + "\n"
	testStatsFlopLeaderboardBody    = `{"campaign":"FLOP Pioneer Campaign","generated_at":"2026-08-16T00:00:00Z","summary":{"total_miners":0},"miners":[]}` + "\n"
)

func TestPublicFeedsUnauthenticatedExactBytes(t *testing.T) {
	var sawAuth atomic.Bool
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.Header.Get("X-Demo-Token") != "" {
			sawAuth.Store(true)
		}
		switch {
		case r.URL.Host == "buyer.test" && r.URL.Path == "/v1/rate-card":
			return responseWithBody(http.StatusOK, http.Header{
				"Content-Type":  []string{"application/json"},
				"Cache-Control": []string{"public, max-age=300"},
				"Set-Cookie":    []string{"session=evil"},
				"Location":      []string{"https://evil.example"},
			}, testRateCardBody), nil
		case r.URL.Host == "buyer.test" && r.URL.Path == "/v1/rate-card.sig":
			return responseWithBody(http.StatusOK, http.Header{
				"Content-Type": []string{"application/json"},
			}, testRateCardSig), nil
		case r.URL.Host == "operator.test" && r.URL.Path == "/v1/stats/overview":
			return responseWithBody(http.StatusOK, http.Header{
				"Content-Type":           []string{"application/json; charset=utf-8"},
				"Cache-Control":          []string{"public, max-age=30"},
				"ETag":                   []string{`"ov-1"`},
				"X-Stats-Generated-At":   []string{"2026-08-16T00:00:00Z"},
				"X-MacProvider-Internal": []string{"strip-me"},
			}, testStatsBody), nil
		case r.URL.Host == "operator.test" && r.URL.Path == "/v1/stats/routability":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, testStatsRoutabilityBody), nil
		case r.URL.Host == "operator.test" && r.URL.Path == "/v1/stats/providers":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, testStatsProvidersBody), nil
		case r.URL.Host == "operator.test" && r.URL.Path == "/v1/stats/genesis-leaderboard":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, testStatsGenesisLeaderboardBody), nil
		case r.URL.Host == "operator.test" && r.URL.Path == "/v1/stats/flop-leaderboard":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, testStatsFlopLeaderboardBody), nil
		default:
			t.Errorf("unexpected upstream %s %s", r.Method, r.URL.String())
			return responseWithBody(http.StatusNotFound, nil, `{"error":"unexpected"}`), nil
		}
	})}
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://buyer.test"
		cfg.Coordinator.OperatorURL = "http://operator.test"
	}, WithHTTPClient(client))

	rateCard := assertStatus(t, h, http.MethodGet, "/v1/rate-card", "sk-should-not-forward", "", "192.0.2.10", http.StatusOK)
	if got := rateCard.Body.String(); got != testRateCardBody {
		t.Fatalf("rate-card body=%q want exact upstream bytes", got)
	}
	if got := rateCard.Header().Get("Cache-Control"); got != "public, max-age=300" {
		t.Fatalf("rate-card cache-control=%q", got)
	}
	if got := rateCard.Header().Get("Set-Cookie"); got != "" {
		t.Fatalf("rate-card leaked Set-Cookie=%q", got)
	}
	if got := rateCard.Header().Get("Location"); got != "" {
		t.Fatalf("rate-card leaked Location=%q", got)
	}

	sig := assertStatus(t, h, http.MethodGet, "/v1/rate-card.sig", "", "", "192.0.2.10", http.StatusOK)
	if got := sig.Body.String(); got != testRateCardSig {
		t.Fatalf("rate-card.sig body=%q want exact upstream bytes", got)
	}

	overview := assertStatus(t, h, http.MethodGet, "/v1/stats/overview", "", "", "192.0.2.10", http.StatusOK)
	if got := overview.Body.String(); got != testStatsBody {
		t.Fatalf("stats overview body=%q want exact upstream bytes", got)
	}
	if got := overview.Header().Get("X-Stats-Generated-At"); got != "2026-08-16T00:00:00Z" {
		t.Fatalf("stats generated-at=%q", got)
	}
	if got := overview.Header().Get("ETag"); got != `"ov-1"` {
		t.Fatalf("stats etag=%q", got)
	}
	if got := overview.Header().Get("X-MacProvider-Internal"); got != "" {
		t.Fatalf("stats leaked internal header %q", got)
	}

	alias := assertStatus(t, h, http.MethodGet, "/v1/network-stats", "", "", "192.0.2.10", http.StatusOK)
	if got := alias.Body.String(); got != testStatsBody {
		t.Fatalf("network-stats alias body=%q want overview bytes", got)
	}
	routability := assertStatus(t, h, http.MethodGet, "/v1/stats/routability", "sk-should-not-forward", "", "192.0.2.10", http.StatusOK)
	if got := routability.Body.String(); got != testStatsRoutabilityBody {
		t.Fatalf("stats routability body=%q want exact upstream bytes", got)
	}
	providers := assertStatus(t, h, http.MethodGet, "/v1/stats/providers", "", "", "192.0.2.10", http.StatusOK)
	if got := providers.Body.String(); got != testStatsProvidersBody {
		t.Fatalf("stats providers body=%q want exact upstream bytes", got)
	}
	genesisLB := assertStatus(t, h, http.MethodGet, "/v1/stats/genesis-leaderboard", "sk-should-not-forward", "", "192.0.2.10", http.StatusOK)
	if got := genesisLB.Body.String(); got != testStatsGenesisLeaderboardBody {
		t.Fatalf("stats genesis-leaderboard body=%q want exact upstream bytes", got)
	}
	flopLB := assertStatus(t, h, http.MethodGet, "/v1/stats/flop-leaderboard", "sk-should-not-forward", "", "192.0.2.10", http.StatusOK)
	if got := flopLB.Body.String(); got != testStatsFlopLeaderboardBody {
		t.Fatalf("stats flop-leaderboard body=%q want exact upstream bytes", got)
	}
	if sawAuth.Load() {
		t.Fatal("public feed proxy forwarded buyer credentials upstream")
	}
}

func TestPublicFeedsForwardClientIPNotCredentials(t *testing.T) {
	var rateCardReq *http.Request
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		cloned := r.Clone(r.Context())
		if r.URL.Path == "/v1/rate-card" {
			rateCardReq = cloned
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, testRateCardBody), nil
		}
		if r.URL.Path == "/v1/rate-card.sig" {
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, testRateCardSig), nil
		}
		if r.URL.Path == "/v1/stats/overview" {
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, testStatsBody), nil
		}
		t.Errorf("unexpected upstream %s", r.URL.String())
		return responseWithBody(http.StatusNotFound, nil, ""), nil
	})}
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://buyer.test"
		cfg.Coordinator.OperatorURL = "http://operator.test"
	}, WithHTTPClient(client))

	req := httptest.NewRequest(http.MethodGet, "/v1/rate-card?callback=alert", nil)
	req.Header.Set("Authorization", "Bearer sk-secret")
	req.Header.Set("Cookie", "session=secret")
	req.Header.Set("X-Demo-Token", "demo-secret")
	req.Header.Set("X-Real-IP", "203.0.113.9")
	req.RemoteAddr = "127.0.0.1:443"
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	if rateCardReq == nil {
		t.Fatal("upstream rate-card request missing")
	}
	if got := rateCardReq.URL.RawQuery; got != "" {
		t.Fatalf("forwarded query %q; public feeds must use a fixed upstream path", got)
	}
	if got := rateCardReq.Header.Get("Authorization"); got != "" {
		t.Fatalf("forwarded Authorization=%q", got)
	}
	if got := rateCardReq.Header.Get("Cookie"); got != "" {
		t.Fatalf("forwarded Cookie=%q", got)
	}
	if got := rateCardReq.Header.Get("X-Demo-Token"); got != "" {
		t.Fatalf("forwarded X-Demo-Token=%q", got)
	}
	if got := rateCardReq.Header.Get("X-Real-IP"); got != "203.0.113.9" {
		t.Fatalf("X-Real-IP=%q want client IP", got)
	}
	if got := rateCardReq.Header.Get("X-Forwarded-For"); got != "203.0.113.9" {
		t.Fatalf("X-Forwarded-For=%q want client IP", got)
	}
}

func TestPublicFeedsDoNotExposePartnerStatsRoutes(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Errorf("partner/stats leak path contacted upstream %s", r.URL.String())
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"secret":true}`), nil
	})}
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://buyer.test"
		cfg.Coordinator.OperatorURL = "http://operator.test"
	}, WithHTTPClient(client))

	for _, path := range []string{
		"/v1/stats/leaderboard",
		"/v1/stats/health",
		"/v1/stats/overview/extra",
		"/v1/stats/",
		"/v1/rate-card/extra",
	} {
		resp := assertStatus(t, h, http.MethodGet, path, "", "", "", http.StatusNotFound)
		assertErrorCode(t, resp.Body.String(), "not_found")
	}
}

func TestPublicFeedsMoneyPathStillAuthenticated(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/v1/models":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"object":"list","data":[]}`), nil
		case "/internal/routing":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{}`), nil
		default:
			t.Errorf("unexpected upstream %s", r.URL.String())
			return responseWithBody(http.StatusOK, nil, `{}`), nil
		}
	})}
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://buyer.test"
		cfg.Coordinator.OperatorURL = "http://operator.test"
	}, WithHTTPClient(client))

	resp := assertStatus(t, h, http.MethodGet, "/v1/models", "", "", "1.2.3.4", http.StatusOK)
	if !strings.Contains(resp.Body.String(), `"onboarding"`) {
		t.Fatalf("public /v1/models missing onboarding block: %s", resp.Body.String())
	}
	resp = assertStatus(t, h, http.MethodGet, "/v1/usage", "", "", "1.2.3.4", http.StatusUnauthorized)
	assertErrorCode(t, resp.Body.String(), "missing_bearer_token")
}

func TestPublicFeedsHonorPublicAPIPause(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Errorf("paused public API must not contact upstream %s", r.URL.String())
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{}`), nil
	})}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://buyer.test"
		cfg.Coordinator.OperatorURL = "http://operator.test"
		cfg.KillSwitch.AllPublicAPI = true
	}, WithHTTPClient(client))
	fullKey := createAccountAndKey(t, store, cfg, "acct_public_feeds_pause")

	for _, path := range []string{
		"/v1/rate-card",
		"/v1/rate-card.sig",
		"/v1/stats/overview",
		"/v1/network-stats",
		"/v1/models",
	} {
		key := ""
		if path == "/v1/models" {
			key = fullKey
		}
		resp := assertStatus(t, h, http.MethodGet, path, key, "", "192.0.2.10", http.StatusServiceUnavailable)
		assertErrorCode(t, resp.Body.String(), "public_api_paused")
	}
	unauthModelsResp := assertStatus(t, h, http.MethodGet, "/v1/models", "", "", "192.0.2.10", http.StatusServiceUnavailable)
	assertErrorCode(t, unauthModelsResp.Body.String(), "public_api_paused")
}

func TestPublicFeedsMethodNotAllowed(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Errorf("POST must not contact upstream %s", r.URL.String())
		return responseWithBody(http.StatusOK, nil, `{}`), nil
	})}
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://buyer.test"
		cfg.Coordinator.OperatorURL = "http://operator.test"
	}, WithHTTPClient(client))

	for _, path := range []string{"/v1/rate-card", "/v1/stats/overview", "/v1/network-stats"} {
		resp := assertStatus(t, h, http.MethodPost, path, "", "", "", http.StatusMethodNotAllowed)
		assertErrorCode(t, resp.Body.String(), "method_not_allowed")
	}
}

func TestPublicFeedsPassThroughStatsStaleAndRateLimit(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v1/stats/overview" {
			t.Errorf("unexpected upstream %s", r.URL.String())
		}
		if r.Header.Get("If-None-Match") == `"ov-1"` {
			return responseWithBody(http.StatusNotModified, http.Header{
				"ETag":          []string{`"ov-1"`},
				"Cache-Control": []string{"public, max-age=30"},
			}, ""), nil
		}
		return responseWithBody(http.StatusServiceUnavailable, http.Header{
			"Content-Type":  []string{"application/json; charset=utf-8"},
			"Retry-After":   []string{"30"},
			"Cache-Control": []string{"no-store"},
		}, `{"error":{"code":"stale","message":"snapshot stale"}}`), nil
	})}
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://buyer.test"
		cfg.Coordinator.OperatorURL = "http://operator.test"
	}, WithHTTPClient(client))

	stale := assertStatus(t, h, http.MethodGet, "/v1/stats/overview", "", "", "192.0.2.10", http.StatusServiceUnavailable)
	if !strings.Contains(stale.Body.String(), `"code":"stale"`) {
		t.Fatalf("stale body=%s want origin envelope", stale.Body.String())
	}
	if got := stale.Header().Get("Retry-After"); got != "30" {
		t.Fatalf("Retry-After=%q", got)
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/stats/overview", nil)
	req.Header.Set("If-None-Match", `"ov-1"`)
	notModified := httptest.NewRecorder()
	h.ServeHTTP(notModified, req)
	if notModified.Code != http.StatusNotModified {
		t.Fatalf("status=%d want 304 body=%s", notModified.Code, notModified.Body.String())
	}
	if notModified.Body.Len() != 0 {
		t.Fatalf("304 body=%q", notModified.Body.String())
	}
	if got := notModified.Header().Get("Content-Type"); got != "" {
		t.Fatalf("304 synthesized Content-Type=%q", got)
	}
}

func TestPublicFeedsHeadHasNoBody(t *testing.T) {
	var (
		mu      sync.Mutex
		methods []string
	)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		methods = append(methods, r.Method)
		mu.Unlock()
		return responseWithBody(http.StatusOK, http.Header{
			"Content-Type":  []string{"application/json"},
			"Cache-Control": []string{"public, max-age=30"},
		}, testStatsBody), nil
	})}
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://buyer.test"
		cfg.Coordinator.OperatorURL = "http://operator.test"
	}, WithHTTPClient(client))

	resp := assertStatus(t, h, http.MethodHead, "/v1/stats/overview", "", "", "192.0.2.10", http.StatusOK)
	if resp.Body.Len() != 0 {
		t.Fatalf("HEAD body=%q", resp.Body.String())
	}
	if got := resp.Header().Get("Cache-Control"); got != "public, max-age=30" {
		t.Fatalf("HEAD cache-control=%q", got)
	}
	if len(methods) != 1 || methods[0] != http.MethodGet {
		t.Fatalf("upstream methods=%v want GET so chi GET-only feeds still work", methods)
	}

	rateCard := assertStatus(t, h, http.MethodHead, "/v1/rate-card", "", "", "192.0.2.10", http.StatusOK)
	if rateCard.Body.Len() != 0 {
		t.Fatalf("rate-card HEAD body=%q", rateCard.Body.String())
	}
}

func TestPublicFeedsRateCardAndSigCacheTogether(t *testing.T) {
	const rotatedBody = `{"version":"rotated","policy_version":"autotune-policy-v1","rows":{}}` + "\n"
	const rotatedSig = `{"key_id":"test","signature":"cafebabe"}` + "\n"
	var (
		mu       sync.Mutex
		body     = testRateCardBody
		sig      = testRateCardSig
		pathHits = map[string]int{}
	)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		pathHits[r.URL.Path]++
		currentBody, currentSig := body, sig
		mu.Unlock()
		switch r.URL.Path {
		case "/v1/rate-card":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, currentBody), nil
		case "/v1/rate-card.sig":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, currentSig), nil
		default:
			t.Errorf("unexpected upstream %s", r.URL.String())
			return responseWithBody(http.StatusNotFound, nil, ""), nil
		}
	})}
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://buyer.test"
		cfg.Coordinator.OperatorURL = "http://operator.test"
	}, WithHTTPClient(client))

	first := assertStatus(t, h, http.MethodGet, "/v1/rate-card", "", "", "192.0.2.10", http.StatusOK)
	if first.Body.String() != testRateCardBody {
		t.Fatalf("first body=%q", first.Body.String())
	}

	mu.Lock()
	body = rotatedBody
	sig = rotatedSig
	mu.Unlock()

	cachedBody := assertStatus(t, h, http.MethodGet, "/v1/rate-card", "", "", "192.0.2.10", http.StatusOK)
	cachedSig := assertStatus(t, h, http.MethodGet, "/v1/rate-card.sig", "", "", "192.0.2.10", http.StatusOK)
	if cachedBody.Body.String() != testRateCardBody {
		t.Fatalf("cached body drifted to %q", cachedBody.Body.String())
	}
	if cachedSig.Body.String() != testRateCardSig {
		t.Fatalf("cached sig drifted to %q; body and signature must refresh as one unit", cachedSig.Body.String())
	}
	if pathHits["/v1/rate-card"] != 1 || pathHits["/v1/rate-card.sig"] != 1 {
		t.Fatalf("upstream hits=%v want one paired fetch", pathHits)
	}
}

func TestPublicFeedsCacheCollapsesRepeatReads(t *testing.T) {
	hits := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		hits++
		if r.URL.Path != "/v1/stats/overview" {
			t.Errorf("unexpected upstream %s", r.URL.String())
		}
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, testStatsBody), nil
	})}
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://buyer.test"
		cfg.Coordinator.OperatorURL = "http://operator.test"
	}, WithHTTPClient(client))

	assertStatus(t, h, http.MethodGet, "/v1/stats/overview", "", "", "192.0.2.10", http.StatusOK)
	alias := assertStatus(t, h, http.MethodGet, "/v1/network-stats", "", "", "192.0.2.10", http.StatusOK)
	if alias.Body.String() != testStatsBody {
		t.Fatalf("cached alias body=%q", alias.Body.String())
	}
	if hits != 1 {
		t.Fatalf("upstream hits=%d want 1 cached overview fetch", hits)
	}
}

func TestPublicStatsRateLimitAppliesBeforeCachePerEndpoint(t *testing.T) {
	var (
		mu       sync.Mutex
		pathHits = map[string]int{}
	)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		pathHits[r.URL.Path]++
		mu.Unlock()
		switch r.URL.Path {
		case "/v1/stats/routability":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, testStatsRoutabilityBody), nil
		case "/v1/stats/providers":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, testStatsProvidersBody), nil
		default:
			t.Errorf("unexpected upstream %s", r.URL.String())
			return responseWithBody(http.StatusNotFound, nil, ""), nil
		}
	})}
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://buyer.test"
		cfg.Coordinator.OperatorURL = "http://operator.test"
	}, WithHTTPClient(client))

	for i := 0; i < publicStatsRPM; i++ {
		resp := assertStatus(t, h, http.MethodGet, "/v1/stats/routability", "", "", "192.0.2.10", http.StatusOK)
		if got := resp.Body.String(); got != testStatsRoutabilityBody {
			t.Fatalf("routability body=%q want cached upstream bytes", got)
		}
	}
	limited := assertStatus(t, h, http.MethodGet, "/v1/stats/routability", "", "", "192.0.2.10", http.StatusTooManyRequests)
	if got := limited.Header().Get("Retry-After"); got != "60" {
		t.Fatalf("Retry-After=%q want 60", got)
	}
	if got := limited.Header().Get("Cache-Control"); got != "public, max-age=30, s-maxage=30, stale-while-revalidate=60" {
		t.Fatalf("Cache-Control=%q want public stats error row", got)
	}
	if !strings.Contains(limited.Body.String(), `"code":"rate_limited"`) {
		t.Fatalf("rate-limit body missing code: %s", limited.Body.String())
	}

	providers := assertStatus(t, h, http.MethodGet, "/v1/stats/providers", "", "", "192.0.2.10", http.StatusOK)
	if got := providers.Body.String(); got != testStatsProvidersBody {
		t.Fatalf("providers body=%q want independent endpoint success", got)
	}
	otherIP := assertStatus(t, h, http.MethodGet, "/v1/stats/routability", "", "", "192.0.2.11", http.StatusOK)
	if got := otherIP.Body.String(); got != testStatsRoutabilityBody {
		t.Fatalf("other IP routability body=%q want cached upstream bytes", got)
	}

	mu.Lock()
	defer mu.Unlock()
	if pathHits["/v1/stats/routability"] != 1 {
		t.Fatalf("routability upstream hits=%d want 1; limiter must count cached reads", pathHits["/v1/stats/routability"])
	}
	if pathHits["/v1/stats/providers"] != 1 {
		t.Fatalf("providers upstream hits=%d want 1", pathHits["/v1/stats/providers"])
	}
}

func TestPublicFeedsRejectRedirectsAndOversizedBodies(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/v1/rate-card":
			return responseWithBody(http.StatusFound, http.Header{
				"Location": []string{"https://evil.example/rate-card"},
			}, "redirect"), nil
		case "/v1/rate-card.sig":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, testRateCardSig), nil
		case "/v1/stats/overview":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(strings.Repeat("x", publicStatsMaxBytes+2))),
			}, nil
		default:
			t.Errorf("unexpected upstream %s", r.URL.String())
			return responseWithBody(http.StatusNotFound, nil, ""), nil
		}
	})}
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://buyer.test"
		cfg.Coordinator.OperatorURL = "http://operator.test"
	}, WithHTTPClient(client))

	redirect := assertStatus(t, h, http.MethodGet, "/v1/rate-card", "", "", "192.0.2.10", http.StatusBadGateway)
	assertErrorCode(t, redirect.Body.String(), "coordinator_rate_card_error")
	if got := redirect.Header().Get("Location"); got != "" {
		t.Fatalf("redirect Location leaked %q", got)
	}

	oversize := assertStatus(t, h, http.MethodGet, "/v1/stats/overview", "", "", "192.0.2.10", http.StatusBadGateway)
	assertErrorCode(t, oversize.Body.String(), "coordinator_stats_error")
}

func TestPublicFeedsAcceptsCoordinatorSizedRateCard(t *testing.T) {
	largeBody := strings.Repeat("a", publicStatsMaxBytes+1)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/v1/rate-card":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, largeBody), nil
		case "/v1/rate-card.sig":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, testRateCardSig), nil
		default:
			t.Errorf("unexpected upstream %s", r.URL.String())
			return responseWithBody(http.StatusNotFound, nil, ""), nil
		}
	})}
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://buyer.test"
		cfg.Coordinator.OperatorURL = "http://operator.test"
	}, WithHTTPClient(client))

	resp := assertStatus(t, h, http.MethodGet, "/v1/rate-card", "", "", "192.0.2.10", http.StatusOK)
	if resp.Body.String() != largeBody {
		t.Fatalf("rate-card len=%d want coordinator-valid size %d", resp.Body.Len(), len(largeBody))
	}
}

func TestPublicFeedsRejectsOversizedRateCard(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/v1/rate-card":
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(strings.Repeat("x", publicRateCardMaxBytes+2))),
			}, nil
		case "/v1/rate-card.sig":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, testRateCardSig), nil
		default:
			t.Errorf("unexpected upstream %s", r.URL.String())
			return responseWithBody(http.StatusNotFound, nil, ""), nil
		}
	})}
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://buyer.test"
		cfg.Coordinator.OperatorURL = "http://operator.test"
	}, WithHTTPClient(client))

	resp := assertStatus(t, h, http.MethodGet, "/v1/rate-card", "", "", "192.0.2.10", http.StatusBadGateway)
	assertErrorCode(t, resp.Body.String(), "coordinator_rate_card_error")
}

func TestPublicFeedsCoordinatorUnavailable(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return nil, io.ErrUnexpectedEOF
	})}
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://buyer.test"
		cfg.Coordinator.OperatorURL = "http://operator.test"
	}, WithHTTPClient(client))

	resp := assertStatus(t, h, http.MethodGet, "/v1/rate-card", "", "", "192.0.2.10", http.StatusServiceUnavailable)
	assertErrorCode(t, resp.Body.String(), "coordinator_unavailable")
}

func TestPublicFeedsCORSMatchesStatus(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, testRateCardBody), nil
	})}
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://buyer.test"
		cfg.Coordinator.OperatorURL = "http://operator.test"
	}, WithHTTPClient(client))

	req := httptest.NewRequest(http.MethodGet, "/v1/rate-card", nil)
	req.Header.Set("Origin", "https://malibu.tech")
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	if got := resp.Header().Get("Access-Control-Allow-Origin"); got != "https://malibu.tech" {
		t.Fatalf("allow-origin=%q", got)
	}
	if !strings.Contains(resp.Header().Get("Vary"), "Origin") {
		t.Fatalf("vary missing Origin: %q", resp.Header().Get("Vary"))
	}

	preflight := httptest.NewRequest(http.MethodOptions, "/v1/stats/overview", nil)
	preflight.Header.Set("Origin", "https://malibu.tech")
	preflight.Header.Set("Access-Control-Request-Method", "GET")
	preflightResp := httptest.NewRecorder()
	h.ServeHTTP(preflightResp, preflight)
	if preflightResp.Code != http.StatusNoContent {
		t.Fatalf("preflight status=%d", preflightResp.Code)
	}
	if got := preflightResp.Header().Get("Access-Control-Allow-Methods"); got != http.MethodGet {
		t.Fatalf("allow-methods=%q", got)
	}
}

func TestPublicUpstreamURLRejectsNonHTTP(t *testing.T) {
	if _, err := publicUpstreamURL("file:///etc/passwd", "/v1/rate-card"); err == nil {
		t.Fatal("file URL must be rejected")
	}
	if _, err := publicUpstreamURL("/relative", "/v1/rate-card"); err == nil {
		t.Fatal("relative URL must be rejected")
	}
	got, err := publicUpstreamURL("http://buyer.test/base", "/v1/rate-card")
	if err != nil {
		t.Fatalf("url: %v", err)
	}
	if got != "http://buyer.test/base/v1/rate-card" {
		t.Fatalf("resolved=%q", got)
	}
}

func TestAPINginxKeepsPublicFeedsOnGatewayMux(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "dist", "nginx-api.malibu.tech.conf"))
	if err != nil {
		t.Fatalf("read nginx: %v", err)
	}
	cfg := string(b)
	v1 := strings.Index(cfg, "location /v1/ {")
	if v1 < 0 {
		t.Fatal("buyer nginx missing location /v1/")
	}
	if !strings.Contains(cfg[v1:], "proxy_pass http://127.0.0.1:9443;") {
		t.Fatal("buyer /v1/ must keep proxying to the gateway")
	}
	for _, path := range []string{
		"location = /v1/rate-card",
		"location = /v1/rate-card.sig",
		"location = /v1/stats/overview",
		"location = /v1/stats/routability",
		"location = /v1/stats/models",
		"location = /v1/stats/providers",
		"location = /v1/stats/genesis-leaderboard",
		"location = /v1/stats/flop-leaderboard",
		"location = /v1/network-stats",
		"location = /v1/stats/leaderboard",
	} {
		if strings.Contains(cfg, path) {
			t.Fatalf("buyer nginx must not split public feeds off the gateway mux; found %q", path)
		}
	}
}

// SPEC-006-R008 / SPEC-005-R013 I3: the gateway holds a public rate card and
// its signature for at most 300 s, so gateway plus one client honouring the
// forwarded max-age=300 trails a coordinator price switch by at most 600 s.
func TestPublicRateCardCacheBoundIsFiveMinutes(t *testing.T) {
	for _, path := range []string{publicRateCardPath, publicRateCardSigPath} {
		if got := publicFeedCacheTTL(path); got != 300*time.Second {
			t.Fatalf("%s gateway cache TTL=%s want 300s", path, got)
		}
	}
}

func TestPublicRateCardExactIDLookupAndAliasExpansion(t *testing.T) {
	const signedBody = `{"version":"v-parity","policy_version":"autotune-policy-v1","generated_at":"2026-12-07T00:00:00Z","usd_per_million_credits":1.0,"rows":{"default":{"prompt_rate_per_mtok":13500,"prompt_cache_hit_rate_per_mtok":3375,"completion_rate_per_mtok":27000,"provider_share_bps":9000,"global_multiplier_ppm":1000000},"gpt-6.2-astra":{"prompt_rate_per_mtok":3990000,"prompt_cache_hit_rate_per_mtok":290000,"completion_rate_per_mtok":19990000,"provider_share_bps":9000,"global_multiplier_ppm":1000000},"gemini-4-neon":{"prompt_rate_per_mtok":1850000,"prompt_cache_hit_rate_per_mtok":120000,"completion_rate_per_mtok":9250000,"provider_share_bps":9000,"global_multiplier_ppm":1000000},"qwen3-8b":{"prompt_rate_per_mtok":13500,"prompt_cache_hit_rate_per_mtok":3375,"completion_rate_per_mtok":27000,"provider_share_bps":9000,"global_multiplier_ppm":1000000}}}`
	var pathHits atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.RawQuery != "" && (r.URL.Path != "/v1/rate-card" || r.URL.RawQuery != "include_routed=1") {
			t.Errorf("upstream rate-card request leaked query %q", r.URL.RawQuery)
		}
		pathHits.Add(1)
		switch r.URL.Path {
		case "/v1/rate-card":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}, "Cache-Control": []string{"public, max-age=300"}}, signedBody), nil
		case "/v1/rate-card.sig":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, testRateCardSig), nil
		default:
			return responseWithBody(http.StatusNotFound, nil, ""), nil
		}
	})}
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://buyer.test"
		cfg.Coordinator.OperatorURL = "http://operator.test"
		cfg.RouterBackend = config.RouterBackendConfig{
			Enabled:        true,
			BaseURL:        "https://router.example.invalid",
			APIKey:         "k",
			CacheKeySecret: "c",
			TimeoutSeconds: 10,
			Models: []config.RouterBackendModelConfig{
				{ID: "openai/gpt-6.2-astra", UpstreamID: "openai/gpt-6.2-astra", MaxOutputTokens: 4096, ContextWindow: 128000},
				{ID: "google/gemini-4-neon", UpstreamID: "google/gemini-4-neon", MaxOutputTokens: 4096, ContextWindow: 128000},
				{ID: "qwen/qwen3-8b", UpstreamID: "qwen/qwen3-8b", MaxOutputTokens: 4096, ContextWindow: 32768},
			},
		}
	}, WithHTTPClient(client))

	for _, tc := range []struct {
		query    string
		wantKey  string
		wantPtok float64
	}{
		{"openai/gpt-6.2-astra", "gpt-6.2-astra", 3990000},
		{"google/gemini-4-neon", "gemini-4-neon", 1850000},
		{"qwen/qwen3-8b", "qwen3-8b", 13500},
	} {
		resp := assertStatus(t, h, http.MethodGet, "/v1/rate-card?model="+tc.query, "", "", "192.0.2.10", http.StatusOK)
		var got map[string]any
		if err := json.Unmarshal(resp.Body.Bytes(), &got); err != nil {
			t.Fatalf("%s decode: %v", tc.query, err)
		}
		if got["resolved_key"] != tc.wantKey || got["model"] != tc.query {
			t.Fatalf("%s unexpected resolution metadata: %+v", tc.query, got)
		}
		rows, _ := got["rows"].(map[string]any)
		exactRow, _ := rows[tc.query].(map[string]any)
		if exactRow == nil || exactRow["prompt_rate_per_mtok"] != tc.wantPtok {
			t.Fatalf("%s exact row missing/mismatched: %+v", tc.query, got)
		}
	}

	assertStatus(t, h, http.MethodGet, "/v1/rate-card?model=does-not-exist", "", "", "192.0.2.10", http.StatusNotFound)
	headMiss := assertStatus(t, h, http.MethodHead, "/v1/rate-card?model=does-not-exist", "", "", "192.0.2.10", http.StatusNotFound)
	if headMiss.Body.Len() != 0 {
		t.Fatalf("HEAD 404 body=%q want empty", headMiss.Body.String())
	}
	headHit := assertStatus(t, h, http.MethodHead, "/v1/rate-card?model=openai/gpt-6.2-astra", "", "", "192.0.2.10", http.StatusOK)
	if headHit.Body.Len() != 0 {
		t.Fatalf("HEAD 200 body=%q want empty", headHit.Body.String())
	}
	if got := headHit.Header().Get("Cache-Control"); got != "private, max-age=60" {
		t.Fatalf("derived Cache-Control=%q want private, max-age=60", got)
	}
	longQuery := strings.Repeat("a", 300)
	longResp := assertStatus(t, h, http.MethodGet, "/v1/rate-card?model="+longQuery, "", "", "192.0.2.10", http.StatusNotFound)
	if strings.Contains(longResp.Body.String(), longQuery) {
		t.Fatalf("overlong model query should not be reflected in error message: %s", longResp.Body.String())
	}

	expanded := assertStatus(t, h, http.MethodGet, "/v1/rate-card?expand_aliases=1", "", "", "192.0.2.10", http.StatusOK)
	var expDoc struct {
		Rows map[string]json.RawMessage `json:"rows"`
	}
	if err := json.Unmarshal(expanded.Body.Bytes(), &expDoc); err != nil {
		t.Fatalf("expand_aliases decode: %v", err)
	}
	for _, key := range []string{"openai/gpt-6.2-astra", "google/gemini-4-neon", "qwen/qwen3-8b", "gpt-6.2-astra"} {
		if _, ok := expDoc.Rows[key]; !ok {
			t.Fatalf("expand_aliases missing %q in rows", key)
		}
	}

	// Unfiltered /v1/rate-card still serves the untouched signed bytes from paired cache.
	raw := assertStatus(t, h, http.MethodGet, "/v1/rate-card", "", "", "192.0.2.10", http.StatusOK)
	if raw.Body.String() != signedBody {
		t.Fatalf("unfiltered /v1/rate-card mutated signed bytes: %s", raw.Body.String())
	}
	if pathHits.Load() != 3 {
		t.Fatalf("upstream fetch count=%d want 3 (1 merged fetch cached across derived lookups + 1 paired fetch)", pathHits.Load())
	}
}

// TestPublicRateCardServesRoutedRowsFromMergedView: a model priced only in the
// coordinator's billing.routed_rate_card is visible through ?model=,
// ?expand_aliases and ?include_routed=1, while the unfiltered card stays the
// signed bytes, and no client query reaches the coordinator.
func TestPublicRateCardServesRoutedRowsFromMergedView(t *testing.T) {
	const row = `{"prompt_rate_per_mtok":3990000,"prompt_cache_hit_rate_per_mtok":290000,"completion_rate_per_mtok":19990000,"provider_share_bps":9000,"global_multiplier_ppm":1000000}`
	const defaultRow = `{"prompt_rate_per_mtok":13500,"prompt_cache_hit_rate_per_mtok":3375,"completion_rate_per_mtok":27000,"provider_share_bps":9000,"global_multiplier_ppm":1000000}`
	const signedBody = `{"version":"v-signed","policy_version":"autotune-policy-v1","generated_at":"2026-12-07T00:00:00Z","usd_per_million_credits":1.0,"rows":{"default":` + defaultRow + `}}`
	const mergedBody = `{"version":"v-merged","policy_version":"autotune-policy-v1","generated_at":"2026-12-07T00:00:00Z","usd_per_million_credits":1.0,"rows":{"default":` + defaultRow + `,"routed-only-model":` + row + `}}`
	var mu sync.Mutex
	queries := map[string]int{}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		queries[r.URL.Path+"?"+r.URL.RawQuery]++
		mu.Unlock()
		switch {
		case r.URL.Path == "/v1/rate-card" && r.URL.RawQuery == "include_routed=1":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}, "Cache-Control": []string{"no-store"}, "X-Malibu-Rate-Card-Merged": []string{"routed"}}, mergedBody), nil
		case r.URL.Path == "/v1/rate-card" && r.URL.RawQuery == "":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, signedBody), nil
		case r.URL.Path == "/v1/rate-card.sig" && r.URL.RawQuery == "":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, testRateCardSig), nil
		default:
			t.Errorf("unexpected upstream %s", r.URL.String())
			return responseWithBody(http.StatusNotFound, nil, ""), nil
		}
	})}
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://buyer.test"
		cfg.Coordinator.OperatorURL = "http://operator.test"
	}, WithHTTPClient(client))

	byModel := assertStatus(t, h, http.MethodGet, "/v1/rate-card?model=routed-only-model", "", "", "192.0.2.10", http.StatusOK)
	var got map[string]any
	if err := json.Unmarshal(byModel.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got["resolved_key"] != "routed-only-model" {
		t.Fatalf("routed-only model not resolved: %s", byModel.Body.String())
	}

	expanded := assertStatus(t, h, http.MethodGet, "/v1/rate-card?expand_aliases=1", "", "", "192.0.2.10", http.StatusOK)
	if !strings.Contains(expanded.Body.String(), `"routed-only-model"`) {
		t.Fatalf("expand_aliases misses routed row: %s", expanded.Body.String())
	}

	merged := assertStatus(t, h, http.MethodGet, "/v1/rate-card?include_routed=1&evil=1", "", "", "192.0.2.10", http.StatusOK)
	if merged.Body.String() != mergedBody {
		t.Fatalf("include_routed body=%q want merged upstream bytes", merged.Body.String())
	}
	if merged.Header().Get("X-Malibu-Rate-Card-Merged") != "routed" || merged.Header().Get("Cache-Control") != "public, max-age=60" {
		t.Fatalf("include_routed headers=%v", merged.Header())
	}
	head := assertStatus(t, h, http.MethodHead, "/v1/rate-card?include_routed=true", "", "", "192.0.2.10", http.StatusOK)
	if head.Body.Len() != 0 {
		t.Fatalf("HEAD body=%q", head.Body.String())
	}
	if head.Header().Get("Cache-Control") != "public, max-age=60" || head.Header().Get("X-Malibu-Rate-Card-Merged") != "routed" || !strings.Contains(strings.Join(head.Header().Values("Vary"), ","), "Origin") {
		t.Fatalf("HEAD include_routed headers=%v", head.Header())
	}
	// A shared cache must key on Origin (CORS) as well as Accept-Encoding.
	corsReq := httptest.NewRequest(http.MethodGet, "/v1/rate-card?include_routed=1", nil)
	corsReq.Header.Set("Origin", "https://malibu.tech")
	corsReq.Header.Set("X-Real-IP", "192.0.2.11")
	corsResp := httptest.NewRecorder()
	h.ServeHTTP(corsResp, corsReq)
	vary := strings.Join(corsResp.Header().Values("Vary"), ",")
	if corsResp.Code != http.StatusOK || !strings.Contains(vary, "Origin") || !strings.Contains(vary, "Accept-Encoding") {
		t.Fatalf("include_routed with Origin: code=%d Vary=%q", corsResp.Code, vary)
	}
	if n := strings.Count(vary, "Origin"); n != 1 {
		t.Fatalf("include_routed with Origin: Vary=%q names Origin %d times", vary, n)
	}
	// Without Origin the CORS layer adds nothing; the handler still names it.
	plainVary := strings.Join(merged.Header().Values("Vary"), ",")
	if !strings.Contains(plainVary, "Origin") || !strings.Contains(plainVary, "Accept-Encoding") {
		t.Fatalf("include_routed without Origin: Vary=%q", plainVary)
	}

	raw := assertStatus(t, h, http.MethodGet, "/v1/rate-card", "", "", "192.0.2.10", http.StatusOK)
	if raw.Body.String() != signedBody {
		t.Fatalf("unfiltered /v1/rate-card=%q want the signed bytes", raw.Body.String())
	}

	mu.Lock()
	defer mu.Unlock()
	if queries["/v1/rate-card?include_routed=1"] != 1 {
		t.Fatalf("merged fetches=%v want one cached merged fetch", queries)
	}
	for q := range queries {
		if strings.Contains(q, "evil") || strings.Contains(q, "model=") || strings.Contains(q, "expand") {
			t.Fatalf("client query forwarded upstream: %v", queries)
		}
	}
}

// TestPublicRateCardModelViewKeepsSignedVersionAndMarksRoutedRows: while
// routed rows exist, ?model= for a signed row reports the signed card's
// version (what /v1/rate-card.sig covers) and caches normally; a routed row
// reports the merged version with no-store and the unsigned marker.
func TestPublicRateCardModelViewKeepsSignedVersionAndMarksRoutedRows(t *testing.T) {
	const row = `{"prompt_rate_per_mtok":3990000,"prompt_cache_hit_rate_per_mtok":290000,"completion_rate_per_mtok":19990000,"provider_share_bps":9000,"global_multiplier_ppm":1000000}`
	const signedBody = `{"version":"v-signed","policy_version":"autotune-policy-v1","generated_at":"2026-12-07T00:00:00Z","rows":{"default":` + row + `,"signed-model":` + row + `}}`
	const mergedBody = `{"version":"v-merged","policy_version":"autotune-policy-v1","generated_at":"2026-12-07T00:00:00Z","rows":{"default":` + row + `,"signed-model":` + row + `,"routed-model":` + row + `}}`
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Path == "/v1/rate-card" && r.URL.RawQuery == "include_routed=1":
			if got := r.Header.Get("Accept"); got != "application/json" {
				t.Errorf("merged fetch Accept=%q want application/json", got)
			}
			return responseWithBody(http.StatusOK, http.Header{"X-Malibu-Rate-Card-Merged": []string{"routed"}}, mergedBody), nil
		case r.URL.Path == "/v1/rate-card":
			return responseWithBody(http.StatusOK, nil, signedBody), nil
		case r.URL.Path == "/v1/rate-card.sig":
			return responseWithBody(http.StatusOK, nil, testRateCardSig), nil
		}
		return responseWithBody(http.StatusNotFound, nil, ""), nil
	})}
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://buyer.test"
		cfg.Coordinator.OperatorURL = "http://operator.test"
	}, WithHTTPClient(client))
	decode := func(body []byte) map[string]any {
		var got map[string]any
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/rate-card?model=signed-model", nil)
	req.Header.Set("Accept", "text/evil")
	req.RemoteAddr = "192.0.2.10:1234"
	signedResp := httptest.NewRecorder()
	h.ServeHTTP(signedResp, req)
	if signedResp.Code != http.StatusOK {
		t.Fatalf("signed ?model= status=%d body=%s", signedResp.Code, signedResp.Body.String())
	}
	if v := decode(signedResp.Body.Bytes())["version"]; v != "v-signed" {
		t.Fatalf("signed row version=%v want v-signed", v)
	}
	if signedResp.Header().Get("X-Malibu-Rate-Card-Merged") != "" || signedResp.Header().Get("Cache-Control") != "private, max-age=60" {
		t.Fatalf("signed row headers=%v", signedResp.Header())
	}
	routed := assertStatus(t, h, http.MethodGet, "/v1/rate-card?model=routed-model", "", "", "192.0.2.10", http.StatusOK)
	if v := decode(routed.Body.Bytes())["version"]; v != "v-merged" {
		t.Fatalf("routed row version=%v want v-merged", v)
	}
	if routed.Header().Get("X-Malibu-Rate-Card-Merged") != "routed" || routed.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("routed row headers=%v", routed.Header())
	}
	expanded := assertStatus(t, h, http.MethodGet, "/v1/rate-card?expand_aliases=1", "", "", "192.0.2.10", http.StatusOK)
	if expanded.Header().Get("Cache-Control") != "no-store" || expanded.Header().Get("X-Malibu-Rate-Card-Merged") != "routed" {
		t.Fatalf("expand_aliases headers=%v", expanded.Header())
	}
	merged := assertStatus(t, h, http.MethodGet, "/v1/rate-card?include_routed=1", "", "", "192.0.2.10", http.StatusOK)
	if merged.Header().Get("Cache-Control") != "public, max-age=60" || merged.Header().Get("X-Malibu-Rate-Card-Merged") != "routed" {
		t.Fatalf("include_routed headers=%v want public, max-age=60 and the merged marker", merged.Header())
	}
}

// TestPublicRateCardMergedViewExpiresAt60sAndFallsBackToFreshSignedPair: the
// merged entry expires after 60 s while the signed pair is still held; if the
// merged refetch then fails, price lookups keep working from the fresh signed
// pair instead of failing (never narrower than before the merged view).
func TestPublicRateCardMergedViewExpiresAt60sAndFallsBackToFreshSignedPair(t *testing.T) {
	const row = `{"prompt_rate_per_mtok":10,"prompt_cache_hit_rate_per_mtok":1,"completion_rate_per_mtok":20,"provider_share_bps":9000,"global_multiplier_ppm":1000000}`
	const signedBody = `{"version":"v-signed","policy_version":"autotune-policy-v1","rows":{"default":` + row + `,"signed-model":` + row + `}}`
	var (
		mu          sync.Mutex
		mergedHits  int
		mergedFails bool
	)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == "/v1/rate-card" && r.URL.RawQuery == "include_routed=1":
			mergedHits++
			if mergedFails {
				return responseWithBody(http.StatusInternalServerError, nil, `{}`), nil
			}
			return responseWithBody(http.StatusOK, nil, signedBody), nil
		case r.URL.Path == "/v1/rate-card":
			return responseWithBody(http.StatusOK, nil, signedBody), nil
		case r.URL.Path == "/v1/rate-card.sig":
			return responseWithBody(http.StatusOK, nil, testRateCardSig), nil
		}
		return responseWithBody(http.StatusNotFound, nil, ""), nil
	})}
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://buyer.test"
		cfg.Coordinator.OperatorURL = "http://operator.test"
	}, WithHTTPClient(client), WithNow(func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }))
	advance := func(d time.Duration) { clockMu.Lock(); now = now.Add(d); clockMu.Unlock() }

	assertStatus(t, h, http.MethodGet, "/v1/rate-card", "", "", "192.0.2.10", http.StatusOK) // warm the signed pair
	assertStatus(t, h, http.MethodGet, "/v1/rate-card?model=signed-model", "", "", "192.0.2.11", http.StatusOK)
	advance(59 * time.Second)
	assertStatus(t, h, http.MethodGet, "/v1/rate-card?model=signed-model", "", "", "192.0.2.12", http.StatusOK)
	mu.Lock()
	if mergedHits != 1 {
		mu.Unlock()
		t.Fatalf("merged fetches before 60s=%d want 1", mergedHits)
	}
	mergedFails = true
	mu.Unlock()
	advance(2 * time.Second) // merged entry expired; signed pair (300 s) still fresh
	assertStatus(t, h, http.MethodGet, "/v1/rate-card?model=signed-model", "", "", "192.0.2.13", http.StatusOK)
	mu.Lock()
	if mergedHits != 2 {
		t.Fatalf("merged fetches after expiry=%d want 2", mergedHits)
	}
	mu.Unlock()
	// A failed fetch is remembered for 5 s: no second upstream call.
	assertStatus(t, h, http.MethodGet, "/v1/rate-card?model=signed-model", "", "", "192.0.2.14", http.StatusOK)
	mu.Lock()
	if mergedHits != 2 {
		t.Fatalf("merged fetches inside the failure window=%d want 2", mergedHits)
	}
	mu.Unlock()
	// The full view falls back to the fresh signed body, which must not be
	// shared-cacheable under the merged URL.
	fallback := assertStatus(t, h, http.MethodGet, "/v1/rate-card?include_routed=1", "", "", "192.0.2.16", http.StatusOK)
	if fallback.Body.String() != signedBody || fallback.Header().Get("Cache-Control") != "private, max-age=60" || fallback.Header().Get("X-Malibu-Rate-Card-Merged") != "" {
		t.Fatalf("include_routed fallback: body=%q headers=%v", fallback.Body.String(), fallback.Header())
	}
	mu.Lock()
	if mergedHits != 2 {
		t.Fatalf("merged fetches after the fallback read=%d want 2", mergedHits)
	}
	mu.Unlock()
	advance(6 * time.Second)
	assertStatus(t, h, http.MethodGet, "/v1/rate-card?model=signed-model", "", "", "192.0.2.15", http.StatusOK)
	mu.Lock()
	if mergedHits != 3 {
		t.Fatalf("merged fetches after the failure window=%d want 3", mergedHits)
	}
	mu.Unlock()
}

// TestPublicRateCardMergedFetchIsSharedAcrossWaiters: concurrent misses while
// the coordinator is slow share one upstream fetch, and a waiter whose request
// ends stops waiting without cancelling the fetch for the others.
func TestPublicRateCardMergedFetchIsSharedAcrossWaiters(t *testing.T) {
	const row = `{"prompt_rate_per_mtok":10,"prompt_cache_hit_rate_per_mtok":1,"completion_rate_per_mtok":20,"provider_share_bps":9000,"global_multiplier_ppm":1000000}`
	const body = `{"version":"v-merged","policy_version":"autotune-policy-v1","rows":{"default":` + row + `,"m":` + row + `}}`
	release := make(chan struct{})
	var hits atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/v1/rate-card" && r.URL.RawQuery == "include_routed=1" {
			hits.Add(1)
			<-release
			return responseWithBody(http.StatusOK, nil, body), nil
		}
		return responseWithBody(http.StatusNotFound, nil, ""), nil
	})}
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://buyer.test"
		cfg.Coordinator.OperatorURL = "http://operator.test"
	}, WithHTTPClient(client))

	// One waiter gives up early.
	ctx, cancel := context.WithCancel(context.Background())
	gaveUp := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodGet, "/v1/rate-card?include_routed=1", nil).WithContext(ctx)
		req.RemoteAddr = "192.0.2.20:1234"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		gaveUp <- rec.Code
	}()
	var wg sync.WaitGroup
	codes := make([]int, 8)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/v1/rate-card?include_routed=1", nil)
			req.RemoteAddr = fmt.Sprintf("192.0.2.%d:1234", 30+i)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			codes[i] = rec.Code
		}(i)
	}
	deadline := time.Now().Add(5 * time.Second)
	for hits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-gaveUp:
	case <-time.After(5 * time.Second):
		t.Fatal("a waiter whose request ended kept waiting on the shared fetch")
	}
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()
	for i, c := range codes {
		if c != http.StatusOK {
			t.Fatalf("waiter %d status=%d want 200", i, c)
		}
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("upstream merged fetches=%d want 1", got)
	}
}

func TestPublicUpstreamURLWithQueryReplacesQuery(t *testing.T) {
	got, err := publicUpstreamURLWithQuery("http://example-user:example-pass@buyer.test/base?x=1#f", "/v1/rate-card", "include_routed=1")
	if err != nil {
		t.Fatal(err)
	}
	if got != "http://buyer.test/base/v1/rate-card?include_routed=1" {
		t.Fatalf("url=%q", got)
	}
}

// TestPublicRateCardMergedColdCacheFallsBackToOneSignedFetch: on a cold cache,
// when the merged fetch fails, the shared fetch fetches the signed pair once
// and every concurrent waiter answers from it.
func TestPublicRateCardMergedColdCacheFallsBackToOneSignedFetch(t *testing.T) {
	const row = `{"prompt_rate_per_mtok":10,"prompt_cache_hit_rate_per_mtok":1,"completion_rate_per_mtok":20,"provider_share_bps":9000,"global_multiplier_ppm":1000000}`
	const signedBody = `{"version":"v-signed","policy_version":"autotune-policy-v1","rows":{"default":` + row + `,"signed-model":` + row + `}}`
	var mergedHits, signedHits atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Path == "/v1/rate-card" && r.URL.RawQuery == "include_routed=1":
			mergedHits.Add(1)
			time.Sleep(20 * time.Millisecond)
			return responseWithBody(http.StatusInternalServerError, nil, `{}`), nil
		case r.URL.Path == "/v1/rate-card":
			signedHits.Add(1)
			return responseWithBody(http.StatusOK, nil, signedBody), nil
		case r.URL.Path == "/v1/rate-card.sig":
			return responseWithBody(http.StatusOK, nil, testRateCardSig), nil
		}
		return responseWithBody(http.StatusNotFound, nil, ""), nil
	})}
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://buyer.test"
		cfg.Coordinator.OperatorURL = "http://operator.test"
	}, WithHTTPClient(client))
	var wg sync.WaitGroup
	codes := make([]int, 6)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/v1/rate-card?model=signed-model", nil)
			req.RemoteAddr = fmt.Sprintf("192.0.2.%d:1234", 40+i)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			codes[i] = rec.Code
		}(i)
	}
	wg.Wait()
	for i, c := range codes {
		if c != http.StatusOK {
			t.Fatalf("waiter %d status=%d want 200 from the signed fallback", i, c)
		}
	}
	if m, s := mergedHits.Load(), signedHits.Load(); m != 1 || s != 1 {
		t.Fatalf("merged fetches=%d signed fetches=%d want 1 and 1", m, s)
	}
}

// TestDiscoveryRateCardColdCachePricesRoutedRowsAndCachesMergedView: on a
// cold cache, discovery price parity reads the merged view (so a routed-only
// model is priced), stores it under the merged key, and the next pass reuses
// it without another upstream fetch.
func TestDiscoveryRateCardColdCachePricesRoutedRowsAndCachesMergedView(t *testing.T) {
	const row = `{"prompt_rate_per_mtok":10,"prompt_cache_hit_rate_per_mtok":1,"completion_rate_per_mtok":20,"provider_share_bps":9000,"global_multiplier_ppm":1000000}`
	const mergedBody = `{"version":"v-merged","policy_version":"autotune-policy-v1","rows":{"default":` + row + `,"routed-model":` + row + `}}`
	var mergedHits, other atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/v1/rate-card" && r.URL.RawQuery == "include_routed=1" {
			mergedHits.Add(1)
			return responseWithBody(http.StatusOK, http.Header{"X-Malibu-Rate-Card-Merged": {"routed"}}, mergedBody), nil
		}
		other.Add(1)
		return responseWithBody(http.StatusNotFound, nil, ""), nil
	})}
	_, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://buyer.test"
		cfg.Coordinator.OperatorURL = "http://operator.test"
	})
	srv := New(cfg, store, fakeOAuth{}, WithHTTPClient(client))
	for pass := 0; pass < 2; pass++ {
		cache, ok := srv.loadPublicRateCardCacheForDiscovery(context.Background())
		if !ok {
			t.Fatalf("pass %d: discovery could not load the rate card", pass)
		}
		if _, _, found := srv.lookupPublicRateCardRowCached(cache, "routed-model"); !found {
			t.Fatalf("pass %d: routed-only model not priced on the discovery path", pass)
		}
	}
	if m, o := mergedHits.Load(), other.Load(); m != 1 || o != 0 {
		t.Fatalf("merged fetches=%d other fetches=%d want 1 and 0", m, o)
	}
	if _, ok := srv.lookupPublicFeed(publicRateCardMergedKey); !ok {
		t.Fatal("merged view not stored under the merged key")
	}
}

// TestPublicRateCardOlderCoordinatorIgnoringIncludeRouted: a coordinator that
// predates the merged view ignores ?include_routed=1 and serves its signed
// card with no merged marker. The gateway then serves exactly the signed
// rows, with normal caching and no unsigned marker, as before the merged view.
func TestPublicRateCardOlderCoordinatorIgnoringIncludeRouted(t *testing.T) {
	const row = `{"prompt_rate_per_mtok":10,"prompt_cache_hit_rate_per_mtok":1,"completion_rate_per_mtok":20,"provider_share_bps":9000,"global_multiplier_ppm":1000000}`
	const signedBody = `{"version":"v-signed","policy_version":"autotune-policy-v1","generated_at":"2026-12-07T00:00:00Z","rows":{"default":` + row + `,"signed-model":` + row + `}}`
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path { // the query string is ignored, as an older coordinator does
		case "/v1/rate-card":
			return responseWithBody(http.StatusOK, nil, signedBody), nil
		case "/v1/rate-card.sig":
			return responseWithBody(http.StatusOK, nil, testRateCardSig), nil
		}
		return responseWithBody(http.StatusNotFound, nil, ""), nil
	})}
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://buyer.test"
		cfg.Coordinator.OperatorURL = "http://operator.test"
	}, WithHTTPClient(client))
	full := assertStatus(t, h, http.MethodGet, "/v1/rate-card", "", "", "192.0.2.10", http.StatusOK)
	if full.Body.String() != signedBody {
		t.Fatalf("unfiltered body=%q want signed bytes", full.Body.String())
	}
	merged := assertStatus(t, h, http.MethodGet, "/v1/rate-card?include_routed=1", "", "", "192.0.2.10", http.StatusOK)
	if merged.Body.String() != signedBody || merged.Header().Get("X-Malibu-Rate-Card-Merged") != "" || merged.Header().Get("Cache-Control") != "private, max-age=60" {
		t.Fatalf("include_routed body=%q headers=%v", merged.Body.String(), merged.Header())
	}
	signed := assertStatus(t, h, http.MethodGet, "/v1/rate-card?model=signed-model", "", "", "192.0.2.10", http.StatusOK)
	var got map[string]any
	if err := json.Unmarshal(signed.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["version"] != "v-signed" || signed.Header().Get("X-Malibu-Rate-Card-Merged") != "" || signed.Header().Get("Cache-Control") != "private, max-age=60" {
		t.Fatalf("signed ?model= version=%v headers=%v", got["version"], signed.Header())
	}
	assertStatus(t, h, http.MethodGet, "/v1/rate-card?model=routed-only-model", "", "", "192.0.2.10", http.StatusNotFound)
}

// TestPublicRateCardMergedErrorIsNotSharedCacheable: when neither the merged
// view nor the signed pair can be fetched, the error answer must not carry the
// public cache header the full merged view uses.
func TestPublicRateCardMergedErrorIsNotSharedCacheable(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusInternalServerError, http.Header{"Content-Type": []string{"application/json"}}, `{}`), nil
	})}
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://buyer.test"
		cfg.Coordinator.OperatorURL = "http://operator.test"
	}, WithHTTPClient(client))
	req := httptest.NewRequest(http.MethodGet, "/v1/rate-card?include_routed=1", nil)
	req.Header.Set("X-Real-IP", "192.0.2.12")
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	if resp.Code == http.StatusOK {
		t.Fatalf("include_routed with failing upstream answered 200: %s", resp.Body.String())
	}
	if cc := resp.Header().Get("Cache-Control"); strings.Contains(cc, "public") || strings.Contains(cc, "max-age=60") {
		t.Fatalf("include_routed error Cache-Control=%q must not be shared-cacheable", cc)
	}
}
