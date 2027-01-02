package journal

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
)

// ScanOptions.Revalidate lists sealed settle and media admit effects by seal time, leaves
// out quarantined and adopter-sealed ones, media admits with a close record
// and other effect kinds, and
// changes nothing Scan returns.
func TestScanWithRevalidatesSealedSettleEffects(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	now := base
	clock := func() time.Time { return now }
	j, err := Open(Options{Dir: dir, Fsync: true, Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	write := func(id, effect string, at time.Duration) Key {
		t.Helper()
		now = base.Add(at)
		rec := Record{AccountID: "a", RequestID: id, Effect: effect, PromptTokens: 1, CompletionTokens: 2, TotalTokens: 3}
		if err := j.WriteEffect(rec); err != nil {
			t.Fatal(err)
		}
		return rec.Key()
	}
	seal := func(j *Journal, k Key, at time.Duration) {
		t.Helper()
		now = base.Add(at)
		if err := j.WriteSeal(k, SealSettled); err != nil {
			t.Fatal(err)
		}
	}
	oldSeal := write("old-seal", EffectSettle, 0)
	early := write("early-media", EffectMediaAdmit, 30*time.Second) // before the settle effects
	lateSeal := write("late-seal", EffectSettle, time.Minute)       // written early, sealed late
	fresh := write("fresh", EffectSettle, 9*time.Minute)
	write("unsealed", EffectSettle, 9*time.Minute)
	quar := write("quarantined", EffectSettle, 9*time.Minute)
	routed := write("routed", EffectRoutedClose, 9*time.Minute)
	adopted := write("adopted", EffectSettle, 9*time.Minute)
	media := write("media", EffectMediaAdmit, 9*time.Minute)
	closedAdmit := write("closed-job", EffectMediaAdmit, 9*time.Minute)
	closedJob := write("closed-job", EffectMediaClose, 9*time.Minute)  // its close decides the hold
	phantom := write("phantom-close", EffectMediaAdmit, 9*time.Minute) // its close key holds a seal only
	seal(j, oldSeal, 2*time.Minute)
	seal(j, lateSeal, 10*time.Minute)
	seal(j, fresh, 10*time.Minute)
	seal(j, quar, 10*time.Minute)
	if err := j.WriteQuarantine(quar, "usage_event_conflict", 10); err != nil {
		t.Fatal(err)
	}
	seal(j, routed, 10*time.Minute)
	seal(j, adopted, 10*time.Minute)
	seal(j, media, 10*time.Minute)
	seal(j, closedAdmit, 10*time.Minute)
	seal(j, closedJob, 10*time.Minute)
	seal(j, phantom, 10*time.Minute)
	seal(j, early, 10*time.Minute)
	seal(j, Key{AccountID: "a", RequestID: "phantom-close", Effect: EffectMediaClose}, 10*time.Minute)
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	// The adopting gateway re-drove one; its seal lands in an adopter segment.
	a, err := Open(Options{Dir: dir, Fsync: true, Now: clock, Adopter: true})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	seal(a, adopted, 11*time.Minute)

	ids := func(recs []Record) []string {
		out := []string{}
		for _, r := range recs {
			out = append(out, r.RequestID)
		}
		sort.Strings(out)
		return out
	}
	for _, tc := range []struct {
		name string
		opts ScanOptions
		want []string
	}{
		{"since_cutoff", ScanOptions{Revalidate: true, SealedSince: base.Add(5 * time.Minute)}, []string{"early-media", "fresh", "late-seal", "media", "phantom-close"}},
		{"no_watermark", ScanOptions{Revalidate: true}, []string{"early-media", "fresh", "late-seal", "media", "old-seal", "phantom-close"}},
		{"off", ScanOptions{SealedSince: base}, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := a.ScanWith(tc.opts)
			if err != nil {
				t.Fatal(err)
			}
			if got := ids(res.Revalidate); !slices.Equal(got, tc.want) || res.RevalidateTotal != len(tc.want) {
				t.Fatalf("Revalidate = %v, want %v", got, tc.want)
			}
			for _, r := range res.Revalidate {
				if (r.Effect != EffectSettle && r.Effect != EffectMediaAdmit) || r.TotalTokens != 3 || r.Kind != KindEffect {
					t.Fatalf("revalidate record %+v: want the settle effect payload", r)
				}
			}
			if got := ids(res.Unsealed); !slices.Equal(got, []string{"unsealed"}) || res.Quarantined != 1 {
				t.Fatalf("Unsealed = %v quarantined %d: the option must not change the unsealed view", got, res.Quarantined)
			}
		})
	}
	capped, err := a.ScanWith(ScanOptions{Revalidate: true, RevalidateLimit: 2})
	if err != nil || len(capped.Revalidate) != 2 || capped.RevalidateTotal != 6 || len(capped.Unsealed) != 1 {
		t.Fatalf("capped scan: %d decoded of %d, %d unsealed, err %v; want 2 of 6 and the unsealed one", len(capped.Revalidate), capped.RevalidateTotal, len(capped.Unsealed), err)
	}
	for _, r := range capped.Revalidate {
		if r.Effect != EffectSettle {
			t.Fatalf("capped scan decoded %s before the settle effects", r.Effect)
		}
	}
	plain, err := a.Scan()
	if err != nil || len(plain.Revalidate) != 0 {
		t.Fatalf("Scan Revalidate = %d err %v, want none", len(plain.Revalidate), err)
	}
}

// An adopter can seal a journal another instance filled to its cap; new
// effects are still refused.
func TestAdopterSealsAFullJournal(t *testing.T) {
	dir := t.TempDir()
	j, err := Open(Options{Dir: dir, Fsync: true})
	if err != nil {
		t.Fatal(err)
	}
	rec := Record{AccountID: "a", RequestID: "r", Effect: EffectSettle, TotalTokens: 3}
	for _, id := range []string{"r", "r2", "r3"} {
		r := rec
		r.RequestID = id
		if err := j.WriteEffect(r); err != nil {
			t.Fatal(err)
		}
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	full := int64(0)
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && !e.IsDir() {
			full += info.Size()
		}
	}
	a, err := Open(Options{Dir: dir, Fsync: true, Adopter: true, MaxTotalBytes: full})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if err := a.WriteEffect(Record{AccountID: "a", RequestID: "new", Effect: EffectSettle}); !errors.Is(err, ErrFull) {
		t.Fatalf("new effect on a full journal: %v, want ErrFull", err)
	}
	if err := a.WriteSeal(rec.Key(), SealSettled); err != nil {
		t.Fatalf("adopter seal on a full journal: %v", err)
	}
	if err := a.WriteQuarantine(Key{AccountID: "a", RequestID: "r2", Effect: EffectSettle}, "usage_event_conflict", 10); err != nil {
		t.Fatalf("adopter quarantine on a full journal: %v", err)
	}
	res, err := a.Scan()
	if err != nil || len(res.Unsealed) != 1 || res.Quarantined != 1 {
		t.Fatalf("unsealed %d quarantined %d err %v after the adopter seal and quarantine", len(res.Unsealed), res.Quarantined, err)
	}
}

// The adopter headroom is bounded: repeated seals past a second cap are
// refused.
func TestAdopterSealHeadroomIsBounded(t *testing.T) {
	dir := t.TempDir()
	j, err := Open(Options{Dir: dir, Fsync: true})
	if err != nil {
		t.Fatal(err)
	}
	rec := Record{AccountID: "a", RequestID: "r", Effect: EffectSettle, TotalTokens: 3}
	if err := j.WriteEffect(rec); err != nil {
		t.Fatal(err)
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	a, err := Open(Options{Dir: dir, Fsync: false, Adopter: true, MaxTotalBytes: 4096})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	var refused error
	for i := 0; i < 200 && refused == nil; i++ {
		refused = a.WriteSeal(rec.Key(), SealSettled)
	}
	if !errors.Is(refused, ErrFull) {
		t.Fatalf("repeated adopter seals never refused: %v", refused)
	}
	a.mu.Lock()
	n := a.totalBytes
	a.mu.Unlock()
	if n > 2*4096 {
		t.Fatalf("adopter wrote %d bytes, past twice the cap", n)
	}
}

// A mirror may open above its cap (held segments): the adopter headroom is
// then one cap above what was there at open, not twice the cap, so the
// adopter can still seal; it stays bounded.
func TestAdopterHeadroomCoversAJournalOpenedPastItsCap(t *testing.T) {
	dir := t.TempDir()
	j, err := Open(Options{Dir: dir, Fsync: true})
	if err != nil {
		t.Fatal(err)
	}
	rec := Record{AccountID: "a", RequestID: "r", Effect: EffectSettle, TotalTokens: 3}
	for _, id := range []string{"r", "r2", "r3", "r4"} {
		r := rec
		r.RequestID = id
		if err := j.WriteEffect(r); err != nil {
			t.Fatal(err)
		}
	}
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	full := int64(0)
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && !e.IsDir() {
			full += info.Size()
		}
	}
	limit := full / 3 // the journal opens at three times its cap
	a, err := Open(Options{Dir: dir, Fsync: false, Adopter: true, MaxTotalBytes: limit})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if err := a.WriteSeal(rec.Key(), SealSettled); err != nil {
		t.Fatalf("adopter seal on a journal opened at 3x its cap: %v", err)
	}
	if res, err := a.Scan(); err != nil || len(res.Unsealed) != 3 {
		t.Fatalf("unsealed %d err %v after the seal, want 3", len(res.Unsealed), err)
	}
	var refused error
	for i := 0; i < 1000 && refused == nil; i++ {
		refused = a.WriteSeal(rec.Key(), SealSettled)
	}
	a.mu.Lock()
	n := a.totalBytes
	a.mu.Unlock()
	if !errors.Is(refused, ErrFull) || n > full+limit {
		t.Fatalf("repeated seals: %v, %d bytes; want ErrFull within %d", refused, n, full+limit)
	}
}

// The cap has no configured upper bound: the headroom saturates instead of
// overflowing (2 x MaxInt64 would refuse every adopter seal).
func TestAdopterHeadroomSaturates(t *testing.T) {
	for _, tc := range []struct{ cap, open, want int64 }{
		{100, 0, 200}, {100, 150, 250},
		{math.MaxInt64, 0, math.MaxInt64}, {math.MaxInt64/2 + 1, 0, math.MaxInt64},
		{100, math.MaxInt64 - 50, math.MaxInt64},
	} {
		if got := adopterHeadroom(tc.cap, tc.open); got != tc.want {
			t.Fatalf("adopterHeadroom(%d, %d) = %d, want %d", tc.cap, tc.open, got, tc.want)
		}
	}
	dir := t.TempDir()
	rec := Record{AccountID: "a", RequestID: "r", Effect: EffectSettle}
	j, err := Open(Options{Dir: dir, Fsync: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := j.WriteEffect(rec); err != nil {
		t.Fatal(err)
	}
	_ = j.Close()
	a, err := Open(Options{Dir: dir, Fsync: true, Adopter: true, MaxTotalBytes: math.MaxInt64})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if err := a.WriteSeal(rec.Key(), SealSettled); err != nil {
		t.Fatalf("adopter seal with the largest cap: %v", err)
	}
	if res, err := a.Scan(); err != nil || len(res.Unsealed) != 0 {
		t.Fatalf("unsealed %d err %v, want the seal written", len(res.Unsealed), err)
	}
}

// A media admit the coordinator refused (every seal SealRefused) holds no
// hold and is not re-checked; one with any other seal of the same key, or a
// refused seal on a settle effect, still is.
func TestRevalidateSkipsRefusalSealedMediaAdmits(t *testing.T) {
	dir := t.TempDir()
	j, err := Open(Options{Dir: dir, Fsync: true})
	if err != nil {
		t.Fatal(err)
	}
	admit := func(id string) Record {
		return Record{AccountID: "a", RequestID: id, Effect: EffectMediaAdmit, MediaKind: "video", MediaModel: "m", MediaUnits: 1}
	}
	for _, w := range []struct {
		rec     Record
		results []string
	}{
		{admit("refused"), []string{SealRefused, SealRefused}},
		{admit("refused-then-created"), []string{SealRefused, SealSettled}},
		{admit("created"), []string{SealSettled}},
		{admit("created-then-refused"), []string{SealSettled, SealRefused}},
		{Record{AccountID: "a", RequestID: "settle", Effect: EffectSettle}, []string{SealRefused}},
	} {
		if err := j.WriteEffect(w.rec); err != nil {
			t.Fatal(err)
		}
		for _, r := range w.results {
			if err := j.WriteSeal(w.rec.Key(), r); err != nil {
				t.Fatal(err)
			}
		}
	}
	check := func(j *Journal, when string) {
		t.Helper()
		res, err := j.ScanWith(ScanOptions{Revalidate: true})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, r := range res.Revalidate {
			got = append(got, r.RequestID)
		}
		sort.Strings(got)
		if want := []string{"created", "created-then-refused", "refused-then-created", "settle"}; res.RevalidateTotal != 4 || !slices.Equal(got, want) {
			t.Fatalf("%s: revalidate %v (total %d), want %v", when, got, res.RevalidateTotal, want)
		}
	}
	check(j, "live index")
	if err := j.Close(); err != nil {
		t.Fatal(err)
	}
	a, err := Open(Options{Dir: dir, Fsync: true, Adopter: true})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	check(a, "reopened from disk")
}

// Reopening an adopted journal does not grant another cap of headroom over
// an earlier adopter's writes: the bound is the adopted instance's bytes
// plus one cap, across handles.
func TestAdopterHeadroomDoesNotGrowOnReopen(t *testing.T) {
	dir := t.TempDir()
	rec := Record{AccountID: "a", RequestID: "r", Effect: EffectSettle, TotalTokens: 3}
	j, err := Open(Options{Dir: dir, Fsync: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := j.WriteEffect(rec); err != nil {
		t.Fatal(err)
	}
	_ = j.Close()
	const limit = 4096
	fill := func() int64 {
		t.Helper()
		a, err := Open(Options{Dir: dir, Fsync: false, Adopter: true, MaxTotalBytes: limit})
		if err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		var refused error
		for i := 0; i < 200 && refused == nil; i++ {
			refused = a.WriteSeal(rec.Key(), SealSettled)
		}
		if !errors.Is(refused, ErrFull) {
			t.Fatalf("seals never refused: %v", refused)
		}
		a.mu.Lock()
		defer a.mu.Unlock()
		return a.totalBytes
	}
	first := fill()
	for i := 0; i < 3; i++ {
		if n := fill(); n > 2*limit || n > first+512 {
			t.Fatalf("reopen %d: %d bytes after the first handle stopped at %d (cap %d)", i+1, n, first, limit)
		}
	}
}

func adopterSegmentNames(t *testing.T, dir string) []string {
	t.Helper()
	names, err := ListAdopterSegments(dir)
	if err != nil {
		t.Fatal(err)
	}
	return names
}

// Seals in adopter segments that came with the journal (a blue/green peer
// sweep on the former primary wrote them) are re-checked like the
// instance's own; only the seals this adoption writes take an effect out.
// The handle never writes into an inherited segment, even one whose name it
// would mint itself.
func TestRevalidateRechecksInheritedAdopterSeals(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2027, 1, 2, 9, 0, 0, 0, time.UTC)
	clock := func() time.Time { return at }
	j, err := Open(Options{Dir: dir, Fsync: true, Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]Key{}
	for _, id := range []string{"swept", "own-sealed"} {
		rec := Record{AccountID: "a", RequestID: id, Effect: EffectSettle, TotalTokens: 3}
		if err := j.WriteEffect(rec); err != nil {
			t.Fatal(err)
		}
		keys[id] = rec.Key()
	}
	if err := j.WriteSeal(keys["own-sealed"], SealSettled); err != nil {
		t.Fatal(err)
	}
	_ = j.Close()
	// The peer sweep seals one effect in an adopter segment.
	at = at.Add(time.Minute)
	sweep, err := Open(Options{Dir: dir, Fsync: true, Now: clock, Adopter: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := sweep.WriteSeal(keys["swept"], SealSettled); err != nil {
		t.Fatal(err)
	}
	_ = sweep.Close()
	inherited := adopterSegmentNames(t, dir)
	if len(inherited) != 1 {
		t.Fatalf("setup: adopter segments %v, want one", inherited)
	}
	revalidate := func(a *Journal) []string {
		t.Helper()
		res, err := a.ScanWith(ScanOptions{Revalidate: true})
		if err != nil {
			t.Fatal(err)
		}
		out := []string{}
		for _, r := range res.Revalidate {
			out = append(out, r.RequestID)
		}
		sort.Strings(out)
		return out
	}

	// The adoption opens with the clock of the sweep: the first name it
	// would mint is the inherited segment's.
	a, err := Open(Options{Dir: dir, Fsync: true, Now: clock, Adopter: true, InheritedAdopterSegments: inherited})
	if err != nil {
		t.Fatal(err)
	}
	if got := revalidate(a); !slices.Equal(got, []string{"own-sealed", "swept"}) {
		t.Fatalf("Revalidate = %v, want the swept effect re-checked too", got)
	}
	if err := a.WriteSeal(keys["swept"], SealSettled); err != nil {
		t.Fatal(err)
	}
	if got := revalidate(a); !slices.Equal(got, []string{"own-sealed"}) {
		t.Fatalf("Revalidate after the adoption's own seal = %v, want only own-sealed", got)
	}
	_ = a.Close()
	if own := adopterSegmentNames(t, dir); len(own) != 2 || !slices.Contains(own, inherited[0]) {
		t.Fatalf("adopter segments %v: the adoption's seal must land in a segment of its own beside %s", own, inherited[0])
	}
	// Without the option every adopter segment is the reader's own (the
	// peer sweep's view), as before.
	b, err := Open(Options{Dir: dir, Fsync: true, Now: clock, Adopter: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := revalidate(b); !slices.Equal(got, []string{"own-sealed"}) {
		t.Fatalf("Revalidate without inherited segments = %v", got)
	}
	_ = b.Close()
	// An inherited name no longer on disk (pruned) is not minted again.
	at = at.Add(time.Hour)
	gone := strings.TrimSuffix(segmentName(at, os.Getpid()), segmentSuffix) + AdopterSegmentTag + segmentSuffix
	c, err := Open(Options{Dir: dir, Fsync: true, Now: clock, Adopter: true, InheritedAdopterSegments: append(inherited, gone)})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.WriteSeal(keys["own-sealed"], SealSettled); err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
	if _, err := os.Stat(filepath.Join(dir, gone)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the adoption wrote into the inherited name %s: %v", gone, err)
	}
}

// The adopter headroom counts inherited adopter segments like the
// instance's bytes: a journal a peer sweep filled past the cap still drains.
func TestAdopterHeadroomCountsInheritedAdopterSegments(t *testing.T) {
	dir := t.TempDir()
	rec := Record{AccountID: "a", RequestID: "r", Effect: EffectSettle, TotalTokens: 3}
	j, err := Open(Options{Dir: dir, Fsync: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := j.WriteEffect(rec); err != nil {
		t.Fatal(err)
	}
	_ = j.Close()
	const limit = 4096
	sweep, err := Open(Options{Dir: dir, Fsync: false, Adopter: true})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ { // about 3 x limit of seals
		if err := sweep.WriteSeal(rec.Key(), SealSettled); err != nil {
			t.Fatal(err)
		}
	}
	_ = sweep.Close()
	var total int64
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && !e.IsDir() {
			total += info.Size()
		}
	}
	if total <= 2*limit {
		t.Fatalf("setup: %d bytes, want more than twice the cap", total)
	}
	a, err := Open(Options{Dir: dir, Fsync: false, Adopter: true, MaxTotalBytes: limit, InheritedAdopterSegments: adopterSegmentNames(t, dir)})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	if a.adopterLimit != total+limit {
		t.Fatalf("adopter limit %d, want %d (all inherited bytes + one cap)", a.adopterLimit, total+limit)
	}
	if err := a.WriteSeal(rec.Key(), SealSettled); err != nil {
		t.Fatalf("adopter seal on a journal a peer sweep filled: %v", err)
	}
}
