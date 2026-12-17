package routing

import (
	"math"
	"sort"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/pool"
)

// Phase is the SPEC-002-R006 request shape.
type Phase string

const (
	PhaseInteractive Phase = "interactive"
	PhaseLongInput   Phase = "long_input"
	PhaseThroughput  Phase = "throughput"
)

// Basis names why the order was chosen (SPEC-002-R007).
type Basis string

const (
	BasisMeasured Basis = "measured"
	BasisExplore  Basis = "explore"
	BasisFallback Basis = "fallback"
	BasisPinned   Basis = "pinned"
)

const (
	PhaseDefaultMaxOut        = 512
	PhaseLongInputMinTokens   = 2048
	PhaseLongInputOutputRatio = 4
	PhaseBandFraction         = 0.85
	PhaseExplorationShare     = 0.10
	// PhasePrefixBonus is the default bounded score bonus granted inside
	// PhaseOrder to a non-saturated candidate holding a warm prefix cache for
	// the request (#37 P2a). Large enough to prefer KV-cache reuse over
	// comparable peers without overriding dramatically faster/lower-TTFT nodes.
	PhasePrefixBonus = 0.25
	// PhaseMaxPrefixBonus caps any caller-supplied prefix bonus so prefix
	// affinity can never dominate phase scoring unconditionally.
	PhaseMaxPrefixBonus = 0.35
)

// PhaseOptions configures optional scoring adjustments for PhaseOrderWithOptions.
type PhaseOptions struct {
	// PrefixBonus maps pool.Provider.SortKey() -> bounded bonus in [0, PhaseMaxPrefixBonus]
	// for non-saturated candidates with warm prefix-cache affinity.
	PrefixBonus map[string]float64
}

// ClassifyPhase maps the request shape onto a phase. maxOut <= 0 means the
// buyer sent no max_tokens.
func ClassifyPhase(inputTokens, maxOut int, stream bool) Phase {
	if maxOut <= 0 {
		maxOut = PhaseDefaultMaxOut
	}
	// Divide rather than multiply, so a huge max_tokens cannot overflow.
	if inputTokens >= PhaseLongInputMinTokens && maxOut <= inputTokens/PhaseLongInputOutputRatio {
		return PhaseLongInput
	}
	if stream {
		return PhaseInteractive
	}
	return PhaseThroughput
}

// PhaseDecision is the outcome of PhaseOrder. Scores and Evidence are keyed
// by pool.Provider.SortKey(); only candidates fresh for the phase appear in
// them.
type PhaseDecision struct {
	Phase      Phase
	Basis      Basis
	Candidates int
	Fresh      int
	Scores     map[string]float64
	Evidence   map[string]PerfEvidence
}

// PhaseOrder reorders the objective-sorted candidates by phase without adding
// or removing any. exploreDraw and bandDraw are per-request draws in [0,1).
// Records are looked up by each candidate's provider and served model.
func PhaseOrder(candidates []pool.Provider, phase Phase, store *PerfStore, now time.Time, exploreDraw, bandDraw float64) PhaseDecision {
	return PhaseOrderWithOptions(candidates, phase, store, now, exploreDraw, bandDraw, PhaseOptions{})
}

// PhaseOrderWithOptions reorders the objective-sorted candidates by phase with
// optional bounded prefix-cache affinity bonuses applied inside scoring.
func PhaseOrderWithOptions(candidates []pool.Provider, phase Phase, store *PerfStore, now time.Time, exploreDraw, bandDraw float64, opts PhaseOptions) PhaseDecision {
	decision := PhaseDecision{Phase: phase, Basis: BasisFallback, Candidates: len(candidates), Scores: map[string]float64{}, Evidence: map[string]PerfEvidence{}}
	if len(candidates) == 0 || store == nil {
		return decision
	}
	records := store.LookupCandidates(candidates)
	var fresh, unmeasured []pool.Provider
	for _, p := range candidates {
		if e, ok := records[p.SortKey()]; ok && e.FreshFor(phase, now) {
			fresh = append(fresh, p)
			decision.Evidence[p.SortKey()] = e
			continue
		}
		unmeasured = append(unmeasured, p)
	}
	decision.Fresh = len(fresh)
	if len(fresh) == 0 {
		return decision
	}
	scorePhase(fresh, phase, decision.Evidence, decision.Scores, now, opts.PrefixBonus)
	sort.SliceStable(fresh, func(i, j int) bool {
		return decision.Scores[fresh[i].SortKey()] > decision.Scores[fresh[j].SortKey()]
	})
	if len(unmeasured) > 0 && exploreDraw < PhaseExplorationShare {
		decision.Basis = BasisExplore
		copy(candidates, append(unmeasured, fresh...))
		return decision
	}
	if len(fresh) < 2 {
		return decision
	}
	best := decision.Scores[fresh[0].SortKey()]
	band := 1
	for band < len(fresh) && decision.Scores[fresh[band].SortKey()] >= PhaseBandFraction*best {
		band++
	}
	pick := int(bandDraw * float64(band))
	if pick >= band {
		pick = band - 1
	}
	if pick < 0 {
		pick = 0
	}
	if pick != 0 {
		chosen := fresh[pick]
		copy(fresh[1:pick+1], fresh[0:pick])
		fresh[0] = chosen
	}
	decision.Basis = BasisMeasured
	copy(candidates, append(fresh, unmeasured...))
	return decision
}

func freeShare(p pool.Provider) float64 {
	if p.SlotsTotal <= 0 {
		return 0
	}
	return clampFloat(float64(p.SlotsFree)/float64(p.SlotsTotal), 0, 1)
}

