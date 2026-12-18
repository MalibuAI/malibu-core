package billing

import (
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

// goldenRateTableForPythonPort is shared with scripts/tests
// (test_catalog_pricing_lane.py GoRateTableDigestTests): catalog-release.py
// go_rate_table_sha256 must reproduce RateTableDigest byte for byte, because
// the pricing preflight compares the script's effective table digest with
// the coordinator dry-load's rate_table_sha256.
func goldenRateTableForPythonPort() RewardsConfig {
	entry := func(p, c, o int64) config.RateCardEntry {
		var e config.RateCardEntry
		e.PromptCreditsPerMtok = p
		e.SetPromptCacheHitCreditsPerMtok(c)
		e.CompletionCreditsPerMtok = o
		return e
	}
	return RewardsConfig{RateCard: map[string]config.RateCardEntry{
		"default":           entry(13500, 3375, 27000),
		"x-ai/grok-4.7":     entry(1790000, 450000, 5390000),
		"a<b&c>d":           entry(1, 0, 2),
		"z-ai/glm-5.3":      entry(550000, 90000, 2150000),
		"qwen3.8-27b":       entry(75000, 19000, 1420000),
		"routed-only-model": entry(0, 0, 0),
	}}
}

const goldenRateTableForPythonPortSHA256 = "3235e7fd0cf055327dcc453e3157788b3fdc53a788346f3f83a4fbcf5754a4f8"

func TestRateTableDigestMatchesPythonPortGolden(t *testing.T) {
	got, err := RateTableDigest(goldenRateTableForPythonPort())
	if err != nil {
		t.Fatal(err)
	}
	if got != goldenRateTableForPythonPortSHA256 {
		t.Fatalf("RateTableDigest=%s want %s (update scripts/tests GoRateTableDigestTests too)", got, goldenRateTableForPythonPortSHA256)
	}
}
