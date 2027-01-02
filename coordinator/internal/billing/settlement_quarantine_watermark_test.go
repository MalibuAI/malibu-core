package billing

import (
	"context"
	"testing"
	"time"
)

// #355 P1.5 follow-up: the settlement quarantine sweeps are bounded by a persisted
// checked-through watermark, and the split check still covers every credit
// the run settles.

func quarantineWatermark(t *testing.T, store *Store) int64 {
	t.Helper()
	return scalar(t, store.db, `SELECT COALESCE((SELECT checked_through_credit_id FROM ledger_settlement_quarantine_watermark WHERE id = 1), -1)`)
}

func creditID(t *testing.T, store *Store, requestID string) int64 {
	t.Helper()
	return scalar(t, store.db, `SELECT id FROM ledger_request_credits WHERE request_id = ?`, requestID)
}

// The watermark stops just below the first credit the run could not check
// (after the window end), and a later window's run moves it past.
func TestSettlementQuarantineWatermark_StopsBelowFirstUncheckedCredit(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 7)
	cfg := SettlementConfig{CadenceDays: 7, MinPayoutCredits: 1_000_000}
	insertCreditWithOperator(t, store.db, "wm-in-1", "provider-a", start.Add(time.Hour), 500)
	insertCreditWithOperator(t, store.db, "wm-in-2", "provider-a", start.Add(2*time.Hour), 500)
	insertCreditWithOperator(t, store.db, "wm-after", "provider-a", end.Add(time.Hour), 500)
	insertCreditWithOperator(t, store.db, "wm-in-late", "provider-a", start.Add(3*time.Hour), 500)

	if err := store.RunSettlement(ctx, cfg, start, end); err != nil {
		t.Fatal(err)
	}
	if got, want := quarantineWatermark(t, store), creditID(t, store, "wm-after")-1; got != want {
		t.Fatalf("watermark=%d want %d (just below the first credit after the window end)", got, want)
	}
	if err := store.RunSettlement(ctx, cfg, end, end.AddDate(0, 0, 7)); err != nil {
		t.Fatal(err)
	}
	if got, want := quarantineWatermark(t, store), creditID(t, store, "wm-in-late"); got != want {
		t.Fatalf("watermark=%d want %d (the largest credit id)", got, want)
	}
	// A run for the older window again never moves it back.
	if err := store.RunSettlement(ctx, cfg, start, end); err != nil {
		t.Fatal(err)
	}
	if got, want := quarantineWatermark(t, store), creditID(t, store, "wm-in-late"); got != want {
		t.Fatalf("watermark after older-window run=%d want %d (never moves back)", got, want)
	}
}

// A credit above the watermark is checked even when its ts_utc is old (a
// late insert), and a credit after the window end is checked by the later
// window's run.
func TestSettlementQuarantineWatermark_ChecksLateAndLaterCredits(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 7)
	cfg := SettlementConfig{CadenceDays: 7, MinPayoutCredits: 1_000_000}
	insertCreditWithOperator(t, store.db, "wm-ok", "provider-a", start.Add(time.Hour), 500)
	insertCreditWithRequest(t, store.db, "wm-next-window-no-split", "provider-a", end.Add(time.Hour), 500)
	if err := store.RunSettlement(ctx, cfg, start, end); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, store.db, `SELECT quarantined FROM ledger_request_credits WHERE request_id = 'wm-next-window-no-split'`); got != 0 {
		t.Fatalf("credit after the window end quarantined=%d by the older window's run, want 0", got)
	}
	// Recovery-style late insert: an old ts_utc, a new id.
	insertCreditWithRequest(t, store.db, "wm-late-no-split", "provider-a", start.Add(2*time.Hour), 500)
	if err := store.RunSettlement(ctx, cfg, start, end); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_request_credits WHERE request_id = 'wm-late-no-split' AND quarantined = 1 AND quarantine_reason = 'operator_split_mismatch'`); got != 1 {
		t.Fatalf("late insert below the window end was not quarantined (rows=%d)", got)
	}
	if err := store.RunSettlement(ctx, cfg, end, end.AddDate(0, 0, 7)); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_request_credits WHERE request_id = 'wm-next-window-no-split' AND quarantined = 1 AND quarantine_reason = 'operator_split_mismatch'`); got != 1 {
		t.Fatalf("later window's run did not quarantine its credit (rows=%d)", got)
	}
}

