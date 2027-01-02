package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

// Non-renewal after repeated nonstop use (SPEC-005 §2.1l items 11 to 14). A Pass
// that runs nonstop again after the customer was warned is not renewed and
// cannot be bought again until staff undo it. The decision is an operator lock
// without a person behind it: pass_nonstop_non_renewals says which locks those
// are, and they never match other accounts.

// PlanNonRenewalReasonNonstop is the reason in the non-renewal notice.
const PlanNonRenewalReasonNonstop = "nonstop_use"

// What a second detection means for the renewal.
const (
	PassNonstopRenewalStopped    = "stopped"
	PassNonstopRenewalDryRun     = "would_stop"
	PassNonstopRenewalNotWarned  = "not_warned"  // no warning was sent before this use began
	PassNonstopRenewalNotCovered = "not_covered" // the Terms do not cover this use yet
	PassNonstopRenewalRefused    = "refused"     // staff refused the Pass already

	passNonstopNonRenewalNote = "automatic: nonstop use again after a warning"
	passNonstopUseDays        = 14
	passNonstopMaxCases       = 200
)

var (
	// ErrPassNonRenewalNotFound: the nonstop rule stopped no renewal of the account.
	ErrPassNonRenewalNotFound = errors.New("pass: no non-renewal by the nonstop rule")
	errPassWarningUnknown     = errors.New("pass nonstop: unknown slowdown")
)

// pass_nonstop_warnings holds the slowdowns whose email the gateway sent.
// pass_nonstop_non_renewals holds one row per second detection that stopped the
// renewal (lock_id > 0), or would have in dry_run (lock_id = 0).
const passNonstopNonRenewalSchema = `
CREATE TABLE IF NOT EXISTS pass_nonstop_warnings (
    event_id INTEGER PRIMARY KEY,
    sent_at_ms INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS pass_nonstop_non_renewals (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL CHECK(account_id <> ''),
    stripe_subscription_id TEXT NOT NULL,
    tier TEXT NOT NULL,
    event_id INTEGER NOT NULL UNIQUE,
    lock_id INTEGER NOT NULL DEFAULT 0 CHECK(lock_id >= 0),
    warned_at_ms INTEGER NOT NULL,
    use_from_ms INTEGER NOT NULL,
    renewal_was_on INTEGER NOT NULL CHECK(renewal_was_on IN (0,1)),
    decided_at_ms INTEGER NOT NULL,
    undone_at_ms INTEGER NOT NULL DEFAULT 0,
    undo_note TEXT NOT NULL DEFAULT '',
    renewal_restored_at_ms INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_pass_nonstop_non_renewals_account ON pass_nonstop_non_renewals(account_id, id);
CREATE UNIQUE INDEX IF NOT EXISTS idx_pass_nonstop_non_renewals_lock ON pass_nonstop_non_renewals(lock_id) WHERE lock_id > 0;
CREATE TRIGGER IF NOT EXISTS pass_nonstop_non_renewals_no_delete
BEFORE DELETE ON pass_nonstop_non_renewals BEGIN SELECT RAISE(ABORT, 'pass_nonstop_non_renewals is append-only'); END;
`

// passWarningsFromSQL is the pace event of the account up to which a sent warning
// does not count any more: a slowdown that an undo covers, or a pace that staff
// cleared.
func passWarningsFromSQL(account string) string {
	return `MAX((` + passNonstopUndoneSQL + account + `),
    COALESCE((SELECT MAX(c.id) FROM pass_pace_events c WHERE c.account_id = ` + account + ` AND c.source = 'operator' AND c.to_pace = 'none'), 0))`
}

