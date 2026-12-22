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

	// 1. A bound payout wallet stays bound when a different wallet is offered, and it
	// stays in account_wallet_links for self-referral checks.
	if _, err := store.BindAccountPayoutWallet(ctx, "acct_payout_hist", 701, walletA, "0x01", "0xsig", "0xdig", now); err != nil {
		t.Fatalf("BindAccountPayoutWallet(A): %v", err)
	}
	if _, err := store.BindAccountPayoutWallet(ctx, "acct_payout_hist", 701, walletB, "0x02", "0xsig", "0xdig", now.Add(time.Minute)); !errors.Is(err, ErrAccountPayoutWalletAlreadyBound) {
		t.Fatalf("BindAccountPayoutWallet(B) err = %v, want ErrAccountPayoutWalletAlreadyBound", err)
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

// TestAffiliate_BindAccountPayoutWalletKeepsBoundWallet pins the bind rule:
// the first bind is saved, binding the same wallet again is accepted, and a
// different wallet is refused without changing the stored row.
func TestAffiliate_BindAccountPayoutWalletKeepsBoundWallet(t *testing.T) {
	ctx := context.Background()
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	const (
		account = "acct_bind_rule"
		walletA = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
		walletB = "0x742d35Cc6634C0532925a3b844Bc9e7595f2bD6e"
	)

	if got, err := store.AccountPayoutWalletFor(ctx, account); err != nil || got != nil {
		t.Fatalf("AccountPayoutWalletFor before bind = %+v, %v; want nil, nil", got, err)
	}

	steps := []struct {
		name       string
		wallet     string
		nonce      string
		at         time.Time
		wantErr    error
		wantWallet string
		wantNonce  string
	}{
		{name: "first bind", wallet: walletA, nonce: "0x01", at: now, wantWallet: walletA, wantNonce: "0x01"},
		{name: "different wallet refused", wallet: walletB, nonce: "0x02", at: now.Add(time.Minute),
			wantErr: ErrAccountPayoutWalletAlreadyBound, wantWallet: walletA, wantNonce: "0x01"},
		{name: "same wallet again", wallet: walletA, nonce: "0x03", at: now.Add(2 * time.Minute), wantWallet: walletA, wantNonce: "0x03"},
		{name: "same wallet, other letter case", wallet: strings.ToLower(walletA), nonce: "0x04", at: now.Add(3 * time.Minute),
			wantWallet: strings.ToLower(walletA), wantNonce: "0x04"},
		{name: "different wallet still refused", wallet: walletB, nonce: "0x05", at: now.Add(4 * time.Minute),
			wantErr: ErrAccountPayoutWalletAlreadyBound, wantWallet: strings.ToLower(walletA), wantNonce: "0x04"},
	}
	for _, step := range steps {
		_, err := store.BindAccountPayoutWallet(ctx, account, 0, step.wallet, step.nonce, "0xsig", "0xdig", step.at)
		if !errors.Is(err, step.wantErr) {
			t.Fatalf("%s: err = %v, want %v", step.name, err, step.wantErr)
		}
		var gotWallet, gotNonce string
		if err := store.db.QueryRowContext(ctx,
			`SELECT wallet_address, nonce FROM account_payout_wallets WHERE account_id = ?`, account,
		).Scan(&gotWallet, &gotNonce); err != nil {
			t.Fatalf("%s: read bound wallet: %v", step.name, err)
		}
		if gotWallet != step.wantWallet || gotNonce != step.wantNonce {
			t.Fatalf("%s: stored wallet = %q nonce = %q, want %q / %q", step.name, gotWallet, gotNonce, step.wantWallet, step.wantNonce)
		}
		got, err := store.AccountPayoutWalletFor(ctx, account)
		if err != nil || got == nil || got.WalletAddress != step.wantWallet {
			t.Fatalf("%s: AccountPayoutWalletFor = %+v, %v; want wallet %q", step.name, got, err, step.wantWallet)
		}
	}

	// Another account is not affected by this account's bound wallet.
	if _, err := store.BindAccountPayoutWallet(ctx, "acct_bind_rule_other", 0, walletB, "0x06", "0xsig", "0xdig", now); err != nil {
		t.Fatalf("bind for a second account: %v", err)
	}
}

// TestAffiliate_BlankStoredPayoutWalletCountsAsUnbound pins that a stored row
// whose address is empty or whitespace does not block a bind.
func TestAffiliate_BlankStoredPayoutWalletCountsAsUnbound(t *testing.T) {
	ctx := context.Background()
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	const wallet = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
	if err := store.ensureAffiliateTables(ctx); err != nil {
		t.Fatalf("ensureAffiliateTables: %v", err)
	}

	for i, blank := range []string{"", "   ", "\t\n"} {
		account := "acct_blank_wallet_" + string(rune('a'+i))
		if _, err := store.db.ExecContext(ctx, `
INSERT INTO account_payout_wallets (account_id, wallet_address, chain, nonce, sig_hex, digest_hex, bound_at_utc)
VALUES (?, ?, 'base-mainnet', '0x00', '0xsig', '0xdig', ?)`, account, blank, now.Format(time.RFC3339Nano)); err != nil {
			t.Fatalf("seed blank row %q: %v", blank, err)
		}
		if _, err := store.BindAccountPayoutWallet(ctx, account, 0, wallet, "0x01", "0xsig", "0xdig", now); err != nil {
			t.Fatalf("bind over blank stored address %q: %v", blank, err)
		}
		got, err := store.AccountPayoutWalletFor(ctx, account)
		if err != nil || got == nil || got.WalletAddress != wallet {
			t.Fatalf("after bind over %q: wallet = %+v, %v; want %q", blank, got, err, wallet)
		}
	}

	cases := []struct {
		stored, requested string
		want              bool
	}{
		{stored: "", requested: wallet, want: true},
		{stored: "  ", requested: wallet, want: true},
		{stored: wallet, requested: wallet, want: true},
		{stored: " " + strings.ToLower(wallet) + " ", requested: wallet, want: true},
		{stored: wallet, requested: "0x742d35Cc6634C0532925a3b844Bc9e7595f2bD6e", want: false},
	}
	for _, tc := range cases {
		if got := SamePayoutWallet(tc.stored, tc.requested); got != tc.want {
			t.Errorf("SamePayoutWallet(%q, %q) = %v, want %v", tc.stored, tc.requested, got, tc.want)
		}
	}
}
