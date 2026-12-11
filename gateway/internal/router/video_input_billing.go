package router

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

const (
	// Buyer-visible response headers for metered video input requests (#64).
	videoPricingModeHeader = "X-Malibu-Video-Pricing-Mode"
	videoBilledUnitsHeader = "X-Malibu-Video-Billed-Units"
	videoCreditsHeader     = "X-Malibu-Video-Credits"

	// Hard caps mirroring coordinator/internal/config/video_input_rate_card.go.
	maxGatewayVideoInputDurationSeconds = int64(3600)
	maxGatewayVideoInputFrames          = int64(3600)
	maxGatewayVideoInputVisualTokens    = int64(10_000_000)
)

var (
	errInvalidVideoInputMetadata = errors.New("invalid video input metadata")
)

// routedVideoInputPayload mirrors coordinator billing.VideoInputUsage on the
// /internal/routed-billing/{admit,close} wire contract.
type routedVideoInputPayload struct {
	DurationSeconds              int64 `json:"duration_seconds,omitempty"`
	Frames                       int64 `json:"frames,omitempty"`
	VisualTokens                 int64 `json:"visual_tokens,omitempty"`
	VisualTokensIncludedInPrompt *bool `json:"visual_tokens_included_in_prompt,omitempty"`
}

func (p *routedVideoInputPayload) hasAny() bool {
	if p == nil {
		return false
	}
	return p.DurationSeconds != 0 || p.Frames != 0 || p.VisualTokens != 0
}

// extractVideoInputMeterFromBody inspects chat-completions ("messages") or
// Responses API ("input") JSON bodies for video_url / input_video parts and
// aggregates any bounded duration_seconds / frames / visual_tokens metering
// hints for pre-flight quota/balance hold estimation.
//
// Returns (nil, nil) when the request contains no video input parts.
// Fails closed with an error if any video part carries negative, non-integer,
// or over-cap metering values.
func extractVideoInputMeterFromBody(rawBody []byte) (*routedVideoInputPayload, error) {
	if !bytes.Contains(rawBody, []byte(`"video_url"`)) && !bytes.Contains(rawBody, []byte(`"input_video"`)) {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(rawBody))
	dec.UseNumber()
	var root map[string]any
	if err := dec.Decode(&root); err != nil {
		return nil, fmt.Errorf("%w: invalid json", errInvalidVideoInputMetadata)
	}
	var foundVideo bool
	var out routedVideoInputPayload

	inspectPart := func(part map[string]any) error {
		typ, _ := part["type"].(string)
		if typ != "video_url" && typ != "input_video" {
			return nil
		}
		foundVideo = true
		nested, _ := part["video_url"].(map[string]any)
		parseMerged := func(key string) (int64, bool, error) {
			topVal, topOK, err := parseNonNegInt64Field(part, key)
			if err != nil {
				return 0, false, err
			}
			var nestVal int64
			var nestOK bool
			if nested != nil {
				nestVal, nestOK, err = parseNonNegInt64Field(nested, key)
				if err != nil {
					return 0, false, err
				}
			}
			if topOK && nestOK {
				if topVal != nestVal {
					return 0, false, fmt.Errorf("%w: conflicting %s values on video part", errInvalidVideoInputMetadata, key)
				}
				return topVal, true, nil
			}
			if nestOK {
				return nestVal, true, nil
			}
			return topVal, topOK, nil
		}
		if v, present, err := parseMerged("duration_seconds"); err != nil {
			return err
		} else if present {
			if v > maxGatewayVideoInputDurationSeconds || out.DurationSeconds > maxGatewayVideoInputDurationSeconds-v {
				return fmt.Errorf("%w: duration_seconds exceeds cap %d", errInvalidVideoInputMetadata, maxGatewayVideoInputDurationSeconds)
			}
			out.DurationSeconds += v
		}
		if v, present, err := parseMerged("frames"); err != nil {
			return err
		} else if present {
			if v > maxGatewayVideoInputFrames || out.Frames > maxGatewayVideoInputFrames-v {
				return fmt.Errorf("%w: frames exceeds cap %d", errInvalidVideoInputMetadata, maxGatewayVideoInputFrames)
			}
			out.Frames += v
		}
		if v, present, err := parseMerged("visual_tokens"); err != nil {
			return err
		} else if present {
			if v > maxGatewayVideoInputVisualTokens || out.VisualTokens > maxGatewayVideoInputVisualTokens-v {
				return fmt.Errorf("%w: visual_tokens exceeds cap %d", errInvalidVideoInputMetadata, maxGatewayVideoInputVisualTokens)
			}
			out.VisualTokens += v
		}
		return nil
	}

	inspectMessages := func(items []any) error {
		for _, item := range items {
			msg, ok := item.(map[string]any)
			if !ok {
				continue
			}
			parts, ok := msg["content"].([]any)
			if !ok {
				continue
			}
			for _, rawPart := range parts {
				part, ok := rawPart.(map[string]any)
				if !ok {
					continue
				}
				if err := inspectPart(part); err != nil {
					return err
				}
			}
		}
		return nil
	}

	if msgs, ok := root["messages"].([]any); ok {
		if err := inspectMessages(msgs); err != nil {
			return nil, err
		}
	}
	if inputs, ok := root["input"].([]any); ok {
		if err := inspectMessages(inputs); err != nil {
			return nil, err
		}
	}
	if !foundVideo {
		return nil, nil
	}
	return &out, nil
}

