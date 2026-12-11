package billing

import (
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/augstar/macprovider-coordinator/internal/config"
)

var (
	ErrVideoInputInvalid  = errors.New("video input billing: invalid input")
	ErrVideoInputUnpriced = errors.New("video input billing: model not priced for video input")
)

// VideoInputUsage carries the measured or upper-bound video input dimensions
// for a multimodal request.
type VideoInputUsage struct {
	DurationSeconds              int64 `json:"duration_seconds,omitempty"`
	Frames                       int64 `json:"frames,omitempty"`
	VisualTokens                 int64 `json:"visual_tokens,omitempty"`
	VisualTokensIncludedInPrompt *bool `json:"visual_tokens_included_in_prompt,omitempty"`
}

// HasAny reports whether any video input dimension is non-zero.
func (u VideoInputUsage) HasAny() bool {
	return u.DurationSeconds != 0 || u.Frames != 0 || u.VisualTokens != 0
}

// VideoInputPrice is the frozen pricing snapshot resolved at admission time.
type VideoInputPrice struct {
	Model                        string
	PricingMode                  string
	UnitRate                     int64
	MaxUnits                     int64
	BoundCredits                 int64
	RateCardSHA256               string
	VisualTokensIncludedInPrompt bool
}

// SetVideoInputRateCard installs the validated billing.video_input_rate_card
// (boot and SIGHUP). Active holds keep the rates frozen at admission.
func (s *Store) SetVideoInputRateCard(card config.VideoInputRateCard) {
	cp := card.Clone()
	s.videoInputRateCard.Store(&cp)
}

// VideoInputRateCard returns the video input rate card in force (empty if unset).
func (s *Store) VideoInputRateCard() config.VideoInputRateCard {
	if p := s.videoInputRateCard.Load(); p != nil {
		return *p
	}
	return nil
}

// lookupVideoInputRate resolves model from card by exact lowercase key first,
// then by NormalizeModelKey(model). There is no "default" fallback.
func lookupVideoInputRate(card config.VideoInputRateCard, model string) (string, config.VideoInputRateCardEntry, bool) {
	if len(card) == 0 {
		return "", config.VideoInputRateCardEntry{}, false
	}
	if key, entry, ok := card.Lookup(model); ok {
		return key, entry, true
	}
	if normalized := NormalizeModelKey(model); normalized != "" && normalized != model {
		if key, entry, ok := card.Lookup(normalized); ok {
			return key, entry, true
		}
	}
	return "", config.VideoInputRateCardEntry{}, false
}

