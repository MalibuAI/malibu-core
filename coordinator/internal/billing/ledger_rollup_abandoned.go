package billing

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

// SPEC-022 R-15.11a: abandoned-payout rollup. A ready payout that can never be
// sent keeps its credits hot without a limit. Once its window ended at least
// billing.ledger_rollup.abandoned_payouts.after_days ago and its provider has
// no payout address the runner can send to, its credits roll up like those of
// a consumed payout. The payout row stays ready with unchanged totals: payout
// revalidation counts the rolled-up credits as its sources, so the payout is
// still paid in full once an address is registered, and a void refuses it
// (ErrPayoutSourcesRolledUp). Nothing is forfeited; the payout is recorded in
// the append-only ledger_rollup_abandoned_payouts as unclaimed liability.

// ledgerRollupAbandonedMinAfter is the code floor of the abandoned wait.
const ledgerRollupAbandonedMinAfter = time.Duration(config.LedgerRollupAbandonedMinAfterDays) * 24 * time.Hour

// Abandoned policy states in LedgerRollupReport.AbandonedPolicy.
const (
	ledgerRollupAbandonedOff         = "off"
	ledgerRollupAbandonedOn          = "on"
	ledgerRollupAbandonedNoHotWallet = "refused_no_hot_wallet"
	ledgerRollupAbandonedNoSchema    = "refused_no_payout_schema"
	ledgerRollupAbandonedNoIndex     = "refused_no_settlement_index"
)

// Reasons a ready payout is not abandoned. All can clear.
const (
	ledgerRollupSkipPayoutNotConsumed = "payout_not_consumed"
	ledgerRollupSkipAbandonedTooNew   = "abandoned_window_too_recent"
	ledgerRollupSkipHasAddress        = "abandoned_payout_address_usable"
	ledgerRollupSkipLiveAttempt       = "abandoned_payout_attempt"
	ledgerRollupSkipSourceCheck       = "abandoned_payout_source_check"
	ledgerRollupSkipIntegrityHold     = "abandoned_compute_integrity_hold"
	ledgerRollupSkipCompensation      = "abandoned_compensation_row"
	ledgerRollupSkipCardFunded        = "abandoned_card_funded_credit"
	ledgerRollupSkipSourcesInvalid    = "abandoned_payout_sources_invalid"
	ledgerRollupSkipDeferred          = "abandoned_deferred"
)

// ledgerRollupAbandonedTables are the payout pipeline tables the rule reads.
// The payout migrations create them; without them nothing counts as
// abandoned.
var ledgerRollupAbandonedTables = []string{"provider_payout_addresses", "payout_attempts", "payout_source_checks"}

// ledgerRollupAbandonedPayoutSQL reads, for one ready payout, everything the
// rule needs besides the row itself. Each part is keyed: the address by
// (provider_id, chain), attempts and source checks by payout_id, holds by
// provider_id. An address counts as usable exactly as the payout runner's
// selection reads it (base-mainnet, payout_allowed = 1, registered against
// the current hot wallet; the case of the stored wallet text is ignored, so
// any address the runner could select keeps the payout). Any attempt that is
// not abandoned, or that carries a transaction, keeps it too, as does a held
// compute-integrity hold of the provider that started before the window end.
const ledgerRollupAbandonedPayoutSQL = `
SELECT EXISTS (SELECT 1 FROM provider_payout_addresses ppa
                WHERE ppa.provider_id = ?1 AND ppa.chain = 'base-mainnet' AND ppa.payout_allowed = 1
                  AND lower(ppa.registered_against_hot_wallet) = lower(?2)),
       EXISTS (SELECT 1 FROM payout_attempts pa
                WHERE pa.payout_id = ?3
                  AND (pa.abandoned_at_utc IS NULL OR pa.tx_hash IS NOT NULL OR pa.broadcast_at_utc IS NOT NULL)),
       EXISTS (SELECT 1 FROM payout_source_checks psc WHERE psc.payout_id = ?3),
       EXISTS (SELECT 1 FROM compute_integrity_earnings_holds cieh
                WHERE cieh.provider_id = ?1 AND cieh.status = 'held' AND cieh.window_start_utc < ?4)`

// ledgerRollupAbandonedCardSQL is true when a hot source credit of the payout
// is card-funded, whatever its decision: a released credit is held again when
// its buyer account gets a newer hold reason (cardFundedHeldSQL), and that
// hold reaches the payout only through the credit's hot row. It is part of
// the payout-wide verdict, read once per payout per run (ledgerRollupAbandonedPolicy.wide);
// each request's own credits are checked again inside the write transaction.
const ledgerRollupAbandonedCardSQL = `
SELECT EXISTS (
    SELECT 1
      FROM ledger_request_credits lrc
     WHERE lrc.provider_id = ? AND lrc.settlement_id = ?
       AND EXISTS (SELECT 1 FROM card_funded_request_credits cf WHERE cf.request_credit_id = lrc.id))`

