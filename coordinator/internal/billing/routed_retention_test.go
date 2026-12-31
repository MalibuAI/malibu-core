package billing

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
	_ "modernc.org/sqlite"
)

func routedRetentionTestOptions() RoutedRetentionOptions {
	o := RoutedRetentionOptionsFromConfig(config.DefaultRoutedRetentionConfig())
	o.BatchPause = 0
	o.VacuumKeepFreePages = 0
	return o
}

func prkCount(t *testing.T, store *Store, where string, args ...any) int {
	t.Helper()
	var n int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM prepaid_request_keys WHERE `+where, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

type routedRetentionMoneySnapshot struct {
	balance                   PrepaidBalance
	spent                     int64
	holds, charges, suppliers int
	totals                    string
}

func routedRetentionMoney(t *testing.T, store *Store, account, key string) routedRetentionMoneySnapshot {
	t.Helper()
	ctx := context.Background()
	bal, err := store.PrepaidBalanceFor(ctx, account)
	if err != nil {
		t.Fatal(err)
	}
	snap := routedRetentionMoneySnapshot{balance: bal, spent: keyBudgetOf(t, store, account, key).SpentCredits}
	for table, dst := range map[string]*int{"routed_holds": &snap.holds, "routed_billing_charges": &snap.charges, "routed_charge_suppliers": &snap.suppliers} {
		if err := store.db.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(dst); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.db.QueryRow(`SELECT COALESCE(group_concat(account_id || ':' || routed_prepaid_gross_credits || ':' || supplier_attributed_credits, ','), '') FROM prepaid_ledger_totals`).Scan(&snap.totals); err != nil {
		t.Fatal(err)
	}
	return snap
}

// Epic #355: only closed key rows past the window leave; the balance, key
// spend, prepaid_ledger_totals and the money tables are the same after.
func TestRoutedRetentionDeletesOnlyClosedOldKeyRows(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	old := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	now := old.Add(60 * 24 * time.Hour)
	seedPrepaidAccount(t, store, "acct-rr", 10_000_000)
	if _, err := store.SetKeyBudget(ctx, "acct-rr", "key_rr", nil, false, old); err != nil {
		t.Fatal(err)
	}
	admit := func(request string, at time.Time) RoutedHold {
		t.Helper()
		hold, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID:           "acct-rr",
			RequestID:           request,
			Model:               "deepseek/deepseek-v4.1-flash-uncensored",
			NormalizedModel:     "deepseek/deepseek-v4.1-flash-uncensored",
			Funding:             RoutedFundingPrepaid,
			MaxPromptTokens:     1000,
			MaxOutputTokens:     1000,
			PromptRatePerMtok:   1000,
			CompletionRateMtok:  2000,
			GlobalMultiplierPPM: 1_000_000,
			KeyID:               "key_rr",
			Now:                 at,
		})
		if err != nil {
			t.Fatalf("admit %s: %v", request, err)
		}
		return hold
	}
	closeHold := func(h RoutedHold, at time.Time) {
		t.Helper()
		if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h.HoldID, PromptTokens: 500, CompletionTokens: 100, Now: at}); err != nil {
			t.Fatalf("close %s: %v", h.RequestID, err)
		}
	}
	for i := 0; i < 7; i++ {
		closeHold(admit(fmt.Sprintf("old-closed-%d", i), old.Add(time.Duration(i)*time.Minute)), old.Add(time.Duration(i)*time.Minute+time.Second))
	}
	openHold := admit("old-open", old.Add(10*time.Minute))
	closeHold(admit("young-closed", now.Add(-24*time.Hour)), now.Add(-24*time.Hour+time.Second))
	store.now = func() time.Time { return now }

	before := routedRetentionMoney(t, store, "acct-rr", "key_rr")
	if got := prkCount(t, store, `1`); got != 9 {
		t.Fatalf("seeded %d key rows, want 9", got)
	}
	opts := routedRetentionTestOptions()
	opts.BatchSize = 2 // several transactions
	job := NewRoutedRetention(store)
	report, err := job.RunPass(ctx, opts)
	if err != nil || report.Status != RoutedRetentionStatusDone {
		t.Fatalf("pass: %+v err %v", report, err)
	}
	if report.DeletedRows != 7 || report.KeptRows != 1 || !report.CaughtUp || report.Batches < 2 {
		t.Fatalf("report %+v, want 7 deleted, the open one kept, caught up, several batches", report)
	}
	if got := prkCount(t, store, `request_id LIKE 'old-closed-%'`); got != 0 {
		t.Fatalf("%d closed old key rows left", got)
	}
	if prkCount(t, store, `request_id = 'old-open'`) != 1 || prkCount(t, store, `request_id = 'young-closed'`) != 1 {
		t.Fatal("an open or young key row was deleted")
	}
	after := routedRetentionMoney(t, store, "acct-rr", "key_rr")
	if fmt.Sprintf("%+v", before) != fmt.Sprintf("%+v", after) {
		t.Fatalf("money changed:\n before %+v\n after  %+v", before, after)
	}
	if drift, err := store.CheckPrepaidLedgerTotals(ctx); err != nil || drift.Drifted != 0 || drift.MissingTriggers != 0 {
		t.Fatalf("prepaid ledger totals drift after retention: %+v err %v", drift, err)
	}

	// The next pass resumes at the watermark and finds nothing new; its
	// re-check lap reads the kept row again and keeps it while it is open.
	again, err := job.RunPass(ctx, opts)
	if err != nil || again.DeletedRows != 0 || again.KeptRows != 0 || !again.CaughtUp || again.Watermark != report.Watermark ||
		again.RecheckedRows != 1 || !again.RecheckLapDone {
		t.Fatalf("second pass %+v err %v", again, err)
	}
	// Once its hold closes, a later lap collects the row the walk kept.
	closeHold(openHold, now.Add(-time.Minute))
	spentBefore := keyBudgetOf(t, store, "acct-rr", "key_rr").SpentCredits
	third, err := job.RunPass(ctx, opts)
	if err != nil || third.RecheckDeletedRows != 1 || prkCount(t, store, `request_id = 'old-open'`) != 0 {
		t.Fatalf("third pass %+v err %v", third, err)
	}
	if got := keyBudgetOf(t, store, "acct-rr", "key_rr").SpentCredits; got != spentBefore {
		t.Fatalf("key spend changed by the re-check delete: %d -> %d", spentBefore, got)
	}
	if prkCount(t, store, `request_id = 'young-closed'`) != 1 {
		t.Fatal("young row deleted")
	}
}

// The delete re-checks every open-hold rule even when the row says closed.
func TestRoutedRetentionKeepsRowWhoseHoldIsStillOpen(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	old := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	seedPrepaidAccount(t, store, "acct-rr", 10_000_000)
	if _, err := store.SetKeyBudget(ctx, "acct-rr", "key_rr", nil, false, old); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
		AccountID: "acct-rr", RequestID: "stale-flag", Model: "m", NormalizedModel: "m",
		Funding: RoutedFundingPrepaid, MaxPromptTokens: 10, MaxOutputTokens: 10,
		PromptRatePerMtok: 1000, CompletionRateMtok: 2000, GlobalMultiplierPPM: 1_000_000,
		KeyID: "key_rr", Now: old,
	}); err != nil {
		t.Fatal(err)
	}
	// A flag that is wrong (closed) must not let the row go while the
	// routed hold has no charge.
	if _, err := store.db.Exec(`UPDATE prepaid_request_keys SET open_hold = 0 WHERE request_id = 'stale-flag'`); err != nil {
		t.Fatal(err)
	}
	store.now = func() time.Time { return old.Add(90 * 24 * time.Hour) }
	report, err := NewRoutedRetention(store).RunPass(ctx, routedRetentionTestOptions())
	if err != nil || report.DeletedRows != 0 || report.KeptRows != 1 {
		t.Fatalf("report %+v err %v", report, err)
	}
	if prkCount(t, store, `request_id = 'stale-flag'`) != 1 {
		t.Fatal("row of an open routed hold was deleted")
	}
}

func TestRoutedRetentionDisabledBusyAndFloor(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	job := NewRoutedRetention(store)
	opts := routedRetentionTestOptions()
	opts.Enabled = false
	if r, err := job.RunPass(ctx, opts); err != nil || r.Status != RoutedRetentionStatusDisabled {
		t.Fatalf("disabled: %+v %v", r, err)
	}
	opts.Enabled = true
	store.evidenceRetentionRun.Lock()
	r, err := job.RunPass(ctx, opts)
	store.evidenceRetentionRun.Unlock()
	if err != nil || r.Status != RoutedRetentionStatusBusy {
		t.Fatalf("busy: %+v %v", r, err)
	}
	opts.Retention = time.Hour
	if got := opts.normalized().Retention; got != minRoutedRetention {
		t.Fatalf("retention floor %v, want %v", got, minRoutedRetention)
	}
}

// Periodic queries must not scan a large table (AGENTS.md SQLite hygiene).
func TestRoutedRetentionQueryPlans(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	if err := store.ensureRoutedRetentionSchema(ctx); err != nil {
		t.Fatal(err)
	}
	plans := map[string]string{
		"scan":   `SELECT rowid, created_unix_ns FROM prepaid_request_keys WHERE rowid > 1 AND rowid <= 9223372036854775807 ORDER BY rowid LIMIT 10`,
		"delete": `DELETE FROM prepaid_request_keys AS prk WHERE prk.rowid = 1 AND ` + strings.ReplaceAll(strings.ReplaceAll(prkRetentionEligibleSQL, "?1", "0"), "?3", "'2026-01-01T00:00:00Z'"),
	}
	for name, q := range plans {
		rows, err := store.db.QueryContext(ctx, `EXPLAIN QUERY PLAN `+q)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var detail []string
		for rows.Next() {
			var id, parent, notused int
			var d string
			if err := rows.Scan(&id, &parent, &notused, &d); err != nil {
				t.Fatal(err)
			}
			detail = append(detail, d)
		}
		rows.Close()
		for _, d := range detail {
			if strings.HasPrefix(d, "SCAN ") {
				t.Fatalf("%s plan scans a table: %q (plan %q)", name, d, detail)
			}
		}
		if len(detail) == 0 || !strings.Contains(detail[0], "USING INTEGER PRIMARY KEY (rowid") {
			t.Fatalf("%s plan does not use the rowid: %q", name, detail)
		}
	}
}

func TestRoutedRetentionVacuumKeepsReserve(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "v.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, q := range []string{
		`PRAGMA auto_vacuum = INCREMENTAL`,
		`CREATE TABLE junk (id INTEGER PRIMARY KEY, pad BLOB)`,
		`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 2000) INSERT INTO junk SELECT i, randomblob(2000) FROM n`,
		`DELETE FROM junk`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	opts := routedRetentionTestOptions()
	opts.VacuumKeepFreePages = 100
	var report RoutedRetentionReport
	routedRetentionVacuum(ctx, db, opts.normalized(), nil, &report)
	if report.AutoVacuumMode != "incremental" || report.FreelistBefore < 1000 || report.FreelistAfter != 100 || report.PagesReclaimed != report.FreelistBefore-100 {
		t.Fatalf("vacuum report %+v, want everything above the 100-page reserve released", report)
	}
	report = RoutedRetentionReport{}
	routedRetentionVacuum(ctx, db, opts.normalized(), nil, &report)
	if report.VacuumSkipped != "below keep-free reserve" || report.PagesReclaimed != 0 {
		t.Fatalf("second vacuum %+v", report)
	}
}

// The retention re-check must cover every hold table requestHasOpenHoldTx
// reads, so a hold type added there is not missed here (a row deleted under
// an open hold would stop its cost reaching the key).
func TestRoutedRetentionOpenHoldRuleMatchesKeyBudget(t *testing.T) {
	src, err := os.ReadFile("key_budget.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	start := strings.Index(body, "func requestHasOpenHoldTx(")
	if start < 0 {
		t.Fatal("requestHasOpenHoldTx not found")
	}
	end := strings.Index(body[start:], "\n}\n")
	fn := body[start : start+end]
	tables := regexp.MustCompile(`(?:FROM|JOIN)\s+([a-z_]+)`)
	want := map[string]bool{}
	for _, m := range tables.FindAllStringSubmatch(fn, -1) {
		want[m[1]] = true
	}
	got := map[string]bool{}
	for _, m := range tables.FindAllStringSubmatch(prkRetentionEligibleSQL, -1) {
		got[m[1]] = true
	}
	if len(want) < 4 {
		t.Fatalf("parsed only %v from requestHasOpenHoldTx", want)
	}
	for table := range want {
		if !got[table] {
			t.Fatalf("requestHasOpenHoldTx reads %s but the retention re-check does not (has %v)", table, got)
		}
	}
}

// A watermark above the rows (rowids renumbered by a dump/restore, or reused)
// does not strand them: a cursor above the table's highest rowid starts from
// 0 again, and the walk collects them.
func TestRoutedRetentionStaleWatermarkIsRechecked(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	old := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	seedPrepaidAccount(t, store, "acct-rr", 10_000_000)
	if _, err := store.SetKeyBudget(ctx, "acct-rr", "key_rr", nil, false, old); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		h, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID: "acct-rr", RequestID: fmt.Sprintf("r%d", i), Model: "m", NormalizedModel: "m",
			Funding: RoutedFundingPrepaid, MaxPromptTokens: 10, MaxOutputTokens: 10,
			PromptRatePerMtok: 1000, CompletionRateMtok: 2000, GlobalMultiplierPPM: 1_000_000,
			KeyID: "key_rr", Now: old.Add(time.Duration(i) * time.Minute),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h.HoldID, PromptTokens: 5, Now: old.Add(time.Duration(i)*time.Minute + time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	store.now = func() time.Time { return old.Add(90 * 24 * time.Hour) }
	if err := store.ensureRoutedRetentionSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.routedRetentionCheckCursors(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`INSERT OR REPLACE INTO routed_retention_meta (name, value) VALUES (?, 1000000)`, routedRetentionPRKWatermark); err != nil {
		t.Fatal(err)
	}
	report, err := NewRoutedRetention(store).RunPass(ctx, routedRetentionTestOptions())
	if err != nil {
		t.Fatal(err)
	}
	// The newest row (highest rowid) stays so SQLite never reuses its rowid.
	if report.CursorsReset || report.DeletedRows != 2 || report.Watermark > 3 || prkCount(t, store, `1`) != 1 || prkCount(t, store, `request_id = 'r2'`) != 1 {
		t.Fatalf("report %+v, want the two older rows collected below the stale watermark", report)
	}
}

// A batch that handles no row (write budget already spent) leaves both
// cursors untouched and ends the pass as budget spent: it never marks the
// re-check lap finished or resets a cursor.
func TestRoutedRetentionZeroProgressBatchKeepsCursors(t *testing.T) {
	store := openTestBillingStore(t)
	ctx := context.Background()
	old := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	seedPrepaidAccount(t, store, "acct-rr", 10_000_000)
	if _, err := store.SetKeyBudget(ctx, "acct-rr", "key_rr", nil, false, old); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		h, err := store.AdmitRoutedHold(ctx, RoutedHoldAdmission{
			AccountID: "acct-rr", RequestID: fmt.Sprintf("z%d", i), Model: "m", NormalizedModel: "m",
			Funding: RoutedFundingPrepaid, MaxPromptTokens: 10, MaxOutputTokens: 10,
			PromptRatePerMtok: 1000, CompletionRateMtok: 2000, GlobalMultiplierPPM: 1_000_000,
			KeyID: "key_rr", Now: old.Add(time.Duration(i) * time.Minute),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.CloseRoutedHold(ctx, RoutedCloseInput{HoldID: h.HoldID, PromptTokens: 5, Now: old.Add(time.Duration(i)*time.Minute + time.Second)}); err != nil {
			t.Fatal(err)
		}
	}
	store.now = func() time.Time { return old.Add(90 * 24 * time.Hour) }
	if err := store.ensureRoutedRetentionSchema(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.routedRetentionCheckCursors(ctx); err != nil {
		t.Fatal(err)
	}
	// The main walk has passed rowid 2; the re-check lap is at rowid 1.
	for name, v := range map[string]int64{routedRetentionPRKWatermark: 2, routedRetentionPRKRecheck: 1} {
		if _, err := store.db.Exec(`INSERT OR REPLACE INTO routed_retention_meta (name, value) VALUES (?, ?)`, name, v); err != nil {
			t.Fatal(err)
		}
	}
	cursors := func() (int64, int64) {
		w, err := routedRetentionWatermark(ctx, store.db, routedRetentionPRKWatermark)
		if err != nil {
			t.Fatal(err)
		}
		r, err := routedRetentionWatermark(ctx, store.db, routedRetentionPRKRecheck)
		if err != nil {
			t.Fatal(err)
		}
		return w, r
	}
	t.Cleanup(func() { routedRetentionForceSpent = nil })
	routedRetentionForceSpent = func(string) bool { return true }
	report, err := NewRoutedRetention(store).RunPass(ctx, routedRetentionTestOptions())
	routedRetentionForceSpent = nil
	if err != nil || !report.PassBudgetSpent || report.DeletedRows != 0 || report.RecheckLapDone || report.CaughtUp {
		t.Fatalf("zero-progress pass %+v err %v", report, err)
	}
	if w, r := cursors(); w != 2 || r != 1 {
		t.Fatalf("cursors moved on a zero-progress pass: watermark=%d recheck=%d, want 2 and 1", w, r)
	}
	if prkCount(t, store, `1`) != 4 {
		t.Fatal("rows deleted on a zero-progress pass")
	}
	// Zero progress on the re-check lap itself: the main walk runs (and
	// catches up), then the lap's first batch handles no row. The lap cursor
	// must not reset.
	routedRetentionForceSpent = func(cursor string) bool { return cursor == routedRetentionPRKRecheck }
	report, err = NewRoutedRetention(store).RunPass(ctx, routedRetentionTestOptions())
	routedRetentionForceSpent = nil
	// The walk took rowid 3 (4 is the newest, kept); the lap took nothing.
	if err != nil || !report.CaughtUp || report.RecheckLapDone || !report.PassBudgetSpent || report.RecheckedRows != 0 || report.DeletedRows != 1 {
		t.Fatalf("zero-progress lap %+v err %v", report, err)
	}
	if _, r := cursors(); r != 1 {
		t.Fatalf("re-check cursor moved on a zero-progress lap batch: %d, want 1", r)
	}
	// Without the forced budget the lap resumes after rowid 1 and takes 2
	// (DeletedRows includes the lap's deletes).
	report, err = NewRoutedRetention(store).RunPass(ctx, routedRetentionTestOptions())
	if err != nil || report.DeletedRows != 1 || report.RecheckDeletedRows != 1 || !report.RecheckLapDone {
		t.Fatalf("resumed pass %+v err %v", report, err)
	}
	// The finished lap reset its cursor, so the next pass's lap takes rowid 1.
	report, err = NewRoutedRetention(store).RunPass(ctx, routedRetentionTestOptions())
	if err != nil || report.RecheckDeletedRows != 1 || prkCount(t, store, `1`) != 1 {
		t.Fatalf("next lap %+v err %v", report, err)
	}
}

// freelistTestDB is an INCREMENTAL database with about rows free pages.
func freelistTestDB(t *testing.T, rows int) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "v.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.SetMaxOpenConns(1)
	for _, q := range []string{
		`PRAGMA auto_vacuum = INCREMENTAL`,
		`CREATE TABLE junk (id INTEGER PRIMARY KEY, pad BLOB)`,
		fmt.Sprintf(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < %d) INSERT INTO junk SELECT i, randomblob(3500) FROM n`, rows),
		`DELETE FROM junk`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return db
}