func parseNonNegInt64Field(m map[string]any, key string) (int64, bool, error) {
	raw, ok := m[key]
	if !ok || raw == nil {
		return 0, false, nil
	}
	num, ok := raw.(json.Number)
	if !ok {
		return 0, false, fmt.Errorf("%w: %s must be a non-negative integer", errInvalidVideoInputMetadata, key)
	}
	v, err := strconv.ParseInt(num.String(), 10, 64)
	if err != nil || v < 0 {
		return 0, false, fmt.Errorf("%w: %s must be a non-negative integer", errInvalidVideoInputMetadata, key)
	}
	return v, true, nil
}

// checkVideoInputFreeTierGate enforces free-tier gating for video inputs (#64):
// demo sessions and declared -free SKUs cannot submit video inputs without a
// paid/funded account path.
func checkVideoInputFreeTierGate(subject usageSubject, model string) (status int, errType, code, msg string, blocked bool) {
	if subject.DemoIdentity != "" || strings.TrimSpace(subject.AccountID) == "" {
		return http.StatusForbidden, "permission_error", "video_input_requires_paid_account",
			"Video input requires a funded account; demo sessions are not eligible", true
	}
	if strings.HasSuffix(strings.ToLower(strings.TrimSpace(model)), "-free") {
		return http.StatusForbidden, "permission_error", "video_input_requires_paid_account",
			"Video input is not available on free-tier models", true
	}
	return 0, "", "", "", false
}

// buildRoutedVideoCloseInput builds the close-time video_input payload from the
// admitted video meter and any upstream-reported visual tokens. Returns nil for
// non-video holds so pre-#64 coordinators never see unknown JSON fields.
func buildRoutedVideoCloseInput(admitVideoMode string, admitted *routedVideoInputPayload, reportedVisualTokens int64, includedInPrompt bool) *routedVideoInputPayload {
	if strings.TrimSpace(admitVideoMode) == "" {
		return nil
	}
	out := &routedVideoInputPayload{}
	if admitted != nil {
		out.DurationSeconds = admitted.DurationSeconds
		out.Frames = admitted.Frames
		out.VisualTokens = admitted.VisualTokens
	}
	if reportedVisualTokens > 0 {
		out.VisualTokens = min(reportedVisualTokens, maxGatewayVideoInputVisualTokens)
	}
	inc := includedInPrompt
	out.VisualTokensIncludedInPrompt = &inc
	return out
}

// writeVideoInputUsageHeaders stamps buyer-visible video input metering headers
// on responses settled with video input pricing.
func writeVideoInputUsageHeaders(h http.Header, mode string, billedUnits, credits int64) {
	if h == nil || strings.TrimSpace(mode) == "" {
		return
	}
	h.Set(videoPricingModeHeader, mode)
	if billedUnits >= 0 {
		h.Set(videoBilledUnitsHeader, strconv.FormatInt(billedUnits, 10))
	}
	if credits >= 0 {
		h.Set(videoCreditsHeader, strconv.FormatInt(credits, 10))
	}
}
