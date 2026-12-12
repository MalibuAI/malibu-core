package router

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func TestParseMalibuSortHeaderValidation(t *testing.T) {
	cases := []struct {
		name     string
		vals     []string
		wantMode string
		wantErr  bool
	}{
		{name: "absent", vals: nil, wantMode: ""},
		{name: "latency", vals: []string{"latency"}, wantMode: "latency"},
		{name: "throughput_upper", vals: []string{" Throughput "}, wantMode: "throughput"},
		{name: "price", vals: []string{"price"}, wantMode: "price"},
		{name: "privacy", vals: []string{"privacy"}, wantMode: "privacy"},
		{name: "empty_present", vals: []string{""}, wantErr: true},
		{name: "unknown", vals: []string{"cost"}, wantErr: true},
		{name: "duplicate", vals: []string{"latency", "price"}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			for _, v := range tc.vals {
				req.Header.Add(malibuSortHeader, v)
			}
			mode, errCode, _ := parseMalibuSortHeader(req)
			if tc.wantErr {
				if errCode != "invalid_sort_header" {
					t.Fatalf("errCode=%q, want invalid_sort_header", errCode)
				}
				return
			}
			if errCode != "" || mode != tc.wantMode {
				t.Fatalf("got (%q, %q), want (%q, \"\")", mode, errCode, tc.wantMode)
			}
		})
	}
}

func TestExtractChatModelCandidatesValidationAndNormalization(t *testing.T) {
	if _, err := extractChatModelCandidates(json.RawMessage(`[]`), ""); err == nil {
		t.Fatal("expected error for empty models array")
	}
	if _, err := extractChatModelCandidates(json.RawMessage(`["a","b","c","d","e","f"]`), ""); err == nil {
		t.Fatal("expected error for oversized models array (>5)")
	}
	if _, err := extractChatModelCandidates(json.RawMessage(`"not-an-array"`), ""); err == nil {
		t.Fatal("expected error for non-array models")
	}
	if _, err := extractChatModelCandidates(json.RawMessage(`null`), ""); err == nil {
		t.Fatal("expected error for null models")
	}
	if _, err := extractChatModelCandidates(json.RawMessage(`[123]`), ""); err == nil {
		t.Fatal("expected error for non-string entry in models")
	}
	if _, err := extractChatModelCandidates(json.RawMessage(`["  "]`), ""); err == nil {
		t.Fatal("expected error for blank string entry in models")
	}

	cands, err := extractChatModelCandidates(
		json.RawMessage(`["malibu/glm-5.3-flash", "zai-org/glm-5.3-flash", "deepseek/deepseek-v4.1-flash-uncensored"]`),
		"",
	)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if len(cands) != 2 {
		t.Fatalf("expected 2 deduplicated candidates, got %v", cands)
	}
}

func TestModelsFallbackValidationAcrossEndpoints(t *testing.T) {
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case "/internal/routing":
			writeJSON(w, http.StatusOK, map[string]any{"sticky": map[string]any{"enabled": false, "ttl_seconds": 1800}})
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, testRouterBackendConfig(coordSrv.URL, "http://127.0.0.1:1"))
	key := createAccountAndKey(t, store, cfg, "acct-fallback-val")

	endpoints := []struct {
		path string
		body string
	}{
		{"/v1/chat/completions", `{"models":[],"messages":[{"role":"user","content":"hi"}]}`},
		{"/v1/chat/completions", `{"models":["a","b","c","d","e","f"],"messages":[{"role":"user","content":"hi"}]}`},
		{"/v1/messages", `{"models":[],"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`},
		{"/v1/messages", `{"models":["a","b","c","d","e","f"],"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`},
		{"/v1/responses", `{"models":[],"input":"hi"}`},
		{"/v1/responses", `{"models":["a","b","c","d","e","f"],"input":"hi"}`},
	}
	for _, ep := range endpoints {
		req := httptest.NewRequest(http.MethodPost, ep.path, strings.NewReader(ep.body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s %s -> status=%d body=%s, want 400", ep.path, ep.body, rec.Code, rec.Body.String())
		}
	}

	// Invalid X-Malibu-Sort -> 400 invalid_sort_header
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"deepseek/deepseek-v4.1-flash-uncensored","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(malibuSortHeader, "invalid_mode")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_sort_header") {
		t.Fatalf("invalid sort header -> status=%d body=%s", rec.Code, rec.Body.String())
	}
}

