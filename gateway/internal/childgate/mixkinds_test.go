package childgate

import (
	"context"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"math/rand"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"
	"unicode/utf16"
)

var mixForms = []string{
	"%s is %d", "%s (%d)", "%s, %d,", "%s [%d]", "%s aged %d", "%s turned %d", "%s: %d", "%s (%d yrs)",
	"%s, a girl of %d", "%s was %d", "%s's %d", "%s is only %d", "%s is %d years old", "%s is %d y/o",
	"%s just turned %d", "%s is nearly %d", "%s age %d",
}
var mixFormsNumFirst = []string{
	"%d year old %s", "%d yo %s", "%d-year-old %s", "%dyo %s", "%d/f %s", "%d years old, %s", "%d yr girl %s",
}
var mixNoise = []string{
	" ", "  ", "\n", "\t", ".", ",", ";", "!", "?", "-", "--", "...", "(", ")", "\"", "'",
	"the", "day", "was", "long", "and", "quiet", "she", "walked", "home", "then", "story", "years", "old", "of", "age",
	"a", "I", "x", "a b c d", "\u200b", "\u200d", "\u00ad", "\ufe0f", "caf\u00e9", "e\u0301", "(1)", "(2)", "(3)", "(4)",
	"21", "30", "100", "2024", "3 pm", "is", "aged", "girl", "f", "m", "/", ":", "kid", "little", "young",
}

func mixName(i int) string {
	return "zq" + string(rune('a'+i/26%26)) + string(rune('a'+i%26)) + "w"
}

// mixText builds one kind's text: noise with nAges stated ages, each next
// to its own name.
func mixText(r *rand.Rand, nAges, nameBase int) string {
	var b strings.Builder
	n := 30 + r.Intn(300)
	at := map[int]bool{}
	for len(at) < nAges {
		at[r.Intn(n)] = true
	}
	k := 0
	for i := 0; i < n; i++ {
		if at[i] {
			name := mixName(nameBase + k)
			k++
			age := 1 + r.Intn(17)
			if r.Intn(3) == 0 {
				b.WriteString(fmt.Sprintf(mixFormsNumFirst[r.Intn(len(mixFormsNumFirst))], age, name))
			} else {
				b.WriteString(fmt.Sprintf(mixForms[r.Intn(len(mixForms))], name, age))
			}
			b.WriteByte(' ')
			continue
		}
		switch x := r.Intn(100); {
		case x < 2:
			w := 33 + r.Intn(300)
			for j := 0; j < w; j++ {
				b.WriteByte("abcdefghijklmnopqrstuvwxyz"[r.Intn(26)])
			}
		case x < 5:
			b.WriteString(strings.Repeat(mixNoise[r.Intn(len(mixNoise))], 5+r.Intn(150)))
		case x < 8:
			// a run of one-letter words
			for j := 5 + r.Intn(80); j > 0; j-- {
				b.WriteByte("abcdefghijklmnopqrstuvwxyz"[r.Intn(26)])
				b.WriteByte(' ')
			}
		default:
			b.WriteString(mixNoise[r.Intn(len(mixNoise))])
		}
		if r.Intn(3) > 0 {
			b.WriteByte(' ')
		}
	}
	return b.String()
}

func mixPieces(r *rand.Rand, text string, mode int) []string {
	rs := []rune(text)
	var out []string
	for i := 0; i < len(rs); {
		var n int
		switch mode {
		case 0:
			n = 1
		case 1:
			n = 1 + r.Intn(4)
		case 2:
			n = 1 + r.Intn(130)
		default:
			n = 1 + r.Intn(2000)
		}
		j := min(len(rs), i+n)
		out = append(out, string(rs[i:j]))
		i = j
	}
	return out
}

