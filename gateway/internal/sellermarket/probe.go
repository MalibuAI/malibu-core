package sellermarket

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const (
	DefaultProbeTimeout = 10 * time.Second
	maxProbeRespBytes   = 64 << 10
)

// ProbeResult captures the outcome of a 1-request live probe for a single model.
// Probe calls are never billed to buyers or credited to sellers.
type ProbeResult struct {
	ModelID         string `json:"model_id"`
	UpstreamModelID string `json:"upstream_model_id"`
	ReportedModel   string `json:"reported_model,omitempty"`
	OK              bool   `json:"ok"`
	StatusCode      int    `json:"status_code,omitempty"`
	LatencyMS       int64  `json:"latency_ms"`
	ErrorCode       string `json:"error_code,omitempty"`
	ErrorMessage    string `json:"error_message,omitempty"`
}

// Prober executes 1-request live completion probes against allowlisted providers.
type Prober struct {
	client            *http.Client
	allowTestOverride bool
}

// NewProber creates a Prober using the isolated seller HTTP client.
func NewProber(client *http.Client) (*Prober, error) {
	if client == nil {
		var err error
		client, err = NewIsolatedSellerHTTPClient(TransportOptions{Timeout: DefaultProbeTimeout})
		if err != nil {
			return nil, err
		}
	}
	return &Prober{client: client}, nil
}

// ValidateKeyFormat performs lightweight non-secret format checks before probing.
func ValidateKeyFormat(apiKey string) error {
	k := strings.TrimSpace(apiKey)
	if len(k) < 8 || len(k) > 512 {
		return errors.New("api_key length must be between 8 and 512 characters")
	}
	if strings.ContainsAny(k, " \t\r\n") {
		return errors.New("api_key must not contain whitespace")
	}
	return nil
}

// ProbeModel sends 1 minimal completion request (max_tokens=1, <=10s) to verify
// the seller's key works and the upstream responds with a matching model ID.
func (p *Prober) ProbeModel(ctx context.Context, spec ProviderSpec, baseURL string, model ProviderModel, apiKey string) ProbeResult {
	res := ProbeResult{
		ModelID:         model.ModelID,
		UpstreamModelID: model.UpstreamModelID,
	}
	if err := ValidateKeyFormat(apiKey); err != nil {
		res.ErrorCode = "invalid_key_format"
		res.ErrorMessage = err.Error()
		return res
	}
	canonical, ok := LookupProvider(spec.ID)
	if !ok || !canonical.LiveRoutingSupported {
		if !ok {
			res.ErrorCode = "vendor_not_supported"
			res.ErrorMessage = "That provider isn't on the allowlist."
		} else {
			res.ErrorCode = "provider_protocol_unsupported"
			res.ErrorMessage = "This provider protocol is not supported for live routing yet."
		}
		return res
	}
	if !p.allowTestOverride {
		if err := ValidateAllowlistedURL(spec, baseURL); err != nil {
			res.ErrorCode = "vendor_not_supported"
			res.ErrorMessage = "That provider isn't on the allowlist."
			return res
		}
	}

	probeCtx, cancel := context.WithTimeout(ctx, DefaultProbeTimeout)
	defer cancel()

	endpoint, bodyBytes, headers, err := buildProbeRequest(canonical.RouteKind, baseURL, model.UpstreamModelID, apiKey)
	if err != nil {
		res.ErrorCode = "provider_probe_failed"
		res.ErrorMessage = "Failed to build upstream probe request."
		return res
	}

	req, err := http.NewRequestWithContext(probeCtx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		res.ErrorCode = "provider_probe_failed"
		res.ErrorMessage = "Failed to create upstream probe request."
		return res
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	start := time.Now()
	resp, err := p.client.Do(req)
	res.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		if errors.Is(err, http.ErrUseLastResponse) {
			res.ErrorCode = "provider_probe_failed"
			res.ErrorMessage = "Upstream attempted a redirect, which is blocked."
			return res
		}
		if errors.Is(err, ErrSSRFBlocked) {
			res.ErrorCode = "vendor_not_supported"
			res.ErrorMessage = "Upstream host is blocked by security policy."
			return res
		}
		res.ErrorCode = "provider_probe_failed"
		res.ErrorMessage = RedactKey("Upstream probe request failed or timed out.", apiKey)
		return res
	}
	defer resp.Body.Close()
	res.StatusCode = resp.StatusCode

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		res.ErrorCode = "provider_probe_failed"
		res.ErrorMessage = "Upstream attempted a redirect, which is blocked."
		return res
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		res.ErrorCode = "invalid_key"
		res.ErrorMessage = "The provider rejected this key."
		return res
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusPaymentRequired {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, maxProbeRespBytes))
		if UpstreamQuotaExhausted(resp.StatusCode, errBody) {
			res.ErrorCode = "provider_quota_exhausted"
			res.ErrorMessage = "Your provider account is out of credit or over its quota. Add credit or raise the limit with your provider, then try again."
			return res
		}
		res.ErrorCode = "rate_limited"
		res.ErrorMessage = "Your provider is rate-limiting this key. Try again in a minute."
		return res
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		res.ErrorCode = "provider_probe_failed"
		res.ErrorMessage = fmt.Sprintf("Upstream returned HTTP %d.", resp.StatusCode)
		return res
	}

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxProbeRespBytes))
	if err != nil {
		res.ErrorCode = "provider_probe_failed"
		res.ErrorMessage = "Failed to read upstream probe response."
		return res
	}

	var parsed struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		res.ErrorCode = "provider_probe_failed"
		res.ErrorMessage = "Upstream returned non-JSON response."
		return res
	}
	res.ReportedModel = strings.TrimSpace(parsed.Model)
	if !probeModelMatches(model, res.ReportedModel) {
		res.ErrorCode = "model_mismatch"
		res.ErrorMessage = fmt.Sprintf("Upstream reported model %q, expected %q.", res.ReportedModel, model.UpstreamModelID)
		return res
	}

	res.OK = true
	return res
}

