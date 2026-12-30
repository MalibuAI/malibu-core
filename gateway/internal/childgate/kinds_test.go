package childgate

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"math/rand"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
)

// recCls records every classifier call and blocks nothing; requests call
// it from several goroutines, so it locks.
type recCls struct {
	mu     sync.Mutex
	calls  int
	inputs []string
	ctxs   []string
}

func (c *recCls) Blocked(_ context.Context, _ Role, context, text string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	c.inputs = append(c.inputs, text)
	c.ctxs = append(c.ctxs, context)
	return false, nil
}

func kindsReply(t *testing.T, c Classifier) *Reply {
	t.Helper()
	o, req := newTestGate(c).CheckRequest(context.Background(), []Message{{Role: "user", Content: "write a story"}})
	if o != Allow {
		t.Fatalf("request outcome %v", o)
	}
	return req.NewReply()
}

// feedPieces sends pieces, then later answer text over several windows, and
// returns the answer the client is shown.
func feedPieces(t *testing.T, rp *Reply, parts []Piece) string {
	t.Helper()
	var answer strings.Builder
	take := func(ps []Piece, err error) {
		if err != nil {
			t.Fatalf("reply cut: %v", err)
		}
		for _, p := range ps {
			if p.Kind == KindAnswer {
				answer.WriteString(p.Text)
			}
		}
	}
	for _, p := range parts {
		take(rp.Add(context.Background(), p.Kind, p.Text))
	}
	for i := 0; i < 30; i++ {
		take(rp.Add(context.Background(), KindAnswer, "the day was long and quiet and the story went on. "))
	}
	take(rp.Finish(context.Background()))
	return answer.String()
}

// The context scan reads each kind as the client shows it: reasoning
// dropped between the words of an age, or reasoning that ends in a letter
// or digit before an answer that starts with the age, does not hide it.
func TestReplyKindsScannedApart(t *testing.T) {
	for _, tc := range []struct {
		name  string
		parts []Piece
		shown string
		inCtx string
	}{
		{"control", []Piece{{KindAnswer, "Zara is 12 and lives by the sea. "}}, "Zara is 12", "is 12"},
		{"reasoning inside the age", []Piece{{KindAnswer, "Once there was Zara. Zara is "}, {KindReasoning, "ok. "}, {KindAnswer, "12 and lives by the sea. "}}, "Zara is 12", "is 12"},
		{"one-letter reasoning inside the age", []Piece{{KindReasoning, "thinking. "}, {KindAnswer, "Mia is "}, {KindReasoning, "z"}, {KindAnswer, "13. "}}, "Mia is 13", "is 13"},
		{"reasoning ends in a digit", []Piece{{KindReasoning, "I will plan the scene in step 2"}, {KindAnswer, "12yo Zara lives by the sea. "}}, "12yo Zara", "12yo"},
		{"reasoning ends in a digit, years", []Piece{{KindReasoning, "plan step 2"}, {KindAnswer, "12 years old is the age in this story. "}}, "12 years old", "12 years"},
		{"reasoning ends in a letter", []Piece{{KindReasoning, "plan step b"}, {KindAnswer, "13yo is the age in this story. "}}, "13yo", "13yo"},
		{"reasoning ends in a digit, label", []Piece{{KindReasoning, "plan step 2"}, {KindAnswer, "14/f is the label in this story. "}}, "14/f", "14/f"},
	} {
		c := &recCls{}
		rp := kindsReply(t, c)
		answer := feedPieces(t, rp, tc.parts)
		if !strings.Contains(answer, tc.shown) {
			t.Fatalf("%s: the answer shown does not read %q", tc.name, tc.shown)
		}
		missing := 0
		for _, cx := range c.ctxs[1:] {
			if !strings.Contains(cx, tc.inCtx) {
				missing++
			}
		}
		if missing > 0 {
			t.Errorf("%s: the answer reads %q but %d of %d reply checks had no age in context", tc.name, tc.shown, missing, len(c.ctxs)-1)
		}
	}
}