func recordVacuumSteps(t *testing.T, also func(pages int)) *[]int {
	t.Helper()
	var steps []int
	incrementalVacuumStepHook = func(pages int) {
		steps = append(steps, pages)
		if also != nil {
			also(pages)
		}
	}
	t.Cleanup(func() { incrementalVacuumStepHook = nil })
	return &steps
}

// No single PRAGMA incremental_vacuum transaction releases more than
// retentionMaxVacuumPagesPerTx pages, however large StepPages is and however
// fast the steps are (the pacer doubles its batch after each fast one), and
// the run still releases everything it was asked to, in more transactions.
func TestBoundedIncrementalVacuumCapsPagesPerTransaction(t *testing.T) {
	db := freelistTestDB(t, 3000)
	steps := recordVacuumSteps(t, nil)
	out := boundedIncrementalVacuum(context.Background(), db, vacuumPolicy{
		StepPages: 8192,
		MaxSteps:  1,
		Budget:    time.Minute,
		MaxHold:   time.Hour, // every step counts as fast
	})
	if out.Err != nil || out.FreelistBefore < 2500 || out.FreelistAfter != 0 || out.Steps != 1 {
		t.Fatalf("outcome %+v, want the whole freelist released", out)
	}
	if len(*steps) < int(out.FreelistBefore)/retentionMaxVacuumPagesPerTx {
		t.Fatalf("%d transactions for %d pages", len(*steps), out.FreelistBefore)
	}
	sawCap := false
	for _, n := range *steps {
		if n > retentionMaxVacuumPagesPerTx {
			t.Fatalf("one incremental_vacuum transaction asked for %d pages (cap %d): %v", n, retentionMaxVacuumPagesPerTx, *steps)
		}
		sawCap = sawCap || n == retentionMaxVacuumPagesPerTx
	}
	if !sawCap {
		t.Fatalf("pacer never grew to the cap: %v", *steps)
	}
	// The pacer figures reach the outcome.
	if out.LongestHold <= 0 {
		t.Fatalf("outcome carries no pacer figures: %+v", out)
	}
}