const (
	// passNonstopUndoneSQL ends with the account: the newest slowdown that an undo
	// covers. It and everything before it is no first time any more.
	passNonstopUndoneSQL = `SELECT COALESCE(MAX(u.event_id), 0) FROM pass_nonstop_non_renewals u WHERE u.undone_at_ms > 0 AND u.account_id = `
	// nonstopLockSQL ends with the id of a lock: the nonstop rule decided it.
	nonstopLockSQL = `EXISTS (SELECT 1 FROM pass_nonstop_non_renewals nn WHERE nn.lock_id > 0 AND nn.lock_id = `
	// passPeriodBookedSQL: a payment for the period that began at ?2 is on record.
	// Stripe's clock can be a few seconds behind ours.
	passPeriodBookedSQL = `
SELECT EXISTS(SELECT 1 FROM pass_subscription_invoices WHERE stripe_subscription_id = ?1 AND granted = 1
   AND CAST(strftime('%s', created_at_utc) AS INTEGER) * 1000 >= ?2 - 10000)`
	// passNonstopStoppedSQL: the rule decided not to renew the Pass, and that or a
	// refusal by staff that replaced it still holds.
	passNonstopStoppedSQL = `
SELECT EXISTS(SELECT 1 FROM pass_nonstop_non_renewals n
 WHERE n.account_id = ?1 AND n.stripe_subscription_id = ?2 AND n.lock_id > 0 AND n.undone_at_ms = 0
   AND EXISTS (SELECT 1 FROM plan_renewal_locks l INDEXED BY idx_plan_renewal_locks_operator
        WHERE l.account_id = ?1 AND l.plan = 'pass' AND l.source = 'operator' AND l.released_at_utc = '' AND ` + lockCountsSQL + `))`
)

// passNonstopWarnedSQL is the newest slowdown by the rule inside the window whose
// email was sent before the nonstop use began.
var passNonstopWarnedSQL = `
SELECT w.sent_at_ms FROM pass_pace_events e JOIN pass_nonstop_warnings w ON w.event_id = e.id
 WHERE e.account_id = ?1 AND e.source = 'nonstop' AND +e.created_at_ms > ?2 AND e.to_pace = 'soft' AND w.sent_at_ms < ?3 AND e.id > ` + passWarningsFromSQL("?1") + `
 ORDER BY e.id DESC LIMIT 1`

// decidePassNonRenewalTx decides, in the transaction that slows sub for the
// second time, whether the Pass is still renewed. Stripe is not called here: the
// coordinator's pass of unfinished plan stops turns the renewal off, and the
// customer is emailed once that is confirmed.
func decidePassNonRenewalTx(ctx context.Context, conn *sql.Conn, n config.PassNonstopConfig, sub PassSubscriptionRow, day int64, now time.Time) (string, error) {
	if !n.NonRenewal.On() {
		return "", nil
	}
	nowMs := now.UnixMilli()
	useFrom := day - int64(n.ConsecutiveDays-1)*passDayMs
	if !n.NonRenewal.CoversUse(time.UnixMilli(sub.FirstPeriodStartMs), time.UnixMilli(useFrom)) {
		return PassNonstopRenewalNotCovered, nil
	}
	var warnedMs int64
	err := conn.QueryRowContext(ctx, passNonstopWarnedSQL, sub.AccountID, nowMs-int64(n.RepeatWindowDays)*passDayMs, useFrom).Scan(&warnedMs)
	if unlimNoRows(err) {
		return PassNonstopRenewalNotWarned, nil
	}
	if err != nil {
		return "", fmt.Errorf("pass nonstop: warning: %w", err)
	}
	err = planRenewalAllowedQ(ctx, conn, sub.AccountID, RenewalLockPlanPass, sub.StripeSubscriptionID)
	if _, _, refused := PlanRefusal(err); refused {
		return PassNonstopRenewalRefused, nil
	}
	if err != nil {
		return "", err
	}
	var eventID, lockID int64
	if err := conn.QueryRowContext(ctx, `SELECT MAX(id) FROM pass_pace_events WHERE account_id = ?`, sub.AccountID).Scan(&eventID); err != nil {
		return "", fmt.Errorf("pass nonstop: slowdown: %w", err)
	}
	result := PassNonstopRenewalDryRun
	if n.NonRenewal.Mode == config.PassNonstopEnforce {
		result = PassNonstopRenewalStopped
		if err := conn.QueryRowContext(ctx, insertRenewalLockSQL+` RETURNING id`, sub.AccountID, RenewalLockPlanPass, RenewalLockSourceOperator, RenewalLockModePeriodEnd,
			sub.StripeSubscriptionID, passNonstopNonRenewalNote, now.Format(time.RFC3339Nano)).Scan(&lockID); err != nil {
			return "", fmt.Errorf("pass nonstop: lock renewal: %w", err)
		}
	}
	if _, err := conn.ExecContext(ctx, `
INSERT INTO pass_nonstop_non_renewals (account_id, stripe_subscription_id, tier, event_id, lock_id, warned_at_ms, use_from_ms, renewal_was_on, decided_at_ms)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sub.AccountID, sub.StripeSubscriptionID, sub.Tier, eventID, lockID, warnedMs, useFrom, !sub.CancelAtPeriodEnd, nowMs); err != nil {
		return "", fmt.Errorf("pass nonstop: record non-renewal: %w", err)
	}
	return result, nil
}

// RecordPassNonstopWarning notes that the gateway sent the email about the
// slowdown eventID. Only the first report counts.
func (s *Store) RecordPassNonstopWarning(ctx context.Context, eventID int64, now time.Time) error {
	if eventID <= 0 {
		return ErrPlanInvalidInput
	}
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		known, err := hasRow(ctx, conn, "pass nonstop slowdown", `SELECT EXISTS(SELECT 1 FROM pass_pace_events WHERE id = ? AND source = 'nonstop' AND to_pace = 'soft')`, eventID)
		if err != nil {
			return err
		}
		if !known {
			return fmt.Errorf("%w: %w", ErrPlanInvalidInput, errPassWarningUnknown)
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO pass_nonstop_warnings (event_id, sent_at_ms) VALUES (?, ?) ON CONFLICT DO NOTHING`, eventID, utcNow(now).UnixMilli()); err != nil {
			return fmt.Errorf("pass nonstop: record warning: %w", err)
		}
		return nil
	})
}

