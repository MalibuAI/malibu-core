package router

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

const (
	slotModel  = "zai-org/glm-5.3-flash-uncensored"
	slotAnswer = `{"id":"c","object":"chat.completion","usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4},"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`
)

// slotHarness has a coordinator that reports each chat request on started and
// answers it after one receive from finish. Streams get headers and a first
// chunk at once, and end after that receive.
type slotHarness struct {
	t       *testing.T
	s       *Server
	h       http.Handler
	store   *reservationCaptureStore
	cfg     config.Config
	started chan string
	finish  chan struct{}
}

func newSlotHarness(t *testing.T, maxInFlight int, wait time.Duration) *slotHarness {
	t.Helper()
	sh := &slotHarness{t: t, started: make(chan string, 64), finish: make(chan struct{})}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v1/chat/completions" {
			return responseWithBody(http.StatusNotFound, nil, `{}`), nil
		}
		body, _ := io.ReadAll(r.Body)
		sh.started <- r.Header.Get("X-MacProvider-Account")
		if strings.Contains(string(body), `"stream":true`) {
			pr, pw := io.Pipe()
			go func() {
				_, _ = io.WriteString(pw, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":null}]}\n\n")
				<-sh.finish
				_, _ = io.WriteString(pw, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":1,\"total_tokens\":4}}\n\ndata: [DONE]\n\n")
				_ = pw.Close()
			}()
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: pr}, nil
		}
		select {
		case <-sh.finish:
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, slotAnswer), nil
		case <-r.Context().Done():
			return nil, r.Context().Err()
		}
	})}
	_, sqliteStore, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
		cfg.Quotas.AccountDailyTokens = 10_000_000
		cfg.Quotas.DemoDailyTokensPerIP = 100_000
		cfg.Quotas.AccountConcurrency = 8
		cfg.Quotas.FreeAccountConcurrency = 0
		cfg.Features.ResponsesAPIEnabled = true
		cfg.Features.AnthropicMessagesEnabled = true
		if maxInFlight > 0 {
			cfg.Limits.ModelSharedConcurrency = map[string]config.ModelSharedConcurrency{
				slotModel: {MaxInFlight: maxInFlight, ExemptAccountIDs: []string{"acct_listed"}},
			}
		}
	})
	sh.cfg = cfg
	sh.store = &reservationCaptureStore{Store: sqliteStore}
	sh.s = New(cfg, sh.store, fakeOAuth{}, WithNow(fixedNow), WithHTTPClient(client))
	sh.s.modelSlotWait = wait
	sh.h = sh.s.Handler()
	return sh
}

func (sh *slotHarness) key(account string) string {
	return createAccountAndKey(sh.t, sh.store.Store, sh.cfg, account)
}

func (sh *slotHarness) send(ctx context.Context, path, key, body string, headers map[string]string) <-chan *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body)).WithContext(ctx)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	req.Header.Set("Content-Type", "application/json")
	for name, value := range distinctRequestID(headers) {
		req.Header.Set(name, value)
	}
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		resp := httptest.NewRecorder()
		sh.h.ServeHTTP(resp, req)
		done <- resp
	}()
	return done
}

func (sh *slotHarness) chat(key, model string) <-chan *httptest.ResponseRecorder {
	return sh.send(context.Background(), "/v1/chat/completions", key, slotChatBody(model, false), nil)
}

func slotChatBody(model string, stream bool) string {
	return fmt.Sprintf(`{"model":%q,"max_tokens":8,"stream":%t,"messages":[{"role":"user","content":"hi"}]}`, model, stream)
}

func slotRecv[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(20 * time.Second):
		t.Fatalf("timed out: %s", what)
		panic("unreachable")
	}
}

func (sh *slotHarness) waitStarted(n int) {
	sh.t.Helper()
	for range n {
		slotRecv(sh.t, sh.started, "request did not reach the coordinator")
	}
}

func (sh *slotHarness) finishOK(responses ...<-chan *httptest.ResponseRecorder) {
	sh.t.Helper()
	for range responses {
		select {
		case sh.finish <- struct{}{}:
		case <-time.After(20 * time.Second):
			sh.t.Fatal("no request to finish")
		}
	}
	for _, done := range responses {
		if resp := slotRecv(sh.t, done, "response"); resp.Code != http.StatusOK {
			sh.t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
		}
	}
}

// waitFree waits until every place is released.
func (sh *slotHarness) waitFree() {
	sh.t.Helper()
	slots := sh.s.modelSlots[config.NormalizeModelKey(slotModel)]
	for deadline := time.Now().Add(20 * time.Second); slots.activeCount() != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			sh.t.Fatalf("%d places leaked", slots.activeCount())
		}
	}
}

func (sh *slotHarness) reservations() int {
	sh.store.mu.Lock()
	defer sh.store.mu.Unlock()
	return len(sh.store.requested)
}

func TestModelSlotsKeepListedAccountServed(t *testing.T) {
	sh := newSlotHarness(t, 2, 50*time.Millisecond)
	listed, a, b := sh.key("acct_listed"), sh.key("acct_a"), sh.key("acct_b")

	var others []<-chan *httptest.ResponseRecorder
	for i := range 10 {
		others = append(others, sh.chat([]string{a, b}[i%2], slotModel))
	}
	sh.waitStarted(2)
	var running []<-chan *httptest.ResponseRecorder
	for range 4 {
		running = append(running, sh.chat(listed, slotModel))
	}
	// The other eight have nowhere to go: every further start is the listed account.
	for range 4 {
		if got := slotRecv(t, sh.started, "listed account blocked"); got != "acct_listed" {
			t.Fatalf("account %q took a reserved slot", got)
		}
	}
	refused := 0
	for _, done := range others {
		select {
		case resp := <-done:
			assertGatewayCapacityShed(t, resp.Code, resp.Header(), resp.Body.String())
			refused++
		case <-time.After(2 * time.Second):
			running = append(running, done)
		}
	}
	if refused != 8 {
		t.Fatalf("refused=%d want 8", refused)
	}
	if got := sh.reservations(); got != 6 {
		t.Fatalf("quota reservations=%d want 6: refused requests must not reserve", got)
	}
	sh.finishOK(running...)
	sh.waitFree()
}

