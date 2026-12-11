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
// for model (including clean public model IDs), excluding case-insensitive
// duplicates of model itself.
func ModelAliases(model string, extraCandidates ...string) []string {
	return modelAliases(model, true, extraCandidates...)
}

// ModelAliasesWithoutPublicIDs returns sorted unique legacy canonical
// equivalents and aliases for model without injecting clean public model IDs
// (#117). Used when features.public_model_ids_enabled is false so GET /v1/models
// restores its exact pre-flip output.
func ModelAliasesWithoutPublicIDs(model string, extraCandidates ...string) []string {
	return modelAliases(model, false, extraCandidates...)
}

func modelAliases(model string, includePublicIDs bool, extraCandidates ...string) []string {
	model = strings.TrimSpace(model)
	if model == "" {
		return nil
	}
	normalize := NormalizeModelKeyWithoutPublicIDs
	if includePublicIDs {
		normalize = NormalizeModelKey
	}
	normalized := normalize(model)
	candidates := map[string]struct{}{
		normalized: {},
	}
	if slash := strings.LastIndexByte(normalized, '/'); slash >= 0 {
		candidates[normalized[slash+1:]] = struct{}{}
	}
	if includePublicIDs {
		if publicID := PublicModelIDFor(model); publicID != "" {
			candidates[publicID] = struct{}{}
		}
	}
	for alias, canonical := range exactModelKeyAliases {
		candidates[alias] = struct{}{}
		candidates[canonical] = struct{}{}
	}
	if includePublicIDs {
		for publicID, canonical := range publicModelIDs {
			candidates[publicID] = struct{}{}
			candidates[canonical] = struct{}{}
		}
	}
	for _, extra := range extraCandidates {
		if trimmed := strings.TrimSpace(extra); trimmed != "" {
			candidates[trimmed] = struct{}{}
		}
	}
	out := make([]string, 0, len(candidates))
	for alias := range candidates {
		if alias != "" && !strings.EqualFold(alias, model) && normalize(alias) == normalized {
			out = append(out, alias)
		}
	}
	sort.Strings(out)
	return out
}
