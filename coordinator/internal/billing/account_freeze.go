package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Account freezes (SPEC-005 §2.1f). A freeze stops an account from spending
// prepaid credits and from paying by card. It moves no money. It is kept apart
// from prepaid_stripe_customers.dispute_frozen, which a won dispute clears and
// which only exists for accounts with a Stripe customer.

const (
	// AccountFreezeSourceOperator is a freeze set by hand.
	AccountFreezeSourceOperator = "operator"
	// AccountFreezeSourceFraudWarning is a freeze set by a Stripe
	// radar.early_fraud_warning.created event.
	AccountFreezeSourceFraudWarning = "early_fraud_warning"

	accountFreezeMaxNote = 500
	accountFreezeMaxRows = 200
)

// Rows are never deleted: a released freeze is the audit trail, and it keeps a
// redelivered warning from freezing the account again.
const accountFreezeSchema = `
CREATE TABLE IF NOT EXISTS account_freezes (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL CHECK(account_id <> ''),
    source TEXT NOT NULL CHECK(source IN ('operator', 'early_fraud_warning')),
    warning_id TEXT NOT NULL DEFAULT '',
    payment_intent_id TEXT NOT NULL DEFAULT '',
    note TEXT NOT NULL DEFAULT '',
    frozen_at_utc TEXT NOT NULL,
    released_at_utc TEXT NOT NULL DEFAULT '',
    release_note TEXT NOT NULL DEFAULT '',
    CHECK((source = 'early_fraud_warning') = (warning_id <> ''))
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_account_freezes_warning ON account_freezes(warning_id) WHERE warning_id <> '';
CREATE UNIQUE INDEX IF NOT EXISTS idx_account_freezes_operator ON account_freezes(account_id) WHERE source = 'operator' AND released_at_utc = '';
CREATE INDEX IF NOT EXISTS idx_account_freezes_active ON account_freezes(account_id) WHERE released_at_utc = '';
CREATE INDEX IF NOT EXISTS idx_account_freezes_account ON account_freezes(account_id, id);
CREATE TRIGGER IF NOT EXISTS account_freezes_no_delete
BEFORE DELETE ON account_freezes BEGIN SELECT RAISE(ABORT, 'account_freezes is append-only'); END;
CREATE TRIGGER IF NOT EXISTS account_freezes_release_once
BEFORE UPDATE ON account_freezes
WHEN OLD.released_at_utc <> '' OR NEW.released_at_utc = '' OR NEW.id <> OLD.id OR NEW.account_id <> OLD.account_id
  OR NEW.source <> OLD.source OR NEW.warning_id <> OLD.warning_id OR NEW.payment_intent_id <> OLD.payment_intent_id
  OR NEW.note <> OLD.note OR NEW.frozen_at_utc <> OLD.frozen_at_utc
BEGIN SELECT RAISE(ABORT, 'account_freezes rows only change by one release'); END;
`

// AccountFreeze is one freeze; it is active while ReleasedAtUTC is empty.
type AccountFreeze struct {
	ID              int64  `json:"id"`
	AccountID       string `json:"account_id"`
	Source          string `json:"source"`
	WarningID       string `json:"warning_id,omitempty"`
	PaymentIntentID string `json:"payment_intent_id,omitempty"`
	Note            string `json:"note,omitempty"`
	FrozenAtUTC     string `json:"frozen_at_utc"`
	ReleasedAtUTC   string `json:"released_at_utc,omitempty"`
	ReleaseNote     string `json:"release_note,omitempty"`
}

// AccountFreezeStatus is an account's freeze state for the operator.
type AccountFreezeStatus struct {
	AccountID string `json:"account_id"`
	// Frozen reports an active account freeze, or a closed account.
	Frozen bool `json:"frozen"`
	// Closed reports that the account was deleted. It is permanent.
	Closed bool `json:"closed"`
	// SpendBlocked also covers an open dispute or an owed clawback, which
	// releasing a freeze does not clear.
	SpendBlocked bool `json:"spend_blocked"`
	// UnspentPaidCredits is the unspent paid balance (1 USD = 1,000,000), so
	// the operator can see the account ID is the intended one.
	UnspentPaidCredits int64 `json:"unspent_paid_credits"`
	// LiveCardSubscription is a card subscription that a freeze does not
	// cancel: Stripe keeps renewing it until it is canceled.
	LiveCardSubscription bool            `json:"live_card_subscription"`
	Freezes              []AccountFreeze `json:"freezes"`
}

