package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

// Routed offline admit (SPEC-006-R030 item 3).

const offlineTestModel = "deepseek/deepseek-v4.1-flash-uncensored"

// offlineCoordinator is a fake coordinator for the routed billing lane.
type offlineCoordinator struct {
	srv *httptest.Server

	mu          sync.Mutex
	admitMode   string // "ok" (default), "503", "404", "paced"
	paceMs      int64  // retry_after_ms of admitMode "paced"
	prepaid     int64
	keyRemain   *int64
	admits      []routedBillingAdmitRequest
	lateAdmits  []routedLateAdmitRequest
	closes      []routedBillingCloseRequest
	lateStatus  int
	lateBody    map[string]any
	closeStatus int
	closeBody   map[string]any
}

func newOfflineCoordinator(t *testing.T) *offlineCoordinator {
	t.Helper()
	c := &offlineCoordinator{prepaid: 10_000_000, lateStatus: http.StatusOK, closeStatus: http.StatusOK}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		defer c.mu.Unlock()
		switch r.URL.Path {
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			c.admits = append(c.admits, req)
			switch c.admitMode {
			case "503":
				writeError(w, http.StatusServiceUnavailable, "server_error", "routed_billing_unavailable", "down")
				return
			case "404":
				http.NotFound(w, r)
				return
			case "paced":
				writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": map[string]any{
					"type": "rate_limit_exceeded", "code": "plan_slow_lane_paced", "message": "paced", "retry_after_ms": c.paceMs,
				}})
				return
			}
			holdID := req.HoldID
			if holdID == "" {
				holdID = "rh_coord_" + req.RequestID
			}
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: holdID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, NormalizedModel: req.Model, Funding: "prepaid", Day: req.Day,
				BoundCredits:      req.MaxPromptTokensBound + req.MaxOutputTokensBound,
				PromptRatePerMtok: 1_000_000, PromptCacheHitRatePerMtok: 250_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000,
				OfflineEligible: true, PrepaidAvailableCredits: c.prepaid, KeyRemainingCredits: c.keyRemain,
			})
		case routedLateAdmitPath:
			var req routedLateAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			c.lateAdmits = append(c.lateAdmits, req)
			if c.lateStatus == http.StatusOK && c.lateBody == nil {
				writeJSON(w, http.StatusOK, routedBillingAdmitResponse{HoldID: req.HoldID, AccountID: req.AccountID, RequestID: req.RequestID, Offline: true})
				return
			}
			writeJSON(w, c.lateStatus, c.lateBody)
		case routedBillingClosePath:
			var req routedBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			c.closes = append(c.closes, req)
			body := c.closeBody
			if body == nil {
				body = map[string]any{"hold_id": req.HoldID, "gross_credits": 10}
			}
			writeJSON(w, c.closeStatus, body)
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	t.Cleanup(c.srv.Close)
	return c
}

func (c *offlineCoordinator) set(fn func(c *offlineCoordinator)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fn(c)
}

func (c *offlineCoordinator) counts() (admits, lates, closes int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.admits), len(c.lateAdmits), len(c.closes)
}

func (c *offlineCoordinator) lastClose() routedBillingCloseRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closes[len(c.closes)-1]
}

func errorBody(code string) map[string]any {
	return map[string]any{"error": map[string]any{"type": "invalid_request_error", "code": code, "message": code}}
}

type offlineHarness struct {
	srv   *Server
	jnl   *journal.Journal
	coord *offlineCoordinator
	clock *atomic.Pointer[time.Time]
	cfg   config.Config
	store *sqlite.Store
}

