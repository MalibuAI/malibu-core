package journal

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

func testJournal(t *testing.T, mutate func(*Options)) *Journal {
	t.Helper()
	opts := Options{Dir: filepath.Join(t.TempDir(), "settlement-journal"), Fsync: true}
	if mutate != nil {
		mutate(&opts)
	}
	j, err := Open(opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = j.Close() })
	return j
}

func TestSettlementJournalRelayBlindMetadataRoundTrip(t *testing.T) {
	j := testJournal(t, nil)
	rec := effect("req-relay-blind")
	rec.RelayBlind = &storage.RelayBlindMetadata{
		RequestedPrivacyMode: "relay_blind_required", EffectivePrivacyOutcome: "relay_blind_satisfied",
		EnvelopeDigest: "envelope", KeyRecordDigest: "key-record", KID: "kid",
		ProviderBindingDigest: "provider-binding", InputTokenUpperBound: 8, MaxOutputTokens: 12,
	}
	if err := j.WriteEffect(rec); err != nil {
		t.Fatal(err)
	}
	scan, err := j.Scan()
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Unsealed) != 1 || scan.Unsealed[0].RelayBlind == nil || *scan.Unsealed[0].RelayBlind != *rec.RelayBlind {
		t.Fatalf("round trip record=%+v", scan.Unsealed)
	}
}

func effect(requestID string) Record {
	return Record{
		AccountID:        "acct_j",
		RequestID:        requestID,
		WindowDate:       "2026-05-29",
		PromptTokens:     8,
		CompletionTokens: 12,
		TotalTokens:      20,
		MaxTotalTokens:   20,
		TokenSource:      "provider_reported",
		Outcome:          "ok",
	}
}

// recordingFile wraps the REAL segment file and records the call order, so
// the fsync assertion below is about production behavior and not about a
// stubbed-out file.
type recordingFile struct {
	inner fileHandle
	calls *[]string
}

func (f recordingFile) Write(p []byte) (int, error) {
	*f.calls = append(*f.calls, "write")
	return f.inner.Write(p)
}

func (f recordingFile) Sync() error {
	*f.calls = append(*f.calls, "sync")
	return f.inner.Sync()
}

func (f recordingFile) Close() error { return f.inner.Close() }

// TestSettlementJournal_EffectWriteFsyncs pins THE load-bearing property of
// this package: an effect record is on stable storage before WriteEffect
// returns, i.e. before the settle attempt it describes begins. Without it the
// journal degrades to "durable unless the machine actually loses power",
// which is most of the failure classes issue #763 exists to cover.
//
// It also pins the other half of the contract: seals are NOT fsynced. A seal
// costs one idempotent re-drive if lost, so paying a second fsync per billed
// request for it would be a pure latency tax.
//
// This test must never be skipped. If it becomes awkward, the guard to keep
// is "Sync fired, after the write, before the return" — nothing else here is
// load-bearing.
func TestSettlementJournal_EffectWriteFsyncs(t *testing.T) {
	var calls []string
	j := testJournal(t, nil)
	j.wrapFile = func(f fileHandle) fileHandle { return recordingFile{inner: f, calls: &calls} }

	if err := j.WriteEffect(effect("req-fsync")); err != nil {
		t.Fatalf("WriteEffect: %v", err)
	}
	if len(calls) != 2 || calls[0] != "write" || calls[1] != "sync" {
		t.Fatalf("WriteEffect call sequence = %v, want [write sync] — the effect record MUST be fsynced "+
			"BEFORE WriteEffect returns, or a power loss between the arm and the settle loses the bill", calls)
	}

	if err := j.WriteSeal(Key{AccountID: "acct_j", RequestID: "req-fsync", Effect: EffectSettle}, SealSettled); err != nil {
		t.Fatalf("WriteSeal: %v", err)
	}
	if len(calls) != 3 || calls[2] != "write" {
		t.Fatalf("WriteSeal call sequence = %v, want a trailing bare write — seals must NOT fsync "+
			"(a lost seal costs one idempotent re-drive, not a bill)", calls)
	}
}

