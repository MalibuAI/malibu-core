package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
)

// Adopting a former primary's journal mirror after an unplanned promotion:
// a peer pass, except that effects which may still be live on the old
// primary keep a grace window (routed_dispatch, ambiguous admit cancels,
// media_admit), and settle effects and video media admits sealed after the
// promoted database copy's watermark are re-driven once (journal.ScanOptions.Revalidate), since a
// seal proves only that the old primary's database had them. The mirror is
// never pruned: cmd/gateway renames it whole once settled.

const (
	// adoptedUnlimitedDispatchGrace: an Unlimited or Pass dispatch runs for
	// at most unlimitedMaxRequestBudget after its record is written, plus
	// its close. It is a floor only: the longest routed bound usually
	// exceeds it, so a coordinator reaper may close such a hold first; the
	// coordinator keeps the first close either way.
	adoptedUnlimitedDispatchGrace = unlimitedMaxRequestBudget + 2*time.Minute
	// adoptedMediaAdmitGrace: the longest media job (an image or audio
	// request: the upstream timeout plus the write timeout).
	adoptedMediaAdmitGrace = time.Duration(config.MaxImageModelTimeoutSeconds)*time.Second + imageWriteTimeout + time.Minute
	// adoptedVideoAdmitGrace: the longest video job a model may run, plus a
	// margin; below the coordinator's 6 h media hold reaper.
	adoptedVideoAdmitGrace = time.Duration(config.MaxVideoModelTimeoutSeconds)*time.Second + 10*time.Minute
)

// adoptedMediaGrace is how long an adopted media admit waits for a job that
// may still run on the former primary.
func adoptedMediaGrace(rec journal.Record) time.Duration {
	if rec.MediaKind == "video" {
		return adoptedVideoAdmitGrace
	}
	return adoptedMediaAdmitGrace
}

// adoptedDispatchGrace is how long an adopted hold without its close waits:
// past the longest routed request bound (stream ceiling, non-stream
// timeout, router timeout; validated under the coordinator's 3 h routed
// reaper) plus a close margin, and never less than the Unlimited budget.
// The journaled funding cannot tell them apart: Unlimited and Pass holds
// are journaled as "prepaid" too.
func (s *Server) adoptedDispatchGrace(routedGrace time.Duration) time.Duration {
	t := s.cfg.Timeouts
	longest := time.Duration(max(t.StreamCeilingMaxSeconds, t.NonStreamRequestSeconds, t.CoordinatorRequestSeconds, s.cfg.RouterBackend.TimeoutSeconds)) * time.Second
	return max(routedGrace, adoptedUnlimitedDispatchGrace, longest+2*time.Minute)
}

// revalidatingJournal is a journal that can list sealed settle effects.
type revalidatingJournal interface {
	ScanWith(journal.ScanOptions) (journal.ScanResult, error)
}

func scanForRecovery(j SettlementJournal, adopt *journal.ScanOptions) (journal.ScanResult, error) {
	if adopt == nil {
		return j.Scan()
	}
	rj, ok := j.(revalidatingJournal)
	if !ok {
		return journal.ScanResult{}, errors.New("adopted settlement journal cannot list sealed effects")
	}
	return rj.ScanWith(*adopt)
}

// RecoverAdoptedSettlementJournal runs one adoption pass over j, the mirror
// of a former primary's journal. Settle effects sealed at or after
// sealedSince are re-driven too (zero: every sealed settle effect). The
// caller holds the mirror's lock and runs one pass at a time.
func (s *Server) RecoverAdoptedSettlementJournal(ctx context.Context, j SettlementJournal, limit int, sealedSince time.Time) (SettlementJournalRecoverySummary, error) {
	if j == nil {
		return SettlementJournalRecoverySummary{}, fmt.Errorf("adopted settlement journal must be set")
	}
	// Re-check seals must land in adopter segments, or they never drain.
	if a, ok := j.(interface{ IsAdopter() bool }); !ok || !a.IsAdopter() {
		return SettlementJournalRecoverySummary{}, fmt.Errorf("adopted settlement journal must be opened with Adopter")
	}
	return s.recoverSettlementJournalIn(ctx, j, limit, false, true, false, &journal.ScanOptions{Revalidate: true, SealedSince: sealedSince})
}

// Journal adoption states (JournalAdoptionStatus.State).
const (
	JournalAdoptionNone    = "none"
	JournalAdoptionBlocked = "blocked"
	JournalAdoptionPending = "pending"
	JournalAdoptionDone    = "done"
)

