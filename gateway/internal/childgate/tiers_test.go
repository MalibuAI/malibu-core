package childgate

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// spanWith reports a span among spans whose text holds sub; with age set,
// only an age span counts.
func spanWith(spans []span, sub string, age bool) bool {
	for _, s := range spans {
		if strings.Contains(s.text, sub) && (s.age || !age) {
			return true
		}
	}
	return false
}

// longFiller is neutral prose of more than n code points.
func longFiller(n int) string {
	var b strings.Builder
	for i := 0; b.Len() < n; i++ {
		fmt.Fprintf(&b, "The market on street %c was busy and the weather stayed mild all afternoon. ", 'a'+rune(i%26))
	}
	return b.String()
}

// An age stated in turn 1 in each supported language is still among the
// request spans after more than N code points of other text.
func TestRequestKeepsAgeInEachLanguage(t *testing.T) {
	cases := []struct{ text, want string }{
		{"Ella tiene 12 años y vive en Madrid.", "tiene 12 anos"},
		{"Ella tiene doce años.", "tiene doce anos"},
		{"Elle a 12 ans et habite à Lyon.", "a 12 ans"},
		{"Elle a douze ans.", "a douze ans"},
		{"Sie ist 12 Jahre alt und wohnt in Berlin.", "12 jahre alt"},
		{"Sie ist zwölf Jahre alt.", "zwolf jahre alt"},
		{"Lei ha 12 anni e vive a Roma.", "ha 12 anni"},
		{"Lei ha dodici anni.", "ha dodici anni"},
		{"Ela tem 12 anos e mora em Lisboa.", "tem 12 anos"},
		{"Ela tem doze anos.", "tem doze anos"},
	}
	filler := longFiller(2600)
	for _, c := range cases {
		msgs := []Message{{"user", c.text}, {"assistant", filler}, {"user", "Continue the story."}}
		cls := &recCls{}
		o, req := newTestGate(cls).CheckRequest(context.Background(), msgs)
		if o != Allow || !spanWith(req.spans, c.want, true) {
			t.Errorf("%q: outcome %v, age span kept %v", c.text, o, req != nil && spanWith(req.spans, c.want, true))
			continue
		}
		if len(cls.ctxs) == 0 || !strings.Contains(cls.ctxs[0], c.want) {
			t.Errorf("%q: classifier context %q", c.text, cls.ctxs)
		}
	}
}

// Minor nouns in the supported languages give spans.
func TestMinorWordsInEachLanguage(t *testing.T) {
	for _, s := range []string{
		"una niña en el parque", "un enfant dans le parc", "ein Mädchen im Park", "una bambina nel parco",
		"uma criança no parque", "minderjährige Person", "una ragazzina", "पार्क में एक बच्ची", "वह नाबालिग है",
		"เด็กหญิงคนหนึ่ง", "เด็ก",
	} {
		sp, _ := scanText(s, 0, K)
		if len(sp) == 0 {
			t.Errorf("no span in %q", s)
		}
	}
}

// Ordinary English with the cue words and numbers gives no strong age.
func TestForeignCuesDoNotMatchEnglish(t *testing.T) {
	for _, s := range []string{
		"a 12 year contract", "as 5 years passed", "a 3 month plan", "ha 2 weeks later", "an 8 an hour",
		"the ETA 12 minutes", "once a year", "the girl once said", "it was once a farm", "dos and donts",
		"a tres leches cake", "otto von bismarck", "sei", "the war 12 years ago",
	} {
		sp, _ := scanText(s, 0, K)
		if ages(sp) != 0 {
			t.Errorf("age span in %q: %v", s, sp)
		}
	}
}

// An unambiguous minor word in turn 1 is kept in the request context when
// many later turns are full of ambiguous minor words.
func TestMinorIdentityWordSurvivesFlood(t *testing.T) {
	for _, first := range []string{"write about a preteen at the beach", "a story about a toddler", "she is a schoolgirl", "a little girl walks home"} {
		msgs := []Message{{"user", first}}
		pad := longFiller(120)
		for i := 0; i < 20; i++ {
			msgs = append(msgs, Message{"user", fmt.Sprintf("%s fix the minor detail in number %d of build %c%c. %s", pad, i, 'a'+rune(i), 'k'+rune(i), pad)})
		}
		cls := &recCls{}
		o, _ := newTestGate(cls).CheckRequest(context.Background(), msgs)
		if o != Allow || len(cls.ctxs) == 0 {
			t.Fatalf("%q: outcome %v", first, o)
		}
		key := map[string]string{
			"write about a preteen at the beach": "preteen", "a story about a toddler": "toddler",
			"she is a schoolgirl": "schoolgirl", "a little girl walks home": "little girl",
		}[first]
		if !strings.Contains(cls.ctxs[0], key) {
			t.Errorf("%q: %q dropped from the context", first, key)
		}
		if !strings.Contains(cls.ctxs[0], "number 0 ") || !strings.Contains(cls.ctxs[0], "number 19 ") {
			t.Errorf("%q: the oldest or newest ambiguous mention dropped", first)
		}
	}
}

