package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

var resellerAccountIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

// Reseller provisioning accounts and child-key isolation (Phase 1 PoC).
// Operator-approved reseller accounts are allowlisted in reseller_accounts,
// auto-blocked from Stripe card payments, and excluded from affiliate
// commissions and referral first-deposit bonuses. Reseller child keys spend
// strictly from non-Stripe crypto/wire headroom on online routed holds only.

const (
	ResellerStatusActive    = "active"
	ResellerStatusSuspended = "suspended"

	DefaultResellerMaxActiveChildKeys        = 1000
	DefaultResellerRPMPerChildKey            = 60
	DefaultResellerConcurrencyPerChild       = 5
	MaxResellerAccountsListLimit             = 500
	MaxKeyBudgetCredits                int64 = 1_000_000_000_000_000
)

var (
	// ErrChildKeyForbidden reports an operation refused for a reseller child key.
	ErrChildKeyForbidden = errors.New("prepaid: forbidden for reseller child key")
	// ErrKeyBudgetTopUpInterval refuses atomic credit top-ups on rolling-interval keys.
	ErrKeyBudgetTopUpInterval = errors.New("prepaid: top-up is only allowed when budget_interval is none")
	// ErrKeyBudgetTopUpRequiresCap refuses top-ups when budget_credits is NULL (unlimited).
	ErrKeyBudgetTopUpRequiresCap = errors.New("prepaid: top-up requires an explicit non-null budget_credits")
	// ErrKeyBudgetOverflow refuses top-ups exceeding MaxKeyBudgetCredits.
	ErrKeyBudgetOverflow = errors.New("prepaid: budget_credits would exceed maximum")
	// ErrKeyBudgetIdempotencyConflict reports a reused top-up idempotency key with a different delta.
	ErrKeyBudgetIdempotencyConflict = errors.New("prepaid: top-up idempotency key reused with different payload")
	// ErrResellerNotApproved reports an account not on the active reseller allowlist.
	ErrResellerNotApproved = errors.New("reseller: account is not an approved active reseller")
	// ErrResellerNotFound reports a missing reseller account row.
	ErrResellerNotFound = errors.New("reseller: account not found")
)

const resellerAccountsSchema = `
CREATE TABLE IF NOT EXISTS reseller_accounts (
    account_id TEXT PRIMARY KEY CHECK(account_id <> ''),
    status TEXT NOT NULL DEFAULT 'active' CHECK(status IN ('active', 'suspended')),
    max_active_child_keys INTEGER NOT NULL DEFAULT 1000 CHECK(max_active_child_keys > 0),
    default_rpm_limit INTEGER NOT NULL DEFAULT 60 CHECK(default_rpm_limit > 0),
    default_concurrency_limit INTEGER NOT NULL DEFAULT 5 CHECK(default_concurrency_limit > 0),
    note TEXT NOT NULL DEFAULT '',
    created_at_utc TEXT NOT NULL,
    updated_at_utc TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS reseller_admin_audit (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL CHECK(account_id <> ''),
    action TEXT NOT NULL CHECK(action IN ('upsert', 'suspend', 'resume')),
    status_after TEXT NOT NULL CHECK(status_after IN ('active', 'suspended')),
    max_active_child_keys INTEGER NOT NULL DEFAULT 0,
    default_rpm_limit INTEGER NOT NULL DEFAULT 0,
    default_concurrency_limit INTEGER NOT NULL DEFAULT 0,
    note TEXT NOT NULL DEFAULT '',
    created_at_utc TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_reseller_admin_audit_account ON reseller_admin_audit(account_id, id DESC);
CREATE TRIGGER IF NOT EXISTS reseller_admin_audit_no_update
BEFORE UPDATE ON reseller_admin_audit BEGIN SELECT RAISE(ABORT, 'reseller_admin_audit is append-only'); END;
CREATE TRIGGER IF NOT EXISTS reseller_admin_audit_no_delete
BEFORE DELETE ON reseller_admin_audit BEGIN SELECT RAISE(ABORT, 'reseller_admin_audit is append-only'); END;
CREATE TABLE IF NOT EXISTS reseller_key_topup_idempotency (
    account_id TEXT NOT NULL,
    key_id TEXT NOT NULL,
    idempotency_key TEXT NOT NULL,
    delta_credits INTEGER NOT NULL CHECK(delta_credits > 0),
    budget_after_credits INTEGER NOT NULL CHECK(budget_after_credits >= 0),
    created_at_utc TEXT NOT NULL,
    PRIMARY KEY(account_id, key_id, idempotency_key)
);
CREATE INDEX IF NOT EXISTS idx_reseller_topup_idem_created ON reseller_key_topup_idempotency(created_at_utc);
`

