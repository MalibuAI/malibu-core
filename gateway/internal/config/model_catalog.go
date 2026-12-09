package config

import "strings"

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

// ValidReasoningFieldValue reports whether field names an allowed assistant
// reasoning output property.
func ValidReasoningFieldValue(field string) bool {
	switch strings.TrimSpace(field) {
	case "", "reasoning_content", "reasoning":
		return true
	default:
		return false
	}
}

// IsOpenAICustomToolModel reports whether any candidate model identifier names
// a GPT-5/6+ family route that supports native ChatCompletionCustomTool items.
func IsOpenAICustomToolModel(ids ...string) bool {
	for _, raw := range ids {
		s := strings.ToLower(strings.TrimSpace(raw))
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

// RestrictiveReasoningEfforts returns the upstream-accepted effort levels for
// known models that reject standard client effort defaults (such as "medium"),
// or nil when no upstream restriction is known.
func RestrictiveReasoningEfforts(ids ...string) []string {
	for _, raw := range ids {
		s := strings.ToLower(strings.TrimSpace(raw))
		norm := NormalizeModelKey(raw)
		for _, candidate := range []string{s, norm} {
			switch {
			case candidate == "qwen/qwen-4-35b-a3b-uncensored" || candidate == "qwen-4-35b-a3b-uncensored":
				return []string{"none", "low", "high", "xhigh", "max"}
			case candidate == "moonshotai/kimi-k3.1-pro-uncensored" || candidate == "kimi-k3.1-pro-uncensored":
				return []string{"low", "high", "max"}
			}
		}
	}
	return nil
}

// DefaultAdvertisedReasoningEfforts returns the supported reasoning_effort
// levels to advertise when a reasoning model has no explicit config override.
func DefaultAdvertisedReasoningEfforts(ids ...string) []string {
	if restricted := RestrictiveReasoningEfforts(ids...); len(restricted) > 0 {
		return restricted
	}
	if IsOpenAICustomToolModel(ids...) {
		return []string{"none", "low", "medium", "high", "xhigh"}
	}
	return []string{"low", "medium", "high"}
}

// DefaultCatalogCreatedAt returns a known catalog release unix timestamp for
// built-in catalog models, or 0 if none is registered.
func DefaultCatalogCreatedAt(ids ...string) int64 {
	for _, raw := range ids {
		switch NormalizeModelKey(raw) {
		case "zai-org/glm-5.3-flash-uncensored":
			return 1794182400
		case "openuncensored/inkling-2-mini-uncensored":
			return 1795478400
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

// NormalizeRoutedReasoningEffort rewrites an incoming reasoning_effort value to
// one supported by the target routed model when configured or known-restricted,
// preserving standard values on unrestricted routes.
func NormalizeRoutedReasoningEffort(m RouterBackendModelConfig, raw string) string {
	effort := strings.ToLower(strings.TrimSpace(raw))
	if effort == "" {
		return ""
	}
	for k, v := range m.ReasoningEffortMap {
		if strings.ToLower(strings.TrimSpace(k)) == effort {
			if target := strings.ToLower(strings.TrimSpace(v)); target != "" {
				return target
			}
		}
	}
	allowed := m.SupportedReasoningEfforts
	if len(allowed) == 0 {
		ids := make([]string, 0, 2+len(m.Aliases))
		ids = append(ids, m.ID, m.UpstreamID)
		ids = append(ids, m.Aliases...)
		allowed = RestrictiveReasoningEfforts(ids...)
	}
	if len(allowed) == 0 {
		return effort
	}
	allowedSet := make(map[string]struct{}, len(allowed))
	normalizedAllowed := make([]string, 0, len(allowed))
	for _, a := range allowed {
		n := strings.ToLower(strings.TrimSpace(a))
		if n == "" {
			continue
		}
		if _, exists := allowedSet[n]; !exists {
			allowedSet[n] = struct{}{}
			normalizedAllowed = append(normalizedAllowed, n)
		}
	}
	if len(normalizedAllowed) == 0 {
		return effort
	}
	if _, ok := allowedSet[effort]; ok {
		return effort
	}
	if preferred, ok := preferredReasoningEffortFallbacks[effort]; ok {
		if _, supported := allowedSet[preferred]; supported {
			return preferred
		}
	}
	if rank, ok := canonicalReasoningEffortRank[effort]; ok {
		for delta := 1; delta < len(CanonicalReasoningEffortOrder); delta++ {
			if up := rank + delta; up < len(CanonicalReasoningEffortOrder) {
				cand := CanonicalReasoningEffortOrder[up]
				if _, supported := allowedSet[cand]; supported {
					return cand
				}
			}
			if down := rank - delta; down >= 0 {
				cand := CanonicalReasoningEffortOrder[down]
				if _, supported := allowedSet[cand]; supported {
					return cand
				}
			}
		}
	}
	return normalizedAllowed[0]
}
