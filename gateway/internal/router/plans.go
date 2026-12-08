package router

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
)

const (
	plansProxyPath      = "/v1/plans"
	plansProxyPrefix    = "/v1/plans/"
	plansUpstreamPrefix = "/internal/plans/"
)

func (s *Server) handlePlansProxy(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == plansProxyPath || r.URL.Path == plansProxyPrefix || r.URL.Path == plansProxyPrefix+"catalog" {
		s.handlePublicPlansCatalog(w, r)
		return
	}
	route := strings.TrimPrefix(r.URL.Path, plansProxyPrefix)
	method := ""
	switch route {
	case "me":
		method = http.MethodGet
	case "subscribe", "cancel":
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
	s.proxyInternalAccountRoute(w, r, validation.AccountID, method, plansUpstreamPrefix, route, func(_ []byte) {
		if route == "subscribe" {
			s.notePrepaid(r.Context(), validation.AccountID)
		}
	})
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
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.CoordinatorTimeout())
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
	setNoStoreHeaders(w.Header())
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(payload)
}
