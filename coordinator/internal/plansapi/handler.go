package plansapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/prepaid"
	"github.com/rs/zerolog"
)

const (
	// PlansPrefix mounts internal Malibu Plans endpoints from gateway.
	PlansPrefix = "/internal/plans/"

	// AccountIDHeader matches the internal account identity header used by affiliateapi.
	AccountIDHeader = "X-MacProvider-Affiliate-Account-ID"

	// BuyerEmailHeader carries the buyer's verified sign-in email from the
	// gateway's identity record (single canonical constant in package prepaid).
	BuyerEmailHeader = prepaid.BuyerEmailHeader

	// BuyerClientIPHeader carries the gateway-derived buyer IP on
	// unlimited/checkout only, for consent-gated Meta CAPI matching.
	BuyerClientIPHeader = "X-MacProvider-Buyer-IP"

	// AccountVerifiedHeader carries whether the account holds a verified
	// identity (github, google, apple, or email), set exclusively by the
	// gateway on /internal/plans/me.
	AccountVerifiedHeader = "X-MacProvider-Account-Verified"

	maxRequestBodyBytes = 16 << 10
)

var accountIDPattern = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)

// Deps injects coordinator dependencies into the plans HTTP handler.
type Deps struct {
	GatewayServiceToken string
	Store               *billing.Store
	// Card manages Unlimited card subscriptions in Stripe; nil turns the
	// unlimited/checkout, cancel, resume, seats and portal routes off (503).
	Card UnlimitedCard
	// PassCard manages Malibu Pass card subscriptions in Stripe.
	PassCard PassCard
	Logger   zerolog.Logger
	Now      func() time.Time
}

// Handler serves /internal/plans/*.
type Handler struct {
	deps Deps
}

// NewHandler constructs an HTTP handler for /internal/plans/* routes.
func NewHandler(deps Deps) *Handler {
	if deps.Now == nil {
		deps.Now = func() time.Time { return time.Now().UTC() }
	}
	return &Handler{deps: deps}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.deps.GatewayServiceToken == "" || auth.GatewayInternalBearerMatches(r.Header, h.deps.GatewayServiceToken) == auth.BearerKindNone {
		writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "Unauthorized")
		return
	}
	if h.deps.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Plans service unavailable")
		return
	}
	if !strings.HasPrefix(r.URL.Path, PlansPrefix) {
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
		return
	}

	route := strings.TrimPrefix(r.URL.Path, PlansPrefix)
	if !h.noteSignIns(w, r, route) {
		return
	}
	switch route {
	case "catalog":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		h.handleCatalog(w, r)
	case "me":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		accountID, ok := parseAccountIDHeader(w, r)
		if !ok {
			return
		}
		h.handleMe(w, r, accountID)
	case "subscribe":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		accountID, ok := parseAccountIDHeader(w, r)
		if !ok {
			return
		}
		h.handleSubscribe(w, r, accountID)
	case "cancel":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		accountID, ok := parseAccountIDHeader(w, r)
		if !ok {
			return
		}
		h.handleCancel(w, r, accountID)
	default:
		if sub, ok := strings.CutPrefix(route, "unlimited/"); ok {
			h.serveUnlimited(w, r, sub)
			return
		}
		if sub, ok := strings.CutPrefix(route, "pass/"); ok {
			h.servePass(w, r, sub)
			return
		}
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
	}
}

// noteSignIns records the sign-ins sent with the request, before any check of
// the account (SPEC-005 §2.1k). Purchase/extension routes fail closed with 503
// when the header is duplicated, malformed, or cannot be checked; read routes
// only log, and cancel/management routes are skipped so cancelling is never
// affected. It writes the refusal itself when it returns false.
func (h *Handler) noteSignIns(w http.ResponseWriter, r *http.Request, route string) bool {
	failClosed := false
	switch route {
	case "subscribe", "unlimited/checkout", "unlimited/resume", "unlimited/seats", "unlimited/activate", "pass/checkout":
		failClosed = true
	case "me", "pass/status", "pass/reputation":
	default:
		return true
	}
	vals := r.Header.Values(prepaid.SignInHashesHeader)
	if len(vals) == 0 {
		return true
	}
	if len(vals) > 1 {
		h.deps.Logger.Warn().Str("route", route).Int("count", len(vals)).Msg("duplicate sign-in hashes headers on plan request")
		if failClosed {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Plans service unavailable")
			return false
		}
		return true
	}
	raw := vals[0]
	if raw == "" {
		return true
	}
	accountID, ok := parseAccountIDHeader(w, r)
	if !ok {
		return false
	}
	if err := h.deps.Store.NoteSubscriptionSignIns(r.Context(), accountID, raw, h.deps.Now()); err != nil {
		h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Msg("sign-ins of a plan request not checked")
		if failClosed {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Plans service unavailable")
			return false
		}
	}
	return true
}

func parseAccountIDHeader(w http.ResponseWriter, r *http.Request) (string, bool) {
	accts := r.Header.Values(AccountIDHeader)
	if len(accts) != 1 || !accountIDPattern.MatchString(accts[0]) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_account", "Invalid account")
		return "", false
	}
	return accts[0], true
}