// ledgerRollupAbandonedSpanSQL is the time the payout's hot source credits
// cover, read through idx_lrc_settlement_request (which the policy requires).
const ledgerRollupAbandonedSpanSQL = `SELECT MIN(ts_utc), MAX(ts_utc) FROM ledger_request_credits WHERE settlement_id = ? AND provider_id = ? AND settled = 1`

// ledgerRollupAbandonedMarkSQL records a payout the first time one of its
// requests rolls up under the rule, in that transaction.
const ledgerRollupAbandonedMarkSQL = `
INSERT OR IGNORE INTO ledger_rollup_abandoned_payouts (
    payout_id, provider_id, window_end_utc, source_credit_count, gross_credits, provider_credits, after_days, marked_at_utc
)
SELECT id, provider_id, window_end_utc, source_credit_count, gross_credits, provider_credits, ?, ?
  FROM ledger_payout_ready
 WHERE id = ? AND status = 'ready'`

func (s *Store) ensureLedgerRollupAbandonedTables(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `
-- SPEC-022 R-15.11a: ready payouts whose credits rolled up unpaid, with their
-- totals when first rolled up. The payout row stays ready and is still paid
-- in full; this is the unclaimed-liability record. Append-only.
CREATE TABLE IF NOT EXISTS ledger_rollup_abandoned_payouts (
    payout_id INTEGER PRIMARY KEY,
    provider_id TEXT NOT NULL,
    window_end_utc TEXT NOT NULL,
    source_credit_count INTEGER NOT NULL CHECK(source_credit_count >= 0),
    gross_credits INTEGER NOT NULL CHECK(gross_credits >= 0),
    provider_credits INTEGER NOT NULL CHECK(provider_credits >= 0),
    after_days INTEGER NOT NULL CHECK(after_days >= 120),
    marked_at_utc TEXT NOT NULL
);
CREATE TRIGGER IF NOT EXISTS trg_lrap_no_update
BEFORE UPDATE ON ledger_rollup_abandoned_payouts
BEGIN
    SELECT RAISE(ABORT, 'ledger rollup abandoned payout record is append-only');
END;
CREATE TRIGGER IF NOT EXISTS trg_lrap_no_delete
BEFORE DELETE ON ledger_rollup_abandoned_payouts
BEGIN
    SELECT RAISE(ABORT, 'ledger rollup abandoned payout record is append-only');
END;`)
	return err
}

// ledgerRollupAbandonedPolicy is the rule as one run applies it.
type ledgerRollupAbandonedPolicy struct {
	// notAfter: a payout whose window ended after it is too recent.
	notAfter  time.Time
	afterDays int64
	hotWallet string
	// maxPayouts caps the abandoned payouts one run takes, by any route
	// (walk, held request, request of another payout, write transaction).
	maxPayouts int
	// wide is the run's payout-wide verdict per payout: no card-funded hot
	// source credit, and hot sources plus rollups equal to the row's
	// totals. It reads all of the payout's hot credits, so it is read once
	// per run, normally outside the write lock by the walk.
	wide map[int64]string
	// admitted are the payouts this run took under the rule.
	admitted map[int64]bool
}

// admit takes an abandoned payout into this run unless the cap is reached.
func (p *ledgerRollupAbandonedPolicy) admit(id int64) bool {
	if p.admitted[id] {
		return true
	}
	if len(p.admitted) >= p.maxPayouts {
		return false
	}
	p.admitted[id] = true
	return true
}

// ledgerRollupAbandonedPolicyFor returns the run's policy (nil when the rule
// is off or cannot apply) and its state for the report.
func (s *Store) ledgerRollupAbandonedPolicyFor(ctx context.Context, opts LedgerRollupOptions) (*ledgerRollupAbandonedPolicy, string, error) {
	if !opts.AbandonedEnabled {
		return nil, ledgerRollupAbandonedOff, nil
	}
	// Without the hot wallet no address can be matched the way the runner
	// matches it, so no payout is taken as abandoned.
	hot := strings.TrimSpace(opts.PayoutHotWallet)
	if hot == "" {
		return nil, ledgerRollupAbandonedNoHotWallet, nil
	}
	for _, table := range ledgerRollupAbandonedTables {
		var exists bool
		if err := s.reader().QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?)`, table).Scan(&exists); err != nil {
			return nil, "", err
		}
		if !exists {
			return nil, ledgerRollupAbandonedNoSchema, nil
		}
	}
	// The payout-wide check reads one payout's credits by settlement_id
	// inside the write transaction; without the operator-built index that
	// read walks the provider's whole hot history under the lock.
	var indexed bool
	if err := s.reader().QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'index' AND name = 'idx_lrc_settlement_request')`).Scan(&indexed); err != nil {
		return nil, "", err
	}
	if !indexed {
		return nil, ledgerRollupAbandonedNoIndex, nil
	}
	return &ledgerRollupAbandonedPolicy{
		notAfter:   s.nowUTC().Add(-opts.AbandonedAfter),
		afterDays:  int64(opts.AbandonedAfter / (24 * time.Hour)),
		hotWallet:  hot,
		maxPayouts: max(opts.AbandonedMaxPayouts, 1),
		wide:       map[int64]string{},
		admitted:   map[int64]bool{},
	}, ledgerRollupAbandonedOn, nil
}

