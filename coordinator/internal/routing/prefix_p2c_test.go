package routing

import (
	"math"
	mrand "math/rand"
	"testing"

	"github.com/augstar/macprovider-coordinator/internal/pool"
)

func testProvider(id string, slotsFree, slotsTotal int, tps float64, queuedPrefill int64) pool.Provider {
	return pool.Provider{
		ProviderID:            id,
		AssignedID:            "asg-" + id,
		ModelID:               "model-a",
		State:                 pool.StateReady,
		SlotsFree:             slotsFree,
		SlotsTotal:            slotsTotal,
		ThroughputTPSEstimate: tps,
		QueuedPrefillTokens:   queuedPrefill,
	}
}

func matchByProviderID(id string) func(pool.Provider) bool {
	return func(p pool.Provider) bool {
		return p.ProviderID == id
	}
}

func TestIsSaturated(t *testing.T) {
	cfg := SaturationConfig{MaxQueuedPrefillTokens: 16000}

	healthy := testProvider("p1", 2, 4, 40, 8000)
	if IsSaturated(healthy, cfg) {
		t.Fatal("healthy provider below prefill ceiling should not be saturated")
	}

	atCeiling := testProvider("p2", 2, 4, 40, 16000)
	if !IsSaturated(atCeiling, cfg) {
		t.Fatal("provider at queued_prefill_tokens ceiling must be saturated")
	}

	noSlots := testProvider("p3", 0, 4, 40, 0)
	if !IsSaturated(noSlots, cfg) {
		t.Fatal("provider with slots_free == 0 must be saturated")
	}

	degraded := testProvider("p4", 2, 4, 40, 0)
	degraded.State = pool.StateDegraded
	if !IsSaturated(degraded, cfg) {
		t.Fatal("degraded provider must be saturated")
	}

	// Token ceiling disabled when <= 0; free slots and eligibility still apply.
	if IsSaturated(atCeiling, SaturationConfig{MaxQueuedPrefillTokens: 0}) {
		t.Fatal("disabled token ceiling must not mark provider with free slots saturated")
	}
	if !IsSaturated(noSlots, SaturationConfig{MaxQueuedPrefillTokens: 0}) {
		t.Fatal("slots_free == 0 must still be saturated when token ceiling is disabled")
	}
}

func TestProviderLoadOverflowSafe(t *testing.T) {
	p := testProvider("p1", 1, 4, 40, math.MaxInt64-1)
	if got := ProviderLoad(p); got != math.MaxInt64 {
		t.Fatalf("ProviderLoad overflow: got %d, want MaxInt64", got)
	}
	neg := testProvider("p2", 2, 2, 40, -100)
	if got := ProviderLoad(neg); got != 0 {
		t.Fatalf("ProviderLoad negative queued tokens: got %d, want 0", got)
	}
}

func TestOrderPrefixP2C_StickyWhileBelowSaturation(t *testing.T) {
	satCfg := SaturationConfig{MaxQueuedPrefillTokens: 32768}
	// p2 is preferred warm provider with some load (still below threshold);
	// p1 and p3 are completely idle. Sticky MUST keep p2 at index 0.
	candidates := []pool.Provider{
		testProvider("p1", 4, 4, 50, 0),
		testProvider("p2", 2, 4, 30, 12000),
		testProvider("p3", 4, 4, 60, 0),
	}
	rng := mrand.New(mrand.NewSource(42))
	dec := OrderPrefixP2C(candidates, true, matchByProviderID("p2"), satCfg, DefaultWeights(), rng)
	if dec.Outcome != PrefixOutcomeStickyHit {
		t.Fatalf("outcome=%q, want %q", dec.Outcome, PrefixOutcomeStickyHit)
	}
	if !dec.PreferredFound || dec.PreferredSpilled {
		t.Fatalf("unexpected flags: found=%v spilled=%v", dec.PreferredFound, dec.PreferredSpilled)
	}
	if candidates[0].ProviderID != "p2" {
		t.Fatalf("candidates[0]=%q, want p2 (warm sticky provider)", candidates[0].ProviderID)
	}
	// Backup candidates ordered by load/headroom/throughput: p3 (60 tps) before p1 (50 tps).
	if candidates[1].ProviderID != "p3" || candidates[2].ProviderID != "p1" {
		t.Fatalf("backup order=%q,%q, want p3,p1", candidates[1].ProviderID, candidates[2].ProviderID)
	}
}

