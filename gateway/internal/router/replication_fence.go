package router

import (
	"context"
	"encoding/json"
	"errors"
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
	journalTornRescans        = 5
	journalTornPause          = 20 * time.Millisecond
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
	// RetiredSellerFiles names what is left on disk of a retired seller
	// database; nil when there is none to look for. It may be unset.
	RetiredSellerFiles func() *[]string
	// JournalAdoption reports the adoption of a replicated settlement
	// journal after an unplanned promotion; a pending one counts in the
	// journal counters (JournalStatus). AdoptJournal starts one on operator
	// request; DiscardJournal archives a blocked mirror on operator request.
	// Each may be unset.
	JournalAdoption func() JournalAdoptionStatus
	AdoptJournal    func(ctx context.Context, force bool) (JournalAdoptionStatus, error)
	DiscardJournal  func(ctx context.Context) (JournalAdoptionStatus, error)

	// The hooks below are set for an automatic role only.

	// PersistFence records the fence on disk before it counts as drained, and
	// removes the record before an unfence, so a restart in between does not
	// serve databases that a peer may have taken over. answers: answers still
	// run and will end on the peer's databases. Called again once
	// Answers.HandedOver, when no force may lift the fence any more.
	PersistFence func(fenced, answers bool) error
	// CheckFence refuses a fence unless the peer is a standby: any other peer
	// could not take over, or could not let this gateway step back
	// afterwards. A peer that does not answer is ErrPeerUnclear: it refuses a
	// preparation, and is a warning on a fence, because a gateway with the
	// plain standby role has no peer listener.
	CheckFence func(ctx context.Context) error
	// CheckUnfence refuses an unfence once a peer has taken over. A peer that
	// does not say that it is a standby is ErrPeerUnclear: it may be about to
	// serve.
	CheckUnfence func(ctx context.Context) error
	// CheckDemote refuses a demote-reset unless a peer serves a newer
	// generation of the same databases.
	CheckDemote func(ctx context.Context) error
	// ManagedFrontDoor: the public listener in front follows FrontDoorPath.
	// demote-reset closes it before it closes the databases.
	ManagedFrontDoor bool
	// Peer lets a fenced primary hold new requests and forward them to the
	// peer once that one serves. Without it they get a 503.
	Peer *SwitchPeer
	// Answers lets running answers go on after the handoff. Without it, or
	// with a peer that cannot take their store calls, a fence waits for them.
	Answers AnswerHandoff
}

// ErrPeerUnclear: the peer does not say that it is a standby, nor that it
// serves. An operator who knows better may go on with force.
var ErrPeerUnclear = errors.New("the peer does not answer as a standby")

type replicationFenceState struct {
	mu                 sync.Mutex
	unfence            sync.Mutex // one unfence at a time
	fenced             atomic.Bool
	drained            atomic.Bool
	demoting           bool
	demoted            bool
	demoteRunning      bool
	demoteExpectedGens map[string]string
	demoteRemoved      []string
	inFlight           atomic.Int64
	answers            atomic.Int64 // those of inFlight that are answers
	carry              atomic.Bool  // answers go on after the handoff
	closed             atomic.Bool  // not fenced any more, the databases still closed
	recorded           bool         // the takeover is on disk, or the reset has begun
	bgInFlight         atomic.Int64
	epoch              uint64
	drainCancel        context.CancelFunc
	doorClosedSeen     chan struct{}
	doorClosedOnce     sync.Once
	hooks              ReplicationFenceHooks
}

// open reports whether new work may start: not fenced, and the databases are
// open. An unfence that ends fenced again sets fenced before it clears closed,
// so fenced is read last.
func (f *replicationFenceState) open() bool {
	return !f.fenced.Load() && !f.closed.Load() && !f.fenced.Load()
}

