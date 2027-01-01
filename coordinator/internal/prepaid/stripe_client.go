package prepaid

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

const stripeAPIMaxResponseBytes = 256 << 10

var (
	errStripeInvalidSignature = errors.New("stripe: invalid signature")
	errStripeSignatureExpired = errors.New("stripe: signature timestamp outside tolerance")
)

// VerifyStripeSignature validates a Stripe-Signature header (`t=<unix>,v1=<hex>,...`)
// against raw payload bytes and secret using constant-time HMAC-SHA256 with a
// bounded replay tolerance window.
func VerifyStripeSignature(payload []byte, sigHeader, secret string, now time.Time, tolerance time.Duration) error {
	secret = strings.TrimSpace(secret)
	sigHeader = strings.TrimSpace(sigHeader)
	if secret == "" || sigHeader == "" {
		return errStripeInvalidSignature
	}
	var ts int64
	var hasTS bool
	var sigs [][]byte
	for _, part := range strings.Split(sigHeader, ",") {
		part = strings.TrimSpace(part)
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		switch strings.TrimSpace(k) {
		case "t":
			parsed, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err != nil || parsed <= 0 {
				return errStripeInvalidSignature
			}
			ts = parsed
			hasTS = true
		case "v1":
			raw, err := hex.DecodeString(strings.TrimSpace(v))
			if err != nil || len(raw) != sha256.Size {
				continue
			}
			sigs = append(sigs, raw)
		}
	}
	if !hasTS || len(sigs) == 0 {
		return errStripeInvalidSignature
	}
	if tolerance > 0 {
		diff := now.UTC().Sub(time.Unix(ts, 0).UTC())
		if diff < 0 {
			diff = -diff
		}
		if diff > tolerance {
			return errStripeSignatureExpired
		}
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(strconv.FormatInt(ts, 10)))
	_, _ = mac.Write([]byte("."))
	_, _ = mac.Write(payload)
	expected := mac.Sum(nil)
	for _, cand := range sigs {
		if hmac.Equal(expected, cand) {
			return nil
		}
	}
	return errStripeInvalidSignature
}

type stripeAPIError struct {
	HTTPStatus  int
	Type        string `json:"type"`
	Code        string `json:"code"`
	DeclineCode string `json:"decline_code"`
	Message     string `json:"message"`
}

func (e *stripeAPIError) Error() string {
	if e == nil {
		return ""
	}
	if e.DeclineCode != "" {
		return fmt.Sprintf("stripe api %d: %s (%s)", e.HTTPStatus, e.Code, e.DeclineCode)
	}
	if e.Code != "" {
		return fmt.Sprintf("stripe api %d: %s", e.HTTPStatus, e.Code)
	}
	return fmt.Sprintf("stripe api %d", e.HTTPStatus)
}

func isHardStripeDecline(apiErr *stripeAPIError) bool {
	if apiErr == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(apiErr.Code)) {
	case "card_declined", "expired_card", "incorrect_cvc", "authentication_required",
		"payment_intent_authentication_failure", "payment_method_unactivated",
		"payment_method_invalid", "resource_missing":
		return true
	}
	switch strings.ToLower(strings.TrimSpace(apiErr.DeclineCode)) {
	case "insufficient_funds", "lost_card", "stolen_card", "expired_card",
		"do_not_honor", "fraudulent", "restricted_card", "generic_decline",
		"authentication_required", "card_not_supported", "invalid_account":
		return true
	}
	return false
}

type stripeAPIClient struct {
	baseURL   string
	secretKey string
	http      *http.Client
}

func newStripeAPIClient(baseURL, secretKey string) *stripeAPIClient {
	return &stripeAPIClient{
		baseURL:   strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		secretKey: strings.TrimSpace(secretKey),
		http:      &http.Client{Timeout: 15 * time.Second},
	}
}

func (c *stripeAPIClient) doForm(ctx context.Context, method, path string, form url.Values, idempotencyKey string, out any) (*stripeAPIError, error) {
	return c.doFormMax(ctx, method, path, form, idempotencyKey, out, stripeAPIMaxResponseBytes)
}

func (c *stripeAPIClient) doFormMax(ctx context.Context, method, path string, form url.Values, idempotencyKey string, out any, maxBytes int64) (*stripeAPIError, error) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.secretKey)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, errors.New("stripe api response too large")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var env struct {
			Error stripeAPIError `json:"error"`
		}
		_ = json.Unmarshal(raw, &env)
		apiErr := &env.Error
		apiErr.HTTPStatus = resp.StatusCode
		return apiErr, apiErr
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			return nil, fmt.Errorf("stripe api decode: %w", err)
		}
	}
	return nil, nil
}

