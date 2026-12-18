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
// with and without the routed card, so installing it changes no price.
//
// routedOnlyRows are rows priced only in billing.routed_rate_card (no
// rewards.rate_card row). They add a price instead of handing one off, so
// they are left out of the digest comparison; every other routed row must
// still be price neutral.
var routedOnlyRows = map[string]bool{
	"deepseek-v4.1-flash-1214-uncensored-tee": true,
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
	for key, routed := range doc.Billing.RoutedRateCard {
		if routedOnlyRows[key] {
			if _, ok := doc.Rewards.RateCard[key]; ok {
				t.Fatalf("routed-only row %s also has a rewards.rate_card row", key)
			}
			continue
		}
		handoff[key] = routed
	}
	for key := range routedOnlyRows {
		if _, ok := doc.Billing.RoutedRateCard[key]; !ok {
			t.Fatalf("routed-only row %s is not in billing.routed_rate_card; drop it from routedOnlyRows", key)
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