func (h *Handler) handleCatalog(w http.ResponseWriter, r *http.Request) {
	unlimited, err := h.deps.Store.UnlimitedPlanCatalogEntry(r.Context(), h.deps.Now())
	if err != nil {
		// The deposit plans are static, so a failed subscriber count must not
		// take them down. Report the Unlimited Plan as sold out until the count
		// can be read again; subscribe re-checks the cap authoritatively.
		h.deps.Logger.Warn().Err(err).Msg("unlimited plan catalog lookup failed; reporting sold out")
		unlimited = billing.UnlimitedPlanStaticEntry()
		unlimited.SoldOut = true
	}
	body := map[string]any{
		"plans":     billing.PlanCatalog(),
		"unlimited": unlimited,
	}
	if member := h.deps.Store.MemberTiersCatalog(); member != nil {
		body["member_tiers"] = member
	}
	passEntry, passErr := h.deps.Store.PassPlanCatalogEntry(r.Context(), h.deps.Now())
	if passErr != nil {
		h.deps.Logger.Warn().Err(passErr).Msg("pass plan catalog lookup failed; reporting sold out")
		passEntry = h.deps.Store.PassPlanCatalogStaticEntry()
	}
	body["pass"] = passEntry
	writeJSON(w, http.StatusOK, body)
}