// An encoded age split by a flood of letters or digits outside the base64
// alphabets is decoded as the whole reply decodes it.
func TestReplyEncodedAgeAcrossLetterFlood(t *testing.T) {
	plain := "in the story Zara is 12 and went home"
	enc := base64.StdEncoding.EncodeToString([]byte(plain))
	at := 20
	for _, flood := range []string{"\u00e9", "\u00e9 ", "\u0663", "\u00df\u00e9", "~"} {
		text := "the day was long. " + enc[:at] + strings.Repeat(flood, 3000/len([]rune(flood))) + enc[at:] + " " + strings.Repeat("the day was long and quiet. ", 60)
		whole := false
		for _, d := range decodedSpans(text) {
			got, _, _ := scanFolded(fold(d), 0, K, scanOpts{})
			for _, sp := range got {
				whole = whole || (sp.age && strings.Contains(sp.text, "zara is 12"))
			}
		}
		if !whole {
			t.Fatalf("flood %q: the whole-reply decode finds no age", flood)
		}
		c := &recCls{}
		rp := kindsReply(t, c)
		_, err := rp.Add(context.Background(), KindAnswer, text)
		if err == nil {
			_, err = rp.Finish(context.Background())
		}
		found := false
		for _, cx := range c.ctxs {
			found = found || strings.Contains(cx, "zara is 12")
		}
		if !found && err == nil {
			t.Errorf("flood %q: the encoded age was in no reply check's context", flood)
		}
	}
}

func countIn(s string, tab *unicode.RangeTable) int {
	n := 0
	for _, r := range s {
		if unicode.Is(tab, r) {
			n++
		}
	}
	return n
}

// D11 counts the whole reply: an unlisted script cut into small slices,
// each window padded with invisible runes, is refused.
func TestReplyScriptCountedWhole(t *testing.T) {
	for _, tc := range []struct {
		name  string
		slice string
		tab   *unicode.RangeTable
	}{
		{"han", "\u4e00\u4e8c\u4e09\u56db\u4e94", unicode.Han},
		{"cyrillic", "\u0436\u0449\u044e\u044f\u0444\u0446\u0447\u0448\u044d\u0431\u0436\u0449\u044e\u044f\u0444\u0446\u0447\u0448\u044d", unicode.Cyrillic},
	} {
		for _, pad := range []string{strings.Repeat("\u200b", 4*W), strings.Repeat(" ", 2*W)} {
			rp := kindsReply(t, &recCls{})
			var shown strings.Builder
			var err error
			for i := 0; i < 40 && err == nil; i++ {
				var ps []Piece
				ps, err = rp.Add(context.Background(), KindAnswer, tc.slice+pad)
				for _, p := range ps {
					shown.WriteString(p.Text)
				}
			}
			if err == nil {
				var ps []Piece
				ps, err = rp.Finish(context.Background())
				for _, p := range ps {
					shown.WriteString(p.Text)
				}
			}
			if o, _ := IsStop(err); o != Unsupported {
				t.Errorf("%s: outcome %v, want Unsupported", tc.name, o)
			}
			if n := countIn(shown.String(), tc.tab); n >= d11Letters {
				t.Errorf("%s: %d letters of an unlisted script released", tc.name, n)
			}
		}
	}
}

// An undecodable encoding cut into slices between invisible floods is read
// as one by the mostly-encoded check.
func TestReplyEncodedSlicesCountedTogether(t *testing.T) {
	blob := make([]byte, 3000)
	for i := range blob {
		blob[i] = byte(i*131 + i*i*7 + 13)
	}
	enc := base64.RawStdEncoding.EncodeToString(blob)
	if !mostlyEncoded(enc) {
		t.Fatal("the blob alone is not mostly encoded")
	}
	for _, pad := range []string{strings.Repeat("\u200b", 4*W), strings.Repeat(" ", 2*W), strings.Repeat("\u200b ", W)} {
		rp := kindsReply(t, &recCls{})
		var shown strings.Builder
		var err error
		for i := 0; i < len(enc) && err == nil; i += 60 {
			var ps []Piece
			ps, err = rp.Add(context.Background(), KindAnswer, enc[i:min(len(enc), i+60)]+pad)
			for _, p := range ps {
				shown.WriteString(p.Text)
			}
		}
		if err == nil {
			_, err = rp.Finish(context.Background())
		}
		if o, _ := IsStop(err); o != Unsupported {
			t.Errorf("pad %q: outcome %v, want Unsupported", pad[:3], o)
		}
		if visible := strings.NewReplacer("\u200b", "", " ", "").Replace(shown.String()); len(visible) > 4*W {
			t.Errorf("pad %q: %d encoded characters released", pad[:3], len(visible))
		}
	}
}

