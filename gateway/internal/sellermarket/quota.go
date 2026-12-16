package sellermarket

import (
	"encoding/json"
	"net/http"
	"strings"
)

// UpstreamQuotaExhausted reports whether an upstream error means the seller's
// provider account is out of credit or over its quota, rather than briefly
// rate-limited: HTTP 402, or a 429 whose OpenAI-style error names
// insufficient_quota in its code or type. A plain 429 is a rate limit.
func UpstreamQuotaExhausted(status int, body []byte) bool {
	switch status {
	case http.StatusPaymentRequired:
		return true
	case http.StatusTooManyRequests:
	default:
		return false
	}
	var parsed struct {
		Error struct {
			Code json.RawMessage `json:"code"`
			Type string          `json:"type"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &parsed) != nil {
		return false
	}
	var code string
	_ = json.Unmarshal(parsed.Error.Code, &code) // a numeric code is not ours
	return strings.EqualFold(strings.TrimSpace(code), "insufficient_quota") ||
		strings.EqualFold(strings.TrimSpace(parsed.Error.Type), "insufficient_quota")
}

// PassiveFailureStatus is the status passive health records for an upstream
// error: a quota-exhausted 429 counts as 402, so it gets the quota code and
// the long backoff instead of the short rate-limit one.
func PassiveFailureStatus(status int, body []byte) int {
	if status == http.StatusTooManyRequests && UpstreamQuotaExhausted(status, body) {
		return http.StatusPaymentRequired
	}
	return status
}
