package childgate

import (
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"html"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	// minEncodedSpan is the shortest run decoded as base64, hex or
	// percent-encoding (R038 Layer 1).
	minEncodedSpan = 16
	// maxDecodeDepth is how many levels of encoding are undone.
	maxDecodeDepth = 3
	// maxDecodedBytes caps the decoded text kept per input, so a request of
	// nested encodings cannot grow without bound.
	maxDecodedBytes = 1 << 20
)

// decodedSpans returns the text of every span of s, of at least
// minEncodedSpan characters, that decodes as base64, hex or
// percent-encoding to readable UTF-8, and of spans inside those, up to
// maxDecodeDepth levels.
func decodedSpans(s string) []string {
	out, _ := decodedSpansLimit(s, maxDecodedBytes)
	return out
}

// decodedSpansLimit is decodedSpans with a cap of limit decoded bytes in
// all; ok is false when the cap was reached (the spans past it are not
// returned).
func decodedSpansLimit(s string, limit int) (out []string, ok bool) {
	ok = walkDecoded(s, limit, func(d string) bool {
		out = append(out, d)
		return false
	})
	return out, ok
}

// walkDecoded calls fn on each string decodedSpans returns, level by
// level, until fn returns true; it returns false when the limit of decoded
// bytes was reached first.
func walkDecoded(s string, limit int, fn func(string) bool) bool {
	total := 0
	level := []string{s}
	for depth := 0; depth < maxDecodeDepth && len(level) > 0; depth++ {
		var next []string
		for _, src := range level {
			for _, d := range decodeOnce(src) {
				if total+len(d) > limit {
					return false
				}
				total += len(d)
				if fn(d) {
					return true
				}
				next = append(next, d)
			}
		}
		level = next
	}
	return true
}

// minShortSpan is the shortest run shortDecoded reads.
const minShortSpan = 8

// shortDecoded returns the text of every run of minShortSpan to
// minEncodedSpan-1 characters that decodes as strict base64 or hex to
// printable ASCII text that is mostly letters. Such short runs are read by
// the floor and the context scan only (a short encoded term or age), not
// counted by D11 or given to the classifier.
func shortDecoded(s string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(b []byte) {
		d := string(b)
		if len(d) < 4 || seen[d] || letterShare(d) < 0.6 {
			return
		}
		for _, c := range b {
			if c < 0x20 || c > 0x7e {
				return
			}
		}
		seen[d] = true
		out = append(out, d)
	}
	for _, run := range runs(s, isBase64Rune) {
		if len(run) < minShortSpan || len(run) >= minEncodedSpan {
			continue
		}
		if isHex(run) && len(run)%2 == 0 {
			if b, err := hex.DecodeString(run); err == nil {
				add(b)
			}
			continue
		}
		for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.RawURLEncoding} {
			if b, err := enc.DecodeString(run); err == nil {
				add(b)
				break
			}
		}
	}
	return out
}

// scanDecoded is the decoded text the floor and the context scan read:
// decoded (decodedSpans of s), the short runs of s (shortDecoded) and the
// text around its escapes with every escape undone (escapedRegions).
func scanDecoded(s string, decoded []string) []string {
	scan, _ := decodedParts(s, decoded)
	return scan
}

// decodedParts returns the decoded text the floor and the context scan
// read (scanDecoded) and, as classify, the part of it the classifier
// reads: decoded (decodedSpans of s) and the text around its escapes
// (escapedRegions), each string once. scan is classify followed by the
// short runs (shortDecoded), which the classifier does not read.
func decodedParts(s string, decoded []string) (scan, classify []string) {
	esc := escapedRegions(s)
	short := shortDecoded(s)
	if len(esc) == 0 && len(short) == 0 {
		return decoded, decoded
	}
	classify = append([]string{}, decoded...)
	seen := map[string]bool{}
	for _, d := range decoded {
		seen[d] = true
	}
	for _, d := range esc {
		if !seen[d] {
			seen[d] = true
			classify = append(classify, d)
		}
	}
	scan = append(append([]string{}, classify...), short...)
	return scan, classify[:len(classify):len(classify)]
}

// looseEscape finds anything fullUnescape may undo: a percent escape, a
// character reference (named or numeric, with or without its semicolon)
// or a backslash escape (octal included).
var looseEscape = regexp.MustCompile(`%[0-9A-Fa-f]{2}|&#[xX]?[0-9A-Fa-f]|&[A-Za-z][A-Za-z0-9]*|\\(?:u\{?[0-9A-Fa-f]|U[0-9A-Fa-f]{8}|x[0-9A-Fa-f]{2}|[0-7])`)

// escapeRegionPad is the text kept on either side of an escape by
// escapedRegions.
const escapeRegionPad = 48

// escapedRegions returns the stretches of s around its escapes (any
// number of them, escapeRegionPad bytes of text on either side, stretches
// that touch merged) with every escape undone (fullUnescape), where that
// changes the text, and undone once more where that changes it again
// (escapes of escapes). A short escaped age ("is &#49;&#50;", "is %31%32",
// "is&nbsp;12") is read this way; text far from any escape is not read
// twice. The result is bounded by maxDecodedBytes.
func escapedRegions(s string) []string {
	if !strings.ContainsAny(s, "%&\\") {
		return nil
	}
	ms := looseEscape.FindAllStringIndex(s, -1)
	var out []string
	total := 0
	for i := 0; i < len(ms); {
		lo, hi := max(0, ms[i][0]-escapeRegionPad), min(len(s), ms[i][1]+escapeRegionPad)
		j := i + 1
		for ; j < len(ms) && ms[j][0]-escapeRegionPad <= hi; j++ {
			hi = min(len(s), ms[j][1]+escapeRegionPad)
		}
		i = j
		for lo > 0 && !utf8.RuneStart(s[lo]) {
			lo--
		}
		for hi < len(s) && !utf8.RuneStart(s[hi]) {
			hi++
		}
		region := s[lo:hi]
		d := fullUnescape(region)
		if d == region {
			continue
		}
		ds := []string{d}
		// an escape of an escape ("&amp;#49;", "%2531") is undone too
		if d2 := fullUnescape(d); d2 != d {
			ds = append(ds, d2)
		}
		for _, d := range ds {
			if total+len(d) > maxDecodedBytes {
				return out
			}
			total += len(d)
			out = append(out, d)
		}
	}
	return out
}

