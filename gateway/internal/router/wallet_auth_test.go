package router

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	dcrecdsa "github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"golang.org/x/crypto/sha3"
)

func signRouterEVMMessage(t *testing.T, priv *secp256k1.PrivateKey, message string) (address, sigHex string) {
	t.Helper()
	uncompressed := priv.PubKey().SerializeUncompressed()
	addrHash := sha3.NewLegacyKeccak256()
	_, _ = addrHash.Write(uncompressed[1:])
	addr, err := auth.ComputeEIP55Address(addrHash.Sum(nil)[12:32])
	if err != nil {
		t.Fatalf("ComputeEIP55Address: %v", err)
	}
	prefix := "\x19Ethereum Signed Message:\n" + strconv.Itoa(len(message))
	msgHash := sha3.NewLegacyKeccak256()
	_, _ = msgHash.Write([]byte(prefix))
	_, _ = msgHash.Write([]byte(message))
	compact := dcrecdsa.SignCompact(priv, msgHash.Sum(nil), false)
	rsv := make([]byte, 65)
	copy(rsv[:64], compact[1:65])
	rsv[64] = compact[0]
	return addr, "0x" + hex.EncodeToString(rsv)
}

func doWalletJSON(t *testing.T, h http.Handler, method, path, bearer, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "198.51.100.42:12345"
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestWalletAuthSolanaAndEVMLoginAndReplayProtection(t *testing.T) {
	type coordCall struct {
		method  string
		path    string
		acct    string
		chain   string
		address string
		body    string
	}
	var coordCalls []coordCall

	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var raw []byte
		if r.Body != nil {
			raw, _ = io.ReadAll(r.Body)
		}
		coordCalls = append(coordCalls, coordCall{
			method:  r.Method,
			path:    r.URL.Path,
			acct:    r.Header.Get(affiliateAccountHeader),
			chain:   r.Header.Get(internalWalletChainHeader),
			address: r.Header.Get(internalWalletAddressHeader),
			body:    string(raw),
		})
		hdr := http.Header{"Content-Type": []string{"application/json"}}
		switch r.URL.Path {
		case "/internal/affiliate/attribute":
			return responseWithBody(http.StatusOK, hdr, `{"status":"attributed","code":"creator1"}`), nil
		case "/internal/affiliate/me":
			return responseWithBody(http.StatusOK, hdr, `{"enabled":true,"code":"sol999","share_url":"https://malibu.tech/?ref=sol999","tier":"starter"}`), nil
		default:
			return responseWithBody(http.StatusNotFound, hdr, `{}`), nil
		}
	})}

	h, _, _, _ := newTestHarness(t, nil, WithHTTPClient(client))

	// --- 1. Solana SIWS flow with referral attribution & instant affiliate link ---
	solPub, solPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	solAddr, err := auth.EncodeSolanaBase58(solPub)
	if err != nil {
		t.Fatalf("EncodeSolanaBase58: %v", err)
	}

	chRec := doWalletJSON(t, h, http.MethodPost, "/v1/auth/wallet/challenge", "", `{"chain":"solana","address":"`+solAddr+`"}`)
	if chRec.Code != http.StatusOK {
		t.Fatalf("solana challenge status = %d body=%s", chRec.Code, chRec.Body.String())
	}
	if chRec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store, got %q", chRec.Header().Get("Cache-Control"))
	}
	var solChallenge struct {
		Domain  string `json:"domain"`
		URI     string `json:"uri"`
		Chain   string `json:"chain"`
		Address string `json:"address"`
		Nonce   string `json:"nonce"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(chRec.Body.Bytes(), &solChallenge); err != nil {
		t.Fatalf("decode solana challenge: %v", err)
	}
	if solChallenge.Domain != "malibu.tech" || solChallenge.Chain != "solana" || solChallenge.Address != solAddr {
		t.Fatalf("unexpected solana challenge: %+v", solChallenge)
	}

	solSigB64 := base64.StdEncoding.EncodeToString(ed25519.Sign(solPriv, []byte(solChallenge.Message)))
	verBody, _ := json.Marshal(map[string]string{
		"chain":          "solana",
		"address":        solAddr,
		"nonce":          solChallenge.Nonce,
		"signature":      solSigB64,
		"message":        solChallenge.Message,
		"ref":            "creator1",
		"first_click_at": "2026-12-08T10:00:00Z",
	})
	verRec := doWalletJSON(t, h, http.MethodPost, "/v1/auth/wallet/verify", "", string(verBody))
	if verRec.Code != http.StatusOK {
		t.Fatalf("solana verify status = %d body=%s", verRec.Code, verRec.Body.String())
	}
	var solVerify struct {
		APIKey           string `json:"api_key"`
		AccountID        string `json:"account_id"`
		Chain            string `json:"chain"`
		Address          string `json:"address"`
		IsNewAccount     bool   `json:"is_new_account"`
		QuotaClass       string `json:"quota_class"`
		BillingClass     string `json:"billing_class"`
		DailyTokensLimit int64  `json:"daily_tokens_limit"`
		ReferralCode     string `json:"referral_code"`
		ShareURL         string `json:"share_url"`
	}
	if err := json.Unmarshal(verRec.Body.Bytes(), &solVerify); err != nil {
		t.Fatalf("decode solana verify: %v", err)
	}
	if !strings.HasPrefix(solVerify.APIKey, "mp_") || !solVerify.IsNewAccount || solVerify.QuotaClass != "prepaid" || solVerify.BillingClass != "prepaid" || solVerify.DailyTokensLimit != 0 {
		t.Fatalf("unexpected solana verify response: %+v", solVerify)
	}
	if solVerify.ReferralCode != "sol999" || solVerify.ShareURL != "https://malibu.tech/?ref=sol999" {
		t.Fatalf("expected auto-provisioned affiliate profile, got code=%q share_url=%q", solVerify.ReferralCode, solVerify.ShareURL)
	}

	// Verify coordinator received referral attribution + wallet headers.
	var sawAttribute, sawMe bool
	for _, c := range coordCalls {
		if c.path == "/internal/affiliate/attribute" && c.acct == solVerify.AccountID && c.chain == "solana" && c.address == solAddr && strings.Contains(c.body, `"source":"wallet_auth"`) {
			sawAttribute = true
		}
		if c.path == "/internal/affiliate/me" && c.acct == solVerify.AccountID && c.chain == "solana" && c.address == solAddr {
			sawMe = true
		}
	}
	if !sawAttribute || !sawMe {
		t.Fatalf("expected coordinator attribute & me calls with solana wallet headers, got %+v", coordCalls)
	}

	// Replay with same nonce must fail closed (401 challenge_reused).
	replayRec := doWalletJSON(t, h, http.MethodPost, "/v1/auth/wallet/verify", "", string(verBody))
	if replayRec.Code != http.StatusUnauthorized || !strings.Contains(replayRec.Body.String(), "challenge_reused") {
		t.Fatalf("expected 401 challenge_reused on replay, got %d body=%s", replayRec.Code, replayRec.Body.String())
	}

	// --- 2. EVM SIWE flow (lowercase challenge input canonicalized to EIP-55) ---
	evmPriv, err := secp256k1.GeneratePrivateKey()
	if err != nil {
		t.Fatalf("secp256k1.GeneratePrivateKey: %v", err)
	}
	evmAddr, _ := signRouterEVMMessage(t, evmPriv, "probe")
	evmChRec := doWalletJSON(t, h, http.MethodPost, "/v1/auth/wallet/challenge", "", `{"chain":"evm","address":"`+strings.ToLower(evmAddr)+`"}`)
	if evmChRec.Code != http.StatusOK {
		t.Fatalf("evm challenge status = %d body=%s", evmChRec.Code, evmChRec.Body.String())
	}
	var evmChallenge struct {
		Chain   string `json:"chain"`
		ChainID int    `json:"chain_id"`
		Address string `json:"address"`
		Nonce   string `json:"nonce"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(evmChRec.Body.Bytes(), &evmChallenge); err != nil {
		t.Fatalf("decode evm challenge: %v", err)
	}
	if evmChallenge.Chain != "evm" || evmChallenge.ChainID != 8453 || evmChallenge.Address != evmAddr {
		t.Fatalf("unexpected evm challenge: %+v", evmChallenge)
	}

	// Wrong signature fails before consuming the challenge.
	otherEVMPriv, _ := secp256k1.GeneratePrivateKey()
	_, wrongEVMSig := signRouterEVMMessage(t, otherEVMPriv, evmChallenge.Message)
	badBody, _ := json.Marshal(map[string]string{
		"chain":     "evm",
		"address":   evmAddr,
		"nonce":     evmChallenge.Nonce,
		"signature": wrongEVMSig,
	})
	badRec := doWalletJSON(t, h, http.MethodPost, "/v1/auth/wallet/verify", "", string(badBody))
	if badRec.Code != http.StatusUnauthorized || !strings.Contains(badRec.Body.String(), "invalid_signature") {
		t.Fatalf("expected 401 invalid_signature, got %d body=%s", badRec.Code, badRec.Body.String())
	}

	// Real signature succeeds against that same unconsumed challenge.
	_, evmSigHex := signRouterEVMMessage(t, evmPriv, evmChallenge.Message)
	goodBody, _ := json.Marshal(map[string]string{
		"chain":     "evm",
		"address":   evmAddr,
		"nonce":     evmChallenge.Nonce,
		"signature": evmSigHex,
		"message":   evmChallenge.Message,
	})
	goodRec := doWalletJSON(t, h, http.MethodPost, "/v1/auth/wallet/verify", "", string(goodBody))
	if goodRec.Code != http.StatusOK {
		t.Fatalf("evm verify status = %d body=%s", goodRec.Code, goodRec.Body.String())
	}
	var evmVerify struct {
		AccountID        string `json:"account_id"`
		IsNewAccount     bool   `json:"is_new_account"`
		QuotaClass       string `json:"quota_class"`
		BillingClass     string `json:"billing_class"`
		DailyTokensLimit int64  `json:"daily_tokens_limit"`
	}
	_ = json.Unmarshal(goodRec.Body.Bytes(), &evmVerify)
	if !evmVerify.IsNewAccount || evmVerify.QuotaClass != "prepaid" || evmVerify.BillingClass != "prepaid" || evmVerify.DailyTokensLimit != 0 || evmVerify.AccountID == solVerify.AccountID {
		t.Fatalf("unexpected evm verify payload: %+v", evmVerify)
	}

	// Returning login with fresh challenge reuses the same EVM account_id.
	evmCh2Rec := doWalletJSON(t, h, http.MethodPost, "/v1/auth/wallet/challenge", "", `{"chain":"evm","address":"`+evmAddr+`"}`)
	var evmChallenge2 struct {
		Nonce   string `json:"nonce"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(evmCh2Rec.Body.Bytes(), &evmChallenge2)
	_, evmSigHex2 := signRouterEVMMessage(t, evmPriv, evmChallenge2.Message)
	goodBody2, _ := json.Marshal(map[string]string{
		"chain":     "evm",
		"address":   evmAddr,
		"nonce":     evmChallenge2.Nonce,
		"signature": evmSigHex2,
	})
	goodRec2 := doWalletJSON(t, h, http.MethodPost, "/v1/auth/wallet/verify", "", string(goodBody2))
	if goodRec2.Code != http.StatusOK {
		t.Fatalf("evm returning verify status = %d body=%s", goodRec2.Code, goodRec2.Body.String())
	}
	var evmVerify2 struct {
		AccountID    string `json:"account_id"`
		IsNewAccount bool   `json:"is_new_account"`
	}
	_ = json.Unmarshal(goodRec2.Body.Bytes(), &evmVerify2)
	if evmVerify2.IsNewAccount || evmVerify2.AccountID != evmVerify.AccountID {
		t.Fatalf("expected existing EVM account reuse (%q), got %+v", evmVerify.AccountID, evmVerify2)
	}
}

func TestWalletAuthPrepaidOnlyAndFundedInferenceAndIngressHeaderStrip(t *testing.T) {
	var nowNano atomic.Int64
	nowNano.Store(fixedNow().UnixNano())
	var funded atomic.Bool
	var chatCalls atomic.Int32
	var forwardedWalletChain, forwardedWalletAddr string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			_, _ = io.Copy(io.Discard, r.Body)
		}
		hdr := http.Header{"Content-Type": []string{"application/json"}}
		switch r.URL.Path {
		case "/internal/affiliate/me":
			return responseWithBody(http.StatusOK, hdr, `{"enabled":true,"code":"wcode1","share_url":"https://malibu.tech/?ref=wcode1"}`), nil
		case "/internal/payout-account/summary":
			forwardedWalletChain = r.Header.Get(internalWalletChainHeader)
			forwardedWalletAddr = r.Header.Get(internalWalletAddressHeader)
			return responseWithBody(http.StatusOK, hdr, `{"payout_wallet":"`+forwardedWalletAddr+`"}`), nil
		case "/internal/prepaid/balance":
			if !funded.Load() {
				return responseWithBody(http.StatusOK, hdr, `{"paid":"0.00","available":"0.00","credit_balance":"0.00"}`), nil
			}
			return responseWithBody(http.StatusOK, hdr, `{"paid":"5.00","available":"5.00","credit_balance":"5.00"}`), nil
		case "/v1/chat/completions":
			chatCalls.Add(1)
			respHdr := http.Header{"Content-Type": []string{"application/json"}}
			if r.Header.Get(allowanceRequiredHeader) == "1" {
				respHdr.Set(allowanceFundingHeader, allowanceFundingAllowance)
			}
			return responseWithBody(http.StatusOK, respHdr, `{"id":"chatcmpl_1","object":"chat.completion","created":1700000000,"model":"test-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":25,"completion_tokens":15,"total_tokens":40}}`), nil
		default:
			return responseWithBody(http.StatusOK, hdr, `{}`), nil
		}
	})}

	h, _, _, cfg := newTestHarnessConfig(t, nil, func(cfg *config.Config) {
		cfg.Quotas.AccountDailyTokens = 130
		cfg.Quotas.AccountConcurrency = 12
		cfg.Quotas.FreeAccountConcurrency = 2
		cfg.Limits.MaxTokensPerRequest = 50
	}, WithHTTPClient(client), WithNow(func() time.Time { return time.Unix(0, nowNano.Load()).UTC() }))

	// Sign in via EVM wallet.
	evmPriv, err := secp256k1.GeneratePrivateKey()
	if err != nil {
		t.Fatalf("secp256k1.GeneratePrivateKey: %v", err)
	}
	evmAddr, _ := signRouterEVMMessage(t, evmPriv, "probe")
	chRec := doWalletJSON(t, h, http.MethodPost, "/v1/auth/wallet/challenge", "", `{"chain":"evm","address":"`+evmAddr+`"}`)
	var ch struct {
		Nonce   string `json:"nonce"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(chRec.Body.Bytes(), &ch)
	_, evmSig := signRouterEVMMessage(t, evmPriv, ch.Message)
	vBody, _ := json.Marshal(map[string]string{
		"chain":     "evm",
		"address":   evmAddr,
		"nonce":     ch.Nonce,
		"signature": evmSig,
	})
	vRec := doWalletJSON(t, h, http.MethodPost, "/v1/auth/wallet/verify", "", string(vBody))
	if vRec.Code != http.StatusOK {
		t.Fatalf("verify status=%d body=%s", vRec.Code, vRec.Body.String())
	}
	var login struct {
		APIKey string `json:"api_key"`
	}
	_ = json.Unmarshal(vRec.Body.Bytes(), &login)

	// 1. /v1/usage reports daily_tokens_limit == 0, billing_class == "prepaid", and full AccountConcurrency (not free-tier bounded).
	usageReq := httptest.NewRequest(http.MethodGet, "/v1/usage", nil)
	usageReq.Header.Set("Authorization", "Bearer "+login.APIKey)
	usageRec := httptest.NewRecorder()
	h.ServeHTTP(usageRec, usageReq)
	if usageRec.Code != http.StatusOK {
		t.Fatalf("/v1/usage status=%d body=%s", usageRec.Code, usageRec.Body.String())
	}
	var usageResp struct {
		BillingClass string `json:"billing_class"`
		Quota        struct {
			DailyTokensLimit int64 `json:"daily_tokens_limit"`
			ConcurrencyLimit int   `json:"concurrency_limit"`
		} `json:"quota"`
	}
	_ = json.Unmarshal(usageRec.Body.Bytes(), &usageResp)
	if usageResp.BillingClass != "prepaid" || usageResp.Quota.DailyTokensLimit != 0 || usageResp.Quota.ConcurrencyLimit != cfg.Quotas.AccountConcurrency {
		t.Fatalf("expected billing_class=prepaid, daily_tokens_limit=0, concurrency_limit=%d, got %+v", cfg.Quotas.AccountConcurrency, usageResp)
	}

	// 2. Unfunded wallet-only account gets 0 free tokens: rejected 429 quota_exhausted with 0 upstream chat calls.
	unfundedRec := postChat(t, h, login.APIKey, `{"model":"test-model","max_tokens":40,"messages":[{"role":"user","content":"hi"}]}`, map[string]string{"X-Request-ID": "00000000-0000-4000-8000-000000000101"})
	if unfundedRec.Code != http.StatusTooManyRequests || !strings.Contains(unfundedRec.Body.String(), "quota_exhausted") || !strings.Contains(unfundedRec.Body.String(), "Prepaid balance required") {
		t.Fatalf("expected 429 quota_exhausted (Prepaid balance required) for unfunded wallet sign-in, got %d body=%s", unfundedRec.Code, unfundedRec.Body.String())
	}
	if chatCalls.Load() != 0 {
		t.Fatalf("expected 0 upstream chat calls for unfunded wallet account, got %d", chatCalls.Load())
	}

	// 3. Spoofed internal wallet headers on /v1/payout/summary are stripped and replaced with gateway DB identity.
	payoutReq := httptest.NewRequest(http.MethodGet, "/v1/payout/summary", nil)
	payoutReq.Header.Set("Authorization", "Bearer "+login.APIKey)
	payoutReq.Header.Set(internalWalletChainHeader, "solana")
	payoutReq.Header.Set(internalWalletAddressHeader, "AttackerSpoofedAddress11111111111111111111111")
	payoutRec := httptest.NewRecorder()
	h.ServeHTTP(payoutRec, payoutReq)
	if payoutRec.Code != http.StatusOK {
		t.Fatalf("/v1/payout/summary status=%d body=%s", payoutRec.Code, payoutRec.Body.String())
	}
	if forwardedWalletChain != "evm" || forwardedWalletAddr != evmAddr {
		t.Fatalf("expected gateway DB wallet identity (evm, %q), coordinator saw (%q, %q)", evmAddr, forwardedWalletChain, forwardedWalletAddr)
	}

	// 4. After funding prepaid balance and checking /v1/balance, chat succeeds 200 OK via prepaid balance.
	funded.Store(true)
	balReq := httptest.NewRequest(http.MethodGet, "/v1/balance", nil)
	balReq.Header.Set("Authorization", "Bearer "+login.APIKey)
	balRec := httptest.NewRecorder()
	h.ServeHTTP(balRec, balReq)
	if balRec.Code != http.StatusOK {
		t.Fatalf("/v1/balance status=%d body=%s", balRec.Code, balRec.Body.String())
	}
	nowNano.Add(int64(6 * time.Second))
	paidRec := postChat(t, h, login.APIKey, `{"model":"test-model","max_tokens":40,"messages":[{"role":"user","content":"paid"}]}`, map[string]string{"X-Request-ID": "00000000-0000-4000-8000-000000000103"})
	if paidRec.Code != http.StatusOK {
		t.Fatalf("expected 200 OK via prepaid balance after funding, got %d body=%s", paidRec.Code, paidRec.Body.String())
	}
}

