package router

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
)

const (
	promoValidatePath        = "/v1/promos/validate"
	promoUpstreamValidateURL = "/internal/promos/validate"
	promoClaimPath           = "/v1/promos/claim"
	promoClaimPrefixPath     = "/v1/promos/claim/"
	promoUpstreamClaimURL    = "/internal/promos/claim"
	promoActivePath          = "/v1/promos/active"
	promoUpstreamActiveURL   = "/internal/promos/active"
	promoValidateMaxBody     = 4 << 10
	promoValidateIPRPM       = 20
	promoValidateAccountRPM  = 10
)

func isSafePromoClaimID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func writePromoSignInRequired(w http.ResponseWriter) {
	setNoStoreHeaders(w.Header())
	writeError(w, http.StatusForbidden, "permission_error", "promo_signin_required",
		"Sign in to Malibu Console with GitHub, Google, or a crypto wallet to use promo codes.")
}

func (s *Server) proxyPromoRequest(w http.ResponseWriter, r *http.Request, method, bucket, upstreamPath string, readBody bool) {
	setNoStoreHeaders(w.Header())
	if r.Method != method {
		w.Header().Set("Allow", method)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	validation, ok := s.rejectEphemeralTokensForBilling(w, r)
	if !ok {
		return
	}
	now := s.now()
	limiter := s.programRateLimiter()
	ip := s.clientIP(r)
	if ip == "" {
		ip = "unknown"
	}
	if d := limiter.allowPerMinute("ip|"+ip+"|"+bucket, promoValidateIPRPM, now); !d.Admitted {
		w.Header().Set("Retry-After", strconv.Itoa(d.RetryAfterSeconds))
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many promo requests")
		return
	}
	if d := limiter.allowPerMinute("acct|"+validation.AccountID+"|"+bucket, promoValidateAccountRPM, now); !d.Admitted {
		w.Header().Set("Retry-After", strconv.Itoa(d.RetryAfterSeconds))
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many promo requests")
		return
	}
	if !s.verifiedSignInGate(r.Context(), w, validation.AccountID, writePromoSignInRequired) {
		return
	}
	s.forwardPromoUpstream(w, r, method, upstreamPath, validation.AccountID, readBody)
}

func (s *Server) forwardPromoUpstream(w http.ResponseWriter, r *http.Request, method, upstreamPath, accountID string, readBody bool) {
	var body []byte
	if readBody {
		var err error
		body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, promoValidateMaxBody))
		if err != nil {
			drainIfMaxBytesExceeded(w, r, err, promoValidateMaxBody+1)
			writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.policy().CoordinatorTimeout())
	defer cancel()
	target := strings.TrimRight(s.coordinatorBuyerURL(), "/") + upstreamPath
	upReq, err := newInternalUpstreamRequest(ctx, method, target, upstreamPath, body)
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "upstream_error", "Could not reach the promo service")
		return
	}
	upReq.Header.Set("Authorization", "Bearer "+s.cfg.Coordinator.UpstreamCoordinatorBearer())
	upReq.Header.Set(affiliateAccountHeader, accountID)
	upReq.Header.Set("X-Request-ID", requestID(r))
	if readBody {
		upReq.Header.Set("Content-Type", "application/json")
	}
	resp, err := s.client.Do(upReq)
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "upstream_error", "Could not reach the promo service")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusUnauthorized {
		writeError(w, http.StatusBadGateway, "api_error", "upstream_error", "Could not reach the promo service")
		return
	}
	payload, err := io.ReadAll(io.LimitReader(resp.Body, stakeProxyMaxResult+1))
	if err != nil || len(payload) > stakeProxyMaxResult {
		writeError(w, http.StatusBadGateway, "api_error", "upstream_error", "Could not reach the promo service")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	setNoStoreHeaders(w.Header())
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(payload)
}

// handlePromoValidate validates a buyer promo code against the coordinator
// after enforcing verified sign-in and per-IP/per-account rate limits.
func (s *Server) handlePromoValidate(w http.ResponseWriter, r *http.Request) {
	s.proxyPromoRequest(w, r, http.MethodPost, "promo_code_check", promoUpstreamValidateURL, true)
}

// handlePromoClaim creates an anchored pending crypto promo claim for the buyer.
func (s *Server) handlePromoClaim(w http.ResponseWriter, r *http.Request) {
	s.proxyPromoRequest(w, r, http.MethodPost, "promo_code_check", promoUpstreamClaimURL, true)
}

// handlePromoActive lists unexpired pending crypto promo claims for the buyer.
func (s *Server) handlePromoActive(w http.ResponseWriter, r *http.Request) {
	s.proxyPromoRequest(w, r, http.MethodGet, "promo_active", promoUpstreamActiveURL, false)
}

// handlePromoClaimDelete cancels a pending crypto promo claim owned by the buyer.
func (s *Server) handlePromoClaimDelete(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w.Header())
	if r.Method != http.MethodDelete {
		w.Header().Set("Allow", http.MethodDelete)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	validation, ok := s.rejectEphemeralTokensForBilling(w, r)
	if !ok {
		return
	}
	now := s.now()
	limiter := s.programRateLimiter()
	ip := s.clientIP(r)
	if ip == "" {
		ip = "unknown"
	}
	if d := limiter.allowPerMinute("ip|"+ip+"|promo_claim_delete", promoValidateIPRPM, now); !d.Admitted {
		w.Header().Set("Retry-After", strconv.Itoa(d.RetryAfterSeconds))
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many promo requests")
		return
	}
	if d := limiter.allowPerMinute("acct|"+validation.AccountID+"|promo_claim_delete", promoValidateAccountRPM, now); !d.Admitted {
		w.Header().Set("Retry-After", strconv.Itoa(d.RetryAfterSeconds))
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many promo requests")
		return
	}
	if !s.verifiedSignInGate(r.Context(), w, validation.AccountID, writePromoSignInRequired) {
		return
	}
	claimID := strings.TrimPrefix(r.URL.Path, promoClaimPrefixPath)
	if !isSafePromoClaimID(claimID) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Invalid promo claim ID")
		return
	}
	s.forwardPromoUpstream(w, r, http.MethodDelete, promoUpstreamClaimURL+"/"+claimID, validation.AccountID, false)
}
