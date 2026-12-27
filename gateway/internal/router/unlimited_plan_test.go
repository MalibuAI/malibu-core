package router

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const (
	unlimitedTestModel = "deepseek/deepseek-v4.1-flash"
	paygTestModel      = "anthropic/claude-sonnet-4-5"
)

func TestUnlimitedSlotsArePerAccountAndBounded(t *testing.T) {
	var u unlimitedSlots
	ctx := context.Background()
	if unlimitedSlotsPerSeat != 5 {
		t.Fatalf("unlimitedSlotsPerSeat = %d, want 5", unlimitedSlotsPerSeat)
	}
	held := make([]func(), 0, unlimitedSlotsPerSeat)
	for i := 0; i < unlimitedSlotsPerSeat; i++ {
		r, ok := u.acquire(ctx, "a", unlimitedSlotsPerSeat, false, 0)
		if !ok {
			t.Fatalf("slot %d of %d must be free", i+1, unlimitedSlotsPerSeat)
		}
		held = append(held, r)
	}
	r1 := held[0]
	if _, ok := u.acquire(ctx, "a", unlimitedSlotsPerSeat, false, 0); ok {
		t.Fatal("a fail-fast request past the seat's slots must be refused")
	}
	if rb, ok := u.acquire(ctx, "b", unlimitedSlotsPerSeat, false, 0); !ok {
		t.Fatal("another account has its own slots")
	} else {
		rb()
	}
	if _, ok := u.acquire(ctx, "a", unlimitedSlotsPerSeat, true, 20*time.Millisecond); ok {
		t.Fatal("a waiting request must give up after the wait")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, ok := u.acquire(cctx, "a", unlimitedSlotsPerSeat, true, time.Minute); ok {
		t.Fatal("a cancelled request must give up")
	}
	done := make(chan bool, 1)
	go func() {
		r, ok := u.acquire(ctx, "a", unlimitedSlotsPerSeat, true, 5*time.Second)
		if ok {
			r()
		}
		done <- ok
	}()
	time.Sleep(20 * time.Millisecond)
	r1()
	r1() // releasing twice frees one slot only
	if !<-done {
		t.Fatal("a waiting request must take a slot that frees up")
	}
	for _, r := range held[1:] {
		r()
	}
	if n := u.inFlight("a"); n != 0 {
		t.Fatalf("all slots must be free, got %d", n)
	}
	if len(u.accounts) != 0 {
		t.Fatalf("idle accounts must be dropped, got %d", len(u.accounts))
	}
}

func TestWaitForUnlimitedSlotHeader(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	if !waitForUnlimitedSlot(r) {
		t.Fatal("default must wait")
	}
	r.Header.Set(waitForSlotHeader, " FALSE ")
	if waitForUnlimitedSlot(r) {
		t.Fatal("false must fail fast")
	}
	r.Header.Set(waitForSlotHeader, "true")
	if !waitForUnlimitedSlot(r) {
		t.Fatal("true must wait")
	}
}

func TestSellerRouteIneligibleForUnlimited(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	m := config.RouterBackendModelConfig{ID: unlimitedTestModel}
	if !sellerRouteEligible(r, m, routedBillingAdmitResponse{Funding: "prepaid"}, "", false, false, false, false) {
		t.Fatal("baseline prepaid request must be eligible")
	}
	if sellerRouteEligible(r, m, routedBillingAdmitResponse{Funding: "prepaid", UnlimitedApplied: true}, "", false, false, false, false) {
		t.Fatal("an Unlimited Plan hold must never go to a seller")
	}
}

type unlimitedHarness struct {
	h       http.Handler
	srv     *Server
	key     string
	release chan struct{}
	started chan string

	mu      sync.Mutex
	classes map[string][]string // model -> traffic class headers seen upstream
	closed  []routedBillingCloseRequest
	// agents is the unlimited_agents the fake coordinator reports (0 = omit).
	agents int
	// paced is how many covered admits the fake coordinator refuses with
	// plan_slow_lane_paced (retry_after_ms = paceMs) before admitting.
	paced            int
	paceMs           int64
	admits           int
	revokedAfterPace bool
	// busyBehavior is the busy_behavior the fake coordinator reports on
	// Unlimited admits ("" = omit, as an older coordinator); admitHook, when
	// set and returning a non-zero status, answers an admit instead;
	// admitReqs records every admit request.
	busyBehavior string
	admitHook    func(req routedBillingAdmitRequest) (int, any)
	admitReqs    []routedBillingAdmitRequest
	// heldReqs are request ids that got a hold: like the coordinator, a
	// later admit of the same request id is a 409 routed_hold_conflict.
	heldReqs map[string]bool
}

func newUnlimitedHarness(t *testing.T, accountConcurrency int) *unlimitedHarness {
	t.Helper()
	e := &unlimitedHarness{release: make(chan struct{}), started: make(chan string, 16), classes: map[string][]string{}}
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			unl := req.Model == unlimitedTestModel
			bound := int64(1000)
			if unl {
				bound = 0
			}
			e.mu.Lock()
			e.admitReqs = append(e.admitReqs, req)
			hook := e.admitHook
			busyBehavior := e.busyBehavior
			if e.heldReqs == nil {
				e.heldReqs = map[string]bool{}
			}
			if e.heldReqs[req.RequestID] {
				e.mu.Unlock()
				writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]any{
					"type": "invalid_request_error", "code": "routed_hold_conflict", "message": "request_id already admitted",
				}})
				return
			}
			e.mu.Unlock()
			if hook != nil {
				if status, body := hook(req); status != 0 {
					if status == http.StatusOK {
						e.mu.Lock()
						e.heldReqs[req.RequestID] = true
						e.mu.Unlock()
					}
					writeJSON(w, status, body)
					return
				}
			}
			e.mu.Lock()
			agents := e.agents
			pace := unl && e.paced > 0
			if pace {
				e.paced--
			}
			if unl {
				e.admits++
			}
			paceMs := e.paceMs
			revoked := unl && !pace && e.revokedAfterPace
			e.mu.Unlock()
			if pace {
				writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": map[string]any{
					"type": "rate_limit_exceeded", "code": "plan_slow_lane_paced", "message": "paced", "retry_after_ms": paceMs,
				}})
				return
			}
			if revoked {
				writeJSON(w, http.StatusPaymentRequired, map[string]any{"error": map[string]any{
					"type": "insufficient_balance", "code": "insufficient_balance", "message": "plan expired or revoked",
				}})
				return
			}
			e.mu.Lock()
			e.heldReqs[req.RequestID] = true
			e.mu.Unlock()
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: bound, UnlimitedApplied: unl,
				UnlimitedAgents: agents, UnlimitedLane: unlimitedLaneFor(unl), UnlimitedDailyResetMs: unlimitedResetFor(unl),
				BusyBehavior: busyBehaviorFor(unl, busyBehavior),
			})
		case routedBillingClosePath:
			var req routedBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			e.mu.Lock()
			e.closed = append(e.closed, req)
			e.mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]any{"settled": true, "charged_credits": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(coordSrv.Close)
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model    string `json:"model"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		e.mu.Lock()
		e.classes[body.Model] = append(e.classes[body.Model], strings.Join(r.Header.Values(trafficClassHeader), ","))
		e.mu.Unlock()
		if len(body.Messages) > 0 && body.Messages[0].Content == "block" {
			e.started <- body.Model
			<-e.release
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","model":"`+body.Model+`","usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12},"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	t.Cleanup(upstreamSrv.Close)
	t.Cleanup(func() {
		select {
		case <-e.release:
		default:
			close(e.release)
		}
	})

	models := []config.RouterBackendModelConfig{
		{ID: unlimitedTestModel, UpstreamID: unlimitedTestModel, ContextWindow: 128000, MaxOutputTokens: 4096, BaseURL: upstreamSrv.URL, APIKey: "sk-up"},
		{ID: paygTestModel, UpstreamID: paygTestModel, ContextWindow: 200000, MaxOutputTokens: 4096, BaseURL: upstreamSrv.URL, APIKey: "sk-up"},
	}
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Settlement.JournalRecoveryGraceSeconds = 10
		c.Quotas.AccountConcurrency = accountConcurrency
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, BaseURL: upstreamSrv.URL, APIKey: "sk-up", TimeoutSeconds: 10,
			MaxConcurrency: 16, PerModelConcurrency: 8, CacheKeySecret: "unlimited-cache-secret",
			BreakerFailureThreshold: 10, BreakerCooldownSeconds: 30, Models: models,
		}
	}, func(s *Server) { e.srv = s })
	e.h = h
	e.key = createAccountAndKey(t, store, cfg, "acct_unlimited")
	return e
}

func busyBehaviorFor(unl bool, b string) string {
	if !unl {
		return ""
	}
	return b
}

func (e *unlimitedHarness) do(model, content string, headers map[string]string) *httptest.ResponseRecorder {
	return e.doCtx(context.Background(), model, content, headers)
}

func (e *unlimitedHarness) doCtx(ctx context.Context, model, content string, headers map[string]string) *httptest.ResponseRecorder {
	body := `{"model":"` + model + `","max_tokens":64,"messages":[{"role":"user","content":"` + content + `"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+e.key)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func (e *unlimitedHarness) seenClasses(model string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.classes[model]...)
}

func TestUnlimitedTrafficClassIsGatewayOwned(t *testing.T) {
	e := newUnlimitedHarness(t, 8)
	spoof := map[string]string{trafficClassHeader: "standard"}
	if rec := e.do(unlimitedTestModel, "hi", spoof); rec.Code != http.StatusOK {
		t.Fatalf("unlimited request: %d %s", rec.Code, rec.Body.String())
	}
	if rec := e.do(paygTestModel, "hi", map[string]string{trafficClassHeader: "unlimited"}); rec.Code != http.StatusOK {
		t.Fatalf("payg request: %d %s", rec.Code, rec.Body.String())
	}
	if got := e.seenClasses(unlimitedTestModel); len(got) != 1 || got[0] != trafficClassUnlimited {
		t.Fatalf("unlimited upstream traffic class = %q, want only %q", got, trafficClassUnlimited)
	}
	if got := e.seenClasses(paygTestModel); len(got) != 1 || got[0] != "" {
		t.Fatalf("a client-supplied traffic class must never reach the upstream, got %q", got)
	}
}

func TestUnlimitedSlotsFailFastAndDoNotBlockPAYG(t *testing.T) {
	// account_concurrency 2: before this change two Unlimited agents filled
	// the account's routed pool and blocked its pay-as-you-go calls.
	e := newUnlimitedHarness(t, 2)
	results := make(chan int, unlimitedSlotsPerSeat)
	for range unlimitedSlotsPerSeat {
		go func() { results <- e.do(unlimitedTestModel, "block", nil).Code }()
	}
	for range unlimitedSlotsPerSeat {
		select {
		case <-e.started:
		case <-time.After(5 * time.Second):
			t.Fatal("unlimited requests did not reach the upstream")
		}
	}
	if n := e.srv.unlimitedSlots.inFlight("acct_unlimited"); n != unlimitedSlotsPerSeat {
		t.Fatalf("unlimited slots in flight = %d, want %d", n, unlimitedSlotsPerSeat)
	}

	rec := e.do(unlimitedTestModel, "sixth", map[string]string{waitForSlotHeader: "false"})
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "plan_slots_busy") {
		t.Fatalf("sixth unlimited request: %d %s, want 429 plan_slots_busy", rec.Code, rec.Body.String())
	}
	e.mu.Lock()
	var busyClose *routedBillingCloseRequest
	for i := range e.closed {
		if e.closed[i].SettleReason == "unlimited_slots_busy" {
			busyClose = &e.closed[i]
		}
	}
	e.mu.Unlock()
	if busyClose == nil || busyClose.PromptTokens != 0 || busyClose.CompletionTokens != 0 || busyClose.UseBound {
		t.Fatalf("refused unlimited hold must be closed at zero, got %+v", busyClose)
	}

	if rec := e.do(paygTestModel, "hi", nil); rec.Code != http.StatusOK {
		t.Fatalf("pay-as-you-go call during full Unlimited slots: %d %s", rec.Code, rec.Body.String())
	}

	close(e.release)
	for range unlimitedSlotsPerSeat {
		if code := <-results; code != http.StatusOK {
			t.Fatalf("blocked unlimited request finished with %d", code)
		}
	}
}

func TestUnlimitedAdmitLiftsFreeBoundsOnCoveredModelOnly(t *testing.T) {
	e := newUnlimitedHarness(t, 8)
	acct := "acct_free_bound_probe"
	if !e.srv.isFreeAccountBoundedForModel(acct, unlimitedTestModel) {
		t.Fatal("an account with no balance starts free-bounded")
	}
	e.srv.noteUnlimitedAdmit(acct, unlimitedTestModel, true)
	if e.srv.isFreeAccountBoundedForModel(acct, unlimitedTestModel) {
		t.Fatal("an entitled subscriber must not be free-bounded on the covered model")
	}
	if !e.srv.isFreeAccountBoundedForModel(acct, paygTestModel) {
		t.Fatal("other models keep the free bounds")
	}
	e.srv.noteUnlimitedAdmit(acct, unlimitedTestModel, false)
	if !e.srv.isFreeAccountBoundedForModel(acct, unlimitedTestModel) {
		t.Fatal("a normal admit on the covered model must clear the entitlement")
	}
	e.srv.noteUnlimitedAdmit(acct, unlimitedTestModel, true)
	base := time.Now()
	e.srv.now = func() time.Time { return base.Add(unlimitedEntitlementTTL + time.Second) }
	if !e.srv.isFreeAccountBoundedForModel(acct, unlimitedTestModel) {
		t.Fatal("the entitlement mark must expire")
	}
}

func TestUnlimitedWaiterCapFailsFast(t *testing.T) {
	var u unlimitedSlots
	ctx := context.Background()
	held := make([]func(), 0, unlimitedSlotsPerSeat)
	for i := 0; i < unlimitedSlotsPerSeat; i++ {
		r, ok := u.acquire(ctx, "a", unlimitedSlotsPerSeat, false, 0)
		if !ok {
			t.Fatalf("slot %d of %d must be acquired", i+1, unlimitedSlotsPerSeat)
		}
		held = append(held, r)
	}
	r1 := held[0]
	defer func() {
		for _, r := range held[1:] {
			r()
		}
	}()
	// Fill the 2-waiter queue.
	waitDone := make(chan bool, 2)
	for range 2 {
		go func() {
			rel, ok := u.acquire(ctx, "a", unlimitedSlotsPerSeat, true, 5*time.Second)
			if ok {
				rel()
			}
			waitDone <- ok
		}()
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		u.mu.Lock()
		w := 0
		if a := u.accounts["a"]; a != nil {
			w = a.waiters
		}
		u.mu.Unlock()
		if w == unlimitedMaxWaitersPerAccount {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	// A 3rd waiter must fail fast without sleeping up to maxWait.
	start := time.Now()
	if _, ok := u.acquire(ctx, "a", unlimitedSlotsPerSeat, true, 5*time.Second); ok {
		t.Fatal("waiter beyond unlimitedMaxWaitersPerAccount must be refused")
	}
	if time.Since(start) > 250*time.Millisecond {
		t.Fatalf("expected fast fail above waiter cap, took %v", time.Since(start))
	}
	r1()
	for range 2 {
		if !<-waitDone {
			t.Fatal("queued waiter should succeed once slot frees")
		}
	}
}

func TestUnlimitedWaiterReleasesRoutedLeaseBeforeWaiting(t *testing.T) {
	e := newUnlimitedHarness(t, 1)
	// One routed slot more than the seat's Unlimited slots: the in-flight
	// Unlimited requests hold all but one, which is left for the PAYG call.
	e.srv.routerBackend.slots = newRoutedSlotPool(unlimitedSlotsPerSeat+1, 0, 0)
	e.srv.modelSlotWait = 150 * time.Millisecond

	slotRes := make(chan int, unlimitedSlotsPerSeat)
	for range unlimitedSlotsPerSeat {
		go func() { slotRes <- e.do(unlimitedTestModel, "block", nil).Code }()
	}
	for range unlimitedSlotsPerSeat {
		select {
		case <-e.started:
		case <-time.After(5 * time.Second):
			t.Fatal("unlimited slots did not start")
		}
	}

	// Start a waiting 6th Unlimited request; while it sleeps on unlimitedSlots,
	// PAYG traffic must still succeed even with AccountConcurrency=1 and
	// MaxConcurrency=6 because releaseSlot() freed globalSem/modelSem/acctInFlight.
	waitCode := make(chan int, 1)
	go func() {
		waitCode <- e.do(unlimitedTestModel, "third-wait", nil).Code
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		e.srv.unlimitedSlots.mu.Lock()
		w := 0
		if a := e.srv.unlimitedSlots.accounts["acct_unlimited"]; a != nil {
			w = a.waiters
		}
		e.srv.unlimitedSlots.mu.Unlock()
		if w == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if rec := e.do(paygTestModel, "hi", nil); rec.Code != http.StatusOK {
		t.Fatalf("payg request blocked while unlimited waiter slept: %d %s", rec.Code, rec.Body.String())
	}
	if code := <-waitCode; code != http.StatusTooManyRequests {
		t.Fatalf("timed-out unlimited waiter code=%d, want 429", code)
	}

	close(e.release)
	for range unlimitedSlotsPerSeat {
		if code := <-slotRes; code != http.StatusOK {
			t.Fatalf("blocked unlimited slot code=%d", code)
		}
	}
}

func TestUnlimitedCapacityUnavailableNeverTripsBreakerAndPreservesRetryAfter(t *testing.T) {
	var paygHits int
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(trafficClassHeader) == trafficClassUnlimited {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"message":"Unlimited plan capacity is temporarily unavailable","type":"server_error","code":"unlimited_capacity_unavailable"}}`)
			return
		}
		paygHits++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","model":"payg","usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12},"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer upstreamSrv.Close()

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			unl := req.Model == unlimitedTestModel
			bound := int64(1000)
			if unl {
				bound = 0
			}
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: bound, UnlimitedApplied: unl,
			})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"settled": true, "charged_credits": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer coordSrv.Close()

	var srv *Server
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Settlement.JournalRecoveryGraceSeconds = 10
		c.Quotas.AccountConcurrency = 8
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, BaseURL: upstreamSrv.URL, APIKey: "sk-up", TimeoutSeconds: 10,
			MaxConcurrency: 16, PerModelConcurrency: 8, CacheKeySecret: "unlimited-cache-secret",
			BreakerFailureThreshold: 2, BreakerCooldownSeconds: 30,
			Models: []config.RouterBackendModelConfig{
				{ID: unlimitedTestModel, UpstreamID: unlimitedTestModel, ContextWindow: 128000, MaxOutputTokens: 4096, BaseURL: upstreamSrv.URL, APIKey: "sk-up"},
				{ID: paygTestModel, UpstreamID: paygTestModel, ContextWindow: 200000, MaxOutputTokens: 4096, BaseURL: upstreamSrv.URL, APIKey: "sk-up"},
			},
		}
	}, func(s *Server) { srv = s })
	key := createAccountAndKey(t, store, cfg, "acct_unl_breaker")

	for i := range 5 {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+unlimitedTestModel+`","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "unlimited_capacity_unavailable") {
			t.Fatalf("attempt %d: code=%d body=%s", i, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Retry-After"); got != "5" {
			t.Fatalf("attempt %d: Retry-After=%q, want 5", i, got)
		}
	}
	if srv.routerBackend.breakerOpen(upstreamSrv.URL, time.Now().UTC()) {
		t.Fatal("unlimited_capacity_unavailable must never trip target breaker")
	}
	paygReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+paygTestModel+`","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	paygReq.Header.Set("Authorization", "Bearer "+key)
	paygReq.Header.Set("Content-Type", "application/json")
	paygRec := httptest.NewRecorder()
	h.ServeHTTP(paygRec, paygReq)
	if paygRec.Code != http.StatusOK || paygHits != 1 {
		t.Fatalf("payg request after unlimited 503s: code=%d hits=%d body=%s", paygRec.Code, paygHits, paygRec.Body.String())
	}
}

func TestUnlimitedCoordinatorPlanSlotsBusyMaps429WithHeaders(t *testing.T) {
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"error": map[string]any{"type": "rate_limit_error", "code": "plan_slots_busy", "message": "busy"},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Quotas.AccountConcurrency = 8
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, BaseURL: "http://unused.invalid", APIKey: "sk-up", TimeoutSeconds: 10,
			MaxConcurrency: 16, PerModelConcurrency: 8, CacheKeySecret: "unlimited-cache-secret",
			Models: []config.RouterBackendModelConfig{
				{ID: unlimitedTestModel, UpstreamID: unlimitedTestModel, ContextWindow: 128000, MaxOutputTokens: 4096},
			},
		}
	})
	key := createAccountAndKey(t, store, cfg, "acct_coord_busy")
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+unlimitedTestModel+`","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "plan_slots_busy") {
		t.Fatalf("coordinator plan_slots_busy: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Retry-After") != "1" || rec.Header().Get("X-RateLimit-Limit-Requests") != "25" || rec.Header().Get("X-RateLimit-Remaining-Requests") != "0" || rec.Header().Get("X-RateLimit-Reset-Requests") == "" {
		t.Fatalf("missing expected 429 rate-limit headers: %+v", rec.Header())
	}
}

func TestUnlimitedCompositeCacheAndExemptions(t *testing.T) {
	var srv *Server
	_, _, _, _ = newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Quotas.AccountConcurrency = 8
		c.Quotas.InstantSignupConcurrency = 1
		c.Quotas.FreeAccountConcurrency = 1
		c.Limits.ModelSharedConcurrency = map[string]config.ModelSharedConcurrency{
			unlimitedTestModel: {MaxInFlight: 1},
			paygTestModel:      {MaxInFlight: 3, LongPromptTokens: 100, LongPromptMaxInFlight: 1},
		}
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, BaseURL: "http://unused.invalid", APIKey: "sk-up",
			Models: []config.RouterBackendModelConfig{
				{ID: unlimitedTestModel, UpstreamID: unlimitedTestModel},
				{ID: paygTestModel, UpstreamID: paygTestModel},
			},
		}
	}, func(s *Server) { srv = s })
	acct := "acct_inst_unlimited"
	if got := srv.concurrencyLimitForModel(acct, unlimitedTestModel); got != 1 {
		t.Fatalf("before admit: concurrencyLimit=%d, want 1", got)
	}
	// Multi-model composite keying: storing model B does not evict model A.
	srv.noteUnlimitedAdmit(acct, unlimitedTestModel, true)
	srv.noteUnlimitedAdmit(acct, paygTestModel, true)
	if !srv.unlimitedEntitledFor(acct, unlimitedTestModel) || !srv.unlimitedEntitledFor(acct, paygTestModel) {
		t.Fatal("composite entitlement keys must preserve both covered models")
	}
	srv.noteUnlimitedAdmit(acct, paygTestModel, false)
	if srv.unlimitedEntitledFor(acct, paygTestModel) || !srv.unlimitedEntitledFor(acct, unlimitedTestModel) {
		t.Fatal("clearing one model must keep other covered model entitled")
	}
	if got := srv.concurrencyLimitForModel(acct, unlimitedTestModel); got != 8 {
		t.Fatalf("entitled instant account concurrencyLimit=%d, want 8", got)
	}
	// Shared model slot bypass when entitled even while MaxInFlight=1 is occupied.
	relOccupied, err := srv.acquireModelSlotFor(context.Background(), unlimitedTestModel, "acct_other_holder", 8, false, false)
	if err != nil {
		t.Fatalf("fill shared slot: %v", err)
	}
	defer relOccupied()
	relEntitled, err := srv.acquireModelSlotFor(context.Background(), unlimitedTestModel, acct, 8, false, false)
	if err != nil {
		t.Fatalf("entitled account must bypass shared slot queue: %v", err)
	}
	relEntitled()

	// An entitled wallet session queues for a shared place, but not as a long prompt.
	srv.noteUnlimitedAdmit(acct, paygTestModel, true)
	srv.modelSlotWait = 20 * time.Millisecond
	for _, account := range []string{"acct_other_holder", acct} {
		rel, err := srv.acquireModelSlotForWithPolicy(context.Background(), paygTestModel, account, 8, 100, false, account == acct, srv.policy())
		if err != nil {
			t.Fatalf("%s long prompt: %v", account, err)
		}
		defer rel()
	}
}

