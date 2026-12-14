package router

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
)

const (
	flopProxyPrefix    = "/v1/flop/"
	flopUpstreamPrefix = "/internal/flop/"
	flopProxyMaxBody   = 16 << 10
)

func (s *Server) handleFlopProxy(w http.ResponseWriter, r *http.Request) {
	route := strings.TrimPrefix(r.URL.Path, flopProxyPrefix)
	var expectedMethod string
	switch route {
	case "my-miners":
		expectedMethod = http.MethodGet
	case "claim/challenge", "claim", "opt-out", "profile":
		expectedMethod = http.MethodPost
	default:
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not Found")
		return
	}
	if r.Method != expectedMethod {
		w.Header().Set("Allow", expectedMethod)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}

	// Opt-out (and opt-out/reenroll challenges) are public rate-limited and authenticated
	// cryptographically via sr25519 signature rather than a Malibu API key.
	if route == "opt-out" {
		rawBody, ok := readBoundedBody(w, r, flopProxyMaxBody)
		if !ok {
			return
		}
		s.proxyPublicFlopPost(w, r, route, rawBody)
		return
	}
	if route == "claim/challenge" {
		rawBody, ok := readBoundedBody(w, r, flopProxyMaxBody)
		if !ok {
			return
		}
		if isPublicFlopChallengeAction(rawBody) {
			s.proxyPublicFlopPost(w, r, route, rawBody)
			return
		}
		s.proxyAuthenticatedFlopRoute(w, r, expectedMethod, route, rawBody)
		return
	}

	var rawBody []byte
	if expectedMethod == http.MethodPost {
		var ok bool
		rawBody, ok = readBoundedBody(w, r, flopProxyMaxBody)
		if !ok {
			return
		}
	}
	s.proxyAuthenticatedFlopRoute(w, r, expectedMethod, route, rawBody)
}

func readBoundedBody(w http.ResponseWriter, r *http.Request, maxBytes int64) ([]byte, bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBytes))
	if err != nil {
		drainIfMaxBytesExceeded(w, r, err, maxBytes+1)
		writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
		return nil, false
	}
	return raw, true
}

func (s *Server) proxyAuthenticatedFlopRoute(w http.ResponseWriter, r *http.Request, method, route string, rawBody []byte) {
	validation, ok := s.rejectEphemeralTokensForBilling(w, r)
	if !ok {
		return
	}
	ghID, err := s.lookupGitHubUserIDHeader(r.Context(), validation.AccountID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "identity_lookup_failed", "Could not load account identity")
		return
	}
	if strings.TrimSpace(ghID) == "" {
		writeError(w, http.StatusForbidden, "permission_error", "github_identity_required", "GitHub-linked Malibu account is required to claim or manage FLOP miners")
		return
	}
	s.forwardFlopUpstream(w, r, method, route, rawBody, validation.AccountID, ghID)
}

func isPublicFlopChallengeAction(rawBody []byte) bool {
	var parsed struct {
		Action string `json:"action"`
	}
	if json.Unmarshal(rawBody, &parsed) != nil {
		return false
	}
	switch strings.TrimSpace(parsed.Action) {
	case "flop_miner_opt_out_v1", "flop_miner_reenroll_v1":
		return true
	default:
		return false
	}
}

func (s *Server) proxyPublicFlopPost(w http.ResponseWriter, r *http.Request, route string, rawBody []byte) {
	if s.publicStatsLimits != nil {
		ip := s.clientIP(r)
		if ip == "" {
			ip = "unknown"
		}
		decision := s.publicStatsLimits.allow(ip+"|/v1/flop/opt-out", s.now())
		if !decision.Admitted {
			w.Header().Set("Retry-After", strconv.Itoa(decision.RetryAfterSeconds))
			setNoStoreHeaders(w.Header())
			writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many FLOP opt-out requests")
			return
		}
	}
	s.forwardFlopUpstream(w, r, http.MethodPost, route, rawBody, "", "")
}

func (s *Server) forwardFlopUpstream(w http.ResponseWriter, r *http.Request, method, route string, body []byte, accountID, ghID string) {
	ctx, cancel := context.WithTimeout(r.Context(), s.policy().CoordinatorTimeout())
	defer cancel()

	target := strings.TrimRight(s.coordinatorBuyerURL(), "/") + flopUpstreamPrefix + route
	upReq, err := newInternalUpstreamRequest(ctx, method, target, flopUpstreamPrefix, body)
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "flop_upstream_error", "Could not reach the FLOP campaign service")
		return
	}
	upReq.Header.Set("Authorization", "Bearer "+s.cfg.Coordinator.UpstreamCoordinatorBearer())
	if method == http.MethodPost {
		upReq.Header.Set("Content-Type", "application/json")
	}
	upReq.Header.Set("X-Request-ID", requestID(r))
	if accountID != "" {
		upReq.Header.Set(affiliateAccountHeader, accountID)
	}
	if ghID != "" {
		upReq.Header.Set(affiliateGitHubHeader, ghID)
	}

	resp, err := s.client.Do(upReq)
	if err != nil {
		writeError(w, http.StatusBadGateway, "api_error", "flop_upstream_error", "Could not reach the FLOP campaign service")
		return
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusUnauthorized {
		writeError(w, http.StatusBadGateway, "api_error", "flop_upstream_error", "Could not reach the FLOP campaign service")
		return
	}
	payload, err := io.ReadAll(io.LimitReader(resp.Body, stakeProxyMaxResult+1))
	if err != nil || len(payload) > stakeProxyMaxResult {
		writeError(w, http.StatusBadGateway, "api_error", "flop_upstream_error", "Could not reach the FLOP campaign service")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	setNoStoreHeaders(w.Header())
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(payload)
}
