package routing

import (
	"strings"

	"github.com/augstar/macprovider-coordinator/internal/pool"
)

const (
	quantPrecisionFP16    = 1.00
	quantPrecisionFP8     = 0.85
	quantPrecision6Bit    = 0.70
	quantPrecision5Bit    = 0.60
	quantPrecision4Bit    = 0.50
	quantPrecision3Bit    = 0.35
	quantPrecision2Bit    = 0.25
	quantPrecisionDefault = 0.50
)

// QuantizationPrecisionRank returns a normalized precision weight in (0, 1]
// derived from the provider's artifact ID (when bound) or served model ID.
// Used by ObjectiveAccurate so higher-precision artifacts (BF16/FP16/FP8/8-bit)
// outrank aggressively quantized ones (4-bit/3-bit/2-bit) at equal parameter
// count. Unknown/unspecified models receive a neutral 0.50 default.
func QuantizationPrecisionRank(p pool.Provider) float64 {
	if p.ArtifactIdentity != nil && p.ArtifactIdentity.Member.ArtifactID != "" {
		if rank, ok := parseQuantizationPrecision(p.ArtifactIdentity.Member.ArtifactID); ok {
			return rank
		}
	}
	if rank, ok := parseQuantizationPrecision(p.ModelID); ok {
		return rank
	}
	return quantPrecisionDefault
}

func parseQuantizationPrecision(raw string) (float64, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return 0, false
	}
	tokens := strings.FieldsFunc(s, func(r rune) bool {
		return r == '/' || r == '-' || r == '_' || r == '.' || r == ':' || r == ' '
	})
	best := 0.0
	found := false
	// When an artifact name carries both a base precision and a quantized
	// target (e.g. "model-fp16-to-4bit"), the conservative lower precision
	// reflects the served weights.
	record := func(v float64) {
		if !found || v < best {
			best = v
			found = true
		}
	}
	for _, tok := range tokens {
		switch {
		case tok == "bf16" || tok == "fp16" || tok == "f16" || tok == "fp32" || tok == "f32" || tok == "16bit" || tok == "bfloat16" || tok == "float16":
			record(quantPrecisionFP16)
		case tok == "fp8" || tok == "8bit" || tok == "int8" || tok == "mxfp8" || tok == "q8" || strings.HasPrefix(tok, "q8_"):
			record(quantPrecisionFP8)
		case tok == "6bit" || tok == "q6" || strings.HasPrefix(tok, "q6_"):
			record(quantPrecision6Bit)
		case tok == "5bit" || tok == "q5" || strings.HasPrefix(tok, "q5_"):
			record(quantPrecision5Bit)
		case tok == "4bit" || tok == "int4" || tok == "fp4" || tok == "nf4" || tok == "mxfp4" || tok == "awq" || tok == "gptq" ||
			tok == "q4" || strings.HasPrefix(tok, "q4_") || tok == "oq4" || tok == "oq4e" || tok == "iq4" || strings.HasPrefix(tok, "iq4_"):
			record(quantPrecision4Bit)
		case tok == "3bit" || tok == "q3" || strings.HasPrefix(tok, "q3_") || tok == "iq3" || strings.HasPrefix(tok, "iq3_"):
			record(quantPrecision3Bit)
		case tok == "2bit" || tok == "q2" || strings.HasPrefix(tok, "q2_") || tok == "iq2" || strings.HasPrefix(tok, "iq2_") || tok == "iq1" || strings.HasPrefix(tok, "iq1_"):
			record(quantPrecision2Bit)
		}
	}
	return best, found
}
