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
	if err != nil || cleared.BudgetCredits != nil || cleared.SpentCredits != 300_000 {
		t.Fatalf("cleared budget %+v err %v (removing a budget keeps the spend since the reset)", cleared, err)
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
	if d, err := store.AdmitPrepaidForKey(ctx, "acct-prepaid", "spill-1", "test-model", "key_r", 100, true, now); err != nil || !d.Held {
		t.Fatalf("fleet hold: %+v err %v", d, err)
	}
	routed := func(request string) (RoutedHold, error) {
		return store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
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
	}
	// A routed spillover of the fleet request counts on top of its fleet hold.
	hold, err := routed("spill-1")
	if err != nil {
		t.Fatalf("routed hold of 200 within a 300 budget after 100 spent: %v", err)
	}
	if _, err := routed("routed-2"); !errors.Is(err, ErrKeyBudgetExceeded) {
		t.Fatalf("routed hold past the budget: %v", err)
	}
	var holds int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM routed_holds WHERE request_id = 'routed-2'`).Scan(&holds); err != nil || holds != 0 {
		t.Fatalf("refused routed hold was written: %d %v", holds, err)
	}
	if got := keyBudgetOf(t, store, "acct-prepaid", "key_r"); got.SpentCredits != 300 {
		t.Fatalf("spend across fleet and routed: %+v", got)
	}
	// A fleet retry of the spilled request still sees the routed hold.
	if d, err := store.AdmitPrepaidForKey(ctx, "acct-prepaid", "spill-1", "test-model", "key_r", 1, false, now); err != nil || !d.KeyBudgetShort {
		t.Fatalf("fleet retry past the budget after spillover: %+v err %v", d, err)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: hold.HoldID, PromptTokens: 50_000, CompletionTokens: 0, Now: now}); err != nil {
		t.Fatal(err)
	}
	if got := keyBudgetOf(t, store, "acct-prepaid", "key_r"); got.SpentCredits != 150 {
		t.Fatalf("after the routed charge of 50 the key spent %+v, want 150", got)
	}
}

func grantPromo(t *testing.T, store *Store, account string, credits int64) {
	t.Helper()
	if _, err := store.db.ExecContext(context.Background(), `
INSERT INTO promo_credit_balances (account_id, granted_credits, spent_credits) VALUES (?, ?, 0)`, account, credits); err != nil {
		t.Fatal(err)
	}
}

// SPEC-052-R006: a charge counts once whatever pays for it (promo included),
// and a retry of a charged request keeps the earlier charge counted.
func TestKeyBudgetCountsChargesOnce(t *testing.T) {
	reqStore, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	prepaidAccount(t, store, "acct", 1_000_000)
	grantPromo(t, store, "acct", 400_000)
	if _, err := store.SetKeyBudget(ctx, "acct", "key_a", budgetPtr(10_000_000), false, allowanceTestNow); err != nil {
		t.Fatal(err)
	}
	if d, err := store.AdmitPrepaidForKey(ctx, "acct", "r1", "model-a", "key_a", 600_000, true, allowanceTestNow); err != nil || !d.Held {
		t.Fatalf("admission %+v err %v", d, err)
	}
	if got := keyBudgetOf(t, store, "acct", "key_a"); got.SpentCredits != 600_000 {
		t.Fatalf("held promo 400000 + USDC 200000, key spent %+v", got)
	}
	gross := writeAllowanceAttempt(t, reqStore, store, "acct", "r1", "coord-1", 0, "provider-a")
	if err := store.ClosePrepaidHold(ctx, "acct", "r1", allowanceTestNow); err != nil {
		t.Fatal(err)
	}
	if n, err := store.ChargePrepaidHolds(ctx, allowanceTestNow.Add(prepaidChargeDelay), time.Hour); err != nil || n != 1 {
		t.Fatalf("charged %d err %v", n, err)
	}
	if got := keyBudgetOf(t, store, "acct", "key_a"); got.SpentCredits != gross {
		t.Fatalf("charged %d (promo-funded), key spent %+v", gross, got)
	}
	if d, err := store.AdmitPrepaidForKey(ctx, "acct", "r1", "model-a", "key_a", 10_000, false, allowanceTestNow); err != nil || !d.Held {
		t.Fatalf("retry %+v err %v", d, err)
	}
	if got := keyBudgetOf(t, store, "acct", "key_a"); got.SpentCredits != gross+10_000 {
		t.Fatalf("reopened charged request, key spent %+v, want %d", got, gross+10_000)
	}
}

// SPEC-052-R006: after a reset, a retry of an earlier request counts what it
// adds; a spent-out key starts nothing, not even a zero bound.
func TestKeyBudgetResetCountsRetriesOfEarlierRequests(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	prepaidAccount(t, store, "acct", 10_000_000)
	admit := func(request string, bound int64, canStart bool) PrepaidDecision {
		t.Helper()
		d, err := store.AdmitPrepaidForKey(ctx, "acct", request, "model-a", "key_a", bound, canStart, allowanceTestNow.Add(2*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	if _, err := store.SetKeyBudget(ctx, "acct", "key_a", budgetPtr(500_000), false, allowanceTestNow); err != nil {
		t.Fatal(err)
	}
	if d := admit("old", 100_000, true); !d.Held {
		t.Fatalf("%+v", d)
	}
	if _, err := store.SetKeyBudget(ctx, "acct", "key_a", budgetPtr(500_000), true, allowanceTestNow.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if d := admit("old", 400_000, false); !d.Held {
		t.Fatalf("retry within the budget %+v", d)
	}
	if d := admit("old", 400_000, false); !d.KeyBudgetShort {
		t.Fatalf("second retry past the budget %+v", d)
	}
	if d := admit("new", 200_000, true); !d.KeyBudgetShort {
		t.Fatalf("new request past the budget %+v", d)
	}
	if d := admit("new", 100_000, true); !d.Held {
		t.Fatalf("new request within the budget %+v", d)
	}
	if got := keyBudgetOf(t, store, "acct", "key_a"); got.SpentCredits != 500_000 {
		t.Fatalf("spent %+v", got)
	}
	if d := admit("zero", 0, true); !d.KeyBudgetShort {
		t.Fatalf("a spent-out key started a zero-bound request %+v", d)
	}
}

// SPEC-052-R006: a request's spend stays with the key that started it; a
// retry under another key is refused while either key has a budget, and
// cost from before a key took a request over is not that key's.
func TestKeyBudgetRetryUnderAnotherKey(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	prepaidAccount(t, store, "acct", 10_000_000)
	admit := func(request, key string, bound int64, canStart bool) PrepaidDecision {
		t.Helper()
		d, err := store.AdmitPrepaidForKey(ctx, "acct", request, "model-a", key, bound, canStart, allowanceTestNow)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	for _, k := range []string{"key_a", "key_c"} {
		if _, err := store.SetKeyBudget(ctx, "acct", k, budgetPtr(500_000), false, allowanceTestNow); err != nil {
			t.Fatal(err)
		}
	}
	if d := admit("r1", "key_a", 100_000, true); !d.Held {
		t.Fatalf("%+v", d)
	}
	if d := admit("r1", "key_b", 300_000, false); !d.KeyBudgetShort {
		t.Fatalf("another key added to a budgeted key's request %+v", d)
	}
	if d := admit("r1", "", 300_000, false); !d.KeyBudgetShort {
		t.Fatalf("a keyless retry added to a budgeted key's request %+v", d)
	}
	if d := admit("r9", "", 400_000, true); !d.Held {
		t.Fatalf("%+v", d)
	}
	if d := admit("r9", "key_c", 200_000, false); !d.Held {
		t.Fatalf("%+v", d)
	}
	if got := keyBudgetOf(t, store, "acct", "key_c"); got.SpentCredits != 200_000 {
		t.Fatalf("key_c took over a keyless request: %+v, want only its own 200000", got)
	}
	if got := keyBudgetOf(t, store, "acct", "key_a"); got.SpentCredits != 100_000 {
		t.Fatalf("key_a %+v", got)
	}
}

// SPEC-052-R006: a rotated key's replacement keeps its budget and spend.
func TestKeyBudgetInheritOnRotation(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	prepaidAccount(t, store, "acct", 10_000_000)
	if _, err := store.SetKeyBudget(ctx, "acct", "key_old", budgetPtr(500_000), false, allowanceTestNow); err != nil {
		t.Fatal(err)
	}
	if d, err := store.AdmitPrepaidForKey(ctx, "acct", "r1", "model-a", "key_old", 300_000, true, allowanceTestNow); err != nil || !d.Held {
		t.Fatalf("%+v err %v", d, err)
	}
	got, err := store.InheritKeyBudget(ctx, "acct", "key_old", "key_new", allowanceTestNow)
	if err != nil || got.BudgetCredits == nil || *got.BudgetCredits != 500_000 || got.SpentCredits != 300_000 {
		t.Fatalf("inherited %+v err %v", got, err)
	}
	if d, err := store.AdmitPrepaidForKey(ctx, "acct", "r2", "model-a", "key_new", 300_000, true, allowanceTestNow); err != nil || !d.KeyBudgetShort {
		t.Fatalf("replacement key went past the inherited budget %+v err %v", d, err)
	}
	if old := keyBudgetOf(t, store, "acct", "key_old"); old.BudgetCredits != nil {
		t.Fatalf("old key kept its budget %+v", old)
	}
	if _, err := store.InheritKeyBudget(ctx, "acct", "key_new", "key_new", allowanceTestNow); !errors.Is(err, ErrPrepaidInvalid) {
		t.Fatalf("self inherit: %v", err)
	}
}
