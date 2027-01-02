package plansapi

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/rs/zerolog"
)

const (
	maxWholesaleQueryBytes  = 8192
	maxWholesaleQueryTokens = 200
)

// AdminPartnersPath is the operator-only resale partner API,
// on the provider surface next to /admin/plans/*:
//
//	GET   /admin/partners                       list
//	POST  /admin/partners                       create
//	GET   /admin/partners/channel               read-only channel rollup
//	PATCH /admin/partners/{code}                change terms
//	GET   /admin/partners/{code}/statement      funnel + monthly share
//	POST  /admin/partners/{code}/reconcile      attribute new accounts now (all partners)
//	POST  /admin/partners/{code}/payouts        record a manual payout
//	GET   /admin/partners/applications          list applications (?status=&before=)
//	POST  /admin/partners/applications/{id}/approve  create the partner on the agreed terms
//	POST  /admin/partners/applications/{id}/reject   turn the application down
const AdminPartnersPath = "/admin/partners"

// PartnersAdminDeps injects coordinator dependencies.
type PartnersAdminDeps struct {
	OperatorKey       string
	Store             *billing.Store
	PayableAfterDays  int
	WholesaleAccounts []billing.PartnerWholesaleAccountSpec
	Logger            zerolog.Logger
	Now               func() time.Time
}

// PartnersAdminHandler serves AdminPartnersPath.
type PartnersAdminHandler struct {
	deps PartnersAdminDeps
}

// NewPartnersAdminHandler constructs the operator partner handler.
func NewPartnersAdminHandler(deps PartnersAdminDeps) *PartnersAdminHandler {
	if deps.Now == nil {
		deps.Now = func() time.Time { return time.Now().UTC() }
	}
	return &PartnersAdminHandler{deps: deps}
}

func (h *PartnersAdminHandler) now() time.Time {
	if h.deps.Now != nil {
		return h.deps.Now()
	}
	return time.Now().UTC()
}

type partnerCreateRequest struct {
	Code                string `json:"code"`
	AccountID           string `json:"account_id"`
	UnlimitedShareBps   *int   `json:"unlimited_share_bps"`
	AttributionTermDays *int   `json:"attribution_term_days"`
	Enabled             *bool  `json:"enabled"`
	Notes               string `json:"notes"`
}

type partnerUpdateRequest struct {
	UnlimitedShareBps   *int    `json:"unlimited_share_bps"`
	AttributionTermDays *int    `json:"attribution_term_days"`
	Enabled             *bool   `json:"enabled"`
	Notes               *string `json:"notes"`
}

type partnerPayoutRequest struct {
	Month       string `json:"month"`
	AmountCents int64  `json:"amount_cents"`
	Reference   string `json:"reference"`
}

func (h *PartnersAdminHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.TrimSpace(h.deps.OperatorKey) == "" || !auth.OperatorOnlyBearerMatches(r.Header, h.deps.OperatorKey) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "operator bearer token required")
		return
	}
	if h.deps.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "partners_unavailable", "Partners service unavailable")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, AdminPartnersPath)
	if rest == r.URL.Path || (rest != "" && rest[0] != '/') {
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
		return
	}
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	if len(parts) == 1 && parts[0] == "" {
		parts = nil
	}
	first := ""
	if len(parts) > 0 {
		first = strings.ToLower(strings.TrimSpace(parts[0]))
	}
	switch {
	case len(parts) == 0 && r.Method == http.MethodGet:
		h.list(w, r)
	case len(parts) == 0 && r.Method == http.MethodPost:
		h.create(w, r)
	// "channel" is a reserved GET-only route segment (rejected for new partners in
	// billing.NormalizePartnerCode); operators must ensure no legacy partner row uses it.
	case len(parts) == 1 && first == "channel" && r.Method == http.MethodGet:
		h.channel(w, r)
	case len(parts) == 1 && first == "channel":
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	case len(parts) >= 2 && first == "channel":
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
	// "applications" is reserved like "channel".
	case first == "applications":
		h.serveApplications(w, r, parts[1:])
	case len(parts) == 1 && r.Method == http.MethodPatch:
		h.update(w, r, parts[0])
	case len(parts) == 2 && parts[1] == "statement" && r.Method == http.MethodGet:
		h.statement(w, r, parts[0])
	case len(parts) == 2 && parts[1] == "reconcile" && r.Method == http.MethodPost:
		h.reconcile(w, r, parts[0])
	case len(parts) == 2 && parts[1] == "payouts" && r.Method == http.MethodPost:
		h.payout(w, r, parts[0])
	case len(parts) <= 2:
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	default:
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
	}
}

