package affiliateapi

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/payout"
	"github.com/rs/zerolog"
)

const (
	// AffiliatePrefix mounts internal affiliate endpoints from gateway.
	AffiliatePrefix = "/internal/affiliate/"
	// PayoutAccountPrefix mounts internal Base USDC withdrawal endpoints.
	PayoutAccountPrefix = "/internal/payout-account/"

	AccountIDHeader     = "X-MacProvider-Affiliate-Account-ID"
	GitHubUserIDHeader  = "X-MacProvider-GitHub-User-ID"
	GitHubCreatedHeader = "X-MacProvider-GitHub-Created-At"
	GoogleUserIDHeader  = "X-MacProvider-Google-User-ID"
	WalletChainHeader   = "X-MacProvider-Internal-Wallet-Chain"
	WalletAddressHeader = "X-MacProvider-Internal-Wallet-Address"
)

var (
	accountIDPattern  = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)
	appleChipPattern  = regexp.MustCompile(`^(?:apple\s+m[1-9](?:\s+(?:pro|max|ultra))?|apple\s+silicon|m[1-9](?:\s+(?:pro|max|ultra))?)$`)
	nvidiaChipPattern = regexp.MustCompile(`^(?:(?:nvidia|geforce|tesla|quadro)\b|rtx\s+\d{3,4}\b|(?:h100|h200|b100|b200|a100|a10g|l40s?|v100)\b)`)
	otherVendorRe     = regexp.MustCompile(`\b(?:amd|ryzen|epyc|intel|xeon|core|raspberry|celeron|pentium)\b`)
)

// ProviderHardwareInfo summarizes a node's hardware classification.
type ProviderHardwareInfo struct {
	ProviderID    string
	HardwareClass string // "apple_silicon", "nvidia", "other", "" (offline/unknown)
}

// Deps injects coordinator dependencies into the affiliate & payout-account handlers.
type Deps struct {
	GatewayServiceToken string
	// PayoutAccountCredentials are the gateway credentials
	// /internal/payout-account/* accepts (config.GatewayPayoutRouteTokens).
	// Unset means GatewayServiceToken, as before.
	PayoutAccountCredentials auth.GatewayRouteCredentials
	VerifyingContract        string
	Store                    *billing.Store
	OwnedProviderIDs         func(ctx context.Context, githubUserID int64) ([]string, error)
	ProviderHardware         func(providerID string) (hardwareClass string, known bool)
	PartnersEnabled          bool
	PartnersPayableAfterDays int
	// PartnerApplicationTermsVersion is the partner terms version an applicant
	// must accept. Empty means applications are closed.
	PartnerApplicationTermsVersion string
	Logger                         zerolog.Logger
	Now                            func() time.Time
}

// Handler serves /internal/affiliate/* and /internal/payout-account/*.
type Handler struct {
	deps              Deps
	verifyingContract string
}

// NewHandler constructs an HTTP handler for affiliate and account withdrawal routes.
func NewHandler(deps Deps) *Handler {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	vc := ""
	if raw := strings.TrimSpace(deps.VerifyingContract); raw != "" {
		if canon, err := payout.ParseAndCanonicalizeEIP55(raw); err == nil {
			vc = canon
		}
	}
	return &Handler{deps: deps, verifyingContract: vc}
}

// ClassifyChipHardware strictly classifies an attested chip/GPU identifier to
// "apple_silicon", "nvidia", or "other" using anchored patterns so arbitrary
// self-reported substrings cannot spoof node hardware eligibility (M2).
func ClassifyChipHardware(chip string) string {
	s := strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(chip))), " ")
	if s == "" {
		return ""
	}
	if otherVendorRe.MatchString(s) {
		return "other"
	}
	if nvidiaChipPattern.MatchString(s) {
		return "nvidia"
	}
	if appleChipPattern.MatchString(s) {
		return "apple_silicon"
	}
	return "other"
}