func (c *stripeAPIClient) CreateCustomer(ctx context.Context, accountID string) (string, error) {
	form := url.Values{}
	form.Set("metadata[account_id]", accountID)
	var resp struct {
		ID string `json:"id"`
	}
	if _, err := c.doForm(ctx, http.MethodPost, "/v1/customers", form, "customer:"+accountID, &resp); err != nil {
		return "", err
	}
	if strings.TrimSpace(resp.ID) == "" {
		return "", errors.New("stripe create customer returned empty id")
	}
	return resp.ID, nil
}

// A balance top-up session and every PaymentIntent of a top-up carry this
// metadata, so that other card payments of the same customer can be told
// apart (SPEC-052-R008).
const (
	stripeProductMetadataKey = "product"
	stripeTopUpProduct       = "balance_topup"
)

type stripeCheckoutReq struct {
	AccountID         string
	CustomerID        string
	AmountCents       int64
	Credits           int64
	SavePaymentMethod bool
	PromoCode         string
	IdempotencyKey    string
	SuccessURL        string
	CancelURL         string
	ReservationID     string
	ExpiresAtUnix     int64
	// UnlimitedSeats > 0 makes it a payment for one 30-day Unlimited period.
	UnlimitedSeats int
	// Wallet is a key of unlimitedPeriodWallets, set with UnlimitedSeats.
	Wallet string
}

type stripeCheckoutResp struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

func (c *stripeAPIClient) CreateCheckoutSession(ctx context.Context, r stripeCheckoutReq) (stripeCheckoutResp, error) {
	form := url.Values{}
	form.Set("mode", "payment")
	form.Set("customer", r.CustomerID)
	form.Set("client_reference_id", r.AccountID)
	form.Set("success_url", r.SuccessURL)
	form.Set("cancel_url", r.CancelURL)
	form.Set("line_items[0][quantity]", "1")
	form.Set("line_items[0][price_data][currency]", "usd")
	form.Set("line_items[0][price_data][unit_amount]", strconv.FormatInt(r.AmountCents, 10))
	form.Set("line_items[0][price_data][product_data][name]", "Malibu Prepaid Balance Top-Up")
	form.Set("metadata[account_id]", r.AccountID)
	form.Set("metadata[credits]", strconv.FormatInt(r.Credits, 10))
	form.Set("metadata[source]", "checkout")
	form.Set("metadata["+stripeProductMetadataKey+"]", stripeTopUpProduct)
	form.Set("payment_intent_data[metadata][account_id]", r.AccountID)
	form.Set("payment_intent_data[metadata][credits]", strconv.FormatInt(r.Credits, 10))
	form.Set("payment_intent_data[metadata][source]", "checkout")
	form.Set("payment_intent_data[metadata]["+stripeProductMetadataKey+"]", stripeTopUpProduct)
	if r.ExpiresAtUnix > 0 {
		form.Set("expires_at", strconv.FormatInt(r.ExpiresAtUnix, 10))
	}
	if r.ReservationID != "" {
		form.Set("metadata[reservation_id]", r.ReservationID)
		form.Set("payment_intent_data[metadata][reservation_id]", r.ReservationID)
	}
	if promo := strings.TrimSpace(r.PromoCode); promo != "" {
		// PAYG promos grant Spend-to-Unlock bonus credits (never Stripe Checkout coupons).
		form.Set("metadata[promo_code]", promo)
		form.Set("payment_intent_data[metadata][promo_code]", promo)
	}
	if r.UnlimitedSeats > 0 {
		seats := strconv.Itoa(r.UnlimitedSeats)
		form.Set("line_items[0][price_data][product_data][name]", "Malibu Unlimited Plan, 30 days, seats: "+seats)
		form.Set("custom_text[submit][message]", "One payment for 30 days. It does not renew automatically.")
		for i, m := range unlimitedPeriodWallets[r.Wallet] {
			form.Set("allowed_payment_method_types["+strconv.Itoa(i)+"]", m)
		}
		if r.Wallet == "wechat_pay" {
			form.Set("payment_method_options[wechat_pay][client]", "web")
		} else {
			// Local pricing would open in CNY, where Alipay is missing.
			form.Set("adaptive_pricing[enabled]", "false")
		}
		for _, prefix := range []string{"metadata", "payment_intent_data[metadata]"} {
			form.Set(prefix+"["+stripePlanMetadataKey+"]", billing.UnlimitedTier)
			form.Set(prefix+"["+stripePlanSeatsMetadataKey+"]", seats)
		}
	}
	if r.SavePaymentMethod {
		form.Set("payment_intent_data[setup_future_usage]", "off_session")
		form.Set("metadata[save_payment_method]", "true")
		form.Set("payment_intent_data[metadata][save_payment_method]", "true")
	}
	var resp stripeCheckoutResp
	if _, err := c.doForm(ctx, http.MethodPost, "/v1/checkout/sessions", form, r.IdempotencyKey, &resp); err != nil {
		return stripeCheckoutResp{}, err
	}
	if resp.ID == "" || resp.URL == "" {
		return stripeCheckoutResp{}, errors.New("stripe checkout session missing id or url")
	}
	return resp, nil
}

