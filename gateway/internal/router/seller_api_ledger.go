package router

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/sellermarket"
)

// SPEC-056 seller payout wallet, earnings and payout routes: thin proxies to
// the Coordinator seller ledger (SPEC-005 Appendix H). The Gateway stores no
// balance, wallet or payout.

const (
	sellerLedgerFeedLimit       = 50
	sellerMaxWithdrawsPerMinute = 5
)

func writeSellerLedgerError(w http.ResponseWriter, err error) {
	var le *sellermarket.LedgerError
	if !errors.As(err, &le) {
		le = sellermarket.ErrLedgerUnavailable.(*sellermarket.LedgerError)
	}
	writeError(w, le.Status, le.Type, le.Code, le.Message)
}

// boundWallet returns the seller's Coordinator-bound payout wallet ("" when
// unbound). ok is false when the ledger cannot answer.
func boundWallet(ctx context.Context, sm *SellerMarket, account string) (string, bool) {
	if sm.Ledger == nil {
		return "", false
	}
	sum, err := sm.Ledger.Summary(ctx, account, 1)
	if err != nil {
		return "", false
	}
	if sum.Wallet == nil {
		return "", true
	}
	return sum.Wallet.PayoutAddress, true
}

// checkPayoutAddress validates a payout address for the seller: a SIWE
// seller may use only its verified wallet, and nobody may claim the wallet
// of another SIWE seller account.
func checkPayoutAddress(ctx context.Context, sm *SellerMarket, a sellerAuth, raw string) (string, int, string, string) {
	addr, err := sellermarket.ValidateBaseAddress(raw)
	if err != nil {
		return "", http.StatusBadRequest, "invalid_payout_address", "A valid Base payout address is required"
	}
	if a.Wallet != "" && !strings.EqualFold(addr, a.Wallet) {
		return "", http.StatusForbidden, "payout_address_mismatch", "A wallet-signed seller key pays out only to its own wallet"
	}
	if owner := sellermarket.SellerAccountIDForWallet(addr); owner != a.AccountID {
		keys, err := sm.Store.ListSellerAPIKeys(ctx, owner)
		if err != nil {
			return "", http.StatusInternalServerError, "seller_auth_failed", "Could not verify the payout wallet"
		}
		if len(keys) > 0 {
			return "", http.StatusForbidden, "payout_address_mismatch", "That wallet belongs to another seller account"
		}
	}
	return addr, 0, "", ""
}

