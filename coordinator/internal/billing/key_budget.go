package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"time"
)

// SPEC-052-R006 per-API-key spend budgets.
//
// A request is attributed to the key that first admitted it with a prepaid
// hold. Its cost is what it currently holds or has been charged on the
// prepaid balance: for the fleet hold, the charged credits plus, while open,
// the USDC and promo bounds; for a routed or media prepaid hold, its charge
// or, until charged, its bound. prepaid_request_keys keeps, per request, how much of
// that cost is counted toward the key (counted_credits) and how much is not
// (base_credits: charges settled before the key took the request over or
// before the key's last reset; holds still open then keep counting). prepaid_key_budgets keeps each key's
// running spent_credits, the sum of counted_credits of its requests in the
// current epoch. After every write that changes a request's cost the request
// is synced: its cost is recomputed and the difference applied to the key, so
// a budget check costs O(1) whatever the key's history.
//
// An admission is checked after its hold is written, in the same immediate
// transaction as the balance check; a refusal rolls the transaction back, so a
// refused request writes nothing and concurrent requests cannot overshoot.
const keyBudgetSchema = `
CREATE TABLE IF NOT EXISTS prepaid_key_budgets (
    account_id TEXT NOT NULL,
    key_id TEXT NOT NULL,
    budget_credits INTEGER CHECK(budget_credits IS NULL OR budget_credits >= 0),
    spent_credits INTEGER NOT NULL DEFAULT 0,
    epoch_unix_ns INTEGER NOT NULL DEFAULT 0 CHECK(epoch_unix_ns >= 0),
    updated_at_utc TEXT NOT NULL,
    PRIMARY KEY(account_id, key_id)
);
CREATE TABLE IF NOT EXISTS prepaid_request_keys (
    account_id TEXT NOT NULL,
    request_id TEXT NOT NULL,
    key_id TEXT NOT NULL,
    epoch_unix_ns INTEGER NOT NULL CHECK(epoch_unix_ns >= 0),
    base_credits INTEGER NOT NULL DEFAULT 0 CHECK(base_credits >= 0),
    counted_credits INTEGER NOT NULL DEFAULT 0 CHECK(counted_credits >= 0),
    open_hold INTEGER NOT NULL DEFAULT 0 CHECK(open_hold IN (0, 1)),
    created_unix_ns INTEGER NOT NULL CHECK(created_unix_ns >= 0),
    PRIMARY KEY(account_id, request_id)
);
CREATE INDEX IF NOT EXISTS idx_prepaid_request_keys_open ON prepaid_request_keys(account_id, key_id) WHERE open_hold = 1;
`

// ErrKeyBudgetExceeded reports a hold the key's budget cannot cover, or a
// retry of a request whose key differs from the caller's while either key has
// a budget.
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

type keyRow struct {
	budget *int64
	spent  int64
	epoch  int64
}

func loadKeyRowTx(ctx context.Context, q allowanceDB, accountID, keyID string) (keyRow, bool, error) {
	var r keyRow
	var budget sql.NullInt64
	err := q.QueryRowContext(ctx, `
SELECT budget_credits, spent_credits, epoch_unix_ns FROM prepaid_key_budgets WHERE account_id = ? AND key_id = ?`,
		accountID, keyID).Scan(&budget, &r.spent, &r.epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return keyRow{}, false, nil
	}
	if err != nil {
		return keyRow{}, false, fmt.Errorf("key budget: lookup: %w", err)
	}
	if budget.Valid {
		v := budget.Int64
		r.budget = &v
	}
	return r, true, nil
}

func keyHasBudgetTx(ctx context.Context, q allowanceDB, accountID, keyID string) (bool, error) {
	if keyID == "" {
		return false, nil
	}
	r, ok, err := loadKeyRowTx(ctx, q, accountID, keyID)
	return ok && r.budget != nil, err
}

