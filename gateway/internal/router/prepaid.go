package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// SPEC-052 prepaid balance, gateway side. The coordinator holds the balance and
// takes the payment; the gateway verifies the API key and proxies. An account
// that paid in is forwarded once its free quota is spent, through the same
// chat-hop admission as a SPEC-050 allowance.

const (
	prepaidUpstreamPrefix = "/internal/prepaid/"
	prepaidAccountHeader  = "X-MacProvider-Prepaid-Account-ID"
	prepaidResourceHeader = "X-MacProvider-Prepaid-Resource-URL"

	// prepaidAccountPrefix starts the id of an account created without a
	// sign-in. It has no free quota: only its balance pays.
	prepaidAccountPrefix = "prepaid"
	// prepaidMarker is stored as an allowance "day" that never ends. It sorts
	// after every date, so the weekly prune keeps it.
	prepaidMarker = "prepaid"

	prepaidTopUpTimeout = 75 * time.Second
)

func isPrepaidAccount(accountID string) bool {
	return strings.HasPrefix(accountID, prepaidAccountPrefix+"_")
}

// handleBalance serves GET /v1/balance, POST /v1/balance/topup (x402),
// POST /v1/balance/deposit-intent, POST /v1/balance/deposit-tx, POST /v1/balance/account,
// GET and PUT /v1/balance/alerts, and POST /v1/balance/alerts/test.
func (s *Server) handleBalance(w http.ResponseWriter, r *http.Request) {
	route, method := "balance", http.MethodGet
	forwardBody := false
	switch strings.TrimPrefix(r.URL.Path, "/v1/balance") {
	case "":
	case "/topup":
		route, method = "topup", http.MethodPost
	case "/deposit-intent":
		route, method, forwardBody = "deposit-intent", http.MethodPost, true
	case "/deposit-tx":
		route, method, forwardBody = "deposit-tx", http.MethodPost, true
	case "/account":
		s.handlePrepaidAccount(w, r)
		return
	case "/alerts":
		s.handleBalanceAlerts(w, r, false)
		return
	case "/alerts/test":
		s.handleBalanceAlerts(w, r, true)
		return
	case "/stripe/checkout":
		s.handleStripeCheckout(w, r)
		return
	case "/auto-recharge":
		s.handleAutoRecharge(w, r)
		return
	default:
		writeError(w, http.StatusNotFound, "invalid_request_error", "not_found", "Not Found")
		return
	}
	if r.Method != method {
		w.Header().Set("Allow", method)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	var validation storage.KeyValidation
	var ok bool
	if forwardBody {
		validation, ok = s.rejectEphemeralTokensForBilling(w, r)
	} else {
		validation, ok = s.requireBearer(w, r)
	}
	if !ok {
		return
	}
	unreachable := func() {
		writeError(w, http.StatusBadGateway, "api_error", "balance_upstream_error", "Could not reach the balance service")
	}
	var reqBody []byte
	if forwardBody {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, affiliateProxyMaxBody))
		if err != nil {
			drainIfMaxBytesExceeded(w, r, err, affiliateProxyMaxBody+1)
			writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body too large")
			return
		}
		reqBody = raw
	}
	timeout := s.cfg.CoordinatorTimeout()
	target := strings.TrimRight(s.coordinatorBuyerURL(), "/") + prepaidUpstreamPrefix + route
	resourceURL := strings.TrimRight(s.cfg.Public.BaseURL, "/") + "/v1/balance/topup"
	if route == "topup" {
		if !s.admitChatStart(w, r, validation.AccountID) {
			return
		}
		timeout = prepaidTopUpTimeout
		if amount := r.URL.Query().Get("amount"); amount != "" {
			query := "?amount=" + url.QueryEscape(amount)
			target += query
			resourceURL += query
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	upReq, err := newInternalUpstreamRequest(ctx, method, target, prepaidUpstreamPrefix, reqBody)
	if err != nil {
		unreachable()
		return
	}
	upReq.Header.Set("Authorization", "Bearer "+s.cfg.Coordinator.UpstreamCoordinatorBearer())
	upReq.Header.Set(prepaidAccountHeader, validation.AccountID)
	upReq.Header.Set(prepaidResourceHeader, resourceURL)
	if forwardBody {
		upReq.Header.Set("Content-Type", "application/json")
	}
	upReq.Header.Set("X-Request-ID", requestID(r))
	if payment := r.Header.Get("PAYMENT-SIGNATURE"); payment != "" && route == "topup" {
		upReq.Header.Set("PAYMENT-SIGNATURE", payment)
		// Before the answer, which the buyer or this gateway may lose.
		s.notePrepaid(r.Context(), validation.AccountID)
	}
	resp, err := s.client.Do(upReq)
	if err != nil {
		unreachable()
		return
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, stakeProxyMaxResult+1))
	if err != nil || len(payload) > stakeProxyMaxResult || resp.StatusCode == http.StatusUnauthorized {
		unreachable()
		return
	}
	if resp.StatusCode == http.StatusOK && (route == "balance" || route == "topup") {
		_ = s.syncWalletFreeTierFromBalance(r.Context(), validation.AccountID, requestID(r), payload, false)
	}
	if resp.StatusCode == http.StatusOK && hasSpendablePrepaidBalance(payload) {
		s.noteAccountFunding(validation.AccountID, true)
	} else if route == "balance" && resp.StatusCode == http.StatusOK {
		s.noteAccountFunding(validation.AccountID, false)
	}
	if (route == "deposit-intent" || route == "deposit-tx") && resp.StatusCode/100 == 2 {
		s.notePrepaid(r.Context(), validation.AccountID)
		if route == "deposit-tx" && resp.StatusCode == http.StatusOK && !isPrepaidAccount(validation.AccountID) && hasCreditedDepositStatus(payload) && s.isPrepaidOnlyAccountBestEffort(validation.AccountID) {
			s.probePrepaidBalance(r.Context(), validation.AccountID, true, true)
		}
	} else if route == "deposit-tx" && resp.StatusCode == http.StatusConflict && !isPrepaidAccount(validation.AccountID) && isAlreadyCreditedConflict(payload) && s.isPrepaidOnlyAccountBestEffort(validation.AccountID) {
		s.notePrepaid(r.Context(), validation.AccountID)
		s.probePrepaidBalance(r.Context(), validation.AccountID, true, true)
	} else if hasPositivePrepaidBalance(payload) {
		s.notePrepaid(r.Context(), validation.AccountID)
	} else if route == "balance" && resp.StatusCode == http.StatusOK {
		s.recordPrepaidZeroProbe(validation.AccountID, s.now().UTC())
	}
	for _, name := range []string{"PAYMENT-REQUIRED", "PAYMENT-RESPONSE"} {
		if v := resp.Header.Get(name); v != "" {
			w.Header().Set(name, v)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	setNoStoreHeaders(w.Header())
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(payload)
}

func hasCreditedDepositStatus(payload []byte) bool {
	var res struct {
		Status string `json:"status"`
	}
	return json.Unmarshal(payload, &res) == nil && res.Status == "credited"
}

func isAlreadyCreditedConflict(payload []byte) bool {
	var res struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	return json.Unmarshal(payload, &res) == nil && res.Error.Code == "tx_already_credited"
}

func hasPositivePrepaidBalance(payload []byte) bool {
	var balance struct {
		Paid          string `json:"paid"`
		Available     string `json:"available"`
		CreditBalance string `json:"credit_balance"`
		Status        string `json:"status"`
	}
	if json.Unmarshal(payload, &balance) != nil {
		return false
	}
	return strings.Trim(balance.Paid, "0.") != "" ||
		strings.Trim(balance.Available, "0.") != "" ||
		strings.Trim(balance.CreditBalance, "0.") != "" ||
		balance.Status == "credited"
}

// hasSpendablePrepaidBalance reports a coordinator answer showing credit the
// account can still spend now (available or promo credit, or a deposit just
// credited). Cumulative paid credits alone do not count.
func hasSpendablePrepaidBalance(payload []byte) bool {
	var balance struct {
		Available     string `json:"available"`
		CreditBalance string `json:"credit_balance"`
		Status        string `json:"status"`
	}
	if json.Unmarshal(payload, &balance) != nil {
		return false
	}
	return positiveDecimal(balance.Available) || positiveDecimal(balance.CreditBalance) ||
		balance.Status == "credited"
}

// positiveDecimal reports a finite decimal string above zero; empty,
// malformed, zero and negative amounts are not spendable.
func positiveDecimal(v string) bool {
	f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	return err == nil && f > 0 && !math.IsInf(f, 0)
}

const (
	prepaidZeroProbeCooldown       = 5 * time.Second
	prepaidWalletFreeTierSyncDelay = 30 * time.Second
)

func pruneCooldownMap(m map[string]time.Time, now time.Time, ttl time.Duration, maxEntries int) {
	if len(m) < maxEntries {
		return
	}
	for k, ts := range m {
		if now.Sub(ts) >= ttl {
			delete(m, k)
		}
	}
	if len(m) < maxEntries {
		return
	}
	target := max((maxEntries*3)/4, 1)
	type entry struct {
		key string
		ts  time.Time
	}
	entries := make([]entry, 0, len(m))
	for k, ts := range m {
		entries = append(entries, entry{key: k, ts: ts})
	}
	slices.SortFunc(entries, func(a, b entry) int {
		return a.ts.Compare(b.ts)
	})
	for i := 0; i < len(entries) && len(m) > target; i++ {
		delete(m, entries[i].key)
	}
}

type prepaidProbeCall struct {
	done chan struct{}
	ok   bool
}

// maybeSyncPrepaidWalletFreeTier periodically re-reads coordinator balance for
// wallet accounts that are still marked prepaid-only even though they have a
// prepaidMarker cached, so background-reconciled deposits unlock quota_class='default'
// automatically on subsequent inference calls without polling every request.
func (s *Server) maybeSyncPrepaidWalletFreeTier(ctx context.Context, accountID string) {
	if accountID == "" || strings.HasPrefix(accountID, "demo:") || isPrepaidAccount(accountID) || isInstantSignupAccount(accountID) {
		return
	}
	now := s.now().UTC()
	s.prepaidZeroProbeMu.Lock()
	if lastSync, ok := s.prepaidWalletSyncProbe[accountID]; ok && now.Sub(lastSync) < prepaidWalletFreeTierSyncDelay {
		s.prepaidZeroProbeMu.Unlock()
		return
	}
	if s.prepaidWalletSyncProbe == nil {
		s.prepaidWalletSyncProbe = make(map[string]time.Time)
	} else {
		pruneCooldownMap(s.prepaidWalletSyncProbe, now, prepaidWalletFreeTierSyncDelay, 4096)
	}
	s.prepaidWalletSyncProbe[accountID] = now
	s.prepaidZeroProbeMu.Unlock()

	s.probePrepaidBalance(ctx, accountID, true, false)
}

// notePrepaid lets the account's requests reach the coordinator once its free
// quota is spent; the coordinator still decides whether the balance covers
// them.
func (s *Server) notePrepaid(ctx context.Context, accountID string) {
	s.prepaidZeroProbeMu.Lock()
	delete(s.prepaidZeroProbe, accountID)
	if s.prepaidZeroProbeEpoch == nil {
		s.prepaidZeroProbeEpoch = make(map[string]uint64)
	} else if len(s.prepaidZeroProbeEpoch) >= 4096 {
		clear(s.prepaidZeroProbeEpoch)
	}
	s.prepaidZeroProbeEpoch[accountID]++
	s.prepaidZeroProbeMu.Unlock()
	if !s.allowanceActive(ctx, accountID, prepaidMarker) {
		s.noteAllowanceDay(accountID, prepaidMarker, true)
	}
}

func (s *Server) fetchInternalPrepaidBalance(ctx context.Context, accountID string) ([]byte, error) {
	if s.client == nil || accountID == "" || strings.TrimSpace(s.coordinatorBuyerURL()) == "" || strings.TrimSpace(s.cfg.Coordinator.UpstreamCoordinatorBearer()) == "" {
		return nil, errors.New("coordinator prepaid balance unavailable")
	}
	cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	target := strings.TrimRight(s.coordinatorBuyerURL(), "/") + prepaidUpstreamPrefix + "balance"
	upReq, err := newInternalUpstreamRequest(cctx, http.MethodGet, target, prepaidUpstreamPrefix, nil)
	if err != nil {
		return nil, err
	}
	upReq.Header.Set("Authorization", "Bearer "+s.cfg.Coordinator.UpstreamCoordinatorBearer())
	upReq.Header.Set(prepaidAccountHeader, accountID)
	resp, err := s.client.Do(upReq)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return nil, fmt.Errorf("coordinator prepaid balance status %d", resp.StatusCode)
	}
	payload, err := io.ReadAll(io.LimitReader(resp.Body, stakeProxyMaxResult+1))
	if err != nil {
		return nil, err
	}
	if len(payload) > stakeProxyMaxResult {
		return nil, errors.New("coordinator prepaid balance response too large")
	}
	return payload, nil
}

// recheckWalletFreeTierFromBalance re-reads coordinator balance and syncs
// Option B free-tier eligibility (returning errors so Stripe webhooks retry).
func (s *Server) recheckWalletFreeTierFromBalance(ctx context.Context, accountID, reqID string) error {
	payload, err := s.fetchInternalPrepaidBalance(ctx, accountID)
	if err != nil {
		return err
	}
	return s.syncWalletFreeTierFromBalance(ctx, accountID, reqID, payload, true)
}

// probePrepaidBalanceAndNote checks coordinator /internal/prepaid/balance when
// a prepaid account has no cached prepaid marker yet (e.g. after background
// direct deposit confirmation or gateway restart), caching negative results
// briefly so unpaid bursts stay local 429s.
func (s *Server) probePrepaidBalanceAndNote(ctx context.Context, accountID string) bool {
	return s.probePrepaidBalance(ctx, accountID, false, false)
}

func (s *Server) probePrepaidBalance(ctx context.Context, accountID string, ignoreZeroCooldown, forceFresh bool) bool {
	if s.client == nil || accountID == "" || strings.TrimSpace(s.coordinatorBuyerURL()) == "" || strings.TrimSpace(s.cfg.Coordinator.UpstreamCoordinatorBearer()) == "" {
		return false
	}
	now := s.now().UTC()
	var call *prepaidProbeCall
	var startEpoch uint64
	for {
		s.prepaidZeroProbeMu.Lock()
		if !ignoreZeroCooldown && !forceFresh {
			if lastZero, ok := s.prepaidZeroProbe[accountID]; ok && now.Sub(lastZero) < prepaidZeroProbeCooldown {
				s.prepaidZeroProbeMu.Unlock()
				return false
			}
		}
		if inflight := s.prepaidProbeInFlight[accountID]; inflight != nil {
			s.prepaidZeroProbeMu.Unlock()
			select {
			case <-inflight.done:
			case <-ctx.Done():
				return false
			}
			if !forceFresh {
				return inflight.ok
			}
			continue
		}
		if s.prepaidProbeInFlight == nil {
			s.prepaidProbeInFlight = make(map[string]*prepaidProbeCall)
		}
		call = &prepaidProbeCall{done: make(chan struct{})}
		startEpoch = s.prepaidZeroProbeEpoch[accountID]
		s.prepaidProbeInFlight[accountID] = call
		s.prepaidZeroProbeMu.Unlock()
		break
	}
	defer func() {
		s.prepaidZeroProbeMu.Lock()
		if s.prepaidProbeInFlight[accountID] == call {
			delete(s.prepaidProbeInFlight, accountID)
		}
		s.prepaidZeroProbeMu.Unlock()
		close(call.done)
	}()

	// Detach the coalesced upstream balance read from individual caller cancellation
	// so one aborted client cannot fail sibling waiters or trigger account-wide backoff.
	probeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	payload, err := s.fetchInternalPrepaidBalance(probeCtx, accountID)
	if err != nil {
		// Record a short backoff on upstream errors too so transient coordinator outages
		// do not storm /internal/prepaid/balance on every inference request.
		s.recordPrepaidZeroProbeIfEpoch(accountID, now, startEpoch)
		return false
	}
	_ = s.syncWalletFreeTierFromBalance(probeCtx, accountID, "", payload, false)
	positive := hasPositivePrepaidBalance(payload)
	if positive {
		s.noteAccountFunding(accountID, hasSpendablePrepaidBalance(payload))
		s.notePrepaid(probeCtx, accountID)
		call.ok = true
		return true
	}
	s.prepaidZeroProbeMu.Lock()
	epochUnchanged := s.prepaidZeroProbeEpoch[accountID] == startEpoch
	s.prepaidZeroProbeMu.Unlock()
	if epochUnchanged {
		s.noteAccountFunding(accountID, hasSpendablePrepaidBalance(payload))
		s.recordPrepaidZeroProbeIfEpoch(accountID, now, startEpoch)
	}
	return false
}

func (s *Server) recordPrepaidZeroProbe(accountID string, now time.Time) {
	if accountID == "" {
		return
	}
	s.prepaidZeroProbeMu.Lock()
	if s.prepaidZeroProbe == nil {
		s.prepaidZeroProbe = make(map[string]time.Time)
	} else {
		pruneCooldownMap(s.prepaidZeroProbe, now, prepaidZeroProbeCooldown, 4096)
	}
	s.prepaidZeroProbe[accountID] = now
	s.prepaidZeroProbeMu.Unlock()
}

func (s *Server) recordPrepaidZeroProbeIfEpoch(accountID string, now time.Time, expectedEpoch uint64) {
	if accountID == "" {
		return
	}
	s.prepaidZeroProbeMu.Lock()
	if s.prepaidZeroProbeEpoch[accountID] == expectedEpoch {
		if s.prepaidZeroProbe == nil {
			s.prepaidZeroProbe = make(map[string]time.Time)
		} else {
			pruneCooldownMap(s.prepaidZeroProbe, now, prepaidZeroProbeCooldown, 4096)
		}
		s.prepaidZeroProbe[accountID] = now
	}
	s.prepaidZeroProbeMu.Unlock()
}

// handlePrepaidAccount creates an account without a sign-in and returns its API
// key, so a buyer holds the key before paying anything.
func (s *Server) handlePrepaidAccount(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	var optRef struct {
		Ref          string `json:"ref"`
		FirstClickAt string `json:"first_click_at"`
	}
	if r.Body != nil {
		raw, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<10))
		if len(strings.TrimSpace(string(raw))) > 0 {
			_ = json.Unmarshal(raw, &optRef)
		}
	}
	now := s.now()
	if s.admitSignup(w, r.Context(), s.clientIP(r), now) != nil {
		return
	}
	account := storage.Account{AccountID: mustID(prepaidAccountPrefix), Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "default", CreatedAt: now}
	if err := s.store.CreateAccount(r.Context(), account); err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "account_create_failed", "Could not create account")
		return
	}
	fullKey, key, err := s.keyMgr.Generate(account.AccountID)
	if err == nil {
		err = s.store.CreateAPIKey(r.Context(), key)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "api_key_issuance_failed", "Could not issue API key")
		return
	}
	if strings.TrimSpace(optRef.Ref) != "" {
		s.attributeReferralBestEffort(r.Context(), account.AccountID, optRef.Ref, optRef.FirstClickAt, "prepaid_account")
	}
	setNoStoreHeaders(w.Header())
	writeJSON(w, http.StatusCreated, map[string]any{"api_key": fullKey, "account_id": account.AccountID})
}
