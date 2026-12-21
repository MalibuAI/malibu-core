package router

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultFenceDrainTimeout   = 45 * time.Second
	maxFenceDrainTimeout       = 300 * time.Second
	fenceDrainPollInterval     = 25 * time.Millisecond
	fenceJournalRetryInterval  = 500 * time.Millisecond
)

// ReplicationFenceHooks connects the router's operator fence endpoints to the
// primary replication sources owned by cmd/gateway.
type ReplicationFenceHooks struct {
	Role        string
	SetFenced   func(bool)
	Generations func() map[string]string
}

type replicationFenceState struct {
	mu          sync.Mutex
	fenced      atomic.Bool
	drained     atomic.Bool
	inFlight    atomic.Int64
	bgInFlight  atomic.Int64
	epoch       uint64
	drainCancel context.CancelFunc
	hooks       ReplicationFenceHooks
}

// WithReplicationFence wires primary replication fence/unfence/status hooks
// into the router.
func WithReplicationFence(hooks ReplicationFenceHooks) Option {
	return func(s *Server) {
		s.replicationFence.hooks = hooks
	}
}

// ReplicationFenced reports whether the replication fence is currently active
// (rejecting new buyer/mutating requests).
func (s *Server) ReplicationFenced() bool {
	return s != nil && s.replicationFence.fenced.Load()
}

// ReplicationFenceDrained reports whether the replication fence is active AND
// has completed full drain, async queue flush, settlement journal recovery, and
// source-level HashRest bypass activation.
func (s *Server) ReplicationFenceDrained() bool {
	return s != nil && s.replicationFence.fenced.Load() && s.replicationFence.drained.Load()
}

// SetReplicationFenced toggles the replication fence flag and updates any
// wired primary source hook under s.replicationFence.mu. It does not touch
// s.readiness.notReady so unfence cleanly restores /readyz unless process
// shutdown has already started.
func (s *Server) SetReplicationFenced(fenced bool) {
	if s == nil {
		return
	}
	s.replicationFence.mu.Lock()
	defer s.replicationFence.mu.Unlock()
	s.replicationFence.epoch++
	if s.replicationFence.drainCancel != nil {
		s.replicationFence.drainCancel()
		s.replicationFence.drainCancel = nil
	}
	s.replicationFence.fenced.Store(fenced)
	s.replicationFence.drained.Store(false)
	if s.replicationFence.hooks.SetFenced != nil {
		s.replicationFence.hooks.SetFenced(fenced)
	}
}

// InFlightBuyerRequests returns the count of active non-exempt HTTP requests
// currently executing past the replication fence.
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

// BackgroundWritersInFlight returns the count of active background DB writer
// passes currently executing past the replication fence guard.
func (s *Server) BackgroundWritersInFlight() int {
	if s == nil {
		return 0
	}
	n := s.replicationFence.bgInFlight.Load()
	if n < 0 {
		return 0
	}
	return int(n)
}

// EnterBackgroundWriter atomically admits a background DB writer pass when the
// replication fence is not active. Returns (release, true) on admission or
// (nil, false) when fenced so callers skip the tick cleanly.
func (s *Server) EnterBackgroundWriter() (func(), bool) {
	if s == nil {
		return func() {}, true
	}
	s.replicationFence.bgInFlight.Add(1)
	if s.replicationFence.fenced.Load() {
		s.replicationFence.bgInFlight.Add(-1)
		return nil, false
	}
	return func() {
		s.replicationFence.bgInFlight.Add(-1)
	}, true
}

// JournalPendingCount scans the local settlement journal (when enabled) and
// returns the number of unsealed effects pending recovery.
func (s *Server) JournalPendingCount() (int64, error) {
	unsealed, _, _, _, err := s.JournalStatus()
	return unsealed, err
}

