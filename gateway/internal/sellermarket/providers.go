package sellermarket

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	RouteKindOpenAI    = "openai"
	RouteKindAnthropic = "anthropic"

	ProviderCategoryDirectLab       = "direct_lab"
	ProviderCategoryCloudAggregator = "cloud_aggregator"
)

var (
	ErrProviderNotSupported = errors.New("vendor_not_supported")
	ErrProviderProtocol     = errors.New("provider_protocol_unsupported")
	ErrSSRFBlocked          = errors.New("ssrf_blocked")
	ErrInvalidBaseURL       = errors.New("invalid_base_url")
)

// ProviderModel maps a canonical Malibu model ID to the provider's upstream model ID.
type ProviderModel struct {
	ModelID         string `json:"model_id"`
	UpstreamModelID string `json:"upstream_model_id"`
	DisplayName     string `json:"display_name,omitempty"`
}

// CatalogModelHint describes a live Malibu catalog model from router_backend config/discovery.
// DisplayName is the catalog display name when the caller has one; an empty
// DisplayName falls back to CatalogDisplayName(ModelID).
type CatalogModelHint struct {
	ModelID         string
	UpstreamID      string
	UpstreamBaseURL string
	Aliases         []string
	DisplayName     string
}

// ProviderSpec defines a curated, allowlisted seller upstream provider.
type ProviderSpec struct {
	ID                   string `json:"id"`
	Name                 string `json:"name"`
	Category             string `json:"category"`
	BaseURL              string `json:"base_url"`
	RouteKind            string `json:"route_kind"`
	LiveRoutingSupported bool   `json:"live_routing_supported"`
	// Verified marks a curated Tier 1 live-routable provider (major lab, cloud,
	// or primary OpenAI-compatible gateway whose static HTTPS base URL is
	// maintained in the Malibu allowlist; SPEC-056 R002). Tier 2 and
	// non-routable entries stay false.
	Verified        bool            `json:"verified"`
	KeyPrefixHint   string          `json:"key_prefix_hint,omitempty"`
	RequiresRegion  bool            `json:"requires_region,omitempty"`
	AllowedRegions  []string        `json:"allowed_regions,omitempty"`
	SupportedModels []ProviderModel `json:"supported_models"`

	hostPattern *regexp.Regexp
}

var (
	awsRegionRe        = regexp.MustCompile(`^[a-z]{2}-[a-z]+-[0-9]+$`)
	bedrockHostRe      = regexp.MustCompile(`^bedrock-mantle\.[a-z]{2}-[a-z]+-[0-9]+\.api\.aws$`)
	cgnatPrefix        = netip.MustParsePrefix("100.64.0.0/10")
	thisNetPrefix      = netip.MustParsePrefix("0.0.0.0/8")
	benchmarkPrefix    = netip.MustParsePrefix("198.18.0.0/15")
	futureReservedV4   = netip.MustParsePrefix("240.0.0.0/4")
	ipv6NAT64Local     = netip.MustParsePrefix("64:ff9b:1::/48")
	ipv6NAT64WellKnown = netip.MustParsePrefix("64:ff9b::/96")
)

