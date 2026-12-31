package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Account card blocks (SPEC-005 §2.1g). A card block turns off card payments
// for one account: it can still spend its balance and top up with crypto.
// An account freeze (account_freeze.go) also stops spending.

// ErrStripeCardsDisabled means an operator turned card payments off for the
// account. Unlike ErrStripeAccountFrozen, crypto top-ups and spending work.
var ErrStripeCardsDisabled = errors.New("prepaid: card payments disabled for account")

// accountCardBlockMaxRows bounds operator history and active block listings.
const accountCardBlockMaxRows = 200

// Rows are never deleted: a released block is the audit trail.
const accountCardBlockSchema = `
CREATE TABLE IF NOT EXISTS account_card_blocks (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL CHECK(account_id <> ''),
    note TEXT NOT NULL CHECK(note <> ''),
    blocked_at_utc TEXT NOT NULL,
    released_at_utc TEXT NOT NULL DEFAULT '',
    release_note TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_account_card_blocks_active ON account_card_blocks(account_id) WHERE released_at_utc = '';
CREATE INDEX IF NOT EXISTS idx_account_card_blocks_account ON account_card_blocks(account_id, id);
CREATE TRIGGER IF NOT EXISTS account_card_blocks_no_delete
BEFORE DELETE ON account_card_blocks BEGIN SELECT RAISE(ABORT, 'account_card_blocks is append-only'); END;
CREATE TRIGGER IF NOT EXISTS account_card_blocks_release_once
BEFORE UPDATE ON account_card_blocks
WHEN OLD.released_at_utc <> '' OR NEW.released_at_utc = '' OR NEW.id <> OLD.id OR NEW.account_id <> OLD.account_id
  OR NEW.note <> OLD.note OR NEW.blocked_at_utc <> OLD.blocked_at_utc
BEGIN SELECT RAISE(ABORT, 'account_card_blocks rows only change by one release'); END;
`

// AccountCardBlock is one card block; it is active while ReleasedAtUTC is empty.
type AccountCardBlock struct {
	ID            int64  `json:"id"`
	AccountID     string `json:"account_id"`
	Note          string `json:"note"`
	BlockedAtUTC  string `json:"blocked_at_utc"`
	ReleasedAtUTC string `json:"released_at_utc,omitempty"`
	ReleaseNote   string `json:"release_note,omitempty"`
}

// AccountCardBlockStatus is an account's card block state for the operator.
type AccountCardBlockStatus struct {
	AccountID    string `json:"account_id"`
	CardsBlocked bool   `json:"cards_blocked"`
	// AccountKnown is false when the account never had a balance or a Stripe
	// customer, which usually means a mistyped ID.
	AccountKnown bool `json:"account_known"`
	// Closed reports a closed account (SPEC-005 §2.1i), which pays by card no
	// more, whatever the blocks say.
	Closed bool `json:"closed"`
	// SpendBlocked is an open dispute, owed clawback or freeze: the account
	// cannot spend, crypto top-ups included. Only card payments pay off
	// ClawbackOwedCredits.
	SpendBlocked        bool  `json:"spend_blocked"`
	ClawbackOwedCredits int64 `json:"clawback_owed_credits"`
	// UnspentPaidCredits is the unspent paid balance (1 USD = 1,000,000), so
	// the operator can see the account ID is the intended one.
	UnspentPaidCredits int64 `json:"unspent_paid_credits"`
	// LiveCardSubscription is a card subscription that a block does not
	// cancel: Stripe keeps renewing it until it is canceled.
	LiveCardSubscription bool `json:"live_card_subscription"`
	// CardSubscriptionEnding is a card subscription set to cancel at its
	// period end; until then it still exists in Stripe.
	CardSubscriptionEnding bool               `json:"card_subscription_ending"`
	Blocks                 []AccountCardBlock `json:"blocks"`
}

func (s *Store) ensureAccountCardBlockTables(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, accountCardBlockSchema); err != nil {
		return fmt.Errorf("account card block schema: %w", err)
	}
	return nil
}

func accountCardsBlockedQ(ctx context.Context, q allowanceDB, accountID string) (bool, error) {
	return hasRow(ctx, q, "account card block", `SELECT EXISTS(SELECT 1 FROM account_card_blocks WHERE account_id = ? AND released_at_utc = '')`, accountID)
}

// cardPaymentsAllowedQ is the single operator gate for charging a card: nil,
// ErrStripeAccountFrozen, ErrStripeCardsDisabled, or a lookup error, on which
// callers must not charge. Disputes are checked by the callers.
// PatchAutoRechargeSettings, ClaimDueAutoRecharges, and MarkAutoRechargeSent
// apply the same two states inside their own transactions: a new kind of block
// goes there too.
func cardPaymentsAllowedQ(ctx context.Context, q allowanceDB, accountID string) error {
	if frozen, err := accountFrozenQ(ctx, q, accountID); err != nil {
		return err
	} else if frozen {
		return ErrStripeAccountFrozen
	}
	if blocked, err := accountCardsBlockedQ(ctx, q, accountID); err != nil {
		return err
	} else if blocked {
		return ErrStripeCardsDisabled
	}
	return nil
}

// CardPaymentsAllowed returns nil when neither an account freeze nor a card
// block stops card payments, see cardPaymentsAllowedQ.
func (s *Store) CardPaymentsAllowed(ctx context.Context, accountID string) error {
	return cardPaymentsAllowedQ(ctx, s.db, strings.TrimSpace(accountID))
}

