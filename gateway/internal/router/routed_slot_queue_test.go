package router

import (
	"context"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func acq(p *routedSlotPool, ctx context.Context, ms *routedModelSlots, allow bool) (func(), bool) {
	rel, ok, _ := p.acquire(ctx, ms, routedSlotWait{allow: allow})
	return rel, ok
}

func poolCounts(p *routedSlotPool, models ...*routedModelSlots) (global, depth int, inUse []int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, ms := range models {
		inUse = append(inUse, ms.inUse)
	}
	return p.globalInUse, p.waiters.Len(), inUse
}

func waitForDepth(t *testing.T, p *routedSlotPool, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, d, _ := poolCounts(p); d == want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	_, d, _ := poolCounts(p)
	t.Fatalf("queue depth = %d, want %d", d, want)
}

func assertPoolIdle(t *testing.T, p *routedSlotPool, models ...*routedModelSlots) {
	t.Helper()
	g, d, inUse := poolCounts(p, models...)
	if g != 0 || d != 0 {
		t.Fatalf("pool not idle: global in use %d, queued %d", g, d)
	}
	for i, n := range inUse {
		if n != 0 {
			t.Fatalf("model %d still holds %d slots", i, n)
		}
	}
}

func TestRoutedSlotPoolDefaultRefusesAtOnce(t *testing.T) {
	p := newRoutedSlotPool(1, 0, 0)
	ms := newRoutedModelSlots(8)
	rel, ok := acq(p, context.Background(), ms, true)
	if !ok {
		t.Fatal("first acquire must succeed")
	}
	start := time.Now()
	if _, ok := acq(p, context.Background(), ms, true); ok {
		t.Fatal("queue off: second acquire must be refused")
	}
	if time.Since(start) > 50*time.Millisecond {
		t.Fatal("queue off must never wait")
	}
	if p.queueEnabled() {
		t.Fatal("wait 0 must leave the queue off")
	}
	if p2 := newRoutedSlotPool(1, time.Second, 0); p2.queueEnabled() {
		t.Fatal("depth 0 must leave the queue off")
	}
	rel()
	rel() // idempotent
	assertPoolIdle(t, p, ms)
	if s := p.snapshot(); s.waitCount != 0 || s.outcomes[routedSlotQueueOutcomeFull] != 0 {
		t.Fatalf("queue off must record no queue activity: %+v", s)
	}
}

func TestRoutedSlotPoolPerModelCap(t *testing.T) {
	p := newRoutedSlotPool(4, 0, 0)
	ms := newRoutedModelSlots(2)
	r1, ok1 := acq(p, context.Background(), ms, false)
	r2, ok2 := acq(p, context.Background(), ms, false)
	if !ok1 || !ok2 {
		t.Fatal("two slots of a cap-2 model must be granted")
	}
	if _, ok := acq(p, context.Background(), ms, false); ok {
		t.Fatal("third slot of a cap-2 model must be refused")
	}
	other := newRoutedModelSlots(2)
	r3, ok := acq(p, context.Background(), other, false)
	if !ok {
		t.Fatal("another model must still get a global slot")
	}
	r1()
	r2()
	r3()
	assertPoolIdle(t, p, ms, other)
}

// acquireAsync starts a queued acquire and reports, in grant order, the tag of
// each waiter that won. It returns the release once granted.
func acquireAsync(ctx context.Context, p *routedSlotPool, ms *routedModelSlots, tag string, order chan<- string, rels chan<- func()) {
	go func() {
		rel, ok := acq(p, ctx, ms, true)
		if !ok {
			order <- "refused:" + tag
			rels <- func() {}
			return
		}
		order <- tag
		rels <- rel
	}()
}

func TestRoutedSlotPoolFIFOSameModel(t *testing.T) {
	p := newRoutedSlotPool(1, 5*time.Second, 16)
	ms := newRoutedModelSlots(8)
	hold, _ := acq(p, context.Background(), ms, true)
	order := make(chan string, 8)
	rels := make(chan func(), 8)
	for i, tag := range []string{"a", "b", "c"} {
		acquireAsync(context.Background(), p, ms, tag, order, rels)
		waitForDepth(t, p, i+1)
	}
	hold()
	for _, want := range []string{"a", "b", "c"} {
		got := <-order
		if got != want {
			t.Fatalf("grant order: got %q, want %q", got, want)
		}
		(<-rels)()
	}
	assertPoolIdle(t, p, ms)
	if s := p.snapshot(); s.outcomes[routedSlotQueueOutcomeGranted] != 3 || s.waitCount != 3 {
		t.Fatalf("metrics: %+v", s)
	}
}

func TestRoutedSlotPoolNoHeadOfLineBlockingAcrossModels(t *testing.T) {
	p := newRoutedSlotPool(2, 5*time.Second, 16)
	m1, m2 := newRoutedModelSlots(1), newRoutedModelSlots(1)
	h1, _ := acq(p, context.Background(), m1, true)
	h2, _ := acq(p, context.Background(), m2, true)
	order := make(chan string, 4)
	rels := make(chan func(), 4)
	acquireAsync(context.Background(), p, m1, "m1-waiter", order, rels)
	waitForDepth(t, p, 1)
	acquireAsync(context.Background(), p, m2, "m2-waiter", order, rels)
	waitForDepth(t, p, 2)
	// m2 frees: its later waiter must be served although the older m1 waiter
	// is still blocked on its own model.
	h2()
	if got := <-order; got != "m2-waiter" {
		t.Fatalf("got %q, want m2-waiter", got)
	}
	r := <-rels
	h1()
	if got := <-order; got != "m1-waiter" {
		t.Fatalf("got %q, want m1-waiter", got)
	}
	(<-rels)()
	r()
	assertPoolIdle(t, p, m1, m2)
}

func TestRoutedSlotPoolGlobalFIFOAcrossModels(t *testing.T) {
	p := newRoutedSlotPool(1, 5*time.Second, 16)
	m1, m2 := newRoutedModelSlots(8), newRoutedModelSlots(8)
	hold, _ := acq(p, context.Background(), m1, true)
	order := make(chan string, 4)
	rels := make(chan func(), 4)
	acquireAsync(context.Background(), p, m2, "first", order, rels)
	waitForDepth(t, p, 1)
	acquireAsync(context.Background(), p, m1, "second", order, rels)
	waitForDepth(t, p, 2)
	hold()
	if got := <-order; got != "first" {
		t.Fatalf("global order: got %q, want first", got)
	}
	(<-rels)()
	if got := <-order; got != "second" {
		t.Fatalf("global order: got %q, want second", got)
	}
	(<-rels)()
	assertPoolIdle(t, p, m1, m2)
}

func TestRoutedSlotPoolArrivalNeverOvertakesWaiter(t *testing.T) {
	p := newRoutedSlotPool(1, 5*time.Second, 16)
	ms := newRoutedModelSlots(8)
	hold, _ := acq(p, context.Background(), ms, true)
	order := make(chan string, 2)
	rels := make(chan func(), 2)
	acquireAsync(context.Background(), p, ms, "waiter", order, rels)
	waitForDepth(t, p, 1)
	hold()
	// The freed slot went straight to the waiter, so a newcomer (even one
	// not willing to wait) finds nothing free.
	if _, ok := acq(p, context.Background(), ms, false); ok {
		t.Fatal("a new arrival must not take a slot a queued waiter was owed")
	}
	if got := <-order; got != "waiter" {
		t.Fatalf("got %q", got)
	}
	(<-rels)()
	assertPoolIdle(t, p, ms)
}

func TestRoutedSlotPoolQueueFull(t *testing.T) {
	p := newRoutedSlotPool(1, 5*time.Second, 1)
	ms := newRoutedModelSlots(8)
	hold, _ := acq(p, context.Background(), ms, true)
	order := make(chan string, 2)
	rels := make(chan func(), 2)
	acquireAsync(context.Background(), p, ms, "queued", order, rels)
	waitForDepth(t, p, 1)
	start := time.Now()
	if _, ok := acq(p, context.Background(), ms, true); ok {
		t.Fatal("a full queue must refuse")
	}
	if time.Since(start) > 100*time.Millisecond {
		t.Fatal("a full queue must refuse at once")
	}
	if s := p.snapshot(); s.outcomes[routedSlotQueueOutcomeFull] != 1 {
		t.Fatalf("queue_full not counted: %+v", s.outcomes)
	}
	hold()
	<-order
	(<-rels)()
	assertPoolIdle(t, p, ms)
}

func TestRoutedSlotPoolTimeoutFreesPlace(t *testing.T) {
	p := newRoutedSlotPool(1, 30*time.Millisecond, 4)
	ms := newRoutedModelSlots(8)
	hold, _ := acq(p, context.Background(), ms, true)
	start := time.Now()
	if _, ok := acq(p, context.Background(), ms, true); ok {
		t.Fatal("must time out while the slot is held")
	}
	if el := time.Since(start); el < 25*time.Millisecond || el > 2*time.Second {
		t.Fatalf("waited %v, want about the max wait", el)
	}
	if _, d, _ := poolCounts(p); d != 0 {
		t.Fatalf("timed-out waiter left in queue (depth %d)", d)
	}
	hold()
	assertPoolIdle(t, p, ms)
	if s := p.snapshot(); s.outcomes[routedSlotQueueOutcomeTimeout] != 1 || s.waitCount != 0 {
		t.Fatalf("metrics: %+v", s)
	}
}

func TestRoutedSlotPoolCancelFreesPlaceForNextWaiter(t *testing.T) {
	p := newRoutedSlotPool(1, 5*time.Second, 4)
	ms := newRoutedModelSlots(8)
	hold, _ := acq(p, context.Background(), ms, true)
	ctx, cancel := context.WithCancel(context.Background())
	order := make(chan string, 2)
	rels := make(chan func(), 2)
	acquireAsync(ctx, p, ms, "cancelled", order, rels)
	waitForDepth(t, p, 1)
	acquireAsync(context.Background(), p, ms, "next", order, rels)
	waitForDepth(t, p, 2)
	cancel()
	if got := <-order; got != "refused:cancelled" {
		t.Fatalf("got %q, want the cancelled waiter refused", got)
	}
	<-rels
	waitForDepth(t, p, 1)
	hold()
	if got := <-order; got != "next" {
		t.Fatalf("got %q", got)
	}
	(<-rels)()
	assertPoolIdle(t, p, ms)
	if s := p.snapshot(); s.outcomes[routedSlotQueueOutcomeCancelled] != 1 {
		t.Fatalf("cancel not counted: %+v", s.outcomes)
	}
	// An already-cancelled context never enqueues.
	hold2, _ := acq(p, context.Background(), ms, true)
	if _, ok := acq(p, ctx, ms, true); ok {
		t.Fatal("cancelled ctx must be refused")
	}
	if _, d, _ := poolCounts(p); d != 0 {
		t.Fatal("cancelled ctx must not enqueue")
	}
	hold2()
	assertPoolIdle(t, p, ms)
}

// TestRoutedSlotPoolGrantRacingTimeoutNeverLeaks drives grants that land
// while waiters give up (timeout or cancel) and checks, under -race, that
// caps are never exceeded and every slot comes back.
func TestRoutedSlotPoolGrantRacingTimeoutNeverLeaks(t *testing.T) {
	const globalCap, perModel, workers, rounds = 4, 2, 32, 60
	p := newRoutedSlotPool(globalCap, 2*time.Millisecond, 8)
	models := []*routedModelSlots{newRoutedModelSlots(perModel), newRoutedModelSlots(perModel), newRoutedModelSlots(perModel)}
	var global atomic.Int64
	perModelHeld := make([]atomic.Int64, len(models))
	var violations atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(seed int64) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(seed))
			for i := 0; i < rounds; i++ {
				idx := rng.Intn(len(models) + 1) // len(models) = global-only
				var ms *routedModelSlots
				if idx < len(models) {
					ms = models[idx]
				}
				ctx, cancel := context.WithCancel(context.Background())
				if rng.Intn(4) == 0 {
					go func(d time.Duration) { time.Sleep(d); cancel() }(time.Duration(rng.Intn(1500)) * time.Microsecond)
				}
				rel, ok := acq(p, ctx, ms, rng.Intn(5) != 0)
				if ok {
					if global.Add(1) > globalCap {
						violations.Add(1)
					}
					if ms != nil && perModelHeld[idx].Add(1) > perModel {
						violations.Add(1)
					}
					time.Sleep(time.Duration(rng.Intn(800)) * time.Microsecond)
					if ms != nil {
						perModelHeld[idx].Add(-1)
					}
					global.Add(-1)
					rel()
					if rng.Intn(3) == 0 {
						rel() // double release must be harmless
					}
				}
				cancel()
			}
		}(int64(w))
	}
	wg.Wait()
	if v := violations.Load(); v != 0 {
		t.Fatalf("caps exceeded %d times", v)
	}
	assertPoolIdle(t, p, models...)
	s := p.snapshot()
	if s.outcomes[routedSlotQueueOutcomeGranted] != s.waitCount {
		t.Fatalf("every queued grant must record a wait: granted %d, waits %d", s.outcomes[routedSlotQueueOutcomeGranted], s.waitCount)
	}
}

