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

func TestBaseDepositAddress_MonotonicImmutableAndPreservesWatermark(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

	derive := func(idx uint32) (string, string, error) {
		low := fmt.Sprintf("0x%040x", idx+1)
		return low, low, nil
	}

	a0, err := store.GetOrCreateBaseDepositAddress(ctx, "acct_base_a", derive, 1000, now)
	if err != nil {
		t.Fatalf("acct_base_a: %v", err)
	}
	if a0.DerivationIndex != 0 || a0.FromBlock != 1000 || a0.LastCheckedBlock != 1000 {
		t.Fatalf("unexpected initial assignment: %+v", a0)
	}

	if err := store.TouchBaseHDWatchCheck(ctx, "acct_base_a", 1250, now.Add(30*time.Second)); err != nil {
		t.Fatalf("TouchBaseHDWatchCheck: %v", err)
	}

	// Re-viewing refreshes viewed_at_utc without resetting from_block or last_checked_block.
	a0Again, err := store.GetOrCreateBaseDepositAddress(ctx, "acct_base_a", derive, 1300, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("acct_base_a again: %v", err)
	}
	if a0Again.DerivationIndex != a0.DerivationIndex || a0Again.DepositAddress != a0.DepositAddress {
		t.Fatalf("address mutated: got %+v, want %+v", a0Again, a0)
	}
	if a0Again.FromBlock != 1000 || a0Again.LastCheckedBlock != 1250 {
		t.Fatalf("watch watermark regressed/clobbered: from=%d checked=%d", a0Again.FromBlock, a0Again.LastCheckedBlock)
	}

	a1, err := store.GetOrCreateBaseDepositAddress(ctx, "acct_base_b", derive, 1300, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("acct_base_b: %v", err)
	}
	if a1.DerivationIndex != 1 {
		t.Fatalf("acct_base_b index = %d, want 1", a1.DerivationIndex)
	}

	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_base_deposit_addresses SET deposit_address = '0xbad' WHERE account_id = 'acct_base_a'`); err == nil {
		t.Fatalf("expected UPDATE on prepaid_base_deposit_addresses to fail")
	}
	if _, err := store.db.ExecContext(ctx, `DELETE FROM prepaid_base_deposit_addresses WHERE account_id = 'acct_base_a'`); err == nil {
		t.Fatalf("expected DELETE on prepaid_base_deposit_addresses to fail")
	}
}

func TestCreditBaseHDDeposit_IdempotentConcurrentAndBatchSafe(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

	derive := func(idx uint32) (string, string, error) {
		low := fmt.Sprintf("0x%040x", idx+10)
		return low, low, nil
	}
	addrA, err := store.GetOrCreateBaseDepositAddress(ctx, "acct_base_1", derive, 2000, now)
	if err != nil {
		t.Fatalf("GetOrCreateBaseDepositAddress(A): %v", err)
	}
	addrB, err := store.GetOrCreateBaseDepositAddress(ctx, "acct_base_2", derive, 2000, now)
	if err != nil {
		t.Fatalf("GetOrCreateBaseDepositAddress(B): %v", err)
	}

	const txHash = "0x1111111111111111111111111111111111111111111111111111111111111111"
	const exchangeHotWallet = "0x9999999999999999999999999999999999999999"

	// 10-way concurrent replay race on acct_base_1.
	var wg sync.WaitGroup
	var okCount, dupCount atomic.Int32
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, cErr := store.CreditBaseHDDeposit(ctx, "acct_base_1", exchangeHotWallet, addrA.DepositAddressLow, txHash, 8_900_000, 2005, now)
			switch {
			case cErr == nil:
				okCount.Add(1)
			case errors.Is(cErr, ErrDepositTxAlreadyUsed):
				dupCount.Add(1)
			default:
				t.Errorf("unexpected error: %v", cErr)
			}
		}()
	}
	wg.Wait()
	if okCount.Load() != 1 || dupCount.Load() != 9 {
		t.Fatalf("concurrent credit: ok=%d dup=%d, want 1 and 9", okCount.Load(), dupCount.Load())
	}

	// Same batch withdrawal tx can simultaneously credit a distinct recipient acct_base_2.
	if _, err := store.CreditBaseHDDeposit(ctx, "acct_base_2", exchangeHotWallet, addrB.DepositAddressLow, txHash, 12_340_000, 2005, now); err != nil {
		t.Fatalf("batch withdrawal credit acct_base_2: %v", err)
	}

	bal1, err := store.PrepaidBalanceFor(ctx, "acct_base_1")
	if err != nil || bal1.PaidCredits != 8_900_000 {
		t.Fatalf("bal1 = (%+v, %v), want PaidCredits=8900000", bal1, err)
	}
	bal2, err := store.PrepaidBalanceFor(ctx, "acct_base_2")
	if err != nil || bal2.PaidCredits != 12_340_000 {
		t.Fatalf("bal2 = (%+v, %v), want PaidCredits=12340000", bal2, err)
	}

	// Wrong recipient address for account fails closed.
	if _, err := store.CreditBaseHDDeposit(ctx, "acct_base_1", exchangeHotWallet, addrB.DepositAddressLow, "0x2222222222222222222222222222222222222222222222222222222222222222", 1_000_000, 2006, now); !errors.Is(err, ErrBaseAddressMismatch) {
		t.Fatalf("wrong address err = %v, want ErrBaseAddressMismatch", err)
	}
}

func TestCreditBaseHDDeposit_AffiliateBonusSelfReferralAndRejectedThreshold(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	store.SetAffiliateConfig(config.AffiliateConfig{
		Enabled:              true,
		FirstDepositBonusBps: 1000, // 10%
		FirstDepositBonusCap: 5_000_000,
	})
	ctx := context.Background()
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

	dash, err := store.GetAffiliateDashboard(ctx, "acct_ref", 101, 20, now)
	if err != nil {
		t.Fatalf("GetAffiliateDashboard: %v", err)
	}
	if _, created, err := store.AttributeReferral(ctx, "acct_buyer", 203, dash.Code, now.Add(-time.Hour), "link", now); err != nil || !created {
		t.Fatalf("AttributeReferral: created=%v err=%v", created, err)
	}

	addr, err := store.GetOrCreateBaseDepositAddress(ctx, "acct_buyer", func(idx uint32) (string, string, error) {
		return "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", nil
	}, 3000, now)
	if err != nil {
		t.Fatalf("GetOrCreateBaseDepositAddress: %v", err)
	}

	const tx1 = "0x3333333333333333333333333333333333333333333333333333333333333333"
	bonus, err := store.CreditBaseHDDeposit(ctx, "acct_buyer", "0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", addr.DepositAddressLow, tx1, 10_000_000, 3005, now)
	if err != nil {
		t.Fatalf("CreditBaseHDDeposit: %v", err)
	}
	if bonus != 1_000_000 {
		t.Fatalf("first deposit bonus = %d, want 1000000", bonus)
	}

	// Rejected tx threshold re-evaluation: 500k dust rejected at $1.00 floor, re-checked when lowered to $0.25.
	const dustTx = "0x4444444444444444444444444444444444444444444444444444444444444444"
	if err := store.RecordRejectedBaseHDDepositTx(ctx, "acct_buyer", dustTx, "below_min_deposit", 1_000_000, now); err != nil {
		t.Fatalf("RecordRejectedBaseHDDepositTx: %v", err)
	}
	rejAt1Usd, err := store.RejectedBaseHDDepositTxHashes(ctx, "acct_buyer", []string{dustTx}, 1_000_000)
	if err != nil || !rejAt1Usd[dustTx] {
		t.Fatalf("expected dust tx skipped at 1M floor: %+v, %v", rejAt1Usd, err)
	}
	rejAtQuarter, err := store.RejectedBaseHDDepositTxHashes(ctx, "acct_buyer", []string{dustTx}, 250_000)
	if err != nil || rejAtQuarter[dustTx] {
		t.Fatalf("expected dust tx re-evaluated at 250k floor: %+v, %v", rejAtQuarter, err)
	}
}
