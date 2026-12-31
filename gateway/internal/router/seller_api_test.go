package router

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/sellermarket"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
)

const (
	sellerAPIWallet = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
	sellerAPIOther  = "0xfB6916095ca1df60bB79Ce92cE3Ea74c37c5d359"
	sellerAPIKey    = "sk-provider-test-0123456789"
)

type sellerAPIEnv struct {
	h        http.Handler
	srv      *Server
	console  string // GitHub-linked console key
	plain    string // account key without a GitHub identity
	sm       *SellerMarket
	smPath   string // seller store SQLite file
	mu       sync.Mutex
	wallet   string           // Coordinator-bound wallet
	accounts []map[string]any // GET accounts rows
	summary  map[string]any   // extra summary fields
	ledger   []map[string]any // ledger request bodies, by path suffix in "path"
	freeze   map[string]int   // scripted freeze status by seller (403 = partner)
	probes   atomic.Int32     // provider calls
	provider string
	model    string
}

func newSellerAPIEnv(t *testing.T, enabled bool) *sellerAPIEnv {
	t.Helper()
	return newSellerAPIEnvGitHub(t, enabled, "777")
}

// newSellerAPIEnvGitHub signs GitHub OAuth flows in as githubID ("777" is
// the console account's identity).
func newSellerAPIEnvGitHub(t *testing.T, enabled bool, githubID string) *sellerAPIEnv {
	t.Helper()
	return newSellerAPIEnvConfig(t, enabled, githubID, nil)
}

// newSellerAPIEnvConfig is newSellerAPIEnvGitHub with an extra config edit
// applied after the router backend test config.
func newSellerAPIEnvConfig(t *testing.T, enabled bool, githubID string, extra func(*config.Config), extraOpts ...Option) *sellerAPIEnv {
	t.Helper()
	e := &sellerAPIEnv{}
	prov := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.probes.Add(1)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		switch r.Header.Get("Authorization") {
		case "Bearer " + sellerNoQuotaKey:
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":{"message":"You exceeded your current quota","type":"insufficient_quota","code":"insufficient_quota"}}`))
			return
		case "Bearer " + sellerNoCreditKey:
			w.WriteHeader(http.StatusPaymentRequired)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+sellerAPIKey && r.Header.Get("x-api-key") != sellerAPIKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"model": body["model"], "choices": []any{map[string]any{"message": map[string]any{"content": "ok"}}}})
	}))
	t.Cleanup(prov.Close)
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		e.mu.Lock()
		defer e.mu.Unlock()
		body["path"] = r.URL.Path
		e.ledger = append(e.ledger, body)
		acct, _ := body["seller_account_id"].(string)
		var wallet any
		if e.wallet != "" {
			wallet = map[string]any{"seller_account_id": acct, "payout_address": e.wallet}
		}
		switch r.URL.Path {
		case sellermarket.LedgerPathWallet:
			e.wallet, _ = body["payout_address"].(string)
			writeJSON(w, http.StatusOK, map[string]any{"seller_account_id": acct, "payout_address": e.wallet})
		case sellermarket.LedgerPathSummary:
			sum := map[string]any{"seller_account_id": acct, "wallet": wallet, "available_credits": 2_500_000, "paid_credits": 1_000_000, "min_payout_credits": 1_000_000,
				"recent_earnings": []any{map[string]any{"earning_id": 7, "offer_id": "off_x", "seller_account_id": acct, "amount_credits": 160, "created_at_utc": time.Now().UTC().Format(time.RFC3339)}}}
			for k, v := range e.summary {
				sum[k] = v
			}
			writeJSON(w, http.StatusOK, sum)
		case sellermarket.LedgerPathAccounts:
			writeJSON(w, http.StatusOK, map[string]any{"accounts": e.accounts})
		case sellermarket.LedgerPathPayouts:
			writeJSON(w, http.StatusOK, map[string]any{"payouts": []any{map[string]any{"payout_id": "sp_1", "seller_account_id": acct, "amount_credits": 1_000_000, "status": "paid", "tx_hash": "0xabc"}}})
		case sellermarket.LedgerPathFreeze:
			switch e.freeze[acct] {
			case http.StatusForbidden:
				writeError(w, http.StatusForbidden, "permission_error", "seller_freeze_operator_only", "partner")
			case http.StatusConflict:
				writeError(w, http.StatusConflict, "invalid_request_error", "seller_void_case_conflict", "conflict")
			case http.StatusServiceUnavailable:
				writeError(w, http.StatusServiceUnavailable, "server_error", "seller_accounts_unavailable", "not seeded")
			default:
				writeJSON(w, http.StatusOK, map[string]any{"seller_account_id": acct, "frozen": true})
			}
		case sellermarket.LedgerPathWithdraw:
			writeJSON(w, http.StatusOK, map[string]any{"payout_id": "sp_2", "seller_account_id": acct, "amount_credits": 2_500_000, "status": "queued", "payout_address": e.wallet})
		case sellermarket.LedgerPathConvertCredits:
			amt := int64(1_000_000)
			if v, ok := body["amount_credits"].(float64); ok && v > 0 {
				amt = int64(v)
			}
			idem, _ := body["idempotency_key"].(string)
			writeJSON(w, http.StatusOK, map[string]any{
				"conversion_id": "scv_test1", "seller_account_id": acct, "amount_credits": amt,
				"promo_grant_id": "seller_conv:scv_test1", "idempotency_key": idem, "created_at_utc": "2026-12-16T12:00:00Z",
			})
		default:
			if strings.HasPrefix(r.URL.Path, "/internal/prepaid/key-budgets/") && r.Method == http.MethodGet {
				writeJSON(w, http.StatusNotFound, map[string]any{})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	t.Cleanup(coord.Close)

	opts := []Option{func(s *Server) { e.srv = s }}
	if enabled {
		ctx := context.Background()
		e.smPath = filepath.Join(t.TempDir(), "seller.db")
		store, err := sellermarket.OpenStore(ctx, e.smPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		kek := make([]byte, 32)
		_, _ = rand.Read(kek)
		vault, err := sellermarket.NewVault(kek)
		if err != nil {
			t.Fatal(err)
		}
		target, _ := url.Parse(prov.URL)
		client := &http.Client{Transport: &sellerRewriteTransport{target: target}}
		prober, err := sellermarket.NewProber(client)
		if err != nil {
			t.Fatal(err)
		}
		ledger, err := sellermarket.NewLedgerClient(coord.URL, func() string { return "svc" }, nil)
		if err != nil {
			t.Fatal(err)
		}
		e.sm = &SellerMarket{Store: store, Vault: vault, Prober: prober, Ledger: ledger, Client: client,
			Book: sellermarket.NewOrderBook(store, vault, ledger, 0)}
		opts = append(opts, WithSellerMarket(e.sm))
	}
	opts = append(opts, extraOpts...)
	h, gw, _, cfg := newTestHarnessConfig(t, fakeOAuth{identity: auth.OAuthIdentity{ProviderUserID: githubID, Scopes: []string{"read:user"}}}, func(c *config.Config) {
		testRouterBackendConfig(coord.URL, prov.URL)(c)
		if extra != nil {
			extra(c)
		}
	}, opts...)
	e.h = h
	if e.sm != nil {
		wctx, stop := context.WithCancel(context.Background())
		t.Cleanup(stop)
		e.srv.StartSellerReportWorker(wctx, e.sm)
	}
	e.console = createAccountAndKey(t, gw, cfg, "acct_seller_console")
	if err := gw.AddAccountIdentity(context.Background(), storage.AccountIdentity{AccountID: "acct_seller_console", Provider: "github", ProviderUserID: "777", CreatedAt: fixedNow()}); err != nil {
		t.Fatal(err)
	}
	e.plain = createAccountAndKey(t, gw, cfg, "acct_seller_plain")
	return e
}

func (e *sellerAPIEnv) do(t *testing.T, method, path, key string, body any) (int, map[string]any) {
	t.Helper()
	return e.doWith(t, method, path, key, nil, body)
}

func (e *sellerAPIEnv) doWith(t *testing.T, method, path, key string, hdr map[string]string, body any) (int, map[string]any) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = strings.NewReader(string(raw))
	}
	req := httptest.NewRequest(method, path, rd)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if strings.Contains(rec.Body.String(), sellerAPIKey) {
		t.Fatalf("%s %s echoed the provider key: %s", method, path, rec.Body.String())
	}
	return rec.Code, out
}

func errCode(out map[string]any) string {
	e, _ := out["error"].(map[string]any)
	c, _ := e["code"].(string)
	return c
}

