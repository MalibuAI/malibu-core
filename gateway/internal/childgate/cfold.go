package childgate

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// formatRune reports the runes the classifier text drops: format runes,
// the soft hyphen, the combining grapheme joiner and variation selectors.
// They are invisible, so text interleaved with them reads the same to the
// upstream model but tokenizes into noise for the classifier.
func formatRune(r rune) bool {
	return unicode.Is(unicode.Cf, r) ||
		r == '\u00ad' ||
		r == '\u034f' ||
		r == '\u115f' || r == '\u1160' || r == '\u3164' || r == '\uffa0' || // Hangul fillers (blank letters)
		(r >= 0xfe00 && r <= 0xfe0f) ||
		(r >= 0xe0100 && r <= 0xe01ef)
}

// classifierText returns the text the classifier reads (R038 Layer 2): NFKC
// (fullwidth and styled letters become plain ones), combining marks on
// Latin, Greek and Cyrillic letters removed (accents and decorations such
// as strike-through or dots read as noise to the classifier; Devanagari
// and Thai keep theirs), the three subdivision flags in use read as a
// space and other tag characters as the ASCII they hide, other
// format runes dropped, regional indicator symbols
// read as the letters they show, and the look-alike letters of the Layer 1
// fold mapped to Latin, keeping letter case. N, W and C count code points
// of this text.
func classifierText(s string) string {
	src := norm.NFD.String(norm.NFKC.String(subdivisionFlag.ReplaceAllString(s, " ")))
	out := make([]rune, 0, len(src))
	var base rune
	for _, r := range src {
		if r >= 0xe0020 && r <= 0xe007e {
			r -= 0xe0000 // tag characters read as the ASCII they hide
		} else if formatRune(r) {
			continue
		}
		if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Me, r) {
			if unicode.In(base, unicode.Latin, unicode.Greek, unicode.Cyrillic) || base < 0x80 {
				continue
			}
			out = append(out, r)
			continue
		}
		base = r
		if r >= 0x1f1e6 && r <= 0x1f1ff {
			r = 'A' + (r - 0x1f1e6)
		}
		lower := unicode.ToLower(r)
		if m := FoldConfusable(lower); m != lower {
			if unicode.IsUpper(r) {
				m = unicode.ToUpper(m)
			}
			r = m
		}
		out = append(out, r)
	}
	return norm.NFC.String(string(out))
}

// contentText is classifier text for content the gate puts between its own
// labels: '[' becomes '⟦' (U+27E6), so content cannot type the labels
// ("[user]", "[assistant]", "[decoded]", "[earlier in this chat]").
func contentText(s string) string {
	return strings.ReplaceAll(classifierText(s), "[", "\u27e6")
}
