package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/instance"
	"github.com/augstar/macprovider-gateway/internal/replica"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

// mirrorPrimary is a primary's peer listener over TLS serving a REAL
// settlement journal through PR1's handler and adapter. The handler can be
// swapped (restart) or wrapped (faults).
type mirrorPrimary struct {
	t       *testing.T
	dir     string
	mu      sync.Mutex
	j       *journal.Journal
	clock   time.Time
	seq     int
	gen     atomic.Value // string: the main database's generation
	noJnl   atomic.Bool  // serve without the journal (routes absent)
	wrap    atomic.Value // func(http.Handler) http.Handler
	srv     *httptest.Server
	client  *http.Client
	keys    []journal.Key // effects written
	segSize int64
	pruned  int // segments Prune removed
	sealed  int
}

var mirrorPrimaries atomic.Int64

func newMirrorPrimary(t *testing.T, segSize int64) *mirrorPrimary {
	t.Helper()
	// Each primary's clock starts an hour after the last one's, so two
	// primaries never write segments of the same name.
	start := time.Unix(1_800_000_000, 0).Add(time.Duration(mirrorPrimaries.Add(1)) * time.Hour)
	p := &mirrorPrimary{t: t, dir: filepath.Join(t.TempDir(), "settlement-journal"), clock: start, segSize: segSize}
	p.gen.Store("aaaaaaaaaaaa/1")
	p.open()
	id, err := replica.NewPeerIdentity(bytes.Repeat([]byte{0x33}, replica.SeedBytes))
	if err != nil {
		t.Fatal(err)
	}
	p.srv = httptest.NewUnstartedServer(http.HandlerFunc(p.serve))
	p.srv.TLS = id.ServerTLS()
	p.srv.StartTLS()
	t.Cleanup(func() {
		p.srv.Close()
		p.mu.Lock()
		if p.j != nil {
			_ = p.j.Close()
		}
		p.mu.Unlock()
	})
	p.client = id.Client(10 * time.Second)
	return p
}

func (p *mirrorPrimary) now() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.clock = p.clock.Add(7 * time.Millisecond)
	return p.clock
}

func (p *mirrorPrimary) open() {
	p.t.Helper()
	j, err := journal.Open(journal.Options{Dir: p.dir, Fsync: true, SegmentMaxBytes: p.segSize, Now: p.now})
	if err != nil {
		p.t.Fatal(err)
	}
	p.mu.Lock()
	p.j = j
	p.mu.Unlock()
}

func (p *mirrorPrimary) journal() *journal.Journal {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.j
}

// restart closes the journal and opens it again (a primary restart).
func (p *mirrorPrimary) restart() {
	p.t.Helper()
	if err := p.journal().Close(); err != nil {
		p.t.Fatal(err)
	}
	p.mu.Lock()
	p.clock = p.clock.Add(time.Second)
	p.mu.Unlock()
	p.open()
}

func (p *mirrorPrimary) serve(w http.ResponseWriter, r *http.Request) {
	opt := replica.HandlerOptions{
		StatusFunc: func() replica.PeerStatus {
			return replica.PeerStatus{Generations: map[string]string{mainDatabase: p.gen.Load().(string)}}
		},
	}
	if !p.noJnl.Load() {
		opt.Journal = journalReplicationSource{j: p.journal()}
	}
	var h http.Handler = replica.Handler(map[string]*replica.Source{}, opt)
	if fn, ok := p.wrap.Load().(func(http.Handler) http.Handler); ok && fn != nil {
		h = fn(h)
	}
	h.ServeHTTP(w, r)
}

func (p *mirrorPrimary) setWrap(fn func(http.Handler) http.Handler) { p.wrap.Store(fn) }

func (p *mirrorPrimary) effect(kind string) journal.Key {
	p.t.Helper()
	p.seq++
	rec := journal.Record{
		AccountID: "acct_m", RequestID: fmt.Sprintf("req-%05d", p.seq), Effect: kind,
		WindowDate: "2027-01-01", PromptTokens: 3, CompletionTokens: 4, TotalTokens: 7, MaxTotalTokens: 9,
		TokenSource: "provider_reported", Outcome: "ok",
	}
	if err := p.journal().WriteEffect(rec); err != nil {
		p.t.Fatal(err)
	}
	k := rec.Key()
	p.keys = append(p.keys, k)
	return k
}

func (p *mirrorPrimary) seal(k journal.Key) {
	p.t.Helper()
	if err := p.journal().WriteSeal(k, journal.SealSettled); err != nil {
		p.t.Fatal(err)
	}
	p.sealed++
}

func (p *mirrorPrimary) prune() {
	p.t.Helper()
	n, err := p.journal().Prune(time.Now().Add(time.Hour))
	if err != nil {
		p.t.Fatal(err)
	}
	p.pruned += n
}

func (p *mirrorPrimary) follower(dir string) *replica.JournalFollower {
	return &replica.JournalFollower{
		Dir: dir, BaseURL: p.srv.URL, Client: p.client, Database: mainDatabase,
		Wait: -1, VerifyInterval: time.Nanosecond, UnsealedInterval: time.Nanosecond, ManifestInterval: time.Nanosecond,
		RotateEvery: time.Nanosecond,
	}
}

// served returns the primary's served bytes of every listed segment, and
// fails unless every segment's served end is its file size (no record
// waits for an fsync), so the primary's files are exactly what it serves.
func (p *mirrorPrimary) served() map[string][]byte {
	p.t.Helper()
	segs, err := p.journal().ReplicationListing()
	if err != nil {
		p.t.Fatal(err)
	}
	out := map[string][]byte{}
	for _, s := range segs {
		raw, err := os.ReadFile(filepath.Join(p.dir, s.Name))
		if err != nil {
			p.t.Fatal(err)
		}
		if int64(len(raw)) != s.Size {
			p.t.Fatalf("segment %s: served %d of %d bytes; the comparison needs everything durable", s.Name, s.Size, len(raw))
		}
		out[s.Name] = raw
	}
	return out
}

func mirrorSegments(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]byte{}
	for _, e := range entries {
		if !journal.ValidSegmentName(e.Name()) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		out[e.Name()] = raw
	}
	return out
}

func mirrorSegmentsIfAny(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return mirrorSegments(t, dir)
}

func unsealedKeys(t *testing.T, dir string) []string {
	t.Helper()
	res, err := journal.ScanDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if res.Malformed != 0 {
		t.Fatalf("%s: %d malformed lines", dir, res.Malformed)
	}
	out := make([]string, 0, len(res.Unsealed))
	for _, r := range res.Unsealed {
		out = append(out, r.RequestID+"|"+r.Effect)
	}
	sort.Strings(out)
	return out
}

// converge runs passes until the mirror has everything and no deletion is
// left.
func converge(t *testing.T, f *replica.JournalFollower) {
	t.Helper()
	for i := 0; i < 50; i++ {
		res, err := f.Pass(context.Background())
		if err == nil && res.CaughtUp {
			return
		}
	}
	t.Fatalf("mirror never caught up: %+v", f.Status())
}

// assertMirrorEqual is the decisive check: same segment names, the same
// bytes as the primary serves, and the same unsealed effects (the money
// view) in journal.ScanDir of both directories.
func assertMirrorEqual(t *testing.T, p *mirrorPrimary, mirror string) {
	t.Helper()
	want := p.served()
	got := mirrorSegments(t, mirror)
	wantNames, gotNames := sortedKeys(want), sortedKeys(got)
	if strings.Join(wantNames, ",") != strings.Join(gotNames, ",") {
		t.Fatalf("segment names differ:\nprimary %v\nmirror  %v", wantNames, gotNames)
	}
	for name, b := range want {
		if !bytes.Equal(got[name], b) {
			t.Fatalf("segment %s differs: mirror %d bytes, primary %d", name, len(got[name]), len(b))
		}
	}
	wu, gu := unsealedKeys(t, p.dir), unsealedKeys(t, mirror)
	if strings.Join(wu, ",") != strings.Join(gu, ",") {
		t.Fatalf("unsealed effects differ:\nprimary %v\nmirror  %v", wu, gu)
	}
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// T-6: random append/seal/rotate/prune/restart sequences on a real journal,
// with the follower pulling (and restarting) in between. At quiescence the
// mirror equals what the primary serves, segment by segment, and has the
// same unsealed effects.
func TestJournalMirrorPropertyConverges(t *testing.T) {
	seeds := 10
	if testing.Short() {
		seeds = 2
	}
	var pruned, sealed, deleted int
	defer func() {
		// The sequences must exercise what the rules are about.
		if !t.Failed() && (pruned == 0 || sealed == 0 || deleted == 0) {
			t.Fatalf("sequences too weak: pruned %d sealed %d mirror deletions %d", pruned, sealed, deleted)
		}
	}()
	for seed := 1; seed <= seeds; seed++ {
		t.Run(fmt.Sprintf("seed%d", seed), func(t *testing.T) {
			rng := mrand.New(mrand.NewPCG(uint64(seed), 99))
			p := newMirrorPrimary(t, 1500)
			mirror := filepath.Join(t.TempDir(), replica.JournalMirrorDirName)
			f := p.follower(mirror)
			defer func() { _ = f.Close() }()
			kinds := []string{journal.EffectSettle, journal.EffectRoutedDispatch, journal.EffectRoutedClose, journal.EffectMediaAdmit}
			var open []journal.Key
			seen := map[string]bool{}
			for op := 0; op < 80; op++ {
				for name := range mirrorSegmentsIfAny(t, mirror) {
					seen[name] = true
				}
				switch n := rng.IntN(20); {
				case n < 8:
					open = append(open, p.effect(kinds[rng.IntN(len(kinds))]))
				case n < 13 && len(open) > 0:
					i := rng.IntN(len(open))
					p.seal(open[i])
					open = append(open[:i], open[i+1:]...)
				case n < 15:
					p.prune()
				case n < 16:
					p.restart()
				case n < 17:
					_ = f.Close()
					f = p.follower(mirror)
				default:
					for k := rng.IntN(3); k >= 0; k-- {
						_, _ = f.Pass(context.Background())
					}
				}
			}
			// One fsynced effect makes every seal before it durable, so
			// the primary's files are what it serves.
			p.effect(journal.EffectSettle)
			converge(t, f)
			// A held deletion is decided once the primary serves more.
			p.effect(journal.EffectSettle)
			converge(t, f)
			assertMirrorEqual(t, p, mirror)
			final := mirrorSegments(t, mirror)
			for name := range seen {
				if _, ok := final[name]; !ok {
					deleted++
				}
			}
			pruned += p.pruned
			sealed += p.sealed
			f.ScanUnsealed()
			st := f.Status()
			if !st.Verified || st.VerifyFailures != 0 || st.LagBytes != 0 || st.Unsealed != len(unsealedKeys(t, p.dir)) {
				t.Fatalf("status after convergence: %+v", st)
			}
		})
	}
}

// T-7: a standby that crashed mid-append left a cut record and bytes that
// never reached the disk (zeros). On restart the follower cuts every
// segment back to its last '\n' and converges byte for byte. Prefix checks
// are off, so only that cut can repair the mirror.
func TestJournalMirrorCrashMidAppendTrimsAndConverges(t *testing.T) {
	p := newMirrorPrimary(t, 4096)
	mirror := filepath.Join(t.TempDir(), replica.JournalMirrorDirName)
	for i := 0; i < 30; i++ {
		k := p.effect(journal.EffectSettle)
		if i%3 == 0 {
			p.seal(k)
		}
	}
	f := p.follower(mirror)
	f.VerifyInterval = time.Hour
	converge(t, f)
	_ = f.Close()

	rng := mrand.New(mrand.NewPCG(7, 7))
	for name, b := range mirrorSegments(t, mirror) {
		// Cut inside a record, then add what a lost write leaves behind.
		cut := int64(rng.IntN(len(b)-2) + 1)
		for b[cut-1] == '\n' {
			cut--
		}
		if err := os.Truncate(filepath.Join(mirror, name), cut); err != nil {
			t.Fatal(err)
		}
		fd, err := os.OpenFile(filepath.Join(mirror, name), os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fd.Write(make([]byte, 37))
		_ = fd.Close()
	}
	for i := 0; i < 5; i++ {
		p.effect(journal.EffectSettle)
	}
	f = p.follower(mirror)
	f.VerifyInterval = time.Hour
	defer func() { _ = f.Close() }()
	converge(t, f)
	assertMirrorEqual(t, p, mirror)
	// The cut at start repaired it, not a prefix check and a re-fetch.
	if st := f.Status(); st.VerifyFailures != 0 || st.PullErrors["range"] != 0 {
		t.Fatalf("repaired by something else than the cut: %+v", st)
	}
}

// T-8: a primary that does not serve its journal: supported=false, nothing
// written, nothing deleted.
func TestJournalMirrorUnsupportedPrimary(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(p *mirrorPrimary)
	}{
		{"no journal_enabled", func(p *mirrorPrimary) { p.noJnl.Store(true) }},
		{"plain 404 on the routes", func(p *mirrorPrimary) {
			p.setWrap(func(h http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.HasPrefix(r.URL.Path, replica.JournalSegmentsPath) {
						http.NotFound(w, r)
						return
					}
					h.ServeHTTP(w, r)
				})
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newMirrorPrimary(t, 4096)
			p.effect(journal.EffectSettle)
			mirror := filepath.Join(t.TempDir(), replica.JournalMirrorDirName)
			f := p.follower(mirror)
			converge(t, f)
			before := mirrorSegments(t, mirror)
			_ = f.Close()
			// The primary's journal moves on without its old segments...
			p.prune()
			p.restart()
			p.effect(journal.EffectSettle)
			tc.set(p)
			f = p.follower(mirror)
			defer func() { _ = f.Close() }()
			for i := 0; i < 3; i++ {
				if _, err := f.Pass(context.Background()); !errors.Is(err, replica.ErrJournalUnsupported) {
					t.Fatalf("pass %d: %v, want ErrJournalUnsupported", i, err)
				}
			}
			if st := f.Status(); st.Supported || st.LastError != "unsupported" {
				t.Fatalf("status %+v", st)
			}
			// ...but the mirror is left exactly as it was.
			after := mirrorSegments(t, mirror)
			if len(after) != len(before) {
				t.Fatalf("mirror segments %v, want %v", sortedKeys(after), sortedKeys(before))
			}
			for name, b := range before {
				if !bytes.Equal(after[name], b) {
					t.Fatalf("segment %s changed", name)
				}
			}
		})
	}
}

// T-8b: the prune race. A chunk 404 (segment-gone) never deletes a mirror
// segment, and a segment the listing no longer has is deleted only once
// every listed segment is caught up in that pass.
func TestJournalMirrorPruneRace(t *testing.T) {
	p := newMirrorPrimary(t, 1200)
	mirror := filepath.Join(t.TempDir(), replica.JournalMirrorDirName)
	var keys []journal.Key
	for i := 0; i < 24; i++ {
		keys = append(keys, p.effect(journal.EffectSettle))
	}
	f := p.follower(mirror)
	defer func() { _ = f.Close() }()
	converge(t, f)
	segs := sortedKeys(mirrorSegments(t, mirror))
	if len(segs) < 3 {
		t.Fatalf("want at least 3 segments, have %v", segs)
	}
	first := segs[0]
	firstBytes := mirrorSegments(t, mirror)[first]

	// Seal everything in the oldest segment plus a few later effects; Prune
	// carries the later seals forward into the active segment and unlinks
	// the oldest one.
	for _, k := range keys[:12] {
		p.seal(k)
	}
	p.effect(journal.EffectSettle)
	converge(t, f) // the mirror has the seals before the primary prunes
	p.prune()
	listing, err := p.journal().ReplicationListing()
	if err != nil {
		t.Fatal(err)
	}
	active := listing[len(listing)-1].Name
	for _, s := range listing {
		if s.Name == first {
			t.Fatalf("setup: %s was not pruned", first)
		}
	}

	// The active segment (holding the carried seals) answers segment-gone
	// and so does a listed middle segment.
	var gone atomic.Bool
	gone.Store(true)
	p.setWrap(func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if gone.Load() && strings.HasPrefix(r.URL.Path, replica.JournalSegmentsPath+"/") && !r.URL.Query().Has("verify_to") {
				w.Header().Set(replica.StatusHeader, replica.JournalSegmentGone)
				http.Error(w, "gone", http.StatusNotFound)
				return
			}
			h.ServeHTTP(w, r)
		})
	})
	// The mirror is also behind on a listed segment it holds: cut its copy
	// after the first record. Its chunks answer segment-gone too.
	var behind string
	for _, s := range listing {
		if _, ok := mirrorSegments(t, mirror)[s.Name]; ok && s.Name != active {
			behind = s.Name
			break
		}
	}
	if behind == "" {
		t.Fatal("setup: no listed segment held by the mirror")
	}
	held := mirrorSegments(t, mirror)[behind]
	if err := os.Truncate(filepath.Join(mirror, behind), int64(bytes.IndexByte(held, '\n')+1)); err != nil {
		t.Fatal(err)
	}
	// A standby restart picks the shorter copy up.
	_ = f.Close()
	f = p.follower(mirror)
	behindBefore := mirrorSegments(t, mirror)[behind]
	activeBefore := mirrorSegments(t, mirror)[active]
	for i := 0; i < 3; i++ {
		res, _ := f.Pass(context.Background())
		if res.CaughtUp {
			t.Fatal("caught up while chunks answer segment-gone")
		}
	}
	now := mirrorSegments(t, mirror)
	if !bytes.Equal(now[first], firstBytes) {
		t.Fatalf("%s deleted or changed before the listed segments caught up", first)
	}
	if !bytes.Equal(now[active], activeBefore) {
		t.Fatalf("listed segment %s changed on a chunk 404", active)
	}
	if b, ok := now[behind]; !ok || !bytes.Equal(b, behindBefore) {
		t.Fatalf("listed segment %s deleted or changed on a chunk 404", behind)
	}
	// With the oldest segment still there, nothing looks unsealed that the
	// primary has sealed: the mirror only lags.
	gone.Store(false)
	converge(t, f)
	if a, _ := filepath.Glob(mirror + ".*"); len(a) != 0 {
		t.Fatalf("archived on a prune race: %v", a)
	}
	if _, ok := mirrorSegments(t, mirror)[first]; ok {
		t.Fatalf("%s kept after the pass caught up", first)
	}
	assertMirrorEqual(t, p, mirror)
}

