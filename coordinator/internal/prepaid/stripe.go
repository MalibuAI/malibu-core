package prepaid

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
)

const (
	stripeWebhookMaxBody        = 64 << 10
	stripeAutoRechargeBatchSize = 10
	stripeAutoRechargeLeaseTTL  = 2 * time.Minute
	stripeAutoRechargeTickCap   = 8 * time.Second

	defaultStripeConsoleBaseURL = "https://malibu.tech"
	stripeConsoleBalancePath    = "/console/balance/"
)

// defaultStripePresetCredits aligns one-click card top-up presets with Malibu
// Plans (Starter $9, Builder $19, Pro $49, Max $149).
var defaultStripePresetCredits = []int64{
	9_000_000,
	19_000_000,
	49_000_000,
	149_000_000,
}

// StripeStore is optionally implemented by billing.Store to support Stripe card
// top-ups, webhooks, refunds/disputes, and auto-recharge (SPEC-052-R008).
type StripeStore interface {
	GetStripeCustomer(ctx context.Context, accountID string) (billing.StripeCustomer, bool, error)
	AccountFrozen(ctx context.Context, accountID string) (bool, error)
	FreezeOnFraudWarning(ctx context.Context, warningID, paymentIntentID, fraudType string, now time.Time) (accountID string, frozen bool, err error)
	BindStripeCustomer(ctx context.Context, accountID, stripeCustomerID string, now time.Time) (billing.StripeCustomer, error)
	CreditStripeDeposit(ctx context.Context, in billing.StripeDepositInput, now time.Time) (billing.StripeDepositResult, error)
	ApplyStripeRefund(ctx context.Context, eventID, paymentIntentID string, cumulativeRefundedCredits int64, now time.Time) (bool, error)
	ApplyStripeDisputeCreated(ctx context.Context, eventID, disputeID, paymentIntentID string, amountCredits int64, now time.Time) (bool, error)
	ApplyStripeDisputeClosed(ctx context.Context, eventID, disputeID, status string, now time.Time) (bool, error)
	GetAutoRechargeSettings(ctx context.Context, accountID string, now time.Time) (billing.AutoRechargeSettings, error)
	PatchAutoRechargeSettings(ctx context.Context, accountID string, patch billing.AutoRechargePatch, limits billing.AutoRechargeLimits, now time.Time) (billing.AutoRechargeSettings, error)
	ClaimDueAutoRecharges(ctx context.Context, now time.Time, limit int, leaseTTL time.Duration) ([]billing.ClaimedAutoRecharge, error)
	CompleteAutoRechargeAttempt(ctx context.Context, accountID, attemptID string, succeeded, hardDecline, advanceSeq bool, errCode string, rechargedCredits int64, now time.Time) error
}

type stripePaymentAccountLookup interface {
	LookupStripePaymentAccount(ctx context.Context, paymentIntentID string) (string, error)
}

type stripePaygPromoValidator interface {
	ValidatePaygPromo(ctx context.Context, accountID, code, rail string, depositCredits int64, now time.Time) (billing.PaygPromoValidationResult, error)
}

func writeStripePromoError(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, billing.ErrPromoInvalid):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "promo_invalid", "Promo code is invalid or inactive")
	case errors.Is(err, billing.ErrPromoNotStarted):
		writeError(w, http.StatusConflict, "invalid_request_error", "promo_not_started", "Promo code is not active yet")
	case errors.Is(err, billing.ErrPromoExpired):
		writeError(w, http.StatusConflict, "invalid_request_error", "promo_expired", "Promo code has expired")
	case errors.Is(err, billing.ErrPromoUsedUp):
		writeError(w, http.StatusConflict, "invalid_request_error", "promo_used_up", "Promo code redemption limit has been reached")
	case errors.Is(err, billing.ErrPromoFirstPurchaseOnly):
		writeError(w, http.StatusConflict, "invalid_request_error", "promo_first_purchase_only", "Promo code is only valid on a first purchase")
	case errors.Is(err, billing.ErrPromoIneligible):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "promo_ineligible", "Promo code is not eligible for Stripe card top-ups")
	case errors.Is(err, billing.ErrPromoMinDepositNotMet):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "promo_min_deposit_not_met", "Deposit is below the minimum required for this promo code")
	case errors.Is(err, billing.ErrPromoSelfRedeem):
		writeError(w, http.StatusForbidden, "permission_error", "promo_self_redeem", "This promo code cannot be redeemed by its partner account")
	case errors.Is(err, billing.ErrPromoDiscountOutOfBounds):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "promo_discount_out_of_bounds", "Promo bonus exceeds allowed bounds")
	default:
		return false
	}
	return true
}

// StripeConfig wires optional Stripe card top-up and auto-recharge.
type StripeConfig struct {
	SecretKey                        string
	WebhookSecret                    string
	APIBaseURL                       string
	SuccessURL                       string
	CancelURL                        string
	MinTopUpCredits                  int64
	MaxTopUpCredits                  int64
	AutoRechargeMaxMonthlyCapCredits int64
	WebhookTolerance                 time.Duration
	// Unlimited Plan card subscription Stripe Price ids (SPEC-005 I.10).
	UnlimitedMonthlyPriceID  string
	UnlimitedAnnualPriceID   string
	UnlimitedTrialFeePriceID string
	// UnlimitedPortalConfigurationID pins the Billing Portal configuration;
	// empty turns the Unlimited portal route off.
	UnlimitedPortalConfigurationID string
}

