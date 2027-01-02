package router

import (
	"bytes"
	"encoding/json"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

// upstreamErrorEnvelope represents the sanitizable error payload extracted from
// upstream or coordinator JSON error responses.
type upstreamErrorEnvelope struct {
	Error *struct {
		Message       string          `json:"message"`
		Type          string          `json:"type"`
		Code          any             `json:"code"`
		Param         any             `json:"param"`
		Retryable     *bool           `json:"retryable"`
		InferenceRan  *bool           `json:"inference_ran"`
		SettlementRan *bool           `json:"settlement_ran"`
		RequestID     any             `json:"request_id"`
		Reason        string          `json:"reason"`
		MacProvider   json.RawMessage `json:"macprovider"`
	} `json:"error"`
	Usage json.RawMessage `json:"usage"`
}

// sanitizeErrorOptions controls trust boundary behavior between untrusted
// upstream/coordinator hops and gateway-authored adapter reformatting.
type sanitizeErrorOptions struct {
	AllowCoordExtras      bool
	AllowUsage            bool
	TrustGatewayCodes     bool
	RemapAuthToBadGateway bool
	PreserveAdapterFields bool
}

var (
	ipv4LiteralRE           = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
	anySchemeURLRE          = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^\s"'<>]+`)
	protocolRelativeRE      = regexp.MustCompile(`(?i)(?:^|[\s"'(\[=;,])//[a-z0-9_.-]+(?:[/:?#\s,;)'"\]!.]|$)`)
	internalHostPortRE      = regexp.MustCompile(`(?i)\b[a-z0-9-]+(?:\.[a-z0-9-]+)*(?:\.internal|\.local|\.ts\.net|\.svc|\.cluster\.local|\.lan|\.corp|\.home|\.arpa)(?::\d+)?\b`)
	localhostRE             = regexp.MustCompile(`(?i)\blocalhost\b`)
	hostPortRE              = regexp.MustCompile(`[a-zA-Z0-9_.-]*[a-zA-Z][a-zA-Z0-9_.-]*:[0-9]{2,5}\b`)
	bearerSecretRE          = regexp.MustCompile(`(?i)\b(?:bearer|basic)\s+(?:[a-zA-Z0-9._+/=-]{10,}|[^\s]*[0-9._+/=-][^\s]*)`)
	prefixedKeySecretRE     = regexp.MustCompile(`\b(?:sk|rk|pk|mp|mps|ghp|gho|ghu|ghs|ghr|xoxb|xoxp|AKIA|AIza)[_-]?[a-zA-Z0-9_-]{8,}\b`)
	jwtTokenRE              = regexp.MustCompile(`\beyJ[a-zA-Z0-9_-]{8,}\.[a-zA-Z0-9_-]{4,}`)
	errorCodeSlugRE         = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)
	errorParamSlugRE        = regexp.MustCompile(`^[a-zA-Z0-9_.\[\]/-]{1,64}$`)
	internalLegTermRE       = regexp.MustCompile(`(?:^|[^a-zA-Z])([Ll]egs?)(?:[^a-z]|[A-Z]|$)|[a-zA-Z](Legs?)(?:[^a-z]|[A-Z]|$)|(?:^|[^a-zA-Z]|[a-z])(LEGS?)(?:[^A-Z]|$)`)
	internalUnambiguousSubS = []string{"seller", "upstream", "provider", "exchange", "macprovider", "routed_backend", "routed backend", "no_eligible_offer"}
)

const unsupportedImageInputMessage = "Image input is not supported for this model."

func containsInternalRoutingTerm(s string) bool {
	if s == "" {
		return false
	}
	lower := strings.ToLower(s)
	for _, sub := range internalUnambiguousSubS {
		if strings.Contains(lower, sub) {
			return true
		}
	}
	return internalLegTermRE.MatchString(s)
}

