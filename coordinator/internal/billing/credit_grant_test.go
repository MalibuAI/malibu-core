package billing

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestGrantCreditsAddsBonusOnce(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	seedGoogleSignInForTest(t, store, "acct_g", "1001")
	in := GrantCreditsInput{AccountID: "acct_g", AmountUSD: 25, Note: `goodwill "credit"`, IdempotencyKey: "k1"}

	// Concurrent calls with one key grant once.
	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = store.GrantCredits(ctx, in, grantTestNow)
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	res, err := store.GrantCredits(ctx, in, grantTestNow.Add(time.Hour))
	if err != nil || !res.Replayed || res.GrantID == 0 || res.AmountCredits != 25_000_000 || res.BonusAvailableCredits != 25_000_000 {
		t.Fatalf("replay = %+v %v", res, err)
	}
	for name, change := range map[string]func(*GrantCreditsInput){
		"amount": func(g *GrantCreditsInput) { g.AmountUSD = 26 },
		"note":   func(g *GrantCreditsInput) { g.Note = "other" },
	} {
		other := in
		change(&other)
		if _, err := store.GrantCredits(ctx, other, grantTestNow); !errors.Is(err, ErrCreditGrantKeyConflict) {
			t.Fatalf("key reuse with another %s: %v", name, err)
		}
	}

	// A new key adds to the balance.
	in.IdempotencyKey = "k2"
	res, err = store.GrantCredits(ctx, in, grantTestNow)
	if err != nil || res.Replayed || res.BonusAvailableCredits != 50_000_000 {
		t.Fatalf("second grant = %+v %v", res, err)
	}
	bal, err := store.PrepaidBalanceFor(ctx, "acct_g")
	if err != nil || bal.PaidCredits != 0 || bal.PromoGranted != 50_000_000 || bal.RawUSDCAvailable() != 0 {
		t.Fatalf("balance = %+v %v", bal, err)
	}
	var rows int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM promo_credit_events WHERE account_id = 'acct_g' AND source = 'admin_grant'`).Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("event rows = %d %v", rows, err)
	}
}

// Two accounts whose IDs and keys join to the same text keep separate grants.
func TestGrantCreditsKeysArePerAccount(t *testing.T) {
	store := openTestBillingStore(t)
	seedGoogleSignInForTest(t, store, "a", "1001")
	seedGoogleSignInForTest(t, store, "a:b", "1002")
	for _, in := range []GrantCreditsInput{
		{AccountID: "a", AmountUSD: 5, Note: "n", IdempotencyKey: "b:c"},
		{AccountID: "a:b", AmountUSD: 5, Note: "n", IdempotencyKey: "c"},
	} {
		if res, err := store.GrantCredits(context.Background(), in, grantTestNow); err != nil || res.Replayed || res.BonusAvailableCredits != 5_000_000 {
			t.Fatalf("%s: %+v %v", in.AccountID, res, err)
		}
	}
}

func TestGrantCreditsRefusals(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	grant := func(in GrantCreditsInput) error {
		_, err := store.GrantCredits(ctx, in, grantTestNow)
		return err
	}
	seedGoogleSignInForTest(t, store, "acct_a", "1001")
	valid := GrantCreditsInput{AccountID: "acct_a", AmountUSD: 25, Note: "n", IdempotencyKey: "k"}
	for name, change := range map[string]func(*GrantCreditsInput){
		"zero":        func(g *GrantCreditsInput) { g.AmountUSD = 0 },
		"negative":    func(g *GrantCreditsInput) { g.AmountUSD = -1 },
		"over cap":    func(g *GrantCreditsInput) { g.AmountUSD = MaxCreditGrantUSD + 1 },
		"no key":      func(g *GrantCreditsInput) { g.IdempotencyKey = " " },
		"long key":    func(g *GrantCreditsInput) { g.IdempotencyKey = strings.Repeat("k", maxCreditGrantKeyLen+1) },
		"no note":     func(g *GrantCreditsInput) { g.Note = "" },
		"control":     func(g *GrantCreditsInput) { g.Note = "a\nb" },
		"bad account": func(g *GrantCreditsInput) { g.AccountID = "acct a" },
	} {
		in := valid
		change(&in)
		if err := grant(in); !errors.Is(err, ErrCreditGrantInvalid) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	typo := valid
	typo.AccountID = "acct_typo"
	if err := grant(typo); !errors.Is(err, ErrCreditGrantUnknownAccount) {
		t.Fatalf("unknown account: %v", err)
	}
	if _, err := store.FreezeAccount(ctx, "acct_a", "review", grantTestNow); err != nil {
		t.Fatal(err)
	}
	if err := grant(valid); !errors.Is(err, ErrCreditGrantBlocked) {
		t.Fatalf("frozen account: %v", err)
	}
	seedGoogleSignInForTest(t, store, "acct_owes", "1003")
	if _, err := store.db.ExecContext(ctx, `INSERT INTO prepaid_stripe_customers (account_id, stripe_customer_id, clawback_owed_credits, created_at_utc, updated_at_utc) VALUES ('acct_owes', 'cus_owes', 1, ?1, ?1)`, grantTestNow.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	owes := valid
	owes.AccountID = "acct_owes"
	if err := grant(owes); !errors.Is(err, ErrCreditGrantBlocked) {
		t.Fatalf("owed clawback: %v", err)
	}
	var rows int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM promo_credit_events`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("a refused grant wrote %d rows %v", rows, err)
	}
	// The cap itself is allowed.
	seedGoogleSignInForTest(t, store, "acct_cap", "1002")
	if err := grant(GrantCreditsInput{AccountID: "acct_cap", AmountUSD: MaxCreditGrantUSD, Note: "n", IdempotencyKey: "k"}); err != nil {
		t.Fatalf("cap amount: %v", err)
	}
}

// A retry after the account was frozen still answers for the first grant and
// reports nothing spendable.
func TestGrantCreditsReplayOnFrozenAccount(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	seedGoogleSignInForTest(t, store, "acct_g", "1001")
	in := GrantCreditsInput{AccountID: "acct_g", AmountUSD: 25, Note: "n", IdempotencyKey: "k"}
	first, err := store.GrantCredits(ctx, in, grantTestNow)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.FreezeAccount(ctx, "acct_g", "review", grantTestNow); err != nil {
		t.Fatal(err)
	}
	res, err := store.GrantCredits(ctx, in, grantTestNow)
	if err != nil || !res.Replayed || res.GrantID != first.GrantID || res.BonusAvailableCredits != 0 {
		t.Fatalf("replay while frozen = %+v %v", res, err)
	}
}

// A gift is not a purchase, so first-purchase promos stay open.
func TestGrantCreditsIsNotAPurchase(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	seedGoogleSignInForTest(t, store, "acct_g", "1001")
	if _, err := store.GrantCredits(ctx, GrantCreditsInput{AccountID: "acct_g", AmountUSD: 25, Note: "n", IdempotencyKey: "k"}, grantTestNow); err != nil {
		t.Fatal(err)
	}
	if prior, err := hasPriorPurchaseTx(ctx, store.db, "acct_g"); err != nil || prior {
		t.Fatalf("prior purchase = %v %v", prior, err)
	}
	if ok, err := store.HasSpendablePrepaidBalance(ctx, "acct_g"); err != nil || !ok {
		t.Fatalf("spendable = %v %v", ok, err)
	}
}
