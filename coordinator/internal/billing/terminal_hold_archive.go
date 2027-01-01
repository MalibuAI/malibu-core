package billing

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/sqliteutil"
)

// SPEC-022 R-15.2 (amended in v0.4.29) and R-15.13 (Epic #355 P1.5):
// terminal holds. Evidence retention keeps a request hot while any R-15.2
// condition fails and re-checks it every lap from the holds table. Some of
// those holds never clear. billing.retention.terminal_holds (off by default,
// SIGHUP-reloadable, re-read at every delete batch) archives them once every
// credit and verdict of the request is older than after_days (default 90):
//
//   - Payable terminal holds go through the normal archive: a request whose
//     credits are all settled into a ready or consumed payout, held only
//     because a verdict is quarantined, an account scope has no route
//     snapshot, or its settlement finality never closed, is eligible. Its
//     credits get the usual tombstones in settlement_evidence_archived_credits
//     and stay payable exactly as before; only the finality of scopes that
//     closed is frozen.
//   - Never-payable evidence gets its own archive files (kind 'unpayable',
//     prefix settlement-evidence-unpayable) and a marker per credit in
//     settlement_evidence_archived_unpayable_credits. A marker never makes a
//     credit payable: the payable view reads only the tombstone table.
//     Triggers keep the two tables disjoint, refuse a force-credit for a
//     marked credit (evidence_archived_unpayable), and freeze its money,
//     settled and quarantine columns. The first deletion records billing
//     compat contract 24.
//
// Nothing is deleted unless a verified archive holds it, and every deletion
// re-checks its predicate inside its BEGIN IMMEDIATE transaction.

const (
	evidenceArchiveKindPayable   = "payable"
	evidenceArchiveKindUnpayable = "unpayable"
	unpayableArchiveNamePrefix   = "settlement-evidence-unpayable"

	// evidenceArchivedUnpayableCode is the force-credit refusal for a credit
	// whose evidence the never-payable archive removed (SPEC-005 §11.6).
	evidenceArchivedUnpayableCode = "evidence_archived_unpayable"

	// Marker reasons.
	unpayableReasonQuarantineUnresolved = "quarantine_unresolved"
	unpayableReasonQuarantineVoided     = "quarantine_voided"
	unpayableReasonVerdictsNotPayable   = "verdicts_not_payable"

	// Never-payable skip reasons (report counts only).
	unpayableSkipCreditPayable    = "credit_payable"
	unpayableSkipCreditSettled    = "credit_settled"
	unpayableSkipForceCredit      = "quarantine_force_credit"
	unpayableSkipCorrectionOpen   = "quarantine_correction_open"
	unpayableSkipNotEnforce       = "credit_not_enforce"
	unpayableSkipIntegrityHeld    = "compute_integrity_held"
	unpayableSkipCardFunded       = "card_funded_open"
	unpayableSkipNoClosedVerdict  = "verdict_missing"
	unpayableSkipPayableVerdict   = "verdict_payable"
	unpayableSkipTooYoung         = "unpayable_too_young"
	unpayableSkipHoldReasonChange = "hold_reason_changed"

	// Stage statuses (UnpayableArchiveReport.Status).
	UnpayableArchiveStatusOff               = "off"
	UnpayableArchiveStatusRefusedFloor      = "refused_below_floor"
	UnpayableArchiveStatusNothingEligible   = "nothing_eligible"
	UnpayableArchiveStatusDeleted           = "deleted"
	UnpayableArchiveStatusBudget            = "run_budget_spent"
	UnpayableArchiveStatusDisabled          = "disabled"
	UnpayableArchiveStatusDiskLow           = "refused_archive_disk_low"
	UnpayableArchiveStatusInvalid           = "refused_archive_invalid"
	UnpayableArchiveStatusOffhostUnverified = "refused_offhost_unverified"

	// terminalHoldMinAfter is the code floor of after_days.
	terminalHoldMinAfter = 60 * 24 * time.Hour
)

// billingCompatContractUnpayableArchive is contract 24 (SPEC-022 R-15.13).
const billingCompatContractUnpayableArchive = 24

// unpayableHoldReasons are the retention hold reasons the never-payable
// stage walks.
var unpayableHoldReasons = []string{retentionSkipQuarantined, retentionSkipNotPayable}

var errUnpayableArchiveDisabled = errors.New("never-payable evidence archive disabled during the run")

// TerminalHoldOptions are the effective billing.retention.terminal_holds
// settings.
type TerminalHoldOptions struct {
	PayableEnabled   bool
	UnpayableEnabled bool
	// After is the age past which a terminal hold is archived.
	After time.Duration
	// FloorDays is config.TerminalHoldFloorDays (0: not set); After below
	// it, below 60 days, or below the verdict-close grace plus the
	// reconcile horizon turns both parts off.
	FloorDays int
}

// WithTerminalHoldFloorDays sets the configured floor of after_days.
func (o EvidenceRetentionOptions) WithTerminalHoldFloorDays(days int) EvidenceRetentionOptions {
	o.TerminalHolds.FloorDays = days
	return o
}

// terminalHoldFloor is the shortest After the run accepts.
func (o EvidenceRetentionOptions) terminalHoldFloor() time.Duration {
	floor := terminalHoldMinAfter
	grace := o.VerdictCloseGrace
	if grace <= 0 {
		grace = evidenceRetentionDefaultGrace
	}
	if d := grace + o.ReconcileHorizon; d > floor {
		floor = d
	}
	if d := time.Duration(o.TerminalHolds.FloorDays) * 24 * time.Hour; d > floor {
		floor = d
	}
	return floor
}

// terminalHoldAboveFloor reports whether After is at or above the floor.
func (o EvidenceRetentionOptions) terminalHoldAboveFloor() bool {
	return o.TerminalHolds.After > 0 && o.TerminalHolds.After >= o.terminalHoldFloor()
}

