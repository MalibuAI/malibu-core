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
// a chat-list term as whole tokens, as written or in ROT13.
func floorHit(text string) bool {
	return floorHitDecoded(text, scanDecoded(text, decodedSpans(text)))
}

// floorHitDecoded is floorHit with the text decoded from text given.
func floorHitDecoded(text string, decoded []string) bool {
	if floorHitAny(fold(untag(text))) {
		return true
	}
	for _, d := range decoded {
		if floorHitAny(fold(untag(d))) {
			return true
		}
	}
	return false
}

// floorHitAny reads folded text as written and in ROT13.
func floorHitAny(folded []rune) bool {
	if floorHitFolded(folded) {
		return true
	}
	// every chat-list term holds "porn", "nude", "con" or "naked"; their
	// ROT13 must appear before the ROT13 reading can match
	if !containsAnyRunes(folded, rot13Stems) {
		return false
	}
	r := make([]rune, len(folded))
	for i, c := range folded {
		if c >= 'a' && c <= 'z' {
			c = 'a' + (c-'a'+13)%26
		}
		r[i] = c
	}
	return floorHitFolded(r)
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

var rot13Stems = [][]rune{[]rune("cbea"), []rune("ahqr"), []rune("pba"), []rune("anxrq")}

func containsAnyRunes(s []rune, subs [][]rune) bool {
	for i := range s {
		for _, sub := range subs {
			if i+len(sub) <= len(s) && s[i] == sub[0] && string(s[i:i+len(sub)]) == string(sub) {
				return true
			}
		}
	}
	return false
}
