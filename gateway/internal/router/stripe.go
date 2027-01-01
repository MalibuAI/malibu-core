package router

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// SPEC-052-R008 Stripe card top-up, auto-recharge, and webhook proxy (gateway side).
// The coordinator holds Stripe credentials, verifies webhook signatures, and
// owns all prepaid ledger mutations; the gateway authenticates buyer API keys,
// enforces key-budget lock and webhook rate limits, and relays fixed shapes.

const (
	stripeCheckoutBodyLimit = 4 << 10
	stripeWebhookBodyLimit  = 64 << 10
)

var stripeCheckoutFields = []string{
	"session_id", "checkout_url", "amount_usd", "credits", "save_payment_method",
	"promo_code", "pending_bonus_credits", "pending_bonus_usd",
	"plan", "seats",
}

var stripeAutoRechargeFields = []string{
	"enabled", "trigger_usd", "recharge_usd", "monthly_cap_usd",
	"monthly_spent_usd", "monthly_period", "has_payment_method",
	"card_brand", "card_last4", "circuit_open", "consecutive_failures",
	"last_error_code", "cooldown_until", "last_recharged_at",
	"dispute_frozen", "account_frozen", "card_payments_disabled", "clawback_owed_usd",
}

// cardPaymentsDisabledMessage is for an account limited to crypto top-ups.
const cardPaymentsDisabledMessage = "Card payments are not available for this account"

func writeStripeUnavailable(w http.ResponseWriter) {
	writeError(w, http.StatusServiceUnavailable, "service_unavailable", "stripe_unavailable", "Card top-ups are unavailable; retry shortly")
}

func (s *Server) callStripeInternal(ctx context.Context, method, route, accountID, reqID, stripeSig, idempotencyKey, buyerEmail string, body []byte, setHeaders ...func(http.Header)) (int, []byte, error) {
	base := strings.TrimRight(s.coordinatorBuyerURL(), "/")
	token := s.cfg.Coordinator.UpstreamCoordinatorBearer()
	if base == "" || token == "" {
		return 0, nil, errors.New("coordinator unconfigured")
	}
	cctx, cancel := context.WithTimeout(ctx, s.policy().CoordinatorTimeout())
	defer cancel()
	target := base + prepaidUpstreamPrefix + route
	upReq, err := newInternalUpstreamRequest(cctx, method, target, prepaidUpstreamPrefix, body)
	if err != nil {
		return 0, nil, err
	}
	upReq.Header.Set("Authorization", "Bearer "+token)
	if accountID != "" {
		upReq.Header.Set(prepaidAccountHeader, accountID)
	}
	if pub := strings.TrimRight(s.cfg.Public.BaseURL, "/"); pub != "" && route == "stripe/checkout" {
		upReq.Header.Set(prepaidResourceHeader, pub+"/v1/balance/stripe/checkout")
	}
	if reqID != "" {
		upReq.Header.Set("X-Request-ID", reqID)
	}
	if stripeSig != "" {
		upReq.Header.Set("Stripe-Signature", stripeSig)
	}
	if idempotencyKey != "" {
		upReq.Header.Set("Idempotency-Key", idempotencyKey)
	}
	if buyerEmail != "" {
		upReq.Header.Set(plansBuyerEmailHeader, buyerEmail)
	}
	if len(body) > 0 {
		upReq.Header.Set("Content-Type", "application/json")
	}
	for _, set := range setHeaders {
		set(upReq.Header)
	}
	resp, err := s.client.Do(upReq)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, stakeProxyMaxResult+1))
	if err != nil || len(payload) > stakeProxyMaxResult || resp.StatusCode == http.StatusUnauthorized {
		return 0, nil, errors.New("invalid coordinator response")
	}
	return resp.StatusCode, payload, nil
}

