package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Video input metering and pricing (SPEC-005 §2.1d, MalibuAI/malibu-core#64).
//
// The token rate card (rewards.rate_card) prices text tokens per million and is
// mirrored byte-for-byte by the signed rate-card feed, whose schema is closed
// (SPEC-023 FeedSchema-A). Video inputs on multimodal models are priced
// per-second, per-frame, or per-million visual tokens, so they live in their
// own validated table under billing.video_input_rate_card. There is no default
// row: a model not present in this table refuses video inputs fail-closed
// before any hold is written.

const (
	VideoInputPricingModePerSecond    = "per_second"
	VideoInputPricingModePerFrame     = "per_frame"
	VideoInputPricingModeVisualTokens = "visual_tokens"

	// MaxVideoInputDurationSeconds caps video input duration per request (1h).
	MaxVideoInputDurationSeconds = int64(3600)
	// MaxVideoInputFrames caps sampled video frames per request.
	MaxVideoInputFrames = int64(3600)
	// MaxVideoInputVisualTokens caps expanded visual tokens per request,
	// matching billing.maxBillableTokens.
	MaxVideoInputVisualTokens = int64(10_000_000)
	// MaxVideoInputUnitCredits bounds one unit rate so units x rate can never
	// overflow int64 for per_second/per_frame (3600 x 2^40 < 2^63). Visual
	// token pricing uses arbitrary-precision ceiling division. Video input
	// prices are final list credits: rewards.global_multiplier does not apply.
	MaxVideoInputUnitCredits = int64(1) << 40

	maxVideoInputFramesPerSecond = int64(60)
	maxVideoInputTokensPerFrame  = int64(100_000)
	maxVideoInputTokensPerSecond = int64(1_000_000)
)

// VideoInputRateCardEntry prices video inputs for one multimodal model.
// PricingMode selects which rate field and cap are active.
type VideoInputRateCardEntry struct {
	PricingMode        string `yaml:"pricing_mode" json:"pricing_mode"`
	CreditsPerSecond   int64  `yaml:"credits_per_second,omitempty" json:"credits_per_second,omitempty"`
	CreditsPerFrame    int64  `yaml:"credits_per_frame,omitempty" json:"credits_per_frame,omitempty"`
	CreditsPerMtok     int64  `yaml:"credits_per_mtok,omitempty" json:"credits_per_mtok,omitempty"`
	MaxDurationSeconds int64  `yaml:"max_duration_seconds,omitempty" json:"max_duration_seconds,omitempty"`
	MaxFrames          int64  `yaml:"max_frames,omitempty" json:"max_frames,omitempty"`
	MaxVisualTokens    int64  `yaml:"max_visual_tokens,omitempty" json:"max_visual_tokens,omitempty"`
	// Optional estimation hints used when a caller supplies duration or frames
	// without the direct billing unit for per_frame / visual_tokens contracts.
	FramesPerSecond int64 `yaml:"frames_per_second,omitempty" json:"frames_per_second,omitempty"`
	TokensPerFrame  int64 `yaml:"tokens_per_frame,omitempty" json:"tokens_per_frame,omitempty"`
	TokensPerSecond int64 `yaml:"tokens_per_second,omitempty" json:"tokens_per_second,omitempty"`
	// VisualTokensIncludedInPrompt reports whether the upstream model's
	// usage.prompt_tokens includes expanded visual tokens. Defaults to true
	// when nil so reported visual tokens are deducted from prompt_tokens
	// before text-token pricing (zero double-billing).
	VisualTokensIncludedInPrompt *bool `yaml:"visual_tokens_included_in_prompt,omitempty" json:"visual_tokens_included_in_prompt,omitempty"`
}

// EffectiveVisualTokensIncludedInPrompt returns true unless explicitly set false.
func (e VideoInputRateCardEntry) EffectiveVisualTokensIncludedInPrompt() bool {
	if e.VisualTokensIncludedInPrompt == nil {
		return true
	}
	return *e.VisualTokensIncludedInPrompt
}

// VideoInputRateCard maps a lowercase model id to its video input pricing.
type VideoInputRateCard map[string]VideoInputRateCardEntry

// Validate fails closed on any misconfigured, unbounded, or ambiguous row.
func (c VideoInputRateCard) Validate() error {
	models := make([]string, 0, len(c))
	for m := range c {
		models = append(models, m)
	}
	sort.Strings(models)
	for _, model := range models {
		e := c[model]
		if model != NormalizeMediaToken(model) || model == "" || model == "default" || len(model) > 256 {
			return fmt.Errorf("billing.video_input_rate_card: model key %q must be a lowercase, trimmed, non-default id", model)
		}
		if e.MaxDurationSeconds < 0 || e.MaxDurationSeconds > MaxVideoInputDurationSeconds {
			return fmt.Errorf("billing.video_input_rate_card.%s: max_duration_seconds must be in [0, %d]", model, MaxVideoInputDurationSeconds)
		}
		if e.MaxFrames < 0 || e.MaxFrames > MaxVideoInputFrames {
			return fmt.Errorf("billing.video_input_rate_card.%s: max_frames must be in [0, %d]", model, MaxVideoInputFrames)
		}
		if e.MaxVisualTokens < 0 || e.MaxVisualTokens > MaxVideoInputVisualTokens {
			return fmt.Errorf("billing.video_input_rate_card.%s: max_visual_tokens must be in [0, %d]", model, MaxVideoInputVisualTokens)
		}
		if e.FramesPerSecond < 0 || e.FramesPerSecond > maxVideoInputFramesPerSecond {
			return fmt.Errorf("billing.video_input_rate_card.%s: frames_per_second must be in [0, %d]", model, maxVideoInputFramesPerSecond)
		}
		if e.TokensPerFrame < 0 || e.TokensPerFrame > maxVideoInputTokensPerFrame {
			return fmt.Errorf("billing.video_input_rate_card.%s: tokens_per_frame must be in [0, %d]", model, maxVideoInputTokensPerFrame)
		}
		if e.TokensPerSecond < 0 || e.TokensPerSecond > maxVideoInputTokensPerSecond {
			return fmt.Errorf("billing.video_input_rate_card.%s: tokens_per_second must be in [0, %d]", model, maxVideoInputTokensPerSecond)
		}
		switch e.PricingMode {
		case VideoInputPricingModePerSecond:
			if e.CreditsPerSecond <= 0 || e.CreditsPerSecond > MaxVideoInputUnitCredits {
				return fmt.Errorf("billing.video_input_rate_card.%s: credits_per_second must be in [1, %d]", model, MaxVideoInputUnitCredits)
			}
			if e.CreditsPerFrame != 0 || e.CreditsPerMtok != 0 {
				return fmt.Errorf("billing.video_input_rate_card.%s: per_second mode must not set credits_per_frame or credits_per_mtok", model)
			}
			if e.MaxDurationSeconds <= 0 {
				return fmt.Errorf("billing.video_input_rate_card.%s: per_second mode requires max_duration_seconds > 0", model)
			}
		case VideoInputPricingModePerFrame:
			if e.CreditsPerFrame <= 0 || e.CreditsPerFrame > MaxVideoInputUnitCredits {
				return fmt.Errorf("billing.video_input_rate_card.%s: credits_per_frame must be in [1, %d]", model, MaxVideoInputUnitCredits)
			}
			if e.CreditsPerSecond != 0 || e.CreditsPerMtok != 0 {
				return fmt.Errorf("billing.video_input_rate_card.%s: per_frame mode must not set credits_per_second or credits_per_mtok", model)
			}
			if e.MaxFrames <= 0 {
				return fmt.Errorf("billing.video_input_rate_card.%s: per_frame mode requires max_frames > 0", model)
			}
		case VideoInputPricingModeVisualTokens:
			if e.CreditsPerMtok <= 0 || e.CreditsPerMtok > MaxVideoInputUnitCredits {
				return fmt.Errorf("billing.video_input_rate_card.%s: credits_per_mtok must be in [1, %d]", model, MaxVideoInputUnitCredits)
			}
			if e.CreditsPerSecond != 0 || e.CreditsPerFrame != 0 {
				return fmt.Errorf("billing.video_input_rate_card.%s: visual_tokens mode must not set credits_per_second or credits_per_frame", model)
			}
			if e.MaxVisualTokens <= 0 {
				return fmt.Errorf("billing.video_input_rate_card.%s: visual_tokens mode requires max_visual_tokens > 0", model)
			}
		default:
			return fmt.Errorf("billing.video_input_rate_card.%s: pricing_mode must be per_second, per_frame, or visual_tokens", model)
		}
	}
	return nil
}

// Lookup resolves an exact lowercase model key. There is no default fallback.
func (c VideoInputRateCard) Lookup(model string) (string, VideoInputRateCardEntry, bool) {
	key := NormalizeMediaToken(model)
	if key == "" || key == "default" {
		return "", VideoInputRateCardEntry{}, false
	}
	e, ok := c[key]
	if !ok {
		return "", VideoInputRateCardEntry{}, false
	}
	return key, e, true
}

// Clone returns a deep copy of the video input rate card.
func (c VideoInputRateCard) Clone() VideoInputRateCard {
	cp := make(VideoInputRateCard, len(c))
	for k, v := range c {
		entry := v
		if v.VisualTokensIncludedInPrompt != nil {
			b := *v.VisualTokensIncludedInPrompt
			entry.VisualTokensIncludedInPrompt = &b
		}
		cp[k] = entry
	}
	return cp
}

// Digest is the lowercase hex sha256 of the table's canonical JSON.
func (c VideoInputRateCard) Digest() string {
	if c == nil {
		c = VideoInputRateCard{}
	}
	b, err := json.Marshal(c)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ValidVideoInputPricingMode reports whether mode is one of the 3 supported modes.
func ValidVideoInputPricingMode(mode string) bool {
	switch strings.TrimSpace(mode) {
	case VideoInputPricingModePerSecond, VideoInputPricingModePerFrame, VideoInputPricingModeVisualTokens:
		return true
	default:
		return false
	}
}
