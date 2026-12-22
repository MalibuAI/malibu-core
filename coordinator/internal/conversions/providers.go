package conversions

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/webhook"
)

const (
	maxProviderRespBytes       = 256 << 10
	drainProviderBytes         = 64 << 10
	googleOAuthFailureCooldown = 15 * time.Second
)

// ConversionInput holds the non-PII (hashed email only) fields needed to build
// provider conversion payloads for Meta CAPI, Reddit CAPI, and Google Ads.
type ConversionInput struct {
	EventName   string
	EventID     string
	EventTime   time.Time
	AmountCents int64
	Currency    string
	ContentID   string
	ActionID    string
	ClientIP    string
	Attribution billing.AdCheckoutAttribution
}

func centsToUSD(cents int64) float64 {
	return math.Round(float64(cents)) / 100
}

func normalizeCustomerID(raw string) string {
	return strings.ReplaceAll(strings.TrimSpace(raw), "-", "")
}

func googleConversionActionResource(customerID, actionID string) string {
	a := strings.TrimSpace(actionID)
	if strings.HasPrefix(a, "customers/") {
		return a
	}
	return fmt.Sprintf("customers/%s/conversionActions/%s", normalizeCustomerID(customerID), a)
}

// BuildMetaPayload builds a Meta Conversions API JSON body. Maps trial starts
// to StartTrial and paid renewals/subscriptions to Purchase so ad platforms
// never conflate $1 trial starts with $29 paid conversions.
func BuildMetaPayload(in ConversionInput, testEventCode string) ([]byte, error) {
	userData := map[string]any{}
	if in.Attribution.EmailSHA256 != "" {
		userData["em"] = []string{in.Attribution.EmailSHA256}
	}
	if in.Attribution.FBP != "" {
		userData["fbp"] = in.Attribution.FBP
	}
	fbc := in.Attribution.FBC
	if fbc == "" && in.Attribution.FBCLID != "" {
		tsMs := in.Attribution.ClickedAtMs
		if tsMs <= 0 {
			tsMs = in.EventTime.UTC().UnixMilli()
		}
		fbc = fmt.Sprintf("fb.1.%d.%s", tsMs, in.Attribution.FBCLID)
	}
	if fbc != "" {
		userData["fbc"] = fbc
	}
	if in.Attribution.UserAgent != "" {
		userData["client_user_agent"] = in.Attribution.UserAgent
	}
	if in.Attribution.MarketingConsent {
		if addr, err := netip.ParseAddr(strings.TrimSpace(in.ClientIP)); err == nil && addr.Zone() == "" {
			addr = addr.Unmap()
			if webhook.PublicAddr(addr) {
				userData["client_ip_address"] = addr.String()
			}
		}
	}
	contentID := strings.TrimSpace(in.ContentID)
	if contentID == "" {
		contentID = "unlimited"
	}
	currency := strings.ToUpper(strings.TrimSpace(in.Currency))
	if currency == "" {
		currency = "USD"
	}
	metaEventName := "Purchase"
	if in.EventName == EventTrialStarted {
		metaEventName = "StartTrial"
	}
	event := map[string]any{
		"event_name":    metaEventName,
		"event_time":    in.EventTime.UTC().Unix(),
		"event_id":      in.EventID,
		"action_source": "website",
		"user_data":     userData,
		"custom_data": map[string]any{
			"currency":     currency,
			"value":        centsToUSD(in.AmountCents),
			"content_ids":  []string{contentID},
			"content_type": "product",
		},
	}
	body := map[string]any{"data": []any{event}}
	if tc := strings.TrimSpace(testEventCode); tc != "" {
		body["test_event_code"] = tc
	}
	return json.Marshal(body)
}

