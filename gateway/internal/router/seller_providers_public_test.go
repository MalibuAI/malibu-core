package router

import (
	"testing"

	"github.com/augstar/macprovider-gateway/internal/sellermarket"
)

// GET /v1/seller/providers lists only providers a seller can use today:
// open for live routing and with at least one live catalog model. Every
// model has a display name, and no upstream model ID is exposed.
func TestSellerProvidersPublicListHidesDeadEnds(t *testing.T) {
	hints := []sellermarket.CatalogModelHint{
		{ModelID: "anthropic/claude-opus-5.5"},
		{ModelID: "google/gemini-4-neon"},
		{ModelID: "openai/gpt-6.2-astra"},
		{ModelID: "qwen/qwen-4-35b-a3b-uncensored"},
	}
	out := publicSellerProviders(sellermarket.BuildCatalogProviders(hints))
	wantVerified := map[string]bool{
		"openai": true, "google_ai_studio": true, "openrouter": true,
		"aws_bedrock_mantle": true, "venice": true, "together": true,
		"groq": true, "alibaba_dashscope_cn": true,
		"akashml": false, "concentrate": false, "bankr": false,
		"uncensored_ai": false, "mordiem": false, "engy": false, "capminal": false,
		"baseten": false, "ollama_cloud": false, "morpheus": false, "cheaperinference": false,
		"jatevo": false, "aiflow": false, "dolphin": false, "blazeapi": false,
		"inferhub": false, "neuralwatt": false, "oneapi": false, "orbio": false,
		"pareto_inference": false, "dot": false, "zerog_compute": false,
		"nararouter": false, "softforge": false,
	}
	listed := map[string]bool{}
	for _, p := range out {
		id, _ := p["id"].(string)
		listed[id] = true
		if live, _ := p["live_routing_supported"].(bool); !live {
			t.Errorf("%s listed without live routing", id)
		}
		verified, ok := p["verified"].(bool)
		if !ok {
			t.Errorf("%s missing boolean verified flag: %v", id, p["verified"])
		} else if want, known := wantVerified[id]; known && verified != want {
			t.Errorf("%s verified = %v, want %v", id, verified, want)
		}
		models, _ := p["supported_models"].([]map[string]string)
		if len(models) == 0 {
			t.Errorf("%s listed with no models", id)
		}
		for _, m := range models {
			if m["display_name"] == "" {
				t.Errorf("%s %s: empty display_name", id, m["model_id"])
			}
			if _, leaked := m["upstream_model_id"]; leaked {
				t.Errorf("%s %s: upstream model id exposed", id, m["model_id"])
			}
		}
	}
	if listed["anthropic"] {
		t.Error("direct Anthropic is not open for live routing and must not be listed")
	}
	// Moonshot, Z.ai, Z.ai Coding, DeepSeek, Fireworks, Mistral and Meta have no model from these hints.
	for _, id := range []string{"moonshot", "zai", "zai_coding", "deepseek", "fireworks", "mistral", "meta_llama"} {
		if listed[id] {
			t.Errorf("%s listed with no live catalog model", id)
		}
	}
	for _, id := range []string{
		"openai", "google_ai_studio", "openrouter", "aws_bedrock_mantle", "venice", "together",
		"groq", "alibaba_dashscope_cn", "akashml", "concentrate", "bankr",
		"uncensored_ai", "mordiem", "engy", "capminal",
		"baseten", "ollama_cloud", "morpheus", "cheaperinference", "jatevo",
		"aiflow", "dolphin", "blazeapi", "inferhub", "neuralwatt",
		"oneapi", "orbio", "pareto_inference", "dot", "zerog_compute",
		"nararouter", "softforge",
	} {
		if !listed[id] {
			t.Errorf("%s missing from the public list", id)
		}
	}
	// The curated allowlist itself is unchanged: Anthropic stays on it.
	if _, ok := sellermarket.LookupProvider("anthropic"); !ok {
		t.Error("anthropic dropped from the curated allowlist")
	}
}

// A provider that has models but is not open for live routing is still left
// out, so the listing never depends on the catalog fan-out alone.
func TestSellerProvidersPublicListNeedsLiveRouting(t *testing.T) {
	models := []sellermarket.ProviderModel{{ModelID: "anthropic/claude-opus-5.5", DisplayName: "Claude Opus 5.5"}}
	specs := []sellermarket.ProviderSpec{
		{ID: "anthropic", LiveRoutingSupported: false, Verified: false, SupportedModels: models},
		{ID: "openrouter", LiveRoutingSupported: true, Verified: true, SupportedModels: models},
		{ID: "community_router", LiveRoutingSupported: true, Verified: false, SupportedModels: models},
	}
	out := publicSellerProviders(specs)
	if len(out) != 2 || out[0]["id"] != "openrouter" || out[0]["verified"] != true || out[1]["id"] != "community_router" || out[1]["verified"] != false {
		t.Fatalf("want openrouter(verified=true) and community_router(verified=false), got %v", out)
	}

	// Verify the remaining direct/specialized labs also emit verified=true when they have a matching catalog model.
	allHints := []sellermarket.CatalogModelHint{
		{ModelID: "z-ai/glm-5.3"},
		{ModelID: "moonshotai/kimi-k3"},
		{ModelID: "deepseek/deepseek-v4"},
		{ModelID: "mistralai/mistral-large"},
		{ModelID: "meta-llama/llama-3.1-8b-instruct"},
	}
	allOut := publicSellerProviders(sellermarket.BuildCatalogProviders(allHints))
	gotVerified := map[string]bool{}
	for _, p := range allOut {
		id, _ := p["id"].(string)
		v, ok := p["verified"].(bool)
		if !ok {
			t.Fatalf("%s missing boolean verified flag", id)
		}
		gotVerified[id] = v
	}
	for _, id := range []string{"zai", "zai_coding", "moonshot", "deepseek", "fireworks", "mistral", "meta_llama"} {
		if !gotVerified[id] {
			t.Errorf("%s expected listed with verified=true, got %v", id, gotVerified[id])
		}
	}
}
