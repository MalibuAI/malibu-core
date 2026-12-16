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
)

func TestProviderContextSufficientReservesEffectiveMaxTokens(t *testing.T) {
	t.Parallel()

	// 30k prompt + 8k max_tokens = 38192 required: must reject 32k node, accept 64k node.
	checker := &eligibilityCtx{estimatedTokens: 30000, effectiveMaxTokens: 8192}
	if checker.ProviderContextSufficient(pool.Provider{MaxContextTokens: 32768}) {
		t.Fatal("32k provider must be rejected for 30k prompt + 8192 max_tokens")
	}
	if checker.contextRejectedCapacity != 32768 {
		t.Fatalf("contextRejectedCapacity = %d, want 32768", checker.contextRejectedCapacity)
	}
	if checker.ProviderContextSufficient(pool.Provider{MaxContextTokens: 38191}) {
		t.Fatal("provider 1 token below exact prompt+max_tokens boundary must be rejected")
	}
	if !checker.ProviderContextSufficient(pool.Provider{MaxContextTokens: 38192}) {
		t.Fatal("provider at exact prompt+max_tokens boundary must be accepted")
	}
	if !checker.ProviderContextSufficient(pool.Provider{MaxContextTokens: 65536}) {
		t.Fatal("64k provider must be accepted for 30k prompt + 8192 max_tokens")
	}

	// Absent max_tokens (effectiveMaxTokens == 0) checks prompt tokens only.
	noMax := &eligibilityCtx{estimatedTokens: 30000}
	if !noMax.ProviderContextSufficient(pool.Provider{MaxContextTokens: 32768}) {
		t.Fatal("32k provider must be accepted when max_tokens is absent and prompt fits")
	}
}

func TestEffectiveRequestMaxTokensParsingAndHeaderClamp(t *testing.T) {
	t.Parallel()

	// Explicit max_tokens clamped by gateway header.
	hdr := http.Header{}
	hdr.Set(effectiveMaxOutputTokensHeader, "4096")
	req := chatRequest{maxTokens: 8192}
	if got := effectiveRequestMaxTokens(req, hdr); got != 4096 {
		t.Fatalf("clamped max_tokens = %d, want 4096", got)
	}

	// Absent max_tokens stays 0 even when gateway sends a plan ceiling header.
	absent := chatRequest{raw: []byte(`{"model":"model-a","messages":[{"role":"user","content":"hi"}]}`)}
	if got := effectiveRequestMaxTokens(absent, hdr); got != 0 {
		t.Fatalf("absent max_tokens = %d, want 0", got)
	}

	// max_completion_tokens is respected when max_tokens is absent, and when
	// both are present the larger explicit budget is reserved (clamped by header).
	completionOnly := chatRequest{raw: []byte(`{"model":"model-a","max_completion_tokens":8000,"messages":[{"role":"user","content":"hi"}]}`)}
	if got := effectiveRequestMaxTokens(completionOnly, nil); got != 8000 {
		t.Fatalf("max_completion_tokens = %d, want 8000", got)
	}
	if got := effectiveRequestMaxTokens(completionOnly, hdr); got != 4096 {
		t.Fatalf("clamped max_completion_tokens = %d, want 4096", got)
	}
	both := chatRequest{maxTokens: 10, raw: []byte(`{"model":"model-a","max_tokens":10,"max_completion_tokens":8000,"messages":[{"role":"user","content":"hi"}]}`)}
	if got := effectiveRequestMaxTokens(both, nil); got != 8000 {
		t.Fatalf("both max_tokens and max_completion_tokens = %d, want 8000", got)
	}
	if got := effectiveRequestMaxTokens(both, hdr); got != 4096 {
		t.Fatalf("clamped both = %d, want 4096", got)
	}
}

