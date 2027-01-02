package router

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const (
	mediaTestUpstreamSecret = "test-media-secret-do-not-leak"
	mediaTestUpstreamBase   = "https://media-upstream.invalid/private"
)

func newMediaModelsHarness(t *testing.T, mutate func(*config.Config)) (http.Handler, string, config.Config, func(acct string) string) {
	t.Helper()
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{
				"object": "list",
				"data": []any{
					map[string]any{"id": "qwen/qwen3-8b", "object": "model", "owned_by": "macprovider"},
				},
			})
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
			{ID: "test/image-model", UpstreamID: "up-image-internal", Aliases: []string{"img-alias"}, OwnedBy: "acme", BaseURL: mediaTestUpstreamBase, APIKey: mediaTestUpstreamSecret, Sizes: []string{"1024x1024", "1536x1024"}, Qualities: []string{"low", "high"}, MaxImages: 4, Edits: true},
			{ID: "test/no-edits", UpstreamID: "up-image-2", Sizes: []string{"1024x1024"}, Qualities: []string{"standard"}, MaxImages: 1},
		}
		c.RouterBackend.VideoModels = []config.RouterBackendVideoModelConfig{
			{ID: "test/video-model", UpstreamID: "up-video-internal", Aliases: []string{"vid-alias"}, OwnedBy: "acme", BaseURL: mediaTestUpstreamBase, APIKey: mediaTestUpstreamSecret, Sizes: []string{"720x1280", "1280x720"}, Seconds: []int{4, 8, 12}},
		}
		c.Auth.WholesaleAccountIDs = []string{"acct-wholesale"}
		if mutate != nil {
			mutate(c)
		}
	})
	key := createAccountAndKey(t, store, cfg, "acct-media-models")
	mint := func(acct string) string { return createAccountAndKey(t, store, cfg, acct) }
	return h, key, cfg, mint
}

func getModels(t *testing.T, h http.Handler, key string) (map[string]any, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/models status=%d body=%s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body, rec.Body.String()
}

func modelsByID(body map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	data, _ := body["data"].([]any)
	for _, item := range data {
		m, _ := item.(map[string]any)
		if id, _ := m["id"].(string); id != "" {
			out[id] = m
		}
	}
	return out
}

func assertNoMediaLeak(t *testing.T, raw string) {
	t.Helper()
	for _, needle := range []string{mediaTestUpstreamSecret, "media-upstream.invalid", "up-image-internal", "up-image-2", "up-video-internal", "upstream_id", "base_url", "api_key", "timeout_s"} {
		if strings.Contains(raw, needle) {
			t.Fatalf("/v1/models leaked %q: %s", needle, raw)
		}
	}
}

func TestModelsListsRoutedImageAndVideoModels(t *testing.T) {
	h, key, _, _ := newMediaModelsHarness(t, nil)
	body, raw := getModels(t, h, key)
	assertNoMediaLeak(t, raw)
	byID := modelsByID(body)

	// publish_public_model_ids renames the catalog entry to its clean id.
	if _, ok := byID["qwen3-8b"]; !ok {
		t.Fatalf("coordinator chat model missing: %s", raw)
	}
	if _, ok := byID["deepseek-v4.1-flash-uncensored"]; !ok {
		t.Fatalf("routed chat model missing: %s", raw)
	}

	img := byID["test/image-model"]
	if img == nil {
		t.Fatalf("image model missing: %s", raw)
	}
	wantImg := map[string]any{
		"object": "model", "owned_by": "acme", "available": true, "routed": true,
		"modality": "image", "output_modalities": []any{"image"}, "aliases": []any{"img-alias"},
		"capabilities": map[string]any{
			"image_generation": true, "edits": true,
			"sizes": []any{"1024x1024", "1536x1024"}, "qualities": []any{"low", "high"},
			"max_images": float64(4),
		},
	}
	for k, want := range wantImg {
		if !reflect.DeepEqual(img[k], want) {
			t.Fatalf("image %s = %#v, want %#v", k, img[k], want)
		}
	}
	noEdits := byID["test/no-edits"]
	if noEdits == nil || noEdits["owned_by"] != "malibu" {
		t.Fatalf("second image model = %#v", noEdits)
	}
	if caps, _ := noEdits["capabilities"].(map[string]any); caps["edits"] != false || caps["max_images"] != float64(1) {
		t.Fatalf("second image caps = %#v", caps)
	}

	vid := byID["test/video-model"]
	if vid == nil {
		t.Fatalf("video model missing: %s", raw)
	}
	wantVid := map[string]any{
		"object": "model", "owned_by": "acme", "available": true, "routed": true,
		"modality": "video", "output_modalities": []any{"video"}, "aliases": []any{"vid-alias"},
		"capabilities": map[string]any{
			"video_generation": true, "input_reference": false, "end_reference": false, "video_input": false,
			"sizes": []any{"720x1280", "1280x720"}, "seconds": []any{float64(4), float64(8), float64(12)},
		},
	}
	for k, want := range wantVid {
		if !reflect.DeepEqual(vid[k], want) {
			t.Fatalf("video %s = %#v, want %#v", k, vid[k], want)
		}
	}
	// Media entries carry no chat-only fields a client could misread.
	for _, m := range []map[string]any{img, vid} {
		if caps, _ := m["capabilities"].(map[string]any); caps["tool_choice"] != nil {
			t.Fatalf("media entry %v carries tool_choice", m["id"])
		}
		for _, k := range []string{"max_output_tokens", "context_length", "supported_parameters"} {
			if _, ok := m[k]; ok {
				t.Fatalf("media entry %v carries chat field %q", m["id"], k)
			}
		}
	}
}

