package router

import (
	"context"
	"sync"
)

// routedInflightRequests is the set of routed dispatches this gateway is
// running, keyed by (account, request id). A routed request used to take a
// zero-token quota_reservations claim and refund it right after admission
// only to refuse a second request with the same id; that was two write
// transactions on the single SQLite writer per request (#215). This set
// refuses a concurrent duplicate without a write, including while routed
// admission is answered offline, and the coordinator's routed hold, unique
// per request id, still refuses every later replay.
type routedInflightRequests struct {
	mu   sync.Mutex
	keys map[string]struct{}
}

func routedInflightKey(accountID, requestID string) string {
	return accountID + "\x00" + requestID
}

// claim adds key and reports whether it was absent.
func (r *routedInflightRequests) claim(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.keys[key]; ok {
		return false
	}
	if r.keys == nil {
		r.keys = make(map[string]struct{})
	}
	r.keys[key] = struct{}{}
	return true
}

func (r *routedInflightRequests) has(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.keys[key]
	return ok
}

func (r *routedInflightRequests) release(key string) {
	r.mu.Lock()
	delete(r.keys, key)
	r.mu.Unlock()
}

// quotaReservationProbe is the read-only lookup of a request id's
// quota_reservations row, whatever its status.
type quotaReservationProbe interface {
	HasQuotaReservation(ctx context.Context, accountID, requestID string) (bool, error)
}

// hasLocalRequestIDReservation reports whether the account already used
// requestID on a path that holds a local quota reservation (the WS pool,
// EHBP, relay-blind, or a routed spillover), in flight or finished and not
// yet pruned. It reads through the read-only handle when one is open, so it
// never waits on the write lock. A store without the probe reports false.
func (s *Server) hasLocalRequestIDReservation(ctx context.Context, accountID, requestID string) (bool, error) {
	if probe, ok := s.readStore().(quotaReservationProbe); ok {
		return probe.HasQuotaReservation(ctx, accountID, requestID)
	}
	if probe, ok := s.store.(quotaReservationProbe); ok {
		return probe.HasQuotaReservation(ctx, accountID, requestID)
	}
	return false, nil
}

// routedRequestInFlight is the check a local-reservation path (WS pool chat,
// EHBP, relay-blind) runs right AFTER its quota hold commits: true means a
// routed dispatch of this gateway holds the same account and request id,
// and the caller refunds its hold and answers 409 duplicate_request_id.
// Paired with the routed side, which claims the in-flight key BEFORE it
// reads quota_reservations (hasLocalRequestIDReservation), every
// interleaving of the two requests refuses at least one of them: either
// the hold committed before the routed read and the read sees it, or the
// routed claim came before this check and the check sees it.
func (s *Server) routedRequestInFlight(accountID, requestID string) bool {
	return s.routedInflight.has(routedInflightKey(accountID, requestID))
}
