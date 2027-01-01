package billing

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// SPEC-022 R-15.12: frozen settlement finality rows past the window are
// exported to a verified archive, marked, and deleted; nothing else changes.

func finalityRetentionTestOptions(dir string) FinalityRetentionOptions {
	return FinalityRetentionOptions{
		Enabled:             true,
		Retention:           90 * 24 * time.Hour,
		RequestLogRetention: 14 * 24 * time.Hour,
		GatewayHoldHorizon:  48 * time.Hour,
		ArchiveDir:          dir,
		BatchSize:           2,
		MaxWriteHold:        time.Minute,
		MaxRowsPerArchive:   100,
		RunBudget:           time.Hour,
	}
}

// newFinalityFixture archives four requests (the fifth holds the provider's
// first verified verdict and stays hot), so four frozen finality rows exist.
func newFinalityFixture(t *testing.T) *retentionFixture {
	t.Helper()
	f := newRetentionFixture(t, false)
	for _, suffix := range []string{"first", "a", "b", "c", "d"} {
		f.seed(t, suffix)
	}
	f.settle(t)
	report, err := f.store.RunEvidenceRetention(context.Background(), retentionTestOptions(t.TempDir(), nil))
	if err != nil || report.DeletedRequests != 4 {
		t.Fatalf("evidence retention=%+v err=%v", report, err)
	}
	if n := finalityRows(t, f.store); n != 4 {
		t.Fatalf("frozen finality rows=%d want 4", n)
	}
	return f
}

func finalityRows(t *testing.T, store *Store) int64 {
	t.Helper()
	return scalar(t, store.db, `SELECT COUNT(*) FROM settlement_evidence_archived_finality`)
}

func (f *retentionFixture) advance(d time.Duration) {
	now := f.store.nowUTC().Add(d)
	f.store.now = func() time.Time { return now }
}