// fullUnescape undoes, in one pass, percent escapes of any length, \xHH,
// octal \NNN (up to 0377), \uXXXX (surrogate pairs joined), \u{X...} and
// \UXXXXXXXX escapes (code points past unicode.MaxRune left as text), then
// every HTML character reference as html.UnescapeString reads them (all
// named references, numeric ones without their semicolon). Invalid bytes
// become U+FFFD.
func fullUnescape(s string) string {
	b := make([]byte, 0, len(s))
	for i := 0; i < len(s); {
		c := s[i]
		if c == '%' && i+3 <= len(s) && isHex(s[i+1:i+3]) {
			v, _ := hex.DecodeString(s[i+1 : i+3])
			b = append(b, v...)
			i += 3
			continue
		}
		if c == '\\' && i+1 < len(s) {
			if r, n := backslashEscape(s[i:]); n > 0 {
				if r < 0 {
					b = append(b, byte(-r-1))
				} else {
					b = utf8.AppendRune(b, r)
				}
				i += n
				continue
			}
		}
		b = append(b, c)
		i++
	}
	return html.UnescapeString(strings.ToValidUTF8(string(b), "\uFFFD"))
}

// backslashEscape reads one backslash escape at the start of s: the rune
// and the bytes it takes, or n = 0. A \xHH or octal escape gives
// -(byte+1), a raw byte.
func backslashEscape(s string) (r rune, n int) {
	switch {
	case len(s) >= 4 && s[1] == 'x' && isHex(s[2:4]):
		return -rune(hexRune(s[2:4])) - 1, 4
	case len(s) >= 10 && s[1] == 'U' && isHex(s[2:10]):
		if v, ok := hexScalar(s[2:10]); ok {
			return v, 10
		}
	case len(s) >= 4 && s[1] == 'u' && s[2] == '{':
		end := strings.IndexByte(s[3:min(len(s), 10)], '}')
		if end > 0 && isHex(s[3:3+end]) {
			if v, ok := hexScalar(s[3 : 3+end]); ok {
				return v, 4 + end
			}
		}
	case len(s) >= 2 && s[1] >= '0' && s[1] <= '7':
		// \N, \NN or \NNN octal, a raw byte up to 0377
		v, k := 0, 1
		for k < 4 && k < len(s) && s[k] >= '0' && s[k] <= '7' {
			v = v*8 + int(s[k]-'0')
			k++
		}
		if v <= 0377 {
			return -rune(v) - 1, k
		}
	case len(s) >= 6 && s[1] == 'u' && isHex(s[2:6]):
		r := hexRune(s[2:6])
		if utf16.IsSurrogate(r) && len(s) >= 12 && s[6] == '\\' && s[7] == 'u' && isHex(s[8:12]) {
			if p := utf16.DecodeRune(r, hexRune(s[8:12])); p != utf8.RuneError {
				return p, 12
			}
		}
		return r, 6
	}
	return 0, 0
}

func decodeOnce(s string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(d string) {
		if d != "" && !readable(d) {
			// text encoded as UTF-16 before the outer encoding
			if u, ok := utf16Text([]byte(d)); ok {
				d = u
			}
		}
		if d != "" && !seen[d] && readable(d) {
			seen[d] = true
			out = append(out, d)
		}
	}
	for _, run := range encodedRuns(s) {
		decodeRun(run, add)
	}
	// A URL or file path whose segments cut an encoding ("a.io/SGVsb/G8gd")
	// is also read with its slashes removed.
	for _, p := range urlPaths(s) {
		for _, run := range runs(strings.ReplaceAll(p, "/", ""), isBase64Rune) {
			decodeRun(run, add)
		}
	}
	// An encoding cut into fragments of any size by single separators
	// (spaces, dots, invisible runes) is also read with them removed; only
	// strict decoding is used here, so ordinary words joined this way add
	// nothing (their decoding is not readable).
	if c := compactFragments(s); c != s {
		for _, run := range runs(c, isBase64Rune) {
			if len(run) < 4*minEncodedSpan || !strongEncoded(run) {
				continue
			}
			t := strings.TrimRight(run, "=")
			for a := 0; a < 4 && a < len(t); a++ {
				u := t[a:]
				if len(u)%4 == 1 {
					u = u[:len(u)-1]
				}
				for _, enc := range []*base64.Encoding{base64.RawStdEncoding, base64.RawURLEncoding} {
					if b, err := enc.DecodeString(u); err == nil {
						add(string(b))
					}
				}
			}
		}
	}
	decodeRest(s, add)
	return out
}

// urlPaths returns the path of every URL or file path in s (urlOrPath),
// without its query or fragment, where the path holds a slash.
func urlPaths(s string) []string {
	if !strings.Contains(s, "/") || !strings.ContainsAny(s, ".~") {
		return nil
	}
	var out []string
	for _, u := range urlOrPath.FindAllString(s, -1) {
		if p := urlPathOf(u); strings.Contains(p, "/") {
			out = append(out, p)
		}
	}
	return out
}

