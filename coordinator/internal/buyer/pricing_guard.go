package buyer

import (
	"fmt"
	"math"
	"sort"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

// RateCardDeltaGuard bounds automated rate-card refreshes so an upstream
// pricing glitch or compromised online pricing key cannot inject extreme
// credit rates or wipe active models (issue #70).
type RateCardDeltaGuard struct {
	// MaxRelativeDelta caps |new - old| / old for every existing model rate
	// (e.g. 0.50 = max 50% move per refresh). Zero disables the relative check.
	MaxRelativeDelta float64
	// MinCreditsPerMtok enforces a positive floor on non-zero rates.
	MinCreditsPerMtok int64
	// MaxCreditsPerMtok enforces an upper ceiling on all rates.
	MaxCreditsPerMtok int64
	// AllowRemovedModels permits dropping a previously priced model row when
	// any guard bound is active. Default false fails closed on accidental wipes.
	AllowRemovedModels bool
}

// Active reports whether at least one circuit-breaker bound is enabled.
func (g RateCardDeltaGuard) Active() bool {
	return g.MaxRelativeDelta > 0 || g.MinCreditsPerMtok > 0 || g.MaxCreditsPerMtok > 0
}

// ValidateRateCardDelta evaluates the candidate rate-card table against the
// currently active table and configured bounds, failing closed on any breach.
func ValidateRateCardDelta(prev, next map[string]config.RateCardEntry, guard RateCardDeltaGuard) error {
	if !guard.Active() {
		return nil
	}
	if guard.MaxRelativeDelta < 0 || math.IsNaN(guard.MaxRelativeDelta) || math.IsInf(guard.MaxRelativeDelta, 0) {
		return fmt.Errorf("pricing_guard: max_relative_delta must be finite and >= 0")
	}
	if guard.MinCreditsPerMtok < 0 || guard.MaxCreditsPerMtok < 0 {
		return fmt.Errorf("pricing_guard: min/max credits_per_mtok must be >= 0")
	}
	if guard.MinCreditsPerMtok > 0 && guard.MaxCreditsPerMtok > 0 && guard.MinCreditsPerMtok > guard.MaxCreditsPerMtok {
		return fmt.Errorf("pricing_guard: min_credits_per_mtok (%d) > max_credits_per_mtok (%d)", guard.MinCreditsPerMtok, guard.MaxCreditsPerMtok)
	}
	if len(next) == 0 {
		return fmt.Errorf("pricing_guard: candidate rate card is empty")
	}

	nextKeys := make([]string, 0, len(next))
	for k := range next {
		nextKeys = append(nextKeys, k)
	}
	sort.Strings(nextKeys)

	for _, key := range nextKeys {
		entry := next[key]
		for _, field := range []struct {
			name string
			val  int64
		}{
			{"prompt_credits_per_mtok", entry.PromptCreditsPerMtok},
			{"prompt_cache_hit_credits_per_mtok", entry.EffectivePromptCacheHitCreditsPerMtok()},
			{"completion_credits_per_mtok", entry.CompletionCreditsPerMtok},
		} {
			if field.val < 0 {
				return fmt.Errorf("pricing_guard: %s.%s=%d must be >= 0", key, field.name, field.val)
			}
			if guard.MinCreditsPerMtok > 0 && field.val > 0 && field.val < guard.MinCreditsPerMtok {
				return fmt.Errorf("pricing_guard: %s.%s=%d below floor %d", key, field.name, field.val, guard.MinCreditsPerMtok)
			}
			if guard.MaxCreditsPerMtok > 0 && field.val > guard.MaxCreditsPerMtok {
				return fmt.Errorf("pricing_guard: %s.%s=%d exceeds ceiling %d", key, field.name, field.val, guard.MaxCreditsPerMtok)
			}
		}
	}

	prevKeys := make([]string, 0, len(prev))
	for k := range prev {
		prevKeys = append(prevKeys, k)
	}
	sort.Strings(prevKeys)

	for _, key := range prevKeys {
		oldEntry := prev[key]
		newEntry, exists := next[key]
		if !exists {
			if !guard.AllowRemovedModels {
				return fmt.Errorf("pricing_guard: active model %q removed without allow_removed_models", key)
			}
			continue
		}
		if guard.MaxRelativeDelta <= 0 {
			continue
		}
		for _, pair := range []struct {
			name   string
			oldVal int64
			newVal int64
		}{
			{"prompt_credits_per_mtok", oldEntry.PromptCreditsPerMtok, newEntry.PromptCreditsPerMtok},
			{"prompt_cache_hit_credits_per_mtok", oldEntry.EffectivePromptCacheHitCreditsPerMtok(), newEntry.EffectivePromptCacheHitCreditsPerMtok()},
			{"completion_credits_per_mtok", oldEntry.CompletionCreditsPerMtok, newEntry.CompletionCreditsPerMtok},
		} {
			if pair.oldVal == pair.newVal {
				continue
			}
			if pair.oldVal == 0 {
				return fmt.Errorf("pricing_guard: %s.%s moved from 0 to %d (unbounded relative delta)", key, pair.name, pair.newVal)
			}
			diff := math.Abs(float64(pair.newVal - pair.oldVal))
			ratio := diff / float64(pair.oldVal)
			if ratio > guard.MaxRelativeDelta {
				return fmt.Errorf("pricing_guard: %s.%s moved from %d to %d (delta %.4f > max %.4f)",
					key, pair.name, pair.oldVal, pair.newVal, ratio, guard.MaxRelativeDelta)
			}
		}
	}
	return nil
}
