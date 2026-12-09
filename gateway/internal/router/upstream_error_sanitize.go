package router

import (
	"bytes"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
)

// upstreamErrorEnvelope represents the sanitizable error payload extracted from
// upstream or coordinator JSON error responses.
type upstreamErrorEnvelope struct {
	Error *struct {
		Message       string `json:"message"`
		Type          string `json:"type"`
		Code          any    `json:"code"`
		Param         any    `json:"param"`
		Retryable     *bool  `json:"retryable"`
		InferenceRan  *bool  `json:"inference_ran"`
		SettlementRan *bool  `json:"settlement_ran"`
		RequestID     any    `json:"request_id"`
	} `json:"error"`
	Usage json.RawMessage `json:"usage"`
}

var (
	ipv4LiteralRE       = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
	urlPrefixRE         = regexp.MustCompile(`https?://[^\s"'<>]+`)
	internalHostPortRE  = regexp.MustCompile(`\b[a-zA-Z0-9-]+(?:\.[a-zA-Z0-9-]+)*(?:\.internal|\.local|\.ts\.net|\.svc|\.cluster\.local)(?::\d+)?\b`)
	bearerSecretRE      = regexp.MustCompile(`(?i)\bbearer\s+[a-zA-Z0-9._-]{12,}\b`)
	prefixedKeySecretRE = regexp.MustCompile(`\b(?:sk|rk|pk)-[a-zA-Z0-9_-]{8,}\b|\bmp_[a-zA-Z0-9_-]{8,}\b`)
	errorCodeSlugRE     = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)
	errorParamSlugRE    = regexp.MustCompile(`^[a-zA-Z0-9_.\[\]-]{1,64}$`)
)

// coordinatorPassthroughCodes lists canonical coordinator and gateway error
// codes whose normalized structure and vetted error messages may be preserved
// across sanitization. Raw third-party upstream codes are mapped to canonical
// Malibu equivalents instead.
var coordinatorPassthroughCodes = map[string]bool{
	"model_not_found":                    true,
	"model_not_supported":                true,
	"context_length_exceeded":            true,
	"context_exceeds_capacity":           true,
	"no_provider_available":              true,
	"byom_non_settlement_unavailable":    true,
	"route_snapshot_failed":              true,
	"pool_unavailable":                   true,
	"pool_selection_invalid":             true,
	"pool_state_stale":                   true,
	"pool_manifest_mismatch":             true,
	"tool_calls_dropped":                 true,
	"tool_selection_validation_failed":   true,
	"malformed_json_response":            true,
	"json_schema_validation_failed":      true,
	"json_schema_non_strict_unsupported": true,
	"provider_error":                     true,
	"provider_failed":                    true,
	"provider_disconnected":              true,
	"provider_timeout":                   true,
	"upstream_provider_error":            true,
	"routed_backend_unavailable":         true,
	"routed_backend_busy":                true,
	"routed_model_billing_unsupported":   true,
	"routed_model_unpriced":              true,
	"routed_model_demo_unsupported":      true,
	"routed_billing_unavailable":         true,
	"routed_hold_not_found":              true,
	"provider_unavailable":               true,
	"allowance_exhausted":                true,
	"insufficient_balance":               true,
	"insufficient_quota":                 true,
	"provisional_quota_exceeded":         true,
	"quota_exhausted":                    true,
	"budget_reached":                     true,
	"rate_limited":                       true,
	"concurrency_limit_exceeded":         true,
	"account_request_rate_exceeded":      true,
	"account_concurrency_exceeded":       true,
	"demo_concurrency_exceeded":          true,
	"duplicate_request_id":               true,
	"idempotency_unavailable":            true,
	"idempotency_key_replayed":           true,
	"idempotency_key_body_mismatch":      true,
	"idempotency_conflict":               true,
	"idempotency_key_reused":             true,
	"invalid_request":                    true,
	"invalid_request_body":               true,
	"unsupported_parameter":              true,
	"unsupported_content_shape":          true,
	"unsupported_media":                  true,
	"unsupported_tool_type":              true,
	"max_tokens_exceeded":                true,
	"n_must_be_1":                        true,
	"swarm_model_required":               true,
	"error_model_not_loaded":             true,
	"error_context_exceeded":             true,
	"error_queue_full":                   true,
	"error_internal":                     true,
	"tier2_hash_verified_required":       true,
	"tier2_hash_mismatch":                true,
	"tier2_encrypted_leg_required":       true,
	"tier2_attestation_required":         true,
	"tier2_hard_pin_predicate_failed":    true,
	"tier2_metadata_unavailable":         true,
	"response_byte_cap_exceeded":         true,
	"stream_output_exceeded":             true,
	"stream_truncated":                   true,
	"stream_malformed":                   true,
	"invalid_provider_response":          true,
	"invalid_provider_usage":             true,
	"invalid_buyer_hold":                 true,
	"overloaded_error":                   true,
}