// T-9s: a new source database archives the mirror (renamed, never
// deleted); a newer generation that shares no segment archives it too,
// one that shares segments does not; an older generation writes nothing.
func TestJournalMirrorSourceIdentity(t *testing.T) {
	p := newMirrorPrimary(t, 4096)
	parent := t.TempDir()
	mirror := filepath.Join(parent, replica.JournalMirrorDirName)
	p.effect(journal.EffectSettle)
	f := p.follower(mirror)
	defer func() { _ = f.Close() }()
	converge(t, f)
	src, ok, err := replica.ReadJournalMirrorSource(mirror)
	if err != nil || !ok || src.DatabaseID != "aaaaaaaaaaaa" || src.Generation != 1 || src.LastGeneration != 1 {
		t.Fatalf("source.json %+v ok=%v err=%v", src, ok, err)
	}
	if fi, err := os.Stat(filepath.Join(mirror, replica.JournalMirrorSourceFile)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("source.json mode: %v %v", fi, err)
	}
	if fi, err := os.Stat(mirror); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("mirror dir mode: %v %v", fi, err)
	}
	old := mirrorSegments(t, mirror)

	archives := func() []string {
		m, _ := filepath.Glob(filepath.Join(parent, replica.JournalMirrorDirName+".*"))
		return m
	}

	// Restart of the same primary: generation 2, same segments listed.
	p.gen.Store("aaaaaaaaaaaa/2")
	p.restart()
	p.effect(journal.EffectSettle)
	converge(t, f)
	if a := archives(); len(a) != 0 {
		t.Fatalf("restart archived the mirror: %v", a)
	}
	if src, _, _ := replica.ReadJournalMirrorSource(mirror); src.Generation != 1 || src.LastGeneration != 2 {
		t.Fatalf("source.json after restart %+v", src)
	}

	// An older generation (an old primary still running) writes nothing.
	p.gen.Store("aaaaaaaaaaaa/1")
	p.effect(journal.EffectSettle)
	sizeBefore := mirrorSegments(t, mirror)
	for i := 0; i < 2; i++ {
		if _, err := f.Pass(context.Background()); !errors.Is(err, replica.ErrJournalSourceStale) {
			t.Fatalf("stale generation: %v", err)
		}
	}
	if got := mirrorSegments(t, mirror); len(got) != len(sizeBefore) {
		t.Fatal("stale source changed the mirror")
	} else {
		for n, b := range sizeBefore {
			if !bytes.Equal(got[n], b) {
				t.Fatalf("stale source wrote to %s", n)
			}
		}
	}

	// A new database id: the mirror is renamed with its bytes and a new one
	// starts.
	p.gen.Store("bbbbbbbbbbbb/5")
	converge(t, f)
	a := archives()
	if len(a) != 1 {
		t.Fatalf("archives %v, want one", a)
	}
	for name, b := range old {
		got, err := os.ReadFile(filepath.Join(a[0], name))
		if err != nil || len(got) < len(b) || !bytes.Equal(got[:len(b)], b) {
			t.Fatalf("archive lost %s: %v", name, err)
		}
	}
	if src, _, _ := replica.ReadJournalMirrorSource(mirror); src.DatabaseID != "bbbbbbbbbbbb" || src.Generation != 5 {
		t.Fatalf("new source.json %+v", src)
	}
	assertMirrorEqual(t, p, mirror)

	// A role flip: same database, newer generation, a journal that shares
	// no segment with the mirror (the other gateway's journal).
	other := newMirrorPrimary(t, 4096)
	other.gen.Store("bbbbbbbbbbbb/9")
	other.effect(journal.EffectRoutedDispatch)
	f.BaseURL = other.srv.URL
	f.Client = other.client
	converge(t, f)
	if a := archives(); len(a) != 2 {
		t.Fatalf("role flip: archives %v, want two", a)
	}
	assertMirrorEqual(t, other, mirror)
}

// T-9s: past the cap nothing more is written and last_error is full.
func TestJournalMirrorCap(t *testing.T) {
	p := newMirrorPrimary(t, 1<<20)
	mirror := filepath.Join(t.TempDir(), replica.JournalMirrorDirName)
	for i := 0; i < 10; i++ {
		p.effect(journal.EffectSettle)
	}
	f := p.follower(mirror)
	defer func() { _ = f.Close() }()
	converge(t, f)
	var total int
	for _, b := range mirrorSegments(t, mirror) {
		total += len(b)
	}
	f.Cap = int64(total) + 100
	for i := 0; i < 10; i++ {
		p.effect(journal.EffectSettle)
	}
	for i := 0; i < 3; i++ {
		if _, err := f.Pass(context.Background()); !errors.Is(err, replica.ErrJournalMirrorFull) {
			t.Fatalf("pass %d: %v, want ErrJournalMirrorFull", i, err)
		}
	}
	var after int
	for _, b := range mirrorSegments(t, mirror) {
		after += len(b)
	}
	if after != total {
		t.Fatalf("mirror grew past the cap: %d -> %d (cap %d)", total, after, f.Cap)
	}
	if st := f.Status(); st.LastError != "full" || st.LagBytes == 0 {
		t.Fatalf("status %+v", st)
	}
	// Below the cap again, it follows on.
	f.Cap = 1 << 30
	converge(t, f)
}

// The start-of-pass projection counts only listed sizes. A chunk can carry
// more than the listing said (records appended after the listing, or a
// long-poll on the newest segment), so each chunk is checked against the
// cap as well. Here the listing lags the journal by nearly all new bytes: the
// projection fits, and only the per-chunk check keeps the mirror under Cap.
func TestJournalMirrorChunkPastListingRespectsCap(t *testing.T) {
	p := newMirrorPrimary(t, 1<<20)
	mirror := filepath.Join(t.TempDir(), replica.JournalMirrorDirName)
	for i := 0; i < 10; i++ {
		p.effect(journal.EffectSettle)
	}
	f := p.follower(mirror)
	defer func() { _ = f.Close() }()
	converge(t, f)
	var total int
	for _, b := range mirrorSegments(t, mirror) {
		total += len(b)
	}
	old, err := p.journal().ReplicationListing()
	if err != nil {
		t.Fatal(err)
	}
	if len(old) != 1 {
		t.Fatalf("want one segment, got %d", len(old))
	}
	f.Cap = int64(total) + 100
	for i := 0; i < 10; i++ {
		p.effect(journal.EffectSettle)
	}
	// The listing reports one byte more than the mirror holds: the
	// projection (total+1) fits under the cap; the chunk then serves every
	// new record (well over 100 bytes).
	p.setWrap(func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == replica.JournalSegmentsPath {
				segs := []replica.JournalSegment{{Name: old[0].Name, Size: old[0].Size + 1}}
				_ = json.NewEncoder(w).Encode(replica.JournalListing{Segments: segs})
				return
			}
			h.ServeHTTP(w, r)
		})
	})
	if _, err := f.Pass(context.Background()); !errors.Is(err, replica.ErrJournalMirrorFull) {
		t.Fatalf("pass: %v, want ErrJournalMirrorFull", err)
	}
	var after int
	for _, b := range mirrorSegments(t, mirror) {
		after += len(b)
	}
	if after > int(f.Cap) || after != total {
		t.Fatalf("mirror holds %d bytes, had %d, cap %d", after, total, f.Cap)
	}
	if st := f.Status(); st.LastError != "full" {
		t.Fatalf("status %+v", st)
	}
}

