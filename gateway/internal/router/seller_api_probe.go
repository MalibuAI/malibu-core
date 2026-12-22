package router

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/sellermarket"
)

// SPEC-056 live checks of seller provider keys: discover before listing and
// check-again for a retired offer.

const (
	sellerProbeReuseWindow = 2 * time.Minute
	sellerDiscoverParallel = 4
	sellerDiscoverDeadline = 60 * time.Second // 5 waves of 10 s probes, plus slack
)

// probeKey names a (seller, provider key, endpoint, model) live check; the
// key appears only as its HMAC fingerprint.
func (sm *SellerMarket) probeKey(account, apiKey, baseURL, model string) string {
	return strings.Join([]string{account, sm.Vault.KeyFingerprint(apiKey), baseURL, strings.ToLower(model)}, "\x00")
}

// takeVerified consumes a passing live check from within the reuse window,
// so one create right after discover does not probe (and spend budget)
// again. Each discover pass covers at most one create.
func (sm *SellerMarket) takeVerified(k string, now time.Time) bool {
	sm.probeMu.Lock()
	defer sm.probeMu.Unlock()
	t, ok := sm.verified[k]
	delete(sm.verified, k)
	return ok && now.Sub(t) < sellerProbeReuseWindow
}

func (sm *SellerMarket) markVerified(k string, now time.Time) {
	sm.probeMu.Lock()
	defer sm.probeMu.Unlock()
	if sm.verified == nil {
		sm.verified = make(map[string]time.Time)
	}
	if len(sm.verified) >= sellerMaxProbeRateEntries {
		for vk, t := range sm.verified {
			if now.Sub(t) >= sellerProbeReuseWindow {
				delete(sm.verified, vk)
			}
		}
		if len(sm.verified) >= sellerMaxProbeRateEntries {
			return
		}
	}
	sm.verified[k] = now
}

// probeView is the seller-facing result of a live check. It leaves out the
// upstream model ID and the provider's raw reply.
func probeView(pr sellermarket.ProbeResult) map[string]any {
	return map[string]any{"model_id": pr.ModelID, "ok": pr.OK, "status_code": pr.StatusCode, "latency_ms": pr.LatencyMS, "error_code": pr.ErrorCode}
}

func (s *Server) handleSellerDiscover(w http.ResponseWriter, r *http.Request, sm *SellerMarket, a sellerAuth) {
	var req struct {
		ProviderID string   `json:"provider_id"`
		APIKey     string   `json:"api_key"`
		Region     string   `json:"region,omitempty"`
		Models     []string `json:"models,omitempty"`
	}
	if !decodeSellerJSON(w, r, &req, false) {
		return
	}
	if sellermarket.ValidateKeyFormat(req.APIKey) != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_key_format", "That doesn't look like a provider API key")
		return
	}
	spec, baseURL, code, msg := s.resolveSellerProvider(req.ProviderID, req.Region)
	if code != "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", code, msg)
		return
	}
	want := map[string]bool{}
	for _, m := range req.Models {
		if k := strings.ToLower(strings.TrimSpace(m)); k != "" {
			want[k] = true
		}
	}
	if len(want) > sellerMaxModelsPerRequest {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "too_many_models", fmt.Sprintf("At most %d models per request", sellerMaxModelsPerRequest))
		return
	}
	var candidates []sellermarket.ProviderModel
	for _, m := range spec.SupportedModels {
		if (len(want) == 0 || want[strings.ToLower(m.ModelID)]) && strings.TrimSpace(m.UpstreamModelID) != "" {
			candidates = append(candidates, m)
		}
	}
	truncated := len(candidates) > sellerMaxModelsPerRequest
	candidates = candidates[:min(len(candidates), sellerMaxModelsPerRequest)]
	if len(candidates) == 0 && len(want) > 0 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "model_not_supported", "None of those models is sold through this provider")
		return
	}
	if len(candidates) == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "no_servable_models", "This key can't call any model Malibu sells right now")
		return
	}
	if !sm.allowProbe(a.AccountID, auth.NormalizeIPBucket(s.clientIP(r)), len(candidates), s.now().UTC()) {
		writeProbeRateLimited(w)
		return
	}
	// After the probe budget, so the deny check is no free key oracle.
	if sellerDenied(w, r, sm, req.APIKey) {
		return
	}
	// Probe a few models at a time under one deadline; stop early once the
	// provider rejects the key or an OpenAI-style 429 reports the account
	// out of quota (both hold for every model; a bare 402 may be per model).
	ctx, cancel := context.WithTimeout(r.Context(), sellerDiscoverDeadline)
	defer cancel()
	prs := make([]sellermarket.ProbeResult, len(candidates))
	sem := make(chan struct{}, sellerDiscoverParallel)
	var wg sync.WaitGroup
	for i, m := range candidates {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if ctx.Err() != nil {
				prs[i] = sellermarket.ProbeResult{ModelID: m.ModelID, ErrorCode: "provider_probe_failed"}
				return
			}
			prs[i] = sm.Prober.ProbeModel(ctx, spec, baseURL, m, req.APIKey)
			if prs[i].ErrorCode == "invalid_key" || (prs[i].ErrorCode == "provider_quota_exhausted" && prs[i].StatusCode == http.StatusTooManyRequests) {
				cancel()
			}
		}()
	}
	wg.Wait()
	results := make([]map[string]any, 0, len(candidates))
	passed := 0
	var transient *sellerFailure
	quota := false
	for i, m := range candidates {
		pr := prs[i]
		if pr.ErrorCode == "invalid_key" {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_key", "The provider rejected this key")
			return
		}
		quota = quota || pr.ErrorCode == "provider_quota_exhausted"
		if pr.OK {
			passed++
			sm.markVerified(sm.probeKey(a.AccountID, req.APIKey, baseURL, m.ModelID), s.now().UTC())
		} else if f := probeFailure(pr); transient == nil && f.Status != http.StatusBadRequest {
			transient = f
		}
		results = append(results, map[string]any{"model_id": m.ModelID, "display_name": m.DisplayName, "check": probeView(pr)})
	}
	if passed == 0 && quota {
		f := probeFailure(sellermarket.ProbeResult{ErrorCode: "provider_quota_exhausted"})
		writeError(w, f.Status, sellerErrType(f.Status), f.Code, f.Message)
		return
	}
	if passed == 0 && transient != nil {
		writeError(w, transient.Status, sellerErrType(transient.Status), transient.Code, transient.Message)
		return
	}
	if passed == 0 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "no_servable_models", "This key can't call any model Malibu sells right now")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"provider_id": spec.ID, "provider_name": spec.Name, "base_url": baseURL,
		"key_last4": sellermarket.KeyLast4(req.APIKey), "models": results, "truncated": truncated,
	})
}

