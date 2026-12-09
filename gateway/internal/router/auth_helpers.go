package router

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

func (s *Server) operatorAuthorized(w http.ResponseWriter, r *http.Request) bool {
	if operatorBearerAuthorized(r.Header, s.cfg.Coordinator.OperatorKey) {
		return true
	}
	writeError(w, http.StatusUnauthorized, "authentication_error", "invalid_operator_token", "Invalid operator token")
	return false
}

func singleNonEmptyHeaderCredential(h http.Header, name string) (val string, anyPresent bool, duplicate bool) {
	values := h.Values(name)
	if len(values) == 0 {
		return "", false, false
	}
	nonEmptyCount := 0
	for _, raw := range values {
		trimmed := strings.TrimSpace(raw)
		if trimmed != "" {
			val = trimmed
			nonEmptyCount++
		}
	}
	if (len(values) > 1 && nonEmptyCount > 0) || nonEmptyCount > 1 {
		return val, true, true
	}
	return val, true, false
}

func singleNonEmptyBearerAuthHeader(h http.Header) (rawHeader string, token string, hasCredential bool, duplicate bool) {
	values := h.Values("Authorization")
	if len(values) == 0 {
		return "", "", false, false
	}
	var nonEmptyRaw []string
	for _, raw := range values {
		if strings.TrimSpace(raw) != "" {
			nonEmptyRaw = append(nonEmptyRaw, raw)
		}
	}
	if len(nonEmptyRaw) == 0 {
		return "", "", false, false
	}
	if len(values) > 1 || len(nonEmptyRaw) > 1 {
		return nonEmptyRaw[0], "", true, true
	}
	rawHeader = nonEmptyRaw[0]
	if tok, ok := extractBearerToken(rawHeader); ok {
		// An empty "Bearer " header carries no token and commonly accompanies
		// X-Demo-Token in SDK/test helpers; non-Bearer schemes remain ambiguous.
		return rawHeader, tok, tok != "", false
	}
	return rawHeader, "", true, false
}

func isAnthropicMessagesAuthContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	if anthropicMessagesAdapterFromContext(ctx) != nil {
		return true
	}
	family, _ := ctx.Value(ehbpEndpointFamilyKey{}).(string)
	return family == "messages"
}

func inspectRequestCredentials(h http.Header, allowAnthropicAlias bool) (demoToken, authHeader, authBearer, xAPIKey string, credCount int, ambiguous bool) {
	var demoDup, authNonEmpty, authDup, xAPIKeyDup bool
	demoToken, _, demoDup = singleNonEmptyHeaderCredential(h, "X-Demo-Token")
	if demoToken != "" {
		credCount++
	}
	rawAuthHeader, bearerTok, hasAuthCred, aDup := singleNonEmptyBearerAuthHeader(h)
	authBearer = bearerTok
	authNonEmpty = hasAuthCred
	authDup = aDup
	if authNonEmpty {
		credCount++
	}
	xAPIKey, _, xAPIKeyDup = singleNonEmptyHeaderCredential(h, "X-Api-Key")
	authHeader = strings.TrimSpace(rawAuthHeader)
	anthropicAliasNormalized := allowAnthropicAlias &&
		xAPIKey != "" && authBearer != "" && authBearer == xAPIKey && authHeader == "Bearer "+xAPIKey
	if xAPIKey != "" && !anthropicAliasNormalized {
		credCount++
	}
	ambiguous = demoDup || authDup || xAPIKeyDup || credCount > 1
	return demoToken, authHeader, authBearer, xAPIKey, credCount, ambiguous
}

func (s *Server) hasActiveWalletSession(ctx context.Context, bearer string) bool {
	if s == nil || s.store == nil || !s.cfg.Auth.WalletSessions.Enabled || !strings.HasPrefix(bearer, walletSessionBearerPrefix) {
		return false
	}
	now := s.now().UTC()
	for _, hash := range s.walletSessionBearerHashes(bearer) {
		session, err := s.store.LookupWalletSessionByBearerHash(ctx, hash)
		if err != nil {
			continue
		}
		return session.Status == "active" && now.Before(session.ExpiresAt)
	}
	return false
}