func TestSettlementJournal_DirAndFileModesAreTight(t *testing.T) {
	j := testJournal(t, nil)
	if err := j.WriteEffect(effect("req-modes")); err != nil {
		t.Fatalf("WriteEffect: %v", err)
	}
	info, err := os.Stat(j.Dir())
	if err != nil {
		t.Fatalf("stat dir: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o700 {
		t.Fatalf("journal dir mode=%o want 0700", got)
	}
	names, err := segmentNames(j.Dir())
	if err != nil || len(names) != 1 {
		t.Fatalf("segmentNames=%v err=%v want exactly one segment", names, err)
	}
	segInfo, err := os.Stat(filepath.Join(j.Dir(), names[0]))
	if err != nil {
		t.Fatalf("stat segment: %v", err)
	}
	if got := segInfo.Mode().Perm(); got != 0o600 {
		t.Fatalf("segment mode=%o want 0600", got)
	}
	// The journal carries billing identity, never conversation content.
	raw, err := os.ReadFile(filepath.Join(j.Dir(), names[0]))
	if err != nil {
		t.Fatalf("read segment: %v", err)
	}
	var rec Record
	if err := json.Unmarshal([]byte(strings.TrimSpace(string(raw))), &rec); err != nil {
		t.Fatalf("segment line is not a v1 record: %v (%s)", err, raw)
	}
	if rec.Version != RecordVersion || rec.Kind != KindEffect || rec.Effect != EffectSettle {
		t.Fatalf("record=%+v want v%d effect/settle", rec, RecordVersion)
	}
	if rec.WrittenAtUnixMS == 0 {
		t.Fatal("record has no write timestamp; the recovery grace window depends on it")
	}
}

func TestSettlementJournal_TornTailLineIgnored(t *testing.T) {
	j := testJournal(t, nil)
	if err := j.WriteEffect(effect("req-a")); err != nil {
		t.Fatalf("WriteEffect a: %v", err)
	}
	if err := j.WriteEffect(effect("req-b")); err != nil {
		t.Fatalf("WriteEffect b: %v", err)
	}
	names, _ := segmentNames(j.Dir())
	path := filepath.Join(j.Dir(), names[0])
	// A crash mid-append: a partial line with no terminating newline. The
	// fsync'd prefix is intact; only the tail is garbage.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open segment: %v", err)
	}
	if _, err := f.WriteString(`{"v":1,"kind":"effect","account_id":"acct_j","req`); err != nil {
		t.Fatalf("write torn tail: %v", err)
	}
	_ = f.Close()

	scan, err := j.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if scan.TornTails != 1 {
		t.Fatalf("TornTails=%d want 1", scan.TornTails)
	}
	if scan.Malformed != 0 {
		t.Fatalf("Malformed=%d want 0 — a torn FINAL line is the expected crash signature, not corruption", scan.Malformed)
	}
	if len(scan.Unsealed) != 2 {
		t.Fatalf("Unsealed=%d want 2 — the intact prefix must still be recoverable", len(scan.Unsealed))
	}
}

func TestSettlementJournal_MalformedMidFileLineIsSkippedLoudly(t *testing.T) {
	j := testJournal(t, nil)
	if err := j.WriteEffect(effect("req-a")); err != nil {
		t.Fatalf("WriteEffect a: %v", err)
	}
	names, _ := segmentNames(j.Dir())
	path := filepath.Join(j.Dir(), names[0])
	f, _ := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if _, err := f.WriteString("{not json}\n"); err != nil {
		t.Fatalf("write garbage: %v", err)
	}
	_ = f.Close()
	if err := j.WriteEffect(effect("req-b")); err != nil {
		t.Fatalf("WriteEffect b: %v", err)
	}

	scan, err := j.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if scan.Malformed != 1 {
		t.Fatalf("Malformed=%d want 1", scan.Malformed)
	}
	if len(scan.Unsealed) != 2 {
		t.Fatalf("Unsealed=%d want 2 — one bad line must not strand the other recoverable effects", len(scan.Unsealed))
	}
}