func TestModelsMediaEntriesNeverShadowListedModels(t *testing.T) {
	h, key, _, _ := newMediaModelsHarness(t, func(c *config.Config) {
		c.RouterBackend.ImageModels = append(c.RouterBackend.ImageModels,
			// Same id as the coordinator catalog entry: must be skipped.
			config.RouterBackendImageModelConfig{ID: "qwen/qwen3-8b", UpstreamID: "up-image-3", Sizes: []string{"1024x1024"}, Qualities: []string{"standard"}, MaxImages: 1},
			// Alias equals the routed chat id and another media id: aliases dropped.
			config.RouterBackendImageModelConfig{ID: "test/alias-clash", UpstreamID: "up-image-4", Aliases: []string{"deepseek-v4.1-flash-uncensored", "test/video-model", "clean-alias"}, Sizes: []string{"1024x1024"}, Qualities: []string{"standard"}, MaxImages: 1},
		)
	})
	body, raw := getModels(t, h, key)
	data, _ := body["data"].([]any)
	count := 0
	for _, item := range data {
		m, _ := item.(map[string]any)
		if m["id"] == "qwen/qwen3-8b" || m["id"] == "qwen3-8b" {
			count++
			if m["modality"] == "image" {
				t.Fatalf("image entry shadowed chat model: %s", raw)
			}
		}
	}
	if count != 1 {
		t.Fatalf("qwen/qwen3-8b listed %d times: %s", count, raw)
	}
	byID := modelsByID(body)
	clash := byID["test/alias-clash"]
	if clash == nil || !reflect.DeepEqual(clash["aliases"], []any{"clean-alias"}) {
		t.Fatalf("alias-clash aliases = %#v", clash["aliases"])
	}
	if byID["test/video-model"] == nil || byID["test/video-model"]["modality"] != "video" {
		t.Fatalf("video model lost to an image alias: %s", raw)
	}
}

func TestModelsMediaHiddenForWholesaleAndWhenDisabled(t *testing.T) {
	h, _, _, mint := newMediaModelsHarness(t, nil)
	_, raw := getModels(t, h, mint("acct-wholesale"))
	if strings.Contains(raw, "test/image-model") || strings.Contains(raw, "test/video-model") {
		t.Fatalf("wholesale account sees routed media models it cannot use: %s", raw)
	}

	h2, key2, _, _ := newMediaModelsHarness(t, func(c *config.Config) { c.RouterBackend.Enabled = false })
	_, raw2 := getModels(t, h2, key2)
	if strings.Contains(raw2, "test/image-model") || strings.Contains(raw2, "test/video-model") {
		t.Fatalf("disabled router backend still advertises media: %s", raw2)
	}
}

func TestPublicModelsListsMediaWithoutLeak(t *testing.T) {
	h, _, _, _ := newMediaModelsHarness(t, nil)
	body, raw := getModels(t, h, "")
	assertNoMediaLeak(t, raw)
	byID := modelsByID(body)
	if byID["test/image-model"] == nil || byID["test/video-model"] == nil {
		t.Fatalf("public /v1/models misses media models: %s", raw)
	}
}

func TestPublishPublicModelIDsKeepsMediaIDs(t *testing.T) {
	// moonshotai/kimi-k3 has a registered public id; a media entry with that
	// id must keep it, since the media handlers would reject the public id.
	if config.PublicModelIDFor("moonshotai/kimi-k3") == "" {
		t.Skip("public id table has no entry for the probe id")
	}
	body := map[string]any{"data": []any{
		map[string]any{"id": "moonshotai/kimi-k3", "object": "model", "modality": "image"},
	}}
	publishPublicModelIDs(body, nil)
	entry := body["data"].([]any)[0].(map[string]any)
	if entry["id"] != "moonshotai/kimi-k3" {
		t.Fatalf("media entry renamed to %v", entry["id"])
	}
}