func (s *Service) stripeOpen() bool {
	if s.stripeClient == nil || strings.TrimSpace(s.cfg.Stripe.WebhookSecret) == "" {
		return false
	}
	_, ok := s.store.(StripeStore)
	return ok
}

func (s *Service) stripeAutoRechargeLimits() billing.AutoRechargeLimits {
	return billing.AutoRechargeLimits{
		MinTopUpCredits:     s.stripeMinTopUpCredits,
		MaxTopUpCredits:     s.stripeMaxTopUpCredits,
		MaxMonthlyCapCredit: s.stripeMaxMonthlyCapCredits,
	}
}

func parseWholeCentUSDToCredits(v float64) (cents int64, credits int64, ok bool) {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0, 0, false
	}
	scaled := v * 100.0
	rounded := math.Round(scaled)
	if math.Abs(scaled-rounded) > 1e-6 {
		return 0, 0, false
	}
	if rounded <= 0 || rounded > 1e9 {
		return 0, 0, false
	}
	cents = int64(rounded)
	return cents, cents * 10_000, true
}

func (s *Service) stripePresetAmountsUSD() []string {
	presets := make([]string, 0, len(defaultStripePresetCredits))
	for _, credits := range defaultStripePresetCredits {
		if credits >= s.stripeMinTopUpCredits && credits <= s.stripeMaxTopUpCredits {
			presets = append(presets, formatUSDC(credits))
		}
	}
	return presets
}

func isAllowedDerivedStripeHost(hostname string) bool {
	return hostname == "malibu.tech" || strings.HasSuffix(hostname, ".malibu.tech")
}

func deriveConsoleOriginFromResourceURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.User != nil || u.Host == "" || strings.HasSuffix(u.Host, ":") {
		return defaultStripeConsoleBaseURL
	}
	hostname := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if hostname == "" || strings.Contains(hostname, "%") {
		return defaultStripeConsoleBaseURL
	}
	scheme := strings.ToLower(u.Scheme)
	isLoopback := hostname == "localhost" || hostname == "127.0.0.1" || hostname == "::1"
	if scheme != "https" && !(scheme == "http" && isLoopback) {
		return defaultStripeConsoleBaseURL
	}
	if !isLoopback && !isAllowedDerivedStripeHost(hostname) {
		return defaultStripeConsoleBaseURL
	}
	// Gateway sets ResourceURLHeader from its API origin (e.g. https://api.malibu.tech/...);
	// map api.<domain> to the web console origin <domain> while preserving any port.
	if strings.HasPrefix(hostname, "api.") {
		candidate := strings.TrimPrefix(hostname, "api.")
		if isAllowedDerivedStripeHost(candidate) {
			hostname = candidate
		}
	}
	host := hostname
	if port := u.Port(); port != "" {
		host = net.JoinHostPort(hostname, port)
	} else if strings.Contains(hostname, ":") {
		host = "[" + hostname + "]"
	}
	return scheme + "://" + host
}

func (s *Service) deriveCheckoutRedirectURLs(r *http.Request) (successURL, cancelURL string) {
	successURL = strings.TrimSpace(s.cfg.Stripe.SuccessURL)
	cancelURL = strings.TrimSpace(s.cfg.Stripe.CancelURL)
	if successURL != "" && cancelURL != "" {
		return successURL, cancelURL
	}
	base := defaultStripeConsoleBaseURL
	if raw := strings.TrimSpace(r.Header.Get(ResourceURLHeader)); raw != "" {
		base = deriveConsoleOriginFromResourceURL(raw)
	}
	if successURL == "" {
		successURL = base + stripeConsoleBalancePath + "?stripe=success"
	}
	if cancelURL == "" {
		cancelURL = base + stripeConsoleBalancePath + "?stripe=cancel"
	}
	return successURL, cancelURL
}