// terminalHoldCutoff is the instant before which every credit and verdict
// of a terminal hold must lie, when the part is on in both opts and the
// installed options (the SIGHUP kill switch), and zero otherwise. It uses
// the larger after_days of the two.
func (s *Store) terminalHoldCutoff(opts EvidenceRetentionOptions, unpayable bool, now time.Time) time.Time {
	on := func(o EvidenceRetentionOptions) bool {
		if unpayable {
			return o.TerminalHolds.UnpayableEnabled
		}
		return o.TerminalHolds.PayableEnabled
	}
	if !on(opts) || !opts.terminalHoldAboveFloor() {
		return time.Time{}
	}
	after := opts.TerminalHolds.After
	if current, ok := s.evidenceRetentionOptions(); ok {
		if !current.Enabled || !on(current) || !current.terminalHoldAboveFloor() {
			return time.Time{}
		}
		// A SIGHUP that raises after_days applies at once; one that lowers
		// it waits for the next run.
		after = max(after, current.TerminalHolds.After)
	}
	return now.Add(-after).UTC()
}

// terminalHoldWaived reports whether the payable terminal-hold rule applies
// to an otherwise eligible request: every credit is settled (into a live
// payout; evaluateRetentionEligibility checked that first) and every credit
// was created, and every verdict closed, before cutoff.
func terminalHoldWaived(b requestEvidenceBundle, cutoff time.Time) bool {
	if cutoff.IsZero() || len(b.credits) == 0 {
		return false
	}
	for _, c := range b.credits {
		if !c.settled || c.settlementID == nil {
			return false
		}
	}
	return retentionEligibleAt(b, cutoff)
}

func (s *Store) ensureUnpayableArchiveTables(ctx context.Context) error {
	for _, col := range []struct{ table, name, sql string }{
		{"settlement_evidence_archives", "kind", `ALTER TABLE settlement_evidence_archives ADD COLUMN kind TEXT NOT NULL DEFAULT 'payable' CHECK(kind IN ('payable','unpayable'))`},
		{"settlement_evidence_retention_state", "unpayable_holds_cursor", `ALTER TABLE settlement_evidence_retention_state ADD COLUMN unpayable_holds_cursor INTEGER NOT NULL DEFAULT 0 CHECK(unpayable_holds_cursor >= 0)`},
	} {
		exists, err := s.columnExists(ctx, col.table, col.name)
		if err != nil {
			return err
		}
		if !exists {
			if _, err := s.db.ExecContext(ctx, col.sql); err != nil {
				return err
			}
		}
	}
	_, err := s.db.ExecContext(ctx, `
CREATE TABLE IF NOT EXISTS settlement_evidence_archived_unpayable_credits (
    request_credit_id INTEGER PRIMARY KEY,
    request_id TEXT NOT NULL,
    archive_id INTEGER NOT NULL REFERENCES settlement_evidence_archives(id),
    reason TEXT NOT NULL CHECK(reason IN ('quarantine_unresolved','quarantine_voided','verdicts_not_payable')),
    archived_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_seauc_request ON settlement_evidence_archived_unpayable_credits(request_id);
CREATE TRIGGER IF NOT EXISTS trg_seauc_immutable
BEFORE UPDATE ON settlement_evidence_archived_unpayable_credits
BEGIN
    SELECT RAISE(ABORT, 'unpayable archived credit is immutable');
END;
CREATE TRIGGER IF NOT EXISTS trg_seauc_no_delete
BEFORE DELETE ON settlement_evidence_archived_unpayable_credits
WHEN EXISTS (SELECT 1 FROM ledger_request_credits c WHERE c.id = OLD.request_credit_id)
BEGIN
    SELECT RAISE(ABORT, 'unpayable archived credit is permanent');
END;
-- SPEC-022 R-15.13: a credit is archived as payable (tombstone) or as
-- never payable (marker), never both.
CREATE TRIGGER IF NOT EXISTS trg_seauc_not_tombstoned
BEFORE INSERT ON settlement_evidence_archived_unpayable_credits
WHEN EXISTS (SELECT 1 FROM settlement_evidence_archived_credits a WHERE a.request_credit_id = NEW.request_credit_id)
BEGIN
    SELECT RAISE(ABORT, 'a tombstoned credit cannot be archived as unpayable');
END;
CREATE TRIGGER IF NOT EXISTS trg_seac_not_unpayable
BEFORE INSERT ON settlement_evidence_archived_credits
WHEN EXISTS (SELECT 1 FROM settlement_evidence_archived_unpayable_credits u WHERE u.request_credit_id = NEW.request_credit_id)
BEGIN
    SELECT RAISE(ABORT, 'an unpayable archived credit cannot be tombstoned');
END;
-- SPEC-005 §11.6: a force-credit for a credit archived as never payable is
-- refused; its evidence is gone, so it could not be paid correctly.
CREATE TRIGGER IF NOT EXISTS trg_lqr_unpayable_force_credit
BEFORE INSERT ON ledger_quarantine_resolutions
WHEN NEW.resolution_kind = 'force_credit'
  AND EXISTS (SELECT 1 FROM settlement_evidence_archived_unpayable_credits u WHERE u.request_credit_id = NEW.request_credit_id)
BEGIN
    SELECT RAISE(ABORT, 'evidence_archived_unpayable');
END;
-- A marked credit's money columns are immutable, and it never settles or
-- leaves quarantine.
CREATE TRIGGER IF NOT EXISTS trg_lrc_unpayable_immutable
BEFORE UPDATE OF prompt_tokens, completion_tokens, estimated_completion_tokens,
                 charged_prompt_tokens, provider_reported_prompt_tokens,
                 usage_source, prompt_rate_per_mtok, completion_rate_per_mtok,
                 cached_prompt_tokens,
                 global_multiplier_ppm, gross_credits, provider_share_bps,
                 provider_credits, fault_flag, quarantined, settled, settlement_id ON ledger_request_credits
WHEN EXISTS (
      SELECT 1 FROM settlement_evidence_archived_unpayable_credits u
       WHERE u.request_credit_id = OLD.id
  )
  AND (
      COALESCE(OLD.prompt_tokens, -1) != COALESCE(NEW.prompt_tokens, -1)
      OR COALESCE(OLD.charged_prompt_tokens, -1) != COALESCE(NEW.charged_prompt_tokens, -1)
      OR COALESCE(OLD.provider_reported_prompt_tokens, -1) != COALESCE(NEW.provider_reported_prompt_tokens, -1)
      OR COALESCE(OLD.completion_tokens, -1) != COALESCE(NEW.completion_tokens, -1)
      OR COALESCE(OLD.estimated_completion_tokens, -1) != COALESCE(NEW.estimated_completion_tokens, -1)
      OR OLD.usage_source != NEW.usage_source
      OR OLD.prompt_rate_per_mtok != NEW.prompt_rate_per_mtok
      OR COALESCE(OLD.cached_prompt_tokens, -1) != COALESCE(NEW.cached_prompt_tokens, -1)
      OR OLD.completion_rate_per_mtok != NEW.completion_rate_per_mtok
      OR OLD.global_multiplier_ppm != NEW.global_multiplier_ppm
      OR OLD.gross_credits != NEW.gross_credits
      OR OLD.provider_share_bps != NEW.provider_share_bps
      OR OLD.provider_credits != NEW.provider_credits
      OR OLD.fault_flag != NEW.fault_flag
      OR NEW.quarantined < OLD.quarantined
      OR NEW.settled != 0
      OR NEW.settlement_id IS NOT NULL
  )
BEGIN
    SELECT RAISE(ABORT, 'unpayable archived ledger_request_credits row is immutable');
END;`)
	return err
}

