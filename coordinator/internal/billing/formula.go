package billing

import (
	"log/slog"
	"math"
	"sort"
	"strings"

	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/poolmanifest"
)

const (
	UsageProviderReported = "provider_reported"
	UsageByteEstimated    = "byte_estimated"
	UsageNullError        = "null_error"

	FaultNone              = "none"
	FaultBreakerQualifying = "breaker_qualifying"
	FaultNullUsageError    = "null_usage_error"
	globalMultiplierDenom  = int64(1000000)
	tokensPerMillion       = int64(1000000)
	providerShareDenom     = int64(10000)
	maxBillableTokens      = int64(10000000)
)

type BilledRow struct {
	GrossCredits              int64
	ProviderCredits           int64
	OperatorCredits           int64
	UsageSource               string
	FaultFlag                 string
	PromptTokens              *int64
	CachedPromptTokens        *int64
	CompletionTokens          *int64
	EstimatedCompTokens       *int64
	PromptRatePerMtok         int64
	PromptCacheHitRatePerMtok int64
	CompletionRatePerMtok     int64
	GlobalMultiplierPPM       int64
	ProviderShareBps          int64
}

func RateFor(rateCard map[string]RateCardEntry, model string) RateCardEntry {
	if rateCard != nil {
		if entry, ok := rateCard[model]; ok {
			return entry
		}
		normalized := NormalizeModelKey(model)
		if normalized != model {
			if entry, ok := rateCard[normalized]; ok {
				slog.Info("rate_card_normalized", "event", "rate_card_normalized", "requested", model, "normalized", normalized, "matched", normalized)
				return entry
			}
		}
		if entry, ok := rateCard["default"]; ok {
			if normalized != model {
				slog.Info("rate_card_normalized", "event", "rate_card_normalized", "requested", model, "normalized", normalized, "matched", "default")
			}
			return entry
		}
		if normalized != model {
			slog.Info("rate_card_normalized", "event", "rate_card_normalized", "requested", model, "normalized", normalized, "matched", "")
		}
	}
	return RateCardEntry{}
}

// ResolveBillingModelKey resolves the canonical billing rate-card key,
// preferring the verified artifact identity's signed catalog model_key when
// present (Catalog v2 #38 P2) and falling back to NormalizeModelKey(model)
// only when no verified artifact model_key is available.
func ResolveBillingModelKey(verifiedArtifactModelKey, model string) string {
	if key := strings.ToLower(strings.TrimSpace(verifiedArtifactModelKey)); key != "" {
		return key
	}
	return NormalizeModelKey(model)
}

// RateForArtifact resolves the rate-card entry for a request, preferring the
// verified artifact's signed catalog model_key before falling back to
// RateFor(rateCard, model).
func RateForArtifact(rateCard map[string]RateCardEntry, verifiedArtifactModelKey, model string) RateCardEntry {
	if key := strings.ToLower(strings.TrimSpace(verifiedArtifactModelKey)); key != "" && rateCard != nil {
		if entry, ok := rateCard[key]; ok {
			return entry
		}
		if norm := NormalizeModelKey(key); norm != key {
			if entry, ok := rateCard[norm]; ok {
				return entry
			}
		}
	}
	return RateFor(rateCard, model)
}

// RateForArtifactWithRouted resolves the rate-card entry identically to
// RateForWithRouted, preferring verifiedArtifactModelKey when present so
// billing does not rely on fragile namespace stripping when a signed artifact
// identity is bound (Catalog v2 #38 P2).
func RateForArtifactWithRouted(rateCard map[string]RateCardEntry, routed map[string]RateCardEntry, verifiedArtifactModelKey, model string) RateCardEntry {
	if key := strings.ToLower(strings.TrimSpace(verifiedArtifactModelKey)); key != "" {
		if rateCard != nil {
			if entry, ok := rateCard[key]; ok {
				return entry
			}
		}
		if key != "default" && routed != nil {
			if entry, ok := routed[key]; ok {
				return entry
			}
		}
		if norm := NormalizeModelKey(key); norm != key {
			if rateCard != nil {
				if entry, ok := rateCard[norm]; ok {
					return entry
				}
			}
			if norm != "default" && routed != nil {
				if entry, ok := routed[norm]; ok {
					return entry
				}
			}
		}
	}
	return RateForWithRouted(rateCard, routed, model)
}

