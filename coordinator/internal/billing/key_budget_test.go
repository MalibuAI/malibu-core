package billing

import (
	"context"
	"errors"
	"testing"
	"time"
)

func keyBudgetOf(t *testing.T, store *Store, account, key string) KeyBudget {
	t.Helper()
	all, err := store.KeyBudgets(context.Background(), account)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range all {
		if b.KeyID == key {
			return b
		}
	}
	return KeyBudget{KeyID: key}
}

func budgetPtr(v int64) *int64 { return &v }

// SPEC-052-R006: a key's budget caps the prepaid holds it can start; the
// refused hold is never written, other keys are unaffected, a retry's added
// bound is checked too, and a reset counts spend from then on.
func TestKeyBudgetCapsFleetPrepaidHolds(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	prepaidAccount(t, store, "acct", 1_000_000)
	admit := func(request, key string, bound int64, canStart bool) PrepaidDecision {
		t.Helper()
		d, err := store.AdmitPrepaidForKey(ctx, "acct", request, "model-a", key, bound, canStart, allowanceTestNow)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	if _, err := store.SetKeyBudget(ctx, "acct", "key_a", budgetPtr(500_000), false, allowanceTestNow); err != nil {
		t.Fatal(err)
	}
	if d := admit("r1", "key_a", 300_000, true); !d.Held {
		t.Fatalf("first request within budget: %+v", d)
	}
	if d := admit("r2", "key_a", 300_000, true); !d.KeyBudgetShort || d.Held || d.Short {
		t.Fatalf("request past the key budget: %+v", d)
	}
	checkPrepaid(t, store, "acct", PrepaidBalance{PaidCredits: 1_000_000, HeldCredits: 300_000})
	if d := admit("r2", "key_b", 300_000, true); !d.Held {
		t.Fatalf("a key without a budget was refused: %+v", d)
	}
	if d := admit("r1", "key_a", 300_000, false); !d.KeyBudgetShort || d.Held {
		t.Fatalf("a retry adding 300000 past the budget: %+v", d)
	}
	if d := admit("r1", "key_a", 100_000, false); !d.Held {
		t.Fatalf("a retry adding 100000 within the budget: %+v", d)
	}
	if got := keyBudgetOf(t, store, "acct", "key_a"); got.BudgetCredits == nil || *got.BudgetCredits != 500_000 || got.SpentCredits != 400_000 {
		t.Fatalf("key_a %+v", got)
	}
	if got := keyBudgetOf(t, store, "acct", "key_b"); got.BudgetCredits != nil || got.SpentCredits != 300_000 {
		t.Fatalf("key_b %+v", got)
	}

	reset, err := store.SetKeyBudget(ctx, "acct", "key_a", budgetPtr(500_000), true, allowanceTestNow.Add(time.Second))
	if err != nil || reset.SpentCredits != 0 {
		t.Fatalf("reset %+v err %v", reset, err)
	}
	d, err := store.AdmitPrepaidForKey(ctx, "acct", "r3", "model-a", "key_a", 300_000, true, allowanceTestNow.Add(2*time.Second))
	if err != nil || !d.Held {
		t.Fatalf("after reset: %+v err %v", d, err)
	}
	cleared, err := store.SetKeyBudget(ctx, "acct", "key_a", nil, false, allowanceTestNow.Add(3*time.Second))
	if err != nil || cleared.BudgetCredits != nil || cleared.SpentCredits != 700_000 {
		t.Fatalf("cleared budget %+v err %v (spend counts from the start again)", cleared, err)
	}
	if _, err := store.SetKeyBudget(ctx, "acct", "key_a", nil, true, allowanceTestNow); !errors.Is(err, ErrPrepaidInvalid) {
		t.Fatalf("reset without a budget: %v", err)
	}
	if _, err := store.SetKeyBudget(ctx, "acct", "bad key", budgetPtr(1), false, allowanceTestNow); !errors.Is(err, ErrPrepaidInvalid) {
		t.Fatalf("invalid key id: %v", err)
	}
	if _, err := store.SetKeyBudget(ctx, "acct", "key_a", budgetPtr(-1), false, allowanceTestNow); !errors.Is(err, ErrPrepaidInvalid) {
		t.Fatalf("negative budget: %v", err)
	}
	if _, err := store.AdmitPrepaidForKey(ctx, "acct", "r9", "model-a", "bad key", 1, true, allowanceTestNow); !errors.Is(err, ErrPrepaidInvalid) {
		t.Fatalf("invalid key id on admission: %v", err)
	}
}

// SPEC-052-R006: routed prepaid holds count against the same key budget.
func TestKeyBudgetCapsRoutedPrepaidHolds(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	seedPrepaidAccount(t, store, "acct-prepaid", 1_000)
	if _, err := store.SetKeyBudget(ctx, "acct-prepaid", "key_r", budgetPtr(300), false, now); err != nil {
		t.Fatal(err)
	}
	if d, err := store.AdmitPrepaidForKey(ctx, "acct-prepaid", "fleet-1", "test-model", "key_r", 100, true, now); err != nil || !d.Held {
		t.Fatalf("fleet hold: %+v err %v", d, err)
	}
	routed := func(request string) error {
		_, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID:           "acct-prepaid",
			RequestID:           request,
			Model:               "deepseek/deepseek-v4.1-flash-uncensored",
			NormalizedModel:     "deepseek/deepseek-v4.1-flash-uncensored",
			Funding:             RoutedFundingPrepaid,
			MaxPromptTokens:     100_000,
			MaxOutputTokens:     50_000,
			PromptRatePerMtok:   1000,
			CompletionRateMtok:  2000,
			GlobalMultiplierPPM: 1_000_000,
			KeyID:               "key_r",
			Now:                 now,
		})
		return err
	}
	if err := routed("routed-1"); err != nil {
		t.Fatalf("routed hold of 200 within a 300 budget after 100 spent: %v", err)
	}
	if err := routed("routed-2"); !errors.Is(err, ErrKeyBudgetExceeded) {
		t.Fatalf("routed hold past the budget: %v", err)
	}
	var holds int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM routed_holds WHERE request_id = 'routed-2'`).Scan(&holds); err != nil || holds != 0 {
		t.Fatalf("refused routed hold was written: %d %v", holds, err)
	}
	if got := keyBudgetOf(t, store, "acct-prepaid", "key_r"); got.SpentCredits != 300 {
		t.Fatalf("spend across fleet and routed: %+v", got)
	}
}
