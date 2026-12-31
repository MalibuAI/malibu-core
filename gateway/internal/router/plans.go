package router

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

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
	// plansBuyerClientIPHeader carries the gateway-derived buyer IP on
	// unlimited/checkout only, for consent-gated Meta CAPI matching (never
	// derived from Stripe webhook calls).
	plansBuyerClientIPHeader = "X-MacProvider-Buyer-IP"
	// plansAccountVerifiedHeader carries whether the account holds a verified
	// identity (github, google, apple, or email) on /internal/plans/me, never
	// forwarded from client input.
	plansAccountVerifiedHeader = "X-MacProvider-Account-Verified"
)

// recoverableLoginProviders are the sign-in methods that can get a key back
// for an account in a new browser: OAuth (GitHub, Google) and wallet login.
// An instant-signup email identity is not one: no sign-in reuses it.
var recoverableLoginProviders = []string{"github", "google", "apple", "email", "evm", "solana"}

// buyerEmailProviders are the identities whose email is verified by the
// provider, in the order they are preferred for the Stripe Customer.
var buyerEmailProviders = []string{"github", "google", "apple", "email"}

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
	case "pass/status":
		method = http.MethodGet
		rpmLimit = plansMeRateLimitRPM
	case "subscribe", "cancel",
		"unlimited/checkout", "unlimited/cancel", "unlimited/resume", "unlimited/seats", "unlimited/portal", "unlimited/activate",
		"pass/checkout", "pass/cancel":
		method = http.MethodPost
		rpmLimit = plansMutateLimitRPM
	case "pass/waitlist":
		// GET the account's place in the line, or POST to join it.
		method = http.MethodPost
		rpmLimit = plansMutateLimitRPM
		if r.Method == http.MethodGet {
			method = http.MethodGet
			rpmLimit = plansMeRateLimitRPM
		}
	case "pass/payg-fallback":
		method = http.MethodPost
		rpmLimit = plansMutateLimitRPM
		if r.Method == http.MethodPut {
			method = http.MethodPut
		}
	case "unlimited/busy-behavior":
		// GET or PUT the account's Unlimited busy behavior.
		method = http.MethodGet
		rpmLimit = plansMeRateLimitRPM
		if r.Method == http.MethodPut {
			method = http.MethodPut
			rpmLimit = plansMutateLimitRPM
		}
	default:
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not Found")
		return
	}
	if r.Method != method {
		allow := method
		if route == "unlimited/busy-behavior" {
			allow = "GET, PUT"
		} else if route == "pass/payg-fallback" {
			allow = "POST, PUT"
		} else if route == "pass/waitlist" {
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
	if s.plansLimits != nil && rpmLimit > 0 {
		decision := s.plansLimits.allowPerMinute(validation.AccountID+"|"+route+"|"+method, rpmLimit, s.now())
		if !decision.Admitted {
			w.Header().Set("Retry-After", strconv.Itoa(decision.RetryAfterSeconds))
			setNoStoreHeaders(w.Header())
			writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many plan requests")
			return
		}
	}
	if route == "me" {
		s.syncAccountIdentityAsync(validation.AccountID, false)
	}
	if (route == "unlimited/busy-behavior" && method == http.MethodPut) || route == "pass/payg-fallback" {
		// Turning on PAYG overflow/fallback lets every key of the account spend
		// credits: a restricted key (a budget, a model allowlist or a spend
		// alert: an agent's, SPEC-052-R006) must not change it. Fail closed
		// when the restrictions cannot be read.
		locked, err := s.keyRevokeLocked(r.Context(), validation.AccountID, validation.KeyID, requestID(r))
		if err != nil {
			setNoStoreHeaders(w.Header())
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Could not check the key's restrictions; try again shortly")
			return
		}
		if locked {
			setNoStoreHeaders(w.Header())
			writeKeyBudgetLocked(w)
			return
		}
	}
	var body []byte
	if method == http.MethodPost || method == http.MethodPut {
		raw, ok := readBoundedBody(w, r, plansProxyMaxBody)
		if !ok {
			return
		}
		body = raw
	}
	// Every way to buy the Unlimited Plan (card checkout, balance activation,
	// balance subscribe) needs a recoverable sign-in.
	if route == "unlimited/checkout" || route == "unlimited/activate" || (route == "subscribe" && subscribesUnlimited(body)) {
		if !s.unlimitedSignInGate(r.Context(), w, validation.AccountID) {
			return
		}
	}
	if route == "pass/checkout" {
		if s.plansLimits != nil {
			ip := strings.TrimSpace(s.clientIP(r))
			if ip == "" {
				ip = "unknown"
			}
			decision := s.plansLimits.allowPerMinute("pass_checkout_ip|"+ip, plansMutateLimitRPM, s.now())
			if !decision.Admitted {
				w.Header().Set("Retry-After", strconv.Itoa(decision.RetryAfterSeconds))
				setNoStoreHeaders(w.Header())
				writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many Pass checkout requests")
				return
			}
		}
		if !s.passReputationGate(r.Context(), w, r, validation.AccountID, body) {
			return
		}
	}
	var extraHeaders map[string]string
	if route == "me" {
		// rejectEphemeralTokensForBilling already rejected demo tokens and wallet
		// sessions above, so derive verification strictly from the validated
		// account principal rather than raw request headers.
		accountVerified := false
		if validation.AccountID != "" && !strings.HasPrefix(validation.AccountID, "demo:") {
			accountVerified = s.accountHasVerifiedIdentity(r.Context(), validation.AccountID)
		}
		extraHeaders = map[string]string{
			plansAccountVerifiedHeader: strconv.FormatBool(accountVerified),
		}
	}
	if route == "pass/checkout" || route == "pass/waitlist" {
		if email := s.unlimitedBuyerEmail(r.Context(), validation.AccountID); email != "" {
			extraHeaders = map[string]string{plansBuyerEmailHeader: email}
		}
		if route == "pass/checkout" {
			if addr, err := netip.ParseAddr(strings.TrimSpace(s.clientIP(r))); err == nil && addr.Zone() == "" {
				if extraHeaders == nil {
					extraHeaders = map[string]string{}
				}
				extraHeaders[plansBuyerClientIPHeader] = addr.Unmap().String()
			}
		}
	}
	if route == "pass/waitlist" {
		if extraHeaders == nil {
			extraHeaders = map[string]string{}
		}
		s.addPassWaitlistFacts(r.Context(), extraHeaders, validation.AccountID, requestID(r))
	}
	if route == "unlimited/checkout" {
		if bodyHasPromoCode(body) && !s.promoGate(r.Context(), w, validation.AccountID) {
			return
		}
		if email := s.unlimitedBuyerEmail(r.Context(), validation.AccountID); email != "" {
			extraHeaders = map[string]string{plansBuyerEmailHeader: email}
		}
		if ua := truncateUTF8Bytes(strings.TrimSpace(r.UserAgent()), 512); ua != "" {
			if extraHeaders == nil {
				extraHeaders = map[string]string{}
			}
			extraHeaders["User-Agent"] = ua
		}
		if addr, err := netip.ParseAddr(strings.TrimSpace(s.clientIP(r))); err == nil && addr.Zone() == "" {
			if extraHeaders == nil {
				extraHeaders = map[string]string{}
			}
			extraHeaders[plansBuyerClientIPHeader] = addr.Unmap().String()
		}
	}
	hashes, ok := s.planSignInHashes(r.Context(), w, validation.AccountID, method, route)
	if !ok {
		return
	}
	if hashes != "" {
		if extraHeaders == nil {
			extraHeaders = map[string]string{}
		}
		extraHeaders[signInHashesHeader] = hashes
	}
	s.proxyInternalPlansRoute(w, r, validation.AccountID, method, route, body, extraHeaders, func(_ []byte) {
		if route == "subscribe" || route == "unlimited/activate" {
			s.notePrepaid(r.Context(), validation.AccountID)
		}
	})
}

// truncateUTF8Bytes strips invalid UTF-8 sequences and truncates s to at most
// maxBytes on a valid UTF-8 rune boundary.
func truncateUTF8Bytes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	s = strings.ToValidUTF8(s, "")
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

// bodyHasPromoCode reports a JSON body that names a promo code.
func bodyHasPromoCode(body []byte) bool {
	var req struct {
		PromoCode string `json:"promo_code"`
	}
	_ = json.Unmarshal(body, &req)
	return strings.TrimSpace(req.PromoCode) != ""
}

// subscribesUnlimited reports a subscribe body for the Unlimited tier,
// matched the way the coordinator matches it (trimmed, case-insensitive).
// A body that does not parse is left for the coordinator to refuse.
func subscribesUnlimited(body []byte) bool {
	var req struct {
		Tier string `json:"tier"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(req.Tier), "unlimited")
}

func (s *Server) unlimitedSignInGate(ctx context.Context, w http.ResponseWriter, accountID string) bool {
	return s.verifiedSignInGate(ctx, w, accountID, writeUnlimitedSignInRequired)
}

// verifiedSignInGate refuses keyless prepaid_ and instant-signup acct_inst_
// accounts with no GitHub, Google or wallet identity: their only key lives in
// one browser, so a lost key would strand a paid plan or allow promo farming.
// Accounts made by OAuth or wallet login pass without a lookup. It fails closed
// and writes the error response itself when it returns false.
func (s *Server) verifiedSignInGate(ctx context.Context, w http.ResponseWriter, accountID string, onForbidden func(http.ResponseWriter)) bool {
	if !isPrepaidAccount(accountID) && !isInstantSignupAccount(accountID) {
		return true
	}
	lookup, ok := s.store.(accountIdentityLookup)
	if !ok {
		// A store that cannot read identities is a server fault, not the
		// buyer's: refuse (fail closed) with a retryable 503, not a 403.
		slog.Error("verified sign-in gate: store has no identity lookup; refusing keyless request")
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Could not check the account's sign-in; try again shortly")
		return false
	}
	for _, provider := range recoverableLoginProviders {
		identity, err := lookup.LookupAccountIdentityByProvider(ctx, accountID, provider)
		if err == nil {
			if strings.TrimSpace(identity.ProviderUserID) != "" {
				return true
			}
			continue
		}
		if !errors.Is(err, storage.ErrNotFound) {
			slog.Warn("verified sign-in gate: identity lookup failed", "error", err)
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "plans_unavailable", "Could not check the account's sign-in; try again shortly")
			return false
		}
	}
	onForbidden(w)
	return false
}

// unlimitedBuyerEmail returns the account's verified GitHub (else Google)
// email for the Stripe Customer, or "". Best effort: a read error only means
// no email.
func (s *Server) unlimitedBuyerEmail(ctx context.Context, accountID string) string {
	lookup, ok := s.store.(accountIdentityLookup)
	if !ok {
		return ""
	}
	for _, provider := range buyerEmailProviders {
		identity, err := lookup.LookupAccountIdentityByProvider(ctx, accountID, provider)
		if err == nil && auth.DeliverableEmail(identity.Email) {
			return identity.Email
		}
	}
	return ""
}

func writeUnlimitedSignInRequired(w http.ResponseWriter) {
	setNoStoreHeaders(w.Header())
	writeError(w, http.StatusForbidden, "permission_error", "unlimited_sign_in_required",
		"Sign in to Malibu Console with GitHub, Google, or a crypto wallet to buy the Unlimited Plan. Keyless and instant-signup keys cannot buy it because a lost key cannot be recovered.")
}

func (s *Server) proxyInternalPlansRoute(w http.ResponseWriter, r *http.Request, accountID, method, route string, body []byte, extraHeaders map[string]string, onSuccess func([]byte)) {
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
	if method == http.MethodPost || method == http.MethodPut {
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
		w.Header().Set("Cache-Control", plansCatalogCacheControl(cached, now))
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
		s.plansCatalogExpiresAt = now.Add(plansCatalogTTL(copied, now))
		s.plansCatalogMu.Unlock()
		w.Header().Set("Cache-Control", plansCatalogCacheControl(copied, now))
	} else {
		setNoStoreHeaders(w.Header())
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(payload)
}

const (
	plansCatalogSaleTTL = 30 * time.Second
	plansCatalogMinTTL  = 10 * time.Second
)

// plansCatalogTTL is how long a catalog may be served. A Pass sale changes at
// known times, and its seats go fast, so a catalog is not kept across a step of
// a sale, and only briefly while one runs or is about to open.
func plansCatalogTTL(payload []byte, now time.Time) time.Duration {
	var c struct {
		Pass struct {
			Tiers []struct {
				Sale *struct {
					Phase    string    `json:"phase"`
					StartsAt time.Time `json:"starts_at_utc"`
				} `json:"sale"`
			} `json:"tiers"`
		} `json:"pass"`
	}
	ttl := plansCatalogCacheTTL
	if json.Unmarshal(payload, &c) != nil {
		return ttl
	}
	for _, t := range c.Pass.Tiers {
		switch {
		case t.Sale == nil:
		case t.Sale.Phase == "planned" && t.Sale.StartsAt.After(now):
			ttl = min(ttl, t.Sale.StartsAt.Sub(now))
		default:
			ttl = min(ttl, plansCatalogSaleTTL)
		}
	}
	return max(ttl, plansCatalogMinTTL)
}

func plansCatalogCacheControl(payload []byte, now time.Time) string {
	return "public, max-age=" + strconv.Itoa(int(plansCatalogTTL(payload, now).Seconds()))
}