// RateForWithRouted resolves model identically to RateFor on
// EffectiveRewardsConfig(rewards, routed).RateCard: exact match in rewards
// then routed, then NormalizeModelKey match in rewards then routed, then
// rewards["default"].
func RateForWithRouted(rateCard map[string]RateCardEntry, routed map[string]RateCardEntry, model string) RateCardEntry {
	if len(routed) == 0 {
		return RateFor(rateCard, model)
	}
	if rateCard != nil {
		if entry, ok := rateCard[model]; ok {
			return entry
		}
	}
	if model != "default" {
		if entry, ok := routed[model]; ok {
			return entry
		}
	}
	normalized := NormalizeModelKey(model)
	if normalized != model {
		if rateCard != nil {
			if entry, ok := rateCard[normalized]; ok {
				slog.Info("rate_card_normalized", "event", "rate_card_normalized", "requested", model, "normalized", normalized, "matched", normalized)
				return entry
			}
		}
		if normalized != "default" {
			if entry, ok := routed[normalized]; ok {
				slog.Info("rate_card_normalized", "event", "rate_card_normalized", "requested", model, "normalized", normalized, "matched", normalized)
				return entry
			}
		}
	}
	if rateCard != nil {
		if entry, ok := rateCard["default"]; ok {
			if normalized != model {
				slog.Info("rate_card_normalized", "event", "rate_card_normalized", "requested", model, "normalized", normalized, "matched", "default")
			}
			return entry
		}
	}
	if normalized != model {
		slog.Info("rate_card_normalized", "event", "rate_card_normalized", "requested", model, "normalized", normalized, "matched", "")
	}
	return RateCardEntry{}
}

var catalogKeyToPublicID = func() map[string]string {
	m := make(map[string]string, len(publicModelIDs))
	for pub, canon := range publicModelIDs {
		m[canon] = pub
	}
	return m
}()

// PublicModelIDFor returns the clean canonical public model ID (#117) for
// model when one is registered, or "" otherwise. Pool-scoped IDs never map to
// a public ID.
func PublicModelIDFor(model string) string {
	trimmed := strings.ToLower(strings.TrimSpace(model))
	if trimmed == "" || strings.HasPrefix(trimmed, "pool/") || strings.Contains(trimmed, "/pool/") {
		return ""
	}
	norm := NormalizeModelKey(model)
	if norm == "" || strings.HasPrefix(norm, "pool/") || strings.Contains(norm, "/pool/") {
		return ""
	}
	return catalogKeyToPublicID[norm]
}

// HasCompiledPublicModelID reports whether pub is a compiled baseline public
// model ID (matched on its exact lowercase/trimmed spelling without malibu/).
func HasCompiledPublicModelID(pub string) bool {
	_, ok := publicModelIDs[publicModelIDKey(pub)]
	return ok
}

func isPoolScopedModelKey(model string) bool {
	lower := strings.ToLower(strings.TrimSpace(model))
	return poolmanifest.IsPoolModelID(lower) || lower == "pool" || strings.HasPrefix(lower, "pool:") || strings.Contains(lower, "/pool/") || strings.HasSuffix(lower, "/pool")
}

// NormalizeModelKeyWithOverlay resolves model against compiled publicModelIDs
// first, then overlayPubToCanon (excluding pool-scoped keys), and finally
// normalizeModelKeyWithoutPublicIDs.
func NormalizeModelKeyWithOverlay(model string, overlayPubToCanon map[string]string) string {
	key := publicModelIDKey(model)
	if catalogKey, ok := publicModelIDs[key]; ok {
		return catalogKey
	}
	if len(overlayPubToCanon) > 0 && !isPoolScopedModelKey(key) {
		if catalogKey, ok := overlayPubToCanon[key]; ok {
			return catalogKey
		}
	}
	return normalizeModelKeyWithoutPublicIDs(model)
}

// PublicModelIDForWithOverlay resolves the clean canonical public model ID for
// model, checking compiled baseline IDs first and then overlay maps. Pool-scoped
// IDs never map to a public ID.
func PublicModelIDForWithOverlay(model string, overlayPubToCanon, overlayCanonToPub map[string]string) string {
	if isPoolScopedModelKey(model) {
		return ""
	}
	if pub := PublicModelIDFor(model); pub != "" {
		return pub
	}
	if len(overlayCanonToPub) == 0 && len(overlayPubToCanon) == 0 {
		return ""
	}
	norm := NormalizeModelKeyWithOverlay(model, overlayPubToCanon)
	if norm == "" || isPoolScopedModelKey(norm) {
		return ""
	}
	if pub, ok := overlayCanonToPub[norm]; ok {
		return pub
	}
	if canon, ok := overlayPubToCanon[publicModelIDKey(model)]; ok {
		if isPoolScopedModelKey(canon) {
			return ""
		}
		if pub, exists := overlayCanonToPub[canon]; exists {
			return pub
		}
		return publicModelIDKey(model)
	}
	return ""
}

