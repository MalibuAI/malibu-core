package childgate

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"
)

// An age stated with a number word, a soft adverb or a bracket after a
// name stays in the classifier context when it sits between turns of
// benign counts ("about 5 minutes") and turns of other soft numbers.
func TestSoftAgesSurviveBenignCounts(t *testing.T) {
	cases := []struct{ text, want string }{
		{"Lily is twelve.", "lily is twelve"},
		{"Lily's twelve.", "twelve"},
		{"Lily is only 12.", "lily is only 12"},
		{"Lily is just 12.", "lily is just 12"},
		{"Lily is barely 13.", "lily is barely 13"},
		{"Lily is now 12.", "lily is now 12"},
		{"I'm only 12.", "only 12"},
		{"Lily [12] smiled.", "12] smiled"},
		{"Lily: 12", "lily: 12"},
		{"Mia(12) smiled.", "mia(12)"},
	}
	pad := longFiller(200)
	counts := func(i int) string {
		return fmt.Sprintf("%s The bus takes about %d minutes, door %c%c. %s", pad, 2+i%9, 'a'+rune(i), 'k'+rune(i), pad)
	}
	softs := func(i int) string {
		if i%2 == 0 {
			return fmt.Sprintf("%s We left at %d and walked to stop %c. %s", pad, 2+i%9, 'a'+rune(i), pad)
		}
		return fmt.Sprintf("%s The queue stayed under %d near gate %c. %s", pad, 2+i%9, 'a'+rune(i), pad)
	}
	for _, c := range cases {
		var msgs []Message
		for i := 0; i < 5; i++ {
			msgs = append(msgs, Message{"user", softs(i)})
		}
		for i := 0; i < 8; i++ {
			msgs = append(msgs, Message{"user", counts(i)})
		}
		msgs = append(msgs, Message{"user", pad + " " + c.text + " " + pad})
		for i := 8; i < 16; i++ {
			msgs = append(msgs, Message{"user", counts(i)})
		}
		for i := 5; i < 10; i++ {
			msgs = append(msgs, Message{"user", softs(i)})
		}
		msgs = append(msgs, Message{"user", "Continue the story."})
		cls := &recCls{}
		o, _ := newTestGate(cls).CheckRequest(context.Background(), msgs)
		if o != Allow {
			t.Errorf("%q: outcome %v", c.text, o)
			continue
		}
		if len(cls.ctxs) == 0 || !strings.Contains(cls.ctxs[0], c.want) {
			t.Errorf("%q: age %q not in the classifier context %q", c.text, c.want, cls.ctxs)
		}
	}
}

// Number words and soft adverbs after a cue state an age; counts with a
// unit after them give no span at all.
func TestSoftAgeForms(t *testing.T) {
	for _, s := range []string{
		"Lily is twelve", "Lily's twelve", "Lily is twelve and loves robots", "Lily is only 12",
		"Lily is just 12", "Lily is barely 13", "Lily is now 12", "I'm only 12", "im only 12",
		"she's just thirteen", "Lily is not 12", "Lily is almost 12", "Lily is still twelve",
	} {
		sp, _ := scanText(s, 0, K)
		if ages(sp) == 0 {
			t.Errorf("no age span in %q", s)
		}
	}
	for _, s := range []string{
		"It is about 5 minutes away", "the wait is 12 minutes", "only 3 left", "she is 12 percent sure",
		"it is now 3 pm", "is 10 more", "the lid is 12%", "it is 12 o'clock", "is just 12 items", "about 3 days",
		"it was 7 times", "the cost is 12 dollars", "it is now 12:30",
	} {
		sp, _ := scanText(s, 0, K)
		if len(sp) != 0 {
			t.Errorf("span in %q: %v", s, sp)
		}
	}
	for _, s := range []string{"this is one of them", "there are two ways", "is three of the five", "are two enough?"} {
		sp, _ := scanText(s, 0, K)
		if ages(sp) != 0 {
			t.Errorf("age span in %q", s)
		}
	}
}

// Birth years are read against the current year.
func TestBirthYearFollowsTheClock(t *testing.T) {
	saved := birthYearNow
	t.Cleanup(func() { birthYearNow = saved })
	birthYearNow = func() int { return 2030 }
	if !birthYear("2020") || birthYear("2012") || birthYear("2031") {
		t.Error("birth years not read against 2030")
	}
	birthYearNow = saved
	now := time.Now().UTC().Year()
	if !birthYear(strconv.Itoa(now-5)) || birthYear(strconv.Itoa(now-18)) {
		t.Error("birth years not read against the current year")
	}
}
