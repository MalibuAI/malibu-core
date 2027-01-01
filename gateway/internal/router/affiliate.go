package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

const (
	affiliateProxyPrefix    = "/v1/affiliate/"
	affiliateUpstreamPrefix = "/internal/affiliate/"

	payoutProxyPrefix    = "/v1/payout/"
	payoutUpstreamPrefix = "/internal/payout-account/"

	affiliateAccountHeader      = "X-MacProvider-Affiliate-Account-ID"
	affiliateGitHubHeader       = "X-MacProvider-GitHub-User-ID"
	affiliateGitHubAgeHeader    = "X-MacProvider-GitHub-Created-At"
	affiliateGoogleHeader       = "X-MacProvider-Google-User-ID"
	internalWalletChainHeader   = "X-MacProvider-Internal-Wallet-Chain"
	internalWalletAddressHeader = "X-MacProvider-Internal-Wallet-Address"

	affiliateProxyMaxBody        = 16 << 10
	programRateLimitRPM          = 15
	programMaxInflightPerAccount = 2
	programProxyMaxResult        = 256 << 10
	programMaxQueryParamLen      = 32
)

func (s *Server) rejectEphemeralTokensForBilling(w http.ResponseWriter, r *http.Request) (storage.KeyValidation, bool) {
	if strings.TrimSpace(r.Header.Get("X-Demo-Token")) != "" {
		writeError(w, http.StatusForbidden, "permission_error", "demo_forbidden", "Demo tokens cannot access billing or affiliate payouts")
		return storage.KeyValidation{}, false
	}
	if bearer, ok := extractBearerToken(r.Header.Get("Authorization")); ok && strings.HasPrefix(bearer, walletSessionBearerPrefix) {
		writeError(w, http.StatusForbidden, "permission_error", "wallet_session_forbidden", "Sign in with an API key to manage affiliates or payouts")
		return storage.KeyValidation{}, false
	}
	return s.requireBearer(w, r)
}

func (s *Server) lookupGitHubUserIDHeader(ctx context.Context, accountID string) (string, error) {
	id, _, err := s.lookupGitHubIdentity(ctx, accountID)
	return id, err
}

// lookupGitHubIdentity returns the account's GitHub user ID and, when known, when
// that user signed up at GitHub.
func (s *Server) lookupGitHubIdentity(ctx context.Context, accountID string) (id, createdAt string, err error) {
	lookup, ok := s.store.(accountIdentityLookup)
	if !ok {
		return "", "", nil
	}
	identity, err := lookup.LookupAccountIdentityByProvider(ctx, accountID, "github")
	if errors.Is(err, storage.ErrNotFound) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	if identity.ProviderCreatedAt != nil && !identity.ProviderCreatedAt.IsZero() {
		createdAt = identity.ProviderCreatedAt.UTC().Format(time.RFC3339)
	}
	return strings.TrimSpace(identity.ProviderUserID), createdAt, nil
}

func (s *Server) lookupGoogleUserIDHeader(ctx context.Context, accountID string) (string, error) {
	lookup, ok := s.store.(accountIdentityLookup)
	if !ok {
		return "", nil
	}
	identity, err := lookup.LookupAccountIdentityByProvider(ctx, accountID, "google")
	switch {
	case err == nil:
		return strings.TrimSpace(identity.ProviderUserID), nil
	case errors.Is(err, storage.ErrNotFound):
		return "", nil
	default:
		return "", err
	}
}

