package router

import (
	"strings"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// looseModelKey reduces a model id to the spelling-insensitive form used to
// spot relay alias slugs of a catalog model: lowercase, any org prefix
// dropped, then letter runs and digit runs joined by "-". "z-ai/glm-5.3" and
// "glm-5.3" both give "glm-5-3"; "qwen-3-8-27b" and "qwen3.8-27b" both give
// "qwen-3-8-27-b". Digit grouping is kept, so "llama-3.1-8b" ("llama-3-1-8-b")
// stays distinct from "llama-3-18b" ("llama-3-18-b").
func looseModelKey(id string) string {
	key := strings.ToLower(strings.TrimSpace(id))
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

// catalogDuplicateKeys returns the loose keys of every name a base (static or
// snapshot) model answers to or routes to: id, aliases, public id, and its
// upstream ids.
func catalogDuplicateKeys(base []config.RouterBackendModelConfig) map[string]struct{} {
	keys := make(map[string]struct{}, len(base)*4)
	add := func(name string) {
		if k := looseModelKey(name); k != "" {
			keys[k] = struct{}{}
		}
	}
	for _, m := range base {
		add(m.ID)
		add(m.UpstreamID)
		add(config.PublicModelIDFor(m.ID))
		for _, a := range m.Aliases {
			add(a)
		}
		for _, u := range m.Upstreams {
			add(u.UpstreamID)
		}
	}
	return keys
}

// mergeBaseAndDiscoveredModelsBounded merges base and discovered models like
// mergeBaseAndDiscoveredModelsWithPresence (discovered entries can still
// enrich matching base models), then, when discovery.hide_catalog_duplicates
// is on (the default), drops added relay entries that are alias spellings of
// a base model. Base models are never removed, so catalog and snapshot routes
// stay anchored whatever the relay lists.
func mergeBaseAndDiscoveredModelsBounded(
	base, discovered []config.RouterBackendModelConfig,
	presenceByLowerID map[string]discoveredFieldPresence,
	disc config.RouterBackendDiscoveryConfig,
) ([]config.RouterBackendModelConfig, int) {
	merged, added := mergeBaseAndDiscoveredModelsWithPresence(base, discovered, presenceByLowerID, disc.ShouldEnrichStaticModels())
	if added == 0 || !disc.ShouldHideCatalogDuplicates() || len(merged) != len(base)+added {
		return merged, added
	}
	keys := catalogDuplicateKeys(base)
	out := merged[:len(base):len(base)]
	kept := 0
	for _, d := range merged[len(base):] {
		if _, dup := keys[looseModelKey(d.ID)]; dup {
			continue
		}
		out = append(out, d)
		kept++
	}
	return out, kept
}