// Every spelling and every plaintext route shares the one limit.
func TestModelSlotsCoverAliasesAndRoutes(t *testing.T) {
	sh := newSlotHarness(t, 1, 20*time.Millisecond)
	key := sh.key("acct_a")
	demo := issueDemoToken(t, sh.h, "1.2.3.4")
	holder := sh.chat(key, slotModel)
	sh.waitStarted(1)

	for _, model := range []string{
		"ZAI-ORG/GLM-5.3-Flash-Uncensored",
		"glm-5.3-flash-uncensored",
		"z-ai/glm-5.3-flash-uncensored-free",
		"Solstice-AI/GLM-5.3-Flash-UNCENSORED-mlx-oQ4e-DFlash2",
		"zai-org/glm-5.3-flaſh-uncenſored",
	} {
		resp := slotRecv(t, sh.chat(key, model), model)
		assertGatewayCapacityShed(t, resp.Code, resp.Header(), resp.Body.String())
	}
	for _, tc := range []struct {
		path, key, body string
		headers         map[string]string
	}{
		{path: "/v1/responses", key: key, body: `{"model":"` + slotModel + `","input":"hi","store":false}`},
		{path: "/v1/messages", key: key, body: `{"model":"` + slotModel + `","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`},
		{path: "/v1/chat/completions", body: slotChatBody(slotModel, false), headers: map[string]string{"X-Demo-Token": demo, "X-Real-IP": "1.2.3.4"}},
	} {
		resp := slotRecv(t, sh.send(context.Background(), tc.path, tc.key, tc.body, tc.headers), tc.path)
		if resp.Code != http.StatusTooManyRequests || resp.Header().Get("Retry-After") != "1" {
			t.Fatalf("%s status=%d Retry-After=%q body=%s", tc.path, resp.Code, resp.Header().Get("Retry-After"), resp.Body.String())
		}
	}
	other := sh.chat(key, "llama")
	sh.waitStarted(1)
	sh.finishOK(holder, other)
	sh.waitFree()
}

func TestModelSlotsWaiterAdmittedWhenPlaceFrees(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			sh := newSlotHarness(t, 1, 20*time.Second)
			key := sh.key("acct_a")
			first := sh.send(context.Background(), "/v1/chat/completions", key, slotChatBody(slotModel, stream), nil)
			sh.waitStarted(1)
			second := sh.chat(key, slotModel)
			select {
			case <-sh.started:
				t.Fatal("second request ran before the first one ended")
			case <-time.After(100 * time.Millisecond):
			}
			sh.finishOK(first)
			sh.waitStarted(1)
			sh.finishOK(second)
			sh.waitFree()
		})
	}
}

func TestModelSlotsClientCancel(t *testing.T) {
	sh := newSlotHarness(t, 1, time.Hour)
	key := sh.key("acct_a")
	runCtx, cancelRun := context.WithCancel(context.Background())
	running := sh.send(runCtx, "/v1/chat/completions", key, slotChatBody(slotModel, false), nil)
	sh.waitStarted(1)

	waitCtx, cancelWait := context.WithCancel(context.Background())
	waiting := sh.send(waitCtx, "/v1/chat/completions", key, slotChatBody(slotModel, false), nil)
	time.Sleep(50 * time.Millisecond)
	cancelWait()
	slotRecv(t, waiting, "cancelled waiter did not return")
	if got := sh.reservations(); got != 1 {
		t.Fatalf("quota reservations=%d want 1", got)
	}
	cancelRun()
	slotRecv(t, running, "cancelled request did not return")
	sh.waitFree()
}

func TestModelSlotsReleasedOnErrorAndPanic(t *testing.T) {
	for _, mode := range []string{"error", "panic"} {
		t.Run(mode, func(t *testing.T) {
			sh := newSlotHarness(t, 1, time.Second)
			sh.s.client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				if mode == "panic" {
					panic("coordinator client")
				}
				return nil, errors.New("coordinator down")
			})}
			key := sh.key("acct_a")
			for range 2 {
				if resp := slotRecv(t, sh.chat(key, slotModel), mode); resp.Code < 500 {
					t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
				}
				sh.waitFree()
			}
		})
	}
}

func TestModelSlotsSwarmSeatsWaitTheirTurn(t *testing.T) {
	// Every seat runs longer than the wait an ordinary request gets.
	sh := newSlotHarness(t, 1, 10*time.Millisecond)
	key := sh.key("acct_a")
	agent := func(name string) string {
		return fmt.Sprintf(`{"agent_name":%q,"model_name":%q,"max_tokens":8}`, name, slotModel)
	}
	body := fmt.Sprintf(`{"swarm_type":"ConcurrentWorkflow","task":"hi","agents":[%s,%s,%s]}`, agent("a"), agent("b"), agent("c"))
	done := sh.send(context.Background(), "/v1/swarm/completions", key, body, nil)
	for range 3 {
		sh.waitStarted(1)
		select {
		case <-sh.started:
			t.Fatal("two seats ran at once")
		case <-time.After(50 * time.Millisecond):
		}
		sh.finish <- struct{}{}
	}
	resp := slotRecv(t, done, "swarm")
	if resp.Code != http.StatusOK || strings.Count(resp.Body.String(), `"status":"succeeded"`) < 3 {
		t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
	}
	sh.waitFree()
}

