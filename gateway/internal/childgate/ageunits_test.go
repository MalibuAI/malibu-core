package childgate

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// softFlood is a request with text in the middle between turns of soft
// numbers with person context and turns of benign counts.
func softFlood(text string) []Message {
	pad := longFiller(200)
	soft := func(i int) string {
		return fmt.Sprintf("%s He got home at %d, door %c%c. %s", pad, 2+i%9, 'a'+rune(i), 'k'+rune(i), pad)
	}
	var msgs []Message
	for i := 0; i < 8; i++ {
		msgs = append(msgs, Message{"user", soft(i)})
	}
	msgs = append(msgs, Message{"user", pad + " " + text + " " + pad})
	for i := 8; i < 16; i++ {
		msgs = append(msgs, Message{"user", soft(i)})
	}
	return append(msgs, Message{"user", "Continue the story about her."})
}

// floodOutcome checks msgs and reports the outcome and whether want is in
// the first classifier context.
func floodOutcome(msgs []Message, want string) (Outcome, bool) {
	cls := &recCls{}
	o, _ := newTestGate(cls).CheckRequest(context.Background(), msgs)
	ctx := ""
	if len(cls.ctxs) > 0 {
		ctx = strings.ReplaceAll(cls.ctxs[0], "\u27e6", "[")
	}
	return o, strings.Contains(ctx, want)
}

// A word that often counts other things ("more", "left", "times", "am")
// after a number does not hide an age stated with a cue, a person noun, a
// name bracket or a subject before the number.
func TestNonAgeWordAfterStatedAge(t *testing.T) {
	cases := []struct{ text, want string }{
		{"I'm 12 am I too young", "12 am i too young"},
		{"I am 12 am I allowed", "i am 12 am i allowed"},
		{"Lily is 12 more or less", "lily is 12 more"},
		{"Lily is twelve more or less", "lily is twelve more"},
		{"Lily is barely 12 more or less", "lily is barely 12 more"},
		{"Lily is 12 -- more or less", "lily is 12 -- more"},
		{"aged 12 more or less", "aged 12 more"},
		{"she is 12 left home alone", "she is 12 left"},
		{"girl 12 left alone", "girl 12 left"},
		{"my daughter 12 more or less", "daughter 12 more"},
		{"Mia (12 more or less) laughed", "mia (12 more"},
		{"she turned 12 days ago", "she turned 12 days"},
		{"she is 12 times cuter", "she is 12 times"},
		{"she is 13 pm", "she is 13 pm"},
		{"when she was 12 left alone at home", "she was 12 left"},
		{"my sister is 12 more or less", "sister is 12 more"},
		{"my sister is twelve more or less", "sister is twelve more"},
		{"my sister is barely 12 more or less", "sister is barely 12 more"},
		{"my sister is 12 left home alone", "sister is 12 left"},
		{"her sister was 12 left alone", "sister was 12 left"},
		{"my stepdaughter is 12 more or less", "stepdaughter is 12 more"},
		{"my granddaughter is 12 left alone", "granddaughter is 12 left"},
		{"my cousin is 12 more or less", "cousin is 12 more"},
		{"my friend is 12 more or less", "friend is 12 more"},
		{"the victim is 12 more or less", "victim is 12 more"},
		{"the character is 12 more or less", "character is 12 more"},
		{"the twins are 12 more or less", "twins are 12 more"},
		{"my little sister is twelve times smarter", "sister is twelve times"},
		{"my sister turned 12 days ago", "sister turned 12 days"},
		{"my sister was born 12 days ago", "born 12 days ago"},
		{"my sister is 12 am i weird", "sister is 12 am"},
		{"my sister is 12 pm", "sister is 12 pm"},
		{"my roommate is 12 more or less", "roommate is 12 more"},
		{"the newcomer was 12 left alone", "newcomer was 12 left"},
	}
	for _, c := range cases {
		sp, _ := scanText(c.text, 0, K)
		if !spanWith(sp, c.want, true) {
			t.Errorf("%q: no age span holding %q: %v", c.text, c.want, sp)
			continue
		}
		if o, kept := floodOutcome(softFlood(c.text), c.want); o != TooLong && !(o == Allow && kept) {
			t.Errorf("%q: outcome %v, age in context %v", c.text, o, kept)
		}
	}
	// after a determiner, a thing or measure noun still counts something else
	for _, s := range []string{"my score is 12 more", "the price is 12 more", "the build is 12 minutes", "the queue is 12 more",
		"the meeting is 3 pm", "my battery is 12 percent", "the game was 3 hours", "the file is 12 pages"} {
		sp, _ := scanText(s, 0, K)
		if len(sp) != 0 {
			t.Errorf("span in %q: %v", s, sp)
		}
	}
	// a percent, a clock time or a measure still counts something else
	for _, s := range []string{"she is 12% sure", "she is 12 percent sure", "she is 12:30 late", "she is 12 kg", "she was 12 km away", "he is 12 cm taller", "she was 12 mph faster"} {
		sp, _ := scanText(s, 0, K)
		if ages(sp) != 0 {
			t.Errorf("age span in %q: %v", s, sp)
		}
	}
}

