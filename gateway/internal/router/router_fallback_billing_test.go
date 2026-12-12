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

	"github.com/augstar/macprovider-gateway/internal/config"
)

type fallbackBillingHarness struct {
	h        http.Handler
	key      string
	mu       sync.Mutex
	admitted []string
	closes   []recordedHoldClose
	// admitFail makes the routed admit for these models answer 500.
	admitFail map[string]bool
}

func (fh *fallbackBillingHarness) send(t *testing.T, body string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+fh.key)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	fh.h.ServeHTTP(rec, req)
	return rec
}

func (fh *fallbackBillingHarness) snapshot() ([]string, []recordedHoldClose) {
	fh.mu.Lock()
	defer fh.mu.Unlock()
	return append([]string(nil), fh.admitted...), append([]recordedHoldClose(nil), fh.closes...)
}

func newFallbackBillingHarness(t *testing.T, acct string, mod func(cfg *config.Config)) *fallbackBillingHarness {
	t.Helper()
	fh := &fallbackBillingHarness{}
	var seq atomic.Int64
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
			fh.mu.Lock()
			fh.admitted = append(fh.admitted, req.Model)
			fail := fh.admitFail[req.Model]
			fh.mu.Unlock()
			if fail {
				http.Error(w, "boom", http.StatusInternalServerError)
				return
			}
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: fmt.Sprintf("hold-%d", seq.Add(1)), BoundCredits: 1000, Funding: "prepaid", Day: req.Day,
			})
		case routedBillingClosePath:
			var req recordedHoldClose
			_ = json.NewDecoder(r.Body).Decode(&req)
			fh.mu.Lock()
			fh.closes = append(fh.closes, req)
			fh.mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(coordSrv.Close)
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = coordSrv.URL
		cfg.Coordinator.OperatorURL = coordSrv.URL
		cfg.RouterBackend.Enabled = true
		cfg.RouterBackend.TimeoutSeconds = 5
		cfg.RouterBackend.BreakerFailureThreshold = 10
		mod(cfg)
	})
	fh.h = h
	fh.key = createAccountAndKey(t, store, cfg, acct)
	return fh
}

func okUpstream(t *testing.T, content string, hits *atomic.Int64) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id": "up", "object": "chat.completion", "created": 1700000000, "model": "m",
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": content}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// An attempt whose hold was closed with use_bound (charged) must not fall
// back: the buyer would pay for the failed candidate and the next one.
func TestModelsFallbackNeverRunsAfterAChargedAttempt(t *testing.T) {
	var bHits atomic.Int64
	garbled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"choices": not-json`))
	}))
	t.Cleanup(garbled.Close)
	okB := okUpstream(t, "from-b", &bHits)
	fh := newFallbackBillingHarness(t, "acct-fallback-charged", func(cfg *config.Config) {
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{
			{ID: "model-a", UpstreamID: "model-a", BaseURL: garbled.URL, MaxOutputTokens: 1024, ContextWindow: 32768},
			{ID: "model-b", UpstreamID: "model-b", BaseURL: okB.URL, MaxOutputTokens: 1024, ContextWindow: 32768},
		}
	})
	rec := fh.send(t, `{"models":["model-a","model-b"],"messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code < 500 {
		t.Fatalf("status=%d body=%s, want model-a's 5xx passed through", rec.Code, rec.Body.String())
	}
	admitted, closes := fh.snapshot()
	if len(admitted) != 1 || admitted[0] != "model-a" || bHits.Load() != 0 {
		t.Fatalf("fell back after a charged attempt: admitted=%v model-b hits=%d", admitted, bHits.Load())
	}
	if len(closes) != 1 || !closes[0].UseBound {
		t.Fatalf("closes=%+v, want one use_bound close for model-a", closes)
	}
}

