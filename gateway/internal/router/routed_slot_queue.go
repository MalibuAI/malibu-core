package router

import (
	"container/list"
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Routed-backend concurrency slots (SPEC-006-R030 item 5).
//
// routedSlotPool owns the global routed slot count and the per-model counts
// (routedModelSlots, carried across catalog reloads by routerBackendState).
// Every count is guarded by the one pool mutex, so a request takes its global
// and model slot together or not at all.
//
// With router_backend.slot_queue_max_wait_ms and slot_queue_max_depth both
// above 0, a request that finds no free slot waits in one FIFO list for up to
// the max wait. Whenever a slot frees, the list is walked from the front and
// every waiter whose model has a free slot is granted while global slots
// remain. Waiters of one model are therefore served in arrival order, and a
// waiter whose model is full never blocks a later waiter of another model.
//
// Invariant (holds whenever mu is released): no queued waiter could be
// granted. A new arrival that finds its slots free therefore never overtakes
// a waiter that could have used them.
//
// With either setting at 0 (the default) nothing waits: a request without a
// free slot is refused at once, exactly as before the queue existed.
type routedSlotPool struct {
	mu          sync.Mutex
	globalCap   int
	globalInUse int
	maxWait     time.Duration
	maxDepth    int
	waiters     list.List // of *routedSlotWaiter, oldest first
	keyWaiters  map[string]int
	keyBytes    map[string]int64
	queuedBytes int64
	// drainCh closes on SIGTERM: waiters give up and nothing new queues, so
	// clients retry against the next colour instead of starting work here.
	drainCh  chan struct{}
	draining bool

	// Metrics, guarded by mu.
	outcomes     map[string]int64
	waitBuckets  []int64 // cumulative counts per routedSlotQueueWaitBucketsMS, then +Inf
	waitCount    int64
	waitSumMS    int64
	maxDepthSeen int
}

// routedModelSlots is one model's slot count. Its fields are guarded by the
// owning routedSlotPool's mu.
type routedModelSlots struct {
	cap   int
	inUse int
}

type routedSlotWaiter struct {
	ms      *routedModelSlots
	key     string
	bytes   int64
	resume  bool
	ready   chan struct{} // closed once granted
	granted bool
	elem    *list.Element
}

const (
	routedSlotQueueOutcomeGranted   = "granted"
	routedSlotQueueOutcomeTimeout   = "timeout"
	routedSlotQueueOutcomeCancelled = "cancelled"
	routedSlotQueueOutcomeFull      = "queue_full"
	// routedSlotQueueOutcomeKeyFull: the caller's account already has
	// routedSlotQueuePerKeyWaiters places.
	routedSlotQueueOutcomeKeyFull = "account_queue_full"
	// routedSlotQueueOutcomeNoWait: no free slot and this request may not
	// wait (spillover, a non-final fallback candidate, demo or capped
	// accounts, a gone client). Counted only while the queue is enabled.
	routedSlotQueueOutcomeNoWait  = "refused_no_wait"
	routedSlotQueueOutcomeDrained = "drained"
	// routedSlotQueueOutcomeBytesFull: the body is too large to queue, or
	// the queued bodies are at routedSlotQueueMaxBytes.
	routedSlotQueueOutcomeBytesFull = "bytes_full"

	// Config bounds (validated in config.Validate as well).
	routedSlotQueueMaxWaitCap  = 30 * time.Second
	routedSlotQueueMaxDepthCap = 512
	// routedSlotQueuePerKeyWaiters bounds one account's waiters, so no single
	// account can fill the queue.
	routedSlotQueuePerKeyWaiters = 8
	// routedSlotQueueMaxBytes bounds the request bodies queued requests keep
	// in memory while they wait.
	routedSlotQueueMaxBytes = 256 << 20
	// routedSlotQueuePerKeyMaxBytes bounds one account's queued body bytes,
	// preventing a small number of accounts sending max-size bodies from
	// exhausting the global byte budget after raising per-key waiter count.
	routedSlotQueuePerKeyMaxBytes = 8 << 20
	// routedSlotQueueMaxWaiterBytes: larger request bodies never queue, so a
	// few huge requests cannot take the whole byte budget.
	routedSlotQueueMaxWaiterBytes = 4 << 20
)

// routedSlotWait says whether and how one acquire may wait.
type routedSlotWait struct {
	allow bool
	key   string // per-account waiter bound; "" = no per-key bound
	bytes int64  // request bytes held while waiting
	// resume marks a request that already held a slot and gave it back
	// (Unlimited handoff, slow-lane pace). It queues ahead of requests that
	// never held one, behind earlier resumed requests.
	resume bool
}

var routedSlotQueueWaitBucketsMS = []int64{10, 50, 100, 250, 500, 1000, 2500, 5000, 10000, 30000}

func newRoutedModelSlots(capacity int) *routedModelSlots {
	return &routedModelSlots{cap: max(capacity, 1)}
}

func newRoutedSlotPool(globalCap int, maxWait time.Duration, maxDepth int) *routedSlotPool {
	if maxWait < 0 {
		maxWait = 0
	}
	if maxWait > routedSlotQueueMaxWaitCap {
		maxWait = routedSlotQueueMaxWaitCap
	}
	if maxDepth < 0 {
		maxDepth = 0
	}
	if maxDepth > routedSlotQueueMaxDepthCap {
		maxDepth = routedSlotQueueMaxDepthCap
	}
	p := &routedSlotPool{
		globalCap: max(globalCap, 1),
		maxWait:   maxWait,
		maxDepth:  maxDepth,
		outcomes: map[string]int64{
			routedSlotQueueOutcomeGranted:   0,
			routedSlotQueueOutcomeTimeout:   0,
			routedSlotQueueOutcomeCancelled: 0,
			routedSlotQueueOutcomeFull:      0,
			routedSlotQueueOutcomeKeyFull:   0,
			routedSlotQueueOutcomeNoWait:    0,
			routedSlotQueueOutcomeDrained:   0,
			routedSlotQueueOutcomeBytesFull: 0,
		},
		drainCh:     make(chan struct{}),
		keyWaiters:  make(map[string]int),
		keyBytes:    make(map[string]int64),
		waitBuckets: make([]int64, len(routedSlotQueueWaitBucketsMS)+1),
	}
	p.waiters.Init()
	return p
}

// queueEnabled reports whether a request may wait for a slot.
func (p *routedSlotPool) queueEnabled() bool {
	return p != nil && p.maxWait > 0 && p.maxDepth > 0
}

// retryAfterSeconds is the Retry-After sent with a queue refusal: 1 while
// draining (the next colour is ready now), else the max wait rounded up.
func (p *routedSlotPool) retryAfterSeconds() int {
	if p == nil {
		return 1
	}
	p.mu.Lock()
	draining := p.draining
	p.mu.Unlock()
	if draining {
		return 1
	}
	return max(int((p.maxWait+time.Second-1)/time.Second), 1)
}

func (p *routedSlotPool) canGrantLocked(ms *routedModelSlots) bool {
	if p.globalInUse >= p.globalCap {
		return false
	}
	return ms == nil || ms.inUse < ms.cap
}

func (p *routedSlotPool) takeLocked(ms *routedModelSlots) {
	p.globalInUse++
	if ms != nil {
		ms.inUse++
	}
}

func (p *routedSlotPool) giveBackLocked(ms *routedModelSlots) {
	if p.globalInUse > 0 {
		p.globalInUse--
	}
	if ms != nil && ms.inUse > 0 {
		ms.inUse--
	}
}

// dispatchLocked grants every queued waiter that now fits, oldest first,
// restoring the invariant that no queued waiter could be granted.
func (p *routedSlotPool) dispatchLocked() {
	for e := p.waiters.Front(); e != nil && p.globalInUse < p.globalCap; {
		next := e.Next()
		w := e.Value.(*routedSlotWaiter)
		if w.ms == nil || w.ms.inUse < w.ms.cap {
			p.takeLocked(w.ms)
			p.unlinkLocked(w)
			w.granted = true
			close(w.ready)
		}
		e = next
	}
}

func (p *routedSlotPool) releaseFunc(ms *routedModelSlots) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			p.giveBackLocked(ms)
			p.dispatchLocked()
			p.mu.Unlock()
		})
	}
}