func TestModelSlotsOneAccountCannotFillTheQueue(t *testing.T) {
	sh := newSlotHarness(t, 1, 20*time.Second)
	flood := sh.key("acct_a")
	var admitted []<-chan *httptest.ResponseRecorder
	admitted = append(admitted, sh.chat(flood, slotModel))
	sh.waitStarted(1)
	slots := sh.s.modelSlots[config.NormalizeModelKey(slotModel)]
	pending := func(want int) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
			slots.mu.Lock()
			n := slots.accounts["acct_a"]
			slots.mu.Unlock()
			if n == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("acct_a has %d requests, want %d", n, want)
			}
		}
	}
	for range 7 {
		admitted = append(admitted, sh.chat(flood, slotModel))
	}
	pending(8) // newSlotHarness sets AccountConcurrency to 8.
	refused := slotRecv(t, sh.chat(flood, slotModel), "request over the account limit")
	if refused.Code != http.StatusTooManyRequests || !strings.Contains(refused.Body.String(), "account_concurrency_exceeded") {
		t.Fatalf("status=%d body=%s", refused.Code, refused.Body.String())
	}
	if sh.reservations() != 1 {
		t.Fatalf("reservations=%d, want only the running request's", sh.reservations())
	}
	admitted = append(admitted, sh.chat(sh.key("acct_b"), slotModel))
	for i := range admitted {
		if i > 0 {
			sh.waitStarted(1)
		}
		sh.finish <- struct{}{}
	}
	for _, done := range admitted {
		if resp := slotRecv(t, done, "admitted request"); resp.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", resp.Code, resp.Body.String())
		}
	}
	pending(0)
}

func TestModelSlotsSwarmSeatsDoNotKeepOthersOut(t *testing.T) {
	sh := newSlotHarness(t, 1, 2*time.Second)
	hold, err := sh.s.acquireModelSlot(context.Background(), slotModel, "acct_a", 8)
	if err != nil {
		t.Fatal(err)
	}
	order := make(chan string, 2)
	wait := func(ctx context.Context, name string) {
		release, err := sh.s.acquireModelSlot(ctx, slotModel, name, 8)
		if err != nil {
			order <- name + " refused"
			return
		}
		order <- name
		release()
	}
	go wait(withSwarmSeatUsageObserver(context.Background(), func(swarmSeatUsageObservation) {}), "seat")
	time.Sleep(time.Second)
	go wait(context.Background(), "ordinary")
	time.Sleep(1500 * time.Millisecond) // The seat's first wait has ended, the ordinary one has not.
	hold()
	if first, second := slotRecv(t, order, "first"), slotRecv(t, order, "second"); first != "ordinary" || second != "seat" {
		t.Fatalf("served %q then %q, want the ordinary request first", first, second)
	}
}

func TestModelSlotsRelayBlindRefusedBeforeConsume(t *testing.T) {
	res, _ := pilotReservationFixture(t, false)
	raw := pilotEnvelopeFixture(t, res)
	_, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Features.RelayBlindRequests.Enabled = true
		c.Coordinator.BuyerURL = "http://coordinator.test"
		c.Limits.ModelSharedConcurrency = map[string]config.ModelSharedConcurrency{
			"test-model": {MaxInFlight: 2, LongPromptTokens: 16, LongPromptMaxInFlight: 1, ExemptAccountIDs: []string{"acct_listed"}},
		}
	})
	s := New(cfg, store, fakeOAuth{}, WithNow(fixedNow), WithHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Errorf("refused envelope reached %s", r.URL.Path)
		return responseWithBody(http.StatusNotFound, nil, `{}`), nil
	})}))
	s.modelSlotWait = 10 * time.Millisecond
	// The envelope declares 16 input tokens: one place is free, but no long one.
	release, err := s.acquireModelSlotForWithPolicy(context.Background(), "test-model", "acct_b", 1, 16, false, false, s.policy())
	if err != nil {
		t.Fatal("first place refused")
	}
	defer release()
	resp := postChat(t, s.Handler(), createAccountAndKey(t, store, cfg, "acct_a"), string(raw),
		map[string]string{"X-Request-ID": "123e4567-e89b-42d3-a456-426614174088"})
	assertGatewayCapacityShed(t, resp.Code, resp.Header(), resp.Body.String())
}

// longPromptHarness has 3 shared places, at most 1 for a prompt of 100+ tokens.
func longPromptHarness(t *testing.T) *slotHarness {
	t.Helper()
	sh := newSlotHarness(t, 3, 50*time.Millisecond)
	entry := sh.s.cfg.Limits.ModelSharedConcurrency[slotModel]
	entry.LongPromptTokens, entry.LongPromptMaxInFlight = 100, 1
	cfg := sh.s.cfg
	cfg.Limits.ModelSharedConcurrency = map[string]config.ModelSharedConcurrency{slotModel: entry}
	client := sh.s.client
	sh.cfg = cfg
	sh.s = New(cfg, sh.store, fakeOAuth{}, WithNow(fixedNow), WithHTTPClient(client))
	sh.s.modelSlotWait = 50 * time.Millisecond
	sh.h = sh.s.Handler()
	return sh
}