// CuratedProviders returns the curated allowlist of direct labs and surplus-quota
// endpoints without duplicating model IDs/display names (which are owned by catalog/models/**
// per ADR-002 and populated dynamically via BuildCatalogProviders).
func CuratedProviders() []ProviderSpec {
	return []ProviderSpec{
		// Direct labs
		{
			ID:                   "anthropic",
			Name:                 "Anthropic",
			Category:             ProviderCategoryDirectLab,
			BaseURL:              "https://api.anthropic.com/v1",
			RouteKind:            RouteKindAnthropic,
			LiveRoutingSupported: false, // Direct /v1/messages upstream adapter not yet wired; use Bedrock Mantle, Vertex, or OpenRouter.
			Verified:             false,
			KeyPrefixHint:        "sk-ant-",
		},
		{
			ID:                   "openai",
			Name:                 "OpenAI",
			Category:             ProviderCategoryDirectLab,
			BaseURL:              "https://api.openai.com/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             true,
			KeyPrefixHint:        "sk-",
		},
		{
			ID:                   "google_ai_studio",
			Name:                 "Google AI Studio",
			Category:             ProviderCategoryDirectLab,
			BaseURL:              "https://generativelanguage.googleapis.com/v1beta/openai",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             true,
			KeyPrefixHint:        "AIza",
		},
		{
			ID:                   "moonshot",
			Name:                 "Moonshot",
			Category:             ProviderCategoryDirectLab,
			BaseURL:              "https://api.moonshot.ai/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             true,
			KeyPrefixHint:        "sk-",
		},
		{
			ID:                   "zai",
			Name:                 "Z.ai",
			Category:             ProviderCategoryDirectLab,
			BaseURL:              "https://api.z.ai/api/paas/v4",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             true,
			// No hint: Z.ai keys have no fixed prefix.
		},
		{
			ID:                   "zai_coding",
			Name:                 "Z.ai Coding",
			Category:             ProviderCategoryDirectLab,
			BaseURL:              "https://api.z.ai/api/coding/paas/v4",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             true,
			// No hint: Z.ai keys have no fixed prefix.
		},
		{
			ID:                   "mistral",
			Name:                 "Mistral AI",
			Category:             ProviderCategoryDirectLab,
			BaseURL:              "https://api.mistral.ai/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             true,
			// No hint: Mistral keys have no fixed prefix.
		},
		{
			ID:                   "alibaba_dashscope_cn",
			Name:                 "Alibaba DashScope (China)",
			Category:             ProviderCategoryDirectLab,
			BaseURL:              "https://dashscope.aliyuncs.com/compatible-mode/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             true,
			KeyPrefixHint:        "sk-",
		},
		{
			ID:                   "meta_llama",
			Name:                 "Meta Model API",
			Category:             ProviderCategoryDirectLab,
			BaseURL:              "https://api.meta.ai/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             true,
			// No hint: Meta Model API keys have no single fixed prefix.
		},

		// Cloud & aggregator endpoints
		{
			ID:                   "aws_bedrock_mantle",
			Name:                 "AWS Bedrock Mantle",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://bedrock-mantle.us-east-1.api.aws/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             true,
			RequiresRegion:       true,
			AllowedRegions:       []string{"us-east-1", "us-west-2", "eu-west-1", "eu-central-1", "ap-northeast-1"},
			hostPattern:          bedrockHostRe,
			// No hint: Amazon Bedrock API keys come in two forms with
			// different prefixes (long-term "ABSK...", short-term
			// "bedrock-api-key-..."), and both work here.
		},
		{
			ID:                   "venice",
			Name:                 "Venice AI",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://api.venice.ai/api/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             true,
			// No hint: Venice keys still in use carry different prefixes by
			// generation and type, and the oldest have none.
		},
		{
			ID:                   "openrouter",
			Name:                 "OpenRouter",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://openrouter.ai/api/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             true,
			KeyPrefixHint:        "sk-or-",
		},
		{
			ID:                   "together",
			Name:                 "Together",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://api.together.xyz/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             true,
			// No hint: Together project keys start "tgp_v1_" and organization
			// keys "tgo_v1_", so no single prefix covers both.
		},
		{
			ID:                   "fireworks",
			Name:                 "Fireworks",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://api.fireworks.ai/inference/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             true,
			KeyPrefixHint:        "fw_",
		},
		{
			ID:                   "deepseek",
			Name:                 "DeepSeek",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://api.deepseek.com/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             true,
			KeyPrefixHint:        "sk-",
		},
		{
			ID:                   "groq",
			Name:                 "Groq",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://api.groq.com/openai/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             true,
			KeyPrefixHint:        "gsk_",
		},
		{
			ID:                   "akashml",
			Name:                 "AkashML",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://api.akashml.com/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             false,
		},
		{
			ID:                   "concentrate",
			Name:                 "Concentrate.ai",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://api.concentrate.ai/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             false,
		},
		{
			ID:                   "bankr",
			Name:                 "Bankr",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://llm.bankr.bot/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             false,
		},
		{
			ID:                   "uncensored_ai",
			Name:                 "Uncensored AI",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://api.uncensored.com/api/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             false,
		},
		{
			ID:                   "mordiem",
			Name:                 "Mordiem",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://api.mordiem.com/api/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             false,
		},
		{
			ID:                   "engy",
			Name:                 "Engy.ai",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://api.engy.ai/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             false,
		},
		{
			ID:                   "capminal",
			Name:                 "Capminal Gateway",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://gw.capminal.ai/api/inference/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             false,
		},

		// Tier 2 OpenAI-compatible routers and compute hosts (Verified: false)
		{
			ID:                   "baseten",
			Name:                 "Baseten",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://inference.baseten.co/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             false,
		},
		{
			ID:                   "ollama_cloud",
			Name:                 "Ollama Cloud",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://ollama.com/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             false,
		},
		{
			ID:                   "morpheus",
			Name:                 "Morpheus",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://api.mor.org/api/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             false,
		},
		{
			ID:                   "cheaperinference",
			Name:                 "CheaperInference",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://api.cheaperinference.com/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             false,
		},
		{
			ID:                   "jatevo",
			Name:                 "Jatevo",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://jatevo.ai/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             false,
		},
		{
			ID:                   "aiflow",
			Name:                 "Aiflow / Arcflow",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://api.tryaiflow.io/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             false,
		},
		{
			ID:                   "dolphin",
			Name:                 "Dolphin",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://lighthouse.dphn.ai/run/text-v/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             false,
		},
		{
			ID:                   "blazeapi",
			Name:                 "BlazeAPI",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://api.blazeapi.org/paid/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             false,
		},
		{
			ID:                   "inferhub",
			Name:                 "InferHub",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://api.inferhub.dev/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             false,
		},
		{
			ID:                   "neuralwatt",
			Name:                 "NeuralWatt",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://api.neuralwatt.com/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             false,
		},
		{
			ID:                   "oneapi",
			Name:                 "OneAPI",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://api.oneapi.id/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             false,
		},
		{
			ID:                   "orbio",
			Name:                 "Orbio",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://api.orbio.so/api/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             false,
		},
		{
			ID:                   "pareto_inference",
			Name:                 "Pareto Inference",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://api.paretoinference.com/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             false,
		},
		{
			ID:                   "dot",
			Name:                 "Dot",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://api.usedot.xyz/agent/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             false,
		},
		{
			ID:                   "zerog_compute",
			Name:                 "0G Compute Router",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://router-api.0g.ai/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             false,
		},
		{
			ID:                   "nararouter",
			Name:                 "NaraRouter",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://router.bynara.id/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             false,
		},
		{
			ID:                   "softforge",
			Name:                 "SoftForge",
			Category:             ProviderCategoryCloudAggregator,
			BaseURL:              "https://softforge.cc/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			Verified:             false,
		},
	}
}

