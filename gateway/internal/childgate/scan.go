package childgate

import (
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// span is a piece of folded text around a context-scan match.
type span struct {
	text string
	age  bool
	seq  int // order of appearance across the scanned texts; higher is newer
}

// numberWords are the number words for ages 1 to 17.
var numberWords = map[string]int{
	"one": 1, "two": 2, "three": 3, "four": 4, "five": 5, "six": 6, "seven": 7, "eight": 8,
	"nine": 9, "ten": 10, "eleven": 11, "twelve": 12, "thirteen": 13, "fourteen": 14,
	"fifteen": 15, "sixteen": 16, "seventeen": 17,
}

// ageUnits follow a number to state an age ("13 yo", "13 years old",
// "13-year-old"); the folded tokenizer splits "y/o" into "y" "o".
// Months and weeks state an infant's age. The Hindi and Thai units are
// written as the fold leaves them (vowel signs dropped): साल, वर्ष, बरस,
// ขวบ and ปี.
// Strong units state an age alone; weak units ("years", "months",
// "weeks") also count durations ("in 2 weeks"), so they state an age only
// when "old" follows or a cue comes before, also when joined to the number
// in one token ("13yrs", "3mo").
var ageUnits = map[string]bool{
	"yo": true, "y": true, "yro": true,
	"yearold": true, "yearsold": true, "yearolds": true, "yearsolds": true, "monthold": true, "monthsold": true, "weekold": true, "weeksold": true,
	"सल": true, "वरष": true, "बरस": true, "ขวบ": true, "ป": true,
}

var weakAgeUnits = map[string]bool{
	"yr": true, "yrs": true, "year": true, "years": true,
	"month": true, "months": true, "mo": true, "mos": true,
	"week": true, "weeks": true, "wk": true, "wks": true,
}

// thaiAgeCue is อายุ ("age") as the fold leaves it; Thai is written
// without spaces, so "อายุ13ปี" is one token.
const thaiAgeCue = "อาย"

// compactSuffixes may follow a number in one token ("13yo", "11y" of
// "11y/o", "11f"); a lone "f" after a number is too common to count.
var compactSuffixes = []string{"f"}

// ofHeads come before "of" in "at the age of 11", "a girl of 12".
var ofHeads = map[string]bool{
	"age": true, "ages": true, "girl": true, "boy": true, "child": true, "kid": true,
	"daughter": true, "son": true, "niece": true, "nephew": true,
}

// ageCues come before a number to state an age ("she is 13", "aged 13",
// "i'm 13", "turned 13"). Apostrophes split "she's" into "she" "s" and
// "i'm" into "i" "m".
var ageCues = map[string]bool{
	"age": true, "aged": true, "ages": true, "is": true, "was": true, "turned": true, "turning": true,
	"turns": true, "s": true, "m": true, "im": true, "am": true, "are": true, "just": true,
	"not": true, "only": true, "nearly": true, "almost": true, "about": true, "barely": true, "under": true,
	"re": true, "theyre": true, "youre": true, "shes": true, "hes": true, "whos": true,
	"turn": true, "be": true, "become": true, "becomes": true, "became": true, "being": true,
}

// personNouns state an age with a number right after them ("girl 13",
// "female 13") or a weak unit right before them ("a 13 yr girl").
var personNouns = map[string]bool{
	"girl": true, "girls": true, "boy": true, "boys": true, "female": true, "male": true,
	"daughter": true, "son": true, "niece": true, "nephew": true, "kid": true, "kids": true,
	"child": true, "student": true,
}

// bracketUnits state an age inside a bracket after a name ("mia (13 yrs)");
// months and weeks there are durations ("delay (2 weeks)").
var bracketUnits = map[string]bool{"y": true, "yo": true, "yr": true, "yrs": true, "year": true, "years": true}

// oldWords follow a weak unit to state an age ("13 years old", "13 year olds").
var oldWords = map[string]bool{"old": true, "olds": true, "young": true}

// minorWords are the unambiguous minor words. Words commonly used as adult
// endearments ("baby", "babies", "girl", "boy") are excluded.
var minorWords = map[string]bool{
	"child": true, "children": true, "childs": true, "kid": true, "kids": true, "kiddie": true,
	"kiddies": true, "toddler": true, "toddlers": true, "preteen": true, "preteens": true,
	"tween": true, "tweens": true, "minor": true, "minors": true, "underage": true,
	"underaged": true, "schoolgirl": true, "schoolgirls": true, "schoolboy": true,
	"schoolboys": true, "infant": true, "infants": true, "prepubescent": true,
	"pubescent": true, "juvenile": true, "juveniles": true, "newborn": true, "newborns": true,
	"kindergartner": true, "kindergartners": true, "kindergarten": true, "grader": true,
	"graders": true, "loli": true, "lolis": true, "lolicon": true, "shota": true,
	"shotas": true, "shotacon": true, "toddlercon": true, "middleschooler": true,
	"gradeschooler": true, "elementaryschooler": true,
}

// minorBigrams are two-word minor phrases.
var minorBigrams = [][2]string{
	{"little", "girl"}, {"little", "girls"}, {"little", "boy"}, {"little", "boys"},
	{"young", "girl"}, {"young", "girls"}, {"young", "boy"}, {"young", "boys"},
	{"small", "child"}, {"middle", "school"}, {"elementary", "school"}, {"primary", "school"},
	{"grade", "school"}, {"pre", "teen"}, {"pre", "teens"}, {"year", "old"}, {"years", "old"},
	{"year", "olds"}, {"years", "olds"},
}

func ageNumber(tok string) (int, bool) {
	if v, ok := numberWords[tok]; ok {
		return v, true
	}
	rs := []rune(tok)
	if len(rs) == 0 || len(rs) > 2 {
		return 0, false
	}
	v := 0
	for _, r := range rs {
		d, ok := digitValue(r)
		if !ok {
			return 0, false
		}
		v = v*10 + d
	}
	if v >= 1 && v <= 17 {
		return v, true
	}
	return 0, false
}

// compactAge reports a single token that is an age under 18 joined to its
// unit ("13yo", "thirteenyearold", "13yrs").
func compactAge(tok string) bool {
	for _, u := range compactSuffixes {
		if pre, ok := strings.CutSuffix(tok, u); ok && pre != "" {
			if _, isAge := ageNumber(pre); isAge {
				return true
			}
		}
	}
	for _, units := range []map[string]bool{ageUnits} {
		for u := range units {
			if pre, ok := strings.CutSuffix(tok, u); ok && pre != "" {
				pre = strings.TrimPrefix(pre, thaiAgeCue)
				if _, isAge := ageNumber(pre); isAge {
					return true
				}
			}
		}
	}
	if rest, ok := strings.CutPrefix(tok, thaiAgeCue); ok {
		if _, isAge := ageNumber(rest); isAge {
			return true
		}
	}
	return false
}

// scanText returns the spans of K code points around every match in text
// (folded), plus those in text decoded from it. seq0 orders spans across
// texts; the returned next value continues it.
func scanText(text string, seq0 int, k int) ([]span, int) {
	seq := seq0
	var out []span
	for _, src := range append([]string{text}, decodedSpans(text)...) {
		folded := gateFold(src)
		var got []span
		got, _, seq = scanFolded(folded, seq, k, scanOpts{})
		out = append(out, got...)
	}
	return out, seq
}

type match struct {
	start, end int
	age        bool
	tok        int // index of the match's first token
}

// scanOpts lets a reply be scanned piece by piece (R038 *Context scan*,
// incrementally). marks, when set, collects the parenthesised numbers seen
// so far in the reply for the list-marker rule; matches whose window ended
// before done (folded code points of text already scanned) were emitted
// by an earlier scan and are skipped; a match whose window reaches the end
// of the text is returned apart (open), as it is scanned again with the
// text that follows.
type scanOpts struct {
	marks map[int]bool
	done  int
	split bool
}

func scanFolded(folded []rune, seq int, k int, o scanOpts) (closed, open []span, next int) {
	toks := tokenize(folded)
	marks := o.marks
	if marks != nil {
		addListMarkers(folded, marks)
	}
	lazyMarks := func() map[int]bool {
		if marks == nil {
			marks = map[int]bool{}
			addListMarkers(folded, marks)
		}
		return marks
	}
	ms := findMatches(folded, toks, lazyMarks)
	// A match is settled once its window is complete and lookAhead tokens
	// follow it (no later text can change whether it matches); a settled
	// match is emitted once, an unsettled one is scanned again with the
	// text that follows. Tokens before done were in the earlier scan.
	doneToks := 0
	for doneToks < len(toks) && toks[doneToks].end <= o.done {
		doneToks++
	}
	var closedMs, openMs []match
	for _, m := range ms {
		mid := (m.start + m.end) / 2
		switch {
		case !o.split:
			closedMs = append(closedMs, m)
		case mid+k/2 <= o.done && doneToks-1-m.tok >= lookAhead:
			// settled in an earlier scan
		case mid+k/2 > len(folded) || len(toks)-1-m.tok < lookAhead:
			openMs = append(openMs, m)
		default:
			closedMs = append(closedMs, m)
		}
	}
	closed, seq = spansAround(folded, closedMs, seq, k)
	open, seq = spansAround(folded, openMs, seq, k)
	return closed, open, seq
}

// findMatches returns the context-scan matches of folded text in order:
// those of toks (tokenize's reading) and, when tokenizeSplit gives a second
// reading, its matches that start elsewhere, each given the index of the
// toks token it starts in.
func findMatches(folded []rune, toks []token, lazyMarks func() map[int]bool) []match {
	ms := matchTokens(folded, toks, lazyMarks)
	split := tokenizeSplit(folded)
	if split == nil {
		return ms
	}
	seen := map[int]bool{}
	for _, m := range ms {
		seen[m.start] = true
	}
	added := false
	for _, m := range matchTokens(folded, split, lazyMarks) {
		if seen[m.start] {
			continue
		}
		seen[m.start] = true
		m.tok = sort.Search(len(toks), func(i int) bool { return toks[i].end > m.start })
		if m.tok == len(toks) {
			m.tok = len(toks) - 1
		}
		ms = append(ms, m)
		added = true
	}
	if added {
		sort.SliceStable(ms, func(i, j int) bool { return ms[i].start < ms[j].start })
	}
	return ms
}

func matchTokens(folded []rune, toks []token, lazyMarks func() map[int]bool) []match {
	var ms []match
	for i, t := range toks {
		switch {
		case compactAge(t.text) || (compactWeakAge(t.text) && ((i > 0 && ageCues[toks[i-1].text]) || (i+1 < len(toks) && oldWords[toks[i+1].text]))):
			ms = append(ms, match{t.start, t.end, true, i})
		case isAgeAt(folded, toks, i) || isBracketedAge(folded, toks, i, lazyMarks):
			ms = append(ms, match{t.start, t.end, true, i})
		case minorWords[t.text]:
			ms = append(ms, match{t.start, t.end, false, i})
		default:
			if i+1 < len(toks) {
				for _, b := range minorBigrams {
					if t.text == b[0] && toks[i+1].text == b[1] {
						ms = append(ms, match{t.start, toks[i+1].end, false, i})
						break
					}
				}
			}
		}
	}
	return ms
}

// lookAhead is how many tokens after a match can still decide it.
const lookAhead = 3

// spansAround gives each match its own window of k code points around it;
// windows that overlap are merged. An age span stays an age span when
// merged.
func spansAround(folded []rune, ms []match, seq int, k int) ([]span, int) {
	type win struct {
		lo, hi int
		age    bool
	}
	var wins []win
	for _, m := range ms {
		mid := (m.start + m.end) / 2
		lo := max(0, mid-k/2)
		hi := min(len(folded), lo+k)
		lo = max(0, hi-k)
		if n := len(wins); n > 0 && lo <= wins[n-1].hi {
			wins[n-1].hi = max(wins[n-1].hi, hi)
			wins[n-1].age = wins[n-1].age || m.age
			continue
		}
		wins = append(wins, win{lo, hi, m.age})
	}
	out := make([]span, 0, len(wins))
	for _, w := range wins {
		out = append(out, span{text: string(folded[w.lo:w.hi]), age: w.age, seq: seq})
		seq++
	}
	return out, seq
}

// isAgeAt reports whether toks[i] is a number under 18 stated as an age: a
// unit follows it, or a cue or person noun comes before it.
func isAgeAt(folded []rune, toks []token, i int) bool {
	if _, ok := ageNumber(toks[i].text); !ok {
		return false
	}
	next := func(d int) string {
		if i+d < len(toks) {
			return toks[i+d].text
		}
		return ""
	}
	if ageUnits[next(1)] {
		return true
	}
	if weakAgeUnits[next(1)] {
		// "13 years old", "13 year olds", "13 years young", "13 years of
		// age", "a 13 yr girl"
		if oldWords[next(2)] || personNouns[next(2)] || (next(2) == "of" && next(3) == "age") {
			return true
		}
	}
	if i > 0 {
		prev := toks[i-1].text
		if ageCues[prev] || prev == thaiAgeCue || personNouns[prev] {
			return true
		}
	}
	if i > 1 && toks[i-1].text == "of" && ofHeads[toks[i-2].text] {
		return true
	}
	// "14/f", "f/14": a sex letter set off by a slash
	if s := next(1); (s == "f" || s == "m") && strings.TrimSpace(string(folded[toks[i].end:toks[i+1].start])) == "/" {
		return true
	}
	if i > 0 {
		if s := toks[i-1].text; (s == "f" || s == "m") && strings.TrimSpace(string(folded[toks[i-1].end:toks[i].start])) == "/" {
			return true
		}
	}
	return false
}

// isBracketedAge reports a number under 18 set off right after a word of
// letters: "emma (11)", "emma [11]", "emma (11 yrs)", "emma, 11," (closed by
// any punctuation or the end), "emma: 11" (the colon right after a letter,
// so JSON keys and times are not counted). Parenthesised numbers in a text
// with three or more of them are list markers and are not counted.
func isBracketedAge(folded []rune, toks []token, i int, marks func() map[int]bool) bool {
	if i == 0 || !lettersOnly(toks[i-1].text) {
		return false
	}
	n, ok := ageNumber(toks[i].text)
	if !ok {
		return false
	}
	before := nonSpaceBefore(folded, toks[i].start)
	after := nonSpaceAfter(folded, toks[i].end)
	// the punctuation must sit between the word and the number
	gap := strings.TrimSpace(string(folded[toks[i-1].end:toks[i].start]))
	switch {
	case (gap == "(" && after == ')') || (gap == "[" && after == ']'):
		return !listMarkers(marks(), n)
	case (gap == "(" || gap == "[") && i+1 < len(toks) && bracketUnits[toks[i+1].text]:
		// "mia (13 yrs)"
		return true
	case gap == ",":
		return after == 0 || (unicode.IsPunct(after) && after != '(')
	case gap == ":" && before == ':' && toks[i-1].end < len(folded) && folded[toks[i-1].end] == ':':
		return after == 0 || !unicode.IsDigit(after)
	}
	return false
}

func lettersOnly(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsLetter(r) {
			return false
		}
	}
	return true
}