// handleSellerPayoutWallet binds the seller's payout wallet once. A console
// seller proves a fresh GitHub sign-in (X-Malibu-Seller-Bind-Ticket) and
// control of the wallet with a signed seller SIWE challenge (POST
// /auth/challenge for that address); a wallet-signed ml_seller_ key
// already proved its own wallet. A bound wallet is locked: an API key alone
// can never move earnings to another wallet.
func (s *Server) handleSellerPayoutWallet(w http.ResponseWriter, r *http.Request, sm *SellerMarket, a sellerAuth) {
	var req struct {
		PayoutAddress string `json:"payout_address"`
		Nonce         string `json:"nonce,omitempty"`
		Signature     string `json:"signature,omitempty"`
	}
	if !decodeSellerJSON(w, r, &req, false) {
		return
	}
	if _, err := sellermarket.ValidateBaseAddress(req.PayoutAddress); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_payout_address", "A valid Base payout address is required")
		return
	}
	bound, ok := boundWallet(r.Context(), sm, a.AccountID)
	if !ok {
		writeSellerLedgerError(w, nil)
		return
	}
	if bound != "" {
		if !strings.EqualFold(bound, strings.TrimSpace(req.PayoutAddress)) {
			writeError(w, http.StatusConflict, "invalid_request_error", "payout_wallet_locked", "Your payout wallet is already bound and cannot be changed")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"payout_address": bound})
		return
	}
	addr, status, code, msg := checkPayoutAddress(r.Context(), sm, a, req.PayoutAddress)
	if status != 0 {
		writeError(w, status, sellerErrType(status), code, msg)
		return
	}
	via := "seller_key"
	if a.Wallet == "" {
		// A console seller's first bind needs a fresh GitHub sign-in (the
		// seller_bind ticket) and a signature from the wallet itself.
		via = "console"
		ticket := r.Header.Get(SellerBindTicketHeader)
		if err := sm.Store.CheckBindTicket(r.Context(), ticket, a.AccountID, s.now().UTC()); err != nil {
			writeBindTicketError(w, err)
			return
		}
		if strings.TrimSpace(req.Nonce) == "" || strings.TrimSpace(req.Signature) == "" {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "payout_wallet_signature_required", "Sign a seller challenge with this wallet to bind it")
			return
		}
		if _, err := sellermarket.VerifySIWEChallenge(r.Context(), sm.Store, addr, req.Nonce, req.Signature, s.now().UTC()); err != nil {
			writeSIWEError(w, err)
			return
		}
		if err := sm.Store.ConsumeBindTicket(r.Context(), ticket, a.AccountID, s.now().UTC()); err != nil {
			writeBindTicketError(w, err)
			return
		}
	}
	wallet, err := sm.Ledger.BindWallet(r.Context(), a.AccountID, addr)
	if err != nil {
		writeSellerLedgerError(w, err)
		return
	}
	sm.Book.RefreshWallet(r.Context(), a.AccountID)
	s.sellerWalletBound(r, a.AccountID, wallet.PayoutAddress, via)
	writeJSON(w, http.StatusOK, map[string]any{"payout_address": wallet.PayoutAddress, "updated_at": wallet.UpdatedAtUTC})
}

func (s *Server) handleSellerEarnings(w http.ResponseWriter, r *http.Request, sm *SellerMarket, a sellerAuth) {
	sum, err := sm.Ledger.Summary(r.Context(), a.AccountID, sellerLedgerFeedLimit)
	if err != nil {
		writeSellerLedgerError(w, err)
		return
	}
	offers, err := sm.Store.ListOffersByAccount(r.Context(), a.AccountID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "offers_list_failed", "Could not list seller offers")
		return
	}
	day := s.now().UTC().Format(time.DateOnly)
	models := map[string]string{}
	var capCredits int64
	uncapped := false
	for _, o := range offers {
		models[o.ID] = o.Model
		if o.Status == sellermarket.OfferStatusActive {
			capCredits += o.CapDailyCredits
			uncapped = uncapped || o.CapDailyCredits <= 0
		}
	}
	if uncapped {
		capCredits = 0
	}
	// The feed holds only the newest earnings (newest first), so today's total
	// is exact only when the feed reaches back past today.
	var today int64
	feed := make([]map[string]any, 0, len(sum.RecentEarnings))
	for _, e := range sum.RecentEarnings {
		if strings.HasPrefix(e.CreatedAtUTC, day) {
			today += e.AmountCredits
		}
		feed = append(feed, map[string]any{"id": e.EarningID, "offer_id": e.OfferID, "model": models[e.OfferID], "seller_earned_usd": creditsUSD(e.AmountCredits), "created_at": e.CreatedAtUTC})
	}
	n := len(sum.RecentEarnings)
	partial := n >= sellerLedgerFeedLimit && strings.HasPrefix(sum.RecentEarnings[n-1].CreatedAtUTC, day)
	writeJSON(w, http.StatusOK, map[string]any{
		"available_usdc": creditsUSD(sum.AvailableCredits), "pending_usdc": creditsUSD(sum.PendingCredits),
		"in_flight_usdc": creditsUSD(sum.InFlightCredits), "paid_usdc": creditsUSD(sum.PaidCredits),
		"converted_usdc":    creditsUSD(sum.ConvertedCredits),
		"total_earned_usdc": creditsUSD(sum.TotalEarned), "today_earned_usd": creditsUSD(today), "today_earned_partial": partial,
		"today_cap_usd": creditsUSD(capCredits), "today_cap_unlimited": uncapped, "recent_requests": len(feed), "feed": feed,
		"hold_window_hours": sum.HoldWindowHours, "next_mature_at_utc": sum.NextMatureAtUTC, "voided_usdc": creditsUSD(sum.VoidedCredits),
		"track": sum.Track, "trust_level": sum.TrustLevel, "frozen": sum.Frozen, "frozen_code": frozenCode(sum.Frozen),
		"demand_by_model": sm.Book.SellerDemand(a.AccountID),
	})
}

