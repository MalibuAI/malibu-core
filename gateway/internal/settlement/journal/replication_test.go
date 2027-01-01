package journal

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// failSyncFile wraps the REAL segment file. While fail is set, Sync() returns
// an error without syncing; Write can be made short (torn) once.
type failSyncFile struct {
	inner fileHandle
	fail  *atomic.Bool
	// tornOnce, when set, makes the next Write write only half its bytes and
	// fail. The wrapper has no Truncate, so the journal cannot cut them off.
	tornOnce *atomic.Bool
}

var errInjectedSync = errors.New("injected fsync failure")

func (f failSyncFile) Write(p []byte) (int, error) {
	if f.tornOnce != nil && f.tornOnce.CompareAndSwap(true, false) {
		n, _ := f.inner.Write(p[:len(p)/2])
		return n, errors.New("injected short write")
	}
	return f.inner.Write(p)
}

func (f failSyncFile) Sync() error {
	if f.fail.Load() {
		return errInjectedSync
	}
	return f.inner.Sync()
}

func (f failSyncFile) Close() error { return f.inner.Close() }

// servedAll reads every listed segment through ReadDurable in small chunks
// and returns name -> served bytes, checking the listing agrees with the
// chunked reads.
func servedAll(t *testing.T, j *Journal) (map[string][]byte, []SegmentDurable) {
	t.Helper()
	listing, err := j.ReplicationListing()
	if err != nil {
		t.Fatalf("ReplicationListing: %v", err)
	}
	out := map[string][]byte{}
	for _, seg := range listing {
		var got []byte
		for {
			chunk, end, err := j.ReadDurable(seg.Name, int64(len(got)), 100)
			if err != nil {
				t.Fatalf("ReadDurable(%s, %d): %v", seg.Name, len(got), err)
			}
			if end != seg.Size {
				t.Fatalf("ReadDurable(%s) end=%d, listing size=%d", seg.Name, end, seg.Size)
			}
			if len(chunk) == 0 {
				break
			}
			got = append(got, chunk...)
		}
		if int64(len(got)) != seg.Size {
			t.Fatalf("segment %s: read %d bytes, listing size %d", seg.Name, len(got), seg.Size)
		}
		out[seg.Name] = got
	}
	return out, listing
}

