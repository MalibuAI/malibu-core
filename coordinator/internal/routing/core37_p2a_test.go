package routing_test

import (
	"math"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/artifactidentity"
	"github.com/augstar/macprovider-coordinator/internal/pool"
	"github.com/augstar/macprovider-coordinator/internal/routing"
)

func TestQuantizationPrecisionRank(t *testing.T) {
	t.Parallel()

	pBF16 := pool.Provider{ModelID: "org/Llama-3.3-70B-Instruct-BF16"}
	pFP8 := pool.Provider{ModelID: "org/Llama-3.3-70B-Instruct-FP8"}
	pQ6 := pool.Provider{ModelID: "org/Llama-3.3-70B-Instruct-Q6_K"}
	pQ4 := pool.Provider{ModelID: "mlx-community/Llama-3.3-70B-Instruct-4bit"}
	pQ2 := pool.Provider{ModelID: "org/Llama-3.3-70B-Instruct-Q2_K"}
	pUnlabelled := pool.Provider{ModelID: "Qwen/Qwen3-32B"}
	pArtifactFP8 := pool.Provider{
		ModelID:          "org/model-70b",
		ArtifactIdentity: &artifactidentity.Binding{Member: artifactidentity.Member{ArtifactID: "model-70b-fp8"}},
	}

	if !(routing.QuantizationPrecisionRank(pBF16) > routing.QuantizationPrecisionRank(pFP8) &&
		routing.QuantizationPrecisionRank(pFP8) > routing.QuantizationPrecisionRank(pQ6) &&
		routing.QuantizationPrecisionRank(pQ6) > routing.QuantizationPrecisionRank(pQ4) &&
		routing.QuantizationPrecisionRank(pQ4) > routing.QuantizationPrecisionRank(pQ2)) {
		t.Fatalf("precision ordering violated: bf16=%v fp8=%v q6=%v q4=%v q2=%v",
			routing.QuantizationPrecisionRank(pBF16), routing.QuantizationPrecisionRank(pFP8),
			routing.QuantizationPrecisionRank(pQ6), routing.QuantizationPrecisionRank(pQ4),
			routing.QuantizationPrecisionRank(pQ2))
	}
	if got := routing.QuantizationPrecisionRank(pUnlabelled); got != 0.50 {
		t.Fatalf("Qwen3-32B precision rank = %v, want neutral 0.50 (must not misread Qwen3 as 3-bit)", got)
	}
	if got := routing.QuantizationPrecisionRank(pArtifactFP8); got != routing.QuantizationPrecisionRank(pFP8) {
		t.Fatalf("artifact-bound FP8 rank = %v, want %v", got, routing.QuantizationPrecisionRank(pFP8))
	}
	// Mixed-label name (e.g. base fp16 quantized to 4bit) uses conservative lower precision.
	pMixed := pool.Provider{ModelID: "org/Llama-3.3-70B-fp16-to-4bit"}
	if got := routing.QuantizationPrecisionRank(pMixed); got != routing.QuantizationPrecisionRank(pQ4) {
		t.Fatalf("mixed fp16-to-4bit rank = %v, want %v", got, routing.QuantizationPrecisionRank(pQ4))
	}
}

func TestObjectiveAccuratePrefersHigherPrecisionAndRespectsEpsilonAndMeasuredBlocks(t *testing.T) {
	t.Parallel()

	p4bit := makeProvider("q4-fast", 250, 70, 8, pool.TierPinned)
	p4bit.ModelID = "mlx-community/Llama-3.3-70B-Instruct-4bit"
	pFP8 := makeProvider("fp8-med", 120, 70, 8, pool.TierPinned)
	pFP8.ModelID = "org/Llama-3.3-70B-Instruct-FP8"
	pBF16 := makeProvider("bf16-slow", 60, 70, 8, pool.TierPinned)
	pBF16.ModelID = "org/Llama-3.3-70B-Instruct-BF16"
	pLarger4bit := makeProvider("405b-q4", 30, 405, 4, pool.TierPinned)
	pLarger4bit.ModelID = "mlx-community/Llama-3.1-405B-4bit"

	cands := []pool.Provider{p4bit, pFP8, pBF16, pLarger4bit}
	routing.SortCandidates(cands, routing.ObjectiveAccurate, routing.DefaultWeights())
	want := []string{"405b-q4", "bf16-slow", "fp8-med", "q4-fast"}
	for i, id := range want {
		if cands[i].ProviderID != id {
			t.Fatalf("index %d: got %s, want %s", i, cands[i].ProviderID, id)
		}
	}

	// ReorderMeasured must not let a faster 4-bit node jump a BF16 node at equal params.
	w := routing.DefaultWeights()
	w.Measured = map[string]float64{
		pBF16.SortKey(): 50,
		p4bit.SortKey(): 400,
	}
	pair := []pool.Provider{pBF16, p4bit}
	routing.ReorderMeasured(pair, routing.ObjectiveAccurate, w)
	if pair[0].ProviderID != "bf16-slow" {
		t.Fatalf("ReorderMeasured allowed 4-bit to jump BF16 under accurate: %v", pair[0].ProviderID)
	}

	// Epsilon cohort excludes 4-bit from BF16's cohort, while keeping equal-precision peers in cohort.
	if routing.InEpsilonCohort(pBF16, p4bit, routing.ObjectiveAccurate, 0.05, routing.DefaultWeights(), nil) {
		t.Fatal("4-bit must not enter BF16 epsilon cohort under accurate")
	}
	pBF16Peer := pBF16
	pBF16Peer.ProviderID = "bf16-peer"
	if !routing.InEpsilonCohort(pBF16, pBF16Peer, routing.ObjectiveAccurate, 0.05, routing.DefaultWeights(), nil) {
		t.Fatal("equal-precision BF16 peer must stay in epsilon cohort under accurate")
	}
}

