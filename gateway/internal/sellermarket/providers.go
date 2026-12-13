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

	ProviderCategoryDirectLab    = "direct_lab"
	ProviderCategorySurplusQuota = "surplus_quota"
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
type CatalogModelHint struct {
	ModelID         string
	UpstreamID      string
	UpstreamBaseURL string
	Aliases         []string
}

// ProviderSpec defines a curated, allowlisted seller upstream provider.
type ProviderSpec struct {
	ID                   string          `json:"id"`
	Name                 string          `json:"name"`
	Category             string          `json:"category"`
	BaseURL              string          `json:"base_url"`
	RouteKind            string          `json:"route_kind"`
	LiveRoutingSupported bool            `json:"live_routing_supported"`
	KeyPrefixHint        string          `json:"key_prefix_hint,omitempty"`
	RequiresRegion       bool            `json:"requires_region,omitempty"`
	RequiresProject      bool            `json:"requires_project,omitempty"`
	AllowedRegions       []string        `json:"allowed_regions,omitempty"`
	SupportedModels      []ProviderModel `json:"supported_models"`

	hostPattern *regexp.Regexp
}

var (
	awsRegionRe        = regexp.MustCompile(`^[a-z]{2}-[a-z]+-[0-9]+$`)
	gcpRegionRe        = regexp.MustCompile(`^[a-z]+-[a-z]+[0-9]+$`)
	gcpProjectRe       = regexp.MustCompile(`^[a-z][a-z0-9-]{4,29}$`)
	bedrockHostRe      = regexp.MustCompile(`^bedrock-mantle\.[a-z]{2}-[a-z]+-[0-9]+\.api\.aws$`)
	vertexHostRe       = regexp.MustCompile(`^[a-z]+-[a-z]+[0-9]+-aiplatform\.googleapis\.com$`)
	cgnatPrefix        = netip.MustParsePrefix("100.64.0.0/10")
	thisNetPrefix      = netip.MustParsePrefix("0.0.0.0/8")
	benchmarkPrefix    = netip.MustParsePrefix("198.18.0.0/15")
	futureReservedV4   = netip.MustParsePrefix("240.0.0.0/4")
	ipv6NAT64Local     = netip.MustParsePrefix("64:ff9b:1::/48")
	ipv6NAT64WellKnown = netip.MustParsePrefix("64:ff9b::/96")
)