func ensureKeyRowTx(ctx context.Context, q allowanceDB, accountID, keyID string, now time.Time) (keyRow, error) {
	if _, err := q.ExecContext(ctx, `
INSERT INTO prepaid_key_budgets (account_id, key_id, budget_credits, spent_credits, epoch_unix_ns, updated_at_utc)
VALUES (?, ?, NULL, 0, 0, ?)
ON CONFLICT(account_id, key_id) DO NOTHING`, accountID, keyID, now.UTC().Format(time.RFC3339Nano)); err != nil {
		return keyRow{}, fmt.Errorf("key budget: create key: %w", err)
	}
	r, _, err := loadKeyRowTx(ctx, q, accountID, keyID)
	return r, err
}

// requestPrepaidCostTx is what a request holds or has been charged on the
// prepaid balance. prepaid_holds.charged_credits is the gross of every charge
// of the fleet request, promo part included, so a charged promo hold is not
// added again; open promo and USDC bounds are.
func requestPrepaidCostTx(ctx context.Context, q allowanceDB, accountID, requestID string) (int64, error) {
	var cost int64
	err := q.QueryRowContext(ctx, `
SELECT
  COALESCE((SELECT ph.charged_credits + CASE WHEN ph.status <> 'charged' THEN ph.bound_credits ELSE 0 END
              FROM prepaid_holds ph WHERE ph.account_id = ?1 AND ph.request_id = ?2), 0)
+ COALESCE((SELECT pc.bound_credits FROM promo_credit_holds pc
             WHERE pc.account_id = ?1 AND pc.request_id = ?2 AND pc.source_type = 'fleet' AND pc.status <> 'charged'), 0)
+ COALESCE((SELECT SUM(COALESCE(rc.gross_credits, rh.bound_credits))
              FROM routed_holds rh LEFT JOIN routed_billing_charges rc ON rc.hold_id = rh.hold_id
             WHERE rh.account_id = ?1 AND rh.request_id = ?2 AND rh.funding = 'prepaid'), 0)
+ COALESCE((SELECT SUM(COALESCE(mc.gross_credits, mh.bound_credits))
              FROM media_holds mh LEFT JOIN media_billing_charges mc ON mc.hold_id = mh.hold_id
             WHERE mh.account_id = ?1 AND mh.request_id = ?2 AND mh.funding = 'prepaid'), 0)`,
		accountID, requestID).Scan(&cost)
	if err != nil {
		return 0, fmt.Errorf("key budget: request cost: %w", err)
	}
	return cost, nil
}