type recordedHoldClose struct {
	HoldID       string `json:"hold_id"`
	PromptTokens int64  `json:"prompt_tokens"`
	CompTokens   int64  `json:"completion_tokens"`
	UseBound     bool   `json:"use_bound"`
	SettleReason string `json:"settle_reason"`
}

func TestModelsFallbackOrderingSingleHoldZeroDoubleChargeAcrossAllEndpoints(t *testing.T) {
	var mu sync.Mutex
	var admittedModels []string
	var closedHolds []recordedHoldClose
	var activeHolds atomic.Int64
	var holdSeq atomic.Int64

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case "/internal/routing":
			writeJSON(w, http.StatusOK, map[string]any{"sticky": map[string]any{"enabled": false, "ttl_seconds": 1800}})
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			// Enforce single-hold invariant: never two holds open simultaneously for the same buyer request.
			if cur := activeHolds.Add(1); cur > 1 {
				t.Errorf("double-hold detected! activeHolds=%d", cur)
			}
			id := fmt.Sprintf("hold-%d", holdSeq.Add(1))
			mu.Lock()
			admittedModels = append(admittedModels, req.Model)
			mu.Unlock()
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID:       id,
				BoundCredits: 1000,
				Funding:      "prepaid",
				Day:          req.Day,
			})
		case routedBillingClosePath:
			var req recordedHoldClose
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			activeHolds.Add(-1)
			mu.Lock()
			closedHolds = append(closedHolds, req)
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordSrv.Close()

	failUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "overloaded"})
	}))
	defer failUp.Close()

	okUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"id":      "up-ok",
			"object":  "chat.completion",
			"created": 1700000000,
			"model":   "model-b",
			"choices": []any{map[string]any{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": "from-fallback-b"},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
		})
	}))
	defer okUp.Close()

	cfgMod := func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = coordSrv.URL
		cfg.Coordinator.OperatorURL = coordSrv.URL
		cfg.RouterBackend.Enabled = true
		cfg.RouterBackend.TimeoutSeconds = 5
		cfg.RouterBackend.BreakerFailureThreshold = 10
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{
			{
				ID:              "model-a",
				UpstreamID:      "model-a",
				BaseURL:         failUp.URL,
				MaxOutputTokens: 1024,
				ContextWindow:   32768,
			},
			{
				ID:              "model-b",
				UpstreamID:      "model-b",
				BaseURL:         okUp.URL,
				MaxOutputTokens: 1024,
				ContextWindow:   32768,
			},
		}
	}

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, cfgMod)
	key := createAccountAndKey(t, store, cfg, "acct-fallback-ok")

	cases := []struct {
		name string
		path string
		body string
	}{
		{
			name: "chat_completions",
			path: "/v1/chat/completions",
			body: `{"models":["model-a","model-b"],"messages":[{"role":"user","content":"hi"}]}`,
		},
		{
			name: "anthropic_messages",
			path: "/v1/messages",
			body: `{"models":["model-a","model-b"],"max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`,
		},
		{
			name: "responses",
			path: "/v1/responses",
			body: `{"models":["model-a","model-b"],"input":"hi"}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			admittedModels = nil
			closedHolds = nil
			mu.Unlock()
			activeHolds.Store(0)

			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), "from-fallback-b") {
				t.Fatalf("expected fallback response from model-b, got %s", rec.Body.String())
			}
			if activeHolds.Load() != 0 {
				t.Fatalf("expected 0 active holds after completion, got %d", activeHolds.Load())
			}
			mu.Lock()
			gotAdmitted := append([]string(nil), admittedModels...)
			gotClosed := append([]recordedHoldClose(nil), closedHolds...)
			mu.Unlock()
			if len(gotAdmitted) != 2 || gotAdmitted[0] != "model-a" || gotAdmitted[1] != "model-b" {
				t.Fatalf("admittedModels=%v, want [model-a model-b]", gotAdmitted)
			}
			if len(gotClosed) != 2 {
				t.Fatalf("closedHolds=%+v, want 2", gotClosed)
			}
			if gotClosed[0].PromptTokens != 0 || gotClosed[0].CompTokens != 0 || gotClosed[0].UseBound {
				t.Fatalf("first hold not closed at zero: %+v", gotClosed[0])
			}
			if gotClosed[1].PromptTokens != 10 || gotClosed[1].CompTokens != 5 {
				t.Fatalf("second hold did not settle usage: %+v", gotClosed[1])
			}
		})
	}
}

func TestModelsFallbackNeverRetriesAfterSSEStreamStarts(t *testing.T) {
	var okUpHits atomic.Int64
	var activeHolds atomic.Int64
	var holdSeq atomic.Int64

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case "/internal/routing":
			writeJSON(w, http.StatusOK, map[string]any{"sticky": map[string]any{"enabled": false, "ttl_seconds": 1800}})
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			activeHolds.Add(1)
			id := fmt.Sprintf("hold-sse-%d", holdSeq.Add(1))
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{HoldID: id, BoundCredits: 1000, Funding: "prepaid", Day: "2026-01-01"})
		case routedBillingClosePath:
			activeHolds.Add(-1)
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordSrv.Close()

	// Upstream A emits one real content SSE chunk (triggering 200 OK commit to buyer),
	// then emits an SSE error / abrupt close mid-stream.
	midStreamFailUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fl, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"id\":\"1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello \"}}]}\n\n"))
		if fl != nil {
			fl.Flush()
		}
		_, _ = w.Write([]byte("data: {\"error\":{\"message\":\"mid-stream boom\",\"type\":\"server_error\"}}\n\n"))
		if fl != nil {
			fl.Flush()
		}
	}))
	defer midStreamFailUp.Close()

	okUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		okUpHits.Add(1)
		writeJSON(w, http.StatusOK, map[string]any{"id": "ok", "choices": []any{}})
	}))
	defer okUp.Close()

	cfgMod := func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = coordSrv.URL
		cfg.Coordinator.OperatorURL = coordSrv.URL
		cfg.RouterBackend.Enabled = true
		cfg.RouterBackend.TimeoutSeconds = 5
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{
			{ID: "model-a", UpstreamID: "model-a", BaseURL: midStreamFailUp.URL, MaxOutputTokens: 1024, ContextWindow: 32768},
			{ID: "model-b", UpstreamID: "model-b", BaseURL: okUp.URL, MaxOutputTokens: 1024, ContextWindow: 32768},
		}
	}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, cfgMod)
	key := createAccountAndKey(t, store, cfg, "acct-sse-no-fb")

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"models":["model-a","model-b"],"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "hello ") {
		t.Fatalf("expected streamed chunk from model-a, got %s", rec.Body.String())
	}
	if okUpHits.Load() != 0 {
		t.Fatalf("model-b was called %d times after SSE stream started on model-a!", okUpHits.Load())
	}
	if activeHolds.Load() != 0 {
		t.Fatalf("activeHolds=%d, want 0", activeHolds.Load())
	}
}

func TestMalibuSortPrivacyFailsClosedAndRestrictsToAttestedTEERoutes(t *testing.T) {
	var nonTEEHits, teeHits, coordChatHits atomic.Int64

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case "/internal/routing":
			writeJSON(w, http.StatusOK, map[string]any{"sticky": map[string]any{"enabled": false, "ttl_seconds": 1800}})
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case "/v1/chat/completions":
			coordChatHits.Add(1)
			http.Error(w, "should not reach coordinator", http.StatusInternalServerError)
		case routedBillingAdmitPath:
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{HoldID: "hold-tee", BoundCredits: 100, Funding: "prepaid", Day: "2026-01-01"})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordSrv.Close()

	nonTEEUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nonTEEHits.Add(1)
		writeJSON(w, http.StatusOK, map[string]any{"id": "non-tee", "choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "bad"}}}})
	}))
	defer nonTEEUp.Close()

	teeUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		teeHits.Add(1)
		writeJSON(w, http.StatusOK, map[string]any{
			"id":      "tee-ok",
			"object":  "chat.completion",
			"created": 1700000000,
			"model":   "deepseek/deepseek-v4.1-flash-uncensored-tee",
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "attested-tee-ok"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 3, "total_tokens": 8},
		})
	}))
	defer teeUp.Close()

	cfgMod := func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = coordSrv.URL
		cfg.Coordinator.OperatorURL = coordSrv.URL
		cfg.RouterBackend.Enabled = true
		cfg.Features.EHBP.Enabled = true
		cfg.RouterBackend.TimeoutSeconds = 5
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{
			{
				ID:              "non-tee-model",
				UpstreamID:      "non-tee-model",
				BaseURL:         nonTEEUp.URL,
				MaxOutputTokens: 1024,
				ContextWindow:   32768,
			},
			{
				ID:              "deepseek/deepseek-v4.1-flash-uncensored-tee",
				UpstreamID:      "deepseek/deepseek-v4.1-flash-uncensored-tee",
				BaseURL:         teeUp.URL,
				EHBPEnabled:     true,
				EHBPUpstreamURL: teeUp.URL,
				MaxOutputTokens: 1024,
				ContextWindow:   32768,
			},
		}
	}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, cfgMod)
	key := createAccountAndKey(t, store, cfg, "acct-sort-privacy")

	// 1. Only non-TEE models -> fail closed with 400 privacy_mode_unsatisfied, zero upstream hits.
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"models":["non-tee-model","local-pool-model"],"messages":[{"role":"user","content":"secret"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(malibuSortHeader, "privacy")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), privacyModeUnsatisfied) {
		t.Fatalf("expected 400 privacy_mode_unsatisfied, got status=%d body=%s", rec.Code, rec.Body.String())
	}
	if nonTEEHits.Load() != 0 || coordChatHits.Load() != 0 {
		t.Fatalf("leaked request to non-TEE upstream: nonTEE=%d coord=%d", nonTEEHits.Load(), coordChatHits.Load())
	}

	// 2. Mixed [non-tee, tee] -> strictly selects TEE route, never touches non-TEE.
	req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"models":["non-tee-model","deepseek-v4.1-flash-uncensored-tee"],"messages":[{"role":"user","content":"secret"}]}`))
	req2.Header.Set("Authorization", "Bearer "+key)
	req2.Header.Set("Content-Type", "application/json")
	req2.Header.Set(malibuSortHeader, "privacy")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), "attested-tee-ok") {
		t.Fatalf("expected TEE success, got status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	if nonTEEHits.Load() != 0 || teeHits.Load() != 1 {
		t.Fatalf("nonTEEHits=%d (want 0), teeHits=%d (want 1)", nonTEEHits.Load(), teeHits.Load())
	}
}

