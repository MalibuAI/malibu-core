package conversions

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

const maxProviderRespBytes = 4096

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

// BuildMetaPayload builds a Meta Conversions API JSON body.
func BuildMetaPayload(in ConversionInput, testEventCode string) ([]byte, error) {
	userData := map[string]any{}
	if in.Attribution.EmailSHA256 != "" {
		userData["em"] = []string{in.Attribution.EmailSHA256}
	}
	if in.Attribution.FBP != "" {
		userData["fbp"] = in.Attribution.FBP
	}
	if in.Attribution.FBC != "" {
		userData["fbc"] = in.Attribution.FBC
	}
	if in.Attribution.UserAgent != "" {
		userData["client_user_agent"] = in.Attribution.UserAgent
	}
	contentID := strings.TrimSpace(in.ContentID)
	if contentID == "" {
		contentID = "unlimited"
	}
	currency := strings.ToUpper(strings.TrimSpace(in.Currency))
	if currency == "" {
		currency = "USD"
	}
	event := map[string]any{
		"event_name":    "Purchase",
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

// BuildRedditPayload builds a Reddit Conversions API JSON body.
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
	event := map[string]any{
		"event_at": in.EventTime.UTC().Format(time.RFC3339),
		"event_type": map[string]any{
			"tracking_type": "Purchase",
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

// BuildGooglePayload builds a Google Ads uploadClickConversions JSON body.
func BuildGooglePayload(customerID string, in ConversionInput) ([]byte, error) {
	currency := strings.ToUpper(strings.TrimSpace(in.Currency))
	if currency == "" {
		currency = "USD"
	}
	conv := map[string]any{
		"conversionAction":   googleConversionActionResource(customerID, in.ActionID),
		"conversionDateTime": in.EventTime.UTC().Format("2006-01-02 15:04:05+00:00"),
		"conversionValue":    centsToUSD(in.AmountCents),
		"currencyCode":       currency,
		"orderId":            in.EventID,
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

func isPermanentStatus(code int) bool {
	switch code {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return true
	default:
		return false
	}
}

func (d *Dispatcher) sendMeta(ctx context.Context, payload []byte) (permanent bool, err error) {
	if !d.cfg.MetaEnabled() {
		return true, fmt.Errorf("meta conversions disabled")
	}
	endpoint := fmt.Sprintf("%s/%s/events", d.cfg.metaBaseURL(), url.PathEscape(strings.TrimSpace(d.cfg.MetaPixelID)))
	return d.doJSONPost(ctx, endpoint, payload, map[string]string{
		"Authorization": "Bearer " + strings.TrimSpace(d.cfg.MetaAccessToken),
	}, false)
}

func (d *Dispatcher) sendReddit(ctx context.Context, payload []byte) (permanent bool, err error) {
	if !d.cfg.RedditEnabled() {
		return true, fmt.Errorf("reddit conversions disabled")
	}
	endpoint := fmt.Sprintf("%s/conversions/events/%s", d.cfg.redditBaseURL(), url.PathEscape(strings.TrimSpace(d.cfg.RedditPixelID)))
	return d.doJSONPost(ctx, endpoint, payload, map[string]string{
		"Authorization": "Bearer " + strings.TrimSpace(d.cfg.RedditAccessToken),
	}, false)
}

func (d *Dispatcher) sendGoogle(ctx context.Context, payload []byte) (permanent bool, err error) {
	if !d.cfg.GoogleEnabled() {
		return true, fmt.Errorf("google conversions disabled")
	}
	accessToken, perm, err := d.googleAccessToken(ctx)
	if err != nil {
		return perm, err
	}
	cid := normalizeCustomerID(d.cfg.GoogleCustomerID)
	endpoint := fmt.Sprintf("%s/customers/%s:uploadClickConversions", d.cfg.googleBaseURL(), url.PathEscape(cid))
	return d.doJSONPost(ctx, endpoint, payload, map[string]string{
		"Authorization":   "Bearer " + accessToken,
		"developer-token": strings.TrimSpace(d.cfg.GoogleDeveloperToken),
	}, true)
}

func (d *Dispatcher) doJSONPost(ctx context.Context, endpoint string, payload []byte, headers map[string]string, checkPartialFailure bool) (permanent bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return true, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := d.httpClient.Do(req)
	if err != nil {
		return false, fmt.Errorf("http post failed: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxProviderRespBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := strings.TrimSpace(string(body))
		if msg == "" {
			msg = resp.Status
		}
		return isPermanentStatus(resp.StatusCode), fmt.Errorf("provider status %d: %s", resp.StatusCode, msg)
	}
	if checkPartialFailure && len(body) > 0 {
		var parsed struct {
			PartialFailureError *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"partialFailureError"`
		}
		if json.Unmarshal(body, &parsed) == nil && parsed.PartialFailureError != nil {
			msg := strings.TrimSpace(parsed.PartialFailureError.Message)
			if msg == "" {
				msg = fmt.Sprintf("code %d", parsed.PartialFailureError.Code)
			}
			return true, fmt.Errorf("google partialFailureError: %s", msg)
		}
	}
	return false, nil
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
	d.mu.Unlock()

	form := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {strings.TrimSpace(d.cfg.GoogleRefreshToken)},
		"client_id":     {strings.TrimSpace(d.cfg.GoogleClientID)},
		"client_secret": {strings.TrimSpace(d.cfg.GoogleClientSecret)},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.googleTokenURL(), strings.NewReader(form.Encode()))
	if err != nil {
		return "", true, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := d.httpClient.Do(req)
	if err != nil {
		return "", false, fmt.Errorf("google oauth refresh failed: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxProviderRespBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", isPermanentStatus(resp.StatusCode), fmt.Errorf("google oauth status %d", resp.StatusCode)
	}
	var parsed struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil || strings.TrimSpace(parsed.AccessToken) == "" {
		return "", false, fmt.Errorf("google oauth response missing access_token")
	}
	ttl := time.Duration(parsed.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 55 * time.Minute
	}
	d.mu.Lock()
	d.cachedGoogleToken = parsed.AccessToken
	d.cachedGoogleExpiry = now.Add(ttl)
	d.mu.Unlock()
	return parsed.AccessToken, false, nil
}
