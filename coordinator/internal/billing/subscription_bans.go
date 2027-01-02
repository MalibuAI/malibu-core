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

// Subscription bans (SPEC-005 §2.1k). An operator switches subscriptions off
// for an account: it can neither start, resume nor extend one until an operator
// lifts the ban. Pay as you go keeps working; a card block (§2.1g) or a freeze
// (§2.1f) stops that.

// ErrSubscriptionsUnavailable refuses every plan to a banned account.
var ErrSubscriptionsUnavailable = errors.New("plans: subscriptions are switched off for the account")

// API code and customer-facing message of ErrSubscriptionsUnavailable.
const (
	SubscriptionsUnavailableCode    = "subscriptions_unavailable"
	SubscriptionsUnavailableMessage = "Subscriptions are not available for this account. Questions: team@malibu.tech"
)

const subscriptionBanMaxRows = 200

// Rows are never deleted or replaced: a lifted ban is the audit trail. An insert
// for an account with an active ban is ignored without an error: a writer must
// check the row count.
const subscriptionBanSchema = `
CREATE TABLE IF NOT EXISTS subscription_bans (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL CHECK(account_id <> ''),
    note TEXT NOT NULL CHECK(note <> ''),
    banned_at_utc TEXT NOT NULL,
    released_at_utc TEXT NOT NULL DEFAULT '',
    release_note TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_subscription_bans_active ON subscription_bans(account_id) WHERE released_at_utc = '';
CREATE INDEX IF NOT EXISTS idx_subscription_bans_account ON subscription_bans(account_id, id);
CREATE TRIGGER IF NOT EXISTS subscription_bans_no_delete
BEFORE DELETE ON subscription_bans BEGIN SELECT RAISE(ABORT, 'subscription_bans is append-only'); END;
CREATE TRIGGER IF NOT EXISTS subscription_bans_no_replace
BEFORE INSERT ON subscription_bans BEGIN
  SELECT RAISE(ABORT, 'subscription_bans is append-only') WHERE EXISTS (SELECT 1 FROM subscription_bans WHERE id = NEW.id);
  SELECT RAISE(IGNORE) WHERE NEW.released_at_utc = '' AND EXISTS (SELECT 1 FROM subscription_bans WHERE released_at_utc = '' AND account_id = NEW.account_id);
END;
CREATE TRIGGER IF NOT EXISTS subscription_bans_release_once
BEFORE UPDATE ON subscription_bans
WHEN OLD.released_at_utc <> '' OR NEW.released_at_utc = '' OR NEW.id <> OLD.id OR NEW.account_id <> OLD.account_id
  OR NEW.note <> OLD.note OR NEW.banned_at_utc <> OLD.banned_at_utc
BEGIN SELECT RAISE(ABORT, 'subscription_bans rows only change by one release'); END;
`

// SubscriptionBan is one ban; it is active while ReleasedAtUTC is empty.
type SubscriptionBan struct {
	ID            int64  `json:"id"`
	AccountID     string `json:"account_id"`
	Note          string `json:"note"`
	BannedAtUTC   string `json:"refused_at_utc"`
	ReleasedAtUTC string `json:"released_at_utc,omitempty"`
	ReleaseNote   string `json:"release_note,omitempty"`
}

// PlanRefusal returns the API code and message when err says that the account
// may not have a plan, whatever the customer changes in the request.
func PlanRefusal(err error) (code, message string, ok bool) {
	switch {
	case errors.Is(err, ErrSubscriptionsUnavailable):
		return SubscriptionsUnavailableCode, SubscriptionsUnavailableMessage, true
	case errors.Is(err, ErrPlanNotRenewed):
		return PlanNotRenewedCode, PlanNotRenewedMessage, true
	}
	return "", "", false
}

const (
	subscriptionBanSQL = `SELECT EXISTS(SELECT 1 FROM subscription_bans WHERE account_id = ? AND released_at_utc = '')`
	// activeBanIDSQL is the active ban of account ?1.
	activeBanIDSQL = `SELECT id FROM subscription_bans WHERE account_id = ?1 AND released_at_utc = ''`

	releaseBanLocksSQL = `UPDATE plan_renewal_locks SET released_at_utc = ?2, release_note = ?3
 WHERE account_id = ?1 AND released_at_utc = '' AND ban_id = (` + activeBanIDSQL + `)`
	releaseBanSQL = `UPDATE subscription_bans SET released_at_utc = ?2, release_note = ?3 WHERE account_id = ?1 AND released_at_utc = ''`
)

// subscriptionsBannedQ reports a ban of this account itself.
func subscriptionsBannedQ(ctx context.Context, q allowanceDB, accountID string) (bool, error) {
	return hasRow(ctx, q, "subscription ban", subscriptionBanSQL, accountID)
}

