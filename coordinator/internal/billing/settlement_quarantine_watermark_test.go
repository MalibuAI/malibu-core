package billing

import (
	"context"
	"testing"
	"time"
)

// #355 P1.5 follow-up: the settlement quarantine sweeps are bounded by a persisted
// checked-through watermark, and credits the ledger writers change after
// their check are rechecked through a queue.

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

func recheckQueued(t *testing.T, store *Store, id int64) int64 {
	t.Helper()
	return scalar(t, store.db, `SELECT COUNT(*) FROM ledger_settlement_quarantine_recheck WHERE request_credit_id = ?`, id)
}

// A verified receipt that rewrites a checked credit queues it, and the next
// run rechecks it; a credit written by anything else is not re-read by the
// sweeps (they are bounded by the watermark).
func TestSettlementQuarantineWatermark_ReceiptRewriteQueues(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 7)
	cfg := immatureCfg()
	insertCreditWithOperator(t, store.db, "wm-receipt", "provider-a", start.Add(time.Hour), 500)
	insertCreditWithOperator(t, store.db, "wm-at-watermark", "provider-a", start.Add(2*time.Hour), 500)
	insertCreditWithOperator(t, store.db, "wm-unqueued-split", "provider-a", start.Add(3*time.Hour), 500)
	insertCreditWithOperator(t, store.db, "wm-unqueued-conflict", "provider-a", start.Add(4*time.Hour), 500)
	insertCreditWithOperator(t, store.db, "wm-top", "provider-a", start.Add(5*time.Hour), 500)
	if err := store.RunSettlement(ctx, cfg, start, end); err != nil {
		t.Fatal(err)
	}
	receipt, top := creditID(t, store, "wm-receipt"), creditID(t, store, "wm-top")
	if got := quarantineWatermark(t, store); got != top {
		t.Fatalf("watermark=%d want %d", got, top)
	}
	// The receipt's figures do not add up: 7 operator + 500 provider != 500.
	plan := verifiedReceiptCreditPlan{result: BilledRow{GrossCredits: 500, ProviderCredits: 500, OperatorCredits: 7, UsageSource: "provider_reported", FaultFlag: "none"}}
	for _, id := range []int64{receipt, top} {
		if ok, err := applyVerifiedReceiptCreditTx(ctx, store.db, id, plan); err != nil || !ok {
			t.Fatalf("apply receipt to %d: ok=%v err=%v", id, ok, err)
		}
		if got := recheckQueued(t, store, id); got != 1 {
			t.Fatalf("receipt rewrite of credit %d (at or below the watermark) queued %d rows, want 1", id, got)
		}
	}
	// A rewrite whose split adds up is queued too, passes, and leaves the queue.
	atWatermark := creditID(t, store, "wm-at-watermark")
	good := verifiedReceiptCreditPlan{result: BilledRow{GrossCredits: 500, ProviderCredits: 450, OperatorCredits: 50, UsageSource: "provider_reported", FaultFlag: "none"}}
	if ok, err := applyVerifiedReceiptCreditTx(ctx, store.db, atWatermark, good); err != nil || !ok || recheckQueued(t, store, atWatermark) != 1 {
		t.Fatalf("passing receipt rewrite: ok=%v err=%v queued=%d", ok, err, recheckQueued(t, store, atWatermark))
	}
	// Written outside the queueing writers: not queued, and not re-read.
	unqueuedSplit, unqueuedConflict := creditID(t, store, "wm-unqueued-split"), creditID(t, store, "wm-unqueued-conflict")
	if _, err := store.db.Exec(`UPDATE ledger_operator_credits SET operator_credits = 7 WHERE request_credit_id = ?`, unqueuedSplit); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE ledger_request_credits SET settlement_id = 999 WHERE id = ?`, unqueuedConflict); err != nil {
		t.Fatal(err)
	}
	if err := store.RunSettlement(ctx, cfg, start, end); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{receipt, top} {
		if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_request_credits WHERE id = ? AND quarantined = 1 AND quarantine_reason = 'operator_split_mismatch'`, id); got != 1 {
			t.Fatalf("queued credit %d not quarantined", id)
		}
	}
	for _, id := range []int64{unqueuedSplit, unqueuedConflict} {
		if got := scalar(t, store.db, `SELECT quarantined FROM ledger_request_credits WHERE id = ?`, id); got != 0 {
			t.Fatalf("unqueued credit %d at or below the watermark was re-read by a sweep", id)
		}
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_request_credits WHERE request_id = 'wm-at-watermark' AND quarantined = 0`); got != 1 {
		t.Fatal("untouched credit quarantined")
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_settlement_quarantine_recheck`); got != 0 {
		t.Fatalf("queue rows=%d after the run, want 0", got)
	}
}