func TestRoutedSlotPoolMetricsText(t *testing.T) {
	p := newRoutedSlotPool(2, time.Second, 4)
	txt := p.prometheus()
	for _, want := range []string{
		"gateway_routed_slot_queue_enabled 1",
		"gateway_routed_slot_queue_depth 0",
		`gateway_routed_slot_queue_total{outcome="queue_full"} 0`,
		`gateway_routed_slot_queue_wait_ms_bucket{le="+Inf"} 0`,
		"gateway_routed_slot_queue_wait_ms_count 0",
	} {
		if !strings.Contains(txt, want) {
			t.Fatalf("metrics missing %q:\n%s", want, txt)
		}
	}
	var nilPool *routedSlotPool
	if nilPool.prometheus() != "" || nilPool.queueEnabled() {
		t.Fatal("nil pool must be inert")
	}
}

func TestRoutedSlotRetryAfterOnlyWhenQueueEnabled(t *testing.T) {
	m := &routerBackendManager{slots: newRoutedSlotPool(1, 0, 0)}
	rec := &headerRecorder{h: http.Header{}}
	m.setRoutedSlotRetryAfter(rec, "routed_backend_busy")
	if rec.h.Get("Retry-After") != "" {
		t.Fatal("queue off must not add Retry-After")
	}
	m.slots = newRoutedSlotPool(1, 2500*time.Millisecond, 4)
	m.setRoutedSlotRetryAfter(rec, "account_concurrency_exceeded")
	if rec.h.Get("Retry-After") != "" {
		t.Fatal("account refusals keep their own headers")
	}
	m.setRoutedSlotRetryAfter(rec, "routed_backend_busy")
	if got := rec.h.Get("Retry-After"); got != "3" {
		t.Fatalf("Retry-After = %q, want 3", got)
	}
}

