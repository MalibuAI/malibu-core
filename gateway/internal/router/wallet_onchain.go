package router

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

const (
	ethMainnetUSDCContract  = "0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48"
	baseMainnetUSDCContract = "0x833589fCD6eDb6E08f4c7C32D4f71b54bdA02913"
	solanaMainnetUSDCMint   = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"

	onChainMaxResponseBytes = 64 << 10
	defaultOnChainTimeoutMS = 2500
)

// Dedicated HTTP client & transport for public blockchain RPC reads so
// coordinator mTLS client credentials on s.client are never exposed externally,
// env proxy vars are ignored, and redirects fail closed.
var walletOnChainHTTPClient = &http.Client{
	Timeout: 10 * time.Second,
	Transport: &http.Transport{
		Proxy:               nil,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     30 * time.Second,
	},
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

type walletFreeTierUpgrader interface {
	CanGrantWalletFreeTierWithCaps(ctx context.Context, accountID string, windowStart time.Time, caps []storage.IssuanceCap) (bool, error)
	UpgradeWalletPrepaidToDefault(ctx context.Context, accountID string, audit storage.AuditEvent) (bool, error)
	UpgradeWalletPrepaidToDefaultWithCaps(ctx context.Context, accountID string, windowStart, now time.Time, caps []storage.IssuanceCap, audit storage.AuditEvent) (bool, error)
	DowngradeWalletDefaultToPrepaid(ctx context.Context, accountID string, onlyIfDepositUnlocked bool, audit storage.AuditEvent) (bool, error)
}

// parseUSDCMicros parses a non-negative decimal USD/USDC string with up to 6
// fractional digits into exact integer micro-USD units.
func parseUSDCMicros(raw string) (int64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	dot := strings.IndexByte(s, '.')
	wholePart, fracPart := s, ""
	if dot >= 0 {
		wholePart = s[:dot]
		fracPart = s[dot+1:]
		if strings.IndexByte(fracPart, '.') >= 0 || len(fracPart) > 6 || (wholePart == "" && fracPart == "") {
			return 0, false
		}
	}
	if wholePart != "" {
		for i := 0; i < len(wholePart); i++ {
			if wholePart[i] < '0' || wholePart[i] > '9' {
				return 0, false
			}
		}
	}
	for i := 0; i < len(fracPart); i++ {
		if fracPart[i] < '0' || fracPart[i] > '9' {
			return 0, false
		}
	}
	var whole int64
	if wholePart != "" {
		w, err := strconv.ParseInt(wholePart, 10, 64)
		if err != nil || w < 0 || w > math.MaxInt64/1_000_000 {
			return 0, false
		}
		whole = w
	}
	var frac int64
	if fracPart != "" {
		padded := fracPart + strings.Repeat("0", 6-len(fracPart))
		f, err := strconv.ParseInt(padded, 10, 64)
		if err != nil || f < 0 {
			return 0, false
		}
		frac = f
	}
	total := whole*1_000_000 + frac
	if total < 0 {
		return 0, false
	}
	return total, true
}

func isZeroUSDCAmount(raw string) bool {
	if strings.TrimSpace(raw) == "" {
		return true
	}
	v, ok := parseUSDCMicros(raw)
	return ok && v == 0
}

// Free-tier revocation reasons read from a balance body. The store treats any
// reason starting with "stripe_dispute" as a permanent bar; an account freeze
// can be released, so its reason must not start that way.
const (
	revokeReasonStripeDispute = "stripe_dispute_or_clawback"
	revokeReasonAccountFrozen = "account_frozen"
)

// balanceBlockReason is why the coordinator blocks the account, or "".
func balanceBlockReason(payload []byte) string {
	var b struct {
		StripeDisputeFrozen bool   `json:"stripe_dispute_frozen"`
		StripeClawbackOwed  string `json:"stripe_clawback_owed_usd"`
		AccountFrozen       bool   `json:"account_frozen"`
	}
	switch {
	case json.Unmarshal(payload, &b) != nil:
		return ""
	case b.StripeDisputeFrozen || !isZeroUSDCAmount(b.StripeClawbackOwed):
		return revokeReasonStripeDispute
	case b.AccountFrozen:
		return revokeReasonAccountFrozen
	}
	return ""
}

func qualifiesForDepositFreeTierUnlock(payload []byte, minPaidMicros int64) bool {
	if minPaidMicros <= 0 || balanceBlockReason(payload) != "" {
		return false
	}
	var b struct {
		Paid string `json:"paid"`
	}
	if json.Unmarshal(payload, &b) != nil {
		return false
	}
	paidMicros, ok := parseUSDCMicros(b.Paid)
	return ok && paidMicros >= minPaidMicros
}

func depositTxQualifiesPaid(payload []byte, minPaidMicros int64) bool {
	if minPaidMicros <= 0 || balanceBlockReason(payload) != "" {
		return false
	}
	var b struct {
		CreditedUSDC  string `json:"credited_usdc"`
		USDCAvailable string `json:"usdc_available"`
	}
	if json.Unmarshal(payload, &b) != nil {
		return false
	}
	for _, raw := range []string{b.CreditedUSDC, b.USDCAvailable} {
		if m, ok := parseUSDCMicros(raw); ok && m >= minPaidMicros {
			return true
		}
	}
	return false
}

func hasParseablePaidAmount(payload []byte) bool {
	var b struct {
		Paid string `json:"paid"`
	}
	if json.Unmarshal(payload, &b) != nil {
		return false
	}
	_, ok := parseUSDCMicros(b.Paid)
	return ok
}

func (s *Server) clearDisputeFundingLocked(ctx context.Context, accountID string) uint64 {
	seq := s.noteWalletRevoke(accountID, 0, true)
	s.noteAccountFundingLocked(accountID, false)
	s.notePrepaidMarker(ctx, accountID, false)
	return seq
}

func (s *Server) revokeWalletFreeTier(ctx context.Context, accountID, reqID, reason string, onlyIfDepositUnlocked bool) error {
	if accountID == "" || strings.HasPrefix(accountID, "demo:") || s.isWholesaleAccount(accountID) {
		return nil
	}
	mu := s.fundingStateLock(accountID)
	mu.Lock()
	defer mu.Unlock()
	if isPrepaidAccount(accountID) || isInstantSignupAccount(accountID) {
		if !onlyIfDepositUnlocked {
			s.clearDisputeFundingLocked(ctx, accountID)
		}
		return nil
	}
	return s.revokeWalletFreeTierLocked(ctx, accountID, reqID, reason, onlyIfDepositUnlocked, 0, nil)
}

func (s *Server) revokeWalletFreeTierLocked(ctx context.Context, accountID, reqID, reason string, onlyIfDepositUnlocked bool, startSeq uint64, revSeq *uint64) error {
	ctx, cancel := withFundingStoreTimeout(ctx)
	defer cancel()
	upgrader, ok := s.store.(walletFreeTierUpgrader)
	if !ok {
		return nil
	}
	now := s.now()
	audit := storage.AuditEvent{
		EventID:   mustID("audit"),
		RequestID: reqID,
		AccountID: accountID,
		Actor:     accountID,
		Type:      "wallet_free_tier_revoked",
		Payload:   fmt.Sprintf(`{"reason":%q}`, reason),
		CreatedAt: now,
	}
	downgraded, err := upgrader.DowngradeWalletDefaultToPrepaid(ctx, accountID, onlyIfDepositUnlocked, audit)
	if err != nil {
		return err
	}
	if !onlyIfDepositUnlocked {
		s.clearDisputeFundingLocked(ctx, accountID)
	} else {
		seq := s.noteWalletRevoke(accountID, startSeq, false)
		if revSeq != nil {
			*revSeq = seq
		}
	}
	if !downgraded {
		return nil
	}
	s.cachePrepaidOnlyQuota(accountID, true, now)
	return nil
}

// syncWalletFreeTierFromBalance promotes or revokes wallet-only free-tier status
// from coordinator balance responses. Routine reads never scan audit_events or
// take write locks unless active dispute/clawback revocation applies; refund
// webhook rechecks pass revokeBelowThreshold=true to revoke deposit-only unlocks.
func (s *Server) syncWalletFreeTierFromBalance(ctx context.Context, accountID, reqID string, payload []byte, revokeBelowThreshold bool) error {
	startSeq := s.beginObs(accountID)
	defer s.endObs(accountID)
	return s.syncWalletFree(ctx, accountID, reqID, payload, revokeBelowThreshold, startSeq)
}

func (s *Server) syncWalletFree(ctx context.Context, accountID, reqID string, payload []byte, revokeBelowThreshold bool, startSeq uint64) error {
	if accountID == "" || strings.HasPrefix(accountID, "demo:") || isPrepaidAccount(accountID) || isInstantSignupAccount(accountID) || s.isWholesaleAccount(accountID) {
		return nil
	}
	mu := s.fundingStateLock(accountID)
	mu.Lock()
	defer mu.Unlock()
	return s.syncWalletFreeLocked(ctx, accountID, reqID, payload, revokeBelowThreshold, startSeq, nil)
}

func (s *Server) walletMinDepositMicros() (int64, bool) {
	if s == nil {
		return 0, false
	}
	minDepositUSD := s.cfg.Quotas.WalletFreeTier.MinDepositUSD
	maxDepositUSD := float64(math.MaxInt64 / 1_000_000)
	if math.IsNaN(minDepositUSD) || math.IsInf(minDepositUSD, 0) || minDepositUSD <= 0 || minDepositUSD > maxDepositUSD {
		return 0, false
	}
	minPaidMicros := int64(math.Round(minDepositUSD * 1_000_000))
	if minPaidMicros <= 0 {
		return 0, false
	}
	return minPaidMicros, true
}

func (s *Server) syncWalletFreeLocked(ctx context.Context, accountID, reqID string, payload []byte, revokeBelowThreshold bool, startSeq uint64, revSeq *uint64) error {
	ctx, cancel := withFundingStoreTimeout(ctx)
	defer cancel()
	if reason := balanceBlockReason(payload); reason != "" {
		if reason == revokeReasonAccountFrozen {
			// Already on prepaid: nothing to revoke, and no audit row per read.
			if po, err := s.isPrepaidOnlyQuota(ctx, accountID, ""); err != nil {
				return err
			} else if po {
				s.clearDisputeFundingLocked(ctx, accountID)
				return nil
			}
		}
		return s.revokeWalletFreeTierLocked(ctx, accountID, reqID, reason, false, 0, nil)
	}
	minPaidMicros, ok := s.walletMinDepositMicros()
	if !ok {
		return nil
	}
	if !qualifiesForDepositFreeTierUnlock(payload, minPaidMicros) {
		if revokeBelowThreshold && hasParseablePaidAmount(payload) {
			if s.wasPaidDepositSuperseded(accountID, startSeq) {
				return nil
			}
			if po, err := s.isPrepaidOnlyQuota(ctx, accountID, ""); err != nil || !po {
				return s.revokeWalletFreeTierLocked(ctx, accountID, reqID, "deposit_below_threshold", true, startSeq, revSeq)
			} else {
				// fence stale pre-refund reads
				seq := s.noteWalletRevoke(accountID, startSeq, false)
				if revSeq != nil {
					*revSeq = seq
				}
			}
		}
		return nil
	}
	if s.wasWalletRevokeSuperseded(accountID, startSeq) {
		return nil
	}
	s.notePaidDepositSeq(accountID, startSeq)
	if !s.isPrepaidOnlyAccountBestEffort(accountID) {
		return nil
	}
	upgrader, ok := s.store.(walletFreeTierUpgrader)
	if !ok {
		return nil
	}
	now := s.now()
	audit := storage.AuditEvent{
		EventID:   mustID("audit"),
		RequestID: reqID,
		AccountID: accountID,
		Actor:     accountID,
		Type:      "wallet_free_tier_unlocked",
		Payload:   `{"reason":"paid_deposit"}`,
		CreatedAt: now,
	}
	upgraded, err := upgrader.UpgradeWalletPrepaidToDefault(ctx, accountID, audit)
	if err != nil || !upgraded {
		return err
	}
	s.cachePrepaidOnlyQuota(accountID, false, now)
	return nil
}

func (s *Server) parsedMinEthBalanceWei() (*big.Int, bool) {
	raw := strings.TrimSpace(s.cfg.Quotas.WalletFreeTier.MinEthBalanceWei)
	if raw == "" {
		return nil, false
	}
	v, ok := new(big.Int).SetString(raw, 10)
	if !ok || v.Sign() <= 0 {
		return nil, false
	}
	return v, true
}

func (s *Server) walletOnChainConfigured(chain string) bool {
	wft := s.cfg.Quotas.WalletFreeTier
	_, hasMinWei := s.parsedMinEthBalanceWei()
	switch strings.ToLower(strings.TrimSpace(chain)) {
	case "evm":
		ethConfigured := strings.TrimSpace(wft.EthMainnetRPCURL) != "" && (wft.MinEthMainnetNonce > 0 || hasMinWei || wft.MinUSDCBalanceMicros > 0)
		baseConfigured := strings.TrimSpace(wft.BaseRPCURL) != "" && (hasMinWei || wft.MinUSDCBalanceMicros > 0)
		return ethConfigured || baseConfigured
	case "solana":
		return strings.TrimSpace(wft.SolanaRPCURL) != "" && (wft.MinSolLamports > 0 || wft.MinUSDCBalanceMicros > 0)
	default:
		return false
	}
}

// maybeUnlockWalletFreeTierOnChain checks read-only mainnet/L2 signals at
// wallet sign-in (Option A) and promotes eligible wallet-only accounts to
// quota_class='default', bounded by dedicated per-IP/subnet/global caps.
func (s *Server) maybeUnlockWalletFreeTierOnChain(ctx context.Context, r *http.Request, accountID, chain, address, clientIP string, now time.Time) bool {
	if accountID == "" || strings.HasPrefix(accountID, "demo:") || isPrepaidAccount(accountID) || isInstantSignupAccount(accountID) || s.isWholesaleAccount(accountID) || !s.walletOnChainConfigured(chain) {
		return false
	}
	wft := s.cfg.Quotas.WalletFreeTier
	if wft.OnChainGrantsPerIPPerDay <= 0 || wft.OnChainGrantsPerSubnetPerDay <= 0 || wft.OnChainGrantsGlobalPerDay <= 0 {
		return false
	}
	upgrader, ok := s.store.(walletFreeTierUpgrader)
	if !ok {
		return false
	}
	if now.IsZero() {
		now = s.now()
	}
	windowStart := now.Add(-24 * time.Hour)
	ipKey := auth.NormalizeIPBucket(clientIP)
	if ipKey == "" {
		ipKey = "unknown"
	}
	subnetKey := signupSubnetKey(clientIP)
	if subnetKey == "" {
		subnetKey = "unknown"
	}
	caps := []storage.IssuanceCap{
		{Surface: storage.SignupSurfaceWalletFreeGrantGlobal, Key: "all", Limit: wft.OnChainGrantsGlobalPerDay},
		{Surface: storage.SignupSurfaceWalletFreeGrant, Key: ipKey, Limit: wft.OnChainGrantsPerIPPerDay},
		{Surface: storage.SignupSurfaceWalletFreeGrantSubnet, Key: subnetKey, Limit: wft.OnChainGrantsPerSubnetPerDay},
	}
	canGrant, err := upgrader.CanGrantWalletFreeTierWithCaps(ctx, accountID, windowStart, caps)
	if err != nil || !canGrant {
		return false
	}
	if s.publicStatsLimits != nil {
		if !s.publicStatsLimits.allowWithLimit(ipKey+"|wallet_onchain_probe", now, 6).Admitted ||
			!s.publicStatsLimits.allowWithLimit(accountID+"|wallet_onchain_probe", now, 4).Admitted {
			return false
		}
	}
	qualified, reason := s.verifyWalletOnChainFreeTier(ctx, chain, address)
	if !qualified {
		return false
	}
	reqID := ""
	if r != nil {
		reqID = requestID(r)
	}
	audit := storage.AuditEvent{
		EventID:   mustID("audit"),
		RequestID: reqID,
		AccountID: accountID,
		Actor:     accountID,
		Type:      "wallet_free_tier_unlocked",
		Payload:   fmt.Sprintf(`{"reason":%q,"chain":%q}`, reason, chain),
		CreatedAt: now,
	}
	// Chain signals say nothing about a freeze, and an account on the free tier
	// makes no balance reads, so ask the coordinator first and refuse when it
	// cannot answer. The lock is held from the read through the upgrade, so a
	// concurrent revocation runs entirely before or after both.
	mu := s.fundingStateLock(accountID)
	mu.Lock()
	defer mu.Unlock()
	balance, err := s.fetchInternalPrepaidBalance(ctx, accountID)
	if err != nil || !json.Valid(balance) || balanceBlockReason(balance) != "" {
		return false
	}
	upgraded, err := upgrader.UpgradeWalletPrepaidToDefaultWithCaps(ctx, accountID, windowStart, now, caps, audit)
	if err != nil || !upgraded {
		return false
	}
	s.cachePrepaidOnlyQuota(accountID, false, now)
	return true
}

func (s *Server) verifyWalletOnChainFreeTier(ctx context.Context, chain, address string) (bool, string) {
	timeoutMS := s.cfg.Quotas.WalletFreeTier.OnChainTimeoutMS
	if timeoutMS <= 0 {
		timeoutMS = defaultOnChainTimeoutMS
	}
	checkCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMS)*time.Millisecond)
	defer cancel()

	type probe struct {
		reason string
		fn     func(context.Context) bool
	}
	var probes []probe
	wft := s.cfg.Quotas.WalletFreeTier
	minWei, hasMinWei := s.parsedMinEthBalanceWei()

	switch strings.ToLower(strings.TrimSpace(chain)) {
	case "evm":
		callData, ok := erc20BalanceOfCallData(address)
		if !ok {
			return false, ""
		}
		if rpcURL := strings.TrimSpace(wft.EthMainnetRPCURL); rpcURL != "" {
			if wft.MinEthMainnetNonce > 0 {
				minNonce := wft.MinEthMainnetNonce
				probes = append(probes, probe{
					reason: "eth_mainnet_nonce",
					fn: func(pctx context.Context) bool {
						return evmHexCountAtLeast(pctx, rpcURL, "eth_getTransactionCount", []any{address, "latest"}, new(big.Int).SetUint64(minNonce))
					},
				})
			}
			if hasMinWei {
				probes = append(probes, probe{
					reason: "eth_mainnet_balance",
					fn: func(pctx context.Context) bool {
						return evmHexCountAtLeast(pctx, rpcURL, "eth_getBalance", []any{address, "latest"}, minWei)
					},
				})
			}
			if wft.MinUSDCBalanceMicros > 0 {
				minUSDC := new(big.Int).SetUint64(wft.MinUSDCBalanceMicros)
				probes = append(probes, probe{
					reason: "eth_mainnet_usdc",
					fn: func(pctx context.Context) bool {
						return evmHexCountAtLeast(pctx, rpcURL, "eth_call", []any{map[string]string{"to": ethMainnetUSDCContract, "data": callData}, "latest"}, minUSDC)
					},
				})
			}
		}
		if rpcURL := strings.TrimSpace(wft.BaseRPCURL); rpcURL != "" {
			var (
				histOnce sync.Once
				histTag  string
				histOK   bool
			)
			getBaseHistTag := func(pctx context.Context) (string, bool) {
				histOnce.Do(func() {
					histTag, histOK = baseHistoricalBlockTag(pctx, rpcURL, wft.BaseLookbackBlocks)
				})
				return histTag, histOK
			}
			checkBaseWithLookback := func(pctx context.Context, method string, makeParams func(blockTag string) any, minVal *big.Int) bool {
				if !evmHexCountAtLeast(pctx, rpcURL, method, makeParams("latest"), minVal) {
					return false
				}
				if wft.BaseLookbackBlocks == 0 {
					return true
				}
				tag, ok := getBaseHistTag(pctx)
				return ok && evmHexCountAtLeast(pctx, rpcURL, method, makeParams(tag), minVal)
			}
			if hasMinWei {
				probes = append(probes, probe{
					reason: "base_eth_balance",
					fn: func(pctx context.Context) bool {
						return checkBaseWithLookback(pctx, "eth_getBalance", func(tag string) any {
							return []any{address, tag}
						}, minWei)
					},
				})
			}
			if wft.MinUSDCBalanceMicros > 0 {
				minUSDC := new(big.Int).SetUint64(wft.MinUSDCBalanceMicros)
				probes = append(probes, probe{
					reason: "base_usdc_balance",
					fn: func(pctx context.Context) bool {
						return checkBaseWithLookback(pctx, "eth_call", func(tag string) any {
							return []any{map[string]string{"to": baseMainnetUSDCContract, "data": callData}, tag}
						}, minUSDC)
					},
				})
			}
		}
	case "solana":
		rpcURL := strings.TrimSpace(wft.SolanaRPCURL)
		if rpcURL == "" {
			return false, ""
		}
		if wft.MinSolLamports > 0 {
			minLamports := wft.MinSolLamports
			probes = append(probes, probe{
				reason: "solana_sol_balance",
				fn: func(pctx context.Context) bool {
					return solanaBalanceAtLeast(pctx, rpcURL, address, minLamports)
				},
			})
		}
		if wft.MinUSDCBalanceMicros > 0 {
			minUSDC := wft.MinUSDCBalanceMicros
			probes = append(probes, probe{
				reason: "solana_usdc_balance",
				fn: func(pctx context.Context) bool {
					return solanaUSDCAtLeast(pctx, rpcURL, address, minUSDC)
				},
			})
		}
	default:
		return false, ""
	}

	if len(probes) == 0 {
		return false, ""
	}
	var (
		once      sync.Once
		winReason string
		wg        sync.WaitGroup
	)
	for _, p := range probes {
		p := p
		wg.Add(1)
		go func() {
			defer wg.Done()
			if p.fn(checkCtx) {
				once.Do(func() {
					winReason = p.reason
					cancel()
				})
			}
		}()
	}
	wg.Wait()
	return winReason != "", winReason
}

