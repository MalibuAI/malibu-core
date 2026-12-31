package billing

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

func openResellerTestStore(t *testing.T) *Store {
	t.Helper()
	return newTestStripeBillingStore(t)
}

func TestResellerAccountAutoCardBlockAndAffiliateExclusion(t *testing.T) {
	ctx := context.Background()
	store := openResellerTestStore(t)
	now := time.Date(2026, 12, 31, 4, 0, 0, 0, time.UTC)

	// Invalid accountID pattern must be rejected at the store layer too.
	if _, err := store.UpsertResellerAccount(ctx, ResellerAccountInput{AccountID: "bad account/id"}, now); !errors.Is(err, ErrPrepaidInvalid) {
		t.Fatalf("expected ErrPrepaidInvalid on invalid accountID, got %v", err)
	}
	rec, err := store.UpsertResellerAccount(ctx, ResellerAccountInput{
		AccountID:          "acct_reseller_1",
		MaxActiveChildKeys: 1000,
		DefaultRPM:         60,
		DefaultConcurrency: 5,
		Note:               "pilot partner",
	}, now)
	if err != nil {
		t.Fatalf("UpsertResellerAccount: %v", err)
	}
	if !rec.CardsBlocked || rec.Status != ResellerStatusActive {
		t.Fatalf("expected active reseller with auto card block, got %+v", rec)
	}
	blocked, err := store.AccountCardsBlocked(ctx, rec.AccountID)
	if err != nil || !blocked {
		t.Fatalf("expected account_card_blocks active: blocked=%v err=%v", blocked, err)
	}

	// Enable affiliate config and bind attribution directly; reseller must still
	// receive zero first-deposit bonus and zero commission even after suspend.
	store.SetAffiliateConfig(config.AffiliateConfig{Enabled: true})
	if _, err := store.db.ExecContext(ctx, `
INSERT INTO affiliate_attributions(referred_account_id, referrer_account_id, referral_code, attributed_at_utc, expires_at_utc)
VALUES (?, 'acct_referrer', 'REF1', ?, ?)`, rec.AccountID, now.Format(time.RFC3339Nano), now.Add(90*24*time.Hour).Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("seed attribution: %v", err)
	}
	if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		bonus, err := maybeGrantReferralFirstDepositBonusTx(ctx, conn, store.AffiliateConfig(), rec.AccountID, "0xabc", 50_000_000, now)
		if err != nil {
			return err
		}
		if bonus != 0 {
			t.Fatalf("expected 0 referral bonus for reseller, got %d", bonus)
		}
		return store.accrueAffiliateCommissionEligibleTx(ctx, conn, rec.AccountID, "routed", "routed:1:req1", "m", "m", 10_000_000, 0, 10_000_000, 0, 0, now)
	}); err != nil {
		t.Fatalf("affiliate tx: %v", err)
	}
	var ledgerCount int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM affiliate_ledger WHERE referred_account_id = ?`, rec.AccountID).Scan(&ledgerCount); err != nil {
		t.Fatalf("count affiliate_ledger: %v", err)
	}
	if ledgerCount != 0 {
		t.Fatalf("expected 0 affiliate ledger rows for reseller, got %d", ledgerCount)
	}

	// Active reseller accounts cannot have Stripe card blocks removed.
	if _, err := store.UnblockAccountCards(ctx, rec.AccountID, "try unblock", now); !errors.Is(err, ErrStripeCardsDisabled) {
		t.Fatalf("expected ErrStripeCardsDisabled unblocking active reseller, got %v", err)
	}

	// Suspend reseller; affiliate exclusion must remain in force.
	if _, err := store.SetResellerAccountStatus(ctx, rec.AccountID, ResellerStatusSuspended, "review", now); err != nil {
		t.Fatalf("SetResellerAccountStatus: %v", err)
	}
	if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
		return store.accrueAffiliateCommissionEligibleTx(ctx, conn, rec.AccountID, "routed", "routed:2:req2", "m", "m", 10_000_000, 0, 10_000_000, 0, 0, now)
	}); err != nil {
		t.Fatalf("suspended affiliate tx: %v", err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM affiliate_ledger WHERE referred_account_id = ?`, rec.AccountID).Scan(&ledgerCount); err != nil {
		t.Fatalf("count affiliate_ledger after suspend: %v", err)
	}
	if ledgerCount != 0 {
		t.Fatalf("expected 0 affiliate ledger rows after suspend, got %d", ledgerCount)
	}
}

