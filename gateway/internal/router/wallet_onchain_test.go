package router

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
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
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
)

type walletVerifyPayload struct {
	AccountID        string `json:"account_id"`
	APIKey           string `json:"api_key"`
	IsNewAccount     bool   `json:"is_new_account"`
	QuotaClass       string `json:"quota_class"`
	BillingClass     string `json:"billing_class"`
	DailyTokensLimit int64  `json:"daily_tokens_limit"`
}

type rpcReq struct {
	Method string            `json:"method"`
	Params []json.RawMessage `json:"params"`
}

func rpcOK(res string) (int, string) {
	return http.StatusOK, `{"jsonrpc":"2.0","id":1,"result":` + res + `}`
}

func verifyWalletLogin(t *testing.T, h http.Handler, chain, addr, nonce, sig string) walletVerifyPayload {
	t.Helper()
	b, _ := json.Marshal(map[string]string{"chain": chain, "address": addr, "nonce": nonce, "signature": sig})
	rec := doWalletJSON(t, h, http.MethodPost, "/v1/auth/wallet/verify", "", string(b))
	if rec.Code != http.StatusOK {
		t.Fatalf("verify=%d %s", rec.Code, rec.Body.String())
	}
	var out walletVerifyPayload
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out
}

func loginEVM(t *testing.T, h http.Handler, priv *secp256k1.PrivateKey, addr string) walletVerifyPayload {
	t.Helper()
	rec := doWalletJSON(t, h, http.MethodPost, "/v1/auth/wallet/challenge", "", `{"chain":"evm","address":"`+addr+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("evm ch=%d %s", rec.Code, rec.Body.String())
	}
	var ch struct{ Nonce, Message string }
	_ = json.Unmarshal(rec.Body.Bytes(), &ch)
	_, sig := signRouterEVMMessage(t, priv, ch.Message)
	return verifyWalletLogin(t, h, "evm", addr, ch.Nonce, sig)
}

func loginNewEVM(t *testing.T, h http.Handler) (*secp256k1.PrivateKey, string, walletVerifyPayload) {
	t.Helper()
	priv, _ := secp256k1.GeneratePrivateKey()
	addr, _ := signRouterEVMMessage(t, priv, "probe")
	return priv, addr, loginEVM(t, h, priv, addr)
}

func loginNewSol(t *testing.T, h http.Handler) walletVerifyPayload {
	t.Helper()
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	addr, _ := auth.EncodeSolanaBase58(pub)
	rec := doWalletJSON(t, h, http.MethodPost, "/v1/auth/wallet/challenge", "", `{"chain":"solana","address":"`+addr+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("sol ch=%d %s", rec.Code, rec.Body.String())
	}
	var ch struct{ Nonce, Message string }
	_ = json.Unmarshal(rec.Body.Bytes(), &ch)
	return verifyWalletLogin(t, h, "solana", addr, ch.Nonce, base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(ch.Message))))
}

func assertQuota(t *testing.T, store *sqlite.Store, id, want, tag string) {
	t.Helper()
	if acct, err := store.LookupAccount(context.Background(), id); err != nil || acct.QuotaClass != want {
		t.Fatalf("%s: %s quota=%q err=%v want %q", tag, id, acct.QuotaClass, err, want)
	}
}

func checkBalance(t *testing.T, h http.Handler, key string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/balance", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	if h.ServeHTTP(rec, req); rec.Code != http.StatusOK {
		t.Fatalf("/v1/balance=%d %s", rec.Code, rec.Body.String())
	}
}

// zeroBalanceClient answers every coordinator call with an unblocked $0 balance.
func zeroBalanceClient() *http.Client {
	return &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, nil, `{"paid":"0.000000","available":"0.000000"}`), nil
	})}
}