// frozenCode is the only freeze detail sellers see (SPEC-056-R009): the
// operator's free-text reason stays internal.
func frozenCode(frozen bool) any {
	if frozen {
		return "seller_frozen"
	}
	return nil
}

func (s *Server) handleSellerPayouts(w http.ResponseWriter, r *http.Request, sm *SellerMarket, a sellerAuth) {
	sum, err := sm.Ledger.Summary(r.Context(), a.AccountID, 1)
	if err != nil {
		writeSellerLedgerError(w, err)
		return
	}
	payouts, err := sm.Ledger.ListPayouts(r.Context(), a.AccountID, sellerLedgerFeedLimit)
	if err != nil {
		writeSellerLedgerError(w, err)
		return
	}
	history := make([]map[string]any, 0, len(payouts))
	for _, p := range payouts {
		history = append(history, payoutView(p))
	}
	payout := ""
	if sum.Wallet != nil {
		payout = sum.Wallet.PayoutAddress
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"available_usdc": creditsUSD(sum.AvailableCredits), "in_flight_usdc": creditsUSD(sum.InFlightCredits),
		"paid_usdc": creditsUSD(sum.PaidCredits), "converted_usdc": creditsUSD(sum.ConvertedCredits),
		"min_payout_usdc": creditsUSD(sum.MinPayoutCredits),
		"payout_address":  payout, "history": history, "frozen": sum.Frozen, "frozen_code": frozenCode(sum.Frozen),
	})
}

func payoutView(p sellermarket.LedgerPayout) map[string]any {
	return map[string]any{
		"payout_id": p.PayoutID, "amount_usdc": creditsUSD(p.AmountCredits), "status": p.Status, "mode": p.Mode,
		"payout_address": p.PayoutAddress, "tx_hash": p.TxHash, "requested_at": p.RequestedAtUTC, "paid_at": p.PaidAtUTC,
	}
}

// handleSellerWithdraw forwards a withdrawal to the Coordinator. The Console
// sends payout_address; it or expected_payout_address is required and pins
// the destination, so a wallet changed meanwhile fails instead of paying it.
func (s *Server) handleSellerWithdraw(w http.ResponseWriter, r *http.Request, sm *SellerMarket, a sellerAuth) {
	var req struct {
		Mode                  string `json:"mode,omitempty"`
		PayoutAddress         string `json:"payout_address,omitempty"`
		ExpectedPayoutAddress string `json:"expected_payout_address,omitempty"`
		AmountCredits         *int64 `json:"amount_credits,omitempty"` // micro-USDC; absent = all available
	}
	if !decodeSellerJSON(w, r, &req, true) {
		return
	}
	payoutAddr, expectedAddr := strings.TrimSpace(req.PayoutAddress), strings.TrimSpace(req.ExpectedPayoutAddress)
	if payoutAddr == "" && expectedAddr == "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_payout_address", "Give payout_address: the bound Base wallet to pay")
		return
	}
	if payoutAddr != "" && expectedAddr != "" && !strings.EqualFold(payoutAddr, expectedAddr) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_payout_address", "payout_address and expected_payout_address differ")
		return
	}
	if mode := strings.TrimSpace(req.Mode); mode != "" && mode != "sponsored" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "seller_ledger_invalid", "Only sponsored payouts are supported")
		return
	}
	if !sm.allowBudget(&sm.withdraws, a.AccountID, auth.NormalizeIPBucket(s.clientIP(r)), sellerMaxWithdrawsPerMinute, 1, s.now().UTC()) {
		w.Header().Set("Retry-After", "60")
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "seller_withdraw_rate_limited", "Too many withdrawal requests; wait a minute before retrying")
		return
	}
	var amount int64
	if req.AmountCredits != nil {
		if amount = *req.AmountCredits; amount <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "seller_ledger_invalid", "amount_credits must be positive")
			return
		}
	}
	p, err := sm.Ledger.Withdraw(r.Context(), a.AccountID, sellermarket.WithdrawRequest{
		ExpectedPayoutAddress: cmpOr(expectedAddr, payoutAddr), AmountCredits: amount, Mode: strings.TrimSpace(req.Mode),
	})
	if err != nil {
		writeSellerLedgerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, payoutView(p))
}