func callOnChainJSONRPC(ctx context.Context, rpcURL, method string, params any, resultOut any) bool {
	reqPayload, err := json.Marshal(struct {
		JSONRPC string `json:"jsonrpc"`
		ID      int    `json:"id"`
		Method  string `json:"method"`
		Params  any    `json:"params"`
	}{
		JSONRPC: "2.0",
		ID:      1,
		Method:  method,
		Params:  params,
	})
	if err != nil {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rpcURL, bytes.NewReader(reqPayload))
	if err != nil {
		return false
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := walletOnChainHTTPClient.Do(req)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, onChainMaxResponseBytes+1))
	if err != nil || len(body) > onChainMaxResponseBytes {
		return false
	}
	var rpcResp struct {
		Result json.RawMessage `json:"result"`
		Error  any             `json:"error"`
	}
	if json.Unmarshal(body, &rpcResp) != nil || rpcResp.Error != nil || len(rpcResp.Result) == 0 {
		return false
	}
	return json.Unmarshal(rpcResp.Result, resultOut) == nil
}

func evmHexCountAtLeast(ctx context.Context, rpcURL, method string, params any, minVal *big.Int) bool {
	var rawHex string
	if !callOnChainJSONRPC(ctx, rpcURL, method, params, &rawHex) {
		return false
	}
	parsed, ok := parseStrictHexBigInt(rawHex)
	return ok && parsed.Cmp(minVal) >= 0
}

