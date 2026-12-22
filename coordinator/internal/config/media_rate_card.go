package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Media generation pricing (SPEC-005 §2.1e, #67).
//
// The token rate card (rewards.rate_card) prices per million tokens and is
// mirrored byte-for-byte by the signed rate-card feed, whose schema is closed
// (SPEC-023 FeedSchema-A). Image and video generation are priced per output
// unit instead, so they get their own table under billing.media_rate_card.
// There is no default row: a model, size, quality, or duration the table does
// not price is refused before any hold is written.

const (
	MediaKindImage = "image"
	MediaKindVideo = "video"
	// Voice kinds. Speech (text to speech) is priced per input character;
	// transcription (speech to text) and realtime voice sessions are priced
	// per second.
	MediaKindSpeech        = "speech"
	MediaKindTranscription = "transcription"
	MediaKindRealtime      = "realtime"

	// MediaAudioSize is the only size a voice job may name: voice models have
	// one price each.
	MediaAudioSize = "standard"
	// MaxMediaSpeechCharacters bounds one text-to-speech request.
	MaxMediaSpeechCharacters = 100_000
	// MaxMediaTranscriptionSeconds bounds the audio of one transcription.
	MaxMediaTranscriptionSeconds = 6 * 3600
	// MaxMediaRealtimeSeconds bounds one realtime billing segment. A session
	// is billed as consecutive segments, each with its own hold.
	MaxMediaRealtimeSeconds = 3600

	// MaxMediaImagesPerRequest bounds n for one image request.
	MaxMediaImagesPerRequest = 16
	// MaxMediaVideoSeconds bounds the duration of one video job.
	MaxMediaVideoSeconds = 3600
	// MaxMediaUnitCredits bounds one unit price so units x price can never
	// overflow int64 (2^40 x 100000 < 2^63). Media prices are final list
	// credits: rewards.global_multiplier does not apply to them.
	MaxMediaUnitCredits = int64(1) << 40
)

var mediaRateTokenPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._:-]{0,63}$`)

// MediaImageRate prices one generated image of a size and quality.
type MediaImageRate struct {
	Size            string `yaml:"size" json:"size"`
	Quality         string `yaml:"quality" json:"quality"`
	CreditsPerImage int64  `yaml:"credits_per_image" json:"credits_per_image"`
}

// MediaVideoRate prices one second of generated video at a resolution, for
// durations up to MaxDurationSeconds. Several rows with the same resolution
// form duration tiers; the tier with the smallest MaxDurationSeconds that
// still covers the requested duration applies to the whole job.
type MediaVideoRate struct {
	Resolution         string `yaml:"resolution" json:"resolution"`
	MaxDurationSeconds int64  `yaml:"max_duration_seconds" json:"max_duration_seconds"`
	CreditsPerSecond   int64  `yaml:"credits_per_second" json:"credits_per_second"`
}

// MediaRateCardEntry prices one media model. Kind decides which rows apply.
type MediaRateCardEntry struct {
	Kind       string           `yaml:"kind" json:"kind"`
	CryptoOnly bool             `yaml:"crypto_only,omitempty" json:"crypto_only,omitempty"`
	Restricted bool             `yaml:"restricted,omitempty" json:"restricted,omitempty"`
	Images     []MediaImageRate `yaml:"images,omitempty" json:"images,omitempty"`
	Videos     []MediaVideoRate `yaml:"videos,omitempty" json:"videos,omitempty"`
	// CreditsPerUnit prices a voice model: per input character for speech,
	// per second for transcription and realtime.
	CreditsPerUnit int64 `yaml:"credits_per_unit,omitempty" json:"credits_per_unit,omitempty"`
}

// IsMediaAudioKind reports a voice kind, priced by credits_per_unit.
func IsMediaAudioKind(kind string) bool {
	return MaxMediaAudioUnits(kind) > 0
}

// MaxMediaAudioUnits is the most units one hold of a voice kind may cover
// (characters or seconds); 0 for any other kind.
func MaxMediaAudioUnits(kind string) int64 {
	switch kind {
	case MediaKindSpeech:
		return MaxMediaSpeechCharacters
	case MediaKindTranscription:
		return MaxMediaTranscriptionSeconds
	case MediaKindRealtime:
		return MaxMediaRealtimeSeconds
	}
	return 0
}

// MediaRateCard maps a lowercase model id to its media prices.
type MediaRateCard map[string]MediaRateCardEntry

// MediaPrice is one resolved unit price.
type MediaPrice struct {
	Model       string
	Kind        string
	CryptoOnly  bool
	Size        string // image size or video resolution
	Quality     string // image only
	MaxDuration int64  // video tier bound (seconds); 0 for images
	UnitCredits int64  // per image, second or input character
}

// NormalizeMediaToken lowercases and trims a model, size, quality, or
// resolution so lookups and config keys compare the same way.
func NormalizeMediaToken(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// Validate fails closed on anything a price lookup could misread.
func (c MediaRateCard) Validate() error {
	models := make([]string, 0, len(c))
	for m := range c {
		models = append(models, m)
	}
	sort.Strings(models)
	for _, model := range models {
		e := c[model]
		if model != NormalizeMediaToken(model) || model == "" || model == "default" || len(model) > 256 {
			return fmt.Errorf("billing.media_rate_card: model key %q must be a lowercase, trimmed, non-default id", model)
		}
		if e.CreditsPerUnit != 0 && !IsMediaAudioKind(e.Kind) {
			return fmt.Errorf("billing.media_rate_card.%s: credits_per_unit prices voice kinds only", model)
		}
		switch e.Kind {
		case MediaKindSpeech, MediaKindTranscription, MediaKindRealtime:
			if len(e.Images) != 0 || len(e.Videos) != 0 {
				return fmt.Errorf("billing.media_rate_card.%s: kind %s takes credits_per_unit and no images or videos rows", model, e.Kind)
			}
			if e.CreditsPerUnit <= 0 || e.CreditsPerUnit > MaxMediaUnitCredits {
				return fmt.Errorf("billing.media_rate_card.%s: credits_per_unit must be in [1, %d]", model, MaxMediaUnitCredits)
			}
		case MediaKindImage:
			if len(e.Images) == 0 || len(e.Videos) != 0 {
				return fmt.Errorf("billing.media_rate_card.%s: kind image needs images rows and no videos rows", model)
			}
			seen := map[string]bool{}
			for _, r := range e.Images {
				if !mediaRateTokenPattern.MatchString(r.Size) || !mediaRateTokenPattern.MatchString(r.Quality) {
					return fmt.Errorf("billing.media_rate_card.%s: image size and quality must be lowercase tokens", model)
				}
				if r.CreditsPerImage <= 0 || r.CreditsPerImage > MaxMediaUnitCredits {
					return fmt.Errorf("billing.media_rate_card.%s: credits_per_image must be in [1, %d]", model, MaxMediaUnitCredits)
				}
				k := r.Size + "|" + r.Quality
				if seen[k] {
					return fmt.Errorf("billing.media_rate_card.%s: duplicate image row %s/%s", model, r.Size, r.Quality)
				}
				seen[k] = true
			}
		case MediaKindVideo:
			if len(e.Videos) == 0 || len(e.Images) != 0 {
				return fmt.Errorf("billing.media_rate_card.%s: kind video needs videos rows and no images rows", model)
			}
			seen := map[string]bool{}
			for _, r := range e.Videos {
				if !mediaRateTokenPattern.MatchString(r.Resolution) {
					return fmt.Errorf("billing.media_rate_card.%s: video resolution must be a lowercase token", model)
				}
				if r.MaxDurationSeconds <= 0 || r.MaxDurationSeconds > MaxMediaVideoSeconds {
					return fmt.Errorf("billing.media_rate_card.%s: max_duration_seconds must be in [1, %d]", model, MaxMediaVideoSeconds)
				}
				if r.CreditsPerSecond <= 0 || r.CreditsPerSecond > MaxMediaUnitCredits {
					return fmt.Errorf("billing.media_rate_card.%s: credits_per_second must be in [1, %d]", model, MaxMediaUnitCredits)
				}
				k := fmt.Sprintf("%s|%d", r.Resolution, r.MaxDurationSeconds)
				if seen[k] {
					return fmt.Errorf("billing.media_rate_card.%s: duplicate video row %s/%ds", model, r.Resolution, r.MaxDurationSeconds)
				}
				seen[k] = true
			}
			if err := validateVideoTiersMonotonic(model, e.Videos); err != nil {
				return err
			}
		default:
			return fmt.Errorf("billing.media_rate_card.%s: kind must be image, video, speech, transcription or realtime", model)
		}
	}
	return nil
}

// ImagePrice resolves the per-image price for an exact model, size, and
// quality. There is no fallback row.
func (c MediaRateCard) ImagePrice(model, size, quality string) (MediaPrice, bool) {
	model, size, quality = NormalizeMediaToken(model), NormalizeMediaToken(size), NormalizeMediaToken(quality)
	e, ok := c[model]
	if !ok || e.Kind != MediaKindImage {
		return MediaPrice{}, false
	}
	for _, r := range e.Images {
		if r.Size == size && r.Quality == quality && r.CreditsPerImage > 0 {
			return MediaPrice{Model: model, Kind: MediaKindImage, CryptoOnly: e.CryptoOnly, Size: size, Quality: quality, UnitCredits: r.CreditsPerImage}, true
		}
	}
	return MediaPrice{}, false
}

// AudioPrice resolves the unit price of a voice model of exactly this kind.
func (c MediaRateCard) AudioPrice(kind, model string) (MediaPrice, bool) {
	model = NormalizeMediaToken(model)
	e, ok := c[model]
	if !ok || !IsMediaAudioKind(kind) || e.Kind != kind || e.CreditsPerUnit <= 0 {
		return MediaPrice{}, false
	}
	return MediaPrice{Model: model, Kind: kind, CryptoOnly: e.CryptoOnly, Size: MediaAudioSize, UnitCredits: e.CreditsPerUnit}, true
}

// VideoPrice resolves the per-second price for a model, resolution, and
// requested duration: the matching tier with the smallest bound that covers
// durationSeconds. A duration above every tier is unpriced.
func (c MediaRateCard) VideoPrice(model, resolution string, durationSeconds int64) (MediaPrice, bool) {
	model, resolution = NormalizeMediaToken(model), NormalizeMediaToken(resolution)
	e, ok := c[model]
	if !ok || e.Kind != MediaKindVideo || durationSeconds <= 0 {
		return MediaPrice{}, false
	}
	var best *MediaVideoRate
	for i := range e.Videos {
		r := &e.Videos[i]
		if r.Resolution != resolution || r.MaxDurationSeconds < durationSeconds || r.CreditsPerSecond <= 0 {
			continue
		}
		if best == nil || r.MaxDurationSeconds < best.MaxDurationSeconds {
			best = r
		}
	}
	if best == nil {
		return MediaPrice{}, false
	}
	return MediaPrice{Model: model, Kind: MediaKindVideo, CryptoOnly: e.CryptoOnly, Size: resolution, MaxDuration: best.MaxDurationSeconds, UnitCredits: best.CreditsPerSecond}, true
}

// Digest is the sha256 of the table's canonical JSON (map keys sorted, rows
// in config order). A hold records the digest of the table that priced it.
func (c MediaRateCard) Digest() string {
	if c == nil {
		c = MediaRateCard{}
	}
	b, err := json.Marshal(c)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// validateVideoTiersMonotonic refuses tier sets where a longer job could cost
// less in total than a shorter one: the first second past a tier must not
// bring the total below that tier's full-length price.
func validateVideoTiersMonotonic(model string, rows []MediaVideoRate) error {
	byRes := map[string][]MediaVideoRate{}
	for _, r := range rows {
		byRes[r.Resolution] = append(byRes[r.Resolution], r)
	}
	for res, tiers := range byRes {
		sort.Slice(tiers, func(i, j int) bool { return tiers[i].MaxDurationSeconds < tiers[j].MaxDurationSeconds })
		for i := 1; i < len(tiers); i++ {
			prev, next := tiers[i-1], tiers[i]
			if (prev.MaxDurationSeconds+1)*next.CreditsPerSecond < prev.MaxDurationSeconds*prev.CreditsPerSecond {
				return fmt.Errorf("billing.media_rate_card.%s: %s tier up to %ds makes %ds cheaper than %ds", model, res, next.MaxDurationSeconds, prev.MaxDurationSeconds+1, prev.MaxDurationSeconds)
			}
		}
	}
	return nil
}
