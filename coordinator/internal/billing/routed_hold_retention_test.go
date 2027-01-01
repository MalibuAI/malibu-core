package billing

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// Routed hold retention (SPEC-005 §2.1d): closed, charged routed_holds rows
// past holds_retention_days go; every answer that read them reads the charge.

var holdRetentionOld = time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)

const holdRetentionHoldA = "rh_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func holdRetentionAdmit(t *testing.T, store *Store, account, request, holdID string, at time.Time) RoutedHold {
	t.Helper()
	h, err := store.AdmitRoutedHold(context.Background(), RoutedHoldAdmission{
		HoldID: holdID, AccountID: account, RequestID: request, Model: "m-late", NormalizedModel: "m-late",
		Funding: RoutedFundingPrepaid, MaxPromptTokens: 1_000, MaxOutputTokens: 1_000,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000, Now: at,
	})
	if err != nil {
		t.Fatalf("admit %s: %v", request, err)
	}
	return h
}

func holdRetentionClose(t *testing.T, store *Store, h RoutedHold, at time.Time) RoutedCharge {
	t.Helper()
	c, err := store.CloseRoutedHold(context.Background(), RoutedCloseInput{HoldID: h.HoldID, PromptTokens: 300, CompletionTokens: 200, Now: at})
	if err != nil {
		t.Fatalf("close %s: %v", h.RequestID, err)
	}
	return c
}

