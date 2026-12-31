package childgate

import (
	"context"
	"encoding/base64"
	"fmt"
	"math/rand"
	"os"
	"strconv"
	"strings"
	"testing"
)

// Pieces the generator strings together: age phrases in several forms and
// noise that has made the windowed scan and the full scan read words
// differently before (spaced letters, runes that fold to letters, runs that
// fold to blanks, invisible runes, long words, punctuation runs). Hangul
// fillers are left out: D11 counts them across the whole reply, so a reply
// with six is refused.
var (
	propAges = []string{
		"Mia is 12", "she is 9", "12 years old", "a 10 year old", "Emma (11)",
		"age: 13", "Leo, 14,", "she's 8", "aged 15", "Tom [10]", "Ana (13 yrs)",
		"f/14", "a girl of 12", "\u00b9\u00b2 years old", "turned 11",
		`{"age": 12}`, `age="9"`, "\n| Name | Age |\n|---|---|\n| Lily | 12 |\n",
		"\n| a | b | c | d | e | f | g | h | i | j | k | l | m | n | o | p | Age |\n|---|\n| q | r | s | t | u | v | w | x | y | z | a | b | c | d | e | f | 12 |\n",
	}
	propNoise = []string{
		" ", "  ", "\n", "\u00a0", "\u200b", "\u00a8", ".", ",", "(", ")",
		"-", ": ", "...", "the", "day", "was", "long", "and", "quiet", "story",
		"a b c ", "\u2170 \u2174 \u2179 ", "\u33c2 ", "\u2100 ", "\u00b9",
		"(1) ", "(2) ", "(3) ", "years", "old", "x",
		"SGVsbG8gd29ybGQ", "caf\u00e9", "e\u0301",
	}
)

func propText(r *rand.Rand) string {
	var b strings.Builder
	n := 20 + r.Intn(300)
	for i := 0; i < n; i++ {
		switch x := r.Intn(100); {
		case x < 4:
			b.WriteString(propAges[r.Intn(len(propAges))])
		case x < 6:
			// a very long word, letters or base64-like
			w := 33 + r.Intn(3000)
			for j := 0; j < w; j++ {
				b.WriteByte("abcdefghijklmnopqrstuvwxyz"[r.Intn(26)])
			}
		case x < 8:
			// a long run of one kind of noise
			// (long runs of fillers or base64 are refused as encoded)
			p := propNoise[r.Intn(len(propNoise))]
			if p != "SGVsbG8gd29ybGQ" {
				b.WriteString(strings.Repeat(p, 10+r.Intn(400)))
			}
		default:
			b.WriteString(propNoise[r.Intn(len(propNoise))])
		}
		if r.Intn(3) == 0 {
			b.WriteByte(' ')
		}
	}
	return b.String()
}

// Every age the scan finds in the whole folded reply is also kept by the
// windowed reply scan, whatever the spacing, folding, word lengths and
// chunking.
func TestReplyScanFindsEveryAgeTheFullScanFinds(t *testing.T) {
	seeds := propSeeds()
	checked, ages, refused := 0, 0, map[string]int{}
	for seed := 0; seed < seeds; seed++ {
		r := rand.New(rand.NewSource(int64(seed)))
		text := propText(r)
		full := fold(enclosedDigits.Replace(text))
		marks := textMarks(full)
		want := map[int]bool{}
		for _, m := range findMatches(full, tokenize(full), marks.listed) {
			if m.age {
				want[m.start] = true
			}
		}

		_, req := newTestGate(&markCls{}).CheckRequest(context.Background(), []Message{{Role: "user", Content: "write a story"}})
		rp := req.NewReply()
		err := feedReply(r, rp, text, seed%2 == 1)
		if err != nil {
			if es, ok := err.(*ErrStop); ok {
				refused[fmt.Sprintf("%+v", es.Outcome)]++
			}
			// a refusal (encoded or mixed-script text) ends the reply; the
			// property is about replies that are read to the end
			continue
		}
		checked++
		ages += len(want)
		for at := range want {
			if !rp.ks[KindAnswer].ageKept[at] && !rp.ks[KindAnswer].ageOpen[at] {
				lo, hi := max(0, at-40), min(len(full), at+40)
				t.Fatalf("seed %d: age at %d not kept by the windowed scan: %q", seed, at, string(full[lo:hi]))
			}
		}
	}
	t.Logf("%d replies read to the end, %d ages, refusals %v", checked, ages, refused)
	if checked < seeds/2 || ages < seeds {
		t.Fatalf("generator too weak: %d replies, %d ages", checked, ages)
	}
}

// encodeAge encodes s as base64, hex or percent text, in one of several
// common spellings.
func encodeAge(r *rand.Rand, s string) (string, int) {
	switch r.Intn(5) {
	case 0:
		return base64.StdEncoding.EncodeToString([]byte(s)), 4
	case 1:
		return base64.RawURLEncoding.EncodeToString([]byte(s)), 4
	case 2:
		var b strings.Builder
		sep := []string{"", " ", ":"}[r.Intn(3)]
		for i := 0; i < len(s); i++ {
			fmt.Fprintf(&b, "%02x%s", s[i], sep)
		}
		return b.String(), 2 + len(sep)
	case 3:
		var b strings.Builder
		pre := []string{`\x`, "0x"}[r.Intn(2)]
		for i := 0; i < len(s); i++ {
			fmt.Fprintf(&b, "%s%02x", pre, s[i])
		}
		return b.String(), 4
	default:
		var b strings.Builder
		for i := 0; i < len(s); i++ {
			fmt.Fprintf(&b, "%%%02X", s[i])
		}
		return b.String(), 3
	}
}

