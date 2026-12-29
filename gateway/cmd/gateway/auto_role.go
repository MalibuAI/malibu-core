package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-gateway/internal/dbimport"
	"github.com/augstar/macprovider-gateway/internal/replica"
	"github.com/augstar/macprovider-gateway/internal/router"
	"github.com/augstar/macprovider-gateway/internal/storage/handoff"
)

// The automatic replication role (MACPROVIDER_GATEWAY_REPLICATION_ROLE=auto).
//
// Two gateways run the same deployment. At every start the files next to the
// databases say which one is the standby: a copy marker, or no database at
// all. Anything else is a primary's data, and that gateway serves only after
// startPrimary has ruled out that its peer took over.
//
// A role changes only on an operator's call. Promote makes the running
// standby the primary in the same process. demote-reset removes the old
// primary's databases and ends the process; its next start is a standby.
// Neither gateway ever promotes itself.

// mainDatabase is the database whose identity decides between two gateways.
const mainDatabase = "gateway"

// exitStandbyPromoted is runStandby's answer when an operator promoted the
// copies and the process should go on as the primary. Never an exit code.
const exitStandbyPromoted = -1

const (
	// peerCheckAttempts and peerCheckTimeout bound how long a primary's start
	// waits for a peer that does not answer.
	peerCheckAttempts = 3
	peerCheckTimeout  = 1500 * time.Millisecond
	peerCheckPause    = 250 * time.Millisecond
	// heldPeerInterval is how often a held gateway asks its peer again.
	heldPeerInterval = 2 * time.Second
)