// rebaseKeyRequestsTx starts keyID's new epoch: requests with open holds
// keep those holds counted and leave their settled charges as base, and the
// key's spend becomes the sum. Fully settled requests rebase on their next
// sync; their settled cost cannot change before then, since a charge needs an
// open hold (of any bound, zero included) and admitting one syncs. It reads
// only the key's requests with an open hold, through a partial index.
func rebaseKeyRequestsTx(ctx context.Context, q allowanceDB, accountID, keyID string, newEpoch int64) (int64, error) {
	rows, err := q.QueryContext(ctx, `
SELECT request_id FROM prepaid_request_keys WHERE account_id = ? AND key_id = ? AND open_hold = 1`, accountID, keyID)
	if err != nil {
		return 0, fmt.Errorf("key budget: rebase list: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	var total int64
	for _, id := range ids {
		settled, err := requestSettledCostTx(ctx, q, accountID, id)
		if err != nil {
			return 0, err
		}
		cost, err := requestPrepaidCostTx(ctx, q, accountID, id)
		if err != nil {
			return 0, err
		}
		open := max(cost-settled, 0)
		if _, err := q.ExecContext(ctx, `
UPDATE prepaid_request_keys SET epoch_unix_ns = ?, base_credits = ?, counted_credits = ?
 WHERE account_id = ? AND request_id = ?`, newEpoch, settled, open, accountID, id); err != nil {
			return 0, fmt.Errorf("key budget: rebase: %w", err)
		}
		total += open
	}
	return total, nil
}

// requestHasOpenHoldTx reports whether the request has a prepaid hold that
// can still be charged: an uncharged fleet or fleet promo hold, or a routed
// prepaid hold without a charge. A zero bound counts: its charge is the
// ledger's, not capped by the bound.
func requestHasOpenHoldTx(ctx context.Context, q allowanceDB, accountID, requestID string) (int, error) {
	var open int
	err := q.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM prepaid_holds WHERE account_id = ?1 AND request_id = ?2 AND status <> 'charged')
    OR EXISTS(SELECT 1 FROM promo_credit_holds WHERE account_id = ?1 AND request_id = ?2 AND source_type = 'fleet' AND status <> 'charged')
    OR EXISTS(SELECT 1 FROM routed_holds rh LEFT JOIN routed_billing_charges rc ON rc.hold_id = rh.hold_id
               WHERE rh.account_id = ?1 AND rh.request_id = ?2 AND rh.funding = 'prepaid' AND rc.hold_id IS NULL)
    OR EXISTS(SELECT 1 FROM media_holds mh LEFT JOIN media_billing_charges mc ON mc.hold_id = mh.hold_id
               WHERE mh.account_id = ?1 AND mh.request_id = ?2 AND mh.funding = 'prepaid' AND mc.hold_id IS NULL)`,
		accountID, requestID).Scan(&open)
	if err != nil {
		return 0, fmt.Errorf("key budget: open hold: %w", err)
	}
	return open, nil
}

// requestSettledCostTx is the part of a request's cost already charged:
// the fleet hold's charges and the routed prepaid charges. It never falls.
func requestSettledCostTx(ctx context.Context, q allowanceDB, accountID, requestID string) (int64, error) {
	var settled int64
	err := q.QueryRowContext(ctx, `
SELECT
  COALESCE((SELECT ph.charged_credits FROM prepaid_holds ph WHERE ph.account_id = ?1 AND ph.request_id = ?2), 0)
+ COALESCE((SELECT SUM(rc.gross_credits)
              FROM routed_holds rh JOIN routed_billing_charges rc ON rc.hold_id = rh.hold_id
             WHERE rh.account_id = ?1 AND rh.request_id = ?2 AND rh.funding = 'prepaid'), 0)
+ COALESCE((SELECT SUM(mc.gross_credits)
              FROM media_holds mh JOIN media_billing_charges mc ON mc.hold_id = mh.hold_id
             WHERE mh.account_id = ?1 AND mh.request_id = ?2 AND mh.funding = 'prepaid'), 0)`,
		accountID, requestID).Scan(&settled)
	if err != nil {
		return 0, fmt.Errorf("key budget: settled cost: %w", err)
	}
	return settled, nil
}

// keyAdmission is prepared before an admission writes its hold and finished
// after it.
type keyAdmission struct {
	accountID, requestID string
	keyID                string // key the request's cost is counted toward; "" for none
	spentBefore          int64
}

// prepareKeyAdmissionTx attributes the request to callerKey if it is new to
// the budget tables, and refuses a retry whose attributed key differs from
// the caller's while either key has a budget.
func prepareKeyAdmissionTx(ctx context.Context, q allowanceDB, accountID, requestID, callerKey string, now time.Time) (keyAdmission, error) {
	a := keyAdmission{accountID: accountID, requestID: requestID}
	var attributed string
	err := q.QueryRowContext(ctx, `
SELECT key_id FROM prepaid_request_keys WHERE account_id = ? AND request_id = ?`, accountID, requestID).Scan(&attributed)
	switch {
	case err == nil:
		if attributed != callerKey {
			for _, k := range []string{attributed, callerKey} {
				has, err := keyHasBudgetTx(ctx, q, accountID, k)
				if err != nil {
					return a, err
				}
				if has {
					return a, ErrKeyBudgetExceeded
				}
			}
		}
		a.keyID = attributed
	case !errors.Is(err, sql.ErrNoRows):
		return a, fmt.Errorf("key budget: attribution lookup: %w", err)
	case callerKey == "":
		return a, nil
	default:
		kr, err := ensureKeyRowTx(ctx, q, accountID, callerKey, now)
		if err != nil {
			return a, err
		}
		// Charges the request settled before the key took it over are not
		// the key's; holds still open are, until they settle.
		base, err := requestSettledCostTx(ctx, q, accountID, requestID)
		if err != nil {
			return a, err
		}
		if _, err := q.ExecContext(ctx, `
INSERT INTO prepaid_request_keys (account_id, request_id, key_id, epoch_unix_ns, base_credits, counted_credits, created_unix_ns)
VALUES (?, ?, ?, ?, ?, 0, ?)`, accountID, requestID, callerKey, kr.epoch, base, now.UTC().UnixNano()); err != nil {
			return a, fmt.Errorf("key budget: attribute: %w", err)
		}
		a.keyID = callerKey
	}
	kr, _, err := loadKeyRowTx(ctx, q, accountID, a.keyID)
	if err != nil {
		return a, err
	}
	a.spentBefore = kr.spent
	return a, nil
}

// finishKeyAdmissionTx syncs the request after its hold was written and
// refuses the admission if the key is over its budget, or was already spent
// out before it. The caller must roll back on ErrKeyBudgetExceeded.
func finishKeyAdmissionTx(ctx context.Context, q allowanceDB, a keyAdmission, now time.Time) error {
	if a.keyID == "" {
		return nil
	}
	kr, err := syncRequestKeyTx(ctx, q, a.accountID, a.requestID, now)
	if err != nil {
		return err
	}
	// Refuse past the budget, and refuse a key already at its budget anything
	// that does not lower its spend (a zero bound included).
	if kr.budget != nil && (kr.spent > *kr.budget || (a.spentBefore >= *kr.budget && kr.spent >= a.spentBefore)) {
		return ErrKeyBudgetExceeded
	}
	return nil
}

// syncRequestKeyTx recomputes an attributed request's cost and applies the
// change to its key's spend. A request last counted before the key's reset
// keeps that amount as its base; only cost beyond it counts again.
func syncRequestKeyTx(ctx context.Context, q allowanceDB, accountID, requestID string, now time.Time) (keyRow, error) {
	var keyID string
	var epoch, base, counted int64
	err := q.QueryRowContext(ctx, `
SELECT key_id, epoch_unix_ns, base_credits, counted_credits FROM prepaid_request_keys WHERE account_id = ? AND request_id = ?`,
		accountID, requestID).Scan(&keyID, &epoch, &base, &counted)
	if errors.Is(err, sql.ErrNoRows) {
		return keyRow{}, nil
	}
	if err != nil {
		return keyRow{}, fmt.Errorf("key budget: attribution lookup: %w", err)
	}
	kr, err := ensureKeyRowTx(ctx, q, accountID, keyID, now)
	if err != nil {
		return keyRow{}, err
	}
	if epoch != kr.epoch {
		// After a reset only the request's settled charges stay out of the
		// key's spend; its open holds count again until they settle.
		settled, err := requestSettledCostTx(ctx, q, accountID, requestID)
		if err != nil {
			return keyRow{}, err
		}
		base, counted, epoch = settled, 0, kr.epoch
	}
	cost, err := requestPrepaidCostTx(ctx, q, accountID, requestID)
	if err != nil {
		return keyRow{}, err
	}
	// base is settled charges, which are never undone, so cost does not
	// fall below it; min keeps that true if it ever did.
	base = min(base, cost)
	next := cost - base
	delta := next - counted
	openHold, err := requestHasOpenHoldTx(ctx, q, accountID, requestID)
	if err != nil {
		return keyRow{}, err
	}
	if _, err := q.ExecContext(ctx, `
UPDATE prepaid_request_keys SET epoch_unix_ns = ?, base_credits = ?, counted_credits = ?, open_hold = ?
 WHERE account_id = ? AND request_id = ?`, epoch, base, next, openHold, accountID, requestID); err != nil {
		return keyRow{}, fmt.Errorf("key budget: sync request: %w", err)
	}
	if delta != 0 {
		if _, err := q.ExecContext(ctx, `
UPDATE prepaid_key_budgets SET spent_credits = MAX(spent_credits + ?, 0)
 WHERE account_id = ? AND key_id = ?`, delta, accountID, keyID); err != nil {
			return keyRow{}, fmt.Errorf("key budget: sync key: %w", err)
		}
		kr.spent = max(kr.spent+delta, 0)
	}
	return kr, nil
}

// KeyBudgets lists the budget and spend of every key of the account that has
// a budget or recorded prepaid spend.
func (s *Store) KeyBudgets(ctx context.Context, accountID string) ([]KeyBudget, error) {
	if accountID == "" {
		return nil, ErrPrepaidInvalid
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT key_id, budget_credits, spent_credits FROM prepaid_key_budgets WHERE account_id = ? ORDER BY key_id`, accountID)
	if err != nil {
		return nil, fmt.Errorf("key budget: list: %w", err)
	}
	defer rows.Close()
	out := []KeyBudget{}
	for rows.Next() {
		var b KeyBudget
		var budget sql.NullInt64
		if err := rows.Scan(&b.KeyID, &budget, &b.SpentCredits); err != nil {
			return nil, err
		}
		if budget.Valid {
			v := budget.Int64
			b.BudgetCredits = &v
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

func keyBudgetView(keyID string, r keyRow) KeyBudget {
	return KeyBudget{KeyID: keyID, BudgetCredits: r.budget, SpentCredits: r.spent}
}

func nullableCredits(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

// SetKeyBudget sets (budget non-nil) or removes (nil) a key's budget. With
// resetSpent the key's spend counts again from now. Removing a budget keeps
// the key's spend and epoch.
func (s *Store) SetKeyBudget(ctx context.Context, accountID, keyID string, budget *int64, resetSpent bool, now time.Time) (KeyBudget, error) {
	if accountID == "" || !ValidKeyID(keyID) || (budget != nil && *budget < 0) {
		return KeyBudget{}, ErrPrepaidInvalid
	}
	var out KeyBudget
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		kr, err := ensureKeyRowTx(ctx, conn, accountID, keyID, now)
		if err != nil {
			return err
		}
		kr.budget = budget
		if resetSpent {
			kr.epoch = max(now.UTC().UnixNano(), kr.epoch+1)
			if kr.spent, err = rebaseKeyRequestsTx(ctx, conn, accountID, keyID, kr.epoch); err != nil {
				return err
			}
		}
		if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_key_budgets SET budget_credits = ?, spent_credits = ?, epoch_unix_ns = ?, updated_at_utc = ?
 WHERE account_id = ? AND key_id = ?`, nullableCredits(kr.budget), kr.spent, kr.epoch, now.UTC().Format(time.RFC3339Nano), accountID, keyID); err != nil {
			return fmt.Errorf("key budget: update: %w", err)
		}
		out = keyBudgetView(keyID, kr)
		return nil
	})
	if err != nil {
		return KeyBudget{}, err
	}
	return out, nil
}

// ResetKeySpend counts a key's spend again from now and keeps its budget.
func (s *Store) ResetKeySpend(ctx context.Context, accountID, keyID string, now time.Time) (KeyBudget, error) {
	if accountID == "" || !ValidKeyID(keyID) {
		return KeyBudget{}, ErrPrepaidInvalid
	}
	var out KeyBudget
	err := s.withImmediateTx(ctx, func(conn *sql.Conn) error {
		kr, err := ensureKeyRowTx(ctx, conn, accountID, keyID, now)
		if err != nil {
			return err
		}
		kr.epoch = max(now.UTC().UnixNano(), kr.epoch+1)
		if kr.spent, err = rebaseKeyRequestsTx(ctx, conn, accountID, keyID, kr.epoch); err != nil {
			return err
		}
		if _, err := conn.ExecContext(ctx, `
UPDATE prepaid_key_budgets SET spent_credits = ?, epoch_unix_ns = ?, updated_at_utc = ?
 WHERE account_id = ? AND key_id = ?`, kr.spent, kr.epoch, now.UTC().Format(time.RFC3339Nano), accountID, keyID); err != nil {
			return fmt.Errorf("key budget: reset: %w", err)
		}
		out = keyBudgetView(keyID, kr)
		return nil
	})
	if err != nil {
		return KeyBudget{}, err
	}
	return out, nil
}