func TestSelectProviderExcludes32kNodeWhenPromptPlusMaxTokensExceedsWindow(t *testing.T) {
	t.Parallel()

	registry := pool.NewRegistry(nil)
	now := time.Now().UTC()
	small := pool.Provider{
		ProviderID: "p-32k", AssignedID: "s-32k", ModelID: "model-a",
		State: pool.StateReady, AuthState: pool.AuthBearerValidated,
		MaxContextTokens: 32768, MaxConcurrency: 4, SlotsTotal: 4, SlotsFree: 4,
		ThroughputTPSEstimate: 200,
	}
	large := pool.Provider{
		ProviderID: "p-128k", AssignedID: "s-128k", ModelID: "model-a",
		State: pool.StateReady, AuthState: pool.AuthBearerValidated,
		MaxContextTokens: 131072, MaxConcurrency: 4, SlotsTotal: 4, SlotsFree: 4,
		ThroughputTPSEstimate: 100,
	}
	registry.Register(&small, nil)
	registry.Register(&large, nil)
	s := NewServer(registry, zerolog.Nop(), now)

	// ~30k prompt tokens (120k chars / 4) + 8192 max_tokens > 32768.
	longContent := make([]byte, 120000)
	for i := range longContent {
		longContent[i] = 'a'
	}
	req := chatRequest{
		Model:     "model-a",
		maxTokens: 8192,
		Messages:  []chatMessage{{Role: "user", Content: json.RawMessage(`"` + string(longContent) + `"`)}},
		raw:       []byte(`{"model":"model-a","max_tokens":8192,"messages":[{"role":"user","content":"` + string(longContent) + `"}]}`),
	}

	chosen, routeErr := s.selectProviderExcluding(context.Background(), "rid-ctx", req, http.Header{}, nil, "2026-10-13", &forwardState{})
	if routeErr != nil {
		t.Fatalf("unexpected route error: %+v", routeErr)
	}
	if chosen.ProviderID != "p-128k" {
		t.Fatalf("chosen = %q, want p-128k (32k node would truncate)", chosen.ProviderID)
	}

	// Pinning the 32k node directly must also fail with 413 context_exceeds_capacity.
	pinHdr := http.Header{}
	pinHdr.Set("X-MacProvider-Provider", "p-32k")
	_, routeErr = s.selectProviderExcluding(context.Background(), "rid-ctx-pin", req, pinHdr, nil, "2026-10-13", &forwardState{})
	if routeErr == nil || routeErr.status != http.StatusRequestEntityTooLarge || routeErr.code != "context_exceeds_capacity" {
		t.Fatalf("pinned 32k routeErr = %+v, want 413 context_exceeds_capacity", routeErr)
	}
}

func TestMergeModelCapabilitiesIntersectsHeterogeneousPool(t *testing.T) {
	t.Parallel()

	native := pool.Provider{
		ProviderID:       "p-native",
		ModelID:          "qwen/qwen3.5-27b",
		BinaryVersion:    "1.8.300",
		MaxContextTokens: 131072,
		InferencePath:    pool.InferencePathWSTunneled,
		EHBPKeyID:        "k1",
		EHBPKeyConfig:    []byte("cfg"),
		ToolSelectionCapabilities: []pool.ToolSelectionCapability{{
			ModelID:    "qwen/qwen3.5-27b",
			Runtime:    engineClassNative,
			Validation: "schema-holdback-v1",
			Modes:      []string{"auto", "none", "required", "named"},
		}},
	}
	external := pool.Provider{
		ProviderID:       "p-external",
		ModelID:          "qwen/qwen3.5-27b",
		RuntimeSource:    "llamacpp_loopback",
		MaxContextTokens: 32768,
	}

	caps := mergeModelCapabilities(nil, native, true)
	if !caps.Tools || !caps.Reasoning || !caps.ResponseFormat || !caps.Vision || !caps.EHBP || caps.ContextLength != 131072 {
		t.Fatalf("single native caps = %+v", caps)
	}

	caps = mergeModelCapabilities(caps, external, false)
	if caps.Tools || len(caps.ToolChoice) != 0 {
		t.Fatalf("heterogeneous pool must not advertise tools when external candidate lacks it: %+v", caps)
	}
	if caps.Reasoning {
		t.Fatalf("heterogeneous pool must not advertise reasoning: %+v", caps)
	}
	if caps.ResponseFormat {
		t.Fatalf("heterogeneous pool must not advertise response_format: %+v", caps)
	}
	if caps.Vision || caps.EHBP {
		t.Fatalf("heterogeneous pool must intersect vision and ehbp: %+v", caps)
	}
	if caps.ContextLength != 32768 {
		t.Fatalf("heterogeneous pool context_length = %d, want 32768 (min)", caps.ContextLength)
	}

	// Zero-context (unknown) member must not clobber a known positive context length.
	unknownCtx := pool.Provider{ProviderID: "p-zero", ModelID: "qwen/qwen3.5-27b", MaxContextTokens: 0}
	caps = mergeModelCapabilities(caps, unknownCtx, false)
	if caps.ContextLength != 32768 {
		t.Fatalf("zero-context member clobbered context_length = %d, want 32768", caps.ContextLength)
	}
}

