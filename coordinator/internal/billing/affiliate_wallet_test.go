package billing

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestAffiliate_WalletLinksBlockSelfReferralsEVMAndSolana(t *testing.T) {
	ctx := context.Background()
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	evmCanonical := "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
	solAddr := "9xQeWvG816bUx9EPjHmaT23yvVM2ZWbrrpZb9PusVFin"

	// Validation fails closed on unsupported chain or zero addresses.
	if err := store.SyncAccountWallet(ctx, "acct_bad", "bitcoin", evmCanonical, now); !errors.Is(err, ErrInvalidWalletIdentity) {
		t.Fatalf("expected ErrInvalidWalletIdentity for bad chain, got %v", err)
	}
	if err := store.SyncAccountWallet(ctx, "acct_bad", "evm", zeroEVMAddress, now); !errors.Is(err, ErrInvalidWalletIdentity) {
		t.Fatalf("expected ErrInvalidWalletIdentity for zero EVM addr, got %v", err)
	}
	if err := store.SyncAccountWallet(ctx, "acct_bad", "solana", "11111111111111111111111111111111", now); !errors.Is(err, ErrInvalidWalletIdentity) {
		t.Fatalf("expected ErrInvalidWalletIdentity for zero Solana addr, got %v", err)
	}
	if err := store.SyncAccountWallet(ctx, "acct_bad", "solana", "22222222222222222222222222222222", now); !errors.Is(err, ErrInvalidWalletIdentity) {
		t.Fatalf("expected ErrInvalidWalletIdentity for short decoded Solana key, got %v", err)
	}
	if err := store.SyncAccountWallet(ctx, "acct_bad", "solana", "zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz", now); !errors.Is(err, ErrInvalidWalletIdentity) {
		t.Fatalf("expected ErrInvalidWalletIdentity for >32-byte overflow Solana key, got %v", err)
	}

	// 1. EVM wallet referrer gets starter code without GitHub user ID.
	if err := store.SyncAccountWallet(ctx, "acct_evm_ref", "evm", strings.ToLower(evmCanonical), now); err != nil {
		t.Fatalf("SyncAccountWallet(evm ref): %v", err)
	}
	evmDash, err := store.GetAffiliateDashboard(ctx, "acct_evm_ref", 0, 20, now)
	if err != nil {
		t.Fatalf("GetAffiliateDashboard(evm ref): %v", err)
	}

	// Another account synced with the same EVM wallet (mixed-case EIP-55) is blocked as self-referral.
	if err := store.SyncAccountWallet(ctx, "acct_evm_clone", "evm", evmCanonical, now); err != nil {
		t.Fatalf("SyncAccountWallet(evm clone): %v", err)
	}
	if _, _, err := store.AttributeReferral(ctx, "acct_evm_clone", 0, evmDash.Code, now, "wallet_auth", now); !errors.Is(err, ErrAffiliateSelfReferral) {
		t.Fatalf("expected ErrAffiliateSelfReferral for matching EVM login wallets, got %v", err)
	}

	// 2. Solana wallet referrer blocked against another account with the same Solana pubkey.
	if err := store.SyncAccountWallet(ctx, "acct_sol_ref", "solana", solAddr, now); err != nil {
		t.Fatalf("SyncAccountWallet(sol ref): %v", err)
	}
	solDash, err := store.GetAffiliateDashboard(ctx, "acct_sol_ref", 0, 20, now)
	if err != nil {
		t.Fatalf("GetAffiliateDashboard(sol ref): %v", err)
	}
	if err := store.SyncAccountWallet(ctx, "acct_sol_clone", "solana", solAddr, now); err != nil {
		t.Fatalf("SyncAccountWallet(sol clone): %v", err)
	}
	if _, _, err := store.AttributeReferral(ctx, "acct_sol_clone", 0, solDash.Code, now, "wallet_auth", now); !errors.Is(err, ErrAffiliateSelfReferral) {
		t.Fatalf("expected ErrAffiliateSelfReferral for matching Solana login wallets, got %v", err)
	}

	// 3. Cross-path self-referral reconciliation:
	// Buyer signs up via GitHub first, gets attributed to acct_evm_ref, then later deposits or syncs matching EVM wallet.
	attr, created, err := store.AttributeReferral(ctx, "acct_gh_buyer", 555, evmDash.Code, now, "oauth_handoff", now)
	if err != nil || !created || attr.BlockedReason != "" {
		t.Fatalf("initial attribute: attr=%+v created=%v err=%v", attr, created, err)
	}
	if err := store.SyncAccountWallet(ctx, "acct_gh_buyer", "evm", evmCanonical, now.Add(time.Minute)); err != nil {
		t.Fatalf("SyncAccountWallet reconcile: %v", err)
	}
	var blockedReason string
	if err := store.db.QueryRowContext(ctx, `SELECT blocked_reason FROM affiliate_attributions WHERE referred_account_id = 'acct_gh_buyer'`).Scan(&blockedReason); err != nil {
		t.Fatalf("query blocked_reason: %v", err)
	}
	if blockedReason == "" {
		t.Fatalf("expected retroactive self-referral block after matching EVM wallet sync")
	}
}