func newOfflineHarness(t *testing.T, coord *offlineCoordinator, upstreamURL, journalDir string, enabled bool) *offlineHarness {
	t.Helper()
	if journalDir == "" {
		journalDir = t.TempDir()
	}
	jnl, err := journal.Open(journal.Options{Dir: journalDir, Fsync: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = jnl.Close() })
	cfg := config.Default()
	cfg.Features.RelayBlindRequests.Enabled = false
	cfg.Features.PrivacyClass.Enabled = false
	cfg.Auth.KeyHashSecret = "test-key-hash-secret"
	cfg.Auth.Demo.SigningSecret = "test-demo-secret"
	cfg.Coordinator.OperatorKey = "operator-key"
	cfg.Coordinator.ServiceToken = "service-token"
	if upstreamURL == "" {
		upstreamURL = "http://127.0.0.1:1"
	}
	testRouterBackendConfig(coord.srv.URL, upstreamURL)(&cfg)
	cfg.RouterBackend.OfflineAdmit = config.RouterBackendOfflineAdmitDefaults()
	cfg.RouterBackend.OfflineAdmit.Enabled = enabled
	// Tests replay as fast as the fake coordinator answers.
	cfg.RouterBackend.OfflineAdmit.RecoveryMaxPerSecond = 1000
	cfg.Storage.DBPath = t.TempDir() + "/gw.db"
	store, err := sqlite.Open(context.Background(), cfg.Storage.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	clock := &atomic.Pointer[time.Time]{}
	start := fixedNow()
	clock.Store(&start)
	srv := New(cfg, store, fakeOAuth{}, WithNow(func() time.Time { return *clock.Load() }), WithSettlementJournal(jnl))
	return &offlineHarness{srv: srv, jnl: jnl, coord: coord, clock: clock, cfg: cfg, store: store}
}

func (h *offlineHarness) advance(d time.Duration) {
	next := h.clock.Load().Add(d)
	h.clock.Store(&next)
}

func (h *offlineHarness) startup(t *testing.T) SettlementJournalRecoverySummary {
	t.Helper()
	sum, err := h.srv.RecoverSettlementJournalStartup(context.Background(), 100)
	if err != nil {
		t.Fatalf("startup recovery: %v", err)
	}
	return sum
}

func (h *offlineHarness) unsealed(t *testing.T) []journal.Record {
	t.Helper()
	scan, err := h.jnl.Scan()
	if err != nil {
		t.Fatal(err)
	}
	return scan.Unsealed
}

func offlineAdmitReq(account, reqID, key string, prompt, output int64) routedBillingAdmitRequest {
	id, _ := newGatewayRoutedHoldID()
	return routedBillingAdmitRequest{
		HoldID: id, AccountID: account, RequestID: reqID, Model: offlineTestModel, Funding: "auto",
		Day: "2026-05-29", MaxPromptTokensBound: prompt, MaxOutputTokensBound: output, KeyID: key,
	}
}

// eligibleAdmit feeds a successful offline-eligible admit answer into the
// snapshot, as a live admit would.
func (h *offlineHarness) eligibleAdmit(account, key string, prepaid int64, keyRemaining *int64) {
	h.eligibleAdmitModel(account, key, offlineTestModel, prepaid, keyRemaining, 1_000_000)
}

// eligibleAdmitModel is eligibleAdmit for model; rate 0 leaves the model's
// rates as they are.
func (h *offlineHarness) eligibleAdmitModel(account, key, model string, prepaid int64, keyRemaining *int64, rate int64) {
	req := offlineAdmitReq(account, "seed-"+account+"-"+key, key, 1, 1)
	req.Model = model
	h.srv.observeRoutedAdmitForOffline(req, routedBillingAdmitResponse{
		HoldID: req.HoldID, AccountID: account, Funding: "prepaid", NormalizedModel: model,
		PromptRatePerMtok: rate, PromptCacheHitRatePerMtok: rate / 4, CompletionRateMtok: rate, GlobalMultiplierPPM: 1_000_000,
		OfflineEligible: true, PrepaidAvailableCredits: prepaid, KeyRemainingCredits: keyRemaining,
	}, nil)
}

var outage = &routedBillingHTTPError{Status: http.StatusServiceUnavailable, Code: "routed_billing_unavailable", RawStatus: 0}

func TestRoutedOfflineTriggerOnlyOnOutage(t *testing.T) {
	for _, raw := range []int{0, 500, 502, 503} {
		if !routedOfflineTrigger(&routedBillingHTTPError{Status: 503, RawStatus: raw}) {
			t.Fatalf("raw %d must trigger", raw)
		}
	}
	for _, raw := range []int{200, 400, 401, 402, 403, 404, 409, 429} {
		if routedOfflineTrigger(&routedBillingHTTPError{Status: 503, Code: "routed_billing_unavailable", RawStatus: raw}) {
			t.Fatalf("raw %d must not trigger", raw)
		}
	}
	if routedOfflineTrigger(nil) {
		t.Fatal("nil error triggered")
	}
	// A coordinator 404 on admit is mapped to 503 routed_billing_unavailable
	// but keeps RawStatus 404: never an outage.
	coord := newOfflineCoordinator(t)
	coord.set(func(c *offlineCoordinator) { c.admitMode = "404" })
	h := newOfflineHarness(t, coord, "", "", true)
	h.startup(t)
	_, err := h.srv.admitRoutedBilling(context.Background(), offlineAdmitReq("a", "r", "", 1, 1))
	if err == nil || err.Code != "routed_billing_unavailable" || err.RawStatus != http.StatusNotFound || routedOfflineTrigger(err) {
		t.Fatalf("404 admit error %+v", err)
	}
	coord.set(func(c *offlineCoordinator) { c.admitMode = "503" })
	_, err = h.srv.admitRoutedBilling(context.Background(), offlineAdmitReq("a", "r2", "", 1, 1))
	if err == nil || !routedOfflineTrigger(err) {
		t.Fatalf("503 admit error %+v", err)
	}
}

func TestRoutedOfflineCap(t *testing.T) {
	cases := []struct {
		max, pct, prepaid int64
		key               *int64
		want              int64
	}{
		{1_000_000, 10, 50_000_000, nil, 1_000_000},
		{1_000_000, 10, 5_000_000, nil, 500_000},
		{1_000_000, 10, 999, nil, 99},
		{1_000_000, 10, 5_000_000, ptrInt64(1234), 1234},
		{1_000_000, 10, 0, nil, 0},
		{1_000_000, 100, 9_000_000_000_000_000_000 / 1_000 * 1_000, nil, 1_000_000},
	}
	for _, tc := range cases {
		if got := routedOfflineCap(tc.max, tc.pct, tc.prepaid, tc.key); got != tc.want {
			t.Fatalf("cap(%d,%d,%d)=%d want %d", tc.max, tc.pct, tc.prepaid, got, tc.want)
		}
	}
}

func TestClassifyLateAdmitDispositions(t *testing.T) {
	own := "rh_0123456789abcdef0123456789abcdef"
	ok, _ := json.Marshal(routedBillingAdmitResponse{HoldID: own, Offline: true})
	other, _ := json.Marshal(routedBillingAdmitResponse{HoldID: "rh_ffffffffffffffffffffffffffffffff"})
	body := func(code string, extra map[string]any) []byte {
		m := errorBody(code)
		for k, v := range extra {
			m[k] = v
		}
		raw, _ := json.Marshal(m)
		return raw
	}
	cases := []struct {
		status    int
		body      []byte
		action    string
		closeHold string
	}{
		{200, ok, lateAdmitProceed, own},
		{200, other, lateAdmitRetryLimit, ""},
		{200, []byte("not json"), lateAdmitRetryLimit, ""},
		{404, body("late_admit_disabled", nil), lateAdmitRetry, ""},
		{404, body("not_found", nil), lateAdmitRetry, ""},
		{404, []byte("404 page not found"), lateAdmitRetry, ""},
		{404, body("account_not_found", nil), lateAdmitSeal, ""},
		{400, body("invalid_request_body", nil), lateAdmitSeal, ""},
		{400, body("invalid_request", nil), lateAdmitSeal, ""},
		{400, body("routed_model_unpriced", nil), lateAdmitRetryLimit, ""},
		{400, body("invalid_video_input", nil), lateAdmitRetryLimit, ""},
		{401, body("unauthorized", nil), lateAdmitRetryLimit, ""},
		{409, body("routed_hold_conflict", nil), lateAdmitSeal, ""},
		{409, body("routed_request_open_hold", map[string]any{"hold_id": "rh_online"}), lateAdmitOpenHold, ""},
		{409, body("routed_request_open_hold", nil), lateAdmitRetryLimit, ""},
		{409, body("routed_request_already_settled", nil), lateAdmitAlreadySettled, ""},
		{409, body("late_admit_not_eligible", nil), lateAdmitSeal, ""},
		{503, body("routed_billing_unavailable", nil), lateAdmitUnavailable, ""},
		{0, nil, lateAdmitUnavailable, ""},
		{403, body("forbidden", nil), lateAdmitRetryLimit, ""},
	}
	cases = append(cases, struct {
		status    int
		body      []byte
		action    string
		closeHold string
	}{429, body("rate_limited", nil), lateAdmitUnavailable, ""})
	for _, tc := range cases {
		got := classifyLateAdmit(tc.status, tc.body, own, false)
		if got.action != tc.action || got.closeHoldID != tc.closeHold {
			t.Fatalf("status %d body %s: got %+v want %s/%s", tc.status, tc.body, got, tc.action, tc.closeHold)
		}
	}
	if got := classifyLateAdmit(409, body("routed_request_already_settled", nil), own, false); got.action != lateAdmitAlreadySettled || got.label != "already_settled" {
		t.Fatalf("already settled classification: got %+v want action=%s label=already_settled", got, lateAdmitAlreadySettled)
	}
	// A zero-bound class record is never sealed on an invalid answer (an
	// older coordinator cannot parse offline_class): it is retried toward
	// quarantine.
	for _, code := range []string{"invalid_request_body", "invalid_request"} {
		if got := classifyLateAdmit(400, body(code, nil), own, true); got.action != lateAdmitRetryLimit {
			t.Fatalf("zero-bound class %s: got %+v", code, got)
		}
	}
}

func TestRoutedOfflineAdmitRefusalsAndCap(t *testing.T) {
	coord := newOfflineCoordinator(t)
	h := newOfflineHarness(t, coord, "", "", true)
	s := h.srv
	h.eligibleAdmit("acct", "k1", 10_000_000, nil) // cap = min($1, 10% of $10) = 1_000_000

	expectRefused := func(t *testing.T, req routedBillingAdmitRequest, err *routedBillingHTTPError, caller, outcome string) {
		t.Helper()
		before := s.offlineAdmit.outcomes[outcome]
		if _, ok := s.tryRoutedOfflineAdmit(req, err, caller); ok {
			t.Fatalf("%s: admitted", outcome)
		}
		if outcome != "" && s.offlineAdmit.outcomes[outcome] != before+1 {
			t.Fatalf("outcome %s not counted: %v", outcome, s.offlineAdmit.outcomes)
		}
	}
	// No offline admit before this process counted its journal's exposure.
	expectRefused(t, offlineAdmitReq("acct", "r0", "k1", 10, 10), outage, "", "refused_exposure_not_rebuilt")
	h.startup(t)

	// Definite answers never trigger (and are not counted at all).
	for _, raw := range []int{400, 402, 404, 409} {
		if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("acct", "r", "k1", 10, 10), &routedBillingHTTPError{Status: 503, RawStatus: raw}, ""); ok {
			t.Fatalf("raw %d admitted offline", raw)
		}
	}
	expectRefused(t, offlineAdmitReq("acct", "r1", "k1", 10, 10), outage, "spillover", "refused_spillover")
	expectRefused(t, offlineAdmitReq("acct", "r1", "k1", 10, 10), &routedBillingHTTPError{RawStatus: 503, ClampRetry: true}, "", "refused_clamp_retry")
	video := offlineAdmitReq("acct", "r1", "k1", 10, 10)
	video.VideoInput = &routedVideoInputPayload{DurationSeconds: 1}
	expectRefused(t, video, outage, "", "refused_video_input")
	cacheWrite := offlineAdmitReq("acct", "r1", "k1", 10, 10)
	cacheWrite.CacheWrite = true
	expectRefused(t, cacheWrite, outage, "", "refused_cache_write")
	noID := offlineAdmitReq("acct", "r1", "k1", 10, 10)
	noID.HoldID = ""
	expectRefused(t, noID, outage, "", "refused_no_hold_id")
	expectRefused(t, offlineAdmitReq("other", "r1", "k1", 10, 10), outage, "", "refused_no_snapshot")
	expectRefused(t, offlineAdmitReq("acct", "r1", "k2", 10, 10), outage, "", "refused_no_snapshot")
	otherModel := offlineAdmitReq("acct", "r1", "k1", 10, 10)
	otherModel.Model = "unknown/model"
	expectRefused(t, otherModel, outage, "", "refused_model_not_eligible")
	// An admit answer without rates is not offline eligible.
	h.eligibleAdmitModel("acct", "k1", "unknown/model", 10_000_000, nil, 0)
	expectRefused(t, otherModel, outage, "", "refused_model_not_eligible")
	// A prepaid admit that is not eligible drops the account's prepaid
	// snapshot (no USDC left and a Stripe block are account-wide).
	expectRefused(t, offlineAdmitReq("acct", "r1", "k1", 10, 10), outage, "", "refused_stale_snapshot")
	h.eligibleAdmit("acct", "k1", 10_000_000, nil)
	expectRefused(t, offlineAdmitReq("acct", "r1", "k1", 128_001, 10), outage, "", "refused_long_context")
	// Tiers apply at prompt >= min_prompt_tokens: the bound itself refuses.
	expectRefused(t, offlineAdmitReq("acct", "r1", "k1", 128_000, 10), outage, "", "refused_long_context")
	expectRefused(t, offlineAdmitReq("acct", "r1", "k1", 10, 0), outage, "", "refused_bound_invalid")
	free := offlineAdmitReq("acct", "r1", "k1", 10, 10)
	free.Model = "some/model-free"
	expectRefused(t, free, outage, "", "refused_free_sku")
	expectRefused(t, offlineAdmitReq("acct", "r1", "k1", 10, 10), outage, "client_request_id", "refused_client_request_id")

	// Cumulative exposure: bound = prompt + output credits at these rates.
	first, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("acct", "c1", "k1", 100_000, 500_000), outage, "")
	if !ok || !first.Offline || first.BoundCredits != 600_000 || first.MaxOutputTokens != 500_000 || first.Funding != "prepaid" || first.PromptCacheHitRatePerMtok != 250_000 {
		t.Fatalf("first offline admit %+v ok=%v", first, ok)
	}
	expectRefused(t, offlineAdmitReq("acct", "c2", "k1", 100_000, 500_000), outage, "", "refused_over_cap")
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("acct", "c3", "k1", 0, 400_000), outage, ""); !ok {
		t.Fatal("exactly-at-cap request refused")
	}
	expectRefused(t, offlineAdmitReq("acct", "c4", "k1", 0, 1), outage, "", "refused_over_cap")
	if got := s.offlineAdmit.accountExposure("acct"); got != 1_000_000 {
		t.Fatalf("exposure %d", got)
	}

	// The key's remaining budget lowers the cap.
	h.eligibleAdmit("keyed", "k9", 100_000_000, ptrInt64(1_000))
	expectRefused(t, offlineAdmitReq("keyed", "k-1", "k9", 1, 1_000), outage, "", "refused_over_cap")
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("keyed", "k-2", "k9", 0, 1_000), outage, ""); !ok {
		t.Fatal("key-budget-sized request refused")
	}

	// Snapshot drops: any definite refusal drops the account; an admit that
	// is not eligible (not prepaid, free SKU, and Unlimited or wholesale
	// from a coordinator before offline admit v2) drops its class and the
	// (key, model) entry.
	for i, drop := range []func(){
		func() {
			s.observeRoutedAdmitForOffline(offlineAdmitReq("d", "x", "k", 1, 1), routedBillingAdmitResponse{}, &routedBillingHTTPError{RawStatus: 402})
		},
		func() {
			s.observeRoutedAdmitForOffline(offlineAdmitReq("d", "x", "k", 1, 1), routedBillingAdmitResponse{}, &routedBillingHTTPError{RawStatus: 403, Code: "routed_model_billing_unsupported"})
		},
		func() {
			s.observeRoutedAdmitForOffline(offlineAdmitReq("d", "x", "k", 1, 1), routedBillingAdmitResponse{}, &routedBillingHTTPError{RawStatus: 400, Code: "routed_model_unpriced"})
		},
		func() {
			s.observeRoutedAdmitForOffline(offlineAdmitReq("d", "x", "k", 1, 1), routedBillingAdmitResponse{HoldID: "h", Funding: "allowance", OfflineEligible: true, PrepaidAvailableCredits: 5}, nil)
		},
		func() {
			req := offlineAdmitReq("d", "x", "k", 1, 1)
			req.Model = "some/model-free"
			s.observeRoutedAdmitForOffline(req, routedBillingAdmitResponse{HoldID: "h", Funding: "prepaid", OfflineEligible: true, PrepaidAvailableCredits: 5}, nil)
		},
		func() {
			s.observeRoutedAdmitForOffline(offlineAdmitReq("d", "x", "k", 1, 1), routedBillingAdmitResponse{HoldID: "h", PrepaidAvailableCredits: 5}, nil)
		},
		func() {
			s.observeRoutedAdmitForOffline(offlineAdmitReq("d", "x", "k", 1, 1), routedBillingAdmitResponse{HoldID: "h", OfflineEligible: true, UnlimitedApplied: true, PrepaidAvailableCredits: 5}, nil)
		},
		func() {
			s.observeRoutedAdmitForOffline(offlineAdmitReq("d", "x", "k", 1, 1), routedBillingAdmitResponse{HoldID: "h", OfflineEligible: true, WholesaleApplied: true, PrepaidAvailableCredits: 5}, nil)
		},
	} {
		h.eligibleAdmit("d", "k", 10_000_000, nil)
		drop()
		dropped := func() int64 {
			o := s.offlineAdmit.outcomes
			return o["refused_no_snapshot"] + o["refused_model_not_eligible"] + o["refused_stale_snapshot"]
		}
		before := dropped()
		if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("d", "drop", "k", 1, 1), outage, ""); ok {
			t.Fatalf("drop %d: admitted", i)
		}
		if dropped() != before+1 {
			t.Fatalf("drop %d: unexpected refusal %v", i, s.offlineAdmit.outcomes)
		}
	}

	// Stale snapshot.
	h.eligibleAdmit("stale", "k", 10_000_000, nil)
	h.advance(901 * time.Second)
	expectRefused(t, offlineAdmitReq("stale", "s1", "k", 1, 1), outage, "", "refused_stale_snapshot")

	metrics := s.routedOfflinePrometheus()
	for _, want := range []string{
		`gateway_routed_offline_admits_total{outcome="admitted"} 3`,
		`gateway_routed_offline_admits_total{outcome="refused_over_cap"} 3`,
		`gateway_routed_offline_exposure_credits 1001000`,
		`gateway_routed_offline_holds 3`,
	} {
		if !strings.Contains(metrics, want) {
			t.Fatalf("metrics missing %q:\n%s", want, metrics)
		}
	}
}

