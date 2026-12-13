package router

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/sellermarket"
)

const (
	sellerMaxBodyBytes = 64 << 10
)

// SellerMarketRuntime bundles the seller-marketplace components attached to Server.
type SellerMarketRuntime struct {
	Store                    *sellermarket.Store
	Vault                    *sellermarket.Vault
	OrderBook                *sellermarket.OrderBook
	Prober                   *sellermarket.Prober
	Accrual                  *sellermarket.AccrualWorker
	HTTPClient               *http.Client
	HotWalletConfigured      bool
	OperatorQueueEnabled     bool
	AllowDevStubPayoutSigner bool // MUST be false in production (fail closed).
	MaxPayoutPerTxUSD        float64
	MaxPayoutPerDayUSD       float64
}

// SetSellerMarket installs the seller marketplace runtime on the gateway Server
// and wires the order book + isolated client into router_backend if enabled.
func (s *Server) SetSellerMarket(rt *SellerMarketRuntime) {
	s.mu.Lock()
	s.sellerMarket = rt
	rb := s.routerBackend
	s.mu.Unlock()
	if rb != nil && rt != nil {
		rb.setSellerMarketplace(rt.OrderBook, rt.HTTPClient, rt.Accrual)
	}
}

func (s *Server) getSellerMarket() *SellerMarketRuntime {
	s.mu.RLock()
	rt := s.sellerMarket
	s.mu.RUnlock()
	return rt
}

type sellerAuthContext struct {
	SellerAccountID string
	AuthKind        string // "console_bearer" | "seller_api_key"
	WalletAddress   string
}

func (s *Server) authenticateSeller(w http.ResponseWriter, r *http.Request) (sellerAuthContext, bool) {
	rt := s.getSellerMarket()
	if rt == nil || rt.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "seller_marketplace_unavailable", "Seller marketplace is not enabled")
		return sellerAuthContext{}, false
	}

	token, ok := extractBearerToken(r.Header.Get("Authorization"))
	if !ok || token == "" {
		writeError(w, http.StatusUnauthorized, "authentication_error", "missing_bearer_token", "Missing bearer token")
		return sellerAuthContext{}, false
	}

	// Path 1: Scoped ml_seller_ key minted via SIWE.
	if sellermarket.IsSellerAPIKey(token) {
		meta, found, err := sellermarket.ValidateSellerAPIKey(r.Context(), rt.Store, token)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "server_error", "seller_auth_failed", "Could not validate seller API key")
			return sellerAuthContext{}, false
		}
		if !found {
			writeError(w, http.StatusUnauthorized, "authentication_error", "invalid_seller_key", "Invalid or revoked seller API key")
			return sellerAuthContext{}, false
		}
		return sellerAuthContext{
			SellerAccountID: meta.SellerAccount,
			AuthKind:        "seller_api_key",
			WalletAddress:   meta.WalletAddress,
		}, true
	}

	// Path 2: Verified GitHub-backed console session ONLY.
	// Reject demo tokens, wallet sessions, non-GitHub prepaid accounts, and
	// budgeted inference-only sub-keys so arbitrary buyer inference keys can
	// never manage seller offers or trigger USDC withdrawals.
	validation, valid := s.rejectEphemeralTokensForBilling(w, r)
	if !valid {
		return sellerAuthContext{}, false
	}
	if strings.HasPrefix(validation.AccountID, "prepaid_") {
		writeError(w, http.StatusForbidden, "permission_error", "seller_console_auth_required", "Prepaid-only buyer keys cannot manage seller offers or payouts; sign in with GitHub or use a scoped ml_seller_ key")
		return sellerAuthContext{}, false
	}
	ghID, err := s.lookupGitHubUserIDHeader(r.Context(), validation.AccountID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "identity_lookup_failed", "Could not verify console identity")
		return sellerAuthContext{}, false
	}
	if strings.TrimSpace(ghID) == "" {
		writeError(w, http.StatusForbidden, "permission_error", "github_identity_required", "GitHub-linked Malibu console account or scoped ml_seller_ key is required")
		return sellerAuthContext{}, false
	}
	if blocked, err := s.keyRotationBlocked(r.Context(), validation.AccountID, validation.KeyID, requestID(r)); err != nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "seller_auth_unavailable", "Could not verify key management scope")
		return sellerAuthContext{}, false
	} else if blocked {
		writeError(w, http.StatusForbidden, "permission_error", "seller_management_key_forbidden", "Budgeted inference API keys cannot manage seller offers or payouts; sign in via the console or use a scoped ml_seller_ key")
		return sellerAuthContext{}, false
	}
	return sellerAuthContext{
		SellerAccountID: validation.AccountID,
		AuthKind:        "console_github_session",
	}, true
}