func TestPhaseOrderWithPrefixBonusIsBoundedAndRespectsSaturation(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	store := routing.NewPerfStore()
	record := func(id string, ttftMs, decodeMs float64) {
		for i := 0; i < routing.PerfFreshMinSamples; i++ {
			store.Observe(routing.PerfObservation{
				ProviderID: id, Model: "model-a",
				Streamed: true, PromptTokens: 200, CompletionTokens: 101,
				TTFTMs: ttftMs, DecodeMs: decodeMs, At: now,
			})
		}
	}

	// 1. Comparable peers: cached slightly slower node wins via bounded +0.25 bonus.
	record("peer-fast", 100, 1000)
	record("peer-cached", 130, 1100)
	pFast := pool.Provider{ProviderID: "peer-fast", AssignedID: "s1", ModelID: "model-a", SlotsTotal: 8, SlotsFree: 8, ThroughputTPSEstimate: 100}
	pCached := pool.Provider{ProviderID: "peer-cached", AssignedID: "s2", ModelID: "model-a", SlotsTotal: 8, SlotsFree: 8, ThroughputTPSEstimate: 90}
	cands := []pool.Provider{pFast, pCached}
	dec := routing.PhaseOrderWithOptions(cands, routing.PhaseInteractive, store, now, 0.5, 0.0, routing.PhaseOptions{
		PrefixBonus: map[string]float64{pCached.SortKey(): routing.PhasePrefixBonus},
	})
	if dec.Basis != routing.BasisMeasured || cands[0].ProviderID != "peer-cached" {
		t.Fatalf("comparable peers: basis=%s first=%s, want measured/peer-cached", dec.Basis, cands[0].ProviderID)
	}

	// 2. Dramatically slower cached node loses even with an attempted oversized bonus (clamped to PhaseMaxPrefixBonus).
	record("gpu-fast", 40, 500)
	record("node-degraded", 2000, 10000)
	gpuFast := pool.Provider{ProviderID: "gpu-fast", AssignedID: "s3", ModelID: "model-a", SlotsTotal: 64, SlotsFree: 64, ThroughputTPSEstimate: 200}
	degraded := pool.Provider{ProviderID: "node-degraded", AssignedID: "s4", ModelID: "model-a", SlotsTotal: 8, SlotsFree: 8, ThroughputTPSEstimate: 10}
	cands2 := []pool.Provider{degraded, gpuFast}
	dec2 := routing.PhaseOrderWithOptions(cands2, routing.PhaseInteractive, store, now, 0.5, 0.0, routing.PhaseOptions{
		PrefixBonus: map[string]float64{degraded.SortKey(): 99.0},
	})
	if dec2.Basis != routing.BasisMeasured || cands2[0].ProviderID != "gpu-fast" {
		t.Fatalf("degraded cached node must not override much faster GPU: basis=%s first=%s scores=%v", dec2.Basis, cands2[0].ProviderID, dec2.Scores)
	}

	// 3. Saturated node (SlotsFree==0) and NaN/+Inf bonus receive zero bonus.
	sat := pCached
	sat.SlotsFree = 0
	cands3 := []pool.Provider{pFast, sat}
	dec3 := routing.PhaseOrderWithOptions(cands3, routing.PhaseInteractive, store, now, 0.5, 0.0, routing.PhaseOptions{
		PrefixBonus: map[string]float64{sat.SortKey(): routing.PhasePrefixBonus, pFast.SortKey(): math.NaN()},
	})
	if dec3.Scores[sat.SortKey()] >= dec3.Scores[pFast.SortKey()] {
		t.Fatalf("saturated node must not receive prefix bonus: scores=%v", dec3.Scores)
	}
}