// JournalAdoptionStatus is journal_adoption in the primary's
// /admin/replication/status.
type JournalAdoptionStatus struct {
	State string `json:"state"`
	// Reason says why an adoption is blocked.
	Reason              string `json:"reason,omitempty"`
	Unsealed            int64  `json:"unsealed"`
	RevalidateRemaining int64  `json:"revalidate_remaining"`
	Quarantined         int64  `json:"quarantined"`
	SourceDatabase      string `json:"source_database"`
	// HeldMirror: a mirror held while a standby exists (next once this one
	// is adopted or discarded).
	HeldMirror bool `json:"held_mirror,omitempty"`
	// LastError is the last failed pass of a pending adoption.
	LastError string `json:"last_error,omitempty"`
	// PromotedAt and the Promote* fields are what the adoption marker
	// recorded at the promotion (absent when it recorded nothing): the
	// mirror's lag in bytes and seconds after the final pull, and the
	// follower's last error code then.
	PromotedAt              *time.Time `json:"promoted_at,omitempty"`
	PromoteMirrorLagBytes   *int64     `json:"promote_mirror_lag_bytes,omitempty"`
	PromoteMirrorLagSeconds *int64     `json:"promote_mirror_lag_seconds,omitempty"`
	PromoteMirrorLastError  string     `json:"promote_mirror_last_error,omitempty"`
}

// Pending is what a pending adoption adds to journal_pending: its unsealed
// effects and re-checks, and at least 1 until it is done (quarantined
// effects, or a mirror not scanned yet, pin it).
func (st JournalAdoptionStatus) Pending() int64 {
	if st.State != JournalAdoptionPending {
		return 0
	}
	return max(st.Unsealed+st.RevalidateRemaining, 1)
}

func (s *Server) journalAdoption() JournalAdoptionStatus {
	if s == nil || s.replicationFence.hooks.JournalAdoption == nil {
		return JournalAdoptionStatus{State: JournalAdoptionNone}
	}
	return s.replicationFence.hooks.JournalAdoption()
}

// adoptedRedrivePace remembers when each adopted effect was last re-driven.
type adoptedRedrivePace struct {
	mu    sync.Mutex
	owner string // directory of the adopted journal the entries belong to
	last  map[journal.Key]time.Time
}

// begin scopes the pacing state to j's directory (stable across handles
// reopened on the same mirror): adopting another journal starts with
// nothing paced. It also drops entries older than older.
func (p *adoptedRedrivePace) begin(j SettlementJournal, now time.Time, older time.Duration) {
	owner := fmt.Sprintf("%p", j) // no directory: this handle only
	if d, ok := j.(interface{ Dir() string }); ok {
		owner = d.Dir()
	}
	p.mu.Lock()
	if p.owner != owner {
		p.owner, p.last = owner, nil
	}
	p.mu.Unlock()
	p.prune(now, older)
}

// due reports whether k may be re-driven now, and if so records it.
func (p *adoptedRedrivePace) due(k journal.Key, now time.Time, every time.Duration) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	// A wall clock stepped back (now before t) counts as due.
	if t, ok := p.last[k]; ok && now.Sub(t) >= 0 && now.Sub(t) < every {
		return false
	}
	if p.last == nil {
		p.last = make(map[journal.Key]time.Time)
	}
	p.last[k] = now
	return true
}

func (p *adoptedRedrivePace) prune(now time.Time, older time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, t := range p.last {
		if now.Sub(t) >= older {
			delete(p.last, k)
		}
	}
}