type headerRecorder struct{ h http.Header }

func (r *headerRecorder) Header() http.Header         { return r.h }
func (r *headerRecorder) Write(b []byte) (int, error) { return len(b), nil }
func (r *headerRecorder) WriteHeader(int)             {}

func TestAcquireSlotsReleasesAccountSlotOnQueueRefusal(t *testing.T) {
	m := &routerBackendManager{slots: newRoutedSlotPool(1, 20*time.Millisecond, 4), acctInFlight: map[string]int{}}
	st := buildRouterBackendState([]config.RouterBackendModelConfig{{ID: "m"}}, 1, nil, 1, time.Second, 0, "", 0, time.Time{})
	m.state.Store(st)
	hold, code, ok, _ := m.acquireSlots(context.Background(), "m", "acct_a", 4, routedSlotWait{allow: true, key: "acct_a"})
	if !ok || code != "" {
		t.Fatalf("first acquire: %v %q", ok, code)
	}
	if _, code, ok, _ := m.acquireSlots(context.Background(), "m", "acct_b", 4, routedSlotWait{allow: true, key: "acct_b"}); ok || code != "routed_backend_busy" {
		t.Fatalf("queued acquire must time out busy, got %v %q", ok, code)
	}
	m.acctMu.Lock()
	if _, held := m.acctInFlight["acct_b"]; held {
		m.acctMu.Unlock()
		t.Fatal("account slot leaked after queue timeout")
	}
	m.acctMu.Unlock()
	hold()
	m.acctMu.Lock()
	n := len(m.acctInFlight)
	m.acctMu.Unlock()
	if n != 0 {
		t.Fatalf("account slots leaked: %d", n)
	}
	assertPoolIdle(t, m.slots, st.modelSlots["m"])
}