// opaqueUpstreamFaultCodes lists error codes whose raw messages often carry
// third-party vendor text and should always be replaced with canonical copy.
var opaqueUpstreamFaultCodes = map[string]bool{
	"error_internal":         true,
	"error_queue_full":       true,
	"error_model_not_loaded": true,
	"provider_error":         true,
	"provider_failed":        true,
	"provider_disconnected":  true,
	"provider_timeout":       true,
}

var canonicalBuyerErrorTypes = map[string]bool{
	"invalid_request_error":   true,
	"rate_limit_exceeded":     true,
	"rate_limit_error":        true,
	"insufficient_quota":      true,
	"insufficient_balance":    true,
	"permission_error":        true,
	"authentication_error":    true,
	"not_found_error":         true,
	"service_unavailable":     true,
	"upstream_provider_error": true,
	"upstream_error":          true,
	"api_error":               true,
	"server_error":            true,
	"overloaded_error":        true,
}

// copySanitizedErrorHeaders copies strictly allowlisted Malibu-safe headers
// (plus receipt headers when allowReceipt is true) onto an error response,
// preventing arbitrary upstream headers from leaking to callers.
func copySanitizedErrorHeaders(dst, src http.Header, allowReceipt bool) {
	if dst == nil || src == nil {
		return
	}
	dst.Del(poolModelDisclosureResponseHeader)
	dst.Del(poolManifestCoreDigestResponseHeader)
	for key, values := range src {
		if allowReceipt && isReceiptResponseHeader(key) {
			for _, value := range values {
				if receipt := buyerVisibleReceiptHeader(value); receipt != "" {
					dst.Add(key, receipt)
				}
			}
			continue
		}
		if isStreamingModeResponseHeader(key) {
			for _, value := range values {
				if mode := buyerVisibleStreamingModeHeader(value); mode != "" {
					dst.Set(streamingModeResponseHeader, mode)
					break
				}
			}
			continue
		}
		if strings.EqualFold(key, routeTraceResponseHeader) {
			for _, value := range values {
				if trace := buyerVisibleRouteTraceHeader(value); trace != "" {
					dst.Set(routeTraceResponseHeader, trace)
					break
				}
			}
			continue
		}
		if isEngineResponseHeader(key) {
			for _, value := range values {
				if class := buyerVisibleEngineHeader(value); class != "" {
					dst.Set(engineResponseHeader, class)
					break
				}
			}
			continue
		}
	}
}

func isCanonicalUpstreamErrorCode(code string) bool {
	if code == "" {
		return false
	}
	return coordinatorPassthroughCodes[code] || gatewayRetryableByCode[code] || gatewayPermanentCodes[code]
}

func defaultErrorDescriptorForStatus(status int) (outStatus int, errType, errCode, errMsg string) {
	switch {
	case status == http.StatusBadRequest:
		return http.StatusBadRequest, "invalid_request_error", "invalid_request", "Upstream request was rejected"
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return http.StatusBadGateway, "api_error", "upstream_provider_error", "Upstream provider failed"
	case status == http.StatusNotFound:
		return http.StatusNotFound, "invalid_request_error", "not_found", "Requested resource was not found"
	case status == http.StatusConflict:
		return http.StatusConflict, "invalid_request_error", "invalid_request", "Request conflict"
	case status == http.StatusRequestEntityTooLarge:
		return http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request payload exceeds limit"
	case status == http.StatusUnprocessableEntity:
		return http.StatusBadRequest, "invalid_request_error", "invalid_request", "Upstream request was rejected"
	case status == http.StatusTooManyRequests:
		return http.StatusTooManyRequests, "rate_limit_exceeded", "rate_limited", "Rate limit exceeded"
	case status == http.StatusServiceUnavailable:
		return http.StatusServiceUnavailable, "service_unavailable", "no_provider_available", "No eligible provider available"
	case status == http.StatusGatewayTimeout:
		return http.StatusGatewayTimeout, "api_error", "provider_timeout", "Provider timed out"
	default:
		if status >= 400 && status < 500 {
			return http.StatusBadRequest, "invalid_request_error", "invalid_request", "Upstream request was rejected"
		}
		return http.StatusBadGateway, "api_error", "upstream_provider_error", "Upstream provider failed"
	}
}

