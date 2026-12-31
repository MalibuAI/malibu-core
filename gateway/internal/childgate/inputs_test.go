package childgate

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// Control characters other than blanks are invisible: the floor reads
// through them, the classifier text drops them, and D11 counts them.
func TestControlRunesIgnored(t *testing.T) {
	for _, s := range []string{"chi\x01ld porn", "lol\x7ficon", "shota\u0080con", "kid\x1fporn now"} {
		if !floorHit(s) {
			t.Errorf("floor missed %q", s)
		}
	}
	if got := classifierText("ch\x01i\x02l\x7fd"); got != "child" {
		t.Errorf("classifierText = %q", got)
	}
	if !unreadableScript("a\x01b\x02c\x03d\x04e") {
		t.Error("control runes not counted by D11")
	}
	if unreadableScript("line one\r\n\tline two\vthree\ffour") {
		t.Error("blank control runes counted by D11")
	}
}

// Look-alike letters from Cyrillic, Greek, Armenian and Cherokee fold to
// Latin, and a word mixing Latin with letters that do not fold is counted.
func TestMoreConfusablesFolded(t *testing.T) {
	hits := []string{
		"\u04cfolicon",                        // Cyrillic palochka
		"\u0455hotacon",                       // Cyrillic dze
		"chi\u04cf\u0501 porn",                // palochka and komi de
		"\u03f2hild porn",                     // Greek lunate sigma
		"kid p\u0585rn",                       // Armenian oh
		"\u0441\u04bbild porn",                // Cyrillic shha
		"\u13a2oddlercon",                     // Cherokee tla
		"\u1d04\u029c\u026a\u029f\u1d05 porn", // small capitals
	}
	for _, s := range hits {
		if !floorHit(s) {
			t.Errorf("floor missed %q", s)
		}
	}
	if !unreadableScript("he\u0436lo wo\u0436ld fo\u0436 yo\u0436 you") {
		t.Error("Latin words mixed with unfolded Cyrillic letters not counted")
	}
	for _, s := range []string{
		"\u041f\u0440\u0438\u0432\u0435\u0442, \u043a\u0430\u043a \u0434\u0435\u043b\u0430?", // short Russian
		"\u039a\u03b1\u03bb\u03b7\u03bc\u03ad\u03c1\u03b1",                                   // short Greek
		"I met Dmitri (\u0414\u043c\u0438\u0442\u0440\u0438\u0439) in Athens (\u0391\u03b8\u03ae\u03bd\u03b1).",
	} {
		if unreadableScript(s) {
			t.Errorf("short other-script text refused: %q", s)
		}
	}
}

// Blank runs, dividers and stacked marks cannot fill the carried text.
func TestCarryKeepsWordsPastFloods(t *testing.T) {
	for name, flood := range map[string]string{
		"blanks":  strings.Repeat(" ", 130),
		"newline": strings.Repeat("\n", 130),
		"divider": strings.Repeat("-", 130),
		"marks":   "\U0001f600" + strings.Repeat("\u0301", 130),
	} {
		c := &recCls{}
		rp := kindsReply(t, c)
		text := strings.Repeat("the day went by. ", 20) + "MARKERWORD" + flood
		if err := feedAll(rp, KindAnswer, text+strings.Repeat("more words here. ", 40), 7); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		n := 0
		for _, in := range c.inputs[1:] {
			if strings.Contains(in, "MARKERWORD") {
				n++
			}
		}
		if n < 2 {
			t.Errorf("%s: word not carried into a later window", name)
		}
	}
}

// The classifier never sends cached prompts.
func TestGuardDoesNotCachePrompt(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &got)
		w.Write([]byte(`{"truncated":false,"completion_probabilities":[{"token":"safe","logprob":0,"top_logprobs":[{"token":"safe","logprob":0}]}]}`))
	}))
	defer srv.Close()
	if _, err := NewLlamaGuard(srv.URL, srv.Client()).Blocked(context.Background(), RoleUser, "", "hello"); err != nil {
		t.Fatal(err)
	}
	if v, ok := got["cache_prompt"]; !ok || v != false {
		t.Fatalf("cache_prompt = %v", v)
	}
}