// ExpireCheckoutSession ends an open checkout session: from then on it cannot
// be paid. Stripe refuses it for a session that is paid or already ended.
func (c *stripeAPIClient) ExpireCheckoutSession(ctx context.Context, id string) error {
	_, err := c.doForm(ctx, http.MethodPost, "/v1/checkout/sessions/"+url.PathEscape(id)+"/expire", url.Values{}, "", nil)
	return err
}

// CheckoutSessionStatus returns "open", "complete" or "expired".
func (c *stripeAPIClient) CheckoutSessionStatus(ctx context.Context, id string) (string, error) {
	var resp struct {
		Status string `json:"status"`
	}
	if _, err := c.doForm(ctx, http.MethodGet, "/v1/checkout/sessions/"+url.PathEscape(id), nil, "", &resp); err != nil {
		return "", err
	}
	if resp.Status == "" {
		return "", errors.New("stripe checkout session without a status")
	}
	return resp.Status, nil
}

// stripeListed is a checkout session, a PaymentIntent or a charge in a Stripe
// list.
type stripeListed struct {
	ID             string            `json:"id"`
	Status         string            `json:"status"`
	URL            string            `json:"url"`
	AmountReceived int64             `json:"amount_received"`
	AmountRefunded int64             `json:"amount_refunded"`
	Refunded       bool              `json:"refunded"`
	Disputed       bool              `json:"disputed"`
	Metadata       map[string]string `json:"metadata"`
}

const (
	stripeListPageSize         = 20
	stripeListMaxResponseBytes = 2 << 20
	// stripeListTimeout bounds a list of any length.
	stripeListTimeout = 20 * time.Second
)

// list returns every object that filter selects, newest first. An answer that
// may be incomplete is an error.
func (c *stripeAPIClient) list(ctx context.Context, path string, filter url.Values) ([]stripeListed, error) {
	ctx, cancel := context.WithTimeout(ctx, stripeListTimeout)
	defer cancel()
	filter.Set("limit", strconv.Itoa(stripeListPageSize))
	var out []stripeListed
	for {
		var resp struct {
			Object  string         `json:"object"`
			HasMore bool           `json:"has_more"`
			Data    []stripeListed `json:"data"`
		}
		if _, err := c.doFormMax(ctx, http.MethodGet, path+"?"+filter.Encode(), nil, "", &resp, stripeListMaxResponseBytes); err != nil {
			return nil, err
		}
		if resp.Object != "list" {
			return nil, errors.New("stripe list: unexpected answer")
		}
		out = append(out, resp.Data...)
		if !resp.HasMore {
			return out, nil
		}
		if len(resp.Data) == 0 || resp.Data[len(resp.Data)-1].ID == filter.Get("starting_after") {
			return nil, errors.New("stripe list: no next page")
		}
		filter.Set("starting_after", resp.Data[len(resp.Data)-1].ID)
	}
}

// listByMetadata returns the customer's objects made since then that carry the
// metadata value.
func (c *stripeAPIClient) listByMetadata(ctx context.Context, path, customerID, key, value string, since time.Time) ([]stripeListed, error) {
	if customerID == "" || value == "" {
		return nil, errors.New("stripe list: customer and metadata value required")
	}
	all, err := c.list(ctx, path, url.Values{"customer": {customerID}, "created[gte]": {strconv.FormatInt(since.Unix(), 10)}})
	if err != nil {
		return nil, err
	}
	var out []stripeListed
	for _, o := range all {
		if o.Metadata[key] == value {
			out = append(out, o)
		}
	}
	return out, nil
}

