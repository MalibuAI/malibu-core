package config

import (
	"sort"
	"strings"
)

// IsPoolModelID reports whether model targets the private pool/ namespace,
// checking both trimmed raw spelling and normalized key for defense in depth.
func IsPoolModelID(model string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(model))
	if strings.HasPrefix(trimmed, "pool/") {
		return true
	}
	if norm := NormalizeModelKey(trimmed); strings.HasPrefix(norm, "pool/") {
		return true
	}
	// Any "pool" path segment is reserved, matching the coordinator gate.
	for _, segment := range strings.Split(trimmed, "/") {
		if strings.TrimSpace(segment) == "pool" {
			return true
		}
	}
	return false
}

// ModelsEquivalent reports whether two model identifiers normalize to the same
// canonical key. Matches coordinator/internal/billing/formula.go semantics.
func ModelsEquivalent(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if strings.EqualFold(a, b) {
		return true
	}
	na := NormalizeModelKey(a)
	nb := NormalizeModelKey(b)
	return na != "" && na == nb
}

// ModelAliases returns sorted unique canonical equivalents and known aliases
// for model, excluding case-insensitive duplicates of model itself.
func ModelAliases(model string, extraCandidates ...string) []string {
	model = strings.TrimSpace(model)
	if model == "" {
		return nil
	}
	// Listing uses the legacy normalization: public IDs (#117) resolve but are
	// not advertised as aliases until GET /v1/models switches to them.
	normalized := NormalizeModelKeyWithoutPublicIDs(model)
	candidates := map[string]struct{}{
		normalized: {},
	}
	if slash := strings.LastIndexByte(normalized, '/'); slash >= 0 {
		candidates[normalized[slash+1:]] = struct{}{}
	}
	for alias, canonical := range exactModelKeyAliases {
		candidates[alias] = struct{}{}
		candidates[canonical] = struct{}{}
	}
	for _, extra := range extraCandidates {
		if trimmed := strings.TrimSpace(extra); trimmed != "" {
			candidates[trimmed] = struct{}{}
		}
	}
	out := make([]string, 0, len(candidates))
	for alias := range candidates {
		if alias != "" && !strings.EqualFold(alias, model) && modelsEquivalentWithoutPublicIDs(alias, model) {
			out = append(out, alias)
		}
	}
	sort.Strings(out)
	return out
}

func modelsEquivalentWithoutPublicIDs(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if strings.EqualFold(a, b) {
		return true
	}
	na := NormalizeModelKeyWithoutPublicIDs(a)
	return na != "" && na == NormalizeModelKeyWithoutPublicIDs(b)
}