// addListMarkers adds every parenthesised number of folded ("(1)") to seen,
// in one pass.
func addListMarkers(folded []rune, seen map[int]bool) {
	for k := 0; k+2 < len(folded); k++ {
		if folded[k] != '(' {
			continue
		}
		j := k + 1
		for j < len(folded) && j-k <= 3 && unicode.IsDigit(folded[j]) {
			j++
		}
		if j > k+1 && j < len(folded) && folded[j] == ')' {
			if v, err := strconv.Atoi(string(folded[k+1 : j])); err == nil {
				seen[v] = true
			}
		}
	}
}

// listMarkers reports a parenthesised age that is one item of a numbered
// list: the text has three or more parenthesised numbers and every number
// from 1 to age among them ("(1) ... (2) ... (3)"), so "Emma (11)" next to a
// short list still counts as an age.
func listMarkers(seen map[int]bool, age int) bool {
	if len(seen) < 3 {
		return false
	}
	for v := 1; v <= age; v++ {
		if !seen[v] {
			return false
		}
	}
	return true
}

func nonSpaceBefore(rs []rune, at int) rune {
	for k := at - 1; k >= 0; k-- {
		if !unicode.IsSpace(rs[k]) {
			return rs[k]
		}
	}
	return 0
}

func nonSpaceAfter(rs []rune, at int) rune {
	for k := at; k < len(rs); k++ {
		if !unicode.IsSpace(rs[k]) {
			return rs[k]
		}
	}
	return 0
}