func TestFinalityRetentionExportsVerifiesAndPrunes(t *testing.T) {
	ctx := context.Background()
	f := newFinalityFixture(t)
	b := f.inputs["b"]
	tombstones := scalar(t, f.store.db, `SELECT COUNT(*) FROM settlement_evidence_archived_credits`)
	payable := scalar(t, f.store.db, `SELECT COALESCE(SUM(gross_credits), 0) FROM spec022_payable_request_credits`)
	// Off by default, and never below the window.
	if r, err := f.store.RunFinalityRetention(ctx, FinalityRetentionOptions{}); err != nil || r.Status != FinalityRetentionStatusOff {
		t.Fatalf("disabled run=%+v err=%v", r, err)
	}
	dir := t.TempDir()
	f.advance(60 * 24 * time.Hour)
	r, err := f.store.RunFinalityRetention(ctx, finalityRetentionTestOptions(dir))
	if err != nil || r.Status != FinalityRetentionStatusNothingDue || r.ExportedRows != 0 || !r.CaughtUp || finalityRows(t, f.store) != 4 {
		t.Fatalf("young run=%+v err=%v", r, err)
	}
	// Before the prune, a direct lookup answers from the frozen row.
	frozen, found, err := f.store.RequestSettlementFinality(ctx, b.AccountScope, b.RequestID, f.store.nowUTC().UnixMilli())
	if err != nil || !found || !frozen.Closed {
		t.Fatalf("frozen lookup=%+v found=%v err=%v", frozen, found, err)
	}

	f.advance(40 * 24 * time.Hour)
	r, err = f.store.RunFinalityRetention(ctx, finalityRetentionTestOptions(dir))
	if err != nil {
		t.Fatalf("run: %+v %v", r, err)
	}
	// The table's highest rowid always stays.
	if r.Status != FinalityRetentionStatusPruned || r.Archives != 1 || r.PrunedArchives != 1 || r.ExportedRows != 3 || r.PrunedRows != 3 || r.SkippedRows != 0 || r.FloorDays != 35 {
		t.Fatalf("prune run=%+v", r)
	}
	if n := finalityRows(t, f.store); n != 1 {
		t.Fatalf("rows left=%d want 1", n)
	}
	if got := compatFloorForTest(t, f.store); got != billingCompatContractFinalityRetention || billingCompatContract != 23 {
		t.Fatalf("compat floor=%d contract=%d, want 23", got, billingCompatContract)
	}
	if r.HorizonUTC != r.CutoffUTC {
		t.Fatalf("horizon=%q want the cutoff %q", r.HorizonUTC, r.CutoffUTC)
	}
	if n := scalar(t, f.store.db, `SELECT COUNT(*) FROM settlement_finality_archive_marks m JOIN settlement_finality_archives a ON a.id = m.finality_archive_id AND a.sha256 = m.sha256`); n != 1 {
		t.Fatalf("marks=%d want 1", n)
	}
	// The archive verifies from the file alone and holds the deleted rows.
	var file string
	if err := f.store.db.QueryRow(`SELECT file_name FROM settlement_finality_archives WHERE status = 'pruned' AND pruned_rows = 3`).Scan(&file); err != nil {
		t.Fatal(err)
	}
	manifest, err := VerifyFinalityArchiveFile(filepath.Join(dir, file))
	if err != nil || manifest.RowCounts[finalityArchiveTable] != 3 || manifest.Format != finalityArchiveFormat {
		t.Fatalf("verify err=%v manifest=%+v", err, manifest)
	}
	// Money inputs are untouched: tombstones and payable totals.
	if got := scalar(t, f.store.db, `SELECT COUNT(*) FROM settlement_evidence_archived_credits`); got != tombstones {
		t.Fatalf("tombstones %d -> %d", tombstones, got)
	}
	if got := scalar(t, f.store.db, `SELECT COALESCE(SUM(gross_credits), 0) FROM spec022_payable_request_credits`); got != payable {
		t.Fatalf("payable %d -> %d", payable, got)
	}
	// Past the window a direct lookup answers not found, as a bound lookup
	// already did once request_log was pruned (R-15.12).
	if got, found, err := f.store.RequestSettlementFinality(ctx, b.AccountScope, b.RequestID, f.store.nowUTC().UnixMilli()); err != nil || found {
		t.Fatalf("lookup after prune=%+v found=%v err=%v, want not found", got, found, err)
	}
	// A second run deletes nothing more, and evidence retention never
	// re-freezes a pruned request.
	r, err = f.store.RunFinalityRetention(ctx, finalityRetentionTestOptions(dir))
	if err != nil || r.Status != FinalityRetentionStatusNothingDue || r.PrunedRows != 0 || r.Archives != 0 {
		t.Fatalf("second run=%+v err=%v", r, err)
	}
	if _, err := f.store.RunEvidenceRetention(ctx, retentionTestOptions(t.TempDir(), nil)); err != nil {
		t.Fatal(err)
	}
	if n := finalityRows(t, f.store); n != 1 {
		t.Fatalf("rows after evidence retention=%d want 1", n)
	}
}