func (s *Server) shouldPersistInternalHeaderAudit(r *http.Request) bool {
	if strings.HasPrefix(r.URL.Path, "/admin/") {
		return operatorBearerAuthorized(r.Header, s.cfg.Coordinator.OperatorKey)
	}
	if s.publicPaused(r.URL.Path) || s.buyerHeld(r) {
		return false
	}
	demoToken, _, bearerTok, _, _, ambiguous := inspectRequestCredentials(r.Header, isAnthropicMessagesAuthContext(r.Context()))
	if ambiguous {
		return false
	}
	if demoToken != "" {
		if s.demoPaused() {
			return false
		}
		cookieVal, cookiePresent := demoCookieValue(r)
		_, err := s.demoMgr.ValidateWithCookie(demoToken, cookieVal, cookiePresent, s.clientIP(r), s.now())
		return err == nil
	}
	if bearerTok == "" {
		return false
	}
	if strings.HasPrefix(bearerTok, walletSessionBearerPrefix) {
		return s.hasActiveWalletSession(r.Context(), bearerTok)
	}
	validation, err := s.keyMgr.Validate(r.Context(), s.store, bearerTok)
	return err == nil && validation.Active && validation.KeyStatus != "revoked" && validation.AccountStatus != "blocked"
}

// extractBearerToken is the single canonical gateway parser for
// `Authorization: Bearer <token>` headers (ADR-002).
func extractBearerToken(header string) (string, bool) {
	trimmed := strings.TrimSpace(header)
	if trimmed == "Bearer" {
		return "", true
	}
	token, ok := strings.CutPrefix(trimmed, "Bearer ")
	if !ok {
		return "", false
	}
	return strings.TrimSpace(token), true
}

func operatorBearerAuthorized(headers http.Header, expected string) bool {
	expected = strings.TrimSpace(expected)
	if expected == "" {
		return false
	}
	token, ok := extractBearerToken(headers.Get("Authorization"))
	if !ok {
		return false
	}
	tokenHash := sha256.Sum256([]byte(token))
	expectedHash := sha256.Sum256([]byte(expected))
	return hmac.Equal(tokenHash[:], expectedHash[:])
}

func (s *Server) publicPaused(path string) bool {
	if strings.HasPrefix(path, "/admin/") || path == "/v1/status" || path == "/healthz" || path == "/metrics" {
		return false
	}
	s.mu.RLock()
	paused := s.cfg.KillSwitch.AllPublicAPI
	s.mu.RUnlock()
	return paused
}

func (s *Server) demoPaused() bool {
	s.mu.RLock()
	paused := s.cfg.KillSwitch.DemoOnly
	s.mu.RUnlock()
	return paused
}

func (s *Server) secureCookies() bool {
	u, err := url.Parse(s.cfg.Public.BaseURL)
	return err == nil && u.Scheme == "https"
}

func (s *Server) effectiveAccountDailyQuota(ctx context.Context) int64 {
	limit := s.cfg.Quotas.AccountDailyTokens
	tier, err := s.store.GetCapacityTier(ctx)
	if err == nil && tier.Tier >= 2 {
		limit = limit / 2
		if limit < 1 {
			limit = 1
		}
	}
	return limit
}

const wholesaleAccountDailyQuota int64 = 1 << 62

func (s *Server) isWholesaleAccount(accountID string) bool {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return false
	}
	for _, id := range s.cfg.Auth.WholesaleAccountIDs {
		if strings.TrimSpace(id) == accountID {
			return true
		}
	}
	return false
}

func (s *Server) resolveQuotaAndBillingClass(ctx context.Context, accountID, knownQuotaClass string) (int64, string, error) {
	if s.isWholesaleAccount(accountID) {
		return wholesaleAccountDailyQuota, "wholesale_postpaid", nil
	}
	if isPrepaidAccount(accountID) || strings.EqualFold(knownQuotaClass, "prepaid") {
		return 0, "prepaid", nil
	}
	if knownQuotaClass != "" {
		return s.effectiveAccountDailyQuota(ctx), "donation", nil
	}
	if s.readOnlyStore != nil || s.store != nil {
		acct, err := s.readStore().LookupAccount(ctx, accountID)
		switch {
		case err == nil:
			if strings.EqualFold(acct.QuotaClass, "prepaid") {
				return 0, "prepaid", nil
			}
			return s.effectiveAccountDailyQuota(ctx), "donation", nil
		case errors.Is(err, storage.ErrNotFound):
			return s.effectiveAccountDailyQuota(ctx), "donation", nil
		default:
			// Fail closed on storage read failures so prepaid accounts never inherit free quota.
			return 0, "", err
		}
	}
	return s.effectiveAccountDailyQuota(ctx), "donation", nil
}