// ledgerRollupAbandonedLive is false once a reload turned the rule off.
func (s *Store) ledgerRollupAbandonedLive() bool {
	current, ok := s.ledgerRollupOptions()
	return !ok || current.AbandonedEnabled
}

// ledgerRollupAbandonedChecker applies the policy on one connection, caching
// each payout's verdict. It lives for one write transaction or one walk, so
// the cached verdicts cannot go stale under it within a transaction. A walk
// checker reuses the run's payout-wide verdicts; a write-transaction checker
// (fresh) reads them again under the lock.
type ledgerRollupAbandonedChecker struct {
	policy *ledgerRollupAbandonedPolicy
	cache  map[int64]string
	fresh  bool
}

func (p *ledgerRollupAbandonedPolicy) checker() *ledgerRollupAbandonedChecker {
	if p == nil {
		return nil
	}
	return &ledgerRollupAbandonedChecker{policy: p, cache: map[int64]string{}}
}

// txChecker is the checker of one write transaction.
func (p *ledgerRollupAbandonedPolicy) txChecker() *ledgerRollupAbandonedChecker {
	c := p.checker()
	if c != nil {
		c.fresh = true
	}
	return c
}

// payoutAbandoned reports why a ready payout row (columns id, provider_id,
// window_end_utc, idempotency_key, source_credit_count, gross_credits,
// provider_credits, operator_credits) is not abandoned, or "" when it is; ""
// also admits the payout to the run (the cap). A nil checker means the rule
// is off.
func (c *ledgerRollupAbandonedChecker) payoutAbandoned(ctx context.Context, q evidenceQueryer, p archiveRow, cutoff time.Time) (string, error) {
	if c == nil {
		return ledgerRollupSkipPayoutNotConsumed, nil
	}
	id, _ := p.int64("id")
	if reason, ok := c.cache[id]; ok {
		return reason, nil
	}
	reason, err := c.check(ctx, q, id, p, cutoff)
	if err != nil {
		return "", err
	}
	c.cache[id] = reason
	return reason, nil
}

func (c *ledgerRollupAbandonedChecker) check(ctx context.Context, q evidenceQueryer, id int64, p archiveRow, cutoff time.Time) (string, error) {
	providerID, _ := p.str("provider_id")
	endText, _ := p.str("window_end_utc")
	key, _ := p.str("idempotency_key")
	if reorgCompensationKeyRe.MatchString(key) {
		return ledgerRollupSkipCompensation, nil
	}
	end, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(endText))
	if err != nil || end.After(cutoff) {
		return "settlement_window_too_recent", nil
	}
	if end.After(c.policy.notAfter) {
		return ledgerRollupSkipAbandonedTooNew, nil
	}
	var address, attempt, sourceCheck, integrity bool
	if err := q.QueryRowContext(ctx, ledgerRollupAbandonedPayoutSQL, providerID, c.policy.hotWallet, id, endText).
		Scan(&address, &attempt, &sourceCheck, &integrity); err != nil {
		return "", fmt.Errorf("ledger rollup: abandoned payout %d: %w", id, err)
	}
	switch {
	case address:
		return ledgerRollupSkipHasAddress, nil
	case attempt:
		return ledgerRollupSkipLiveAttempt, nil
	case sourceCheck:
		return ledgerRollupSkipSourceCheck, nil
	case integrity:
		return ledgerRollupSkipIntegrityHold, nil
	}
	// A write-transaction checker never reuses the walk's verdict.
	var wide string
	var ok bool
	if !c.fresh {
		wide, ok = c.policy.wide[id]
	}
	if !ok {
		if wide, err = payoutWideVerdict(ctx, q, id, providerID, endText, p); err != nil {
			return "", err
		}
		c.policy.wide[id] = wide
	}
	if wide != "" {
		return wide, nil
	}
	if !c.policy.admit(id) {
		return ledgerRollupSkipDeferred, nil
	}
	return "", nil
}