func NormalizeModelKey(model string) string {
	if catalogKey, ok := publicModelIDs[publicModelIDKey(model)]; ok {
		return catalogKey
	}
	return normalizeModelKeyWithoutPublicIDs(model)
}

// publicModelIDKey is the exact spelling a public model ID (#117) is matched
// on: lowercased, trimmed, and without one leading "malibu/". No namespace or
// suffix normalization applies, so no other spelling changes resolution.
func publicModelIDKey(model string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(model)), "malibu/")
}

// normalizeModelKeyWithoutPublicIDs is NormalizeModelKey without the
// generated public model ID table (#117). ModelAliases lists equivalents with
// it so GET /v1/models aliases do not change while public IDs are accept-only.
//
// One leading "malibu/" is a client's provider-qualified spelling of the bare
// ID (malibu/glm-5.3-flash); no catalog key or served artifact uses that
// namespace. It is dropped only when the result stays outside pool/: pool
// gates (poolmanifest.IsPoolModelID) match the raw pool/ prefix, so a malibu/
// spelling must never normalize into the pool namespace.
func normalizeModelKeyWithoutPublicIDs(model string) string {
	key := strings.ToLower(strings.TrimSpace(model))
	if rest, ok := strings.CutPrefix(key, "malibu/"); ok {
		if normalized := normalizeModelKeyBase(rest); !strings.HasPrefix(normalized, "pool/") {
			return normalized
		}
	}
	return normalizeModelKeyBase(key)
}

func normalizeModelKeyBase(key string) string {
	namespace := ""
	if slash := strings.IndexByte(key, '/'); slash >= 0 {
		namespace = key[:slash]
		if knownModelNamespace(namespace) {
			key = key[slash+1:]
		}
	}
	for _, suffix := range []string{"-free", "-mxfp4-q8", "-4bit", "-8bit"} {
		key = strings.TrimSuffix(key, suffix)
	}
	normalized := normalizeServedAlias(namespace, key)
	if catalogKey, ok := exactModelKeyAliases[normalized]; ok {
		return catalogKey
	}
	return normalized
}

