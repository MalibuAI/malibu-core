package router

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

const (
	freeTestPaidModel    = "deepseek-v4.1-flash-1214"
	freeTestPaidUpstream = "deepseek/deepseek-v4.1-flash-1214"
	freeTestModel        = "deepseek-v4.1-flash-1214-free"
)

// freeHarness runs the gateway with the paid model on two legs (a relay leg
// and a direct leg), a fake relay and a fake coordinator.
type freeHarness struct {
	h        http.Handler
	srv      *Server
	key      string
	relayURL string

	mu sync.Mutex
	// coordinator behaviour for free admits: ok, nosub, limit, unaware,
	// noconfirm
	admitMode string
	admits    []routedBillingAdmitRequest
	closes    []routedBillingCloseRequest
	// relay behaviour for the free service: status and Retry-After.
	relayFreeStatus     int
	relayFreeRetryAfter string
	relayModels         []string
	relayRefs           []string
	relayClasses        []string
	directRefs          []string
	directHits          int
}

func newFreeHarness(t *testing.T, enabled bool) *freeHarness {
	t.Helper()
	e := &freeHarness{admitMode: "ok", relayFreeStatus: http.StatusOK}
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			e.mu.Lock()
			e.admits = append(e.admits, req)
			mode := e.admitMode
			e.mu.Unlock()
			resp := routedBillingAdmitResponse{
				HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 1000,
			}
			if req.FreeAccess {
				switch mode {
				case "nosub":
					writeJSON(w, http.StatusForbidden, map[string]any{"error": map[string]any{"type": "permission_error", "code": "free_access_requires_subscription", "message": "x"}})
					return
				case "limit":
					writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": map[string]any{"type": "rate_limit_exceeded", "code": "free_access_daily_limit", "message": "x"}})
					return
				case "unaware":
					writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": "invalid_request_body", "message": "x"}})
					return
				case "noconfirm":
				default:
					resp.BoundCredits, resp.FreeAccessApplied = 0, true
				}
			}
			writeJSON(w, http.StatusOK, resp)
		case routedBillingClosePath:
			var req routedBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			e.mu.Lock()
			e.closes = append(e.closes, req)
			e.mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"hold_id": req.HoldID, "gross_credits": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(coordSrv.Close)
	ok := func(w http.ResponseWriter, model string) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","model":"`+model+`","usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12},"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}
	relaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		e.mu.Lock()
		e.relayModels = append(e.relayModels, body.Model)
		e.relayRefs = append(e.relayRefs, r.Header.Get(freeAccessAccountRefHeader))
		e.relayClasses = append(e.relayClasses, r.Header.Get(trafficClassHeader))
		status, ra := e.relayFreeStatus, e.relayFreeRetryAfter
		e.mu.Unlock()
		if body.Model == freeTestModel && status != http.StatusOK {
			if ra != "" {
				w.Header().Set("Retry-After", ra)
			}
			writeJSON(w, status, map[string]any{"error": map[string]any{"type": "rate_limit_exceeded", "code": "free_capacity_unavailable", "message": "busy"}})
			return
		}
		ok(w, body.Model)
	}))
	t.Cleanup(relaySrv.Close)
	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		e.directHits++
		e.directRefs = append(e.directRefs, r.Header.Get(freeAccessAccountRefHeader))
		e.mu.Unlock()
		ok(w, "direct")
	}))
	t.Cleanup(directSrv.Close)
	e.relayURL = relaySrv.URL + "/_relay/text"

	models := []config.RouterBackendModelConfig{{
		ID: freeTestPaidModel, UpstreamID: freeTestPaidUpstream, Aliases: []string{"deepseek-v4-1-flash-1214"}, ContextWindow: 128000, MaxOutputTokens: 4096, APIKey: "sk-up",
		Upstreams: []config.RouterBackendUpstreamConfig{
			{BaseURL: directSrv.URL, UpstreamID: "direct-1214"},
			{BaseURL: e.relayURL, UpstreamID: freeTestPaidUpstream},
		},
	}}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Settlement.JournalRecoveryGraceSeconds = 10
		c.Quotas.AccountConcurrency = 8
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, BaseURL: directSrv.URL, APIKey: "sk-up", TimeoutSeconds: 10,
			MaxConcurrency: 16, PerModelConcurrency: 8, CacheKeySecret: "free-cache-secret",
			BreakerFailureThreshold: 2, BreakerCooldownSeconds: 30, RateLimitCooldownSeconds: 30, Models: models,
			FreeAccess: config.RouterBackendFreeAccessConfig{Enabled: enabled},
		}
	}, func(s *Server) { e.srv = s })
	e.h = h
	e.key = createAccountAndKey(t, store, cfg, "acct_free")
	return e
}

func (e *freeHarness) post(path, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+e.key)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func (e *freeHarness) chat(model string) *httptest.ResponseRecorder {
	return e.post("/v1/chat/completions", `{"model":"`+model+`","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`, nil)
}

func (e *freeHarness) snapshot() (admits []routedBillingAdmitRequest, closes []routedBillingCloseRequest, relayModels []string, directHits int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]routedBillingAdmitRequest(nil), e.admits...), append([]routedBillingCloseRequest(nil), e.closes...), append([]string(nil), e.relayModels...), e.directHits
}

func freeErrorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	return env.Error.Code
}

func assertFreeRefusal(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	if rec.Code != status || freeErrorCode(t, rec) != code {
		t.Fatalf("want %d %s, got %d %s", status, code, rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get(freeAccessPaidAlternativeHeader); got != freeTestPaidModel {
		t.Fatalf("%s = %q, want %q", freeAccessPaidAlternativeHeader, got, freeTestPaidModel)
	}
	if !strings.Contains(rec.Body.String(), freeTestPaidModel+" (paid)") {
		t.Fatalf("refusal must name the paid model: %s", rec.Body.String())
	}
}

func TestFreeAccessServesFreeHoldOnRelayOnlyWithAccountRef(t *testing.T) {
	e := newFreeHarness(t, true)
	rec := e.post("/v1/chat/completions", `{"model":"`+freeTestModel+`","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`,
		map[string]string{freeAccessAccountRefHeader: "far_spoofedspoofedspoofed"})
	if rec.Code != http.StatusOK {
		t.Fatalf("free request: %d %s", rec.Code, rec.Body.String())
	}
	admits, closes, relayModels, directHits := e.snapshot()
	if len(admits) != 1 || !admits[0].FreeAccess || admits[0].Model != freeTestModel {
		t.Fatalf("admit must ask for the free access hold on the free model: %+v", admits)
	}
	if len(relayModels) != 1 || relayModels[0] != freeTestModel || directHits != 0 {
		t.Fatalf("free request must go only to the relay's free service: relay=%v direct=%d", relayModels, directHits)
	}
	ref := e.relayRefs[0]
	if !regexp.MustCompile(`^far_[0-9a-f]{32}$`).MatchString(ref) || strings.Contains(ref, "acct_free") {
		t.Fatalf("account ref must be opaque far_<hex>, got %q", ref)
	}
	if ref != e.srv.routerBackend.freeAccessAccountRef("acct_free") || ref == e.srv.routerBackend.freeAccessAccountRef("acct_other") {
		t.Fatalf("account ref must be stable per account and differ across accounts")
	}
	if len(closes) != 1 || closes[0].UseBound || closes[0].HoldID != "hold-"+admits[0].RequestID {
		t.Fatalf("the free hold must be closed with usage: %+v", closes)
	}
	// A paid request carries no account ref to direct non-relay upstreams,
	// and never forwards a client-supplied copy.
	if rec := e.post("/v1/chat/completions", `{"model":"`+freeTestPaidModel+`","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`,
		map[string]string{freeAccessAccountRefHeader: "far_spoofedspoofedspoofed"}); rec.Code != http.StatusOK {
		t.Fatalf("paid request: %d %s", rec.Code, rec.Body.String())
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.directRefs) == 0 {
		t.Fatalf("expected direct non-relay upstream to be called")
	}
	for _, dref := range e.directRefs {
		if dref != "" {
			t.Fatalf("non-relay direct upstream must not receive an account ref: %q", dref)
		}
	}
}

func TestFreeAccessEverySpellingIsFreeNeverPaid(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		e := newFreeHarness(t, enabled)
		for _, m := range []string{"malibu/" + freeTestModel, "DeepSeek-V4.1-Flash-1214-FREE", "deepseek/deepseek-v4.1-flash-1214-free", "deepseek-v4-1-flash-1214-free"} {
			cfg, ok := e.srv.routerBackend.matchModel(m)
			if !ok || !cfg.FreeAccess || cfg.ID != freeTestModel {
				t.Fatalf("enabled=%v %q must resolve to the free route, got ok=%v %+v", enabled, m, ok, cfg)
			}
			rec := e.chat(m)
			if enabled && rec.Code != http.StatusOK {
				t.Fatalf("%q: %d %s", m, rec.Code, rec.Body.String())
			}
			if !enabled {
				assertFreeRefusal(t, rec, http.StatusTooManyRequests, errCodeFreeModelUnavailable)
			}
		}
		admits, _, relayModels, directHits := e.snapshot()
		for _, a := range admits {
			if !a.FreeAccess || a.Model != freeTestModel {
				t.Fatalf("a -free spelling was admitted as %+v", a)
			}
		}
		for _, m := range relayModels {
			if m != freeTestModel {
				t.Fatalf("a -free spelling reached the paid service %q", m)
			}
		}
		if directHits != 0 || (!enabled && (len(admits) != 0 || len(relayModels) != 0)) {
			t.Fatalf("enabled=%v admits=%d relay=%v direct=%d", enabled, len(admits), relayModels, directHits)
		}
	}
	// The paid model and an unrelated -free id are untouched.
	e := newFreeHarness(t, true)
	if cfg, ok := e.srv.routerBackend.matchModel(freeTestPaidModel); !ok || cfg.FreeAccess {
		t.Fatalf("paid model must keep its own route")
	}
	if _, _, handled := e.srv.routerBackend.matchFreeAccessModel("other-model-free"); handled {
		t.Fatalf("an unrelated -free id must not be claimed")
	}
}

func TestFreeAccessKillSwitchRefusesWithoutAdmitOrUpstream(t *testing.T) {
	e := newFreeHarness(t, false)
	for _, ep := range unlimitedEndpointBodies {
		rec := e.post(ep.path, ep.body(freeTestModel, "hi"), nil)
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("%s: %d %s", ep.path, rec.Code, rec.Body.String())
		}
		if ra, _ := strconv.Atoi(rec.Header().Get("Retry-After")); ra <= 0 {
			t.Fatalf("%s: Retry-After = %q", ep.path, rec.Header().Get("Retry-After"))
		}
	}
	assertFreeRefusal(t, e.chat(freeTestModel), http.StatusTooManyRequests, errCodeFreeModelUnavailable)
	admits, _, relayModels, directHits := e.snapshot()
	if len(admits) != 0 || len(relayModels) != 0 || directHits != 0 {
		t.Fatalf("a disabled free model must neither admit nor dispatch: admits=%d relay=%v direct=%d", len(admits), relayModels, directHits)
	}
}