// acquire takes one global slot and, when ms is not nil, one slot of that
// model. With wait.allow and the queue enabled it waits up to maxWait in FIFO
// order; ctx ending (client disconnect) gives up the place in the queue. The
// returned release is idempotent; waited reports whether it queued. On
// refusal nothing is held.
func (p *routedSlotPool) acquire(ctx context.Context, ms *routedModelSlots, wait routedSlotWait) (release func(), ok, waited bool) {
	p.mu.Lock()
	if p.canGrantLocked(ms) {
		p.takeLocked(ms)
		p.mu.Unlock()
		return p.releaseFunc(ms), true, false
	}
	if !p.queueEnabled() {
		p.mu.Unlock()
		return nil, false, false
	}
	if p.draining {
		p.outcomes[routedSlotQueueOutcomeDrained]++
		p.mu.Unlock()
		return nil, false, false
	}
	if !wait.allow || ctx == nil || ctx.Err() != nil {
		p.outcomes[routedSlotQueueOutcomeNoWait]++
		p.mu.Unlock()
		return nil, false, false
	}
	if p.waiters.Len() >= p.maxDepth {
		p.outcomes[routedSlotQueueOutcomeFull]++
		p.mu.Unlock()
		return nil, false, false
	}
	bytes := max(wait.bytes, 0)
	if bytes > routedSlotQueueMaxWaiterBytes || p.queuedBytes+bytes > routedSlotQueueMaxBytes ||
		(wait.key != "" && p.keyBytes[wait.key]+bytes > routedSlotQueuePerKeyMaxBytes) {
		p.outcomes[routedSlotQueueOutcomeBytesFull]++
		p.mu.Unlock()
		return nil, false, false
	}
	if wait.key != "" && p.keyWaiters[wait.key] >= routedSlotQueuePerKeyWaiters {
		p.outcomes[routedSlotQueueOutcomeKeyFull]++
		p.mu.Unlock()
		return nil, false, false
	}
	w := &routedSlotWaiter{ms: ms, key: wait.key, bytes: bytes, resume: wait.resume, ready: make(chan struct{})}
	w.elem = p.enqueueLocked(w)
	if w.key != "" {
		p.keyWaiters[w.key]++
		p.keyBytes[w.key] += bytes
	}
	p.queuedBytes += bytes
	if n := p.waiters.Len(); n > p.maxDepthSeen {
		p.maxDepthSeen = n
	}
	p.mu.Unlock()

	start := time.Now()
	timer := time.NewTimer(p.maxWait)
	defer timer.Stop()
	outcome := routedSlotQueueOutcomeGranted
	select {
	case <-w.ready:
	case <-timer.C:
		outcome = routedSlotQueueOutcomeTimeout
	case <-ctx.Done():
		outcome = routedSlotQueueOutcomeCancelled
	case <-p.drainCh:
		outcome = routedSlotQueueOutcomeDrained
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if outcome != routedSlotQueueOutcomeGranted {
		if w.granted {
			// Granted while we were giving up: hand the slots straight on so
			// they never leak and the next waiter is not delayed.
			p.giveBackLocked(ms)
			p.dispatchLocked()
		} else if w.elem != nil {
			p.unlinkLocked(w)
		}
	}
	p.recordWaitLocked(outcome, time.Since(start))
	if outcome != routedSlotQueueOutcomeGranted {
		return nil, false, true
	}
	return p.releaseFunc(ms), true, true
}

// enqueueLocked appends w, or for a resumed request inserts it after the
// last resumed waiter, so resumed requests keep FIFO order among themselves.
func (p *routedSlotPool) enqueueLocked(w *routedSlotWaiter) *list.Element {
	if !w.resume {
		return p.waiters.PushBack(w)
	}
	for e := p.waiters.Front(); e != nil; e = e.Next() {
		if !e.Value.(*routedSlotWaiter).resume {
			return p.waiters.InsertBefore(w, e)
		}
	}
	return p.waiters.PushBack(w)
}

// unlinkLocked removes w from the queue and its per-key and byte counts.
func (p *routedSlotPool) unlinkLocked(w *routedSlotWaiter) {
	p.waiters.Remove(w.elem)
	w.elem = nil
	if w.key != "" {
		if n := p.keyWaiters[w.key]; n <= 1 {
			delete(p.keyWaiters, w.key)
			delete(p.keyBytes, w.key)
		} else {
			p.keyWaiters[w.key] = n - 1
			p.keyBytes[w.key] -= w.bytes
			if p.keyBytes[w.key] < 0 {
				p.keyBytes[w.key] = 0
			}
		}
	}
	p.queuedBytes -= w.bytes
	if p.queuedBytes < 0 {
		p.queuedBytes = 0
	}
}

// beginDrain refuses every current waiter and stops new ones queueing.
func (p *routedSlotPool) beginDrain() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.draining {
		return
	}
	p.draining = true
	close(p.drainCh)
}