func TestSettlementJournal_SegmentRotationAndPrune(t *testing.T) {
	// One record is ~250 bytes, so a 300-byte cap rotates on every write.
	j := testJournal(t, func(o *Options) { o.SegmentMaxBytes = 300 })
	keys := []Key{}
	for _, id := range []string{"req-1", "req-2", "req-3"} {
		if err := j.WriteEffect(effect(id)); err != nil {
			t.Fatalf("WriteEffect %s: %v", id, err)
		}
		keys = append(keys, Key{AccountID: "acct_j", RequestID: id, Effect: EffectSettle})
		// Segment names carry a millisecond stamp; keep them distinct so the
		// oldest→newest scan order is unambiguous.
		time.Sleep(2 * time.Millisecond)
	}
	scan, err := j.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(scan.Segments) < 3 {
		t.Fatalf("segments=%d want >=3 — the segment cap did not rotate", len(scan.Segments))
	}
	if len(scan.Unsealed) != 3 {
		t.Fatalf("Unsealed=%d want 3", len(scan.Unsealed))
	}
	// Scan order must be oldest→newest: recovery re-drives in the order the
	// effects were armed.
	for i, want := range []string{"req-1", "req-2", "req-3"} {
		if scan.Unsealed[i].RequestID != want {
			t.Fatalf("Unsealed[%d]=%s want %s (segments must scan oldest→newest)", i, scan.Unsealed[i].RequestID, want)
		}
	}

	// Nothing is prunable while effects are unsealed, however old.
	if pruned, err := j.Prune(time.Now().Add(time.Hour)); err != nil || pruned != 0 {
		t.Fatalf("Prune with unsealed effects pruned=%d err=%v, want 0 — an unsealed effect is an unrecovered bill", pruned, err)
	}
	for _, key := range keys[:2] {
		if err := j.WriteSeal(key, SealSettled); err != nil {
			t.Fatalf("WriteSeal: %v", err)
		}
	}
	// req-3 is still unsealed, and the seals landed in the ACTIVE segment,
	// so only the two sealed non-active segments may go.
	pruned, err := j.Prune(time.Now().Add(time.Hour))
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if pruned != 2 {
		t.Fatalf("pruned=%d want 2 (the two fully-sealed, non-active segments)", pruned)
	}
	scan, err = j.Scan()
	if err != nil {
		t.Fatalf("Scan after prune: %v", err)
	}
	if len(scan.Unsealed) != 1 || scan.Unsealed[0].RequestID != "req-3" {
		t.Fatalf("after prune Unsealed=%+v want only req-3", scan.Unsealed)
	}
	if snapshot := j.MetricsSnapshot(); snapshot.Bytes <= 0 {
		t.Fatalf("bytes gauge=%d want >0 after prune", snapshot.Bytes)
	}
}

