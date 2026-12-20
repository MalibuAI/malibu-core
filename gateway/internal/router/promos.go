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
	promoValidateMaxBody     = 4 << 10
	promoValidateIPRPM       = 20
	promoValidateAccountRPM  = 10
)

func writePromoSignInRequired(w http.ResponseWriter) {
	setNoStoreHeaders(w.Header())
	writeError(w, http.StatusForbidden, "permission_error", "promo_signin_required",
		"Sign in to Malibu Console with GitHub, Google, or a crypto wallet to use promo codes.")
}

// handlePromoValidate validates a buyer promo code against the coordinator
// after enforcing verified sign-in and per-IP/per-account rate limits.
func (s *Server) handlePromoValidate(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w.Header())
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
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
	if d := limiter.allowPerMinute("ip|"+ip+"|promo_validate", promoValidateIPRPM, now); !d.Admitted {
		w.Header().Set("Retry-After", strconv.Itoa(d.RetryAfterSeconds))
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many promo validation requests")
		return
	}
	if d := limiter.allowPerMinute("acct|"+validation.AccountID+"|promo_validate", promoValidateAccountRPM, now); !d.Admitted {
		w.Header().Set("Retry-After", strconv.Itoa(d.RetryAfterSeconds))
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many promo validation requests")
		return
	}
	if !s.verifiedSignInGate(r.Context(), w, validation.AccountID, writePromoSignInRequired) {
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, promoValidateMaxBody))
	if err != nil {
		drainIfMaxBytesExceeded(w, r, err, promoValidateMaxBody+1)
		writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.policy().CoordinatorTimeout())
	defer cancel()
	target := strings.TrimRight(s.coordinatorBuyerURL(), "/") + promoUpstreamValidateURL
	upReq, err := newInternalUpstreamRequest(ctx, http.MethodPost, target, promoUpstreamValidateURL, body)
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "upstream_error", "Could not reach the promo service")
		return
	}
	upReq.Header.Set("Authorization", "Bearer "+s.cfg.Coordinator.UpstreamCoordinatorBearer())
	upReq.Header.Set(affiliateAccountHeader, validation.AccountID)
	upReq.Header.Set("X-Request-ID", requestID(r))
	upReq.Header.Set("Content-Type", "application/json")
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