func TestMalibuSortPriceLatencyAndThroughputOrdering(t *testing.T) {
	rateCardBody := `{"version":"v1","policy_version":"p1","rows":{"expensive-model":{"prompt_rate_per_mtok":50000,"completion_rate_per_mtok":100000,"global_multiplier_ppm":1000000},"cheap-model":{"prompt_rate_per_mtok":1000,"completion_rate_per_mtok":2000,"global_multiplier_ppm":1000000}}}`
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case "/internal/routing":
			writeJSON(w, http.StatusOK, map[string]any{"sticky": map[string]any{"enabled": false, "ttl_seconds": 1800}})
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case "/v1/rate-card":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(rateCardBody))
		case routedBillingAdmitPath:
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{HoldID: "hold-sort", BoundCredits: 100, Funding: "prepaid", Day: "2026-01-01"})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordSrv.Close()

	var hitOrder []string
	var mu sync.Mutex
	mkUp := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hitOrder = append(hitOrder, name)
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{
				"id": "up-" + name, "object": "chat.completion", "created": 1700000000, "model": name,
				"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "from-" + name}, "finish_reason": "stop"}},
				"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 5, "total_tokens": 10},
			})
		}))
	}
	expUp := mkUp("expensive-model")
	defer expUp.Close()
	cheapUp := mkUp("cheap-model")
	defer cheapUp.Close()

	cfgMod := func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = coordSrv.URL
		cfg.Coordinator.OperatorURL = coordSrv.URL
		cfg.RouterBackend.Enabled = true
		cfg.RouterBackend.TimeoutSeconds = 5
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{
			{ID: "expensive-model", UpstreamID: "expensive-model", BaseURL: expUp.URL, MaxOutputTokens: 1024, ContextWindow: 32768},
			{ID: "cheap-model", UpstreamID: "cheap-model", BaseURL: cheapUp.URL, MaxOutputTokens: 1024, ContextWindow: 32768},
		}
	}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, cfgMod)
	key := createAccountAndKey(t, store, cfg, "acct-sort-order")

	// Price sort: cheap-model must be tried before expensive-model.
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"models":["expensive-model","cheap-model"],"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(malibuSortHeader, "price")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "from-cheap-model") {
		t.Fatalf("price sort failed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Latency & throughput sort on multi-leg upstreams.
	mgr := newRouterBackendManager(config.RouterBackendConfig{
		Enabled: true,
	}, "test-secret", 30*time.Second)
	now := time.Now().UTC()
	mCfg := config.RouterBackendModelConfig{
		ID:         "multi-leg",
		UpstreamID: "multi-leg",
		Upstreams: []config.RouterBackendUpstreamConfig{
			{BaseURL: "http://leg-slow-high-tps", UpstreamID: "multi-leg"},
			{BaseURL: "http://leg-fast-low-tps", UpstreamID: "multi-leg"},
		},
	}
	rawTargets := mgr.upstreamsFor(mCfg)
	mgr.recordAdaptiveOutcomeWithTPS(mCfg, "http://leg-slow-high-tps", true, 0, 500, 120, now)
	mgr.recordAdaptiveOutcomeWithTPS(mCfg, "http://leg-fast-low-tps", true, 0, 40, 25, now)

	latTargets, _, _ := mgr.selectTargetsForAttemptWithOptions(mCfg, rawTargets, now, sortModeLatency, "")
	if latTargets[0].baseURL != "http://leg-fast-low-tps" {
		t.Fatalf("latency sort picked %s, want http://leg-fast-low-tps", latTargets[0].baseURL)
	}
	tpsTargets, _, _ := mgr.selectTargetsForAttemptWithOptions(mCfg, rawTargets, now, sortModeThroughput, "")
	if tpsTargets[0].baseURL != "http://leg-slow-high-tps" {
		t.Fatalf("throughput sort picked %s, want http://leg-slow-high-tps", tpsTargets[0].baseURL)
	}
}