// ResolveVideoInputPrice validates video input bounds against the model's
// contract in card and computes the deterministic worst-case hold credits.
func ResolveVideoInputPrice(card config.VideoInputRateCard, model string, usage VideoInputUsage) (VideoInputPrice, error) {
	model = strings.TrimSpace(model)
	if model == "" {
		return VideoInputPrice{}, fmt.Errorf("%w: model is required", ErrVideoInputInvalid)
	}
	if usage.DurationSeconds < 0 || usage.Frames < 0 || usage.VisualTokens < 0 {
		return VideoInputPrice{}, fmt.Errorf("%w: negative video input dimension", ErrVideoInputInvalid)
	}
	if usage.DurationSeconds > config.MaxVideoInputDurationSeconds {
		return VideoInputPrice{}, fmt.Errorf("%w: duration_seconds %d exceeds cap %d", ErrVideoInputInvalid, usage.DurationSeconds, config.MaxVideoInputDurationSeconds)
	}
	if usage.Frames > config.MaxVideoInputFrames {
		return VideoInputPrice{}, fmt.Errorf("%w: frames %d exceeds cap %d", ErrVideoInputInvalid, usage.Frames, config.MaxVideoInputFrames)
	}
	if usage.VisualTokens > config.MaxVideoInputVisualTokens {
		return VideoInputPrice{}, fmt.Errorf("%w: visual_tokens %d exceeds cap %d", ErrVideoInputInvalid, usage.VisualTokens, config.MaxVideoInputVisualTokens)
	}

	key, entry, ok := lookupVideoInputRate(card, model)
	if !ok {
		return VideoInputPrice{}, fmt.Errorf("%w: %q", ErrVideoInputUnpriced, model)
	}

	// Enforce per-model optional dimension caps whenever present.
	if entry.MaxDurationSeconds > 0 && usage.DurationSeconds > entry.MaxDurationSeconds {
		return VideoInputPrice{}, fmt.Errorf("%w: duration_seconds %d exceeds model cap %d", ErrVideoInputInvalid, usage.DurationSeconds, entry.MaxDurationSeconds)
	}
	if entry.MaxFrames > 0 && usage.Frames > entry.MaxFrames {
		return VideoInputPrice{}, fmt.Errorf("%w: frames %d exceeds model cap %d", ErrVideoInputInvalid, usage.Frames, entry.MaxFrames)
	}
	if entry.MaxVisualTokens > 0 && usage.VisualTokens > entry.MaxVisualTokens {
		return VideoInputPrice{}, fmt.Errorf("%w: visual_tokens %d exceeds model cap %d", ErrVideoInputInvalid, usage.VisualTokens, entry.MaxVisualTokens)
	}

	var units, unitRate int64
	switch entry.PricingMode {
	case config.VideoInputPricingModePerSecond:
		if usage.DurationSeconds <= 0 {
			return VideoInputPrice{}, fmt.Errorf("%w: per_second pricing requires duration_seconds > 0", ErrVideoInputInvalid)
		}
		units = usage.DurationSeconds
		unitRate = entry.CreditsPerSecond
	case config.VideoInputPricingModePerFrame:
		switch {
		case usage.Frames > 0:
			units = usage.Frames
		case usage.DurationSeconds > 0 && entry.FramesPerSecond > 0:
			est, ok := checkedMul(usage.DurationSeconds, entry.FramesPerSecond)
			if !ok || est <= 0 || est > entry.MaxFrames {
				return VideoInputPrice{}, fmt.Errorf("%w: estimated frames exceed model cap %d", ErrVideoInputInvalid, entry.MaxFrames)
			}
			units = est
		default:
			return VideoInputPrice{}, fmt.Errorf("%w: per_frame pricing requires frames > 0", ErrVideoInputInvalid)
		}
		unitRate = entry.CreditsPerFrame
	case config.VideoInputPricingModeVisualTokens:
		switch {
		case usage.VisualTokens > 0:
			units = usage.VisualTokens
		case usage.Frames > 0 && entry.TokensPerFrame > 0:
			est, ok := checkedMul(usage.Frames, entry.TokensPerFrame)
			if !ok || est <= 0 || est > entry.MaxVisualTokens {
				return VideoInputPrice{}, fmt.Errorf("%w: estimated visual_tokens exceed model cap %d", ErrVideoInputInvalid, entry.MaxVisualTokens)
			}
			units = est
		case usage.DurationSeconds > 0 && entry.TokensPerSecond > 0:
			est, ok := checkedMul(usage.DurationSeconds, entry.TokensPerSecond)
			if !ok || est <= 0 || est > entry.MaxVisualTokens {
				return VideoInputPrice{}, fmt.Errorf("%w: estimated visual_tokens exceed model cap %d", ErrVideoInputInvalid, entry.MaxVisualTokens)
			}
			units = est
		default:
			return VideoInputPrice{}, fmt.Errorf("%w: visual_tokens pricing requires visual_tokens > 0", ErrVideoInputInvalid)
		}
		unitRate = entry.CreditsPerMtok
	default:
		return VideoInputPrice{}, fmt.Errorf("%w: unsupported pricing_mode %q", ErrVideoInputInvalid, entry.PricingMode)
	}

	boundCredits, err := ComputeVideoInputCredits(entry.PricingMode, units, unitRate)
	if err != nil {
		return VideoInputPrice{}, err
	}
	if boundCredits <= 0 {
		return VideoInputPrice{}, fmt.Errorf("%w: computed video bound must be positive", ErrVideoInputInvalid)
	}

	included := entry.EffectiveVisualTokensIncludedInPrompt()
	if usage.VisualTokensIncludedInPrompt != nil {
		included = *usage.VisualTokensIncludedInPrompt
	}

	return VideoInputPrice{
		Model:                        key,
		PricingMode:                  entry.PricingMode,
		UnitRate:                     unitRate,
		MaxUnits:                     units,
		BoundCredits:                 boundCredits,
		RateCardSHA256:               card.Digest(),
		VisualTokensIncludedInPrompt: included,
	}, nil
}

