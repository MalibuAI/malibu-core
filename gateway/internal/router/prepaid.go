package router

import (
	"bytes"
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

	prepaidAccountMaxBody = 4 << 10

	// Each submitted transaction is looked up on every chain endpoint. Paying
	// from a browser wallet submits up to 15 times in 40 seconds.
	depositTxAccountRPM = 40
	depositTxIPRPM      = 120
	// The chain endpoints also have daily quotas that every buyer shares.
	depositTxAccountPerDay = 300
	depositTxIPPerDay      = 900
)

func isPrepaidAccount(accountID string) bool {
	return strings.HasPrefix(accountID, prepaidAccountPrefix+"_")
}

// admitDepositTx limits how often one account and one address can make the
// coordinator look up a transaction, per minute and per day.
func (s *Server) admitDepositTx(w http.ResponseWriter, r *http.Request, accountID string) bool {
	// A limiter drops its oldest entries when it is full. Accounts have their
	// own, so changing addresses cannot push out an account's daily count.
	s.depositTxLimitsOnce.Do(func() {
		s.depositTxAccountLimits = newRequestRateLimiter()
		s.depositTxIPLimits = newRequestRateLimiter()
	})
	ip := signupIPKey(s.clientIP(r))
	for _, l := range []struct {
		limiter *requestRateLimiter
		key     string
		limit   int
		period  time.Duration
	}{
		{s.depositTxAccountLimits, "minute|" + accountID, depositTxAccountRPM, time.Minute},
		{s.depositTxAccountLimits, "day|" + accountID, depositTxAccountPerDay, 24 * time.Hour},
		{s.depositTxIPLimits, "minute|" + ip, depositTxIPRPM, time.Minute},
		{s.depositTxIPLimits, "day|" + ip, depositTxIPPerDay, 24 * time.Hour},
	} {
		if d := l.limiter.allowWithRefillPeriod(l.key, l.limit, s.now(), l.period); !d.Admitted {
			w.Header().Set("Retry-After", strconv.Itoa(max(d.RetryAfterSeconds, 1)))
			writeError(w, http.StatusTooManyRequests, "rate_limit_error", "rate_limited", "Too many deposit checks. Try again in a few minutes")
			return false
		}
	}
	return true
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
	if route == "balance" && strings.TrimSpace(r.Header.Get("X-Demo-Token")) == "" {
		s.syncAccountIdentityAsync(validation.AccountID, false)
	}
	unreachable := func() {
		writeError(w, http.StatusBadGateway, "api_error", "balance_upstream_error", "Could not reach the balance service")
	}
	if route == "deposit-tx" && !s.admitDepositTx(w, r, validation.AccountID) {
		return
	}
	var reqBody []byte
	if forwardBody {
		raw, ok := readBoundedBody(w, r, affiliateProxyMaxBody)
		if !ok {
			return
		}
		reqBody = raw
	}
	timeout := s.policy().CoordinatorTimeout()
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
	startSeq := s.beginObs(validation.AccountID)
	acct := validation.AccountID
	defer s.endObs(acct)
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
	if (route == "deposit-intent" || route == "deposit-tx") && resp.StatusCode/100 == 2 {
		if route == "deposit-tx" && resp.StatusCode == http.StatusOK && hasCreditedDepositStatus(payload) {
			writeSeq := s.nextObsSeq()
			mu := s.fundingStateLock(acct)
			mu.Lock()
			if !s.wasDisputeRevokeSuperseded(acct, startSeq) {
				s.notePrepaidLocked(r.Context(), acct, writeSeq)
				if hasSpendablePrepaidBalance(payload) {
					s.noteConfirmedFundingSeq(acct, writeSeq)
					s.noteAccountFundingLocked(acct, true)
					if minMicros, ok := s.walletMinDepositMicros(); ok && depositTxQualifiesPaid(payload, minMicros) {
						s.notePaidDepositSeq(acct, writeSeq)
					}
				}
			}
			mu.Unlock()
			if !isPrepaidAccount(acct) && s.isPrepaidOnlyAccountBestEffort(acct) {
				_ = s.probePrepaidBalance(r.Context(), acct, true, true)
			}
		} else {
			mu := s.fundingStateLock(acct)
			mu.Lock()
			if !s.wasWalletRevokeSuperseded(acct, startSeq) {
				s.notePrepaidLocked(r.Context(), acct, startSeq)
			}
			mu.Unlock()
		}
	} else if route == "deposit-tx" && resp.StatusCode == http.StatusConflict && !isPrepaidAccount(acct) && isAlreadyCreditedConflict(payload) && s.isPrepaidOnlyAccountBestEffort(acct) {
		_ = s.probePrepaidBalance(r.Context(), acct, true, true)
	} else if route == "topup" && resp.StatusCode == http.StatusOK {
		s.applyBalanceOutcomeWithWalletSync(r.Context(), acct, requestID(r), payload, s.nextObsSeq(), startSeq, true, false, false)
	} else if resp.StatusCode == http.StatusOK {
		syncWallet := route == "balance"
		s.applyBalanceOutcomeWithWalletSync(r.Context(), acct, requestID(r), payload, startSeq, 0, syncWallet, syncWallet, false)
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

func rawDecimal(b json.RawMessage) (string, bool) {
	if b = bytes.TrimSpace(b); len(b) == 0 || bytes.Equal(b, []byte("null")) {
		return "", true
	}
	s := string(b)
	if b[0] == '"' {
		if json.Unmarshal(b, &s) != nil {
			return "", false
		}
		if s = strings.TrimSpace(s); s == "" {
			return "", true
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	return s, err == nil && !math.IsInf(f, 0) && !math.IsNaN(f)
}

func rawBool(b json.RawMessage) (bool, bool) {
	if b = bytes.TrimSpace(b); len(b) == 0 || bytes.Equal(b, []byte("null")) || bytes.Equal(b, []byte("false")) || bytes.Equal(b, []byte("0")) {
		return false, true
	}
	if bytes.Equal(b, []byte("true")) || bytes.Equal(b, []byte("1")) {
		return true, true
	}
	var s string
	if b[0] != '"' || json.Unmarshal(b, &s) != nil {
		return false, false
	}
	switch strings.TrimSpace(strings.ToLower(s)) {
	case "true", "1":
		return true, true
	case "false", "0", "":
		return false, true
	}
	return false, false
}

func parsePrepaidBalance(payload []byte) (spendable, positive, ok bool) {
	var r struct {
		Available          json.RawMessage `json:"available"`
		CreditBalance      json.RawMessage `json:"credit_balance"`
		Held               json.RawMessage `json:"held"`
		CreditHeld         json.RawMessage `json:"credit_held"`
		Status             string          `json:"status"`
		StripeFrozen       json.RawMessage `json:"stripe_dispute_frozen"`
		StripeClawbackOwed json.RawMessage `json:"stripe_clawback_owed_usd"`
		AccountFrozen      json.RawMessage `json:"account_frozen"`
	}
	if json.Unmarshal(payload, &r) != nil {
		return false, false, false
	}
	fr, okF := rawBool(r.StripeFrozen)
	af, okA := rawBool(r.AccountFrozen)
	if !okF || !okA {
		return false, false, false
	}
	vals := [5]json.RawMessage{r.StripeClawbackOwed, r.Available, r.CreditBalance, r.Held, r.CreditHeld}
	var dec [5]string
	for i, raw := range vals {
		var okDec bool
		if dec[i], okDec = rawDecimal(raw); !okDec {
			return false, false, false
		}
	}
	if fr || af || positiveDecimal(dec[0]) {
		return false, false, true
	}
	if dec[1] != "" {
		spendable = positiveDecimal(dec[1])
	} else {
		spendable = positiveDecimal(dec[2]) || r.Status == "credited"
	}
	positive = spendable || positiveDecimal(dec[3]) || positiveDecimal(dec[4])
	return spendable, positive, true
}

func hasPositivePrepaidBalance(payload []byte) bool {
	_, p, ok := parsePrepaidBalance(payload)
	return ok && p
}

func hasSpendablePrepaidBalance(payload []byte) bool {
	s, _, ok := parsePrepaidBalance(payload)
	return ok && s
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

func (s *Server) beginObs(accountID string) uint64 {
	s.prepaidZeroProbeMu.Lock()
	defer s.prepaidZeroProbeMu.Unlock()
	s.prepaidNoteSeq++
	if accountID != "" {
		if s.prepaidObs == nil {
			s.prepaidObs = make(map[string]*prepaidObservation)
		}
		obs := s.prepaidObs[accountID]
		if obs == nil {
			obs = &prepaidObservation{}
			s.prepaidObs[accountID] = obs
		}
		obs.count++
	}
	return s.prepaidNoteSeq
}

func (s *Server) endObs(accountID string) {
	if accountID == "" {
		return
	}
	s.prepaidZeroProbeMu.Lock()
	if obs := s.prepaidObs[accountID]; obs != nil {
		if obs.count--; obs.count <= 0 {
			delete(s.prepaidObs, accountID)
		}
	}
	s.prepaidZeroProbeMu.Unlock()
}

func (s *Server) isPrepaidProbeSupersededLocked(accountID string, startSeq uint64) bool {
	obs := s.prepaidObs[accountID]
	return obs != nil && obs.lastNotedSeq > startSeq
}

func (s *Server) nextObsSeqLocked() uint64 {
	s.prepaidNoteSeq++
	return s.prepaidNoteSeq
}

func (s *Server) nextObsSeq() uint64 {
	s.prepaidZeroProbeMu.Lock()
	seq := s.nextObsSeqLocked()
	s.prepaidZeroProbeMu.Unlock()
	return seq
}

func (s *Server) obsSuperseded(accountID string, startSeq uint64, fn func(*prepaidObservation) bool) bool {
	if startSeq == 0 {
		return false
	}
	s.prepaidZeroProbeMu.Lock()
	defer s.prepaidZeroProbeMu.Unlock()
	obs := s.prepaidObs[accountID]
	return obs != nil && fn(obs)
}

func (s *Server) wasWalletRevokeSuperseded(accountID string, startSeq uint64) bool {
	return s.obsSuperseded(accountID, startSeq, func(o *prepaidObservation) bool { return o.lastRevokedSeq > startSeq })
}

func (s *Server) wasDisputeRevokeSuperseded(accountID string, startSeq uint64) bool {
	return s.obsSuperseded(accountID, startSeq, func(o *prepaidObservation) bool { return o.lastDisputeRevokedSeq > startSeq })
}

func (s *Server) noteWalletRevoke(accountID string, obsSeq uint64, dispute bool) uint64 {
	s.prepaidZeroProbeMu.Lock()
	seq := obsSeq
	if seq == 0 {
		seq = s.nextObsSeqLocked()
	}
	if obs := s.prepaidObs[accountID]; obs != nil {
		obs.lastRevokedSeq = max(obs.lastRevokedSeq, seq)
		if dispute {
			obs.lastDisputeRevokedSeq = max(obs.lastDisputeRevokedSeq, seq)
		}
	}
	s.prepaidZeroProbeMu.Unlock()
	return seq
}

func (s *Server) noteConfirmedFundingSeq(accountID string, obsSeq uint64) {
	if accountID == "" {
		return
	}
	s.prepaidZeroProbeMu.Lock()
	if obsSeq == 0 {
		obsSeq = s.nextObsSeqLocked()
	}
	if obs := s.prepaidObs[accountID]; obs != nil {
		obs.lastConfirmedSeq = max(obs.lastConfirmedSeq, obsSeq)
	}
	s.prepaidZeroProbeMu.Unlock()
}

func (s *Server) wasConfirmedFundingSuperseded(accountID string, startSeq uint64) bool {
	return s.obsSuperseded(accountID, startSeq, func(o *prepaidObservation) bool {
		return o.lastConfirmedSeq > startSeq && o.lastConfirmedSeq > o.lastRevokedSeq
	})
}

func (s *Server) notePaidDepositSeq(accountID string, obsSeq uint64) {
	if accountID == "" || obsSeq == 0 {
		return
	}
	s.prepaidZeroProbeMu.Lock()
	if obs := s.prepaidObs[accountID]; obs != nil {
		obs.lastPaidDepositSeq = max(obs.lastPaidDepositSeq, obsSeq)
	}
	s.prepaidZeroProbeMu.Unlock()
}

func (s *Server) wasPaidDepositSuperseded(accountID string, startSeq uint64) bool {
	return s.obsSuperseded(accountID, startSeq, func(o *prepaidObservation) bool {
		return o.lastPaidDepositSeq > startSeq && o.lastPaidDepositSeq > o.lastRevokedSeq
	})
}

func (s *Server) prepaidZeroCooldownActive(accountID string, now time.Time) (bool, uint64) {
	s.prepaidZeroProbeMu.Lock()
	defer s.prepaidZeroProbeMu.Unlock()
	ts, ok := s.prepaidZeroProbe[accountID]
	return ok && now.Sub(ts) < prepaidZeroProbeCooldown, s.prepaidNoteSeq
}

func (s *Server) notePrepaid(ctx context.Context, accountID string) {
	if s == nil || accountID == "" {
		return
	}
	mu := s.fundingStateLock(accountID)
	mu.Lock()
	defer mu.Unlock()
	s.notePrepaidLocked(ctx, accountID, 0)
}

func (s *Server) notePrepaidLocked(ctx context.Context, accountID string, obsSeq uint64) {
	s.prepaidZeroProbeMu.Lock()
	delete(s.prepaidZeroProbe, accountID)
	delete(s.prepaidErrProbe, accountID)
	if obsSeq == 0 {
		obsSeq = s.nextObsSeqLocked()
	}
	if obs := s.prepaidObs[accountID]; obs != nil && obs.lastNotedSeq < obsSeq {
		obs.lastNotedSeq = obsSeq
	}
	s.prepaidZeroProbeMu.Unlock()
	bctx, cancel := withFundingStoreTimeout(ctx)
	defer cancel()
	if !s.allowanceActive(bctx, accountID, prepaidMarker) {
		s.noteAllowanceDayCtx(bctx, accountID, prepaidMarker, true)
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

func (s *Server) recheckWalletFreeTierFromBalance(ctx context.Context, accountID, reqID string) error {
	if accountID == "" || strings.HasPrefix(accountID, "demo:") || s.isWholesaleAccount(accountID) {
		return nil
	}
	startSeq := s.beginObs(accountID)
	defer s.endObs(accountID)
	payload, err := s.fetchInternalPrepaidBalance(ctx, accountID)
	if err != nil {
		return err
	}
	mu := s.fundingStateLock(accountID)
	mu.Lock()
	defer mu.Unlock()
	var revSeq uint64
	if !isPrepaidAccount(accountID) && !isInstantSignupAccount(accountID) {
		if err := s.syncWalletFreeLocked(ctx, accountID, reqID, payload, true, startSeq, &revSeq); err != nil {
			return err
		}
	} else if balanceBlockReason(payload) != "" {
		revSeq = s.clearDisputeFundingLocked(ctx, accountID)
	}
	if sp, _, ok := parsePrepaidBalance(payload); ok && !sp && revSeq == 0 && !s.wasConfirmedFundingSuperseded(accountID, startSeq) {
		revSeq = s.noteWalletRevoke(accountID, startSeq, false)
	}
	s.applyPrepaidOutcomeLocked(ctx, accountID, payload, startSeq, max(startSeq, revSeq), true, true)
	return nil
}

func (s *Server) applyBalanceOutcomeWithWalletSync(ctx context.Context, accountID, reqID string, payload []byte, startSeq, disputeFloor uint64, syncWallet, clearOnZero, clearPrepaid bool) bool {
	if s == nil || accountID == "" {
		return false
	}
	mu := s.fundingStateLock(accountID)
	mu.Lock()
	defer mu.Unlock()
	if disputeFloor > 0 && s.wasDisputeRevokeSuperseded(accountID, disputeFloor) {
		return false
	}
	if syncWallet && !strings.HasPrefix(accountID, "demo:") && !isPrepaidAccount(accountID) && !isInstantSignupAccount(accountID) && !s.isWholesaleAccount(accountID) {
		_ = s.syncWalletFreeLocked(ctx, accountID, reqID, payload, false, startSeq, nil)
	} else if syncWallet && (isPrepaidAccount(accountID) || isInstantSignupAccount(accountID)) && balanceBlockReason(payload) != "" {
		s.clearDisputeFundingLocked(ctx, accountID)
	}
	return s.applyPrepaidOutcomeLocked(ctx, accountID, payload, startSeq, startSeq, clearOnZero, clearPrepaid)
}

func (s *Server) applyPrepaidOutcomeLocked(ctx context.Context, accountID string, payload []byte, startSeq, revFloor uint64, clearOnZero, clearPrepaid bool) bool {
	spendable, positive, ok := parsePrepaidBalance(payload)
	if !ok {
		return false
	}
	if spendable {
		if s.wasWalletRevokeSuperseded(accountID, revFloor) {
			return false
		}
		s.noteConfirmedFundingSeq(accountID, startSeq)
		s.notePrepaidLocked(ctx, accountID, startSeq)
		s.noteAccountFundingLocked(accountID, true)
		return true
	}
	if positive {
		if s.wasWalletRevokeSuperseded(accountID, revFloor) {
			return false
		}
		s.prepaidZeroProbeMu.Lock()
		sup := s.isPrepaidProbeSupersededLocked(accountID, startSeq)
		s.prepaidZeroProbeMu.Unlock()
		if !sup {
			s.notePrepaidLocked(ctx, accountID, startSeq)
		}
		if !s.wasConfirmedFundingSuperseded(accountID, startSeq) {
			s.noteAccountFundingLocked(accountID, false)
		}
		return true
	}
	if !clearOnZero {
		return false
	}
	if s.wasConfirmedFundingSuperseded(accountID, startSeq) {
		return true
	}
	s.noteAccountFundingLocked(accountID, false)
	if !s.recordPrepaidZeroProbeIfUnchanged(accountID, s.now().UTC(), startSeq) {
		return false
	}
	if clearPrepaid && (isInstantSignupAccount(accountID) || !s.isPrepaidOnlyAccountBestEffort(accountID)) {
		s.notePrepaidMarker(ctx, accountID, false)
	}
	return false
}

// probePrepaidBalanceAndNote checks coordinator /internal/prepaid/balance when
// a prepaid account has no cached prepaid marker yet (e.g. after background
// direct deposit confirmation or gateway restart), caching negative results
// briefly so unpaid bursts stay local 429s.
func (s *Server) probePrepaidBalanceAndNote(ctx context.Context, accountID string) bool {
	return s.probePrepaidBalance(ctx, accountID, false, false)
}

func (s *Server) probePrepaidBalance(ctx context.Context, accountID string, ignoreZeroCooldown, forceFresh bool) bool {
	funded, _, _ := s.probePrepaidBalanceStatusOpts(ctx, accountID, ignoreZeroCooldown, forceFresh)
	return funded
}

// probePrepaidBalanceStatus returns (funded, confirmedZero, semSaturated).
func (s *Server) probePrepaidBalanceStatus(ctx context.Context, accountID string) (funded, confirmedZero, semSaturated bool) {
	return s.probePrepaidBalanceStatusOpts(ctx, accountID, false, false)
}

func (s *Server) canProbePrepaid(accountID string) bool {
	return s != nil && s.client != nil && accountID != "" && strings.TrimSpace(s.coordinatorBuyerURL()) != "" && strings.TrimSpace(s.cfg.Coordinator.UpstreamCoordinatorBearer()) != ""
}

func (s *Server) probePrepaidBalanceStatusOpts(ctx context.Context, accountID string, ignoreZeroCooldown, forceFresh bool) (funded, confirmedZero, semSaturated bool) {
	if !s.canProbePrepaid(accountID) || ctx.Err() != nil {
		return false, false, false
	}
	var fl *syncProbeFlight
	leaderCancelRetries := 0
	for {
		if ctx.Err() != nil {
			return false, false, false
		}
		now := s.now().UTC()
		s.prepaidZeroProbeMu.Lock()
		if !ignoreZeroCooldown && !forceFresh {
			if lastZero, ok := s.prepaidZeroProbe[accountID]; ok && now.Sub(lastZero) < prepaidZeroProbeCooldown {
				s.prepaidZeroProbeMu.Unlock()
				return false, true, false
			}
			if lastErr, ok := s.prepaidErrProbe[accountID]; ok && now.Sub(lastErr) < prepaidZeroProbeCooldown {
				s.prepaidZeroProbeMu.Unlock()
				return false, false, false
			}
		}
		if existing, ok := s.syncProbeFlights[accountID]; ok {
			existing.joinedWaiters++
			s.prepaidZeroProbeMu.Unlock()
			select {
			case <-existing.done:
			case <-ctx.Done():
				return false, false, false
			}
			if existing.leaderCanceled && ctx.Err() == nil {
				if leaderCancelRetries < 2 {
					leaderCancelRetries++
					continue
				}
				return false, false, true
			}
			if !forceFresh {
				return existing.funded, existing.confirmedZero, existing.semSaturated
			}
			continue
		}
		if s.syncProbeFlights == nil {
			s.syncProbeFlights = make(map[string]*syncProbeFlight)
		}
		fl = &syncProbeFlight{done: make(chan struct{})}
		s.syncProbeFlights[accountID] = fl
		s.prepaidZeroProbeMu.Unlock()
		break
	}
	defer func() {
		s.prepaidZeroProbeMu.Lock()
		if s.syncProbeFlights[accountID] == fl {
			delete(s.syncProbeFlights, accountID)
		}
		s.prepaidZeroProbeMu.Unlock()
		close(fl.done)
	}()

	if isInstantSignupAccount(accountID) && s.instantFundingProbeSem != nil {
		waitTimer := time.NewTimer(150 * time.Millisecond)
		select {
		case s.instantFundingProbeSem <- struct{}{}:
			waitTimer.Stop()
			defer func() { <-s.instantFundingProbeSem }()
		case <-ctx.Done():
			waitTimer.Stop()
			// Outer defer removes fl under prepaidZeroProbeMu before close(fl.done);
			// canceled leaders never call recordPrepaidZeroProbe*.
			s.prepaidZeroProbeMu.Lock()
			fl.leaderCanceled = true
			s.prepaidZeroProbeMu.Unlock()
			return false, false, false
		case <-waitTimer.C:
			s.prepaidZeroProbeMu.Lock()
			fl.semSaturated = true
			s.prepaidZeroProbeMu.Unlock()
			return false, false, true
		}
	}
	if s.syncFundingProbeSem != nil {
		waitTimer := time.NewTimer(150 * time.Millisecond)
		select {
		case s.syncFundingProbeSem <- struct{}{}:
			waitTimer.Stop()
			defer func() { <-s.syncFundingProbeSem }()
		case <-ctx.Done():
			waitTimer.Stop()
			// Outer defer removes fl under prepaidZeroProbeMu before close(fl.done);
			// canceled leaders never call recordPrepaidZeroProbe*.
			s.prepaidZeroProbeMu.Lock()
			fl.leaderCanceled = true
			s.prepaidZeroProbeMu.Unlock()
			return false, false, false
		case <-waitTimer.C:
			s.prepaidZeroProbeMu.Lock()
			fl.semSaturated = true
			s.prepaidZeroProbeMu.Unlock()
			return false, false, true
		}
	}
	probeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	funded, confirmedZero = s.probePrepaidHTTP(probeCtx, accountID, ignoreZeroCooldown || forceFresh)
	fl.funded, fl.confirmedZero = funded, confirmedZero
	return funded, confirmedZero, false
}

func (s *Server) probePrepaidHTTP(ctx context.Context, accountID string, ignoreZeroCooldown bool) (funded, confirmedZero bool) {
	if !s.canProbePrepaid(accountID) {
		return false, false
	}
	if !ignoreZeroCooldown {
		if active, _ := s.prepaidZeroCooldownActive(accountID, s.now().UTC()); active {
			return false, true
		}
	}
	startSeq := s.beginObs(accountID)
	defer s.endObs(accountID)
	payload, err := s.fetchInternalPrepaidBalance(ctx, accountID)
	if err != nil {
		// Short error backoff avoids /internal/prepaid/balance storms on outage; confirmedZero stays false.
		s.recordPrepaidErrProbeIfUnchanged(accountID, s.now().UTC(), startSeq)
		return false, false
	}
	if s.applyBalanceOutcomeWithWalletSync(ctx, accountID, "", payload, startSeq, 0, true, true, true) {
		return true, false
	}
	cz, _ := s.prepaidZeroCooldownActive(accountID, s.now().UTC())
	return false, cz
}

func recordCooldownLocked(m *map[string]time.Time, accountID string, now time.Time) {
	if *m == nil {
		*m = make(map[string]time.Time)
	} else {
		pruneCooldownMap(*m, now, prepaidZeroProbeCooldown, 4096)
	}
	(*m)[accountID] = now
}

func (s *Server) recordPrepaidZeroProbe(accountID string, now time.Time) {
	if accountID != "" {
		s.prepaidZeroProbeMu.Lock()
		recordCooldownLocked(&s.prepaidZeroProbe, accountID, now)
		s.prepaidZeroProbeMu.Unlock()
	}
}

func (s *Server) recordPrepaidZeroProbeIfUnchanged(accountID string, now time.Time, startSeq uint64) bool {
	if accountID == "" {
		return false
	}
	s.prepaidZeroProbeMu.Lock()
	defer s.prepaidZeroProbeMu.Unlock()
	if s.isPrepaidProbeSupersededLocked(accountID, startSeq) {
		return false
	}
	recordCooldownLocked(&s.prepaidZeroProbe, accountID, now)
	return true
}

func (s *Server) recordPrepaidErrProbeIfUnchanged(accountID string, now time.Time, startSeq uint64) {
	if accountID == "" {
		return
	}
	s.prepaidZeroProbeMu.Lock()
	if !s.isPrepaidProbeSupersededLocked(accountID, startSeq) {
		recordCooldownLocked(&s.prepaidErrProbe, accountID, now)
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
		// A body that did not arrive whole must not create an account: the
		// client would send the request again and get a second one.
		raw, ok := readBoundedBody(w, r, prepaidAccountMaxBody)
		if !ok {
			return
		}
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