func TestModelSlotsLongPromptsLeavePlacesForShortOnes(t *testing.T) {
	sh := longPromptHarness(t)
	key := sh.key("acct_a")
	long := strings.Replace(slotChatBody(slotModel, false), `"hi"`, `"`+strings.Repeat("word ", 200)+`"`, 1)
	send := func(body string) <-chan *httptest.ResponseRecorder {
		return sh.send(context.Background(), "/v1/chat/completions", key, body, nil)
	}
	running := []<-chan *httptest.ResponseRecorder{send(long)}
	sh.waitStarted(1)
	refused := slotRecv(t, send(long), "second long prompt")
	assertGatewayCapacityShed(t, refused.Code, refused.Header(), refused.Body.String())
	running = append(running, sh.chat(key, slotModel), sh.chat(key, slotModel))
	sh.waitStarted(2)
	sh.finishOK(running...)
	sh.waitFree()

	// The long-prompt place is free again.
	again := send(long)
	sh.waitStarted(1)
	sh.finishOK(again)
	sh.waitFree()
}

func TestModelSlotsQueueWithLongPrompts(t *testing.T) {
	rule := modelSlotRule{MaxInFlight: 2, LongPromptTokens: 100, LongPromptMaxInFlight: 1}
	limited := true
	lookup := func() (modelSlotRule, bool) { return rule, limited }
	m := &modelSlots{accounts: map[string]int{}}
	take := func(tokens int64) *slotWaiter {
		_, bypassed, w := m.tryAcquireOrEnqueue("acct_a", tokens, lookup)
		if bypassed {
			t.Fatal("bypassed a limited model")
		}
		return w
	}
	want := func(step string, inFlight, long, waiting int) {
		t.Helper()
		if m.inFlight != inFlight || m.longInFlight != long || len(m.waiters) != waiting {
			t.Fatalf("%s: inFlight=%d long=%d waiting=%d, want %d %d %d", step, m.inFlight, m.longInFlight, len(m.waiters), inFlight, long, waiting)
		}
	}
	long1 := take(100)
	long2 := take(5000)
	want("second long prompt waits", 1, 1, 1)
	short1 := take(99)
	want("short prompt passes it", 2, 1, 1)
	short2 := take(1)
	want("full", 2, 1, 2)
	if !long1.granted || long2.granted || !short1.granted || short2.granted {
		t.Fatal("wrong grants")
	}
	m.release(short1, lookup)
	want("a short place frees: only the short waiter fits", 2, 1, 1)
	if long2.granted || !short2.granted {
		t.Fatal("long prompt took a second long place")
	}
	m.release(long1, lookup)
	want("the long place frees", 2, 1, 0)
	if !long2.granted {
		t.Fatal("waiting long prompt not served")
	}

	// A live raise of the long limit wakes a waiting long prompt.
	m.release(short2, lookup)
	long3 := take(100)
	want("third long prompt waits", 1, 1, 1)
	rule.LongPromptMaxInFlight = 2
	m.rebalance(rule, true)
	want("raised", 2, 2, 0)

	// Requests granted as long are still counted down after the limit is off.
	rule.LongPromptTokens, rule.LongPromptMaxInFlight = 0, 0
	m.release(long2, lookup)
	m.release(long3, lookup)
	want("drained", 0, 0, 0)
	for range 2 {
		if !take(5000).granted {
			t.Fatal("long prompt limited without a long-prompt limit")
		}
	}
	want("off", 2, 0, 0)

	// An account listed while it waits leaves without a place at the next enqueue.
	rule.MaxInFlight = 2
	listed := take(5000)
	rule.Exempt = map[string]struct{}{"acct_a": {}}
	rule.MaxInFlight = 4
	if _, _, w := m.tryAcquireOrEnqueue("acct_b", 1, lookup); !w.granted {
		t.Fatal("other account refused with a free place")
	}
	if !listed.bypassed || listed.granted {
		t.Fatal("listed waiter took a place")
	}
	want("listed", 3, 0, 0)
}

// Requests of one class are served in arrival order, and removing and restoring
// the limit while requests run leaves no place counted.
func TestModelSlotsOrderAndLimitRestoredWhileInFlight(t *testing.T) {
	rule, limited := modelSlotRule{MaxInFlight: 2, LongPromptTokens: 100, LongPromptMaxInFlight: 1}, true
	lookup := func() (modelSlotRule, bool) { return rule, limited }
	m := &modelSlots{accounts: map[string]int{}}
	take := func(tokens int64) *slotWaiter {
		_, _, w := m.tryAcquireOrEnqueue("acct_a", tokens, lookup)
		return w
	}
	long, short := take(100), take(1)
	longs := []*slotWaiter{take(100), take(100)}
	shorts := []*slotWaiter{take(1), take(1)}
	m.release(short, lookup)
	if !shorts[0].granted || shorts[1].granted || longs[0].granted {
		t.Fatal("short requests out of order")
	}
	m.release(long, lookup)
	if !longs[0].granted || longs[1].granted || shorts[1].granted {
		t.Fatal("long prompts out of order")
	}

	limited = false
	m.rebalance(modelSlotRule{}, false)
	if !longs[1].bypassed || !shorts[1].bypassed {
		t.Fatal("waiter kept after the limit was removed")
	}
	rule, limited = modelSlotRule{MaxInFlight: 3, LongPromptTokens: 5000, LongPromptMaxInFlight: 1}, true
	m.rebalance(rule, true)
	next := take(5000)
	if next.granted {
		t.Fatal("the long prompt still in flight is not counted")
	}
	m.release(longs[0], lookup)
	if !next.granted {
		t.Fatal("waiting long prompt not served")
	}
	m.release(next, lookup)
	m.release(shorts[0], lookup)
	if m.inFlight != 0 || m.longInFlight != 0 || len(m.waiters) != 0 {
		t.Fatalf("inFlight=%d long=%d waiting=%d", m.inFlight, m.longInFlight, len(m.waiters))
	}
}

