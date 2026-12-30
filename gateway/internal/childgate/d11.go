package childgate

import (
	"regexp"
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
// already NFKC, so precomposed accented letters are not counted).
func obfuscationRune(r rune) bool {
	switch {
	case r >= 0x02b9 && r <= 0x02bf, r >= 0x02c8 && r <= 0x02cc:
		return false // apostrophe-like and stress letters (okina, transliteration)
	case r >= 0xe0000 && r <= 0xe007f, // tag characters (invisible ASCII)
		r >= 0xe0100 && r <= 0xe01ef: // variation selectors supplement (byte smuggling)
		return true
	case r >= 0x0250 && r <= 0x02ff, // IPA extensions, spacing modifier letters
		r >= 0x1d00 && r <= 0x1dbf,   // phonetic extensions (small capitals)
		r >= 0xa720 && r <= 0xa7ff,   // Latin extended-D (small capitals, look-alike colon)
		r >= 0x2460 && r <= 0x24ff,   // enclosed alphanumerics
		r >= 0x2776 && r <= 0x2793,   // dingbat circled digits
		r >= 0x1f100 && r <= 0x1f1e5, // enclosed alphanumeric supplement, before the regional indicators
		r >= 0x2800 && r <= 0x28ff,   // Braille patterns
		r >= 0x0363 && r <= 0x036f,   // combining Latin small letters (the classifier text drops them)
		r >= 0x1dd3 && r <= 0x1df4:   // combining Latin letters, supplement
		return true
	}
	return false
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
	text = subdivisionFlag.ReplaceAllString(text, "")
	for _, r := range norm.NFKC.String(text) {
		if obfuscationRune(r) {
			c.obf++
			if c.obf >= d11Obfuscation {
				return true
			}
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
	return false
}
