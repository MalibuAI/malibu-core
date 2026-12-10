package routing

import (
	"math"
	mrand "math/rand"
	"sort"

	"github.com/augstar/macprovider-coordinator/internal/pool"
)

// DefaultPrefixSaturationPrefillTokens is the default queued prefill token
// ceiling at or above which a warm preferred provider is treated as saturated
// and sticky prefix traffic spills over via Power-of-Two-Choices (P2C).
const DefaultPrefixSaturationPrefillTokens int64 = 32768

// SaturationConfig defines the overload threshold for sticky-until-saturated
// prefix routing.
type SaturationConfig struct {
	// MaxQueuedPrefillTokens triggers saturation spillover when a provider's
	// QueuedPrefillTokens >= MaxQueuedPrefillTokens. A value <= 0 disables the
	// token-ceiling check (leaving free_slots == 0 or unhealthy as the sole
	// saturation triggers).
	MaxQueuedPrefillTokens int64
}

// IsSaturated reports whether candidate p has crossed the saturation threshold
// and should spill sticky prefix traffic to another healthy non-saturated
// provider when one is available.
func IsSaturated(p pool.Provider, cfg SaturationConfig) bool {
	if !p.RoutingEligible() || p.SlotsFree <= 0 {
		return true
	}
	if cfg.MaxQueuedPrefillTokens > 0 && p.QueuedPrefillTokens >= cfg.MaxQueuedPrefillTokens {
		return true
	}
	return false
}

// ProviderLoad returns the P2C load score for candidate p:
// in_flight_rows + queued_prefill_tokens. Lower is better.
func ProviderLoad(p pool.Provider) int64 {
	inFlight := int64(p.InFlightRows())
	queued := p.QueuedPrefillTokens
	if queued < 0 {
		queued = 0
	}
	if inFlight > math.MaxInt64-queued {
		return math.MaxInt64
	}
	return inFlight + queued
}

// PrefixRouteOutcome names the sticky-until-saturated + P2C routing decision.
type PrefixRouteOutcome string

const (
	PrefixOutcomeStickyHit       PrefixRouteOutcome = "prefix_sticky_hit"
	PrefixOutcomeSpilloverP2C    PrefixRouteOutcome = "prefix_spillover_p2c"
	PrefixOutcomeFailoverP2C     PrefixRouteOutcome = "prefix_failover_p2c"
	PrefixOutcomeColdP2C         PrefixRouteOutcome = "prefix_cold_p2c"
	PrefixOutcomeSingleCandidate PrefixRouteOutcome = "prefix_single_candidate"
)

// PrefixRouteDecision records the outcome of OrderPrefixP2C.
type PrefixRouteDecision struct {
	Outcome          PrefixRouteOutcome
	PreferredFound   bool
	PreferredSpilled bool
	SaturatedCount   int
	ChoiceA          string
	ChoiceB          string
}

// compareP2C orders two providers for P2C selection and deterministic failover:
//  1. lower ProviderLoad (in_flight_rows + queued_prefill_tokens)
//  2. higher SlotsFree (more seat headroom)
//  3. higher EffectiveThroughput (faster hardware)
//  4. lower SortKey (canonical deterministic tie-break)
func compareP2C(a, b pool.Provider, weights Weights) bool {
	loadA, loadB := ProviderLoad(a), ProviderLoad(b)
	if loadA != loadB {
		return loadA < loadB
	}
	if a.SlotsFree != b.SlotsFree {
		return a.SlotsFree > b.SlotsFree
	}
	tpsA, tpsB := EffectiveThroughput(a, weights), EffectiveThroughput(b, weights)
	if tpsA != tpsB {
		return tpsA > tpsB
	}
	return a.SortKey() < b.SortKey()
}