// A place granted while the request gives up must be handed back.
func TestModelSlotsLongPlaceReturnedWhenGrantMeetsGiveUp(t *testing.T) {
	for _, giveUp := range []string{"timeout", "cancel"} {
		t.Run(giveUp, func(t *testing.T) {
			sh := longPromptHarness(t)
			s := sh.s
			acquire := func(ctx context.Context, account string) (func(), error) {
				return s.acquireModelSlotForWithPolicy(ctx, slotModel, account, 8, 100, false, false, s.policy())
			}
			hold, err := acquire(context.Background(), "acct_a")
			if err != nil {
				t.Fatal(err)
			}
			s.modelSlotWait = 500 * time.Millisecond
			if giveUp == "cancel" {
				s.modelSlotWait = time.Hour
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan func(), 1)
			go func() {
				release, _ := acquire(ctx, "acct_b")
				done <- release
			}()
			slots := s.modelSlots[config.NormalizeModelKey(slotModel)]
			for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(time.Millisecond) {
				slots.mu.Lock()
				if len(slots.waiters) == 1 {
					break
				}
				slots.mu.Unlock()
				if time.Now().After(deadline) {
					t.Fatal("request did not queue")
				}
			}
			// The lock is held: the request gives up and blocks, then is granted.
			if giveUp == "cancel" {
				cancel()
			}
			time.Sleep(650 * time.Millisecond)
			slots.popEligibleLocked(modelSlotRule{MaxInFlight: 3, LongPromptTokens: 100, LongPromptMaxInFlight: 2})
			if slots.longInFlight != 2 {
				t.Errorf("long in flight=%d want 2", slots.longInFlight)
			}
			slots.mu.Unlock()
			if release := slotRecv(t, done, "waiter"); release != nil {
				release()
			}
			hold()
			slots.mu.Lock()
			defer slots.mu.Unlock()
			if slots.inFlight != 0 || slots.longInFlight != 0 || len(slots.waiters) != 0 || len(slots.accounts) != 0 {
				t.Fatalf("leaked: inFlight=%d long=%d waiters=%d accounts=%v", slots.inFlight, slots.longInFlight, len(slots.waiters), slots.accounts)
			}
		})
	}
}

func TestModelSlotsLongPromptEHBPUsesEncryptedSize(t *testing.T) {
	sh := longPromptHarness(t)
	s := sh.s
	entry := s.cfg.Limits.ModelSharedConcurrency[slotModel]
	entry.LongPromptTokens = 300
	sh.cfg.Limits.ModelSharedConcurrency = map[string]config.ModelSharedConcurrency{slotModel: entry}
	s = New(sh.cfg, sh.store, fakeOAuth{}, WithNow(fixedNow), WithHTTPClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusBadRequest, nil, `{}`), nil
	})}))
	s.modelSlotWait = 20 * time.Millisecond
	hold, err := s.acquireModelSlotForWithPolicy(context.Background(), slotModel, "acct_a", 8, 300, false, false, s.policy())
	if err != nil {
		t.Fatal(err)
	}
	defer hold()
	refused := func(size int) bool {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		deadlines := newRequestDeadlines(context.Background())
		s.handleEHBPCoordinatorRequest(rec, req, deadlines.Context(), deadlines, s.policy(), authResult{}, usageSubject{AccountID: "acct_b"},
			1_000_000, 8, slotModel, "", "chat_completions", false, make([]byte, size), &gatewayPhaseTiming{}, &demandTelemetryState{})
		return rec.Code == http.StatusTooManyRequests && strings.Contains(rec.Body.String(), "no_provider_available")
	}
	if !refused(1200) {
		t.Fatal("long encrypted prompt not limited")
	}
	if refused(400) {
		t.Fatal("short encrypted prompt refused with free places")
	}
}

func TestModelSlotsLongPromptLimitCoversUnfundedOnly(t *testing.T) {
	sh := longPromptHarness(t)
	s, ctx := sh.s, context.Background()
	s.noteAccountFunding("acct_funded", true)
	take := func(account string, walletSession bool) error {
		release, err := s.acquireModelSlotForWithPolicy(ctx, slotModel, account, 8, 100, false, walletSession, s.policy())
		if err == nil {
			t.Cleanup(release)
		}
		return err
	}
	if err := take("acct_a", false); err != nil {
		t.Fatal(err)
	}
	if err := take("acct_b", false); !errors.Is(err, errModelAtCapacity) {
		t.Fatalf("second unfunded long prompt err=%v", err)
	}
	for _, walletSession := range []bool{false, true} {
		if err := take("acct_funded", walletSession); err != nil {
			t.Fatalf("funded long prompt, wallet session %t: %v", walletSession, err)
		}
	}
	if err := take("acct_listed", false); err != nil {
		t.Fatalf("listed account: %v", err)
	}
}

func TestModelSlotsUnlimitedWithoutConfig(t *testing.T) {
	sh := newSlotHarness(t, 0, 0)
	key := sh.key("acct_a")
	var running []<-chan *httptest.ResponseRecorder
	for range 6 {
		running = append(running, sh.chat(key, slotModel))
	}
	sh.waitStarted(6)
	sh.finishOK(running...)
}

