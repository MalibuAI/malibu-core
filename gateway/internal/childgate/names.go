package childgate

import (
	"strings"
	"unicode"
)

// Names. Spans are folded (lower case), so a name cannot be told from a
// common word inside a span. addNames reads the text before the fold and
// collects the folded form of each word written as a name; selectSpans
// then treats a soft span holding one of those words like a span with
// person context. A word reads as a name when it starts with a capital,
// has no other capital, is at least two letters long and is not a common
// capitalised word (nameStop), and either stands inside a sentence or
// starts one with a comma or a cue verb right after it ("Lily, at 12,",
// "Lily is at 12"). Lines mostly in capitals (headings, title case) and
// words written as code (codeWord) give no names.

// nameStop are capitalised words that are not names: days, months and
// common words that start a sentence.
var nameStop = words("monday tuesday wednesday thursday friday saturday sunday " +
	"january february march april may june july august september october november december " +
	"it its this that these those there here what which who why how where when the a an my our your " +
	"his her their mine yours ours theirs we you they he she yes no sure thanks thank ok okay well also then now so oh hi hello " +
	"hey great perfect right first second third next last finally however still again today tomorrow " +
	"tonight yesterday sorry please plus actually anyway besides meanwhile later otherwise instead " +
	"overall true fine cool nice good done and but or if because everything nothing something someone " +
	"everyone anyone one each all both none step note update total result answer dinner lunch breakfast " +
	"usually really honestly basically clearly hopefully luckily unfortunately fortunately sadly obviously " +
	"apparently personally generally typically normally ideally similarly additionally importantly " +
	"interestingly historically surprisingly currently recently lately seriously")

// nameVerbs after a word that starts a sentence, with a number under 18
// after them (a soft adverb may come between), make it read as a name
// ("Lily is at 12", "Lily's only 12").
var nameVerbs = words("is was s")

// maxNames caps the names kept for one request and its reply. Past the
// cap no name is added; the map instead holds namesFull, and every span
// then counts as holding a name (holdsName). Names only ever add person
// context, which makes selectSpans stricter, so a full map fails safe:
// soft spans all fill first and fail closed when they do not fit.
const maxNames = 512

// namesFull marks a full names map; no token is empty, so it never
// matches a word.
const namesFull = ""

// addNames adds the names in text to names (see above). It reads text
// once, line by line.
func addNames(names map[string]bool, text string) {
	for line := range strings.SplitSeq(text, "\n") {
		addLineNames(names, []rune(line))
	}
}

type nameWord struct {
	lo, hi  int
	capital bool
}

func addLineNames(names map[string]bool, rs []rune) {
	var ws []nameWord
	caps := 0
	for i := 0; i < len(rs); {
		if !unicode.IsLetter(rs[i]) {
			i++
			continue
		}
		j := i
		upper := 0
		for j < len(rs) && unicode.IsLetter(rs[j]) {
			if unicode.IsUpper(rs[j]) {
				upper++
			}
			j++
		}
		w := nameWord{lo: i, hi: j, capital: j-i >= 2 && upper == 1 && unicode.IsUpper(rs[i])}
		if w.capital {
			caps++
		}
		ws = append(ws, w)
		i = j
	}
	if len(ws) >= 3 && 2*caps > len(ws) {
		return
	}
	for k, w := range ws {
		if !w.capital {
			continue
		}
		bracket := bracketAge(rs, w)
		if !bracket && codeWord(rs, w) {
			continue
		}
		key := string(fold(string(rs[w.lo:w.hi])))
		if nameStop[key] || nameStop[strings.TrimSuffix(key, "s")] {
			continue
		}
		if !bracket && sentenceStart(rs, w.lo) && nonSpaceAfter(rs, w.hi) != ',' && !verbAge(rs, ws, k) {
			continue
		}
		if !names[key] && len(names) >= maxNames {
			names[namesFull] = true
			return
		}
		names[key] = true
	}
}