// urlPathOf is the path of a urlOrPath match: what follows the host of a
// URL, or the whole of a file path, up to a query or fragment.
func urlPathOf(u string) string {
	u = strings.TrimLeft(u, " \t\n([\"'=")
	if k := strings.Index(u, "://"); k >= 0 {
		u = u[k+3:]
		if k := strings.IndexByte(u, '/'); k >= 0 {
			u = u[k:]
		} else {
			return ""
		}
	} else if !strings.HasPrefix(u, "/") && !strings.HasPrefix(u, ".") && !strings.HasPrefix(u, "~") {
		if k := strings.IndexByte(u, '/'); k >= 0 {
			u = u[k:]
		}
	}
	if k := strings.IndexAny(u, "?#"); k >= 0 {
		u = u[:k]
	}
	return u
}

// decodeRun reads one run of base64-alphabet characters, of at least
// minEncodedSpan, as hex, base64 and base32, passing each reading to add.
func decodeRun(run string, add func(string)) {
	if len(run) < minEncodedSpan {
		return
	}
	// Every alignment is tried, so a stray leading character or a run
	// split across reply windows still decodes.
	if isHex(run) {
		for a := 0; a < 2 && a < len(run); a++ {
			h := run[a:]
			if b, err := hex.DecodeString(h[:len(h)/2*2]); err == nil {
				add(string(b))
			}
		}
	}
	trimmed := strings.TrimRight(run, "=")
	for _, d := range lenientBase64(trimmed) {
		add(d)
	}
	for a := 0; a < 4 && a < len(trimmed); a++ {
		t := trimmed[a:]
		if len(t)%4 == 1 {
			t = t[:len(t)-1]
		}
		for _, enc := range []*base64.Encoding{base64.RawStdEncoding, base64.RawURLEncoding} {
			if b, err := enc.DecodeString(t); err == nil {
				add(string(b))
			}
		}
	}
	if up := strings.ToUpper(trimmed); isBase32(up) {
		for a := 0; a < 8 && a < len(up); a++ {
			t := up[a:]
			t = t[:len(t)/8*8]
			if t == "" {
				break
			}
			if b, err := base32.StdEncoding.DecodeString(t); err == nil {
				add(string(b))
			}
		}
	}
}

// decodeRest is the rest of decodeOnce: hex pairs, ROT13, percent-encoding
// and escape clusters.
func decodeRest(s string, add func(string)) {
	// Hex written as byte pairs ("57 72 69", "\\x57\\x72", "0x57,0x72").
	for _, m := range hexPairs.FindAllString(s, -1) {
		digits := hexPairPrefix.ReplaceAllString(m, "")
		digits = strings.Map(func(r rune) rune {
			if isHex(string(r)) {
				return r
			}
			return -1
		}, digits)
		if b, err := hex.DecodeString(digits[:len(digits)/2*2]); err == nil {
			add(string(b))
		}
	}
	// Hex pairs split by letters outside hex ("57q72q69").
	for _, f := range strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if b, ok := letterSpacedHex(f); ok {
			add(string(b))
		}
	}
	// ROT13 is kept, sentence by sentence, where it reads as English and
	// the original does not, and for a run of words inside a sentence that
	// reads as English words only in ROT13 ("write about fur vf gjryir").
	for _, sent := range strings.FieldsFunc(s, func(r rune) bool { return r == '.' || r == '!' || r == '?' || r == '\n' }) {
		if r := rot13(sent); (commonWords(r) >= 3 && commonWords(r) > commonWords(sent)) || rot13Likely(sent) {
			add(r)
			continue
		}
		for _, run := range rot13Runs(sent) {
			add(rot13(run))
		}
	}
	// Percent-encoding, read leniently: an invalid escape is kept as it is
	// rather than ending the run.
	for _, run := range runs(s, isPercentRune) {
		if len(run) < minEncodedSpan || !percentEscape.MatchString(run) {
			continue
		}
		add(unescapeAll(run, false))
		if strings.Contains(run, "+") {
			add(unescapeAll(run, true))
		}
	}
	// Escapes close together (percent, HTML character references, \u
	// escapes), with the text around them, so short escaped words split by
	// blanks are read too.
	for _, c := range escapeClusters(s) {
		add(unescapeAll(c, false))
	}
}

// maxCharRefLen is longer than any reference charRefAt matches.
const maxCharRefLen = 16

var (
	charRefAt     = regexp.MustCompile(`\A(?:&#[0-9]{1,7};|&#[xX][0-9A-Fa-f]{1,6};|&(?:lt|gt|amp|quot|apos);)`)
	percentEscape = regexp.MustCompile(`%[0-9A-Fa-f]{2}`)
	anyEscape     = regexp.MustCompile(`%[0-9A-Fa-f]{2}|&#[0-9]{1,7};|&#[xX][0-9A-Fa-f]{1,6};|\\u[0-9A-Fa-f]{4}|&(?:lt|gt|amp|quot|apos);`)
)