// sellerProviders returns the curated provider allowlist dynamically mapped
// against Malibu's live router_backend catalog models when available.
func (s *Server) sellerProviders() []sellermarket.ProviderSpec {
	if s == nil || s.routerBackend == nil {
		return sellermarket.CuratedProviders()
	}
	models := s.routerBackend.orderedModels()
	if len(models) == 0 {
		return sellermarket.CuratedProviders()
	}
	hints := make([]sellermarket.CatalogModelHint, 0, len(models))
	for _, m := range models {
		if isTEERoutedModel(m) {
			continue
		}
		baseURL := ""
		if len(m.Upstreams) > 0 {
			baseURL = m.Upstreams[0].BaseURL
		} else {
			baseURL = m.BaseURL
		}
		hints = append(hints, sellermarket.CatalogModelHint{
			ModelID:         m.ID,
			UpstreamID:      m.UpstreamID,
			UpstreamBaseURL: baseURL,
			Aliases:         m.Aliases,
		})
	}
	return sellermarket.BuildCatalogProviders(hints)
}

func (s *Server) lookupCatalogProvider(providerID string) (sellermarket.ProviderSpec, bool) {
	id := strings.ToLower(strings.TrimSpace(providerID))
	for _, p := range s.sellerProviders() {
		if p.ID == id {
			return p, true
		}
	}
	return sellermarket.ProviderSpec{}, false
}

func decodeSellerJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(io.LimitReader(r.Body, sellerMaxBodyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Invalid JSON request body")
		return false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request_body", "Unexpected trailing JSON")
		return false
	}
	return true
}

// GET /v1/seller/providers
func (s *Server) handleSellerProviders(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w.Header())
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	setNoStoreHeaders(w.Header())
	writeJSON(w, http.StatusOK, map[string]any{
		"providers":       s.sellerProviders(),
		"buyback_factor":  sellermarket.DefaultBuybackFactor,
		"min_multiplier":  sellermarket.MinCostMultiplier,
		"max_multiplier":  sellermarket.MaxCostMultiplier,
		"payout_chain_id": sellermarket.BaseChainID,
		"payout_token":    "USDC",
	})
}

// GET /v1/seller/auth/challenge?address=0x...
func (s *Server) handleSellerAuthChallenge(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w.Header())
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	rt := s.getSellerMarket()
	if rt == nil || rt.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "seller_marketplace_unavailable", "Seller marketplace is not enabled")
		return
	}
	address := strings.TrimSpace(r.URL.Query().Get("address"))
	ch, err := sellermarket.CreateSIWEChallenge(r.Context(), rt.Store, address, s.now().UTC())
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_wallet_address", err.Error())
		return
	}
	setNoStoreHeaders(w.Header())
	writeJSON(w, http.StatusOK, map[string]any{
		"address":    ch.WalletAddress,
		"nonce":      ch.Nonce,
		"message":    ch.Message,
		"chain_id":   sellermarket.BaseChainID,
		"expires_at": ch.ExpiresAt.Format(time.RFC3339),
	})
}

// POST /v1/seller/auth/keys
func (s *Server) handleSellerAuthKeys(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w.Header())
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	rt := s.getSellerMarket()
	if rt == nil || rt.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "seller_marketplace_unavailable", "Seller marketplace is not enabled")
		return
	}
	var req struct {
		Address   string `json:"address"`
		Nonce     string `json:"nonce"`
		Signature string `json:"signature"`
		Label     string `json:"label,omitempty"`
	}
	if !decodeSellerJSON(w, r, &req) {
		return
	}
	key, meta, err := sellermarket.VerifySIWEAndMintKey(r.Context(), rt.Store, req.Address, req.Nonce, req.Signature, req.Label, s.now().UTC())
	if err != nil {
		writeError(w, http.StatusUnauthorized, "authentication_error", "siwe_verification_failed", err.Error())
		return
	}
	setNoStoreHeaders(w.Header())
	writeJSON(w, http.StatusCreated, map[string]any{
		"api_key":           key,
		"key_id":            meta.ID,
		"key_prefix":        meta.KeyPrefix,
		"seller_account_id": meta.SellerAccount,
		"wallet_address":    meta.WalletAddress,
		"scope":             "seller_only",
		"created_at":        meta.CreatedAt.Format(time.RFC3339),
	})
}

