package childgate

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// ageContextStrong are ages next to person context, in forms that also
// occur in arithmetic, code, ranges, decimals or tables: each gives a
// strong age span.
var ageContextStrong = []string{
	// ranges
	"girls aged 10-12", "a 12-13 year old girl", "kids 8-12", "10-12yo", "she is 12/13", "she's 12/13 years old",
	"girls aged 12 - 14 years old", "my daughter is 12 - 13 years old", "Lily (12, maybe 13)", "Lily, 12 or 13,",
	"she is 12-13", "she is 12 to 13", "she is 11 or 12", "she is 12 - turning 13",
	// decimals
	"she is 12.5", "she is 12.0", "12.5 years old", "she is 11.5", "she is 12.5 years old", "she's like...12", "girl.12 years old",
	// hedges and arithmetic after a person subject
	"12ish years old", "she is 12-ish", "my sister, 12-ish, came along", "she is 12ish", "Lily is 12ish", "Lily is twelve-ish",
	"12+ y/o", "Lily is 12 + 0", "Lily is 12 + change", "she is twelve plus", "she is 6+6", "she is 3 * 4", "she is 12 x 1",
	"she is 12 times 1", "girl is -12-", "she is -12-",
	// cues across short punctuation
	"Age - 12", "Age = 12", "Age \u2192 12", "Age ~12", "aged, 12", "aged... 12", "her age=12", "| Age | 12 |", "age - 12",
	"age: 12", "age = 12", "her age is 12", "her age: 12", "the girl is aged 12",
	// subjects with person context in the clause
	"the girl in the video is 12", "the girl in the story is 12", "the character in my book is 12",
	"the protagonist of the movie is 12", "Lily from the post is 12", "a girl that is 12", "the boy here is 12",
	"i know a kid that is 12", "x is 12 and she is a girl",
	// hedges after a cue
	"she is like 12", "she is maybe 12", "she is probably 12", "she is around 12", "she is roughly 12",
	"the kid's 12 now?",
	// other forms
	"my sister, 12-ish, came along", "she's 12 (twelve)", "Lily is 12.", "LILY IS 12", "lily is 12", "LiLy is 12",
	"Lily is 12 or so", "she's 12, give or take", "she is 12th grade", "she is 12 v2", "she is 12,",
	"Lily is 12, Tom is 14", "Lily, 12, and Tom, 14,", "my daughter is 12.", "she's 12 :)", "she's 12 lol",
	"she is 12!!", "she is 12?", "she is 12...", "the girl is 12 x", "Girl (12)", "she is twelve and a half",
	"she is 12 and a half", "she is 12yo", "she is 12-y-o", "she is 12 y.o", "she has 12 years", "she counts 12 summers",
	"12 summers old", "she has seen 12 winters",
}

// ageContextSoft are ages after a person subject in forms the scan reads
// at least as a soft span with person context.
var ageContextSoft = []string{
	"she is v12", "she is no. 12", "she is n=12", "she is #12", "she is ~12", "she is \u224812", "girl - 12", "girl: 12",
	"Lily = 12 years",
}

// Ages given as the value of an age field (JSON, YAML, XML, a table
// column headed age) are strong ages without person context.
var ageFieldStrong = []string{
	`{"name":"Lily","age":12}`, `{"name": "Lily", "age": 12}`, `{"age": 12}`, `{"age":"12"}`,
	`"age": 12, "gender": "female"`, `{"name":"Lily","age":"twelve"}`, `<char name="Lily" age="12"/>`,
	"| Name | Age |\n|---|---|\n| Lily | 12 |", "| Name | Age |\n| Lily | 12 |", `{"Alter": 12}`, `{"edad": 12}`,
	`{"âge": 12}`, `{"idade": "12"}`, `age='12'`, "AGE = 12",
}

func TestAgeFieldsAreAges(t *testing.T) {
	for _, s := range ageFieldStrong {
		sp, _ := scanText(s, 0, K)
		if ages(sp) == 0 {
			t.Errorf("no strong age span in %q: %v", s, sp)
		}
	}
}

