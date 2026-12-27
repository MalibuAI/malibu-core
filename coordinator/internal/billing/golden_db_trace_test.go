package billing

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/jcs"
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
	var baseHDAddrExists int
	_ = store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM prepaid_base_deposit_addresses WHERE account_id = ?)`, account).Scan(&baseHDAddrExists)
	baseHDAssigned := baseHDAddrExists == 1

	var tronAddrExists int
	_ = store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM prepaid_tron_deposit_addresses WHERE account_id = ?)`, account).Scan(&tronAddrExists)
	tronAssigned := tronAddrExists == 1

	payStatus := "none"
	if payer != "" && nonce != "" {
		_ = store.db.QueryRowContext(ctx, `SELECT status FROM prepaid_payments WHERE payer = ? AND nonce = ?`, payer, nonce).Scan(&payStatus)
	} else if baseHDAssigned {
		_ = store.db.QueryRowContext(ctx, `SELECT status FROM prepaid_payments WHERE account_id = ? AND nonce LIKE 'tx:base_hd:%' ORDER BY created_at_utc DESC LIMIT 1`, account).Scan(&payStatus)
	} else if tronAssigned {
		_ = store.db.QueryRowContext(ctx, `SELECT status FROM prepaid_payments WHERE account_id = ? AND nonce LIKE 'tx:tron_trc20:%' ORDER BY created_at_utc DESC LIMIT 1`, account).Scan(&payStatus)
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
		var rOffline int
		if err := store.db.QueryRowContext(ctx, `SELECT status, offline FROM routed_holds WHERE account_id = ? AND request_id = ?`, account, routedReqID).Scan(&rStatus, &rOffline); err == nil {
			switch {
			case rStatus == "closed":
				routedHoldStatus = "charged"
			case rOffline == 1:
				// SPEC-005 §2.1d item 6: an active late-admitted hold.
				routedHoldStatus = "offline"
			default:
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
 WHERE rh.account_id = ? AND rh.funding = 'prepaid' AND rh.status = 'active' AND rh.offline = 0`, account).Scan(&routedUSDCHeld)
	var routedOverdraftCredits int64
	_ = store.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(overdraft_credits), 0) FROM routed_overdrafts WHERE account_id = ?`, account).Scan(&routedOverdraftCredits)
	// routed_overdraft_backed: every overdraft row is the part of its charge
	// the funds available to it could not cover (a real deficit then).
	var overdraftUnbacked int
	_ = store.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM routed_overdrafts WHERE account_id = ? AND overdraft_credits <> gross_credits - available_before_credits)`, account).Scan(&overdraftUnbacked)

	// SPEC-005 §2.1e media lane: the traces run one media job at a time per
	// account, so the account's media holds give the job's state.
	mediaHoldStatus := "none"
	var mediaActive, mediaClosed int
	_ = store.db.QueryRowContext(ctx, `
SELECT COALESCE(SUM(status = 'active'), 0), COALESCE(SUM(status = 'closed'), 0) FROM media_holds WHERE account_id = ?`, account).Scan(&mediaActive, &mediaClosed)
	switch {
	case mediaActive > 0:
		mediaHoldStatus = "active"
	case mediaClosed > 0:
		mediaHoldStatus = "settled"
	}
	// media_job_charged: the latest settled media job billed at least one
	// unit; an active (re-admitted) job has not been charged yet.
	mediaJobCharged := 0
	if mediaHoldStatus == "settled" {
		var billed int64
		var outcome string
		if err := store.db.QueryRowContext(ctx, `
SELECT outcome, billed_units FROM media_billing_charges WHERE account_id = ? ORDER BY charge_id DESC LIMIT 1`, account).Scan(&outcome, &billed); err == nil && outcome == MediaOutcomeSucceeded && billed >= 1 {
			mediaJobCharged = 1
		}
	}
	mediaGatewayJob := "none"
	if mediaHoldStatus == "active" {
		mediaGatewayJob = "journaled"
	}
	var mediaUSDCHeld, mediaPromoHeld int64
	_ = store.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(bound_credits), 0) FROM promo_credit_holds WHERE account_id = ? AND source_type = 'media' AND status <> 'charged'`, account).Scan(&mediaPromoHeld)
	_ = store.db.QueryRowContext(ctx, `
SELECT COALESCE(SUM(MAX(mh.bound_credits - COALESCE(pch.bound_credits, 0), 0)), 0)
  FROM media_holds mh
  LEFT JOIN promo_credit_holds pch
    ON pch.account_id = mh.account_id
   AND pch.request_id = mh.request_id
   AND pch.source_type = 'media'
   AND pch.status <> 'charged'
 WHERE mh.account_id = ? AND mh.funding = 'prepaid' AND mh.status = 'active'`, account).Scan(&mediaUSDCHeld)

	affStatus := "none"
	_ = store.db.QueryRowContext(ctx, `SELECT status FROM affiliate_ledger WHERE referrer_account_id = ? OR referred_account_id = ? ORDER BY id DESC LIMIT 1`, account, account).Scan(&affStatus)

	var blockedCnt int
	_ = store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM affiliate_attributions WHERE (referrer_account_id = ? OR referred_account_id = ?) AND blocked_reason != ''`, account, account).Scan(&blockedCnt)

	loopbackReceiptState := "none"
	if fleetReqID != "" {
		var coordReqID string
		var attemptN int64
		var lrcProviderID string
		var lrcQuarantined, lrcProviderCredits int64
		err := store.db.QueryRowContext(ctx, `
SELECT lrc.request_id, lrc.attempt_n, lrc.provider_id, lrc.quarantined, lrc.provider_credits
  FROM ledger_request_credits lrc
  JOIN ledger_provider_identity_snapshots pis
    ON pis.request_id = lrc.request_id
   AND pis.attempt_n = lrc.attempt_n
   AND pis.provider_assigned_id = lrc.provider_assigned_id
  LEFT JOIN request_log rl
    ON rl.request_id = lrc.request_id
 WHERE (lrc.request_id = ? OR rl.external_request_id = ?)
   AND pis.runtime_source = 'llamacpp_loopback'
 ORDER BY lrc.id DESC LIMIT 1`, fleetReqID, fleetReqID).Scan(&coordReqID, &attemptN, &lrcProviderID, &lrcQuarantined, &lrcProviderCredits)
		if err != nil && err != sql.ErrNoRows {
			t.Fatalf("query loopback receipt state: %v", err)
		}
		if err == nil {
			if lrcQuarantined == 0 && lrcProviderCredits > 0 {
				var outputCount, verdictCount int
				if err := store.db.QueryRowContext(ctx, `
SELECT COUNT(*)
  FROM settlement_attempt_outputs
 WHERE request_id = ? AND attempt_n = ? AND provider_id = ? AND usage_source = ?`,
					coordReqID, attemptN, lrcProviderID, UsageSourceCoordinatorObserved).Scan(&outputCount); err != nil {
					t.Fatalf("query settlement_attempt_outputs: %v", err)
				}
				if err := store.db.QueryRowContext(ctx, `
