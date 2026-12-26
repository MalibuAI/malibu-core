package router

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/sellermarket"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// SPEC-056 seller marketplace API (/v1/seller/*). Balances, wallets and
// payouts live only in the Coordinator seller ledger (SPEC-005 Appendix H);
// the Gateway keeps offers, encrypted keys, health and ml_seller_ keys.

const (
	sellerMaxBodyBytes        = 64 << 10
	sellerMaxModelsPerRequest = 20
	sellerMaxOffersPerAccount = 50
	sellerMaxProbesPerMinute  = 20
	sellerMaxProbeRateEntries = 4096
)

// SellerMarket is the one seller marketplace runtime: the /v1/seller/* API
// and seller routing share its order book and egress client. Every field is
// required: without the Coordinator ledger no wallet is bound and nothing pays.
type SellerMarket struct {
	Store  *sellermarket.Store
	Vault  *sellermarket.Vault
	Book   *sellermarket.OrderBook
	Prober *sellermarket.Prober
	Ledger *sellermarket.LedgerClient
	Client *http.Client // isolated seller egress for routed requests
	// PartnersOnly is the SPEC-056-R006 self-serve switch (PartnersOnly =
	// !seller_marketplace.self_serve after the startup gate): while it is
	// set, only sellers on the ledger's partner track (R007, read through
	// Book) may list offers and have them routed.
	PartnersOnly bool
	// MaxDiscountPercent caps the discount on new prices
	// (seller_marketplace.max_discount_percent); 0 or out of range means
	// sellermarket.SafeMaxDiscountPercent.
	MaxDiscountPercent int

	probeMu           sync.Mutex
	probeHits         map[string][]time.Time
	withdraws         map[string][]time.Time // withdraw budgets, apart from probes
	reportWork        reportWorker
	analyticsInFlight atomic.Int32
	verified          map[string]time.Time // recent passing probes, by account+key+model
}

// WithSellerMarket enables the seller marketplace (see SetSellerMarket).
func WithSellerMarket(sm *SellerMarket) Option {
	return func(s *Server) { s.SetSellerMarket(sm) }
}

// SetSellerMarket installs the seller API and seller routing from one runtime,
// so offer changes made through the API reach the routing order book. nil
// (or an incomplete runtime) turns both off.
func (s *Server) SetSellerMarket(sm *SellerMarket) {
	if sm != nil && (sm.Store == nil || sm.Vault == nil || sm.Book == nil || sm.Prober == nil || sm.Client == nil || sm.Ledger == nil) {
		slog.Warn("seller marketplace runtime incomplete; seller API and routing stay off")
		sm = nil
	}
	if sm == nil { // routing off first, then the API
		s.routerBackend.SetSellerMarketplace(nil, nil)
		s.sellerMarket.Store(nil)
		return
	}
	s.sellerMarket.Store(sm)
	s.routerBackend.SetSellerMarketplace(sm.Book, sm.Client)
}

// MayList reports whether a seller account may discover, list, re-check or
// resume offers: always when self-serve is open, otherwise only sellers the
// last good ledger read put on the partner track (fail closed).
func (sm *SellerMarket) MayList(sellerAccountID string) bool {
	if !sm.PartnersOnly {
		return true
	}
	a, ok := sm.Book.Account(sellerAccountID)
	return ok && a.Track == sellermarket.SellerTrackPartner
}

// sellerStanding is the seller's R007 track and trust level (null for a
// partner) and the level's daily ceiling in credits (0 = none). A seller no
// good ledger read covered has null track and level.
func (sm *SellerMarket) sellerStanding(sellerAccountID string) (track, level *string, ceiling int64) {
	a, ok := sm.Book.Account(sellerAccountID)
	if !ok {
		return nil, nil, 0
	}
	if l := a.Level(); l != "" {
		level = &l
	}
	return &a.Track, level, sm.Book.CeilingCredits(sellerAccountID)
}

// allowProbe is a per-seller and per-IP sliding-minute budget for live
// provider probes, which spend the seller's key and our egress. When the
// table is full of live entries it refuses instead of forgetting budgets.
func (sm *SellerMarket) allowProbe(account, ipBucket string, cost int, now time.Time) bool {
	return sm.allowBudget(&sm.probeHits, account, ipBucket, sellerMaxProbesPerMinute, cost, now)
}

// allowBudget charges cost against per-seller and per-IP sliding-minute
// budgets of limit, kept in table.
func (sm *SellerMarket) allowBudget(table *map[string][]time.Time, account, ipBucket string, limit, cost int, now time.Time) bool {
	if cost <= 0 {
		return true
	}
	if cost > limit {
		return false
	}
	cutoff := now.Add(-time.Minute)
	sm.probeMu.Lock()
	defer sm.probeMu.Unlock()
	if *table == nil {
		*table = make(map[string][]time.Time)
	}
	hits := *table
	prune := func(k string) int {
		kept := hits[k][:0]
		for _, t := range hits[k] {
			if t.After(cutoff) {
				kept = append(kept, t)
			}
		}
		if len(kept) == 0 {
			delete(hits, k)
		} else {
			hits[k] = kept
		}
		return len(kept)
	}
	keys := []string{"acct:" + account, "ip:" + ipBucket}
	for _, k := range keys {
		if prune(k)+cost > limit {
			return false
		}
	}
	if len(hits)+len(keys) > sellerMaxProbeRateEntries {
		for k := range hits {
			prune(k)
		}
		if len(hits)+len(keys) > sellerMaxProbeRateEntries {
			return false
		}
	}
	for _, k := range keys {
		for i := 0; i < cost; i++ {
			hits[k] = append(hits[k], now)
		}
	}
	return true
}

func (s *Server) mountSellerRoutes(mux *http.ServeMux) {
	route := func(path string, methods ...string) {
		mux.Handle(path, s.withCORSMethods(methods, s.sellerRoute(methods)))
	}
	route("/v1/seller/providers", http.MethodGet)
	route("/v1/seller/auth/challenge", http.MethodPost)
	route("/v1/seller/auth/keys", http.MethodPost)
	route("/v1/seller/auth/keys/current", http.MethodDelete)
	route("/v1/seller/reports/stolen-key", http.MethodPost)
	// Operator analytics, R008 deny list, and R009 report cases (operator bearer).
	mux.HandleFunc("/admin/seller/reports", s.handleAdminSellerReports)
	mux.HandleFunc("/admin/seller/analytics", s.handleAdminSellerAnalytics)
	mux.HandleFunc("/admin/seller/denylist", s.handleAdminSellerDenylist)
	mux.HandleFunc("/admin/seller/denylist/remove", s.handleAdminSellerDenylistRemove)
	route("/v1/seller/discover", http.MethodPost)
	route("/v1/seller/offers", http.MethodGet, http.MethodPost)
	route("/v1/seller/offers/bulk", http.MethodPost)
	route("/v1/seller/offers/", http.MethodPatch, http.MethodDelete, http.MethodPost)
	route("/v1/seller/payout-wallet", http.MethodPost)
	route("/v1/seller/earnings", http.MethodGet)
	route("/v1/seller/health-log", http.MethodGet)
	route("/v1/seller/payouts", http.MethodGet)
	route("/v1/seller/payouts/withdraw", http.MethodPost)
	route("/v1/seller/payouts/convert-credits", http.MethodPost)
}