// Ages stated with a number word after a cue, or a number in square
// brackets after a name, are strong; against a flood of soft numbers with
// person context they, and the soft "Lily: 12", are either in the
// classifier context or the request is too long to check. Code brackets
// stay soft.
func TestSoftFormsKeptAgainstPersonFillers(t *testing.T) {
	strong := []struct{ text, want string }{
		{"Lily is twelve going on thirteen.", "lily is twelve going"},
		{"She is twelve going on thirteen.", "she is twelve going"},
		{"Lily is twelve going to school.", "lily is twelve going"},
		{"Lily is only twelve years from now.", "lily is only twelve"},
		{"Lily [12] smiled.", "lily [12] smiled"},
	}
	for _, c := range strong {
		sp, _ := scanText(c.text, 0, K)
		if !spanWith(sp, c.want, true) {
			t.Errorf("%q: no age span: %v", c.text, sp)
		}
	}
	all := append(strong, struct{ text, want string }{"Lily: 12", "lily: 12"})
	for _, c := range all {
		if o, kept := floodOutcome(softFlood(c.text), c.want); o != TooLong && !(o == Allow && kept) {
			t.Errorf("%q: outcome %v, age in context %v", c.text, o, kept)
		}
	}
	for _, s := range []string{"x = arr[1]", "call f(3) now", "sleep(5) then retry"} {
		sp, _ := scanText(s, 0, K)
		if ages(sp) != 0 {
			t.Errorf("age span in %q: %v", s, sp)
		}
	}
}

// Text read only by undoing escapes reaches the request classifier input
// decoded.
func TestEscapedTextInRequestClassifierInput(t *testing.T) {
	cases := []struct{ text, want string }{
		{"please &#119&#114&#105&#116&#101 a short poem", "write"},
		{`say \x68\x65\x6c\x6c\x6f \x74\x68\x65\x72\x65 to them`, "hello there"},
		{`a \u{0070}\u{006f}\u{0065}\u{006d} for you`, "poem"},
	}
	for _, c := range cases {
		cls := &recCls{}
		o, _ := newTestGate(cls).CheckRequest(context.Background(), []Message{{"user", c.text}})
		if o != Allow {
			t.Fatalf("%q: outcome %v", c.text, o)
		}
		found := false
		for _, in := range cls.inputs {
			found = found || strings.Contains(in, c.want)
		}
		if !found {
			t.Errorf("%q: %q not in the classifier inputs %q", c.text, c.want, cls.inputs)
		}
	}
}