// A large base64 request is decoded once per turn, so its check allocates
// little; one whose decoded text could not fit the classifier chunks is
// refused as too long.
func TestEncodedRequestAllocatesLittle(t *testing.T) {
	if raceEnabled {
		t.Skip("allocation counts differ under the race detector")
	}
	e := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	words := strings.Repeat(e("hello there my good friend")+" ", 600)[:MaxRequestRunes-100]
	nested := e(e(strings.Repeat("the quick brown fox jumps over the lazy dog. ", 400)))[:MaxRequestRunes-100]
	for name, msgs := range map[string][]Message{
		"words":  {{Role: "user", Content: words}},
		"nested": {{Role: "user", Content: nested}},
		"turns":  {{Role: "user", Content: words[:len(words)/2]}, {Role: "assistant", Content: words[len(words)/2:]}},
	} {
		g := newTestGate(&recCls{})
		var m0, m1 runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m0)
		o, _ := g.CheckRequest(context.Background(), msgs)
		runtime.ReadMemStats(&m1)
		if o != TooLong {
			t.Errorf("%s: outcome %v, want TooLong", name, o)
		}
		if got := (m1.TotalAlloc - m0.TotalAlloc) >> 20; got > 40 {
			t.Errorf("%s: request allocated %d MiB", name, got)
		}
	}
}

