package billing

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func admitOverflowTest(t *testing.T, store *Store, accountID, requestID, model string, overflow, slotsFull bool, now time.Time) (RoutedHold, error) {
	t.Helper()
	return store.AdmitRoutedHold(context.Background(), RoutedHoldAdmission{
		AccountID:           accountID,
		RequestID:           requestID,
		Model:               model,
		NormalizedModel:     model,
		Funding:             RoutedFundingAuto,
		MaxPromptTokens:     2_000,
		MaxOutputTokens:     1_000,
		PromptRatePerMtok:   50_000,
		CompletionRateMtok:  250_000,
		GlobalMultiplierPPM: 1_000_000,
		UnlimitedOverflow:   overflow,
		UnlimitedSlotsFull:  slotsFull,
		Now:                 now,
	})
}

func setBusyForTest(t *testing.T, store *Store, accountID, behavior string, slowLane bool, now time.Time) {
	t.Helper()
	if _, err := store.SetUnlimitedBusySettings(context.Background(), accountID, behavior, slowLane, now); err != nil {
		t.Fatalf("SetUnlimitedBusySettings(%s, %v): %v", behavior, slowLane, err)
	}
}

func busyErr(t *testing.T, err error) *UnlimitedBusyError {
	t.Helper()
	var be *UnlimitedBusyError
	if !errors.As(err, &be) {
		t.Fatalf("expected *UnlimitedBusyError, got %v", err)
	}
	return be
}

func paygOverflowColumn(t *testing.T, store *Store, holdID string) int {
	t.Helper()
	var v int
	if err := store.db.QueryRowContext(context.Background(), `SELECT payg_overflow FROM routed_holds WHERE hold_id = ?`, holdID).Scan(&v); err != nil {
		t.Fatalf("payg_overflow lookup: %v", err)
	}
	return v
}

func TestUnlimitedBusySettingsDefaultsAndValidation(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)

	got, err := store.UnlimitedBusySettingsFor(ctx, "acct_new")
	if err != nil || got.BusyBehavior != UnlimitedBusyWait || got.SlowLaneOverflow || got.UpdatedAt != "" {
		t.Fatalf("default = %+v, %v; want wait/false", got, err)
	}
	for _, bad := range []struct {
		behavior string
		slow     bool
	}{
		{"", false}, {"WAIT", false}, {"overflow", false}, {"no_limit", false},
		{UnlimitedBusyWait, true}, {UnlimitedBusyFailFast, true},
	} {
		if _, err := store.SetUnlimitedBusySettings(ctx, "acct_new", bad.behavior, bad.slow, now); !errors.Is(err, ErrUnlimitedBusySettingsInvalid) {
			t.Fatalf("Set(%q, %v) = %v, want ErrUnlimitedBusySettingsInvalid", bad.behavior, bad.slow, err)
		}
	}
	setBusyForTest(t, store, "acct_new", UnlimitedBusyPaygOverflow, true, now)
	got, err = store.UnlimitedBusySettingsFor(ctx, "acct_new")
	if err != nil || got.BusyBehavior != UnlimitedBusyPaygOverflow || !got.SlowLaneOverflow {
		t.Fatalf("after save = %+v, %v", got, err)
	}
	setBusyForTest(t, store, "acct_new", UnlimitedBusyFailFast, false, now.Add(time.Minute))
	got, err = store.UnlimitedBusySettingsFor(ctx, "acct_new")
	if err != nil || got.BusyBehavior != UnlimitedBusyFailFast || got.SlowLaneOverflow {
		t.Fatalf("after switch = %+v, %v", got, err)
	}
	// The table refuses slow-lane overflow without payg_overflow even past
	// the Go validation.
	if _, err := store.db.ExecContext(ctx, `INSERT INTO unlimited_busy_settings (account_id, busy_behavior, slow_lane_overflow, updated_at) VALUES ('acct_raw', 'wait', 1, 'x')`); err == nil {
		t.Fatal("CHECK must refuse slow_lane_overflow with wait")
	}
}