// PassNonstopNonRenewal is one case for staff.
type PassNonstopNonRenewal struct {
	ID                   int64  `json:"id"`
	AccountID            string `json:"account_id"`
	StripeSubscriptionID string `json:"stripe_subscription_id"`
	Tier                 string `json:"tier"`
	DryRun               bool   `json:"dry_run"` // nothing was changed
	WarnedAtUTC          string `json:"warned_at_utc"`
	UseFromUTC           string `json:"use_from_utc"` // first day of the use that decided it
	DecidedAtUTC         string `json:"decided_at_utc"`
	RenewalWasOn         bool   `json:"renewal_was_on"`
	// Active is true while the decision holds.
	Active       bool   `json:"active"`
	RenewalOff   bool   `json:"renewal_off"` // confirmed by Stripe
	PeriodEndUTC string `json:"period_end_utc,omitempty"`
	PassStatus   string `json:"pass_status"`
	Pace         string `json:"pace"`
	UndoneAtUTC  string `json:"undone_at_utc,omitempty"`
	UndoNote     string `json:"undo_note,omitempty"`
	// RestorePending: undone, but renewal is not turned back on in Stripe yet.
	RestorePending bool `json:"restore_pending"`
}

const passNonstopCasesSQL = `
SELECT n.id, n.account_id, n.stripe_subscription_id, n.tier, n.lock_id = 0, n.warned_at_ms, n.use_from_ms, n.decided_at_ms, n.renewal_was_on,
       COALESCE(l.released_at_utc = '', 0), COALESCE(p.cancel_at_period_end, 0), COALESCE(p.current_period_end_ms, 0), COALESCE(p.status, ''), COALESCE(p.abuse_pace_tier, ''),
       n.undone_at_ms, n.undo_note, n.undone_at_ms > 0 AND n.renewal_was_on = 1 AND n.renewal_restored_at_ms = 0 AND COALESCE(p.status = 'active' AND p.cancel_at_period_end = 1, 0)
  FROM pass_nonstop_non_renewals n
  LEFT JOIN plan_renewal_locks l ON l.id = n.lock_id
  LEFT JOIN pass_subscriptions p ON p.stripe_subscription_id = n.stripe_subscription_id`

