package router

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

const (
	walletAuthChallengeMaxBody  = 4 << 10
	walletAuthVerifyMaxBody     = 16 << 10
	walletAuthChallengeCapPerIP = 20
)

type walletAuthChallengeRequest struct {
	Chain   string `json:"chain"`
	Address string `json:"address"`
	Domain  string `json:"domain,omitempty"`
}

type walletAuthVerifyRequest struct {
	Chain        string `json:"chain"`
	Address      string `json:"address"`
	Nonce        string `json:"nonce"`
	Signature    string `json:"signature"`
	Message      string `json:"message,omitempty"`
	Ref          string `json:"ref,omitempty"`
	FirstClickAt string `json:"first_click_at,omitempty"`
}

func (s *Server) handleWalletAuthChallenge(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	var req walletAuthChallengeRequest
	if !decodeWalletAuthJSON(w, r, walletAuthChallengeMaxBody, &req) {
		return
	}

	chain, err := auth.NormalizeWalletAuthChain(req.Chain)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_wallet_chain", "chain must be \"evm\" or \"solana\"")
		return
	}
	canonicalAddress, err := auth.CanonicalizeWalletAddress(chain, req.Address)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_wallet_address", err.Error())
		return
	}
	if domain := strings.TrimSpace(req.Domain); domain != "" && !strings.EqualFold(domain, auth.WalletAuthDomain) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_wallet_domain", "Wallet authentication domain must be "+auth.WalletAuthDomain)
		return
	}

	nonce, err := auth.NewWalletAuthChallengeNonce()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "challenge_generation_failed", "Could not generate sign-in nonce")
		return
	}
	now := s.now().UTC()
	expiresAt := now.Add(auth.WalletAuthChallengeTTL)
	msg, err := auth.FormatWalletAuthMessage(chain, canonicalAddress, auth.WalletAuthDomain, auth.WalletAuthURI, nonce, now, expiresAt)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "challenge_format_failed", "Could not format wallet sign-in challenge")
		return
	}

	ipBucket := auth.NormalizeIPBucket(s.clientIP(r))
	err = s.store.StoreWalletAuthChallengeWithCap(r.Context(), storage.WalletAuthChallenge{
		NonceHash:     walletAuthNonceHash(nonce),
		Chain:         chain,
		WalletAddress: canonicalAddress,
		Domain:        auth.WalletAuthDomain,
		Message:       msg,
		ClientIP:      ipBucket,
		CreatedAt:     now,
		ExpiresAt:     expiresAt,
	}, walletAuthChallengeCapPerIP, now)
	if err != nil {
		if errors.Is(err, storage.ErrRateLimit) {
			writeError(w, http.StatusTooManyRequests, "rate_limit_error", "wallet_challenge_rate_limited", "Too many wallet sign-in challenges for this IP window")
			return
		}
		writeError(w, http.StatusInternalServerError, "server_error", "challenge_store_failed", "Could not store wallet sign-in challenge")
		return
	}

	resp := map[string]any{
		"domain":     auth.WalletAuthDomain,
		"uri":        auth.WalletAuthURI,
		"chain":      chain,
		"address":    canonicalAddress,
		"nonce":      nonce,
		"issued_at":  now.Format(time.RFC3339),
		"expires_at": expiresAt.Format(time.RFC3339),
		"message":    msg,
	}
	if chain == auth.WalletAuthChainEVM {
		resp["chain_id"] = auth.WalletAuthChainID
	}
	setNoStoreHeaders(w.Header())
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleWalletAuthVerify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method_not_allowed", "Method not allowed")
		return
	}
	var req walletAuthVerifyRequest
	if !decodeWalletAuthJSON(w, r, walletAuthVerifyMaxBody, &req) {
		return
	}

	chain, err := auth.NormalizeWalletAuthChain(req.Chain)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_wallet_chain", "chain must be \"evm\" or \"solana\"")
		return
	}
	canonicalAddress, err := auth.CanonicalizeWalletAddress(chain, req.Address)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_wallet_address", err.Error())
		return
	}
	nonce := strings.TrimSpace(req.Nonce)
	signature := strings.TrimSpace(req.Signature)
	if nonce == "" || signature == "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_request", "nonce and signature are required")
		return
	}

	nonceHash := walletAuthNonceHash(nonce)
	challenge, err := s.store.LookupWalletAuthChallenge(r.Context(), nonceHash)
	if err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusUnauthorized, "authentication_error", "invalid_challenge", "Wallet sign-in challenge not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "server_error", "challenge_lookup_failed", "Could not load wallet sign-in challenge")
		return
	}
	now := s.now().UTC()
	if challenge.ConsumedAt != nil {
		writeError(w, http.StatusUnauthorized, "authentication_error", "challenge_reused", "Wallet sign-in challenge was already used")
		return
	}
	if !challenge.ExpiresAt.After(now) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "challenge_expired", "Wallet sign-in challenge has expired")
		return
	}
	if challenge.Chain != chain || challenge.WalletAddress != canonicalAddress || !strings.EqualFold(challenge.Domain, auth.WalletAuthDomain) {
		writeError(w, http.StatusUnauthorized, "authentication_error", "challenge_mismatch", "Wallet sign-in challenge does not match wallet address")
		return
	}
	if req.Message != "" && req.Message != challenge.Message {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "challenge_message_mismatch", "Signed message does not match issued challenge")
		return
	}

	if err := auth.VerifyWalletAuthSignature(chain, canonicalAddress, challenge.Message, signature); err != nil {
		writeError(w, http.StatusUnauthorized, "authentication_error", "invalid_signature", "Wallet signature verification failed")
		return
	}

	clientIP := s.clientIP(r)
	ipBucket := auth.NormalizeIPBucket(clientIP)
	accountID := mustID("acct")
	fullKey, keySummary, err := s.keyMgr.Generate("")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "server_error", "api_key_generation_failed", "Could not issue API key")
		return
	}

	res, err := s.store.CompleteWalletAuthLogin(r.Context(), storage.WalletAuthLoginRequest{
		NonceHash:     nonceHash,
		Chain:         chain,
		WalletAddress: canonicalAddress,
		AccountID:     accountID,
		ClientIP:      ipBucket,
		SignupLimit:   s.cfg.Quotas.WalletSignupAccountsPerIPPerDay,
		SubnetKey:     signupSubnetKey(clientIP),
		SubnetLimit:   s.cfg.Quotas.WalletSignupAccountsPerSubnetPerDay,
		GlobalLimit:   s.cfg.Quotas.WalletSignupGlobalPerDay,
		SignupWindow:  24 * time.Hour,
		APIKey:        keySummary,
		SignupEvent: storage.SignupEvent{
			EventID:   mustID("se"),
			ClientIP:  ipBucket,
			Provider:  chain,
			CreatedAt: now,
		},
		Now: now,
	})
	if err != nil {
		switch {
		case errors.Is(err, storage.ErrWalletChallengeConsumed):
			writeError(w, http.StatusUnauthorized, "authentication_error", "challenge_reused", "Wallet sign-in challenge was already used")
		case errors.Is(err, storage.ErrWalletChallengeExpired):
			writeError(w, http.StatusUnauthorized, "authentication_error", "challenge_expired", "Wallet sign-in challenge has expired")
		case errors.Is(err, storage.ErrWalletChallengeMismatch):
			writeError(w, http.StatusUnauthorized, "authentication_error", "challenge_mismatch", "Wallet sign-in challenge does not match wallet address")
		case errors.Is(err, storage.ErrNotFound):
			writeError(w, http.StatusUnauthorized, "authentication_error", "invalid_challenge", "Wallet sign-in challenge not found")
		case errors.Is(err, storage.ErrAccountBlocked):
			writeError(w, http.StatusForbidden, "permission_error", "account_blocked", "This account is blocked")
		case errors.Is(err, storage.ErrWalletCapacityClosed):
			writeError(w, http.StatusServiceUnavailable, "rate_limit_error", "capacity_signup_closed", "New account signups are temporarily paused at capacity")
		case errors.Is(err, storage.ErrRateLimit):
			s.signupDenials.record(signupRailWallet, now)
			writeError(w, http.StatusTooManyRequests, "rate_limit_error", "signup_rate_limited", "Daily account signup limit reached for this network")
		default:
			writeError(w, http.StatusInternalServerError, "server_error", "wallet_login_failed", "Could not complete wallet sign-in")
		}
		return
	}

	_ = s.store.InsertAuditEvent(r.Context(), storage.AuditEvent{
		EventID:   mustID("audit"),
		RequestID: requestID(r),
		Actor:     res.Account.AccountID,
		Type:      "api_key_minted_via_wallet",
		Payload: fmt.Sprintf(`{"action":"mint","chain":%q,"key_id":%q,"key_prefix":%q,"is_new_account":%t}`,
			chain, res.APIKey.KeyID, res.APIKey.KeyHashPrefix, res.Created),
		CreatedAt: now,
	})

	referralAttributed := false
	if refCode := strings.TrimSpace(req.Ref); refCode != "" && res.Created {
		referralAttributed = s.attributeReferralBestEffort(r.Context(), res.Account.AccountID, refCode, req.FirstClickAt, "wallet_auth")
	}
	referralCode, shareURL := s.provisionAffiliateProfileBestEffort(r.Context(), res.Account.AccountID, chain, canonicalAddress)

	if strings.EqualFold(res.Account.QuotaClass, "prepaid") && !isPrepaidAccount(res.Account.AccountID) {
		if s.maybeUnlockWalletFreeTierOnChain(r.Context(), r, res.Account.AccountID, chain, canonicalAddress, clientIP, now) {
			res.Account.QuotaClass = "default"
		} else if refreshed, lErr := s.store.LookupAccount(r.Context(), res.Account.AccountID); lErr == nil && strings.TrimSpace(refreshed.QuotaClass) != "" {
			res.Account.QuotaClass = refreshed.QuotaClass
		}
	}

	quotaClass := strings.TrimSpace(res.Account.QuotaClass)
	dailyLimit, billingClass, err := s.resolveQuotaAndBillingClass(r.Context(), res.Account.AccountID, quotaClass)
	if err != nil {
		dailyLimit, billingClass = 0, "prepaid"
	}
	if quotaClass == "" {
		if billingClass == "prepaid" {
			quotaClass = "prepaid"
		} else {
			quotaClass = "default"
		}
	}

	resp := map[string]any{
		"api_key":             fullKey,
		"key_id":              res.APIKey.KeyID,
		"key_prefix":          res.APIKey.KeyHashPrefix,
		"account_id":          res.Account.AccountID,
		"chain":               chain,
		"address":             canonicalAddress,
		"is_new_account":      res.Created,
		"quota_class":         quotaClass,
		"billing_class":       billingClass,
		"daily_tokens_limit":  dailyLimit,
		"referral_attributed": referralAttributed,
	}
	if referralCode != "" {
		resp["referral_code"] = referralCode
	}
	if shareURL != "" {
		resp["share_url"] = shareURL
	}
	setNoStoreHeaders(w.Header())
	writeJSON(w, http.StatusOK, resp)
}

func walletAuthNonceHash(nonce string) []byte {
	return auth.StateHash("wallet_auth:" + nonce)
}

func decodeWalletAuthJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) bool {
	if r.Body == nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Request body is required")
		return false
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Could not read request body")
		return false
	}
	if int64(len(raw)) > maxBytes {
		drainOversizeRequestBody(w, r.Body, int64(len(raw)))
		writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request_too_large", "Request body exceeds size limit")
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Invalid JSON payload")
		return false
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "invalid_json", "Unexpected trailing content in JSON payload")
		return false
	}
	return true
}
