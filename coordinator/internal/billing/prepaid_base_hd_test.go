package billing

import (
	"context"
	"errors"
	"fmt"
	"strings"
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

	if err := store.TouchBaseHDWatchChecks(ctx, []BaseHDWatchCheck{{AccountID: "acct_base_a", ScannedToBlock: 1250}}, now.Add(30*time.Second)); err != nil {
		t.Fatalf("TouchBaseHDWatchChecks: %v", err)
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
	if err := store.RecordRejectedBaseHDDepositTx(ctx, "acct_buyer", dustTx, "below_min_deposit", 1_000_000, 3006, now); err != nil {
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
	reeval1Usd, err := store.ReevaluableBaseHDRejectedTxHashes(ctx, "acct_buyer", 1_000_000, 10)
	if err != nil || len(reeval1Usd) != 0 {
		t.Fatalf("expected no reevaluables at 1M floor: %+v, %v", reeval1Usd, err)
	}
	reevalQuarter, err := store.ReevaluableBaseHDRejectedTxHashes(ctx, "acct_buyer", 250_000, 10)
	if err != nil || len(reevalQuarter) != 1 || reevalQuarter[0] != dustTx {
		t.Fatalf("expected dust tx in reevaluables at 250k floor: %+v, %v", reevalQuarter, err)
	}
}

func TestBaseHDCollisionSkipWatchRefreshAndSharedExchangeReferral(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	store.SetAffiliateConfig(config.AffiliateConfig{
		Enabled:              true,
		FirstDepositBonusBps: 1000,
		FirstDepositBonusCap: 5_000_000,
	})
	ctx := context.Background()
	now := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)

	// Index 0 collides with configured shared pay_to; GetOrCreateBaseDepositAddress must skip to index 1.
	const sharedPayTo = "0x0000000000000000000000000000000000000001"
	deriveWithCollision := func(idx uint32) (string, string, error) {
		addr := fmt.Sprintf("0x%040x", idx+1)
		if strings.EqualFold(addr, sharedPayTo) {
			return "", "", ErrBaseAddressCollidesPayTo
		}
		return addr, addr, nil
	}
	refAddr, err := store.GetOrCreateBaseDepositAddress(ctx, "acct_ref_exch", deriveWithCollision, 5000, now)
	if err != nil {
		t.Fatalf("GetOrCreateBaseDepositAddress(ref): %v", err)
	}
	if refAddr.DerivationIndex != 1 {
		t.Fatalf("DerivationIndex = %d, want 1 after skipping collision at 0", refAddr.DerivationIndex)
	}
	buyerAddr, err := store.GetOrCreateBaseDepositAddress(ctx, "acct_buyer_exch", deriveWithCollision, 5000, now)
	if err != nil {
		t.Fatalf("GetOrCreateBaseDepositAddress(buyer): %v", err)
	}
	if buyerAddr.DerivationIndex != 2 {
		t.Fatalf("DerivationIndex(buyer) = %d, want 2", buyerAddr.DerivationIndex)
	}

	if has, err := store.HasBaseDepositAddress(ctx, sharedPayTo); err != nil || has {
		t.Fatalf("HasBaseDepositAddress(sharedPayTo) = (%v, %v), want false", has, err)
	}
	if has, err := store.HasBaseDepositAddress(ctx, strings.ToUpper(refAddr.DepositAddress)); err != nil || !has {
		t.Fatalf("HasBaseDepositAddress(refAddr) = (%v, %v), want true", has, err)
	}

	// RefreshBaseHDWatchViewedIfStale only updates viewed_at_utc once minAge has elapsed.
	if err := store.RefreshBaseHDWatchViewedIfStale(ctx, "acct_ref_exch", 5*time.Minute, now.Add(time.Minute)); err != nil {
		t.Fatalf("RefreshBaseHDWatchViewedIfStale(fresh): %v", err)
	}
	var viewedBefore string
	_ = store.db.QueryRowContext(ctx, `SELECT viewed_at_utc FROM prepaid_base_hd_watch WHERE account_id = 'acct_ref_exch'`).Scan(&viewedBefore)
	if viewedBefore != now.UTC().Format(time.RFC3339Nano) {
		t.Fatalf("viewed_at_utc changed too early: got %q", viewedBefore)
	}
	later := now.Add(6 * time.Minute)
	if err := store.RefreshBaseHDWatchViewedIfStale(ctx, "acct_ref_exch", 5*time.Minute, later); err != nil {
		t.Fatalf("RefreshBaseHDWatchViewedIfStale(stale): %v", err)
	}
	var viewedAfter string
	_ = store.db.QueryRowContext(ctx, `SELECT viewed_at_utc FROM prepaid_base_hd_watch WHERE account_id = 'acct_ref_exch'`).Scan(&viewedAfter)
	if viewedAfter != later.UTC().Format(time.RFC3339Nano) {
		t.Fatalf("viewed_at_utc did not refresh after minAge: got %q", viewedAfter)
	}

	// Unrelated referrer and referred accounts withdrawing from the same exchange hot wallet
	// must NOT block the referral first-deposit bonus via prepaid_payments.payer.
	const exchangeHotWallet = "0x8888888888888888888888888888888888888888"
	if _, err := store.CreditBaseHDDeposit(ctx, "acct_ref_exch", exchangeHotWallet, refAddr.DepositAddressLow, "0x5555555555555555555555555555555555555555555555555555555555555555", 5_000_000, 5001, now); err != nil {
		t.Fatalf("CreditBaseHDDeposit(ref): %v", err)
	}
	dash, err := store.GetAffiliateDashboard(ctx, "acct_ref_exch", 101, 20, now)
	if err != nil {
		t.Fatalf("GetAffiliateDashboard: %v", err)
	}
	if _, created, err := store.AttributeReferral(ctx, "acct_buyer_exch", 204, dash.Code, now.Add(-time.Hour), "link", now); err != nil || !created {
		t.Fatalf("AttributeReferral: created=%v err=%v", created, err)
	}
	bonus, err := store.CreditBaseHDDeposit(ctx, "acct_buyer_exch", exchangeHotWallet, buyerAddr.DepositAddressLow, "0x6666666666666666666666666666666666666666666666666666666666666666", 10_000_000, 5002, now)
	if err != nil {
		t.Fatalf("CreditBaseHDDeposit(buyer): %v", err)
	}
	if bonus != 1_000_000 {
		t.Fatalf("expected 10%% bonus despite shared exchange hot wallet, got %d", bonus)
	}

	// Contrast: if a referrer's verified wallet (e.g. account_payout_wallets) funds the referee's
	// dedicated Base HD address directly, the asymmetric wallet guard MUST block the self-referral bonus!
	const refVerifiedWallet = "0x7777777777777777777777777777777777777777"
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO account_payout_wallets (account_id, wallet_address, chain, nonce, sig_hex, digest_hex, bound_at_utc)
VALUES ('acct_ref_exch', ?, 'base-mainnet', 'n1', '0xsig', '0xdigest', ?)`, refVerifiedWallet, now.UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("insert ref payout wallet: %v", err)
	}
	selfBuyerAddr, err := store.GetOrCreateBaseDepositAddress(ctx, "acct_self_hd", deriveWithCollision, 5000, now)
	if err != nil {
		t.Fatalf("GetOrCreateBaseDepositAddress(self_hd): %v", err)
	}
	if _, created, err := store.AttributeReferral(ctx, "acct_self_hd", 205, dash.Code, now.Add(-time.Hour), "link", now); err != nil || !created {
		t.Fatalf("AttributeReferral(self_hd): created=%v err=%v", created, err)
	}
	selfBonus, err := store.CreditBaseHDDeposit(ctx, "acct_self_hd", refVerifiedWallet, selfBuyerAddr.DepositAddressLow, "0x7777777777777777777777777777777777777777777777777777777777777777", 10_000_000, 5003, now)
	if err != nil {
		t.Fatalf("CreditBaseHDDeposit(self_hd): %v", err)
	}
	if selfBonus != 0 {
		t.Fatalf("expected 0 bonus when referrer's verified payout wallet funded Base HD deposit, got %d", selfBonus)
	}

	// Unrelated Stripe-funded accounts share literal payer='stripe' and must NOT falsely collide as shared_wallet.
	for _, stmt := range []struct {
		acct, nonce string
	}{
		{"acct_stripe_ref", "stripe:pi_ref_1"},
		{"acct_stripe_buyer", "stripe:pi_buyer_1"},
	} {
		if _, err := store.db.ExecContext(ctx, `
INSERT INTO prepaid_payments (payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before, status, tx_hash, created_at_utc, checked_at_utc, closed_at_utc)
VALUES ('stripe', ?, ?, 'stripe', 9000000, 0, ?, 'credited', ?, ?, ?, ?)`,
			stmt.nonce, stmt.acct, now.Unix(), stmt.nonce, now.UTC().Format(time.RFC3339Nano), now.UTC().Format(time.RFC3339Nano), now.UTC().Format(time.RFC3339Nano)); err != nil {
			t.Fatalf("insert stripe payment %s: %v", stmt.acct, err)
		}
	}
	wStripeRef, err := accountVerifiedWalletsTx(ctx, store.db, "acct_stripe_ref")
	if err != nil {
		t.Fatalf("accountVerifiedWalletsTx: %v", err)
	}
	if wStripeRef["stripe"] {
		t.Fatalf("expected literal 'stripe' payer excluded from verified wallets, got %+v", wStripeRef)
	}
}
