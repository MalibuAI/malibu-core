package billing

import (
	"context"
	"testing"
	"time"
)

func seedSellerEarningRow(t *testing.T, st *Store, chargeID int64, sa, offerID string, amt int64, createdAt, matureAt time.Time) {
	t.Helper()
	mx(t, st, `INSERT INTO seller_earnings (charge_id,hold_id,offer_id,request_id,seller_account_id,amount_credits,created_at_utc,mature_at_utc) VALUES (?,?,?,?,?,?,?,?)`,
		chargeID, "rh_"+offerID+"_"+string(rune('0'+chargeID%10)), offerID, "req_"+offerID+"_"+string(rune('0'+chargeID%10)),
		sa, amt, formatSellerLedgerTime(createdAt), formatSellerLedgerTime(matureAt))
}

func TestConvertSellerCreditsLifecycleAndGuards(t *testing.T) {
	ctx := context.Background()
	st := openTestBillingStore(t)
	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)

	// 1. Input validation & synthetic wallet-only account guard (no stranded credits).
	_, err := st.ConvertSellerCredits(ctx, "acct_seller_1", "", 100_000, t0)
	we(t, err, ErrSellerLedgerInvalid)
	_, err = st.ConvertSellerCredits(ctx, "acct_seller_1", "bad key with spaces", 100_000, t0)
	we(t, err, ErrSellerLedgerInvalid)
	_, err = st.ConvertSellerCredits(ctx, "acct_seller_1", "idem-neg", -1, t0)
	we(t, err, ErrSellerLedgerInvalid)
	_, err = st.ConvertSellerCredits(ctx, "seller_wallet_1111111111111111111111111111111111111111", "idem-wallet", 100_000, t0)
	we(t, err, ErrSellerCreditConvertRequiresConsole)

	// 2. Matured-only rule: held (unmatured) open-track earning cannot be converted (no 0-hold bypass).
	sa := "acct_seller_1"
	seedSellerEarningRow(t, st, 101, sa, "off_1", 2_000_000, t0, t0.Add(72*time.Hour))
	_, err = st.ConvertSellerCredits(ctx, sa, "idem-held", 0, t0.Add(1*time.Hour))
	we(t, err, ErrSellerPayoutInsufficientAvailable)

	// 3. Minimum $0.01 (10,000 credits) check once matured.
	tMature := t0.Add(73 * time.Hour)
	_, err = st.ConvertSellerCredits(ctx, sa, "idem-dust", 9_999, tMature)
	we(t, err, ErrSellerCreditConvertMinimumNotMet)

	// 4. Partial conversion ($0.50 = 500,000 credits) lands in promo_credit_balances only, not prepaid_balances or crypto_headroom.
	conv, err := st.ConvertSellerCredits(ctx, sa, "idem-1", 500_000, tMature)
	nf(t, err)
	if conv.AmountCredits != 500_000 || conv.SellerAccountID != sa || conv.IdempotencyKey != "idem-1" || conv.PromoGrantID == "" {
		t.Fatalf("unexpected conversion: %+v", conv)
	}

	// Verify promo balance increased by 500,000 while paid_credits and crypto_headroom stay 0.
	pbal, err := st.PromoBalanceFor(ctx, sa)
	nf(t, err)
	if pbal.GrantedCredits != 500_000 || pbal.Available() != 500_000 {
		t.Fatalf("promo balance = %+v, want 500_000", pbal)
	}
	bal, err := st.PrepaidBalanceFor(ctx, sa)
	nf(t, err)
	if bal.PaidCredits != 0 {
		t.Fatalf("paid_credits = %d, want 0 (converted credits must not land in paid_credits)", bal.PaidCredits)
	}
	var headroom int64
	_ = st.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT crypto_credits FROM prepaid_crypto_headroom WHERE account_id=?1),0)`, sa).Scan(&headroom)
	if headroom != 0 {
		t.Fatalf("crypto_headroom = %d, want 0 (converted credits must not inflate crypto_headroom)", headroom)
	}

	// Summary reflects converted_credits and reduced available_credits (2,000,000 - 500,000 = 1,500,000).
	sum, err := st.GetSellerEarningsSummary(ctx, sa, 10, tMature)
	nf(t, err)
	if sum.ConvertedCredits != 500_000 || sum.AvailableCredits != 1_500_000 {
		t.Fatalf("summary = converted:%d available:%d, want 500000 / 1500000", sum.ConvertedCredits, sum.AvailableCredits)
	}

	// 5. Idempotent replay returns exact stored row without double-granting.
	replay, err := st.ConvertSellerCredits(ctx, sa, "idem-1", 500_000, tMature.Add(time.Minute))
	nf(t, err)
	if replay.ConversionID != conv.ConversionID || replay.AmountCredits != 500_000 {
		t.Fatalf("replay mismatch: got %+v want %+v", replay, conv)
	}
	pbal2, err := st.PromoBalanceFor(ctx, sa)
	nf(t, err)
	if pbal2.GrantedCredits != 500_000 {
		t.Fatalf("replay double-granted promo credits: %+v", pbal2)
	}
	// Replay with conflicting non-zero amount fails with 409 conflict.
	_, err = st.ConvertSellerCredits(ctx, sa, "idem-1", 600_000, tMature.Add(time.Minute))
	we(t, err, ErrSellerCreditConvertIdempotencyConflict)

	// 6. Freeze guard blocks new conversions (423 seller_frozen), while idempotent replay of an earlier conversion still succeeds.
	_, err = st.SeedSellerPartnerTracks(ctx, nil, true, t0)
	nf(t, err)
	_, err = st.FreezeSeller(ctx, SellerFreeze{SellerAccountID: sa, CaseID: "case_freeze_1", Reason: "review", Actor: SellerActorOperator}, true, tMature.Add(2*time.Minute))
	nf(t, err)
	_, err = st.ConvertSellerCredits(ctx, sa, "idem-while-frozen", 100_000, tMature.Add(3*time.Minute))
	we(t, err, ErrSellerFrozen)
	replayFrozen, err := st.ConvertSellerCredits(ctx, sa, "idem-1", 0, tMature.Add(3*time.Minute))
	nf(t, err)
	if replayFrozen.ConversionID != conv.ConversionID {
		t.Fatalf("replay while frozen mismatch: %+v", replayFrozen)
	}

	// 7. Void after conversion reserves converted credits and never violates conservation invariant.
	vd, err := st.VoidSellerEarnings(ctx, SellerVoidRequest{SellerAccountID: sa, CaseID: "case_void_1", Reason: "audit"}, tMature.Add(4*time.Minute))
	nf(t, err)
	if vd.AmountCredits != 1_500_000 {
		t.Fatalf("void amount = %d, want 1_500_000 (excluding 500_000 already converted)", vd.AmountCredits)
	}
	sumAfterVoid, err := st.GetSellerEarningsSummary(ctx, sa, 10, tMature.Add(5*time.Minute))
	nf(t, err)
	if sumAfterVoid.AvailableCredits != 0 || sumAfterVoid.ConvertedCredits != 500_000 || sumAfterVoid.VoidedCredits != 1_500_000 {
		t.Fatalf("post-void summary = %+v, want avail=0 converted=500000 voided=1500000", sumAfterVoid)
	}
}

func TestConvertSellerCreditsPreventsWithdrawDoubleSpendAndSelfDealingLoop(t *testing.T) {
	ctx := context.Background()
	st := openSL(t, false)
	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)

	sa := "acct_seller_loop"
	mb(t, st, sa, tA("a"), t0)
	seedSellerEarningRow(t, st, 201, sa, "off_loop", 2_500_000, t0, t0) // $2.50 matured

	// Convert $1.00 into API credits; $1.50 remains available, so trying to withdraw $2.00 must fail.
	conv, err := st.ConvertSellerCredits(ctx, sa, "idem-conv-all", 1_000_000, t0.Add(time.Minute))
	nf(t, err)
	if conv.AmountCredits != 1_000_000 {
		t.Fatalf("converted = %d, want 1_000_000", conv.AmountCredits)
	}
	_, err = st.RequestSellerPayout(ctx, SellerPayoutRequest{
		SellerAccountID: sa, ExpectedPayoutAddress: tA("a"), TreasuryAddress: testTr,
		AmountCredits: 2_000_000, Mode: "sponsored", Verifier: &stubSTV{block: 100}, Now: t0.Add(2 * time.Minute),
	})
	we(t, err, ErrSellerPayoutInsufficientAvailable)

	// Anti-self-dealing loop test: spending the converted promo credits on a routed hold
	// sets PromoBoundCredits > 0 and accrues ZERO withdrawable seller earnings even if
	// a supplier offer is passed on close.
	admit, err := st.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: sa, RequestID: "req_loop_1", Model: "openai/gpt-6.2-astra", NormalizedModel: "openai/gpt-6.2-astra",
		Funding: RoutedFundingPrepaid, MaxPromptTokens: 1000, MaxOutputTokens: 500,
		PromptRatePerMtok: 4_000_000, CompletionRateMtok: 6_000_000, GlobalMultiplierPPM: 1_000_000,
		Now: t0.Add(3 * time.Minute),
	})
	nf(t, err)
	if admit.PromoBoundCredits <= 0 || admit.PromoBoundCredits != admit.BoundCredits {
		t.Fatalf("expected routed hold funded 100%% by promo credits, got bound=%d promo=%d", admit.BoundCredits, admit.PromoBoundCredits)
	}
	closeRes, err := st.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID: admit.HoldID, PromptTokens: 1000, CompletionTokens: 500, SettleReason: "completed",
		SupplierOfferID: "off_other", SellerAccountID: "acct_other_seller",
		SellerPayoutAddress: tA("b"), SellerEarnedCredits: 5000,
		Now: t0.Add(4 * time.Minute),
	})
	nf(t, err)
	if closeRes.SellerEarnedCredits != 0 {
		t.Fatalf("promo-funded spend accrued seller earnings %d, want 0 (anti-self-dealing invariant)", closeRes.SellerEarnedCredits)
	}
	otherSum, err := st.GetSellerEarningsSummary(ctx, "acct_other_seller", 10, t0.Add(5*time.Minute))
	nf(t, err)
	if otherSum.TotalEarned != 0 {
		t.Fatalf("other seller accrued %d from promo-funded spend, want 0", otherSum.TotalEarned)
	}
}

func TestPromoCreditEventsCheckConstraintMigrationPreservesRows(t *testing.T) {
	ctx := context.Background()
	st0 := openTestBillingStore(t)
	// Downgrade promo_credit_events to the legacy CHECK constraint (without 'seller_credit_convert')
	// and insert a legacy event row, then re-run ensurePromoCreditTables to verify migration.
	mx(t, st0, `DROP TABLE promo_credit_events`)
	mx(t, st0, `