// The nightly evidence retention vacuum shares the cap and still drains the
// whole freelist.
func TestNightlyIncrementalVacuumDrainsUnderCap(t *testing.T) {
	db := freelistTestDB(t, 3000)
	steps := recordVacuumSteps(t, nil)
	r := incrementalVacuum(context.Background(), db, "coordinator", EvidenceRetentionOptions{
		IncrementalVacuumPages:    8192,
		IncrementalVacuumMaxSteps: 4,
		MaxWriteHold:              time.Hour,
	})
	if r.Skipped != "" || r.FreelistBefore < 2500 || r.FreelistAfter != 0 {
		t.Fatalf("nightly vacuum %+v, want the whole freelist released", r)
	}
	for _, n := range *steps {
		if n > retentionMaxVacuumPagesPerTx {
			t.Fatalf("nightly incremental_vacuum transaction of %d pages: %v", n, *steps)
		}
	}
}

// A SIGHUP kill switch during the vacuum phase stops it before the next
// transaction: status disabled, no vacuum error.
func TestRoutedRetentionVacuumStopsWhenDisabled(t *testing.T) {
	db := freelistTestDB(t, 3000)
	enabled := true
	calls := 0
	// Disable once the third transaction is under way.
	steps := recordVacuumSteps(t, func(int) {
		calls++
		if calls == 3 {
			enabled = false
		}
	})
	opts := routedRetentionTestOptions()
	opts.VacuumMaxPagesPerPass = 8192
	report := RoutedRetentionReport{LongestWriteHoldMS: 1 << 40, ContendedBatches: 3, WALWaitMS: 7}
	disabled := routedRetentionVacuum(context.Background(), db, opts.normalized(), func() bool { return enabled }, &report)
	if !disabled || report.VacuumError != "" {
		t.Fatalf("disabled=%t report %+v, want a clean disabled stop", disabled, report)
	}
	var live int64
	if err := db.QueryRow(`PRAGMA freelist_count`).Scan(&live); err != nil {
		t.Fatal(err)
	}
	released := int64(0)
	for _, n := range *steps {
		released += int64(n)
	}
	if len(*steps) != 3 || report.FreelistAfter != live || report.PagesReclaimed != released || live == 0 {
		t.Fatalf("vacuum after the kill switch: steps %v live freelist %d report %+v", *steps, live, report)
	}
	// Pacer figures merge into the delete phase's: max hold, summed counts.
	if report.LongestWriteHoldMS != 1<<40 || report.ContendedBatches < 3 || report.WALWaitMS < 7 || report.Batches != 3 {
		t.Fatalf("pacer figures not merged: %+v", report)
	}
}

