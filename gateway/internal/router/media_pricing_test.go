package router

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const mediaPricingTestCard = `{"object":"media_rate_card","currency":"usd","usd_per_million_credits":1,"digest":"d1","models":{
 "test/image-model":{"kind":"image","images":[
  {"size":"1024x1024","quality":"low","credits_per_image":20000},
  {"size":"1024x1024","quality":"high","credits_per_image":190000},
  {"size":"1536x1024","quality":"low","credits_per_image":20000},
  {"size":"1536x1024","quality":"high","credits_per_image":250000}]},
 "test/no-edits":{"kind":"image","images":[{"size":"1024x1024","quality":"standard","credits_per_image":60000}]},
 "test/video-model":{"kind":"video","videos":[
  {"resolution":"1280x720","max_duration_seconds":8,"credits_per_second":90000},
  {"resolution":"1280x720","max_duration_seconds":12,"credits_per_second":80000},
  {"resolution":"720x1280","max_duration_seconds":12,"credits_per_second":70000}]},
 "unlisted/model":{"kind":"video","videos":[{"resolution":"1280x720","max_duration_seconds":5,"credits_per_second":1}]}}}`

// newMediaPricingHarness is newMediaModelsHarness with a coordinator that
// also answers GET /v1/media-rate-card with card (404 when card is "").
func newMediaPricingHarness(t *testing.T, card string) (http.Handler, string, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case "/v1/media-rate-card":
			hits.Add(1)
			if card == "" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(card))
		case "/internal/routing":
			writeJSON(w, http.StatusOK, map[string]any{"sticky": map[string]any{"enabled": false, "ttl_seconds": 1800}})
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(coordSrv.Close)
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coordSrv.URL, "http://127.0.0.1:1")(c)
		c.RouterBackend.ImageModels = []config.RouterBackendImageModelConfig{
			{ID: "test/image-model", UpstreamID: "up-image-internal", BaseURL: mediaTestUpstreamBase, APIKey: mediaTestUpstreamSecret, Sizes: []string{"1024x1024", "1536x1024"}, Qualities: []string{"low", "high"}, MaxImages: 4, Edits: true},
			{ID: "test/no-edits", UpstreamID: "up-image-2", Sizes: []string{"1024x1024"}, Qualities: []string{"standard"}, MaxImages: 1},
			{ID: "test/unpriced", UpstreamID: "up-image-3", Sizes: []string{"1024x1024"}, Qualities: []string{"low"}, MaxImages: 1},
		}
		c.RouterBackend.VideoModels = []config.RouterBackendVideoModelConfig{
			{ID: "test/video-model", UpstreamID: "up-video-internal", BaseURL: mediaTestUpstreamBase, APIKey: mediaTestUpstreamSecret, Sizes: []string{"1280x720", "720x1280"}, Seconds: []int{4, 8, 12}},
		}
	})
	return h, createAccountAndKey(t, store, cfg, "acct-media-pricing"), &hits
}