func TestRoutedOfflineAdmitOffIsInert(t *testing.T) {
	coord := newOfflineCoordinator(t)
	h := newOfflineHarness(t, coord, "", "", false)
	h.startup(t)
	h.eligibleAdmit("acct", "k1", 10_000_000, nil)
	if _, ok := h.srv.tryRoutedOfflineAdmit(offlineAdmitReq("acct", "r", "k1", 1, 1), outage, ""); ok {
		t.Fatal("admitted with the flag off")
	}
	// A gateway hold id is sent with the flag off too: an ambiguous first
	// admit is cancelled by it.
	if !routedHoldIDPattern.MatchString(h.srv.routedOfflineAdmitHoldID()) {
		t.Fatal("no gateway hold id with the flag off")
	}
	if len(h.srv.offlineAdmit.outcomes) != 0 || len(h.srv.offlineAdmit.snapshots) != 0 {
		t.Fatalf("state touched with the flag off: %+v", h.srv.offlineAdmit.outcomes)
	}
}

// failingJournal fails offline-admit writes (or every write).
type failingJournal struct {
	SettlementJournal
	failAll bool
	writes  atomic.Int32
}

func (f *failingJournal) WriteEffect(rec journal.Record) error {
	f.writes.Add(1)
	if f.failAll || rec.Effect == journal.EffectRoutedOfflineAdmit {
		return errors.New("disk full")
	}
	return f.SettlementJournal.WriteEffect(rec)
}