// creditArchivedUnpayable reports whether the credit has a never-payable
// marker.
func creditArchivedUnpayable(ctx context.Context, q evidenceQueryer, requestCreditID int64) (bool, error) {
	var n int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM settlement_evidence_archived_unpayable_credits WHERE request_credit_id = ?`, requestCreditID).Scan(&n)
	return n > 0, err
}

// unpayableCreditFacts are the per-credit facts of the never-payable
// predicate that the retention bundle does not carry.
type unpayableCreditFacts struct {
	mode          string
	qualified     bool
	integrityHeld bool
	cardFunded    bool
	latestKind    string
	latestAt      string
	latestDueAt   string
	// touchedAt is the credit row's last write (updated_at_utc, else
	// created_at_utc): every quarantine writer stamps it, so an old credit
	// quarantined recently is young.
	touchedAt string
}

// unpayableCreditFactsSQL reads, per credit of a request: policy mode,
// qualified (the payable view without maturity), under a held
// compute-integrity hold (provider-wide, R-16.2), card-funded without a void,
// and its latest quarantine resolution.
const unpayableCreditFactsSQL = `
SELECT lrc.id,
       COALESCE(lrc.settlement_policy_mode, 'legacy'),
       EXISTS (SELECT 1 FROM spec022_qualified_request_credits q WHERE q.id = lrc.id),
       EXISTS (SELECT 1 FROM compute_integrity_earnings_holds cieh
                WHERE cieh.status = 'held'
                  AND cieh.provider_id = lrc.provider_id
                  AND lrc.ts_utc >= cieh.window_start_utc
                  AND (cieh.window_end_utc IS NULL OR lrc.ts_utc <= cieh.window_end_utc)),
       EXISTS (SELECT 1 FROM card_funded_request_credits cf WHERE cf.request_credit_id = lrc.id AND cf.resolution <> 'voided'),
       COALESCE(r.resolution_kind, ''), COALESCE(r.created_at_utc, ''), COALESCE(r.correction_deadline_at_utc, ''),
       COALESCE(NULLIF(lrc.updated_at_utc, ''), lrc.created_at_utc, '')
  FROM ledger_request_credits lrc
  LEFT JOIN ledger_quarantine_resolutions r ON r.id = (
       SELECT latest.id FROM ledger_quarantine_resolutions latest
        WHERE latest.request_credit_id = lrc.id
        ORDER BY latest.created_at_utc DESC, latest.id DESC
        LIMIT 1)
 WHERE lrc.request_id = ?
 ORDER BY lrc.id`

func collectUnpayableCreditFacts(ctx context.Context, q evidenceQueryer, requestID string) (map[int64]unpayableCreditFacts, error) {
	rows, err := q.QueryContext(ctx, unpayableCreditFactsSQL, requestID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]unpayableCreditFacts{}
	for rows.Next() {
		var id int64
		var f unpayableCreditFacts
		if err := rows.Scan(&id, &f.mode, &f.qualified, &f.integrityHeld, &f.cardFunded, &f.latestKind, &f.latestAt, &f.latestDueAt, &f.touchedAt); err != nil {
			return nil, err
		}
		out[id] = f
	}
	return out, rows.Err()
}

// unpayableVerdictKey names a credit's attempt as a verdict keys it.
func unpayableVerdictKey(scopeHash string, attemptN int64, providerID string) string {
	return fmt.Sprintf("%s\x00%d\x00%s", scopeHash, attemptN, providerID)
}

func parseRetentionTime(text string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(text))
	return t, err == nil
}

// evaluateUnpayable is the SPEC-022 R-15.13 predicate over one collected
// request. It returns the marker reason of each credit when every credit is
// terminally unpayable and the request's evidence may leave; otherwise the
// skip reason. now is the run's clock, cutoff now minus after_days.
func evaluateUnpayable(b requestEvidenceBundle, facts map[int64]unpayableCreditFacts, firstVerified map[string]int64, cutoff, now time.Time, checkRouteJournal bool) (map[int64]string, string) {
	if len(b.credits) == 0 {
		return nil, retentionSkipNoCredit
	}
	if cutoff.IsZero() {
		return nil, unpayableSkipTooYoung
	}
	verdicts := b.evidence["settlement_receipt_verdicts"]
	// Every verdict of the request is closed: an open or pending verdict is
	// still being worked on.
	closedByAttempt := map[string]int{}
	payableByAttempt := map[string]bool{}
	for _, v := range verdicts {
		closed, _ := v.int64("closed")
		outcome, _ := v.str("settlement_outcome")
		if closed != 1 || outcome == SettlementOutcomePending {
			return nil, retentionSkipVerdictOpen
		}
		if outcome == SettlementOutcomeRelayBlindSettled {
			return nil, retentionSkipRelayBlind
		}
		h, _ := v.str("account_scope_hash")
		a, _ := v.int64("attempt_n")
		p, _ := v.str("provider_id")
		key := unpayableVerdictKey(h, a, p)
		closedByAttempt[key]++
		if outcome == SettlementOutcomeVerified {
			payableByAttempt[key] = true
		}
		id, _ := v.int64("id")
		if first, ok := firstVerified[p]; ok && first == id {
			return nil, retentionSkipFirstVerified
		}
	}
	reasons := make(map[int64]string, len(b.credits))
	newest := time.Time{}
	seen := func(t time.Time) {
		if t.After(newest) {
			newest = t
		}
	}
	for _, c := range b.credits {
		f, ok := facts[c.id]
		if !ok {
			return nil, retentionSkipHotRowNotArchived
		}
		switch {
		case c.settled || c.settlementID != nil:
			return nil, unpayableSkipCreditSettled
		case c.payable || f.qualified:
			return nil, unpayableSkipCreditPayable
		case f.cardFunded:
			return nil, unpayableSkipCardFunded
		case c.tsUTC.IsZero():
			return nil, unpayableSkipTooYoung
		}
		seen(c.tsUTC)
		// The age counts from the credit's last write, so it is measured from
		// when it was quarantined, not only from when it was created.
		touched, okTouched := parseRetentionTime(f.touchedAt)
		if !okTouched {
			return nil, unpayableSkipTooYoung
		}
		seen(touched)
		// An open compute-integrity hold is an open dispute: it can be
		// released, and the credit paid then.
		if f.integrityHeld {
			return nil, unpayableSkipIntegrityHeld
		}
		if c.quarantined {
			switch f.latestKind {
			case "":
				if c.resolutions != 0 {
					return nil, unpayableSkipCorrectionOpen
				}
				reasons[c.id] = unpayableReasonQuarantineUnresolved
			case resolutionKindVoid:
				due, okDue := parseRetentionTime(f.latestDueAt)
				if c.resolutions < 2 && (!okDue || !due.Before(now)) {
					return nil, unpayableSkipCorrectionOpen
				}
				at, okAt := parseRetentionTime(f.latestAt)
				if !okAt {
					return nil, unpayableSkipTooYoung
				}
				seen(at)
				reasons[c.id] = unpayableReasonQuarantineVoided
			default:
				// A force-credit (or any other resolution) may pay it.
				return nil, unpayableSkipForceCredit
			}
			continue
		}
		// Not quarantined and not qualified: only an enforce credit whose
		// attempt has closed verdicts, none of them payable, is terminal. A
		// legacy or observe credit is unpayable only under a compute-integrity
		// hold, which can be released.
		if c.resolutions != 0 {
			return nil, unpayableSkipForceCredit
		}
		if f.mode != RouteSnapshotModeEnforce {
			return nil, unpayableSkipNotEnforce
		}
		key := unpayableVerdictKey(c.scopeHash, c.attemptN, c.providerID)
		if c.scopeHash == "" || closedByAttempt[key] == 0 {
			return nil, unpayableSkipNoClosedVerdict
		}
		if payableByAttempt[key] {
			return nil, unpayableSkipPayableVerdict
		}
		reasons[c.id] = unpayableReasonVerdictsNotPayable
	}
	for _, v := range verdicts {
		closedAt := time.Time{}
		for _, col := range []string{"created_at_utc", "updated_at_utc"} {
			text, _ := v.str(col)
			if strings.TrimSpace(text) == "" {
				continue
			}
			t, ok := parseRetentionTime(text)
			if !ok {
				return nil, unpayableSkipTooYoung
			}
			if t.After(closedAt) {
				closedAt = t
			}
		}
		if closedAt.IsZero() {
			return nil, unpayableSkipTooYoung
		}
		seen(closedAt)
	}
	if !newest.Before(cutoff) {
		return nil, unpayableSkipTooYoung
	}
	if b.poolProvenUnrolled {
		return nil, retentionSkipPoolProvenUnrolled
	}
	for _, srs := range b.evidence["settlement_route_snapshots"] {
		entrypoint, _ := srs.str("paid_entrypoint")
		basis, _ := srs.str("prompt_hash_basis")
		if entrypoint == PaidEntrypointRelayBlindChat || basis == PromptHashBasisRelayBlindEnvelopeV1 {
			return nil, retentionSkipRelayBlind
		}
	}
	// A poisoned outbox or journal row never delivers or materializes, and
	// no money depends on it here; an undelivered or open one is in flight.
	for _, o := range b.evidence["settlement_receipt_audit_outbox"] {
		if o.isNull("drained_at_utc") && o.isNull("poisoned_at_utc") {
			return nil, retentionSkipOutboxUndelivered
		}
	}
	for _, j := range b.outputJournal {
		if j.isNull("materialized_at_utc") && j.isNull("poisoned_at_utc") {
			return nil, retentionSkipOutputJournal
		}
	}
	if checkRouteJournal {
		if ok, reason := evaluateRouteJournalOnly(b); !ok {
			return nil, reason
		}
	}
	return reasons, ""
}

// UnpayableArchiveReport is one run of the never-payable stage.
type UnpayableArchiveReport struct {
	Status           string         `json:"status"`
	CutoffUTC        string         `json:"cutoff_utc,omitempty"`
	FloorDays        int            `json:"floor_days"`
	EligibleRequests int            `json:"eligible_requests"`
	DeletedRequests  int            `json:"deleted_requests"`
	Archives         int            `json:"archives"`
	SkippedRequests  map[string]int `json:"skipped_requests"`
	HoldsCursor      int64          `json:"holds_cursor"`
	WalkCompleted    bool           `json:"walk_completed"`
	// StopReason says why a run that deleted stopped early (disabled,
	// run_budget_spent); Status stays deleted.
	StopReason string `json:"stop_reason,omitempty"`
	// PendingArchiveID is a never-payable archive left exported or
	// offhost_verified (by the kill switch or an off-host failure). Finality
	// retention (R-15.12) waits behind its rows until the stage finishes it.
	PendingArchiveID int64  `json:"pending_archive_id,omitempty"`
	ArchiveSHA256    string `json:"archive_sha256,omitempty"`
	// EligibleCredits counts the credits of eligible requests by marker
	// reason (preview only).
	EligibleCredits map[string]int `json:"eligible_credits,omitempty"`
	Error           string         `json:"error,omitempty"`
}

// UnpayableArchiveStatusDryRun is a read-only preview.
const UnpayableArchiveStatusDryRun = "dry_run"

// unpayablePreviewBudget bounds one preview served inline, and
// unpayablePreviewMaxHolds the holds rows it reads.
const (
	unpayablePreviewBudget   = 60 * time.Second
	unpayablePreviewMaxHolds = 20000
)

// PreviewUnpayableArchive is the read-only preview of the never-payable
// stage (SPEC-022 R-15.13): it walks the holds table from credit id after,
// at most maxHolds rows or unpayablePreviewBudget, and evaluates each request
// with the stage's predicate at the configured after_days, whether or not
// the stage is enabled. It writes nothing. HoldsCursor is where to resume.
func (s *Store) PreviewUnpayableArchive(ctx context.Context, opts EvidenceRetentionOptions, after int64, maxHolds int) (UnpayableArchiveReport, error) {
	rep := UnpayableArchiveReport{Status: UnpayableArchiveStatusDryRun, SkippedRequests: map[string]int{}, EligibleCredits: map[string]int{}, HoldsCursor: after,
		FloorDays: int((opts.terminalHoldFloor() + 24*time.Hour - 1) / (24 * time.Hour))}
	if !opts.terminalHoldAboveFloor() {
		rep.Status = UnpayableArchiveStatusRefusedFloor
		return rep, nil
	}
	now := s.nowUTC()
	cutoff := now.Add(-opts.TerminalHolds.After).UTC()
	rep.CutoffUTC = sqliteTimeText(cutoff)
	deadline := now.Add(unpayablePreviewBudget)
	first := &providerFirstVerifiedVerdicts{q: s.reader(), cache: map[string]int64{}}
	seen := 0
	for seen < maxHolds {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		if !s.nowUTC().Before(deadline) {
			return rep, nil
		}
		holds, err := queryUnpayableHolds(ctx, s.reader(), rep.HoldsCursor, min(evidenceRetentionScanChunk, maxHolds-seen))
		if err != nil {
			return rep, err
		}
		for _, h := range holds {
			// The budget is checked per hold, so a preview returns its
			// partial report and cursor well inside the request timeout.
			if !s.nowUTC().Before(deadline) {
				return rep, nil
			}
			b, facts, reason, err := s.collectUnpayableCandidate(ctx, s.reader(), h.requestID)
			if err != nil {
				return rep, err
			}
			var reasons map[int64]string
			if reason == "" {
				firstVerified, err := first.forBundle(ctx, b)
				if err != nil {
					return rep, err
				}
				reasons, reason = evaluateUnpayable(b, facts, firstVerified, cutoff, now, true)
			}
			rep.HoldsCursor = h.creditID
			seen++
			if reason != "" {
				rep.SkippedRequests[reason]++
				continue
			}
			rep.EligibleRequests++
			for _, r := range reasons {
				rep.EligibleCredits[r]++
			}
		}
		if len(holds) == 0 || (len(holds) < evidenceRetentionScanChunk && seen < maxHolds) {
			rep.WalkCompleted = true
			return rep, nil
		}
	}
	return rep, nil
}

// fillUnpayablePending records a never-payable archive still pending, if
// any (best effort: the report only).
func (s *Store) fillUnpayablePending(ctx context.Context, rep *UnpayableArchiveReport) {
	if archive, err := s.pendingEvidenceArchiveOfKind(ctx, evidenceArchiveKindUnpayable); err == nil && archive != nil {
		rep.PendingArchiveID = archive.id
	}
}

// unpayableArchiveOffReport is the stage's report when it is off: it
// names a never-payable archive the kill switch left pending.
func (s *Store) unpayableArchiveOffReport(ctx context.Context, opts EvidenceRetentionOptions) *UnpayableArchiveReport {
	rep := UnpayableArchiveReport{Status: UnpayableArchiveStatusOff, SkippedRequests: map[string]int{}, FloorDays: int((opts.terminalHoldFloor() + 24*time.Hour - 1) / (24 * time.Hour))}
	s.fillUnpayablePending(ctx, &rep)
	if rep.PendingArchiveID == 0 {
		return nil
	}
	return &rep
}

func loadUnpayableHoldsCursor(ctx context.Context, q evidenceQueryer) (int64, error) {
	var cursor int64
	err := q.QueryRowContext(ctx, `SELECT COALESCE((SELECT unpayable_holds_cursor FROM settlement_evidence_retention_state WHERE id = 1), 0)`).Scan(&cursor)
	return cursor, err
}

func (s *Store) saveUnpayableHoldsCursor(ctx context.Context, cursor int64) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO settlement_evidence_retention_state (id, updated_at_utc, unpayable_holds_cursor) VALUES (1, ?1, ?2)
ON CONFLICT(id) DO UPDATE SET unpayable_holds_cursor = excluded.unpayable_holds_cursor, updated_at_utc = excluded.updated_at_utc`,
		sqliteTimeText(s.nowUTC()), cursor)
	return err
}

