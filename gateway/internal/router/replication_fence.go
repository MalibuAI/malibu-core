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
	defaultFenceDrainTimeout  = 45 * time.Second
	maxFenceDrainTimeout      = 300 * time.Second
	fenceDrainPollInterval    = 25 * time.Millisecond
	fenceJournalRetryInterval = 500 * time.Millisecond
	// fencePrepareTimeout bounds the BeforeFence hook. scripts/ops/gateway-roll.sh
	// allows for it on top of the drain timeout.
	fencePrepareTimeout = 120 * time.Second
)

// ReplicationFenceHooks connects the router's operator fence endpoints to the
// primary replication sources owned by cmd/gateway.
type ReplicationFenceHooks struct {
	Role string
	// BeforeFence runs while traffic is still served, before a fence request
	// takes effect. An error refuses the fence. With skipFullHash it only
	// checks; warnings go into the answer.
	BeforeFence     func(ctx context.Context, skipFullHash bool) (warnings []string, err error)
	SetFenced       func(bool)
	Generations     func() map[string]string
	DemoteReset     func(ctx context.Context) ([]string, error)
	TriggerShutdown func()
}

type replicationFenceState struct {
	mu                 sync.Mutex
	fenced             atomic.Bool
	drained            atomic.Bool
	demoting           bool
	demoted            bool
	demoteRunning      bool
	demoteExpectedGens map[string]string
	demoteRemoved      []string
	inFlight           atomic.Int64
	bgInFlight         atomic.Int64
	epoch              uint64
	drainCancel        context.CancelFunc
	hooks              ReplicationFenceHooks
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

// ReplicationDemotingOrDemoted reports whether demote-reset has started or
// finished on this primary.
func (s *Server) ReplicationDemotingOrDemoted() bool {
	if s == nil {
		return false
	}
	s.replicationFence.mu.Lock()
	v := s.replicationFence.demoting || s.replicationFence.demoted
	s.replicationFence.mu.Unlock()
	return v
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
	if s.replicationFence.demoting || s.replicationFence.demoted {
		return
	}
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

func (s *Server) writeFenceConflict(w http.ResponseWriter, code string, warnings []string, pending, quarantined, malformed, tornTails int64) {
	w.Header().Set("Cache-Control", "no-store")
	resp := map[string]any{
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
	}
	if len(warnings) > 0 {
		resp["warnings"] = warnings
	}
	writeJSON(w, http.StatusConflict, resp)
}

func (s *Server) handleAdminReplicationStatus(w http.ResponseWriter, r *http.Request) {
	if !s.adminReadAuthorized(w, r) {
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	s.replicationFence.mu.Lock()
	demoting := s.replicationFence.demoting
	demoted := s.replicationFence.demoted
	s.replicationFence.mu.Unlock()

	var unsealed, quarantined, malformed, tornTails int64
	journalErr := ""
	if !demoting && !demoted {
		var err error
		unsealed, quarantined, malformed, tornTails, err = s.JournalStatus()
		if err != nil {
			slog.Warn("admin replication status journal scan failed", "error", err)
			journalErr = "journal_scan_failed"
			unsealed = -1
		}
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
		"demoting":                     demoting,
		"demoted":                      demoted,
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
	if !s.replicationAuthorized(w, r) {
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
	skipFullHash := false
	if r.Body != nil {
		var req struct {
			DrainTimeoutSeconds *int `json:"drain_timeout_seconds"`
			SkipFullHash        bool `json:"skip_full_hash"`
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
		skipFullHash = req.SkipFullHash
	}

	// Step 0: whatever takes long and does not need a quiet primary runs before
	// the fence. A primary that is already fenced (a retry after a drain
	// timeout) passed this when it was fenced.
	startEpoch := s.fenceEpoch()
	var warnings []string
	if hook := s.replicationFence.hooks.BeforeFence; hook != nil && !s.ReplicationFenced() {
		if skipFullHash {
			slog.Warn("replication fence: the operator skipped the full hash; the final pass relies on tracked pages alone")
		}
		prepCtx, prepCancel := context.WithTimeout(r.Context(), fencePrepareTimeout)
		var err error
		warnings, err = hook(prepCtx, skipFullHash)
		prepCancel()
		if err == nil {
			err = r.Context().Err() // the operator gave up: do not fence behind their back
		}
		if err != nil {
			slog.Warn("replication fence refused: preparation failed", "error", err)
			writeError(w, http.StatusConflict, "invalid_request_error", "replication_fence_prepare_failed", "The primary could not verify its databases before fencing; it is not fenced")
			return
		}
	}

	// Step 1: activate the fence under mu, mint a new drain epoch + cancel func,
	// and release mu immediately so POST /admin/replication/unfence can abort a
	// stuck drain without blocking for up to 300s.
	drainCtx, cancel := context.WithTimeout(r.Context(), timeout)
	s.replicationFence.mu.Lock()
	if s.replicationFence.demoting || s.replicationFence.demoted {
		s.replicationFence.mu.Unlock()
		cancel()
		writeError(w, http.StatusConflict, "invalid_request_error", "replication_demote_in_progress", "Primary is demoting or already demoted")
		return
	}
	if s.replicationFence.epoch != startEpoch {
		s.replicationFence.mu.Unlock()
		cancel()
		writeError(w, http.StatusConflict, "invalid_request_error", "replication_fence_aborted", "Replication fence was superseded or cleared while preparing")
		return
	}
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
		// A realtime session can outlast any drain timeout.
		s.endRealtimeSessions()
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
			s.writeFenceConflict(w, "drain_timeout", warnings, pending, q, m, tt)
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
		s.writeFenceConflict(w, "drain_timeout", warnings, pending, q, m, tt)
		return
	}
	if err := s.FlushSellerRouting(drainCtx); err != nil {
		if s.fenceEpoch() != myEpoch {
			writeError(w, http.StatusConflict, "invalid_request_error", "replication_fence_aborted", "Replication fence was superseded or cleared while draining")
			return
		}
		pending, q, m, tt, _ := s.JournalStatus()
		s.writeFenceConflict(w, "drain_timeout", warnings, pending, q, m, tt)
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
			s.writeFenceConflict(w, "journal_scan_failed", warnings, -1, 0, 0, 0)
			return
		}
		if malformed > 0 || tornTails > 0 {
			s.writeFenceConflict(w, "journal_corrupt", warnings, unsealed, quarantined, malformed, tornTails)
			return
		}
		if quarantined > 0 {
			s.writeFenceConflict(w, "journal_quarantined", warnings, unsealed, quarantined, malformed, tornTails)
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
			s.writeFenceConflict(w, "journal_scan_failed", warnings, -1, 0, 0, 0)
			return
		}
		if malformed > 0 || tornTails > 0 {
			s.writeFenceConflict(w, "journal_corrupt", warnings, unsealed, quarantined, malformed, tornTails)
			return
		}
		if quarantined > 0 {
			s.writeFenceConflict(w, "journal_quarantined", warnings, unsealed, quarantined, malformed, tornTails)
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
			s.writeFenceConflict(w, "journal_drain_timeout", warnings, unsealed, quarantined, malformed, tornTails)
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
		s.writeFenceConflict(w, "drain_timeout", warnings, pending, q, m, tt)
		return
	}
	s.replicationFence.drained.Store(true)
	if s.replicationFence.hooks.SetFenced != nil {
		s.replicationFence.hooks.SetFenced(true)
	}
	s.replicationFence.mu.Unlock()

	slog.Info("replication fence complete; primary quiet and ready for final sync")
	w.Header().Set("Cache-Control", "no-store")
	resp := map[string]any{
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
	}
	if len(warnings) > 0 {
		resp["warnings"] = warnings
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAdminReplicationUnfence(w http.ResponseWriter, r *http.Request) {
	if !s.replicationAuthorized(w, r) {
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
	if s.replicationFence.demoting || s.replicationFence.demoted {
		s.replicationFence.mu.Unlock()
		writeError(w, http.StatusConflict, "invalid_request_error", "replication_demote_in_progress", "Primary is demoting or already demoted")
		return
	}
	s.replicationFence.mu.Unlock()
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

const demoteResetConfirmPhrase = "reset-fenced-primary"

func (s *Server) handleAdminReplicationDemoteReset(w http.ResponseWriter, r *http.Request) {
	if !s.replicationAuthorized(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if s.replicationFence.hooks.Role != "primary" || s.replicationFence.hooks.DemoteReset == nil {
		writeError(w, http.StatusConflict, "invalid_request_error", "replication_not_primary", "Replication demote-reset is only available on a primary gateway")
		return
	}
	var req struct {
		Confirm             string            `json:"confirm"`
		ExpectedGenerations map[string]string `json:"expected_generations"`
	}
	if r.Body == nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid demote-reset request body")
		return
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid demote-reset request body")
		return
	}
	if extraErr := dec.Decode(&struct{}{}); extraErr != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid demote-reset request body")
		return
	}
	if req.Confirm != demoteResetConfirmPhrase {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_demote_confirmation", "confirm must equal \"reset-fenced-primary\"")
		return
	}
	if len(req.ExpectedGenerations) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_demote_confirmation", "expected_generations must be non-empty")
		return
	}

	s.replicationFence.mu.Lock()
	if s.replicationFence.demoted {
		if !sameStringMap(s.replicationFence.demoteExpectedGens, req.ExpectedGenerations) {
			s.replicationFence.mu.Unlock()
			writeError(w, http.StatusConflict, "invalid_request_error", "replication_generation_mismatch", "Primary generations do not match demoted expected_generations")
			return
		}
		removed := append([]string(nil), s.replicationFence.demoteRemoved...)
		s.replicationFence.mu.Unlock()
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":              true,
			"demoted":         true,
			"already_demoted": true,
			"removed_files":   removed,
		})
		return
	}
	if s.replicationFence.demoteRunning {
		s.replicationFence.mu.Unlock()
		writeError(w, http.StatusConflict, "invalid_request_error", "replication_demote_in_progress", "Primary demote-reset is already in progress")
		return
	}
	if s.replicationFence.demoting {
		// Retry after a transient close/wipe failure (e.g., ErrSourceBusy or
		// temporary filesystem error): require exact same expected_generations.
		if !sameStringMap(s.replicationFence.demoteExpectedGens, req.ExpectedGenerations) {
			s.replicationFence.mu.Unlock()
			writeError(w, http.StatusConflict, "invalid_request_error", "replication_generation_mismatch", "Primary generations do not match demoting expected_generations")
			return
		}
		s.replicationFence.demoteRunning = true
		s.replicationFence.mu.Unlock()
	} else {
		if !s.replicationFence.fenced.Load() || !s.replicationFence.drained.Load() {
			s.replicationFence.mu.Unlock()
			writeError(w, http.StatusConflict, "invalid_request_error", "replication_not_fenced_drained", "Primary must be fenced and drained before demote-reset")
			return
		}
		if s.InFlightBuyerRequests() > 0 || s.BackgroundWritersInFlight() > 0 {
			s.replicationFence.mu.Unlock()
			writeError(w, http.StatusConflict, "invalid_request_error", "replication_requests_in_flight", "Primary still has in-flight requests or background writers")
			return
		}
		unsealed, quarantined, malformed, tornTails, err := s.JournalStatus()
		if err != nil || unsealed != 0 || quarantined != 0 || malformed != 0 || tornTails != 0 {
			s.replicationFence.mu.Unlock()
			writeError(w, http.StatusConflict, "invalid_request_error", "replication_journal_not_empty", "Settlement journal must be clean before demote-reset")
			return
		}
		actual := s.replicationGenerations()
		if len(actual) == 0 || !sameStringMap(actual, req.ExpectedGenerations) {
			s.replicationFence.mu.Unlock()
			writeError(w, http.StatusConflict, "invalid_request_error", "replication_generation_mismatch", "Primary generations do not match expected_generations")
			return
		}
		// Mark demoting irreversibly before closing stores or removing files so
		// unfence can never reopen a partially torn-down primary.
		s.replicationFence.demoting = true
		s.replicationFence.demoteRunning = true
		s.replicationFence.demoteExpectedGens = copyStringMap(req.ExpectedGenerations)
		s.replicationFence.epoch++
		if s.replicationFence.drainCancel != nil {
			s.replicationFence.drainCancel()
			s.replicationFence.drainCancel = nil
		}
		s.MarkNotReady()
		s.replicationFence.mu.Unlock()
	}

	removed, err := s.replicationFence.hooks.DemoteReset(r.Context())
	if err != nil {
		s.replicationFence.mu.Lock()
		s.replicationFence.demoteRunning = false
		s.replicationFence.mu.Unlock()
		slog.Error("replication demote-reset failed; primary remains irreversibly demoting", "error", err)
		writeError(w, http.StatusInternalServerError, "server_error", "demote_reset_failed", "Failed to reset demoted primary databases")
		return
	}
	s.replicationFence.mu.Lock()
	s.replicationFence.demoteRunning = false
	s.replicationFence.demoted = true
	s.replicationFence.demoteRemoved = append([]string(nil), removed...)
	s.replicationFence.mu.Unlock()

	slog.Info("replication demote-reset complete; shutting down primary", "removed_files", len(removed))
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"demoted":       true,
		"removed_files": removed,
	})
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	if s.replicationFence.hooks.TriggerShutdown != nil {
		go func() {
			time.Sleep(250 * time.Millisecond)
			s.replicationFence.hooks.TriggerShutdown()
		}()
	}
}

func sameStringMap(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || va == "" || va != vb {
			return false
		}
	}
	return true
}

func copyStringMap(src map[string]string) map[string]string {
	out := make(map[string]string, len(src))
	for k, v := range src {
		out[k] = v
	}
	return out
}