func TestWalletOnChainSignalsAndLookback(t *testing.T) {
	hasBlk := func(r rpcReq, b string) bool {
		return len(r.Params) >= 2 && strings.Contains(string(r.Params[1]), `"`+b+`"`)
	}
	type rpcFn func(rpcReq) (int, string)
	zero := func(rpcReq) (int, string) { return rpcOK(`"0x0"`) }
	mk := func(t *testing.T, fn rpcFn) string {
		if fn == nil {
			return ""
		}
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var b rpcReq
			_ = json.NewDecoder(r.Body).Decode(&b)
			c, resp := fn(b)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(c)
			_, _ = w.Write([]byte(resp))
		}))
		t.Cleanup(s.Close)
		return s.URL
	}
	eq := func(r rpcReq, wantM, needle string, blks ...string) bool {
		if r.Method != wantM || (needle != "" && !strings.Contains(strings.ToLower(string(r.Params[0])), strings.ToLower(needle))) {
			return false
		}
		if len(blks) == 0 {
			return true
		}
		for _, b := range blks {
			if hasBlk(r, b) {
				return true
			}
		}
		return false
	}
	baseBlk := func(r rpcReq, ok bool) (int, string) {
		if r.Method == "eth_blockNumber" {
			return rpcOK(`"0xf4240"`)
		}
		if ok {
			return rpcOK(`"0x71afd498d0000"`)
		}
		return rpcOK(`"0x0"`)
	}
	sol := func(lam int, usdc ...string) rpcFn {
		return func(r rpcReq) (int, string) {
			if r.Method == "getTokenAccountsByOwner" {
				var items []string
				for _, u := range usdc {
					items = append(items, `{"account":{"data":{"parsed":{"info":{"tokenAmount":{"amount":"`+u+`"}}}}}}`)
				}
				return rpcOK(`{"value":[` + strings.Join(items, ",") + `]}`)
			}
			return rpcOK(`{"value":` + strings.Join([]string{strconv.Itoa(lam)}, "") + `}`)
		}
	}
	for _, tc := range []struct {
		name, chain, want string
		eth, base, sol    rpcFn
	}{
		{"eth_nonce", "evm", "default", func(r rpcReq) (int, string) {
			if r.Method == "eth_getTransactionCount" {
				return rpcOK(`"0x1"`)
			}
			return rpcOK(`"0x0"`)
		}, zero, nil},
		{"eth_bal", "evm", "default", func(r rpcReq) (int, string) {
			if r.Method == "eth_getBalance" {
				return rpcOK(`"0x71afd498d0000"`)
			}
			return rpcOK(`"0x0"`)
		}, nil, nil},
		{"eth_usdc", "evm", "default", func(r rpcReq) (int, string) {
			if eq(r, "eth_call", ethMainnetUSDCContract) {
				return rpcOK(`"0x4c4b40"`)
			}
			return rpcOK(`"0x0"`)
		}, nil, nil},
		{"base_bal", "evm", "default", zero, func(r rpcReq) (int, string) { return baseBlk(r, eq(r, "eth_getBalance", "", "latest", "0xe9980")) }, nil},
		{"base_usdc", "evm", "default", nil, func(r rpcReq) (int, string) {
			if r.Method == "eth_blockNumber" {
				return rpcOK(`"0xf4240"`)
			}
			if eq(r, "eth_call", baseMainnetUSDCContract, "latest", "0xe9980") {
				return rpcOK(`"0x4c4b40"`)
			}
			return rpcOK(`"0x0"`)
		}, nil},
		{"base_fresh_fails", "evm", "prepaid", nil, func(r rpcReq) (int, string) { return baseBlk(r, eq(r, "eth_getBalance", "", "latest")) }, nil},
		{"sol_bal", "solana", "default", nil, nil, sol(50000000)},
		{"sol_usdc_multi", "solana", "default", nil, nil, sol(0, "2000000", "3000000")},
		{"empty_evm", "evm", "prepaid", zero, zero, nil},
		{"empty_sol", "solana", "prepaid", nil, nil, sol(49999999, "4999999")},
		{"rpc_err", "evm", "prepaid", func(rpcReq) (int, string) { return 500, `down` }, func(rpcReq) (int, string) { return 200, `{"jsonrpc":"2.0","id":1,"result":{bad` }, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eURL, bURL, sURL := mk(t, tc.eth), mk(t, tc.base), mk(t, tc.sol)
			h, _, _, cfg := newTestHarnessConfig(t, nil, func(c *config.Config) {
				c.Quotas.AccountDailyTokens = 1000
				c.Quotas.WalletFreeTier.EthMainnetRPCURL = eURL
				c.Quotas.WalletFreeTier.BaseRPCURL = bURL
				c.Quotas.WalletFreeTier.SolanaRPCURL = sURL
				c.Quotas.WalletFreeTier.OnChainTimeoutMS = 500
			}, WithHTTPClient(zeroBalanceClient()), WithNow(fixedNow))
			var res walletVerifyPayload
			if tc.chain == "evm" {
				_, _, res = loginNewEVM(t, h)
			} else {
				res = loginNewSol(t, h)
			}
			wantD, wantB := int64(0), "prepaid"
			if tc.want == "default" {
				wantD, wantB = cfg.Quotas.AccountDailyTokens, "donation"
			}
			if res.QuotaClass != tc.want || res.BillingClass != wantB || res.DailyTokensLimit != wantD {
				t.Fatalf("got %+v want %s/%s/%d", res, tc.want, wantB, wantD)
			}
		})
	}
}