// sellerAuth is an authenticated seller: a GitHub console account or the
// wallet account of a SIWE-minted ml_seller_ key (Wallet set).
type sellerAuth struct {
	AccountID string
	Wallet    string
}

func (s *Server) sellerRoute(methods []string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		setNoStoreHeaders(w.Header())
		allowed := false
		for _, m := range methods {
			allowed = allowed || r.Method == m
		}
		if !allowed {
			w.Header().Set("Allow", strings.Join(methods, ", "))
			writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		sm := s.sellerMarket.Load()
		if sm != nil && r.URL.Path == "/v1/seller/auth/keys/current" {
			// Revoking only lowers access, so Sign out works while the
			// marketplace kill switch is on.
			s.handleSellerRevokeCurrentKey(w, r, sm)
			return
		}
		if sm == nil || s.sellerMarketplacePaused() {
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "seller_marketplace_unavailable", "Seller marketplace is not enabled")
			return
		}
		path := strings.TrimPrefix(r.URL.Path, "/v1/seller/")
		switch path {
		case "providers":
			writeJSON(w, http.StatusOK, map[string]any{
				"providers": publicSellerProviders(s.sellerProviders()), "buyback_factor": bpsFactor(sellermarket.DefaultBuybackBps),
				"min_multiplier": bpsFactor(sm.floorBps()), "max_multiplier": bpsFactor(sellermarket.MaxCostMultiplierBps),
				"min_discount_percent": sellermarket.MinDiscountPercent, "max_discount_percent": sm.maxDiscount(),
				"default_discount_percent": min(sellermarket.DefaultDiscountPercent, sm.maxDiscount()), "marketplace_fee_bps": sellermarket.MarketplaceFeeBps,
				"payout_chain_id": 8453, "payout_token": "USDC", "self_serve": !sm.PartnersOnly, "seller_terms_version": sellermarket.SellerTermsVersion,
				"market_summary": sm.Book.MarketSummary(sellermarket.MinDiscountPercent, sm.maxDiscount()),
			})
			return
		case "auth/challenge":
			s.handleSellerChallenge(w, r, sm)
			return
		case "auth/keys":
			s.handleSellerMintKey(w, r, sm)
			return
		case "reports/stolen-key":
			s.handleSellerStolenKeyReport(w, r, sm)
			return
		}
		a, ok := s.authenticateSeller(w, r, sm)
		if !ok {
			return
		}
		if sellerListingRequest(path, r) && !sm.MayList(a.AccountID) {
			writeError(w, http.StatusForbidden, "permission_error", "seller_self_serve_closed", "Selling is open to invited partners only for now")
			return
		}
		switch {
		case path == "discover":
			s.handleSellerDiscover(w, r, sm, a)
		case path == "offers" && r.Method == http.MethodGet:
			s.handleSellerListOffers(w, r, sm, a)
		case path == "offers" || path == "offers/bulk":
			s.handleSellerCreateOffers(w, r, sm, a, path == "offers/bulk")
		case strings.HasPrefix(path, "offers/"):
			s.handleSellerOfferItem(w, r, sm, a, strings.TrimPrefix(path, "offers/"))
		case path == "payout-wallet":
			s.handleSellerPayoutWallet(w, r, sm, a)
		case path == "earnings":
			s.handleSellerEarnings(w, r, sm, a)
		case path == "health-log":
			events, err := sm.Store.ListHealthLog(r.Context(), a.AccountID, 50)
			if err != nil {
				writeError(w, http.StatusInternalServerError, "server_error", "health_log_failed", "Could not load health log")
				return
			}
			if events == nil {
				events = []sellermarket.HealthLogEvent{}
			}
			writeJSON(w, http.StatusOK, map[string]any{"events": events})
		case path == "payouts":
			s.handleSellerPayouts(w, r, sm, a)
		case path == "payouts/withdraw":
			s.handleSellerWithdraw(w, r, sm, a)
		case path == "payouts/convert-credits":
			s.handleSellerConvertCredits(w, r, sm, a)
		default:
			writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not found")
		}
	})
}

// sellerListingRequest reports whether a request unconditionally puts an offer
// up for routing (discover, create, check-again; handleSellerOfferItem returns
// 404 for any other sub-action and no /restore route exists). The self-serve switch
// refuses these for non-partners; PATCH activation is checked in
// handleSellerOfferItem after JSON decoding so whitespace-padded statuses are
// handled identically to the store, and reads, pause, earnings and withdrawals
// stay open so no seller is cut off from money already earned.
func sellerListingRequest(path string, r *http.Request) bool {
	switch {
	case path == "discover", path == "offers/bulk":
		return true
	case path == "offers":
		return r.Method == http.MethodPost
	case strings.HasPrefix(path, "offers/"):
		return r.Method == http.MethodPost && strings.HasSuffix(path, "/check-again")
	}
	return false
}

// authenticateSeller accepts only a SIWE-minted ml_seller_ key or a GitHub
// console account key; demo tokens, wallet sessions, budgeted inference
// sub-keys and accounts without a GitHub identity can never manage offers or
// withdraw.
func (s *Server) authenticateSeller(w http.ResponseWriter, r *http.Request, sm *SellerMarket) (sellerAuth, bool) {
	if token, _ := extractBearerToken(r.Header.Get("Authorization")); sellermarket.IsSellerAPIKey(token) {
		key, found, err := sellermarket.ValidateSellerAPIKey(r.Context(), sm.Store, token, s.now().UTC())
		if err != nil {
			writeError(w, http.StatusInternalServerError, "server_error", "seller_auth_failed", "Could not validate seller API key")
			return sellerAuth{}, false
		}
		if !found {
			writeError(w, http.StatusUnauthorized, "authentication_error", "invalid_seller_key", "Invalid or revoked seller API key")
			return sellerAuth{}, false
		}
		return sellerAuth{AccountID: key.SellerAccount, Wallet: key.WalletAddress}, true
	}
	v, ok := s.rejectEphemeralTokensForBilling(w, r)
	if !ok {
		return sellerAuth{}, false
	}
	verifiedConsole, err := s.hasVerifiedConsoleSellerIdentity(r.Context(), v.AccountID)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "seller_auth_unavailable", "Could not verify console identity")
		return sellerAuth{}, false
	}
	if !verifiedConsole {
		writeError(w, http.StatusForbidden, "permission_error", "seller_console_auth_required", "Sign in to the console with GitHub or Google, or use a scoped ml_seller_ key")
		return sellerAuth{}, false
	}
	if blocked, err := s.keyRotationBlocked(r.Context(), v.AccountID, v.KeyID, requestID(r)); err != nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "seller_auth_unavailable", "Could not verify key management scope")
		return sellerAuth{}, false
	} else if blocked {
		writeError(w, http.StatusForbidden, "permission_error", "seller_management_key_forbidden", "Budgeted inference keys cannot manage seller offers or payouts")
		return sellerAuth{}, false
	}
	return sellerAuth{AccountID: v.AccountID}, true
}