// OrderPrefixP2C reorders candidates in place using sticky-until-saturated
// prefix routing with Power-of-Two-Choices (P2C) spillover:
//
//   - If hasPreferred is true and matchPreferred matches a healthy,
//     non-saturated candidate, that candidate is promoted to index 0
//     (PrefixOutcomeStickyHit). Remaining candidates are ordered by load
//     (non-saturated before saturated) for clean failover if index 0 fails
//     preflight or seat reservation.
//   - Otherwise (cold prefix, preferred provider absent/unhealthy, or
//     preferred provider saturated), P2C samples two distinct candidates from
//     the healthy non-saturated pool (falling back to all eligible candidates
//     if every candidate is saturated) using rng, promotes the lower-load
//     winner to index 0, and places the remaining candidates in deterministic
//     load order behind it.
//
// OrderPrefixP2C only reorders candidates; it never adds or removes elements.
// Before sampling with rng, the P2C pool is canonically sorted by SortKey so
// the decision is 100% deterministic for a given seed regardless of pool map
// iteration order.
func OrderPrefixP2C(
	candidates []pool.Provider,
	hasPreferred bool,
	matchPreferred func(pool.Provider) bool,
	satCfg SaturationConfig,
	weights Weights,
	rng *mrand.Rand,
) PrefixRouteDecision {
	var decision PrefixRouteDecision
	if len(candidates) == 0 {
		return decision
	}

	nonSaturated := make([]pool.Provider, 0, len(candidates))
	saturated := make([]pool.Provider, 0, len(candidates))
	preferredIdx := -1
	preferredInNonSaturated := false

	for _, c := range candidates {
		sat := IsSaturated(c, satCfg)
		isPref := hasPreferred && matchPreferred != nil && matchPreferred(c)
		if isPref {
			decision.PreferredFound = true
		}
		if sat {
			if isPref {
				decision.PreferredSpilled = true
			}
			saturated = append(saturated, c)
		} else {
			if isPref && preferredIdx < 0 {
				preferredIdx = len(nonSaturated)
				preferredInNonSaturated = true
			}
			nonSaturated = append(nonSaturated, c)
		}
	}
	decision.SaturatedCount = len(saturated)

	// Sticky hit: preferred warm provider is healthy and below saturation.
	if preferredInNonSaturated {
		preferred := nonSaturated[preferredIdx]
		restNonSat := make([]pool.Provider, 0, len(nonSaturated)-1)
		restNonSat = append(restNonSat, nonSaturated[:preferredIdx]...)
		restNonSat = append(restNonSat, nonSaturated[preferredIdx+1:]...)
		sort.SliceStable(restNonSat, func(i, j int) bool {
			return compareP2C(restNonSat[i], restNonSat[j], weights)
		})
		sort.SliceStable(saturated, func(i, j int) bool {
			return compareP2C(saturated[i], saturated[j], weights)
		})
		candidates[0] = preferred
		offset := 1
		copy(candidates[offset:], restNonSat)
		offset += len(restNonSat)
		copy(candidates[offset:], saturated)
		decision.Outcome = PrefixOutcomeStickyHit
		return decision
	}

	// Spillover, failover, or cold request -> Power-of-Two-Choices.
	switch {
	case !hasPreferred:
		decision.Outcome = PrefixOutcomeColdP2C
	case decision.PreferredSpilled:
		decision.Outcome = PrefixOutcomeSpilloverP2C
	default:
		decision.Outcome = PrefixOutcomeFailoverP2C
	}

	p2cPool := nonSaturated
	tail := saturated
	if len(p2cPool) == 0 {
		// Graceful degradation when all eligible candidates are saturated.
		p2cPool = saturated
		tail = nil
	}

	// Canonicalize by SortKey before drawing from rng so Go map iteration
	// order never affects P2C sampling.
	sort.Slice(p2cPool, func(i, j int) bool {
		return p2cPool[i].SortKey() < p2cPool[j].SortKey()
	})

	winnerIdx := 0
	if len(p2cPool) == 1 {
		if len(candidates) == 1 && !hasPreferred {
			decision.Outcome = PrefixOutcomeSingleCandidate
		}
	} else if rng != nil {
		idxA := rng.Intn(len(p2cPool))
		idxB := rng.Intn(len(p2cPool) - 1)
		if idxB >= idxA {
			idxB++
		}
		decision.ChoiceA = p2cPool[idxA].SortKey()
		decision.ChoiceB = p2cPool[idxB].SortKey()
		if compareP2C(p2cPool[idxA], p2cPool[idxB], weights) {
			winnerIdx = idxA
		} else {
			winnerIdx = idxB
		}
	} else {
		// Deterministic fallback when rng is nil: pick lowest load.
		for i := 1; i < len(p2cPool); i++ {
			if compareP2C(p2cPool[i], p2cPool[winnerIdx], weights) {
				winnerIdx = i
			}
		}
	}

	winner := p2cPool[winnerIdx]
	restPool := make([]pool.Provider, 0, len(p2cPool)-1)
	restPool = append(restPool, p2cPool[:winnerIdx]...)
	restPool = append(restPool, p2cPool[winnerIdx+1:]...)
	sort.SliceStable(restPool, func(i, j int) bool {
		return compareP2C(restPool[i], restPool[j], weights)
	})
	sort.SliceStable(tail, func(i, j int) bool {
		return compareP2C(tail[i], tail[j], weights)
	})

	candidates[0] = winner
	offset := 1
	copy(candidates[offset:], restPool)
	offset += len(restPool)
	copy(candidates[offset:], tail)
	return decision
}
