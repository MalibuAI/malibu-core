package ws

import (
	"container/list"
	"context"
	"errors"
	"net"
	"os"
	"slices"
	"sync"
	"time"
)

// Handshake limits (SPEC-002 R-7.9.6b, R-7.9.6c, R-7.9.6d).
const (
	// handshakeFirstMessageGrace is how long a tokenless connection may hold a
	// shared handshake slot without a complete first message before the slot
	// may be reassigned to a newer connection.
	handshakeFirstMessageGrace = 2 * time.Second
	// handshakeReclaimCloseDelay is the time a connection whose slot was
	// reassigned has to send its close frame before the socket is closed.
	handshakeReclaimCloseDelay = 100 * time.Millisecond
	// handshakeCoordinatorAllowance is the time the coordinator's own work
	// during a handshake may take in total, on top of the time allowed for
	// waiting on the client. Together they are the handshake time limit.
	handshakeCoordinatorAllowance = 15 * time.Second
	// handshakeTimeoutReason is the close reason of a connection that used
	// up its handshake time.
	handshakeTimeoutReason = "handshake_timeout"
)

// providerHandshake is one connection's state between the WebSocket upgrade
// and its last handshake message: the time left for waiting on the client,
// the wall-clock limit on the whole handshake, and what the connection holds.
type providerHandshake struct {
	conn net.Conn
	// ctx is for store lookups made during the handshake. It ends when the
	// wall-clock limit passes or the handshake is released.
	ctx    context.Context
	cancel context.CancelFunc
	// clientTime is the time the coordinator will still wait for handshake
	// messages. Only the goroutine serving the connection uses it.
	clientTime time.Duration
	waitStart  time.Time
	waitIsLast bool // the current wait ends when clientTime is used up

	limit *time.Timer

	mu       sync.Mutex
	expired  bool // the wall-clock limit passed before the last message
	finished bool // the last message was read before the wall-clock limit
	released bool
	releases []func()
}

// newProviderHandshake starts the wall-clock limit. When it passes, the
// connection is closed, ctx is cancelled and everything it holds is released.
func newProviderHandshake(ctx context.Context, conn net.Conn, clientTime, coordinatorTime time.Duration) *providerHandshake {
	h := &providerHandshake{conn: conn, clientTime: clientTime}
	h.ctx, h.cancel = context.WithCancel(ctx)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.limit = time.AfterFunc(clientTime+coordinatorTime, func() {
		h.mu.Lock()
		h.expired = !h.finished
		expired := h.expired
		h.mu.Unlock()
		if !expired {
			return
		}
		_ = h.conn.Close()
		h.cancel()
		h.release()
	})
	return h
}

// onRelease registers fn to run once when the connection stops counting as a
// handshake. It runs at once if that has already happened.
func (h *providerHandshake) onRelease(fn func()) {
	h.mu.Lock()
	if !h.released {
		h.releases = append(h.releases, fn)
		h.mu.Unlock()
		return
	}
	h.mu.Unlock()
	fn()
}

// release gives back everything the connection holds and ends ctx. Only the first call has
// an effect.
func (h *providerHandshake) release() {
	h.mu.Lock()
	h.released = true
	releases := h.releases
	h.releases = nil
	h.mu.Unlock()
	h.cancel()
	for _, fn := range releases {
		fn()
	}
}

// beginWait sets the read deadline for the next handshake message: the
// per-message timeout, or the client time that is left if that is shorter.
func (h *providerHandshake) beginWait(perMessage time.Duration) {
	wait := perMessage
	h.waitIsLast = h.clientTime <= perMessage
	if h.waitIsLast {
		wait = h.clientTime
	}
	h.waitStart = time.Now()
	_ = h.conn.SetReadDeadline(h.waitStart.Add(wait))
}

// endWait charges the wait to the client time and reports whether the read
// failed because the handshake ran out of time.
func (h *providerHandshake) endWait(err error) (timedOut bool) {
	h.clientTime -= time.Since(h.waitStart)
	if err == nil {
		return false
	}
	return h.isExpired() || h.waitIsLast && errors.Is(err, os.ErrDeadlineExceeded)
}

// finishReads stops the wall-clock limit once the last handshake message has
// been read. It returns false if the limit has already closed the connection.
func (h *providerHandshake) finishReads() bool {
	h.limit.Stop()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.finished = !h.expired
	return h.finished
}

func (h *providerHandshake) isExpired() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.expired
}

// handshakeSlots is the shared pool of connections whose handshake has not
// completed. At most max slots are held at any time. A tokenless connection
// that has waited for its first message for at least grace may lose its slot
// to a newer connection; every other holder keeps its slot.
type handshakeSlots struct {
	mu    sync.Mutex
	max   int
	held  int
	grace time.Duration
	// waiting holds the slots of tokenless connections that have not yet
	// sent their first message, ordered by the time the coordinator began to
	// wait for it. The oldest is at the front, so reassignment never scans.
	waiting list.List
	// waitingBySource holds the same slots per source key, oldest first. The
	// per-source cap keeps each list to a few entries.
	waitingBySource map[string][]*handshakeSlot
}

