package onboarding

import (
	"regexp"
	"strings"
)

var (
	appleSiliconChipRE = regexp.MustCompile(`(?i)\bapple\s+m([1-9])\s*(ultra|max|pro)?\b`)
	// verifiedNVIDIAChipSKURE matches canonical NVIDIA SKUs without echoing
	// hostnames or arbitrary strings. Shared across ws admission and genesis
	// leaderboard sanitization (ADR-002).
	verifiedNVIDIAChipSKURE = regexp.MustCompile(`(?i)\b(?:rtx\s*(?:pro\s*)?\d{4}(?:\s*(?:ti|super|ada))?|l40s?|l4|a100|a40|a10|a6000|h200|h100|b200|b100|gh200|gb200|t4)\b`)
)

// ParseAppleSiliconChip reports whether chipNormalized names an Apple Silicon
// chip, returning the parsed generation digit and optional variant when present.
func ParseAppleSiliconChip(chipNormalized string) (gen, variant string, ok bool) {
	trimmed := strings.TrimSpace(chipNormalized)
	if trimmed == "" {
		return "", "", false
	}
	if m := appleSiliconChipRE.FindStringSubmatch(trimmed); len(m) >= 2 {
		if len(m) >= 3 {
			return m[1], strings.TrimSpace(m[2]), true
		}
		return m[1], "", true
	}
	lower := strings.ToLower(trimmed)
	if strings.Contains(lower, "apple silicon") || strings.Contains(lower, "apple m") {
		return "", "", true
	}
	return "", "", false
}

// ExtractVerifiedNVIDIASKU extracts a canonical NVIDIA GPU SKU substring
// (for example "rtx 4090" or "h100") from a verified chip string.
func ExtractVerifiedNVIDIASKU(chipNormalized string) string {
	return verifiedNVIDIAChipSKURE.FindString(strings.TrimSpace(chipNormalized))
}

// IsVerifiedNVIDIAHardwareChip reports whether a coordinator-verified
// chip_normalized string identifies an NVIDIA GPU and not Apple Silicon.
func IsVerifiedNVIDIAHardwareChip(chipNormalized string) bool {
	lower := strings.ToLower(strings.TrimSpace(chipNormalized))
	if lower == "" {
		return false
	}
	if _, _, isApple := ParseAppleSiliconChip(lower); isApple {
		return false
	}
	return strings.Contains(lower, "nvidia") ||
		strings.Contains(lower, "geforce") ||
		strings.Contains(lower, "quadro") ||
		strings.Contains(lower, "tesla") ||
		verifiedNVIDIAChipSKURE.MatchString(lower)
}