func fileBytes(t *testing.T, j *Journal, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(j.Dir(), name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// requestIDs parses served bytes as JSONL and returns the request ids, in
// order. Every served line must be a complete record.
func requestIDs(t *testing.T, served []byte) []string {
	t.Helper()
	if len(served) > 0 && served[len(served)-1] != '\n' {
		t.Fatalf("served bytes end mid-line: %q", served[max(0, len(served)-40):])
	}
	var ids []string
	for _, line := range bytes.Split(bytes.TrimSuffix(served, []byte("\n")), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var rec Record
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatalf("served line is not a complete record: %v: %q", err, line)
		}
		ids = append(ids, rec.Kind+":"+rec.RequestID)
	}
	return ids
}

// T-1. A record whose WriteEffect returned an error (its fsync failed) is
// never served, and the served end never passes the last successful fsync,
// even after a later fsync of the same file succeeds (here: the rotation the
// failure forces). A "serve the file size" implementation serves bad-2 and
// fails below; so does one that advances on any later successful Sync.
func TestReplication_FailedFsyncIsNeverServed(t *testing.T) {
	j := testJournal(t, nil)
	var fail atomic.Bool
	j.wrapFile = func(f fileHandle) fileHandle { return failSyncFile{inner: f, fail: &fail} }

	if err := j.WriteEffect(effect("ok-1")); err != nil {
		t.Fatalf("WriteEffect ok-1: %v", err)
	}
	served, listing := servedAll(t, j)
	if len(listing) != 1 {
		t.Fatalf("listing = %+v, want one segment", listing)
	}
	first := listing[0].Name
	goodEnd := listing[0].Size
	if !bytes.Equal(served[first], fileBytes(t, j, first)) {
		t.Fatalf("served bytes differ from the file after a clean fsync")
	}

	fail.Store(true)
	if err := j.WriteEffect(effect("bad-2")); !errors.Is(err, errInjectedSync) {
		t.Fatalf("WriteEffect bad-2 = %v, want the injected fsync error", err)
	}
	onDisk := fileBytes(t, j, first)
	if !bytes.Contains(onDisk, []byte(`"bad-2"`)) || int64(len(onDisk)) <= goodEnd {
		t.Fatalf("precondition: bad-2 must be in the file past the durable end (file %d bytes, durable %d)", len(onDisk), goodEnd)
	}
	served, listing = servedAll(t, j)
	if len(listing) != 1 || listing[0].Size != goodEnd {
		t.Fatalf("after the failed fsync listing = %+v, want %s at %d: the served end moved past the last successful fsync", listing, first, goodEnd)
	}
	if bytes.Contains(served[first], []byte("bad-2")) {
		t.Fatalf("served bytes contain the effect whose WriteEffect failed")
	}

	// The fsync works again. The next record goes to a new segment; the
	// rotation fsyncs the old file successfully, bad-2 included, and that
	// must still not make bad-2 servable.
	fail.Store(false)
	if err := j.WriteEffect(effect("ok-3")); err != nil {
		t.Fatalf("WriteEffect ok-3: %v", err)
	}
	served, listing = servedAll(t, j)
	if len(listing) != 2 {
		t.Fatalf("listing = %+v, want the capped segment and a new one", listing)
	}
	if listing[0].Name != first || listing[0].Size != goodEnd {
		t.Fatalf("capped segment = %+v, want %s at %d", listing[0], first, goodEnd)
	}
	var all []string
	for _, seg := range listing {
		all = append(all, requestIDs(t, served[seg.Name])...)
	}
	if strings.Join(all, ",") != "effect:ok-1,effect:ok-3" {
		t.Fatalf("served records = %v, want exactly [ok-1 ok-3]", all)
	}
	// ZDR: the served bytes are the journal file's own bytes, nothing added.
	for _, seg := range listing {
		if !bytes.Equal(served[seg.Name], fileBytes(t, j, seg.Name)[:seg.Size]) {
			t.Fatalf("segment %s: served bytes are not the file's prefix", seg.Name)
		}
	}
	if second := listing[1].Name; !bytes.Equal(served[second], fileBytes(t, j, second)) {
		t.Fatalf("new segment: served bytes differ from the whole file after a clean fsync")
	}
}

// T-1b. Bytes already written but whose fsync has not returned are not served.
func TestReplication_ServedEndWaitsForFsync(t *testing.T) {
	j := testJournal(t, nil)
	entered := make(chan struct{})
	release := make(chan struct{})
	j.wrapFile = func(f fileHandle) fileHandle {
		return &gatedSyncFile{inner: f, onSync: func(call int32) error {
			if call == 1 {
				close(entered)
				<-release
			}
			return f.Sync()
		}}
	}
	changed := j.DurableChanged()
	done := make(chan error, 1)
	go func() { done <- j.WriteEffect(effect("slow-sync")) }()
	<-entered
	// On a failed assertion, let the blocked fsync finish so Close returns.
	var releaseOnce sync.Once
	releaseSync := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseSync)

	names, err := segmentNames(j.Dir())
	if err != nil || len(names) != 1 {
		t.Fatalf("segments = %v, %v", names, err)
	}
	if size := len(fileBytes(t, j, names[0])); size == 0 {
		t.Fatalf("precondition: the record must be in the file while its fsync runs")
	}
	data, end, err := j.ReadDurable(names[0], 0, 0)
	if err != nil || end != 0 || len(data) != 0 {
		t.Fatalf("during fsync ReadDurable = %d bytes, end %d, %v; want nothing served yet", len(data), end, err)
	}
	select {
	case <-changed:
		t.Fatal("DurableChanged fired before the fsync returned")
	default:
	}
	releaseSync()
	if err := <-done; err != nil {
		t.Fatalf("WriteEffect: %v", err)
	}
	select {
	case <-changed:
	case <-time.After(2 * time.Second):
		t.Fatal("DurableChanged did not fire after the fsync")
	}
	data, end, err = j.ReadDurable(names[0], 0, 0)
	if err != nil || !bytes.Equal(data, fileBytes(t, j, names[0])) || end != int64(len(data)) {
		t.Fatalf("after fsync ReadDurable = %d bytes end %d err %v; want the whole file", len(data), end, err)
	}
}

// T-2. A short write the journal cannot cut off is never served: the served
// end stays where the torn write began and no partial line is ever returned,
// although the forced rotation fsyncs the torn bytes. (The newline rule alone
// already guarantees this; the cap is defense in depth.)
func TestReplication_TornWriteIsNeverServed(t *testing.T) {
	j := testJournal(t, nil)
	var fail, torn atomic.Bool
	j.wrapFile = func(f fileHandle) fileHandle { return failSyncFile{inner: f, fail: &fail, tornOnce: &torn} }

	if err := j.WriteEffect(effect("whole-1")); err != nil {
		t.Fatal(err)
	}
	_, listing := servedAll(t, j)
	first, goodEnd := listing[0].Name, listing[0].Size

	torn.Store(true)
	if err := j.WriteEffect(effect("torn-2")); err == nil {
		t.Fatal("WriteEffect with a short write returned nil")
	}
	onDisk := fileBytes(t, j, first)
	if int64(len(onDisk)) <= goodEnd || onDisk[len(onDisk)-1] == '\n' {
		t.Fatalf("precondition: the torn half line must stay in the file (file %d bytes, durable %d)", len(onDisk), goodEnd)
	}
	if err := j.WriteEffect(effect("whole-3")); err != nil {
		t.Fatal(err)
	}
	served, listing := servedAll(t, j)
	if len(listing) != 2 || listing[0].Name != first || listing[0].Size != goodEnd {
		t.Fatalf("listing = %+v, want %s capped at %d plus a new segment", listing, first, goodEnd)
	}
	var all []string
	for _, seg := range listing {
		all = append(all, requestIDs(t, served[seg.Name])...)
	}
	if strings.Join(all, ",") != "effect:whole-1,effect:whole-3" {
		t.Fatalf("served records = %v", all)
	}
	// Reading right up to the cap from any offset never returns a partial
	// line: the last served byte is always a newline.
	for from := int64(0); from < goodEnd; from += 37 {
		data, end, err := j.ReadDurable(first, from, 0)
		if err != nil || end != goodEnd || from+int64(len(data)) != goodEnd || data[len(data)-1] != '\n' {
			t.Fatalf("ReadDurable(from=%d) = %d bytes, end %d, %v", from, len(data), end, err)
		}
	}
	if _, _, err := j.ReadDurable(first, goodEnd+1, 0); !errors.Is(err, ErrOffsetRange) {
		t.Fatalf("ReadDurable past the served end = %v, want ErrOffsetRange", err)
	}
}