// JournalStatus scans the local settlement journal (when enabled) and returns
// counts for unsealed, quarantined, malformed, and torn-tail entries.
func (s *Server) JournalStatus() (unsealed, quarantined, malformed, tornTails int64, err error) {
	if s == nil || s.journal == nil {
		return 0, 0, 0, 0, nil
	}
	res, err := s.journal.Scan()
	if err != nil {
		return 0, 0, 0, 0, err
	}
	return int64(len(res.Unsealed)), int64(res.Quarantined), int64(res.Malformed), int64(res.TornTails), nil
}

// fenceExemptRequest reports whether r stays served while the primary
// replication fence is active. Unlike operationalPath (used for kill switches),
// the handoff fence blocks POST /v1/notifications/unsubscribe and mutating
// /admin/* routes outside /admin/replication/* so no request can mutate the
// database after fence reports drained.
func fenceExemptRequest(r *http.Request) bool {
	path := r.URL.Path
	if path == "/healthz" || path == "/readyz" || path == "/metrics" || path == "/v1/status" {
		return true
	}
	if strings.HasPrefix(path, "/admin/replication/") {
		return true
	}
	if strings.HasPrefix(path, "/admin/") && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
		return true
	}
	if isInputRefPath(path) {
		return true
	}
	return false
}

// enterReplicationFence atomically admits a request past the fence and
// returns a release func.
func (s *Server) enterReplicationFence(r *http.Request) (func(), bool) {
	if s == nil {
		return func() {}, false
	}
	if fenceExemptRequest(r) {
		return func() {}, false
	}
	// Increment before checking fenced so setting fenced=true followed by
	// waiting for InFlightBuyerRequests() == 0 is linearizable.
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

func (s *Server) fenceEpoch() uint64 {
	s.replicationFence.mu.Lock()
	ep := s.replicationFence.epoch
	s.replicationFence.mu.Unlock()
	return ep
}

func (s *Server) writeFenceConflict(w http.ResponseWriter, code string, pending, quarantined, malformed, tornTails int64) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusConflict, map[string]any{
		"ok":                           false,
		"error":                        code,
		"fenced":                       s.ReplicationFenced(),
		"drained":                      s.ReplicationFenceDrained(),
		"in_flight":                    s.InFlightBuyerRequests(),
		"background_writers_in_flight": s.BackgroundWritersInFlight(),
		"journal_pending":              pending,
		"journal_quarantined":          quarantined,
		"journal_malformed":            malformed,
		"journal_torn_tails":           tornTails,
		"sources":                      s.replicationGenerations(),
	})
}