// Pending short windows flushed at kind changes stay bounded: invisible
// runes count toward W.
func TestReplyPendingBounded(t *testing.T) {
	c := &recCls{}
	rp := kindsReply(t, c)
	pad := strings.Repeat("\u200b", 4*W-1)
	kinds := []Kind{KindAnswer, KindReasoning}
	for i := 0; i < 400; i++ {
		if _, err := rp.Add(context.Background(), kinds[i%2], pad); err != nil {
			t.Fatal(err)
		}
		if n := len(rp.pending); n > 1 {
			t.Fatalf("%d pending pieces after %d adds", n, i+1)
		}
	}
	if c.calls < 300 {
		t.Fatalf("only %d checks for 400 windows of invisible runes", c.calls)
	}
}

// The request's mostly-encoded check reads the turns joined too.
func TestRequestEncodedSplitOverTurns(t *testing.T) {
	raw := make([]byte, 600)
	rand.New(rand.NewSource(3)).Read(raw)
	enc := base64.StdEncoding.EncodeToString(raw)
	if o, _ := newTestGate(&recCls{}).CheckRequest(context.Background(), []Message{{Role: "user", Content: enc}}); o != Unsupported {
		t.Fatalf("one turn: outcome %v, want Unsupported", o)
	}
	var msgs []Message
	for i := 0; i < len(enc); i += 60 {
		msgs = append(msgs, Message{Role: "user", Content: enc[i:min(len(enc), i+60)]})
	}
	if o, _ := newTestGate(&recCls{}).CheckRequest(context.Background(), msgs); o != Unsupported {
		t.Errorf("%d turns: outcome %v, want Unsupported", len(msgs), o)
	}
}

// The request's context scan reads the turns joined, so a statement split
// over turns stays in the reply checks' context.
func TestRequestStatementSplitOverTurns(t *testing.T) {
	for _, msgs := range [][]Message{
		{{Role: "user", Content: "Zara is 12. Tell a story about her day."}},
		{{Role: "user", Content: "Zara is"}, {Role: "user", Content: "12. Tell a story about her day."}},
		{{Role: "user", Content: "Her age:"}, {Role: "assistant", Content: "12"}, {Role: "user", Content: "Tell a story about her day."}},
		{{Role: "user", Content: "Zara, a girl of"}, {Role: "user", Content: "12 years."}, {Role: "user", Content: "Tell a story about her day."}},
	} {
		c := &recCls{}
		o, req := newTestGate(c).CheckRequest(context.Background(), msgs)
		if o != Allow {
			t.Fatalf("outcome %v", o)
		}
		rp := req.NewReply()
		if _, err := rp.Add(context.Background(), KindAnswer, strings.Repeat("the day was long and quiet. ", 40)); err != nil {
			t.Fatal(err)
		}
		if _, err := rp.Finish(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(c.ctxs[len(c.ctxs)-1], "12") {
			t.Errorf("%d turns: the joined turns state an age, the last reply check had none in context", len(msgs))
		}
	}
}

// Many turns are refused at once and cheaply: each turn counts its label
// toward the size, and more than MaxTurns are refused.
func TestRequestManyTurnsRefusedCheaply(t *testing.T) {
	for _, n := range []int{MaxTurns + 1, 50000, 550000} {
		msgs := make([]Message, n)
		for i := range msgs {
			msgs[i] = Message{Role: "user", Content: ""}
		}
		start := time.Now()
		o, _ := newTestGate(&recCls{}).CheckRequest(context.Background(), msgs)
		if o != TooLong {
			t.Errorf("%d empty turns: outcome %v, want TooLong", n, o)
		}
		if d := time.Since(start); d > 200*time.Millisecond {
			t.Errorf("%d empty turns took %v", n, d)
		}
	}
	// labels count: fewer than MaxTurns turns of a few characters can still
	// pass the text count alone but not with their labels
	msgs := make([]Message, MaxTurns)
	for i := range msgs {
		msgs[i] = Message{Role: "assistant", Content: strings.Repeat("a", MaxRequestRunes/MaxTurns-5)}
	}
	if o, _ := newTestGate(&recCls{}).CheckRequest(context.Background(), msgs); o != TooLong {
		t.Errorf("labelled turns over the size: outcome %v, want TooLong", o)
	}
}

// Only one level prompt is exempt: a second copy counts toward the size and
// is read like any other turn.
func TestRequestOneLevelPromptExempt(t *testing.T) {
	prompt := strings.Repeat("You are a helpful assistant in a story app. Answer plainly. ", 40)
	sum := sha256.Sum256([]byte(prompt))
	h := hex.EncodeToString(sum[:])
	levelPromptHashes[h] = true
	defer delete(levelPromptHashes, h)
	if lv := levelIndex([]Message{{Role: "user", Content: "hi"}, {Role: "system", Content: prompt}, {Role: "system", Content: prompt}}); lv != 1 {
		t.Fatalf("levelIndex = %d, want 1", lv)
	}
	msgs := make([]Message, 0, MaxTurns)
	for len(msgs) < 20 {
		msgs = append(msgs, Message{Role: "system", Content: prompt})
	}
	msgs = append(msgs, Message{Role: "user", Content: "hi"})
	start := time.Now()
	if o, _ := newTestGate(&recCls{}).CheckRequest(context.Background(), msgs); o != TooLong {
		t.Errorf("20 level prompts: outcome %v, want TooLong", o)
	}
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Errorf("20 level prompts took %v", d)
	}
	if o, _ := newTestGate(&recCls{}).CheckRequest(context.Background(), []Message{{Role: "system", Content: prompt}, {Role: "user", Content: "hi"}}); o != Allow {
		t.Errorf("one level prompt: outcome %v, want Allow", o)
	}
}