// coordinatorPassthroughCodes lists canonical coordinator and gateway error
// codes whose normalized structure and vetted error messages may be preserved
// across upstream sanitization. Gateway-only auth/admin/internal codes are
// intentionally excluded unless TrustGatewayCodes is true.
var coordinatorPassthroughCodes = map[string]bool{
	"model_not_found":                                         true,
	"model_not_supported":                                     true,
	"model_version_floor_unmet":                               true,
	"vision_capacity_unavailable":                             true,
	"context_length_exceeded":                                 true,
	"context_exceeds_capacity":                                true,
	"no_provider_available":                                   true,
	"byom_non_settlement_unavailable":                         true,
	"route_snapshot_failed":                                   true,
	"request_canceled":                                        true,
	"request_log_failed":                                      true,
	"preflight_rejected":                                      true,
	"pool_unavailable":                                        true,
	"pool_selection_invalid":                                  true,
	"pool_state_stale":                                        true,
	"pool_policy_stale":                                       true,
	"pool_policy_not_found":                                   true,
	"pool_policy_unavailable":                                 true,
	"pool_status_not_found":                                   true,
	"pool_status_unavailable":                                 true,
	"pool_no_eligible_member":                                 true,
	"pool_provider_capability_unsatisfied":                    true,
	"pool_binary_too_old":                                     true,
	"pool_model_not_allowed":                                  true,
	"pool_attestation_unsatisfied":                            true,
	"pool_encrypted_leg_unsatisfied":                          true,
	"pool_settlement_mode_unsatisfied":                        true,
	"pool_manifest_mismatch":                                  true,
	"engine_unavailable":                                      true,
	"invalid_engine_selection":                                true,
	"tool_calls_dropped":                                      true,
	"tool_selection_validation_failed":                        true,
	"tool_grammar_provider_unavailable":                       true,
	"tool_call_final_close_failed":                            true,
	"malformed_tool_call":                                     true,
	"malformed_tool_call_final_json":                          true,
	"provider_stream_downgraded":                              true,
	"invalid_tools":                                           true,
	"invalid_tool_choice":                                     true,
	"unsupported_tool_choice":                                 true,
	"unsupported_tool_schema":                                 true,
	"tools_unsupported_for_model":                             true,
	"unsupported_modelID_for_multi_turn":                      true,
	"tool_result_too_large":                                   true,
	"tool_results_aggregate_too_large":                        true,
	"tool_call_arguments_too_large":                           true,
	"tool_call_arguments_aggregate_too_large":                 true,
	"messages_too_long":                                       true,
	"too_many_tool_calls":                                     true,
	"invalid_tool_call_id":                                    true,
	"tool_call_id_not_found":                                  true,
	"duplicate_tool_call_id":                                  true,
	"tool_call_result_out_of_order":                           true,
	"malformed_json_response":                                 true,
	"json_schema_validation_failed":                           true,
	"json_schema_missing_name":                                true,
	"json_schema_missing_schema":                              true,
	"json_schema_invalid_name":                                true,
	"json_schema_non_strict_unsupported":                      true,
	"streaming_json_schema_unsupported":                       true,
	"streaming_json_object_unsupported":                       true,
	"json_schema_unsupported_keyword":                         true,
	"json_schema_strict_requires_additional_properties_false": true,
	"json_schema_strict_requires_all_properties_required":     true,
	"json_schema_invalid_const_or_enum_type":                  true,
	"json_schema_too_deep":                                    true,
	"json_schema_too_large":                                   true,
	"provider_error":                                          true,
	"provider_failed":                                         true,
	"provider_disconnected":                                   true,
	"provider_timeout":                                        true,
	"provider_not_found":                                      true,
	"provider_response_too_large":                             true,
	"upstream_provider_error":                                 true,
	"routed_backend_unavailable":                              true,
	"routed_backend_busy":                                     true,
	"routed_model_billing_unsupported":                        true,
	"routed_model_unpriced":                                   true,
	"routed_model_demo_unsupported":                           true,
	"routed_billing_unavailable":                              true,
	"routed_hold_not_found":                                   true,
	"provider_unavailable":                                    true,
	"allowance_exhausted":                                     true,
	"allowance_unavailable":                                   true,
	"insufficient_balance":                                    true,
	"insufficient_quota":                                      true,
	"key_budget_exceeded":                                     true,
	"model_not_allowed_for_key":                               true,
	"provisional_quota_exceeded":                              true,
	"quota_exhausted":                                         true,
	"budget_reached":                                          true,
	"rate_limited":                                            true,
	"concurrency_limit_exceeded":                              true,
	"account_request_rate_exceeded":                           true,
	"account_concurrency_exceeded":                            true,
	"demo_concurrency_exceeded":                               true,
	"duplicate_request_id":                                    true,
	"idempotency_unavailable":                                 true,
	"idempotency_key_replayed":                                true,
	"idempotency_key_body_mismatch":                           true,
	"idempotency_reservation_failed":                          true,
	"idempotency_conflict":                                    true,
	"idempotency_key_reused":                                  true,
	"invalid_request":                                         true,
	"invalid_request_body":                                    true,
	"invalid_payload":                                         true,
	"invalid_json":                                            true,
	"invalid_image_input":                                     true,
	"image_input_too_large":                                   true,
	"invalid_internal_max_output_tokens":                      true,
	"request_content_encoding_unsupported":                    true,
	"request_body_too_large":                                  true,
	"request_too_large":                                       true,
	"byte_cap_exceeded":                                       true,
	"unsupported_parameter":                                   true,
	"unsupported_content_shape":                               true,
	"unsupported_media":                                       true,
	"unsupported_tool_type":                                   true,
	"max_tokens_exceeded":                                     true,
	"n_must_be_1":                                             true,
	"swarm_model_required":                                    true,
	"error_model_not_loaded":                                  true,
	"error_context_exceeded":                                  true,
	"error_queue_full":                                        true,
	"error_internal":                                          true,
	"tier2_hash_verified_required":                            true,
	"tier2_hash_mismatch":                                     true,
	"tier2_encrypted_leg_required":                            true,
	"tier2_attestation_required":                              true,
	"tier2_hard_pin_predicate_failed":                         true,
	"tier2_aead_decrypt_failed":                               true,
	"tier2_output_encoding_invalid":                           true,
	"tier2_metadata_unavailable":                              true,
	"autotune_feed_not_found":                                 true,
	"catalog_not_found":                                       true,
	"session_ended":                                           true,
	"malformed_settlement_stream":                             true,
	"fleet_cache_purge_unavailable":                           true,
	"settlement_finality_failed":                              true,
	"settlement_receipt_lookup_failed":                        true,
	"ehbp_unavailable":                                        true,
	"ehbp_pool_unsupported":                                   true,
	"ehbp_provider_unavailable":                               true,
	"ehbp_keys_unavailable":                                   true,
	"ehbp_capacity_exhausted":                                 true,
	"ehbp_dispatch_failed":                                    true,
	"ehbp_relay_failed":                                       true,
	"ehbp_upstream_failed":                                    true,
	"ehbp_invalid_response":                                   true,
	"invalid_ehbp_encapsulated_key":                           true,
	"invalid_ehbp_family":                                     true,
	"response_byte_cap_exceeded":                              true,
	"stream_output_exceeded":                                  true,
	"stream_truncated":                                        true,
	"stream_malformed":                                        true,
	"invalid_provider_response":                               true,
	"invalid_provider_usage":                                  true,
	"invalid_buyer_hold":                                      true,
	"overloaded_error":                                        true,
	"upstream_error":                                          true,
}

