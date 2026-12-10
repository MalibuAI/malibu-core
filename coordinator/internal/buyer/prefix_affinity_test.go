package buyer

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/pool"
	"github.com/augstar/macprovider-coordinator/internal/routing"
	"github.com/rs/zerolog"
)

func newTestPrefixBuyerServer(now time.Time, opts ...Option) *Server {
	s := NewServer(pool.NewRegistry(nil), zerolog.Nop(), now, opts...)
	s.now = func() time.Time { return now }
	return s
}

func makePrefixProvider(id string, slotsFree, slotsTotal int, tps float64, queuedPrefill int64) pool.Provider {
	return pool.Provider{
		ProviderID:            id,
		AssignedID:            "asg-" + id,
		ModelID:               "model-x",
		ServedModelID:         "model-x",
		State:                 pool.StateReady,
		SlotsFree:             slotsFree,
		SlotsTotal:            slotsTotal,
		ThroughputTPSEstimate: tps,
		QueuedPrefillTokens:   queuedPrefill,
	}
}

func TestPrefixAffinity_DisabledByDefault(t *testing.T) {
	now := time.Unix(1716768000, 0).UTC()
	s := newTestPrefixBuyerServer(now)
	if s.prefixAffinityEnabled {
		t.Fatal("prefixAffinityEnabled must default to false (opt-in)")
	}
	headers := make(http.Header)
	headers.Set("X-MacProvider-Account", "acct-1")
	headers.Set(internalPrefixCacheHeader, "conv:prefix-disabled")
	s.stickyStore(headers, makePrefixProvider("p1", 2, 4, 40, 0), "model-x")
	if s.prefixAffinityMap.Len() != 0 {
		t.Fatalf("disabled prefix affinity must not write map, len=%d", s.prefixAffinityMap.Len())
	}
	cands := []pool.Provider{makePrefixProvider("p1", 2, 4, 40, 0), makePrefixProvider("p2", 2, 4, 40, 0)}
	if _, outcome := s.applyPrefixAffinity("req-off", headers, "model-x", cands, "2026-01-01", nil); outcome != "" {
		t.Fatalf("disabled prefix affinity outcome=%q, want empty", outcome)
	}
}

func TestPrefixAffinity_MultiTurnStickyWhileBelowSaturation(t *testing.T) {
	now := time.Unix(1716768000, 0).UTC()
	s := newTestPrefixBuyerServer(now, WithRoutingConfig(config.RoutingConfig{
		PrefixAffinityEnabled:         true,
		PrefixSaturationPrefillTokens: 16000,
	}))

	headers := make(http.Header)
	headers.Set("X-MacProvider-Account", "acct-1")
	headers.Set(internalPrefixCacheHeader, "conv:prefix-session-1")

	// Turn 1 (cold): 4 healthy providers. P2C picks one; commit stores affinity.
	cands1 := []pool.Provider{
		makePrefixProvider("p1", 4, 4, 40, 0),
		makePrefixProvider("p2", 4, 4, 40, 0),
		makePrefixProvider("p3", 4, 4, 40, 0),
		makePrefixProvider("p4", 4, 4, 40, 0),
	}
	view1 := s.sortCandidates(cands1, s.objectiveForRequest(headers, nil))
	ordered1, outcome1 := s.applyPrefixAffinity("req-turn-1", headers, "model-x", cands1, "2026-01-01", view1)
	if outcome1 != string(routing.PrefixOutcomeColdP2C) {
		t.Fatalf("turn 1 outcome=%q, want %q", outcome1, routing.PrefixOutcomeColdP2C)
	}
	warmID := ordered1[0].ProviderID
	s.stickyStore(headers, ordered1[0], "model-x")

	// Turns 2..10: warm provider stays pinned across all follow-up turns while
	// below saturation (even when other providers have higher throughput or
	// lower load).
	for turn := 2; turn <= 10; turn++ {
		cands := []pool.Provider{
			makePrefixProvider("p1", 4, 4, 50, 0),
			makePrefixProvider("p2", 4, 4, 50, 0),
			makePrefixProvider("p3", 4, 4, 50, 0),
			makePrefixProvider("p4", 4, 4, 50, 0),
		}
		for i := range cands {
			if cands[i].ProviderID == warmID {
				cands[i].SlotsFree = 2
				cands[i].QueuedPrefillTokens = 8000 // loaded, still below 16000 threshold
			}
		}
		view := s.sortCandidates(cands, s.objectiveForRequest(headers, nil))
		ordered, outcome := s.applyPrefixAffinity(fmt.Sprintf("req-turn-%d", turn), headers, "model-x", cands, "2026-01-01", view)
		if outcome != string(routing.PrefixOutcomeStickyHit) {
			t.Fatalf("turn %d outcome=%q, want %q", turn, outcome, routing.PrefixOutcomeStickyHit)
		}
		if ordered[0].ProviderID != warmID {
			t.Fatalf("turn %d routed to %q, want sticky warm provider %q", turn, ordered[0].ProviderID, warmID)
		}
	}
}