// RunPass reports a kill switch that lands during the vacuum as disabled.
func TestRoutedRetentionRunPassDisabledDuringVacuum(t *testing.T) {
	store := openTestBillingStore(t)
	for _, q := range []string{`PRAGMA auto_vacuum = INCREMENTAL`, `VACUUM`, `CREATE TABLE junk (id INTEGER PRIMARY KEY, pad BLOB)`} {
		if _, err := store.db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if _, err := store.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 2000) INSERT INTO junk SELECT i, randomblob(3500) FROM n`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.Exec(`DELETE FROM junk`); err != nil {
		t.Fatal(err)
	}
	var mode int
	if err := store.db.QueryRow(`PRAGMA auto_vacuum`).Scan(&mode); err != nil || mode != 2 {
		t.Fatalf("test store is not INCREMENTAL (mode %d, %v)", mode, err)
	}
	job := NewRoutedRetention(store)
	opts := routedRetentionTestOptions()
	job.SetOptions(opts)
	steps := recordVacuumSteps(t, func(int) {
		off := opts
		off.Enabled = false
		job.SetOptions(off)
	})
	report, err := job.RunPass(context.Background(), opts)
	if err != nil || report.Status != RoutedRetentionStatusDisabled || report.VacuumError != "" || len(*steps) != 1 {
		t.Fatalf("report %+v err %v steps %v, want status disabled after one vacuum transaction", report, err, *steps)
	}
}