// A queued credit left unsettled with a settlement link is quarantined as a
// conflicting settlement, like the sweep above the watermark would.
func TestSettlementQuarantineWatermark_QueuedConflictingLink(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 7)
	cfg := immatureCfg()
	insertCreditWithOperator(t, store.db, "wm-link", "provider-a", start.Add(time.Hour), 500)
	insertCreditWithOperator(t, store.db, "wm-link-later", "provider-a", end.Add(time.Hour), 500)
	if err := store.RunSettlement(ctx, cfg, end, end.AddDate(0, 0, 7)); err != nil {
		t.Fatal(err)
	}
	id, later := creditID(t, store, "wm-link"), creditID(t, store, "wm-link-later")
	for _, c := range []int64{id, later} {
		if _, err := store.db.Exec(`UPDATE ledger_request_credits SET settlement_id = 999 WHERE id = ?`, c); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.Exec(`INSERT INTO ledger_settlement_quarantine_recheck (request_credit_id) VALUES (?)`, c); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.RunSettlement(ctx, cfg, start, end); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, store.db, `SELECT quarantined FROM ledger_request_credits WHERE id = ?`, later); got != 0 {
		t.Fatal("older window's run quarantined a queued credit after its window end")
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_request_credits WHERE id = ? AND quarantined = 1 AND quarantine_reason = 'conflicting_settlement_id'`, id); got != 1 {
		t.Fatal("queued credit with a stray settlement link not quarantined")
	}
}

// A payout void releases its credits to settle again; it queues them, so a
// split that broke while they were settled is caught before they settle.
func TestSettlementQuarantineWatermark_PayoutVoidQueues(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 7)
	cfg := SettlementConfig{CadenceDays: 7, MinPayoutCredits: 500}
	insertCreditWithOperator(t, store.db, "wm-void", "provider-a", start.Add(time.Hour), 500)
	if err := store.RunSettlement(ctx, cfg, start, end); err != nil {
		t.Fatal(err)
	}
	id := creditID(t, store, "wm-void")
	payoutID := scalar(t, store.db, `SELECT id FROM ledger_payout_ready WHERE provider_id = 'provider-a'`)
	if _, err := store.db.Exec(`UPDATE ledger_operator_credits SET operator_credits = 7 WHERE request_credit_id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if got := recheckQueued(t, store, id); got != 0 {
		t.Fatalf("settled credit queued before the void: %d", got)
	}
	if out, err := voidPayout(t, store, payoutID); err != nil || !out.Voided {
		t.Fatalf("void: %+v err=%v", out, err)
	}
	if got := recheckQueued(t, store, id); got != 1 {
		t.Fatalf("released credit queued %d rows, want 1", got)
	}
	if err := store.RunSettlement(ctx, cfg, end, end.AddDate(0, 0, 7)); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_request_credits WHERE id = ? AND quarantined = 1 AND quarantine_reason = 'operator_split_mismatch' AND settled = 0`, id); got != 1 {
		t.Fatal("released credit with a broken split was not quarantined")
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_payout_ready WHERE status = 'ready'`); got != 0 {
		t.Fatalf("ready payout rows=%d want 0", got)
	}
}

