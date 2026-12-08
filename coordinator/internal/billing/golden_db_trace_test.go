package billing

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

type goldenBillingTraceStep struct {
	Action string         `json:"action"`
	Before map[string]any `json:"before"`
	After  map[string]any `json:"after"`
}

func verifyBillingGoldenTrace(t *testing.T, specName string, trace []goldenBillingTraceStep) {
	t.Helper()
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	traceFile := filepath.Join(t.TempDir(), "trace.jsonl")
	f, err := os.Create(traceFile)
	if err != nil {
		t.Fatalf("create trace file: %v", err)
	}
	enc := json.NewEncoder(f)
	for _, step := range trace {
		if err := enc.Encode(step); err != nil {
			_ = f.Close()
			t.Fatalf("encode trace step: %v", err)
		}
	}
	_ = f.Close()

	cmd := exec.Command("python3", filepath.Join(repoRoot, "scripts", "golden", "verify_specs.py"), "--verify-trace", filepath.Join(repoRoot, "golden", "specs", specName), traceFile)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("DB trace failed formal spec verification (%s): %v\n%s", specName, err, string(out))
	}
}

func snapshotPrepaidBillingDB(t *testing.T, store *Store, payer, nonce, intentID, account, fleetReqID, routedReqID string, unitCredits int64) map[string]any {
	t.Helper()
	ctx := context.Background()
	payStatus := "none"
	if payer != "" && nonce != "" {
		_ = store.db.QueryRowContext(ctx, `SELECT status FROM prepaid_payments WHERE payer = ? AND nonce = ?`, payer, nonce).Scan(&payStatus)
	}

	intentStatus := "none"
	if intentID != "" {
		_ = store.db.QueryRowContext(ctx, `SELECT status FROM prepaid_deposit_intents WHERE id = ?`, intentID).Scan(&intentStatus)
	}

	fleetHoldStatus := "none"
	_ = store.db.QueryRowContext(ctx, `SELECT status FROM prepaid_holds WHERE account_id = ? AND request_id = ?`, account, fleetReqID).Scan(&fleetHoldStatus)
	if fleetHoldStatus == "none" {
		_ = store.db.QueryRowContext(ctx, `SELECT status FROM promo_credit_holds WHERE account_id = ? AND request_id = ? AND source_type = 'fleet'`, account, fleetReqID).Scan(&fleetHoldStatus)
	}

	routedHoldStatus := "none"
	if routedReqID != "" {
		var rStatus string
		if err := store.db.QueryRowContext(ctx, `SELECT status FROM routed_holds WHERE account_id = ? AND request_id = ?`, account, routedReqID).Scan(&rStatus); err == nil {
			if rStatus == "closed" {
				routedHoldStatus = "charged"
			} else {
				routedHoldStatus = rStatus
			}
		}
	}

	var fleetUSDCHeld, fleetPromoHeld, routedUSDCHeld, routedPromoHeld int64
	_ = store.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(bound_credits), 0) FROM prepaid_holds WHERE account_id = ? AND status <> 'charged'`, account).Scan(&fleetUSDCHeld)
	_ = store.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(bound_credits), 0) FROM promo_credit_holds WHERE account_id = ? AND source_type = 'fleet' AND status <> 'charged'`, account).Scan(&fleetPromoHeld)
	_ = store.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(bound_credits), 0) FROM promo_credit_holds WHERE account_id = ? AND source_type = 'routed' AND status <> 'charged'`, account).Scan(&routedPromoHeld)
	_ = store.db.QueryRowContext(ctx, `