// T-9s: names from a hostile listing are refused whole; nothing is written
// inside or outside the mirror.
func TestJournalMirrorRejectsHostileListings(t *testing.T) {
	p := newMirrorPrimary(t, 4096)
	p.effect(journal.EffectSettle)
	parent := t.TempDir()
	mirror := filepath.Join(parent, replica.JournalMirrorDirName)
	bad := []string{
		"../effects-1-1.jsonl", "effects-1-1.jsonl/../../x.jsonl", "/tmp/effects-1-1.jsonl",
		"..", ".", "", "effects-1-1.jsonl\x00", "effects-1-1.JSONL", ".instance.lock",
		replica.JournalMirrorSourceFile, "effects-1-1.jsonl%2f..", "..%2feffects-1-1.jsonl",
		strings.Repeat("9", 200) + ".jsonl",
	}
	var name atomic.Value
	p.setWrap(func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == replica.JournalSegmentsPath {
				real, err := p.journal().ReplicationListing()
				if err != nil {
					t.Error(err)
				}
				segs := []replica.JournalSegment{{Name: name.Load().(string), Size: 64}}
				for _, s := range real {
					segs = append(segs, replica.JournalSegment{Name: s.Name, Size: s.Size})
				}
				_ = json.NewEncoder(w).Encode(replica.JournalListing{Segments: segs})
				return
			}
			// Chunks of the hostile name get well-formed data, so only
			// the follower's own name checks keep it out of the file system.
			if tail, ok := strings.CutPrefix(r.URL.EscapedPath(), replica.JournalSegmentsPath+"/"); ok {
				if n, err := url.PathUnescape(tail); err == nil && n == name.Load().(string) {
					body := []byte(strings.Repeat("x", 63) + "\n")
					sum := sha256.Sum256(body)
					w.Header().Set(replica.JournalStartHeader, r.URL.Query().Get("from"))
					w.Header().Set(replica.JournalEndHeader, fmt.Sprint(len(body)))
					w.Header().Set(replica.JournalDurableHeader, fmt.Sprint(len(body)))
					w.Header().Set(replica.JournalSHA256Header, hex.EncodeToString(sum[:]))
					_, _ = w.Write(body)
					return
				}
			}
			h.ServeHTTP(w, r)
		})
	})
	f := p.follower(mirror)
	defer func() { _ = f.Close() }()
	for _, n := range bad {
		name.Store(n)
		_, err := f.Pass(context.Background())
		// Decisive: nothing was written, inside or outside the mirror.
		entries, _ := os.ReadDir(parent)
		if len(entries) != 1 || entries[0].Name() != replica.JournalMirrorDirName {
			t.Fatalf("%q: files outside the mirror: %v", n, entries)
		}
		inner, _ := os.ReadDir(mirror)
		for _, e := range inner {
			if e.Name() != ".instance.lock" && e.Name() != replica.JournalMirrorSourceFile {
				t.Fatalf("%q: unexpected mirror file %s", n, e.Name())
			}
		}
		if err == nil {
			t.Fatalf("listing with %q accepted", n)
		}
		if st := f.Status(); st.LastError != "bad_listing" {
			t.Fatalf("%q: last_error %q", n, st.LastError)
		}
	}
}

// T-9s: chunk answers that do not match what was asked (start, length,
// SHA-256, size) are refused and nothing is written.
func TestJournalMirrorRejectsBadChunks(t *testing.T) {
	for _, tc := range []struct {
		name string
		code string
		edit func(h http.Header, body []byte) []byte
	}{
		{"start", "bad_response", func(h http.Header, b []byte) []byte { h.Set(replica.JournalStartHeader, "5"); return b }},
		{"sha", "sha_mismatch", func(h http.Header, b []byte) []byte {
			h.Set(replica.JournalSHA256Header, strings.Repeat("00", 32))
			return b
		}},
		{"body longer than end", "sha_mismatch", func(h http.Header, b []byte) []byte { return append(b, []byte("{\"x\":1}\n")...) }},
		{"durable below end", "bad_response", func(h http.Header, b []byte) []byte { h.Set(replica.JournalDurableHeader, "1"); return b }},
		{"a line that is not a record", "bad_record", func(h http.Header, b []byte) []byte {
			// Consistent headers and SHA-256: only the record check refuses it.
			body := append([]byte("not a record\n"), b...)
			sum := sha256.Sum256(body)
			h.Set(replica.JournalEndHeader, fmt.Sprint(len(body)))
			h.Set(replica.JournalDurableHeader, fmt.Sprint(len(body)))
			h.Set(replica.JournalSHA256Header, hex.EncodeToString(sum[:]))
			return body
		}},
		{"another record version", "bad_record", func(h http.Header, b []byte) []byte {
			body := append([]byte(`{"v":2,"kind":"effect"}`+"\n"), b...)
			sum := sha256.Sum256(body)
			h.Set(replica.JournalEndHeader, fmt.Sprint(len(body)))
			h.Set(replica.JournalDurableHeader, fmt.Sprint(len(body)))
			h.Set(replica.JournalSHA256Header, hex.EncodeToString(sum[:]))
			return body
		}},
		{"an unknown kind", "bad_record", func(h http.Header, b []byte) []byte {
			body := append([]byte(`{"v":1,"kind":"other"}`+"\n"), b...)
			sum := sha256.Sum256(body)
			h.Set(replica.JournalEndHeader, fmt.Sprint(len(body)))
			h.Set(replica.JournalDurableHeader, fmt.Sprint(len(body)))
			h.Set(replica.JournalSHA256Header, hex.EncodeToString(sum[:]))
			return body
		}},
		{"no whole record", "bad_record", func(h http.Header, b []byte) []byte {
			body := b[:len(b)-1]
			sum := sha256.Sum256(body)
			h.Set(replica.JournalEndHeader, fmt.Sprint(len(body)))
			h.Set(replica.JournalDurableHeader, fmt.Sprint(len(body)))
			h.Set(replica.JournalSHA256Header, hex.EncodeToString(sum[:]))
			return body
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newMirrorPrimary(t, 4096)
			p.effect(journal.EffectSettle)
			p.setWrap(func(h http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if !strings.HasPrefix(r.URL.Path, replica.JournalSegmentsPath+"/") {
						h.ServeHTTP(w, r)
						return
					}
					rec := deadlineRecorder{httptest.NewRecorder()}
					h.ServeHTTP(rec, r)
					body := rec.Body.Bytes()
					if rec.Code == http.StatusOK {
						if len(body) == 0 {
							t.Errorf("setup: the recorded chunk is empty")
						}
						body = tc.edit(rec.Header(), body)
					}
					for k, v := range rec.Header() {
						w.Header()[k] = v
					}
					w.Header().Del("Content-Length")
					w.WriteHeader(rec.Code)
					_, _ = w.Write(body)
				})
			})
			mirror := filepath.Join(t.TempDir(), replica.JournalMirrorDirName)
			f := p.follower(mirror)
			defer func() { _ = f.Close() }()
			if _, err := f.Pass(context.Background()); err == nil {
				t.Fatal("bad chunk accepted")
			}
			if st := f.Status(); st.LastError != tc.code {
				t.Fatalf("last_error %q, want %q", st.LastError, tc.code)
			}
			for n, b := range mirrorSegments(t, mirror) {
				if len(b) != 0 {
					t.Fatalf("bad chunk wrote %d bytes to %s", len(b), n)
				}
			}
		})
	}
}

