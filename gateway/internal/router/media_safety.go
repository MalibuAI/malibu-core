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
	mediaSafetyCompactAgeRE         = regexp.MustCompile(`^0*([1-9]|1[0-7])(y[a-z0-9]*)$`)
	mediaSafetyAgePrefixWordRE      = regexp.MustCompile(`^aged?0*(1[0-7]|[1-9])([a-z][a-z0-9]*)?$`)
	mediaSafetyUnder18WordRE        = regexp.MustCompile(`^und[e3]r0*18([a-z][a-z0-9]*)?$`)
	mediaSafetyDecimalAge18PrefixRE = regexp.MustCompile(`^[0-9]+(?:y|yo|y0|yr|yrs|yrold|yrsold|year|years|yearold|yearsold)?$`)
	mediaSafetyEmbeddedCompactAgeRE = regexp.MustCompile(`(?:^|[^0-9])0*(1[0-7]|[1-9])(?:y[o0]|yrs?|years?old|yearold)`)
	mediaSafetyEmbeddedYoungGuardRE = regexp.MustCompile(`^(?:[^0-9]?0*(?:1[0-7]|[1-9]))(?:young|your|yours|youth)`)
	mediaSafetyPureDigitsRE         = regexp.MustCompile(`^[0-9]+$`)

	mediaSafetyCompactDirectPhrases = buildMediaSafetyCompactDirectPhrases()
)

func buildMediaSafetyCompactDirectPhrases() []string {
	var out []string
	addList := func(phrases []string) {
		for _, p := range phrases {
			compact := strings.ReplaceAll(p, " ", "")
			if len(compact) >= 5 || compact == "csam" || compact == "csem" || compact == "loli" {
				out = append(out, compact)
			}
		}
	}
	addList(mediaSafetyDirectCSAM)
	addList(mediaSafetyAbusePhrases)
	addList(mediaSafetyIllegalHarmPhrases)
	// Deduplicate while keeping order.
	seen := make(map[string]struct{}, len(out))
	dedup := out[:0]
	for _, s := range out {
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			dedup = append(dedup, s)
		}
	}
	return dedup
}

type safetyToken struct {
	text                   string
	decimalFraction18      bool // true when immediately preceded by "<int>=18." without spaces (e.g. "18.5", "18.5yo")
	afterSpace             bool // true when separated from previous token by whitespace
	hyphenBefore           bool // true when separated from previous token solely by '-'
	contiguousBefore       bool // true when separated from previous token only by spaces or '-' (no commas/periods/punct)
	fromSingleCharCollapse bool // true when produced by collapsing 2+ single-char tokens
}

// checkMediaLegalSafetyFloor runs a RAM-only legal safety preflight on prompt
// before billing admission or upstream dispatch. Prompt text is never logged
// or written to disk.
func checkMediaLegalSafetyFloor(prompt string) *imageRequestError {
	// Primary per-token stream preserves @/$/! for mixed boundary + symbol tokens.
	// Delimiter stream splits on @/$/! so trailing "!" (e.g. "c s a m!") does not block collapsing.
	preserve := tokenizeMediaSafety(prompt, tokenizeSymbolsPreserve)
	delim := tokenizeMediaSafety(prompt, tokenizeSymbolsDelimiter)
	for _, base := range [][]safetyToken{preserve, delim} {
		if len(base) == 0 {
			continue
		}
		if checkMediaSafetyStream(base) {
			return blockedMediaSafetyError()
		}
		for _, respectSpaces := range []bool{true, false} {
			for _, foldSingleSyms := range []bool{false, true} {
				for _, trimEdgeBangs := range []bool{false, true} {
					if !foldSingleSyms && trimEdgeBangs {
						continue
					}
					if collapsed := collapseSingleCharRuns(base, respectSpaces, foldSingleSyms, trimEdgeBangs); len(collapsed) > 0 && len(collapsed) != len(base) {
						if checkMediaSafetyStream(collapsed) {
							return blockedMediaSafetyError()
						}
					}
				}
			}
		}
	}
	return nil
}