func (s *Service) createStripeCheckout(w http.ResponseWriter, r *http.Request, accountID string) {
	ss, ok := s.store.(StripeStore)
	if !ok || !s.stripeOpen() {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Card top-ups are not enabled")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<10+1))
	if err != nil || len(raw) > 4<<10 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Invalid request body")
		return
	}
	var req struct {
		AmountUSD         float64 `json:"amount_usd"`
		SavePaymentMethod bool    `json:"save_payment_method"`
		PromoCode         string  `json:"promo_code,omitempty"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Body must be {\"amount_usd\": number, \"save_payment_method\": bool, \"promo_code\"?: string}")
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Request body must contain a single JSON object")
		return
	}
	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if idemKey != "" && !accountIDPattern.MatchString(idemKey) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Invalid Idempotency-Key header")
		return
	}
	scopedIdemKey := ""
	if idemKey != "" {
		sum := sha256.Sum256([]byte(accountID + "\x00" + idemKey))
		scopedIdemKey = "payg_checkout:" + hex.EncodeToString(sum[:16])
	}
	cents, credits, validAmt := parseWholeCentUSDToCredits(req.AmountUSD)
	if !validAmt || credits < s.stripeMinTopUpCredits || credits > s.stripeMaxTopUpCredits {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_amount",
			fmt.Sprintf("amount_usd must be whole cents between %s and %s", formatUSDC(s.stripeMinTopUpCredits), formatUSDC(s.stripeMaxTopUpCredits)))
		return
	}

	var validatedPromo billing.PaygPromoValidationResult
	if rawPromo := strings.TrimSpace(req.PromoCode); rawPromo != "" {
		pv, ok := s.store.(stripePaygPromoValidator)
		if !ok {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "promos_unavailable", "Promo validation is unavailable")
			return
		}
		res, pErr := pv.ValidatePaygPromo(r.Context(), accountID, rawPromo, billing.PromoRailStripeCard, credits, s.now().UTC())
		if pErr != nil {
			if writeStripePromoError(w, pErr) {
				return
			}
			s.cfg.Logger.Warn().Err(pErr).Str("account_id", accountID).Msg("stripe checkout promo validate failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "promos_unavailable", "Could not validate promo code")
			return
		}
		validatedPromo = res
	}

	cust, exists, err := ss.GetStripeCustomer(r.Context(), accountID)
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Msg("stripe customer lookup failed")
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Could not initialize card checkout")
		return
	}
	// A freeze also covers accounts with no Stripe customer yet.
	accountFrozen, err := ss.AccountFrozen(r.Context(), accountID)
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Msg("account freeze lookup failed")
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Could not initialize card checkout")
		return
	}
	if accountFrozen || cust.DisputeFrozen {
		writeError(w, http.StatusForbidden, "permission_error", "stripe_account_frozen", "Card payments are suspended while this account is under payment review")
		return
	}
	customerID := cust.StripeCustomerID
	if !exists {
		createdID, cErr := s.stripeClient.CreateCustomer(r.Context(), accountID)
		if cErr != nil {
			s.cfg.Logger.Warn().Err(cErr).Str("account_id", accountID).Msg("stripe customer creation failed")
			writeError(w, http.StatusBadGateway, "api_error", "stripe_upstream_error", "Could not create Stripe checkout session")
			return
		}
		bound, bErr := ss.BindStripeCustomer(r.Context(), accountID, createdID, s.now().UTC())
		if bErr != nil {
			s.cfg.Logger.Warn().Err(bErr).Str("account_id", accountID).Msg("stripe customer bind failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Could not bind Stripe customer")
			return
		}
		customerID = bound.StripeCustomerID
	}

	successURL, cancelURL := s.deriveCheckoutRedirectURLs(r)
	sess, err := s.stripeClient.CreateCheckoutSession(r.Context(), stripeCheckoutReq{
		AccountID:         accountID,
		CustomerID:        customerID,
		AmountCents:       cents,
		Credits:           credits,
		SavePaymentMethod: req.SavePaymentMethod,
		PromoCode:         validatedPromo.Code,
		IdempotencyKey:    scopedIdemKey,
		SuccessURL:        successURL,
		CancelURL:         cancelURL,
	})
	if err != nil {
		s.cfg.Logger.Warn().Err(err).Str("account_id", accountID).Msg("stripe checkout session creation failed")
		writeError(w, http.StatusBadGateway, "api_error", "stripe_upstream_error", "Could not create Stripe checkout session")
		return
	}
	out := map[string]any{
		"session_id":          sess.ID,
		"checkout_url":        sess.URL,
		"amount_usd":          formatUSDC(credits),
		"credits":             credits,
		"save_payment_method": req.SavePaymentMethod,
	}
	if validatedPromo.Code != "" {
		out["promo_code"] = validatedPromo.Code
		out["pending_bonus_credits"] = validatedPromo.BonusCredits
		out["pending_bonus_usd"] = formatUSDC(validatedPromo.BonusCredits)
	}
	writeJSON(w, http.StatusCreated, out)
}

func (s *Service) handleStripeWebhook(w http.ResponseWriter, r *http.Request) {
	ss, ok := s.store.(StripeStore)
	if !ok || !s.stripeOpen() {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Stripe webhooks are not enabled")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, stripeWebhookMaxBody+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Could not read webhook body")
		return
	}
	if len(raw) > stripeWebhookMaxBody {
		writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Webhook body too large")
		return
	}
	sigHeader := r.Header.Get("Stripe-Signature")
	if err := VerifyStripeSignature(raw, sigHeader, s.cfg.Stripe.WebhookSecret, s.now().UTC(), s.stripeWebhookTolerance); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_signature", "Invalid Stripe-Signature")
		return
	}

	var event struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Created  int64  `json:"created"`
		Livemode bool   `json:"livemode"`
		Data     struct {
			Object             json.RawMessage `json:"object"`
			PreviousAttributes json.RawMessage `json:"previous_attributes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &event); err != nil || strings.TrimSpace(event.ID) == "" || strings.TrimSpace(event.Type) == "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Malformed Stripe event")
		return
	}
	if event.Livemode != s.stripeLiveMode {
		s.cfg.Logger.Warn().Str("event_id", event.ID).Str("event_type", event.Type).Bool("event_livemode", event.Livemode).Bool("expected_livemode", s.stripeLiveMode).Msg("stripe webhook livemode mismatch rejected")
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_livemode", "Stripe event livemode does not match configured key mode")
		return
	}

	now := s.now().UTC()
	eventCreatedMs := stripeSecToMs(event.Created)
	switch event.Type {
	case "checkout.session.completed":
		var obj struct {
			ID                string            `json:"id"`
			Mode              string            `json:"mode"`
			Subscription      string            `json:"subscription"`
			Customer          string            `json:"customer"`
			ClientReferenceID string            `json:"client_reference_id"`
			PaymentIntent     string            `json:"payment_intent"`
			PaymentStatus     string            `json:"payment_status"`
			Currency          string            `json:"currency"`
			AmountTotal       int64             `json:"amount_total"`
			Metadata          map[string]string `json:"metadata"`
		}
		if err := json.Unmarshal(event.Data.Object, &obj); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Malformed checkout.session object")
			return
		}
		if obj.Mode == "subscription" {
			// Unlimited card subscriptions (SPEC-005 I.10); invoice.paid
			// grants the period, this only records the subscription.
			if res := s.handleUnlimitedSubscriptionEvent(r.Context(), event.ID, event.Type, obj.Subscription, obj.ID, eventCreatedMs, false, unlimitedSubEventSnapshot{}); res.handled {
				writeUnlimitedEventResult(w, res)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"received": true, "ignored": true})
			return
		}
		if obj.PaymentStatus != "paid" || strings.ToLower(obj.Currency) != "usd" || obj.AmountTotal <= 0 || strings.TrimSpace(obj.PaymentIntent) == "" {
			writeJSON(w, http.StatusOK, map[string]any{"received": true, "ignored": true})
			return
		}
		accountID := strings.TrimSpace(obj.Metadata["account_id"])
		if !accountIDPattern.MatchString(accountID) {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_account", "Missing or invalid account_id metadata")
			return
		}
		credits := obj.AmountTotal * 10_000
		res, err := ss.CreditStripeDeposit(r.Context(), billing.StripeDepositInput{
			EventID:           event.ID,
			EventType:         event.Type,
			PaymentIntentID:   obj.PaymentIntent,
			AccountID:         accountID,
			StripeCustomerID:  obj.Customer,
			CheckoutSessionID: obj.ID,
			Source:            "checkout",
			AmountCredits:     credits,
			PromoCode:         strings.TrimSpace(obj.Metadata["promo_code"]),
		}, now)
		if errors.Is(err, billing.ErrStripeCustomerMismatch) {
			s.cfg.Logger.Warn().Str("event_id", event.ID).Str("account_id", accountID).Msg("stripe webhook customer mismatch rejected")
			writeError(w, http.StatusBadRequest, "invalid_request_error", "customer_mismatch", "Stripe customer does not match account")
			return
		}
		if err != nil {
			s.cfg.Logger.Warn().Err(err).Str("event_id", event.ID).Str("account_id", accountID).Msg("stripe checkout credit failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Could not credit payment")
			return
		}
		if !res.AlreadyProcessed && !res.AlreadyCredited {
			s.cfg.Logger.Info().Str("event_id", event.ID).Str("account_id", accountID).Str("payment_intent_id", obj.PaymentIntent).Int64("credits", credits).Int64("net_paid", res.NetPaidCredits).Msg("stripe checkout deposit credited")
		}
		writeJSON(w, http.StatusOK, map[string]any{"received": true, "credited": !res.AlreadyProcessed && !res.AlreadyCredited})

	case "payment_intent.succeeded":
		var obj struct {
			ID             string            `json:"id"`
			Customer       string            `json:"customer"`
			PaymentMethod  string            `json:"payment_method"`
			Currency       string            `json:"currency"`
			AmountReceived int64             `json:"amount_received"`
			Metadata       map[string]string `json:"metadata"`
		}
		if err := json.Unmarshal(event.Data.Object, &obj); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Malformed payment_intent object")
			return
		}
		if strings.ToLower(obj.Currency) != "usd" || obj.AmountReceived <= 0 || strings.TrimSpace(obj.ID) == "" {
			writeJSON(w, http.StatusOK, map[string]any{"received": true, "ignored": true})
			return
		}
		accountID := strings.TrimSpace(obj.Metadata["account_id"])
		if !accountIDPattern.MatchString(accountID) {
			writeJSON(w, http.StatusOK, map[string]any{"received": true, "ignored": true})
			return
		}
		source := strings.TrimSpace(obj.Metadata["source"])
		if source != "auto_recharge" {
			source = "checkout"
		}
		promoCode := ""
		if source == "checkout" {
			promoCode = strings.TrimSpace(obj.Metadata["promo_code"])
		}
		savePM := strings.EqualFold(strings.TrimSpace(obj.Metadata["save_payment_method"]), "true")
		var brand, last4, fingerprint string
		if strings.TrimSpace(obj.PaymentMethod) != "" {
			b, l4, fp, pmErr := s.stripeClient.RetrievePaymentMethodCard(r.Context(), obj.PaymentMethod)
			if pmErr != nil {
				var apiErr *stripeAPIError
				isPermanent4xx := errors.As(pmErr, &apiErr) && apiErr.HTTPStatus >= 400 && apiErr.HTTPStatus < 500 && apiErr.HTTPStatus != http.StatusTooManyRequests
				if promoCode != "" && !isPermanent4xx {
					s.cfg.Logger.Warn().Err(pmErr).Str("event_id", event.ID).Str("account_id", accountID).Msg("stripe payment_method lookup failed for promo checkout; requesting retry")
					writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Could not verify payment method fingerprint; retry shortly")
					return
				}
				s.cfg.Logger.Warn().Err(pmErr).Bool("permanent_4xx", isPermanent4xx).Str("event_id", event.ID).Str("account_id", accountID).Msg("stripe payment_method lookup failed")
			} else {
				brand, last4, fingerprint = b, l4, fp
			}
		}
		credits := obj.AmountReceived * 10_000
		res, err := ss.CreditStripeDeposit(r.Context(), billing.StripeDepositInput{
			EventID:           event.ID,
			EventType:         event.Type,
			PaymentIntentID:   obj.ID,
			AccountID:         accountID,
			StripeCustomerID:  obj.Customer,
			Source:            source,
			AmountCredits:     credits,
			SavePaymentMethod: savePM,
			PaymentMethodID:   obj.PaymentMethod,
			CardBrand:         brand,
			CardLast4:         last4,
			CardFingerprint:   fingerprint,
			PromoCode:         promoCode,
		}, now)
		if errors.Is(err, billing.ErrStripeCustomerMismatch) {
			s.cfg.Logger.Warn().Str("event_id", event.ID).Str("account_id", accountID).Msg("stripe payment_intent customer mismatch rejected")
			writeError(w, http.StatusBadRequest, "invalid_request_error", "customer_mismatch", "Stripe customer does not match account")
			return
		}
		if err != nil {
			s.cfg.Logger.Warn().Err(err).Str("event_id", event.ID).Str("account_id", accountID).Msg("stripe payment_intent credit failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Could not credit payment")
			return
		}
		if !res.AlreadyProcessed && !res.AlreadyCredited {
			s.cfg.Logger.Info().Str("event_id", event.ID).Str("account_id", accountID).Str("payment_intent_id", obj.ID).Str("source", source).Int64("credits", credits).Msg("stripe payment_intent credited")
		}
		writeJSON(w, http.StatusOK, map[string]any{"received": true, "credited": !res.AlreadyProcessed && !res.AlreadyCredited})

	case "charge.refunded":
		var obj struct {
			PaymentIntent  string `json:"payment_intent"`
			Currency       string `json:"currency"`
			AmountRefunded int64  `json:"amount_refunded"`
		}
		if err := json.Unmarshal(event.Data.Object, &obj); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Malformed charge object")
			return
		}
		if strings.ToLower(obj.Currency) != "usd" || strings.TrimSpace(obj.PaymentIntent) == "" || obj.AmountRefunded < 0 {
			writeJSON(w, http.StatusOK, map[string]any{"received": true, "ignored": true})
			return
		}
		// A subscription payment goes to the Unlimited ledger; any other
		// payment stays on the PAYG path below.
		if res := s.handleUnlimitedRefundOrDispute(r.Context(), event.ID, event.Type, obj.PaymentIntent, "", 0); res.handled {
			writeUnlimitedEventResult(w, res)
			return
		}
		if _, err := ss.ApplyStripeRefund(r.Context(), event.ID, obj.PaymentIntent, obj.AmountRefunded*10_000, now); err != nil {
			if errors.Is(err, billing.ErrStripePaymentNotFound) {
				s.cfg.Logger.Warn().Str("event_id", event.ID).Str("payment_intent_id", obj.PaymentIntent).Msg("stripe refund arrived before payment credit; requesting retry")
				writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Referenced payment not yet recorded; retry shortly")
				return
			}
			s.cfg.Logger.Warn().Err(err).Str("event_id", event.ID).Str("payment_intent_id", obj.PaymentIntent).Msg("stripe refund apply failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Could not apply refund")
			return
		}
		s.cfg.Logger.Info().Str("event_id", event.ID).Str("payment_intent_id", obj.PaymentIntent).Int64("amount_refunded_cents", obj.AmountRefunded).Msg("stripe refund processed")
		resp := map[string]any{"received": true}
		if lookup, ok := ss.(stripePaymentAccountLookup); ok {
			if acctID, lErr := lookup.LookupStripePaymentAccount(r.Context(), obj.PaymentIntent); lErr == nil && acctID != "" {
				resp["account_id"] = acctID
				resp["recheck_free_tier"] = true
			}
		}
		writeJSON(w, http.StatusOK, resp)

	case "charge.dispute.created":
		var obj struct {
			ID            string `json:"id"`
			PaymentIntent string `json:"payment_intent"`
			Currency      string `json:"currency"`
			Amount        int64  `json:"amount"`
		}
		if err := json.Unmarshal(event.Data.Object, &obj); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Malformed dispute object")
			return
		}
		if strings.ToLower(obj.Currency) != "usd" || strings.TrimSpace(obj.ID) == "" || strings.TrimSpace(obj.PaymentIntent) == "" || obj.Amount <= 0 {
			writeJSON(w, http.StatusOK, map[string]any{"received": true, "ignored": true})
			return
		}
		if res := s.handleUnlimitedRefundOrDispute(r.Context(), event.ID, event.Type, obj.PaymentIntent, obj.ID, obj.Amount*10_000); res.handled {
			writeUnlimitedEventResult(w, res)
			return
		}
		if _, err := ss.ApplyStripeDisputeCreated(r.Context(), event.ID, obj.ID, obj.PaymentIntent, obj.Amount*10_000, now); err != nil {
			if errors.Is(err, billing.ErrStripePaymentNotFound) {
				s.cfg.Logger.Warn().Str("event_id", event.ID).Str("dispute_id", obj.ID).Str("payment_intent_id", obj.PaymentIntent).Msg("stripe dispute arrived before payment credit; requesting retry")
				writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Referenced payment not yet recorded; retry shortly")
				return
			}
			s.cfg.Logger.Warn().Err(err).Str("event_id", event.ID).Str("dispute_id", obj.ID).Msg("stripe dispute create failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Could not record dispute")
			return
		}
		s.cfg.Logger.Warn().Str("event_id", event.ID).Str("dispute_id", obj.ID).Str("payment_intent_id", obj.PaymentIntent).Msg("stripe dispute created; account frozen")
		resp := map[string]any{"received": true}
		if lookup, ok := ss.(stripePaymentAccountLookup); ok {
			if acctID, lErr := lookup.LookupStripePaymentAccount(r.Context(), obj.PaymentIntent); lErr == nil && acctID != "" {
				resp["account_id"] = acctID
				resp["revoke_free_tier"] = true
			}
		}
		writeJSON(w, http.StatusOK, resp)

	case "radar.early_fraud_warning.created":
		var obj struct {
			ID            string `json:"id"`
			PaymentIntent string `json:"payment_intent"`
			FraudType     string `json:"fraud_type"`
		}
		if err := json.Unmarshal(event.Data.Object, &obj); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Malformed early fraud warning object")
			return
		}
		if strings.TrimSpace(obj.ID) == "" || strings.TrimSpace(obj.PaymentIntent) == "" {
			s.cfg.Logger.Warn().Str("event_id", event.ID).Str("warning_id", obj.ID).Msg("stripe early fraud warning without a payment intent; no account frozen")
			writeJSON(w, http.StatusOK, map[string]any{"received": true, "ignored": true})
			return
		}
		acctID, frozen, err := ss.FreezeOnFraudWarning(r.Context(), obj.ID, obj.PaymentIntent, obj.FraudType, now)
		if err != nil {
			msg := "Could not record early fraud warning"
			if errors.Is(err, billing.ErrStripePaymentNotFound) {
				msg = "Referenced payment not yet recorded; retry shortly"
			}
			s.cfg.Logger.Warn().Err(err).Str("event_id", event.ID).Str("warning_id", obj.ID).Str("payment_intent_id", obj.PaymentIntent).Msg("stripe early fraud warning not applied; requesting retry")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", msg)
			return
		}
		s.cfg.Logger.Warn().Str("event_id", event.ID).Str("warning_id", obj.ID).Str("account_id", acctID).Str("payment_intent_id", obj.PaymentIntent).Bool("frozen", frozen).Msg("stripe early fraud warning received")
		// The gateway re-reads the balance and sees account_frozen.
		// revoke_free_tier would record a dispute, which is permanent.
		writeJSON(w, http.StatusOK, map[string]any{"received": true, "account_id": acctID, "recheck_free_tier": true})

	case "charge.dispute.closed":
		var obj struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		}
		if err := json.Unmarshal(event.Data.Object, &obj); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Malformed dispute closed object")
			return
		}
		if strings.TrimSpace(obj.ID) == "" {
			writeJSON(w, http.StatusOK, map[string]any{"received": true, "ignored": true})
			return
		}
		if _, err := ss.ApplyStripeDisputeClosed(r.Context(), event.ID, obj.ID, obj.Status, now); err != nil {
			if errors.Is(err, billing.ErrStripeDisputeNotFound) {
				s.cfg.Logger.Warn().Str("event_id", event.ID).Str("dispute_id", obj.ID).Msg("stripe dispute.closed arrived before dispute.created; requesting retry")
				writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Referenced dispute not yet recorded; retry shortly")
				return
			}
			s.cfg.Logger.Warn().Err(err).Str("event_id", event.ID).Str("dispute_id", obj.ID).Msg("stripe dispute close failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Could not close dispute")
			return
		}
		s.cfg.Logger.Info().Str("event_id", event.ID).Str("dispute_id", obj.ID).Str("status", obj.Status).Msg("stripe dispute closed")
		writeJSON(w, http.StatusOK, map[string]any{"received": true})

	case "checkout.session.expired":
		var obj struct {
			ID   string `json:"id"`
			Mode string `json:"mode"`
		}
		if err := json.Unmarshal(event.Data.Object, &obj); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Malformed checkout.session object")
			return
		}
		if obj.Mode == "subscription" {
			if res := s.handleUnlimitedCheckoutExpired(r.Context(), event.ID, obj.ID); res.handled {
				writeUnlimitedEventResult(w, res)
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"received": true, "ignored": true})

	case "invoice.created", "invoice.paid", "invoice.payment_failed", "customer.subscription.created", "customer.subscription.updated", "customer.subscription.deleted":
		var obj struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(event.Data.Object, &obj); err != nil || strings.TrimSpace(obj.ID) == "" {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Malformed "+event.Type+" object")
			return
		}
		var res unlimitedEventResult
		switch event.Type {
		case "invoice.created":
			res = s.handleUnlimitedInvoiceCreated(r.Context(), event.ID, obj.ID)
		case "invoice.paid":
			res = s.handleUnlimitedInvoicePaid(r.Context(), event.ID, obj.ID)
		case "invoice.payment_failed":
			res = s.handleUnlimitedInvoiceFailed(r.Context(), event.ID, obj.ID, eventCreatedMs)
		default:
			isCancelTransition := eventSignalsCancelTransition(event.Type, event.Data.Object, event.Data.PreviousAttributes)
			snap := parseUnlimitedSubEventSnapshot(event.Data.Object)
			res = s.handleUnlimitedSubscriptionEvent(r.Context(), event.ID, event.Type, obj.ID, "", eventCreatedMs, isCancelTransition, snap)
		}
		if res.handled {
			writeUnlimitedEventResult(w, res)
			return
		}
		// Not an Unlimited event (no other path handles these types).
		writeJSON(w, http.StatusOK, map[string]any{"received": true, "ignored": true})

	default:
		writeJSON(w, http.StatusOK, map[string]any{"received": true, "ignored": true})
	}
}

