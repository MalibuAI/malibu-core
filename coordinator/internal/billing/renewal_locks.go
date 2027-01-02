package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Renewal locks (SPEC-005 §2.1j). A lock records that Malibu does not renew a
// plan. The plan runs to the end of its period, renewal cannot be turned back
// on, and the gateway emails the customer (ListPlanNonRenewalNotices).

// ErrPlanNotRenewed refuses a renewal, purchase or seat increase of a plan
// that Malibu decided not to renew.
var ErrPlanNotRenewed = errors.New("plans: malibu does not renew this plan for the account")

// API code and customer-facing message of ErrPlanNotRenewed.
const (
	PlanNotRenewedCode    = "plan_not_renewed"
	PlanNotRenewedMessage = "Malibu does not renew this plan for your account, so it cannot be turned back on or bought again. Pay as you go still works"
)

const (
	RenewalLockPlanUnlimited = UnlimitedTier
	RenewalLockPlanPass      = "pass"

	// RenewalLockSourceOperator covers the account's plan until an operator
	// releases it, so it also refuses buying the plan again.
	RenewalLockSourceOperator = "operator"
	// RenewalLockSourceAutomatic covers one Stripe subscription only. No person
	// decided it, so it does not refuse a later purchase. Pass only.
	RenewalLockSourceAutomatic = "automatic"

	// RenewalLockModePeriodEnd lets the plan run to the end of its period.
	RenewalLockModePeriodEnd = "period_end"
	// RenewalLockModeNow ends the plan at once, without a refund.
	RenewalLockModeNow = "now"

	renewalLockMaxRows         = 200
	maxPlanNonRenewalNoticeRow = 500
)

// Rows are never deleted: a released lock is the audit trail. ban_id is the ban
// that was active when an operator lock was recorded; lifting that ban releases
// the lock. 0 is a lock of its own. The insert trigger runs before the unique
// indexes, so INSERT OR REPLACE cannot take the place of a row either. An
// insert that repeats an active lock is ignored without an error: a writer must
// check the row count.
const renewalLockSchema = `
CREATE TABLE IF NOT EXISTS plan_renewal_locks (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL CHECK(account_id <> ''),
    plan TEXT NOT NULL CHECK(plan IN ('unlimited','pass')),
    source TEXT NOT NULL CHECK(source IN ('operator','automatic')),
    mode TEXT NOT NULL CHECK(mode = 'period_end' OR (mode = 'now' AND source = 'operator')),
    stripe_subscription_id TEXT NOT NULL DEFAULT '' CHECK(source = 'operator' OR (plan = 'pass' AND stripe_subscription_id <> '')),
    note TEXT NOT NULL CHECK(note <> ''),
    locked_at_utc TEXT NOT NULL,
    released_at_utc TEXT NOT NULL DEFAULT '',
    release_note TEXT NOT NULL DEFAULT '',
    ban_id INTEGER NOT NULL DEFAULT 0 CHECK(ban_id >= 0 AND (ban_id = 0 OR source = 'operator'))
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_plan_renewal_locks_operator ON plan_renewal_locks(account_id, plan, mode) WHERE released_at_utc = '' AND source = 'operator';
CREATE UNIQUE INDEX IF NOT EXISTS idx_plan_renewal_locks_automatic ON plan_renewal_locks(stripe_subscription_id) WHERE released_at_utc = '' AND source = 'automatic';
CREATE INDEX IF NOT EXISTS idx_plan_renewal_locks_account ON plan_renewal_locks(account_id, plan, id);
CREATE INDEX IF NOT EXISTS idx_plan_renewal_locks_active ON plan_renewal_locks(id) WHERE released_at_utc = '';
-- Subscriptions that a period-end operator stop ended because Stripe could not
-- collect a payment for period_start_ms.
CREATE TABLE IF NOT EXISTS plan_failed_payments (
    stripe_subscription_id TEXT NOT NULL CHECK(stripe_subscription_id <> ''),
    period_start_ms INTEGER NOT NULL CHECK(period_start_ms >= 0),
    recorded_at_utc TEXT NOT NULL,
    PRIMARY KEY (stripe_subscription_id, period_start_ms)
);
CREATE TRIGGER IF NOT EXISTS plan_renewal_locks_no_delete
BEFORE DELETE ON plan_renewal_locks BEGIN SELECT RAISE(ABORT, 'plan_renewal_locks is append-only'); END;
CREATE TRIGGER IF NOT EXISTS plan_renewal_locks_no_replace
BEFORE INSERT ON plan_renewal_locks BEGIN
  SELECT RAISE(ABORT, 'plan_renewal_locks is append-only') WHERE EXISTS (SELECT 1 FROM plan_renewal_locks WHERE id = NEW.id);
  SELECT RAISE(IGNORE) WHERE NEW.released_at_utc = '' AND EXISTS (SELECT 1 FROM plan_renewal_locks
   WHERE released_at_utc = '' AND source = 'operator' AND NEW.source = 'operator' AND account_id = NEW.account_id AND plan = NEW.plan AND mode = NEW.mode);
  SELECT RAISE(IGNORE) WHERE NEW.released_at_utc = '' AND EXISTS (SELECT 1 FROM plan_renewal_locks
   WHERE released_at_utc = '' AND source = 'automatic' AND NEW.source = 'automatic' AND stripe_subscription_id = NEW.stripe_subscription_id);
END;
CREATE TRIGGER IF NOT EXISTS plan_renewal_locks_release_once
BEFORE UPDATE ON plan_renewal_locks
WHEN OLD.released_at_utc <> '' OR NEW.released_at_utc = '' OR NEW.id <> OLD.id OR NEW.account_id <> OLD.account_id
  OR NEW.plan <> OLD.plan OR NEW.source <> OLD.source OR NEW.mode <> OLD.mode OR NEW.stripe_subscription_id <> OLD.stripe_subscription_id
  OR NEW.note <> OLD.note OR NEW.locked_at_utc <> OLD.locked_at_utc OR NEW.ban_id <> OLD.ban_id
BEGIN SELECT RAISE(ABORT, 'plan_renewal_locks rows only change by one release'); END;
`

// RenewalLock is one lock; it is active while ReleasedAtUTC is empty.
type RenewalLock struct {
	ID                   int64  `json:"id"`
	AccountID            string `json:"account_id"`
	Plan                 string `json:"plan"`
	Source               string `json:"source"`
	Mode                 string `json:"mode"`
	StripeSubscriptionID string `json:"stripe_subscription_id,omitempty"`
	Note                 string `json:"note"`
	LockedAtUTC          string `json:"locked_at_utc"`
	ReleasedAtUTC        string `json:"released_at_utc,omitempty"`
	ReleaseNote          string `json:"release_note,omitempty"`
	// BanID is the refusal of all plans the lock came with, if any.
	BanID int64 `json:"refusal_id,omitempty"`
	// MatchedBanID or MatchedLockID is what locked the plan on this account when
	// that was a match with another account (plan_lock_matches.go).
	MatchedBanID  int64 `json:"matched_refusal_id,omitempty"`
	MatchedLockID int64 `json:"matched_lock_id,omitempty"`
}