func TestExternalRuntimePlainToolsWithoutProbedCapabilitiesStaysRoutable(t *testing.T) {
	t.Parallel()

	unprobed := pool.Provider{
		ProviderID: "p-ext-legacy", AssignedID: "s-ext-legacy", ModelID: "qwen/qwen3.5-27b",
		RuntimeSource: "llamacpp_loopback", State: pool.StateReady, AuthState: pool.AuthBearerValidated,
		MaxContextTokens: 65536, MaxConcurrency: 4, SlotsTotal: 4, SlotsFree: 4,
	}
	probedWithoutTools := unprobed
	probedWithoutTools.ProviderID = "p-ext-no-tools"
	probedWithoutTools.ProbedCapabilitiesReported = true
	probedWithoutTools.ProbedCapabilities = []pool.ProbedCapability{{
		ModelID: "qwen/qwen3.5-27b",
		Params:  []string{pool.ProbedParamJSONObject},
	}}

	toolsReq := chatRequest{
		Model:         "qwen/qwen3.5-27b",
		declaresTools: true,
		Messages:      []chatMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}},
		raw:           []byte(`{"model":"qwen/qwen3.5-27b","tools":[{"type":"function","function":{"name":"f"}}],"messages":[{"role":"user","content":"hi"}]}`),
	}
	if !providerToolGrammarEligible(unprobed) {
		t.Fatal("unprobed external runtime must remain eligible for plain tools")
	}
	if providerParsesToolGrammar(unprobed) {
		t.Fatal("unprobed external runtime must not advertise tools via providerParsesToolGrammar")
	}
	probedWithTools := unprobed
	probedWithTools.ProbedCapabilitiesReported = true
	probedWithTools.ProbedCapabilities = []pool.ProbedCapability{{
		ModelID: "qwen/qwen3.5-27b",
		Params:  []string{pool.ProbedParamTools},
	}}
	if !providerParsesToolGrammar(probedWithTools) {
		t.Fatal("probed external runtime with tools param must pass providerParsesToolGrammar")
	}
	if providerParsesToolGrammar(probedWithoutTools) {
		t.Fatal("probed external runtime without tools param must fail providerParsesToolGrammar")
	}
	filtered, rejected := filterProbedCapabilityCandidatesForModel([]pool.Provider{unprobed, probedWithoutTools}, toolsReq, func(p pool.Provider) bool {
		return p.ModelID == toolsReq.Model
	})
	if rejected || len(filtered) != 1 || filtered[0].ProviderID != "p-ext-legacy" {
		t.Fatalf("filtered=%+v rejected=%v, want only unprobed external runtime", filtered, rejected)
	}
	s := &Server{}
	if !s.canServeBuild(unprobed, toolsReq, 100, requiredProbedParams(toolsReq)) {
		t.Fatal("unprobed external runtime must remain servable in canServeBuild for plain tools")
	}
	if s.canServeBuild(probedWithoutTools, toolsReq, 100, requiredProbedParams(toolsReq)) {
		t.Fatal("probed external runtime without tools param must be rejected in canServeBuild")
	}

	// Shard group head and pinned incompatible provider must reject plain tools.
	shardHead := pool.Provider{
		ProviderID: "p-shard-head", AssignedID: "s-shard-head", ModelID: "qwen/qwen3.5-27b",
		ShardGroupHeadV1: true, State: pool.StateReady, AuthState: pool.AuthBearerValidated,
		MaxContextTokens: 65536, MaxConcurrency: 4, SlotsTotal: 4, SlotsFree: 4,
	}
	if providerToolGrammarEligible(shardHead) {
		t.Fatal("shard group head must not be tool-grammar eligible")
	}
	oldNative := pool.Provider{
		ProviderID: "p-old-glm", AssignedID: "s-old-glm", ModelID: "zai-org/glm-5.3-flash",
		BinaryVersion: "1.8.0", State: pool.StateReady, AuthState: pool.AuthBearerValidated,
		MaxContextTokens: 65536, MaxConcurrency: 4, SlotsTotal: 4, SlotsFree: 4,
	}
	registry := pool.NewRegistry(nil)
	registry.Register(&oldNative, nil)
	srv := NewServer(registry, zerolog.Nop(), time.Now().UTC())
	glmToolsReq := chatRequest{
		Model:                "zai-org/glm-5.3-flash",
		declaresTools:        true,
		multiTurnToolHistory: true, // set by handleChatCompletions whenever declaresTools is true
		Messages:             []chatMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}},
		raw:                  []byte(`{"model":"zai-org/glm-5.3-flash","tools":[{"type":"function","function":{"name":"f"}}],"messages":[{"role":"user","content":"hi"}]}`),
	}
	for _, hdrName := range []string{"X-MacProvider-Provider", "X-MacProvider-Session"} {
		hdr := http.Header{}
		if hdrName == "X-MacProvider-Provider" {
			hdr.Set(hdrName, "p-old-glm")
		} else {
			hdr.Set(hdrName, "s-old-glm")
		}
		if _, err := srv.selectProviderExcluding(context.Background(), "rid-pin-tools", glmToolsReq, hdr, nil, "2026-10-13", &forwardState{}); err == nil || err.code != "tool_grammar_provider_unavailable" {
			t.Fatalf("%s pinned incompatible plain tools err = %+v, want tool_grammar_provider_unavailable", hdrName, err)
		}
	}
}