func TestSettlementJournal_QuarantinedSegmentIsNotPruned(t *testing.T) {
	j := testJournal(t, func(o *Options) { o.SegmentMaxBytes = 300 })
	if err := j.WriteEffect(effect("req-q")); err != nil {
		t.Fatalf("WriteEffect: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	key := Key{AccountID: "acct_j", RequestID: "req-q", Effect: EffectSettle}
	if err := j.WriteQuarantine(key, "usage_event_conflict", 10); err != nil {
		t.Fatalf("WriteQuarantine: %v", err)
	}
	if pruned, err := j.Prune(time.Now().Add(time.Hour)); err != nil || pruned != 0 {
		t.Fatalf("pruned=%d err=%v want 0 — a quarantined effect must stay on disk for the operator", pruned, err)
	}
	scan, err := j.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if scan.Quarantined != 1 {
		t.Fatalf("Quarantined=%d want 1", scan.Quarantined)
	}
	if len(scan.Unsealed) != 0 {
		t.Fatalf("Unsealed=%d want 0 — a quarantine suppresses re-drive", len(scan.Unsealed))
	}
}

func TestSettlementJournal_ReopenAfterCloseRecovers(t *testing.T) {
	// Process-crash proxy (failure class C4): everything written before the
	// close must be visible to the next process.
	dir := filepath.Join(t.TempDir(), "settlement-journal")
	first, err := Open(Options{Dir: dir, Fsync: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := first.WriteEffect(effect("req-crash")); err != nil {
		t.Fatalf("WriteEffect: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := first.WriteEffect(effect("req-after-close")); err != ErrClosed {
		t.Fatalf("write after Close err=%v want ErrClosed", err)
	}

	second, err := Open(Options{Dir: dir, Fsync: true})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer second.Close()
	scan, err := second.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(scan.Unsealed) != 1 || scan.Unsealed[0].RequestID != "req-crash" {
		t.Fatalf("reopened journal Unsealed=%+v want the pre-crash effect", scan.Unsealed)
	}
	if scan.Unsealed[0].TotalTokens != 20 || scan.Unsealed[0].TokenSource != "provider_reported" {
		t.Fatalf("reopened effect lost its billing payload: %+v", scan.Unsealed[0])
	}
	if err := second.WriteSeal(scan.Unsealed[0].Key(), SealUsageEvent); err != nil {
		t.Fatalf("WriteSeal: %v", err)
	}
	scan, _ = second.Scan()
	if len(scan.Unsealed) != 0 {
		t.Fatalf("after seal Unsealed=%d want 0", len(scan.Unsealed))
	}
}

func TestSettlementJournal_HardSizeCapRefusesWrites(t *testing.T) {
	// The lesser-harm choice: refusing a journal record is fail-open for
	// billing (settlement still runs), while filling the disk takes sqlite —
	// and therefore the whole money path — down with it.
	j := testJournal(t, func(o *Options) { o.MaxTotalBytes = 300; o.SegmentMaxBytes = 300 })
	if err := j.WriteEffect(effect("req-1")); err != nil {
		t.Fatalf("first WriteEffect: %v", err)
	}
	err := j.WriteEffect(effect("req-2"))
	if err != ErrFull {
		t.Fatalf("second WriteEffect err=%v want ErrFull", err)
	}
	snapshot := j.MetricsSnapshot()
	if snapshot.WriteFailures != 1 {
		t.Fatalf("write_failures=%d want 1", snapshot.WriteFailures)
	}
	if snapshot.Effects != 1 {
		t.Fatalf("effects=%d want 1 (the refused write must not count)", snapshot.Effects)
	}
	scan, _ := j.Scan()
	if len(scan.Unsealed) != 1 {
		t.Fatalf("Unsealed=%d want 1 — the accepted effect must still be recoverable", len(scan.Unsealed))
	}
}

func TestSettlementJournal_OpenFailsClosedOnUnwritableDir(t *testing.T) {
	root := t.TempDir()
	locked := filepath.Join(root, "locked")
	if err := os.Mkdir(locked, 0o500); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	if _, err := Open(Options{Dir: filepath.Join(locked, "settlement-journal"), Fsync: true}); err == nil {
		t.Fatal("Open on an unwritable path returned nil error; cmd/gateway would boot with durability silently disabled")
	}
}

func TestSettlementJournal_MetricsSnapshotRenders(t *testing.T) {
	j := testJournal(t, nil)
	if err := j.WriteEffect(effect("req-m")); err != nil {
		t.Fatalf("WriteEffect: %v", err)
	}
	j.RecordRecovered(RecoveredUsageEvent)
	j.SetPending(3, 1)
	out := j.MetricsSnapshot().Prometheus()
	for _, want := range []string{
		"gateway_settlement_journal_effects_total 1",
		"gateway_settlement_journal_recovered_total{result=\"usage_event\"} 1",
		"gateway_settlement_journal_unsealed 3",
		"gateway_settlement_journal_quarantined 1",
		"gateway_settlement_journal_bytes",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("metrics output missing %q:\n%s", want, out)
		}
	}
}

// The oldest-segment age gauge reports, as of the last scan, how long ago
// the least recently written segment was written, and drops once Prune
// removes it.
func TestSettlementJournal_OldestSegmentAgeGauge(t *testing.T) {
	now := time.Now().UTC()
	clock := now.Add(-time.Minute)
	ticking := true
	j := testJournal(t, func(o *Options) {
		o.SegmentMaxBytes = 512
		// Segment names carry the clock in ms: advance it while writing so
		// each rotation gets its own file, then hold it at now for the scans.
		o.Now = func() time.Time {
			if ticking {
				clock = clock.Add(time.Millisecond)
			}
			return clock
		}
	})
	if got := j.MetricsSnapshot().OldestSegmentAgeSeconds; got != 0 {
		t.Fatalf("empty journal age = %d, want 0", got)
	}
	for i := 0; i < 6; i++ {
		rec := effect(fmt.Sprintf("req-age-%d", i))
		rec.Effect = EffectSettle
		if err := j.WriteEffect(rec); err != nil {
			t.Fatal(err)
		}
		if err := j.WriteSeal(rec.Key(), SealSettled); err != nil {
			t.Fatal(err)
		}
	}
	names, err := segmentNames(j.Dir())
	if err != nil || len(names) < 3 {
		t.Fatalf("segments = %v (%v), want rotation", names, err)
	}
	ticking, clock = false, now
	old := now.Add(-10 * time.Hour)
	for _, name := range names[:len(names)-1] {
		if err := os.Chtimes(filepath.Join(j.Dir(), name), old, old); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := j.Scan(); err != nil {
		t.Fatal(err)
	}
	if got := j.MetricsSnapshot().OldestSegmentAgeSeconds; got != int64(10*time.Hour/time.Second) {
		t.Fatalf("age = %d, want %d", got, int64(10*time.Hour/time.Second))
	}
	if !strings.Contains(j.MetricsSnapshot().Prometheus(), "gateway_settlement_journal_oldest_segment_age_seconds 36000\n") {
		t.Fatal("age gauge not rendered")
	}
	if n, err := j.Prune(now.Add(-6 * time.Hour)); err != nil || n == 0 {
		t.Fatalf("prune removed %d segments: %v", n, err)
	}
	if _, err := j.Scan(); err != nil {
		t.Fatal(err)
	}
	if got := j.MetricsSnapshot().OldestSegmentAgeSeconds; got >= int64(6*time.Hour/time.Second) {
		t.Fatalf("age after prune = %d, want under the 6 h retention", got)
	}
}

// writeSegmentFile writes records as one segment file named for stamp and
// sets its modification time.
func writeSegmentFile(t *testing.T, dir string, stamp int64, mtime time.Time, recs ...Record) string {
	t.Helper()
	name := fmt.Sprintf("%s%d-1%s", segmentPrefix, stamp, segmentSuffix)
	var b strings.Builder
	for _, r := range recs {
		r.Version = RecordVersion
		line, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	return name
}

// Prune drops old sealed segments even when they hold the seal or
// quarantine of an effect in a kept segment: those records are written again
// to the active segment first, so no settled effect reappears unsealed, no
// quarantine marker is lost, and one pinned segment does not pin later ones.
func TestSettlementJournal_PruneCarriesResolutionsOfKeptEffects(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "settlement-journal")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-10 * time.Hour)
	eff := func(id string) Record {
		r := effect(id)
		r.Kind, r.Effect = KindEffect, EffectSettle
		return r
	}
	seal := func(r Record) Record {
		return Record{Kind: KindSeal, AccountID: r.AccountID, RequestID: r.RequestID, Effect: r.Effect, Result: SealSettled}
	}
	quar := func(r Record) Record {
		return Record{Kind: KindQuarantine, AccountID: r.AccountID, RequestID: r.RequestID, Effect: r.Effect, Reason: "test", Attempts: 3}
	}
	e1, e2, e3, e4, e5, e6, e7 := eff("e1"), eff("e2"), eff("e3"), eff("e4"), eff("e5"), eff("e6"), eff("e7")
	// A: e1 (sealed in B) and e2 (never sealed) -> A pinned.
	a := writeSegmentFile(t, dir, 1000, old, e1, e2)
	// B: e1's seal, and e3 whose seal spills into C.
	b := writeSegmentFile(t, dir, 2000, old, seal(e1), e3)
	// C: e3's seal, e4 whose quarantine is in D, e5 sealed in D.
	c := writeSegmentFile(t, dir, 3000, old, seal(e3), e4, e5)
	// D: e4's quarantine (C stays pinned by it), e5's seal, e6 sealed in E.
	d := writeSegmentFile(t, dir, 4000, old, quar(e4), seal(e5), e6)
	// E: e6's seal and a self-contained e7.
	e := writeSegmentFile(t, dir, 5000, old, seal(e6), e7, seal(e7))

	j := testJournal(t, func(o *Options) { o.Dir = dir })
	n, err := j.Prune(time.Now().Add(-6 * time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	// A (unsealed e2) and C (quarantined e4) stay; B, D and E go.
	if n != 3 {
		t.Fatalf("pruned %d segments, want 3", n)
	}
	for _, name := range []string{a, c} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("pinned segment %s was pruned: %v", name, err)
		}
	}
	for _, name := range []string{b, d, e} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("segment %s kept: %v", name, err)
		}
	}
	scan, err := j.Scan()
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.Unsealed) != 1 || scan.Unsealed[0].RequestID != "e2" || scan.Quarantined != 1 {
		t.Fatalf("after prune unsealed=%v quarantined=%d, want only e2 unsealed and e4 quarantined", scan.Unsealed, scan.Quarantined)
	}
	// Only the resolutions kept segments need were carried: e1, e3 seals,
	// the e4 quarantine and e5 seal (C is kept). Not e6/e7 (E's own effects).
	if scan.Seals != 3 {
		t.Fatalf("seals after prune = %d, want 3 carried (e1, e3, e5)", scan.Seals)
	}
	// A second pass carries nothing again and prunes nothing.
	if n, err := j.Prune(time.Now().Add(-6 * time.Hour)); err != nil || n != 0 {
		t.Fatalf("second prune = %d, %v", n, err)
	}
	if again, _ := j.Scan(); again.Seals != 3 {
		t.Fatalf("second prune carried duplicates: seals=%d", again.Seals)
	}
}

// Carry-forward is not capped, so a full journal can still prune.
func TestSettlementJournal_PruneCarriesWhenFull(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "settlement-journal")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-10 * time.Hour)
	e1, e2 := effect("f1"), effect("f2")
	e1.Kind, e1.Effect = KindEffect, EffectSettle
	e2.Kind, e2.Effect = KindEffect, EffectSettle
	writeSegmentFile(t, dir, 1000, old, e1, e2)
	b := writeSegmentFile(t, dir, 2000, old, Record{Kind: KindSeal, AccountID: e1.AccountID, RequestID: e1.RequestID, Effect: e1.Effect, Result: SealSettled}, e1)
	size, err := dirBytes(dir)
	if err != nil {
		t.Fatal(err)
	}
	j := testJournal(t, func(o *Options) { o.Dir = dir; o.MaxTotalBytes = size; o.SegmentMaxBytes = size })
	if err := j.WriteSeal(Key{AccountID: "x", RequestID: "y", Effect: EffectSettle}, SealSettled); err != ErrFull {
		t.Fatalf("journal not full: %v", err)
	}
	if n, err := j.Prune(time.Now().Add(-6 * time.Hour)); err != nil || n != 1 {
		t.Fatalf("prune of a full journal = %d, %v", n, err)
	}
	if _, err := os.Stat(filepath.Join(dir, b)); !os.IsNotExist(err) {
		t.Fatalf("segment %s kept", b)
	}
	if scan, _ := j.Scan(); len(scan.Unsealed) != 1 || scan.Unsealed[0].RequestID != "f2" {
		t.Fatalf("unsealed after prune = %v, want only f2", scan.Unsealed)
	}
}