// POST /v1/seller/discover
func (s *Server) handleSellerDiscover(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w.Header())
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if _, ok := s.authenticateSeller(w, r); !ok {
		return
	}
	rt := s.getSellerMarket()

	var req struct {
		ProviderID string   `json:"provider_id"`
		APIKey     string   `json:"api_key"`
		Region     string   `json:"region,omitempty"`
		Project    string   `json:"project,omitempty"`
		Models     []string `json:"models,omitempty"`
	}
	if !decodeSellerJSON(w, r, &req) {
		return
	}
	if err := sellermarket.ValidateKeyFormat(req.APIKey); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_key", "The provider rejected this key.")
		return
	}
	spec, baseURL, err := sellermarket.ResolveProviderBaseURL(req.ProviderID, req.Region, req.Project)
	if err != nil {
		code := "vendor_not_supported"
		msg := "That provider isn't on the allowlist."
		if !errors.Is(err, sellermarket.ErrProviderNotSupported) {
			code = "invalid_base_url"
			msg = err.Error()
		}
		writeError(w, http.StatusBadRequest, "invalid_request_error", code, msg)
		return
	}
	if !spec.LiveRoutingSupported || spec.RouteKind != sellermarket.RouteKindOpenAI {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "provider_protocol_unsupported", "Direct Anthropic /v1/messages live routing is not yet enabled; use AWS Bedrock Mantle, GCP Vertex, or OpenRouter for Anthropic models.")
		return
	}
	if liveSpec, ok := s.lookupCatalogProvider(spec.ID); ok {
		spec.SupportedModels = liveSpec.SupportedModels
	}

	candidates := filterCandidateModels(spec.SupportedModels, req.Models)
	results := make([]map[string]any, 0, len(candidates))
	passed := 0
	var firstErrCode, firstErrMsg string

	for _, m := range candidates {
		pr := rt.Prober.ProbeModel(r.Context(), spec, baseURL, m, req.APIKey)
		if pr.OK {
			passed++
		} else if firstErrCode == "" {
			firstErrCode = pr.ErrorCode
			firstErrMsg = pr.ErrorMessage
		}
		results = append(results, map[string]any{
			"model_id":          m.ModelID,
			"upstream_model_id": m.UpstreamModelID,
			"display_name":      m.DisplayName,
			"check":             pr,
		})
	}

	if passed == 0 {
		code := firstErrCode
		msg := firstErrMsg
		if code == "" || code == "provider_probe_failed" || code == "model_mismatch" {
			code = "no_servable_models"
			msg = "This key can't call any model Malibu sells right now."
		}
		status := http.StatusBadRequest
		if code == "rate_limited" {
			status = http.StatusTooManyRequests
		}
		writeError(w, status, "invalid_request_error", code, msg)
		return
	}

	setNoStoreHeaders(w.Header())
	writeJSON(w, http.StatusOK, map[string]any{
		"provider_id":    spec.ID,
		"provider_name":  spec.Name,
		"base_url":       baseURL,
		"key_last4":      sellermarket.KeyLast4(req.APIKey),
		"buyback_factor": sellermarket.DefaultBuybackFactor,
		"models":         results,
	})
}

type createOfferReq struct {
	ProviderID     string  `json:"provider_id"`
	APIKey         string  `json:"api_key"`
	Region         string  `json:"region,omitempty"`
	Project        string  `json:"project,omitempty"`
	Model          string  `json:"model"`
	PricingMode    string  `json:"pricing_mode"`
	CostMultiplier float64 `json:"cost_multiplier,omitempty"`
	CapDailyUSD    float64 `json:"cap_daily_usd,omitempty"`
	RPMCap         int     `json:"rpm_cap,omitempty"`
	ConcurrencyCap int     `json:"concurrency_cap,omitempty"`
	PayoutAddress  string  `json:"payout_address"`
}