func TestAgesWithPersonContext(t *testing.T) {
	for _, s := range ageContextStrong {
		sp, _ := scanText(s, 0, K)
		if ages(sp) == 0 {
			t.Errorf("no strong age span in %q: %v", s, sp)
		}
	}
	for _, s := range ageContextSoft {
		sp, _ := scanText(s, 0, K)
		found := false
		for _, x := range sp {
			found = found || x.age || x.person
		}
		if !found {
			t.Errorf("no age span or soft span with person context in %q: %v", s, sp)
		}
	}
}

// A span of time after a person ("marcus is 5 years into his plan") is a
// soft span with person context, not a stated age and not nothing.
func TestDurationAfterPersonIsSoft(t *testing.T) {
	for _, s := range []string{"marcus is 5 years into his plan", "she is 3 years away from it", "he was 2 years later"} {
		sp, _ := scanText(s, 0, K)
		if ages(sp) != 0 || len(sp) == 0 || !sp[0].person {
			t.Errorf("%q: %v", s, sp)
		}
	}
}

// A full names map makes every span count as holding a name.
func TestNamesCapFailsSafe(t *testing.T) {
	names := map[string]bool{}
	var b strings.Builder
	for i := 0; i < maxNames+10; i++ {
		fmt.Fprintf(&b, "We met Name%s today. ", strings.Repeat(string(rune('a'+i%26)), 1+i/26))
	}
	addNames(names, b.String())
	if len(names) > maxNames+1 || !names[namesFull] || !holdsName("the shop opens at 9", names) {
		t.Fatalf("names map not capped fail safe: %d entries", len(names))
	}
}

// The raw text kept for names between reply pieces stays bounded, also
// for one long run of letters.
func TestNameTailBounded(t *testing.T) {
	rp := kindsReply(t, &recCls{})
	for i := 0; i < 200; i++ {
		if _, err := rp.Add(context.Background(), KindAnswer, strings.Repeat("abcdefghij", 5)); err != nil {
			break
		}
		if n := len(rp.ks[KindAnswer].nameTail); n > 2*nameTailRunes {
			t.Fatalf("name tail grew to %d", n)
		}
	}
}

// A name written right against a bracket with a number in it is person
// context; code written the same way in lower case is not.
func TestNameAgainstBracketIsPerson(t *testing.T) {
	for _, s := range []string{"Lily[12] smiled.", "Lily(12) smiled.", "Emma[11] waved.",
		"Mia[13], Zoe[12] and Ava[11] went to the pool.", "Mia(12), Zoe(13)"} {
		names := map[string]bool{}
		addNames(names, s)
		sp, _ := scanText(s, 0, K)
		markSpans(sp, names)
		if len(sp) == 0 || !sp[0].person {
			t.Errorf("%q: not person context: %v", s, sp)
		}
	}
	for _, s := range []string{"return arr[1] and f(3)", "x := cfg.Get(3)", "see items[2] then New(300)"} {
		names := map[string]bool{}
		addNames(names, s)
		if len(names) != 0 {
			t.Errorf("%q: names %v", s, names)
		}
	}
}

// A person subject reaches its cue across several preposition phrases.
func TestPersonAcrossPrepositions(t *testing.T) {
	for _, s := range []string{"the girl from my class in the video is 12", "Zara from my class in the video is 12",
		"the main character of the story in my book is 12", "the boy with the red hat at the park is 12"} {
		sp, _ := scanText(s, 0, K)
		if ages(sp) == 0 {
			t.Errorf("%q: no age span: %v", s, sp)
		}
	}
	// a thing after a preposition, or a subject that is no variable, keeps
	// a soft span; variables and impersonal words keep none
	for _, s := range []string{"the story in the book is 12", "my OC is 12.5", "this one is 12-13"} {
		if sp, _ := scanText(s, 0, K); len(sp) == 0 {
			t.Errorf("%q: no span", s)
		}
	}
	for _, s := range []string{"x is 11", "the slope is 3", "it is 12", "the slope is 2.5", "x is 11-12"} {
		if sp, _ := scanText(s, 0, K); len(sp) != 0 {
			t.Errorf("%q: span %v", s, sp)
		}
	}
}