// hasVerifiedConsoleSellerIdentity reports whether accountID has a verified
// GitHub or Google OAuth identity on file (SPEC-056-R003 v0.4.19). Google
// identities require a non-empty deliverable email (google_oauth.go stores
// email="" when Google reports email_verified: false).
func (s *Server) hasVerifiedConsoleSellerIdentity(ctx context.Context, accountID string) (bool, error) {
	lookup, ok := s.store.(accountIdentityLookup)
	if !ok {
		return false, nil
	}
	if gh, err := lookup.LookupAccountIdentityByProvider(ctx, accountID, "github"); err == nil {
		if strings.TrimSpace(gh.ProviderUserID) != "" {
			return true, nil
		}
	} else if !errors.Is(err, storage.ErrNotFound) {
		return false, err
	}
	if g, err := lookup.LookupAccountIdentityByProvider(ctx, accountID, "google"); err == nil {
		if strings.TrimSpace(g.ProviderUserID) != "" && auth.DeliverableEmail(g.Email) {
			return true, nil
		}
	} else if !errors.Is(err, storage.ErrNotFound) {
		return false, err
	}
	return false, nil
}

// sellerProviders maps the curated allowlist onto Malibu's live, non-TEE
// catalog by model ID only. Malibu's own upstream URLs and model IDs are never
// passed in, so neither this list nor offer validation can reveal which
// vendor serves Malibu a model; upstream IDs come from the curated list.
func (s *Server) sellerProviders() []sellermarket.ProviderSpec {
	var hints []sellermarket.CatalogModelHint
	if s.routerBackend != nil {
		for _, m := range s.routerBackend.orderedModels() {
			if !isTEERoutedModel(m) {
				hints = append(hints, sellermarket.CatalogModelHint{ModelID: m.ID, Aliases: m.Aliases})
			}
		}
	}
	return sellermarket.BuildCatalogProviders(hints)
}

// publicSellerProviders is the unauthenticated providers view: model IDs and
// names only, never the upstream model IDs Malibu routes to. A provider a
// seller cannot list today (not open for live routing, such as direct
// Anthropic, or with no live catalog model) is left out, so no seller picks
// a dead end; it stays on the allowlist and returns once it routes.
func publicSellerProviders(specs []sellermarket.ProviderSpec) []map[string]any {
	out := make([]map[string]any, 0, len(specs))
	for _, p := range specs {
		if !p.LiveRoutingSupported || len(p.SupportedModels) == 0 {
			continue
		}
		models := make([]map[string]string, 0, len(p.SupportedModels))
		for _, m := range p.SupportedModels {
			models = append(models, map[string]string{"model_id": m.ModelID, "display_name": m.DisplayName})
		}
		out = append(out, map[string]any{
			"id": p.ID, "name": p.Name, "category": p.Category, "base_url": p.BaseURL,
			"live_routing_supported": p.LiveRoutingSupported, "verified": p.Verified,
			"key_prefix_hint": p.KeyPrefixHint, "requires_region": p.RequiresRegion,
			"allowed_regions": p.AllowedRegions, "supported_models": models,
		})
	}
	return out
}

func cmpOr(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return strings.TrimSpace(a)
	}
	return strings.TrimSpace(b)
}

// resolveSellerProvider returns the provider with its live catalog models
// and the validated base URL for region.
func (s *Server) resolveSellerProvider(providerID, region string) (sellermarket.ProviderSpec, string, string, string) {
	spec, baseURL, err := sellermarket.ResolveProviderBaseURL(providerID, region)
	switch {
	case errors.Is(err, sellermarket.ErrProviderNotSupported):
		return spec, "", "vendor_not_supported", "That provider isn't on the allowlist."
	case errors.Is(err, sellermarket.ErrProviderProtocol):
		return spec, "", "provider_protocol_unsupported", "That provider is not open for live routing yet."
	case err != nil:
		return spec, "", "invalid_base_url", "Unsupported region or provider base URL."
	}
	spec.SupportedModels = nil
	for _, p := range s.sellerProviders() {
		if p.ID == spec.ID {
			spec.SupportedModels = p.SupportedModels
		}
	}
	return spec, baseURL, "", ""
}

func decodeSellerJSON(w http.ResponseWriter, r *http.Request, dst any, optional bool) bool {
	return decodeSellerJSONMax(w, r, dst, optional, sellerMaxBodyBytes)
}

// decodeSellerJSONMax decodes one strict JSON object of at most limit bytes.
func decodeSellerJSONMax(w http.ResponseWriter, r *http.Request, dst any, optional bool, limit int) bool {
	raw, err := io.ReadAll(io.LimitReader(r.Body, int64(limit)+1))
	if err == nil && len(raw) <= limit {
		if optional && len(bytes.TrimSpace(raw)) == 0 {
			return true
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if dec.Decode(dst) == nil && dec.Decode(&struct{}{}) == io.EOF {
			return true
		}
	}
	writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Invalid or oversized JSON request body")
	return false
}

// writeSIWEError answers 401 for a bad, used, expired or mismatched
// challenge or signature, and a retryable 503 when the store failed.
func writeSIWEError(w http.ResponseWriter, err error) {
	for _, e := range []error{sellermarket.ErrInvalidSIWESignature, sellermarket.ErrChallengeAddressMismatch, sellermarket.ErrInvalidSellerAddress,
		sellermarket.ErrChallengeNotFound, sellermarket.ErrChallengeUsed, sellermarket.ErrChallengeExpired} {
		if errors.Is(err, e) {
			writeError(w, http.StatusUnauthorized, "authentication_error", "siwe_verification_failed", "Wallet signature verification failed")
			return
		}
	}
	writeError(w, http.StatusServiceUnavailable, "service_unavailable", "seller_auth_unavailable", "Could not verify the wallet signature; request a new challenge and sign again")
}

func (s *Server) handleSellerChallenge(w http.ResponseWriter, r *http.Request, sm *SellerMarket) {
	var req struct {
		Address string `json:"address"`
	}
	if !decodeSellerJSON(w, r, &req, false) {
		return
	}
	if _, err := sellermarket.ValidateBaseAddress(req.Address); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_wallet_address", "A valid Base address is required")
		return
	}
	ch, err := sellermarket.CreateSIWEChallenge(r.Context(), sm.Store, req.Address, s.clientIP(r), sellermarket.DefaultMaxChallengesPerIP, s.now().UTC())
	if errors.Is(err, sellermarket.ErrChallengeRateLimited) {
		w.Header().Set("Retry-After", "60")
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "seller_challenge_rate_limited", "Too many open seller challenges from this IP; retry in a minute")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "challenge_store_failed", "Could not create a seller challenge")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"address": ch.WalletAddress, "nonce": ch.Nonce, "message": ch.Message,
		"chain_id": 8453, "expires_at": ch.ExpiresAt.UTC().Format(time.RFC3339),
	})
}