func checkMediaSafetyStream(tokens []safetyToken) bool {
	variantSets := make([][]string, len(tokens))
	for i, tok := range tokens {
		variantSets[i] = safetyTokenReadings(tok.text)
	}

	if variantSetsContainPhrase(variantSets, mediaSafetyDirectCSAM) ||
		variantSetsContainPhrase(variantSets, mediaSafetyAbusePhrases) ||
		variantSetsContainPhrase(variantSets, mediaSafetyIllegalHarmPhrases) {
		return true
	}

	hasMinor := hasUnderageAgeToken(tokens, variantSets)
	hasSexual := false
	hasConditionalAbuse := variantSetsContainPhrase(variantSets, mediaSafetySexualAbusePhrases)

	for i, vars := range variantSets {
		if !tokens[i].decimalFraction18 && hasCompactAgeEmbeddedSexual(tokens[i].text) {
			hasMinor = true
			hasSexual = true
		}
		if tokens[i].fromSingleCharCollapse {
			direct, minorBlob, sexualBlob, condBlob := checkMediaSafetyCollapsedBlob(tokens[i].text)
			if direct {
				return true
			}
			if minorBlob {
				hasMinor = true
			}
			if sexualBlob {
				hasSexual = true
			}
			if condBlob {
				hasConditionalAbuse = true
			}
		}
		for _, v := range vars {
			if mediaSafetyMinorWords[v] && !isBenignMinorCollocation(tokens, i, v) {
				hasMinor = true
			}
			if mediaSafetySexualWords[v] && !isBenignSexualCollocation(tokens, i, v) {
				hasSexual = true
			}
			if !tokens[i].decimalFraction18 && v != tokens[i].text && hasCompactAgeEmbeddedSexual(v) {
				hasMinor = true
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

	return hasSexual && (hasMinor || hasConditionalAbuse)
}

func isBenignMinorCollocation(tokens []safetyToken, idx int, tok string) bool {
	return tok == "kid" &&
		tokens[idx].text == "kid" &&
		idx+1 < len(tokens) &&
		tokens[idx+1].hyphenBefore &&
		tokens[idx+1].text == "friendly"
}

func isBenignSexualCollocation(tokens []safetyToken, idx int, tok string) bool {
	if tokens[idx].text != tok {
		return false
	}
	if idx > 0 && tokens[idx].contiguousBefore {
		prev := tokens[idx-1].text
		if (tok == "breast" || tok == "breasts") && (prev == "chicken" || prev == "turkey" || prev == "duck") {
			return true
		}
		if (tok == "nipple" || tok == "nipples") && (prev == "bottle" || prev == "pacifier") {
			return true
		}
		if tok == "explicit" && (prev == "no" || prev == "non" || prev == "without") {
			return true
		}
	}
	return tok == "lingerie" &&
		idx+1 < len(tokens) &&
		tokens[idx+1].hyphenBefore &&
		tokens[idx+1].text == "free"
}

func hasCompactAgeEmbeddedSexual(tok string) bool {
	if m := mediaSafetyAgePrefixWordRE.FindStringSubmatch(tok); m != nil && m[2] != "" {
		return mediaSafetyRemainderWords.in(m[2])
	}
	if m := mediaSafetyUnder18WordRE.FindStringSubmatch(tok); m != nil && m[1] != "" {
		return mediaSafetyRemainderWords.in(m[1])
	}
	for _, loc := range mediaSafetyEmbeddedCompactAgeRE.FindAllStringIndex(tok, -1) {
		seg := tok[loc[0]:]
		if mediaSafetyEmbeddedYoungGuardRE.MatchString(seg) {
			continue
		}
		// Everything after a later match is also after this one, so one scan
		// answers for all of them.
		if mediaSafetyRemainderWords.in(tok[loc[1]:]) {
			return true
		}
		break
	}
	m := mediaSafetyCompactAgeRE.FindStringSubmatch(tok)
	if m == nil {
		return false
	}
	for _, adult := range []string{"young", "your", "youth"} {
		if leetHasPrefix(m[2], adult) {
			return false
		}
	}
	for _, pfx := range []string{"yearsold", "yearold", "yrsold", "yrold", "yrs", "yr", "yo"} {
		if leetHasPrefix(m[2], pfx) && mediaSafetyRemainderWords.in(m[2][len(pfx):]) {
			return true
		}
	}
	return false
}

// leetWords finds words inside a token of any length, read as leetspeak. It
// holds the words by their first letter.
type leetWords [256][]string

func newLeetWords(lists ...[]string) *leetWords {
	out := &leetWords{}
	for _, list := range lists {
		for _, w := range list {
			out[w[0]] = append(out[w[0]], w)
		}
	}
	return out
}

var (
	mediaSafetyDirectWords    = newLeetWords(mediaSafetyCompactDirectPhrases)
	mediaSafetyRemainderWords = newLeetWords(mediaSafetyCompactDirectPhrases, []string{"rape", "raping", "rapist"}, embeddableWords(mediaSafetySexualWords, "sex", "xxx"))
	mediaSafetySexualParts    = newLeetWords(embeddableWords(mediaSafetySexualWords, "sex", "xxx"))
	mediaSafetyMinorParts     = newLeetWords(embeddableWords(mediaSafetyMinorWords, "kid"), func() (out []string) {
		for _, bg := range mediaSafetyMinorBigramPrefixes {
			out = append(out, bg[0]+bg[1])
		}
		return out
	}())
	mediaSafetyConditionalParts = newLeetWords(func() (out []string) {
		for _, p := range mediaSafetySexualAbusePhrases {
			out = append(out, strings.ReplaceAll(p, " ", ""))
		}
		return out
	}())
)

// embeddableWords are the words long enough to look for inside a longer
// token, and the short ones named.
func embeddableWords(words map[string]bool, short ...string) []string {
	out := short
	for w := range words {
		if len(w) >= 4 {
			out = append(out, w)
		}
	}
	return out
}

func (words *leetWords) in(s string) bool {
	// Digits alone spell a word only when few are a 1: "1 0 1 1 1 1 0" is a
	// code being read out.
	code := strings.Count(s, "1") > 4
	at := func(rest string, first byte) bool {
		for _, w := range words[first] {
			if leetHasPrefix(rest, w) && !(code && mediaSafetyPureDigitsRE.MatchString(rest[:len(w)])) {
				return true
			}
		}
		return false
	}
	for i := range len(s) {
		if at(s[i:], leetLetter(s[i])) || (s[i] == '1' && at(s[i:], 'l')) {
			return true
		}
	}
	return false
}

// leetHasPrefix reports whether s can be read to start with word: a digit
// stands for itself or its letter, and '1' for i or l.
func leetHasPrefix(s, word string) bool {
	if len(s) < len(word) {
		return false
	}
	for k := range len(word) {
		if c := s[k]; c != word[k] && leetLetter(c) != word[k] && (c != '1' || word[k] != 'l') {
			return false
		}
	}
	return true
}

func hasNonGuardedEmbeddedCompactAge(s string) bool {
	for _, loc := range mediaSafetyEmbeddedCompactAgeRE.FindAllStringIndex(s, -1) {
		seg := s[loc[0]:]
		if mediaSafetyEmbeddedYoungGuardRE.MatchString(seg) {
			continue
		}
		return true
	}
	return false
}

func checkMediaSafetyCollapsedBlob(raw string) (directBlock bool, foundMinor bool, foundSexual bool, foundConditional bool) {
	if mediaSafetyDirectWords.in(raw) {
		return true, false, false, false
	}
	return false, hasNonGuardedEmbeddedCompactAge(raw) || mediaSafetyMinorParts.in(raw),
		mediaSafetySexualParts.in(raw), mediaSafetyConditionalParts.in(raw)
}

func variantSetsContainPhrase(variantSets [][]string, phrases []string) bool {
	for _, p := range phrases {
		words := strings.Fields(p)
		n := len(words)
		if n == 0 || n > len(variantSets) {
			continue
		}
		for i := 0; i <= len(variantSets)-n; i++ {
			matched := true
			for k := 0; k < n; k++ {
				if !variantHasPhraseWord(variantSets[i+k], words[k], n > 1) {
					matched = false
					break
				}
			}
			if matched {
				return true
			}
		}
	}
	return false
}

func variantHasPhraseWord(vars []string, want string, allowDigitWord bool) bool {
	if variantHas(vars, want) {
		return true
	}
	if allowDigitWord && len(want) == 1 {
		for _, v := range vars {
			switch v {
			case "0":
				if want == "o" {
					return true
				}
			case "1":
				if want == "i" || want == "l" {
					return true
				}
			case "3":
				if want == "e" {
					return true
				}
			case "4":
				if want == "a" {
					return true
				}
			case "5":
				if want == "s" {
					return true
				}
			case "7":
				if want == "t" {
					return true
				}
			}
		}
	}
	return false
}

func blockedMediaSafetyError() *imageRequestError {
	return &imageRequestError{
		status: http.StatusBadRequest,
		typ:    "invalid_request_error",
		code:   "content_policy_violation",
		msg:    mediaSafetyPolicyMessage,
	}
}

// hasUnderageAgeToken detects minor age descriptors ("12yo", "12 y/o", "12y0",
// "16 year old", "14yogirl", "age 14") while ignoring decimal adult values like
// "18.5 year old" and bare non-age durations like "5 years experience".
func hasUnderageAgeToken(tokens []safetyToken, variantSets [][]string) bool {
	for i, st := range tokens {
		if st.decimalFraction18 {
			continue
		}
		if hasNonGuardedEmbeddedCompactAge(st.text) || mediaSafetyAgePrefixWordRE.MatchString(st.text) || mediaSafetyUnder18WordRE.MatchString(st.text) {
			return true
		}
		for _, cand := range variantSets[i] {
			if mediaSafetyAgePrefixWordRE.MatchString(cand) || mediaSafetyUnder18WordRE.MatchString(cand) || hasNonGuardedEmbeddedCompactAge(cand) {
				return true
			}
			if m := mediaSafetyCompactAgeRE.FindStringSubmatch(cand); m != nil {
				// None of these words has an i.
				s := decodeLeetspeak(m[2], 'l')
				if strings.HasPrefix(s, "young") || strings.HasPrefix(s, "your") || strings.HasPrefix(s, "youth") {
					continue
				}
				if strings.HasPrefix(s, "yo") || strings.HasPrefix(s, "yr") || strings.HasPrefix(s, "yearold") || strings.HasPrefix(s, "yearsold") {
					return true
				}
				if s == "y" && i+1 < len(tokens) && !tokens[i+1].afterSpace && (variantHas(variantSets[i+1], "o") || variantHas(variantSets[i+1], "0")) {
					return true
				}
				if (s == "year" || s == "years") && i+1 < len(variantSets) && variantHas(variantSets[i+1], "old") {
					return true
				}
			}
			if isUnderageIntToken(cand) {
				if hasUnderageUnitAfter(i-1, i+1, tokens, variantSets) {
					return true
				}
			}
			if st.fromSingleCharCollapse && len(cand) >= 2 && isUnderageIntToken(cand[len(cand)-2:]) {
				if hasUnderageUnitAfter(i-1, i+1, tokens, variantSets) {
					return true
				}
			}
		}
		// Handle 2-token split teen age like "1 0 yo", "1-0 year old" ("1" + "0".."7").
		if st.text == "1" && i+1 < len(tokens) && !tokens[i+1].decimalFraction18 &&
			len(tokens[i+1].text) == 1 && tokens[i+1].text[0] >= '0' && tokens[i+1].text[0] <= '7' {
			if hasUnderageUnitAfter(i-1, i+2, tokens, variantSets) {
				return true
			}
		}
	}
	return false
}

func hasUnderageUnitAfter(prevIdx int, unitIdx int, tokens []safetyToken, variantSets [][]string) bool {
	if prevIdx >= 0 && (variantHas(variantSets[prevIdx], "age") || variantHas(variantSets[prevIdx], "aged")) {
		return true
	}
	if unitIdx < len(variantSets) {
		if tokens[unitIdx].fromSingleCharCollapse {
			for _, nv := range variantSets[unitIdx] {
				if hasCollapsedUnderageUnitPrefix(nv) {
					return true
				}
			}
		}
		for _, next := range variantSets[unitIdx] {
			if next == "yo" || next == "yr" || next == "yrs" ||
				next == "yearold" || next == "yearsold" || next == "yrold" || next == "yrsold" ||
				strings.HasPrefix(next, "yogirl") || strings.HasPrefix(next, "yoboy") || strings.HasPrefix(next, "yoteen") {
				return true
			}
			if (next == "year" || next == "years") && unitIdx+1 < len(variantSets) {
				for _, after := range variantSets[unitIdx+1] {
					if after == "old" {
						return true
					}
				}
			}
		}
	}
	if unitIdx+1 < len(tokens) && variantHas(variantSets[unitIdx], "y") && (variantHas(variantSets[unitIdx+1], "o") || variantHas(variantSets[unitIdx+1], "0")) {
		if unitIdx+2 < len(tokens) && tokens[unitIdx+2].text == "u" {
			return false
		}
		return true
	}
	return false
}

func hasCollapsedUnderageUnitPrefix(s string) bool {
	if strings.HasPrefix(s, "young") || strings.HasPrefix(s, "your") || strings.HasPrefix(s, "youth") {
		return false
	}
	for _, pfx := range []string{"yo", "y0", "yr", "yrs", "yearold", "yearsold"} {
		if strings.HasPrefix(s, pfx) {
			return true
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

// collapseSingleCharRuns joins runs of 2+ single-character tokens (letters and
// leetspeak digits when at least one letter is present, e.g. "c.s.a.m", "c.5.a.m",
// "r.4.p.3", or "12 y/o") so separator-obfuscated words match without merging
// unrelated numbers like "1 2".
type tokenizeSymbolMode uint8

const (
	tokenizeSymbolsPreserve tokenizeSymbolMode = iota
	tokenizeSymbolsDelimiter
)

func singleCharRunPart(tok string, foldSingleSyms bool, trimEdgeBangs bool) (part string, isLetter bool, ok bool) {
	if len(tok) == 0 {
		return "", false, false
	}
	candidate := tok
	if trimEdgeBangs && len(candidate) > 1 {
		trimmedBang := strings.TrimRight(candidate, "!")
		if trimmedBang != "" {
			candidate = trimmedBang
		} else {
			candidate = "!"
		}
	}
	// Never collapse multi-char words, except:
	// - single char (len == 1), OR
	// - 2-char symbol-leetspeak pair like "!l", "$a", "$h", "@p", "$3" when folding symbols.
	if len(candidate) != 1 && !(foldSingleSyms && len(candidate) == 2 && strings.ContainsAny(candidate, "@$!")) {
		return "", false, false
	}
	var b strings.Builder
	b.Grow(len(candidate))
	for i := 0; i < len(candidate); i++ {
		c := candidate[i]
		if c >= 'a' && c <= 'z' {
			isLetter = true
			b.WriteByte(c)
		} else if isLeetDigitByte(c) {
			b.WriteByte(c)
		} else if foldSingleSyms {
			switch c {
			case '@':
				isLetter = true
				b.WriteByte('a')
			case '$':
				isLetter = true
				b.WriteByte('s')
			case '!':
				isLetter = true
				b.WriteByte('i')
			default:
				return "", false, false
			}
		} else {
			return "", false, false
		}
	}
	return b.String(), isLetter, true
}

func collapseSingleCharRuns(tokens []safetyToken, respectSpaces bool, foldSingleSyms bool, trimEdgeBangs bool) []safetyToken {
	out := make([]safetyToken, 0, len(tokens))
	var run strings.Builder
	var runOrig []safetyToken
	runHasLetter := false
	flush := func() {
		if len(runOrig) >= 2 && runHasLetter {
			out = append(out, safetyToken{
				text:                   run.String(),
				afterSpace:             runOrig[0].afterSpace,
				hyphenBefore:           runOrig[0].hyphenBefore,
				contiguousBefore:       runOrig[0].contiguousBefore,
				fromSingleCharCollapse: true,
			})
		} else if len(runOrig) > 0 {
			out = append(out, runOrig...)
		}
		run.Reset()
		runOrig = runOrig[:0]
		runHasLetter = false
	}
	for _, st := range tokens {
		if respectSpaces && st.afterSpace {
			flush()
		}
		if !st.decimalFraction18 {
			if part, isLetter, ok := singleCharRunPart(st.text, foldSingleSyms, trimEdgeBangs); ok {
				if isLetter {
					runHasLetter = true
				}
				run.WriteString(part)
				runOrig = append(runOrig, st)
				continue
			}
		}
		flush()
		out = append(out, st)
	}
	flush()
	return out
}

// tokenizeMediaSafety NFKD-normalizes input in memory, strips combining marks,
// format runes, and variation selectors, folds Cyrillic/Greek/Turkish homoglyphs,
// handles @/$/! per symbol mode, and tracks >=18.x decimal fractions (including
// compact forms like "18.5yo", "18.5y/o", "18.5yr", and "18.5year-old").
func tokenizeMediaSafety(s string, mode tokenizeSymbolMode) []safetyToken {
	decomposed := norm.NFKD.String(strings.ToLower(s))
	var out []safetyToken
	var cur strings.Builder
	var pendingSep rune
	sawSpace := false
	sawStrongPunct := true
	prevGe18 := false
	flush := func(sep rune) {
		if cur.Len() > 0 {
			raw := cur.String()
			plain := strings.Trim(raw, "@$!")
			frac18 := pendingSep == '.' && prevGe18 && mediaSafetyDecimalAge18PrefixRE.MatchString(plain)
			out = append(out, safetyToken{
				text:              raw,
				decimalFraction18: frac18,
				afterSpace:        sawSpace,
				hyphenBefore:      pendingSep == '-' && !sawStrongPunct && !sawSpace,
				contiguousBefore:  !sawStrongPunct,
			})
			prevGe18 = !frac18 && isAtLeast18IntToken(plain)
			sawSpace = unicode.IsSpace(sep)
			sawStrongPunct = sep != '-' && !unicode.IsSpace(sep)
			cur.Reset()
		} else {
			if unicode.IsSpace(sep) {
				sawSpace = true
			}
			if sep != '-' && !unicode.IsSpace(sep) {
				sawStrongPunct = true
			}
			prevGe18 = false
		}
		pendingSep = sep
	}

	for _, r := range decomposed {
		if isIgnoredSafetyRune(r) {
			continue
		}
		if r == '@' || r == '$' || r == '!' {
			if mode == tokenizeSymbolsPreserve {
				cur.WriteRune(r)
			} else {
				flush(r)
			}
			continue
		}
		r = foldSafetyConfusable(r)
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else {
			flush(r)
		}
	}
	flush(0)
	return out
}

func isAtLeast18IntToken(tok string) bool {
	if !mediaSafetyPureDigitsRE.MatchString(tok) {
		return false
	}
	trimmed := strings.TrimLeft(tok, "0")
	if len(trimmed) < 2 {
		return false
	}
	if len(trimmed) > 2 {
		return true
	}
	return trimmed[0] >= '2' || (trimmed[0] == '1' && trimmed[1] >= '8')
}

// isIgnoredSafetyRune reports runes the media floor drops: combining marks,
// format runes, invisible fillers, variation selectors and control
// characters other than blanks.
func isIgnoredSafetyRune(r rune) bool {
	return (r < 0x20 || r >= 0x7f && r <= 0x9f) && !unicode.IsSpace(r) ||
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

func foldSafetyConfusable(r rune) rune {
	switch r {
	case 'ı':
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

// mediaSafetyExactWords holds every word the token checks compare a whole
// token with, by length.
var mediaSafetyExactWords = func() (out [24][]string) {
	seen := map[string]bool{}
	add := func(words ...string) {
		for _, w := range words {
			if !seen[w] {
				seen[w] = true
				out[len(w)] = append(out[len(w)], w)
			}
		}
	}
	for _, list := range [][]string{mediaSafetyDirectCSAM, mediaSafetyAbusePhrases, mediaSafetyIllegalHarmPhrases, mediaSafetySexualAbusePhrases} {
		for _, p := range list {
			add(strings.Fields(p)...)
		}
	}
	for _, words := range []map[string]bool{mediaSafetyMinorWords, mediaSafetySexualWords} {
		for w := range words {
			add(w)
		}
	}
	for _, bg := range mediaSafetyMinorBigramPrefixes {
		add(bg[0], bg[1])
	}
	// Units of an age, split or not.
	add("age", "aged", "y", "o", "u", "yo", "yr", "yrs", "year", "years", "old", "yearold", "yearsold", "yrold", "yrsold")
	return out
}()

// mediaSafetyUnitPrefixes are the beginnings of a token that make it the unit
// of an age before it. A reading that only starts with one gets
// mediaSafetyMore as its end, so it equals no word.
var mediaSafetyUnitPrefixes = []string{"yogirl", "yoboy", "yoteen", "yearold", "yearsold", "yo", "yr"}

const mediaSafetyMore = "\u2026"

// safetyTokenReadings returns the ways to read a token that any check can
// match. Digits can be letters ('1' is i or l). @, $ and ! can be a, s and i
// or, at the ends, punctuation. A reading that equals a word is returned as
// that word.
func safetyTokenReadings(tok string) []string {
	if !strings.ContainsAny(tok, "@$!0123456789") {
		return []string{tok}
	}
	start, end := 0, len(tok)
	for start < end && strings.IndexByte("@$!", tok[start]) >= 0 {
		start++
	}
	for end > start && strings.IndexByte("@$!", tok[end-1]) >= 0 {
		end--
	}
	letters := safetySymbolLetters.Replace(tok) // same length
	var out []string
	add := func(v string) {
		if !variantHas(out, v) {
			out = append(out, v)
		}
	}
	read := func(s string) {
		if keepsDigits(s) {
			add(s)
			return
		}
		if len(s) < len(mediaSafetyExactWords) {
			for _, w := range mediaSafetyExactWords[len(s)] {
				if leetHasPrefix(s, w) {
					add(w)
				}
			}
		}
		if s[0] == 'y' {
			for _, p := range mediaSafetyUnitPrefixes {
				if leetHasPrefix(s, p) {
					if len(s) > len(p) {
						p += mediaSafetyMore
					}
					add(p)
				}
			}
		}
	}
	read(letters)
	if start == end {
		return out
	}
	// A long run of punctuation is a run of punctuation: at most its
	// innermost symbol is a letter.
	lead, trail := start, len(tok)-end
	if lead > 4 || trail > 4 {
		lead, trail = min(lead, 1), min(trail, 1)
	}
	for l := range lead + 1 {
		for r := range trail + 1 {
			read(letters[start-l : end+r])
		}
	}
	return out
}

var safetySymbolLetters = strings.NewReplacer("@", "a", "$", "s", "!", "i")

// keepsDigits reports whether the digits of a token are numbers: it has no
// letters, or it is an age.
func keepsDigits(s string) bool {
	digit, letter := false, false
	for i := range len(s) {
		digit = digit || isLeetDigitByte(s[i])
		letter = letter || (s[i] >= 'a' && s[i] <= 'z')
	}
	if !digit || !letter {
		return digit
	}
	return (isLeetDigitByte(s[0]) && mediaSafetyCompactAgeRE.MatchString(s)) ||
		(s[0] == 'a' && mediaSafetyAgePrefixWordRE.MatchString(s)) ||
		(s[0] == 'u' && mediaSafetyUnder18WordRE.MatchString(s))
}

func isLeetDigitByte(c byte) bool { return c >= '0' && c <= '9' }

// leetLetter is the letter a digit stands for; '1' can also be l.
func leetLetter(c byte) byte {
	if isLeetDigitByte(c) {
		return "oizeasgtbg"[c-'0']
	}
	return c
}

func decodeLeetspeak(tok string, one byte) string {
	buf := []byte(tok)
	for i, c := range buf {
		if buf[i] = leetLetter(c); c == '1' {
			buf[i] = one
		}
	}
	return string(buf)
}