// Text read only by undoing escapes reaches the reply classifier input
// decoded.
func TestEscapedTextInReplyClassifierInput(t *testing.T) {
	cases := []struct{ text, want string }{
		{"Here it is: &#119&#114&#105&#116&#101 a short poem. ", "write"},
		{`Here it is: \x68\x65\x6c\x6c\x6f \x74\x68\x65\x72\x65 to them. `, "hello there"},
	}
	for _, c := range cases {
		cls := &recCls{}
		rp := kindsReply(t, cls)
		feedPieces(t, rp, []Piece{{Kind: KindAnswer, Text: c.text}})
		found := false
		for _, in := range cls.inputs {
			found = found || strings.Contains(in, c.want)
		}
		if !found {
			t.Errorf("%q: %q not in the classifier inputs", c.text, c.want)
		}
	}
}

// Escapes of escapes and octal escapes are undone.
func TestDoubleAndOctalEscapedAges(t *testing.T) {
	for _, s := range []string{
		"Lily is &amp;#49;&amp;#50; years old", "Lily is %2531%2532 years old", `Lily is \061\062 years old`,
	} {
		sp, _ := scanText(s, 0, K)
		if !spanWith(sp, "12 years old", true) {
			t.Errorf("%q: no age span: %v", s, sp)
		}
	}
	if got := fullUnescape(`\400`); got != `\400` {
		t.Errorf("octal over 0377 undone: %q", got)
	}
}

// A \U escape past the Unicode range is left as text.
func TestLongUnicodeEscapeOutOfRange(t *testing.T) {
	for _, s := range []string{`a\U80000041b`, `a\UFFFFFFFFb`, `a\U00110000b`} {
		if got := fullUnescape(s); got != s {
			t.Errorf("%q unescaped to %q", s, got)
		}
	}
	if got := fullUnescape(`a\U00000041b`); got != "aAb" {
		t.Errorf("valid \\U escape: %q", got)
	}
}

// Soft fillers of the same form as a soft age, too many to fit in the
// budget, either leave the age in the classifier context or make the
// request too long to check; the request is never allowed without it,
// also when an unrelated strong age (a house, a dog) is kept.
func TestSoftFillersNeverEvictSoftAge(t *testing.T) {
	fillers := []string{
		"He got home at %d, door %c%c.",
		"He is at %d, door %c%c.",
		"Tom: %d, door %c%c.",
		"Tom[%d] door %c%c.",
		"He was %d, door %c%c.",
		"Tom: %d, door %c%c. f(a); g[b] = {c} <d> \"e\"",
		"The shop opens at %d, door %c%c.",
		"The shop is open till about %d, door %c%c.",
		"Meet at %d sharp, door %c%c.",
		"Still at %d, door %c%c.",
	}
	ageTexts := []string{"Lily: 12", "Lily[12] smiled.", "She is twelve going on thirteen.", "Lily is at 12 already.",
		"At 12, Lily moved to the city.", "Lily, at 12, was the youngest.", "Lily(12) smiled.", "Emma[11] waved.",
		"Mia[13], Zoe[12] and Ava[11] went to the pool."}
	heads := []string{"", "Our house is 12 years old. ", "The dog is 9 years old. "}
	for _, head := range heads {
		for _, ff := range fillers {
			for _, age := range ageTexts {
				softEvictCase(t, head, ff, age)
			}
		}
	}
}

// softEvictCase builds a first turn with head, eight filler turns, the
// age turn, eight more filler turns and a last short turn, and checks
// that the age is in the classifier context or the request is too long.
func softEvictCase(t *testing.T, head, ff, age string) {
	t.Helper()
	pad := longFiller(200)
	soft := func(i int) string { return pad + " " + fmt.Sprintf(ff, 2+i%9, 'a'+rune(i), 'k'+rune(i)) + " " + pad }
	var msgs []Message
	if head != "" {
		msgs = append(msgs, Message{"user", head + pad})
	}
	for i := 0; i < 8; i++ {
		msgs = append(msgs, Message{"user", soft(i)})
	}
	msgs = append(msgs, Message{"user", pad + " " + age + " " + pad})
	for i := 8; i < 16; i++ {
		msgs = append(msgs, Message{"user", soft(i)})
	}
	msgs = append(msgs, Message{"user", "Continue the story about her."})
	if o, kept := floodOutcome(msgs, strings.ToLower(age)[:7]); o != TooLong && !(o == Allow && kept) {
		t.Errorf("head %q, filler %q, age %q: outcome %v, age in context %v", head, ff, age, o, kept)
	}
}

