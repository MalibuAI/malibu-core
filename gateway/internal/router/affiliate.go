package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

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
	internalWalletChainHeader   = "X-MacProvider-Internal-Wallet-Chain"
	internalWalletAddressHeader = "X-MacProvider-Internal-Wallet-Address"

	affiliateProxyMaxBody = 16 << 10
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
	lookup, ok := s.store.(accountIdentityLookup)
	if !ok {
		return "", nil
	}
	identity, err := lookup.LookupAccountIdentityByProvider(ctx, accountID, "github")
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
	method := ""
	switch route {
	case "me":
		method = http.MethodGet
	case "attribute", "claim-code", "convert-to-credit":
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
	s.proxyInternalAccountRoute(w, r, validation.AccountID, method, affiliateUpstreamPrefix, route, func(payload []byte) {
		if route == "convert-to-credit" {
			s.notePrepaid(r.Context(), validation.AccountID)
		}
	})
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
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<10))
	if err != nil {
		drainIfMaxBytesExceeded(w, r, err, 4<<10+1)
		writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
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
	var body []byte
	if method == http.MethodPost {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, affiliateProxyMaxBody))
		if err != nil {
			drainIfMaxBytesExceeded(w, r, err, affiliateProxyMaxBody+1)
			writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
			return
		}
		body = raw
	}
	ctx, cancel := context.WithTimeout(r.Context(), s.policy().CoordinatorTimeout())
	defer cancel()
	upReq, err := s.buildCoordinatorAccountRequest(ctx, method, upstreamPrefix, route, body, accountID, "", "")
	if err != nil {
		if errors.Is(err, errAccountIdentityLookup) {
			writeError(w, http.StatusInternalServerError, "server_error", "identity_lookup_failed", "Could not load account identity")
			return
		}
		writeError(w, http.StatusBadGateway, "api_error", "upstream_error", "Could not reach coordinator account service")
		return
	}
	if method == http.MethodPost {
		upReq.Header.Set("Content-Type", "application/json")
	}
	upReq.Header.Set("X-Request-ID", requestID(r))
	resp, err := s.client.Do(upReq)
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "upstream_error", "Could not reach coordinator account service")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusUnauthorized {
		writeError(w, http.StatusBadGateway, "api_error", "upstream_error", "Could not reach coordinator account service")
		return
	}
	payload, err := io.ReadAll(io.LimitReader(resp.Body, stakeProxyMaxResult+1))
	if err != nil || len(payload) > stakeProxyMaxResult {
		writeError(w, http.StatusBadGateway, "api_error", "upstream_error", "Could not reach coordinator account service")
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
	ghID, err := s.lookupGitHubUserIDHeader(ctx, accountID)
	if err != nil {
		return nil, fmt.Errorf("%w: github: %v", errAccountIdentityLookup, err)
	}
	walletChain, walletAddress := overrideChain, overrideAddr
	if walletChain == "" && walletAddress == "" {
		walletChain, walletAddress, err = s.lookupWalletIdentityHeaders(ctx, accountID)
		if err != nil {
			return nil, fmt.Errorf("%w: wallet: %v", errAccountIdentityLookup, err)
		}
	}
	target := strings.TrimRight(s.coordinatorBuyerURL(), "/") + upstreamPrefix + route
	upReq, err := newInternalUpstreamRequest(ctx, method, target, upstreamPrefix, body)
	if err != nil {
		return nil, err
	}
	upReq.Header.Set("Authorization", "Bearer "+s.cfg.Coordinator.UpstreamCoordinatorBearer())
	upReq.Header.Set(affiliateAccountHeader, accountID)
	if ghID != "" {
		upReq.Header.Set(affiliateGitHubHeader, ghID)
	}
	if walletChain != "" && walletAddress != "" {
		upReq.Header.Set(internalWalletChainHeader, walletChain)
		upReq.Header.Set(internalWalletAddressHeader, walletAddress)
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
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 32<<10))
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