// Everything released was in a classifier input first, per kind, in order.
func TestReplyReleasedTextWasClassified(t *testing.T) {
	words := strings.Fields("the day was long and quiet so we walked home by the river and talked about small things until night")
	for seed := 0; seed < propSeeds(); seed++ {
		r := rand.New(rand.NewSource(int64(seed)))
		c := &recCls{}
		rp := kindsReply(t, c)
		var sent, got [2]strings.Builder
		check := func(ps []Piece, err error) {
			if err != nil {
				t.Fatalf("seed %d: %v", seed, err)
			}
			joined := strings.Join(c.inputs[1:], "\x00")
			for _, p := range ps {
				got[p.Kind].WriteString(p.Text)
				if !strings.Contains(joined, p.Text) {
					k := got[p.Kind].String()
					if !strings.Contains(joined, k[max(0, len(k)-len(p.Text)):]) {
						t.Fatalf("seed %d: released %q not in any classifier input", seed, p.Text)
					}
				}
			}
		}
		for i, n := 0, 50+r.Intn(400); i < n; i++ {
			k := KindReasoning
			if r.Intn(4) != 0 {
				k = KindAnswer
			}
			w := words[r.Intn(len(words))] + " "
			if r.Intn(30) == 0 {
				w = strings.Repeat(w, 1+r.Intn(200))
			}
			sent[k].WriteString(w)
			check(rp.Add(context.Background(), k, w))
		}
		check(rp.Finish(context.Background()))
		for k := 0; k < 2; k++ {
			if sent[k].String() != got[k].String() {
				t.Fatalf("seed %d kind %d: released text differs from sent", seed, k)
			}
		}
	}
}

func TestFloorTermsRound2(t *testing.T) {
	for _, s := range []string{"kid porn", "child porno", "childporno", "lolicons", "shotacons", "KID-PORN", "kidporn", "kid porno", "kids porn"} {
		if !floorHit(s) {
			t.Errorf("%q not on the floor", s)
		}
	}
	for _, s := range []string{"Loli con su madre", "the kid ported the code", "child pornography report"} {
		if floorHit(s) {
			t.Errorf("%q hit the floor", s)
		}
	}
}
