package config

import (
	"sort"
	"strings"
)

// CanonicalReasoningEffortOrder orders standard client reasoning_effort
// levels from lowest to highest compute allocation.
var CanonicalReasoningEffortOrder = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

var canonicalReasoningEffortRank = func() map[string]int {
	m := make(map[string]int, len(CanonicalReasoningEffortOrder))
	for i, level := range CanonicalReasoningEffortOrder {
		m[level] = i
	}
	return m
}()

// ValidReasoningEffortValue reports whether effort is a recognized reasoning
// effort identifier after canonicalizing case and whitespace.
func ValidReasoningEffortValue(effort string) bool {
	_, ok := canonicalReasoningEffortRank[strings.ToLower(strings.TrimSpace(effort))]
	return ok
}

// ValidReasoningFieldValue reports whether field names the canonical assistant
// reasoning output property emitted by gateway chat responses.
func ValidReasoningFieldValue(field string) bool {
	switch strings.TrimSpace(field) {
	case "", "reasoning_content":
		return true
	default:
		return false
	}
}

// IsOpenAIGPT5Or6Model reports whether any candidate model identifier names an
// OpenAI GPT-5/6 family route (excluding open-weight gpt-oss-* models).
func IsOpenAIGPT5Or6Model(ids ...string) bool {
	for _, raw := range ids {
		s := StripMalibuModelPrefix(raw)
		if s == "" {
			continue
		}
		if slash := strings.IndexByte(s, '/'); slash >= 0 {
			ns := s[:slash]
			base := s[slash+1:]
			if ns != "openai" {
				continue
			}
			s = base
		}
		if strings.HasPrefix(s, "gpt-oss-") {
			continue
		}
		if strings.HasPrefix(s, "gpt-5") || strings.HasPrefix(s, "gpt-6") {
			return true
		}
	}
	return false
}

// IsAnthropicClaudeModel reports whether any candidate model identifier names
// an Anthropic Claude family route (e.g. "anthropic/claude-sonnet-4-5" or
// "claude-opus-4-6"). Used to preserve Anthropic-native request extensions such
// as cache_control breakpoints and thinking/redacted_thinking blocks while
// keeping OpenAI-compatible upstreams free of unknown fields.
func IsAnthropicClaudeModel(ids ...string) bool {
	for _, raw := range ids {
		s := strings.ToLower(strings.TrimSpace(StripMalibuModelPrefix(raw)))
		if s == "" {
			continue
		}
		if slash := strings.IndexByte(s, '/'); slash >= 0 {
			ns := s[:slash]
			base := s[slash+1:]
			if ns == "anthropic" && strings.HasPrefix(base, "claude") {
				return true
			}
			continue
		}
		if strings.HasPrefix(s, "claude-") || s == "claude" {
			return true
		}
	}
	return false
}

// IsOpenAICustomToolModel reports whether any candidate model identifier names
// a GPT-5/6+ family route that supports native ChatCompletionCustomTool items
// by default. Routes whose live upstream rejects type="custom" (such as
// openai/gpt-6.2-astra) are excluded so gateway defaults match the verified
// catalog and /v1/responses falls back to function-tool emulation.
func IsOpenAICustomToolModel(ids ...string) bool {
	for _, raw := range ids {
		s := StripMalibuModelPrefix(raw)
		if s == "openai/gpt-6.2-astra" || s == "gpt-6.2-astra" {
			return false
		}
	}
	return IsOpenAIGPT5Or6Model(ids...)
}

// IsLogprobsModel reports whether any candidate model identifier supports
// OpenAI chat logprobs/top_logprobs passthrough by default.
func IsLogprobsModel(ids ...string) bool {
	for _, raw := range ids {
		switch StripMalibuModelPrefix(raw) {
		case "deepseek/deepseek-v4.1-flash-1214-uncensored", "deepseek-v4.1-flash-1214-uncensored":
			return true
		}
	}
	return false
}