func TestRouterStateReloadKeepsModelSlots(t *testing.T) {
	st := buildRouterBackendState([]config.RouterBackendModelConfig{{ID: "a"}, {ID: "b"}}, 2, nil, 1, time.Second, 0, "", 0, time.Time{})
	next := buildRouterBackendState([]config.RouterBackendModelConfig{{ID: "a"}, {ID: "c"}}, 2, st.modelSlots, 1, time.Second, 0, "", 0, time.Time{})
	if next.modelSlots["a"] != st.modelSlots["a"] {
		t.Fatal("a kept model must keep its slot counter across reloads")
	}
	if next.modelSlots["c"] == nil || next.modelSlots["c"].cap != 2 {
		t.Fatal("a new model gets a fresh counter at the per-model cap")
	}
	if _, ok := next.modelSlots["b"]; ok {
		t.Fatal("a dropped model's counter must not be carried")
	}
}

func TestRoutedChatQueuesForSlotThenServes(t *testing.T) {
	e := newUnlimitedHarness(t, 8)
	e.srv.routerBackend.slots = newRoutedSlotPool(1, 5*time.Second, 1)
	pool := e.srv.routerBackend.slots

	// Hold the only global slot directly so the harness account's own
	// concurrency limit is not what refuses the requests below.
	hold, ok := acq(pool, context.Background(), nil, false)
	if !ok {
		t.Fatal("could not take the global slot")
	}
	second := make(chan *httptestResult, 1)
	go func() {
		rec := e.do(paygTestModel, "hi", nil)
		second <- &httptestResult{code: rec.Code, retryAfter: rec.Header().Get("Retry-After")}
	}()
	waitForDepth(t, pool, 1)

	// Queue full: refused at once with Retry-After.
	rec := e.do(paygTestModel, "hi", nil)
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "routed_backend_busy") {
		t.Fatalf("full queue: %d %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Retry-After"); got != "5" {
		t.Fatalf("full queue Retry-After = %q, want 5", got)
	}

	hold()
	if res := <-second; res.code != http.StatusOK {
		t.Fatalf("queued request must be served once the slot frees, got %d", res.code)
	}
	assertPoolIdle(t, pool)
	e.srv.routerBackend.acctMu.Lock()
	n := len(e.srv.routerBackend.acctInFlight)
	e.srv.routerBackend.acctMu.Unlock()
	if n != 0 {
		t.Fatalf("account slots leaked: %d", n)
	}
}

