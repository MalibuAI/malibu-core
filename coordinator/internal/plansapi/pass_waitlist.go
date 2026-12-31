package plansapi

import (
	"net/http"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/prepaid"
)

// PassWaitlistNoticesPath mounts the read-only internal query the gateway uses
// to email people on the Pass waitlist.
const PassWaitlistNoticesPath = "/internal/plans/pass-waitlist-notices"

// Headers with which the gateway says what it knows about the account.
const (
	PassEligibleHeader       = "X-Malibu-Pass-Eligible"
	PassAccountCreatedHeader = "X-Malibu-Account-Created"
)

func passWaitlistFacts(r *http.Request) billing.PassWaitlistFacts {
	f := billing.PassWaitlistFacts{Eligible: -1}
	switch r.Header.Get(PassEligibleHeader) {
	case "true":
		f.Eligible = 1
	case "false":
		f.Eligible = 0
	}
	if t, err := time.Parse(time.RFC3339, r.Header.Get(PassAccountCreatedHeader)); err == nil {
		f.AccountCreatedAt = t.UTC()
	}
	return f
}

func (h *Handler) handlePassWaitlistStatus(w http.ResponseWriter, r *http.Request, accountID string) {
	st, err := h.deps.Store.GetPassWaitlistStatus(r.Context(), accountID, passWaitlistFacts(r), h.deps.Now())
	if err != nil {
		h.writePassError(w, accountID, "waitlist_status", err)
		return
	}
	// Emails go to the address of the sign-in first.
	st.EmailMissing = st.EmailMissing && prepaid.BuyerEmailFromHeader(r) == ""
	writeJSON(w, http.StatusOK, st)
}

func (h *Handler) handlePassWaitlist(w http.ResponseWriter, r *http.Request, accountID string) {
	var req struct {
		Tier  string `json:"tier"`
		Email string `json:"email,omitempty"`
	}
	if !decodeUnlimitedBody(w, r, &req) {
		return
	}
	email := strings.TrimSpace(req.Email)
	if email == "" {
		email = prepaid.BuyerEmailFromHeader(r)
	} else if !prepaid.ValidBuyerEmail(email) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "pass_email_invalid", "Enter a valid email address")
		return
	}
	if err := h.deps.Store.JoinPassWaitlist(r.Context(), accountID, req.Tier, email, passWaitlistFacts(r), h.deps.Now()); err != nil {
		h.writePassError(w, accountID, "waitlist", err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"joined": true, "tier": strings.ToLower(strings.TrimSpace(req.Tier))})
}

// NewPassWaitlistNoticesHandler serves GET /internal/plans/pass-waitlist-notices
// behind internal gateway bearer auth.
func NewPassWaitlistNoticesHandler(deps UnlimitedNudgeDeps) http.Handler {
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
		kind := q.Get("kind")
		if !okLimit || limit < 1 || limit > maxNudgeLimit || !okAfter || afterID < 0 || (kind != "sale" && kind != "other" && kind != "check") {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_query", "kind must be sale, other or check, limit 1-500 and after_id non-negative")
			return
		}
		var notices []billing.PassWaitlistNotice
		var err error
		if kind == "check" {
			notices, err = deps.Store.ListPassWaitlistUnchecked(r.Context(), afterID, limit)
		} else {
			notices, err = deps.Store.ListPassWaitlistNotices(r.Context(), kind == "sale", afterID, limit, deps.Now().UTC())
		}
		if err != nil {
			deps.Logger.Warn().Err(err).Msg("pass waitlist notices query failed")
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Could not query Pass waitlist notices")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "notices": notices})
	})
}