func TestRoutedOfflineAdmitJournalWriteFailureRefuses(t *testing.T) {
	coord := newOfflineCoordinator(t)
	h := newOfflineHarness(t, coord, "", "", true)
	h.startup(t)
	h.eligibleAdmit("acct", "k1", 10_000_000, nil)
	h.srv.journal = &failingJournal{SettlementJournal: h.jnl}
	if _, ok := h.srv.tryRoutedOfflineAdmit(offlineAdmitReq("acct", "r", "k1", 10, 10), outage, ""); ok {
		t.Fatal("admitted without a durable record")
	}
	if got := h.srv.offlineAdmit.accountExposure("acct"); got != 0 {
		t.Fatalf("exposure kept after a failed write: %d", got)
	}
	if h.srv.offlineAdmit.outcomes["refused_journal_write_failed"] != 1 {
		t.Fatalf("outcomes %v", h.srv.offlineAdmit.outcomes)
	}
	h.srv.journal = discardSettlementJournal{}
	if _, ok := h.srv.tryRoutedOfflineAdmit(offlineAdmitReq("acct", "r2", "k1", 10, 10), outage, ""); ok || h.srv.offlineAdmit.outcomes["refused_journal_unavailable"] != 1 {
		t.Fatalf("discard journal admitted: %v", h.srv.offlineAdmit.outcomes)
	}
}

// An ambiguous first admit blocks its request id from offline admit even
// when its cancel never reaches the journal (journal at half its cap, or the
// write failing): the hold then stays open, and an offline admit of the same
// request would have its late admit find that hold.
func TestAmbiguousAdmitCancelBlockSurvivesSkippedWrite(t *testing.T) {
	coord := newOfflineCoordinator(t)
	h := newOfflineHarness(t, coord, "", "", true)
	h.startup(t)
	h.eligibleAdmit("acct", "k1", 10_000_000, nil)

	// Journal at half its cap: no cancel written, the id still blocked.
	h.srv.mu.Lock()
	h.srv.cfg.Settlement.JournalMaxTotalBytes = 1
	h.srv.mu.Unlock()
	h.srv.journalAmbiguousAdmitCancel(offlineAdmitReq("acct", "rid-full", "k1", 1, 1), outage)
	h.srv.mu.Lock()
	h.srv.cfg.Settlement.JournalMaxTotalBytes = 0
	h.srv.mu.Unlock()
	if n := len(h.unsealed(t)); n != 0 {
		t.Fatalf("cancel written past half the journal cap: %d records", n)
	}

	// The journal write fails: no cancel, the id still blocked.
	real := h.srv.journal
	h.srv.journal = &failingJournal{SettlementJournal: h.jnl, failAll: true}
	h.srv.journalAmbiguousAdmitCancel(offlineAdmitReq("acct", "rid-fail", "k1", 1, 1), outage)
	h.srv.journal = real

	for _, rid := range []string{"rid-full", "rid-fail"} {
		if _, ok := h.srv.tryRoutedOfflineAdmit(offlineAdmitReq("acct", rid, "k1", 1, 1), outage, ""); ok {
			t.Fatalf("%s admitted offline after its first admit was cancelled as ambiguous", rid)
		}
	}
	if h.srv.offlineAdmit.outcomes["refused_duplicate_request"] != 2 {
		t.Fatalf("outcomes %v", h.srv.offlineAdmit.outcomes)
	}
	// A scan (no cancel record for either) keeps the in-memory blocks.
	if _, err := h.srv.RecoverSettlementJournal(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.srv.tryRoutedOfflineAdmit(offlineAdmitReq("acct", "rid-fail", "k1", 1, 1), outage, ""); ok {
		t.Fatal("block dropped by a recovery scan")
	}
}

// admitOffline writes an offline record plus, per shape, its close or
// dispatch record, as the live request would.
func (h *offlineHarness) admitOffline(t *testing.T, reqID, shape string) routedBillingAdmitResponse {
	t.Helper()
	h.eligibleAdmit("acct", "k1", 10_000_000, nil)
	resp, ok := h.srv.tryRoutedOfflineAdmit(offlineAdmitReq("acct", reqID, "k1", 100, 200), outage, "")
	if !ok {
		t.Fatalf("offline admit refused: %v", h.srv.offlineAdmit.outcomes)
	}
	dispatch := journal.Record{
		Version: journal.RecordVersion, Kind: journal.KindEffect, AccountID: "acct", RequestID: reqID,
		Effect: journal.EffectRoutedDispatch, WrittenAtUnixMS: fixedNow().UnixMilli(),
		RoutedHoldID: resp.HoldID, RoutedBoundCredits: resp.BoundCredits, RoutedModel: offlineTestModel,
	}
	switch shape {
	case "close":
		if err := h.jnl.WriteEffect(dispatch); err != nil {
			t.Fatal(err)
		}
		h.srv.journalOfflineRoutedClose(journal.Record{
			AccountID: "acct", RequestID: reqID, WrittenAtUnixMS: fixedNow().UnixMilli(),
			RoutedHoldID: resp.HoldID, PromptTokens: 40, CompletionTokens: 7, RoutedCachedPromptTokens: 8,
			RoutedPromptCacheHitRatePerMtok: ptrInt64(250_000), RoutedSettleReason: "completed", RoutedModel: offlineTestModel,
		})
	case "dispatch":
		if err := h.jnl.WriteEffect(dispatch); err != nil {
			t.Fatal(err)
		}
	}
	return resp
}

func TestRoutedOfflineRedriveDispositions(t *testing.T) {
	type expect struct {
		closes    int
		closeHold string // "own" = the offline hold id
		sealed    bool
	}
	cases := []struct {
		name       string
		lateStatus int
		lateBody   map[string]any
		closeCode  int
		want       expect
	}{
		{"accepted then close", 200, nil, 200, expect{1, "own", true}},
		{"open hold seals without a close", 409, func() map[string]any {
			m := errorBody("routed_request_open_hold")
			m["hold_id"] = "rh_online"
			return m
		}(), 200, expect{0, "", true}},
		{"already settled", 409, errorBody("routed_request_already_settled"), 200, expect{0, "", true}},
		{"not eligible", 409, errorBody("late_admit_not_eligible"), 200, expect{0, "", true}},
		{"account not found", 404, errorBody("account_not_found"), 200, expect{0, "", true}},
		{"invalid", 400, errorBody("invalid_request"), 200, expect{0, "", true}},
		{"hold conflict", 409, errorBody("routed_hold_conflict"), 200, expect{0, "", true}},
		{"disabled", 404, errorBody("late_admit_disabled"), 200, expect{0, "", false}},
		{"older coordinator 404", 404, errorBody("not_found"), 200, expect{0, "", false}},
		{"unpriced", 400, errorBody("routed_model_unpriced"), 200, expect{0, "", false}},
		{"unavailable", 503, errorBody("routed_billing_unavailable"), 200, expect{0, "", false}},
		{"open hold without id", 409, errorBody("routed_request_open_hold"), 200, expect{0, "", false}},
		{"close 404 stays unsealed", 200, nil, 404, expect{1, "own", false}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			coord := newOfflineCoordinator(t)
			h := newOfflineHarness(t, coord, "", "", true)
			h.startup(t)
			resp := h.admitOffline(t, "req-1", "close")
			coord.set(func(c *offlineCoordinator) {
				c.lateStatus, c.lateBody, c.closeStatus = tc.lateStatus, tc.lateBody, tc.closeCode
				if tc.closeCode == 404 {
					c.closeBody = errorBody("routed_hold_not_found")
				}
				if tc.name == "accepted then close" {
					c.closeBody = map[string]any{"hold_id": resp.HoldID, "gross_credits": 50, "overdraft_credits": 30}
				}
			})
			var logBuf bytes.Buffer
			if tc.name == "already settled" || tc.name == "not eligible" {
				prev := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
				defer slog.SetDefault(prev)
			}
			h.startup(t)
			_, lates, closes := coord.counts()
			if lates != 1 || closes != tc.want.closes {
				t.Fatalf("late admits %d closes %d want 1/%d", lates, closes, tc.want.closes)
			}
			coord.mu.Lock()
			late := coord.lateAdmits[0]
			coord.mu.Unlock()
			if late.HoldID != resp.HoldID || late.OfflineBoundCredits != 300 || late.OfflineAdmittedAt != fixedNow().Format(time.RFC3339) || late.Model != offlineTestModel || late.KeyID != "k1" {
				t.Fatalf("late admit body %+v", late)
			}
			if tc.want.closes > 0 {
				c := coord.lastClose()
				wantHold := tc.want.closeHold
				if wantHold == "own" {
					wantHold = resp.HoldID
				}
				if c.HoldID != wantHold || c.PromptTokens != 40 || c.CompletionTokens != 7 || c.CachedPromptTokens != 8 || c.UseBound || c.SettleReason != "completed" {
					t.Fatalf("close %+v", c)
				}
			}
			unsealed := h.unsealed(t)
			exposure := h.srv.offlineAdmit.accountExposure("acct")
			if tc.want.sealed {
				if len(unsealed) != 0 || exposure != 0 {
					t.Fatalf("not sealed: %d records, exposure %d", len(unsealed), exposure)
				}
			} else if len(unsealed) != 2 || exposure != 300 {
				// The offline record and its close stay; the dispatch was
				// sealed when the close was journaled.
				t.Fatalf("sealed early: %+v exposure %d", unsealed, exposure)
			}
			if tc.name == "open hold seals without a close" && !strings.Contains(h.srv.routedOfflinePrometheus(), `gateway_routed_late_admit_replays_total{disposition="open_hold_sealed_unclosed"} 1`) {
				t.Fatalf("open hold metric: %s", h.srv.routedOfflinePrometheus())
			}
			if tc.name == "already settled" {
				if !strings.Contains(h.srv.routedOfflinePrometheus(), `gateway_routed_late_admit_replays_total{disposition="already_settled"} 1`) {
					t.Fatalf("already settled metric: %s", h.srv.routedOfflinePrometheus())
				}
				logs := logBuf.String()
				if !strings.Contains(logs, "routed late admit already settled; sealing the offline record without a duplicate charge") {
					t.Fatalf("already settled log missing accurate message: %s", logs)
				}
				if strings.Contains(logs, "routed late admit refused; sealing the offline record without a charge") {
					t.Fatalf("already settled log emitted inaccurate refused message: %s", logs)
				}
			}
			if tc.name == "not eligible" {
				if !strings.Contains(logBuf.String(), "routed late admit refused; sealing the offline record without a charge") {
					t.Fatalf("not eligible log missing refused message: %s", logBuf.String())
				}
			}
			if tc.name == "accepted then close" && !strings.Contains(h.srv.routedOfflinePrometheus(), "gateway_routed_offline_overdraft_credits_total 30") {
				t.Fatalf("overdraft metric: %s", h.srv.routedOfflinePrometheus())
			}
		})
	}
}