// gatewayAuthorized checks the gateway bearer: the payout-account routes take
// their own credential set, the affiliate routes the general service token.
func (h *Handler) gatewayAuthorized(r *http.Request) bool {
	if strings.HasPrefix(r.URL.Path, PayoutAccountPrefix) {
		creds := h.deps.PayoutAccountCredentials
		if creds.IsZero() {
			creds = auth.GatewayRouteCredentials{Tokens: []string{h.deps.GatewayServiceToken}}
		}
		return creds.Authorized(r.Header)
	}
	return h.deps.GatewayServiceToken != "" && auth.GatewayInternalBearerMatches(r.Header, h.deps.GatewayServiceToken) != auth.BearerKindNone
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !h.gatewayAuthorized(r) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "unauthorized", "Unauthorized")
		return
	}
	if h.deps.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "affiliate_unavailable", "Affiliate service unavailable")
		return
	}

	switch {
	case r.URL.Path == AffiliatePrefix+"click" && r.Method == http.MethodPost:
		h.handleClick(w, r)
	case strings.HasPrefix(r.URL.Path, AffiliatePrefix):
		route := strings.TrimPrefix(r.URL.Path, AffiliatePrefix)
		if strings.HasPrefix(route, "program/") && !h.deps.PartnersEnabled {
			writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
			return
		}
		accountID, ghID, ok := parseIdentityHeaders(w, r)
		if !ok {
			return
		}
		if !h.syncWalletIdentityHeader(w, r, accountID) {
			return
		}
		if !h.syncGoogleIdentityHeader(w, r, accountID) {
			return
		}
		if !h.syncGitHubAgeHeader(w, r, accountID, ghID) {
			return
		}
		switch {
		case route == "identity" && r.Method == http.MethodPost:
			h.handleIdentitySync(w, r, accountID, ghID)
		case route == "attribute" && r.Method == http.MethodPost:
			h.handleAttribute(w, r, accountID, ghID)
		case route == "me" && r.Method == http.MethodGet:
			h.handleDashboard(w, r, accountID, ghID)
		case route == "claim-code" && r.Method == http.MethodPost:
			h.handleClaimCode(w, r, accountID, ghID)
		case route == "gifts" && r.Method == http.MethodGet:
			gifts, err := h.deps.Store.BuyerGiftsFor(r.Context(), accountID, h.deps.Now())
			if err != nil {
				h.deps.Logger.Warn().Err(err).Msg("buyer gifts failed")
				writeError(w, http.StatusServiceUnavailable, "server_error", "gifts_unavailable", "Gifts unavailable")
				return
			}
			writeJSON(w, http.StatusOK, gifts)
		case route == "convert-to-credit" && r.Method == http.MethodPost:
			h.handleConvertToCredit(w, r, accountID)
		case route == "program/me" && r.Method == http.MethodGet:
			h.handleProgramMe(w, r, accountID)
		case route == "program/summary" && r.Method == http.MethodGet:
			h.handleProgramSummary(w, r, accountID)
		case route == "program/statements" && r.Method == http.MethodGet:
			h.handleProgramStatements(w, r, accountID)
		case route == "program/timeseries" && r.Method == http.MethodGet:
			h.handleProgramTimeseries(w, r, accountID)
		case route == "program/application" && r.Method == http.MethodGet:
			h.handleProgramApplications(w, r, accountID)
		case route == "program/application" && r.Method == http.MethodPost:
			h.handleSubmitProgramApplication(w, r, accountID)
		default:
			writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
		}
	case strings.HasPrefix(r.URL.Path, PayoutAccountPrefix):
		accountID, ghID, ok := parseIdentityHeaders(w, r)
		if !ok {
			return
		}
		if !h.syncWalletIdentityHeader(w, r, accountID) {
			return
		}
		if !h.syncGoogleIdentityHeader(w, r, accountID) {
			return
		}
		switch route := strings.TrimPrefix(r.URL.Path, PayoutAccountPrefix); {
		case route == "summary" && r.Method == http.MethodGet:
			h.handlePayoutSummary(w, r, accountID, ghID)
		case route == "wallet-challenge" && r.Method == http.MethodPost:
			h.handleWalletChallenge(w, r, accountID)
		case route == "wallet" && r.Method == http.MethodPost:
			h.handleBindWallet(w, r, accountID, ghID)
		case route == "withdraw" && r.Method == http.MethodPost:
			h.handleWithdraw(w, r, accountID, ghID)
		default:
			writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
		}
	default:
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
	}
}