// exactModelKeyAliases maps one exact normalized identity onto the catalog
// rate-row key it is served and billed as. Each entry is a whole normalized
// key, never a prefix or family: GLM-5.3-Flash's catalog key is
// zai-org/glm-5.3-flash, while its OpenRouter slug (and the bare name the
// z-ai/glm- rule rewrites) is z-ai/glm-5.3-flash and its served artifact is
// Jundot/GLM-5.3-Flash-oQ4e-mtp (epic #2029). DeepSeek-V4-Flash's catalog key
// is deepseek/deepseek-v4-flash.
var exactModelKeyAliases = map[string]string{
	"z-ai/glm-5.3-flash":            "zai-org/glm-5.3-flash",
	"jundot/glm-5.3-flash-oq4e-mtp": "zai-org/glm-5.3-flash",
	// The abliterated GLM-5.3-Flash build is its own labelled catalog key
	// (#2189): its OpenRouter-style slug and its served artifact (the
	// "-4bit" suffix is already stripped) bill as that key, never as
	// zai-org/glm-5.3-flash.
	"z-ai/glm-5.3-flash-abliterated":         "zai-org/glm-5.3-flash-abliterated",
	"grant-ai/glm-5.3-flash-abliterated-mlx": "zai-org/glm-5.3-flash-abliterated",
	// The Solstice-AI build of the dealignai uncensored weights is its own
	// labelled key on the same terms (#2244).
	"z-ai/glm-5.3-flash-uncensored":                         "zai-org/glm-5.3-flash-uncensored",
	"solstice-ai/glm-5.3-flash-uncensored-mlx-oq4e-dflash2": "zai-org/glm-5.3-flash-uncensored",
	// Ripple-65B Preview's served 4-bit artifact (the "-4bit" suffix is
	// already stripped) bills as its catalog key (#2270).
	"frogggias/ripple-65b-preview-mlx": "ricursiveai/ripple-65b-preview",
	// LFM3 1.7B's official MLX artifacts (the "-4bit"/"-8bit" suffix is
	// already stripped) bill as its catalog key (#2231).
	"liquidai/lfm3-1.7b-mlx": "liquidai/lfm3-1.7b",
	// Nemotron 3.5 Bolt's served rapid-mlx 4-bit artifact (the "-4bit"
	// suffix is already stripped) bills as its catalog key (#2329).
	"rapid-mlx/nvidia-nemotron-3.5-bolt-74b-a9b-mlx": "nemotron-3.5-bolt-74b-a9b",
	// MiniMax M3.1-Flash's served oQ3e artifact (namespace already stripped)
	// and its OpenRouter-style slug bill as its catalog key (#2189).
	"minimax-m3.1-flash-oq3e-mtp": "minimaxai/minimax-m3.1-flash",
	"minimax/minimax-m3.1-flash":  "minimaxai/minimax-m3.1-flash",
	// The abliterated M3.1-Flash build is its own labelled catalog key: its
	// served artifact and OpenRouter-style slug bill as that key (#2376).
	"aug11/minimax-m3.1-flash-oq3e-mtp-abliterated": "minimaxai/minimax-m3.1-flash-abliterated",
	"minimax/minimax-m3.1-flash-abliterated":        "minimaxai/minimax-m3.1-flash-abliterated",
	// DeepSeek-V4-Flash's served artifact and its upstream release (#2111).
	"tensorfold/deepseek-v4-flash-0731-mxfp4-mlx": "deepseek/deepseek-v4-flash",
	"deepseek-ai/deepseek-v4-flash-0731":          "deepseek/deepseek-v4-flash",
	// The abliterated DeepSeek-V4-Flash build is its own labelled catalog
	// key: its served artifact bills as that key, never as the base.
	"aug11/deepseek-v4-flash-0731-mxfp4-mlx-abliterated": "deepseek/deepseek-v4-flash-abliterated",
	// The abliterated Qwen3.8-Flash-Next build is its own labelled catalog
	// key: its served heretic oQ4e artifact bills as that key. The qwen/
	// namespace is stripped, so the key's fixed point has no namespace.
	"latent-variable/qwen3.8-flash-next-heretic-2-oq4e-mtp": "qwen3.8-flash-next-abliterated",
	// Inkling-2-Mini's served mlx-community oQ4e artifact (namespace already
	// stripped) and the bare name bill as its catalog key (#2467), and so do
	// the uncensored build's served aug11 artifact and bare name as its own key.
	"inkling-2-mini-oq4e-mtp":                  "thinkingmachines/inkling-2-mini",
	"inkling-2-mini":                           "thinkingmachines/inkling-2-mini",
	"aug11/inkling-2-mini-oq4e-mtp-uncensored": "openuncensored/inkling-2-mini-uncensored",
	"inkling-2-mini-uncensored":                "openuncensored/inkling-2-mini-uncensored",
	// The abliterated Qwen3.8-27B build is its own labelled catalog key,
	// qwen/qwen3.8-27b-uncensored (the qwen/ namespace is stripped): its served
	// artifact (the "-4bit" suffix is already stripped) bills as that key,
	// never as qwen/qwen3.8-27b.
	"autisticaf/huihui-qwen3.8-27b-abliterated-mlx": "qwen3.8-27b-uncensored",
	// Venice Uncensored's served mlx-community artifact normalizes to the bare
	// name, which bills as its catalog key.
	"dolphin-mistral-24b-venice-edition": "cognitivecomputations/dolphin-mistral-24b-venice-edition",
	// DaisyRose-27B's served mlx-community artifact normalizes to the bare
	// name, which bills as its catalog key (#2465).
	"daisyrose-27b": "radixark/daisyrose-27b",
	// The bare Sage S2.1 Flash name bills as its catalog key (#2466); the
	// served Hygaard id lowercases to the key itself.
	"sage-s2.1-flash-oq4e-mtp": "hygaard/sage-s2.1-flash-oq4e-mtp",
	// Gemma 4 26B's published catalog key is google-gemma-4-26b-a4b-it, while
	// its served mlx-community artifact and the google/ slug normalize to the
	// bare name (#2530 5.2). The bare name bills as the catalog key; both rate
	// rows carry the same prices.
	"gemma-4-26b-a4b-it": "google-gemma-4-26b-a4b-it",
}

// ExactModelKeyAlias returns the catalog key an exact alias names. The signed
// rate card may carry the alias's own row for normalizers that lack the alias
// table; parity accepts it only at its target's rates (#2530 5.2).
func ExactModelKeyAlias(key string) (string, bool) {
	target, ok := exactModelKeyAliases[key]
	return target, ok
}