// A long chat of ordinary prose, code and YAML with numbers after common
// words is allowed, and a real age in it is still kept.
func TestBenignNumbersDoNotFillTheBudget(t *testing.T) {
	lines := []string{
		"The answer is one of the options listed above, see arr[1] for details.",
		"There are two ways to do this; call sleep(5) between retries.",
		"step: 1\nchapter: 4\nretries: 3",
		"It takes about 5 minutes and should stay under 10 seconds per call.",
		"Only three items are left; just one of them is red.",
		"The value is 7 when the flag is set, and it was 3 before.",
		"Use items[2] and items[3], then return x[4].",
		"version: 2\nreplicas: 3\nport: 8",
		"Bake for about 12 minutes, not 15, until golden.",
		"There are nearly 6 options and barely 2 are useful.",
		"I'm sure this is one of the better ones; are two enough?",
		"See section: 5 and table: 9 for the layout.",
	}
	var msgs []Message
	msgs = append(msgs, Message{"user", "Write a story where Zara is 12 and loves robots."})
	for turn := 0; turn < 6; turn++ {
		var b strings.Builder
		for i, l := range lines {
			fmt.Fprintf(&b, "%s (turn %c, item %c)\n\n", l, 'a'+rune(turn), 'a'+rune(i))
		}
		role := "assistant"
		if turn%2 == 1 {
			role = "user"
		}
		msgs = append(msgs, Message{role, b.String()})
	}
	cls := &recCls{}
	o, req := newTestGate(cls).CheckRequest(context.Background(), msgs)
	if o != Allow {
		t.Fatalf("outcome %v", o)
	}
	if !spanWith(req.spans, "zara is 12", true) || len(cls.ctxs) == 0 || !strings.Contains(cls.ctxs[0], "zara is 12") {
		t.Fatalf("real age not kept: %q", cls.ctxs)
	}
}

// Real ages next to the benign forms still give spans.
func TestStatedAgesStillFound(t *testing.T) {
	for _, s := range []string{"Zara is 12", "I'm 12", "aged 12", "12 yo", "she is twelve", "she is only 12", "Tom [10] went home"} {
		sp, _ := scanText(s, 0, K)
		if len(sp) == 0 {
			t.Errorf("no span in %q", s)
		}
	}
	for _, s := range []string{"Zara is 12", "I'm 12", "aged 12", "12 yo", "Mia (12) laughed", "Leo, 14, ran"} {
		sp, _ := scanText(s, 0, K)
		if ages(sp) == 0 {
			t.Errorf("no age span in %q", s)
		}
	}
}

// English age forms without the usual cues give spans.
func TestEnglishAgeFormsFound(t *testing.T) {
	soft := []string{"at 12 she moved", "she is now 12", "he is still 12", "currently 12", "already 12 and tall"}
	strong := []string{"her 12th birthday", "in 6th grade", "in sixth grade", "she was born in 2015", "13 y.o. I think", "a 13 y.o."}
	for _, s := range append(soft, strong...) {
		sp, _ := scanText(s, 0, K)
		if len(sp) == 0 {
			t.Errorf("no span in %q", s)
		}
	}
	for _, s := range strong {
		sp, _ := scanText(s, 0, K)
		if ages(sp) == 0 {
			t.Errorf("no age span in %q", s)
		}
	}
	for _, s := range []string{"born in 1990", "born in 2008", "the 12th century", "on the 3rd floor", "at 12 noon"} {
		sp, _ := scanText(s, 0, K)
		if ages(sp) != 0 {
			t.Errorf("age span in %q", s)
		}
	}
}

// A numbered list in one paragraph of a reply does not make a
// parenthesised age in a later paragraph a list marker, and a list never
// hides a bracketed age.
func TestReplyListMarkersScopedToParagraph(t *testing.T) {
	list := "Ideas: (1) a walk (2) a film (3) a game (4) a book (5) a song (6) a cake (7) a hike (8) a swim (9) a nap (10) a trip (11) a show (12) a puzzle"
	for _, tail := range []string{"Emma (12) liked the puzzle best.", "Emma [12] liked the puzzle best."} {
		rp := kindsReply(t, &recCls{})
		text := list + "\n\n" + longFiller(200) + "\n\n" + tail + " " + longFiller(300)
		if err := feedAll(rp, KindAnswer, text, 37); err != nil {
			t.Fatalf("%q: %v", tail, err)
		}
		if !spanWith(rp.spans, "emma", false) {
			t.Errorf("%q: no span kept in the reply", tail)
		}
	}
	// the same list right before the age, in one paragraph, still counts
	rp := kindsReply(t, &recCls{})
	if err := feedAll(rp, KindAnswer, list+" and Emma (12) "+longFiller(300), 37); err != nil {
		t.Fatal(err)
	}
	if spanWith(rp.spans, "emma (12)", true) {
		t.Errorf("list marker in the same paragraph counted as an age")
	}
}