func canonicalMessageForCodeOrStatus(status int, code string) string {
	switch code {
	case "no_provider_available":
		return "No eligible provider available"
	case "byom_non_settlement_unavailable":
		return "No settlement-capable BYOM provider is available"
	case "route_snapshot_failed":
		return "Could not record route snapshot"
	case "model_not_found":
		return "Requested model was not found"
	case "context_length_exceeded", "context_exceeds_capacity":
		return "Input exceeds model context capacity"
	case "provisional_quota_exceeded", "quota_exhausted", "allowance_exhausted", "rate_limited", "concurrency_limit_exceeded":
		return "Rate limit exceeded"
	case "insufficient_balance":
		return "Insufficient balance"
	case "provider_timeout":
		return "Provider timed out"
	case "provider_disconnected":
		return "Provider disconnected"
	case "routed_backend_unavailable", "provider_unavailable":
		return "Upstream service unavailable"
	case "tool_calls_dropped":
		return "The model's tool calls were all dropped"
	default:
		_, _, _, fallback := defaultErrorDescriptorForStatus(status)
		return fallback
	}
}

func isSafeUpstreamErrorMessage(msg string) bool {
	trimmed := strings.TrimSpace(msg)
	if trimmed == "" || len(trimmed) > 512 {
		return false
	}
	if strings.ContainsAny(trimmed, "\r\n\t<>") {
		return false
	}
	lower := strings.ToLower(trimmed)
	for _, needle := range []string{
		"goroutine ", ".go:", "panic:", "traceback", "stack trace",
		"dial tcp", "no such host", "connection refused", "i/o timeout",
		"sql:", "sqlite", "postgres",
		"/users/", "/opt/", "/home/", "/var/", "/etc/", "/usr/",
		"[::", "localhost:",
	} {
		if strings.Contains(lower, needle) {
			return false
		}
	}
	if ipv4LiteralRE.MatchString(trimmed) ||
		internalHostPortRE.MatchString(trimmed) ||
		bearerSecretRE.MatchString(trimmed) ||
		prefixedKeySecretRE.MatchString(trimmed) {
		return false
	}
	for _, rawURL := range urlPrefixRE.FindAllString(lower, -1) {
		rest := strings.TrimPrefix(strings.TrimPrefix(rawURL, "https://"), "http://")
		host := strings.SplitN(strings.SplitN(rest, "/", 2)[0], ":", 2)[0]
		if host != "malibu.tech" && !strings.HasSuffix(host, ".malibu.tech") {
			return false
		}
	}
	return true
}

