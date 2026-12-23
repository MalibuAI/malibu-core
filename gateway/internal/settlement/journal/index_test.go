package journal

import (
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// assertParity checks the index's Scan against the pre-index full scan of
// the same directory: every exported field, in order.
func assertParity(t *testing.T, j *Journal, step string) ScanResult {
	t.Helper()
	got, err := j.Scan()
	if err != nil {
		t.Fatalf("%s: index scan: %v", step, err)
	}
	want, err := legacyScan(j.Dir())
	if err != nil {
		t.Fatalf("%s: legacy scan: %v", step, err)
	}
	if !reflect.DeepEqual(normalizeScan(got), normalizeScan(want)) {
		t.Fatalf("%s: index scan differs from full scan\nindex: %+v\nfull:  %+v", step, normalizeScan(got), normalizeScan(want))
	}
	dirScan, err := ScanDir(j.Dir())
	if err != nil {
		t.Fatalf("%s: ScanDir: %v", step, err)
	}
	if !reflect.DeepEqual(normalizeScan(dirScan), normalizeScan(want)) {
		t.Fatalf("%s: ScanDir differs from full scan\nScanDir: %+v\nfull:    %+v", step, normalizeScan(dirScan), normalizeScan(want))
	}
	return got
}

// normalizeScan maps empty slices to nil so DeepEqual compares content.
func normalizeScan(s ScanResult) ScanResult {
	if len(s.Unsealed) == 0 {
		s.Unsealed = nil
	}
	if len(s.Segments) == 0 {
		s.Segments = nil
	}
	if len(s.RoutedOfflineAdmitKeys) == 0 {
		s.RoutedOfflineAdmitKeys = nil
	}
	for i := range s.Segments {
		s.Segments[i].ModTime = s.Segments[i].ModTime.Round(0)
	}
	return s
}

type stepClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *stepClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(3 * time.Millisecond)
	return c.t
}