// T-2b. A segment an earlier process left with a torn tail (longer than the
// backward scan's chunk) is served up to its last newline only.
func TestReplication_TornTailAtOpenIsNeverServed(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "settlement-journal")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	eff := func(id string) Record { r := effect(id); r.Kind, r.Effect = KindEffect, EffectSettle; return r }
	name := writeSegmentFile(t, dir, 1000, time.Now(), eff("kept-1"), eff("kept-2"))
	whole, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"v":1,"kind":"effect","request_id":"torn-3","pad":"` + strings.Repeat("t", 150<<10)); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	j := testJournal(t, func(o *Options) { o.Dir = dir })
	served, listing := servedAll(t, j)
	if len(listing) != 1 || listing[0].Size != int64(len(whole)) {
		t.Fatalf("listing = %+v, want %s at %d (its last newline)", listing, name, len(whole))
	}
	if !bytes.Equal(served[name], whole) {
		t.Fatal("served bytes are not the segment's complete lines")
	}
	if got := strings.Join(requestIDs(t, served[name]), ","); got != "effect:kept-1,effect:kept-2" {
		t.Fatalf("served records = %s", got)
	}
}

// T-3. After Prune, the listing leaves out the pruned segments, and the seals
// Prune carried forward are inside the served end of the active segment. A
// segment Prune is unlinking is neither listed nor readable.
func TestReplication_ListingAfterPrune(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "settlement-journal")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-10 * time.Hour)
	eff := func(id string) Record { r := effect(id); r.Kind, r.Effect = KindEffect, EffectSettle; return r }
	seal := func(r Record) Record {
		return Record{Kind: KindSeal, AccountID: r.AccountID, RequestID: r.RequestID, Effect: r.Effect, Result: SealSettled}
	}
	e1, e2, e3 := eff("e1"), eff("e2"), eff("e3")
	a := writeSegmentFile(t, dir, 1000, old, e1, e2)                 // e2 never sealed: A stays
	b := writeSegmentFile(t, dir, 2000, old, seal(e1), e3, seal(e3)) // fully sealed: B goes, e1's seal is carried

	j := testJournal(t, func(o *Options) { o.Dir = dir })
	if _, listing := servedAll(t, j); len(listing) != 2 {
		t.Fatalf("before prune listing = %+v", listing)
	}
	n, err := j.Prune(time.Now().Add(-6 * time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("Prune = %d, %v; want 1", n, err)
	}
	served, listing := servedAll(t, j)
	names := map[string]bool{}
	for _, seg := range listing {
		names[seg.Name] = true
	}
	if names[b] || !names[a] || len(listing) != 2 {
		t.Fatalf("after prune listing = %+v, want %s and the active segment, never %s", listing, a, b)
	}
	active := j.activeSegment()
	if !names[active] {
		t.Fatalf("active segment %s not listed", active)
	}
	if got := strings.Join(requestIDs(t, served[active]), ","); got != "seal:e1" {
		t.Fatalf("active segment served records = %q, want the carried seal of e1", got)
	}

	// A segment Prune is unlinking is left out even while it is on disk.
	j.mu.Lock()
	j.ix.unlinking[a] = true
	j.mu.Unlock()
	_, listing = servedAll(t, j)
	for _, seg := range listing {
		if seg.Name == a {
			t.Fatalf("listing includes %s while it is being unlinked", a)
		}
	}
	if _, _, err := j.ReadDurable(a, 0, 0); !errors.Is(err, ErrSegmentNotServed) {
		t.Fatalf("ReadDurable of an unlinking segment = %v, want ErrSegmentNotServed", err)
	}
	j.mu.Lock()
	delete(j.ix.unlinking, a)
	j.mu.Unlock()
}