// LookupProvider returns the ProviderSpec for a curated provider ID.
func LookupProvider(id string) (ProviderSpec, bool) {
	id = strings.ToLower(strings.TrimSpace(id))
	for _, p := range CuratedProviders() {
		if p.ID == id {
			return p, true
		}
	}
	return ProviderSpec{}, false
}

// BuildCatalogProviders maps Malibu's live router_backend catalog models onto
// the curated allowlist so seller offers match canonical Malibu model IDs
// dynamically (rather than stale hardcoded model lists).
func BuildCatalogProviders(catalog []CatalogModelHint) []ProviderSpec {
	providers := CuratedProviders()
	if len(catalog) == 0 {
		return providers
	}
	// Preserve curated per-provider UpstreamModelID & DisplayName overrides so
	// catalog fan-out never clobbers provider-specific IDs (e.g. Bedrock, DeepSeek, Fireworks).
	curatedModels := make(map[string]map[string]ProviderModel, len(providers))
	providerSpecs := make(map[string]ProviderSpec, len(providers))
	for _, p := range providers {
		providerSpecs[p.ID] = p
		m := make(map[string]ProviderModel, len(p.SupportedModels))
		for _, sm := range p.SupportedModels {
			m[strings.ToLower(strings.TrimSpace(sm.ModelID))] = sm
		}
		curatedModels[p.ID] = m
	}

	byProvider := make(map[string][]ProviderModel, len(providers))
	seen := make(map[string]map[string]struct{}, len(providers))
	addModel := func(providerID string, pm ProviderModel, directURLMatch bool) {
		if pSpec, ok := providerSpecs[providerID]; !ok || !pSpec.LiveRoutingSupported {
			return
		}
		if seen[providerID] == nil {
			seen[providerID] = make(map[string]struct{})
		}
		key := strings.ToLower(pm.ModelID)
		if _, exists := seen[providerID][key]; exists {
			return
		}
		if !directURLMatch {
			if curated, ok := curatedModels[providerID][key]; ok {
				if strings.TrimSpace(curated.UpstreamModelID) != "" {
					pm.UpstreamModelID = curated.UpstreamModelID
				}
				if strings.TrimSpace(curated.DisplayName) != "" {
					pm.DisplayName = curated.DisplayName
				}
			} else {
				// Non-curated fallback models must use canonical ModelID on aggregators
				// (never leak an unrelated upstream's vendor-specific UpstreamID) while
				// direct labs strip the leading vendor prefix.
				pm.UpstreamModelID = pm.ModelID
				if pSpec, ok := providerSpecs[providerID]; ok && pSpec.RouteKind == RouteKindOpenAI {
					switch providerID {
					case "openai", "google_ai_studio", "moonshot", "deepseek", "zai", "zai_coding", "mistral", "alibaba_dashscope_cn", "meta_llama":
						if idx := strings.Index(pm.ModelID, "/"); idx >= 0 && idx+1 < len(pm.ModelID) {
							pm.UpstreamModelID = pm.ModelID[idx+1:]
						}
					}
				}
			}
		}
		seen[providerID][key] = struct{}{}
		byProvider[providerID] = append(byProvider[providerID], pm)
	}

	normalized := make([]ProviderModel, len(catalog))

	// Pass 1: Explicit base_url host matches take precedence across all catalog hints
	// so per-upstream overrides (e.g. u[1]) are never masked by earlier family fallbacks.
	for i, hint := range catalog {
		modelID := strings.TrimSpace(hint.ModelID)
		if modelID == "" {
			continue
		}
		upstreamID := strings.TrimSpace(hint.UpstreamID)
		if upstreamID == "" {
			upstreamID = modelID
		}
		lowerBase := strings.ToLower(strings.TrimSpace(hint.UpstreamBaseURL))
		displayName := strings.TrimSpace(hint.DisplayName)
		if displayName == "" {
			displayName = CatalogDisplayName(modelID)
		}
		pm := ProviderModel{
			ModelID:         modelID,
			UpstreamModelID: upstreamID,
			DisplayName:     displayName,
		}
		normalized[i] = pm
		for _, p := range providers {
			if p.hostPattern != nil {
				if u, err := url.Parse(lowerBase); err == nil && p.hostPattern.MatchString(u.Hostname()) {
					addModel(p.ID, pm, true)
				}
			} else if pu, err := url.Parse(strings.ToLower(p.BaseURL)); err == nil {
				if hu, err2 := url.Parse(lowerBase); err2 == nil && hu.Hostname() != "" && strings.EqualFold(hu.Hostname(), pu.Hostname()) {
					huPath := strings.TrimSuffix(hu.Path, "/")
					puPath := strings.TrimSuffix(pu.Path, "/")
					if huPath == puPath || (puPath != "" && strings.HasPrefix(huPath, puPath+"/")) {
						addModel(p.ID, pm, true)
					}
				}
			}
		}
	}

	// Pass 2: Family-based candidate mapping onto OpenAI-compatible curated providers
	// so sellers with cloud credits / aggregators can discover and list live Malibu
	// catalog models. These are candidates only: every offer must still pass
	// Prober.ProbeModel (live completion + reported model match) before entering
	// the routing order book, so unserved models cannot be listed.
	multiAggregators := []string{
		"openrouter", "concentrate", "bankr", "mordiem", "capminal",
		"aiflow", "blazeapi", "oneapi", "orbio", "dot", "nararouter",
	}
	openWeightsAggregators := []string{
		"akashml", "uncensored_ai", "engy",
		"baseten", "ollama_cloud", "morpheus", "cheaperinference", "jatevo",
		"dolphin", "inferhub", "neuralwatt", "pareto_inference", "zerog_compute", "softforge",
	}
	addMany := func(ids []string, pm ProviderModel) {
		for _, id := range ids {
			addModel(id, pm, false)
		}
	}
	for i, hint := range catalog {
		modelID := strings.TrimSpace(hint.ModelID)
		if modelID == "" {
			continue
		}
		lowerModel := strings.ToLower(modelID)
		pm := normalized[i]
		switch {
		case strings.HasPrefix(lowerModel, "anthropic/") || strings.HasPrefix(lowerModel, "claude-"):
			addMany(multiAggregators, pm)
			addModel("aws_bedrock_mantle", pm, false)
			addModel("anthropic", pm, false)
		case strings.HasPrefix(lowerModel, "openai/") || strings.HasPrefix(lowerModel, "gpt-") || strings.HasPrefix(lowerModel, "o3") || strings.HasPrefix(lowerModel, "o4"):
			addModel("openai", pm, false)
			addMany(multiAggregators, pm)
			if strings.HasPrefix(lowerModel, "openai/gpt-oss-") {
				addModel("groq", pm, false)
				addMany(openWeightsAggregators, pm)
			}
		case strings.HasPrefix(lowerModel, "google/") || strings.HasPrefix(lowerModel, "gemini-"):
			addModel("google_ai_studio", pm, false)
			addMany(multiAggregators, pm)
		case strings.HasPrefix(lowerModel, "moonshot") || strings.HasPrefix(lowerModel, "kimi-"):
			addModel("moonshot", pm, false)
			addModel("fireworks", pm, false)
			addMany(openWeightsAggregators, pm)
			addMany(multiAggregators, pm)
		case strings.HasPrefix(lowerModel, "z-ai/") || strings.HasPrefix(lowerModel, "zai/") || strings.HasPrefix(lowerModel, "zai-org/") || strings.HasPrefix(lowerModel, "glm-"):
			addModel("zai", pm, false)
			addModel("zai_coding", pm, false)
			addMany(openWeightsAggregators, pm)
			addMany(multiAggregators, pm)
		case strings.HasPrefix(lowerModel, "deepseek/") || strings.HasPrefix(lowerModel, "deepseek-"):
			addModel("deepseek", pm, false)
			addModel("together", pm, false)
			addModel("fireworks", pm, false)
			addModel("venice", pm, false)
			addModel("aws_bedrock_mantle", pm, false)
			addModel("alibaba_dashscope_cn", pm, false)
			addMany(openWeightsAggregators, pm)
			addMany(multiAggregators, pm)
		case strings.HasPrefix(lowerModel, "qwen/") || strings.HasPrefix(lowerModel, "qwen-"):
			addModel("venice", pm, false)
			addModel("together", pm, false)
			addModel("groq", pm, false)
			addModel("alibaba_dashscope_cn", pm, false)
			addMany(openWeightsAggregators, pm)
			addMany(multiAggregators, pm)
		case strings.HasPrefix(lowerModel, "meta-llama/") || strings.HasPrefix(lowerModel, "llama-"):
			addModel("meta_llama", pm, false)
			addModel("groq", pm, false)
			addModel("together", pm, false)
			addModel("fireworks", pm, false)
			addModel("venice", pm, false)
			addMany(openWeightsAggregators, pm)
			addMany(multiAggregators, pm)
		case strings.HasPrefix(lowerModel, "mistralai/") || strings.HasPrefix(lowerModel, "mistral-"):
			addModel("mistral", pm, false)
			addModel("together", pm, false)
			addMany(multiAggregators, pm)
		case strings.HasPrefix(lowerModel, "x-ai/") || strings.HasPrefix(lowerModel, "grok-"):
			addMany(multiAggregators, pm)
		}
	}

	for i := range providers {
		if liveModels := byProvider[providers[i].ID]; len(liveModels) > 0 {
			providers[i].SupportedModels = liveModels
		}
	}
	return providers
}

