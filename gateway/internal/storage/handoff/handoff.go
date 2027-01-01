// Package handoff lets the former primary of a replicated pair finish its
// running answers after the handoff.
//
// Both gateways have their own databases, and after a handoff only those of
// the new primary count. A Handoff stands in front of the former primary's
// store. Before the handoff it calls the local database. While the databases
// are handed over, writes wait. Afterwards every call runs on the new primary,
// over the peer channel. There is one writer at any time, and nothing has to
// be merged.
package handoff

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

const (
	// Wait bounds how long one call waits for the new primary: its promotion,
	// or its restart.
	Wait = 90 * time.Second
	// SettleWait is the same for one of settleCalls: giving up would lose the
	// charge of a finished answer.
	SettleWait = 15 * time.Minute
	// lateTimeout is what a call gets that waited past its own deadline and
	// then runs on the local database after all.
	lateTimeout = 10 * time.Second
)

var (
	// ErrNoPrimary: the call waited, and no primary took it.
	ErrNoPrimary = errors.New("no primary took the call during the handoff")
	// ErrHandedOver: the peer took over, so the local databases stay closed.
	ErrHandedOver = errors.New("the databases were handed over")
)

type state int

const (
	stateLocal  state = iota
	stateFrozen       // reads are local, writes wait
	stateRemote       // for good: the local databases are stale
)

// Handoff decides where the calls of a Store run.
type Handoff struct {
	db         *sqlite.Store
	remote     *Client
	wait       time.Duration
	settleWait time.Duration

	opMu sync.Mutex // one Freeze or Thaw at a time

	mu      sync.Mutex
	state   state
	thawed  time.Time
	running int // calls on the local database
	waiting int
	changed chan struct{} // closed and replaced on every change
}

// New returns a Handoff in front of db. remote reaches the peer. A call waits
// at most about wait, normally Wait, for the new primary, one of settleCalls
// settleWait, normally SettleWait.
func New(db *sqlite.Store, remote *Client, wait, settleWait time.Duration) *Handoff {
	return &Handoff{db: db, remote: remote, wait: wait, settleWait: settleWait, changed: make(chan struct{})}
}

// settleCalls keep the reservation of an answer whose charge is not known yet,
// or finalize a free-lane message. No journal has them, unlike the settlements.
var settleCalls = map[string]bool{
	"SaveSettlementFallbackCandidate":    true,
	"MarkReservationSettlementHold":      true,
	"HoldWalletSessionReservation":       true,
	"QuarantineWalletSessionReservation": true,
	"SettleAppFreeMessage":               true,
}

func (h *Handoff) wakeLocked() {
	close(h.changed)
	h.changed = make(chan struct{})
}

// Freeze closes the local database for writes: new ones wait, and it returns
// once none runs. On an error the database is open as before.
func (h *Handoff) Freeze(ctx context.Context) error {
	h.opMu.Lock()
	defer h.opMu.Unlock()
	h.mu.Lock()
	if h.state != stateLocal {
		h.mu.Unlock()
		return nil
	}
	h.state = stateFrozen
	h.wakeLocked()
	for h.running > 0 {
		changed := h.changed
		h.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			h.open()
			return ctx.Err()
		}
		h.mu.Lock()
	}
	h.mu.Unlock()
	// Also catches writes that do not come through a Store of this Handoff.
	if err := h.db.FreezeWrites(ctx, true); err != nil {
		h.open()
		return err
	}
	return nil
}

func (h *Handoff) open() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.state == stateFrozen {
		h.state = stateLocal
		h.thawed = time.Now()
		h.wakeLocked()
	}
}

// Thaw undoes Freeze: no peer took over.
func (h *Handoff) Thaw(ctx context.Context) error {
	h.opMu.Lock()
	defer h.opMu.Unlock()
	h.mu.Lock()
	st := h.state
	h.mu.Unlock()
	switch st {
	case stateLocal:
		return nil
	case stateRemote:
		return ErrHandedOver
	}
	if err := h.db.FreezeWrites(ctx, false); err != nil {
		return err
	}
	h.open()
	return nil
}

// HandOver sends all calls to the peer from now on, those that wait included.
// It cannot be undone. The caller has seen the peer serve these databases.
func (h *Handoff) HandOver() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.state != stateRemote {
		h.state = stateRemote
		h.wakeLocked()
	}
}

// HandedOver reports whether HandOver was called.
func (h *Handoff) HandedOver() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.state == stateRemote
}

// Waiting returns how many calls wait for the handoff to be decided.
func (h *Handoff) Waiting() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.waiting
}

// Finish tells the new primary that no answer runs here any more, so that it
// releases what their reservations still hold. Call it after HandOver.
func (h *Handoff) Finish(ctx context.Context) error {
	return h.remote.call(ctx, methodFinished, h.wait, nil, nil)
}

