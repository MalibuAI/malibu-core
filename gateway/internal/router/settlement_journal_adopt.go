package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
)

// Adopting a former primary's journal mirror after an unplanned promotion:
// a peer pass, except that effects which may still be live on the old
// primary keep a grace window (routed_dispatch, ambiguous admit cancels,
// media_admit), and settle effects sealed after the promoted database copy's
// watermark are re-driven once (journal.ScanOptions.Revalidate), since a
// seal proves only that the old primary's database had them. The mirror is
// never pruned: cmd/gateway renames it whole once settled.

const (
	// adoptedUnlimitedDispatchGrace: an Unlimited or Pass dispatch runs for
	// at most unlimitedMaxRequestBudget after its record is written, plus
	// its close; still below the coordinator's 25 min stale-hold reaper.
	adoptedUnlimitedDispatchGrace = unlimitedMaxRequestBudget + 2*time.Minute
	// adoptedMediaAdmitGrace: the longest media job (an image or audio
	// request: the upstream timeout plus the write timeout).
	adoptedMediaAdmitGrace = time.Duration(config.MaxImageModelTimeoutSeconds)*time.Second + imageWriteTimeout + time.Minute
)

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
	// LastError is the last failed pass of a pending adoption.
	LastError string `json:"last_error,omitempty"`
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

// JournalAdoptionError is an adopt-journal refusal: Code is the error code
// of the 409 answer.
type JournalAdoptionError struct {
	Code    string
	Message string
}

func (e *JournalAdoptionError) Error() string { return e.Code + ": " + e.Message }

// AdoptJournalConfirmPhrase must be sent with an adopt-journal request;
// with force, AdoptJournalForceConfirmPhrase: the operator states that the
// former primary is stopped, since its peer channel is not asked.
const (
	AdoptJournalConfirmPhrase      = "adopt-unreachable-primary-journal"
	AdoptJournalForceConfirmPhrase = "former-primary-stopped-adopt-journal"
)

// handleAdminReplicationAdoptJournal starts adopting the replicated journal
// of a former primary that the promotion could not prove gone. Only an
// operator who knows that primary is stopped sends it.
func (s *Server) handleAdminReplicationAdoptJournal(w http.ResponseWriter, r *http.Request) {
	if !s.replicationAuthorized(w, r) {
		return
	}
	if r.Method != http.MethodPost {
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	adopt := s.replicationFence.hooks.AdoptJournal
	if s.replicationFence.hooks.Role != "primary" || adopt == nil {
		writeError(w, http.StatusConflict, "invalid_request_error", "replication_not_primary", "Journal adoption is only available on a primary gateway")
		return
	}
	var req struct {
		Confirm string `json:"confirm"`
		Force   bool   `json:"force"`
	}
	if r.Body == nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid adopt-journal request body")
		return
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || !errors.Is(dec.Decode(&struct{}{}), io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid adopt-journal request body")
		return
	}
	phrase := AdoptJournalConfirmPhrase
	if req.Force {
		phrase = AdoptJournalForceConfirmPhrase
	}
	if req.Confirm != phrase {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_adopt_confirmation", "confirm must equal \""+phrase+"\"")
		return
	}
	if s.ReplicationFenced() || s.ReplicationDemotingOrDemoted() {
		writeError(w, http.StatusConflict, "invalid_request_error", "replication_fenced", "The primary is fenced or demoting; it adopts no journal")
		return
	}
	st, err := adopt(r.Context(), req.Force)
	if err != nil {
		var refused *JournalAdoptionError
		if errors.As(err, &refused) {
			writeError(w, http.StatusConflict, "invalid_request_error", refused.Code, refused.Message)
			return
		}
		slog.Error("replication adopt-journal failed", "error", err)
		writeError(w, http.StatusInternalServerError, "server_error", "adopt_journal_failed", "The adoption could not be started")
		return
	}
	slog.Warn("replication: an operator started adopting the replicated settlement journal", "force", req.Force, "source_database", st.SourceDatabase)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "journal_adoption": st})
}