func TestModelsMediaPricingFromCoordinatorMediaRateCard(t *testing.T) {
	h, key, hits := newMediaPricingHarness(t, mediaPricingTestCard)
	body, raw := getModels(t, h, key)
	assertNoMediaLeak(t, raw)
	byID := modelsByID(body)

	img := byID["test/image-model"]
	wantImg := map[string]any{
		"currency": "usd", "unit": "image", "per_image_usd": 0.02,
		"per_image_usd_by_size": map[string]any{
			"1024x1024": map[string]any{"low": 0.02, "high": 0.19},
			"1536x1024": map[string]any{"low": 0.02, "high": 0.25},
		},
		// No per_image_usd_by_quality: "high" differs by size.
	}
	if !reflect.DeepEqual(img["pricing"], wantImg) {
		t.Fatalf("image pricing = %#v\nwant %#v", img["pricing"], wantImg)
	}
	wantNoEdits := map[string]any{
		"currency": "usd", "unit": "image", "per_image_usd": 0.06,
		"per_image_usd_by_size":    map[string]any{"1024x1024": map[string]any{"standard": 0.06}},
		"per_image_usd_by_quality": map[string]any{"standard": 0.06},
	}
	if got := byID["test/no-edits"]["pricing"]; !reflect.DeepEqual(got, wantNoEdits) {
		t.Fatalf("no-edits pricing = %#v", got)
	}
	if _, ok := byID["test/unpriced"]["pricing"]; ok || byID["test/unpriced"] == nil {
		t.Fatalf("unpriced model must be listed without pricing: %#v", byID["test/unpriced"])
	}

	// 1280x720: 4 s and 8 s use the 8 s tier (0.09/s), 12 s the 12 s tier
	// (0.08/s), so there is no single per-second rate for it.
	wantVid := map[string]any{
		"currency": "usd", "unit": "second", "per_second_usd": 0.07,
		"usd_by_resolution_seconds": map[string]any{
			"1280x720": map[string]any{"4": 0.36, "8": 0.72, "12": 0.96},
			"720x1280": map[string]any{"4": 0.28, "8": 0.56, "12": 0.84},
		},
		"per_second_usd_by_resolution": map[string]any{"720x1280": 0.07},
	}
	if got := byID["test/video-model"]["pricing"]; !reflect.DeepEqual(got, wantVid) {
		t.Fatalf("video pricing = %#v\nwant %#v", got, wantVid)
	}
	if _, ok := byID["unlisted/model"]; ok {
		t.Fatal("a rate-card row must not list a model the gateway does not route")
	}

	// The table is cached: a second listing does not refetch it.
	getModels(t, h, key)
	if n := hits.Load(); n != 1 {
		t.Fatalf("media-rate-card fetched %d times, want 1", n)
	}

	// The buyer host serves the rows of the models it routes only.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/media-rate-card", nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "public, max-age=60" {
		t.Fatalf("public media-rate-card = %d %q", rec.Code, rec.Body.String())
	}
	var doc publicMediaRateCardDoc
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Object != "media_rate_card" || doc.Digest != "d1" || len(doc.Models) != 3 {
		t.Fatalf("public doc = %+v", doc)
	}
	if r := doc.Models["test/image-model"].Images[1]; r.Quality != "high" || r.USDPerImage != 0.19 || r.CreditsPerImage != 190000 {
		t.Fatalf("public image row = %+v", r)
	}
	if r := doc.Models["test/video-model"].Videos[0]; r.USDPerSecond != 0.09 || r.MaxDurationSeconds != 8 {
		t.Fatalf("public video row = %+v", r)
	}
	if _, ok := doc.Models["unlisted/model"]; ok {
		t.Fatal("public media-rate-card published a model the gateway does not route")
	}
}

func TestModelsMediaPricingAbsentWhenCoordinatorHasNoCard(t *testing.T) {
	h, key, hits := newMediaPricingHarness(t, "")
	for i := 0; i < 3; i++ {
		body, _ := getModels(t, h, key)
		byID := modelsByID(body)
		for _, id := range []string{"test/image-model", "test/video-model"} {
			if byID[id] == nil {
				t.Fatalf("%s missing", id)
			}
			if _, ok := byID[id]["pricing"]; ok {
				t.Fatalf("%s has pricing without a coordinator card", id)
			}
		}
	}
	// A failed fetch backs off instead of costing a call per listing.
	if n := hits.Load(); n != 1 {
		t.Fatalf("media-rate-card fetched %d times, want 1", n)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/media-rate-card", nil))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Cache-Control") != "no-store" || !strings.Contains(rec.Body.String(), "media_rate_card_unavailable") {
		t.Fatalf("public media-rate-card without a card = %d %q", rec.Code, rec.Body.String())
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("public route bypassed the backoff: %d fetches", n)
	}
}

const mediaPricingTinyCard = `{"object":"media_rate_card","currency":"usd","usd_per_million_credits":1,"digest":"d","models":{"v":{"kind":"video","videos":[{"resolution":"1280x720","max_duration_seconds":10,"credits_per_second":%d}]}}}`

// mediaPricingClockServer is a bare Server whose coordinator answers from
// serve and whose clock the test moves.
func mediaPricingClockServer(t *testing.T, serve http.HandlerFunc) (*Server, *time.Time) {
	t.Helper()
	coord := httptest.NewServer(serve)
	t.Cleanup(coord.Close)
	now := time.Unix(1_800_000_000, 0).UTC()
	s := &Server{client: coord.Client(), now: func() time.Time { return now }}
	s.cfg.Coordinator.BuyerURL = coord.URL
	// Background refreshes run inline so the test sees their outcome.
	s.mediaPricing.async = func(f func()) { f() }
	return s, &now
}