// do runs one call. local runs it on the local database; results has pointers
// to where local puts its results. A read runs on the local database until the
// peer serves: nothing can change before.
func (h *Handoff) do(ctx context.Context, method string, read bool, local func(context.Context) error, results []any, args ...any) error {
	wait := h.wait
	if settleCalls[method] {
		wait = h.settleWait
	}
	var until time.Time
	done := ctx.Done()
	for {
		h.mu.Lock()
		switch {
		case h.state == stateLocal:
			h.running++
			// The freeze also used up the time of the calls that share a
			// context with one that waited.
			waited := !until.IsZero() || !h.thawed.IsZero() && time.Since(h.thawed) < wait
			h.mu.Unlock()
			defer h.leave()
			if waited && errors.Is(ctx.Err(), context.DeadlineExceeded) {
				late, cancel := context.WithTimeout(context.WithoutCancel(ctx), lateTimeout)
				defer cancel()
				ctx = late
			}
			return local(ctx)
		case h.state == stateRemote:
			h.mu.Unlock()
			left := wait
			if !until.IsZero() {
				left = max(time.Until(until), wait/2)
			}
			return h.remote.call(ctx, method, left, results, args)
		case read:
			h.mu.Unlock()
			return local(ctx)
		}
		changed := h.changed
		h.waiting++
		h.mu.Unlock()
		if until.IsZero() {
			until = time.Now().Add(wait)
		}
		timer := time.NewTimer(time.Until(until))
		var err error
		select {
		case <-changed:
		case <-timer.C:
			err = fmt.Errorf("%s: %w", method, ErrNoPrimary)
		case <-done:
			// The caller's own deadline is made for a database that answers at
			// once. Only a caller that gave up ends the wait.
			if done = nil; !errors.Is(ctx.Err(), context.DeadlineExceeded) {
				err = ctx.Err()
			}
		}
		timer.Stop()
		h.mu.Lock()
		h.waiting--
		h.mu.Unlock()
		if err != nil {
			return err
		}
	}
}

func (h *Handoff) leave() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.running--
	if h.running == 0 && h.state != stateLocal {
		h.wakeLocked()
	}
}

// Store is a *sqlite.Store whose calls for answers follow the handoff. All
// others stay on the local database, which refuses writes from the freeze on.
type Store struct {
	*sqlite.Store
	h *Handoff
}

// Store returns db, the store itself or a read-only handle of the same
// database, behind the handoff.
func (h *Handoff) Store(db *sqlite.Store) *Store { return &Store{Store: db, h: h} }

// ValidateAPIKeyHashLocal runs ValidateAPIKeyHash only while h is in
// stateLocal. When frozen or handed over it returns local=false immediately
// without blocking on freeze or sending a remote RPC.
func (s *Store) ValidateAPIKeyHashLocal(ctx context.Context, keyHash []byte) (storage.KeyValidation, bool, error) {
	s.h.mu.Lock()
	if s.h.state != stateLocal {
		s.h.mu.Unlock()
		return storage.KeyValidation{}, false, nil
	}
	s.h.running++
	s.h.mu.Unlock()
	defer s.h.leave()
	v, err := s.Store.ValidateAPIKeyHash(ctx, keyHash)
	return v, true, err
}

// GetAPIKeyResellerMeta reads reseller metadata from the local store while the
// handoff has not moved to the peer, and fails closed with ErrHandedOver
// afterward instead of reading a stale database. It intentionally stays off
// handoff.Answers so handoff.Contract does not change.
func (s *Store) GetAPIKeyResellerMeta(ctx context.Context, keyID string) (storage.ResellerKeyMeta, error) {
	s.h.mu.Lock()
	if s.h.state == stateRemote {
		s.h.mu.Unlock()
		return storage.ResellerKeyMeta{}, ErrHandedOver
	}
	s.h.mu.Unlock()
	return s.Store.GetAPIKeyResellerMeta(ctx, keyID)
}

var _ Answers = (*Store)(nil)

// SellerSpend, SellerSuccess and SellerFailure run a seller marketplace write
// here or on the peer.
func (h *Handoff) SellerSpend(ctx context.Context, local func(context.Context) error, offerID, keyFingerprint string, credits int64) error {
	return h.do(ctx, "SellerSpend", false, local, nil, offerID, keyFingerprint, credits)
}

func (h *Handoff) SellerSuccess(ctx context.Context, local func(context.Context) error, offerID string) error {
	return h.do(ctx, "SellerSuccess", false, local, nil, offerID)
}

func (h *Handoff) SellerFailure(ctx context.Context, local func(context.Context) error, offerID string, statusCode int, reason string) error {
	return h.do(ctx, "SellerFailure", false, local, nil, offerID, statusCode, reason)
}