type httptestResult struct {
	code       int
	retryAfter string
}

func TestRoutedChatQueueClientDisconnectReleasesPlace(t *testing.T) {
	e := newUnlimitedHarness(t, 8)
	e.srv.routerBackend.slots = newRoutedSlotPool(1, 5*time.Second, 4)
	pool := e.srv.routerBackend.slots

	first := make(chan int, 1)
	go func() { first <- e.do(paygTestModel, "block", nil).Code }()
	<-e.started

	ctx, cancel := context.WithCancel(context.Background())
	gone := make(chan int, 1)
	go func() { gone <- e.doCtx(ctx, paygTestModel, "hi", nil).Code }()
	waitForDepth(t, pool, 1)
	cancel()
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Fatal("disconnected waiter did not return")
	}
	waitForDepth(t, pool, 0)
	e.mu.Lock()
	admits := e.admits
	e.mu.Unlock()
	if admits != 0 {
		t.Fatalf("a disconnected waiter must never reach admission, admits=%d", admits)
	}
	close(e.release)
	if code := <-first; code != http.StatusOK {
		t.Fatalf("first: %d", code)
	}
	assertPoolIdle(t, pool)
	if s := pool.snapshot(); s.outcomes[routedSlotQueueOutcomeCancelled] != 1 {
		t.Fatalf("cancel not counted: %+v", s.outcomes)
	}
}

