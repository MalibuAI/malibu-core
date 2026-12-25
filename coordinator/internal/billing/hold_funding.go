package billing

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Shared funding rules for the gateway-metered hold lanes (routed §2.1d and
// media §2.1e). Each lane maps the sentinels below to its own error.

// KeyBudgetExceededMessage is the SPEC-052-R006 refusal text every hold lane
// returns to the buyer.
const KeyBudgetExceededMessage = "This API key has reached its spending budget; raise or reset it in the console"

// KeyModelNotAllowedMessage is the SPEC-052-R006 refusal text returned when
// a key with a non-empty allowed_models allowlist requests another model.
const KeyModelNotAllowedMessage = "This API key is not allowed to use the requested model"

var (
	errAutoAllowanceExhausted = errors.New("auto funding: allowance exhausted")
	errAutoBillingUnsupported = errors.New("auto funding: account billing mode unsupported")
)

// prepaidKnownTx reports whether the account can pay from a prepaid balance:
// it has a USDC balance row, a promo balance row, or a linked wallet.
func prepaidKnownTx(ctx context.Context, q allowanceDB, accountID string) (bool, error) {
	var known int
	if err := q.QueryRowContext(ctx, `
SELECT EXISTS(SELECT 1 FROM prepaid_balances WHERE account_id = ?1)
    OR EXISTS(SELECT 1 FROM promo_credit_balances WHERE account_id = ?1)
    OR EXISTS(SELECT 1 FROM account_wallet_links WHERE account_id = ?1)`, accountID).Scan(&known); err != nil {
		return false, fmt.Errorf("billing: prepaid lookup: %w", err)
	}
	return known == 1, nil
}

// selectAutoFundingTx resolves funding "auto" for a hold of bound credits
// (inside the admit's BEGIN IMMEDIATE transaction):
// the day's stake allowance when it covers the whole bound; otherwise the
// prepaid balance when overage is on and the account is prepaid-known; an
// account with neither is unsupported (SPEC-050-R007, SPEC-052).
func selectAutoFundingTx(ctx context.Context, q *sql.Conn, accountID, day string, bound int64, now time.Time) (string, error) {
	// Without a grant the day's spend and holds cannot change the answer
	// (every case below needs granted > 0), so skip them: most auto admits
	// are prepaid accounts with no allowance.
	var granted, spent, held int64
	if err := q.QueryRowContext(ctx, `SELECT COALESCE((SELECT granted_credits FROM allowance_grants WHERE account_id = ? AND day = ?), 0)`, accountID, day).Scan(&granted); err != nil {
		return "", fmt.Errorf("allowance: grant: %w", err)
	}
	if granted > 0 {
		var err error
		if granted, spent, held, err = allowanceBalanceTx(ctx, q, accountID, day, now); err != nil {
			return "", err
		}
	}
	overage, err := allowanceOverage(ctx, q, accountID)
	if err != nil {
		return "", err
	}
	known, err := prepaidKnownTx(ctx, q, accountID)
	if err != nil {
		return "", err
	}
	remaining := remainingAllowance(granted, spent, held)
	switch {
	case granted > 0 && remaining > 0 && remaining >= bound:
		return RoutedFundingAllowance, nil
	case granted > 0:
		if !overage || !known {
			return "", errAutoAllowanceExhausted
		}
		return RoutedFundingPrepaid, nil
	default:
		if !known {
			return "", errAutoBillingUnsupported
		}
		return RoutedFundingPrepaid, nil
	}
}
