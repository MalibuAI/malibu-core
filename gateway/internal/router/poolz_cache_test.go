package router

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const poolzOKBody = `{"pool":[{"model_id":"llama","state":"ready","slots_free":1,"slots_total":2,"max_context_tokens":8192}],"summary":{"total_providers":1,"ready":1,"total_slots":2,"free_slots":1}}`

type poolzFake struct {
	calls  atomic.Int64
	fail   atomic.Bool
	status atomic.Int64                  // failure status code (default 500)
	block  atomic.Pointer[chan struct{}] // when set, each /poolz call waits on it
}

// setBlock makes later /poolz calls wait until the returned channel closes.
func (f *poolzFake) setBlock() chan struct{} {
	ch := make(chan struct{})
	f.block.Store(&ch)
	return ch
}

func (f *poolzFake) client() *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/poolz") {
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{}`), nil
		}
		f.calls.Add(1)
		if block := f.block.Load(); block != nil {
			select {
			case <-*block:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		if f.fail.Load() {
			code := int(f.status.Load())
			if code == 0 {
				code = http.StatusInternalServerError
			}
			return responseWithBody(code, nil, `down`), nil
		}
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, poolzOKBody), nil
	})}
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func newPoolzCacheServer(t *testing.T, fake *poolzFake) (*Server, http.Handler, *fakeClock) {
	t.Helper()
	clock := &fakeClock{now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
	var srv *Server
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.OperatorURL = "http://operator.test"
	}, WithHTTPClient(fake.client()), WithNow(clock.Now), func(s *Server) { srv = s })
	return srv, h, clock
}

// waitPoolzFlight waits for the shared /poolz fetch in progress, if any.
func waitPoolzFlight(t *testing.T, srv *Server) {
	t.Helper()
	srv.mu.RLock()
	f := srv.poolzFlight
	srv.mu.RUnlock()
	if f == nil {
		return
	}
	select {
	case <-f.done:
	case <-time.After(5 * time.Second):
		t.Fatal("shared /poolz fetch did not finish")
	}
}

func TestPoolzServesLastGoodAnswerWithinStaleWindow(t *testing.T) {
	fake := &poolzFake{}
	srv, _, clock := newPoolzCacheServer(t, fake)
	ctx := context.Background()
	good, err := srv.statusFromPoolz(ctx)
	if err != nil || len(good.Models) != 1 {
		t.Fatalf("first fetch: %+v %v", good, err)
	}
	fake.fail.Store(true)
	clock.Advance(poolzFreshTTL + time.Second)
	got, err := srv.statusFromPoolz(ctx)
	if err != nil || len(got.Models) != 1 || got.Models[0].ID != good.Models[0].ID {
		t.Fatalf("after failure got %+v, %v; want last good answer", got, err)
	}
	waitPoolzFlight(t, srv)
	if srv.poolzFetchErrors.Load() != 1 || srv.poolzStaleServed.Load() != 1 {
		t.Fatalf("failures=%d stale=%d", srv.poolzFetchErrors.Load(), srv.poolzStaleServed.Load())
	}
	// Inside the backoff: no new fetch, still the last good answer.
	calls := fake.calls.Load()
	if _, err := srv.statusFromPoolz(ctx); err != nil || fake.calls.Load() != calls {
		t.Fatalf("backoff: err=%v calls %d -> %d", err, calls, fake.calls.Load())
	}
	if got := srv.poolzStaleServed.Load(); got != 2 {
		t.Fatalf("stale served = %d after two stale answers, want 2", got)
	}
	// After the backoff it retries, and recovers when the coordinator does.
	clock.Advance(poolzFailureBackoff)
	fake.fail.Store(false)
	_, err = srv.statusFromPoolz(ctx)
	waitPoolzFlight(t, srv)
	if err != nil || fake.calls.Load() != calls+1 {
		t.Fatalf("retry after backoff: err=%v calls %d -> %d", err, calls, fake.calls.Load())
	}
	srv.mu.RLock()
	failedAt := srv.poolz.failedAt
	srv.mu.RUnlock()
	if !failedAt.IsZero() {
		t.Fatal("a good fetch must clear the failure state")
	}
	// The retry caller also got the last good answer while the refresh ran:
	// three stale answers in all, one count each.
	if got := srv.poolzStaleServed.Load(); got != 3 {
		t.Fatalf("stale served = %d after recovery, want 3", got)
	}
	if _, err := srv.statusFromPoolz(ctx); err != nil || srv.poolzStaleServed.Load() != 3 {
		t.Fatalf("a fresh answer must not count as stale: err=%v stale=%d", err, srv.poolzStaleServed.Load())
	}
}

func TestPoolzStaleAnswerExpires(t *testing.T) {
	fake := &poolzFake{}
	srv, _, clock := newPoolzCacheServer(t, fake)
	ctx := context.Background()
	if _, err := srv.statusFromPoolz(ctx); err != nil {
		t.Fatal(err)
	}
	fake.fail.Store(true)
	clock.Advance(poolzStaleServeWindow)
	if _, err := srv.statusFromPoolz(ctx); err == nil {
		t.Fatal("an answer as old as the stale window must not stand in for a failed fetch")
	}
	// Within the backoff the error is returned without another fetch.
	calls := fake.calls.Load()
	if _, err := srv.statusFromPoolz(ctx); err == nil || fake.calls.Load() != calls {
		t.Fatalf("backoff without a good answer: err=%v calls %d -> %d", err, calls, fake.calls.Load())
	}
}

func TestPoolzNoGoodAnswerFailsClosed(t *testing.T) {
	fake := &poolzFake{}
	fake.fail.Store(true)
	srv, _, clock := newPoolzCacheServer(t, fake)
	if _, err := srv.statusFromPoolz(context.Background()); err == nil {
		t.Fatal("cold cache with a failing coordinator must return an error")
	}
	clock.Advance(poolzFailureBackoff)
	fake.fail.Store(false)
	if _, err := srv.statusFromPoolz(context.Background()); err != nil {
		t.Fatalf("recovery: %v", err)
	}
}

func TestPoolzCallerCancellationIsNotACoordinatorFailure(t *testing.T) {
	fake := &poolzFake{}
	block := fake.setBlock()
	srv, _, _ := newPoolzCacheServer(t, fake)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := srv.statusFromPoolz(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want context.Canceled", err)
	}
	if srv.poolzFetchErrors.Load() != 0 {
		t.Fatal("a cancelled caller was counted as a coordinator failure")
	}
	close(block)
	if _, err := srv.statusFromPoolz(context.Background()); err != nil {
		t.Fatalf("next caller must fetch, not back off: %v", err)
	}
}

func TestPoolzConcurrentCallersShareOneFetch(t *testing.T) {
	fake := &poolzFake{}
	srv, _, clock := newPoolzCacheServer(t, fake)
	if _, err := srv.statusFromPoolz(context.Background()); err != nil {
		t.Fatal(err)
	}
	clock.Advance(poolzFreshTTL)
	block := fake.setBlock()
	started := make(chan struct{})
	go func() {
		close(started)
		_, _ = srv.statusFromPoolz(context.Background())
	}()
	<-started
	deadline := time.Now().Add(5 * time.Second)
	for fake.calls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	// With a fetch in flight and a last good answer on hand, other callers
	// answer at once without a second fetch.
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got, err := srv.statusFromPoolz(context.Background()); err != nil || len(got.Models) != 1 {
				t.Errorf("concurrent caller: %+v %v", got, err)
			}
		}()
	}
	wg.Wait()
	if fake.calls.Load() != 2 {
		t.Fatalf("%d /poolz calls, want 2 (initial + one refresh)", fake.calls.Load())
	}
	close(block)
}

func TestStatusEndpointKeepsLastGoodAnswerOnPoolzFailure(t *testing.T) {
	fake := &poolzFake{}
	_, h, clock := newPoolzCacheServer(t, fake)
	_ = assertStatus(t, h, http.MethodGet, "/v1/status", "", "", "", http.StatusOK)
	fake.fail.Store(true)
	clock.Advance(poolzFreshTTL)
	resp := assertStatus(t, h, http.MethodGet, "/v1/status", "", "", "", http.StatusOK)
	if strings.Contains(resp.Body.String(), `"status":"down"`) {
		t.Fatalf("a single /poolz failure turned status down: %s", resp.Body.String())
	}
}

func TestPoolzCacheMetrics(t *testing.T) {
	fake := &poolzFake{}
	srv, _, _ := newPoolzCacheServer(t, fake)
	srv.poolzFetchErrors.Store(3)
	srv.poolzStaleServed.Store(7)
	out := srv.poolzCachePrometheus()
	for _, want := range []string{"gateway_poolz_fetch_errors_total 3", "gateway_poolz_stale_served_total 7"} {
		if !strings.Contains(out, want) {
			t.Fatalf("metrics missing %q:\n%s", want, out)
		}
	}
}

func TestPoolzWaiterHonoursItsOwnDeadlineWhileTheFetchHangs(t *testing.T) {
	fake := &poolzFake{}
	defer close(fake.setBlock())
	srv, _, _ := newPoolzCacheServer(t, fake)
	// A patient caller starts the shared fetch, which hangs.
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = srv.statusFromPoolz(ctx)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for fake.calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := srv.statusFromPoolz(ctx)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Fatalf("waiter returned %v after %v; want its own deadline", err, time.Since(start))
	}
	if fake.calls.Load() != 1 {
		t.Fatalf("%d fetches; waiters must share the one in flight", fake.calls.Load())
	}
}

func TestPoolzSharedFetchIsBoundedAndRecorded(t *testing.T) {
	fake := &poolzFake{}
	defer close(fake.setBlock())
	srv, _, _ := newPoolzCacheServer(t, fake)
	srv.poolzFetchTimeout = 150 * time.Millisecond
	// The caller that started the fetch leaves at once; the fetch must still
	// end (at its own bound) and be recorded as a coordinator failure.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _ = srv.statusFromPoolz(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for srv.poolzFetchErrors.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if srv.poolzFetchErrors.Load() != 1 {
		t.Fatal("a hung fetch was not bounded and recorded as a failure")
	}
	// Inside the backoff the recorded error is returned without a new fetch.
	if _, err := srv.statusFromPoolz(context.Background()); err == nil || fake.calls.Load() != 1 {
		t.Fatalf("after a recorded failure: err=%v calls=%d", err, fake.calls.Load())
	}
}

func TestPoolzOperatorKeyRejectionIsNotServedStale(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		fake := &poolzFake{}
		srv, _, clock := newPoolzCacheServer(t, fake)
		if _, err := srv.statusFromPoolz(context.Background()); err != nil {
			t.Fatal(err)
		}
		fake.fail.Store(true)
		fake.status.Store(int64(code))
		clock.Advance(poolzFreshTTL)
		// The caller that starts the refresh may get the last good answer;
		// once the coordinator has refused the key, nobody does.
		_, _ = srv.statusFromPoolz(context.Background())
		waitPoolzFlight(t, srv)
		if _, err := srv.statusFromPoolz(context.Background()); err == nil {
			t.Fatalf("%d: a rejected operator key must fail closed, not serve the last good answer", code)
		}
	}
}

func TestPoolzFetchPanicBecomesAnError(t *testing.T) {
	var srv *Server
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.OperatorURL = "http://operator.test"
	}, WithHTTPClient(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		panic("boom")
	})}), func(s *Server) { srv = s })
	_ = h
	if _, err := srv.statusFromPoolz(context.Background()); err == nil || !strings.Contains(err.Error(), "panicked") {
		t.Fatalf("got %v, want a recovered panic error", err)
	}
	if srv.poolzFetchErrors.Load() != 1 {
		t.Fatal("a panicking fetch was not recorded as a failure")
	}
}