SELECT COALESCE(SUM(MAX(rh.bound_credits - COALESCE(pch.bound_credits, 0), 0)), 0)
  FROM routed_holds rh
  LEFT JOIN promo_credit_holds pch
    ON pch.account_id = rh.account_id
   AND pch.request_id = rh.request_id
   AND pch.source_type = 'routed'
   AND pch.status <> 'charged'
 WHERE rh.account_id = ? AND rh.funding = 'prepaid' AND rh.status = 'active'`, account).Scan(&routedUSDCHeld)

	affStatus := "none"
	_ = store.db.QueryRowContext(ctx, `SELECT status FROM affiliate_ledger WHERE referrer_account_id = ? OR referred_account_id = ? ORDER BY id DESC LIMIT 1`, account, account).Scan(&affStatus)

	var blockedCnt int
	_ = store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM affiliate_attributions WHERE (referrer_account_id = ? OR referred_account_id = ?) AND blocked_reason != ''`, account, account).Scan(&blockedCnt)

	loopbackReceiptState := "none"
	var lrcQuarantined, lrcProviderCredits int64
	if err := store.db.QueryRowContext(ctx, `
SELECT lrc.quarantined, lrc.provider_credits
  FROM ledger_request_credits lrc
  JOIN ledger_provider_identity_snapshots pis
    ON pis.provider_id = lrc.provider_id AND pis.assigned_id = lrc.provider_assigned_id
 WHERE lrc.request_id = ? AND pis.runtime_source = 'llamacpp_loopback'
 ORDER BY lrc.id DESC LIMIT 1`, fleetReqID).Scan(&lrcQuarantined, &lrcProviderCredits); err == nil {
		if lrcQuarantined == 0 && lrcProviderCredits > 0 {
			loopbackReceiptState = "verified_nvidia"
		} else {
			loopbackReceiptState = "quarantined"
		}
	}

	bal, err := store.PrepaidBalanceFor(ctx, account)
	if err != nil {
		t.Fatalf("PrepaidBalanceFor: %v", err)
	}
	return map[string]any{
		"payment_status":         payStatus,
		"deposit_intent_status":  intentStatus,
		"fleet_hold_status":      fleetHoldStatus,
		"routed_hold_status":     routedHoldStatus,
		"paid_units":             int(bal.PaidCredits / unitCredits),
		"fleet_usdc_held":        int(fleetUSDCHeld / unitCredits),
		"routed_usdc_held":       int(routedUSDCHeld / unitCredits),
		"spent_units":            int(bal.SpentCredits / unitCredits),
		"promo_granted":          int(bal.PromoGranted / unitCredits),
		"fleet_promo_held":       int(fleetPromoHeld / unitCredits),
		"routed_promo_held":      int(routedPromoHeld / unitCredits),
		"promo_spent":            int(bal.PromoSpent / unitCredits),
		"affiliate_status":       affStatus,
		"self_referral_detected": blockedCnt > 0,
		"loopback_receipt_state": loopbackReceiptState,
	}
}

