package router

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const chatReasoningHighBudgetThreshold int64 = 16384

type chatReasoningControl struct {
	effort    string
	source    string
	present   bool
	defaulted bool
}

func bodyHasTopLevelChatReasoningControlKeys(body []byte) bool {
	fields, err := validateRequestFieldNames(body, "thinking", "reasoning")
	if err != nil {
		return true
	}
	_, hasThinking := fields["thinking"]
	_, hasReasoning := fields["reasoning"]
	return hasThinking || hasReasoning
}

func isRawJSONEmptyOrNull(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || jsonRawIsNull(trimmed)
}

func parseStrictNonNegativeInt64Field(raw json.RawMessage, fieldName string) (int64, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return 0, &routedClientRequestError{
			code:    "invalid_request",
			message: fmt.Sprintf("%s must be a non-negative integer", fieldName),
		}
	}
	for _, b := range trimmed {
		if b < '0' || b > '9' {
			return 0, &routedClientRequestError{
				code:    "invalid_request",
				message: fmt.Sprintf("%s must be a non-negative integer", fieldName),
			}
		}
	}
	var n int64
	if err := json.Unmarshal(trimmed, &n); err != nil || n < 0 {
		return 0, &routedClientRequestError{
			code:    "invalid_request",
			message: fmt.Sprintf("%s must be a non-negative integer", fieldName),
		}
	}
	return n, nil
}

// parseStrictObjectFields decodes a single JSON object layer without recursing
// into field values, rejecting duplicate, Unicode-escaped duplicate, case-variant,
// and unknown keys.
func parseStrictObjectFields(raw json.RawMessage, fieldName string, allowed ...string) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	start, err := dec.Token()
	if err != nil || start != json.Delim('{') {
		return nil, &routedClientRequestError{
			code:    "invalid_request",
			message: fmt.Sprintf("%s must be a valid object", fieldName),
		}
	}
	allowedSet := make(map[string]struct{}, len(allowed))
	for _, k := range allowed {
		allowedSet[k] = struct{}{}
	}
	fields := make(map[string]json.RawMessage, len(allowed))
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, &routedClientRequestError{
				code:    "invalid_request",
				message: fmt.Sprintf("%s must be a valid object", fieldName),
			}
		}
		key, ok := tok.(string)
		if !ok {
			return nil, &routedClientRequestError{
				code:    "invalid_request",
				message: fmt.Sprintf("%s must be a valid object", fieldName),
			}
		}
		if _, ok := allowedSet[key]; !ok {
			return nil, &routedClientRequestError{
				code:    "invalid_request",
				message: fmt.Sprintf("%s.%s is not supported", fieldName, key),
			}
		}
		if _, exists := fields[key]; exists {
			return nil, &routedClientRequestError{
				code:    "invalid_request",
				message: fmt.Sprintf("%s contains duplicate keys", fieldName),
			}
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, &routedClientRequestError{
				code:    "invalid_request",
				message: fmt.Sprintf("%s must be a valid object", fieldName),
			}
		}
		fields[key] = val
	}
	if end, err := dec.Token(); err != nil || end != json.Delim('}') {
		return nil, &routedClientRequestError{
			code:    "invalid_request",
			message: fmt.Sprintf("%s must be a valid object", fieldName),
		}
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, &routedClientRequestError{
			code:    "invalid_request",
			message: fmt.Sprintf("%s must be a valid object", fieldName),
		}
	}
	return fields, nil
}

