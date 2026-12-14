package router

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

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
	console  string // GitHub-linked console key
	plain    string // account key without a GitHub identity
	sm       *SellerMarket
	mu       sync.Mutex
	wallet   string           // Coordinator-bound wallet
	ledger   []map[string]any // ledger request bodies, by path suffix in "path"
	provider string
	model    string
}

func newSellerAPIEnv(t *testing.T, enabled bool) *sellerAPIEnv {
	t.Helper()
	e := &sellerAPIEnv{}
	prov := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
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
			writeJSON(w, http.StatusOK, map[string]any{"seller_account_id": acct, "wallet": wallet, "available_credits": 2_500_000, "paid_credits": 1_000_000, "min_payout_credits": 1_000_000,
				"recent_earnings": []any{map[string]any{"earning_id": 7, "offer_id": "off_x", "seller_account_id": acct, "amount_credits": 160, "created_at_utc": time.Now().UTC().Format(time.RFC3339)}}})
		case sellermarket.LedgerPathPayouts:
			writeJSON(w, http.StatusOK, map[string]any{"payouts": []any{map[string]any{"payout_id": "sp_1", "seller_account_id": acct, "amount_credits": 1_000_000, "status": "paid", "tx_hash": "0xabc"}}})
		case sellermarket.LedgerPathWithdraw:
			writeJSON(w, http.StatusOK, map[string]any{"payout_id": "sp_2", "seller_account_id": acct, "amount_credits": 2_500_000, "status": "queued", "payout_address": e.wallet})
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	t.Cleanup(coord.Close)

	var opts []Option
	if enabled {
		ctx := context.Background()
		store, err := sellermarket.OpenStore(ctx, filepath.Join(t.TempDir(), "seller.db"))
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
	h, gw, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, testRouterBackendConfig(coord.URL, prov.URL), opts...)
	e.h = h
	e.console = createAccountAndKey(t, gw, cfg, "acct_seller_console")
	if err := gw.AddAccountIdentity(context.Background(), storage.AccountIdentity{AccountID: "acct_seller_console", Provider: "github", ProviderUserID: "777", CreatedAt: fixedNow()}); err != nil {
		t.Fatal(err)
	}
	e.plain = createAccountAndKey(t, gw, cfg, "acct_seller_plain")
	return e
}

