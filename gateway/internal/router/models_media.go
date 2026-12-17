package router

import (
	"strings"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// mergeRouterMediaModels appends the configured routed image and video
// models (router_backend.image_models / video_models) to GET /v1/models so
// clients can discover them. Entries carry only buyer-facing fields: the
// id, owner, aliases and the accepted request tokens. Upstream ids, base
// URLs and API keys never leave the gateway.
//
// A media entry whose id or alias is already listed (a chat model, a
// coordinator catalog entry or another media model) is skipped rather than
// shadowing it, and colliding aliases are dropped.
//
// pricing, when non-nil, is called once and only when there is a media
// model to list; its table adds `pricing` to the entries it prices.
func (s *Server) mergeRouterMediaModels(body map[string]any, poolID, viewerAccountID string, pricing func() *mediaPricing) {
	if s.routerBackend == nil || !s.cfg.RouterBackend.Enabled || poolID != "" || body == nil {
		return
	}
	images := s.imageModels()
	videos := s.videoModels()
	if len(images) == 0 && len(videos) == 0 {
		return
	}
	visibleImages := make([]config.RouterBackendImageModelConfig, 0, len(images))
	for _, m := range images {
		if m.AllowsAccount(viewerAccountID) {
			visibleImages = append(visibleImages, m)
		}
	}
	visibleVideos := make([]config.RouterBackendVideoModelConfig, 0, len(videos))
	for _, m := range videos {
		if m.AllowsAccount(viewerAccountID) {
			visibleVideos = append(visibleVideos, m)
		}
	}
	if len(visibleImages) == 0 && len(visibleVideos) == 0 {
		return
	}
	var prices *mediaPricing
	if pricing != nil {
		prices = pricing()
	}
	data, ok := body["data"].([]any)
	if !ok {
		data = []any{}
	}
	created := s.createdAt
	if created <= 0 {
		created = s.now().UTC().Unix()
	}
	seen := make(map[string]bool, len(data)*2+len(images)+len(videos))
	reserve := func(id string) {
		id = strings.ToLower(strings.TrimSpace(id))
		if id == "" {
			return
		}
		seen[id] = true
		if norm := config.NormalizeModelKey(id); norm != "" {
			seen[norm] = true
		}
	}
	taken := func(id string) bool {
		id = strings.ToLower(strings.TrimSpace(id))
		if id == "" || seen[id] {
			return true
		}
		if norm := config.NormalizeModelKey(id); norm != "" && seen[norm] {
			return true
		}
		return false
	}
	for _, item := range data {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if id, _ := entry["id"].(string); id != "" {
			reserve(id)
		}
		for _, a := range extractStringSlice(entry["aliases"]) {
			reserve(a)
		}
	}
	// Reserve every media primary id first so one model's alias never
	// claims another media model's id.
	type mediaEntry struct {
		id      string
		aliases []string
		build   func(aliases []string) map[string]any
	}
	pending := make([]mediaEntry, 0, len(visibleImages)+len(visibleVideos))
	for _, m := range visibleImages {
		m := m
		pending = append(pending, mediaEntry{id: m.ID, aliases: m.Aliases, build: func(aliases []string) map[string]any {
			entry := imageModelEntry(m, created, aliases)
			if p := prices.imagePricing(m); p != nil {
				entry["pricing"] = p
			}
			return entry
		}})
	}
	for _, m := range visibleVideos {
		m := m
		pending = append(pending, mediaEntry{id: m.ID, aliases: m.Aliases, build: func(aliases []string) map[string]any {
			entry := videoModelEntry(m, created, aliases, s.videoInputReferenceEnabled(m))
			if p := prices.videoPricing(m); p != nil {
				entry["pricing"] = p
			}
			return entry
		}})
	}
	keep := make([]bool, len(pending))
	for i, p := range pending {
		if !isPublicModelID(p.id) || config.IsPoolModelID(p.id) || taken(p.id) {
			continue
		}
		reserve(p.id)
		keep[i] = true
	}
	for i, p := range pending {
		if !keep[i] {
			continue
		}
		aliases := make([]string, 0, len(p.aliases))
		for _, a := range p.aliases {
			a = strings.TrimSpace(a)
			if a == "" || strings.EqualFold(a, p.id) || !isPublicModelID(a) || config.IsPoolModelID(a) || taken(a) {
				continue
			}
			reserve(a)
			aliases = append(aliases, a)
		}
		data = append(data, p.build(aliases))
	}
	body["data"] = data
}

func mediaOwnedBy(v string) string {
	return publicOwnedBy(v)
}

// normalizeLegacyOwnedBy maps the legacy owner "macprovider" (any case) to
// "malibu" and trims; any other value, including "", is returned trimmed.
// SPEC-006-R038 item 6: "macprovider" is Malibu's own old name, never a
// third-party owner, so an explicit operator value of it is normalised too
// (malibu-core#338). Every other operator override is kept as written.
func normalizeLegacyOwnedBy(v string) string {
	v = strings.TrimSpace(v)
	if strings.EqualFold(v, "macprovider") {
		return "malibu"
	}
	return v
}

// publicOwnedBy is the owned_by a configured model reports on GET /v1/models:
// the normalised operator value, or "malibu" when none is set.
func publicOwnedBy(v string) string {
	if v = normalizeLegacyOwnedBy(v); v != "" {
		return v
	}
	return "malibu"
}

func imageModelEntry(m config.RouterBackendImageModelConfig, created int64, aliases []string) map[string]any {
	return map[string]any{
		"id":                m.ID,
		"object":            "model",
		"created":           created,
		"owned_by":          mediaOwnedBy(m.OwnedBy),
		"available":         true,
		"routed":            true,
		"modality":          "image",
		"output_modalities": []string{"image"},
		"aliases":           aliases,
		"capabilities": map[string]any{
			"image_generation": true,
			"edits":            m.Edits,
			"sizes":            append([]string{}, m.Sizes...),
			"qualities":        append([]string{}, m.Qualities...),
			"max_images":       m.MaxImages,
		},
	}
}

func videoModelEntry(m config.RouterBackendVideoModelConfig, created int64, aliases []string, inputReference bool) map[string]any {
	return map[string]any{
		"id":                m.ID,
		"object":            "model",
		"created":           created,
		"owned_by":          mediaOwnedBy(m.OwnedBy),
		"available":         true,
		"routed":            true,
		"modality":          "video",
		"output_modalities": []string{"video"},
		"aliases":           aliases,
		"capabilities": map[string]any{
			"video_generation": true,
			"sizes":            append([]string{}, m.Sizes...),
			"seconds":          append([]int{}, m.Seconds...),
			// True only where the model accepts a start frame and this
			// gateway has an https public base for the upstream to fetch
			// it from (SPEC-006-R033 item 2a).
			"input_reference": inputReference,
		},
	}
}