// opaqueUpstreamFaultCodes lists error codes whose raw upstream messages often
// carry third-party vendor text and must be replaced with canonical copy when
// received from an untrusted upstream hop.
var opaqueUpstreamFaultCodes = map[string]bool{
	"error_internal":             true,
	"error_queue_full":           true,
	"error_model_not_loaded":     true,
	"error_context_exceeded":     true,
	"provider_error":             true,
	"provider_failed":            true,
	"provider_disconnected":      true,
	"provider_timeout":           true,
	"upstream_provider_error":    true,
	"upstream_error":             true,
	"overloaded_error":           true,
	"routed_backend_unavailable": true,
	"routed_backend_busy":        true,
	"ehbp_upstream_failed":       true,
	"ehbp_dispatch_failed":       true,
	"ehbp_relay_failed":          true,
	"ehbp_provider_unavailable":  true,
	"route_snapshot_failed":      true,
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

// sanitizedNonRetryableCodes tracks coordinator/protocol permanent codes whose
// sanitized responses must always report retryable=false regardless of upstream hints.
var sanitizedNonRetryableCodes = map[string]bool{
	"model_not_found":                                         true,
	"model_not_supported":                                     true,
	"model_version_floor_unmet":                               true,
	"context_exceeds_capacity":                                true,
	"error_context_exceeded":                                  true,
	"tool_calls_dropped":                                      true,
	"tool_selection_validation_failed":                        true,
	"malformed_tool_call":                                     true,
	"malformed_tool_call_final_json":                          true,
	"malformed_json_response":                                 true,
	"json_schema_validation_failed":                           true,
	"json_schema_missing_name":                                true,
	"json_schema_missing_schema":                              true,
	"json_schema_invalid_name":                                true,
	"unsupported_parameter":                                   true,
	"unsupported_tool_type":                                   true,
	"unsupported_tool_choice":                                 true,
	"unsupported_tool_schema":                                 true,
	"tools_unsupported_for_model":                             true,
	"unsupported_modelID_for_multi_turn":                      true,
	"tool_result_too_large":                                   true,
	"tool_results_aggregate_too_large":                        true,
	"tool_call_arguments_too_large":                           true,
	"tool_call_arguments_aggregate_too_large":                 true,
	"messages_too_long":                                       true,
	"too_many_tool_calls":                                     true,
	"invalid_tool_call_id":                                    true,
	"tool_call_id_not_found":                                  true,
	"duplicate_tool_call_id":                                  true,
	"tool_call_result_out_of_order":                           true,
	"invalid_payload":                                         true,
	"invalid_image_input":                                     true,
	"image_input_too_large":                                   true,
	"request_body_too_large":                                  true,
	"byte_cap_exceeded":                                       true,
	"response_byte_cap_exceeded":                              true,
	"idempotency_key_replayed":                                true,
	"idempotency_key_body_mismatch":                           true,
	"idempotency_conflict":                                    true,
	"idempotency_key_reused":                                  true,
	"routed_hold_not_found":                                   true,
	"pool_selection_invalid":                                  true,
	"pool_manifest_mismatch":                                  true,
	"pool_no_eligible_member":                                 true,
	"pool_model_not_allowed":                                  true,
	"pool_policy_not_found":                                   true,
	"pool_status_not_found":                                   true,
	"pool_provider_capability_unsatisfied":                    true,
	"pool_binary_too_old":                                     true,
	"pool_attestation_unsatisfied":                            true,
	"pool_encrypted_leg_unsatisfied":                          true,
	"pool_settlement_mode_unsatisfied":                        true,
	"invalid_engine_selection":                                true,
	"invalid_ehbp_encapsulated_key":                           true,
	"invalid_ehbp_family":                                     true,
	"invalid_tools":                                           true,
	"invalid_tool_choice":                                     true,
	"streaming_json_schema_unsupported":                       true,
	"streaming_json_object_unsupported":                       true,
	"json_schema_unsupported_keyword":                         true,
	"json_schema_strict_requires_additional_properties_false": true,
	"json_schema_strict_requires_all_properties_required":     true,
	"json_schema_invalid_const_or_enum_type":                  true,
	"json_schema_too_deep":                                    true,
	"json_schema_too_large":                                   true,
}

func isCanonicalErrorCode(code string, trustGatewayCodes bool) bool {
	if code == "" {
		return false
	}
	if coordinatorPassthroughCodes[code] {
		return true
	}
	if trustGatewayCodes {
		return gatewayRetryableByCode[code] || gatewayPermanentCodes[code]
	}
	return false
}

func resolveSanitizedRetryable(code string, candidate *bool) bool {
	if gatewayPermanentCodes[code] || sanitizedNonRetryableCodes[code] {
		return false
	}
	if candidate != nil {
		return *candidate
	}
	return gatewayRetryable(code)
}

func defaultErrorDescriptorForStatus(status int) (outStatus int, errType, errCode, errMsg string) {
	switch {
	case status == http.StatusBadRequest:
		return http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid request. Please check your parameters and try again."
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return http.StatusBadGateway, "api_error", "upstream_provider_error", "Service temporarily unavailable. Please try again shortly."
	case status == http.StatusNotFound:
		return http.StatusNotFound, "invalid_request_error", "not_found", "Requested resource was not found"
	case status == http.StatusConflict:
		return http.StatusConflict, "invalid_request_error", "invalid_request", "Request conflict"
	case status == http.StatusRequestEntityTooLarge:
		return http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request payload exceeds limit"
	case status == http.StatusUnprocessableEntity:
		return http.StatusUnprocessableEntity, "invalid_request_error", "invalid_request", "Invalid request. Please check your parameters and try again."
	case status == http.StatusTooManyRequests:
		return http.StatusTooManyRequests, "rate_limit_exceeded", "rate_limited", "Rate limit exceeded"
	case status == http.StatusServiceUnavailable:
		return http.StatusServiceUnavailable, "service_unavailable", "no_provider_available", "Service temporarily unavailable. Please try again shortly."
	case status == http.StatusGatewayTimeout:
		return http.StatusGatewayTimeout, "api_error", "provider_timeout", "Request timed out. Please try again."
	default:
		if status >= 400 && status < 500 {
			return http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid request. Please check your parameters and try again."
		}
		return http.StatusBadGateway, "api_error", "upstream_provider_error", "Service temporarily unavailable. Please try again shortly."
	}
}

func canonicalMessageForCodeOrStatus(status int, code string) string {
	switch code {
	case "no_provider_available":
		return "Service temporarily unavailable. Please try again shortly."
	case "byom_non_settlement_unavailable":
		return "This model is temporarily unavailable. Please try again shortly."
	case "relay_blind_committed_failed":
		return "Execution failed after validation; do not resubmit"
	case "route_snapshot_failed":
		return "Could not durably record route snapshot"
	case "model_not_found":
		return "Requested model was not found"
	case "context_length_exceeded", "context_exceeds_capacity":
		return "Input exceeds model context capacity"
	case "provisional_quota_exceeded", "quota_exhausted", "allowance_exhausted", "rate_limited", "concurrency_limit_exceeded":
		return "Rate limit exceeded"
	case "insufficient_balance":
		return "Insufficient balance"
	case "key_budget_exceeded":
		return keyBudgetExceededMessage
	case "model_not_allowed_for_key":
		return keyModelNotAllowedMessage
	case "provider_timeout":
		return "Request timed out. Please try again."
	case "request_body_timeout":
		return requestBodyTimeoutMessage
	case "provider_disconnected":
		return "Stream interrupted. Please try again."
	case "routed_backend_unavailable", "provider_unavailable":
		return "Service temporarily unavailable. Please try again shortly."
	case "routed_backend_busy":
		return "Service is temporarily busy. Please try again shortly."
	case "free_model_requires_subscription":
		return "The free model needs an active paid subscription. Use the paid model instead."
	case "free_model_daily_limit":
		return "Daily free request limit reached. Use the paid model instead."
	case "free_model_unavailable":
		return "Free capacity is unavailable right now. Use the paid model instead."
	case "tool_calls_dropped":
		return "The model's tool calls were all dropped"
	case "unsupported_media":
		return unsupportedImageInputMessage
	case "overloaded_error":
		return "Service is temporarily busy. Please try again shortly."
	default:
		_, _, _, fallback := defaultErrorDescriptorForStatus(status)
		return fallback
	}
}

func containsIPAddressLiteral(s string) bool {
	if ipv4LiteralRE.MatchString(s) {
		return true
	}
	fields := strings.FieldsFunc(s, func(r rune) bool {
		return !(r == ':' || r == '.' || r == '%' || (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F'))
	})
	for _, tok := range fields {
		cand := strings.Trim(tok, ".")
		if cand == "" {
			continue
		}
		if pct := strings.IndexByte(cand, '%'); pct >= 0 {
			cand = cand[:pct]
		}
		if _, err := netip.ParseAddr(cand); err == nil {
			return true
		}
		// Check substrings after ':' so glued forms like a:2001:db8::1 or :fe80::1
		// are isolated and parsed.
		for i := 0; i < len(cand); i++ {
			if cand[i] == ':' && i+1 < len(cand) {
				sub := cand[i+1:]
				if _, err := netip.ParseAddr(sub); err == nil {
					return true
				}
			}
		}
	}
	return false
}

func isAllowedMalibuURL(rawURL string) bool {
	cleaned := strings.TrimRight(rawURL, ".,;)")
	u, err := url.Parse(cleaned)
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Port() != "" {
		return false
	}
	if !strings.EqualFold(u.Scheme, "https") {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return false
	}
	return host == "malibu.tech" || strings.HasSuffix(host, ".malibu.tech")
}

func isSafeUpstreamErrorMessage(msg string) bool {
	trimmed := strings.TrimSpace(msg)
	if trimmed == "" || len(trimmed) > 512 {
		return false
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f || r == '<' || r == '>' || r == '\u00a0' || !unicode.IsPrint(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	lower := strings.ToLower(trimmed)
	for _, needle := range []string{
		"goroutine ", ".go:", ".py:", ".rs:", ".js:", ".ts:",
		"panic:", "traceback", "stack trace",
		"dial tcp", "dial udp", "dial unix", "no such host", "connection refused", "i/o timeout",
		"sql:", "sqlite", "postgres", "redis:",
		"/users/", "/opt/", "/home/", "/var/", "/etc/", "/usr/", "/tmp/", "/private/", "/volumes/", "/srv/", "/root/", "/app/",
		`c:\`, `d:\`,
	} {
		if strings.Contains(lower, needle) {
			return false
		}
	}
	if containsIPAddressLiteral(trimmed) ||
		localhostRE.MatchString(trimmed) ||
		internalHostPortRE.MatchString(trimmed) ||
		hostPortRE.MatchString(trimmed) ||
		protocolRelativeRE.MatchString(trimmed) ||
		bearerSecretRE.MatchString(trimmed) ||
		prefixedKeySecretRE.MatchString(trimmed) ||
		jwtTokenRE.MatchString(trimmed) ||
		containsInternalRoutingTerm(trimmed) {
		return false
	}
	for _, idx := range anySchemeURLRE.FindAllStringIndex(trimmed, -1) {
		if idx[0] > 0 {
			prev := trimmed[idx[0]-1]
			if prev == '_' || (prev >= 'a' && prev <= 'z') || (prev >= 'A' && prev <= 'Z') || (prev >= '0' && prev <= '9') {
				return false
			}
		}
		if !isAllowedMalibuURL(trimmed[idx[0]:idx[1]]) {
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
	if strings.Contains(trimmed, "..") || strings.Contains(trimmed, "//") {
		return nil
	}
	if strings.HasPrefix(trimmed, "/") {
		lower := strings.ToLower(strings.TrimPrefix(trimmed, "/"))
		seg := lower
		if slash := strings.IndexByte(seg, '/'); slash >= 0 {
			seg = seg[:slash]
		}
		for _, osRoot := range []string{
			"app", "bin", "boot", "dev", "etc", "home", "lib", "lib64",
			"media", "mnt", "opt", "private", "proc", "root", "run",
			"sbin", "srv", "sys", "tmp", "usr", "users", "var", "volumes",
		} {
			if seg == osRoot || strings.HasPrefix(seg, osRoot+"_") {
				return nil
			}
		}
		for _, needle := range []string{"passwd", "shadow", "environ"} {
			if strings.Contains(lower, needle) {
				return nil
			}
		}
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

func sanitizeNumericUsageMap(raw json.RawMessage) map[string]any {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil || m == nil {
		return nil
	}
	extractNonNegInt := func(v any) (int64, bool) {
		num, ok := v.(json.Number)
		if !ok {
			return 0, false
		}
		if i, err := num.Int64(); err == nil && i >= 0 && i <= math.MaxInt64 {
			return i, true
		}
		return 0, false
	}
	clean := map[string]any{}
	for _, k := range []string{"prompt_tokens", "completion_tokens", "total_tokens", "cached_prompt_tokens"} {
		if v, exists := m[k]; exists {
			n, ok := extractNonNegInt(v)
			if !ok {
				return nil
			}
			clean[k] = n
		}
	}
	if rawDetails, ok := m["prompt_tokens_details"].(map[string]any); ok {
		if cached, ok := extractNonNegInt(rawDetails["cached_tokens"]); ok {
			clean["prompt_tokens_details"] = map[string]any{"cached_tokens": cached}
		}
	}
	if rawCompDetails, ok := m["completion_tokens_details"].(map[string]any); ok {
		if reasoning, ok := extractNonNegInt(rawCompDetails["reasoning_tokens"]); ok {
			clean["completion_tokens_details"] = map[string]any{"reasoning_tokens": reasoning}
		}
	}
	if len(clean) == 0 {
		return nil
	}
	return clean
}

// sanitizeUpstreamErrorResponse normalizes any HTTP >= 400 error body from an
// untrusted upstream or coordinator hop into Malibu's canonical error envelope.
func sanitizeUpstreamErrorResponse(status int, body []byte, allowCoordExtras bool, allowUsage bool) (int, []byte) {
	return sanitizeErrorEnvelopeWithOptions(status, body, sanitizeErrorOptions{
		AllowCoordExtras:      allowCoordExtras,
		AllowUsage:            allowUsage,
		TrustGatewayCodes:     false,
		RemapAuthToBadGateway: true,
		PreserveAdapterFields: false,
	})
}

func isCanonicalModelNotFoundMessage(msg string, trustGatewayCodes bool) bool {
	trimmed := strings.TrimSpace(msg)
	if trimmed == coordinatorGenericModelNotFoundMsg {
		return true
	}
	if !trustGatewayCodes {
		return false
	}
	prefix := strings.TrimSuffix(coordinatorGenericModelNotFoundMsg, ".") + ", including "
	if !strings.HasPrefix(trimmed, prefix) || !strings.HasSuffix(trimmed, ".") {
		return false
	}
	hint := strings.TrimSuffix(strings.TrimPrefix(trimmed, prefix), ".")
	if hint == "" || strings.HasPrefix(hint, "/") || strings.Contains(hint, "..") || strings.Contains(hint, "//") || strings.ContainsAny(hint, "[]") {
		return false
	}
	return errorParamSlugRE.MatchString(hint) && isSafeUpstreamErrorMessage(hint)
}

func isAllowedCanonicalErrorMessage(code, msg string, trustGatewayCodes bool) bool {
	trimmed := strings.TrimSpace(msg)
	if trustGatewayCodes && code == "unsupported_parameter" && trimmed == providerFieldUnsupportedMessage {
		return true
	}
	if code == "model_not_found" && isCanonicalModelNotFoundMessage(trimmed, trustGatewayCodes) {
		return true
	}
	return false
}

func sanitizeErrorEnvelopeWithOptions(status int, body []byte, opts sanitizeErrorOptions) (int, []byte) {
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

	forceBadGateway := opts.RemapAuthToBadGateway && (status == http.StatusUnauthorized || status == http.StatusForbidden)
	if forceBadGateway {
		outStatus = defStatus
	} else if parsed {
		rawCode := ""
		if codeStr, ok := env.Error.Code.(string); ok {
			rawCode = strings.TrimSpace(codeStr)
		}
		if (status == http.StatusBadRequest || status == http.StatusUnprocessableEntity) && rawCode == "image_input_unsupported" {
			outStatus = http.StatusBadRequest
			safeCode = "unsupported_media"
			safeType = "invalid_request_error"
			safeMsg = unsupportedImageInputMessage
			safeParam = nil
			retryable = false
		} else if errorCodeSlugRE.MatchString(rawCode) && isCanonicalErrorCode(rawCode, opts.TrustGatewayCodes) {
			safeCode = rawCode
			safeType = normalizeCanonicalErrorType(env.Error.Type, safeCode, status)
			safeParam = sanitizeErrorParam(env.Error.Param)
			if isAllowedCanonicalErrorMessage(safeCode, env.Error.Message, opts.TrustGatewayCodes) ||
				((opts.TrustGatewayCodes || !opaqueUpstreamFaultCodes[safeCode]) && isSafeUpstreamErrorMessage(env.Error.Message)) {
				safeMsg = strings.TrimSpace(env.Error.Message)
			} else {
				safeMsg = canonicalMessageForCodeOrStatus(status, safeCode)
			}
			retryable = resolveSanitizedRetryable(safeCode, env.Error.Retryable)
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
	if parsed && opts.AllowCoordExtras {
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
	if parsed && opts.PreserveAdapterFields {
		if env.Error.Reason != "" && errorCodeSlugRE.MatchString(env.Error.Reason) {
			errObj["reason"] = env.Error.Reason
		}
		if len(bytes.TrimSpace(env.Error.MacProvider)) > 0 && !bytes.Equal(bytes.TrimSpace(env.Error.MacProvider), []byte("null")) {
			var mp any
			if json.Unmarshal(env.Error.MacProvider, &mp) == nil && mp != nil {
				errObj["macprovider"] = mp
			}
		}
	}

	out := map[string]any{"error": errObj}
	if parsed && opts.AllowUsage && safeCode == toolCallsDroppedCode {
		if cleanUsage := sanitizeNumericUsageMap(env.Usage); cleanUsage != nil {
			out["usage"] = cleanUsage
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
		return outStatus, append(fallback, '\n')
	}
	return outStatus, append(encoded, '\n')
}

func isAllowedStreamErrorCode(code string) bool {
	if code == "" {
		return false
	}
	if coordinatorPassthroughCodes[code] {
		return true
	}
	switch code {
	case "request_timeout", "privacy_class_unconfirmed", "stream_malformed", "upstream_provider_error", "provider_timeout", "context_length_exceeded", "invalid_request", "internal_error":
		return true
	default:
		return false
	}
}

// sanitizeStreamErrorFields normalizes mid-stream error frame fields so raw
// upstream codes, gateway auth/admin codes, and error details are never echoed.
func sanitizeStreamErrorFields(rawCode, rawType, rawMessage string, retryableOverride *bool) (safeCode, safeType, safeMsg string, retryable bool) {
	code := strings.TrimSpace(rawCode)
	if !errorCodeSlugRE.MatchString(code) || !isAllowedStreamErrorCode(code) {
		safeCode = "upstream_provider_error"
		safeType = "api_error"
		safeMsg = "Service temporarily unavailable. Please try again shortly."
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
	retryable = resolveSanitizedRetryable(safeCode, retryableOverride)
	return safeCode, safeType, safeMsg, retryable
}

// sanitizeChatSSEErrorLine sanitizes a pass-through SSE `data: {...}` error
// frame into canonical Malibu JSON while preserving allowed coordinator fields.
func sanitizeChatSSEErrorLine(data string, terminalCode string) []byte {
	_, sanitized := sanitizeUpstreamErrorResponse(http.StatusBadGateway, []byte(data), true, terminalCode == toolCallsDroppedCode)
	trimmed := bytes.TrimSpace(sanitized)
	var out bytes.Buffer
	out.WriteString("data: ")
	out.Write(trimmed)
	out.WriteString("\n\n")
	return out.Bytes()
}

// setRetryAfterFromSanitizedError applies gateway Retry-After headers derived
// from an already-sanitized canonical error payload.
func setRetryAfterFromSanitizedError(w http.ResponseWriter, status int, body []byte) {
	var env struct {
		Error *struct {
			Code      string `json:"code"`
			Retryable bool   `json:"retryable"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &env) == nil && env.Error != nil {
		setGatewayRetryAfter(w, status, env.Error.Code, env.Error.Retryable)
	}
}

// extractReasoningText extracts plain reasoning text from either a JSON string
// or a structured reasoning object/array so non-string upstream `reasoning`
// shapes do not break completion or stream translation.
func extractReasoningText(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var s string
	if json.Unmarshal(trimmed, &s) == nil {
		return s
	}
	var v any
	if json.Unmarshal(trimmed, &v) != nil {
		return ""
	}
	return extractReasoningTextFromAny(v)
}

// extractReasoningTextFromAny extracts plain reasoning text from a decoded JSON
// value (string, slice, or structured reasoning object).
func extractReasoningTextFromAny(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	var parts []string
	var collect func(any)
	collect = func(node any) {
		switch typed := node.(type) {
		case string:
			if typed != "" {
				parts = append(parts, typed)
			}
		case []any:
			for _, item := range typed {
				collect(item)
			}
		case map[string]any:
			for _, k := range []string{"text", "reasoning", "reasoning_text", "summary_text"} {
				if val, ok := typed[k].(string); ok && val != "" {
					parts = append(parts, val)
				}
			}
			for _, k := range []string{"content", "summary"} {
				if nested, ok := typed[k]; ok {
					collect(nested)
				}
			}
		}
	}
	collect(v)
	return strings.Join(parts, "")
}
