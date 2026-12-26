package main

import (
	"context"
	"net/http"
	"path"
	"strings"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog"
)

// The gateway-facing /internal/* routes are split across the two public
// listeners: the wrappers of the buyer handler serve some prefixes (prepaid,
// activity, affiliate, payout account, plans, promos, ...), the provider mux
// serves the rest (routed and media billing, seller ledger, sticky and
// routing metadata, gateway policy, EHBP keys, settlement finality and
// receipts, creator trust pools). The internal listener serves all of them
// from one port that the public reverse proxy never forwards to.
//
// It does so without a route table of its own: a request goes through the
// buyer handler chain, and the base of that chain hands any /internal/* path
// no buyer wrapper took to the provider mux instead of the buyer server. So
// a route is served on the internal listener exactly where a gateway reaches
// it today, and a new route needs no change here.

// mdmInternalPrefix holds the MDM webhooks. The local MDM server calls them
// on the provider listener, so they stay there and are not gateway routes.
const mdmInternalPrefix = "/internal/mdm/"

type gatewayInternalListenerKey struct{}

// onGatewayInternalListener reports whether the request came in on the
// internal listener. Only newGatewayInternalHandler sets the mark; a client
// cannot.
func onGatewayInternalListener(r *http.Request) bool {
	v, _ := r.Context().Value(gatewayInternalListenerKey{}).(bool)
	return v
}

// withGatewayInternalFallback is the base of the buyer handler chain. On the
// internal listener it sends what reaches it to the provider mux; on the
// buyer listener it serves the buyer server as before.
func withGatewayInternalFallback(buyerBase, providerHandler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if onGatewayInternalListener(r) {
			providerHandler.ServeHTTP(w, r)
			return
		}
		buyerBase.ServeHTTP(w, r)
	})
}

// cleanedPath cleans p the way the muxes do: rooted, dot segments and
// doubled slashes removed.
func cleanedPath(p string) string {
	if p == "" {
		return "/"
	}
	if p[0] != '/' {
		p = "/" + p
	}
	return path.Clean(p)
}

// requestPaths returns the forms of the request path a decision must hold
// for: decoded and escaped, each cleaned and as sent. ServeMux routes on the
// cleaned escaped form (where %2F stays inside one segment), does not clean
// CONNECT paths, and handlers read the decoded form.
func requestPaths(r *http.Request) []string {
	rooted := func(p string) string {
		if p == "" || p[0] != '/' {
			return "/" + p
		}
		return p
	}
	return []string{
		cleanedPath(r.URL.Path), cleanedPath(r.URL.EscapedPath()),
		rooted(r.URL.Path), rooted(r.URL.EscapedPath()),
	}
}

func isInternalPath(p string) bool {
	return p == "/internal" || strings.HasPrefix(p, "/internal/")
}

func isMDMPath(p string) bool {
	return strings.HasPrefix(p+"/", mdmInternalPrefix)
}

// isGatewayInternalRequest: every form of the path is /internal/* and none
// is an MDM webhook.
func isGatewayInternalRequest(r *http.Request) bool {
	for _, p := range requestPaths(r) {
		if !isInternalPath(p) || isMDMPath(p) {
			return false
		}
	}
	return true
}

// anyInternalPath: some form of the path is /internal/*; allMDM: every form
// is an MDM webhook path.
func anyInternalPath(r *http.Request) (anyInternal, allMDM bool) {
	allMDM = true
	for _, p := range requestPaths(r) {
		if isInternalPath(p) {
			anyInternal = true
		}
		if !isMDMPath(p) {
			allMDM = false
		}
	}
	return anyInternal, allMDM
}

func writeInternalNotFound(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","code":"not_found","message":"Not found"}}`))
}

// newGatewayInternalHandler serves the gateway /internal/* routes, and only
// those, for the internal listener. buyerHandler is the full buyer handler
// chain, whose base is withGatewayInternalFallback.
func newGatewayInternalHandler(buyerHandler http.Handler, requests *prometheus.CounterVec) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isGatewayInternalRequest(r) {
			writeInternalNotFound(w)
			return
		}
		countGatewayInternalRequest(requests, "internal")
		buyerHandler.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), gatewayInternalListenerKey{}, true)))
	})
}