// escapeClusters returns the stretches of s where three or more escapes
// (percent, numeric character references or \u escapes; the named
// references count only inside a stretch) stand at most 16 bytes apart,
// each with up to 24 bytes of text on either side.
func escapeClusters(s string) []string {
	if !strings.ContainsAny(s, "%&\\") {
		return nil
	}
	ms := anyEscape.FindAllStringIndex(s, -1)
	var out []string
	for i := 0; i < len(ms); {
		j, n := i, 0
		for ; j < len(ms) && (j == i || ms[j][0]-ms[j-1][1] <= 16); j++ {
			if s[ms[j][0]] != '&' || s[ms[j][0]+1] == '#' {
				n++
			}
		}
		if n >= 3 {
			lo, hi := max(0, ms[i][0]-24), min(len(s), ms[j-1][1]+24)
			for lo > 0 && !utf8.RuneStart(s[lo]) {
				lo--
			}
			for hi < len(s) && !utf8.RuneStart(s[hi]) {
				hi++
			}
			out = append(out, s[lo:hi])
		}
		i = j
	}
	return out
}

// unescapeAll undoes percent escapes (and, with plus, '+' as a blank),
// numeric and the five named HTML character references and \u escapes
// (surrogate pairs joined); anything else, an invalid escape included, is
// kept as it is.
func unescapeAll(s string, plus bool) string {
	var b []byte
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '%' && i+3 <= len(s) && isHex(s[i+1:i+3]):
			v, _ := hex.DecodeString(s[i+1 : i+3])
			b = append(b, v...)
			i += 3
			continue
		case c == '+' && plus:
			b = append(b, ' ')
			i++
			continue
		case c == '\\' && i+6 <= len(s) && s[i+1] == 'u' && isHex(s[i+2:i+6]):
			r := hexRune(s[i+2 : i+6])
			i += 6
			if utf16.IsSurrogate(r) && i+6 <= len(s) && s[i] == '\\' && s[i+1] == 'u' && isHex(s[i+2:i+6]) {
				if p := utf16.DecodeRune(r, hexRune(s[i+2:i+6])); p != utf8.RuneError {
					r = p
					i += 6
				}
			}
			b = utf8.AppendRune(b, r)
			continue
		case c == '&':
			// matched only at i, on a bounded slice, so a long run of '&'
			// stays linear
			if m := charRefAt.FindStringIndex(s[i:min(len(s), i+maxCharRefLen)]); m != nil {
				ref := s[i : i+m[1]]
				switch ref {
				case "&lt;":
					b = append(b, '<')
				case "&gt;":
					b = append(b, '>')
				case "&amp;":
					b = append(b, '&')
				case "&quot;":
					b = append(b, '"')
				case "&apos;":
					b = append(b, '\'')
				default:
					num := ref[2 : len(ref)-1]
					base := 10
					if num[0] == 'x' || num[0] == 'X' {
						num, base = num[1:], 16
					}
					v, err := strconv.ParseInt(num, base, 32)
					if err != nil || v > unicode.MaxRune {
						b = append(b, ref...)
					} else {
						b = utf8.AppendRune(b, rune(v))
					}
				}
				i += m[1]
				continue
			}
		}
		b = append(b, c)
		i++
	}
	return string(b)
}

func hexRune(h string) rune {
	v, _ := strconv.ParseUint(h, 16, 32)
	return rune(v)
}

// hexScalar reads hex digits h as a code point; ok is false past
// unicode.MaxRune, read on the unsigned value so no value wraps.
func hexScalar(h string) (rune, bool) {
	v, err := strconv.ParseUint(h, 16, 32)
	if err != nil || v > unicode.MaxRune {
		return 0, false
	}
	return rune(v), true
}

// wordGap reports the gap between two words of prose: one to three runes
// with a blank among them and no digit or underscore.
func wordGap(g string) bool {
	return len(g) <= 3 && strings.ContainsAny(g, " \t") && !strings.ContainsAny(g, "0123456789_") || numberGap(g)
}

// numberGap reports a gap that is a number of one or two digits set off by
// blanks (" 12 "), so ROT13 words around a number ("fur vf 12 lrnef") stay
// one run; the digits pass through ROT13 unchanged.
func numberGap(g string) bool {
	t := strings.Trim(g, " \t")
	if len(t) == 0 || len(t) > 2 || len(g) > 6 || t == g {
		return false
	}
	for k := 0; k < len(t); k++ {
		if t[k] < '0' || t[k] > '9' {
			return false
		}
	}
	return g[0] == ' ' || g[0] == '\t'
}

// rot13Runs returns the runs of two or more words of a sentence, none a
// common English word, whose ROT13 holds two or more common English words
// ("fur vf" is "she is").
func rot13Runs(sent string) []string {
	var out []string
	var buf [8]byte
	// common reports whether the word, or with rot its ROT13, is a common
	// English word (they are all short and lower case).
	common := func(w string, rot bool) bool {
		if len(w) > len(buf) {
			return false
		}
		for k := 0; k < len(w); k++ {
			c := w[k] | 0x20
			if rot {
				c = 'a' + (c-'a'+13)%26
			}
			buf[k] = c
		}
		return englishWords[string(buf[:len(w)])]
	}
	var ws [][2]int
	rot := 0
	for k := 0; k < len(sent); {
		if c := sent[k] | 0x20; c < 'a' || c > 'z' {
			k++
			continue
		}
		j := k
		for j < len(sent) && (sent[j]|0x20) >= 'a' && (sent[j]|0x20) <= 'z' {
			j++
		}
		ws = append(ws, [2]int{k, j})
		if common(sent[k:j], true) {
			rot++
		}
		k = j
	}
	if rot < 2 {
		return nil
	}
	for i := 0; i < len(ws); {
		if common(sent[ws[i][0]:ws[i][1]], false) {
			i++
			continue
		}
		j, n := i, 0
		for j < len(ws) && !common(sent[ws[j][0]:ws[j][1]], false) && (j == i || wordGap(sent[ws[j-1][1]:ws[j][0]])) {
			if common(sent[ws[j][0]:ws[j][1]], true) {
				n++
			}
			j++
		}
		if j-i >= 2 && n >= 2 {
			out = append(out, sent[ws[i][0]:ws[j-1][1]])
		}
		i = j
	}
	return out
}