// T-3b. When the fsync of carried records fails, Prune keeps the source
// segment, and the carried records are not served.
func TestReplication_PruneCarryFsyncFailureKeepsSourceListed(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "settlement-journal")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-10 * time.Hour)
	eff := func(id string) Record { r := effect(id); r.Kind, r.Effect = KindEffect, EffectSettle; return r }
	seal := func(r Record) Record {
		return Record{Kind: KindSeal, AccountID: r.AccountID, RequestID: r.RequestID, Effect: r.Effect, Result: SealSettled}
	}
	e1, e2 := eff("e1"), eff("e2")
	writeSegmentFile(t, dir, 1000, old, e1, e2)
	b := writeSegmentFile(t, dir, 2000, old, seal(e1))

	j := testJournal(t, func(o *Options) { o.Dir = dir })
	var fail atomic.Bool
	fail.Store(true)
	j.wrapFile = func(f fileHandle) fileHandle { return failSyncFile{inner: f, fail: &fail} }
	if _, err := j.Prune(time.Now().Add(-6 * time.Hour)); !errors.Is(err, errInjectedSync) {
		t.Fatalf("Prune = %v, want the injected fsync error", err)
	}
	served, listing := servedAll(t, j)
	var sawB bool
	for _, seg := range listing {
		sawB = sawB || seg.Name == b
		if seg.Name == j.activeSegment() && len(served[seg.Name]) != 0 {
			t.Fatalf("carried records served although their fsync failed: %q", served[seg.Name])
		}
	}
	if !sawB {
		t.Fatalf("listing = %+v: %s dropped although the carry was not durable", listing, b)
	}
}

// Names are checked strictly: nothing but a bare segment name is opened.
func TestReplication_RejectsBadSegmentNames(t *testing.T) {
	j := testJournal(t, nil)
	if err := j.WriteEffect(effect("x")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(j.Dir()), "secret"), []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"", ".", "..", "../secret", "effects-1-1.jsonl/../../secret", "/etc/passwd",
		"effects-1-1.jsonl\x00", "effects-a-1.jsonl", "effects-1-1.json", ".writable-1",
		"effects-1-1.jsonl.bak", "EFFECTS-1-1.jsonl", "effects-1-1-r1-x.jsonl", `effects-1-1\..\secret`,
	} {
		if _, _, err := j.ReadDurable(name, 0, 0); !errors.Is(err, ErrSegmentName) {
			t.Errorf("ReadDurable(%q) = %v, want ErrSegmentName", name, err)
		}
		if _, _, err := j.DurablePrefixSHA256(name, 0); !errors.Is(err, ErrSegmentName) {
			t.Errorf("DurablePrefixSHA256(%q) = %v, want ErrSegmentName", name, err)
		}
	}
	for _, name := range []string{"effects-1-2.jsonl", "effects-1-2-r3.jsonl", "effects-1-2-adopt.jsonl", "effects-1-2-r3-adopt.jsonl"} {
		if !ValidSegmentName(name) {
			t.Errorf("ValidSegmentName(%q) = false", name)
		}
		if _, _, err := j.ReadDurable(name, 0, 0); !errors.Is(err, ErrSegmentNotServed) {
			t.Errorf("ReadDurable(%q) of an absent segment = %v, want ErrSegmentNotServed", name, err)
		}
	}
	// A symlink that looks like a segment is never followed.
	link := "effects-9-9.jsonl"
	if err := os.Symlink(filepath.Join(filepath.Dir(j.Dir()), "secret"), filepath.Join(j.Dir(), link)); err != nil {
		t.Fatal(err)
	}
	j.mu.Lock()
	j.durable[link] = &durableSeg{end: 7, limit: -1}
	j.mu.Unlock()
	if data, _, err := j.ReadDurable(link, 0, 0); err == nil {
		t.Fatalf("ReadDurable followed a symlink: %q", data)
	}
}

// verify_to hashes exactly the served prefix and refuses past it.
func TestReplication_DurablePrefixSHA256(t *testing.T) {
	j := testJournal(t, nil)
	for _, id := range []string{"h-1", "h-2"} {
		if err := j.WriteEffect(effect(id)); err != nil {
			t.Fatal(err)
		}
	}
	_, listing := servedAll(t, j)
	name, end := listing[0].Name, listing[0].Size
	raw := fileBytes(t, j, name)
	for _, n := range []int64{0, 1, end / 2, end} {
		sum, gotEnd, err := j.DurablePrefixSHA256(name, n)
		if err != nil || gotEnd != end || sum != sha256.Sum256(raw[:n]) {
			t.Fatalf("DurablePrefixSHA256(%d) = %x, %d, %v", n, sum, gotEnd, err)
		}
	}
	if _, _, err := j.DurablePrefixSHA256(name, end+1); !errors.Is(err, ErrOffsetRange) {
		t.Fatalf("verify past the served end = %v, want ErrOffsetRange", err)
	}
}

