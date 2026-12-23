package billing

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// requireAllowanceDayTotalsParity fails when any totals row differs from the
// six sums over the hot rows, and checks that the hot-path answer for each
// (account, day) equals the sums whether or not a row exists.
func requireAllowanceDayTotalsParity(t *testing.T, store *Store, keys ...[2]string) {
	t.Helper()
	ctx := context.Background()
	mismatches, err := store.VerifyAllowanceDayTotals(ctx, "")
	if err != nil {
		t.Fatalf("VerifyAllowanceDayTotals: %v", err)
	}
	if len(mismatches) != 0 {
		t.Fatalf("allowance day totals drifted from the sums: %+v", mismatches)
	}
	for _, k := range keys {
		sums, err := allowanceBalanceSums(ctx, store.db, k[0], k[1])
		if err != nil {
			t.Fatal(err)
		}
		_, spent, held, err := allowanceBalance(ctx, store.db, k[0], k[1])
		if err != nil {
			t.Fatal(err)
		}
		if spent != sums[0]+sums[2]+sums[4] || held != sums[1]+sums[3]+sums[5] {
			t.Fatalf("%v: balance spent=%d held=%d, sums %v", k, spent, held, sums)
		}
	}
}

func allowanceDayTotalsRowCount(t *testing.T, store *Store) int {
	t.Helper()
	var n int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM allowance_day_totals`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func routedAllowanceAdmission(acct, req, day string, tokens int64, now time.Time) RoutedHoldAdmission {
	return RoutedHoldAdmission{
		AccountID: acct, RequestID: req, Model: "m-adt", NormalizedModel: "m-adt",
		Funding: RoutedFundingAllowance, Day: day,
		MaxPromptTokens: tokens, PromptRatePerMtok: 1_000_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000,
		Now: now,
	}
}

// Every allowance lane keeps its totals row equal to the sums through admit,
// close, partial close, reopen, reaper, auto funding, a prepaid admit that
// must not count, and a request admitted just before 00:00 UTC that settles
// after it on the previous day's grant.
func TestAllowanceDayTotalsParityAcrossLanesAndMidnight(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	d0, d1 := "2026-12-06", "2026-12-07"
	beforeMidnight := time.Date(2026, 12, 6, 23, 59, 59, 0, time.UTC)
	afterMidnight := time.Date(2026, 12, 7, 0, 0, 1, 0, time.UTC)
	seedAllowanceGrant(t, store, "acct", d0, 10_000)
	seedAllowanceGrant(t, store, "acct", d1, 10_000)
	seedPrepaidAccount(t, store, "acct", 1_000_000)
	keys := [][2]string{{"acct", d0}, {"acct", d1}}

	// Routed allowance hold on d0: the admit seeds the row.
	h1, err := store.AdmitRoutedHold(ctx, routedAllowanceAdmission("acct", "r1", d0, 3_000, beforeMidnight))
	if err != nil {
		t.Fatal(err)
	}
	if n := allowanceDayTotalsRowCount(t, store); n != 1 {
		t.Fatalf("first allowance admit must seed exactly one row, got %d", n)
	}
	requireAllowanceDayTotalsParity(t, store, keys...)

	// Admitted after midnight with the gateway's reservation day d0: it
	// still counts against d0's grant, not d1's.
	h2, err := store.AdmitRoutedHold(ctx, routedAllowanceAdmission("acct", "r2", d0, 2_000, afterMidnight))
	if err != nil {
		t.Fatal(err)
	}
	if h2.Day != d0 {
		t.Fatalf("cross-midnight admit day=%s want %s", h2.Day, d0)
	}
	requireAllowanceDayTotalsParity(t, store, keys...)

	// Partial close (real usage below bound) and full close.
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h1.HoldID, PromptTokens: 1_200, SettleReason: "complete", Now: afterMidnight}); err != nil {
		t.Fatal(err)
	}
	requireAllowanceDayTotalsParity(t, store, keys...)
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h2.HoldID, UseBound: true, SettleReason: "crash_recovery", Now: afterMidnight}); err != nil {
		t.Fatal(err)
	}
	// An idempotent close retry writes nothing new.
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h2.HoldID, UseBound: true, SettleReason: "crash_recovery", Now: afterMidnight}); err != nil {
		t.Fatal(err)
	}
	requireAllowanceDayTotalsParity(t, store, keys...)

	// d1: auto funding picks the allowance; a prepaid hold must not count.
	h3, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct", RequestID: "r3", Model: "m-adt", NormalizedModel: "m-adt", Funding: RoutedFundingAuto, Day: d1,
		MaxPromptTokens: 4_000, PromptRatePerMtok: 1_000_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000, Now: afterMidnight,
	})
	if err != nil || h3.Funding != RoutedFundingAllowance {
		t.Fatalf("auto admit %+v err=%v", h3, err)
	}
	hp, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct", RequestID: "rp", Model: "m-adt", NormalizedModel: "m-adt", Funding: RoutedFundingPrepaid, Day: d1,
		MaxPromptTokens: 500, PromptRatePerMtok: 1_000_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000, Now: afterMidnight,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: hp.HoldID, UseBound: true, SettleReason: "complete", Now: afterMidnight}); err != nil {
		t.Fatal(err)
	}
	requireAllowanceDayTotalsParity(t, store, keys...)

	// Local allowance lane: admit, close, retry (reopen), close again.
	if d, err := store.AdmitAllowance(ctx, AllowanceAdmission{AccountID: "acct", RequestID: "l1", Model: "m", BoundCredits: 700, Day: d1, Now: afterMidnight}); err != nil || d.Funding != AllowanceFundingAllowance {
		t.Fatalf("local admit %+v err=%v", d, err)
	}
	requireAllowanceDayTotalsParity(t, store, keys...)
	if err := store.CloseAllowanceReservation(ctx, "acct", "l1", afterMidnight); err != nil {
		t.Fatal(err)
	}
	requireAllowanceDayTotalsParity(t, store, keys...)
	if _, err := store.AdmitAllowance(ctx, AllowanceAdmission{AccountID: "acct", RequestID: "l1", Model: "m", BoundCredits: 300, Day: d1, Now: afterMidnight}); err != nil {
		t.Fatal(err)
	}
	requireAllowanceDayTotalsParity(t, store, keys...)

	// The hold of a process that is gone is reaped.
	if _, err := store.db.ExecContext(ctx, `UPDATE allowance_reservations SET process_epoch = 'gone' WHERE request_id = 'l1'`); err != nil {
		t.Fatal(err)
	}
	if n, err := store.ReapAllowanceReservations(ctx, afterMidnight.Add(time.Hour), time.Minute); err != nil || n != 1 {
		t.Fatalf("reap n=%d err=%v", n, err)
	}
	requireAllowanceDayTotalsParity(t, store, keys...)

	// The routed stale-hold path closes h3 by its bound.
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h3.HoldID, UseBound: true, SettleReason: "stale_hold_reaper", Now: afterMidnight.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	requireAllowanceDayTotalsParity(t, store, keys...)

	// The cached answer still matches what the admit decides on.
	status, err := store.AllowanceStatusFor(ctx, "acct", afterMidnight)
	if err != nil {
		t.Fatal(err)
	}
	sums, err := allowanceBalanceSums(ctx, store.db, "acct", d1)
	if err != nil {
		t.Fatal(err)
	}
	if status.SpentCredits != sums[0]+sums[2]+sums[4] || status.HeldCredits != sums[1]+sums[3]+sums[5] {
		t.Fatalf("status %+v vs sums %v", status, sums)
	}
	if status.SpentCredits == 0 {
		t.Fatalf("expected d1 spend, got %+v", status)
	}
}

// Media holds and charges, and a delete of an allowance charge (what a
// future retention pass would do), keep parity: the delete trigger takes the
// charge back out of its day, as the sum would.
func TestAllowanceDayTotalsMediaAndDeletes(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	day := "2026-12-06"
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	seedAllowanceGrant(t, store, "acct", day, 10_000)
	if _, err := store.AdmitRoutedHold(ctx, routedAllowanceAdmission("acct", "seed", day, 10, now)); err != nil {
		t.Fatal(err)
	}
	mustExec := func(q string, args ...any) {
		t.Helper()
		if _, err := store.db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustExec(`INSERT INTO media_holds (hold_id, account_id, request_id, model, kind, size, funding, day, max_units, unit_credits, bound_credits, rate_card_sha256, status, created_at)
VALUES ('mh1', 'acct', 'm1', 'img', 'image', '1024x1024', 'allowance', ?, 4, 100, 400, 'x', 'active', ?)`, day, now.Format(time.RFC3339Nano))
	requireAllowanceDayTotalsParity(t, store, [2]string{"acct", day})
	mustExec(`UPDATE media_holds SET status = 'closed', closed_at = ? WHERE hold_id = 'mh1'`, now.Format(time.RFC3339Nano))
	mustExec(`INSERT INTO media_billing_charges (hold_id, request_id, account_id, model, kind, size, funding, day, held_units, billed_units, unit_credits, bound_credits, gross_credits, refunded_credits, operator_credits, outcome, charged_at)
VALUES ('mh1', 'm1', 'acct', 'img', 'image', '1024x1024', 'allowance', ?, 4, 3, 100, 400, 300, 100, 300, 'succeeded', ?)`, day, now.Format(time.RFC3339Nano))
	requireAllowanceDayTotalsParity(t, store, [2]string{"acct", day})
	_, spent, held, err := allowanceBalance(ctx, store.db, "acct", day)
	if err != nil || spent != 300 || held != 10 {
		t.Fatalf("spent=%d held=%d err=%v", spent, held, err)
	}

	// Simulate a retention delete of closed holds and of a charge: closed
	// holds add nothing; the charge leaves its day.
	mustExec(`DELETE FROM media_holds WHERE status = 'closed'`)
	mustExec(`DROP TRIGGER media_billing_charges_no_delete`)
	mustExec(`DELETE FROM media_billing_charges WHERE hold_id = 'mh1'`)
	requireAllowanceDayTotalsParity(t, store, [2]string{"acct", day})
	if _, spent, _, _ := allowanceBalance(ctx, store.db, "acct", day); spent != 0 {
		t.Fatalf("spent after delete=%d", spent)
	}
}

// Upgrading an existing database installs the triggers without summing
// history: no totals row is built at boot, and the first admit of the day
// seeds an exact row from rows written before the triggers existed.
func TestAllowanceDayTotalsUpgradeIsLazyAndExact(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	day := "2026-12-06"
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	seedAllowanceGrant(t, store, "acct", day, 1_000_000_000)

	// An older binary wrote history with no triggers in place.
	if _, err := store.db.ExecContext(ctx, `DROP TRIGGER adt1_rbc_ins`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `DROP TRIGGER adt1_rh_ins`); err != nil {
		t.Fatal(err)
	}
	const historic = 2_000
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < historic; i++ {
		funding := "allowance"
		if i%4 == 0 {
			funding = "prepaid"
		}
		if _, err := tx.ExecContext(ctx, `
INSERT INTO routed_billing_charges (hold_id, request_id, account_id, model, normalized_model, funding, day,
    prompt_tokens, completion_tokens, prompt_rate_per_mtok, completion_rate_per_mtok, global_multiplier_ppm,
    gross_credits, operator_credits, settle_reason, charged_at)
VALUES (?, ?, 'acct', 'm', 'm', ?, ?, 10, 0, 1000000, 1000000, 1000000, ?, ?, 'complete', ?)`,
			fmt.Sprintf("hh%d", i), fmt.Sprintf("hr%d", i), funding, day, int64(i+1), int64(i+1), now.Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// Any leftover cached row is stale now.
	if _, err := store.db.ExecContext(ctx, `INSERT INTO allowance_day_totals (account_id, day, seeded_at_utc) VALUES ('acct', ?, 'stale')
ON CONFLICT(account_id, day) DO UPDATE SET routed_spent_credits = 0, seeded_at_utc = 'stale'`, day); err != nil {
		t.Fatal(err)
	}

	// Boot of the new binary: missing triggers clear the cache, O(totals).
	if err := store.ensureAllowanceDayTotals(ctx); err != nil {
		t.Fatal(err)
	}
	if n := allowanceDayTotalsRowCount(t, store); n != 0 {
		t.Fatalf("boot must not build totals rows, got %d", n)
	}
	present, err := installedPrepaidLedgerTriggers(ctx, store.db, allowanceDayTotalsTriggers())
	if err != nil || present != len(allowanceDayTotalsTriggers()) {
		t.Fatalf("triggers present=%d err=%v", present, err)
	}

	before := AllowanceDayTotalsCounters()
	if _, err := store.AdmitRoutedHold(ctx, routedAllowanceAdmission("acct", "new1", day, 5, now)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AdmitRoutedHold(ctx, routedAllowanceAdmission("acct", "new2", day, 5, now)); err != nil {
		t.Fatal(err)
	}
	after := AllowanceDayTotalsCounters()
	if after.Seeds-before.Seeds != 1 {
		t.Fatalf("seeds=%d want 1", after.Seeds-before.Seeds)
	}
	if after.Hits-before.Hits < 1 {
		t.Fatalf("second admit must read the cached row")
	}
	requireAllowanceDayTotalsParity(t, store, [2]string{"acct", day})
	var want int64
	for i := 0; i < historic; i++ {
		if i%4 != 0 {
			want += int64(i + 1)
		}
	}
	if _, spent, held, _ := allowanceBalance(ctx, store.db, "acct", day); spent != want || held != 10 {
		t.Fatalf("spent=%d want %d held=%d", spent, want, held)
	}
}

// An operator rebuild request, or a version change, reinstalls the triggers
// and clears the cache; a second boot with everything in place changes
// nothing.
func TestAllowanceDayTotalsForceRebuildAndIdempotentBoot(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	day := "2026-12-06"
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	seedAllowanceGrant(t, store, "acct", day, 10_000)
	if _, err := store.AdmitRoutedHold(ctx, routedAllowanceAdmission("acct", "r1", day, 10, now)); err != nil {
		t.Fatal(err)
	}
	if err := store.ensureAllowanceDayTotals(ctx); err != nil {
		t.Fatal(err)
	}
	if n := allowanceDayTotalsRowCount(t, store); n != 1 {
		t.Fatalf("idempotent boot must keep rows, got %d", n)
	}
	if _, err := store.db.ExecContext(ctx, `INSERT INTO allowance_day_totals_meta (name, value) VALUES ('force_rebuild', 1)`); err != nil {
		t.Fatal(err)
	}
	if err := store.ensureAllowanceDayTotals(ctx); err != nil {
		t.Fatal(err)
	}
	if n := allowanceDayTotalsRowCount(t, store); n != 0 {
		t.Fatalf("force_rebuild must clear rows, got %d", n)
	}
	var force int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM allowance_day_totals_meta WHERE name = 'force_rebuild'`).Scan(&force); err != nil || force != 0 {
		t.Fatalf("force_rebuild left set: %d %v", force, err)
	}
	requireAllowanceDayTotalsParity(t, store, [2]string{"acct", day})
}

