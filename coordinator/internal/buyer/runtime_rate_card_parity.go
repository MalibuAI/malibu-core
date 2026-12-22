package buyer

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
)

// ValidateRuntimeRateCardParity verifies that a signed/public rate-card feed,
// when one is served, cannot drift from the effective billing configuration that
// settlement will use. LoadAutotuneFeeds remains responsible for signature,
// sidecar, and cross-release validation; this helper compares already-loaded
// feed bytes with the overlay-effective runtime config.
func ValidateRuntimeRateCardParity(feeds AutotuneFeeds, rewards config.RewardsConfig, usdPerMillionCredits float64) error {
	if !feeds.rateCardEnabled() {
		return nil
	}
	var feed rateCardFeed
	if err := decodeStrictJSON(feeds.RateCardJSON, &feed); err != nil {
		return fmt.Errorf("runtime rate-card parity: malformed signed rate-card feed: %w", err)
	}
	if _, err := validateRateCardFeed(feeds.RateCardJSON, ""); err != nil {
		return fmt.Errorf("runtime rate-card parity: signed rate-card schema: %w", err)
	}
	if feed.USDPerMillionCredits == nil {
		return fmt.Errorf("runtime rate-card parity: signed rate-card missing usd_per_million_credits")
	}
	if !sameFloat64(*feed.USDPerMillionCredits, usdPerMillionCredits) {
		return fmt.Errorf("runtime rate-card parity: usd_per_million_credits signed=%s effective=%s", formatFloat(*feed.USDPerMillionCredits), formatFloat(usdPerMillionCredits))
	}

	providerShareBPS := billing.ParseShareBps(rewards.ProviderShare)
	globalMultiplierPPM := billing.ParseMultiplierPPM(rewards.GlobalMultiplier)
	expected := buildRecommendationRateCardRows(rewards)
	published := make(map[string]recommendationRateCardRow, len(feed.Rows))
	for key, row := range feed.Rows {
		published[key] = recommendationRateCardRow{
			PromptRatePerMtok:         *row.PromptRatePerMtok,
			PromptCacheHitRatePerMtok: *row.PromptCacheHitRatePerMtok,
			CompletionRatePerMtok:     *row.CompletionRatePerMtok,
			ProviderShareBPS:          *row.ProviderShareBPS,
			GlobalMultiplierPPM:       *row.GlobalMultiplierPPM,
		}
	}
	for _, key := range sortedRateCardKeys(published) {
		row := published[key]
		if row.ProviderShareBPS != providerShareBPS {
			return fmt.Errorf("runtime rate-card parity: %s.provider_share_bps signed=%d effective=%d", key, row.ProviderShareBPS, providerShareBPS)
		}
		if row.GlobalMultiplierPPM != globalMultiplierPPM {
			return fmt.Errorf("runtime rate-card parity: %s.global_multiplier_ppm signed=%d effective=%d", key, row.GlobalMultiplierPPM, globalMultiplierPPM)
		}
	}
	if err := compareRuntimeRateCardRows(published, expected); err != nil {
		return err
	}
	if err := validateRuntimeSettlementLookupRows(rewards, published, providerShareBPS, globalMultiplierPPM); err != nil {
		return err
	}
	if err := rejectRuntimeRateCardAliasDrift(rewards, expected, providerShareBPS, globalMultiplierPPM); err != nil {
		return err
	}
	return nil
}

func compareRuntimeRateCardRows(published, expected map[string]recommendationRateCardRow) error {
	for _, key := range sortedRateCardKeys(published) {
		want, ok := expected[key]
		if !ok {
			// The signed card keeps an exact alias's own row (gemma-4-26b-a4b-it,
			// #2530 5.2) for normalizers without the alias table; at its target's
			// rates it is not drift.
			if target, alias := billing.ExactModelKeyAlias(key); alias {
				if canonical, signed := published[target]; signed && canonical == published[key] && expected[target] == canonical {
					continue
				}
			}
			return fmt.Errorf("runtime rate-card parity: effective rewards.rate_card missing signed row %q", key)
		}
		if published[key] != want {
			return fmt.Errorf("runtime rate-card parity: row %q signed=%+v effective=%+v", key, published[key], want)
		}
	}
	for _, key := range sortedRateCardKeys(expected) {
		if _, ok := published[key]; !ok {
			return fmt.Errorf("runtime rate-card parity: effective rewards.rate_card has extra projected row %q", key)
		}
	}
	return nil
}

func validateRuntimeSettlementLookupRows(rewards config.RewardsConfig, published map[string]recommendationRateCardRow, providerShareBPS, globalMultiplierPPM int64) error {
	for _, key := range sortedRateCardKeys(published) {
		if key == "default" {
			continue
		}
		if _, ok := rewards.RateCard[key]; !ok {
			// An exact alias's signed row settles through its target row.
			if target, alias := billing.ExactModelKeyAlias(key); !alias || published[target] != published[key] {
				return fmt.Errorf("runtime rate-card parity: signed row %q has no exact settlement row", key)
			}
		}
		settlement := recommendationRateCardRowFromEntry(billing.RateFor(rewards.RateCard, key), providerShareBPS, globalMultiplierPPM)
		if settlement != published[key] {
			return fmt.Errorf("runtime rate-card parity: settlement lookup for signed row %q resolves %+v, signed %+v", key, settlement, published[key])
		}
	}
	return nil
}