CREATE TABLE promo_credit_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id TEXT NOT NULL,
    source TEXT NOT NULL CHECK(source IN ('referral_first_deposit','affiliate_convert','admin_grant')),
    amount_credits INTEGER NOT NULL CHECK(amount_credits > 0),
    idempotency_key TEXT NOT NULL UNIQUE,
    metadata_json TEXT NOT NULL DEFAULT '{}',
    created_at_utc TEXT NOT NULL
);
INSERT INTO promo_credit_balances (account_id, granted_credits, spent_credits) VALUES ('acct_legacy', 250000, 0);
INSERT INTO promo_credit_events (account_id, source, amount_credits, idempotency_key, metadata_json, created_at_utc)
VALUES ('acct_legacy', 'admin_grant', 250000, 'legacy-1', '{}', '2026-12-01T00:00:00Z');
`)
	nf(t, st0.ensurePromoCreditTables(ctx))

	t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	seedSellerEarningRow(t, st0, 301, "acct_legacy", "off_mig", 100_000, t0, t0)
	conv, err := st0.ConvertSellerCredits(ctx, "acct_legacy", "idem-mig-1", 100_000, t0.Add(time.Minute))
	nf(t, err)
	if conv.AmountCredits != 100_000 {
		t.Fatalf("migrated conversion = %+v", conv)
	}
	pbal, err := st0.PromoBalanceFor(ctx, "acct_legacy")
	nf(t, err)
	if pbal.GrantedCredits != 350_000 {
		t.Fatalf("legacy + converted promo balance = %d, want 350_000", pbal.GrantedCredits)
	}
	var cnt int
	nf(t, st0.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM promo_credit_events WHERE account_id='acct_legacy'`).Scan(&cnt))
	if cnt != 2 {
		t.Fatalf("promo_credit_events count = %d, want 2 (legacy row preserved + new conversion)", cnt)
	}
}
