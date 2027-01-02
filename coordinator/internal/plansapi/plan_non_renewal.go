package plansapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/prepaid"
)

// Operator-only routes on the provider surface for subscription refusals
// (SPEC-005 §2.1j, §2.1k). "plan" is always required: "pass" (Pass and Pass
// Plus), "unlimited" or "all". Refusing one plan leaves the other available.
//
//	GET  /admin/accounts/subscription-refusal               active refusals of all accounts
//	GET  /admin/accounts/subscription-refusal?account_id=X  one account's plans and history
//	POST /admin/accounts/subscription-refusal               {"account_id", "plan", "mode", "note"}
//	POST /admin/accounts/subscription-refusal/clear         {"account_id", "plan", "note"}
//	POST /admin/accounts/subscription-refusal/match-release {"account_id", "note"}
//
// "mode" ("period_end" or "now") belongs to plan "all" and is required there.
// The last route lifts what refusals of other accounts do to this account.
const (
	AdminSubscriptionRefusalPath      = "/admin/accounts/subscription-refusal"
	AdminSubscriptionRefusalClearPath = "/admin/accounts/subscription-refusal/clear"
	AdminSubscriptionRefusalMatchPath = "/admin/accounts/subscription-refusal/match-release"
)

// PlanNonRenewalNoticesPath mounts the read-only internal query the gateway
// uses to email customers whose plan is not renewed.
const PlanNonRenewalNoticesPath = "/internal/plans/non-renewal-notices"

// PlanRenewalLocker stops plans in the ledger and in Stripe (implemented by
// prepaid.Service).
type PlanRenewalLocker interface {
	LockPlanRenewal(ctx context.Context, accountID, plan, note string) (changed bool, err error)
	BanSubscriptions(ctx context.Context, accountID, mode, note string) (changed bool, err error)
	UndoPassNonstopNonRenewal(ctx context.Context, accountID string, exemptUntil time.Time, note string) (changed bool, err error)
}

// PlanNonRenewalHandler serves the subscription refusal routes.
type PlanNonRenewalHandler struct {
	deps AdminDeps
}

// NewPlanNonRenewalHandler constructs the subscription refusal handler.
func NewPlanNonRenewalHandler(deps AdminDeps) *PlanNonRenewalHandler {
	if deps.Now == nil {
		deps.Now = func() time.Time { return time.Now().UTC() }
	}
	return &PlanNonRenewalHandler{deps: deps}
}