// ResolveProviderBaseURL resolves and validates a provider's base URL,
// supporting region selection for AWS Bedrock Mantle and enforcing the static curated allowlist + SSRF guard.
func ResolveProviderBaseURL(providerID, region string) (ProviderSpec, string, error) {
	spec, ok := LookupProvider(providerID)
	if !ok {
		return ProviderSpec{}, "", fmt.Errorf("%w: %q", ErrProviderNotSupported, providerID)
	}
	if !spec.LiveRoutingSupported {
		return ProviderSpec{}, "", fmt.Errorf("%w: %q", ErrProviderProtocol, spec.ID)
	}
	baseURL := spec.BaseURL
	switch spec.ID {
	case "aws_bedrock_mantle":
		r := strings.ToLower(strings.TrimSpace(region))
		if r == "" {
			r = "us-east-1"
		}
		if !awsRegionRe.MatchString(r) || (len(spec.AllowedRegions) > 0 && !slices.Contains(spec.AllowedRegions, r)) {
			return ProviderSpec{}, "", fmt.Errorf("%w: unsupported aws region %q", ErrInvalidBaseURL, region)
		}
		baseURL = fmt.Sprintf("https://bedrock-mantle.%s.api.aws/v1", r)
	}
	if err := ValidateAllowlistedURL(spec, baseURL); err != nil {
		return ProviderSpec{}, "", err
	}
	return spec, baseURL, nil
}