// handleStripeCheckout serves POST /v1/balance/stripe/checkout.
func (s *Server) handleStripeCheckout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	validation, ok := s.rejectEphemeralTokensForBilling(w, r)
	if !ok {
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, stripeCheckoutBodyLimit))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
		return
	}
	if err != nil || !json.Valid(raw) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Request body must be JSON")
		return
	}
	planPayment := planPaymentRequested(raw)
	// A payment for an Unlimited period needs a recoverable sign-in, like
	// every other way to buy the plan.
	if planPayment && !s.unlimitedSignInGate(r.Context(), w, validation.AccountID) {
		return
	}
	if bodyHasPromoCode(raw) {
		setNoStoreHeaders(w.Header())
		now := s.now()
		limiter := s.programRateLimiter()
		ip := s.clientIP(r)
		if ip == "" {
			ip = "unknown"
		}
		if d := limiter.allowPerMinute("ip|"+ip+"|promo_code_check", promoValidateIPRPM, now); !d.Admitted {
			w.Header().Set("Retry-After", strconv.Itoa(d.RetryAfterSeconds))
			writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many promo requests")
			return
		}
		if d := limiter.allowPerMinute("acct|"+validation.AccountID+"|promo_code_check", promoValidateAccountRPM, now); !d.Admitted {
			w.Header().Set("Retry-After", strconv.Itoa(d.RetryAfterSeconds))
			writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many promo requests")
			return
		}
		if !s.promoGate(r.Context(), w, validation.AccountID) {
			return
		}
	}
	locked, err := s.callerKeyLocked(r, validation.AccountID, validation.KeyID)
	if err != nil {
		writeStripeUnavailable(w)
		return
	}
	if locked {
		writeKeyBudgetLocked(w)
		return
	}
	idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	buyerEmail := s.unlimitedBuyerEmail(r.Context(), validation.AccountID)
	var signIns string
	if planPayment {
		if signIns, ok = s.planSignInHashes(r.Context(), w, validation.AccountID, http.MethodPost, "subscribe"); !ok {
			return
		}
	}
	status, payload, err := s.callStripeInternal(r.Context(), http.MethodPost, "stripe/checkout", validation.AccountID, requestID(r), "", idemKey, buyerEmail, raw, func(h http.Header) {
		if signIns != "" {
			h.Set(signInHashesHeader, signIns)
		}
	})
	if err != nil {
		writeStripeUnavailable(w)
		return
	}
	setNoStoreHeaders(w.Header())
	switch code := coordinatorErrorCode(payload); {
	case status == http.StatusCreated:
		var in map[string]any
		if json.Unmarshal(payload, &in) != nil {
			writeStripeUnavailable(w)
			return
		}
		out := map[string]any{}
		for _, k := range stripeCheckoutFields {
			if v, ok := in[k]; ok {
				out[k] = v
			}
		}
		s.notePrepaid(r.Context(), validation.AccountID)
		writeJSON(w, http.StatusCreated, out)
	case status == http.StatusBadRequest && code == "invalid_amount":
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_amount", "amount_usd must be a whole-cent USD amount within configured top-up bounds")
	case status == http.StatusBadRequest && code == "invalid_request_body":
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", `Body must be {"amount_usd": number, "save_payment_method": bool, "promo_code"?: string} or {"plan": "unlimited", "wallet": "alipay" or "wechat_pay", "seats"?: number}`)
	case (status == http.StatusBadRequest || status == http.StatusForbidden || status == http.StatusConflict) && strings.HasPrefix(code, "promo_"):
		var env struct {
			Error struct {
				Type    string `json:"type"`
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(payload, &env); err == nil && env.Error.Code != "" {
			errType := env.Error.Type
			if errType == "" {
				errType = "invalid_request_error"
			}
			writeError(w, status, errType, env.Error.Code, env.Error.Message)
		} else {
			writeError(w, status, "invalid_request_error", code, "Promo code could not be applied")
		}
	case status == http.StatusForbidden && code == "plan_not_renewed":
		writeError(w, http.StatusForbidden, "permission_error", code, coordinatorErrorMessage(payload, "Malibu does not renew this plan for your account"))
	case status == http.StatusForbidden && code == "subscriptions_unavailable":
		writeError(w, http.StatusForbidden, "permission_error", code, coordinatorErrorMessage(payload, "Subscriptions are not available for this account"))
	case status == http.StatusForbidden && code == "card_payments_disabled":
		writeError(w, http.StatusForbidden, "permission_error", "card_payments_disabled", cardPaymentsDisabledMessage)
	case status == http.StatusForbidden && code == "stripe_account_frozen":
		writeError(w, http.StatusForbidden, "permission_error", "stripe_account_frozen", "Card payments are suspended while this account is under payment review")
	case status == http.StatusBadRequest && code == "invalid_seats",
		status == http.StatusConflict && (code == "plan_already_active" || code == "plan_sold_out" || code == "mode_unavailable" || code == "balance_owed"):
		writeError(w, status, "invalid_request_error", code, coordinatorErrorMessage(payload, "The Unlimited plan cannot be bought now"))
	case status == http.StatusServiceUnavailable && code == "plans_unavailable":
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", coordinatorErrorMessage(payload, "Could not check the account's sign-in; try again shortly"))
	case status == http.StatusServiceUnavailable && code == "plan_sales_closed":
		writeError(w, status, "server_error", code, "Unlimited plan sales are paused")
	case status == http.StatusForbidden && code == "topup_limit_reached":
		writeError(w, http.StatusForbidden, "invalid_request_error", "topup_limit_reached", coordinatorErrorMessage(payload, "Card top-up limit reached. Try a smaller amount or a later time"))
	case status == http.StatusForbidden && code == "card_payments_paused":
		writeError(w, http.StatusForbidden, "permission_error", "card_payments_paused", coordinatorErrorMessage(payload, "Too many card payments failed. Card payments are paused for up to 24 hours. Crypto top-ups still work"))
	case status == http.StatusConflict && code == "idempotency_key_reused":
		writeError(w, http.StatusConflict, "invalid_request_error", "idempotency_key_reused", coordinatorErrorMessage(payload, "Idempotency-Key was already used for another top-up; send a new one"))
	case status == http.StatusBadGateway && code == "stripe_upstream_error":
		writeError(w, http.StatusBadGateway, "api_error", "stripe_upstream_error", "Could not create Stripe checkout session")
	default:
		writeStripeUnavailable(w)
	}
}

// handleAutoRecharge serves GET and PATCH /v1/balance/auto-recharge.
func (s *Server) handleAutoRecharge(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPatch {
		w.Header().Set("Allow", "GET, PATCH")
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	validation, ok := s.rejectEphemeralTokensForBilling(w, r)
	if !ok {
		return
	}
	var raw []byte
	if r.Method == http.MethodPatch {
		var err error
		raw, err = io.ReadAll(http.MaxBytesReader(w, r.Body, stripeCheckoutBodyLimit))
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
			return
		}
		if err != nil || !json.Valid(raw) {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Request body must be JSON")
			return
		}
	}
	locked, err := s.callerKeyLocked(r, validation.AccountID, validation.KeyID)
	if err != nil {
		writeStripeUnavailable(w)
		return
	}
	if locked && r.Method != http.MethodGet {
		writeKeyBudgetLocked(w)
		return
	}
	buyerEmail := ""
	if r.Method == http.MethodPatch {
		buyerEmail = s.unlimitedBuyerEmail(r.Context(), validation.AccountID)
	}
	status, payload, err := s.callStripeInternal(r.Context(), r.Method, "auto-recharge", validation.AccountID, requestID(r), "", "", buyerEmail, raw)
	if err != nil {
		writeStripeUnavailable(w)
		return
	}
	setNoStoreHeaders(w.Header())
	switch code := coordinatorErrorCode(payload); {
	case status == http.StatusOK:
		var in map[string]any
		if json.Unmarshal(payload, &in) != nil {
			writeStripeUnavailable(w)
			return
		}
		out := map[string]any{}
		for _, k := range stripeAutoRechargeFields {
			if v, ok := in[k]; ok {
				out[k] = v
			}
		}
		writeJSON(w, http.StatusOK, out)
	case status == http.StatusBadRequest && code == "invalid_auto_recharge":
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_auto_recharge", "Auto-recharge bounds are invalid")
	case status == http.StatusBadRequest && code == "invalid_request_body":
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Body must contain enabled, trigger_usd, recharge_usd, and/or monthly_cap_usd")
	case status == http.StatusConflict && code == "no_payment_method":
		writeError(w, http.StatusConflict, "invalid_request_error", "no_payment_method", "Complete a card top-up with save_payment_method=true before enabling auto-recharge")
	case status == http.StatusForbidden && code == "card_payments_disabled":
		writeError(w, http.StatusForbidden, "permission_error", "card_payments_disabled", cardPaymentsDisabledMessage)
	case status == http.StatusForbidden && code == "stripe_account_frozen":
		writeError(w, http.StatusForbidden, "permission_error", "stripe_account_frozen", "Auto-recharge is unavailable while this account is under payment review")
	default:
		writeStripeUnavailable(w)
	}
}

// handleStripeWebhook serves public POST /v1/webhooks/stripe.
// It rate-limits by client IP, enforces a 64 KiB body cap, requires
// Stripe-Signature, and forwards raw bytes verbatim to the coordinator.
func (s *Server) handleStripeWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if s.publicStatsLimits != nil {
		ip := s.clientIP(r)
		if ip == "" {
			ip = "unknown"
		}
		decision := s.publicStatsLimits.allow(ip+"|/v1/webhooks/stripe", s.now())
		if !decision.Admitted {
			w.Header().Set("Retry-After", strconv.Itoa(decision.RetryAfterSeconds))
			setNoStoreHeaders(w.Header())
			writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many webhook requests")
			return
		}
	}
	sigHeader := strings.TrimSpace(r.Header.Get("Stripe-Signature"))
	if sigHeader == "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_signature", "Missing Stripe-Signature header")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, stripeWebhookBodyLimit))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		drainIfMaxBytesExceeded(w, r, err, stripeWebhookBodyLimit+1)
		writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Webhook body too large")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Could not read webhook body")
		return
	}
	hookCtx := r.Context()
	if stripeEventType(raw) == "invoice.created" {
		// Best effort (SPEC-005 I.11): a stalled coordinator must not hold
		// the delivery past Stripe's timeout, or Stripe delays finalization.
		var cancel context.CancelFunc
		hookCtx, cancel = context.WithTimeout(hookCtx, stripeInvoiceCreatedTimeout)
		defer cancel()
	}
	status, payload, err := s.callStripeInternal(hookCtx, http.MethodPost, "stripe/webhook", "", requestID(r), sigHeader, "", "", raw)
	if err != nil {
		s.writeStripeWebhookUnavailable(w, raw, sigHeader)
		return
	}
	setNoStoreHeaders(w.Header())
	switch code := coordinatorErrorCode(payload); {
	case status == http.StatusOK:
		var hook struct {
			AccountID       string `json:"account_id"`
			RevokeFreeTier  bool   `json:"revoke_free_tier"`
			RecheckFreeTier bool   `json:"recheck_free_tier"`
		}
		if json.Unmarshal(payload, &hook) == nil {
			acctID := strings.TrimSpace(hook.AccountID)
			if acctID != "" && hook.RevokeFreeTier {
				if err := s.revokeWalletFreeTier(r.Context(), acctID, requestID(r), "stripe_dispute", false); err != nil {
					writeStripeUnavailable(w)
					return
				}
			} else if acctID != "" && hook.RecheckFreeTier {
				if err := s.recheckWalletFreeTierFromBalance(r.Context(), acctID, requestID(r)); err != nil {
					writeStripeUnavailable(w)
					return
				}
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"received": true})
	case status == http.StatusBadRequest && code == "invalid_signature":
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_signature", "Invalid Stripe-Signature")
	case status == http.StatusBadRequest && code == "invalid_livemode":
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_livemode", "Stripe event livemode mismatch")
	case status == http.StatusBadRequest && code == "customer_mismatch":
		writeError(w, http.StatusBadRequest, "invalid_request_error", "customer_mismatch", "Stripe customer does not match account")
	case status == http.StatusBadRequest:
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Invalid Stripe webhook event")
	default:
		s.writeStripeWebhookUnavailable(w, raw, sigHeader)
	}
}