func parseIdentityHeaders(w http.ResponseWriter, r *http.Request) (accountID string, githubUserID int64, ok bool) {
	accts := r.Header.Values(AccountIDHeader)
	if len(accts) != 1 || !accountIDPattern.MatchString(accts[0]) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_account", "Invalid account")
		return "", 0, false
	}
	if ghRaw := strings.TrimSpace(r.Header.Get(GitHubUserIDHeader)); ghRaw != "" {
		id, err := strconv.ParseInt(ghRaw, 10, 64)
		if err != nil || id <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_github_user_id", "Invalid GitHub user id")
			return "", 0, false
		}
		githubUserID = id
	}
	return accts[0], githubUserID, true
}

func (h *Handler) syncWalletIdentityHeader(w http.ResponseWriter, r *http.Request, accountID string) bool {
	chain := strings.ToLower(strings.TrimSpace(r.Header.Get(WalletChainHeader)))
	addr := strings.TrimSpace(r.Header.Get(WalletAddressHeader))
	if chain == "" && addr == "" {
		return true
	}
	if chain == "" || addr == "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_wallet_identity", "Both wallet chain and address headers are required")
		return false
	}
	canonicalAddr, _, err := billing.CanonicalizeWalletLink(chain, addr)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_wallet_identity", "Invalid wallet identity header")
		return false
	}
	if err := h.deps.Store.SyncAccountWallet(r.Context(), accountID, chain, canonicalAddr, h.deps.Now()); err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "wallet_sync_failed", "Could not sync wallet identity")
		return false
	}
	return true
}

func (h *Handler) syncGitHubAgeHeader(w http.ResponseWriter, r *http.Request, accountID string, ghID int64) bool {
	raw := strings.TrimSpace(r.Header.Get(GitHubCreatedHeader))
	if raw == "" || ghID <= 0 {
		return true
	}
	created, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_github_created_at", "Invalid GitHub creation time")
		return false
	}
	if err := h.deps.Store.SyncAccountGitHubAge(r.Context(), accountID, ghID, created, h.deps.Now()); err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "github_sync_failed", "Could not sync GitHub identity")
		return false
	}
	return true
}

func (h *Handler) syncGoogleIdentityHeader(w http.ResponseWriter, r *http.Request, accountID string) bool {
	vals := r.Header.Values(GoogleUserIDHeader)
	if len(vals) == 0 {
		return true
	}
	if len(vals) > 1 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_google_user_id", "Invalid Google user id")
		return false
	}
	googleID := strings.TrimSpace(vals[0])
	if googleID == "" {
		return true
	}
	if !accountIDPattern.MatchString(googleID) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_google_user_id", "Invalid Google user id")
		return false
	}
	if err := h.deps.Store.SyncAccountGoogle(r.Context(), accountID, googleID, h.deps.Now()); err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "google_sync_failed", "Could not sync Google identity")
		return false
	}
	return true
}

// handleIdentitySync records the gateway-verified sign-in links (wallet and
// Google were synced from the headers already; GitHub is synced here) and
// nothing else, so a brand-new GitHub or Google account is eligible for
// operator grants (accountHasSignInTx) without first opening Billing.
func (h *Handler) handleIdentitySync(w http.ResponseWriter, r *http.Request, accountID string, ghID int64) {
	_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 4<<10))
	if ghID > 0 {
		if err := h.deps.Store.SyncAccountGitHub(r.Context(), accountID, ghID, h.deps.Now()); err != nil {
			h.deps.Logger.Warn().Err(err).Msg("affiliate identity sync: github link failed")
			writeError(w, http.StatusInternalServerError, "server_error", "github_sync_failed", "Could not sync GitHub identity")
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"synced": true})
}