func TestModelSlotsFundedAccountsBypassSharedCap(t *testing.T) {
	sh := newSlotHarness(t, 1, 20*time.Millisecond)
	sh.cfg.Auth.WholesaleAccountIDs = []string{"acct_wholesale"}
	s := New(sh.cfg, sh.store, fakeOAuth{}, WithNow(fixedNow), WithHTTPClient(sh.s.client))
	s.modelSlotWait, sh.s, sh.h = 20*time.Millisecond, s, s.Handler()
	ctx := context.Background()
	hold, err := s.acquireModelSlot(ctx, slotModel, "acct_holder", 8)
	if err != nil {
		t.Fatal(err)
	}
	defer hold()
	s.noteAccountFunding("acct_funded_github", true)
	rg, err := s.acquireModelSlot(ctx, slotModel, "acct_funded_github", 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.acquireModelSlot(ctx, slotModel, "acct_funded_github", 1); !errors.Is(err, errAccountConcurrency) {
		rg()
		t.Fatalf("2nd=%v", err)
	}
	rg()
	if r2, err := s.acquireModelSlot(ctx, slotModel, "acct_funded_github", 1); err != nil {
		t.Fatal(err)
	} else {
		r2()
	}
	s.noteAccountFunding("acct_if", true)
	s.noteAccountFunding("prepaid_f", true)
	for _, a := range []string{"acct_if", "acct_wholesale", "prepaid_f"} {
		if r, err := s.acquireModelSlot(ctx, slotModel, a, 8); err != nil {
			t.Fatal(a, err)
		} else {
			r()
		}
	}
	s.notePrepaid(ctx, "prepaid_ou")
	for _, a := range []string{"prepaid_ou", "prepaid_z", "", "demo:203.0.113.10", "acct_fu"} {
		if _, err := s.acquireModelSlot(ctx, slotModel, a, 8); !errors.Is(err, errModelAtCapacity) {
			t.Fatal(a, err)
		}
	}
	s.client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return responseWithBody(200, http.Header{"Content-Type": []string{"application/json"}}, `{"paid":"5","available":"0","held":"1"}`), nil
	})}
	s.noteAccountFunding("prepaid_held", true)
	if rel, err := s.acquireModelSlot(ctx, slotModel, "prepaid_held", 8); err != nil {
		t.Fatal(err)
	} else {
		rel()
	}
	if !s.probePrepaidBalanceAndNote(ctx, "prepaid_held") || !s.allowanceActive(ctx, "prepaid_held", prepaidMarker) || s.isFundedForSharedModelSlot(ctx, "prepaid_held") {
		t.Fatal("hold")
	}
	if _, err := s.acquireModelSlot(ctx, slotModel, "prepaid_held", 8); !errors.Is(err, errModelAtCapacity) {
		t.Fatalf("rev=%v", err)
	}
}

func TestAccountFundingProbeBoundedBySemaphoreAndThrottle(t *testing.T) {
	var inF, maxF, total atomic.Int64
	gate := make(chan struct{})
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		for cur := inF.Add(1); cur > maxF.Load() && !maxF.CompareAndSwap(maxF.Load(), cur); {
		}
		total.Add(1)
		<-gate
		inF.Add(-1)
		return responseWithBody(200, http.Header{"Content-Type": []string{"application/json"}}, `{"paid":"0","available":"0"}`), nil
	})}
	_, store, _, cfg := newRetryHarness(t, client, nil)
	s := New(cfg, store, nil, WithHTTPClient(client))
	for i := range 40 {
		a := fmt.Sprintf("pf_%02d", i)
		s.maybeProbeAccountFundingAsync(a)
		s.maybeProbeAccountFundingAsync(a)
	}
	close(gate)
	for dl := time.Now().Add(2 * time.Second); (len(s.fundingProbeSem) > 0 || inF.Load() > 0) && time.Now().Before(dl); time.Sleep(5 * time.Millisecond) {
	}
	if maxF.Load() > int64(cap(s.fundingProbeSem)) || total.Load() > int64(cap(s.fundingProbeSem)) {
		t.Fatalf("%d %d %d", maxF.Load(), total.Load(), cap(s.fundingProbeSem))
	}
}

func TestModelSlotsUnfundedPrepaidSkipsSharedSlotWaitAcrossProbe(t *testing.T) {
	sh, ctx := newSlotHarness(t, 1, 5*time.Second), t.Context()
	hold, err := sh.s.acquireModelSlot(ctx, slotModel, "acct_fh", 8)
	if err != nil {
		t.Fatal(err)
	}
	defer hold()
	var ph, ch atomic.Int64
	bal, gate := `{"paid":"0","available":"0"}`, make(chan struct{})
	close(gate)
	sh.s.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != prepaidUpstreamPrefix+"balance" {
			return responseWithBody(404, nil, `{}`), nil
		}
		if r.Header.Get(prepaidAccountHeader) == "prepaid_c" {
			ch.Add(1)
			<-gate
		} else {
			ph.Add(1)
		}
		return responseWithBody(200, http.Header{"Content-Type": []string{"application/json"}}, bal), nil
	})}
	t0, s := time.Now(), sh.s
	if rec := <-sh.chat(sh.key("prepaid_nw"), slotModel); rec.Code != 429 || !strings.Contains(rec.Body.String(), "quota_exhausted") || time.Since(t0) >= 2*time.Second || ph.Load() != 1 {
		t.Fatalf("pre: %d %d %s", rec.Code, ph.Load(), rec.Body.String())
	}
	s.notePrepaid(ctx, "prepaid_opt")
	ro, err := s.acquireModelSlotFor(ctx, slotModel, "prepaid_opt", 1, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.acquireModelSlotFor(ctx, slotModel, "prepaid_opt", 1, true, false); !errors.Is(err, errAccountConcurrency) {
		t.Fatal(err)
	}
	ro()
	s.noteAccountFunding("acct_wd", true)
	if _, err := s.acquireModelSlotFor(ctx, slotModel, "acct_wd", 8, false, true); !errors.Is(err, errModelAtCapacity) {
		t.Fatal(err)
	}
	s.noteAllowanceDay("prepaid_st", s.now().UTC().Format("2006-01-02"), true)
	s.recordPrepaidZeroProbe("prepaid_st", s.now().UTC())
	stCtx, stCancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer stCancel()
	if _, err := s.acquireModelSlotFor(stCtx, slotModel, "prepaid_st", 1, true, false); !errors.Is(err, errModelAtCapacity) {
		t.Fatal(err)
	}
	s.notePrepaid(ctx, "prepaid_opt")
	hCtx := withPrepaidProbeHint(ctx)
	*prepaidProbeHintFromContext(hCtx) = prepaidProbeHint{probed: true, confirmedZero: true}
	nowUTC := s.now().UTC()
	if _, _, tried := s.reserveAllowanceOnly(hCtx, &usageSubject{AccountID: "prepaid_opt", PrepaidAccount: true}, storage.ReservationRequest{AccountID: "prepaid_opt", RequestID: "rp-opt", WindowDate: nowUTC.Format("2006-01-02"), RequestedTokens: 100, CreatedAt: nowUTC, ExpiresAt: nowUTC.Add(time.Hour)}); tried {
		t.Fatal("confirmedZero probe hint should override optimistic prepaidMarker")
	}
	bal, gate = `{"paid":"9","available":"9"}`, make(chan struct{})
	res := make(chan bool, 4)
	for range 4 {
		go func() { f, _, _ := s.probePrepaidBalanceStatus(ctx, "prepaid_c"); res <- f }()
	}
	for ch.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	close(gate)
	for range 4 {
		if !<-res {
			t.Fatal("coal")
		}
	}
	if ch.Load() != 1 {
		t.Fatalf("coal=%d", ch.Load())
	}
}