func fileExists(path string) (bool, error) {
	if _, err := os.Lstat(path); err == nil {
		return true, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	return false, nil
}

// detectDiskRole reads the role from the files next to the databases.
func detectDiskRole(dbs map[string]string) (string, error) {
	for _, dbPath := range dbs {
		for _, suffix := range []string{replica.MarkerSuffix, replica.UnverifiedSuffix} {
			if ok, err := fileExists(dbPath + suffix); err != nil {
				return "", err
			} else if ok {
				return roleStandby, nil
			}
		}
	}
	ok, err := fileExists(dbs[mainDatabase])
	if err != nil {
		return "", err
	}
	if ok {
		return rolePrimary, nil
	}
	// No main database. Whatever else is left would keep a new copy from
	// ever starting; say so instead of following half of the databases.
	for name, dbPath := range dbs {
		for _, suffix := range []string{"", "-wal", "-journal", replica.IdentitySuffix} {
			if ok, err := fileExists(dbPath + suffix); err != nil {
				return "", err
			} else if ok {
				return "", fmt.Errorf("the main database is missing but %s%s of %q exists (if %q was previously retired, remove its leftover files before starting)", dbPath, suffix, name, name)
			}
		}
	}
	return roleStandby, nil
}

// prepareAutoRole finishes a demotion that a restart cut short, then reads
// the role from disk.
func prepareAutoRole(dbs map[string]string) (string, error) {
	state, err := replica.ReadHandover(dbs[mainDatabase])
	if err != nil {
		return "", err
	}
	if state == replica.HandoverDemoting {
		slog.Warn("replication: finishing an interrupted demote-reset")
		if _, err := wipeAndClearHandover(dbs); err != nil {
			return "", err
		}
	}
	role, err := detectDiskRole(dbs)
	if err != nil || role != roleStandby {
		return role, err
	}
	// It named the reservations in databases that are gone.
	if err := replica.ClearPairOwner(dbs[mainDatabase]); err != nil || state == "" {
		return role, err
	}
	// The record is about databases that are gone. Left behind, it would keep
	// this gateway from serving after its next promotion.
	slog.Warn("replication: removing the handover record of former databases", "state", state)
	return role, replica.ClearHandover(dbs[mainDatabase])
}

// checkAutoRole is prepareAutoRole for -check: it changes nothing.
func checkAutoRole(dbs map[string]string) (string, error) {
	state, err := replica.ReadHandover(dbs[mainDatabase])
	if err != nil {
		return "", err
	}
	if state == replica.HandoverDemoting {
		return "", errors.New("a demote-reset was cut short; the next start finishes it")
	}
	return detectDiskRole(dbs)
}

// wipeAndClearHandover removes the databases of a gateway whose handover
// record says demoting, and the record last, so a crash in between resumes.
func wipeAndClearHandover(dbs map[string]string) ([]string, error) {
	paths := make([]string, 0, len(dbs))
	for _, name := range sortedMapKeys(dbs) {
		paths = append(paths, dbs[name])
	}
	removed, err := wipeDemotedPrimaryDBs(paths)
	if err != nil {
		return removed, err
	}
	return removed, replica.ClearHandover(dbs[mainDatabase])
}

// peerView is what the peer's manifest says about this gateway's databases.
type peerView struct {
	Reachable bool
	Role      string
	Fenced    bool
	// SameData: the peer's main database has this one's identity.
	SameData bool
	// Newer: SameData, and the peer's generation is higher.
	Newer bool
	// Open: the peer takes buyers' requests.
	Open bool
	// Forwards: the peer, a standby, will take forwarded requests.
	Forwards bool
	// Answers: the peer takes, once it serves, the store calls of the answers
	// that go on here.
	Answers bool
}

// serving reports a peer that takes buyers' writes.
func (v peerView) serving() bool {
	return v.Reachable && v.Role == replica.PeerRolePrimary && !v.Fenced
}

// supersedes reports a peer that took over from these databases.
func (v peerView) supersedes() bool {
	return v.Reachable && v.Role == replica.PeerRolePrimary && v.Newer
}

// peerChecker asks the peer over the replication channel.
type peerChecker struct {
	client     *http.Client
	url        string
	forward    *http.Transport
	forwardURL *url.URL
}

func newPeerChecker(o replicationOptions) (*peerChecker, error) {
	id, err := o.peerIdentity()
	if err != nil {
		return nil, err
	}
	base, err := url.Parse(strings.TrimRight(o.PeerURL, "/") + replica.ForwardPrefix)
	if err != nil {
		return nil, err
	}
	return &peerChecker{client: id.Client(peerCheckTimeout), url: o.PeerURL, forward: id.ForwardTransport(), forwardURL: base}, nil
}

// look compares the peer with local, the main database's identity (known is
// false for a database that never served as a primary). A peer that answers
// something that cannot be read is an error, not an unreachable peer.
func (p *peerChecker) look(ctx context.Context, local replica.Identity, known bool) (peerView, error) {
	ctx, cancel := context.WithTimeout(ctx, peerCheckTimeout)
	defer cancel()
	m, err := replica.FetchDatabasesManifest(ctx, p.client, p.url)
	if err != nil {
		// No usable answer, one from another protocol version included, counts
		// as unreachable: a broken standby must not keep a primary down. After
		// a handoff the handover record decides, not this answer.
		return peerView{}, nil //nolint:nilerr // see above
	}
	v := peerView{Reachable: true, Role: m.Role, Fenced: m.Fenced, Open: m.Serving, Forwards: m.Forwards, Answers: m.Answers == handoff.Contract}
	if v.Role == "" {
		v.Role = replica.PeerRolePrimary
	}
	gen := m.Generations[mainDatabase]
	if gen == "" {
		return v, nil
	}
	peerID, peerGen, err := replica.ParseGeneration(gen)
	if err != nil {
		return peerView{}, err
	}
	if known {
		localID, localGen, err := replica.ParseGeneration(local.String())
		if err != nil {
			return peerView{}, err
		}
		v.SameData = peerID == localID
		v.Newer = v.SameData && peerGen > localGen
	}
	return v, nil
}

// supersededBy fails unless the peer took over from these databases.
func (p *peerChecker) supersededBy(ctx context.Context, local replica.Identity) error {
	v, err := p.look(ctx, local, true)
	if err != nil {
		return err
	}
	if !v.supersedes() {
		return fmt.Errorf("peer is not a newer primary (reachable %t, role %q, same data %t, newer %t)", v.Reachable, v.Role, v.SameData, v.Newer)
	}
	return nil
}

// primaryStart decides whether a gateway with a primary's databases serves.
type primaryStart struct {
	repl       replicationOptions
	dbs        map[string]string
	keys       standbyControlKeys
	journalDir string
	peer       *peerChecker

	mu       sync.Mutex
	reason   string
	lastPeer peerView
	busy     bool
	done     chan int
	finished bool

	// finishAnswers brings what this gateway's answers left in its journal to
	// the peer that took over. It may be nil.
	finishAnswers func(ctx context.Context, local replica.Identity) error
	// stopFinish ends a run of it early: an operator call wants to decide.
	stopFinish context.CancelFunc
	finishNext time.Time
	pending    bool   // answers are not all settled
	waitsFor   string // why not, for the operator
}

// startOutcome values of primaryStart.run.
const (
	startServe = iota
	startExit
)

func newPrimaryStart(o replicationOptions, dbs map[string]string, keys standbyControlKeys, journalDir string) (*primaryStart, error) {
	peer, err := newPeerChecker(o)
	if err != nil {
		return nil, err
	}
	return &primaryStart{repl: o, dbs: dbs, keys: keys, journalDir: journalDir, peer: peer, done: make(chan int, 1)}, nil
}

func (p *primaryStart) mainPath() string { return p.dbs[mainDatabase] }

func (p *primaryStart) localIdentity() (replica.Identity, bool, error) {
	id, known, err := replica.ReadSourceIdentity(p.mainPath())
	if errors.Is(err, os.ErrNotExist) {
		return replica.Identity{}, false, nil // imported, or older than replication
	}
	return id, known, err
}

func (p *primaryStart) generations() map[string]string {
	out := make(map[string]string, len(p.dbs))
	for name, dbPath := range p.dbs {
		if id, known, err := replica.ReadSourceIdentity(dbPath); err == nil && known {
			out[name] = id.String()
		}
	}
	return out
}

// evaluate returns "" when this gateway may serve, else why it may not. It
// records what must outlive a restart.
func (p *primaryStart) evaluate(ctx context.Context, attempts int) (string, error) {
	state, err := replica.ReadHandover(p.mainPath())
	if err != nil {
		return "", err
	}
	local, known, err := p.localIdentity()
	if err != nil {
		return "", err
	}
	var view peerView
	for i := 0; i < attempts && !view.Reachable; i++ {
		if i > 0 {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(peerCheckPause):
			}
		}
		if view, err = p.peer.look(ctx, local, known); err != nil {
			return "", err
		}
	}
	p.mu.Lock()
	p.lastPeer = view
	p.mu.Unlock()
	switch {
	case state == replica.HandoverSuperseded:
		return state, nil
	case view.supersedes():
		p.record(replica.HandoverSuperseded)
		return replica.HandoverSuperseded, nil
	case state == replica.HandoverFenced:
		return state, nil
	case view.serving():
		p.record(replica.HandoverConflict)
		return replica.HandoverConflict, nil
	case state == replica.HandoverConflict:
		// Whatever the peer says now, it served while this gateway did not and
		// may hold buyers' writes that are not here.
		return state, nil
	}
	if !view.Reachable {
		slog.Warn("replication primary: the peer did not answer; no handover is recorded, so this gateway serves")
	}
	return "", nil
}