// ComputeVideoInputCredits computes deterministic credits for video input units
// under pricingMode. Positive units with positive rate always round up (ceiling)
// to at least 1 credit and fail closed on negative, out-of-cap, or overflowing
// inputs.
func ComputeVideoInputCredits(pricingMode string, units, unitRate int64) (int64, error) {
	if units < 0 || unitRate <= 0 || unitRate > config.MaxVideoInputUnitCredits {
		return 0, fmt.Errorf("%w: invalid video units or rate", ErrVideoInputInvalid)
	}
	switch pricingMode {
	case config.VideoInputPricingModePerSecond:
		if units > config.MaxVideoInputDurationSeconds {
			return 0, fmt.Errorf("%w: duration_seconds %d exceeds cap", ErrVideoInputInvalid, units)
		}
		if units == 0 {
			return 0, nil
		}
		total, ok := checkedMul(units, unitRate)
		if !ok {
			return 0, fmt.Errorf("%w: credit calculation overflow", ErrVideoInputInvalid)
		}
		return total, nil
	case config.VideoInputPricingModePerFrame:
		if units > config.MaxVideoInputFrames {
			return 0, fmt.Errorf("%w: frames %d exceeds cap", ErrVideoInputInvalid, units)
		}
		if units == 0 {
			return 0, nil
		}
		total, ok := checkedMul(units, unitRate)
		if !ok {
			return 0, fmt.Errorf("%w: credit calculation overflow", ErrVideoInputInvalid)
		}
		return total, nil
	case config.VideoInputPricingModeVisualTokens:
		if units > config.MaxVideoInputVisualTokens {
			return 0, fmt.Errorf("%w: visual_tokens %d exceeds cap", ErrVideoInputInvalid, units)
		}
		if units == 0 {
			return 0, nil
		}
		// Ceiling division: ceil(units * unitRate / 1_000_000).
		d := big.NewInt(tokensPerMillion)
		n := new(big.Int).Mul(big.NewInt(units), big.NewInt(unitRate))
		n.Add(n, new(big.Int).Sub(d, big.NewInt(1)))
		n.Quo(n, d)
		if !n.IsInt64() {
			return 0, fmt.Errorf("%w: visual token credit calculation overflow", ErrVideoInputInvalid)
		}
		return n.Int64(), nil
	default:
		return 0, fmt.Errorf("%w: unsupported pricing_mode %q", ErrVideoInputInvalid, pricingMode)
	}
}

// DeductVisualTokensFromPrompt removes visual tokens already counted inside
// promptTokens before text-token pricing so visual tokens are never billed
// twice (once as text prompt tokens and again as video input units).
func DeductVisualTokensFromPrompt(promptTokens, cachedPromptTokens, visualTokens int64, includedInPrompt bool) (billablePrompt, billableCached, deducted int64) {
	if promptTokens < 0 {
		promptTokens = 0
	}
	if cachedPromptTokens < 0 {
		cachedPromptTokens = 0
	}
	if !includedInPrompt || visualTokens <= 0 || promptTokens == 0 {
		if cachedPromptTokens > promptTokens {
			cachedPromptTokens = promptTokens
		}
		return promptTokens, cachedPromptTokens, 0
	}
	deducted = min(visualTokens, promptTokens)
	billablePrompt = promptTokens - deducted
	billableCached = min(cachedPromptTokens, billablePrompt)
	return billablePrompt, billableCached, deducted
}

// videoInputUnitsForMode extracts the raw unit count matching pricingMode from usage.
func videoInputUnitsForMode(pricingMode string, usage *VideoInputUsage) int64 {
	if usage == nil {
		return 0
	}
	switch pricingMode {
	case config.VideoInputPricingModePerSecond:
		return usage.DurationSeconds
	case config.VideoInputPricingModePerFrame:
		return usage.Frames
	case config.VideoInputPricingModeVisualTokens:
		return usage.VisualTokens
	default:
		return 0
	}
}