// subscriptionsAllowedQ is the one check of every path that starts, resumes or
// extends a plan: nil, ErrSubscriptionsUnavailable, or a lookup error on which
// callers must not sell. An account that shares a card or a sign-in with a
// banned one is refused too (subscription_ban_matches.go).
func subscriptionsAllowedQ(ctx context.Context, q allowanceDB, accountID string) error {
	banned, err := subscriptionsBannedQ(ctx, q, accountID)
	if err == nil && !banned {
		banned, err = subscriptionBanMatchedQ(ctx, q, accountID)
	}
	if err != nil {
		return err
	}
	if banned {
		return ErrSubscriptionsUnavailable
	}
	return nil
}

// PlanLock is an operator lock to record with a ban.
type PlanLock struct{ Plan, Mode, StripeSubscriptionID string }

// BanSubscriptions refuses every plan to the account from now on and records the
// locks of its running plans in the same transaction, so a crash never leaves a
// ban that forgot how its plans end. It is a no-op (changed=false) when all of
// it is there already. It changes nothing in Stripe.
func (s *Store) BanSubscriptions(ctx context.Context, accountID, note string, now time.Time, locks ...PlanLock) (changed bool, err error) {
	_, changed, err = s.BanSubscriptionsWithID(ctx, accountID, note, now, locks...)
	return changed, err
}

// BanSubscriptionsWithID is BanSubscriptions and also returns the active ban's
// id, so callers that inspect plans again after the transaction only lock them
// while that exact ban is still active.
func (s *Store) BanSubscriptionsWithID(ctx context.Context, accountID, note string, now time.Time, locks ...PlanLock) (banID int64, changed bool, err error) {
	accountID, note = strings.TrimSpace(accountID), strings.TrimSpace(note)
	if accountID == "" || !validAccountFreezeNote(note) {
		return 0, false, ErrPlanInvalidInput
	}
	at := now.UTC().Format(time.RFC3339Nano)
	var rows int64
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		write := func(query string, args ...any) error {
			res, err := conn.ExecContext(ctx, query, args...)
			if err != nil {
				return fmt.Errorf("subscription ban: %w", err)
			}
			n, err := res.RowsAffected()
			rows += n
			return err
		}
		if err := write(`
INSERT INTO subscription_bans (account_id, note, banned_at_utc) VALUES (?, ?, ?)
ON CONFLICT DO NOTHING`, accountID, note, at); err != nil {
			return err
		}
		if err := conn.QueryRowContext(ctx, activeBanIDSQL, accountID).Scan(&banID); err != nil {
			return fmt.Errorf("subscription ban: read active id: %w", err)
		}
		for _, l := range locks {
			if err := write(insertRenewalLockSQL, accountID, l.Plan, RenewalLockSourceOperator, l.Mode, l.StripeSubscriptionID, note, at); err != nil {
				return err
			}
		}
		if err := refreshBanCardsTx(ctx, conn, accountID, at); err != nil {
			return err
		}
		return refreshBanLockMatchesForAccountTx(ctx, conn, accountID, now)
	})
	return banID, rows > 0 && err == nil, err
}

// UnbanSubscriptions lifts the active ban and the plan locks that came with it,
// here and on matched accounts.
// A lock from before the ban stays until UnlockPlanRenewal releases it, and so
// does every lock when the account is not banned. It turns no renewal back on.
func (s *Store) UnbanSubscriptions(ctx context.Context, accountID, note string, now time.Time) (changed bool, err error) {
	accountID, note = strings.TrimSpace(accountID), strings.TrimSpace(note)
	if accountID == "" || !validAccountFreezeNote(note) {
		return false, ErrPlanInvalidInput
	}
	at := now.UTC().Format(time.RFC3339Nano)
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, releaseBanLocksSQL, accountID, at, note); err != nil {
			return fmt.Errorf("subscription ban: release locks: %w", err)
		}
		res, err := conn.ExecContext(ctx, releaseBanSQL, accountID, at, note)
		if err != nil {
			return fmt.Errorf("subscription ban: release: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		changed = n > 0
		if err := releaseMatchLocksTx(ctx, conn, at, note); err != nil {
			return err
		}
		// What identified the owner is not needed any more. A card on the Radar
		// list goes after it is taken off that list.
		return txExec(ctx, conn, "forget released ban", `
DELETE FROM subscription_ban_signals WHERE radar_list_id = '' AND ban_id IN (SELECT id FROM subscription_bans WHERE account_id = ? AND released_at_utc <> '')`, accountID)
	})
	return changed, err
}

// ErrAllSubscriptionsRefused: one plan cannot be refused or allowed by itself
// while every plan is refused (a subscription ban is active).
var ErrAllSubscriptionsRefused = errors.New("billing: all subscriptions are refused")

// PlanRefusalAll stands for a refusal of every plan, which is a subscription ban.
const PlanRefusalAll = "all"

// SubscriptionRefusal is one active refusal that staff decided: of every plan
// (a subscription ban) or of one plan (an operator lock without a ban).
type SubscriptionRefusal struct {
	AccountID    string `json:"account_id"`
	Plan         string `json:"plan"` // all, pass or unlimited
	Note         string `json:"note"`
	RefusedAtUTC string `json:"refused_at_utc"`
}