func (s *Server) handleAdminReplicationStatus(w http.ResponseWriter, r *http.Request) {
	if !s.operatorAuthorized(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	unsealed, quarantined, malformed, tornTails, err := s.JournalStatus()
	journalErr := ""
	if err != nil {
		slog.Warn("admin replication status journal scan failed", "error", err)
		journalErr = "journal_scan_failed"
		unsealed = -1
	}
	role := s.replicationFence.hooks.Role
	if role == "" {
		role = "off"
	}
	resp := map[string]any{
		"ok":                           true,
		"role":                         role,
		"fenced":                       s.ReplicationFenced(),
		"drained":                      s.ReplicationFenceDrained(),
		"draining":                     s.NotReady(),
		"in_flight":                    s.InFlightBuyerRequests(),
		"background_writers_in_flight": s.BackgroundWritersInFlight(),
		"journal_pending":              unsealed,
		"journal_quarantined":          quarantined,
		"journal_malformed":            malformed,
		"journal_torn_tails":           tornTails,
		"sources":                      s.replicationGenerations(),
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
			DrainTimeoutSeconds *int `json:"drain_timeout_seconds"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		err := dec.Decode(&req)
		if err != nil && err != io.EOF {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid fence request body")
			return
		}
		if err == nil {
			if extraErr := dec.Decode(&struct{}{}); extraErr != io.EOF {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid fence request body")
				return
			}
		}
		if req.DrainTimeoutSeconds != nil {
			v := *req.DrainTimeoutSeconds
			if v < 1 || v > int(maxFenceDrainTimeout/time.Second) {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_drain_timeout", "drain_timeout_seconds must be between 1 and 300")
				return
			}
			timeout = time.Duration(v) * time.Second
		}
	}

	// Step 1: activate the fence under mu, mint a new drain epoch + cancel func,
	// and release mu immediately so POST /admin/replication/unfence can abort a
	// stuck drain without blocking for up to 300s.
	drainCtx, cancel := context.WithTimeout(r.Context(), timeout)
	s.replicationFence.mu.Lock()
	s.replicationFence.epoch++
	myEpoch := s.replicationFence.epoch
	if s.replicationFence.drainCancel != nil {
		s.replicationFence.drainCancel()
	}
	s.replicationFence.drainCancel = cancel
	s.replicationFence.fenced.Store(true)
	s.replicationFence.drained.Store(false)
	s.replicationFence.mu.Unlock()
	defer func() {
		cancel()
		s.replicationFence.mu.Lock()
		if s.replicationFence.epoch == myEpoch {
			s.replicationFence.drainCancel = nil
		}
		s.replicationFence.mu.Unlock()
	}()
	slog.Info("replication fence activated; draining in-flight requests and background writers", "timeout", timeout.String())

	// Step 2: wait for all in-flight buyer requests and guarded background DB
	// writers to complete.
	for s.InFlightBuyerRequests() > 0 || s.BackgroundWritersInFlight() > 0 {
		if s.fenceEpoch() != myEpoch {
			writeError(w, http.StatusConflict, "invalid_request_error", "replication_fence_aborted", "Replication fence was superseded or cleared while draining")
			return
		}
		select {
		case <-drainCtx.Done():
			if s.fenceEpoch() != myEpoch {
				writeError(w, http.StatusConflict, "invalid_request_error", "replication_fence_aborted", "Replication fence was superseded or cleared while draining")
				return
			}
			pending, q, m, tt, _ := s.JournalStatus()
			s.writeFenceConflict(w, "drain_timeout", pending, q, m, tt)
			return
		case <-time.After(fenceDrainPollInterval):
		}
	}

	// Step 3: flush buffered async DB write queues (demand telemetry and seller
	// routing) so no post-request rows sit in memory during final sync.
	if err := s.FlushDemandTelemetry(drainCtx); err != nil {
		if s.fenceEpoch() != myEpoch {
			writeError(w, http.StatusConflict, "invalid_request_error", "replication_fence_aborted", "Replication fence was superseded or cleared while draining")
			return
		}
		pending, q, m, tt, _ := s.JournalStatus()
		s.writeFenceConflict(w, "drain_timeout", pending, q, m, tt)
		return
	}
	if err := s.FlushSellerRouting(drainCtx); err != nil {
		if s.fenceEpoch() != myEpoch {
			writeError(w, http.StatusConflict, "invalid_request_error", "replication_fence_aborted", "Replication fence was superseded or cleared while draining")
			return
		}
		pending, q, m, tt, _ := s.JournalStatus()
		s.writeFenceConflict(w, "drain_timeout", pending, q, m, tt)
		return
	}

	// Step 4: drain/recover any unsealed settlement journal effects so
	// gateway.db reflects completed pre-handoff requests before final sync.
	// Uses fenced recovery (bypassing HTTP-request grace windows) and a 500ms
	// retry backoff to avoid hot-looping journal scans.
	for {
		if s.fenceEpoch() != myEpoch {
			writeError(w, http.StatusConflict, "invalid_request_error", "replication_fence_aborted", "Replication fence was superseded or cleared while draining")
			return
		}
		unsealed, quarantined, malformed, tornTails, err := s.JournalStatus()
		if s.fenceEpoch() != myEpoch {
			writeError(w, http.StatusConflict, "invalid_request_error", "replication_fence_aborted", "Replication fence was superseded or cleared while draining")
			return
		}
		if err != nil {
			slog.Warn("replication fence journal scan failed", "error", err)
			s.writeFenceConflict(w, "journal_scan_failed", -1, 0, 0, 0)
			return
		}
		if malformed > 0 || tornTails > 0 {
			s.writeFenceConflict(w, "journal_corrupt", unsealed, quarantined, malformed, tornTails)
			return
		}
		if quarantined > 0 {
			s.writeFenceConflict(w, "journal_quarantined", unsealed, quarantined, malformed, tornTails)
			return
		}
		if unsealed == 0 {
			break
		}
		if _, err := s.RecoverSettlementJournalFenced(drainCtx, 0); err != nil {
			slog.Warn("replication fence journal recovery pass failed", "error", err)
		}
		if s.fenceEpoch() != myEpoch {
			writeError(w, http.StatusConflict, "invalid_request_error", "replication_fence_aborted", "Replication fence was superseded or cleared while draining")
			return
		}
		unsealed, quarantined, malformed, tornTails, err = s.JournalStatus()
		if s.fenceEpoch() != myEpoch {
			writeError(w, http.StatusConflict, "invalid_request_error", "replication_fence_aborted", "Replication fence was superseded or cleared while draining")
			return
		}
		if err != nil {
			slog.Warn("replication fence journal scan failed", "error", err)
			s.writeFenceConflict(w, "journal_scan_failed", -1, 0, 0, 0)
			return
		}
		if malformed > 0 || tornTails > 0 {
			s.writeFenceConflict(w, "journal_corrupt", unsealed, quarantined, malformed, tornTails)
			return
		}
		if quarantined > 0 {
			s.writeFenceConflict(w, "journal_quarantined", unsealed, quarantined, malformed, tornTails)
			return
		}
		if unsealed == 0 {
			break
		}
		select {
		case <-drainCtx.Done():
			if s.fenceEpoch() != myEpoch {
				writeError(w, http.StatusConflict, "invalid_request_error", "replication_fence_aborted", "Replication fence was superseded or cleared while draining")
				return
			}
			s.writeFenceConflict(w, "journal_drain_timeout", unsealed, quarantined, malformed, tornTails)
			return
		case <-time.After(fenceJournalRetryInterval):
		}
	}

	// Step 5: verify our epoch still holds and mark drained + primary replica
	// sources fenced so GET /peer/v1/databases reports fenced=true and final
	// sync passes bypass HashRest cooldown.
	s.replicationFence.mu.Lock()
	if s.replicationFence.epoch != myEpoch {
		s.replicationFence.mu.Unlock()
		writeError(w, http.StatusConflict, "invalid_request_error", "replication_fence_aborted", "Replication fence was superseded or cleared while draining")
		return
	}
	if s.InFlightBuyerRequests() > 0 || s.BackgroundWritersInFlight() > 0 {
		s.replicationFence.mu.Unlock()
		pending, q, m, tt, _ := s.JournalStatus()
		s.writeFenceConflict(w, "drain_timeout", pending, q, m, tt)
		return
	}
	s.replicationFence.drained.Store(true)
	if s.replicationFence.hooks.SetFenced != nil {
		s.replicationFence.hooks.SetFenced(true)
	}
	s.replicationFence.mu.Unlock()

	slog.Info("replication fence complete; primary quiet and ready for final sync")
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                           true,
		"fenced":                       true,
		"drained":                      true,
		"in_flight":                    0,
		"background_writers_in_flight": 0,
		"journal_pending":              0,
		"journal_quarantined":          0,
		"journal_malformed":            0,
		"journal_torn_tails":           0,
		"sources":                      s.replicationGenerations(),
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
	s.SetReplicationFenced(false)
	slog.Info("replication fence cleared; primary accepting traffic")
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                           true,
		"fenced":                       false,
		"drained":                      false,
		"draining":                     s.NotReady(),
		"in_flight":                    s.InFlightBuyerRequests(),
		"background_writers_in_flight": s.BackgroundWritersInFlight(),
		"sources":                      s.replicationGenerations(),
	})
}