// ValidateAllowlistedURL enforces HTTPS, non-private host, no userinfo/query/fragment,
// and strict membership in the provider's curated host allowlist resolved by spec.ID.
func ValidateAllowlistedURL(spec ProviderSpec, rawURL string) error {
	canonical, ok := LookupProvider(spec.ID)
	if !ok {
		return fmt.Errorf("%w: %s", ErrProviderNotSupported, spec.ID)
	}
	spec = canonical
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidBaseURL, err)
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("%w: scheme must be https", ErrSSRFBlocked)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("%w: userinfo, query, and fragment are not permitted", ErrSSRFBlocked)
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return fmt.Errorf("%w: missing host", ErrSSRFBlocked)
	}
	if port := u.Port(); port != "" && port != "443" {
		return fmt.Errorf("%w: non-443 port blocked", ErrSSRFBlocked)
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if IsPrivateOrBlockedIP(ip) {
			return fmt.Errorf("%w: ip literal %s blocked", ErrSSRFBlocked, host)
		}
		return fmt.Errorf("%w: raw ip literals are not allowlisted", ErrSSRFBlocked)
	}
	if host == "localhost" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return fmt.Errorf("%w: local host blocked", ErrSSRFBlocked)
	}

	if spec.hostPattern != nil {
		if !spec.hostPattern.MatchString(host) {
			return fmt.Errorf("%w: host %q does not match provider %q allowlist", ErrSSRFBlocked, host, spec.ID)
		}
		cleanPath := strings.TrimSuffix(u.Path, "/")
		switch spec.ID {
		case "aws_bedrock_mantle":
			region := strings.TrimPrefix(host, "bedrock-mantle.")
			region = strings.TrimSuffix(region, ".api.aws")
			if len(spec.AllowedRegions) > 0 && !slices.Contains(spec.AllowedRegions, region) {
				return fmt.Errorf("%w: region %q not allowlisted for %q", ErrInvalidBaseURL, region, spec.ID)
			}
			if cleanPath != "/v1" {
				return fmt.Errorf("%w: invalid bedrock path %q", ErrInvalidBaseURL, u.Path)
			}
		}
		return nil
	}
	expected, err := url.Parse(spec.BaseURL)
	if err != nil {
		return fmt.Errorf("%w: invalid spec base url", ErrInvalidBaseURL)
	}
	if !strings.EqualFold(host, expected.Hostname()) {
		return fmt.Errorf("%w: host %q not allowlisted for provider %q", ErrSSRFBlocked, host, spec.ID)
	}
	if reqPath := strings.TrimSuffix(u.Path, "/"); reqPath != strings.TrimSuffix(expected.Path, "/") {
		return fmt.Errorf("%w: path %q not allowlisted for provider %q", ErrInvalidBaseURL, u.Path, spec.ID)
	}
	return nil
}