// The sweeps no longer re-read credits at or below the watermark: a credit
// put into the conflicting state after it was checked stays unquarantined,
// and it still never settles (it is not eligible: it has a settlement_id).
func TestSettlementQuarantineWatermark_SweepSkipsCheckedCredits(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 7)
	insertCreditWithOperator(t, store.db, "wm-checked", "provider-a", start.Add(time.Hour), 500)
	if err := store.RunSettlement(ctx, SettlementConfig{CadenceDays: 7, MinPayoutCredits: 1_000_000}, start, end); err != nil {
		t.Fatal(err)
	}
	id := creditID(t, store, "wm-checked")
	if got := quarantineWatermark(t, store); got != id {
		t.Fatalf("watermark=%d want %d", got, id)
	}
	if _, err := store.db.Exec(`UPDATE ledger_request_credits SET settlement_id = 999 WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if err := store.RunSettlement(ctx, SettlementConfig{CadenceDays: 7, MinPayoutCredits: 500}, start, end); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, store.db, `SELECT quarantined FROM ledger_request_credits WHERE id = ?`, id); got != 0 {
		t.Fatalf("credit at the watermark was re-read by the sweep (quarantined=%d)", got)
	}
	if got := scalar(t, store.db, `SELECT settled FROM ledger_request_credits WHERE id = ?`, id); got != 0 {
		t.Fatalf("conflicting credit settled=%d, want 0", got)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_payout_ready`); got != 0 {
		t.Fatalf("payout rows=%d want 0", got)
	}
}

// A credit whose split breaks after the sweep checked it is quarantined by
// the eligible-set check and never settles.
func TestSettlementQuarantineWatermark_EligibleSplitRecheck(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 7)
	insertCreditWithOperator(t, store.db, "wm-split-breaks", "provider-a", start.Add(time.Hour), 500)
	insertCreditWithOperator(t, store.db, "wm-split-ok", "provider-a", start.Add(2*time.Hour), 600)
	if err := store.RunSettlement(ctx, SettlementConfig{CadenceDays: 7, MinPayoutCredits: 1_000_000}, start, end); err != nil {
		t.Fatal(err)
	}
	broken := creditID(t, store, "wm-split-breaks")
	if got := quarantineWatermark(t, store); got < broken {
		t.Fatalf("watermark=%d, want at least %d", got, broken)
	}
	if _, err := store.db.Exec(`UPDATE ledger_operator_credits SET operator_credits = 7 WHERE request_credit_id = ?`, broken); err != nil {
		t.Fatal(err)
	}
	if err := store.RunSettlement(ctx, SettlementConfig{CadenceDays: 7, MinPayoutCredits: 500}, start, end); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_request_credits WHERE id = ? AND quarantined = 1 AND quarantine_reason = 'operator_split_mismatch' AND settled = 0 AND settlement_id IS NULL`, broken); got != 1 {
		t.Fatalf("broken split credit not quarantined and held back (rows=%d)", got)
	}
	if got := scalar(t, store.db, `SELECT provider_credits FROM ledger_payout_ready WHERE provider_id = 'provider-a'`); got != 600 {
		t.Fatalf("payout provider credits=%d want 600 (only the intact credit)", got)
	}
	if got := scalar(t, store.db, `SELECT source_credit_count FROM ledger_payout_ready WHERE provider_id = 'provider-a'`); got != 1 {
		t.Fatalf("payout source count=%d want 1", got)
	}
}

// A ts_utc no window end can reach (not a timestamp) does not hold the
// watermark back forever.
func TestSettlementQuarantineWatermark_UnreachableTimestampDoesNotBlock(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 7)
	insertCreditWithOperator(t, store.db, "wm-garbage-ts", "provider-a", start.Add(time.Hour), 500)
	id := creditID(t, store, "wm-garbage-ts")
	if _, err := store.db.Exec(`UPDATE ledger_request_credits SET ts_utc = 'not-a-time' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	insertCreditWithOperator(t, store.db, "wm-after-garbage", "provider-a", start.Add(2*time.Hour), 500)
	if err := store.RunSettlement(ctx, SettlementConfig{CadenceDays: 7, MinPayoutCredits: 1_000_000}, start, end); err != nil {
		t.Fatal(err)
	}
	if got, want := quarantineWatermark(t, store), creditID(t, store, "wm-after-garbage"); got != want {
		t.Fatalf("watermark=%d want %d", got, want)
	}
}