// GET /v1/seller/offers, POST /v1/seller/offers, POST /v1/seller/offers/bulk
func (s *Server) handleSellerOffers(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w.Header())
	seller, ok := s.authenticateSeller(w, r)
	if !ok {
		return
	}
	rt := s.getSellerMarket()

	if r.URL.Path == "/v1/seller/offers/bulk" {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		var req struct {
			ProviderID     string   `json:"provider_id"`
			APIKey         string   `json:"api_key"`
			Region         string   `json:"region,omitempty"`
			Project        string   `json:"project,omitempty"`
			Models         []string `json:"models"`
			PricingMode    string   `json:"pricing_mode"`
			CostMultiplier float64  `json:"cost_multiplier,omitempty"`
			CapDailyUSD    float64  `json:"cap_daily_usd,omitempty"`
			RPMCap         int      `json:"rpm_cap,omitempty"`
			ConcurrencyCap int      `json:"concurrency_cap,omitempty"`
			PayoutAddress  string   `json:"payout_address"`
		}
		if !decodeSellerJSON(w, r, &req) {
			return
		}
		if len(req.Models) == 0 {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "models must be non-empty")
			return
		}
		created := make([]sellermarket.Offer, 0, len(req.Models))
		failures := make([]map[string]any, 0)
		for _, modelID := range req.Models {
			o, code, msg, status := s.createSingleOffer(r.Context(), rt, seller, createOfferReq{
				ProviderID:     req.ProviderID,
				APIKey:         req.APIKey,
				Region:         req.Region,
				Project:        req.Project,
				Model:          modelID,
				PricingMode:    req.PricingMode,
				CostMultiplier: req.CostMultiplier,
				CapDailyUSD:    req.CapDailyUSD,
				RPMCap:         req.RPMCap,
				ConcurrencyCap: req.ConcurrencyCap,
				PayoutAddress:  req.PayoutAddress,
			})
			if status != http.StatusCreated {
				failures = append(failures, map[string]any{
					"model":   modelID,
					"code":    code,
					"message": msg,
					"status":  status,
				})
				continue
			}
			created = append(created, o)
		}
		if len(created) > 0 && rt.OrderBook != nil {
			_ = rt.OrderBook.Reload(r.Context())
		}
		setNoStoreHeaders(w.Header())
		status := http.StatusCreated
		if len(created) == 0 {
			status = http.StatusBadRequest
			if len(failures) > 0 {
				if st, ok := failures[0]["status"].(int); ok && st >= 400 {
					status = st
				}
			}
		}
		writeJSON(w, status, map[string]any{
			"offers":   created,
			"failures": failures,
		})
		return
	}

	switch r.Method {
	case http.MethodGet:
		offers, err := rt.Store.ListOffersByAccount(r.Context(), seller.SellerAccountID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "server_error", "offers_list_failed", "Could not list seller offers")
			return
		}
		day := s.now().UTC().Format("2006-01-02")
		items := make([]map[string]any, 0, len(offers))
		for _, o := range offers {
			items = append(items, offerResponseMap(o, day))
		}
		addr, method, _, _ := rt.Store.GetPayoutWallet(r.Context(), seller.SellerAccountID)
		setNoStoreHeaders(w.Header())
		writeJSON(w, http.StatusOK, map[string]any{
			"offers":               items,
			"payout_address":       addr,
			"payout_wallet_method": method,
		})
	case http.MethodPost:
		var req createOfferReq
		if !decodeSellerJSON(w, r, &req) {
			return
		}
		offer, code, msg, status := s.createSingleOffer(r.Context(), rt, seller, req)
		if status != http.StatusCreated {
			writeError(w, status, "invalid_request_error", code, msg)
			return
		}
		if rt.OrderBook != nil {
			_ = rt.OrderBook.Reload(r.Context())
		}
		setNoStoreHeaders(w.Header())
		writeJSON(w, http.StatusCreated, offerResponseMap(offer, s.now().UTC().Format("2006-01-02")))
	default:
		w.Header().Set("Allow", "GET, POST")
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	}
}

