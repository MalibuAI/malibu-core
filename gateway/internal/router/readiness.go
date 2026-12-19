package router

import (
	"context"
	"net/http"
	"sync/atomic"
	"time"
)

// readinessState is the gateway's "send me new traffic" signal, separate
// from liveness (/healthz). A load balancer or health gate in front of more
// than one gateway reads GET /readyz: it answers 503 once a drain has begun,
// while the process keeps serving the requests that still reach it (see the
// pre-drain delay in cmd/gateway), so traffic can move away before the
// listener closes.
type readinessState struct {
	draining atomic.Bool
}

// BeginDrain marks the gateway as draining: /readyz answers 503 from now on.
// It is idempotent and never resets; a draining process is on its way out.
// It changes no request handling; /healthz is unaffected.
func (s *Server) BeginDrain() {
	if s == nil {
		return
	}
	s.readiness.draining.Store(true)
}

// Draining reports whether BeginDrain has been called.
func (s *Server) Draining() bool {
	return s != nil && s.readiness.draining.Load()
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	// HEAD answers like GET without a body, as /healthz does.
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if s.Draining() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "draining", "version": s.version})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Second)
	defer cancel()
	if err := s.store.Ping(ctx); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "unavailable", "version": s.version})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "ready", "version": s.version})
}