// handleSellerCheckAgain re-probes a retired offer with its stored key and,
// on success, reactivates it. Active offers recover through passive health
// only, so a check-again can never cut a backoff short. The model must still
// be sold through the provider, at the same upstream model.
func (s *Server) handleSellerCheckAgain(w http.ResponseWriter, r *http.Request, sm *SellerMarket, a sellerAuth, id string) {
	o, err := sm.Store.GetOfferForAccount(r.Context(), a.AccountID, id)
	if errors.Is(err, sellermarket.ErrOfferNotFound) {
		writeError(w, http.StatusNotFound, "invalid_request_error", "offer_not_found", "Offer not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "offers_list_failed", "Could not load the offer")
		return
	}
	if o.Status == sellermarket.OfferStatusReported {
		writeCredentialReported(w)
		return
	}
	if o.Status != sellermarket.OfferStatusChronicFailure {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_offer", "Only a retired offer can be checked again")
		return
	}
	var spec sellermarket.ProviderSpec
	for _, p := range s.sellerProviders() {
		if p.ID == o.ProviderID {
			spec = p
		}
	}
	if spec.ID == "" || sellermarket.ValidateAllowlistedURL(spec, o.BaseURL) != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "vendor_not_supported", "That provider is no longer allowlisted")
		return
	}
	var pm sellermarket.ProviderModel
	for _, m := range spec.SupportedModels {
		if strings.EqualFold(m.ModelID, o.Model) {
			pm = m
		}
	}
	if pm.ModelID == "" || pm.UpstreamModelID != o.UpstreamModel {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "model_not_supported", "That model is no longer sold through this provider; delete the offer and list it again")
		return
	}
	if !sm.allowProbe(a.AccountID, auth.NormalizeIPBucket(s.clientIP(r)), 1, s.now().UTC()) {
		writeProbeRateLimited(w)
		return
	}
	key, err := sm.Book.DecryptOfferKey(o)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "vault_error", "Could not read the stored key")
		return
	}
	pr := sm.Prober.ProbeModel(r.Context(), spec, o.BaseURL, pm, key)
	now := s.now().UTC()
	if !pr.OK {
		if err := sm.Store.AppendProbeFailure(r.Context(), a.AccountID, id, pr.StatusCode, cmpOr(pr.ErrorCode, "provider_probe_failed"), now); err != nil {
			slog.Warn("seller probe failure not recorded", "request_id", requestID(r), "offer_id", id, "error", err)
		}
		f := probeFailure(pr)
		writeError(w, f.Status, sellerErrType(f.Status), f.Code, f.Message)
		return
	}
	o, err = sm.Store.RestoreOfferTx(r.Context(), a.AccountID, id, now)
	if errors.Is(err, sellermarket.ErrOfferNotFound) {
		writeError(w, http.StatusNotFound, "invalid_request_error", "offer_not_found", "Offer not found")
		return
	}
	if errors.Is(err, sellermarket.ErrInvalidOffer) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_offer", "Only a retired offer can be checked again")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "offer_restore_failed", "Could not restore the offer")
		return
	}
	sm.Book.Invalidate(id)
	refreshSellerOffer(r, sm, id)
	payout, _ := boundWallet(r.Context(), sm, a.AccountID)
	writeJSON(w, http.StatusOK, map[string]any{"offer": offerView(sm, o, now.Format(time.DateOnly), payout), "check": probeView(pr)})
}
