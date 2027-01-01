package buyer

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
)

// TestDistRoutedRateCardIsPriceNeutralHandoff: the tracked coordinator.yaml's
// billing.routed_rate_card passes the boot and SIGHUP checks against the
// shipped signed feeds, every routed row that overlaps rewards.rate_card is
// identical to it, and the effective rate table (RateTableDigest) is the same
// with and without the overlapping routed rows, so they change no price.
//
// Rows priced only in billing.routed_rate_card (no rewards.rate_card row:
// moved out of the signed card, or routed-only from the start) add a price
// instead of handing one off, so they are left out of the digest comparison.
//
// routedOnlyRows pins those rows: they have no signed or rewards row, so
// deleting one from the routed card would leave the model unpriced (routed
// admission refuses it; other lookups fall to default).
var routedOnlyRows = map[string]bool{
	"anthropic/claude-fable-5.1":                   true,
	"anthropic/claude-fable-5.2":                   true,
	"anthropic/claude-opus-5.5":                    true,
	"anthropic/claude-sonnet-5":                    true,
	"anthropic/claude-sonnet-5.5":                  true,
	"deepseek-v4.1-flash-1214-uncensored-fast":     true,
	"deepseek-v4.1-flash-1214-uncensored-tee":      true,
	"deepseek/deepseek-v4-pro":                     true,
	"deepseek/deepseek-v4-pro-0813":                true,
	"deepseek/deepseek-v4.1-flash":                 true,
	"deepseek/deepseek-v4.1-flash-1214":            true,
	"deepseek/deepseek-v4.1-flash-1214-uncensored": true,
	"deepseek/deepseek-v4.1-flash-uncensored":      true,
	"deepseek/deepseek-v4.1-flash-uncensored-tee":  true,
	"gemini-4-argon":                               true,
	"gemini-4-carbon":                              true,
	"gemini-4-hydrogen":                            true,
	"gemini-4-neon":                                true,
	"gpt-5.6-sol":                                  true,
	"gpt-6-astra":                                  true,
	"gpt-6-luna":                                   true,
	"gpt-6.1-sol":                                  true,
	"gpt-6.2-astra":                                true,
	"gpt-6.3-astra":                                true,
	"gpt-6.2-sol":                                  true,
	"moonshotai/kimi-k3":                           true,
	"moonshotai/kimi-k3.1-pro":                     true,
	"moonshotai/kimi-k3.1-pro-highspeed":           true,
	"moonshotai/kimi-k3.1-pro-uncensored":          true,
	"qwen-4-35b-a3b-uncensored":                    true,
	"tencent/hy4.1-flash":                          true,
	"x-ai/grok-4.7":                                true,
	"xiaomi/mimo-v2.6-pro":                         true,
	"z-ai/glm-5.2":                                 true,
	"z-ai/glm-5.3":                                 true,
	"z-ai/glm-5.3-flashx":                          true,
	"z-ai/glm-5.4":                                 true,
	"zai-org/glm-5.3-uncensored":                   true,
	"zai-org/glm-5.4-uncensored":                   true,
}

func TestDistRoutedRateCardIsPriceNeutralHandoff(t *testing.T) {
	raw, err := os.ReadFile("../../dist/coordinator.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Rewards struct {
			RateCard map[string]config.RateCardEntry `yaml:"rate_card"`
		} `yaml:"rewards"`
		Billing struct {
			RoutedRateCard config.RoutedRateCard `yaml:"routed_rate_card"`
		} `yaml:"billing"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Billing.RoutedRateCard) == 0 {
		t.Skip("dist/coordinator.yaml carries no billing.routed_rate_card")
	}
	for key, routed := range doc.Billing.RoutedRateCard {
		if signed, ok := doc.Rewards.RateCard[key]; ok && !config.RoutedRateCardEntryIdentical(routed, signed) {
			t.Fatalf("routed row %s differs from its rewards.rate_card row: %+v vs %+v", key, routed, signed)
		}
	}
	read := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join("../../../catalog/static", name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	feeds := AutotuneFeeds{
		RateCardJSON:           read("rate-card.json"),
		RateCardSig:            read("rate-card.json.sig"),
		AutotuneCandidatesJSON: read("autotune-candidates.json"),
		AutotuneCandidatesSig:  read("autotune-candidates.json.sig"),
	}
	if err := ValidateRoutedRateCardAgainstFeeds(feeds, doc.Billing.RoutedRateCard, doc.Rewards.RateCard); err != nil {
		t.Fatalf("boot/SIGHUP check refuses the tracked routed card: %v", err)
	}
	handoff := make(config.RoutedRateCard, len(doc.Billing.RoutedRateCard))
	gotRoutedOnly := map[string]bool{}
	for key, routed := range doc.Billing.RoutedRateCard {
		if _, ok := doc.Rewards.RateCard[key]; ok {
			handoff[key] = routed
		} else {
			gotRoutedOnly[key] = true
		}
	}
	for key := range routedOnlyRows {
		if !gotRoutedOnly[key] {
			t.Fatalf("routed-only row %s is missing from billing.routed_rate_card (or regained a rewards row); its model would be unpriced", key)
		}
	}
	for key := range gotRoutedOnly {
		if !routedOnlyRows[key] {
			t.Fatalf("billing.routed_rate_card row %s has no rewards row; add it to routedOnlyRows", key)
		}
	}
	rewards := billing.RewardsConfig{RateCard: doc.Rewards.RateCard}
	before, err := billing.RateTableDigest(rewards)
	if err != nil {
		t.Fatal(err)
	}
	after, err := billing.RateTableDigest(billing.EffectiveRewardsConfig(rewards, handoff))
	if err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatalf("installing the routed card changes the effective rate table: %s -> %s", before, after)
	}
}