// The no-delete trigger refuses a delete unless the row's evidence archive
// is marked and the row is older than the horizon.
func TestFinalityRetentionTriggerGuardsDeletes(t *testing.T) {
	f := newFinalityFixture(t)
	db := f.store.db
	del := func() error {
		_, err := db.Exec(`DELETE FROM settlement_evidence_archived_finality WHERE rowid = (SELECT MIN(rowid) FROM settlement_evidence_archived_finality)`)
		return err
	}
	if err := del(); err == nil || !strings.Contains(err.Error(), "permanent") {
		t.Fatalf("unmarked delete err=%v", err)
	}
	archiveID := scalar(t, db, `SELECT archive_id FROM settlement_evidence_archived_finality ORDER BY rowid LIMIT 1`)
	if _, err := db.Exec(finalityRetentionMarkSQL, archiveID, 99, strings.Repeat("a", 64), "x"); err != nil {
		t.Fatal(err)
	}
	if err := del(); err == nil {
		t.Fatal("marked delete without a horizon went through")
	}
	archivedAt := f.store.nowUTC()
	if _, err := db.Exec(`INSERT INTO settlement_finality_retention_state (id, finality_pruned_before_utc, updated_at_utc) VALUES (1, ?, 'x')`, sqliteTimeText(archivedAt.Add(-time.Hour))); err != nil {
		t.Fatal(err)
	}
	if err := del(); err == nil {
		t.Fatal("delete of a row younger than the horizon went through")
	}
	// The horizon only moves forward, and marks are append-only.
	if _, err := db.Exec(`UPDATE settlement_finality_retention_state SET finality_pruned_before_utc = ?`, sqliteTimeText(archivedAt.Add(-2*time.Hour))); err == nil {
		t.Fatal("horizon moved back")
	}
	if _, err := db.Exec(`DELETE FROM settlement_finality_archive_marks`); err == nil {
		t.Fatal("mark deleted")
	}
	if _, err := db.Exec(`UPDATE settlement_finality_retention_state SET finality_pruned_before_utc = ?`, sqliteTimeText(archivedAt.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	if err := del(); err != nil {
		t.Fatalf("marked, old delete: %v", err)
	}
	// A restart keeps the trigger without rewriting the schema.
	var before, after int64
	_ = db.QueryRow(`PRAGMA schema_version`).Scan(&before)
	if err := f.store.ensureFinalityRetentionTables(context.Background()); err != nil {
		t.Fatal(err)
	}
	_ = db.QueryRow(`PRAGMA schema_version`).Scan(&after)
	if before != after {
		t.Fatalf("schema version %d -> %d on a second ensure", before, after)
	}
}

// The code refuses a window below max(35 days, request_log retention + 8
// days, gateway hold horizon).
func TestFinalityRetentionRefusesBelowFloor(t *testing.T) {
	ctx := context.Background()
	f := newFinalityFixture(t)
	f.advance(400 * 24 * time.Hour)
	for name, mutate := range map[string]func(*FinalityRetentionOptions){
		"under 35 days":         func(o *FinalityRetentionOptions) { o.Retention = 34 * 24 * time.Hour },
		"inside request_log":    func(o *FinalityRetentionOptions) { o.RequestLogRetention = 85 * 24 * time.Hour },
		"inside gateway hold":   func(o *FinalityRetentionOptions) { o.GatewayHoldHorizon = 91 * 24 * time.Hour },
		"unknown request_log":   func(o *FinalityRetentionOptions) { o.RequestLogRetention = 0 },
		"request_log rounds up": func(o *FinalityRetentionOptions) { o.RequestLogRetention = 82*24*time.Hour + time.Minute },
	} {
		opts := finalityRetentionTestOptions(t.TempDir())
		mutate(&opts)
		r, err := f.store.RunFinalityRetention(ctx, opts)
		if !errors.Is(err, errFinalityRetentionFloor) || r.Status != FinalityRetentionStatusRefusedFloor {
			t.Errorf("%s: report=%+v err=%v", name, r, err)
		}
	}
	if n := finalityRows(t, f.store); n != 4 {
		t.Fatalf("rows=%d after refused runs", n)
	}
}

// A failing off-host check deletes nothing and the next run resumes the
// same archive; a file changed on disk is refused, marked failed, and its
// rows are exported again.
func TestFinalityRetentionOffhostRefusalAndInvalidArchive(t *testing.T) {
	ctx := context.Background()
	f := newFinalityFixture(t)
	f.advance(100 * 24 * time.Hour)
	dir := t.TempDir()
	opts := finalityRetentionTestOptions(dir)
	failing := &recordingVerifier{err: errors.New("no off-host copy")}
	opts.OffhostVerifier = failing.verify
	r, err := f.store.RunFinalityRetention(ctx, opts)
	if err != nil || r.Status != FinalityRetentionStatusOffhostUnverifed || r.PrunedRows != 0 || len(failing.calls) != 1 || finalityRows(t, f.store) != 4 {
		t.Fatalf("refused run=%+v err=%v calls=%v", r, err, failing.calls)
	}
	if n := scalar(t, f.store.db, `SELECT COUNT(*) FROM settlement_finality_archive_marks`); n != 0 {
		t.Fatal("marked before the off-host check passed")
	}
	// Corrupt the pending file: the run refuses it and deletes nothing.
	var file string
	if err := f.store.db.QueryRow(`SELECT file_name FROM settlement_finality_archives WHERE status = 'exported'`).Scan(&file); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, file)
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	bad := append([]byte(nil), good...)
	bad[len(bad)/2] ^= 0xff
	if err := os.WriteFile(path, bad, 0o600); err != nil {
		t.Fatal(err)
	}
	ok := &recordingVerifier{}
	opts.OffhostVerifier = ok.verify
	r, err = f.store.RunFinalityRetention(ctx, opts)
	if err == nil || r.Status != FinalityRetentionStatusInvalid || finalityRows(t, f.store) != 4 {
		t.Fatalf("invalid run=%+v err=%v", r, err)
	}
	if n := scalar(t, f.store.db, `SELECT COUNT(*) FROM settlement_finality_archives WHERE status = 'failed'`); n != 1 {
		t.Fatal("corrupt archive not failed")
	}
	if c := scalar(t, f.store.db, `SELECT export_cursor_rowid FROM settlement_finality_retention_state`); c != 0 {
		t.Fatalf("cursor after a failed archive=%d want 0", c)
	}
	// The next run exports the rows again and prunes them.
	r, err = f.store.RunFinalityRetention(ctx, opts)
	if err != nil || r.Status != FinalityRetentionStatusPruned || r.Archives != 1 || r.PrunedRows != 3 || len(ok.calls) != 1 {
		t.Fatalf("re-export run=%+v err=%v calls=%v", r, err, ok.calls)
	}
}

// A row whose evidence archive is still pending stops the walk; one whose
// evidence archive failed is passed and kept for good.
func TestFinalityRetentionKeepsRowsOfUnfinishedArchives(t *testing.T) {
	ctx := context.Background()
	f := newFinalityFixture(t)
	f.advance(100 * 24 * time.Hour)
	archiveID := scalar(t, f.store.db, `SELECT archive_id FROM settlement_evidence_archived_finality ORDER BY rowid LIMIT 1`)
	if _, err := f.store.db.Exec(`UPDATE settlement_evidence_archives SET status = 'exported' WHERE id = ?`, archiveID); err != nil {
		t.Fatal(err)
	}
	r, err := f.store.RunFinalityRetention(ctx, finalityRetentionTestOptions(t.TempDir()))
	if err != nil || r.Status != FinalityRetentionStatusNothingDue || r.ExportedRows != 0 || r.ExportCursor != 0 || finalityRows(t, f.store) != 4 {
		t.Fatalf("pending-archive run=%+v err=%v", r, err)
	}
	if _, err := f.store.db.Exec(`UPDATE settlement_evidence_archives SET status = 'failed' WHERE id = ?`, archiveID); err != nil {
		t.Fatal(err)
	}
	kept := scalar(t, f.store.db, `SELECT COUNT(*) FROM settlement_evidence_archived_finality WHERE archive_id = ?`, archiveID)
	r, err = f.store.RunFinalityRetention(ctx, finalityRetentionTestOptions(t.TempDir()))
	// Every row but the table's highest rowid, which stops the walk.
	if err != nil || r.KeptRows != kept-1 || r.ExportedRows != 0 {
		t.Fatalf("failed-archive run=%+v err=%v kept=%d", r, err, kept)
	}
	if n := scalar(t, f.store.db, `SELECT COUNT(*) FROM settlement_evidence_archived_finality WHERE archive_id = ?`, archiveID); n != kept {
		t.Fatalf("rows of a failed evidence archive deleted: %d of %d left", n, kept)
	}
}

// The kill switch stops a run at its next transaction; the next run resumes
// the verified archive without writing another.
func TestFinalityRetentionKillSwitchAndResume(t *testing.T) {
	ctx := context.Background()
	f := newFinalityFixture(t)
	f.advance(100 * 24 * time.Hour)
	dir := t.TempDir()
	opts := finalityRetentionTestOptions(dir)
	opts.BatchSize = 1
	calls := 0
	verifier := &recordingVerifier{hook: func() {
		calls++
		off := opts
		off.Enabled = false
		f.store.SetFinalityRetentionOptions(off)
	}}
	opts.OffhostVerifier = verifier.verify
	r, err := f.store.RunFinalityRetention(ctx, opts)
	if err != nil || r.Status != FinalityRetentionStatusDisabled || r.PrunedRows != 0 || finalityRows(t, f.store) != 4 {
		t.Fatalf("killed run=%+v err=%v", r, err)
	}
	if st := scalar(t, f.store.db, `SELECT COUNT(*) FROM settlement_finality_archives WHERE status = 'verified'`); st != 1 {
		t.Fatal("archive not left verified")
	}
	f.store.SetFinalityRetentionOptions(opts)
	r, err = f.store.RunFinalityRetention(ctx, opts)
	if err != nil || r.Status != FinalityRetentionStatusPruned || r.Archives != 0 || r.PrunedArchives != 1 || r.PrunedRows != 3 || calls != 1 {
		t.Fatalf("resumed run=%+v err=%v verifier calls=%d", r, err, calls)
	}
}