// refusedPlanLockSQL is an active refusal of one plan by staff.
const refusedPlanLockSQL = `released_at_utc = '' AND source = 'operator' AND ban_id = 0 AND matched_ban_id = 0 AND matched_lock_id = 0`

const refusePlanSQL = `
INSERT INTO plan_renewal_locks (account_id, plan, source, mode, stripe_subscription_id, note, locked_at_utc)
VALUES (?1, ?2, 'operator', 'period_end', COALESCE(CASE ?2
  WHEN 'pass' THEN (SELECT stripe_subscription_id FROM pass_subscriptions WHERE account_id = ?1 AND status IN (` + passLiveStatusSQL + `) ORDER BY id DESC LIMIT 1)
  ELSE (SELECT stripe_subscription_id FROM unlimited_subscriptions WHERE account_id = ?1 AND status IN (` + unlimitedLiveStatusSQL + `) AND status <> 'incomplete' ORDER BY id DESC LIMIT 1)
END, ''), ?3, ?4)
ON CONFLICT DO NOTHING`

// noBanQ is ErrAllSubscriptionsRefused while the account has an active ban.
func noBanQ(ctx context.Context, q allowanceDB, accountID string) error {
	banned, err := subscriptionsBannedQ(ctx, q, accountID)
	if err == nil && banned {
		err = ErrAllSubscriptionsRefused
	}
	return err
}

// RefusePlan refuses one plan to the account, whether or not it runs, and is a
// no-op (changed=false) when that is done already. It changes nothing in Stripe.
// The running subscription is looked up in the same transaction, so a purchase
// that completes meanwhile is either named by the lock or refused by it.
func (s *Store) RefusePlan(ctx context.Context, accountID, plan, note string, now time.Time) (changed bool, err error) {
	accountID, note = strings.TrimSpace(accountID), strings.TrimSpace(note)
	if accountID == "" || !ValidRenewalLockPlan(plan) || !validAccountFreezeNote(note) {
		return false, ErrPlanInvalidInput
	}
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if err := noBanQ(ctx, conn, accountID); err != nil {
			return err
		}
		at := now.UTC().Format(time.RFC3339Nano)
		if plan == RenewalLockPlanPass {
			if err := replaceNonstopLockTx(ctx, conn, accountID, at); err != nil {
				return err
			}
		}
		res, err := conn.ExecContext(ctx, refusePlanSQL, accountID, plan, note, at)
		if err != nil {
			return fmt.Errorf("subscription refusal: %w", err)
		}
		n, err := res.RowsAffected()
		if changed = n > 0; err != nil || !changed {
			return err
		}
		return refreshPlanLockMatchesForAccountTx(ctx, conn, accountID, now)
	})
	return changed && err == nil, err
}

// ActiveSubscriptionRefusals lists the newest active refusals of all accounts.
func (s *Store) ActiveSubscriptionRefusals(ctx context.Context) ([]SubscriptionRefusal, error) {
	bans, err := s.ActiveSubscriptionBans(ctx)
	if err != nil {
		return nil, err
	}
	locks, err := s.listRenewalLocks(ctx, `WHERE `+refusedPlanLockSQL)
	if err != nil {
		return nil, err
	}
	out := make([]SubscriptionRefusal, 0, len(bans)+len(locks))
	for _, b := range bans {
		out = append(out, SubscriptionRefusal{b.AccountID, PlanRefusalAll, b.Note, b.BannedAtUTC})
	}
	for _, l := range locks {
		out = append(out, SubscriptionRefusal{l.AccountID, l.Plan, l.Note, l.LockedAtUTC})
	}
	slices.SortStableFunc(out, func(a, b SubscriptionRefusal) int {
		at, _ := time.Parse(time.RFC3339Nano, a.RefusedAtUTC)
		bt, _ := time.Parse(time.RFC3339Nano, b.RefusedAtUTC)
		return bt.Compare(at)
	})
	return out[:min(len(out), subscriptionBanMaxRows)], nil
}

// ActiveSubscriptionBans lists the newest active bans of all accounts.
func (s *Store) ActiveSubscriptionBans(ctx context.Context) ([]SubscriptionBan, error) {
	return s.listSubscriptionBans(ctx, `WHERE released_at_utc = ''`)
}

func (s *Store) listSubscriptionBans(ctx context.Context, where string, args ...any) ([]SubscriptionBan, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, account_id, note, banned_at_utc, released_at_utc, release_note
  FROM subscription_bans `+where+` ORDER BY id DESC LIMIT ?`, append(args, subscriptionBanMaxRows)...)
	if err != nil {
		return nil, fmt.Errorf("subscription ban: list: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []SubscriptionBan{}
	for rows.Next() {
		var b SubscriptionBan
		if err := rows.Scan(&b.ID, &b.AccountID, &b.Note, &b.BannedAtUTC, &b.ReleasedAtUTC, &b.ReleaseNote); err != nil {
			return nil, fmt.Errorf("subscription ban: scan: %w", err)
		}
		out = append(out, b)
	}
	return out, rows.Err()
}
