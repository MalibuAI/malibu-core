package billing

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func terminalTestOptions(dir string, verifier EvidenceArchiveOffhostVerifier, payable, unpayable bool) EvidenceRetentionOptions {
	o := retentionTestOptions(dir, verifier)
	o.TerminalHolds = TerminalHoldOptions{PayableEnabled: payable, UnpayableEnabled: unpayable, After: 90 * 24 * time.Hour}
	return o
}

func (f *retentionFixture) quarantine(t *testing.T, suffix string) {
	t.Helper()
	// Like every quarantine writer, it stamps updated_at_utc.
	if _, err := f.store.db.Exec(`UPDATE ledger_request_credits SET quarantined = 1, quarantine_reason = 'operator', updated_at_utc = ? WHERE request_id = ?`, sqliteTimeText(f.windowEnd), f.inputs[suffix].RequestID); err != nil {
		t.Fatal(err)
	}
}

func (f *retentionFixture) setVerdictOutcome(t *testing.T, suffix, outcome string) {
	t.Helper()
	if _, err := f.store.db.Exec(`UPDATE settlement_receipt_verdicts SET settlement_outcome = ? WHERE request_id = ?`, outcome, f.inputs[suffix].RequestID); err != nil {
		t.Fatal(err)
	}
}

func (f *retentionFixture) holdReason(t *testing.T, suffix string) string {
	t.Helper()
	return scalarText(t, f.store.db, `SELECT COALESCE((SELECT reason FROM settlement_evidence_retention_holds WHERE request_id = ?), '')`, f.inputs[suffix].RequestID)
}

// payableFigures is every payable and qualified total the readers add.
func payableFigures(t *testing.T, f *retentionFixture) string {
	t.Helper()
	out := ""
	for _, view := range []string{payableCreditsView, qualifiedCreditsView} {
		out += fmt.Sprintf("%s=%d/%d/%d ", view,
			scalar(t, f.store.db, `SELECT COUNT(*) FROM `+view),
			scalar(t, f.store.db, `SELECT COALESCE(SUM(provider_credits), 0) FROM `+view),
			scalar(t, f.store.db, `SELECT COALESCE(SUM(gross_credits), 0) FROM `+view))
	}
	return out + fmt.Sprintf("pending_payout=%d", scalar(t, f.store.db, `SELECT COALESCE(SUM(provider_credits), 0) FROM ledger_payout_ready WHERE status = 'ready'`))
}