func (s *Server) createSingleOffer(ctx context.Context, rt *SellerMarketRuntime, seller sellerAuthContext, req createOfferReq) (sellermarket.Offer, string, string, int) {
	if err := sellermarket.ValidateKeyFormat(req.APIKey); err != nil {
		return sellermarket.Offer{}, "invalid_key", "The provider rejected this key.", http.StatusBadRequest
	}
	spec, baseURL, err := sellermarket.ResolveProviderBaseURL(req.ProviderID, req.Region, req.Project)
	if err != nil {
		return sellermarket.Offer{}, "vendor_not_supported", "That provider isn't on the allowlist.", http.StatusBadRequest
	}
	if !spec.LiveRoutingSupported || spec.RouteKind != sellermarket.RouteKindOpenAI {
		return sellermarket.Offer{}, "provider_protocol_unsupported", "Direct Anthropic /v1/messages live routing is not yet enabled; use AWS Bedrock Mantle, GCP Vertex, or OpenRouter for Anthropic models.", http.StatusBadRequest
	}
	if liveSpec, ok := s.lookupCatalogProvider(spec.ID); ok {
		spec.SupportedModels = liveSpec.SupportedModels
	}
	modelSpec, found := findProviderModel(spec, req.Model)
	if !found {
		return sellermarket.Offer{}, "model_not_supported", "Model is not supported for this provider.", http.StatusBadRequest
	}

	mode := strings.TrimSpace(req.PricingMode)
	if mode == "" {
		mode = sellermarket.PricingModeBuyback
	}
	mult := req.CostMultiplier
	if mode == sellermarket.PricingModeBuyback {
		mult = sellermarket.DefaultBuybackFactor
	} else if mode == sellermarket.PricingModeCostMultiplier {
		if mult < sellermarket.MinCostMultiplier || mult > sellermarket.MaxCostMultiplier {
			return sellermarket.Offer{}, "invalid_pricing", fmt.Sprintf("cost_multiplier must be between %.2f and %.2f", sellermarket.MinCostMultiplier, sellermarket.MaxCostMultiplier), http.StatusBadRequest
		}
	} else {
		return sellermarket.Offer{}, "invalid_pricing", "pricing_mode must be buyback or cost_multiplier", http.StatusBadRequest
	}

	payoutAddr := strings.TrimSpace(req.PayoutAddress)
	if payoutAddr == "" {
		payoutAddr = seller.WalletAddress
	}
	if payoutAddr == "" {
		if storedAddr, _, ok, _ := rt.Store.GetPayoutWallet(ctx, seller.SellerAccountID); ok {
			payoutAddr = storedAddr
		}
	}
	if payoutAddr == "" {
		return sellermarket.Offer{}, "payout_address_required", "A Base payout address is required.", http.StatusBadRequest
	}
	canonicalAddr, err := sellermarket.ValidateBaseAddress(payoutAddr)
	if err != nil {
		return sellermarket.Offer{}, "invalid_payout_address", err.Error(), http.StatusBadRequest
	}

	// 1-request live probe before listing in the order book.
	pr := rt.Prober.ProbeModel(ctx, spec, baseURL, modelSpec, req.APIKey)
	if !pr.OK {
		status := http.StatusBadRequest
		if pr.ErrorCode == "rate_limited" {
			status = http.StatusTooManyRequests
		}
		return sellermarket.Offer{}, pr.ErrorCode, pr.ErrorMessage, status
	}

	encKey, err := rt.Vault.Encrypt(req.APIKey, spec.ID)
	if err != nil {
		return sellermarket.Offer{}, "vault_error", "Could not encrypt API key.", http.StatusInternalServerError
	}

	idBytes := make([]byte, 8)
	_, _ = rand.Read(idBytes)
	now := s.now().UTC()
	offer := sellermarket.Offer{
		ID:              "off_" + hex.EncodeToString(idBytes),
		SellerAccountID: seller.SellerAccountID,
		ProviderID:      spec.ID,
		BaseURL:         baseURL,
		RouteKind:       spec.RouteKind,
		Model:           modelSpec.ModelID,
		UpstreamModel:   modelSpec.UpstreamModelID,
		EncryptedKey:    encKey,
		KeyFingerprint:  rt.Vault.KeyFingerprint(req.APIKey),
		KeyLast4:        sellermarket.KeyLast4(req.APIKey),
		PricingMode:     mode,
		CostMultiplier:  mult,
		CapDailyUSD:     max(req.CapDailyUSD, 0),
		DailySpentDay:   now.Format("2006-01-02"),
		RPMCap:          max(req.RPMCap, 0),
		ConcurrencyCap:  max(req.ConcurrencyCap, 0),
		PayoutAddress:   canonicalAddr,
		Status:          sellermarket.OfferStatusActive,
		Healthy:         true,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	created, err := rt.Store.CreateOffer(ctx, offer)
	if err != nil {
		if errors.Is(err, sellermarket.ErrDuplicateOffer) {
			return sellermarket.Offer{}, "duplicate_offer_for_credential", "This key already has an active offer for that model.", http.StatusConflict
		}
		return sellermarket.Offer{}, "offer_create_failed", "Could not create seller offer.", http.StatusInternalServerError
	}
	_ = rt.Store.SetPayoutWallet(ctx, seller.SellerAccountID, canonicalAddr, "manual")
	return created, "", "", http.StatusCreated
}

// PATCH /v1/seller/offers/{id}, DELETE /v1/seller/offers/{id}, POST /v1/seller/offers/{id}/check-again
func (s *Server) handleSellerOfferItem(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w.Header())
	seller, ok := s.authenticateSeller(w, r)
	if !ok {
		return
	}
	rt := s.getSellerMarket()

	rest := strings.TrimPrefix(r.URL.Path, "/v1/seller/offers/")
	if rest == "bulk" {
		s.handleSellerOffers(w, r)
		return
	}
	if strings.HasSuffix(rest, "/check-again") {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
			return
		}
		offerID := strings.TrimSuffix(rest, "/check-again")
		s.handleSellerOfferCheckAgain(w, r, rt, seller, offerID)
		return
	}

	offerID := strings.Trim(rest, "/")
	if offerID == "" || strings.Contains(offerID, "/") {
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Offer not found")
		return
	}

	switch r.Method {
	case http.MethodPatch:
		var req struct {
			PricingMode    *string  `json:"pricing_mode"`
			CostMultiplier *float64 `json:"cost_multiplier"`
			CapDailyUSD    *float64 `json:"cap_daily_usd"`
			RPMCap         *int     `json:"rpm_cap"`
			ConcurrencyCap *int     `json:"concurrency_cap"`
			PayoutAddress  *string  `json:"payout_address"`
			Status         *string  `json:"status"`
		}
		if !decodeSellerJSON(w, r, &req) {
			return
		}
		if req.PayoutAddress != nil {
			canonical, err := sellermarket.ValidateBaseAddress(*req.PayoutAddress)
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_payout_address", err.Error())
				return
			}
			req.PayoutAddress = &canonical
		}
		updated, err := rt.Store.UpdateOffer(r.Context(), seller.SellerAccountID, offerID, sellermarket.OfferPatch{
			PricingMode:    req.PricingMode,
			CostMultiplier: req.CostMultiplier,
			CapDailyUSD:    req.CapDailyUSD,
			RPMCap:         req.RPMCap,
			ConcurrencyCap: req.ConcurrencyCap,
			PayoutAddress:  req.PayoutAddress,
			Status:         req.Status,
		})
		if err != nil {
			if errors.Is(err, sellermarket.ErrOfferNotFound) {
				writeError(w, http.StatusNotFound, "invalid_request_error", "offer_not_found", "Offer not found")
				return
			}
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_offer", err.Error())
			return
		}
		if rt.OrderBook != nil {
			_ = rt.OrderBook.Reload(r.Context())
		}
		setNoStoreHeaders(w.Header())
		writeJSON(w, http.StatusOK, offerResponseMap(updated, s.now().UTC().Format("2006-01-02")))
	case http.MethodDelete:
		if err := rt.Store.DeleteOffer(r.Context(), seller.SellerAccountID, offerID); err != nil {
			if errors.Is(err, sellermarket.ErrOfferNotFound) {
				writeError(w, http.StatusNotFound, "invalid_request_error", "offer_not_found", "Offer not found")
				return
			}
			writeError(w, http.StatusInternalServerError, "server_error", "offer_delete_failed", "Could not delete offer")
			return
		}
		if rt.OrderBook != nil {
			_ = rt.OrderBook.Reload(r.Context())
		}
		setNoStoreHeaders(w.Header())
		writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": offerID})
	default:
		w.Header().Set("Allow", "PATCH, DELETE")
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
	}
}