// RestrictiveReasoningEfforts returns the upstream-accepted effort levels for
// known models that reject standard client effort defaults (such as "medium"),
// or nil when no upstream restriction is known.
func RestrictiveReasoningEfforts(ids ...string) []string {
	for _, raw := range ids {
		s := StripMalibuModelPrefix(raw)
		norm := NormalizeModelKey(raw)
		for _, candidate := range []string{s, norm} {
			switch candidate {
			case "qwen/qwen-4-35b-a3b-uncensored", "qwen-4-35b-a3b-uncensored":
				return []string{"none", "low", "high", "xhigh", "max"}
			case "moonshotai/kimi-k3.1-pro-uncensored", "kimi-k3.1-pro-uncensored":
				return []string{"low", "high", "max"}
			case "deepseek/deepseek-v4.1-flash", "deepseek-v4.1-flash":
				return []string{"none", "low", "high", "max"}
			case "qwen/qwen3.8-27b", "qwen3.8-27b":
				return []string{"none", "low", "medium"}
			}
		}
	}
	return nil
}

func isDeepSeekV41Flash1214Model(ids ...string) bool {
	for _, raw := range ids {
		s := StripMalibuModelPrefix(raw)
		if strings.HasSuffix(s, "-free") {
			continue
		}
		norm := NormalizeModelKey(raw)
		for _, candidate := range []string{s, norm} {
			switch candidate {
			case "deepseek/deepseek-v4.1-flash-1214",
				"deepseek-v4.1-flash-1214",
				"deepseek/deepseek-v4.1-flash-1214-uncensored",
				"deepseek-v4.1-flash-1214-uncensored":
				return true
			}
		}
	}
	return false
}

// DefaultAdvertisedReasoningEfforts returns the supported reasoning_effort
// levels to advertise when a reasoning model has no explicit config override.
func DefaultAdvertisedReasoningEfforts(ids ...string) []string {
	if restricted := RestrictiveReasoningEfforts(ids...); len(restricted) > 0 {
		return restricted
	}
	if IsOpenAIGPT5Or6Model(ids...) {
		return []string{"none", "low", "medium", "high", "xhigh"}
	}
	if isDeepSeekV41Flash1214Model(ids...) {
		return []string{"none", "low", "medium", "high", "max"}
	}
	return []string{"low", "medium", "high"}
}

var catalogCreatedTimestamps = map[string]int64{
	"zai-org/glm-5.3-flash-uncensored":         1794182400,
	"zai-org/glm-5.3-flash":                    1794182400,
	"openuncensored/inkling-2-mini-uncensored": 1795478400,
	"thinkingmachines/inkling-2-mini":          1795478400,
	"deepseek/deepseek-v4-flash":               1785456000,
	"deepseek/deepseek-v4-flash-abliterated":   1796342400,
	"qwen3.6-35b-a3b":                          1794355200,
	"qwen3.8-27b":                              1794355200,
	"qwen3.8-27b-uncensored":                   1796342400,
}

// DefaultCatalogCreatedAt returns the catalog release unix timestamp for known
// public catalog models, or 0 if none is registered.
func DefaultCatalogCreatedAt(ids ...string) int64 {
	for _, raw := range ids {
		if ts, ok := catalogCreatedTimestamps[NormalizeModelKey(raw)]; ok {
			return ts
		}
	}
	return 0
}

var preferredReasoningEffortFallbacks = map[string]string{
	"none":    "low",
	"minimal": "low",
	"medium":  "high",
	"xhigh":   "high",
	"max":     "xhigh",
}

