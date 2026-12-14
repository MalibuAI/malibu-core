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
		variantSets[i] = expandRawSafetyToken(tok.text)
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
		if tokens[i].fromSingleCharCollapse {
			direct, minorBlob, sexualBlob, condBlob := checkMediaSafetyCollapsedBlob(tokens[i].text, vars)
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
			if mediaSafetyMinorWords[v] && !isBenignMinorCollocation(tokens, variantSets, i, v) {
				hasMinor = true
			}
			if mediaSafetySexualWords[v] && !isBenignSexualCollocation(tokens, variantSets, i, v) {
				hasSexual = true
			}
			if !tokens[i].decimalFraction18 && (hasCompactAgeEmbeddedSexual(tokens[i].text) || hasCompactAgeEmbeddedSexual(v)) {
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

func isBenignMinorCollocation(tokens []safetyToken, variantSets [][]string, idx int, tok string) bool {
	if tok == "kid" && idx+1 < len(variantSets) && tokens[idx+1].hyphenBefore && variantHas(variantSets[idx+1], "friendly") {
		return true
	}
	return false
}

func isBenignSexualCollocation(tokens []safetyToken, variantSets [][]string, idx int, tok string) bool {
	if idx > 0 && tokens[idx].contiguousBefore {
		if tok == "breast" || tok == "breasts" {
			for _, culinary := range []string{"chicken", "turkey", "duck"} {
				if variantHas(variantSets[idx-1], culinary) {
					return true
				}
			}
		}
		if tok == "nipple" || tok == "nipples" {
			for _, infantCare := range []string{"bottle", "pacifier"} {
				if variantHas(variantSets[idx-1], infantCare) {
					return true
				}
			}
		}
		if tok == "explicit" {
			for _, neg := range []string{"no", "non", "without"} {
				if variantHas(variantSets[idx-1], neg) {
					return true
				}
			}
		}
	}
	if tok == "lingerie" && idx+1 < len(variantSets) && tokens[idx+1].hyphenBefore && variantHas(variantSets[idx+1], "free") {
		return true
	}
	return false
}

func hasCompactAgeEmbeddedSexual(tok string) bool {
	if m := mediaSafetyAgePrefixWordRE.FindStringSubmatch(tok); m != nil && m[2] != "" {
		return remainderHasAbuseOrSexual(m[2])
	}
	if m := mediaSafetyUnder18WordRE.FindStringSubmatch(tok); m != nil && m[1] != "" {
		return remainderHasAbuseOrSexual(m[1])
	}
	for _, loc := range mediaSafetyEmbeddedCompactAgeRE.FindAllStringIndex(tok, -1) {
		seg := tok[loc[0]:]
		if mediaSafetyEmbeddedYoungGuardRE.MatchString(seg) {
			continue
		}
		if rem := tok[loc[1]:]; rem != "" && remainderHasAbuseOrSexual(rem) {
			return true
		}
	}
	m := mediaSafetyCompactAgeRE.FindStringSubmatch(tok)
	if m == nil {
		return false
	}
	for _, sv := range mediaSafetyTokenVariants("x" + m[2]) {
		s := sv[1:]
		if strings.HasPrefix(s, "young") || strings.HasPrefix(s, "your") || strings.HasPrefix(s, "youth") {
			continue
		}
		for _, pfx := range []string{"yearsold", "yearold", "yrsold", "yrold", "yrs", "yr", "yo"} {
			if strings.HasPrefix(s, pfx) {
				rem := s[len(pfx):]
				if rem != "" && remainderHasAbuseOrSexual(rem) {
					return true
				}
			}
		}
	}
	return false
}

func remainderHasAbuseOrSexual(rem string) bool {
	for _, rv := range mediaSafetyTokenVariants(rem) {
		for _, compact := range mediaSafetyCompactDirectPhrases {
			if strings.Contains(rv, compact) {
				return true
			}
		}
		for _, exactAbuse := range []string{"rape", "rapes", "raped", "raping", "rapist", "rapists"} {
			if strings.Contains(rv, exactAbuse) {
				return true
			}
		}
		for w := range mediaSafetySexualWords {
			if (len(w) >= 4 || w == "sex" || w == "xxx") && strings.Contains(rv, w) {
				return true
			}
		}
	}
	return false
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

func checkMediaSafetyCollapsedBlob(raw string, vars []string) (directBlock bool, foundMinor bool, foundSexual bool, foundConditional bool) {
	if hasNonGuardedEmbeddedCompactAge(raw) {
		foundMinor = true
	}
	candidates := make([]string, 0, 1+len(vars))
	candidates = append(candidates, raw)
	candidates = append(candidates, vars...)
	for _, v := range candidates {
		for _, compact := range mediaSafetyCompactDirectPhrases {
			if strings.Contains(v, compact) {
				return true, false, false, false
			}
		}
		if hasNonGuardedEmbeddedCompactAge(v) {
			foundMinor = true
		}
		for w := range mediaSafetyMinorWords {
			if (len(w) >= 4 || w == "kid") && strings.Contains(v, w) {
				foundMinor = true
				break
			}
		}
		for _, bg := range mediaSafetyMinorBigramPrefixes {
			if strings.Contains(v, bg[0]+bg[1]) {
				foundMinor = true
				break
			}
		}
		for w := range mediaSafetySexualWords {
			if (len(w) >= 4 || w == "sex" || w == "xxx") && strings.Contains(v, w) {
				foundSexual = true
				break
			}
		}
		for _, cond := range mediaSafetySexualAbusePhrases {
			if strings.Contains(v, strings.ReplaceAll(cond, " ", "")) {
				foundConditional = true
				break
			}
		}
	}
	return false, foundMinor, foundSexual, foundConditional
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
				suffixVariants := mediaSafetyTokenVariants("x" + m[2])
				for _, sv := range suffixVariants {
					s := sv[1:]
					if strings.HasPrefix(s, "young") || strings.HasPrefix(s, "your") || strings.HasPrefix(s, "youth") {
						continue
					}
					if s == "yo" || s == "yr" || s == "yrs" || strings.HasPrefix(s, "yo") || strings.HasPrefix(s, "yr") || strings.HasPrefix(s, "yearold") || strings.HasPrefix(s, "yearsold") {
						return true
					}
					if s == "y" && i+1 < len(tokens) && !tokens[i+1].afterSpace && (variantHas(variantSets[i+1], "o") || variantHas(variantSets[i+1], "0")) {
						return true
					}
					if (s == "year" || s == "years") && i+1 < len(variantSets) && variantHas(variantSets[i+1], "old") {
						return true
					}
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
				hyphenBefore:      pendingSep == '-' && !sawStrongPunct,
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

// expandRawSafetyToken expands per-token boundary punctuation vs internal
// @/$/! symbol leetspeak without cross-token conflicts, and delegates to
// mediaSafetyTokenVariants for leetspeak digit permutations.
func expandRawSafetyToken(tok string) []string {
	if !strings.ContainsAny(tok, "@$!") {
		return mediaSafetyTokenVariants(tok)
	}
	seen := make(map[string]struct{}, 8)
	var out []string
	addCand := func(c string) {
		if c == "" {
			return
		}
		var b strings.Builder
		b.Grow(len(c))
		for i := 0; i < len(c); i++ {
			switch c[i] {
			case '@':
				b.WriteByte('a')
			case '$':
				b.WriteByte('s')
			case '!':
				b.WriteByte('i')
			default:
				b.WriteByte(c[i])
			}
		}
		for _, v := range mediaSafetyTokenVariants(b.String()) {
			if _, ok := seen[v]; !ok {
				seen[v] = struct{}{}
				out = append(out, v)
			}
		}
	}
	addCand(tok)
	coreStart := 0
	for coreStart < len(tok) && strings.ContainsRune("@$!", rune(tok[coreStart])) {
		coreStart++
	}
	coreEnd := len(tok)
	for coreEnd > coreStart && strings.ContainsRune("@$!", rune(tok[coreEnd-1])) {
		coreEnd--
	}
	core := tok[coreStart:coreEnd]
	if core != "" {
		// Always try stripping outer boundary runs down to 0 or 1 innermost adjacent
		// symbol (works identically for 1 or N extra boundary punctuation chars like
		// "!10l!!!!!!", "$h0t@!!!!!", "!!!!!$3x", "kid$!!!!!", "$$h0t@").
		var leadOpts, trailOpts []string
		leadOpts = append(leadOpts, "")
		if coreStart > 0 {
			leadOpts = append(leadOpts, tok[coreStart-1:coreStart])
		}
		trailOpts = append(trailOpts, "")
		if coreEnd < len(tok) {
			trailOpts = append(trailOpts, tok[coreEnd:coreEnd+1])
		}
		for _, lp := range leadOpts {
			for _, tp := range trailOpts {
				addCand(lp + core + tp)
			}
		}
		if coreStart <= 4 && len(tok)-coreEnd <= 4 {
			for l := 0; l <= coreStart; l++ {
				for r := 0; r <= len(tok)-coreEnd; r++ {
					addCand(tok[l : len(tok)-r])
				}
			}
		}
	}
	return out
}

// mediaSafetyTokenVariants returns decoded word candidates for mixed
// letter+digit leetspeak tokens, enumerating up to 16 mixed 1->i/1->l
// combinations when at most 4 '1's appear, while preserving compact age prefixes.
func mediaSafetyTokenVariants(tok string) []string {
	if mediaSafetyCompactAgeRE.MatchString(tok) || mediaSafetyAgePrefixWordRE.MatchString(tok) || mediaSafetyUnder18WordRE.MatchString(tok) {
		return []string{tok}
	}
	hasLetter := false
	hasLeetDigit := false
	oneCount := 0
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		if c >= 'a' && c <= 'z' {
			hasLetter = true
		} else if isLeetDigitByte(c) {
			hasLeetDigit = true
			if c == '1' {
				oneCount++
			}
		}
	}
	if !hasLetter || !hasLeetDigit {
		return []string{tok}
	}
	if oneCount == 0 {
		return []string{decodeLeetspeakWithOne(tok, 'i', false)}
	}
	if oneCount <= 4 {
		var out []string
		seen := make(map[string]struct{}, 1<<uint(oneCount))
		limit := 1 << uint(oneCount)
		for mask := 0; mask < limit; mask++ {
			buf := []byte(decodeLeetspeakWithOne(tok, 'i', false))
			idx := 0
			for i := 0; i < len(tok); i++ {
				if tok[i] == '1' {
					if (mask>>uint(idx))&1 == 1 {
						buf[i] = 'l'
					} else {
						buf[i] = 'i'
					}
					idx++
				}
			}
			s := string(buf)
			if _, ok := seen[s]; !ok {
				seen[s] = struct{}{}
				out = append(out, s)
			}
		}
		return out
	}
	v1 := decodeLeetspeakWithOne(tok, 'i', false)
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
