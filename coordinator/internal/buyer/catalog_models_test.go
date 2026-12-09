package buyer

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/pool"
	"github.com/rs/zerolog"
)

func TestModelsPublishesIdleRateCardCatalogEntriesAndReasoningMetadata(t *testing.T) {
	registry := pool.NewRegistry([]config.ProviderConfig{
		{ProviderID: "p1", EndpointURL: "https://p1.example"},
		{ProviderID: "p2", EndpointURL: "https://p2.example"},
		{ProviderID: "p3", EndpointURL: "https://p3.example"},
	})
	now := time.Now().UTC()
	registerPoolProvider := func(providerID, assignedID, modelID string) {
		registry.Register(&pool.Provider{
			ProviderID:            providerID,
			AssignedID:            assignedID,
			Hostname:              providerID + ".local",
			ModelID:               modelID,
			ModelParamsB:          35,
			RAMGB:                 64,
			MaxContextTokens:      131072,
			MaxConcurrency:        2,
			SlotsFree:             2,
			SlotsTotal:            2,
			ThroughputTPSEstimate: 30,
			EndpointURL:           "https://" + providerID + ".example",
			Tier:                  pool.TierPinned,
			InferencePath:         pool.InferencePathHTTPForwarding,
			State:                 pool.StateReady,
			LastHeartbeatAt:       now,
			BinaryVersion:         toolGrammarProviderMinVersion,
		}, nil)
	}
	registerPoolProvider("p1", "session-1", "mlx-community/Qwen3.6-35B-A3B-4bit")
	registerPoolProvider("p2", "session-2", "qwen/qwen-4-35b-a3b-uncensored")
	registerPoolProvider("p3", "session-3", "moonshotai/kimi-k3.1-pro-uncensored")

	rewards := config.RewardsConfig{
		RateCard: map[string]config.RateCardEntry{
			"default":                          {PromptCreditsPerMtok: 13500, CompletionCreditsPerMtok: 27000},
			"qwen3.6-35b-a3b":                  {PromptCreditsPerMtok: 80000, CompletionCreditsPerMtok: 720000},
			"zai-org/glm-5.3-flash-uncensored": {PromptCreditsPerMtok: 96000, CompletionCreditsPerMtok: 320000},
			// Routed router-backend model should not leak into coordinator's /v1/models.
			"openai/gpt-6.2-astra": {PromptCreditsPerMtok: 500000, CompletionCreditsPerMtok: 2000000},
		},
	}

	server := NewServer(
		registry,
		zerolog.Nop(),
		time.Unix(1716768000, 0),
		WithBilling(nil, rewards),
	)

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	rr := httptest.NewRecorder()
	server.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("/v1/models status=%d body=%s", rr.Code, rr.Body.String())
	}

	var parsed struct {
		Data []struct {
			ID               string `json:"id"`
			Created          int64  `json:"created"`
			Available        bool   `json:"available"`
			ProviderCount    int    `json:"provider_count"`
			MaxContextTokens int    `json:"max_context_tokens"`
			TotalSlots       int    `json:"total_slots"`
			Capabilities     struct {
				Tools                     bool     `json:"tools"`
				Reasoning                 bool     `json:"reasoning"`
				SupportedReasoningEfforts []string `json:"supported_reasoning_efforts"`
				ReasoningField            string   `json:"reasoning_field"`
				ResponseFormat            bool     `json:"response_format"`
			} `json:"capabilities"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("decode /v1/models: %v", err)
	}

	byID := map[string]int{}
	for i, row := range parsed.Data {
		byID[row.ID] = i
	}
	if _, leaked := byID["openai/gpt-6.2-astra"]; leaked {
		t.Fatalf("router_backend rate-card row leaked into coordinator /v1/models: %s", rr.Body.String())
	}
	if _, leaked := byID["default"]; leaked {
		t.Fatalf("default rate-card row leaked into /v1/models: %s", rr.Body.String())
	}

	glmIdx, ok := byID["zai-org/glm-5.3-flash-uncensored"]
	if !ok {
		t.Fatalf("idle rate-card model zai-org/glm-5.3-flash-uncensored missing from /v1/models: %s", rr.Body.String())
	}
	glm := parsed.Data[glmIdx]
	if glm.Available || glm.ProviderCount != 0 || glm.TotalSlots != 0 {
		t.Fatalf("idle glm availability=%v providers=%d slots=%d, want false/0/0", glm.Available, glm.ProviderCount, glm.TotalSlots)
	}
	if glm.Created != 1794182400 {
		t.Fatalf("idle glm created=%d want 1794182400", glm.Created)
	}
	if glm.MaxContextTokens != 131072 || !glm.Capabilities.Tools || !glm.Capabilities.Reasoning || !glm.Capabilities.ResponseFormat {
		t.Fatalf("idle glm caps/limits unexpected: %+v", glm)
	}
	if glm.Capabilities.ReasoningField != "reasoning_content" || !slices.Equal(glm.Capabilities.SupportedReasoningEfforts, []string{"none", "low", "medium", "high", "max"}) {
		t.Fatalf("idle glm reasoning metadata unexpected: %+v", glm.Capabilities)
	}

	qwenIdx, ok := byID["mlx-community/Qwen3.6-35B-A3B-4bit"]
	if !ok {
		t.Fatalf("active model missing: %s", rr.Body.String())
	}
	qwen := parsed.Data[qwenIdx]
	if !qwen.Available || qwen.ProviderCount != 1 {
		t.Fatalf("active qwen should have available=true and provider_count=1: %+v", qwen)
	}

	// Verify restrictive effort parity with gateway catalog rules.
	capsQwen4 := modelEntry{ID: "qwen/qwen-4-35b-a3b-uncensored", Capabilities: &modelCapabilities{Reasoning: true, ContextLength: 131072}}
	finishModelCapabilities(&capsQwen4)
	if !slices.Equal(capsQwen4.Capabilities.SupportedReasoningEfforts, []string{"none", "low", "high", "xhigh", "max"}) {
		t.Fatalf("coordinator qwen-4 efforts=%v, want [none low high xhigh max]", capsQwen4.Capabilities.SupportedReasoningEfforts)
	}
	capsKimi := modelEntry{ID: "moonshotai/kimi-k3.1-pro-uncensored", Capabilities: &modelCapabilities{Reasoning: true, ContextLength: 131072}}
	finishModelCapabilities(&capsKimi)
	if !slices.Equal(capsKimi.Capabilities.SupportedReasoningEfforts, []string{"low", "high", "max"}) {
		t.Fatalf("coordinator kimi efforts=%v, want [low high max]", capsKimi.Capabilities.SupportedReasoningEfforts)
	}
}