func TestFreeAccessCoordinatorRefusals(t *testing.T) {
	for _, tc := range []struct {
		mode, code string
		status     int
	}{
		{"nosub", errCodeFreeModelSubscription, http.StatusForbidden},
		{"limit", errCodeFreeModelDailyLimit, http.StatusTooManyRequests},
		{"unaware", errCodeFreeModelUnavailable, http.StatusTooManyRequests},
		{"noconfirm", errCodeFreeModelUnavailable, http.StatusTooManyRequests},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			e := newFreeHarness(t, true)
			e.admitMode = tc.mode
			rec := e.chat(freeTestModel)
			assertFreeRefusal(t, rec, tc.status, tc.code)
			if tc.mode == "limit" {
				ra, _ := strconv.Atoi(rec.Header().Get("Retry-After"))
				if ra <= 0 || ra > 86400 {
					t.Fatalf("daily limit Retry-After must run to the next UTC day, got %q", rec.Header().Get("Retry-After"))
				}
			}
			_, closes, relayModels, directHits := e.snapshot()
			if len(relayModels) != 0 || directHits != 0 {
				t.Fatalf("a refused free request must not dispatch: relay=%v direct=%d", relayModels, directHits)
			}
			if tc.mode == "noconfirm" && (len(closes) != 1 || closes[0].SettleReason != "free_access_unconfirmed" || closes[0].UseBound) {
				t.Fatalf("an unconfirmed free admit must be cancelled at zero: %+v", closes)
			}
		})
	}
}

func TestFreeAccessRelayRefusalIs429NoFallbackNoBreaker(t *testing.T) {
	e := newFreeHarness(t, true)
	e.relayFreeStatus = http.StatusServiceUnavailable
	for i := range 5 {
		assertFreeRefusal(t, e.chat(freeTestModel), http.StatusTooManyRequests, errCodeFreeModelUnavailable)
		_ = i
	}
	e.relayFreeStatus, e.relayFreeRetryAfter = http.StatusTooManyRequests, "120"
	for range 3 {
		rec := e.chat(freeTestModel)
		assertFreeRefusal(t, rec, http.StatusTooManyRequests, errCodeFreeModelUnavailable)
		if got := rec.Header().Get("Retry-After"); got != "120" {
			t.Fatalf("relay Retry-After must pass through, got %q", got)
		}
	}
	// models[] fallback to the paid model is never taken.
	rec := e.post("/v1/chat/completions", `{"model":"`+freeTestModel+`","models":["`+freeTestModel+`","`+freeTestPaidModel+`"],"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`, nil)
	assertFreeRefusal(t, rec, http.StatusTooManyRequests, errCodeFreeModelUnavailable)

	admits, closes, relayModels, directHits := e.snapshot()
	for _, m := range relayModels {
		if m != freeTestModel {
			t.Fatalf("a free request fell back to %q", m)
		}
	}
	for _, a := range admits {
		if !a.FreeAccess {
			t.Fatalf("a free request was admitted as paid: %+v", a)
		}
	}
	if directHits != 0 {
		t.Fatalf("a free request reached the paid direct leg %d times", directHits)
	}
	for _, c := range closes {
		if c.UseBound || c.PromptTokens != 0 || c.CompletionTokens != 0 {
			t.Fatalf("a refused free request must close at zero tokens: %+v", c)
		}
	}
	now := time.Now().UTC()
	if e.srv.routerBackend.breakerOpen(e.relayURL, now) || e.srv.routerBackend.rateLimitCooldownOpen(e.relayURL, now) {
		t.Fatal("free service refusals must never open the paid relay leg's breaker or cooldown")
	}
	// The paid model still uses its relay leg.
	before := len(relayModels)
	if rec := e.chat(freeTestPaidModel); rec.Code != http.StatusOK {
		t.Fatalf("paid request after free refusals: %d %s", rec.Code, rec.Body.String())
	}
	_, _, relayModels, directHits = e.snapshot()
	if len(relayModels)+directHits != before+1 {
		t.Fatalf("paid request was not served by one leg")
	}
}