// extractChatReasoningEffortControls parses and cross-checks top-level
// reasoning_effort, thinking, and reasoning controls on routed
// /v1/chat/completions requests. It enforces billing-safe clamping to "none" and
// rejects malformed inputs or conflicting controls with 400 errors.
// Unspecified enable toggles (thinking: true, thinking.type="adaptive", bare
// thinking.type="enabled", reasoning: true, and bare reasoning.enabled=true)
// synthesize "medium" with defaulted=true so they yield to an explicit
// non-"none" effort while still conflicting with "none".
//
// Surface-level differences from /v1/messages (anthropicThinkingToReasoningEffort)
// and /v1/responses (responsesValidateReasoningEffort) are intentional: chat
// accepts boolean shorthands, allows thinking.budget_tokens=0 on "disabled",
// clamps enabled budget_tokens=0 to "none", rejects budget_tokens on "adaptive",
// and maps reasoning.effort="off" to "none" while sharing
// chatReasoningHighBudgetThreshold.
func extractChatReasoningEffortControls(rawMap map[string]json.RawMessage) (chatReasoningControl, error) {
	var resolved chatReasoningControl
	merge := func(next chatReasoningControl) error {
		if !next.present {
			return nil
		}
		if !resolved.present {
			resolved = next
			return nil
		}
		if resolved.effort == next.effort {
			if resolved.defaulted && !next.defaulted {
				resolved = next
			} else {
				resolved.defaulted = resolved.defaulted && next.defaulted
			}
			return nil
		}
		if resolved.defaulted && !next.defaulted && next.effort != "none" {
			resolved = next
			return nil
		}
		if !resolved.defaulted && next.defaulted && resolved.effort != "none" {
			return nil
		}
		return &routedClientRequestError{
			code:    "invalid_request",
			message: fmt.Sprintf("%s %q conflicts with %s %q", resolved.source, resolved.effort, next.source, next.effort),
		}
	}

	if rawEff, ok := rawMap["reasoning_effort"]; ok && !isRawJSONEmptyOrNull(rawEff) {
		var s string
		if err := json.Unmarshal(rawEff, &s); err != nil {
			return chatReasoningControl{}, &routedClientRequestError{
				code:    "invalid_request",
				message: "reasoning_effort must be a string",
			}
		}
		norm := strings.ToLower(strings.TrimSpace(s))
		if norm == "" {
			return chatReasoningControl{}, &routedClientRequestError{
				code:    "invalid_request",
				message: "reasoning_effort must be a non-empty string",
			}
		}
		if !config.ValidReasoningEffortValue(norm) {
			return chatReasoningControl{}, &routedClientRequestError{
				code:    "unsupported_parameter",
				message: fmt.Sprintf("reasoning_effort %q is not supported", strings.TrimSpace(s)),
			}
		}
		if err := merge(chatReasoningControl{effort: norm, source: "reasoning_effort", present: true}); err != nil {
			return chatReasoningControl{}, err
		}
	}

	if rawThinking, ok := rawMap["thinking"]; ok && !isRawJSONEmptyOrNull(rawThinking) {
		ctrl, err := parseChatThinkingControl(rawThinking)
		if err != nil {
			return chatReasoningControl{}, err
		}
		if err := merge(ctrl); err != nil {
			return chatReasoningControl{}, err
		}
	}

	if rawReasoning, ok := rawMap["reasoning"]; ok && !isRawJSONEmptyOrNull(rawReasoning) {
		ctrl, err := parseChatReasoningControl(rawReasoning)
		if err != nil {
			return chatReasoningControl{}, err
		}
		if err := merge(ctrl); err != nil {
			return chatReasoningControl{}, err
		}
	}

	return resolved, nil
}

func parseChatThinkingControl(raw json.RawMessage) (chatReasoningControl, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || jsonRawIsNull(trimmed) {
		return chatReasoningControl{}, nil
	}
	switch trimmed[0] {
	case 't', 'f':
		var enabled bool
		if err := json.Unmarshal(trimmed, &enabled); err != nil {
			return chatReasoningControl{}, &routedClientRequestError{
				code:    "invalid_request",
				message: "thinking must be a boolean or object",
			}
		}
		effort := "none"
		defaulted := false
		if enabled {
			effort = "medium"
			defaulted = true
		}
		return chatReasoningControl{effort: effort, source: "thinking", present: true, defaulted: defaulted}, nil
	case '{':
		obj, err := parseStrictObjectFields(trimmed, "thinking", "type", "budget_tokens", "display")
		if err != nil {
			return chatReasoningControl{}, err
		}
		var (
			thinkingType string
			hasBudget    bool
			budgetTokens int64
		)
		for k, v := range obj {
			switch k {
			case "type":
				if isRawJSONEmptyOrNull(v) {
					return chatReasoningControl{}, &routedClientRequestError{
						code:    "invalid_request",
						message: "thinking.type must be enabled, disabled or adaptive",
					}
				}
				if err := json.Unmarshal(v, &thinkingType); err != nil {
					return chatReasoningControl{}, &routedClientRequestError{
						code:    "invalid_request",
						message: "thinking.type must be a string",
					}
				}
			case "budget_tokens":
				if !isRawJSONEmptyOrNull(v) {
					n, err := parseStrictNonNegativeInt64Field(v, "thinking.budget_tokens")
					if err != nil {
						return chatReasoningControl{}, err
					}
					hasBudget = true
					budgetTokens = n
				}
			case "display":
				if !isRawJSONEmptyOrNull(v) {
					var s string
					if err := json.Unmarshal(v, &s); err != nil {
						return chatReasoningControl{}, &routedClientRequestError{
							code:    "invalid_request",
							message: "thinking.display must be a string",
						}
					}
				}
			}
		}
		switch thinkingType {
		case "disabled":
			if hasBudget && budgetTokens > 0 {
				return chatReasoningControl{}, &routedClientRequestError{
					code:    "invalid_request",
					message: "thinking.budget_tokens must be 0 or omitted when thinking is disabled",
				}
			}
			return chatReasoningControl{effort: "none", source: "thinking", present: true}, nil
		case "enabled":
			if hasBudget && budgetTokens == 0 {
				return chatReasoningControl{effort: "none", source: "thinking", present: true}, nil
			}
			if hasBudget && budgetTokens >= chatReasoningHighBudgetThreshold {
				return chatReasoningControl{effort: "high", source: "thinking", present: true}, nil
			}
			return chatReasoningControl{effort: "medium", source: "thinking", present: true, defaulted: !hasBudget}, nil
		case "adaptive":
			if hasBudget {
				return chatReasoningControl{}, &routedClientRequestError{
					code:    "invalid_request",
					message: "thinking.budget_tokens is not supported when thinking is adaptive",
				}
			}
			return chatReasoningControl{effort: "medium", source: "thinking", present: true, defaulted: true}, nil
		default:
			return chatReasoningControl{}, &routedClientRequestError{
				code:    "invalid_request",
				message: "thinking.type must be enabled, disabled or adaptive",
			}
		}
	default:
		return chatReasoningControl{}, &routedClientRequestError{
			code:    "invalid_request",
			message: "thinking must be a boolean or object",
		}
	}
}

