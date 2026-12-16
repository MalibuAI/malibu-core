package buyer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseMLXQuantization_ValidFormats(t *testing.T) {
	t.Parallel()
	cases := []struct {
		quant  string
		family string
		bits   float64
	}{
		{"4bit", "bit", 4.0},
		{"8bit", "bit", 8.0},
		{"2bit", "bit", 2.0},
		{"1.58bit", "bit", 1.58},
		{"bf16", "bf16", 16.0},
		{"fp16", "fp16", 16.0},
		{"fp8", "fp8", 8.0},
		{"mxfp8", "mxfp8", 8.0},
		{"mxfp4", "mxfp4", 4.0},
		{"nvfp4", "nvfp4", 4.0},
		{"MXFP4-Q8", "mxfp4", 4.0},
		{"affine-4bit-g64", "affine", 4.0},
		{"affine-8bit-g128", "affine", 8.0},
		{"q4_0", "q", 4.0},
		{"q8_0", "q", 8.0},
		{"mxfp4-experts-mxfp8-attention-g32", "mxfp4", 4.0},
		{"oq4e-mixed-4-8bit-g64", "oq", 4.0},
		{"oq4e-mixed-4-5-6-8bit-g64", "oq", 4.0},
		{"oq4e-nvfp4-experts-affine4-affine8-mixed", "oq", 4.0},
		{"oq3e-affine3-g64-mxfp8-mixed", "oq", 3.0},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.quant, func(t *testing.T) {
			t.Parallel()
			got, err := parseMLXQuantization("test", tc.quant)
			if err != nil {
				t.Fatalf("parseMLXQuantization(%q) unexpected error: %v", tc.quant, err)
			}
			if got.family != tc.family || got.effectiveBits != tc.bits {
				t.Fatalf("parseMLXQuantization(%q) = (%q, %v), want (%q, %v)", tc.quant, got.family, got.effectiveBits, tc.family, tc.bits)
			}
		})
	}
}

func TestParseMLXQuantization_RejectsMalformed(t *testing.T) {
	t.Parallel()
	bad := []string{
		"",
		"   ",
		" 4bit",
		"4bit ",
		"0bit",
		"17bit",
		"fast-quant",
		"auto",
		"4bit;drop",
		"affine-4bit-g17",
		"oq4e-mixed-2-8bit-g64",
		"oq4e-unknown-g64",
		"oq4e-",
		"oq4e--g64",
	}
	for _, q := range bad {
		q := q
		t.Run("bad_"+q, func(t *testing.T) {
			t.Parallel()
			if _, err := parseMLXQuantization("test", q); err == nil {
				t.Fatalf("parseMLXQuantization(%q) succeeded, want error", q)
			}
		})
	}
}

func TestValidateMLXPrecisionFloors(t *testing.T) {
	t.Parallel()
	mkModel := func(primaryID string, quants map[string]string) map[string]catalogArtifactModel {
		arts := make(map[string]catalogArtifactEntry, len(quants))
		for id, q := range quants {
			arts[id] = catalogArtifactEntry{
				RuntimeFormat: artifactPrimaryFormat,
				Quantization:  q,
			}
		}
		return map[string]catalogArtifactModel{
			"org/test-model": {
				PrimaryArtifactID: primaryID,
				Artifacts:         arts,
			},
		}
	}

	t.Run("accepts passing multi-variant 4bit + 8bit", func(t *testing.T) {
		t.Parallel()
		if err := validateMLXPrecisionFloors(mkModel("mlx-4bit", map[string]string{
			"mlx-4bit": "4bit",
			"mlx-8bit": "8bit",
		})); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("accepts passing multi-variant 4bit + mxfp4 + bf16", func(t *testing.T) {
		t.Parallel()
		if err := validateMLXPrecisionFloors(mkModel("mlx-4bit", map[string]string{
			"mlx-4bit":  "4bit",
			"mlx-mxfp4": "mxfp4",
			"mlx-bf16":  "bf16",
		})); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("accepts isolated single-variant 2bit model", func(t *testing.T) {
		t.Parallel()
		if err := validateMLXPrecisionFloors(mkModel("mlx-2bit", map[string]string{
			"mlx-2bit": "2bit",
		})); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("rejects 2bit variant targeting 4bit canonical key", func(t *testing.T) {
		t.Parallel()
		err := validateMLXPrecisionFloors(mkModel("mlx-4bit", map[string]string{
			"mlx-4bit": "4bit",
			"mlx-2bit": "2bit",
		}))
		if err == nil || !strings.Contains(err.Error(), "below the precision floor (4-bit)") {
			t.Fatalf("got err=%v, want precision floor rejection", err)
		}
	})

	t.Run("rejects 3bit oq3e variant targeting 4bit canonical key", func(t *testing.T) {
		t.Parallel()
		err := validateMLXPrecisionFloors(mkModel("mlx-4bit", map[string]string{
			"mlx-4bit": "4bit",
			"mlx-oq3e": "oq3e-affine3-g64-mxfp8-mixed",
		}))
		if err == nil || !strings.Contains(err.Error(), "below the precision floor (4-bit)") {
			t.Fatalf("got err=%v, want precision floor rejection", err)
		}
	})

	t.Run("rejects 4bit variant targeting 8bit primary canonical key", func(t *testing.T) {
		t.Parallel()
		err := validateMLXPrecisionFloors(mkModel("mlx-8bit", map[string]string{
			"mlx-8bit": "8bit",
			"mlx-4bit": "4bit",
		}))
		if err == nil || !strings.Contains(err.Error(), "below the precision floor (8-bit)") {
			t.Fatalf("got err=%v, want 8-bit floor rejection", err)
		}
	})

	t.Run("rejects 3bit primary pooled with 4bit secondary", func(t *testing.T) {
		t.Parallel()
		err := validateMLXPrecisionFloors(mkModel("mlx-3bit", map[string]string{
			"mlx-3bit": "3bit",
			"mlx-4bit": "4bit",
		}))
		if err == nil || !strings.Contains(err.Error(), "below the precision floor (4-bit)") {
			t.Fatalf("got err=%v, want 4-bit floor rejection", err)
		}
	})

	t.Run("rejects malformed quantization even on single-variant model", func(t *testing.T) {
		t.Parallel()
		err := validateMLXPrecisionFloors(mkModel("mlx-custom", map[string]string{
			"mlx-custom": "super-fast-quant",
		}))
		if err == nil || !strings.Contains(err.Error(), "unsupported or malformed MLX quantization") {
			t.Fatalf("got err=%v, want malformed quantization rejection", err)
		}
	})
}

func TestValidateCatalogArtifactsFeed_CommittedFeedPassesMLXFloor(t *testing.T) {
	t.Parallel()
	for _, rel := range []string{
		filepath.Join("..", "..", "..", "catalog", "autotune", "autotune-artifacts.json"),
		filepath.Join("..", "..", "..", "catalog", "static", "autotune-artifacts.json"),
	} {
		raw, err := os.ReadFile(rel)
		if err != nil {
			t.Fatalf("read committed %s: %v", rel, err)
		}
		if _, err := validateCatalogArtifactsFeed(raw, "catalog_artifacts"); err != nil {
			t.Fatalf("committed %s failed validation (including MLX precision floor and uncensored weight separation): %v", rel, err)
		}
	}
}