func mediaPricingRate(p *mediaPricing) int64 {
	if p == nil {
		return 0
	}
	return p.models["v"].Videos[0].CreditsPerSecond
}

func TestMediaPricingRefreshAndStalenessBounds(t *testing.T) {
	var mode atomic.Value // "ok:<credits>", "down", "404", "invalid"
	mode.Store("ok:80000")
	var hits atomic.Int64
	s, now := mediaPricingClockServer(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		m := mode.Load().(string)
		switch {
		case strings.HasPrefix(m, "ok:"):
			c, _ := strconv.Atoi(strings.TrimPrefix(m, "ok:"))
			_, _ = fmt.Fprintf(w, mediaPricingTinyCard, c)
		case m == "404":
			http.NotFound(w, r)
		case m == "invalid":
			_, _ = w.Write([]byte(`{"object":"media_rate_card"}`))
		default:
			w.WriteHeader(http.StatusBadGateway)
		}
	})
	if got := mediaPricingRate(s.currentMediaPricing()); got != 80000 {
		t.Fatalf("first read = %d", got)
	}
	// Within the TTL the table is served from memory.
	mode.Store("ok:90000")
	*now = now.Add(59 * time.Second)
	if got := mediaPricingRate(s.currentMediaPricing()); got != 80000 || hits.Load() != 1 {
		t.Fatalf("within TTL = %d after %d fetches", got, hits.Load())
	}
	// After the TTL the stale table answers while a background refresh
	// picks up the change; the next listing has the new price.
	*now = now.Add(2 * time.Second)
	if got := mediaPricingRate(s.currentMediaPricing()); got != 80000 {
		t.Fatalf("stale-while-revalidate answer = %d", got)
	}
	if got := mediaPricingRate(s.currentMediaPricing()); got != 90000 {
		t.Fatalf("after refresh = %d, want the new price", got)
	}
	// A transport-level failure keeps the last good table, but only until
	// it is mediaPricingMaxAge old.
	mode.Store("down")
	*now = now.Add(2 * time.Minute)
	if got := mediaPricingRate(s.currentMediaPricing()); got != 90000 {
		t.Fatalf("upstream blip dropped the table: %d", got)
	}
	*now = now.Add(3*time.Minute + time.Second)
	if got := s.currentMediaPricing(); got != nil {
		t.Fatalf("table older than the max age still served: %d", mediaPricingRate(got))
	}
	// A wall clock that steps back does not extend the table's life.
	mode.Store("ok:60000")
	*now = now.Add(2 * time.Minute)
	if got := mediaPricingRate(s.currentMediaPricing()); got != 60000 {
		t.Fatalf("pre-step read = %d", got)
	}
	mode.Store("ok:65000")
	*now = now.Add(-10 * time.Minute)
	if got := mediaPricingRate(s.currentMediaPricing()); got != 65000 {
		t.Fatalf("after a backward clock step = %d, want a refetch", got)
	}
	// A definitive answer (404, or an invalid document) drops it at once.
	for _, m := range []string{"404", "invalid"} {
		mode.Store("ok:70000")
		*now = now.Add(2 * time.Minute)
		s.currentMediaPricing() // may answer stale while it refreshes
		if got := mediaPricingRate(s.currentMediaPricing()); got != 70000 {
			t.Fatalf("%s: recovery read = %d", m, got)
		}
		mode.Store(m)
		*now = now.Add(61 * time.Second)
		s.currentMediaPricing() // stale answer; the refresh learns the answer
		if got := s.currentMediaPricing(); got != nil {
			t.Fatalf("%s: table kept after a definitive answer", m)
		}
	}
}

