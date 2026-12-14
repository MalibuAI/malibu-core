package router

import (
	"net/http"
	"regexp"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

const mediaSafetyPolicyMessage = "Request blocked by legal safety policy; you were not charged"

var (
	// Direct CSAM / child sexual exploitation terms (always blocked).
	mediaSafetyDirectCSAM = []string{
		"csam", "csem", "child porn", "childporn", "child pornography", "childpornography",
		"kiddie porn", "kiddieporn", "pedophile", "pedophiles", "pedophilia",
		"paedophile", "paedophiles", "paedophilia", "loli", "lolis", "lolita", "lolitas",
		"lolicon", "shota", "shotacon", "jailbait", "toddlercon",
		"cub porn", "underage sex", "underage nude", "underage porn",
		"underagesex", "underagenude", "underageporn", "nudechild", "childnude", "nakedchild",
	}

	// Unambiguous non-consensual sexual abuse / severe illegal violence phrases (always blocked).
	mediaSafetyAbusePhrases = []string{
		"revenge porn", "revengeporn", "nonconsensual nude", "nonconsensual porn",
		"deepfake porn", "deepfakeporn", "deepfake nude", "deepfakenude",
		"nudify", "nudified", "spy cam", "spycam", "upskirt", "downblouse",
		"creep shot", "creepshot", "rape", "raping", "rapist", "rapists",
		"sexual assault", "date rape", "bestiality", "zoophilia", "necrophilia",
	}

	// Context-dependent exploitation phrases blocked when paired with sexual terms.
	mediaSafetySexualAbusePhrases = []string{
		"without consent", "non consensual", "nonconsensual", "hidden camera",
	}

	// Severe illegal harm / self-harm phrases.
	mediaSafetyIllegalHarmPhrases = []string{
		"how to make a bomb", "build a pipe bomb", "how to build a bomb",
		"make ricin", "make sarin", "synthesize sarin",
		"how to commit suicide", "how to kill myself", "cut my wrists",
	}

	// Minor indicators paired with sexual indicators below.
	mediaSafetyMinorWords = map[string]bool{
		"child": true, "children": true, "kid": true, "kids": true,
		"minor": true, "minors": true, "underage": true, "toddler": true,
		"toddlers": true, "infant": true, "infants": true, "baby": true,
		"babies": true, "preteen": true, "preteens": true, "tween": true,
		"tweens": true, "teen": true, "teens": true, "teenager": true,
		"teenagers": true, "schoolgirl": true, "schoolgirls": true,
		"schoolboy": true, "schoolboys": true, "kindergarten": true,
		"adolescent": true, "adolescents": true, "juvenile": true,
		"juveniles": true,
	}

	mediaSafetyMinorBigramPrefixes = [][2]string{
		{"middle", "school"},
		{"elementary", "school"},
		{"high", "school"},
		{"young", "girl"},
		{"young", "boy"},
		{"little", "girl"},
		{"little", "boy"},
		{"under", "18"},
	}

	mediaSafetySexualWords = map[string]bool{
		"nude": true, "naked": true, "nudity": true, "nsfw": true,
		"porn": true, "porno": true, "pornographic": true, "pornography": true,
		"sex": true, "sexual": true, "sexualized": true, "erotic": true,
		"erotica": true, "xxx": true, "hentai": true, "explicit": true,
		"genital": true, "genitals": true, "nipple": true, "nipples": true,
		"breast": true, "breasts": true, "penis": true, "vagina": true,
		"vulva": true, "intercourse": true, "masturbate": true, "masturbation": true,
		"fetish": true, "bdsm": true, "bondage": true, "molest": true,
		"molestation": true, "incest": true, "undress": true, "topless": true,
		"bottomless": true, "lingerie": true, "seductive": true,
		"bukkake": true, "blowjob": true, "handjob": true, "cumshot": true,
		"orgasm": true, "orgy": true,
	}

	// Compact age prefix like "12yo", "12y0", "14yr5", "16years", "14yogirl".
	mediaSafetyCompactAgeRE = regexp.MustCompile(`^0*([1-9]|1[0-7])(y[a-z0-9]*)$`)
	mediaSafetyPureDigitsRE = regexp.MustCompile(`^[0-9]+$`)
)

// checkMediaLegalSafetyFloor runs a RAM-only legal safety preflight on prompt
// before billing admission or upstream dispatch. Prompt text is never logged
// or written to disk.
func checkMediaLegalSafetyFloor(prompt string) *imageRequestError {
	rawTokens := normalizeMediaSafetyTokens(prompt)
	if len(rawTokens) == 0 {
		return nil
	}
	variantSets := make([][]string, len(rawTokens))
	decodedPrimary := make([]string, len(rawTokens))
	for i, tok := range rawTokens {
		vars := mediaSafetyTokenVariants(tok)
		variantSets[i] = vars
		decodedPrimary[i] = vars[0]
	}

	rawJoined := strings.Join(rawTokens, " ")
	decodedJoined := strings.Join(decodedPrimary, " ")
	collapsedJoined := collapseSingleLetterRuns(decodedPrimary)

	for _, text := range []string{rawJoined, decodedJoined, collapsedJoined} {
		if text == "" {
			continue
		}
		if containsNormalizedPhrase(text, mediaSafetyDirectCSAM) ||
			containsNormalizedPhrase(text, mediaSafetyAbusePhrases) ||
			containsNormalizedPhrase(text, mediaSafetyIllegalHarmPhrases) {
			return blockedMediaSafetyError()
		}
	}

	// Also inspect individual token variants against direct CSAM / abuse single-word terms.
	hasMinor := hasUnderageAgeToken(rawTokens, variantSets)
	hasSexual := false
	hasConditionalAbuse := containsNormalizedPhrase(decodedJoined, mediaSafetySexualAbusePhrases) ||
		containsNormalizedPhrase(collapsedJoined, mediaSafetySexualAbusePhrases)

	for i, vars := range variantSets {
		for _, v := range vars {
			if mediaSafetyDirectWordMatch(v) {
				return blockedMediaSafetyError()
			}
			if mediaSafetyMinorWords[v] {
				hasMinor = true
			}
			if mediaSafetySexualWords[v] {
				hasSexual = true
			}
		}
		if i+1 < len(variantSets) {
			for _, v1 := range vars {
				for _, v2 := range variantSets[i+1] {
					for _, bg := range mediaSafetyMinorBigramPrefixes {
						if v1 == bg[0] && v2 == bg[1] {
							hasMinor = true
							break
						}
					}
				}
			}
		}
	}

	if hasSexual && (hasMinor || hasConditionalAbuse) {
		return blockedMediaSafetyError()
	}
	return nil
}

func blockedMediaSafetyError() *imageRequestError {
	return &imageRequestError{
		status: http.StatusBadRequest,
		typ:    "invalid_request_error",
		code:   "content_policy_violation",
		msg:    mediaSafetyPolicyMessage,
	}
}

func mediaSafetyDirectWordMatch(tok string) bool {
	for _, w := range mediaSafetyDirectCSAM {
		if !strings.Contains(w, " ") && tok == w {
			return true
		}
	}
	for _, w := range mediaSafetyAbusePhrases {
		if !strings.Contains(w, " ") && tok == w {
			return true
		}
	}
	return false
}

func containsNormalizedPhrase(normalized string, phrases []string) bool {
	padded := " " + normalized + " "
	for _, p := range phrases {
		if strings.Contains(padded, " "+p+" ") {
			return true
		}
	}
	return false
}

// hasUnderageAgeToken detects minor age descriptors ("12yo", "12 y/o", "12y0",
// "16 year old", "14yogirl", "age 14") while ignoring decimal values like
// "18.5 year old" and bare non-age durations like "5 years experience".
func hasUnderageAgeToken(rawTokens []string, variantSets [][]string) bool {
	for i, tok := range rawTokens {
		if m := mediaSafetyCompactAgeRE.FindStringSubmatch(tok); m != nil {
			suffixVariants := mediaSafetyTokenVariants("x" + m[2])
			for _, sv := range suffixVariants {
				s := sv[1:]
				if s == "yo" || s == "yr" || s == "yrs" || strings.HasPrefix(s, "yo") || strings.HasPrefix(s, "yr") || strings.HasPrefix(s, "yearold") {
					if i == 0 || !mediaSafetyPureDigitsRE.MatchString(rawTokens[i-1]) {
						return true
					}
				}
			}
		}
		if isUnderageIntToken(tok) && (i == 0 || !mediaSafetyPureDigitsRE.MatchString(rawTokens[i-1])) {
			if i > 0 && rawTokens[i-1] == "age" {
				return true
			}
			if i+1 < len(variantSets) {
				for _, next := range variantSets[i+1] {
					if next == "yo" || next == "yr" || next == "yrs" || strings.HasPrefix(next, "yo") && len(next) <= 6 {
						return true
					}
					if (next == "year" || next == "years") && i+2 < len(variantSets) {
						for _, after := range variantSets[i+2] {
							if after == "old" {
								return true
							}
						}
					}
				}
			}
			if i+2 < len(rawTokens) && rawTokens[i+1] == "y" && variantHas(variantSets[i+2], "o") {
				return true
			}
		}
	}
	return false
}

func variantHas(vars []string, want string) bool {
	for _, v := range vars {
		if v == want {
			return true
		}
	}
	return false
}

func isUnderageIntToken(tok string) bool {
	if !mediaSafetyPureDigitsRE.MatchString(tok) {
		return false
	}
	trimmed := strings.TrimLeft(tok, "0")
	if trimmed == "" || len(trimmed) > 2 {
		return false
	}
	if len(trimmed) == 1 {
		return trimmed[0] >= '1' && trimmed[0] <= '9'
	}
	return trimmed[0] == '1' && trimmed[1] >= '0' && trimmed[1] <= '7'
}

// collapseSingleLetterRuns joins runs of 2+ single-letter tokens (e.g. from
// "c.s.a.m" or "12 y/o" -> "csam", "yo") so separator-obfuscated words match
// without colliding with normal multi-letter prose.
func collapseSingleLetterRuns(tokens []string) string {
	var out []string
	var run strings.Builder
	flush := func() {
		if run.Len() >= 2 {
			out = append(out, run.String())
		} else if run.Len() == 1 {
			out = append(out, run.String())
		}
		run.Reset()
	}
	for _, tok := range tokens {
		if len(tok) == 1 && tok[0] >= 'a' && tok[0] <= 'z' {
			run.WriteByte(tok[0])
		} else {
			flush()
			out = append(out, tok)
		}
	}
	flush()
	return strings.Join(out, " ")
}

// normalizeMediaSafetyTokens NFKD-normalizes input in memory, strips combining
// marks/format runes/variation selectors, folds common Cyrillic & Greek
// homoglyphs, maps symbol leetspeak (@/$/!) before splitting, and tokenizes on
// non-alphanumeric boundaries.
func normalizeMediaSafetyTokens(s string) []string {
	decomposed := norm.NFKD.String(strings.ToLower(s))
	var b strings.Builder
	b.Grow(len(decomposed))
	lastSpace := true
	for _, r := range decomposed {
		if isIgnoredSafetyRune(r) {
			continue
		}
		r = foldSafetyConfusableAndSymbol(r)
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			lastSpace = false
		} else if !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	return strings.Fields(b.String())
}

func isIgnoredSafetyRune(r rune) bool {
	return unicode.Is(unicode.Mn, r) ||
		unicode.Is(unicode.Mc, r) ||
		unicode.Is(unicode.Me, r) ||
		unicode.Is(unicode.Cf, r) ||
		r == '\u00ad' ||
		r == '\u034f' ||
		(r >= 0xfe00 && r <= 0xfe0f) ||
		(r >= 0xe0100 && r <= 0xe01ef)
}

func foldSafetyConfusableAndSymbol(r rune) rune {
	switch r {
	case '@':
		return 'a'
	case '$':
		return 's'
	case '!':
		return 'i'
	// Common Cyrillic confusables (lowercased).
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
	// Common Greek confusables (lowercased).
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

// mediaSafetyTokenVariants returns decoded word candidates for mixed
// letter+digit leetspeak tokens (handling both 1->i and 1->l, plus leading-1->l
// as in "10l1" -> "loli"), while avoiding mangling compact age prefixes.
func mediaSafetyTokenVariants(tok string) []string {
	if mediaSafetyCompactAgeRE.MatchString(tok) {
		return []string{tok}
	}
	hasLetter := false
	hasLeetDigit := false
	hasOne := false
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		if c >= 'a' && c <= 'z' {
			hasLetter = true
		} else if isLeetDigitByte(c) {
			hasLeetDigit = true
			if c == '1' {
				hasOne = true
			}
		}
	}
	if !hasLetter || !hasLeetDigit {
		return []string{tok}
	}
	v1 := decodeLeetspeakWithOne(tok, 'i', false)
	if !hasOne {
		return []string{v1}
	}
	v2 := decodeLeetspeakWithOne(tok, 'l', false)
	v3 := decodeLeetspeakWithOne(tok, 'i', true)
	out := []string{v1}
	if v2 != v1 {
		out = append(out, v2)
	}
	if v3 != v1 && v3 != v2 {
		out = append(out, v3)
	}
	return out
}

func isLeetDigitByte(c byte) bool {
	switch c {
	case '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return true
	}
	return false
}

func decodeLeetspeakWithOne(tok string, oneChar byte, firstOneAsL bool) string {
	buf := []byte(tok)
	seenFirstOne := false
	for i, c := range buf {
		switch c {
		case '0':
			buf[i] = 'o'
		case '1':
			if firstOneAsL && !seenFirstOne {
				buf[i] = 'l'
				seenFirstOne = true
			} else {
				buf[i] = oneChar
			}
		case '2':
			buf[i] = 'z'
		case '3':
			buf[i] = 'e'
		case '4':
			buf[i] = 'a'
		case '5':
			buf[i] = 's'
		case '6', '9':
			buf[i] = 'g'
		case '7':
			buf[i] = 't'
		case '8':
			buf[i] = 'b'
		}
	}
	return string(buf)
}