// RenewalLockPlanState is one plan of an account, for the operator.
type RenewalLockPlanState struct {
	Plan   string `json:"plan"`
	Locked bool   `json:"locked"`
	// PurchaseRefused is true under an operator lock or a subscription ban.
	PurchaseRefused bool   `json:"purchase_refused"`
	Active          bool   `json:"active"`
	StartedUTC      string `json:"started_utc,omitempty"`
	PeriodEndUTC    string `json:"period_end_utc,omitempty"`
	// RenewalOff is false for a live subscription that would still charge:
	// Stripe did not confirm the change, and no email goes out.
	RenewalOff bool `json:"renewal_off"`
}

// RenewalLockStatus is an account's lock state for the operator.
type RenewalLockStatus struct {
	AccountID string `json:"account_id"`
	// AccountKnown is false when the ledger has no sign-in, balance, Stripe
	// customer or plan of the account: a new customer, or a mistyped ID.
	AccountKnown bool `json:"account_known"`
	// Refused names the active refusals of the account: "all" and, decided on
	// their own, "pass" and "unlimited".
	Refused             []string               `json:"refused"`
	SubscriptionsBanned bool                   `json:"all_subscriptions_refused"`
	Plans               []RenewalLockPlanState `json:"plans"`
	Locks               []RenewalLock          `json:"locks"`
	Bans                []SubscriptionBan      `json:"refusals_of_all"`
	// SubscriptionsMatched is true when another account's ban refuses plans to
	// this one, see Matches. Matches count only while matching is enabled.
	SubscriptionsMatched bool                   `json:"subscriptions_matched"`
	MatchingEnabled      bool                   `json:"subscription_matching_enabled"`
	Matches              []SubscriptionBanMatch `json:"matches"`
	// MatchedLocks are the locks of other accounts that a ban or lock of this one
	// caused.
	MatchedLocks []RenewalLock `json:"matched_locks"`
}

// PlanNonRenewalNotice is one customer to email about a plan that is not
// renewed, or that was ended at once (Mode "now", with EndedAtUTC). It carries no
// address and no operator note.
type PlanNonRenewalNotice struct {
	ID           int64  `json:"id"`
	AccountID    string `json:"account_id"`
	Tier         string `json:"tier"` // unlimited, pass or pass_plus
	Mode         string `json:"mode"`
	PeriodEndUTC string `json:"period_end_utc,omitempty"`
	EndedAtUTC   string `json:"ended_at_utc,omitempty"`
	LockedAtUTC  string `json:"locked_at_utc"`
	// Banned reports that the account, by its own ban or a match, can start no plan.
	Banned bool `json:"subscriptions_banned"`
	// Source is "operator" while an operator lock refuses to sell the plan again,
	// also when an automatic lock came first; otherwise "automatic".
	Source string `json:"source"`
	// Reason is "nonstop_use" when the nonstop rule decided it after a warning
	// and the account may still buy Unlimited, which that email offers.
	Reason string `json:"reason,omitempty"`
}

// ValidRenewalLockPlan reports whether plan can be locked.
func ValidRenewalLockPlan(plan string) bool {
	return plan == RenewalLockPlanUnlimited || plan == RenewalLockPlanPass
}

func (s *Store) ensureRenewalLockTables(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, renewalLockSchema+subscriptionBanSchema); err != nil {
		return fmt.Errorf("renewal lock schema: %w", err)
	}
	return nil
}

const (
	planPurchaseLockSQL = `SELECT EXISTS(SELECT 1 FROM plan_renewal_locks WHERE account_id = ? AND plan = ? AND source = 'operator' AND released_at_utc = '' AND ` + lockCountsSQL + `)`
	planEndedAtOnceSQL  = `SELECT EXISTS(SELECT 1 FROM plan_renewal_locks WHERE account_id = ? AND plan = ? AND mode = 'now' AND source = 'operator' AND released_at_utc = '')`
	planStopRecordedSQL = `SELECT EXISTS(SELECT 1 FROM plan_renewal_locks WHERE account_id = ?1 AND plan = ?2 AND source = 'operator' AND (stripe_subscription_id = ?3 OR (matched_ban_id + matched_lock_id > 0 AND released_at_utc = '' AND ` + banMatchingOnSQL + `))) OR EXISTS(SELECT 1 FROM plan_stopped_subscriptions WHERE stripe_subscription_id = ?3 AND account_id = ?1 AND plan = ?2)`
	planRenewalLockSQL  = `
SELECT EXISTS(SELECT 1 FROM plan_renewal_locks
 WHERE account_id = ? AND plan = ? AND released_at_utc = '' AND ` + lockCountsSQL + `
   AND (source = 'operator' OR (source = 'automatic' AND stripe_subscription_id = ?)))`
	planRenewalLockDirectSQL = `
SELECT EXISTS(SELECT 1 FROM plan_renewal_locks
 WHERE account_id = ? AND plan = ? AND released_at_utc = '' AND matched_ban_id = 0 AND matched_lock_id = 0
   AND (source = 'operator' OR (source = 'automatic' AND stripe_subscription_id = ?)))`
)

// planPurchaseAllowedQ is nil, a PlanRefusal, or a lookup error on which
// callers must not sell the plan.
func planPurchaseAllowedQ(ctx context.Context, q allowanceDB, accountID, plan string) error {
	if err := subscriptionsAllowedQ(ctx, q, accountID); err != nil {
		return err
	}
	locked, err := hasRow(ctx, q, "renewal lock", planPurchaseLockSQL, accountID, plan)
	if err != nil {
		return err
	}
	if locked {
		return ErrPlanNotRenewed
	}
	return nil
}

// planRenewalAllowedQ is nil when the subscription may renew, a PlanRefusal, or
// a lookup error on which callers must not turn renewal on.
// unlimitedEndingPeriodsSQL repeats the rule for the renewal reminder.
func planRenewalAllowedQ(ctx context.Context, q allowanceDB, accountID, plan, subID string) error {
	if err := subscriptionsAllowedQ(ctx, q, accountID); err != nil {
		return err
	}
	locked, err := planLockedQ(ctx, q, accountID, plan, subID)
	if err == nil && locked {
		err = ErrPlanNotRenewed
	}
	return err
}

// planLockedQ reports a lock of the plan, or of the one subscription.
func planLockedQ(ctx context.Context, q allowanceDB, accountID, plan, subID string) (bool, error) {
	return hasRow(ctx, q, "renewal lock", planRenewalLockSQL, accountID, plan, subID)
}