// ResellerAccount describes an operator-approved reseller account.
type ResellerAccount struct {
	AccountID             string `json:"account_id"`
	Status                string `json:"status"`
	MaxActiveChildKeys    int    `json:"max_active_child_keys"`
	DefaultRPM            int    `json:"default_rpm_limit"`
	DefaultConcurrency    int    `json:"default_concurrency_limit"`
	Note                  string `json:"note,omitempty"`
	CardsBlocked          bool   `json:"cards_blocked"`
	CryptoHeadroomCredits int64  `json:"crypto_headroom_credits,omitempty"`
	CreatedAtUTC          string `json:"created_at_utc"`
	UpdatedAtUTC          string `json:"updated_at_utc"`
}

// ResellerAccountInput configures an operator upsert into reseller_accounts.
type ResellerAccountInput struct {
	AccountID          string
	Status             string
	MaxActiveChildKeys int
	DefaultRPM         int
	DefaultConcurrency int
	Note               string
}

func (s *Store) ensureResellerTables(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, resellerAccountsSchema); err != nil {
		return fmt.Errorf("reseller schema: %w", err)
	}
	return nil
}

// isResellerAccountTx reports whether accountID has any row in reseller_accounts
// (active or suspended). Used to exclude reseller accounts from affiliate
// commissions and referral bonuses even after suspension.
func isResellerAccountTx(ctx context.Context, q allowanceDB, accountID string) (bool, error) {
	if accountID == "" {
		return false, nil
	}
	return hasRow(ctx, q, "reseller account", `SELECT EXISTS(SELECT 1 FROM reseller_accounts WHERE account_id = ?)`, accountID)
}

func isResellerChildKeyTx(ctx context.Context, q allowanceDB, accountID, keyID string) (bool, error) {
	if accountID == "" || keyID == "" {
		return false, nil
	}
	return hasRow(ctx, q, "reseller child key", `SELECT EXISTS(SELECT 1 FROM prepaid_key_budgets WHERE account_id = ? AND key_id = ? AND is_reseller_child = 1)`, accountID, keyID)
}

func hasResellerChildKeyTx(ctx context.Context, q allowanceDB, accountID string) (bool, error) {
	if accountID == "" {
		return false, nil
	}
	return hasRow(ctx, q, "reseller account has child key", `SELECT EXISTS(SELECT 1 FROM prepaid_key_budgets WHERE account_id = ? AND is_reseller_child = 1)`, accountID)
}

func resellerUnattributedBlockedTx(ctx context.Context, q allowanceDB, accountID string) (bool, error) {
	if isReseller, err := isResellerAccountTx(ctx, q, accountID); err != nil || isReseller {
		return isReseller, err
	}
	return hasResellerChildKeyTx(ctx, q, accountID)
}

// reservedCryptoOnlyRoutedHoldsTx returns total active prepaid routed holds
// marked crypto_only = 1 for accountID so non-crypto settlements and
// concurrent child-key admissions never overspend prepaid_crypto_headroom.
func reservedCryptoOnlyRoutedHoldsTx(ctx context.Context, q allowanceDB, accountID string) (int64, error) {
	var reserved int64
	if err := q.QueryRowContext(ctx, `
SELECT COALESCE(SUM(bound_credits), 0)
  FROM routed_holds
 WHERE account_id = ?
   AND funding = 'prepaid'
   AND status = 'active'
   AND crypto_only = 1`, accountID).Scan(&reserved); err != nil {
		return 0, fmt.Errorf("billing: reserved crypto routed holds: %w", err)
	}
	return reserved, nil
}

// reservedCryptoOnlyHoldsTx sums all active crypto-only holds (media + routed)
// for accountID.
func reservedCryptoOnlyHoldsTx(ctx context.Context, q allowanceDB, accountID string) (int64, error) {
	mediaReserved, err := reservedCryptoOnlyMediaHoldsTx(ctx, q, accountID)
	if err != nil {
		return 0, err
	}
	routedReserved, err := reservedCryptoOnlyRoutedHoldsTx(ctx, q, accountID)
	if err != nil {
		return 0, err
	}
	return mediaReserved + routedReserved, nil
}

