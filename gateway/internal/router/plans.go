package router

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

const (
	plansProxyPath      = "/v1/plans"
	plansProxyPrefix    = "/v1/plans/"
	plansUpstreamPrefix = "/internal/plans/"

	plansProxyMaxBody    = 16 << 10
	plansCatalogCacheTTL = 5 * time.Minute
	plansMeRateLimitRPM  = 30
	plansMutateLimitRPM  = 10

	// plansBuyerEmailHeader carries the buyer's sign-in email to the
	// coordinator on unlimited/checkout, for the Stripe Customer.
	plansBuyerEmailHeader = "X-MacProvider-Buyer-Email"
	// keylessPrepaidAccountPrefix starts every keyless prepaid account id
	// (POST /v1/balance/account).
	keylessPrepaidAccountPrefix = "prepaid_"
)

// recoverableLoginProviders are the sign-in methods that can get a key back
// for an account in a new browser: OAuth (GitHub, Google) and wallet login.
// An instant-signup email identity is not one: no sign-in reuses it.
var recoverableLoginProviders = []string{"github", "google", "evm", "solana"}

// buyerEmailProviders are the identities whose email is verified by the
// provider, in the order they are preferred for the Stripe Customer.
var buyerEmailProviders = []string{"github", "google"}

func (s *Server) handlePlansProxy(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == plansProxyPath || r.URL.Path == plansProxyPrefix || r.URL.Path == plansProxyPrefix+"catalog" {
		s.handlePublicPlansCatalog(w, r)
		return
	}
	route := strings.TrimPrefix(r.URL.Path, plansProxyPrefix)
	method := ""
	rpmLimit := 0
	switch route {
	case "me":
		method = http.MethodGet
		rpmLimit = plansMeRateLimitRPM
	case "subscribe", "cancel",
		"unlimited/checkout", "unlimited/cancel", "unlimited/seats", "unlimited/portal", "unlimited/activate":
		method = http.MethodPost
		rpmLimit = plansMutateLimitRPM
	default:
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not Found")
		return
	}
	if r.Method != method {
		w.Header().Set("Allow", method)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	validation, ok := s.rejectEphemeralTokensForBilling(w, r)
	if !ok {
		return
	}
	if s.plansLimits != nil && rpmLimit > 0 {
		decision := s.plansLimits.allowPerMinute(validation.AccountID+"|"+route, rpmLimit, s.now())
		if !decision.Admitted {
			w.Header().Set("Retry-After", strconv.Itoa(decision.RetryAfterSeconds))
			setNoStoreHeaders(w.Header())
			writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many plan requests")
			return
		}
	}
	var extraHeaders map[string]string
	if route == "unlimited/checkout" {
		email, ok := s.unlimitedCheckoutBuyer(r.Context(), w, validation.AccountID)
		if !ok {
			return
		}
		if email != "" {
			extraHeaders = map[string]string{plansBuyerEmailHeader: email}
		}
	}
	s.proxyInternalPlansRoute(w, r, validation.AccountID, method, route, extraHeaders, func(_ []byte) {
		if route == "subscribe" || route == "unlimited/activate" {
			s.notePrepaid(r.Context(), validation.AccountID)
		}
	})
}

// unlimitedCheckoutBuyer gates Unlimited card checkout on a recoverable
// login and returns the buyer's verified email ("" when none). Keyless
// prepaid_ and instant-signup acct_inst_ accounts hold their only key in one
// browser, so a lost key is a paid plan nobody can use; they must sign in
// first. Other accounts were made by OAuth or wallet login and pass. It
// writes the error response itself when it returns false.
func (s *Server) unlimitedCheckoutBuyer(ctx context.Context, w http.ResponseWriter, accountID string) (string, bool) {
	needsLogin := strings.HasPrefix(accountID, keylessPrepaidAccountPrefix) || isInstantSignupAccount(accountID)
	lookup, ok := s.store.(accountIdentityLookup)
	if !ok {
		if needsLogin {
			writeUnlimitedSignInRequired(w)
			return "", false
		}
		return "", true
	}
	if needsLogin {
		recoverable := false
		for _, provider := range recoverableLoginProviders {
			identity, err := lookup.LookupAccountIdentityByProvider(ctx, accountID, provider)
			if err == nil {
				if strings.TrimSpace(identity.ProviderUserID) != "" {
					recoverable = true
					break
				}
				continue
			}
			if !errors.Is(err, storage.ErrNotFound) {
				// Fail closed: never let a keyless account through on a read error.
				slog.Warn("unlimited checkout: identity lookup failed", "error", err)
				writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Could not check the account's sign-in; try again shortly")
				return "", false
			}
		}
		if !recoverable {
			writeUnlimitedSignInRequired(w)
			return "", false
		}
	}
	// The email is best effort: a read error only means no email on the
	// Stripe Customer.
	for _, provider := range buyerEmailProviders {
		identity, err := lookup.LookupAccountIdentityByProvider(ctx, accountID, provider)
		if err == nil && auth.DeliverableEmail(identity.Email) {
			return identity.Email, true
		}
	}
	return "", true
}

func writeUnlimitedSignInRequired(w http.ResponseWriter) {
	setNoStoreHeaders(w.Header())
	writeError(w, http.StatusForbidden, "permission_error", "unlimited_sign_in_required",
		"Sign in to Malibu Console with GitHub, Google, or a crypto wallet to subscribe to the Unlimited Plan. Keyless and instant-signup keys cannot buy it because a lost key cannot be recovered.")
}

func (s *Server) proxyInternalPlansRoute(w http.ResponseWriter, r *http.Request, accountID, method, route string, extraHeaders map[string]string, onSuccess func([]byte)) {
	var body []byte
	if method == http.MethodPost {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, plansProxyMaxBody))
		if err != nil {
			drainIfMaxBytesExceeded(w, r, err, plansProxyMaxBody+1)
			writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
			return
		}
		body = raw
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.policy().CoordinatorTimeout())
	defer cancel()
	target := strings.TrimRight(s.coordinatorBuyerURL(), "/") + plansUpstreamPrefix + route
	upReq, err := newInternalUpstreamRequest(ctx, method, target, plansUpstreamPrefix, body)
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "upstream_error", "Could not reach the plans service")
		return
	}
	upReq.Header.Set("Authorization", "Bearer "+s.cfg.Coordinator.UpstreamCoordinatorBearer())
	upReq.Header.Set(affiliateAccountHeader, accountID)
	upReq.Header.Set("X-Request-ID", requestID(r))
	for k, v := range extraHeaders {
		upReq.Header.Set(k, v)
	}
	if method == http.MethodPost {
		upReq.Header.Set("Content-Type", "application/json")
	}
	if idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key")); idemKey != "" {
		upReq.Header.Set("Idempotency-Key", idemKey)
	}
	resp, err := s.client.Do(upReq)
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "upstream_error", "Could not reach the plans service")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusUnauthorized {
		writeError(w, http.StatusBadGateway, "api_error", "upstream_error", "Could not reach the plans service")
		return
	}
	payload, err := io.ReadAll(io.LimitReader(resp.Body, stakeProxyMaxResult+1))
	if err != nil || len(payload) > stakeProxyMaxResult {
		writeError(w, http.StatusBadGateway, "api_error", "upstream_error", "Could not reach the plans service")
		return
	}
	if resp.StatusCode/100 == 2 && onSuccess != nil {
		onSuccess(payload)
	}
	w.Header().Set("Content-Type", "application/json")
	setNoStoreHeaders(w.Header())
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(payload)
}