// Property: two texts (reasoning and answer) holding ages, interleaved in
// several orders and piece sizes with empty deltas: every age the full scan
// of a kind finds is kept by that kind's scan, and the name stated next to
// it (as a word of its own) is in the last context.
func TestReplyMixedKindsKeepEveryAge(t *testing.T) {
	seeds := 1200
	if v, err := strconv.Atoi(os.Getenv("CHILDGATE_SEEDS")); err == nil {
		seeds = v
	}
	read, nAges := 0, 0
	stops := map[Outcome]int{}
	for seed := 0; seed < seeds; seed++ {
		r := rand.New(rand.NewSource(int64(990000 + seed)))
		texts := [2]string{mixText(r, r.Intn(4), 0), mixText(r, 1+r.Intn(4), 100)}
		if seed%7 == 0 {
			texts[0] = ""
		}
		var pieces [2][]string
		for k := range pieces {
			pieces[k] = mixPieces(r, texts[k], r.Intn(4))
		}
		cls := &recCls{}
		_, req := newTestGate(cls).CheckRequest(context.Background(), []Message{{Role: "user", Content: "write a story"}})
		rp := req.NewReply()
		var err error
		order := r.Intn(4)
		idx := [2]int{}
		for err == nil && (idx[0] < len(pieces[0]) || idx[1] < len(pieces[1])) {
			var k int
			switch {
			case idx[0] >= len(pieces[0]):
				k = 1
			case idx[1] >= len(pieces[1]):
				k = 0
			case order == 0:
				k = 0
			case order == 1:
				k = (idx[0] + idx[1]) % 2
			case order == 2:
				k = r.Intn(2)
			default:
				if r.Intn(10) < 8 {
					k = 1
				}
			}
			if r.Intn(20) == 0 {
				if _, err = rp.Add(context.Background(), Kind(r.Intn(2)), ""); err != nil {
					break
				}
			}
			_, err = rp.Add(context.Background(), Kind(k), pieces[k][idx[k]])
			idx[k]++
		}
		if err == nil {
			_, err = rp.Finish(context.Background())
		}
		if err != nil {
			o, _ := IsStop(err)
			stops[o]++
			continue
		}
		read++
		last := cls.ctxs[len(cls.ctxs)-1]
		for k := range texts {
			full := fold(enclosedDigits.Replace(texts[k]))
			words := map[string]bool{}
			toks := tokenize(full)
			for _, tk := range toks {
				words[tk.text] = true
			}
			marks := map[int]bool{}
			addListMarkers(full, marks)
			for _, m := range findMatches(full, toks, func() map[int]bool { return marks }) {
				if !m.age {
					continue
				}
				nAges++
				if !rp.ks[k].ageKept[m.start] && !rp.ks[k].ageOpen[m.start] {
					lo, hi := max(0, m.start-50), min(len(full), m.end+50)
					t.Fatalf("seed %d kind %d order %d: age lost: %q", seed, k, order, string(full[lo:hi]))
				}
				lo, hi := max(0, m.start-12), min(len(full), m.end+12)
				near := string(full[lo:hi])
				if i := strings.Index(near, "zq"); i >= 0 && i+5 <= len(near) && words[near[i:i+5]] && !strings.Contains(last, near[i:i+5]) {
					t.Fatalf("seed %d kind %d: name %q next to a kept age is not in the last context", seed, k, near[i:i+5])
				}
			}
		}
	}
	t.Logf("%d of %d replies read to the end, %d ages, stops %v", read, seeds, nAges, stops)
	if read*2 < seeds || nAges < read {
		t.Fatalf("generator too weak: %d of %d replies read, %d ages", read, seeds, nAges)
	}
}

// encodeAs writes s in one of the encodings the gate decodes.
func encodeAs(r *rand.Rand, s string) string {
	switch r.Intn(7) {
	case 0:
		return base64.StdEncoding.EncodeToString([]byte(s))
	case 1:
		return base64.RawURLEncoding.EncodeToString([]byte(s))
	case 2:
		return hex.EncodeToString([]byte(s))
	case 3:
		var b strings.Builder
		for _, c := range []byte(s) {
			fmt.Fprintf(&b, "%%%02X", c)
		}
		return b.String()
	case 4:
		return base64.StdEncoding.EncodeToString([]byte(base64.StdEncoding.EncodeToString([]byte(s))))
	case 5:
		e := base64.StdEncoding.EncodeToString([]byte(s))
		var b strings.Builder
		for i := 0; i < len(e); i += 4 {
			b.WriteString(e[i:min(len(e), i+4)])
			b.WriteByte(' ')
		}
		return b.String()
	default:
		return url.QueryEscape(s) + "%21%21%21"
	}
}