// AccountCardsBlocked reports whether the account has an active card block.
func (s *Store) AccountCardsBlocked(ctx context.Context, accountID string) (bool, error) {
	return accountCardsBlockedQ(ctx, s.db, strings.TrimSpace(accountID))
}

// blockAccountCardsTx is the canonical owner helper for activating an account
// card block inside an existing write transaction (no-op if already blocked).
func blockAccountCardsTx(ctx context.Context, conn *sql.Conn, accountID, note string, now time.Time) (bool, error) {
	res, err := conn.ExecContext(ctx, `
INSERT INTO account_card_blocks (blocked_at_utc, note, account_id) VALUES (?, ?, ?)
ON CONFLICT DO NOTHING`, now.UTC().Format(time.RFC3339Nano), note, accountID)
	if err != nil {
		return false, fmt.Errorf("account card block: insert: %w", err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// BlockAccountCards turns card payments off for the account. It is a no-op
// (changed=false) when they are already off.
func (s *Store) BlockAccountCards(ctx context.Context, accountID, note string, now time.Time) (changed bool, err error) {
	accountID, note = strings.TrimSpace(accountID), strings.TrimSpace(note)
	if accountID == "" || !validAccountFreezeNote(note) {
		return false, ErrPrepaidInvalid
	}
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var bErr error
		changed, bErr = blockAccountCardsTx(ctx, conn, accountID, note, now)
		return bErr
	})
	return changed, err
}

// UnblockAccountCards turns card payments back on. Active reseller accounts
// cannot have their Stripe card block removed.
func (s *Store) UnblockAccountCards(ctx context.Context, accountID, note string, now time.Time) (changed bool, err error) {
	accountID, note = strings.TrimSpace(accountID), strings.TrimSpace(note)
	if accountID == "" || !validAccountFreezeNote(note) {
		return false, ErrPrepaidInvalid
	}
	err = s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		if isReseller, rErr := isResellerAccountTx(ctx, conn, accountID); rErr != nil {
			return rErr
		} else if isReseller {
			return ErrStripeCardsDisabled
		}
		res, err := conn.ExecContext(ctx, `
UPDATE account_card_blocks SET released_at_utc = ?, release_note = ?
 WHERE account_id = ? AND released_at_utc = ''`, now.UTC().Format(time.RFC3339Nano), note, accountID)
		if err != nil {
			return fmt.Errorf("account card block: change: %w", err)
		}
		n, err := res.RowsAffected()
		changed = n > 0
		return err
	})
	return changed, err
}

// AccountCardBlockStatusFor returns the account's state and its newest blocks,
// released ones included.
func (s *Store) AccountCardBlockStatusFor(ctx context.Context, accountID string) (AccountCardBlockStatus, error) {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return AccountCardBlockStatus{}, ErrPrepaidInvalid
	}
	bal, err := prepaidBalance(ctx, s.db, accountID)
	if err != nil {
		return AccountCardBlockStatus{}, err
	}
	out := AccountCardBlockStatus{
		AccountID: accountID, AccountKnown: bal.PaidCredits > 0 || bal.PromoGranted > 0,
		SpendBlocked: bal.StripeBlocked(), ClawbackOwedCredits: bal.StripeClawbackOwed,
		UnspentPaidCredits: bal.RawUSDCAvailable(),
	}
	if !out.AccountKnown {
		if out.AccountKnown, err = hasRow(ctx, s.db, "stripe customer", `SELECT EXISTS(SELECT 1 FROM prepaid_stripe_customers WHERE account_id = ?)`, accountID); err != nil {
			return AccountCardBlockStatus{}, err
		}
	}
	if out.Closed, err = accountClosedQ(ctx, s.db, accountID); err != nil {
		return AccountCardBlockStatus{}, err
	}
	if out.CardsBlocked, err = accountCardsBlockedQ(ctx, s.db, accountID); err != nil {
		return AccountCardBlockStatus{}, err
	}
	if out.LiveCardSubscription, err = liveCardSubscriptionQ(ctx, s.db, accountID); err != nil {
		return AccountCardBlockStatus{}, err
	}
	if out.CardSubscriptionEnding, err = hasRow(ctx, s.db, "ending card subscription", `SELECT EXISTS(SELECT 1 FROM unlimited_subscriptions WHERE account_id = ? AND cancel_at_period_end = 1 AND status IN (`+unlimitedLiveStatusSQL+`))`, accountID); err != nil {
		return AccountCardBlockStatus{}, err
	}
	out.Blocks, err = s.listAccountCardBlocks(ctx, `WHERE account_id = ?`, accountID)
	return out, err
}

// ActiveAccountCardBlocks lists the newest active card blocks of all accounts.
func (s *Store) ActiveAccountCardBlocks(ctx context.Context) ([]AccountCardBlock, error) {
	return s.listAccountCardBlocks(ctx, `WHERE released_at_utc = ''`)
}

func (s *Store) listAccountCardBlocks(ctx context.Context, where string, args ...any) ([]AccountCardBlock, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT id, account_id, note, blocked_at_utc, released_at_utc, release_note
  FROM account_card_blocks `+where+` ORDER BY id DESC LIMIT ?`, append(args, accountCardBlockMaxRows)...)
	if err != nil {
		return nil, fmt.Errorf("account card block: list: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := []AccountCardBlock{}
	for rows.Next() {
		var b AccountCardBlock
		if err := rows.Scan(&b.ID, &b.AccountID, &b.Note, &b.BlockedAtUTC, &b.ReleasedAtUTC, &b.ReleaseNote); err != nil {
			return nil, fmt.Errorf("account card block: scan: %w", err)
		}
		out = append(out, b)
	}
	return out, rows.Err()
}