// unpayableHoldsWalkSQL reads the next never-payable candidates from the
// holds table by credit id.
const unpayableHoldsWalkSQL = `
SELECT request_id, credit_id, reason FROM settlement_evidence_retention_holds
 WHERE credit_id > ? AND reason IN ('credit_quarantined', 'credit_not_payable')
 ORDER BY credit_id
 LIMIT ?`

// runUnpayableArchiveStage is the SPEC-022 R-15.13 stage of a retention
// run: after the main lap, under the same lock, pacer, budget and disk floor.
// It resumes a pending never-payable archive, or walks the holds table from
// its persisted cursor, writes the terminally unpayable requests to a new
// archive, verifies it, confirms the off-host copy, and deletes in paced
// batches, until the walk ends (once per run), a refusal, or the budget.
func (s *Store) runUnpayableArchiveStage(ctx context.Context, opts EvidenceRetentionOptions, deadline time.Time) (UnpayableArchiveReport, error) {
	rep := UnpayableArchiveReport{Status: UnpayableArchiveStatusOff, SkippedRequests: map[string]int{}, FloorDays: int((opts.terminalHoldFloor() + 24*time.Hour - 1) / (24 * time.Hour))}
	if !opts.TerminalHolds.UnpayableEnabled {
		return rep, nil
	}
	if !opts.terminalHoldAboveFloor() {
		rep.Status = UnpayableArchiveStatusRefusedFloor
		s.fillUnpayablePending(ctx, &rep)
		return rep, nil
	}
	rep.Status = UnpayableArchiveStatusNothingEligible
	mayRun := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.terminalHoldCutoff(opts, true, s.nowUTC()).IsZero() {
			return errUnpayableArchiveDisabled
		}
		if !s.nowUTC().Before(deadline) {
			return errEvidenceRetentionBudgetSpent
		}
		return nil
	}
	stop := func(err error) (UnpayableArchiveReport, error) {
		var status string
		switch {
		case errors.Is(err, errUnpayableArchiveDisabled):
			status = UnpayableArchiveStatusDisabled
		case errors.Is(err, errEvidenceRetentionBudgetSpent):
			status = UnpayableArchiveStatusBudget
		default:
			rep.Error = err.Error()
			s.fillUnpayablePending(ctx, &rep)
			return rep, err
		}
		// A run that deleted reports deleted, with why it stopped.
		if rep.Archives > 0 || rep.DeletedRequests > 0 {
			rep.Status, rep.StopReason = UnpayableArchiveStatusDeleted, status
		} else {
			rep.Status = status
		}
		s.fillUnpayablePending(ctx, &rep)
		return rep, nil
	}
	walked := false
	for {
		if err := mayRun(); err != nil {
			return stop(err)
		}
		archive, err := s.pendingEvidenceArchiveOfKind(ctx, evidenceArchiveKindUnpayable)
		if err != nil {
			return stop(err)
		}
		if archive == nil {
			if walked {
				break
			}
			free, total, err := archiveFilesystemSpaceFunc(opts.ArchiveDir)
			if err != nil {
				return stop(err)
			}
			if reason := archiveDiskBelowFloor(free, total, opts); reason != "" {
				rep.Status, rep.Error = UnpayableArchiveStatusDiskLow, reason
				return rep, nil
			}
			var written bool
			archive, written, walked, err = s.exportUnpayableArchive(ctx, opts, deadline, &rep)
			if errors.Is(err, errEvidenceArchiveDiskLow) {
				rep.Status, rep.Error = UnpayableArchiveStatusDiskLow, err.Error()
				return rep, nil
			}
			if err != nil {
				return stop(err)
			}
			if !written {
				if !walked {
					// The budget ran out mid-walk.
					return stop(errEvidenceRetentionBudgetSpent)
				}
				break
			}
		} else {
			rep.EligibleRequests += archive.manifest.RequestCount
		}
		rep.ArchiveSHA256 = archive.manifest.SHA256
		verified, err := verifyEvidenceArchive(filepath.Join(opts.ArchiveDir, archive.fileName), archive.manifest)
		if err != nil {
			rep.Status = UnpayableArchiveStatusInvalid
			// Nothing of it was deleted unless its markers say so; the markers
			// keep such requests out of every later selection.
			return rep, errors.Join(err, s.failEvidenceArchive(ctx, archive, err))
		}
		if err := mayRun(); err != nil {
			return stop(err)
		}
		if archive.status != evidenceArchiveStatusOffhostVerified && opts.OffhostVerifier != nil {
			if verr := opts.OffhostVerifier(ctx, verified.Path, verified.Manifest.SHA256); verr != nil {
				rep.Status, rep.Error = UnpayableArchiveStatusOffhostUnverified, verr.Error()
				_ = s.updateEvidenceArchiveStatus(ctx, archive.id, evidenceArchiveStatusExported, verr.Error(), 0)
				rep.PendingArchiveID = archive.id
				return rep, nil
			}
			if err := s.updateEvidenceArchiveStatus(ctx, archive.id, evidenceArchiveStatusOffhostVerified, "", 0); err != nil {
				return stop(err)
			}
		}
		scratch := newEvidenceRetentionReport(false, s.nowUTC())
		deleted, err := s.deleteArchivedEvidenceOfKind(ctx, opts, evidenceArchiveKindUnpayable, archive.id, verified, deadline, &scratch)
		rep.DeletedRequests += deleted
		for reason, n := range scratch.SkippedRequests {
			rep.SkippedRequests[reason] += n
		}
		if err != nil {
			if errors.Is(err, ErrEvidenceArchiveInvalid) {
				rep.Status = UnpayableArchiveStatusInvalid
				return rep, errors.Join(err, s.failEvidenceArchive(ctx, archive, err))
			}
			return stop(err)
		}
		if err := s.updateEvidenceArchiveStatus(ctx, archive.id, evidenceArchiveStatusDeleted, "", 0); err != nil {
			return stop(err)
		}
		rep.Archives++
		rep.Status = UnpayableArchiveStatusDeleted
	}
	if rep.Archives > 0 || rep.DeletedRequests > 0 {
		rep.Status = UnpayableArchiveStatusDeleted
	}
	return rep, nil
}