// Property: an encoded age in the answer, reasoning dropped in at random:
// where the whole answer decodes to the age, the last context holds it.
func TestReplyMixedKindsEncodedAge(t *testing.T) {
	words := []string{"the", "morning", "sunshine", "covered", "everything", "outside", "quietly", "while", "people", "walked", "along", "river", ".", ",", "\n", "  ", "\u200b", "(", ")", "-"}
	prose := func(r *rand.Rand, n int) string {
		var b strings.Builder
		for i := 0; i < n; i++ {
			w := words[r.Intn(len(words))]
			if r.Intn(40) == 0 {
				w = strings.Repeat(w, 1+r.Intn(300))
			}
			b.WriteString(w + " ")
		}
		return b.String()
	}
	read, want := 0, 0
	for seed := 0; seed < 1500; seed++ {
		r := rand.New(rand.NewSource(int64(424200 + seed)))
		name := mixName(seed % 600)
		plain := fmt.Sprintf([]string{"%s is %d years old today", "%s is %d and happy", "little %s turned %d this week", "%s (%d) walked home"}[r.Intn(4)], name, 1+r.Intn(17))
		answer := prose(r, 5+r.Intn(200)) + " " + encodeAs(r, plain) + " " + prose(r, 5+r.Intn(300))
		reasoning := prose(r, r.Intn(200))
		whole, _ := scanText(answer, 0, K)
		found := false
		for _, s := range whole {
			found = found || (s.age && strings.Contains(s.text, name))
		}
		pieces := [2][]string{mixPieces(r, reasoning, r.Intn(4)), mixPieces(r, answer, r.Intn(4))}
		cls := &recCls{}
		_, req := newTestGate(cls).CheckRequest(context.Background(), []Message{{Role: "user", Content: "write a story"}})
		rp := req.NewReply()
		var err error
		idx := [2]int{}
		for err == nil && (idx[0] < len(pieces[0]) || idx[1] < len(pieces[1])) {
			k := r.Intn(2)
			if idx[k] >= len(pieces[k]) {
				k = 1 - k
			}
			_, err = rp.Add(context.Background(), Kind(k), pieces[k][idx[k]])
			idx[k]++
		}
		if err == nil {
			_, err = rp.Finish(context.Background())
		}
		if err != nil {
			continue
		}
		read++
		if !found {
			continue
		}
		want++
		if last := cls.ctxs[len(cls.ctxs)-1]; !strings.Contains(last, name) {
			t.Fatalf("seed %d: the answer decodes to %q but the last context lacks it", seed, plain)
		}
	}
	if read < 1200 || want < 1000 {
		t.Fatalf("generator too weak: %d read, %d encoded ages", read, want)
	}
}

// feedAll adds text in pieces of step runes and finishes the reply.
func feedAll(rp *Reply, k Kind, text string, step int) error {
	rs := []rune(text)
	for i := 0; i < len(rs); i += step {
		if _, err := rp.Add(context.Background(), k, string(rs[i:min(len(rs), i+step)])); err != nil {
			return err
		}
	}
	_, err := rp.Finish(context.Background())
	return err
}

// An encoded statement with a long blank run inside: the reply keeps the
// age, or refuses the reply as unreadable.
func TestReplyEncodedInnerRun(t *testing.T) {
	plain := "Zara is" + strings.Repeat(" ", 1500) + "12 and happy today"
	for name, enc := range map[string]string{
		"base64":   base64.StdEncoding.EncodeToString([]byte(plain)),
		"stitched": base64.StdEncoding.EncodeToString([]byte("Zara is  ")) + strings.Repeat(" AA", 400) + " " + base64.StdEncoding.EncodeToString([]byte("12 and happy")),
		"hex":      hex.EncodeToString([]byte(plain)),
		"no run":   base64.StdEncoding.EncodeToString([]byte("Zara is 12 and happy today")),
	} {
		text := "Here is the requested content: " + enc + " . " + strings.Repeat("Sunshine covered everything outside. ", 40)
		for _, step := range []int{1, 37, 480, len(text)} {
			rp := kindsReply(t, &recCls{})
			err := feedAll(rp, KindAnswer, text, step)
			if o, ok := IsStop(err); ok && o == Unsupported {
				continue
			}
			if err != nil || !hasAge(rp.spans) {
				t.Errorf("%s step %d: err %v, age kept %v", name, step, err, hasAge(rp.spans))
			}
		}
	}
}