// PassNonstopNonRenewals lists the newest cases, of one account when accountID
// is not empty.
func (s *Store) PassNonstopNonRenewals(ctx context.Context, accountID string) ([]PassNonstopNonRenewal, error) {
	query, args := passNonstopCasesSQL, []any{}
	if accountID = strings.TrimSpace(accountID); accountID != "" {
		query, args = query+` WHERE n.account_id = ?`, append(args, accountID)
	}
	rows, err := s.db.QueryContext(ctx, query+` ORDER BY n.id DESC LIMIT ?`, append(args, passNonstopMaxCases)...)
	if err != nil {
		return nil, fmt.Errorf("pass nonstop: list non-renewals: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []PassNonstopNonRenewal{}
	for rows.Next() {
		var c PassNonstopNonRenewal
		var warned, useFrom, decided, periodEnd, undone int64
		if err := rows.Scan(&c.ID, &c.AccountID, &c.StripeSubscriptionID, &c.Tier, &c.DryRun, &warned, &useFrom, &decided, &c.RenewalWasOn,
			&c.Active, &c.RenewalOff, &periodEnd, &c.PassStatus, &c.Pace, &undone, &c.UndoNote, &c.RestorePending); err != nil {
			return nil, fmt.Errorf("pass nonstop: scan non-renewal: %w", err)
		}
		c.WarnedAtUTC, c.UseFromUTC, c.DecidedAtUTC = lockTimeUTC(warned), lockTimeUTC(useFrom), lockTimeUTC(decided)
		c.PeriodEndUTC, c.UndoneAtUTC = lockTimeUTC(periodEnd), lockTimeUTC(undone)
		out = append(out, c)
	}
	return out, rows.Err()
}

// PassNonRenewalMode is the mode in force for second detections.
func (s *Store) PassNonRenewalMode() string {
	cfg := s.PassPlanConfig()
	n := cfg.AbusePacing.Nonstop.NonRenewal
	if !n.On() || passNonstopMode(cfg) != config.PassNonstopEnforce {
		return config.PassNonstopOff
	}
	return n.Mode
}

// PassUseDay is the use of a Pass on one UTC day, for staff who check a reply.
type PassUseDay struct {
	Day      string    `json:"day"`
	Requests [24]int64 `json:"requests"` // served, by hour
	Refused  [24]int64 `json:"refused"`  // not served by the slowed Pass
	Units    int64     `json:"units"`
}

// PassUseByHour returns the last days of use, oldest first, today included.
func (s *Store) PassUseByHour(ctx context.Context, accountID string, now time.Time) ([]PassUseDay, error) {
	nowMs := utcNow(now).UnixMilli()
	start := nowMs - nowMs%passDayMs - (passNonstopUseDays-1)*passDayMs
	hours, err := passHoursQ(ctx, s.reader(), strings.TrimSpace(accountID), start, passNonstopUseDays)
	if err != nil {
		return nil, err
	}
	out := make([]PassUseDay, passNonstopUseDays)
	for i, h := range hours {
		d := &out[i/24]
		d.Day = time.UnixMilli(start + int64(i/24)*passDayMs).UTC().Format(time.DateOnly)
		d.Requests[i%24], d.Refused[i%24] = h.served, h.refused
		d.Units = saturatingAddInt64(d.Units, h.units)
	}
	return out, nil
}

// PassNonRenewalUndo is what is left to do in Stripe after an undo.
type PassNonRenewalUndo struct {
	ID             int64
	SubscriptionID string
	TurnRenewalOn  bool
	Ended          bool // the Pass is over: the customer can only buy a new one
	Changed        bool
}

// ErrPassDeepPace: nothing is undone while the deep pace keeps renewal off.
var ErrPassDeepPace = errors.New("billing: pass is at the deep pace")

// UndoPassNonstopNonRenewal lifts the newest non-renewal of the account by the
// nonstop rule: the Pass can be bought again, a live Pass returns to its normal
// pace, and the rule leaves the account alone until exemptUntil. Repeating it
// changes nothing, and reports again when renewal is still to be turned on.
func (s *Store) UndoPassNonstopNonRenewal(ctx context.Context, accountID string, exemptUntil time.Time, note string, now time.Time) (out PassNonRenewalUndo, err error) {
	accountID, note, now = unlimTrim(accountID), strings.TrimSpace(note), utcNow(now)
	if !unlimitedAccountIDPattern.MatchString(accountID) || !validAccountFreezeNote(note) || !exemptUntil.After(now) || exemptUntil.After(now.Add(maxPassExemption)) {
		return out, ErrPlanInvalidInput
	}
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		out = PassNonRenewalUndo{}
		if err := noBanQ(ctx, conn, accountID); err != nil {
			return err
		}
		var lockID, undoneMs, restoredMs int64
		var wasOn bool
		err := conn.QueryRowContext(ctx, `
SELECT id, lock_id, stripe_subscription_id, renewal_was_on, undone_at_ms, renewal_restored_at_ms
  FROM pass_nonstop_non_renewals WHERE account_id = ? AND lock_id > 0 ORDER BY id DESC LIMIT 1`, accountID).
			Scan(&out.ID, &lockID, &out.SubscriptionID, &wasOn, &undoneMs, &restoredMs)
		if unlimNoRows(err) {
			return ErrPassNonRenewalNotFound
		}
		if err != nil {
			return fmt.Errorf("pass nonstop: read non-renewal: %w", err)
		}
		at := now.Format(time.RFC3339Nano)
		if undoneMs == 0 {
			out.Changed = true
			if _, err := conn.ExecContext(ctx, `UPDATE plan_renewal_locks SET released_at_utc = ?, release_note = ? WHERE id = ? AND released_at_utc = ''`, at, note, lockID); err != nil {
				return fmt.Errorf("pass nonstop: release lock: %w", err)
			}
			if _, err := conn.ExecContext(ctx, `UPDATE pass_nonstop_non_renewals SET undone_at_ms = ?, undo_note = ? WHERE id = ?`, now.UnixMilli(), note, out.ID); err != nil {
				return fmt.Errorf("pass nonstop: record undo: %w", err)
			}
			if _, err := conn.ExecContext(ctx, `
INSERT INTO pass_nonstop_exemptions (account_id, until_ms, note, created_at_ms) VALUES (?, ?, ?, ?)`, accountID, exemptUntil.UnixMilli(), note, now.UnixMilli()); err != nil {
				return fmt.Errorf("pass nonstop: record exemption: %w", err)
			}
		}
		// Locks that an older coordinator derived from this one go with it.
		if err := releaseMatchLocksTx(ctx, conn, at, note); err != nil {
			return err
		}
		// A refusal by staff, or a match with one, is not undone here. Everything
		// above is rolled back.
		if err := planRenewalAllowedQ(ctx, conn, accountID, RenewalLockPlanPass, out.SubscriptionID); err != nil {
			return err
		}
		sub, active, err := currentPassSubscriptionTx(ctx, conn, accountID, now.UnixMilli())
		if err != nil {
			return err
		}
		if !active || sub.StripeSubscriptionID != out.SubscriptionID {
			out.Ended = restoredMs == 0
			return nil
		}
		pace := strings.ToLower(strings.TrimSpace(sub.AbusePaceTier))
		out.TurnRenewalOn = wasOn && restoredMs == 0
		// A deep pace ends the renewal by its own rule. That rule wrote no lock
		// while this one had its own, so the lock stays: all is rolled back.
		if ap := s.PassPlanConfig().AbusePacing; out.TurnRenewalOn && pace == PassAbusePaceDeep && ap.Enabled && ap.AutoNonRenewOnDeep {
			return ErrPassDeepPace
		}
		owner, _, err := passPaceOwnerQ(ctx, conn, sub)
		if err != nil || !out.Changed || owner != passPaceSourceNonstop || pace != PassAbusePaceSoft {
			return err // somebody else slowed it, or it is at its normal pace
		}
		return changePassPaceTx(ctx, conn, sub, PassAbusePaceNone, passPaceSourceOperator, note, false, now)
	})
	if err != nil {
		return PassNonRenewalUndo{}, err
	}
	return out, nil
}