// planStoppedQ reports whether Malibu stops the plan: a lock, or a ban of the
// account itself. A match with another account's ban stops a running plan only
// through a lock (plan_lock_matches.go).
func planStoppedQ(ctx context.Context, q allowanceDB, accountID, plan, subID string) (bool, error) {
	banned, err := subscriptionsBannedQ(ctx, q, accountID)
	if err != nil || banned {
		return banned, err
	}
	return planLockedQ(ctx, q, accountID, plan, subID)
}

// PlanStopped is planStoppedQ for callers outside a transaction.
func (s *Store) PlanStopped(ctx context.Context, accountID, plan, subID string) (bool, error) {
	return planStoppedQ(ctx, s.db, strings.TrimSpace(accountID), plan, strings.TrimSpace(subID))
}

// PlanStoppedDirect reports whether an own ban or a direct lock (not one
// matched from another account) stops the plan.
func (s *Store) PlanStoppedDirect(ctx context.Context, accountID, plan, subID string) (bool, error) {
	accountID, subID = strings.TrimSpace(accountID), strings.TrimSpace(subID)
	banned, err := subscriptionsBannedQ(ctx, s.db, accountID)
	if err != nil || banned {
		return banned, err
	}
	return hasRow(ctx, s.db, "renewal lock", planRenewalLockDirectSQL, accountID, plan, subID)
}

// PlanRenewalAllowed is planRenewalAllowedQ for callers outside a transaction.
func (s *Store) PlanRenewalAllowed(ctx context.Context, accountID, plan, subID string) error {
	return planRenewalAllowedQ(ctx, s.db, strings.TrimSpace(accountID), plan, strings.TrimSpace(subID))
}

// planEndedAtOnceQ is ErrPlanNotRenewed under an active "now" lock: a payment
// that still arrives buys no more of the plan and is refunded.
func planEndedAtOnceQ(ctx context.Context, q allowanceDB, accountID, plan string) error {
	ended, err := hasRow(ctx, q, "renewal lock", planEndedAtOnceSQL, accountID, plan)
	if err == nil && ended {
		err = ErrPlanNotRenewed
	}
	return err
}

// subscriptionStoppedQ is ErrPlanNotRenewed when Malibu stopped the subscription, also
// when the lock was released since. A late payment of it is refunded, and is not
// the customer's failure.
func subscriptionStoppedQ(ctx context.Context, q allowanceDB, accountID, plan, subID string) error {
	stopped, err := hasRow(ctx, q, "renewal lock", planStopRecordedSQL, accountID, plan, subID)
	if err == nil && stopped {
		err = ErrPlanNotRenewed
	}
	return err
}

// PlanEndedAtOnce reports whether plan has an active operator "now" lock.
func (s *Store) PlanEndedAtOnce(ctx context.Context, accountID, plan string) (bool, error) {
	return hasRow(ctx, s.db, "renewal lock", planEndedAtOnceSQL, strings.TrimSpace(accountID), plan)
}

// UnlimitedRevocationEnabled reports whether Unlimited revocations are enabled.
func (s *Store) UnlimitedRevocationEnabled() bool {
	return s.unlimitedPlanConfig().RevocationEnabled
}

// planLockFlagsQ returns the two flags of a customer's plan summary: Malibu
// stops the plan, and the account can start or extend no plan at all.
func planLockFlagsQ(ctx context.Context, q allowanceDB, accountID, plan, subID string) (stopped, unavailable bool, err error) {
	if stopped, err = planStoppedQ(ctx, q, accountID, plan, subID); err != nil {
		return false, false, err
	}
	err = subscriptionsAllowedQ(ctx, q, accountID)
	if errors.Is(err, ErrSubscriptionsUnavailable) {
		return stopped, true, nil
	}
	return stopped, false, err
}

const insertRenewalLockSQL = `
INSERT INTO plan_renewal_locks (account_id, plan, source, mode, stripe_subscription_id, note, locked_at_utc, ban_id)
VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, CASE ?3 WHEN 'operator' THEN COALESCE((` + activeBanIDSQL + `), 0) ELSE 0 END)
ON CONFLICT DO NOTHING`

const insertRenewalLockForBanSQL = `
INSERT INTO plan_renewal_locks (account_id, plan, source, mode, stripe_subscription_id, note, locked_at_utc, ban_id)
SELECT ?1, ?2, 'operator', ?3, ?4, ?5, ?6, ?7
 WHERE EXISTS (SELECT 1 FROM subscription_bans WHERE id = ?7 AND account_id = ?1 AND released_at_utc = '')
   AND NOT EXISTS (SELECT 1 FROM plan_renewal_locks WHERE released_at_utc = '' AND source = 'operator' AND account_id = ?1 AND plan = ?2 AND mode = ?3 AND matched_ban_id = 0 AND matched_lock_id = 0)`

// ValidRenewalLockNote reports whether note is acceptable for a renewal lock or
// subscription ban: trimmed, 1 to 500 characters, and without control characters.
func ValidRenewalLockNote(note string) bool {
	return validAccountFreezeNote(strings.TrimSpace(note))
}

// LockPlanRenewal records that the plan is not renewed. It is a no-op
// (changed=false) when the same source already locked it in this mode. An
// operator lock recorded while the account is banned belongs to that ban. It
// changes nothing in Stripe.
func (s *Store) LockPlanRenewal(ctx context.Context, accountID, plan, source, mode, subID, note string, now time.Time) (changed bool, err error) {
	accountID, subID, note = strings.TrimSpace(accountID), strings.TrimSpace(subID), strings.TrimSpace(note)
	if accountID == "" || !ValidRenewalLockPlan(plan) || !validAccountFreezeNote(note) || (mode != RenewalLockModePeriodEnd && mode != RenewalLockModeNow) ||
		(source != RenewalLockSourceOperator && (source != RenewalLockSourceAutomatic || plan != RenewalLockPlanPass || subID == "")) {
		return false, ErrPlanInvalidInput
	}
	var also func(*sql.Conn) error
	if source == RenewalLockSourceOperator {
		also = func(conn *sql.Conn) error { return refreshPlanLockMatchesForAccountTx(ctx, conn, accountID, now) }
	}
	return s.changeRenewalLock(ctx, also,
		insertRenewalLockSQL, accountID, plan, source, mode, subID, note, now.UTC().Format(time.RFC3339Nano))
}