func rejectRuntimeRateCardAliasDrift(rewards config.RewardsConfig, expected map[string]recommendationRateCardRow, providerShareBPS, globalMultiplierPPM int64) error {
	keys := make([]string, 0, len(rewards.RateCard))
	for key := range rewards.RateCard {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if key == "default" {
			continue
		}
		normalized := billing.NormalizeModelKey(key)
		if normalized == "" || normalized == key {
			continue
		}
		canonical, ok := expected[normalized]
		if !ok {
			return fmt.Errorf("runtime rate-card parity: exact alias %q normalizes to unsigned row %q", key, normalized)
		}
		alias := recommendationRateCardRowFromEntry(rewards.RateCard[key], providerShareBPS, globalMultiplierPPM)
		if alias != canonical {
			return fmt.Errorf("runtime rate-card parity: exact alias %q overrides signed row %q", key, normalized)
		}
	}
	return nil
}

func sortedRateCardKeys(rows map[string]recommendationRateCardRow) []string {
	keys := make([]string, 0, len(rows))
	for key := range rows {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func sameFloat64(a, b float64) bool {
	if math.IsNaN(a) || math.IsNaN(b) || math.IsInf(a, 0) || math.IsInf(b, 0) {
		return false
	}
	return a == b
}

func formatFloat(v float64) string { return fmt.Sprintf("%g", v) }

// ValidateRoutedRateCardAgainstFeeds fails closed if any key in
// billing.routed_rate_card is invalid or collides with rewards.rate_card,
// a native autotune-candidates.json model (or its exact alias), or a signed
// rate-card.json row.
//
// The one tolerated overlap is the first step of moving a routed model out of
// the signed card: a routed key k whose every colliding token comes only from
// rewards.rate_card[k] itself (and the signed row, at k or its projection key,
// that runtime parity ties to it),
// where the routed row is identical to rewards.rate_card[k] and k is not a
// native autotune-candidates.json model. rewards.rate_card wins in every
// lookup, so prices and the merged rate-table digest are unchanged.
func ValidateRoutedRateCardAgainstFeeds(feeds AutotuneFeeds, routed config.RoutedRateCard, rewardsRateCard map[string]config.RateCardEntry) error {
	if len(routed) == 0 {
		return nil
	}
	if err := routed.Validate(); err != nil {
		return err
	}

	const (
		srcCandidate = "candidate:"
		srcSigned    = "signed:"
		srcRewards   = "rewards:"
	)
	// nativeKeys maps every claimed token to ALL of its sources (kind-prefixed
	// key), so a tolerated overlap can never shadow a second claimant.
	nativeKeys := make(map[string]map[string]bool)
	claim := func(token, source string) {
		if token == "" || token == "default" {
			return
		}
		if nativeKeys[token] == nil {
			nativeKeys[token] = make(map[string]bool, 1)
		}
		nativeKeys[token][source] = true
	}
	addNative := func(token, source string) {
		token = strings.ToLower(strings.TrimSpace(token))
		if token == "" || token == "default" {
			return
		}
		claim(token, source)
		if norm := billing.NormalizeModelKey(token); norm != "" && norm != "default" {
			claim(norm, source)
		}
		if target, ok := billing.ExactModelKeyAlias(token); ok && target != "" && target != "default" {
			claim(target, source)
		}
		for _, alias := range billing.ModelAliases(token) {
			claim(alias, source)
		}
	}

	if feeds.autotuneCandidatesEnabled() {
		var catalog candidateCatalogFeed
		if err := decodeStrictJSON(feeds.AutotuneCandidatesJSON, &catalog); err != nil {
			return fmt.Errorf("routed rate-card parity: malformed autotune-candidates feed: %w", err)
		}
		for key, row := range catalog.Rows {
			addNative(key, srcCandidate+key)
			if row.ModelID != "" {
				addNative(row.ModelID, srcCandidate+key)
			}
		}
	}

	if feeds.rateCardEnabled() {
		var feed rateCardFeed
		if err := decodeStrictJSON(feeds.RateCardJSON, &feed); err != nil {
			return fmt.Errorf("routed rate-card parity: malformed signed rate-card feed: %w", err)
		}
		for key := range feed.Rows {
			addNative(key, srcSigned+key)
		}
	}

	for key := range rewardsRateCard {
		addNative(key, srcRewards+key)
	}

	keys := make([]string, 0, len(routed))
	for k := range routed {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		rewardsEntry, inRewards := rewardsRateCard[key]
		identical := inRewards && config.RoutedRateCardEntryIdentical(routed[key], rewardsEntry)
		// The signed row runtime parity ties to rewards.rate_card[key] is
		// published under its projection key (the normalized spelling).
		signedOwn := srcSigned + recommendationRateCardProjectionKey(key)
		check := func(token string) error {
			sources, ok := nativeKeys[token]
			if !ok {
				return nil
			}
			names := make([]string, 0, len(sources))
			tolerated := identical
			for src := range sources {
				names = append(names, src)
				if src != srcRewards+key && src != srcSigned+key && src != signedOwn {
					tolerated = false
				}
			}
			if tolerated {
				return nil
			}
			sort.Strings(names)
			first := names[0]
			for _, prefix := range []string{srcCandidate, srcSigned, srcRewards} {
				first = strings.TrimPrefix(first, prefix)
			}
			if inRewards && !identical {
				return fmt.Errorf("billing.routed_rate_card: key %q collides with native catalog model %q (an overlap with rewards.rate_card is allowed only when the rows are identical)", key, first)
			}
			return fmt.Errorf("billing.routed_rate_card: key %q collides with native catalog model %q", key, first)
		}
		tokens := []string{key}
		if norm := billing.NormalizeModelKey(key); norm != "" {
			tokens = append(tokens, norm)
		}
		if target, ok := billing.ExactModelKeyAlias(key); ok {
			tokens = append(tokens, target)
		}
		tokens = append(tokens, billing.ModelAliases(key)...)
		for _, token := range tokens {
			if err := check(token); err != nil {
				return err
			}
		}
	}
	return nil
}