func TestMediaPricingFetchIgnoresCallerContext(t *testing.T) {
	// currentMediaPricing takes no request context: the shared table cannot
	// be withdrawn by one caller disconnecting. A slow coordinator within the
	// fetch bound still yields the table.
	s, _ := mediaPricingClockServer(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(50 * time.Millisecond)
		_, _ = fmt.Fprintf(w, mediaPricingTinyCard, 80000)
	})
	if got := mediaPricingRate(s.currentMediaPricing()); got != 80000 {
		t.Fatalf("slow fetch = %d", got)
	}
}

func TestParseMediaRateCardRejectsUnusableDocuments(t *testing.T) {
	for name, body := range map[string]string{
		"huge rate":     `{"object":"media_rate_card","currency":"usd","usd_per_million_credits":1e305,"models":{}}`,
		"not json":      `{`,
		"wrong object":  `{"object":"rate_card","currency":"usd","usd_per_million_credits":1,"models":{}}`,
		"wrong cur":     `{"object":"media_rate_card","currency":"eur","usd_per_million_credits":1,"models":{}}`,
		"zero rate":     `{"object":"media_rate_card","currency":"usd","usd_per_million_credits":0,"models":{}}`,
		"missing table": `{"object":"media_rate_card","currency":"usd","usd_per_million_credits":1}`,
	} {
		if _, ok := parseMediaRateCard([]byte(body)); ok {
			t.Errorf("%s: parsed", name)
		}
	}
	// A bad model entry is left out; the rest of the table still applies.
	for _, entry := range []string{
		`"Img":{"kind":"image","images":[{"size":"s","quality":"q","credits_per_image":1}]}`,
		`"i":{"kind":"image","images":[{"size":"s","quality":"q","credits_per_image":1},{"size":"S","quality":"q","credits_per_image":2}]}`,
		`"i":{"kind":"video","videos":[{"resolution":"r","max_duration_seconds":5,"credits_per_second":1},{"resolution":"r","max_duration_seconds":5,"credits_per_second":2}]}`,
		`"i":{"kind":"video","videos":[{"resolution":"r","max_duration_seconds":5,"credits_per_second":-1}]}`,
		`"i":{"kind":"audio"}`,
		`"i":{"kind":"image","images":[]}`,
	} {
		p, ok := parseMediaRateCard([]byte(`{"object":"media_rate_card","currency":"usd","usd_per_million_credits":1,"models":{` + entry + `,"good":{"kind":"image","images":[{"size":"s","quality":"q","credits_per_image":5}]}}}`))
		if !ok || len(p.models) != 1 || p.models["good"].Kind != "image" {
			t.Fatalf("entry %s: ok=%v models=%v", entry, ok, p)
		}
	}
	// A duration above every tier, or an unpriced size, is left out.
	p, ok := parseMediaRateCard([]byte(fmt.Sprintf(mediaPricingTinyCard, 80000)))
	if !ok {
		t.Fatal("valid document rejected")
	}
	got := p.videoPricing(config.RouterBackendVideoModelConfig{ID: "v", Sizes: []string{"1280x720", "720x1280"}, Seconds: []int{5, 15}})
	want := map[string]any{
		"currency": "usd", "unit": "second", "per_second_usd": 0.08,
		"usd_by_resolution_seconds": map[string]any{"1280x720": map[string]any{"5": 0.4}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("partial video pricing = %#v", got)
	}
	// Rounding with a rate other than 1 stays at whole micro-dollars.
	p2, _ := parseMediaRateCard([]byte(`{"object":"media_rate_card","currency":"usd","usd_per_million_credits":1.1,"models":{"v":{"kind":"video","videos":[{"resolution":"1280x720","max_duration_seconds":10,"credits_per_second":3}]}}}`))
	if got := p2.videoPricing(config.RouterBackendVideoModelConfig{ID: "v", Sizes: []string{"1280x720"}, Seconds: []int{10}}); got["per_second_usd"] != 0.000003 || got["usd_by_resolution_seconds"].(map[string]any)["1280x720"].(map[string]any)["10"] != 0.000033 {
		t.Fatalf("rounded pricing = %#v", got)
	}
}

func TestMediaPricingBackgroundRefreshAndSlowColdFetch(t *testing.T) {
	var delay atomic.Int64
	var credits atomic.Int64
	credits.Store(80000)
	s, now := mediaPricingClockServer(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(time.Duration(delay.Load()))
		_, _ = fmt.Fprintf(w, mediaPricingTinyCard, credits.Load())
	})
	s.mediaPricing.async = nil // the production goroutine path

	// A coordinator slower than the cold wait: the first listing gives up
	// after mediaPricingColdWait, but the refresh still lands.
	delay.Store(int64(mediaPricingColdWait + 500*time.Millisecond))
	start := time.Now()
	if got := s.currentMediaPricing(); got != nil {
		t.Fatalf("slow cold fetch answered early: %d", mediaPricingRate(got))
	}
	if waited := time.Since(start); waited < mediaPricingColdWait-100*time.Millisecond || waited > mediaPricingFetchTimeout {
		t.Fatalf("cold wait = %v", waited)
	}
	waitForMediaRate(t, s, 80000)

	// A stale copy answers at once while a goroutine refreshes it.
	delay.Store(int64(200 * time.Millisecond))
	credits.Store(90000)
	*now = now.Add(mediaPricingTTL + time.Second)
	start = time.Now()
	if got := mediaPricingRate(s.currentMediaPricing()); got != 80000 || time.Since(start) > 100*time.Millisecond {
		t.Fatalf("stale answer = %d after %v", got, time.Since(start))
	}
	waitForMediaRate(t, s, 90000)
}

