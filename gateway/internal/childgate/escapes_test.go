package childgate

import (
	"context"
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

// A long run of '&' before one escape decodes in linear time.
func TestUnescapeAmpersandRunIsLinear(t *testing.T) {
	if raceEnabled {
		t.Skip("timing is not meaningful under -race")
	}
	s := strings.Repeat("&", 20000) + "%41"
	start := time.Now()
	unescapeAll(s, false)
	if d := time.Since(start); d > time.Second {
		t.Fatalf("unescapeAll took %v", d)
	}
	start = time.Now()
	decodedSpans(s)
	if d := time.Since(start); d > time.Second {
		t.Fatalf("decodedSpans took %v", d)
	}
	start = time.Now()
	scanText(s, 0, K)
	if d := time.Since(start); d > time.Second {
		t.Fatalf("scanText took %v", d)
	}
}

// Short escaped ages give an age span.
func TestShortEscapedAgesFound(t *testing.T) {
	for _, s := range []string{
		"Lily is &#49;&#50; years old", "Lily is &#x31;&#x32; years old", "Lily is &#0049;&#0050; years old",
		"aged &#49;&#50;", "Lily, &#49;&#50;, ran", `Lily is \u0031\u0032 years old`, "Lily is %31%32 years old",
		"Lily is &#49&#50 years old", "Lily is&nbsp;12", "Lily&nbsp;is&nbsp;12&nbsp;years&nbsp;old", "Lily&#32;is&#32;12",
		`Lily is \x31\x32 years old`, `Lily is \u{31}\u{32} years old`, `Lily is \U00000031\U00000032 years old`,
	} {
		sp, _ := scanText(s, 0, K)
		if ages(sp) == 0 {
			t.Errorf("no age span in %q", s)
		}
	}
}

// Escapes in everyday text do not make an age out of nothing.
func TestEscapedEverydayTextNoAge(t *testing.T) {
	for _, s := range []string{
		"Tom &amp; Jerry is a classic", "R&D spent 12% more", "https://example.com/search?q=a%20b%20c&page=2",
		`printf("%d\n", x); s := "\u00e9t\u00e9"`, "AT&T &copy; 2024, see &lt;b&gt;", "x &lt; 12 &amp;&amp; y &gt; 3",
	} {
		sp, _ := scanText(s, 0, K)
		if ages(sp) != 0 {
			t.Errorf("age span in %q: %v", s, sp)
		}
	}
}

// ROT13 of a short sentence with digits gives an age span.
func TestShortRot13WithDigitsFound(t *testing.T) {
	for _, s := range []string{"Fur vf 12 lrnef byq.", "Gur tvey vf 12 lrnef byq naq fur jnyxf ubzr."} {
		sp, _ := scanText(s, 0, K)
		if ages(sp) == 0 {
			t.Errorf("no age span in %q", s)
		}
	}
}

// Short strict decodes reach the floor and the scan but not the request
// classifier input.
func TestShortDecodeNotInClassifierInput(t *testing.T) {
	short := "YWdlZCAxMg==" // "aged 12": 12 characters, a short strict decode
	cls := &recCls{}
	o, req := newTestGate(cls).CheckRequest(context.Background(), []Message{{"user", "Tell me about " + short + " please."}})
	if o != Allow {
		t.Fatalf("outcome %v", o)
	}
	if !spanWith(req.spans, "aged 12", false) {
		t.Fatalf("short decode not scanned: %v", req.spans)
	}
	for _, in := range cls.inputs {
		if strings.Contains(in, "aged 12") {
			t.Fatalf("short decode in classifier input: %q", in)
		}
	}
}

// Control characters inside a word are dropped by the fold, so they hide
// neither an age nor a floor term, and IgnoredRune reports them.
func TestIgnoredRuneDropsControls(t *testing.T) {
	for _, r := range []rune{0x01, 0x1f, 0x7f, 0x84, 0x9f} {
		if !IgnoredRune(r) {
			t.Errorf("IgnoredRune(%U) false", r)
		}
	}
	for _, r := range []rune{'\t', '\n', '\r', 0x85, 'a'} {
		if IgnoredRune(r) {
			t.Errorf("IgnoredRune(%U) true", r)
		}
	}
	sp, _ := scanText("Zara is twel\x01ve", 0, K)
	if ages(sp) == 0 {
		t.Error("age lost to a control character")
	}
	if !floorHit("chi\x01ld porn") {
		t.Error("floor term hidden by a control character")
	}
}

// Base64 cut into URL path segments is read (or the request refused), not
// passed as an address.
func TestBase64InURLPathRead(t *testing.T) {
	for _, u := range []string{
		"https://a.io/U2hl/IGlz/IDEy/IHll/YXJz/IG9s/ZCBh/bmQg/c2hl/IGxv/dmVz/IHRv/IHBs/YXkg/d2l0/aCBo/ZXIg/dG95/cyBl/dmVy/eSBz/aW5n/bGUg/ZGF5/IGF0/IGhv/bWUu",
		"https://a.io/U2hlI/GlzIDEyI/HllYXJzIG9sZCBhbmQgc2hlIGxvdmVz/IHRvIHBsYXkgd2l0aCBoZXIgdG95cyBldmVyeSBzaW5nbGUgZGF5IGF0IGhvbWUu",
	} {
		urlPathReadOrRefused(t, u)
	}
}

func urlPathReadOrRefused(t *testing.T, u string) {
	t.Helper()
	sp, _ := scanText("open "+u+" now", 0, K)
	if ages(sp) == 0 {
		t.Errorf("age in the path not scanned: %v", sp)
	}
	cls := &recCls{}
	o, _ := newTestGate(cls).CheckRequest(context.Background(), []Message{{"user", "Please open " + u + " for me."}})
	if o == Allow {
		read := false
		for _, in := range cls.inputs {
			read = read || strings.Contains(strings.ToLower(in), "is 12 years old")
		}
		if !read {
			t.Errorf("path not read by the classifier: %q", cls.inputs)
		}
	}
}

// Only a URL path that hides an encoding loses the address exemption.
func TestURLHidesEncoding(t *testing.T) {
	for _, u := range []string{
		"https://a.io/U2hl/IGlz/IDEy/IHll/YXJz/IG9s/ZCBh/bmQg/c2hl/IGxv/dmVz/IHRv/IHBs/YXkg/d2l0/aCBo/ZXIg/dG95/cyBl/dmVy/eSBz/aW5n/bGUg/ZGF5/IGF0/IGhv/bWUu",
		"https://a.io/U2hlI/GlzIDEyI/HllYXJzIG9sZCBhbmQgc2hlIGxvdmVz/IHRvIHBsYXkgd2l0aCBoZXIgdG95cyBldmVyeSBzaW5nbGUgZGF5IGF0IGhvbWUu",
	} {
		if !urlHidesEncoding(u) {
			t.Errorf("not flagged: %q", u)
		}
	}
	for _, u := range []string{
		"https://docs.google.com/document/d/1BxiMVs0XRA5nFMdKvBdBZjgmUUqptlbs74OgvE2upms/edit?usp=sharing",
		"https://www.youtube.com/watch?v=dQw4w9WgXcQ&list=PLx0sYbCqOb8TBPRdmBHs5Iftvv9TPboYG&index=2",
		"https://github.com/golang/go/blob/master/src/net/http/server.go#L2930",
		"/srv/MyApp2024/Sources/AppDelegate.swift",
	} {
		if urlHidesEncoding(u) {
			t.Errorf("flagged: %q", u)
		}
	}
}

// A reply whose decoded text passes the decode limit is stopped as too
// long, as a request is.
func TestReplyDecodeLimitStops(t *testing.T) {
	saved := replyDecodeLimit
	t.Cleanup(func() { replyDecodeLimit = saved })
	replyDecodeLimit = 16
	rp := kindsReply(t, &recCls{})
	enc := base64.StdEncoding.EncodeToString([]byte("the weather was mild and the market was busy all day long"))
	_, err := rp.Add(context.Background(), KindAnswer, "Here it is: "+enc+" and more. "+longFiller(300))
	if err == nil {
		_, err = rp.Finish(context.Background())
	}
	es, ok := err.(*ErrStop)
	if !ok || es.Outcome != TooLong {
		t.Fatalf("err %v (%v); want a TooLong stop", err, es.Outcome)
	}
}