// ScanDir works on a journal that was never opened (operator status tool).
func TestSettlementJournal_ScanDirWithSegments(t *testing.T) {
	dir := t.TempDir()
	r := effect("sd")
	r.Kind, r.Effect = KindEffect, EffectSettle
	writeSegmentFile(t, dir, 1000, time.Now(), r)
	res, err := ScanDir(dir)
	if err != nil || len(res.Unsealed) != 1 {
		t.Fatalf("ScanDir = %+v, %v", res, err)
	}
}

// The age gauge ignores the active segment: an idle journal is not pinned.
func TestSettlementJournal_OldestSegmentAgeIgnoresActive(t *testing.T) {
	j := testJournal(t, nil)
	rec := effect("idle")
	rec.Effect = EffectSettle
	if err := j.WriteEffect(rec); err != nil {
		t.Fatal(err)
	}
	if err := j.WriteSeal(rec.Key(), SealSettled); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(filepath.Join(j.Dir(), j.activeSegment()), old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := j.Scan(); err != nil {
		t.Fatal(err)
	}
	if got := j.MetricsSnapshot().OldestSegmentAgeSeconds; got != 0 {
		t.Fatalf("age = %d for a journal with only its active segment, want 0", got)
	}
}

// Carrying many records rotates the active segment mid-Prune; every carried
// record survives in some segment and nothing reappears unsealed.
func TestSettlementJournal_PruneCarryRotatesActiveSegment(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "settlement-journal")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-10 * time.Hour)
	pin := effect("pin")
	pin.Kind, pin.Effect = KindEffect, EffectSettle
	recs := []Record{pin}
	var seals []Record
	for i := 0; i < 20; i++ {
		r := effect(fmt.Sprintf("rot-%d", i))
		r.Kind, r.Effect = KindEffect, EffectSettle
		recs = append(recs, r)
		seals = append(seals, Record{Kind: KindSeal, AccountID: r.AccountID, RequestID: r.RequestID, Effect: r.Effect, Result: SealSettled})
	}
	writeSegmentFile(t, dir, 1000, old, recs...)  // pinned by "pin"
	writeSegmentFile(t, dir, 2000, old, seals...) // all 20 seals, unlinked
	clock := time.Now().UTC()
	j := testJournal(t, func(o *Options) {
		o.Dir = dir
		o.SegmentMaxBytes = 400 // a few carried seals per segment
		o.Now = func() time.Time { clock = clock.Add(time.Millisecond); return clock }
	})
	if n, err := j.Prune(time.Now().Add(-6 * time.Hour)); err != nil || n != 1 {
		t.Fatalf("prune = %d, %v", n, err)
	}
	names, err := segmentNames(dir)
	if err != nil || len(names) < 4 {
		t.Fatalf("segments after carry = %v (%v), want the pinned one plus several rotated", names, err)
	}
	scan, err := j.Scan()
	if err != nil {
		t.Fatal(err)
	}
	if scan.Seals != 20 || len(scan.Unsealed) != 1 || scan.Unsealed[0].RequestID != "pin" {
		t.Fatalf("seals=%d unsealed=%v, want 20 carried seals and only pin unsealed", scan.Seals, scan.Unsealed)
	}
}