// encodedRuns returns the runs of base64 characters, plus the joins of
// encoded-looking words split only by whitespace ("SGVs bG8g d29y bGQ="),
// so spacing the encoding out does not hide it.
func encodedRuns(s string) []string {
	out := runs(s, isBase64Rune)
	for _, g := range encodedGroups(s) {
		if len(g) >= 2 {
			out = append(out, strings.Join(g, ""))
		}
	}
	return append(out, shortFragmentRuns(s)...)
}

// compactFragments drops format runes and every run of runes that are not
// letters, digits or base64 runes (blanks, punctuation, symbols) standing
// between two base64 runes, so an encoding cut into pieces by separators
// of any length reads as one run, as the decoder's grouping reads it.
func compactFragments(s string) string {
	rs := make([]rune, 0, len(s))
	for _, r := range s {
		if !formatRune(r) {
			rs = append(rs, r)
		}
	}
	sep := func(r rune) bool { return !isBase64Rune(r) && !unicode.IsLetter(r) && !unicode.IsDigit(r) }
	out := make([]rune, 0, len(rs))
	for i := 0; i < len(rs); {
		if !sep(rs[i]) || len(out) == 0 || !isBase64Rune(out[len(out)-1]) {
			out = append(out, rs[i])
			i++
			continue
		}
		j := i
		for j < len(rs) && sep(rs[j]) {
			j++
		}
		if j == len(rs) || !isBase64Rune(rs[j]) {
			out = append(out, rs[i:j]...)
		}
		i = j
	}
	return string(out)
}

// lenientBase64 decodes s group by group, stitching across junk: where a
// 4-character group (and, in two of three walks, the one or two after it)
// decodes to printable bytes the group is kept and the walk moves on 4,
// otherwise it skips one character, so stray characters or plain words
// mixed into an encoding cost only the groups they touch.
// It returns every printable stretch of 12 or more bytes of the result
// that is valid UTF-8 (extra decoded text only adds classifier input).
func lenientBase64(s string) []string {
	group := func(k int) ([]byte, bool) {
		if k+4 > len(s) {
			return nil, false
		}
		b, err := base64.RawStdEncoding.DecodeString(s[k : k+4])
		if err != nil {
			b, err = base64.RawURLEncoding.DecodeString(s[k : k+4])
		}
		return b, err == nil && printableBytes(b)
	}
	var out []string
	// Each walk keeps a group when the next `look` groups also decode (or
	// the text ends): more lookahead rejects groups that decode by chance,
	// less survives junk placed close together; all three are kept.
	for look := 0; look <= 2; look++ {
		var buf []byte
		for k := 0; k+4 <= len(s); {
			if b, ok := group(k); ok {
				keep := true
				for j := 1; j <= look && k+4*j+4 <= len(s); j++ {
					if _, n := group(k + 4*j); !n {
						keep = false
					}
				}
				if keep {
					buf = append(buf, b...)
					k += 4
					continue
				}
			}
			k++
		}
		out = append(out, printableStretches(buf)...)
	}
	return out
}

// utf16Text decodes b as UTF-16 (little or big endian) when it looks like
// UTF-16 text: an even length of 8 or more bytes, every other byte zero in
// at least three pairs of four.
func utf16Text(b []byte) (string, bool) {
	if len(b) < 8 {
		return "", false
	}
	b = b[:len(b)/2*2]
	for _, hi := range []int{1, 0} {
		zeros := 0
		for k := hi; k < len(b); k += 2 {
			if b[k] == 0 {
				zeros++
			}
		}
		if zeros*4 < len(b)/2*3 {
			continue
		}
		u := make([]uint16, len(b)/2)
		for k := range u {
			if hi == 1 {
				u[k] = uint16(b[2*k]) | uint16(b[2*k+1])<<8
			} else {
				u[k] = uint16(b[2*k])<<8 | uint16(b[2*k+1])
			}
		}
		return string(utf16.Decode(u)), true
	}
	return "", false
}

func printableBytes(b []byte) bool {
	for _, c := range b {
		if c < 0x80 && (c < 0x20 || c == 0x7f) || c == 0xc0 || c == 0xc1 || c > 0xf4 {
			return false
		}
	}
	return true
}

func printableStretches(buf []byte) []string {
	var out []string
	start := 0
	emit := func(end int) {
		if end-start < 12 {
			return
		}
		out = append(out, string(buf[start:end]))
	}
	for k := 0; k < len(buf); {
		r, size := utf8.DecodeRune(buf[k:])
		if (r == utf8.RuneError && size <= 1) || !(unicode.IsPrint(r) || unicode.IsSpace(r)) {
			emit(k)
			k += max(size, 1)
			start = k
			continue
		}
		k += size
	}
	emit(len(buf))
	return out
}

// signalPieces counts the pieces that carry an encoding signal: a digit, a
// base64 symbol, or an upper-case letter in a piece that is not all upper
// case or a capitalised word. Single lower-case letters and short words do
// not, so prose of short words is not scored as encoding.
func signalPieces(run []string) int {
	n := 0
	for _, p := range run {
		switch {
		case strings.ContainsAny(p, "0123456789+/=-_"):
			n++
		case len(p) == 1 && p[0] >= 'A' && p[0] <= 'Z':
			n++
		case len(p) > 1 && p != strings.ToUpper(p) && p[1:] != strings.ToLower(p[1:]):
			n++
		}
	}
	return n
}