func holdCount(t *testing.T, store *Store, where string, args ...any) int {
	t.Helper()
	var n int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM routed_holds WHERE `+where, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// holdRetentionTestOptions is the default job with the routed_holds part
// turned on (it is off by default).
func holdRetentionTestOptions() RoutedRetentionOptions {
	o := routedRetentionTestOptions()
	o.HoldsEnabled = true
	return o
}

// holdRetentionPass runs one pass at now and fails on an error.
func holdRetentionPass(t *testing.T, store *Store, now time.Time) RoutedRetentionReport {
	t.Helper()
	store.now = func() time.Time { return now }
	report, err := NewRoutedRetention(store).RunPass(context.Background(), holdRetentionTestOptions())
	if err != nil || report.Status != RoutedRetentionStatusDone {
		t.Fatalf("pass: %+v err %v", report, err)
	}
	return report
}

// After its hold is deleted, a request_id or hold_id stays taken on every
// admission path, a late admit of it is settled, and a repeated close returns
// the stored charge.
func TestRoutedHoldRetentionReplayGuardsAfterPrune(t *testing.T) {
	store := openMediaTestStore(t)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "acct-hr", 10_000_000)
	seedPrepaidAccount(t, store, "acct-other", 10_000_000)
	old := holdRetentionOld
	pruned := holdRetentionAdmit(t, store, "acct-hr", "req-pruned", holdRetentionHoldA, old)
	charge := holdRetentionClose(t, store, pruned, old.Add(time.Second))
	// A seller recorded on a hold outlives it.
	sellerHold := holdRetentionAdmit(t, store, "acct-hr", "req-seller", "", old.Add(30*time.Second))
	seller := RoutedHoldSellerInput{HoldID: sellerHold.HoldID, SupplierOfferID: "offer-1", SellerAccountID: "seller-1", Now: old}
	if _, err := store.BindRoutedHoldSeller(ctx, seller); err != nil {
		t.Fatal(err)
	}
	holdRetentionClose(t, store, sellerHold, old.Add(31*time.Second))
	// The newest row is never deleted; give the table a younger one.
	newest := holdRetentionAdmit(t, store, "acct-hr", "req-newest", "", old.Add(time.Minute))
	holdRetentionClose(t, store, newest, old.Add(time.Minute+time.Second))

	now := old.Add(90 * 24 * time.Hour)
	report := holdRetentionPass(t, store, now)
	if report.HoldsDeletedRows != 2 || report.HoldsKeptRows != 1 || !report.HoldsCaughtUp {
		t.Fatalf("report %+v, want the two older holds deleted and the newest kept", report)
	}
	if holdCount(t, store, `request_id IN ('req-pruned', 'req-seller')`) != 0 || holdCount(t, store, `request_id = 'req-newest'`) != 1 {
		t.Fatal("wrong holds deleted")
	}
	var floor int64
	if err := store.db.QueryRow(`SELECT contract FROM billing_compat_floor WHERE id = 1`).Scan(&floor); err != nil || floor != billingCompatContractRoutedHoldRetention {
		t.Fatalf("compat floor after the first hold deletion = %d, %v", floor, err)
	}

	// Online admit: the same request_id, or the same caller hold_id.
	admit := RoutedHoldAdmission{
		AccountID: "acct-hr", RequestID: "req-pruned", Model: "m-late", NormalizedModel: "m-late",
		Funding: RoutedFundingPrepaid, MaxPromptTokens: 10, MaxOutputTokens: 10,
		PromptRatePerMtok: 1_000_000, CompletionRateMtok: 1_000_000, GlobalMultiplierPPM: 1_000_000, Now: now,
	}
	if _, err := store.AdmitRoutedHold(ctx, admit); !errors.Is(err, ErrRoutedHoldConflict) {
		t.Fatalf("re-admit of a pruned request_id: %v", err)
	}
	admit.RequestID, admit.HoldID = "req-fresh", holdRetentionHoldA
	if _, err := store.AdmitRoutedHold(ctx, admit); !errors.Is(err, ErrRoutedHoldConflict) {
		t.Fatalf("re-admit of a pruned hold_id: %v", err)
	}
	// Free access and media admissions of the same request_id.
	enableFreeAccessForTest(store, 200, 90_000)
	if _, err := admitFree(t, store, "acct-hr", "req-pruned", now); !errors.Is(err, ErrRoutedHoldConflict) {
		t.Fatalf("free access admit of a pruned request_id: %v", err)
	}
	if _, err := store.AdmitMediaHold(ctx, MediaHoldAdmission{
		AccountID: "acct-hr", RequestID: "req-pruned", Model: "img-model", Kind: "image",
		Size: "1024x1024", Quality: "standard", Units: 1, Funding: RoutedFundingPrepaid, Now: mediaTestNow,
	}); !errors.Is(err, ErrMediaHoldConflict) {
		t.Fatalf("media admit of a pruned request_id: %v", err)
	}
	if holdCount(t, store, `request_id IN ('req-pruned', 'req-fresh')`) != 0 {
		t.Fatal("a refused admission wrote a hold")
	}

	// Late admit: the same ids are settled; another account's are a conflict.
	late := lateAdmission("acct-hr", "req-pruned", holdRetentionHoldA, 100, 100)
	if _, err := store.LateAdmitRoutedHold(ctx, late); !errors.Is(err, ErrRoutedRequestAlreadySettled) {
		t.Fatalf("late admit of the pruned hold: %v", err)
	}
	late.HoldID = lateTestHoldB
	if _, err := store.LateAdmitRoutedHold(ctx, late); !errors.Is(err, ErrRoutedRequestAlreadySettled) {
		t.Fatalf("late admit of the pruned request under another hold: %v", err)
	}
	if _, err := store.LateAdmitRoutedHold(ctx, lateAdmission("acct-other", "req-pruned", lateTestHoldB, 100, 100)); !errors.Is(err, ErrRoutedHoldConflict) {
		t.Fatalf("late admit of another account's pruned request: %v", err)
	}
	if _, err := store.LateAdmitRoutedHold(ctx, lateAdmission("acct-hr", "req-other", holdRetentionHoldA, 100, 100)); !errors.Is(err, ErrRoutedHoldConflict) {
		t.Fatalf("late admit of a pruned hold_id for another request: %v", err)
	}
	if holdCount(t, store, `1`) != 1 {
		t.Fatal("a refused late admit wrote a hold")
	}

	// A repeated close returns the stored charge.
	again, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: holdRetentionHoldA, PromptTokens: 999, Now: now})
	if err != nil || again != charge {
		t.Fatalf("repeated close after prune = %+v, %v; want %+v", again, err, charge)
	}
	if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: "rh_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Now: now}); !errors.Is(err, ErrRoutedHoldNotFound) {
		t.Fatalf("close of an unknown hold: %v", err)
	}
	// The seller record answers as before; a pruned hold without one is charged.
	if got, err := store.BindRoutedHoldSeller(ctx, seller); err != nil || got.SellerAccountID != "seller-1" {
		t.Fatalf("repeated seller record after prune = %+v, %v", got, err)
	}
	if _, err := store.BindRoutedHoldSeller(ctx, RoutedHoldSellerInput{HoldID: holdRetentionHoldA, SupplierOfferID: "offer-1", SellerAccountID: "seller-1", Now: now}); !errors.Is(err, ErrRoutedHoldConflict) {
		t.Fatalf("seller record on a pruned, charged hold: %v", err)
	}
}

// Active, chargeless, key-referenced, young and recently closed holds stay;
// the money views read the same after a prune.
func TestRoutedHoldRetentionKeepsWhatIsStillRead(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "acct-hr", 10_000_000)
	old := holdRetentionOld
	now := old.Add(90 * 24 * time.Hour)
	for i := 0; i < 3; i++ {
		h := holdRetentionAdmit(t, store, "acct-hr", fmt.Sprintf("old-%d", i), "", old.Add(time.Duration(i)*time.Second))
		holdRetentionClose(t, store, h, old.Add(time.Duration(i)*time.Second+time.Millisecond))
	}
	holdRetentionAdmit(t, store, "acct-hr", "active", "", old.Add(time.Minute))
	chargeless := holdRetentionAdmit(t, store, "acct-hr", "chargeless", "", old.Add(2*time.Minute))
	if _, err := store.db.Exec(`UPDATE routed_holds SET status = 'closed', closed_at = ? WHERE hold_id = ?`, sqliteTimeText(old.Add(3*time.Minute)), chargeless.HoldID); err != nil {
		t.Fatal(err)
	}
	keyed := holdRetentionAdmit(t, store, "acct-hr", "keyed", "", old.Add(4*time.Minute))
	holdRetentionClose(t, store, keyed, old.Add(5*time.Minute))
	if _, err := store.db.Exec(`INSERT OR REPLACE INTO prepaid_request_keys (account_id, request_id, key_id, epoch_unix_ns, created_unix_ns) VALUES ('acct-hr', 'keyed', 'k', 0, ?)`, now.Add(-time.Hour).UnixNano()); err != nil {
		t.Fatal(err)
	}
	lateClosed := holdRetentionAdmit(t, store, "acct-hr", "late-closed", "", old.Add(6*time.Minute))
	holdRetentionClose(t, store, lateClosed, now.Add(-30*24*time.Hour))
	young := holdRetentionAdmit(t, store, "acct-hr", "young", "", now.Add(-24*time.Hour))
	holdRetentionClose(t, store, young, now.Add(-24*time.Hour+time.Second))

	before := routedRetentionMoney(t, store, "acct-hr", "")
	beforeRollup, err := store.CheckRoutedChargeRollups(ctx)
	if err != nil {
		t.Fatal(err)
	}
	report := holdRetentionPass(t, store, now)
	if report.HoldsDeletedRows != 3 || report.HoldsKeptRows != 4 {
		t.Fatalf("report %+v, want old-0..2 deleted and active, chargeless, keyed, late-closed kept", report)
	}
	for _, kept := range []string{"active", "chargeless", "keyed", "late-closed", "young"} {
		if holdCount(t, store, `request_id = ?`, kept) != 1 {
			t.Fatalf("hold %s deleted", kept)
		}
	}
	after := routedRetentionMoney(t, store, "acct-hr", "")
	before.holds -= 3
	if fmt.Sprintf("%+v", before) != fmt.Sprintf("%+v", after) {
		t.Fatalf("money changed:\n before %+v\n after  %+v", before, after)
	}
	if drift, err := store.CheckPrepaidLedgerTotals(ctx); err != nil || drift.Drifted != 0 || drift.MissingTriggers != 0 {
		t.Fatalf("prepaid ledger totals drift after hold retention: %+v err %v", drift, err)
	}
	afterRollup, err := store.CheckRoutedChargeRollups(ctx)
	if err != nil || fmt.Sprintf("%+v", beforeRollup) != fmt.Sprintf("%+v", afterRollup) {
		t.Fatalf("routed charge rollup check changed: %+v -> %+v (%v)", beforeRollup, afterRollup, err)
	}

	// The key row goes, the lap collects its hold; the chargeless one stays.
	if _, err := store.db.Exec(`DELETE FROM prepaid_request_keys WHERE request_id = 'keyed'`); err != nil {
		t.Fatal(err)
	}
	again := holdRetentionPass(t, store, now)
	if again.HoldsRecheckDeletedRows != 1 || !again.HoldsRecheckLapDone || holdCount(t, store, `request_id = 'keyed'`) != 0 || holdCount(t, store, `request_id = 'chargeless'`) != 1 {
		t.Fatalf("re-check lap %+v", again)
	}
}

// The partner split puts the same spend in the same bucket after a prune,
// for a charge that carries the discount and for one written before the
// column existed.
func TestRoutedHoldRetentionKeepsPartnerSplit(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	old := holdRetentionOld
	now := old.Add(90 * 24 * time.Hour)
	ts := sqliteTimeText(old)
	far := sqliteTimeText(now.Add(365 * 24 * time.Hour))
	seedPrepaidAccount(t, store, "acct-member", 10_000_000)
	mustExecTest(t, store, `INSERT INTO affiliate_attributions (referred_account_id, referrer_account_id, referral_code, source, attributed_at_utc, expires_at_utc, blocked_reason, first_deposit_bonus_granted)
		VALUES ('acct-member', 'acct-ref', 'refcode', 'link', ?, ?, '', 0)`, ts, far)
	discounted := func(request string, at time.Time) RoutedHold {
		h := holdRetentionAdmit(t, store, "acct-member", request, "", at)
		mustExecTest(t, store, `UPDATE routed_holds SET member_discount_bps = 1500 WHERE hold_id = ?`, h.HoldID)
		return h
	}
	current := discounted("member-current", old)
	holdRetentionClose(t, store, current, old.Add(time.Second))
	legacy := discounted("member-legacy", old.Add(time.Minute))
	holdRetentionClose(t, store, legacy, old.Add(time.Minute+time.Second))
	plain := holdRetentionAdmit(t, store, "acct-member", "plain", "", old.Add(2*time.Minute))
	holdRetentionClose(t, store, plain, old.Add(2*time.Minute+time.Second))
	holdRetentionClose(t, store, holdRetentionAdmit(t, store, "acct-member", "newest", "", now.Add(-time.Hour)), now.Add(-time.Minute))
	// A charge written before routed_billing_charges.member_discount_bps
	// existed: the column is NULL (set here past the append-only trigger,
	// which production never does).
	mustExecTest(t, store, `DROP TRIGGER routed_billing_charges_no_update`)
	mustExecTest(t, store, `UPDATE routed_billing_charges SET member_discount_bps = NULL WHERE hold_id = ?`, legacy.HoldID)
	mustExecTest(t, store, `CREATE TRIGGER routed_billing_charges_no_update BEFORE UPDATE ON routed_billing_charges BEGIN SELECT RAISE(ABORT, 'routed_billing_charges is append-only'); END`)
	var stored int64
	if err := store.db.QueryRow(`SELECT member_discount_bps FROM routed_billing_charges WHERE hold_id = ?`, current.HoldID).Scan(&stored); err != nil || stored != 1500 {
		t.Fatalf("charge member_discount_bps = %d, %v; want 1500 copied at insert", stored, err)
	}

	split := func() string {
		t.Helper()
		o, err := store.PartnerChannelSummary(ctx, nil, now)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("routed=%d member=%d std=%d legacy=%d", o.RoutedSpendCredits, o.MemberTierCredits, o.StandardPAYGCredits, o.LegacyWholesaleCredits)
	}
	before := split()
	if before != "routed=2000 member=1000 std=1000 legacy=0" {
		t.Fatalf("split before the prune %s", before)
	}
	report := holdRetentionPass(t, store, now)
	if report.HoldsDeletedRows != 3 {
		t.Fatalf("report %+v, want the three old holds deleted", report)
	}
	if after := split(); after != before {
		t.Fatalf("partner split changed by the prune: %s -> %s", before, after)
	}
	var kept, n int64
	if err := store.db.QueryRow(`SELECT COUNT(*), COALESCE(MAX(member_discount_bps), 0) FROM routed_charge_member_discounts`).Scan(&n, &kept); err != nil || n != 1 || kept != 1500 {
		t.Fatalf("kept discounts: %d rows, discount %d, %v; want only the legacy charge's", n, kept, err)
	}
	if _, err := store.db.Exec(`UPDATE routed_charge_member_discounts SET member_discount_bps = 1`); err == nil {
		t.Fatal("routed_charge_member_discounts must be append-only")
	}
}

// holds_enabled false stops only the routed_holds part.
func TestRoutedHoldRetentionKillSwitch(t *testing.T) {
	store := openTestBillingStore(t)
	seedPrepaidAccount(t, store, "acct-hr", 10_000_000)
	old := holdRetentionOld
	for i := 0; i < 2; i++ {
		holdRetentionClose(t, store, holdRetentionAdmit(t, store, "acct-hr", fmt.Sprintf("k-%d", i), "", old.Add(time.Duration(i)*time.Second)), old.Add(time.Duration(i)*time.Second+time.Millisecond))
	}
	store.now = func() time.Time { return old.Add(90 * 24 * time.Hour) }
	job := NewRoutedRetention(store)
	opts := routedRetentionTestOptions()
	if opts.HoldsEnabled {
		t.Fatal("the routed_holds part must be off by default")
	}
	job.SetOptions(opts)
	report, err := job.RunPass(context.Background(), opts)
	if err != nil || report.Status != RoutedRetentionStatusDone || report.HoldsSkipped != "disabled" || report.HoldsScannedRows != 0 || holdCount(t, store, `1`) != 2 {
		t.Fatalf("holds_enabled=false pass %+v err %v", report, err)
	}
	// The floor: a window under 46 days is raised to it.
	if got := opts.normalized().HoldsRetention; got != 60*24*time.Hour {
		t.Fatalf("default holds window %v", got)
	}
	opts.HoldsRetention = 10 * 24 * time.Hour
	if got := opts.normalized().HoldsRetention; got != 46*24*time.Hour {
		t.Fatalf("holds window under the floor normalized to %v, want 46 days", got)
	}
	opts.Retention = 50 * 24 * time.Hour
	if got := opts.normalized().HoldsRetention; got != 51*24*time.Hour {
		t.Fatalf("holds window not above the key window: %v", got)
	}
}

// A VACUUM may renumber rowids (no INTEGER PRIMARY KEY): it changes
// PRAGMA schema_version, and the next pass starts every cursor from 0, so no
// row is skipped.
func TestRoutedHoldRetentionCursorResetAfterVacuum(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "acct-hr", 10_000_000)
	old := holdRetentionOld
	now := old.Add(90 * 24 * time.Hour)
	for i := 0; i < 3; i++ {
		holdRetentionClose(t, store, holdRetentionAdmit(t, store, "acct-hr", fmt.Sprintf("v-%d", i), "", old.Add(time.Duration(i)*time.Second)), old.Add(time.Duration(i)*time.Second+time.Millisecond))
	}
	first := holdRetentionPass(t, store, now)
	if !first.CursorsReset || first.HoldsDeletedRows != 2 {
		t.Fatalf("first pass %+v", first)
	}
	for i := 0; i < 2; i++ {
		holdRetentionClose(t, store, holdRetentionAdmit(t, store, "acct-hr", fmt.Sprintf("w-%d", i), "", old.Add(time.Hour+time.Duration(i)*time.Second)), old.Add(time.Hour+time.Duration(i)*time.Second+time.Millisecond))
	}
	if same := holdRetentionPass(t, store, now); same.CursorsReset {
		t.Fatalf("cursors reset without a schema change: %+v", same)
	}
	cursor := func(name string) int64 {
		v, err := routedRetentionWatermark(ctx, store.db, name)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if cursor(routedRetentionHoldsWatermark) == 0 {
		t.Fatal("no holds watermark stored")
	}
	for i := 0; i < 2; i++ {
		holdRetentionClose(t, store, holdRetentionAdmit(t, store, "acct-hr", fmt.Sprintf("x-%d", i), "", old.Add(2*time.Hour+time.Duration(i)*time.Second)), old.Add(2*time.Hour+time.Duration(i)*time.Second+time.Millisecond))
	}
	if _, err := store.db.ExecContext(ctx, `VACUUM`); err != nil {
		t.Fatal(err)
	}
	// The pass after the VACUUM starts every cursor from 0 (it scans from
	// the first row again) and collects every old hold but the newest.
	report := holdRetentionPass(t, store, now)
	if !report.CursorsReset || report.HoldsScannedRows < 3 || holdCount(t, store, `1`) != 1 || holdCount(t, store, `request_id = 'x-1'`) != 1 {
		t.Fatalf("pass after VACUUM %+v, want cursors reset and only the newest hold left", report)
	}
	if again := holdRetentionPass(t, store, now); again.CursorsReset {
		t.Fatalf("cursors reset twice: %+v", again)
	}
}

// A cursor reset makes the main walk start from rowid 0: rows below a stale
// watermark are deleted by the walk itself, not left to the re-check lap.
func TestRoutedHoldRetentionCursorResetStartsWalkFromZero(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "acct-hr", 10_000_000)
	old := holdRetentionOld
	for i := 0; i < 4; i++ {
		holdRetentionClose(t, store, holdRetentionAdmit(t, store, "acct-hr", fmt.Sprintf("z-%d", i), "", old.Add(time.Duration(i)*time.Second)), old.Add(time.Duration(i)*time.Second+time.Millisecond))
	}
	var rowids []int64
	rows, err := store.db.Query(`SELECT rowid FROM routed_holds ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		rowids = append(rowids, id)
	}
	if err := rows.Close(); err != nil || len(rowids) != 4 {
		t.Fatalf("rowids %v err %v", rowids, err)
	}
	if err := store.ensureRoutedRetentionSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.routedRetentionCheckCursors(ctx); err != nil {
		t.Fatal(err)
	}
	// Both holds cursors stand past the two oldest rows, as if a VACUUM had
	// renumbered them, and the stored schema marker no longer matches.
	for _, name := range []string{routedRetentionHoldsWatermark, routedRetentionHoldsRecheck} {
		if _, err := store.db.Exec(`INSERT OR REPLACE INTO routed_retention_meta (name, value) VALUES (?, ?)`, name, rowids[2]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.db.Exec(`UPDATE routed_retention_meta SET value = value - 1 WHERE name = ?`, routedRetentionSchemaVersion); err != nil {
		t.Fatal(err)
	}
	report := holdRetentionPass(t, store, old.Add(90*24*time.Hour))
	if !report.CursorsReset || report.HoldsDeletedRows != 3 || report.HoldsRecheckDeletedRows != 0 || holdCount(t, store, `1`) != 1 || holdCount(t, store, `request_id = 'z-3'`) != 1 {
		t.Fatalf("pass after a cursor reset %+v, want the walk to delete z-0..z-2 and keep the newest", report)
	}
}

// holdRowid returns the rowid of the hold of request.
func holdRowid(t *testing.T, store *Store, request string) int64 {
	t.Helper()
	var id int64
	if err := store.db.QueryRow(`SELECT rowid FROM routed_holds WHERE request_id = ?`, request).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// bumpSchemaVersion changes PRAGMA schema_version the way a VACUUM does.
func bumpSchemaVersion(t *testing.T, store *Store) {
	t.Helper()
	mustExecTest(t, store, `CREATE TABLE routed_retention_test_bump (x INTEGER)`)
	mustExecTest(t, store, `DROP TABLE routed_retention_test_bump`)
}

// Rows renumbered across the watermark (an eligible row the walk has not
// reached moves below it, others move above it, a kept row stays) are all
// collected by the walk of the next pass, which starts from rowid 0 after the
// schema change.
func TestRoutedHoldRetentionRenumberedRowsAcrossWatermark(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "acct-hr", 10_000_000)
	old := holdRetentionOld
	now := old.Add(90 * 24 * time.Hour)
	for i := 0; i < 3; i++ {
		holdRetentionClose(t, store, holdRetentionAdmit(t, store, "acct-hr", fmt.Sprintf("e-%d", i), "", old.Add(time.Duration(i)*time.Second)), old.Add(time.Duration(i)*time.Second+time.Millisecond))
	}
	holdRetentionAdmit(t, store, "acct-hr", "k-active", "", old.Add(time.Minute))
	holdRetentionClose(t, store, holdRetentionAdmit(t, store, "acct-hr", "e-3", "", old.Add(2*time.Minute)), old.Add(2*time.Minute+time.Millisecond))
	holdRetentionClose(t, store, holdRetentionAdmit(t, store, "acct-hr", "n-newest", "", now.Add(-time.Hour)), now.Add(-time.Minute))
	if err := store.ensureRoutedRetentionSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.routedRetentionCheckCursors(ctx); err != nil {
		t.Fatal(err)
	}
	// The walk and the lap had reached the kept active hold.
	watermark := holdRowid(t, store, "k-active")
	for _, name := range []string{routedRetentionHoldsWatermark, routedRetentionHoldsRecheck} {
		mustExecTest(t, store, `INSERT OR REPLACE INTO routed_retention_meta (name, value) VALUES (?, ?)`, name, watermark)
	}
	// Renumber: the newest row moves far up, e-0 and e-1 above the
	// watermark, and e-3 (above the watermark, not yet walked) into e-0's
	// slot below it; then the schema version changes.
	e0 := holdRowid(t, store, "e-0")
	if holdRowid(t, store, "e-3") <= watermark {
		t.Fatal("setup: e-3 must start above the watermark")
	}
	mustExecTest(t, store, `UPDATE routed_holds SET rowid = ? WHERE request_id = 'n-newest'`, watermark+1000)
	mustExecTest(t, store, `UPDATE routed_holds SET rowid = ? WHERE request_id = 'e-0'`, watermark+500)
	mustExecTest(t, store, `UPDATE routed_holds SET rowid = ? WHERE request_id = 'e-1'`, watermark+501)
	mustExecTest(t, store, `UPDATE routed_holds SET rowid = ? WHERE request_id = 'e-3'`, e0)
	bumpSchemaVersion(t, store)
	report := holdRetentionPass(t, store, now)
	if !report.CursorsReset || report.HoldsDeletedRows != 4 || report.HoldsRecheckDeletedRows != 0 ||
		holdCount(t, store, `1`) != 2 || holdCount(t, store, `request_id IN ('k-active', 'n-newest')`) != 2 {
		t.Fatalf("pass after renumbering %+v, want e-0..e-3 deleted by the walk and the active and newest holds kept", report)
	}
}

// A schema change after the pass began is caught by the next batch, under
// its write lock: it resets every cursor, deletes nothing and ends the pass.
func TestRoutedHoldRetentionBatchResetsOnSchemaChange(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	seedPrepaidAccount(t, store, "acct-hr", 10_000_000)
	old := holdRetentionOld
	now := old.Add(90 * 24 * time.Hour)
	for i := 0; i < 3; i++ {
		holdRetentionClose(t, store, holdRetentionAdmit(t, store, "acct-hr", fmt.Sprintf("b-%d", i), "", old.Add(time.Duration(i)*time.Second)), old.Add(time.Duration(i)*time.Second+time.Millisecond))
	}
	if err := store.ensureRoutedRetentionSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.routedRetentionCheckCursors(ctx); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{routedRetentionPRKWatermark, routedRetentionPRKRecheck, routedRetentionHoldsWatermark, routedRetentionHoldsRecheck} {
		mustExecTest(t, store, `INSERT OR REPLACE INTO routed_retention_meta (name, value) VALUES (?, 1)`, name)
	}
	bumpSchemaVersion(t, store)
	opts := holdRetentionTestOptions()
	pacer := newRetentionPacer(ctx, store.db, "routed_retention", opts.MaxWriteHold, 0, opts.BatchSize)
	var c routedRetentionCounts
	_, err := store.routedRetentionBatch(ctx, pacer, store.holdsRetentionTable(now.Add(-opts.HoldsRetention)), routedRetentionHoldsWatermark, 0, &c)
	if !errors.Is(err, errRoutedRetentionCursorsReset) || c.deleted != 0 || holdCount(t, store, `1`) != 3 {
		t.Fatalf("batch after a schema change: err %v counts %+v", err, c)
	}
	var version int64
	if err := store.db.QueryRow(`PRAGMA schema_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{routedRetentionPRKWatermark, routedRetentionPRKRecheck, routedRetentionHoldsWatermark, routedRetentionHoldsRecheck} {
		if v, err := routedRetentionWatermark(ctx, store.db, name); err != nil || v != 0 {
			t.Fatalf("cursor %s = %d err %v, want 0", name, v, err)
		}
	}
	if v, _, err := routedRetentionMetaValue(ctx, store.db, routedRetentionSchemaVersion); err != nil || v != version {
		t.Fatalf("schema marker %d err %v, want %d", v, err, version)
	}
}