func TestWalletAuthConcurrentVerifySingleConsumptionAndIPLimit(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			_, _ = io.Copy(io.Discard, r.Body)
		}
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"enabled":true,"code":"wcode","share_url":"https://malibu.tech/?ref=wcode"}`), nil
	})}

	h, _, _, _ := newTestHarnessConfig(t, nil, func(cfg *config.Config) {
		cfg.Quotas.WalletSignupAccountsPerIPPerDay = 2
	}, WithHTTPClient(client), WithNow(fixedNow))

	issueAndSign := func() (addr, nonce, sig string) {
		priv, err := secp256k1.GeneratePrivateKey()
		if err != nil {
			t.Fatalf("secp256k1.GeneratePrivateKey: %v", err)
		}
		addr, _ = signRouterEVMMessage(t, priv, "probe")
		chRec := doWalletJSON(t, h, http.MethodPost, "/v1/auth/wallet/challenge", "", `{"chain":"evm","address":"`+addr+`"}`)
		if chRec.Code != http.StatusOK {
			t.Fatalf("challenge status=%d body=%s", chRec.Code, chRec.Body.String())
		}
		var ch struct {
			Nonce   string `json:"nonce"`
			Message string `json:"message"`
		}
		_ = json.Unmarshal(chRec.Body.Bytes(), &ch)
		_, sig = signRouterEVMMessage(t, priv, ch.Message)
		return addr, ch.Nonce, sig
	}

	addr1, nonce1, sig1 := issueAndSign()
	vBody1, _ := json.Marshal(map[string]string{
		"chain":     "evm",
		"address":   addr1,
		"nonce":     nonce1,
		"signature": sig1,
	})

	const workers = 3
	codes := make([]int, workers)
	bodies := make([]string, workers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			rec := doWalletJSON(t, h, http.MethodPost, "/v1/auth/wallet/verify", "", string(vBody1))
			codes[idx] = rec.Code
			bodies[idx] = rec.Body.String()
		}(i)
	}
	close(start)
	wg.Wait()

	okCount := 0
	consumedCount := 0
	for i, code := range codes {
		if code == http.StatusOK {
			okCount++
		} else if code == http.StatusUnauthorized && strings.Contains(bodies[i], "challenge_reused") {
			consumedCount++
		}
	}
	if okCount != 1 || consumedCount != workers-1 {
		t.Fatalf("expected 1x200 + %dxchallenge_reused, got codes=%v bodies=%v", workers-1, codes, bodies)
	}

	// Only 1 signup slot should have been consumed from IP 198.51.100.42: a 2nd distinct wallet MUST succeed.
	addr2, nonce2, sig2 := issueAndSign()
	vBody2, _ := json.Marshal(map[string]string{
		"chain":     "evm",
		"address":   addr2,
		"nonce":     nonce2,
		"signature": sig2,
	})
	rec2 := doWalletJSON(t, h, http.MethodPost, "/v1/auth/wallet/verify", "", string(vBody2))
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 2nd distinct wallet signup to succeed (2/2 limit), got %d body=%s", rec2.Code, rec2.Body.String())
	}

	// A 3rd distinct wallet from the same IP MUST fail with 429 signup_rate_limited.
	addr3, nonce3, sig3 := issueAndSign()
	vBody3, _ := json.Marshal(map[string]string{
		"chain":     "evm",
		"address":   addr3,
		"nonce":     nonce3,
		"signature": sig3,
	})
	rec3 := doWalletJSON(t, h, http.MethodPost, "/v1/auth/wallet/verify", "", string(vBody3))
	if rec3.Code != http.StatusTooManyRequests || !strings.Contains(rec3.Body.String(), "signup_rate_limited") {
		t.Fatalf("expected 429 signup_rate_limited for 3rd distinct wallet, got %d body=%s", rec3.Code, rec3.Body.String())
	}
}