func (s *Server) handleAffiliateProxy(w http.ResponseWriter, r *http.Request) {
	route := strings.TrimPrefix(r.URL.Path, affiliateProxyPrefix)
	if route == "click" {
		s.handlePublicAffiliateClick(w, r)
		return
	}
	if strings.HasPrefix(route, "program/") {
		setNoStoreHeaders(w.Header())
	}
	method := ""
	switch route {
	case "me", "gifts", "program/me", "program/summary", "program/statements", "program/timeseries":
		method = http.MethodGet
	case "attribute", "claim-code", "convert-to-credit":
		method = http.MethodPost
	case "program/application":
		method = http.MethodGet
		if r.Method == http.MethodPost {
			method = http.MethodPost
		}
	default:
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not Found")
		return
	}
	if r.Method != method {
		allow := method
		if route == "program/application" {
			allow = "GET, POST"
		}
		w.Header().Set("Allow", allow)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	validation, ok := s.rejectEphemeralTokensForBilling(w, r)
	if !ok {
		return
	}
	if route == "attribute" {
		held, err := s.signInHeld(r.Context(), validation.AccountID)
		if err != nil {
			writeSignInHoldUnavailable(w)
			return
		}
		if held {
			writeError(w, http.StatusForbidden, "permission_error", "promo_sign_in_held", "Referral credit is not available for 30 days after an account with this sign-in was deleted")
			return
		}
	}
	rawQuery := ""
	maxResultBytes := int64(stakeProxyMaxResult)
	if strings.HasPrefix(route, "program/") {
		decision := s.programRateLimiter().allowPerMinute(validation.AccountID+"|affiliate_program", programRateLimitRPM, s.now())
		if !decision.Admitted {
			w.Header().Set("Retry-After", strconv.Itoa(max(decision.RetryAfterSeconds, 1)))
			writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many program requests")
			return
		}
		release, ok := s.acquireProgramInflight(validation.AccountID)
		if !ok {
			w.Header().Set("Retry-After", "1")
			writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many concurrent program requests")
			return
		}
		defer release()
		restricted, err := s.checkKeyRestricted(r.Context(), validation, requestID(r))
		if err != nil {
			writeKeyBudgetsUnavailable(w)
			return
		}
		if restricted {
			writeError(w, http.StatusForbidden, "permission_error", "program_restricted_key",
				"A key with spending, model or trust-tier restrictions cannot use the partner program; use an unrestricted key")
			return
		}
		var okQuery bool
		rawQuery, okQuery = sanitizeAffiliateProgramQuery(route, r.URL.Query())
		if !okQuery {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "Query parameter value too long")
			return
		}
		maxResultBytes = programProxyMaxResult
	}
	s.proxyInternalAccountRouteWithOpts(w, r, validation.AccountID, method, affiliateUpstreamPrefix, route, rawQuery, maxResultBytes, func(payload []byte) {
		if route == "convert-to-credit" {
			s.notePrepaid(r.Context(), validation.AccountID)
		}
	})
}

func (s *Server) programRateLimiter() *requestRateLimiter {
	if s.plansLimits != nil {
		return s.plansLimits
	}
	s.programFallbackLimitOnce.Do(func() {
		s.programFallbackLimits = newRequestRateLimiter()
	})
	return s.programFallbackLimits
}

func (s *Server) acquireProgramInflight(accountID string) (func(), bool) {
	s.programInflightMu.Lock()
	if s.programInflight == nil {
		s.programInflight = map[string]int{}
	}
	if s.programInflight[accountID] >= programMaxInflightPerAccount {
		s.programInflightMu.Unlock()
		return nil, false
	}
	s.programInflight[accountID]++
	s.programInflightMu.Unlock()
	return func() {
		s.programInflightMu.Lock()
		if n := s.programInflight[accountID] - 1; n <= 0 {
			delete(s.programInflight, accountID)
		} else {
			s.programInflight[accountID] = n
		}
		s.programInflightMu.Unlock()
	}, true
}

func sanitizeAffiliateProgramQuery(route string, src url.Values) (string, bool) {
	var allowed []string
	switch route {
	case "program/statements":
		allowed = []string{"month"}
	case "program/timeseries":
		allowed = []string{"granularity", "days"}
	default:
		return "", true
	}
	out := url.Values{}
	for _, key := range allowed {
		v := strings.TrimSpace(src.Get(key))
		if len(v) > programMaxQueryParamLen {
			return "", false
		}
		if v != "" {
			out.Set(key, v)
		}
	}
	return out.Encode(), true
}