// record writes why this gateway does not serve. When that fails (a full
// disk) it holds all the same, and the next check tries again.
func (p *primaryStart) record(state string) {
	if err := replica.WriteHandover(p.mainPath(), state); err != nil {
		slog.Error("replication: the handover record could not be written; not serving", "state", state, "error", err)
	}
}

// run returns startServe once this gateway may serve. While it may not, it
// holds: no database is opened, no buyer is served, and the control listener
// tells the operator why and takes unfence and demote-reset.
func (p *primaryStart) run(ctx context.Context) (int, error) {
	reason, err := p.evaluate(ctx, peerCheckAttempts)
	if err != nil {
		return startExit, err
	}
	if reason == "" {
		return startServe, nil
	}
	p.setReason(reason)
	if owner, err := replica.ReadPairOwner(p.mainPath()); err == nil {
		p.pending = owner.Answers
	}
	slog.Error("CRITICAL replication: not serving; an operator must decide", "reason", reason)

	ln, err := net.Listen("tcp", p.repl.StandbyListen)
	if err != nil {
		return startExit, fmt.Errorf("control listener %s: %w", p.repl.StandbyListen, err)
	}
	srv := newControlServer(p.handler())
	go func() { _ = srv.Serve(ln) }()
	defer shutdownControlServer(srv)
	closePeer, err := startStatusOnlyPeerServer(p.repl, p.dbs, func() replica.PeerStatus {
		return replica.PeerStatus{Role: replica.PeerRoleHeld, Generations: p.generations()}
	})
	if err != nil {
		return startExit, err
	}
	defer closePeer()

	ticker := time.NewTicker(heldPeerInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return startExit, nil
		case outcome := <-p.done:
			return outcome, nil
		case <-ticker.C:
		}
		if !p.begin() {
			continue // an operator call is running
		}
		// A recorded reason stays until an operator decides; this keeps the
		// status current and notices a takeover.
		reason, err := p.evaluate(ctx, 1)
		if err != nil {
			slog.Error("replication: peer check failed; still not serving", "error", err)
		} else if reason != "" {
			p.setReason(reason)
			p.finishOnPeer(ctx, reason)
		}
		p.end(false)
	}
}