// recordWaitLocked counts the outcome; only granted waits enter the wait
// histogram, so it answers how long admitted requests queued.
func (p *routedSlotPool) recordWaitLocked(outcome string, d time.Duration) {
	p.outcomes[outcome]++
	if outcome != routedSlotQueueOutcomeGranted {
		return
	}
	ms := d.Milliseconds()
	if ms < 0 {
		ms = 0
	}
	p.waitCount++
	p.waitSumMS += ms
	for i, le := range routedSlotQueueWaitBucketsMS {
		if ms <= le {
			p.waitBuckets[i]++
		}
	}
	p.waitBuckets[len(routedSlotQueueWaitBucketsMS)]++
}

type routedSlotPoolSnapshot struct {
	enabled      bool
	depth        int
	maxDepthSeen int
	globalInUse  int
	globalCap    int
	outcomes     map[string]int64
	waitBuckets  []int64
	waitCount    int64
	waitSumMS    int64
}

func (p *routedSlotPool) snapshot() routedSlotPoolSnapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := routedSlotPoolSnapshot{
		enabled:      p.queueEnabled(),
		depth:        p.waiters.Len(),
		maxDepthSeen: p.maxDepthSeen,
		globalInUse:  p.globalInUse,
		globalCap:    p.globalCap,
		outcomes:     make(map[string]int64, len(p.outcomes)),
		waitBuckets:  append([]int64(nil), p.waitBuckets...),
		waitCount:    p.waitCount,
		waitSumMS:    p.waitSumMS,
	}
	for k, v := range p.outcomes {
		out.outcomes[k] = v
	}
	return out
}

