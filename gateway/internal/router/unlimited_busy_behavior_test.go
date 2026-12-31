package router

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// overflowAdmitBody is the fake coordinator's PAYG overflow admit answer.
func overflowAdmitBody(req routedBillingAdmitRequest) routedBillingAdmitResponse {
	return routedBillingAdmitResponse{
		HoldID: req.HoldID, AccountID: req.AccountID, RequestID: req.RequestID, Model: req.Model,
		Funding: "prepaid", Day: req.Day, BoundCredits: 1000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000,
		BillingMode: billingModePaygOverflow, BusyBehavior: unlimitedBusyPaygOverflow,
	}
}

func busyRefusal(code, behavior string, declined bool) map[string]any {
	e := map[string]any{"type": "rate_limit_exceeded", "code": code, "message": "busy", "busy_behavior": behavior}
	if code == "plan_slow_lane_paced" {
		e["retry_after_ms"] = 60_000
	}
	if declined {
		e["overflow_declined"] = true
	}
	return map[string]any{"error": e}
}

// fillUnlimitedSlots starts n blocked Unlimited requests and waits for each
// to reach the upstream.
func fillUnlimitedSlots(t *testing.T, e *unlimitedHarness, n int) chan int {
	t.Helper()
	done := make(chan int, n)
	for i := 0; i < n; i++ {
		go func() { done <- e.do(unlimitedTestModel, "block", nil).Code }()
		select {
		case <-e.started:
		case <-time.After(5 * time.Second):
			t.Fatalf("blocked request %d did not reach the upstream", i+1)
		}
	}
	return done
}

func (e *unlimitedHarness) lastAdmit(t *testing.T) routedBillingAdmitRequest {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.admitReqs) == 0 {
		t.Fatal("no admit request recorded")
	}
	return e.admitReqs[len(e.admitReqs)-1]
}

func (e *unlimitedHarness) admitCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.admitReqs)
}

func TestWaitForUnlimitedSlotWithAccountDefault(t *testing.T) {
	for _, tc := range []struct {
		header   string
		behavior string
		want     bool
	}{
		{"", "", true},
		{"", unlimitedBusyWait, true},
		{"", unlimitedBusyFailFast, false},
		{"", unlimitedBusyPaygOverflow, true},
		{"", "bogus", true},
		{"false", unlimitedBusyWait, false},
		{"FALSE", unlimitedBusyPaygOverflow, false},
		{"true", unlimitedBusyFailFast, true},
		{"yes", unlimitedBusyFailFast, true},
		{"  ", unlimitedBusyFailFast, false},
	} {
		r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		if tc.header != "" {
			r.Header.Set(waitForSlotHeader, tc.header)
		}
		if got := waitForUnlimitedSlotWith(r, tc.behavior); got != tc.want {
			t.Fatalf("header %q behavior %q: wait=%v, want %v", tc.header, tc.behavior, got, tc.want)
		}
	}
}

func TestUnlimitedBusyPrefsCacheBoundedAndExpiring(t *testing.T) {
	var p unlimitedBusyPrefs
	now := time.Now()
	p.note("a", unlimitedBusyPaygOverflow, 2, now)
	p.note("a", unlimitedBusyPaygOverflow, 0, now.Add(time.Second))
	if got, ok := p.get("a", now.Add(time.Second)); !ok || got.agents != 2 || got.behavior != unlimitedBusyPaygOverflow {
		t.Fatalf("agents must be kept when an answer omits them: %+v %v", got, ok)
	}
	p.note("a", "no_limit", 3, now)
	if got, _ := p.get("a", now.Add(time.Second)); got.behavior != unlimitedBusyPaygOverflow {
		t.Fatalf("an unknown behavior must be ignored: %+v", got)
	}
	if _, ok := p.get("a", now.Add(unlimitedBusyPrefTTL+2*time.Second)); ok {
		t.Fatal("cached behavior must expire")
	}
	for i := 0; i < unlimitedBusyPrefMax+10; i++ {
		p.note("acct"+string(rune(i)), unlimitedBusyWait, 1, now)
	}
	if len(p.m) > unlimitedBusyPrefMax {
		t.Fatalf("cache grew to %d", len(p.m))
	}
}

