package billing

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// SPEC-005 §2.1d item 6: routed offline admission (admit snapshot, late
// admit, overdraft on close).

var lateAdmitNow = time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

const lateTestHoldA = "rh_0123456789abcdef0123456789abcdef"
const lateTestHoldB = "rh_fedcba9876543210fedcba9876543210"

// lateAdmission prices 1 credit per prompt/completion token (rate
// 1_000_000 per Mtok), so a bound of N tokens is N credits.
func lateAdmission(acct, req, holdID string, promptTokens, offlineBound int64) RoutedLateAdmission {
	return RoutedLateAdmission{
		RoutedHoldAdmission: RoutedHoldAdmission{
			HoldID: holdID, AccountID: acct, RequestID: req,
			Model: "m-late", NormalizedModel: "m-late", Funding: RoutedFundingAuto,
			MaxPromptTokens: promptTokens, MaxOutputTokens: promptTokens,
			PromptRatePerMtok: 1_000_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000,
			Now: lateAdmitNow,
		},
		OfflineBoundCredits: offlineBound,
		OfflineAdmittedAt:   lateAdmitNow.Add(-30 * time.Minute),
		CapCredits:          1_000_000,
	}
}

func admitPrepaidOneToOne(t *testing.T, store *Store, acct, req, keyID string, tokens int64) RoutedHold {
	t.Helper()
	h, err := store.AdmitRoutedHold(context.Background(), RoutedHoldAdmission{
		AccountID: acct, RequestID: req, Model: "m-late", NormalizedModel: "m-late", Funding: RoutedFundingPrepaid,
		MaxPromptTokens: tokens, PromptRatePerMtok: 1_000_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000,
		KeyID: keyID, Now: lateAdmitNow,
	})
	if err != nil {
		t.Fatalf("AdmitRoutedHold(%s): %v", req, err)
	}
	return h
}

type recordingRoutedObserver struct {
	outcomes   []string
	clockSkew  int
	overdrafts []int64
}

func (r *recordingRoutedObserver) RoutedLateAdmit(o string)  { r.outcomes = append(r.outcomes, o) }
func (r *recordingRoutedObserver) RoutedLateAdmitClockSkew() { r.clockSkew++ }
func (r *recordingRoutedObserver) RoutedOverdraft(c int64)   { r.overdrafts = append(r.overdrafts, c) }

func (r *recordingRoutedObserver) last() string {
	if len(r.outcomes) == 0 {
		return ""
	}
	return r.outcomes[len(r.outcomes)-1]
}

func TestRoutedAdmitOfflineSnapshotByLane(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "acct-snap", 10_000_000)

	// Late admit off (the default): never eligible, the numbers still flow.
	off := admitPrepaidOneToOne(t, store, "acct-snap", "snap-off", "", 1_000)
	if off.OfflineEligible || off.PrepaidAvailableCredits != 9_999_000 {
		t.Fatalf("snapshot with late admit off: %+v", off)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: off.HoldID, PromptTokens: 0, Now: lateAdmitNow}); err != nil {
		t.Fatal(err)
	}
	store.SetRoutedLateAdmitEnabled(true)

	// Prepaid lane, no key: eligible, available after the 1M bound, no key field.
	h := admitPrepaidOneToOne(t, store, "acct-snap", "snap-1", "", 1_000_000)
	if !h.OfflineEligible || h.PrepaidAvailableCredits != 9_000_000 || h.KeyRemainingCredits != nil {
		t.Fatalf("prepaid snapshot: %+v", h)
	}
	// Prepaid lane with a key budget: remaining after this hold.
	if _, err := store.SetKeyBudget(ctx, "acct-snap", "key_a", budgetPtr(5_000_000), false, lateAdmitNow); err != nil {
		t.Fatal(err)
	}
	h = admitPrepaidOneToOne(t, store, "acct-snap", "snap-2", "key_a", 2_000_000)
	if !h.OfflineEligible || h.PrepaidAvailableCredits != 7_000_000 || h.KeyRemainingCredits == nil || *h.KeyRemainingCredits != 3_000_000 {
		t.Fatalf("keyed snapshot: %+v rem=%v", h, h.KeyRemainingCredits)
	}
	// A key without a budget: no key field.
	h = admitPrepaidOneToOne(t, store, "acct-snap", "snap-3", "key_nobudget", 1_000)
	if h.KeyRemainingCredits != nil {
		t.Fatalf("unbudgeted key must omit key_remaining_credits: %v", *h.KeyRemainingCredits)
	}

	// Allowance lane: never eligible.
	seedAllowanceGrant(t, store, "acct-allow", allowanceDay(lateAdmitNow), 5_000_000)
	ah, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-allow", RequestID: "snap-allow", Model: "m-late", NormalizedModel: "m-late", Funding: RoutedFundingAllowance,
		MaxPromptTokens: 1_000, PromptRatePerMtok: 1_000_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000, Now: lateAdmitNow,
	})
	if err != nil || ah.OfflineEligible || ah.PrepaidAvailableCredits != 0 || ah.KeyRemainingCredits != nil {
		t.Fatalf("allowance snapshot: %+v err=%v", ah, err)
	}

	// Promo-only account: prepaid lane but no real deposit, not eligible,
	// and PrepaidAvailableCredits excludes PromoAvailable().
	grantPromo(t, store, "acct-promo", 2_000_000)
	ph := admitPrepaidOneToOne(t, store, "acct-promo", "snap-promo", "", 1_000)
	if ph.OfflineEligible || ph.PrepaidAvailableCredits != 0 {
		t.Fatalf("promo-only snapshot: %+v", ph)
	}
	// Mixed USDC + promo account: PrepaidAvailableCredits reports USDC only.
	seedPrepaidAccount(t, store, "acct-mix", 5_000_000)
	grantPromo(t, store, "acct-mix", 2_000_000)
	mh := admitPrepaidOneToOne(t, store, "acct-mix", "snap-mix", "", 1_000_000)
	if !mh.OfflineEligible || mh.PrepaidAvailableCredits != 5_000_000 {
		t.Fatalf("mixed snapshot must exclude promo from PrepaidAvailableCredits: %+v", mh)
	}
}