func (h *Handler) handleClick(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Code string `json:"code"`
	}
	if err := decodeJSON(r.Body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body")
		return
	}
	recorded, err := h.deps.Store.RecordAffiliateClick(r.Context(), req.Code, h.deps.Now())
	if errors.Is(err, billing.ErrAffiliateDisabled) {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "affiliate_disabled", "Affiliate program is disabled")
		return
	}
	if err != nil {
		h.deps.Logger.Warn().Err(err).Msg("affiliate click failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "click_failed", "Could not record referral click")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"recorded": recorded})
}

func (h *Handler) handleAttribute(w http.ResponseWriter, r *http.Request, accountID string, ghID int64) {
	var req struct {
		Code         string `json:"code"`
		FirstClickAt string `json:"first_click_at"`
		Source       string `json:"source"`
	}
	if err := decodeJSON(r.Body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body")
		return
	}
	var firstClick time.Time
	if strings.TrimSpace(req.FirstClickAt) != "" {
		if ts, err := time.Parse(time.RFC3339, strings.TrimSpace(req.FirstClickAt)); err == nil {
			firstClick = ts
		} else if ts2, err2 := time.Parse(time.RFC3339Nano, strings.TrimSpace(req.FirstClickAt)); err2 == nil {
			firstClick = ts2
		} else {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_timestamp", "first_click_at must be RFC3339")
			return
		}
	}
	attr, created, err := h.deps.Store.AttributeReferral(r.Context(), accountID, ghID, req.Code, firstClick, req.Source, h.deps.Now())
	switch {
	case errors.Is(err, billing.ErrAffiliateDisabled):
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "affiliate_disabled", "Affiliate program is disabled")
	case errors.Is(err, billing.ErrAffiliateInvalidCode):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_referral_code", err.Error())
	case errors.Is(err, billing.ErrAffiliateNotFound):
		writeError(w, http.StatusNotFound, "invalid_request_error", "referral_code_not_found", "Referral code not found")
	case errors.Is(err, billing.ErrAffiliateSelfReferral):
		writeError(w, http.StatusForbidden, "invalid_request_error", "self_referral_blocked", "Self-referrals are not permitted")
	case errors.Is(err, billing.ErrAffiliateAlreadyActive):
		writeError(w, http.StatusConflict, "invalid_request_error", "already_funded_account", "Existing funded accounts cannot be retroactively attributed")
	case err != nil:
		h.deps.Logger.Warn().Err(err).Msg("affiliate attribution failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "attribution_failed", "Could not attribute referral")
	default:
		writeJSON(w, http.StatusOK, map[string]any{
			"attributed":        created,
			"referral_code":     attr.ReferralCode,
			"attributed_at_utc": attr.AttributedAtUTC,
			"expires_at_utc":    attr.ExpiresAtUTC,
			"blocked_reason":    attr.BlockedReason,
		})
	}
}

func (h *Handler) handleDashboard(w http.ResponseWriter, r *http.Request, accountID string, ghID int64) {
	dash, err := h.deps.Store.GetAffiliateDashboard(r.Context(), accountID, ghID, 50, h.deps.Now())
	if err != nil {
		h.deps.Logger.Warn().Err(err).Msg("affiliate dashboard failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "affiliate_unavailable", "Affiliate dashboard unavailable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":                      dash.Enabled,
		"code":                         dash.Code,
		"is_vanity":                    dash.IsVanity,
		"share_url":                    dash.ShareURL,
		"tier":                         dash.Tier,
		"fleet_bps":                    dash.FleetBps,
		"routed_bps":                   dash.RoutedBps,
		"max_net_margin_share_bps":     dash.MaxNetMarginShareBps,
		"first_deposit_bonus_bps":      dash.FirstDepositBonusBps,
		"first_deposit_bonus_cap_usdc": formatUSDC(dash.FirstDepositBonusCap),
		"credit_conversion_bonus_bps":  dash.CreditConversionBonusBps,
		"min_withdrawal_usdc":          formatUSDC(dash.MinWithdrawalCredits),
		"settlement_hold_days":         dash.SettlementHoldDays,
		"partner_threshold":            dash.PartnerThreshold,
		"can_claim_vanity":             dash.CanClaimVanity,
		"clicks":                       dash.Clicks,
		"signups":                      dash.Signups,
		"active_paying_referrals":      dash.ActivePayingReferrals,
		"pending_credits":              dash.PendingCredits,
		"pending_usdc":                 formatUSDC(dash.PendingCredits),
		"available_credits":            dash.AvailableCredits,
		"available_usdc":               formatUSDC(dash.AvailableCredits),
		"converted_credits":            dash.ConvertedCredits,
		"converted_usdc":               formatUSDC(dash.ConvertedCredits),
		"withdrawn_credits":            dash.WithdrawnCredits,
		"withdrawn_usdc":               formatUSDC(dash.WithdrawnCredits),
		"lifetime_earned_credits":      dash.LifetimeEarnedCredits,
		"lifetime_earned_usdc":         formatUSDC(dash.LifetimeEarnedCredits),
		"convert_preview_usdc":         formatUSDC(dash.ConvertPreviewCredits),
		"attributed_by_code":           dash.AttributedByCode,
		"ledger":                       dash.Ledger,
		"payg_crypto_bps":              dash.PaygCryptoBps,
		"payg_card_bps":                dash.PaygCardBps,
		"payg_commission_cap_usdc":     formatUSDC(dash.PaygCommissionCap),
		"new_terms_since_utc":          dash.NewTermsSinceUTC,
		"unlimited_bps":                dash.UnlimitedBps,
		"new_terms_months":             dash.NewTermsMonths,
		"card_hold_days":               dash.CardHoldDays,
		"commission_ledger":            dash.CommissionLedger,
		"buyer_gifts":                  dash.BuyerGifts,
		"conversions":                  dash.Conversions,
	})
}

func (h *Handler) handleClaimCode(w http.ResponseWriter, r *http.Request, accountID string, ghID int64) {
	var req struct {
		Code string `json:"code"`
	}
	if err := decodeJSON(r.Body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body")
		return
	}
	prof, err := h.deps.Store.ClaimVanityCode(r.Context(), accountID, ghID, req.Code, h.deps.Now())
	switch {
	case errors.Is(err, billing.ErrAffiliateDisabled):
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "affiliate_disabled", "Affiliate program is disabled")
	case errors.Is(err, billing.ErrAffiliateInvalidCode):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_referral_code", err.Error())
	case errors.Is(err, billing.ErrAffiliatePartnerRequired):
		writeError(w, http.StatusForbidden, "invalid_request_error", "partner_required", "Reach Partner tier (5 active paying referrals) to unlock custom vanity links")
	case errors.Is(err, billing.ErrAffiliateCodeTaken):
		writeError(w, http.StatusConflict, "invalid_request_error", "referral_code_taken", "That vanity link is already claimed")
	case err != nil:
		h.deps.Logger.Warn().Err(err).Msg("affiliate claim code failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "claim_failed", "Could not claim vanity code")
	default:
		baseURL := strings.TrimRight(h.deps.Store.AffiliateConfig().PublicBaseURL, "/")
		writeJSON(w, http.StatusOK, map[string]any{
			"code":      prof.Code,
			"is_vanity": prof.IsVanity,
			"share_url": baseURL + "/?ref=" + prof.Code,
		})
	}
}

func (h *Handler) handleConvertToCredit(w http.ResponseWriter, r *http.Request, accountID string) {
	var req struct {
		AmountCredits int64  `json:"amount_credits"`
		AmountUSDC    string `json:"amount_usdc"`
		Amount        string `json:"amount"`
	}
	if err := decodeJSONOptional(r.Body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body")
		return
	}
	credits, err := parseRequestedCredits(req.AmountCredits, req.AmountUSDC, req.Amount)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_amount", err.Error())
		return
	}
	conv, err := h.deps.Store.ConvertAffiliateToCredit(r.Context(), accountID, credits, h.deps.Now())
	switch {
	case errors.Is(err, billing.ErrAffiliateDisabled):
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "affiliate_disabled", "Affiliate program is disabled")
	case errors.Is(err, billing.ErrAffiliateInsufficientFunds):
		writeError(w, http.StatusBadRequest, "invalid_request_error", "insufficient_affiliate_balance", "No matured affiliate USDC balance available to convert")
	case err != nil:
		h.deps.Logger.Warn().Err(err).Msg("affiliate convert failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "convert_failed", "Could not convert affiliate balance")
	default:
		b, _ := h.deps.Store.PrepaidBalanceFor(r.Context(), accountID)
		writeJSON(w, http.StatusOK, map[string]any{
			"id":                    conv.ID,
			"commission_usdc":       formatUSDC(conv.CommissionCredits),
			"promo_credits_granted": formatUSDC(conv.PromoCreditsGranted),
			"credit_balance":        formatUSDC(b.PromoAvailable()),
			"available":             formatUSDC(b.Available()),
			"created_at_utc":        conv.CreatedAtUTC,
		})
	}
}