func TestRoutedChatQueueOffKeepsInstant429(t *testing.T) {
	e := newUnlimitedHarness(t, 8)
	e.srv.routerBackend.slots = newRoutedSlotPool(1, 0, 0)
	first := make(chan int, 1)
	go func() { first <- e.do(paygTestModel, "block", nil).Code }()
	<-e.started
	start := time.Now()
	rec := e.do(paygTestModel, "hi", nil)
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "routed_backend_busy") {
		t.Fatalf("queue off: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Retry-After") != "" {
		t.Fatal("queue off must keep today's response (no Retry-After)")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("queue off must refuse at once")
	}
	close(e.release)
	<-first
	assertPoolIdle(t, e.srv.routerBackend.slots)
}

// TestUnlimitedQueuesForGlobalSlotAfterReleasingLease covers the #335 slow
// lane shape: an Unlimited request gives back its general lease, wins an
// Unlimited slot, then waits in the routed queue for a global slot.
func TestUnlimitedQueuesForGlobalSlotAfterReleasingLease(t *testing.T) {
	e := newUnlimitedHarness(t, 8)
	e.srv.routerBackend.slots = newRoutedSlotPool(1, 5*time.Second, 4)
	pool := e.srv.routerBackend.slots

	payg := make(chan int, 1)
	go func() { payg <- e.do(paygTestModel, "block", nil).Code }()
	<-e.started

	unl := make(chan int, 1)
	go func() { unl <- e.do(unlimitedTestModel, "hi", nil).Code }()
	// It first queues for its general lease (global full), so release the
	// PAYG holder only after it is waiting.
	waitForDepth(t, pool, 1)
	close(e.release)
	if code := <-payg; code != http.StatusOK {
		t.Fatalf("payg: %d", code)
	}
	if code := <-unl; code != http.StatusOK {
		t.Fatalf("unlimited request must be served after queueing, got %d", code)
	}
	assertPoolIdle(t, pool)
	if n := e.srv.unlimitedSlots.inFlight("acct_unlimited"); n != 0 {
		t.Fatalf("unlimited slots leaked: %d", n)
	}
}

func TestRoutedSlotPoolPerAccountWaiterBound(t *testing.T) {
	p := newRoutedSlotPool(1, 5*time.Second, 16)
	ms := newRoutedModelSlots(8)
	hold, _ := acq(p, context.Background(), ms, true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan bool, routedSlotQueuePerKeyWaiters)
	for i := 0; i < routedSlotQueuePerKeyWaiters; i++ {
		go func() {
			rel, ok, _ := p.acquire(ctx, ms, routedSlotWait{allow: true, key: "acct_a"})
			if ok {
				rel()
			}
			done <- ok
		}()
		waitForDepth(t, p, i+1)
	}
	if _, ok, waited := p.acquire(ctx, ms, routedSlotWait{allow: true, key: "acct_a"}); ok || waited {
		t.Fatal("an account past its waiter bound must be refused without queueing")
	}
	if s := p.snapshot(); s.outcomes[routedSlotQueueOutcomeKeyFull] != 1 {
		t.Fatalf("account_queue_full not counted: %+v", s.outcomes)
	}
	// Another account still queues.
	other := make(chan bool, 1)
	go func() {
		rel, ok, _ := p.acquire(ctx, ms, routedSlotWait{allow: true, key: "acct_b"})
		if ok {
			rel()
		}
		other <- ok
	}()
	waitForDepth(t, p, routedSlotQueuePerKeyWaiters+1)
	hold()
	for i := 0; i < routedSlotQueuePerKeyWaiters; i++ {
		if !<-done {
			t.Fatal("queued waiter must be granted")
		}
	}
	if !<-other {
		t.Fatal("other account's waiter must be granted")
	}
	assertPoolIdle(t, p, ms)
	p.mu.Lock()
	keys, bytes := len(p.keyWaiters), p.queuedBytes
	p.mu.Unlock()
	if keys != 0 || bytes != 0 {
		t.Fatalf("per-key or byte counts leaked: keys %d bytes %d", keys, bytes)
	}
}