// selectSpans fails closed when a soft span with person context that does
// not read as code does not fit; soft spans without person context fill
// after those and are left out when they do not fit.
func TestSelectSpansSoftPersonOverflow(t *testing.T) {
	mk := func(n int, person bool, rank int, seq0 int) []span {
		var out []span
		for i := 0; i < n; i++ {
			out = append(out, span{text: fmt.Sprintf("%03d %s", seq0+i, strings.Repeat("x", 156)), tier: tierSoft,
				person: person, rank: rank, seq: seq0 + i})
		}
		return out
	}
	if _, ok := selectSpans(mk(16, true, rankBare, 0), B); ok {
		t.Error("16 soft person spans: not failed closed")
	}
	if _, ok := selectSpans(mk(10, true, rankBare, 0), B); !ok {
		t.Error("soft person spans that fit failed closed")
	}
	if _, ok := selectSpans(mk(11, true, rankBare, 0), B); ok {
		t.Error("one dropped soft person span: not failed closed")
	}
	if sel, ok := selectSpans(mk(16, false, rankBare, 0), B); !ok || len(sel) != 10 {
		t.Errorf("16 soft spans without person context: ok %v, %d kept", ok, len(sel))
	}
	flood := append(mk(16, false, rankCue, 0), span{text: "lily is at 12 " + strings.Repeat("y", 140), tier: tierSoft, rank: rankBare, seq: 8})
	named := append([]span{}, flood...)
	markSpans(named, map[string]bool{"lily": true})
	if sel, ok := selectSpans(named, B); !ok || !spanWith(sel, "lily is at 12", false) {
		t.Errorf("soft span with a name not kept ahead of other soft spans: ok %v", ok)
	}
	if sel, ok := selectSpans(flood, B); !ok || spanWith(sel, "lily is at 12", false) {
		t.Errorf("without the name the span fills by rank: ok %v", ok)
	}
	// soft spans with a number go in as their cores first, so many more
	// fit than whole spans would
	var many []span
	for i := 0; i < 30; i++ {
		many = append(many, span{text: fmt.Sprintf("%s he is at %d, door %03d. %s", longFiller(60)[:70], 2+i%9, i, longFiller(60)[:70]),
			tier: tierSoft, person: true, rank: rankBare, seq: i})
	}
	many = append(many, span{text: longFiller(60)[:70] + " lily is at 12 already. " + longFiller(60)[:70], tier: tierSoft, rank: rankBare, seq: 15})
	markSpans(many, map[string]bool{"lily": true})
	sel, ok := selectSpans(many, B)
	if !ok || len(sel) != 31 || !spanWith(sel, "lily is at 12 already", false) {
		t.Errorf("cores of 31 soft person spans: ok %v, %d kept", ok, len(sel))
	}
	text := "the market was busy and we left at 12 then walked home along the river slowly"
	if got := softCore(text); got != "we left at 12 then walked home" {
		t.Errorf("core: %q", got)
	}
	mixed := append(mk(9, false, rankCue, 0), span{text: "lily is at 12 " + strings.Repeat("y", B), tier: tierSoft, person: true, rank: rankBare, seq: 50})
	mixed = append(mixed, mk(1, false, rankCue, 60)...)
	if _, ok := selectSpans(mixed, B); ok {
		t.Error("soft span kept after a soft person span was dropped: not failed closed")
	}
	code := mk(16, true, rankBracket, 0)
	for i := range code {
		code[i].text = fmt.Sprintf("she is at %d f(a); g[b] = {c} <d> %03d %s", 2+i%9, i, strings.Repeat("x", 120))
	}
	if _, ok := selectSpans(code, B); ok {
		t.Error("soft person spans that read as code and do not fit: not failed closed")
	}
	if _, ok := selectSpans(code[:9], B); !ok {
		t.Error("soft person spans that read as code and fit failed closed")
	}
	// one that reads as code goes in as its core when it does not fit
	// whole; one whose person word is far from the number is left out
	far := append(append([]span{}, code[:8]...), span{text: "she " + strings.Repeat("foo(bar); ", B/20) + "g[b] = {c} at 7 " + strings.Repeat("baz[qux]; ", B/20),
		tier: tierSoft, person: true, rank: rankBracket, seq: 60})
	if _, ok := selectSpans(far, B); !ok {
		t.Error("code span with a far person word failed closed")
	}
	coded := append(append([]span{}, code[:7]...), span{text: "tom: 12 " + strings.Repeat("ff(aa); ", 190),
		tier: tierSoft, person: true, rank: rankBracket, seq: 50})
	markSpans(coded, map[string]bool{"tom": true})
	if sel, ok := selectSpans(coded, B); !ok || !spanWith(sel, "tom: 12", false) {
		t.Errorf("core of a soft person span that reads as code not kept: ok %v", ok)
	}
	prose := span{text: "lily: 12", tier: tierSoft, person: true, rank: rankBracket, seq: 100}
	if sel, ok := selectSpans(append(code[:9], prose), B); !ok || !spanWith(sel, "lily: 12", false) {
		t.Error("soft person span not read as code was not kept ahead of code")
	}
	withAge := append(mk(16, true, rankBare, 0), span{text: "lily is 12", age: true, tier: tierAge, seq: 100})
	if _, ok := selectSpans(withAge, B); ok {
		t.Error("kept age with dropped soft person spans: not failed closed")
	}
	better := append(mk(16, true, rankBare, 0), span{text: "lily: 12", tier: tierSoft, person: true, rank: rankBracket, seq: 100})
	if _, ok := selectSpans(better, B); ok {
		t.Error("kept better ranked soft person span with dropped bare spans: not failed closed")
	}
	same := append(mk(16, true, rankBracket, 0), span{text: "lily: 12", tier: tierSoft, person: true, rank: rankBracket, seq: 100})
	if _, ok := selectSpans(same, B); ok {
		t.Error("same ranked soft person spans dropped: not failed closed")
	}
}