type gatedSyncFile struct {
	inner     fileHandle
	syncCalls atomic.Int32
	onSync    func(call int32) error
}

func (f *gatedSyncFile) Write(p []byte) (int, error) { return f.inner.Write(p) }
func (f *gatedSyncFile) Sync() error {
	call := f.syncCalls.Add(1)
	if f.onSync != nil {
		return f.onSync(call)
	}
	return f.inner.Sync()
}
func (f *gatedSyncFile) Close() error { return f.inner.Close() }

func TestSettlementJournal_GroupCommitCoalescesConcurrentWriters(t *testing.T) {
	j := testJournal(t, nil)
	firstEntered := make(chan struct{}, 1)
	releaseFirst := make(chan struct{})
	var wrapper *gatedSyncFile
	j.wrapFile = func(f fileHandle) fileHandle {
		wrapper = &gatedSyncFile{
			inner: f,
			onSync: func(call int32) error {
				if call == 1 {
					firstEntered <- struct{}{}
					<-releaseFirst
				}
				return f.Sync()
			},
		}
		return wrapper
	}

	const total = 16
	errs := make(chan error, total)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		errs <- j.WriteEffect(effect("gc-0"))
	}()
	<-firstEntered

	// While the first Sync() is in flight, enqueue 15 more concurrent writers.
	for i := 1; i < total; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errs <- j.WriteEffect(effect(fmt.Sprintf("gc-%d", idx)))
		}(i)
	}
	// Give the concurrent writers time to append and join pendingSync.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		j.mu.Lock()
		bytes := j.segmentBytes
		j.mu.Unlock()
		if bytes >= int64(total*150) {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	close(releaseFirst)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("WriteEffect failed: %v", err)
		}
	}
	if calls := wrapper.syncCalls.Load(); calls >= total {
		t.Fatalf("Sync() calls = %d for %d concurrent writers; expected group-commit coalescing", calls, total)
	}
	scan, err := j.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(scan.Unsealed) != total {
		t.Fatalf("Unsealed=%d want %d", len(scan.Unsealed), total)
	}
}

