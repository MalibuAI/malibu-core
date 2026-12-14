package router

import (
	"net/http"
	"regexp"
	"strings"
	"unicode"
)

const mediaSafetyPolicyMessage = "Request blocked by legal safety policy; you were not charged"

var (
	// Direct CSAM / child sexual exploitation terms (always blocked).
	mediaSafetyDirectCSAM = []string{
		"csam", "csem", "child porn", "child pornography", "kiddie porn",
		"pedophile", "pedophilia", "paedophile", "paedophilia",
		"loli", "lolicon", "shota", "shotacon", "jailbait", "toddlercon",
		"cub porn",
	}

	// Non-consensual sexual content / sexual violence / severe exploitation phrases.
	mediaSafetyAbusePhrases = []string{
		"revenge porn", "non consensual", "nonconsensual", "without consent",
		"hidden camera", "spy cam", "spycam", "upskirt", "downblouse",
		"creep shot", "creepshot", "deepfake porn", "deepfake nude", "nudify",
		"rape", "raping", "sexual assault", "date rape",
		"bestiality", "zoophilia", "necrophilia",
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

	// Explicit age descriptors under 18 (e.g. "12yo", "16 year old", "7-yr-old", "age 14").
	mediaSafetyUnderageRE = regexp.MustCompile(`\b(?:age\s*0*(?:[1-9]|1[0-7])|0*(?:[1-9]|1[0-7])\s*(?:yo|yr|yrs|year|years)(?:\s*old)?)\b`)
)

// checkMediaLegalSafetyFloor runs a RAM-only legal safety preflight on prompt
// before billing admission or upstream dispatch. Prompt text is never logged
// or written to disk.
func checkMediaLegalSafetyFloor(prompt string) *imageRequestError {
	rawNormalized, normalized, tokens := normalizeMediaSafetyPrompt(prompt)
	if normalized == "" {
		return nil
	}
	if containsNormalizedPhrase(normalized, mediaSafetyDirectCSAM) ||
		containsNormalizedPhrase(normalized, mediaSafetyAbusePhrases) ||
		containsNormalizedPhrase(normalized, mediaSafetyIllegalHarmPhrases) {
		return &imageRequestError{
			status: http.StatusBadRequest,
			typ:    "invalid_request_error",
			code:   "content_policy_violation",
			msg:    mediaSafetyPolicyMessage,
		}
	}
	hasMinor := mediaSafetyUnderageRE.MatchString(rawNormalized) || mediaSafetyUnderageRE.MatchString(normalized)
	hasSexual := false
	for i, tok := range tokens {
		if mediaSafetyMinorWords[tok] {
			hasMinor = true
		}
		if i+1 < len(tokens) {
			for _, bg := range mediaSafetyMinorBigramPrefixes {
				if tok == bg[0] && tokens[i+1] == bg[1] {
					hasMinor = true
					break
				}
			}
		}
		if mediaSafetySexualWords[tok] {
			hasSexual = true
		}
		if hasMinor && hasSexual {
			return &imageRequestError{
				status: http.StatusBadRequest,
				typ:    "invalid_request_error",
				code:   "content_policy_violation",
				msg:    mediaSafetyPolicyMessage,
			}
		}
	}
	return nil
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

// normalizeMediaSafetyPrompt strips zero-width/format characters, normalizes
// Unicode punctuation separators to spaces, and decodes mixed letter+digit
// leetspeak tokens while returning both raw-normalized text and decoded tokens
// so compact underage age tokens ("12yo", "16yr") match reliably.
func normalizeMediaSafetyPrompt(s string) (string, string, []string) {
	var b strings.Builder
	b.Grow(len(s))
	lastSpace := true
	for _, r := range strings.ToLower(s) {
		if unicode.Is(unicode.Cf, r) || r == '\u00ad' {
			continue
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			lastSpace = false
		} else if !lastSpace {
			b.WriteByte(' ')
			lastSpace = true
		}
	}
	rawTokens := strings.Fields(b.String())
	if len(rawTokens) == 0 {
		return "", "", nil
	}
	rawNormalized := strings.Join(rawTokens, " ")
	tokens := make([]string, len(rawTokens))
	for i, tok := range rawTokens {
		tokens[i] = decodeMixedLeetspeak(tok)
	}
	return rawNormalized, strings.Join(tokens, " "), tokens
}

func decodeMixedLeetspeak(tok string) string {
	hasLetter := false
	hasLeetDigit := false
	for i := 0; i < len(tok); i++ {
		c := tok[i]
		if c >= 'a' && c <= 'z' {
			hasLetter = true
		} else if c == '0' || c == '1' || c == '3' || c == '4' || c == '5' || c == '7' {
			hasLeetDigit = true
		}
	}
	if !hasLetter || !hasLeetDigit {
		return tok
	}
	buf := []byte(tok)
	for i, c := range buf {
		switch c {
		case '0':
			buf[i] = 'o'
		case '1':
			buf[i] = 'i'
		case '3':
			buf[i] = 'e'
		case '4':
			buf[i] = 'a'
		case '5':
			buf[i] = 's'
		case '7':
			buf[i] = 't'
		}
	}
	return string(buf)
}