// WithReplicationFence wires primary replication fence/unfence/status hooks
// into the router.
func WithReplicationFence(hooks ReplicationFenceHooks) Option {
	return func(s *Server) {
		s.replicationFence.hooks = hooks
		s.replicationFence.doorClosedSeen = make(chan struct{})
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
	s.setReplicationFencedLocked(fenced, false)
}

// setReplicationFencedLocked: with keepHold, held requests stay held although
// the fence is lifted, until settleSwitchHold.
func (s *Server) setReplicationFencedLocked(fenced, keepHold bool) {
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
	if !fenced && !keepHold {
		if err := s.thawAnswers(); err != nil {
			slog.Error("CRITICAL replication: the fence is lifted but the databases stay closed for writes", "error", err)
		}
		s.switchHold.end() // after the fence is lifted: they are served here
	}
}

// clearReplicationFence removes the recorded fence, then lifts it. Under one
// lock, so a fence that completes at the same time cannot lose its record.
// Held requests stay held; the caller ends that with settleSwitchHold.
func (s *Server) clearReplicationFence() error {
	s.replicationFence.mu.Lock()
	if persist := s.replicationFence.hooks.PersistFence; persist != nil && !s.replicationFence.demoting && !s.replicationFence.demoted {
		// Not a handoff candidate from here on, whatever happens next.
		s.replicationFence.drained.Store(false)
		if err := persist(false, false); err != nil {
			s.replicationFence.mu.Unlock()
			return err
		}
	}
	if !s.replicationFence.demoting && !s.replicationFence.demoted {
		s.switchHold.setConfirming(true)
		// Before the fence is lifted: until the databases are open again no new
		// request and no background writer may start.
		s.replicationFence.closed.Store(s.replicationFence.carry.Load())
	}
	s.setReplicationFencedLocked(false, true)
	s.replicationFence.mu.Unlock()
	return nil
}

// settleSwitchHold opens the databases for the running answers and lets the
// held requests be served here, unless a new fence has taken them over.
func (s *Server) settleSwitchHold() error {
	s.replicationFence.mu.Lock()
	defer s.replicationFence.mu.Unlock()
	if s.ReplicationFenced() {
		s.switchHold.setConfirming(false)
		s.replicationFence.closed.Store(false)
		return nil
	}
	if err := s.thawAnswers(); err != nil {
		return err
	}
	s.replicationFence.closed.Store(false)
	s.switchHold.end()
	return nil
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

// blockingRequests returns how many running requests a handoff waits for.
func (s *Server) blockingRequests() int {
	n := s.InFlightBuyerRequests()
	if s.replicationFence.carry.Load() {
		// Read after the total, which a request joins first and leaves last.
		n -= int(s.replicationFence.answers.Load())
	}
	return max(n, 0)
}

// HandoffInFlight is what a peer must still wait for before it takes over.
func (s *Server) HandoffInFlight() int {
	return s.blockingRequests() + s.BackgroundWritersInFlight()
}

// HandoffJournalPending counts the settlement journal's records that keep a
// peer from taking over. The effects of answers that go on do not.
func (s *Server) HandoffJournalPending() (int64, error) {
	unsealed, quarantined, malformed, tornTails, err := s.JournalStatus()
	if s.replicationFence.carry.Load() {
		// A pending adoption still counts: no answer goes on in it.
		unsealed = s.journalAdoption().Pending()
	}
	return unsealed + quarantined + malformed + tornTails, err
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
	if !s.replicationFence.open() {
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
// counts for unsealed, quarantined, malformed, and torn-tail entries. A
// pending journal adoption adds its unsealed effects and re-checks (at least
// 1) and its quarantined effects.
func (s *Server) JournalStatus() (unsealed, quarantined, malformed, tornTails int64, err error) {
	if s == nil {
		return 0, 0, 0, 0, nil
	}
	adoption := s.journalAdoption()
	unsealed, quarantined, malformed, tornTails, err = s.localJournalStatus()
	if err != nil {
		return 0, 0, 0, 0, err
	}
	if adoption.State == JournalAdoptionPending {
		unsealed += adoption.Pending()
		quarantined += adoption.Quarantined
	}
	return unsealed, quarantined, malformed, tornTails, nil
}

func (s *Server) localJournalStatus() (unsealed, quarantined, malformed, tornTails int64, err error) {
	if s.journal == nil {
		return 0, 0, 0, 0, nil
	}
	res, err := s.journal.Scan()
	// A record that is being written looks like a torn one.
	for i := 0; i < journalTornRescans && err == nil && res.TornTails > 0 && s.replicationFence.answers.Load() > 0; i++ {
		time.Sleep(journalTornPause)
		res, err = s.journal.Scan()
	}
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
	if path == "/healthz" || path == "/readyz" || path == "/metrics" || path == "/v1/status" || path == FrontDoorPath {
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
	if !s.replicationFence.open() {
		s.replicationFence.inFlight.Add(-1)
		return nil, true
	}
	if !answerRequest(r) {
		return func() {
			s.replicationFence.inFlight.Add(-1)
		}, false
	}
	s.replicationFence.answers.Add(1)
	return func() {
		s.replicationFence.answers.Add(-1)
		s.replicationFence.inFlight.Add(-1)
	}, false
}

const replicationFencedMessage = "The API is briefly handing over to another instance. Please retry shortly."

func (s *Server) writeReplicationFenced(w http.ResponseWriter, r *http.Request) {
	if s.anthropicRoute(r) {
		writeAnthropicMessagesError(w, http.StatusServiceUnavailable, "server_error", "replication_fenced", replicationFencedMessage)
		return
	}
	writeError(w, http.StatusServiceUnavailable, "server_error", "replication_fenced", replicationFencedMessage)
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
	if s.replicationFence.hooks.JournalAdoption != nil {
		resp["journal_adoption"] = s.journalAdoption()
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
	demoteRunning := s.replicationFence.demoteRunning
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
		"demote_running":               demoteRunning,
		"in_flight":                    s.InFlightBuyerRequests(),
		"running_answers":              s.replicationFence.answers.Load(),
		"background_writers_in_flight": s.BackgroundWritersInFlight(),
		"journal_pending":              unsealed,
		"journal_quarantined":          quarantined,
		"journal_malformed":            malformed,
		"journal_torn_tails":           tornTails,
		"sources":                      s.replicationGenerations(),
	}
	if s.replicationFence.hooks.JournalAdoption != nil {
		resp["journal_adoption"] = s.journalAdoption()
	}
	if s.replicationFence.hooks.ManagedFrontDoor {
		resp["automatic_role"] = true
		resp["hold"] = s.switchHoldStatus()
		resp["answers_go_on"] = s.replicationFence.carry.Load()
	}
	if journalErr != "" {
		resp["journal_error"] = journalErr
	}
	if list := s.replicationFence.hooks.RetiredSellerFiles; list != nil {
		if files := list(); files != nil {
			resp["retired_seller_files"] = *files
		}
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
	skipFullHash, prepareOnly := false, false
	if r.Body != nil {
		var req struct {
			DrainTimeoutSeconds *int `json:"drain_timeout_seconds"`
			SkipFullHash        bool `json:"skip_full_hash"`
			// PrepareOnly runs the preparation and does not fence. Once the
			// standby has made a pass after it, the fenced final pass copies
			// only what changed since.
			PrepareOnly bool `json:"prepare_only"`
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
		skipFullHash, prepareOnly = req.SkipFullHash, req.PrepareOnly
	}

	// Step 0: whatever takes long and does not need a quiet primary runs before
	// the fence. A primary that is already fenced (a retry after a drain
	// timeout) passed this when it was fenced.
	startEpoch := s.fenceEpoch()
	var warnings []string
	if s.journalAdoption().Pending() > 0 {
		// Until the replicated journal of the former primary is adopted,
		// this gateway's databases may lack its bills: no handoff.
		pending, q, m, tt, _ := s.JournalStatus()
		s.writeFenceConflict(w, "journal_adoption_pending", nil, pending, q, m, tt)
		return
	}
	// Requests are held only for a standby that takes forwarded ones.
	hold, carry := s.replicationFence.hooks.Peer != nil, false
	if s.ReplicationFenced() {
		hold = hold && s.switchHold.isOpen()
		carry = s.replicationFence.carry.Load()
	}
	if check := s.replicationFence.hooks.CheckFence; check != nil && !s.ReplicationFenced() {
		err := check(r.Context())
		if errors.Is(err, ErrPeerUnclear) && !prepareOnly {
			warnings = append(warnings, "the other gateway does not answer on the peer channel; this one can only step back once it does")
			err = nil
		}
		if err != nil {
			slog.Warn("replication fence refused", "error", err)
			writeError(w, http.StatusConflict, "invalid_request_error", "replication_peer_not_standby", "No standby answers this primary on the peer channel; it is not fenced")
			return
		}
	}
	if hook := s.replicationFence.hooks.BeforeFence; hook != nil && !s.ReplicationFenced() {
		if skipFullHash {
			slog.Warn("replication fence: the operator skipped the full hash; the final pass relies on tracked pages alone")
		}
		prepCtx, prepCancel := context.WithTimeout(r.Context(), fencePrepareTimeout)
		more, err := hook(prepCtx, skipFullHash)
		warnings = append(warnings, more...)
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

	if prepareOnly {
		if s.ReplicationFenced() {
			writeError(w, http.StatusConflict, "invalid_request_error", "replication_already_fenced", "The primary is already fenced")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "prepared": true, "fenced": false, "sources": s.replicationGenerations(), "warnings": warnings})
		return
	}

	if hold && !s.ReplicationFenced() {
		if hold, carry = s.replicationFence.hooks.Peer.Ready(r.Context()); !hold && r.Context().Err() == nil {
			hold, carry = s.replicationFence.hooks.Peer.Ready(r.Context())
		}
		carry = carry && hold && s.replicationFence.hooks.Answers != nil
		if err := r.Context().Err(); err != nil {
			slog.Warn("replication fence refused: the caller left", "error", err)
			writeError(w, http.StatusConflict, "invalid_request_error", "replication_fence_prepare_failed", "The caller left before the fence; the primary is not fenced")
			return
		}
		if !hold {
			warnings = append(warnings, "new requests are refused during this fence, not held: the other gateway does not report that it takes forwarded requests")
		} else if !carry {
			warnings = append(warnings, "this fence waits for the running answers: the other gateway does not run the same version of their store calls")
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
	if s.replicationFence.epoch != startEpoch || s.replicationFence.closed.Load() {
		s.replicationFence.mu.Unlock()
		cancel()
		writeError(w, http.StatusConflict, "invalid_request_error", "replication_fence_aborted", "Replication fence was superseded or cleared while preparing")
		return
	}
	if s.replicationFence.drained.Load() {
		// A repeated call. Draining again would for a moment tell a peer that is
		// taking over that this primary is not fenced.
		s.replicationFence.mu.Unlock()
		cancel()
		s.writeFenced(w, warnings)
		return
	}
	s.replicationFence.epoch++
	myEpoch := s.replicationFence.epoch
	if s.replicationFence.drainCancel != nil {
		s.replicationFence.drainCancel()
	}
	s.replicationFence.drainCancel = cancel
	if hold {
		s.switchHold.begin(timeout + switchHoldMargin)
	}
	s.replicationFence.carry.Store(carry)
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
	// writers to complete, except answers that go on after the handoff.
	for s.blockingRequests() > 0 || s.BackgroundWritersInFlight() > 0 {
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
		if s.journalAdoption().Pending() > 0 {
			s.writeFenceConflict(w, "journal_adoption_pending", warnings, unsealed, quarantined, malformed, tornTails)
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
		if unsealed == 0 || carry {
			// What an answer that goes on has not settled stays in this
			// journal and is settled on the peer's databases.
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
	if s.blockingRequests() > 0 || s.BackgroundWritersInFlight() > 0 {
		s.replicationFence.mu.Unlock()
		pending, q, m, tt, _ := s.JournalStatus()
		s.writeFenceConflict(w, "drain_timeout", warnings, pending, q, m, tt)
		return
	}
	if carry {
		// From here on nothing changes the databases; the answers' writes wait.
		// Under the lock, so an unfence comes either before it or after it.
		if err := s.freezeAnswers(drainCtx); err != nil {
			s.replicationFence.mu.Unlock()
			slog.Error("replication fence: the databases could not be closed for writes", "error", err)
			writeError(w, http.StatusInternalServerError, "server_error", "replication_fence_freeze_failed", "The databases could not be closed for writes; the primary is fenced but not ready for a handoff")
			return
		}
	}
	if persist := s.replicationFence.hooks.PersistFence; persist != nil {
		if err := persist(true, carry); err != nil {
			if thawErr := s.thawAnswers(); thawErr != nil {
				slog.Error("replication fence: the databases stay closed for writes", "error", thawErr)
			}
			s.replicationFence.carry.Store(carry) // for a repeated fence call
			s.replicationFence.mu.Unlock()
			slog.Error("replication fence could not be recorded on disk; not ready for a handoff", "error", err)
			writeError(w, http.StatusInternalServerError, "server_error", "replication_fence_persist_failed", "The fence could not be recorded; the primary is fenced but not ready for a handoff")
			return
		}
	}
	s.replicationFence.drained.Store(true)
	if s.replicationFence.hooks.SetFenced != nil {
		s.replicationFence.hooks.SetFenced(true)
	}
	s.watchSwitchPeer()
	s.replicationFence.mu.Unlock()

	slog.Info("replication fence complete; primary quiet and ready for final sync")
	s.writeFenced(w, warnings)
}

func (s *Server) writeFenced(w http.ResponseWriter, warnings []string) {
	w.Header().Set("Cache-Control", "no-store")
	resp := map[string]any{
		"ok":                           true,
		"fenced":                       true,
		"drained":                      true,
		"in_flight":                    0,
		"running_answers":              s.replicationFence.answers.Load(),
		"answers_go_on":                s.replicationFence.carry.Load(),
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
	// A repeated call waits: while the first one asks the peer, this gateway is
	// not fenced any more, and the repeat would open the databases unasked.
	force, bodyOK := DecodeUnfence(w, r) // before the lock: a caller can be slow
	s.replicationFence.unfence.Lock()
	defer s.replicationFence.unfence.Unlock()
	wasFenced := s.ReplicationFenced()
	s.replicationFence.mu.Lock()
	if s.replicationFence.demoting || s.replicationFence.demoted {
		s.replicationFence.mu.Unlock()
		writeError(w, http.StatusConflict, "invalid_request_error", "replication_demote_in_progress", "Primary is demoting or already demoted")
		return
	}
	s.replicationFence.mu.Unlock()
	if h := s.replicationFence.hooks.Answers; h != nil && h.HandedOver() {
		// Seen serving once: it may hold buyers' writes that are not here,
		// whatever it answers now.
		writeError(w, http.StatusConflict, "invalid_request_error", "replication_superseded", "A peer has taken over these databases; this primary cannot be unfenced")
		return
	}
	// A caller that hangs up must not turn the peer's answer into no answer.
	ctx := context.WithoutCancel(r.Context())
	if check := s.replicationFence.hooks.CheckUnfence; check != nil && wasFenced {
		if !bodyOK {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid unfence request body")
			return
		}
		err := check(ctx)
		if errors.Is(err, ErrPeerUnclear) {
			if !force {
				slog.Warn("replication unfence refused", "error", err)
				writeError(w, http.StatusConflict, "invalid_request_error", "replication_peer_unclear", PeerUnclearMessage)
				return
			}
			slog.Warn("replication unfence: forced by the operator although the peer does not answer as a standby")
			err = nil
		}
		if err != nil {
			slog.Warn("replication unfence refused", "error", err)
			writeError(w, http.StatusConflict, "invalid_request_error", "replication_superseded", "A peer has taken over these databases; this primary cannot be unfenced")
			return
		}
	}
	if err := s.clearReplicationFence(); err != nil {
		slog.Error("replication unfence failed", "error", err)
		writeError(w, http.StatusInternalServerError, "server_error", "replication_unfence_failed", "The fence record could not be removed; the primary stays fenced")
		return
	}
	if check := s.replicationFence.hooks.CheckUnfence; check != nil && wasFenced {
		// The peer may have come up as a primary since it was asked, and have
		// seen this one still fenced. It answers as a primary before it does.
		err := check(ctx)
		for i := 0; i < 2 && errors.Is(err, ErrPeerUnclear); i++ {
			time.Sleep(200 * time.Millisecond)
			err = check(ctx)
		}
		if err != nil && !errors.Is(err, ErrPeerUnclear) {
			slog.Error("CRITICAL replication: a peer took over during the unfence; fenced again", "error", err)
			s.refence()
			_ = s.settleSwitchHold() // still held; the watcher forwards them
			writeError(w, http.StatusConflict, "invalid_request_error", "replication_superseded", "The peer came up as a primary meanwhile; this primary is fenced again")
			return
		}
	}
	if err := s.settleSwitchHold(); err != nil {
		slog.Error("CRITICAL replication: the databases could not be opened again; fenced again", "error", err)
		s.refence()
		_ = s.settleSwitchHold()
		writeError(w, http.StatusConflict, "invalid_request_error", "replication_unfence_failed", "The databases could not be opened for writes, or the peer took over meanwhile; this primary is fenced again")
		return
	}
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

// refence stops new requests at once. It does not drain; a fence call does.
func (s *Server) refence() {
	s.replicationFence.mu.Lock()
	defer s.replicationFence.mu.Unlock()
	s.replicationFence.epoch++
	s.replicationFence.fenced.Store(true)
	s.replicationFence.drained.Store(false)
	if persist := s.replicationFence.hooks.PersistFence; persist != nil {
		if err := persist(true, s.replicationFence.carry.Load()); err != nil {
			slog.Error("replication fence could not be recorded on disk", "error", err)
		}
	}
	s.watchSwitchPeer()
}

// PeerUnclearMessage explains a refused unfence.
const PeerUnclearMessage = "The peer does not answer as a standby. If it was promoted, both would serve or accepted writes would be lost. Send force only after checking that it was not"

// DecodeUnfence reads the optional body of an unfence.
func DecodeUnfence(w http.ResponseWriter, r *http.Request) (force, ok bool) {
	if r.Body == nil {
		return false, true
	}
	var req struct {
		Force bool `json:"force"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); errors.Is(err, io.EOF) {
		return false, true
	} else if err != nil || !errors.Is(dec.Decode(&struct{}{}), io.EOF) {
		return false, false
	}
	return req.Force, true
}

// DemoteResetConfirmPhrase must be sent with a demote-reset.
const DemoteResetConfirmPhrase = "reset-fenced-primary"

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
	if req.Confirm != DemoteResetConfirmPhrase {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_demote_confirmation", "confirm must equal \"reset-fenced-primary\"")
		return
	}
	if len(req.ExpectedGenerations) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_demote_confirmation", "expected_generations must be non-empty")
		return
	}

	if check := s.replicationFence.hooks.CheckDemote; check != nil && !s.ReplicationDemotingOrDemoted() {
		if err := check(r.Context()); err != nil {
			slog.Warn("replication demote-reset refused", "error", err)
			writeError(w, http.StatusConflict, "invalid_request_error", "replication_peer_not_primary", "No peer serves a newer generation of these databases; refusing to remove them")
			return
		}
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
		if s.replicationFence.hooks.ManagedFrontDoor {
			s.writeDemoteRunning(w)
			return
		}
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
		if s.blockingRequests() > 0 || s.BackgroundWritersInFlight() > 0 {
			s.replicationFence.mu.Unlock()
			writeError(w, http.StatusConflict, "invalid_request_error", "replication_requests_in_flight", "Primary still has in-flight requests or background writers")
			return
		}
		unsealed, quarantined, malformed, tornTails, err := s.JournalStatus()
		if s.replicationFence.carry.Load() {
			// Settled below, before the databases go; a pending adoption is not.
			unsealed = s.journalAdoption().Pending()
		}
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

	// Without the request: answers may run for longer than a caller waits.
	done := make(chan demoteResult, 1)
	go s.runDemoteReset(done)
	var late <-chan time.Time
	if s.replicationFence.hooks.ManagedFrontDoor {
		timer := time.NewTimer(demoteAnswerAfter)
		defer timer.Stop()
		late = timer.C
	}
	var res demoteResult
	select {
	case res = <-done:
	case <-late:
		s.writeDemoteRunning(w)
		return
	}
	if res.err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "demote_reset_failed", "Failed to reset demoted primary databases")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":            true,
		"demoted":       true,
		"removed_files": res.removed,
	})
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (s *Server) writeDemoteRunning(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusAccepted, map[string]any{
		"ok": true, "demoted": false, "demote_running": true,
		"running_answers": s.replicationFence.answers.Load(),
	})
}

type demoteResult struct {
	removed []string
	err     error
}

// runDemoteReset ends this primary: it waits for everything that still runs,
// removes the databases and shuts the process down.
func (s *Server) runDemoteReset(done chan<- demoteResult) {
	ctx := context.Background()
	var removed []string
	var err error
	if s.replicationFence.hooks.ManagedFrontDoor {
		// The peer has newer databases, which was checked before.
		s.handOverAnswers()
		s.awaitFrontDoorClosed(ctx)
		s.drainAnswersAndForwards(ctx, answerDrainLimit)
		err = s.finishAnswers(ctx)
	}
	if err == nil {
		s.replicationFence.mu.Lock()
		s.replicationFence.recorded = true // the reset writes a record of its own
		s.replicationFence.mu.Unlock()
		removed, err = s.replicationFence.hooks.DemoteReset(ctx)
	}
	s.replicationFence.mu.Lock()
	s.replicationFence.demoteRunning = false
	if err == nil {
		s.replicationFence.demoted = true
		s.replicationFence.demoteRemoved = append([]string(nil), removed...)
	}
	s.replicationFence.mu.Unlock()
	done <- demoteResult{removed: removed, err: err}
	if err != nil {
		slog.Error("replication demote-reset failed; primary remains irreversibly demoting", "error", err)
		return
	}
	slog.Info("replication demote-reset complete; shutting down primary", "removed_files", len(removed))
	if s.replicationFence.hooks.TriggerShutdown != nil {
		time.Sleep(250 * time.Millisecond)
		s.replicationFence.hooks.TriggerShutdown()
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