// revalidateAdopted re-drives sealed effects of an adopted journal whose
// seal proves only that the former primary's database had them: settle
// effects through the idempotent settle ladder, video media admits through
// the admit ladder (a job row missing from this copy means no poller owns
// the job here: its hold is refunded rather than left to the coordinator
// reaper). Other media admits hold nothing in this database and are only
// marked checked. Each re-check's seal lands in an adopter segment. These
// have their own budget: effects the pass retries must not starve them.
//
// A media admit with a close record in the journal is never listed (the
// close carries the outcome; see ScanOptions.Revalidate).
func (s *Server) revalidateAdopted(ctx context.Context, j SettlementJournal, recs []journal.Record, limit int, now time.Time, every time.Duration, summary *SettlementJournalRecoverySummary) {
	n := 0
	for _, rec := range recs {
		if n >= limit || ctx.Err() != nil {
			return
		}
		if rec.Effect == journal.EffectMediaAdmit && rec.MediaKind != "video" {
			// Image and audio admits are sealed only once the coordinator
			// answered their close (or refused the admit finally): the hold
			// is decided there, not in a database that may lag. Only video
			// seals its admit at the job row insert.
			// One local seal, once: the adopter-segment seal takes the
			// effect out of the re-check list.
			n++
			summary.Scanned++
			s.sealSettlementEffectIn(j, rec.Key(), journal.SealSettled)
			s.tallyRecovery(j, summary, rec, journal.RecoveredSettled, nil)
			continue
		}
		if rec.Effect == journal.EffectMediaAdmit {
			// With the job row in this database copy the poller here owns
			// the job: the admit alone is marked checked (never its close).
			found, err := s.videoJobRecorded(ctx, rec.RequestID)
			if err != nil {
				slog.Warn("gateway adopted video admit: job row lookup failed", "request_id", rec.RequestID, "error", err)
				n++
				summary.Scanned++
				s.tallyRecovery(j, summary, rec, "", errMediaJournalTransient)
				continue
			}
			if found {
				n++
				summary.Scanned++
				s.sealSettlementEffectIn(j, rec.Key(), journal.SealSettled)
				s.tallyRecovery(j, summary, rec, journal.RecoveredSettled, nil)
				continue
			}
			if now.Sub(rec.WrittenAt()) < adoptedVideoAdmitGrace {
				// The job may still be polled by a former primary cut off
				// from the peer channel only.
				summary.Skipped++
				continue
			}
		}
		if !s.adoptPace.due(rec.Key(), now, every) {
			summary.Skipped++
			continue
		}
		n++
		summary.Scanned++
		var (
			result string
			err    error
		)
		if rec.Effect == journal.EffectMediaAdmit {
			// No job row here: the admit ladder refunds the hold.
			result, err = s.redriveMediaAdmitEffect(ctx, j, rec)
		} else {
			result, err = s.redriveSettlementEffect(ctx, j, rec)
		}
		s.tallyRecovery(j, summary, rec, result, err)
	}
}

// JournalAdoptionError is an adopt-journal refusal: Code is the error code
// of the 409 answer.
type JournalAdoptionError struct {
	Code    string
	Message string
}

func (e *JournalAdoptionError) Error() string { return e.Code + ": " + e.Message }

// Confirm phrases of adopt-journal: adopt needs force (the operator states
// the former primary is stopped); discard leaves effects to settle by hand.
const (
	AdoptJournalForceConfirmPhrase = "former-primary-stopped-adopt-journal"
	DiscardJournalConfirmPhrase    = "discard-blocked-journal-mirror"
)

// handleAdminReplicationAdoptJournal adopts or discards a former primary's
// journal mirror on operator request.
func (s *Server) handleAdminReplicationAdoptJournal(w http.ResponseWriter, r *http.Request) {
	if !s.replicationAuthorized(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	hooks := s.replicationFence.hooks
	if hooks.Role != "primary" {
		writeError(w, http.StatusConflict, "invalid_request_error", "replication_not_primary", "Journal adoption is only available on a primary gateway")
		return
	}
	if hooks.AdoptJournal == nil || hooks.DiscardJournal == nil {
		writeError(w, http.StatusConflict, "invalid_request_error", "journal_replication_off", "Settlement journal replication is off")
		return
	}
	var req struct {
		Confirm string `json:"confirm"`
		Force   bool   `json:"force"`
		Discard bool   `json:"discard"`
	}
	if r.Body == nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid adopt-journal request body")
		return
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || !errors.Is(dec.Decode(&struct{}{}), io.EOF) || (req.Force && req.Discard) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid adopt-journal request body")
		return
	}
	phrase := AdoptJournalForceConfirmPhrase
	if req.Discard {
		phrase = DiscardJournalConfirmPhrase
	}
	if req.Confirm != phrase || !req.Force && !req.Discard {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_adopt_confirmation", "send \"force\":true (or \"discard\":true) with confirm \""+phrase+"\"")
		return
	}
	if s.ReplicationFenced() || s.ReplicationDemotingOrDemoted() {
		writeError(w, http.StatusConflict, "invalid_request_error", "replication_fenced", "The primary is fenced or demoting; it adopts no journal")
		return
	}
	var (
		st  JournalAdoptionStatus
		err error
	)
	if req.Discard {
		st, err = hooks.DiscardJournal(r.Context())
	} else {
		st, err = hooks.AdoptJournal(r.Context(), req.Force)
	}
	if err != nil {
		var refused *JournalAdoptionError
		if errors.As(err, &refused) {
			writeError(w, http.StatusConflict, "invalid_request_error", refused.Code, refused.Message)
			return
		}
		slog.Error("replication adopt-journal failed", "discard", req.Discard, "error", err)
		writeError(w, http.StatusInternalServerError, "server_error", "adopt_journal_failed", "The request could not be carried out")
		return
	}
	if req.Discard {
		slog.Warn("replication: an operator discarded the blocked settlement journal mirror; its effects are settled by hand", "source_database", st.SourceDatabase)
	} else {
		slog.Warn("replication: an operator started adopting the replicated settlement journal", "force", req.Force, "source_database", st.SourceDatabase)
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "journal_adoption": st})
}
