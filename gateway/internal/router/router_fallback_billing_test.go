package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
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

func TestModelsFallbackFreeQuotaExhaustedToPaidCandidate(t *testing.T) {
	var hits, ins atomic.Int64
	okPaid := okUpstream(t, "ok-paid", &hits)
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case routedBillingAdmitPath:
			if ins.Load() == 1 {
				writeError(w, 402, "insufficient_balance", "insufficient_balance", "low")
				return
			}
			var q routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&q)
			writeJSON(w, 200, routedBillingAdmitResponse{HoldID: "h-fb", BoundCredits: 1000, Funding: "prepaid", Day: q.Day})
		case prepaidUpstreamPrefix + "balance":
			writeJSON(w, 200, map[string]any{"paid": "0", "available": "0"})
		default:
			writeJSON(w, 200, map[string]any{"ok": true})
		}
	}))
	t.Cleanup(coord.Close)
	mk := func(daily int64, fc int, blk string, accts ...string) (http.Handler, []string) {
		h, st, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
			c.Coordinator.BuyerURL, c.Coordinator.OperatorURL = coord.URL, coord.URL
			c.Quotas.AccountDailyTokens, c.Quotas.FreeAccountConcurrency, c.Quotas.AccountConcurrency = daily, fc, 1
			c.RouterBackend.Enabled, c.RouterBackend.TimeoutSeconds = true, 5
			c.RouterBackend.Models = []config.RouterBackendModelConfig{{ID: "paid-fb", UpstreamID: "paid-fb", BaseURL: okPaid.URL, MaxOutputTokens: 1024, ContextWindow: 32768}}
		})
		ks := make([]string, len(accts))
		for i, a := range accts {
			ks[i] = createAccountAndKey(t, st, cfg, a)
		}
		if blk != "" {
			if _, err := st.AcquireConcurrency(t.Context(), storage.ConcurrencyRequest{AccountID: blk, RequestID: "blk", Limit: 1, CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour)}); err != nil {
				t.Fatal(err)
			}
		}
		return h, ks
	}
	post := func(h http.Handler, k, b, s string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(b))
		r.Header.Set("Authorization", "Bearer "+k)
		r.Header.Set("Content-Type", "application/json")
		if s != "" {
			r.Header.Set(malibuSortHeader, s)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	h, ks := mk(10, 2, "", "acct_fb", "prepaid_fb")
	b := `{"models":["glm-5.3-flash-uncensored","paid-fb"],"messages":[{"role":"user","content":"hi"}]}`
	for _, tc := range []struct {
		k, s, sub string
		c         int
		hits, i   int64
	}{
		{ks[1], "", "quota_exhausted", 429, 0, 0},
		{ks[0], "", "ok-paid", 200, 1, 0},
		{ks[0], "", "insufficient_balance", 402, 1, 1},
		{ks[0], "privacy", privacyModeUnsatisfied, 400, 1, 1},
	} {
		ins.Store(tc.i)
		if w := post(h, tc.k, b, tc.s); w.Code != tc.c || !strings.Contains(w.Body.String(), tc.sub) || hits.Load() != tc.hits {
			t.Fatalf("%v: %d %d %s", tc, w.Code, hits.Load(), w.Body.String())
		}
	}
	h2, k2 := mk(1_000_000, 1, "acct_conc", "acct_conc")
	if w := post(h2, k2[0], `{"models":["glm-5.3-flash-uncensored","paid-fb"],"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`, ""); w.Code != 429 || !strings.Contains(w.Body.String(), "account_concurrency_exceeded") || hits.Load() != 1 {
		t.Fatalf("conc: %d %d", w.Code, hits.Load())
	}
}

type reserveErrStore struct {
	*sqlite.Store
	decision storage.QuotaDecision
	err      error
	fn       func(storage.ReservationRequest) (storage.QuotaDecision, error)
}

func (s *reserveErrStore) ReserveQuota(_ context.Context, req storage.ReservationRequest) (storage.QuotaDecision, error) {
	if s.fn != nil {
		return s.fn(req)
	}
	return s.decision, s.err
}

func TestModelsFallbackDoesNotRetryOnReserveQuotaStoreError(t *testing.T) {
	var hits atomic.Int64
	okPaid := okUpstream(t, "ok-paid", &hits)
	_, st, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL, c.Coordinator.OperatorURL = okPaid.URL, okPaid.URL
		c.Quotas.AccountDailyTokens, c.Quotas.FreeAccountConcurrency, c.Quotas.AccountConcurrency = 10, 2, 1
		c.RouterBackend.Enabled, c.RouterBackend.TimeoutSeconds = true, 5
		c.RouterBackend.Models = []config.RouterBackendModelConfig{{ID: "paid-fb", UpstreamID: "paid-fb", BaseURL: okPaid.URL, MaxOutputTokens: 1024, ContextWindow: 32768}}
	})
	key := createAccountAndKey(t, st, cfg, "acct_store_err")
	wrapped := &reserveErrStore{
		Store:    st,
		decision: storage.QuotaDecision{Admitted: false, RemainingTokens: 0, LimitTokens: 10},
		err:      errors.New("transient quota store failure"),
	}
	srv := New(cfg, wrapped, fakeOAuth{}, WithNow(fixedNow))
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"models":["glm-5.3-flash-uncensored","paid-fb"],"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), "quota_exhausted") {
		t.Fatalf("expected 429 quota_exhausted on ReserveQuota store error, got status=%d body=%s", w.Code, w.Body.String())
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 fallback hits on ReserveQuota store error, got %d", hits.Load())
	}
}

func TestModelsFallbackDoesNotRetryAfterAllowanceAttemptError(t *testing.T) {
	var hits, allowCalls atomic.Int64
	okPaid := okUpstream(t, "ok-paid", &hits)
	_, st, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL, c.Coordinator.OperatorURL = okPaid.URL, okPaid.URL
		c.Quotas.AccountDailyTokens, c.Quotas.FreeAccountConcurrency, c.Quotas.AccountConcurrency = 10, 2, 1
		c.RouterBackend.Enabled, c.RouterBackend.TimeoutSeconds = true, 5
		c.RouterBackend.Models = []config.RouterBackendModelConfig{{ID: "paid-fb", UpstreamID: "paid-fb", BaseURL: okPaid.URL, MaxOutputTokens: 1024, ContextWindow: 32768}}
	})
	key := createAccountAndKey(t, st, cfg, "acct_allow_err")
	wrapped := &reserveErrStore{
		Store: st,
		fn: func(req storage.ReservationRequest) (storage.QuotaDecision, error) {
			if req.AllowanceOnly {
				allowCalls.Add(1)
				return storage.QuotaDecision{}, errors.New("allowance reserve error")
			}
			return storage.QuotaDecision{Admitted: false, RemainingTokens: 0, LimitTokens: 10}, storage.ErrQuotaExceeded
		},
	}
	srv := New(cfg, wrapped, fakeOAuth{}, WithNow(fixedNow))
	srv.noteAccountFunding("acct_allow_err", true)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"models":["glm-5.3-flash-uncensored","paid-fb"],"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	if w.Code == http.StatusOK || allowCalls.Load() != 1 || hits.Load() != 0 {
		t.Fatalf("expected failure with allowCalls=1 and 0 fallback hits, got status=%d allow=%d hits=%d body=%s", w.Code, allowCalls.Load(), hits.Load(), w.Body.String())
	}
}