// The mirror lock keeps a second follower (or an adopter) out while one
// runs, and Close releases it.
func TestJournalMirrorLock(t *testing.T) {
	p := newMirrorPrimary(t, 4096)
	p.effect(journal.EffectSettle)
	mirror := filepath.Join(t.TempDir(), replica.JournalMirrorDirName)
	f := p.follower(mirror)
	converge(t, f)
	g := p.follower(mirror)
	if _, err := g.Pass(context.Background()); !errors.Is(err, instance.ErrHeld) {
		t.Fatalf("second follower: %v, want ErrHeld", err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Pass(context.Background()); !errors.Is(err, replica.ErrJournalFollowerClosed) {
		t.Fatalf("pass after Close: %v", err)
	}
	lock, err := instance.TryLock(mirror)
	if err != nil {
		t.Fatalf("lock after Close: %v", err)
	}
	_ = lock.Unlock()
}

// A promote pauses the mirror, pulls what the primary served since the
// last pass, and stops it for good: after the halt the primary appends
// more and the mirror does not change; the lock is free for an adopter.
func TestJournalMirrorPromoteFinalPullThenHalt(t *testing.T) {
	for _, running := range []bool{false, true} {
		t.Run(fmt.Sprintf("loop_running=%v", running), func(t *testing.T) {
			h := newPromoteHarness(t)
			if !running {
				if _, err := h.ctrl.journal.f.Pass(context.Background()); err != nil {
					t.Fatal(err)
				}
			} else {
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				go h.ctrl.runJournalMirror(ctx)
				h.waitMirror(t, h.p.keys[len(h.p.keys)-1])
			}
			last := h.p.effect(journal.EffectRoutedClose)
			h.promote(t)
			if !h.ctrl.halted.Load() {
				t.Fatal("not halted after promote")
			}
			if !mirrorHas(t, h.mirror, last) {
				t.Fatal("promote's final pull did not copy the last served record")
			}
			if running {
				select {
				case <-h.ctrl.journal.done:
				case <-time.After(5 * time.Second):
					t.Fatal("journal loop still running after the halt")
				}
			}
			before := mirrorSegments(t, h.mirror)
			for i := 0; i < 5; i++ {
				h.p.effect(journal.EffectSettle)
			}
			time.Sleep(2500 * time.Millisecond)
			after := mirrorSegments(t, h.mirror)
			if len(after) != len(before) {
				t.Fatalf("mirror segments changed after the halt: %v -> %v", sortedKeys(before), sortedKeys(after))
			}
			for n, b := range before {
				if !bytes.Equal(after[n], b) {
					t.Fatalf("mirror segment %s written after the halt", n)
				}
			}
			if _, err := h.ctrl.journal.f.Pass(context.Background()); !errors.Is(err, replica.ErrJournalFollowerClosed) {
				t.Fatalf("pass after halt: %v", err)
			}
			lock, err := instance.TryLock(h.mirror)
			if err != nil {
				t.Fatalf("mirror lock still held after the halt: %v", err)
			}
			_ = lock.Unlock()
			st := h.status(t)
			if jr, _ := st["journal_replica"].(map[string]any); jr == nil || jr["enabled"] != false {
				t.Fatalf("journal_replica after halt: %v", st["journal_replica"])
			}
		})
	}
}

// A dry run and a failed pause leave the mirror following.
func TestJournalMirrorDryRunKeepsFollowing(t *testing.T) {
	h := newPromoteHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.ctrl.runJournalMirror(ctx)
	h.waitMirror(t, h.p.keys[len(h.p.keys)-1])
	req := httptest.NewRequest(http.MethodPost, "/admin/replication/promote", bytes.NewBufferString(`{"dry_run":true,"sync_final":true}`))
	req.Header.Set("Authorization", "Bearer op-token")
	rr := httptest.NewRecorder()
	h.ctrl.handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("dry run %d %s", rr.Code, rr.Body.String())
	}
	k := h.p.effect(journal.EffectSettle)
	h.waitMirror(t, k)
}

type promoteHarness struct {
	p      *mirrorPrimary
	ctrl   *standbyController
	mirror string
}

// newPromoteHarness: a fenced primary whose peer listener serves its main
// database and its journal, and a standby controller with the mirror on.
func newPromoteHarness(t *testing.T) *promoteHarness {
	t.Helper()
	dir := t.TempDir()
	primaryDB := filepath.Join(dir, "primary", "gateway.db")
	standbyDB := filepath.Join(dir, "standby", "gateway.db")
	for _, d := range []string{primaryDB, standbyDB} {
		if err := os.MkdirAll(filepath.Dir(d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	store, err := sqlite.Open(context.Background(), primaryDB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	src, err := startSource("gateway", primaryDB)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Close() })
	src.SetFenced(true)

	p := newMirrorPrimary(t, 4096)
	p.gen.Store(src.Identity().String())
	p.setWrap(func(h http.Handler) http.Handler {
		return replica.Handler(map[string]*replica.Source{"gateway": src}, replica.HandlerOptions{
			Configured: []string{"gateway"},
			Journal:    journalReplicationSource{j: p.journal()},
			StatusFunc: func() replica.PeerStatus {
				return replica.PeerStatus{Fenced: true, Generations: map[string]string{"gateway": src.Identity().String()}}
			},
		})
	})
	for i := 0; i < 5; i++ {
		p.effect(journal.EffectSettle)
	}
	seed := bytes.Repeat([]byte{0x33}, replica.SeedBytes)
	opts := replicationOptions{Role: roleStandby, PeerURL: p.srv.URL, Seed: seed, Interval: 30 * time.Second, JournalReplication: true}
	dbs := map[string]string{"gateway": standbyDB}
	status := newStandbyStatus([]string{"gateway"}, false, "test")
	ctrl := newStandbyController(opts, dbs, "op-token", status)
	ctrl.journal = newStandbyJournal(opts, standbyDB, p.client)
	status.journal = ctrl.journal.f
	t.Cleanup(func() { _ = ctrl.journal.f.Close() })
	return &promoteHarness{p: p, ctrl: ctrl, mirror: replica.JournalMirrorDir(standbyDB)}
}

func (h *promoteHarness) promote(t *testing.T) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/admin/replication/promote", bytes.NewBufferString(`{"dry_run":false,"sync_final":true}`))
	req.Header.Set("Authorization", "Bearer op-token")
	rr := httptest.NewRecorder()
	h.ctrl.handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("promote %d %s", rr.Code, rr.Body.String())
	}
}

func (h *promoteHarness) status(t *testing.T) map[string]any {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/admin/replication/status", nil)
	req.Header.Set("Authorization", "Bearer op-token")
	rr := httptest.NewRecorder()
	h.ctrl.handler().ServeHTTP(rr, req)
	var out map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func (h *promoteHarness) waitMirror(t *testing.T, k journal.Key) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !mirrorHas(t, h.mirror, k) {
		if time.Now().After(deadline) {
			t.Fatalf("mirror never received %s: %+v", k.RequestID, h.ctrl.journal.f.Status())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func mirrorHas(t *testing.T, dir string, k journal.Key) bool {
	t.Helper()
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		return false
	}
	for _, b := range mirrorSegments(t, dir) {
		if bytes.Contains(b, []byte(`"request_id":"`+k.RequestID+`"`)) {
			return true
		}
	}
	return false
}

// rollStandbyCheck extracts check_standby_status's Python from
// scripts/ops/gateway-roll.sh.
func rollStandbyCheck(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "scripts", "ops", "gateway-roll.sh"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?s)check_standby_status\(\) \{.*?<<'PY'\n(.*?)\nPY\n`).FindSubmatch(raw)
	if m == nil {
		t.Fatal("check_standby_status python not found in gateway-roll.sh")
	}
	return string(m[1])
}

// T-8: the real standby loop with the journal mirror on, against a primary
// without journal routes and one with them: the database copy is verified
// exactly as before, journal_replica reports supported false/true, and
// gateway-roll.sh's check_standby_status passes on the status JSON.
func TestJournalMirrorStandbyStatusKeepsRollCheck(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	script := rollStandbyCheck(t)
	for _, withJournal := range []bool{false, true} {
		t.Run(fmt.Sprintf("primary_journal=%v", withJournal), func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			primaryDB := filepath.Join(dir, "primary", "gateway.db")
			standbyDB := filepath.Join(dir, "standby", "gateway.db")
			for _, d := range []string{primaryDB, standbyDB} {
				if err := os.MkdirAll(filepath.Dir(d), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			store, err := sqlite.Open(ctx, primaryDB)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			addr := freePort(t)
			primary, err := resolveReplicationOptions(envOf(map[string]string{envReplicationRole: "primary", envPeerKeySeed: testSeed, envPeerListen: addr, envJournalReplication: "on"}))
			if err != nil {
				t.Fatal(err)
			}
			sources := testSources(t, primaryDB)
			var jsrc replica.JournalSource
			if withJournal {
				j, err := journal.Open(journal.Options{Dir: filepath.Join(dir, "primary", "settlement-journal"), Fsync: true})
				if err != nil {
					t.Fatal(err)
				}
				defer j.Close()
				if err := j.WriteEffect(journal.Record{AccountID: "a", RequestID: "r1", WindowDate: "2027-01-01", TotalTokens: 1, MaxTotalTokens: 1}); err != nil {
					t.Fatal(err)
				}
				jsrc = peerJournalSource(primary, j)
			}
			statusFn := func() replica.PeerStatus {
				gens := map[string]string{}
				for name, s := range sources {
					gens[name] = s.Identity().String()
				}
				return replica.PeerStatus{Role: replica.PeerRolePrimary, Generations: gens}
			}
			srv, err := startPeerServerWithStatus(primary, sources, statusFn, nil, nil, jsrc)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = srv.Close() }()

			listen := freePort(t)
			standby, err := resolveReplicationOptions(envOf(map[string]string{
				envReplicationRole: "standby", envPeerKeySeed: testSeed, envPeerURL: "https://" + addr,
				envReplicationInterval: "5", envStandbyListen: listen, envJournalReplication: "on",
			}))
			if err != nil {
				t.Fatal(err)
			}
			runCtx, cancel := context.WithCancel(ctx)
			done := make(chan int, 1)
			go func() {
				done <- runStandbyWithControlKeys(runCtx, standby, map[string]string{"gateway": standbyDB}, standbyControlKeys{Read: "read-token"})
			}()
			var body []byte
			var st map[string]any
			deadline := time.Now().Add(30 * time.Second)
			for {
				req, _ := http.NewRequest(http.MethodGet, "http://"+listen+"/admin/replication/status", nil)
				req.Header.Set("Authorization", "Bearer read-token")
				if resp, err := http.DefaultClient.Do(req); err == nil {
					body = readAll(resp)
					st = nil
					_ = json.Unmarshal(body, &st)
				}
				dbs, _ := st["databases"].(map[string]any)
				gw, _ := dbs["gateway"].(map[string]any)
				jr, _ := st["journal_replica"].(map[string]any)
				ready := gw != nil && gw["verified"] == true && jr != nil && jr["enabled"] == true
				if ready && withJournal {
					ready = jr["supported"] == true && jr["segments"] == float64(1) && jr["unsealed"] == float64(1)
				}
				if ready && !withJournal {
					ready = jr["last_error"] == "unsupported"
				}
				if ready {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("standby status never ready: %s", body)
				}
				time.Sleep(200 * time.Millisecond)
			}
			jr := st["journal_replica"].(map[string]any)
			if jr["supported"] != withJournal {
				t.Fatalf("journal_replica.supported = %v, want %v", jr["supported"], withJournal)
			}
			for _, k := range []string{"enabled", "supported", "source_database", "segments", "lag_bytes", "lag_seconds", "verified", "unsealed", "last_error"} {
				if _, ok := jr[k]; !ok {
					t.Fatalf("journal_replica lacks %s: %v", k, jr)
				}
			}
			if dbs := st["databases"].(map[string]any); len(dbs) != 1 {
				t.Fatalf("databases map gained entries: %v", dbs)
			}
			statusFile := filepath.Join(t.TempDir(), "standby-status.json")
			if err := os.WriteFile(statusFile, body, 0o600); err != nil {
				t.Fatal(err)
			}
			for _, mode := range []string{"true", "parity", "false"} {
				out, err := exec.Command(py, "-B", "-c", script, statusFile, mode).CombinedOutput()
				if err != nil {
					t.Fatalf("check_standby_status mode %s failed: %v\n%s\n%s", mode, err, out, body)
				}
			}
			// Sanity: the same check refuses an unverified copy, so the
			// pass above is not vacuous.
			var bad map[string]any
			_ = json.Unmarshal(body, &bad)
			bad["databases"].(map[string]any)["gateway"].(map[string]any)["verified"] = false
			badRaw, _ := json.Marshal(bad)
			_ = os.WriteFile(statusFile, badRaw, 0o600)
			if out, err := exec.Command(py, "-B", "-c", script, statusFile, "true").CombinedOutput(); err == nil {
				t.Fatalf("check_standby_status accepted an unverified copy: %s", out)
			}
			cancel()
			if code := <-done; code != 0 {
				t.Fatalf("runStandby exit %d", code)
			}
			// The loop released the mirror lock before returning.
			lock, err := instance.TryLock(replica.JournalMirrorDir(standbyDB))
			if err != nil {
				t.Fatalf("mirror lock after runStandby: %v", err)
			}
			_ = lock.Unlock()
		})
	}
}

func readAll(resp *http.Response) []byte {
	defer resp.Body.Close()
	var b bytes.Buffer
	_, _ = b.ReadFrom(resp.Body)
	return b.Bytes()
}

// The mirror holds more of a segment than the primary serves (the copies
// differ): the segment is fetched again from 0 and the mirror equals the
// primary.
func TestJournalMirrorLongerThanPrimaryIsFetchedAgain(t *testing.T) {
	p := newMirrorPrimary(t, 1<<20)
	mirror := filepath.Join(t.TempDir(), replica.JournalMirrorDirName)
	for i := 0; i < 6; i++ {
		p.effect(journal.EffectSettle)
	}
	f := p.follower(mirror)
	converge(t, f)
	_ = f.Close()
	for name, b := range mirrorSegments(t, mirror) {
		// Records the primary never served, appended to the copy.
		extra := bytes.Replace(b, []byte(`"request_id":"req-`), []byte(`"request_id":"ghost-`), -1)
		if err := os.WriteFile(filepath.Join(mirror, name), append(b, extra...), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f = p.follower(mirror)
	defer func() { _ = f.Close() }()
	converge(t, f)
	assertMirrorEqual(t, p, mirror)
	// Fetched again because the listing is shorter, before any prefix check.
	if st := f.Status(); st.VerifyFailures != 0 {
		t.Fatalf("repaired by the prefix check, not the listing: %+v", st)
	}
}

// A mirror byte that differs from the primary's is found by the prefix
// check and the segment is fetched again; last_error says so until then.
func TestJournalMirrorVerifyMismatchFetchesAgain(t *testing.T) {
	p := newMirrorPrimary(t, 1<<20)
	mirror := filepath.Join(t.TempDir(), replica.JournalMirrorDirName)
	for i := 0; i < 6; i++ {
		p.effect(journal.EffectSettle)
	}
	f := p.follower(mirror)
	defer func() { _ = f.Close() }()
	f.VerifyInterval = time.Hour // the first round runs at the first pass
	converge(t, f)
	if st := f.Status(); !st.Verified || st.VerifyFailures != 0 {
		t.Fatalf("status %+v", st)
	}
	// Flip a byte inside a record: same size, different bytes.
	for name, b := range mirrorSegments(t, mirror) {
		i := bytes.Index(b, []byte(`"req-00003"`)) + 5
		b[i] = 'X'
		if err := os.WriteFile(filepath.Join(mirror, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.VerifyInterval = time.Nanosecond
	p.effect(journal.EffectSettle)
	converge(t, f)
	st := f.Status()
	if st.VerifyFailures != 1 {
		t.Fatalf("verify failures %d, want 1: %+v", st.VerifyFailures, st)
	}
	converge(t, f)
	if st := f.Status(); !st.Verified || st.LastError != "" {
		t.Fatalf("status after the fetch %+v", st)
	}
	assertMirrorEqual(t, p, mirror)
}

// A promote that times out pausing the database passes leaves the journal
// mirror following.
func TestJournalMirrorFailedPauseKeepsFollowing(t *testing.T) {
	h := newPromoteHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.ctrl.runJournalMirror(ctx)
	h.waitMirror(t, h.p.keys[len(h.p.keys)-1])
	// A database pass that does not stop: hold its semaphore.
	if err := h.ctrl.acquirePass(context.Background()); err != nil {
		t.Fatal(err)
	}
	reqCtx, reqCancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer reqCancel()
	req := httptest.NewRequest(http.MethodPost, "/admin/replication/promote", bytes.NewBufferString(`{"dry_run":false,"sync_final":true}`)).WithContext(reqCtx)
	req.Header.Set("Authorization", "Bearer op-token")
	rr := httptest.NewRecorder()
	h.ctrl.handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "follower_pause_timeout") {
		t.Fatalf("promote %d %s, want follower_pause_timeout", rr.Code, rr.Body.String())
	}
	h.ctrl.releasePass()
	k := h.p.effect(journal.EffectSettle)
	h.waitMirror(t, k)
}

func TestJournalMirrorDelay(t *testing.T) {
	start := time.Unix(100, 0)
	var backoff time.Duration
	for _, tc := range []struct {
		err  error
		now  time.Time
		want time.Duration
	}{
		{nil, start.Add(300 * time.Millisecond), 700 * time.Millisecond},
		{nil, start.Add(2 * time.Second), 0},
		{replica.ErrJournalUnsupported, start, 60 * time.Second},
		{fmt.Errorf("x: %w", replica.ErrJournalMirrorFull), start, 30 * time.Second},
		{errors.New("a"), start, time.Second},
		{errors.New("b"), start, 2 * time.Second},
		{errors.New("c"), start, 4 * time.Second},
		{errors.New("d"), start, 8 * time.Second},
		{errors.New("e"), start, 16 * time.Second},
		{errors.New("f"), start, 30 * time.Second},
		{errors.New("g"), start, 30 * time.Second},
		{nil, start, time.Second},
		{errors.New("h"), start, time.Second},
	} {
		if got := journalMirrorDelay(tc.err, start, tc.now, &backoff); got != tc.want {
			t.Fatalf("delay(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

// A mirror holding a file the follower never writes (say a later binary's
// state after a rollback) is archived whole, never resumed.
func TestJournalMirrorForeignFilesAreArchived(t *testing.T) {
	p := newMirrorPrimary(t, 4096)
	parent := t.TempDir()
	mirror := filepath.Join(parent, replica.JournalMirrorDirName)
	p.effect(journal.EffectSettle)
	f := p.follower(mirror)
	converge(t, f)
	_ = f.Close()
	if err := os.WriteFile(filepath.Join(mirror, "later-binary.state"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A torn tail in it is left as is (archived, never cut), and a hidden
	// file is neither a segment nor foreign.
	for name, b := range mirrorSegments(t, mirror) {
		if err := os.WriteFile(filepath.Join(mirror, name), append(b, `{"v":1,"ki`...), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(mirror, ".DS_Store"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	held := mirrorSegments(t, mirror)
	f = p.follower(mirror)
	defer func() { _ = f.Close() }()
	converge(t, f)
	archives, _ := filepath.Glob(mirror + ".*")
	if len(archives) != 1 {
		t.Fatalf("archives %v, want one", archives)
	}
	if _, err := os.Stat(filepath.Join(archives[0], "later-binary.state")); err != nil {
		t.Fatalf("marker not archived: %v", err)
	}
	for name, b := range held {
		if got, err := os.ReadFile(filepath.Join(archives[0], name)); err != nil || !bytes.Equal(got, b) {
			t.Fatalf("archive lost %s", name)
		}
	}
	assertMirrorEqual(t, p, mirror)
}

// A mirror carrying an adoption marker (this gateway's time as primary) is
// never archived: it is held aside, a pending adoption becomes a blocked
// one, the new mirror follows the primary, and the status says so. A second
// marked mirror while one is held stops the follower; nothing is moved.
func TestJournalMirrorAdoptionMarkerIsHeldNotArchived(t *testing.T) {
	p := newMirrorPrimary(t, 4096)
	parent := t.TempDir()
	mirror := filepath.Join(parent, replica.JournalMirrorDirName)
	p.effect(journal.EffectSettle)
	f := p.follower(mirror)
	converge(t, f)
	_ = f.Close()
	if err := os.WriteFile(filepath.Join(mirror, replica.JournalAdoptPendingFile), []byte(`{"v":1,"source_database":"x"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	kept := mirrorSegments(t, mirror)
	f = p.follower(mirror)
	converge(t, f)
	held := replica.JournalMirrorHeldDir(mirror)
	if n, _ := replica.CountJournalArchives(mirror); n != 0 {
		t.Fatalf("%d archives, want the marked mirror held, not archived", n)
	}
	if _, err := os.Stat(filepath.Join(held, replica.JournalAdoptBlockedFile)); err != nil {
		t.Fatalf("held mirror has no blocked marker: %v", err)
	}
	if _, err := os.Stat(filepath.Join(held, replica.JournalAdoptPendingFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("held mirror still pending: it would be adopted without an operator")
	}
	for name, b := range kept {
		if got, err := os.ReadFile(filepath.Join(held, name)); err != nil || !bytes.Equal(got, b) {
			t.Fatalf("held mirror lost %s", name)
		}
	}
	if st := f.Status(); !st.Held || journalReplicaStatus(f, time.Now()).Held != true {
		t.Fatalf("status does not show the held mirror: %+v", st)
	}
	assertMirrorEqual(t, p, mirror)
	_ = f.Close()
	// A restarted follower still reports the held mirror.
	f = p.follower(mirror)
	converge(t, f)
	if !f.Status().Held {
		t.Fatal("restarted follower does not show the held mirror")
	}
	_ = f.Close()

	// A second pending mirror: the held slot is taken. It is still blocked
	// at once, and a planned promote does not mark it.
	if err := os.WriteFile(filepath.Join(mirror, replica.JournalAdoptPendingFile), []byte(`{"v":1}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	second := mirrorSegments(t, mirror)
	f = p.follower(mirror)
	defer func() { _ = f.Close() }()
	if _, err := f.Pass(context.Background()); err == nil {
		t.Fatal("a second marked mirror was replaced while one is held")
	}
	if f.Status().LastError != "adoption_held" {
		t.Fatalf("last error %q, want adoption_held", f.Status().LastError)
	}
	if _, err := os.Stat(filepath.Join(mirror, replica.JournalAdoptBlockedFile)); err != nil {
		t.Fatal("second marked mirror was not blocked")
	}
	if _, err := os.Stat(filepath.Join(mirror, replica.JournalAdoptPendingFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("second marked mirror still pending while the slot is taken")
	}
	if err := f.MarkPlannedPromote(); err != nil {
		t.Fatal(err)
	}
	if src, _, _ := replica.ReadJournalMirrorSource(mirror); src.Closed == replica.JournalClosedPlannedPromote {
		t.Fatal("a planned-promote mark was put on a mirror awaiting adoption")
	}
	delete(second, replica.JournalAdoptPendingFile)
	for name, b := range second {
		if got, err := os.ReadFile(filepath.Join(mirror, name)); err != nil || !bytes.Equal(got, b) {
			t.Fatalf("second marked mirror changed %s", name)
		}
	}
	if n, _ := replica.CountJournalArchives(mirror); n != 0 {
		t.Fatalf("%d archives after the refused hold", n)
	}
}

// Archiving is rate limited and bounded: past either the follower writes
// nothing and says why; no archive is ever deleted.
func TestJournalMirrorArchivesAreBounded(t *testing.T) {
	p := newMirrorPrimary(t, 4096)
	parent := t.TempDir()
	mirror := filepath.Join(parent, replica.JournalMirrorDirName)
	p.effect(journal.EffectSettle)
	f := p.follower(mirror)
	defer func() { _ = f.Close() }()
	f.RotateEvery = time.Hour
	converge(t, f)
	ids := []string{"bbbbbbbbbbbb", "cccccccccccc"}
	p.gen.Store(ids[0] + "/1")
	converge(t, f) // first archive
	p.gen.Store(ids[1] + "/1")
	for i := 0; i < 2; i++ {
		if _, err := f.Pass(context.Background()); err == nil {
			t.Fatal("second archive within RotateEvery")
		}
	}
	if st := f.Status(); st.LastError != "rotate_wait" {
		t.Fatalf("last_error %q", st.LastError)
	}
	if src, _, _ := replica.ReadJournalMirrorSource(mirror); src.DatabaseID != ids[0] {
		t.Fatalf("mirror switched source while archiving was refused: %+v", src)
	}
	// The archive count limit.
	f.RotateEvery = time.Nanosecond
	for i := 0; i < replica.JournalMaxArchives+2; i++ {
		p.gen.Store(fmt.Sprintf("%012x/1", 0xd00+i))
		_, _ = f.Pass(context.Background())
	}
	archives, _ := filepath.Glob(mirror + ".*")
	if len(archives) != replica.JournalMaxArchives {
		t.Fatalf("archives %d, want %d", len(archives), replica.JournalMaxArchives)
	}
	st := f.Status()
	if st.LastError != "archive_limit" {
		t.Fatalf("last_error %q", st.LastError)
	}
	if p := journalReplicaStatus(f, time.Now()); p.Archives != replica.JournalMaxArchives {
		t.Fatalf("journal_replica.archives %d, want %d", p.Archives, replica.JournalMaxArchives)
	}
	var b strings.Builder
	journalReplicaMetrics(&b, f, time.Now())
	if !strings.Contains(b.String(), fmt.Sprintf("gateway_settlement_journal_replica_archives %d\n", replica.JournalMaxArchives)) {
		t.Fatalf("metrics:\n%s", b.String())
	}
}

// A newer generation whose listing shares no segment with a mirror that
// has nothing unsealed does not archive it: the old segments go at the end
// of the pass, as after a prune.
func TestJournalMirrorSettledMirrorIsNotArchivedOnRoleFlip(t *testing.T) {
	p := newMirrorPrimary(t, 4096)
	parent := t.TempDir()
	mirror := filepath.Join(parent, replica.JournalMirrorDirName)
	p.seal(p.effect(journal.EffectSettle))
	p.seal(p.effect(journal.EffectSettle))
	p.effect(journal.EffectSettle) // make the seals durable
	f := p.follower(mirror)
	converge(t, f)
	_ = f.Close()
	other := newMirrorPrimary(t, 4096)
	other.gen.Store("aaaaaaaaaaaa/7")
	other.effect(journal.EffectRoutedDispatch)
	f = other.follower(mirror)
	defer func() { _ = f.Close() }()
	converge(t, f)
	// The last effect of p is unsealed: the mirror is archived.
	if a, _ := filepath.Glob(mirror + ".*"); len(a) != 1 {
		t.Fatalf("archives %v, want one (an unsealed effect)", a)
	}
	assertMirrorEqual(t, other, mirror)
	// Now the mirror (other's journal) has one unsealed effect too; seal it
	// and flip again to a third journal: no archive.
	k := other.keys[0]
	other.seal(k)
	other.effect(journal.EffectSettle)
	other.seal(other.keys[1])
	other.effect(journal.EffectSettle)
	other.seal(other.keys[2])
	other.restart() // Close fsyncs the last seal
	converge(t, f)
	third := newMirrorPrimary(t, 4096)
	third.gen.Store("aaaaaaaaaaaa/9")
	third.effect(journal.EffectMediaAdmit)
	_ = f.Close()
	if n := len(unsealedKeys(t, mirror)); n != 0 {
		t.Fatalf("setup: mirror still shows %d unsealed", n)
	}
	f = third.follower(mirror)
	converge(t, f)
	if a, _ := filepath.Glob(mirror + ".*"); len(a) != 1 {
		t.Fatalf("a settled mirror was archived: %v", a)
	}
	assertMirrorEqual(t, third, mirror)
}

// Segments the listing no longer has do not count toward the cap: a
// mirror whose stale segments plus the listing pass the cap still catches
// up, then deletes them.
func TestJournalMirrorCapIgnoresSegmentsToDelete(t *testing.T) {
	p := newMirrorPrimary(t, 1500)
	mirror := filepath.Join(t.TempDir(), replica.JournalMirrorDirName)
	var keys []journal.Key
	for i := 0; i < 12; i++ {
		keys = append(keys, p.effect(journal.EffectSettle))
	}
	f := p.follower(mirror)
	defer func() { _ = f.Close() }()
	converge(t, f)
	var held int
	for _, b := range mirrorSegments(t, mirror) {
		held += len(b)
	}
	for _, k := range keys {
		p.seal(k)
	}
	p.effect(journal.EffectSettle)
	converge(t, f) // the mirror has the seals before the primary prunes
	p.prune()
	p.effect(journal.EffectSettle) // copied while the stale segments are still there
	served := p.served()
	var listed int
	for _, b := range served {
		listed += len(b)
	}
	f.Cap = int64(listed) + 10
	if int64(held+listed) <= f.Cap {
		t.Fatalf("setup: stale %d + listed %d fit the cap %d", held, listed, f.Cap)
	}
	converge(t, f)
	assertMirrorEqual(t, p, mirror)
}

// deadlineRecorder lets the handler's stall writer set write deadlines.
type deadlineRecorder struct{ *httptest.ResponseRecorder }

func (deadlineRecorder) SetWriteDeadline(time.Time) error { return nil }

// A primary whose journal lost records (replaced or emptied, same or new
// identity) never empties the mirror: with the production identity cadence
// the mirror holding unsealed effects is archived whole.
func TestJournalMirrorPrimaryLosingItsJournalArchives(t *testing.T) {
	for _, newID := range []bool{false, true} {
		t.Run(fmt.Sprintf("new_id=%v", newID), func(t *testing.T) {
			p := newMirrorPrimary(t, 4096)
			mirror := filepath.Join(t.TempDir(), replica.JournalMirrorDirName)
			for i := 0; i < 5; i++ {
				p.effect(journal.EffectSettle)
			}
			f := p.follower(mirror)
			f.ManifestInterval = 0 // production: every 30 s
			defer func() { _ = f.Close() }()
			converge(t, f)
			held := mirrorSegments(t, mirror)
			if n := len(unsealedKeys(t, mirror)); n != 5 {
				t.Fatalf("setup: %d unsealed", n)
			}
			// The journal directory is replaced by an empty one.
			if err := p.journal().Close(); err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(p.dir); err != nil {
				t.Fatal(err)
			}
			p.open()
			if newID {
				p.gen.Store("eeeeeeeeeeee/1")
			}
			p.effect(journal.EffectRoutedDispatch) // it goes on serving
			for i := 0; i < 3; i++ {
				_, _ = f.Pass(context.Background())
			}
			// Held until the primary serves more.
			if a, _ := filepath.Glob(mirror + ".*"); len(a) != 0 && !newID {
				t.Fatalf("archived before the primary served more: %v", a)
			}
			p.effect(journal.EffectRoutedDispatch)
			for i := 0; i < 3; i++ {
				_, _ = f.Pass(context.Background())
			}
			archives, _ := filepath.Glob(mirror + ".*")
			if len(archives) != 1 {
				t.Fatalf("archives %v, want one", archives)
			}
			for name, b := range held {
				if got, err := os.ReadFile(filepath.Join(archives[0], name)); err != nil || !bytes.Equal(got, b) {
					t.Fatalf("unsealed segment %s lost", name)
				}
			}
			if n := len(unsealedKeys(t, archives[0])); n < 5 {
				t.Fatalf("archive shows %d unsealed, want the 5 lost ones at least", n)
			}
		})
	}
}

// After a promote with a final sync the mirror is marked: when the gateway
// is a standby again, a newer generation that shares no segment with it
// does not archive it although its last effects show unsealed (seals the
// primary never fsynced). The old segments go and the mark is cleared.
func TestJournalMirrorPlannedPromoteMarkAvoidsArchive(t *testing.T) {
	h := newPromoteHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.ctrl.runJournalMirror(ctx)
	h.waitMirror(t, h.p.effect(journal.EffectSettle)) // unsealed in the mirror
	h.promote(t)
	src, ok, err := replica.ReadJournalMirrorSource(h.mirror)
	if err != nil || !ok || src.Closed != replica.JournalClosedPlannedPromote {
		t.Fatalf("source after promote %+v ok=%v err=%v", src, ok, err)
	}
	if n := len(unsealedKeys(t, h.mirror)); n == 0 {
		t.Fatal("setup: the mirror shows nothing unsealed")
	}
	// Days later the other gateway, restarted, is the primary again; the
	// segments the mirror holds are long pruned.
	next := newMirrorPrimary(t, 4096)
	gen := strings.SplitN(h.p.gen.Load().(string), "/", 2)
	next.gen.Store(gen[0] + "/99")
	next.effect(journal.EffectRoutedDispatch)
	f := next.follower(h.mirror)
	defer func() { _ = f.Close() }()
	converge(t, f)
	if a, _ := filepath.Glob(h.mirror + ".*"); len(a) != 0 {
		t.Fatalf("a planned-promote mirror was archived: %v", a)
	}
	assertMirrorEqual(t, next, h.mirror)
	if src, _, _ := replica.ReadJournalMirrorSource(h.mirror); src.Closed != "" || src.LastGeneration != 99 {
		t.Fatalf("source after the old segments went %+v", src)
	}
	// Without the mark the same flip archives (the control).
	h2 := newPromoteHarness(t)
	go h2.ctrl.runJournalMirror(ctx)
	h2.waitMirror(t, h2.p.effect(journal.EffectSettle))
	h2.promote(t)
	src2, _, _ := replica.ReadJournalMirrorSource(h2.mirror)
	src2.Closed = ""
	b, _ := json.Marshal(src2)
	if err := os.WriteFile(filepath.Join(h2.mirror, replica.JournalMirrorSourceFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
	next2 := newMirrorPrimary(t, 4096)
	gen2 := strings.SplitN(h2.p.gen.Load().(string), "/", 2)
	next2.gen.Store(gen2[0] + "/99")
	next2.effect(journal.EffectRoutedDispatch)
	f2 := next2.follower(h2.mirror)
	defer func() { _ = f2.Close() }()
	converge(t, f2)
	if a, _ := filepath.Glob(h2.mirror + ".*"); len(a) != 1 {
		t.Fatalf("control: archives %v, want one", a)
	}
}

// When a pass-end deletion must archive and archiving is refused, the
// mirror stops growing at the cap: the segments waiting for deletion count.
func TestJournalMirrorRefusedArchiveStaysUnderCap(t *testing.T) {
	p := newMirrorPrimary(t, 1500)
	parent := t.TempDir()
	mirror := filepath.Join(parent, replica.JournalMirrorDirName)
	for i := 0; i < 5; i++ {
		p.effect(journal.EffectSettle)
	}
	f := p.follower(mirror)
	f.Cap = 20000
	defer func() { _ = f.Close() }()
	converge(t, f)
	for i := 0; i < replica.JournalMaxArchives; i++ {
		if err := os.Mkdir(filepath.Join(parent, fmt.Sprintf("%s.%d", replica.JournalMirrorDirName, 100+i)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// An operator copy is not an archive.
	if err := os.Mkdir(mirror+".bak", 0o700); err != nil {
		t.Fatal(err)
	}
	// The primary's journal is emptied (same identity), then churns.
	if err := p.journal().Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(p.dir); err != nil {
		t.Fatal(err)
	}
	p.open()
	for round := 0; round < 40; round++ {
		if round == 20 {
			// A restart keeps the follower blocked.
			_ = f.Close()
			if src, _, _ := replica.ReadJournalMirrorSource(mirror); !src.DeleteBlocked {
				t.Fatalf("blocked state not kept: %+v", src)
			}
			cp := p.follower(mirror)
			cp.Cap = f.Cap
			f = cp
		}
		var ks []journal.Key
		for i := 0; i < 4; i++ {
			ks = append(ks, p.effect(journal.EffectSettle))
		}
		for _, k := range ks {
			p.seal(k)
		}
		p.effect(journal.EffectSettle)
		p.prune()
		_, _ = f.Pass(context.Background())
		var total int
		for _, b := range mirrorSegmentsIfAny(t, mirror) {
			total += len(b)
		}
		if int64(total) > f.Cap {
			t.Fatalf("round %d: mirror %d bytes past the cap %d (%+v)", round, total, f.Cap, f.Status())
		}
	}
	if st := f.Status(); st.PullErrors["archive_limit"] == 0 {
		t.Fatalf("archiving was never refused: %+v", st)
	}
	if n := len(unsealedKeys(t, mirror)); n < 5 {
		t.Fatalf("the unsealed effects were lost: %d", n)
	}
	held := mirrorSegments(t, mirror)
	// An operator removes old archives: the next pass archives the mirror
	// with its unsealed effects and follows again.
	for i := 0; i < replica.JournalMaxArchives; i++ {
		if err := os.Remove(filepath.Join(parent, fmt.Sprintf("%s.%d", replica.JournalMirrorDirName, 100+i))); err != nil {
			t.Fatal(err)
		}
	}
	_, _ = f.Pass(context.Background())
	archives, _ := filepath.Glob(mirror + ".[0-9]*")
	if len(archives) != 1 {
		t.Fatalf("archives %v, want one", archives)
	}
	for name, b := range held {
		if got, err := os.ReadFile(filepath.Join(archives[0], name)); err != nil || !bytes.Equal(got, b) {
			t.Fatalf("archive lost %s", name)
		}
	}
	if src, _, _ := replica.ReadJournalMirrorSource(mirror); src.DeleteBlocked || src.DatabaseID != "aaaaaaaaaaaa" {
		t.Fatalf("source after the archive: %+v", src)
	}
}

// A prefix mismatch whose segment the primary then prunes does not leave
// verify_mismatch behind.
func TestJournalMirrorMismatchClearsWhenSegmentGoes(t *testing.T) {
	p := newMirrorPrimary(t, 1500)
	mirror := filepath.Join(t.TempDir(), replica.JournalMirrorDirName)
	var ks []journal.Key
	for i := 0; i < 8; i++ {
		ks = append(ks, p.effect(journal.EffectSettle))
	}
	f := p.follower(mirror)
	converge(t, f)
	_ = f.Close()
	names := sortedKeys(mirrorSegments(t, mirror))
	first := names[0]
	b, _ := os.ReadFile(filepath.Join(mirror, first))
	i := bytes.Index(b, []byte(`"window_date":"2027-01-01"`)) + len(`"window_date":"2027-0`)
	b[i] = '9' // outside the record key
	if err := os.WriteFile(filepath.Join(mirror, first), b, 0o600); err != nil {
		t.Fatal(err)
	}
	// Fetching it again fails.
	p.setWrap(func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, first) && r.URL.Query().Get("from") == "0" && r.URL.Query().Get("verify_to") == "" {
				http.Error(w, "busy", http.StatusServiceUnavailable)
				return
			}
			h.ServeHTTP(w, r)
		})
	})
	f = p.follower(mirror) // a fresh follower checks every prefix
	defer func() { _ = f.Close() }()
	_, _ = f.Pass(context.Background())
	if st := f.Status(); st.LastError != "verify_mismatch" {
		t.Fatalf("after the mismatch %+v", st)
	}
	p.setWrap(nil)
	for _, k := range ks {
		p.seal(k)
	}
	p.effect(journal.EffectSettle)
	f.VerifyInterval = time.Hour // keep the mismatch until the prune
	converge(t, f)
	if st := f.Status(); st.LastError != "verify_mismatch" {
		t.Fatalf("setup: mismatch repaired before the prune %+v", st)
	}
	p.prune()
	if _, ok := p.served()[first]; ok {
		t.Fatal("setup: segment not pruned")
	}
	converge(t, f)
	f.VerifyInterval = time.Nanosecond
	converge(t, f)
	if st := f.Status(); st.LastError != "" || !st.Verified {
		t.Fatalf("status after the segment went %+v", st)
	}
	if a, _ := filepath.Glob(mirror + ".*"); len(a) != 0 {
		t.Fatalf("setup: archived %v", a)
	}
	assertMirrorEqual(t, p, mirror)
}

// A database id change on an empty mirror reuses it: no archive.
func TestJournalMirrorEmptyMirrorIsReused(t *testing.T) {
	p := newMirrorPrimary(t, 4096)
	parent := t.TempDir()
	mirror := filepath.Join(parent, replica.JournalMirrorDirName)
	f := p.follower(mirror)
	defer func() { _ = f.Close() }()
	converge(t, f)
	if len(mirrorSegmentsIfAny(t, mirror)) != 0 {
		t.Fatal("setup: mirror not empty")
	}
	p.gen.Store("bbbbbbbbbbbb/1")
	p.effect(journal.EffectSettle)
	converge(t, f)
	if a, _ := filepath.Glob(mirror + ".*"); len(a) != 0 {
		t.Fatalf("an empty mirror was archived: %v", a)
	}
	if src, _, _ := replica.ReadJournalMirrorSource(mirror); src.DatabaseID != "bbbbbbbbbbbb" {
		t.Fatalf("source %+v", src)
	}
	assertMirrorEqual(t, p, mirror)
}

// A hidden file alone does not make a mirror foreign.
func TestJournalMirrorHiddenFileIsIgnored(t *testing.T) {
	p := newMirrorPrimary(t, 4096)
	mirror := filepath.Join(t.TempDir(), replica.JournalMirrorDirName)
	p.effect(journal.EffectSettle)
	f := p.follower(mirror)
	converge(t, f)
	_ = f.Close()
	if err := os.WriteFile(filepath.Join(mirror, ".DS_Store"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	p.effect(journal.EffectSettle)
	f = p.follower(mirror)
	defer func() { _ = f.Close() }()
	converge(t, f)
	if a, _ := filepath.Glob(mirror + ".*"); len(a) != 0 {
		t.Fatalf("archived for a hidden file: %v", a)
	}
	assertMirrorEqual(t, p, mirror)
}

// Only the follower's own <dir>.<unix-ts>[-N] archives count toward the
// limit; an operator's copy or a later binary's adopted directory do not.
func TestJournalMirrorArchiveCountIgnoresOtherCopies(t *testing.T) {
	p := newMirrorPrimary(t, 4096)
	parent := t.TempDir()
	mirror := filepath.Join(parent, replica.JournalMirrorDirName)
	p.effect(journal.EffectSettle)
	f := p.follower(mirror)
	defer func() { _ = f.Close() }()
	converge(t, f)
	for i := 0; i < replica.JournalMaxArchives-1; i++ {
		if err := os.Mkdir(fmt.Sprintf("%s.%d", mirror, 100+i), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, other := range []string{".bak", ".adopted.123"} {
		if err := os.Mkdir(mirror+other, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	p.gen.Store("bbbbbbbbbbbb/1")
	converge(t, f)
	if src, _, _ := replica.ReadJournalMirrorSource(mirror); src.DatabaseID != "bbbbbbbbbbbb" {
		t.Fatalf("the last archive slot was refused: %+v %+v", src, f.Status())
	}
}

// The planned-promote mark waives the check only for the segments the
// mirror held at the promotion: segments copied later from a primary that
// then loses its journal are archived, not deleted.
func TestJournalMirrorPlannedPromoteMarkCoversOnlyItsSegments(t *testing.T) {
	p := newMirrorPrimary(t, 1500)
	mirror := filepath.Join(t.TempDir(), replica.JournalMirrorDirName)
	p.effect(journal.EffectSettle)
	f := p.follower(mirror)
	converge(t, f)
	if err := f.MarkPlannedPromote(); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	// The gateway is a standby again; the primary (same database, newer
	// generation) has unsealed effects in several segments.
	next := newMirrorPrimary(t, 1500)
	next.gen.Store("aaaaaaaaaaaa/5")
	for i := 0; i < 12; i++ {
		next.effect(journal.EffectSettle)
	}
	served := next.served()
	newest := sortedKeys(served)[len(served)-1]
	next.setWrap(func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, newest) {
				http.Error(w, "busy", http.StatusServiceUnavailable)
				return
			}
			h.ServeHTTP(w, r)
		})
	})
	f = next.follower(mirror)
	defer func() { _ = f.Close() }()
	if _, err := f.Pass(context.Background()); err == nil {
		t.Fatal("setup: the first pass completed")
	}
	copied := len(unsealedKeys(t, mirror))
	if copied == 0 {
		t.Fatal("setup: nothing copied")
	}
	next.setWrap(nil)
	// The primary loses its journal.
	if err := next.journal().Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(next.dir); err != nil {
		t.Fatal(err)
	}
	next.open()
	next.effect(journal.EffectRoutedDispatch) // it goes on serving
	for i := 0; i < 3; i++ {
		_, _ = f.Pass(context.Background())
	}
	next.effect(journal.EffectRoutedDispatch)
	for i := 0; i < 3; i++ {
		_, _ = f.Pass(context.Background())
	}
	archives, _ := filepath.Glob(mirror + ".*")
	if len(archives) != 1 {
		t.Fatalf("archives %v, want one", archives)
	}
	if n := len(unsealedKeys(t, archives[0])); n < copied {
		t.Fatalf("archive shows %d unsealed, copied %d", n, copied)
	}
}

// A promote without a final sync drops a mark left from an earlier
// planned promotion.
func TestJournalMirrorUnplannedPromoteClearsMark(t *testing.T) {
	h := newPromoteHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.ctrl.runJournalMirror(ctx)
	h.waitMirror(t, h.p.effect(journal.EffectSettle))
	if err := h.ctrl.journal.f.MarkPlannedPromote(); err != nil {
		t.Fatal(err)
	}
	if src, _, _ := replica.ReadJournalMirrorSource(h.mirror); src.Closed == "" {
		t.Fatal("setup: no mark")
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/replication/promote", bytes.NewBufferString(`{"dry_run":false,"sync_final":false}`))
	req.Header.Set("Authorization", "Bearer op-token")
	rr := httptest.NewRecorder()
	// This harness's database copy cannot be promoted without a final
	// sync; the mark goes before the databases are touched either way.
	h.ctrl.handler().ServeHTTP(rr, req)
	if src, _, _ := replica.ReadJournalMirrorSource(h.mirror); src.Closed != "" || len(src.ClosedSegments) != 0 {
		t.Fatalf("mark kept after an unplanned promote: %+v", src)
	}
}

// FinalPull copies only: segments the primary no longer lists stay until a
// later pass.
func TestJournalMirrorFinalPullDoesNotDelete(t *testing.T) {
	p := newMirrorPrimary(t, 1500)
	mirror := filepath.Join(t.TempDir(), replica.JournalMirrorDirName)
	var ks []journal.Key
	for i := 0; i < 8; i++ {
		ks = append(ks, p.effect(journal.EffectSettle))
	}
	f := p.follower(mirror)
	defer func() { _ = f.Close() }()
	converge(t, f)
	before := mirrorSegments(t, mirror)
	for _, k := range ks {
		p.seal(k)
	}
	p.effect(journal.EffectSettle)
	converge(t, f)
	p.prune()
	k := p.effect(journal.EffectSettle)
	if _, err := f.FinalPull(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !mirrorHas(t, mirror, k) {
		t.Fatal("final pull did not copy")
	}
	after := mirrorSegments(t, mirror)
	for name := range before {
		if _, ok := p.served()[name]; ok {
			continue
		}
		if _, ok := after[name]; !ok {
			t.Fatalf("final pull deleted %s", name)
		}
	}
	converge(t, f)
	assertMirrorEqual(t, p, mirror)
}

// pauseJournal takes an idle mirror even when the pause budget is spent.
func TestJournalMirrorPauseIdleWithExpiredContext(t *testing.T) {
	h := newPromoteHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	// Without the idle fast path a select picks at random: repeat.
	for i := 0; i < 50; i++ {
		if err := h.ctrl.pauseJournal(ctx); err != nil {
			t.Fatalf("pause %d of an idle mirror: %v", i, err)
		}
		h.ctrl.resumeJournal()
	}
}

// A promote without a final sync right after a restart (no pass yet)
// still drops an older planned-promote mark.
func TestJournalMirrorClearMarkBeforeFirstPass(t *testing.T) {
	p := newMirrorPrimary(t, 4096)
	mirror := filepath.Join(t.TempDir(), replica.JournalMirrorDirName)
	p.effect(journal.EffectSettle)
	f := p.follower(mirror)
	converge(t, f)
	if err := f.MarkPlannedPromote(); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	f = p.follower(mirror)
	defer func() { _ = f.Close() }()
	if err := f.ClearPlannedPromote(); err != nil {
		t.Fatal(err)
	}
	if src, _, _ := replica.ReadJournalMirrorSource(mirror); src.Closed != "" || len(src.ClosedSegments) != 0 {
		t.Fatalf("mark kept: %+v", src)
	}
}

// A "closed" value other than the planned-promote one is no mark: the
// mirror with unsealed effects is archived on a role flip.
func TestJournalMirrorUnknownClosedValueIsNoMark(t *testing.T) {
	p := newMirrorPrimary(t, 4096)
	mirror := filepath.Join(t.TempDir(), replica.JournalMirrorDirName)
	p.effect(journal.EffectSettle)
	f := p.follower(mirror)
	converge(t, f)
	_ = f.Close()
	src, _, _ := replica.ReadJournalMirrorSource(mirror)
	src.Closed = "later_reason"
	src.ClosedSegments = sortedKeys(mirrorSegments(t, mirror))
	b, _ := json.Marshal(src)
	if err := os.WriteFile(filepath.Join(mirror, replica.JournalMirrorSourceFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
	next := newMirrorPrimary(t, 4096)
	next.gen.Store("aaaaaaaaaaaa/5")
	next.effect(journal.EffectSettle)
	f = next.follower(mirror)
	defer func() { _ = f.Close() }()
	converge(t, f)
	if a, _ := filepath.Glob(mirror + ".*"); len(a) != 1 {
		t.Fatalf("archives %v, want one", a)
	}
}

// A torn tail appended under a running follower is cut at the next
// write error, and the mirror converges.
func TestJournalMirrorTornTailWhileRunningIsCut(t *testing.T) {
	p := newMirrorPrimary(t, 1<<20)
	mirror := filepath.Join(t.TempDir(), replica.JournalMirrorDirName)
	p.effect(journal.EffectSettle)
	f := p.follower(mirror)
	defer func() { _ = f.Close() }()
	converge(t, f)
	for name := range mirrorSegments(t, mirror) {
		fd, err := os.OpenFile(filepath.Join(mirror, name), os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fd.Write([]byte(`{"v":1,"kind":"eff`))
		_ = fd.Close()
	}
	p.effect(journal.EffectSettle)
	for i := 0; i < 5; i++ {
		_, _ = f.Pass(context.Background())
	}
	converge(t, f)
	assertMirrorEqual(t, p, mirror)
}

// A segment about to go whose only unresolved effect is quarantined
// archives the mirror, like an unsealed one.
func TestJournalMirrorQuarantineKeepsSegment(t *testing.T) {
	p := newMirrorPrimary(t, 4096)
	mirror := filepath.Join(t.TempDir(), replica.JournalMirrorDirName)
	k := p.effect(journal.EffectSettle)
	if err := p.journal().WriteQuarantine(k, "test", 1); err != nil {
		t.Fatal(err)
	}
	p.effect(journal.EffectSettle)
	f := p.follower(mirror)
	defer func() { _ = f.Close() }()
	converge(t, f)
	res, _ := journal.ScanDir(mirror)
	if res.Quarantined == 0 {
		t.Fatalf("setup: %+v", res)
	}
	// Seal the unsealed one so only the quarantine remains unresolved.
	p.seal(p.keys[1])
	p.effect(journal.EffectSettle)
	converge(t, f)
	p.seal(p.keys[2])
	p.restart()
	converge(t, f)
	if n := len(unsealedKeys(t, mirror)); n != 0 {
		t.Logf("setup: %d unsealed remain", n)
	}
	if err := p.journal().Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(p.dir); err != nil {
		t.Fatal(err)
	}
	p.open()
	p.effect(journal.EffectRoutedDispatch)
	for i := 0; i < 3; i++ {
		_, _ = f.Pass(context.Background())
	}
	a, _ := filepath.Glob(mirror + ".*")
	res, _ = journal.ScanDir(mirror)
	if len(a) == 0 && res.Quarantined == 0 {
		t.Fatal("quarantined effect deleted without archive")
	}
}

// With the identity check not due and a planned-promote mark set, the
// re-check before deletions is what archives the mirror of another
// database instead of emptying it.
func TestJournalMirrorIdentityRecheckBeforeDeletions(t *testing.T) {
	p := newMirrorPrimary(t, 4096)
	for i := 0; i < 5; i++ {
		p.effect(journal.EffectSettle)
	}
	parent := t.TempDir()
	mirror := filepath.Join(parent, replica.JournalMirrorDirName)
	f := p.follower(mirror)
	converge(t, f)
	if err := f.MarkPlannedPromote(); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	other := newMirrorPrimary(t, 4096)
	other.gen.Store("aaaaaaaaaaaa/5") // same db, newer gen: the planned reuse
	other.effect(journal.EffectSettle)
	f = other.follower(mirror)
	f.ManifestInterval = time.Hour
	defer func() { _ = f.Close() }()
	converge(t, f) // mark cleared, old segments gone
	// Now the peer answers for another database with an empty-ish journal.
	third := newMirrorPrimary(t, 4096)
	third.gen.Store("bbbbbbbbbbbb/1")
	for i := 0; i < 3; i++ {
		other.effect(journal.EffectSettle)
	}
	converge(t, f)
	held := len(unsealedKeys(t, mirror))
	if err := f.MarkPlannedPromote(); err != nil { // as if promoted and demoted again
		t.Fatal(err)
	}
	f.BaseURL, f.Client = third.srv.URL, third.client
	for i := 0; i < 3; i++ {
		_, _ = f.Pass(context.Background())
	}
	a, _ := filepath.Glob(mirror + ".*")
	if len(a) == 0 {
		t.Fatalf("mirror of another database (%d unsealed) emptied, not archived", held)
	}
}

// The planned-promote mark is written only by a successful, non-dry-run
// promote with sync_final.
func TestJournalMirrorMarkOnlyOnSuccessfulSyncFinalPromote(t *testing.T) {
	post := func(t *testing.T, h *promoteHarness, body string) int {
		req := httptest.NewRequest(http.MethodPost, "/admin/replication/promote", bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer op-token")
		rr := httptest.NewRecorder()
		h.ctrl.handler().ServeHTTP(rr, req)
		return rr.Code
	}
	closed := func(t *testing.T, h *promoteHarness) string {
		src, _, _ := replica.ReadJournalMirrorSource(h.mirror)
		return src.Closed
	}
	for _, tc := range []struct {
		name, body string
		ok         bool
	}{
		{"dry_run", `{"dry_run":true,"sync_final":true}`, true},
		// Fails inside the database commit, after the final sync and the
		// final journal pull.
		{"failed_commit", `{"dry_run":false,"sync_final":true}`, false},
		{"no_sync_final", `{"dry_run":false,"sync_final":false}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newPromoteHarness(t)
			if _, err := h.ctrl.journal.f.Pass(context.Background()); err != nil {
				t.Fatal(err)
			}
			var pulled atomic.Bool
			if tc.name == "failed_commit" {
				// The final journal pull runs between the final sync and the
				// commit: it removes the copy's replica marker, so the
				// commit's preflight refuses the database.
				inner := h.p.wrap.Load().(func(http.Handler) http.Handler)
				marker := h.ctrl.dbs["gateway"] + replica.MarkerSuffix
				h.p.setWrap(func(next http.Handler) http.Handler {
					wrapped := inner(next)
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.URL.Path == "/peer/v1/journal/segments" && pulled.CompareAndSwap(false, true) {
							if err := os.Remove(marker); err != nil {
								t.Errorf("setup: %v", err)
							}
						}
						wrapped.ServeHTTP(w, r)
					})
				})
			}
			if tc.name == "no_sync_final" {
				var eb bytes.Buffer
				if _, err := runSyncFinalCore(context.Background(), h.ctrl.repl, h.ctrl.dbs, h.ctrl.followers, &eb); err != nil {
					t.Fatalf("setup sync: %v %s", err, eb.String())
				}
			}
			code := post(t, h, tc.body)
			if (code == http.StatusOK) != tc.ok {
				t.Fatalf("setup: promote answered %d", code)
			}
			if tc.name == "failed_commit" && (!pulled.Load() || code == http.StatusBadRequest) {
				t.Fatalf("setup: the promote failed before the commit (%d, pulled=%v)", code, pulled.Load())
			}
			if c := closed(t, h); c != "" {
				t.Fatalf("mark %q written by a %s promote", c, tc.name)
			}
		})
	}
}

// A promote while the mirror loop waits out the 60 s unsupported retry
// does not wait for it: the loop holds nothing between passes.
func TestJournalMirrorPromoteDuringRetryWait(t *testing.T) {
	h := newPromoteHarness(t)
	inner := h.p.wrap.Load().(func(http.Handler) http.Handler)
	h.p.setWrap(func(next http.Handler) http.Handler {
		wrapped := inner(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/peer/v1/journal") {
				http.NotFound(w, r) // the routes are absent
				return
			}
			wrapped.ServeHTTP(w, r)
		})
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.ctrl.runJournalMirror(ctx)
	deadline := time.Now().Add(10 * time.Second)
	for h.ctrl.journal.f.Status().LastError != "unsupported" {
		if time.Now().After(deadline) {
			t.Fatalf("setup: never unsupported: %+v", h.ctrl.journal.f.Status())
		}
		time.Sleep(20 * time.Millisecond)
	}
	start := time.Now()
	h.promote(t)
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("promote took %v", d)
	}
}

// A dry run never drops a planned-promote mark, and a promote retried
// after this process stopped the follower still drops it.
func TestJournalMirrorClearMarkDryRunAndClosedFollower(t *testing.T) {
	h := newPromoteHarness(t)
	if _, err := h.ctrl.journal.f.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := h.ctrl.journal.f.MarkPlannedPromote(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/replication/promote", bytes.NewBufferString(`{"dry_run":true,"sync_final":false}`))
	req.Header.Set("Authorization", "Bearer op-token")
	h.ctrl.handler().ServeHTTP(httptest.NewRecorder(), req)
	if src, _, _ := replica.ReadJournalMirrorSource(h.mirror); src.Closed != replica.JournalClosedPlannedPromote {
		t.Fatalf("a dry run dropped the mark: %+v", src)
	}
	_ = h.ctrl.journal.f.Close()
	// Another holder of the mirror lock: the stopped follower writes
	// nothing.
	other, err := instance.TryLock(h.mirror)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.ctrl.journal.f.ClearPlannedPromote(); err == nil {
		t.Fatal("a stopped follower cleared the mark of a mirror another holder locks")
	}
	if src, _, _ := replica.ReadJournalMirrorSource(h.mirror); src.Closed != replica.JournalClosedPlannedPromote {
		t.Fatalf("a locked mirror was rewritten: %+v", src)
	}
	_ = other.Unlock()
	if err := h.ctrl.journal.f.ClearPlannedPromote(); err != nil {
		t.Fatal(err)
	}
	if src, _, _ := replica.ReadJournalMirrorSource(h.mirror); src.Closed != "" || len(src.ClosedSegments) != 0 {
		t.Fatalf("mark kept by a stopped follower: %+v", src)
	}
	// The lock taken for the rewrite is given back.
	lock, err := instance.TryLock(h.mirror)
	if err != nil {
		t.Fatalf("mirror lock still held after the clear: %v", err)
	}
	_ = lock.Unlock()
}

// The archives count follows an operator removing archives.
func TestJournalMirrorArchivesCountRefreshes(t *testing.T) {
	p := newMirrorPrimary(t, 4096)
	mirror := filepath.Join(t.TempDir(), replica.JournalMirrorDirName)
	p.effect(journal.EffectSettle)
	for i := 0; i < 3; i++ {
		if err := os.MkdirAll(fmt.Sprintf("%s.%d", mirror, 100+i), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	f := p.follower(mirror)
	defer func() { _ = f.Close() }()
	converge(t, f)
	if n := f.Status().Archives; n != 3 {
		t.Fatalf("archives %d, want 3", n)
	}
	for i := 0; i < 3; i++ {
		if err := os.Remove(fmt.Sprintf("%s.%d", mirror, 100+i)); err != nil {
			t.Fatal(err)
		}
	}
	p.effect(journal.EffectSettle)
	converge(t, f)
	if n := f.Status().Archives; n != 0 {
		t.Fatalf("archives %d after removal, want 0", n)
	}
}

// A planned-promote mark naming thousands of segments still reads back.
func TestJournalMirrorLargeMarkReadsBack(t *testing.T) {
	dir := filepath.Join(t.TempDir(), replica.JournalMirrorDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	src := replica.JournalMirrorSource{Version: 1, DatabaseID: "aaaaaaaaaaaa", Generation: 1, LastGeneration: 1, Closed: replica.JournalClosedPlannedPromote}
	for i := 0; i < 4096; i++ {
		src.ClosedSegments = append(src.ClosedSegments, fmt.Sprintf("effects-%013d-%d.jsonl", 1800000000000+i, 12345))
	}
	b, _ := json.Marshal(src)
	if err := os.WriteFile(filepath.Join(dir, replica.JournalMirrorSourceFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
	got, ok, err := replica.ReadJournalMirrorSource(dir)
	if err != nil || !ok || len(got.ClosedSegments) != 4096 {
		t.Fatalf("read back: ok=%v err=%v n=%d", ok, err, len(got.ClosedSegments))
	}
}

// A prune right after a seal the primary did not fsync: the listing lacks
// the segment while its seal is not served yet. The deletion is held, not
// archived, and goes through once the seal is served.
func TestJournalMirrorLateSealPruneIsHeldNotArchived(t *testing.T) {
	p := newMirrorPrimary(t, 1200)
	mirror := filepath.Join(t.TempDir(), replica.JournalMirrorDirName)
	var keys []journal.Key
	for i := 0; i < 10; i++ {
		keys = append(keys, p.effect(journal.EffectSettle))
	}
	f := p.follower(mirror)
	defer func() { _ = f.Close() }()
	converge(t, f)
	first := sortedKeys(mirrorSegments(t, mirror))[0]
	// Seal every effect but the last (which keeps a later segment); the
	// seals stay unfsynced and Prune, carrying nothing, unlinks the oldest
	// segments.
	for _, k := range keys[:len(keys)-1] {
		p.seal(k)
	}
	p.prune()
	listing, err := p.journal().ReplicationListing()
	if err != nil {
		t.Fatal(err)
	}
	for _, seg := range listing {
		if seg.Name == first {
			t.Fatal("setup: nothing pruned")
		}
	}
	for i := 0; i < 3; i++ {
		_, _ = f.Pass(context.Background())
	}
	if a, _ := filepath.Glob(mirror + ".*"); len(a) != 0 {
		t.Fatalf("archived on a routine prune: %v", a)
	}
	if _, ok := mirrorSegments(t, mirror)[first]; !ok {
		t.Fatal("deleted while its seal was not served")
	}
	// The next effect's fsync serves the seals.
	p.effect(journal.EffectSettle)
	converge(t, f)
	if a, _ := filepath.Glob(mirror + ".*"); len(a) != 0 {
		t.Fatalf("archived after the seals were served: %v", a)
	}
	assertMirrorEqual(t, p, mirror)
}

// Only a desktop's metadata files are ignored: any other hidden file (say
// an instance marker) makes the mirror foreign.
func TestJournalMirrorOtherHiddenFileIsForeign(t *testing.T) {
	p := newMirrorPrimary(t, 4096)
	mirror := filepath.Join(t.TempDir(), replica.JournalMirrorDirName)
	p.effect(journal.EffectSettle)
	f := p.follower(mirror)
	converge(t, f)
	_ = f.Close()
	if err := os.WriteFile(filepath.Join(mirror, ".retired"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	f = p.follower(mirror)
	defer func() { _ = f.Close() }()
	converge(t, f)
	if a, _ := filepath.Glob(mirror + ".*"); len(a) != 1 {
		t.Fatalf("archives %v, want one", a)
	}
}

// A primary's recovery seals the last open effect of an old segment (the
// seal is not fsynced) and prunes in the same recovery pass: Prune unlinks
// the segment without fsyncing the active one. A mirror pass in that window
// sees the segment gone while its effect still looks unsealed; it must hold
// the deletion, not archive the healthy mirror.
func TestJournalMirrorUnfsyncedSealRecoveryPruneKeepsMirror(t *testing.T) {
	p := newMirrorPrimary(t, 600)
	parent := t.TempDir()
	mirror := filepath.Join(parent, replica.JournalMirrorDirName)
	var keys []journal.Key
	for i := 0; i < 8; i++ {
		keys = append(keys, p.effect(journal.EffectSettle))
	}
	for _, k := range keys[1:] {
		p.seal(k)
	}
	p.effect(journal.EffectSettle) // seals durable
	f := p.follower(mirror)
	defer func() { _ = f.Close() }()
	converge(t, f)
	before, _ := filepath.Glob(mirror + ".*")
	// The recovery pass finally settles keys[0] (seal, no fsync), then prunes.
	p.seal(keys[0])
	p.prune()
	if p.pruned == 0 {
		t.Fatal("setup: nothing pruned")
	}
	_, err := f.Pass(context.Background())
	after, _ := filepath.Glob(mirror + ".*")
	t.Logf("pass err=%v status=%+v archives before=%d after=%d", err, f.Status(), len(before), len(after))
	if len(after) > len(before) {
		t.Fatalf("healthy mirror archived in normal operation (unfsynced seal + prune)")
	}
}

// with the identity check not due, a new segment from an older
// (stale) primary generation must not be written into the mirror.
func TestJournalMirrorFreshSegmentChecksIdentity(t *testing.T) {
	p := newMirrorPrimary(t, 4096)
	p.gen.Store("aaaaaaaaaaaa/5")
	mirror := filepath.Join(t.TempDir(), replica.JournalMirrorDirName)
	p.effect(journal.EffectSettle)
	f := p.follower(mirror)
	f.ManifestInterval = time.Hour
	defer func() { _ = f.Close() }()
	converge(t, f)
	before := len(mirrorSegments(t, mirror))
	p.gen.Store("aaaaaaaaaaaa/3") // an old primary answers
	p.restart()
	p.effect(journal.EffectSettle)
	for i := 0; i < 3; i++ {
		_, _ = f.Pass(context.Background())
	}
	if n := len(mirrorSegments(t, mirror)); n != before {
		t.Fatalf("stale primary's new segment written: %d -> %d (%+v)", before, n, f.Status())
	}
}

// On the deletion path too, a "closed" value other than planned_promote
// waives nothing: segments with unsealed effects the primary lost are
// archived.
func TestJournalMirrorUnknownClosedValueOnDeletionPath(t *testing.T) {
	p := newMirrorPrimary(t, 4096)
	mirror := filepath.Join(t.TempDir(), replica.JournalMirrorDirName)
	for i := 0; i < 4; i++ {
		p.effect(journal.EffectSettle)
	}
	f := p.follower(mirror)
	converge(t, f)
	_ = f.Close()
	want := unsealedKeys(t, mirror)
	src, _, _ := replica.ReadJournalMirrorSource(mirror)
	src.Closed = "later_reason"
	src.ClosedSegments = sortedKeys(mirrorSegments(t, mirror))
	b, _ := json.Marshal(src)
	if err := os.WriteFile(filepath.Join(mirror, replica.JournalMirrorSourceFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
	// Same generation; the primary's journal is emptied and goes on.
	if err := p.journal().Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(p.dir); err != nil {
		t.Fatal(err)
	}
	p.open()
	f = p.follower(mirror)
	defer func() { _ = f.Close() }()
	for round := 0; round < 2; round++ {
		p.effect(journal.EffectRoutedDispatch)
		for i := 0; i < 3; i++ {
			_, _ = f.Pass(context.Background())
		}
	}
	archives, _ := filepath.Glob(mirror + ".*")
	if len(archives) != 1 {
		t.Fatalf("archives %v, want one", archives)
	}
	got := map[string]bool{}
	for _, k := range unsealedKeys(t, archives[0]) {
		got[k] = true
	}
	for _, k := range want {
		if !got[k] {
			t.Fatalf("unsealed %s lost", k)
		}
	}
}

// A promote's final pull on a mirror whose archive is blocked writes
// nothing and archives nothing: the frozen mirror stays whole.
func TestJournalMirrorFinalPullOnBlockedMirror(t *testing.T) {
	p := newMirrorPrimary(t, 4096)
	mirror := filepath.Join(t.TempDir(), replica.JournalMirrorDirName)
	p.effect(journal.EffectSettle)
	f := p.follower(mirror)
	converge(t, f)
	_ = f.Close()
	src, _, _ := replica.ReadJournalMirrorSource(mirror)
	src.DeleteBlocked = true
	b, _ := json.Marshal(src)
	if err := os.WriteFile(filepath.Join(mirror, replica.JournalMirrorSourceFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
	before := mirrorSegments(t, mirror)
	p.effect(journal.EffectSettle)
	f = p.follower(mirror)
	defer func() { _ = f.Close() }()
	if _, err := f.FinalPull(context.Background()); err == nil {
		t.Fatal("final pull on a blocked mirror succeeded")
	}
	if a, _ := filepath.Glob(mirror + ".*"); len(a) != 0 {
		t.Fatalf("final pull archived: %v", a)
	}
	after := mirrorSegments(t, mirror)
	if len(after) != len(before) {
		t.Fatalf("segments %d -> %d", len(before), len(after))
	}
	for name, b := range before {
		if !bytes.Equal(after[name], b) {
			t.Fatalf("final pull wrote into %s", name)
		}
	}
}