func TestResellerChildKeyPAYGUSDCOnlyIsolation(t *testing.T) {
	ctx := context.Background()
	store := openResellerTestStore(t)
	now := time.Date(2026, 12, 31, 4, 0, 0, 0, time.UTC)
	accountID := "acct_reseller_iso"
	childKeyID := "key_child_iso"

	// Approve reseller account so child admissions are authorized.
	if _, err := store.UpsertResellerAccount(ctx, ResellerAccountInput{AccountID: accountID, Note: "test iso"}, now); err != nil {
		t.Fatalf("UpsertResellerAccount: %v", err)
	}

	// Mark key as immutable reseller child.
	budget := int64(5_000_000)
	kb, _, err := store.UpdateKeyBudget(ctx, accountID, childKeyID, KeyBudgetUpdate{
		SetBudgetCredits:   true,
		BudgetCredits:      &budget,
		SetIsResellerChild: true,
		IsResellerChild:    true,
	}, nil, now)
	if err != nil || !kb.IsResellerChild {
		t.Fatalf("UpdateKeyBudget init child: kb=%+v err=%v", kb, err)
	}
	// Attempting to clear is_reseller_child must be ignored.
	kb2, _, err := store.UpdateKeyBudget(ctx, accountID, childKeyID, KeyBudgetUpdate{
		SetBudgetCredits:   true,
		BudgetCredits:      nil,
		SetIsResellerChild: true,
		IsResellerChild:    false,
	}, nil, now)
	if err != nil || !kb2.IsResellerChild {
		t.Fatalf("expected is_reseller_child to remain true: kb=%+v err=%v", kb2, err)
	}
	// Restore budget for spend checks.
	if _, _, err := store.UpdateKeyBudget(ctx, accountID, childKeyID, KeyBudgetUpdate{
		SetBudgetCredits: true,
		BudgetCredits:    &budget,
	}, nil, now); err != nil {
		t.Fatalf("restore budget: %v", err)
	}

	// Seed balance with ONLY Stripe/promo (no crypto headroom) -> child MUST fail closed.
	if _, err := store.db.ExecContext(ctx, `INSERT INTO prepaid_balances(account_id, paid_credits, spent_credits) VALUES (?, 50000000, 0)`, accountID); err != nil {
		t.Fatalf("seed prepaid_balances: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO prepaid_crypto_headroom(account_id, remaining_credits) VALUES (?, 0)`, accountID); err != nil {
		t.Fatalf("seed crypto headroom zero: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO promo_credit_balances(account_id, granted_credits, spent_credits) VALUES (?, 50000000, 0)`, accountID); err != nil {
		t.Fatalf("seed promo balance: %v", err)
	}
	_, err = store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           accountID,
		RequestID:           "req_stripe_only",
		Model:               "deepseek/deepseek-v3",
		NormalizedModel:     "deepseek/deepseek-v3",
		Funding:             RoutedFundingPrepaid,
		MaxPromptTokens:     1000,
		MaxOutputTokens:     1000,
		PromptRatePerMtok:   1_000_000,
		CompletionRateMtok:  1_000_000,
		GlobalMultiplierPPM: 1_000_000,
		KeyID:               childKeyID,
		Now:                 now,
	})
	if !errors.Is(err, ErrRoutedInsufficientPrepaid) {
		t.Fatalf("expected ErrRoutedInsufficientPrepaid when crypto headroom is 0, got %v", err)
	}

	// Refuses free SKU, FreeAccess, VideoPricingMode, Fleet, and LateAdmit.
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           accountID,
		RequestID:           "req_free",
		Model:               "deepseek/deepseek-v3-free",
		NormalizedModel:     "deepseek/deepseek-v3-free",
		MaxPromptTokens:     10,
		MaxOutputTokens:     10,
		PromptRatePerMtok:   1_000_000,
		CompletionRateMtok:  1_000_000,
		GlobalMultiplierPPM: 1_000_000,
		KeyID:               childKeyID,
		ChildKey:            true,
		Now:                 now,
	}); !errors.Is(err, ErrChildKeyForbidden) {
		t.Fatalf("expected ErrChildKeyForbidden on -free model, got %v", err)
	}
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           accountID,
		RequestID:           "req_free_norm",
		Model:               "deepseek/deepseek-v3",
		NormalizedModel:     "deepseek/deepseek-v3-free",
		MaxPromptTokens:     10,
		MaxOutputTokens:     10,
		PromptRatePerMtok:   1_000_000,
		CompletionRateMtok:  1_000_000,
		GlobalMultiplierPPM: 1_000_000,
		KeyID:               childKeyID,
		Now:                 now,
	}); !errors.Is(err, ErrChildKeyForbidden) {
		t.Fatalf("expected ErrChildKeyForbidden on -free normalized model, got %v", err)
	}
	// Empty KeyID + ChildKey=false on a reseller account must fail closed.
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           accountID,
		RequestID:           "req_empty_keyid_reseller",
		Model:               "deepseek/deepseek-v3",
		NormalizedModel:     "deepseek/deepseek-v3",
		Funding:             RoutedFundingAuto,
		MaxPromptTokens:     10,
		MaxOutputTokens:     10,
		PromptRatePerMtok:   1_000_000,
		CompletionRateMtok:  1_000_000,
		GlobalMultiplierPPM: 1_000_000,
		KeyID:               "",
		ChildKey:            false,
		Now:                 now,
	}); !errors.Is(err, ErrChildKeyForbidden) {
		t.Fatalf("expected ErrChildKeyForbidden on empty KeyID for reseller account, got %v", err)
	}
	// Empty KeyID + ChildKey=false on an orphan account with an is_reseller_child=1 key must also fail closed.
	orphanAcct := "acct_orphan_child_only"
	orphanBudget := int64(10_000)
	if _, _, err := store.UpdateKeyBudget(ctx, orphanAcct, "key_orphan_child", KeyBudgetUpdate{
		SetBudgetCredits:   true,
		BudgetCredits:      &orphanBudget,
		SetIsResellerChild: true,
		IsResellerChild:    true,
	}, nil, now); err != nil {
		t.Fatalf("seed orphan child key: %v", err)
	}
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           orphanAcct,
		RequestID:           "req_empty_keyid_orphan",
		Model:               "deepseek/deepseek-v3",
		NormalizedModel:     "deepseek/deepseek-v3",
		Funding:             RoutedFundingAuto,
		MaxPromptTokens:     10,
		MaxOutputTokens:     10,
		PromptRatePerMtok:   1_000_000,
		CompletionRateMtok:  1_000_000,
		GlobalMultiplierPPM: 1_000_000,
		KeyID:               "",
		ChildKey:            false,
		Now:                 now,
	}); !errors.Is(err, ErrChildKeyForbidden) {
		t.Fatalf("expected ErrChildKeyForbidden on empty KeyID for account with orphan child key, got %v", err)
	}
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:       accountID,
		RequestID:       "req_free_access",
		Model:           "deepseek/deepseek-v3",
		NormalizedModel: "deepseek/deepseek-v3",
		KeyID:           childKeyID,
		FreeAccess:      true,
		ChildKey:        true,
		Now:             now,
	}); !errors.Is(err, ErrChildKeyForbidden) {
		t.Fatalf("expected ErrChildKeyForbidden on FreeAccess, got %v", err)
	}
	if _, err := store.AdmitPrepaidForKey(ctx, accountID, "req_fleet", "m", childKeyID, 1000, true, now); !errors.Is(err, ErrChildKeyForbidden) {
		t.Fatalf("expected ErrChildKeyForbidden on Fleet AdmitPrepaidForKey, got %v", err)
	}
	if _, err := store.AdmitPrepaidForKey(ctx, accountID, "req_fleet_empty", "m", "", 1000, true, now); !errors.Is(err, ErrChildKeyForbidden) {
		t.Fatalf("expected ErrChildKeyForbidden on Fleet empty keyID for reseller account, got %v", err)
	}
	if _, err := store.AdmitPrepaidForKey(ctx, accountID, "req_fleet_plain", "m", "key_plain_owner", 1000, true, now); !errors.Is(err, ErrChildKeyForbidden) {
		t.Fatalf("expected ErrChildKeyForbidden on Fleet plain keyID for reseller account, got %v", err)
	}
	if _, err := store.LateAdmitRoutedHold(ctx, RoutedLateAdmission{
		RoutedHoldAdmission: RoutedHoldAdmission{
			HoldID:              "rh_0123456789abcdef0123456789abcdef",
			AccountID:           accountID,
			RequestID:           "req_late",
			Model:               "deepseek/deepseek-v3",
			NormalizedModel:     "deepseek/deepseek-v3",
			MaxPromptTokens:     10,
			MaxOutputTokens:     10,
			PromptRatePerMtok:   1_000_000,
			CompletionRateMtok:  1_000_000,
			GlobalMultiplierPPM: 1_000_000,
			KeyID:               childKeyID,
			ChildKey:            true,
			Now:                 now,
		},
		OfflineBoundCredits: 100,
		OfflineAdmittedAt:   now,
	}); !errors.Is(err, ErrChildKeyForbidden) {
		t.Fatalf("expected ErrChildKeyForbidden on LateAdmitRoutedHold, got %v", err)
	}
	if _, err := store.LateAdmitRoutedHold(ctx, RoutedLateAdmission{
		RoutedHoldAdmission: RoutedHoldAdmission{
			HoldID:              "rh_fedcba9876543210fedcba9876543210",
			AccountID:           accountID,
			RequestID:           "req_late_empty_keyid",
			Model:               "deepseek/deepseek-v3",
			NormalizedModel:     "deepseek/deepseek-v3",
			MaxPromptTokens:     10,
			MaxOutputTokens:     10,
			PromptRatePerMtok:   1_000_000,
			CompletionRateMtok:  1_000_000,
			GlobalMultiplierPPM: 1_000_000,
			KeyID:               "",
			ChildKey:            false,
			Now:                 now,
		},
		OfflineBoundCredits: 100,
		CapCredits:          100,
		OfflineAdmittedAt:   now,
	}); !errors.Is(err, ErrChildKeyForbidden) {
		t.Fatalf("expected ErrChildKeyForbidden on LateAdmitRoutedHold empty KeyID, got %v", err)
	}

	// Credit crypto headroom: child key admits strictly from crypto, promoBound=0,
	// OfflineEligible=false, CryptoOnly=true, IsResellerChild=true.
	if _, err := store.db.ExecContext(ctx, `UPDATE prepaid_crypto_headroom SET remaining_credits = 10000 WHERE account_id = ?`, accountID); err != nil {
		t.Fatalf("update crypto headroom: %v", err)
	}
	// Record an explicit crypto deposit matching the headroom so attribution cap matches.
	if _, err := store.db.ExecContext(ctx, `INSERT INTO prepaid_payments(payer, nonce, account_id, pay_to, amount_credits, from_block, valid_before, status, tx_hash, created_at_utc, closed_at_utc) VALUES ('0xreseller', 'nonce_iso_1', ?, '0xpayto', 10000, 1, 9999999999, 'credited', '0xtx1', ?, ?)`, accountID, now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("seed crypto payment: %v", err)
	}
	hold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           accountID,
		RequestID:           "req_crypto_ok",
		Model:               "deepseek/deepseek-v3",
		NormalizedModel:     "deepseek/deepseek-v3",
		Funding:             RoutedFundingAuto,
		MaxPromptTokens:     1000,
		MaxOutputTokens:     1000,
		PromptRatePerMtok:   1_000_000,
		CompletionRateMtok:  1_000_000,
		GlobalMultiplierPPM: 1_000_000,
		KeyID:               childKeyID,
		Now:                 now,
	})
	if err != nil {
		t.Fatalf("AdmitRoutedHold crypto ok: %v", err)
	}
	if !hold.IsResellerChild || !hold.CryptoOnly || hold.PromoBoundCredits != 0 || hold.OfflineEligible || hold.Funding != RoutedFundingPrepaid {
		t.Fatalf("unexpected child hold invariants: %+v", hold)
	}
	// A plain non-child KeyID on a reseller account must also be forced onto crypto-only isolation.
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           accountID,
		RequestID:           "req_plain_key_stripe_blocked",
		Model:               "deepseek/deepseek-v3",
		NormalizedModel:     "deepseek/deepseek-v3",
		Funding:             RoutedFundingAuto,
		MaxPromptTokens:     5000,
		MaxOutputTokens:     5000,
		PromptRatePerMtok:   1_000_000,
		CompletionRateMtok:  1_000_000,
		GlobalMultiplierPPM: 1_000_000,
		KeyID:               "key_plain_owner",
		Now:                 now,
	}); !errors.Is(err, ErrRoutedInsufficientPrepaid) {
		t.Fatalf("expected plain key on reseller account to be crypto-only isolated, got %v", err)
	}
	// Mixed Stripe ($50M paid_credits) + crypto ($10k headroom): child key CANNOT
	// spend past crypto headroom into Stripe funds.
	_, err = store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           accountID,
		RequestID:           "req_stripe_overflow",
		Model:               "deepseek/deepseek-v3",
		NormalizedModel:     "deepseek/deepseek-v3",
		Funding:             RoutedFundingPrepaid,
		MaxPromptTokens:     5000,
		MaxOutputTokens:     5000,
		PromptRatePerMtok:   1_000_000,
		CompletionRateMtok:  1_000_000,
		GlobalMultiplierPPM: 1_000_000,
		KeyID:               childKeyID,
		Now:                 now,
	})
	if !errors.Is(err, ErrRoutedInsufficientPrepaid) {
		t.Fatalf("expected ErrRoutedInsufficientPrepaid blocking spend into Stripe balance, got %v", err)
	}

	// Small child key budget with large crypto headroom: child key CANNOT
	// exceed its own budget_credits.
	smallChildKey := "key_child_small_cap"
	smallBudget := int64(500)
	if _, _, err := store.UpdateKeyBudget(ctx, accountID, smallChildKey, KeyBudgetUpdate{
		SetBudgetCredits:   true,
		BudgetCredits:      &smallBudget,
		SetIsResellerChild: true,
		IsResellerChild:    true,
	}, nil, now); err != nil {
		t.Fatalf("seed small cap child key: %v", err)
	}
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           accountID,
		RequestID:           "req_small_cap_exceed",
		Model:               "deepseek/deepseek-v3",
		NormalizedModel:     "deepseek/deepseek-v3",
		Funding:             RoutedFundingPrepaid,
		MaxPromptTokens:     1000,
		MaxOutputTokens:     1000,
		PromptRatePerMtok:   1_000_000,
		CompletionRateMtok:  1_000_000,
		GlobalMultiplierPPM: 1_000_000,
		KeyID:               smallChildKey,
		Now:                 now,
	}); !errors.Is(err, ErrKeyBudgetExceeded) {
		t.Fatalf("expected ErrKeyBudgetExceeded when hold exceeds child key budget_credits, got %v", err)
	}

	// Flipping budget_interval away from 'none' on a child key must be refused.
	if _, _, err := store.UpdateKeyBudget(ctx, accountID, childKeyID, KeyBudgetUpdate{
		SetBudgetInterval: true,
		BudgetInterval:    BudgetIntervalDaily,
	}, nil, now); !errors.Is(err, ErrKeyBudgetTopUpInterval) {
		t.Fatalf("expected ErrKeyBudgetTopUpInterval flipping child interval to daily, got %v", err)
	}

	// Suspending the reseller account must immediately block child key routed admission.
	if _, err := store.SetResellerAccountStatus(ctx, accountID, ResellerStatusSuspended, "abuse", now); err != nil {
		t.Fatalf("suspend reseller: %v", err)
	}
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:           accountID,
		RequestID:           "req_after_reseller_suspend",
		Model:               "deepseek/deepseek-v3",
		NormalizedModel:     "deepseek/deepseek-v3",
		Funding:             RoutedFundingPrepaid,
		MaxPromptTokens:     100,
		MaxOutputTokens:     100,
		PromptRatePerMtok:   1_000_000,
		CompletionRateMtok:  1_000_000,
		GlobalMultiplierPPM: 1_000_000,
		KeyID:               childKeyID,
		Now:                 now,
	}); !errors.Is(err, ErrResellerNotApproved) {
		t.Fatalf("expected ErrResellerNotApproved after reseller suspend, got %v", err)
	}
}