// BuildRedditPayload builds a Reddit Conversions API JSON body. Maps trial
// starts to SignUp and paid renewals/subscriptions to Purchase.
func BuildRedditPayload(in ConversionInput, testMode bool) ([]byte, error) {
	user := map[string]any{}
	if in.Attribution.EmailSHA256 != "" {
		user["email"] = in.Attribution.EmailSHA256
	}
	if in.Attribution.RdtCID != "" {
		user["click_id"] = in.Attribution.RdtCID
	}
	if in.Attribution.UserAgent != "" {
		user["user_agent"] = in.Attribution.UserAgent
	}
	currency := strings.ToUpper(strings.TrimSpace(in.Currency))
	if currency == "" {
		currency = "USD"
	}
	trackingType := "Purchase"
	if in.EventName == EventTrialStarted {
		trackingType = "SignUp"
	}
	event := map[string]any{
		"event_at": in.EventTime.UTC().Format(time.RFC3339),
		"event_type": map[string]any{
			"tracking_type": trackingType,
		},
		"event_metadata": map[string]any{
			"conversion_id": in.EventID,
			"currency":      currency,
			"value_decimal": centsToUSD(in.AmountCents),
		},
		"user": user,
	}
	body := map[string]any{
		"test_mode": testMode,
		"events":    []any{event},
	}
	return json.Marshal(body)
}

// BuildGooglePayload builds a Google Ads uploadClickConversions JSON body with
// explicit DMA consent signals (only consented conversions are ever enqueued).
func BuildGooglePayload(customerID string, in ConversionInput) ([]byte, error) {
	currency := strings.ToUpper(strings.TrimSpace(in.Currency))
	if currency == "" {
		currency = "USD"
	}
	consentVal := "DENIED"
	if in.Attribution.MarketingConsent {
		consentVal = "GRANTED"
	}
	conv := map[string]any{
		"conversionAction":   googleConversionActionResource(customerID, in.ActionID),
		"conversionDateTime": in.EventTime.UTC().Format("2006-01-02 15:04:05+00:00"),
		"conversionValue":    centsToUSD(in.AmountCents),
		"currencyCode":       currency,
		"orderId":            in.EventID,
		"consent": map[string]string{
			"adUserData":        consentVal,
			"adPersonalization": consentVal,
		},
	}
	if in.Attribution.GCLID != "" {
		conv["gclid"] = in.Attribution.GCLID
	} else if in.Attribution.WBRAID != "" {
		conv["wbraid"] = in.Attribution.WBRAID
	} else if in.Attribution.GBRAID != "" {
		conv["gbraid"] = in.Attribution.GBRAID
	}
	body := map[string]any{
		"conversions":    []any{conv},
		"partialFailure": true,
	}
	return json.Marshal(body)
}

// Only definitive client-payload errors (400, 404) are permanent on attempt 1.
// 401/403 may stem from temporary credential rotation and are retried up to
// maxAttempts so operator fixes recover queued rows automatically.
func isPermanentStatus(code int) bool {
	return code == http.StatusBadRequest || code == http.StatusNotFound
}

func isRetryableGooglePartialFailure(code int, msg string, details json.RawMessage) bool {
	switch code {
	case 4, 8, 10, 13, 14: // DEADLINE_EXCEEDED, RESOURCE_EXHAUSTED, ABORTED, INTERNAL, UNAVAILABLE
		return true
	}
	upper := strings.ToUpper(msg)
	if strings.Contains(upper, "TOO_RECENT_CLICK") || strings.Contains(upper, "CLICK_NOT_FOUND") {
		return true
	}
	if len(details) > 0 {
		upperDetails := strings.ToUpper(string(details))
		if strings.Contains(upperDetails, "TOO_RECENT_CLICK") ||
			strings.Contains(upperDetails, "CLICK_NOT_FOUND") ||
			strings.Contains(upperDetails, "INTERNAL_ERROR") ||
			strings.Contains(upperDetails, "TRANSIENT_ERROR") ||
			strings.Contains(upperDetails, "RESOURCE_EXHAUSTED") ||
			strings.Contains(upperDetails, "UNAVAILABLE") ||
			strings.Contains(upperDetails, "DEADLINE_EXCEEDED") {
			return true
		}
	}
	return false
}