// A buyer-supplied request identity serves the first candidate only, so a
// retry with the same identity can never dispatch a second, differently
// keyed attempt.
func TestModelsFallbackDisabledForBuyerSuppliedIdentity(t *testing.T) {
	var bHits atomic.Int64
	failA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "overloaded"})
	}))
	t.Cleanup(failA.Close)
	okB := okUpstream(t, "from-b", &bHits)
	fh := newFallbackBillingHarness(t, "acct-fallback-identity", func(cfg *config.Config) {
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{
			{ID: "model-a", UpstreamID: "model-a", BaseURL: failA.URL, MaxOutputTokens: 1024, ContextWindow: 32768},
			{ID: "model-b", UpstreamID: "model-b", BaseURL: okB.URL, MaxOutputTokens: 1024, ContextWindow: 32768},
		}
	})
	body := `{"models":["model-a","model-b"],"messages":[{"role":"user","content":"hi"}]}`
	for name, hdr := range map[string]map[string]string{
		"x_request_id":    {"X-Request-ID": "6f1c2b9e-3d4a-4f5b-8c7d-1e2f3a4b5c6d"},
		"idempotency_key": {"Idempotency-Key": "buyer-key-1"},
	} {
		rec := fh.send(t, body, hdr)
		if rec.Code == http.StatusOK || bHits.Load() != 0 {
			t.Fatalf("%s: fallback ran for a buyer-supplied identity: status=%d model-b hits=%d", name, rec.Code, bHits.Load())
		}
	}
	// Without an identity the same request still falls back.
	rec := fh.send(t, body, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "from-b") {
		t.Fatalf("id-less fallback: status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// Under X-Malibu-Sort: privacy only the TEE leg of a TEE model may receive
// the prompt, even when another leg is configured as a failover target.
func TestMalibuSortPrivacyNeverUsesNonTEELegs(t *testing.T) {
	var otherHits atomic.Int64
	teeFail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "down"})
	}))
	t.Cleanup(teeFail.Close)
	other := okUpstream(t, "leaked", &otherHits)
	fh := newFallbackBillingHarness(t, "acct-privacy-legs", func(cfg *config.Config) {
		cfg.Features.EHBP.Enabled = true
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{{
			ID: "secure-tee", UpstreamID: "secure-tee", MaxOutputTokens: 1024, ContextWindow: 32768,
			EHBPEnabled: true, EHBPUpstreamURL: teeFail.URL,
			Upstreams: []config.RouterBackendUpstreamConfig{
				{BaseURL: teeFail.URL},
				{BaseURL: other.URL, VerifiedEquivalent: ptrBool(true)},
			},
		}}
	})
	rec := fh.send(t, `{"model":"secure-tee","messages":[{"role":"user","content":"secret"}]}`, map[string]string{malibuSortHeader: "privacy"})
	if rec.Code == http.StatusOK || otherHits.Load() != 0 {
		t.Fatalf("privacy request reached a non-TEE leg: status=%d hits=%d body=%s", rec.Code, otherHits.Load(), rec.Body.String())
	}
	// Without privacy the failover leg is used as before.
	rec = fh.send(t, `{"model":"secure-tee","messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != http.StatusOK || otherHits.Load() != 1 {
		t.Fatalf("non-privacy failover: status=%d hits=%d body=%s", rec.Code, otherHits.Load(), rec.Body.String())
	}
}

func ptrBool(v bool) *bool { return &v }

func TestModelAndModelsTogetherCappedAtFiveCandidates(t *testing.T) {
	models := json.RawMessage(`["m1","m2","m3","m4","m5"]`)
	if _, err := extractChatModelCandidates(models, "m0"); err == nil {
		t.Fatal("model + 5 distinct models (6 candidates) was accepted")
	}
	if got, err := extractChatModelCandidates(models, "m1"); err != nil || len(got) != 5 {
		t.Fatalf("model duplicating a models entry: got=%v err=%v, want 5 candidates", got, err)
	}
}

// A routed admit that fails with a 5xx may still have created a hold (later
// reaped at its bound), so it must not fall back.
func TestModelsFallbackNeverRunsAfterAnUnconfirmedAdmit(t *testing.T) {
	var aHits, bHits atomic.Int64
	okA := okUpstream(t, "from-a", &aHits)
	okB := okUpstream(t, "from-b", &bHits)
	fh := newFallbackBillingHarness(t, "acct-fallback-admit5xx", func(cfg *config.Config) {
		cfg.RouterBackend.Models = []config.RouterBackendModelConfig{
			{ID: "model-a", UpstreamID: "model-a", BaseURL: okA.URL, MaxOutputTokens: 1024, ContextWindow: 32768},
			{ID: "model-b", UpstreamID: "model-b", BaseURL: okB.URL, MaxOutputTokens: 1024, ContextWindow: 32768},
		}
	})
	fh.mu.Lock()
	fh.admitFail = map[string]bool{"model-a": true}
	fh.mu.Unlock()
	rec := fh.send(t, `{"models":["model-a","model-b"],"messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code < 500 {
		t.Fatalf("status=%d body=%s, want the admit failure passed through", rec.Code, rec.Body.String())
	}
	admitted, _ := fh.snapshot()
	if len(admitted) != 1 || aHits.Load() != 0 || bHits.Load() != 0 {
		t.Fatalf("fell back after an unconfirmed admit: admitted=%v a=%d b=%d", admitted, aHits.Load(), bHits.Load())
	}
}