func TestSelectProviderEnforcesResponseFormatAndReasoningEffortCapabilities(t *testing.T) {
	t.Parallel()

	registry := pool.NewRegistry(nil)
	now := time.Now().UTC()
	native := pool.Provider{
		ProviderID: "p-native", AssignedID: "s-native", ModelID: "qwen/qwen3.5-27b",
		BinaryVersion: "1.8.300", State: pool.StateReady, AuthState: pool.AuthBearerValidated,
		MaxContextTokens: 131072, MaxConcurrency: 4, SlotsTotal: 4, SlotsFree: 4,
		ThroughputTPSEstimate: 50,
	}
	external := pool.Provider{
		ProviderID: "p-ext", AssignedID: "s-ext", ModelID: "qwen/qwen3.5-27b",
		RuntimeSource: "llamacpp_loopback", State: pool.StateReady, AuthState: pool.AuthBearerValidated,
		MaxContextTokens: 131072, MaxConcurrency: 4, SlotsTotal: 4, SlotsFree: 4,
		ThroughputTPSEstimate: 250, // faster than native, so would win without capability filtering
	}
	registry.Register(&native, nil)
	registry.Register(&external, nil)
	s := NewServer(registry, zerolog.Nop(), now)

	// 1. response_format routes to native, not faster unprobed external.
	rfReq := chatRequest{
		Model:            "qwen/qwen3.5-27b",
		structuredOutput: true,
		Messages:         []chatMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}},
		raw:              []byte(`{"model":"qwen/qwen3.5-27b","response_format":{"type":"json_object"},"messages":[{"role":"user","content":"hi"}]}`),
	}
	chosen, routeErr := s.selectProviderExcluding(context.Background(), "rid-rf", rfReq, http.Header{}, nil, "2026-10-13", &forwardState{})
	if routeErr != nil || chosen.ProviderID != "p-native" {
		t.Fatalf("response_format: chosen=%q err=%+v, want p-native", chosen.ProviderID, routeErr)
	}

	// 2. reasoning_effort routes to native, not faster unprobed external.
	reReq := chatRequest{
		Model:    "qwen/qwen3.5-27b",
		Messages: []chatMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}},
		raw:      []byte(`{"model":"qwen/qwen3.5-27b","reasoning_effort":"high","messages":[{"role":"user","content":"hi"}]}`),
	}
	chosen, routeErr = s.selectProviderExcluding(context.Background(), "rid-re", reReq, http.Header{}, nil, "2026-10-13", &forwardState{})
	if routeErr != nil || chosen.ProviderID != "p-native" {
		t.Fatalf("reasoning_effort: chosen=%q err=%+v, want p-native", chosen.ProviderID, routeErr)
	}

	// 3. Pinning the incompatible external provider fails closed with 400.
	pinHdr := http.Header{}
	pinHdr.Set("X-MacProvider-Provider", "p-ext")
	if _, err := s.selectProviderExcluding(context.Background(), "rid-rf-pin", rfReq, pinHdr, nil, "2026-10-13", &forwardState{}); err == nil || err.code != "unsupported_response_format" {
		t.Fatalf("pinned external response_format err = %+v, want unsupported_response_format", err)
	}
	if _, err := s.selectProviderExcluding(context.Background(), "rid-re-pin", reReq, pinHdr, nil, "2026-10-13", &forwardState{}); err == nil || err.code != "unsupported_reasoning_effort" {
		t.Fatalf("pinned external reasoning_effort err = %+v, want unsupported_reasoning_effort", err)
	}

	// 4. Requesting tool_choice=required on a served model when no provider
	// supports guaranteed tool selection must return 400 unsupported_tool_choice.
	tcReq := chatRequest{
		Model:         "qwen/qwen3.5-27b",
		toolSelection: &toolSelectionPolicy{mode: "required"},
		raw:           []byte(`{"model":"qwen/qwen3.5-27b","tool_choice":"required","messages":[{"role":"user","content":"hi"}]}`),
	}
	if _, err := s.selectProviderExcluding(context.Background(), "rid-tc-none", tcReq, http.Header{}, nil, "2026-10-13", &forwardState{}); err == nil || err.status != http.StatusBadRequest || err.code != "unsupported_tool_choice" {
		t.Fatalf("served model without tool_choice support err = %+v, want 400 unsupported_tool_choice", err)
	}

	// 5. Model class with a mix of compatible and incompatible members routes
	// tool_choice=required strictly to the compatible member.
	compat := pool.Provider{
		ProviderID: "p-compat", AssignedID: "s-compat", ModelID: "model-b",
		BinaryVersion: "1.8.300", State: pool.StateReady, AuthState: pool.AuthBearerValidated,
		MaxContextTokens: 131072, MaxConcurrency: 4, SlotsTotal: 4, SlotsFree: 4,
		ThroughputTPSEstimate: 50,
		ToolSelectionCapabilities: []pool.ToolSelectionCapability{{
			ModelID: "model-b", Runtime: engineClassNative, Validation: "schema-holdback-v1",
			Modes: []string{"auto", "none", "required", "named"},
		}},
	}
	registry.Register(&compat, nil)
	sClass := NewServer(registry, zerolog.Nop(), now, WithRoutingConfig(config.RoutingConfig{
		ModelClasses: map[string]config.ModelClassConfig{
			"mixed-class": {Models: []string{"qwen/qwen3.5-27b", "model-b"}, Objective: "default"},
		},
	}))
	classTCReq := chatRequest{
		Model:         "mixed-class",
		toolSelection: &toolSelectionPolicy{mode: "required"},
		Messages:      []chatMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}},
		raw:           []byte(`{"model":"mixed-class","tool_choice":"required","messages":[{"role":"user","content":"hi"}]}`),
	}
	chosen, routeErr = sClass.selectProviderExcluding(context.Background(), "rid-class-tc", classTCReq, http.Header{}, nil, "2026-10-13", &forwardState{})
	if routeErr != nil || chosen.ProviderID != "p-compat" {
		t.Fatalf("mixed model class tool_choice=required: chosen=%q err=%+v, want p-compat", chosen.ProviderID, routeErr)
	}

	// 6. Requesting an absent/unserved model with tool_choice, response_format,
	// or reasoning_effort must not produce a spurious 400 capability error.
	for _, unserved := range []chatRequest{
		{Model: "unserved-model", toolSelection: &toolSelectionPolicy{mode: "required"}, raw: []byte(`{"model":"unserved-model","tool_choice":"required","messages":[{"role":"user","content":"hi"}]}`)},
		{Model: "unserved-model", structuredOutput: true, raw: []byte(`{"model":"unserved-model","response_format":{"type":"json_object"},"messages":[{"role":"user","content":"hi"}]}`)},
		{Model: "unserved-model", raw: []byte(`{"model":"unserved-model","reasoning_effort":"high","messages":[{"role":"user","content":"hi"}]}`)},
	} {
		if _, err := s.selectProviderExcluding(context.Background(), "rid-unserved", unserved, http.Header{}, nil, "2026-10-13", &forwardState{}); err == nil || err.status == http.StatusBadRequest {
			t.Fatalf("unserved model must not return 400 capability error, got %+v", err)
		}
	}

	// 7. A model served only by a draining/offline provider must return 503
	// no_provider_available rather than a permanent 400 capability error.
	draining := pool.Provider{
		ProviderID: "p-draining", AssignedID: "s-draining", ModelID: "draining-model",
		RuntimeSource: "llamacpp_loopback", State: pool.StateDraining, AuthState: pool.AuthBearerValidated,
		MaxContextTokens: 65536, MaxConcurrency: 4, SlotsTotal: 4, SlotsFree: 4,
	}
	registry.Register(&draining, nil)
	drainingRF := chatRequest{
		Model:            "draining-model",
		structuredOutput: true,
		raw:              []byte(`{"model":"draining-model","response_format":{"type":"json_object"},"messages":[{"role":"user","content":"hi"}]}`),
	}
	if _, err := s.selectProviderExcluding(context.Background(), "rid-draining", drainingRF, http.Header{}, nil, "2026-10-13", &forwardState{}); err == nil || err.status == http.StatusBadRequest {
		t.Fatalf("draining-only model must not return 400 capability error, got %+v", err)
	}
}