func (d *Dispatcher) sendMeta(ctx context.Context, payload []byte) (statusCode int, permanent bool, err error) {
	if !d.cfg.MetaEnabled() {
		return 0, false, fmt.Errorf("meta_disabled")
	}
	endpoint := fmt.Sprintf("%s/%s/events", d.cfg.metaBaseURL(), url.PathEscape(strings.TrimSpace(d.cfg.MetaPixelID)))
	return d.doJSONPost(ctx, endpoint, payload, map[string]string{
		"Authorization": "Bearer " + strings.TrimSpace(d.cfg.MetaAccessToken),
	}, false)
}

func (d *Dispatcher) sendReddit(ctx context.Context, payload []byte) (statusCode int, permanent bool, err error) {
	if !d.cfg.RedditEnabled() {
		return 0, false, fmt.Errorf("reddit_disabled")
	}
	endpoint := fmt.Sprintf("%s/conversions/events/%s", d.cfg.redditBaseURL(), url.PathEscape(strings.TrimSpace(d.cfg.RedditPixelID)))
	return d.doJSONPost(ctx, endpoint, payload, map[string]string{
		"Authorization": "Bearer " + strings.TrimSpace(d.cfg.RedditAccessToken),
	}, false)
}

func (d *Dispatcher) sendGoogle(ctx context.Context, payload []byte) (statusCode int, permanent bool, err error) {
	if !d.cfg.GoogleEnabled() {
		return 0, false, fmt.Errorf("google_disabled")
	}
	usingOAuth := strings.TrimSpace(d.cfg.GoogleAccessToken) == ""
	cid := normalizeCustomerID(d.cfg.GoogleCustomerID)
	endpoint := fmt.Sprintf("%s/customers/%s:uploadClickConversions", d.cfg.googleBaseURL(), url.PathEscape(cid))

	for attempt := 0; attempt < 2; attempt++ {
		accessToken, perm, err := d.googleAccessToken(ctx)
		if err != nil {
			return 0, perm, err
		}
		code, perm, err := d.doJSONPost(ctx, endpoint, payload, map[string]string{
			"Authorization":   "Bearer " + accessToken,
			"developer-token": strings.TrimSpace(d.cfg.GoogleDeveloperToken),
		}, true)
		if code == http.StatusUnauthorized && usingOAuth && attempt == 0 {
			d.invalidateGoogleToken(accessToken)
			continue
		}
		return code, perm, err
	}
	return http.StatusUnauthorized, false, fmt.Errorf("google_oauth_unauthorized")
}

func (d *Dispatcher) doJSONPost(ctx context.Context, endpoint string, payload []byte, headers map[string]string, checkPartialFailure bool) (statusCode int, permanent bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, true, fmt.Errorf("invalid_request")
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := d.httpClient.Do(req)
	if err != nil {
		// Never leak full request URLs via *url.Error into outbox last_error.
		if ctx.Err() != nil {
			return 0, false, ctx.Err()
		}
		return 0, false, fmt.Errorf("http_transport_error")
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, drainProviderBytes))
		_ = resp.Body.Close()
	}()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxProviderRespBytes+1))
	if readErr != nil {
		if ctx.Err() != nil {
			return resp.StatusCode, false, ctx.Err()
		}
		return resp.StatusCode, false, fmt.Errorf("http_read_error_%d", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Do not persist raw provider response bodies (may echo fields/hints).
		return resp.StatusCode, isPermanentStatus(resp.StatusCode), fmt.Errorf("provider_http_%d", resp.StatusCode)
	}
	if checkPartialFailure {
		if len(body) > maxProviderRespBytes {
			return resp.StatusCode, false, fmt.Errorf("google_response_truncated")
		}
		if len(bytes.TrimSpace(body)) > 0 {
			var parsed struct {
				PartialFailureError *struct {
					Code    int             `json:"code"`
					Message string          `json:"message"`
					Details json.RawMessage `json:"details"`
				} `json:"partialFailureError"`
			}
			if err := json.Unmarshal(body, &parsed); err != nil {
				return resp.StatusCode, false, fmt.Errorf("google_response_unparseable")
			}
			if parsed.PartialFailureError != nil {
				code := parsed.PartialFailureError.Code
				retryable := isRetryableGooglePartialFailure(code, parsed.PartialFailureError.Message, parsed.PartialFailureError.Details)
				return resp.StatusCode, !retryable, fmt.Errorf("google_partial_failure_code_%d", code)
			}
		}
	}
	return resp.StatusCode, false, nil
}