func (h *PartnersAdminHandler) decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	if err := decodeJSON(r.Body, dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body")
		return false
	}
	return true
}

func (h *PartnersAdminHandler) fail(w http.ResponseWriter, err error, op string) {
	switch {
	case errors.Is(err, billing.ErrPartnerInvalid):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_partner",
			"Invalid partner input: code 3-32 of [a-z0-9_-] (not a generated mb<hex> code), share 0-5000 bps, term 1-1095 days, notes up to 500 chars, month YYYY-MM, reference 1-128 safe chars")
	case errors.Is(err, billing.ErrPartnerAccountClosed):
		writeError(w, http.StatusConflict, "invalid_request_error", "account_closed", "That account is closed")
	case errors.Is(err, billing.ErrPartnerApplicationInvalid):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_application",
			"Invalid application input: decided_by 1-64 of [A-Za-z0-9 _.@-], note up to 500 chars, status accepted|in_review|approved|rejected, before a positive id")
	case errors.Is(err, billing.ErrPartnerApplicationNotFound):
		writeError(w, http.StatusNotFound, "invalid_request_error", "application_not_found", "Application not found")
	case errors.Is(err, billing.ErrPartnerApplicationDecided):
		writeError(w, http.StatusConflict, "invalid_request_error", "application_not_in_review", "That application is not in review, or was already decided differently")
	case errors.Is(err, billing.ErrPartnerNotFound):
		writeError(w, http.StatusNotFound, "invalid_request_error", "partner_not_found", "Partner not found")
	case errors.Is(err, billing.ErrPartnerExists):
		writeError(w, http.StatusConflict, "invalid_request_error", "partner_exists", "That code or account already has a partner record")
	case errors.Is(err, billing.ErrPartnerCodeTaken):
		writeError(w, http.StatusConflict, "invalid_request_error", "partner_code_taken", "That code is another account's referral code")
	case errors.Is(err, billing.ErrPartnerHasVanityCode):
		writeError(w, http.StatusConflict, "invalid_request_error", "partner_has_vanity_code", "That account already hands out a different vanity referral code")
	case errors.Is(err, billing.ErrPartnerDisabled):
		writeError(w, http.StatusConflict, "invalid_request_error", "partner_disabled", "Partner is disabled; enable it before recording a payout")
	case errors.Is(err, billing.ErrPartnerPayoutExists):
		writeError(w, http.StatusConflict, "invalid_request_error", "payout_exists", "A payout for that month is already recorded")
	case errors.Is(err, billing.ErrPartnerNotPayable):
		writeError(w, http.StatusConflict, "invalid_request_error", "not_payable", "That month is not payable yet, or the amount is not its net share (capped at the balance due)")
	default:
		h.deps.Logger.Warn().Err(err).Str("op", op).Msg("partner admin request failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "partners_failed", "Partner request failed")
	}
}

func (h *PartnersAdminHandler) list(w http.ResponseWriter, r *http.Request) {
	ps, err := h.deps.Store.ListPartners(r.Context())
	if err != nil {
		h.fail(w, err, "list")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"partners": ps})
}

func (h *PartnersAdminHandler) channel(w http.ResponseWriter, r *http.Request) {
	if _, err := h.deps.Store.GetPartner(r.Context(), "channel"); err == nil {
		writeError(w, http.StatusConflict, "invalid_request_error", "partner_code_conflict", "Legacy partner row uses reserved code 'channel'; migrate it before using /admin/partners/channel")
		return
	} else if !errors.Is(err, billing.ErrPartnerNotFound) {
		h.fail(w, err, "channel")
		return
	}
	if len(r.URL.RawQuery) > maxWholesaleQueryBytes {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_wholesale_account", "Invalid wholesale_accounts query parameter")
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_wholesale_account", "Invalid wholesale_accounts query parameter")
		return
	}
	merged := make([]billing.PartnerWholesaleAccountSpec, 0, min(len(h.deps.WholesaleAccounts), billing.PartnerChannelMaxWholesaleAccounts))
	seen := make(map[string]struct{}, min(len(h.deps.WholesaleAccounts), billing.PartnerChannelMaxWholesaleAccounts))
	for _, spec := range h.deps.WholesaleAccounts {
		id := strings.TrimSpace(spec.AccountID)
		if _, dup := seen[id]; dup {
			continue
		}
		spec.AccountID = id
		seen[id] = struct{}{}
		merged = append(merged, spec)
	}
	if len(merged) > billing.PartnerChannelMaxWholesaleAccounts {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_wholesale_account", "Too many wholesale_accounts (max 50)")
		return
	}
	if rawVals, ok := q["wholesale_accounts"]; ok {
		tokens := 0
		for _, raw := range rawVals {
			if raw == "" {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_wholesale_account", "Invalid wholesale_accounts query parameter")
				return
			}
			rem := raw
			for {
				tok, rest, more := strings.Cut(rem, ",")
				tok = strings.TrimSpace(tok)
				tokens++
				if tokens > maxWholesaleQueryTokens || tok == "" || !billing.ValidateWholesaleAccountID(tok) {
					writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_wholesale_account", "Invalid wholesale_accounts query parameter")
					return
				}
				if _, dup := seen[tok]; !dup {
					if len(merged) >= billing.PartnerChannelMaxWholesaleAccounts {
						writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_wholesale_account", "Too many wholesale_accounts (max 50)")
						return
					}
					seen[tok] = struct{}{}
					merged = append(merged, billing.PartnerWholesaleAccountSpec{AccountID: tok})
				}
				if !more {
					break
				}
				rem = rest
			}
		}
	}
	overview, err := h.deps.Store.PartnerChannelSummary(r.Context(), merged, h.now())
	if err != nil {
		if errors.Is(err, billing.ErrPartnerChannelInvalidWholesale) {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_wholesale_account", "Invalid wholesale_accounts configuration or query parameter")
			return
		}
		h.fail(w, err, "channel")
		return
	}
	writeJSON(w, http.StatusOK, overview)
}