func TestRoutedOfflineRedriveQuarantinesAtRetryLimit(t *testing.T) {
	coord := newOfflineCoordinator(t)
	h := newOfflineHarness(t, coord, "", "", true)
	h.startup(t)
	h.admitOffline(t, "req-q", "close")
	coord.set(func(c *offlineCoordinator) {
		c.lateStatus, c.lateBody = 400, errorBody("routed_model_unpriced")
	})
	for i := 0; i < settlementJournalMaxConflictAttempts; i++ {
		h.startup(t)
	}
	scan, err := h.jnl.Scan()
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Unsealed) != 0 || scan.Quarantined != 2 {
		t.Fatalf("unsealed %d quarantined %d", len(scan.Unsealed), scan.Quarantined)
	}
	if h.srv.offlineAdmit.accountExposure("acct") != 0 {
		t.Fatal("exposure kept after quarantine")
	}
	_, _, closes := coord.counts()
	if closes != 0 {
		t.Fatalf("closed %d times", closes)
	}
}

func TestRoutedOfflineRedriveWithoutCloseRecord(t *testing.T) {
	for _, tc := range []struct {
		shape    string
		useBound bool
		reason   string
	}{
		{"dispatch", true, "crash_recovery"},
		{"none", false, "offline_no_close_record"},
	} {
		t.Run(tc.shape, func(t *testing.T) {
			coord := newOfflineCoordinator(t)
			h := newOfflineHarness(t, coord, "", "", true)
			h.startup(t)
			resp := h.admitOffline(t, "req-"+tc.shape, tc.shape)
			h.startup(t)
			_, _, closes := coord.counts()
			if closes != 1 {
				t.Fatalf("closes %d", closes)
			}
			if c := coord.lastClose(); c.HoldID != resp.HoldID || c.UseBound != tc.useBound || c.SettleReason != tc.reason || c.PromptTokens != 0 {
				t.Fatalf("close %+v", c)
			}
			if n := len(h.unsealed(t)); n != 0 {
				t.Fatalf("unsealed %d", n)
			}
		})
	}
}

// A live (non-startup) pass leaves an offline record of a request still in
// flight alone, and never sends its close record on its own.
func TestRoutedOfflineRedriveWaitsForInFlightRequest(t *testing.T) {
	coord := newOfflineCoordinator(t)
	h := newOfflineHarness(t, coord, "", "", true)
	h.startup(t)
	resp := h.admitOffline(t, "req-live", "close")
	untrack := h.srv.trackRoutedHold(resp.HoldID)
	h.advance(time.Hour)
	if _, err := h.srv.RecoverSettlementJournal(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if _, lates, closes := coord.counts(); lates != 0 || closes != 0 {
		t.Fatalf("in-flight offline hold redriven: lates %d closes %d", lates, closes)
	}
	untrack()
	if _, err := h.srv.RecoverSettlementJournal(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if _, lates, closes := coord.counts(); lates != 1 || closes != 1 {
		t.Fatalf("lates %d closes %d", lates, closes)
	}
}

func TestRoutedOfflineExposureRebuiltAfterRestart(t *testing.T) {
	coord := newOfflineCoordinator(t)
	dir := t.TempDir()
	h1 := newOfflineHarness(t, coord, "", dir, true)
	h1.startup(t)
	h1.admitOffline(t, "req-r", "close")
	_ = h1.jnl.Close()

	coord.set(func(c *offlineCoordinator) { c.lateStatus, c.lateBody = 503, errorBody("routed_billing_unavailable") })
	h2 := newOfflineHarness(t, coord, "", dir, true)
	h2.eligibleAdmit("acct", "k1", 10_000_000, nil)
	if _, ok := h2.srv.tryRoutedOfflineAdmit(offlineAdmitReq("acct", "x", "k1", 1, 1), outage, ""); ok {
		t.Fatal("admitted before the journal was scanned")
	}
	h2.startup(t)
	if got := h2.srv.offlineAdmit.accountExposure("acct"); got != 300 {
		t.Fatalf("rebuilt exposure %d want 300", got)
	}
	// 1_000_000 cap - 300 already out: a 999_701 bound no longer fits.
	if _, ok := h2.srv.tryRoutedOfflineAdmit(offlineAdmitReq("acct", "y", "k1", 1, 999_700), outage, ""); ok {
		t.Fatal("rebuilt exposure not counted against the cap")
	}
	coord.set(func(c *offlineCoordinator) { c.lateStatus, c.lateBody = 200, nil })
	h2.startup(t)
	if got := h2.srv.offlineAdmit.accountExposure("acct"); got != 0 {
		t.Fatalf("exposure after seal %d", got)
	}
}

// Adopting a dead peer's journal counts its unsealed offline holds too.
func TestRoutedOfflinePeerJournalExposure(t *testing.T) {
	coord := newOfflineCoordinator(t)
	peerDir := t.TempDir()
	peer := newOfflineHarness(t, coord, "", peerDir, true)
	peer.startup(t)
	peer.admitOffline(t, "req-peer", "close")
	coord.set(func(c *offlineCoordinator) { c.lateStatus, c.lateBody = 404, errorBody("late_admit_disabled") })

	h := newOfflineHarness(t, coord, "", "", true)
	h.startup(t)
	if _, err := h.srv.RecoverPeerSettlementJournal(context.Background(), peer.jnl, 100); err != nil {
		t.Fatal(err)
	}
	if got := h.srv.offlineAdmit.accountExposure("acct"); got != 300 {
		t.Fatalf("peer exposure %d", got)
	}
}

func offlineUpstream(t *testing.T, onHit func()) *httptest.Server {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if onHit != nil {
			onHit()
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id": "c1", "object": "chat.completion", "model": "internal",
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": "hi"}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 11, "completion_tokens": 4, "total_tokens": 15},
		})
	}))
	t.Cleanup(up.Close)
	return up
}