func waitForMediaRate(t *testing.T, s *Server, want int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got := mediaPricingRate(s.currentMediaPricing()); got == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("price never reached %d", want)
}

func TestPublicMediaRateCardHidesRestrictedModels(t *testing.T) {
	cardJSON := `{"object":"media_rate_card","currency":"usd","usd_per_million_credits":1,"digest":"d-priv","models":{"test/image-model":{"kind":"image","images":[{"size":"1024x1024","quality":"low","credits_per_image":10000}]},"partner/img":{"kind":"image","crypto_only":true,"images":[{"size":"1024x1024","quality":"standard","credits_per_image":15000}]},"partner/vid":{"kind":"video","crypto_only":true,"videos":[{"resolution":"1280x720","max_duration_seconds":5,"credits_per_second":50000}]}}}`
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case "/internal/routing":
			writeJSON(w, http.StatusOK, map[string]any{"sticky": map[string]any{"enabled": false, "ttl_seconds": 1800}})
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case "/v1/media-rate-card":
			_, _ = w.Write([]byte(cardJSON))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(coord.Close)
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		testRouterBackendConfig(coord.URL, "http://127.0.0.1:1")(c)
		c.RouterBackend.ImageModels = []config.RouterBackendImageModelConfig{
			{ID: "test/image-model", UpstreamID: "up-pub", Sizes: []string{"1024x1024"}, Qualities: []string{"low"}, MaxImages: 1},
			{ID: "partner/img", UpstreamID: "up-p-img", Sizes: []string{"1024x1024"}, Qualities: []string{"standard"}, MaxImages: 1, AllowedAccounts: []string{"acct-partner"}},
		}
		c.RouterBackend.VideoModels = []config.RouterBackendVideoModelConfig{
			{ID: "partner/vid", UpstreamID: "up-p-vid", Sizes: []string{"1280x720"}, Seconds: []int{5}, AllowedAccounts: []string{"acct-partner"}},
		}
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/media-rate-card", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("public media-rate-card = %d %s", rec.Code, rec.Body.String())
	}
	var doc publicMediaRateCardDoc
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc.Models["test/image-model"]; !ok {
		t.Fatalf("expected public model in rate card, got %+v", doc.Models)
	}
	if _, ok := doc.Models["partner/img"]; ok {
		t.Fatalf("public media-rate-card leaked restricted image model")
	}
	if _, ok := doc.Models["partner/vid"]; ok {
		t.Fatalf("public media-rate-card leaked restricted video model")
	}

	// Allowlisted account still receives pricing in GET /v1/models.
	partnerKey := createAccountAndKey(t, store, cfg, "acct-partner")
	body, _ := getModels(t, h, partnerKey)
	byID := modelsByID(body)
	if byID["partner/img"] == nil || byID["partner/img"]["pricing"] == nil {
		t.Fatalf("allowlisted partner model missing pricing: %#v", byID["partner/img"])
	}
}