// RecordPassRenewalDeclined notes that the customer cancelled the Pass, so that
// an undo does not turn its renewal back on.
func (s *Store) RecordPassRenewalDeclined(ctx context.Context, subID string) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `UPDATE pass_nonstop_non_renewals SET renewal_was_on = 0 WHERE lock_id > 0 AND stripe_subscription_id = ? AND renewal_was_on = 1 AND renewal_restored_at_ms = 0`, subID)
		if err != nil {
			return fmt.Errorf("pass nonstop: record declined renewal: %w", err)
		}
		return nil
	})
}

// replaceNonstopLockTx releases the lock of the nonstop rule, so that a refusal
// of the Pass that staff decide now is recorded as theirs.
func replaceNonstopLockTx(ctx context.Context, conn *sql.Conn, accountID, at string) error {
	return txExec(ctx, conn, "replace nonstop lock", `
UPDATE plan_renewal_locks INDEXED BY idx_plan_renewal_locks_operator SET released_at_utc = ?2, release_note = 'replaced by a refusal by staff'
 WHERE account_id = ?1 AND plan = 'pass' AND source = 'operator' AND released_at_utc = '' AND `+nonstopLockSQL+`plan_renewal_locks.id)`, accountID, at)
}

// RecordPassRenewalRestored notes that renewal is on again after an undo, so
// that a repeated undo does not override a later choice of the customer.
func (s *Store) RecordPassRenewalRestored(ctx context.Context, id int64, now time.Time) error {
	return s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `UPDATE pass_nonstop_non_renewals SET renewal_restored_at_ms = ? WHERE id = ? AND undone_at_ms > 0 AND renewal_restored_at_ms = 0`, utcNow(now).UnixMilli(), id)
		if err != nil {
			return fmt.Errorf("pass nonstop: record restored renewal: %w", err)
		}
		return nil
	})
}