// fail_fast as the account default answers 429 at once without a header,
// like X-Wait-For-Slot: false; an explicit header still wins both ways.
func TestUnlimitedBusyFailFastDefaultAndHeaderOverride(t *testing.T) {
	e := newUnlimitedHarness(t, 8)
	e.busyBehavior = unlimitedBusyFailFast
	done := fillUnlimitedSlots(t, e, unlimitedSlotsPerSeat)

	start := time.Now()
	rec := e.do(unlimitedTestModel, "sixth", nil)
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "plan_slots_busy") {
		t.Fatalf("fail_fast default: %d %s", rec.Code, rec.Body.String())
	}
	if waited := time.Since(start); waited > 2*time.Second {
		t.Fatalf("fail_fast default waited %s", waited)
	}
	if adm := e.lastAdmit(t); adm.UnlimitedOverflow || adm.UnlimitedSlotsFull {
		t.Fatalf("fail_fast must never ask for overflow: %+v", adm)
	}
	headerFalse := e.do(unlimitedTestModel, "sixth", map[string]string{waitForSlotHeader: "false"})
	if headerFalse.Code != rec.Code || headerFalse.Header().Get("X-RateLimit-Limit-Requests") != rec.Header().Get("X-RateLimit-Limit-Requests") {
		t.Fatalf("fail_fast default must match X-Wait-For-Slot: false: %d vs %d", rec.Code, headerFalse.Code)
	}

	// X-Wait-For-Slot: true overrides fail_fast: the request waits for a
	// slot and runs once one frees.
	waited := make(chan int, 1)
	go func() { waited <- e.do(unlimitedTestModel, "after", map[string]string{waitForSlotHeader: "true"}).Code }()
	time.Sleep(100 * time.Millisecond)
	select {
	case code := <-waited:
		t.Fatalf("explicit true must wait, finished with %d", code)
	default:
	}
	close(e.release)
	if code := <-waited; code != http.StatusOK {
		t.Fatalf("explicit true after a slot freed: %d", code)
	}
	for i := 0; i < unlimitedSlotsPerSeat; i++ {
		if code := <-done; code != http.StatusOK {
			t.Fatalf("blocked request: %d", code)
		}
	}
}

// The default (wait) keeps the bounded wait; X-Wait-For-Slot: false still
// fails fast.
func TestUnlimitedBusyWaitDefaultUnchanged(t *testing.T) {
	e := newUnlimitedHarness(t, 8)
	e.busyBehavior = unlimitedBusyWait
	done := fillUnlimitedSlots(t, e, unlimitedSlotsPerSeat)
	if rec := e.do(unlimitedTestModel, "x", map[string]string{waitForSlotHeader: "false"}); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("header false: %d", rec.Code)
	}
	waited := make(chan int, 1)
	go func() { waited <- e.do(unlimitedTestModel, "after", nil).Code }()
	time.Sleep(100 * time.Millisecond)
	select {
	case code := <-waited:
		t.Fatalf("default wait must wait, finished with %d", code)
	default:
	}
	if adm := e.lastAdmit(t); adm.UnlimitedOverflow {
		t.Fatalf("wait must never ask for overflow: %+v", adm)
	}
	close(e.release)
	if code := <-waited; code != http.StatusOK {
		t.Fatalf("waiter: %d", code)
	}
	for i := 0; i < unlimitedSlotsPerSeat; i++ {
		<-done
	}
	if unlimitedMaxWaitersPerAccount != 2 || unlimitedMaxPaceWaitersPerAccount != 4 {
		t.Fatalf("waiter caps changed: %d slot waiters, %d slow-lane waiters", unlimitedMaxWaitersPerAccount, unlimitedMaxPaceWaitersPerAccount)
	}
}