// IsPrivateOrBlockedIP returns true for loopback, RFC1918 private, link-local,
// cloud metadata (169.254.169.254), multicast, unspecified, CGNAT, or ULA IPs.
func IsPrivateOrBlockedIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	if ip.Is4() && (cgnatPrefix.Contains(ip) || thisNetPrefix.Contains(ip) || benchmarkPrefix.Contains(ip) || futureReservedV4.Contains(ip)) {
		return true
	}
	if ip.Is6() && (ipv6NAT64Local.Contains(ip) || ipv6NAT64WellKnown.Contains(ip)) {
		b := ip.As16()
		return IsPrivateOrBlockedIP(netip.AddrFrom4([4]byte(b[12:16])))
	}
	return false
}

// TransportOptions configures the isolated HTTP transport for seller-key traffic.
type TransportOptions struct {
	LocalEgressIP         string
	ProxyURL              string
	Timeout               time.Duration
	ResponseHeaderTimeout time.Duration
	DisableTotalTimeout   bool
}

// ResolvePublicDialIPs resolves addr's host and rejects the destination if any
// resolved IP is private, loopback, link-local, CGNAT, multicast, or unspecified.
func ResolvePublicDialIPs(ctx context.Context, addr string) ([]netip.Addr, string, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", ErrSSRFBlocked, err)
	}
	if ip, err := netip.ParseAddr(strings.TrimSpace(host)); err == nil {
		if IsPrivateOrBlockedIP(ip) {
			return nil, "", fmt.Errorf("%w: blocked ip %s", ErrSSRFBlocked, ip.String())
		}
		return []netip.Addr{ip.Unmap()}, port, nil
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, "", err
	}
	if len(ips) == 0 {
		return nil, "", fmt.Errorf("%w: no dns results for %s", ErrSSRFBlocked, host)
	}
	for _, ip := range ips {
		if IsPrivateOrBlockedIP(ip) {
			return nil, "", fmt.Errorf("%w: resolved private/blocked ip %s", ErrSSRFBlocked, ip.String())
		}
	}
	return ips, port, nil
}