func (s *Server) dailyQuotaForAccount(ctx context.Context, accountID string) int64 {
	limit, _, err := s.resolveQuotaAndBillingClass(ctx, accountID, "")
	if err != nil {
		return 0
	}
	return limit
}

func (s *Server) concurrencyLimitForAccount(accountID string) int {
	if s.isWholesaleAccount(accountID) && s.cfg.Quotas.WholesaleAccountConcurrency > 0 {
		return s.cfg.Quotas.WholesaleAccountConcurrency
	}
	return s.cfg.Quotas.AccountConcurrency
}

type authResult struct {
	Bearer        *storage.KeyValidation
	WalletSession *walletSessionAuth
	Demo          bool
	DemoPayload   auth.DemoPayload
	DemoToken     string
}

func (s *Server) authenticateAny(w http.ResponseWriter, r *http.Request) (authResult, bool) {
	demoToken, _, authBearer, _, _, ambiguous := inspectRequestCredentials(r.Header, isAnthropicMessagesAuthContext(r.Context()))
	if ambiguous {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "ambiguous_credentials", "Multiple credential types are not allowed")
		return authResult{}, false
	}
	if demoToken != "" {
		if s.demoPaused() {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "demo_paused", "Demo access is paused while capacity catches up. API keys continue to work.")
			return authResult{}, false
		}
		cookieVal, cookiePresent := demoCookieValue(r)
		payload, err := s.demoMgr.ValidateWithCookie(demoToken, cookieVal, cookiePresent, s.clientIP(r), s.now())
		if err != nil {
			writeError(w, http.StatusUnauthorized, "authentication_error", "invalid_demo_token", "Invalid demo token")
			return authResult{}, false
		}
		return authResult{Demo: true, DemoPayload: payload, DemoToken: demoToken}, true
	}
	if strings.HasPrefix(authBearer, walletSessionBearerPrefix) {
		session, ok := s.requireWalletSessionBearer(w, r)
		if !ok {
			return authResult{}, false
		}
		return authResult{WalletSession: session}, true
	}
	validation, ok := s.requireBearer(w, r)
	if !ok {
		return authResult{}, false
	}
	return authResult{Bearer: &validation}, true
}

func demoCookieValue(r *http.Request) (string, bool) {
	cookie, err := r.Cookie(auth.DemoCookieName)
	if err != nil {
		return "", false
	}
	return cookie.Value, true
}

func (s *Server) requireBearer(w http.ResponseWriter, r *http.Request) (storage.KeyValidation, bool) {
	header := r.Header.Get("Authorization")
	token, ok := extractBearerToken(header)
	if !ok || token == "" {
		writeError(w, http.StatusUnauthorized, "authentication_error", "missing_bearer_token", "Missing bearer token")
		return storage.KeyValidation{}, false
	}
	validation, err := s.keyMgr.Validate(r.Context(), s.store, token)
	if errors.Is(err, storage.ErrNotFound) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "invalid_api_key", "Invalid API key")
		return storage.KeyValidation{}, false
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "api_key_lookup_failed", "Could not validate API key")
		return storage.KeyValidation{}, false
	}
	if validation.KeyStatus == "revoked" {
		writeError(w, http.StatusForbidden, "permission_error", "api_key_revoked", "API key revoked")
		return storage.KeyValidation{}, false
	}
	if validation.AccountStatus == "blocked" {
		writeError(w, http.StatusForbidden, "permission_error", "account_blocked", "Account blocked")
		return storage.KeyValidation{}, false
	}
	if !validation.Active {
		writeError(w, http.StatusForbidden, "permission_error", "account_inactive", "API key or account is not active")
		return storage.KeyValidation{}, false
	}
	return validation, true
}

func (s *Server) clientIP(r *http.Request) string {
	if realIP := strings.TrimSpace(r.Header.Get("X-Real-IP")); realIP != "" && s.requestFromTrustedProxy(r) {
		return realIP
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		return host
	}
	return r.RemoteAddr
}

func (s *Server) requestFromTrustedProxy(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(strings.TrimSpace(host))
	if ip == nil {
		return false
	}
	for _, network := range s.trustedProxyNets {
		if network.Contains(ip) {
			return true
		}
	}
	return false
}