func TestAffiliate_PayoutWalletHistoryAndPromoClawback(t *testing.T) {
	ctx := context.Background()
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	walletA := "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
	walletB := "0x742d35Cc6634C0532925a3b844Bc9e7595f2bD6e"

	// 1. Payout wallet overwrite keeps historical wallets in account_wallet_links for self-referral checks.
	if _, err := store.BindAccountPayoutWallet(ctx, "acct_payout_hist", 701, walletA, "0x01", "0xsig", "0xdig", now); err != nil {
		t.Fatalf("BindAccountPayoutWallet(A): %v", err)
	}
	if _, err := store.BindAccountPayoutWallet(ctx, "acct_payout_hist", 701, walletB, "0x02", "0xsig", "0xdig", now.Add(time.Minute)); err != nil {
		t.Fatalf("BindAccountPayoutWallet(B): %v", err)
	}
	refDash, err := store.GetAffiliateDashboard(ctx, "acct_payout_hist", 701, 20, now)
	if err != nil {
		t.Fatalf("GetAffiliateDashboard: %v", err)
	}
	if err := store.SyncAccountWallet(ctx, "acct_hist_clone", "evm", walletA, now.Add(2*time.Minute)); err != nil {
		t.Fatalf("SyncAccountWallet(hist clone): %v", err)
	}
	if _, _, err := store.AttributeReferral(ctx, "acct_hist_clone", 0, refDash.Code, now, "wallet_auth", now); !errors.Is(err, ErrAffiliateSelfReferral) {
		t.Fatalf("expected ErrAffiliateSelfReferral against historical payout walletA, got %v", err)
	}

	// 2. Delayed self-referral detection claws back unspent first-deposit promo bonus.
	sharedWallet := "0xfB6916095ca1df60bB79Ce92cE3Ea74c37c5d359"
	if err := store.SyncAccountWallet(ctx, "acct_bonus_ref", "evm", sharedWallet, now); err != nil {
		t.Fatalf("SyncAccountWallet(bonus ref): %v", err)
	}
	bonusRefDash, err := store.GetAffiliateDashboard(ctx, "acct_bonus_ref", 0, 20, now)
	if err != nil {
		t.Fatalf("GetAffiliateDashboard(bonus ref): %v", err)
	}
	if _, created, err := store.AttributeReferral(ctx, "acct_bonus_buyer", 702, bonusRefDash.Code, now, "oauth_handoff", now); err != nil || !created {
		t.Fatalf("AttributeReferral: created=%v err=%v", created, err)
	}
	if _, err := store.BeginPrepaidPayment(ctx, PrepaidPayment{
		Payer: "0x1111111111111111111111111111111111111112", Nonce: "n_clawback_1",
		AccountID: "acct_bonus_buyer", PayTo: "0x9999999999999999999999999999999999999999",
		AmountCredits: 100_000_000, FromBlock: 10, ValidBefore: now.Add(time.Hour).Unix(),
	}, now); err != nil {
		t.Fatalf("BeginPrepaidPayment: %v", err)
	}
	if err := store.CreditPrepaidPayment(ctx, "0x1111111111111111111111111111111111111112", "n_clawback_1", "0xbbb1", now); err != nil {
		t.Fatalf("CreditPrepaidPayment: %v", err)
	}
	balBefore, err := store.PrepaidBalanceFor(ctx, "acct_bonus_buyer")
	if err != nil || balBefore.PromoAvailable() != 10_000_000 {
		t.Fatalf("expected $10.00 promo before self-referral sync, got %+v err=%v", balBefore, err)
	}

	if err := store.SyncAccountWallet(ctx, "acct_bonus_buyer", "evm", sharedWallet, now.Add(3*time.Minute)); err != nil {
		t.Fatalf("SyncAccountWallet(bonus buyer): %v", err)
	}
	balAfter, err := store.PrepaidBalanceFor(ctx, "acct_bonus_buyer")
	if err != nil || balAfter.PromoAvailable() != 0 || balAfter.USDCAvailable() != 100_000_000 {
		t.Fatalf("expected promo clawed back to 0 and USDC 100_000_000 preserved, got %+v err=%v", balAfter, err)
	}
}

func TestRoutedBilling_UnfundedWalletGetsInsufficientPrepaidNotUnsupported(t *testing.T) {
	ctx := context.Background()
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	solAddr := "9xQeWvG816bUx9EPjHmaT23yvVM2ZWbrrpZb9PusVFin"
	if err := store.SyncAccountWallet(ctx, "acct_unfunded_sol", "solana", solAddr, now); err != nil {
		t.Fatalf("SyncAccountWallet: %v", err)
	}
	_, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           "acct_unfunded_sol",
		RequestID:           "req_unfunded_sol_1",
		Model:               "test-model",
		NormalizedModel:     "test-model",
		MaxPromptTokens:     1000,
		MaxOutputTokens:     1000,
		PromptRatePerMtok:   1_000_000,
		CompletionRateMtok:  1_000_000,
		GlobalMultiplierPPM: 1_000_000,
		Now:                 now,
	})
	if !errors.Is(err, ErrRoutedInsufficientPrepaid) {
		t.Fatalf("expected ErrRoutedInsufficientPrepaid for unfunded wallet-only account, got %v", err)
	}
}