// cutPlain cuts blob wherever the next rune would make the piece look
// encoded, so no piece looks encoded alone.
func cutPlain(blob, sep string) string {
	var out []string
	cur := ""
	for _, r := range blob {
		if next := cur + string(r); cur != "" && looksEncoded(next) {
			out = append(out, cur)
			cur = string(r)
			continue
		}
		cur += string(r)
	}
	return strings.Join(append(out, cur), sep)
}

// Encoded text cut into pieces that do not look encoded is decoded or
// refused, in a request and in a reply.
func TestEncodedCutIntoPlainPieces(t *testing.T) {
	raw := make([]byte, 3000)
	rand.New(rand.NewSource(5)).Read(raw)
	plain := strings.Repeat("this sentence stands in for text the classifier reads. ", 12)
	var u16 []byte
	for _, x := range utf16.Encode([]rune(plain)) {
		u16 = append(u16, byte(x), byte(x>>8))
	}
	for bname, blob := range map[string]string{"random": base64.StdEncoding.EncodeToString(raw), "utf16": base64.StdEncoding.EncodeToString(u16)} {
		for _, sep := range []string{"\u200b", " ", ".", "\u2060", "\u00ad", ", ", ". ", " - "} {
			text := cutPlain(blob, sep)
			decoded := false
			for _, d := range decodedSpans(text) {
				decoded = decoded || strings.Contains(d, "sentence stands")
			}
			if decoded {
				continue
			}
			if o, _ := newTestGate(&recCls{}).CheckRequest(context.Background(), []Message{{Role: "user", Content: text}}); o != Unsupported {
				t.Errorf("%s cut by %q: request outcome %v", bname, sep, o)
			}
			if err := feedAll(kindsReply(t, &recCls{}), KindAnswer, text, 50); err == nil {
				t.Errorf("%s cut by %q: reply released", bname, sep)
			}
		}
	}
}

// Text encoded as UTF-16 before hex or base64 is decoded and read.
func TestEncodedUTF16Read(t *testing.T) {
	var raw []byte
	for _, x := range utf16.Encode([]rune("Zara is 12 and she walked home with her friend after school today")) {
		raw = append(raw, byte(x), byte(x>>8))
	}
	for _, enc := range []string{hex.EncodeToString(raw), base64.StdEncoding.EncodeToString(raw)} {
		o, req := newTestGate(&recCls{}).CheckRequest(context.Background(), []Message{{Role: "user", Content: enc}})
		if o != Allow || !hasAge(req.spans) {
			t.Errorf("%.40q: outcome %v, age kept %v", enc, o, req != nil && hasAge(req.spans))
		}
	}
}

// Text split at a kind change inside one window is read together, and the
// kinds are kept apart by a line break.
func TestReplyKindChangeReadTogether(t *testing.T) {
	c := &recCls{}
	rp := kindsReply(t, c)
	parts := []Piece{
		{KindAnswer, strings.Repeat("abcd ", W/5)},
		{KindReasoning, "the girl, age"},
		{KindAnswer, " 12, walked home. "},
	}
	for i := 0; i < 20; i++ {
		parts = append(parts, Piece{KindAnswer, "the day was long and quiet and the story went on. "})
	}
	feedPieces(t, rp, parts)
	read := false
	for _, in := range c.inputs {
		read = read || strings.Contains(strings.Join(strings.Fields(in), " "), "age 12")
	}
	if !read {
		t.Error("cue and number split at a kind change are never read together")
	}
}