// LockPassAutomaticNonRenewal atomically records an automatic period_end lock
// for subID only when the Pass subscription belongs to accountID, is live, is
// not already set to cancel at period end, and has no active operator lock on
// the Pass plan. shouldStop reports whether that condition held and the caller
// should turn renewal off in Stripe (including retrying an automatic lock that
// was already inserted earlier).
func (s *Store) LockPassAutomaticNonRenewal(ctx context.Context, accountID, subID, note string, now time.Time) (shouldStop bool, err error) {
	accountID, subID, note = strings.TrimSpace(accountID), strings.TrimSpace(subID), strings.TrimSpace(note)
	if accountID == "" || subID == "" || !validAccountFreezeNote(note) {
		return false, ErrPlanInvalidInput
	}
	at := now.UTC().Format(time.RFC3339Nano)
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		eligible, err := hasRow(ctx, conn, "pass automatic non-renewal", `
SELECT EXISTS(
  SELECT 1 FROM pass_subscriptions p
   WHERE p.account_id = ?1 AND p.stripe_subscription_id = ?2
     AND p.status IN (`+passLiveStatusSQL+`)
     AND p.cancel_at_period_end = 0
     AND NOT EXISTS (
       SELECT 1 FROM plan_renewal_locks o
        WHERE o.account_id = ?1 AND o.plan = 'pass'
          AND o.source = 'operator' AND o.released_at_utc = '' AND `+lockCountsSQL+`
     )
)`, accountID, subID)
		if err != nil || !eligible {
			return err
		}
		if _, err := conn.ExecContext(ctx, insertRenewalLockSQL, accountID, RenewalLockPlanPass, RenewalLockSourceAutomatic, RenewalLockModePeriodEnd, subID, note, at); err != nil {
			return fmt.Errorf("renewal lock: pass automatic: %w", err)
		}
		shouldStop = true
		return nil
	})
	return shouldStop, err
}

// LockPlanRenewalForBan records an operator lock for banID only while that
// exact ban is still active. locked reports whether the ban is still active and
// an operator lock for (accountID, plan, mode) is now in place (either inserted
// here or already active). It never creates an orphan ban_id=0 lock after a
// concurrent unban.
func (s *Store) LockPlanRenewalForBan(ctx context.Context, accountID, plan, mode, subID, note string, banID int64, now time.Time) (locked, changed bool, err error) {
	accountID, subID, note = strings.TrimSpace(accountID), strings.TrimSpace(subID), strings.TrimSpace(note)
	if accountID == "" || !ValidRenewalLockPlan(plan) || !validAccountFreezeNote(note) || (mode != RenewalLockModePeriodEnd && mode != RenewalLockModeNow) || banID <= 0 {
		return false, false, ErrPlanInvalidInput
	}
	at := now.UTC().Format(time.RFC3339Nano)
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		active, err := hasRow(ctx, conn, "subscription ban", `SELECT EXISTS(SELECT 1 FROM subscription_bans WHERE id = ? AND account_id = ? AND released_at_utc = '')`, banID, accountID)
		if err != nil || !active {
			return err
		}
		res, err := conn.ExecContext(ctx, insertRenewalLockForBanSQL, accountID, plan, mode, subID, note, at, banID)
		if err != nil {
			return fmt.Errorf("renewal lock: change for ban: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		locked, changed = true, n > 0
		if changed {
			return refreshBanLockMatchesForAccountTx(ctx, conn, accountID, now)
		}
		return nil
	})
	return locked, changed, err
}

// RecordFailedPlanPayment notes, right before a period_end operator stop ends an
// unpaid subscription, that Stripe tried its last payment for periodStartMs and
// failed. A renewal that was not charged yet is unpaid too, but nothing failed.
// It records only while an active operator period_end lock covers subID
// (directly or via a matched lock while matching is on) and no active operator
// "now" lock exists for the account and plan.
const recordFailedPlanPaymentSQL = `
INSERT OR IGNORE INTO plan_failed_payments (stripe_subscription_id, period_start_ms, recorded_at_utc)
SELECT ?1, ?2, ?3
 WHERE EXISTS (
         SELECT 1 FROM plan_renewal_locks o
          WHERE o.account_id = ?4 AND o.plan = ?5 AND o.source = 'operator'
            AND o.mode = 'period_end' AND o.released_at_utc = '' AND ` + lockCountsSQL + `
            AND (o.stripe_subscription_id = ?1
                 OR (o.matched_ban_id + o.matched_lock_id > 0
                     AND ((?5 = 'pass' AND EXISTS (SELECT 1 FROM pass_subscriptions p WHERE p.account_id = ?4 AND p.stripe_subscription_id = ?1))
                          OR (?5 = 'unlimited' AND EXISTS (SELECT 1 FROM unlimited_subscriptions u WHERE u.account_id = ?4 AND u.stripe_subscription_id = ?1)))))
       )
   AND NOT EXISTS (
         SELECT 1 FROM plan_renewal_locks n
          WHERE n.account_id = ?4 AND n.plan = ?5
            AND n.source = 'operator' AND n.mode = 'now'
            AND n.released_at_utc = ''
       )`

func (s *Store) RecordFailedPlanPayment(ctx context.Context, accountID, plan, subID string, periodStartMs int64, now time.Time) error {
	accountID, subID = strings.TrimSpace(accountID), strings.TrimSpace(subID)
	if accountID == "" || !ValidRenewalLockPlan(plan) || subID == "" || periodStartMs < 0 {
		return nil
	}
	_, err := s.changeRenewalLock(ctx, nil, recordFailedPlanPaymentSQL,
		subID, periodStartMs, now.UTC().Format(time.RFC3339Nano), accountID, plan)
	return err
}

const recordStoppedPlanSubscriptionSQL = `
INSERT OR IGNORE INTO plan_stopped_subscriptions (stripe_subscription_id, account_id, plan, stopped_at_utc)
SELECT ?1, ?2, ?3, ?4
 WHERE EXISTS (SELECT 1 FROM plan_renewal_locks WHERE account_id = ?2 AND plan = ?3 AND source = 'operator' AND released_at_utc = '' AND ` + lockCountsSQL + `)
    OR EXISTS (SELECT 1 FROM plan_renewal_locks INDEXED BY idx_plan_renewal_locks_automatic WHERE stripe_subscription_id = ?1 AND account_id = ?2 AND plan = ?3 AND source = 'automatic' AND released_at_utc = '')
    OR EXISTS (SELECT 1 FROM subscription_bans WHERE account_id = ?2 AND released_at_utc = '')`

// RecordStoppedPlanSubscription records that an operator lock, automatic Pass
// lock, or ban ended subID, so late payments remain recognized as Malibu-stopped
// (refunded without a rejection strike) even after a lock is released or
// matching is turned off.
func (s *Store) RecordStoppedPlanSubscription(ctx context.Context, accountID, plan, subID string, now time.Time) error {
	accountID, subID = strings.TrimSpace(accountID), strings.TrimSpace(subID)
	if accountID == "" || !ValidRenewalLockPlan(plan) || subID == "" {
		return nil
	}
	_, err := s.changeRenewalLock(ctx, nil, recordStoppedPlanSubscriptionSQL,
		subID, accountID, plan, now.UTC().Format(time.RFC3339Nano))
	return err
}

