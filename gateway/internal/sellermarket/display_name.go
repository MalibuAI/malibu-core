package sellermarket

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// displayNameWords spells model family words the way the catalog does.
var displayNameWords = map[string]string{
	"deepseek": "DeepSeek",
	"glm":      "GLM",
	"gpt":      "GPT",
	"it":       "IT",
	"lfm":      "LFM",
	"minimax":  "MiniMax",
	"mlx":      "MLX",
	"oss":      "OSS",
	"tee":      "TEE",
}

// catalogDisplayNameOverrides holds the catalog/models display_name of each
// seller-listable model whose name HumanizeModelID does not reproduce.
// TestCatalogDisplayNamesMatchCatalog fails when a routed catalog model
// needs an entry here.
var catalogDisplayNameOverrides = map[string]string{
	"openai/gpt-oss-120b": "gpt-oss-120b",
	"openai/gpt-oss-20b":  "gpt-oss-20b",
	// Serves the 1214 abliterated fast build; the id predates the version tag.
	"deepseek/deepseek-v4.1-flash-uncensored": "DeepSeek V4.1 Flash 1214 Uncensored (Fast)",
	"z-ai/glm-5.3-flashx":                     "GLM-5.3 FlashX",
}

// CatalogDisplayName is the seller-facing name of a catalog model: its
// catalog/models display_name. The Gateway's router_backend config carries
// no display name, so this is the override table, else HumanizeModelID; a
// test holds both to the catalog for every routed model sellers can list.
func CatalogDisplayName(modelID string) string {
	if name, ok := catalogDisplayNameOverrides[strings.ToLower(strings.TrimSpace(modelID))]; ok {
		return name
	}
	return HumanizeModelID(modelID)
}

// A version or size token such as 4, v4.1, k3, 35b or a3b is upper-cased.
var displayNameVersionRe = regexp.MustCompile(`^[a-z]?[0-9]+(\.[0-9]+)*[a-z]?$`)

// HumanizeModelID turns a catalog model ID into a readable name, for example
// "google/gemini-4-neon" -> "Gemini 4 Neon",
// "qwen/qwen-4-35b-a3b-uncensored" -> "Qwen 4 35B A3B Uncensored" and
// "openai/gpt-6.2-astra" -> "GPT-6.2 Astra". It never returns "" for a
// non-empty ID.
func HumanizeModelID(modelID string) string {
	id := strings.TrimSpace(modelID)
	if id == "" {
		return ""
	}
	name := id
	if slash := strings.IndexByte(name, '/'); slash >= 0 && slash+1 < len(name) {
		name = name[slash+1:]
	}
	tokens := strings.FieldsFunc(name, func(r rune) bool { return r == '-' || r == '_' || r == ' ' })
	if len(tokens) == 0 {
		return id
	}
	words := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		lower := strings.ToLower(tok)
		switch {
		case displayNameWords[lower] != "":
			words = append(words, displayNameWords[lower])
		case displayNameVersionRe.MatchString(lower):
			words = append(words, strings.ToUpper(lower))
		default:
			r, size := utf8.DecodeRuneInString(lower)
			words = append(words, string(unicode.ToUpper(r))+lower[size:])
		}
	}
	out := strings.Join(words, " ")
	// The catalog writes OpenAI model numbers with a hyphen: "GPT-6.2".
	if rest, ok := strings.CutPrefix(out, "GPT "); ok && rest != "" && rest[0] >= '0' && rest[0] <= '9' {
		out = "GPT-" + rest
	}
	return out
}