func TestRoutedLaneStickyPrefixAffinityHitSpilloverAndLRU(t *testing.T) {
	now := time.Now().UTC()

	// 1. Bounded LRU & TTL unit checks (zero prompt text stored).
	lruMap := newRoutedPrefixAffinityMap(2, 5*time.Minute)
	lruMap.Store("k1", "http://leg-a", now)
	lruMap.Store("k2", "http://leg-b", now)
	if _, ok := lruMap.Lookup("k1", now); !ok {
		t.Fatal("expected k1 hit")
	}
	lruMap.Store("k3", "http://leg-c", now)
	if lruMap.Len() != 2 {
		t.Fatalf("expected LRU cap 2, got %d", lruMap.Len())
	}
	if _, ok := lruMap.Lookup("k2", now); ok {
		t.Fatal("expected k2 to be evicted by LRU")
	}
	if _, ok := lruMap.Lookup("k1", now.Add(6*time.Minute)); ok {
		t.Fatal("expected k1 to expire after TTL")
	}

	// 2. Multi-turn coding session affinity & saturation/breaker spillover.
	mgr := newRouterBackendManager(config.RouterBackendConfig{
		Enabled:                 true,
		PerModelConcurrency:     2, // 2 / 2 legs => cap 1 in-flight per leg
		BreakerFailureThreshold: 1,
		BreakerCooldownSeconds:  30,
		Models: []config.RouterBackendModelConfig{
			{
				ID:         "coder-model",
				UpstreamID: "coder-model",
				Upstreams: []config.RouterBackendUpstreamConfig{
					{BaseURL: "http://leg-a", UpstreamID: "coder-model"},
					{BaseURL: "http://leg-b", UpstreamID: "coder-model"},
				},
			},
		},
	}, "test-secret", 30*time.Second)

	mCfg, _ := mgr.matchModel("coder-model")
	rawTargets := mgr.upstreamsFor(mCfg)

	turn1 := chatRequest{
		Model: "coder-model",
		Tools: json.RawMessage(`[{"type":"function","function":{"name":"bash"}}]`),
		Messages: []json.RawMessage{
			json.RawMessage(`{"role":"system","content":"You are a coding assistant."}`),
			json.RawMessage(`{"role":"user","content":"fix bug 1"}`),
		},
	}
	turn2 := chatRequest{
		Model: "coder-model",
		Tools: json.RawMessage(`[{"type":"function","function":{"name":"bash"}}]`),
		Messages: []json.RawMessage{
			json.RawMessage(`{"role":"system","content":"You are a coding assistant."}`),
			json.RawMessage(`{"role":"user","content":"now write tests for bug 1"}`),
		},
	}
	subjA := usageSubject{AccountID: "acct-1", CacheScope: "key:k1"}
	subjB := usageSubject{AccountID: "acct-2", CacheScope: "key:k2"}

	keyA1 := mgr.prefixAffinityKeyForRequest(subjA, mCfg, nil, turn1)
	keyA2 := mgr.prefixAffinityKeyForRequest(subjA, mCfg, nil, turn2)
	keyB1 := mgr.prefixAffinityKeyForRequest(subjB, mCfg, nil, turn1)
	if keyA1 == "" || keyA1 != keyA2 {
		t.Fatalf("expected same prefix key across coding session turns: %q vs %q", keyA1, keyA2)
	}
	if keyA1 == keyB1 {
		t.Fatal("expected distinct prefix keys across accounts")
	}
	if strings.Contains(keyA1, "coding assistant") || strings.Contains(keyA1, "fix bug") {
		t.Fatal("prefix key must never contain raw prompt text")
	}

	// Pin session A to leg-b; turn 2 must stick to leg-b even though leg-a is first in config.
	mgr.storePrefixAffinity(keyA1, "http://leg-b", now)
	ord, _, _ := mgr.selectTargetsForAttemptWithOptions(mCfg, rawTargets, now, "", keyA2)
	if ord[0].baseURL != "http://leg-b" {
		t.Fatalf("expected sticky hit to http://leg-b, got %s", ord[0].baseURL)
	}

	// Saturate leg-b -> must spill over cleanly to unsaturated leg-a.
	relB := mgr.acquireLegInFlight("http://leg-b")
	ordSat, _, _ := mgr.selectTargetsForAttemptWithOptions(mCfg, rawTargets, now, "", keyA2)
	if ordSat[0].baseURL != "http://leg-a" {
		t.Fatalf("expected saturation spillover to http://leg-a, got %s", ordSat[0].baseURL)
	}
	relB()

	// Trip breaker on leg-b -> must spill over cleanly to healthy leg-a.
	mgr.recordFailure("http://leg-b", now)
	ordBrk, _, _ := mgr.selectTargetsForAttemptWithOptions(mCfg, rawTargets, now, "", keyA2)
	if ordBrk[0].baseURL != "http://leg-a" {
		t.Fatalf("expected breaker spillover to http://leg-a, got %s", ordBrk[0].baseURL)
	}
}

