package config

import (
	"sort"
	"strings"
)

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
	candidates := map[string]struct{}{
		NormalizeModelKey(model): {},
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
		if alias != "" && !strings.EqualFold(alias, model) && ModelsEquivalent(alias, model) {
			out = append(out, alias)
		}
	}
	sort.Strings(out)
	return out
}