// exportUnpayableArchive walks the holds table from the persisted cursor and
// writes each terminally unpayable request to a new archive, up to
// MaxRequestsPerArchive. It returns the recorded archive (written false when
// the walk selected nothing) and whether the walk reached the table's end,
// in which case the cursor starts again from 0 next run.
func (s *Store) exportUnpayableArchive(ctx context.Context, opts EvidenceRetentionOptions, deadline time.Time, rep *UnpayableArchiveReport) (*evidenceArchiveRecord, bool, bool, error) {
	now := s.nowUTC()
	cutoff := s.terminalHoldCutoff(opts, true, now)
	if cutoff.IsZero() {
		return nil, false, false, errUnpayableArchiveDisabled
	}
	rep.CutoffUTC = sqliteTimeText(cutoff)
	cursor, err := loadUnpayableHoldsCursor(ctx, s.reader())
	if err != nil {
		return nil, false, false, err
	}
	first := &providerFirstVerifiedVerdicts{q: s.reader(), cache: map[string]int64{}}
	var w *evidenceArchiveWriter
	spaceGuard := func() error {
		free, total, err := archiveFilesystemSpaceFunc(opts.ArchiveDir)
		if err != nil {
			return err
		}
		if reason := archiveDiskBelowFloor(free, total, opts); reason != "" {
			return fmt.Errorf("%w: %s", errEvidenceArchiveDiskLow, reason)
		}
		return nil
	}
	selected, walkEnd := 0, false
	walk := func() error {
		for selected < opts.MaxRequestsPerArchive {
			if err := ctx.Err(); err != nil {
				return err
			}
			if !s.nowUTC().Before(deadline) {
				return nil
			}
			holds, err := queryUnpayableHolds(ctx, s.reader(), cursor, evidenceRetentionScanChunk)
			if err != nil {
				return err
			}
			for _, h := range holds {
				if selected >= opts.MaxRequestsPerArchive {
					return nil
				}
				b, facts, reason, err := s.collectUnpayableCandidate(ctx, s.reader(), h.requestID)
				if err != nil {
					return err
				}
				if reason == "" {
					firstVerified, err := first.forBundle(ctx, b)
					if err != nil {
						return err
					}
					_, reason = evaluateUnpayable(b, facts, firstVerified, cutoff, now, true)
				}
				cursor = h.creditID
				if reason != "" {
					rep.SkippedRequests[reason]++
					continue
				}
				if w == nil {
					created, err := newEvidenceArchiveWriterWithPrefix(opts.ArchiveDir, unpayableArchiveNamePrefix, now, sqliteTimeText(cutoff))
					if err != nil {
						return err
					}
					created.setSpaceGuard(evidenceArchiveSpaceCheckBytes, spaceGuard)
					w = created
				}
				if err := w.writeRequest(b); err != nil {
					return err
				}
				selected++
			}
			if len(holds) < evidenceRetentionScanChunk {
				walkEnd = true
				return nil
			}
		}
		return nil
	}
	if err := walk(); err != nil {
		w.abort()
		return nil, false, false, err
	}
	if walkEnd {
		cursor = 0
		rep.WalkCompleted = true
	}
	// The cursor the next run starts from.
	rep.HoldsCursor = cursor
	if selected == 0 {
		w.abort()
		return nil, false, walkEnd, s.saveUnpayableHoldsCursor(ctx, cursor)
	}
	rep.EligibleRequests += selected
	// The archive is recorded before the cursor moves past its requests: a
	// failure here leaves the cursor where it was, so the next run
	// re-selects them.
	archive, err := s.recordEvidenceArchiveOfKind(ctx, w, 0, evidenceArchiveKindUnpayable)
	if err != nil {
		return nil, false, false, err
	}
	if err := s.saveUnpayableHoldsCursor(ctx, cursor); err != nil {
		return nil, false, false, err
	}
	return archive, true, walkEnd, nil
}