func TestUnlimitedEHBPFailsClosed(t *testing.T) {
	var closed []routedBillingCloseRequest
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "hold-ehbp", AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 0, UnlimitedApplied: true,
			})
		case routedBillingClosePath:
			var req routedBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			closed = append(closed, req)
			writeJSON(w, http.StatusOK, map[string]any{"settled": true, "charged_credits": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer coordSrv.Close()

	modelCfg := config.RouterBackendModelConfig{
		ID: unlimitedTestModel, UpstreamID: unlimitedTestModel, EHBPEnabled: true, EHBPUpstreamURL: "http://unused-tee.invalid",
		ContextWindow: 128000, MaxOutputTokens: 4096,
	}
	var srv *Server
	_, _, _, _ = newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, MaxConcurrency: 16, PerModelConcurrency: 8, Models: []config.RouterBackendModelConfig{modelCfg},
		}
	}, func(s *Server) { srv = s })

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	rec := httptest.NewRecorder()
	srv.handleEHBPTEERequest(rec, req, authResult{}, usageSubject{AccountID: "acct_ehbp", KeyID: "key_ehbp"}, 256, modelCfg, "chat_completions", false, []byte("enc"), &demandTelemetryState{})
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "unlimited_capacity_unavailable") {
		t.Fatalf("EHBP unlimited_applied: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(closed) != 1 || closed[0].SettleReason != "unlimited_unsupported_on_ehbp" || closed[0].UseBound {
		t.Fatalf("EHBP refusal must close zero-bound hold, got %+v", closed)
	}
}