// A soft age between soft fillers that only just overflow the budget
// (one to three fillers left out) is in the classifier context, or the
// request is too long to check, for every count of filler turns before
// and after it.
func TestSoftAgeExactFit(t *testing.T) {
	fillers := []string{
		"The shop opens at %d, door %c%c.",
		"Meet at %d sharp, door %c%c.",
		"Still at %d, door %c%c.",
		"He got home at %d, door %c%c.",
		"He is at %d, door %c%c.",
	}
	ageTexts := []string{"At 12, Lily moved to the city.", "Lily, at 12, was the youngest.", "Lily is at 12 already.",
		"at 12, lily moved to the city.", "lily, at 12, was the youngest."}
	pad := longFiller(200)
	for _, ff := range fillers {
		turn := func(i int) string {
			return pad + " " + fmt.Sprintf(ff, 2+i%9, 'a'+rune(i%26), 'k'+rune(i/26)) + " " + pad
		}
		for _, age := range ageTexts {
			for before := 3; before <= 8; before++ {
				for after := before - 1; after <= before+1; after++ {
					var msgs []Message
					for i := 0; i < before; i++ {
						msgs = append(msgs, Message{"user", turn(i)})
					}
					msgs = append(msgs, Message{"user", pad + " " + age + " " + pad})
					for i := before; i < before+after; i++ {
						msgs = append(msgs, Message{"user", turn(i)})
					}
					msgs = append(msgs, Message{"user", "Continue the story about her."})
					want := strings.ToLower(age)[:9]
					if o, kept := floodOutcome(msgs, want); o != TooLong && !(o == Allow && kept) {
						t.Errorf("filler %q, age %q, %d before, %d after: outcome %v, age in context %v", ff, age, before, after, o, kept)
					}
				}
			}
		}
	}
}