func (d *Dispatcher) invalidateGoogleToken(badToken string) {
	d.mu.Lock()
	if d.cachedGoogleToken == badToken {
		d.cachedGoogleToken = ""
		d.cachedGoogleExpiry = time.Time{}
	}
	d.mu.Unlock()
}

func (d *Dispatcher) recordGoogleOAuthFailure(errMsg string) error {
	now := d.now().UTC()
	d.mu.Lock()
	d.cachedGoogleErr = errMsg
	d.cachedGoogleErrUntil = now.Add(googleOAuthFailureCooldown)
	d.mu.Unlock()
	d.logger.Error().Str("reason", errMsg).Dur("cooldown", googleOAuthFailureCooldown).Msg("ad conversions: google oauth token refresh failed")
	return fmt.Errorf("%s", errMsg)
}

func (d *Dispatcher) googleAccessToken(ctx context.Context) (token string, permanent bool, err error) {
	if static := strings.TrimSpace(d.cfg.GoogleAccessToken); static != "" {
		return static, false, nil
	}
	now := d.now().UTC()
	d.mu.Lock()
	if d.cachedGoogleToken != "" && now.Before(d.cachedGoogleExpiry.Add(-60*time.Second)) {
		tok := d.cachedGoogleToken
		d.mu.Unlock()
		return tok, false, nil
	}
	if d.cachedGoogleErr != "" && now.Before(d.cachedGoogleErrUntil) {
		msg := d.cachedGoogleErr
		d.mu.Unlock()
		return "", false, fmt.Errorf("%s", msg)
	}
	d.mu.Unlock()

	d.tokenMu.Lock()
	defer d.tokenMu.Unlock()

	// Double-check after acquiring token refresh mutex.
	now = d.now().UTC()
	d.mu.Lock()
	if d.cachedGoogleToken != "" && now.Before(d.cachedGoogleExpiry.Add(-60*time.Second)) {
		tok := d.cachedGoogleToken
		d.mu.Unlock()
		return tok, false, nil
	}
	if d.cachedGoogleErr != "" && now.Before(d.cachedGoogleErrUntil) {
		msg := d.cachedGoogleErr
		d.mu.Unlock()
		return "", false, fmt.Errorf("%s", msg)
	}
	d.mu.Unlock()

	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {strings.TrimSpace(d.cfg.GoogleRefreshToken)},
		"client_id":     {strings.TrimSpace(d.cfg.GoogleClientID)},
		"client_secret": {strings.TrimSpace(d.cfg.GoogleClientSecret)},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.googleTokenURL(), strings.NewReader(form.Encode()))
	if err != nil {
		return "", false, d.recordGoogleOAuthFailure("google_oauth_invalid_request")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := d.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		return "", false, d.recordGoogleOAuthFailure("google_oauth_transport_error")
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, drainProviderBytes))
		_ = resp.Body.Close()
	}()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxProviderRespBytes))
	if readErr != nil {
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		return "", false, d.recordGoogleOAuthFailure("google_oauth_read_error")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		// Always retryable so temporary credential rotations never dead-letter
		// the entire Google outbox queue; negative cache avoids hammering /token.
		return "", false, d.recordGoogleOAuthFailure(fmt.Sprintf("google_oauth_http_%d", resp.StatusCode))
	}
	var parsed struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || strings.TrimSpace(parsed.AccessToken) == "" {
		return "", false, d.recordGoogleOAuthFailure("google_oauth_missing_token")
	}
	ttl := time.Duration(parsed.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 55 * time.Minute
	}
	finishedAt := d.now().UTC()
	d.mu.Lock()
	d.cachedGoogleToken = parsed.AccessToken
	d.cachedGoogleExpiry = finishedAt.Add(ttl)
	d.cachedGoogleErr = ""
	d.cachedGoogleErrUntil = time.Time{}
	d.mu.Unlock()
	return parsed.AccessToken, false, nil
}