func TestModelsMediaIDEqualToCatalogPublicIDIsSkipped(t *testing.T) {
	// The coordinator lists qwen/qwen3-8b, which publication renames to its
	// public id qwen3-8b. A media model configured with that public id (or
	// an alias of it) must not be listed next to the renamed chat entry.
	h, key, _, _ := newMediaModelsHarness(t, func(c *config.Config) {
		c.RouterBackend.ImageModels = append(c.RouterBackend.ImageModels,
			config.RouterBackendImageModelConfig{ID: "qwen3-8b", UpstreamID: "up-image-5", Sizes: []string{"1024x1024"}, Qualities: []string{"standard"}, MaxImages: 1},
			config.RouterBackendImageModelConfig{ID: "test/public-alias", UpstreamID: "up-image-6", Aliases: []string{"qwen3-8b", "pub-ok"}, Sizes: []string{"1024x1024"}, Qualities: []string{"standard"}, MaxImages: 1},
		)
	})
	body, raw := getModels(t, h, key)
	data, _ := body["data"].([]any)
	count := 0
	for _, item := range data {
		m, _ := item.(map[string]any)
		if m["id"] == "qwen3-8b" {
			count++
			if m["modality"] == "image" {
				t.Fatalf("media entry took the catalog public id: %s", raw)
			}
		}
		for _, a := range extractStringSlice(m["aliases"]) {
			if a == "qwen3-8b" && m["modality"] == "image" {
				t.Fatalf("media alias claims the catalog public id: %s", raw)
			}
		}
	}
	if count != 1 {
		t.Fatalf("qwen3-8b listed %d times: %s", count, raw)
	}
	if pa := modelsByID(body)["test/public-alias"]; pa == nil || !reflect.DeepEqual(pa["aliases"], []any{"pub-ok"}) {
		t.Fatalf("public-alias entry = %#v", pa)
	}
}

func TestModelsMediaPoolIDIsNeverListed(t *testing.T) {
	h, key, _, _ := newMediaModelsHarness(t, func(c *config.Config) {
		c.RouterBackend.ImageModels = append(c.RouterBackend.ImageModels,
			config.RouterBackendImageModelConfig{ID: "pool/media-test", UpstreamID: "up-image-7", Sizes: []string{"1024x1024"}, Qualities: []string{"standard"}, MaxImages: 1},
		)
	})
	body, raw := getModels(t, h, key)
	if modelsByID(body)["pool/media-test"] != nil {
		t.Fatalf("pool id listed as a media model: %s", raw)
	}
}

func TestModelsRestrictedMediaVisibleOnlyToAllowedAccount(t *testing.T) {
	h, otherKey, _, mint := newMediaModelsHarness(t, func(c *config.Config) {
		c.RouterBackend.ImageModels = append(c.RouterBackend.ImageModels,
			config.RouterBackendImageModelConfig{
				ID: "partner/uncensored-img", UpstreamID: "up-partner-img",
				Aliases: []string{"partner-img-alias"}, Sizes: []string{"1024x1024"}, Qualities: []string{"standard"}, MaxImages: 1,
				AllowedAccounts: []string{"acct-partner"},
			},
		)
		c.RouterBackend.VideoModels = append(c.RouterBackend.VideoModels,
			config.RouterBackendVideoModelConfig{
				ID: "partner/uncensored-vid", UpstreamID: "up-partner-vid",
				Sizes: []string{"1280x720"}, Seconds: []int{5},
				AllowedAccounts: []string{"acct-partner"},
			},
		)
	})
	// Unauthenticated public /v1/models must never list restricted models.
	_, pubRaw := getModels(t, h, "")
	if strings.Contains(pubRaw, "partner/uncensored-img") || strings.Contains(pubRaw, "partner/uncensored-vid") || strings.Contains(pubRaw, "partner-img-alias") {
		t.Fatalf("public /v1/models leaked restricted partner models: %s", pubRaw)
	}
	// Another authenticated account must not see restricted models.
	_, otherRaw := getModels(t, h, otherKey)
	if strings.Contains(otherRaw, "partner/uncensored-img") || strings.Contains(otherRaw, "partner/uncensored-vid") {
		t.Fatalf("non-allowlisted account saw restricted partner models: %s", otherRaw)
	}
	// Allowlisted partner account sees both public and its own restricted models.
	partnerBody, partnerRaw := getModels(t, h, mint("acct-partner"))
	byID := modelsByID(partnerBody)
	if byID["partner/uncensored-img"] == nil || byID["partner/uncensored-vid"] == nil || byID["test/image-model"] == nil {
		t.Fatalf("allowlisted account missing expected models: %s", partnerRaw)
	}
	assertNoMediaLeak(t, partnerRaw)
}