// Readers never hold j.mu across file I/O: concurrent writers and readers
// run under -race without a served line ever being partial.
func TestReplication_ConcurrentReadersSeeOnlyCompleteRecords(t *testing.T) {
	j := testJournal(t, func(o *Options) { o.SegmentMaxBytes = 4 << 10 })
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 60; i++ {
				_ = j.WriteEffect(effect(strings.Repeat("w", w+1) + "-" + string(rune('a'+i%26))))
			}
		}(w)
	}
	readerErr := make(chan error, 1)
	go func() {
		defer close(readerErr)
		for {
			select {
			case <-stop:
				return
			default:
			}
			listing, err := j.ReplicationListing()
			if err != nil {
				readerErr <- err
				return
			}
			for _, seg := range listing {
				data, end, err := j.ReadDurable(seg.Name, 0, 0)
				if errors.Is(err, ErrSegmentNotServed) {
					continue
				}
				if err != nil {
					readerErr <- err
					return
				}
				if end < seg.Size || (len(data) > 0 && data[len(data)-1] != '\n') {
					readerErr <- errors.New("served a partial line or a shrinking end")
					return
				}
			}
		}
	}()
	wg.Wait()
	close(stop)
	if err := <-readerErr; err != nil {
		t.Fatal(err)
	}
	served, _ := servedAll(t, j)
	var count int
	for _, b := range served {
		count += len(requestIDs(t, b))
	}
	if count != 4*60 {
		t.Fatalf("served %d records, want %d", count, 4*60)
	}
}

// T-1c. Group commit with two writers: A's fsync is in flight while B
// appends; A's fsync succeeds, B's batch fsync fails. The served end is
// exactly the end of A's record: B's bytes, appended during A's fsync, are
// not covered by it (an implementation that measures the covered length
// after Sync() returns serves b-2), and B's WriteEffect failed.
func TestReplication_ConcurrentBatchFailureIsNeverServed(t *testing.T) {
	j := testJournal(t, nil)
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseSync := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseSync)
	j.wrapFile = func(f fileHandle) fileHandle {
		return &gatedSyncFile{inner: f, onSync: func(call int32) error {
			switch call {
			case 1:
				close(entered)
				<-release
				return f.Sync()
			case 2:
				return errInjectedSync
			}
			return f.Sync()
		}}
	}
	aDone := make(chan error, 1)
	go func() { aDone <- j.WriteEffect(effect("a-1")) }()
	<-entered
	j.mu.Lock()
	aEnd := j.segmentBytes
	j.mu.Unlock()

	bDone := make(chan error, 1)
	go func() { bDone <- j.WriteEffect(effect("b-2")) }()
	deadline := time.Now().Add(2 * time.Second)
	for {
		j.mu.Lock()
		appended := j.segmentBytes > aEnd
		j.mu.Unlock()
		if appended {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("b-2 was not appended while a-1's fsync was in flight")
		}
		time.Sleep(time.Millisecond)
	}
	releaseSync()
	if err := <-aDone; err != nil {
		t.Fatalf("WriteEffect a-1 = %v, want nil", err)
	}
	if err := <-bDone; !errors.Is(err, errInjectedSync) {
		t.Fatalf("WriteEffect b-2 = %v, want the injected fsync error", err)
	}
	served, listing := servedAll(t, j)
	if len(listing) != 1 || listing[0].Size != aEnd {
		t.Fatalf("listing = %+v, want one segment served exactly to the end of a-1 (%d)", listing, aEnd)
	}
	if got := strings.Join(requestIDs(t, served[listing[0].Name]), ","); got != "effect:a-1" {
		t.Fatalf("served records = %q, want only a-1", got)
	}
	if !bytes.Contains(fileBytes(t, j, listing[0].Name), []byte(`"b-2"`)) {
		t.Fatal("precondition: b-2 must be in the file")
	}
}

// T-3c. Prune runs between the listing's opens and its offsets snapshot: a
// listing that leaves out the pruned segment must cover the records Prune
// carried out of it (a listing that took the offsets before opening the
// files would list the active segment at its pre-carry size).
func TestReplication_ListingRacingPruneCoversCarriedRecords(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "settlement-journal")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-10 * time.Hour)
	eff := func(id string) Record { r := effect(id); r.Kind, r.Effect = KindEffect, EffectSettle; return r }
	seal := func(r Record) Record {
		return Record{Kind: KindSeal, AccountID: r.AccountID, RequestID: r.RequestID, Effect: r.Effect, Result: SealSettled}
	}
	e1, e2, e3 := eff("e1"), eff("e2"), eff("e3")
	writeSegmentFile(t, dir, 1000, old, e1, e2)
	b := writeSegmentFile(t, dir, 2000, old, seal(e1), e3, seal(e3))
	j := testJournal(t, func(o *Options) { o.Dir = dir })
	// An active segment exists before Prune, so the carry lands in a segment
	// the listing already opened.
	if err := j.WriteEffect(effect("live")); err != nil {
		t.Fatal(err)
	}
	active := j.activeSegment()

	var once sync.Once
	var pruned int
	var pruneErr error
	j.listingHook = func() { once.Do(func() { pruned, pruneErr = j.Prune(time.Now().Add(-6 * time.Hour)) }) }
	listing, err := j.ReplicationListing()
	j.listingHook = nil
	if err != nil {
		t.Fatal(err)
	}
	if pruneErr != nil || pruned != 1 {
		t.Fatalf("Prune inside the listing = %d, %v; want 1", pruned, pruneErr)
	}
	var activeSize int64 = -1
	for _, seg := range listing {
		if seg.Name == b {
			t.Fatalf("listing includes %s taken after it was unlinked", b)
		}
		if seg.Name == active {
			activeSize = seg.Size
		}
	}
	if activeSize < 0 {
		t.Fatalf("listing %+v lacks the active segment", listing)
	}
	data, _, err := j.ReadDurable(active, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(requestIDs(t, data[:activeSize]), ","); got != "effect:live,seal:e1" {
		t.Fatalf("active segment within the listed size = %q, want the live effect and the carried seal of e1", got)
	}
}