func offlineChat(t *testing.T, h http.Handler, key string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+offlineTestModel+`","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestRoutedOfflineAdmitEndToEnd(t *testing.T) {
	coord := newOfflineCoordinator(t)
	var h *offlineHarness
	var hits atomic.Int32
	var recordedBeforeDispatch atomic.Bool
	up := offlineUpstream(t, func() {
		hits.Add(1)
		for _, rec := range h.unsealed(t) {
			if rec.Effect == journal.EffectRoutedOfflineAdmit {
				recordedBeforeDispatch.Store(true)
			}
		}
	})
	h = newOfflineHarness(t, coord, up.URL, "", true)
	h.startup(t)
	handler := h.srv.Handler()
	key := createAccountAndKey(t, h.store, h.cfg, "acct-e2e")

	// Online: the admit carries a gateway hold id and seeds the snapshot.
	if rec := offlineChat(t, handler, key); rec.Code != http.StatusOK {
		t.Fatalf("online status %d %s", rec.Code, rec.Body.String())
	}
	coord.mu.Lock()
	firstHold := coord.admits[0].HoldID
	coord.mu.Unlock()
	if !routedHoldIDPattern.MatchString(firstHold) {
		t.Fatalf("first admit hold id %q", firstHold)
	}
	if recordedBeforeDispatch.Load() {
		t.Fatal("online request wrote an offline record")
	}

	// Outage: admitted offline, record durable before dispatch, close
	// journaled instead of sent.
	coord.set(func(c *offlineCoordinator) { c.admitMode = "503" })
	rec := offlineChat(t, handler, key)
	if rec.Code != http.StatusOK {
		t.Fatalf("offline status %d %s", rec.Code, rec.Body.String())
	}
	if !recordedBeforeDispatch.Load() || hits.Load() != 2 {
		t.Fatalf("offline record before dispatch=%v hits=%d", recordedBeforeDispatch.Load(), hits.Load())
	}
	if _, _, closes := coord.counts(); closes != 1 {
		t.Fatalf("coordinator closes %d want 1 (online only)", closes)
	}
	var offlineRec, closeRec journal.Record
	for _, r := range h.unsealed(t) {
		switch r.Effect {
		case journal.EffectRoutedOfflineAdmit:
			offlineRec = r
		case journal.EffectRoutedClose:
			closeRec = r
		case journal.EffectRoutedDispatch:
			t.Fatalf("dispatch left unsealed: %+v", r)
		}
	}
	if offlineRec.RoutedHoldID == "" || closeRec.RoutedHoldID != offlineRec.RoutedHoldID || closeRec.PromptTokens != 11 || closeRec.CompletionTokens != 4 {
		t.Fatalf("records offline=%+v close=%+v", offlineRec, closeRec)
	}

	// Recovery: late admit, then the close with the measured usage.
	coord.set(func(c *offlineCoordinator) { c.admitMode = "" })
	h.startup(t)
	_, lates, closes := coord.counts()
	if lates != 1 || closes != 2 {
		t.Fatalf("lates %d closes %d", lates, closes)
	}
	if c := coord.lastClose(); c.HoldID != offlineRec.RoutedHoldID || c.PromptTokens != 11 || c.CompletionTokens != 4 || c.UseBound {
		t.Fatalf("recovered close %+v", c)
	}
	if n := len(h.unsealed(t)); n != 0 || h.srv.offlineAdmit.accountExposure("acct-e2e") != 0 {
		t.Fatalf("unsealed %d exposure %d", n, h.srv.offlineAdmit.accountExposure("acct-e2e"))
	}
}

func TestRoutedOfflineAdmitJournalFailureNeverDispatches(t *testing.T) {
	coord := newOfflineCoordinator(t)
	var hits atomic.Int32
	up := offlineUpstream(t, func() { hits.Add(1) })
	h := newOfflineHarness(t, coord, up.URL, "", true)
	h.startup(t)
	handler := h.srv.Handler()
	key := createAccountAndKey(t, h.store, h.cfg, "acct-jf")
	if rec := offlineChat(t, handler, key); rec.Code != http.StatusOK {
		t.Fatalf("online status %d", rec.Code)
	}
	h.srv.journal = &failingJournal{SettlementJournal: h.jnl}
	coord.set(func(c *offlineCoordinator) { c.admitMode = "503" })
	rec := offlineChat(t, handler, key)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "routed_billing_unavailable") || hits.Load() != 1 {
		t.Fatalf("status %d hits %d body %s", rec.Code, hits.Load(), rec.Body.String())
	}
}

func TestRoutedOfflineAdmitFlagOffKeepsTodaysBehaviour(t *testing.T) {
	coord := newOfflineCoordinator(t)
	var hits atomic.Int32
	up := offlineUpstream(t, func() { hits.Add(1) })
	h := newOfflineHarness(t, coord, up.URL, "", false)
	h.startup(t)
	handler := h.srv.Handler()
	key := createAccountAndKey(t, h.store, h.cfg, "acct-off")
	if rec := offlineChat(t, handler, key); rec.Code != http.StatusOK {
		t.Fatalf("online status %d", rec.Code)
	}
	coord.set(func(c *offlineCoordinator) { c.admitMode = "503" })
	rec := offlineChat(t, handler, key)
	if rec.Code != http.StatusServiceUnavailable || hits.Load() != 1 {
		t.Fatalf("status %d hits %d", rec.Code, hits.Load())
	}
	coord.mu.Lock()
	refused := coord.admits[len(coord.admits)-1]
	coord.mu.Unlock()
	if !routedHoldIDPattern.MatchString(refused.HoldID) {
		t.Fatalf("admit sent hold id %q, want a gateway hold id", refused.HoldID)
	}
	// The refused request's admit was ambiguous (503): its hold, had the
	// coordinator committed it, is cancelled at zero by recovery instead of
	// reaped at its bound.
	cancels := 0
	for _, r := range h.unsealed(t) {
		if r.Effect == journal.EffectRoutedOfflineAdmit {
			t.Fatal("offline record written with the flag off")
		}
		if r.Effect == journal.EffectRoutedClose && r.RoutedHoldID == refused.HoldID && r.RoutedSettleReason == "admit_retry_ambiguous" && !r.RoutedUseBound {
			cancels++
		}
	}
	if cancels != 1 {
		t.Fatalf("zero cancels journaled for the ambiguous admit: %d", cancels)
	}
	// Orphan reproduction: the coordinator committed that hold before
	// answering 503 (a timed-out first admit). Without the cancel it would
	// be reaped at its bound; recovery now closes it at zero by its id.
	coord.set(func(c *offlineCoordinator) { c.admitMode = "" })
	h.advance(5 * time.Minute)
	if _, err := h.srv.RecoverSettlementJournal(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	closed := false
	coord.mu.Lock()
	for _, c := range coord.closes {
		if c.HoldID == refused.HoldID {
			closed = true
			if c.UseBound || c.PromptTokens != 0 || c.CompletionTokens != 0 || c.SettleReason != "admit_retry_ambiguous" {
				coord.mu.Unlock()
				t.Fatalf("orphan close %+v, want a zero cancel", c)
			}
		}
	}
	coord.mu.Unlock()
	if !closed {
		t.Fatal("ambiguous first-admit hold never closed by recovery")
	}
}

// Only a request id this gateway generated may be admitted offline: a client
// X-Request-ID or an Idempotency-Key could repeat it.
func TestRoutedOfflineAdmitRefusesClientRequestIDs(t *testing.T) {
	coord := newOfflineCoordinator(t)
	var hits atomic.Int32
	up := offlineUpstream(t, func() { hits.Add(1) })
	h := newOfflineHarness(t, coord, up.URL, "", true)
	h.startup(t)
	handler := h.srv.Handler()
	key := createAccountAndKey(t, h.store, h.cfg, "acct-rid")
	if rec := offlineChat(t, handler, key); rec.Code != http.StatusOK {
		t.Fatalf("online status %d", rec.Code)
	}
	coord.set(func(c *offlineCoordinator) { c.admitMode = "503" })
	for _, tc := range []struct {
		header, value, outcome string
	}{
		{"X-Request-ID", "6f1c2f0e-8f4b-4c1e-9a43-2b7d0c5e9a11", "refused_client_request_id"},
		{"Idempotency-Key", "idem-1", "refused_idempotency_key"},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+offlineTestModel+`","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set(tc.header, tc.value)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s: status %d %s", tc.header, rec.Code, rec.Body.String())
		}
		h.srv.offlineAdmit.mu.Lock()
		n := h.srv.offlineAdmit.outcomes[tc.outcome]
		h.srv.offlineAdmit.mu.Unlock()
		if n != 1 {
			t.Fatalf("%s: outcome %s not counted: %v", tc.header, tc.outcome, h.srv.offlineAdmit.outcomes)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("upstream hits %d", hits.Load())
	}
	// A gateway-generated id is still admitted.
	if rec := offlineChat(t, handler, key); rec.Code != http.StatusOK {
		t.Fatalf("gateway id status %d", rec.Code)
	}
}

