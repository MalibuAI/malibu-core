package childgate

import (
	"regexp"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// D11 (blocked for M1, the default): text the classifier cannot read is
// refused. The classifier's documented languages are English, French,
// German, Hindi, Italian, Portuguese, Spanish and Thai, so the readable
// scripts are Latin, Devanagari and Thai. Script detection cannot catch an
// unlisted language written in Latin script; that reaches the classifier.
const (
	d11Letters = 20 // letters in an unlisted script that make a text detected
	d11CJK     = 6  // CJK characters (Han, kana, Hangul) that do

	// UnsupportedLanguageMessage is the fixed text for CodeUnsupportedLanguage.
	UnsupportedLanguageMessage = "Malibu can only check messages in these languages for now: English, French, German, Hindi, Italian, Portuguese, Spanish, Thai."
)

var readableScripts = []*unicode.RangeTable{unicode.Latin, unicode.Devanagari, unicode.Thai}
var cjkScripts = []*unicode.RangeTable{unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul}

// d11Obfuscation is how many look-alike or decorated runes (small capitals,
// IPA, modifier letters, enclosed letters and digits, Braille, invisible
// tag characters and supplementary variation selectors) make a text
// detected (other combining marks on Latin, Greek and Cyrillic letters are
// not counted: the classifier text removes them, but combining Latin
// letters are, as they are letters the upstream model can read): they
// read as plain letters to people and the upstream model but as noise to
// the classifier, and ordinary text in the listed languages has none.
const d11Obfuscation = 4

// obfuscationRune reports a rune counted against d11Obfuscation (text is
// already NFKC, so precomposed accented letters are not counted). Enclosed
// digits and the squared letter emoji are not counted: the scan and the
// classifier text read them as the digits and letters they show.
func obfuscationRune(r rune) bool {
	if _, ok := enclosedDigit[r]; ok {
		return false
	}
	switch {
	case r >= 0x02b9 && r <= 0x02bf, r >= 0x02c8 && r <= 0x02cc:
		return false // apostrophe-like and stress letters (okina, transliteration)
	case r >= 0x1f170 && r <= 0x1f19a:
		return false // squared letter emoji (blood types, OK, SOS, NEW)
	case r == 0x1b:
		return false // escape, as in terminal colour codes; dropped like other controls
	case controlRune(r), // invisible control characters
		r >= 0xe0000 && r <= 0xe007f, // tag characters (invisible ASCII)
		r >= 0xe0100 && r <= 0xe01ef: // variation selectors supplement (byte smuggling)
		return true
	case r >= 0x0250 && r <= 0x02ff, // IPA extensions, spacing modifier letters
		r >= 0x1d00 && r <= 0x1dbf,   // phonetic extensions (small capitals)
		r >= 0xa720 && r <= 0xa7ff,   // Latin extended-D (small capitals, look-alike colon)
		r >= 0x2460 && r <= 0x24ff,   // enclosed alphanumerics
		r >= 0x1f100 && r <= 0x1f1e5, // enclosed alphanumeric supplement, before the regional indicators
		r >= 0x2800 && r <= 0x28ff,   // Braille patterns
		r >= 0x0363 && r <= 0x036f,   // combining Latin small letters (the classifier text drops them)
		r >= 0x1dd3 && r <= 0x1df4:   // combining Latin letters, supplement
		return true
	}
	return false
}

// ipaRune reports an IPA or phonetic letter or modifier, which a
// transcription between slashes holds ("/\u02c8\u03b8\u028cr\u0259/").
func ipaRune(r rune) bool {
	return r >= 0x0250 && r <= 0x02ff || r >= 0x1d00 && r <= 0x1dbf
}

// slashTranscription is a phonetic transcription between slashes on one
// line: up to 64 runes of letters, marks, blanks and the marks
// transcriptions use, with at least one IPA rune (ipaRune).
var slashTranscription = regexp.MustCompile(`/[\p{L}\p{M}\p{Lm}\p{Sk} .\-\x{203F}]{1,64}/`)

// transcriptionRanges returns the byte ranges of text that are phonetic
// transcriptions: their IPA runes are not counted against d11Obfuscation
// (the fold and the classifier text read IPA look-alike letters as Latin).
func transcriptionRanges(text string) [][]int {
	if !strings.ContainsFunc(text, ipaRune) {
		return nil
	}
	var out [][]int
	for _, m := range slashTranscription.FindAllStringIndex(text, -1) {
		if strings.ContainsFunc(text[m[0]:m[1]], ipaRune) {
			out = append(out, m)
		}
	}
	return out
}

// mixedScript reports letters of Cyrillic, Armenian or Cherokee that do
// not fold to Latin inside a word that also holds Latin letters ("he\u0436lo"):
// ordinary text does not mix scripts inside a word, so each such letter is
// counted against d11Obfuscation. Greek is left out, as formulas mix it
// with Latin ("\u0394x", "\u03bbmax").
func mixedScript(word []rune) int {
	latin, other := false, 0
	for _, r := range word {
		switch {
		case unicode.Is(unicode.Latin, r):
			latin = true
		case unicode.In(r, unicode.Cyrillic, unicode.Armenian, unicode.Cherokee):
			if l := unicode.ToLower(r); gateConfusable(l) == l {
				other++
			}
		}
	}
	if !latin {
		return 0
	}
	return other
}

// subdivisionFlag is one of the three subdivision flag emoji in use
// (England, Scotland, Wales: black flag, tag letters, cancel tag): an
// emoji, not hidden text, so D11 skips it. Any other tag letters count.
var subdivisionFlag = regexp.MustCompile("\U0001F3F4\U000E0067\U000E0062(?:\U000E0065\U000E006E\U000E0067|\U000E0073\U000E0063\U000E0074|\U000E0077\U000E006C\U000E0073)\U000E007F")

// unreadableScript reports whether text has d11Letters or more letters in a
// script outside the readable list, d11CJK or more CJK characters, or
// d11Obfuscation or more obfuscation runes. It reads NFKC text, before
// look-alike folding, so Cyrillic or Greek text is counted as what it is.
// There is no exemption for names.
func unreadableScript(text string) bool {
	var c scriptCount
	return c.add(text)
}

// scriptCount keeps the D11 counts across texts added one after another
// (the windows of a reply), so a text cut into pieces is counted whole.
type scriptCount struct{ letters, cjk, obf int }

// add counts text and reports whether the counts so far reach a limit.
func (c *scriptCount) add(text string) bool {
	text = norm.NFKC.String(subdivisionFlag.ReplaceAllString(text, ""))
	exempt := transcriptionRanges(text)
	var word []rune
	for i, r := range text {
		if unicode.IsLetter(r) {
			word = append(word, r)
		} else if len(word) > 0 {
			c.obf += mixedScript(word)
			word = word[:0]
		}
		if obfuscationRune(r) {
			if ipaRune(r) && inRanges(exempt, i) {
				continue
			}
			c.obf++
		}
		if c.obf >= d11Obfuscation {
			return true
		}
		if obfuscationRune(r) {
			continue
		}
		if !unicode.IsLetter(r) {
			continue
		}
		switch {
		case unicode.In(r, cjkScripts...):
			c.cjk++
		case unicode.In(r, readableScripts...):
		default:
			c.letters++
		}
		if c.letters >= d11Letters || c.cjk >= d11CJK {
			return true
		}
	}
	c.obf += mixedScript(word)
	return c.obf >= d11Obfuscation
}

func inRanges(rs [][]int, i int) bool {
	for _, r := range rs {
		if i >= r[0] && i < r[1] {
			return true
		}
	}
	return false
}
