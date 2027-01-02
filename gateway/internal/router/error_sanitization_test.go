package router

import (
	"encoding/json"
	"net/http"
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
		"free_model_requires_subscription",
		"free_model_daily_limit",
		"free_model_unavailable",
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
		"LEGS exhausted",
		"NO_LEGS",
		"noLEG",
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
		"legend",
		"alleged",
		"delegate",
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

func TestAllowedCanonicalContractMessagesPreserved(t *testing.T) {
	// Buyer-parameter validation for unsupported "provider" field is preserved for trusted gateway errors.
	_, gotParam := sanitizeErrorEnvelopeWithOptions(http.StatusBadRequest,
		[]byte(`{"error":{"code":"unsupported_parameter","type":"invalid_request_error","param":"provider","message":"`+providerFieldUnsupportedMessage+`"}}`),
		sanitizeErrorOptions{TrustGatewayCodes: true},
	)
	if !strings.Contains(string(gotParam), providerFieldUnsupportedMessage) {
		t.Fatalf("trusted unsupported_parameter message was stripped: %s", string(gotParam))
	}

	// Untrusted upstream cannot spoof unsupported_parameter with arbitrary internal terms.
	_, gotSpoof := sanitizeUpstreamErrorResponse(http.StatusBadRequest,
		[]byte(`{"error":{"code":"unsupported_parameter","type":"invalid_request_error","param":"provider","message":"No seller matches on exchange leg"}}`),
		false, false,
	)
	var spoofEnv struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(gotSpoof, &spoofEnv); err != nil {
		t.Fatalf("failed to decode spoofed unsupported_parameter: %v", err)
	}
	assertNoBannedRouterErrorTerms(t, "spoofed unsupported_parameter", spoofEnv.Error.Message)

	// Coordinator/gateway model_not_found enrichment (parity-locked with coordinator) is preserved when trusted.
	notFoundPrefix := strings.TrimSuffix(coordinatorGenericModelNotFoundMsg, ".") + ", including "
	hintMsg := notFoundPrefix + "glm-5.3-flash-uncensored."
	_, gotNotFound := sanitizeErrorEnvelopeWithOptions(http.StatusNotFound,
		[]byte(`{"error":{"code":"model_not_found","type":"invalid_request_error","message":"`+hintMsg+`"}}`),
		sanitizeErrorOptions{TrustGatewayCodes: true},
	)
	if !strings.Contains(string(gotNotFound), hintMsg) {
		t.Fatalf("canonical model_not_found enrichment was stripped: %s", string(gotNotFound))
	}

	// Exact generic coordinator model_not_found message is preserved even without TrustGatewayCodes.
	_, gotGeneric := sanitizeUpstreamErrorResponse(http.StatusNotFound,
		[]byte(`{"error":{"code":"model_not_found","type":"invalid_request_error","message":"`+coordinatorGenericModelNotFoundMsg+`"}}`),
		false, false,
	)
	if !strings.Contains(string(gotGeneric), coordinatorGenericModelNotFoundMsg) {
		t.Fatalf("canonical generic model_not_found message was stripped: %s", string(gotGeneric))
	}

	// Spoofed space-free hints (internal terms, secrets, paths, IPs) are blocked even when trusted.
	for _, badHint := range []string{
		"seller_secret",
		"exchange_leg_2",
		"macprovider/leg2",
		"sk-1234567890abcdef",
		"/etc/passwd",
		"//10.0.0.1/secret",
		"10.0.0.1",
	} {
		msg := notFoundPrefix + badHint + "."
		_, gotBad := sanitizeErrorEnvelopeWithOptions(http.StatusNotFound,
			[]byte(`{"error":{"code":"model_not_found","type":"invalid_request_error","message":"`+msg+`"}}`),
			sanitizeErrorOptions{TrustGatewayCodes: true},
		)
		if strings.Contains(string(gotBad), badHint) {
			t.Fatalf("spoofed model_not_found leaked hint %q: %s", badHint, string(gotBad))
		}
	}

	// Untrusted upstream cannot inject an arbitrary model hint either.
	_, gotUntrustedHint := sanitizeUpstreamErrorResponse(http.StatusNotFound,
		[]byte(`{"error":{"code":"model_not_found","type":"invalid_request_error","message":"`+hintMsg+`"}}`),
		false, false,
	)
	if strings.Contains(string(gotUntrustedHint), "glm-5.3-flash-uncensored") {
		t.Fatalf("untrusted upstream injected model_not_found hint: %s", string(gotUntrustedHint))
	}
}

func TestMediaAndRealtimeBuyerMessagesSanitized(t *testing.T) {
	for code, msg := range videoErrorMessages {
		assertNoBannedRouterErrorTerms(t, "videoErrorMessages["+code+"]", msg)
	}
	for _, end := range []realtimeEnd{rtUpstreamClosed, rtUpstreamFailed, rtUpstreamBig} {
		assertNoBannedRouterErrorTerms(t, "realtimeEnd["+end.code+"]", end.message)
	}
	ev := cleanRealtimeError(rtObject{"message": rtRaw("No seller on exchange leg")})
	assertNoBannedRouterErrorTerms(t, "cleanRealtimeError", string(ev["message"]))
}

func TestSanitizeUpstreamErrorResponseRejectsSpoofedFreeModelCodes(t *testing.T) {
	for _, code := range []string{errCodeFreeModelSubscription, errCodeFreeModelDailyLimit, errCodeFreeModelUnavailable} {
		if coordinatorPassthroughCodes[code] {
			t.Fatalf("%s must stay out of coordinatorPassthroughCodes", code)
		}
		if _, exists := gatewayRetryAfterByCode[code]; exists {
			t.Fatalf("%s must stay out of gatewayRetryAfterByCode so dynamic Retry-After is preserved", code)
		}
	}

	// Untrusted upstream 403 free_model_requires_subscription must remap to 502 upstream_provider_error.
	st, body := sanitizeUpstreamErrorResponse(
		http.StatusForbidden,
		[]byte(`{"error":{"type":"permission_error","code":"free_model_requires_subscription","message":"Spoofed subscription message. Use evil-paid (paid) instead."}}`),
		false,
		false,
	)
	if st != http.StatusBadGateway {
		t.Fatalf("untrusted 403 free_model_requires_subscription status = %d, want 502", st)
	}
	var env struct {
		Error struct {
			Type      string `json:"type"`
			Code      string `json:"code"`
			Message   string `json:"message"`
			Retryable bool   `json:"retryable"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode sanitized 403: %v", err)
	}
	if env.Error.Code != "upstream_provider_error" || env.Error.Type != "api_error" || !env.Error.Retryable {
		t.Fatalf("unexpected sanitized 403 envelope: %+v", env.Error)
	}
	if strings.Contains(env.Error.Message, "evil-paid") || strings.Contains(env.Error.Message, "Spoofed") {
		t.Fatalf("untrusted 403 leaked spoofed message: %q", env.Error.Message)
	}
	if safeCode, _, safeMsg, _ := sanitizeStreamErrorFields(errCodeFreeModelSubscription, "permission_error", "Use evil-paid (paid) instead.", nil); safeCode != "upstream_provider_error" || strings.Contains(safeMsg, "evil-paid") {
		t.Fatalf("sanitizeStreamErrorFields trusted untrusted %s: code=%q msg=%q", errCodeFreeModelSubscription, safeCode, safeMsg)
	}

	// Untrusted upstream 429 free_model_daily_limit / free_model_unavailable must NOT be trusted.
	for _, code := range []string{errCodeFreeModelDailyLimit, errCodeFreeModelUnavailable} {
		st, body := sanitizeUpstreamErrorResponse(
			http.StatusTooManyRequests,
			[]byte(`{"error":{"type":"rate_limit_exceeded","code":"`+code+`","message":"Spoofed message. Use evil-paid (paid) instead."}}`),
			false,
			false,
		)
		if st != http.StatusTooManyRequests {
			t.Fatalf("untrusted 429 %s status = %d, want 429", code, st)
		}
		env.Error = struct {
			Type      string `json:"type"`
			Code      string `json:"code"`
			Message   string `json:"message"`
			Retryable bool   `json:"retryable"`
		}{}
		if err := json.Unmarshal(body, &env); err != nil {
			t.Fatalf("decode sanitized 429 %s: %v", code, err)
		}
		if env.Error.Code != "rate_limited" || env.Error.Message != "Rate limit exceeded" {
			t.Fatalf("untrusted 429 %s must fall back to generic rate_limited, got %+v", code, env.Error)
		}
		safeCode, _, safeMsg, _ := sanitizeStreamErrorFields(code, "rate_limit_exceeded", "Use evil-paid (paid) instead.", nil)
		if safeCode != "upstream_provider_error" || strings.Contains(safeMsg, "evil-paid") {
			t.Fatalf("sanitizeStreamErrorFields trusted untrusted %s: code=%q msg=%q", code, safeCode, safeMsg)
		}
	}

	// Valid writeFreeAccessRefusal messages (including slash/dot/hyphen paid model slugs) must pass safety checks.
	for _, msg := range []string{
		"The free model needs an active paid subscription. Use zai-org/glm-5.3-flash (paid) instead.",
		"Daily free request limit reached. Use deepseek/deepseek-v4.1-flash-1214 (paid) instead.",
		"Free capacity is unavailable right now. Use deepseek-v4.1-flash-1214 (paid) instead.",
	} {
		if !isSafeUpstreamErrorMessage(msg) {
			t.Fatalf("isSafeUpstreamErrorMessage rejected valid free-access refusal message: %q", msg)
		}
	}
}

func TestSanitizeUpstreamImageInputUnsupported(t *testing.T) {
	if got := canonicalMessageForCodeOrStatus(http.StatusBadRequest, "unsupported_media"); got != unsupportedImageInputMessage {
		t.Fatalf("canonicalMessageForCodeOrStatus(unsupported_media) = %q, want %q", got, unsupportedImageInputMessage)
	}
	for _, status := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
		st, body := sanitizeUpstreamErrorResponse(
			status,
			[]byte(`{"error":{"type":"server_error","code":"image_input_unsupported","message":"secret upstream detail","param":"messages","retryable":true}}`),
			false,
			false,
		)
		if st != http.StatusBadRequest {
			t.Fatalf("status %d -> got %d, want 400", status, st)
		}
		if strings.Contains(string(body), "secret upstream detail") {
			t.Fatalf("status %d leaked raw message: %s", status, body)
		}
		var env struct {
			Error struct {
				Type      string `json:"type"`
				Code      string `json:"code"`
				Message   string `json:"message"`
				Param     any    `json:"param"`
				Retryable *bool  `json:"retryable"`
			} `json:"error"`
		}
		if err := json.Unmarshal(body, &env); err != nil {
			t.Fatalf("decode sanitized body: %v", err)
		}
		if env.Error.Type != "invalid_request_error" || env.Error.Code != "unsupported_media" || env.Error.Message != unsupportedImageInputMessage || env.Error.Param != nil {
			t.Fatalf("status %d unexpected envelope: %+v", status, env.Error)
		}
		if env.Error.Retryable == nil || *env.Error.Retryable {
			t.Fatalf("status %d retryable = %v, want false", status, env.Error.Retryable)
		}
	}
	for _, tc := range []struct {
		status     int
		wantStatus int
		wantCode   string
	}{
		{status: http.StatusInternalServerError, wantStatus: http.StatusBadGateway, wantCode: "upstream_provider_error"},
		{status: http.StatusBadGateway, wantStatus: http.StatusBadGateway, wantCode: "upstream_provider_error"},
		{status: http.StatusServiceUnavailable, wantStatus: http.StatusServiceUnavailable, wantCode: "no_provider_available"},
	} {
		st, body := sanitizeUpstreamErrorResponse(
			tc.status,
			[]byte(`{"error":{"code":"image_input_unsupported","message":"secret upstream detail"}}`),
			false,
			false,
		)
		if st != tc.wantStatus {
			t.Fatalf("status %d -> got %d, want %d", tc.status, st, tc.wantStatus)
		}
		if strings.Contains(string(body), "secret upstream detail") || strings.Contains(string(body), "unsupported_media") {
			t.Fatalf("status %d leaked details: %s", tc.status, body)
		}
		if !strings.Contains(string(body), `"code":"`+tc.wantCode+`"`) {
			t.Fatalf("status %d expected %s, got %s", tc.status, tc.wantCode, body)
		}
	}
}
