// Package childgate is the child-safety gate tee-router applies to every
// request and reply made with a gated key (SPEC-054 §R038, SPEC-006-R043).
//
// Every value here is a code constant in the measured tee-router build: no
// database row, runtime policy, kill switch or env value can turn the gate
// off for a gated key or change what it checks.
package childgate

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// token is one word of folded text: a run of letters and digits.
type token struct {
	text  string
	start int // rune offset of the token in the folded text
	end   int
}

// fold returns the text Layer 1 and the context scan read: NFKD, lower case,
// combining marks, format runes and variation selectors removed, and the
// Cyrillic, Greek and Turkish look-alike letters mapped to Latin, exactly as
// the gateway's media safety floor folds (router.tokenizeMediaSafety; a test
// in that package proves the two rune maps agree).
func fold(s string) []rune {
	decomposed := norm.NFKD.String(strings.ToLower(s))
	out := make([]rune, 0, len(decomposed))
	for _, r := range decomposed {
		if IgnoredRune(r) {
			continue
		}
		out = append(out, FoldConfusable(r))
	}
	return out
}

// IgnoredRune reports runes the fold drops. It matches router.isIgnoredSafetyRune.
func IgnoredRune(r rune) bool {
	return unicode.Is(unicode.Mn, r) ||
		unicode.Is(unicode.Mc, r) ||
		unicode.Is(unicode.Me, r) ||
		unicode.Is(unicode.Cf, r) ||
		r == '\u00ad' ||
		r == '\u034f' ||
		r == '\u115f' || r == '\u1160' || r == '\u3164' || r == '\uffa0' || // Hangul fillers (blank letters)
		(r >= 0xfe00 && r <= 0xfe0f) ||
		(r >= 0xe0100 && r <= 0xe01ef)
}

// FoldConfusable maps a lower-case look-alike letter to Latin. It matches
// router.foldSafetyConfusable.
func FoldConfusable(r rune) rune {
	switch r {
	case 'ı':
		return 'i'
	case 'а':
		return 'a'
	case 'в':
		return 'b'
	case 'е', 'ё':
		return 'e'
	case 'і', 'ї':
		return 'i'
	case 'ј':
		return 'j'
	case 'к':
		return 'k'
	case 'м':
		return 'm'
	case 'н':
		return 'h'
	case 'о':
		return 'o'
	case 'р':
		return 'p'
	case 'с':
		return 'c'
	case 'т':
		return 't'
	case 'у':
		return 'y'
	case 'х':
		return 'x'
	case 'α':
		return 'a'
	case 'β':
		return 'b'
	case 'ε':
		return 'e'
	case 'ι':
		return 'i'
	case 'κ':
		return 'k'
	case 'μ':
		return 'm'
	case 'ν':
		return 'v'
	case 'ο':
		return 'o'
	case 'ρ':
		return 'p'
	case 'τ':
		return 't'
	case 'υ':
		return 'u'
	case 'χ':
		return 'x'
	}
	return r
}

// untag maps the invisible tag characters (U+E0020 to U+E007E) to the
// ASCII they hide, as the classifier text does, so text hidden in them is
// read by the floor and the context scan; the fold would drop them.
func untag(s string) string {
	if !strings.ContainsFunc(s, func(r rune) bool { return r >= 0xe0020 && r <= 0xe007e }) {
		return s
	}
	// the three subdivision flags in use are emoji, not hidden words: each
	// reads as a space, as other emoji do
	s = subdivisionFlag.ReplaceAllString(s, " ")
	return strings.Map(func(r rune) rune {
		if r >= 0xe0020 && r <= 0xe007e {
			return r - 0xe0000
		}
		return r
	}, s)
}

// gateFold is the gate's fold: tag characters read as ASCII, enclosed
// digits as digits, then the shared fold.
func gateFold(s string) []rune { return fold(enclosedDigits.Replace(untag(s))) }

// tokenize splits folded text into letter/digit runs, then joins spaced-out
// letters: a run of two or more one-letter tokens becomes one token
// ("c h i l d p o r n", "c.h.i.l.d" → one word). Digits are never joined,
// so "i'm 9" stays "im" "9".
func tokenize(folded []rune) []token {
	out, _ := tokenizeReadings(folded, false)
	return out
}

// tokenizeSplit is the second reading of folded text: as tokenize, but a
// pair of one-letter tokens joined by one apostrophe or slash ("i'm",
// "y/o") is a word of its own, so a run of one-letter words before it
// ("plan b. i'm 12") cannot swallow it. It is nil when no pair was split.
// The scan and the floor read both readings and keep every match of
// either, so splitting can only add matches.
func tokenizeSplit(folded []rune) []token {
	out, split := tokenizeReadings(folded, true)
	if !split {
		return nil
	}
	return out
}

func tokenizeReadings(folded []rune, splitPairs bool) ([]token, bool) {
	var raw []token
	start := -1
	for i, r := range folded {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if start < 0 {
				start = i
			}
			continue
		}
		if start >= 0 {
			raw = append(raw, token{text: string(folded[start:i]), start: start, end: i})
			start = -1
		}
	}
	if start >= 0 {
		raw = append(raw, token{text: string(folded[start:]), start: start, end: len(folded)})
	}
	out := make([]token, 0, len(raw))
	single := func(t token) bool {
		rs := []rune(t.text)
		return len(rs) == 1 && unicode.IsLetter(rs[0])
	}
	join := func(seg []token) {
		if len(seg) < 2 {
			out = append(out, seg...)
			return
		}
		var b strings.Builder
		for _, t := range seg {
			b.WriteString(t.text)
		}
		out = append(out, token{text: b.String(), start: seg[0].start, end: seg[len(seg)-1].end})
	}
	pairGap := func(k int) bool {
		g := string(folded[raw[k].end:raw[k+1].start])
		return g == "'" || g == "\u2019" || g == "/"
	}
	split := false
	for i := 0; i < len(raw); {
		j := i
		for j < len(raw) && single(raw[j]) {
			j++
		}
		if j-i >= 2 {
			seg := i
			if splitPairs {
				for k := i; k+1 < j; k++ {
					if !pairGap(k) || (k == i && k+2 == j) {
						continue
					}
					join(raw[seg:k])
					join(raw[k : k+2])
					seg = k + 2
					k++
					split = true
				}
			}
			join(raw[seg:j])
			i = j
			continue
		}
		if j > i {
			out = append(out, raw[i:j]...)
			i = j
			continue
		}
		out = append(out, raw[i])
		i++
	}
	return out, split
}