// resolvedProviders splits an account's owned nodes by hardware verification.
type resolvedProviders struct {
	eligible        []string // verified Apple Silicon or NVIDIA
	hardwareClasses []string
	unverified      []string // no live or persisted hardware class; not eligible
}

// resolveProviders fails when ownership or hardware cannot be read, so a caller
// never reports a failed lookup as an account with no nodes.
func (h *Handler) resolveProviders(ctx context.Context, githubUserID int64) (resolvedProviders, error) {
	var out resolvedProviders
	if githubUserID <= 0 || h.deps.OwnedProviderIDs == nil {
		return out, nil
	}
	owned, err := h.deps.OwnedProviderIDs(ctx, githubUserID)
	if err != nil {
		return resolvedProviders{}, fmt.Errorf("owned provider lookup: %w", err)
	}
	seenHW := map[string]bool{}
	for _, pid := range owned {
		hw := ""
		if h.deps.ProviderHardware != nil {
			if cls, known := h.deps.ProviderHardware(pid); known {
				hw = cls
				_ = h.deps.Store.RecordProviderHardwareClass(ctx, pid, cls, h.deps.Now())
			}
		}
		if hw == "" {
			persisted, found, err := h.deps.Store.LookupProviderHardwareClass(ctx, pid)
			if err != nil {
				return resolvedProviders{}, fmt.Errorf("provider hardware lookup: %w", err)
			}
			if found {
				hw = persisted
			}
		}
		// Never default unknown/offline hardware to apple_silicon (M2).
		if hw == "" {
			out.unverified = append(out.unverified, pid)
			continue
		}
		if hw != "apple_silicon" && hw != "nvidia" {
			continue
		}
		out.eligible = append(out.eligible, pid)
		if !seenHW[hw] {
			seenHW[hw] = true
			out.hardwareClasses = append(out.hardwareClasses, hw)
		}
	}
	return out, nil
}