// Read paths never write, and pruning removes only days past the keep
// window; a pruned day falls back to the exact sums.
func TestAllowanceDayTotalsReadPathAndPrune(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	old, today := "2026-12-01", "2026-12-06"
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	seedAllowanceGrant(t, store, "acct", old, 10_000)
	seedAllowanceGrant(t, store, "acct", today, 10_000)
	if _, err := store.AllowanceStatusFor(ctx, "acct", now); err != nil {
		t.Fatal(err)
	}
	if n := allowanceDayTotalsRowCount(t, store); n != 0 {
		t.Fatalf("read path seeded %d rows", n)
	}
	for _, d := range []string{old, today} {
		if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
			_, _, _, err := allowanceBalanceTx(ctx, conn, "acct", d, now)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	if n := allowanceDayTotalsRowCount(t, store); n != 2 {
		t.Fatalf("rows=%d want 2", n)
	}
	n, err := store.PruneAllowanceDayTotals(ctx, now, 100)
	if err != nil || n != 1 {
		t.Fatalf("prune n=%d err=%v", n, err)
	}
	var left string
	if err := store.db.QueryRow(`SELECT day FROM allowance_day_totals`).Scan(&left); err != nil || left != today {
		t.Fatalf("kept %q err=%v", left, err)
	}
	requireAllowanceDayTotalsParity(t, store, [2]string{"acct", old}, [2]string{"acct", today})
}

// No grant, no row: accounts without an allowance never grow the table.
func TestAllowanceDayTotalsNoGrantNoRow(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "payer", 1_000_000)
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "payer", RequestID: "p1", Model: "m", NormalizedModel: "m", Funding: RoutedFundingAuto,
		MaxPromptTokens: 10, PromptRatePerMtok: 1_000_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000, Now: now,
	}); err != nil {
		t.Fatal(err)
	}
	if n := allowanceDayTotalsRowCount(t, store); n != 0 {
		t.Fatalf("rows=%d want 0", n)
	}
}

