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
// provider conversion payloads for Meta CAPI, Reddit CAPI, and Google Data Manager API.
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

func normalizeGoogleActionID(raw string) string {
	a := strings.TrimSpace(raw)
	if idx := strings.LastIndex(a, "/conversionActions/"); idx >= 0 {
		a = strings.TrimSpace(a[idx+len("/conversionActions/"):])
	}
	if a == "" || len(a) > 32 {
		return ""
	}
	for i := 0; i < len(a); i++ {
		if a[i] < '0' || a[i] > '9' {
			return ""
		}
	}
	return a
}

func isLowerHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < 64; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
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

// BuildGooglePayload builds a Google Data Manager API v1 events:ingest JSON
// body with explicit DMA consent signals (only consented conversions are ever
// enqueued). validateOnly is intentionally applied at dispatch time so toggling
// it immediately affects queued rows.
func BuildGooglePayload(customerID, loginCustomerID string, in ConversionInput) ([]byte, error) {
	cid := normalizeCustomerID(customerID)
	if cid == "" {
		return nil, fmt.Errorf("google_missing_customer_id")
	}
	actionID := normalizeGoogleActionID(in.ActionID)
	if actionID == "" {
		return nil, fmt.Errorf("google_missing_action_id")
	}
	eventID := strings.TrimSpace(in.EventID)
	if eventID == "" {
		return nil, fmt.Errorf("google_missing_event_id")
	}
	if in.EventTime.IsZero() {
		return nil, fmt.Errorf("google_missing_event_time")
	}
	if in.AmountCents <= 0 {
		return nil, fmt.Errorf("google_invalid_amount")
	}
	gclid := strings.TrimSpace(in.Attribution.GCLID)
	wbraid := strings.TrimSpace(in.Attribution.WBRAID)
	gbraid := strings.TrimSpace(in.Attribution.GBRAID)
	adIDs := map[string]string{}
	if gclid != "" {
		adIDs["gclid"] = gclid
	} else if wbraid != "" {
		adIDs["wbraid"] = wbraid
	} else if gbraid != "" {
		adIDs["gbraid"] = gbraid
	} else {
		return nil, fmt.Errorf("google_missing_click_id")
	}
	currency := strings.ToUpper(strings.TrimSpace(in.Currency))
	if currency == "" {
		currency = "USD"
	}
	consentVal := "CONSENT_DENIED"
	if in.Attribution.MarketingConsent {
		consentVal = "CONSENT_GRANTED"
	}
	consent := map[string]string{
		"adUserData":        consentVal,
		"adPersonalization": consentVal,
	}
	dest := map[string]any{
		"operatingAccount": map[string]string{
			"accountType": "GOOGLE_ADS",
			"accountId":   cid,
		},
		"productDestinationId": actionID,
	}
	if loginCID := normalizeCustomerID(loginCustomerID); loginCID != "" {
		dest["loginAccount"] = map[string]string{
			"accountType": "GOOGLE_ADS",
			"accountId":   loginCID,
		}
	}
	event := map[string]any{
		"eventTimestamp":  in.EventTime.UTC().Format(time.RFC3339),
		"eventSource":     "WEB",
		"transactionId":   eventID,
		"conversionValue": centsToUSD(in.AmountCents),
		"currency":        currency,
		"adIdentifiers":   adIDs,
		"consent":         consent,
	}
	body := map[string]any{
		"destinations": []any{dest},
		"events":       []any{event},
		"consent":      consent,
	}
	emailHash := strings.ToLower(strings.TrimSpace(in.Attribution.EmailSHA256))
	if in.Attribution.MarketingConsent && isLowerHex64(emailHash) {
		event["userData"] = map[string]any{
			"userIdentifiers": []any{
				map[string]string{"emailAddress": emailHash},
			},
		}
		body["encoding"] = "HEX"
	}
	return json.Marshal(body)
}