// TestUnlimitedPaygOverflowOnBusySlots: with payg_overflow and a request
// without X-Wait-For-Slot, a covered request past the open-hold ceiling is
// admitted as an ordinary prepaid hold, billed once at close, and never
// counted toward the plan (usage, slot ceiling).
func TestUnlimitedPaygOverflowOnBusySlots(t *testing.T) {
	store := openTestBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	ctx := context.Background()
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	subscribeAgentsForTest(t, store, "acct_ovf", 1, now)
	seedAdditionalPrepaidDeposit(t, store, "acct_ovf", "ovf-credits", 5_000_000, now)

	var holds []RoutedHold
	for i := 0; i < UnlimitedSlotsPerSeat*2; i++ {
		h, err := admitOverflowTest(t, store, "acct_ovf", fmt.Sprintf("req_fill_%d", i), unlimitedTestModel, true, false, now)
		if err != nil || !h.UnlimitedApplied || h.BillingMode != "" {
			t.Fatalf("fill %d: %+v %v", i, h, err)
		}
		if h.UnlimitedBusyBehavior != UnlimitedBusyWait {
			t.Fatalf("unlimited admit must report the busy behavior: %q", h.UnlimitedBusyBehavior)
		}
		holds = append(holds, h)
	}

	// Default (wait): busy refusal carries the behavior, no overflow even
	// with the flag.
	_, err := admitOverflowTest(t, store, "acct_ovf", "req_busy_wait", unlimitedTestModel, true, false, now)
	if !errors.Is(err, ErrUnlimitedSlotsBusy) || busyErr(t, err).BusyBehavior != UnlimitedBusyWait || busyErr(t, err).OverflowDeclined {
		t.Fatalf("wait busy = %v", err)
	}
	setBusyForTest(t, store, "acct_ovf", UnlimitedBusyFailFast, false, now)
	_, err = admitOverflowTest(t, store, "acct_ovf", "req_busy_ff", unlimitedTestModel, true, false, now)
	if !errors.Is(err, ErrUnlimitedSlotsBusy) || busyErr(t, err).BusyBehavior != UnlimitedBusyFailFast {
		t.Fatalf("fail_fast busy = %v", err)
	}

	setBusyForTest(t, store, "acct_ovf", UnlimitedBusyPaygOverflow, false, now)
	// An explicit X-Wait-For-Slot header (no overflow flag) keeps the
	// covered-request refusal.
	_, err = admitOverflowTest(t, store, "acct_ovf", "req_busy_hdr", unlimitedTestModel, false, false, now)
	if !errors.Is(err, ErrUnlimitedSlotsBusy) || busyErr(t, err).BusyBehavior != UnlimitedBusyPaygOverflow || busyErr(t, err).OverflowDeclined {
		t.Fatalf("explicit header busy = %v", err)
	}

	before, err := store.PrepaidBalanceFor(ctx, "acct_ovf")
	if err != nil {
		t.Fatal(err)
	}
	stBefore, err := store.GetUnlimitedStatus(ctx, "acct_ovf", now)
	if err != nil {
		t.Fatal(err)
	}
	ovf, err := admitOverflowTest(t, store, "acct_ovf", "req_ovf", unlimitedTestModel, true, false, now)
	if err != nil {
		t.Fatalf("overflow admit: %v", err)
	}
	if ovf.UnlimitedApplied || ovf.BillingMode != RoutedBillingModePaygOverflow || ovf.Funding != RoutedFundingPrepaid ||
		ovf.BoundCredits <= 0 || ovf.UnlimitedAgents != 0 || ovf.UnlimitedLane != "" || ovf.OfflineEligible ||
		ovf.UnlimitedBusyBehavior != UnlimitedBusyPaygOverflow {
		t.Fatalf("overflow hold = %+v", ovf)
	}
	if paygOverflowColumn(t, store, ovf.HoldID) != 1 {
		t.Fatal("overflow hold must be stored with payg_overflow = 1")
	}
	// Idempotency: the request id is taken; a replay conflicts.
	if _, err := admitOverflowTest(t, store, "acct_ovf", "req_ovf", unlimitedTestModel, true, false, now); !errors.Is(err, ErrRoutedHoldConflict) {
		t.Fatalf("overflow replay = %v, want conflict", err)
	}
	// The open overflow hold takes no Unlimited slot: still busy for a
	// covered request without overflow, and one freed Unlimited slot admits
	// a covered request under the plan while the overflow hold is open.
	if _, err := admitOverflowTest(t, store, "acct_ovf", "req_busy_again", unlimitedTestModel, false, false, now); !errors.Is(err, ErrUnlimitedSlotsBusy) {
		t.Fatalf("still busy = %v", err)
	}
	closeUnlimitedTest(t, store, holds[0].HoldID, 0, 0, 0, now.Add(time.Second))
	again, err := admitOverflowTest(t, store, "acct_ovf", "req_unl_again", unlimitedTestModel, true, false, now.Add(time.Second))
	if err != nil || !again.UnlimitedApplied || again.BillingMode != "" {
		t.Fatalf("freed slot must admit under the plan: %+v %v", again, err)
	}

	charge := closeUnlimitedTest(t, store, ovf.HoldID, 1_000, 0, 500, now.Add(2*time.Second))
	if charge.UnlimitedApplied || charge.GrossCredits <= 0 || charge.Funding != RoutedFundingPrepaid {
		t.Fatalf("overflow close must bill PAYG once: %+v", charge)
	}
	// A second close of the same hold never charges again.
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: ovf.HoldID, PromptTokens: 1_000, CompletionTokens: 500, SettleReason: "completed", Now: now.Add(3 * time.Second)}); err == nil {
		after, _ := store.PrepaidBalanceFor(ctx, "acct_ovf")
		if after.SpentCredits-before.SpentCredits != charge.GrossCredits {
			t.Fatalf("second close charged again: spent delta %d, charge %d", after.SpentCredits-before.SpentCredits, charge.GrossCredits)
		}
	}
	after, err := store.PrepaidBalanceFor(ctx, "acct_ovf")
	if err != nil || after.SpentCredits-before.SpentCredits != charge.GrossCredits {
		t.Fatalf("spent delta = %d, want %d (%v)", after.SpentCredits-before.SpentCredits, charge.GrossCredits, err)
	}
	stAfter, err := store.GetUnlimitedStatus(ctx, "acct_ovf", now.Add(3*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if stAfter.Requests != stBefore.Requests || stAfter.FairUseUnits != stBefore.FairUseUnits || stAfter.FairUseUnits24h != stBefore.FairUseUnits24h ||
		stAfter.PromptTokens != stBefore.PromptTokens || stAfter.CompletionTokens != stBefore.CompletionTokens {
		t.Fatalf("overflow usage leaked into the plan: before %+v after %+v", stBefore, stAfter)
	}

	page, err := ListRoutedActivity(ctx, store.db, "acct_ovf", ActivitySourceQuery{Since: now.Add(-time.Hour), Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	var labelled, unlabelled int
	for _, row := range page.Rows {
		switch {
		case row.RequestID == "req_ovf" && row.BillingMode == RoutedBillingModePaygOverflow && row.CostCredits != nil && *row.CostCredits == charge.GrossCredits:
			labelled++
		case row.RequestID != "req_ovf" && row.BillingMode == "":
			unlabelled++
		default:
			t.Fatalf("activity row %+v", row)
		}
	}
	if labelled != 1 || unlabelled == 0 {
		t.Fatalf("activity labelled=%d unlabelled=%d", labelled, unlabelled)
	}
}

func TestUnlimitedPaygOverflowInsufficientBalanceFallsBackTo429(t *testing.T) {
	store := openTestBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	// The deposit pays exactly the fee: no credits are left for overflow.
	subscribeAgentsForTest(t, store, "acct_poor", 1, now)
	setBusyForTest(t, store, "acct_poor", UnlimitedBusyPaygOverflow, true, now)
	for i := 0; i < UnlimitedSlotsPerSeat*2; i++ {
		if _, err := admitOverflowTest(t, store, "acct_poor", fmt.Sprintf("req_fill_%d", i), unlimitedTestModel, true, false, now); err != nil {
			t.Fatalf("fill %d: %v", i, err)
		}
	}
	_, err := admitOverflowTest(t, store, "acct_poor", "req_poor", unlimitedTestModel, true, false, now)
	be := busyErr(t, err)
	if !errors.Is(err, ErrUnlimitedSlotsBusy) || !be.OverflowDeclined || be.BusyBehavior != UnlimitedBusyPaygOverflow || errors.Is(err, ErrRoutedInsufficientPrepaid) {
		t.Fatalf("declined overflow = %v (%+v)", err, be)
	}
	// Nothing was written: the same request id is still free once the
	// balance covers it.
	seedAdditionalPrepaidDeposit(t, store, "acct_poor", "late-credits", 5_000_000, now)
	h, err := admitOverflowTest(t, store, "acct_poor", "req_poor", unlimitedTestModel, true, false, now)
	if err != nil || h.BillingMode != RoutedBillingModePaygOverflow {
		t.Fatalf("funded retry: %+v %v", h, err)
	}
}

// TestUnlimitedPaygOverflowGatewaySlotsFull: the gateway's full-slots hint
// overflows only with the opt-in; otherwise the request stays an Unlimited
// admit (the gateway then waits or fails fast as before).
func TestUnlimitedPaygOverflowGatewaySlotsFull(t *testing.T) {
	store := openTestBillingStore(t)
	enableUnlimitedSalesForTest(t, store)
	now := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	subscribeAgentsForTest(t, store, "acct_full", 1, now)
	seedAdditionalPrepaidDeposit(t, store, "acct_full", "full-credits", 5_000_000, now)

	h, err := admitOverflowTest(t, store, "acct_full", "req_hint_wait", unlimitedTestModel, true, true, now)
	if err != nil || !h.UnlimitedApplied || h.BillingMode != "" {
		t.Fatalf("hint without opt-in: %+v %v", h, err)
	}
	setBusyForTest(t, store, "acct_full", UnlimitedBusyPaygOverflow, false, now)
	h, err = admitOverflowTest(t, store, "acct_full", "req_hint_hdr", unlimitedTestModel, false, true, now)
	if err != nil || !h.UnlimitedApplied {
		t.Fatalf("hint without overflow flag (explicit header): %+v %v", h, err)
	}
	h, err = admitOverflowTest(t, store, "acct_full", "req_hint_ovf", unlimitedTestModel, true, true, now)
	if err != nil || h.UnlimitedApplied || h.BillingMode != RoutedBillingModePaygOverflow || h.BoundCredits <= 0 {
		t.Fatalf("hint with opt-in: %+v %v", h, err)
	}
	// A model the plan does not cover never becomes an overflow.
	h, err = admitOverflowTest(t, store, "acct_full", "req_other", "deepseek/deepseek-v4-pro", true, true, now)
	if err != nil || h.UnlimitedApplied || h.BillingMode != "" {
		t.Fatalf("uncovered model: %+v %v", h, err)
	}
	// An explicit allowance request never runs the plan check or overflow.
	if _, err := store.AdmitRoutedHold(context.Background(), RoutedHoldAdmission{
		AccountID: "acct_full", RequestID: "req_allow", Model: unlimitedTestModel, NormalizedModel: unlimitedTestModel,
		Funding: RoutedFundingAllowance, MaxPromptTokens: 2_000, MaxOutputTokens: 1_000,
		PromptRatePerMtok: 50_000, CompletionRateMtok: 250_000, GlobalMultiplierPPM: 1_000_000,
		UnlimitedOverflow: true, UnlimitedSlotsFull: true, Now: now,
	}); !errors.Is(err, ErrRoutedAllowanceExhausted) {
		t.Fatalf("allowance request = %v", err)
	}
}

// TestUnlimitedPaygOverflowSlowLane: slow-lane pacing overflows only with
// slow_lane_overflow, and the overflow never moves the pacing clock.
func TestUnlimitedPaygOverflowSlowLane(t *testing.T) {
	store := openTestBillingStore(t)
	slowLaneTestConfig(store)
	ctx := context.Background()
	t0 := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	subscribeAgentsForTest(t, store, "acct_slow_ovf", 1, t0)
	seedAdditionalPrepaidDeposit(t, store, "acct_slow_ovf", "slow-credits", 5_000_000, t0)

	h1, err := admitUnlimitedTest(t, store, "acct_slow_ovf", "req_s1", slowLaneModel, t0)
	if err != nil || !h1.UnlimitedApplied {
		t.Fatalf("h1: %+v %v", h1, err)
	}
	closeUnlimitedTest(t, store, h1.HoldID, 0, 0, 12_000, t0.Add(time.Second))
	at := t0.Add(2 * time.Second)

	// payg_overflow without the sub-toggle: paced as before.
	setBusyForTest(t, store, "acct_slow_ovf", UnlimitedBusyPaygOverflow, false, at)
	_, err = admitOverflowTest(t, store, "acct_slow_ovf", "req_paced", slowLaneModel, true, false, at)
	if got := paceWait(t, err); got != 1999*time.Second || busyErr(t, err).BusyBehavior != UnlimitedBusyPaygOverflow || busyErr(t, err).OverflowDeclined {
		t.Fatalf("paced without sub-toggle: %v", err)
	}
	stBefore, err := store.GetUnlimitedStatus(ctx, "acct_slow_ovf", at)
	if err != nil {
		t.Fatal(err)
	}

	setBusyForTest(t, store, "acct_slow_ovf", UnlimitedBusyPaygOverflow, true, at)
	// Explicit header: still paced.
	if _, err := admitOverflowTest(t, store, "acct_slow_ovf", "req_paced_hdr", slowLaneModel, false, false, at); !errors.Is(err, ErrUnlimitedPaced) {
		t.Fatalf("explicit header must stay paced: %v", err)
	}
	ovf, err := admitOverflowTest(t, store, "acct_slow_ovf", "req_slow_ovf", slowLaneModel, true, false, at)
	if err != nil || ovf.UnlimitedApplied || ovf.BillingMode != RoutedBillingModePaygOverflow || ovf.BoundCredits <= 0 {
		t.Fatalf("slow-lane overflow: %+v %v", ovf, err)
	}
	charge := closeUnlimitedTest(t, store, ovf.HoldID, 2_000, 0, 1_000, at.Add(time.Second))
	if charge.GrossCredits <= 0 || charge.UnlimitedApplied {
		t.Fatalf("slow-lane overflow close: %+v", charge)
	}
	stAfter, err := store.GetUnlimitedStatus(ctx, "acct_slow_ovf", at)
	if err != nil {
		t.Fatal(err)
	}
	if stAfter.NextAdmitUTC != stBefore.NextAdmitUTC || stAfter.FairUseUnits24h != stBefore.FairUseUnits24h || stAfter.Requests != stBefore.Requests {
		t.Fatalf("overflow moved the slow lane: before %+v after %+v", stBefore, stAfter)
	}
	// The covered request is still paced by the same clock.
	_, err = admitOverflowTest(t, store, "acct_slow_ovf", "req_paced_after", slowLaneModel, false, false, at.Add(2*time.Second))
	if got := paceWait(t, err); got != 1997*time.Second {
		t.Fatalf("pace after overflow = %s, want 1997s", got)
	}
}
