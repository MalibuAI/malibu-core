package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// RoutedRateCard prices routed-only API models per million tokens under
// billing.routed_rate_card. Native Apple Silicon / NVIDIA pool models remain
// governed by rewards.rate_card and the signed rate-card.json feed.
// SIGHUP-reloadable.
type RoutedRateCard map[string]RateCardEntry

// Clone returns a shallow-safe copy of the routed rate card map.
func (c RoutedRateCard) Clone() RoutedRateCard {
	if len(c) == 0 {
		return nil
	}
	cp := make(RoutedRateCard, len(c))
	for k, v := range c {
		cp[k] = v
	}
	return cp
}

// Validate fails closed on any key or rate a lookup could misread.
func (c RoutedRateCard) Validate() error {
	keys := make([]string, 0, len(c))
	for k := range c {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, model := range keys {
		norm := strings.ToLower(strings.TrimSpace(model))
		if model == "" || model != norm || model == "default" || len(model) > 256 {
			return fmt.Errorf("billing.routed_rate_card: model key %q must be a lowercase, trimmed, non-default id", model)
		}
		if strings.HasPrefix(model, "malibu/") {
			return fmt.Errorf("billing.routed_rate_card: model key %q must not carry a malibu/ prefix", model)
		}
		entry := c[model]
		cacheRate := entry.EffectivePromptCacheHitCreditsPerMtok()
		if entry.PromptCreditsPerMtok < 0 || entry.CompletionCreditsPerMtok < 0 || cacheRate < 0 {
			return fmt.Errorf("billing.routed_rate_card.%s rates must be >= 0", model)
		}
		if cacheRate > entry.PromptCreditsPerMtok {
			return fmt.Errorf("billing.routed_rate_card.%s prompt_cache_hit_credits_per_mtok must be <= prompt_credits_per_mtok", model)
		}
	}
	return nil
}

// Digest returns the lowercase hex sha256 of the table's canonical JSON.
func (c RoutedRateCard) Digest() string {
	if c == nil {
		c = RoutedRateCard{}
	}
	b, err := json.Marshal(c)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// RoutedRateCardEntryIdentical reports whether a billing.routed_rate_card row
// and a rewards.rate_card row are the same row: all three rates equal and the
// cache-hit rate spelled (or omitted) the same way, so the merged rate table
// and its digest are byte-identical whichever side supplies the row.
func RoutedRateCardEntryIdentical(a, b RateCardEntry) bool {
	return a == b
}