func TestWalletOnChainTimeoutRedirectCapsAndThrottle(t *testing.T) {
	var mode, calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mode.Load() {
		case 0:
			// Answers after the configured 1 s, but before the 2.5 s default: a
			// gateway that ignores its setting gets the answer and fails the
			// test. The body must be read for the server to notice a disconnect.
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
			case <-time.After(2 * time.Second):
			}
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`))
		case 1:
			http.Redirect(w, r, "https://redirect.example.invalid/", http.StatusFound)
		case 2:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x0"}`))
		}
	}))
	defer srv.Close()
	// Counted where the gateway sends: a sign-in waits for its probes, while a
	// cancelled one may reach the server only after that.
	base := walletOnChainHTTPClient.Transport
	walletOnChainHTTPClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if "http://"+r.URL.Host == srv.URL {
			calls.Add(1)
		}
		return base.RoundTrip(r)
	})
	defer func() { walletOnChainHTTPClient.Transport = base }()

	nowNano := atomic.Int64{}
	nowNano.Store(fixedNow().UnixNano())
	mkH := func(ipCap, toMS int, nowFn func() time.Time) (http.Handler, *sqlite.Store, config.Config) {
		hh, ss, _, cc := newTestHarnessConfig(t, nil, func(c *config.Config) {
			c.Quotas.AccountDailyTokens = 1000
			c.Quotas.WalletFreeTier.EthMainnetRPCURL = srv.URL
			c.Quotas.WalletFreeTier.OnChainTimeoutMS = toMS
			c.Quotas.WalletFreeTier.OnChainGrantsPerIPPerDay = ipCap
		}, WithHTTPClient(zeroBalanceClient()), WithNow(nowFn))
		return hh, ss, cc
	}
	h, store, cfg := mkH(2, 1000, func() time.Time { return time.Unix(0, nowNano.Load()).UTC() })

	priv, addr, first := loginNewEVM(t, h)
	mode.Store(1)
	nowNano.Add(int64(time.Second))
	second := loginEVM(t, h, priv, addr)
	mode.Store(2)
	nowNano.Add(int64(time.Second))
	third := loginEVM(t, h, priv, addr)
	cBeforeFourth := calls.Load()
	nowNano.Add(int64(time.Second))
	fourth := loginEVM(t, h, priv, addr)
	if first.QuotaClass != "prepaid" || second.QuotaClass != "prepaid" || second.AccountID != first.AccountID || third.QuotaClass != "default" || third.DailyTokensLimit != cfg.Quotas.AccountDailyTokens || fourth.QuotaClass != "default" || calls.Load() != cBeforeFourth {
		t.Fatalf("unexpected upgrade states: %+v %+v %+v %+v", first, second, third, fourth)
	}
	assertQuota(t, store, first.AccountID, "default", "returning_funded")

	_, _, _ = loginNewEVM(t, h)
	beforeCap := calls.Load()
	if _, _, w3 := loginNewEVM(t, h); w3.QuotaClass != "prepaid" || calls.Load() != beforeCap {
		t.Fatalf("ip cap=%s delta=%d", w3.QuotaClass, calls.Load()-beforeCap)
	}
	hKill, _, _ := mkH(0, 500, fixedNow)
	if before := calls.Load(); func() string { _, _, w := loginNewEVM(t, hKill); return w.QuotaClass }() != "prepaid" || calls.Load() != before {
		t.Fatalf("zero kill-switch made %d RPC calls", calls.Load()-before)
	}

	mode.Store(3)
	hThr, _, _ := mkH(2, 500, fixedNow)
	beforeThr := calls.Load()
	pT, aT, _ := loginNewEVM(t, hThr)
	for i := 0; i < 4; i++ {
		_ = loginEVM(t, hThr, pT, aT)
	}
	if calls.Load()-beforeThr > 12 {
		t.Fatalf("throttle missed: delta=%d", calls.Load()-beforeThr)
	}
}