// planStopRequest is the body of every POST here. A field that the route does
// not take is refused. Optional fields use json.RawMessage so an explicit JSON
// null is rejected instead of being treated as omitted.
type planStopRequest struct {
	AccountID string          `json:"account_id"`
	Note      string          `json:"note"`
	Plan      json.RawMessage `json:"plan"`
	Mode      json.RawMessage `json:"mode"`
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func decodeOptionalString(raw json.RawMessage) (val string, present, ok bool) {
	if len(raw) == 0 {
		return "", false, true
	}
	if isJSONNull(raw) {
		return "", true, false
	}
	if err := json.Unmarshal(raw, &val); err != nil {
		return "", true, false
	}
	return val, true, true
}

func (h *PlanNonRenewalHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(h.deps.OperatorKey) == "" || !auth.OperatorOnlyBearerMatches(r.Header, h.deps.OperatorKey) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "operator bearer token required")
		return
	}
	path := r.URL.Path
	set := path == AdminSubscriptionRefusalPath
	if !set && path != AdminSubscriptionRefusalClearPath && path != AdminSubscriptionRefusalMatchPath {
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
		return
	}
	if r.Method != http.MethodPost && (!set || r.Method != http.MethodGet) {
		allow := http.MethodPost
		if set {
			allow = "GET, POST"
		}
		w.Header().Set("Allow", allow)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if h.deps.Store == nil || (set && r.Method == http.MethodPost && h.deps.RenewalLocker == nil) {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "subscription_refusal_unavailable", "Subscription refusal is unavailable")
		return
	}
	if r.Method == http.MethodGet {
		h.get(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	var req planStopRequest
	if err := decodeJSON(r.Body, &req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body")
		return
	}
	if !accountIDPattern.MatchString(req.AccountID) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_account", "Invalid account")
		return
	}
	needsPlan := path != AdminSubscriptionRefusalMatchPath
	plan, hasPlan, planOK := decodeOptionalString(req.Plan)
	all := plan == billing.PlanRefusalAll
	if !planOK || needsPlan != hasPlan || (needsPlan && !all && !billing.ValidRenewalLockPlan(plan)) {
		msg := `plan is required: "pass" (Pass and Pass Plus), "unlimited" or "all"`
		if !needsPlan {
			msg = "plan does not apply to a match release"
		}
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_plan", msg)
		return
	}
	needsMode := set && all
	mode, hasMode, modeOK := decodeOptionalString(req.Mode)
	if !modeOK || needsMode != hasMode || (needsMode && mode != billing.RenewalLockModePeriodEnd && mode != billing.RenewalLockModeNow) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_mode", `mode must be "period_end" or "now" to refuse plan "all", and left out otherwise: one plan always stops at the end of its period`)
		return
	}
	if !billing.ValidRenewalLockNote(req.Note) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_note", "note is required: 1 to 500 characters without control characters")
		return
	}
	var changed bool
	var err error
	now := h.deps.Now()
	switch {
	case set && all:
		changed, err = h.deps.RenewalLocker.BanSubscriptions(r.Context(), req.AccountID, mode, req.Note)
	case set:
		changed, err = h.deps.RenewalLocker.LockPlanRenewal(r.Context(), req.AccountID, plan, req.Note)
	case path == AdminSubscriptionRefusalMatchPath:
		changed, err = h.deps.Store.ReleaseSubscriptionMatches(r.Context(), req.AccountID, req.Note, now)
	case all:
		changed, err = h.deps.Store.UnbanSubscriptions(r.Context(), req.AccountID, req.Note, now)
	default:
		changed, err = h.deps.Store.UnlockPlanRenewal(r.Context(), req.AccountID, plan, req.Note, now)
	}
	h.deps.Logger.Warn().Err(err).Str("account_id", req.AccountID).Str("path", path).Str("plan", plan).Str("mode", mode).Bool("changed", changed).Msg("subscription refusal request")
	switch {
	case err == nil:
	case errors.Is(err, billing.ErrPlanInvalidInput):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_note", "note is required: 1 to 500 characters without control characters")
		return
	case errors.Is(err, prepaid.ErrRenewalLockStoreUnavailable):
		h.unavailable(w, err, req.AccountID)
		return
	case errors.Is(err, billing.ErrAllSubscriptionsRefused):
		msg := `All subscriptions are refused for this account, so one plan cannot be allowed by itself. Nothing was changed. Clear plan "all" first, then refuse the plan that should stay refused`
		if set {
			msg = `All subscriptions are refused for this account already, this plan included. Nothing was changed. To refuse only this plan, clear plan "all" first`
		}
		writeError(w, http.StatusConflict, "invalid_request_error", "all_subscriptions_refused", msg)
		return
	case errors.Is(err, billing.ErrUnlimitedRevocationDisabled):
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "revocation_disabled", "Unlimited plan revocation is disabled (unlimited_plan.revocation_enabled), so a running Unlimited Plan cannot end at once and the refusal may not be recorded; check the account's state, or use mode period_end")
		return
	case errors.Is(err, prepaid.ErrStripeUpstream), errors.Is(err, prepaid.ErrUnlimitedCardUnavailable), errors.Is(err, prepaid.ErrPassCardUnavailable):
		writeError(w, http.StatusBadGateway, "api_error", "stripe_upstream_error", "The refusal is saved, but the work in Stripe did not finish, so a plan may still renew or a started purchase may still be open. Send the same request again, which is safe, until it succeeds; then check renewal_off")
		return
	default:
		h.unavailable(w, err, req.AccountID)
		return
	}
	st, err := h.deps.Store.RenewalLockStatusFor(r.Context(), req.AccountID, h.deps.Now())
	if err != nil {
		h.unavailable(w, err, req.AccountID)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Changed bool `json:"changed"`
		refusalState
	}{changed, newRefusalState(st)})
}

// refusalState is the account's state, with a warning about an ID that is
// probably mistyped.
type refusalState struct {
	Warning string `json:"warning,omitempty"`
	billing.RenewalLockStatus
}

func newRefusalState(st billing.RenewalLockStatus) refusalState {
	out := refusalState{RenewalLockStatus: st}
	if !st.AccountKnown {
		out.Warning = "The ledger has no records of this account ID. Check it for a typing mistake; only a customer who never paid or used a plan has none"
	}
	return out
}

func (h *PlanNonRenewalHandler) get(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if !q.Has("account_id") {
		list, err := h.deps.Store.ActiveSubscriptionRefusals(r.Context())
		if err != nil {
			h.unavailable(w, err, "")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"refusals": list})
		return
	}
	accountID := q.Get("account_id")
	if !accountIDPattern.MatchString(accountID) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_account", "Invalid account")
		return
	}
	st, err := h.deps.Store.RenewalLockStatusFor(r.Context(), accountID, h.deps.Now())
	if err != nil {
		h.unavailable(w, err, accountID)
		return
	}
	writeJSON(w, http.StatusOK, newRefusalState(st))
}

func (h *PlanNonRenewalHandler) unavailable(w http.ResponseWriter, err error, accountID string) {
	h.deps.Logger.Warn().Err(err).Str("account_id", accountID).Msg("subscription refusal request failed")
	writeError(w, http.StatusServiceUnavailable, "server_error", "subscription_refusal_failed", "Could not finish the request; check the account's state before you repeat it")
}

