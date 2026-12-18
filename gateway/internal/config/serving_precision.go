package config

// ServingPrecision is a model's declared serving precision, compiled from the
// catalog's [serving] table (catalog/models/**/*.toml) by model-verify. It is
// upstream-declared, not measured, and carries no upstream identifiers.
type ServingPrecision struct {
	// Quantization is a format, "unknown", or "mixed" when serving legs disagree.
	Quantization string
	// Quantizations lists the distinct values; set only when Quantization is "mixed".
	Quantizations []string
	// PrecisionSource is "declared", "published_weights", or "unknown".
	PrecisionSource string
}

// ServingPrecisionFor returns the catalog serving precision for model (any
// accepted spelling: catalog id, alias, or compiled public ID), or false when
// its catalog TOML has no [serving] table. Pool-scoped IDs never match.
func ServingPrecisionFor(model string) (ServingPrecision, bool) {
	if IsPoolModelID(model) {
		return ServingPrecision{}, false
	}
	sp, ok := servingPrecisions[NormalizeModelKey(model)]
	if !ok {
		return ServingPrecision{}, false
	}
	sp.Quantizations = append([]string(nil), sp.Quantizations...)
	return sp, true
}
