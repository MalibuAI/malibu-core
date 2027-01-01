package router

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
)

func TestRuntimePolicyDynamicVideoRelayRoutesLifecycle(t *testing.T) {
	now := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	sign := func(raw []byte) GatewayPolicyEnvelope {
		msg := append([]byte(GatewayPolicySignatureDomain), raw...)
		return GatewayPolicyEnvelope{
			PolicyBase64:    base64.StdEncoding.EncodeToString(raw),
			KeyID:           "test-vid-key-1",
			SignatureBase64: base64.StdEncoding.EncodeToString(ed25519.Sign(priv, msg)),
		}
	}
	keyring := map[string]ed25519.PublicKey{"test-vid-key-1": pub}

	t.Setenv("MALIBU_RELAY_API_KEY", "relay-video-env-secret-0123456789")
	const buyerRefSecret = "test-only-buyer-ref-secret-0123456789abcdef"

	// Fake relay upstream serving /_relay/video/v1/videos.
	up := &videoUpstream{jobs: map[string]map[string]any{}}
	upSrv := httptest.NewServer(up.handler(t))
	defer upSrv.Close()
	relayVideoBase := upSrv.URL + "/_relay/video"

	// Fake coordinator serving /internal/gateway-policy, /v1/media-rate-card,
	// and /internal/media-billing/{admit,close}.
	var mu sync.Mutex
	var activeEnv GatewayPolicyEnvelope
	pricedModels := map[string]bool{"kling-4.5-preview": true, "static-vid": true}
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		envCopy := activeEnv
		mu.Unlock()
		switch r.URL.Path {
		case "/internal/gateway-policy":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(envCopy)
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case "/v1/media-rate-card":
			models := map[string]any{}
			if pricedModels["kling-4.5-preview"] {
				models["kling-4.5-preview"] = map[string]any{
					"kind": "video",
					"videos": []any{
						map[string]any{
							"resolution":           "1280x720",
							"max_duration_seconds": 10,
							"credits_per_second":   100000,
							"usd_per_second":       0.10,
						},
					},
				}
			}
			if pricedModels["static-vid"] {
				models["static-vid"] = map[string]any{
					"kind": "video",
					"videos": []any{
						map[string]any{
							"resolution":           "720x1280",
							"max_duration_seconds": 10,
							"credits_per_second":   50000,
							"usd_per_second":       0.05,
						},
					},
				}
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"object":                  "media_rate_card",
				"currency":                "usd",
				"usd_per_million_credits": 1.0,
				"digest":                  "sha256:test-media-card-1",
				"models":                  models,
			})
		case "/internal/media-billing/admit":
			var req mediaBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if !pricedModels[req.Model] {
				writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
					"error": map[string]any{
						"type":    "invalid_request_error",
						"code":    "media_model_unpriced",
						"message": "unpriced",
					},
				})
				return
			}
			writeJSON(w, http.StatusOK, mediaBillingHold{
				HoldID:    "mhold_" + req.RequestID,
				MaxUnits:  req.Units,
				Status:    "active",
				ReapAfter: now.Add(6 * time.Hour).Format(time.RFC3339Nano),
			})
		case "/internal/media-billing/close":
			var req mediaBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, mediaBillingCharge{
				HoldID:      req.HoldID,
				Outcome:     req.Outcome,
				BilledUnits: req.DeliveredUnits,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordSrv.Close()

	_, store, buyerKey, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-token-test-01234567890123456789"
		c.Coordinator.OperatorKey = "op-key-test-01234567890123456789"
		c.Auth.KeyHashSecret = "hash-secret-test-01234567890123456789"
		c.Public.BaseURL = "https://api.example.invalid"
		c.RuntimePolicy = config.RuntimePolicyConfig{
			Enabled:             true,
			PollIntervalSeconds: 20,
			SigningPublicKeys:   map[string]string{"test-vid-key-1": base64.StdEncoding.EncodeToString(pub)},
		}
		c.RouterBackend.Enabled = true
		c.RouterBackend.BaseURL = upSrv.URL
		c.RouterBackend.APIKey = "router-key-test"
		c.RouterBackend.RelayBaseURL = upSrv.URL
		c.RouterBackend.VideoRelayBaseURLs = []string{relayVideoBase}
		c.RouterBackend.VideoBuyerRefSecret = buyerRefSecret
		c.RouterBackend.Models = []config.RouterBackendModelConfig{
			{
				ID:              "vendor/sealed-text",
				UpstreamID:      "vendor/sealed-text",
				EHBPEnabled:     true,
				EHBPUpstreamURL: "http://127.0.0.1:18443",
				MaxOutputTokens: 16384,
				ContextWindow:   65536,
			},
			{
				ID:              "vendor/plain-text",
				UpstreamID:      "vendor/plain-text",
				BaseURL:         upSrv.URL + "/_relay/or",
				APIKey:          "relay-video-env-secret-0123456789",
				MaxOutputTokens: 8192,
				ContextWindow:   32768,
			},
		}
		c.RouterBackend.ImageModels = []config.RouterBackendImageModelConfig{
			{
				ID:         "img-static",
				UpstreamID: "img-static",
				Sizes:      []string{"1024x1024"},
				Qualities:  []string{"standard"},
				MaxImages:  1,
			},
		}
		c.RouterBackend.AudioModels = []config.RouterBackendAudioModelConfig{
			{
				ID:      "aud-static",
				Kind:    config.AudioKindSpeech,
				Voices:  []string{"alloy"},
				Formats: []string{"mp3"},
			},
		}
		c.RouterBackend.VideoModels = []config.RouterBackendVideoModelConfig{
			{
				ID:         "static-vid",
				UpstreamID: "static-vid-up",
				Aliases:    []string{"static-vid-alias"},
				BaseURL:    relayVideoBase,
				APIKey:     "relay-video-env-secret-0123456789",
				Sizes:      []string{"720x1280"},
				Seconds:    []int{5},
			},
		}
	})

	jnl, err := journal.Open(journal.Options{Dir: t.TempDir(), Fsync: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = jnl.Close() })
	srv := New(cfg, store, fakeOAuth{}, WithNow(func() time.Time { return now }), WithSettlementJournal(jnl))
	t.Cleanup(func() {
		srv.StopBackgroundLoops()
		srv.DrainDemandTelemetry(context.Background())
	})
	accountID := "acct_vid_dyn"
	buyerKey = createAccountAndKey(t, store, cfg, accountID)
	h := srv.Handler()
	setEnv := func(raw string) {
		mu.Lock()
		activeEnv = sign([]byte(raw))
		mu.Unlock()
	}

	// 1. Valid hot-reload adds kling-4.5-preview + unpriced-vid, while static-vid stays shadowed.
	setEnv(`{
		"schema_version": "macprovider.gateway-policy.v1",
		"version": 1,
		"generated_at": "2026-12-15T00:00:00Z",
		"video_relay_routes": [
			{
				"id": "kling-4.5-preview",
				"upstream_id": "kling-4.5-up",
				"relay_path": "/_relay/video",
				"aliases": ["kling-4.5"],
				"owned_by": "kling",
				"sizes": ["1280x720"],
				"seconds": [5, 10],
				"timeout_s": 1800,
				"content_ttl_s": 86400,
				"input_reference": true,
				"input_reference_mode": "metadata_content",
				"buyer_ref": true
			},
			{
				"id": "unpriced-vid",
				"upstream_id": "unpriced-up",
				"relay_path": "/_relay/video",
				"sizes": ["1280x720"],
				"seconds": [5]
			},
			{
				"id": "static-vid",
				"upstream_id": "shadow-should-not-win",
				"relay_path": "/_relay/video",
				"sizes": ["1280x720"],
				"seconds": [5]
			},
			{
				"id": "alias-shadowed-vid",
				"upstream_id": "alias-shadow-should-not-win",
				"relay_path": "/_relay/video",
				"aliases": ["static-vid-alias"],
				"sizes": ["1280x720"],
				"seconds": [5]
			}
		]
	}`)
	st, err := srv.PollRuntimePolicyOnce(t.Context())
	if err != nil {
		t.Fatalf("PollRuntimePolicyOnce(v1): %v", err)
	}
	if st.Version != 1 || st.VideoRelayRoutesCount != 4 {
		t.Fatalf("unexpected policy status: %+v", st)
	}
	if len(srv.routerBackend.dynamicVideoRoutes) != 4 {
		t.Fatalf("expected 4 unfiltered dynamicVideoRoutes retained, got %d", len(srv.routerBackend.dynamicVideoRoutes))
	}

	// Dual-run shadowing: static-vid keeps static upstream_id, alias-shadowed-vid is skipped.
	matchedStatic, ok := srv.matchVideoModel("static-vid")
	if !ok || matchedStatic.UpstreamID != "static-vid-up" {
		t.Fatalf("static video model overridden: (%+v, %v)", matchedStatic, ok)
	}
	if _, ok := srv.matchVideoModel("alias-shadowed-vid"); ok {
		t.Fatal("alias-shadowed dynamic video route should be skipped")
	}

	// GET /v1/models lists kling-4.5-preview with video modality and input_reference: true.
	reqModels := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	reqModels.Header.Set("Authorization", "Bearer "+buyerKey)
	recModels := httptest.NewRecorder()
	h.ServeHTTP(recModels, reqModels)
	if recModels.Code != http.StatusOK || !strings.Contains(recModels.Body.String(), `"id":"kling-4.5-preview"`) || !strings.Contains(recModels.Body.String(), `"input_reference":true`) {
		t.Fatalf("GET /v1/models = (%d, %s)", recModels.Code, recModels.Body.String())
	}

	// GET /v1/media-rate-card publishes kling-4.5-preview and omits unpriced-vid.
	recCard := httptest.NewRecorder()
	h.ServeHTTP(recCard, httptest.NewRequest(http.MethodGet, "/v1/media-rate-card", nil))
	if recCard.Code != http.StatusOK || !strings.Contains(recCard.Body.String(), `"kling-4.5-preview"`) || strings.Contains(recCard.Body.String(), `"unpriced-vid"`) {
		t.Fatalf("GET /v1/media-rate-card = (%d, %s)", recCard.Code, recCard.Body.String())
	}

	// POST /v1/videos creates a job against relay upstream with env bearer key + X-Malibu-Buyer-Ref.
	createBody := `{"model":"kling-4.5-preview","prompt":"waves on a beach","seconds":5,"size":"1280x720"}`
	reqVid := httptest.NewRequest(http.MethodPost, "/v1/videos", bytes.NewBufferString(createBody))
	reqVid.Header.Set("Authorization", "Bearer "+buyerKey)
	reqVid.Header.Set("Content-Type", "application/json")
	recVid := httptest.NewRecorder()
	h.ServeHTTP(recVid, reqVid)
	if recVid.Code != http.StatusOK || !strings.Contains(recVid.Body.String(), `"model":"kling-4.5-preview"`) {
		t.Fatalf("POST /v1/videos (kling-4.5-preview) = (%d, %s)", recVid.Code, recVid.Body.String())
	}
	up.mu.Lock()
	if len(up.creates) != 1 || up.creates[0]["model"] != "kling-4.5-up" {
		t.Fatalf("unexpected upstream creates: %+v", up.creates)
	}
	if len(up.auth) != 1 || up.auth[0] != "Bearer relay-video-env-secret-0123456789" {
		t.Fatalf("unexpected upstream auth header: %+v", up.auth)
	}
	wantRef := videoBuyerRef([]byte(buyerRefSecret), accountID)
	if len(up.buyerRefs) != 1 || up.buyerRefs[0][1] != wantRef {
		t.Fatalf("unexpected buyerRefs: %+v (want %s)", up.buyerRefs, wantRef)
	}
	up.mu.Unlock()

	// POST /v1/videos for unpriced-vid fails closed with media_model_unpriced.
	reqUnpriced := httptest.NewRequest(http.MethodPost, "/v1/videos", bytes.NewBufferString(`{"model":"unpriced-vid","prompt":"hello","seconds":5,"size":"1280x720"}`))
	reqUnpriced.Header.Set("Authorization", "Bearer "+buyerKey)
	reqUnpriced.Header.Set("Content-Type", "application/json")
	recUnpriced := httptest.NewRecorder()
	h.ServeHTTP(recUnpriced, reqUnpriced)
	if recUnpriced.Code != http.StatusBadRequest || !strings.Contains(recUnpriced.Body.String(), "media_model_unpriced") {
		t.Fatalf("POST /v1/videos (unpriced-vid) = (%d, %s)", recUnpriced.Code, recUnpriced.Body.String())
	}

	// 2. Collision rejections fail closed atomically without altering v1.
	collisionPayloads := map[string]string{
		"sealed text": `{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"vendor/sealed-text","upstream_id":"u","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5]}]}`,
		"plain text":  `{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"vendor/plain-text","upstream_id":"u","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5]}]}`,
		"image model": `{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"img-static","upstream_id":"u","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5]}]}`,
		"audio model": `{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"aud-static","upstream_id":"u","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5]}]}`,
		"dyn text":    `{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z","routed_rate_card":{"vendor/t":{"prompt_credits_per_mtok":10,"prompt_cache_hit_credits_per_mtok":0,"completion_credits_per_mtok":20}},"relay_routes":[{"id":"vendor/t","upstream_id":"t","relay_path":"/_relay/or","max_output_tokens":100,"context_window":1000}],"video_relay_routes":[{"id":"vendor/t","upstream_id":"u","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5]}]}`,
		"dup video":   `{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v-dup","upstream_id":"u1","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5]},{"id":"v-dup","upstream_id":"u2","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5]}]}`,
	}
	for name, raw := range collisionPayloads {
		setEnv(raw)
		if _, err := srv.PollRuntimePolicyOnce(t.Context()); err == nil {
			t.Fatalf("%s: expected collision rejection", name)
		}
		if srv.policy().Version != 1 {
			t.Fatalf("%s: active policy mutated to version %d", name, srv.policy().Version)
		}
		if _, ok := srv.matchVideoModel("kling-4.5-preview"); !ok {
			t.Fatalf("%s: lost live dynamic video model after rejected update", name)
		}
	}

	// 3. Strict decoding rejections on Gateway side.
	base := runtimePolicyFromConfig(cfg)
	for name, raw := range map[string]string{
		"api_key":          `{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v","upstream_id":"u","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5],"api_key":"inline"}]}`,
		"base_url":         `{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v","upstream_id":"u","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5],"base_url":"https://evil.example.invalid"}]}`,
		"ehbp_upstream":    `{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v","upstream_id":"u","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5],"ehbp_upstream_url":"http://127.0.0.1:18443"}]}`,
		"allowed_accounts": `{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v","upstream_id":"u","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5],"allowed_accounts":["a"]}]}`,
		"restricted":       `{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v","upstream_id":"u","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5],"restricted":true}]}`,
		"bad path or":      `{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v","upstream_id":"u","relay_path":"/_relay/or","sizes":["720x1280"],"seconds":[5]}]}`,
		"bad path tee":     `{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v","upstream_id":"u","relay_path":"/_relay/tee","sizes":["720x1280"],"seconds":[5]}]}`,
		"pool colon alias": `{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v","upstream_id":"u","relay_path":"/_relay/video","aliases":["pool:kling"],"sizes":["720x1280"],"seconds":[5]}]}`,
		"traversal alias":  `{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v","upstream_id":"u","relay_path":"/_relay/video","aliases":["../evil"],"sizes":["720x1280"],"seconds":[5]}]}`,
		"query alias":      `{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z","video_relay_routes":[{"id":"v","upstream_id":"u","relay_path":"/_relay/video","aliases":["foo?a=1#b"],"sizes":["720x1280"],"seconds":[5]}]}`,
		"pub target video": `{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z","public_model_ids":{"kling-pub":"v"},"video_relay_routes":[{"id":"v","upstream_id":"u","relay_path":"/_relay/video","sizes":["720x1280"],"seconds":[5]}]}`,
	} {
		if _, err := VerifyAndResolveRuntimePolicy(sign([]byte(raw)), keyring, base, srv.policy(), now); err == nil {
			t.Fatalf("%s: expected VerifyAndResolveRuntimePolicy rejection", name)
		}
	}

	// 4. Real reloadSnapshotBytes introducing text collision with active dynamic video route fails closed.
	snapPub, snapPriv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.routerBackend.cfg.SnapshotPublicKeys = map[string]string{"snap-k1": base64.StdEncoding.EncodeToString(snapPub)}
	snapRaw := []byte(`{"schema_version":"macprovider.router-snapshot.v1","version":1,"generated_at":"2026-12-15T00:00:00Z","models":[{"id":"kling-4.5-preview","upstream_id":"bad-snap","base_url":"` + upSrv.URL + `/_relay/or","max_output_tokens":1024,"context_window":4096}]}`)
	snapSigRaw, _ := json.Marshal(map[string]string{
		"key_id":           "snap-k1",
		"signature_base64": base64.StdEncoding.EncodeToString(ed25519.Sign(snapPriv, snapRaw)),
	})
	if _, snapErr := srv.routerBackend.reloadSnapshotBytes(snapRaw, snapSigRaw, now, true); snapErr == nil || !strings.Contains(snapErr.Error(), "collides") {
		t.Fatalf("expected dry-run snapshot collision error, got: %v", snapErr)
	}
	if _, snapErr := srv.routerBackend.reloadSnapshotBytes(snapRaw, snapSigRaw, now, false); snapErr == nil || !strings.Contains(snapErr.Error(), "collides") {
		t.Fatalf("expected snapshot collision error, got: %v", snapErr)
	}
	if _, ok := srv.matchVideoModel("kling-4.5-preview"); !ok {
		t.Fatal("live dynamic video model lost after rejected snapshot reload")
	}

	// 5. Removal on subsequent policy version v2 (omitting video_relay_routes).
	setEnv(`{"schema_version":"macprovider.gateway-policy.v1","version":2,"generated_at":"2026-12-15T00:00:00Z"}`)
	st2, err := srv.PollRuntimePolicyOnce(t.Context())
	if err != nil {
		t.Fatalf("PollRuntimePolicyOnce(v2): %v", err)
	}
	if st2.Version != 2 || st2.VideoRelayRoutesCount != 0 {
		t.Fatalf("unexpected v2 status: %+v", st2)
	}
	if _, ok := srv.matchVideoModel("kling-4.5-preview"); ok {
		t.Fatal("removed dynamic video model still matched after v2")
	}
	reqGone := httptest.NewRequest(http.MethodPost, "/v1/videos", bytes.NewBufferString(createBody))
	reqGone.Header.Set("Authorization", "Bearer "+buyerKey)
	reqGone.Header.Set("Content-Type", "application/json")
	recGone := httptest.NewRecorder()
	h.ServeHTTP(recGone, reqGone)
	if recGone.Code != http.StatusNotFound || !strings.Contains(recGone.Body.String(), "video_model_not_found") {
		t.Fatalf("POST /v1/videos after removal = (%d, %s)", recGone.Code, recGone.Body.String())
	}
	recCard2 := httptest.NewRecorder()
	h.ServeHTTP(recCard2, httptest.NewRequest(http.MethodGet, "/v1/media-rate-card", nil))
	if strings.Contains(recCard2.Body.String(), `"kling-4.5-preview"`) {
		t.Fatalf("GET /v1/media-rate-card still listed removed model: %s", recCard2.Body.String())
	}
	// Retained metadata still serves key/TTL lookups for previously created jobs even after removal,
	// including non-normalized base URL spellings (uppercase scheme/trailing slash).
	if key, ok := srv.videoUpstreamKey(strings.Replace(relayVideoBase, "http://", "HTTP://", 1) + "/"); !ok || key != "relay-video-env-secret-0123456789" {
		t.Fatalf("retained videoUpstreamKey missing for non-normalized base after route removal: ok=%v", ok)
	}
	if ttl := srv.routerBackend.retainedVideoTTL.Load(); ttl == nil || (*ttl)["kling-4.5-preview"].ttl != 86400 {
		t.Fatalf("retained content_ttl_s missing after route removal: %+v", ttl)
	}
	// Already-retired entries preserve their original expiresAt across unrelated reloads.
	origTTL := (*srv.routerBackend.retainedVideoTTL.Load())["kling-4.5-preview"].expiresAt
	srv.routerBackend.recordRetainedVideoMetadataLocked(cfg.RouterBackend.VideoModels, now.Add(10*time.Minute))
	afterTTL := (*srv.routerBackend.retainedVideoTTL.Load())["kling-4.5-preview"].expiresAt
	if origTTL.IsZero() || !afterTTL.Equal(origTTL) {
		t.Fatalf("retired entry expiry mutated across unrelated reload: orig=%v after=%v", origTTL, afterTTL)
	}
	// Discovered text models colliding with active dynamic video models are filtered out.
	filteredDisc := filterDiscoveredModelsExcludingVideo(
		[]config.RouterBackendModelConfig{
			{ID: "kling-4.5-preview", UpstreamID: "disc-dup"},
			{ID: "vendor/text-ok", UpstreamID: "text-ok"},
		},
		[]config.RouterBackendVideoModelConfig{{ID: "kling-4.5-preview"}},
		nil,
	)
	if len(filteredDisc) != 1 || filteredDisc[0].ID != "vendor/text-ok" {
		t.Fatalf("filterDiscoveredModelsExcludingVideo = %+v, want only vendor/text-ok", filteredDisc)
	}
	// Repeated add/remove cycles stay bounded and prune expired entries.
	mgrRet := newRouterBackendManager(cfg.RouterBackend, "", time.Second)
	baseTime := now
	for i := 0; i < maxRetainedVideoTTLs+25; i++ {
		id := "ephem-" + strings.Repeat("a", 1) + "-" + string(rune('a'+(i%26))) + "-" + baseTime.Add(time.Duration(i)*time.Second).Format("150405")
		mgrRet.recordRetainedVideoMetadataLocked([]config.RouterBackendVideoModelConfig{{
			ID: id, BaseURL: "https://ephem-" + id + ".example.invalid/_relay/video", APIKey: "k", ContentTTLSeconds: 28800,
		}}, baseTime.Add(time.Duration(i)*time.Second))
	}
	mgrRet.recordRetainedVideoMetadataLocked(nil, baseTime.Add(time.Hour))
	if gotKeys := len(*mgrRet.retainedVideoKeys.Load()); gotKeys > maxRetainedVideoKeys {
		t.Fatalf("retainedVideoKeys exceeded cap: %d > %d", gotKeys, maxRetainedVideoKeys)
	}
	if gotTTLs := len(*mgrRet.retainedVideoTTL.Load()); gotTTLs > maxRetainedVideoTTLs {
		t.Fatalf("retainedVideoTTL exceeded cap: %d > %d", gotTTLs, maxRetainedVideoTTLs)
	}
	mgrRet.recordRetainedVideoMetadataLocked(nil, baseTime.Add(retainedVideoKeyGrace+2*time.Hour))
	if gotKeys := len(*mgrRet.retainedVideoKeys.Load()); gotKeys != 0 {
		t.Fatalf("retainedVideoKeys did not expire: %d", gotKeys)
	}
	if gotTTLs := len(*mgrRet.retainedVideoTTL.Load()); gotTTLs != 0 {
		t.Fatalf("retainedVideoTTL did not expire: %d", gotTTLs)
	}

	// 5b. Normalized collision against static image/audio models (via public_model_ids overlay) fails closed.
	normOverlay := &RuntimePolicy{PublicModelIDs: map[string]string{"img-alias": "img-static", "aud-alias": "aud-static"}}
	if err := validateCombinedVideoModelsWithPolicy(
		cfg.RouterBackend,
		srv.routerBackend.baseModels,
		nil,
		[]config.RouterBackendVideoModelConfig{{
			ID: "img-alias", UpstreamID: "u", BaseURL: relayVideoBase, APIKey: "relay-video-env-secret-0123456789",
			Sizes: []string{"720x1280"}, Seconds: []int{5},
		}},
		normOverlay,
	); err == nil {
		t.Fatal("expected normalized image collision to fail closed")
	}
	if err := validateCombinedVideoModelsWithPolicy(
		cfg.RouterBackend,
		srv.routerBackend.baseModels,
		nil,
		[]config.RouterBackendVideoModelConfig{{
			ID: "aud-alias", UpstreamID: "u", BaseURL: relayVideoBase, APIKey: "relay-video-env-secret-0123456789",
			Sizes: []string{"720x1280"}, Seconds: []int{5},
		}},
		normOverlay,
	); err == nil {
		t.Fatal("expected normalized audio collision to fail closed")
	}

	// 6. buyer_ref: true without secret / matching relay base fails closed.
	noRefCfg := cfg.RouterBackend
	noRefCfg.VideoBuyerRefSecret = ""
	if err := validateCombinedVideoModelsWithPolicy(
		noRefCfg,
		srv.routerBackend.baseModels,
		nil,
		[]config.RouterBackendVideoModelConfig{{
			ID: "need-ref", UpstreamID: "need-ref", BaseURL: relayVideoBase, APIKey: "relay-video-env-secret-0123456789",
			Sizes: []string{"720x1280"}, Seconds: []int{5}, BuyerRef: true,
		}},
		nil,
	); err == nil {
		t.Fatal("expected buyer_ref: true without secret to fail closed")
	}

	// 7. API key mismatch against existing static video model at same base fails closed.
	if err := validateCombinedVideoModelsWithPolicy(
		cfg.RouterBackend,
		srv.routerBackend.baseModels,
		nil,
		[]config.RouterBackendVideoModelConfig{{
			ID: "bad-key-vid", UpstreamID: "bad-key-vid", BaseURL: relayVideoBase, APIKey: "different-key",
			Sizes: []string{"720x1280"}, Seconds: []int{5},
		}},
		nil,
	); err == nil {
		t.Fatal("expected api_key mismatch at shared video base to fail closed")
	}

	// 8. Rollback v1 < v2 rejected.
	if _, err := VerifyAndResolveRuntimePolicy(sign([]byte(`{"schema_version":"macprovider.gateway-policy.v1","version":1,"generated_at":"2026-12-15T00:00:00Z"}`)), keyring, base, srv.policy(), now); err == nil {
		t.Fatal("expected rollback rejection")
	}
}

