package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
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

// Rows are never deleted: a lifted ban is the audit trail.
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
	BannedAtUTC   string `json:"banned_at_utc"`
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

// subscriptionsAllowedQ is the one check of every path that starts, resumes or
// extends a plan: nil, ErrSubscriptionsUnavailable, or a lookup error on which
// callers must not sell. A new kind of match goes here.
func subscriptionsAllowedQ(ctx context.Context, q allowanceDB, accountID string) error {
	banned, err := hasRow(ctx, q, "subscription ban", `SELECT EXISTS(SELECT 1 FROM subscription_bans WHERE account_id = ? AND released_at_utc = '')`, accountID)
	if err != nil {
		return err
	}
	if banned {
		return ErrSubscriptionsUnavailable
	}
	return nil
}

// SubscriptionsAllowed is subscriptionsAllowedQ for callers outside a
// transaction.
func (s *Store) SubscriptionsAllowed(ctx context.Context, accountID string) error {
	return subscriptionsAllowedQ(ctx, s.db, strings.TrimSpace(accountID))
}

// BanSubscriptions refuses every plan to the account from now on. It is a no-op
// (changed=false) when it is already banned. It ends no running plan:
// prepaid.Service.BanSubscriptions does both.
func (s *Store) BanSubscriptions(ctx context.Context, accountID, note string, now time.Time) (changed bool, err error) {
	accountID, note = strings.TrimSpace(accountID), strings.TrimSpace(note)
	if accountID == "" || !validAccountFreezeNote(note) {
		return false, ErrPlanInvalidInput
	}
	return s.changeRenewalLock(ctx, `
INSERT INTO subscription_bans (account_id, note, banned_at_utc) VALUES (?, ?, ?)
ON CONFLICT DO NOTHING`, accountID, note, now.UTC().Format(time.RFC3339Nano))
}

// UnbanSubscriptions lifts the ban and the operator locks of the account's
// plans, so it can subscribe again. It turns no renewal back on.
func (s *Store) UnbanSubscriptions(ctx context.Context, accountID, note string, now time.Time) (changed bool, err error) {
	accountID, note = strings.TrimSpace(accountID), strings.TrimSpace(note)
	if accountID == "" || !validAccountFreezeNote(note) {
		return false, ErrPlanInvalidInput
	}
	at := now.UTC().Format(time.RFC3339Nano)
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		for _, q := range []string{
			`UPDATE subscription_bans SET released_at_utc = ?, release_note = ? WHERE account_id = ? AND released_at_utc = ''`,
			`UPDATE plan_renewal_locks SET released_at_utc = ?, release_note = ? WHERE account_id = ? AND released_at_utc = '' AND source = 'operator'`,
		} {
			res, err := conn.ExecContext(ctx, q, at, note, accountID)
			if err != nil {
				return fmt.Errorf("subscription ban: release: %w", err)
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			changed = changed || n > 0
		}
		return nil
	})
	return changed, err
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