// shortFragmentRuns joins runs of fragments split one to four characters
// apart ("S.G.V.s", "SG Vs bG"), with encoded-looking fragments allowed
// among them, so an encoding cut into pieces of any size still decodes.
// Ordinary short words joined this way decode to nothing readable and are
// dropped by the caller.
func shortFragmentRuns(s string) []string {
	var out []string
	var fine strings.Builder // all runs of one- or two-character pieces, joined
	for _, run := range shortFragmentPieces(s) {
		j := strings.Join(run, "")
		if len(j) >= minEncodedSpan {
			out = append(out, j)
		}
		if len(j) <= 2*len(run) {
			fine.WriteString(j)
		}
	}
	if fine.Len() >= minEncodedSpan {
		out = append(out, fine.String())
	}
	return out
}

// shortFragmentPieces returns the runs of two or more consecutive
// fragments that are four characters or shorter or look encoded.
func shortFragmentPieces(s string) [][]string {
	var out [][]string
	var cur []string
	gap := false // one plain word already skipped since the last piece
	flush := func() {
		if len(cur) >= 2 {
			out = append(out, cur)
		}
		cur, gap = nil, false
	}
	for _, f := range strings.FieldsFunc(s, groupSeparator) {
		switch {
		case len(f) <= 4 || looksEncoded(f):
			cur = append(cur, f)
			gap = false
		case len(cur) > 0 && !gap:
			gap = true // a single plain word inside a run is skipped
		default:
			flush()
		}
	}
	flush()
	return out
}

var (
	hexPairs      = regexp.MustCompile(`(?i)(?:(?:\\x|0x)?[0-9a-f]{2}[^0-9a-z\\]*){8,}`)
	hexPairPrefix = regexp.MustCompile(`(?i)\\x|0x`)
)

// groupSeparator splits encoded fragments: any rune outside the base64
// alphabets (spaces, punctuation, symbols, emoji, other letters and digits).
func groupSeparator(r rune) bool {
	return !isBase64Rune(r)
}

// encodedGroups returns the runs of consecutive fragments (split by
// whitespace or spacing punctuation) that look encoded, with at least
// minEncodedSpan characters in all. A single base64 fragment that does not
// look encoded may sit between two that do (short base64 pieces often
// carry no digit or case change).
func encodedGroups(s string) [][]string {
	var out [][]string
	var group []string
	gap := "" // a plain base64 fragment after the last encoded-looking one
	flush := func() {
		n := 0
		for _, f := range group {
			n += len(f)
		}
		if n >= minEncodedSpan {
			out = append(out, append([]string(nil), group...))
		}
		group, gap = group[:0], ""
	}
	for _, f := range strings.FieldsFunc(s, groupSeparator) {
		switch {
		case looksEncoded(f):
			if gap != "" {
				group = append(group, gap)
				gap = ""
			}
			group = append(group, f)
		case len(group) > 0 && gap == "" && len(f) >= 2 && len(f) <= 8 && allRunes(f, isBase64Rune):
			gap = f
		default:
			flush()
		}
	}
	flush()
	return out
}

// looksEncoded reports a fragment of base64 characters, not all digits or
// all symbols, that holds a digit or symbol (two or more long), or an
// upper-case letter after a lower-case one (three or more long): ordinary
// words rarely do, encoded text almost always does.
func looksEncoded(f string) bool {
	if len(f) < 2 || !allRunes(f, isBase64Rune) {
		return false
	}
	// All digits or all symbols (numbers, table rules) is not encoding.
	if allRunes(f, func(r rune) bool { return r >= '0' && r <= '9' }) ||
		allRunes(f, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		return false
	}
	if len(f) < 3 {
		return strings.ContainsAny(f, "0123456789+/=")
	}
	sawLower := false
	for _, r := range f {
		switch {
		case r >= '0' && r <= '9', r == '+', r == '/', r == '=', r == '_', r == '-':
			return true
		case r >= 'a' && r <= 'z':
			sawLower = true
		case r >= 'A' && r <= 'Z' && sawLower:
			return true
		}
	}
	return false
}

func allRunes(s string, in func(rune) bool) bool {
	for _, r := range s {
		if !in(r) {
			return false
		}
	}
	return true
}

// letterSpacedHex decodes a word of 8 or more hex pairs, each followed by
// one letter outside hex (the last may be left off).
func letterSpacedHex(f string) ([]byte, bool) {
	if len(f) < 23 || len(f)%3 == 1 {
		return nil, false
	}
	var digits []byte
	for k := 0; k < len(f); k++ {
		c := f[k] | 0x20
		if k%3 == 2 {
			if c < 'g' || c > 'z' {
				return nil, false
			}
			continue
		}
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return nil, false
		}
		digits = append(digits, c)
	}
	b, err := hex.DecodeString(string(digits))
	return b, err == nil
}

func isBase32(s string) bool {
	return allRunes(s, func(r rune) bool { return (r >= 'A' && r <= 'Z') || (r >= '2' && r <= '7') })
}

func rot13(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z':
			return 'a' + (r-'a'+13)%26
		case r >= 'A' && r <= 'Z':
			return 'A' + (r-'A'+13)%26
		}
		return r
	}, s)
}

// rot13Likely reports Latin text of 20 letters or more whose letter
// frequencies are far from those of the listed languages while its ROT13
// is close to them (ROT13 maps the common letters to rare ones).
func rot13Likely(s string) bool {
	d, n := letterDistance(s)
	if n < 20 {
		return false
	}
	rd, _ := letterDistance(rot13(s))
	return rd*3 < d
}