func TestRoutedOfflineEligibleShapeRules(t *testing.T) {
	funded := PrepaidBalance{PaidCredits: 1}
	if !routedOfflineEligibleShape(funded, false, "m") {
		t.Fatal("funded prepaid must pass the shape check")
	}
	// Wholesale / member pricing is eligible (v2): the admit carries the
	// member rates and late admit applies them again.
	for name, ok := range map[string]bool{
		"unlimited": routedOfflineEligibleShape(funded, true, "m"),
		"dispute":   routedOfflineEligibleShape(PrepaidBalance{PaidCredits: 1, StripeDisputeFrozen: true}, false, "m"),
		"clawback":  routedOfflineEligibleShape(PrepaidBalance{PaidCredits: 1, StripeClawbackOwed: 1}, false, "m"),
		"frozen":    routedOfflineEligibleShape(PrepaidBalance{PaidCredits: 1, AccountFrozen: true}, false, "m"),
		"free sku":  routedOfflineEligibleShape(funded, false, "llama-3.2-3b-instruct-free"),
	} {
		if ok {
			t.Fatalf("%s must not be offline eligible", name)
		}
	}
}

// A spent-out account with only promo left is not eligible: eligibility
// needs real USDC left (paid - spent - funded held > 0), not a lifetime
// deposit.
func TestRoutedAdmitOfflineEligibleNeedsUSDCLeft(t *testing.T) {
	store := openTestBillingStore(t)
	store.SetRoutedLateAdmitEnabled(true)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "acct-spent", 1_000_000)
	// Net of this hold's own USDC: a hold that takes all USDC left is not
	// eligible; one that leaves some is.
	h := admitPrepaidOneToOne(t, store, "acct-spent", "spend-all", "", 1_000_000)
	if h.OfflineEligible {
		t.Fatalf("a hold reserving all USDC left must not be eligible: %+v", h)
	}
	seedPrepaidAccount(t, store, "acct-part", 2_000_000)
	if ph := admitPrepaidOneToOne(t, store, "acct-part", "part", "", 1_000_000); !ph.OfflineEligible {
		t.Fatalf("a hold leaving USDC must be eligible: %+v", ph)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h.HoldID, PromptTokens: 1_000_000, Now: lateAdmitNow}); err != nil {
		t.Fatal(err)
	}
	grantPromo(t, store, "acct-spent", 500_000)
	ph := admitPrepaidOneToOne(t, store, "acct-spent", "promo-left", "", 1_000)
	if ph.OfflineEligible {
		t.Fatalf("spent-out account with promo only must not be eligible: %+v", ph)
	}
	// An account in deficit after an offline overdraft is not eligible
	// either, even after a small top-up that leaves it short.
	seedPrepaidAccount(t, store, "acct-deficit", 100_000)
	lh, err := store.LateAdmitRoutedHold(ctx, lateAdmission("acct-deficit", "req-deficit", lateTestHoldA, 1_000_000, 1_000_000))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: lh.HoldID, PromptTokens: 400_000, Now: lateAdmitNow}); err != nil {
		t.Fatal(err)
	}
	grantPromo(t, store, "acct-deficit", 50_000)
	dh := admitPrepaidOneToOne(t, store, "acct-deficit", "after-deficit", "", 1_000)
	if dh.OfflineEligible {
		t.Fatalf("account in deficit must not be eligible: %+v", dh)
	}
}

func TestLateAdmitValidationAndAccount(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	obs := &recordingRoutedObserver{}
	store.SetRoutedBillingObserver(obs)
	for name, mut := range map[string]func(*RoutedLateAdmission){
		"no hold":        func(in *RoutedLateAdmission) { in.HoldID = "" },
		"upper hex":      func(in *RoutedLateAdmission) { in.HoldID = strings.ToUpper(lateTestHoldA) },
		"short hold":     func(in *RoutedLateAdmission) { in.HoldID = "rh_0123" },
		"zero bound":     func(in *RoutedLateAdmission) { in.OfflineBoundCredits = 0 },
		"zero cap":       func(in *RoutedLateAdmission) { in.CapCredits = 0 },
		"no admitted at": func(in *RoutedLateAdmission) { in.OfflineAdmittedAt = time.Time{} },
		"allowance":      func(in *RoutedLateAdmission) { in.Funding = RoutedFundingAllowance },
	} {
		in := lateAdmission("acct-x", "req-x", lateTestHoldA, 1_000, 1_000)
		mut(&in)
		if _, err := store.LateAdmitRoutedHold(ctx, in); !errors.Is(err, ErrRoutedInvalid) {
			t.Fatalf("%s: want ErrRoutedInvalid, got %v", name, err)
		}
	}
	if _, err := store.LateAdmitRoutedHold(ctx, lateAdmission("acct-unknown", "req-u", lateTestHoldA, 1_000, 1_000)); !errors.Is(err, ErrRoutedAccountNotFound) {
		t.Fatalf("unknown account: %v", err)
	}
	if got := obs.outcomes[len(obs.outcomes)-1]; got != RoutedLateAdmitOutcomeNoAccount {
		t.Fatalf("observer outcome %q", got)
	}
}

