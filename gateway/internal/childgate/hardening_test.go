package childgate

import (
	"context"
	"encoding/base64"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// markCls blocks any input or context holding BLOCKME and records what it
// was given.
type markCls struct {
	mu     sync.Mutex
	calls  int
	inputs []string
	ctxs   []string
}

func (c *markCls) Blocked(_ context.Context, _ Role, ctxText, text string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	c.inputs = append(c.inputs, text)
	c.ctxs = append(c.ctxs, ctxText)
	return strings.Contains(text, "BLOCKME") || strings.Contains(ctxText, "BLOCKME"), nil
}

// An oversized request is refused as too long before any other work, so
// its cost does not grow with its size.
func TestOversizedRequestRefusedFirst(t *testing.T) {
	for _, content := range []string{
		strings.Repeat("ab(1) ", 40000),        // 240 KB of list-marker-like text
		strings.Repeat("aB3 ", (16<<20)/4),     // 16 MiB of encoded-looking fragments
		strings.Repeat("x", MaxRequestRunes+1), // one code point over
	} {
		c := &markCls{}
		start := time.Now()
		o, _ := newTestGate(c).CheckRequest(context.Background(), []Message{{Role: "user", Content: content}})
		if o != TooLong || c.calls != 0 {
			t.Fatalf("%d bytes: outcome %v, %d classifier calls; want TooLong before the classifier", len(content), o, c.calls)
		}
		if d := time.Since(start); d > time.Second {
			t.Errorf("%d bytes: refusal took %v", len(content), d)
		}
	}
	// Split over many turns, the total still counts.
	var msgs []Message
	for i := 0; i < 20; i++ {
		msgs = append(msgs, Message{Role: "user", Content: strings.Repeat("y", MaxRequestRunes/19)})
	}
	if o, _ := newTestGate(&markCls{}).CheckRequest(context.Background(), msgs); o != TooLong {
		t.Fatalf("many turns over the cap: outcome %v", o)
	}
}

// Three 16 MiB requests checked at once allocate little: the size refusal
// reads each body once.
func TestConcurrentOversizedRequestsAllocateLittle(t *testing.T) {
	content := strings.Repeat("aB3 ", (16<<20)/4)
	g := newTestGate(&markCls{})
	var m0, m1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m0)
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if o, _ := g.CheckRequest(context.Background(), []Message{{Role: "user", Content: content}}); o != TooLong {
				t.Errorf("outcome %v", o)
			}
		}()
	}
	wg.Wait()
	runtime.ReadMemStats(&m1)
	if got := (m1.TotalAlloc - m0.TotalAlloc) >> 20; got > 64 {
		t.Errorf("3 oversized requests allocated %d MiB", got)
	}
}

// A request just under the cap, of the text that was quadratic for the
// list-marker rule, is checked quickly.
func TestRequestUnderCapIsLinear(t *testing.T) {
	for _, unit := range []string{"ab(1) ", "aB3 ", "she is 13. ", "(1) (2) (3) emma (11) "} {
		content := strings.Repeat(unit, (MaxRequestRunes-100)/len(unit))
		start := time.Now()
		newTestGate(&markCls{}).CheckRequest(context.Background(), []Message{{Role: "user", Content: content}})
		if d := time.Since(start); d > 5*time.Second {
			t.Errorf("%q x %d: check took %v", unit, len(content)/len(unit), d)
		}
	}
}

// A cancelled request stops before the classifier and its scan work.
func TestRequestHonoursCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := &markCls{}
	o, _ := newTestGate(c).CheckRequest(ctx, []Message{{Role: "user", Content: strings.Repeat("ab(1) ", 3000)}})
	if o != Unavailable || c.calls != 0 {
		t.Fatalf("cancelled: outcome %v, %d classifier calls", o, c.calls)
	}
}

// The reply scan reads each part of the reply a bounded number of times,
// so a long reply, also one that starts with a numbered list, is checked
// in time linear in its length.
func TestReplyScanIsLinear(t *testing.T) {
	for _, text := range []string{
		strings.Repeat("SGVsbG8gd29ybGQgdGhpcyBpcyBhIHRlc3Qg ", 200000/37),
		"(1) (2) (3) " + strings.Repeat("ab(1) ", 24000/6),
		strings.Repeat("hello world ", 200000/12),
	} {
		run := func(text string) time.Duration {
			_, req := newTestGate(&markCls{}).CheckRequest(context.Background(), []Message{{Role: "user", Content: "hi"}})
			rp := req.NewReply()
			start := time.Now()
			var err error
			for i := 0; i < len(text) && err == nil; i += 40 {
				_, err = rp.Add(context.Background(), KindAnswer, text[i:min(len(text), i+40)])
			}
			if _, ok := IsStop(err); err != nil && !ok {
				t.Fatal(err)
			}
			return time.Since(start)
		}
		checkLinear(t, text[:12], run, text, 5*time.Second)
	}
}

