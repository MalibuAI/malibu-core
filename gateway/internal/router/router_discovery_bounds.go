package router

import (
	"log/slog"
	"sort"
	"strings"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// relayDuplicateKey reduces a discovered relay id to the spelling-insensitive
// form used only to spot relay alias slugs of a static/snapshot model:
// lowercase, any org prefix dropped, then letter runs and digit runs joined
// by "-". "z-ai/glm-5.3" and "glm-5.3" both give "glm-5-3"; "qwen-3-8-27b" and
// "qwen3.8-27b" both give "qwen-3-8-27-b". Digit grouping is kept, so
// "llama-3.1-8b" stays distinct from "llama-3-18b".
//
// Ids holding any byte outside [a-z0-9._:/-] (for example "+", "@" or
// non-ASCII letters) get "" and are never treated as duplicates, because
// dropping such a byte can merge distinct models ("command-r+").
//
// This is a one-way hide heuristic, not model identity: it never maps one id
// to another and must not be used to resolve routes or prices. The owner of
// model-key identity is config.NormalizeModelKey.
func relayDuplicateKey(id string) string {
	key := strings.ToLower(strings.TrimSpace(id))
	for i := 0; i < len(key); i++ {
		c := key[i]
		if !(c >= 'a' && c <= 'z') && !(c >= '0' && c <= '9') && c != '.' && c != '_' && c != ':' && c != '/' && c != '-' {
			return ""
		}
	}
	if slash := strings.LastIndexByte(key, '/'); slash >= 0 {
		key = key[slash+1:]
	}
	var b strings.Builder
	b.Grow(len(key) + 8)
	prev := byte(0) // 'a' letter run, '0' digit run, 0 separator
	for i := 0; i < len(key); i++ {
		c := key[i]
		var class byte
		switch {
		case c >= 'a' && c <= 'z':
			class = 'a'
		case c >= '0' && c <= '9':
			class = '0'
		default:
			prev = 0
			continue
		}
		if class != prev && b.Len() > 0 {
			b.WriteByte('-')
		}
		b.WriteByte(c)
		prev = class
	}
	return b.String()
}

func normalizedLegBase(raw string) string {
	return normalizeDiscoveryBaseURL(strings.ToLower(raw))
}

// relayDuplicateKeys returns the duplicate keys of every name a base (static
// or snapshot) model answers to (id and aliases), plus the upstream ids of
// its plaintext legs that point at a discovery source: those are the relay's
// own names for the model. Upstream ids of EHBP routes and of legs on other
// hosts belong to another backend's namespace and are left out.
func relayDuplicateKeys(rb config.RouterBackendConfig, base []config.RouterBackendModelConfig) map[string]struct{} {
	relayBases := make(map[string]struct{}, len(rb.Discovery.Sources)+1)
	if len(rb.Discovery.Sources) == 0 {
		if b := normalizedLegBase(rb.BaseURL); b != "" {
			relayBases[b] = struct{}{}
		}
	}
	for _, src := range rb.Discovery.Sources {
		if b := normalizedLegBase(src.BaseURL); b != "" {
			relayBases[b] = struct{}{}
		}
	}
	onRelay := func(legBase string) bool {
		if strings.TrimSpace(legBase) == "" {
			legBase = rb.BaseURL
		}
		_, ok := relayBases[normalizedLegBase(legBase)]
		return ok
	}
	keys := make(map[string]struct{}, len(base)*4)
	add := func(name string) {
		if k := relayDuplicateKey(name); k != "" {
			keys[k] = struct{}{}
		}
	}
	for _, m := range base {
		add(m.ID)
		for _, a := range m.Aliases {
			add(a)
		}
		ehbpRoute := m.EHBPEnabled && strings.TrimSpace(m.EHBPUpstreamURL) != ""
		if len(m.Upstreams) == 0 {
			if !ehbpRoute && onRelay(m.BaseURL) {
				add(m.UpstreamID)
			}
			continue
		}
		for _, u := range m.Upstreams {
			if onRelay(u.BaseURL) {
				add(u.UpstreamID)
			}
		}
	}
	return keys
}

// mergeBaseAndDiscoveredModelsBounded merges base and discovered models like
// mergeBaseAndDiscoveredModelsWithPresence (discovered entries can still
// enrich matching base models). When discovery.hide_catalog_duplicates is on
// (the default) it also skips discovered relay entries that are alias
// spellings of a base model, unless discovery.keep_catalog_duplicates matches
// them, and
// returns their ids. Base models are never removed, so catalog and snapshot
// routes stay anchored whatever the relay lists.
func mergeBaseAndDiscoveredModelsBounded(
	rb config.RouterBackendConfig,
	base, discovered []config.RouterBackendModelConfig,
	presenceByLowerID map[string]discoveredFieldPresence,
) (merged []config.RouterBackendModelConfig, added int, hidden []string) {
	return mergeBaseAndDiscoveredModelsBoundedWithNormalize(rb, base, discovered, presenceByLowerID, config.NormalizeModelKey)
}

func mergeBaseAndDiscoveredModelsBoundedWithNormalize(
	rb config.RouterBackendConfig,
	base, discovered []config.RouterBackendModelConfig,
	presenceByLowerID map[string]discoveredFieldPresence,
	normalizeFn func(string) string,
) (merged []config.RouterBackendModelConfig, added int, hidden []string) {
	disc := rb.Discovery
	if !disc.ShouldHideCatalogDuplicates() || len(discovered) == 0 {
		merged, added = mergeBaseAndDiscoveredModelsFilteredWithNormalize(base, discovered, presenceByLowerID, disc.ShouldEnrichStaticModels(), nil, normalizeFn)
		return merged, added, nil
	}
	keys := relayDuplicateKeys(rb, base)
	hide := func(d config.RouterBackendModelConfig) bool {
		k := relayDuplicateKey(d.ID)
		if k == "" {
			return false
		}
		if _, dup := keys[k]; !dup || discoveryPatternMatches(disc.KeepCatalogDuplicates, d.ID) {
			return false
		}
		hidden = append(hidden, d.ID)
		return true
	}
	merged, added = mergeBaseAndDiscoveredModelsFilteredWithNormalize(base, discovered, presenceByLowerID, disc.ShouldEnrichStaticModels(), hide, normalizeFn)
	return merged, added, hidden
}

// logHiddenDiscoveryDuplicates logs the discovered ids hidden as catalog
// duplicates whenever that set changes, so a rollout shows exactly which relay
// slugs left /v1/models. Callers hold reloadMu.
func (m *routerBackendManager) logHiddenDiscoveryDuplicates(hidden []string) {
	sorted := append([]string(nil), hidden...)
	sort.Strings(sorted)
	joined := strings.Join(sorted, ",")
	if joined == m.lastHiddenDuplicates {
		return
	}
	m.lastHiddenDuplicates = joined
	m.lastHiddenCount = len(sorted)
	slog.Info("router discovery: hiding relay models that duplicate a configured model (router_backend.discovery.hide_catalog_duplicates)",
		"count", len(sorted), "ids", sorted)
}