// handshakeSlot is one connection's hold on the pool. A nil slot (a
// connection admitted through another pool) is never reassigned.
type handshakeSlot struct {
	pool   *handshakeSlots
	owner  *providerHandshake
	source string
	// The fields below are guarded by pool.mu.
	waitingSince time.Time
	elem         *list.Element
	done         bool // released or reassigned
	reassigned   bool
}

func newHandshakeSlots(limit int) *handshakeSlots {
	return &handshakeSlots{max: limit, grace: handshakeFirstMessageGrace, waitingBySource: map[string][]*handshakeSlot{}}
}

// reserve takes a slot for owner, or returns nil when none is available. With
// reclaim set and every slot held, the slot of the longest-waiting tokenless
// connection is reassigned if that wait has reached the grace; that
// connection is closed by its own goroutine.
func (p *handshakeSlots) reserve(owner *providerHandshake, source string, reclaim bool) *handshakeSlot {
	slot := &handshakeSlot{pool: p, owner: owner, source: source}
	p.mu.Lock()
	if p.held < p.max {
		p.held++
		p.mu.Unlock()
		return slot
	}
	var oldest *handshakeSlot
	if front := p.waiting.Front(); reclaim && front != nil {
		oldest = p.reassignLocked(front.Value.(*handshakeSlot))
	}
	p.mu.Unlock()
	if oldest == nil {
		return nil
	}
	oldest.endOwner()
	return slot
}

// freeOldestOfSource ends the handshake of the source's longest-waiting
// tokenless connection if that wait has reached the grace, which frees its
// slot and its place under the per-source cap.
func (p *handshakeSlots) freeOldestOfSource(source string) bool {
	p.mu.Lock()
	var oldest *handshakeSlot
	if waiting := p.waitingBySource[source]; len(waiting) > 0 {
		if oldest = p.reassignLocked(waiting[0]); oldest != nil {
			p.held--
		}
	}
	p.mu.Unlock()
	if oldest == nil {
		return false
	}
	oldest.endOwner()
	return true
}

// reassignLocked takes the slot from h if its wait has reached the grace, and
// returns nil otherwise. The caller accounts for the slot in held.
func (p *handshakeSlots) reassignLocked(h *handshakeSlot) *handshakeSlot {
	if time.Since(h.waitingSince) < p.grace {
		return nil
	}
	h.stopWaitingLocked()
	h.done = true
	h.reassigned = true
	return h
}

// endOwner wakes the read of a connection whose slot was reassigned; its
// goroutine sends the close frame. The delayed close bounds the socket if
// that write does not finish.
func (h *handshakeSlot) endOwner() {
	h.owner.release()
	conn := h.owner.conn
	_ = conn.SetReadDeadline(time.Now())
	time.AfterFunc(handshakeReclaimCloseDelay, func() { _ = conn.Close() })
}

// awaitFirstMessage marks a tokenless connection as waiting for its first
// message.
func (h *handshakeSlot) awaitFirstMessage() {
	if h == nil {
		return
	}
	h.pool.mu.Lock()
	defer h.pool.mu.Unlock()
	if h.done || h.elem != nil {
		return
	}
	h.waitingSince = time.Now()
	h.elem = h.pool.waiting.PushBack(h)
	h.pool.waitingBySource[h.source] = append(h.pool.waitingBySource[h.source], h)
}

// endFirstMessageWait ends the wait, after which the slot is never
// reassigned. It returns false if the slot was already reassigned.
func (h *handshakeSlot) endFirstMessageWait() bool {
	if h == nil {
		return true
	}
	h.pool.mu.Lock()
	defer h.pool.mu.Unlock()
	h.stopWaitingLocked()
	return !h.reassigned
}

// release returns the slot to the pool. Only the first call has an effect,
// and none has if the slot was reassigned.
func (h *handshakeSlot) release() {
	if h == nil {
		return
	}
	h.pool.mu.Lock()
	defer h.pool.mu.Unlock()
	if h.done {
		return
	}
	h.done = true
	h.stopWaitingLocked()
	h.pool.held--
}

func (h *handshakeSlot) stopWaitingLocked() {
	if h.elem == nil {
		return
	}
	h.pool.waiting.Remove(h.elem)
	h.elem = nil
	rest := slices.DeleteFunc(h.pool.waitingBySource[h.source], func(o *handshakeSlot) bool { return o == h })
	if len(rest) == 0 {
		delete(h.pool.waitingBySource, h.source)
		return
	}
	h.pool.waitingBySource[h.source] = rest
}

// handshakeSourceKey maps a connection's source address to its key in the
// per-source handshake counter. It is the key of the per-source admission
// budget (admissionSourceKey), except that a loopback source is counted under
// its own address here rather than exempted.
func handshakeSourceKey(source string) string {
	key, loopback := admissionSourceKey(source)
	if loopback {
		return source
	}
	return key
}
