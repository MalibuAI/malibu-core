package router

import (
	"context"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"
)

// readinessState is the gateway's "send me new traffic" signal, separate
// from liveness (/healthz). A health gate in front of more than one gateway
// reads GET /readyz: it answers 503 once shutdown has begun, while the
// process keeps serving the requests that still reach it (see the pre-drain
// delay in cmd/gateway), so traffic can move away before the listener
// closes.
type readinessState struct {
	notReady atomic.Bool
}

// MarkNotReady makes /readyz answer 503 "draining" from now on. It only
// changes the readiness signal: request handling, the image drain and the
// routed-slot drain are separate steps of the shutdown sequence. It is
// idempotent and never resets; the process is on its way out.
func (s *Server) MarkNotReady() {
	if s == nil {
		return
	}
	s.readiness.notReady.Store(true)
}

// NotReady reports whether MarkNotReady has been called.
func (s *Server) NotReady() bool {
	return s != nil && s.readiness.notReady.Load()
}

// DrainBuyerRequests waits until no buyer request runs, those that came over
// the peer listener included. Realtime sessions are ended.
func (s *Server) DrainBuyerRequests(ctx context.Context) {
	for s.InFlightBuyerRequests() > 0 {
		s.endRealtimeSessions()
		select {
		case <-ctx.Done():
			slog.Warn("buyer requests still run at shutdown", "in_flight", s.InFlightBuyerRequests())
			return
		case <-time.After(fenceDrainPollInterval):
		}
	}
}

// pinger is the liveness probe a store may offer.
type pinger interface {
	Ping(ctx context.Context) error
}

// readinessPing checks the database through the read-only pool when there
// is one, so a long write holding the single writer connection cannot make a
// healthy gateway report "unavailable" and move traffic away.
func (s *Server) readinessPing(ctx context.Context) error {
	if p, ok := s.readStore().(pinger); ok {
		return p.Ping(ctx)
	}
	return s.store.Ping(ctx)
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	// HEAD answers like GET without a body, as /healthz does.
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if s.NotReady() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "draining", "version": s.version})
		return
	}
	if s.ReplicationFenced() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "fenced", "version": s.version})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	if err := s.readinessPing(ctx); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "unavailable", "version": s.version})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ready", "version": s.version})
}