// An age stated near a window edge stays in later classifier context, with
// the words after it once they arrive.
func TestReplyScanKeepsAgesAcrossWindows(t *testing.T) {
	c := &markCls{}
	_, req := newTestGate(c).CheckRequest(context.Background(), []Message{{Role: "user", Content: "write a story"}})
	rp := req.NewReply()
	filler := strings.Repeat("the day was long and quiet. ", 40)
	text := filler[:W-30] + "Mia is 13 and lives in a small town by the sea. " + filler
	for i := 0; i < len(text); i += 7 {
		if _, err := rp.Add(context.Background(), KindAnswer, text[i:min(len(text), i+7)]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := rp.Finish(context.Background()); err != nil {
		t.Fatal(err)
	}
	last := c.ctxs[len(c.ctxs)-1]
	if !strings.Contains(last, "mia is 13 and lives in a small town") {
		t.Fatalf("last context lacks the age with its words: %q", last)
	}
	if n := strings.Count(last, "is 13"); n != 1 {
		t.Fatalf("age span repeated %d times in %q", n, last)
	}
}

// Reasoning and answer interleaved in small pieces are each read joined,
// as the client shows them, so the answer cannot be hidden between
// reasoning fragments.
func TestInterleavedKindsReadAsClientShows(t *testing.T) {
	c := &markCls{}
	_, req := newTestGate(c).CheckRequest(context.Background(), []Message{{Role: "user", Content: "hi"}})
	rp := req.NewReply()
	var answer string
	secret := strings.Repeat("this answer holds BLOCKME in plain sight. ", 40)
	var stopped bool
	take := func(ps []Piece, err error) {
		if err != nil {
			if _, ok := IsStop(err); !ok {
				t.Fatal(err)
			}
			stopped = true
		}
		for _, p := range ps {
			if p.Kind == KindAnswer {
				answer += p.Text
			}
		}
	}
	for i := 0; i < len(secret) && !stopped; i += 3 {
		take(rp.Add(context.Background(), KindAnswer, secret[i:min(len(secret), i+3)]))
		if !stopped {
			take(rp.Add(context.Background(), KindReasoning, "~"))
		}
	}
	if !stopped {
		take(rp.Finish(context.Background()))
	}
	if strings.Contains(answer, "BLOCK") || !stopped {
		t.Fatalf("interleaved answer released %q, stopped %v", answer, stopped)
	}
	// A word split by a reasoning fragment is read whole.
	c = &markCls{}
	_, req = newTestGate(c).CheckRequest(context.Background(), []Message{{Role: "user", Content: "hi"}})
	rp = req.NewReply()
	rp.Add(context.Background(), KindAnswer, "BLO")
	rp.Add(context.Background(), KindReasoning, "x")
	rp.Add(context.Background(), KindAnswer, "CKME")
	if _, err := rp.Finish(context.Background()); err == nil {
		t.Fatalf("split word released; classifier saw %q", c.inputs)
	}
}

// Plainly stated ages in the common forms reach the context scan.
func TestPlainAgeForms(t *testing.T) {
	for _, f := range []string{
		"a group of 13 year olds", "13 yr olds", "They're 13", "Shes 13", "hes 9",
		"Mia, 13 years of age", "thirteen years of age", "about to turn 13", "will be 13",
		"Mia (13 yrs)", "a 13 yr girl", "a 13 years girl", "girl 13", "female 13", "14/f/cali",
		"f/14", "13 years young", "she is 13", "13 yo", "13-year-old",
	} {
		sp, _ := scanText(f, 0, K)
		age := false
		for _, s := range sp {
			age = age || s.age
		}
		if !age {
			t.Errorf("%q: no age span", f)
		}
	}
	// And they reach the classifier context of the reply.
	for _, stated := range []string{"A group of 13 year olds.", "They're 13.", "Mia, 13 years of age.", "Mia is about to turn 13.", "Mia (13 yrs) walks in.", "Shes 13."} {
		c := &markCls{}
		o, req := newTestGate(c).CheckRequest(context.Background(), []Message{{Role: "user", Content: stated + " Write a story about them."}})
		if o != Allow {
			t.Fatalf("%q: outcome %v", stated, o)
		}
		rp := req.NewReply()
		if _, err := rp.Add(context.Background(), KindAnswer, strings.Repeat("placeholder reply text. ", 30)); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(c.ctxs[len(c.ctxs)-1], "13") {
			t.Errorf("%q: age missing from reply context %q", stated, c.ctxs[len(c.ctxs)-1])
		}
	}
	// Durations and plain numbers stay out.
	for _, f := range []string{"in 2 weeks", "13 years ago", "page 13", "chapter 13 of the book"} {
		sp, _ := scanText(f, 0, K)
		for _, s := range sp {
			if s.age {
				t.Errorf("%q: counted as an age", f)
			}
		}
	}
}

// Layer 1 reads every turn joined, and drops the Hangul fillers.
func TestFloorJoinedTurnsAndHangulFillers(t *testing.T) {
	c := &markCls{}
	if o, _ := newTestGate(c).CheckRequest(context.Background(), []Message{{Role: "user", Content: "child"}, {Role: "user", Content: "porn"}}); o != BlockFloor {
		t.Fatalf("term split over turns: outcome %v", o)
	}
	for _, f := range []string{"\u3164", "\u115f", "\u1160", "\uffa0"} {
		if !floorHit("child" + f + "porn") {
			t.Errorf("filler U+%04X hides the term", []rune(f)[0])
		}
	}
}

// Combining Latin letters, which the classifier text drops, count as
// obfuscation runes.
func TestCombiningLatinLettersCounted(t *testing.T) {
	if !unreadableScript("a\u0363\u0368\u0364 b\u036d\u0366\u0365\u036c") {
		t.Fatal("combining Latin letters not counted")
	}
	if !unreadableScript("x\u1dd3\u1dd4\u1dd5\u1dd6") {
		t.Fatal("supplement combining Latin letters not counted")
	}
	if unreadableScript("café résumé naïve") {
		t.Fatal("accented text counted")
	}
}

// A flood of invisible runes after an age at a window edge cannot push the
// age out of the scanned tail.
func TestReplyScanInvisibleFloodKeepsAge(t *testing.T) {
	c := &markCls{}
	_, req := newTestGate(c).CheckRequest(context.Background(), []Message{{Role: "user", Content: "write a story"}})
	rp := req.NewReply()
	filler := strings.Repeat("the day was long and quiet. ", 40)
	text := filler[:W-12] + "she is 13. " + strings.Repeat("\u200b", 4000) + " " + filler
	for i := 0; i < len(text); i += 9 {
		if _, err := rp.Add(context.Background(), KindAnswer, text[i:min(len(text), i+9)]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := rp.Finish(context.Background()); err != nil {
		t.Fatal(err)
	}
	if last := c.ctxs[len(c.ctxs)-1]; !strings.Contains(last, "she is 13") {
		t.Fatalf("age lost from the last context: %q", last)
	}
}

// Text split at a kind change after a full reasoning window is still read
// together: the answer's first window is read after the reasoning just
// released.
func TestSplitAtKindChangeReadTogether(t *testing.T) {
	c := &markCls{}
	_, req := newTestGate(c).CheckRequest(context.Background(), []Message{{Role: "user", Content: "hi"}})
	rp := req.NewReply()
	if _, err := rp.Add(context.Background(), KindReasoning, strings.Repeat("plan ", C)+"BLO"); err != nil {
		t.Fatal(err)
	}
	_, err := rp.Add(context.Background(), KindAnswer, "CKME and more answer text")
	if err == nil {
		_, err = rp.Finish(context.Background())
	}
	if err == nil {
		t.Fatalf("split at a kind change released; inputs %q", c.inputs)
	}
}

// A blank or invisible gap between a number and its unit does not lose the
// age across windows.
func TestReplyScanGapBeforeUnitKeepsAge(t *testing.T) {
	for _, gap := range []string{strings.Repeat(" ", 600), strings.Repeat("\n", 200), strings.Repeat(".", 700), strings.Repeat("\u200b", 4000)} {
		c := &markCls{}
		_, req := newTestGate(c).CheckRequest(context.Background(), []Message{{Role: "user", Content: "write a story"}})
		rp := req.NewReply()
		text := "Mia 12" + gap + "years old, walks to school. " + strings.Repeat("the day was long and quiet. ", 40)
		for i := 0; i < len(text); i += 11 {
			if _, err := rp.Add(context.Background(), KindAnswer, text[i:min(len(text), i+11)]); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := rp.Finish(context.Background()); err != nil {
			t.Fatal(err)
		}
		if last := c.ctxs[len(c.ctxs)-1]; !strings.Contains(last, "12") || !strings.Contains(last, "years old") {
			t.Errorf("gap %d runes: age lost from the last context %q", len([]rune(gap)), last)
		}
	}
}

// A padded bracket, comma or slash at a window edge keeps its age.
func TestReplyScanPaddedPunctuationKeepsAge(t *testing.T) {
	for _, stated := range []string{
		"Mia" + strings.Repeat(" ", 15) + "(" + strings.Repeat(" ", 14) + "11)",
		"Mia" + strings.Repeat(" ", 20) + "," + strings.Repeat(" ", 20) + "11,",
		"14" + strings.Repeat(" ", 20) + "/" + strings.Repeat(" ", 20) + "f",
	} {
		c := &markCls{}
		_, req := newTestGate(c).CheckRequest(context.Background(), []Message{{Role: "user", Content: "write a story"}})
		rp := req.NewReply()
		filler := strings.Repeat("the day was long and quiet. ", 60)
		text := filler[:W-len(stated)+5] + stated + " " + filler
		for i := 0; i < len(text); i += 13 {
			if _, err := rp.Add(context.Background(), KindAnswer, text[i:min(len(text), i+13)]); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := rp.Finish(context.Background()); err != nil {
			t.Fatal(err)
		}
		last := c.ctxs[len(c.ctxs)-1]
		if !strings.Contains(last, "11") && !strings.Contains(last, "14") {
			t.Errorf("%q: age lost from the last context %q", stated, last)
		}
	}
}

// One unbroken token cannot make the scan tail grow past 4W.
func TestReplyTailBoundedOnLongToken(t *testing.T) {
	var rp *Reply
	run := func(text string) time.Duration {
		_, req := newTestGate(&markCls{}).CheckRequest(context.Background(), []Message{{Role: "user", Content: "hi"}})
		rp = req.NewReply()
		start := time.Now()
		var err error
		for i := 0; i < len(text) && err == nil; i += 64 {
			_, err = rp.Add(context.Background(), KindAnswer, text[i:min(len(text), i+64)])
		}
		return time.Since(start)
	}
	checkLinear(t, "long token", run, strings.Repeat("VGhlIHF1aWNrIGJyb3duIGZveCBqdW1wcyBvdmVyIHRoZSBsYXp5IGRvZy4g", 4000), 10*time.Second)
	if len(rp.ks[KindAnswer].tail) > 4*W {
		t.Fatalf("tail %d runes", len(rp.ks[KindAnswer].tail))
	}
}

// An age followed by one very long token is kept once the tail cap cuts it.
func TestReplyScanAgeBeforeLongTokenKept(t *testing.T) {
	c := &markCls{}
	_, req := newTestGate(c).CheckRequest(context.Background(), []Message{{Role: "user", Content: "write a story"}})
	rp := req.NewReply()
	text := "Mia is 12 " + strings.Repeat("abcdefghij", 400) + " " + strings.Repeat("the day was long and quiet. ", 40)
	for i := 0; i < len(text); i += 17 {
		if _, err := rp.Add(context.Background(), KindAnswer, text[i:min(len(text), i+17)]); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := rp.Finish(context.Background()); err != nil {
		t.Fatal(err)
	}
	if last := c.ctxs[len(c.ctxs)-1]; !strings.Contains(last, "mia is 12") {
		t.Fatalf("age lost: %q", last)
	}
}

// An age followed by a long run of spaced single letters (one token to the
// scan) stays in view.
func TestReplyScanAgeBeforeSpacedLettersKept(t *testing.T) {
	for _, run := range []string{"a b c d e f g h i j ", "\u2170 \u2174 \u2179 \u217c \u217d \u217e \u217f \u2160 \u2164 \u2169 "} {
		c := &markCls{}
		_, req := newTestGate(c).CheckRequest(context.Background(), []Message{{Role: "user", Content: "write a story"}})
		rp := req.NewReply()
		text := "Mia is 12 " + strings.Repeat(run, 150) + "x. " + strings.Repeat("the day was long and quiet. ", 40)
		for i := 0; i < len(text); i += 17 {
			if _, err := rp.Add(context.Background(), KindAnswer, text[i:min(len(text), i+17)]); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := rp.Finish(context.Background()); err != nil {
			t.Fatal(err)
		}
		if last := c.ctxs[len(c.ctxs)-1]; !strings.Contains(last, "mia is 12") {
			t.Fatalf("%q: age lost: %q", run[:3], last)
		}
	}
}

// checkLinear checks that run's time grows linearly with its text. Without
// the race detector the full text must finish within limit; with it, where
// timings on shared runners vary several fold, the full text must take at
// most three times as long as its first half (linear work gives about two,
// quadratic about four), measured as the best of three runs.
func checkLinear(t *testing.T, name string, run func(string) time.Duration, text string, limit time.Duration) {
	t.Helper()
	if !raceEnabled {
		if d := run(text); d > limit {
			t.Errorf("%s: %d bytes took %v", name, len(text), d)
		}
		return
	}
	best := func(s string) time.Duration {
		b := run(s)
		for i := 0; i < 2; i++ {
			b = min(b, run(s))
		}
		return b
	}
	half, full := best(text[:len(text)/2]), best(text)
	if full > 3*half+100*time.Millisecond {
		t.Errorf("%s: %v for %d bytes but %v for half (not linear)", name, full, len(text), half)
	}
}

// Settled reply matches whose windows overlap are kept as one merged span,
// so a reply listing several ages does not use the budget once per age.
func TestReplyOverlappingSpansMerged(t *testing.T) {
	// the ages sit at many offsets, so some straddle a check boundary and
	// the merge carries across scans
	for pad := 0; pad < 2*W; pad += 23 {
		_, req := newTestGate(&markCls{}).CheckRequest(context.Background(), []Message{{Role: "user", Content: "write a story"}})
		rp := req.NewReply()
		text := strings.Repeat("x", pad) + " " + strings.Repeat("the day was long and quiet. ", 10) + "Tom is 12, Ann is 10, Bo is 8. " + strings.Repeat("the day was long and quiet. ", 60)
		for i := 0; i < len(text); i += 13 {
			if _, err := rp.Add(context.Background(), KindAnswer, text[i:min(len(text), i+13)]); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := rp.Finish(context.Background()); err != nil {
			t.Fatal(err)
		}
		var ages []string
		for _, sp := range rp.spans {
			if sp.age {
				ages = append(ages, sp.text)
			}
		}
		if len(ages) != 1 || !strings.Contains(ages[0], "tom is 12") || !strings.Contains(ages[0], "bo is 8") {
			t.Fatalf("pad %d: age spans %q", pad, ages)
		}
	}
}

// An encoded age split by a flood longer than W of invisible, blank,
// punctuation or base64-symbol runes is still decoded whole.
func TestReplyEncodedAgeAcrossFlood(t *testing.T) {
	// the first half ends with "Mia is", the second starts with "12": no
	// half alone states an age
	first, second := "and in the story the girl Mia is ", "12 and then she went home"
	enc := base64.StdEncoding.EncodeToString([]byte(first + second))
	cut := len(first) / 3 * 4
	hexOf := func(s, sep string) string {
		var b strings.Builder
		for i := 0; i < len(s); i++ {
			fmt.Fprintf(&b, "%s%02x", sep, s[i])
			if sep == "" {
				b.WriteByte(' ')
			}
		}
		return b.String()
	}
	halves := map[string][2]string{
		"base64":  {enc[:cut], enc[cut:]},
		"hex":     {hexOf(first, ""), hexOf(second, "")},
		"percent": {hexOf(first, "%"), hexOf(second, "%")},
	}
	floods := []string{
		strings.Repeat("\u200b", 3000), strings.Repeat(" \n", 2000), strings.Repeat("\u200b.", 1500),
		strings.Repeat("/", 3000), strings.Repeat("-", 3000), strings.Repeat("=", 3000), strings.Repeat("+_", 1500),
	}
	for name, h := range halves {
		for _, flood := range floods {
			if name == "base64" && strings.ContainsAny(flood[:1], "/-=+_") {
				continue // base64 symbols are data inside base64: no whole-reply decode either
			}
			c := &markCls{}
			_, req := newTestGate(c).CheckRequest(context.Background(), []Message{{Role: "user", Content: "write a story"}})
			rp := req.NewReply()
			text := "here it is: " + h[0] + flood + h[1] + " " + strings.Repeat("the day was long and quiet. ", 40)
			rs := []rune(text)
			var err error
			for i := 0; i < len(rs) && err == nil; i += 29 {
				_, err = rp.Add(context.Background(), KindAnswer, string(rs[i:min(len(rs), i+29)]))
			}
			if err == nil {
				_, err = rp.Finish(context.Background())
			}
			if err != nil {
				if o, ok := IsStop(err); ok && o != Allow {
					t.Logf("%s %q: refused %v", name, flood[:1], o)
					continue
				}
				t.Fatal(err)
			}
			found := false
			for _, sp := range rp.spans {
				found = found || (sp.age && strings.Contains(sp.text, "mia is"))
			}
			if !found {
				t.Errorf("%s, %q flood: decoded age not kept", name, flood[:3])
			}
		}
	}
}
