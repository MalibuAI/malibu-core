package buyer

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/pool"
	"github.com/augstar/macprovider-coordinator/internal/routing"
)

func TestPrefixAffinityIntegratedIntoPhaseOrderScoring(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	registry := pool.NewRegistry(nil)
	pCached := pool.Provider{
		ProviderID: "p-cached", AssignedID: "s-cached", ModelID: "model-a",
		State: pool.StateReady, AuthState: pool.AuthBearerValidated,
		MaxContextTokens: 32768, MaxConcurrency: 8, SlotsTotal: 8, SlotsFree: 8,
		ThroughputTPSEstimate: 100,
	}
	pFast := pool.Provider{
		ProviderID: "p-fast", AssignedID: "s-fast", ModelID: "model-a",
		State: pool.StateReady, AuthState: pool.AuthBearerValidated,
		MaxContextTokens: 32768, MaxConcurrency: 8, SlotsTotal: 8, SlotsFree: 8,
		ThroughputTPSEstimate: 200,
	}
	registry.Register(&pCached, nil)
	registry.Register(&pFast, nil)

	s := NewServer(registry, zerolog.Nop(), now,
		WithGatewayServiceToken("gw-secret"),
		WithRoutingConfig(config.RoutingConfig{
			PrefixAffinityEnabled: true,
		}),
	)
	s.now = func() time.Time { return now }

	// Seed prefix affinity on p-cached for acct-1.
	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer gw-secret")
	hdr.Set("X-MacProvider-Account", "acct-1")
	hdr.Set(internalPrefixCacheHeader, "conv:prefix-phase-1")
	s.prefixAffinityStore(hdr, pCached, "model-a")

	req := chatRequest{
		Model:     "model-a",
		Stream:    true,
		maxTokens: 128,
		Messages:  []chatMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}},
		raw:       []byte(`{"model":"model-a","stream":true,"max_tokens":128,"messages":[{"role":"user","content":"hi"}]}`),
	}

	// 1. Without perf evidence (BasisFallback), prefix-sticky candidate stays first.
	chosen, err := s.selectProviderExcluding(context.Background(), "rid-cold", req, hdr, nil, "2026-12-16", &forwardState{})
	if err != nil || chosen.ProviderID != "p-cached" {
		t.Fatalf("cold fallback: chosen=%q err=%+v, want p-cached", chosen.ProviderID, err)
	}

	// 2. With equal measured perf, PhaseOrder keeps p-cached strictly ahead
	// of p-fast via the bounded +0.25 prefix-reuse bonus (1.25 vs 1.00,
	// outside the 0.85 band).
	for i := 0; i < routing.PerfFreshMinSamples; i++ {
		s.perf.Observe(routing.PerfObservation{ProviderID: "p-cached", Model: "model-a", Streamed: true, PromptTokens: 200, CompletionTokens: 101, TTFTMs: 100, DecodeMs: 1000, At: now})
		s.perf.Observe(routing.PerfObservation{ProviderID: "p-fast", Model: "model-a", Streamed: true, PromptTokens: 200, CompletionTokens: 101, TTFTMs: 100, DecodeMs: 1000, At: now})
	}
	stateComparable := &forwardState{}
	chosen, err = s.selectProviderExcluding(context.Background(), "rid-comparable", req, hdr, nil, "2026-12-16", stateComparable)
	if err != nil || chosen.ProviderID != "p-cached" {
		t.Fatalf("comparable cached node: chosen=%q err=%+v, want p-cached", chosen.ProviderID, err)
	}
	if stateComparable.routeDecision == nil || stateComparable.routeDecision.basis != routing.BasisMeasured {
		t.Fatalf("expected BasisMeasured on comparable cached win, got %+v", stateComparable.routeDecision)
	}

	// 3. With severely degraded measured perf on p-cached vs fast GPU p-fast,
	// PhaseOrder overrides prefix affinity instead of unconditionally bypassing.
	s.perf = routing.NewPerfStore()
	for i := 0; i < routing.PerfFreshMinSamples; i++ {
		s.perf.Observe(routing.PerfObservation{ProviderID: "p-cached", Model: "model-a", Streamed: true, PromptTokens: 200, CompletionTokens: 101, TTFTMs: 2000, DecodeMs: 10000, At: now})
		s.perf.Observe(routing.PerfObservation{ProviderID: "p-fast", Model: "model-a", Streamed: true, PromptTokens: 200, CompletionTokens: 101, TTFTMs: 40, DecodeMs: 500, At: now})
	}
	state := &forwardState{}
	chosen, err = s.selectProviderExcluding(context.Background(), "rid-degraded", req, hdr, nil, "2026-12-16", state)
	if err != nil || chosen.ProviderID != "p-fast" {
		t.Fatalf("degraded cached node: chosen=%q err=%+v, want p-fast", chosen.ProviderID, err)
	}
	if state.routeDecision == nil || state.routeDecision.basis != routing.BasisMeasured {
		t.Fatalf("expected BasisMeasured phase decision, got %+v", state.routeDecision)
	}
}