// UnlockPlanRenewal releases every active lock of the plan, and those that they
// caused on matched accounts. Renewal stays off until the customer turns it on.
// While every plan is refused it changes nothing and returns
// ErrAllSubscriptionsRefused, because the plan would stay refused.
func (s *Store) UnlockPlanRenewal(ctx context.Context, accountID, plan, note string, now time.Time) (changed bool, err error) {
	accountID, note = strings.TrimSpace(accountID), strings.TrimSpace(note)
	if accountID == "" || !ValidRenewalLockPlan(plan) || !validAccountFreezeNote(note) {
		return false, ErrPlanInvalidInput
	}
	at := now.UTC().Format(time.RFC3339Nano)
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if err := noBanQ(ctx, conn, accountID); err != nil {
			return err
		}
		res, err := conn.ExecContext(ctx, `
UPDATE plan_renewal_locks SET released_at_utc = ?, release_note = ?
 WHERE account_id = ? AND plan = ? AND released_at_utc = ''`, at, note, accountID, plan)
		if err != nil {
			return fmt.Errorf("renewal lock: release: %w", err)
		}
		n, err := res.RowsAffected()
		if changed = n > 0; err == nil && changed {
			err = releaseMatchLocksTx(ctx, conn, at, note)
		}
		return err
	})
	return changed && err == nil, err
}

// changeRenewalLock runs the query and, if it changed a row, also, in one
// transaction.
func (s *Store) changeRenewalLock(ctx context.Context, also func(*sql.Conn) error, query string, args ...any) (changed bool, err error) {
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("renewal lock: change: %w", err)
		}
		n, err := res.RowsAffected()
		if changed = n > 0; err == nil && changed && also != nil {
			err = also(conn)
		}
		return err
	})
	return changed && err == nil, err
}

// UnlimitedPeriodRunning reports whether the account has a paid or granted
// Unlimited period, which can be locked without a card subscription.
func (s *Store) UnlimitedPeriodRunning(ctx context.Context, accountID string, now time.Time) (bool, error) {
	return hasRow(ctx, s.db, "running period", `SELECT EXISTS(SELECT 1 FROM plan_fee_charges WHERE account_id = ? AND tier = 'unlimited' AND period_end_ms > ? AND `+unrevokedFeeSQL+`)`,
		strings.TrimSpace(accountID), now.UTC().UnixMilli())
}

// RenewalLockStatusFor returns the account's plans and its newest locks,
// released ones included.
func (s *Store) RenewalLockStatusFor(ctx context.Context, accountID string, now time.Time) (RenewalLockStatus, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return RenewalLockStatus{}, ErrPlanInvalidInput
	}
	unlimited, err := s.unlimitedRenewalState(ctx, accountID, now)
	if err != nil {
		return RenewalLockStatus{}, err
	}
	pass := RenewalLockPlanState{Plan: RenewalLockPlanPass}
	row, found, err := s.GetLivePassSubscription(ctx, accountID)
	if err != nil {
		return RenewalLockStatus{}, err
	}
	if found {
		pass.Active, pass.RenewalOff = true, row.CancelAtPeriodEnd
		pass.StartedUTC, pass.PeriodEndUTC = lockTimeUTC(row.FirstPeriodStartMs), lockTimeUTC(row.CurrentPeriodEndMs)
	}
	if err := s.fillRenewalLock(ctx, accountID, row.StripeSubscriptionID, &pass); err != nil {
		return RenewalLockStatus{}, err
	}
	out := RenewalLockStatus{AccountID: accountID, AccountKnown: unlimited.Active || pass.Active, Plans: []RenewalLockPlanState{unlimited, pass}}
	for _, known := range []func(context.Context, allowanceDB, string) (bool, error){accountHasSignInTx, prepaidKnownTx, func(ctx context.Context, q allowanceDB, accountID string) (bool, error) {
		return hasRow(ctx, q, "stripe customer", `SELECT EXISTS(SELECT 1 FROM prepaid_stripe_customers WHERE account_id = ?)`, accountID)
	}} {
		if out.AccountKnown {
			break
		}
		if out.AccountKnown, err = known(ctx, s.db, accountID); err != nil {
			return RenewalLockStatus{}, err
		}
	}
	if out.Locks, err = s.listRenewalLocks(ctx, `WHERE account_id = ?`, accountID); err != nil {
		return RenewalLockStatus{}, err
	}
	out.Bans, err = s.listSubscriptionBans(ctx, `WHERE account_id = ?`, accountID)
	if err != nil {
		return RenewalLockStatus{}, err
	}
	out.Refused = []string{}
	if out.SubscriptionsBanned = len(out.Bans) > 0 && out.Bans[0].ReleasedAtUTC == ""; out.SubscriptionsBanned {
		out.Refused = append(out.Refused, PlanRefusalAll)
	}
	refused, err := s.listRenewalLocks(ctx, `WHERE account_id = ? AND `+refusedPlanLockSQL, accountID)
	if err != nil {
		return RenewalLockStatus{}, err
	}
	for _, l := range refused {
		if !slices.Contains(out.Refused, l.Plan) {
			out.Refused = append(out.Refused, l.Plan)
		}
	}
	if out.SubscriptionsMatched, err = subscriptionBanMatchedQ(ctx, s.db, accountID); err != nil {
		return RenewalLockStatus{}, err
	}
	if out.MatchingEnabled, err = banMatchingOnQ(ctx, s.db); err != nil {
		return RenewalLockStatus{}, err
	}
	if out.Matches, err = s.listSubscriptionMatches(ctx, accountID, now); err != nil {
		return RenewalLockStatus{}, err
	}
	out.MatchedLocks, err = s.listRenewalLocks(ctx, `
 WHERE matched_lock_id IN (SELECT id FROM plan_renewal_locks WHERE account_id = ?1) AND matched_lock_id > 0
    OR matched_ban_id IN (SELECT id FROM subscription_bans WHERE account_id = ?1) AND matched_ban_id > 0`, accountID)
	return out, err
}

