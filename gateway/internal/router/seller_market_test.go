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