func TestRoutedSlotPoolQueuedBytesBound(t *testing.T) {
	p := newRoutedSlotPool(1, 50*time.Millisecond, 16)
	ms := newRoutedModelSlots(8)
	hold, _ := acq(p, context.Background(), ms, true)
	if _, ok, waited := p.acquire(context.Background(), ms, routedSlotWait{allow: true, bytes: routedSlotQueueMaxBytes + 1}); ok || waited {
		t.Fatal("a body over the queued-bytes bound must not queue")
	}
	if _, ok, waited := p.acquire(context.Background(), ms, routedSlotWait{allow: true, bytes: routedSlotQueueMaxWaiterBytes + 1}); ok || waited {
		t.Fatal("a body over the per-request bound must not queue")
	}
	if _, ok, waited := p.acquire(context.Background(), ms, routedSlotWait{allow: true, bytes: 1024}); ok || !waited {
		t.Fatal("a small body must queue (and time out here)")
	}
	if s := p.snapshot(); s.outcomes[routedSlotQueueOutcomeBytesFull] != 2 || s.outcomes[routedSlotQueueOutcomeKeyFull] != 0 {
		t.Fatalf("bytes_full not counted apart: %+v", s.outcomes)
	}
	hold()
	assertPoolIdle(t, p, ms)
	p.mu.Lock()
	bytes := p.queuedBytes
	p.mu.Unlock()
	if bytes != 0 {
		t.Fatalf("queued bytes leaked: %d", bytes)
	}
}

func TestRoutedSlotPoolResumedRequestsGoFirstInOrder(t *testing.T) {
	p := newRoutedSlotPool(1, 5*time.Second, 16)
	ms := newRoutedModelSlots(8)
	hold, _ := acq(p, context.Background(), ms, true)
	order := make(chan string, 4)
	start := func(tag string, resume bool) {
		go func() {
			rel, ok, _ := p.acquire(context.Background(), ms, routedSlotWait{allow: true, resume: resume})
			if !ok {
				order <- "refused:" + tag
				return
			}
			order <- tag
			rel()
		}()
	}
	start("new1", false)
	waitForDepth(t, p, 1)
	start("resume1", true)
	waitForDepth(t, p, 2)
	start("resume2", true)
	waitForDepth(t, p, 3)
	start("new2", false)
	waitForDepth(t, p, 4)
	hold()
	for _, want := range []string{"resume1", "resume2", "new1", "new2"} {
		if got := <-order; got != want {
			t.Fatalf("order: got %q, want %q", got, want)
		}
	}
	assertPoolIdle(t, p, ms)
}

func TestRoutedSlotPoolDrainRefusesWaiters(t *testing.T) {
	p := newRoutedSlotPool(1, 10*time.Second, 16)
	ms := newRoutedModelSlots(8)
	hold, _ := acq(p, context.Background(), ms, true)
	res := make(chan bool, 1)
	go func() {
		_, ok := acq(p, context.Background(), ms, true)
		res <- ok
	}()
	waitForDepth(t, p, 1)
	start := time.Now()
	p.beginDrain()
	p.beginDrain() // idempotent
	if <-res {
		t.Fatal("a drained waiter must be refused")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("drain must wake waiters at once")
	}
	if _, ok, waited := p.acquire(context.Background(), ms, routedSlotWait{allow: true}); ok || waited {
		t.Fatal("nothing may queue after drain starts")
	}
	hold()
	// Free slots are still served while the HTTP drain runs.
	rel, ok := acq(p, context.Background(), ms, true)
	if !ok {
		t.Fatal("a free slot must still be granted during drain")
	}
	rel()
	assertPoolIdle(t, p, ms)
	if s := p.snapshot(); s.outcomes[routedSlotQueueOutcomeDrained] != 2 || s.outcomes[routedSlotQueueOutcomeNoWait] != 0 {
		t.Fatalf("drain outcomes: %+v", s.outcomes)
	}
	m := &routerBackendManager{slots: p}
	rec := &headerRecorder{h: http.Header{}}
	m.setRoutedSlotRetryAfter(rec, "routed_backend_busy")
	if got := rec.h.Get("Retry-After"); got != "1" {
		t.Fatalf("drain Retry-After = %q, want 1", got)
	}
}

func TestRoutedSlotMetricsSilentWhenQueueOff(t *testing.T) {
	if txt := newRoutedSlotPool(4, 0, 0).prometheus(); txt != "" {
		t.Fatalf("queue off must add nothing to /metrics, got:\n%s", txt)
	}
}

