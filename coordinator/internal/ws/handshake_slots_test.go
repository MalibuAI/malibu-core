package ws

import (
	"context"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/pool"
)

func (p *handshakeSlots) stateForTest() (held, waiting int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.held, p.waiting.Len()
}

// slotOwner is a connection in its handshake with a limit no test reaches.
func slotOwner(t *testing.T) *providerHandshake {
	t.Helper()
	a, b := net.Pipe()
	h := newProviderHandshake(context.Background(), a, time.Hour, 0)
	t.Cleanup(func() { h.finishReads(); _ = a.Close(); _ = b.Close() })
	return h
}

func TestHandshakeSlotReleaseCountsOnce(t *testing.T) {
	p := newHandshakeSlots(2)
	first, second := p.reserve(slotOwner(t), "a", false), p.reserve(slotOwner(t), "a", false)
	if first == nil || second == nil {
		t.Fatal("pool refused a connection below its limit")
	}
	first.awaitFirstMessage()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); first.release() }()
	}
	wg.Wait()
	if held, waiting := p.stateForTest(); held != 1 || waiting != 0 {
		t.Fatalf("held = %d waiting = %d after repeated release, want 1 and 0", held, waiting)
	}
	first.awaitFirstMessage()
	if _, waiting := p.stateForTest(); waiting != 0 {
		t.Fatal("a released slot joined the waiting list")
	}
}

func TestHandshakeSlotReassignment(t *testing.T) {
	p := newHandshakeSlots(3)
	spoke, oldest, newer := p.reserve(slotOwner(t), "a", false), p.reserve(slotOwner(t), "a", false), p.reserve(slotOwner(t), "a", false)
	for _, s := range []*handshakeSlot{spoke, oldest, newer} {
		s.awaitFirstMessage()
	}
	if !spoke.endFirstMessageWait() {
		t.Fatal("wait ended with the slot lost while nothing was reassigned")
	}

	p.grace = time.Hour
	if p.reserve(slotOwner(t), "a", true) != nil {
		t.Fatal("slot reassigned before the grace")
	}
	p.grace = 0
	if p.reserve(slotOwner(t), "a", false) != nil {
		t.Fatal("slot reassigned without reclaim")
	}
	replacement := p.reserve(slotOwner(t), "a", true)
	if replacement == nil {
		t.Fatal("slot not reassigned past the grace")
	}
	if oldest.endFirstMessageWait() || !newer.endFirstMessageWait() {
		t.Fatal("the longest-waiting connection should lose its slot, and only that one")
	}
	if _, err := oldest.owner.conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("read of the replaced connection should end")
	}
	// Every holder has sent its first message or not begun to wait.
	if p.reserve(slotOwner(t), "a", true) != nil {
		t.Fatal("reassigned the slot of a connection past its first message")
	}
	oldest.release()
	if held, _ := p.stateForTest(); held != 3 {
		t.Fatalf("held = %d after the replaced connection released, want 3", held)
	}
	for _, s := range []*handshakeSlot{spoke, newer, replacement} {
		s.release()
	}
	if held, waiting := p.stateForTest(); held != 0 || waiting != 0 {
		t.Fatalf("held = %d waiting = %d, want 0 and 0", held, waiting)
	}
}

func TestHandshakeSlotsConcurrentUseKeepsTheLimit(t *testing.T) {
	const limit = 4
	p := newHandshakeSlots(limit)
	p.grace = 0
	conns := make([]*providerHandshake, 64)
	for i := range conns {
		conns[i] = slotOwner(t)
	}
	var wg sync.WaitGroup
	for i, conn := range conns {
		wg.Add(1)
		go func(i int, conn *providerHandshake) {
			defer wg.Done()
			for n := 0; n < 50; n++ {
				if i%8 == 0 {
					p.freeOldestOfSource("a")
				}
				slot := p.reserve(conn, "a", true)
				if held, waiting := p.stateForTest(); held > limit || waiting > held {
					t.Errorf("held = %d waiting = %d, limit %d", held, waiting, limit)
				}
				if slot == nil {
					continue
				}
				slot.awaitFirstMessage()
				if i%2 == 0 {
					slot.endFirstMessageWait()
				}
				slot.release()
				slot.release()
			}
		}(i, conn)
	}
	wg.Wait()
	if held, waiting := p.stateForTest(); held != 0 || waiting != 0 {
		t.Fatalf("held = %d waiting = %d at the end, want 0 and 0", held, waiting)
	}
}