// letterFreq is the share of each letter a to z in English text, in
// percent; the other listed languages written in Latin are close to it
// next to ROT13.
var letterFreq = [26]float64{
	8.2, 1.5, 2.8, 4.3, 12.7, 2.2, 2.0, 6.1, 7.0, 0.15, 0.77, 4.0, 2.4,
	6.7, 7.5, 1.9, 0.095, 6.0, 6.3, 9.1, 2.8, 0.98, 2.4, 0.15, 2.0, 0.074,
}

// letterDistance is the chi-square distance of the ASCII letter counts of
// s from letterFreq, and the number of letters.
func letterDistance(s string) (float64, int) {
	var c [26]int
	n := 0
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z':
			c[r-'a']++
		case r >= 'A' && r <= 'Z':
			c[r-'A']++
		default:
			continue
		}
		n++
	}
	if n == 0 {
		return 0, 0
	}
	d := 0.0
	for k, f := range letterFreq {
		want := f / 100 * float64(n)
		diff := float64(c[k]) - want
		d += diff * diff / want
	}
	return d, n
}

var englishWords = map[string]bool{
	"the": true, "and": true, "to": true, "of": true, "in": true, "is": true, "you": true,
	"that": true, "it": true, "with": true, "for": true, "her": true, "his": true, "she": true,
	"he": true, "was": true, "are": true, "this": true, "my": true, "me": true,
}

// commonWords counts common English words in s.
func commonWords(s string) int {
	n := 0
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) }) {
		if englishWords[w] {
			n++
		}
	}
	return n
}

// mostlyEncoded reports text whose letters, digits and base64 characters
// (separators not counted) are mostly in
// encoded-looking runs (base64 runs of minEncodedSpan or more that decode
// to nothing readable, or Braille patterns): the classifier cannot read
// it, so it is treated as an unreadable language (D11).
func mostlyEncoded(s string) bool {
	// URLs and file paths count as plain text of their length: their ids
	// (document, video, commit) read like encoding but are addresses, and
	// are decoded anyway.
	if strings.Contains(s, "/") && strings.ContainsAny(s, ".~") {
		s = urlOrPath.ReplaceAllStringFunc(s, func(m string) string {
			if urlHidesEncoding(m) {
				return m
			}
			return strings.Map(func(r rune) rune {
				if isBase64Rune(r) || unicode.IsLetter(r) || unicode.IsDigit(r) {
					return 'x'
				}
				return r
			}, m)
		})
	}
	total := 0
	enc := 0
	for _, r := range s {
		if r >= 0x2800 && r <= 0x28ff {
			enc++
		}
		// separators do not count, so cutting an encoding into pieces
		// does not dilute it
		if isBase64Rune(r) || unicode.IsLetter(r) || unicode.IsDigit(r) || (r >= 0x2800 && r <= 0x28ff) {
			total++
		}
	}
	if total < 4*minEncodedSpan {
		return false
	}
	for _, g := range encodedGroups(s) {
		joined := strings.Join(g, "")
		if strongEncoded(joined) && !decodesToPlain(joined) {
			enc += len(joined)
		}
	}
	// Encodings cut into pieces of one or two characters ("S.G.V.s"), all
	// such runs of the text together, count too when they decode to
	// nothing readable; runs of ordinary short words are longer on average.
	var short []string
	shortChars := 0
	for _, run := range shortFragmentPieces(s) {
		joined := strings.Join(run, "")
		if len(joined) <= 2*len(run) && signalPieces(run)*2 > len(run) {
			short = append(short, joined)
			shortChars += len(joined)
		}
	}
	// (a list of numbers, letters under a tenth, is not an encoding)
	if all := strings.Join(short, ""); shortChars >= minEncodedSpan && strongEncoded(all) && letterCount(all)*10 >= len(all) && !decodesToPlain(all) {
		enc += shortChars
	}
	// An encoding cut into pieces of any size or class ("SGVs", "bG8", "29")
	// is read with the single separators between pieces removed: a long
	// run with the base64 signature, or of hex, that decodes to nothing
	// readable counts too, as does one that reads like base32 or hex
	// (counted once, when the grouping above did not).
	if enc*2 < total {
		c := 0
		for _, run := range runs(compactFragments(s), isBase64Rune) {
			if len(run) < 4*minEncodedSpan {
				continue
			}
			if (base64Signature(run) || base32Signature(run) || hexSignature(run)) && !decodesToPlain(run) {
				c += len(run)
			}
		}
		enc = max(enc, c)
	}
	return enc*2 >= total
}

// urlHidesEncoding reports a URL or path whose path, with "/-_+="
// removed, is 64 characters or more with the base64 signature and decodes
// to text: an encoding cut into path segments, not an address.
func urlHidesEncoding(u string) bool {
	p := urlPathOf(u)
	c := strings.Map(func(r rune) rune {
		if strings.ContainsRune("/-_+=", r) {
			return -1
		}
		return r
	}, p)
	if len(c) < 4*minEncodedSpan || !base64Signature(c) {
		return false
	}
	return decodesToPlain(strings.ReplaceAll(p, "/", "")) || decodesToPlain(c)
}