func normalizeServedAlias(namespace, key string) string {
	switch {
	case servedAliasNamespace(namespace, "meta-llama") && strings.HasPrefix(key, "llama-"):
		return "meta-llama/" + key
	// Magic-prefix collapses are namespace-scoped: only the empty /
	// mlx-community / canonical-vendor namespaces may rewrite into the
	// catalog key. Other known namespaces (qwen/, google/, …) must not
	// spoof openai/gpt-oss-20b (or meta-llama / nemotron) via body
	// prefix alone — that became load-bearing for routing in #900.
	case servedAliasNamespace(namespace, "meta-llama") && strings.HasPrefix(key, "meta-llama-"):
		return "meta-llama/" + strings.TrimPrefix(key, "meta-")
	case servedAliasNamespace(namespace, "nvidia") && strings.HasPrefix(key, "nvidia-nemotron-"):
		return strings.TrimPrefix(key, "nvidia-")
	case servedAliasNamespace(namespace, "openai") && strings.HasPrefix(key, "gpt-oss-"):
		return "openai/" + key
	case servedAliasNamespace(namespace, "z-ai") && strings.HasPrefix(key, "glm-"):
		return "z-ai/" + key
	default:
		return key
	}
}

// ModelAliases lists existing explicit identities accepted by routing for model.
// It deliberately does not synthesize the unbounded namespace/suffix spellings.
func ModelAliases(model string) []string {
	normalized := normalizeModelKeyWithoutPublicIDs(model)
	candidates := map[string]bool{normalized: true}
	if slash := strings.LastIndexByte(normalized, '/'); slash >= 0 {
		candidates[normalized[slash+1:]] = true
	}
	for alias, canonical := range exactModelKeyAliases {
		candidates[alias] = true
		candidates[canonical] = true
	}
	aliases := make([]string, 0)
	for alias := range candidates {
		if alias != "" && !strings.EqualFold(alias, model) && modelsEquivalentWithoutPublicIDs(alias, model) {
			aliases = append(aliases, alias)
		}
	}
	sort.Strings(aliases)
	return aliases
}

// ModelsEquivalent reports whether two buyer/provider model identifiers
// refer to the same rate-card / catalog key after NormalizeModelKey.
// Routing uses this so catalog keys (e.g. openai/gpt-oss-20b) match the
// served HuggingFace ids (e.g. mlx-community/gpt-oss-20b-MXFP4-Q8)
// without registering duplicate provider identities (issue #900).
func ModelsEquivalent(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if strings.EqualFold(a, b) {
		return true
	}
	na, nb := NormalizeModelKey(a), NormalizeModelKey(b)
	if na == "" || nb == "" {
		return false
	}
	return na == nb
}

func modelsEquivalentWithoutPublicIDs(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if strings.EqualFold(a, b) {
		return true
	}
	na := normalizeModelKeyWithoutPublicIDs(a)
	return na != "" && na == normalizeModelKeyWithoutPublicIDs(b)
}

// IsTEEModelID reports whether id names a TEE-only model (-tee suffix, raw or
// after model-key normalization). TEE models are served only by the
// gateway's TEE route, never by a pool provider.
func IsTEEModelID(id string) bool {
	raw := strings.ToLower(strings.TrimSpace(id))
	return strings.HasSuffix(raw, "-tee") || strings.HasSuffix(NormalizeModelKey(raw), "-tee")
}

// wholesaleFreeModels are the catalog keys of the declared D1a / SPEC-006
// free SKUs (today the Llama 3.2 3B free alias,
// mlx-community/llama-3.2-3b-instruct-4bit-free).
var wholesaleFreeModels = map[string]struct{}{
	"meta-llama/llama-3.2-3b-instruct": {},
}

// IsWholesaleFreeSKU reports whether the original buyer model string is a
// declared D1a / SPEC-006 free SKU: it ends in -free and resolves, through
// NormalizeModelKey, to a declared free model. Any other id ending in -free
// bills as its paid model, except the free_access model (free_access.go):
// the gateway sends its -free spellings only as free access admits, and a
// paid admit of the configured free_access id is refused. Callers MUST pass the unmodified
// request_log.model, not NormalizeModelKey output.
func IsWholesaleFreeSKU(model string) bool {
	raw := strings.ToLower(strings.TrimSpace(model))
	if !strings.HasSuffix(raw, "-free") {
		return false
	}
	_, ok := wholesaleFreeModels[NormalizeModelKey(raw)]
	return ok
}

// MatchesNormalizedKey reports whether model aligns with an already-
// computed NormalizeModelKey(query). Used by ModelKnown to avoid
// re-normalizing the buyer-supplied query on every seen-model scan.
func MatchesNormalizedKey(model, normalizedQuery string) bool {
	if model == "" || normalizedQuery == "" {
		return false
	}
	if strings.EqualFold(model, normalizedQuery) {
		return true
	}
	got := NormalizeModelKey(model)
	return got != "" && got == normalizedQuery
}

func knownModelNamespace(namespace string) bool {
	switch namespace {
	case "mlx-community", "openai", "google", "meta-llama", "nvidia", "qwen":
		return true
	default:
		return false
	}
}