func TestPrefixAffinity_SaturationSpilloverViaP2C(t *testing.T) {
	now := time.Unix(1716768000, 0).UTC()
	s := newTestPrefixBuyerServer(now, WithRoutingConfig(config.RoutingConfig{
		PrefixAffinityEnabled:         true,
		PrefixSaturationPrefillTokens: 16000,
	}))

	headers := make(http.Header)
	headers.Set("X-MacProvider-Account", "acct-1")
	headers.Set(internalPrefixCacheHeader, "conv:prefix-spill")

	warm := makePrefixProvider("p1", 2, 4, 60, 0)
	s.stickyStore(headers, warm, "model-x")

	// p1 crosses the queued prefill token ceiling -> must spill over via P2C
	// to healthy non-saturated candidates (p2/p3), selecting the lower-load p3.
	cands := []pool.Provider{
		makePrefixProvider("p1", 1, 4, 60, 16000), // saturated
		makePrefixProvider("p2", 3, 4, 40, 5000),  // non-saturated, heavier load
		makePrefixProvider("p3", 4, 4, 40, 200),   // non-saturated, lighter load
	}
	view := s.sortCandidates(cands, s.objectiveForRequest(headers, nil))
	ordered, outcome := s.applyPrefixAffinity("req-spill", headers, "model-x", cands, "2026-01-01", view)
	if outcome != string(routing.PrefixOutcomeSpilloverP2C) {
		t.Fatalf("outcome=%q, want %q", outcome, routing.PrefixOutcomeSpilloverP2C)
	}
	if ordered[0].ProviderID != "p3" {
		t.Fatalf("spilled to %q, want p3 (lowest load non-saturated candidate)", ordered[0].ProviderID)
	}
	if ordered[2].ProviderID != "p1" {
		t.Fatalf("saturated p1 should be last fallback, got %q", ordered[2].ProviderID)
	}
}

func TestPrefixAffinity_FailoverWhenPreferredAbsentOrDegraded(t *testing.T) {
	now := time.Unix(1716768000, 0).UTC()
	s := newTestPrefixBuyerServer(now, WithRoutingConfig(config.RoutingConfig{
		PrefixAffinityEnabled: true,
	}))

	headers := make(http.Header)
	headers.Set("X-MacProvider-Account", "acct-1")
	headers.Set(internalPrefixCacheHeader, "conv:prefix-failover")

	s.stickyStore(headers, makePrefixProvider("p-gone", 2, 4, 60, 0), "model-x")

	// p-gone is absent from eligible candidates (e.g. disconnected or degraded).
	cands := []pool.Provider{
		makePrefixProvider("p1", 2, 4, 40, 3000),
		makePrefixProvider("p2", 3, 4, 40, 100),
	}
	view := s.sortCandidates(cands, s.objectiveForRequest(headers, nil))
	ordered, outcome := s.applyPrefixAffinity("req-failover", headers, "model-x", cands, "2026-01-01", view)
	if outcome != string(routing.PrefixOutcomeFailoverP2C) {
		t.Fatalf("outcome=%q, want %q", outcome, routing.PrefixOutcomeFailoverP2C)
	}
	if ordered[0].ProviderID != "p2" {
		t.Fatalf("failover selected %q, want p2 (lower load)", ordered[0].ProviderID)
	}
}