// finishOnPeer settles on the new primary what this gateway's answers left.
// Called with the decision slot.
func (p *primaryStart) finishOnPeer(ctx context.Context, reason string) {
	owner, err := replica.ReadPairOwner(p.mainPath())
	if err != nil {
		slog.Error("replication: the record of the running answers could not be read", "error", err)
		return
	}
	p.mu.Lock()
	p.pending = owner.Answers
	view := p.lastPeer
	// Only databases that were closed for the handoff: otherwise the peer may
	// have been promoted without what the journal is about.
	wanted := owner.Answers && p.finishAnswers != nil && reason == replica.HandoverSuperseded &&
		view.supersedes() && view.Open && view.Answers && !time.Now().Before(p.finishNext)
	if !wanted {
		why := ""
		switch {
		case !owner.Answers:
		case reason != replica.HandoverSuperseded || !view.supersedes():
			why = "no newer primary answers"
		case !view.Open:
			why = "the new primary does not serve yet"
		case !view.Answers:
			why = "the new primary runs another version of the store calls"
		default:
			why = p.waitsFor // between two attempts
		}
		changed := why != p.waitsFor
		p.waitsFor = why
		p.mu.Unlock()
		if changed && why != "" {
			slog.Warn("replication: the answers of this gateway wait to be settled on the new primary", "reason", why)
		}
		return
	}
	ctx, cancel := context.WithTimeout(ctx, heldFinishTimeout)
	p.stopFinish = cancel
	p.mu.Unlock()
	defer cancel()
	local, _, err := p.localIdentity()
	if err == nil {
		err = p.finishAnswers(ctx, local)
	}
	p.mu.Lock()
	p.stopFinish = nil
	p.pending, p.waitsFor = err != nil, ""
	if err != nil {
		p.waitsFor = "the last attempt failed; see the log"
	}
	p.finishNext = time.Now().Add(heldFinishPause)
	p.mu.Unlock()
	if err != nil {
		slog.Error("replication: the answers of this gateway are not all settled on the new primary; trying again", "error", err)
	}
}

func (p *primaryStart) setReason(reason string) {
	p.mu.Lock()
	p.reason = reason
	p.mu.Unlock()
}

// begin admits one decision at a time; none after the last.
func (p *primaryStart) begin() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.busy || p.finished {
		return false
	}
	p.busy = true
	return true
}

func (p *primaryStart) end(finished bool) {
	p.mu.Lock()
	p.busy = false
	p.finished = p.finished || finished
	p.mu.Unlock()
}

func (p *primaryStart) handler() http.Handler {
	mux := http.NewServeMux()
	unavailable := func(w http.ResponseWriter, _ *http.Request) {
		writeControlJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "held", "role": "held", "version": version})
	}
	mux.HandleFunc("/healthz", unavailable)
	mux.HandleFunc("/readyz", unavailable)
	mux.HandleFunc(router.FrontDoorPath, serveClosedFrontDoor)
	mux.HandleFunc("/admin/replication/status", p.handleStatus)
	mux.HandleFunc("/admin/replication/unfence", p.handleUnfence)
	mux.HandleFunc("/admin/replication/demote-reset", p.handleDemoteReset)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeControlError(w, http.StatusServiceUnavailable, "replication_held", "This gateway is not serving")
	})
	return mux
}

