package router

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const mediaPricingTestCard = `{"object":"media_rate_card","currency":"usd","usd_per_million_credits":1,"models":{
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

	// The buyer host serves the coordinator document unchanged.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/media-rate-card", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != mediaPricingTestCard {
		t.Fatalf("public media-rate-card = %d %q", rec.Code, rec.Body.String())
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
}

func TestParseMediaRateCardRejectsUnusableDocuments(t *testing.T) {
	for name, body := range map[string]string{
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
	p, ok := parseMediaRateCard([]byte(`{"object":"media_rate_card","currency":"usd","usd_per_million_credits":1,"models":{"v":{"kind":"video","videos":[{"resolution":"1280x720","max_duration_seconds":10,"credits_per_second":-5}]}}}`))
	if !ok {
		t.Fatal("valid document rejected")
	}
	if got := p.videoPricing(config.RouterBackendVideoModelConfig{ID: "v", Sizes: []string{"1280x720"}, Seconds: []int{5}}); got != nil {
		t.Fatalf("negative credits priced: %#v", got)
	}
}