// CuratedProviders returns the static curated allowlist of direct labs and
// surplus-quota / cloud-credit sources from SPEC-api-key-quota-marketplace.md.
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
			KeyPrefixHint:        "sk-ant-",
			SupportedModels: []ProviderModel{
				{ModelID: "anthropic/claude-opus-4.6", UpstreamModelID: "claude-opus-4-6", DisplayName: "Claude Opus 4.6"},
				{ModelID: "anthropic/claude-sonnet-4.6", UpstreamModelID: "claude-sonnet-4-6", DisplayName: "Claude Sonnet 4.6"},
				{ModelID: "anthropic/claude-haiku-4.5", UpstreamModelID: "claude-haiku-4-5", DisplayName: "Claude Haiku 4.5"},
			},
		},
		{
			ID:                   "openai",
			Name:                 "OpenAI",
			Category:             ProviderCategoryDirectLab,
			BaseURL:              "https://api.openai.com/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			KeyPrefixHint:        "sk-",
			SupportedModels: []ProviderModel{
				{ModelID: "openai/gpt-5.4", UpstreamModelID: "gpt-5.4", DisplayName: "GPT-5.4"},
				{ModelID: "openai/gpt-5.4-mini", UpstreamModelID: "gpt-5.4-mini", DisplayName: "GPT-5.4 Mini"},
				{ModelID: "openai/o4-mini", UpstreamModelID: "o4-mini", DisplayName: "o4-mini"},
			},
		},
		{
			ID:                   "google_ai_studio",
			Name:                 "Google AI Studio",
			Category:             ProviderCategoryDirectLab,
			BaseURL:              "https://generativelanguage.googleapis.com/v1beta/openai",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			KeyPrefixHint:        "AIza",
			SupportedModels: []ProviderModel{
				{ModelID: "google/gemini-2.5-pro", UpstreamModelID: "gemini-2.5-pro", DisplayName: "Gemini 2.5 Pro"},
				{ModelID: "google/gemini-2.5-flash", UpstreamModelID: "gemini-2.5-flash", DisplayName: "Gemini 2.5 Flash"},
			},
		},
		{
			ID:                   "moonshot",
			Name:                 "Moonshot",
			Category:             ProviderCategoryDirectLab,
			BaseURL:              "https://api.moonshot.ai/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			KeyPrefixHint:        "sk-",
			SupportedModels: []ProviderModel{
				{ModelID: "moonshotai/kimi-k2.5", UpstreamModelID: "kimi-k2.5", DisplayName: "Kimi K2.5"},
			},
		},
		{
			ID:                   "zai",
			Name:                 "Z.ai",
			Category:             ProviderCategoryDirectLab,
			BaseURL:              "https://api.z.ai/api/paas/v4",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			KeyPrefixHint:        "",
			SupportedModels: []ProviderModel{
				{ModelID: "z-ai/glm-5", UpstreamModelID: "glm-5", DisplayName: "GLM-5"},
				{ModelID: "z-ai/glm-4.7", UpstreamModelID: "glm-4.7", DisplayName: "GLM-4.7"},
			},
		},

		// Surplus quota & cloud-credit sources
		{
			ID:                   "aws_bedrock_mantle",
			Name:                 "AWS Bedrock Mantle",
			Category:             ProviderCategorySurplusQuota,
			BaseURL:              "https://bedrock-mantle.us-east-1.api.aws/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			RequiresRegion:       true,
			AllowedRegions:       []string{"us-east-1", "us-west-2", "eu-west-1", "eu-central-1", "ap-northeast-1"},
			SupportedModels: []ProviderModel{
				{ModelID: "anthropic/claude-opus-4.6", UpstreamModelID: "anthropic.claude-opus-4-6-v1", DisplayName: "Claude Opus 4.6 (Bedrock)"},
				{ModelID: "anthropic/claude-sonnet-4.6", UpstreamModelID: "anthropic.claude-sonnet-4-6-v1", DisplayName: "Claude Sonnet 4.6 (Bedrock)"},
				{ModelID: "deepseek/deepseek-v3.2", UpstreamModelID: "deepseek.v3-v1", DisplayName: "DeepSeek V3.2 (Bedrock)"},
			},
			hostPattern: bedrockHostRe,
		},
		{
			ID:                   "gcp_vertex",
			Name:                 "GCP Vertex",
			Category:             ProviderCategorySurplusQuota,
			BaseURL:              "https://us-central1-aiplatform.googleapis.com/v1beta1/projects/{project}/locations/us-central1/endpoints/openapi",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			RequiresRegion:       true,
			RequiresProject:      true,
			AllowedRegions:       []string{"us-central1", "us-east4", "europe-west4", "asia-northeast1"},
			SupportedModels: []ProviderModel{
				{ModelID: "google/gemini-2.5-pro", UpstreamModelID: "google/gemini-2.5-pro", DisplayName: "Gemini 2.5 Pro (Vertex)"},
				{ModelID: "google/gemini-2.5-flash", UpstreamModelID: "google/gemini-2.5-flash", DisplayName: "Gemini 2.5 Flash (Vertex)"},
				{ModelID: "anthropic/claude-sonnet-4.6", UpstreamModelID: "anthropic/claude-sonnet-4-6", DisplayName: "Claude Sonnet 4.6 (Vertex)"},
			},
			hostPattern: vertexHostRe,
		},
		{
			ID:                   "zai_coding_plan",
			Name:                 "Z.ai Coding Plan",
			Category:             ProviderCategorySurplusQuota,
			BaseURL:              "https://api.z.ai/api/coding/paas/v4",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			SupportedModels: []ProviderModel{
				{ModelID: "z-ai/glm-5", UpstreamModelID: "glm-5", DisplayName: "GLM-5 (Coding Plan)"},
				{ModelID: "z-ai/glm-4.7", UpstreamModelID: "glm-4.7", DisplayName: "GLM-4.7 (Coding Plan)"},
			},
		},
		{
			ID:                   "venice",
			Name:                 "Venice AI",
			Category:             ProviderCategorySurplusQuota,
			BaseURL:              "https://api.venice.ai/api/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			SupportedModels: []ProviderModel{
				{ModelID: "deepseek/deepseek-v3.2", UpstreamModelID: "deepseek-v3.2", DisplayName: "DeepSeek V3.2"},
				{ModelID: "qwen/qwen3-235b-a22b", UpstreamModelID: "qwen3-235b", DisplayName: "Qwen3 235B"},
			},
		},
		{
			ID:                   "openrouter",
			Name:                 "OpenRouter",
			Category:             ProviderCategorySurplusQuota,
			BaseURL:              "https://openrouter.ai/api/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			KeyPrefixHint:        "sk-or-",
			SupportedModels: []ProviderModel{
				{ModelID: "anthropic/claude-sonnet-4.6", UpstreamModelID: "anthropic/claude-sonnet-4.6", DisplayName: "Claude Sonnet 4.6"},
				{ModelID: "openai/gpt-5.4", UpstreamModelID: "openai/gpt-5.4", DisplayName: "GPT-5.4"},
				{ModelID: "deepseek/deepseek-v3.2", UpstreamModelID: "deepseek/deepseek-v3.2", DisplayName: "DeepSeek V3.2"},
			},
		},
		{
			ID:                   "together",
			Name:                 "Together",
			Category:             ProviderCategorySurplusQuota,
			BaseURL:              "https://api.together.xyz/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			SupportedModels: []ProviderModel{
				{ModelID: "deepseek/deepseek-v3.2", UpstreamModelID: "deepseek-ai/DeepSeek-V3.2", DisplayName: "DeepSeek V3.2"},
				{ModelID: "qwen/qwen3-235b-a22b", UpstreamModelID: "Qwen/Qwen3-235B-A22B-Instruct", DisplayName: "Qwen3 235B"},
			},
		},
		{
			ID:                   "fireworks",
			Name:                 "Fireworks",
			Category:             ProviderCategorySurplusQuota,
			BaseURL:              "https://api.fireworks.ai/inference/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			SupportedModels: []ProviderModel{
				{ModelID: "deepseek/deepseek-v3.2", UpstreamModelID: "accounts/fireworks/models/deepseek-v3p2", DisplayName: "DeepSeek V3.2"},
				{ModelID: "moonshotai/kimi-k2.5", UpstreamModelID: "accounts/fireworks/models/kimi-k2p5", DisplayName: "Kimi K2.5"},
			},
		},
		{
			ID:                   "deepseek",
			Name:                 "DeepSeek",
			Category:             ProviderCategorySurplusQuota,
			BaseURL:              "https://api.deepseek.com/v1",
			RouteKind:            RouteKindOpenAI,
			LiveRoutingSupported: true,
			KeyPrefixHint:        "sk-",
			SupportedModels: []ProviderModel{
				{ModelID: "deepseek/deepseek-v3.2", UpstreamModelID: "deepseek-chat", DisplayName: "DeepSeek V3.2"},
				{ModelID: "deepseek/deepseek-r1", UpstreamModelID: "deepseek-reasoner", DisplayName: "DeepSeek R1"},
			},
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
					case "openai", "google_ai_studio", "moonshot", "deepseek", "zai", "zai_coding_plan":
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

	matchedByHint := make([]bool, len(catalog))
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
		pm := ProviderModel{
			ModelID:         modelID,
			UpstreamModelID: upstreamID,
			DisplayName:     modelID,
		}
		normalized[i] = pm
		for _, p := range providers {
			if p.hostPattern != nil {
				if u, err := url.Parse(lowerBase); err == nil && p.hostPattern.MatchString(u.Hostname()) {
					addModel(p.ID, pm, true)
					matchedByHint[i] = true
				}
			} else if pu, err := url.Parse(strings.ToLower(p.BaseURL)); err == nil {
				if hu, err2 := url.Parse(lowerBase); err2 == nil && hu.Hostname() != "" && strings.EqualFold(hu.Hostname(), pu.Hostname()) {
					addModel(p.ID, pm, true)
					matchedByHint[i] = true
				}
			}
		}
	}

	// Pass 2: Family-based fallback mapping onto OpenAI-compatible curated providers
	// so sellers with cloud credits / aggregators can serve live Malibu catalog models.
	for i, hint := range catalog {
		modelID := strings.TrimSpace(hint.ModelID)
		if modelID == "" {
			continue
		}
		lowerModel := strings.ToLower(modelID)
		pm := normalized[i]
		matchedByURL := matchedByHint[i]
		switch {
		case strings.HasPrefix(lowerModel, "anthropic/") || strings.Contains(lowerModel, "claude"):
			addModel("openrouter", pm, false)
			addModel("aws_bedrock_mantle", pm, false)
			addModel("gcp_vertex", pm, false)
			addModel("anthropic", pm, false)
		case strings.HasPrefix(lowerModel, "openai/") || strings.HasPrefix(lowerModel, "gpt-") || strings.HasPrefix(lowerModel, "o3") || strings.HasPrefix(lowerModel, "o4"):
			addModel("openai", pm, false)
			addModel("openrouter", pm, false)
		case strings.HasPrefix(lowerModel, "google/") || strings.Contains(lowerModel, "gemini"):
			addModel("google_ai_studio", pm, false)
			addModel("gcp_vertex", pm, false)
			addModel("openrouter", pm, false)
		case strings.HasPrefix(lowerModel, "moonshot") || strings.Contains(lowerModel, "kimi"):
			addModel("moonshot", pm, false)
			addModel("fireworks", pm, false)
			addModel("openrouter", pm, false)
		case strings.HasPrefix(lowerModel, "z-ai/") || strings.Contains(lowerModel, "glm"):
			addModel("zai", pm, false)
			addModel("zai_coding_plan", pm, false)
			addModel("openrouter", pm, false)
		case strings.HasPrefix(lowerModel, "deepseek/") || strings.Contains(lowerModel, "deepseek"):
			addModel("deepseek", pm, false)
			addModel("together", pm, false)
			addModel("fireworks", pm, false)
			addModel("venice", pm, false)
			addModel("aws_bedrock_mantle", pm, false)
			addModel("openrouter", pm, false)
		case strings.HasPrefix(lowerModel, "qwen/") || strings.Contains(lowerModel, "qwen"):
			addModel("venice", pm, false)
			addModel("together", pm, false)
			addModel("openrouter", pm, false)
		default:
			if !matchedByURL {
				addModel("openrouter", pm, false)
			}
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
// supporting region/project parameters for AWS Bedrock Mantle and GCP Vertex,
// and enforcing the static curated allowlist + SSRF guard.
func ResolveProviderBaseURL(providerID, region, project string) (ProviderSpec, string, error) {
	spec, ok := LookupProvider(providerID)
	if !ok {
		return ProviderSpec{}, "", fmt.Errorf("%w: %q", ErrProviderNotSupported, providerID)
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
	case "gcp_vertex":
		r := strings.ToLower(strings.TrimSpace(region))
		if r == "" {
			r = "us-central1"
		}
		if !gcpRegionRe.MatchString(r) || (len(spec.AllowedRegions) > 0 && !slices.Contains(spec.AllowedRegions, r)) {
			return ProviderSpec{}, "", fmt.Errorf("%w: unsupported gcp region %q", ErrInvalidBaseURL, region)
		}
		p := strings.TrimSpace(project)
		if !gcpProjectRe.MatchString(p) {
			return ProviderSpec{}, "", fmt.Errorf("%w: valid gcp project id required", ErrInvalidBaseURL)
		}
		baseURL = fmt.Sprintf("https://%s-aiplatform.googleapis.com/v1beta1/projects/%s/locations/%s/endpoints/openapi", r, p, r)
	}
	if err := ValidateAllowlistedURL(spec, baseURL); err != nil {
		return ProviderSpec{}, "", err
	}
	return spec, baseURL, nil
}

// ValidateAllowlistedURL enforces HTTPS, non-private host, no userinfo/query/fragment,
// and strict membership in the provider's curated host allowlist.
func ValidateAllowlistedURL(spec ProviderSpec, rawURL string) error {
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
		return nil
	}
	expected, err := url.Parse(spec.BaseURL)
	if err != nil {
		return fmt.Errorf("%w: invalid spec base url", ErrInvalidBaseURL)
	}
	if !strings.EqualFold(host, expected.Hostname()) {
		return fmt.Errorf("%w: host %q not allowlisted for provider %q", ErrSSRFBlocked, host, spec.ID)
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
		return true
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
	AllowTestLoopback     bool // For unit tests with httptest.Server only.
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
			if opts.AllowTestLoopback || proxyURL != nil {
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

	return &http.Client{
		Transport: tr,
		Timeout:   clientTimeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}, nil
}