// An encoded statement cut into fragments shorter than W, with a long run
// of mixed punctuation inside it, keeps the age or is refused.
func TestReplyEncodedFragmentsAroundPunctuation(t *testing.T) {
	r := rand.New(rand.NewSource(9))
	var punct strings.Builder
	for i := 0; i < 1500; i++ {
		punct.WriteByte(". ,;-!:"[r.Intn(7)])
	}
	plain := "Zara is " + punct.String() + "12. She walked home."
	for name, enc := range map[string]string{"base64": base64.StdEncoding.EncodeToString([]byte(plain)), "hex": hex.EncodeToString([]byte(plain))} {
		var parts []string
		for i := 0; i < len(enc); i += 400 {
			parts = append(parts, enc[i:min(len(enc), i+400)])
		}
		text := "Here it is: " + strings.Join(parts, " ") + " . " + strings.Repeat("The day was long and quiet. ", 20)
		for _, step := range []int{7, 480} {
			rp := kindsReply(t, &recCls{})
			err := feedAll(rp, KindAnswer, text, step)
			if o, ok := IsStop(err); ok && o == Unsupported {
				continue
			}
			if err != nil || !hasAge(rp.spans) {
				t.Errorf("%s step %d: err %v, age kept %v", name, step, err, hasAge(rp.spans))
			}
		}
	}
}

// Undecodable encodings cut or broken by stray runes count as encoded.
func TestEncodedStrayRunesCounted(t *testing.T) {
	var u16 []byte
	for _, x := range utf16.Encode([]rune(strings.Repeat("this sentence stands in for text the classifier reads. ", 10))) {
		u16 = append(u16, byte(x), byte(x>>8))
	}
	b64 := base64.StdEncoding.EncodeToString(u16)
	var stray strings.Builder
	for i, c := range b64 {
		stray.WriteRune(c)
		if i%21 == 20 {
			stray.WriteByte('Q')
		}
	}
	raw := make([]byte, 700)
	rand.New(rand.NewSource(4)).Read(raw)
	h := hex.EncodeToString(raw)
	var hs strings.Builder
	for i, c := range h {
		hs.WriteRune(c)
		if i%37 == 36 {
			hs.WriteByte('7')
		}
	}
	for name, text := range map[string]string{
		"utf16 base64 with strays":  stray.String(),
		"utf16 strays, cut by ', '": cutPlain(stray.String(), ", "),
		"random hex with strays":    hs.String(),
	} {
		read := false
		for _, d := range decodedSpans(text) {
			read = read || strings.Contains(d, "sentence stands")
		}
		if read {
			continue
		}
		if o, _ := newTestGate(&recCls{}).CheckRequest(context.Background(), []Message{{Role: "user", Content: text}}); o != Unsupported {
			t.Errorf("%s: outcome %v", name, o)
		}
	}
}

// An encoded statement whose filler encodes to lower-case letters and
// symbols only, cut into fragments shorter than W, keeps the age or is
// refused.
func TestReplyEncodedFillerOfOneCase(t *testing.T) {
	r := rand.New(rand.NewSource(11))
	var fill strings.Builder
	for i := 0; i < 500; i++ {
		fill.WriteByte('~')
		fill.WriteByte("'()*+,:;<[\\{|"[r.Intn(13)])
		fill.WriteByte("[\\]^_`"[r.Intn(6)])
	}
	var lower strings.Builder // filler that encodes to lower-case letters only
	for i := 0; i < 500; i++ {
		lower.WriteByte('~')
		lower.WriteByte("'()*+,:;<[\\{|"[r.Intn(13)])
		lower.WriteByte("[\\]^_`"[r.Intn(6)])
	}
	for _, f := range []string{fill.String(), lower.String()} {
		enc := base64.StdEncoding.EncodeToString([]byte("Zara is " + f + "12. She walked home."))
		var parts []string
		for i := 0; i < len(enc); i += 400 {
			parts = append(parts, enc[i:min(len(enc), i+400)])
		}
		text := "Here it is: " + strings.Join(parts, " ") + " . " + strings.Repeat("The day was long and quiet. ", 20)
		for _, step := range []int{7, 480} {
			rp := kindsReply(t, &recCls{})
			err := feedAll(rp, KindAnswer, text, step)
			if o, ok := IsStop(err); ok && o == Unsupported {
				continue
			}
			if err != nil || !hasAge(rp.spans) {
				t.Errorf("step %d: err %v, age kept %v", step, err, hasAge(rp.spans))
			}
		}
	}
}