func TestKeyBudgetSingleLookupPaginationAndAtomicTopUp(t *testing.T) {
	ctx := context.Background()
	store := openResellerTestStore(t)
	now := time.Date(2026, 12, 31, 4, 0, 0, 0, time.UTC)
	accountID := "acct_reseller_kb"

	for _, id := range []string{"key_a", "key_b", "key_c"} {
		initBudget := int64(100)
		if _, _, err := store.UpdateKeyBudget(ctx, accountID, id, KeyBudgetUpdate{
			SetBudgetCredits:   true,
			BudgetCredits:      &initBudget,
			SetIsResellerChild: true,
			IsResellerChild:    true,
		}, nil, now); err != nil {
			t.Fatalf("seed %s: %v", id, err)
		}
	}

	got, found, err := store.GetKeyBudgetAt(ctx, accountID, "key_b", now)
	if err != nil || !found || *got.BudgetCredits != 100 {
		t.Fatalf("GetKeyBudgetAt: found=%v got=%+v err=%v", found, got, err)
	}
	if _, found, err := store.GetKeyBudgetAt(ctx, accountID, "key_missing", now); err != nil || found {
		t.Fatalf("expected missing key false, got found=%v err=%v", found, err)
	}

	page1, next, err := store.KeyBudgetsPageAt(ctx, accountID, "", 2, now)
	if err != nil || len(page1) != 2 || next != "key_b" {
		t.Fatalf("page1: len=%d next=%q err=%v", len(page1), next, err)
	}
	page2, next2, err := store.KeyBudgetsPageAt(ctx, accountID, next, 2, now)
	if err != nil || len(page2) != 1 || next2 != "" || page2[0].KeyID != "key_c" {
		t.Fatalf("page2: page=%+v next=%q err=%v", page2, next2, err)
	}

	// Concurrent atomic top-ups must sum exactly without lost updates.
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := store.TopUpKeyBudget(ctx, accountID, "key_a", 25, now); err != nil {
				t.Errorf("TopUpKeyBudget: %v", err)
			}
		}()
	}
	wg.Wait()
	after, _, err := store.GetKeyBudgetAt(ctx, accountID, "key_a", now)
	if err != nil || *after.BudgetCredits != 350 {
		t.Fatalf("expected atomic sum 350, got %+v err=%v", after, err)
	}

	// Overflow check.
	if _, err := store.TopUpKeyBudget(ctx, accountID, "key_a", MaxKeyBudgetCredits, now); !errors.Is(err, ErrKeyBudgetOverflow) {
		t.Fatalf("expected ErrKeyBudgetOverflow, got %v", err)
	}

	// Coordinator-side idempotent top-up replay must not double-credit; mismatch must conflict.
	replayed, isReplay1, err := store.TopUpKeyBudgetIdempotent(ctx, accountID, "key_a", "idem-coord-1", 50, now)
	if err != nil || *replayed.BudgetCredits != 400 || isReplay1 {
		t.Fatalf("first idempotent topup: got=%+v replayed=%v err=%v", replayed, isReplay1, err)
	}
	// Replay after a subsequent top-up returns the consistent current row (475) and replayed=true.
	if _, _, err := store.TopUpKeyBudgetIdempotent(ctx, accountID, "key_a", "idem-coord-2", 75, now); err != nil {
		t.Fatalf("second distinct topup: %v", err)
	}
	replayed2, isReplay2, err := store.TopUpKeyBudgetIdempotent(ctx, accountID, "key_a", "idem-coord-1", 50, now)
	if err != nil || *replayed2.BudgetCredits != 475 || !isReplay2 {
		t.Fatalf("replay should return current 475 and replayed=true: got=%+v replayed=%v err=%v", replayed2, isReplay2, err)
	}
	if _, _, err := store.TopUpKeyBudgetIdempotent(ctx, accountID, "key_a", "idem-coord-1", 99, now); !errors.Is(err, ErrKeyBudgetIdempotencyConflict) {
		t.Fatalf("expected ErrKeyBudgetIdempotencyConflict, got %v", err)
	}
	// Replay for a deleted/missing key row must fail closed instead of synthesizing a budget.
	if _, err := store.db.ExecContext(ctx, `DELETE FROM prepaid_key_budgets WHERE account_id = ? AND key_id = 'key_a'`, accountID); err != nil {
		t.Fatalf("delete key_a row: %v", err)
	}
	if _, _, err := store.TopUpKeyBudgetIdempotent(ctx, accountID, "key_a", "idem-coord-1", 50, now); !errors.Is(err, ErrChildKeyForbidden) {
		t.Fatalf("expected ErrChildKeyForbidden replaying deleted key row, got %v", err)
	}

	// Non-child key top-up and NULL-budget child top-up must be refused.
	if _, err := store.TopUpKeyBudget(ctx, accountID, "key_ordinary", 10, now); !errors.Is(err, ErrChildKeyForbidden) {
		t.Fatalf("expected ErrChildKeyForbidden on non-child key, got %v", err)
	}
	if _, _, err := store.UpdateKeyBudget(ctx, accountID, "key_null_cap", KeyBudgetUpdate{
		SetBudgetCredits:   true,
		BudgetCredits:      nil,
		SetIsResellerChild: true,
		IsResellerChild:    true,
	}, nil, now); err != nil {
		t.Fatalf("seed null cap child: %v", err)
	}
	if _, err := store.TopUpKeyBudget(ctx, accountID, "key_null_cap", 10, now); !errors.Is(err, ErrKeyBudgetTopUpRequiresCap) {
		t.Fatalf("expected ErrKeyBudgetTopUpRequiresCap on NULL budget, got %v", err)
	}

	// Non-child rolling interval top-up must be refused (ErrChildKeyForbidden or ErrKeyBudgetTopUpInterval).
	if _, _, err := store.UpdateKeyBudget(ctx, accountID, "key_rolling_plain", KeyBudgetUpdate{
		SetBudgetInterval: true,
		BudgetInterval:    BudgetIntervalDaily,
	}, nil, now); err != nil {
		t.Fatalf("set daily interval on plain key: %v", err)
	}
	if _, err := store.TopUpKeyBudget(ctx, accountID, "key_rolling_plain", 50, now); !errors.Is(err, ErrChildKeyForbidden) {
		t.Fatalf("expected ErrChildKeyForbidden on non-child rolling key, got %v", err)
	}
	// Combined is_reseller_child + rolling interval (or upgrading an existing
	// rolling key without resetting interval to 'none') must be refused.
	if _, _, err := store.UpdateKeyBudget(ctx, accountID, "key_combo_rolling", KeyBudgetUpdate{
		SetIsResellerChild: true,
		IsResellerChild:    true,
		SetBudgetInterval:  true,
		BudgetInterval:     BudgetIntervalDaily,
	}, nil, now); !errors.Is(err, ErrKeyBudgetTopUpInterval) {
		t.Fatalf("expected ErrKeyBudgetTopUpInterval on combined child+daily, got %v", err)
	}
	if _, _, err := store.UpdateKeyBudget(ctx, accountID, "key_rolling_plain", KeyBudgetUpdate{
		SetIsResellerChild: true,
		IsResellerChild:    true,
	}, nil, now); !errors.Is(err, ErrKeyBudgetTopUpInterval) {
		t.Fatalf("expected ErrKeyBudgetTopUpInterval promoting rolling key to child, got %v", err)
	}
}