// A payout claim whose source check fails unlinks its stray credits; it
// queues them, so they are rechecked before they settle.
func TestSettlementQuarantineWatermark_ClaimVoidQueues(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 7)
	cfg := SettlementConfig{CadenceDays: 7, MinPayoutCredits: 500}
	insertCreditWithOperator(t, store.db, "wm-paid", "provider-a", start.Add(time.Hour), 500)
	insertCreditWithOperator(t, store.db, "wm-stray", "provider-a", end.Add(time.Hour), 500)
	if err := store.RunSettlement(ctx, cfg, start, end); err != nil {
		t.Fatal(err)
	}
	payoutID := scalar(t, store.db, `SELECT id FROM ledger_payout_ready WHERE provider_id = 'provider-a'`)
	if err := store.RunSettlement(ctx, immatureCfg(), end, end.AddDate(0, 0, 7)); err != nil {
		t.Fatal(err)
	}
	stray := creditID(t, store, "wm-stray")
	if got := quarantineWatermark(t, store); got < stray {
		t.Fatalf("watermark=%d, want at least %d", got, stray)
	}
	// A stray link: unsettled, pointing at the payout, split broken.
	if _, err := store.db.Exec(`UPDATE ledger_request_credits SET settlement_id = ? WHERE id = ?`, payoutID, stray); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`UPDATE ledger_operator_credits SET operator_credits = 7 WHERE request_credit_id = ?`, stray); err != nil {
		t.Fatal(err)
	}
	if claimed, err := store.ClaimPayoutReady(ctx, payoutID, 500, "external-1", "USDC"); err != nil || claimed {
		t.Fatalf("claim: claimed=%v err=%v, want a failed source check", claimed, err)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_request_credits WHERE id = ? AND settlement_id IS NULL AND settled = 0`, stray); got != 1 {
		t.Fatal("claim void did not unlink the stray credit")
	}
	if got := recheckQueued(t, store, stray); got != 1 {
		t.Fatalf("unlinked credit queued %d rows, want 1", got)
	}
	if err := store.RunSettlement(ctx, cfg, end, end.AddDate(0, 0, 7)); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_request_credits WHERE id = ? AND quarantined = 1 AND quarantine_reason = 'operator_split_mismatch' AND settled = 0`, stray); got != 1 {
		t.Fatal("unlinked credit with a broken split was not quarantined")
	}
}

// A queued credit stamped after the window end waits for the run whose
// window reaches it.
func TestSettlementQuarantineWatermark_QueueHonoursWindowEnd(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 7)
	cfg := immatureCfg()
	insertCreditWithOperator(t, store.db, "wm-later", "provider-a", end.Add(time.Hour), 500)
	if err := store.RunSettlement(ctx, cfg, end, end.AddDate(0, 0, 7)); err != nil {
		t.Fatal(err)
	}
	id := creditID(t, store, "wm-later")
	plan := verifiedReceiptCreditPlan{result: BilledRow{GrossCredits: 500, ProviderCredits: 500, OperatorCredits: 7, UsageSource: "provider_reported", FaultFlag: "none"}}
	if ok, err := applyVerifiedReceiptCreditTx(ctx, store.db, id, plan); err != nil || !ok {
		t.Fatalf("apply receipt: ok=%v err=%v", ok, err)
	}
	if err := store.RunSettlement(ctx, cfg, start, end); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, store.db, `SELECT quarantined FROM ledger_request_credits WHERE id = ?`, id); got != 0 {
		t.Fatal("older window's run quarantined a credit after its window end")
	}
	if got := recheckQueued(t, store, id); got != 1 {
		t.Fatalf("credit after the window end left the queue (%d rows), want it kept", got)
	}
	if err := store.RunSettlement(ctx, cfg, end, end.AddDate(0, 0, 7)); err != nil {
		t.Fatal(err)
	}
	if got := scalar(t, store.db, `SELECT COUNT(*) FROM ledger_request_credits WHERE id = ? AND quarantined = 1 AND quarantine_reason = 'operator_split_mismatch'`, id); got != 1 {
		t.Fatal("its own window's run did not quarantine it")
	}
	if got := recheckQueued(t, store, id); got != 0 {
		t.Fatal("queue row kept after its window's run")
	}
}

// The watermark never moves back, even when the ledger's highest credits
// are gone (MAX(id) below it).
func TestSettlementQuarantineWatermark_NeverMovesBack(t *testing.T) {
	_, store := newRequestAndBillingStores(t)
	ctx := context.Background()
	start := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 7)
	insertCreditWithOperator(t, store.db, "wm-one", "provider-a", start.Add(time.Hour), 500)
	if _, err := store.db.Exec(`INSERT INTO ledger_settlement_quarantine_watermark (id, checked_through_credit_id, updated_at_utc) VALUES (1, 1000, 'x')`); err != nil {
		t.Fatal(err)
	}
	if err := store.RunSettlement(ctx, immatureCfg(), start, end); err != nil {
		t.Fatal(err)
	}
	if got := quarantineWatermark(t, store); got != 1000 {
		t.Fatalf("watermark=%d want 1000 (never moves back)", got)
	}
}

// A credit whose split a verified receipt breaks after its check never
// settles: the queue quarantines it before the eligible set is built.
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
	plan := verifiedReceiptCreditPlan{result: BilledRow{GrossCredits: 500, ProviderCredits: 500, OperatorCredits: 7, UsageSource: "provider_reported", FaultFlag: "none"}}
	if ok, err := applyVerifiedReceiptCreditTx(ctx, store.db, broken, plan); err != nil || !ok {
		t.Fatalf("apply receipt: ok=%v err=%v", ok, err)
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