func (s *Server) handlePublicAffiliateClick(w http.ResponseWriter, r *http.Request) {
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
		decision := s.publicStatsLimits.allow(ip+"|/v1/affiliate/click", s.now())
		if !decision.Admitted {
			w.Header().Set("Retry-After", strconv.Itoa(decision.RetryAfterSeconds))
			setNoStoreHeaders(w.Header())
			writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many referral click requests")
			return
		}
	}
	raw, ok := readBoundedBody(w, r, 4<<10)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.policy().CoordinatorTimeout())
	defer cancel()
	target := strings.TrimRight(s.coordinatorBuyerURL(), "/") + affiliateUpstreamPrefix + "click"
	upReq, err := newInternalUpstreamRequest(ctx, http.MethodPost, target, affiliateUpstreamPrefix, raw)
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "affiliate_upstream_error", "Could not reach the affiliate service")
		return
	}
	upReq.Header.Set("Authorization", "Bearer "+s.cfg.Coordinator.UpstreamCoordinatorBearer())
	upReq.Header.Set("Content-Type", "application/json")
	upReq.Header.Set("X-Request-ID", requestID(r))
	resp, err := s.client.Do(upReq)
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "affiliate_upstream_error", "Could not reach the affiliate service")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, stakeProxyMaxResult+1))
	if err != nil || len(payload) > stakeProxyMaxResult || resp.StatusCode == http.StatusUnauthorized {
		writeError(w, http.StatusBadGateway, "api_error", "affiliate_upstream_error", "Could not reach the affiliate service")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	setNoStoreHeaders(w.Header())
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(payload)
}