// The keep window covers every day an admit can read: today, yesterday
// (admissionDay) and a late admit up to routedLateAdmitClockPast back.
func TestAllowanceDayTotalsKeepWindowCoversAdmitDays(t *testing.T) {
	keep := time.Duration(allowanceDayTotalsKeepDays) * 24 * time.Hour
	if keep < 24*time.Hour+routedLateAdmitClockPast {
		t.Fatalf("keep window %s shorter than yesterday plus late-admit reach %s", keep, routedLateAdmitClockPast)
	}
}

// A trigger whose body differs from this binary's (edited without a version
// bump, or by hand) is reinstalled at boot and the cache cleared.
func TestAllowanceDayTotalsReinstallsChangedTriggerBody(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	day := "2026-12-06"
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	seedAllowanceGrant(t, store, "acct", day, 10_000)
	if _, err := store.AdmitRoutedHold(ctx, routedAllowanceAdmission("acct", "r1", day, 10, now)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `DROP TRIGGER adt1_rh_ins;
CREATE TRIGGER adt1_rh_ins AFTER INSERT ON routed_holds FOR EACH ROW BEGIN SELECT 1; END`); err != nil {
		t.Fatal(err)
	}
	if err := store.ensureAllowanceDayTotals(ctx); err != nil {
		t.Fatal(err)
	}
	if n := allowanceDayTotalsRowCount(t, store); n != 0 {
		t.Fatalf("changed trigger body must clear the cache, rows=%d", n)
	}
	n, err := matchingAllowanceDayTotalsTriggers(ctx, store.db, allowanceDayTotalsTriggers())
	if err != nil || n != len(allowanceDayTotalsTriggers()) {
		t.Fatalf("matching triggers=%d err=%v", n, err)
	}
	if _, err := store.AdmitRoutedHold(ctx, routedAllowanceAdmission("acct", "r2", day, 10, now)); err != nil {
		t.Fatal(err)
	}
	requireAllowanceDayTotalsParity(t, store, [2]string{"acct", day})
}