// One (account, request id) is admitted offline at most once: while its
// hold is open, and after it was sealed (the journal still holds it, also
// across a restart).
func TestRoutedOfflineAdmitRefusesDuplicateRequestID(t *testing.T) {
	coord := newOfflineCoordinator(t)
	dir := t.TempDir()
	h := newOfflineHarness(t, coord, "", dir, true)
	h.startup(t)
	h.admitOffline(t, "dup", "close")
	if _, ok := h.srv.tryRoutedOfflineAdmit(offlineAdmitReq("acct", "dup", "k1", 1, 1), outage, ""); ok {
		t.Fatal("open duplicate admitted")
	}
	h.startup(t) // late admit accepted, close sent, sealed
	if n := len(h.unsealed(t)); n != 0 {
		t.Fatalf("unsealed %d", n)
	}
	if _, ok := h.srv.tryRoutedOfflineAdmit(offlineAdmitReq("acct", "dup", "k1", 1, 1), outage, ""); ok {
		t.Fatal("sealed duplicate admitted")
	}
	_ = h.jnl.Close()
	h2 := newOfflineHarness(t, coord, "", dir, true)
	h2.startup(t)
	h2.eligibleAdmit("acct", "k1", 10_000_000, nil)
	if _, ok := h2.srv.tryRoutedOfflineAdmit(offlineAdmitReq("acct", "dup", "k1", 1, 1), outage, ""); ok {
		t.Fatal("duplicate admitted after restart")
	}
	if h2.srv.offlineAdmit.outcomes["refused_duplicate_request"] != 1 {
		t.Fatalf("outcomes %v", h2.srv.offlineAdmit.outcomes)
	}
	if _, ok := h2.srv.tryRoutedOfflineAdmit(offlineAdmitReq("acct", "fresh", "k1", 1, 1), outage, ""); !ok {
		t.Fatal("fresh request refused")
	}
}

func TestRoutedOfflineAdmitOpenHoldLimitsAndJournalRoom(t *testing.T) {
	coord := newOfflineCoordinator(t)
	h := newOfflineHarness(t, coord, "", "", true)
	h.startup(t)
	s := h.srv
	s.cfg.RouterBackend.OfflineAdmit.MaxOpenHoldsPerAccount = 2
	s.cfg.RouterBackend.OfflineAdmit.MaxOpenHoldsTotal = 3
	h.eligibleAdmit("a", "k", 10_000_000, nil)
	h.eligibleAdmit("b", "k", 10_000_000, nil)
	admit := func(account, reqID string) bool {
		_, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq(account, reqID, "k", 1, 1), outage, "")
		return ok
	}
	if !admit("a", "1") || !admit("a", "2") {
		t.Fatal("first two refused")
	}
	if admit("a", "3") || s.offlineAdmit.outcomes["refused_account_open_holds"] != 1 {
		t.Fatalf("third per account admitted: %v", s.offlineAdmit.outcomes)
	}
	if !admit("b", "1") {
		t.Fatal("other account refused")
	}
	if admit("b", "2") || s.offlineAdmit.outcomes["refused_total_open_holds"] != 1 {
		t.Fatalf("over total admitted: %v", s.offlineAdmit.outcomes)
	}

	// Half the journal's byte cap is the offline share.
	s.cfg.RouterBackend.OfflineAdmit.MaxOpenHoldsTotal = 100
	bytes := h.jnl.MetricsSnapshot().Bytes
	s.cfg.Settlement.JournalMaxTotalBytes = bytes * 2
	if admit("b", "3") || s.offlineAdmit.outcomes["refused_journal_full"] != 1 {
		t.Fatalf("admitted past half the journal: %v", s.offlineAdmit.outcomes)
	}
	s.cfg.Settlement.JournalMaxTotalBytes = bytes*2 + 2
	if !admit("b", "4") {
		t.Fatalf("refused under half the journal: %v", s.offlineAdmit.outcomes)
	}
}

func TestRoutedOfflineAdmitStaleRatesAndPerModelEligibility(t *testing.T) {
	coord := newOfflineCoordinator(t)
	h := newOfflineHarness(t, coord, "", "", true)
	h.startup(t)
	s := h.srv
	h.eligibleAdmit("acct", "k1", 10_000_000, nil)
	// Another account's eligible admit of a second model gives it rates, but
	// acct was never seen eligible for it.
	const other = "other/model"
	h.eligibleAdmitModel("b", "k", other, 10_000_000, nil, 1_000_000)
	req := offlineAdmitReq("acct", "m1", "k1", 1, 1)
	req.Model = other
	if _, ok := s.tryRoutedOfflineAdmit(req, outage, ""); ok || s.offlineAdmit.outcomes["refused_model_not_eligible"] != 1 {
		t.Fatalf("model not seen eligible admitted: %v", s.offlineAdmit.outcomes)
	}
	// A model entry (its class and rates) older than snapshot_max_age_seconds
	// is refused even while another model keeps the snapshot fresh.
	h.advance(600 * time.Second)
	h.eligibleAdmitModel("acct", "k1", other, 10_000_000, nil, 1_000_000)
	h.advance(301 * time.Second)
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("acct", "m2", "k1", 1, 1), outage, ""); ok || s.offlineAdmit.outcomes["refused_stale_snapshot"] != 1 {
		t.Fatalf("stale model entry admitted: %v", s.offlineAdmit.outcomes)
	}
	h.eligibleAdmit("acct", "k1", 10_000_000, nil)
	if _, ok := s.tryRoutedOfflineAdmit(offlineAdmitReq("acct", "m3", "k1", 1, 1), outage, ""); !ok {
		t.Fatalf("fresh rates refused: %v", s.offlineAdmit.outcomes)
	}
}