// gateSecondSync makes Sync call 2 block until release and then fail; other
// calls sync for real.
func gateSecondSync(entered, release chan struct{}) func(fileHandle) fileHandle {
	return func(f fileHandle) fileHandle {
		return &gatedSyncFile{inner: f, onSync: func(call int32) error {
			if call == 2 {
				close(entered)
				<-release
				return errInjectedSync
			}
			return f.Sync()
		}}
	}
}

func waitPendingBatch(t *testing.T, j *Journal) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		j.mu.Lock()
		p := j.pendingSync != nil
		j.mu.Unlock()
		if p {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no writer joined the pending batch")
		}
		time.Sleep(time.Millisecond)
	}
}

// T-1d. Batch A's fsync fails while B appends to the same segment; B's own
// fsync then "succeeds". That success proves nothing about B's bytes, which
// lie past the cap A's failure left: B's WriteEffect must fail, exactly as B
// is never served. (Acking B while never serving it would lose an acked
// effect on failover.)
func TestReplication_SuccessAfterFailedFsyncIsNotAcked(t *testing.T) {
	j := testJournal(t, nil)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	j.wrapFile = gateSecondSync(entered, release)
	if err := j.WriteEffect(effect("ok-0")); err != nil {
		t.Fatal(err)
	}
	aErr := make(chan error, 1)
	go func() { aErr <- j.WriteEffect(effect("bad-A")) }()
	<-entered
	bErr := make(chan error, 1)
	go func() { bErr <- j.WriteEffect(effect("late-B")) }()
	waitPendingBatch(t, j)
	once.Do(func() { close(release) })
	if err := <-aErr; !errors.Is(err, errInjectedSync) {
		t.Fatalf("WriteEffect bad-A = %v, want the injected fsync error", err)
	}
	if err := <-bErr; !errors.Is(err, ErrSegmentCapped) {
		t.Fatalf("WriteEffect late-B = %v, want ErrSegmentCapped: its fsync followed a failed one on the same segment", err)
	}
	if err := j.WriteEffect(effect("ok-C")); err != nil {
		t.Fatal(err)
	}
	served, listing := servedAll(t, j)
	var all []string
	for _, seg := range listing {
		all = append(all, requestIDs(t, served[seg.Name])...)
	}
	if strings.Join(all, ",") != "effect:ok-0,effect:ok-C" {
		t.Fatalf("served records = %v, want exactly [ok-0 ok-C]", all)
	}
}

// T-3d. Prune carries a seal into the active segment while another batch's
// fsync is failing on it. The carry's own fsync "succeeds" afterwards, but
// the seal is past the cap: Prune must keep the source segment, so the
// listing never drops it while the carried seal is unserved.
func TestReplication_PruneCarryPastCapKeepsSource(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "settlement-journal")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-10 * time.Hour)
	eff := func(id string) Record { r := effect(id); r.Kind, r.Effect = KindEffect, EffectSettle; return r }
	seal := func(r Record) Record {
		return Record{Kind: KindSeal, AccountID: r.AccountID, RequestID: r.RequestID, Effect: r.Effect, Result: SealSettled}
	}
	e1, e2 := eff("e1"), eff("e2")
	writeSegmentFile(t, dir, 1000, old, e1, e2)
	b := writeSegmentFile(t, dir, 2000, old, seal(e1))
	j := testJournal(t, func(o *Options) { o.Dir = dir })
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	t.Cleanup(func() { once.Do(func() { close(release) }) })
	j.wrapFile = gateSecondSync(entered, release)
	if err := j.WriteEffect(effect("ok-0")); err != nil {
		t.Fatal(err)
	}
	aErr := make(chan error, 1)
	go func() { aErr <- j.WriteEffect(effect("bad-A")) }()
	<-entered
	pErr := make(chan error, 1)
	go func() { _, err := j.Prune(time.Now().Add(-6 * time.Hour)); pErr <- err }()
	waitPendingBatch(t, j)
	once.Do(func() { close(release) })
	<-aErr
	if err := <-pErr; !errors.Is(err, ErrSegmentCapped) {
		t.Fatalf("Prune = %v, want ErrSegmentCapped from the carry's fsync", err)
	}
	served, listing := servedAll(t, j)
	var sawB bool
	var all []string
	for _, seg := range listing {
		sawB = sawB || seg.Name == b
		all = append(all, requestIDs(t, served[seg.Name])...)
	}
	if !sawB {
		t.Fatalf("listing %+v dropped %s while its carried seal is unserved (served %v)", listing, b, all)
	}
	if _, err := os.Stat(filepath.Join(dir, b)); err != nil {
		t.Fatalf("source segment %s removed: %v", b, err)
	}
}