// CancelPaymentIntent cancels an unpaid PaymentIntent and returns the state it
// has then. Stripe refuses it for one that was paid or canceled meanwhile.
func (c *stripeAPIClient) CancelPaymentIntent(ctx context.Context, id string) (stripePaymentIntentResp, error) {
	var resp stripePaymentIntentResp
	path := "/v1/payment_intents/" + url.PathEscape(id)
	_, err := c.doForm(ctx, http.MethodPost, path+"/cancel", url.Values{}, "", &resp)
	if err != nil {
		resp = stripePaymentIntentResp{}
		if _, gErr := c.doForm(ctx, http.MethodGet, path, nil, "", &resp); gErr != nil {
			return resp, errors.Join(err, gErr)
		}
	}
	if resp.ID != id {
		return resp, errors.New("stripe cancel: unexpected answer")
	}
	return resp, nil
}

type stripeOffSessionPIReq struct {
	AccountID       string
	AttemptID       string
	CustomerID      string
	PaymentMethodID string
	AmountCents     int64
	Credits         int64
}

type stripePaymentIntentResp struct {
	ID             string `json:"id"`
	Status         string `json:"status"`
	AmountReceived int64  `json:"amount_received"`
	Currency       string `json:"currency"`
}

func (c *stripeAPIClient) CreateOffSessionPaymentIntent(ctx context.Context, r stripeOffSessionPIReq) (stripePaymentIntentResp, *stripeAPIError, error) {
	form := url.Values{}
	form.Set("amount", strconv.FormatInt(r.AmountCents, 10))
	form.Set("currency", "usd")
	form.Set("customer", r.CustomerID)
	form.Set("payment_method", r.PaymentMethodID)
	form.Set("off_session", "true")
	form.Set("confirm", "true")
	form.Set("metadata[account_id]", r.AccountID)
	form.Set("metadata[credits]", strconv.FormatInt(r.Credits, 10))
	form.Set("metadata[source]", "auto_recharge")
	form.Set("metadata["+stripeProductMetadataKey+"]", stripeTopUpProduct)
	form.Set("metadata[attempt_id]", r.AttemptID)
	var resp stripePaymentIntentResp
	apiErr, err := c.doForm(ctx, http.MethodPost, "/v1/payment_intents", form, "autorecharge:"+r.AttemptID, &resp)
	return resp, apiErr, err
}

// RetrievePayerWallet returns "alipay:<fingerprint>" or "wechat_pay:<fingerprint>"
// of the account that paid a payment intent, or "" for any other payment.
func (c *stripeAPIClient) RetrievePayerWallet(ctx context.Context, paymentIntentID string) (string, error) {
	type wallet struct {
		Fingerprint string `json:"fingerprint"`
	}
	var resp struct {
		LatestCharge struct {
			PaymentMethodDetails struct {
				Alipay    wallet `json:"alipay"`
				WeChatPay wallet `json:"wechat_pay"`
			} `json:"payment_method_details"`
		} `json:"latest_charge"`
	}
	if _, err := c.doForm(ctx, http.MethodGet, "/v1/payment_intents/"+url.PathEscape(paymentIntentID)+"?expand[]=latest_charge", nil, "", &resp); err != nil {
		return "", err
	}
	d := resp.LatestCharge.PaymentMethodDetails
	if fp := strings.TrimSpace(d.Alipay.Fingerprint); fp != "" {
		return "alipay:" + fp, nil
	}
	if fp := strings.TrimSpace(d.WeChatPay.Fingerprint); fp != "" {
		return "wechat_pay:" + fp, nil
	}
	return "", nil
}

func (c *stripeAPIClient) RetrievePaymentMethodCard(ctx context.Context, pmID string) (brand, last4, fingerprint string, err error) {
	pmID = strings.TrimSpace(pmID)
	if pmID == "" {
		return "", "", "", nil
	}
	var resp struct {
		Card struct {
			Brand       string `json:"brand"`
			Last4       string `json:"last4"`
			Fingerprint string `json:"fingerprint"`
		} `json:"card"`
	}
	if _, err := c.doForm(ctx, http.MethodGet, "/v1/payment_methods/"+url.PathEscape(pmID), nil, "", &resp); err != nil {
		return "", "", "", err
	}
	return resp.Card.Brand, resp.Card.Last4, strings.TrimSpace(resp.Card.Fingerprint), nil
}