func TestHandshakeSlotFreedWithinSource(t *testing.T) {
	p := newHandshakeSlots(4)
	p.grace = 0
	other, oldest, newer := p.reserve(slotOwner(t), "b", false), p.reserve(slotOwner(t), "a", false), p.reserve(slotOwner(t), "a", false)
	released := 0
	oldest.owner.onRelease(oldest.release)
	oldest.owner.onRelease(func() { released++ })
	for _, s := range []*handshakeSlot{other, oldest, newer} {
		s.awaitFirstMessage()
	}
	p.grace = time.Hour
	if p.freeOldestOfSource("a") {
		t.Fatal("slot freed before the grace")
	}
	p.grace = 0
	if !p.freeOldestOfSource("a") {
		t.Fatal("slot not freed past the grace")
	}
	oldest.owner.release()
	if held, waiting := p.stateForTest(); held != 2 || waiting != 2 || released != 1 {
		t.Fatalf("held = %d waiting = %d released = %d, want 2, 2 and 1", held, waiting, released)
	}
	if oldest.endFirstMessageWait() || !newer.endFirstMessageWait() || !other.endFirstMessageWait() {
		t.Fatal("only the source's longest-waiting connection should lose its slot")
	}
	if p.freeOldestOfSource("a") || len(p.waitingBySource) != 0 {
		t.Fatalf("sources still waiting: %d", len(p.waitingBySource))
	}
}

// Everything registered is released once, also when it is registered after
// the wall-clock limit has passed.
func TestProviderHandshakeLimitReleasesOnce(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	h := newProviderHandshake(context.Background(), a, time.Millisecond, time.Millisecond)
	var released atomic.Int32
	h.onRelease(func() { released.Add(1) })
	<-h.ctx.Done()
	if _, err := a.Write([]byte("x")); err == nil {
		t.Fatal("connection still open after the limit")
	}
	h.release()
	h.onRelease(func() { released.Add(1) })
	for deadline := time.Now().Add(5 * time.Second); released.Load() != 2; {
		if time.Now().After(deadline) {
			t.Fatalf("released = %d, want 2", released.Load())
		}
		time.Sleep(time.Millisecond)
	}
	if h.finishReads() {
		t.Fatal("finishReads should report that the limit passed")
	}
}

// A refusal to a peer that does not read ends after 1 s per frame, and what
// the connection held is given back before the write.
func TestRefusalWriteIsBounded(t *testing.T) {
	s := NewServer(config.Default(), pool.NewRegistry(nil), zerolog.Nop())
	h := slotOwner(t) // net.Pipe: a write blocks until the peer reads
	released := make(chan struct{})
	h.onRelease(func() { close(released) })
	done := make(chan struct{})
	start := time.Now()
	go func() {
		defer close(done)
		s.refuseCredentialRequired(h.conn, h, true)
	}()
	<-released
	select {
	case <-done:
		t.Fatal("refusal finished without a reader")
	default:
	}
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatal("refusal still writing; the 10 s write timeout must not apply")
	}
	if elapsed := time.Since(start); elapsed < rejectionWriteTimeout {
		t.Fatalf("refusal ended after %v, want at least one full write timeout", elapsed)
	}
}

func TestHandshakeSourceKey(t *testing.T) {
	for source, want := range map[string]string{
		"203.0.113.5":         "203.0.113.5",
		"::ffff:203.0.113.5":  "203.0.113.5",
		"2001:db8::1":         "2001:db8::/64",
		"2001:db8:0:0:9::1":   "2001:db8::/64",
		"2001:db8:0:1::1":     "2001:db8:0:1::/64",
		"127.0.0.1":           "127.0.0.1",
		"::1":                 "::1",
		"":                    admissionSourceUnparsedKey,
		"not-an-address":      admissionSourceUnparsedKey,
		"also not an address": admissionSourceUnparsedKey,
	} {
		if got := handshakeSourceKey(source); got != want {
			t.Errorf("handshakeSourceKey(%q) = %q, want %q", source, got, want)
		}
	}
}