func TestFreeAccessRelayRequestErrorStaysBuyerError(t *testing.T) {
	e := newFreeHarness(t, true)
	e.relayFreeStatus = http.StatusBadRequest
	rec := e.chat(freeTestModel)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("a relay 400 on the free service must stay a 400, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestFreeAccessListedOnlyWhenEnabled(t *testing.T) {
	list := func(e *freeHarness, isDemo bool) []map[string]any {
		body := map[string]any{"data": []any{}}
		e.srv.mergeRouterBackendModels(body, "", isDemo)
		publishPublicModelIDsWithPolicy(body, &tier1Disclosure{}, nil)
		var out []map[string]any
		for _, raw := range body["data"].([]any) {
			out = append(out, raw.(map[string]any))
		}
		return out
	}
	find := func(entries []map[string]any, id string) map[string]any {
		for _, m := range entries {
			if m["id"] == id {
				return m
			}
		}
		return nil
	}
	on := newFreeHarness(t, true)
	entries := list(on, false)
	free := find(entries, freeTestModel)
	if free == nil {
		t.Fatalf("enabled free model must be listed: %v", entries)
	}
	if aliases, _ := free["aliases"].([]string); len(aliases) != 0 {
		t.Fatalf("free model must list no aliases, got %v", free["aliases"])
	}
	if find(entries, freeTestPaidModel) == nil && find(entries, freeTestPaidUpstream) == nil {
		t.Fatalf("paid model must stay listed: %v", entries)
	}
	if find(list(on, true), freeTestModel) != nil {
		t.Fatal("demo callers must not see the free model")
	}
	if find(list(newFreeHarness(t, false), false), freeTestModel) != nil {
		t.Fatal("disabled free model must not be listed")
	}
}

func TestFreeAccessNeverSellerOrOfflineEligible(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	admit := routedBillingAdmitResponse{Funding: "prepaid", FreeAccessApplied: true}
	if sellerRouteEligible(r, config.RouterBackendModelConfig{}, admit, "", false, false, false, false) {
		t.Fatal("a free hold must never route to a seller offer")
	}
	if sellerRouteEligible(r, config.RouterBackendModelConfig{FreeAccess: true}, routedBillingAdmitResponse{Funding: "prepaid"}, "", false, false, false, false) {
		t.Fatal("the free route must never route to a seller offer")
	}
	if !routedOfflineFreeSKU(freeTestModel, "") {
		t.Fatal("the free model must never be admitted offline")
	}
}

func TestFreeAccessModelsListOrderSlotsAndDiscovery(t *testing.T) {
	e := newFreeHarness(t, false)
	// A paid-first models[] list keeps the paid model; the free id listed
	// after it is dropped rather than collapsing the request onto free.
	rec := e.post("/v1/chat/completions", `{"model":"`+freeTestPaidModel+`","models":["`+freeTestPaidModel+`","`+freeTestModel+`"],"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("paid-first models[] with free access off: %d %s", rec.Code, rec.Body.String())
	}
	admits, _, _, _ := e.snapshot()
	if len(admits) != 1 || admits[0].FreeAccess || admits[0].Model == freeTestModel {
		t.Fatalf("paid-first list must be served as paid: %+v", admits)
	}
	// Free requests share the paid model's per-model slot cap.
	freeCfg, ok, _ := e.srv.routerBackend.matchFreeAccessModel(freeTestModel)
	if !ok {
		t.Fatalf("expected free route for %s", freeTestModel)
	}
	if got := e.srv.routerBackend.freeAccessSlotModelIDFor(freeCfg); got != freeTestPaidModel {
		t.Fatalf("free slot model = %q, want the paid model", got)
	}
	// Discovery never lets a -free spelling of the paid model replace it.
	mgr := e.srv.routerBackend
	for id, want := range map[string]bool{
		freeTestModel:                            true,
		"deepseek/deepseek-v4.1-flash-1214-free": true,
		"malibu/" + freeTestModel:                true,
		freeTestPaidModel:                        false,
		"other-model-free":                       false,
	} {
		if got := mgr.isFreeAccessSpelling(id, config.NormalizeModelKey(id)); got != want {
			t.Fatalf("isFreeAccessSpelling(%q) = %v, want %v", id, got, want)
		}
	}
}

func newRelayFirstHarness(t *testing.T, cacheSecret string, unlimited bool) (*freeHarness, *Server) {
	t.Helper()
	e := &freeHarness{admitMode: "ok", relayFreeStatus: http.StatusOK}
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			resp := routedBillingAdmitResponse{
				HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 1000,
				UnlimitedApplied: unlimited && !req.FreeAccess,
			}
			if req.FreeAccess {
				resp.BoundCredits, resp.FreeAccessApplied = 0, true
			}
			writeJSON(w, http.StatusOK, resp)
		case routedBillingClosePath:
			var req routedBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, map[string]any{"hold_id": req.HoldID, "gross_credits": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(coordSrv.Close)
	ok := func(w http.ResponseWriter, model string) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","model":"`+model+`","usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12},"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}
	relaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		e.mu.Lock()
		e.relayModels = append(e.relayModels, body.Model)
		e.relayRefs = append(e.relayRefs, r.Header.Get(freeAccessAccountRefHeader))
		e.relayClasses = append(e.relayClasses, r.Header.Get(trafficClassHeader))
		e.mu.Unlock()
		ok(w, body.Model)
	}))
	t.Cleanup(relaySrv.Close)
	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		e.directHits++
		e.directRefs = append(e.directRefs, r.Header.Get(freeAccessAccountRefHeader))
		e.mu.Unlock()
		ok(w, "direct")
	}))
	t.Cleanup(directSrv.Close)
	e.relayURL = relaySrv.URL + "/_relay/text"

	models := []config.RouterBackendModelConfig{{
		ID: freeTestPaidModel, UpstreamID: freeTestPaidUpstream, ContextWindow: 128000, MaxOutputTokens: 4096, APIKey: "sk-up",
		Upstreams: []config.RouterBackendUpstreamConfig{
			{BaseURL: e.relayURL, UpstreamID: freeTestPaidUpstream},
			{BaseURL: directSrv.URL, UpstreamID: "direct-1214"},
		},
	}}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Settlement.JournalRecoveryGraceSeconds = 10
		c.Quotas.AccountConcurrency = 8
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, BaseURL: e.relayURL, APIKey: "sk-up", TimeoutSeconds: 10,
			MaxConcurrency: 16, PerModelConcurrency: 8, CacheKeySecret: cacheSecret,
			BreakerFailureThreshold: 2, BreakerCooldownSeconds: 30, RateLimitCooldownSeconds: 30, Models: models,
			FreeAccess: config.RouterBackendFreeAccessConfig{Enabled: true},
		}
	}, func(s *Server) { e.srv = s })
	e.h = h
	e.key = createAccountAndKey(t, store, cfg, "acct_free")
	return e, e.srv
}

func TestRelayAccountRefPaidAndSpoofIgnored(t *testing.T) {
	e, _ := newRelayFirstHarness(t, "relay-ref-secret", false)
	want := e.srv.routerBackend.freeAccessAccountRef("acct_free")
	if !regexp.MustCompile(`^far_[0-9a-f]{32}$`).MatchString(want) {
		t.Fatalf("unexpected ref format %q", want)
	}
	rec := e.post("/v1/chat/completions", `{"model":"`+freeTestPaidModel+`","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`,
		map[string]string{freeAccessAccountRefHeader: "far_spoofedspoofedspoofed"})
	if rec.Code != http.StatusOK {
		t.Fatalf("paid relay request: %d %s", rec.Code, rec.Body.String())
	}
	recFree := e.post("/v1/chat/completions", `{"model":"`+freeTestModel+`","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if recFree.Code != http.StatusOK {
		t.Fatalf("free relay request: %d %s", recFree.Code, recFree.Body.String())
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.relayRefs) != 2 || e.relayRefs[0] != want || e.relayRefs[1] != want {
		t.Fatalf("paid and free relay requests must share opaque account ref %q, got %v", want, e.relayRefs)
	}
	if e.directHits != 0 {
		t.Fatalf("expected relay-first request not to hit direct upstream")
	}
}

func TestRelayAccountRefUnlimitedForwardsBothHeaders(t *testing.T) {
	e, _ := newRelayFirstHarness(t, "relay-ref-secret", true)
	want := e.srv.routerBackend.freeAccessAccountRef("acct_free")
	rec := e.post("/v1/chat/completions", `{"model":"`+freeTestPaidModel+`","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("unlimited relay request: %d %s", rec.Code, rec.Body.String())
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.relayRefs) != 1 || e.relayRefs[0] != want {
		t.Fatalf("unlimited relay ref = %v, want [%q]", e.relayRefs, want)
	}
	if len(e.relayClasses) != 1 || e.relayClasses[0] != trafficClassUnlimited {
		t.Fatalf("unlimited relay traffic class = %v, want [%q]", e.relayClasses, trafficClassUnlimited)
	}
}

func TestRelayAccountRefEmptySecretPaidSucceedsFreeFailsClosed(t *testing.T) {
	e, _ := newRelayFirstHarness(t, "relay-ref-secret", false)
	e.srv.routerBackend.cacheSecret = nil
	recPaid := e.post("/v1/chat/completions", `{"model":"`+freeTestPaidModel+`","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`,
		map[string]string{freeAccessAccountRefHeader: "far_spoofedspoofedspoofed"})
	if recPaid.Code != http.StatusOK {
		t.Fatalf("paid relay request with empty cacheSecret must succeed: %d %s", recPaid.Code, recPaid.Body.String())
	}
	recFree := e.post("/v1/chat/completions", `{"model":"`+freeTestModel+`","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if recFree.Code != http.StatusTooManyRequests {
		t.Fatalf("free relay request with empty cacheSecret must fail closed 429: %d %s", recFree.Code, recFree.Body.String())
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.relayRefs) != 1 || e.relayRefs[0] != "" {
		t.Fatalf("paid relay request with empty cacheSecret must send no account ref, got %v", e.relayRefs)
	}
}

func TestNewRoutedChatRequestAccountRefRelayOnly(t *testing.T) {
	ctx := withFreeAccessAccountRef(context.Background(), "far_0123456789abcdef0123456789abcdef")
	relayReq, err := newRoutedChatRequest(ctx, routedUpstreamTarget{baseURL: "https://relay.example/_relay/text", apiKey: "k"}, []byte(`{}`), false, nil)
	if err != nil {
		t.Fatalf("relay req: %v", err)
	}
	if got := relayReq.Header.Get(freeAccessAccountRefHeader); got != "far_0123456789abcdef0123456789abcdef" {
		t.Fatalf("relay req account ref = %q", got)
	}
	directReq, err := newRoutedChatRequest(ctx, routedUpstreamTarget{baseURL: "https://direct.example", apiKey: "k"}, []byte(`{}`), false, nil)
	if err != nil {
		t.Fatalf("direct req: %v", err)
	}
	if got := directReq.Header.Get(freeAccessAccountRefHeader); got != "" {
		t.Fatalf("direct req must not carry account ref, got %q", got)
	}
}

func TestRelayAccountRefSkippedForDemoAndWalletSubjects(t *testing.T) {
	cases := []struct {
		name    string
		subject usageSubject
	}{
		{"demo_identity", usageSubject{AccountID: "acct_1", DemoIdentity: "demo-id"}},
		{"wallet_session", usageSubject{AccountID: "acct_1", WalletSessionID: "ws_1"}},
		{"demo_prefix", usageSubject{AccountID: "demo:ip123"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, _ := newRelayFirstHarness(t, "relay-ref-secret", false)
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+freeTestPaidModel+`","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
			req.Header.Set(freeAccessAccountRefHeader, "far_spoofedspoofedspoofed")
			cfg, ok := e.srv.routerBackend.matchModel(freeTestPaidModel)
			if !ok {
				t.Fatalf("model missing")
			}
			rec := httptest.NewRecorder()
			chat := chatRequest{Model: freeTestPaidModel, MaxTokens: int64Ptr(64)}
			_ = e.srv.dispatchRoutedChatWithPolicy(rec, req, cfg, tc.subject, []byte(`{"model":"`+freeTestPaidModel+`","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`), chat, &demandTelemetryState{}, false, false, false, nil, e.srv.policy())
			e.mu.Lock()
			refs := append([]string(nil), e.relayRefs...)
			e.mu.Unlock()
			for _, ref := range refs {
				if ref != "" {
					t.Fatalf("%s must not forward account ref, got %q", tc.name, ref)
				}
			}
		})
	}
}

func int64Ptr(v int64) *int64 { return &v }

func TestFreeAccessMultiModelExpiredAndVerifiedIdentity(t *testing.T) {
	const (
		paidA     = "alpha-model"
		freeA     = "alpha-model-free"
		upstreamA = "alpha-free-upstream"
		paidB     = "beta-model"
		freeB     = "beta-model-free"
		upstreamB = "beta-free-upstream"
		paidExp   = "deepseek-v4.1-flash-1214"
		freeExp   = "deepseek-v4.1-flash-1214-free"
	)
	var (
		mu          sync.Mutex
		admits      []routedBillingAdmitRequest
		relayModels []string
	)
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case "/v1/models":
			writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			admits = append(admits, req)
			mu.Unlock()
			resp := routedBillingAdmitResponse{
				HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 0,
				FreeAccessApplied: req.FreeAccess,
			}
			writeJSON(w, http.StatusOK, resp)
		case routedBillingClosePath:
			var req routedBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, map[string]any{"hold_id": req.HoldID, "gross_credits": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(coordSrv.Close)

	relaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		relayModels = append(relayModels, body.Model)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","model":"`+body.Model+`","usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12},"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(relaySrv.Close)
	relayURL := relaySrv.URL + "/_relay/text"

	models := []config.RouterBackendModelConfig{
		{ID: paidA, UpstreamID: "alpha/paid", ContextWindow: 128000, MaxOutputTokens: 4096, APIKey: "sk-up", Upstreams: []config.RouterBackendUpstreamConfig{{BaseURL: relayURL, UpstreamID: "alpha/paid"}}},
		{ID: paidB, UpstreamID: "beta/paid", ContextWindow: 128000, MaxOutputTokens: 4096, APIKey: "sk-up", Upstreams: []config.RouterBackendUpstreamConfig{{BaseURL: relayURL, UpstreamID: "beta/paid"}}},
		{ID: paidExp, UpstreamID: "deepseek/deepseek-v4.1-flash-1214", ContextWindow: 128000, MaxOutputTokens: 4096, APIKey: "sk-up", Upstreams: []config.RouterBackendUpstreamConfig{{BaseURL: relayURL, UpstreamID: "deepseek/deepseek-v4.1-flash-1214"}}},
	}
	var srv *Server
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Settlement.JournalRecoveryGraceSeconds = 10
		c.Quotas.AccountConcurrency = 8
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, BaseURL: relayURL, APIKey: "sk-up", TimeoutSeconds: 10,
			MaxConcurrency: 16, PerModelConcurrency: 8, CacheKeySecret: "multi-free-secret",
			BreakerFailureThreshold: 2, BreakerCooldownSeconds: 30, RateLimitCooldownSeconds: 30,
			Models: models,
			FreeAccess: config.RouterBackendFreeAccessConfig{
				Enabled: true,
				Models: []config.RouterBackendFreeAccessModelConfig{
					{ModelID: freeA, PaidModelID: paidA, UpstreamID: upstreamA, MinTier: config.FreeAccessTierTestDrive, StartsAt: "2026-12-01T00:00:00Z", ExpiresAt: "2027-01-15T08:00:00+08:00"},
					{ModelID: freeB, PaidModelID: paidB, UpstreamID: upstreamB, MinTier: config.FreeAccessTierProPlus},
				},
			},
		}
	}, func(s *Server) { srv = s })

	keyOAuth := createAccountAndKey(t, store, cfg, "acct_oauth")
	keyInstant := createAccountAndKey(t, store, cfg, "acct_instant")
	if err := store.AddAccountIdentity(context.Background(), storage.AccountIdentity{AccountID: "acct_oauth", Provider: "github", ProviderUserID: "42", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := store.AddAccountIdentity(context.Background(), storage.AccountIdentity{AccountID: "acct_instant", Provider: "instant_email", ProviderUserID: "i@example.com", Email: "i@example.com", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}

	call := func(key, model string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Both active free models target their own UpstreamID.
	if rec := call(keyOAuth, freeA); rec.Code != http.StatusOK {
		t.Fatalf("freeA oauth: %d %s", rec.Code, rec.Body.String())
	}
	if rec := call(keyInstant, freeB); rec.Code != http.StatusOK {
		t.Fatalf("freeB instant: %d %s", rec.Code, rec.Body.String())
	}
	// Expired / unconfigured *-free slug refuses 429 pointing at its paid model, never billed as paid.
	recExp := call(keyOAuth, freeExp)
	if recExp.Code != http.StatusTooManyRequests || freeErrorCode(t, recExp) != errCodeFreeModelUnavailable {
		t.Fatalf("expired free model must return 429 free_model_unavailable: %d %s", recExp.Code, recExp.Body.String())
	}
	if got := recExp.Header().Get(freeAccessPaidAlternativeHeader); got != paidExp {
		t.Fatalf("expired free model %s = %q, want %q", freeAccessPaidAlternativeHeader, got, paidExp)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(admits) != 2 {
		t.Fatalf("expected 2 admits (expired must not admit), got %d: %+v", len(admits), admits)
	}
	if !admits[0].AccountVerified || admits[0].Model != freeA {
		t.Fatalf("oauth admit must forward AccountVerified=true: %+v", admits[0])
	}
	if admits[1].AccountVerified || admits[1].Model != freeB {
		t.Fatalf("instant_email admit must forward AccountVerified=false: %+v", admits[1])
	}
	if len(relayModels) != 2 || relayModels[0] != upstreamA || relayModels[1] != upstreamB {
		t.Fatalf("matched UpstreamID targeting mismatch: got %v, want [%s %s]", relayModels, upstreamA, upstreamB)
	}

	// /v1/models lists both active free models with min_tier, requires, and paid_alternative.
	body := map[string]any{"data": []any{}}
	srv.mergeRouterBackendModels(body, "", false)
	var foundA, foundB map[string]any
	for _, raw := range body["data"].([]any) {
		m := raw.(map[string]any)
		switch m["id"] {
		case freeA:
			foundA = m
		case freeB:
			foundB = m
		}
	}
	if foundA == nil || foundB == nil {
		t.Fatalf("expected both free models in /v1/models: A=%v B=%v", foundA != nil, foundB != nil)
	}
	metaA := foundA["free_access"].(map[string]any)
	metaB := foundB["free_access"].(map[string]any)
	if metaA["min_tier"] != config.FreeAccessTierTestDrive || metaA["paid_alternative"] != paidA || metaA["requires"] != "verified_account" {
		t.Fatalf("unexpected freeA metadata: %+v", metaA)
	}
	if metaB["min_tier"] != config.FreeAccessTierProPlus || metaB["paid_alternative"] != paidB || metaB["requires"] != "pro_max_or_unlimited_subscription" {
		t.Fatalf("unexpected freeB metadata: %+v", metaB)
	}
	// Rotation window: starts_at is omitted when unset; expires_at is always emitted (RFC 3339 UTC or explicit null).
	if metaA["starts_at"] != "2026-12-01T00:00:00Z" || metaA["expires_at"] != "2027-01-15T00:00:00Z" {
		t.Fatalf("freeA window: starts_at=%v expires_at=%v", metaA["starts_at"], metaA["expires_at"])
	}
	if _, ok := metaB["starts_at"]; ok {
		t.Fatalf("freeB has no window, starts_at must be omitted: %+v", metaB)
	}
	if val, ok := metaB["expires_at"]; !ok || val != nil {
		t.Fatalf("freeB has no expiry, expires_at must be present as nil (present=%v val=%v): %+v", ok, val, metaB)
	}
	// Also verify the serialized HTTP GET /v1/models wire format preserves explicit JSON null for expires_at.
	modelsReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	modelsReq.Header.Set("Authorization", "Bearer "+keyOAuth)
	modelsRec := httptest.NewRecorder()
	h.ServeHTTP(modelsRec, modelsReq)
	if modelsRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/models: %d %s", modelsRec.Code, modelsRec.Body.String())
	}
	var modelsWire struct {
		Data []struct {
			ID         string                     `json:"id"`
			FreeAccess map[string]json.RawMessage `json:"free_access"`
		} `json:"data"`
	}
	if err := json.Unmarshal(modelsRec.Body.Bytes(), &modelsWire); err != nil {
		t.Fatalf("decode GET /v1/models: %v\nbody=%s", err, modelsRec.Body.String())
	}
	var wireA, wireB map[string]json.RawMessage
	for _, m := range modelsWire.Data {
		switch m.ID {
		case freeA:
			wireA = m.FreeAccess
		case freeB:
			wireB = m.FreeAccess
		}
	}
	if wireA == nil || wireB == nil {
		t.Fatalf("GET /v1/models missing free models: A=%v B=%v body=%s", wireA != nil, wireB != nil, modelsRec.Body.String())
	}
	if string(wireA["starts_at"]) != `"2026-12-01T00:00:00Z"` || string(wireA["expires_at"]) != `"2027-01-15T00:00:00Z"` {
		t.Fatalf("wire freeA window: starts_at=%s expires_at=%s", wireA["starts_at"], wireA["expires_at"])
	}
	if _, ok := wireB["starts_at"]; ok {
		t.Fatalf("wire freeB must omit starts_at: %s", wireB["starts_at"])
	}
	if rawExp, ok := wireB["expires_at"]; !ok || string(rawExp) != "null" {
		t.Fatalf("wire freeB must serialize expires_at as explicit JSON null (present=%v raw=%q)", ok, string(rawExp))
	}
	// Each model's refusal names its own PaidModelID.
	recRefB := httptest.NewRecorder()
	srv.writeFreeAccessRefusal(recRefB, http.StatusForbidden, errCodeFreeModelSubscription, 0, paidB)
	if got := recRefB.Header().Get(freeAccessPaidAlternativeHeader); got != paidB {
		t.Fatalf("refusal paid header = %q, want %q", got, paidB)
	}
	// A missing PaidModelID in router_backend still fails closed (claimed as unroutable FreeAccess).
	srv.routerBackend.cfg.FreeAccess.Models = append(srv.routerBackend.cfg.FreeAccess.Models, config.RouterBackendFreeAccessModelConfig{
		ModelID: "ghost-free", PaidModelID: "ghost-paid", UpstreamID: "ghost-up", MinTier: config.FreeAccessTierEntryPaid,
	})
	ghostCfg, ghostOK, ghostHandled := srv.routerBackend.matchFreeAccessModel("ghost-free")
	if !ghostOK || !ghostHandled || !ghostCfg.FreeAccess || len(ghostCfg.Upstreams) != 0 || ghostCfg.FreeAccessPaidModelID != "ghost-paid" {
		t.Fatalf("missing PaidModelID must fail closed as unroutable FreeAccess: ok=%v handled=%v cfg=%+v", ghostOK, ghostHandled, ghostCfg)
	}
	// A multi-model / test_drive non-eligible admit must NOT wipe legacy st.freeGlobal.
	srv.cfg.RouterBackend.OfflineAdmit.Enabled = true
	srv.offlineAdmit.mu.Lock()
	srv.offlineAdmit.freeGlobal = 42
	srv.offlineAdmit.mu.Unlock()
	srv.observeRoutedAdmitForOfflineSince(
		routedBillingAdmitRequest{AccountID: "acct_oauth", Model: freeA, FreeAccess: true, AccountVerified: true},
		routedBillingAdmitResponse{Funding: "prepaid", FreeAccessApplied: true, FreeAccessTier: config.FreeAccessTierTestDrive, OfflineEligible: false},
		nil, nil,
	)
	srv.offlineAdmit.mu.Lock()
	gotGlobal := srv.offlineAdmit.freeGlobal
	srv.offlineAdmit.mu.Unlock()
	if gotGlobal != 42 {
		t.Fatalf("test_drive admit must not wipe st.freeGlobal: got %d, want 42", gotGlobal)
	}
}

func TestFreeAccessAccountVerifiedCompatRetry(t *testing.T) {
	var (
		mu     sync.Mutex
		admits []routedBillingAdmitRequest
	)
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			admits = append(admits, req)
			mu.Unlock()
			if req.AccountVerified {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": "invalid_request_body", "message": "unknown field"}})
				return
			}
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 0, FreeAccessApplied: req.FreeAccess,
			})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(coordSrv.Close)
	relaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","model":"`+freeTestModel+`","usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7},"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(relaySrv.Close)
	relayURL := relaySrv.URL + "/_relay/text"
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Settlement.JournalRecoveryGraceSeconds = 10
		c.Quotas.AccountConcurrency = 8
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, BaseURL: relayURL, APIKey: "sk-up", TimeoutSeconds: 10,
			MaxConcurrency: 16, PerModelConcurrency: 8, CacheKeySecret: "compat-secret",
			Models: []config.RouterBackendModelConfig{{
				ID: freeTestPaidModel, UpstreamID: freeTestPaidUpstream, ContextWindow: 128000, MaxOutputTokens: 4096, APIKey: "sk-up",
				Upstreams: []config.RouterBackendUpstreamConfig{{BaseURL: relayURL, UpstreamID: freeTestPaidUpstream}},
			}},
			FreeAccess: config.RouterBackendFreeAccessConfig{Enabled: true},
		}
	}, func(*Server) {})
	key := createAccountAndKey(t, store, cfg, "acct_compat")
	if err := store.AddAccountIdentity(context.Background(), storage.AccountIdentity{AccountID: "acct_compat", Provider: "github", ProviderUserID: "99", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+freeTestModel+`","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("compat retry must succeed for paid-tier free access: %d %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(admits) != 2 || !admits[0].AccountVerified || admits[1].AccountVerified {
		t.Fatalf("expected [AccountVerified=true, AccountVerified=false], got %+v", admits)
	}
	// Empty paidAlt in multi-model mode must not fall back to the legacy default model.
	recEmpty := httptest.NewRecorder()
	srvEmpty := &Server{routerBackend: &routerBackendManager{cfg: config.RouterBackendConfig{
		FreeAccess: config.RouterBackendFreeAccessConfig{
			Enabled: true,
			Models:  []config.RouterBackendFreeAccessModelConfig{{ModelID: "alpha-free", PaidModelID: "alpha", UpstreamID: "alpha-free"}},
		},
	}}}
	srvEmpty.writeFreeAccessRefusal(recEmpty, http.StatusTooManyRequests, errCodeFreeModelUnavailable, 0, "")
	if got := recEmpty.Header().Get(freeAccessPaidAlternativeHeader); got != "" {
		t.Fatalf("multi-model empty paidAlt must not emit legacy %s header, got %q", freeAccessPaidAlternativeHeader, got)
	}
	// Exact registered routed model whose own ID ends in -free is never shadowed.
	mgrExact := newRouterBackendManagerForTest(config.RouterBackendConfig{
		Enabled: true,
		Models: []config.RouterBackendModelConfig{
			{ID: "special-free", UpstreamID: "special/paid"},
			{ID: "special", UpstreamID: "special/base"},
		},
	})
	if _, _, handled := mgrExact.matchFreeAccessModel("special-free"); handled {
		t.Fatal("exact registered -free model ID must not be shadowed")
	}
}

func newRouterBackendManagerForTest(cfg config.RouterBackendConfig) *routerBackendManager {
	m := &routerBackendManager{cfg: cfg}
	m.state.Store(buildRouterBackendState(cfg.Models, 1, nil, 1, time.Second, 0, "", 0, time.Time{}))
	return m
}

func TestFreeAccessModelConfigBoundsClamping(t *testing.T) {
	paidHigh := config.RouterBackendModelConfig{ID: "p", MaxOutputTokens: 65536, ContextWindow: 524288}
	paidLow := config.RouterBackendModelConfig{ID: "p", MaxOutputTokens: 4096, ContextWindow: 32768}
	paidZero := config.RouterBackendModelConfig{ID: "p"}

	for _, tc := range []struct {
		name    string
		paid    config.RouterBackendModelConfig
		entry   config.RouterBackendFreeAccessModelConfig
		wantOut int64
		wantCtx int
	}{
		{"test_drive_defaults_clamp_high", paidHigh, config.RouterBackendFreeAccessModelConfig{ModelID: "m-free", MinTier: config.FreeAccessTierTestDrive}, 16384, 131072},
		{"test_drive_defaults_fill_zero", paidZero, config.RouterBackendFreeAccessModelConfig{ModelID: "m-free", MinTier: config.FreeAccessTierTestDrive}, 16384, 131072},
		{"test_drive_keeps_lower_paid", paidLow, config.RouterBackendFreeAccessModelConfig{ModelID: "m-free", MinTier: config.FreeAccessTierTestDrive}, 4096, 32768},
		{"explicit_clamped_to_paid", paidLow, config.RouterBackendFreeAccessModelConfig{ModelID: "m-free", MinTier: config.FreeAccessTierEntryPaid, MaxOutputTokens: 8192, ContextWindow: 65536}, 4096, 32768},
		{"explicit_caps_high_paid", paidHigh, config.RouterBackendFreeAccessModelConfig{ModelID: "m-free", MinTier: config.FreeAccessTierProPlus, MaxOutputTokens: 8192, ContextWindow: 65536}, 8192, 65536},
		{"explicit_fills_zero_paid", paidZero, config.RouterBackendFreeAccessModelConfig{ModelID: "m-free", MinTier: config.FreeAccessTierEntryPaid, MaxOutputTokens: 8192, ContextWindow: 65536}, 8192, 65536},
		{"entry_paid_keeps_paid_when_unset", paidHigh, config.RouterBackendFreeAccessModelConfig{ModelID: "m-free", MinTier: config.FreeAccessTierEntryPaid}, 65536, 524288},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := freeAccessModelConfig(tc.paid, tc.entry)
			if got.MaxOutputTokens != tc.wantOut || got.ContextWindow != tc.wantCtx {
				t.Fatalf("got (max_out=%d, ctx=%d), want (%d, %d)", got.MaxOutputTokens, got.ContextWindow, tc.wantOut, tc.wantCtx)
			}
		})
	}
}

func TestFreeAccessRefusalsPreservedOnResponsesAndMessages(t *testing.T) {
	type refusalCase struct {
		name               string
		admitMode          string
		relayStatus        int
		relayRetryAfter    string
		wantStatus         int
		wantCode           string
		wantResponsesType  string
		wantAnthropicType  string
		wantRetryable      bool
		wantMsg            string
		wantRetryAfterMode string // "none", "exact:120", "day", "positive"
	}

	cases := []refusalCase{
		{
			name:               "requires_subscription",
			admitMode:          "nosub",
			relayStatus:        http.StatusOK,
			wantStatus:         http.StatusForbidden,
			wantCode:           errCodeFreeModelSubscription,
			wantResponsesType:  "permission_error",
			wantAnthropicType:  "permission_error",
			wantRetryable:      false,
			wantMsg:            "The free model needs an active paid subscription. Use " + freeTestPaidModel + " (paid) instead.",
			wantRetryAfterMode: "none",
		},
		{
			name:               "daily_limit",
			admitMode:          "limit",
			relayStatus:        http.StatusOK,
			wantStatus:         http.StatusTooManyRequests,
			wantCode:           errCodeFreeModelDailyLimit,
			wantResponsesType:  "rate_limit_exceeded",
			wantAnthropicType:  "rate_limit_error",
			wantRetryable:      true,
			wantMsg:            "Daily free request limit reached. Use " + freeTestPaidModel + " (paid) instead.",
			wantRetryAfterMode: "day",
		},
		{
			name:               "unavailable_from_coordinator",
			admitMode:          "unaware",
			relayStatus:        http.StatusOK,
			wantStatus:         http.StatusTooManyRequests,
			wantCode:           errCodeFreeModelUnavailable,
			wantResponsesType:  "rate_limit_exceeded",
			wantAnthropicType:  "rate_limit_error",
			wantRetryable:      true,
			wantMsg:            "Free capacity is unavailable right now. Use " + freeTestPaidModel + " (paid) instead.",
			wantRetryAfterMode: "positive",
		},
		{
			name:               "unavailable_from_relay_dynamic_retry_after",
			admitMode:          "ok",
			relayStatus:        http.StatusTooManyRequests,
			relayRetryAfter:    "120",
			wantStatus:         http.StatusTooManyRequests,
			wantCode:           errCodeFreeModelUnavailable,
			wantResponsesType:  "rate_limit_exceeded",
			wantAnthropicType:  "rate_limit_error",
			wantRetryable:      true,
			wantMsg:            "Free capacity is unavailable right now. Use " + freeTestPaidModel + " (paid) instead.",
			wantRetryAfterMode: "exact:120",
		},
	}

	endpoints := []struct {
		name string
		path string
		body string
	}{
		{
			name: "responses_non_stream",
			path: "/v1/responses",
			body: `{"model":"` + freeTestModel + `","input":"hi","max_output_tokens":64,"stream":false}`,
		},
		{
			name: "responses_stream",
			path: "/v1/responses",
			body: `{"model":"` + freeTestModel + `","input":"hi","max_output_tokens":64,"stream":true}`,
		},
		{
			name: "messages_non_stream",
			path: "/v1/messages",
			body: `{"model":"` + freeTestModel + `","max_tokens":64,"stream":false,"messages":[{"role":"user","content":"hi"}]}`,
		},
		{
			name: "messages_stream",
			path: "/v1/messages",
			body: `{"model":"` + freeTestModel + `","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`,
		},
	}

	for _, tc := range cases {
		for _, ep := range endpoints {
			t.Run(tc.name+"/"+ep.name, func(t *testing.T) {
				e := newFreeHarness(t, true)
				e.admitMode = tc.admitMode
				e.relayFreeStatus = tc.relayStatus
				e.relayFreeRetryAfter = tc.relayRetryAfter

				rec := e.post(ep.path, ep.body, nil)
				if rec.Code != tc.wantStatus {
					t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.wantStatus, rec.Body.String())
				}

				var env struct {
					Type  string `json:"type"`
					Error struct {
						Type      string `json:"type"`
						Code      string `json:"code"`
						Message   string `json:"message"`
						Retryable *bool  `json:"retryable"`
					} `json:"error"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
					t.Fatalf("decode error envelope: %v; body=%s", err, rec.Body.String())
				}
				wantType := tc.wantResponsesType
				if strings.HasPrefix(ep.path, "/v1/messages") {
					wantType = tc.wantAnthropicType
					if env.Type != "error" {
						t.Fatalf("top-level type = %q, want %q; body=%s", env.Type, "error", rec.Body.String())
					}
				}
				if env.Error.Code != tc.wantCode {
					t.Fatalf("code = %q, want %q; body=%s", env.Error.Code, tc.wantCode, rec.Body.String())
				}
				if env.Error.Type != wantType {
					t.Fatalf("type = %q, want %q; body=%s", env.Error.Type, wantType, rec.Body.String())
				}
				if env.Error.Retryable == nil || *env.Error.Retryable != tc.wantRetryable {
					t.Fatalf("retryable = %v, want %v; body=%s", env.Error.Retryable, tc.wantRetryable, rec.Body.String())
				}
				if env.Error.Message != tc.wantMsg {
					t.Fatalf("message = %q, want %q", env.Error.Message, tc.wantMsg)
				}
				if gotAlt := rec.Header().Get(freeAccessPaidAlternativeHeader); gotAlt != freeTestPaidModel {
					t.Fatalf("%s = %q, want %q", freeAccessPaidAlternativeHeader, gotAlt, freeTestPaidModel)
				}
				gotRA := rec.Header().Get("Retry-After")
				switch tc.wantRetryAfterMode {
				case "none":
					if gotRA != "" {
						t.Fatalf("Retry-After = %q, want empty", gotRA)
					}
				case "exact:120":
					if gotRA != "120" {
						t.Fatalf("Retry-After = %q, want %q", gotRA, "120")
					}
				case "day":
					ra, err := strconv.Atoi(gotRA)
					if err != nil || ra <= 0 || ra > 86400 {
						t.Fatalf("Retry-After = %q, want 1..86400", gotRA)
					}
				case "positive":
					ra, err := strconv.Atoi(gotRA)
					if err != nil || ra <= 0 {
						t.Fatalf("Retry-After = %q, want positive integer", gotRA)
					}
				}
			})
		}
	}

	// Verify anthropicErrorTypeFromOpenAI fallback switch maps free_model_* even without openAIType.
	for code, want := range map[string]string{
		errCodeFreeModelSubscription: "permission_error",
		errCodeFreeModelDailyLimit:   "rate_limit_error",
		errCodeFreeModelUnavailable:  "rate_limit_error",
	} {
		if got := anthropicErrorTypeFromOpenAI("", code); got != want {
			t.Fatalf("anthropicErrorTypeFromOpenAI(\"\", %q) = %q, want %q", code, got, want)
		}
		if got := anthropicErrorTypeFromOpenAI("unknown_type", code); got != want {
			t.Fatalf("anthropicErrorTypeFromOpenAI(\"unknown_type\", %q) = %q, want %q", code, got, want)
		}
	}
}

func TestFreeAccessDiscoveredVisionPropagationAndPreflight(t *testing.T) {
	t.Run("vendor-prefixed and bare -free discovery with vision false", func(t *testing.T) {
		for _, tc := range []struct {
			name               string
			discoveredFreeID   string
			requireRateCardRow bool
		}{
			{name: "vendor-prefixed id", discoveredFreeID: "deepseek/" + freeTestModel},
			{name: "bare id", discoveredFreeID: freeTestModel},
			{name: "vendor-prefixed filtered by require_rate_card_row", discoveredFreeID: "deepseek/" + freeTestModel, requireRateCardRow: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var relayCalls int
				var relayMu sync.Mutex
				relaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/_relay/or/v1/models" {
						writeJSON(w, http.StatusOK, map[string]any{
							"data": []map[string]any{
								{
									"id":             freeTestPaidUpstream,
									"context_length": 131072,
									"capabilities":   map[string]any{"vision": true, "tools": true},
								},
								{
									"id":             tc.discoveredFreeID,
									"context_length": 65536,
									"capabilities":   map[string]any{"vision": false, "tools": false},
								},
							},
						})
						return
					}
					relayMu.Lock()
					relayCalls++
					relayMu.Unlock()
					writeJSON(w, http.StatusOK, map[string]any{
						"id": "c1", "object": "chat.completion", "model": freeTestModel,
						"usage":   map[string]any{"prompt_tokens": 5, "completion_tokens": 1, "total_tokens": 6},
						"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": "ok"}, "finish_reason": "stop"}},
					})
				}))
				defer relaySrv.Close()

				coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/poolz":
						writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
					case "/v1/models":
						writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": []any{}})
					case publicRateCardPath:
						writeJSON(w, http.StatusOK, map[string]any{
							"rows": map[string]any{
								freeTestPaidUpstream: map[string]any{"input_per_1m_usd": 0.1, "output_per_1m_usd": 0.2},
							},
						})
					case routedBillingAdmitPath:
						var req routedBillingAdmitRequest
						_ = json.NewDecoder(r.Body).Decode(&req)
						writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
							HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
							Model: req.Model, Funding: "prepaid", Day: req.Day,
							BoundCredits: 0, FreeAccessApplied: req.FreeAccess,
						})
					case routedBillingClosePath:
						writeJSON(w, http.StatusOK, map[string]any{"settled": true, "gross_credits": 0})
					default:
						w.WriteHeader(http.StatusNotFound)
					}
				}))
				defer coordSrv.Close()

				inlineTrue := true
				var srv *Server
				h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
					c.Coordinator.BuyerURL = coordSrv.URL
					c.Coordinator.OperatorURL = coordSrv.URL
					c.Coordinator.ServiceToken = "svc-tok"
					c.Quotas.AccountConcurrency = 8
					c.RouterBackend = config.RouterBackendConfig{
						Enabled: true, BaseURL: relaySrv.URL + "/_relay/or", APIKey: "sk-relay", TimeoutSeconds: 10,
						MaxConcurrency: 16, PerModelConcurrency: 8, BreakerFailureThreshold: 3, BreakerCooldownSeconds: 60,
						CacheKeySecret: "free-vision-secret",
						Discovery: config.RouterBackendDiscoveryConfig{
							Enabled:            true,
							RequireRateCardRow: tc.requireRateCardRow,
							Sources: []config.RouterBackendDiscoverySourceConfig{
								{BaseURL: relaySrv.URL + "/_relay/or", APIKey: "sk-relay"},
							},
						},
						Models: []config.RouterBackendModelConfig{{
							ID:                    freeTestPaidModel,
							UpstreamID:            freeTestPaidUpstream,
							ContextWindow:         131072,
							MaxOutputTokens:       4096,
							Vision:                true,
							Tools:                 true,
							AllowRemoteImageURLs:  true,
							InlineRemoteImageURLs: &inlineTrue,
							Upstreams: []config.RouterBackendUpstreamConfig{
								{BaseURL: relaySrv.URL + "/_relay/or", APIKey: "sk-relay", UpstreamID: freeTestPaidUpstream},
							},
						}},
						FreeAccess: config.RouterBackendFreeAccessConfig{
							Enabled: true,
							Models: []config.RouterBackendFreeAccessModelConfig{{
								ModelID:     freeTestModel,
								PaidModelID: freeTestPaidModel,
								UpstreamID:  freeTestModel,
								MinTier:     config.FreeAccessTierEntryPaid,
							}},
						},
					}
				}, func(s *Server) { srv = s })
				key := createAccountAndKey(t, store, cfg, "acct_free_vision")
				if tc.requireRateCardRow {
					srv.storePublicFeed(publicRateCardMergedKey, http.StatusOK, http.Header{"Content-Type": {"application/json"}}, []byte(`{"rows":{"`+freeTestPaidUpstream+`":{"input_per_1m_usd":0.1,"output_per_1m_usd":0.2}}}`))
				}

				if _, err := srv.RefreshRouterBackendDiscovery(t.Context()); err != nil {
					t.Fatalf("RefreshRouterBackendDiscovery: %v", err)
				}

				assertVisionState := func(phase string) {
					t.Helper()
					// Paid parent retains vision: true and is never overwritten by -free discovery.
					paidCfg, paidOK := srv.routerBackend.matchModel(freeTestPaidModel)
					if !paidOK || !paidCfg.Vision || paidCfg.ContextWindow != 131072 || !paidCfg.Tools {
						t.Fatalf("%s: paid parent altered by -free discovery: ok=%v vision=%v ctx=%d tools=%v", phase, paidOK, paidCfg.Vision, paidCfg.ContextWindow, paidCfg.Tools)
					}
					freeCfg, freeOK := srv.routerBackend.matchModel(freeTestModel)
					if !freeOK || freeCfg.Vision || freeCfg.AllowRemoteImageURLs || freeCfg.EffectiveInlineRemoteImageURLs() {
						t.Fatalf("%s: free route kept vision flags: ok=%v vision=%v allowRemote=%v inline=%v", phase, freeOK, freeCfg.Vision, freeCfg.AllowRemoteImageURLs, freeCfg.EffectiveInlineRemoteImageURLs())
					}

					// /v1/models advertises vision: false on -free and vision: true on paid parent.
					mReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
					mReq.Header.Set("Authorization", "Bearer "+key)
					mRec := httptest.NewRecorder()
					h.ServeHTTP(mRec, mReq)
					if mRec.Code != http.StatusOK {
						t.Fatalf("%s: GET /v1/models status=%d body=%s", phase, mRec.Code, mRec.Body.String())
					}
					var modelsResp struct {
						Data []struct {
							ID           string         `json:"id"`
							Capabilities map[string]any `json:"capabilities"`
						} `json:"data"`
					}
					if err := json.Unmarshal(mRec.Body.Bytes(), &modelsResp); err != nil {
						t.Fatalf("%s: decode /v1/models: %v", phase, err)
					}
					var sawPaid, sawFree bool
					for _, m := range modelsResp.Data {
						switch m.ID {
						case freeTestPaidModel:
							sawPaid = true
							if v, _ := m.Capabilities["vision"].(bool); !v {
								t.Fatalf("%s: /v1/models paid %s vision=%v, want true", phase, m.ID, m.Capabilities["vision"])
							}
						case freeTestModel:
							sawFree = true
							if v, ok := m.Capabilities["vision"].(bool); !ok || v {
								t.Fatalf("%s: /v1/models free %s vision=%v (present=%v), want false", phase, m.ID, m.Capabilities["vision"], ok)
							}
						}
					}
					if !sawPaid || !sawFree {
						t.Fatalf("%s: /v1/models missing models: sawPaid=%v sawFree=%v", phase, sawPaid, sawFree)
					}
				}

				assertVisionState("after-discovery")

				// Image request on /v1/chat/completions rejected at preflight with 400 unsupported_media, 0 relay calls.
				imgChatReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+freeTestModel+`","max_tokens":16,"messages":[{"role":"user","content":[{"type":"text","text":"describe"},{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}}]}]}`))
				imgChatReq.Header.Set("Authorization", "Bearer "+key)
				imgChatReq.Header.Set("Content-Type", "application/json")
				imgChatRec := httptest.NewRecorder()
				h.ServeHTTP(imgChatRec, imgChatReq)
				if imgChatRec.Code != http.StatusBadRequest || !strings.Contains(imgChatRec.Body.String(), "unsupported_media") {
					t.Fatalf("chat image preflight got status=%d body=%s, want 400 unsupported_media", imgChatRec.Code, imgChatRec.Body.String())
				}

				// Image request on /v1/messages rejected at preflight with 400 unsupported_media, 0 relay calls.
				imgMsgReq := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"`+freeTestModel+`","max_tokens":16,"messages":[{"role":"user","content":[{"type":"text","text":"describe"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}}]}]}`))
				imgMsgReq.Header.Set("Authorization", "Bearer "+key)
				imgMsgReq.Header.Set("Content-Type", "application/json")
				imgMsgReq.Header.Set("anthropic-version", "2023-06-01")
				imgMsgRec := httptest.NewRecorder()
				h.ServeHTTP(imgMsgRec, imgMsgReq)
				if imgMsgRec.Code != http.StatusBadRequest || !strings.Contains(imgMsgRec.Body.String(), "unsupported_media") {
					t.Fatalf("anthropic image preflight got status=%d body=%s, want 400 unsupported_media", imgMsgRec.Code, imgMsgRec.Body.String())
				}

				relayMu.Lock()
				calls := relayCalls
				relayMu.Unlock()
				if calls != 0 {
					t.Fatalf("expected 0 upstream relay calls on preflight rejection, got %d", calls)
				}

				// Policy reload must publish a new state and preserve freeDiscoveredVision.
				stateBeforePolicy := srv.routerBackend.currentState()
				if err := srv.routerBackend.applyDynamicRoutesWithCommit(nil, nil, srv.policy(), srv.now().UTC(), nil); err != nil {
					t.Fatalf("applyDynamicRoutesWithCommit: %v", err)
				}
				stateAfterPolicy := srv.routerBackend.currentState()
				if stateAfterPolicy == stateBeforePolicy {
					t.Fatal("applyDynamicRoutesWithCommit did not publish a new routerBackendState")
				}
				assertVisionState("after-policy-reload")

				// Snapshot reload must publish a new versioned state and preserve freeDiscoveredVision.
				snapPub, snapPriv, err := ed25519.GenerateKey(nil)
				if err != nil {
					t.Fatal(err)
				}
				srv.routerBackend.cfg.SnapshotPublicKeys = map[string]string{"snap-k1": base64.StdEncoding.EncodeToString(snapPub)}
				snapNow := srv.now().UTC()
				snapRaw, err := json.Marshal(map[string]any{
					"schema_version": routerSnapshotSchemaV1,
					"version":        1,
					"generated_at":   snapNow.Format(time.RFC3339),
					"models": []map[string]any{{
						"id":                      freeTestPaidModel,
						"upstream_id":             freeTestPaidUpstream,
						"context_window":          131072,
						"max_output_tokens":       4096,
						"vision":                  true,
						"tools":                   true,
						"allow_remote_image_urls": true,
						"upstreams": []map[string]any{
							{"base_url": relaySrv.URL + "/_relay/or", "upstream_id": freeTestPaidUpstream},
						},
					}},
				})
				if err != nil {
					t.Fatal(err)
				}
				snapSigRaw, _ := json.Marshal(map[string]string{
					"key_id":           "snap-k1",
					"signature_base64": base64.StdEncoding.EncodeToString(ed25519.Sign(snapPriv, snapRaw)),
				})
				snapStatus, err := srv.routerBackend.reloadSnapshotBytes(snapRaw, snapSigRaw, snapNow, false)
				if err != nil {
					t.Fatalf("reloadSnapshotBytes: %v", err)
				}
				if snapStatus.SnapshotVersion != 1 || srv.routerBackend.currentState() == stateAfterPolicy {
					t.Fatalf("reloadSnapshotBytes did not advance state: status=%+v", snapStatus)
				}
				assertVisionState("after-snapshot-reload")
			})
		}
	})
}

func TestFreeAccessDiscoveredVisionDoesNotWidenAndResolvesCollisions(t *testing.T) {
	trueVal := true
	falseVal := false

	// 1. Discovered true never widens paid vision=false.
	paidNoVision := config.RouterBackendModelConfig{ID: "m", Vision: false}
	got := applyFreeAccessDiscoveredVision(paidNoVision, &trueVal)
	if got.Vision {
		t.Fatal("applyFreeAccessDiscoveredVision widened Vision=false to true")
	}

	// 2. Discovered true preserves paid vision=true.
	paidVision := config.RouterBackendModelConfig{ID: "m", Vision: true, AllowRemoteImageURLs: true, InlineRemoteImageURLs: &trueVal}
	got = applyFreeAccessDiscoveredVision(paidVision, &trueVal)
	if !got.Vision || !got.AllowRemoteImageURLs || got.InlineRemoteImageURLs == nil || !*got.InlineRemoteImageURLs {
		t.Fatalf("discovered true altered vision flags: %+v", got)
	}
	paidInlineVision := config.RouterBackendModelConfig{ID: "m", Vision: true, InlineRemoteImageURLs: &trueVal}
	got = applyFreeAccessDiscoveredVision(paidInlineVision, &trueVal)
	if !got.Vision || !got.EffectiveInlineRemoteImageURLs() {
		t.Fatalf("discovered true altered inline vision flags: %+v", got)
	}

	// 3. Discovered false clears all vision flags.
	got = applyFreeAccessDiscoveredVision(paidVision, &falseVal)
	if got.Vision || got.AllowRemoteImageURLs || got.InlineRemoteImageURLs != nil || got.EffectiveInlineRemoteImageURLs() {
		t.Fatalf("discovered false left vision flags set: %+v", got)
	}

	// 4. Nil leaves paid config unchanged.
	got = applyFreeAccessDiscoveredVision(paidVision, nil)
	if !got.Vision || !got.AllowRemoteImageURLs {
		t.Fatalf("nil discovery altered paid config: %+v", got)
	}

	// 5. Key lookup precedence and cross-vendor isolation.
	b := newFreeDiscoveredVisionBuilder()
	b.add("vendor-a/shared-free", false)
	b.add("vendor-b/shared-free", true)
	b.add("vendor-c/shared-free", false) // 3rd vendor must NOT resurrect conflicting bare key
	b.add("vendor-x/exact-wins-free", false)
	b.add("exact-wins-free", true)
	b.add("vendor-y/only-prefixed-free", false)
	b.add("only-bare-free", false)
	m := b.build()

	assertLookup := func(name string, entry config.RouterBackendFreeAccessModelConfig, want *bool) {
		t.Helper()
		res := m.lookup(entry)
		if want == nil {
			if res != nil {
				t.Fatalf("%s: got %v, want nil", name, *res)
			}
			return
		}
		if res == nil || *res != *want {
			t.Fatalf("%s: got %v, want %v", name, res, *want)
		}
	}

	assertLookup("vendor-a exact", config.RouterBackendFreeAccessModelConfig{ModelID: "shared-free", UpstreamID: "vendor-a/shared-free"}, &falseVal)
	assertLookup("vendor-b exact", config.RouterBackendFreeAccessModelConfig{ModelID: "shared-free", UpstreamID: "vendor-b/shared-free"}, &trueVal)
	assertLookup("conflicting bare dropped and stays sticky across 3rd vendor", config.RouterBackendFreeAccessModelConfig{ModelID: "shared-free", UpstreamID: "shared-free"}, nil)
	assertLookup("unlisted vendor never bleeds", config.RouterBackendFreeAccessModelConfig{ModelID: "shared-free", UpstreamID: "vendor-d/shared-free"}, nil)
	assertLookup("exact bare wins over prefixed fallback", config.RouterBackendFreeAccessModelConfig{ModelID: "exact-wins-free", UpstreamID: "exact-wins-free"}, &trueVal)
	assertLookup("prefixed discovered matches bare config", config.RouterBackendFreeAccessModelConfig{ModelID: "only-prefixed-free", UpstreamID: "only-prefixed-free"}, &falseVal)
	assertLookup("prefixed discovered does not bleed into different vendor upstream", config.RouterBackendFreeAccessModelConfig{ModelID: "only-prefixed-free", UpstreamID: "other/only-prefixed-free"}, nil)
	assertLookup("bare discovered matches vendor-prefixed upstream", config.RouterBackendFreeAccessModelConfig{ModelID: "alias-free", UpstreamID: "vendor/only-bare-free"}, &falseVal)

	// 6. First-seen wins for duplicate exact keys and must NOT poison bare fallback.
	b2 := newFreeDiscoveredVisionBuilder()
	b2.add("vendor-a/dup-free", false)
	b2.add("vendor-a/dup-free", true)
	m2 := b2.build()
	res := m2.lookup(config.RouterBackendFreeAccessModelConfig{ModelID: "dup-free", UpstreamID: "vendor-a/dup-free"})
	if res == nil || *res {
		t.Fatalf("first-seen duplicate exact key got %v, want false", res)
	}
	resBare := m2.lookup(config.RouterBackendFreeAccessModelConfig{ModelID: "dup-free", UpstreamID: "dup-free"})
	if resBare == nil || *resBare {
		t.Fatalf("duplicate exact key poisoned bare lookup: got %v, want false", resBare)
	}
}

func TestFreeAccessDiscoveredVisionPartialSourceFailureAndDuplicateResponseIDs(t *testing.T) {
	var src0Fail sync.Mutex
	failSrc0 := false
	src0 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		src0Fail.Lock()
		shouldFail := failSrc0
		src0Fail.Unlock()
		if shouldFail {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		// Include a duplicate -free entry without capabilities after the explicit
		// vision: false entry to confirm per-entry capture preserves explicit false.
		writeJSON(w, http.StatusOK, map[string]any{
			"data": []map[string]any{
				{
					"id":             freeTestPaidUpstream,
					"context_length": 131072,
					"capabilities":   map[string]any{"vision": true},
				},
				{
					"id":             "deepseek/" + freeTestModel,
					"context_length": 65536,
					"capabilities":   map[string]any{"vision": false},
				},
				{
					"id":             "deepseek/" + freeTestModel,
					"context_length": 65536,
				},
			},
		})
	}))
	defer src0.Close()

	src1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"data": []map[string]any{}})
	}))
	defer src1.Close()

	var srv *Server
	_, _, _, _ = newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, BaseURL: src0.URL + "/_relay/or", APIKey: "sk-relay", TimeoutSeconds: 10,
			MaxConcurrency: 16, PerModelConcurrency: 8, BreakerFailureThreshold: 3, BreakerCooldownSeconds: 60,
			CacheKeySecret: "partial-fail-secret",
			Discovery: config.RouterBackendDiscoveryConfig{
				Enabled: true,
				Sources: []config.RouterBackendDiscoverySourceConfig{
					{BaseURL: src0.URL + "/_relay/or", APIKey: "sk-0"},
					{BaseURL: src1.URL + "/_relay/or", APIKey: "sk-1"},
				},
			},
			Models: []config.RouterBackendModelConfig{{
				ID: freeTestPaidModel, UpstreamID: freeTestPaidUpstream, ContextWindow: 131072, MaxOutputTokens: 4096,
				Vision: true,
				Upstreams: []config.RouterBackendUpstreamConfig{
					{BaseURL: src0.URL + "/_relay/or", APIKey: "sk-0", UpstreamID: freeTestPaidUpstream},
				},
			}},
			FreeAccess: config.RouterBackendFreeAccessConfig{
				Enabled: true,
				Models: []config.RouterBackendFreeAccessModelConfig{{
					ModelID: freeTestModel, PaidModelID: freeTestPaidModel, UpstreamID: freeTestModel,
					MinTier: config.FreeAccessTierEntryPaid,
				}},
			},
		}
	}, func(s *Server) { srv = s })

	if _, err := srv.RefreshRouterBackendDiscovery(t.Context()); err != nil {
		t.Fatalf("initial RefreshRouterBackendDiscovery: %v", err)
	}
	freeCfg, ok := srv.routerBackend.matchModel(freeTestModel)
	if !ok || freeCfg.Vision {
		t.Fatalf("after initial discovery with duplicate stub entry: ok=%v vision=%v, want ok=true vision=false", ok, freeCfg.Vision)
	}

	// Fail source 0 on refresh 2 while source 1 succeeds empty; cached source 0
	// freeDiscoveredVision must survive partial source failure.
	src0Fail.Lock()
	failSrc0 = true
	src0Fail.Unlock()
	if _, err := srv.RefreshRouterBackendDiscovery(t.Context()); err == nil {
		t.Fatal("expected partial source error from failing source 0")
	}
	freeCfg, ok = srv.routerBackend.matchModel(freeTestModel)
	if !ok || freeCfg.Vision {
		t.Fatalf("after partial source failure: ok=%v vision=%v, want ok=true vision=false", ok, freeCfg.Vision)
	}
}