func TestObjectiveDefaultSelectionSpreadsLoadAcrossEqualThroughputNodes(t *testing.T) {
	t.Parallel()

	registry := pool.NewRegistry(nil)
	now := time.Now().UTC()
	g1 := pool.Provider{
		ProviderID: "gpu-1", AssignedID: "s-1", ModelID: "model-a",
		State: pool.StateReady, AuthState: pool.AuthBearerValidated,
		MaxContextTokens: 65536, MaxConcurrency: 64, SlotsTotal: 64, SlotsFree: 64,
		ThroughputTPSEstimate: 200,
	}
	g2 := pool.Provider{
		ProviderID: "gpu-2", AssignedID: "s-2", ModelID: "model-a",
		State: pool.StateReady, AuthState: pool.AuthBearerValidated,
		MaxContextTokens: 65536, MaxConcurrency: 64, SlotsTotal: 64, SlotsFree: 64,
		ThroughputTPSEstimate: 200,
	}
	registry.Register(&g1, nil)
	registry.Register(&g2, nil)
	s := NewServer(registry, zerolog.Nop(), now, WithRoutingConfig(config.RoutingConfig{
		StickyEnabled:    true,
		StickyTTLS:       1800,
		StickyMaxEntries: 1000,
		TiebreakEpsilon:  0.10,
	}))
	req := chatRequest{
		Model:    "model-a",
		Messages: []chatMessage{{Role: "user", Content: json.RawMessage(`"hi"`)}},
		raw:      []byte(`{"model":"model-a","messages":[{"role":"user","content":"hi"}]}`),
	}

	// First selection picks gpu-1; once gpu-1 drops to 63 free slots, the next
	// selection spreads to gpu-2 (64 free slots) instead of herding on gpu-1.
	first, err := s.selectProviderExcluding(context.Background(), "rid-spread-1", req, http.Header{}, nil, "2026-10-13", &forwardState{})
	if err != nil {
		t.Fatalf("first select err = %+v", err)
	}
	free63 := 63
	registry.ApplyStateUpdate(first.ProviderID, first.AssignedID, pool.StateUpdate{State: pool.StateReady, SlotsFree: &free63, At: now})
	second, err := s.selectProviderExcluding(context.Background(), "rid-spread-2", req, http.Header{}, nil, "2026-10-13", &forwardState{})
	if err != nil {
		t.Fatalf("second select err = %+v", err)
	}
	if second.ProviderID == first.ProviderID {
		t.Fatalf("load herded onto %q despite other equal-throughput GPU having more headroom", first.ProviderID)
	}
}