// UpsertResellerAccount adds or updates an operator-approved reseller account
// and automatically activates account_card_blocks for it so Stripe card funds
// can never be deposited into a reseller account.
func (s *Store) UpsertResellerAccount(ctx context.Context, in ResellerAccountInput, now time.Time) (ResellerAccount, error) {
	accountID := strings.TrimSpace(in.AccountID)
	note := strings.TrimSpace(in.Note)
	if !resellerAccountIDPattern.MatchString(accountID) || strings.HasPrefix(accountID, "*") {
		return ResellerAccount{}, ErrPrepaidInvalid
	}
	status := strings.TrimSpace(in.Status)
	if status == "" {
		status = ResellerStatusActive
	}
	if status != ResellerStatusActive && status != ResellerStatusSuspended {
		return ResellerAccount{}, ErrPrepaidInvalid
	}
	maxKeys := in.MaxActiveChildKeys
	if maxKeys <= 0 {
		maxKeys = DefaultResellerMaxActiveChildKeys
	} else if maxKeys > 100_000 {
		return ResellerAccount{}, ErrPrepaidInvalid
	}
	defaultRPM := in.DefaultRPM
	if defaultRPM <= 0 {
		defaultRPM = DefaultResellerRPMPerChildKey
	} else if defaultRPM > 10_000 {
		return ResellerAccount{}, ErrPrepaidInvalid
	}
	defaultConc := in.DefaultConcurrency
	if defaultConc <= 0 {
		defaultConc = DefaultResellerConcurrencyPerChild
	} else if defaultConc > 500 {
		return ResellerAccount{}, ErrPrepaidInvalid
	}
	if note == "" {
		note = "reseller account allowlist (crypto/wire only)"
	}
	if !validAccountFreezeNote(note) {
		return ResellerAccount{}, ErrPrepaidInvalid
	}
	nowStr := now.UTC().Format(time.RFC3339Nano)
	var out ResellerAccount
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var prevStatus string
		if qerr := conn.QueryRowContext(ctx, `SELECT status FROM reseller_accounts WHERE account_id = ?`, accountID).Scan(&prevStatus); qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
			return fmt.Errorf("reseller: prior status lookup: %w", qerr)
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO reseller_accounts
    (account_id, status, max_active_child_keys, default_rpm_limit, default_concurrency_limit, note, created_at_utc, updated_at_utc)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(account_id) DO UPDATE SET
    status = excluded.status,
    max_active_child_keys = excluded.max_active_child_keys,
    default_rpm_limit = excluded.default_rpm_limit,
    default_concurrency_limit = excluded.default_concurrency_limit,
    note = excluded.note,
    updated_at_utc = excluded.updated_at_utc`,
			accountID, status, maxKeys, defaultRPM, defaultConc, note, nowStr, nowStr); err != nil {
			return fmt.Errorf("reseller: upsert: %w", err)
		}
		// Auto-enable Stripe card block via shared owner helper (no-op if already blocked).
		if _, err := blockAccountCardsTx(ctx, conn, accountID, "auto-blocked: reseller account (crypto/wire only)", now); err != nil {
			return err
		}
		action := "upsert"
		if prevStatus != "" && prevStatus != status {
			if status == ResellerStatusSuspended {
				action = "suspend"
			} else {
				action = "resume"
			}
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO reseller_admin_audit
    (account_id, action, status_after, max_active_child_keys, default_rpm_limit, default_concurrency_limit, note, created_at_utc)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			accountID, action, status, maxKeys, defaultRPM, defaultConc, note, nowStr); err != nil {
			return fmt.Errorf("reseller: audit upsert: %w", err)
		}
		rec, ok, err := getResellerAccountQ(ctx, conn, accountID)
		if err != nil {
			return err
		}
		if !ok {
			return ErrResellerNotFound
		}
		out = rec
		return nil
	})
	return out, err
}

// SetResellerAccountStatus updates status ('active' or 'suspended') for an
// existing reseller account.
func (s *Store) SetResellerAccountStatus(ctx context.Context, accountID, status, note string, now time.Time) (ResellerAccount, error) {
	accountID = strings.TrimSpace(accountID)
	status = strings.TrimSpace(status)
	note = strings.TrimSpace(note)
	if accountID == "" || (status != ResellerStatusActive && status != ResellerStatusSuspended) {
		return ResellerAccount{}, ErrPrepaidInvalid
	}
	nowStr := now.UTC().Format(time.RFC3339Nano)
	var out ResellerAccount
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var res sql.Result
		var err error
		if note != "" {
			if !validAccountFreezeNote(note) {
				return ErrPrepaidInvalid
			}
			res, err = conn.ExecContext(ctx, `
UPDATE reseller_accounts SET status = ?, note = ?, updated_at_utc = ? WHERE account_id = ?`,
				status, note, nowStr, accountID)
		} else {
			res, err = conn.ExecContext(ctx, `
UPDATE reseller_accounts SET status = ?, updated_at_utc = ? WHERE account_id = ?`,
				status, nowStr, accountID)
		}
		if err != nil {
			return fmt.Errorf("reseller: set status: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrResellerNotFound
		}
		action := "suspend"
		if status == ResellerStatusActive {
			action = "resume"
		}
		if _, err := blockAccountCardsTx(ctx, conn, accountID, "auto-blocked: reseller account (crypto/wire only)", now); err != nil {
			return err
		}
		rec, ok, err := getResellerAccountQ(ctx, conn, accountID)
		if err != nil {
			return err
		}
		if !ok {
			return ErrResellerNotFound
		}
		if _, err := conn.ExecContext(ctx, `
INSERT INTO reseller_admin_audit
    (account_id, action, status_after, max_active_child_keys, default_rpm_limit, default_concurrency_limit, note, created_at_utc)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			accountID, action, status, rec.MaxActiveChildKeys, rec.DefaultRPM, rec.DefaultConcurrency, note, nowStr); err != nil {
			return fmt.Errorf("reseller: audit status: %w", err)
		}
		out = rec
		return nil
	})
	return out, err
}