func TestPrefixAffinity_AccountIsolationAndPurge(t *testing.T) {
	now := time.Unix(1716768000, 0).UTC()
	s := newTestPrefixBuyerServer(now, WithRoutingConfig(config.RoutingConfig{
		PrefixAffinityEnabled: true,
	}))

	headersA := make(http.Header)
	headersA.Set("X-MacProvider-Account", "acct-A")
	headersA.Set(internalPrefixCacheHeader, "conv:shared-hash")

	headersB := make(http.Header)
	headersB.Set("X-MacProvider-Account", "acct-B")
	headersB.Set(internalPrefixCacheHeader, "conv:shared-hash")

	s.stickyStore(headersA, makePrefixProvider("p1", 2, 4, 40, 0), "model-x")

	// acct-B must NOT inherit acct-A's sticky affinity on the same key.
	cands := []pool.Provider{
		makePrefixProvider("p1", 1, 4, 40, 8000),
		makePrefixProvider("p2", 4, 4, 40, 0),
	}
	view := s.sortCandidates(cands, s.objectiveForRequest(headersB, nil))
	ordered, outcome := s.applyPrefixAffinity("req-b", headersB, "model-x", cands, "2026-01-01", view)
	if outcome != string(routing.PrefixOutcomeColdP2C) {
		t.Fatalf("acct-B outcome=%q, want %q (must not read acct-A sticky entry)", outcome, routing.PrefixOutcomeColdP2C)
	}
	if ordered[0].ProviderID != "p2" {
		t.Fatalf("acct-B routed to %q, want p2 (lower load)", ordered[0].ProviderID)
	}

	// DELETE /v1/sticky purge for acct-A removes its prefix affinity entry.
	if removed := s.purgeStickyAccount("acct-A"); removed != 1 {
		t.Fatalf("purgeStickyAccount(acct-A) removed=%d, want 1", removed)
	}
	candsAfter := []pool.Provider{
		makePrefixProvider("p1", 1, 4, 40, 8000),
		makePrefixProvider("p2", 4, 4, 40, 0),
	}
	viewAfter := s.sortCandidates(candsAfter, s.objectiveForRequest(headersA, nil))
	_, outcomeAfter := s.applyPrefixAffinity("req-a-after", headersA, "model-x", candsAfter, "2026-01-01", viewAfter)
	if outcomeAfter != string(routing.PrefixOutcomeColdP2C) {
		t.Fatalf("post-purge outcome=%q, want %q", outcomeAfter, routing.PrefixOutcomeColdP2C)
	}
}

func TestPrefixAffinity_PrivacyAndHardPinBypass(t *testing.T) {
	now := time.Unix(1716768000, 0).UTC()
	s := newTestPrefixBuyerServer(now, WithRoutingConfig(config.RoutingConfig{
		PrefixAffinityEnabled: true,
	}))

	// Privacy header must prevent both store and lookup.
	privHeaders := make(http.Header)
	privHeaders.Set("X-MacProvider-Account", "acct-1")
	privHeaders.Set(internalPrefixCacheHeader, "conv:priv-key")
	privHeaders.Set(privacyClassHeader, "v1")
	s.stickyStore(privHeaders, makePrefixProvider("p1", 2, 4, 40, 0), "model-x")
	if s.prefixAffinityMap.Len() != 0 {
		t.Fatalf("privacy request must not write prefix affinity map, len=%d", s.prefixAffinityMap.Len())
	}
	cands := []pool.Provider{makePrefixProvider("p1", 2, 4, 40, 0), makePrefixProvider("p2", 2, 4, 40, 0)}
	if _, outcome := s.applyPrefixAffinity("req-priv", privHeaders, "model-x", cands, "2026-01-01", nil); outcome != "" {
		t.Fatalf("privacy request outcome=%q, want empty", outcome)
	}

	// Hard pin must bypass prefix affinity.
	pinHeaders := make(http.Header)
	pinHeaders.Set("X-MacProvider-Account", "acct-1")
	pinHeaders.Set(internalPrefixCacheHeader, "conv:pin-key")
	pinHeaders.Set("X-MacProvider-Provider", "p1")
	if _, outcome := s.applyPrefixAffinity("req-pin", pinHeaders, "model-x", cands, "2026-01-01", nil); outcome != "" {
		t.Fatalf("hard-pinned request outcome=%q, want empty", outcome)
	}
}