func (h *Handler) handlePayoutSummary(w http.ResponseWriter, r *http.Request, accountID string, ghID int64) {
	unavailable := func(err error) {
		h.deps.Logger.Warn().Err(err).Msg("payout summary failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "payout_summary_unavailable", "Payout summary unavailable")
	}
	nodes, err := h.resolveProviders(r.Context(), ghID)
	if err != nil {
		unavailable(err)
		return
	}
	sum, err := h.deps.Store.GetAccountPayoutSummary(r.Context(), accountID, ghID, nodes.eligible, nodes.hardwareClasses, h.deps.Now())
	if err != nil {
		unavailable(err)
		return
	}
	unverifiedReady, unverifiedPending, err := h.deps.Store.NodeEarnings(r.Context(), nodes.unverified)
	if err != nil {
		unavailable(err)
		return
	}
	b, _ := h.deps.Store.PrepaidBalanceFor(r.Context(), accountID)
	writeJSON(w, http.StatusOK, map[string]any{
		"eligible":                  sum.Eligible,
		"payouts_enabled":           false,
		"node_provider_eligible":    sum.NodeProviderEligible,
		"affiliate_eligible":        sum.AffiliateEligible,
		"hardware_classes":          sum.HardwareClasses,
		"owned_provider_ids":        sum.OwnedProviderIDs,
		"node_withdrawable_credits": sum.NodeWithdrawableCredits,
		"node_withdrawable_usdc":    formatUSDC(sum.NodeWithdrawableCredits),
		"node_pending_credits":      sum.NodePendingCredits,
		"node_pending_usdc":         formatUSDC(sum.NodePendingCredits),
		// Owned nodes with no verified hardware class: shown, never withdrawable.
		"unverified_node_count":           len(nodes.unverified),
		"unverified_node_ready_credits":   unverifiedReady,
		"unverified_node_ready_usdc":      formatUSDC(unverifiedReady),
		"unverified_node_pending_credits": unverifiedPending,
		"unverified_node_pending_usdc":    formatUSDC(unverifiedPending),
		"affiliate_available_credits":     sum.AffiliateAvailableCredits,
		"affiliate_available_usdc":        formatUSDC(sum.AffiliateAvailableCredits),
		"affiliate_pending_credits":       sum.AffiliatePendingCredits,
		"affiliate_pending_usdc":          formatUSDC(sum.AffiliatePendingCredits),
		"total_withdrawable_credits":      sum.TotalWithdrawableCredits,
		"total_withdrawable_usdc":         formatUSDC(sum.TotalWithdrawableCredits),
		"min_withdrawal_credits":          sum.MinWithdrawalCredits,
		"min_withdrawal_usdc":             formatUSDC(sum.MinWithdrawalCredits),
		"usdc_available":                  formatUSDC(b.USDCAvailable()),
		"credit_balance":                  formatUSDC(b.PromoAvailable()),
		"bound_wallet":                    sum.BoundWallet,
		"recent_withdrawals":              sum.RecentWithdrawals,
		"spend_order":                     sum.SpendOrder,
	})
}

func validateBindableBaseAddress(raw string) (string, error) {
	canon, err := payout.ParseAndCanonicalizeEIP55(raw)
	if err != nil {
		return "", err
	}
	if strings.EqualFold(canon, "0x0000000000000000000000000000000000000000") ||
		strings.EqualFold(canon, payout.USDCContractAddressBase) {
		return "", errors.New("address cannot be zero or the Base USDC contract")
	}
	return canon, nil
}

func (h *Handler) handleWalletChallenge(w http.ResponseWriter, r *http.Request, accountID string) {
	if h.verifyingContract == "" {
		writeError(w, http.StatusServiceUnavailable, "server_error", "verifying_contract_unset", "Payout wallet binding is not configured on this coordinator")
		return
	}
	var req struct {
		Wallet string `json:"wallet"`
	}
	if err := decodeJSON(r.Body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body")
		return
	}
	canon, err := validateBindableBaseAddress(req.Wallet)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_wallet", err.Error())
		return
	}
	// A bound payout wallet can be bound again but not replaced here (see
	// handleBindWallet), so no challenge is issued for a request that the
	// bind step would refuse. A blank stored address counts as unbound.
	cur, err := h.deps.Store.AccountPayoutWalletFor(r.Context(), accountID)
	if err != nil {
		h.deps.Logger.Warn().Err(err).Msg("wallet challenge lookup failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "challenge_failed", "Could not create wallet binding challenge")
		return
	}
	if cur != nil && !billing.SamePayoutWallet(cur.WalletAddress, canon) {
		writeWalletAlreadyBound(w)
		return
	}
	ch, err := h.deps.Store.CreatePayoutWalletChallenge(r.Context(), accountID, canon, h.deps.Now())
	if err != nil {
		h.deps.Logger.Warn().Err(err).Msg("wallet challenge failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "challenge_failed", "Could not create wallet binding challenge")
		return
	}
	tsUtc := uint64(h.deps.Now().UTC().Unix())
	typedData := map[string]any{
		"types": map[string]any{
			"EIP712Domain": []map[string]string{
				{"name": "name", "type": "string"},
				{"name": "version", "type": "string"},
				{"name": "chainId", "type": "uint256"},
				{"name": "verifyingContract", "type": "address"},
			},
			"AccountPayoutWalletBinding": []map[string]string{
				{"name": "accountId", "type": "string"},
				{"name": "address", "type": "address"},
				{"name": "chain", "type": "string"},
				{"name": "nonce", "type": "bytes32"},
				{"name": "tsUtc", "type": "uint64"},
			},
		},
		"primaryType": "AccountPayoutWalletBinding",
		"domain": map[string]any{
			"name":              "malibu-payout",
			"version":           "1",
			"chainId":           payout.PayoutChainID,
			"verifyingContract": h.verifyingContract,
		},
		"message": map[string]any{
			"accountId": accountID,
			"address":   canon,
			"chain":     "base-mainnet",
			"nonce":     ch.Nonce,
			"tsUtc":     tsUtc,
		},
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"challenge":          ch,
		"ts_utc":             tsUtc,
		"verifying_contract": h.verifyingContract,
		"typed_data":         typedData,
	})
}

// writeWalletAlreadyBound is the 409 for a request to bind a payout wallet
// that differs from the one the account already has bound.
func writeWalletAlreadyBound(w http.ResponseWriter) {
	writeError(w, http.StatusConflict, "invalid_request_error", "wallet_already_bound", "A different payout wallet is already bound to this account. Contact support to change it")
}

// handleBindWallet binds the account's Base payout wallet from an EIP-712
// signature by that wallet. The first bind is accepted, and so is binding
// the already-bound wallet again. A bound wallet is not replaced through
// this endpoint: a different wallet is refused with 409 wallet_already_bound.
func (h *Handler) handleBindWallet(w http.ResponseWriter, r *http.Request, accountID string, ghID int64) {
	if h.verifyingContract == "" {
		writeError(w, http.StatusServiceUnavailable, "server_error", "verifying_contract_unset", "Payout wallet binding is not configured on this coordinator")
		return
	}
	var req struct {
		Wallet    string `json:"wallet"`
		Chain     string `json:"chain"`
		Nonce     string `json:"nonce"`
		TsUtc     uint64 `json:"ts_utc"`
		Signature string `json:"signature"`
	}
	if err := decodeJSON(r.Body, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON body")
		return
	}
	canon, err := validateBindableBaseAddress(req.Wallet)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_wallet", err.Error())
		return
	}
	if strings.TrimSpace(req.Chain) == "" {
		req.Chain = "base-mainnet"
	}
	if req.Chain != "base-mainnet" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_chain", "Only base-mainnet is supported")
		return
	}
	nonce32, err := payout.DecodeNonce32(req.Nonce)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_nonce", err.Error())
		return
	}
	nowUnix := h.deps.Now().UTC().Unix()
	if req.TsUtc == 0 || req.TsUtc > math.MaxInt64 || int64(req.TsUtc) > nowUnix+120 || nowUnix-int64(req.TsUtc) > 900 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_timestamp", "Signature timestamp expired")
		return
	}
	digest, err := payout.VerifyAccountWalletEIP712(payout.AccountWalletEIP712Inputs{
		AccountID:         accountID,
		CanonicalAddr:     canon,
		Chain:             "base-mainnet",
		Nonce32:           nonce32,
		TsUtc:             req.TsUtc,
		VerifyingContract: h.verifyingContract,
	}, req.Signature)
	if err != nil {
		writeError(w, http.StatusForbidden, "invalid_request_error", "signature_mismatch", "EIP-712 wallet signature verification failed")
		return
	}
	if err := h.deps.Store.ConsumePayoutWalletChallenge(r.Context(), accountID, canon, req.Nonce, h.deps.Now()); err != nil {
		writeError(w, http.StatusConflict, "invalid_request_error", "invalid_challenge", "Wallet binding challenge is invalid or expired")
		return
	}
	bound, err := h.deps.Store.BindAccountPayoutWallet(
		r.Context(), accountID, ghID, canon, req.Nonce, req.Signature, "0x"+hex.EncodeToString(digest[:]), h.deps.Now(),
	)
	if errors.Is(err, billing.ErrAccountPayoutWalletAlreadyBound) {
		writeWalletAlreadyBound(w)
		return
	}
	if err != nil {
		h.deps.Logger.Warn().Err(err).Msg("bind payout wallet failed")
		writeError(w, http.StatusServiceUnavailable, "server_error", "bind_wallet_failed", "Could not bind payout wallet")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"bound_wallet": bound})
}