func TestOrderPrefixP2C_SaturationSpillover(t *testing.T) {
	satCfg := SaturationConfig{MaxQueuedPrefillTokens: 16000}
	// Preferred p1 crossed the queued prefill token ceiling -> must spill over
	// to healthy non-saturated candidates (p2 or p3), keeping p1 at the tail.
	candidates := []pool.Provider{
		testProvider("p1", 1, 4, 80, 16000), // saturated
		testProvider("p2", 3, 4, 40, 2000),  // non-saturated
		testProvider("p3", 4, 4, 40, 0),     // non-saturated, lowest load
	}
	rng := mrand.New(mrand.NewSource(7))
	dec := OrderPrefixP2C(candidates, true, matchByProviderID("p1"), satCfg, DefaultWeights(), rng)
	if dec.Outcome != PrefixOutcomeSpilloverP2C {
		t.Fatalf("outcome=%q, want %q", dec.Outcome, PrefixOutcomeSpilloverP2C)
	}
	if !dec.PreferredFound || !dec.PreferredSpilled {
		t.Fatalf("expected PreferredFound=true PreferredSpilled=true, got %+v", dec)
	}
	if candidates[0].ProviderID == "p1" {
		t.Fatal("saturated preferred provider p1 must spill over to a non-saturated candidate")
	}
	// Only 2 non-saturated candidates (p2, p3), so P2C samples both and picks lower-load p3.
	if candidates[0].ProviderID != "p3" {
		t.Fatalf("candidates[0]=%q, want p3 (lower load than p2)", candidates[0].ProviderID)
	}
	// Saturated p1 stays at the tail as last-resort failover.
	if candidates[2].ProviderID != "p1" {
		t.Fatalf("candidates[2]=%q, want saturated p1 at tail", candidates[2].ProviderID)
	}
}

func TestOrderPrefixP2C_FailoverWhenPreferredAbsent(t *testing.T) {
	satCfg := SaturationConfig{MaxQueuedPrefillTokens: 32768}
	// Preferred p-dead was removed or marked degraded before OrderPrefixP2C.
	candidates := []pool.Provider{
		testProvider("p1", 2, 4, 40, 4000),
		testProvider("p2", 3, 4, 40, 500),
	}
	rng := mrand.New(mrand.NewSource(99))
	dec := OrderPrefixP2C(candidates, true, matchByProviderID("p-dead"), satCfg, DefaultWeights(), rng)
	if dec.Outcome != PrefixOutcomeFailoverP2C {
		t.Fatalf("outcome=%q, want %q", dec.Outcome, PrefixOutcomeFailoverP2C)
	}
	if dec.PreferredFound || dec.PreferredSpilled {
		t.Fatalf("expected PreferredFound=false PreferredSpilled=false, got %+v", dec)
	}
	if candidates[0].ProviderID != "p2" {
		t.Fatalf("candidates[0]=%q, want p2 (lower load)", candidates[0].ProviderID)
	}
}

func TestOrderPrefixP2C_TieBreakingAndPermutationDeterminism(t *testing.T) {
	satCfg := SaturationConfig{MaxQueuedPrefillTokens: 32768}

	// Tie-break ladder: load -> slots_free -> effective_throughput -> sort_key.
	t.Run("tie_break_slots_free", func(t *testing.T) {
		// Equal load (both 0 occupied, 0 queued), p2 has more free slots.
		c := []pool.Provider{
			testProvider("p1", 2, 2, 50, 0),
			testProvider("p2", 4, 4, 50, 0),
		}
		OrderPrefixP2C(c, false, nil, satCfg, DefaultWeights(), mrand.New(mrand.NewSource(1)))
		if c[0].ProviderID != "p2" {
			t.Fatalf("got %q, want p2 (more SlotsFree)", c[0].ProviderID)
		}
	})

	t.Run("tie_break_throughput", func(t *testing.T) {
		c := []pool.Provider{
			testProvider("p1", 2, 2, 30, 0),
			testProvider("p2", 2, 2, 60, 0),
		}
		OrderPrefixP2C(c, false, nil, satCfg, DefaultWeights(), mrand.New(mrand.NewSource(1)))
		if c[0].ProviderID != "p2" {
			t.Fatalf("got %q, want p2 (higher throughput)", c[0].ProviderID)
		}
	})

	t.Run("tie_break_sort_key", func(t *testing.T) {
		c := []pool.Provider{
			testProvider("p2", 2, 2, 50, 0),
			testProvider("p1", 2, 2, 50, 0),
		}
		OrderPrefixP2C(c, false, nil, satCfg, DefaultWeights(), mrand.New(mrand.NewSource(1)))
		if c[0].ProviderID != "p1" {
			t.Fatalf("got %q, want p1 (lexicographically smaller SortKey)", c[0].ProviderID)
		}
	})

	t.Run("permutation_independent", func(t *testing.T) {
		orderA := []pool.Provider{
			testProvider("p1", 2, 4, 40, 1000),
			testProvider("p2", 3, 4, 40, 2000),
			testProvider("p3", 4, 4, 40, 3000),
			testProvider("p4", 1, 4, 40, 4000),
		}
		orderB := []pool.Provider{orderA[3], orderA[1], orderA[0], orderA[2]}
		decA := OrderPrefixP2C(orderA, false, nil, satCfg, DefaultWeights(), mrand.New(mrand.NewSource(12345)))
		decB := OrderPrefixP2C(orderB, false, nil, satCfg, DefaultWeights(), mrand.New(mrand.NewSource(12345)))
		if decA != decB {
			t.Fatalf("P2C decision depended on input order: %+v vs %+v", decA, decB)
		}
		for i := range orderA {
			if orderA[i].ProviderID != orderB[i].ProviderID {
				t.Fatalf("index %d mismatch: %q vs %q", i, orderA[i].ProviderID, orderB[i].ProviderID)
			}
		}
	})
}

