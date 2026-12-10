package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"time"
)

// SPEC-052-R006 per-API-key spend budgets. A key's spend is the prepaid cost
// of the requests it started: for a fleet request the USDC and promo parts of
// its holds (charged amount once charged, held amount until then), for a
// routed prepaid request its charge (or held amount until charged). Allowance
// and the free daily quota never count. A budget caps that spend from the
// key's budget epoch; a new hold that would take the spend past the budget is
// refused before it is written, in the same transaction that checks the
// balance, so concurrent requests cannot overshoot it.
const keyBudgetSchema = `
CREATE TABLE IF NOT EXISTS prepaid_key_budgets (
    account_id TEXT NOT NULL,
    key_id TEXT NOT NULL,
    budget_credits INTEGER NOT NULL CHECK(budget_credits >= 0),
    epoch_unix_ns INTEGER NOT NULL DEFAULT 0 CHECK(epoch_unix_ns >= 0),
    updated_at_utc TEXT NOT NULL,
    PRIMARY KEY(account_id, key_id)
);
CREATE TABLE IF NOT EXISTS prepaid_request_keys (
    account_id TEXT NOT NULL,
    request_id TEXT NOT NULL,
    key_id TEXT NOT NULL,
    created_unix_ns INTEGER NOT NULL CHECK(created_unix_ns >= 0),
    PRIMARY KEY(account_id, request_id)
);
CREATE INDEX IF NOT EXISTS idx_prepaid_request_keys_key ON prepaid_request_keys(account_id, key_id, created_unix_ns);
`

// ErrKeyBudgetExceeded reports a new hold the key's budget cannot cover.
var ErrKeyBudgetExceeded = errors.New("prepaid: key budget exceeded")

var keyIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

// ValidKeyID reports a key id the budget tables accept.
func ValidKeyID(keyID string) bool { return keyIDPattern.MatchString(keyID) }

// KeyBudget is one key's budget and spend. BudgetCredits is nil when the key
// has no budget.
type KeyBudget struct {
	KeyID         string `json:"key_id"`
	BudgetCredits *int64 `json:"budget_credits"`
	SpentCredits  int64  `json:"spent_credits"`
}

func (s *Store) ensureKeyBudgetTables(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, keyBudgetSchema); err != nil {
		return fmt.Errorf("key budget schema: %w", err)
	}
	return nil
}

// keySpendTx sums the prepaid cost of the key's requests started at or after
// epochNS, excluding excludeRequestID (a request being re-admitted).
func keySpendTx(ctx context.Context, q allowanceDB, accountID, keyID string, epochNS int64, excludeRequestID string) (int64, error) {
	var spent int64
	err := q.QueryRowContext(ctx, `
WITH k AS (
    SELECT request_id FROM prepaid_request_keys
     WHERE account_id = ?1 AND key_id = ?2 AND created_unix_ns >= ?3 AND request_id <> ?4
)
SELECT COALESCE((
    SELECT SUM(CASE WHEN ph.status = 'charged' THEN ph.charged_credits ELSE ph.bound_credits END)
      FROM prepaid_holds ph JOIN k ON ph.request_id = k.request_id
     WHERE ph.account_id = ?1), 0)
     + COALESCE((
    SELECT SUM(CASE WHEN pc.status = 'charged' THEN pc.charged_credits ELSE pc.bound_credits END)
      FROM promo_credit_holds pc JOIN k ON pc.request_id = k.request_id
     WHERE pc.account_id = ?1 AND pc.source_type = 'fleet'), 0)
     + COALESCE((
    SELECT SUM(COALESCE(rc.gross_credits, rh.bound_credits))
      FROM routed_holds rh JOIN k ON rh.request_id = k.request_id
      LEFT JOIN routed_billing_charges rc ON rc.hold_id = rh.hold_id
     WHERE rh.account_id = ?1 AND rh.funding = 'prepaid'), 0)`,
		accountID, keyID, epochNS, excludeRequestID).Scan(&spent)
	if err != nil {
		return 0, fmt.Errorf("key budget: spend: %w", err)
	}
	return spent, nil
}

// checkKeyBudgetTx refuses a new hold of boundCredits that would take the
// key past its budget. A key without a budget, or an empty key id, passes.
func checkKeyBudgetTx(ctx context.Context, q allowanceDB, accountID, keyID, requestID string, boundCredits int64) error {
	if keyID == "" {
		return nil
	}
	var budget, epoch int64
	err := q.QueryRowContext(ctx, `
SELECT budget_credits, epoch_unix_ns FROM prepaid_key_budgets WHERE account_id = ? AND key_id = ?`,
		accountID, keyID).Scan(&budget, &epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("key budget: lookup: %w", err)
	}
	spent, err := keySpendTx(ctx, q, accountID, keyID, epoch, requestID)
	if err != nil {
		return err
	}
	if boundCredits > budget-spent {
		return ErrKeyBudgetExceeded
	}
	return nil
}