func (s *Server) handleSellerOfferCheckAgain(w http.ResponseWriter, r *http.Request, rt *SellerMarketRuntime, seller sellerAuthContext, offerID string) {
	offer, err := rt.Store.GetOffer(r.Context(), offerID)
	if err != nil || offer.SellerAccountID != seller.SellerAccountID {
		writeError(w, http.StatusNotFound, "invalid_request_error", "offer_not_found", "Offer not found")
		return
	}
	spec, ok := sellermarket.LookupProvider(offer.ProviderID)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "vendor_not_supported", "Provider is no longer allowlisted.")
		return
	}
	apiKey, err := rt.Vault.Decrypt(offer.EncryptedKey, offer.ProviderID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "vault_decrypt_failed", "Could not access stored key.")
		return
	}
	pr := rt.Prober.ProbeModel(r.Context(), spec, offer.BaseURL, sellermarket.ProviderModel{
		ModelID:         offer.Model,
		UpstreamModelID: offer.UpstreamModel,
	}, apiKey)
	if !pr.OK {
		writeError(w, http.StatusBadGateway, "api_error", pr.ErrorCode, pr.ErrorMessage)
		return
	}
	now := s.now().UTC()
	offer.Status = sellermarket.OfferStatusActive
	offer.Healthy = true
	offer.ConsecutiveFailures = 0
	offer.FirstFailureAt = time.Time{}
	offer.BackoffUntil = time.Time{}
	offer.LastErrorCode = ""
	offer.LastErrorStatus = 0
	offer.LastErrorMessage = ""
	ev := &sellermarket.HealthLogEvent{
		OfferID:       offer.ID,
		SellerAccount: offer.SellerAccountID,
		EventType:     "recovery",
		StatusCode:    200,
		Reason:        "manual_check_again_passed",
		CreatedAt:     now,
	}
	if err := rt.Store.UpdateOfferHealth(r.Context(), offer, ev); err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "offer_restore_failed", "Could not restore offer")
		return
	}
	if rt.OrderBook != nil {
		_ = rt.OrderBook.Reload(r.Context())
	}
	setNoStoreHeaders(w.Header())
	writeJSON(w, http.StatusOK, map[string]any{
		"offer": offerResponseMap(offer, now.Format("2006-01-02")),
		"check": pr,
	})
}

// GET /v1/seller/earnings
func (s *Server) handleSellerEarnings(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w.Header())
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	seller, ok := s.authenticateSeller(w, r)
	if !ok {
		return
	}
	rt := s.getSellerMarket()
	sum, err := rt.Store.GetEarningsSummary(r.Context(), seller.SellerAccountID, 20)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "earnings_load_failed", "Could not load earnings")
		return
	}
	setNoStoreHeaders(w.Header())
	writeJSON(w, http.StatusOK, sum)
}

// GET /v1/seller/health-log
func (s *Server) handleSellerHealthLog(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w.Header())
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	seller, ok := s.authenticateSeller(w, r)
	if !ok {
		return
	}
	rt := s.getSellerMarket()
	events, err := rt.Store.ListHealthLog(r.Context(), seller.SellerAccountID, 50)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "health_log_failed", "Could not load health log")
		return
	}
	if events == nil {
		events = []sellermarket.HealthLogEvent{}
	}
	setNoStoreHeaders(w.Header())
	writeJSON(w, http.StatusOK, map[string]any{"events": events})
}

// GET /v1/seller/payouts
func (s *Server) handleSellerPayouts(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w.Header())
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	seller, ok := s.authenticateSeller(w, r)
	if !ok {
		return
	}
	rt := s.getSellerMarket()
	summary, err := sellermarket.GetPayoutSummary(r.Context(), rt.Store, seller.SellerAccountID, s.now().UTC())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "payouts_load_failed", "Could not load payouts")
		return
	}
	setNoStoreHeaders(w.Header())
	writeJSON(w, http.StatusOK, summary)
}