func (e *sellerAPIEnv) do(t *testing.T, method, path, key string, body any) (int, map[string]any) {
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
	if status, out := e.do(t, http.MethodPost, "/v1/seller/payout-wallet", e.console, map[string]any{"payout_address": addr, "nonce": nonce, "signature": sig}); status != http.StatusOK || out["payout_address"] != addr {
		t.Fatalf("signed wallet bind: %d %v", status, out)
	}
	return addr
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

func TestSellerAPIConsoleOfferLifecycle(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	e.pickProvider(t)
	bulk := map[string]any{
		"provider_id": e.provider, "api_key": sellerAPIKey, "models": []string{e.model},
		"pricing_mode": "cost_multiplier", "cost_multiplier": 0.85, "cap_daily_usd": 12.5,
	}
	if status, out := e.do(t, http.MethodPost, "/v1/seller/offers/bulk", e.console, bulk); status != http.StatusPreconditionFailed || errCode(out) != "seller_payout_wallet_required" {
		t.Fatalf("offer before a signed wallet bind: %d %v", status, out)
	}
	wallet := e.bindConsoleWallet(t)
	status, out := e.do(t, http.MethodPost, "/v1/seller/offers/bulk", e.console, bulk)
	offers, _ := out["offers"].([]any)
	if status != http.StatusCreated || len(offers) != 1 {
		t.Fatalf("bulk create: %d %v", status, out)
	}
	o := offers[0].(map[string]any)
	if o["cost_multiplier"] != 0.85 || o["cap_daily_usd"] != 12.5 || o["payout_address"] != wallet || o["upstream_model"] == "" || o["seller_account_id"] != "acct_seller_console" {
		t.Fatalf("offer view: %v", o)
	}
	id := o["id"].(string)
	if status, out = e.do(t, http.MethodGet, "/v1/seller/offers", e.console, nil); status != http.StatusOK || out["payout_address"] != wallet {
		t.Fatalf("list: %d %v", status, out)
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
	status, out := e.do(t, http.MethodPost, "/v1/seller/offers", e.console, map[string]any{"provider_id": e.provider, "api_key": sellerAPIKey, "model": e.model, "payout_address": sellerAPIOther})
	if status != http.StatusForbidden || errCode(out) != "payout_address_mismatch" {
		t.Fatalf("offer with another payout address: %d %v", status, out)
	}
	if status, out = e.do(t, http.MethodPost, "/v1/seller/payout-wallet", e.console, map[string]any{"payout_address": sellerAPIOther}); status != http.StatusConflict || errCode(out) != "payout_wallet_locked" {
		t.Fatalf("a bound wallet must not move: %d %v", status, out)
	}
	// A wallet-signed seller pays out only to its own wallet, and nobody may
	// claim another SIWE seller's wallet.
	ctx := context.Background()
	if _, status, code, _ := checkPayoutAddress(ctx, e.sm, sellerAuth{AccountID: "seller_wallet_x", Wallet: sellerAPIWallet}, sellerAPIOther); status != http.StatusForbidden || code != "payout_address_mismatch" {
		t.Fatalf("SIWE seller paid to another wallet: %d %s", status, code)
	}
	canonical, _ := sellermarket.ValidateBaseAddress(sellerAPIOther)
	owner := sellermarket.SellerAccountIDForWallet(canonical)
	if err := e.sm.Store.SaveSellerAPIKey(ctx, sellermarket.SellerAPIKey{ID: "sk_1", SellerAccount: owner, WalletAddress: canonical, KeyPrefix: "ml_seller_x", KeyHash: "h", Status: "active", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, status, _, _ := checkPayoutAddress(ctx, e.sm, sellerAuth{AccountID: "acct_seller_console"}, sellerAPIOther); status != http.StatusForbidden {
		t.Fatalf("console seller claimed a SIWE seller's wallet: %d", status)
	}
}

func TestSellerAPIConsoleWalletBindNeedsSignature(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	if status, out := e.do(t, http.MethodPost, "/v1/seller/payout-wallet", e.console, map[string]any{"payout_address": sellerAPIWallet}); status != http.StatusBadRequest || errCode(out) != "payout_wallet_signature_required" {
		t.Fatalf("unsigned bind: %d %v", status, out)
	}
	priv, _ := secp256k1.GeneratePrivateKey()
	_, nonce, sig := e.signedChallenge(t, priv)
	if status, out := e.do(t, http.MethodPost, "/v1/seller/payout-wallet", e.console, map[string]any{"payout_address": sellerAPIWallet, "nonce": nonce, "signature": sig}); status != http.StatusUnauthorized {
		t.Fatalf("another wallet's signature bound an address: %d %v", status, out)
	}
	if e.boundWallet() != "" {
		t.Fatal("no wallet may be bound without its signature")
	}
	addr := e.bindConsoleWallet(t)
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
	if status, out = e.do(t, http.MethodPost, "/v1/seller/offers", key, map[string]any{"provider_id": e.provider, "api_key": sellerAPIKey, "model": e.model}); status != http.StatusCreated || out["payout_address"] != addr {
		t.Fatalf("wallet key offer: %d %v", status, out)
	}
	if status, out = e.do(t, http.MethodPost, "/v1/chat/completions", key, map[string]any{"model": e.model}); status != http.StatusUnauthorized {
		t.Fatalf("seller key on a buyer route: %d %v", status, out)
	}
}

func TestSellerAPILedgerDownFailsClosed(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	e.pickProvider(t)
	e.sm.Ledger = nil
	if status, out := e.do(t, http.MethodPost, "/v1/seller/payout-wallet", e.console, map[string]any{"payout_address": sellerAPIWallet}); status != http.StatusServiceUnavailable || errCode(out) != "seller_ledger_unavailable" {
		t.Fatalf("wallet bind with the ledger down: %d %v", status, out)
	}
	if status, out := e.do(t, http.MethodPost, "/v1/seller/offers", e.console, map[string]any{"provider_id": e.provider, "api_key": sellerAPIKey, "model": e.model}); status != http.StatusServiceUnavailable {
		t.Fatalf("offer listed with no ledger to pay it: %d %v", status, out)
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