func TestWalletDepositUnlockOptionBAndStripeRevocation(t *testing.T) {
	if _, ok := parseStrictHexBigInt("0x+1"); ok {
		t.Fatal("0x+1 accepted")
	}
	for _, tc := range []struct {
		body string
		want bool
	}{
		{`{"paid":"1.000000"}`, true},
		{`{"paid":"0.999999"}`, false},
		{`{"paid":"5.000000","stripe_dispute_frozen":true}`, false},
		{`{"paid":"5.000000","account_frozen":true}`, false},
		{`{"paid":"5.000000","stripe_clawback_owed_usd":"0.010000"}`, false},
	} {
		if qualifiesForDepositFreeTierUnlock([]byte(tc.body), 1_000_000) != tc.want {
			t.Fatalf("qualifies(%s)!=%v", tc.body, tc.want)
		}
	}

	var balBody, topBody, depTxBody, hookBody atomic.Value
	var depTxStatus, balStatus atomic.Int32
	depTxStatus.Store(http.StatusOK)
	balStatus.Store(http.StatusOK)
	var balCalls atomic.Int32
	balBody.Store(`{"paid":"0.000000","available":"5.000000","credit_balance":"5.000000"}`)
	topBody.Store(`{"paid":"1.500000","payment":"credited"}`)
	depTxBody.Store(`{"status":"pending"}`)
	var sawFreeChat atomic.Bool
	nowNano := atomic.Int64{}
	nowNano.Store(fixedNow().UnixNano())
	rpcOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":"0x1"}`))
	}))
	defer rpcOK.Close()

	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			_, _ = io.Copy(io.Discard, r.Body)
		}
		hdr := http.Header{"Content-Type": []string{"application/json"}}
		switch r.URL.Path {
		case "/internal/prepaid/balance":
			balCalls.Add(1)
			bs := int(balStatus.Load())
			if bs == 0 {
				bs = http.StatusOK
			}
			return responseWithBody(bs, hdr, balBody.Load().(string)), nil
		case "/internal/prepaid/topup":
			if r.Header.Get("PAYMENT-SIGNATURE") == "" {
				hdr.Set("PAYMENT-REQUIRED", "terms")
				return responseWithBody(http.StatusPaymentRequired, hdr, `{}`), nil
			}
			return responseWithBody(http.StatusOK, hdr, topBody.Load().(string)), nil
		case "/internal/prepaid/deposit-tx":
			st := int(depTxStatus.Load())
			if st == 0 {
				st = http.StatusOK
			}
			return responseWithBody(st, hdr, depTxBody.Load().(string)), nil
		case "/internal/prepaid/stripe/webhook":
			return responseWithBody(http.StatusOK, hdr, hookBody.Load().(string)), nil
		case "/v1/chat/completions":
			if r.Header.Get(allowanceRequiredHeader) == "" {
				sawFreeChat.Store(true)
			} else {
				hdr.Set(allowanceFundingHeader, allowanceFundingAllowance)
			}
			return responseWithBody(http.StatusOK, hdr, `{"id":"c1","object":"chat.completion","created":1,"model":"test-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`), nil
		default:
			return responseWithBody(http.StatusOK, hdr, `{}`), nil
		}
	})}

	h, store, _, cfg := newTestHarnessConfig(t, nil, func(c *config.Config) {
		c.Quotas.AccountDailyTokens = 1000
		c.Quotas.WalletFreeTier.MinEthBalanceWei = "0"
		c.Limits.MaxTokensPerRequest = 50
		c.Retry503.Enabled = false
	}, WithHTTPClient(client), WithNow(func() time.Time { return time.Unix(0, nowNano.Load()).UTC() }))
	if _, ok := New(cfg, store, nil).parsedMinEthBalanceWei(); ok {
		t.Fatal("MinEthBalanceWei=0 enabled probe")
	}

	_, _, wP := loginNewEVM(t, h)
	for _, tc := range []struct{ b, q string }{
		{`{"paid":"0.000000","available":"5.000000"}`, "prepaid"},
		{`{"paid":"0.990000","available":"0.990000"}`, "prepaid"},
		{`{"paid":"1.000000","available":"1.000000"}`, "default"},
	} {
		balBody.Store(tc.b)
		checkBalance(t, h, wP.APIKey)
		assertQuota(t, store, wP.AccountID, tc.q, "bal")
	}
	nowNano.Add(int64(6 * time.Second))
	if rec := postChat(t, h, wP.APIKey, `{"model":"test-model","max_tokens":20,"messages":[{"role":"user","content":"hi"}]}`, map[string]string{"X-Request-ID": "00000000-0000-4000-8000-000000000701"}); rec.Code != http.StatusOK || !sawFreeChat.Load() {
		t.Fatalf("chat=%d free=%v", rec.Code, sawFreeChat.Load())
	}
	_, _, wF := loginNewEVM(t, h)
	for _, b := range []string{`{"paid":"5.000000","stripe_dispute_frozen":true}`, `{"paid":"5.000000","stripe_clawback_owed_usd":"0.01"}`} {
		balBody.Store(b)
		checkBalance(t, h, wF.APIKey)
		assertQuota(t, store, wF.AccountID, "prepaid", "frozen")
	}
	checkBalance(t, h, wP.APIKey)
	assertQuota(t, store, wP.AccountID, "prepaid", "clawback")

	prRec := doWalletJSON(t, h, http.MethodPost, "/v1/balance/account", "", "")
	var prC struct {
		AccountID string `json:"account_id"`
		APIKey    string `json:"api_key"`
	}
	if prRec.Code != http.StatusCreated || json.Unmarshal(prRec.Body.Bytes(), &prC) != nil || prC.APIKey == "" {
		t.Fatalf("prepaid=%d", prRec.Code)
	}
	ctx := context.Background()
	_ = store.CreateAccount(ctx, storage.Account{AccountID: "acct_ghd", Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "default", CreatedAt: fixedNow()})
	_ = store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_ghd", Provider: "github", ProviderUserID: "gh1", CreatedAt: fixedNow()})
	ghKey, ghRec, _ := auth.NewKeyManager(cfg.Auth.KeyPrefix, cfg.Auth.KeyHash, cfg.Auth.KeyHashSecret).Generate("acct_ghd")
	_ = store.CreateAPIKey(ctx, ghRec)
	balBody.Store(`{"paid":"10.000000","available":"10.000000"}`)
	for _, pair := range [][2]string{{prC.AccountID, prC.APIKey}, {"acct_ghd", ghKey}} {
		checkBalance(t, h, pair[1])
		assertQuota(t, store, pair[0], "prepaid", "non_wallet")
	}

	_, _, wD := loginNewEVM(t, h)
	balBody.Store(`{"paid":"2.000000","available":"2.000000"}`)
	for _, tc := range []struct{ st, tx, q string }{{"pending", strings.Repeat("ab", 32), "prepaid"}, {"credited", strings.Repeat("cd", 32), "default"}} {
		depTxBody.Store(`{"status":"` + tc.st + `"}`)
		if rec := doWalletJSON(t, h, http.MethodPost, "/v1/balance/deposit-tx", wD.APIKey, `{"tx_hash":"0x`+tc.tx+`"}`); rec.Code != http.StatusOK {
			t.Fatalf("deposit-tx=%d", rec.Code)
		}
		assertQuota(t, store, wD.AccountID, tc.q, tc.st)
	}
	_, _, wT := loginNewEVM(t, h)
	topReq := httptest.NewRequest(http.MethodPost, "/v1/balance/topup?amount=2", nil)
	topReq.Header.Set("Authorization", "Bearer "+wT.APIKey)
	topReq.Header.Set("PAYMENT-SIGNATURE", "signed")
	if rec := httptest.NewRecorder(); func() int { h.ServeHTTP(rec, topReq); return rec.Code }() != http.StatusOK {
		t.Fatal("topup")
	}
	assertQuota(t, store, wT.AccountID, "default", "topup")
	_, _, wPr := loginNewEVM(t, h)
	if !New(cfg, store, nil, WithHTTPClient(client)).probePrepaidBalanceAndNote(ctx, wPr.AccountID) {
		t.Fatal("probe")
	}
	assertQuota(t, store, wPr.AccountID, "default", "probe")

	// An account freeze (operator or fraud warning) ends the free tier while
	// it lasts; a release gives it back. A dispute during it stays permanent.
	const paidOK, paidFrozen = `{"paid":"5.000000","available":"5.000000"}`, `{"paid":"5.000000","available":"0.000000","account_frozen":true}`
	for _, tc := range []struct{ b, q string }{
		{paidOK, "default"}, {paidFrozen, "prepaid"}, {paidFrozen, "prepaid"}, {paidOK, "default"},
	} {
		balBody.Store(tc.b)
		checkBalance(t, h, wPr.APIKey)
		assertQuota(t, store, wPr.AccountID, tc.q, "freeze "+tc.b)
	}

	// Stripe webhook refund vs dispute revocation & persistent dispute block.
	postHook := func(srvH http.Handler, resp string) {
		t.Helper()
		hookBody.Store(resp)
		req := httptest.NewRequest(http.MethodPost, "/v1/webhooks/stripe", strings.NewReader(`{"id":"evt"}`))
		req.Header.Set("Stripe-Signature", "t=1,v1=abc")
		rec := httptest.NewRecorder()
		srvH.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "account_id") || strings.Contains(rec.Body.String(), "free_tier") {
			t.Fatalf("webhook=%d %s", rec.Code, rec.Body.String())
		}
	}
	balBody.Store(`{"paid":"0.000000","available":"0.000000"}`)
	postHook(h, `{"received":true,"account_id":"`+wT.AccountID+`","recheck_free_tier":true}`)
	assertQuota(t, store, wT.AccountID, "prepaid", "refund_revokes_dep")
	balBody.Store(paidFrozen)
	postHook(h, `{"received":true,"account_id":"`+wPr.AccountID+`","recheck_free_tier":true}`)
	assertQuota(t, store, wPr.AccountID, "prepaid", "fraud_warning_revokes")
	balBody.Store(paidOK)
	checkBalance(t, h, wPr.APIKey)
	assertQuota(t, store, wPr.AccountID, "default", "release_restores")
	for _, b := range []string{`{"paid":"5.000000","available":"0.000000","account_frozen":true,"stripe_dispute_frozen":true}`, paidOK} {
		balBody.Store(b)
		checkBalance(t, h, wPr.APIKey)
		assertQuota(t, store, wPr.AccountID, "prepaid", "dispute_during_freeze_is_permanent")
	}
	balBody.Store(`{"paid":"0.000000","available":"0.000000"}`)
	hRPC, storeR, _, _ := newTestHarnessConfig(t, nil, func(c *config.Config) {
		c.Quotas.AccountDailyTokens = 1000
		c.Quotas.WalletFreeTier.EthMainnetRPCURL = rpcOK.URL
	}, WithHTTPClient(client), WithNow(fixedNow))
	privC, addrC, wChain := loginNewEVM(t, hRPC)
	postHook(hRPC, `{"received":true,"account_id":"`+wChain.AccountID+`","recheck_free_tier":true}`)
	assertQuota(t, storeR, wChain.AccountID, "default", "refund_keeps_onchain")
	// On-chain proof does not lift a freeze at sign-in, nor when the balance is
	// unreadable; it works again after the release.
	balBody.Store(paidFrozen)
	postHook(hRPC, `{"received":true,"account_id":"`+wChain.AccountID+`","recheck_free_tier":true}`)
	for _, tc := range []struct {
		body   string
		status int32
		want   string
	}{
		{paidFrozen, http.StatusOK, "prepaid"},
		{paidOK, http.StatusServiceUnavailable, "prepaid"},
		{`{"paid":"0.000000","available":"0.000000"}`, http.StatusOK, "default"},
	} {
		balBody.Store(tc.body)
		balStatus.Store(tc.status)
		if re := loginEVM(t, hRPC, privC, addrC); re.QuotaClass != tc.want {
			t.Fatalf("sign-in with balance %d %s: %+v want %s", tc.status, tc.body, re, tc.want)
		}
	}
	postHook(hRPC, `{"received":true,"account_id":"`+wChain.AccountID+`","revoke_free_tier":true}`)
	assertQuota(t, storeR, wChain.AccountID, "prepaid", "dispute_revokes")
	balBody.Store(`{"paid":"5.000000","available":"5.000000"}`)
	checkBalance(t, hRPC, wChain.APIKey)
	assertQuota(t, storeR, wChain.AccountID, "prepaid", "dispute_blocks_option_b")
	if re := loginEVM(t, hRPC, privC, addrC); re.QuotaClass != "prepaid" {
		t.Fatalf("dispute_blocks_option_a: %+v", re)
	}

	// 409 tx_already_credited for another account's tx while caller has $0 balance must NOT set prepaidMarker or unlock free tier;
	// non-credited 409 conflict does NOT probe or unlock even when funded; real owner's 409 tx_already_credited unlocks.
	_, _, wConflict := loginNewEVM(t, h)
	depTxStatus.Store(http.StatusConflict)
	balBody.Store(`{"paid":"0.000000","available":"0.000000"}`)
	depTxBody.Store(`{"error":{"type":"invalid_request_error","code":"tx_already_credited"}}`)
	if rec := doWalletJSON(t, h, http.MethodPost, "/v1/balance/deposit-tx", wConflict.APIKey, `{"tx_hash":"0x`+strings.Repeat("ed", 32)+`"}`); rec.Code != http.StatusConflict {
		t.Fatalf("deposit-tx zero-balance conflict = %d", rec.Code)
	}
	assertQuota(t, store, wConflict.AccountID, "prepaid", "conflict_zero_balance")
	if New(cfg, store, nil).allowanceActive(ctx, wConflict.AccountID, prepaidMarker) {
		t.Fatal("409 tx_already_credited at $0 balance must not set prepaidMarker")
	}

	balBody.Store(`{"paid":"2.000000","available":"2.000000"}`)
	depTxBody.Store(`{"error":{"type":"invalid_request_error","code":"tx_already_used"}}`)
	if rec := doWalletJSON(t, h, http.MethodPost, "/v1/balance/deposit-tx", wConflict.APIKey, `{"tx_hash":"0x`+strings.Repeat("ee", 32)+`"}`); rec.Code != http.StatusConflict {
		t.Fatalf("deposit-tx non-credited conflict = %d", rec.Code)
	}
	assertQuota(t, store, wConflict.AccountID, "prepaid", "conflict_non_credited")

	depTxBody.Store(`{"error":{"type":"invalid_request_error","code":"tx_already_credited"}}`)
	if rec := doWalletJSON(t, h, http.MethodPost, "/v1/balance/deposit-tx", wConflict.APIKey, `{"tx_hash":"0x`+strings.Repeat("ef", 32)+`"}`); rec.Code != http.StatusConflict {
		t.Fatalf("deposit-tx already_credited conflict = %d", rec.Code)
	}
	assertQuota(t, store, wConflict.AccountID, "default", "conflict_already_credited")
	depTxStatus.Store(http.StatusOK)

	// reserveAllowanceOnly syncs background-reconciled HD deposits for wallet accounts
	// with an active prepaidMarker under a 30s per-account cooldown.
	_, _, wSync := loginNewEVM(t, h)
	balBody.Store(`{"paid":"0.000000","available":"0.000000"}`)
	if rec := doWalletJSON(t, h, http.MethodPost, "/v1/balance/deposit-intent", wSync.APIKey, `{"mode":"address"}`); rec.Code != http.StatusOK {
		t.Fatalf("deposit-intent=%d", rec.Code)
	}
	callsBefore := balCalls.Load()
	sawFreeChat.Store(false)
	_ = postChat(t, h, wSync.APIKey, `{"model":"test-model","max_tokens":20,"messages":[{"role":"user","content":"hi"}]}`, map[string]string{"X-Request-ID": "00000000-0000-4000-8000-000000000702"})
	assertQuota(t, store, wSync.AccountID, "prepaid", "sync_unfunded")
	if balCalls.Load() != callsBefore+1 || sawFreeChat.Load() {
		t.Fatalf("expected 1 allowance-sync balance probe while prepaid: calls=%d want=%d free=%v", balCalls.Load(), callsBefore+1, sawFreeChat.Load())
	}

	// Simulate background HD deposit arriving; within 30s cooldown no second probe occurs.
	balBody.Store(`{"paid":"2.000000","available":"2.000000"}`)
	nowNano.Add(int64(10 * time.Second))
	_ = postChat(t, h, wSync.APIKey, `{"model":"test-model","max_tokens":20,"messages":[{"role":"user","content":"hi"}]}`, map[string]string{"X-Request-ID": "00000000-0000-4000-8000-000000000703"})
	assertQuota(t, store, wSync.AccountID, "prepaid", "sync_cooldown_active")
	if balCalls.Load() != callsBefore+1 || sawFreeChat.Load() {
		t.Fatalf("expected 30s cooldown to suppress probe at +10s: calls=%d want=%d free=%v", balCalls.Load(), callsBefore+1, sawFreeChat.Load())
	}

	// After 30s cooldown elapses, next chat request syncs prepaid balance and unlocks default free tier.
	nowNano.Add(int64(25 * time.Second))
	_ = postChat(t, h, wSync.APIKey, `{"model":"test-model","max_tokens":20,"messages":[{"role":"user","content":"hi"}]}`, map[string]string{"X-Request-ID": "00000000-0000-4000-8000-000000000704"})
	assertQuota(t, store, wSync.AccountID, "default", "sync_unlocked")
	if balCalls.Load() != callsBefore+2 {
		t.Fatalf("expected sync probe after 30s cooldown: calls=%d want=%d", balCalls.Load(), callsBefore+2)
	}
	if rec := postChat(t, h, wSync.APIKey, `{"model":"test-model","max_tokens":20,"messages":[{"role":"user","content":"hi"}]}`, map[string]string{"X-Request-ID": "00000000-0000-4000-8000-000000000705"}); rec.Code != http.StatusOK || !sawFreeChat.Load() {
		t.Fatalf("expected free-tier chat after unlock: code=%d free=%v", rec.Code, sawFreeChat.Load())
	}

	// maybeSyncPrepaidWalletFreeTier must NOT be suppressed by a 5s prepaidZeroProbe recorded 1s earlier.
	_, _, wSyncBypass := loginNewEVM(t, h)
	balBody.Store(`{"paid":"2.000000","available":"2.000000"}`)
	srv := New(cfg, store, nil, WithHTTPClient(client), WithNow(func() time.Time { return time.Unix(0, nowNano.Load()).UTC() }))
	srv.recordPrepaidZeroProbe(wSyncBypass.AccountID, time.Unix(0, nowNano.Load()).UTC())
	nowNano.Add(int64(time.Second))
	srv.maybeSyncPrepaidWalletFreeTier(ctx, wSyncBypass.AccountID)
	assertQuota(t, store, wSyncBypass.AccountID, "default", "sync_bypasses_zero_probe")

	// pruneCooldownMap deletes expired entries first and, if still at/above maxEntries, evicts oldest to 3/4 capacity.
	baseT := fixedNow()
	m := map[string]time.Time{
		"expired": baseT.Add(-time.Minute),
		"old1":    baseT.Add(-5 * time.Second),
		"old2":    baseT.Add(-4 * time.Second),
		"old3":    baseT.Add(-3 * time.Second),
		"keep1":   baseT.Add(-2 * time.Second),
		"keep2":   baseT.Add(-1 * time.Second),
		"keep3":   baseT,
		"keep4":   baseT.Add(time.Second),
	}
	pruneCooldownMap(m, baseT.Add(2*time.Second), 30*time.Second, 8)
	if _, ok := m["expired"]; ok || len(m) != 7 {
		t.Fatalf("expected expired entry deleted cleanly leaving len=7, got len=%d (%+v)", len(m), m)
	}
	m["keep5"] = baseT.Add(2 * time.Second) // reaches maxEntries=8 with all entries live
	pruneCooldownMap(m, baseT.Add(3*time.Second), 30*time.Second, 8)
	if len(m) != 6 { // max(8*3/4, 1) == 6 -> evicts oldest ("old1", "old2")
		t.Fatalf("expected amortized prune to 6 entries, got len=%d (%+v)", len(m), m)
	}
	if _, ok := m["old1"]; ok {
		t.Fatalf("expected oldest entry evicted, got %+v", m)
	}
	if _, ok := m["keep5"]; !ok {
		t.Fatalf("expected freshest entry retained, got %+v", m)
	}

	// probePrepaidBalanceAndNote backs off for 5s on coordinator HTTP error to avoid error storms.
	_, _, wErr := loginNewEVM(t, h)
	balStatus.Store(http.StatusInternalServerError)
	errCallsBefore := balCalls.Load()
	if srv.probePrepaidBalanceAndNote(ctx, wErr.AccountID) {
		t.Fatal("expected false on 500 balance error")
	}
	if srv.probePrepaidBalanceAndNote(ctx, wErr.AccountID) {
		t.Fatal("expected false during 5s error backoff")
	}
	if balCalls.Load() != errCallsBefore+1 {
		t.Fatalf("expected 5s error backoff to suppress immediate retry, got %d HTTP calls", balCalls.Load()-errCallsBefore)
	}
	balStatus.Store(http.StatusOK)

	// 5 concurrent probePrepaidBalanceAndNote calls coalesce to 1 upstream request and all return true.
	_, _, wCoalesce := loginNewEVM(t, h)
	balBody.Store(`{"paid":"2.000000","available":"2.000000"}`)
	gate := make(chan struct{})
	entered := make(chan struct{}, 1)
	slowClient := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/internal/prepaid/balance" {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-gate
		}
		return client.Transport.RoundTrip(r)
	})}
	slowSrv := New(cfg, store, nil, WithHTTPClient(slowClient), WithNow(func() time.Time { return time.Unix(0, nowNano.Load()).UTC() }))
	cBefore := balCalls.Load()
	var wg sync.WaitGroup
	var trueCount atomic.Int32
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if slowSrv.probePrepaidBalanceAndNote(ctx, wCoalesce.AccountID) {
				trueCount.Add(1)
			}
		}()
	}
	<-entered
	time.Sleep(5 * time.Millisecond)
	close(gate)
	wg.Wait()
	if trueCount.Load() != 5 || balCalls.Load()-cBefore != 1 {
		t.Fatalf("expected 5 true results from 1 coalesced HTTP probe, got trues=%d calls=%d", trueCount.Load(), balCalls.Load()-cBefore)
	}
}