func (s *Store) ensureAccountFreezeTables(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, accountFreezeSchema); err != nil {
		return fmt.Errorf("account freeze schema: %w", err)
	}
	return nil
}

// accountFrozenSQL is true while account ?1 is frozen or closed (SPEC-005
// §2.1i): a closed account is blocked everywhere a frozen one is.
const accountFrozenSQL = `(EXISTS(SELECT 1 FROM account_freezes WHERE account_id = ?1 AND released_at_utc = '')
    OR EXISTS(SELECT 1 FROM account_closures WHERE account_id = ?1))`

func accountFrozenQ(ctx context.Context, q allowanceDB, accountID string) (bool, error) {
	var frozen bool
	if err := q.QueryRowContext(ctx, `SELECT `+accountFrozenSQL, accountID).Scan(&frozen); err != nil {
		return false, fmt.Errorf("account freeze: lookup: %w", err)
	}
	return frozen, nil
}

// AccountFrozen reports whether the account has an active freeze or is closed.
func (s *Store) AccountFrozen(ctx context.Context, accountID string) (bool, error) {
	return accountFrozenQ(ctx, s.db, strings.TrimSpace(accountID))
}

func validAccountFreezeNote(note string) bool {
	return note != "" && utf8.ValidString(note) && utf8.RuneCountInString(note) <= accountFreezeMaxNote &&
		!strings.ContainsFunc(note, unicode.IsControl)
}

// FreezeAccount sets an operator freeze. It is a no-op (changed=false) when
// one is already active.
func (s *Store) FreezeAccount(ctx context.Context, accountID, note string, now time.Time) (changed bool, err error) {
	accountID, note = strings.TrimSpace(accountID), strings.TrimSpace(note)
	if accountID == "" || !validAccountFreezeNote(note) {
		return false, ErrPrepaidInvalid
	}
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `
INSERT INTO account_freezes (account_id, source, note, frozen_at_utc) VALUES (?, 'operator', ?, ?)
ON CONFLICT DO NOTHING`, accountID, note, now.UTC().Format(time.RFC3339Nano))
		if err != nil {
			return fmt.Errorf("account freeze: insert: %w", err)
		}
		n, err := res.RowsAffected()
		changed = n > 0
		return err
	})
	return changed, err
}

// UnfreezeAccount releases the account's active freezes and returns how many
// it released. maxFreezeID > 0 keeps freezes newer than that ID, so a warning
// the operator has not seen is not released; 0 releases all. Disputes and owed
// clawbacks still block the account.
func (s *Store) UnfreezeAccount(ctx context.Context, accountID, note string, maxFreezeID int64, now time.Time) (released int64, err error) {
	accountID, note = strings.TrimSpace(accountID), strings.TrimSpace(note)
	if accountID == "" || maxFreezeID < 0 || !validAccountFreezeNote(note) {
		return 0, ErrPrepaidInvalid
	}
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		res, err := conn.ExecContext(ctx, `
UPDATE account_freezes SET released_at_utc = ?, release_note = ?
 WHERE account_id = ? AND released_at_utc = '' AND (? = 0 OR id <= ?)`, now.UTC().Format(time.RFC3339Nano), note, accountID, maxFreezeID, maxFreezeID)
		if err != nil {
			return fmt.Errorf("account freeze: release: %w", err)
		}
		released, err = res.RowsAffected()
		return err
	})
	return released, err
}