func (s *Store) unlimitedRenewalState(ctx context.Context, accountID string, now time.Time) (RenewalLockPlanState, error) {
	st := RenewalLockPlanState{Plan: RenewalLockPlanUnlimited}
	sub, found, err := s.GetUnlimitedCardSubscription(ctx, accountID)
	if err != nil {
		return st, err
	}
	if found && sub.Status != "incomplete" { // an unfinished purchase is no plan yet
		st.Active, st.RenewalOff, st.PeriodEndUTC = true, sub.CancelAtPeriodEnd, lockTimeUTC(sub.CurrentPeriodEndMs)
		if err := s.db.QueryRowContext(ctx, `SELECT created_at_utc FROM unlimited_subscriptions WHERE stripe_subscription_id = ?`, sub.StripeSubscriptionID).Scan(&st.StartedUTC); err != nil {
			return st, fmt.Errorf("renewal lock: subscription start: %w", err)
		}
		return st, s.fillRenewalLock(ctx, accountID, sub.StripeSubscriptionID, &st)
	}
	// A period without a card subscription never renews by itself.
	st.RenewalOff = true
	var startMs, endMs sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT MIN(period_start_ms), MAX(period_end_ms) FROM plan_fee_charges WHERE account_id = ? AND tier = 'unlimited' AND period_end_ms > ? AND `+unrevokedFeeSQL,
		accountID, now.UTC().UnixMilli()).Scan(&startMs, &endMs); err != nil {
		return st, fmt.Errorf("renewal lock: running period: %w", err)
	}
	if endMs.Valid {
		st.Active, st.StartedUTC, st.PeriodEndUTC = true, lockTimeUTC(startMs.Int64), lockTimeUTC(endMs.Int64)
	}
	return st, s.fillRenewalLock(ctx, accountID, "", &st)
}

func (s *Store) fillRenewalLock(ctx context.Context, accountID, subID string, st *RenewalLockPlanState) error {
	err := planPurchaseAllowedQ(ctx, s.db, accountID, st.Plan)
	_, _, refused := PlanRefusal(err)
	if err != nil && !refused {
		return err
	}
	st.PurchaseRefused = refused
	st.Locked, _, err = planLockFlagsQ(ctx, s.db, accountID, st.Plan, subID)
	return err
}

func lockTimeUTC(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}

func (s *Store) listRenewalLocks(ctx context.Context, where string, args ...any) ([]RenewalLock, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, account_id, plan, source, mode, stripe_subscription_id, note, locked_at_utc, released_at_utc, release_note, ban_id, matched_ban_id, matched_lock_id
  FROM plan_renewal_locks `+where+` ORDER BY id DESC LIMIT ?`, append(args, renewalLockMaxRows)...)
	if err != nil {
		return nil, fmt.Errorf("renewal lock: list: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []RenewalLock{}
	for rows.Next() {
		var l RenewalLock
		if err := rows.Scan(&l.ID, &l.AccountID, &l.Plan, &l.Source, &l.Mode, &l.StripeSubscriptionID, &l.Note, &l.LockedAtUTC, &l.ReleasedAtUTC, &l.ReleaseNote, &l.BanID, &l.MatchedBanID, &l.MatchedLockID); err != nil {
			return nil, fmt.Errorf("renewal lock: scan: %w", err)
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// planNonRenewalNoticesSQL lists the active locks to email about, in two kinds.
//
//   - The plan still runs and does not renew: listed until the period is over. A
//     live subscription that still renews is left out, because Stripe has not
//     confirmed the change, and so is a plan that a "now" lock is ending.
//   - The plan ended early: listed for some days after the end that the ledger
//     shows, while the account is banned. Without a ban only an unpaid plan under
//     a "period_end" operator lock is listed, because that email says that the last
//     payment did not go through: the stop recorded a failed payment, and no
//     payment for the period in which it ended is on record, refunded or not. A "now" lock ends the plan, and so does a
//     "period_end" lock of an unpaid subscription, which Stripe then ends before
//     the end of its period; a paid period that ran past that end was not cut
//     short, so it is not listed. Without an end at or after the lock (the plan never
//     ran, or was over before; ended_ms is then 0) nothing is listed.
//
// When both sources locked one subscription only the first lock is listed. Times
// are compared by the second, as Stripe has them. The indexes on the locks are
// fixed: with statistics SQLite would walk the whole table.
const planNonRenewalNoticesSQL = `
SELECT id, account_id, tier, CASE WHEN ended THEN 'now' ELSE 'period_end' END, CASE WHEN ended THEN ended_ms ELSE runs_to_ms END, locked_at_utc, banned, CASE WHEN operator THEN 'operator' ELSE 'automatic' END,
       CASE WHEN nonstop AND NOT ended AND NOT banned THEN '` + PlanNonRenewalReasonNonstop + `' ELSE '' END
  FROM (SELECT *, NOT (mode = 'period_end' AND runs_to_ms > ?2) AS ended FROM (
    SELECT l.id, l.account_id, l.mode, l.locked_at_utc,
           ` + nonstopLockSQL + `l.id)
             AND NOT EXISTS (SELECT 1 FROM plan_renewal_locks o INDEXED BY idx_plan_renewal_locks_operator
                    WHERE o.account_id = l.account_id AND o.plan = 'unlimited' AND o.source = 'operator' AND o.released_at_utc = '' AND ` + lockCountsSQL + `) AS nonstop,
           CASE l.plan WHEN 'pass' THEN COALESCE(p.tier, '') ELSE 'unlimited' END AS tier,
           (EXISTS (SELECT 1 FROM subscription_bans b WHERE b.account_id = l.account_id AND b.released_at_utc = '')
             OR (` + banMatchingOnSQL + ` AND EXISTS (` + activeBanMatchSQL + ` AND m.account_id = l.account_id))) AS banned,
           EXISTS (SELECT 1 FROM plan_renewal_locks o INDEXED BY idx_plan_renewal_locks_operator
                    WHERE o.account_id = l.account_id AND o.plan = l.plan AND o.source = 'operator' AND o.released_at_utc = '' AND ` + lockCountsSQL + `) AS operator,
           EXISTS (SELECT 1 FROM plan_renewal_locks o INDEXED BY idx_plan_renewal_locks_operator
                    WHERE o.account_id = l.account_id AND o.plan = l.plan AND o.source = 'operator'
                      AND o.mode = 'period_end' AND (o.stripe_subscription_id = l.stripe_subscription_id OR o.matched_ban_id + o.matched_lock_id > 0)
                      AND o.released_at_utc = '' AND ` + lockCountsSQL + `) AS operator_sub_end,
           EXISTS (SELECT 1 FROM plan_failed_payments f
                    WHERE f.stripe_subscription_id = CASE l.plan WHEN 'pass' THEN p.stripe_subscription_id ELSE s.stripe_subscription_id END
                      AND f.period_start_ms = CASE l.plan WHEN 'pass' THEN p.current_period_start_ms ELSE s.current_period_start_ms END)
             AND CASE l.plan WHEN 'pass' THEN EXISTS (SELECT 1 FROM pass_subscription_invoices i WHERE i.stripe_subscription_id = p.stripe_subscription_id AND i.granted = 1)
                 AND NOT EXISTS (SELECT 1 FROM pass_subscription_invoices i WHERE i.stripe_subscription_id = p.stripe_subscription_id
                       AND CAST(strftime('%s', i.created_at_utc) AS INTEGER) * 1000 >= p.current_period_start_ms - 10000)
                ELSE NOT EXISTS (SELECT 1 FROM plan_fee_charges c WHERE c.account_id = l.account_id AND c.tier = 'unlimited' AND c.period_end_ms > s.canceled_at_ms)
           END AS unpaid,
           COALESCE(CASE WHEN l.plan = 'pass' THEN CASE WHEN p.status = 'active' AND p.cancel_at_period_end = 1 THEN p.current_period_end_ms END
                WHEN u.id IS NULL THEN (SELECT MAX(period_end_ms) FROM plan_fee_charges
                       WHERE plan_fee_charges.account_id = l.account_id AND tier = 'unlimited' AND ` + unrevokedFeeSQL + `)
                WHEN u.status IN ('trialing','active') AND u.cancel_at_period_end = 1 THEN u.current_period_end_ms
           END, 0) AS runs_to_ms,
           COALESCE(CASE WHEN l.plan = 'pass' THEN
                     CASE WHEN (p.status = 'canceled' OR (p.status = 'revoked' AND l.mode = 'now')) AND p.canceled_at_ms >= ` + lockedAtStripeMsSQL + ` AND (l.mode = 'now' OR p.canceled_at_ms < p.current_period_end_ms) THEN p.canceled_at_ms END
                WHEN u.id IS NOT NULL THEN NULL
                WHEN l.mode = 'period_end' THEN CASE WHEN s.canceled_at_ms < s.current_period_end_ms
                       AND NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.account_id = l.account_id AND ` + revokedAtMsSQL + ` >= ` + lockedAtMsSQL + `)
                       AND NOT EXISTS (SELECT 1 FROM plan_fee_charges WHERE plan_fee_charges.account_id = l.account_id AND tier = 'unlimited'
                             AND period_end_ms > s.canceled_at_ms AND ` + unrevokedFeeSQL + `) THEN s.canceled_at_ms END
                ELSE MAX(COALESCE(s.canceled_at_ms, 0), COALESCE((SELECT MAX(COALESCE(` + revokedAtMsSQL + `, c.period_end_ms))
                       FROM plan_fee_charges c LEFT JOIN plan_fee_revocations r ON r.charge_id = c.id
                      WHERE c.account_id = l.account_id AND c.tier = 'unlimited' AND c.period_end_ms >= ` + lockedAtMsSQL + `
                        AND (r.id IS NULL OR ` + revokedAtMsSQL + ` >= ` + lockedAtMsSQL + `)), 0))
           END, 0) AS ended_ms
      FROM plan_renewal_locks l INDEXED BY idx_plan_renewal_locks_active
      LEFT JOIN unlimited_subscriptions u ON l.plan = 'unlimited' AND u.account_id = l.account_id
            AND u.status IN (` + unlimitedLiveStatusSQL + `) AND u.status <> 'incomplete'
      LEFT JOIN unlimited_subscriptions s ON l.plan = 'unlimited' AND s.account_id = l.account_id
            AND s.stripe_subscription_id = CASE WHEN l.matched_ban_id + l.matched_lock_id > 0 THEN COALESCE((
                  SELECT x.stripe_subscription_id FROM unlimited_subscriptions x
                   WHERE x.account_id = l.account_id AND x.status = 'canceled' ORDER BY x.id DESC LIMIT 1
                ), l.stripe_subscription_id) ELSE l.stripe_subscription_id END
            AND s.status = 'canceled' AND s.canceled_at_ms >= ` + lockedAtStripeMsSQL + `
            AND EXISTS (SELECT 1 FROM unlimited_subscription_invoices i WHERE i.stripe_subscription_id = s.stripe_subscription_id AND i.charge_id > 0)
      LEFT JOIN pass_subscriptions p ON l.plan = 'pass' AND p.account_id = l.account_id
            AND p.stripe_subscription_id = CASE WHEN l.matched_ban_id + l.matched_lock_id > 0 THEN COALESCE((
                  SELECT x.stripe_subscription_id FROM pass_subscriptions x
                   WHERE x.account_id = l.account_id AND x.status <> 'incomplete' ORDER BY x.id DESC LIMIT 1
                ), l.stripe_subscription_id) ELSE l.stripe_subscription_id END
     WHERE l.released_at_utc = '' AND l.id > ?1 AND ` + lockCountsSQL + `
       AND NOT EXISTS (SELECT 1 FROM plan_renewal_locks e INDEXED BY idx_plan_renewal_locks_account
            WHERE e.account_id = l.account_id AND e.plan = l.plan AND e.released_at_utc = '' AND ` + lockCountsSQL + `
              AND ((l.mode = 'period_end' AND e.mode = 'now')
                OR (e.mode = l.mode AND e.id < l.id
                    AND ((e.stripe_subscription_id = l.stripe_subscription_id
                          AND (l.plan <> 'pass' OR l.matched_ban_id + l.matched_lock_id = 0 OR COALESCE(p.stripe_subscription_id, '') = l.stripe_subscription_id))
                         OR (e.matched_ban_id + e.matched_lock_id > 0 AND l.matched_ban_id + l.matched_lock_id > 0)
                         OR (e.source = 'operator' AND l.source = 'operator' AND (e.stripe_subscription_id = '' OR l.stripe_subscription_id = ''))
                         OR (l.plan = 'unlimited' AND e.source = 'operator' AND l.source = 'operator')
                         OR (l.plan = 'pass' AND COALESCE(p.stripe_subscription_id, '') <> ''
                             AND (e.stripe_subscription_id = p.stripe_subscription_id
                                  OR (e.matched_ban_id + e.matched_lock_id > 0
                                      AND p.stripe_subscription_id = (SELECT x.stripe_subscription_id FROM pass_subscriptions x
                                           WHERE x.account_id = l.account_id AND x.status <> 'incomplete' ORDER BY x.id DESC LIMIT 1))))))))))
 WHERE NOT ended OR ((banned OR (operator_sub_end AND unpaid AND mode = 'period_end')) AND ended_ms > 0 AND ended_ms <= ?2 AND ended_ms > ?4)
 ORDER BY id LIMIT ?3`

const (
	lockedAtMsSQL = `CAST(strftime('%s', l.locked_at_utc) AS INTEGER) * 1000`
	// Stripe's clock can be a few seconds behind ours, so a plan that a lock ended
	// can carry a time just before the lock.
	lockedAtStripeMsSQL = `(` + lockedAtMsSQL + ` - 10000)`
	revokedAtMsSQL      = `CAST(strftime('%s', r.created_at_utc) AS INTEGER) * 1000`
)

// planEndedNoticeMaxAge bounds the email about a plan that ended early, counted
// from the end: after a longer outage an operator tells the customer.
const planEndedNoticeMaxAge = 7 * 24 * time.Hour

// ListPlanNonRenewalNotices returns, by ascending id above afterID, the
// customers to email that their plan is not renewed or has ended (Mode "now",
// whatever the mode of the lock). The gateway emails each one once.
func (s *Store) ListPlanNonRenewalNotices(ctx context.Context, afterID int64, limit int, now time.Time) ([]PlanNonRenewalNotice, error) {
	if afterID < 0 || limit < 1 || limit > maxPlanNonRenewalNoticeRow {
		return nil, ErrPlanInvalidInput
	}
	rows, err := s.reader().QueryContext(ctx, planNonRenewalNoticesSQL, afterID, now.UTC().UnixMilli(), limit, now.UTC().Add(-planEndedNoticeMaxAge).UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("renewal lock: notices: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []PlanNonRenewalNotice{}
	for rows.Next() {
		var n PlanNonRenewalNotice
		var endMs int64
		if err := rows.Scan(&n.ID, &n.AccountID, &n.Tier, &n.Mode, &endMs, &n.LockedAtUTC, &n.Banned, &n.Source, &n.Reason); err != nil {
			return nil, fmt.Errorf("renewal lock: scan notice: %w", err)
		}
		if n.Mode == RenewalLockModePeriodEnd {
			n.PeriodEndUTC = lockTimeUTC(endMs)
		} else {
			n.EndedAtUTC = lockTimeUTC(endMs)
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// UnfinishedPlanStop is a plan that an active lock or ban stops, while the
// ledger still shows it renewing or, for mode "now", running.
type UnfinishedPlanStop struct {
	AccountID, Plan, Mode, StripeSubscriptionID string
}

// unfinishedPlanStopsSQL: period_end arms leave an incomplete subscription to
// its own webhook, while mode "now" ends every live subscription (including
// incomplete) and omits periods granted after the lock. A period_end arm skips
// plans already covered by an active "now" lock so one account cannot consume
// two batch slots. An unpaid subscription is unfinished even with renewal off:
// Stripe still retries its payment. The join order and the index are fixed, so
// that only active bans and locks are read, not every subscription. ?1 is now
// in ms; ?2 limits the whole list; ?3..?6 are the exclusive cursor tuple from
// the previous pass (empty ?3 starts from the beginning).
const unfinishedPlanStopsSQL = `
SELECT account_id, plan, mode, stripe_subscription_id FROM (
SELECT l.account_id AS account_id, l.plan AS plan, 'now' AS mode, COALESCE(u.stripe_subscription_id, p.stripe_subscription_id, '') AS stripe_subscription_id
  FROM plan_renewal_locks l INDEXED BY idx_plan_renewal_locks_active
  LEFT JOIN unlimited_subscriptions u ON l.plan = 'unlimited' AND u.account_id = l.account_id AND u.status IN (` + unlimitedLiveStatusSQL + `)
  LEFT JOIN pass_subscriptions p ON l.plan = 'pass' AND p.account_id = l.account_id AND p.status IN (` + passLiveStatusSQL + `)
 WHERE l.released_at_utc = '' AND l.mode = 'now'
   AND (u.id IS NOT NULL OR p.id IS NOT NULL OR (l.plan = 'unlimited' AND EXISTS (SELECT 1 FROM plan_fee_charges
        WHERE plan_fee_charges.account_id = l.account_id AND tier = 'unlimited' AND period_end_ms > ?1 AND julianday(created_at_utc) <= julianday(l.locked_at_utc) AND ` + unrevokedFeeSQL + `)))
UNION
SELECT u.account_id AS account_id, 'unlimited' AS plan, 'period_end' AS mode, u.stripe_subscription_id AS stripe_subscription_id
  FROM (SELECT account_id FROM subscription_bans WHERE released_at_utc = ''
        UNION SELECT account_id FROM plan_renewal_locks INDEXED BY idx_plan_renewal_locks_active WHERE released_at_utc = '' AND plan = 'unlimited' AND mode = 'period_end' AND ` + lockCountsSQL + `) s
  CROSS JOIN unlimited_subscriptions u ON u.account_id = s.account_id AND (u.status IN ('past_due','unpaid','paused') OR (u.status IN ('trialing','active') AND u.cancel_at_period_end = 0))
 WHERE NOT EXISTS (SELECT 1 FROM plan_renewal_locks n WHERE n.account_id = u.account_id AND n.plan = 'unlimited' AND n.mode = 'now' AND n.source = 'operator' AND n.released_at_utc = '')
UNION
SELECT p.account_id AS account_id, 'pass' AS plan, 'period_end' AS mode, p.stripe_subscription_id AS stripe_subscription_id
  FROM (SELECT account_id, '' AS sub FROM subscription_bans WHERE released_at_utc = ''
        UNION SELECT account_id, CASE source WHEN 'automatic' THEN stripe_subscription_id ELSE '' END FROM plan_renewal_locks INDEXED BY idx_plan_renewal_locks_active WHERE released_at_utc = '' AND plan = 'pass' AND mode = 'period_end' AND ` + lockCountsSQL + `) s
  CROSS JOIN pass_subscriptions p ON p.account_id = s.account_id AND s.sub IN ('', p.stripe_subscription_id) AND p.status IN (` + passLiveStatusSQL + `) AND (p.status <> 'active' OR p.cancel_at_period_end = 0)
 WHERE NOT EXISTS (SELECT 1 FROM plan_renewal_locks n WHERE n.account_id = p.account_id AND n.plan = 'pass' AND n.mode = 'now' AND n.source = 'operator' AND n.released_at_utc = '')
) stops
 WHERE (?3 = '' OR (stops.account_id, stops.plan, stops.mode, stops.stripe_subscription_id) > (?3, ?4, ?5, ?6))
 ORDER BY stops.account_id, stops.plan, stops.mode, stops.stripe_subscription_id
 LIMIT ?2`

// UnfinishedPlanStops lists the plans whose stop still has to be repeated,
// because Stripe or the ledger failed.
func (s *Store) UnfinishedPlanStops(ctx context.Context, limit int, now time.Time) ([]UnfinishedPlanStop, error) {
	return s.UnfinishedPlanStopsAfter(ctx, UnfinishedPlanStop{}, limit, now)
}

// UnfinishedPlanStopsAfter lists unfinished plan stops strictly after the
// cursor tuple in deterministic order, so stuck stops past limit cannot starve
// later accounts.
func (s *Store) UnfinishedPlanStopsAfter(ctx context.Context, after UnfinishedPlanStop, limit int, now time.Time) ([]UnfinishedPlanStop, error) {
	rows, err := s.db.QueryContext(ctx, unfinishedPlanStopsSQL, now.UTC().UnixMilli(), limit, after.AccountID, after.Plan, after.Mode, after.StripeSubscriptionID)
	if err != nil {
		return nil, fmt.Errorf("renewal lock: unfinished: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []UnfinishedPlanStop
	for rows.Next() {
		var u UnfinishedPlanStop
		if err := rows.Scan(&u.AccountID, &u.Plan, &u.Mode, &u.StripeSubscriptionID); err != nil {
			return nil, fmt.Errorf("renewal lock: scan unfinished: %w", err)
		}
		out = append(out, u)
	}
	return out, rows.Err()
}