// T-1e. The fsync before a rotation fails while a writer waits in the
// pending batch: that writer gets the error, and its record is never served,
// even after the retried rotation fsyncs the file successfully.
func TestReplication_RotationFsyncFailureCaps(t *testing.T) {
	j := testJournal(t, nil)
	var fail atomic.Bool
	j.wrapFile = func(f fileHandle) fileHandle { return failSyncFile{inner: f, fail: &fail} }
	if err := j.WriteEffect(effect("ok-1")); err != nil {
		t.Fatal(err)
	}
	// Stage a writer in the pending batch (white-box: deterministic).
	bad := effect("bad-2")
	bad.Kind, bad.Effect = KindEffect, EffectSettle
	if err := j.appendRecord(bad, false, true); err != nil {
		t.Fatal(err)
	}
	j.mu.Lock()
	pending := &syncBatch{file: j.file, name: j.segmentName, done: make(chan struct{})}
	j.pendingSync = pending
	j.forceRotate = true
	j.mu.Unlock()
	fail.Store(true)
	if err := j.WriteEffect(effect("x-3")); err == nil {
		t.Fatal("precondition: the rotation fsync must fail")
	}
	<-pending.done
	if !errors.Is(pending.err, errInjectedSync) {
		t.Fatalf("pending writer error = %v, want the injected fsync error", pending.err)
	}
	fail.Store(false)
	if err := j.WriteEffect(effect("ok-4")); err != nil {
		t.Fatal(err)
	}
	served, listing := servedAll(t, j)
	var all []string
	for _, seg := range listing {
		all = append(all, requestIDs(t, served[seg.Name])...)
	}
	if strings.Join(all, ",") != "effect:ok-1,effect:ok-4" {
		t.Fatalf("served records = %v, want exactly [ok-1 ok-4]", all)
	}
}

// T-1f. Close's fsync of a pending batch fails: nothing past the last good
// fsync is served afterwards.
func TestReplication_CloseFsyncFailureDoesNotAdvance(t *testing.T) {
	j := testJournal(t, nil)
	var fail atomic.Bool
	j.wrapFile = func(f fileHandle) fileHandle { return failSyncFile{inner: f, fail: &fail} }
	if err := j.WriteEffect(effect("ok-1")); err != nil {
		t.Fatal(err)
	}
	_, listing := servedAll(t, j)
	name, goodEnd := listing[0].Name, listing[0].Size
	bad := effect("bad-2")
	bad.Kind, bad.Effect = KindEffect, EffectSettle
	if err := j.appendRecord(bad, false, true); err != nil {
		t.Fatal(err)
	}
	j.mu.Lock()
	pending := &syncBatch{file: j.file, name: j.segmentName, done: make(chan struct{})}
	j.pendingSync = pending
	j.mu.Unlock()
	fail.Store(true)
	if err := j.Close(); !errors.Is(err, errInjectedSync) {
		t.Fatalf("Close = %v, want the injected fsync error", err)
	}
	data, end, err := j.ReadDurable(name, 0, 0)
	if err != nil || end != goodEnd || bytes.Contains(data, []byte("bad-2")) {
		t.Fatalf("after a failed Close fsync: end %d (want %d), err %v, bad-2 served=%v", end, goodEnd, err, bytes.Contains(data, []byte("bad-2")))
	}
}

// A tracked segment removed outside Prune is left out of the listing; the
// listing does not turn busy for good.
func TestReplication_ListingSkipsSegmentRemovedOutsidePrune(t *testing.T) {
	j := testJournal(t, func(o *Options) { o.SegmentMaxBytes = 300 })
	for _, id := range []string{"g-1", "g-2"} {
		if err := j.WriteEffect(effect(id)); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	_, listing := servedAll(t, j)
	if len(listing) != 2 {
		t.Fatalf("listing = %+v, want two segments", listing)
	}
	if err := os.Remove(filepath.Join(j.Dir(), listing[0].Name)); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		got, err := j.ReplicationListing()
		if err != nil {
			t.Fatalf("listing after an outside removal = %v", err)
		}
		if len(got) != 1 || got[0].Name != listing[1].Name {
			t.Fatalf("listing = %+v, want only %s", got, listing[1].Name)
		}
	}
}

