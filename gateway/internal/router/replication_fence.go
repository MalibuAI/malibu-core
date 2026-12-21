package router

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultFenceDrainTimeout = 45 * time.Second
	maxFenceDrainTimeout     = 300 * time.Second
	fenceDrainPollInterval   = 50 * time.Millisecond
)

// ReplicationFenceHooks connects the router's operator fence endpoints to the
// primary replication sources owned by cmd/gateway.
type ReplicationFenceHooks struct {
	Role        string
	SetFenced   func(bool)
	Generations func() map[string]string
}

type replicationFenceState struct {
	mu       sync.Mutex
	fenced   atomic.Bool
	inFlight atomic.Int64
	hooks    ReplicationFenceHooks
}

// WithReplicationFence wires primary replication fence/unfence/status hooks
// into the router.
func WithReplicationFence(hooks ReplicationFenceHooks) Option {
	return func(s *Server) {
		s.replicationFence.hooks = hooks
	}
}

// ReplicationFenced reports whether the replication fence is currently active.
func (s *Server) ReplicationFenced() bool {
	return s != nil && s.replicationFence.fenced.Load()
}

// SetReplicationFenced toggles the replication fence flag and updates any
// wired primary source hook. It does not touch s.readiness.notReady so unfence
// cleanly restores /readyz unless process shutdown has already started.
func (s *Server) SetReplicationFenced(fenced bool) {
	if s == nil {
		return
	}
	s.replicationFence.fenced.Store(fenced)
	if s.replicationFence.hooks.SetFenced != nil {
		s.replicationFence.hooks.SetFenced(fenced)
	}
}

// InFlightBuyerRequests returns the count of active non-operational buyer
// requests currently executing past the replication fence.
func (s *Server) InFlightBuyerRequests() int {
	if s == nil {
		return 0
	}
	n := s.replicationFence.inFlight.Load()
	if n < 0 {
		return 0
	}
	return int(n)
}

// JournalPendingCount scans the local settlement journal (when enabled) and
// returns the number of unsealed effects pending recovery.
func (s *Server) JournalPendingCount() (int64, error) {
	if s == nil || s.journal == nil {
		return 0, nil
	}
	res, err := s.journal.Scan()
	if err != nil {
		return 0, err
	}
	return int64(len(res.Unsealed)), nil
}

// enterReplicationFence atomically admits a request past the fence and
// returns a release func. Operational and input-reference paths bypass the
// fence so health checks, admin calls, and in-flight job fetches complete.
func (s *Server) enterReplicationFence(r *http.Request) (func(), bool) {
	if s == nil {
		return func() {}, false
	}
	path := r.URL.Path
	if operationalPath(path) || isInputRefPath(path) {
		return func() {}, false
	}
	// Increment before checking fenced so SetReplicationFenced(true) followed
	// by waiting for InFlightBuyerRequests() == 0 is linearizable.
	s.replicationFence.inFlight.Add(1)
	if s.replicationFence.fenced.Load() {
		s.replicationFence.inFlight.Add(-1)
		return nil, true
	}
	return func() {
		s.replicationFence.inFlight.Add(-1)
	}, false
}

func (s *Server) writeReplicationFenced(w http.ResponseWriter, r *http.Request) {
	const message = "The API is briefly handing over to another instance. Please retry shortly."
	w.Header().Set("Retry-After", "2")
	if (r.URL.Path == "/v1/messages" || r.URL.Path == "/v1/messages/count_tokens") && s.cfg.Features.AnthropicMessagesEnabled {
		writeAnthropicMessagesError(w, http.StatusServiceUnavailable, "server_error", "replication_fenced", message)
		return
	}
	writeError(w, http.StatusServiceUnavailable, "server_error", "replication_fenced", message)
}

func (s *Server) replicationGenerations() map[string]string {
	if s.replicationFence.hooks.Generations == nil {
		return map[string]string{}
	}
	if gens := s.replicationFence.hooks.Generations(); gens != nil {
		return gens
	}
	return map[string]string{}
}