func formatAutoRechargeResponse(st billing.AutoRechargeSettings) map[string]any {
	return map[string]any{
		"enabled":              st.Enabled,
		"trigger_usd":          formatUSDC(st.TriggerCredits),
		"recharge_usd":         formatUSDC(st.RechargeCredits),
		"monthly_cap_usd":      formatUSDC(st.MonthlyCapCredits),
		"monthly_spent_usd":    formatUSDC(st.MonthlyRechargedCredits),
		"monthly_period":       st.MonthlyPeriodYM,
		"has_payment_method":   st.HasPaymentMethod,
		"card_brand":           st.CardBrand,
		"card_last4":           st.CardLast4,
		"circuit_open":         st.CircuitOpen,
		"consecutive_failures": st.ConsecutiveFailures,
		"last_error_code":      st.LastErrorCode,
		"cooldown_until":       st.CooldownUntilUTC,
		"last_recharged_at":    st.LastRechargedAtUTC,
		"dispute_frozen":       st.DisputeFrozen,
		"account_frozen":       st.AccountFrozen,
		"clawback_owed_usd":    formatUSDC(st.ClawbackOwedCredits),
	}
}

func (s *Service) getAutoRecharge(w http.ResponseWriter, r *http.Request, accountID string) {
	ss, ok := s.store.(StripeStore)
	if !ok || !s.stripeOpen() {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Auto-recharge is not enabled")
		return
	}
	st, err := ss.GetAutoRechargeSettings(r.Context(), accountID, s.now().UTC())
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Could not read auto-recharge settings")
		return
	}
	writeJSON(w, http.StatusOK, formatAutoRechargeResponse(st))
}