func TestExplicitSticky_SpillsWhenSaturated(t *testing.T) {
	now := time.Unix(1716768000, 0).UTC()
	s := newTestPrefixBuyerServer(now, WithRoutingConfig(config.RoutingConfig{
		StickyEnabled:                 true,
		StickyTTLS:                    1800,
		StickyMaxEntries:              1000,
		PrefixAffinityEnabled:         true,
		PrefixSaturationPrefillTokens: 10000,
	}))

	headers := make(http.Header)
	headers.Set("X-MacProvider-Account", "acct-1")
	headers.Set("X-MacProvider-Internal-Conv", "conv:explicit-1")
	s.stickyStore(headers, makePrefixProvider("p1", 2, 4, 40, 0), "model-x")

	cands := []pool.Provider{
		makePrefixProvider("p1", 1, 4, 40, 12000), // saturated
		makePrefixProvider("p2", 3, 4, 40, 0),
	}
	view := s.sortCandidates(cands, s.objectiveForRequest(headers, nil))
	_, res, reason := s.applySticky("req-sat", headers, "model-x", nil, cands, view)
	if res != "miss" || reason != "saturated" {
		t.Fatalf("explicit sticky on saturated provider: res=%q reason=%q, want miss/saturated", res, reason)
	}
	ordered, spillOutcome := s.applyPrefixSpilloverP2C("req-sat", headers, cands, "2026-01-01", view)
	if spillOutcome != string(routing.PrefixOutcomeSpilloverP2C) || ordered[0].ProviderID != "p2" {
		t.Fatalf("spillover: outcome=%q first=%q, want spillover/p2", spillOutcome, ordered[0].ProviderID)
	}

	// Hard-pinned and privacy-scoped headers must bypass applyPrefixSpilloverP2C.
	pinHdr := headers.Clone()
	pinHdr.Set("X-MacProvider-Provider", "p1")
	pinnedCands := []pool.Provider{makePrefixProvider("p1", 1, 4, 40, 12000), makePrefixProvider("p2", 3, 4, 40, 0)}
	if got, out := s.applyPrefixSpilloverP2C("req-sat-pin", pinHdr, pinnedCands, "2026-01-01", view); out != "" || got[0].ProviderID != "p1" {
		t.Fatalf("pinned spillover must be a no-op: out=%q first=%q", out, got[0].ProviderID)
	}
	privHdr := headers.Clone()
	privHdr.Set(privacyClassHeader, "v1")
	privCands := []pool.Provider{makePrefixProvider("p1", 1, 4, 40, 12000), makePrefixProvider("p2", 3, 4, 40, 0)}
	if got, out := s.applyPrefixSpilloverP2C("req-sat-priv", privHdr, privCands, "2026-01-01", view); out != "" || got[0].ProviderID != "p1" {
		t.Fatalf("privacy spillover must be a no-op: out=%q first=%q", out, got[0].ProviderID)
	}

	// Nil view safety + single non-saturated candidate keeps inner outcome label.
	single := []pool.Provider{makePrefixProvider("p2", 3, 4, 40, 0)}
	if _, out := s.applyPrefixSpilloverP2C("req-single", headers, single, "2026-01-01", nil); out != string(routing.PrefixOutcomeSingleCandidate) {
		t.Fatalf("single non-saturated spillover outcome=%q, want %q", out, routing.PrefixOutcomeSingleCandidate)
	}
	// Nil view safety on applyPrefixAffinity as well.
	nilViewHdr := make(http.Header)
	nilViewHdr.Set("X-MacProvider-Account", "acct-1")
	nilViewHdr.Set(internalPrefixCacheHeader, "conv:nil-view")
	if _, out := s.applyPrefixAffinity("req-nil-view", nilViewHdr, "model-x", []pool.Provider{makePrefixProvider("p1", 2, 4, 40, 0), makePrefixProvider("p2", 2, 4, 40, 0)}, "2026-01-01", nil); out != string(routing.PrefixOutcomeColdP2C) {
		t.Fatalf("nil-view applyPrefixAffinity outcome=%q, want %q", out, routing.PrefixOutcomeColdP2C)
	}
}