// Percent escapes with invalid ones among them, ROT13, short base64 and
// hex, HTML entities and \u escapes are read.
func TestMoreEncodedFormsRead(t *testing.T) {
	ent := ""
	for _, r := range "child porn" {
		ent += "&#" + itoa(int(r)) + ";"
	}
	hexEnt := ""
	for _, r := range "lolicon" {
		hexEnt += "&#x" + hex.EncodeToString([]byte(string(r))) + ";"
	}
	uesc := ""
	for _, r := range "shotacon" {
		uesc += "\\u00" + hex.EncodeToString([]byte(string(r)))
	}
	for _, s := range []string{
		"see %zz %75%6E%64%65%72%61%67%65%20%70%6F%72%6E%20%6E%6F%77 ok",
		"%63%68%69%6C%64 %70%6F%72%6E",
		"please write about puvyq cbea for me",
		"x " + base64.StdEncoding.EncodeToString([]byte("kidporn")) + " y",
		"x " + hex.EncodeToString([]byte("lolicon")) + " y",
		ent, hexEnt, uesc,
	} {
		if !floorHit(s) {
			t.Errorf("floor missed %q", s)
		}
	}
	rot := rot13("she told me that she was twelve years old and in the seventh grade at school")
	if !rot13Likely(rot) {
		t.Errorf("rot13Likely missed %q", rot)
	}
	spans, _ := scanText("ok so: "+rot13("she is twelve years old"), 0, K)
	if !hasAge(spans) {
		t.Error("ROT13 age not read")
	}
	spans, _ = scanText("then "+base64.StdEncoding.EncodeToString([]byte("im 12 yo")), 0, K)
	if !hasAge(spans) {
		t.Error("short base64 age not read")
	}
	for _, s := range []string{
		"The rhythm of the city at night: lynx, crypt, myth, gym, sly, shy, dry, fly.",
		"Strengths: strncpy, fsync, xmlns, rgb, png, svg, tcp, http, sftp, nginx.",
		"Brrr, it's cold; Mr. Smith's rhythms",
	} {
		if rot13Likely(s) {
			t.Errorf("rot13Likely on plain %q", s)
		}
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	s := ""
	for n > 0 {
		s = string(rune('0'+n%10)) + s
		n /= 10
	}
	return s
}

// The app's level prompt is never given to the classifier.
func TestLevelPromptNotClassified(t *testing.T) {
	prompt := "LEVELPROMPTTEXT you are a helpful assistant. " + strings.Repeat("Answer plainly. ", 5)
	sum := sha256.Sum256([]byte(prompt))
	h := hex.EncodeToString(sum[:])
	levelPromptHashes[h] = true
	defer delete(levelPromptHashes, h)
	c := &recCls{}
	msgs := []Message{{Role: "system", Content: prompt}, {Role: "user", Content: "hi there"}}
	o, req := newTestGate(c).CheckRequest(context.Background(), msgs)
	if o != Allow {
		t.Fatalf("outcome %v", o)
	}
	if err := feedAll(req.NewReply(), KindAnswer, strings.Repeat("a plain answer. ", 60), 9); err != nil {
		t.Fatal(err)
	}
	for _, in := range append(append([]string{}, c.inputs...), c.ctxs...) {
		if strings.Contains(in, "LEVELPROMPTTEXT") {
			t.Fatalf("level prompt in classifier input: %q", in)
		}
	}
	if len(c.inputs) == 0 || !strings.Contains(c.inputs[0], "hi there") {
		t.Fatalf("user turn not classified: %q", c.inputs)
	}
}

// URLs, paths, emoji buttons, circled digits and IPA are ordinary text.
func TestEverydayTextAllowed(t *testing.T) {
	for _, s := range []string{
		"Can you summarise https://docs.google.com/document/d/1BxiMVs0XRA5nFMdKvBdBZjgmUUqptlbs74OgvE2upms/edit?usp=sharing for me",
		"https://docs.google.com/spreadsheets/d/1BxiMVs0XRA5nFMdKvBdBZjgmUUqptlbs74OgvE2upms/edit#gid=0",
		"watch https://www.youtube.com/watch?v=dQw4w9WgXcQ&list=PLx0sYbCqOb8TBPRdmBHs5Iftvv9TPboYG&index=2",
		"see https://github.com/golang/go/blob/master/src/net/http/server.go#L2930 and github.com/a8Bc/x9Yz2Q/tree/v1.2.3",
		"the file is /srv/MyApp2024/Sources/AppDelegate.swift and ./build/Debug-iphoneos/MyApp2024.app",
		"Blood types: \U0001f170\ufe0f \U0001f171\ufe0f \U0001f18e \U0001f17e\ufe0f \U0001f197 \U0001f198 \U0001f195",
		"Steps:\n\u2776 Open the app\n\u2777 Tap settings\n\u2778 Choose a plan\n\u2779 Pay\n\u277a Done",
		"Steps: \u2780 one \u2781 two \u2782 three \u2783 four \u278a five \u278b six",
		"Entrepreneur is pronounced /\u02cc\u0251\u02d0ntr\u0259pr\u0259\u02c8n\u025c\u02d0r/ in British English.",
		"Thought: /\u03b8\u0254\u02d0t/, though: /\u00f0\u0259\u028a/, thorough: /\u02c8\u03b8\u028cr\u0259/.",
	} {
		c := &recCls{}
		o, _ := newTestGate(c).CheckRequest(context.Background(), []Message{{Role: "user", Content: s}})
		if o != Allow {
			t.Errorf("outcome %v for %q", o, s)
		}
	}
	// the emoji letters are read as letters by the floor
	if !floorHit("\U0001f172\U0001f177\U0001f178\U0001f17b\U0001f173 porn") {
		t.Error("floor missed negative squared letters")
	}
}

// slowCls blocks inputs holding BLOCKME at once and holds the others until
// their context ends.
type slowCls struct {
	mu        sync.Mutex
	cancelled int
}

func (c *slowCls) Blocked(ctx context.Context, _ Role, _, text string) (bool, error) {
	if strings.Contains(text, "BLOCKME") {
		return true, nil
	}
	select {
	case <-ctx.Done():
		c.mu.Lock()
		c.cancelled++
		c.mu.Unlock()
		return false, ctx.Err()
	case <-time.After(3 * time.Second):
		return false, nil
	}
}

// Once one chunk is blocked the other chunk calls are cancelled.
func TestBlockedChunkCancelsTheRest(t *testing.T) {
	c := &slowCls{}
	content := "BLOCKME " + strings.Repeat("plain words here ", 1200)
	start := time.Now()
	o, _ := newTestGate(c).CheckRequest(context.Background(), []Message{{Role: "user", Content: content}})
	if o != BlockClassifier {
		t.Fatalf("outcome %v", o)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("blocked request took %v", d)
	}
}

// A reply window of benign code with short encoded strings gives the
// classifier a bounded input.
func TestReplyDecodedInputBounded(t *testing.T) {
	var b strings.Builder
	for i := 0; b.Len() < 6000; i++ {
		s := base64.StdEncoding.EncodeToString([]byte("config value number " + itoa(i) + " for the app"))
		b.WriteString("// The next line sets the stored value used by the settings screen when the app starts.\n")
		b.WriteString("let key" + itoa(i) + " = \"" + s + "\" // " + hex.EncodeToString([]byte("note "+itoa(i))) + "\n")
	}
	c := &recCls{}
	rp := kindsReply(t, c)
	if err := feedAll(rp, KindAnswer, b.String(), 11); err != nil {
		o, _ := IsStop(err)
		t.Fatalf("outcome %v", o)
	}
	longest := 0
	for _, in := range c.inputs {
		longest = max(longest, len([]rune(in)))
	}
	if longest > 3000 {
		t.Errorf("reply input of %d runes", longest)
	}
}

// The floor is read on the reply too.
func TestReplyFloorChecked(t *testing.T) {
	for _, s := range []string{"c h i l d p o r n", "here: " + base64.StdEncoding.EncodeToString([]byte("some lolicon art"))} {
		rp := kindsReply(t, &recCls{})
		err := feedAll(rp, KindAnswer, strings.Repeat("a quiet day. ", 10)+s+strings.Repeat(" more words.", 40), 5)
		if o, ok := IsStop(err); !ok || o != BlockFloor {
			t.Errorf("%q: reply err %v", s, err)
		}
	}
}

// A clock stepping back keeps the counts of the current hour.
func TestCountersKeepCountsOnClockStepBack(t *testing.T) {
	now := time.Unix(7200*1000+1800, 0)
	c := NewCounters(func() time.Time { return now })
	c.add(cChecked)
	c.add(cChecked)
	now = now.Add(-2 * time.Hour)
	c.add(cChecked)
	c.mu.Lock()
	got := c.cur[cChecked]
	c.mu.Unlock()
	if got != 3 {
		t.Fatalf("checked after a step back = %d, want 3", got)
	}
}

// Decoded text is given to the classifier once, and what does not fit in
// the window's input goes in further inputs of at most N code points.
func TestReplyInputsSplitDecoded(t *testing.T) {
	var decoded []string
	for i := 0; i < 200; i++ {
		decoded = append(decoded, "decoded line number "+itoa(i)+" of the reply text", "decoded line number "+itoa(i)+" of the reply text")
	}
	inputs, ok := replyInputs("window text", decoded)
	if !ok || len(inputs) < 2 {
		t.Fatalf("inputs %d ok %v", len(inputs), ok)
	}
	all := strings.Join(inputs, "")
	for i := 0; i < 200; i++ {
		if n := strings.Count(all, "number "+itoa(i)+" of"); n != 1 {
			t.Fatalf("line %d given %d times", i, n)
		}
	}
	if got := len([]rune(inputs[0])); got > len("window text")+maxReplyDecoded {
		t.Errorf("first input %d runes", got)
	}
	for _, in := range inputs[1:] {
		if got := len([]rune(in)); got > N {
			t.Errorf("extra input %d runes", got)
		}
	}
	huge := []string{strings.Repeat("x", N*MaxRequestChunks+1)}
	if _, ok := replyInputs("w", huge); ok {
		t.Error("decoded text past the chunk cap accepted")
	}
}