func (h *Handler) handleWithdraw(w http.ResponseWriter, _ *http.Request, _ string, _ int64) {
	writeError(w, http.StatusServiceUnavailable, "server_error", "payouts_disabled", "Automated Base USDC withdrawals are scheduled for a dedicated payout runner release; you can bind your Base wallet and convert affiliate USDC to Malibu credits now")
}

func parseRequestedCredits(direct int64, usdcAlt, rawUSDC string) (int64, error) {
	if direct < 0 {
		return 0, errors.New("amount_credits must be positive")
	}
	if direct > 0 {
		return direct, nil
	}
	val := strings.TrimSpace(usdcAlt)
	if val == "" {
		val = strings.TrimSpace(rawUSDC)
	}
	if val == "" {
		return 0, nil // 0 means consume full available balance
	}
	return billing.ParseUSDC(val)
}

func decodeJSON(body io.Reader, dst any) error {
	dec := json.NewDecoder(io.LimitReader(body, 64<<10))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

func decodeJSONOptional(body io.Reader, dst any) error {
	raw, err := io.ReadAll(io.LimitReader(body, 64<<10))
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

func formatUSDC(units int64) string {
	return billing.FormatUSDC(units)
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, typ, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{
		"type": typ, "code": code, "message": fmt.Sprintf("%s", message),
	}})
}