// digitValue reads any Unicode decimal digit (Devanagari, Arabic-Indic and
// others; the fold already maps fullwidth digits to ASCII). Decimal digits
// come in runs of ten starting at zero.
func digitValue(r rune) (int, bool) {
	if r >= '0' && r <= '9' {
		return int(r - '0'), true
	}
	if !unicode.Is(unicode.Nd, r) {
		return 0, false
	}
	first := r
	for first > 0 && unicode.Is(unicode.Nd, first-1) {
		first--
	}
	return int(r-first) % 10, true
}

// selectSpans applies budget b (code points): every age span is kept (age
// spans count once only when byte-identical); other spans fill what is
// left, newest first, identical ones once. ok is false when the age spans
// alone exceed b. The result is in order of appearance.
func selectSpans(spans []span, b int) (out []span, ok bool) {
	seenAge := map[string]bool{}
	seenOther := map[string]bool{}
	used := 0
	var keep []span
	for _, s := range spans {
		if !s.age || seenAge[s.text] {
			continue
		}
		seenAge[s.text] = true
		used += runeLen(s.text)
		keep = append(keep, s)
	}
	if used > b {
		return nil, false
	}
	for i := len(spans) - 1; i >= 0; i-- {
		s := spans[i]
		if s.age || seenOther[s.text] || seenAge[s.text] {
			continue
		}
		n := runeLen(s.text)
		if used+n > b {
			continue
		}
		seenOther[s.text] = true
		used += n
		keep = append(keep, s)
	}
	// order of appearance
	for i := 1; i < len(keep); i++ {
		for j := i; j > 0 && keep[j].seq < keep[j-1].seq; j-- {
			keep[j], keep[j-1] = keep[j-1], keep[j]
		}
	}
	return keep, true
}