func getResellerAccountQ(ctx context.Context, q allowanceDB, accountID string) (ResellerAccount, bool, error) {
	var r ResellerAccount
	var cardsBlocked int
	err := q.QueryRowContext(ctx, `
SELECT ra.account_id, ra.status, ra.max_active_child_keys, ra.default_rpm_limit,
       ra.default_concurrency_limit, ra.note, ra.created_at_utc, ra.updated_at_utc,
       EXISTS(SELECT 1 FROM account_card_blocks b WHERE b.account_id = ra.account_id AND b.released_at_utc = ''),
       COALESCE((SELECT remaining_credits FROM prepaid_crypto_headroom h WHERE h.account_id = ra.account_id), 0)
  FROM reseller_accounts ra
 WHERE ra.account_id = ?`, accountID).Scan(
		&r.AccountID, &r.Status, &r.MaxActiveChildKeys, &r.DefaultRPM,
		&r.DefaultConcurrency, &r.Note, &r.CreatedAtUTC, &r.UpdatedAtUTC,
		&cardsBlocked, &r.CryptoHeadroomCredits,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return ResellerAccount{}, false, nil
	}
	if err != nil {
		return ResellerAccount{}, false, fmt.Errorf("reseller: lookup: %w", err)
	}
	r.CardsBlocked = cardsBlocked != 0
	return r, true, nil
}

// GetResellerAccount returns the reseller_accounts row for accountID if present.
func (s *Store) GetResellerAccount(ctx context.Context, accountID string) (ResellerAccount, bool, error) {
	return getResellerAccountQ(ctx, s.db, strings.TrimSpace(accountID))
}

// ListResellerAccounts returns up to MaxResellerAccountsListLimit reseller
// accounts along with truncated=true when additional rows exist.
func (s *Store) ListResellerAccounts(ctx context.Context) ([]ResellerAccount, bool, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT ra.account_id, ra.status, ra.max_active_child_keys, ra.default_rpm_limit,
       ra.default_concurrency_limit, ra.note, ra.created_at_utc, ra.updated_at_utc,
       EXISTS(SELECT 1 FROM account_card_blocks b WHERE b.account_id = ra.account_id AND b.released_at_utc = ''),
       COALESCE((SELECT remaining_credits FROM prepaid_crypto_headroom h WHERE h.account_id = ra.account_id), 0)
  FROM reseller_accounts ra
 ORDER BY ra.created_at_utc DESC, ra.account_id ASC
 LIMIT ?`, MaxResellerAccountsListLimit+1)
	if err != nil {
		return nil, false, fmt.Errorf("reseller: list: %w", err)
	}
	defer rows.Close()
	out := []ResellerAccount{}
	for rows.Next() {
		var r ResellerAccount
		var cardsBlocked int
		if err := rows.Scan(
			&r.AccountID, &r.Status, &r.MaxActiveChildKeys, &r.DefaultRPM,
			&r.DefaultConcurrency, &r.Note, &r.CreatedAtUTC, &r.UpdatedAtUTC,
			&cardsBlocked, &r.CryptoHeadroomCredits,
		); err != nil {
			return nil, false, err
		}
		r.CardsBlocked = cardsBlocked != 0
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	truncated := len(out) > MaxResellerAccountsListLimit
	if truncated {
		out = out[:MaxResellerAccountsListLimit]
	}
	return out, truncated, nil
}