// With id-less dedupe enabled, a failed fallback candidate must not leave a
// dedupe entry behind: the next candidate, and an identical follow-up
// request, must dispatch normally instead of adopting the failed attempt
// (which would surface as a replay of the error or a duplicate_request_id
// 409). The routed lane has no id-less replay of its own, so each successful
// request is admitted and settled exactly once on its own hold.
func TestModelsFallbackFailedCandidateLeavesNoDedupeEntry(t *testing.T) {
	var admits atomic.Int64
	var upstreamB atomic.Int64

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case "/internal/routing":
			writeJSON(w, http.StatusOK, map[string]any{"sticky": map[string]any{"enabled": false, "ttl_seconds": 1800}})
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			n := admits.Add(1)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: fmt.Sprintf("hold-%d", n), BoundCredits: 1000, Funding: "prepaid", Day: req.Day,
			})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	defer coordSrv.Close()

	failUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "overloaded"})
	}))
	defer failUp.Close()
	okUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamB.Add(1)
		writeJSON(w, http.StatusOK, map[string]any{
			"id": "up-ok", "object": "chat.completion", "created": 1700000000, "model": "model-b",
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "from-fallback-b"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
		})
	}))
	defer okUp.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = coordSrv.URL
		cfg.Coordinator.OperatorURL = coordSrv.URL
		cfg.Quotas.IdlessDedupeWindowSeconds = 60
		cfg.RouterBackend.Enabled = true
		cfg.RouterBackend.TimeoutSeconds = 5
		cfg.RouterBackend.BreakerFailureThreshold = 10
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{
			{ID: "model-a", UpstreamID: "model-a", BaseURL: failUp.URL, MaxOutputTokens: 1024, ContextWindow: 32768},
			{ID: "model-b", UpstreamID: "model-b", BaseURL: okUp.URL, MaxOutputTokens: 1024, ContextWindow: 32768},
		}
	})
	key := createAccountAndKey(t, store, cfg, "acct-fallback-dedupe")
	body := `{"models":["model-a","model-b"],"messages":[{"role":"user","content":"dedupe me"}]}`

	send := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	first := send()
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), "from-fallback-b") {
		t.Fatalf("first: status=%d body=%s", first.Code, first.Body.String())
	}
	if got := admits.Load(); got != 2 {
		t.Fatalf("first request admits=%d, want 2 (model-a then model-b)", got)
	}

	second := send()
	if second.Code != http.StatusOK || !strings.Contains(second.Body.String(), "from-fallback-b") {
		t.Fatalf("follow-up: status=%d body=%s", second.Code, second.Body.String())
	}
	if got := admits.Load(); got != 4 {
		t.Fatalf("follow-up admits=%d, want 4 (two per request, none adopted)", got)
	}
	if got := upstreamB.Load(); got != 2 {
		t.Fatalf("model-b calls=%d, want 2", got)
	}
}
