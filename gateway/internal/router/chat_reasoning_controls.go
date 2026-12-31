package router

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const chatReasoningHighBudgetThreshold int64 = 16384

type chatReasoningControl struct {
	effort  string
	source  string
	present bool
}

func isRawJSONEmptyOrNull(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

func parseStrictNonNegativeInt64Field(raw json.RawMessage, fieldName string) (int64, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return 0, &routedClientRequestError{
			code:    "invalid_request",
			message: fmt.Sprintf("%s must be a non-negative integer", fieldName),
		}
	}
	s := string(trimmed)
	if strings.HasPrefix(s, "-") || strings.ContainsAny(s, ".eE") {
		return 0, &routedClientRequestError{
			code:    "invalid_request",
			message: fmt.Sprintf("%s must be a non-negative integer", fieldName),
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

// extractChatReasoningEffortControls parses and cross-checks top-level
// reasoning_effort, thinking, and reasoning controls on routed
// /v1/chat/completions requests. It enforces billing-safe clamping to "none" and
// rejects malformed inputs or conflicting controls with 400 invalid_request.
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
		if resolved.effort != next.effort {
			return &routedClientRequestError{
				code:    "invalid_request",
				message: fmt.Sprintf("%s %q conflicts with %s %q", resolved.source, resolved.effort, next.source, next.effort),
			}
		}
		return nil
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
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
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
		if enabled {
			effort = "medium"
		}
		return chatReasoningControl{effort: effort, source: "thinking", present: true}, nil
	case '{':
		if anthropicRawHasDuplicateKeys(trimmed) {
			return chatReasoningControl{}, &routedClientRequestError{
				code:    "invalid_request",
				message: "thinking contains duplicate keys",
			}
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
			return chatReasoningControl{}, &routedClientRequestError{
				code:    "invalid_request",
				message: "thinking must be a boolean or object",
			}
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
			default:
				return chatReasoningControl{}, &routedClientRequestError{
					code:    "invalid_request",
					message: fmt.Sprintf("thinking.%s is not supported", k),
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
			return chatReasoningControl{effort: "medium", source: "thinking", present: true}, nil
		case "adaptive":
			return chatReasoningControl{effort: "medium", source: "thinking", present: true}, nil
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
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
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
		if enabled {
			effort = "medium"
		}
		return chatReasoningControl{effort: effort, source: "reasoning", present: true}, nil
	case '{':
		if anthropicRawHasDuplicateKeys(trimmed) {
			return chatReasoningControl{}, &routedClientRequestError{
				code:    "invalid_request",
				message: "reasoning contains duplicate keys",
			}
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
			return chatReasoningControl{}, &routedClientRequestError{
				code:    "invalid_request",
				message: "reasoning must be a boolean or object",
			}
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
			default:
				return chatReasoningControl{}, &routedClientRequestError{
					code:    "invalid_request",
					message: fmt.Sprintf("reasoning.%s is not supported", k),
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
			return chatReasoningControl{effort: "medium", source: "reasoning", present: true}, nil
		}
		return chatReasoningControl{}, nil
	default:
		return chatReasoningControl{}, &routedClientRequestError{
			code:    "invalid_request",
			message: "reasoning must be a boolean or object",
		}
	}
}