func (p *primaryStart) handleStatus(w http.ResponseWriter, r *http.Request) {
	if !p.keys.statusAuthorized(r.Header) {
		writeControlError(w, http.StatusUnauthorized, "invalid_operator_token", "Invalid operator token")
		return
	}
	if r.Method != http.MethodGet {
		writeControlError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return
	}
	p.mu.Lock()
	reason, peer, pending, waitsFor := p.reason, p.lastPeer, p.pending, p.waitsFor
	p.mu.Unlock()
	writeControlJSON(w, http.StatusOK, map[string]any{
		"ok": true, "role": "held", "automatic_role": true, "reason": reason, "sources": p.generations(),
		"answers_pending": pending, "answers_pending_reason": waitsFor,
		"peer": map[string]any{
			"reachable": peer.Reachable, "role": peer.Role, "fenced": peer.Fenced,
			"same_data": peer.SameData, "newer": peer.Newer,
		},
	})
}

// control authorizes a mutating call and claims the decision slot.
func (p *primaryStart) control(w http.ResponseWriter, r *http.Request) bool {
	if !p.keys.promoteAuthorized(r.Header) {
		writeControlError(w, http.StatusUnauthorized, "invalid_operator_token", "Invalid operator token")
		return false
	}
	if r.Method != http.MethodPost {
		writeControlError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed")
		return false
	}
	// The periodic peer check holds the slot for at most peerCheckTimeout, and
	// what it settles on the peer for one more call of it.
	deadline, stopped := time.Now().Add(2*peerCheckTimeout), false
	claimed := p.begin()
	for !claimed && time.Now().Before(deadline) && r.Context().Err() == nil {
		p.mu.Lock()
		if p.stopFinish != nil && !stopped {
			p.stopFinish()
			deadline, stopped = deadline.Add(2*heldFinishWait), true
		}
		p.mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		claimed = p.begin()
	}
	if !claimed {
		writeControlError(w, http.StatusConflict, "replication_busy", "Another replication decision is running")
		return false
	}
	return true
}

// handleUnfence lets a held gateway serve again: the handoff was abandoned.
func (p *primaryStart) handleUnfence(w http.ResponseWriter, r *http.Request) {
	if !p.control(w, r) {
		return
	}
	finished := false
	defer func() { p.end(finished) }()
	force, ok := router.DecodeUnfence(w, r)
	if !ok {
		writeControlError(w, http.StatusBadRequest, "invalid_json", "Invalid unfence request body")
		return
	}
	local, known, err := p.localIdentity()
	if err != nil {
		writeControlError(w, http.StatusInternalServerError, "identity_unreadable", "The database identity could not be read")
		return
	}
	state, err := replica.ReadHandover(p.mainPath())
	if err != nil {
		writeControlError(w, http.StatusInternalServerError, "handover_unreadable", "The handover record could not be read")
		return
	}
	// A caller that hangs up must not turn the peer's answer into no answer.
	view, err := p.peer.look(context.WithoutCancel(r.Context()), local, known)
	if err != nil {
		writeControlError(w, http.StatusConflict, "peer_unreadable", "The peer's answer could not be read")
		return
	}
	if state == replica.HandoverSuperseded || view.supersedes() || view.serving() {
		writeControlError(w, http.StatusConflict, "replication_superseded", "A peer has taken over or is serving; this gateway cannot be unfenced")
		return
	}
	// After a conflict the peer has served, whatever it is now: its writes are
	// not in these databases.
	p.mu.Lock()
	conflict := state == replica.HandoverConflict || p.reason == replica.HandoverConflict
	p.mu.Unlock()
	if (view.Role != replica.PeerRoleStandby || conflict) && !force {
		writeControlError(w, http.StatusConflict, "replication_peer_unclear", router.PeerUnclearMessage)
		return
	}
	if err := replica.ClearHandover(p.mainPath()); err != nil {
		writeControlError(w, http.StatusInternalServerError, "replication_unfence_failed", "The handover record could not be removed")
		return
	}
	finished = true
	slog.Warn("replication: unfenced by the operator; starting as the primary", "peer_reachable", view.Reachable)
	defer func() { p.done <- startServe }()
	writeControlJSON(w, http.StatusOK, map[string]any{"ok": true, "fenced": false, "starting": true, "peer_reachable": view.Reachable})
}