// handleSellerMintKey verifies the SIWE signature, mints a scoped ml_seller_
// key and binds the verified wallet as the seller's payout wallet.
func (s *Server) handleSellerMintKey(w http.ResponseWriter, r *http.Request, sm *SellerMarket) {
	var req struct {
		Address   string `json:"address"`
		Nonce     string `json:"nonce"`
		Signature string `json:"signature"`
		Label     string `json:"label,omitempty"`
		Session   bool   `json:"session,omitempty"`
	}
	if !decodeSellerJSON(w, r, &req, false) {
		return
	}
	token, key, evicted, err := sellermarket.VerifySIWEAndMintKey(r.Context(), sm.Store, req.Address, req.Nonce, req.Signature, req.Label, req.Session, s.now().UTC())
	if errors.Is(err, sellermarket.ErrTooManySellerKeys) {
		writeError(w, http.StatusConflict, "invalid_request_error", "too_many_seller_keys", "Too many active seller keys for this wallet")
		return
	}
	if err != nil {
		writeSIWEError(w, err)
		return
	}
	if deleted, err := s.recloseDeletedSeller(r.Context(), sm, key.SellerAccount); err != nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "seller_auth_unavailable", "Could not create the seller key; try again")
		return
	} else if deleted {
		writeError(w, http.StatusForbidden, "permission_error", "seller_account_deleted", "The seller account of this wallet was deleted")
		return
	}
	if len(evicted) > 0 {
		slog.Info("seller session keys evicted at the key cap", "request_id", requestID(r), "seller_account_id", key.SellerAccount, "evicted", len(evicted))
	}
	bound := false
	if current, ok := boundWallet(r.Context(), sm, key.SellerAccount); ok && strings.EqualFold(current, key.WalletAddress) {
		bound = true // already bound; a rebind could fail while a payout is in flight
	} else if ok && current == "" {
		if _, err := sm.Ledger.BindWallet(r.Context(), key.SellerAccount, key.WalletAddress); err == nil {
			bound = true
			sm.Book.RefreshWallet(r.Context(), key.SellerAccount)
			s.sellerWalletBound(r, key.SellerAccount, key.WalletAddress, "seller_key_mint")
		} else {
			slog.Warn("seller wallet bind after key mint failed", "request_id", requestID(r), "error", err)
		}
	}
	out := map[string]any{
		"api_key": token, "key_id": key.ID, "key_prefix": key.KeyPrefix, "seller_account_id": key.SellerAccount,
		"wallet_address": key.WalletAddress, "payout_wallet_bound": bound, "scope": "seller_only",
		"created_at": key.CreatedAt.UTC().Format(time.RFC3339),
	}
	if !key.ExpiresAt.IsZero() {
		out["expires_at"] = key.ExpiresAt.UTC().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusCreated, out)
}

// handleSellerRevokeCurrentKey: DELETE /v1/seller/auth/keys/current revokes
// the ml_seller_ key presented as the bearer (Console Sign out). Only that
// key is accepted: a Console account session cannot revoke seller keys here.
func (s *Server) handleSellerRevokeCurrentKey(w http.ResponseWriter, r *http.Request, sm *SellerMarket) {
	token, _ := extractBearerToken(r.Header.Get("Authorization"))
	key, found, err := sellermarket.ValidateSellerAPIKey(r.Context(), sm.Store, token, s.now().UTC())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "seller_auth_failed", "Could not validate seller API key")
		return
	}
	if !found {
		writeError(w, http.StatusUnauthorized, "authentication_error", "invalid_seller_key", "Present the ml_seller_ key to revoke; it is invalid, expired or already revoked")
		return
	}
	switch err := sm.Store.RevokeSellerAPIKeyByHash(r.Context(), key.KeyHash, s.now().UTC()); {
	case errors.Is(err, sellermarket.ErrSellerKeyNotFound):
		writeError(w, http.StatusUnauthorized, "authentication_error", "invalid_seller_key", "Present the ml_seller_ key to revoke; it is invalid, expired or already revoked")
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, "server_error", "seller_auth_failed", "Could not revoke the seller API key")
		return
	}
	slog.Info("seller key revoked by its bearer", "request_id", requestID(r), "seller_account_id", key.SellerAccount, "key_id", key.ID)
	writeJSON(w, http.StatusOK, map[string]any{"revoked": true, "key_id": key.ID})
}

func writeProbeRateLimited(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "60")
	writeError(w, http.StatusTooManyRequests, "rate_limit_error", "seller_probe_rate_limited", "Too many provider key probes; wait a minute before retrying")
}

func bpsFactor(bps int) float64 { return float64(bps) / sellermarket.BpsDenominator }

func creditsUSD(c int64) float64 { return float64(c) / sellermarket.CreditsPerUSD }

// sellerOfferView is the seller-facing offer: the stored offer plus the USD
// and factor forms the Console uses. Keys are never serialized.
type sellerOfferView struct {
	sellermarket.Offer
	CostMultiplier float64 `json:"cost_multiplier"`
	// DiscountPercent is the discount off Malibu's rate card the seller is
	// paid at: 100 * (1 - cost_multiplier). Whole for offers priced by
	// discount_percent; a legacy cost_multiplier may give a fraction.
	DiscountPercent float64 `json:"discount_percent"`
	CapDailyUSD     float64 `json:"cap_daily_usd"`
	TodaySpentUSD   float64 `json:"today_spent_usd"`
	PayoutAddress   string  `json:"payout_address,omitempty"`
	UpstreamModel   string  `json:"upstream_model,omitempty"` // always empty: hides the embedded field from sellers
	// Track, TrustLevel (null for a partner) and EffectiveCapUSD, the lower
	// of cap_daily_usd and the level's ceiling (null = uncapped), per R007.
	Track           *string  `json:"track"`
	TrustLevel      *string  `json:"trust_level"`
	EffectiveCapUSD *float64 `json:"effective_cap_usd"`
}

func offerView(sm *SellerMarket, o sellermarket.Offer, day, payout string) sellerOfferView {
	spent := o.DailySpentCredits
	if o.DailySpentDay != day {
		spent = 0
	}
	bps := o.EffectiveCostBps()
	v := sellerOfferView{Offer: o, CostMultiplier: bpsFactor(bps), DiscountPercent: float64(sellermarket.BpsDenominator-bps) / 100, CapDailyUSD: creditsUSD(o.CapDailyCredits), TodaySpentUSD: creditsUSD(spent), PayoutAddress: payout}
	var ceiling int64
	v.Track, v.TrustLevel, ceiling = sm.sellerStanding(o.SellerAccountID)
	if c := effectiveCap(o.CapDailyCredits, ceiling); c > 0 {
		usd := creditsUSD(c)
		v.EffectiveCapUSD = &usd
	}
	return v
}