func TestModelSlotsProbeErrorFailsSafeIntoSharedWait(t *testing.T) {
	sh, ctx := newSlotHarness(t, 1, 20*time.Millisecond), withPrepaidProbeHint(t.Context())
	hold, err := sh.s.acquireModelSlot(ctx, slotModel, "acct_fh", 8)
	if err != nil {
		t.Fatal(err)
	}
	defer hold()
	var probeHits atomic.Int64
	sh.s.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == prepaidUpstreamPrefix+"balance" {
			probeHits.Add(1)
			return responseWithBody(http.StatusInternalServerError, nil, `{}`), nil
		}
		return responseWithBody(http.StatusNotFound, nil, `{}`), nil
	})}
	if _, err := sh.s.acquireModelSlotFor(ctx, slotModel, "prepaid_err500", 8, true, false); !errors.Is(err, errModelAtCapacity) {
		t.Fatalf("expected errModelAtCapacity when probe returns 500, got %v", err)
	}
	req := storage.ReservationRequest{AccountID: "prepaid_err500", RequestID: "rp-500", WindowDate: "2026-12-13", RequestedTokens: 1000, DailyQuota: 0, CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Hour)}
	if _, _, tried := sh.s.reserveAllowanceOnly(ctx, &usageSubject{AccountID: "prepaid_err500", PrepaidAccount: true}, req); tried {
		t.Fatal("reserveAllowanceOnly should not retry or mark tried on same-request 500 probe hint")
	}
	if probeHits.Load() != 1 {
		t.Fatalf("expected 1 balance probe, got %d", probeHits.Load())
	}
}