// SPEC-022 R-15.13: evidence of never-payable credits older than after_days
// leaves through its own verified archive; each credit gets a marker, never a
// tombstone, so nothing becomes payable; a force-credit is refused with
// evidence_archived_unpayable; the first deletion records contract 24; a
// force-credited quarantine stays hot; a second run archives nothing again.
func TestUnpayableArchiveArchivesNeverPayableEvidence(t *testing.T) {
	ctx := context.Background()
	f := newRetentionFixture(t, false)
	createAuditLogForTest(t, f.store.db)
	f.seed(t, "first")
	f.seed(t, "paid")
	f.seed(t, "q")
	f.seed(t, "np")
	f.seed(t, "fc")
	f.quarantine(t, "q")
	f.quarantine(t, "fc")
	f.setVerdictOutcome(t, "np", SettlementOutcomeZeroSettled)
	f.settle(t)
	if _, err := f.store.db.Exec(`
INSERT INTO ledger_quarantine_resolutions (request_credit_id, resolution_kind, operator_id, resolution_reason, created_at_utc, force_credit_matures_at_utc, correction_deadline_at_utc)
VALUES (?, 'force_credit', 'alice', 'test', ?, '2099-01-01T00:00:00Z', '2099-01-01T00:00:00Z')`, f.creditID(t, "fc"), sqliteTimeText(f.windowEnd)); err != nil {
		t.Fatal(err)
	}
	later := f.windowEnd.AddDate(0, 0, 200)
	f.store.now = func() time.Time { return later }
	x := &RetentionEarningsFixture{f: f}
	provider := f.inputs["first"].ProviderID
	dir := t.TempDir()

	// Off: the requests are only held.
	report, err := f.store.RunEvidenceRetention(ctx, terminalTestOptions(dir, nil, false, false))
	if err != nil {
		t.Fatal(err)
	}
	if report.Unpayable != nil || f.hotRows(t, "paid") != 0 {
		t.Fatalf("report=%+v", report)
	}
	for suffix, want := range map[string]string{"q": retentionSkipQuarantined, "np": retentionSkipNotPayable, "fc": retentionSkipQuarantined} {
		if got := f.holdReason(t, suffix); got != want || f.hotRows(t, suffix) != 3 {
			t.Fatalf("%s: hold=%q hot=%d", suffix, got, f.hotRows(t, suffix))
		}
	}
	x.DrainEarningsRollup(t)
	figuresBefore := payableFigures(t, f)
	earningsBefore := x.Earnings(t, provider)
	floorBefore := scalar(t, f.store.db, `SELECT contract FROM billing_compat_floor WHERE id = 1`)
	if floorBefore >= billingCompatContractUnpayableArchive {
		t.Fatalf("floor before any unpayable deletion=%d", floorBefore)
	}

	// The read-only preview sees the two requests, whether or not the stage
	// is on, and writes nothing.
	preview, err := f.store.PreviewUnpayableArchive(ctx, terminalTestOptions(dir, nil, false, false), 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if preview.Status != UnpayableArchiveStatusDryRun || preview.EligibleRequests != 2 || !preview.WalkCompleted ||
		preview.EligibleCredits[unpayableReasonQuarantineUnresolved] != 1 || preview.EligibleCredits[unpayableReasonVerdictsNotPayable] != 1 ||
		preview.SkippedRequests[unpayableSkipForceCredit] != 1 {
		t.Fatalf("preview=%+v", preview)
	}
	if f.hotRows(t, "q") != 3 || scalar(t, f.store.db, `SELECT COUNT(*) FROM settlement_evidence_archives WHERE kind = 'unpayable'`) != 0 {
		t.Fatal("the preview wrote")
	}

	report, err = f.store.RunEvidenceRetention(ctx, terminalTestOptions(dir, nil, false, true))
	if err != nil {
		t.Fatal(err)
	}
	u := report.Unpayable
	if u == nil || u.Status != UnpayableArchiveStatusDeleted || u.DeletedRequests != 2 || u.Archives != 1 || u.EligibleRequests != 2 || !u.WalkCompleted {
		t.Fatalf("unpayable report=%+v", u)
	}
	if u.SkippedRequests[unpayableSkipForceCredit] != 1 {
		t.Fatalf("skipped=%v want the force-credited request", u.SkippedRequests)
	}
	for suffix, reason := range map[string]string{"q": unpayableReasonQuarantineUnresolved, "np": unpayableReasonVerdictsNotPayable} {
		if f.hotRows(t, suffix) != 0 || f.holdReason(t, suffix) != "" {
			t.Fatalf("%s kept hot rows or its hold", suffix)
		}
		id := f.creditID(t, suffix)
		if got := scalarText(t, f.store.db, `SELECT reason FROM settlement_evidence_archived_unpayable_credits WHERE request_credit_id = ?`, id); got != reason {
			t.Fatalf("%s marker reason=%q want %q", suffix, got, reason)
		}
		if scalar(t, f.store.db, `SELECT COUNT(*) FROM settlement_evidence_archived_credits WHERE request_credit_id = ?`, id) != 0 ||
			scalar(t, f.store.db, `SELECT COUNT(*) FROM spec022_payable_request_credits WHERE id = ?`, id) != 0 {
			t.Fatalf("%s became payable or tombstoned", suffix)
		}
	}
	if f.hotRows(t, "fc") != 3 || f.holdReason(t, "fc") != retentionSkipQuarantined {
		t.Fatal("the force-credited request left")
	}
	// With no frozen finality row (none, or pruned by R-15.12), the lookup
	// answers not found: it never invents a settlement_evidence_missing
	// outcome for a marked credit.
	if _, err := f.store.db.Exec(`DROP TRIGGER IF EXISTS trg_seaf_no_delete`); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"q", "np"} {
		in := f.inputs[suffix]
		if _, err := f.store.db.Exec(`DELETE FROM settlement_evidence_archived_finality WHERE request_id = ?`, in.RequestID); err != nil {
			t.Fatal(err)
		}
		got, found, err := f.store.RequestSettlementFinality(ctx, in.AccountScope, in.RequestID, later.UnixMilli())
		if err != nil || (found && strings.Contains(fmt.Sprintf("%+v", got), "settlement_evidence_missing")) {
			t.Fatalf("%s finality after deletion=%+v found=%v err=%v", suffix, got, found, err)
		}
	}
	if got := scalar(t, f.store.db, `SELECT contract FROM billing_compat_floor WHERE id = 1`); got != 24 || billingCompatContractUnpayableArchive != 24 {
		t.Fatalf("floor after unpayable deletion=%d (unpayable contract %d), want 24", got, billingCompatContractUnpayableArchive)
	}
	// Conservation: every payable, qualified, pending payout and earnings
	// figure is unchanged, cached or recomputed.
	if got := payableFigures(t, f); got != figuresBefore {
		t.Fatalf("payable figures changed:\n%s\n%s", figuresBefore, got)
	}
	x.DrainEarningsRollup(t)
	if got := x.Earnings(t, provider); got != earningsBefore {
		t.Fatalf("earnings changed:\n%s\n%s", earningsBefore, got)
	}
	// The closed verdict is counted, not lost.
	if got := scalar(t, f.store.db, `SELECT COALESCE(SUM(verdict_count), 0) FROM settlement_evidence_archived_verdict_counts WHERE settlement_outcome = ?`, SettlementOutcomeZeroSettled); got != 1 {
		t.Fatalf("archived zero_settled verdicts=%d want 1", got)
	}
	// Its own archive file, verified by the unchanged CLI path; rederive
	// refuses both credits.
	var file, kind string
	var minCredit int64
	if err := f.store.db.QueryRow(`SELECT file_name, kind, min_credit_id FROM settlement_evidence_archives WHERE kind = 'unpayable'`).Scan(&file, &kind, &minCredit); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(file, unpayableArchiveNamePrefix+"-") || minCredit != 0 {
		t.Fatalf("archive file=%q min_credit_id=%d", file, minCredit)
	}
	path := filepath.Join(dir, file)
	if _, err := VerifyEvidenceArchiveFile(path); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"q", "np"} {
		if _, err := RederiveArchivedCredit(path, f.creditID(t, suffix)); err == nil || !strings.Contains(err.Error(), "never payable") {
			t.Fatalf("rederive %s: %v", suffix, err)
		}
	}
	// Force-credit is refused by the handler and by the trigger.
	qID := f.creditID(t, "q")
	w := doForceCredit(t, f.store, true, qID, `{"operator_id":"alice","reason":"credit"}`, "application/json")
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), evidenceArchivedUnpayableCode) {
		t.Fatalf("force-credit: %d %s", w.Code, w.Body.String())
	}
	if _, err := f.store.db.Exec(`
INSERT INTO ledger_quarantine_resolutions (request_credit_id, resolution_kind, operator_id, resolution_reason, created_at_utc, force_credit_matures_at_utc, correction_deadline_at_utc)
VALUES (?, 'force_credit', 'alice', 'x', ?, ?, ?)`, qID, sqliteTimeText(later), sqliteTimeText(later), sqliteTimeText(later)); err == nil || !strings.Contains(err.Error(), evidenceArchivedUnpayableCode) {
		t.Fatalf("direct force-credit insert: %v", err)
	}
	// A marked credit's money, settled and quarantine columns are frozen,
	// and it can never be tombstoned.
	for _, stmt := range []string{
		`UPDATE ledger_request_credits SET gross_credits = gross_credits + 1 WHERE id = ?`,
		`UPDATE ledger_request_credits SET quarantined = 0 WHERE id = ?`,
		`UPDATE ledger_request_credits SET settled = 1 WHERE id = ?`,
	} {
		if _, err := f.store.db.Exec(stmt, qID); err == nil || !strings.Contains(err.Error(), "unpayable archived ledger_request_credits row is immutable") {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if _, err := f.store.db.Exec(`INSERT INTO settlement_evidence_archived_credits (request_credit_id, request_id, archive_id, spec022_verified, archived_at_utc) VALUES (?, ?, 1, 0, ?)`, qID, f.inputs["q"].RequestID, sqliteTimeText(later)); err == nil || !strings.Contains(err.Error(), "cannot be tombstoned") {
		t.Fatalf("tombstone of a marked credit: %v", err)
	}
	if _, err := f.store.db.Exec(`DELETE FROM settlement_evidence_archived_unpayable_credits WHERE request_credit_id = ?`, qID); err == nil {
		t.Fatal("a marker was deleted while its credit exists")
	}

	// Rerun: nothing is archived again, and the main lap (as an older
	// binary would) treats the marked requests as archived.
	report, err = f.store.RunEvidenceRetention(ctx, terminalTestOptions(dir, nil, false, true))
	if err != nil {
		t.Fatal(err)
	}
	if u := report.Unpayable; u == nil || u.EligibleRequests != 0 || u.DeletedRequests != 0 || u.Status != UnpayableArchiveStatusNothingEligible {
		t.Fatalf("rerun unpayable=%+v", report.Unpayable)
	}
	if got := scalar(t, f.store.db, `SELECT COUNT(*) FROM settlement_evidence_archived_unpayable_credits`); got != 2 {
		t.Fatalf("markers=%d want 2", got)
	}
	// A crash after the deletes committed but before the archive was marked
	// deleted: the resumed archive finds its requests marked, runs only the
	// journal step, and finishes without deleting or marking anything again.
	if _, err := f.store.db.Exec(`UPDATE settlement_evidence_archives SET status = ? WHERE kind = 'unpayable'`, evidenceArchiveStatusOffhostVerified); err != nil {
		t.Fatal(err)
	}
	report, err = f.store.RunEvidenceRetention(ctx, terminalTestOptions(dir, nil, false, true))
	if err != nil {
		t.Fatal(err)
	}
	if u := report.Unpayable; u == nil || u.DeletedRequests != 0 || u.Archives != 1 || u.Error != "" ||
		scalarText(t, f.store.db, `SELECT status FROM settlement_evidence_archives WHERE kind = 'unpayable'`) != evidenceArchiveStatusDeleted {
		t.Fatalf("resumed unpayable=%+v", report.Unpayable)
	}
	if got := scalar(t, f.store.db, `SELECT COUNT(*) FROM settlement_evidence_archived_unpayable_credits`); got != 2 {
		t.Fatalf("markers after resume=%d want 2", got)
	}
	if got := payableFigures(t, f); got != figuresBefore {
		t.Fatalf("payable figures changed on resume:\n%s\n%s", figuresBefore, got)
	}
	b, err := collectRequestEvidence(ctx, f.store.db, f.inputs["q"].RequestID)
	if err != nil {
		t.Fatal(err)
	}
	if archived, err := f.store.anyCreditArchived(ctx, f.store.db, b); err != nil || !archived {
		t.Fatalf("marked request not seen as archived: %v %v", archived, err)
	}
}

// Turning unpayable_enabled off (SIGHUP) stops the stage before it deletes;
// the pending archive is the stage's alone and resumes once it is back on.
func TestUnpayableArchiveKillSwitchStopsBeforeDeletionAndResumes(t *testing.T) {
	ctx := context.Background()
	f := newRetentionFixture(t, false)
	f.seed(t, "first")
	f.seed(t, "q")
	f.quarantine(t, "q")
	f.settle(t)
	later := f.windowEnd.AddDate(0, 0, 200)
	f.store.now = func() time.Time { return later }
	dir := t.TempDir()
	installed := terminalTestOptions(dir, nil, false, true)
	verifier := &recordingVerifier{}
	verifier.hook = func() {
		off := installed
		off.TerminalHolds.UnpayableEnabled = false
		f.store.SetEvidenceRetentionOptions(off)
	}
	opts := terminalTestOptions(dir, verifier.verify, false, true)
	f.store.SetEvidenceRetentionOptions(opts)
	// The first run only holds it (held_at must exist before the stage).
	if _, err := f.store.RunEvidenceRetention(ctx, terminalTestOptions(dir, nil, false, false)); err != nil {
		t.Fatal(err)
	}
	report, err := f.store.RunEvidenceRetention(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if u := report.Unpayable; u == nil || u.Status != UnpayableArchiveStatusDisabled || u.DeletedRequests != 0 || u.PendingArchiveID == 0 {
		t.Fatalf("unpayable=%+v", report.Unpayable)
	}
	// While off, every run names the pending archive (finality retention
	// waits behind it).
	if r, err := f.store.RunEvidenceRetention(ctx, terminalTestOptions(dir, nil, false, false)); err != nil || r.Unpayable == nil || r.Unpayable.PendingArchiveID == 0 || r.Unpayable.Status != UnpayableArchiveStatusOff {
		t.Fatalf("off run unpayable=%+v err=%v", r.Unpayable, err)
	}
	if f.hotRows(t, "q") != 3 || scalar(t, f.store.db, `SELECT COUNT(*) FROM settlement_evidence_archived_unpayable_credits`) != 0 {
		t.Fatal("deleted after the switch was turned off")
	}
	if got := scalarText(t, f.store.db, `SELECT status FROM settlement_evidence_archives WHERE kind = 'unpayable'`); got != evidenceArchiveStatusOffhostVerified {
		t.Fatalf("archive status=%q want pending", got)
	}
	// The main lap never resumes a never-payable archive.
	if rec, _, err := f.store.pendingEvidenceArchive(ctx, opts); err != nil || rec != nil {
		t.Fatalf("main lap pending archive=%+v err=%v", rec, err)
	}
	verifier.hook = nil
	f.store.SetEvidenceRetentionOptions(opts)
	report, err = f.store.RunEvidenceRetention(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if u := report.Unpayable; u == nil || u.DeletedRequests != 1 || u.Archives != 1 {
		t.Fatalf("resumed unpayable=%+v", report.Unpayable)
	}
	if f.hotRows(t, "q") != 0 || scalar(t, f.store.db, `SELECT COUNT(*) FROM settlement_evidence_archives WHERE kind = 'unpayable'`) != 1 {
		t.Fatal("the pending archive was not resumed")
	}
}

// Below the floor, or too young, nothing leaves.
func TestUnpayableArchiveRefusesBelowFloorAndKeepsYoungRequests(t *testing.T) {
	ctx := context.Background()
	f := newRetentionFixture(t, false)
	f.seed(t, "first")
	f.seed(t, "q")
	f.quarantine(t, "q")
	f.settle(t)
	dir := t.TempDir()
	// Fixture clock: 40 days after the window, under 90 days old.
	report, err := f.store.RunEvidenceRetention(ctx, terminalTestOptions(dir, nil, false, true))
	if err != nil {
		t.Fatal(err)
	}
	if u := report.Unpayable; u == nil || u.Status != UnpayableArchiveStatusNothingEligible || u.SkippedRequests[unpayableSkipTooYoung] != 1 {
		t.Fatalf("young unpayable=%+v", report.Unpayable)
	}
	later := f.windowEnd.AddDate(0, 0, 200)
	f.store.now = func() time.Time { return later }
	// An old credit quarantined ten days ago is young.
	if _, err := f.store.db.Exec(`UPDATE ledger_request_credits SET updated_at_utc = ? WHERE request_id = ?`, sqliteTimeText(later.AddDate(0, 0, -10)), f.inputs["q"].RequestID); err != nil {
		t.Fatal(err)
	}
	report, err = f.store.RunEvidenceRetention(ctx, terminalTestOptions(dir, nil, false, true))
	if err != nil {
		t.Fatal(err)
	}
	if u := report.Unpayable; u == nil || u.DeletedRequests != 0 || u.SkippedRequests[unpayableSkipTooYoung] != 1 || f.hotRows(t, "q") != 3 {
		t.Fatalf("recently quarantined unpayable=%+v", report.Unpayable)
	}
	if _, err := f.store.db.Exec(`UPDATE ledger_request_credits SET updated_at_utc = ? WHERE request_id = ?`, sqliteTimeText(f.windowEnd), f.inputs["q"].RequestID); err != nil {
		t.Fatal(err)
	}
	low := terminalTestOptions(dir, nil, false, true)
	low.TerminalHolds.After = 59 * 24 * time.Hour
	report, err = f.store.RunEvidenceRetention(ctx, low)
	if err != nil {
		t.Fatal(err)
	}
	if u := report.Unpayable; u == nil || u.Status != UnpayableArchiveStatusRefusedFloor {
		t.Fatalf("below floor unpayable=%+v", report.Unpayable)
	}
	floored := terminalTestOptions(dir, nil, false, true).WithTerminalHoldFloorDays(120)
	report, err = f.store.RunEvidenceRetention(ctx, floored)
	if err != nil {
		t.Fatal(err)
	}
	if u := report.Unpayable; u == nil || u.Status != UnpayableArchiveStatusRefusedFloor || f.hotRows(t, "q") != 3 {
		t.Fatalf("configured floor unpayable=%+v", report.Unpayable)
	}
}

// SPEC-022 R-15.13 predicate: only terminally unpayable requests qualify.
func TestUnpayableArchivePredicateExclusions(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	cutoff := now.AddDate(0, 0, -90)
	old := now.AddDate(0, 0, -120)
	base := func() (requestEvidenceBundle, map[int64]unpayableCreditFacts) {
		b := requestEvidenceBundle{
			requestID: "req",
			credits: []retentionCredit{
				{id: 1, quarantined: true, tsUTC: old, providerID: "p", scopeHash: SettlementAccountScopeHash("s")},
				{id: 2, tsUTC: old, providerID: "p", attemptN: 1, scopeHash: SettlementAccountScopeHash("s")},
			},
			evidence: map[string][]archiveRow{
				"settlement_route_snapshots": {{"id": int64(3), "account_scope": "s", "request_id": "req", "attempt_n": int64(1), "provider_id": "p", "route_snapshot_digest": "d"}},
				"settlement_receipt_verdicts": {{"id": int64(10), "provider_id": "p", "account_scope_hash": SettlementAccountScopeHash("s"), "attempt_n": int64(1), "closed": int64(1),
					"settlement_outcome": SettlementOutcomeZeroSettled, "receipt_result": "valid", "created_at_utc": sqliteTimeText(old), "updated_at_utc": sqliteTimeText(old.Add(time.Hour))}},
				"settlement_receipt_audit_outbox": {{"id": int64(20), "drained_at_utc": nil, "poisoned_at_utc": "2026-01-01T00:00:00Z"}},
			},
			outputJournal: []archiveRow{{"id": int64(30), "materialized_at_utc": "2026-01-01T00:00:00Z", "poisoned_at_utc": nil}},
		}
		facts := map[int64]unpayableCreditFacts{
			1: {mode: "legacy", touchedAt: sqliteTimeText(old)},
			2: {mode: RouteSnapshotModeEnforce, touchedAt: sqliteTimeText(old)},
		}
		return b, facts
	}
	first := map[string]int64{"p": 9}
	b, facts := base()
	reasons, skip := evaluateUnpayable(b, facts, first, cutoff, now, true)
	if skip != "" || reasons[1] != unpayableReasonQuarantineUnresolved || reasons[2] != unpayableReasonVerdictsNotPayable {
		t.Fatalf("baseline: reasons=%v skip=%q", reasons, skip)
	}
	// A void whose correction window closed is terminal too.
	b, facts = base()
	b.credits[0].resolutions = 1
	facts[1] = unpayableCreditFacts{touchedAt: sqliteTimeText(old), mode: "legacy", latestKind: resolutionKindVoid, latestAt: sqliteTimeText(old), latestDueAt: sqliteTimeText(old.Add(24 * time.Hour))}
	if reasons, skip := evaluateUnpayable(b, facts, first, cutoff, now, true); skip != "" || reasons[1] != unpayableReasonQuarantineVoided {
		t.Fatalf("closed void: reasons=%v skip=%q", reasons, skip)
	}
	cases := []struct {
		name   string
		want   string
		mutate func(b *requestEvidenceBundle, facts map[int64]unpayableCreditFacts, first map[string]int64)
	}{
		{"settled", unpayableSkipCreditSettled, func(b *requestEvidenceBundle, _ map[int64]unpayableCreditFacts, _ map[string]int64) {
			b.credits[1].settled = true
		}},
		{"payable", unpayableSkipCreditPayable, func(_ *requestEvidenceBundle, f map[int64]unpayableCreditFacts, _ map[string]int64) {
			f[2] = unpayableCreditFacts{touchedAt: sqliteTimeText(old), mode: RouteSnapshotModeEnforce, qualified: true}
		}},
		{"force credit", unpayableSkipForceCredit, func(b *requestEvidenceBundle, f map[int64]unpayableCreditFacts, _ map[string]int64) {
			b.credits[0].resolutions = 1
			f[1] = unpayableCreditFacts{touchedAt: sqliteTimeText(old), mode: "legacy", latestKind: resolutionKindCredit, latestAt: sqliteTimeText(old)}
		}},
		{"void correction open", unpayableSkipCorrectionOpen, func(b *requestEvidenceBundle, f map[int64]unpayableCreditFacts, _ map[string]int64) {
			b.credits[0].resolutions = 1
			f[1] = unpayableCreditFacts{touchedAt: sqliteTimeText(old), mode: "legacy", latestKind: resolutionKindVoid, latestAt: sqliteTimeText(old), latestDueAt: sqliteTimeText(now.Add(time.Hour))}
		}},
		{"void too recent", unpayableSkipTooYoung, func(b *requestEvidenceBundle, f map[int64]unpayableCreditFacts, _ map[string]int64) {
			b.credits[0].resolutions = 2
			f[1] = unpayableCreditFacts{touchedAt: sqliteTimeText(old), mode: "legacy", latestKind: resolutionKindVoid, latestAt: sqliteTimeText(now.AddDate(0, 0, -10)), latestDueAt: sqliteTimeText(now.AddDate(0, 0, -9))}
		}},
		{"card funded dispute", unpayableSkipCardFunded, func(_ *requestEvidenceBundle, f map[int64]unpayableCreditFacts, _ map[string]int64) {
			f[1] = unpayableCreditFacts{touchedAt: sqliteTimeText(old), mode: "legacy", cardFunded: true}
		}},
		{"legacy not payable", unpayableSkipNotEnforce, func(_ *requestEvidenceBundle, f map[int64]unpayableCreditFacts, _ map[string]int64) {
			f[2] = unpayableCreditFacts{touchedAt: sqliteTimeText(old), mode: "legacy"}
		}},
		{"quarantined under a held integrity hold", unpayableSkipIntegrityHeld, func(_ *requestEvidenceBundle, f map[int64]unpayableCreditFacts, _ map[string]int64) {
			f[1] = unpayableCreditFacts{touchedAt: sqliteTimeText(old), mode: "legacy", integrityHeld: true}
		}},
		{"enforce under a held integrity hold", unpayableSkipIntegrityHeld, func(_ *requestEvidenceBundle, f map[int64]unpayableCreditFacts, _ map[string]int64) {
			f[2] = unpayableCreditFacts{touchedAt: sqliteTimeText(old), mode: RouteSnapshotModeEnforce, integrityHeld: true}
		}},
		{"no verdict for the attempt", unpayableSkipNoClosedVerdict, func(b *requestEvidenceBundle, _ map[int64]unpayableCreditFacts, _ map[string]int64) {
			b.credits[1].attemptN = 2
		}},
		{"verified verdict", unpayableSkipPayableVerdict, func(b *requestEvidenceBundle, _ map[int64]unpayableCreditFacts, _ map[string]int64) {
			b.evidence["settlement_receipt_verdicts"][0]["settlement_outcome"] = SettlementOutcomeVerified
		}},
		{"pending verdict", retentionSkipVerdictOpen, func(b *requestEvidenceBundle, _ map[int64]unpayableCreditFacts, _ map[string]int64) {
			b.evidence["settlement_receipt_verdicts"][0]["settlement_outcome"] = SettlementOutcomePending
		}},
		{"open verdict", retentionSkipVerdictOpen, func(b *requestEvidenceBundle, _ map[int64]unpayableCreditFacts, _ map[string]int64) {
			b.evidence["settlement_receipt_verdicts"][0]["closed"] = int64(0)
		}},
		{"first verified verdict", retentionSkipFirstVerified, func(_ *requestEvidenceBundle, _ map[int64]unpayableCreditFacts, first map[string]int64) {
			first["p"] = 10
		}},
		{"verdict closed recently", unpayableSkipTooYoung, func(b *requestEvidenceBundle, _ map[int64]unpayableCreditFacts, _ map[string]int64) {
			b.evidence["settlement_receipt_verdicts"][0]["updated_at_utc"] = sqliteTimeText(now.AddDate(0, 0, -89))
		}},
		{"old credit quarantined recently", unpayableSkipTooYoung, func(_ *requestEvidenceBundle, f map[int64]unpayableCreditFacts, _ map[string]int64) {
			f[1] = unpayableCreditFacts{mode: "legacy", touchedAt: sqliteTimeText(now.AddDate(0, 0, -1))}
		}},
		{"credit write time unreadable", unpayableSkipTooYoung, func(_ *requestEvidenceBundle, f map[int64]unpayableCreditFacts, _ map[string]int64) {
			f[1] = unpayableCreditFacts{mode: "legacy"}
		}},
		{"credit recent", unpayableSkipTooYoung, func(b *requestEvidenceBundle, _ map[int64]unpayableCreditFacts, _ map[string]int64) {
			b.credits[0].tsUTC = now.AddDate(0, 0, -30)
		}},
		{"outbox undelivered", retentionSkipOutboxUndelivered, func(b *requestEvidenceBundle, _ map[int64]unpayableCreditFacts, _ map[string]int64) {
			b.evidence["settlement_receipt_audit_outbox"][0]["poisoned_at_utc"] = nil
		}},
		{"output journal open", retentionSkipOutputJournal, func(b *requestEvidenceBundle, _ map[int64]unpayableCreditFacts, _ map[string]int64) {
			b.outputJournal[0]["materialized_at_utc"] = nil
		}},
		{"relay blind", retentionSkipRelayBlind, func(b *requestEvidenceBundle, _ map[int64]unpayableCreditFacts, _ map[string]int64) {
			b.evidence["settlement_route_snapshots"][0]["paid_entrypoint"] = PaidEntrypointRelayBlindChat
		}},
		{"pool proven pending", retentionSkipPoolProvenUnrolled, func(b *requestEvidenceBundle, _ map[int64]unpayableCreditFacts, _ map[string]int64) {
			b.poolProvenUnrolled = true
		}},
		{"route journal unmirrored", retentionSkipRouteJournal, func(b *requestEvidenceBundle, _ map[int64]unpayableCreditFacts, _ map[string]int64) {
			b.routeJournal = []archiveRow{{"account_scope": "s", "request_id": "req", "attempt_n": int64(1), "provider_id": "p", "route_snapshot_digest": "d", "mirrored_at_utc": nil}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, facts := base()
			first := map[string]int64{"p": 9}
			tc.mutate(&b, facts, first)
			if reasons, skip := evaluateUnpayable(b, facts, first, cutoff, now, true); skip != tc.want {
				t.Fatalf("reasons=%v skip=%q want %q", reasons, skip, tc.want)
			}
		})
	}
	if _, skip := evaluateUnpayable(requestEvidenceBundle{}, nil, first, cutoff, now, true); skip != retentionSkipNoCredit {
		t.Fatalf("no credit: %q", skip)
	}
	b, facts = base()
	if _, skip := evaluateUnpayable(b, facts, first, time.Time{}, now, true); skip != unpayableSkipTooYoung {
		t.Fatalf("off: %q", skip)
	}
}

// SPEC-022 R-15.2 (v0.4.29): a payable request held only by a quarantined
// verdict leaves through the normal archive once older than after_days. Its
// credit keeps its tombstone and stays payable; the quarantined verdict is
// counted. Off, or younger, it stays hot.
func TestTerminalHoldArchivesPayableQuarantinedVerdictRequest(t *testing.T) {
	ctx := context.Background()
	f := newRetentionFixture(t, false)
	f.seed(t, "first")
	in := f.seed(t, "qv")
	// A second attempt of the same request whose verdict was quarantined.
	cols := planStringsForTest(t, f, `SELECT name FROM pragma_table_info('settlement_receipt_verdicts') WHERE name NOT IN ('id', 'attempt_n', 'settlement_outcome')`)
	if _, err := f.store.db.Exec(`INSERT INTO settlement_receipt_verdicts (attempt_n, settlement_outcome, `+strings.Join(cols, ", ")+`)
SELECT attempt_n + 1, 'quarantined', `+strings.Join(cols, ", ")+` FROM settlement_receipt_verdicts WHERE request_id = ?`, in.RequestID); err != nil {
		t.Fatal(err)
	}
	f.settle(t)
	x := &RetentionEarningsFixture{f: f}
	dir := t.TempDir()
	id := f.creditID(t, "qv")
	if scalar(t, f.store.db, `SELECT settled FROM ledger_request_credits WHERE id = ?`, id) != 1 {
		t.Fatal("fixture credit did not settle")
	}
	// Younger than after_days: held.
	if _, err := f.store.RunEvidenceRetention(ctx, terminalTestOptions(dir, nil, true, false)); err != nil {
		t.Fatal(err)
	}
	if got := f.holdReason(t, "qv"); got != retentionSkipVerdictQuarantined {
		t.Fatalf("hold=%q", got)
	}
	later := f.windowEnd.AddDate(0, 0, 200)
	f.store.now = func() time.Time { return later }
	// Off: still held.
	if _, err := f.store.RunEvidenceRetention(ctx, terminalTestOptions(dir, nil, false, false)); err != nil {
		t.Fatal(err)
	}
	if f.holdReason(t, "qv") != retentionSkipVerdictQuarantined || f.hotRows(t, "qv") != 4 {
		t.Fatal("archived while off")
	}
	x.DrainEarningsRollup(t)
	figuresBefore := payableFigures(t, f)
	earningsBefore := x.Earnings(t, in.ProviderID)
	report, err := f.store.RunEvidenceRetention(ctx, terminalTestOptions(dir, nil, true, false))
	if err != nil {
		t.Fatal(err)
	}
	if report.DeletedRequests != 1 || f.hotRows(t, "qv") != 0 || f.holdReason(t, "qv") != "" {
		t.Fatalf("report=%+v hot=%d", report, f.hotRows(t, "qv"))
	}
	if scalar(t, f.store.db, `SELECT COUNT(*) FROM settlement_evidence_archived_credits WHERE request_credit_id = ?`, id) != 1 ||
		scalar(t, f.store.db, `SELECT COUNT(*) FROM spec022_payable_request_credits WHERE id = ?`, id) != 1 {
		t.Fatal("the archived credit is not payable through its tombstone")
	}
	if got := payableFigures(t, f); got != figuresBefore {
		t.Fatalf("payable figures changed:\n%s\n%s", figuresBefore, got)
	}
	x.DrainEarningsRollup(t)
	if got := x.Earnings(t, in.ProviderID); got != earningsBefore {
		t.Fatalf("earnings changed:\n%s\n%s", earningsBefore, got)
	}
	if got := scalar(t, f.store.db, `SELECT COALESCE(SUM(verdict_count), 0) FROM settlement_evidence_archived_verdict_counts WHERE settlement_outcome = 'quarantined'`); got != 1 {
		t.Fatalf("archived quarantined verdicts=%d want 1", got)
	}
	// A terminal hold archives quarantined verdict counts: it commits with 24.
	if got := scalar(t, f.store.db, `SELECT contract FROM billing_compat_floor WHERE id = 1`); got != 24 {
		t.Fatalf("payable terminal hold recorded floor %d want 24", got)
	}
}

// SPEC-022 R-15.2 (v0.4.29): the terminal hold also waives an open
// finality, skipping the selection precheck, and freezes only the scopes
// that closed. Off, the request stays held.
func TestTerminalHoldWaivesFinalityOpen(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason string
		setup  func(t *testing.T, f *retentionFixture, in SettlementVerifyInput)
		frozen int64
	}{
		{"finality open", retentionSkipFinalityOpen, func(t *testing.T, f *retentionFixture, in SettlementVerifyInput) {
			prev := frozenRequestFinalityFunc
			t.Cleanup(func() { frozenRequestFinalityFunc = prev })
			frozenRequestFinalityFunc = func(s *Store, ctx context.Context, req archivedRequest, now int64) ([]frozenFinality, bool, error) {
				if req.RequestID == in.RequestID {
					return nil, false, nil
				}
				return prev(s, ctx, req, now)
			}
		}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newRetentionFixture(t, false)
			f.seed(t, "first")
			in := f.seed(t, "w")
			f.settle(t)
			tc.setup(t, f, in)
			dir := t.TempDir()
			later := f.windowEnd.AddDate(0, 0, 200)
			f.store.now = func() time.Time { return later }
			if _, err := f.store.RunEvidenceRetention(ctx, terminalTestOptions(dir, nil, false, false)); err != nil {
				t.Fatal(err)
			}
			if got := f.holdReason(t, "w"); got != tc.reason || f.hotRows(t, "w") == 0 {
				t.Fatalf("off: hold=%q hot=%d", got, f.hotRows(t, "w"))
			}
			figuresBefore := payableFigures(t, f)
			report, err := f.store.RunEvidenceRetention(ctx, terminalTestOptions(dir, nil, true, false))
			if err != nil {
				t.Fatal(err)
			}
			if report.DeletedRequests != 1 || f.hotRows(t, "w") != 0 || f.holdReason(t, "w") != "" {
				t.Fatalf("report=%+v hot=%d hold=%q", report, f.hotRows(t, "w"), f.holdReason(t, "w"))
			}
			id := f.creditID(t, "w")
			if scalar(t, f.store.db, `SELECT COUNT(*) FROM spec022_payable_request_credits WHERE id = ?`, id) != 1 {
				t.Fatal("the archived credit is not payable through its tombstone")
			}
			if got := payableFigures(t, f); got != figuresBefore {
				t.Fatalf("payable figures changed:\n%s\n%s", figuresBefore, got)
			}
			if got := scalar(t, f.store.db, `SELECT COUNT(*) FROM settlement_evidence_archived_finality WHERE request_id = ?`, in.RequestID); got != tc.frozen {
				t.Fatalf("frozen finality rows=%d want %d", got, tc.frozen)
			}
		})
	}
}

// A run honours the installed (reloaded) switches as well as its own.
func TestTerminalHoldCutoffFollowsInstalledSwitch(t *testing.T) {
	f := newRetentionFixture(t, false)
	opts := terminalTestOptions(t.TempDir(), nil, true, true)
	now := f.store.nowUTC()
	if f.store.terminalHoldCutoff(opts, true, now).IsZero() || f.store.terminalHoldCutoff(opts, false, now).IsZero() {
		t.Fatal("no cutoff without installed options")
	}
	off := opts
	off.TerminalHolds.UnpayableEnabled = false
	f.store.SetEvidenceRetentionOptions(off)
	if !f.store.terminalHoldCutoff(opts, true, now).IsZero() || f.store.terminalHoldCutoff(opts, false, now).IsZero() {
		t.Fatal("installed switch ignored")
	}
	off.Enabled = false
	f.store.SetEvidenceRetentionOptions(off)
	if !f.store.terminalHoldCutoff(opts, false, now).IsZero() {
		t.Fatal("retention kill switch ignored")
	}
	// A SIGHUP that raises after_days applies at once; one that lowers it
	// does not.
	raised := opts
	raised.TerminalHolds.After = 365 * 24 * time.Hour
	f.store.SetEvidenceRetentionOptions(raised)
	if got := f.store.terminalHoldCutoff(opts, true, now); !got.Equal(now.Add(-raised.TerminalHolds.After).UTC()) {
		t.Fatalf("raised cutoff=%v", got)
	}
	lowered := opts
	lowered.TerminalHolds.After = 61 * 24 * time.Hour
	f.store.SetEvidenceRetentionOptions(lowered)
	if got := f.store.terminalHoldCutoff(opts, true, now); !got.Equal(now.Add(-opts.TerminalHolds.After).UTC()) {
		t.Fatalf("lowered cutoff=%v", got)
	}
}

func planStringsForTest(t *testing.T, f *retentionFixture, query string) []string {
	t.Helper()
	rows, err := f.store.db.Query(query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}