func TestResolveMeasuredRelayBindingVideoOnlyLeg(t *testing.T) {
	t.Setenv("MALIBU_RELAY_API_KEY", "")

	// Video-only leg resolves via resolveMeasuredVideoRelayBinding.
	origin, key, err := resolveMeasuredVideoRelayBinding(config.RouterBackendConfig{
		VideoModels: []config.RouterBackendVideoModelConfig{{
			ID:      "vid-a",
			BaseURL: "https://relay-video.example.invalid/_relay/video",
			APIKey:  "video-origin-key",
		}},
	}, nil)
	if err != nil {
		t.Fatalf("resolveMeasuredVideoRelayBinding video-only failed: %v", err)
	}
	if origin != "https://relay-video.example.invalid" || key != "video-origin-key" {
		t.Fatalf("got (%q, %q)", origin, key)
	}

	// Cross-origin isolation: key from video-only relay-a must NOT bind to relay-b.
	if _, _, err := resolveMeasuredVideoRelayBinding(config.RouterBackendConfig{
		RelayBaseURL: "https://relay-b.example.invalid",
		VideoModels: []config.RouterBackendVideoModelConfig{{
			ID:      "vid-a",
			BaseURL: "https://relay-a.example.invalid/_relay/video",
			APIKey:  "key-a",
		}},
	}, nil); err == nil {
		t.Fatal("expected cross-origin video key binding to fail closed")
	}

	// Text resolveMeasuredRelayBinding is NOT coupled to static VideoModels (no regression or silent rebind).
	mixedCfg := config.RouterBackendConfig{
		BaseURL: "https://text-relay.example.invalid/_relay/mlx",
		APIKey:  "text-key",
		Models: []config.RouterBackendModelConfig{{
			ID: "text-a",
		}},
		VideoModels: []config.RouterBackendVideoModelConfig{{
			ID:      "vid-a",
			BaseURL: "https://video-relay.example.invalid/_relay/video",
			APIKey:  "video-key",
		}},
	}
	tOrigin, tKey, err := resolveMeasuredRelayBinding(mixedCfg, nil)
	if err != nil || tOrigin != "https://text-relay.example.invalid" || tKey != "text-key" {
		t.Fatalf("text binding affected by video leg: (%q, %q, %v)", tOrigin, tKey, err)
	}
	vOrigin, vKey, err := resolveMeasuredVideoRelayBinding(mixedCfg, nil)
	if err != nil || vOrigin != "https://video-relay.example.invalid" || vKey != "video-key" {
		t.Fatalf("video binding = (%q, %q, %v)", vOrigin, vKey, err)
	}
	hydratedText, err := hydrateDynamicRelayRouteModels(mixedCfg, nil, []GatewayPolicyRelayRoute{{
		ID: "dyn-text", UpstreamID: "dyn-text", RelayPath: "/_relay/or", MaxOutputTokens: 1024, ContextWindow: 4096,
	}})
	if err != nil || len(hydratedText) != 1 || hydratedText[0].BaseURL != "https://text-relay.example.invalid/_relay/or" || hydratedText[0].APIKey != "text-key" {
		t.Fatalf("hydrateDynamicRelayRouteModels(mixedCfg) = (%+v, %v)", hydratedText, err)
	}
	hydratedVid, err := hydrateDynamicVideoRelayRouteModels(mixedCfg, nil, []GatewayPolicyVideoRelayRoute{{
		ID: "dyn-vid", UpstreamID: "dyn-vid", RelayPath: "/_relay/video", Sizes: []string{"720x1280"}, Seconds: []int{5},
	}})
	if err != nil || len(hydratedVid) != 1 || hydratedVid[0].BaseURL != "https://video-relay.example.invalid/_relay/video" || hydratedVid[0].APIKey != "video-key" {
		t.Fatalf("hydrateDynamicVideoRelayRouteModels(mixedCfg) = (%+v, %v)", hydratedVid, err)
	}

	// Empty vm.BaseURL expands to cfg.BaseURL and triggers ambiguity with a second video origin.
	if _, _, err := resolveMeasuredVideoRelayBinding(config.RouterBackendConfig{
		BaseURL: "https://host-a.example.invalid/_relay/video",
		APIKey:  "key-a",
		VideoModels: []config.RouterBackendVideoModelConfig{
			{ID: "vid-inherit"},
			{ID: "vid-explicit", BaseURL: "https://host-b.example.invalid/_relay/video", APIKey: "key-b"},
		},
	}, nil); err == nil {
		t.Fatal("expected ambiguity when inherited cfg.BaseURL differs from explicit video BaseURL")
	}

	// urlOriginString must not echo raw invalid URLs.
	if _, err := urlOriginString("https://user:secret@bad.example.invalid"); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("urlOriginString leaked input: %v", err)
	}
}