// FreezeOnFraudWarning freezes the account that made the warned payment (a
// top-up or an Unlimited subscription invoice). It is idempotent on the
// warning ID, so a redelivery after a release does not freeze again; frozen is
// the account's state afterwards. ErrStripePaymentNotFound means the payment
// is not recorded yet.
func (s *Store) FreezeOnFraudWarning(ctx context.Context, warningID, paymentIntentID, fraudType string, now time.Time) (accountID string, frozen bool, err error) {
	warningID, paymentIntentID = strings.TrimSpace(warningID), strings.TrimSpace(paymentIntentID)
	if warningID == "" || paymentIntentID == "" {
		return "", false, ErrPrepaidInvalid
	}
	note := strings.TrimSpace(fraudType)
	if !validAccountFreezeNote(note) {
		note = ""
	}
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		err := conn.QueryRowContext(ctx, `
SELECT account_id FROM prepaid_stripe_payments WHERE payment_intent_id = ?1
UNION ALL
SELECT account_id FROM unlimited_subscription_invoices WHERE payment_intent_id = ?1
UNION ALL
SELECT account_id FROM pass_subscription_invoices WHERE payment_intent_id = ?1
LIMIT 1`, paymentIntentID).Scan(&accountID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrStripePaymentNotFound
		}
		if err != nil {
			return fmt.Errorf("account freeze: lookup warned payment: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO account_freezes (account_id, source, warning_id, payment_intent_id, note, frozen_at_utc)
VALUES (?, 'early_fraud_warning', ?, ?, ?, ?)
ON CONFLICT DO NOTHING`, accountID, warningID, paymentIntentID, note, now.UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("account freeze: insert warning: %w", err)
		}
		frozen, err = accountFrozenQ(ctx, conn, accountID)
		return err
	})
	if err != nil {
		return "", false, err
	}
	return accountID, frozen, nil
}

// AccountFreezeStatusFor returns the account's freeze state and its newest
// freezes, released ones included.
func (s *Store) AccountFreezeStatusFor(ctx context.Context, accountID string) (AccountFreezeStatus, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return AccountFreezeStatus{}, ErrPrepaidInvalid
	}
	bal, err := prepaidBalance(ctx, s.db, accountID)
	if err != nil {
		return AccountFreezeStatus{}, err
	}
	out := AccountFreezeStatus{
		AccountID: accountID, Frozen: bal.AccountFrozen, SpendBlocked: bal.StripeBlocked(),
		UnspentPaidCredits: bal.RawUSDCAvailable(),
	}
	if out.Closed, err = accountClosedQ(ctx, s.db, accountID); err != nil {
		return AccountFreezeStatus{}, err
	}
	if out.LiveCardSubscription, err = liveCardSubscriptionQ(ctx, s.db, accountID); err != nil {
		return AccountFreezeStatus{}, err
	}
	out.Freezes, err = s.listAccountFreezes(ctx, `WHERE account_id = ?`, accountID)
	return out, err
}

// liveCardSubscriptionQ reports a card subscription Stripe will renew.
func liveCardSubscriptionQ(ctx context.Context, q allowanceDB, accountID string) (bool, error) {
	return hasRow(ctx, q, "live card subscription", `SELECT EXISTS(SELECT 1 FROM unlimited_subscriptions WHERE account_id = ? AND cancel_at_period_end = 0 AND status IN (`+unlimitedLiveStatusSQL+`))`, accountID)
}

// ActiveAccountFreezes lists the newest active freezes of all accounts.
func (s *Store) ActiveAccountFreezes(ctx context.Context) ([]AccountFreeze, error) {
	return s.listAccountFreezes(ctx, `WHERE released_at_utc = ''`)
}

func (s *Store) listAccountFreezes(ctx context.Context, where string, args ...any) ([]AccountFreeze, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, account_id, source, warning_id, payment_intent_id, note, frozen_at_utc, released_at_utc, release_note
  FROM account_freezes `+where+` ORDER BY id DESC LIMIT ?`, append(args, accountFreezeMaxRows)...)
	if err != nil {
		return nil, fmt.Errorf("account freeze: list: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []AccountFreeze{}
	for rows.Next() {
		var f AccountFreeze
		if err := rows.Scan(&f.ID, &f.AccountID, &f.Source, &f.WarningID, &f.PaymentIntentID, &f.Note, &f.FrozenAtUTC, &f.ReleasedAtUTC, &f.ReleaseNote); err != nil {
			return nil, fmt.Errorf("account freeze: scan: %w", err)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}