// NewIsolatedSellerHTTPClient builds an HTTP client dedicated to seller-key
// upstream calls with:
//   - isolated egress IP or proxy if configured
//   - strict TLS certificate verification (TLS >= 1.2)
//   - redirects disabled (http.ErrUseLastResponse)
//   - dial-time SSRF guard blocking private/loopback/metadata IPs (when no external proxy is set)
func NewIsolatedSellerHTTPClient(opts TransportOptions) (*http.Client, error) {
	return newIsolatedSellerHTTPClient(opts, false)
}

func newIsolatedSellerHTTPClient(opts TransportOptions, allowTestLoopback bool) (*http.Client, error) {
	headerTimeout := opts.ResponseHeaderTimeout
	if headerTimeout <= 0 {
		if opts.Timeout > 0 {
			headerTimeout = opts.Timeout
		} else if opts.DisableTotalTimeout {
			headerTimeout = 60 * time.Second
		} else {
			headerTimeout = 10 * time.Second
		}
	}
	clientTimeout := opts.Timeout
	if opts.DisableTotalTimeout {
		clientTimeout = 0
	} else if clientTimeout <= 0 {
		clientTimeout = headerTimeout
	}
	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	if ipStr := strings.TrimSpace(opts.LocalEgressIP); ipStr != "" {
		ip := net.ParseIP(ipStr)
		if ip == nil {
			return nil, fmt.Errorf("invalid seller local egress IP %q", ipStr)
		}
		dialer.LocalAddr = &net.TCPAddr{IP: ip}
	}

	proxyStr := strings.TrimSpace(opts.ProxyURL)
	var proxyURL *url.URL
	if proxyStr != "" {
		pu, err := url.Parse(proxyStr)
		if err != nil || pu.Host == "" || (pu.Scheme != "http" && pu.Scheme != "https" && pu.Scheme != "socks5") {
			return nil, errors.New("invalid seller proxy URL (must be http, https, or socks5 with valid host)")
		}
		proxyURL = pu
	}

	tr := &http.Transport{
		TLSClientConfig: &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: false,
		},
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: headerTimeout,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if allowTestLoopback || proxyURL != nil {
				return dialer.DialContext(ctx, network, addr)
			}
			ips, port, err := ResolvePublicDialIPs(ctx, addr)
			if err != nil {
				return nil, err
			}
			var lastErr error
			for _, ip := range ips {
				conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
				if dialErr == nil {
					return conn, nil
				}
				lastErr = dialErr
			}
			return nil, lastErr
		},
	}

	if proxyURL != nil {
		tr.Proxy = http.ProxyURL(proxyURL)
	}

	var rt http.RoundTripper = tr
	if !allowTestLoopback {
		rt = &allowlistedSellerTransport{base: tr}
	}

	return &http.Client{
		Transport: rt,
		Timeout:   clientTimeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}

