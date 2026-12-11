package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const (
	// Buyer-visible response headers for metered video input requests (#64).
	// On non-streaming responses all three headers are stamped after hold close.
	// On SSE streaming responses HTTP headers are committed before stream
	// completion and final usage settlement, so only X-Malibu-Video-Pricing-Mode
	// is emitted on the HTTP 200 response.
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

	// declaredFreeVideoModels mirrors coordinator billing's wholesaleFreeModels
	// (SPEC-005 §2.1a D1a) so free-tier video gating matches actual $0 SKUs
	// rather than blocking paid models whose public id happens to end in -free.
	declaredFreeVideoModels = map[string]struct{}{
		"meta-llama/llama-3.2-3b-instruct": {},
	}
)

type verifiedVideoInputMeterCtxKey struct{}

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

// withVerifiedVideoInputMeter attaches server-verified video media dimensions
// (probed from the actual media container / extracted frames by #63) to ctx.
// Client-declared request JSON fields are never trusted for billing.
func withVerifiedVideoInputMeter(ctx context.Context, meter *routedVideoInputPayload) context.Context {
	if meter == nil {
		return ctx
	}
	cp := *meter
	if meter.VisualTokensIncludedInPrompt != nil {
		b := *meter.VisualTokensIncludedInPrompt
		cp.VisualTokensIncludedInPrompt = &b
	}
	return context.WithValue(ctx, verifiedVideoInputMeterCtxKey{}, &cp)
}

// verifiedVideoInputMeterFromContext returns the server-verified video meter
// attached to ctx, or nil when no verified media probe populated it.
func verifiedVideoInputMeterFromContext(ctx context.Context) *routedVideoInputPayload {
	if ctx == nil {
		return nil
	}
	meter, _ := ctx.Value(verifiedVideoInputMeterCtxKey{}).(*routedVideoInputPayload)
	if meter == nil {
		return nil
	}
	cp := *meter
	if meter.VisualTokensIncludedInPrompt != nil {
		b := *meter.VisualTokensIncludedInPrompt
		cp.VisualTokensIncludedInPrompt = &b
	}
	return &cp
}

// validateVerifiedVideoInputMeter enforces bounded, non-negative dimensions on
// a server-verified video input meter before admission.
func validateVerifiedVideoInputMeter(m *routedVideoInputPayload) error {
	if m == nil {
		return nil
	}
	if m.DurationSeconds < 0 || m.Frames < 0 || m.VisualTokens < 0 {
		return fmt.Errorf("%w: negative video input dimension", errInvalidVideoInputMetadata)
	}
	if !m.hasAny() {
		return fmt.Errorf("%w: video input meter requires at least one positive dimension", errInvalidVideoInputMetadata)
	}
	if m.DurationSeconds > maxGatewayVideoInputDurationSeconds {
		return fmt.Errorf("%w: duration_seconds exceeds cap %d", errInvalidVideoInputMetadata, maxGatewayVideoInputDurationSeconds)
	}
	if m.Frames > maxGatewayVideoInputFrames {
		return fmt.Errorf("%w: frames exceeds cap %d", errInvalidVideoInputMetadata, maxGatewayVideoInputFrames)
	}
	if m.VisualTokens > maxGatewayVideoInputVisualTokens {
		return fmt.Errorf("%w: visual_tokens exceeds cap %d", errInvalidVideoInputMetadata, maxGatewayVideoInputVisualTokens)
	}
	return nil
}

// requestHasVideoInputParts reports whether rawBody contains any video_url or
// input_video content part or key inside top-level "messages" or "input".
// It always decodes JSON (so Unicode escapes such as "video\u005furl" inside
// messages/input cannot bypass detection) while leaving unrelated top-level
// fields such as "tools" / "functions" parameter schemas untouched.
func requestHasVideoInputParts(rawBody []byte) (bool, error) {
	if len(bytes.TrimSpace(rawBody)) == 0 {
		return false, nil
	}
	var root map[string]any
	if err := json.Unmarshal(rawBody, &root); err != nil {
		return false, fmt.Errorf("%w: invalid json", errInvalidVideoInputMetadata)
	}
	var walk func(v any) bool
	walk = func(v any) bool {
		switch x := v.(type) {
		case map[string]any:
			if typ, _ := x["type"].(string); typ == "video_url" || typ == "input_video" {
				return true
			}
			for k, val := range x {
				if k == "video_url" || k == "input_video" {
					return true
				}
				if walk(val) {
					return true
				}
			}
		case []any:
			for _, elem := range x {
				if walk(elem) {
					return true
				}
			}
		}
		return false
	}
	if msgs, ok := root["messages"]; ok && walk(msgs) {
		return true, nil
	}
	if inputs, ok := root["input"]; ok && walk(inputs) {
		return true, nil
	}
	return false, nil
}

// isDeclaredFreeVideoSKU matches SPEC-005 §2.1a (D1a): only a -free wire id
// that resolves through NormalizeModelKey to a declared free model bills $0.
func isDeclaredFreeVideoSKU(model string) bool {
	raw := strings.ToLower(strings.TrimSpace(model))
	if !strings.HasSuffix(raw, "-free") {
		return false
	}
	_, ok := declaredFreeVideoModels[config.NormalizeModelKey(raw)]
	return ok
}

// checkVideoInputFreeTierGate enforces free-tier gating for video inputs (#64):
// demo sessions and declared $0 free SKUs cannot submit video inputs without a
// paid/funded account path.
func checkVideoInputFreeTierGate(subject usageSubject, model string) (status int, errType, code, msg string, blocked bool) {
	if subject.DemoIdentity != "" || strings.TrimSpace(subject.AccountID) == "" {
		return http.StatusForbidden, "permission_error", "video_input_requires_paid_account",
			"Video input requires a funded account; demo sessions are not eligible", true
	}
	if isDeclaredFreeVideoSKU(model) {
		return http.StatusForbidden, "permission_error", "video_input_requires_paid_account",
			"Video input is not available on free-tier models", true
	}
	return 0, "", "", "", false
}

// buildRoutedVideoCloseInput builds the close-time video_input payload from the
// server-verified admitted video meter and any upstream-reported visual tokens.
// Returns nil for non-video holds so pre-#64 coordinators never see unknown JSON fields.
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
// on non-streaming responses settled with video input pricing.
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
