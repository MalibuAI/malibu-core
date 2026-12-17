package router

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const (
	plansProxyPath      = "/v1/plans"
	plansProxyPrefix    = "/v1/plans/"
	plansUpstreamPrefix = "/internal/plans/"

	plansProxyMaxBody    = 16 << 10
	plansCatalogCacheTTL = 5 * time.Minute
	plansMeRateLimitRPM  = 30
	plansMutateLimitRPM  = 10
)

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
	s.proxyInternalPlansRoute(w, r, validation.AccountID, method, route, func(_ []byte) {
		if route == "subscribe" || route == "unlimited/activate" {
			s.notePrepaid(r.Context(), validation.AccountID)
		}
	})
}

func (s *Server) proxyInternalPlansRoute(w http.ResponseWriter, r *http.Request, accountID, method, route string, onSuccess func([]byte)) {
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
