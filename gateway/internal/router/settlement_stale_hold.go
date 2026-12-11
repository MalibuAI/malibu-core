package router

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// staleHoldAgeOutPassTimeout bounds one age-out pass, coordinator lookups
// included. A variable so tests can shorten it.
var staleHoldAgeOutPassTimeout = 60 * time.Second

const (
	// staleHoldAgeOutMaxConsecutiveErrors stops a pass once the coordinator
	// lookup fails this many times in a row; the rest wait for a later pass.
	staleHoldAgeOutMaxConsecutiveErrors = 3
)

// StaleSettlementHoldAgeOutSummary counts one age-out pass. Scanned is the
// number of listed candidates, Checked the number the pass reached before
// it finished or stopped. Stopped names why the pass ended early
// ("deadline", "coordinator_errors"), or is empty.
type StaleSettlementHoldAgeOutSummary struct {
	Scanned  int
	Checked  int
	AgedOut  int
	Skipped  int
	Errors   int
	Conflict int
	Stopped  string
	// Next is the cursor the next pass resumes after: the last candidate
	// this pass reached, or the zero cursor once a pass reached the end of
	// the list.
	Next storage.StaleSettlementHoldCursor
}

type staleHoldAgeOutResult int

const (
	staleHoldSkipped staleHoldAgeOutResult = iota
	staleHoldAgedOut
	staleHoldConflict
	staleHoldLookupError
	staleHoldMarkError
)

// AgeOutStaleSettlementHolds is the SPEC-022 R-8.7 stale-hold age-out. It
// lists operator-review holds whose reason is coordinator_finality_not_found
// and whose expiry is at least grace in the past, strictly after the
// cursor (the previous pass's Next), then asks the coordinator again about
// each, with the same bound lookup the release-holds drain uses. A hold
// moves to stale_held (terminal, no debit) only on a fresh authoritative
// coordinator not-found. A non-authoritative not-found, any found answer, or
// a hold with no bound internal request id is skipped and left for the
// operator; a lookup error counts as an error. A pass ends after 60 seconds
// or after three lookup errors in a row.
func (s *Server) AgeOutStaleSettlementHolds(ctx context.Context, grace time.Duration, after storage.StaleSettlementHoldCursor, limit int) (StaleSettlementHoldAgeOutSummary, error) {
	summary := StaleSettlementHoldAgeOutSummary{Next: after}
	if limit <= 0 {
		limit = 100
	}
	passCtx, cancel := context.WithTimeout(ctx, staleHoldAgeOutPassTimeout)
	defer cancel()
	now := s.now().UTC()
	candidates, err := s.store.ListStaleSettlementHoldCandidates(passCtx, now, grace, after, limit)
	if err != nil {
		return summary, err
	}
	summary.Scanned = len(candidates)
	consecutiveErrors := 0
	for _, reservation := range candidates {
		if passCtx.Err() != nil {
			summary.Stopped = "deadline"
			break
		}
		if consecutiveErrors >= staleHoldAgeOutMaxConsecutiveErrors {
			summary.Stopped = "coordinator_errors"
			break
		}
		summary.Checked++
		summary.Next = storage.StaleSettlementHoldCursor{
			ExpiresAt: reservation.ExpiresAt, AccountID: reservation.AccountID, RequestID: reservation.RequestID,
		}
		result := s.ageOutStaleSettlementHold(passCtx, reservation, now, grace)
		if result == staleHoldLookupError {
			consecutiveErrors++
		} else {
			consecutiveErrors = 0
		}
		switch result {
		case staleHoldAgedOut:
			summary.AgedOut++
		case staleHoldConflict:
			summary.Conflict++
		case staleHoldLookupError, staleHoldMarkError:
			summary.Errors++
		default:
			summary.Skipped++
		}
	}
	if summary.Stopped == "" && len(candidates) < limit {
		// The pass reached the end of the list: the next one starts over,
		// so holds skipped or failed here are retried after the rest.
		summary.Next = storage.StaleSettlementHoldCursor{}
	}
	return summary, nil
}

func (s *Server) ageOutStaleSettlementHold(ctx context.Context, reservation storage.ActiveReservation, now time.Time, grace time.Duration) staleHoldAgeOutResult {
	candidate, err := s.store.LookupSettlementFallbackCandidate(ctx, reservation)
	if err != nil || strings.TrimSpace(candidate.RequiredInternalRequestID) == "" {
		return staleHoldSkipped
	}
	timeout := time.Duration(s.cfg.Settlement.ReconcileRequestTimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	lookupCtx, cancel := context.WithTimeout(ctx, timeout)
	_, found, authoritativeNotFound, err := s.fetchCoordinatorRequestSettlementFinalityDetail(lookupCtx, reservation, candidate.RequiredInternalRequestID)
	cancel()
	if err != nil {
		slog.Warn("stale settlement hold age-out coordinator lookup failed",
			"account", reservation.AccountID, "request", reservation.RequestID, "error", err)
		return staleHoldLookupError
	}
	if found || !authoritativeNotFound {
		return staleHoldSkipped
	}
	if err := s.store.MarkStaleSettlementHold(ctx, reservation, now, grace); err != nil {
		if errors.Is(err, storage.ErrReservationNotFound) || errors.Is(err, storage.ErrReservationTerminal) {
			return staleHoldConflict
		}
		slog.Warn("stale settlement hold age-out failed",
			"account", reservation.AccountID, "request", reservation.RequestID, "error", err)
		return staleHoldMarkError
	}
	slog.Info("stale settlement hold aged out",
		"event", "settlement_hold_aged_out",
		"account", reservation.AccountID,
		"request", reservation.RequestID,
		"reason", "coordinator_finality_not_found",
		"grace_hours", int(grace.Hours()),
	)
	return staleHoldAgedOut
}