// recordRequestKeyTx attributes a request to the key that started it. The
// first attribution wins, so a retry or a spillover of the same request does
// not move it.
func recordRequestKeyTx(ctx context.Context, q allowanceDB, accountID, requestID, keyID string, now time.Time) error {
	if keyID == "" {
		return nil
	}
	if _, err := q.ExecContext(ctx, `
INSERT OR IGNORE INTO prepaid_request_keys (account_id, request_id, key_id, created_unix_ns)
VALUES (?, ?, ?, ?)`, accountID, requestID, keyID, now.UTC().UnixNano()); err != nil {
		return fmt.Errorf("key budget: record request key: %w", err)
	}
	return nil
}

// KeyBudgets lists the budget and spend of every key of the account that has
// a budget or recorded prepaid spend.
func (s *Store) KeyBudgets(ctx context.Context, accountID string) ([]KeyBudget, error) {
	if accountID == "" {
		return nil, ErrPrepaidInvalid
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT key_id FROM prepaid_key_budgets WHERE account_id = ?1
UNION
SELECT DISTINCT key_id FROM prepaid_request_keys WHERE account_id = ?1
ORDER BY 1`, accountID)
	if err != nil {
		return nil, fmt.Errorf("key budget: list: %w", err)
	}
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			rows.Close()
			return nil, err
		}
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	out := make([]KeyBudget, 0, len(keys))
	for _, k := range keys {
		b, err := s.keyBudget(ctx, s.db, accountID, k)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, nil
}

func (s *Store) keyBudget(ctx context.Context, q allowanceDB, accountID, keyID string) (KeyBudget, error) {
	b := KeyBudget{KeyID: keyID}
	var budget, epoch int64
	err := q.QueryRowContext(ctx, `
SELECT budget_credits, epoch_unix_ns FROM prepaid_key_budgets WHERE account_id = ? AND key_id = ?`,
		accountID, keyID).Scan(&budget, &epoch)
	switch {
	case err == nil:
		b.BudgetCredits = &budget
	case !errors.Is(err, sql.ErrNoRows):
		return KeyBudget{}, fmt.Errorf("key budget: lookup: %w", err)
	}
	spent, err := keySpendTx(ctx, q, accountID, keyID, epoch, "")
	if err != nil {
		return KeyBudget{}, err
	}
	b.SpentCredits = spent
	return b, nil
}

// SetKeyBudget sets (budget non-nil) or removes (nil) a key's budget. With
// resetSpent, spend counts again from now; otherwise a new budget counts the
// key's whole recorded spend and an existing one keeps its epoch.
func (s *Store) SetKeyBudget(ctx context.Context, accountID, keyID string, budget *int64, resetSpent bool, now time.Time) (KeyBudget, error) {
	if accountID == "" || !ValidKeyID(keyID) || (budget != nil && *budget < 0) {
		return KeyBudget{}, ErrPrepaidInvalid
	}
	var out KeyBudget
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		var epoch int64
		err := conn.QueryRowContext(ctx, `
SELECT epoch_unix_ns FROM prepaid_key_budgets WHERE account_id = ? AND key_id = ?`, accountID, keyID).Scan(&epoch)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("key budget: lookup: %w", err)
		}
		if resetSpent {
			epoch = now.UTC().UnixNano()
		}
		switch {
		case budget == nil && resetSpent:
			return ErrPrepaidInvalid
		case budget == nil:
			if _, err := conn.ExecContext(ctx, `
DELETE FROM prepaid_key_budgets WHERE account_id = ? AND key_id = ?`, accountID, keyID); err != nil {
				return fmt.Errorf("key budget: delete: %w", err)
			}
		default:
			if _, err := conn.ExecContext(ctx, `
INSERT INTO prepaid_key_budgets (account_id, key_id, budget_credits, epoch_unix_ns, updated_at_utc)
VALUES (?1, ?2, ?3, ?4, ?5)
ON CONFLICT(account_id, key_id) DO UPDATE SET
    budget_credits = excluded.budget_credits,
    epoch_unix_ns = excluded.epoch_unix_ns,
    updated_at_utc = excluded.updated_at_utc`,
				accountID, keyID, *budget, epoch, now.UTC().Format(time.RFC3339Nano)); err != nil {
				return fmt.Errorf("key budget: upsert: %w", err)
			}
		}
		b, err := s.keyBudget(ctx, conn, accountID, keyID)
		if err != nil {
			return err
		}
		out = b
		return nil
	})
	if err != nil {
		return KeyBudget{}, err
	}
	return out, nil
}