func (s *Server) handlePayoutAccountProxy(w http.ResponseWriter, r *http.Request) {
	route := strings.TrimPrefix(r.URL.Path, payoutProxyPrefix)
	method := ""
	switch route {
	case "account", "summary":
		route = "summary"
		method = http.MethodGet
	case "challenge", "wallet-challenge":
		route = "wallet-challenge"
		method = http.MethodPost
	case "wallet", "withdraw":
		method = http.MethodPost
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
	s.proxyInternalAccountRoute(w, r, validation.AccountID, method, payoutUpstreamPrefix, route, nil)
}

func (s *Server) proxyInternalAccountRoute(w http.ResponseWriter, r *http.Request, accountID, method, upstreamPrefix, route string, onSuccess func([]byte)) {
	s.proxyInternalAccountRouteWithOpts(w, r, accountID, method, upstreamPrefix, route, "", stakeProxyMaxResult, onSuccess)
}

func (s *Server) proxyInternalAccountRouteWithOpts(w http.ResponseWriter, r *http.Request, accountID, method, upstreamPrefix, route, rawQuery string, maxResultBytes int64, onSuccess func([]byte)) {
	var body []byte
	if method == http.MethodPost {
		raw, ok := readBoundedBody(w, r, affiliateProxyMaxBody)
		if !ok {
			return
		}
		body = raw
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.policy().CoordinatorTimeout())
	defer cancel()
	upReq, err := s.buildCoordinatorAccountRequestWithQuery(ctx, method, upstreamPrefix, route, rawQuery, body, accountID, "", "")
	if err != nil {
		if errors.Is(err, errAccountIdentityLookup) {
			writeError(w, http.StatusInternalServerError, "server_error", "identity_lookup_failed", "Could not load account identity")
			return
		}
		writeError(w, http.StatusBadGateway, "api_error", "upstream_error", "Could not reach the account service")
		return
	}
	if method == http.MethodPost {
		upReq.Header.Set("Content-Type", "application/json")
	}
	upReq.Header.Set("X-Request-ID", requestID(r))
	resp, err := s.client.Do(upReq)
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "upstream_error", "Could not reach the account service")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusUnauthorized {
		writeError(w, http.StatusBadGateway, "api_error", "upstream_error", "Could not reach the account service")
		return
	}
	payload, err := io.ReadAll(io.LimitReader(resp.Body, maxResultBytes+1))
	if err != nil || int64(len(payload)) > maxResultBytes {
		writeError(w, http.StatusBadGateway, "api_error", "upstream_error", "Could not reach the account service")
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

var errAccountIdentityLookup = errors.New("account identity lookup failed")

func (s *Server) buildCoordinatorAccountRequest(ctx context.Context, method, upstreamPrefix, route string, body []byte, accountID, overrideChain, overrideAddr string) (*http.Request, error) {
	return s.buildCoordinatorAccountRequestWithQuery(ctx, method, upstreamPrefix, route, "", body, accountID, overrideChain, overrideAddr)
}

func (s *Server) buildCoordinatorAccountRequestWithQuery(ctx context.Context, method, upstreamPrefix, route, rawQuery string, body []byte, accountID, overrideChain, overrideAddr string) (*http.Request, error) {
	ids, err := s.lookupCoordinatorIdentity(ctx, accountID, overrideChain, overrideAddr)
	if err != nil {
		return nil, err
	}
	return s.newCoordinatorAccountRequest(ctx, method, upstreamPrefix, route, rawQuery, body, accountID, ids)
}

// coordinatorIdentity is the account's verified sign-in identity, as the
// gateway forwards it to the coordinator's internal account routes.
type coordinatorIdentity struct {
	GitHubUserID, GitHubCreatedAt, GoogleUserID, WalletChain, WalletAddress string
}

func (ids coordinatorIdentity) empty() bool {
	return ids.GitHubUserID == "" && ids.GoogleUserID == "" && (ids.WalletChain == "" || ids.WalletAddress == "")
}

func (s *Server) lookupCoordinatorIdentity(ctx context.Context, accountID, overrideChain, overrideAddr string) (coordinatorIdentity, error) {
	var ids coordinatorIdentity
	var err error
	if ids.GitHubUserID, ids.GitHubCreatedAt, err = s.lookupGitHubIdentity(ctx, accountID); err != nil {
		return ids, fmt.Errorf("%w: github: %v", errAccountIdentityLookup, err)
	}
	if ids.GoogleUserID, err = s.lookupGoogleUserIDHeader(ctx, accountID); err != nil {
		return ids, fmt.Errorf("%w: google: %v", errAccountIdentityLookup, err)
	}
	ids.WalletChain, ids.WalletAddress = overrideChain, overrideAddr
	if ids.WalletChain == "" && ids.WalletAddress == "" {
		if ids.WalletChain, ids.WalletAddress, err = s.lookupWalletIdentityHeaders(ctx, accountID); err != nil {
			return ids, fmt.Errorf("%w: wallet: %v", errAccountIdentityLookup, err)
		}
	}
	return ids, nil
}

func (s *Server) newCoordinatorAccountRequest(ctx context.Context, method, upstreamPrefix, route, rawQuery string, body []byte, accountID string, ids coordinatorIdentity) (*http.Request, error) {
	target := strings.TrimRight(s.coordinatorBuyerURL(), "/") + upstreamPrefix + route
	if rawQuery != "" {
		target += "?" + rawQuery
	}
	upReq, err := newInternalUpstreamRequest(ctx, method, target, upstreamPrefix, body)
	if err != nil {
		return nil, err
	}
	bearer := s.cfg.Coordinator.UpstreamCoordinatorBearer()
	if upstreamPrefix == payoutUpstreamPrefix {
		// The account payout routes take the separate payout credential.
		bearer = s.cfg.Coordinator.PayoutRouteBearer()
	}
	upReq.Header.Set("Authorization", "Bearer "+bearer)
	upReq.Header.Set(affiliateAccountHeader, accountID)
	if ids.GitHubUserID != "" {
		upReq.Header.Set(affiliateGitHubHeader, ids.GitHubUserID)
		if ids.GitHubCreatedAt != "" {
			upReq.Header.Set(affiliateGitHubAgeHeader, ids.GitHubCreatedAt)
		}
	}
	if ids.GoogleUserID != "" {
		upReq.Header.Set(affiliateGoogleHeader, ids.GoogleUserID)
	}
	if ids.WalletChain != "" && ids.WalletAddress != "" {
		upReq.Header.Set(internalWalletChainHeader, ids.WalletChain)
		upReq.Header.Set(internalWalletAddressHeader, ids.WalletAddress)
	}
	return upReq, nil
}

// attributeReferralBestEffort reports true when the referral attribution succeeded
// or received a deterministic terminal decision (self-referral/already-attributed)
// and false on transient upstream/lookup failure so the browser retains the ref code.
func (s *Server) attributeReferralBestEffort(ctx context.Context, accountID, refCode, firstClickAt, source string) bool {
	refCode = strings.TrimSpace(refCode)
	if accountID == "" || refCode == "" || strings.TrimSpace(s.coordinatorBuyerURL()) == "" || strings.TrimSpace(s.cfg.Coordinator.UpstreamCoordinatorBearer()) == "" {
		return false
	}
	if held, err := s.signInHeld(ctx, accountID); err != nil || held {
		// Held is terminal: no referral credit after a recent deletion.
		return err == nil
	}
	payload, err := json.Marshal(map[string]string{
		"code":           refCode,
		"first_click_at": strings.TrimSpace(firstClickAt),
		"source":         source,
	})
	if err != nil {
		return false
	}
	cctx, cancel := context.WithTimeout(ctx, s.policy().CoordinatorTimeout())
	defer cancel()
	upReq, err := s.buildCoordinatorAccountRequest(cctx, http.MethodPost, affiliateUpstreamPrefix, "attribute", payload, accountID, "", "")
	if err != nil {
		slog.Warn("affiliate referral attribution aborted on identity/request build", "account_id", accountID, "error", err)
		return false
	}
	upReq.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(upReq)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	return resp.StatusCode/100 == 2 || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusConflict
}

func (s *Server) lookupWalletIdentityHeaders(ctx context.Context, accountID string) (string, string, error) {
	lookup, ok := s.store.(accountIdentityLookup)
	if !ok || accountID == "" {
		return "", "", nil
	}
	for _, provider := range []string{auth.WalletAuthChainEVM, auth.WalletAuthChainSolana} {
		identity, err := lookup.LookupAccountIdentityByProvider(ctx, accountID, provider)
		switch {
		case err == nil && strings.TrimSpace(identity.ProviderUserID) != "":
			return provider, strings.TrimSpace(identity.ProviderUserID), nil
		case errors.Is(err, storage.ErrNotFound), err == nil:
		default:
			return "", "", err
		}
	}
	return "", "", nil
}

func (s *Server) provisionAffiliateProfileBestEffort(ctx context.Context, accountID, walletChain, walletAddress string) (string, string) {
	if accountID == "" || strings.TrimSpace(s.coordinatorBuyerURL()) == "" || strings.TrimSpace(s.cfg.Coordinator.UpstreamCoordinatorBearer()) == "" {
		return "", ""
	}
	cctx, cancel := context.WithTimeout(ctx, s.policy().CoordinatorTimeout())
	defer cancel()
	upReq, err := s.buildCoordinatorAccountRequest(cctx, http.MethodGet, affiliateUpstreamPrefix, "me", nil, accountID, walletChain, walletAddress)
	if err != nil {
		slog.Warn("affiliate profile provisioning skipped", "account_id", accountID, "error", err)
		return "", ""
	}
	resp, err := s.client.Do(upReq)
	if err != nil {
		return "", ""
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return "", ""
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, stakeProxyMaxResult))
	if err != nil {
		return "", ""
	}
	var dash struct {
		Code     string `json:"code"`
		ShareURL string `json:"share_url"`
	}
	if json.Unmarshal(raw, &dash) != nil {
		return "", ""
	}
	return strings.TrimSpace(dash.Code), strings.TrimSpace(dash.ShareURL)
}