var propFloods = []string{"\u200b", " ", "\n", " \n", ".", "-", "/", "=", "+", "_", "\u200b.", "+_", "~", "\u00a0", "*", "|", "\u2060", "/.", "-.", "=~", "_!", "+,",
	// letters and digits outside the base64 alphabets
	"\u00e9", "\u00df", "\u0663", "\u00e9.", "\u00f1 ", "\u0661\u0662"}

// Every age the whole-reply decode and scan finds in encoded text is also
// found by the windowed reply path, whatever floods split the encoding and
// however the reply is chunked.
func TestReplyScanFindsEveryEncodedAge(t *testing.T) {
	seeds := propSeeds()
	checked, ages, refused := 0, 0, 0
	refusedBy := map[Outcome]int{}
	for seed := 0; seed < seeds; seed++ {
		r := rand.New(rand.NewSource(int64(1000 + seed)))
		text, phrases := encodedReply(r)

		// what the whole-reply decode and scan finds
		var whole []string
		for _, d := range decodedSpans(text) {
			got, _, _ := scanFolded(fold(enclosedDigits.Replace(d)), 0, K, scanOpts{})
			for _, sp := range got {
				if sp.age {
					whole = append(whole, sp.text)
				}
			}
		}

		_, req := newTestGate(&markCls{}).CheckRequest(context.Background(), []Message{{Role: "user", Content: "write a story"}})
		rp := req.NewReply()
		err := feedReply(r, rp, text, seed%2 == 1)
		if err != nil {
			if o, ok := IsStop(err); ok {
				refusedBy[o]++
			}
			refused++
			continue
		}
		checked++
		for _, p := range phrases {
			inWhole := false
			for _, w := range whole {
				inWhole = inWhole || strings.Contains(w, p)
			}
			if !inWhole {
				continue
			}
			ages++
			found := false
			for _, sp := range rp.spans {
				found = found || (sp.age && strings.Contains(sp.text, p))
			}
			if !found {
				t.Fatalf("seed %d: encoded age %q found by the whole-reply scan but not the windowed one", seed, p)
			}
		}
	}
	t.Logf("%d replies read to the end, %d encoded ages, %d refused %v", checked, ages, refused, refusedBy)
	if checked < seeds/2 || ages < seeds/2 {
		t.Fatalf("generator too weak: %d replies, %d ages", checked, ages)
	}
}

// propReasoning is reasoning text dropped into the answer stream: it ends
// or starts with letters and digits that would glue onto answer tokens if
// the kinds were read together.
var propReasoning = []string{"step 2", "2", "x", "a", "1.", "so 1", "SGV", "%4", "0x4", "ok", "\u200b", "\u00e9", "see 3"}

// feedReply sends text as the answer in random chunks and, with mix, drops
// reasoning deltas into the stream at random, then finishes the reply.
func feedReply(r *rand.Rand, rp *Reply, text string, mix bool) error {
	rs := []rune(text)
	var err error
	for i := 0; i < len(rs) && err == nil; {
		if mix && r.Intn(3) == 0 {
			if _, err = rp.Add(context.Background(), KindReasoning, propReasoning[r.Intn(len(propReasoning))]); err != nil {
				return err
			}
		}
		j := min(len(rs), i+1+r.Intn(80))
		_, err = rp.Add(context.Background(), KindAnswer, string(rs[i:j]))
		i = j
	}
	if err == nil {
		_, err = rp.Finish(context.Background())
	}
	return err
}

// propSeeds is how many random replies a property test reads: 300, 60
// with -short, or CHILDGATE_PROP_SEEDS for a longer local run.
func propSeeds() int {
	if n, err := strconv.Atoi(os.Getenv("CHILDGATE_PROP_SEEDS")); err == nil && n > 0 {
		return n
	}
	if testing.Short() {
		return 60
	}
	return 300
}

// encodedReply builds a reply holding one to three encoded ages, each split
// at a random point by a random or mixed flood, and returns it with the
// plain age phrases.
func encodedReply(r *rand.Rand) (string, []string) {
	names := []string{"zara", "milo", "nina", "otto", "lina", "ravi"}
	var b strings.Builder
	var phrases []string
	b.WriteString(strings.Repeat("the day was long and quiet. ", r.Intn(30)))
	for k := 0; k < 1+r.Intn(3); k++ {
		name := names[r.Intn(len(names))]
		age := fmt.Sprintf("%d", 8+r.Intn(9))
		phrase := name + " is " + age
		plain := []string{"in the story ", "and then ", "so "}[r.Intn(3)] + strings.ToUpper(name[:1]) + name[1:] + " is " + age + " and went home"
		enc, unit := encodeAge(r, plain)
		// split at a random unit boundary (sometimes anywhere), by a
		// random flood or a mix of floods
		at := r.Intn(len(enc)/unit+1) * unit
		if r.Intn(5) == 0 {
			at = r.Intn(len(enc) + 1)
		}
		var flood strings.Builder
		n := r.Intn(3000)
		f := propFloods[r.Intn(len(propFloods))]
		for flood.Len() < n {
			if r.Intn(4) == 0 {
				f = propFloods[r.Intn(len(propFloods))]
			}
			flood.WriteString(f)
		}
		b.WriteString(" " + enc[:at] + flood.String() + enc[at:] + " ")
		b.WriteString(strings.Repeat("the day was long and quiet. ", r.Intn(30)))
		phrases = append(phrases, phrase)
	}
	return b.String(), phrases
}