// effectiveCap is the lower positive of an offer cap and a level ceiling
// (0 = uncapped).
func effectiveCap(capCredits, ceiling int64) int64 {
	switch {
	case capCredits <= 0:
		return max(ceiling, 0)
	case ceiling <= 0:
		return capCredits
	}
	return min(capCredits, ceiling)
}

func (s *Server) handleSellerListOffers(w http.ResponseWriter, r *http.Request, sm *SellerMarket, a sellerAuth) {
	offers, err := sm.Store.ListOffersByAccount(r.Context(), a.AccountID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "offers_list_failed", "Could not list seller offers")
		return
	}
	payout, _ := boundWallet(r.Context(), sm, a.AccountID)
	day := s.now().UTC().Format(time.DateOnly)
	views := make([]sellerOfferView, 0, len(offers))
	for _, o := range offers {
		views = append(views, offerView(sm, o, day, payout))
	}
	writeJSON(w, http.StatusOK, map[string]any{"offers": views, "payout_address": payout})
}

func sellerErrType(status int) string {
	switch {
	case status == http.StatusForbidden:
		return "permission_error"
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case status >= 500:
		return "server_error"
	}
	return "invalid_request_error"
}

type createOfferReq struct {
	ProviderID     string   `json:"provider_id"`
	APIKey         string   `json:"api_key"`
	Region         string   `json:"region,omitempty"`
	Project        string   `json:"project,omitempty"`
	Model          string   `json:"model,omitempty"`
	Models         []string `json:"models,omitempty"`
	PricingMode    string   `json:"pricing_mode,omitempty"`
	CostMultiplier float64  `json:"cost_multiplier,omitempty"`
	// DiscountPercent (5..80, whole) prices every model by discount off the
	// rate card; ModelDiscounts (bulk only) overrides it per model and needs
	// DiscountPercent as the default. Neither mixes with PricingMode or
	// CostMultiplier.
	DiscountPercent *float64           `json:"discount_percent,omitempty"`
	ModelDiscounts  map[string]float64 `json:"model_discounts,omitempty"`
	// MatchBest resolves each model's discount to the current privacy-floored
	// best active discount clamped to [min_discount_percent, max_discount_percent].
	MatchBest      bool    `json:"match_best,omitempty"`
	CapDailyUSD    float64 `json:"cap_daily_usd,omitempty"`
	RPMCap         int     `json:"rpm_cap,omitempty"`
	ConcurrencyCap int     `json:"concurrency_cap,omitempty"`
	PayoutAddress  string  `json:"payout_address,omitempty"`
	// Both resale acknowledgements are required on every create; the
	// Gateway stores its own time and SellerTermsVersion, never the client's.
	AckProviderTerms bool `json:"ack_provider_terms"`
	AckPersistsState bool `json:"ack_persists_state"`
}