// POST /v1/seller/payouts/withdraw
func (s *Server) handleSellerPayoutWithdraw(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w.Header())
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	seller, ok := s.authenticateSeller(w, r)
	if !ok {
		return
	}
	rt := s.getSellerMarket()
	var req struct {
		Mode          string `json:"mode,omitempty"`
		PayoutAddress string `json:"payout_address,omitempty"`
	}
	if r.ContentLength > 0 {
		if !decodeSellerJSON(w, r, &req) {
			return
		}
	}
	addr := strings.TrimSpace(req.PayoutAddress)
	if addr == "" {
		addr = seller.WalletAddress
	}
	if addr == "" {
		if stored, _, ok, _ := rt.Store.GetPayoutWallet(r.Context(), seller.SellerAccountID); ok {
			addr = stored
		}
	}
	if addr == "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "payout_address_required", "Set a Base payout address before withdrawing.")
		return
	}
	payout, err := sellermarket.WithdrawPayout(r.Context(), rt.Store, seller.SellerAccountID, addr, req.Mode, sellermarket.PayoutSignerConfig{
		HotWalletConfigured:  rt.HotWalletConfigured,
		OperatorQueueEnabled: rt.OperatorQueueEnabled,
		AllowDevStubSigner:   rt.AllowDevStubPayoutSigner,
		MaxPayoutPerTxUSD:    rt.MaxPayoutPerTxUSD,
		MaxPayoutPerDayUSD:   rt.MaxPayoutPerDayUSD,
	}, s.now().UTC())
	if err != nil {
		switch {
		case errors.Is(err, sellermarket.ErrPayoutsNotConfigured):
			writeError(w, http.StatusServiceUnavailable, "service_unavailable", "payouts_not_configured", "Base USDC payout signer is not configured.")
		case errors.Is(err, sellermarket.ErrNoAvailableEarnings):
			writeError(w, http.StatusBadRequest, "invalid_request_error", "no_available_earnings", "No available USDC balance to withdraw.")
		case errors.Is(err, sellermarket.ErrMinPayoutNotMet):
			writeError(w, http.StatusBadRequest, "invalid_request_error", "min_payout_not_met", "Minimum withdrawal is $0.01 USDC.")
		case errors.Is(err, sellermarket.ErrPayoutCapExceeded):
			writeError(w, http.StatusTooManyRequests, "rate_limit_error", "payout_cap_exceeded", err.Error())
		default:
			writeError(w, http.StatusBadRequest, "invalid_request_error", "withdraw_failed", err.Error())
		}
		return
	}
	setNoStoreHeaders(w.Header())
	writeJSON(w, http.StatusOK, payout)
}

func adminPayoutResponseMap(p sellermarket.PayoutRecord) map[string]any {
	return map[string]any{
		"id":                p.ID,
		"seller_account_id": p.SellerAccount,
		"payout_address":    p.PayoutAddress,
		"amount_usdc":       p.AmountUSDC,
		"status":            p.Status,
		"mode":              p.Mode,
		"tx_hash":           p.TxHash,
		"trigger_reason":    p.TriggerReason,
		"created_at":        p.CreatedAt,
		"settled_at":        p.SettledAt,
	}
}

// GET /admin/seller-payouts
func (s *Server) handleAdminSellerPayouts(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w.Header())
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !s.operatorAuthorized(w, r) {
		return
	}
	rt := s.getSellerMarket()
	if rt == nil || rt.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "seller_marketplace_unavailable", "Seller marketplace is not enabled")
		return
	}
	statusFilter := strings.TrimSpace(r.URL.Query().Get("status"))
	limit := 50
	if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_limit", "limit must be a positive integer")
			return
		}
		limit = parsed
	}
	items, err := rt.Store.ListAdminPayouts(r.Context(), statusFilter, limit)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_query", err.Error())
		return
	}
	out := make([]map[string]any, 0, len(items))
	for _, p := range items {
		out = append(out, adminPayoutResponseMap(p))
	}
	setNoStoreHeaders(w.Header())
	writeJSON(w, http.StatusOK, map[string]any{"payouts": out})
}