// Exposure follows each scan (set semantics): an offline hold sealed by
// anyone stops counting at the next pass, and a peer journal not rescanned
// for an hour stops counting.
func TestRoutedOfflineExposureFollowsScans(t *testing.T) {
	coord := newOfflineCoordinator(t)
	coord.set(func(c *offlineCoordinator) { c.lateStatus, c.lateBody = 404, errorBody("late_admit_disabled") })
	h := newOfflineHarness(t, coord, "", "", true)
	h.startup(t)
	h.admitOffline(t, "own", "close")
	h.advance(time.Second)
	if got := h.srv.offlineAdmit.accountExposure("acct"); got != 300 {
		t.Fatalf("own exposure %d", got)
	}
	// Sealed outside this pass (e.g. by an operator tool): dropped next scan.
	for _, rec := range h.unsealed(t) {
		if err := h.jnl.WriteSeal(rec.Key(), journal.SealSettled); err != nil {
			t.Fatal(err)
		}
	}
	h.startup(t)
	if got := h.srv.offlineAdmit.accountExposure("acct"); got != 0 {
		t.Fatalf("exposure after external seal %d", got)
	}

	peerDir := t.TempDir()
	peer := newOfflineHarness(t, coord, "", peerDir, true)
	peer.startup(t)
	peer.admitOffline(t, "peer-1", "close")
	if _, err := h.srv.RecoverPeerSettlementJournal(context.Background(), peer.jnl, 100); err != nil {
		t.Fatal(err)
	}
	if got := h.srv.offlineAdmit.accountExposure("acct"); got != 300 {
		t.Fatalf("peer exposure %d", got)
	}
	// The peer came back and sealed its own hold.
	coord.set(func(c *offlineCoordinator) { c.lateStatus, c.lateBody = 200, nil })
	peer.startup(t)
	h.advance(time.Second)
	if _, err := h.srv.RecoverPeerSettlementJournal(context.Background(), peer.jnl, 100); err != nil {
		t.Fatal(err)
	}
	if got := h.srv.offlineAdmit.accountExposure("acct"); got != 0 {
		t.Fatalf("peer exposure after its seal %d", got)
	}

	// A peer hold no pass rescans expires with the peer TTL.
	coord.set(func(c *offlineCoordinator) { c.lateStatus, c.lateBody = 404, errorBody("late_admit_disabled") })
	peer.admitOffline(t, "peer-2", "close")
	if _, err := h.srv.RecoverPeerSettlementJournal(context.Background(), peer.jnl, 100); err != nil {
		t.Fatal(err)
	}
	if got := h.srv.offlineAdmit.accountExposure("acct"); got != 300 {
		t.Fatalf("second peer exposure %d", got)
	}
	h.advance(routedOfflinePeerTTL + time.Minute)
	if _, err := h.srv.RecoverSettlementJournal(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if got := h.srv.offlineAdmit.accountExposure("acct"); got != 0 {
		t.Fatalf("peer exposure after TTL %d", got)
	}
}

// Offline records waiting for late admit never starve ordinary recovery:
// they replay after every other effect on their own budget.
func TestRoutedOfflineReplaysDoNotStarveRecovery(t *testing.T) {
	coord := newOfflineCoordinator(t)
	coord.set(func(c *offlineCoordinator) { c.lateStatus, c.lateBody = 404, errorBody("late_admit_disabled") })
	h := newOfflineHarness(t, coord, "", "", true)
	h.startup(t)
	h.srv.cfg.RouterBackend.OfflineAdmit.MaxOpenHoldsPerAccount = 1000
	h.srv.cfg.RouterBackend.OfflineAdmit.MaxOpenHoldsTotal = 1000
	h.srv.cfg.RouterBackend.OfflineAdmit.RecoveryBatchLimit = 100
	for i := 0; i < 150; i++ {
		h.admitOffline(t, "stuck-"+strconv.Itoa(i), "close")
	}
	closeHold, _ := newGatewayRoutedHoldID()
	if err := h.jnl.WriteEffect(journal.Record{
		Version: journal.RecordVersion, Kind: journal.KindEffect, AccountID: "acct", RequestID: "ordinary",
		Effect: journal.EffectRoutedClose, WrittenAtUnixMS: fixedNow().UnixMilli(), RoutedHoldID: closeHold,
		PromptTokens: 3, CompletionTokens: 2, RoutedSettleReason: "completed", RoutedModel: offlineTestModel,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.srv.RecoverSettlementJournalStartup(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	_, lates, closes := coord.counts()
	if closes != 1 || coord.lastClose().HoldID != closeHold {
		t.Fatalf("ordinary routed close not re-driven: closes %d", closes)
	}
	if lates != 100 {
		t.Fatalf("offline replays %d want their own budget of 100", lates)
	}
}

// After an uncounted retry a record sits out 1, 2, 4, ... live passes; a
// startup pass replays it at once.
func TestRoutedOfflineUncountedRetryBacksOff(t *testing.T) {
	coord := newOfflineCoordinator(t)
	coord.set(func(c *offlineCoordinator) { c.lateStatus, c.lateBody = 404, errorBody("late_admit_disabled") })
	h := newOfflineHarness(t, coord, "", "", true)
	h.startup(t)
	h.admitOffline(t, "slow", "close")
	h.advance(time.Hour)
	var replayedAt []int
	for pass := 1; pass <= 7; pass++ {
		_, before, _ := coord.counts()
		if _, err := h.srv.RecoverSettlementJournal(context.Background(), 100); err != nil {
			t.Fatal(err)
		}
		if _, after, _ := coord.counts(); after > before {
			replayedAt = append(replayedAt, pass)
		}
	}
	if got := fmt.Sprint(replayedAt); got != "[1 3 6]" {
		t.Fatalf("replayed on passes %s want [1 3 6]", got)
	}
	_, before, _ := coord.counts()
	h.startup(t)
	if _, after, _ := coord.counts(); after != before+1 {
		t.Fatal("startup pass did not replay a backed-off record")
	}
}

// sealFailingJournal fails seals of offline admit records.
type sealFailingJournal struct {
	SettlementJournal
}

func (f sealFailingJournal) WriteSeal(key journal.Key, result string) error {
	if key.Effect == journal.EffectRoutedOfflineAdmit {
		return errors.New("disk full")
	}
	return f.SettlementJournal.WriteSeal(key, result)
}

// Exposure is released only once the offline record's seal is written.
func TestRoutedOfflineExposureKeptWhenSealFails(t *testing.T) {
	coord := newOfflineCoordinator(t)
	h := newOfflineHarness(t, coord, "", "", true)
	h.startup(t)
	h.admitOffline(t, "seal-fail", "close")
	h.srv.journal = sealFailingJournal{SettlementJournal: h.jnl}
	h.startup(t)
	if got := h.srv.offlineAdmit.accountExposure("acct"); got != 300 {
		t.Fatalf("exposure after failed seal %d want 300", got)
	}
	h.srv.journal = h.jnl
	h.startup(t)
	if got := h.srv.offlineAdmit.accountExposure("acct"); got != 0 {
		t.Fatalf("exposure after seal %d", got)
	}
}

func TestRoutedOfflineMetricsOnlyWhenEnabled(t *testing.T) {
	coord := newOfflineCoordinator(t)
	if out := newOfflineHarness(t, coord, "", "", false).srv.routedOfflinePrometheus(); out != "" {
		t.Fatalf("metrics printed with the flag off:\n%s", out)
	}
	if out := newOfflineHarness(t, coord, "", "", true).srv.routedOfflinePrometheus(); !strings.Contains(out, "gateway_routed_offline_holds 0") {
		t.Fatalf("metrics missing with the flag on:\n%s", out)
	}
	// Flag turned off to drain leftover records: the families stay.
	h := newOfflineHarness(t, coord, "", "", true)
	h.startup(t)
	h.admitOffline(t, "left", "close")
	h.srv.cfg.RouterBackend.OfflineAdmit.Enabled = false
	if out := h.srv.routedOfflinePrometheus(); !strings.Contains(out, "gateway_routed_offline_holds 1") {
		t.Fatalf("metrics hidden while records remain:\n%s", out)
	}
}

// scanHookJournal runs after once the first Scan has returned, as a request
// finishing right after the pass scanned the journal would.
type scanHookJournal struct {
	SettlementJournal
	once  *sync.Once
	after func()
}

func (j scanHookJournal) Scan() (journal.ScanResult, error) {
	res, err := j.SettlementJournal.Scan()
	j.once.Do(j.after)
	return res, err
}

// A long offline request in flight when the pass scanned (only its dispatch
// record journaled) that finishes during the pass is not replayed from the
// stale scan: the next pass sends its real close, never the bound.
func TestRoutedOfflineReplaySkipsRequestInFlightAtScan(t *testing.T) {
	coord := newOfflineCoordinator(t)
	h := newOfflineHarness(t, coord, "", "", true)
	h.startup(t)
	resp := h.admitOffline(t, "long", "dispatch")
	untrack := h.srv.trackRoutedHold(resp.HoldID)
	h.advance(time.Hour) // past the routed grace window
	h.srv.journal = scanHookJournal{SettlementJournal: h.jnl, once: &sync.Once{}, after: func() {
		h.srv.journalOfflineRoutedClose(journal.Record{
			AccountID: "acct", RequestID: "long", WrittenAtUnixMS: h.clock.Load().UnixMilli(),
			RoutedHoldID: resp.HoldID, PromptTokens: 21, CompletionTokens: 5,
			RoutedSettleReason: "completed", RoutedModel: offlineTestModel,
		})
		untrack()
	}}
	if _, err := h.srv.RecoverSettlementJournal(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	if _, lates, closes := coord.counts(); lates != 0 || closes != 0 {
		t.Fatalf("replayed from a stale scan: lates %d closes %d", lates, closes)
	}
	if _, err := h.srv.RecoverSettlementJournal(context.Background(), 100); err != nil {
		t.Fatal(err)
	}
	_, lates, closes := coord.counts()
	if lates != 1 || closes != 1 {
		t.Fatalf("lates %d closes %d", lates, closes)
	}
	if c := coord.lastClose(); c.UseBound || c.PromptTokens != 21 || c.CompletionTokens != 5 || c.SettleReason != "completed" {
		t.Fatalf("close %+v", c)
	}
}