// scorePhase scores candidates that are fresh for phase. A secondary signal
// not observed within PerfFreshMaxAge contributes 0, never a favourable value.
// Non-saturated candidates with an entry in prefixBonus receive a bounded
// additive bonus (capped at PhaseMaxPrefixBonus).
func scorePhase(fresh []pool.Provider, phase Phase, evidence map[string]PerfEvidence, scores map[string]float64, now time.Time, prefixBonus map[string]float64) {
	decode := make(map[string]float64, len(fresh))
	prefill := make(map[string]float64, len(fresh))
	var minTTFT, maxDecode, maxPrefill, maxSlotService float64
	for i, p := range fresh {
		e := evidence[p.SortKey()]
		d := e.decodeAt(now, p.ThroughputTPSEstimate)
		decode[p.SortKey()] = d
		prefill[p.SortKey()] = e.prefillAt(now)
		if i == 0 || e.TTFTMs < minTTFT {
			minTTFT = e.TTFTMs
		}
		maxDecode = math.Max(maxDecode, d)
		maxPrefill = math.Max(maxPrefill, prefill[p.SortKey()])
		maxSlotService = math.Max(maxSlotService, float64(max(p.SlotsFree, 0))*e.ServiceTPS)
	}
	ratio := func(v, best float64) float64 {
		if best <= 0 {
			return 0
		}
		return clampFloat(v/best, 0, 1)
	}
	for _, p := range fresh {
		key := p.SortKey()
		e := evidence[key]
		load := 0.5 + 0.5*freeShare(p)
		var s float64
		switch phase {
		case PhaseLongInput:
			s = (0.8*ratio(prefill[key], maxPrefill) + 0.2*ratio(decode[key], maxDecode)) * load
		case PhaseThroughput:
			s = ratio(float64(max(p.SlotsFree, 0))*e.ServiceTPS, maxSlotService)
		default:
			ttftTerm := 0.0
			if e.TTFTMs > 0 {
				ttftTerm = clampFloat(minTTFT/e.TTFTMs, 0, 1)
			}
			s = (0.5*ttftTerm + 0.5*ratio(decode[key], maxDecode)) * load
		}
		if bonus := prefixBonus[key]; bonus > 0 && p.SlotsFree > 0 && !math.IsNaN(bonus) && !math.IsInf(bonus, 0) {
			s += clampFloat(bonus, 0, PhaseMaxPrefixBonus)
		}
		scores[key] = s
	}
}

// LatencyClass buckets the expected time to first token (SPEC-002-R007):
// input over the prefill average for long_input when prefill is fresh, else
// the TTFT average when TTFT is fresh, else unknown. Decode-only evidence
// says nothing about the first token.
func LatencyClass(phase Phase, inputTokens int, e PerfEvidence, now time.Time) string {
	var ms float64
	switch {
	case phase == PhaseLongInput && e.PrefillFresh(now) && e.PrefillTPS > 0:
		ms = float64(inputTokens) / e.PrefillTPS * 1000
	case e.TTFTFresh(now):
		ms = e.TTFTMs
	default:
		return "unknown"
	}
	switch {
	case ms < 500:
		return "low"
	case ms < 2000:
		return "medium"
	default:
		return "high"
	}
}

// EngineClass returns the buyer-visible engine family of a provider
// (SPEC-002-R007, SPEC-004, malibu-core#40). Only coordinator-verified state
// can name tee_enclave; a provider's self-reported EngineProfile names only
// the native MLX families, so no self-report can claim a TEE or CUDA class.
//
//  1. tee_enclave: admission verified confidential-compute evidence
//     (TEEAttestation is nil unless verified).
//  2. A loopback runtime (RuntimeSource ends in _loopback) is never native
//     MLX: vllm/sglang/llamacpp map to <engine>_cuda only on CUDA hardware,
//     openai_compatible_loopback maps to router_upstream, anything else is
//     unknown.
//  3. A native session reports its EngineProfile MLX family.
//  4. Otherwise unknown.
func EngineClass(p pool.Provider) string {
	if p.TEEAttestation != nil {
		return "tee_enclave"
	}
	if source := strings.ToLower(strings.TrimSpace(p.RuntimeSource)); strings.HasSuffix(source, "_loopback") {
		switch source {
		case "vllm_loopback":
			if isCUDAHardware(p) {
				return "vllm_cuda"
			}
		case "sglang_loopback":
			if isCUDAHardware(p) {
				return "sglang_cuda"
			}
		case "llamacpp_loopback":
			if isCUDAHardware(p) {
				return "llamacpp_cuda"
			}
		case "openai_compatible_loopback":
			return "router_upstream"
		}
		return "unknown"
	}
	if p.EngineProfile != nil {
		switch p.EngineProfile.EngineFamily {
		case "general_mlx", "continuous_batching", "native_mtp":
			return p.EngineProfile.EngineFamily
		}
	}
	return "unknown"
}

// isCUDAHardware reports NVIDIA CUDA hardware: coordinator-verified NVIDIA
// loopback admission, or a hardware-capacity report naming an NVIDIA GPU or
// a CUDA version. It only labels the engine class; it never gates routing.
func isCUDAHardware(p pool.Provider) bool {
	if p.VerifiedNVIDIALoopback {
		return true
	}
	if p.HardwareCapacity == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(p.HardwareCapacity.GPUVendor), "nvidia") ||
		strings.TrimSpace(p.HardwareCapacity.CUDAVersion) != ""
}

// RouteTraceHeader renders the SPEC-002-R007 buyer-visible trace.
func RouteTraceHeader(phase Phase, basis Basis, fresh bool, engine, latency string) string {
	evidence := "none"
	if fresh {
		evidence = "fresh"
	}
	return "v=1; phase=" + string(phase) + "; basis=" + string(basis) + "; evidence=" + evidence + "; engine=" + engine + "; latency=" + latency
}