// stripeInvoiceCreatedTimeout bounds forwarding an invoice.created event: the
// coordinator's own work on it is bounded at 6 s. A variable for tests.
var stripeInvoiceCreatedTimeout = 10 * time.Second

// stripeEventType reads the type of an unverified Stripe event body, or "".
func stripeEventType(raw []byte) string {
	var event struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &event) != nil {
		return ""
	}
	return event.Type
}

// stripeSignatureFresh reports whether a Stripe-Signature header is well
// formed (t=<unix>, at least one v1=) with a timestamp within Stripe's 5-minute
// tolerance of now. It is a shape check only: the gateway holds no webhook
// secret, and the coordinator verifies the signature.
func stripeSignatureFresh(header string, now time.Time) bool {
	var ts int64
	hasV1 := false
	for _, part := range strings.Split(header, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		switch k {
		case "t":
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return false
			}
			ts = n
		case "v1":
			hasV1 = hasV1 || v != ""
		}
	}
	if ts <= 0 || !hasV1 {
		return false
	}
	d := now.Sub(time.Unix(ts, 0))
	return d < 5*time.Minute && d > -5*time.Minute
}

// writeStripeWebhookUnavailable answers a webhook the coordinator could not
// take. An invoice.created event with a fresh, well-formed Stripe-Signature
// is acknowledged anyway: the coordinator handles it best effort (SPEC-005
// I.11), and Stripe holds back automatic finalization of every subscription
// invoice while invoice.created deliveries fail, so an outage here must not
// delay renewal charges. The gateway cannot verify the signature (the
// coordinator holds the secret), so nothing in the body is acted on: a forged
// event gains only a 200 with no effect. Every other event gets 503 so Stripe
// retries it.
func (s *Server) writeStripeWebhookUnavailable(w http.ResponseWriter, raw []byte, sigHeader string) {
	if stripeEventType(raw) == "invoice.created" && stripeSignatureFresh(sigHeader, s.now()) {
		// Logged so a coordinator outage or bug masked by this ack is
		// alertable (SPEC-005 I.11).
		slog.Warn("stripe webhook: invoice.created acknowledged without the coordinator", "reason", "coordinator_unavailable")
		writeJSON(w, http.StatusOK, map[string]any{"received": true, "deferred": true})
		return
	}
	writeStripeUnavailable(w)
}
