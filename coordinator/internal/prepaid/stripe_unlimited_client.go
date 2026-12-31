package prepaid

import (
	"context"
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
)

// stripeUnlimitedAPIVersion pins the Stripe API version of every Unlimited
// card subscription call, so the invoice and subscription shapes read here
// (invoice.subscription, invoice.payment_intent, invoice.charge and
// subscription.current_period_*) do not depend on the account default or the
// webhook endpoint version. Webhook payloads are only used for object ids;
// the objects are always re-read through this version.
const stripeUnlimitedAPIVersion = "2024-06-20"

func (c *stripeAPIClient) doUnlimited(ctx context.Context, method, path string, form url.Values, idempotencyKey string, out any) (*stripeAPIError, error) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.secretKey)
	req.Header.Set("Stripe-Version", stripeUnlimitedAPIVersion)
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
	raw, err := io.ReadAll(io.LimitReader(resp.Body, stripeAPIMaxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > stripeAPIMaxResponseBytes {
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

type stripePrice struct {
	ID         string `json:"id"`
	Active     bool   `json:"active"`
	Currency   string `json:"currency"`
	UnitAmount int64  `json:"unit_amount"`
	Type       string `json:"type"`
	Recurring  *struct {
		Interval      string `json:"interval"`
		IntervalCount int    `json:"interval_count"`
		UsageType     string `json:"usage_type"`
	} `json:"recurring"`
	BillingScheme string `json:"billing_scheme"`
}

func (c *stripeAPIClient) RetrievePrice(ctx context.Context, id string) (stripePrice, error) {
	var p stripePrice
	_, err := c.doUnlimited(ctx, http.MethodGet, "/v1/prices/"+url.PathEscape(id), nil, "", &p)
	return p, err
}

type stripeSubscriptionItem struct {
	ID       string `json:"id"`
	Quantity int    `json:"quantity"`
	Price    struct {
		ID string `json:"id"`
	} `json:"price"`
}

type stripeSubscription struct {
	ID                 string            `json:"id"`
	Status             string            `json:"status"`
	Customer           string            `json:"customer"`
	CancelAtPeriodEnd  bool              `json:"cancel_at_period_end"`
	CanceledAt         int64             `json:"canceled_at"`
	CancelAt           int64             `json:"cancel_at"`
	EndedAt            int64             `json:"ended_at"`
	CollectionMethod   string            `json:"collection_method"`
	PauseCollection    json.RawMessage   `json:"pause_collection"`
	CurrentPeriodStart int64             `json:"current_period_start"`
	CurrentPeriodEnd   int64             `json:"current_period_end"`
	TrialEnd           int64             `json:"trial_end"`
	Metadata           map[string]string `json:"metadata"`
	Items              struct {
		Data []stripeSubscriptionItem `json:"data"`
	} `json:"items"`
	PendingUpdate json.RawMessage `json:"pending_update"`
	// LatestInvoice is the unexpanded invoice id (an object if expanded).
	LatestInvoice json.RawMessage `json:"latest_invoice"`
}

// canceledAtMs is the time an ended subscription ended. Stripe's canceled_at
// stays at the time a cancel at period end was asked for.
func (s stripeSubscription) canceledAtMs() int64 {
	if s.EndedAt > 0 {
		return stripeSecToMs(s.EndedAt)
	}
	return stripeSecToMs(s.CanceledAt)
}

// latestInvoiceID returns the subscription's latest invoice id, expanded or not.
func (s stripeSubscription) latestInvoiceID() string {
	var id string
	if json.Unmarshal(s.LatestInvoice, &id) == nil {
		return strings.TrimSpace(id)
	}
	var obj struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(s.LatestInvoice, &obj) == nil {
		return strings.TrimSpace(obj.ID)
	}
	return ""
}

// item returns the subscription's only item; Unlimited subscriptions have
// exactly one recurring item (the trial fee is a one-time line item).
func (s stripeSubscription) item() (stripeSubscriptionItem, bool) {
	if len(s.Items.Data) != 1 {
		return stripeSubscriptionItem{}, false
	}
	return s.Items.Data[0], true
}

func (s stripeSubscription) hasPendingUpdate() bool {
	v := strings.TrimSpace(string(s.PendingUpdate))
	return v != "" && v != "null"
}

func (c *stripeAPIClient) RetrieveSubscription(ctx context.Context, id string) (stripeSubscription, error) {
	var s stripeSubscription
	_, err := c.doUnlimited(ctx, http.MethodGet, "/v1/subscriptions/"+url.PathEscape(id), nil, "", &s)
	return s, err
}

type stripeInvoiceLine struct {
	Amount    int64 `json:"amount"`
	Quantity  int   `json:"quantity"`
	Proration bool  `json:"proration"`
	Period    struct {
		Start int64 `json:"start"`
		End   int64 `json:"end"`
	} `json:"period"`
	Price *struct {
		ID        string `json:"id"`
		Recurring *struct {
			Interval string `json:"interval"`
		} `json:"recurring"`
	} `json:"price"`
}

type stripeCoupon struct {
	ID         string  `json:"id"`
	Valid      bool    `json:"valid"`
	Duration   string  `json:"duration"`
	PercentOff float64 `json:"percent_off"`
	AmountOff  int64   `json:"amount_off"`
	Currency   string  `json:"currency"`
}

func (c *stripeAPIClient) RetrieveCoupon(ctx context.Context, id string) (stripeCoupon, error) {
	var cp stripeCoupon
	_, err := c.doUnlimited(ctx, http.MethodGet, "/v1/coupons/"+url.PathEscape(id), nil, "", &cp)
	return cp, err
}

type stripeInvoice struct {
	ID                string `json:"id"`
	Status            string `json:"status"`
	Customer          string `json:"customer"`
	Subscription      string `json:"subscription"`
	PaymentIntent     string `json:"payment_intent"`
	BillingReason     string `json:"billing_reason"`
	Currency          string `json:"currency"`
	Subtotal          int64  `json:"subtotal"`
	AmountPaid        int64  `json:"amount_paid"`
	AmountDue         int64  `json:"amount_due"`
	AttemptCount      int    `json:"attempt_count"`
	AutoAdvance       bool   `json:"auto_advance"`
	CollectionMethod  string `json:"collection_method"`
	Paid              bool   `json:"paid"`
	Created           int64  `json:"created"`
	StatusTransitions struct {
		PaidAt int64 `json:"paid_at"`
	} `json:"status_transitions"`
	TotalDiscountAmounts []struct {
		Amount int64 `json:"amount"`
	} `json:"total_discount_amounts"`
	Discount *struct {
		Coupon struct {
			ID string `json:"id"`
		} `json:"coupon"`
	} `json:"discount"`
	Charge json.RawMessage `json:"charge"`
	Lines  struct {
		Data    []stripeInvoiceLine `json:"data"`
		HasMore bool                `json:"has_more"`
	} `json:"lines"`
}

func (inv stripeInvoice) discountCents() int64 {
	var total int64
	for _, d := range inv.TotalDiscountAmounts {
		if d.Amount > 0 {
			total += d.Amount
		}
	}
	return total
}

func (inv stripeInvoice) paidAtTime(fallback time.Time) time.Time {
	if inv.StatusTransitions.PaidAt > 0 {
		return time.Unix(inv.StatusTransitions.PaidAt, 0).UTC()
	}
	if inv.Created > 0 {
		return time.Unix(inv.Created, 0).UTC()
	}
	if !fallback.IsZero() {
		return fallback.UTC()
	}
	return time.Now().UTC()
}

func (inv stripeInvoice) discountCouponID() string {
	if inv.Discount == nil {
		return ""
	}
	return strings.TrimSpace(inv.Discount.Coupon.ID)
}

// chargeReversed reports whether the expanded charge was refunded (in any
// amount) or disputed. A Stripe invoice stays paid after either.
func (inv stripeInvoice) chargeReversed() bool {
	var ch struct {
		Refunded       bool  `json:"refunded"`
		AmountRefunded int64 `json:"amount_refunded"`
		Disputed       bool  `json:"disputed"`
	}
	if len(inv.Charge) == 0 || inv.Charge[0] != '{' || json.Unmarshal(inv.Charge, &ch) != nil {
		return false
	}
	return ch.Refunded || ch.AmountRefunded > 0 || ch.Disputed
}

// chargeDisputed reports whether the expanded charge is currently disputed.
func (inv stripeInvoice) chargeDisputed() bool {
	var ch struct {
		Disputed bool `json:"disputed"`
	}
	if len(inv.Charge) == 0 || inv.Charge[0] != '{' || json.Unmarshal(inv.Charge, &ch) != nil {
		return false
	}
	return ch.Disputed
}

// stripeCardDetails holds card telemetry decoded from an expanded Stripe charge.
type stripeCardDetails struct {
	Fingerprint string
	Funding     string
	WalletType  string
	IIN         string
	Issuer      string
	Country     string
	Brand       string
}

// cardDetails reads expanded payment_method_details.card telemetry.
func (inv stripeInvoice) cardDetails() stripeCardDetails {
	var ch struct {
		PaymentMethodDetails struct {
			Card struct {
				Fingerprint string `json:"fingerprint"`
				Funding     string `json:"funding"`
				IIN         string `json:"iin"`
				Issuer      string `json:"issuer"`
				Country     string `json:"country"`
				Brand       string `json:"brand"`
				Wallet      *struct {
					Type string `json:"type"`
				} `json:"wallet"`
			} `json:"card"`
		} `json:"payment_method_details"`
	}
	if len(inv.Charge) == 0 || inv.Charge[0] != '{' {
		return stripeCardDetails{}
	}
	if err := json.Unmarshal(inv.Charge, &ch); err != nil {
		return stripeCardDetails{}
	}
	c := ch.PaymentMethodDetails.Card
	walletType := ""
	if c.Wallet != nil {
		walletType = strings.TrimSpace(c.Wallet.Type)
	}
	return stripeCardDetails{
		Fingerprint: strings.TrimSpace(c.Fingerprint),
		Funding:     strings.TrimSpace(c.Funding),
		WalletType:  walletType,
		IIN:         strings.TrimSpace(c.IIN),
		Issuer:      strings.TrimSpace(c.Issuer),
		Country:     strings.TrimSpace(c.Country),
		Brand:       strings.TrimSpace(c.Brand),
	}
}

// cardFingerprint reads the expanded charge's card fingerprint.
func (inv stripeInvoice) cardFingerprint() string {
	return inv.cardDetails().Fingerprint
}

// recurringLine returns the invoice's non-proration line for the recurring
// plan price: its period is the paid window and its quantity the seats.
func (inv stripeInvoice) recurringLine() (stripeInvoiceLine, bool) {
	var out stripeInvoiceLine
	found := false
	for _, l := range inv.Lines.Data {
		if l.Proration || l.Price == nil || l.Price.Recurring == nil {
			continue
		}
		if found {
			return stripeInvoiceLine{}, false
		}
		out, found = l, true
	}
	return out, found
}

// maxQuantity is the largest recurring quantity on a proration invoice: the
// seat count after the change.
func (inv stripeInvoice) maxQuantity() int {
	q := 0
	for _, l := range inv.Lines.Data {
		if l.Price != nil && l.Price.Recurring != nil && l.Amount > 0 {
			q = max(q, l.Quantity)
		}
	}
	return q
}

func (c *stripeAPIClient) RetrieveInvoice(ctx context.Context, id string) (stripeInvoice, error) {
	var inv stripeInvoice
	_, err := c.doUnlimited(ctx, http.MethodGet, "/v1/invoices/"+url.PathEscape(id)+"?expand%5B%5D=charge", nil, "", &inv)
	return inv, err
}

// FinalizeInvoice finalizes a draft invoice now instead of after Stripe's
// draft period, keeping automatic collection on. The idempotency key is per
// invoice, so a redelivered webhook replays the same result.
func (c *stripeAPIClient) FinalizeInvoice(ctx context.Context, id string) (stripeInvoice, error) {
	form := url.Values{}
	form.Set("auto_advance", "true")
	var inv stripeInvoice
	_, err := c.doUnlimited(ctx, http.MethodPost, "/v1/invoices/"+url.PathEscape(id)+"/finalize", form, "unlim-finalize:"+id, &inv)
	return inv, err
}

// PayInvoice attempts payment of an open invoice off-session with the
// subscription's default payment method. The idempotency key is per invoice.
func (c *stripeAPIClient) PayInvoice(ctx context.Context, id string) (stripeInvoice, error) {
	var inv stripeInvoice
	_, err := c.doUnlimited(ctx, http.MethodPost, "/v1/invoices/"+url.PathEscape(id)+"/pay", url.Values{}, "unlim-pay:"+id, &inv)
	return inv, err
}

type stripeUnlimitedCheckoutReq struct {
	AccountID, CustomerID, Mode, Src, ReferralCode string
	RecurringPriceID, TrialFeePriceID              string
	PromoCode, StripeCouponID, PromoReservationID  string
	IdempotencyKey                                 string
	Seats                                          int
	SuccessURL, CancelURL, RenewalText             string
	// ExpiresAtUnix closes the session early so a pause in sales takes
	// effect quickly (Stripe requires at least 30 minutes).
	ExpiresAtUnix int64
}

func (c *stripeAPIClient) CreateUnlimitedCheckoutSession(ctx context.Context, r stripeUnlimitedCheckoutReq) (stripeCheckoutResp, error) {
	form := url.Values{}
	form.Set("mode", "subscription")
	form.Set("customer", r.CustomerID)
	form.Set("client_reference_id", r.AccountID)
	form.Set("success_url", r.SuccessURL)
	form.Set("cancel_url", r.CancelURL)
	form.Set("payment_method_types[0]", "card")
	form.Set("payment_method_collection", "always")
	form.Set("line_items[0][price]", r.RecurringPriceID)
	form.Set("line_items[0][quantity]", strconv.Itoa(r.Seats))
	if r.Mode == "trial" {
		form.Set("line_items[1][price]", r.TrialFeePriceID)
		form.Set("line_items[1][quantity]", "1")
		form.Set("subscription_data[trial_period_days]", "1")
		form.Set("subscription_data[trial_settings][end_behavior][missing_payment_method]", "cancel")
	} else if r.StripeCouponID != "" {
		// Server-validated coupon only; never enable allow_promotion_codes.
		form.Set("discounts[0][coupon]", r.StripeCouponID)
	}
	form.Set("custom_text[submit][message]", r.RenewalText)
	if r.ExpiresAtUnix > 0 {
		form.Set("expires_at", strconv.FormatInt(r.ExpiresAtUnix, 10))
	}
	for k, v := range map[string]string{
		"account_id":           r.AccountID,
		"malibu_product":       stripeUnlimitedProduct,
		"mode":                 r.Mode,
		"src":                  r.Src,
		"referral_code":        r.ReferralCode,
		"promo_code":           r.PromoCode,
		"promo_reservation_id": r.PromoReservationID,
	} {
		if v == "" {
			continue
		}
		form.Set("metadata["+k+"]", v)
		form.Set("subscription_data[metadata]["+k+"]", v)
	}
	var resp stripeCheckoutResp
	if _, err := c.doUnlimited(ctx, http.MethodPost, "/v1/checkout/sessions", form, r.IdempotencyKey, &resp); err != nil {
		return stripeCheckoutResp{}, err
	}
	if resp.ID == "" || resp.URL == "" {
		return stripeCheckoutResp{}, errors.New("stripe checkout session missing id or url")
	}
	return resp, nil
}

func (c *stripeAPIClient) SetSubscriptionCancelAtPeriodEnd(ctx context.Context, id string, cancel bool) (stripeSubscription, error) {
	form := url.Values{}
	form.Set("cancel_at_period_end", strconv.FormatBool(cancel))
	var s stripeSubscription
	_, err := c.doUnlimited(ctx, http.MethodPost, "/v1/subscriptions/"+url.PathEscape(id), form, "", &s)
	return s, err
}

// CancelSubscriptionNow ends a subscription at once, without a final invoice
// or proration.
func (c *stripeAPIClient) CancelSubscriptionNow(ctx context.Context, id string) (stripeSubscription, error) {
	var s stripeSubscription
	_, err := c.doUnlimited(ctx, http.MethodDelete, "/v1/subscriptions/"+url.PathEscape(id), nil, "", &s)
	return s, err
}

// DeleteCustomer deletes a Stripe customer with its saved cards. Stripe also
// ends any subscription it still has. A customer that is already gone is a
// success.
func (c *stripeAPIClient) DeleteCustomer(ctx context.Context, id string) error {
	apiErr, err := c.doUnlimited(ctx, http.MethodDelete, "/v1/customers/"+url.PathEscape(id), nil, "", nil)
	if apiErr != nil && apiErr.HTTPStatus == http.StatusNotFound {
		return nil
	}
	return err
}

// stripeOpenInvoicePageLimit is the page size of ListOpenSubscriptionInvoices.
const stripeOpenInvoicePageLimit = 20

// ListOpenSubscriptionInvoices returns one page of the subscription's open
// invoices, starting after the invoice id startingAfter ("" for the first
// page), and whether more pages follow.
func (c *stripeAPIClient) ListOpenSubscriptionInvoices(ctx context.Context, subID, startingAfter string) ([]stripeInvoice, bool, error) {
	q := url.Values{}
	q.Set("subscription", subID)
	q.Set("status", "open")
	q.Set("limit", strconv.Itoa(stripeOpenInvoicePageLimit))
	if startingAfter != "" {
		q.Set("starting_after", startingAfter)
	}
	var page struct {
		Data    []stripeInvoice `json:"data"`
		HasMore bool            `json:"has_more"`
	}
	if _, err := c.doUnlimited(ctx, http.MethodGet, "/v1/invoices?"+q.Encode(), nil, "", &page); err != nil {
		return nil, false, err
	}
	return page.Data, page.HasMore, nil
}

// VoidInvoice voids an open invoice, which ends Stripe's payment retries for
// it. It sends no idempotency key: a retry after a failure must reach Stripe
// again, and voiding an invoice that is no longer open fails without effect.
func (c *stripeAPIClient) VoidInvoice(ctx context.Context, id string) (stripeInvoice, error) {
	var inv stripeInvoice
	_, err := c.doUnlimited(ctx, http.MethodPost, "/v1/invoices/"+url.PathEscape(id)+"/void", url.Values{}, "", &inv)
	return inv, err
}

// UpdateSubscriptionSeats sets the item quantity. An increase is invoiced
// at once for the prorated difference and only applies once that invoice is
// paid (pending_if_incomplete); a decrease is not prorated and bills from the
// next renewal.
func (c *stripeAPIClient) UpdateSubscriptionSeats(ctx context.Context, id, itemID string, seats int, increase bool) (stripeSubscription, error) {
	form := url.Values{}
	form.Set("items[0][id]", itemID)
	form.Set("items[0][quantity]", strconv.Itoa(seats))
	if increase {
		form.Set("proration_behavior", "always_invoice")
		form.Set("payment_behavior", "pending_if_incomplete")
	} else {
		form.Set("proration_behavior", "none")
	}
	var s stripeSubscription
	_, err := c.doUnlimited(ctx, http.MethodPost, "/v1/subscriptions/"+url.PathEscape(id), form, "", &s)
	return s, err
}

// refundReasonNoEntitlement: the invoice granted no plan period.
const refundReasonNoEntitlement = "no_entitlement"

// RefundPaymentIntentAmount refunds amountCents (or full when amountCents == 0)
// on a payment intent. Negative amounts are rejected.
func (c *stripeAPIClient) RefundPaymentIntentAmount(ctx context.Context, pi string, amountCents int64, product, reason, idempotencyKey string) error {
	if amountCents < 0 {
		return fmt.Errorf("refund amount must be non-negative, got %d", amountCents)
	}
	form := url.Values{}
	form.Set("payment_intent", pi)
	if amountCents > 0 {
		form.Set("amount", strconv.FormatInt(amountCents, 10))
	}
	form.Set("metadata[malibu_product]", product)
	form.Set("metadata[reason]", reason)
	_, err := c.doUnlimited(ctx, http.MethodPost, "/v1/refunds", form, idempotencyKey, nil)
	return err
}

// RefundPaymentIntent refunds a payment in full; product and reason label the
// refund at Stripe, and idempotencyKey makes a redelivered webhook issue the
// same refund.
func (c *stripeAPIClient) RefundPaymentIntent(ctx context.Context, pi, product, reason, idempotencyKey string) error {
	return c.RefundPaymentIntentAmount(ctx, pi, 0, product, reason, idempotencyKey)
}

func (c *stripeAPIClient) CreateBillingPortalSession(ctx context.Context, customerID, configurationID, returnURL string) (string, error) {
	form := url.Values{}
	form.Set("customer", customerID)
	form.Set("configuration", configurationID)
	form.Set("return_url", returnURL)
	var resp struct {
		URL string `json:"url"`
	}
	if _, err := c.doUnlimited(ctx, http.MethodPost, "/v1/billing_portal/sessions", form, "", &resp); err != nil {
		return "", err
	}
	if resp.URL == "" {
		return "", errors.New("stripe billing portal session missing url")
	}
	return resp.URL, nil
}

// stripeEmailKeyHash is a short hash of exactly the email sent, for
// idempotency keys, so the address itself never appears in a key.
func stripeEmailKeyHash(email string) string {
	sum := sha256.Sum256([]byte(email))
	return hex.EncodeToString(sum[:8])
}

// SetCustomerEmailIfEmpty sets email on a Stripe Customer that has none. A
// customer that already has an email (for example one the buyer changed in
// the billing portal) or that was deleted is left alone. Stripe has no
// conditional update, so an email set between the GET and the POST can be
// replaced; that window is a few hundred milliseconds.
func (c *stripeAPIClient) SetCustomerEmailIfEmpty(ctx context.Context, customerID, email string) error {
	if customerID == "" || email == "" {
		return nil
	}
	var cust struct {
		Email   *string `json:"email"`
		Deleted bool    `json:"deleted"`
	}
	path := "/v1/customers/" + url.PathEscape(customerID)
	if _, err := c.doUnlimited(ctx, http.MethodGet, path, nil, "", &cust); err != nil {
		return err
	}
	if cust.Deleted || (cust.Email != nil && *cust.Email != "") {
		return nil
	}
	form := url.Values{}
	form.Set("email", email)
	_, err := c.doUnlimited(ctx, http.MethodPost, path, form, "customer-email:"+customerID+":"+stripeEmailKeyHash(email), nil)
	return err
}
