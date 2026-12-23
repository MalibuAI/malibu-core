package billing

import (
	"context"
	"testing"
	"time"
)

// The check before a transfer is signed gives the same answer as the claim
// after it, and writes nothing.
func TestRevalidatePayoutReadyMatchesTheClaim(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	now := time.Now().UTC()
	insertCreditWithOperator(t, store.db, "a", "provider-a", now.Add(-time.Hour), 100)
	insertCreditWithOperator(t, store.db, "b", "provider-a", now.Add(-time.Hour), 200)
	insertCreditWithOperator(t, store.db, "c", "provider-b", now.Add(-time.Hour), 400)
	settleNow(t, store, maturityConfig(0, 0))
	payoutID := func(provider string) int64 {
		return scalar(t, store.db, `SELECT id FROM ledger_payout_ready WHERE provider_id = ?`, provider)
	}
	check := func(id int64) PayoutReadyCheck {
		t.Helper()
		conn, err := store.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		got, err := store.RevalidatePayoutReadyTx(ctx, conn, id, nil)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	a, b := payoutID("provider-a"), payoutID("provider-b")
	if got := check(a); got != (PayoutReadyCheck{Ready: true, SourcesValid: true}) {
		t.Fatalf("untouched row: %+v", got)
	}
	// Settled credits stay valid sources whatever the maturity period becomes.
	if err := store.ApplySettlementMaturity(ctx, maturityConfig(48, 720)); err != nil {
		t.Fatal(err)
	}
	if got := check(a); !got.SourcesValid {
		t.Fatalf("a longer period invalidated a settled row: %+v", got)
	}

	if _, err := store.db.Exec(`UPDATE ledger_payout_ready SET provider_credits = provider_credits + 1 WHERE id = ?`, a); err != nil {
		t.Fatal(err)
	}
	if got := check(a); !got.Ready || got.SourcesValid || got.Detail == "" {
		t.Fatalf("mismatched row: %+v", got)
	}
	if got := scalar(t, store.db, `SELECT provider_credits FROM ledger_payout_ready WHERE id = ? AND status = 'ready'`, a); got != 301 {
		t.Fatalf("the check changed the row: %d", got)
	}
	if claimed, err := store.ClaimPayoutReady(ctx, a, 300, "0xtx", "USDC-BASE"); err != nil || claimed {
		t.Fatalf("claim of the mismatched row: %v err %v", claimed, err)
	}

	if claimed, err := store.ClaimPayoutReady(ctx, b, 400, "0xtx-b", "USDC-BASE"); err != nil || !claimed {
		t.Fatalf("claim: %v err %v", claimed, err)
	}
	for _, id := range []int64{b, 9999} {
		if got := check(id); got.Ready {
			t.Fatalf("payout %d is not ready but got %+v", id, got)
		}
	}
}

// A reorg compensation has no source credits. The check before its transfer
// and the claim after it both accept it; any other row without sources fails.
func TestReorgCompensationPayoutHasNoSources(t *testing.T) {
	store := payoutReadyFixture(t)
	ctx := context.Background()
	seedProviderToken(t, store.db, "prov")
	orig, seq := seedOrphan(t, store, "prov", 900, 950, 900)
	key := compensationKey(orig, seq)
	if w := doPayoutReady(t, store, key, payoutReadyBodyMap("prov", key, 900), "application/json", "operator"); w.Code != 201 {
		t.Fatalf("compensation: %d %s", w.Code, w.Body.String())
	}
	id := scalar(t, store.db, `SELECT id FROM ledger_payout_ready WHERE idempotency_key = ?`, key)
	conn, err := store.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	comp, err := store.RevalidatePayoutReadyTx(ctx, conn, id, nil)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := store.RevalidatePayoutReadyTx(ctx, conn, orig, nil)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if !comp.SourcesValid || plain.SourcesValid {
		t.Fatalf("compensation %+v, row without sources %+v", comp, plain)
	}
	if claimed, err := store.ClaimPayoutReady(ctx, id, 900, "0xtx", "USDC-BASE"); err != nil || !claimed {
		t.Fatalf("claim: %v err %v", claimed, err)
	}
}