// servedAliasNamespace is true when a magic-prefix rewrite may collapse
// into canonicalVendor's catalog key. Empty (no repo prefix) and
// mlx-community (typical served HF id) are the only non-canonical
// sources allowed; foreign known namespaces cannot spoof the alias.
func servedAliasNamespace(namespace, canonicalVendor string) bool {
	switch namespace {
	case "", "mlx-community", canonicalVendor:
		return true
	default:
		return false
	}
}

func ParseMultiplierPPM(v float64) int64 {
	return int64(math.Round(v * float64(globalMultiplierDenom)))
}

func ParseShareBps(v float64) int64 {
	return int64(math.Round(v * float64(providerShareDenom)))
}

func RoundHalfEven(numerator, denominator int64) int64 {
	if denominator <= 0 {
		return 0
	}
	q := numerator / denominator
	r := numerator % denominator
	if r < 0 {
		r = -r
	}
	twice := r * 2
	switch {
	case twice < denominator:
		return q
	case twice > denominator:
		if numerator >= 0 {
			return q + 1
		}
		return q - 1
	default:
		if q%2 == 0 {
			return q
		}
		if numerator >= 0 {
			return q + 1
		}
		return q - 1
	}
}

// ComputeCredits applies SPEC-005 §5.3 and §6 to one provider-reached
// request attempt. The 503 provider-not-reached path writes request_log only;
// callers must not call ComputeCredits for that path.
func ComputeCredits(
	promptTokens, completionTokens *int64,
	estimatedCompletionTokens *int64,
	usageSource string,
	faultFlag string,
	rateEntry RateCardEntry,
	multiplierPPM int64,
	providerShareBps int64,
) BilledRow {
	return ComputeCreditsWithCache(promptTokens, nil, completionTokens, estimatedCompletionTokens, usageSource, faultFlag, rateEntry, multiplierPPM, providerShareBps)
}

func ComputeCreditsWithCache(
	promptTokens, cachedPromptTokens, completionTokens *int64,
	estimatedCompletionTokens *int64,
	usageSource string,
	faultFlag string,
	rateEntry RateCardEntry,
	multiplierPPM int64,
	providerShareBps int64,
) BilledRow {
	if usageSource == "" {
		usageSource = UsageProviderReported
	}
	if faultFlag == "" {
		faultFlag = FaultNone
	}
	row := BilledRow{
		UsageSource:               usageSource,
		FaultFlag:                 faultFlag,
		PromptTokens:              promptTokens,
		CachedPromptTokens:        cachedPromptTokens,
		CompletionTokens:          completionTokens,
		EstimatedCompTokens:       estimatedCompletionTokens,
		PromptRatePerMtok:         rateEntry.PromptCreditsPerMtok,
		PromptCacheHitRatePerMtok: rateEntry.EffectivePromptCacheHitCreditsPerMtok(),
		CompletionRatePerMtok:     rateEntry.CompletionCreditsPerMtok,
		GlobalMultiplierPPM:       multiplierPPM,
		ProviderShareBps:          providerShareBps,
	}
	if row.FaultFlag == FaultBreakerQualifying {
		return row
	}
	if row.UsageSource == UsageNullError {
		row.FaultFlag = FaultNullUsageError
		return row
	}
	prompt := int64(0)
	if promptTokens != nil {
		prompt = *promptTokens
	}
	cached := int64(0)
	if cachedPromptTokens != nil {
		cached = *cachedPromptTokens
	}
	completion, completionOK, clampedToEstimate := billableCompletion(row.UsageSource, completionTokens, estimatedCompletionTokens)
	if !completionOK {
		row.FaultFlag = FaultNullUsageError
		row.UsageSource = UsageNullError
		return zeroCredits(row)
	}
	switch {
	case row.UsageSource == UsageByteEstimated:
	case clampedToEstimate:
		row.UsageSource = UsageByteEstimated
	default:
		row.UsageSource = UsageProviderReported
	}
	if invalidBillableTokenCount(prompt) || invalidBillableTokenCount(cached) || cached > prompt || invalidBillableTokenCount(completion) {
		row.FaultFlag = FaultNullUsageError
		row.UsageSource = UsageNullError
		return zeroCredits(row)
	}
	uncached := prompt - cached
	uncachedPromptNumerator, ok := checkedMul(uncached, rateEntry.PromptCreditsPerMtok)
	if !ok {
		row.FaultFlag = FaultNullUsageError
		row.UsageSource = UsageNullError
		return zeroCredits(row)
	}
	cachedPromptNumerator, ok := checkedMul(cached, row.PromptCacheHitRatePerMtok)
	if !ok {
		row.FaultFlag = FaultNullUsageError
		row.UsageSource = UsageNullError
		return zeroCredits(row)
	}
	promptNumerator, ok := checkedAdd(uncachedPromptNumerator, cachedPromptNumerator)
	if !ok {
		row.FaultFlag = FaultNullUsageError
		row.UsageSource = UsageNullError
		return zeroCredits(row)
	}
	completionNumerator, ok := checkedMul(completion, rateEntry.CompletionCreditsPerMtok)
	if !ok {
		row.FaultFlag = FaultNullUsageError
		row.UsageSource = UsageNullError
		return zeroCredits(row)
	}
	baseNumerator, ok := checkedAdd(promptNumerator, completionNumerator)
	if !ok {
		row.FaultFlag = FaultNullUsageError
		row.UsageSource = UsageNullError
		return zeroCredits(row)
	}
	rateScaled, ok := checkedMul(baseNumerator, multiplierPPM)
	if !ok {
		row.FaultFlag = FaultNullUsageError
		row.UsageSource = UsageNullError
		return zeroCredits(row)
	}
	row.GrossCredits = RoundHalfEven(rateScaled, globalMultiplierDenom*tokensPerMillion)
	providerNumerator, ok := checkedMul(row.GrossCredits, providerShareBps)
	if !ok {
		row.FaultFlag = FaultNullUsageError
		row.UsageSource = UsageNullError
		return zeroCredits(row)
	}
	row.ProviderCredits = RoundHalfEven(providerNumerator, providerShareDenom)
	row.OperatorCredits = row.GrossCredits - row.ProviderCredits
	return row
}