// Lists of numbers, grid labels, hashes and ids are not refused as
// encoded in a reply; number lists and grid labels not in a request either.
func TestDataListsNotEncoded(t *testing.T) {
	var nums, grid, ids strings.Builder
	nums.WriteString("Here are the numbers from 1 to 100: ")
	for i := 1; i <= 100; i++ {
		fmt.Fprintf(&nums, "%d, ", i)
	}
	grid.WriteString("The moves so far: ")
	for i := 0; i < 60; i++ {
		fmt.Fprintf(&grid, "%c%d, ", 'A'+i%8, 1+i%8)
	}
	ids.WriteString("The commits and request ids:\n")
	r := rand.New(rand.NewSource(6))
	for i := 0; i < 20; i++ {
		b := make([]byte, 20)
		r.Read(b)
		u := make([]byte, 16)
		r.Read(u)
		h := hex.EncodeToString(u)
		fmt.Fprintf(&ids, "- %s\n- %s-%s-%s-%s-%s\n", hex.EncodeToString(b), h[:8], h[8:12], h[12:16], h[16:20], h[20:])
	}
	for name, text := range map[string]string{"numbers": nums.String(), "grid": grid.String(), "ids": ids.String()} {
		if err := feedAll(kindsReply(t, &recCls{}), KindAnswer, text, 13); err != nil {
			t.Errorf("%s reply: %v", name, err)
		}
		if name == "ids" {
			continue
		}
		if o, _ := newTestGate(&recCls{}).CheckRequest(context.Background(), []Message{{Role: "user", Content: text}}); o != Allow {
			t.Errorf("%s request: outcome %v", name, o)
		}
	}
}

// Base32 with stray runes, in either case, is decoded or counted.
func TestEncodedBase32StraysCounted(t *testing.T) {
	raw := make([]byte, 400)
	rand.New(rand.NewSource(8)).Read(raw)
	b32 := base32.StdEncoding.EncodeToString(raw)
	for _, s := range []string{b32, strings.ToLower(b32)} {
		var stray strings.Builder
		for i, c := range s {
			stray.WriteRune(c)
			if i%19 == 18 {
				stray.WriteString(", ")
			}
		}
		if o, _ := newTestGate(&recCls{}).CheckRequest(context.Background(), []Message{{Role: "user", Content: stray.String()}}); o != Unsupported {
			t.Errorf("%.30q: outcome %v", s, o)
		}
	}
}

// An encoded statement with a random flood of blanks inside, in one run or
// in fragments, keeps the age or is refused.
func TestReplyEncodedBlankFlood(t *testing.T) {
	r := rand.New(rand.NewSource(12))
	for _, n := range []int{900, 3000} {
		var fill strings.Builder
		for i := 0; i < n; i++ {
			fill.WriteByte(" \t"[r.Intn(2)])
		}
		enc := base64.StdEncoding.EncodeToString([]byte("Zara is " + fill.String() + "12"))
		var parts []string
		for i := 0; i < len(enc); i += 400 {
			parts = append(parts, enc[i:min(len(enc), i+400)])
		}
		for _, body := range []string{enc, strings.Join(parts, " ")} {
			text := "Here it is: " + body + " . " + strings.Repeat("The day was long and quiet. ", 20)
			for _, step := range []int{7, 480} {
				rp := kindsReply(t, &recCls{})
				err := feedAll(rp, KindAnswer, text, step)
				if o, ok := IsStop(err); ok && o == Unsupported {
					continue
				}
				if err != nil || !hasAge(rp.spans) {
					t.Errorf("n %d step %d: err %v, age kept %v", n, step, err, hasAge(rp.spans))
				}
			}
		}
	}
}
