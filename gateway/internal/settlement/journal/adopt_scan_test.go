package journal

import (
	"errors"
	"os"
	"slices"
	"sort"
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