func parseChatReasoningControl(raw json.RawMessage) (chatReasoningControl, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || jsonRawIsNull(trimmed) {
		return chatReasoningControl{}, nil
	}
	switch trimmed[0] {
	case 't', 'f':
		var enabled bool
		if err := json.Unmarshal(trimmed, &enabled); err != nil {
			return chatReasoningControl{}, &routedClientRequestError{
				code:    "invalid_request",
				message: "reasoning must be a boolean or object",
			}
		}
		effort := "none"
		defaulted := false
		if enabled {
			effort = "medium"
			defaulted = true
		}
		return chatReasoningControl{effort: effort, source: "reasoning", present: true, defaulted: defaulted}, nil
	case '{':
		obj, err := parseStrictObjectFields(trimmed, "reasoning", "enabled", "effort", "max_tokens", "exclude", "summary")
		if err != nil {
			return chatReasoningControl{}, err
		}
		var (
			hasEnabled   bool
			enabled      bool
			hasEffort    bool
			effort       string
			hasMaxTokens bool
			maxTokens    int64
		)
		for k, v := range obj {
			switch k {
			case "enabled":
				if !isRawJSONEmptyOrNull(v) {
					var b bool
					if err := json.Unmarshal(v, &b); err != nil {
						return chatReasoningControl{}, &routedClientRequestError{
							code:    "invalid_request",
							message: "reasoning.enabled must be a boolean",
						}
					}
					hasEnabled = true
					enabled = b
				}
			case "effort":
				if !isRawJSONEmptyOrNull(v) {
					var s string
					if err := json.Unmarshal(v, &s); err != nil {
						return chatReasoningControl{}, &routedClientRequestError{
							code:    "invalid_request",
							message: "reasoning.effort must be a string",
						}
					}
					norm := strings.ToLower(strings.TrimSpace(s))
					if norm == "" {
						return chatReasoningControl{}, &routedClientRequestError{
							code:    "invalid_request",
							message: "reasoning.effort must be a non-empty string",
						}
					}
					if norm == "off" {
						norm = "none"
					}
					if !config.ValidReasoningEffortValue(norm) {
						return chatReasoningControl{}, &routedClientRequestError{
							code:    "invalid_request",
							message: fmt.Sprintf("reasoning.effort %q is not supported", strings.TrimSpace(s)),
						}
					}
					hasEffort = true
					effort = norm
				}
			case "max_tokens":
				if !isRawJSONEmptyOrNull(v) {
					n, err := parseStrictNonNegativeInt64Field(v, "reasoning.max_tokens")
					if err != nil {
						return chatReasoningControl{}, err
					}
					hasMaxTokens = true
					maxTokens = n
				}
			case "exclude":
				if !isRawJSONEmptyOrNull(v) {
					var b bool
					if err := json.Unmarshal(v, &b); err != nil {
						return chatReasoningControl{}, &routedClientRequestError{
							code:    "invalid_request",
							message: "reasoning.exclude must be a boolean",
						}
					}
				}
			case "summary":
				if !isRawJSONEmptyOrNull(v) {
					var s string
					if err := json.Unmarshal(v, &s); err != nil {
						return chatReasoningControl{}, &routedClientRequestError{
							code:    "invalid_request",
							message: "reasoning.summary must be a string",
						}
					}
				}
			}
		}
		// Billing-safe precedence: any explicit off-signal always clamps to
		// "none" so stale presets like {"enabled": false, "effort": "high"}
		// never escalate billing.
		if (hasEnabled && !enabled) || (hasMaxTokens && maxTokens == 0) || (hasEffort && effort == "none") {
			return chatReasoningControl{effort: "none", source: "reasoning", present: true}, nil
		}
		if hasEffort {
			return chatReasoningControl{effort: effort, source: "reasoning", present: true}, nil
		}
		if (hasEnabled && enabled) || hasMaxTokens {
			if hasMaxTokens && maxTokens >= chatReasoningHighBudgetThreshold {
				return chatReasoningControl{effort: "high", source: "reasoning", present: true}, nil
			}
			return chatReasoningControl{effort: "medium", source: "reasoning", present: true, defaulted: !hasMaxTokens}, nil
		}
		return chatReasoningControl{}, nil
	default:
		return chatReasoningControl{}, &routedClientRequestError{
			code:    "invalid_request",
			message: "reasoning must be a boolean or object",
		}
	}
}