// handleSellerConvertCredits proxies POST /v1/seller/payouts/convert-credits to
// the Coordinator seller ledger (SPEC-005 Appendix H.2, SPEC-056-R003).
// Wallet-only ml_seller_ bearers (synthetic seller_wallet_* accounts with no
// buyer API key) are refused with 403 seller_credit_convert_requires_console_account
// so converted credits can never be stranded.
func (s *Server) handleSellerConvertCredits(w http.ResponseWriter, r *http.Request, sm *SellerMarket, a sellerAuth) {
	if a.Wallet != "" || strings.HasPrefix(strings.ToLower(strings.TrimSpace(a.AccountID)), sellermarket.SellerWalletAccountPrefix) {
		writeError(w, http.StatusForbidden, "permission_error", "seller_credit_convert_requires_console_account", "Sign in with a Malibu Console account to convert earnings into API credits")
		return
	}
	var req struct {
		IdempotencyKey string `json:"idempotency_key"`
		AmountCredits  *int64 `json:"amount_credits,omitempty"`
	}
	if !decodeSellerJSON(w, r, &req, false) {
		return
	}
	idem := strings.TrimSpace(req.IdempotencyKey)
	if idem == "" || len(idem) > 128 {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "seller_ledger_invalid", "idempotency_key must be 1 to 128 characters")
		return
	}
	for i := 0; i < len(idem); i++ {
		if idem[i] < 0x21 || idem[i] > 0x7e {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "seller_ledger_invalid", "idempotency_key must contain only printable ASCII characters")
			return
		}
	}
	var amount int64
	if req.AmountCredits != nil {
		if amount = *req.AmountCredits; amount <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "seller_ledger_invalid", "amount_credits must be positive")
			return
		}
	}
	if !sm.allowBudget(&sm.withdraws, a.AccountID, auth.NormalizeIPBucket(s.clientIP(r)), sellerMaxWithdrawsPerMinute, 1, s.now().UTC()) {
		w.Header().Set("Retry-After", "60")
		writeError(w, http.StatusTooManyRequests, "rate_limit_error", "seller_withdraw_rate_limited", "Too many payout requests; wait a minute before retrying")
		return
	}
	conv, err := sm.Ledger.ConvertCredits(r.Context(), a.AccountID, sellermarket.ConvertCreditsRequest{
		IdempotencyKey: idem, AmountCredits: amount,
	})
	if err != nil {
		writeSellerLedgerError(w, err)
		return
	}
	sellerMetrics.creditConversions.Add(1)
	writeJSON(w, http.StatusOK, map[string]any{
		"conversion_id":   conv.ConversionID,
		"amount_usdc":     creditsUSD(conv.AmountCredits),
		"amount_credits":  conv.AmountCredits,
		"promo_grant_id":  conv.PromoGrantID,
		"idempotency_key": conv.IdempotencyKey,
		"created_at":      conv.CreatedAtUTC,
	})
}