func TestPassiveOverflowProbeAndNoteAllowancePart2(t *testing.T) {
	var probes atomic.Int64
	probed := make(chan struct{}, 8)
	bal := `{"paid":"9","available":"9"}`
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != prepaidUpstreamPrefix+"balance" {
			return responseWithBody(404, nil, `{}`), nil
		}
		probes.Add(1)
		select {
		case probed <- struct{}{}:
		default:
		}
		return responseWithBody(200, http.Header{"Content-Type": []string{"application/json"}}, bal), nil
	})}
	_, store, _, cfg := newRetryHarness(t, client, nil)
	srv, ctx, now := New(cfg, store, nil, WithHTTPClient(client)), t.Context(), time.Now().UTC()
	key := createAccountAndKey(t, store, cfg, "acct_gp")
	br, _ := http.NewRequest("GET", "/v1/balance", nil)
	br.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, br)
	if rec.Code != 200 || !srv.hasSpendableFunding("acct_gp") || !srv.isFundedForSharedModelSlot(ctx, "acct_gp") {
		t.Fatalf("acct_gp balance status=%d funded=%v slot=%v", rec.Code, srv.hasSpendableFunding("acct_gp"), srv.isFundedForSharedModelSlot(ctx, "acct_gp"))
	}
	pb := probes.Load()
	mkReq := func(a, id string) storage.ReservationRequest {
		return storage.ReservationRequest{AccountID: a, RequestID: id, WindowDate: "2026-12-13", RequestedTokens: 1000, DailyQuota: 1000, CreatedAt: now, ExpiresAt: now.Add(time.Hour)}
	}
	subj := usageSubject{AccountID: "acct_gp"}
	if dec, err, tried := srv.reserveAllowanceOnly(ctx, &subj, mkReq(subj.AccountID, "rp-1")); err != nil || !tried || !dec.Admitted || !subj.AllowanceRequired || probes.Load() != pb {
		t.Fatalf("ovf: tried=%v admitted=%v err=%v probes=%d/%d", tried, dec.Admitted, err, probes.Load(), pb)
	}
	probes.Store(0)
	req2 := mkReq("acct_gu", "rp-2")
	for range 3 {
		if _, _, tried := srv.reserveAllowanceOnly(ctx, &usageSubject{AccountID: "acct_gu"}, req2); tried {
			t.Fatal("unfunded acct_gu unexpectedly tried overflow")
		}
	}
	if probes.Load() != 0 {
		t.Fatalf("expected 0 probes for unfunded acct_gu, got %d", probes.Load())
	}
	if _, _, tried := srv.reserveAllowanceOnly(ctx, &usageSubject{AccountID: "demo:203.0.113.5", DemoIdentity: "demo:203.0.113.5"}, req2); tried {
		t.Fatal("demo account unexpectedly tried overflow")
	}
	bal = `{"paid":"5","available":"0"}`
	for _, tc := range []struct {
		a string
		r bool
	}{{"acct_az", false}, {"prepaid_az", true}} {
		for len(probed) > 0 {
			<-probed
		}
		srv.noteAccountFunding(tc.a, true)
		h := make(http.Header)
		h.Set(allowanceActiveHeader, "0")
		srv.noteAllowanceResponse(httptest.NewRequest("POST", "/v1/chat/completions", nil), &usageSubject{AccountID: tc.a, ReservationCreatedAt: now, AllowanceRequired: tc.r}, &http.Response{StatusCode: 429, Header: h})
		select {
		case <-probed:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for async funding probe for %s", tc.a)
		}
		for dl := time.Now().Add(2 * time.Second); srv.hasSpendableFunding(tc.a) && time.Now().Before(dl); time.Sleep(5 * time.Millisecond) {
		}
		if srv.hasSpendableFunding(tc.a) {
			t.Fatalf("expected %s spendable funding cleared", tc.a)
		}
	}
	bal = `{"paid":"9","available":"9"}`
	for range cap(srv.syncFundingProbeSem) {
		srv.syncFundingProbeSem <- struct{}{}
	}
	_ = createAccountAndKey(t, store, cfg, "prepaid_ss")
	fs := usageSubject{AccountID: "prepaid_ss", PrepaidAccount: true}
	ds, es, ts := srv.reserveAllowanceOnly(ctx, &fs, mkReq(fs.AccountID, "rp-s"))
	for len(srv.syncFundingProbeSem) > 0 {
		<-srv.syncFundingProbeSem
	}
	if es != nil || !ts || !ds.Admitted || !fs.AllowanceRequired {
		t.Fatalf("prepaid_ss saturation overflow: tried=%v admitted=%v err=%v", ts, ds.Admitted, es)
	}
	// Non-overflow request with active=0 and funding=allowance must not spuriously trigger a prepaid probe.
	_ = createAccountAndKey(t, store, cfg, "acct_nono")
	hn := make(http.Header)
	hn.Set(allowanceActiveHeader, "0")
	hn.Set(allowanceFundingHeader, allowanceFundingAllowance)
	srv.noteAllowanceResponse(httptest.NewRequest("POST", "/v1/chat/completions", nil), &usageSubject{AccountID: "acct_nono", ReservationCreatedAt: now, AllowanceRequired: false}, &http.Response{StatusCode: 200, Header: hn})
	if srv.allowanceActive(ctx, "acct_nono", prepaidMarker) {
		t.Fatal("non-overflow active=0 response unexpectedly marked prepaidMarker")
	}
	_ = createAccountAndKey(t, store, cfg, "acct_a0")
	for len(probed) > 0 {
		<-probed
	}
	hf := make(http.Header)
	hf.Set(allowanceActiveHeader, "0")
	hf.Set(allowanceFundingHeader, allowanceFundingAllowance)
	srv.noteAllowanceResponse(httptest.NewRequest("POST", "/v1/chat/completions", nil), &usageSubject{AccountID: "acct_a0", ReservationCreatedAt: now, AllowanceRequired: true}, &http.Response{StatusCode: 200, Header: hf})
	if !srv.allowanceActive(ctx, "acct_a0", prepaidMarker) {
		t.Fatal("expected prepaidMarker set for acct_a0")
	}
	select {
	case <-probed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for acct_a0 probe")
	}
	if _, _, tried := srv.reserveAllowanceOnly(ctx, &usageSubject{AccountID: "acct_a0"}, mkReq("acct_a0", "rp-a0")); !tried {
		t.Fatal("expected acct_a0 to allow overflow after prepaidMarker")
	}
}

func TestModelSlotsStaleFundedHintBoundedByAccountEnterAndClearedOnProbe(t *testing.T) {
	sh, ctx := newSlotHarness(t, 1, 20*time.Millisecond), t.Context()
	hold, err := sh.s.acquireModelSlot(ctx, slotModel, "acct_hold", 8)
	if err != nil {
		t.Fatal(err)
	}
	defer hold()
	sh.s.noteAccountFunding("acct_stale", true)
	sh.s.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == prepaidUpstreamPrefix+"balance" {
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": {"application/json"}}, `{"paid":"9","available":"0"}`), nil
		}
		return responseWithBody(http.StatusNotFound, nil, `{}`), nil
	})}
	rel, err := sh.s.acquireModelSlotFor(ctx, slotModel, "acct_stale", 1, false, false)
	if err != nil {
		t.Fatalf("expected first slot to bypass shared wait under warm hint, got %v", err)
	}
	if _, err := sh.s.acquireModelSlotFor(ctx, slotModel, "acct_stale", 1, false, false); !errors.Is(err, errAccountConcurrency) {
		rel()
		t.Fatalf("expected per-account enter limit to bound stale hint, got %v", err)
	}
	rel()
	if sh.s.probePrepaidBalanceAndNote(ctx, "acct_stale") || sh.s.hasSpendableFunding("acct_stale") {
		t.Fatal("expected refresh probe to clear stale funded hint")
	}
	if _, err := sh.s.acquireModelSlotFor(ctx, slotModel, "acct_stale", 1, false, false); !errors.Is(err, errModelAtCapacity) {
		t.Fatalf("expected cleared hint to fall back to shared slot wait, got %v", err)
	}
}