func (h *Handler) handleMe(w http.ResponseWriter, r *http.Request, accountID string) {
	now := h.deps.Now()
	summary, err := h.deps.Store.GetPlanAccountSummary(r.Context(), accountID, now)
	if err != nil {
		h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Msg("plans summary lookup failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "plans_unavailable", "Could not load plan summary")
		return
	}
	verifiedVals := r.Header.Values(AccountVerifiedHeader)
	accountVerified := len(verifiedVals) == 1 && strings.EqualFold(strings.TrimSpace(verifiedVals[0]), "true")
	fa, err := h.deps.Store.GetFreeAccessAccountSummary(r.Context(), accountID, accountVerified, now)
	if err != nil {
		// free_access is additive (omitempty); degrade gracefully so a transient
		// lookup error never breaks the core /v1/plans/me response.
		h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Msg("free access summary lookup failed; omitting free_access")
	} else {
		summary.FreeAccess = &fa
	}
	writeJSON(w, http.StatusOK, summary)
}

func (h *Handler) handleSubscribe(w http.ResponseWriter, r *http.Request, accountID string) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	var req struct {
		Tier      string `json:"tier"`
		AutoRenew *bool  `json:"auto_renew,omitempty"`
		// Agents picks the Unlimited Plan agent count (1 to 5); omitted means
		// 1 for a new subscription and the current count for a renewal.
		Agents *int `json:"agents,omitempty"`
	}
	if err := decodeJSON(r.Body, &req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body")
		return
	}
	autoRenew := false
	if req.AutoRenew != nil {
		autoRenew = *req.AutoRenew
	}
	idempotencyKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	now := h.deps.Now()
	if strings.EqualFold(strings.TrimSpace(req.Tier), billing.UnlimitedTier) {
		agents := 0
		if req.Agents != nil {
			agents = *req.Agents
			if agents < 1 || agents > billing.UnlimitedMaxAgents {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_agents", fmt.Sprintf("agents must be between 1 and %d", billing.UnlimitedMaxAgents))
				return
			}
		}
		h.handleSubscribeUnlimited(w, r, accountID, agents, autoRenew, idempotencyKey, now)
		return
	}
	if req.Agents != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_agents", "agents applies only to the Unlimited plan")
		return
	}
	if _, deposit := billing.PlanSpecByTier(req.Tier); deposit && h.deps.Store.MemberTiersEnabled() {
		// Member tiers replace the deposit plans: a tier follows from paid
		// deposits, with nothing to buy. Plans bought before the switch keep
		// their rates until they end.
		writeError(w, http.StatusGone, "invalid_request_error", "plans_replaced_by_member_tiers", "Malibu Plans are now member tiers: deposit at https://malibu.tech/console/balance/ and your tier follows from your deposits in the last 30 days")
		return
	}
	if _, err := h.deps.Store.SubscribePlanWithIdempotency(r.Context(), accountID, req.Tier, autoRenew, idempotencyKey, now); err != nil {
		if writePlanRefusal(w, err) {
			return
		}
		switch {
		case errors.Is(err, billing.ErrPlanInvalidTier), errors.Is(err, billing.ErrPlanInvalidInput):
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_plan_tier", err.Error())
		case errors.Is(err, billing.ErrPlanInsufficientDeposit):
			writeError(w, http.StatusPaymentRequired, "insufficient_balance", "insufficient_deposit", "Insufficient available prepaid balance to activate this plan: top up via Stripe card, Base USDC, or Tron USDT at https://malibu.tech/console/balance/")
		case errors.Is(err, billing.ErrPlanAlreadyActive):
			writeError(w, http.StatusConflict, "invalid_request_error", "plan_already_active", "This plan tier is already active")
		case errors.Is(err, billing.ErrPlanDowngradeNotAllowed):
			writeError(w, http.StatusConflict, "invalid_request_error", "plan_downgrade_not_allowed", "Cannot downgrade while a higher plan tier is active")
		case errors.Is(err, billing.ErrPlanIdempotencyConflict):
			writeError(w, http.StatusConflict, "invalid_request_error", "plan_idempotency_conflict", "Idempotency-Key was already used with different plan parameters")
		default:
			h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Str("tier", req.Tier).Msg("plans subscribe failed")
			writeError(w, http.StatusServiceUnavailable, "server_error", "plans_subscribe_failed", "Could not activate plan")
		}
		return
	}
	summary, err := h.deps.Store.GetPlanAccountSummary(r.Context(), accountID, now)
	if err != nil {
		h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Msg("plans summary after subscribe failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "plans_unavailable", "Could not load plan summary")
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

// handleSubscribeUnlimited charges one Unlimited Plan period. V1 has
// no automatic renewal, so auto_renew: true is refused.
func (h *Handler) handleSubscribeUnlimited(w http.ResponseWriter, r *http.Request, accountID string, agents int, autoRenew bool, idempotencyKey string, now time.Time) {
	if autoRenew {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "auto_renew_unsupported", "The Unlimited plan does not renew automatically; renew it within 7 days of the end of the period")
		return
	}
	if _, err := h.deps.Store.SubscribeUnlimitedAgents(r.Context(), accountID, agents, idempotencyKey, now); err != nil {
		if writePlanRefusal(w, err) {
			return
		}
		switch {
		case errors.Is(err, billing.ErrPlanInvalidInput):
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_plan_tier", err.Error())
		case errors.Is(err, billing.ErrPlanInsufficientDeposit):
			writeError(w, http.StatusPaymentRequired, "insufficient_balance", "insufficient_deposit", "Insufficient available prepaid balance to activate the Unlimited plan: top up via Stripe card, Base USDC, or Tron USDT at https://malibu.tech/console/balance/")
		case errors.Is(err, billing.ErrPlanIdempotencyConflict):
			writeError(w, http.StatusConflict, "invalid_request_error", "plan_idempotency_conflict", "Idempotency-Key was already used with different plan parameters")
		case errors.Is(err, billing.ErrUnlimitedNotRenewableYet):
			writeError(w, http.StatusConflict, "invalid_request_error", "plan_already_active", "The Unlimited plan is already active; it can be renewed within 7 days of the end of the period")
		case errors.Is(err, billing.ErrUnlimitedStripeSubscriptionActive):
			writeError(w, http.StatusConflict, "invalid_request_error", "plan_already_active", "A card subscription for the Unlimited plan is already active")
		case errors.Is(err, billing.ErrUnlimitedSalesClosed):
			writeError(w, http.StatusServiceUnavailable, "server_error", "plan_sales_closed", "Unlimited plan sales are paused")
		case errors.Is(err, billing.ErrUnlimitedSoldOut):
			writeError(w, http.StatusConflict, "invalid_request_error", "plan_sold_out", "The Unlimited plan is at capacity; try again later")
		default:
			h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Msg("unlimited plan subscribe failed")
			writeError(w, http.StatusServiceUnavailable, "server_error", "plans_subscribe_failed", "Could not activate plan")
		}
		return
	}
	summary, err := h.deps.Store.GetPlanAccountSummary(r.Context(), accountID, now)
	if err != nil {
		h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Msg("plans summary after subscribe failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "plans_unavailable", "Could not load plan summary")
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

func (h *Handler) handleCancel(w http.ResponseWriter, r *http.Request, accountID string) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	if err := decodeEmptyOrEmptyObject(r.Body); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body")
		return
	}
	now := h.deps.Now()
	if _, err := h.deps.Store.CancelPlanAutoRenew(r.Context(), accountID, now); err != nil {
		switch {
		case errors.Is(err, billing.ErrPlanNotFound):
			writeError(w, http.StatusNotFound, "invalid_request_error", "plan_not_found", "No active plan subscription")
		case errors.Is(err, billing.ErrPlanInvalidInput):
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_account", "Invalid account")
		default:
			h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Msg("plans cancel failed")
			writeError(w, http.StatusServiceUnavailable, "server_error", "plans_cancel_failed", "Could not cancel plan auto-renewal")
		}
		return
	}
	summary, err := h.deps.Store.GetPlanAccountSummary(r.Context(), accountID, now)
	if err != nil {
		h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Msg("plans summary after cancel failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "plans_unavailable", "Could not load plan summary")
		return
	}
	writeJSON(w, http.StatusOK, summary)
}

func decodeJSON(body io.Reader, dst any) error {
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("trailing JSON content")
	}
	return nil
}

func decodeEmptyOrEmptyObject(body io.Reader) error {
	raw, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	if trimmed[0] != '{' {
		return errors.New("expected empty JSON object")
	}
	var empty struct{}
	return decodeJSON(bytes.NewReader(trimmed), &empty)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, typ, code, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]string{
			"type":    typ,
			"code":    code,
			"message": message,
		},
	})
}