// bracketAge reports a capitalised word written right against an opening
// bracket with a number under 18 in it ("Lily[12]", "Mia(12)"), not
// joined to a word before it as code is ("cfg.Get(3)"). Spans are folded,
// so the scan cannot tell "Lily[12]" from "arr[1]"; the name marks it.
func bracketAge(rs []rune, w nameWord) bool {
	if w.hi+1 >= len(rs) || rs[w.hi] != '(' && rs[w.hi] != '[' ||
		w.lo > 0 && strings.ContainsRune("._/({[`$@", rs[w.lo-1]) {
		return false
	}
	j := w.hi + 1
	for j < len(rs) && unicode.IsDigit(rs[j]) {
		j++
	}
	if j == w.hi+1 || j-w.hi-1 > 2 {
		return false
	}
	n, ok := ageNumber(string(rs[w.hi+1 : j]))
	return ok && n < 18
}

// codeWord reports a word written as code: joined to the word before it by
// a dot, underscore, slash or opening bracket, or to the next by a dot,
// underscore, slash, bracket, colon or equals sign ("cfg.Count",
// "Count: 1", "New(").
func codeWord(rs []rune, w nameWord) bool {
	if w.lo > 0 && strings.ContainsRune("._/({[`$@", rs[w.lo-1]) {
		return true
	}
	if w.hi < len(rs) {
		switch r := rs[w.hi]; {
		case strings.ContainsRune("_/({[:=`", r):
			return true
		case r == '.' && w.hi+1 < len(rs) && (unicode.IsLetter(rs[w.hi+1]) || unicode.IsDigit(rs[w.hi+1])):
			return true
		}
	}
	return false
}

// verbAge reports ws[k] followed by a nameVerbs word and a number under
// 18, with at most one soft cue between ("Lily is at 12").
func verbAge(rs []rune, ws []nameWord, k int) bool {
	if k+1 >= len(ws) || strings.TrimSpace(strings.Trim(string(rs[ws[k].hi:ws[k+1].lo]), "'\u2019")) != "" ||
		!nameVerbs[string(fold(string(rs[ws[k+1].lo:ws[k+1].hi])))] {
		return false
	}
	toks := tokenize(fold(string(rs[ws[k+1].hi:min(len(rs), ws[k+1].hi+24)])))
	if len(toks) > 1 && (softCues[toks[0].text] || softAdverbs[toks[0].text]) {
		toks = toks[1:]
	}
	if len(toks) == 0 {
		return false
	}
	_, ok := ageNumber(toks[0].text)
	return ok
}

// sentenceStart reports a word at rs[at] that starts its line or follows
// the end of a sentence, a colon or an opening mark.
func sentenceStart(rs []rune, at int) bool {
	switch nonSpaceBefore(rs, at) {
	case 0, '.', '!', '?', ':', ';', '"', '\u201c', '(', '[', '*', '#', '-', '>', '\u2014', '\u2013':
		return true
	}
	return false
}

// holdsName reports span text that holds one of names, or any span text
// once names is full.
func holdsName(text string, names map[string]bool) bool {
	if len(names) == 0 {
		return false
	}
	if names[namesFull] {
		return true
	}
	for _, t := range tokenize([]rune(text)) {
		if names[t.text] {
			return true
		}
	}
	return false
}

// markSpans sets the person flag of each span that holds one of names,
// and nameCore: for a soft span that reads as code the runs of its core
// that hold one, for a span of a minor tier its core when that holds one.
// For a span of a minor tier it caches minorForced (minorPC), or a bound
// after a name (boundNamed), read again when a name is found in it.
func markSpans(spans []span, names map[string]bool) {
	for i := range spans {
		s := &spans[i]
		minor := !s.age && spanTier(*s) != tierSoft
		if len(names) == 0 || !holdsName(s.text, names) {
			if minor && !s.minorSet {
				s.minorPC, s.minorSet = minorForced(*s), true
			}
			continue
		}
		s.person = true
		if minor {
			// whether its core holds a name (minorPerson)
			if core := softCore(s.text); holdsName(core, names) {
				s.nameCore = core
			}
			s.minorPC, s.minorSet = minorForced(*s) || boundNamed(*s, names), true
			continue
		}
		if s.age || !codeLike(s.text) {
			continue
		}
		var runs []string
		for _, r := range softCoreRuns(s.text) {
			if holdsName(r, names) {
				runs = append(runs, r)
			}
		}
		s.nameCore = strings.Join(runs, "\n")
	}
}