// NewPlanNonRenewalNoticesHandler serves GET /internal/plans/non-renewal-notices
// behind internal gateway bearer auth. It returns ids, plan names and times
// only, never the operator's note.
func NewPlanNonRenewalNoticesHandler(deps UnlimitedNudgeDeps) http.Handler {
	if deps.Now == nil {
		deps.Now = func() time.Time { return time.Now().UTC() }
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if deps.GatewayServiceToken == "" || auth.GatewayInternalBearerMatches(r.Header, deps.GatewayServiceToken) == auth.BearerKindNone {
			writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "Unauthorized")
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		if deps.Store == nil {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Plans service unavailable")
			return
		}
		q := r.URL.Query()
		limit, okLimit := parseIntQueryParam(q.Get("limit"), defaultNudgeLimit)
		afterID, okAfter := parseInt64QueryParam(q.Get("after_id"), 0)
		if !okLimit || limit < 1 || limit > maxNudgeLimit || !okAfter || afterID < 0 {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_query", "limit must be 1-500 and after_id non-negative")
			return
		}
		notices, err := deps.Store.ListPlanNonRenewalNotices(r.Context(), afterID, limit, deps.Now().UTC())
		if err != nil {
			deps.Logger.Warn().Err(err).Msg("plan non-renewal notices query failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Could not query non-renewal notices")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "notices": notices})
	})
}

// SubscriptionBanSignInsPath mounts NewSubscriptionBanSignInsHandler.
const SubscriptionBanSignInsPath = "/internal/plans/subscription-bans/sign-ins"

// NewSubscriptionBanSignInsHandler serves GET (bans missing sign-ins) and POST
// (hashes for one account). While matching is off GET is empty and nothing is kept.
func NewSubscriptionBanSignInsHandler(deps UnlimitedNudgeDeps) http.Handler {
	if deps.Now == nil {
		deps.Now = func() time.Time { return time.Now().UTC() }
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if deps.GatewayServiceToken == "" || auth.GatewayInternalBearerMatches(r.Header, deps.GatewayServiceToken) == auth.BearerKindNone {
			writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "Unauthorized")
			return
		}
		if deps.Store == nil {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Plans service unavailable")
			return
		}
		var out any
		var err error
		switch r.Method {
		case http.MethodGet:
			q := r.URL.Query()
			beforeID, okBefore := parseInt64QueryParam(q.Get("before_id"), 0)
			if !okBefore || beforeID < 0 {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_query", "before_id must be non-negative")
				return
			}
			var accounts []string
			var nextBeforeID int64
			accounts, nextBeforeID, err = deps.Store.BansWithoutSignInsBefore(r.Context(), beforeID, maxNudgeLimit)
			resp := map[string]any{"account_ids": append([]string{}, accounts...)}
			if nextBeforeID > 0 {
				resp["next_before_id"] = nextBeforeID
			}
			out = resp
		case http.MethodPost:
			accountID, ok := parseAccountIDHeader(w, r)
			if !ok {
				return
			}
			vals := r.Header.Values(prepaid.SignInHashesHeader)
			if len(vals) != 1 {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_sign_ins", "Invalid sign-in hashes")
				return
			}
			raw := vals[0]
			hashes, pErr := billing.ParseSignInHashes(raw)
			if pErr != nil || len(hashes) == 0 {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_sign_ins", "Invalid sign-in hashes")
				return
			}
			err = deps.Store.NoteSubscriptionSignIns(r.Context(), accountID, raw, deps.Now())
			out = map[string]any{"ok": true}
		default:
			w.Header().Set("Allow", "GET, POST")
			writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		if err != nil {
			deps.Logger.Warn().Err(err).Msg("subscription ban sign-ins request failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Could not read or write sign-ins")
			return
		}
		writeJSON(w, http.StatusOK, out)
	})
}

// writePlanRefusal answers a plan that the account may not have, and reports
// whether err was such a refusal.
func writePlanRefusal(w http.ResponseWriter, err error) bool {
	code, msg, refused := billing.PlanRefusal(err)
	if refused {
		writeError(w, http.StatusForbidden, "permission_error", code, msg)
	}
	return refused
}

// writeGrantRefusal is writePlanRefusal for the free periods that an operator or
// support gives. It answers 409 like the other refusals of those routes, which
// the gateway passes on to support staff.
func writeGrantRefusal(w http.ResponseWriter, err error) bool {
	code, _, refused := billing.PlanRefusal(err)
	if refused {
		msg := "Malibu does not renew the Unlimited plan for this account, so no free period can be given until the subscription refusal is cleared"
		if code == billing.SubscriptionsUnavailableCode {
			msg = "Subscriptions are switched off for this account, so no free period can be given until the subscription refusal is cleared or the match released"
		}
		writeError(w, http.StatusConflict, "invalid_request_error", code, msg)
	}
	return refused
}