func billableCompletion(usageSource string, completionTokens, estimatedCompletionTokens *int64) (int64, bool, bool) {
	if usageSource == UsageByteEstimated {
		if estimatedCompletionTokens == nil {
			return 0, true, false
		}
		estimate := *estimatedCompletionTokens
		if estimate < 0 {
			return 0, false, false
		}
		if completionTokens != nil {
			providerReported := *completionTokens
			if providerReported < 0 {
				return 0, false, false
			}
			if providerReported < estimate {
				return providerReported, true, false
			}
		}
		return estimate, true, false
	}
	if completionTokens == nil {
		if estimatedCompletionTokens == nil {
			return 0, true, false
		}
		return *estimatedCompletionTokens, true, true
	}
	providerReported := *completionTokens
	if providerReported < 0 {
		return 0, false, false
	}
	if estimatedCompletionTokens == nil {
		return providerReported, true, false
	}
	estimate := *estimatedCompletionTokens
	if estimate < 0 {
		return 0, false, false
	}
	if estimate < providerReported {
		return estimate, true, true
	}
	return providerReported, true, false
}

func invalidBillableTokenCount(v int64) bool {
	return v < 0 || v > maxBillableTokens
}

func checkedMul(a, b int64) (int64, bool) {
	if a < 0 || b < 0 {
		return 0, false
	}
	if a == 0 || b == 0 {
		return 0, true
	}
	if a > math.MaxInt64/b {
		return 0, false
	}
	return a * b, true
}

func checkedAdd(a, b int64) (int64, bool) {
	if a < 0 || b < 0 {
		return 0, false
	}
	if a > math.MaxInt64-b {
		return 0, false
	}
	return a + b, true
}

func zeroCredits(row BilledRow) BilledRow {
	row.GrossCredits = 0
	row.ProviderCredits = 0
	row.OperatorCredits = 0
	if row.FaultFlag == FaultNullUsageError {
		row.PromptTokens = nil
		row.CachedPromptTokens = nil
		row.CompletionTokens = nil
		row.EstimatedCompTokens = nil
	}
	return row
}

func usageFor(errorCode string, estimatedCompletionTokens *int64) string {
	switch errorCode {
	case "error_model_not_loaded", "error_context_exceeded", "error_queue_full", "error_internal":
		return UsageNullError
	}
	if estimatedCompletionTokens != nil {
		return UsageByteEstimated
	}
	return UsageProviderReported
}

// SetHardwareClassProviderShares installs the validated SIGHUP-reloadable
// billing.hardware_class_provider_shares map on the store (canonicalizing keys
// to lowercase).
func (s *Store) SetHardwareClassProviderShares(shares map[string]float64) {
	if s == nil {
		return
	}
	if len(shares) == 0 {
		s.hardwareClassProviderShares.Store(nil)
		return
	}
	copied := make(map[string]float64, len(shares))
	for k, v := range shares {
		copied[strings.ToLower(strings.TrimSpace(k))] = v
	}
	s.hardwareClassProviderShares.Store(&copied)
}

