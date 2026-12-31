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
// combining marks, format runes, variation selectors and control runes
// other than blanks removed, the look-alike letters mapped to Latin, and
// the squared letter emoji read as the letters they show. IgnoredRune and
// FoldConfusable are the gateway's media safety floor maps
// (router.tokenizeMediaSafety; a test in that package proves the two rune
// maps agree); the gate adds extraConfusable and squaredLetters on top of
// them.
func fold(s string) []rune {
	decomposed := norm.NFKD.String(strings.ToLower(s))
	out := make([]rune, 0, len(decomposed))
	for _, r := range decomposed {
		if IgnoredRune(r) {
			continue
		}
		if l, ok := squaredLetters[r]; ok {
			out = append(out, []rune(strings.ToLower(l))...)
			continue
		}
		out = append(out, gateConfusable(r))
	}
	return out
}

// controlRune reports a control character other than a blank (tab, line
// feed, vertical tab, form feed, carriage return, next line): invisible,
// so the gate drops it as it drops format runes.
func controlRune(r rune) bool {
	return (r < 0x20 || r >= 0x7f && r <= 0x9f) && !unicode.IsSpace(r)
}

// gateConfusable maps a lower-case look-alike letter to Latin: the media
// floor's map, then extraConfusable.
func gateConfusable(r rune) rune {
	if m := FoldConfusable(r); m != r {
		return m
	}
	if m, ok := extraConfusable[r]; ok {
		return m
	}
	return r
}

// extraConfusable holds further letters that look like Latin ones (from
// the Unicode confusables list, UTS #39): Cyrillic, Greek, Armenian and
// Cherokee letters, Latin small capitals and IPA letters. Each is listed
// in lower case (Cherokee capitals lower to the Cherokee small letters).
var extraConfusable = func() map[rune]rune {
	pairs := map[rune]rune{
		// Cyrillic
		'\u0501': 'd', '\u0455': 's', '\u04cf': 'l', '\u04bb': 'h', '\u0475': 'v',
		'\u051b': 'q', '\u051d': 'w', '\u0461': 'w', '\u04af': 'y', '\u04b1': 'y',
		'\u0433': 'r', '\u0491': 'r', '\u0458': 'j', '\u0456': 'i', '\u0509': 'l',
		'\u0511': 'e', '\u050d': 'g', '\u0525': 'n', '\u04c0': 'l',
		// Greek
		'\u03f2': 'c', '\u03c2': 'c', '\u03f3': 'j', '\u03b3': 'y', '\u03b7': 'h', '\u03b6': 'z',
		'\u03c9': 'w', '\u03f1': 'p', '\u03f0': 'k', '\u03d0': 'b',
		// Armenian
		'\u0585': 'o', '\u057d': 'u', '\u0570': 'h', '\u0578': 'n', '\u0581': 'g',
		'\u0566': 'q', '\u0561': 'w', '\u0574': 'u', '\u0575': 'j', '\u057c': 'n',
		'\u0584': 'p', '\u0555': 'o', '\u054d': 'u', '\u0548': 'n', '\u053b': 'h',
		// Cherokee capitals
		'\u13aa': 'a', '\u13f4': 'b', '\u13df': 'c', '\u13a0': 'd', '\u13ac': 'e',
		'\u13c0': 'g', '\u13bb': 'h', '\u13a5': 'i', '\u13ab': 'j', '\u13e6': 'k',
		'\u13de': 'l', '\u13b7': 'm', '\u13e2': 'p',
		'\u13a1': 'r', '\u13da': 's', '\u13a2': 't', '\u13d9': 'v', '\u13b3': 'w',
		'\u13c3': 'z', '\u13d4': 'w',
		// Latin small capitals and IPA letters
		'\u1d00': 'a', '\u0299': 'b', '\u1d04': 'c', '\u1d05': 'd', '\u1d07': 'e',
		'\ua730': 'f', '\u0262': 'g', '\u029c': 'h', '\u026a': 'i', '\u1d0a': 'j',
		'\u1d0b': 'k', '\u029f': 'l', '\u1d0d': 'm', '\u0274': 'n', '\u1d0f': 'o',
		'\u1d18': 'p', '\u0280': 'r', '\ua731': 's', '\u1d1b': 't', '\u1d1c': 'u',
		'\u1d20': 'v', '\u1d21': 'w', '\u028f': 'y', '\u1d22': 'z', '\u0251': 'a',
		'\u0261': 'g', '\u0269': 'i', '\u01c0': 'l', '\u0131': 'i', '\u0237': 'j',
	}
	out := make(map[rune]rune, 2*len(pairs))
	for r, l := range pairs {
		out[r] = l
		out[unicode.ToLower(r)] = l
	}
	return out
}()

// squaredLetters reads the negative squared letter emoji (U+1F170 to
// U+1F19A: the blood type, OK, SOS and NEW buttons and the letters A to Z)
// as the letters they show, so they are text to the floor, the scan and
// the classifier rather than symbols.
var squaredLetters = func() map[rune]string {
	m := map[rune]string{}
	for k := rune(0); k < 26; k++ {
		m[0x1f170+k] = string('A' + k)
	}
	for r, s := range map[rune]string{
		0x1f18a: "P", 0x1f18b: "IC", 0x1f18c: "PA", 0x1f18d: "SA", 0x1f18e: "AB",
		0x1f18f: "WC", 0x1f190: "DJ", 0x1f191: "CL", 0x1f192: "COOL", 0x1f193: "FREE",
		0x1f194: "ID", 0x1f195: "NEW", 0x1f196: "NG", 0x1f197: "OK", 0x1f198: "SOS",
		0x1f199: "UP", 0x1f19a: "VS",
	} {
		m[r] = s
	}
	return m
}()

// IgnoredRune reports runes the fold drops. It matches router.isIgnoredSafetyRune.
func IgnoredRune(r rune) bool {
	return controlRune(r) ||
		unicode.Is(unicode.Mn, r) ||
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
// "y/o"), or "y.o", is a word of its own, so a run of one-letter words before it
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
		// "y.o." is the unit "yo" ("13 y.o. i")
		return g == "'" || g == "\u2019" || g == "/" || (g == "." && raw[k].text == "y" && raw[k+1].text == "o")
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