type sellerFailure struct {
	Model   string `json:"model,omitempty"`
	Status  int    `json:"status"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// handleSellerCreateOffers lists one (POST /offers) or several (POST
// /offers/bulk) offers for one provider key. Each model is live-probed with
// the key before it enters the order book; the payout wallet is bound in the
// Coordinator with the first offer and is fixed afterwards.
func (s *Server) handleSellerCreateOffers(w http.ResponseWriter, r *http.Request, sm *SellerMarket, a sellerAuth, bulk bool) {
	var req createOfferReq
	if !decodeSellerJSON(w, r, &req, false) {
		return
	}
	models := []string{req.Model}
	if bulk {
		models = nil
		seen := map[string]bool{}
		for _, m := range req.Models {
			if k := strings.ToLower(strings.TrimSpace(m)); k != "" && !seen[k] {
				seen[k] = true
				models = append(models, strings.TrimSpace(m))
			}
		}
	}
	fail := func(f sellerFailure) { writeError(w, f.Status, sellerErrType(f.Status), f.Code, f.Message) }
	if !req.AckProviderTerms || !req.AckPersistsState {
		fail(sellerFailure{Status: http.StatusBadRequest, Code: "seller_terms_ack_required",
			Message: "Confirm that your provider's terms allow resale (ack_provider_terms) and that the provider may keep records of buyers' calls (ack_persists_state)"})
		return
	}
	if len(models) == 0 || strings.TrimSpace(models[0]) == "" || len(models) > sellerMaxModelsPerRequest {
		fail(sellerFailure{Status: http.StatusBadRequest, Code: "invalid_request", Message: fmt.Sprintf("Give 1 to %d models", sellerMaxModelsPerRequest)})
		return
	}
	tmpl, f := s.offerTemplate(a, req, sm.maxDiscount())
	if f != nil {
		fail(*f)
		return
	}
	overrides, f := modelDiscountBps(req, models, bulk, sm.maxDiscount())
	if f != nil {
		fail(*f)
		return
	}
	ackAt := s.now().UTC().Truncate(time.Second)
	tmpl.TermsVersion, tmpl.AckProviderTermsAt, tmpl.AckPersistsStateAt = sellermarket.SellerTermsVersion, ackAt, ackAt
	bound, ok := boundWallet(r.Context(), sm, a.AccountID)
	if !ok {
		writeSellerLedgerError(w, nil)
		return
	}
	// No wallet, no listing: an unpaid offer would serve for free. Only a
	// wallet-signed key may bind here (its own, already proven wallet).
	switch {
	case bound != "" && req.PayoutAddress != "" && !strings.EqualFold(strings.TrimSpace(req.PayoutAddress), bound):
		fail(sellerFailure{Status: http.StatusForbidden, Code: "payout_address_mismatch", Message: "Offers pay out to your bound Base wallet"})
		return
	case bound == "" && a.Wallet == "":
		fail(sellerFailure{Status: http.StatusPreconditionFailed, Code: "seller_payout_wallet_required", Message: "Bind your Base payout wallet with a wallet signature first"})
		return
	}
	existing, err := sm.Store.ListOffersByAccount(r.Context(), a.AccountID)
	if err != nil {
		fail(sellerFailure{Status: http.StatusInternalServerError, Code: "offer_create_failed", Message: "Could not check your offer count"})
		return
	}
	if len(existing)+len(models) > sellerMaxOffersPerAccount {
		fail(sellerFailure{Status: http.StatusBadRequest, Code: "too_many_offers", Message: fmt.Sprintf("At most %d offers per seller", sellerMaxOffersPerAccount)})
		return
	}
	// Decide once which models reuse a passing discover check (single use),
	// so the budget charged here is exactly the probes run below.
	verified := map[string]bool{}
	for _, m := range models {
		verified[m] = sm.takeVerified(sm.probeKey(a.AccountID, req.APIKey, tmpl.BaseURL, m), s.now().UTC())
	}
	probes := 0
	for _, ok := range verified {
		if !ok {
			probes++
		}
	}
	if !sm.allowProbe(a.AccountID, auth.NormalizeIPBucket(s.clientIP(r)), probes, s.now().UTC()) {
		writeProbeRateLimited(w)
		return
	}
	// After the probe budget, as in discover; the insert re-checks.
	if sellerDenied(w, r, sm, req.APIKey) {
		return
	}
	if bound == "" {
		addr, status, code, msg := checkPayoutAddress(r.Context(), sm, a, cmpOr(req.PayoutAddress, a.Wallet))
		if status != 0 {
			fail(sellerFailure{Status: status, Code: code, Message: msg})
			return
		}
		if _, err := sm.Ledger.BindWallet(r.Context(), a.AccountID, addr); err != nil {
			writeSellerLedgerError(w, err)
			return
		}
		sm.Book.RefreshWallet(r.Context(), a.AccountID)
		s.sellerWalletBound(r, a.AccountID, addr, "seller_key_offer")
		bound = addr
	}
	day := s.now().UTC().Format(time.DateOnly)
	created, failures := []sellerOfferView{}, []sellerFailure{}
	for _, model := range models {
		t := tmpl
		if req.MatchBest {
			defPct := min(sellermarket.DefaultDiscountPercent, sm.maxDiscount())
			pct := sm.Book.MatchBestDiscount(model, sellermarket.MinDiscountPercent, sm.maxDiscount(), defPct)
			bps, ok := sellermarket.DiscountBps(pct)
			if !ok {
				failures = append(failures, sellerFailure{Model: model, Status: http.StatusBadRequest, Code: "invalid_pricing", Message: discountRangeMessage(sm.maxDiscount())})
				continue
			}
			t.PricingMode, t.CostMultiplierBps = sellermarket.PricingModeCostMultiplier, bps
		} else if bps, ok := overrides[strings.ToLower(model)]; ok {
			t.PricingMode, t.CostMultiplierBps = sellermarket.PricingModeCostMultiplier, bps
		}
		o, f := s.createSellerOffer(r.Context(), sm, t, model, req.APIKey, verified[model])
		if f != nil {
			f.Model = model
			failures = append(failures, *f)
			continue
		}
		refreshSellerOffer(r, sm, o.ID)
		created = append(created, offerView(sm, o, day, bound))
	}
	if !bulk {
		if len(failures) > 0 {
			fail(failures[0])
			return
		}
		writeJSON(w, http.StatusCreated, created[0])
		return
	}
	status := http.StatusCreated
	if len(created) == 0 {
		status = failures[0].Status
	}
	writeJSON(w, status, map[string]any{"offers": created, "failures": failures})
}

type offerTmpl struct {
	sellermarket.Offer
	spec sellermarket.ProviderSpec
}

func (s *Server) offerTemplate(a sellerAuth, req createOfferReq, maxDiscount int) (offerTmpl, *sellerFailure) {
	bad := func(code, msg string) (offerTmpl, *sellerFailure) {
		return offerTmpl{}, &sellerFailure{Status: http.StatusBadRequest, Code: code, Message: msg}
	}
	if sellermarket.ValidateKeyFormat(req.APIKey) != nil {
		return bad("invalid_key_format", "The API key format is invalid")
	}
	spec, baseURL, code, msg := s.resolveSellerProvider(req.ProviderID, req.Region)
	if code != "" {
		return bad(code, msg)
	}
	mode, bps, f := offerPricing(req, maxDiscount)
	if f != nil {
		return offerTmpl{}, f
	}
	capCredits, ok := capDailyCredits(req.CapDailyUSD)
	if !ok {
		return bad("invalid_offer", "cap_daily_usd is out of range")
	}
	if req.RPMCap < 0 || req.ConcurrencyCap < 0 {
		return bad("invalid_offer", "rpm_cap and concurrency_cap must not be negative")
	}
	return offerTmpl{spec: spec, Offer: sellermarket.Offer{
		SellerAccountID: a.AccountID, ProviderID: spec.ID, BaseURL: baseURL, RouteKind: spec.RouteKind,
		PricingMode: mode, CostMultiplierBps: bps, CapDailyCredits: capCredits,
		RPMCap: req.RPMCap, ConcurrencyCap: req.ConcurrencyCap, Status: sellermarket.OfferStatusActive,
	}}, nil
}

// maxDiscount is the deepest discount allowed on a new price.
func (sm *SellerMarket) maxDiscount() int {
	if d := sm.MaxDiscountPercent; d >= sellermarket.MinDiscountPercent && d <= sellermarket.MaxDiscountPercent {
		return d
	}
	return sellermarket.SafeMaxDiscountPercent
}

// floorBps is the lowest cost_multiplier_bps allowed on a new price.
func (sm *SellerMarket) floorBps() int { return (100 - sm.maxDiscount()) * 100 }

// discountBps converts a whole-number discount within 30..maxDiscount.
func discountBps(pct float64, maxDiscount int) (int, bool) {
	if math.IsNaN(pct) || math.IsInf(pct, 0) || pct != math.Trunc(pct) || pct > float64(maxDiscount) || pct < sellermarket.MinDiscountPercent {
		return 0, false
	}
	return sellermarket.DiscountBps(int(pct))
}

// offerPricing resolves the create-time default price: discount_percent, or
// explicit cost_multiplier. Buyback mode is retired.
func offerPricing(req createOfferReq, maxDiscount int) (string, int, *sellerFailure) {
	bad := func(msg string) (string, int, *sellerFailure) {
		return "", 0, &sellerFailure{Status: http.StatusBadRequest, Code: "invalid_pricing", Message: msg}
	}
	if req.MatchBest {
		if req.DiscountPercent != nil || len(req.ModelDiscounts) > 0 || req.PricingMode != "" || req.CostMultiplier != 0 {
			return bad("Give match_best, discount_percent, or pricing_mode and cost_multiplier, not more than one")
		}
		defPct := min(sellermarket.DefaultDiscountPercent, maxDiscount)
		bps, ok := sellermarket.DiscountBps(defPct)
		if !ok {
			return bad(discountRangeMessage(maxDiscount))
		}
		return sellermarket.PricingModeCostMultiplier, bps, nil
	}
	if req.DiscountPercent != nil {
		if req.PricingMode != "" || req.CostMultiplier != 0 {
			return bad("Give discount_percent or pricing_mode and cost_multiplier, not both")
		}
		bps, ok := discountBps(*req.DiscountPercent, maxDiscount)
		if !ok {
			return bad(discountRangeMessage(maxDiscount))
		}
		return sellermarket.PricingModeCostMultiplier, bps, nil
	}
	switch mode := strings.TrimSpace(req.PricingMode); mode {
	case sellermarket.PricingModeBuyback:
		return bad(fmt.Sprintf("buyback pricing_mode is retired; specify discount_percent (%d to %d) or cost_multiplier", sellermarket.MinDiscountPercent, maxDiscount))
	case sellermarket.PricingModeCostMultiplier:
		bps := int(math.Round(req.CostMultiplier * sellermarket.BpsDenominator))
		floor := (100 - maxDiscount) * 100
		if math.IsNaN(req.CostMultiplier) || math.IsInf(req.CostMultiplier, 0) || bps < floor || bps > sellermarket.MaxCostMultiplierBps {
			return bad(fmt.Sprintf("cost_multiplier must be between %.2f and %.2f", bpsFactor(floor), bpsFactor(sellermarket.MaxCostMultiplierBps)))
		}
		return mode, bps, nil
	case "":
		return bad(discountRangeMessage(maxDiscount))
	}
	return bad("pricing_mode must be cost_multiplier (or specify discount_percent)")
}

func discountRangeMessage(maxDiscount int) string {
	return fmt.Sprintf("discount_percent must be a whole number from %d to %d", sellermarket.MinDiscountPercent, maxDiscount)
}

// modelDiscountBps validates model_discounts (bulk only) and returns the
// per-model cost_multiplier_bps, keyed by lower-cased model ID.
func modelDiscountBps(req createOfferReq, models []string, bulk bool, maxDiscount int) (map[string]int, *sellerFailure) {
	if len(req.ModelDiscounts) == 0 {
		return nil, nil
	}
	bad := func(msg string) (map[string]int, *sellerFailure) {
		return nil, &sellerFailure{Status: http.StatusBadRequest, Code: "invalid_pricing", Message: msg}
	}
	if !bulk {
		return bad("model_discounts is for POST /v1/seller/offers/bulk; use discount_percent here")
	}
	if req.DiscountPercent == nil {
		return bad("model_discounts needs discount_percent as the default for the other models")
	}
	requested := make(map[string]bool, len(models))
	for _, m := range models {
		requested[strings.ToLower(m)] = true
	}
	out := make(map[string]int, len(req.ModelDiscounts))
	for m, pct := range req.ModelDiscounts {
		k := strings.ToLower(strings.TrimSpace(m))
		if !requested[k] {
			return bad("model_discounts names a model that is not in models")
		}
		if _, dup := out[k]; dup {
			return bad("model_discounts names a model twice")
		}
		bps, ok := discountBps(pct, maxDiscount)
		if !ok {
			return bad(discountRangeMessage(maxDiscount))
		}
		out[k] = bps
	}
	return out, nil
}

// capDailyCredits converts a daily cap in USD; 0 means uncapped, so a
// positive cap too small to be a whole credit is refused, not dropped.
func capDailyCredits(usd float64) (int64, bool) {
	if math.IsNaN(usd) || math.IsInf(usd, 0) || usd < 0 || usd*sellermarket.CreditsPerUSD > float64(sellermarket.MaxCapDailyCredits) {
		return 0, false
	}
	c := int64(math.Round(usd * sellermarket.CreditsPerUSD))
	return c, usd == 0 || c > 0
}

// probeFailure maps a failed live check to the seller-facing error.
func probeFailure(pr sellermarket.ProbeResult) *sellerFailure {
	code, status := cmpOr(pr.ErrorCode, "provider_probe_failed"), http.StatusBadRequest
	switch code {
	case "rate_limited":
		status = http.StatusTooManyRequests
	case "provider_probe_failed":
		status = http.StatusBadGateway
	case "provider_quota_exhausted":
		return &sellerFailure{Status: status, Code: code, Message: "Your provider account is out of credit or over its quota. Add credit or raise the limit with your provider, then try again."}
	}
	return &sellerFailure{Status: status, Code: code, Message: "The live check with this key failed"}
}

// refreshSellerOffer pushes a changed offer into the routing order book.
func refreshSellerOffer(r *http.Request, sm *SellerMarket, id string) {
	if err := sm.Book.Refresh(r.Context(), id); err != nil {
		slog.Warn("seller order book refresh failed", "request_id", requestID(r), "offer_id", id, "error", err)
	}
}

// createSellerOffer probes model with the key and stores the offer. The
// upstream model ID always comes from Malibu's catalog, never the seller.
func (s *Server) createSellerOffer(ctx context.Context, sm *SellerMarket, t offerTmpl, model, apiKey string, verified bool) (sellermarket.Offer, *sellerFailure) {
	var pm sellermarket.ProviderModel
	for _, m := range t.spec.SupportedModels {
		if strings.EqualFold(m.ModelID, model) {
			pm = m
		}
	}
	if pm.ModelID == "" || strings.TrimSpace(pm.UpstreamModelID) == "" {
		return sellermarket.Offer{}, &sellerFailure{Status: http.StatusBadRequest, Code: "model_not_supported", Message: "That model is not sold through this provider"}
	}
	if !verified {
		if pr := sm.Prober.ProbeModel(ctx, t.spec, t.BaseURL, pm, apiKey); !pr.OK {
			return sellermarket.Offer{}, probeFailure(pr)
		}
	}
	id := make([]byte, 8)
	_, _ = rand.Read(id)
	o := t.Offer
	o.ID, o.Model, o.UpstreamModel = "off_"+hex.EncodeToString(id), pm.ModelID, pm.UpstreamModelID
	enc, err := sm.Vault.Encrypt(apiKey, sellermarket.OfferAAD(o.SellerAccountID, o.ID, o.ProviderID, o.BaseURL))
	if err != nil {
		return sellermarket.Offer{}, &sellerFailure{Status: http.StatusInternalServerError, Code: "vault_error", Message: "Could not encrypt the key"}
	}
	o.EncryptedKey, o.KeyFingerprint, o.KeyLast4 = enc, sm.Vault.KeyFingerprint(apiKey), sellermarket.KeyLast4(apiKey)
	created, err := sm.Store.CreateOffer(ctx, o)
	switch {
	case errors.Is(err, sellermarket.ErrDuplicateOffer):
		return sellermarket.Offer{}, &sellerFailure{Status: http.StatusConflict, Code: "duplicate_offer_for_credential", Message: "This key already has an offer for that model"}
	case errors.Is(err, sellermarket.ErrReportedOfferExists):
		return sellermarket.Offer{}, &sellerFailure{Status: http.StatusConflict, Code: "duplicate_offer_for_credential", Message: "A stopped offer for this key and model still exists. Delete it, then list the key again."}
	case errors.Is(err, sellermarket.ErrCredentialReported):
		return sellermarket.Offer{}, &sellerFailure{Status: http.StatusForbidden, Code: "credential_reported", Message: "This key was reported and can't be listed. Create a new key with your provider."}
	case errors.Is(err, sellermarket.ErrInvalidOffer):
		return sellermarket.Offer{}, &sellerFailure{Status: http.StatusBadRequest, Code: "invalid_offer", Message: "Invalid offer"}
	case errors.Is(err, sellermarket.ErrTermsAckRequired):
		return sellermarket.Offer{}, &sellerFailure{Status: http.StatusBadRequest, Code: "seller_terms_ack_required", Message: "The resale acknowledgements are required"}
	case err != nil:
		return sellermarket.Offer{}, &sellerFailure{Status: http.StatusInternalServerError, Code: "offer_create_failed", Message: "Could not create the offer"}
	}
	if deleted, err := s.recloseDeletedSeller(ctx, sm, created.SellerAccountID); err != nil {
		return sellermarket.Offer{}, &sellerFailure{Status: http.StatusInternalServerError, Code: "offer_create_failed", Message: "Could not create the offer"}
	} else if deleted {
		return sellermarket.Offer{}, &sellerFailure{Status: http.StatusForbidden, Code: "seller_account_deleted", Message: "This seller account was deleted"}
	}
	return created, nil
}

// handleSellerOfferItem: PATCH/DELETE /offers/{id}, POST /offers/{id}/check-again.
func (s *Server) handleSellerOfferItem(w http.ResponseWriter, r *http.Request, sm *SellerMarket, a sellerAuth, rest string) {
	id, action, _ := strings.Cut(rest, "/")
	notFound := func() {
		writeError(w, http.StatusNotFound, "invalid_request_error", "offer_not_found", "Offer not found")
	}
	day := s.now().UTC().Format(time.DateOnly)
	switch {
	case id == "" || (action != "" && action != "check-again"):
		notFound()
	case action == "check-again" && r.Method != http.MethodPost:
		w.Header().Set("Allow", "POST")
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	case action == "check-again":
		s.handleSellerCheckAgain(w, r, sm, a, id)
	case action == "" && r.Method == http.MethodPatch:
		var req struct {
			PricingMode     *string  `json:"pricing_mode"`
			CostMultiplier  *float64 `json:"cost_multiplier"`
			DiscountPercent *float64 `json:"discount_percent"`
			MatchBest       *bool    `json:"match_best"`
			CapDailyUSD     *float64 `json:"cap_daily_usd"`
			RPMCap          *int     `json:"rpm_cap"`
			ConcurrencyCap  *int     `json:"concurrency_cap"`
			Status          *string  `json:"status"`
		}
		if !decodeSellerJSON(w, r, &req, false) {
			return
		}
		if req.Status != nil && strings.TrimSpace(*req.Status) == sellermarket.OfferStatusActive && !sm.MayList(a.AccountID) {
			writeError(w, http.StatusForbidden, "permission_error", "seller_self_serve_closed", "Selling is open to invited partners only for now")
			return
		}
		invalid := func(msg string) { writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_offer", msg) }
		if (req.RPMCap != nil && *req.RPMCap < 0) || (req.ConcurrencyCap != nil && *req.ConcurrencyCap < 0) {
			invalid("rpm_cap and concurrency_cap must not be negative")
			return
		}
		if req.PricingMode != nil {
			mode := strings.TrimSpace(*req.PricingMode)
			if mode == sellermarket.PricingModeBuyback {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_pricing", fmt.Sprintf("buyback pricing_mode is retired; specify discount_percent (%d to %d) or cost_multiplier", sellermarket.MinDiscountPercent, sm.maxDiscount()))
				return
			}
			if mode != sellermarket.PricingModeCostMultiplier {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_pricing", "pricing_mode must be cost_multiplier (or specify discount_percent)")
				return
			}
		}
		patch := sellermarket.OfferPatch{PricingMode: req.PricingMode, RPMCap: req.RPMCap, ConcurrencyCap: req.ConcurrencyCap, Status: req.Status}
		if req.MatchBest != nil && *req.MatchBest {
			if req.DiscountPercent != nil || req.PricingMode != nil || req.CostMultiplier != nil {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_pricing", "Give match_best, discount_percent, or pricing_mode and cost_multiplier, not more than one")
				return
			}
			existing, err := sm.Store.GetOfferForAccount(r.Context(), a.AccountID, id)
			if errors.Is(err, sellermarket.ErrOfferNotFound) {
				notFound()
				return
			}
			if err != nil {
				writeError(w, http.StatusInternalServerError, "server_error", "offer_update_failed", "Could not load offer for match_best")
				return
			}
			defPct := min(sellermarket.DefaultDiscountPercent, sm.maxDiscount())
			pct := sm.Book.MatchBestDiscount(existing.Model, sellermarket.MinDiscountPercent, sm.maxDiscount(), defPct)
			bps, ok := sellermarket.DiscountBps(pct)
			if !ok {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_pricing", discountRangeMessage(sm.maxDiscount()))
				return
			}
			mode := sellermarket.PricingModeCostMultiplier
			patch.PricingMode, patch.CostMultiplierBps = &mode, &bps
		}
		if d := req.DiscountPercent; d != nil {
			if req.PricingMode != nil || req.CostMultiplier != nil {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_pricing", "Give discount_percent or pricing_mode and cost_multiplier, not both")
				return
			}
			bps, ok := discountBps(*d, sm.maxDiscount())
			if !ok {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_pricing", discountRangeMessage(sm.maxDiscount()))
				return
			}
			mode := sellermarket.PricingModeCostMultiplier
			patch.PricingMode, patch.CostMultiplierBps = &mode, &bps
		}
		if m := req.CostMultiplier; m != nil {
			bps := int(math.Round(*m * sellermarket.BpsDenominator))
			if math.IsNaN(*m) || math.IsInf(*m, 0) || bps < sm.floorBps() || bps > sellermarket.MaxCostMultiplierBps {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_pricing", fmt.Sprintf("cost_multiplier must be between %.2f and %.2f", bpsFactor(sm.floorBps()), bpsFactor(sellermarket.MaxCostMultiplierBps)))
				return
			}
			patch.CostMultiplierBps = &bps
		}
		if c := req.CapDailyUSD; c != nil {
			credits, ok := capDailyCredits(*c)
			if !ok {
				invalid("cap_daily_usd is out of range")
				return
			}
			patch.CapDailyCredits = &credits
		}
		o, err := sm.Store.UpdateOffer(r.Context(), a.AccountID, id, patch)
		switch {
		case errors.Is(err, sellermarket.ErrOfferNotFound):
			notFound()
			return
		case errors.Is(err, sellermarket.ErrInvalidPricing):
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_pricing", fmt.Sprintf("Offer pricing must be within the allowed %d-%d%% discount range before activating", sellermarket.MinDiscountPercent, sm.maxDiscount()))
			return
		case errors.Is(err, sellermarket.ErrInvalidOffer):
			invalid("Invalid offer update")
			return
		case errors.Is(err, sellermarket.ErrCredentialReported):
			writeCredentialReported(w)
			return
		case err != nil:
			writeError(w, http.StatusInternalServerError, "server_error", "offer_update_failed", "Could not update the offer")
			return
		}
		sm.Book.Invalidate(id)
		refreshSellerOffer(r, sm, id)
		payout, _ := boundWallet(r.Context(), sm, a.AccountID)
		writeJSON(w, http.StatusOK, offerView(sm, o, day, payout))
	case action == "" && r.Method == http.MethodDelete:
		err := sm.Store.DeleteOffer(r.Context(), a.AccountID, id)
		if errors.Is(err, sellermarket.ErrOfferNotFound) {
			notFound()
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "server_error", "offer_delete_failed", "Could not delete the offer")
			return
		}
		sm.Book.Invalidate(id)
		writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
	default:
		w.Header().Set("Allow", "PATCH, DELETE")
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	}
}