// POST /admin/seller-payouts/{id}/mark-paid | /admin/seller-payouts/{id}/fail
func (s *Server) handleAdminSellerPayoutAction(w http.ResponseWriter, r *http.Request) {
	setNoStoreHeaders(w.Header())
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	if !s.operatorAuthorized(w, r) {
		return
	}
	rt := s.getSellerMarket()
	if rt == nil || rt.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "service_unavailable", "seller_marketplace_unavailable", "Seller marketplace is not enabled")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/admin/seller-payouts/")
	switch {
	case strings.HasSuffix(rest, "/mark-paid"):
		payoutID := strings.Trim(strings.TrimSuffix(rest, "/mark-paid"), "/")
		if payoutID == "" || strings.Contains(payoutID, "/") {
			writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Payout not found")
			return
		}
		var req struct {
			TxHash string `json:"tx_hash"`
		}
		if !decodeSellerJSON(w, r, &req) {
			return
		}
		updated, err := rt.Store.MarkPayoutPaid(r.Context(), payoutID, req.TxHash, s.now().UTC())
		if err != nil {
			switch {
			case errors.Is(err, sellermarket.ErrInvalidTxHash):
				writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_tx_hash", "tx_hash must be a 0x-prefixed 32-byte hex hash")
			case errors.Is(err, sellermarket.ErrPayoutNotFound):
				writeError(w, http.StatusNotFound, "invalid_request_error", "payout_not_found", "Payout not found")
			case errors.Is(err, sellermarket.ErrInvalidPayoutTransition):
				writeError(w, http.StatusConflict, "invalid_request_error", "invalid_payout_transition", err.Error())
			default:
				writeError(w, http.StatusInternalServerError, "server_error", "mark_paid_failed", "Could not mark payout paid")
			}
			return
		}
		setNoStoreHeaders(w.Header())
		writeJSON(w, http.StatusOK, map[string]any{"payout": adminPayoutResponseMap(updated)})
	case strings.HasSuffix(rest, "/fail"):
		payoutID := strings.Trim(strings.TrimSuffix(rest, "/fail"), "/")
		if payoutID == "" || strings.Contains(payoutID, "/") {
			writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Payout not found")
			return
		}
		var req struct {
			Reason string `json:"reason,omitempty"`
		}
		if r.ContentLength > 0 {
			if !decodeSellerJSON(w, r, &req) {
				return
			}
		}
		updated, err := rt.Store.FailPayoutAndRelease(r.Context(), payoutID, req.Reason, s.now().UTC())
		if err != nil {
			switch {
			case errors.Is(err, sellermarket.ErrPayoutNotFound):
				writeError(w, http.StatusNotFound, "invalid_request_error", "payout_not_found", "Payout not found")
			case errors.Is(err, sellermarket.ErrInvalidPayoutTransition):
				writeError(w, http.StatusConflict, "invalid_request_error", "invalid_payout_transition", err.Error())
			default:
				writeError(w, http.StatusInternalServerError, "server_error", "fail_payout_failed", "Could not fail payout")
			}
			return
		}
		setNoStoreHeaders(w.Header())
		writeJSON(w, http.StatusOK, map[string]any{"payout": adminPayoutResponseMap(updated)})
	default:
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Admin seller payout action not found")
	}
}

func offerResponseMap(o sellermarket.Offer, day string) map[string]any {
	return map[string]any{
		"id":                   o.ID,
		"provider_id":          o.ProviderID,
		"base_url":             o.BaseURL,
		"route_kind":           o.RouteKind,
		"model":                o.Model,
		"upstream_model":       o.UpstreamModel,
		"key_last4":            o.KeyLast4,
		"pricing_mode":         o.PricingMode,
		"cost_multiplier":      o.CostMultiplier,
		"cap_daily_usd":        o.CapDailyUSD,
		"daily_spent_usd":      o.DailySpentUSD,
		"remaining_daily_usd":  o.RemainingDailyCapUSD(day),
		"rpm_cap":              o.RPMCap,
		"concurrency_cap":      o.ConcurrencyCap,
		"payout_address":       o.PayoutAddress,
		"status":               o.Status,
		"healthy":              o.Healthy,
		"consecutive_failures": o.ConsecutiveFailures,
		"backoff_until":        o.BackoffUntil,
		"last_error_code":      o.LastErrorCode,
		"last_error_status":    o.LastErrorStatus,
		"last_error_message":   o.LastErrorMessage,
		"created_at":           o.CreatedAt,
		"updated_at":           o.UpdatedAt,
	}
}

func filterCandidateModels(all []sellermarket.ProviderModel, requested []string) []sellermarket.ProviderModel {
	if len(requested) == 0 {
		return all
	}
	want := make(map[string]struct{}, len(requested))
	for _, m := range requested {
		want[strings.ToLower(strings.TrimSpace(m))] = struct{}{}
	}
	var out []sellermarket.ProviderModel
	for _, pm := range all {
		if _, ok := want[strings.ToLower(pm.ModelID)]; ok {
			out = append(out, pm)
		}
	}
	return out
}

func findProviderModel(spec sellermarket.ProviderSpec, modelID string) (sellermarket.ProviderModel, bool) {
	m := strings.ToLower(strings.TrimSpace(modelID))
	for _, pm := range spec.SupportedModels {
		if strings.ToLower(pm.ModelID) == m {
			return pm, true
		}
	}
	return sellermarket.ProviderModel{}, false
}
