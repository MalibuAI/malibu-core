package buyer

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

const (
	mlxMinMultiVariantFloorBits = 4.0
	mlxMaxEffectiveBits         = 16.0
)

type parsedMLXQuantization struct {
	raw           string
	normalized    string
	family        string
	effectiveBits float64
}

var (
	mlxQuantValidCharsPattern    = regexp.MustCompile(`^[a-z0-9._-]+$`)
	mlxQuantIntBitPattern        = regexp.MustCompile(`^([1-9]|1[0-6])bit$`)
	mlxQuantDecBitPattern        = regexp.MustCompile(`^([1-9]\.[0-9]{1,2})bit$`)
	mlxQuantQFormatPattern       = regexp.MustCompile(`^q([1-9]|1[0-6])(?:_[a-z0-9]+)?$`)
	mlxQuantAffinePattern        = regexp.MustCompile(`^affine-?([1-9]|1[0-6])(?:bit)?(?:-g(32|64|128|256))?$`)
	mlxQuantMXFP4ExpertsPattern  = regexp.MustCompile(`^mxfp4-experts-mxfp8-attention(?:-g(32|64|128|256))?$`)
	mlxQuantOQPattern            = regexp.MustCompile(`^oq([1-9]|1[0-6])e-([a-z0-9-]+)$`)
	mlxQuantOQAffineTokenPattern = regexp.MustCompile(`^affine([1-9]|1[0-6])$`)
	mlxQuantOQBitTokenPattern    = regexp.MustCompile(`^([1-9]|1[0-6])(?:bit)?$`)

	mlxExactQuantFormats = map[string]struct {
		family string
		bits   float64
	}{
		"bf16":     {family: "bf16", bits: 16.0},
		"fp16":     {family: "fp16", bits: 16.0},
		"f16":      {family: "fp16", bits: 16.0},
		"fp8":      {family: "fp8", bits: 8.0},
		"f8":       {family: "fp8", bits: 8.0},
		"e4m3":     {family: "fp8", bits: 8.0},
		"e5m2":     {family: "fp8", bits: 8.0},
		"mxfp8":    {family: "mxfp8", bits: 8.0},
		"mxfp4":    {family: "mxfp4", bits: 4.0},
		"nvfp4":    {family: "nvfp4", bits: 4.0},
		"fp4":      {family: "fp4", bits: 4.0},
		"mxfp4-q8": {family: "mxfp4", bits: 4.0},
	}

	mlxOQStaticTokens = map[string]struct {
		hasBits bool
		bits    float64
	}{
		"mixed":     {},
		"experts":   {},
		"attention": {},
		"g32":       {},
		"g64":       {},
		"g128":      {},
		"g256":      {},
		"nvfp4":     {hasBits: true, bits: 4.0},
		"mxfp4":     {hasBits: true, bits: 4.0},
		"fp4":       {hasBits: true, bits: 4.0},
		"mxfp8":     {hasBits: true, bits: 8.0},
		"fp8":       {hasBits: true, bits: 8.0},
		"bf16":      {hasBits: true, bits: 16.0},
		"fp16":      {hasBits: true, bits: 16.0},
	}
)