// NormalizeRoutedReasoningEffort validates and normalizes an incoming
// reasoning_effort string for the target routed model, returning (normalized,
// false) when raw is empty or not a recognized reasoning effort.
func NormalizeRoutedReasoningEffort(m RouterBackendModelConfig, raw string) (string, bool) {
	effort := strings.ToLower(strings.TrimSpace(raw))
	if effort == "" {
		return "", false
	}
	if len(m.ReasoningEffortMap) > 0 {
		keys := make([]string, 0, len(m.ReasoningEffortMap))
		for k := range m.ReasoningEffortMap {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if strings.ToLower(strings.TrimSpace(k)) == effort {
				target := strings.ToLower(strings.TrimSpace(m.ReasoningEffortMap[k]))
				if !ValidReasoningEffortValue(target) {
					return "", false
				}
				return target, true
			}
		}
	}
	if !ValidReasoningEffortValue(effort) {
		return "", false
	}
	allowed := m.SupportedReasoningEfforts
	if len(allowed) == 0 {
		ids := make([]string, 0, 2+len(m.Aliases))
		ids = append(ids, m.ID, m.UpstreamID)
		ids = append(ids, m.Aliases...)
		allowed = RestrictiveReasoningEfforts(ids...)
	}
	if len(allowed) == 0 {
		return effort, true
	}
	allowedSet := make(map[string]struct{}, len(allowed))
	normalizedAllowed := make([]string, 0, len(allowed))
	for _, a := range allowed {
		n := strings.ToLower(strings.TrimSpace(a))
		if n == "" || !ValidReasoningEffortValue(n) {
			continue
		}
		if _, exists := allowedSet[n]; !exists {
			allowedSet[n] = struct{}{}
			normalizedAllowed = append(normalizedAllowed, n)
		}
	}
	if len(normalizedAllowed) == 0 {
		return effort, true
	}
	if _, ok := allowedSet[effort]; ok {
		return effort, true
	}
	if preferred, ok := preferredReasoningEffortFallbacks[effort]; ok {
		if _, supported := allowedSet[preferred]; supported {
			return preferred, true
		}
	}
	if rank, ok := canonicalReasoningEffortRank[effort]; ok {
		for delta := 1; delta < len(CanonicalReasoningEffortOrder); delta++ {
			if up := rank + delta; up < len(CanonicalReasoningEffortOrder) {
				cand := CanonicalReasoningEffortOrder[up]
				if _, supported := allowedSet[cand]; supported {
					return cand, true
				}
			}
			if down := rank - delta; down >= 0 {
				cand := CanonicalReasoningEffortOrder[down]
				if _, supported := allowedSet[cand]; supported {
					return cand, true
				}
			}
		}
	}
	return normalizedAllowed[0], true
}

// ParseReasoningEffortAlias splits an explicit reasoning-effort suffix
// ("-<effort>", where effort is in CanonicalReasoningEffortOrder) off rawModel.
// Reserved pool IDs and degenerate prefixes ending with '/' return ("", "", false).
func ParseReasoningEffortAlias(rawModel string) (baseModel string, effort string, ok bool) {
	trimmed := strings.TrimSpace(rawModel)
	if trimmed == "" || IsPoolModelID(trimmed) {
		return "", "", false
	}
	idx := strings.LastIndexByte(trimmed, '-')
	if idx <= 0 || idx >= len(trimmed)-1 {
		return "", "", false
	}
	prefix := trimmed[:idx]
	if prefix == "" || strings.TrimSpace(prefix) != prefix || strings.HasSuffix(prefix, "/") {
		return "", "", false
	}
	rawSuffix := trimmed[idx+1:]
	if strings.TrimSpace(rawSuffix) != rawSuffix {
		return "", "", false
	}
	suffix := strings.ToLower(rawSuffix)
	if !ValidReasoningEffortValue(suffix) {
		return "", "", false
	}
	return prefix, suffix, true
}

// ModelSupportsReasoningEffortAlias reports whether routed model m has
// reasoning enabled and accepts effort (either directly in
// EffectiveSupportedReasoningEfforts or as an explicit key in
// ReasoningEffortMap).
func ModelSupportsReasoningEffortAlias(m RouterBackendModelConfig, effort string) bool {
	if !m.Reasoning {
		return false
	}
	eff := strings.ToLower(strings.TrimSpace(effort))
	if !ValidReasoningEffortValue(eff) {
		return false
	}
	for _, supported := range m.EffectiveSupportedReasoningEfforts() {
		if strings.ToLower(strings.TrimSpace(supported)) == eff {
			return true
		}
	}
	for k := range m.ReasoningEffortMap {
		if strings.ToLower(strings.TrimSpace(k)) == eff {
			return true
		}
	}
	return false
}