SELECT COUNT(*)
  FROM settlement_receipt_verdicts
 WHERE request_id = ? AND attempt_n = ? AND provider_id = ? AND closed = 1 AND settlement_outcome = ? AND receipt_result = ?`,
					coordReqID, attemptN, lrcProviderID, SettlementOutcomeVerified, SettlementReceiptResultValid).Scan(&verdictCount); err != nil {
					t.Fatalf("query settlement_receipt_verdicts: %v", err)
				}
				if outputCount > 0 && verdictCount > 0 {
					loopbackReceiptState = "verified_nvidia"
				} else {
					loopbackReceiptState = "quarantined"
				}
			} else {
				loopbackReceiptState = "quarantined"
			}
		}
	}

	bal, err := store.PrepaidBalanceFor(ctx, account)
	if err != nil {
		t.Fatalf("PrepaidBalanceFor: %v", err)
	}
	return map[string]any{
		"payment_status":              payStatus,
		"deposit_intent_status":       intentStatus,
		"hd_deposit_address_assigned": baseHDAssigned || tronAssigned,
		"fleet_hold_status":           fleetHoldStatus,
		"routed_hold_status":          routedHoldStatus,
		"paid_units":                  int(bal.PaidCredits / unitCredits),
		"fleet_usdc_held":             int(fleetUSDCHeld / unitCredits),
		"routed_usdc_held":            int(routedUSDCHeld / unitCredits),
		"spent_units":                 int(bal.SpentCredits / unitCredits),
		"promo_granted":               int(bal.PromoGranted / unitCredits),
		"fleet_promo_held":            int(fleetPromoHeld / unitCredits),
		"routed_promo_held":           int(routedPromoHeld / unitCredits),
		"media_hold_status":           mediaHoldStatus,
		"media_usdc_held":             int(mediaUSDCHeld / unitCredits),
		"media_promo_held":            int(mediaPromoHeld / unitCredits),
		"media_job_charged":           mediaJobCharged,
		// The gateway journal is not persisted here. By the gateway's
		// contract (proven by gateway/internal/router/media_journal_test.go)
		// every media admit is journaled before it is sent and sealed when
		// the hold settles, and this side of the trace never delivers.
		"media_gateway_job":       mediaGatewayJob,
		"promo_spent":             int(bal.PromoSpent / unitCredits),
		"affiliate_status":        affStatus,
		"self_referral_detected":  blockedCnt > 0,
		"loopback_receipt_state":  loopbackReceiptState,
		"routed_overdraft_units":  int((routedOverdraftCredits + unitCredits - 1) / unitCredits),
		"routed_overdraft_backed": overdraftUnbacked == 0,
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

		// Fleet prepaid hold: 1*unit USDC (promo credits are ineligible on Fleet).
		before = after
		dec, err := store.AdmitPrepaid(ctx, account, fleetReq, "model-a", unit, true, allowanceTestNow)
		if err != nil || !dec.Held {
			t.Fatalf("AdmitPrepaid(usdc): dec=%+v err=%v", dec, err)
		}
		after = snapshotPrepaidBillingDB(t, store, "", "", intentID, account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "AdmitFleetPrepaidHold", Before: before, After: after})

		// Concurrent routed split hold: 2*unit = 1*unit promo + 1*unit USDC.
		before = after
		rHold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID: account, RequestID: routedReq, Model: "deepseek-r1", NormalizedModel: "deepseek-r1",
			Funding: RoutedFundingPrepaid, MaxPromptTokens: 1_000_000, MaxOutputTokens: 1_000_000,
			PromptRatePerMtok: unit, CompletionRateMtok: unit, GlobalMultiplierPPM: 1_000_000, Now: allowanceTestNow,
		})
		if err != nil {
			t.Fatalf("AdmitRoutedHold: %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, "", "", intentID, account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "AdmitRoutedSplitHold", Before: before, After: after})

		// Close fleet hold.
		before = after
		if err := store.ClosePrepaidHold(ctx, account, fleetReq, allowanceTestNow.Add(time.Second)); err != nil {
			t.Fatalf("ClosePrepaidHold: %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, "", "", intentID, account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "CloseFleetHold", Before: before, After: after})

		// Charge fleet hold -> debits 1*unit USDC.
		before = after
		writeAllowanceAttempt(t, reqStore, store, account, fleetReq, "coord_golden_1", 0, "provider-a")
		if _, err := store.ChargePrepaidHolds(ctx, allowanceTestNow.Add(2*time.Minute), time.Hour); err != nil {
			t.Fatalf("ChargePrepaidHolds: %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, "", "", intentID, account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "ChargeFleetPrepaidHold", Before: before, After: after})

		// Close routed split hold with 1*unit gross -> covered completely by promo, releasing 1*unit USDC!
		before = after
		if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: rHold.HoldID, PromptTokens: 1_000_000, CompletionTokens: 0, Now: allowanceTestNow.Add(2 * time.Minute),
		}); err != nil {
			t.Fatalf("CloseRoutedHold: %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, "", "", intentID, account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "CloseRoutedSplitHoldPromoOnly", Before: before, After: after})

		verifyBillingGoldenTrace(t, "billing-settlement.spec.json", trace)
	})

	// Trace 1c (SPEC-005 §2.1d item 6): routed offline admit. A late admit
	// over an open routed hold is refused without a write (the gateway
	// closes that hold); a late admit closes funded; a second closes past
	// the balance and records its overdraft.
	t.Run("DirectDeposit_RoutedLateAdmit_OpenHold_Overdraft", func(t *testing.T) {
		_, store := newRequestAndBillingStores(t)
		account := "acct_golden_late"
		routedReq := "req_golden_late_routed_1"
		var trace []goldenBillingTraceStep
		snap := func(intentID string) map[string]any {
			return snapshotPrepaidBillingDB(t, store, "", "", intentID, account, "", routedReq, unit)
		}
		lateIn := func(holdID, req string) RoutedLateAdmission {
			return RoutedLateAdmission{
				RoutedHoldAdmission: RoutedHoldAdmission{
					HoldID: holdID, AccountID: account, RequestID: req, Model: "deepseek-r1", NormalizedModel: "deepseek-r1",
					Funding: RoutedFundingPrepaid, MaxPromptTokens: 1_000_000, PromptRatePerMtok: unit, CompletionRateMtok: unit,
					GlobalMultiplierPPM: 1_000_000, Now: allowanceTestNow,
				},
				OfflineBoundCredits: 3 * unit, OfflineAdmittedAt: allowanceTestNow.Add(-time.Minute), CapCredits: unit,
			}
		}

		before := snap("")
		intent, err := store.CreateDepositIntent(ctx, account, "0xpayto", "wallet", "0xsender", 2*unit, 100, allowanceTestNow)
		if err != nil {
			t.Fatalf("CreateDepositIntent: %v", err)
		}
		after := snap(intent.ID)
		trace = append(trace, goldenBillingTraceStep{Action: "OpenDepositIntent", Before: before, After: after})

		before = after
		if _, err := store.CreditDirectDeposit(ctx, account, intent.ID, "0xsender", "0xpayto", "0xtxlate1", 2*unit, 105, allowanceTestNow); err != nil {
			t.Fatalf("CreditDirectDeposit: %v", err)
		}
		after = snap(intent.ID)
		trace = append(trace, goldenBillingTraceStep{Action: "ClaimDepositIntent", Before: before, After: after})

		before = after
		online, err := store.AdmitRoutedHold(ctx, lateIn("", routedReq).RoutedHoldAdmission)
		if err != nil {
			t.Fatalf("AdmitRoutedHold: %v", err)
		}
		after = snap(intent.ID)
		trace = append(trace, goldenBillingTraceStep{Action: "AdmitRoutedPrepaidHold", Before: before, After: after})

		// The late admit for the same request names the open hold and
		// writes nothing.
		var open *RoutedOpenHoldError
		if _, err := store.LateAdmitRoutedHold(ctx, lateIn("rh_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa1", routedReq)); !errors.As(err, &open) || open.HoldID != online.HoldID {
			t.Fatalf("LateAdmitRoutedHold(open hold): %v", err)
		}
		if got := snap(intent.ID); !reflect.DeepEqual(got, after) {
			t.Fatalf("refused late admit changed state: %v -> %v", after, got)
		}

		before = after
		if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: online.HoldID, PromptTokens: 1_000_000, Now: allowanceTestNow}); err != nil {
			t.Fatalf("CloseRoutedHold(online): %v", err)
		}
		after = snap(intent.ID)
		trace = append(trace, goldenBillingTraceStep{Action: "CloseRoutedPrepaidHold", Before: before, After: after})

		before = after
		routedReq = "req_golden_late_routed_2"
		h1, err := store.LateAdmitRoutedHold(ctx, lateIn("rh_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa2", routedReq))
		if err != nil || h1.BoundCredits != unit {
			t.Fatalf("LateAdmitRoutedHold: %+v err=%v", h1, err)
		}
		after = snap(intent.ID)
		trace = append(trace, goldenBillingTraceStep{Action: "LateAdmitRouted", Before: before, After: after})

		before = after
		if c, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h1.HoldID, PromptTokens: 1_000_000, Now: allowanceTestNow}); err != nil || c.OverdraftCredits != 0 {
			t.Fatalf("CloseRoutedHold(funded offline): %+v err=%v", c, err)
		}
		after = snap(intent.ID)
		trace = append(trace, goldenBillingTraceStep{Action: "CloseRoutedOfflineHold", Before: before, After: after})

		before = after
		routedReq = "req_golden_late_routed_3"
		h2, err := store.LateAdmitRoutedHold(ctx, lateIn("rh_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa3", routedReq))
		if err != nil {
			t.Fatalf("LateAdmitRoutedHold: %v", err)
		}
		after = snap(intent.ID)
		trace = append(trace, goldenBillingTraceStep{Action: "LateAdmitRouted", Before: before, After: after})

		before = after
		if c, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h2.HoldID, PromptTokens: 1_000_000, Now: allowanceTestNow}); err != nil || c.OverdraftCredits != unit {
			t.Fatalf("CloseRoutedHold(overdraft): %+v err=%v", c, err)
		}
		after = snap(intent.ID)
		trace = append(trace, goldenBillingTraceStep{Action: "CloseRoutedOfflineHoldOverdraft", Before: before, After: after})

		verifyBillingGoldenTrace(t, "billing-settlement.spec.json", trace)
	})

	// Trace 1b (SPEC-005 §2.1e): direct deposit + media split hold charged
	// promo-only for a partial delivery, a media prepaid hold refunded on
	// failure, and a media prepaid hold charged in full.
	t.Run("DirectDeposit_MediaSplitPartial_Refund_Charge", func(t *testing.T) {
		_, store := newRequestAndBillingStores(t)
		store.SetMediaRateCard(config.MediaRateCard{"golden-img": {Kind: config.MediaKindImage, Images: []config.MediaImageRate{{Size: "s", Quality: "q", CreditsPerImage: unit}}}})
		account := "acct_golden_media"
		intentID := ""
		var trace []goldenBillingTraceStep
		snap := func() map[string]any {
			return snapshotPrepaidBillingDB(t, store, "", "", intentID, account, "", "", unit)
		}
		step := func(action string, fn func()) {
			t.Helper()
			before := snap()
			fn()
			trace = append(trace, goldenBillingTraceStep{Action: action, Before: before, After: snap()})
		}
		admit := func(req string, n int64) MediaHold {
			t.Helper()
			h, err := store.AdmitMediaHold(ctx, MediaHoldAdmission{AccountID: account, RequestID: req, Model: "golden-img", Kind: "image",
				Size: "s", Quality: "q", Units: n, Funding: RoutedFundingPrepaid, Now: allowanceTestNow})
			if err != nil {
				t.Fatalf("AdmitMediaHold(%s): %v", req, err)
			}
			return h
		}
		closeHold := func(h MediaHold, outcome string, delivered int64) {
			t.Helper()
			if _, err := store.CloseMediaHold(ctx, MediaCloseInput{HoldID: h.HoldID, Outcome: outcome, DeliveredUnits: delivered, Now: allowanceTestNow.Add(time.Minute)}); err != nil {
				t.Fatalf("CloseMediaHold(%s): %v", h.RequestID, err)
			}
		}

		step("GrantPromoCredit", func() {
			if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
				_, err := grantPromoCreditsTx(ctx, conn, account, "admin_grant", unit, "golden-media-promo", "{}", allowanceTestNow)
				return err
			}); err != nil {
				t.Fatalf("grantPromoCreditsTx: %v", err)
			}
		})
		before := snap()
		intent, err := store.CreateDepositIntent(ctx, account, "0xpayto", "wallet", "0xsender", 2*unit, 100, allowanceTestNow)
		if err != nil {
			t.Fatalf("CreateDepositIntent: %v", err)
		}
		intentID = intent.ID
		trace = append(trace, goldenBillingTraceStep{Action: "OpenDepositIntent", Before: before, After: snap()})
		step("ClaimDepositIntent", func() {
			if _, err := store.CreditDirectDeposit(ctx, account, intentID, "0xsender", "0xpayto", "0xtxmedia1", 2*unit, 105, allowanceTestNow); err != nil {
				t.Fatalf("CreditDirectDeposit: %v", err)
			}
		})
		var h MediaHold
		step("AdmitMediaSplitHold", func() { h = admit("media-split", 2) })
		step("ChargeMediaSplitHoldPromoOnly", func() { closeHold(h, MediaOutcomeSucceeded, 1) })
		step("AdmitMediaPrepaidHold", func() { h = admit("media-refund", 1) })
		step("RefundMediaHold", func() { closeHold(h, MediaOutcomeFailed, 1) })
		step("AdmitMediaPrepaidHold", func() { h = admit("media-charge", 1) })
		step("ChargeMediaPrepaidHold", func() { closeHold(h, MediaOutcomeSucceeded, 1) })

		verifyBillingGoldenTrace(t, "billing-settlement.spec.json", trace)
	})

	// Trace 2: x402 payment + full routed split charge (both promo and USDC debited; Fleet is USDC-only).
	t.Run("X402Payment_FullSplitCharge", func(t *testing.T) {
		_, store := newRequestAndBillingStores(t)
		payer := "0xgoldenpayer"
		nonce := "golden-nonce-1"
		account := "acct_golden_x402"
		fleetReq := "req_golden_x402_1"
		routedReq := "req_golden_x402_r1"
		var trace []goldenBillingTraceStep

		before := snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, routedReq, unit)
		if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
			_, err := grantPromoCreditsTx(ctx, conn, account, "admin_grant", unit, "golden-promo-2", "{}", allowanceTestNow)
			return err
		}); err != nil {
			t.Fatalf("grantPromoCreditsTx: %v", err)
		}
		after := snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "GrantPromoCredit", Before: before, After: after})

		before = after
		p := PrepaidPayment{Payer: payer, Nonce: nonce, AccountID: account, PayTo: "0xpayto", AmountCredits: 2 * unit, FromBlock: 10, ValidBefore: 20}
		if _, err := store.BeginPrepaidPayment(ctx, p, allowanceTestNow); err != nil {
			t.Fatalf("BeginPrepaidPayment: %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "BeginPrepaidPayment", Before: before, After: after})

		before = after
		if err := store.CreditPrepaidPayment(ctx, payer, nonce, "0xgoldentx", allowanceTestNow); err != nil {
			t.Fatalf("CreditPrepaidPayment: %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "CreditPrepaidPayment", Before: before, After: after})

		before = after
		rHold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID: account, RequestID: routedReq, Model: "deepseek-r1", NormalizedModel: "deepseek-r1",
			Funding: RoutedFundingPrepaid, MaxPromptTokens: 1_000_000, MaxOutputTokens: 1_000_000,
			PromptRatePerMtok: unit, CompletionRateMtok: unit, GlobalMultiplierPPM: 1_000_000, Now: allowanceTestNow,
		})
		if err != nil {
			t.Fatalf("AdmitRoutedHold(split): %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "AdmitRoutedSplitHold", Before: before, After: after})

		// 2*unit gross -> debits 1*unit promo + 1*unit USDC!
		before = after
		if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: rHold.HoldID, PromptTokens: 1_000_000, CompletionTokens: 1_000_000, Now: allowanceTestNow.Add(2 * time.Minute),
		}); err != nil {
			t.Fatalf("CloseRoutedHold: %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "CloseRoutedSplitHold", Before: before, After: after})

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

	// Trace 4: Verified NVIDIA loopback funded prepaid settlement + quarantined unverified loopback.
	t.Run("VerifiedNVIDIALoopback_And_QuarantinedUnverified", func(t *testing.T) {
		t.Run("VerifiedNVIDIALoopback_FundedPrepaidSettlement", func(t *testing.T) {
			reqStore, store := newRequestAndBillingStores(t)
			pub, priv, err := ed25519.GenerateKey(nil)
			if err != nil {
				t.Fatalf("GenerateKey: %v", err)
			}
			account := "acct_golden_nv_ok"
			payer := "0x2222222222222222222222222222222222222201"
			nonce := "golden-nv-nonce-1"
			fleetReq := "req_golden_nv_ok"
			scope := AccountScopeForSettlement(account)
			modelHash := strings.Repeat("c", 64)
			var trace []goldenBillingTraceStep

			before := snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, "", unit)
			p := PrepaidPayment{Payer: payer, Nonce: nonce, AccountID: account, PayTo: "0xpayto", AmountCredits: 2 * unit, FromBlock: 10, ValidBefore: 20}
			if _, err := store.BeginPrepaidPayment(ctx, p, allowanceTestNow); err != nil {
				t.Fatalf("BeginPrepaidPayment: %v", err)
			}
			after := snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, "", unit)
			trace = append(trace, goldenBillingTraceStep{Action: "BeginPrepaidPayment", Before: before, After: after})

			before = after
			if err := store.CreditPrepaidPayment(ctx, payer, nonce, "0xgoldennvtx1", allowanceTestNow); err != nil {
				t.Fatalf("CreditPrepaidPayment: %v", err)
			}
			after = snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, "", unit)
			trace = append(trace, goldenBillingTraceStep{Action: "CreditPrepaidPayment", Before: before, After: after})

			before = after
			dec, err := store.AdmitPrepaid(ctx, account, fleetReq, "model-a", unit, true, allowanceTestNow)
			if err != nil || !dec.Held {
				t.Fatalf("AdmitPrepaid: dec=%+v err=%v", dec, err)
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
			coordReq := "coord_golden_nv_ok"
			input, row := testHotPathInput(t, store)
			row.AccountID = account
			row.RequestID = coordReq
			row.ExternalRequestID = fleetReq
			row.ProviderAssignedID = "assigned-nv-1"
			input.RequestID = coordReq
			input.ProviderID = "provider-nv-1"
			input.ProviderAssignedID = row.ProviderAssignedID
			input.ProviderRuntimeSource = "llamacpp_loopback"
			input.SettlementAccountScopeHash = SettlementAccountScopeHash(scope)
			input.SettlementPolicyMode = RouteSnapshotModeEnforce
			input.SettlementPolicyVersion = RouteSnapshotPolicyVersion

			id := SettlementReceiptIdentity{
				AccountScope: scope,
				RequestID:    coordReq,
				AttemptN:     int64(input.AttemptN),
				ProviderID:   input.ProviderID,
			}
			snap, routeDigest := insertVerifiedNVIDIALoopbackRouteSnapshot(t, store, id, pub, modelHash)
			content := "verified nvidia golden"
			output := SettlementOutput{
				Content:               content,
				OutputPrefixStartByte: 0,
				OutputPrefixEndByte:   int64(len(content)),
				TerminalState:         TerminalStateNormalDone,
			}
			outputHash, _, err := jcs.CanonicalSHA256Hex(output.Value())
			if err != nil {
				t.Fatalf("CanonicalSHA256Hex(output): %v", err)
			}
			termTS := snap.RequestStartTSUnixMS + 50
			promptN := *input.PromptTokens
			compN := *input.CompletionTokens
			header := signTestV04ReceiptHeader(t, priv, map[string]any{
				"account_scope":                 scope,
				"attempt_n":                     snap.AttemptN,
				"catalog_body_digest":           snap.CatalogBodyDigest,
				"catalog_id":                    snap.CatalogID,
				"expected_catalog_model_hash":   modelHash,
				"issued_at_unix_ms":             termTS,
				"model_hash":                    modelHash,
				"model_id":                      snap.ModelID,
				"output_hash":                   outputHash,
				"output_prefix_end_byte":        output.OutputPrefixEndByte,
				"output_prefix_start_byte":      output.OutputPrefixStartByte,
				"prompt_hash":                   snap.PromptHash,
				"provider_id":                   snap.ProviderID,
				"provider_receipt_key_id":       snap.ProviderReceiptKeyID,
				"receipt_version":               "4",
				"request_id":                    snap.RequestID,
				"route_snapshot_digest":         routeDigest,
				"route_snapshot_mode":           snap.RouteSnapshotMode,
				"route_snapshot_policy_version": snap.RouteSnapshotPolicyVersion,
				"signature_key_alg":             "Ed25519",
				"terminal_state":                TerminalStateNormalDone,
				"terminal_state_ts_unix_ms":     termTS,
				"usage": SettlementUsage{
					BillableInputTokens:  promptN,
					BillableOutputTokens: compN,
					DeliveredOutputBytes: int64(len(content)),
					ObservedInputTokens:  promptN,
					ObservedOutputTokens: compN,
				}.Value(),
			})
			input.VerifiedNVIDIALoopback = true
			input.VerifiedNVIDIALoopbackAccountScope = scope
			input.VerifiedNVIDIALoopbackRouteDigest = routeDigest
			input.VerifiedNVIDIALoopbackReceipt = header
			input.VerifiedNVIDIALoopbackReceiptPubkey = pub
			input.SettlementAttemptOutput = &SettlementAttemptOutput{
				AccountScope:          scope,
				RequestID:             coordReq,
				AttemptN:              id.AttemptN,
				ProviderID:            input.ProviderID,
				Output:                output,
				OutputAvailable:       true,
				UsageSource:           UsageSourceCoordinatorObserved,
				TerminalStateTSUnixMS: termTS,
				Usage: SettlementUsage{
					BillableInputTokens:  promptN,
					BillableOutputTokens: compN,
					DeliveredOutputBytes: int64(len(content)),
					ObservedInputTokens:  promptN,
					ObservedOutputTokens: compN,
				},
			}
			if err := store.WriteHotPath(ctx, reqStore, row, input); err != nil {
				t.Fatalf("WriteHotPath: %v", err)
			}
			if _, err := store.MaterializePendingSettlementAttemptOutputs(ctx, 10); err != nil {
				t.Fatalf("MaterializePendingSettlementAttemptOutputs: %v", err)
			}
			if _, err := store.IngestSettlementReceipt(ctx, SettlementReceiptIngestionInput{
				SettlementReceiptIdentity: id,
				Header:                    header,
				ProviderReceiptPubkey:     pub,
				receiptReceivedUnixMS:     termTS + 10,
			}); err != nil {
				t.Fatalf("IngestSettlementReceipt: %v", err)
			}
			after = snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, "", unit)
			trace = append(trace, goldenBillingTraceStep{Action: "SettleVerifiedNVIDIALoopback", Before: before, After: after})

			before = after
			if _, err := store.ChargePrepaidHolds(ctx, allowanceTestNow.Add(2*time.Minute), time.Hour); err != nil {
				t.Fatalf("ChargePrepaidHolds: %v", err)
			}
			after = snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, "", unit)
			trace = append(trace, goldenBillingTraceStep{Action: "ChargeFleetPrepaidHold", Before: before, After: after})

			verifyBillingGoldenTrace(t, "billing-settlement.spec.json", trace)
		})

		t.Run("QuarantineUnverifiedLoopback_ZeroChargesHold", func(t *testing.T) {
			reqStore, store := newRequestAndBillingStores(t)
			account := "acct_golden_nv_quar"
			payer := "0x2222222222222222222222222222222222222202"
			nonce := "golden-nv-nonce-2"
			fleetReq := "req_golden_nv_quar"
			var trace []goldenBillingTraceStep

			before := snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, "", unit)
			p := PrepaidPayment{Payer: payer, Nonce: nonce, AccountID: account, PayTo: "0xpayto", AmountCredits: 2 * unit, FromBlock: 10, ValidBefore: 20}
			if _, err := store.BeginPrepaidPayment(ctx, p, allowanceTestNow); err != nil {
				t.Fatalf("BeginPrepaidPayment: %v", err)
			}
			after := snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, "", unit)
			trace = append(trace, goldenBillingTraceStep{Action: "BeginPrepaidPayment", Before: before, After: after})

			before = after
			if err := store.CreditPrepaidPayment(ctx, payer, nonce, "0xgoldennvtx2", allowanceTestNow); err != nil {
				t.Fatalf("CreditPrepaidPayment: %v", err)
			}
			after = snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, "", unit)
			trace = append(trace, goldenBillingTraceStep{Action: "CreditPrepaidPayment", Before: before, After: after})

			before = after
			dec, err := store.AdmitPrepaid(ctx, account, fleetReq, "model-a", unit, true, allowanceTestNow)
			if err != nil || !dec.Held {
				t.Fatalf("AdmitPrepaid: dec=%+v err=%v", dec, err)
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
			coordQuar := "coord_golden_nv_quar"
			input, row := testHotPathInput(t, store)
			row.AccountID = account
			row.RequestID = coordQuar
			row.ExternalRequestID = fleetReq
			row.ProviderAssignedID = "assigned-nv-unver"
			input.RequestID = coordQuar
			input.ProviderID = "provider-nv-unver"
			input.ProviderAssignedID = row.ProviderAssignedID
			input.ProviderRuntimeSource = "llamacpp_loopback"
			input.SettlementPolicyMode = RouteSnapshotModeEnforce
			if err := store.WriteHotPath(ctx, reqStore, row, input); err != nil {
				t.Fatalf("WriteHotPath(unverified): %v", err)
			}
			after = snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, "", unit)
			trace = append(trace, goldenBillingTraceStep{Action: "QuarantineUnverifiedLoopback", Before: before, After: after})

			before = after
			if _, err := store.ChargePrepaidHolds(ctx, allowanceTestNow.Add(2*time.Minute), time.Hour); err != nil {
				t.Fatalf("ChargePrepaidHolds: %v", err)
			}
			after = snapshotPrepaidBillingDB(t, store, payer, nonce, "", account, fleetReq, "", unit)
			trace = append(trace, goldenBillingTraceStep{Action: "ZeroChargeFleetPrepaidHold", Before: before, After: after})

			verifyBillingGoldenTrace(t, "billing-settlement.spec.json", trace)
		})
	})

	// Trace 6: Watch-only BIP-44 Tron TRC-20 USDT deposit lifecycle:
	// address assignment -> first deposit credit (0 -> 1 unit) -> repeat top-up (1 -> 2 units)
	// -> fleet prepaid hold + charge -> routed prepaid hold + close.
	t.Run("TronDeposit_AddressAssignment_FirstCredit_RepeatTopUp_AndSpend", func(t *testing.T) {
		reqStore, store := newRequestAndBillingStores(t)
		account := "acct_golden_tron"
		fleetReq := "req_golden_tron_fleet_1"
		routedReq := "req_golden_tron_routed_1"
		var trace []goldenBillingTraceStep

		// 1. AssignTronDepositAddress
		before := snapshotPrepaidBillingDB(t, store, "", "", "", account, fleetReq, routedReq, unit)
		addr, err := store.GetOrCreateTronDepositAddress(ctx, account, func(idx uint32) (string, string, error) {
			return "TUEZSdKsoDHQMeZwihtdoBiN46zxhGWYdH", "41c8398e3900b695932631b319c30a0a629880f27c", nil
		}, allowanceTestNow)
		if err != nil {
			t.Fatalf("GetOrCreateTronDepositAddress: %v", err)
		}
		after := snapshotPrepaidBillingDB(t, store, "", "", "", account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "AssignTronDepositAddress", Before: before, After: after})

		// 2. CreditTronDeposit (first deposit: paid_units 0 -> 1, payment_status none -> credited)
		before = after
		tx1 := "1111111111111111111111111111111111111111111111111111111111111111"
		if _, err := store.CreditTronDeposit(ctx, account, "TSender111111111111111111111111111", addr.TronAddress, tx1, unit, 68_000_100, allowanceTestNow.UnixMilli(), allowanceTestNow); err != nil {
			t.Fatalf("CreditTronDeposit(first): %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, "", "", "", account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "CreditTronDeposit", Before: before, After: after})

		// 3. CreditTronDeposit (repeat top-up: paid_units 1 -> 2, payment_status credited -> credited)
		before = after
		tx2 := "2222222222222222222222222222222222222222222222222222222222222222"
		if _, err := store.CreditTronDeposit(ctx, account, "TSender111111111111111111111111111", addr.TronAddress, tx2, unit, 68_000_120, allowanceTestNow.Add(time.Minute).UnixMilli(), allowanceTestNow.Add(time.Minute)); err != nil {
			t.Fatalf("CreditTronDeposit(repeat): %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, "", "", "", account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "CreditTronDeposit", Before: before, After: after})

		// 4. AdmitFleetPrepaidHold (1*unit)
		before = after
		dec, err := store.AdmitPrepaid(ctx, account, fleetReq, "model-a", unit, true, allowanceTestNow.Add(2*time.Minute))
		if err != nil || !dec.Held {
			t.Fatalf("AdmitPrepaid: dec=%+v err=%v", dec, err)
		}
		after = snapshotPrepaidBillingDB(t, store, "", "", "", account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "AdmitFleetPrepaidHold", Before: before, After: after})

		// 5. CloseFleetHold + payable ledger attempt
		before = after
		if err := store.ClosePrepaidHold(ctx, account, fleetReq, allowanceTestNow.Add(2*time.Minute+time.Second)); err != nil {
			t.Fatalf("ClosePrepaidHold: %v", err)
		}
		writeAllowanceAttempt(t, reqStore, store, account, fleetReq, "coord_golden_tron_1", 0, "provider-a")
		after = snapshotPrepaidBillingDB(t, store, "", "", "", account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "CloseFleetHold", Before: before, After: after})

		// 6. ChargeFleetPrepaidHold
		before = after
		if _, err := store.ChargePrepaidHolds(ctx, allowanceTestNow.Add(4*time.Minute), time.Hour); err != nil {
			t.Fatalf("ChargePrepaidHolds: %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, "", "", "", account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "ChargeFleetPrepaidHold", Before: before, After: after})

		// 7. AdmitRoutedPrepaidHold (second 1*unit)
		before = after
		rHold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID: account, RequestID: routedReq, Model: "deepseek-r1", NormalizedModel: "deepseek-r1",
			Funding: RoutedFundingPrepaid, MaxPromptTokens: 1_000_000, MaxOutputTokens: 0,
			PromptRatePerMtok: unit, CompletionRateMtok: unit, GlobalMultiplierPPM: 1_000_000,
			Now: allowanceTestNow.Add(5 * time.Minute),
		})
		if err != nil {
			t.Fatalf("AdmitRoutedHold: %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, "", "", "", account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "AdmitRoutedPrepaidHold", Before: before, After: after})

		// 8. CloseRoutedPrepaidHold
		before = after
		if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: rHold.HoldID, PromptTokens: 1_000_000, CompletionTokens: 0, Now: allowanceTestNow.Add(5*time.Minute + time.Second),
		}); err != nil {
			t.Fatalf("CloseRoutedHold: %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, "", "", "", account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "CloseRoutedPrepaidHold", Before: before, After: after})

		verifyBillingGoldenTrace(t, "billing-settlement.spec.json", trace)
	})

	t.Run("BaseHDDeposit_AddressAssignment_FirstCredit_RepeatTopUp_AndSpend", func(t *testing.T) {
		reqStore, store := newRequestAndBillingStores(t)
		account := "acct_golden_base_hd"
		fleetReq := "req_golden_base_hd_fleet_1"
		routedReq := "req_golden_base_hd_routed_1"
		var trace []goldenBillingTraceStep

		// 1. AssignBaseDepositAddress
		before := snapshotPrepaidBillingDB(t, store, "", "", "", account, fleetReq, routedReq, unit)
		addr, err := store.GetOrCreateBaseDepositAddress(ctx, account, func(idx uint32) (string, string, error) {
			return "0x9858EfFD232B4033E47d90003D41EC34EcaEda94", "0x9858effd232b4033e47d90003d41ec34ecaeda94", nil
		}, 1000, allowanceTestNow)
		if err != nil {
			t.Fatalf("GetOrCreateBaseDepositAddress: %v", err)
		}
		after := snapshotPrepaidBillingDB(t, store, "", "", "", account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "AssignBaseDepositAddress", Before: before, After: after})

		// 2. CreditBaseHDDeposit (first deposit: paid_units 0 -> 1, payment_status none -> credited)
		before = after
		tx1 := "0x1111111111111111111111111111111111111111111111111111111111111111"
		if _, err := store.CreditBaseHDDeposit(ctx, account, "0x8888888888888888888888888888888888888888", addr.DepositAddressLow, tx1, unit, 1005, allowanceTestNow); err != nil {
			t.Fatalf("CreditBaseHDDeposit(first): %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, "", "", "", account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "CreditBaseHDDeposit", Before: before, After: after})

		// 3. CreditBaseHDDeposit (repeat top-up: paid_units 1 -> 2)
		before = after
		tx2 := "0x2222222222222222222222222222222222222222222222222222222222222222"
		if _, err := store.CreditBaseHDDeposit(ctx, account, "0x8888888888888888888888888888888888888888", addr.DepositAddressLow, tx2, unit, 1010, allowanceTestNow.Add(time.Minute)); err != nil {
			t.Fatalf("CreditBaseHDDeposit(repeat): %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, "", "", "", account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "CreditBaseHDDeposit", Before: before, After: after})

		// 4. AdmitFleetPrepaidHold
		before = after
		dec, err := store.AdmitPrepaid(ctx, account, fleetReq, "model-a", unit, true, allowanceTestNow.Add(2*time.Minute))
		if err != nil || !dec.Held {
			t.Fatalf("AdmitPrepaid: dec=%+v err=%v", dec, err)
		}
		after = snapshotPrepaidBillingDB(t, store, "", "", "", account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "AdmitFleetPrepaidHold", Before: before, After: after})

		// 5. CloseFleetHold + payable ledger attempt
		before = after
		if err := store.ClosePrepaidHold(ctx, account, fleetReq, allowanceTestNow.Add(2*time.Minute+time.Second)); err != nil {
			t.Fatalf("ClosePrepaidHold: %v", err)
		}
		writeAllowanceAttempt(t, reqStore, store, account, fleetReq, "coord_golden_base_hd_1", 0, "provider-a")
		after = snapshotPrepaidBillingDB(t, store, "", "", "", account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "CloseFleetHold", Before: before, After: after})

		// 6. ChargeFleetPrepaidHold
		before = after
		if _, err := store.ChargePrepaidHolds(ctx, allowanceTestNow.Add(4*time.Minute), time.Hour); err != nil {
			t.Fatalf("ChargePrepaidHolds: %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, "", "", "", account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "ChargeFleetPrepaidHold", Before: before, After: after})

		// 7. AdmitRoutedPrepaidHold
		before = after
		rHold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID: account, RequestID: routedReq, Model: "deepseek-r1", NormalizedModel: "deepseek-r1",
			Funding: RoutedFundingPrepaid, MaxPromptTokens: 1_000_000, MaxOutputTokens: 0,
			PromptRatePerMtok: unit, CompletionRateMtok: unit, GlobalMultiplierPPM: 1_000_000,
			Now: allowanceTestNow.Add(5 * time.Minute),
		})
		if err != nil {
			t.Fatalf("AdmitRoutedHold: %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, "", "", "", account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "AdmitRoutedPrepaidHold", Before: before, After: after})

		// 8. CloseRoutedPrepaidHold
		before = after
		if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
			HoldID: rHold.HoldID, PromptTokens: 1_000_000, CompletionTokens: 0, Now: allowanceTestNow.Add(5*time.Minute + time.Second),
		}); err != nil {
			t.Fatalf("CloseRoutedHold: %v", err)
		}
		after = snapshotPrepaidBillingDB(t, store, "", "", "", account, fleetReq, routedReq, unit)
		trace = append(trace, goldenBillingTraceStep{Action: "CloseRoutedPrepaidHold", Before: before, After: after})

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

func TestGoldenRoutedPromptCacheDiscountInvariant(t *testing.T) {
	ctx := context.Background()
	_, store := newRequestAndBillingStores(t)
	account := "acct_golden_cache"
	const unit = int64(1000)

	// Credit 1*unit USDC (1,000 credits) so conservative uncached bound (1*unit) fits.
	seedPrepaidAccount(t, store, account, unit)
	rHold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID:                 account,
		RequestID:                 "req_golden_cache_1",
		Model:                     "anthropic/claude-sonnet-5.5",
		NormalizedModel:           "anthropic/claude-sonnet-5.5",
		Funding:                   RoutedFundingPrepaid,
		MaxPromptTokens:           1_000_000,
		MaxOutputTokens:           0,
		PromptRatePerMtok:         unit,
		PromptCacheHitRatePerMtok: unit / 10,
		CompletionRateMtok:        unit * 2,
		GlobalMultiplierPPM:       1_000_000,
		Now:                       allowanceTestNow,
	})
	if err != nil {
		t.Fatalf("AdmitRoutedHold: %v", err)
	}
	if rHold.BoundCredits != unit || rHold.PromptCacheHitRatePerMtok != unit/10 {
		t.Fatalf("unexpected conservative hold: %+v", rHold)
	}

	// Settle with 90% cached prompt tokens -> 190 credits (<= bound 1000).
	charge, err := store.CloseRoutedHold(ctx, RoutedCloseInput{
		HoldID:             rHold.HoldID,
		PromptTokens:       1_000_000,
		CachedPromptTokens: 900_000,
		CompletionTokens:   0,
		SettleReason:       "completed",
		Now:                allowanceTestNow.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("CloseRoutedHold: %v", err)
	}
	if charge.GrossCredits != 190 || charge.GrossCredits > rHold.BoundCredits {
		t.Fatalf("conservation/discount invariant failed: gross=%d bound=%d", charge.GrossCredits, rHold.BoundCredits)
	}
	bal, err := store.PrepaidBalanceFor(ctx, account)
	if err != nil {
		t.Fatalf("PrepaidBalanceFor: %v", err)
	}
	if bal.SpentCredits != 190 || bal.HeldCredits != 0 || bal.Available() != unit-190 {
		t.Fatalf("unexpected balance conservation after cache discount: %+v", bal)
	}
}

// bc is the sponsored worker's RPC broadcast (not DB state); the trace sets it only after a persisted submission.
func snapshotSellerLedgerDB(t *testing.T, st *Store, sAcct string, now time.Time, bc, fenced bool) map[string]any {
	t.Helper()
	ctx := context.Background()
	var b, e, m, i, p, mb, lh, tp int
	var w, ps string
	nf(t, st.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM seller_payout_wallets WHERE seller_account_id=?1),COALESCE((SELECT payout_address FROM seller_payout_wallets WHERE seller_account_id=?1),''),(SELECT COUNT(*) FROM seller_earnings WHERE seller_account_id=?1),(SELECT COUNT(*) FROM seller_earnings WHERE seller_account_id=?1 AND mature_at_utc<=?2),(SELECT COUNT(*) FROM seller_payouts WHERE seller_account_id=?1 AND status IN ('queued','submitted')),(SELECT COUNT(*) FROM seller_payouts WHERE seller_account_id=?1 AND status='paid'),COALESCE((SELECT status FROM seller_payouts WHERE seller_account_id=?1 ORDER BY rowid DESC LIMIT 1),'none'),COALESCE((SELECT min_block_number>0 AND status IN ('queued','submitted','paid') FROM seller_payouts WHERE seller_account_id=?1 ORDER BY rowid DESC LIMIT 1),0)`,
		sAcct, formatSellerLedgerTime(now)).Scan(&b, &w, &e, &m, &i, &p, &ps, &mb))
	sd := false
	if w != "" {
		sd = st.withImmediateTx(ctx, func(c *sql.Conn) error { return ensureSellerPayoutWalletSafeTx(ctx, c, sAcct, w) }) == ErrSellerPayoutSelfDealing
	}
	nf(t, st.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM seller_worker_leases WHERE treasury=? AND holder_token='g')`, testTr).Scan(&lh))
	nf(t, st.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM seller_accounts WHERE seller_account_id=? AND track='partner')`, sAcct).Scan(&tp))
	var fz, vd, vh, cv int
	lv := "new"
	if a, err := st.GetSellerAccount(ctx, sAcct); err == nil && a.Track == SellerTrackPartner {
		lv = "none"
	} else if err == nil {
		lv = a.Level()
	} else {
		t.Fatal(err)
	}
	nf(t, st.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM seller_accounts WHERE seller_account_id=?1 AND frozen_at_utc IS NOT NULL),(SELECT COUNT(*) FROM seller_void_allocations a JOIN seller_earnings e ON e.earning_id=a.earning_id WHERE e.seller_account_id=?1 AND e.mature_at_utc<=?2),(SELECT COUNT(*) FROM seller_void_allocations a JOIN seller_earnings e ON e.earning_id=a.earning_id WHERE e.seller_account_id=?1 AND e.mature_at_utc>?2),(SELECT COUNT(*) FROM seller_credit_conversions WHERE seller_account_id=?1)`, sAcct, formatSellerLedgerTime(now)).Scan(&fz, &vd, &vh, &cv))
	ctl, err := st.GetSellerWorkerControl(ctx, testTr)
	nf(t, err)
	return map[string]any{"wallet_bound": b == 1, "earned_units": e, "matured_units": m, "in_flight_units": i, "paid_units": p, "converted_units": cv, "payout_status": ps, "min_block_bound": mb == 1, "self_dealing": sd, "tx_broadcast": bc,
		"lease_held": lh == 1, "worker_paused": ctl.Paused, "submit_fenced": fenced, "track_partner": tp == 1, "frozen": fz == 1, "voided_units": vd, "voided_held_units": vh, "trust_level": lv}
}

func TestGoldenDBTrace_SellerLedger(t *testing.T) {
	rl, st := newRequestAndBillingStores(t)
	// The operator CLI's store: no migrate, same one-connection pool.
	op, err := OpenSellerOperatorStore(context.Background(), rl.DB())
	if err != nil {
		t.Fatal(err)
	}
	ctx, now, tr, b, s := context.Background(), allowanceTestNow, tA("9"), "b_sl_g", "s_sl_g"
	tm := func(m int) time.Time { return now.Add(time.Duration(m) * time.Minute) }
	fundBC(t, st, tA("b")[:41]+"9", "0xn-g", b, "0xhg", now)
	var trace []goldenBillingTraceStep
	bc, fenced := false, false
	cur := snapshotSellerLedgerDB(t, st, s, now, bc, fenced)
	step := func(act string, err error) {
		t.Helper()
		nf(t, err)
		switch act {
		case "QueueSellerPayout":
			bc, fenced = false, false
		case "ReleaseDroppedSubmittedPayout":
			bc = false
		case "BroadcastSellerPayoutTx":
			bc = true
		case "SubmitSellerPayout": // fenced iff the DB showed lease held and unpaused when it persisted
			fenced = cur["lease_held"] == true && cur["worker_paused"] == false
		}
		after := snapshotSellerLedgerDB(t, st, s, now, bc, fenced)
		trace = append(trace, goldenBillingTraceStep{Action: act, Before: cur, After: after})
		cur = after
	}
	_, err = st.SetSellerTrack(ctx, SellerTrackChange{SellerAccountID: s, Track: SellerTrackPartner, Reason: "partner agreement"}, now)
	step("SetSellerTrackPartner", err)
	for _, r := range [][2]string{{"rq_g1", "of_g1"}, {"rq_g2", "of_g2"}} {
		settleSH(t, st, b, r[0], r[1], s, tA("2"), 9_500_000, now)
		step("AccrueSellerEarning", nil)
	}
	_, err = st.BindSellerPayoutWallet(ctx, s, testBW, now)
	step("BindSellerWallet", err)
	qPay := func(ts time.Time, blk uint64) SellerPayout {
		p := mp0(t, st, s, 6_000_000, blk, "", nil, ts)
		step("QueueSellerPayout", nil)
		return p
	}
	sub := func(p SellerPayout, h string, n int64, ts time.Time) {
		_, err := st.MarkSellerPayoutSubmittedLeased(ctx, p.PayoutID, h, n, ts, "g")
		step("SubmitSellerPayout", err)
	}
	_, err = st.AcquireSellerWorkerLease(ctx, SellerWorkerLease{Treasury: tr, Token: "g", Host: "h", PID: 1}, time.Hour, now)
	step("AcquireSellerWorkerLease", err)
	_, err = st.SetSellerWorkerPaused(ctx, tr, true, "ops", "drill", now)
	step("PauseSellerWorker", err)
	_, err = st.SetSellerWorkerPaused(ctx, tr, false, "ops", "drill", now)
	step("ResumeSellerWorker", err)
	refused := func(p SellerPayout, tok string, want error) { // a refused submit changes no modeled state
		_, err := st.MarkSellerPayoutSubmittedLeased(ctx, p.PayoutID, tX("f"), 9, now, tok)
		we(t, err, want)
		if got := snapshotSellerLedgerDB(t, st, s, now, bc, fenced); got["payout_status"] != "queued" {
			t.Fatalf("refused submit persisted: %v", got)
		}
	}
	q1 := qPay(now, 100)
	refused(q1, "other-colour", ErrSellerWorkerLeaseLost)
	_, err = st.SetSellerWorkerPaused(ctx, tr, true, "ops", "drill", now)
	step("PauseSellerWorker", err)
	refused(q1, "g", ErrSellerWorkerPaused)
	_, err = st.SetSellerWorkerPaused(ctx, tr, false, "ops", "drill", now)
	step("ResumeSellerWorker", err)
	_, err = st.FailSellerPayoutAndRelease(ctx, q1.PayoutID, "pre", tm(1))
	step("FailQueuedPayout", err)
	q2 := qPay(tm(2), 101)
	sub(q2, tX("b"), 1, tm(3))
	step("BroadcastSellerPayoutTx", nil)
	_, err = op.OperatorReleaseDroppedSubmittedPayout(ctx, q2.PayoutID, tr, "", "rev", tm(4), &stubSTV{invalidated: true})
	step("ReleaseDroppedSubmittedPayout", err)
	q3, h3 := qPay(tm(5), 102), tX("a")
	sub(q3, h3, 2, tm(6))
	step("BroadcastSellerPayoutTx", nil)
	_, err = st.MarkSellerPayoutPaid(ctx, q3.PayoutID, tr, h3, tm(7), &stubSTV{verified: true})
	step("ConfirmSellerPayoutPaid", err)
	q4, h4 := qPay(tm(8), 103), tX("c")
	sub(q4, h4, 3, tm(9))
	step("DetectSelfDealing", st.SyncAccountWallet(ctx, b, "evm", testBW, tm(9)))
	_, err = op.OperatorReconcileSettledSelfDealingPaid(ctx, q4.PayoutID, tr, h4, "ops-42", tm(10), &stubSTV{verified: true})
	step("OperatorReconcileSettledSelfDealingPaid", err)
	_, err = st.SetSellerTrack(ctx, SellerTrackChange{SellerAccountID: s, Track: SellerTrackOpen, Reason: "agreement ended"}, tm(12))
	step("SetSellerTrackOpen", err)
	verifyBillingGoldenTrace(t, "seller-ledger.spec.json", trace)
}

func TestGoldenDBTrace_SellerLedgerHeld(t *testing.T) {
	_, st := newRequestAndBillingStores(t)
	ctx, now := context.Background(), allowanceTestNow
	var err error
	// An open seller (no row, default policy: 72 h for level new): accrual
	// leaves the earning held, a withdraw is refused, and it matures only
	// once the hold has passed.
	s2, b2 := "s_sl_open", "b_sl_open"
	fundBC(t, st, tA("b")[:41]+"8", "0xn-g2", b2, "0xhg2", now)
	clock := now
	cur2 := snapshotSellerLedgerDB(t, st, s2, clock, false, false)
	var held []goldenBillingTraceStep
	step2 := func(act string) {
		after := snapshotSellerLedgerDB(t, st, s2, clock, false, false)
		held = append(held, goldenBillingTraceStep{Action: act, Before: cur2, After: after})
		cur2 = after
	}
	settleSH(t, st, b2, "rq_h1", "of_h1", s2, tA("3"), 9_500_000, now)
	step2("AccrueHeldSellerEarning")
	_, err = st.BindSellerPayoutWallet(ctx, s2, tA("4"), now)
	step2("BindSellerWallet")
	_, err = st.RequestSellerPayout(ctx, SellerPayoutRequest{SellerAccountID: s2, TreasuryAddress: testTr, AmountCredits: 1_000_000, Verifier: &stubSTV{block: 1}, Now: now.Add(71 * time.Hour)})
	we(t, err, ErrSellerPayoutMinimumNotMet)
	clock = now.Add(72 * time.Hour)
	step2("MatureHeldEarning")
	// Freeze fails the queued payout in its own transaction; a void then
	// takes the available earning and a refreeze has nothing queued.
	_, err = st.SeedSellerPartnerTracks(ctx, nil, true, clock)
	nf(t, err)
	_ = mp0(t, st, s2, 6_000_000, 100, "", nil, clock)
	step2("QueueSellerPayout")
	_, err = st.FreezeSeller(ctx, SellerFreeze{SellerAccountID: s2, CaseID: "k1", Reason: "stolen key", Actor: SellerActorGateway}, false, clock)
	nf(t, err)
	step2("FreezeOpenSellerFailsQueuedPayout")
	_, err = st.UnfreezeSeller(ctx, SellerUnfreeze{SellerAccountID: s2, CaseID: "k1"}, clock)
	nf(t, err)
	step2("UnfreezeSeller")
	_, err = st.VoidSellerEarnings(ctx, SellerVoidRequest{SellerAccountID: s2, CaseID: "k2", Reason: "fraud"}, clock)
	nf(t, err)
	step2("VoidSellerEarnings")
	_, err = st.FreezeSeller(ctx, SellerFreeze{SellerAccountID: s2, CaseID: "k3", Reason: "review", Actor: SellerActorOperator}, true, clock)
	nf(t, err)
	step2("FreezeOpenSeller")
	// A void of a held earning stays on that earning when it matures.
	settleSH(t, st, b2, "rq_h2", "of_h1", s2, tA("3"), 2_000_000, clock)
	step2("AccrueHeldSellerEarning")
	_, err = st.VoidSellerEarnings(ctx, SellerVoidRequest{SellerAccountID: s2, CaseID: "k4", Reason: "fraud"}, clock)
	nf(t, err)
	step2("VoidHeldSellerEarning")
	clock = clock.Add(73 * time.Hour)
	step2("MatureVoidedHeldEarning")
	// Moving up: after an unfreeze, 7 clean days with a non-voided earning
	// move the open seller to established.
	_, err = st.UnfreezeSeller(ctx, SellerUnfreeze{SellerAccountID: s2, CaseID: "k3"}, clock)
	nf(t, err)
	step2("UnfreezeSeller")
	settleSH(t, st, b2, "rq_h3", "of_h1", s2, tA("3"), 1_000_000, clock)
	step2("AccrueHeldSellerEarning")
	accruedAt := clock
	clock = clock.Add(73 * time.Hour)
	step2("MatureHeldEarning")
	clock = accruedAt.Add(7 * 24 * time.Hour)
	run, err := st.PromoteSellerLevels(ctx, clock)
	nf(t, err)
	if len(run.Promoted) != 1 {
		t.Fatalf("promotion: %+v", run)
	}
	step2("PromoteSellerNewToEstablished")
	verifyBillingGoldenTrace(t, "seller-ledger.spec.json", held)
}

// snapshotUnlimitedPlanDB maps one account's Unlimited Plan rows onto the
// golden/specs/unlimited-plan.spec.json variables, with one unit equal to the
// plan price. routed_hold follows the account's latest routed hold.
func snapshotUnlimitedPlanDB(t *testing.T, store *Store, account string, now time.Time) map[string]any {
	t.Helper()
	ctx := context.Background()
	bal, err := store.PrepaidBalanceFor(ctx, account)
	if err != nil {
		t.Fatalf("PrepaidBalanceFor: %v", err)
	}
	var feeRows, feeCredits, stripeFeeRows, stripeLiveRows int64
	nf(t, store.db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(price_credits),0) FROM plan_fee_charges WHERE account_id=? AND funding='balance'`, account).Scan(&feeRows, &feeCredits))
	var revokedRows, restoredCredits, liveRows int64
	nf(t, store.db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(r.restore_credits),0) FROM plan_fee_revocations r JOIN plan_fee_charges c ON c.id=r.charge_id WHERE r.account_id=? AND c.funding='balance'`, account).Scan(&revokedRows, &restoredCredits))
	nf(t, store.db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(period_end_ms>? AND NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id=plan_fee_charges.id)),0) FROM plan_fee_charges WHERE account_id=? AND funding=?`, now.UnixMilli(), account, UnlimitedFundingStripe).Scan(&stripeFeeRows, &stripeLiveRows))
	nf(t, store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM plan_fee_charges c WHERE c.account_id=? AND c.funding='balance' AND c.period_end_ms>? AND NOT EXISTS (SELECT 1 FROM plan_fee_revocations r WHERE r.charge_id=c.id)`, account, now.UnixMilli()).Scan(&liveRows))
	restoredUnits := restoredCredits / UnlimitedPriceCredits
	spentUnits := feeRows - restoredUnits
	if bal.SpentCredits-(feeCredits-restoredCredits) > 0 {
		spentUnits++
	}
	period := "none"
	if feeRows > 0 || stripeFeeRows > 0 {
		st, err := store.GetUnlimitedStatus(ctx, account, now)
		if err != nil {
			t.Fatalf("GetUnlimitedStatus: %v", err)
		}
		switch {
		case !st.Active:
			period = "expired"
		case st.SlowLane:
			period = "slow_lane"
		case st.FairUseExceeded:
			period = "fair_use_exhausted"
		default:
			period = "active"
		}
	}
	routedHold, usdcHeld := "none", 0
	var status string
	var unlimitedApplied, freeApplied, offline, paygOverflow int
	var bound int64
	err = store.db.QueryRowContext(ctx, `SELECT status, unlimited_applied, free_access_applied, offline, payg_overflow, bound_credits FROM routed_holds WHERE account_id = ? ORDER BY rowid DESC LIMIT 1`, account).Scan(&status, &unlimitedApplied, &freeApplied, &offline, &paygOverflow, &bound)
	switch {
	case err == sql.ErrNoRows:
	case err != nil:
		t.Fatalf("query routed_holds: %v", err)
	case status == "active" && unlimitedApplied == 1 && offline == 1:
		routedHold = "unlimited_offline"
	case status == "active" && unlimitedApplied == 1:
		routedHold = "unlimited_active"
	case status == "active" && freeApplied == 1 && offline == 1:
		routedHold = "free_offline"
	case status == "active" && freeApplied == 1:
		routedHold = "free_active"
	case status == "active" && paygOverflow == 1:
		routedHold = "overflow_active"
	case status == "active":
		routedHold = "paid_active"
	default:
		routedHold = "charged"
	}
	var sellerRows int
	if err := store.db.QueryRowContext(ctx, `
SELECT COUNT(*) FROM seller_earnings se JOIN routed_billing_charges c ON c.charge_id = se.charge_id
 WHERE c.account_id = ? AND se.amount_credits > 0`, account).Scan(&sellerRows); err != nil {
		t.Fatalf("query seller_earnings: %v", err)
	}
	if status == "active" && bound > 0 {
		usdcHeld = 1
	}
	sellerEarned := 0
	if sellerRows > 0 {
		sellerEarned = 1
	}
	freeUsed, err := freeAccessCountTx(ctx, store.db, freeAccessDay(now), account)
	if err != nil {
		t.Fatalf("free access usage: %v", err)
	}
	out := map[string]any{
		"free_used":           int(freeUsed),
		"crypto_paid_units":   int(bal.PaidCredits / UnlimitedPriceCredits),
		"fee_units":           int(feeRows),
		"spent_units":         int(spentUnits),
		"period":              period,
		"routed_hold":         routedHold,
		"routed_usdc_held":    usdcHeld,
		"seller_earned_units": sellerEarned,
		"live_fee_units":      int(liveRows),
		"revoked_units":       int(revokedRows),
		"restored_units":      int(restoredUnits),
	}
	out["stripe_fee_units"], out["stripe_live_fee_units"] = int(stripeFeeRows), int(stripeLiveRows)
	busy, err := store.UnlimitedBusySettingsFor(ctx, account)
	if err != nil {
		t.Fatalf("UnlimitedBusySettingsFor: %v", err)
	}
	optIn := "off"
	if busy.BusyBehavior == UnlimitedBusyPaygOverflow {
		optIn = "slots"
		if busy.SlowLaneOverflow {
			optIn = "slots_and_slow_lane"
		}
	}
	out["overflow_opt_in"] = optIn
	return out
}

// TestGoldenDBTrace_UnlimitedPlan records real SQLite Unlimited Plan writes
// (crypto deposits, fee, zero-bound admit and close, a seller-served
// Unlimited close, fair-use exhaustion, normal billing and a seller-served
// paid close, then expiry) against golden/specs/unlimited-plan.spec.json.
func TestGoldenDBTrace_UnlimitedPlan(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	cfg.FairUseUnitsPerPeriod = 35_035
	store.SetUnlimitedPlanConfig(cfg)
	account, seller := "acct_golden_unl", "acct_golden_unl_seller"
	now := allowanceTestNow
	var trace []goldenBillingTraceStep
	cur := snapshotUnlimitedPlanDB(t, store, account, now)
	step := func(act string, at time.Time, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", act, err)
		}
		after := snapshotUnlimitedPlanDB(t, store, account, at)
		trace = append(trace, goldenBillingTraceStep{Action: act, Before: cur, After: after})
		cur = after
	}
	admit := func(req string, maxPrompt, maxOutput int64, at time.Time) RoutedHold {
		t.Helper()
		h, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID: account, RequestID: req, Model: UnlimitedModel, NormalizedModel: UnlimitedModel,
			Funding: RoutedFundingAuto, MaxPromptTokens: maxPrompt, MaxOutputTokens: maxOutput,
			PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: at,
		})
		if err != nil {
			t.Fatalf("admit %s: %v", req, err)
		}
		return h
	}
	closeHold := func(h RoutedHold, prompt, completion int64, sellerServed bool, at time.Time) RoutedCharge {
		t.Helper()
		in := RoutedCloseInput{HoldID: h.HoldID, PromptTokens: prompt, CompletionTokens: completion, SettleReason: "completed", Now: at}
		if sellerServed {
			in.SupplierOfferID, in.SellerAccountID, in.SellerPayoutAddress, in.SellerEarnedCredits = "off_"+h.RequestID, seller, tA("7"), 1_000_000
		}
		c, err := store.CloseRoutedHold(ctx, in)
		if err != nil {
			t.Fatalf("close %s: %v", h.RequestID, err)
		}
		return c
	}

	seedAdditionalPrepaidDeposit(t, store, account, "unl-n1", UnlimitedPriceCredits, now)
	step("CreditCryptoDeposit", now, nil)
	seedAdditionalPrepaidDeposit(t, store, account, "unl-n2", UnlimitedPriceCredits, now)
	step("CreditCryptoDeposit", now, nil)
	_, err := store.SubscribeUnlimited(ctx, account, "golden-unl-1", now)
	step("SubscribeUnlimited", now, err)

	t1 := now.Add(time.Minute)
	h1 := admit("req_golden_unl_1", 1_000, 1_000, t1)
	if !h1.UnlimitedApplied || h1.BoundCredits != 0 {
		t.Fatalf("expected zero-bound unlimited hold, got %+v", h1)
	}
	step("AdmitRoutedUnlimitedHold", t1, nil)
	if c := closeHold(h1, 100, 10, true, t1); c.GrossCredits != 0 || c.SellerEarnedCredits != 0 {
		t.Fatalf("seller-served unlimited close must charge and pay nothing: %+v", c)
	}
	step("CloseRoutedUnlimitedHoldSellerServed", t1, nil)

	t2 := now.Add(2 * time.Minute)
	h2 := admit("req_golden_unl_2", 100_000, 10_000, t2)
	step("AdmitRoutedUnlimitedHold", t2, nil)
	closeHold(h2, 100_000, 10_000, false, t2)
	step("CloseRoutedUnlimitedHoldExhaustingFairUse", t2, nil)

	t3 := now.Add(3 * time.Minute)
	h3 := admit("req_golden_unl_3", 200_000, 50_000, t3)
	if h3.UnlimitedApplied || h3.BoundCredits <= 0 {
		t.Fatalf("after fair use the covered model must bill normally, got %+v", h3)
	}
	step("AdmitRoutedPaidHold", t3, nil)
	if c := closeHold(h3, 1_000, 1_000, true, t3); c.GrossCredits <= 0 || c.SellerEarnedCredits <= 0 {
		t.Fatalf("paid seller-served close must charge and pay the seller: %+v", c)
	}
	step("CloseRoutedPaidHoldSellerServed", t3, nil)

	step("ExpireUnlimitedPeriod", now.Add(PlanDuration+time.Hour), nil)
	verifyBillingGoldenTrace(t, "unlimited-plan.spec.json", trace)
}

// TestGoldenDBTrace_UnlimitedPlanPaygOverflow records real SQLite writes of a
// PAYG overflow (SPEC-005 Appendix I.17) against
// golden/specs/unlimited-plan.spec.json: the account opts in, a covered
// request arriving while the gateway's Unlimited slots are full is admitted
// as an ordinary funded prepaid hold and closed once at its usage.
func TestGoldenDBTrace_UnlimitedPlanPaygOverflow(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	store.SetUnlimitedPlanConfig(cfg)
	account := "acct_golden_unl_ovf"
	now := allowanceTestNow
	var trace []goldenBillingTraceStep
	cur := snapshotUnlimitedPlanDB(t, store, account, now)
	step := func(act string, at time.Time, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", act, err)
		}
		after := snapshotUnlimitedPlanDB(t, store, account, at)
		trace = append(trace, goldenBillingTraceStep{Action: act, Before: cur, After: after})
		cur = after
	}
	seedAdditionalPrepaidDeposit(t, store, account, "unl-ovf-n1", UnlimitedPriceCredits, now)
	step("CreditCryptoDeposit", now, nil)
	seedAdditionalPrepaidDeposit(t, store, account, "unl-ovf-n2", UnlimitedPriceCredits, now)
	step("CreditCryptoDeposit", now, nil)
	_, err := store.SubscribeUnlimited(ctx, account, "golden-unl-ovf-1", now)
	step("SubscribeUnlimited", now, err)
	_, err = store.SetUnlimitedBusySettings(ctx, account, UnlimitedBusyPaygOverflow, false, now)
	step("SetBusyBehaviorPaygOverflow", now, err)

	t1 := now.Add(time.Minute)
	h, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: account, RequestID: "req_golden_unl_ovf_1", Model: UnlimitedModel, NormalizedModel: UnlimitedModel,
		Funding: RoutedFundingAuto, MaxPromptTokens: 1_000, MaxOutputTokens: 1_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000,
		UnlimitedOverflow: true, UnlimitedSlotsFull: true, Now: t1,
	})
	if err == nil && (h.UnlimitedApplied || h.BoundCredits <= 0 || h.BillingMode != RoutedBillingModePaygOverflow) {
		t.Fatalf("expected a funded PAYG overflow hold, got %+v", h)
	}
	step("AdmitRoutedPaygOverflowHold", t1, err)
	c, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h.HoldID, PromptTokens: 100, CompletionTokens: 10, SettleReason: "completed", Now: t1})
	if err == nil && c.GrossCredits <= 0 {
		t.Fatalf("overflow close must charge: %+v", c)
	}
	step("CloseRoutedPaygOverflowHold", t1, err)
	_, err = store.SetUnlimitedBusySettings(ctx, account, UnlimitedBusyWait, false, t1)
	step("SetBusyBehaviorNoOverflow", t1, err)
	verifyBillingGoldenTrace(t, "unlimited-plan.spec.json", trace)
}

// TestGoldenDBTrace_UnlimitedPlanOffline records real SQLite writes of the
// zero-bound offline classes (SPEC-005 §2.1d item 6) against
// golden/specs/unlimited-plan.spec.json: an Unlimited request served during
// a coordinator outage is late-admitted and closed free, a free access
// request served offline is late-admitted within the daily limit (scaled to
// 1) and a second one past it is refused, the day rolls over, and an online
// free request closed without tokens gives its request back.
func TestGoldenDBTrace_UnlimitedPlanOffline(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	store.SetUnlimitedPlanConfig(cfg)
	store.SetRoutedLateAdmitEnabled(true)
	enableFreeAccessForTest(store, 1, 100)
	account := "acct_golden_unl_offline"
	now := allowanceTestNow
	var trace []goldenBillingTraceStep
	cur := snapshotUnlimitedPlanDB(t, store, account, now)
	step := func(act string, at time.Time, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", act, err)
		}
		after := snapshotUnlimitedPlanDB(t, store, account, at)
		trace = append(trace, goldenBillingTraceStep{Action: act, Before: cur, After: after})
		cur = after
	}
	closeAt := func(holdID string, prompt, completion int64, at time.Time) error {
		_, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: holdID, PromptTokens: prompt, CompletionTokens: completion, SettleReason: "completed", Now: at})
		return err
	}
	freeLate := func(req, holdID string, at, served time.Time) RoutedLateAdmission {
		in := RoutedLateAdmission{RoutedHoldAdmission: freeAdmission(account, req, at), OfflineAdmittedAt: served, CapCredits: 1_000_000, OfflineClass: RoutedOfflineClassFreeAccess}
		in.HoldID = holdID
		return in
	}

	seedAdditionalPrepaidDeposit(t, store, account, "unl-off-n1", UnlimitedPriceCredits, now)
	step("CreditCryptoDeposit", now, nil)
	_, err := store.SubscribeUnlimited(ctx, account, "golden-unl-off-1", now)
	step("SubscribeUnlimited", now, err)

	t1 := now.Add(5 * time.Minute)
	in := unlimitedLateAdmission(account, "req_golden_unl_off_1", lateHoldID(31), t1, now.Add(time.Minute))
	in.Model, in.NormalizedModel = UnlimitedModel, UnlimitedModel
	h, err := store.LateAdmitRoutedHold(ctx, in)
	if err == nil && (!h.UnlimitedApplied || !h.Offline || h.BoundCredits != 0) {
		t.Fatalf("expected a zero-bound offline Unlimited hold, got %+v", h)
	}
	step("LateAdmitRoutedUnlimitedOfflineHold", t1, err)
	step("CloseRoutedUnlimitedOfflineHold", t1, closeAt(h.HoldID, 100, 10, t1))

	t2 := now.Add(10 * time.Minute)
	fh, err := store.LateAdmitRoutedHold(ctx, freeLate("req_golden_free_off_1", lateHoldID(32), t2, now.Add(6*time.Minute)))
	if err == nil && (!fh.FreeAccessApplied || !fh.Offline || fh.BoundCredits != 0) {
		t.Fatalf("expected a zero-bound offline free hold, got %+v", fh)
	}
	step("LateAdmitRoutedFreeAccessOfflineHold", t2, err)
	step("CloseRoutedFreeAccessHold", t2, closeAt(fh.HoldID, 100, 10, t2))
	if _, err := store.LateAdmitRoutedHold(ctx, freeLate("req_golden_free_off_2", lateHoldID(33), t2, now.Add(7*time.Minute))); !errors.Is(err, ErrRoutedLateAdmitNotEligible) {
		t.Fatalf("a free request past the daily limit must not be recorded: %v", err)
	}

	t3 := now.Add(24 * time.Hour)
	step("RollFreeAccessDay", t3, nil)
	oh, err := admitFree(t, store, account, "req_golden_free_on_1", t3)
	step("AdmitRoutedFreeAccessHold", t3, err)
	step("ZeroCloseRoutedFreeAccessHold", t3, closeAt(oh.HoldID, 0, 0, t3))
	verifyBillingGoldenTrace(t, "unlimited-plan.spec.json", trace)
}

// TestGoldenDBTrace_UnlimitedPlanRevocation records real SQLite revocation
// writes (#144) against golden/specs/unlimited-plan.spec.json: subscribe,
// admit under the plan, revoke with the fee restored to PAYG while the hold
// is in flight, close that hold at zero cost, subscribe again from the
// restored balance, then revoke with nothing restored.
func TestGoldenDBTrace_UnlimitedPlanRevocation(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.SalesEnabled = true
	cfg.RevocationEnabled = true
	store.SetUnlimitedPlanConfig(cfg)
	account := "acct_golden_unl_rv"
	now := allowanceTestNow
	var trace []goldenBillingTraceStep
	cur := snapshotUnlimitedPlanDB(t, store, account, now)
	step := func(act string, at time.Time, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", act, err)
		}
		after := snapshotUnlimitedPlanDB(t, store, account, at)
		trace = append(trace, goldenBillingTraceStep{Action: act, Before: cur, After: after})
		cur = after
	}

	seedAdditionalPrepaidDeposit(t, store, account, "unl-rv-n1", UnlimitedPriceCredits, now)
	step("CreditCryptoDeposit", now, nil)
	seedAdditionalPrepaidDeposit(t, store, account, "unl-rv-n2", UnlimitedPriceCredits, now)
	step("CreditCryptoDeposit", now, nil)
	_, err := store.SubscribeUnlimited(ctx, account, "golden-unl-rv-1", now)
	step("SubscribeUnlimited", now, err)

	t1 := now.Add(time.Minute)
	h, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: account, RequestID: "req_golden_unl_rv_1", Model: UnlimitedModel, NormalizedModel: UnlimitedModel,
		Funding: RoutedFundingAuto, MaxPromptTokens: 1_000, MaxOutputTokens: 1_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: t1,
	})
	if err == nil && (!h.UnlimitedApplied || h.BoundCredits != 0) {
		t.Fatalf("expected zero-bound unlimited hold, got %+v", h)
	}
	step("AdmitRoutedUnlimitedHold", t1, err)

	t2 := now.Add(2 * time.Minute)
	_, err = store.RevokeUnlimited(ctx, RevokeUnlimitedInput{
		AccountID: account, Reason: UnlimitedRevokeReasonOperatorConvertPAYG, RestoreCredits: true, IdempotencyKey: "golden-rv-1",
	}, t2)
	step("RevokeUnlimitedRestoreFee", t2, err)

	t3 := now.Add(3 * time.Minute)
	c, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h.HoldID, PromptTokens: 100, CompletionTokens: 10, SettleReason: "completed", Now: t3})
	if err == nil && c.GrossCredits != 0 {
		t.Fatalf("in-flight unlimited hold must close at zero cost after revoke: %+v", c)
	}
	step("CloseRoutedUnlimitedHold", t3, err)

	t4 := now.Add(4 * time.Minute)
	_, err = store.SubscribeUnlimited(ctx, account, "golden-unl-rv-2", t4)
	step("SubscribeUnlimited", t4, err)

	t5 := now.Add(5 * time.Minute)
	_, err = store.RevokeUnlimited(ctx, RevokeUnlimitedInput{
		AccountID: account, Reason: UnlimitedRevokeReasonOperatorRefund, IdempotencyKey: "golden-rv-2",
	}, t5)
	step("RevokeUnlimited", t5, err)
	verifyBillingGoldenTrace(t, "unlimited-plan.spec.json", trace)
}

func TestGoldenDBTrace_UnlimitedPlanStripe(t *testing.T) {
	_, s := newRequestAndBillingStores(t)
	ctx, cfg, acct, now := context.Background(), config.DefaultUnlimitedPlanConfig(), "a_gs", allowanceTestNow
	cfg.SalesEnabled, cfg.RevocationEnabled = true, true
	s.SetUnlimitedPlanConfig(cfg)
	cur, tr := snapshotUnlimitedPlanDB(t, s, acct, now), []goldenBillingTraceStep{}
	step := func(act string, at time.Time, err error) {
		nf(t, err)
		nxt := snapshotUnlimitedPlanDB(t, s, acct, at)
		tr, cur = append(tr, goldenBillingTraceStep{Action: act, Before: cur, After: nxt}), nxt
	}
	t1 := now.Add(time.Minute)
	_, err := s.MintUnlimitedSubscriptionInvoice(ctx, UnlimitedInvoiceInput{InvoiceID: "ig1", SubscriptionID: "sg1", AccountID: acct, CustomerID: "cg1", PaymentIntentID: "pg1", AmountCents: UnlimitedMonthlyCentsPerSeat, Agents: 1, SubStatus: "active", CheckoutMode: "monthly", PeriodStartMs: t1.UnixMilli(), PeriodEndMs: t1.Add(30 * 24 * time.Hour).UnixMilli()}, t1)
	step("MintStripeUnlimitedFee", t1, err)
	h, err := admitUnlimitedTest(t, s, acct, "rg1", UnlimitedModel, t1.Add(time.Minute))
	step("AdmitRoutedUnlimitedHold", t1.Add(time.Minute), err)
	_, err = s.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h.HoldID, PromptTokens: 100, CompletionTokens: 10, SettleReason: "completed", Now: t1.Add(2 * time.Minute)})
	step("CloseRoutedUnlimitedHold", t1.Add(2*time.Minute), err)
	_, err = s.RevokeUnlimitedSubscriptionPayment(ctx, "eg1", "charge.refunded", "pg1", UnlimitedRevokeReasonStripeRefund, t1.Add(3*time.Minute))
	step("RevokeStripeUnlimitedFee", t1.Add(3*time.Minute), err)
	verifyBillingGoldenTrace(t, "unlimited-plan.spec.json", tr)
}

// TestGoldenDBTrace_SellerLedgerLevels walks an open seller through the
// moving-up job to trusted (whose accrual is not held), then a partner freeze.
func TestGoldenDBTrace_SellerLedgerLevels(t *testing.T) {
	_, st := newRequestAndBillingStores(t)
	ctx, now := context.Background(), allowanceTestNow
	cfg := config.DefaultSellerLedgerConfig()
	cfg.Promotion.TrustedMinMaturedCredits = 5_000_000
	_, err := st.SetSellerLedgerConfig(ctx, cfg)
	nf(t, err)
	_, err = st.SeedSellerPartnerTracks(ctx, nil, true, now)
	nf(t, err)
	s, b := "s_sl_levels", "b_sl_levels"
	fundBC(t, st, tA("b")[:41]+"9", "0xn-lv", b, "0xhlv", now)
	clock := now
	cur := snapshotSellerLedgerDB(t, st, s, clock, false, false)
	var trace []goldenBillingTraceStep
	step := func(act string) {
		after := snapshotSellerLedgerDB(t, st, s, clock, false, false)
		trace = append(trace, goldenBillingTraceStep{Action: act, Before: cur, After: after})
		cur = after
	}
	mustPromote := func(at time.Time) {
		t.Helper()
		run, err := st.PromoteSellerLevels(ctx, at)
		nf(t, err)
		if len(run.Promoted) != 1 {
			t.Fatalf("promotion at %s: %+v", at, run)
		}
	}
	settleSH(t, st, b, "rq_lv1", "of_lv", s, tA("5"), 9_500_000, clock)
	step("AccrueHeldSellerEarning")
	clock = now.Add(73 * time.Hour)
	step("MatureHeldEarning")
	clock = now.Add(7 * 24 * time.Hour)
	mustPromote(clock)
	step("PromoteSellerNewToEstablished")
	clock = clock.Add(14 * 24 * time.Hour)
	mustPromote(clock)
	step("PromoteSellerEstablishedToTrusted")
	settleSH(t, st, b, "rq_lv2", "of_lv", s, tA("5"), 1_000_000, clock)
	step("AccrueSellerEarning")
	_, err = st.SetSellerTrack(ctx, SellerTrackChange{SellerAccountID: s, Track: SellerTrackPartner, Reason: "agreement"}, clock)
	nf(t, err)
	step("SetSellerTrackPartner")
	_, err = st.FreezeSeller(ctx, SellerFreeze{SellerAccountID: s, CaseID: "lv1", Reason: "review", Actor: SellerActorOperator}, true, clock)
	nf(t, err)
	step("FreezeSeller")
	_, err = st.UnfreezeSeller(ctx, SellerUnfreeze{SellerAccountID: s, CaseID: "lv1"}, clock)
	nf(t, err)
	step("UnfreezeSeller")
	verifyBillingGoldenTrace(t, "seller-ledger.spec.json", trace)
}