// stageLateWriterAfterFailedFsync: ok-1 is durable, bad-A's fsync failed
// (segment capped, rotation forced), and late-B sits in the OLD segment in a
// pending batch, as a writer that appended while bad-A's fsync ran. White-box
// so the interleaving is deterministic.
func stageLateWriterAfterFailedFsync(t *testing.T, j *Journal, fail *atomic.Bool) *syncBatch {
	t.Helper()
	if err := j.WriteEffect(effect("ok-1")); err != nil {
		t.Fatal(err)
	}
	fail.Store(true)
	if err := j.WriteEffect(effect("bad-A")); !errors.Is(err, errInjectedSync) {
		t.Fatalf("WriteEffect bad-A = %v", err)
	}
	fail.Store(false)
	late := effect("late-B")
	late.Kind, late.Effect = KindEffect, EffectSettle
	j.mu.Lock()
	j.forceRotate = false // append to the old segment, as during bad-A's fsync
	j.mu.Unlock()
	if err := j.appendRecord(late, false, true); err != nil {
		t.Fatal(err)
	}
	j.mu.Lock()
	pending := &syncBatch{file: j.file, name: j.segmentName, done: make(chan struct{})}
	j.pendingSync = pending
	j.forceRotate = true
	j.mu.Unlock()
	return pending
}

func servedIDs(t *testing.T, j *Journal) string {
	t.Helper()
	served, listing := servedAll(t, j)
	var all []string
	for _, seg := range listing {
		all = append(all, requestIDs(t, served[seg.Name])...)
	}
	return strings.Join(all, ",")
}

// T-1g. The fsync before a rotation succeeds on a segment a failed fsync
// capped: the pending writer gets ErrSegmentCapped (not nil), the rotating
// writer's record lands in the new segment, and late-B is never served.
func TestReplication_RotationAfterFailedFsyncDoesNotAckPending(t *testing.T) {
	j := testJournal(t, nil)
	var fail atomic.Bool
	j.wrapFile = func(f fileHandle) fileHandle { return failSyncFile{inner: f, fail: &fail} }
	pending := stageLateWriterAfterFailedFsync(t, j, &fail)
	if err := j.WriteEffect(effect("ok-C")); err != nil {
		t.Fatalf("WriteEffect ok-C = %v", err)
	}
	<-pending.done
	if !errors.Is(pending.err, ErrSegmentCapped) {
		t.Fatalf("pending late-B error = %v, want ErrSegmentCapped", pending.err)
	}
	if got := servedIDs(t, j); got != "effect:ok-1,effect:ok-C" {
		t.Fatalf("served records = %s, want exactly ok-1, ok-C", got)
	}
}

// T-1h. Close's fsync succeeds on a segment a failed fsync capped: Close and
// the pending writer report ErrSegmentCapped, and late-B is never served.
func TestReplication_CloseAfterFailedFsyncDoesNotAckPending(t *testing.T) {
	j := testJournal(t, nil)
	var fail atomic.Bool
	j.wrapFile = func(f fileHandle) fileHandle { return failSyncFile{inner: f, fail: &fail} }
	pending := stageLateWriterAfterFailedFsync(t, j, &fail)
	if err := j.Close(); !errors.Is(err, ErrSegmentCapped) {
		t.Fatalf("Close = %v, want ErrSegmentCapped", err)
	}
	<-pending.done
	if !errors.Is(pending.err, ErrSegmentCapped) {
		t.Fatalf("pending late-B error = %v, want ErrSegmentCapped", pending.err)
	}
	if got := servedIDs(t, j); got != "effect:ok-1" {
		t.Fatalf("served records = %s, want only ok-1", got)
	}
}

// T-3e. Like T-3c, but no segment is active before Prune: the carry creates
// a new segment between the listing's opens and its snapshot. The listing
// must restart and list it, or the carried seal would be listed nowhere once
// its source is gone.
func TestReplication_ListingRacingPruneListsNewCarrySegment(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "settlement-journal")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-10 * time.Hour)
	eff := func(id string) Record { r := effect(id); r.Kind, r.Effect = KindEffect, EffectSettle; return r }
	seal := func(r Record) Record {
		return Record{Kind: KindSeal, AccountID: r.AccountID, RequestID: r.RequestID, Effect: r.Effect, Result: SealSettled}
	}
	e1, e2, e3 := eff("e1"), eff("e2"), eff("e3")
	writeSegmentFile(t, dir, 1000, old, e1, e2)
	b := writeSegmentFile(t, dir, 2000, old, seal(e1), e3, seal(e3))
	j := testJournal(t, func(o *Options) { o.Dir = dir })
	if j.activeSegment() != "" {
		t.Fatal("precondition: no active segment before Prune")
	}
	var once sync.Once
	var pruneErr error
	j.listingHook = func() { once.Do(func() { _, pruneErr = j.Prune(time.Now().Add(-6 * time.Hour)) }) }
	listing, err := j.ReplicationListing()
	j.listingHook = nil
	if err != nil || pruneErr != nil {
		t.Fatalf("listing = %v, prune = %v", err, pruneErr)
	}
	var sawSeal bool
	for _, seg := range listing {
		if seg.Name == b {
			t.Fatalf("listing includes %s after it was unlinked", b)
		}
		data, _, err := j.ReadDurable(seg.Name, 0, seg.Size)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range requestIDs(t, data[:seg.Size]) {
			sawSeal = sawSeal || id == "seal:e1"
		}
	}
	if !sawSeal {
		t.Fatalf("listing %+v: the seal carried out of %s is in no listed segment", listing, b)
	}
}