type allowlistedSellerTransport struct {
	base *http.Transport
}

func (t *allowlistedSellerTransport) CloseIdleConnections() {
	if t != nil && t.base != nil {
		t.base.CloseIdleConnections()
	}
}

func (t *allowlistedSellerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil || req.URL == nil {
		return nil, fmt.Errorf("%w: missing request URL", ErrSSRFBlocked)
	}
	if err := validateAllowlistedEndpointURL(req.URL); err != nil {
		return nil, err
	}
	return t.base.RoundTrip(req)
}

// validateAllowlistedEndpointURL enforces HTTPS, non-private/non-literal host, no userinfo/non-443 port,
// and membership in a live-routable CuratedProviders() endpoint prefix before any proxy or socket dial.
func validateAllowlistedEndpointURL(u *url.URL) error {
	if u == nil || !strings.EqualFold(u.Scheme, "https") {
		return fmt.Errorf("%w: scheme must be https", ErrSSRFBlocked)
	}
	if u.User != nil {
		return fmt.Errorf("%w: userinfo not permitted", ErrSSRFBlocked)
	}
	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "" {
		return fmt.Errorf("%w: missing host", ErrSSRFBlocked)
	}
	if port := u.Port(); port != "" && port != "443" {
		return fmt.Errorf("%w: non-443 port blocked", ErrSSRFBlocked)
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if IsPrivateOrBlockedIP(ip) {
			return fmt.Errorf("%w: ip literal %s blocked", ErrSSRFBlocked, host)
		}
		return fmt.Errorf("%w: raw ip literals are not allowlisted", ErrSSRFBlocked)
	}
	if host == "localhost" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return fmt.Errorf("%w: local host blocked", ErrSSRFBlocked)
	}
	reqPath := strings.TrimSuffix(u.Path, "/")
	for _, spec := range CuratedProviders() {
		if !spec.LiveRoutingSupported {
			continue
		}
		if spec.hostPattern != nil {
			if spec.hostPattern.MatchString(host) {
				if spec.ID == "aws_bedrock_mantle" {
					region := strings.TrimSuffix(strings.TrimPrefix(host, "bedrock-mantle."), ".api.aws")
					if !slices.Contains(spec.AllowedRegions, region) {
						continue
					}
				}
				if reqPath == "/v1" || strings.HasPrefix(reqPath, "/v1/") {
					return nil
				}
			}
			continue
		}
		expected, err := url.Parse(spec.BaseURL)
		if err != nil {
			continue
		}
		expPath := strings.TrimSuffix(expected.Path, "/")
		if strings.EqualFold(host, expected.Hostname()) && (reqPath == expPath || (expPath != "" && strings.HasPrefix(reqPath, expPath+"/"))) {
			return nil
		}
	}
	return fmt.Errorf("%w: destination host %q/path not on seller egress allowlist", ErrSSRFBlocked, host)
}