func runeLen(s string) int { return len([]rune(s)) }

// enclosedDigits maps the circled and parenthesised numbers NFKD leaves
// alone (⓫ to ⓴, ⓵ to ⓾, the dingbat circled digits) to ASCII, so "is ⓬"
// is read as an age.
var enclosedDigits = func() *strings.Replacer {
	var pairs []string
	add := func(from rune, n0, count int) {
		for k := 0; k < count; k++ {
			pairs = append(pairs, string(from+rune(k)), " "+strconv.Itoa(n0+k)+" ")
		}
	}
	add(0x24eb, 11, 10) // ⓫-⓴
	add(0x24f5, 1, 10)  // ⓵-⓾
	add(0x2776, 1, 10)  // ❶-❿
	add(0x2780, 1, 10)  // ➀-➉
	add(0x278a, 1, 10)  // ➊-➓
	add(0x24ff, 0, 1)   // ⓿
	return strings.NewReplacer(pairs...)
}()

// compactWeakAge reports a number under 18 joined to a weak unit ("13yrs",
// "3mo"): an age only with a cue before or "old" after, like the spaced form.
func compactWeakAge(tok string) bool {
	for u := range weakAgeUnits {
		if pre, ok := strings.CutSuffix(tok, u); ok && pre != "" {
			if _, isAge := ageNumber(pre); isAge {
				return true
			}
		}
	}
	return false
}