func TestUnlimitedMultiUpstreamIsolatesToRelayAndNeverFailsOverToNonRelay(t *testing.T) {
	var relayHits, directHits int
	var relayMode string
	relaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		relayHits++
		if relayMode == "502" {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, `{"error":{"message":"bad gateway"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c-relay","object":"chat.completion","model":"m","usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12},"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer relaySrv.Close()

	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c-direct","object":"chat.completion","model":"m","usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12},"choices":[{"index":0,"message":{"role":"assistant","content":"direct"},"finish_reason":"stop"}]}`)
	}))
	defer directSrv.Close()

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			unl := strings.Contains(req.AccountID, "unl")
			bound := int64(1000)
			if unl {
				bound = 0
			}
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: bound, UnlimitedApplied: unl,
			})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"settled": true, "charged_credits": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Quotas.AccountConcurrency = 8
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, TimeoutSeconds: 10, MaxConcurrency: 16, PerModelConcurrency: 8,
			CacheKeySecret: "unlimited-cache-secret", BreakerFailureThreshold: 1, BreakerCooldownSeconds: 30,
			Models: []config.RouterBackendModelConfig{{
				ID: unlimitedTestModel, UpstreamID: unlimitedTestModel, ContextWindow: 128000, MaxOutputTokens: 4096,
				Upstreams: []config.RouterBackendUpstreamConfig{
					{BaseURL: relaySrv.URL + "/_relay/tech", APIKey: "sk-r", UpstreamID: unlimitedTestModel},
					{BaseURL: directSrv.URL, APIKey: "sk-d", UpstreamID: unlimitedTestModel},
				},
			}},
		}
	})

	unlKey := createAccountAndKey(t, store, cfg, "acct_multi_unl")
	paygKey := createAccountAndKey(t, store, cfg, "acct_multi_payg")

	doReq := func(key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+unlimitedTestModel+`","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// 1. Relay returns 502: Unlimited fails (must NOT fail over to directSrv) and trips relay breaker.
	relayMode = "502"
	rec1 := doReq(unlKey)
	if rec1.Code != http.StatusBadGateway || directHits != 0 || relayHits != 1 {
		t.Fatalf("relay 502 on unlimited: code=%d directHits=%d relayHits=%d body=%s", rec1.Code, directHits, relayHits, rec1.Body.String())
	}

	// 2. Relay breaker is now open: Unlimited gets 503 unlimited_capacity_unavailable (NOT routed to directSrv).
	rec2 := doReq(unlKey)
	if rec2.Code != http.StatusServiceUnavailable || !strings.Contains(rec2.Body.String(), "unlimited_capacity_unavailable") || directHits != 0 {
		t.Fatalf("open relay breaker on unlimited: code=%d directHits=%d body=%s", rec2.Code, directHits, rec2.Body.String())
	}
	if rec2.Header().Get("Retry-After") != "5" {
		t.Fatalf("expected Retry-After: 5, got %q", rec2.Header().Get("Retry-After"))
	}

	// 3. PAYG traffic with relay breaker open CAN still use directSrv.
	rec3 := doReq(paygKey)
	if rec3.Code != http.StatusOK || directHits != 1 {
		t.Fatalf("payg fallback to directSrv: code=%d directHits=%d body=%s", rec3.Code, directHits, rec3.Body.String())
	}

	// 4. Multi-upstream model with ZERO relay/unlimited_eligible legs fails closed on Unlimited.
	hNoRelay, storeNoRelay, _, cfgNoRelay := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Quotas.AccountConcurrency = 8
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, TimeoutSeconds: 10, MaxConcurrency: 16, PerModelConcurrency: 8,
			CacheKeySecret: "unlimited-cache-secret",
			Models: []config.RouterBackendModelConfig{{
				ID: unlimitedTestModel, UpstreamID: unlimitedTestModel, ContextWindow: 128000, MaxOutputTokens: 4096,
				Upstreams: []config.RouterBackendUpstreamConfig{
					{BaseURL: directSrv.URL + "/a", APIKey: "sk-1", UpstreamID: unlimitedTestModel},
					{BaseURL: directSrv.URL + "/b", APIKey: "sk-2", UpstreamID: unlimitedTestModel},
				},
			}},
		}
	})
	noRelayKey := createAccountAndKey(t, storeNoRelay, cfgNoRelay, "acct_multi_unl")
	req4 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+unlimitedTestModel+`","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req4.Header.Set("Authorization", "Bearer "+noRelayKey)
	req4.Header.Set("Content-Type", "application/json")
	rec4 := httptest.NewRecorder()
	hNoRelay.ServeHTTP(rec4, req4)
	if rec4.Code != http.StatusServiceUnavailable || !strings.Contains(rec4.Body.String(), "unlimited_capacity_unavailable") || directHits != 1 {
		t.Fatalf("no-relay multi-upstream must fail closed: code=%d directHits=%d body=%s", rec4.Code, directHits, rec4.Body.String())
	}

	// 5. X-Malibu-Trust: zdr narrowing a [relay(zdr:false), direct(zdr:true)] model to 1 leg
	// must NOT bypass unlimitedTargetsFor via the single-upstream fallback.
	hZDR, storeZDR, _, cfgZDR := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Quotas.AccountConcurrency = 8
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, TimeoutSeconds: 10, MaxConcurrency: 16, PerModelConcurrency: 8,
			CacheKeySecret: "unlimited-cache-secret",
			Models: []config.RouterBackendModelConfig{{
				ID: unlimitedTestModel, UpstreamID: unlimitedTestModel, ContextWindow: 128000, MaxOutputTokens: 4096,
				Upstreams: []config.RouterBackendUpstreamConfig{
					{BaseURL: relaySrv.URL + "/_relay/tech", APIKey: "sk-r", UpstreamID: unlimitedTestModel, ZDR: false},
					{BaseURL: directSrv.URL + "/zdr", APIKey: "sk-d", UpstreamID: unlimitedTestModel, ZDR: true},
				},
			}},
		}
	})
	zdrUnlKey := createAccountAndKey(t, storeZDR, cfgZDR, "acct_multi_unl")
	req5 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+unlimitedTestModel+`","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req5.Header.Set("Authorization", "Bearer "+zdrUnlKey)
	req5.Header.Set("Content-Type", "application/json")
	req5.Header.Set("X-Malibu-Trust", "zdr")
	rec5 := httptest.NewRecorder()
	hZDR.ServeHTTP(rec5, req5)
	if rec5.Code != http.StatusServiceUnavailable || !strings.Contains(rec5.Body.String(), "unlimited_capacity_unavailable") || directHits != 1 {
		t.Fatalf("zdr-narrowed multi-upstream must fail closed: code=%d directHits=%d body=%s", rec5.Code, directHits, rec5.Body.String())
	}
}

func TestUnlimitedColdCacheConcurrentAndNegativeCache(t *testing.T) {
	var admitCallsPayg int
	var releaseBlock = make(chan struct{})
	started := make(chan struct{}, 4)
	t.Cleanup(func() {
		select {
		case <-releaseBlock:
		default:
			close(releaseBlock)
		}
	})

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.AccountID == "acct_payg_neg" {
				admitCallsPayg++
				writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
					HoldID: "h-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
					Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 1000, UnlimitedApplied: false,
				})
				return
			}
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "h-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 0, UnlimitedApplied: req.Model == unlimitedTestModel,
			})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"settled": true, "charged_credits": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer coordSrv.Close()

	// Hold-capable mock upstream for blocking one slot cleanly.
	blockingUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if len(body.Messages) > 0 && body.Messages[0].Content == "block" {
			started <- struct{}{}
			<-releaseBlock
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","model":"m","usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12},"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer blockingUp.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Quotas.AccountConcurrency = 1
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, BaseURL: blockingUp.URL, APIKey: "sk-up", TimeoutSeconds: 10,
			MaxConcurrency: 16, PerModelConcurrency: 8, CacheKeySecret: "unlimited-cache-secret",
			Models: []config.RouterBackendModelConfig{
				{ID: unlimitedTestModel, UpstreamID: unlimitedTestModel, ContextWindow: 128000, MaxOutputTokens: 4096},
				{ID: paygTestModel, UpstreamID: paygTestModel, ContextWindow: 200000, MaxOutputTokens: 4096},
			},
		}
	})
	unlKey := createAccountAndKey(t, store, cfg, "acct_unl_cold")
	paygKey := createAccountAndKey(t, store, cfg, "acct_payg_neg")

	// 1. Even with PAYG occupying the single AccountConcurrency slot and cold cache,
	// Unlimited subscriber penetrates via pre-admit probe and succeeds.
	paygHeld := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+paygTestModel+`","max_tokens":16,"messages":[{"role":"user","content":"block"}]}`))
		req.Header.Set("Authorization", "Bearer "+unlKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		paygHeld <- rec.Code
	}()
	<-started
	reqUnl := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+unlimitedTestModel+`","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	reqUnl.Header.Set("Authorization", "Bearer "+unlKey)
	reqUnl.Header.Set("Content-Type", "application/json")
	recUnl := httptest.NewRecorder()
	h.ServeHTTP(recUnl, reqUnl)
	if recUnl.Code != http.StatusOK {
		t.Fatalf("cold-cache unlimited while PAYG full: code=%d body=%s", recUnl.Code, recUnl.Body.String())
	}

	// 2. Non-Unlimited account hitting AccountConcurrency=1 probes at most once, records
	// negative cache, and fails fast on subsequent requests without calling admit again.
	negHeld := make(chan int, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+paygTestModel+`","max_tokens":16,"messages":[{"role":"user","content":"block"}]}`))
		req.Header.Set("Authorization", "Bearer "+paygKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		negHeld <- rec.Code
	}()
	<-started
	for i := range 3 {
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+unlimitedTestModel+`","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer "+paygKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "account_concurrency_exceeded") {
			t.Fatalf("non-unlimited burst %d: code=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	// 1 for held payg + 1 probe on first miss; bursts 2 & 3 skipped admit.
	if admitCallsPayg != 2 {
		t.Fatalf("negative cache should limit extra admits to 1 probe (total 2), got %d", admitCallsPayg)
	}

	close(releaseBlock)
	if code := <-paygHeld; code != http.StatusOK {
		t.Fatalf("held payg code=%d", code)
	}
	if code := <-negHeld; code != http.StatusOK {
		t.Fatalf("held neg code=%d", code)
	}
}

func TestUnlimitedAnthropicMessagesOverloadedError(t *testing.T) {
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"message":"Unlimited plan capacity is temporarily unavailable","type":"server_error","code":"unlimited_capacity_unavailable"}}`)
	}))
	defer upstreamSrv.Close()

	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "h-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 0, UnlimitedApplied: true,
			})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"settled": true, "charged_credits": 0})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer coordSrv.Close()

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Features.AnthropicMessagesEnabled = true
		c.Quotas.AccountConcurrency = 8
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, BaseURL: upstreamSrv.URL, APIKey: "sk-up", TimeoutSeconds: 10,
			MaxConcurrency: 16, PerModelConcurrency: 8, CacheKeySecret: "unlimited-cache-secret",
			Models: []config.RouterBackendModelConfig{
				{ID: unlimitedTestModel, UpstreamID: unlimitedTestModel, ContextWindow: 128000, MaxOutputTokens: 4096},
			},
		}
	})
	key := createAccountAndKey(t, store, cfg, "acct_anth_unl")
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"`+unlimitedTestModel+`","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Anthropic-Version", "2023-06-01")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"type":"overloaded_error"`) || !strings.Contains(rec.Body.String(), `"unlimited_capacity_unavailable"`) {
		t.Fatalf("/v1/messages 503 unlimited_capacity_unavailable: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Retry-After") != "5" {
		t.Fatalf("expected Retry-After: 5 on /v1/messages, got %q", rec.Header().Get("Retry-After"))
	}
}

func TestUnlimitedSlotsHonourLimitAndWakeWaiters(t *testing.T) {
	var u unlimitedSlots
	ctx := context.Background()
	r1, ok := u.acquire(ctx, "one", 1, false, 0)
	if !ok {
		t.Fatal("first slot of a 1-agent account must be free")
	}
	if _, ok := u.acquire(ctx, "one", 1, false, 0); ok {
		t.Fatal("a 1-agent account has one slot")
	}
	if unlimitedSlotLimit(0) != 5 || unlimitedSlotLimit(1) != 5 || unlimitedSlotLimit(2) != 10 || unlimitedSlotLimit(5) != 25 || unlimitedSlotLimit(9) != 25 {
		t.Fatal("unlimitedSlotLimit must map seats*5 and clamp to 25")
	}
	got := make(chan bool, 1)
	go func() {
		rel, ok := u.acquire(ctx, "one", 1, true, 5*time.Second)
		if ok {
			rel()
		}
		got <- ok
	}()
	time.Sleep(20 * time.Millisecond)
	r1()
	if !<-got {
		t.Fatal("a waiter must take the freed slot")
	}
	if n := u.inFlight("one"); n != 0 {
		t.Fatalf("in flight after release = %d", n)
	}
}

// A 1-seat account runs 5 concurrent Unlimited streams; the 6th gets 429
// plan_slots_busy with X-RateLimit-Limit-Requests: 5.
func TestUnlimitedOneSeatAdmitGetsFiveSlots(t *testing.T) {
	e := newUnlimitedHarness(t, 4)
	e.mu.Lock()
	e.agents = 1
	e.mu.Unlock()
	first := make(chan int, unlimitedSlotsPerSeat)
	for i := 0; i < unlimitedSlotsPerSeat; i++ {
		go func() { first <- e.do(unlimitedTestModel, "block", nil).Code }()
		select {
		case <-e.started:
		case <-time.After(5 * time.Second):
			t.Fatalf("request %d did not reach the upstream", i+1)
		}
	}
	if n := e.srv.unlimitedSlots.inFlight("acct_unlimited"); n != 5 {
		t.Fatalf("unlimited slots in flight on 1 seat = %d, want 5", n)
	}
	rec := e.do(unlimitedTestModel, "sixth", map[string]string{waitForSlotHeader: "false"})
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "plan_slots_busy") ||
		rec.Header().Get("X-RateLimit-Limit-Requests") != "5" || rec.Header().Get("X-RateLimit-Remaining-Requests") != "0" {
		t.Fatalf("sixth request on 1 seat: %d %s %v", rec.Code, rec.Body.String(), rec.Header())
	}
	close(e.release)
	for i := 0; i < unlimitedSlotsPerSeat; i++ {
		if code := <-first; code != http.StatusOK {
			t.Fatalf("in-flight request: %d", code)
		}
	}
}

func TestUnlimitedSlowLanePacedRequestWaitsThenRuns(t *testing.T) {
	e := newUnlimitedHarness(t, 2)
	e.mu.Lock()
	e.paced, e.paceMs = 2, 30
	e.mu.Unlock()
	start := time.Now()
	rec := e.do(unlimitedTestModel, "hi", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("paced request must run after the wait: %d %s", rec.Code, rec.Body.String())
	}
	if waited := time.Since(start); waited < 60*time.Millisecond {
		t.Fatalf("waited %s, want at least two 30ms paces", waited)
	}
	e.mu.Lock()
	admits := e.admits
	e.mu.Unlock()
	if admits != 3 {
		t.Fatalf("admits = %d, want 2 paced + 1 admitted", admits)
	}
}

func TestUnlimitedSlowLaneTooLongOrOptOutReturns429(t *testing.T) {
	old := unlimitedPaceMaxWait
	unlimitedPaceMaxWait = 50 * time.Millisecond
	t.Cleanup(func() { unlimitedPaceMaxWait = old })
	e := newUnlimitedHarness(t, 2)
	e.mu.Lock()
	e.paced, e.paceMs = 10, 90_500
	e.mu.Unlock()
	rec := e.do(unlimitedTestModel, "hi", nil)
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "plan_slow_lane_paced") ||
		rec.Header().Get("Retry-After") != "60" || rec.Header().Get(shouldRetryHeader) != "true" {
		t.Fatalf("over the max wait: %d %s %v", rec.Code, rec.Body.String(), rec.Header())
	}
	e.mu.Lock()
	e.paceMs = 10
	e.mu.Unlock()
	rec = e.do(unlimitedTestModel, "hi", map[string]string{waitForSlotHeader: "false"})
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("X-Wait-For-Slot: false must not wait: %d %v", rec.Code, rec.Header())
	}
	// Pay-as-you-go models are never paced.
	if rec := e.do(paygTestModel, "hi", nil); rec.Code != http.StatusOK {
		t.Fatalf("PAYG during slow lane: %d %s", rec.Code, rec.Body.String())
	}
}

func TestUnlimitedPaceWaitersAreBounded(t *testing.T) {
	var u unlimitedSlots
	var tickets []*unlimitedPaceTicket
	for i := 0; i < unlimitedMaxPaceWaitersPerAccount; i++ {
		ticket, ok := u.enterPaceWait("a")
		if !ok {
			t.Fatalf("pace waiter %d refused", i)
		}
		tickets = append(tickets, ticket)
	}
	if _, ok := u.enterPaceWait("a"); ok {
		t.Fatal("pace waiters past the cap must be refused")
	}
	if ticket, ok := u.enterPaceWait("b"); !ok {
		t.Fatal("another account has its own pace waiters")
	} else {
		ticket.leave()
	}
	tickets[0].leave()
	tickets[0].leave() // idempotent
	if ticket, ok := u.enterPaceWait("a"); !ok {
		t.Fatal("a freed pace waiter place must be reusable")
	} else {
		ticket.leave()
	}
	for _, ticket := range tickets[1:] {
		ticket.leave()
	}
}

func TestUnlimitedSlowLanePlanRevokedDuringPaceFails402WithoutLeak(t *testing.T) {
	old := unlimitedPaceMaxWait
	unlimitedPaceMaxWait = 200 * time.Millisecond
	t.Cleanup(func() { unlimitedPaceMaxWait = old })
	e := newUnlimitedHarness(t, 2)
	e.mu.Lock()
	e.paced, e.paceMs, e.revokedAfterPace = 1, 10, true
	e.mu.Unlock()
	rec := e.do(unlimitedTestModel, "hi", nil)
	if rec.Code != http.StatusPaymentRequired || !strings.Contains(rec.Body.String(), "insufficient_balance") {
		t.Fatalf("revoked/expired mid-pace: expected 402 insufficient_balance, got %d %s", rec.Code, rec.Body.String())
	}
	e.mu.Lock()
	admits := e.admits
	e.mu.Unlock()
	if admits < 2 {
		t.Fatalf("admits = %d, want at least 2 (paced + revoked post-wait admit)", admits)
	}
	e.srv.unlimitedSlots.mu.Lock()
	leaked := len(e.srv.unlimitedSlots.accounts)
	e.srv.unlimitedSlots.mu.Unlock()
	if leaked != 0 {
		t.Fatalf("leaked unlimited slot entries: %d", leaked)
	}
}

func TestUnlimitedSlowLaneClientDisconnectDuringPaceReturnsSilentlyWithout429OrLeak(t *testing.T) {
	e := newUnlimitedHarness(t, 2)
	e.mu.Lock()
	e.paced, e.paceMs = 2, 5_000
	e.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- e.doCtx(ctx, unlimitedTestModel, "hi", nil)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		e.srv.unlimitedSlots.mu.Lock()
		a := e.srv.unlimitedSlots.accounts["acct_unlimited"]
		pacing := a != nil && a.pacing == 1
		e.srv.unlimitedSlots.mu.Unlock()
		if pacing {
			break
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	var rec *httptest.ResponseRecorder
	select {
	case rec = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("paced request did not abort on client disconnect")
	}
	if rec.Flushed || rec.Body.Len() != 0 {
		t.Fatalf("disconnect during slow lane must not write HTTP response (no 429): code=%d body=%q", rec.Code, rec.Body.String())
	}
	e.srv.unlimitedSlots.mu.Lock()
	leaked := len(e.srv.unlimitedSlots.accounts)
	e.srv.unlimitedSlots.mu.Unlock()
	if leaked != 0 {
		t.Fatalf("leaked unlimited slot entries after disconnect: %d", leaked)
	}
}

func TestUnlimitedSlowLaneDisconnectSilentAcrossMessagesAndResponses(t *testing.T) {
	for _, tc := range []struct {
		name string
		path string
		body string
	}{
		{
			name: "messages",
			path: "/v1/messages",
			body: `{"model":"` + unlimitedTestModel + `","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`,
		},
		{
			name: "responses",
			path: "/v1/responses",
			body: `{"model":"` + unlimitedTestModel + `","max_output_tokens":64,"input":"hi"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newUnlimitedHarness(t, 2)
			e.mu.Lock()
			e.paced, e.paceMs = 2, 5_000
			e.mu.Unlock()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body)).WithContext(ctx)
				req.Header.Set("Authorization", "Bearer "+e.key)
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				e.h.ServeHTTP(rec, req)
				done <- rec
			}()
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				e.srv.unlimitedSlots.mu.Lock()
				a := e.srv.unlimitedSlots.accounts["acct_unlimited"]
				pacing := a != nil && a.pacing == 1
				e.srv.unlimitedSlots.mu.Unlock()
				if pacing {
					break
				}
				time.Sleep(time.Millisecond)
			}
			cancel()
			var rec *httptest.ResponseRecorder
			select {
			case rec = <-done:
			case <-time.After(2 * time.Second):
				t.Fatalf("%s: paced request did not abort on disconnect", tc.name)
			}
			if rec.Flushed || rec.Body.Len() != 0 {
				t.Fatalf("%s: disconnect during slow lane must not synthesize error response: code=%d body=%q", tc.name, rec.Code, rec.Body.String())
			}
			e.srv.unlimitedSlots.mu.Lock()
			leaked := len(e.srv.unlimitedSlots.accounts)
			e.srv.unlimitedSlots.mu.Unlock()
			if leaked != 0 {
				t.Fatalf("%s: leaked unlimited slot entries after disconnect: %d", tc.name, leaked)
			}
		})
	}
}

func TestUnlimitedSlowLaneMultiModelFallbackSkipsPaceWait(t *testing.T) {
	e := newUnlimitedHarness(t, 4)
	e.mu.Lock()
	e.paced, e.paceMs = 1, 5_000
	e.mu.Unlock()
	body := `{"models":["` + unlimitedTestModel + `","` + paygTestModel + `"],"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+e.key)
	req.Header.Set("Content-Type", "application/json")
	start := time.Now()
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), paygTestModel) {
		t.Fatalf("models fallback must skip pace wait and run fallback model: code=%d body=%s", rec.Code, rec.Body.String())
	}
	if waited := time.Since(start); waited >= 500*time.Millisecond {
		t.Fatalf("non-final fallback candidate waited %s in slow lane instead of falling back immediately", waited)
	}
}