// withoutGatewayInternalRoutes answers 404 on a public listener for every
// request with any form of its path under /internal/. keepMDM keeps the MDM
// webhooks (provider listener only).
func withoutGatewayInternalRoutes(h http.Handler, keepMDM bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if anyInternal, mdm := anyInternalPath(r); anyInternal {
			if !(keepMDM && mdm) {
				writeInternalNotFound(w)
				return
			}
		}
		h.ServeHTTP(w, r)
	})
}

// withGatewayInternalRequestCount counts gateway /internal/* requests that
// arrive on a public listener, so an operator can see when none do any more.
func withGatewayInternalRequestCount(h http.Handler, listener string, requests *prometheus.CounterVec) http.Handler {
	if requests == nil {
		return h
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isGatewayInternalRequest(r) {
			countGatewayInternalRequest(requests, listener)
		}
		h.ServeHTTP(w, r)
	})
}

func countGatewayInternalRequest(requests *prometheus.CounterVec, listener string) {
	if requests != nil {
		requests.WithLabelValues(listener).Inc()
	}
}

// publicListenerHandlers returns the handlers of the provider and buyer
// listeners: unchanged (but counted) while
// listen.internal_routes_on_public_ports is true, otherwise without the
// gateway /internal/* routes.
func publicListenerHandlers(listen config.ListenConfig, providerHandler, buyerHandler http.Handler, requests *prometheus.CounterVec) (http.Handler, http.Handler) {
	if listen.InternalRoutesOnPublicPorts {
		return withGatewayInternalRequestCount(providerHandler, "provider", requests),
			withGatewayInternalRequestCount(buyerHandler, "buyer", requests)
	}
	return withoutGatewayInternalRoutes(providerHandler, true), withoutGatewayInternalRoutes(buyerHandler, false)
}

// gatewayInternalMetrics are the counters the rollout steps are gated on.
type gatewayInternalMetrics struct {
	// requests counts gateway /internal/* requests by listener
	// (internal, buyer, provider).
	requests *prometheus.CounterVec
	// payoutRequests counts seller-ledger and payout-account requests a
	// gateway credential opened, by route (seller_ledger, payout_account)
	// and credential (payout_token, general_token).
	payoutRequests *prometheus.CounterVec
	// holdSellers counts hold-seller records and closes that name a seller,
	// by outcome (recorded, matched, legacy_unbound, mismatch).
	holdSellers *prometheus.CounterVec
	// unlimitedPaced counts Unlimited paced refusals by internal reason.
	unlimitedPaced *prometheus.CounterVec
}

func registerGatewayInternalMetrics(reg prometheus.Registerer) gatewayInternalMetrics {
	m := gatewayInternalMetrics{
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "coordinator_gateway_internal_requests_total",
			Help: "Gateway /internal/* requests by the listener they arrived on (internal, buyer, provider).",
		}, []string{"listener"}),
		payoutRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "coordinator_gateway_payout_routes_requests_total",
			Help: "Seller-ledger and payout-account requests opened by a gateway credential, by route and credential (payout_token, general_token).",
		}, []string{"route", "credential"}),
		holdSellers: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "coordinator_routed_hold_seller_total",
			Help: "Routed hold seller records and closes that name a seller, by outcome (recorded, matched, legacy_unbound, mismatch).",
		}, []string{"outcome"}),
		unlimitedPaced: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "coordinator_unlimited_paced_refusals_total",
			Help: "Unlimited slow-lane and daily-boundary paced refusals by closed-vocabulary internal reason.",
		}, []string{"reason"}),
	}
	if reg != nil {
		reg.MustRegister(m.requests, m.payoutRequests, m.holdSellers, m.unlimitedPaced)
	}
	for _, r := range billing.UnlimitedPaceReasons {
		m.unlimitedPaced.WithLabelValues(r)
	}
	m.unlimitedPaced.WithLabelValues("unknown")
	for _, o := range []string{"recorded", "matched", "legacy_unbound", "mismatch"} {
		m.holdSellers.WithLabelValues(o)
	}
	for _, l := range []string{"internal", "buyer", "provider"} {
		m.requests.WithLabelValues(l)
	}
	for _, route := range []string{"seller_ledger", "payout_account"} {
		for _, cred := range []string{"payout_token", "general_token"} {
			m.payoutRequests.WithLabelValues(route, cred)
		}
	}
	return m
}