func buildProbeRequest(routeKind, baseURL, upstreamModel, apiKey string) (string, []byte, map[string]string, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if routeKind == RouteKindAnthropic {
		payload := map[string]any{
			"model":      upstreamModel,
			"max_tokens": 1,
			"messages":   []map[string]string{{"role": "user", "content": "ok"}},
		}
		b, err := json.Marshal(payload)
		return base + "/messages", b, map[string]string{
			"Content-Type":      "application/json",
			"x-api-key":         strings.TrimSpace(apiKey),
			"anthropic-version": "2023-06-01",
		}, err
	}
	payload := map[string]any{
		"model":      upstreamModel,
		"max_tokens": 1,
		"messages":   []map[string]string{{"role": "user", "content": "ok"}},
	}
	b, err := json.Marshal(payload)
	return base + "/chat/completions", b, map[string]string{
		"Content-Type":  "application/json",
		"Authorization": "Bearer " + strings.TrimSpace(apiKey),
	}, err
}

var probeSnapshotSuffixRe = regexp.MustCompile(`^(\d{8}|\d{4}-\d{2}-\d{2}|v\d+(:\d+)?|latest)$`)

func probeModelMatches(expected ProviderModel, reported string) bool {
	rep := normalizeModelMatchToken(reported)
	if rep == "" {
		return false
	}
	candidates := []string{normalizeModelMatchToken(expected.UpstreamModelID), normalizeModelMatchToken(expected.ModelID)}
	if idx := strings.LastIndex(expected.ModelID, "/"); idx >= 0 {
		candidates = append(candidates, normalizeModelMatchToken(expected.ModelID[idx+1:]))
	}
	for _, base := range candidates {
		if base == "" {
			continue
		}
		if rep == base {
			return true
		}
		// Accept only strict dated/versioned snapshot suffixes, rejecting weaker-variant
		// suffixes like -mini, -nano, -lite, or -flash.
		if strings.HasPrefix(rep, base+"-") {
			suffix := strings.TrimPrefix(rep, base+"-")
			if probeSnapshotSuffixRe.MatchString(suffix) {
				return true
			}
		}
	}
	return false
}

func normalizeModelMatchToken(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.ReplaceAll(s, ".", "-")
	return s
}