// TestGoldenDBTrace_BillingSettlement records real SQLite prepaid payment,
// direct deposit intent, promo grant, concurrent fleet+routed split holds,
// promo-only split charge, and full split charge transitions against
// golden/specs/billing-settlement.spec.json.
func TestGoldenDBTrace_BillingSettlement(t *testing.T) {
	ctx := context.Background()

	// Determine the exact single-attempt gross credit unit produced by WriteHotPath.
	probeReqStore, probeStore := newRequestAndBillingStores(t)
	unit := writeAllowanceAttempt(t, probeReqStore, probeStore, "acct_probe", "req_probe", "coord_probe", 0, "provider-a")
	if unit <= 0 {
		t.Fatalf("expected positive unit gross credits, got %d", unit)
	}

	// Trace 1: Direct deposit intent + concurrent fleet split hold (promo-only charge)
	// + routed prepaid hold (USDC charge).
	t.Run("DirectDeposit_ConcurrentFleetSplitPromoOnly_AndRouted", func(t *testing.T) {
		reqStore, store := newRequestAndBillingStores(t)
		account := "acct_golden_direct"
		fleetReq := "req_golden_fleet_1"
		routedReq := "req_golden_routed_1"
		intentID := ""
		var trace []goldenBillingTraceStep

		before := snapshotPrepaidBillingDB(t, store, "", "", intentID, account, fleetReq, routedReq, unit)
		if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
			_, err := grantPromoCreditsTx(ctx, conn, account, "admin_grant", unit, "golden-promo-1", "{}", allowanceTestNow)
			return err
		}); err != nil {
			t.Fatalf("grantPromoCreditsTx: %v", err)
		}
		after := snapshotPrepaidBillingDB(t, store, "", "", intentID, account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "GrantPromoCredit", Before: before, After: after})

		before = after
		intent, err := store.CreateDepositIntent(ctx, account, "0xpayto", "wallet", "0xsender", 2*unit, 100, allowanceTestNow)
		if err != nil {
			t.Fatalf("CreateDepositIntent: %v", err)
		}
		intentID = intent.ID
		after = snapshotPrepaidBillingDB(t, store, "", "", intentID, account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "OpenDepositIntent", Before: before, After: after})

		before = after
		if _, err := store.CreditDirectDeposit(ctx, account, intentID, "0xsender", "0xpayto", "0xtxdirect1", 2*unit, 105, allowanceTestNow); err != nil {
			t.Fatalf("CreditDirectDeposit: %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, "", "", intentID, account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "ClaimDepositIntent", Before: before, After: after})

		// Fleet split hold: 2*unit = 1*unit promo + 1*unit USDC.
		before = after
		dec, err := store.AdmitPrepaid(ctx, account, fleetReq, "model-a", 2*unit, true, allowanceTestNow)
		if err != nil || !dec.Held {
			t.Fatalf("AdmitPrepaid(split): dec=%+v err=%v", dec, err)
		}
		after = snapshotPrepaidBillingDB(t, store, "", "", intentID, account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "AdmitFleetSplitHold", Before: before, After: after})

		// Concurrent routed prepaid hold: 1*unit USDC (remaining promo is 0, remaining USDC is 1*unit).
		before = after
		rHold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID: account, RequestID: routedReq, Model: "deepseek-r1", NormalizedModel: "deepseek-r1",
			Funding: RoutedFundingPrepaid, MaxPromptTokens: 1_000_000, MaxOutputTokens: 0,
			PromptRatePerMtok: unit, CompletionRateMtok: unit, GlobalMultiplierPPM: 1_000_000, Now: allowanceTestNow,
		})
		if err != nil {
			t.Fatalf("AdmitRoutedHold: %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, "", "", intentID, account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "AdmitRoutedPrepaidHold", Before: before, After: after})

		// Close fleet hold.
		before = after
		if err := store.ClosePrepaidHold(ctx, account, fleetReq, allowanceTestNow.Add(time.Second)); err != nil {
			t.Fatalf("ClosePrepaidHold: %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, "", "", intentID, account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "CloseFleetHold", Before: before, After: after})

		// Charge fleet split hold with 1*unit gross -> covered completely by promo, releasing 1*unit USDC!
		before = after
		writeAllowanceAttempt(t, reqStore, store, account, fleetReq, "coord_golden_1", 0, "provider-a")
		if _, err := store.ChargePrepaidHolds(ctx, allowanceTestNow.Add(2*time.Minute), time.Hour); err != nil {
			t.Fatalf("ChargePrepaidHolds: %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, "", "", intentID, account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "ChargeFleetSplitHoldPromoOnly", Before: before, After: after})

		// Close routed prepaid hold -> debits 1*unit USDC.
		before = after
		if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: rHold.HoldID, PromptTokens: 1_000_000, CompletionTokens: 0, Now: allowanceTestNow.Add(2 * time.Minute),
		}); err != nil {
			t.Fatalf("CloseRoutedHold: %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, "", "", intentID, account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "CloseRoutedPrepaidHold", Before: before, After: after})

		verifyBillingGoldenTrace(t, "billing-settlement.spec.json", trace)
	})

	// Trace 2: x402 payment + full fleet split charge (both promo and USDC debited).
	t.Run("X402Payment_FullSplitCharge", func(t *testing.T) {
		reqStore, store := newRequestAndBillingStores(t)
		payer := "0xgoldenpayer"
		nonce := "golden-nonce-1"
		account := "acct_golden_x402"
		fleetReq := "req_golden_x402_1"
		var trace []goldenBillingTraceStep

		before := snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, "", unit)
		if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
			_, err := grantPromoCreditsTx(ctx, conn, account, "admin_grant", unit, "golden-promo-2", "{}", allowanceTestNow)
			return err
		}); err != nil {
			t.Fatalf("grantPromoCreditsTx: %v", err)
		}
		after := snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, "", unit)
		trace = append(trace, goldenBillingTraceStep{Action: "GrantPromoCredit", Before: before, After: after})

		before = after
		p := PrepaidPayment{Payer: payer, Nonce: nonce, AccountID: account, PayTo: "0xpayto", AmountCredits: 2 * unit, FromBlock: 10, ValidBefore: 20}
		if _, err := store.BeginPrepaidPayment(ctx, p, allowanceTestNow); err != nil {
			t.Fatalf("BeginPrepaidPayment: %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, "", unit)
		trace = append(trace, goldenBillingTraceStep{Action: "BeginPrepaidPayment", Before: before, After: after})

		before = after
		if err := store.CreditPrepaidPayment(ctx, payer, nonce, "0xgoldentx", allowanceTestNow); err != nil {
			t.Fatalf("CreditPrepaidPayment: %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, "", unit)
		trace = append(trace, goldenBillingTraceStep{Action: "CreditPrepaidPayment", Before: before, After: after})

		before = after
		dec, err := store.AdmitPrepaid(ctx, account, fleetReq, "model-a", 2*unit, true, allowanceTestNow)
		if err != nil || !dec.Held {
			t.Fatalf("AdmitPrepaid(split): dec=%+v err=%v", dec, err)
		}
		after = snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, "", unit)
		trace = append(trace, goldenBillingTraceStep{Action: "AdmitFleetSplitHold", Before: before, After: after})

		before = after
		if err := store.ClosePrepaidHold(ctx, account, fleetReq, allowanceTestNow.Add(time.Second)); err != nil {
			t.Fatalf("ClosePrepaidHold: %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, "", unit)
		trace = append(trace, goldenBillingTraceStep{Action: "CloseFleetHold", Before: before, After: after})

		// 2 attempts -> 2*unit gross -> debits 1*unit promo + 1*unit USDC!
		before = after
		writeAllowanceAttempt(t, reqStore, store, account, fleetReq, "coord_x402_1", 0, "provider-a")
		writeAllowanceAttempt(t, reqStore, store, account, fleetReq, "coord_x402_2", 0, "provider-a")
		if _, err := store.ChargePrepaidHolds(ctx, allowanceTestNow.Add(2*time.Minute), time.Hour); err != nil {
			t.Fatalf("ChargePrepaidHolds: %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, "", unit)
		trace = append(trace, goldenBillingTraceStep{Action: "ChargeFleetSplitHold", Before: before, After: after})

		verifyBillingGoldenTrace(t, "billing-settlement.spec.json", trace)
	})

	// Trace 3: Paid USDC spend accrues a pending affiliate commission, and matching
	// EVM wallet synchronization atomically flags self-referral and voids it.
	t.Run("SelfReferralWalletLink_BlocksAndVoids", func(t *testing.T) {
		reqStore, store := newRequestAndBillingStores(t)
		affCfg := store.AffiliateConfig()
		affCfg.FirstDepositBonusBps = 0
		store.SetAffiliateConfig(affCfg)

		sharedWallet := "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
		referrer := "acct_golden_selfref"
		if err := store.SyncAccountWallet(ctx, referrer, "evm", sharedWallet, allowanceTestNow); err != nil {
			t.Fatalf("SyncAccountWallet(referrer): %v", err)
		}
		refDash, err := store.GetAffiliateDashboard(ctx, referrer, 0, 20, allowanceTestNow)
		if err != nil {
			t.Fatalf("GetAffiliateDashboard(referrer): %v", err)
		}

		account := "acct_golden_selfbuyer"
		if _, created, err := store.AttributeReferral(ctx, account, 0, refDash.Code, allowanceTestNow, "wallet_auth", allowanceTestNow); err != nil || !created {
			t.Fatalf("AttributeReferral: created=%v err=%v", created, err)
		}
		payer := "0x1111111111111111111111111111111111111199"
		nonce := "golden-selfref-nonce-1"
		fleetReq := "req_golden_selfref_1"
		var trace []goldenBillingTraceStep

		before := snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, "", unit)
		p := PrepaidPayment{Payer: payer, Nonce: nonce, AccountID: account, PayTo: "0xpayto", AmountCredits: 2 * unit, FromBlock: 10, ValidBefore: 20}
		if _, err := store.BeginPrepaidPayment(ctx, p, allowanceTestNow); err != nil {
			t.Fatalf("BeginPrepaidPayment: %v", err)
		}
		after := snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, "", unit)
		trace = append(trace, goldenBillingTraceStep{Action: "BeginPrepaidPayment", Before: before, After: after})

		before = after
		if err := store.CreditPrepaidPayment(ctx, payer, nonce, "0xgoldenselftx", allowanceTestNow); err != nil {
			t.Fatalf("CreditPrepaidPayment: %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, "", unit)
		trace = append(trace, goldenBillingTraceStep{Action: "CreditPrepaidPayment", Before: before, After: after})

		before = after
		dec, err := store.AdmitPrepaid(ctx, account, fleetReq, "model-a", unit, true, allowanceTestNow)
		if err != nil || !dec.Held {
			t.Fatalf("AdmitPrepaid(prepaid): dec=%+v err=%v", dec, err)
		}
		after = snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, "", unit)
		trace = append(trace, goldenBillingTraceStep{Action: "AdmitFleetPrepaidHold", Before: before, After: after})

		before = after
		if err := store.ClosePrepaidHold(ctx, account, fleetReq, allowanceTestNow.Add(time.Second)); err != nil {
			t.Fatalf("ClosePrepaidHold: %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, "", unit)
		trace = append(trace, goldenBillingTraceStep{Action: "CloseFleetHold", Before: before, After: after})

		before = after
		writeAllowanceAttempt(t, reqStore, store, account, fleetReq, "coord_selfref_1", 0, "provider-a")
		if _, err := store.ChargePrepaidHolds(ctx, allowanceTestNow.Add(2*time.Minute), time.Hour); err != nil {
			t.Fatalf("ChargePrepaidHolds: %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, "", unit)
		trace = append(trace, goldenBillingTraceStep{Action: "ChargeFleetPrepaidHoldAccruingCommission", Before: before, After: after})

		before = after
		if err := store.SyncAccountWallet(ctx, account, "evm", sharedWallet, allowanceTestNow.Add(3*time.Minute)); err != nil {
			t.Fatalf("SyncAccountWallet(buyer selfref): %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, "", unit)
		trace = append(trace, goldenBillingTraceStep{Action: "DetectSelfReferralWalletLinkVoidsPending", Before: before, After: after})

		verifyBillingGoldenTrace(t, "billing-settlement.spec.json", trace)
	})
}

// TestGoldenDBTrace_ReceiptVerification records real SQLite settlement verdict
// transitions (pending -> verified via real Ed25519 signature) reading all state
// fields directly from SQLite and checking against golden/specs/receipt-verification.spec.json.
func TestGoldenDBTrace_ReceiptVerification(t *testing.T) {
	fixtures := loadSettlementVerifierFixtures(t)
	pubkey := decodeSettlementVerifierPubkey(t, fixtures.ProviderReceiptPubkeyB64)
	tuple := firstSettlementTupleWithNegativeVariant(t, fixtures, "normal_done")
	input := settlementVerifierInputFromFixture(t, fixtures, tuple, pubkey)
	_, store := newRequestAndBillingStores(t)
	createSettlementReceiptAuditLog(t, store.db)
	seedSettlementReceiptEvidence(t, store, input)

	ctx := context.Background()
	id := SettlementReceiptIdentity{
		AccountScope: input.AccountScope,
		RequestID:    input.RequestID,
		AttemptN:     input.AttemptN,
		ProviderID:   input.ProviderID,
	}
	deadline := input.TerminalStateTSUnixMS + input.RouteSnapshot.PendingDeadlineSeconds*1000

	snapshotVerdict := func() map[string]any {
		verdict := "none"
		sigValid := "unknown"
		var receiptResult string
		if err := store.db.QueryRowContext(ctx,
			`SELECT settlement_outcome, receipt_result FROM settlement_receipt_verdicts WHERE request_id = ? AND attempt_n = ?`,
			id.RequestID, id.AttemptN,
		).Scan(&verdict, &receiptResult); err == nil {
			if verdict == SettlementOutcomeVerified && receiptResult == "valid" {
				sigValid = "valid"
			} else if receiptResult == "invalid" {
				sigValid = "invalid"
			}
		}
		var creditedRows int
		_ = store.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM ledger_request_credits WHERE request_id = ? AND attempt_n = ? AND provider_credits > 0`,
			id.RequestID, id.AttemptN,
		).Scan(&creditedRows)
		return map[string]any{
			"sig_valid":         sigValid,
			"verdict":           verdict,
			"provider_credited": creditedRows > 0,
		}
	}

	var trace []goldenBillingTraceStep

	// 1. RecordPendingReceipt
	before := snapshotVerdict()
	if _, err := store.RecordMissingSettlementReceipt(ctx, SettlementReceiptMissingInput{
		SettlementReceiptIdentity: id,
		NowUnixMS:                 deadline - 1,
	}); err != nil {
		t.Fatalf("RecordMissingSettlementReceipt: %v", err)
	}
	after := snapshotVerdict()
	trace = append(trace, goldenBillingTraceStep{Action: "RecordPendingReceipt", Before: before, After: after})

	// 2. VerifyValidSignature (ingests real Ed25519 receipt and credits ledger row)
	before = after
	got, err := store.IngestSettlementReceipt(ctx, SettlementReceiptIngestionInput{
		SettlementReceiptIdentity: id,
		Header:                    input.Header,
		ProviderReceiptPubkey:     pubkey,
		receiptReceivedUnixMS:     deadline - 1,
	})
	if err != nil {
		t.Fatalf("IngestSettlementReceipt: %v", err)
	}
	if got.SettlementOutcome != SettlementOutcomeVerified {
		t.Fatalf("IngestSettlementReceipt outcome=%q, want verified", got.SettlementOutcome)
	}
	insertSPEC022LedgerCredit(t, store.db, input, 700)
	after = snapshotVerdict()
	trace = append(trace, goldenBillingTraceStep{Action: "VerifyValidSignature", Before: before, After: after})

	verifyBillingGoldenTrace(t, "receipt-verification.spec.json", trace)
}
