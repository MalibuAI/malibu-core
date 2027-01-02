package router

import (
	"strings"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// mergeRouterMediaModels appends the configured routed image, video and voice
// models (router_backend.image_models / video_models / audio_models) to
// GET /v1/models so clients can discover them. Entries carry only buyer-facing fields: the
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
	audio := s.audioModels()
	if len(images) == 0 && len(videos) == 0 && len(audio) == 0 {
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
	visibleAudio := make([]config.RouterBackendAudioModelConfig, 0, len(audio))
	for _, m := range audio {
		if m.AllowsAccount(viewerAccountID) {
			visibleAudio = append(visibleAudio, m)
		}
	}
	if len(visibleImages) == 0 && len(visibleVideos) == 0 && len(visibleAudio) == 0 {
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
	seen := make(map[string]bool, len(data)*2+len(images)+len(videos)+len(audio))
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
	pending := make([]mediaEntry, 0, len(visibleImages)+len(visibleVideos)+len(visibleAudio))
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
			startOK := s.videoInputReferenceEnabled(m) && !s.videoStartFrameBlocked(m)
			entry := videoModelEntry(m, created, aliases, startOK, startOK && s.videoEndReferenceEnabled(m))
			if s.videoInputEnabled(m) && !s.videoClipBlocked(m) {
				addVideoInputCapability(entry, m, s.routerBackend.cfg.VideoInputClipBytes())
			}
			if p := prices.videoPricing(m); p != nil {
				entry["pricing"] = p
			}
			return entry
		}})
	}
	for _, m := range visibleAudio {
		m := m
		pending = append(pending, mediaEntry{id: m.ID, aliases: m.Aliases, build: func(aliases []string) map[string]any {
			entry := audioModelEntry(m, created, aliases)
			if p := prices.audioPricing(m); p != nil {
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
		"owned_by":          publicOwnedBy(m.OwnedBy),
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

func videoModelEntry(m config.RouterBackendVideoModelConfig, created int64, aliases []string, inputReference, endReference bool) map[string]any {
	return map[string]any{
		"id":                m.ID,
		"object":            "model",
		"created":           created,
		"owned_by":          publicOwnedBy(m.OwnedBy),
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
			// True only where input_reference is true and the model also
			// accepts an end frame (multipart end_reference).
			"end_reference": endReference,
			// True only where the model accepts an input video clip
			// (multipart input_video) on this gateway; see
			// addVideoInputCapability.
			"video_input": false,
		},
	}
}

// addVideoInputCapability marks a video entry as taking an input clip
// (SPEC-006-R033 item 2b): the accepted containers, the byte cap and the
// billed length range (the clip's measured length, rounded up).
func addVideoInputCapability(entry map[string]any, m config.RouterBackendVideoModelConfig, maxBytes int64) {
	caps, _ := entry["capabilities"].(map[string]any)
	if caps == nil {
		return
	}
	lo, hi := videoInputSecondsRange(m)
	caps["video_input"] = true
	caps["video_input_limits"] = map[string]any{
		"formats":     append([]string{}, inputClipFormats...),
		"max_bytes":   maxBytes,
		"min_seconds": lo,
		"max_seconds": hi,
	}
}

// isMediaModality reports a GET /v1/models modality served by a media route,
// not by chat.
func isMediaModality(mod string) bool {
	switch mod {
	case "image", "video", config.AudioKindSpeech, config.AudioKindTranscription, config.AudioKindRealtime:
		return true
	}
	return false
}

func audioModelEntry(m config.RouterBackendAudioModelConfig, created int64, aliases []string) map[string]any {
	in, out, caps := []string{"text"}, []string{"audio"}, map[string]any{}
	switch m.Kind {
	case config.AudioKindSpeech:
		caps["speech"] = true
		caps["voices"] = append([]string{}, m.Voices...)
		caps["response_formats"] = append([]string{}, m.Formats...)
		caps["max_characters"] = m.CharacterLimit()
		caps["instructions"] = m.Instructions
		caps["speed"] = m.Speed
	case config.AudioKindTranscription:
		in, out = []string{"audio"}, []string{"text"}
		caps["transcription"] = true
		caps["max_audio_seconds"] = m.AudioSecondsLimit()
	case config.AudioKindRealtime:
		in, out = []string{"audio", "text"}, []string{"audio", "text"}
		if m.InputImages {
			in = append(in, "image")
		}
		caps["realtime"] = true
		caps["voices"] = append([]string{}, m.Voices...)
		caps["max_session_seconds"] = m.SessionSecondsLimit()
		caps["input_transcription"] = m.InputTranscriptionModel != ""
		if m.MaxTokensPerMinute > 0 {
			caps["max_tokens_per_minute"] = m.MaxTokensPerMinute
		}
	}
	return map[string]any{
		"id":                m.ID,
		"object":            "model",
		"created":           created,
		"owned_by":          publicOwnedBy(m.OwnedBy),
		"available":         true,
		"routed":            true,
		"modality":          m.Kind,
		"input_modalities":  in,
		"output_modalities": out,
		"aliases":           aliases,
		"capabilities":      caps,
	}
}