func TestRoutedSlotWaitFor(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	if w := (&Server{}).routedSlotWaitFor(r, "acct_a", false, 100); w.allow {
		t.Fatal("no router backend: never wait")
	}
	if w := (&Server{routerBackend: &routerBackendManager{slots: newRoutedSlotPool(4, 0, 0)}}).routedSlotWaitFor(r, "acct_a", false, 100); w.allow {
		t.Fatal("queue off: never wait")
	}
	s := &Server{routerBackend: &routerBackendManager{slots: newRoutedSlotPool(4, time.Second, 8)}}
	if w := s.routedSlotWaitFor(r, "acct_a", false, 100); !w.allow || w.key != "acct_a" || w.bytes != 100 {
		t.Fatalf("a normal request must wait keyed by account: %+v", w)
	}
	if w := s.routedSlotWaitFor(r, "acct_a", true, 100); w.allow {
		t.Fatal("spillover must not wait")
	}
	if w := s.routedSlotWaitFor(r, "demo:1.2.3.4", false, 100); w.allow {
		t.Fatal("demo subjects must not wait")
	}
	if w := s.routedSlotWaitFor(r, "", false, 100); w.allow {
		t.Fatal("an anonymous subject must not wait")
	}
	ledgerCtx, _ := withFallbackAttemptLedger(r.Context())
	if w := s.routedSlotWaitFor(r.WithContext(ledgerCtx), "acct_a", false, 100); w.allow {
		t.Fatal("a non-final models[] fallback candidate must not wait")
	}
}

// TestRoutedChatProbePathNeverWaits: an over-cap account probing for an
// Unlimited slot must not sit in the routed queue holding its probe.
func TestRoutedChatProbePathNeverWaits(t *testing.T) {
	e := newUnlimitedHarness(t, 1)
	e.srv.routerBackend.slots = newRoutedSlotPool(1, 5*time.Second, 4)
	first := make(chan int, 1)
	go func() { first <- e.do(paygTestModel, "block", nil).Code }()
	<-e.started
	start := time.Now()
	rec := e.do(paygTestModel, "hi", nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("over-cap request: %d %s", rec.Code, rec.Body.String())
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("an over-cap probe must refuse at once, not wait in the queue")
	}
	if _, d, _ := poolCounts(e.srv.routerBackend.slots); d != 0 {
		t.Fatal("the probe path must never enqueue")
	}
	close(e.release)
	<-first
	assertPoolIdle(t, e.srv.routerBackend.slots)
}

func TestRoutedSlotQueuePerKeyMaxBytes(t *testing.T) {
	p := newRoutedSlotPool(1, 2*time.Second, 32)
	hold, ok, _ := p.acquire(context.Background(), nil, routedSlotWait{})
	if !ok {
		t.Fatal("expected initial slot")
	}
	defer hold()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const bodySize = routedSlotQueueMaxWaiterBytes // 4 MiB
	allowed := int(routedSlotQueuePerKeyMaxBytes / bodySize)
	var wg sync.WaitGroup
	for i := 0; i < allowed; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _, _ = p.acquire(ctx, nil, routedSlotWait{allow: true, key: "acct-heavy", bytes: bodySize})
		}()
	}
	waitForDepth(t, p, allowed)

	// Next max-size waiter from the same account must be refused with bytes_full,
	// while a different account still fits.
	if _, gotOK, _ := p.acquire(ctx, nil, routedSlotWait{allow: true, key: "acct-heavy", bytes: bodySize}); gotOK {
		t.Fatal("expected per-key byte cap refusal")
	}
	if snap := p.snapshot(); snap.outcomes[routedSlotQueueOutcomeBytesFull] != 1 {
		t.Fatalf("bytes_full=%d want 1", snap.outcomes[routedSlotQueueOutcomeBytesFull])
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _, _ = p.acquire(ctx, nil, routedSlotWait{allow: true, key: "acct-other", bytes: bodySize})
	}()
	waitForDepth(t, p, allowed+1)
	cancel()
	wg.Wait()
	if snap := p.snapshot(); snap.depth != 0 {
		t.Fatalf("depth=%d want 0 after cancel", snap.depth)
	}
}