// prometheus renders the queue metrics. Slot use reveals load, so the caller
// serves these only to operators (privacyMetricsAllowed).
func (p *routedSlotPool) prometheus() string {
	if !p.queueEnabled() {
		return "" // queue off (or nil pool): /metrics stays as it was
	}
	s := p.snapshot()
	var b strings.Builder
	enabled := 0
	if s.enabled {
		enabled = 1
	}
	fmt.Fprintf(&b, "# HELP gateway_routed_slot_queue_enabled Whether routed requests may wait for a concurrency slot.\n# TYPE gateway_routed_slot_queue_enabled gauge\ngateway_routed_slot_queue_enabled %d\n", enabled)
	fmt.Fprintf(&b, "# HELP gateway_routed_slot_queue_depth Routed requests waiting for a concurrency slot.\n# TYPE gateway_routed_slot_queue_depth gauge\ngateway_routed_slot_queue_depth %d\n", s.depth)
	fmt.Fprintf(&b, "# HELP gateway_routed_slot_queue_depth_max Highest routed slot queue depth since start.\n# TYPE gateway_routed_slot_queue_depth_max gauge\ngateway_routed_slot_queue_depth_max %d\n", s.maxDepthSeen)
	fmt.Fprintf(&b, "# HELP gateway_routed_slots_in_use Global routed concurrency slots in use.\n# TYPE gateway_routed_slots_in_use gauge\ngateway_routed_slots_in_use %d\n", s.globalInUse)
	b.WriteString("# HELP gateway_routed_slot_queue_total Routed requests that found no free slot while the queue was enabled, by outcome (granted/timeout/cancelled = waited; a grant racing a give-up counts as the give-up; immediate grants are not counted).\n# TYPE gateway_routed_slot_queue_total counter\n")
	for _, k := range []string{routedSlotQueueOutcomeGranted, routedSlotQueueOutcomeTimeout, routedSlotQueueOutcomeCancelled, routedSlotQueueOutcomeFull, routedSlotQueueOutcomeKeyFull, routedSlotQueueOutcomeNoWait, routedSlotQueueOutcomeDrained, routedSlotQueueOutcomeBytesFull} {
		fmt.Fprintf(&b, "gateway_routed_slot_queue_total{outcome=%q} %d\n", k, s.outcomes[k])
	}
	b.WriteString("# HELP gateway_routed_slot_queue_wait_ms Time routed requests that were granted a slot after queueing waited.\n# TYPE gateway_routed_slot_queue_wait_ms histogram\n")
	for i, le := range routedSlotQueueWaitBucketsMS {
		fmt.Fprintf(&b, "gateway_routed_slot_queue_wait_ms_bucket{le=%q} %d\n", strconv.FormatInt(le, 10), s.waitBuckets[i])
	}
	fmt.Fprintf(&b, "gateway_routed_slot_queue_wait_ms_bucket{le=\"+Inf\"} %d\n", s.waitBuckets[len(routedSlotQueueWaitBucketsMS)])
	fmt.Fprintf(&b, "gateway_routed_slot_queue_wait_ms_sum %d\ngateway_routed_slot_queue_wait_ms_count %d\n", s.waitSumMS, s.waitCount)
	return b.String()
}

// BeginRoutedSlotDrain is called on SIGTERM: queued routed requests are
// refused at once (429 routed_backend_busy with Retry-After) and no new
// request queues.
func (s *Server) BeginRoutedSlotDrain() {
	if s == nil || s.routerBackend == nil {
		return
	}
	s.routerBackend.slots.beginDrain()
}

// setRoutedSlotRetryAfter adds Retry-After to a routed_backend_busy slot
// refusal when the queue is enabled. With the queue off the response stays
// exactly as before.
func (m *routerBackendManager) setRoutedSlotRetryAfter(w http.ResponseWriter, code string) {
	if m == nil || code != "routed_backend_busy" || !m.slots.queueEnabled() {
		return
	}
	w.Header().Set("Retry-After", strconv.Itoa(m.slots.retryAfterSeconds()))
}