func TestOrderPrefixP2C_ColdNodeRampsSmoothlyWithoutStampede(t *testing.T) {
	satCfg := SaturationConfig{MaxQueuedPrefillTokens: 32768}
	// 3 warm providers carrying load + 1 newly joined cold provider (load 0).
	// Under global least-load, cold would absorb 100% of new/spilled requests.
	// Under P2C with N=4, cold is sampled in 2/4 = 50% of draws -> smooth ramp.
	const trials = 400
	coldPicks := 0
	for i := 0; i < trials; i++ {
		c := []pool.Provider{
			testProvider("warm-1", 2, 4, 40, 4000),
			testProvider("warm-2", 2, 4, 40, 4000),
			testProvider("warm-3", 2, 4, 40, 4000),
			testProvider("cold-4", 4, 4, 40, 0),
		}
		rng := mrand.New(mrand.NewSource(int64(1000 + i)))
		dec := OrderPrefixP2C(c, false, nil, satCfg, DefaultWeights(), rng)
		if dec.Outcome != PrefixOutcomeColdP2C {
			t.Fatalf("trial %d outcome=%q, want %q", i, dec.Outcome, PrefixOutcomeColdP2C)
		}
		if c[0].ProviderID == "cold-4" {
			coldPicks++
		}
	}
	// Expect ~50% (200/400), definitely bounded away from 0% and 100% stampede.
	if coldPicks < 140 || coldPicks > 260 {
		t.Fatalf("cold provider picked %d/%d times (want ~50%% smooth P2C ramp, not 100%% herd stampede)", coldPicks, trials)
	}
}

func TestOrderPrefixP2C_EdgeCases(t *testing.T) {
	satCfg := SaturationConfig{MaxQueuedPrefillTokens: 1000}

	// Empty slice is a safe no-op.
	if dec := OrderPrefixP2C(nil, false, nil, satCfg, DefaultWeights(), nil); dec.Outcome != "" {
		t.Fatalf("empty candidates outcome=%q, want empty", dec.Outcome)
	}

	// Single candidate.
	single := []pool.Provider{testProvider("p1", 1, 1, 40, 0)}
	dec := OrderPrefixP2C(single, false, nil, satCfg, DefaultWeights(), mrand.New(mrand.NewSource(1)))
	if dec.Outcome != PrefixOutcomeSingleCandidate || single[0].ProviderID != "p1" {
		t.Fatalf("single candidate: dec=%+v first=%q", dec, single[0].ProviderID)
	}

	// All candidates saturated: gracefully picks lowest load of two random saturated providers.
	allSat := []pool.Provider{
		testProvider("p1", 1, 4, 40, 5000),
		testProvider("p2", 1, 4, 40, 2000),
	}
	dec = OrderPrefixP2C(allSat, true, matchByProviderID("p1"), satCfg, DefaultWeights(), mrand.New(mrand.NewSource(5)))
	if dec.Outcome != PrefixOutcomeSpilloverP2C || dec.SaturatedCount != 2 || allSat[0].ProviderID != "p2" {
		t.Fatalf("all saturated: dec=%+v first=%q", dec, allSat[0].ProviderID)
	}

	// Nil rng falls back cleanly to lowest load without panicking.
	nilRNG := []pool.Provider{
		testProvider("p1", 2, 4, 40, 3000),
		testProvider("p2", 2, 4, 40, 100),
	}
	dec = OrderPrefixP2C(nilRNG, false, nil, satCfg, DefaultWeights(), nil)
	if dec.Outcome != PrefixOutcomeColdP2C || nilRNG[0].ProviderID != "p2" {
		t.Fatalf("nil rng: dec=%+v first=%q", dec, nilRNG[0].ProviderID)
	}
}