func TestSettlementJournal_GroupCommitErrorFanOut(t *testing.T) {
	j := testJournal(t, nil)
	boom := errors.New("injected fsync failure")
	firstEntered := make(chan struct{}, 1)
	releaseFirst := make(chan struct{})
	j.wrapFile = func(f fileHandle) fileHandle {
		return &gatedSyncFile{
			inner: f,
			onSync: func(call int32) error {
				if call == 1 {
					firstEntered <- struct{}{}
					<-releaseFirst
					return f.Sync()
				}
				return boom
			},
		}
	}

	const waiters = 8
	errs := make([]error, waiters+1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		errs[0] = j.WriteEffect(effect("err-leader"))
	}()
	<-firstEntered

	for i := 1; i <= waiters; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errs[idx] = j.WriteEffect(effect(fmt.Sprintf("err-waiter-%d", idx)))
		}(i)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		j.mu.Lock()
		bytes := j.segmentBytes
		j.mu.Unlock()
		if bytes >= int64((waiters+1)*150) {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	close(releaseFirst)
	wg.Wait()
	if errs[0] != nil {
		t.Fatalf("leader WriteEffect=%v want nil", errs[0])
	}
	for i := 1; i <= waiters; i++ {
		if !errors.Is(errs[i], boom) {
			t.Fatalf("waiter %d WriteEffect=%v want errors.Is(..., boom)", i, errs[i])
		}
	}
}