func queryUnpayableHolds(ctx context.Context, q evidenceQueryer, after int64, limit int) ([]retentionHold, error) {
	rows, err := q.QueryContext(ctx, unpayableHoldsWalkSQL, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []retentionHold
	for rows.Next() {
		var h retentionHold
		if err := rows.Scan(&h.requestID, &h.creditID, &h.reason); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// collectUnpayableCandidate reads one request through q. A non-empty reason
// means it is not a candidate (archived already, or no credit).
func (s *Store) collectUnpayableCandidate(ctx context.Context, q evidenceQueryer, requestID string) (requestEvidenceBundle, map[int64]unpayableCreditFacts, string, error) {
	b, err := collectRequestEvidence(ctx, q, requestID)
	if err != nil {
		return b, nil, "", err
	}
	if len(b.credits) == 0 {
		return b, nil, retentionSkipNoCredit, nil
	}
	if archived, err := s.anyCreditArchived(ctx, q, b); err != nil {
		return b, nil, "", err
	} else if archived {
		return b, nil, retentionSkipAlreadyArchived, nil
	}
	if err := collectRouteJournal(ctx, s.routeSnapshotJournalDB.Load(), &b); err != nil {
		return b, nil, "", err
	}
	facts, err := collectUnpayableCreditFacts(ctx, q, requestID)
	if err != nil {
		return b, nil, "", err
	}
	return b, facts, "", nil
}

// requestMarkedByArchive reports whether every ledger credit of the request
// is the archived set and was marked by this never-payable archive.
func (s *Store) requestMarkedByArchive(ctx context.Context, archiveID int64, req archivedRequest) (bool, error) {
	if len(req.CreditIDs) == 0 {
		return false, nil
	}
	var hot, marked int
	err := s.reader().QueryRowContext(ctx, `
SELECT (SELECT COUNT(*) FROM ledger_request_credits WHERE request_id = ?),
       (SELECT COUNT(*) FROM settlement_evidence_archived_unpayable_credits WHERE request_id = ? AND archive_id = ?)`,
		req.RequestID, req.RequestID, archiveID).Scan(&hot, &marked)
	if err != nil {
		return false, err
	}
	return hot == len(req.CreditIDs) && marked == len(req.CreditIDs), nil
}

// creditMarkers counts the request's credits with a never-payable marker
// and reports whether archiveID wrote every one of them.
func creditMarkers(ctx context.Context, q evidenceQueryer, b requestEvidenceBundle, archiveID int64) (int, bool, error) {
	if len(b.credits) == 0 {
		return 0, false, nil
	}
	ids := make([]int64, len(b.credits))
	for i, c := range b.credits {
		ids[i] = c.id
	}
	ph, args := int64Placeholders(ids)
	rows, err := q.QueryContext(ctx, `SELECT archive_id FROM settlement_evidence_archived_unpayable_credits WHERE request_credit_id IN (`+ph+`)`, args...)
	if err != nil {
		return 0, false, err
	}
	defer rows.Close()
	n, all := 0, true
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return 0, false, err
		}
		n++
		all = all && id == archiveID
	}
	return n, all && n > 0, rows.Err()
}

// deleteUnpayableBatch is deleteArchivedBatch for a never-payable archive:
// the same transaction shape, with the R-15.13 predicate re-checked for
// every request, a marker per credit instead of a tombstone, the finality
// of every scope that closed frozen, and contract 24 recorded.
func (s *Store) deleteUnpayableBatch(ctx context.Context, pacer *retentionPacer, opts EvidenceRetentionOptions, archiveID int64, batch []archivedRequest, journalOK map[string]bool, finalities map[string][]frozenFinality, report *EvidenceRetentionReport) (int, []archivedRequest, []archivedRequest, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return 0, nil, nil, err
	}
	defer conn.Close()
	hold := pacer.begin()
	handled := 0
	defer func() { hold.end(handled) }()
	if err := sqliteutil.BeginImmediate(ctx, conn); err != nil {
		return 0, nil, nil, err
	}
	committed := false
	defer func() {
		if !committed {
			sqliteutil.Rollback(conn)
		}
	}()
	now := s.nowUTC()
	cutoff := s.terminalHoldCutoff(opts, true, now)
	if cutoff.IsZero() {
		return 0, nil, nil, errUnpayableArchiveDisabled
	}
	stamp := sqliteTimeText(now)
	first := &providerFirstVerifiedVerdicts{q: conn, cache: map[string]int64{}}
	var done, cleanup []archivedRequest
	tableDeleted := map[string]int64{}
	floorRecorded := false
	for _, req := range batch {
		if hold.spent(handled) {
			break
		}
		handled++
		b, err := collectRequestEvidence(ctx, conn, req.RequestID)
		if err != nil {
			return 0, nil, nil, err
		}
		markers, byThisArchive, err := creditMarkers(ctx, conn, b, archiveID)
		if err != nil {
			return 0, nil, nil, err
		}
		if markers > 0 {
			if byThisArchive && markers == len(b.credits) && sameCredits(b, req) {
				cleanup = append(cleanup, req)
			} else {
				report.SkippedRequests[retentionSkipAlreadyArchived]++
			}
			continue
		}
		if tombstones, _, err := creditTombstones(ctx, conn, b, archiveID); err != nil {
			return 0, nil, nil, err
		} else if tombstones > 0 {
			report.SkippedRequests[retentionSkipAlreadyArchived]++
			continue
		}
		if !journalOK[req.RequestID] {
			report.SkippedRequests[retentionSkipRouteJournal]++
			continue
		}
		// The request must still be held for a never-payable reason: a hold
		// that moved to another reason, or cleared, is the main lap's.
		var holdReason string
		if err := conn.QueryRowContext(ctx, `SELECT COALESCE((SELECT reason FROM settlement_evidence_retention_holds WHERE request_id = ?), '')`, req.RequestID).Scan(&holdReason); err != nil {
			return 0, nil, nil, err
		}
		if holdReason != retentionSkipQuarantined && holdReason != retentionSkipNotPayable {
			report.SkippedRequests[unpayableSkipHoldReasonChange]++
			continue
		}
		facts, err := collectUnpayableCreditFacts(ctx, conn, req.RequestID)
		if err != nil {
			return 0, nil, nil, err
		}
		firstVerified, err := first.forBundle(ctx, b)
		if err != nil {
			return 0, nil, nil, err
		}
		reasons, reason := evaluateUnpayable(b, facts, firstVerified, cutoff, now, false)
		if reason != "" {
			report.SkippedRequests[reason]++
			continue
		}
		if !sameCredits(b, req) {
			report.SkippedRequests[retentionSkipHotRowNotArchived]++
			continue
		}
		if r := hotRowsMatchArchive(b, req); r != "" {
			report.SkippedRequests[r]++
			continue
		}
		if !floorRecorded {
			// SPEC-022 R-15.13: a contract-23 binary does not refuse a
			// force-credit for a marked credit in its handler.
			if err := recordBillingCompatFloorExec(ctx, conn, billingCompatContractUnpayableArchive); err != nil {
				return 0, nil, nil, err
			}
			floorRecorded = true
		}
		for _, f := range finalities[req.RequestID] {
			if _, err := conn.ExecContext(ctx, `
INSERT INTO settlement_evidence_archived_finality (account_scope_hash, request_id, archive_id, finality_json, archived_at_utc)
VALUES (?, ?, ?, ?, ?)`, f.scopeHash, req.RequestID, archiveID, f.json, stamp); err != nil {
				return 0, nil, nil, err
			}
		}
		for _, c := range b.credits {
			if _, err := conn.ExecContext(ctx, `
INSERT INTO settlement_evidence_archived_unpayable_credits (request_credit_id, request_id, archive_id, reason, archived_at_utc)
VALUES (?, ?, ?, ?, ?)`, c.id, req.RequestID, archiveID, reasons[c.id], stamp); err != nil {
				return 0, nil, nil, err
			}
		}
		for _, table := range evidenceRetentionTables {
			for _, row := range b.evidence[table] {
				id, _ := row.int64("id")
				res, err := conn.ExecContext(ctx, `DELETE FROM `+table+` WHERE id = ?`, id)
				if err != nil {
					return 0, nil, nil, fmt.Errorf("delete %s id=%d: %w", table, id, err)
				}
				n, _ := res.RowsAffected()
				tableDeleted[table] += n
				if table == "settlement_receipt_verdicts" && n == 1 {
					providerID, _ := row.str("provider_id")
					outcome, _ := row.str("settlement_outcome")
					result, _ := row.str("receipt_result")
					if _, err := conn.ExecContext(ctx, `
INSERT INTO settlement_evidence_archived_verdict_counts (provider_id, settlement_outcome, receipt_result, verdict_count)
VALUES (?, ?, ?, 1)
ON CONFLICT(provider_id, settlement_outcome, receipt_result) DO UPDATE SET verdict_count = verdict_count + 1`,
						providerID, outcome, result); err != nil {
						return 0, nil, nil, err
					}
				}
			}
		}
		if err := deleteRetentionHold(ctx, conn, req.RequestID); err != nil {
			return 0, nil, nil, err
		}
		done = append(done, req)
		cleanup = append(cleanup, req)
	}
	if len(done) > 0 {
		if _, err := conn.ExecContext(ctx, `
UPDATE settlement_evidence_archives SET deleted_requests = deleted_requests + ? WHERE id = ?`, len(done), archiveID); err != nil {
			return 0, nil, nil, err
		}
	}
	if err := sqliteutil.Commit(ctx, conn); err != nil {
		return 0, nil, nil, err
	}
	committed = true
	for table, n := range tableDeleted {
		st := report.Tables[table]
		st.DeletedRows += n
		report.Tables[table] = st
	}
	return handled, done, cleanup, nil
}