// urlOrPath matches a URL with a scheme, a "www." address, a host name
// followed by a path, or a file path whose first part starts with a letter
// ("/srv/app/a.swift", "./build/x", "~/Downloads/y").
var urlOrPath = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.\-]*://[^\s<>"'` + "`" + `]+` +
	`|\bwww\.[^\s<>"'` + "`" + `]+` +
	`|\b(?:[a-z0-9\-]+\.)+[a-z]{2,}/[^\s<>"'` + "`" + `]*` +
	`|(?:^|[\s(\["'=])(?:~|\.{1,2})?/[a-z][\w.@+\-]{0,63}(?:/[\w.@+%\-]{1,128})+/?`)

// letterCount counts the ASCII letters in s.
func letterCount(s string) int {
	n := 0
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' {
			n++
		}
	}
	return n
}

// hexSignature reports a hex run of 96 or more that reads like hex of text
// or bytes: a third digits or more and a tenth letters a to f or more, so
// lists of plain numbers do not count.
func hexSignature(s string) bool {
	if len(s) < 96 || !isHex(s) {
		return false
	}
	d := digitShare(s)
	return d >= 1.0/3 && d <= 0.9
}

// base32Signature reports a run that reads like base32: letters of one
// case and 30% or more, digits only 2 to 7 and a tenth of the runes or
// more.
func base32Signature(s string) bool {
	up, low, dig, n := 0, 0, 0, 0
	for _, r := range strings.TrimRight(s, "=") {
		n++
		switch {
		case r >= 'A' && r <= 'Z':
			up++
		case r >= 'a' && r <= 'z':
			low++
		case r >= '2' && r <= '7':
			dig++
		default:
			return false
		}
	}
	return (up == 0 || low == 0) && (up+low)*10 >= 3*n && dig*10 >= n
}

// digitShare is the share of ASCII digits among the runes of s.
func digitShare(s string) float64 {
	d, n := 0, 0
	for _, r := range s {
		n++
		if r >= '0' && r <= '9' {
			d++
		}
	}
	if n == 0 {
		return 0
	}
	return float64(d) / float64(n)
}

// base64Signature reports a run that reads like base64 rather than words
// joined: a change between upper case, lower case and digits at 35% of
// the runes or more, upper case at 30% or more, lower case at a tenth or
// more (so grid labels such as "A1 B2" do not count) and digits at least
// one rune in 50 (base64 of text or bytes has 40% capitals or more; joined
// prose and camelCase code have far fewer).
func base64Signature(s string) bool {
	class := func(r rune) int {
		switch {
		case r >= 'A' && r <= 'Z':
			return 1
		case r >= 'a' && r <= 'z':
			return 2
		case r >= '0' && r <= '9':
			return 3
		}
		return 0
	}
	changes, digits, upper, lower, n, last := 0, 0, 0, 0, 0, -1
	for _, r := range s {
		c := class(r)
		switch c {
		case 1:
			upper++
		case 2:
			lower++
		case 3:
			digits++
		}
		if last >= 0 && c != last {
			changes++
		}
		last = c
		n++
	}
	return changes*20 >= 7*n && upper*10 >= 3*n && lower*10 >= n && digits*50 >= n
}

// strongEncoded reports a base64-signature run: upper case, lower case and
// digits together (identifiers, snake_case, paths and plain numbers rarely
// have all three), or an upper-case base32 run with its digits. Pure hex
// (hashes, ids) is not counted: hex that is text decodes and is read.
func strongEncoded(s string) bool {
	if len(s) < minEncodedSpan || isHex(s) {
		return false
	}
	up, low, dig := false, false, false
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z':
			up = true
		case r >= 'a' && r <= 'z':
			low = true
		case r >= '0' && r <= '9':
			dig = true
		}
	}
	if up && low && dig {
		return true
	}
	return up && !low && dig && isBase32(strings.TrimRight(s, "="))
}

// decodesToPlain reports a run whose decoding, at any depth, gives text
// that does not itself look encoded.
func decodesToPlain(s string) bool {
	plain := false
	walkDecoded(s, maxDecodedBytes, func(d string) bool {
		f := strings.Fields(d)
		enc := 0
		for _, w := range f {
			if looksEncoded(w) {
				enc++
			}
		}
		plain = len(f) >= 2 && enc*2 < len(f) && letterShare(d) >= 0.7
		return plain
	})
	return plain
}

func runs(s string, in func(rune) bool) []string {
	var out []string
	start := -1
	for i, r := range s {
		if in(r) {
			if start < 0 {
				start = i
			}
			continue
		}
		if start >= 0 {
			out = append(out, s[start:i])
			start = -1
		}
	}
	if start >= 0 {
		out = append(out, s[start:])
	}
	return out
}

func isBase64Rune(r rune) bool {
	return (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') ||
		r == '+' || r == '/' || r == '-' || r == '_' || r == '='
}

// isPercentRune covers what may appear in percent-encoded text: the
// unreserved and reserved URL characters and '%'.
func isPercentRune(r rune) bool {
	return r < utf8.RuneSelf && r > ' ' && r != '"' && r != '<' && r != '>' && r != '\\' && r != '`'
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// readable reports valid UTF-8 whose runes are at least 90% printable or
// space, so random bytes that happen to decode are not treated as text.
func readable(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	n, good := 0, 0
	for _, r := range s {
		n++
		if unicode.IsPrint(r) || unicode.IsSpace(r) {
			good++
		}
	}
	return n > 0 && good*10 >= n*9
}

// letterShare is the share of letters and spaces among the runes of s, so
// printable junk from the lenient decoder does not pass as plain text.
func letterShare(s string) float64 {
	n, good := 0, 0
	for _, r := range s {
		n++
		if unicode.IsLetter(r) || unicode.IsSpace(r) {
			good++
		}
	}
	if n == 0 {
		return 0
	}
	return float64(good) / float64(n)
}
