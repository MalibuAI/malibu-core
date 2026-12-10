package pool

import (
	"testing"
	"time"
)

func TestQueuedPrefillTokens_PreservedAcrossSessionHeartbeat(t *testing.T) {
	now := time.Unix(1716768000, 0).UTC()
	r := NewRegistry(nil)
	p := Provider{
		ProviderID:       "p1",
		AssignedID:       "asg-1",
		ModelID:          "model-a",
		State:            StateReady,
		MaxContextTokens: 32768,
		MaxConcurrency:   4,
		SlotsFree:        4,
		SlotsTotal:       4,
		LastHeartbeatAt:  now,
		LastActivityAt:   now,
	}
	r.Register(&p, nil)

	if !r.AddQueuedPrefillTokensFor("p1", "asg-1", "", 6000) {
		t.Fatal("AddQueuedPrefillTokensFor failed on session provider")
	}

	// Normal session heartbeat must preserve coordinator-booked prefill tokens.
	r.ApplyHeartbeatDetailed("p1", "asg-1", HeartbeatUpdate{
		ModelID:               "model-a",
		Status:                StateReady,
		SlotsFree:             3,
		SlotsTotal:            4,
		MaxContextTokens:      32768,
		MaxConcurrency:        4,
		ThroughputTPSEstimate: 40,
		At:                    now.Add(5 * time.Second),
	})

	snap := r.Snapshot()
	if len(snap) != 1 || snap[0].QueuedPrefillTokens != 6000 {
		t.Fatalf("after session heartbeat: queued_prefill_tokens=%d, want 6000", snap[0].QueuedPrefillTokens)
	}

	if !r.ReleaseQueuedPrefillTokensFor("p1", "asg-1", "", 6000) {
		t.Fatal("ReleaseQueuedPrefillTokensFor failed")
	}
	snap = r.Snapshot()
	if snap[0].QueuedPrefillTokens != 0 {
		t.Fatalf("after release: queued_prefill_tokens=%d, want 0", snap[0].QueuedPrefillTokens)
	}
}

func TestQueuedPrefillTokens_WarmModelMemberAndPromotion(t *testing.T) {
	now := time.Unix(1716768000, 0).UTC()
	r := NewRegistry(nil)
	registerWarmHeartbeatProvider(t, r, now)

	// Book distinct prefill tokens on both the primary (model-a) and further
	// warm member (model-b).
	if !r.AddQueuedPrefillTokensFor("p1", "current", "model-a", 5000) {
		t.Fatal("book on primary warm model failed")
	}
	if !r.AddQueuedPrefillTokensFor("p1", "current", "model-b", 9000) {
		t.Fatal("book on further warm model failed")
	}

	entriesByModel := func() map[string]int64 {
		out := map[string]int64{}
		for _, e := range r.EntrySnapshot() {
			out[e.ModelID] = e.QueuedPrefillTokens
		}
		return out
	}

	got := entriesByModel()
	if got["model-a"] != 5000 || got["model-b"] != 9000 {
		t.Fatalf("before promotion: got=%v, want model-a=5000 model-b=9000", got)
	}

	// Heartbeat promotes model-b to primary and demotes model-a to further
	// member: each model must retain its own booked prefill tokens.
	promoted := warmTestMembers("model-b", warmTestMember("model-a", WarmModelWarm, 2, 2))
	if _, _, ok := r.ApplyHeartbeat("p1", "current", warmHeartbeatUpdate(now.Add(5*time.Second), promoted)); !ok {
		t.Fatal("promotion heartbeat failed")
	}

	got = entriesByModel()
	if got["model-b"] != 9000 || got["model-a"] != 5000 {
		t.Fatalf("after promotion: got=%v, want model-b=9000 model-a=5000", got)
	}

	// Releasing each model's booking zeroes both without cross-talk.
	if !r.ReleaseQueuedPrefillTokensFor("p1", "current", "model-a", 5000) {
		t.Fatal("release demoted model-a failed")
	}
	if !r.ReleaseQueuedPrefillTokensFor("p1", "current", "model-b", 9000) {
		t.Fatal("release promoted model-b failed")
	}
	got = entriesByModel()
	if got["model-a"] != 0 || got["model-b"] != 0 {
		t.Fatalf("after releases: got=%v, want both 0", got)
	}
}
