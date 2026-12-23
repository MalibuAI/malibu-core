package sqlite

import (
	"context"
	"fmt"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// MinStaleSettlementHoldGrace is the shortest grace past a hold's expiry the
// stale-hold age-out accepts. It is far longer than the one-hour coordinator
// not-found window that moves a hold to operator review (SPEC-022 R-8.7).
const MinStaleSettlementHoldGrace = 24 * time.Hour

// StaleSettlementHoldReviewReason is the only operator-review reason the
// age-out considers: the coordinator's own authoritative "finality not
// found" persisted past the review window.
const StaleSettlementHoldReviewReason = "coordinator_finality_not_found"

const maxStaleSettlementHoldLimit = 1000

// staleSettlementHoldEligibleSQL is the age-out predicate over qr and sra.
// Its arguments are the cutoff (now minus grace) and this store's owner
// instance. A row is eligible only when all hold:
//   - an active, quota-funded settlement hold;
//   - expired at least the grace ago;
//   - its reconcile attempt for this exact reservation is in operator review
//     with reason coordinator_finality_not_found;
//   - owned by this instance or the legacy gateway (a blue/green peer's
//     rows are left to that peer), or by a gateway of an automatic pair,
//     which finishes its answers long before the grace ends;
//   - not bound to a wallet-session reservation, whose own recovery owns it;
//   - not a relay-blind hold (no relay-blind metadata, settlement mode or
//     internal request id), whose own settlement recovery owns it.
const staleSettlementHoldEligibleSQL = `
			qr.status = 'active' AND qr.settlement_hold = 1 AND qr.funding_source = 'quota'
			AND julianday(qr.expires_at) <= julianday(?)
			AND (qr.owner_instance IN (?, '') OR qr.owner_instance GLOB '` + PairOwnerPrefix + `*')
			AND sra.operator_review = 1 AND sra.operator_review_reason = '` + StaleSettlementHoldReviewReason + `'
			AND NOT EXISTS (
				SELECT 1 FROM wallet_session_reservations sr
				WHERE sr.account_id = qr.account_id AND sr.request_id = qr.request_id
			)
			AND qr.requested_privacy_mode = '' AND qr.effective_privacy_outcome = ''
			AND qr.relay_blind_envelope_digest = '' AND qr.relay_blind_key_record_digest = ''
			AND qr.relay_blind_kid = '' AND qr.relay_blind_provider_binding_digest = ''
			AND qr.input_token_upper_bound = 0 AND qr.max_output_tokens = 0
			AND qr.relay_blind_settlement_mode = '' AND qr.relay_blind_internal_request_id = ''`

// ListStaleSettlementHoldCandidates lists settlement holds eligible for the
// stale-hold age-out, oldest expiry first (then account and request id),
// strictly after the cursor. It only selects them: the caller must re-check
// each with the coordinator before MarkStaleSettlementHold.
func (s *Store) ListStaleSettlementHoldCandidates(ctx context.Context, now time.Time, grace time.Duration, after storage.StaleSettlementHoldCursor, limit int) ([]storage.ActiveReservation, error) {
	if grace < MinStaleSettlementHoldGrace {
		return nil, fmt.Errorf("stale settlement hold grace %s is below the minimum %s", grace, MinStaleSettlementHoldGrace)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if limit <= 0 {
		limit = 100
	}
	if limit > maxStaleSettlementHoldLimit {
		limit = maxStaleSettlementHoldLimit
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT qr.account_id, qr.request_id, '', qr.window_date,
			qr.reserved_tokens, qr.expires_at, qr.created_at,
			qr.requested_privacy_mode, qr.effective_privacy_outcome, qr.relay_blind_envelope_digest,
			qr.relay_blind_key_record_digest, qr.relay_blind_kid, qr.relay_blind_provider_binding_digest,
			qr.input_token_upper_bound, qr.max_output_tokens,
			qr.relay_blind_settlement_mode, qr.relay_blind_internal_request_id
		FROM quota_reservations qr
		JOIN settlement_reconcile_attempts sra
			ON sra.account_id = qr.account_id AND sra.request_id = qr.request_id
				AND sra.reservation_created_at = qr.created_at
		WHERE `+staleSettlementHoldEligibleSQL+`
			AND (? = 1 OR julianday(qr.expires_at) > julianday(?)
				OR (julianday(qr.expires_at) = julianday(?) AND (qr.account_id, qr.request_id) > (?, ?)))
		ORDER BY julianday(qr.expires_at) ASC, qr.account_id ASC, qr.request_id ASC
		LIMIT ?`, encodeTime(now.UTC().Add(-grace)), s.ownerInstance,
		after.IsZero(), encodeTime(after.ExpiresAt.UTC()), encodeTime(after.ExpiresAt.UTC()), after.AccountID, after.RequestID,
		limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storage.ActiveReservation
	for rows.Next() {
		reservation, err := scanSettlementHeldReservation(rows)
		if err != nil {
			return nil, err
		}
		reservation.OperatorReview = true
		out = append(out, reservation)
	}
	return out, rows.Err()
}

// MarkStaleSettlementHold moves one listed hold to stale_held
// (settled_tokens 0, no usage event), by compare-and-swap: the row must
// still be the same reservation (created_at), active, held, and still
// satisfy the whole age-out predicate. A settle, refund or drain that
// commits first wins and this returns storage.ErrReservationNotFound. The
// reconcile attempt row is kept and records the age-out. stale_held is
// terminal.
func (s *Store) MarkStaleSettlementHold(ctx context.Context, reservation storage.ActiveReservation, now time.Time, grace time.Duration) error {
	if reservation.CreatedAt.IsZero() {
		return storage.ErrReservationNotFound
	}
	if grace < MinStaleSettlementHoldGrace {
		return fmt.Errorf("stale settlement hold grace %s is below the minimum %s", grace, MinStaleSettlementHoldGrace)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	now = now.UTC()
	createdAt := encodeTime(reservation.CreatedAt.UTC())
	stamp := encodeTime(now)
	tx, err := s.beginImmediate(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `
		UPDATE quota_reservations
		SET status = 'stale_held', settled_tokens = 0, settled_at = ?
		WHERE account_id = ? AND request_id = ? AND created_at = ?
			AND EXISTS (
				SELECT 1 FROM quota_reservations qr
				JOIN settlement_reconcile_attempts sra
					ON sra.account_id = qr.account_id AND sra.request_id = qr.request_id
						AND sra.reservation_created_at = qr.created_at
				WHERE qr.account_id = quota_reservations.account_id
					AND qr.request_id = quota_reservations.request_id
					AND `+staleSettlementHoldEligibleSQL+`
			)`,
		stamp, reservation.AccountID, reservation.RequestID, createdAt,
		encodeTime(now.Add(-grace)), s.ownerInstance)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return storage.ErrReservationNotFound
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE settlement_reconcile_attempts
		SET last_result = ?, next_attempt_after = ''
		WHERE account_id = ? AND request_id = ? AND reservation_created_at = ?`,
		"stale_held_aged_out@"+stamp, reservation.AccountID, reservation.RequestID, createdAt); err != nil {
		return err
	}
	return tx.Commit()
}
