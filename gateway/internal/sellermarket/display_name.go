package sellermarket

import (
	"regexp"
	"strings"
)

// displayNameWords spells model family words the way the catalog does.
var displayNameWords = map[string]string{
	"deepseek": "DeepSeek",
	"glm":      "GLM",
	"gpt":      "GPT",
	"lfm":      "LFM",
	"minimax":  "MiniMax",
	"mlx":      "MLX",
	"oss":      "OSS",
	"tee":      "TEE",
}

// A version or size token such as 4, v4.1, k3, 35b or a3b is upper-cased.
var displayNameVersionRe = regexp.MustCompile(`^[a-z]?[0-9]+(\.[0-9]+)*[a-z]?$`)

// HumanizeModelID turns a catalog model ID into a readable name when the
// catalog display name is not available to the Gateway, for example
// "google/gemini-4-neon" -> "Gemini 4 Neon",
// "qwen/qwen-4-35b-a3b-uncensored" -> "Qwen 4 35B A3B Uncensored" and
// "openai/gpt-6.2-astra" -> "GPT-6.2 Astra". These match the
// catalog/models display_name of the models sellers can list today. It
// never returns "" for a non-empty ID.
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
			words = append(words, strings.ToUpper(lower[:1])+lower[1:])
		}
	}
	out := strings.Join(words, " ")
	// The catalog writes OpenAI model numbers with a hyphen: "GPT-6.2".
	if rest, ok := strings.CutPrefix(out, "GPT "); ok && rest != "" && rest[0] >= '0' && rest[0] <= '9' {
		out = "GPT-" + rest
	}
	return out
}