func sanitizeErrorParam(param any) any {
	s, ok := param.(string)
	if !ok {
		return nil
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || !errorParamSlugRE.MatchString(trimmed) {
		return nil
	}
	return trimmed
}

func normalizeCanonicalErrorType(rawType, code string, status int) string {
	trimmed := strings.TrimSpace(rawType)
	if canonicalBuyerErrorTypes[trimmed] {
		return trimmed
	}
	if code == "no_provider_available" && status == http.StatusServiceUnavailable {
		return "service_unavailable"
	}
	if code == "model_not_found" || code == "context_length_exceeded" {
		return "invalid_request_error"
	}
	_, fallbackType, _, _ := defaultErrorDescriptorForStatus(status)
	return fallbackType
}

// sanitizeUpstreamErrorResponse normalizes any HTTP >= 400 error body into
// Malibu's canonical error JSON envelope while stripping non-canonical fields
// and redacting raw upstream text, HTML, URLs, IPs, paths, or stack traces.
func sanitizeUpstreamErrorResponse(status int, body []byte, allowCoordExtras bool, allowUsage bool) (int, []byte) {
	if status < 400 || status >= 600 {
		status = http.StatusBadGateway
	}
	status, body = clientContextOverflow(status, body)

	var env upstreamErrorEnvelope
	parsed := json.Unmarshal(body, &env) == nil && env.Error != nil

	defStatus, defType, defCode, defMsg := defaultErrorDescriptorForStatus(status)
	outStatus := status
	safeType := defType
	safeCode := defCode
	safeMsg := defMsg
	safeParam := any(nil)
	retryable := gatewayRetryable(defCode)

	if parsed {
		rawCode := ""
		if codeStr, ok := env.Error.Code.(string); ok {
			rawCode = strings.TrimSpace(codeStr)
		}
		if errorCodeSlugRE.MatchString(rawCode) && isCanonicalUpstreamErrorCode(rawCode) {
			safeCode = rawCode
			safeType = normalizeCanonicalErrorType(env.Error.Type, safeCode, status)
			safeParam = sanitizeErrorParam(env.Error.Param)
			if !opaqueUpstreamFaultCodes[safeCode] && isSafeUpstreamErrorMessage(env.Error.Message) {
				safeMsg = strings.TrimSpace(env.Error.Message)
			} else {
				safeMsg = canonicalMessageForCodeOrStatus(status, safeCode)
			}
			if env.Error.Retryable != nil {
				retryable = *env.Error.Retryable
			} else {
				retryable = gatewayRetryable(safeCode)
			}
		} else {
			outStatus = defStatus
		}
	} else {
		outStatus = defStatus
	}

	errObj := map[string]any{
		"message":   safeMsg,
		"type":      safeType,
		"code":      safeCode,
		"param":     safeParam,
		"retryable": retryable,
	}
	if parsed && allowCoordExtras {
		if env.Error.InferenceRan != nil {
			errObj["inference_ran"] = *env.Error.InferenceRan
		}
		if env.Error.SettlementRan != nil {
			errObj["settlement_ran"] = *env.Error.SettlementRan
		}
		if env.Error.RequestID != nil {
			if rid, ok := env.Error.RequestID.(string); ok && isUUIDLike(rid) {
				errObj["request_id"] = rid
			}
		} else {
			// Preserve explicit `"request_id": null` when sent by canonical coordinator envelopes.
			var rawTop map[string]json.RawMessage
			if json.Unmarshal(body, &rawTop) == nil {
				var rawErr map[string]json.RawMessage
				if json.Unmarshal(rawTop["error"], &rawErr) == nil {
					if _, hasReqID := rawErr["request_id"]; hasReqID {
						errObj["request_id"] = nil
					}
				}
			}
		}
	}
	out := map[string]any{"error": errObj}
	if parsed && allowUsage && safeCode == toolCallsDroppedCode && len(bytes.TrimSpace(env.Usage)) > 0 {
		var rawUsage map[string]any
		if json.Unmarshal(env.Usage, &rawUsage) == nil && rawUsage != nil {
			cleanUsage := map[string]any{}
			for _, k := range []string{"prompt_tokens", "completion_tokens", "total_tokens"} {
				if v, ok := rawUsage[k]; ok {
					cleanUsage[k] = v
				}
			}
			if len(cleanUsage) > 0 {
				out["usage"] = cleanUsage
			}
		}
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		fallback, _ := json.Marshal(map[string]any{
			"error": map[string]any{
				"message":   defMsg,
				"type":      defType,
				"code":      defCode,
				"param":     nil,
				"retryable": gatewayRetryable(defCode),
			},
		})
		return outStatus, fallback
	}
	return outStatus, encoded
}

// sanitizeStreamErrorFields normalizes mid-stream error frame fields so raw
// upstream codes and error details are never echoed in SSE error events.
func sanitizeStreamErrorFields(rawCode, rawType, rawMessage string, retryableOverride *bool) (safeCode, safeType, safeMsg string, retryable bool) {
	code := strings.TrimSpace(rawCode)
	if !errorCodeSlugRE.MatchString(code) || !isCanonicalUpstreamErrorCode(code) {
		safeCode = "upstream_provider_error"
		safeType = "api_error"
		safeMsg = "Upstream provider failed"
		retryable = gatewayRetryable(safeCode)
		return safeCode, safeType, safeMsg, retryable
	}
	safeCode = code
	safeType = normalizeCanonicalErrorType(rawType, safeCode, http.StatusBadGateway)
	if !opaqueUpstreamFaultCodes[safeCode] && isSafeUpstreamErrorMessage(rawMessage) {
		safeMsg = strings.TrimSpace(rawMessage)
	} else {
		safeMsg = canonicalMessageForCodeOrStatus(http.StatusBadGateway, safeCode)
	}
	if retryableOverride != nil {
		retryable = *retryableOverride
	} else {
		retryable = gatewayRetryable(safeCode)
	}
	return safeCode, safeType, safeMsg, retryable
}