func (s *Server) handleAdminReplicationStatus(w http.ResponseWriter, r *http.Request) {
	if !s.operatorAuthorized(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	pending, err := s.JournalPendingCount()
	journalErr := ""
	if err != nil {
		journalErr = err.Error()
		pending = -1
	}
	role := s.replicationFence.hooks.Role
	if role == "" {
		role = "off"
	}
	resp := map[string]any{
		"ok":              true,
		"role":            role,
		"fenced":          s.ReplicationFenced(),
		"draining":        s.NotReady(),
		"in_flight":       s.InFlightBuyerRequests(),
		"journal_pending": pending,
		"sources":         s.replicationGenerations(),
	}
	if journalErr != "" {
		resp["journal_error"] = journalErr
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAdminReplicationFence(w http.ResponseWriter, r *http.Request) {
	if !s.operatorAuthorized(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if s.replicationFence.hooks.Role != "primary" {
		writeError(w, http.StatusConflict, "invalid_request_error", "replication_not_primary", "Replication fence is only available on a primary gateway")
		return
	}
	timeout := defaultFenceDrainTimeout
	if r.Body != nil {
		var req struct {
			DrainTimeoutSeconds int `json:"drain_timeout_seconds"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil && err != io.EOF {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid fence request body")
			return
		}
		if req.DrainTimeoutSeconds < 0 || req.DrainTimeoutSeconds > int(maxFenceDrainTimeout/time.Second) {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_drain_timeout", "drain_timeout_seconds must be between 1 and 300")
			return
		}
		if req.DrainTimeoutSeconds > 0 {
			timeout = time.Duration(req.DrainTimeoutSeconds) * time.Second
		}
	}

	s.replicationFence.mu.Lock()
	defer s.replicationFence.mu.Unlock()

	// Step 1: stop admitting new buyer requests immediately (keeps fence active
	// on timeout so traffic is never silently reopened mid-handoff).
	s.replicationFence.fenced.Store(true)
	slog.Info("replication fence activated; draining in-flight buyer requests", "timeout", timeout.String())

	drainCtx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	// Step 2: wait for all in-flight buyer requests to complete.
	for s.InFlightBuyerRequests() > 0 {
		select {
		case <-drainCtx.Done():
			pending, _ := s.JournalPendingCount()
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, http.StatusConflict, map[string]any{
				"ok":              false,
				"error":           "drain_timeout",
				"fenced":          true,
				"in_flight":       s.InFlightBuyerRequests(),
				"journal_pending": pending,
				"sources":         s.replicationGenerations(),
			})
			return
		case <-time.After(fenceDrainPollInterval):
		}
	}

	// Step 3: drain/recover any unsealed settlement journal effects so gateway.db
	// reflects all completed pre-handoff requests before the final replica pass.
	var pending int64
	for {
		var err error
		pending, err = s.JournalPendingCount()
		if err != nil {
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, http.StatusConflict, map[string]any{
				"ok":              false,
				"error":           "journal_scan_failed",
				"fenced":          true,
				"in_flight":       s.InFlightBuyerRequests(),
				"journal_pending": -1,
				"sources":         s.replicationGenerations(),
			})
			return
		}
		if pending == 0 {
			break
		}
		if _, err := s.RecoverSettlementJournal(drainCtx, 0); err != nil {
			slog.Warn("replication fence journal recovery pass failed", "error", err)
		}
		pending, err = s.JournalPendingCount()
		if err == nil && pending == 0 {
			break
		}
		select {
		case <-drainCtx.Done():
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, http.StatusConflict, map[string]any{
				"ok":              false,
				"error":           "journal_drain_timeout",
				"fenced":          true,
				"in_flight":       s.InFlightBuyerRequests(),
				"journal_pending": pending,
				"sources":         s.replicationGenerations(),
			})
			return
		case <-time.After(fenceDrainPollInterval):
		}
	}

	// Step 4: mark primary replica sources fenced so the final catch-up pass
	// bypasses HashRest cooldown.
	if s.replicationFence.hooks.SetFenced != nil {
		s.replicationFence.hooks.SetFenced(true)
	}
	slog.Info("replication fence complete; primary quiet and ready for final sync", "journal_pending", pending)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"fenced":          true,
		"in_flight":       0,
		"journal_pending": 0,
		"sources":         s.replicationGenerations(),
	})
}

func (s *Server) handleAdminReplicationUnfence(w http.ResponseWriter, r *http.Request) {
	if !s.operatorAuthorized(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if s.replicationFence.hooks.Role != "primary" {
		writeError(w, http.StatusConflict, "invalid_request_error", "replication_not_primary", "Replication unfence is only available on a primary gateway")
		return
	}
	s.replicationFence.mu.Lock()
	defer s.replicationFence.mu.Unlock()
	s.SetReplicationFenced(false)
	slog.Info("replication fence cleared; primary accepting traffic")
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"fenced":    false,
		"draining":  s.NotReady(),
		"in_flight": s.InFlightBuyerRequests(),
		"sources":   s.replicationGenerations(),
	})
}