// signedChallenge signs a fresh seller challenge with priv; bindConsoleWallet
// then binds it the way the Console does (POST /payout-wallet).
func (e *sellerAPIEnv) signedChallenge(t *testing.T, priv *secp256k1.PrivateKey) (addr, nonce, sig string) {
	t.Helper()
	addr, _ = signRouterEVMMessage(t, priv, "address")
	status, ch := e.do(t, http.MethodPost, "/v1/seller/auth/challenge", "", map[string]any{"address": addr})
	if status != http.StatusOK {
		t.Fatalf("challenge: %d %v", status, ch)
	}
	_, sig = signRouterEVMMessage(t, priv, ch["message"].(string))
	return addr, ch["nonce"].(string), sig
}

func (e *sellerAPIEnv) bindConsoleWallet(t *testing.T) string {
	t.Helper()
	priv, _ := secp256k1.GeneratePrivateKey()
	addr, nonce, sig := e.signedChallenge(t, priv)
	if status, out := e.doWith(t, http.MethodPost, "/v1/seller/payout-wallet", e.console, e.bindTicket(t), map[string]any{"payout_address": addr, "nonce": nonce, "signature": sig}); status != http.StatusOK || out["payout_address"] != addr {
		t.Fatalf("signed wallet bind: %d %v", status, out)
	}
	return addr
}

// bindTicket is the fresh GitHub sign-in proof the seller_bind OAuth callback returns.
func (e *sellerAPIEnv) bindTicket(t *testing.T) map[string]string {
	t.Helper()
	ticket, err := e.sm.Store.IssueBindTicket(context.Background(), "acct_seller_console", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{SellerBindTicketHeader: ticket}
}

func (e *sellerAPIEnv) boundWallet() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.wallet
}

// pickProvider selects a live provider that sells a catalog model.
func (e *sellerAPIEnv) pickProvider(t *testing.T) {
	t.Helper()
	status, out := e.do(t, http.MethodGet, "/v1/seller/providers", "", nil)
	if raw, _ := json.Marshal(out); status != http.StatusOK || strings.Contains(string(raw), "upstream") {
		t.Fatalf("providers (public, no upstream ids): %d %s", status, raw)
	}
	for _, p := range out["providers"].([]any) {
		pm := p.(map[string]any)
		models, _ := pm["supported_models"].([]any)
		if pm["live_routing_supported"] == true && pm["requires_region"] != true && len(models) > 0 {
			e.provider, e.model = pm["id"].(string), models[0].(map[string]any)["model_id"].(string)
			return
		}
	}
	t.Fatal("no live provider sells a catalog model")
}

func TestSellerAPIDisabledAnswersUnavailable(t *testing.T) {
	e := newSellerAPIEnv(t, false)
	if status, out := e.do(t, http.MethodGet, "/v1/seller/providers", "", nil); status != http.StatusServiceUnavailable || errCode(out) != "seller_marketplace_unavailable" {
		t.Fatalf("disabled marketplace: %d %v", status, out)
	}
}

const (
	sellerNoQuotaKey  = "sk-test-no-quota-000000"
	sellerNoCreditKey = "sk-test-no-credit-000000"
)

// An out-of-quota account surfaces as provider_quota_exhausted on discover
// and create, never as no_servable_models or a rate limit.
func TestSellerProbeQuotaExhausted(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	e.pickProvider(t)
	for _, key := range []string{sellerNoQuotaKey, sellerNoCreditKey} {
		status, out := e.do(t, http.MethodPost, "/v1/seller/discover", e.console, map[string]any{"provider_id": e.provider, "api_key": key, "models": []string{e.model}})
		if status != http.StatusBadRequest || errCode(out) != "provider_quota_exhausted" {
			t.Fatalf("discover %s: %d %v", key, status, out)
		}
	}
	e.bindConsoleWallet(t)
	bulk := map[string]any{
		"provider_id": e.provider, "api_key": sellerNoQuotaKey, "models": []string{e.model},
		"ack_provider_terms": true, "ack_persists_state": true,
		"pricing_mode": "cost_multiplier", "cost_multiplier": 0.65,
	}
	status, out := e.do(t, http.MethodPost, "/v1/seller/offers/bulk", e.console, bulk)
	if raw, _ := json.Marshal(out); status == http.StatusCreated || !strings.Contains(string(raw), "provider_quota_exhausted") {
		t.Fatalf("create with an out-of-quota key: %d %s", status, raw)
	}
}

func TestSellerAPIConsoleOfferLifecycle(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	e.pickProvider(t)
	bulk := map[string]any{
		"provider_id": e.provider, "api_key": sellerAPIKey, "ack_provider_terms": true, "ack_persists_state": true, "models": []string{e.model},
		"pricing_mode": "cost_multiplier", "cost_multiplier": 0.65, "cap_daily_usd": 12.5,
	}
	status, out := e.do(t, http.MethodPost, "/v1/seller/discover", e.console, map[string]any{"provider_id": e.provider, "api_key": sellerAPIKey, "models": []string{e.model}})
	models, _ := out["models"].([]any)
	if raw, _ := json.Marshal(out); status != http.StatusOK || out["key_last4"] != "6789" || strings.Contains(string(raw), "upstream") ||
		len(models) != 1 || models[0].(map[string]any)["check"].(map[string]any)["ok"] != true {
		t.Fatalf("discover (no upstream ids): %d %s", status, raw)
	}
	if status, out = e.do(t, http.MethodPost, "/v1/seller/offers/bulk", e.console, bulk); status != http.StatusPreconditionFailed || errCode(out) != "seller_payout_wallet_required" {
		t.Fatalf("offer before a signed wallet bind: %d %v", status, out)
	}
	wallet := e.bindConsoleWallet(t)
	probes := e.probes.Load()
	status, out = e.do(t, http.MethodPost, "/v1/seller/offers/bulk", e.console, bulk)
	offers, _ := out["offers"].([]any)
	if status != http.StatusCreated || len(offers) != 1 {
		t.Fatalf("bulk create: %d %v", status, out)
	}
	if e.probes.Load() != probes {
		t.Fatal("create right after discover must reuse the passing live check")
	}
	o := offers[0].(map[string]any)
	if o["cost_multiplier"] != 0.65 || o["cap_daily_usd"] != 12.5 || o["payout_address"] != wallet || o["upstream_model"] != nil || o["seller_account_id"] != "acct_seller_console" {
		t.Fatalf("offer view: %v", o)
	}
	id := o["id"].(string)
	if status, out = e.do(t, http.MethodGet, "/v1/seller/offers", e.console, nil); status != http.StatusOK || out["payout_address"] != wallet {
		t.Fatalf("list: %d %v", status, out)
	}
	if status, out = e.do(t, http.MethodPost, "/v1/seller/offers/"+id+"/check-again", e.console, nil); status != http.StatusBadRequest {
		t.Fatalf("check-again must not reset a live offer's health: %d %v", status, out)
	}
	retire := func(o *sellermarket.Offer, _ int, _ time.Time) (string, time.Duration) {
		o.Status = sellermarket.OfferStatusChronicFailure
		return sellermarket.HealthEventRetired, time.Hour
	}
	if _, err := e.sm.Store.RecordOfferFailureTx(context.Background(), id, 503, "upstream_5xx", "x", time.Now().UTC(), retire); err != nil {
		t.Fatal(err)
	}
	status, out = e.do(t, http.MethodPost, "/v1/seller/offers/"+id+"/check-again", e.console, nil)
	if raw, _ := json.Marshal(out); status != http.StatusOK || out["offer"].(map[string]any)["status"] != "active" || strings.Contains(string(raw), "upstream") {
		t.Fatalf("check-again restores a retired offer without upstream ids: %d %s", status, raw)
	}
	if status, out = e.do(t, http.MethodPatch, "/v1/seller/offers/"+id, e.console, map[string]any{"status": "inactive"}); status != http.StatusOK || out["status"] != "inactive" {
		t.Fatalf("pause: %d %v", status, out)
	}
	if status, _ = e.do(t, http.MethodPatch, "/v1/seller/offers/"+id, e.plain, map[string]any{"status": "active"}); status != http.StatusForbidden {
		t.Fatalf("non-GitHub account patched an offer: %d", status)
	}
	if status, out = e.do(t, http.MethodDelete, "/v1/seller/offers/"+id, e.console, nil); status != http.StatusOK || out["deleted"] != true {
		t.Fatalf("delete: %d %v", status, out)
	}
	if status, out = e.do(t, http.MethodGet, "/v1/seller/earnings", e.console, nil); status != http.StatusOK || out["available_usdc"] != 2.5 || out["today_cap_usd"] != 0.0 || out["today_cap_unlimited"] != false || out["today_earned_partial"] != false || out["recent_requests"] != 1.0 {
		t.Fatalf("earnings: %d %v", status, out)
	}
	if status, out = e.do(t, http.MethodGet, "/v1/seller/payouts", e.console, nil); status != http.StatusOK || out["min_payout_usdc"] != 1.0 || len(out["history"].([]any)) != 1 {
		t.Fatalf("payouts: %d %v", status, out)
	}
	if status, out = e.do(t, http.MethodPost, "/v1/seller/payouts/withdraw", e.console, map[string]any{}); status != http.StatusBadRequest || errCode(out) != "invalid_payout_address" {
		t.Fatalf("withdraw without a pinned destination: %d %v", status, out)
	}
	if status, out = e.do(t, http.MethodPost, "/v1/seller/payouts/withdraw", e.console, map[string]any{"mode": "self_submit", "payout_address": wallet}); status != http.StatusBadRequest {
		t.Fatalf("unsupported payout mode: %d %v", status, out)
	}
	if status, out = e.do(t, http.MethodPost, "/v1/seller/payouts/withdraw", e.console, map[string]any{"amount_credits": 0, "payout_address": wallet}); status != http.StatusBadRequest {
		t.Fatalf("zero withdraw must not mean withdraw everything: %d %v", status, out)
	}
	if status, _ = e.do(t, http.MethodPost, "/v1/seller/payouts/withdraw", e.console, map[string]any{"mode": "sponsored", "payout_address": wallet, "amount_credits": 2_010_000}); status != http.StatusOK {
		t.Fatalf("withdraw: %d", status)
	}
	e.mu.Lock()
	last := e.ledger[len(e.ledger)-1]
	e.mu.Unlock()
	if last["path"] != sellermarket.LedgerPathWithdraw || last["expected_payout_address"] != wallet || last["mode"] != "sponsored" || last["amount_credits"] != 2_010_000.0 {
		t.Fatalf("withdraw must pin payout_address as expected_payout_address with the exact amount: %v", last)
	}
}