// parseMLXQuantization deterministically parses an mlx_safetensors quantization
// descriptor into its canonical family and effective bit-width. Mirrors
// scripts/mlx_admission_gate.py parse_mlx_quantization so coordinator feed
// loading and catalog generation enforce identical precision-floor rules.
func parseMLXQuantization(label, quantization string) (parsedMLXQuantization, error) {
	if quantization == "" {
		return parsedMLXQuantization{}, fmt.Errorf("%s: quantization must be a non-empty string", label)
	}
	if quantization != strings.TrimSpace(quantization) {
		return parsedMLXQuantization{}, fmt.Errorf("%s: quantization %q must not have leading or trailing whitespace", label, quantization)
	}
	normalized := strings.ToLower(quantization)
	if !mlxQuantValidCharsPattern.MatchString(normalized) {
		return parsedMLXQuantization{}, fmt.Errorf("%s: malformed MLX quantization %q (must match ^[A-Za-z0-9._-]+$)", label, quantization)
	}

	if exact, ok := mlxExactQuantFormats[normalized]; ok {
		return parsedMLXQuantization{raw: quantization, normalized: normalized, family: exact.family, effectiveBits: exact.bits}, nil
	}
	if m := mlxQuantIntBitPattern.FindStringSubmatch(normalized); m != nil {
		bits, _ := strconv.Atoi(m[1])
		return parsedMLXQuantization{raw: quantization, normalized: normalized, family: "bit", effectiveBits: float64(bits)}, nil
	}
	if m := mlxQuantDecBitPattern.FindStringSubmatch(normalized); m != nil {
		bits, err := strconv.ParseFloat(m[1], 64)
		if err != nil || math.IsNaN(bits) || bits < 1.0 || bits > mlxMaxEffectiveBits {
			return parsedMLXQuantization{}, fmt.Errorf("%s: MLX quantization %q effective bits outside [1, %g]", label, quantization, mlxMaxEffectiveBits)
		}
		return parsedMLXQuantization{raw: quantization, normalized: normalized, family: "bit", effectiveBits: bits}, nil
	}
	if m := mlxQuantQFormatPattern.FindStringSubmatch(normalized); m != nil {
		bits, _ := strconv.Atoi(m[1])
		return parsedMLXQuantization{raw: quantization, normalized: normalized, family: "q", effectiveBits: float64(bits)}, nil
	}
	if m := mlxQuantAffinePattern.FindStringSubmatch(normalized); m != nil {
		bits, _ := strconv.Atoi(m[1])
		return parsedMLXQuantization{raw: quantization, normalized: normalized, family: "affine", effectiveBits: float64(bits)}, nil
	}
	if mlxQuantMXFP4ExpertsPattern.MatchString(normalized) {
		return parsedMLXQuantization{raw: quantization, normalized: normalized, family: "mxfp4", effectiveBits: 4.0}, nil
	}
	if m := mlxQuantOQPattern.FindStringSubmatch(normalized); m != nil {
		declaredInt, _ := strconv.Atoi(m[1])
		declaredBits := float64(declaredInt)
		tokens := strings.Split(m[2], "-")
		minComponentBits := declaredBits
		for _, tok := range tokens {
			if tok == "" {
				return parsedMLXQuantization{}, fmt.Errorf("%s: malformed OQ MLX quantization %q", label, quantization)
			}
			if staticTok, ok := mlxOQStaticTokens[tok]; ok {
				if staticTok.hasBits && staticTok.bits < minComponentBits {
					minComponentBits = staticTok.bits
				}
				continue
			}
			if am := mlxQuantOQAffineTokenPattern.FindStringSubmatch(tok); am != nil {
				b, _ := strconv.Atoi(am[1])
				if float64(b) < minComponentBits {
					minComponentBits = float64(b)
				}
				continue
			}
			if bm := mlxQuantOQBitTokenPattern.FindStringSubmatch(tok); bm != nil {
				b, _ := strconv.Atoi(bm[1])
				if float64(b) < minComponentBits {
					minComponentBits = float64(b)
				}
				continue
			}
			return parsedMLXQuantization{}, fmt.Errorf("%s: unrecognized token %q in OQ MLX quantization %q", label, tok, quantization)
		}
		if minComponentBits < declaredBits {
			return parsedMLXQuantization{}, fmt.Errorf("%s: OQ MLX quantization %q declares %g-bit but includes a lower %g-bit component", label, quantization, declaredBits, minComponentBits)
		}
		return parsedMLXQuantization{raw: quantization, normalized: normalized, family: "oq", effectiveBits: declaredBits}, nil
	}

	return parsedMLXQuantization{}, fmt.Errorf("%s: unsupported or malformed MLX quantization %q", label, quantization)
}

// validateMLXPrecisionFloors enforces deterministic quantization parsing for
// every mlx_safetensors artifact and rejects sub-floor MLX variants sharing a
// multi-variant canonical model key (#73).
func validateMLXPrecisionFloors(models map[string]catalogArtifactModel) error {
	for _, key := range sortedKeys(models) {
		model := models[key]
		parsed := make(map[string]parsedMLXQuantization)
		for _, artifactID := range sortedKeys(model.Artifacts) {
			entry := model.Artifacts[artifactID]
			if entry.RuntimeFormat != artifactPrimaryFormat {
				continue
			}
			label := fmt.Sprintf("model %q artifact %q", key, artifactID)
			pq, err := parseMLXQuantization(label, entry.Quantization)
			if err != nil {
				return err
			}
			parsed[artifactID] = pq
		}
		if len(parsed) <= 1 {
			continue
		}
		primary, ok := parsed[model.PrimaryArtifactID]
		if !ok {
			return fmt.Errorf("model %q primary_artifact_id %q is not an %s artifact", key, model.PrimaryArtifactID, artifactPrimaryFormat)
		}
		floorBits := math.Max(mlxMinMultiVariantFloorBits, primary.effectiveBits)
		for _, artifactID := range sortedKeys(parsed) {
			pq := parsed[artifactID]
			if pq.effectiveBits < floorBits {
				return fmt.Errorf(
					"model %q artifact %q: MLX quantization %q (effective %g-bit) is below the precision floor (%g-bit) for canonical model key %q; lower-precision checkpoints must use a separate canonical model key with distinct buyer pricing",
					key, artifactID, pq.raw, pq.effectiveBits, floorBits, key,
				)
			}
		}
	}
	return nil
}