// holdSellerCounter returns the hook that counts one hold-seller outcome.
func (m gatewayInternalMetrics) holdSellerCounter() func(string) {
	if m.holdSellers == nil {
		return nil
	}
	return func(outcome string) { m.holdSellers.WithLabelValues(outcome).Inc() }
}

// unlimitedPacedCounter returns the hook that counts one Unlimited paced
// refusal by normalized internal reason.
func (m gatewayInternalMetrics) unlimitedPacedCounter() func(string) {
	if m.unlimitedPaced == nil {
		return nil
	}
	return func(reason string) {
		m.unlimitedPaced.WithLabelValues(billing.NormalizeUnlimitedPaceReason(reason)).Inc()
	}
}

// payoutRouteCounter returns the hook that counts one payout-route request
// opened by the given credential.
func (m gatewayInternalMetrics) payoutRouteCounter(route, credential string) func() {
	if m.payoutRequests == nil {
		return nil
	}
	return m.payoutRequests.WithLabelValues(route, credential).Inc
}

// logGatewayInternalRouting records where the gateway routes are served and
// which credential opens the payout routes. No log line carries a secret or
// any property of one.
func logGatewayInternalRouting(logger zerolog.Logger, cfg config.Config) {
	listen := cfg.Listen
	switch {
	case listen.InternalPort == 0:
		logger.Warn().
			Str("event", "gateway_internal_listener").
			Msg("listen.internal_port is not set: gateway /internal/* routes are served on the buyer and provider listeners only")
	case listen.InternalRoutesOnPublicPorts:
		logger.Warn().
			Str("event", "gateway_internal_listener").
			Int("internal_port", listen.InternalPort).
			Msg("gateway /internal/* routes are served on the internal listener and still on the buyer and provider listeners; set listen.internal_routes_on_public_ports=false once every gateway uses the internal listener")
	default:
		logger.Info().
			Str("event", "gateway_internal_listener").
			Int("internal_port", listen.InternalPort).
			Msg("gateway /internal/* routes are served on the internal listener only")
	}
	switch {
	case strings.TrimSpace(cfg.Auth.GatewayPayoutToken) == "":
		logger.Warn().
			Str("event", "gateway_payout_token").
			Msg("auth.gateway_payout_token is not set: the seller-ledger and payout-account routes accept the general gateway service token")
	case cfg.Auth.GatewayPayoutRollout:
		logger.Warn().
			Str("event", "gateway_payout_token").
			Msg("the seller-ledger and payout-account routes accept auth.gateway_payout_token and, for the rollout, the general gateway service token; remove auth.gateway_payout_rollout once the gateway sends the payout token")
	default:
		logger.Info().
			Str("event", "gateway_payout_token").
			Msg("the seller-ledger and payout-account routes accept auth.gateway_payout_token only")
	}
}

// gatewayPayoutRouteCredentials builds the credentials of one payout route
// family (route: seller_ledger or payout_account) from
// config.GatewayPayoutRouteTokens, counting each request by the credential
// that opened it.
func gatewayPayoutRouteCredentials(cfg *config.Config, m gatewayInternalMetrics, route string) auth.GatewayRouteCredentials {
	tokens, rollout := cfg.GatewayPayoutRouteTokens()
	if len(tokens) == 0 && rollout == "" {
		// No gateway credential at all: deny instead of falling back.
		return auth.GatewayRouteCredentials{Tokens: []string{""}}
	}
	tokenCredential := "general_token"
	if strings.TrimSpace(cfg.Auth.GatewayPayoutToken) != "" {
		tokenCredential = "payout_token"
	}
	return auth.GatewayRouteCredentials{
		Tokens:          tokens,
		OnTokenAccept:   m.payoutRouteCounter(route, tokenCredential),
		RolloutToken:    rollout,
		OnRolloutAccept: m.payoutRouteCounter(route, "general_token"),
	}
}