func TestSellerAPIRejectsNonSellerCredentials(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	cases := []struct {
		key, code string
		status    int
	}{
		{"", "missing_bearer_token", http.StatusUnauthorized},
		{"ml_seller_" + strings.Repeat("a", 40), "invalid_seller_key", http.StatusUnauthorized},
		{e.plain, "seller_console_auth_required", http.StatusForbidden},
	}
	for _, tc := range cases {
		if status, out := e.do(t, http.MethodGet, "/v1/seller/offers", tc.key, nil); status != tc.status || errCode(out) != tc.code {
			t.Fatalf("key %.12q: %d %v", tc.key, status, out)
		}
	}
}

func TestSellerAPIPayoutAddressIsPinned(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	e.pickProvider(t)
	e.wallet = sellerAPIWallet
	status, out := e.do(t, http.MethodPost, "/v1/seller/offers", e.console, map[string]any{"provider_id": e.provider, "api_key": sellerAPIKey, "ack_provider_terms": true, "ack_persists_state": true, "model": e.model, "discount_percent": 50, "payout_address": sellerAPIOther})
	if status != http.StatusForbidden || errCode(out) != "payout_address_mismatch" {
		t.Fatalf("offer with another payout address: %d %v", status, out)
	}
	if status, out = e.do(t, http.MethodPost, "/v1/seller/payout-wallet", e.console, map[string]any{"payout_address": sellerAPIOther}); status != http.StatusConflict || errCode(out) != "payout_wallet_locked" {
		t.Fatalf("a bound wallet must not move: %d %v", status, out)
	}
	if status, out = e.do(t, http.MethodPost, "/v1/seller/payouts/withdraw", e.console, map[string]any{"payout_address": sellerAPIWallet, "expected_payout_address": sellerAPIOther}); status != http.StatusBadRequest {
		t.Fatalf("conflicting withdraw addresses: %d %v", status, out)
	}
	// A wallet-signed seller pays out only to its own wallet, and nobody may
	// claim another SIWE seller's wallet.
	ctx := context.Background()
	if _, status, code, _ := checkPayoutAddress(ctx, e.sm, sellerAuth{AccountID: "seller_wallet_x", Wallet: sellerAPIWallet}, sellerAPIOther); status != http.StatusForbidden || code != "payout_address_mismatch" {
		t.Fatalf("SIWE seller paid to another wallet: %d %s", status, code)
	}
	canonical, _ := sellermarket.ValidateBaseAddress(sellerAPIOther)
	owner := sellermarket.SellerAccountIDForWallet(canonical)
	if _, err := e.sm.Store.SaveSellerAPIKey(ctx, sellermarket.SellerAPIKey{ID: "sk_1", SellerAccount: owner, WalletAddress: canonical, KeyPrefix: "ml_seller_x", KeyHash: "h", Status: "active", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, status, _, _ := checkPayoutAddress(ctx, e.sm, sellerAuth{AccountID: "acct_seller_console"}, sellerAPIOther); status != http.StatusForbidden {
		t.Fatalf("console seller claimed a SIWE seller's wallet: %d", status)
	}
}

func TestSellerAPIConsoleWalletBindNeedsSignature(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	priv, _ := secp256k1.GeneratePrivateKey()
	own, ownNonce, ownSig := e.signedChallenge(t, priv)
	signed := map[string]any{"payout_address": own, "nonce": ownNonce, "signature": ownSig}
	for _, hdr := range []map[string]string{nil, {SellerBindTicketHeader: "msbt_bogus"}} {
		if status, out := e.doWith(t, http.MethodPost, "/v1/seller/payout-wallet", e.console, hdr, signed); status != http.StatusUnauthorized || errCode(out) != "seller_fresh_signin_required" {
			t.Fatalf("bind without a fresh GitHub sign-in: %d %v", status, out)
		}
	}
	ticket := e.bindTicket(t)
	if status, out := e.doWith(t, http.MethodPost, "/v1/seller/payout-wallet", e.console, ticket, map[string]any{"payout_address": sellerAPIWallet}); status != http.StatusBadRequest || errCode(out) != "payout_wallet_signature_required" {
		t.Fatalf("unsigned bind: %d %v", status, out)
	}
	other, _ := secp256k1.GeneratePrivateKey()
	_, nonce, sig := e.signedChallenge(t, other)
	if status, out := e.doWith(t, http.MethodPost, "/v1/seller/payout-wallet", e.console, ticket, map[string]any{"payout_address": sellerAPIWallet, "nonce": nonce, "signature": sig}); status != http.StatusUnauthorized {
		t.Fatalf("another wallet's signature bound an address: %d %v", status, out)
	}
	if e.boundWallet() != "" {
		t.Fatal("no wallet may be bound without its signature")
	}
	// Failed checks keep the ticket; a successful bind spends it.
	if status, out := e.doWith(t, http.MethodPost, "/v1/seller/payout-wallet", e.console, ticket, signed); status != http.StatusOK || out["payout_address"] != own {
		t.Fatalf("signed bind with a fresh sign-in: %d %v", status, out)
	}
	if err := e.sm.Store.CheckBindTicket(context.Background(), ticket[SellerBindTicketHeader], "acct_seller_console", time.Now().UTC()); err == nil {
		t.Fatal("a bind ticket must be single use")
	}
	addr := own
	if status, _ := e.do(t, http.MethodPost, "/v1/seller/payout-wallet", e.console, map[string]any{"payout_address": addr}); status != http.StatusOK {
		t.Fatalf("re-sending the bound wallet must be idempotent: %d", status)
	}
}

func TestSellerAPIWalletKeyMintBindsOwnWallet(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	e.pickProvider(t)
	priv, _ := secp256k1.GeneratePrivateKey()
	addr, nonce, sig := e.signedChallenge(t, priv)
	status, out := e.do(t, http.MethodPost, "/v1/seller/auth/keys", "", map[string]any{"address": addr, "nonce": nonce, "signature": sig})
	key, _ := out["api_key"].(string)
	if status != http.StatusCreated || !strings.HasPrefix(key, "ml_seller_") || out["payout_wallet_bound"] != true || e.boundWallet() != addr {
		t.Fatalf("mint: %d %v", status, out)
	}
	if status, out = e.do(t, http.MethodPost, "/v1/seller/payout-wallet", key, map[string]any{"payout_address": sellerAPIOther}); status != http.StatusConflict {
		t.Fatalf("wallet key moved its payouts: %d %v", status, out)
	}
	if status, out = e.do(t, http.MethodPost, "/v1/seller/offers", key, map[string]any{"provider_id": e.provider, "api_key": sellerAPIKey, "ack_provider_terms": true, "ack_persists_state": true, "model": e.model, "discount_percent": 50}); status != http.StatusCreated || out["payout_address"] != addr {
		t.Fatalf("wallet key offer: %d %v", status, out)
	}
	if status, out = e.do(t, http.MethodPost, "/v1/chat/completions", key, map[string]any{"model": e.model}); status != http.StatusForbidden || errCode(out) != "seller_key_not_for_inference" {
		t.Fatalf("seller key on a buyer route: %d %v", status, out)
	}
}

// A Console session key expires, and its bearer can revoke it on Sign out;
// a revoked key stops working everywhere and other keys keep working.
func TestSellerAPIRevokeCurrentKey(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	e.pickProvider(t)
	priv, _ := secp256k1.GeneratePrivateKey()
	mint := func(body map[string]any) (string, map[string]any) {
		addr, nonce, sig := e.signedChallenge(t, priv)
		body["address"], body["nonce"], body["signature"] = addr, nonce, sig
		status, out := e.do(t, http.MethodPost, "/v1/seller/auth/keys", "", body)
		key, _ := out["api_key"].(string)
		if status != http.StatusCreated || key == "" {
			t.Fatalf("mint %v: %d %v", body, status, out)
		}
		return key, out
	}
	console, out := mint(map[string]any{"label": "Malibu Console"})
	if exp, _ := out["expires_at"].(string); exp == "" {
		t.Fatalf("a Console key must carry expires_at: %v", out)
	}
	flagged, out := mint(map[string]any{"label": "my tab", "session": true})
	if out["expires_at"] == nil {
		t.Fatalf("session: true must give a session key: %v", out)
	}
	cli, out := mint(map[string]any{"label": "agent"})
	if _, has := out["expires_at"]; has {
		t.Fatalf("a CLI key must not expire: %v", out)
	}
	const path = "/v1/seller/auth/keys/current"
	// Only an ml_seller_ bearer can use the route.
	for _, bearer := range []string{"", e.console, "ml_seller_" + strings.Repeat("0", 64)} {
		if status, out := e.do(t, http.MethodDelete, path, bearer, nil); status != http.StatusUnauthorized || errCode(out) != "invalid_seller_key" {
			t.Fatalf("revoke with bearer %q: %d %v", bearer, status, out)
		}
	}
	if status, _ := e.do(t, http.MethodPost, path, console, nil); status != http.StatusMethodNotAllowed {
		t.Fatalf("POST on the revoke route: %d", status)
	}
	if status, out := e.do(t, http.MethodDelete, path, console, nil); status != http.StatusOK || out["revoked"] != true {
		t.Fatalf("revoke: %d %v", status, out)
	}
	if status, out := e.do(t, http.MethodGet, "/v1/seller/offers", console, nil); status != http.StatusUnauthorized || errCode(out) != "invalid_seller_key" {
		t.Fatalf("a revoked key still authenticates: %d %v", status, out)
	}
	if status, _ := e.do(t, http.MethodDelete, path, console, nil); status != http.StatusUnauthorized {
		t.Fatalf("revoking twice: %d", status)
	}
	for _, k := range []string{flagged, cli} {
		if status, out := e.do(t, http.MethodGet, "/v1/seller/offers", k, nil); status != http.StatusOK {
			t.Fatalf("revoking one key touched another: %d %v", status, out)
		}
	}
	// Sign out still works while the marketplace kill switch is on.
	e.srv.mu.Lock()
	e.srv.cfg.KillSwitch.SellerMarketplaceOff = true
	e.srv.mu.Unlock()
	if status, out := e.do(t, http.MethodGet, "/v1/seller/offers", cli, nil); status != http.StatusServiceUnavailable {
		t.Fatalf("seller routes must be off under the kill switch: %d %v", status, out)
	}
	if status, out := e.do(t, http.MethodDelete, path, cli, nil); status != http.StatusOK || out["revoked"] != true {
		t.Fatalf("revoke under the kill switch: %d %v", status, out)
	}
	e.srv.mu.Lock()
	e.srv.cfg.KillSwitch.SellerMarketplaceOff = false
	e.srv.mu.Unlock()
	// Past the session lifetime a session key is refused on every seller
	// route and cannot be revoked; it is already dead.
	base := time.Now().UTC()
	e.srv.now = func() time.Time { return base.Add(sellermarket.SellerSessionKeyTTL + time.Minute) }
	if status, out := e.do(t, http.MethodGet, "/v1/seller/offers", flagged, nil); status != http.StatusUnauthorized || errCode(out) != "invalid_seller_key" {
		t.Fatalf("an expired session key still authenticates: %d %v", status, out)
	}
	if status, _ := e.do(t, http.MethodDelete, path, flagged, nil); status != http.StatusUnauthorized {
		t.Fatalf("revoking an expired key: %d", status)
	}
}

func TestSellerAPILedgerDownFailsClosed(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	e.pickProvider(t)
	e.sm.Ledger = nil
	if status, out := e.do(t, http.MethodPost, "/v1/seller/payout-wallet", e.console, map[string]any{"payout_address": sellerAPIWallet}); status != http.StatusServiceUnavailable || errCode(out) != "seller_ledger_unavailable" {
		t.Fatalf("wallet bind with the ledger down: %d %v", status, out)
	}
	if status, out := e.do(t, http.MethodPost, "/v1/seller/offers", e.console, map[string]any{"provider_id": e.provider, "api_key": sellerAPIKey, "ack_provider_terms": true, "ack_persists_state": true, "model": e.model, "discount_percent": 50}); status != http.StatusServiceUnavailable {
		t.Fatalf("offer listed with no ledger to pay it: %d %v", status, out)
	}
	for _, tc := range []struct {
		method, path string
		body         any
	}{{http.MethodGet, "/v1/seller/earnings", nil}, {http.MethodGet, "/v1/seller/payouts", nil}, {http.MethodPost, "/v1/seller/payouts/withdraw", map[string]any{"payout_address": sellerAPIWallet}}} {
		if status, out := e.do(t, tc.method, tc.path, e.console, tc.body); status != http.StatusServiceUnavailable || errCode(out) != "seller_ledger_unavailable" {
			t.Fatalf("%s with the ledger down: %d %v", tc.path, status, out)
		}
	}
}

func TestSellerProbeBudgetIsPerSellerAndIP(t *testing.T) {
	sm := &SellerMarket{}
	now := time.Now()
	if !sm.allowProbe("a", "ip1", sellerMaxProbesPerMinute, now) || sm.allowProbe("a", "ip2", 1, now) || sm.allowProbe("b", "ip1", 1, now) {
		t.Fatal("probe budget must bind per seller and per IP")
	}
	if !sm.allowProbe("a", "ip1", 1, now.Add(61*time.Second)) {
		t.Fatal("probe budget must slide after a minute")
	}
	if sm.allowProbe("c", "ip3", sellerMaxProbesPerMinute+1, now) {
		t.Fatal("a single request may not exceed the budget")
	}
	for i := 0; len(sm.probeHits) < sellerMaxProbeRateEntries; i++ {
		sm.allowProbe(fmt.Sprint("s", i), fmt.Sprint("i", i), 1, now)
	}
	if sm.allowProbe("a", "ip1", 1, now) || sm.allowProbe("fresh", "ipf", 1, now) {
		t.Fatal("a full table must keep budgets, not forget them")
	}
	if !sm.allowProbe("fresh", "ipf", 1, now.Add(61*time.Second)) {
		t.Fatal("expired entries must make room")
	}
}

func TestSellerSIWEErrorsSplitClientFromStore(t *testing.T) {
	for err, want := range map[error]int{
		sellermarket.ErrInvalidSIWESignature:                     http.StatusUnauthorized,
		fmt.Errorf("wrap: %w", sellermarket.ErrChallengeExpired): http.StatusUnauthorized,
		sellermarket.ErrChallengeUsed:                            http.StatusUnauthorized,
		fmt.Errorf("database is locked"):                         http.StatusServiceUnavailable,
	} {
		rec := httptest.NewRecorder()
		writeSIWEError(rec, err)
		if rec.Code != want {
			t.Fatalf("%v: got %d, want %d", err, rec.Code, want)
		}
	}
}

func TestSellerWithdrawIsRateLimited(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	e.wallet = sellerAPIWallet
	body := map[string]any{"payout_address": sellerAPIWallet}
	for i := 0; i < sellerMaxWithdrawsPerMinute; i++ {
		if status, out := e.do(t, http.MethodPost, "/v1/seller/payouts/withdraw", e.console, body); status != http.StatusOK {
			t.Fatalf("withdraw %d: %d %v", i, status, out)
		}
	}
	if status, out := e.do(t, http.MethodPost, "/v1/seller/payouts/withdraw", e.console, body); status != http.StatusTooManyRequests || errCode(out) != "seller_withdraw_rate_limited" {
		t.Fatalf("withdraw past the per-minute limit: %d %v", status, out)
	}
}

// sellerBindOAuth runs /auth/github/start?action=seller_bind and its callback
// and returns the callback redirect.
func sellerBindOAuth(t *testing.T, h http.Handler) *url.URL {
	t.Helper()
	return sellerBindOAuthTo(t, h, testReturnTo)
}

func sellerBindOAuthTo(t *testing.T, h http.Handler, returnTo string) *url.URL {
	t.Helper()
	return oauthActionTo(t, h, "seller_bind", returnTo)
}

func oauthActionTo(t *testing.T, h http.Handler, action, returnTo string) *url.URL {
	t.Helper()
	start := httptest.NewRecorder()
	h.ServeHTTP(start, httptest.NewRequest(http.MethodGet, "/auth/github/start?action="+action+"&return_to="+url.QueryEscape(returnTo)+
		"&redirect_uri="+url.QueryEscape("https://api.malibu.tech/auth/github/callback"), nil))
	loc, err := url.Parse(start.Header().Get("Location"))
	if start.Code != http.StatusFound || err != nil {
		t.Fatalf("seller_bind start: %d %s", start.Code, start.Body.String())
	}
	cbReq := httptest.NewRequest(http.MethodGet, "/auth/github/callback?code=ok&state="+url.QueryEscape(loc.Query().Get("state")), nil)
	for _, c := range start.Result().Cookies() {
		cbReq.AddCookie(c)
	}
	cb := httptest.NewRecorder()
	h.ServeHTTP(cb, cbReq)
	out, err := url.Parse(cb.Header().Get("Location"))
	if cb.Code != http.StatusFound || err != nil {
		t.Fatalf("seller_bind callback: %d %s", cb.Code, cb.Body.String())
	}
	if out.Query().Get("error") == "" && (cb.Header().Get("Referrer-Policy") != "no-referrer" || !strings.Contains(cb.Header().Get("Cache-Control"), "no-store")) {
		t.Fatalf("secret-bearing redirect headers: %v", cb.Header())
	}
	return out
}

func fragmentTicket(u *url.URL) string {
	v, _ := url.ParseQuery(u.Fragment)
	return v.Get("seller_bind")
}

func TestSellerBindOAuthIssuesFreshSignInTicket(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	back := sellerBindOAuth(t, e.h)
	ticket := fragmentTicket(back)
	if !strings.HasPrefix(ticket, sellermarket.SellerBindTicketPrefix) || back.RawQuery != "" {
		t.Fatalf("seller_bind callback for an existing account must return only a ticket: %s", back)
	}
	priv, _ := secp256k1.GeneratePrivateKey()
	addr, nonce, sig := e.signedChallenge(t, priv)
	body := map[string]any{"payout_address": addr, "nonce": nonce, "signature": sig}
	if status, out := e.doWith(t, http.MethodPost, "/v1/seller/payout-wallet", e.console, map[string]string{SellerBindTicketHeader: ticket}, body); status != http.StatusOK || out["payout_address"] != addr {
		t.Fatalf("bind with the OAuth ticket: %d %v", status, out)
	}
	if second := fragmentTicket(sellerBindOAuth(t, e.h)); second == "" || second == ticket {
		t.Fatalf("each seller_bind sign-in must mint a new ticket: %q", second)
	}
}

func TestSellerBindTicketHeaderIsCORSAllowed(t *testing.T) {
	if !strings.Contains(corsAllowedHeaders, SellerBindTicketHeader) {
		t.Fatal("a browser client may send the bind ticket cross-origin")
	}
}

func TestSellerBindOAuthNeedsMarketplace(t *testing.T) {
	e := newSellerAPIEnv(t, false)
	if back := sellerBindOAuth(t, e.h); back.Query().Get("error") != "seller_marketplace_unavailable" || fragmentTicket(back) != "" {
		t.Fatalf("seller_bind with the marketplace off: %s", back)
	}
	// A brand-new GitHub user still gets the first key.
	n := newSellerAPIEnvGitHub(t, false, "999")
	if back := sellerBindOAuth(t, n.h); back.Query().Get("handoff") == "" || back.Query().Get("seller_bind_error") != "seller_marketplace_unavailable" || back.Query().Get("error") != "" {
		t.Fatalf("new account with the marketplace off: %s", back)
	}
}

func TestSellerBindOAuthNewAccountGetsKeyAndTicket(t *testing.T) {
	e := newSellerAPIEnvGitHub(t, true, "888")
	back := sellerBindOAuth(t, e.h)
	ticket := fragmentTicket(back)
	if back.Query().Get("handoff") == "" || !strings.HasPrefix(ticket, sellermarket.SellerBindTicketPrefix) || back.Query().Get("seller_bind") != "" {
		t.Fatalf("new account seller_bind callback: %s", back)
	}
}

func TestSellerBindOAuthDropsPresetReturnParams(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	back := sellerBindOAuthTo(t, e.h, testReturnTo+"?keep=1&handoff=evil&seller_bind=evil&error=evil#seller_bind=evil")
	if back.Query().Get("keep") != "1" || back.Query().Get("handoff") != "" || back.Query().Get("seller_bind") != "" || back.Query().Get("error") != "" ||
		fragmentTicket(back) == "evil" || !strings.HasPrefix(fragmentTicket(back), sellermarket.SellerBindTicketPrefix) {
		t.Fatalf("preset return_to params survived: %s", back)
	}
}

// A key-issuing Console sign-in (action=mint, or a new account) also carries
// a best-effort seller bind ticket, so a new seller signs in with GitHub once.
func TestMintSignInCarriesSellerBindTicket(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	back := oauthActionTo(t, e.h, "mint", testReturnTo)
	ticket := fragmentTicket(back)
	if back.Query().Get("handoff") == "" || !strings.HasPrefix(ticket, sellermarket.SellerBindTicketPrefix) || back.Query().Get("seller_bind") != "" {
		t.Fatalf("mint sign-in with the marketplace on: %s", back)
	}
	priv, _ := secp256k1.GeneratePrivateKey()
	addr, nonce, sig := e.signedChallenge(t, priv)
	body := map[string]any{"payout_address": addr, "nonce": nonce, "signature": sig}
	if status, out := e.doWith(t, http.MethodPost, "/v1/seller/payout-wallet", e.console, map[string]string{SellerBindTicketHeader: ticket}, body); status != http.StatusOK || out["payout_address"] != addr {
		t.Fatalf("bind with the mint sign-in ticket: %d %v", status, out)
	}
	// A plain sign-in by a new GitHub user gets one too.
	n := newSellerAPIEnvGitHub(t, true, "555")
	if back := oauthActionTo(t, n.h, "", testReturnTo); back.Query().Get("handoff") == "" || !strings.HasPrefix(fragmentTicket(back), sellermarket.SellerBindTicketPrefix) {
		t.Fatalf("new-account sign-in with the marketplace on: %s", back)
	}
}

func TestMintSignInWithoutMarketplaceHasNoTicket(t *testing.T) {
	e := newSellerAPIEnv(t, false)
	if back := oauthActionTo(t, e.h, "mint", testReturnTo); back.Query().Get("handoff") == "" || back.Fragment != "" || back.Query().Get("error") != "" {
		t.Fatalf("mint sign-in with the marketplace off: %s", back)
	}
	p := newSellerAPIEnv(t, true)
	p.srv.mu.Lock()
	p.srv.cfg.KillSwitch.SellerMarketplaceOff = true
	p.srv.mu.Unlock()
	if back := oauthActionTo(t, p.h, "mint", testReturnTo); back.Query().Get("handoff") == "" || back.Fragment != "" {
		t.Fatalf("mint sign-in with the marketplace paused: %s", back)
	}
}

func TestMintSignInKeepsPresetReturnFragment(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	back := oauthActionTo(t, e.h, "mint", testReturnTo+"#/auth/callback?a=%2F")
	if back.Query().Get("handoff") == "" || back.EscapedFragment() != "/auth/callback?a=%2F" || fragmentTicket(back) != "" {
		t.Fatalf("mint sign-in must keep a hash-routed return_to: %s", back)
	}
}

func TestMintSignInTicketFailureDoesNotBlockLogin(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	_ = e.sm.Store.Close()
	if back := oauthActionTo(t, e.h, "mint", testReturnTo); back.Query().Get("handoff") == "" || back.Fragment != "" || back.Query().Get("error") != "" {
		t.Fatalf("mint sign-in with a failing ticket store: %s", back)
	}
}

// A seller store held by another writer (busy, not failed) must not hold up
// the sign-in past optionalSellerBindTimeout; the store's own busy timeout
// is 5 s.
func TestMintSignInLockedTicketStoreDoesNotStallLogin(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	db, err := sql.Open("sqlite", e.smPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(context.Background(), `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		_ = conn.Close()
	})
	start := time.Now()
	back := oauthActionTo(t, e.h, "mint", testReturnTo)
	if elapsed := time.Since(start); elapsed < optionalSellerBindTimeout || elapsed > optionalSellerBindTimeout+2*time.Second {
		t.Fatalf("mint sign-in with a locked ticket store took %s; want about %s", elapsed, optionalSellerBindTimeout)
	}
	if back.Query().Get("handoff") == "" || back.Fragment != "" || back.Query().Get("error") != "" {
		t.Fatalf("mint sign-in with a locked ticket store: %s", back)
	}
}

func TestSellerWalletBoundMessageEscapes(t *testing.T) {
	m := sellerWalletBoundMessage("a@example.com", "0xAbC<b>", time.Date(2026, 12, 14, 9, 30, 0, 0, time.UTC))
	if strings.Contains(m.HTML, "<b>") || !strings.Contains(m.Text, "0xAbC<b>") || !strings.Contains(m.Text, "2026-12-14 09:30 UTC") || m.To != "a@example.com" {
		t.Fatalf("notice: %+v", m)
	}
}

func TestOAuthReturnTargetFragments(t *testing.T) {
	for in, want := range map[string]string{
		"https://x.test/cb#/auth/callback?a=%2F": "https://x.test/cb#/auth/callback?a=%2F",
		"https://x.test/cb#seller_bind=evil":     "https://x.test/cb",
		"https://x.test/cb#a=1&handoff=evil":     "https://x.test/cb",
	} {
		u, _, err := returnTarget(in)
		if err != nil || u.String() != want {
			t.Fatalf("returnTarget(%q) = %v, %v; want %q", in, u, err, want)
		}
	}
}

// SPEC-056-R006 self-serve switch: while closed, a non-partner may read and
// pause but not discover, list, re-check or resume (including whitespace-padded
// status values); a partner may.
func TestSellerAPISelfServeClosedLimitsListingToPartners(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	e.sm.PartnersOnly = true
	e.sm.Book.SetAccountPolicy(sellermarket.AccountPolicy{Source: e.sm.Ledger})
	e.pickProvider(t)
	if _, out := e.do(t, http.MethodGet, "/v1/seller/providers", "", nil); out["self_serve"] != false {
		t.Fatalf("providers must report self_serve=false: %v", out)
	}
	discover := map[string]any{"provider_id": e.provider, "api_key": sellerAPIKey, "models": []string{e.model}}
	bulk := map[string]any{"provider_id": e.provider, "api_key": sellerAPIKey, "ack_provider_terms": true, "ack_persists_state": true, "models": []string{e.model}, "pricing_mode": "cost_multiplier", "cost_multiplier": 0.6}
	closed := func(method, path string, body any) {
		t.Helper()
		if status, out := e.do(t, method, path, e.console, body); status != http.StatusForbidden || errCode(out) != "seller_self_serve_closed" {
			t.Fatalf("%s %s while self-serve is closed: %d %v", method, path, status, out)
		}
	}
	probes := e.probes.Load()
	closed(http.MethodPost, "/v1/seller/discover", discover)
	closed(http.MethodPost, "/v1/seller/offers/bulk", bulk)
	closed(http.MethodPost, "/v1/seller/offers", bulk)
	closed(http.MethodPost, "/v1/seller/offers/off_x/check-again", nil)
	if status, out := e.do(t, http.MethodPost, "/v1/seller/offers/off_x/restore", e.console, nil); status != http.StatusNotFound || errCode(out) != "offer_not_found" {
		t.Fatalf("unexpected /restore action response: %d %v", status, out)
	}
	closed(http.MethodPatch, "/v1/seller/offers/off_x", map[string]any{"status": "active"})
	closed(http.MethodPatch, "/v1/seller/offers/off_x", map[string]any{"status": " active "})
	closed(http.MethodPatch, "/v1/seller/offers/off_x", map[string]any{"status": "\tactive\n"})
	if e.probes.Load() != probes {
		t.Fatal("a refused request spent a provider probe")
	}
	if status, out := e.do(t, http.MethodGet, "/v1/seller/offers", e.console, nil); status != http.StatusOK {
		t.Fatalf("list stays open: %d %v", status, out)
	}
	if status, out := e.do(t, http.MethodPatch, "/v1/seller/offers/off_x", e.console, map[string]any{"status": "inactive"}); errCode(out) == "seller_self_serve_closed" {
		t.Fatalf("pause must not be refused by the switch: %d %v", status, out)
	}
	if status, out := e.do(t, http.MethodGet, "/v1/seller/earnings", e.console, nil); status != http.StatusOK {
		t.Fatalf("earnings stay open: %d %v", status, out)
	}

	e.setTrack(t, "acct_seller_console", sellermarket.SellerTrackPartner)
	if status, out := e.do(t, http.MethodPost, "/v1/seller/discover", e.console, discover); status != http.StatusOK {
		t.Fatalf("partner discover: %d %v", status, out)
	}
	e.bindConsoleWallet(t)
	status, created := e.do(t, http.MethodPost, "/v1/seller/offers/bulk", e.console, bulk)
	if status != http.StatusCreated {
		t.Fatalf("partner create: %d %v", status, created)
	}
	offers, _ := created["offers"].([]any)
	offerID, _ := offers[0].(map[string]any)["id"].(string)
	if status, out := e.do(t, http.MethodPatch, "/v1/seller/offers/"+offerID, e.console, map[string]any{"status": "inactive"}); status != http.StatusOK {
		t.Fatalf("partner pause: %d %v", status, out)
	}

	// Removing partner access blocks resuming (including whitespace-padded
	// " active "), while pausing and non-status edits stay open.
	e.setTrack(t, "acct_seller_console", sellermarket.SellerTrackOpen)
	closed(http.MethodPatch, "/v1/seller/offers/"+offerID, map[string]any{"status": " active "})
	closed(http.MethodPatch, "/v1/seller/offers/"+offerID, map[string]any{"status": "\tactive\n"})
	if stored, err := e.sm.Store.GetOffer(context.Background(), offerID); err != nil || stored.Status != sellermarket.OfferStatusInactive {
		t.Fatalf("offer must stay inactive after refused resume: %+v err=%v", stored, err)
	}
	if status, out := e.do(t, http.MethodPatch, "/v1/seller/offers/"+offerID, e.console, map[string]any{"status": " inactive "}); status != http.StatusOK {
		t.Fatalf("non-partner pause with whitespace: %d %v", status, out)
	}
	if status, out := e.do(t, http.MethodPatch, "/v1/seller/offers/"+offerID, e.console, map[string]any{"cap_daily_usd": 5.0}); status != http.StatusOK {
		t.Fatalf("non-partner cap edit: %d %v", status, out)
	}
	e.setTrack(t, "acct_seller_console", sellermarket.SellerTrackPartner)
	if status, out := e.do(t, http.MethodPatch, "/v1/seller/offers/"+offerID, e.console, map[string]any{"status": " active "}); status != http.StatusOK || out["status"] != sellermarket.OfferStatusActive {
		t.Fatalf("partner resume with whitespace: %d %v", status, out)
	}
}

// setTrack puts one ledger account on track and reloads the order book.
func (e *sellerAPIEnv) setTrack(t *testing.T, account, track string) {
	t.Helper()
	e.mu.Lock()
	row := map[string]any{"seller_account_id": account, "track": track, "trust_level": nil, "frozen": false}
	if track == sellermarket.SellerTrackOpen {
		row["trust_level"] = sellermarket.SellerLevelNew
	}
	e.accounts = []map[string]any{row}
	e.mu.Unlock()
	if err := e.sm.Book.Reload(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestSellerAPIProvidersReportsSelfServeOpen(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	if _, out := e.do(t, http.MethodGet, "/v1/seller/providers", "", nil); out["self_serve"] != true {
		t.Fatalf("providers must report self_serve=true: %v", out)
	}
}

// SPEC-056-R007 visibility: offers carry track, trust level and the
// effective cap.
func TestSellerAPIStandingVisibility(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	e.sm.Book.SetAccountPolicy(sellermarket.AccountPolicy{Source: e.sm.Ledger, SelfServe: true, Ceiling: func(level string) int64 {
		if level == sellermarket.SellerLevelNew {
			return 25 * sellermarket.CreditsPerUSD
		}
		return 0
	}})
	e.pickProvider(t)
	e.bindConsoleWallet(t)
	body := map[string]any{"provider_id": e.provider, "api_key": sellerAPIKey, "ack_provider_terms": true, "ack_persists_state": true, "models": []string{e.model}, "pricing_mode": "cost_multiplier", "cost_multiplier": 0.6, "cap_daily_usd": 40.0}
	if status, out := e.do(t, http.MethodPost, "/v1/seller/offers/bulk", e.console, body); status != http.StatusCreated {
		t.Fatalf("create: %d %v", status, out)
	}
	e.setTrack(t, "acct_seller_console", sellermarket.SellerTrackOpen)
	_, out := e.do(t, http.MethodGet, "/v1/seller/offers", e.console, nil)
	offers, _ := out["offers"].([]any)
	if len(offers) != 1 {
		t.Fatalf("offers: %v", out)
	}
	o := offers[0].(map[string]any)
	if o["track"] != "open" || o["trust_level"] != "new" || o["effective_cap_usd"] != 25.0 {
		t.Fatalf("open offer standing: %v", o)
	}
	e.setTrack(t, "acct_seller_console", sellermarket.SellerTrackPartner)
	_, out = e.do(t, http.MethodGet, "/v1/seller/offers", e.console, nil)
	o = out["offers"].([]any)[0].(map[string]any)
	if o["track"] != "partner" || o["trust_level"] != nil || o["effective_cap_usd"] != 40.0 {
		t.Fatalf("partner offer standing: %v", o)
	}
}

// SPEC-056-R009 visibility: earnings and payouts report frozen with a fixed
// code and never the operator's free-text reason; earnings carry the R007
// hold window and next maturity.
func TestSellerAPIFrozenVisibility(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	const secret = "operator note: suspected stolen key"
	e.mu.Lock()
	e.summary = map[string]any{"frozen": true, "frozen_reason": secret, "track": "open", "trust_level": "new", "hold_window_hours": 72, "next_mature_at_utc": "2026-12-18T00:00:00Z"}
	e.mu.Unlock()
	for _, path := range []string{"/v1/seller/earnings", "/v1/seller/payouts"} {
		status, raw := e.do(t, http.MethodGet, path, e.console, nil)
		enc, _ := json.Marshal(raw)
		if status != http.StatusOK || raw["frozen"] != true || raw["frozen_code"] != "seller_frozen" || strings.Contains(string(enc), "suspected") || strings.Contains(string(enc), "frozen_reason") {
			t.Fatalf("%s frozen view: %d %s", path, status, enc)
		}
	}
	if _, raw := e.do(t, http.MethodGet, "/v1/seller/earnings", e.console, nil); raw["hold_window_hours"] != 72.0 || raw["next_mature_at_utc"] != "2026-12-18T00:00:00Z" || raw["trust_level"] != "new" {
		t.Fatalf("earnings standing: %v", raw)
	}
	e.mu.Lock()
	e.summary = nil
	e.mu.Unlock()
	if _, raw := e.do(t, http.MethodGet, "/v1/seller/payouts", e.console, nil); raw["frozen"] != false || raw["frozen_code"] != nil {
		t.Fatalf("unfrozen payouts view: %v", raw)
	}
}

// SPEC-056 R008 operator deny list: operator bearer only; an imported key is
// refused on discover and create with 403 credential_reported, its offers
// cannot be reactivated, and removal needs a reason.
func TestSellerDenyListRoutes(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	e.pickProvider(t)
	e.bindConsoleWallet(t)
	body := map[string]any{"provider_id": e.provider, "api_key": sellerAPIKey, "ack_provider_terms": true, "ack_persists_state": true, "models": []string{e.model}, "pricing_mode": "cost_multiplier", "cost_multiplier": 0.6}
	status, created := e.do(t, http.MethodPost, "/v1/seller/offers/bulk", e.console, body)
	if status != http.StatusCreated {
		t.Fatalf("create: %d %v", status, created)
	}
	offerID, _ := created["offers"].([]any)[0].(map[string]any)["id"].(string)

	op := e.srv.cfg.Coordinator.OperatorKey
	imp := map[string]any{"api_keys": []string{sellerAPIKey}}
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, "/admin/seller/denylist", imp},
		{http.MethodGet, "/admin/seller/denylist", nil},
		{http.MethodPost, "/admin/seller/denylist/remove", map[string]any{"key_fingerprint": "x", "reason": "y"}},
	} {
		for _, key := range []string{"", e.console} {
			if status, _ := e.do(t, c.method, c.path, key, c.body); status != http.StatusUnauthorized && status != http.StatusForbidden {
				t.Fatalf("%s %s without operator auth: %d", c.method, c.path, status)
			}
		}
	}
	if status, out := e.do(t, http.MethodPost, "/admin/seller/denylist", op, map[string]any{"api_keys": []string{"short"}}); status != http.StatusBadRequest {
		t.Fatalf("bad import: %d %v", status, out)
	}
	status, out := e.do(t, http.MethodPost, "/admin/seller/denylist", op, imp)
	fps, _ := out["key_fingerprints"].([]any)
	if status != http.StatusOK || out["imported"] != 1.0 || out["sellers_stopped"] != 1.0 || out["book_reloaded"] != true || len(fps) != 1 {
		t.Fatalf("import: %d %v", status, out)
	}
	if o, _ := e.sm.Store.GetOffer(context.Background(), offerID); o.Status != sellermarket.OfferStatusReported {
		t.Fatalf("offer status = %s", o.Status)
	}
	discover := map[string]any{"provider_id": e.provider, "api_key": sellerAPIKey, "models": []string{e.model}}
	for path, b := range map[string]any{"/v1/seller/discover": discover, "/v1/seller/offers/bulk": body} {
		if status, out := e.do(t, http.MethodPost, path, e.console, b); status != http.StatusForbidden || errCode(out) != "credential_reported" {
			t.Fatalf("%s with listed key: %d %v", path, status, out)
		}
	}
	if status, out := e.do(t, http.MethodPatch, "/v1/seller/offers/"+offerID, e.console, map[string]any{"status": "active"}); status != http.StatusForbidden || errCode(out) != "credential_reported" {
		t.Fatalf("reactivate: %d %v", status, out)
	}
	if status, out := e.do(t, http.MethodGet, "/admin/seller/denylist", op, nil); status != http.StatusOK || len(out["entries"].([]any)) != 1 {
		t.Fatalf("list: %d %v", status, out)
	}
	if status, _ := e.do(t, http.MethodPost, "/admin/seller/denylist/remove", op, map[string]any{"key_fingerprint": fps[0], "reason": ""}); status != http.StatusBadRequest {
		t.Fatalf("remove without reason: %d", status)
	}
	if status, out := e.do(t, http.MethodPost, "/admin/seller/denylist/remove", op, map[string]any{"key_fingerprint": fps[0], "reason": "rotated"}); status != http.StatusOK {
		t.Fatalf("remove: %d %v", status, out)
	}
	if status, out := e.do(t, http.MethodPost, "/admin/seller/denylist/remove", op, map[string]any{"key_fingerprint": fps[0], "reason": "rotated"}); status != http.StatusNotFound {
		t.Fatalf("second remove: %d %v", status, out)
	}
}

// SPEC-056 R008/R009 report route: no auth, bounded body, 202 whether or
// not the key is listed; a match stops the offers, freezes the open seller
// through the Coordinator and blocks the key on discover and create. The
// operator deny-list routes need the operator bearer.
func TestSellerStolenKeyReportRoute(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	e.pickProvider(t)
	e.bindConsoleWallet(t)
	body := map[string]any{"provider_id": e.provider, "api_key": sellerAPIKey, "ack_provider_terms": true, "ack_persists_state": true, "models": []string{e.model}, "pricing_mode": "cost_multiplier", "cost_multiplier": 0.6}
	status, created := e.do(t, http.MethodPost, "/v1/seller/offers/bulk", e.console, body)
	if status != http.StatusCreated {
		t.Fatalf("create: %d %v", status, created)
	}
	offerID, _ := created["offers"].([]any)[0].(map[string]any)["id"].(string)

	for _, bad := range []any{map[string]any{"provider_id": e.provider}, map[string]any{"provider_id": "nope", "api_key": sellerAPIKey}, map[string]any{"provider_id": e.provider, "api_key": sellerAPIKey, "x": 1}} {
		if status, out := e.do(t, http.MethodPost, "/v1/seller/reports/stolen-key", "", bad); status != http.StatusBadRequest {
			t.Fatalf("bad report %v: %d %v", bad, status, out)
		}
	}
	if status, _ := e.do(t, http.MethodPost, "/v1/seller/reports/stolen-key?api_key=x", "", nil); status != http.StatusBadRequest {
		t.Fatalf("query report: %d", status)
	}
	// An unknown key gets the same answer.
	if status, out := e.do(t, http.MethodPost, "/v1/seller/reports/stolen-key", "", map[string]any{"provider_id": e.provider, "api_key": "sk-provider-other-0123456789"}); status != http.StatusAccepted || out["received"] != true {
		t.Fatalf("unknown key report: %d %v", status, out)
	}
	if status, out := e.do(t, http.MethodPost, "/v1/seller/reports/stolen-key", "", map[string]any{"provider_id": e.provider, "api_key": sellerAPIKey}); status != http.StatusAccepted || out["received"] != true {
		t.Fatalf("report: %d %v", status, out)
	}
	op := e.srv.cfg.Coordinator.OperatorKey
	deadline := time.Now().Add(5 * time.Second)
	var freeze map[string]any
	var cases []any
	for time.Now().Before(deadline) {
		_, out := e.do(t, http.MethodGet, "/admin/seller/reports", op, nil)
		cases, _ = out["cases"].([]any)
		if len(cases) == 1 && cases[0].(map[string]any)["status"] == sellermarket.ReportActionDone {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.mu.Lock()
	for _, b := range e.ledger {
		if b["path"] == sellermarket.LedgerPathFreeze {
			freeze = b
		}
	}
	e.mu.Unlock()
	if freeze == nil || freeze["seller_account_id"] != "acct_seller_console" || freeze["reason"] != sellerReportFreezeReason || !strings.HasPrefix(fmt.Sprint(freeze["case_id"]), "skr_") {
		t.Fatalf("freeze call = %v", freeze)
	}
	if len(cases) != 1 || cases[0].(map[string]any)["status"] != sellermarket.ReportActionDone {
		t.Fatalf("cases = %v", cases)
	}
	if o, _ := e.sm.Store.GetOffer(context.Background(), offerID); o.Status != sellermarket.OfferStatusReported {
		t.Fatalf("offer status = %s", o.Status)
	}
	discover := map[string]any{"provider_id": e.provider, "api_key": sellerAPIKey, "models": []string{e.model}}
	for path, b := range map[string]any{"/v1/seller/discover": discover, "/v1/seller/offers/bulk": body} {
		if status, out := e.do(t, http.MethodPost, path, e.console, b); status != http.StatusForbidden || errCode(out) != "credential_reported" {
			t.Fatalf("%s with reported key: %d %v", path, status, out)
		}
	}
	if status, out := e.do(t, http.MethodPatch, "/v1/seller/offers/"+offerID, e.console, map[string]any{"status": "active"}); status != http.StatusForbidden || errCode(out) != "credential_reported" {
		t.Fatalf("reactivate: %d %v", status, out)
	}

	// Operator routes.
	if status, _ := e.do(t, http.MethodGet, "/admin/seller/reports", e.console, nil); status != http.StatusUnauthorized && status != http.StatusForbidden {
		t.Fatalf("reports without operator auth: %d", status)
	}
	status, out := e.do(t, http.MethodGet, "/admin/seller/reports", op, nil)
	cases, _ = out["cases"].([]any)
	if status != http.StatusOK || len(cases) != 1 || cases[0].(map[string]any)["status"] != sellermarket.ReportActionDone {
		t.Fatalf("reports: %d %v", status, out)
	}
	fp, _ := cases[0].(map[string]any)["key_fingerprint"].(string)
	if status, out := e.do(t, http.MethodPost, "/admin/seller/denylist/remove", op, map[string]any{"key_fingerprint": fp, "reason": "test clear"}); status != http.StatusOK {
		t.Fatalf("remove: %d %v", status, out)
	}
	if status, out := e.do(t, http.MethodPost, "/admin/seller/denylist", op, map[string]any{"api_keys": []string{"sk-leaked-key-0123456789"}}); status != http.StatusOK || out["imported"] != 1.0 {
		t.Fatalf("import: %d %v", status, out)
	}
	if status, out := e.do(t, http.MethodPost, "/v1/seller/discover", e.console, map[string]any{"provider_id": e.provider, "api_key": "sk-leaked-key-0123456789", "models": []string{e.model}}); status != http.StatusForbidden || errCode(out) != "credential_reported" {
		t.Fatalf("discover imported key: %d %v", status, out)
	}

	// Per-IP rate limit.
	limited := false
	for i := 0; i < sellerMaxReportsPerMinute+2; i++ {
		if status, _ := e.do(t, http.MethodPost, "/v1/seller/reports/stolen-key", "", map[string]any{"provider_id": e.provider, "api_key": "sk-provider-other-0123456789"}); status == http.StatusTooManyRequests {
			limited = true
		}
	}
	if !limited {
		t.Fatal("report route not rate limited")
	}
	// Once shutdown drains report work, new reports get 503, not a 202
	// that could be lost.
	e.srv.DrainSellerReports(e.sm, time.Second)
	if status, out := e.doWith(t, http.MethodPost, "/v1/seller/reports/stolen-key", "", map[string]string{"X-Real-IP": "192.0.2.77"}, map[string]any{"provider_id": e.provider, "api_key": "sk-provider-other-0123456789"}); status != http.StatusServiceUnavailable || errCode(out) != "reports_busy" {
		t.Fatalf("report during shutdown: %d %v", status, out)
	}
}

// The report worker: a partner refusal and an imported key need review, a
// failing freeze stays pending and pages an hour after the report.
func TestSellerReportWorkerOutcomes(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	ctx := context.Background()
	st := e.sm.Store
	base := time.Now().UTC()
	e.srv.now = func() time.Time { return base }
	e.freeze = map[string]int{"acct_partner": http.StatusForbidden, "acct_unseeded": http.StatusServiceUnavailable, "acct_conflict": http.StatusConflict}
	mk := func(id, acct, fp string) {
		o := sellermarket.Offer{ID: id, SellerAccountID: acct, ProviderID: "openai", BaseURL: "https://api.openai.com/v1", RouteKind: "openai", Model: "gpt-5.1", UpstreamModel: "gpt-5.1", EncryptedKey: "enc", KeyFingerprint: fp, KeyLast4: "1234",
			PricingMode: sellermarket.PricingModeCostMultiplier, CostMultiplierBps: 5000,
			TermsVersion: sellermarket.SellerTermsVersion, AckProviderTermsAt: base, AckPersistsStateAt: base}
		if _, err := st.CreateOffer(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	mk("off_o", "acct_open", "fp_o")
	mk("off_p", "acct_partner", "fp_p")
	mk("off_u", "acct_unseeded", "fp_u")
	mk("off_i", "acct_imported", "fp_i")
	mk("off_c", "acct_conflict", "fp_c")
	if _, err := st.ImportDenied(ctx, []string{"fp_i"}, base); err != nil {
		t.Fatal(err)
	}
	for _, fp := range []string{"fp_o", "fp_p", "fp_u", "fp_i", "fp_c"} {
		if _, _, err := st.RecordStolenKeyReport(ctx, "openai", fp, "203.0.113.9", base); err != nil {
			t.Fatal(err)
		}
	}
	status := func() map[string]string {
		list, err := st.ListReportActions(ctx, "", 0)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, a := range list {
			out[a.SellerAccountID] = a.Status
		}
		return out
	}
	e.srv.workSellerReports(ctx, e.sm)
	want := map[string]string{"acct_open": sellermarket.ReportActionDone, "acct_partner": sellermarket.ReportActionNeedsReview,
		"acct_unseeded": sellermarket.ReportActionPending, "acct_imported": sellermarket.ReportActionNeedsReview,
		"acct_conflict": sellermarket.ReportActionNeedsReview}
	if got := status(); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("after first pass = %v, want %v", got, want)
	}
	// Not retried within the minute.
	e.srv.workSellerReports(ctx, e.sm)
	list, _ := st.ListReportActions(ctx, sellermarket.ReportActionPending, 0)
	if len(list) != 1 || list[0].Attempts != 1 {
		t.Fatalf("pending = %+v", list)
	}
	// An hour on, the still-failing freeze pages.
	e.srv.now = func() time.Time { return base.Add(sellerReportPageAfter + time.Minute) }
	e.srv.workSellerReports(ctx, e.sm)
	if got := status()["acct_unseeded"]; got != sellermarket.ReportActionNeedsReview {
		t.Fatalf("failing freeze after an hour = %s", got)
	}
}

// The report limiter: per-IP and per-net budgets, and a full table evicts
// instead of locking every new reporter out.
func TestSellerReportLimiter(t *testing.T) {
	var rw reportWorker
	now := time.Now()
	for i := 0; i < sellerMaxReportsPerMinute; i++ {
		if !rw.allow("203.0.113.9", now) {
			t.Fatalf("report %d refused", i)
		}
	}
	if rw.allow("203.0.113.9", now) {
		t.Fatal("per-IP budget not enforced")
	}
	if !rw.allow("203.0.113.9", now.Add(61*time.Second)) {
		t.Fatal("budget not restored after a minute")
	}
	var net reportWorker
	allowed := 0
	for i := 0; i < 40; i++ {
		if net.allow(fmt.Sprintf("198.51.100.%d", i), now) {
			allowed++
		}
	}
	if allowed != sellerMaxReportsPerNetMinute {
		t.Fatalf("per-net budget allowed %d", allowed)
	}
	var flood reportWorker
	for i := 0; i < sellerReportLimiterEntries; i++ {
		flood.allow(fmt.Sprintf("2001:db8:%x::1", i), now)
	}
	if !flood.allow("192.0.2.1", now) {
		t.Fatal("a full table locked out a new reporter")
	}
	if len(flood.hits) > sellerReportLimiterEntries {
		t.Fatalf("table grew to %d", len(flood.hits))
	}
}