// The real routed_billing_charges rebuild migration reinstalls the triggers
// and clears the cache in its own transaction, so charges written right
// after it are counted.
func TestAllowanceDayTotalsRoutedChargesRebuildKeepsParity(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	day := "2026-12-06"
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	seedAllowanceGrant(t, store, "acct", day, 10_000)
	h, err := store.AdmitRoutedHold(ctx, routedAllowanceAdmission("acct", "r1", day, 100, now))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h.HoldID, UseBound: true, SettleReason: "complete", Now: now}); err != nil {
		t.Fatal(err)
	}
	// Make the stored DDL look pre-migration so the rebuild runs, without
	// changing the table's shape.
	if _, err := store.db.ExecContext(ctx, `PRAGMA writable_schema = ON`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE sqlite_master SET sql = replace(sql, 'cached_prompt_tokens >= 0 AND cached_prompt_tokens <= prompt_tokens', 'cached_prompt_tokens >= 0') WHERE type = 'table' AND name = 'routed_billing_charges'`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `PRAGMA writable_schema = OFF`); err != nil {
		t.Fatal(err)
	}
	if err := store.migrateRoutedBillingChargesCacheSchema(ctx); err != nil {
		t.Fatal(err)
	}
	// Checked straight after the rebuild's own transaction, before any
	// later migrate step could reinstall anything.
	if n := allowanceDayTotalsRowCount(t, store); n != 0 {
		t.Fatalf("rebuild must clear the cache, rows=%d", n)
	}
	n, err := matchingAllowanceDayTotalsTriggers(ctx, store.db, allowanceDayTotalsTriggers())
	if err != nil || n != len(allowanceDayTotalsTriggers()) {
		t.Fatalf("rebuild must reinstall triggers in its transaction: %d err=%v", n, err)
	}
	// The rest of boot restores the columns added after the rebuilt shape.
	if err := store.migrate(ctx); err != nil {
		t.Fatal(err)
	}
	// Seed, then a charge lands on the rebuilt table: still counted.
	h2, err := store.AdmitRoutedHold(ctx, routedAllowanceAdmission("acct", "r2", day, 50, now))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h2.HoldID, UseBound: true, SettleReason: "complete", Now: now}); err != nil {
		t.Fatal(err)
	}
	requireAllowanceDayTotalsParity(t, store, [2]string{"acct", day})
	if _, spent, _, _ := allowanceBalance(ctx, store.db, "acct", day); spent != 150 {
		t.Fatalf("spent=%d want 150", spent)
	}
}

// A row moved to another account or day leaves its old key and lands on
// its new one (no production path does this today; this guards the
// UPDATE trigger for future code).
func TestAllowanceDayTotalsRowMovesAccountAndDay(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	d0, d1 := "2026-12-06", "2026-12-07"
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	for _, acct := range []string{"a", "b"} {
		for _, d := range []string{d0, d1} {
			seedAllowanceGrant(t, store, acct, d, 10_000)
		}
	}
	if _, err := store.AdmitRoutedHold(ctx, routedAllowanceAdmission("a", "r1", d0, 100, now)); err != nil {
		t.Fatal(err)
	}
	for _, k := range [][2]string{{"a", d1}, {"b", d0}, {"b", d1}} {
		if err := store.withImmediateTx(ctx, func(conn *sql.Conn) error {
			_, _, _, err := allowanceBalanceTx(ctx, conn, k[0], k[1], now)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	keys := [][2]string{{"a", d0}, {"a", d1}, {"b", d0}, {"b", d1}}
	if _, err := store.db.ExecContext(ctx, `UPDATE routed_holds SET day = ? WHERE request_id = 'r1'`, d1); err != nil {
		t.Fatal(err)
	}
	requireAllowanceDayTotalsParity(t, store, keys...)
	if _, err := store.db.ExecContext(ctx, `UPDATE routed_holds SET account_id = 'b', day = ? WHERE request_id = 'r1'`, d0); err != nil {
		t.Fatal(err)
	}
	requireAllowanceDayTotalsParity(t, store, keys...)
	if _, _, held, _ := allowanceBalance(ctx, store.db, "b", d0); held != 100 {
		t.Fatalf("b/%s held=%d want 100", d0, held)
	}
	if _, _, held, _ := allowanceBalance(ctx, store.db, "a", d0); held != 0 {
		t.Fatalf("a/%s held=%d want 0", d0, held)
	}
}

// The totals stay exact only if every change to a source table fires its
// AFTER triggers in the same transaction. Two SQL forms would break that:
// REPLACE conflict resolution (its implicit delete fires no DELETE trigger
// while recursive_triggers is off) and a table rebuild (DROP TABLE drops the
// table's triggers). This scans every non-test coordinator source for either
// on the five source tables. The one known rebuild,
// migrateRoutedBillingChargesCacheSchema, reinstalls the triggers in its own
// transaction (TestAllowanceDayTotalsRoutedChargesRebuildKeepsParity); a new
// one must do the same and be added here.
func TestAllowanceDayTotalsSourceTablesHaveNoReplaceOrUnguardedRebuild(t *testing.T) {
	tables := strings.Join(allowanceDayTotalsSourceTables, "|")
	replace := regexp.MustCompile(`(?is)\bREPLACE\s+INTO\s+["\x60]?(` + tables + `)\b`)
	rebuild := regexp.MustCompile(`(?is)(DROP\s+TABLE\s+(IF\s+EXISTS\s+)?["\x60]?(` + tables + `)\b|ALTER\s+TABLE\s+["\x60]?(` + tables + `)["\x60]?\s+RENAME|RENAME\s+TO\s+["\x60]?(` + tables + `)\b)`)
	allowedRebuild := map[string]bool{filepath.Join("..", "billing", "routed_billing.go"): true}
	scanned := 0
	for _, root := range []string{"..", filepath.Join("..", "..", "cmd")} {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			scanned++
			for _, m := range replace.FindAllIndex(src, -1) {
				t.Errorf("%s:%d: REPLACE on an allowance day-totals source table skips its DELETE trigger; use INSERT ... ON CONFLICT DO UPDATE",
					path, 1+strings.Count(string(src[:m[0]]), "\n"))
			}
			if !allowedRebuild[filepath.Clean(path)] {
				for _, m := range rebuild.FindAllIndex(src, -1) {
					t.Errorf("%s:%d: rebuild of an allowance day-totals source table drops its triggers; reinstall them in the same transaction (reinstallAllowanceDayTotalsIfPresentTx) and allow-list it here",
						path, 1+strings.Count(string(src[:m[0]]), "\n"))
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if scanned < 100 {
		t.Fatalf("scanned only %d files: wrong root?", scanned)
	}
}

// No source table declares ON CONFLICT REPLACE in its schema either (a
// constraint-level REPLACE behaves like REPLACE INTO for every plain INSERT).
func TestAllowanceDayTotalsSourceTablesHaveNoReplaceConstraint(t *testing.T) {
	store := openTestBillingStore(t)
	for _, table := range allowanceDayTotalsSourceTables {
		var ddl string
		if err := store.db.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'table' AND name = ?`, table).Scan(&ddl); err != nil {
			t.Fatal(err)
		}
		if regexp.MustCompile(`(?i)ON\s+CONFLICT\s+REPLACE`).MatchString(ddl) {
			t.Fatalf("%s declares ON CONFLICT REPLACE", table)
		}
	}
	var recursive int
	if err := store.db.QueryRow(`PRAGMA recursive_triggers`).Scan(&recursive); err != nil {
		t.Fatal(err)
	}
	t.Logf("recursive_triggers=%d (the totals do not depend on it: no REPLACE reaches a source table)", recursive)
}

// Seeding on a conn with no transaction open (autocommit) is still exact:
// the INSERT ... SELECT is its own write transaction and reads the newest
// state under the write lock.
func TestAllowanceDayTotalsSeedOutsideTransactionIsExact(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	day := "2026-12-06"
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	seedAllowanceGrant(t, store, "acct", day, 10_000)
	h, err := store.AdmitRoutedHold(ctx, routedAllowanceAdmission("acct", "r1", day, 120, now))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h.HoldID, PromptTokens: 80, SettleReason: "complete", Now: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `DELETE FROM allowance_day_totals`); err != nil {
		t.Fatal(err)
	}
	conn, err := store.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, spent, held, err := allowanceBalanceTx(ctx, conn, "acct", day, now)
	// Return the conn before the checks below take one from the pool.
	_ = conn.Close()
	if err != nil {
		t.Fatal(err)
	}
	if spent != 80 || held != 0 {
		t.Fatalf("spent=%d held=%d want 80/0", spent, held)
	}
	if n := allowanceDayTotalsRowCount(t, store); n != 1 {
		t.Fatalf("rows=%d want 1", n)
	}
	requireAllowanceDayTotalsParity(t, store, [2]string{"acct", day})
}