// payoutWideVerdict checks the payout's hot source credits as a whole: none
// is card-funded, and they plus the rollups equal the row's totals, every one
// payable (the runner's own source check, payoutSourceTotalsTx). A payout
// already failing that check is not rolled up. The walk reads it once per run
// and each write transaction reads it again under the lock, so the rollup
// itself never leaves a partly rolled-up row with a hot credit it would have
// to release; a credit quarantined later still can (SPEC-022 R-15.11a). The
// card and span reads use idx_lrc_settlement_request, which the policy
// requires; the source totals are bounded by that span.
func payoutWideVerdict(ctx context.Context, q evidenceQueryer, id int64, providerID, windowEnd string, p archiveRow) (string, error) {
	var card bool
	if err := q.QueryRowContext(ctx, ledgerRollupAbandonedCardSQL, providerID, id).Scan(&card); err != nil {
		return "", fmt.Errorf("ledger rollup: abandoned payout %d card-funded credits: %w", id, err)
	}
	if card {
		return ledgerRollupSkipCardFunded, nil
	}
	// The span bounds the source totals by the payout's own credits, as
	// the runner bounds them in its transaction (PayoutSourceSpan).
	var first, last sql.NullString
	if err := q.QueryRowContext(ctx, ledgerRollupAbandonedSpanSQL, id, providerID).Scan(&first, &last); err != nil {
		return "", fmt.Errorf("ledger rollup: abandoned payout %d source span: %w", id, err)
	}
	src, err := payoutSourceTotalsTx(ctx, q, id, providerID, windowEnd, &PayoutSourceSpan{first: first.String, last: last.String})
	if err != nil {
		return "", fmt.Errorf("ledger rollup: abandoned payout %d sources: %w", id, err)
	}
	count, _ := p.int64("source_credit_count")
	gross, _ := p.int64("gross_credits")
	provider, _ := p.int64("provider_credits")
	operator, _ := p.int64("operator_credits")
	if !src.valid() || !src.matches(count, gross, provider, operator) {
		return ledgerRollupSkipSourcesInvalid, nil
	}
	return "", nil
}

// requestCardFunded is true when a credit of the request is card-funded.
func requestCardFunded(ctx context.Context, q evidenceQueryer, ph string, args []any) (bool, error) {
	var n int64
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM card_funded_request_credits WHERE request_credit_id IN (`+ph+`)`, args...).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// ledgerRollupRunStats accumulates what one run's walks saw. A run walks from
// the cursor once per archive, so payouts are counted once each by id.
type ledgerRollupRunStats struct {
	payouts map[int64]ledgerRollupPayoutNote
	// policy is the run's abandoned policy (nil when off); its admitted
	// payouts are the ones counted as abandoned.
	policy *ledgerRollupAbandonedPolicy
	kept   map[string]int
}

type ledgerRollupPayoutNote struct {
	kind    string
	credits int64
}

const (
	ledgerRollupPayoutReady     = "ready"
	ledgerRollupPayoutTooRecent = "too_recent"
	ledgerRollupPayoutVoided    = "voided"
	ledgerRollupPayoutDeferred  = "abandoned_deferred"
)

func newLedgerRollupRunStats() *ledgerRollupRunStats {
	return &ledgerRollupRunStats{payouts: map[int64]ledgerRollupPayoutNote{}, kept: map[string]int{}}
}

func (st *ledgerRollupRunStats) isAdmitted(id int64) bool {
	return st.policy != nil && st.policy.admitted[id]
}

func (st *ledgerRollupRunStats) note(id int64, kind string, credits int64) {
	st.payouts[id] = ledgerRollupPayoutNote{kind: kind, credits: credits}
}

func (st *ledgerRollupRunStats) fill(r *LedgerRollupReport) {
	r.SkippedReadyPayouts, r.SkippedReadyCredits = 0, 0
	r.SkippedTooRecentPayouts, r.SkippedTooRecentCredits = 0, 0
	r.SkippedVoidedPayouts, r.SkippedVoidedCredits = 0, 0
	r.AbandonedDeferredPayouts = 0
	for id, n := range st.payouts {
		if st.isAdmitted(id) {
			// Taken under the rule by another route later in the run.
			continue
		}
		switch n.kind {
		case ledgerRollupPayoutReady:
			r.SkippedReadyPayouts++
			r.SkippedReadyCredits += n.credits
		case ledgerRollupPayoutTooRecent:
			r.SkippedTooRecentPayouts++
			r.SkippedTooRecentCredits += n.credits
		case ledgerRollupPayoutVoided:
			r.SkippedVoidedPayouts++
			r.SkippedVoidedCredits += n.credits
		case ledgerRollupPayoutDeferred:
			r.AbandonedDeferredPayouts++
		}
	}
	if st.policy != nil {
		r.AbandonedPayouts = len(st.policy.admitted)
	}
	if len(st.kept) > 0 {
		r.KeptReasons = make(map[string]int, len(st.kept))
		for k, v := range st.kept {
			r.KeptReasons[k] = v
		}
	}
}