func TestUnlimitedNeverFailsOverToWSOnUpstreamFailure(t *testing.T) {
	var coordChatHits int
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/poolz":
			writeJSON(w, http.StatusOK, map[string]any{"pool": []any{map[string]any{"id": "p1"}}})
		case routedBillingAdmitPath:
			var req routedBillingAdmitRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			writeJSON(w, http.StatusOK, routedBillingAdmitResponse{
				HoldID: "hold-" + req.RequestID, AccountID: req.AccountID, RequestID: req.RequestID,
				Model: req.Model, Funding: "prepaid", Day: req.Day, BoundCredits: 0, UnlimitedApplied: true, UnlimitedAgents: 1,
			})
		case routedBillingClosePath:
			writeJSON(w, http.StatusOK, map[string]any{"settled": true, "charged_credits": 0})
		case "/v1/chat/completions":
			coordChatHits++
			writeJSON(w, http.StatusOK, map[string]any{"id": "ws-1", "choices": []any{map[string]any{"message": map[string]any{"content": "from-ws"}}}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(coordSrv.Close)
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	t.Cleanup(upstreamSrv.Close)

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = coordSrv.URL
		c.Coordinator.OperatorURL = coordSrv.URL
		c.Coordinator.ServiceToken = "svc-tok"
		c.Settlement.JournalRecoveryGraceSeconds = 10
		c.RouterBackend = config.RouterBackendConfig{
			Enabled: true, BaseURL: upstreamSrv.URL, APIKey: "sk-up", TimeoutSeconds: 10,
			MaxConcurrency: 16, PerModelConcurrency: 8, CacheKeySecret: "unlimited-cache-secret",
			BreakerFailureThreshold: 10, BreakerCooldownSeconds: 30,
			Models: []config.RouterBackendModelConfig{{
				ID: unlimitedTestModel, UpstreamID: unlimitedTestModel,
				ContextWindow: 128000, MaxOutputTokens: 4096,
				BaseURL: upstreamSrv.URL, APIKey: "sk-up", AllowSpillover: true,
			}},
		}
	})
	key := createAccountAndKey(t, store, cfg, "acct_unl_ws")
	for i := 0; i <= 11; i++ {
		body := `{"model":"` + unlimitedTestModel + `","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK || coordChatHits != 0 {
			t.Fatalf("attempt %d: UnlimitedApplied must never fail over to paid WS pool (even once allBroken trips): status=%d wsHits=%d body=%s", i+1, rec.Code, coordChatHits, rec.Body.String())
		}
	}
}

// unlimitedEndpointBodies are the three buyer inference surfaces Unlimited
// covers; /v1/messages and /v1/responses translate into the chat path.
var unlimitedEndpointBodies = []struct {
	name string
	path string
	body func(model, content string) string
}{
	{"chat_completions", "/v1/chat/completions", func(model, content string) string {
		return `{"model":"` + model + `","max_tokens":64,"messages":[{"role":"user","content":"` + content + `"}]}`
	}},
	{"messages", "/v1/messages", func(model, content string) string {
		return `{"model":"` + model + `","max_tokens":64,"messages":[{"role":"user","content":"` + content + `"}]}`
	}},
	{"responses", "/v1/responses", func(model, content string) string {
		return `{"model":"` + model + `","max_output_tokens":64,"input":"` + content + `"}`
	}},
}

func (e *unlimitedHarness) doPath(path, body string, headers map[string]string) *httptest.ResponseRecorder {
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

// TestUnlimitedCoversChatMessagesAndResponsesAlike proves /v1/responses (and
// /v1/messages) get the same Unlimited admission as /v1/chat/completions:
// the gateway-owned traffic class upstream, the per-account slot pool of
// 5 slots per agent, and the slow-lane pace wait.
func TestUnlimitedCoversChatMessagesAndResponsesAlike(t *testing.T) {
	for _, ep := range unlimitedEndpointBodies {
		t.Run(ep.name+"/traffic_class_and_pace", func(t *testing.T) {
			e := newUnlimitedHarness(t, 4)
			e.mu.Lock()
			e.paced, e.paceMs = 2, 20
			e.mu.Unlock()
			start := time.Now()
			rec := e.doPath(ep.path, ep.body(unlimitedTestModel, "hi"), nil)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s paced request must run after the wait: %d %s", ep.path, rec.Code, rec.Body.String())
			}
			if waited := time.Since(start); waited < 40*time.Millisecond {
				t.Fatalf("%s waited %s, want at least two 20ms paces", ep.path, waited)
			}
			e.mu.Lock()
			admits := e.admits
			e.mu.Unlock()
			if admits != 3 {
				t.Fatalf("%s admits = %d, want 2 paced + 1 admitted", ep.path, admits)
			}
			if got := e.seenClasses(unlimitedTestModel); len(got) != 1 || got[0] != trafficClassUnlimited {
				t.Fatalf("%s upstream traffic class = %v, want [%s]", ep.path, got, trafficClassUnlimited)
			}
			// Pay-as-you-go traffic on the same endpoint is never marked.
			if rec := e.doPath(ep.path, ep.body(paygTestModel, "hi"), nil); rec.Code != http.StatusOK {
				t.Fatalf("%s PAYG: %d %s", ep.path, rec.Code, rec.Body.String())
			}
			if got := e.seenClasses(paygTestModel); len(got) != 1 || got[0] != "" {
				t.Fatalf("%s PAYG traffic class = %v, want none", ep.path, got)
			}
			e.srv.unlimitedSlots.mu.Lock()
			leaked := len(e.srv.unlimitedSlots.accounts)
			e.srv.unlimitedSlots.mu.Unlock()
			if leaked != 0 {
				t.Fatalf("%s leaked unlimited slot entries: %d", ep.path, leaked)
			}
		})
		t.Run(ep.name+"/slot_pool", func(t *testing.T) {
			e := newUnlimitedHarness(t, 4)
			e.mu.Lock()
			e.agents = 1
			e.mu.Unlock()
			first := make(chan int, unlimitedSlotsPerSeat)
			for i := 0; i < unlimitedSlotsPerSeat; i++ {
				go func() { first <- e.doPath(ep.path, ep.body(unlimitedTestModel, "block"), nil).Code }()
				select {
				case <-e.started:
				case <-time.After(5 * time.Second):
					t.Fatalf("%s request %d did not reach the upstream", ep.path, i+1)
				}
			}
			rec := e.doPath(ep.path, ep.body(unlimitedTestModel, "sixth"), map[string]string{waitForSlotHeader: "false"})
			if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "plan_slots_busy") {
				t.Fatalf("%s sixth request on 1 agent (5 slots): %d %s", ep.path, rec.Code, rec.Body.String())
			}
			close(e.release)
			for i := 0; i < unlimitedSlotsPerSeat; i++ {
				if code := <-first; code != http.StatusOK {
					t.Fatalf("%s in-flight request: %d", ep.path, code)
				}
			}
		})
	}
}

func TestUnlimitedFiveSeatSlotCeiling(t *testing.T) {
	if got := unlimitedSlotLimit(5); got != 25 {
		t.Fatalf("unlimitedSlotLimit(5) = %d, want 25", got)
	}
	if got := unlimitedSlotLimit(6); got != 25 {
		t.Fatalf("unlimitedSlotLimit(6) = %d, want clamped 25", got)
	}
	var u unlimitedSlots
	ctx := context.Background()
	var releases []func()
	for i := 0; i < 25; i++ {
		rel, rem, ok := u.acquireWithRemaining(ctx, "acct_five", unlimitedSlotLimit(5), false, 0)
		if !ok {
			t.Fatalf("slot %d of 25 denied", i+1)
		}
		if rem != 24-i {
			t.Fatalf("slot %d remaining = %d, want %d", i+1, rem, 24-i)
		}
		releases = append(releases, rel)
	}
	if _, _, ok := u.acquireWithRemaining(ctx, "acct_five", unlimitedSlotLimit(6), false, 0); ok {
		t.Fatal("26th concurrent slot must be denied even when agents=6")
	}
	for _, rel := range releases {
		rel()
	}
	if got := u.inFlight("acct_five"); got != 0 {
		t.Fatalf("inFlight after release = %d, want 0", got)
	}
}

// The pre-admit probe bound stays at 10 per account, apart from the larger
// Unlimited slot pool, so accounts past their routed cap gain no extra probes.
func TestUnlimitedPreAdmitProbeBoundIsSeparateFromSlotPool(t *testing.T) {
	if unlimitedMaxPreAdmitProbesPerAccount != 10 || unlimitedSlotsPerAccount != 25 {
		t.Fatalf("probe bound = %d, slot pool = %d; want 10 and 25", unlimitedMaxPreAdmitProbesPerAccount, unlimitedSlotsPerAccount)
	}
	var u unlimitedSlots
	var releases []func()
	for i := 0; i < unlimitedMaxPreAdmitProbesPerAccount; i++ {
		rel, ok := u.tryAcquirePreAdmitProbe("acct_probe")
		if !ok {
			t.Fatalf("probe %d denied", i+1)
		}
		releases = append(releases, rel)
	}
	if _, ok := u.tryAcquirePreAdmitProbe("acct_probe"); ok {
		t.Fatal("probe past unlimitedMaxPreAdmitProbesPerAccount must be denied")
	}
	for _, rel := range releases {
		rel()
	}
	u.mu.Lock()
	left := len(u.accounts)
	u.mu.Unlock()
	if left != 0 {
		t.Fatalf("leaked probe entries: %d", left)
	}
}

// The coordinator refuses an Unlimited admit at 2 x slots open holds
// (billing.UnlimitedSlotsPerSeat, kept equal to unlimitedSlotsPerSeat), so a
// full slot pool plus its bounded waiters must fit under that ceiling at every
// seat count, or the gateway would see plan_slots_busy below its own limit.
func TestUnlimitedSlotsAndWaitersFitCoordinatorCeiling(t *testing.T) {
	for agents := 1; agents*unlimitedSlotsPerSeat <= unlimitedSlotsPerAccount; agents++ {
		slots := unlimitedSlotLimit(agents)
		if slots+unlimitedMaxWaitersPerAccount > 2*agents*unlimitedSlotsPerSeat {
			t.Fatalf("agents=%d: %d slots + %d waiters exceed coordinator ceiling %d", agents, slots, unlimitedMaxWaitersPerAccount, 2*agents*unlimitedSlotsPerSeat)
		}
	}
}

// router_backend.unlimited_max_inflight caps Unlimited requests in flight on
// the gateway across accounts: past it a request is closed at zero and gets
// 503 unlimited_capacity_unavailable, and pay-as-you-go traffic still runs.
func TestUnlimitedGatewayInflightCap(t *testing.T) {
	e := newUnlimitedHarness(t, 4)
	e.srv.cfg.RouterBackend.UnlimitedMaxInflight = 1
	done := make(chan int, 1)
	go func() { done <- e.do(unlimitedTestModel, "block", nil).Code }()
	select {
	case <-e.started:
	case <-time.After(5 * time.Second):
		t.Fatal("first unlimited request did not reach the upstream")
	}
	rec := e.do(unlimitedTestModel, "second", nil)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "unlimited_capacity_unavailable") || rec.Header().Get("Retry-After") != "5" {
		t.Fatalf("over gateway Unlimited cap: %d %s %v", rec.Code, rec.Body.String(), rec.Header())
	}
	e.mu.Lock()
	var capClose *routedBillingCloseRequest
	for i := range e.closed {
		if e.closed[i].SettleReason == "unlimited_capacity_unavailable" {
			capClose = &e.closed[i]
		}
	}
	e.mu.Unlock()
	if capClose == nil || capClose.PromptTokens != 0 || capClose.CompletionTokens != 0 {
		t.Fatalf("capped hold must be closed at zero, got %+v", capClose)
	}
	if rec := e.do(paygTestModel, "hi", nil); rec.Code != http.StatusOK {
		t.Fatalf("PAYG under Unlimited cap: %d %s", rec.Code, rec.Body.String())
	}
	close(e.release)
	if code := <-done; code != http.StatusOK {
		t.Fatalf("in-flight unlimited request: %d", code)
	}
	e.srv.unlimitedSlots.mu.Lock()
	n := e.srv.unlimitedSlots.inflight
	e.srv.unlimitedSlots.mu.Unlock()
	if n != 0 {
		t.Fatalf("gateway Unlimited inflight after release = %d", n)
	}
	if rec := e.do(unlimitedTestModel, "after", nil); rec.Code != http.StatusOK {
		t.Fatalf("unlimited after release: %d %s", rec.Code, rec.Body.String())
	}
}