func baseHistoricalBlockTag(ctx context.Context, rpcURL string, lookback uint64) (string, bool) {
	var rawHex string
	if !callOnChainJSONRPC(ctx, rpcURL, "eth_blockNumber", []any{}, &rawHex) {
		return "", false
	}
	head, ok := parseStrictHexBigInt(rawHex)
	if !ok || !head.IsUint64() {
		return "", false
	}
	h := head.Uint64()
	if h <= lookback {
		return "", false
	}
	return fmt.Sprintf("0x%x", h-lookback), true
}

func isHexString(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func parseStrictHexBigInt(raw string) (*big.Int, bool) {
	s := strings.TrimSpace(raw)
	if len(s) < 3 || (s[:2] != "0x" && s[:2] != "0X") || !isHexString(s[2:]) {
		return nil, false
	}
	v, ok := new(big.Int).SetString(s[2:], 16)
	if !ok || v.Sign() < 0 {
		return nil, false
	}
	return v, true
}

func erc20BalanceOfCallData(address string) (string, bool) {
	trimmed := strings.TrimSpace(address)
	if len(trimmed) != 42 || (trimmed[:2] != "0x" && trimmed[:2] != "0X") || !isHexString(trimmed[2:]) {
		return "", false
	}
	return "0x70a08231000000000000000000000000" + strings.ToLower(trimmed[2:]), true
}

func solanaBalanceAtLeast(ctx context.Context, rpcURL, address string, minLamports uint64) bool {
	var res struct {
		Value *uint64 `json:"value"`
	}
	params := []any{address, map[string]string{"commitment": "confirmed"}}
	if !callOnChainJSONRPC(ctx, rpcURL, "getBalance", params, &res) || res.Value == nil {
		return false
	}
	return *res.Value >= minLamports
}

func solanaUSDCAtLeast(ctx context.Context, rpcURL, address string, minUSDC uint64) bool {
	var res struct {
		Value []struct {
			Account struct {
				Data struct {
					Parsed struct {
						Info struct {
							TokenAmount struct {
								Amount string `json:"amount"`
							} `json:"tokenAmount"`
						} `json:"info"`
					} `json:"parsed"`
				} `json:"data"`
			} `json:"account"`
		} `json:"value"`
	}
	params := []any{
		address,
		map[string]string{"mint": solanaMainnetUSDCMint},
		map[string]string{"encoding": "jsonParsed", "commitment": "confirmed"},
	}
	if !callOnChainJSONRPC(ctx, rpcURL, "getTokenAccountsByOwner", params, &res) {
		return false
	}
	var sum uint64
	for _, item := range res.Value {
		amt, err := strconv.ParseUint(strings.TrimSpace(item.Account.Data.Parsed.Info.TokenAmount.Amount), 10, 64)
		if err != nil {
			continue
		}
		if math.MaxUint64-sum < amt {
			sum = math.MaxUint64
			break
		}
		sum += amt
		if sum >= minUSDC {
			return true
		}
	}
	return sum >= minUSDC
}