func TestLateAdmitInsertsOfflineHoldIdempotentAndConflicts(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	obs := &recordingRoutedObserver{}
	store.SetRoutedBillingObserver(obs)
	seedPrepaidAccount(t, store, "acct-late", 100) // far below the bound
	if _, err := store.SetKeyBudget(ctx, "acct-late", "key_l", budgetPtr(10), false, lateAdmitNow); err != nil {
		t.Fatal(err)
	}
	in := lateAdmission("acct-late", "req-late-1", lateTestHoldA, 2_000_000, 5_000_000)
	in.KeyID = "key_l"
	h, err := store.LateAdmitRoutedHold(ctx, in)
	if err != nil {
		t.Fatalf("late admit without balance/key budget must succeed: %v", err)
	}
	if !h.Offline || h.Funding != RoutedFundingPrepaid || h.BoundCredits != 1_000_000 || h.HoldID != lateTestHoldA || h.Day != "2026-12-18" {
		t.Fatalf("offline hold: %+v", h)
	}
	if h.CreatedAt != lateAdmitNow.Format(time.RFC3339Nano) || h.OfflineAdmittedAt != lateAdmitNow.Add(-30*time.Minute).Format(time.RFC3339Nano) {
		t.Fatalf("times: created=%s offline=%s", h.CreatedAt, h.OfflineAdmittedAt)
	}
	var offline int
	if err := store.db.QueryRowContext(ctx, `SELECT offline FROM routed_holds WHERE hold_id = ?`, lateTestHoldA).Scan(&offline); err != nil || offline != 1 {
		t.Fatalf("offline column=%d err=%v", offline, err)
	}
	// Key spend is recorded past the budget (no refusal).
	var spent int64
	if err := store.db.QueryRowContext(ctx, `SELECT spent_credits FROM prepaid_key_budgets WHERE account_id = ? AND key_id = ?`, "acct-late", "key_l").Scan(&spent); err != nil || spent != 1_000_000 {
		t.Fatalf("key spend=%d err=%v", spent, err)
	}
	// Idempotent repeat.
	again, err := store.LateAdmitRoutedHold(ctx, in)
	if err != nil || again.HoldID != h.HoldID || again.BoundCredits != h.BoundCredits || !again.Offline {
		t.Fatalf("repeat: %+v err=%v", again, err)
	}
	// Same hold id, other request -> conflict.
	other := lateAdmission("acct-late", "req-late-2", lateTestHoldA, 1_000, 1_000)
	if _, err := store.LateAdmitRoutedHold(ctx, other); !errors.Is(err, ErrRoutedHoldConflict) {
		t.Fatalf("conflict: %v", err)
	}
	// A normal admit cannot reuse the request id either.
	if _, err := store.AdmitRoutedHold(ctx, in.RoutedHoldAdmission); !errors.Is(err, ErrRoutedHoldConflict) {
		t.Fatalf("admit after late admit: %v", err)
	}
	want := []string{RoutedLateAdmitOutcomeAdmitted, RoutedLateAdmitOutcomeReplayed, RoutedLateAdmitOutcomeConflict}
	if strings.Join(obs.outcomes, ",") != strings.Join(want, ",") {
		t.Fatalf("outcomes %v want %v", obs.outcomes, want)
	}
}

// Any open hold of the request, a plain prepaid one included, is named and
// nothing is written: the gateway closes that hold with the usage.
func TestLateAdmitRefusesOpenHoldAndSettledRequest(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	obs := &recordingRoutedObserver{}
	store.SetRoutedBillingObserver(obs)
	seedPrepaidAccount(t, store, "acct-sup", 10_000_000)
	grantPromo(t, store, "acct-sup", 300_000)

	// The ambiguous original admit landed under a coordinator-issued id.
	orig := admitPrepaidOneToOne(t, store, "acct-sup", "req-sup", "", 500_000)
	balBefore, err := store.PrepaidBalanceFor(ctx, "acct-sup")
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.LateAdmitRoutedHold(ctx, lateAdmission("acct-sup", "req-sup", lateTestHoldA, 400_000, 800_000))
	var open *RoutedOpenHoldError
	if !errors.Is(err, ErrRoutedRequestOpenHold) || !errors.As(err, &open) || open.HoldID != orig.HoldID {
		t.Fatalf("late admit over open plain hold: want open hold %s, got %v", orig.HoldID, err)
	}
	if obs.last() != RoutedLateAdmitOutcomeOpenHold {
		t.Fatalf("outcome %q", obs.last())
	}
	if _, found, _ := store.LookupRoutedHold(ctx, lateTestHoldA); found {
		t.Fatal("refused late admit must write no hold")
	}
	if h, _, _ := store.LookupRoutedHold(ctx, orig.HoldID); h.Status != "active" || h.RequestID != "req-sup" || h.PromoBoundCredits != 300_000 {
		t.Fatalf("open hold must stay untouched: %+v", h)
	}
	if balAfter, _ := store.PrepaidBalanceFor(ctx, "acct-sup"); balAfter != balBefore {
		t.Fatalf("balance changed: %+v -> %+v", balBefore, balAfter)
	}
	var floor int
	if err := store.db.QueryRowContext(ctx, `SELECT contract FROM billing_compat_floor WHERE id = 1`).Scan(&floor); err != nil || floor >= billingCompatContractRoutedOffline {
		t.Fatalf("refused late admit must not raise the compat floor: %d %v", floor, err)
	}
	// The gateway closes the open hold with the usage; the receipt is it.
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: orig.HoldID, PromptTokens: 100_000, SettleReason: "completed", Now: lateAdmitNow}); err != nil {
		t.Fatal(err)
	}
	c, found, err := store.LookupRoutedBillingCharge(ctx, "req-sup")
	if err != nil || !found || c.HoldID != orig.HoldID || c.GrossCredits != 100_000 {
		t.Fatalf("receipt charge: %+v found=%v err=%v", c, found, err)
	}
	// Now the request is settled -> already settled.
	if _, err := store.LateAdmitRoutedHold(ctx, lateAdmission("acct-sup", "req-sup", lateTestHoldA, 1_000, 1_000)); !errors.Is(err, ErrRoutedRequestAlreadySettled) {
		t.Fatalf("already settled: %v", err)
	}
	// Another account's request id -> conflict, the hold untouched.
	foreign := admitPrepaidOneToOne(t, store, "acct-sup", "req-foreign", "", 1_000)
	seedPrepaidAccount(t, store, "acct-other", 1_000)
	if _, err := store.LateAdmitRoutedHold(ctx, lateAdmission("acct-other", "req-foreign", lateTestHoldB, 1_000, 1_000)); !errors.Is(err, ErrRoutedHoldConflict) {
		t.Fatalf("foreign request: %v", err)
	}
	if h, _, _ := store.LookupRoutedHold(ctx, foreign.HoldID); h.Status != "active" {
		t.Fatalf("foreign hold must stay active: %+v", h)
	}
}