func (h *PartnersAdminHandler) create(w http.ResponseWriter, r *http.Request) {
	var req partnerCreateRequest
	if !h.decode(w, r, &req) {
		return
	}
	if req.UnlimitedShareBps == nil || req.AttributionTermDays == nil {
		h.fail(w, billing.ErrPartnerInvalid, "create")
		return
	}
	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	p, err := h.deps.Store.CreatePartner(r.Context(), billing.Partner{
		Code: req.Code, AccountID: req.AccountID, UnlimitedShareBps: *req.UnlimitedShareBps,
		AttributionTermDays: *req.AttributionTermDays, Enabled: enabled, Notes: req.Notes,
	}, h.now())
	if err != nil {
		h.fail(w, err, "create")
		return
	}
	h.deps.Logger.Info().Str("partner", p.Code).Str("account_id", p.AccountID).Int("share_bps", p.UnlimitedShareBps).Msg("partner created by operator")
	writeJSON(w, http.StatusCreated, p)
}

func (h *PartnersAdminHandler) update(w http.ResponseWriter, r *http.Request, code string) {
	var req partnerUpdateRequest
	if !h.decode(w, r, &req) {
		return
	}
	p, err := h.deps.Store.UpdatePartner(r.Context(), code, billing.PartnerUpdate{
		UnlimitedShareBps: req.UnlimitedShareBps, AttributionTermDays: req.AttributionTermDays, Enabled: req.Enabled, Notes: req.Notes,
	}, h.now())
	if err != nil {
		h.fail(w, err, "update")
		return
	}
	h.deps.Logger.Info().Str("partner", p.Code).Int("share_bps", p.UnlimitedShareBps).Bool("enabled", p.Enabled).Msg("partner updated by operator")
	writeJSON(w, http.StatusOK, p)
}

func (h *PartnersAdminHandler) statement(w http.ResponseWriter, r *http.Request, code string) {
	st, err := h.deps.Store.PartnerStatementFor(r.Context(), code, h.deps.PayableAfterDays, h.now())
	if err != nil {
		h.fail(w, err, "statement")
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (h *PartnersAdminHandler) reconcile(w http.ResponseWriter, r *http.Request, code string) {
	if _, err := h.deps.Store.GetPartner(r.Context(), code); err != nil {
		h.fail(w, err, "reconcile")
		return
	}
	res, err := h.deps.Store.ReconcilePartnerAttributions(r.Context(), h.now())
	if err != nil {
		h.fail(w, err, "reconcile")
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (h *PartnersAdminHandler) payout(w http.ResponseWriter, r *http.Request, code string) {
	var req partnerPayoutRequest
	if !h.decode(w, r, &req) {
		return
	}
	st, err := h.deps.Store.RecordPartnerPayout(r.Context(), code, req.Month, req.AmountCents, req.Reference, h.deps.PayableAfterDays, h.now())
	if err != nil {
		h.fail(w, err, "payout")
		return
	}
	h.deps.Logger.Info().Str("partner", st.Partner.Code).Str("month", req.Month).Int64("amount_cents", req.AmountCents).Msg("partner payout recorded by operator")
	writeJSON(w, http.StatusOK, st)
}
