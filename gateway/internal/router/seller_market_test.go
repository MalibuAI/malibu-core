package router

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/sellermarket"
	"github.com/augstar/macprovider-gateway/internal/settlement/journal"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

func setupSellerMarketTestServer(t *testing.T) (*Server, *SellerMarketRuntime, string) {
	t.Helper()
	ctx := context.Background()
	gwStore, err := sqlite.Open(ctx, filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gwStore.Close() })

	smStore, err := sellermarket.OpenStore(ctx, filepath.Join(t.TempDir(), "seller.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = smStore.Close() })

	vault, err := sellermarket.NewEphemeralPrototypeVault()
	if err != nil {
		t.Fatal(err)
	}
	httpClient, err := sellermarket.NewIsolatedSellerHTTPClient(sellermarket.TransportOptions{
		Timeout:           5 * time.Second,
		AllowTestLoopback: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	book := sellermarket.NewOrderBook(smStore, vault, 20*time.Second)
	accrual := sellermarket.NewAccrualWorker(smStore, book, 32)
	accrual.Start()
	t.Cleanup(accrual.Stop)

	rt := &SellerMarketRuntime{
		Store:      smStore,
		Vault:      vault,
		OrderBook:  book,
		Prober:     sellermarket.NewTestProber(httpClient),
		Accrual:    accrual,
		HTTPClient: httpClient,
	}

	cfg := config.Default()
	srv := New(cfg, gwStore, nil)
	srv.SetSellerMarket(rt)

	// Mint a direct ml_seller_ key in store for testing isolation & seller routes.
	sellerKey := sellermarket.SellerKeyPrefix + "test1234567890abcdef1234567890ab"
	if err := smStore.SaveSellerAPIKey(ctx, sellermarket.SellerAPIKey{
		ID:            "skey_test_1",
		SellerAccount: "seller_wallet_test",
		WalletAddress: "0x7a3e00000000000000000000000000000000c91f",
		KeyPrefix:     sellerKey[:18],
		KeyHash:       sellermarket.HashSellerAPIKey(sellerKey),
		Status:        "active",
	}); err != nil {
		t.Fatal(err)
	}
	return srv, rt, sellerKey
}

func TestSellerMarketProvidersAndKeyIsolation(t *testing.T) {
	srv, _, sellerKey := setupSellerMarketTestServer(t)
	h := srv.Handler()

	// 1. GET /v1/seller/providers returns curated allowlist.
	req := httptest.NewRequest(http.MethodGet, "/v1/seller/providers", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/seller/providers status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"aws_bedrock_mantle"`) || !strings.Contains(rec.Body.String(), `"anthropic"`) {
		t.Fatalf("missing expected curated providers: %s", rec.Body.String())
	}

	// 2. ml_seller_ key MUST be accepted on /v1/seller/offers.
	req = httptest.NewRequest(http.MethodGet, "/v1/seller/offers", nil)
	req.Header.Set("Authorization", "Bearer "+sellerKey)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/seller/offers with ml_seller_ key status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 3. ml_seller_ key MUST be rejected with 403 on all buyer inference/billing routes.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/v1/balance", ""},
		{http.MethodGet, "/v1/activity", ""},
		{http.MethodGet, "/v1/keys", ""},
		{http.MethodPost, "/v1/chat/completions", `{"model":"openai/gpt-5.4","messages":[{"role":"user","content":"hi"}]}`},
		{http.MethodPost, "/v1/messages", `{"model":"anthropic/claude-opus-4.6","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`},
		{http.MethodPost, "/v1/responses", `{"model":"openai/gpt-5.4","input":"hi"}`},
		{http.MethodPost, "/v1/images/generations", `{"prompt":"sunburst"}`},
		{http.MethodPost, "/v1/videos", `{"prompt":"waves"}`},
	} {
		req = httptest.NewRequest(tc.method, tc.path, bytes.NewBufferString(tc.body))
		req.Header.Set("Authorization", "Bearer "+sellerKey)
		req.Header.Set("Content-Type", "application/json")
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "seller_key_not_allowed_on_buyer_route") {
			t.Fatalf("%s %s with ml_seller_ key: status=%d body=%s; want 403 seller_key_not_allowed_on_buyer_route", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// 4. Direct anthropic (/v1/messages) is rejected on discover until adapter is wired.
	req = httptest.NewRequest(http.MethodPost, "/v1/seller/discover", bytes.NewBufferString(`{"provider_id":"anthropic","api_key":"sk-ant-test-1234567890"}`))
	req.Header.Set("Authorization", "Bearer "+sellerKey)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "provider_protocol_unsupported") {
		t.Fatalf("POST /v1/seller/discover anthropic: status=%d body=%s; want 400 provider_protocol_unsupported", rec.Code, rec.Body.String())
	}

	// 5. Withdraw fails closed with 503 payouts_not_configured when hot wallet & dev stub are both false.
	req = httptest.NewRequest(http.MethodPost, "/v1/seller/payouts/withdraw", bytes.NewBufferString(`{"mode":"sponsored"}`))
	req.Header.Set("Authorization", "Bearer "+sellerKey)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "payouts_not_configured") {
		t.Fatalf("POST /v1/seller/payouts/withdraw unconfigured: status=%d body=%s; want 503 payouts_not_configured", rec.Code, rec.Body.String())
	}

	// 6. Prepaid / non-GitHub buyer API key MUST be rejected on /v1/seller/offers.
	prepaidAcctID := "prepaid_buyer_123"
	if err := srv.store.CreateAccount(context.Background(), storage.Account{
		AccountID: prepaidAcctID,
		Status:    "active",
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	buyerKeyPlain, buyerKeyRec, err := srv.keyMgr.Generate(prepaidAcctID)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.store.CreateAPIKey(context.Background(), buyerKeyRec); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest(http.MethodGet, "/v1/seller/offers", nil)
	req.Header.Set("Authorization", "Bearer "+buyerKeyPlain)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "seller_console_auth_required") {
		t.Fatalf("GET /v1/seller/offers with prepaid buyer key: status=%d body=%s; want 403 seller_console_auth_required", rec.Code, rec.Body.String())
	}
}

func TestSellerMarketRouteIsolationAndTargetPrepend(t *testing.T) {
	ctx := context.Background()
	smStore, err := sellermarket.OpenStore(ctx, filepath.Join(t.TempDir(), "seller.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer smStore.Close()
	vault, _ := sellermarket.NewEphemeralPrototypeVault()
	book := sellermarket.NewOrderBook(smStore, vault, 20*time.Second)

	ct1, _ := vault.Encrypt("sk-undercut-1111", sellermarket.OfferAAD("acct_a", "off_undercut", "openai", "https://api.openai.com/v1"))
	ct2, _ := vault.Encrypt("sk-buyback-2222", sellermarket.OfferAAD("acct_b", "off_buyback", "openai", "https://api.openai.com/v1"))
	_, _ = smStore.CreateOffer(ctx, sellermarket.Offer{
		ID:              "off_buyback",
		SellerAccountID: "acct_b",
		ProviderID:      "openai",
		BaseURL:         "https://api.openai.com/v1",
		RouteKind:       sellermarket.RouteKindOpenAI,
		Model:           "openai/gpt-5.4",
		UpstreamModel:   "gpt-5.4",
		EncryptedKey:    ct2,
		KeyFingerprint:  vault.KeyFingerprint("sk-buyback-2222"),
		KeyLast4:        "2222",
		PricingMode:     sellermarket.PricingModeBuyback,
		CostMultiplier:  0.90,
		Status:          sellermarket.OfferStatusActive,
		Healthy:         true,
	})
	_, _ = smStore.CreateOffer(ctx, sellermarket.Offer{
		ID:              "off_undercut",
		SellerAccountID: "acct_a",
		ProviderID:      "openai",
		BaseURL:         "https://api.openai.com/v1",
		RouteKind:       sellermarket.RouteKindOpenAI,
		Model:           "openai/gpt-5.4",
		UpstreamModel:   "gpt-5.4",
		EncryptedKey:    ct1,
		KeyFingerprint:  vault.KeyFingerprint("sk-undercut-1111"),
		KeyLast4:        "1111",
		PricingMode:     sellermarket.PricingModeCostMultiplier,
		CostMultiplier:  0.70,
		Status:          sellermarket.OfferStatusActive,
		Healthy:         true,
	})
	_ = book.Reload(ctx)

	mgr := &routerBackendManager{}
	mgr.setSellerMarketplace(book, nil, nil)
	modelCfg := config.RouterBackendModelConfig{ID: "openai/gpt-5.4"}

	targets := mgr.sellerTargetsForModel(modelCfg, "acct_buyer", 2, time.Now().UTC())
	if len(targets) != 2 {
		t.Fatalf("expected 2 seller targets, got %d", len(targets))
	}
	if targets[0].sellerOffer.ID != "off_undercut" || targets[1].sellerOffer.ID != "off_buyback" {
		t.Fatalf("expected undercut before buyback, got %s then %s", targets[0].sellerOffer.ID, targets[1].sellerOffer.ID)
	}
	if targets[0].apiKey != "sk-undercut-1111" {
		t.Fatalf("expected decrypted key on target")
	}

	// Self-dealing exclusion: buyer acct_a cannot hit their own offer off_undercut.
	selfTargets := mgr.sellerTargetsForModel(modelCfg, "acct_a", 2, time.Now().UTC())
	if len(selfTargets) != 1 || selfTargets[0].sellerOffer.ID != "off_buyback" {
		t.Fatalf("expected self-dealing offer skipped for acct_a, got %+v", selfTargets)
	}

	// Live seller dispatch URL MUST use baseURL + /chat/completions (not /v1/chat/completions).
	liveReq, err := newRoutedChatRequest(ctx, targets[0], []byte(`{}`), false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if liveReq.URL.String() != "https://api.openai.com/v1/chat/completions" {
		t.Fatalf("unexpected seller upstream URL %q, want https://api.openai.com/v1/chat/completions", liveReq.URL.String())
	}

	// Real Malibu route isolation checks: privacy-required, malformed privacy,
	// privacy-class, sort=privacy, wholesale, video, Anthropic native hints,
	// TEE-routed, promo-funded, and non-prepaid funding must all exclude seller offers.
	paidAdmit := routedBillingAdmitResponse{Funding: "prepaid", WholesaleApplied: false, PromoBoundCredits: 0}
	if !isSellerRouteEligible(privacyModePool, true, false, "", false, false, false, modelCfg, paidAdmit) {
		t.Fatal("expected normal pure-USDC paid pool route to be seller-eligible")
	}
	if isSellerRouteEligible("", false, false, "", false, false, false, modelCfg, paidAdmit) {
		t.Fatal("expected malformed privacy header (!privacyOK) to fail closed")
	}
	if isSellerRouteEligible("operator_constrained_beta_v1", true, false, "", false, false, false, modelCfg, paidAdmit) {
		t.Fatal("expected non-pool requestedPrivacy to exclude seller offers")
	}
	if isSellerRouteEligible(privacyModePool, true, true, "", false, false, false, modelCfg, paidAdmit) {
		t.Fatal("expected privacy-class header to exclude seller offers")
	}
	if isSellerRouteEligible(privacyModePool, true, false, sortModePrivacy, false, false, false, modelCfg, paidAdmit) {
		t.Fatal("expected X-Malibu-Sort: privacy to exclude seller offers")
	}
	if isSellerRouteEligible(privacyModePool, true, false, "", true, false, false, modelCfg, paidAdmit) {
		t.Fatal("expected wholesale account to exclude seller offers")
	}
	if isSellerRouteEligible(privacyModePool, true, false, "", false, true, false, modelCfg, paidAdmit) {
		t.Fatal("expected video-input requests to exclude seller offers")
	}
	if isSellerRouteEligible(privacyModePool, true, false, "", false, false, true, modelCfg, paidAdmit) {
		t.Fatal("expected Anthropic native hints to exclude seller offers")
	}
	teeModel := config.RouterBackendModelConfig{
		ID:              "openai/gpt-5.4",
		EHBPEnabled:     true,
		EHBPUpstreamURL: "https://tee-node.internal:8443",
	}
	if isSellerRouteEligible(privacyModePool, true, false, "", false, false, false, teeModel, paidAdmit) {
		t.Fatal("expected real TEE-routed model (EHBPEnabled + EHBPUpstreamURL) to exclude seller offers")
	}
	if isSellerRouteEligible(privacyModePool, true, false, "", false, false, false, modelCfg, routedBillingAdmitResponse{Funding: "prepaid", WholesaleApplied: true}) {
		t.Fatal("expected WholesaleApplied=true to exclude seller offers")
	}
	if isSellerRouteEligible(privacyModePool, true, false, "", false, false, false, modelCfg, routedBillingAdmitResponse{Funding: "prepaid", PromoBoundCredits: 50}) {
		t.Fatal("expected promo-credit hold (PromoBoundCredits > 0) to exclude seller offers")
	}
	if isSellerRouteEligible(privacyModePool, true, false, "", false, false, false, modelCfg, routedBillingAdmitResponse{Funding: "allowance", WholesaleApplied: false}) {
		t.Fatal("expected non-prepaid (allowance) funding to exclude seller offers")
	}

	// Verify routedBillingCloseRequest JSON includes supplier_offer_id and integer seller_earned_credits only when present.
	withSeller, _ := json.Marshal(routedBillingCloseRequest{HoldID: "h1", SupplierOfferID: "off_undercut", SellerEarnedCredits: 120000})
	if !strings.Contains(string(withSeller), `"supplier_offer_id":"off_undercut"`) || !strings.Contains(string(withSeller), `"seller_earned_credits":120000`) {
		t.Fatalf("expected supplier_offer_id & seller_earned_credits in close request: %s", string(withSeller))
	}
	withoutSeller, _ := json.Marshal(routedBillingCloseRequest{HoldID: "h1"})
	if strings.Contains(string(withoutSeller), "supplier_offer_id") || strings.Contains(string(withoutSeller), "seller_earned_credits") {
		t.Fatalf("expected supplier fields omitted when empty: %s", string(withoutSeller))
	}
}

func TestSellerMarketAdminPayoutQueue(t *testing.T) {
	srv, rt, sellerKey := setupSellerMarketTestServer(t)
	srv.cfg.Coordinator.OperatorKey = "op-secret-test"
	rt.OperatorQueueEnabled = true
	rt.MaxPayoutPerTxUSD = 500
	rt.MaxPayoutPerDayUSD = 2500

	ctx := context.Background()
	ct, _ := rt.Vault.Encrypt("sk-admin-q-1111", "openai")
	_, _ = rt.Store.CreateOffer(ctx, sellermarket.Offer{
		ID: "off_adm", SellerAccountID: "seller_wallet_test", ProviderID: "openai",
		BaseURL: "https://api.openai.com/v1", RouteKind: sellermarket.RouteKindOpenAI,
		Model: "openai/gpt-5.4", UpstreamModel: "gpt-5.4", EncryptedKey: ct,
		KeyFingerprint: rt.Vault.KeyFingerprint("sk-admin-q-1111"), KeyLast4: "1111",
		PricingMode: sellermarket.PricingModeBuyback, CostMultiplier: 0.90, CapDailyUSD: 100,
		Status: sellermarket.OfferStatusActive, Healthy: true,
	})
	addr := "0x7a3e00000000000000000000000000000000c91f"
	_, _ = rt.Store.RecordEarning(ctx, sellermarket.EarningRecord{
		OfferID: "off_adm", SellerAccountID: "seller_wallet_test", RequestID: "req_adm_1",
		Model: "openai/gpt-5.4", SellerEarnedUSD: 3.25, PayoutAddress: addr, CreatedAt: time.Now().UTC(),
	})

	h := srv.Handler()

	// Seller requests withdrawal -> queued.
	req := httptest.NewRequest(http.MethodPost, "/v1/seller/payouts/withdraw", bytes.NewBufferString(`{"payout_address":"`+addr+`","mode":"sponsored"}`))
	req.Header.Set("Authorization", "Bearer "+sellerKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"queued"`) {
		t.Fatalf("withdraw queued: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store on seller withdraw, got %q", rec.Header().Get("Cache-Control"))
	}
	var wResp sellermarket.PayoutRecord
	if err := json.Unmarshal(rec.Body.Bytes(), &wResp); err != nil {
		t.Fatal(err)
	}
	if wResp.ID == "" {
		t.Fatalf("expected non-empty payout id in withdraw response: %s", rec.Body.String())
	}

	// Unauthenticated /admin/seller-payouts -> 401.
	req = httptest.NewRequest(http.MethodGet, "/admin/seller-payouts", nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth GET /admin/seller-payouts: status=%d want 401", rec.Code)
	}

	// Operator GET /admin/seller-payouts -> lists queued payout + no-store header.
	req = httptest.NewRequest(http.MethodGet, "/admin/seller-payouts?status=queued", nil)
	req.Header.Set("Authorization", "Bearer op-secret-test")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), wResp.ID) {
		t.Fatalf("operator GET /admin/seller-payouts: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("expected Cache-Control: no-store on admin payouts, got %q", rec.Header().Get("Cache-Control"))
	}

	// Bad tx_hash rejected with 400.
	req = httptest.NewRequest(http.MethodPost, "/admin/seller-payouts/"+wResp.ID+"/mark-paid", bytes.NewBufferString(`{"tx_hash":"bad"}`))
	req.Header.Set("Authorization", "Bearer op-secret-test")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("mark-paid bad hash: status=%d want 400 body=%s", rec.Code, rec.Body.String())
	}

	// Valid tx_hash marks paid.
	validHash := "0x" + strings.Repeat("cd", 32)
	req = httptest.NewRequest(http.MethodPost, "/admin/seller-payouts/"+wResp.ID+"/mark-paid", bytes.NewBufferString(`{"tx_hash":"`+validHash+`"}`))
	req.Header.Set("Authorization", "Bearer op-secret-test")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"paid"`) {
		t.Fatalf("mark-paid valid hash: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Queue another payout and fail-release it.
	_, _ = rt.Store.RecordEarning(ctx, sellermarket.EarningRecord{
		OfferID: "off_adm", SellerAccountID: "seller_wallet_test", RequestID: "req_adm_2",
		Model: "openai/gpt-5.4", SellerEarnedUSD: 1.50, PayoutAddress: addr, CreatedAt: time.Now().UTC(),
	})
	req = httptest.NewRequest(http.MethodPost, "/v1/seller/payouts/withdraw", bytes.NewBufferString(`{"payout_address":"`+addr+`"}`))
	req.Header.Set("Authorization", "Bearer "+sellerKey)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("second withdraw: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var w2 sellermarket.PayoutRecord
	if err := json.Unmarshal(rec.Body.Bytes(), &w2); err != nil {
		t.Fatal(err)
	}
	if w2.ID == "" {
		t.Fatalf("expected non-empty second payout id: %s", rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/admin/seller-payouts/"+w2.ID+"/fail", bytes.NewBufferString(`{"reason":"rpc_timeout"}`))
	req.Header.Set("Authorization", "Bearer op-secret-test")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"failed"`) {
		t.Fatalf("fail-release: status=%d body=%s", rec.Code, rec.Body.String())
	}
	sum, err := sellermarket.GetPayoutSummary(ctx, rt.Store, "seller_wallet_test", time.Now().UTC())
	if err != nil || sum.AvailableUSDC != 1.50 {
		t.Fatalf("expected available_usdc=1.50 after fail-release, got %+v err=%v", sum, err)
	}

	// Chunked withdrawal & fail bodies (ContentLength == -1) must still decode JSON!
	req = httptest.NewRequest(http.MethodPost, "/v1/seller/payouts/withdraw", bytes.NewBufferString(`{"payout_address":"`+addr+`","mode":"sponsored"}`))
	req.ContentLength = -1
	req.Header.Set("Authorization", "Bearer "+sellerKey)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status":"queued"`) {
		t.Fatalf("chunked withdraw failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var w3 sellermarket.PayoutRecord
	_ = json.Unmarshal(rec.Body.Bytes(), &w3)
	req = httptest.NewRequest(http.MethodPost, "/admin/seller-payouts/"+w3.ID+"/fail", bytes.NewBufferString(`{"reason":"chunked_fail_reason"}`))
	req.ContentLength = -1
	req.Header.Set("Authorization", "Bearer op-secret-test")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "chunked_fail_reason") {
		t.Fatalf("chunked admin fail failed: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// GET /v1/seller/auth/challenge -> 405; POST /v1/seller/auth/challenge -> 200.
	req = httptest.NewRequest(http.MethodGet, "/v1/seller/auth/challenge?address="+addr, nil)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 on GET /v1/seller/auth/challenge, got %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodPost, "/v1/seller/auth/challenge", bytes.NewBufferString(`{"address":"`+addr+`"}`))
	req.RemoteAddr = "198.51.100.7:1234"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "https://malibu.tech/seller/auth") {
		t.Fatalf("expected seller-scoped SIWE message on POST challenge, got status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestSellerMarketRound2Hardening(t *testing.T) {
	srv, rt, sellerKey := setupSellerMarketTestServer(t)
	rt.OperatorQueueEnabled = true
	h := srv.Handler()
	ctx := context.Background()

	// 1. Per-IP probe rate limiting blocks Sybil wallet rotation from the same IP.
	sybilKey := sellermarket.SellerKeyPrefix + "sybil222222222222222222222222222"
	if err := rt.Store.SaveSellerAPIKey(ctx, sellermarket.SellerAPIKey{
		ID:            "skey_sybil_2",
		SellerAccount: "seller_wallet_sybil2",
		WalletAddress: "0x1111000000000000000000000000000000002222",
		KeyPrefix:     sybilKey[:18],
		KeyHash:       sellermarket.HashSellerAPIKey(sybilKey),
		Status:        "active",
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 13, 2, 0, 0, 0, time.UTC)
	if !rt.allowProbe("seller_wallet_test", "198.51.100.88", 15, now) {
		t.Fatal("expected initial 15 probes on account 1 to pass")
	}
	if rt.allowProbe("seller_wallet_sybil2", "198.51.100.88", 6, now.Add(5*time.Second)) {
		t.Fatal("expected second account from same IP exceeding 20/min combined probes to be rejected")
	}
	// Verify account 1's bulk offer POST from the same IP hits the shared IP 20/min cap and returns 429.
	srv.now = func() time.Time { return now }
	req := httptest.NewRequest(http.MethodPost, "/v1/seller/offers/bulk", bytes.NewBufferString(`{"provider_id":"openrouter","api_key":"sk-test-probe-ip-limit","models":["a","b","c","d","e","f"],"pricing_mode":"buyback","payout_address":"0x7a3e00000000000000000000000000000000c91f"}`))
	req.RemoteAddr = "198.51.100.88:9000"
	req.Header.Set("Authorization", "Bearer "+sellerKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests || !strings.Contains(rec.Body.String(), "seller_probe_rate_limited") {
		t.Fatalf("expected 429 seller_probe_rate_limited on Sybil shared IP, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 2. Withdraw rejects mismatched payout_address with 403 payout_address_mismatch when wallet is bound.
	_, _ = rt.Store.RecordEarning(ctx, sellermarket.EarningRecord{
		OfferID: "off_bind", SellerAccountID: "seller_wallet_test", RequestID: "req_bind_1",
		Model: "openai/gpt-5.4", SellerEarnedUSD: 2.00, PayoutAddress: "0x7a3e00000000000000000000000000000000c91f", CreatedAt: now,
	})
	req = httptest.NewRequest(http.MethodPost, "/v1/seller/payouts/withdraw", bytes.NewBufferString(`{"payout_address":"0x9999000000000000000000000000000000009999"}`))
	req.Header.Set("Authorization", "Bearer "+sellerKey)
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "payout_address_mismatch") {
		t.Fatalf("expected 403 payout_address_mismatch, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 3. isSellerRouteEligible rejects StripeFunded=true.
	if isSellerRouteEligible(
		privacyModePool, true, false, "", false, false, false,
		config.RouterBackendModelConfig{ID: "openai/gpt-5.4"},
		routedBillingAdmitResponse{Funding: "prepaid", PromoBoundCredits: 0, StripeFunded: true},
	) {
		t.Fatal("expected StripeFunded=true to be excluded from seller routing")
	}

	// 4. buildRoutedRequestPayloadWithHints omits prompt_cache_key when cacheKey is empty.
	payloadBytes, err := buildRoutedRequestPayloadWithHints(
		[]byte(`{"model":"openai/gpt-5.4","messages":[{"role":"user","content":"hi"}]}`),
		chatRequest{Model: "openai/gpt-5.4", Stream: false},
		config.RouterBackendModelConfig{ID: "openai/gpt-5.4", UpstreamID: "gpt-5.4"},
		"gpt-5.4",
		512,
		"",
		nil,
		"",
	)
	if err != nil {
		t.Fatalf("buildRoutedRequestPayloadWithHints: %v", err)
	}
	if strings.Contains(string(payloadBytes), "prompt_cache_key") {
		t.Fatalf("expected prompt_cache_key omitted when empty, got %s", string(payloadBytes))
	}

	// 5. sellerProviders prefers u.UpstreamID over m.UpstreamID across multiple upstreams.
	cfgMulti := config.Default()
	cfgMulti.RouterBackend.Enabled = true
	cfgMulti.RouterBackend.Models = []config.RouterBackendModelConfig{
		{
			ID:         "anthropic/claude-sonnet-4.6",
			UpstreamID: "anthropic/claude-sonnet-4.6",
			Upstreams: []config.RouterBackendUpstreamConfig{
				{BaseURL: "https://openrouter.ai/api/v1", UpstreamID: "anthropic/claude-sonnet-4.6"},
				{BaseURL: "https://bedrock-mantle.us-east-1.api.aws/v1", UpstreamID: "custom.bedrock.sonnet-v2"},
			},
		},
	}
	srvMulti := New(cfgMulti, srv.store, nil)
	provs := srvMulti.sellerProviders()
	var bedrockUpstream string
	for _, p := range provs {
		if p.ID == "aws_bedrock_mantle" {
			for _, m := range p.SupportedModels {
				if m.ModelID == "anthropic/claude-sonnet-4.6" {
					bedrockUpstream = m.UpstreamModelID
				}
			}
		}
	}
	if bedrockUpstream != "custom.bedrock.sonnet-v2" {
		t.Fatalf("expected u.UpstreamID to override m.UpstreamID on multi-upstream model, got %q", bedrockUpstream)
	}
}

func TestRedriveRoutedCloseSellerAccrualIdempotentAfterInline(t *testing.T) {
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == routedBillingClosePath {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"charge_id":9,"hold_id":"rh_idem_1","request_id":"req_idem_1","funding":"prepaid","prompt_tokens":1000,"completion_tokens":500,"gross_credits":300000,"usdc_charge_credits":300000,"supplier_offer_id":"off_idem","seller_earned_credits":270000}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer coord.Close()

	srv := newCoordinatorTLSServer(t, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = coord.URL
		cfg.RouterBackend.Enabled = true
	})
	ctx := context.Background()
	smStore, err := sellermarket.OpenStore(ctx, filepath.Join(t.TempDir(), "seller-idem.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = smStore.Close() })
	vault, _ := sellermarket.NewEphemeralPrototypeVault()
	ct, _ := vault.Encrypt("sk-idem-1234", sellermarket.OfferAAD("seller_idem", "off_idem", "openai", "https://api.openai.com/v1"))
	_, err = smStore.CreateOffer(ctx, sellermarket.Offer{
		ID: "off_idem", SellerAccountID: "seller_idem", ProviderID: "openai",
		BaseURL: "https://api.openai.com/v1", RouteKind: sellermarket.RouteKindOpenAI,
		Model: "openai/gpt-5.4", UpstreamModel: "gpt-5.4", EncryptedKey: ct,
		KeyFingerprint: vault.KeyFingerprint("sk-idem-1234"), KeyLast4: "1234",
		PricingMode: sellermarket.PricingModeBuyback, CostMultiplier: 0.90,
		Status: sellermarket.OfferStatusActive, Healthy: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	book := sellermarket.NewOrderBook(smStore, vault, 20*time.Second)
	_ = book.Reload(ctx)
	accrual := sellermarket.NewAccrualWorker(smStore, book, 16)
	srv.SetSellerMarket(&SellerMarketRuntime{Store: smStore, Vault: vault, OrderBook: book, Accrual: accrual})

	// Simulate an inline Persist before crash/seal followed by journal redrive replay.
	in := sellermarket.AccrualInput{
		OfferID: "off_idem", SellerAccountID: "seller_idem", RequestID: "req_idem_1",
		Model: "openai/gpt-5.4", SellerEarnedUSD: 0.27, PayoutAddress: "0x7a3e00000000000000000000000000000000c91f",
	}
	if err := accrual.Persist(ctx, in); err != nil {
		t.Fatalf("inline Persist: %v", err)
	}

	rec := journal.Record{
		Version:                   journal.RecordVersion,
		Kind:                      journal.KindEffect,
		AccountID:                 "acct_buyer_idem",
		RequestID:                 "req_idem_1",
		Effect:                    journal.EffectRoutedClose,
		RoutedHoldID:              "rh_idem_1",
		PromptTokens:              1000,
		CompletionTokens:          500,
		RoutedSettleReason:        "completed",
		RoutedModel:               "openai/gpt-5.4",
		RoutedSupplierOfferID:     "off_idem",
		RoutedSellerAccountID:     "seller_idem",
		RoutedSellerPayoutAddress: "0x7a3e00000000000000000000000000000000c91f",
		RoutedSellerEarnedCredits: 270000,
		RoutedSellerFactorPPM:     900000,
		RoutedSellerLatencyMS:     120,
	}
	outcome, err := srv.redriveRoutedCloseEffect(ctx, srv.journal, rec)
	if err != nil || outcome != journal.RecoveredSettled {
		t.Fatalf("redriveRoutedCloseEffect = (%q, %v)", outcome, err)
	}
	sum, err := smStore.GetEarningsSummary(ctx, "seller_idem", 10)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Requests != 1 || sum.EarnedUSD != 0.27 {
		t.Fatalf("expected exactly 1 earning row and $0.27 total after inline+redrive replay, got requests=%d usd=%.6f", sum.Requests, sum.EarnedUSD)
	}
}

func TestSellerMarketRound3Hardening(t *testing.T) {
	srv, rt, sellerKey := setupSellerMarketTestServer(t)
	h := srv.Handler()
	now := time.Date(2026, 12, 13, 3, 0, 0, 0, time.UTC)

	// 1. allowProbe slice-aliasing regression: expired + live hits must NOT inflate when IP bucket rejects.
	rt.allowProbe("acct_alias_test", "", 10, now.Add(-2*time.Minute)) // 10 expired
	rt.allowProbe("acct_alias_test", "", 10, now)                     // 10 live (total len=20)
	rt.allowProbe("other_acct", "198.51.100.99", 20, now)             // fill IP bucket
	if rt.allowProbe("acct_alias_test", "198.51.100.99", 5, now.Add(time.Second)) {
		t.Fatal("expected IP bucket rejection")
	}
	// Switching to another IP (capacity 5 left <= 10+5=15) MUST still succeed because acct_alias_test has only 10 live hits.
	if !rt.allowProbe("acct_alias_test", "198.51.100.100", 5, now.Add(2*time.Second)) {
		t.Fatal("allowProbe slice aliasing corrupted account live hit count after IP rejection")
	}

	// 2. createSingleOffer rejects negative & >MaxCapDailyUSD cap_daily_usd with 400 invalid_offer BEFORE probing,
	//    and rejects mismatched payout_address with 403 payout_address_mismatch.
	for _, body := range []string{
		`{"provider_id":"openai","api_key":"sk-cap-neg-12345678","model":"openai/gpt-5.4","pricing_mode":"buyback","cap_daily_usd":-5,"payout_address":"0x7a3e00000000000000000000000000000000c91f"}`,
		`{"provider_id":"openai","api_key":"sk-cap-huge-12345678","model":"openai/gpt-5.4","pricing_mode":"buyback","cap_daily_usd":2000000,"payout_address":"0x7a3e00000000000000000000000000000000c91f"}`,
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/seller/offers", bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer "+sellerKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_offer") {
			t.Fatalf("expected 400 invalid_offer for %s, got %d body=%s", body, rec.Code, rec.Body.String())
		}
	}
	reqMis := httptest.NewRequest(http.MethodPost, "/v1/seller/offers", bytes.NewBufferString(`{"provider_id":"openai","api_key":"sk-mis-1234567890","model":"openai/gpt-5.4","pricing_mode":"buyback","payout_address":"0x9999000000000000000000000000000000009999"}`))
	reqMis.Header.Set("Authorization", "Bearer "+sellerKey)
	reqMis.Header.Set("Content-Type", "application/json")
	recMis := httptest.NewRecorder()
	h.ServeHTTP(recMis, reqMis)
	if recMis.Code != http.StatusForbidden || !strings.Contains(recMis.Body.String(), "payout_address_mismatch") {
		t.Fatalf("expected 403 payout_address_mismatch on mismatched create payout_address, got %d body=%s", recMis.Code, recMis.Body.String())
	}

	// 3. sellerClientForAttempt enforces 15s header timeout for streams and <= upBudget/2 for non-streams
	//    while preserving SSRF DialContext and disabled redirects.
	isoClient, err := sellermarket.NewIsolatedSellerHTTPClient(sellermarket.TransportOptions{
		ResponseHeaderTimeout: 330 * time.Second,
		DisableTotalTimeout:   true,
	})
	if err != nil {
		t.Fatal(err)
	}
	cfgRB := config.Default()
	cfgRB.RouterBackend.Enabled = true
	srvRB := New(cfgRB, srv.store, nil)
	streamClient := srvRB.routerBackend.sellerClientForAttempt(isoClient, 15*time.Second, 120*time.Second, true)
	if tr, ok := streamClient.Transport.(*http.Transport); !ok || tr.ResponseHeaderTimeout != 15*time.Second {
		t.Fatalf("expected streaming seller ResponseHeaderTimeout=15s, got %+v", streamClient.Transport)
	}
	nonStreamClient := srvRB.routerBackend.sellerClientForAttempt(isoClient, 15*time.Second, 90*time.Second, false)
	if tr, ok := nonStreamClient.Transport.(*http.Transport); !ok || tr.ResponseHeaderTimeout != 45*time.Second || tr.DialContext == nil || nonStreamClient.CheckRedirect == nil {
		t.Fatalf("expected non-stream seller ResponseHeaderTimeout=45s preserving DialContext/CheckRedirect, got %+v", nonStreamClient.Transport)
	}
}
