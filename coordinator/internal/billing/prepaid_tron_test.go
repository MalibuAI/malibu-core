package billing

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

func TestTronDepositAddress_MonotonicAndImmutable(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

	derive := func(idx uint32) (string, string, error) {
		return fmt.Sprintf("TTestAddr%025d", idx), fmt.Sprintf("41%040x", idx+1), nil
	}

	a0, err := store.GetOrCreateTronDepositAddress(ctx, "acct_a", derive, now)
	if err != nil {
		t.Fatalf("acct_a: %v", err)
	}
	if a0.DerivationIndex != 0 {
		t.Fatalf("acct_a index = %d, want 0", a0.DerivationIndex)
	}

	// Repeated call returns the exact same immutable address and index.
	a0Again, err := store.GetOrCreateTronDepositAddress(ctx, "acct_a", derive, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("acct_a again: %v", err)
	}
	if a0Again.DerivationIndex != a0.DerivationIndex || a0Again.TronAddress != a0.TronAddress || a0Again.TronHexAddress != a0.TronHexAddress {
		t.Fatalf("acct_a address mutated: got %+v, want %+v", a0Again, a0)
	}

	a1, err := store.GetOrCreateTronDepositAddress(ctx, "acct_b", derive, now)
	if err != nil {
		t.Fatalf("acct_b: %v", err)
	}
	if a1.DerivationIndex != 1 {
		t.Fatalf("acct_b index = %d, want 1", a1.DerivationIndex)
	}

	// Immutability triggers prevent UPDATE or DELETE.
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_tron_deposit_addresses SET tron_address = 'TBad' WHERE account_id = 'acct_a'`); err == nil {
		t.Fatalf("expected UPDATE on prepaid_tron_deposit_addresses to fail")
	}
	if _, err := store.db.ExecContext(ctx, `DELETE FROM prepaid_tron_deposit_addresses WHERE account_id = 'acct_a'`); err == nil {
		t.Fatalf("expected DELETE on prepaid_tron_deposit_addresses to fail")
	}
}

func TestCreditTronDeposit_IdempotentAndConcurrent(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

	addr, err := store.GetOrCreateTronDepositAddress(ctx, "acct_tron_1", func(idx uint32) (string, string, error) {
		return "TUEZSdKsoDHQMeZwihtdoBiN46zxhGWYdH", "41c8398e3900b695932631b319c30a0a629880f27c", nil
	}, now)
	if err != nil {
		t.Fatalf("GetOrCreateTronDepositAddress: %v", err)
	}

	const txid = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const amount = int64(19_000_000) // $19.00

	// Concurrent 10-way double-submit race.
	var wg sync.WaitGroup
	var succeeded atomic.Int32
	var dupCount atomic.Int32
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, cErr := store.CreditTronDeposit(ctx, "acct_tron_1", "TSender111111111111111111111111111", addr.TronAddress, txid, amount, 68000000, now.UnixMilli(), now)
			if cErr == nil {
				succeeded.Add(1)
			} else if errors.Is(cErr, ErrDepositTxAlreadyUsed) {
				dupCount.Add(1)
			} else {
				t.Errorf("unexpected error: %v", cErr)
			}
		}()
	}
	wg.Wait()
	if succeeded.Load() != 1 || dupCount.Load() != 9 {
		t.Fatalf("concurrent credit: succeeded=%d, dup=%d, want 1 and 9", succeeded.Load(), dupCount.Load())
	}

	bal, err := store.PrepaidBalanceFor(ctx, "acct_tron_1")
	if err != nil {
		t.Fatalf("PrepaidBalanceFor: %v", err)
	}
	if bal.PaidCredits != amount {
		t.Fatalf("PaidCredits = %d, want %d", bal.PaidCredits, amount)
	}

	credited, err := store.IsTronDepositCreditedToAccount(ctx, "acct_tron_1", txid)
	if err != nil || !credited {
		t.Fatalf("IsTronDepositCreditedToAccount = (%v, %v), want true", credited, err)
	}

	// Wrong recipient address for account is rejected.
	if _, err := store.CreditTronDeposit(ctx, "acct_tron_1", "TSender", "TWrongAddress", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", amount, 68000001, now.UnixMilli(), now); !errors.Is(err, ErrTronAddressMismatch) {
		t.Fatalf("wrong address err = %v, want ErrTronAddressMismatch", err)
	}
}

func TestCreditTronDeposit_AffiliateBonusAndPlanUnlock(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	store.SetAffiliateConfig(config.AffiliateConfig{
		Enabled:              true,
		FirstDepositBonusBps: 1000, // 10%
		FirstDepositBonusCap: 5_000_000,
	})
	ctx := context.Background()
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

	// Referrer gets a code and referee is attributed.
	dash, err := store.GetAffiliateDashboard(ctx, "acct_ref", 101, 20, now)
	if err != nil {
		t.Fatalf("GetAffiliateDashboard: %v", err)
	}
	if _, created, err := store.AttributeReferral(ctx, "acct_buyer", 203, dash.Code, now.Add(-time.Hour), "link", now); err != nil || !created {
		t.Fatalf("AttributeReferral: created=%v err=%v", created, err)
	}

	addr, err := store.GetOrCreateTronDepositAddress(ctx, "acct_buyer", func(idx uint32) (string, string, error) {
		return "TUEZSdKsoDHQMeZwihtdoBiN46zxhGWYdH", "41c8398e3900b695932631b319c30a0a629880f27c", nil
	}, now)
	if err != nil {
		t.Fatalf("GetOrCreateTronDepositAddress: %v", err)
	}

	bonus, err := store.CreditTronDeposit(ctx, "acct_buyer", "TSender111111111111111111111111111", addr.TronAddress, "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210", 20_000_000, 68000010, now.UnixMilli(), now)
	if err != nil {
		t.Fatalf("CreditTronDeposit: %v", err)
	}
	if bonus != 2_000_000 { // 10% of $20 = $2
		t.Fatalf("referral bonus = %d, want 2000000", bonus)
	}
	bal, err := store.PrepaidBalanceFor(ctx, "acct_buyer")
	if err != nil {
		t.Fatalf("PrepaidBalanceFor: %v", err)
	}
	if bal.PaidCredits != 20_000_000 || bal.PromoGranted != 2_000_000 {
		t.Fatalf("balance = %+v, want paid=20000000 promo=2000000", bal)
	}
}

func TestRejectedTronDepositTxIDs_IdempotentAndAccountScoped(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

	tx1 := "1111111111111111111111111111111111111111111111111111111111111111"
	tx2 := "2222222222222222222222222222222222222222222222222222222222222222"

	if err := store.RecordRejectedTronDepositTx(ctx, "acct_a", tx1, "below_min_deposit", 5_000_000, now); err != nil {
		t.Fatalf("RecordRejectedTronDepositTx(1): %v", err)
	}
	// Idempotent repeat insert must succeed without error.
	if err := store.RecordRejectedTronDepositTx(ctx, "acct_a", tx1, "below_min_deposit", 5_000_000, now.Add(time.Minute)); err != nil {
		t.Fatalf("RecordRejectedTronDepositTx(repeat): %v", err)
	}
	if err := store.RecordRejectedTronDepositTx(ctx, "acct_a", tx2, "not_creditable", 0, now); err != nil {
		t.Fatalf("RecordRejectedTronDepositTx(tx2): %v", err)
	}

	gotA, err := store.RejectedTronDepositTxIDs(ctx, "acct_a", []string{tx1, tx2}, 5_000_000)
	if err != nil {
		t.Fatalf("RejectedTronDepositTxIDs(acct_a): %v", err)
	}
	if !gotA[tx1] || !gotA[tx2] {
		t.Fatalf("acct_a rejected at 5M = %v, want tx1 and tx2", gotA)
	}

	// Lowering min_deposit_credits invalidates below_min_deposit (tx1) while keeping permanent rejections (tx2).
	gotLower, err := store.RejectedTronDepositTxIDs(ctx, "acct_a", []string{tx1, tx2}, 1_000_000)
	if err != nil {
		t.Fatalf("RejectedTronDepositTxIDs(lower): %v", err)
	}
	if gotLower[tx1] || !gotLower[tx2] {
		t.Fatalf("acct_a rejected at 1M = %v, want only tx2", gotLower)
	}

	// Account-scoped: rejecting tx1/tx2 for acct_a does not poison acct_b.
	gotB, err := store.RejectedTronDepositTxIDs(ctx, "acct_b", []string{tx1, tx2}, 5_000_000)
	if err != nil {
		t.Fatalf("RejectedTronDepositTxIDs(acct_b): %v", err)
	}
	if gotB[tx1] || gotB[tx2] {
		t.Fatalf("acct_b rejected = %v, want empty", gotB)
	}
}