func (s *Service) patchAutoRecharge(w http.ResponseWriter, r *http.Request, accountID string) {
	ss, ok := s.store.(StripeStore)
	if !ok || !s.stripeOpen() {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Auto-recharge is not enabled")
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<10+1))
	if err != nil || len(raw) > 4<<10 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Invalid request body")
		return
	}
	var req struct {
		Enabled       *bool    `json:"enabled"`
		TriggerUSD    *float64 `json:"trigger_usd"`
		RechargeUSD   *float64 `json:"recharge_usd"`
		MonthlyCapUSD *float64 `json:"monthly_cap_usd"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Body must contain enabled, trigger_usd, recharge_usd, and/or monthly_cap_usd")
		return
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Request body must contain a single JSON object")
		return
	}
	var patch billing.AutoRechargePatch
	patch.Enabled = req.Enabled
	if req.TriggerUSD != nil {
		_, cr, ok := parseWholeCentUSDToCredits(*req.TriggerUSD)
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_auto_recharge", "trigger_usd must be a positive whole-cent USD amount")
			return
		}
		patch.TriggerCredits = &cr
	}
	if req.RechargeUSD != nil {
		_, cr, ok := parseWholeCentUSDToCredits(*req.RechargeUSD)
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_auto_recharge", "recharge_usd must be a positive whole-cent USD amount")
			return
		}
		patch.RechargeCredits = &cr
	}
	if req.MonthlyCapUSD != nil {
		_, cr, ok := parseWholeCentUSDToCredits(*req.MonthlyCapUSD)
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_auto_recharge", "monthly_cap_usd must be a positive whole-cent USD amount")
			return
		}
		patch.MonthlyCapCredits = &cr
	}

	st, err := ss.PatchAutoRechargeSettings(r.Context(), accountID, patch, s.stripeAutoRechargeLimits(), s.now().UTC())
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, formatAutoRechargeResponse(st))
	case errors.Is(err, billing.ErrStripeInvalidAutoRecharge):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_auto_recharge", "Auto-recharge bounds are invalid")
	case errors.Is(err, billing.ErrStripeNoPaymentMethod):
		writeError(w, http.StatusConflict, "invalid_request_error", "no_payment_method", "Complete a card top-up with save_payment_method=true before enabling auto-recharge")
	case errors.Is(err, billing.ErrStripeAccountFrozen):
		writeError(w, http.StatusForbidden, "permission_error", "stripe_account_frozen", "Auto-recharge is unavailable while this account is under payment review")
	default:
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Could not update auto-recharge settings")
	}
}

func (s *Service) reconcileAutoRecharges(ctx context.Context, ss StripeStore) {
	if !s.stripeOpen() {
		return
	}
	deadline := s.now().Add(stripeAutoRechargeTickCap)
	claimed, err := ss.ClaimDueAutoRecharges(ctx, s.now().UTC(), stripeAutoRechargeBatchSize, stripeAutoRechargeLeaseTTL)
	if err != nil {
		if ctx.Err() == nil {
			s.cfg.Logger.Warn().Err(err).Msg("stripe auto-recharge claim failed")
		}
		return
	}
	for _, item := range claimed {
		if ctx.Err() != nil || s.now().After(deadline) {
			break
		}
		amountCents := item.RechargeCredits / 10_000
		if amountCents <= 0 {
			_ = ss.CompleteAutoRechargeAttempt(ctx, item.AccountID, item.AttemptID, false, true, true, "invalid_amount", 0, s.now().UTC())
			continue
		}
		// The claim checked the freeze for the whole batch; check again right
		// before the charge. The lease expires on its own, and the unchanged
		// attempt runs again after a release.
		if frozen, fErr := ss.AccountFrozen(ctx, item.AccountID); fErr != nil || frozen {
			s.cfg.Logger.Warn().Err(fErr).Str("account_id", item.AccountID).Str("attempt_id", item.AttemptID).Bool("frozen", frozen).Msg("stripe auto-recharge skipped before charge")
			continue
		}
		pi, apiErr, callErr := s.stripeClient.CreateOffSessionPaymentIntent(ctx, stripeOffSessionPIReq{
			AccountID:       item.AccountID,
			AttemptID:       item.AttemptID,
			CustomerID:      item.StripeCustomerID,
			PaymentMethodID: item.PaymentMethodID,
			AmountCents:     amountCents,
			Credits:         item.RechargeCredits,
		})
		if callErr != nil {
			hard := isHardStripeDecline(apiErr)
			// Only advance recharge_seq if Stripe explicitly rejected the request
			// (apiErr != nil && 4xx); on transport/5xx ambiguity, keep the same
			// recharge_seq so retry reuses the exact same Stripe Idempotency-Key.
			advanceSeq := apiErr != nil && apiErr.HTTPStatus >= 400 && apiErr.HTTPStatus < 500
			errCode := "stripe_error"
			if apiErr != nil {
				if apiErr.DeclineCode != "" {
					errCode = apiErr.DeclineCode
				} else if apiErr.Code != "" {
					errCode = apiErr.Code
				}
			}
			s.cfg.Logger.Warn().Str("account_id", item.AccountID).Str("attempt_id", item.AttemptID).Bool("hard_decline", hard).Str("error_code", errCode).Msg("stripe auto-recharge failed")
			_ = ss.CompleteAutoRechargeAttempt(ctx, item.AccountID, item.AttemptID, false, hard, advanceSeq, errCode, 0, s.now().UTC())
			continue
		}
		if pi.Status != "succeeded" {
			hard := pi.Status == "requires_action" || pi.Status == "requires_payment_method"
			_ = ss.CompleteAutoRechargeAttempt(ctx, item.AccountID, item.AttemptID, false, hard, hard, "pi_"+pi.Status, 0, s.now().UTC())
			continue
		}
		credited := pi.AmountReceived * 10_000
		if credited <= 0 {
			credited = item.RechargeCredits
		}
		if _, cErr := ss.CreditStripeDeposit(ctx, billing.StripeDepositInput{
			EventID:          "pi_sync:" + pi.ID,
			EventType:        "payment_intent.succeeded",
			PaymentIntentID:  pi.ID,
			AccountID:        item.AccountID,
			StripeCustomerID: item.StripeCustomerID,
			Source:           "auto_recharge",
			AmountCredits:    credited,
		}, s.now().UTC()); cErr != nil {
			s.cfg.Logger.Warn().Err(cErr).Str("account_id", item.AccountID).Str("payment_intent_id", pi.ID).Msg("stripe auto-recharge sync credit failed; keeping attempt sequence for reconciliation")
			_ = ss.CompleteAutoRechargeAttempt(ctx, item.AccountID, item.AttemptID, false, false, false, "credit_reconcile_pending", 0, s.now().UTC())
			continue
		}
		_ = ss.CompleteAutoRechargeAttempt(ctx, item.AccountID, item.AttemptID, true, false, true, "", credited, s.now().UTC())
		s.cfg.Logger.Info().Str("account_id", item.AccountID).Str("payment_intent_id", pi.ID).Int64("credits", credited).Msg("stripe auto-recharge succeeded")
	}
}