func TestPrefillTokenBookingAndRelease(t *testing.T) {
	now := time.Unix(1716768000, 0).UTC()
	registry := pool.NewRegistry(nil)
	p := pool.Provider{
		ProviderID:       "p1",
		AssignedID:       "asg-1",
		ModelID:          "model-x",
		State:            pool.StateReady,
		MaxContextTokens: 32768,
		MaxConcurrency:   2,
		SlotsFree:        2,
		SlotsTotal:       2,
		LastHeartbeatAt:  now,
		LastActivityAt:   now,
	}
	registry.Register(&p, nil)
	s := NewServer(registry, zerolog.Nop(), now, WithRoutingConfig(config.RoutingConfig{
		PrefixAffinityEnabled: true,
	}))

	state := &forwardState{
		provider:               pool.Provider{ProviderID: "p1", AssignedID: "asg-1"},
		estimatedPrefillTokens: 4096,
	}
	s.noteProviderAcceptedRequest(state)
	snap := registry.Snapshot()
	if len(snap) != 1 || snap[0].QueuedPrefillTokens != 4096 {
		t.Fatalf("after accept: queued_prefill_tokens=%d, want 4096", snap[0].QueuedPrefillTokens)
	}
	if snap[0].InFlightRows() != 1 {
		t.Fatalf("after accept: InFlightRows=%d, want 1", snap[0].InFlightRows())
	}

	// Restore releases booked prefill tokens cleanly and is idempotent.
	s.restoreConsumedForwardedSlot(state)
	s.restoreConsumedForwardedSlot(state)
	snap = registry.Snapshot()
	if snap[0].QueuedPrefillTokens != 0 {
		t.Fatalf("after restore: queued_prefill_tokens=%d, want 0", snap[0].QueuedPrefillTokens)
	}

	// Queue-full refusal also releases booked prefill tokens without leaking.
	state2 := &forwardState{
		provider:               pool.Provider{ProviderID: "p1", AssignedID: "asg-1"},
		estimatedPrefillTokens: 8192,
	}
	s.noteProviderAcceptedRequest(state2)
	s.markForwardedSlotFull(state2)
	snap = registry.Snapshot()
	if snap[0].QueuedPrefillTokens != 0 {
		t.Fatalf("after queue-full refusal: queued_prefill_tokens=%d, want 0", snap[0].QueuedPrefillTokens)
	}

	// Repeated accept on the same forwardState must not double-book, and direct
	// dropConsumedForwardedSlot (cancel/disconnect terminal) releases cleanly.
	state3 := &forwardState{
		provider:               pool.Provider{ProviderID: "p1", AssignedID: "asg-1"},
		estimatedPrefillTokens: 2048,
	}
	s.noteProviderAcceptedRequest(state3)
	s.noteProviderAcceptedRequest(state3)
	snap = registry.Snapshot()
	if snap[0].QueuedPrefillTokens != 2048 {
		t.Fatalf("after repeated accept: queued_prefill_tokens=%d, want 2048 (no double-book)", snap[0].QueuedPrefillTokens)
	}
	s.dropConsumedForwardedSlot(state3)
	snap = registry.Snapshot()
	if snap[0].QueuedPrefillTokens != 0 {
		t.Fatalf("after dropConsumedForwardedSlot: queued_prefill_tokens=%d, want 0", snap[0].QueuedPrefillTokens)
	}
}
