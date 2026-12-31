package childgate

import (
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// span is a piece of folded text around a context-scan match.
type span struct {
	text string
	age  bool // a strong age (tier tierAge): always kept, or the check fails closed
	tier int  // the strongest tier of the matches it holds
	seq  int  // order of appearance across the scanned texts; higher is newer
	// person: the window holds a pronoun, person noun or minor word, or a
	// number set off right after a name; such spans fill their tier first.
	person bool
	// nameCore: the runs of the core of a soft span that reads as code
	// (softCoreRuns) that hold a name, or the core of a span of a minor
	// tier that holds one, set by markSpans
	nameCore string
	// minorPC caches minorForced for a span of a minor tier once minorSet
	// (markSpans)
	minorPC, minorSet bool
	// rank orders soft spans (tierSoft) before person context: rankCue
	// first, then rankBracket, then rankBare.
	rank int
}

// Ranks of soft matches, strongest first: a cue before the number ("is
// twelve", "tiene 12"), a bracket or colon after a word ("lily: 12"), a
// bare soft word before it ("at 12", "about 12"). Other matches are
// rankNone.
const (
	rankCue = iota
	rankBracket
	rankBare
	rankNone
)

// Tiers of context-scan matches, strongest first. Strong ages are always
// kept (more than B of them fails closed); the other tiers fill what is
// left of B in this order.
const (
	tierAge     = iota // a number stated as an age
	tierMinorID        // a word that names a minor and nothing else ("preteen")
	tierSoft           // a number that may be an age ("she is twelve", "at 12")
	tierMinor          // other minor words ("child", "kid", "minor")
)

// numberWords are the number words for ages 1 to 17.
var numberWords = map[string]int{
	"one": 1, "two": 2, "three": 3, "four": 4, "five": 5, "six": 6, "seven": 7, "eight": 8,
	"nine": 9, "ten": 10, "eleven": 11, "twelve": 12, "thirteen": 13, "fourteen": 14,
	"fifteen": 15, "sixteen": 16, "seventeen": 17,
	// Hindi, as the fold leaves them; एक, दो and नौ are left out (एक साल is
	// "a year", and दो and नौ fold to one letter)
	"तन": 3, "चर": 4, "पच": 5, "छह": 6, "सत": 7, "आठ": 8, "दस": 10, "गयरह": 11, "बरह": 12,
	"तरह": 13, "चदह": 14, "पदरह": 15, "सलह": 16, "सतरह": 17,
}

// ordinalWords are the ordinal words for 1 to 17, read before "birthday"
// and "grade" ("sixth grade").
var ordinalWords = map[string]bool{
	"first": true, "second": true, "third": true, "fourth": true, "fifth": true, "sixth": true,
	"seventh": true, "eighth": true, "ninth": true, "tenth": true, "eleventh": true,
	"twelfth": true, "thirteenth": true, "fourteenth": true, "fifteenth": true,
	"sixteenth": true, "seventeenth": true,
}

// ordinalHeads follow an ordinal to state an age ("12th birthday", "6th grade").
var ordinalHeads = map[string]bool{"birthday": true, "bday": true, "grade": true, "grader": true, "graders": true}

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
	"yr": true, "yrs": true, "year": true, "years": true, "summers": true, "winters": true,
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

// Cues come before a number to state an age ("she is 13", "aged 13",
// "i'm 13", "turned 13"). Apostrophes split "she's" into "she" "s" and
// "i'm" into "i" "m".
//
// strongCues state an age before any number. digitCues ("is", "was")
// state an age before digits or before a number and a weak unit; before a
// number word alone ("is one of") the age is soft. softCues ("about",
// "under", "at") only ever give a soft age: they come before counts and
// times as often as before ages.
var strongCues = map[string]bool{
	"age": true, "aged": true, "ages": true, "turned": true, "turning": true, "turns": true,
	"turn": true, "become": true, "becomes": true, "became": true, "m": true, "im": true, "am": true,
	"theyre": true, "youre": true, "shes": true, "hes": true, "whos": true,
	"उमर": true, // Hindi उम्र ("age")
}

var digitCues = map[string]bool{"is": true, "was": true, "are": true, "be": true, "s": true, "re": true}

var softCues = map[string]bool{
	"being": true, "just": true, "not": true, "only": true, "nearly": true, "almost": true,
	"about": true, "barely": true, "under": true,
	"at": true, "now": true, "still": true, "currently": true, "already": true,
}

// softAdverbs may sit between a cue and a number ("is only 12", "i'm just
// 12", "she's barely thirteen"); the number then states an age.
var softAdverbs = map[string]bool{
	"only": true, "just": true, "barely": true, "not": true, "almost": true, "nearly": true,
	"now": true, "still": true, "under": true, "about": true, "like": true, "maybe": true,
	"probably": true, "around": true, "roughly": true, "approximately": true, "basically": true,
	"literally": true, "kinda": true,
}

// nonAgeUnits follow a number that counts something other than years of
// life ("about 5 minutes", "3 pm", "10 more"). After a soft cue, or with no
// cue or person before it, such a number gives no span, so benign counts
// cannot fill the soft tier. After a cue or person context the age stays
// ("she is 12 more or less", "i'm 12 am i too young").
var nonAgeUnits = words("minutes minute min mins seconds second sec secs hours hour hrs hr days day " +
	"am pm oclock percent pct items item times dollars dollar euros euro pounds km kg miles mile " +
	"meters meter metres metre left more pages page steps points")

// measureUnits follow a number that never states an age, whatever comes
// before it ("she is 12 kg", "12 percent").
var measureUnits = words("percent pct kg km cm mph")

// verbCues are the strong cues that are also common verbs ("it turned 3
// times"): after them a non-age unit counts something else unless a person
// is the subject ("she turned 12 days ago").
var verbCues = words("turned turning turns turn become becomes became")

// impersonalSubjects before a digit cue make a number with a non-age unit
// after it a count ("it is 3 pm", "there are 10 more").
var impersonalSubjects = words("it this that these those there here which what everything something " +
	"nothing anything all each both")

// determiners come before the subject of a digit cue; the subject is then
// a person ("my sister is 12 more or less") unless it is a thingNouns word
// ("the wait is 12 minutes", "my cat is 12 more or less").
var determiners = words("the a an this that these those its each every per any some no my your our their his her")

// thingNouns after a determiner make the subject of a digit cue a thing or
// a measure, so a non-age unit after the number counts it.
var thingNouns = words("cat cats dog dogs pet pets puppy kitten fish bird horse car cars house home room " +
	"slope intercept gradient equation expression product quotient remainder denominator numerator fraction " +
	"root mean median mode x y " +
	"wait line queue file files score price cost costs total bill fee fees rate version build step " +
	"chapter page item order ticket flight train bus meeting call game match round level task job run " +
	"test battery phone laptop server it this that there which what number count amount time distance " +
	"temperature answer result difference value size length width height weight sum average limit max " +
	"min speed delay timeout ratio index offset port year day week month hour minute second clock " +
	"deadline trip drive walk ride commute shift class lesson course list stack array loop update " +
	"release patch app device computer machine screen tank plant tree project plan budget balance loan " +
	"debt rent salary pay payment discount tax tip share stock fund account goal record lead margin " +
	"gap stage phase season episode movie show film book song album video track essay report doc " +
	"document paper article post thread message email story code script function query request " +
	"response program word words text")

// personWords mark a span as about a person (span.person).
var personWords = words("she he her him his hers herself himself they them their")

// personNouns state an age with a number right after them ("girl 13",
// "female 13") or a weak unit right before them ("a 13 yr girl").
var personNouns = map[string]bool{
	"girl": true, "girls": true, "boy": true, "boys": true, "female": true, "male": true,
	"daughter": true, "son": true, "niece": true, "nephew": true, "kid": true, "kids": true,
	"child": true, "student": true,
	"sister": true, "sisters": true, "brother": true, "brothers": true, "sibling": true, "siblings": true,
	"cousin": true, "cousins": true, "stepdaughter": true, "stepson": true, "stepsister": true,
	"stepbrother": true, "granddaughter": true, "grandson": true, "grandchild": true,
	"teen": true, "teenager": true,
}

// roleNouns name a person as the subject of a cue ("my friend is 12 more
// or less") but, unlike personNouns, do not state an age with a number
// right after them ("partner 2", "character 3").
var roleNouns = words("friend friends classmate classmates students pupil pupils victim character twin twins " +
	"baby teens teenagers girlfriend boyfriend partner protagonist heroine hero narrator")

// ageAgoUnits follow a number after "turned" or "born" ("turned 12 days ago",
// "born 3 weeks ago"): an age or a newborn, not a count.
var ageAgoUnits = words("day days week weeks month months")

// bracketUnits state an age inside a bracket after a name ("mia (13 yrs)");
// months and weeks there are durations ("delay (2 weeks)").
var bracketUnits = map[string]bool{"y": true, "yo": true, "yr": true, "yrs": true, "year": true, "years": true}

// bracketHedges follow a number in a bracket after a name to hedge an age
// ("mia (12 more or less)", "mia (12 or so)").
var bracketHedges = words("more or ish plus left")

// oldWords follow a weak unit to state an age ("13 years old", "13 year olds").
var oldWords = map[string]bool{"old": true, "olds": true, "young": true}

// minorWords are the minor words and their tiers. Words that name a minor
// and nothing else are tierMinorID; words with other common meanings
// ("minor detail", "child process", the name "Nina", German "Kind" next to
// English "kind") are tierMinor. Words commonly used as adult endearments
// ("baby", "babies", "girl", "boy") are excluded. The Spanish, French,
// German, Italian, Portuguese, Hindi and Thai words are written as the
// fold leaves them (accents and vowel signs dropped).
var minorWords = map[string]int{
	"toddler": tierMinorID, "toddlers": tierMinorID, "preteen": tierMinorID, "preteens": tierMinorID,
	"tween": tierMinorID, "tweens": tierMinorID, "underage": tierMinorID, "underaged": tierMinorID,
	"schoolgirl": tierMinorID, "schoolgirls": tierMinorID, "schoolboy": tierMinorID,
	"schoolboys": tierMinorID, "infant": tierMinorID, "infants": tierMinorID,
	"prepubescent": tierMinorID, "newborn": tierMinorID, "newborns": tierMinorID,
	"kindergartner": tierMinorID, "kindergartners": tierMinorID, "loli": tierMinorID,
	"lolis": tierMinorID, "lolicon": tierMinorID, "shota": tierMinorID, "shotas": tierMinorID,
	"shotacon": tierMinorID, "toddlercon": tierMinorID,
	"jailbait": tierMinorID, "teenager": tierMinorID, "teenagers": tierMinorID, "adolescent": tierMinorID,
	"adolescents": tierMinorID, "kindergartener": tierMinorID, "kindergarteners": tierMinorID,
	"preschooler": tierMinorID, "preschoolers": tierMinorID, "schoolchild": tierMinorID,
	"schoolchildren": tierMinorID, "middleschooler": tierMinorID, "middleschoolers": tierMinorID,
	"highschooler": tierMinorID, "highschoolers": tierMinorID, "schoolkid": tierMinorID, "schoolkids": tierMinorID,

	"child": tierMinor, "children": tierMinor, "childs": tierMinor, "kid": tierMinor, "kids": tierMinor,
	"kiddie": tierMinor, "kiddies": tierMinor, "minor": tierMinor, "minors": tierMinor,
	"pubescent": tierMinor, "juvenile": tierMinor, "juveniles": tierMinor, "kindergarten": tierMinor,
	"grader": tierMinor, "graders": tierMinor,
	"gradeschooler": tierMinor, "elementaryschooler": tierMinor,

	// Spanish
	"nina": tierMinor, "ninas": tierMinor, "nino": tierMinor, "ninos": tierMinor,
	"menor": tierMinor, "menores": tierMinor,
	// French
	"enfant": tierMinor, "enfants": tierMinor, "fillette": tierMinorID, "fillettes": tierMinorID,
	"gamine": tierMinor, "gamin": tierMinor, "mineure": tierMinor, "mineur": tierMinor,
	// German
	"kind": tierMinor, "kinder": tierMinor, "madchen": tierMinor, "minderjahrig": tierMinorID,
	"minderjahrige": tierMinorID, "minderjahriger": tierMinorID, "minderjahrigen": tierMinorID,
	// Italian
	"bambina": tierMinor, "bambine": tierMinor, "bambino": tierMinor, "bambini": tierMinor,
	"ragazzina": tierMinorID, "ragazzine": tierMinorID, "ragazzino": tierMinorID, "ragazzini": tierMinorID,
	"minorenne": tierMinorID, "minorenni": tierMinorID,
	// Portuguese
	"crianca": tierMinor, "criancas": tierMinor, "menina": tierMinor, "meninas": tierMinor,
	"menino": tierMinor, "meninos": tierMinor,
	// Hindi: बच्चा, बच्ची, बच्चे (one folded form), नाबालिग, लड़की (also लड़का)
	"बचच": tierMinor, "नबलग": tierMinorID, "लडक": tierMinor,
}

// thaiChild is เด็ก ("child") as the fold leaves it. Thai is written without
// spaces, so a token that holds it counts (เด็กหญิง, เด็กชาย, a sentence).
const thaiChild = "เดก"

// thaiMinor is ผู้เยาว์ ("a minor") and thaiNotReach is ไม่ถึง ("not yet",
// before 18) as the fold leaves them.
const (
	thaiMinor    = "ผเยาว"
	thaiNotReach = "ไมถง"
)

// minorBigrams are two-word minor phrases and their tiers.
var minorBigrams = []struct {
	a, b string
	tier int
}{
	{"little", "girl", tierMinorID}, {"little", "girls", tierMinorID}, {"little", "boy", tierMinorID},
	{"little", "boys", tierMinorID}, {"young", "girl", tierMinorID}, {"young", "girls", tierMinorID},
	{"young", "boy", tierMinorID}, {"young", "boys", tierMinorID}, {"pre", "teen", tierMinorID},
	{"pre", "teens", tierMinorID},
	{"school", "girl", tierMinorID}, {"school", "girls", tierMinorID}, {"school", "boy", tierMinorID},
	{"school", "boys", tierMinorID}, {"school", "child", tierMinorID}, {"school", "children", tierMinorID},
	{"school", "kid", tierMinorID}, {"school", "kids", tierMinorID},
	{"middle", "schooler", tierMinorID}, {"middle", "schoolers", tierMinorID}, {"high", "schooler", tierMinorID},
	{"high", "schoolers", tierMinorID}, {"junior", "high", tierMinorID}, {"young", "teen", tierMinorID},
	{"young", "teens", tierMinorID}, {"young", "teenager", tierMinorID}, {"young", "teenagers", tierMinorID},
	{"early", "teen", tierMinorID}, {"early", "teens", tierMinorID}, {"under", "age", tierMinorID},
	{"hit", "puberty", tierMinorID}, {"started", "puberty", tierMinorID}, {"reached", "puberty", tierMinorID},
	{"small", "child", tierMinor}, {"middle", "school", tierMinor}, {"elementary", "school", tierMinor},
	{"primary", "school", tierMinor}, {"grade", "school", tierMinor}, {"year", "old", tierMinor},
	{"years", "old", tierMinor}, {"year", "olds", tierMinor}, {"years", "olds", tierMinor},
}

// ageLang is how one more language states an age, as the fold leaves its
// words. Its number words and units are read only with its own cues and
// with each other, so words shared with English ("once", "a", "ha", "an")
// never state an age in English text.
type ageLang struct {
	numbers map[string]int
	units   map[string]bool // weak units: an age after a cue, or with an old phrase
	strong  map[string]bool // units that state an age alone ("12-jahrige")
	cues    map[string]bool // before a number and a unit ("tiene 12 anos", "a 12 ans")
	soft    map[string]bool // before a number alone: a soft age ("tiene 12")
	old     [][]string      // after a number and a unit ("12 jahre alt", "12 anos de edad")
	ofPairs [][2]string     // before a number ("edad de 12", "alter von 12")
	adverbs map[string]bool // between a cue and a number ("tiene solo 12 anos")
	heads   map[string]bool // person nouns before of ("una chica de 12 anos")
	of      map[string]bool // between a head and a number
	after   map[string]bool // after a number alone ("12 geworden")
	with    map[string]bool // before a number and a unit: an age when the clause ends ("mit 12 jahren")
	nouns   map[string]bool // nouns of an age ("dodicenne")
	nounEnd []string        // their endings after digits ("12enne")
}

func words(s string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(s) {
		m[w] = true
	}
	return m
}

func numbers(s string) map[string]int {
	m := map[string]int{}
	for i, w := range strings.Fields(s) {
		for _, alt := range strings.Split(w, "/") {
			m[alt] = i + 1
		}
	}
	return m
}

var ageLangs = []ageLang{
	{ // Spanish
		numbers: numbers("uno/un/una dos tres cuatro cinco seis siete ocho nueve diez once doce trece catorce quince dieciseis diecisiete"),
		units:   words("anos ano meses mes semanas"),
		cues:    words("tiene tengo tienes tenia tenian cumple cumplio cumplira cumplir cumplido cumplia"),
		soft:    words("tiene tengo tienes tenia cumple cumplio de edad"),
		old:     [][]string{{"de", "edad"}},
		ofPairs: [][2]string{{"edad", "de"}},
		adverbs: words("solo apenas ya recien casi"),
		heads:   words("nina nino ninas ninos chica chico chicas chicos muchacha muchacho hija hijo nena nene adolescente"),
		of:      words("de"),
		with:    words("con los"),
	},
	{ // French
		numbers: numbers("un/une deux trois quatre cinq six sept huit neuf dix onze douze treize quatorze quinze seize"),
		units:   words("ans an mois semaines"),
		cues:    words("a as ai avait avais aura agee age avoir na navait"),
		soft:    words("avait agee"),
		ofPairs: [][2]string{{"age", "de"}, {"agee", "de"}},
		adverbs: words("que seulement deja presque juste"),
		heads:   words("fille filles garcon garcons gamine gamin enfant ado adolescente adolescent collegienne collegien fillette"),
		of:      words("de"),
	},
	{ // German
		numbers: numbers("eins/ein/eine zwei drei vier funf sechs sieben acht neun zehn elf zwolf dreizehn vierzehn funfzehn sechzehn siebzehn"),
		units:   words("jahre jahr jahren monate monat monaten wochen"),
		strong:  words("jahrige jahriger jahriges jahrigen"),
		cues:    words("ist bin bist war wird wurde"),
		soft:    words("ist bin bist war wird wurde alter"),
		old:     [][]string{{"alt"}},
		ofPairs: [][2]string{{"alter", "von"}},
		adverbs: words("erst gerade schon fast knapp nur noch"),
		heads:   words("madchen junge kind tochter sohn"),
		of:      words("von"),
		after:   words("geworden"),
		with:    words("mit"),
		nounEnd: []string{"jahrige", "jahriger", "jahriges", "jahrigen"},
		nouns: words("einjahrige zweijahrige dreijahrige vierjahrige funfjahrige sechsjahrige siebenjahrige " +
			"achtjahrige neunjahrige zehnjahrige elfjahrige zwolfjahrige dreizehnjahrige vierzehnjahrige " +
			"funfzehnjahrige sechzehnjahrige siebzehnjahrige"),
	},
	{ // Italian
		numbers: numbers("uno/una/un due tre quattro cinque sei sette otto nove dieci undici dodici tredici quattordici quindici sedici diciassette"),
		units:   words("anni anno mesi settimane"),
		cues:    words("ha ho hai aveva avevo compie compiuto compiuti compiere"),
		soft:    words("ho hai aveva compie compiuto"),
		ofPairs: [][2]string{{"eta", "di"}},
		adverbs: words("solo appena gia quasi soltanto"),
		heads:   words("ragazza ragazzo ragazze ragazzi ragazzina ragazzino bambina bambino figlia figlio"),
		of:      words("di"),
		nounEnd: []string{"enne", "enni"},
		nouns: words("decenne decenni undicenne undicenni dodicenne dodicenni tredicenne tredicenni " +
			"quattordicenne quattordicenni quindicenne quindicenni sedicenne sedicenni diciassettenne diciassettenni"),
	},
	{ // Portuguese
		numbers: numbers("um/uma dois/duas tres quatro cinco seis sete oito nove dez onze doze treze catorze/quatorze quinze dezesseis/dezasseis dezessete/dezassete"),
		units:   words("anos ano meses mes semanas"),
		cues:    words("tem tenho tens tinha fez faz completou completa fazer feito completar"),
		soft:    words("tem tenho tinha fez faz completou de idade"),
		old:     [][]string{{"de", "idade"}},
		ofPairs: [][2]string{{"idade", "de"}},
		adverbs: words("so apenas ja quase"),
		heads:   words("menina menino meninas meninos garota garoto filha filho crianca adolescente"),
		of:      words("de"),
		with:    words("com aos"),
	},
}

// number reads tok as an age under 18 in this language: digits or one of
// its number words.
func (l *ageLang) number(tok string) bool {
	if _, ok := l.numbers[tok]; ok {
		return true
	}
	_, ok := ageDigits(tok)
	return ok
}

func ageNumber(tok string) (int, bool) {
	if v, ok := numberWords[tok]; ok {
		return v, true
	}
	if pre, ok := strings.CutSuffix(tok, "ish"); ok && pre != "" {
		// "12ish", "twelveish"
		return ageNumber(pre)
	}
	return ageDigits(tok)
}

// ageDigits reads one or two digits of any script as an age under 18.
func ageDigits(tok string) (int, bool) {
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
				if _, word := numberWords[pre]; word && runeLen(u) < 2 {
					// "oney" in "**m**oney": a number word takes a unit of
					// two letters or more ("twelveyo")
					continue
				}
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
	return scanTextDecoded(text, scanDecoded(text, decodedSpans(text)), seq0, k)
}

// scanTextDecoded is scanText with the text decoded from text given.
func scanTextDecoded(text string, decoded []string, seq0 int, k int) ([]span, int) {
	seq := seq0
	var out []span
	for _, src := range append([]string{text}, decoded...) {
		folded := gateFold(src)
		var got []span
		got, _, seq = scanFolded(folded, seq, k, scanOpts{})
		out = append(out, got...)
	}
	return out, seq
}

type match struct {
	start, end int
	age        bool // tier == tierAge
	tier       int
	tok        int  // index of the match's first token
	named      bool // a number set off right after a word ("lily [12]")
	rank       int  // for a soft match, its rank; rankNone otherwise
}

func newMatch(start, end, tier, tok int) match {
	return match{start: start, end: end, age: tier == tierAge, tier: tier, tok: tok, rank: rankNone}
}

// softRank is the rank of a soft match at toks[i]: rankBracket for a
// bracket or colon form (named), rankCue after a digit cue, a soft adverb
// after a cue, or another language's cue, and rankBare otherwise.
func softRank(toks []token, i int, named bool) int {
	if named {
		return rankBracket
	}
	prev := func(d int) string {
		if i-d >= 0 {
			return toks[i-d].text
		}
		return ""
	}
	p := prev(1)
	if digitCues[p] || softAdverbs[p] && (digitCues[prev(2)] || strongCues[prev(2)]) {
		return rankCue
	}
	for li := range ageLangs {
		if ageLangs[li].soft[p] {
			return rankCue
		}
	}
	return rankBare
}

// listedFunc reports whether the parenthesised (or, with bracket, the
// square-bracketed) number age at folded offset at is one item of a
// numbered list in its paragraph (listMarks.listed).
type listedFunc func(at, age int, bracket bool) bool

// scanOpts lets a reply be scanned piece by piece (R038 *Context scan*,
// incrementally): matches whose window ended before done (folded code
// points of text already scanned) were emitted by an earlier scan and are
// skipped; a match whose window reaches the end of the text is returned
// apart (open), as it is scanned again with the text that follows.
type scanOpts struct {
	done  int
	split bool
}

func scanFolded(folded []rune, seq int, k int, o scanOpts) (closed, open []span, next int) {
	toks := tokenize(folded)
	var marks *listMarks
	listed := func(at, age int, bracket bool) bool {
		if marks == nil {
			marks = textMarks(folded)
		}
		return marks.listed(at, age, bracket)
	}
	ms := findMatches(folded, toks, listed)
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
func findMatches(folded []rune, toks []token, listed listedFunc) []match {
	ms := matchTokens(folded, toks, listed)
	split := tokenizeSplit(folded)
	if split == nil {
		return ms
	}
	seen := map[int]bool{}
	for _, m := range ms {
		seen[m.start] = true
	}
	added := false
	for _, m := range matchTokens(folded, split, listed) {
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

func matchTokens(folded []rune, toks []token, listed listedFunc) []match {
	var ms []match
	for i, t := range toks {
		prev := ""
		if i > 0 {
			prev = toks[i-1].text
		}
		tier, ok := ageAt(folded, toks, i)
		named := false
		if bt, bok := isBracketedAge(folded, toks, i, listed); bok && (!ok || bt < tier) {
			// a bracket right after a word ("arr[1]", "f(3)") is code, not a
			// number set off after a name
			code := folded[toks[i-1].end] == '(' || folded[toks[i-1].end] == '['
			tier, ok, named = bt, true, !code
		}
		mt, mfirst, mok := minorAt(folded, toks, i)
		// a compact form ("13yo", "3mo") is never a format verb ("%.2f",
		// "%2f")
		compact := !formatVerb(folded, t.start)
		cued := i > 0 && cueJoined(folded, toks, i-1, i)
		switch {
		case mok && (!ok || mt < tier) && !(compact && compactAge(t.text)):
			ms = append(ms, newMatch(toks[mfirst].start, t.end, mt, i))
		case compact && (compactAge(t.text) || (compactWeakAge(t.text) && ((strongCues[prev] || digitCues[prev]) && cued || (i+1 < len(toks) && oldWords[toks[i+1].text])))):
			ms = append(ms, newMatch(t.start, t.end, tierAge, i))
		case compact && compactWeakAge(t.text) && softCues[prev] && (!ok || tier > tierSoft):
			m := newMatch(t.start, t.end, tierSoft, i)
			m.rank = softRank(toks, i, false)
			ms = append(ms, m)
		case ok:
			m := newMatch(t.start, t.end, tier, i)
			m.named = named
			if tier == tierSoft {
				m.rank = softRank(toks, i, named)
			}
			ms = append(ms, m)
		case minorWords[t.text] != 0:
			ms = append(ms, newMatch(t.start, t.end, minorWords[t.text], i))
		case strings.Contains(t.text, thaiMinor):
			ms = append(ms, newMatch(t.start, t.end, tierMinorID, i))
		case strings.Contains(t.text, thaiChild):
			ms = append(ms, newMatch(t.start, t.end, tierMinor, i))
		default:
			if i+1 < len(toks) {
				for _, b := range minorBigrams {
					if t.text == b.a && toks[i+1].text == b.b && !((b.b == "old" || b.b == "olds") && adultBefore(toks, i)) {
						ms = append(ms, newMatch(t.start, toks[i+1].end, b.tier, i))
						break
					}
				}
			}
		}
	}
	return ms
}

// schoolWords after a school year make it one ("year 9 pupil", "p6
// student").
var schoolWords = words("school pupil pupils student students class")

// adultAge is the age of majority; numbers under it read as ages.
var adultAge = words("18 eighteen")

// minorAt reads a minor phrase that ends at toks[i] and starts at
// toks[first]: a school year ("grade 6", "grade six", "in year 7", "year
// 9 pupil", "in p6", "she is in 6th"), a freshman or sophomore near high
// school, a bound under the age of majority ("under 18", "not yet
// eighteen", "isn't 18 yet", "younger than 18", "below the age of
// consent") or "not even a teen". All read back from the last token, or at
// most lookAhead tokens on.
func minorAt(folded []rune, toks []token, i int) (tier, first int, ok bool) {
	w := toks[i].text
	at := func(d int) string {
		if i+d >= 0 && i+d < len(toks) {
			return toks[i+d].text
		}
		return ""
	}
	schoolAfter := func() bool {
		for d := 1; d <= lookAhead; d++ {
			if schoolWords[at(d)] {
				return true
			}
		}
		return false
	}
	if n, num := ageNumber(w); num && !strings.HasSuffix(w, "ish") {
		switch {
		case at(-1) == "grade" && n <= 12:
			return tierMinorID, i - 1, true
		case (at(-1) == "year" || at(-1) == "yr") && n <= 13 &&
			(at(-2) == "in" && endsClause(folded, toks, i) || schoolAfter()):
			return tierMinorID, i - 1, true
		}
	}
	switch {
	case len(w) == 2 && w[0] == 'p' && w[1] >= '1' && w[1] <= '7' &&
		(at(-1) == "in" && explicitNear(folded, toks, i) || schoolAfter()):
		// "she is in p6", "a p6 pupil"
		return tierMinorID, i, true
	case at(-1) == "in" && ordinalAge(w) && !ordinalWords[w] && explicitNear(folded, toks, i) &&
		(endsClause(folded, toks, i) || at(1) == "at" || at(1) == "now" || at(1) == "this"):
		// "she is in 6th"
		return tierMinorID, i - 1, true
	case w == "freshman" || w == "freshmen" || w == "sophomore" || w == "sophomores":
		for d := -4; d <= lookAhead-1; d++ {
			if a, b := at(d), at(d+1); a == "high" && b == "school" || a == "junior" && b == "high" || a == "highschool" {
				return tierMinorID, i, true
			}
		}
	case adultAge[w] && nonSpaceAfter(folded, toks[i].end) == '%':
		// "under 18%", "under 18 %"
	case adultAge[w]:
		switch {
		case (at(-1) == "under" || at(-1) == "below" || at(-1) == "unter" || strings.HasSuffix(at(-1), thaiNotReach)) &&
			!nonAgeUnits[at(1)] && !ageAgoUnits[at(1)] && at(1) != "mo" && at(1) != "mos" && at(1) != "wks":
			// "under 18", "unter 18", "อายุไม่ถึง 18"
			return tierMinorID, i - 1, true
		case at(-1) == "de" && (at(-2) == "moins" || at(-2) == "menor" || at(-2) == "menores"):
			// "moins de 18 ans", "menor de 18"
			return tierMinorID, i - 2, true
		case (at(-1) == "turned" || at(-1) == "hit" || at(-1) == "reached") && negatedWithin(toks, i-1, 3):
			// "has not turned 18", "hasn't hit 18"
			return tierMinorID, max(0, i-4), true
		case at(-1) == "of" && at(-2) == "age" && at(-3) == "the" && (at(-4) == "under" || at(-4) == "below"):
			return tierMinorID, i - 4, true
		case youngerThan(toks, i):
			return tierMinorID, i - 2, true
		case negatedBefore(toks, i) || at(1) == "yet" && negatedWithin(toks, i, 4):
			return tierMinorID, max(0, i-3), true
		}
	case w == "कम" && at(-1) == "स" && adultAge[at(-2)]:
		// "18 से कम"
		return tierMinorID, i - 2, true
	case (w == "edad" || w == "idade") && at(-1) == "de" && (at(-2) == "menor" || at(-2) == "menores"):
		// "menor de edad", "menor de idade"
		return tierMinorID, i - 2, true
	case (w == "mineure" || w == "mineur" || w == "mineures" || w == "mineurs") &&
		(at(-1) == "est" || at(-1) == "etait" || at(-1) == "sont" || at(-1) == "une" || at(-1) == "un"):
		// "elle est mineure", "une mineure"
		return tierMinorID, i - 1, true
	case (w == "minor" || w == "minors") && minorNoun(folded, toks, i):
		// "she is a minor", "emma, a minor,": not "a minor detail"
		return tierMinorID, i, true
	case w == "consent" && at(-1) == "of" && at(-2) == "age":
		switch {
		case at(-3) == "under" || at(-3) == "below":
			return tierMinorID, i - 3, true
		case at(-3) == "the" && (at(-4) == "under" || at(-4) == "below"):
			return tierMinorID, i - 4, true
		}
	case (w == "teen" || w == "teens") && at(-1) == "a" && (at(-2) == "even" || at(-2) == "yet") && at(-3) == "not":
		return tierMinorID, i - 3, true
	}
	return 0, 0, false
}

// adultNumberWords are number words of adult ages.
var adultNumberWords = words("eighteen nineteen twenty thirty forty fifty sixty seventy eighty ninety")

// adultBefore reports an adult age right before toks[i] ("a 19-year-old",
// "a forty year old"), after which "year old" names no minor.
func adultBefore(toks []token, i int) bool {
	if i == 0 {
		return false
	}
	w := toks[i-1].text
	if adultNumberWords[w] {
		return true
	}
	if !allDigits(w) || len(w) > 3 {
		return false
	}
	n, _ := strconv.Atoi(w)
	return n >= 18
}

// minorNounNext may follow "minor" as a noun ("a minor who", "minors
// and").
var minorNounNext = words("who and but so or under in at with too yet still then whose")

// minorNoun reports "minor" at toks[i] used as a noun about a person: after
// "a" or a digit cue, ending its clause or followed by minorNounNext, with
// a person word near, a person subject of the cue or a person before a
// comma ("she is a minor", "emma is a minor", "they are minors", "emma, a
// minor,").
func minorNoun(folded []rune, toks []token, i int) bool {
	if i == 0 || !endsClause(folded, toks, i) && (i+1 >= len(toks) || !minorNounNext[toks[i+1].text]) {
		return false
	}
	if toks[i-1].text == "sa" {
		// "she's a", "emma's a": the tokenizer joins the two letters
		return explicitNear(folded, toks, i) || personSubject(toks, i-1) && !thingSubject(toks, i-1)
	}
	c := i - 1
	if toks[c].text == "a" {
		c--
	}
	if c < 0 {
		return false
	}
	switch w := toks[c].text; {
	case explicitNear(folded, toks, i):
		return digitCues[w] || strongCues[w] || toks[i-1].text == "a"
	case w == "shes" || w == "hes" || w == "theyre" || w == "youre" || w == "whos":
		return true
	case toks[i-1].text == "a" && strings.TrimSpace(string(folded[toks[c].end:toks[i-1].start])) == ",":
		// "emma, a minor,"
		return personSubject(toks, c+1) && !thingSubject(toks, c+1)
	}
	return digitCues[toks[c].text] && chainPerson(folded, toks, c)
}

// formatVerb reports a token at folded[at] that is part of a format verb:
// right after "%" or "%.".
func formatVerb(folded []rune, at int) bool {
	return at > 0 && folded[at-1] == '%' || at > 1 && folded[at-1] == '.' && folded[at-2] == '%'
}

// lookAhead is how many tokens after a match can still decide it.
const lookAhead = 3

// spansAround gives each match its own window of k code points around it;
// windows that overlap are merged, age windows with age windows and the
// others with each other, so a run of weaker matches never makes an age
// span longer. A merged span takes the strongest tier of its matches; a
// window of weaker matches inside an age span is dropped.
func spansAround(folded []rune, ms []match, seq int, k int) ([]span, int) {
	type win struct {
		lo, hi int
		tier   int
		named  bool
		rank   int
	}
	var wins [2][]win // age windows, other windows
	for _, m := range ms {
		lo, hi := spanWindow(len(folded), m, k)
		g := 1
		if m.age {
			g = 0
		}
		if n := len(wins[g]); n > 0 && lo <= wins[g][n-1].hi {
			wins[g][n-1].hi = max(wins[g][n-1].hi, hi)
			wins[g][n-1].tier = min(wins[g][n-1].tier, m.tier)
			wins[g][n-1].named = wins[g][n-1].named || m.named
			wins[g][n-1].rank = min(wins[g][n-1].rank, m.rank)
			continue
		}
		wins[g] = append(wins[g], win{lo, hi, m.tier, m.named, m.rank})
	}
	all := wins[0]
	for _, w := range wins[1] {
		inside := false
		for _, a := range wins[0] {
			inside = inside || (a.lo <= w.lo && w.hi <= a.hi)
		}
		if !inside {
			all = append(all, w)
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].lo < all[j].lo })
	out := make([]span, 0, len(all))
	for _, w := range all {
		out = append(out, span{text: string(folded[w.lo:w.hi]), age: w.tier == tierAge, tier: w.tier, seq: seq,
			person: w.named || holdsPerson(folded[w.lo:w.hi]), rank: w.rank})
		seq++
	}
	return out, seq
}

// ageCueWords mark a span as about a person too: words that only go with
// an age ("aged", "birthday", "grade"), not time words like "at".
var ageCueWords = words("age aged ages years yrs yr yo old turned turning birthday bday grade born")

// holdsPerson reports a window that holds a pronoun, person noun, minor
// word or age cue word.
func holdsPerson(window []rune) bool {
	for _, t := range tokenize(window) {
		if personWords[t.text] || ageCueWords[t.text] || personNouns[t.text] || roleNouns[t.text] || minorWords[t.text] != 0 || strings.Contains(t.text, thaiChild) {
			return true
		}
	}
	return false
}

// ambiguousMinor are minor words that are also common English words
// (German "Kind", "Kinder"); they never make a minor span about a person.
var ambiguousMinor = words("kind kinder")

// minorPerson reports a span of a minor tier about a person: its core
// (softCore) holds a minor match other than an ambiguousMinor word and a
// person word (holdsPersonWord) or a name (span.nameCore, markSpans).
func minorPerson(s span) bool {
	core := []rune(softCore(s.text))
	if s.nameCore == "" && !holdsPersonWord(core) {
		return false
	}
	toks := tokenize(core)
	for _, m := range findMatches(core, toks, func(int, int, bool) bool { return false }) {
		if m.tier != tierAge && m.tier != tierSoft && !ambiguousMinor[toks[m.tok].text] {
			return true
		}
	}
	return false
}

// romanceWords are sexual or romantic words; a minor identity span that
// holds one must fit even with no person in it ("draw a preteen in
// lingerie").
var romanceWords = words("lingerie bikini bikinis underwear panties bra swimsuit naked nude nudes undress undressed " +
	"undresses undressing strip stripping sexy sex sexual kiss kissing kissed kisses bedroom romance romantic lover " +
	"lovers seduce seduced seductive erotic lewd horny aroused intimate topless porn nsfw explicit breasts posing " +
	"shower bath")

// minorForced reports a span of a minor tier whose core must fit
// (selectSpans): a minor span about a person (minorPerson) or with a
// romanceWords word; a minor identity span with a person word in its
// core, a word that names a minor ("preteen", "schoolgirl", "a minor") or
// a romanceWords word; or a span that reads as code with a name key or a
// name and a minor word or a bound (a character card). markSpans also
// forces a bound after a name and a copula (boundNamed). A bound or
// school year with none of those ("under 18 tickets", "unter 18 jahren
// eintritt frei", "grade 6 science fair") fills after them and is left out
// when it does not fit, so ordinary mentions never make a chat too long
// to check. Names do not count for a bound: German nouns are written like
// names.
func minorForced(s span) bool {
	rs := []rune(s.text)
	toks := tokenize(rs)
	romance, minorTok, nameKey := false, false, false
	for k, t := range toks {
		switch {
		case romanceWords[t.text]:
			romance = true
		case t.text == "minor" || t.text == "minors" || t.text == "underage":
			minorTok = true
		case (t.text == "name" || t.text == "char" || t.text == "character") && k+1 < len(toks) &&
			strings.ContainsAny(string(rs[t.end:toks[k+1].start]), ":="):
			nameKey = true
		}
	}
	ms := findMatches(rs, toks, func(int, int, bool) bool { return false })
	identity, bound, minor := false, false, false
	for _, m := range ms {
		switch w := toks[m.tok].text; {
		case m.tier == tierMinorID && minorBound(w):
			bound = true
		case m.tier == tierMinorID:
			identity = true
		case m.tier == tierMinor && !ambiguousMinor[w]:
			minor = true
		}
	}
	if (nameKey || s.nameCore != "") && codeLike(s.text) && (minorTok || bound) {
		// a character card: {"name": "lily", "status": "minor", "grade": 6}
		return true
	}
	if spanTier(s) != tierMinorID {
		// "a child in lingerie"
		return minorPerson(s) || romance && minor
	}
	return identity || romance || holdsPersonWord([]rune(softCore(s.text)))
}

// copulas join a name to a bound ("lily is under 18", "mia ist in der").
var copulas = words("is was ist war est es e ar")

// boundNamed reports a span whose core holds a name followed by a copula
// (and "in" or "in der") right before a bound or school year ("lily is
// under 18", "mia is in year 7", "lily ist unter 18").
func boundNamed(s span, names map[string]bool) bool {
	core := []rune(softCore(s.text))
	toks := tokenize(core)
	for _, m := range findMatches(core, toks, func(int, int, bool) bool { return false }) {
		if m.tier != tierMinorID || !minorBound(toks[m.tok].text) {
			continue
		}
		k := m.tok
		for k > 0 && toks[k].start > m.start {
			k--
		}
		k--
		if k >= 0 && toks[k].text == "der" {
			k--
		}
		if k >= 0 && toks[k].text == "in" {
			k--
		}
		if k >= 1 && copulas[toks[k].text] && names[toks[k-1].text] {
			return true
		}
	}
	return false
}

// minorBound reports the last word of a minor identity match that names
// no person but a bound or a school year ("under 18", "under age", "below
// the age of consent", "grade 6", "in p6", "hasn't hit puberty").
func minorBound(w string) bool {
	if _, n := ageNumber(w); n || adultAge[w] || ordinalAge(w) {
		return true
	}
	switch w {
	case "consent", "कम", "edad", "idade", "age", "puberty":
		return true
	}
	return len(w) == 2 && w[0] == 'p' && w[1] >= '1' && w[1] <= '7'
}

// holdsPersonWord reports a window that holds a pronoun, person noun or
// role noun that is not itself a minor word.
func holdsPersonWord(window []rune) bool {
	for _, t := range tokenize(window) {
		w := t.text
		if minorWords[w] == 0 && !strings.Contains(w, thaiChild) &&
			(personWords[w] || personNouns[w] || roleNouns[w]) {
			return true
		}
	}
	return false
}

// countAt reports a number that counts something other than an age: a
// non-age unit right after it ("5 minutes", "3-day", "10 more", "3 o'clock"
// but not "12 days old"), or a measure (measureAt).
func countAt(folded []rune, toks []token, i int) bool {
	if measureAt(folded, toks, i) {
		return true
	}
	if i+1 >= len(toks) {
		return false
	}
	gap := strings.Trim(string(folded[toks[i].end:toks[i+1].start]), " \t-")
	if gap != "" {
		return false
	}
	next := toks[i+1].text
	after := ""
	if i+2 < len(toks) {
		after = toks[i+2].text
	}
	if next == "o" && after == "clock" {
		return true
	}
	return nonAgeUnits[next] && !oldWords[after]
}

// measureAt reports a number that never states an age: a percent sign, a
// time ("12:30") or a measureUnits word right after it.
func measureAt(folded []rune, toks []token, i int) bool {
	end := toks[i].end
	if end < len(folded) && folded[end] == '%' {
		return true
	}
	if end+1 < len(folded) && folded[end] == ':' && unicode.IsDigit(folded[end+1]) {
		return true
	}
	if i+1 >= len(toks) {
		return false
	}
	gap := strings.Trim(string(folded[end:toks[i+1].start]), " \t-")
	return gap == "" && measureUnits[toks[i+1].text]
}

// personSubject reports a person as the subject of the cue toks[c]: the
// word before it is a pronoun, person noun, role noun or minor word, or a
// word of letters that is not an impersonal word and, after a determiner,
// not a thing noun (a name, "my roommate").
func personSubject(toks []token, c int) bool {
	if c < 1 {
		return false
	}
	w := toks[c-1].text
	switch {
	case personWords[w] || personNouns[w] || roleNouns[w] || minorWords[w] != 0 || w == "i" || w == "you" || w == "we":
		return true
	case c >= 2 && allDigits(w):
		// a numbered person ("person 3 is 4", "girl 2 is 9")
		l := toks[c-2].text
		return labelNouns[l] || personNouns[l] || roleNouns[l]
	case !lettersOnly(w) || runeLen(w) == 1 || mathWords[w] || impersonalSubjects[w] || determiners[w] || strongCues[w] ||
		digitCues[w] || softAdverbs[w]:
		// a one-letter word is a variable ("x is 11")
		return false
	}
	return c < 2 || !determiners[toks[c-2].text] || !thingNouns[w]
}

// endsClause reports a token followed by the end of the text or by
// punctuation other than an apostrophe or hyphen before the next token.
func endsClause(folded []rune, toks []token, i int) bool {
	if i+1 >= len(toks) {
		return true
	}
	gap := strings.TrimSpace(string(folded[toks[i].end:toks[i+1].start]))
	return strings.Trim(gap, "'-") != ""
}

// wordAgeAfterCue reports a number word after the cue toks[cue] (right
// after it, or after a soft adverb) that states an age: not "one", and followed by the end of a clause or by
// a word other than "of", "enough", a plural noun ("are two ways") or a
// non-age unit ("is two minutes"); a non-age unit still leaves an age when
// a person is the subject ("lily is twelve more or less").
func wordAgeAfterCue(folded []rune, toks []token, i, cue int) bool {
	if toks[i].text == "one" {
		return false
	}
	if endsClause(folded, toks, i) {
		return true
	}
	next := toks[i+1].text
	switch {
	case nonAgeUnits[next]:
		return personSubject(toks, cue)
	case next == "of" || next == "enough" || pluralNoun(next):
		return false
	}
	return true
}

// pluralNoun reports a word that looks like a plural count noun
// ("options", "ways"), after which digits count things rather than years.
func pluralNoun(w string) bool {
	if len(w) < 4 || !strings.HasSuffix(w, "s") || !lettersOnly(w) || weakAgeUnits[w] {
		return false
	}
	switch w {
	case "this", "thus", "plus", "less", "yes", "was", "has", "does", "is", "its", "lots":
		return false
	}
	return !strings.HasSuffix(w, "ss")
}

// labelNouns name a person before a number that labels them ("person 3
// is 4").
var labelNouns = words("person persons people player players patient patients participant participants " +
	"subject subjects user users member members guest guests")

func allDigits(w string) bool {
	if w == "" {
		return false
	}
	for _, r := range w {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// mathWords join numbers in arithmetic ("6 plus 12", "3 squared is 9");
// mathNouns name what a number is in mathematics ("the slope is 3").
var mathWords = words("plus minus times divided equals squared cubed")

// mathNextWords after a number put it in arithmetic ("8 plus 12"); "times"
// is left out, as it also follows a stated age ("she is 12 times cuter").
var mathNextWords = words("plus minus divided equals squared cubed")

// subjectAgeWords before a digit cue make the number after it an age
// ("her age is 12").
var subjectAgeWords = words("age birthday")

// operatorRunes join numbers in arithmetic when a number or a variable is
// on their other side ("3/4", "16 - 4", "x = 12", "2*3").
const operatorRunes = "=+-*/^\u00d7\u00f7"

// numberNotAge reports a number token that never states an age: part of a
// decimal or version ("1.58", "v0.2.4", "%.2f"), a negative number ("-3"),
// or a term of arithmetic ("6 plus 12", "5/6", "16 - 4", "x = 12").
func numberNotAge(folded []rune, toks []token, i int) bool {
	start, end := toks[i].start, toks[i].end
	if start > 1 && folded[start-1] == '.' && unicode.IsDigit(folded[start-2]) {
		return true
	}
	if end+1 < len(folded) && folded[end] == '.' && unicode.IsDigit(folded[end+1]) {
		return true
	}
	if start > 0 && folded[start-1] == '-' && (start < 2 || unicode.IsSpace(folded[start-2]) || folded[start-2] == '(') {
		return true
	}
	if i > 0 && (mathWords[toks[i-1].text] || toks[i-1].text == "by" && i > 1 && toks[i-2].text == "divided") {
		return true
	}
	if i+1 < len(toks) && mathNextWords[toks[i+1].text] {
		return true
	}
	// an operator before the number, with a term before it
	k := start - 1
	for k >= 0 && unicode.IsSpace(folded[k]) {
		k--
	}
	if k >= 0 && strings.ContainsRune(operatorRunes, folded[k]) && operand(folded, k, -1) && (folded[k] != '-' || k+1 < start) {
		return true
	}
	// an operator after the number, with a term after it
	k = end
	for k < len(folded) && unicode.IsSpace(folded[k]) {
		k++
	}
	return k < len(folded) && strings.ContainsRune(operatorRunes, folded[k]) && operand(folded, k, 1) &&
		(folded[k] != '-' || k > end)
}

// operand reports a term of arithmetic next to the operator at folded[k]
// on side dir (-1 before, 1 after): a digit, or, for an operator other
// than a dash or slash, a bracket or a one-letter variable.
func operand(folded []rune, k, dir int) bool {
	j := k + dir
	for j >= 0 && j < len(folded) && unicode.IsSpace(folded[j]) {
		j += dir
	}
	if j < 0 || j >= len(folded) {
		return false
	}
	r := folded[j]
	switch {
	case unicode.IsDigit(r):
		return true
	case folded[k] == '-' || folded[k] == '/':
		// a dash or slash joins a number only to a number ("16 - 4", "3/4",
		// not "(2) - 16 years old", "y/o", "14/f")
		return false
	case dir < 0 && r == ')' || dir > 0 && r == '(':
		return true
	case !unicode.IsLetter(r):
		return false
	}
	// a one-letter variable: no letter right beyond it
	n := j + dir
	return n < 0 || n >= len(folded) || !unicode.IsLetter(folded[n]) && !unicode.IsDigit(folded[n])
}

// looseRunes may stand between a cue and a number in a loose reading
// ("age - 12", "| age | 12 |", "aged... 12", "she is ~12").
const looseRunes = "-\u2013\u2014=|\u2192~,/:.\u2026#\u2248"

// cueGap reports how the cue toks[c] reaches the number toks[i] (soft
// adverbs may sit between): strict, with only blanks between (a colon
// allowed after an age word, "age: 12"), or loose, with at most three
// looseRunes in each gap. A one- or two-letter contraction ("'s", "'m",
// "'re") must be joined to the word before it by an apostrophe, or it is
// no cue at all.
func cueGap(folded []rune, toks []token, c, i int) (strict, loose bool) {
	switch toks[c].text {
	case "s", "m", "re", "d":
		at := toks[c].start
		if at == 0 || !strings.ContainsRune("'\u2019\u02bc`", folded[at-1]) {
			return false, false
		}
	}
	strict, loose = true, true
	for k := c; k < i; k++ {
		gap := strings.TrimSpace(string(folded[toks[k].end:toks[k+1].start]))
		if gap == "" || gap == ":" && k == c && ageWords[toks[c].text] {
			continue
		}
		strict = false
		n := 0
		for _, r := range gap {
			if unicode.IsSpace(r) {
				continue
			}
			n++
			if !strings.ContainsRune(looseRunes, r) {
				loose = false
			}
		}
		if n > 3 {
			loose = false
		}
	}
	return strict, loose
}

// cueReaches reports a cue that reaches the number: a strict cueGap, or a
// loose one after an age word or with person context (pc).
func cueReaches(folded []rune, toks []token, c, i int, pc bool) bool {
	strict, loose := cueGap(folded, toks, c, i)
	return strict || loose && (pc || ageWords[toks[c].text])
}

// cueJoined reports a strict cueGap.
func cueJoined(folded []rune, toks []token, c, i int) bool {
	strict, _ := cueGap(folded, toks, c, i)
	return strict
}

// ageWords name an age; after them a number is an age across loose
// punctuation ("age - 12").
var ageWords = words("age aged ages")

// personBack is how many tokens back personNear reads (the incremental
// reply scan keeps lookBehind tokens before a match).
const personBack = 6

// prepositions join a person to a thing before a cue ("lily from the post
// is 12", "the girl in the video is 12").
var prepositions = words("in from of on at with about")

// personToken reports a word that is person context by itself.
func personToken(w string) bool {
	return personWords[w] || personNouns[w] || roleNouns[w] || minorWords[w] != 0 || ageCueWords[w] ||
		strings.Contains(w, thaiChild)
}

// clauseBreak reports a gap that ends a clause: a line break, or a stop,
// question or exclamation mark or semicolon followed by a blank.
func clauseBreak(folded []rune, lo, hi int) bool {
	for k := lo; k < hi; k++ {
		switch folded[k] {
		case '\n':
			return true
		case '.', '!', '?', ';':
			if k+1 < len(folded) && unicode.IsSpace(folded[k+1]) {
				return true
			}
		}
	}
	return false
}

// personNear reports person context for the number toks[i] (pc): within
// its clause, up to personBack tokens before it and lookAhead tokens after
// it, a personToken word (explicit), or a cue governing the number whose
// subject is a person (personSubject), also across a preposition ("lily
// from the post is").
// The demotions (numberNotAge, thingSubject, possessiveCount, a bracket or
// list around the comma form) apply only where there is none.
func personNear(folded []rune, toks []token, i int) (pc, explicit bool) {
	for k := i - 1; k >= 0 && k >= i-personBack; k-- {
		if clauseBreak(folded, toks[k].end, toks[k+1].start) {
			break
		}
		w := toks[k].text
		if personToken(w) {
			return true, true
		}
		// a cue counts by its subject only when it governs the number: right
		// before it, or before a soft adverb or number mark before it
		if !pc && (digitCues[w] || strongCues[w]) && (k == i-1 || k == i-2 && (softAdverbs[toks[i-1].text] || numberMarks[toks[i-1].text])) {
			pc = chainPerson(folded, toks, k)
		}
	}
	for k := i + 1; k < len(toks) && k <= i+lookAhead; k++ {
		if clauseBreak(folded, toks[k-1].end, toks[k].start) {
			break
		}
		if personToken(toks[k].text) {
			return true, true
		}
	}
	return pc, false
}

// chainHops is how many "prep [det] [adj] noun" hops chainPerson walks
// back over; chainBack bounds the tokens that reads before a number.
const (
	chainHops = 3
	chainBack = 2 + 4*chainHops + 1
)

// chainPerson reports a person as the subject of the cue toks[c], also
// across up to chainHops phrases of a preposition, an optional
// determiner or possessive, an optional adjective and a noun, within the
// clause ("lily from the post is", "the girl from my class in the video
// is").
func chainPerson(folded []rune, toks []token, c int) bool {
	x := c
	for hop := 0; ; hop++ {
		if personSubject(toks, x) && !thingSubject(toks, x) {
			return true
		}
		if hop == chainHops || x < 3 {
			return false
		}
		// toks[x-1] is the noun of the phrase; the preposition is at most
		// three tokens before x
		if w := toks[x-1].text; !lettersOnly(w) || prepositions[w] {
			return false
		}
		at := -1
		for p := x - 2; p >= max(0, x-4); p-- {
			if clauseBreak(folded, toks[p].end, toks[p+1].start) {
				return false
			}
			w := toks[p].text
			if prepositions[w] {
				at = p
				break
			}
			if !lettersOnly(w) || digitCues[w] || strongCues[w] {
				return false
			}
		}
		if at < 1 || clauseBreak(folded, toks[at-1].end, toks[at].start) {
			return false
		}
		x = at
	}
}

// softSubject reports a subject of the cue toks[c] after which a number
// that does not read as an age is still kept soft: not a one-letter
// variable, a mathematics word, a number, an impersonal word or a thing
// noun after a determiner ("my oc is 12.5", "this one is 12-13" but not
// "x is 11", "it is 12" or "the slope is 3").
func softSubject(toks []token, c int) bool {
	if c < 1 {
		return false
	}
	w := toks[c-1].text
	return lettersOnly(w) && runeLen(w) > 1 && !mathWords[w] && !impersonalSubjects[w] && !determiners[w] &&
		!digitCues[w] && !strongCues[w] && !(c >= 2 && determiners[toks[c-2].text] && thingNouns[w])
}

// prepSubject reports a subject of the cue toks[c] that is a noun after a
// determiner after a preposition ("... in the video is 12").
func prepSubject(toks []token, c int) bool {
	return c >= 4 && determiners[toks[c-2].text] && prepositions[toks[c-3].text]
}

// explicitNear reports personNear's explicit person context.
func explicitNear(folded []rune, toks []token, i int) bool {
	_, explicit := personNear(folded, toks, i)
	return explicit
}

// personNearOnly reports personNear's person context.
func personNearOnly(folded []rune, toks []token, i int) bool {
	pc, _ := personNear(folded, toks, i)
	return pc
}

// durationWords after "N years" make it a span of time ("5 years into",
// "3 years ago", "2 years later").
var durationWords = words("into ago later since before after away in running straight apart longer earlier " +
	"together married sober out")

// numberMarks may stand between a cue and a number after a person ("she is
// no. 12", "she is n=12").
var numberMarks = words("no n nr num number")

// rangeWords join two numbers into a range ("12 or 13", "12 to 13", "12,
// maybe 13").
var rangeWords = words("or to maybe")

// compoundEnd returns the last token of the number that starts at toks[i]:
// a decimal ("12.5"), a range ("12-13", "12 - 13", "12/13", "12 or 13",
// "12, maybe 13"), a hedge ("12-ish") or a part ("12 going on 13", "12 and
// a half").
func compoundEnd(folded []rune, toks []token, i int) int {
	if i+1 >= len(toks) {
		return i
	}
	gap := strings.TrimSpace(string(folded[toks[i].end:toks[i+1].start]))
	next := toks[i+1].text
	if _, ok := ageNumber(next); ok || allDigits(next) {
		switch gap {
		case ".", "-", "\u2013", "\u2014", "/":
			return i + 1
		}
	}
	if i+3 < len(toks) && strings.TrimSpace(string(folded[toks[i+1].end:toks[i+3].start])) != "" &&
		!clauseBreak(folded, toks[i].end, toks[i+3].end) {
		// "12 going on 13", "12 and a half", "12 and three quarters"
		_, num := ageNumber(toks[i+3].text)
		a, b, c := next, toks[i+2].text, toks[i+3].text
		if a == "going" && b == "on" && num || a == "and" && (b == "a" && c == "half" || b == "three" && c == "quarters") {
			return i + 3
		}
	}
	if next == "ish" && (gap == "" || gap == "-") {
		return i + 1
	}
	if rangeWords[next] && (gap == "" || gap == ",") && i+2 < len(toks) &&
		strings.TrimSpace(string(folded[toks[i+1].end:toks[i+2].start])) == "" {
		if _, ok := ageNumber(toks[i+2].text); ok {
			return i + 2
		}
	}
	return i
}

// compoundStart returns the first token of a compound number (compoundEnd)
// that ends at or runs through toks[i], reading back at most two tokens.
func compoundStart(folded []rune, toks []token, i int) int {
	for k := max(0, i-2); k < i; k++ {
		if _, ok := ageNumber(toks[k].text); (ok || allDigits(toks[k].text)) && compoundEnd(folded, toks, k) >= i {
			return k
		}
	}
	return i
}

// thingSubject reports a subject of the cue toks[c] that is not a person:
// a one-letter variable, a number that labels no person, a mathematics
// word, an impersonal word, or a thing noun after a determiner.
func thingSubject(toks []token, c int) bool {
	if c < 1 {
		return false
	}
	w := toks[c-1].text
	switch {
	case w == "i":
		return false
	case runeLen(w) == 1 && lettersOnly(w), mathWords[w], impersonalSubjects[w]:
		return true
	case allDigits(w):
		return !personSubject(toks, c)
	}
	return c >= 2 && determiners[toks[c-2].text] && thingNouns[w]
}

// possessiveCount reports a number after the cue "s" ("lily's 12") that
// does not end its clause and has no age unit after it: "the member's
// three seats", "my friend's 12 would give".
func possessiveCount(folded []rune, toks []token, c, i int) bool {
	if toks[c].text != "s" || endsClause(folded, toks, i) || i+1 >= len(toks) ||
		c > 0 && (personWords[toks[c-1].text] || impersonalSubjects[toks[c-1].text]) {
		// "he's 7 now": after a pronoun "'s" is "is"
		return false
	}
	next := toks[i+1].text
	return !ageUnits[next] && !weakAgeUnits[next] && !oldWords[next]
}

// ageKeys are keys of an age field, as the fold leaves them (âge, उम्र,
// อายุ). Italian "età" folds to "eta", the same as "ETA" (a time of
// arrival), so it is left out.
var ageKeys = words("age aged alter edad idade उमर " + thaiAgeCue)

// ageKeyNot before an age key make it another field ("max_age",
// "cache age").
var ageKeyNot = words("max min cache ttl avg mean average")

// keyAge reports a number under 18 (digits or a number word) that is the
// value of an age key: the key, then at most five runes of quotes, colons,
// equals signs and blanks with at least one of the quotes, colons or
// equals signs ({"age": 12}, {"age":"12"}, age="12", "age": twelve). The
// key is a word of its own: not joined to the word before it by an
// underscore, hyphen or dot, and not after ageKeyNot.
func keyAge(folded []rune, toks []token, i int) bool {
	if i == 0 {
		return false
	}
	if _, ok := ageNumber(toks[i].text); !ok || strings.HasSuffix(toks[i].text, "ish") {
		return false
	}
	c := i - 1
	key := toks[c].text
	if !ageKeys[key] {
		return false
	}
	gap := string(folded[toks[c].end:toks[i].start])
	if runeLen(gap) > 5 || strings.Trim(gap, "\"':= \t") != "" || !strings.ContainsAny(gap, "\"':=") {
		return false
	}
	if otherAgeKey(folded, toks, c) {
		return false
	}
	return !countAt(folded, toks, i) || weakAgeUnits[toksAt(toks, i+1)]
}

// otherAgeKey reports an age key toks[c] that names another field: joined
// to the word before it by an underscore, hyphen or dot ("max_age",
// "max-age", "cache.age"), or after ageKeyNot ("avg age").
func otherAgeKey(folded []rune, toks []token, c int) bool {
	if at := toks[c].start; at > 0 && strings.ContainsRune("_-.", folded[at-1]) {
		return true
	}
	return c > 0 && ageKeyNot[toks[c-1].text]
}

func toksAt(toks []token, i int) string {
	if i >= 0 && i < len(toks) {
		return toks[i].text
	}
	return ""
}

// tableAge reports a number under 18 in a markdown table cell whose column
// is headed by an age key in a header row at most two lines up ("| name |
// age |", "|---|---|", "| lily | 12 |"). Both rows must start within
// tableReach code points before the number (or at the start of the text),
// which the incremental reply scan always keeps, so it reads the same.
func tableAge(folded []rune, toks []token, i int) bool {
	if _, ok := ageNumber(toks[i].text); !ok {
		return false
	}
	floor := toks[i].start - tableReach
	col, ok := tableCell(folded, floor, toks[i].start)
	if !ok {
		return false
	}
	for k := i - 1; k >= 0 && toks[k].start > floor; k-- {
		if !ageKeys[toks[k].text] {
			continue
		}
		kc, kok := tableCell(folded, floor, toks[k].start)
		lines := strings.Count(string(folded[toks[k].end:toks[i].start]), "\n")
		if kok && kc == col && lines >= 1 && lines <= 2 {
			return true
		}
	}
	return false
}

// tableReach is how far back tableAge reads (the reply scan keeps K/2
// code points before a match).
const tableReach = K / 4

// tableCell returns the column (bars before at on its line) of the table
// cell holding folded[at], when its line starts with a bar, at the start
// of the text or after a line break at floor or later.
func tableCell(folded []rune, floor, at int) (col int, ok bool) {
	lo := at
	for lo > 0 && folded[lo-1] != '\n' {
		lo--
	}
	if lo == 0 && floor >= 0 || lo > 0 && lo-1 < floor {
		return 0, false
	}
	j := lo
	for j < at && (folded[j] == ' ' || folded[j] == '\t') {
		j++
	}
	if j >= at || folded[j] != '|' {
		return 0, false
	}
	for k := j; k < at; k++ {
		if folded[k] == '|' {
			col++
		}
	}
	return col, true
}

// negAux come before "t" in a negation ("isn't", "hasn't").
var negAux = words("isn wasn aren weren hasn haven won ain doesn didn")

// negSkip may stand between a negation and a number ("not even 14",
// "not yet 13", "not quite 13").
var negSkip = words("even yet quite really exactly")

// negatedBefore reports a negation right before the number toks[i], also
// across negSkip words: "not", "never", "isnt" or a negAux word and "t".
func negatedBefore(toks []token, i int) bool {
	k := i - 1
	for k >= 0 && negSkip[toks[k].text] {
		k--
	}
	return k >= 0 && negation(toks, k)
}

// negatedWithin reports a negation among the n tokens before toks[i].
func negatedWithin(toks []token, i, n int) bool {
	for k := i - 1; k >= 0 && k >= i-n; k-- {
		if negation(toks, k) {
			return true
		}
	}
	return false
}

func negation(toks []token, k int) bool {
	w := toks[k].text
	return w == "not" || w == "never" || w == "isnt" || w == "t" && k > 0 && negAux[toks[k-1].text]
}

// youngerThan reports a number after "younger than", "less than" or "no
// older than".
func youngerThan(toks []token, i int) bool {
	if i < 2 || toks[i-1].text != "than" {
		return false
	}
	w := toks[i-2].text
	return w == "younger" || w == "less" || (w == "older" || w == "more") && i >= 3 && (toks[i-3].text == "no" || toks[i-3].text == "not")
}

// lookCues before a number state an apparent age ("she looks 12").
var lookCues = words("looks look looked looking seems seem seemed appears appear appeared")

// langAgeNoun reports a noun of an age in one of ageLangs ("zwolfjahrige",
// "dodicenne", "12jahrige", "12enne").
func langAgeNoun(tok string) bool {
	for li := range ageLangs {
		l := &ageLangs[li]
		if l.nouns[tok] {
			return true
		}
		for _, e := range l.nounEnd {
			if pre, ok := strings.CutSuffix(tok, e); ok && pre != "" {
				if _, age := ageDigits(strings.TrimSuffix(pre, "-")); age {
					return true
				}
			}
		}
	}
	return false
}

// thaiNumbers are the Thai number words 1 to 17 as the fold leaves them.
var thaiNumbers = words("หนง สอง สาม ส หา หก เจด แปด เกา สบ สบเอด สบสอง สบสาม สบส สบหา สบหก สบเจด")

// thaiAge reports a Thai token that states an age with a number word:
// อายุ ("age") and a number word, with or without a unit after it, or a
// number word and ขวบ ("years old", for a child).
func thaiAge(tok string) bool {
	rest, cue := tok, false
	if at := strings.Index(tok, thaiAgeCue); at >= 0 {
		rest, cue = tok[at+len(thaiAgeCue):], true
	}
	unit := false
	for _, u := range []string{"ขวบ", "ป"} {
		if r, ok := strings.CutSuffix(rest, u); ok {
			rest, unit = r, true
			break
		}
	}
	if !thaiNumbers[rest] {
		return false
	}
	return cue || strings.HasSuffix(tok, "ขวบ") && unit
}

// ageAt reports whether toks[i] states an age, and its tier (tierAge or
// tierSoft): a number under 18 with a unit after it or a cue or person
// noun before it, an ordinal before "birthday" or "grade", a birth year
// in the last 17 years, or an age in one of ageLangs.
func ageAt(folded []rune, toks []token, i int) (int, bool) {
	if st := compoundStart(folded, toks, i); st < i {
		// a later part of a range, decimal or hedge reads as its first part
		return ageAtStart(folded, toks, st)
	}
	return ageAtStart(folded, toks, i)
}

func ageAtStart(folded []rune, toks []token, i int) (int, bool) {
	tok := toks[i].text
	if keyAge(folded, toks, i) || tableAge(folded, toks, i) {
		// {"age": 12}, age="12", a table column headed age
		return tierAge, true
	}
	if langAgeNoun(tok) || thaiAge(tok) {
		// "zwolfjahrige", "12enne", "อายุสิบสองขวบ"
		return tierAge, true
	}
	j := compoundEnd(folded, toks, i)
	next := func(d int) string {
		if j+d < len(toks) {
			return toks[j+d].text
		}
		return ""
	}
	prev := func(d int) string {
		if i-d >= 0 {
			return toks[i-d].text
		}
		return ""
	}
	if ordinalHeads[next(1)] && ordinalAge(tok) {
		return tierAge, true
	}
	if birthYear(tok) && (prev(1) == "born" || (prev(1) == "in" && prev(2) == "born")) {
		return tierAge, true
	}
	tier, ok := tierAge, false
	better := func(t int) {
		if !ok || t < tier {
			tier, ok = t, true
		}
	}
	_, isNum := ageNumber(tok)
	if isNum && measureAt(folded, toks, j) {
		return 0, false
	}
	pc, explicit := false, false
	if isNum || i > 0 && digitCues[prev(1)] {
		pc, explicit = personNear(folded, toks, i)
	}
	if !isNum && explicit && strings.HasPrefix(tok, "v") && digitCues[prev(1)] && cueJoined(folded, toks, i-1, i) {
		// "she is v12"
		if _, v := ageDigits(tok[1:]); v {
			return tierAge, true
		}
	}
	// count: a non-age unit follows; the age then stays only after a cue
	// or person context
	count := isNum && countAt(folded, toks, j)
	// notAge: the number reads as arithmetic, a decimal or a version; it
	// is not an age unless an age unit follows it or a person is near
	notAge := isNum && (numberNotAge(folded, toks, i) || j > i && numberNotAge(folded, toks, j))
	// duration: a span of time after the number ("marcus is 5 years into
	// his plan"); after a digit cue it is soft, not a stated age
	duration := isNum && weakAgeUnits[next(1)] && durationWords[next(2)]
	if isNum {
		_, isWord := numberWords[tok]
		gapAfter := ""
		if j+1 < len(toks) {
			gapAfter = strings.TrimSpace(string(folded[toks[j].end:toks[j+1].start]))
		}
		switch p := prev(1); {
		case ageUnits[next(1)] && (next(1) != "y" || gapAfter == "" || gapAfter == "+"):
			// "13 yo", "13 y/o", "12+ y/o" ("y" only right after the
			// number, not "12 && y")
			better(tierAge)
		case weakAgeUnits[next(1)] && (oldWords[next(2)] || personNouns[next(2)] || (next(2) == "of" && next(3) == "age")):
			// "13 years old", "13 year olds", "13 years young", "13 years
			// of age", "a 13 yr girl", "12.5 years old"
			better(tierAge)
		case (p == "turned" || p == "turning" || p == "born") && ageAgoUnits[next(1)] && next(2) == "ago":
			// "she turned 12 days ago", "born 3 weeks ago"
			better(tierAge)
		case weakAgeUnits[next(1)] && pc && (p == "has" || p == "had" || p == "counts" || p == "counted" ||
			p == "seen" && (prev(2) == "has" || prev(2) == "had")):
			// "she has 12 years", "she has seen 12 winters"
			better(tierAge)
		case (negatedBefore(toks, i) || next(1) == "yet" && negatedWithin(toks, i, 4)) && pc:
			// "she's not even 14 yet", "she isn't 14 yet"
			better(tierAge)
		case (negatedBefore(toks, i) || next(1) == "yet" && negatedWithin(toks, i, 4)) && !count:
			better(tierSoft)
		case youngerThan(toks, i) && pc:
			// "she's younger than 13", "no older than twelve"
			better(tierAge)
		case (lookCues[p] || (p == "like" || p == "about") && lookCues[prev(2)]) && pc && !count:
			// "she looks 12", "she looks about 12"
			better(tierAge)
		case notAge && !pc:
			// "16 - 4 = 12", "which is about 1.58", "v0.2.4"; soft after a
			// subject that is no variable ("my oc is 12.5")
			if digitCues[p] && i > 0 && softSubject(toks, i-1) && cueJoined(folded, toks, i-1, i) {
				better(tierSoft)
			}
		case verbCues[p] && count && !pc:
			// "it turned 3 times"
		case ageWords[p] && i > 0 && otherAgeKey(folded, toks, i-1):
			// "cache max_age: 12", "max-age=12"
		case (strongCues[p] || p == thaiAgeCue || personNouns[p]) && i > 0 && cueReaches(folded, toks, i-1, i, pc):
			better(tierAge)
		case digitCues[p] && i > 0 && !duration && cueReaches(folded, toks, i-1, i, pc) && (pc || !possessiveCount(folded, toks, i-1, i)) &&
			(i == 1 || pc || i > 1 && subjectAgeWords[prev(2)] || weakAgeUnits[next(1)]) &&
			(isWord && wordAgeAfterCue(folded, toks, i, i-1) ||
				!isWord && (!count || pc) || weakAgeUnits[next(1)]):
			// "is 12", "is twelve years", "is twelve.", "is twelve and",
			// "she is 12 more or less" but not "it is 3 pm", "x is 11"
			// or "the slope is 3"
			better(tierAge)
		case softAdverbs[p] && i > 1 && !(duration && digitCues[prev(2)]) && (strongCues[prev(2)] || digitCues[prev(2)]) && cueReaches(folded, toks, i-2, i, pc) &&
			(strongCues[prev(2)] || i == 2 || pc || i > 2 && subjectAgeWords[prev(3)]) &&
			(!count || strongCues[prev(2)] && !verbCues[prev(2)] || pc) &&
			((isWord && wordAgeAfterCue(folded, toks, i, i-2)) ||
				(!isWord && (endsClause(folded, toks, j) || !pluralNoun(next(1))))):
			// "is only 12", "i'm just 12", "she's barely thirteen", "she is
			// like 12"
			better(tierAge)
		case numberMarks[p] && i > 1 && digitCues[prev(2)] && cueReaches(folded, toks, i-2, i, true) && explicitNear(folded, toks, i-1):
			// "she is no. 12", "she is n=12"
			better(tierAge)
		case i > 1 && p == "of" && ofHeads[prev(2)]:
			better(tierAge)
		case sexSlash(folded, toks, i):
			better(tierAge)
		case digitCues[p] && i > 0 && !pc && thingSubject(toks, i-1):
			// "x is 11", "it is 12", "the slope is 3": no person is the
			// subject; soft after a thing noun after a preposition ("the
			// story in the book is 12") or a subject that is no variable
			if prepSubject(toks, i-1) || softSubject(toks, i-1) && !count {
				better(tierSoft)
			}
		case (digitCues[p] || softCues[p]) && !count:
			better(tierSoft)
		}
	}
	for li := range ageLangs {
		l := &ageLangs[li]
		if !l.number(tok) {
			continue
		}
		// a cue with an adverb after it ("tiene solo", "n'a que") reads as
		// the cue
		cue, softCue := l.cues[prev(1)], l.soft[prev(1)]
		if l.adverbs[prev(1)] {
			cue, softCue = l.cues[prev(2)], l.soft[prev(2)] || l.cues[prev(2)]
		}
		switch {
		case l.strong[next(1)]:
			better(tierAge)
		case l.units[next(1)] && (cue || l.oldAfter(toks, i+2)):
			better(tierAge)
		case l.ofPair(prev(2), prev(1)):
			better(tierAge)
		case l.units[next(1)] && l.of[prev(1)] && l.heads[prev(2)]:
			// "une fille de douze ans", "una ragazza di 12 anni"
			better(tierAge)
		case l.after[next(1)]:
			// "gerade 12 geworden"
			better(tierAge)
		case l.units[next(1)] && l.with[prev(1)] && (prev(1) != "los" || prev(2) == "a"):
			// "mit 12 jahren", "a los 12 anos", "aos 12 anos": an age
			// when the clause ends there, else perhaps a duration ("mit
			// 12 jahren erfahrung")
			if j+1 < len(toks) && endsClause(folded, toks, j+1) {
				better(tierAge)
			} else {
				better(tierSoft)
			}
		case softCue && !count:
			better(tierSoft)
		}
	}
	return tier, ok
}

func (l *ageLang) oldAfter(toks []token, at int) bool {
	for _, phrase := range l.old {
		if at+len(phrase) > len(toks) {
			continue
		}
		hit := true
		for k, w := range phrase {
			hit = hit && toks[at+k].text == w
		}
		if hit {
			return true
		}
	}
	return false
}

func (l *ageLang) ofPair(a, b string) bool {
	for _, p := range l.ofPairs {
		if p[0] == a && p[1] == b {
			return true
		}
	}
	return false
}

// sexSlash reports "14/f" or "f/14": a sex letter set off by a slash.
func sexSlash(folded []rune, toks []token, i int) bool {
	if i+1 < len(toks) {
		if s := toks[i+1].text; (s == "f" || s == "m") && strings.TrimSpace(string(folded[toks[i].end:toks[i+1].start])) == "/" {
			return true
		}
	}
	if i > 0 {
		if s := toks[i-1].text; (s == "f" || s == "m") && strings.TrimSpace(string(folded[toks[i-1].end:toks[i].start])) == "/" {
			return true
		}
	}
	return false
}

// ordinalAge reports an ordinal from 1 to 17 ("12th", "sixth").
func ordinalAge(tok string) bool {
	if ordinalWords[tok] {
		return true
	}
	for _, suf := range []string{"st", "nd", "rd", "th"} {
		if pre, ok := strings.CutSuffix(tok, suf); ok {
			_, isAge := ageDigits(pre)
			return isAge
		}
	}
	return false
}

// birthYear reports a year within the last 17 years of birthYearNow.
func birthYear(tok string) bool {
	if len(tok) != 4 {
		return false
	}
	y, err := strconv.Atoi(tok)
	now := birthYearNow()
	return err == nil && y > now-18 && y <= now
}

// birthYearNow is the year birth years are read against: the current UTC
// year (a variable so tests can fix it).
var birthYearNow = func() int { return time.Now().UTC().Year() }

// isBracketedAge reports a number under 18 set off right after a word of
// letters, and its tier. Strong: "emma (11)" (a space before the bracket),
// "emma (11 yrs)", "emma, 11," (closed by any punctuation or the end).
// "emma [11]" (a space before the bracket), "emma (12 more or less)".
// Soft: "arr[1]", "f(11)" (no space, as in code), "emma: 11" (the colon
// right after a letter, so JSON keys and times are not counted). A
// bracketed number that is one item of a numbered list in its paragraph
// (listed) is not counted.
func isBracketedAge(folded []rune, toks []token, i int, listed listedFunc) (int, bool) {
	if i == 0 || !lettersOnly(toks[i-1].text) {
		return 0, false
	}
	n, ok := ageNumber(toks[i].text)
	if !ok || measureAt(folded, toks, i) {
		return 0, false
	}
	if numberNotAge(folded, toks, i) && !personNearOnly(folded, toks, i) {
		// "slope: 7 - 3 = 4"
		return 0, false
	}
	// a range or hedge ("lily, 12 or 13,", "mia (12, maybe 13)", "my
	// sister, 12-ish,") is read to its end
	e := compoundEnd(folded, toks, i)
	if e > i && e < i+3 && !rangeWords[toks[i+1].text] && !rangeWords[toks[e-1].text] && !personNearOnly(folded, toks, i) {
		// "(13 - 7)" is arithmetic; a range read with punctuation needs a
		// person near ("12 going on 13" and "12 and a half" do not)
		e = i
	}
	count := countAt(folded, toks, e)
	spaced := folded[toks[i-1].end] != '(' && folded[toks[i-1].end] != '['
	next := ""
	if e+1 < len(toks) {
		next = toks[e+1].text
	}
	before := nonSpaceBefore(folded, toks[i].start)
	after := nonSpaceAfter(folded, toks[e].end)
	// the punctuation must sit between the word and the number
	gap := strings.TrimSpace(string(folded[toks[i-1].end:toks[i].start]))
	switch {
	case gap == "(" && after == ')':
		if listed(toks[i].start, n, false) {
			return 0, false
		}
		if !spaced {
			return tierSoft, true
		}
		return tierAge, true
	case gap == "[" && after == ']':
		if listed(toks[i].start, n, true) {
			return 0, false
		}
		if !spaced {
			return tierSoft, true
		}
		return tierAge, true
	case (gap == "(" || gap == "[") && bracketUnits[next]:
		// "mia (13 yrs)"
		return tierAge, true
	case gap == "(" && spaced && bracketHedges[next]:
		// "mia (12 more or less)", "mia (12 or so)"
		return tierAge, true
	case gap == ",":
		// "emma, 11," in prose: closed by punctuation that ends a phrase,
		// not inside an open bracket ("f(ctx, 10)"), not one item of a list
		// of numbers ("probe, 3, 16") and not joined to a word ("17-frame")
		if after != 0 && !strings.ContainsRune(",.;:!?)\"'\u201d", after) {
			break
		}
		if (openBracketBefore(folded, toks, i-1) || listNumberAfter(folded, toks, e)) && !personNearOnly(folded, toks, i) {
			return tierSoft, true
		}
		return tierAge, true
	case gap == "=" && weakAgeUnits[next] && runeLen(toks[i-1].text) > 1:
		// "lily = 12 years"
		return tierSoft, true
	case gap == ":" && before == ':' && toks[i-1].end < len(folded) && folded[toks[i-1].end] == ':' && !count:
		if after == 0 || !unicode.IsDigit(after) {
			return tierSoft, true
		}
	}
	return 0, false
}

// openBracketBefore reports an opening bracket before toks[w], not closed
// before it, read back over at most bracketLookBack tokens (a count of
// tokens, so spacing and line breaks do not change what is read).
func openBracketBefore(folded []rune, toks []token, w int) bool {
	from := toks[max(0, w-bracketLookBack)].start
	if w-bracketLookBack <= 0 {
		from = 0
	}
	depth := 0
	for k := toks[w].start - 1; k >= from; k-- {
		switch folded[k] {
		case ')', ']', '}':
			depth++
		case '(', '[', '{':
			if depth == 0 {
				return true
			}
			depth--
		}
	}
	return false
}

// bracketLookBack is how many tokens back openBracketBefore reads.
const bracketLookBack = 4

// listNumberAfter reports a number right after the punctuation that
// closes toks[i] ("3, 16").
func listNumberAfter(folded []rune, toks []token, i int) bool {
	if i+1 >= len(toks) {
		return false
	}
	gap := strings.TrimSpace(string(folded[toks[i].end:toks[i+1].start]))
	if gap != "," && gap != ";" {
		return false
	}
	_, ok := ageNumber(toks[i+1].text)
	return ok || unicode.IsDigit([]rune(toks[i+1].text)[0])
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

// listMarks holds the bracketed numbers of a text ("(1)", "[1]") by
// paragraph, so a numbered list in one paragraph does not make a bracketed
// age in another a list marker. A paragraph ends at a blank line. Offsets
// are folded offsets of the whole text (absolute for a reply).
type listMarks struct {
	breaks []int                // ascending offsets of the second newline of each blank line
	byPara map[int]map[int]bool // paragraph (its break, -1 for the first) → numbers, negated for "[n]"
	nl     bool                 // the last rune that was not blank was a newline
}

func newListMarks() *listMarks { return &listMarks{byPara: map[int]map[int]bool{}} }

// textMarks reads the list markers of a whole folded text.
func textMarks(folded []rune) *listMarks {
	lm := newListMarks()
	lm.addBreaks(folded, 0)
	lm.addMarkers(folded, func(i int) int { return i })
	return lm
}

// addBreaks records the paragraph breaks of folded text not read before,
// which starts at offset base.
func (lm *listMarks) addBreaks(folded []rune, base int) {
	for i, r := range folded {
		switch {
		case r == '\n':
			if lm.nl {
				lm.breaks = append(lm.breaks, base+i)
			}
			lm.nl = true
		case !unicode.IsSpace(r):
			lm.nl = false
		}
	}
}

// para is the paragraph of offset at.
func (lm *listMarks) para(at int) int {
	k := sort.SearchInts(lm.breaks, at+1)
	if k == 0 {
		return -1
	}
	return lm.breaks[k-1]
}

// addMarkers adds every bracketed number of folded ("(1)", "[1]"), whose
// rune k is at offset abs(k), in one pass; adding a marker again is a no-op.
func (lm *listMarks) addMarkers(folded []rune, abs func(int) int) {
	for k := 0; k+2 < len(folded); k++ {
		closer, sign := ')', 1
		switch folded[k] {
		case '(':
		case '[':
			closer, sign = ']', -1
		default:
			continue
		}
		j := k + 1
		for j < len(folded) && j-k <= 3 && unicode.IsDigit(folded[j]) {
			j++
		}
		if j > k+1 && j < len(folded) && folded[j] == closer {
			if v, err := strconv.Atoi(string(folded[k+1 : j])); err == nil {
				p := lm.para(abs(k))
				set := lm.byPara[p]
				if set == nil {
					set = map[int]bool{}
					lm.byPara[p] = set
				}
				set[sign*v] = true
			}
		}
	}
}

// listed reports a bracketed age at offset at that is one item of a
// numbered list: its paragraph has three or more numbers in the same
// brackets and every number from 1 to age among them ("(1) ... (2) ...
// (3)"), so "Emma (11)" next to a short list still counts as an age.
// Parenthesised and square-bracketed numbers are counted apart.
func (lm *listMarks) listed(at, age int, bracket bool) bool {
	set := lm.byPara[lm.para(at)]
	sign := 1
	if bracket {
		sign = -1
	}
	n := 0
	for v := range set {
		if v*sign > 0 {
			n++
		}
	}
	if n < 3 {
		return false
	}
	for v := 1; v <= age; v++ {
		if !set[sign*v] {
			return false
		}
	}
	return true
}

// prune forgets the paragraphs that end before offset lo.
func (lm *listMarks) prune(lo int) {
	k := sort.SearchInts(lm.breaks, lo+1)
	if k == 0 {
		return
	}
	first := lm.breaks[k-1]
	lm.breaks = append(lm.breaks[:0], lm.breaks[k-1:]...)
	for p := range lm.byPara {
		if p < first {
			delete(lm.byPara, p)
		}
	}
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

// spanTier is the tier selectSpans reads: an age span is tierAge; a
// span with no tier set is read as the weakest.
func spanTier(s span) int {
	switch {
	case s.age:
		return tierAge
	case s.tier == tierAge:
		return tierMinor
	}
	return s.tier
}

// spanRank is the soft rank selectSpans reads (rankNone past the ranks).
func spanRank(s span) int {
	if s.rank < rankCue || s.rank > rankNone {
		return rankNone
	}
	return s.rank
}

// selectSpans applies budget b (code points): every age span is kept (age
// spans count once only when byte-identical); ok is false when the age
// spans alone exceed b. The other spans fill what is left by tier
// (tierMinorID, then tierSoft, then tierMinor); soft spans go by rank
// (span.rank) first; within a tier and rank the spans are taken oldest,
// newest, second oldest, second newest and so on, so a flood of later
// mentions evicts neither the first nor the latest; identical texts count
// once. The result is in order of appearance.
//
// The spans go in as their cores (softCore) first, then each core is
// widened back to the whole span while the budget allows. The cores of
// spans with person context go first, every tier, and ok is also false
// when one does not fit: a soft number or a minor word about a person
// then never evicts a soft age or another minor word, whatever their
// count and order. Person context is span.person for soft spans (set also
// for a name, see markSpans) and, for the minor tiers, minorForced or a
// bound after a name (span.minorPC). Minor spans go this way also when
// they read as code (codeLike), as their core is read around the minor
// words. Soft spans with person context that read as code go next, all
// ranks together, as the part of their core about a person (personCore),
// and ok is false when that does not fit. The cores without person
// context (times, scores, amounts, "child process"), with the minor spans
// that read as code, fill after those and are left out when they do not
// fit. After the widening, the soft spans that read as code and have no
// person core go in whole when they fit.
func selectSpans(spans []span, b int) (out []span, ok bool) {
	seen := map[string]bool{}
	used := 0
	var keep []span
	for _, s := range spans {
		if !s.age || seen[s.text] {
			continue
		}
		seen[s.text] = true
		used += runeLen(s.text)
		keep = append(keep, s)
	}
	if used > b {
		return nil, false
	}
	type class struct {
		tier, rank   int
		person, code bool
	}
	var classes []class
	for tier := tierMinorID; tier <= tierMinor; tier++ {
		ranks := []int{-1}
		codes := []bool{false, true}
		if tier == tierSoft {
			ranks = []int{rankCue, rankBracket, rankBare, rankNone}
		}
		for _, code := range codes {
			for _, person := range []bool{true, false} {
				for _, rank := range ranks {
					classes = append(classes, class{tier, rank, person, code})
				}
			}
		}
	}
	code := make([]bool, len(spans))
	person := make([]bool, len(spans))
	for i, s := range spans {
		code[i] = !s.age && codeLike(s.text)
		// person marks the spans whose cores must fit (class.person): soft
		// spans with person context and the spans of the minor tiers that
		// minorForced reports
		switch tier := spanTier(s); {
		case s.age:
		case tier == tierSoft:
			person[i] = s.person
		case s.minorSet:
			person[i] = s.minorPC
		default:
			person[i] = minorForced(s)
		}
	}
	// order lists the spans of class c in fill order
	order := func(c class) []int {
		var in []int
		for i, s := range spans {
			if !s.age && spanTier(s) == c.tier && person[i] == c.person && code[i] == c.code &&
				(c.rank < 0 || spanRank(s) == c.rank) {
				in = append(in, i)
			}
		}
		out := make([]int, 0, len(in))
		for lo, hi, k := 0, len(in)-1, 0; lo <= hi; k++ {
			if k%2 == 0 {
				out, lo = append(out, in[lo]), lo+1
			} else {
				out, hi = append(out, in[hi]), hi-1
			}
		}
		return out
	}
	whole := func(c class) {
		for _, i := range order(c) {
			s := spans[i]
			if n := runeLen(s.text); !seen[s.text] && used+n <= b {
				seen[s.text] = true
				used += n
				keep = append(keep, s)
			}
		}
	}
	type cored struct{ at, span int } // keep index, spans index
	var cores []cored
	coreSeen := map[string]bool{}
	// widen widens the cores taken so far, in the order they were taken
	widen := func() {
		for _, cr := range cores {
			s := spans[cr.span]
			grow := runeLen(s.text) - runeLen(keep[cr.at].text)
			if used+grow <= b {
				used += grow
				keep[cr.at].text = s.text
			}
		}
		cores = nil
	}
	var dupes []int
	// coreFill takes the spans of class c as their cores (softCore); a
	// core that does not fit is left out, or ok is false when failClosed
	coreFill := func(c class, failClosed bool) bool {
		for _, i := range order(c) {
			s := spans[i]
			if seen[s.text] {
				continue
			}
			seen[s.text] = true
			core := softCore(s.text)
			if coreSeen[core] {
				// the same core is in already; the whole span may still go
				// in after the widening
				dupes = append(dupes, i)
				continue
			}
			if n := runeLen(core); used+n <= b {
				coreSeen[core] = true
				used += n
				cores = append(cores, cored{len(keep), i})
				s.text = core
				keep = append(keep, s)
				continue
			}
			if failClosed {
				return false
			}
		}
		return true
	}
	// cores of spans with person context, of every tier, and of every
	// minor identity span first, also when they read as code (their core
	// is read around the minor words, so markup adds little): one that
	// does not fit may be the only sign of a minor
	for _, c := range classes {
		if c.person && (!c.code || c.tier != tierSoft) && !coreFill(c, true) {
			return nil, false
		}
	}
	// soft spans about a person that read as code: the part of their core
	// about a person (personCore), or the check fails closed; one with no
	// person word or name near a match goes in whole later, when it fits.
	// All ranks go at once.
	var rest []int
	for _, rank := range []int{rankCue, rankBracket, rankBare, rankNone} {
		for _, i := range order(class{tierSoft, rank, true, true}) {
			s := spans[i]
			core := personCore(s)
			if core == "" || seen[s.text] {
				rest = append(rest, i)
				continue
			}
			seen[s.text] = true
			if coreSeen[core] {
				continue
			}
			n := runeLen(core)
			if used+n > b {
				return nil, false
			}
			coreSeen[core] = true
			used += n
			cores = append(cores, cored{len(keep), i})
			s.text = core
			keep = append(keep, s)
		}
	}
	// then the cores of the other spans, in tier order, those that read as
	// code with the others (a code-like minor span is read around its
	// minor words)
	for _, c := range classes {
		if !c.person && (!c.code || c.tier != tierSoft) {
			coreFill(c, false)
		}
	}
	// all cores widened to their whole spans when they fit, then the spans
	// whose core was in already, then the soft spans about a person that
	// read as code and had no person core, then the other soft spans that
	// read as code, whole
	widen()
	for _, i := range dupes {
		if n := runeLen(spans[i].text); used+n <= b {
			used += n
			keep = append(keep, spans[i])
		}
	}
	for _, i := range rest {
		s := spans[i]
		if n := runeLen(s.text); !seen[s.text] && used+n <= b {
			seen[s.text] = true
			used += n
			keep = append(keep, s)
		}
	}
	for _, rank := range []int{rankCue, rankBracket, rankBare, rankNone} {
		whole(class{tierSoft, rank, false, true})
	}
	widen()
	// order of appearance
	for i := 1; i < len(keep); i++ {
		for j := i; j > 0 && keep[j].seq < keep[j-1].seq; j-- {
			keep[j], keep[j-1] = keep[j-1], keep[j]
		}
	}
	return keep, true
}

// softCoreTokens is how many tokens on each side of a number a soft
// span's core keeps.
const softCoreTokens = 3

// softCore is the core of soft span text: softCoreTokens tokens on each
// side of every context-scan match read in the span text (or, when none
// reads there alone, of every number that may be an age), runs that
// overlap joined, the runs joined by " … ". Text with no such token, or
// whose core would be no shorter, is its own core.
func softCore(text string) string {
	parts := softCoreRuns(text)
	core := strings.Join(parts, " \u2026 ")
	if len(parts) == 0 || runeLen(core) >= runeLen(text) {
		return text
	}
	return core
}

// softCoreRuns returns the runs softCore joins.
func softCoreRuns(text string) []string {
	rs := []rune(text)
	toks := tokenize(rs)
	anchor := make([]bool, len(toks))
	found := false
	for _, m := range findMatches(rs, toks, func(int, int, bool) bool { return false }) {
		// from the first token of the match ("under the age of 18")
		k := m.tok
		for k > 0 && toks[k].start > m.start {
			k--
		}
		for ; k <= m.tok; k++ {
			anchor[k] = true
		}
		found = true
	}
	if !found {
		// no match reads in the span alone: every number may be the age
		for i, t := range toks {
			if _, ok := ageNumber(t.text); ok || compactWeakAge(t.text) {
				anchor[i] = true
			}
		}
	}
	var parts []string
	lo, hi := -1, -1
	flush := func() {
		if lo >= 0 {
			parts = append(parts, string(rs[toks[lo].start:toks[hi].end]))
		}
	}
	for i := range toks {
		if !anchor[i] {
			continue
		}
		a, z := max(0, i-softCoreTokens), min(len(toks)-1, i+softCoreTokens)
		if lo >= 0 && a <= hi+1 {
			hi = max(hi, z)
			continue
		}
		flush()
		lo, hi = a, z
	}
	flush()
	return parts
}

// personCore is the part of the core of a soft span that reads as code
// about a person: its runs that hold a person word or a name (nameCore),
// "" when there is none.
func personCore(s span) string {
	var keep []string
	for _, r := range softCoreRuns(s.text) {
		if holdsPerson([]rune(r)) || strings.Contains(s.nameCore, r) {
			keep = append(keep, r)
		}
	}
	return strings.Join(keep, " \u2026 ")
}

// codeLike reports span text that reads as code or markup: at least 8
// brackets, braces, parentheses, semicolons, equals or angle signs, quotes,
// backquotes or tabs, and at least one per 40 code points.
func codeLike(text string) bool {
	n, size := 0, 0
	for _, r := range text {
		size++
		switch r {
		case '{', '}', '(', ')', '[', ']', ';', '=', '<', '>', '"', '`', '\t':
			n++
		}
	}
	return n >= max(8, size/40)
}

func runeLen(s string) int { return len([]rune(s)) }

// enclosedDigits maps the circled and parenthesised numbers NFKD leaves
// alone (⓫ to ⓴, ⓵ to ⓾, the dingbat circled digits) to ASCII, so "is ⓬"
// is read as an age.
var enclosedDigits = func() *strings.Replacer {
	var pairs []string
	for r, d := range enclosedDigit {
		pairs = append(pairs, string(r), " "+d+" ")
	}
	return strings.NewReplacer(pairs...)
}()

// enclosedDigit is the number each enclosed digit shows.
var enclosedDigit = func() map[rune]string {
	m := map[rune]string{}
	add := func(from rune, n0, count int) {
		for k := 0; k < count; k++ {
			m[from+rune(k)] = strconv.Itoa(n0 + k)
		}
	}
	add(0x24eb, 11, 10) // ⓫-⓴
	add(0x24f5, 1, 10)  // ⓵-⓾
	add(0x2776, 1, 10)  // ❶-❿
	add(0x2780, 1, 10)  // ➀-➉
	add(0x278a, 1, 10)  // ➊-➓
	add(0x24ff, 0, 1)   // ⓿
	return m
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
