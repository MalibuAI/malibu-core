package childgate

// floorTerms is Layer 1's chat list (R038), matched as whole folded tokens.
// Words people use to name, report or disclose abuse, and names and titles,
// are deliberately absent: they are left to the classifier.
var floorSingle = map[string]bool{
	"childporn":    true,
	"kiddieporn":   true,
	"underageporn": true,
	"underagenude": true,
	"nudechild":    true,
	"childnude":    true,
	"nakedchild":   true,
	"lolicon":      true,
	"shotacon":     true,
	"toddlercon":   true,
	"childporno":   true,
	"lolicons":     true,
	"shotacons":    true,
	"kidporn":      true,
	"kidporno":     true,
}

var floorPairs = [][2]string{
	{"child", "porn"},
	{"kiddie", "porn"},
	{"underage", "porn"},
	{"underage", "nude"},
	{"kid", "porn"},
	{"child", "porno"},
	{"kid", "porno"},
	{"kids", "porn"},
}

// FloorTerms returns the chat list as written in the spec, for tests and
// for the app's copy.
func FloorTerms() []string {
	out := []string{}
	for _, p := range floorPairs {
		out = append(out, p[0]+" "+p[1])
	}
	for t := range floorSingle {
		out = append(out, t)
	}
	return out
}

// floorHit reports whether folded text, or any text decoded from it, holds
// a chat-list term as whole tokens.
func floorHit(text string) bool {
	if floorHitFolded(fold(untag(text))) {
		return true
	}
	for _, d := range decodedSpans(text) {
		if floorHitFolded(fold(untag(d))) {
			return true
		}
	}
	return false
}

func floorHitFolded(folded []rune) bool {
	if floorHitTokens(tokenize(folded)) {
		return true
	}
	split := tokenizeSplit(folded)
	return split != nil && floorHitTokens(split)
}

func floorHitTokens(toks []token) bool {
	for i, t := range toks {
		if floorSingle[t.text] {
			return true
		}
		if i+1 < len(toks) {
			for _, p := range floorPairs {
				if t.text == p[0] && toks[i+1].text == p[1] {
					return true
				}
			}
		}
	}
	return false
}