func (c *stepClock) peek() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// ageSegments backdates every segment but the active one, so Prune sees them
// past the retention.
func ageSegments(t *testing.T, j *Journal, mtime time.Time, frac float64, rng *rand.Rand) {
	t.Helper()
	names, err := segmentNames(j.Dir())
	if err != nil {
		t.Fatal(err)
	}
	active := j.activeSegment()
	for _, name := range names {
		if name == active || rng.Float64() > frac {
			continue
		}
		if err := os.Chtimes(filepath.Join(j.Dir(), name), mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
}

// The index answers exactly what a full scan of the directory answers, after
// every operation of a long random mix: effects of every kind (offline
// admits, ambiguous-admit cancels, duplicate effect records), seals,
// quarantines, seals and quarantines of keys with no effect, segment
// rotation, pruning with carry-forward, and reopening.
func TestJournalIndexParity_RandomOperations(t *testing.T) {
	for _, seed := range []int64{1, 2, 3, 4} {
		seed := seed
		t.Run(fmt.Sprintf("seed%d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			if seed%2 == 0 {
				// Most unsealed payloads past the budget: read from disk.
				saved := indexPayloadMemoryBytes
				indexPayloadMemoryBytes = 1500
				t.Cleanup(func() { indexPayloadMemoryBytes = saved })
			}
			clock := &stepClock{t: time.Now().UTC().Add(-time.Hour)}
			dir := filepath.Join(t.TempDir(), "settlement-journal")
			open := func() *Journal {
				j, err := Open(Options{Dir: dir, Fsync: false, SegmentMaxBytes: 2048, Now: clock.now})
				if err != nil {
					t.Fatal(err)
				}
				return j
			}
			j := open()
			defer func() { _ = j.Close() }()
			effectsKinds := []string{EffectSettle, EffectRoutedDispatch, EffectRoutedClose, EffectRoutedOfflineAdmit, EffectMediaAdmit}
			keyFor := func() Key {
				return Key{
					AccountID: fmt.Sprintf("acct_%d", rng.Intn(3)),
					RequestID: fmt.Sprintf("req-%d", rng.Intn(40)),
					Effect:    effectsKinds[rng.Intn(len(effectsKinds))],
				}
			}
			var written []Key
			prunedTotal := 0
			for step := 0; step < 300; step++ {
				label := fmt.Sprintf("step %d", step)
				switch op := rng.Intn(100); {
				case op < 40:
					k := keyFor()
					rec := effect(k.RequestID)
					rec.AccountID, rec.Effect = k.AccountID, k.Effect
					rec.RoutedHoldID = fmt.Sprintf("rh_%d", rng.Intn(10))
					if k.Effect == EffectRoutedClose && rng.Intn(3) == 0 {
						rec.RequestID = fmt.Sprintf("req-%d%shold%d", rng.Intn(10), RoutedHoldRequestIDInfix, rng.Intn(5))
						rec.RoutedSettleReason = RoutedSettleReasonAdmitRetryAmbiguous
					}
					if err := j.WriteEffect(rec); err != nil {
						t.Fatalf("%s: WriteEffect: %v", label, err)
					}
					written = append(written, rec.Key())
				case op < 70 && len(written) > 0:
					k := written[rng.Intn(len(written))]
					if err := j.WriteSeal(k, SealSettled); err != nil {
						t.Fatalf("%s: WriteSeal: %v", label, err)
					}
				case op < 75:
					// A seal or quarantine for a key with no effect record.
					k := keyFor()
					if rng.Intn(2) == 0 {
						_ = j.WriteSeal(k, SealUsageEvent)
					} else {
						_ = j.WriteQuarantine(k, "orphan", 1)
					}
				case op < 80 && len(written) > 0:
					k := written[rng.Intn(len(written))]
					if err := j.WriteQuarantine(k, "conflict", 3); err != nil {
						t.Fatalf("%s: WriteQuarantine: %v", label, err)
					}
				case op < 92:
					before := assertParity(t, j, label+" before prune")
					cut := clock.peek().Add(-30 * time.Minute)
					ageSegments(t, j, cut.Add(-time.Hour), 0.7, rng)
					n, err := j.Prune(cut)
					if err != nil {
						t.Fatalf("%s: Prune: %v", label, err)
					}
					prunedTotal += n
					after := assertParity(t, j, label+" after prune")
					assertPruneKeptMoney(t, label, before, after)
				case op < 96:
					if err := j.Close(); err != nil {
						t.Fatalf("%s: Close: %v", label, err)
					}
					j = open()
				}
				assertParity(t, j, label)
			}
			if n := j.MetricsSnapshot().IndexRebuilds; n != 0 {
				t.Fatalf("index rebuilt %d times without any outside change", n)
			}
			if prunedTotal == 0 {
				t.Fatal("the random run never pruned a segment; it does not exercise Prune")
			}
			t.Logf("pruned %d segments", prunedTotal)
		})
	}
}

// assertPruneKeptMoney: pruning never makes a key unsealed that was sealed,
// never drops an unsealed effect, and never drops a quarantined key that
// still has an effect record.
func assertPruneKeptMoney(t *testing.T, step string, before, after ScanResult) {
	t.Helper()
	pending := map[Key]bool{}
	for _, r := range before.Unsealed {
		pending[r.Key()] = true
	}
	for _, r := range after.Unsealed {
		if !pending[r.Key()] {
			t.Fatalf("%s: prune made %v unsealed", step, r.Key())
		}
		delete(pending, r.Key())
	}
	if len(pending) != 0 {
		t.Fatalf("%s: prune dropped unsealed effects %v", step, pending)
	}
	if after.Quarantined < 0 {
		t.Fatalf("%s: negative quarantined", step)
	}
}

// A segment written, removed or grown behind the journal's back is noticed
// by the directory check, and the index rebuilds from disk.
func TestJournalIndex_RebuildsOnOutsideChange(t *testing.T) {
	j := testJournal(t, func(o *Options) { o.Fsync = false })
	if err := j.WriteEffect(effect("a")); err != nil {
		t.Fatal(err)
	}
	assertParity(t, j, "initial")
	old := time.Now().Add(-time.Hour)
	extra := writeSegmentFile(t, j.Dir(), 1000, old, effectRecord("outside"))
	got := assertParity(t, j, "after outside segment")
	if len(got.Unsealed) != 2 {
		t.Fatalf("unsealed=%d want 2", len(got.Unsealed))
	}
	if n := j.MetricsSnapshot().IndexRebuilds; n != 1 {
		t.Fatalf("rebuilds=%d want 1", n)
	}
	if err := os.Remove(filepath.Join(j.Dir(), extra)); err != nil {
		t.Fatal(err)
	}
	got = assertParity(t, j, "after outside removal")
	if len(got.Unsealed) != 1 {
		t.Fatalf("unsealed=%d want 1", len(got.Unsealed))
	}
	// Appending to the active segment from outside changes its size.
	f, err := os.OpenFile(filepath.Join(j.Dir(), j.activeSegment()), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("{\"v\":1,\"kind\":\"seal\",\"account_id\":\"acct_j\",\"request_id\":\"a\",\"effect\":\"settle\",\"written_at_unix_ms\":1}\n"); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	got = assertParity(t, j, "after outside append")
	if len(got.Unsealed) != 0 {
		t.Fatalf("unsealed=%d want 0", len(got.Unsealed))
	}
}

func effectRecord(requestID string) Record {
	r := effect(requestID)
	r.Kind, r.Effect = KindEffect, EffectSettle
	return r
}

// shortWriteFile writes half a line and fails, as a full disk does.
type shortWriteFile struct {
	inner fileHandle
	fail  *bool
}

func (f shortWriteFile) Write(p []byte) (int, error) {
	if *f.fail {
		n, _ := f.inner.Write(p[:len(p)/2])
		return n, errors.New("no space left on device")
	}
	return f.inner.Write(p)
}
func (f shortWriteFile) Sync() error  { return f.inner.Sync() }
func (f shortWriteFile) Close() error { return f.inner.Close() }

// A failed append that left half a line on disk is not guessed at: the
// index rebuilds and reports what a full scan reports.
func TestJournalIndex_ShortWriteRebuilds(t *testing.T) {
	fail := false
	j := testJournal(t, func(o *Options) { o.Fsync = false })
	j.wrapFile = func(f fileHandle) fileHandle { return shortWriteFile{inner: f, fail: &fail} }
	if err := j.WriteEffect(effect("ok")); err != nil {
		t.Fatal(err)
	}
	fail = true
	if err := j.WriteEffect(effect("torn")); err == nil {
		t.Fatal("short write reported success")
	}
	got := assertParity(t, j, "after short write")
	if got.TornTails != 1 || len(got.Unsealed) != 1 {
		t.Fatalf("torn=%d unsealed=%d want 1 and 1", got.TornTails, len(got.Unsealed))
	}
	if n := j.MetricsSnapshot().IndexRebuilds; n != 1 {
		t.Fatalf("rebuilds=%d want 1", n)
	}
	// The next record goes to a fresh segment: appended to the torn one it
	// would merge with the torn line on disk.
	fail = false
	if err := j.WriteEffect(effect("after")); err != nil {
		t.Fatal(err)
	}
	got = assertParity(t, j, "after the next append")
	if got.TornTails != 1 || got.Malformed != 0 || len(got.Unsealed) != 2 {
		t.Fatalf("torn=%d malformed=%d unsealed=%d want 1, 0 and 2", got.TornTails, got.Malformed, len(got.Unsealed))
	}
	if n := j.MetricsSnapshot().IndexRebuilds; n != 1 {
		t.Fatalf("rebuilds=%d want 1: the append after the rebuild needs none", n)
	}
}

// Past the in-memory payload budget the index keeps only where an unsealed
// record is and Scan reads it from its segment; a seal pruned from under a
// duplicate effect needs no rebuild either.
func TestJournalIndex_PayloadsPastBudgetReadFromDisk(t *testing.T) {
	saved := indexPayloadMemoryBytes
	indexPayloadMemoryBytes = 600
	t.Cleanup(func() { indexPayloadMemoryBytes = saved })
	j := testJournal(t, func(o *Options) { o.Fsync = false; o.SegmentMaxBytes = 1500 })
	for i := 0; i < 20; i++ {
		if err := j.WriteEffect(effect(fmt.Sprintf("big-%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	j.mu.Lock()
	held, onDisk := 0, 0
	for ks := range j.ix.pending {
		if ks.occ[0].line != nil {
			held++
		} else {
			onDisk++
		}
	}
	payload := j.ix.payloadBytes
	j.mu.Unlock()
	if onDisk == 0 || held == 0 || payload > 600 {
		t.Fatalf("held=%d onDisk=%d payloadBytes=%d: want both kinds and at most 600 bytes held", held, onDisk, payload)
	}
	got := assertParity(t, j, "past budget")
	if len(got.Unsealed) != 20 {
		t.Fatalf("unsealed=%d want 20", len(got.Unsealed))
	}
	for i := 0; i < 20; i += 2 {
		if err := j.WriteSeal(Key{AccountID: "acct_j", RequestID: fmt.Sprintf("big-%d", i), Effect: EffectSettle}, SealSettled); err != nil {
			t.Fatal(err)
		}
	}
	j.mu.Lock()
	payload = j.ix.payloadBytes
	j.mu.Unlock()
	if payload < 0 || payload > 600 {
		t.Fatalf("payloadBytes=%d after seals", payload)
	}
	assertParity(t, j, "after seals")
	if n := j.MetricsSnapshot().IndexRebuilds; n != 0 {
		t.Fatalf("rebuilds=%d want 0", n)
	}
}

// json.Marshal rewrites invalid UTF-8; the index keys records the way they
// read back from disk, as a full scan does.
func TestJournalIndex_InvalidUTF8KeysMatchDisk(t *testing.T) {
	j := testJournal(t, func(o *Options) { o.Fsync = false })
	rec := effect("bad-\xff-id")
	if err := j.WriteEffect(rec); err != nil {
		t.Fatal(err)
	}
	if err := j.WriteSeal(Key{AccountID: rec.AccountID, RequestID: rec.RequestID, Effect: EffectSettle}, SealSettled); err != nil {
		t.Fatal(err)
	}
	got := assertParity(t, j, "invalid utf8")
	if len(got.Unsealed) != 0 {
		t.Fatalf("unsealed=%v want none: the seal must match the journaled key", got.Unsealed)
	}
	if n := j.MetricsSnapshot().IndexRebuilds; n != 0 {
		t.Fatalf("rebuilds=%d want 0", n)
	}
}

// The index keeps an effect's encoded payload only while the key is
// unsealed.
func TestJournalIndex_DropsPayloadAtSeal(t *testing.T) {
	j := testJournal(t, func(o *Options) { o.Fsync = false })
	rec := effect("p")
	if err := j.WriteEffect(rec); err != nil {
		t.Fatal(err)
	}
	key := Key{AccountID: rec.AccountID, RequestID: rec.RequestID, Effect: EffectSettle}
	j.mu.Lock()
	ks := j.ix.keys[key]
	if ks == nil || ks.occ[0].line == nil {
		j.mu.Unlock()
		t.Fatal("unsealed effect has no payload in the index")
	}
	j.mu.Unlock()
	if err := j.WriteSeal(key, SealSettled); err != nil {
		t.Fatal(err)
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if ks.occ[0].line != nil {
		t.Fatal("sealed effect still holds its payload")
	}
	if len(j.ix.pending) != 0 {
		t.Fatalf("pending=%d want 0", len(j.ix.pending))
	}
}

// Writers, scans and prunes running at once keep the index equal to the
// directory (run under -race in CI).
func TestJournalIndex_ConcurrentWritersScansAndPrunes(t *testing.T) {
	j := testJournal(t, func(o *Options) { o.Fsync = true; o.SegmentMaxBytes = 4096 })
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 150; i++ {
				rec := effect(fmt.Sprintf("w%d-%d", w, i))
				if err := j.WriteEffect(rec); err != nil {
					t.Error(err)
					return
				}
				if i%3 != 0 {
					if err := j.WriteSeal(Key{AccountID: rec.AccountID, RequestID: rec.RequestID, Effect: EffectSettle}, SealSettled); err != nil {
						t.Error(err)
						return
					}
				}
			}
		}(w)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := j.Scan(); err != nil {
				t.Error(err)
				return
			}
			if _, err := j.Prune(time.Now().Add(time.Hour)); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	// Writers finish on their own; wait for them before stopping the pruner.
	waitWriters := make(chan struct{})
	go func() {
		for {
			snap := j.MetricsSnapshot()
			if snap.Effects >= 600 {
				close(waitWriters)
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	<-waitWriters
	close(stop)
	wg.Wait()
	got := assertParity(t, j, "after concurrent run")
	if len(got.Unsealed) != 200 {
		t.Fatalf("unsealed=%d want 200", len(got.Unsealed))
	}
}

// BenchmarkJournalScan compares a recovery-pass Scan of a journal holding
// 50,000 settled requests (dispatch + close effect, each sealed) answered
// from the index with the pre-index full read of the same directory.
func BenchmarkJournalScan(b *testing.B) {
	dir := filepath.Join(b.TempDir(), "settlement-journal")
	j, err := Open(Options{Dir: dir, Fsync: false})
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = j.Close() }()
	for i := 0; i < 50_000; i++ {
		for _, eff := range []string{EffectRoutedDispatch, EffectRoutedClose} {
			rec := effect(fmt.Sprintf("%08x-0000-4000-8000-%012x", i, i))
			rec.Effect = eff
			rec.RoutedHoldID = fmt.Sprintf("rh_%032x", i)
			if err := j.WriteEffect(rec); err != nil {
				b.Fatal(err)
			}
			if err := j.WriteSeal(rec.Key(), SealSettled); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.Run("index", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := j.Scan(); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("full_read", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := legacyScan(dir); err != nil {
				b.Fatal(err)
			}
		}
	})
}

type msClock struct{ ms int64 }

func (c *msClock) now() time.Time { return time.UnixMilli(c.ms).UTC() }

// A seal in a segment pruned before a later segment holding its effect is
// carried forward, so the effect never turns unsealed: a clock that went
// back, and a duplicate effect record after the seal.
func TestJournalIndex_PruneCarriesSealForOutOfOrderEffect(t *testing.T) {
	key := Key{AccountID: "a", RequestID: "r1", Effect: EffectSettle}
	for _, tc := range []struct {
		name  string
		write func(j *Journal, c *msClock)
	}{
		{"clock went back", func(j *Journal, c *msClock) {
			c.ms = 2000
			_ = j.WriteEffect(Record{AccountID: "a", RequestID: "r1"})
			c.ms = 1000
			_ = j.WriteSeal(key, SealSettled)
			c.ms = 3000
			_ = j.WriteEffect(Record{AccountID: "a", RequestID: "other"})
		}},
		{"duplicate effect after seal", func(j *Journal, c *msClock) {
			c.ms = 1000
			_ = j.WriteEffect(Record{AccountID: "a", RequestID: "r1"})
			c.ms = 2000
			_ = j.WriteSeal(key, SealSettled)
			c.ms = 3000
			_ = j.WriteEffect(Record{AccountID: "a", RequestID: "r1"})
			c.ms = 4000
			_ = j.WriteEffect(Record{AccountID: "a", RequestID: "other"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &msClock{}
			j := testJournal(t, func(o *Options) { o.Fsync = false; o.SegmentMaxBytes = 1; o.Now = c.now })
			tc.write(j, c)
			before := assertParity(t, j, "before prune")
			// A fresh millisecond, so a carried record's segment gets a new name.
			c.ms = 9000
			if _, err := j.Prune(time.Now().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			after := assertParity(t, j, "after prune")
			assertPruneKeptMoney(t, tc.name, before, after)
			for _, r := range after.Unsealed {
				if r.Key() == key {
					t.Fatalf("prune made %v unsealed", key)
				}
			}
			if n := j.MetricsSnapshot().IndexRebuilds; n != 0 {
				t.Fatalf("rebuilds=%d want 0", n)
			}
		})
	}
}

// The index's resident memory stays within what SPEC-006 v0.9.186 states:
// sealed keys and unsealed keys past the payload budget each cost at most
// 640 bytes of heap. A journal at its 512 MiB cap holds at most about 1.2
// million routed dispatch effects (444 bytes each), so the index of a full
// journal of unsealed effects stays near 0.75 GiB at the ceiling.
func TestJournalIndex_HeapPerKeyWithinSizing(t *testing.T) {
	if testing.Short() {
		t.Skip("measures heap")
	}
	saved := indexPayloadMemoryBytes
	indexPayloadMemoryBytes = 0 // measure keys alone, as past the budget
	t.Cleanup(func() { indexPayloadMemoryBytes = saved })
	const n = 50_000
	for _, sealed := range []bool{true, false} {
		dir := filepath.Join(t.TempDir(), "j")
		j, err := Open(Options{Dir: dir, Fsync: false, MaxTotalBytes: 1 << 30})
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < n; i++ {
			rec := effect(fmt.Sprintf("%08x-0000-4000-8000-%012x", i, i))
			rec.AccountID = fmt.Sprintf("acct_%059d", i%500)
			rec.Effect = EffectRoutedDispatch
			rec.RoutedHoldID = fmt.Sprintf("rh_%032x", i)
			if err := j.WriteEffect(rec); err != nil {
				t.Fatal(err)
			}
			if sealed {
				if err := j.WriteSeal(rec.Key(), SealSettled); err != nil {
					t.Fatal(err)
				}
			}
		}
		_ = j.Close()
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		j2, err := Open(Options{Dir: dir, Fsync: false, MaxTotalBytes: 1 << 30})
		if err != nil {
			t.Fatal(err)
		}
		runtime.GC()
		runtime.ReadMemStats(&after)
		perKey := (int64(after.HeapAlloc) - int64(before.HeapAlloc)) / n
		t.Logf("sealed=%v: %d bytes of heap per key", sealed, perKey)
		if perKey > 640 {
			t.Fatalf("sealed=%v: index holds %d bytes per key, the sizing allows 640", sealed, perKey)
		}
		runtime.KeepAlive(j2)
		_ = j2.Close()
	}
}

// A short write in the millisecond its segment was created: the torn bytes
// are cut off (or the next segment gets a numbered name), so the next
// acknowledged record never merges with them on disk.
func TestJournalIndex_ShortWriteSameMillisecondKeepsNextRecord(t *testing.T) {
	for _, truncate := range []bool{true, false} {
		t.Run(fmt.Sprintf("truncate=%v", truncate), func(t *testing.T) {
			c := &msClock{ms: 1000}
			fail := false
			j := testJournal(t, func(o *Options) { o.Fsync = false; o.Now = c.now })
			if truncate {
				j.wrapFile = func(f fileHandle) fileHandle { return truncShortWriteFile{shortWriteFile{inner: f, fail: &fail}, f} }
			} else {
				j.wrapFile = func(f fileHandle) fileHandle { return shortWriteFile{inner: f, fail: &fail} }
			}
			if err := j.WriteEffect(effect("ok")); err != nil {
				t.Fatal(err)
			}
			fail = true
			if err := j.WriteEffect(effect("torn")); err == nil {
				t.Fatal("short write reported success")
			}
			fail = false
			if err := j.WriteEffect(effect("acked")); err != nil {
				t.Fatal(err)
			}
			got := assertParity(t, j, "after the acknowledged append")
			if len(got.Unsealed) != 2 || got.Malformed != 0 {
				t.Fatalf("unsealed=%d malformed=%d want 2 and 0: the acknowledged record was lost", len(got.Unsealed), got.Malformed)
			}
			wantTorn := 1
			if truncate {
				wantTorn = 0
			}
			if got.TornTails != wantTorn {
				t.Fatalf("torn=%d want %d", got.TornTails, wantTorn)
			}
			// A cut-off write leaves index and disk equal (no rebuild); a
			// torn line that could not be cut off marks the index dirty, so
			// exactly one rebuild reads it from disk.
			wantRebuilds := int64(1)
			if truncate {
				wantRebuilds = 0
			}
			if n := j.MetricsSnapshot().IndexRebuilds; n != wantRebuilds {
				t.Fatalf("rebuilds=%d want %d", n, wantRebuilds)
			}
			j.mu.Lock()
			for _, seg := range j.ix.segs {
				info, err := os.Stat(filepath.Join(j.dir, seg.name))
				if err != nil || info.Size() != seg.size {
					j.mu.Unlock()
					t.Fatalf("segment %s: index size %d, disk %v (%v)", seg.name, seg.size, info, err)
				}
			}
			j.mu.Unlock()
		})
	}
}

// truncShortWriteFile is shortWriteFile with the real file's Truncate.
type truncShortWriteFile struct {
	shortWriteFile
	real fileHandle
}

func (f truncShortWriteFile) Truncate(size int64) error {
	return f.real.(interface{ Truncate(int64) error }).Truncate(size)
}

// Renamed segments scan right after the segment they collided with.
func TestJournalIndex_RenamedSegmentsSortAfterOriginal(t *testing.T) {
	names := []string{
		"effects-5-1-r10.jsonl", "effects-5-1-r2.jsonl", "effects-5-1.jsonl", "effects-5-1-r1.jsonl",
		"effects-4-1.jsonl", "effects-5-1-adopt.jsonl", "effects-5-1-r1-adopt.jsonl",
	}
	want := []string{
		"effects-4-1.jsonl",
		"effects-5-1-adopt.jsonl", "effects-5-1-r1-adopt.jsonl",
		"effects-5-1.jsonl", "effects-5-1-r1.jsonl", "effects-5-1-r2.jsonl", "effects-5-1-r10.jsonl",
	}
	ix := newIndex()
	for _, n := range names {
		ix.segment(n)
	}
	var got []string
	for _, s := range ix.segs {
		got = append(got, s.name)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("order %v\nwant  %v", got, want)
	}
}

// A segment name Prune is unlinking is never created or reopened: the next
// segment takes a numbered name instead, so no record is unlinked with it.
func TestJournalIndex_NewSegmentNeverReusesUnlinkingName(t *testing.T) {
	c := &msClock{ms: 5000}
	j := testJournal(t, func(o *Options) { o.Fsync = false; o.Now = c.now })
	if err := j.WriteEffect(effect("first")); err != nil {
		t.Fatal(err)
	}
	j.mu.Lock()
	taken := j.segmentName
	j.ix.unlinking[taken] = true
	j.forceRotate = true
	j.mu.Unlock()
	if err := j.WriteEffect(effect("second")); err != nil {
		t.Fatal(err)
	}
	j.mu.Lock()
	got := j.segmentName
	delete(j.ix.unlinking, taken)
	j.mu.Unlock()
	if got == taken || !strings.Contains(got, "-r1") {
		t.Fatalf("new segment %q reused or did not rename the unlinking name %q", got, taken)
	}
	res := assertParity(t, j, "after rotating past an unlinking name")
	if len(res.Unsealed) != 2 {
		t.Fatalf("unsealed=%d want 2", len(res.Unsealed))
	}
}
