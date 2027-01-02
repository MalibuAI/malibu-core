package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/sqliteutil"
)

func (s *Store) ClaimPayoutReady(ctx context.Context, payoutID int64, expectedGrossCredits int64, payoutExternalID, payoutCurrency string) (bool, error) {
	// BEGIN IMMEDIATE (sqliteutil.Transact): the claim reads the payout row
	// and its source credits before it writes, so the write lock is taken
	// up front instead of failing a deferred read-to-write upgrade.
	claimed := false
	err := sqliteutil.Transact(ctx, s.db, func(ctx context.Context, conn *sql.Conn) error {
		var err error
		var providerID, windowStart, windowEnd, payoutStatus, idempotencyKey string
		var sourceCreditCount, grossCredits, providerCredits, operatorCredits, minPayoutCredits int64
		err = conn.QueryRowContext(ctx, `
SELECT provider_id, window_start_utc, window_end_utc, source_credit_count, gross_credits,
       provider_credits, operator_credits, min_payout_credits, status, idempotency_key
  FROM ledger_payout_ready
 WHERE id = ?`, payoutID).Scan(
			&providerID,
			&windowStart,
			&windowEnd,
			&sourceCreditCount,
			&grossCredits,
			&providerCredits,
			&operatorCredits,
			&minPayoutCredits,
			&payoutStatus,
			&idempotencyKey,
		)
		if err == sql.ErrNoRows {
			return nil
		}
		if err != nil {
			return err
		}
		now := time.Now().UTC().Format(time.RFC3339Nano)
		recordClaimAudit := func(status string, errText any) error {
			_, err := conn.ExecContext(ctx, `
INSERT INTO ledger_reconciliation_runs (
    run_type, from_utc, to_utc, request_log_rows_scanned,
    missing_credit_rows_created, orphan_credit_rows_quarantined,
    buyer_equivalent_credits, provider_gross_credits,
    reconciliation_delta_credits, started_at_utc, finished_at_utc, status,
    error, created_at_utc
) VALUES ('spec_007_claim', ?, ?, 0, 0, 0, ?, ?, 0, ?, ?, ?, ?, ?)`,
				windowStart,
				windowEnd,
				grossCredits,
				grossCredits,
				now,
				now,
				status,
				errText,
				now,
			)
			return err
		}
		if payoutStatus == "ready" {
			src, err := payoutSourceTotalsTx(ctx, conn, payoutID, providerID, windowEnd, nil)
			if err != nil {
				return err
			}
			payableCount, payableGross, payableProvider, payableOperator := src.count, src.gross, src.provider, src.operator
			compensation := src.isCompensation(idempotencyKey)
			sourceSetValid := compensation || src.valid()
			payoutMatchesSources := compensation || src.matches(sourceCreditCount, grossCredits, providerCredits, operatorCredits)
			if !sourceSetValid {
				// The credits this unlinks can settle again: queue them for
				// the next settlement run's quarantine recheck.
				if _, err := conn.ExecContext(ctx, queueSettlementQuarantineRecheckSQL+`lrc.settlement_id = ? AND lrc.settled = 0 AND lrc.quarantined = 0`, payoutID); err != nil {
					return fmt.Errorf("queue settlement quarantine recheck: %w", err)
				}
				if _, err := conn.ExecContext(ctx, `
UPDATE ledger_request_credits
   SET settled = 0,
       settlement_id = NULL,
       updated_at_utc = ?
 WHERE settlement_id = ?
   AND NOT (
       settled = 1
       AND provider_id = ?
       AND ts_utc < ?
       AND EXISTS (
           SELECT 1
             FROM spec022_payable_request_credits payable
            WHERE payable.id = ledger_request_credits.id
       )
   )
   AND settled = 0`, now, payoutID, providerID, windowEnd); err != nil {
					return err
				}
				if _, err := conn.ExecContext(ctx, `
UPDATE ledger_payout_ready
   SET status = 'voided'
 WHERE id = ?
   AND status = 'ready'`, payoutID); err != nil {
					return err
				}
				if err := recordClaimAudit("failed", fmt.Sprintf("payout %d source credits failed SPEC-022 revalidation", payoutID)); err != nil {
					return err
				}
				return nil
			}
			if !payoutMatchesSources {
				if payableProvider >= minPayoutCredits {
					if _, err := conn.ExecContext(ctx, `
UPDATE ledger_payout_ready
   SET source_credit_count = ?,
       gross_credits = ?,
       provider_credits = ?,
       operator_credits = ?
 WHERE id = ?
   AND status = 'ready'`,
						payableCount,
						payableGross,
						payableProvider,
						payableOperator,
						payoutID,
					); err != nil {
						return err
					}
				} else {
					if _, err := conn.ExecContext(ctx, `
UPDATE ledger_payout_ready
   SET status = 'voided'
 WHERE id = ?
   AND status = 'ready'`, payoutID); err != nil {
						return err
					}
				}
				if err := recordClaimAudit("failed", fmt.Sprintf("payout %d source credits were recomputed after SPEC-022 revalidation", payoutID)); err != nil {
					return err
				}
				return nil
			}
		}
		res, err := conn.ExecContext(ctx, `
UPDATE ledger_payout_ready
   SET status = 'consumed',
       payout_external_id = ?,
       payout_currency = ?
 WHERE id = ?
   AND status = 'ready'
   AND gross_credits = ?`,
			nullString(payoutExternalID),
			nullString(payoutCurrency),
			payoutID,
			expectedGrossCredits,
		)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		claimed = affected == 1
		status := "complete"
		var errText any
		if !claimed {
			status = "failed"
			errText = fmt.Sprintf("payout %d is not ready or amount changed", payoutID)
		}
		if err := recordClaimAudit(status, errText); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return claimed, nil
}

// payoutSourceTotals are the credits settled into one payout row: how many
// there are, and the count and sums of those that are payable to its provider
// inside its window.
type payoutSourceTotals struct {
	sources, count, gross, provider, operator int64
}

func (t payoutSourceTotals) valid() bool { return t.sources > 0 && t.sources == t.count }

func (t payoutSourceTotals) matches(count, gross, provider, operator int64) bool {
	return t.count == count && t.gross == gross && t.provider == provider && t.operator == operator
}

// isCompensation reports whether the row is a reorg compensation (SPEC-016
// §9.5b.1). It has no source credits by design: its amount was bound to the
// orphaned transfer when the row was inserted.
func (t payoutSourceTotals) isCompensation(idempotencyKey string) bool {
	return t.sources == 0 && reorgCompensationKeyRe.MatchString(idempotencyKey)
}

// payoutSourceTotalsTx is the one source-credit check of a payout row. It runs
// before the transfer is signed (RevalidatePayoutReadyTx) and again when the
// confirmed transfer claims the row (ClaimPayoutReady). Settlement links a
// credit only to a row of its own provider, so the sources are found through
// the provider's index and no index on settlement_id is needed. span, when
// given, bounds the read to the time its sources cover.
func payoutSourceTotalsTx(ctx context.Context, q sqlQueryer, payoutID int64, providerID, windowEnd string, span *PayoutSourceSpan) (payoutSourceTotals, error) {
	var t payoutSourceTotals
	spanLRC, spanArgs := span.sql("ledger_request_credits")
	spanView, _ := span.sql("lrc")
	if err := q.QueryRowContext(ctx, `
SELECT COUNT(*)
  FROM ledger_request_credits
 WHERE provider_id = ? AND settlement_id = ?`+spanLRC, append([]any{providerID, payoutID}, spanArgs...)...).Scan(&t.sources); err != nil {
		return t, err
	}
	if err := q.QueryRowContext(ctx, `
SELECT COUNT(*),
       COALESCE(SUM(lrc.gross_credits), 0),
       COALESCE(SUM(lrc.provider_credits), 0),
       COALESCE(SUM(lrc.gross_credits - lrc.provider_credits), 0)
  FROM ledger_request_credits lrc
  JOIN spec022_payable_request_credits payable ON payable.id = lrc.id
 WHERE lrc.settlement_id = ?
   AND lrc.settled = 1
   AND lrc.provider_id = ?
   AND lrc.ts_utc < ?`+spanView, append([]any{payoutID, providerID, windowEnd}, spanArgs...)...).Scan(&t.count, &t.gross, &t.provider, &t.operator); err != nil {
		return t, err
	}
	// SPEC-022 R-15.11: credits rolled up out of this payout were
	// payable, settled into it, and inside its window when they were
	// rolled up; their aggregates count as those credits.
	var rolledCount, rolledGross, rolledProvider int64
	if err := q.QueryRowContext(ctx, `
SELECT COALESCE(SUM(credit_count), 0), COALESCE(SUM(gross_credits), 0), COALESCE(SUM(provider_credits), 0)
  FROM ledger_settled_rollups
 WHERE settlement_id = ? AND provider_id = ?`, payoutID, providerID).Scan(&rolledCount, &rolledGross, &rolledProvider); err != nil {
		return t, err
	}
	t.sources += rolledCount
	t.count += rolledCount
	t.gross += rolledGross
	t.provider += rolledProvider
	t.operator += rolledGross - rolledProvider
	return t, nil
}

// PayoutSourceSpan is the time the source credits of a payout row cover. A
// settled credit never changes its time or its payout, so a span read before a
// transaction still holds inside it.
type PayoutSourceSpan struct{ first, last string }

func (p *PayoutSourceSpan) sql(alias string) (string, []any) {
	if p == nil {
		return "", nil
	}
	return ` AND ` + alias + `.settled = 1 AND ` + alias + `.ts_utc >= ? AND ` + alias + `.ts_utc <= ?`, []any{p.first, p.last}
}

// PayoutSourceSpan reads it. It looks at every settled credit of the row's
// provider that is still in the ledger, so it belongs outside a write
// transaction and uses a read connection; the checks inside a transaction are
// then bounded by the row itself.
func (s *Store) PayoutSourceSpan(ctx context.Context, payoutID int64) (*PayoutSourceSpan, error) {
	var first, last sql.NullString
	if err := s.reader().QueryRowContext(ctx, `
SELECT MIN(lrc.ts_utc), MAX(lrc.ts_utc)
  FROM ledger_payout_ready lpr
  JOIN ledger_request_credits lrc ON lrc.provider_id = lpr.provider_id AND lrc.settled = 1 AND lrc.settlement_id = lpr.id
 WHERE lpr.id = ?`, payoutID).Scan(&first, &last); err != nil {
		return nil, fmt.Errorf("payout source span: %w", err)
	}
	return &PayoutSourceSpan{first: first.String, last: last.String}, nil
}

// PayoutCheckInputs identifies what can end a failed source check of a row: the
// decisions, ended holds and quarantine resolutions there are, and the row's own
// figures. A changed value means the check is worth repeating.
func (s *Store) PayoutCheckInputs(ctx context.Context, payoutID int64) (string, error) {
	var out string
	if err := s.reader().QueryRowContext(ctx, `
SELECT (SELECT COALESCE(MAX(id), 0) FROM card_funding_decisions)
    || ':' || (SELECT COUNT(*) FROM card_hold_reasons WHERE ended_at_utc <> '')
    || ':' || (SELECT COALESCE(MAX(id), 0) FROM ledger_quarantine_resolutions)
    || ':' || COALESCE((SELECT status || ':' || source_credit_count || ':' || gross_credits || ':' || provider_credits || ':' || operator_credits
                          FROM ledger_payout_ready WHERE id = ?), '')`, payoutID).Scan(&out); err != nil {
		return "", fmt.Errorf("payout check inputs: %w", err)
	}
	return out, nil
}

// PayoutReadyCheck is the state of a payout row before its transfer is signed.
type PayoutReadyCheck struct {
	// Ready is false when the row is missing, voided or consumed.
	Ready bool
	// SourcesValid is true when every source credit is still payable and the
	// row's totals equal theirs, or the row is a reorg compensation.
	SourcesValid bool
	// Unpayable is true when some source credits are not payable any more.
	Unpayable bool
	// OnHold is true when a source credit is card-funded and its buyer
	// account is on a payment hold (SPEC-005 §7.9). Only the
	// check before the transfer looks at it: a claim records a transfer that
	// already happened.
	OnHold bool
	// Detail describes a mismatch for the operator log.
	Detail string
}

// RevalidatePayoutReadyTx applies ClaimPayoutReady's source-credit check on
// the caller's transaction and writes nothing. The payout runner calls it in
// the transaction that allocates an attempt, so a row that the claim would
// refuse after the transfer is never sent.
func (s *Store) RevalidatePayoutReadyTx(ctx context.Context, conn *sql.Conn, payoutID int64, span *PayoutSourceSpan) (PayoutReadyCheck, error) {
	var providerID, windowEnd, status, idempotencyKey string
	var count, gross, provider, operator int64
	err := conn.QueryRowContext(ctx, `
SELECT provider_id, window_end_utc, source_credit_count, gross_credits, provider_credits, operator_credits, status, idempotency_key
  FROM ledger_payout_ready
 WHERE id = ?`, payoutID).Scan(&providerID, &windowEnd, &count, &gross, &provider, &operator, &status, &idempotencyKey)
	if errors.Is(err, sql.ErrNoRows) {
		return PayoutReadyCheck{}, nil
	}
	if err != nil {
		return PayoutReadyCheck{}, fmt.Errorf("payout revalidation: read row: %w", err)
	}
	if status != "ready" {
		return PayoutReadyCheck{}, nil
	}
	src, err := payoutSourceTotalsTx(ctx, conn, payoutID, providerID, windowEnd, span)
	if err == nil && span != nil && !(src.valid() && src.matches(count, gross, provider, operator)) {
		// A settlement run may have added credits since the span was read.
		src, err = payoutSourceTotalsTx(ctx, conn, payoutID, providerID, windowEnd, nil)
	}
	if err != nil {
		return PayoutReadyCheck{}, fmt.Errorf("payout revalidation: source credits: %w", err)
	}
	out := PayoutReadyCheck{Ready: true, SourcesValid: src.isCompensation(idempotencyKey) || src.valid() && src.matches(count, gross, provider, operator)}
	if !out.SourcesValid {
		out.Unpayable = src.sources > src.count
		out.Detail = fmt.Sprintf("row_count=%d sources=%d payable=%d row_provider_credits=%d payable_provider_credits=%d", count, src.sources, src.count, provider, src.provider)
	}
	// The hold table is short, so the join starts there.
	if err := conn.QueryRowContext(ctx, `
SELECT EXISTS (
    SELECT 1
      FROM card_funded_account_holds cah
     CROSS JOIN card_funded_request_credits cfc ON cfc.buyer_account_id = cah.account_id AND cfc.resolution <> 'voided' AND cfc.covered_reason_id < cah.latest_reason_id
     CROSS JOIN ledger_request_credits lrc ON lrc.id = cfc.request_credit_id
     WHERE lrc.settlement_id = ?)`, payoutID).Scan(&out.OnHold); err != nil {
		return PayoutReadyCheck{}, fmt.Errorf("payout revalidation: account holds: %w", err)
	}
	return out, nil
}

// ErrPayoutSourcesRolledUp means some source credits of the row are kept only
// as aggregates (SPEC-022 R-15.11) and cannot be settled again one by one.
var ErrPayoutSourcesRolledUp = errors.New("payout: source credits are rolled up")

// ErrPayoutIsCompensation means the row compensates an orphaned transfer
// (SPEC-016 §9.5b.1): it has no source credits, so a void would drop the amount.
var ErrPayoutIsCompensation = errors.New("payout: row is a reorg compensation")

// PayoutVoid is the outcome of VoidPayoutReadyTx.
type PayoutVoid struct {
	// Voided is false when the row is missing, voided or consumed.
	Voided bool
	// Released credits are payable; the next settlement run settles them once.
	ReleasedCount, ReleasedProviderCredits int64
	// Withheld credits failed the source check or are on a payment hold. They
	// are unlinked too and stay out of settlement for as long as that lasts.
	WithheldCount, WithheldProviderCredits int64
	// IntegrityHeld credits meet the source check but are inside a held
	// compute-integrity hold, which applies to them again once they are
	// unsettled (SPEC-022 R-16). They wait for that hold.
	IntegrityHeldCount, IntegrityHeldProviderCredits int64
}

// VoidPayoutReadyTx moves a ready payout row to voided on the caller's
// transaction and releases its source credits (SPEC-005 §7.10). The caller
// owns the checks that no transfer attempt exists and the audit record.
//
// The credits' own rows keep every money field; the only change is that they
// are unsettled again, and trg_lrc_settled_link_immutable allows it only for a
// credit with an append-only release record on a row that is voided. Voided is
// final, so a credit cannot be released from a row that is paid or can still
// be paid.
func (s *Store) VoidPayoutReadyTx(ctx context.Context, conn *sql.Conn, payoutID int64, span *PayoutSourceSpan) (PayoutVoid, error) {
	var providerID, windowEnd, status, idempotencyKey string
	var count int64
	err := conn.QueryRowContext(ctx, `SELECT provider_id, window_end_utc, source_credit_count, status, idempotency_key FROM ledger_payout_ready WHERE id = ?`, payoutID).Scan(&providerID, &windowEnd, &count, &status, &idempotencyKey)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && status != "ready") {
		return PayoutVoid{}, nil
	}
	if err != nil {
		return PayoutVoid{}, fmt.Errorf("void payout row: read: %w", err)
	}
	if reorgCompensationKeyRe.MatchString(idempotencyKey) {
		return PayoutVoid{}, ErrPayoutIsCompensation
	}
	var rolledUp bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM ledger_settled_rollups WHERE settlement_id = ?)`, payoutID).Scan(&rolledUp); err != nil {
		return PayoutVoid{}, fmt.Errorf("void payout row: rollups: %w", err)
	}
	if rolledUp {
		return PayoutVoid{}, ErrPayoutSourcesRolledUp
	}
	out := PayoutVoid{Voided: true}
	spanLRC, spanArgs := span.sql("lrc")
	if span != nil {
		// Every credit of the row must be released. When the span does not
		// hold as many as the row counts, look at all of the provider's.
		var found int64
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM ledger_request_credits lrc WHERE lrc.provider_id = ? AND lrc.settled = 1 AND lrc.settlement_id = ?`+spanLRC,
			append([]any{providerID, payoutID}, spanArgs...)...).Scan(&found); err != nil {
			return PayoutVoid{}, fmt.Errorf("void payout row: count source credits: %w", err)
		}
		if found != count {
			spanLRC, spanArgs = "", nil
		}
	}
	if err := conn.QueryRowContext(ctx, `
SELECT COALESCE(SUM(ok AND NOT integrity), 0), COALESCE(SUM((ok AND NOT integrity) * provider_credits), 0),
       COALESCE(SUM(1 - ok), 0), COALESCE(SUM((1 - ok) * provider_credits), 0),
       COALESCE(SUM(ok AND integrity), 0), COALESCE(SUM((ok AND integrity) * provider_credits), 0)
  FROM (
    SELECT lrc.provider_credits,
           lrc.ts_utc < ? AND EXISTS (SELECT 1 FROM spec022_payable_request_credits payable WHERE payable.id = lrc.id) AND NOT `+cardFundedHeldSQL("lrc")+` AS ok,
           `+computeIntegrityHeldSQL("lrc", `
          AND `+computeIntegrityHoldServedModelSQL("lrc", "cieh"))+` AS integrity
      FROM ledger_request_credits lrc
     WHERE lrc.provider_id = ? AND lrc.settled = 1 AND lrc.settlement_id = ?`+spanLRC+`)`, append([]any{windowEnd, providerID, payoutID}, spanArgs...)...).
		Scan(&out.ReleasedCount, &out.ReleasedProviderCredits, &out.WithheldCount, &out.WithheldProviderCredits,
			&out.IntegrityHeldCount, &out.IntegrityHeldProviderCredits); err != nil {
		return PayoutVoid{}, fmt.Errorf("void payout row: source credits: %w", err)
	}
	now := sqliteTimeText(time.Now())
	for _, step := range []struct {
		what, stmt string
		args       []any
	}{
		{"record releases", `
INSERT INTO ledger_payout_void_releases (payout_id, request_credit_id, provider_credits, released_at_utc)
SELECT ?, lrc.id, lrc.provider_credits, ?
  FROM ledger_request_credits lrc
 WHERE lrc.provider_id = ? AND lrc.settled = 1 AND lrc.settlement_id = ?` + spanLRC, append([]any{payoutID, now, providerID, payoutID}, spanArgs...)},
		{"void", `UPDATE ledger_payout_ready SET status = 'voided' WHERE id = ? AND status = 'ready'`, []any{payoutID}},
		{"release credits", `
UPDATE ledger_request_credits
   SET settled = 0, settlement_id = NULL, updated_at_utc = ?
 WHERE id IN (SELECT request_credit_id FROM ledger_payout_void_releases WHERE payout_id = ?)`, []any{now, payoutID}},
		// The released credits can settle again: queue them for the next
		// settlement run's quarantine recheck.
		{"queue settlement quarantine recheck", queueSettlementQuarantineRecheckSQL + `lrc.id IN (SELECT request_credit_id FROM ledger_payout_void_releases WHERE payout_id = ?)`, []any{payoutID}},
	} {
		if _, err := conn.ExecContext(ctx, step.stmt, step.args...); err != nil {
			return PayoutVoid{}, fmt.Errorf("void payout row: %s: %w", step.what, err)
		}
	}
	return out, nil
}