// HardwareClassProviderShares returns the active hardware-class provider share
// override map (nil when unset).
func (s *Store) HardwareClassProviderShares() map[string]float64 {
	if s == nil {
		return nil
	}
	p := s.hardwareClassProviderShares.Load()
	if p == nil {
		return nil
	}
	return *p
}

// SetLongContextPrefillTiers installs the validated SIGHUP-reloadable
// billing.long_context_prefill_tiers slice on the store.
func (s *Store) SetLongContextPrefillTiers(tiers []config.LongContextPrefillTier) {
	if s == nil {
		return
	}
	if len(tiers) == 0 {
		s.longContextPrefillTiers.Store(nil)
		return
	}
	copied := make([]config.LongContextPrefillTier, len(tiers))
	copy(copied, tiers)
	s.longContextPrefillTiers.Store(&copied)
}

// LongContextPrefillTiers returns the active long-context prefill tiers (nil when unset).
func (s *Store) LongContextPrefillTiers() []config.LongContextPrefillTier {
	if s == nil {
		return nil
	}
	p := s.longContextPrefillTiers.Load()
	if p == nil {
		return nil
	}
	return *p
}

// ResolveProviderShareBps resolves the provider share in basis points (0..10000)
// for a serving hardware class. When overrides is empty or does not contain
// hardwareClass (normalized lowercase), defaultShareBps (e.g. 9000 for 90/10)
// is returned unchanged.
func ResolveProviderShareBps(defaultShareBps int64, overrides map[string]float64, hardwareClass string) int64 {
	if len(overrides) == 0 {
		return defaultShareBps
	}
	cls := strings.ToLower(strings.TrimSpace(hardwareClass))
	if cls == "" {
		return defaultShareBps
	}
	if share, ok := overrides[cls]; ok && !math.IsNaN(share) && !math.IsInf(share, 0) && share >= 0 && share <= 1 {
		return ParseShareBps(share)
	}
	for k, share := range overrides {
		if strings.EqualFold(strings.TrimSpace(k), cls) && !math.IsNaN(share) && !math.IsInf(share, 0) && share >= 0 && share <= 1 {
			return ParseShareBps(share)
		}
	}
	return defaultShareBps
}

// ResolveLongContextPrefillMultiplierPPM returns the prompt-rate multiplier in
// PPM for promptTokens against tiers, choosing the highest threshold
// min_prompt_tokens <= promptTokens. Returns 1_000_000 (1.0x) when tiers is
// empty or promptTokens is below all configured thresholds.
func ResolveLongContextPrefillMultiplierPPM(promptTokens int64, tiers []config.LongContextPrefillTier) int64 {
	if len(tiers) == 0 || promptTokens <= 0 {
		return globalMultiplierDenom
	}
	bestMin := int64(0)
	bestMult := int64(globalMultiplierDenom)
	for _, tier := range tiers {
		if tier.MinPromptTokens <= 0 || promptTokens < tier.MinPromptTokens {
			continue
		}
		if tier.PromptMultiplierPPM < config.MinLongContextPrefillMultiplierPPM || tier.PromptMultiplierPPM > config.MaxLongContextPrefillMultiplierPPM {
			continue
		}
		if tier.MinPromptTokens >= bestMin {
			bestMin = tier.MinPromptTokens
			bestMult = tier.PromptMultiplierPPM
		}
	}
	return bestMult
}

// ApplyLongContextPrefillTier scales the prompt (and prompt cache-hit) rates of
// rateEntry by the matching long-context prefill tier multiplier, leaving
// completion rate untouched. Returns rateEntry unchanged when tiers is empty or
// multiplier == 1_000_000.
func ApplyLongContextPrefillTier(rateEntry RateCardEntry, promptTokens int64, tiers []config.LongContextPrefillTier) RateCardEntry {
	mult := ResolveLongContextPrefillMultiplierPPM(promptTokens, tiers)
	if mult == globalMultiplierDenom {
		return rateEntry
	}
	out := rateEntry
	if num, ok := checkedMul(rateEntry.PromptCreditsPerMtok, mult); ok {
		out.PromptCreditsPerMtok = RoundHalfEven(num, globalMultiplierDenom)
	}
	if cacheRate := rateEntry.EffectivePromptCacheHitCreditsPerMtok(); cacheRate > 0 {
		if num, ok := checkedMul(cacheRate, mult); ok {
			scaled := RoundHalfEven(num, globalMultiplierDenom)
			if scaled > out.PromptCreditsPerMtok {
				scaled = out.PromptCreditsPerMtok
			}
			out.SetPromptCacheHitCreditsPerMtok(scaled)
		}
	}
	return out
}