// Only definitive client-payload errors (400, 404) are permanent on attempt 1.
// 401/403 may stem from temporary credential rotation and are retried up to
// maxAttempts so operator fixes recover queued rows automatically.
func isPermanentStatus(code int) bool {
	return code == http.StatusBadRequest || code == http.StatusNotFound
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

func prepareGooglePayload(payload []byte, validateOnly bool) ([]byte, bool, error) {
	var m map[string]any
	if err := json.Unmarshal(payload, &m); err != nil || m == nil {
		return nil, true, fmt.Errorf("google_invalid_payload_json")
	}
	// Never send legacy Google Ads v18 payloads to Data Manager API v1 during a
	// rolling deploy; failing retryably avoids permanently dead-lettering them.
	if _, hasLegacy := m["conversions"]; hasLegacy {
		if _, hasDests := m["destinations"]; !hasDests {
			return nil, false, fmt.Errorf("google_legacy_payload_format")
		}
	}
	if validateOnly {
		m["validateOnly"] = true
		out, err := json.Marshal(m)
		if err != nil {
			return nil, true, fmt.Errorf("google_invalid_payload_json")
		}
		return out, false, nil
	}
	return payload, false, nil
}

func (d *Dispatcher) sendGoogle(ctx context.Context, payload []byte) (statusCode int, permanent bool, err error) {
	if !d.cfg.GoogleEnabled() {
		return 0, false, fmt.Errorf("google_disabled")
	}
	sendBody, perm, err := prepareGooglePayload(payload, d.cfg.GoogleValidateOnly)
	if err != nil {
		return 0, perm, err
	}
	usingOAuth := strings.TrimSpace(d.cfg.GoogleAccessToken) == ""
	endpoint := fmt.Sprintf("%s/events:ingest", d.cfg.googleBaseURL())

	for attempt := 0; attempt < 2; attempt++ {
		accessToken, perm, err := d.googleAccessToken(ctx)
		if err != nil {
			return 0, perm, err
		}
		headers := map[string]string{
			"Authorization": "Bearer " + accessToken,
		}
		if qp := strings.TrimSpace(d.cfg.GoogleQuotaProject); qp != "" {
			headers["x-goog-user-project"] = qp
		}
		code, perm, err := d.doJSONPost(ctx, endpoint, sendBody, headers, true)
		if code == http.StatusUnauthorized && usingOAuth && attempt == 0 {
			d.invalidateGoogleToken(accessToken)
			continue
		}
		return code, perm, err
	}
	return http.StatusUnauthorized, false, fmt.Errorf("google_oauth_unauthorized")
}

func (d *Dispatcher) doJSONPost(ctx context.Context, endpoint string, payload []byte, headers map[string]string, checkGoogleBody bool) (statusCode int, permanent bool, err error) {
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
	if checkGoogleBody {
		if len(body) > maxProviderRespBytes {
			return resp.StatusCode, false, fmt.Errorf("google_response_truncated")
		}
		if len(bytes.TrimSpace(body)) > 0 {
			var parsed struct {
				RequestID     string `json:"requestId"`
				FieldWarnings []struct {
					Reason string `json:"reason"`
				} `json:"fieldWarnings"`
				Error *struct {
					Code int `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(body, &parsed); err != nil {
				return resp.StatusCode, false, fmt.Errorf("google_response_unparseable")
			}
			if parsed.Error != nil {
				code := parsed.Error.Code
				perm := code == 3 || code == 5 || code == http.StatusBadRequest || code == http.StatusNotFound
				return resp.StatusCode, perm, fmt.Errorf("google_api_error_code_%d", code)
			}
			if len(parsed.FieldWarnings) > 0 {
				const maxLoggedReasons = 16
				const maxLoggedLen = 128
				trunc := func(s string) string {
					s = strings.TrimSpace(s)
					if len(s) > maxLoggedLen {
						return s[:maxLoggedLen]
					}
					return s
				}
				reasons := make([]string, 0, min(len(parsed.FieldWarnings), maxLoggedReasons))
				for _, fw := range parsed.FieldWarnings {
					if r := trunc(fw.Reason); r != "" {
						reasons = append(reasons, r)
						if len(reasons) >= maxLoggedReasons {
							break
						}
					}
				}
				d.logger.Warn().
					Str("request_id", trunc(parsed.RequestID)).
					Int("warning_count", len(parsed.FieldWarnings)).
					Strs("warning_reasons", reasons).
					Msg("ad conversions: google data manager returned field warnings")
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
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", false, d.recordGoogleOAuthFailure("google_oauth_missing_token")
	}
	tok := strings.TrimSpace(parsed.AccessToken)
	if tok == "" {
		return "", false, d.recordGoogleOAuthFailure("google_oauth_missing_token")
	}
	ttl := time.Duration(parsed.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 55 * time.Minute
	}
	finishedAt := d.now().UTC()
	d.mu.Lock()
	d.cachedGoogleToken = tok
	d.cachedGoogleExpiry = finishedAt.Add(ttl)
	d.cachedGoogleErr = ""
	d.cachedGoogleErrUntil = time.Time{}
	d.mu.Unlock()
	return tok, false, nil
}
