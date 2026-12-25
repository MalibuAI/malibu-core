package router

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func assertNoBannedRouterErrorTerms(t *testing.T, label, msg string) {
	t.Helper()
	if containsInternalRoutingTerm(msg) {
		t.Fatalf("%s leaked internal terminology in user-facing message: %q", label, msg)
	}
}

func TestDefaultErrorDescriptorAndCanonicalMessagesSanitized(t *testing.T) {
	statuses := []int{
		http.StatusBadRequest,
		http.StatusUnauthorized,
		http.StatusPaymentRequired,
		http.StatusForbidden,
		http.StatusNotFound,
		http.StatusConflict,
		http.StatusRequestEntityTooLarge,
		http.StatusUnprocessableEntity,
		http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout,
	}
	for _, st := range statuses {
		_, _, _, msg := defaultErrorDescriptorForStatus(st)
		if strings.TrimSpace(msg) == "" {
			t.Fatalf("defaultErrorDescriptorForStatus(%d) returned empty message", st)
		}
		assertNoBannedRouterErrorTerms(t, "defaultErrorDescriptorForStatus", msg)
	}

	codes := []string{
		"no_provider_available",
		"byom_non_settlement_unavailable",
		"relay_blind_committed_failed",
		"route_snapshot_failed",
		"model_not_found",
		"context_length_exceeded",
		"context_exceeds_capacity",
		"provisional_quota_exceeded",
		"quota_exhausted",
		"allowance_exhausted",
		"rate_limited",
		"concurrency_limit_exceeded",
		"insufficient_balance",
		"key_budget_exceeded",
		"model_not_allowed_for_key",
		"provider_timeout",
		"request_body_timeout",
		"provider_disconnected",
		"routed_backend_unavailable",
		"provider_unavailable",
		"routed_backend_busy",
		"tool_calls_dropped",
		"overloaded_error",
		"upstream_provider_error",
		"invalid_provider_response",
	}
	for _, code := range codes {
		msg := canonicalMessageForCodeOrStatus(http.StatusBadGateway, code)
		if strings.TrimSpace(msg) == "" {
			t.Fatalf("canonicalMessageForCodeOrStatus(%s) returned empty message", code)
		}
		assertNoBannedRouterErrorTerms(t, "canonicalMessageForCodeOrStatus("+code+")", msg)
	}
	if msg := canonicalMessageForCodeOrStatus(http.StatusInternalServerError, "relay_blind_committed_failed"); !strings.Contains(msg, "do not resubmit") {
		t.Fatalf("relay_blind_committed_failed message lost non-retryable guidance: %q", msg)
	}
}

func TestIsSafeUpstreamErrorMessageBlocksInternalRoutingTerms(t *testing.T) {
	blocked := []string{
		"No seller matches requested min discount",
		"Failed on exchange leg 2",
		"No exchanges available",
		"Upstream provider returned 503",
		"no_eligible_seller",
		"provider_error on upstream",
		"leg timeout",
		"UpstreamError occurred",
		"providerTimeout",
		"ProviderTimeout",
		"ProviderBusy",
		"ExchangeError",
		"ExchangeLeg",
		"LegTimeout",
		"HTTPProviderError",
		"PROVIDERError",
		"byomPROVIDER",
		"providererror",
		"SellerPool exhausted",
		"exchangeLeg failed",
		"upstream-error",
		"PROVIDER busy",
		"macprovider internal failure",
	}
	for _, msg := range blocked {
		if isSafeUpstreamErrorMessage(msg) {
			t.Fatalf("isSafeUpstreamErrorMessage(%q) = true, want false", msg)
		}
	}

	allowed := []string{
		"Invalid request body",
		"Maximum context length exceeded",
		"Rate limit exceeded; please retry shortly.",
		"Legacy format not supported",
	}
	for _, msg := range allowed {
		if !isSafeUpstreamErrorMessage(msg) {
			t.Fatalf("isSafeUpstreamErrorMessage(%q) = false, want true", msg)
		}
	}
}

func TestSanitizeUpstreamErrorResponseAndStreamFieldsStripInternalTerms(t *testing.T) {
	rawPayloads := []string{
		`{"error":{"message":"No seller matches on exchange leg","type":"invalid_request_error","code":"no_eligible_offer"}}`,
		`{"error":{"message":"Upstream provider returned 502","type":"api_error","code":"upstream_provider_error"}}`,
		`{"error":{"message":"Provider leg unavailable","type":"service_unavailable","code":"no_provider_available"}}`,
	}
	for _, raw := range rawPayloads {
		_, sanitized := sanitizeUpstreamErrorResponse(http.StatusBadGateway, []byte(raw), false, false)
		var env struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(sanitized, &env); err != nil {
			t.Fatalf("failed to decode sanitized payload %q: %v", string(sanitized), err)
		}
		assertNoBannedRouterErrorTerms(t, "sanitizeUpstreamErrorResponse", env.Error.Message)
	}

	for _, raw := range []struct {
		code string
		msg  string
	}{
		{"unknown_seller_code", "No seller matches on exchange leg"},
		{"upstream_provider_error", "Upstream provider failed on leg 1"},
		{"no_provider_available", "Provider pool empty"},
	} {
		_, _, safeMsg, _ := sanitizeStreamErrorFields(raw.code, "api_error", raw.msg, nil)
		assertNoBannedRouterErrorTerms(t, "sanitizeStreamErrorFields("+raw.code+")", safeMsg)
	}

	if got := terminalSSEErrorReason(`{"error":{"reason":"seller_key_exhausted_exchange_leg_2"}}`); got != "" {
		t.Fatalf("terminalSSEErrorReason leaked internal reason: %q", got)
	}
	if got := terminalSSEErrorReason(`{"error":{"reason":"output_token_limit"}}`); got != "output_token_limit" {
		t.Fatalf("terminalSSEErrorReason dropped benign reason: got %q", got)
	}
}

func TestRouterErrorLiteralsDoNotLeakLegacyInternalPhrases(t *testing.T) {
	files := []string{
		"anthropic_messages.go",
		"responses.go",
		"chat_proxy.go",
		"router_backend.go",
		"upstream_error_sanitize.go",
		"media_images.go",
		"media_videos.go",
		"media_audio.go",
		"media_realtime.go",
		"media_realtime_events.go",
		"tee_sealed_only.go",
		"model_slots.go",
		"ehbp.go",
		"relay_blind_success.go",
	}
	banned := []string{
		"Upstream provider returned",
		"Upstream provider stream",
		"Upstream provider changed",
		"Upstream provider failed",
		"Upstream provider error",
		"Upstream stream returned",
		"Upstream stream exceeded",
		"Upstream stream failed",
		"Upstream request was rejected",
		"Upstream service unavailable",
		"Upstream service overloaded",
		"Upstream evidence unavailable",
		"Unlimited plan capacity is temporarily unavailable",
		"No eligible provider available",
		"No provider available",
		"No settlement-capable BYOM provider",
		"No EHBP-capable provider",
		"All providers for model ",
		"Provider validation evidence",
		"after provider validation",
		"The image provider ",
		"The video provider ",
		"The voice provider ",
		"failed upstream;",
		"expired upstream ",
	}
	for _, fname := range files {
		data, err := os.ReadFile(filepath.Join(".", fname))
		if err != nil {
			t.Fatalf("read %s: %v", fname, err)
		}
		src := string(data)
		for _, needle := range banned {
			if strings.Contains(src, needle) {
				t.Fatalf("%s still contains banned user-facing error phrase %q", fname, needle)
			}
		}
	}
}