func TestLateAdmitCloseRecordsOverdraftAppendOnly(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	obs := &recordingRoutedObserver{}
	store.SetRoutedBillingObserver(obs)
	seedPrepaidAccount(t, store, "acct-od", 100_000)
	grantPromo(t, store, "acct-od", 50_000)

	h, err := store.LateAdmitRoutedHold(ctx, lateAdmission("acct-od", "req-od", lateTestHoldA, 1_000_000, 1_000_000))
	if err != nil {
		t.Fatal(err)
	}
	if h.PromoBoundCredits != 50_000 {
		t.Fatalf("promo bound %d", h.PromoBoundCredits)
	}
	c, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h.HoldID, PromptTokens: 400_000, CompletionTokens: 200_000, SettleReason: "completed", Now: lateAdmitNow})
	if err != nil {
		t.Fatal(err)
	}
	// gross 600k = 50k promo + 550k USDC against 100k USDC -> 450k overdraft.
	if c.GrossCredits != 600_000 || c.USDCChargeCredits != 550_000 || c.OverdraftCredits != 450_000 {
		t.Fatalf("charge: %+v", c)
	}
	var od, availBefore, gross, capCredits int64
	var reqID string
	if err := store.db.QueryRowContext(ctx, `SELECT request_id, overdraft_credits, available_before_credits, gross_credits, cap_credits FROM routed_overdrafts WHERE hold_id = ?`, h.HoldID).Scan(&reqID, &od, &availBefore, &gross, &capCredits); err != nil {
		t.Fatal(err)
	}
	if reqID != "req-od" || od != 450_000 || availBefore != 150_000 || gross != 600_000 || capCredits != 1_000_000 {
		t.Fatalf("overdraft row: req=%s od=%d avail=%d gross=%d cap=%d", reqID, od, availBefore, gross, capCredits)
	}
	// Balance shows the debt: spent past paid, nothing available.
	bal, _ := store.PrepaidBalanceFor(ctx, "acct-od")
	if bal.SpentCredits != 550_000 || bal.Available() != 0 {
		t.Fatalf("balance: %+v", bal)
	}
	// Idempotent close: same charge, still one overdraft row.
	again, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h.HoldID, PromptTokens: 1, Now: lateAdmitNow.Add(time.Minute)})
	if err != nil || again.ChargeID != c.ChargeID || again.OverdraftCredits != 450_000 {
		t.Fatalf("repeat close: %+v err=%v", again, err)
	}
	var rows int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM routed_overdrafts`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("overdraft rows=%d err=%v", rows, err)
	}
	if len(obs.overdrafts) != 1 || obs.overdrafts[0] != 450_000 {
		t.Fatalf("observer overdrafts %v", obs.overdrafts)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE routed_overdrafts SET overdraft_credits = 1`); err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("UPDATE must abort: %v", err)
	}
	if _, err := store.db.ExecContext(ctx, `DELETE FROM routed_overdrafts`); err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("DELETE must abort: %v", err)
	}

	// A funded offline close records no overdraft.
	seedPrepaidAccount(t, store, "acct-funded", 5_000_000)
	fh, err := store.LateAdmitRoutedHold(ctx, lateAdmission("acct-funded", "req-funded", lateTestHoldB, 1_000_000, 1_000_000))
	if err != nil {
		t.Fatal(err)
	}
	fc, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: fh.HoldID, PromptTokens: 300_000, Now: lateAdmitNow})
	if err != nil || fc.OverdraftCredits != 0 || fc.GrossCredits != 300_000 {
		t.Fatalf("funded close: %+v err=%v", fc, err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM routed_overdrafts`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("overdraft rows=%d err=%v", rows, err)
	}
}

func TestLateAdmitOverdraftExcludesOtherHolds(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "acct-oh", 100_000)
	admitPrepaidOneToOne(t, store, "acct-oh", "req-normal", "", 80_000) // reserves 80k
	h, err := store.LateAdmitRoutedHold(ctx, lateAdmission("acct-oh", "req-oh", lateTestHoldA, 1_000_000, 1_000_000))
	if err != nil {
		t.Fatal(err)
	}
	c, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h.HoldID, PromptTokens: 50_000, Now: lateAdmitNow})
	if err != nil || c.OverdraftCredits != 30_000 {
		t.Fatalf("charge: %+v err=%v (want overdraft 30000: 50k against 20k free)", c, err)
	}
	var availBefore int64
	if err := store.db.QueryRowContext(ctx, `SELECT available_before_credits FROM routed_overdrafts WHERE hold_id = ?`, h.HoldID).Scan(&availBefore); err != nil || availBefore != 20_000 {
		t.Fatalf("available_before_credits=%d err=%v", availBefore, err)
	}
	// The funded normal hold then closes at its bound: the recorded
	// overdraft equals the account's real deficit.
	normal, _, err := scanRoutedHoldByRequestID(ctx, store.db, "req-normal")
	if err != nil {
		t.Fatal(err)
	}
	nc, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: normal.HoldID, PromptTokens: 80_000, Now: lateAdmitNow})
	if err != nil || nc.OverdraftCredits != 0 {
		t.Fatalf("normal close: %+v err=%v", nc, err)
	}
	if deficit, recorded := accountDeficitAndOverdraft(t, store, "acct-oh"); deficit != 30_000 || recorded != 30_000 {
		t.Fatalf("deficit=%d recorded overdraft=%d, want 30000 each", deficit, recorded)
	}
}

// accountDeficitAndOverdraft returns max(0, spent - paid) and the sum of the
// account's routed_overdrafts rows.
func accountDeficitAndOverdraft(t *testing.T, store *Store, acct string) (int64, int64) {
	t.Helper()
	bal, err := store.PrepaidBalanceFor(context.Background(), acct)
	if err != nil {
		t.Fatal(err)
	}
	var recorded int64
	if err := store.db.QueryRowContext(context.Background(), `SELECT COALESCE(SUM(overdraft_credits), 0) FROM routed_overdrafts WHERE account_id = ?`, acct).Scan(&recorded); err != nil {
		t.Fatal(err)
	}
	return max(bal.SpentCredits-bal.PaidCredits, 0), recorded
}

// Two overlapping offline holds on a 40k balance, each charging 40k: the
// first is funded, the second overdraws 40k, and the recorded overdraft
// equals the real deficit (each offline hold leaves the other out).
func TestLateAdmitOverlappingOfflineHoldsOverdraftEqualsDeficit(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "acct-ov", 40_000)
	a, err := store.LateAdmitRoutedHold(ctx, lateAdmission("acct-ov", "req-ov-a", lateTestHoldA, 1_000_000, 100_000))
	if err != nil {
		t.Fatal(err)
	}
	b, err := store.LateAdmitRoutedHold(ctx, lateAdmission("acct-ov", "req-ov-b", lateTestHoldB, 1_000_000, 100_000))
	if err != nil {
		t.Fatal(err)
	}
	ca, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: a.HoldID, PromptTokens: 40_000, Now: lateAdmitNow})
	if err != nil || ca.OverdraftCredits != 0 {
		t.Fatalf("first close: %+v err=%v", ca, err)
	}
	cb, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: b.HoldID, PromptTokens: 40_000, Now: lateAdmitNow})
	if err != nil || cb.OverdraftCredits != 40_000 {
		t.Fatalf("second close: %+v err=%v", cb, err)
	}
	if deficit, recorded := accountDeficitAndOverdraft(t, store, "acct-ov"); deficit != 40_000 || recorded != 40_000 {
		t.Fatalf("deficit=%d recorded overdraft=%d, want 40000 each", deficit, recorded)
	}
}

func TestLateAdmitNoSellerOrAffiliateAccrual(t *testing.T) {
	st := openSL(t, false)
	ctx := context.Background()
	t0 := allowanceTestNow

	// Referred buyer with a crypto deposit, so a normal routed charge pays
	// both affiliate commission and seller share.
	dash, err := st.GetAffiliateDashboard(ctx, "acct_ref_la", 701, 20, t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, created, err := st.AttributeReferral(ctx, "b_la", 702, dash.Code, t0.Add(-time.Hour), "link", t0); err != nil || !created {
		t.Fatalf("attribute: %v %v", created, err)
	}
	fundBC(t, st, tA("c")[:41]+"1", "0xla1", "b_la", "0xhla1", t0)
	// Spend the first-deposit promo bonus so USDC pays the charges below.
	if bal, _ := st.PrepaidBalanceFor(ctx, "b_la"); bal.PromoAvailable() > 0 {
		h, err := st.AdmitRoutedHold(ctx, RoutedHoldAdmission{AccountID: "b_la", RequestID: "promo-burn", Model: "m", NormalizedModel: "m", Funding: RoutedFundingPrepaid,
			MaxPromptTokens: bal.PromoAvailable(), PromptRatePerMtok: 1_000_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000, Now: t0})
		nf(t, err)
		_, err = st.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h.HoldID, PromptTokens: bal.PromoAvailable(), Now: t0})
		nf(t, err)
	}

	// Control: a normal seller-served charge earns the seller a share.
	ctl := settleSH(t, st, "b_la", "r_ctl", "o_ctl", "s_la", tA("4"), 1_000_000, t0)
	if ctl.SellerEarnedCredits <= 0 {
		t.Fatalf("control seller share must be positive: %+v", ctl)
	}
	var affCtl, affBefore int
	nf(t, st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM affiliate_ledger WHERE referred_account_id = 'b_la'`).Scan(&affCtl))
	// Control: a normal non-seller charge pays affiliate commission.
	settleH(t, st, "b_la", "r_aff", RoutedFundingPrepaid, "", "", "", 1_000_000, 0, t0)
	nf(t, st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM affiliate_ledger WHERE referred_account_id = 'b_la'`).Scan(&affBefore))
	if affBefore <= affCtl {
		t.Fatalf("control affiliate accrual missing: %d -> %d", affCtl, affBefore)
	}

	in := lateAdmission("b_la", "r_off", lateTestHoldA, 1_000_000, 1_000_000)
	in.Now = t0
	in.OfflineAdmittedAt = t0.Add(-time.Minute)
	h, err := st.LateAdmitRoutedHold(ctx, in)
	nf(t, err)
	c, err := st.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h.HoldID, PromptTokens: 500_000, SettleReason: "completed",
		SupplierOfferID: "o_off", SellerAccountID: "s_la", SellerPayoutAddress: tA("4"), SellerEarnedCredits: 400_000, Now: t0})
	nf(t, err)
	if c.SellerEarnedCredits != 0 || c.USDCChargeCredits != 500_000 {
		t.Fatalf("offline charge must pay no seller share: %+v", c)
	}
	// An offline non-seller charge pays no affiliate commission either.
	in2 := lateAdmission("b_la", "r_off2", lateTestHoldB, 1_000_000, 1_000_000)
	in2.Now = t0
	in2.OfflineAdmittedAt = t0.Add(-time.Minute)
	h2, err := st.LateAdmitRoutedHold(ctx, in2)
	nf(t, err)
	_, err = st.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h2.HoldID, PromptTokens: 500_000, Now: t0})
	nf(t, err)
	var sellerRows, affAfter int
	nf(t, st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM seller_earnings WHERE hold_id = ?`, h.HoldID).Scan(&sellerRows))
	nf(t, st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM affiliate_ledger WHERE referred_account_id = 'b_la'`).Scan(&affAfter))
	if sellerRows != 0 || affAfter != affBefore {
		t.Fatalf("offline charge accrued: seller rows=%d affiliate %d -> %d", sellerRows, affBefore, affAfter)
	}
	var eligible int64
	nf(t, st.db.QueryRowContext(ctx, `SELECT eligible_usdc_credits FROM routed_charge_suppliers WHERE hold_id = ?`, h.HoldID).Scan(&eligible))
	if eligible != 0 {
		t.Fatalf("eligible_usdc_credits=%d", eligible)
	}
}

func TestLateAdmitReaperUsesInsertTime(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "acct-reap", 100_000)
	in := lateAdmission("acct-reap", "req-reap", lateTestHoldA, 1_000_000, 300_000)
	in.OfflineAdmittedAt = lateAdmitNow.Add(-5 * time.Hour) // older than the reaper age
	h, err := store.LateAdmitRoutedHold(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := store.ReapStaleRoutedHolds(ctx, 3*time.Hour, 100, lateAdmitNow.Add(time.Hour)); err != nil || n != 0 {
		t.Fatalf("reaper must not close a fresh offline hold: n=%d err=%v", n, err)
	}
	if n, err := store.ReapStaleRoutedHolds(ctx, 3*time.Hour, 100, lateAdmitNow.Add(4*time.Hour)); err != nil || n != 1 {
		t.Fatalf("reaper after 3h: n=%d err=%v", n, err)
	}
	c, found, err := store.LookupRoutedBillingCharge(ctx, "req-reap")
	if err != nil || !found || c.GrossCredits != 300_000 || c.SettleReason != "stale_hold_reaped" || c.OverdraftCredits != 200_000 || c.HoldID != h.HoldID {
		t.Fatalf("reaped offline charge: %+v found=%v err=%v", c, found, err)
	}
	// The gateway's late close then returns the reaped charge.
	again, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h.HoldID, PromptTokens: 1, Now: lateAdmitNow.Add(5 * time.Hour)})
	if err != nil || again.ChargeID != c.ChargeID {
		t.Fatalf("close after reap: %+v err=%v", again, err)
	}
}

// Open allowance, offline and wholesale holds are named the same way.
func TestLateAdmitNamesOpenHoldOfAnyLane(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	obs := &recordingRoutedObserver{}
	store.SetRoutedBillingObserver(obs)

	// Allowance hold.
	seedPrepaidAccount(t, store, "acct-np", 10_000_000)
	seedAllowanceGrant(t, store, "acct-np", allowanceDay(lateAdmitNow), 5_000_000)
	ah, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-np", RequestID: "req-allow", Model: "m-late", NormalizedModel: "m-late", Funding: RoutedFundingAllowance,
		MaxPromptTokens: 1_000, PromptRatePerMtok: 1_000_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000, Now: lateAdmitNow,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.LateAdmitRoutedHold(ctx, lateAdmission("acct-np", "req-allow", lateTestHoldA, 1_000, 1_000))
	var open *RoutedOpenHoldError
	if !errors.Is(err, ErrRoutedRequestOpenHold) || !errors.As(err, &open) || open.HoldID != ah.HoldID {
		t.Fatalf("allowance hold: want open hold %s, got %v", ah.HoldID, err)
	}
	if h, _, _ := store.LookupRoutedHold(ctx, ah.HoldID); h.Status != "active" || h.RequestID != "req-allow" {
		t.Fatalf("allowance hold must stay open and untouched: %+v", h)
	}
	if _, found, _ := store.LookupRoutedHold(ctx, lateTestHoldA); found {
		t.Fatal("refused late admit must write nothing")
	}
	if obs.last() != RoutedLateAdmitOutcomeOpenHold {
		t.Fatalf("outcome %q", obs.last())
	}

	// Another offline hold of the same request under a different hold id.
	if _, err := store.LateAdmitRoutedHold(ctx, lateAdmission("acct-np", "req-off", lateTestHoldA, 1_000, 1_000)); err != nil {
		t.Fatal(err)
	}
	_, err = store.LateAdmitRoutedHold(ctx, lateAdmission("acct-np", "req-off", lateTestHoldB, 1_000, 1_000))
	if !errors.As(err, &open) || open.HoldID != lateTestHoldA {
		t.Fatalf("offline hold: want open hold %s, got %v", lateTestHoldA, err)
	}

	// Wholesale-applied hold.
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	seedAdditionalPrepaidDeposit(t, store, "acct-ws", "nonce_np_ws", 25_000_000, now)
	if _, err := store.SubscribePlan(ctx, "acct-ws", "builder", true, now); err != nil {
		t.Fatal(err)
	}
	wh, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-ws", RequestID: "req-ws", Model: "deepseek/deepseek-v4.1-flash", NormalizedModel: "deepseek/deepseek-v4.1-flash",
		Funding: RoutedFundingPrepaid, MaxPromptTokens: 1_000, MaxOutputTokens: 1_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000, Now: now.Add(time.Minute),
	})
	if err != nil || !wh.WholesaleApplied {
		t.Fatalf("wholesale admit: %+v err=%v", wh, err)
	}
	in := lateAdmission("acct-ws", "req-ws", lateTestHoldB, 1_000, 1_000)
	in.Now, in.OfflineAdmittedAt = now.Add(2*time.Minute), now.Add(time.Minute)
	if _, err := store.LateAdmitRoutedHold(ctx, in); !errors.As(err, &open) || open.HoldID != wh.HoldID {
		t.Fatalf("wholesale hold: want open hold %s, got %v", wh.HoldID, err)
	}
}

// A request the account's Unlimited Plan covers now is refused (free under
// the plan); an open hold of the request is named first, before that check.
func TestLateAdmitUnlimitedCoveredIsNotEligible(t *testing.T) {
	store := openTestBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	obs := &recordingRoutedObserver{}
	store.SetRoutedBillingObserver(obs)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	seedAdditionalPrepaidDeposit(t, store, "acct-ul", "n-ul", UnlimitedPriceCredits+1_000_000, now)
	// A plain prepaid hold admitted before the plan started.
	plain, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-ul", RequestID: "req-ul-plain", Model: unlimitedTestModel, NormalizedModel: unlimitedTestModel,
		Funding: RoutedFundingPrepaid, MaxPromptTokens: 1_000, PromptRatePerMtok: 1_000_000, CompletionRateMtok: 1_000_000,
		GlobalMultiplierPPM: 1_000_000, Now: now,
	})
	if err != nil || plain.UnlimitedApplied || plain.BoundCredits == 0 {
		t.Fatalf("plain admit: %+v err=%v", plain, err)
	}
	if _, err := store.SubscribeUnlimited(ctx, "acct-ul", "", now); err != nil {
		t.Fatal(err)
	}
	// Open plain hold + the plan covers the request now: the open hold is
	// named (checked first), not late_admit_not_eligible, and nothing is
	// written, so the gateway closes the hold on its admitted terms.
	inPlain := lateAdmission("acct-ul", "req-ul-plain", "rh_00000000000000000000000000000009", 1_000, 1_000)
	inPlain.Model, inPlain.NormalizedModel = unlimitedTestModel, unlimitedTestModel
	inPlain.Now, inPlain.OfflineAdmittedAt = now.Add(2*time.Minute), now.Add(time.Minute)
	var openPlain *RoutedOpenHoldError
	if _, err := store.LateAdmitRoutedHold(ctx, inPlain); !errors.As(err, &openPlain) || openPlain.HoldID != plain.HoldID {
		t.Fatalf("open plain hold + Unlimited: want open hold %s, got %v", plain.HoldID, err)
	}
	if h, _, _ := store.LookupRoutedHold(ctx, plain.HoldID); h.Status != "active" {
		t.Fatalf("plain hold must stay open: %+v", h)
	}
	in := lateAdmission("acct-ul", "req-ul", lateTestHoldA, 1_000, 1_000)
	in.Model, in.NormalizedModel = unlimitedTestModel, unlimitedTestModel
	in.Now, in.OfflineAdmittedAt = now.Add(2*time.Minute), now.Add(time.Minute)
	if _, err := store.LateAdmitRoutedHold(ctx, in); !errors.Is(err, ErrRoutedLateAdmitNotEligible) {
		t.Fatalf("covered request: %v", err)
	}
	if obs.last() != RoutedLateAdmitOutcomeNotEligible {
		t.Fatalf("outcome %q", obs.last())
	}
	// An uncovered model is still admitted.
	if _, err := store.LateAdmitRoutedHold(ctx, func() RoutedLateAdmission {
		u := lateAdmission("acct-ul", "req-ul-other", lateTestHoldA, 1_000, 1_000)
		u.Now, u.OfflineAdmittedAt = now.Add(2*time.Minute), now.Add(time.Minute)
		return u
	}()); err != nil {
		t.Fatalf("uncovered model: %v", err)
	}
	// An open Unlimited-applied hold is named too.
	uh, err := admitUnlimitedTest(t, store, "acct-ul", "req-ul-open", unlimitedTestModel, now.Add(time.Minute))
	if err != nil || !uh.UnlimitedApplied {
		t.Fatalf("unlimited admit: %+v err=%v", uh, err)
	}
	in2 := lateAdmission("acct-ul", "req-ul-open", lateTestHoldB, 1_000, 1_000)
	in2.Model, in2.NormalizedModel = unlimitedTestModel, unlimitedTestModel
	in2.Now, in2.OfflineAdmittedAt = now.Add(2*time.Minute), now.Add(time.Minute)
	var open *RoutedOpenHoldError
	if _, err := store.LateAdmitRoutedHold(ctx, in2); !errors.As(err, &open) || open.HoldID != uh.HoldID {
		t.Fatalf("unlimited open hold: want %s, got %v", uh.HoldID, err)
	}
}

// A wholesale member's late admit is priced at its wholesale rates.
func TestLateAdmitAppliesWholesaleRates(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	seedAdditionalPrepaidDeposit(t, store, "acct-wsl", "nonce_wsl", 25_000_000, now)
	if _, err := store.SubscribePlan(ctx, "acct-wsl", "builder", true, now); err != nil {
		t.Fatal(err)
	}
	in := lateAdmission("acct-wsl", "req-wsl", lateTestHoldA, 1_000_000, 1_000_000)
	in.Model, in.NormalizedModel = "deepseek/deepseek-v4.1-flash", "deepseek/deepseek-v4.1-flash"
	in.PromptRatePerMtok, in.CompletionRateMtok, in.GlobalMultiplierPPM = 50_000, 250_000, 1_500_000
	in.Now, in.OfflineAdmittedAt = now.Add(2*time.Minute), now.Add(time.Minute)
	h, err := store.LateAdmitRoutedHold(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if !h.WholesaleApplied || h.GlobalMultiplierPPM != 1_000_000 || !h.Offline {
		t.Fatalf("wholesale offline hold: %+v", h)
	}
	stored, _, err := store.LookupRoutedHold(ctx, h.HoldID)
	if err != nil || !stored.WholesaleApplied || stored.PromptRatePerMtok != h.PromptRatePerMtok {
		t.Fatalf("stored hold: %+v err=%v", stored, err)
	}
}

// Stripe-blocked or no-USDC accounts are still recorded (the request was
// served) under a distinct outcome.
func TestLateAdmitIneligibleAccountIsAdmittedAndCounted(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	obs := &recordingRoutedObserver{}
	store.SetRoutedBillingObserver(obs)
	grantPromo(t, store, "acct-promo-only", 1_000_000)
	h, err := store.LateAdmitRoutedHold(ctx, lateAdmission("acct-promo-only", "req-po", lateTestHoldA, 1_000, 1_000))
	if err != nil || !h.Offline {
		t.Fatalf("promo-only late admit: %+v err=%v", h, err)
	}
	if obs.last() != RoutedLateAdmitOutcomeAdmittedIneligible {
		t.Fatalf("outcome %q", obs.last())
	}
	seedPrepaidAccount(t, store, "acct-ok", 1_000_000)
	if _, err := store.LateAdmitRoutedHold(ctx, lateAdmission("acct-ok", "req-ok", lateTestHoldB, 1_000, 1_000)); err != nil {
		t.Fatal(err)
	}
	if obs.last() != RoutedLateAdmitOutcomeAdmitted {
		t.Fatalf("outcome %q", obs.last())
	}
}

// Allowlist and attribution-clash refusals are skipped, not the
// attribution: the late-admitted request's cost still counts toward a key.
func TestLateAdmitAttributesKeyDespiteAllowlist(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "acct-kl", 10_000_000)
	if _, _, err := store.UpdateKeyBudget(ctx, "acct-kl", "key_scoped", KeyBudgetUpdate{
		SetAllowedModels: true,
		AllowedModels:    []string{"other-model"},
		SetBudgetCredits: true,
		BudgetCredits:    budgetPtr(5_000_000),
	}, nil, lateAdmitNow); err != nil {
		t.Fatal(err)
	}
	in := lateAdmission("acct-kl", "req-kl", lateTestHoldA, 1_000_000, 300_000)
	in.KeyID = "key_scoped"
	if _, err := store.LateAdmitRoutedHold(ctx, in); err != nil {
		t.Fatalf("late admit past allowlist: %v", err)
	}
	var keyID string
	if err := store.db.QueryRowContext(ctx, `SELECT key_id FROM prepaid_request_keys WHERE account_id = ? AND request_id = ?`, "acct-kl", "req-kl").Scan(&keyID); err != nil || keyID != "key_scoped" {
		t.Fatalf("attribution key=%q err=%v", keyID, err)
	}
	var spent int64
	if err := store.db.QueryRowContext(ctx, `SELECT spent_credits FROM prepaid_key_budgets WHERE account_id = ? AND key_id = ?`, "acct-kl", "key_scoped").Scan(&spent); err != nil || spent != 300_000 {
		t.Fatalf("key spend=%d err=%v", spent, err)
	}

	// A request already attributed to key_a (a fleet attempt under the same
	// gateway request id spilled to the routed lane) stays with key_a when
	// the late admit names key_b; key_a counts the late hold too.
	if _, err := store.SetKeyBudget(ctx, "acct-kl", "key_a", budgetPtr(5_000_000), false, lateAdmitNow); err != nil {
		t.Fatal(err)
	}
	if dec, err := store.AdmitPrepaidForKey(ctx, "acct-kl", "req-clash", "m-late", "key_a", 200_000, true, lateAdmitNow); err != nil || !dec.Held {
		t.Fatalf("fleet admit: %+v %v", dec, err)
	}
	in2 := lateAdmission("acct-kl", "req-clash", lateTestHoldB, 1_000_000, 400_000)
	in2.KeyID = "key_b"
	if _, err := store.LateAdmitRoutedHold(ctx, in2); err != nil {
		t.Fatalf("late admit with clashing key: %v", err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT key_id FROM prepaid_request_keys WHERE account_id = ? AND request_id = ?`, "acct-kl", "req-clash").Scan(&keyID); err != nil || keyID != "key_a" {
		t.Fatalf("clash attribution key=%q err=%v", keyID, err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT spent_credits FROM prepaid_key_budgets WHERE account_id = ? AND key_id = ?`, "acct-kl", "key_a").Scan(&spent); err != nil || spent != 600_000 {
		t.Fatalf("key_a spend=%d err=%v (want fleet 200000 + late 400000)", spent, err)
	}
}

// An offline_admitted_at outside [now-6h, now+5m] is stored as given, but
// the hold's day comes from the coordinator's clock.
func TestLateAdmitClockSkewUsesCoordinatorDay(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	obs := &recordingRoutedObserver{}
	store.SetRoutedBillingObserver(obs)
	seedPrepaidAccount(t, store, "acct-clk", 1_000_000)
	past := lateAdmission("acct-clk", "req-clk-past", lateTestHoldA, 1_000, 1_000)
	past.OfflineAdmittedAt = lateAdmitNow.Add(-30 * time.Hour)
	h, err := store.LateAdmitRoutedHold(ctx, past)
	if err != nil || h.Day != "2026-12-18" || h.OfflineAdmittedAt != past.OfflineAdmittedAt.Format(time.RFC3339Nano) {
		t.Fatalf("past skew: %+v err=%v", h, err)
	}
	future := lateAdmission("acct-clk", "req-clk-future", lateTestHoldB, 1_000, 1_000)
	future.OfflineAdmittedAt = lateAdmitNow.Add(20 * time.Hour)
	h, err = store.LateAdmitRoutedHold(ctx, future)
	if err != nil || h.Day != "2026-12-18" {
		t.Fatalf("future skew: %+v err=%v", h, err)
	}
	if obs.clockSkew != 2 {
		t.Fatalf("clock skew count=%d", obs.clockSkew)
	}
	// Inside the window the offline time's day is used.
	in := lateAdmission("acct-clk", "req-clk-ok", "rh_00000000000000000000000000000001", 1_000, 1_000)
	in.Now = time.Date(2026, 12, 19, 2, 0, 0, 0, time.UTC)
	in.OfflineAdmittedAt = time.Date(2026, 12, 18, 23, 0, 0, 0, time.UTC)
	h, err = store.LateAdmitRoutedHold(ctx, in)
	if err != nil || h.Day != "2026-12-18" || obs.clockSkew != 2 {
		t.Fatalf("in-window day: %+v err=%v skew=%d", h, err, obs.clockSkew)
	}
}

// The first offline hold records billing compat floor 14.
func TestLateAdmitRecordsCompatFloor(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "acct-cf", 1_000_000)
	admitPrepaidOneToOne(t, store, "acct-cf", "req-cf-normal", "", 1_000)
	var floor int
	if err := store.db.QueryRowContext(ctx, `SELECT contract FROM billing_compat_floor WHERE id = 1`).Scan(&floor); err != nil || floor >= billingCompatContractRoutedOffline {
		t.Fatalf("floor after a normal admit = %d, %v; want below %d", floor, err, billingCompatContractRoutedOffline)
	}
	if _, err := store.LateAdmitRoutedHold(ctx, lateAdmission("acct-cf", "req-cf", lateTestHoldA, 1_000, 1_000)); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT contract FROM billing_compat_floor WHERE id = 1`).Scan(&floor); err != nil || floor != billingCompatContractRoutedOffline {
		t.Fatalf("floor after late admit = %d, %v; want %d", floor, err, billingCompatContractRoutedOffline)
	}
}