// With payg_overflow and every gateway slot taken, a request without a
// header asks for an overflow admit (slots full) and runs as an ordinary
// PAYG request: labelled, not Unlimited traffic, taking no Unlimited slot,
// closed once at its real usage.
func TestUnlimitedPaygOverflowWhenGatewaySlotsFull(t *testing.T) {
	e := newUnlimitedHarness(t, 8)
	e.busyBehavior = unlimitedBusyPaygOverflow
	e.agents = 1
	e.admitHook = func(req routedBillingAdmitRequest) (int, any) {
		if req.Model == unlimitedTestModel && req.UnlimitedOverflow && req.UnlimitedSlotsFull {
			return http.StatusOK, overflowAdmitBody(req)
		}
		return 0, nil
	}
	// Below the slot limit: overflow flag (account opted in) but not full,
	// so the coordinator admits under the plan.
	rec := e.do(unlimitedTestModel, "warm", nil)
	if rec.Code != http.StatusOK || rec.Header().Get(billingModeHeader) != "" {
		t.Fatalf("warm request: %d %v", rec.Code, rec.Header())
	}
	done := fillUnlimitedSlots(t, e, unlimitedSlotsPerSeat)
	if adm := e.lastAdmit(t); !adm.UnlimitedOverflow || adm.UnlimitedSlotsFull {
		t.Fatalf("admits below the limit ask for overflow without slots_full: %+v", adm)
	}

	rec = e.do(unlimitedTestModel, "overflow", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("overflow request: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get(billingModeHeader) != billingModePaygOverflow || rec.Header().Get(unlimitedPriorityHeader) != "" {
		t.Fatalf("overflow headers: %v", rec.Header())
	}
	adm := e.lastAdmit(t)
	if !adm.UnlimitedOverflow || !adm.UnlimitedSlotsFull {
		t.Fatalf("overflow admit flags: %+v", adm)
	}
	if n := e.srv.unlimitedSlots.inFlight("acct_unlimited"); n != unlimitedSlotsPerSeat {
		t.Fatalf("overflow must take no Unlimited slot: in flight %d", n)
	}
	classes := e.seenClasses(unlimitedTestModel)
	if last := classes[len(classes)-1]; last != "" {
		t.Fatalf("overflow upstream traffic class = %q, want none", last)
	}
	e.mu.Lock()
	var overflowCloses []routedBillingCloseRequest
	for _, c := range e.closed {
		if c.HoldID == adm.HoldID {
			overflowCloses = append(overflowCloses, c)
		}
	}
	e.mu.Unlock()
	if len(overflowCloses) != 1 || overflowCloses[0].PromptTokens != 10 || overflowCloses[0].CompletionTokens != 2 || overflowCloses[0].UseBoundObserved {
		t.Fatalf("overflow hold must close once at its usage: %+v", overflowCloses)
	}
	if !e.srv.unlimitedEntitledFor("acct_unlimited", unlimitedTestModel) {
		t.Fatal("an overflow admit must keep the account's Unlimited entitlement mark")
	}

	// An explicit X-Wait-For-Slot header wins: no overflow is asked for.
	if rec := e.do(unlimitedTestModel, "hdr", map[string]string{waitForSlotHeader: "false"}); rec.Code != http.StatusTooManyRequests || rec.Header().Get(billingModeHeader) != "" {
		t.Fatalf("explicit false with overflow opt-in: %d %v", rec.Code, rec.Header())
	}
	if adm := e.lastAdmit(t); adm.UnlimitedOverflow || adm.UnlimitedSlotsFull {
		t.Fatalf("explicit header must not ask for overflow: %+v", adm)
	}
	close(e.release)
	for i := 0; i < unlimitedSlotsPerSeat; i++ {
		if code := <-done; code != http.StatusOK {
			t.Fatalf("blocked request: %d", code)
		}
	}
	// The next normal Unlimited response carries no billing-mode label.
	if rec := e.do(unlimitedTestModel, "after", nil); rec.Header().Get(billingModeHeader) != "" {
		t.Fatalf("label leaked onto an Unlimited response: %v", rec.Header())
	}
}

// A cold gateway (no cached setting) admits without the flag; the
// coordinator's busy refusal reports payg_overflow and the gateway admits
// the same request again asking for the overflow.
func TestUnlimitedPaygOverflowColdCacheReadmits(t *testing.T) {
	e := newUnlimitedHarness(t, 8)
	var mu sync.Mutex
	var readmits int
	e.admitHook = func(req routedBillingAdmitRequest) (int, any) {
		if req.Model != unlimitedTestModel {
			return 0, nil
		}
		if !req.UnlimitedOverflow {
			return http.StatusTooManyRequests, busyRefusal("plan_slots_busy", unlimitedBusyPaygOverflow, false)
		}
		mu.Lock()
		readmits++
		mu.Unlock()
		return http.StatusOK, overflowAdmitBody(req)
	}
	rec := e.do(unlimitedTestModel, "cold", nil)
	if rec.Code != http.StatusOK || rec.Header().Get(billingModeHeader) != billingModePaygOverflow {
		t.Fatalf("cold overflow: %d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}
	e.mu.Lock()
	reqs := append([]routedBillingAdmitRequest(nil), e.admitReqs...)
	e.mu.Unlock()
	if len(reqs) != 2 || reqs[0].UnlimitedOverflow || !reqs[1].UnlimitedOverflow || reqs[0].HoldID == reqs[1].HoldID || reqs[0].RequestID != reqs[1].RequestID {
		t.Fatalf("admits: %+v", reqs)
	}
	// Warm now: the next request asks for the overflow at once.
	if rec := e.do(unlimitedTestModel, "warm", nil); rec.Code != http.StatusOK || e.lastAdmit(t).UnlimitedOverflow != true || e.admitCount() != 3 {
		t.Fatalf("warm overflow: %d admits=%d", rec.Code, e.admitCount())
	}
	// An explicit header: busy refusal, no re-admit.
	before := e.admitCount()
	if rec := e.do(unlimitedTestModel, "hdr", map[string]string{waitForSlotHeader: "true"}); rec.Code != http.StatusTooManyRequests || e.admitCount() != before+1 {
		t.Fatalf("explicit header: %d admits %d->%d", rec.Code, before, e.admitCount())
	}
}

// Insufficient balance: the coordinator declines the overflow and the
// buyer gets the same 429 as any busy refusal, at once, with no re-admit and
// no slow-lane hold.
func TestUnlimitedPaygOverflowDeclinedIs429(t *testing.T) {
	for _, code := range []string{"plan_slots_busy", "plan_slow_lane_paced"} {
		t.Run(code, func(t *testing.T) {
			e := newUnlimitedHarness(t, 8)
			e.admitHook = func(req routedBillingAdmitRequest) (int, any) {
				if req.Model != unlimitedTestModel {
					return 0, nil
				}
				return http.StatusTooManyRequests, busyRefusal(code, unlimitedBusyPaygOverflow, req.UnlimitedOverflow)
			}
			start := time.Now()
			rec := e.do(unlimitedTestModel, "poor", nil)
			if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), code) || rec.Header().Get(billingModeHeader) != "" {
				t.Fatalf("declined overflow: %d %s", rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "insufficient") || strings.Contains(rec.Body.String(), "overflow_declined") || strings.Contains(rec.Body.String(), "busy_behavior") {
				t.Fatalf("internal fields or billing error leaked: %s", rec.Body.String())
			}
			if waited := time.Since(start); waited > 2*time.Second {
				t.Fatalf("declined overflow waited %s", waited)
			}
			// First admit without the flag (cold), one re-admit with it, and
			// no more: a declined overflow is never held or retried.
			if n := e.admitCount(); n != 2 {
				t.Fatalf("admits = %d, want 2", n)
			}
			if code == "plan_slots_busy" && rec.Header().Get("X-RateLimit-Limit-Requests") == "" {
				t.Fatalf("busy 429 shape changed: %v", rec.Header())
			}
			if code == "plan_slow_lane_paced" {
				if rec.Header().Get("Retry-After") == "" || rec.Header().Get(unlimitedNextAdmitHeader) == "" || rec.Header().Get(shouldRetryHeader) != "true" {
					t.Fatalf("paced 429 shape changed: %v", rec.Header())
				}
				if !strings.Contains(rec.Body.String(), "https://malibu.tech/console/balance") || !strings.Contains(rec.Body.String(), "PAYG credit balance could not cover overflow") {
					t.Fatalf("paced overflow-declined 429 missing top-up guidance: %s", rec.Body.String())
				}
			}
		})
	}
}

// Slow lane: with fail_fast the paced request is refused at once; with
// payg_overflow but no slow-lane overflow it is held as before.
func TestUnlimitedSlowLaneBusyBehavior(t *testing.T) {
	e := newUnlimitedHarness(t, 8)
	e.admitHook = func(req routedBillingAdmitRequest) (int, any) {
		if req.Model != unlimitedTestModel {
			return 0, nil
		}
		return http.StatusTooManyRequests, busyRefusal("plan_slow_lane_paced", unlimitedBusyFailFast, false)
	}
	start := time.Now()
	rec := e.do(unlimitedTestModel, "paced", nil)
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "plan_slow_lane_paced") || time.Since(start) > 2*time.Second {
		t.Fatalf("fail_fast paced: %d %s after %s", rec.Code, rec.Body.String(), time.Since(start))
	}
	if e.admitCount() != 1 {
		t.Fatalf("fail_fast paced admits = %d", e.admitCount())
	}

	e2 := newUnlimitedHarness(t, 8)
	var mu sync.Mutex
	paced := 2
	e2.admitHook = func(req routedBillingAdmitRequest) (int, any) {
		if req.Model != unlimitedTestModel {
			return 0, nil
		}
		mu.Lock()
		defer mu.Unlock()
		if paced > 0 {
			// 1st: cold, no flag; 2nd: the overflow re-admit, which the
			// coordinator keeps on the plan (no slow-lane overflow).
			if (paced == 1) != req.UnlimitedOverflow {
				t.Errorf("admit %d overflow flag = %v", 3-paced, req.UnlimitedOverflow)
			}
			paced--
			body := busyRefusal("plan_slow_lane_paced", unlimitedBusyPaygOverflow, false)
			body["error"].(map[string]any)["retry_after_ms"] = 30
			return http.StatusTooManyRequests, body
		}
		if req.UnlimitedOverflow {
			t.Errorf("a pace-wait re-admit must not ask for overflow: %+v", req)
		}
		return 0, nil
	}
	// The coordinator kept the request on the plan (no slow-lane overflow):
	// the gateway re-admits once with the flag (cold cache), then holds it
	// and re-admits without the flag.
	if rec := e2.do(unlimitedTestModel, "paced", nil); rec.Code != http.StatusOK || rec.Header().Get(billingModeHeader) != "" {
		t.Fatalf("paced with payg_overflow and no slow-lane overflow: %d %s", rec.Code, rec.Body.String())
	}
	if n := e2.admitCount(); n != 3 {
		t.Fatalf("admits = %d, want cold + overflow re-admit + pace re-admit", n)
	}
}

func TestUnlimitedOverflowNeverFeedsOfflineSnapshot(t *testing.T) {
	e := newUnlimitedHarness(t, 8)
	req := routedBillingAdmitRequest{AccountID: "acct_unlimited", RequestID: "r1", Model: unlimitedTestModel, KeyID: "k1"}
	resp := overflowAdmitBody(req)
	resp.OfflineEligible = true
	resp.PrepaidAvailableCredits = 10_000
	e.srv.observeRoutedAdmitForOffline(req, resp, nil)
	e.srv.offlineAdmit.mu.Lock()
	_, has := e.srv.offlineAdmit.snapshots["acct_unlimited"]
	e.srv.offlineAdmit.mu.Unlock()
	if has {
		t.Fatal("an overflow answer must not create an offline snapshot")
	}
}

func TestSetBillingModeHeader(t *testing.T) {
	h := http.Header{}
	setBillingModeHeader(h, routedBillingAdmitResponse{BillingMode: billingModePaygOverflow})
	if h.Get(billingModeHeader) != billingModePaygOverflow {
		t.Fatalf("overflow label missing: %v", h)
	}
	setBillingModeHeader(h, routedBillingAdmitResponse{UnlimitedApplied: true})
	if h.Get(billingModeHeader) != "" {
		t.Fatalf("label must clear: %v", h)
	}
	setBillingModeHeader(h, routedBillingAdmitResponse{BillingMode: billingModePaygOverflow, UnlimitedApplied: true})
	if h.Get(billingModeHeader) != "" {
		t.Fatalf("an inconsistent answer must not be labelled: %v", h)
	}
	setBillingModeHeader(h, routedBillingAdmitResponse{BillingMode: "something_else"})
	if h.Get(billingModeHeader) != "" {
		t.Fatalf("unknown modes must not be labelled: %v", h)
	}
}

func TestCORSExposesBillingModeHeader(t *testing.T) {
	h := http.Header{}
	setCORSHeaders(h, "https://malibu.tech")
	if !strings.Contains(h.Get("Access-Control-Expose-Headers"), billingModeHeader) {
		t.Fatalf("expose headers: %q", h.Get("Access-Control-Expose-Headers"))
	}
}

func TestGatewayProxiesUnlimitedBusyBehavior(t *testing.T) {
	var mu sync.Mutex
	type seen struct{ method, path, acct, body, ctype string }
	var calls []seen
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body []byte
		if r.Body != nil {
			body, _ = io.ReadAll(r.Body)
		}
		if !strings.HasPrefix(r.URL.Path, "/internal/plans/") {
			if strings.HasPrefix(r.URL.Path, "/internal/prepaid/key-budgets/") && r.Method == http.MethodGet {
				return responseWithBody(http.StatusNotFound, http.Header{"Content-Type": []string{"application/json"}}, `{}`), nil
			}
			// The PUT's key-lock check reads key budgets: none set.
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"budgets":[]}`), nil
		}
		mu.Lock()
		calls = append(calls, seen{r.Method, r.URL.Path, r.Header.Get(affiliateAccountHeader), string(body), r.Header.Get("Content-Type")})
		mu.Unlock()
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"busy_behavior":"payg_overflow","slow_lane_overflow":false}`), nil
	})}
	h, store, _, cfg := newRetryHarness(t, client, nil)
	key := createAccountAndKey(t, store, cfg, "acct_busy_buyer")
	do := func(method, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/v1/plans/unlimited/busy-behavior", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set(affiliateAccountHeader, "acct_spoofed")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := do(http.MethodGet, ""); rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") == "" {
		t.Fatalf("GET: %d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}
	rec := do(http.MethodPut, `{"busy_behavior":"payg_overflow"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out["busy_behavior"] != "payg_overflow" {
		t.Fatalf("PUT body: %s %v", rec.Body.String(), err)
	}
	if rec := do(http.MethodPost, `{}`); rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET, PUT" {
		t.Fatalf("POST: %d Allow %q", rec.Code, rec.Header().Get("Allow"))
	}
	if rec := do(http.MethodDelete, ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE: %d", rec.Code)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 2 {
		t.Fatalf("upstream calls: %+v", calls)
	}
	if calls[0].method != http.MethodGet || calls[0].path != "/internal/plans/unlimited/busy-behavior" || calls[0].acct != "acct_busy_buyer" {
		t.Fatalf("GET relay: %+v", calls[0])
	}
	if calls[1].method != http.MethodPut || calls[1].path != "/internal/plans/unlimited/busy-behavior" || calls[1].acct != "acct_busy_buyer" ||
		calls[1].body != `{"busy_behavior":"payg_overflow"}` || calls[1].ctype != "application/json" {
		t.Fatalf("PUT relay: %+v", calls[1])
	}
}

func TestActivityRowBillingMode(t *testing.T) {
	row := activityUpstreamRequest{RequestID: "r", Status: "ok", BillingMode: billingModePaygOverflow}
	if got := activityRowJSON(row, nil)["billing_mode"]; got != billingModePaygOverflow {
		t.Fatalf("overflow row billing_mode = %v", got)
	}
	row.BillingMode = "secret_internal_mode"
	if got := activityRowJSON(row, nil)["billing_mode"]; got != nil {
		t.Fatalf("unknown billing_mode must not reach buyers: %v", got)
	}
	row.BillingMode = ""
	if got, ok := activityRowJSON(row, nil)["billing_mode"]; !ok || got != nil {
		t.Fatalf("plain row billing_mode = %v (present %v), want null", got, ok)
	}
}

// A restricted key (here: a model allowlist, no credit budget) of a
// signed-in account must not change the account's busy behavior.
func TestGatewayBusyBehaviorPutRefusedForRestrictedKey(t *testing.T) {
	for name, policy := range map[string]string{
		"allowlist":  `"allowed_models":["` + unlimitedTestModel + `"]`,
		"spendAlert": `"spend_alert_webhook_url":"https://hooks.example.com/alert"`,
		"budget":     `"budget_credits":1000`,
	} {
		t.Run(name, func(t *testing.T) { testBusyBehaviorPutRestricted(t, policy) })
	}
}

func testBusyBehaviorPutRestricted(t *testing.T, policy string) {
	var mu sync.Mutex
	var keyID string
	var plansCalls int
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			_, _ = io.ReadAll(r.Body)
		}
		mu.Lock()
		defer mu.Unlock()
		if strings.HasPrefix(r.URL.Path, "/internal/plans/") {
			plansCalls++
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"busy_behavior":"wait","slow_lane_overflow":false}`), nil
		}
		if strings.HasPrefix(r.URL.Path, "/internal/prepaid/key-budgets/") && r.Method == http.MethodGet {
			return responseWithBody(http.StatusNotFound, http.Header{"Content-Type": []string{"application/json"}}, `{}`), nil
		}
		body := `{"data":[{"key_id":"` + keyID + `",` + policy + `}]}`
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, body), nil
	})}
	h, store, _, cfg := newRetryHarness(t, client, nil)
	key := createAccountAndKey(t, store, cfg, "acct_busy_restricted")
	keys, err := store.ListAPIKeys(t.Context(), "acct_busy_restricted")
	if err != nil || len(keys) == 0 {
		t.Fatalf("list keys: %v %d", err, len(keys))
	}
	mu.Lock()
	keyID = keys[0].KeyID
	mu.Unlock()
	do := func(method, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/v1/plans/unlimited/busy-behavior", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if rec := do(http.MethodPut, `{"busy_behavior":"payg_overflow"}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "key_budget_locked") {
		t.Fatalf("restricted key PUT: %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(http.MethodGet, ""); rec.Code != http.StatusOK {
		t.Fatalf("restricted key GET: %d %s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if plansCalls != 1 {
		t.Fatalf("the refused PUT must not reach the coordinator: plans calls %d", plansCalls)
	}
}

// A cold gateway (no cached setting, so no slot was taken before the admit)
// whose slots are all taken keeps the plan admit and waits for a slot as
// under wait: the request id already holds a plan hold, so it cannot become
// an overflow (the coordinator admits a request id once).
func TestUnlimitedPaygOverflowColdCacheSlotsFullWaits(t *testing.T) {
	e := newUnlimitedHarness(t, 8)
	e.busyBehavior = unlimitedBusyPaygOverflow
	e.agents = 1
	e.admitHook = func(req routedBillingAdmitRequest) (int, any) {
		if req.Model == unlimitedTestModel && req.UnlimitedOverflow && req.UnlimitedSlotsFull {
			return http.StatusOK, overflowAdmitBody(req)
		}
		return 0, nil
	}
	done := fillUnlimitedSlots(t, e, unlimitedSlotsPerSeat)
	e.srv.unlimitedBusy.mu.Lock()
	e.srv.unlimitedBusy.m = nil // gateway restart: nothing cached
	e.srv.unlimitedBusy.mu.Unlock()
	before := e.admitCount()
	waited := make(chan *httptest.ResponseRecorder, 1)
	go func() { waited <- e.do(unlimitedTestModel, "cold", nil) }()
	time.Sleep(150 * time.Millisecond)
	select {
	case rec := <-waited:
		t.Fatalf("cold request must wait for a slot, finished %d %s", rec.Code, rec.Body.String())
	default:
	}
	close(e.release)
	rec := <-waited
	if rec.Code != http.StatusOK || rec.Header().Get(billingModeHeader) != "" {
		t.Fatalf("cold request after a slot freed: %d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}
	if n := e.admitCount() - before; n != 1 {
		t.Fatalf("cold request admits = %d, want 1 (no re-admit of a held request id)", n)
	}
	for i := 0; i < unlimitedSlotsPerSeat; i++ {
		<-done
	}
}

// Concurrent burst: each request takes its gateway slot before the admit,
// at most the slot count run on the plan, and every other one is admitted
// as a PAYG overflow at once; none waits and none is refused.
func TestUnlimitedPaygOverflowBurstNeverExceedsSlots(t *testing.T) {
	e := newUnlimitedHarness(t, 16)
	e.busyBehavior = unlimitedBusyPaygOverflow
	e.agents = 1
	e.admitHook = func(req routedBillingAdmitRequest) (int, any) {
		if req.Model == unlimitedTestModel && req.UnlimitedOverflow && req.UnlimitedSlotsFull {
			return http.StatusOK, overflowAdmitBody(req)
		}
		return 0, nil
	}
	// Warm the entitlement mark and the cached setting.
	if rec := e.do(unlimitedTestModel, "warm", nil); rec.Code != http.StatusOK {
		t.Fatalf("warm: %d %s", rec.Code, rec.Body.String())
	}
	const n = unlimitedSlotsPerSeat + 3 // the harness allows 8 per model
	type res struct {
		code int
		mode string
		body string
	}
	out := make(chan res, n)
	for i := 0; i < n; i++ {
		go func() {
			rec := e.do(unlimitedTestModel, "block", nil)
			out <- res{rec.Code, rec.Header().Get(billingModeHeader), rec.Body.String()}
		}()
	}
	// The plan requests block upstream; overflow requests block too.
	for i := 0; i < n; i++ {
		select {
		case <-e.started:
		case r := <-out:
			t.Fatalf("request finished early: %d %q %s after %d started", r.code, r.mode, r.body, i)
		case <-time.After(5 * time.Second):
			t.Fatalf("only %d of %d requests reached the upstream", i, n)
		}
	}
	if got := e.srv.unlimitedSlots.inFlight("acct_unlimited"); got != unlimitedSlotsPerSeat {
		t.Fatalf("plan slots in flight = %d, want %d", got, unlimitedSlotsPerSeat)
	}
	close(e.release)
	overflow := 0
	for i := 0; i < n; i++ {
		r := <-out
		if r.code != http.StatusOK {
			t.Fatalf("burst request: %d", r.code)
		}
		if r.mode == billingModePaygOverflow {
			overflow++
		}
	}
	if overflow != n-unlimitedSlotsPerSeat {
		t.Fatalf("overflow responses = %d, want %d", overflow, n-unlimitedSlotsPerSeat)
	}
}

// Slots full and the overflow cannot be funded: the plan hold was given back
// and the buyer gets the busy 429 at once.
func TestUnlimitedPaygOverflowSlotsFullUnfundedIs429(t *testing.T) {
	e := newUnlimitedHarness(t, 8)
	e.busyBehavior = unlimitedBusyPaygOverflow
	e.agents = 1
	e.admitHook = func(req routedBillingAdmitRequest) (int, any) {
		if req.Model == unlimitedTestModel && req.UnlimitedOverflow && req.UnlimitedSlotsFull {
			return http.StatusTooManyRequests, busyRefusal("plan_slots_busy", unlimitedBusyPaygOverflow, true)
		}
		return 0, nil
	}
	done := fillUnlimitedSlots(t, e, unlimitedSlotsPerSeat)
	start := time.Now()
	rec := e.do(unlimitedTestModel, "poor", nil)
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "plan_slots_busy") || rec.Header().Get(billingModeHeader) != "" {
		t.Fatalf("unfunded overflow: %d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("unfunded overflow waited %s", time.Since(start))
	}
	close(e.release)
	for i := 0; i < unlimitedSlotsPerSeat; i++ {
		<-done
	}
}

func TestUnlimitedOverflowClearsPrepaidOfflineSnapshot(t *testing.T) {
	e := newUnlimitedHarness(t, 8)
	e.srv.mu.Lock()
	e.srv.cfg.RouterBackend.OfflineAdmit.Enabled = true
	e.srv.mu.Unlock()
	e.srv.offlineAdmit.mu.Lock()
	if e.srv.offlineAdmit.snapshots == nil {
		e.srv.offlineAdmit.snapshots = map[string]*routedOfflineSnapshot{}
	}
	now := e.srv.now()
	e.srv.offlineAdmit.snapshots["acct_unlimited"] = &routedOfflineSnapshot{prepaidAt: now, unlimitedAt: now}
	e.srv.offlineAdmit.mu.Unlock()
	req := routedBillingAdmitRequest{AccountID: "acct_unlimited", RequestID: "r1", Model: unlimitedTestModel, KeyID: "k1"}
	e.srv.observeRoutedAdmitForOffline(req, overflowAdmitBody(req), nil)
	e.srv.offlineAdmit.mu.Lock()
	snap := e.srv.offlineAdmit.snapshots["acct_unlimited"]
	e.srv.offlineAdmit.mu.Unlock()
	if !snap.prepaidAt.IsZero() || snap.unlimitedAt.IsZero() {
		t.Fatalf("overflow must clear only the prepaid class: prepaid %v unlimited %v", snap.prepaidAt, snap.unlimitedAt)
	}
}

func TestUnlimitedDeclinedOverflowClearsPrepaidOfflineSnapshot(t *testing.T) {
	e := newUnlimitedHarness(t, 8)
	e.srv.mu.Lock()
	e.srv.cfg.RouterBackend.OfflineAdmit.Enabled = true
	e.srv.mu.Unlock()
	now := e.srv.now()
	e.srv.offlineAdmit.mu.Lock()
	if e.srv.offlineAdmit.snapshots == nil {
		e.srv.offlineAdmit.snapshots = map[string]*routedOfflineSnapshot{}
	}
	e.srv.offlineAdmit.snapshots["acct_unlimited"] = &routedOfflineSnapshot{prepaidAt: now, unlimitedAt: now}
	e.srv.offlineAdmit.mu.Unlock()
	req := routedBillingAdmitRequest{AccountID: "acct_unlimited", RequestID: "r1", Model: unlimitedTestModel, KeyID: "k1", UnlimitedOverflow: true}
	e.srv.observeRoutedAdmitForOffline(req, routedBillingAdmitResponse{}, &routedBillingHTTPError{Status: 429, RawStatus: 429, Code: "plan_slots_busy", RawCode: "plan_slots_busy", OverflowDeclined: true})
	e.srv.offlineAdmit.mu.Lock()
	snap := e.srv.offlineAdmit.snapshots["acct_unlimited"]
	e.srv.offlineAdmit.mu.Unlock()
	if snap != nil && !snap.prepaidAt.IsZero() {
		t.Fatalf("a declined overflow must stop prepaid offline admission: %v", snap.prepaidAt)
	}
}
