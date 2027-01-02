package billing

import (
	"context"
	"testing"
	"time"
)

// #355 P1.5 follow-up: the settlement quarantine sweeps are bounded by a persisted
// checked-through watermark, and credits written after their check are
// rechecked through a trigger-fed queue.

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

// immatureCfg keeps every credit out of the eligible set, so only the
// quarantine sweeps and the recheck queue can quarantine one.
func immatureCfg() SettlementConfig {
	return SettlementConfig{CadenceDays: 7, MinPayoutCredits: 1, MinCreditAgeHours: 24 * 365 * 100}
}

// A credit above the watermark is checked even when its ts_utc is old (a
// late insert), and a credit after the window end is checked by the later
// window's run. None of these credits is eligible, so only the sweeps see
// them.
func TestSettlementQuarantineWatermark_ChecksLateAndLaterCredits(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 7)
	cfg := immatureCfg()
	insertCreditWithOperator(t, store.db, "wm-ok", "provider-a", start.Add(time.Hour), 500)
	insertCreditWithRequest(t, store.db, "wm-next-window-no-split", "provider-a", end.Add(time.Hour), 500)
	insertCreditWithOperator(t, store.db, "wm-next-window-conflict", "provider-a", end.Add(2*time.Hour), 500)
	if _, err := store.db.Exec(`UPDATE ledger_request_credits SET settlement_id = 999 WHERE request_id = 'wm-next-window-conflict'`); err != nil {
		t.Fatal(err)
	}
	if err := store.RunSettlement(ctx, cfg, start, end); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_request_credits WHERE request_id LIKE 'wm-next-window-%' AND quarantined = 1`); got != 0 {
		t.Fatalf("credits after the window end quarantined by the older window's run: %d, want 0", got)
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
		t.Fatalf("later window's run did not quarantine its split mismatch (rows=%d)", got)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_request_credits WHERE request_id = 'wm-next-window-conflict' AND quarantined = 1 AND quarantine_reason = 'conflicting_settlement_id'`); got != 1 {
		t.Fatalf("later window's run did not quarantine its conflicting credit (rows=%d)", got)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_request_credits WHERE request_id = 'wm-ok' AND quarantined = 0`); got != 1 {
		t.Fatalf("intact credit quarantined")
	}
}

// A credit at or below the watermark that is written after its check is
// queued by the triggers and rechecked by the next run; an unchanged one is
// not re-read.
func TestSettlementQuarantineWatermark_RecheckQueue(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 7)
	cfg := immatureCfg()
	insertCreditWithOperator(t, store.db, "wm-split-breaks", "provider-a", start.Add(time.Hour), 500)
	insertCreditWithOperator(t, store.db, "wm-conflict", "provider-a", start.Add(2*time.Hour), 500)
	insertCreditWithOperator(t, store.db, "wm-unqueued-conflict", "provider-a", start.Add(3*time.Hour), 500)
	insertCreditWithOperator(t, store.db, "wm-untouched", "provider-a", start.Add(4*time.Hour), 500)
	if err := store.RunSettlement(ctx, cfg, start, end); err != nil {
		t.Fatal(err)
	}
	if got, want := quarantineWatermark(t, store), creditID(t, store, "wm-untouched"); got != want {
		t.Fatalf("watermark=%d want %d", got, want)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_settlement_quarantine_recheck`); got != 0 {
		t.Fatalf("queue rows=%d after the run, want 0", got)
	}
	broken, conflict, unqueued := creditID(t, store, "wm-split-breaks"), creditID(t, store, "wm-conflict"), creditID(t, store, "wm-unqueued-conflict")
	if _, err := store.db.Exec(`UPDATE ledger_operator_credits SET operator_credits = 7 WHERE request_credit_id = ?`, broken); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE ledger_request_credits SET settlement_id = 999 WHERE id IN (?, ?)`, conflict, unqueued); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_settlement_quarantine_recheck WHERE request_credit_id IN (?, ?, ?)`, broken, conflict, unqueued); got != 3 {
		t.Fatalf("triggers queued %d of the 3 written credits", got)
	}
	// Taking one out of the queue shows the sweeps no longer re-read
	// credits at or below the watermark.
	if _, err := store.db.Exec(`DELETE FROM ledger_settlement_quarantine_recheck WHERE request_credit_id = ?`, unqueued); err != nil {
		t.Fatal(err)
	}
	if err := store.RunSettlement(ctx, cfg, start, end); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		id     int64
		reason string
	}{{broken, "operator_split_mismatch"}, {conflict, "conflicting_settlement_id"}} {
		if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_request_credits WHERE id = ? AND quarantined = 1 AND quarantine_reason = ? AND settled = 0`, c.id, c.reason); got != 1 {
			t.Fatalf("queued credit %d not quarantined as %s", c.id, c.reason)
		}
	}
	if got := scalar(t, store.db, `SELECT quarantined FROM ledger_request_credits WHERE id = ?`, unqueued); got != 0 {
		t.Fatalf("unqueued credit at the watermark was re-read by a sweep (quarantined=%d)", got)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_request_credits WHERE request_id = 'wm-untouched' AND quarantined = 0`); got != 1 {
		t.Fatal("untouched credit quarantined")
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_settlement_quarantine_recheck`); got != 0 {
		t.Fatalf("queue rows=%d after the run, want 0", got)
	}
}

// A credit whose split breaks after its check never settles: the queue
// quarantines it before the eligible set is built.
func TestSettlementQuarantineWatermark_ChangedSplitNeverSettles(t *testing.T) {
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

// New credits (above the watermark) and the run's own settling never fill
// the queue.
func TestSettlementQuarantineWatermark_QueueStaysEmptyOnNormalWrites(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 7)
	insertCreditWithOperator(t, store.db, "wm-a", "provider-a", start.Add(time.Hour), 500)
	if err := store.RunSettlement(ctx, SettlementConfig{CadenceDays: 7, MinPayoutCredits: 1_000_000}, start, end); err != nil {
		t.Fatal(err)
	}
	insertCreditWithOperator(t, store.db, "wm-b", "provider-a", start.Add(2*time.Hour), 600)
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_settlement_quarantine_recheck`); got != 0 {
		t.Fatalf("a new credit queued %d rows, want 0", got)
	}
	if err := store.RunSettlement(ctx, SettlementConfig{CadenceDays: 7, MinPayoutCredits: 500}, start, end); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_request_credits WHERE settled = 1`); got != 2 {
		t.Fatalf("settled credits=%d want 2", got)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_settlement_quarantine_recheck`); got != 0 {
		t.Fatalf("settling queued %d rows, want 0", got)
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