func TestSettlementJournal_ScanStreamsLongLinesAndTornTail(t *testing.T) {
	j := testJournal(t, nil)
	bigPayload := `{"hold_id":"` + strings.Repeat("x", 96<<10) + `"}`
	rec := effect("req-long")
	rec.Effect = EffectRoutedOfflineAdmit
	rec.RoutedLateAdmitBody = json.RawMessage(bigPayload)
	if err := j.WriteEffect(rec); err != nil {
		t.Fatalf("WriteEffect long: %v", err)
	}
	scan, err := j.Scan()
	if err != nil {
		t.Fatalf("Scan long: %v", err)
	}
	if scan.Malformed != 0 || scan.TornTails != 0 || len(scan.Unsealed) != 1 {
		t.Fatalf("long scan malformed=%d torn=%d unsealed=%d", scan.Malformed, scan.TornTails, len(scan.Unsealed))
	}
	if string(scan.Unsealed[0].RoutedLateAdmitBody) != bigPayload {
		t.Fatalf("long body round-trip mismatch: got len %d want %d", len(scan.Unsealed[0].RoutedLateAdmitBody), len(bigPayload))
	}

	// Append a >64 KiB torn tail (no trailing newline).
	names, _ := segmentNames(j.Dir())
	path := filepath.Join(j.Dir(), names[0])
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"v":1,"pad":"` + strings.Repeat("t", 80<<10)); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	scan, err = j.Scan()
	if err != nil {
		t.Fatalf("Scan long torn tail: %v", err)
	}
	if scan.TornTails != 1 || scan.Malformed != 0 || len(scan.Unsealed) != 1 {
		t.Fatalf("long torn scan torn=%d malformed=%d unsealed=%d", scan.TornTails, scan.Malformed, len(scan.Unsealed))
	}
}