func (s *Server) handlePublicPlansCatalog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if s.publicStatsLimits != nil {
		ip := s.clientIP(r)
		if ip == "" {
			ip = "unknown"
		}
		decision := s.publicStatsLimits.allow(ip+"|/v1/plans", s.now())
		if !decision.Admitted {
			w.Header().Set("Retry-After", strconv.Itoa(decision.RetryAfterSeconds))
			setNoStoreHeaders(w.Header())
			writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many plans catalog requests")
			return
		}
	}
	now := s.now()
	s.plansCatalogMu.RLock()
	if len(s.plansCatalogPayload) > 0 && now.Before(s.plansCatalogExpiresAt) {
		cached := s.plansCatalogPayload
		s.plansCatalogMu.RUnlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=300")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(cached)
		return
	}
	s.plansCatalogMu.RUnlock()

	ctx, cancel := context.WithTimeout(r.Context(), s.policy().CoordinatorTimeout())
	defer cancel()
	target := strings.TrimRight(s.coordinatorBuyerURL(), "/") + plansUpstreamPrefix + "catalog"
	upReq, err := newInternalUpstreamRequest(ctx, http.MethodGet, target, plansUpstreamPrefix, nil)
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "upstream_error", "Could not reach the plans service")
		return
	}
	upReq.Header.Set("Authorization", "Bearer "+s.cfg.Coordinator.UpstreamCoordinatorBearer())
	upReq.Header.Set("X-Request-ID", requestID(r))
	resp, err := s.client.Do(upReq)
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "upstream_error", "Could not reach the plans service")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, stakeProxyMaxResult+1))
	if err != nil || len(payload) > stakeProxyMaxResult || resp.StatusCode == http.StatusUnauthorized {
		writeError(w, http.StatusBadGateway, "api_error", "upstream_error", "Could not reach the plans service")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if resp.StatusCode == http.StatusOK {
		copied := append([]byte(nil), payload...)
		s.plansCatalogMu.Lock()
		s.plansCatalogPayload = copied
		s.plansCatalogExpiresAt = now.Add(plansCatalogCacheTTL)
		s.plansCatalogMu.Unlock()
		w.Header().Set("Cache-Control", "public, max-age=300")
	} else {
		setNoStoreHeaders(w.Header())
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(payload)
}