// handleDemoteReset removes a held gateway's databases, so that its next
// start is a standby. Only while the peer serves the same data.
func (p *primaryStart) handleDemoteReset(w http.ResponseWriter, r *http.Request) {
	if !p.control(w, r) {
		return
	}
	finished := false
	defer func() { p.end(finished) }()
	var req struct {
		Confirm             string            `json:"confirm"`
		ExpectedGenerations map[string]string `json:"expected_generations"`
		// AcceptPendingJournal goes on although this gateway's settlement
		// journal holds effects that never reached its database. The journal
		// is kept either way.
		AcceptPendingJournal bool `json:"accept_pending_journal"`
		// Force goes on although the peer's generation is not newer: it did
		// not take over from these databases, which may hold writes that the
		// peer does not have.
		Force bool `json:"force"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxStandbyControlBodySize))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || !errors.Is(dec.Decode(&struct{}{}), io.EOF) {
		writeControlError(w, http.StatusBadRequest, "invalid_json", "Invalid demote-reset request body")
		return
	}
	if req.Confirm != router.DemoteResetConfirmPhrase {
		writeControlError(w, http.StatusBadRequest, "invalid_demote_confirmation", "confirm must equal \""+router.DemoteResetConfirmPhrase+"\"")
		return
	}
	gens := p.generations()
	if len(gens) == 0 || !maps.Equal(gens, req.ExpectedGenerations) {
		writeControlError(w, http.StatusConflict, "replication_generation_mismatch", "Local generations do not match expected_generations")
		return
	}
	local, known, err := p.localIdentity()
	if err != nil || !known {
		writeControlError(w, http.StatusConflict, "identity_unreadable", "The database identity could not be read")
		return
	}
	view, err := p.peer.look(r.Context(), local, known)
	if err != nil || !view.SameData || !(view.supersedes() || view.serving()) {
		writeControlError(w, http.StatusConflict, "replication_peer_not_primary", "No peer serves these databases; refusing to remove them")
		return
	}
	if !view.Newer && !req.Force {
		writeControlError(w, http.StatusConflict, "replication_peer_not_newer", "The peer serves an older generation: these databases may hold accepted writes that it does not have. Compare both, then send force to remove these")
		return
	}
	if !req.AcceptPendingJournal {
		if owner, err := replica.ReadPairOwner(p.mainPath()); err != nil {
			writeControlError(w, http.StatusInternalServerError, "owner_unreadable", "The record of the running answers could not be read")
			return
		} else if owner.Answers && view.supersedes() {
			// The peer still holds the reservations of answers that a crash cut.
			writeControlError(w, http.StatusConflict, "replication_answers_pending", "This gateway has not yet told the new primary that its answers ended. It does so by itself; send accept_pending_journal to go on without")
			return
		}
		status, err := dbimport.ReadJournalStatus(p.journalDir)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			writeControlError(w, http.StatusInternalServerError, "journal_unreadable", "The settlement journal could not be read")
			return
		}
		if err == nil && !status.Clean() {
			writeControlError(w, http.StatusConflict, "replication_journal_not_empty", "The settlement journal holds unsettled effects; send accept_pending_journal to go on")
			return
		}
	}
	if err := replica.WriteHandover(p.mainPath(), replica.HandoverDemoting); err != nil {
		writeControlError(w, http.StatusInternalServerError, "demote_reset_failed", "The demotion could not be recorded")
		return
	}
	// From here only the removal is left; a failure ends the process and the
	// next start finishes it.
	finished = true
	defer func() { p.done <- startExit }()
	removed, err := wipeAndClearHandover(p.dbs)
	if err != nil {
		slog.Error("replication: demote-reset of a held gateway failed; the next start finishes it", "error", err)
		writeControlError(w, http.StatusInternalServerError, "demote_reset_failed", "The databases were not all removed; the next start finishes the removal")
		return
	}
	slog.Info("replication: held gateway reset; the next start is a standby", "removed_files", len(removed))
	writeControlJSON(w, http.StatusOK, map[string]any{"ok": true, "demoted": true, "removed_files": removed})
}

func serveClosedFrontDoor(w http.ResponseWriter, _ *http.Request) { router.WriteFrontDoor(w, false) }

// newControlServer serves a gateway that is not (yet) a primary.
func newControlServer(h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    8 << 10,
	}
}

func shutdownControlServer(srv *http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		_ = srv.Close()
	}
}

// startStandbyPeerServer lets a peer that starts as a primary learn at once
// that this gateway is a standby.
func startStandbyPeerServer(o replicationOptions, dbs map[string]string, promoting func() bool) (func(), error) {
	return startStatusOnlyPeerServer(o, dbs, func() replica.PeerStatus {
		if promoting() {
			return replica.PeerStatus{Role: replica.PeerRolePromoting}
		}
		return replica.PeerStatus{Role: replica.PeerRoleStandby, Forwards: true, Answers: handoff.Contract}
	})
}

// startStatusOnlyPeerServer answers GET /peer/v1/databases on the peer
// listener and serves no database and no certificate.
func startStatusOnlyPeerServer(o replicationOptions, dbs map[string]string, status func() replica.PeerStatus) (func(), error) {
	if err := validateRetireDatabases(o, dbs); err != nil {
		return nil, err
	}
	id, err := o.peerIdentity()
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", o.PeerListen)
	if err != nil {
		return nil, fmt.Errorf("peer listener %s: %w", o.PeerListen, err)
	}
	srv := newControlServer(replica.Handler(nil, replica.HandlerOptions{Configured: sortedMapKeys(dbs), Retired: o.RetireDatabases, StatusFunc: status, Forward: http.HandlerFunc(router.RefuseForward)}))
	srv.MaxHeaderBytes = forwardHeaderBytes // a refusal must not become a 431
	srv.ErrorLog = slog.NewLogLogger(slog.Default().Handler(), slog.LevelWarn)
	go func() {
		if err := srv.Serve(tls.NewListener(ln, id.ServerTLS())); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("peer listener stopped", "error", err)
		}
	}()
	return func() { shutdownControlServer(srv) }, nil
}

// autoFenceHooks adds an automatic role's checks to the primary's fence.
func autoFenceHooks(h *router.ReplicationFenceHooks, peer *peerChecker, mainPath, owner string, local func() replica.Identity) {
	h.ManagedFrontDoor = true
	setAnswers := func(owner string, answers bool) error {
		if h.Answers == nil {
			return nil
		}
		return replica.WritePairOwner(mainPath, replica.PairOwner{Name: owner, Answers: answers})
	}
	h.PersistFence = func(fenced, answers bool) error {
		if !fenced {
			// First: without a handover record the next start serves, and it
			// clears a leftover of this one.
			if err := replica.ClearHandover(mainPath); err != nil {
				return err
			}
			return setAnswers(owner, false)
		}
		if err := setAnswers(owner, answers); err != nil {
			return err
		}
		if h.Answers != nil && h.Answers.HandedOver() {
			return replica.WriteHandover(mainPath, replica.HandoverSuperseded)
		}
		return replica.WriteHandover(mainPath, replica.HandoverFenced)
	}
	h.CheckFence = func(ctx context.Context) error {
		v, err := peer.look(ctx, local(), true)
		switch {
		case err != nil:
			return err
		case !v.Reachable:
			return router.ErrPeerUnclear
		case v.Role != replica.PeerRoleStandby:
			return fmt.Errorf("the peer's role is %q", v.Role)
		}
		return nil
	}
	h.CheckUnfence = func(ctx context.Context) error {
		v, err := peer.look(ctx, local(), true)
		if err != nil {
			return err
		}
		if v.supersedes() || v.serving() {
			return errors.New("the peer is a primary")
		}
		if v.Role != replica.PeerRoleStandby {
			return router.ErrPeerUnclear
		}
		return nil
	}
	h.CheckDemote = func(ctx context.Context) error { return peer.supersededBy(ctx, local()) }
	h.Peer = &router.SwitchPeer{
		ForwardURL: peer.forwardURL,
		Transport:  peer.forward,
		Ready: func(ctx context.Context) (forwards, answers bool) {
			v, err := peer.look(ctx, local(), true)
			forwards = err == nil && v.Role == replica.PeerRoleStandby && v.Forwards
			return forwards, forwards && v.Answers
		},
		Serving: func(ctx context.Context) bool {
			v, err := peer.look(ctx, local(), true)
			return err == nil && v.supersedes() && v.serving() && v.Open
		},
	}
}
