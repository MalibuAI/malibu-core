package router

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/sellermarket"
)

// GET /admin/seller/analytics: operator-only, lists every offer with its
// discount and what it sold, and never leaks key material.
func TestAdminSellerAnalytics(t *testing.T) {
	e := newSellerAPIEnv(t, true)
	e.pickProvider(t)
	e.bindConsoleWallet(t)
	body := map[string]any{"provider_id": e.provider, "api_key": sellerAPIKey, "ack_provider_terms": true, "ack_persists_state": true, "models": []string{e.model}, "pricing_mode": "cost_multiplier", "cost_multiplier": 0.6}
	status, created := e.do(t, http.MethodPost, "/v1/seller/offers/bulk", e.console, body)
	if status != http.StatusCreated {
		t.Fatalf("create: %d %v", status, created)
	}
	offerID, _ := created["offers"].([]any)[0].(map[string]any)["id"].(string)
	acct, _ := created["offers"].([]any)[0].(map[string]any)["seller_account_id"].(string)

	now := time.Now().UTC().Format(time.RFC3339)
	e.mu.Lock()
	e.summary = map[string]any{"total_earned_credits": 3_000_000, "recent_earnings": []any{
		map[string]any{"earning_id": 1, "offer_id": offerID, "seller_account_id": acct, "amount_credits": 1_000_000, "created_at_utc": now},
		map[string]any{"earning_id": 2, "offer_id": offerID, "seller_account_id": acct, "amount_credits": 2_000_000, "created_at_utc": now},
	}}
	e.mu.Unlock()

	for _, key := range []string{"", e.console} {
		if status, _ := e.do(t, http.MethodGet, "/admin/seller/analytics", key, nil); status != http.StatusUnauthorized && status != http.StatusForbidden {
			t.Fatalf("without operator auth: %d", status)
		}
	}
	op := e.srv.cfg.Coordinator.OperatorKey
	if status, _ := e.do(t, http.MethodPost, "/admin/seller/analytics", op, nil); status != http.StatusMethodNotAllowed {
		t.Fatalf("POST: %d", status)
	}
	status, out := e.do(t, http.MethodGet, "/admin/seller/analytics", op, nil)
	if status != http.StatusOK {
		t.Fatalf("analytics: %d %v", status, out)
	}
	raw, _ := json.Marshal(out)
	for _, leak := range []string{sellerAPIKey, sellerAPIKey[len(sellerAPIKey)-4:], "encrypted_key", "key_fingerprint", "key_last4"} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("analytics leaks %q: %s", leak, raw)
		}
	}
	totals := out["totals"].(map[string]any)
	if totals["offers"] != 1.0 || totals["active_offers"] != 1.0 || totals["seller_earned_usd"] != 3.0 || totals["offers_with_sales"] != 1.0 || totals["sellers_with_sales"] != 1.0 || totals["offers_truncated"] != false || totals["sellers_truncated"] != false {
		t.Fatalf("totals: %v", totals)
	}
	o := out["offers"].([]any)[0].(map[string]any)
	if o["id"] != offerID || o["discount_percent"] != 40.0 || o["sold_usd"] != 3.0 || o["sold_requests"] != 2.0 || o["sold_partial"] != false {
		t.Fatalf("offer row: %v", o)
	}
	m := out["models"].([]any)[0].(map[string]any)
	if m["model"] != e.model || m["avg_discount_percent"] != 40.0 || m["sold_usd"] != 3.0 || m["sellers"] != 1.0 {
		t.Fatalf("model row: %v", m)
	}

	// Overlapping analytics calls wait/fail fast in TestAdminSellerAnalyticsConcurrencyAndEdges;
	// keep basic smoke assertion clean without mutating counters in place.
}

// Edge cases: today's spend shows, a full feed marks sold totals partial at
// every level, and a failing ledger read is flagged, not fatal.
func TestAdminSellerAnalyticsPartialAndLedgerError(t *testing.T) {
	now := time.Now().UTC()
	e := newSellerAPIEnvConfig(t, true, "777", nil, WithNow(func() time.Time { return now }))
	e.pickProvider(t)
	e.bindConsoleWallet(t)
	body := map[string]any{"provider_id": e.provider, "api_key": sellerAPIKey, "ack_provider_terms": true, "ack_persists_state": true, "models": []string{e.model}, "pricing_mode": "cost_multiplier", "cost_multiplier": 0.5}
	status, created := e.do(t, http.MethodPost, "/v1/seller/offers/bulk", e.console, body)
	if status != http.StatusCreated {
		t.Fatalf("create: %d %v", status, created)
	}
	offer := created["offers"].([]any)[0].(map[string]any)
	offerID, acct := offer["id"].(string), offer["seller_account_id"].(string)
	day := now.Format(time.DateOnly)
	if _, _, _, err := e.sm.Store.AddSpend(context.Background(), offerID, "grp", day, 500_000); err != nil {
		t.Fatal(err)
	}

	feed := make([]any, 0, adminAnalyticsFeedLimit)
	for i := range adminAnalyticsFeedLimit {
		feed = append(feed, map[string]any{"earning_id": i + 1, "offer_id": offerID, "seller_account_id": acct, "amount_credits": 10_000, "created_at_utc": time.Now().UTC().Format(time.RFC3339)})
	}
	e.mu.Lock()
	e.summary = map[string]any{"total_earned_credits": 5_000_000, "recent_earnings": feed}
	e.mu.Unlock()
	op := e.srv.cfg.Coordinator.OperatorKey
	status, out := e.do(t, http.MethodGet, "/admin/seller/analytics", op, nil)
	if status != http.StatusOK {
		t.Fatalf("analytics: %d %v", status, out)
	}
	o := out["offers"].([]any)[0].(map[string]any)
	m := out["models"].([]any)[0].(map[string]any)
	totals := out["totals"].(map[string]any)
	if o["today_spent_usd"] != 0.5 || o["sold_partial"] != true || o["sold_requests"] != float64(adminAnalyticsFeedLimit) {
		t.Fatalf("offer row: %v", o)
	}
	if m["sold_partial"] != true || totals["sold_partial"] != true || totals["unattributed_sold_usd"] != 3.0 {
		t.Fatalf("partial flags: model %v totals %v", m, totals)
	}

	// A summary for the wrong account is refused by the client: ledger error.
	e.mu.Lock()
	e.summary = map[string]any{"seller_account_id": "someone_else"}
	e.mu.Unlock()
	status, out = e.do(t, http.MethodGet, "/admin/seller/analytics", op, nil)
	if status != http.StatusOK || out["ledger_ok"] != false {
		t.Fatalf("ledger error: %d %v", status, out)
	}
	sl := out["sellers"].([]any)[0].(map[string]any)
	if sl["ledger_error"] != true || out["offers"].([]any)[0].(map[string]any)["sold_partial"] != true {
		t.Fatalf("ledger error rows: %v", out)
	}

	// ListAllOffers respects limit and reports truncated when more rows exist.
	allOffers, allTruncated, err := e.sm.Store.ListAllOffers(context.Background(), 10)
	if err != nil || allTruncated || len(allOffers) != 1 {
		t.Fatalf("ListAllOffers(10): len=%d truncated=%v err=%v", len(allOffers), allTruncated, err)
	}
	second := allOffers[0]
	second.ID = "off_trunc_test"
	second.SellerAccountID = "acct_seller_second"
	second.KeyFingerprint = strings.Repeat("b", 64)
	if _, err := e.sm.Store.CreateOffer(context.Background(), second); err != nil {
		t.Fatalf("CreateOffer second: %v", err)
	}
	limitedOffers, truncated, err := e.sm.Store.ListAllOffers(context.Background(), 1)
	if err != nil || !truncated || len(limitedOffers) != 1 {
		t.Fatalf("ListAllOffers(1): len=%d truncated=%v err=%v", len(limitedOffers), truncated, err)
	}
	zeroOffers, zeroTruncated, err := e.sm.Store.ListAllOffers(context.Background(), 0)
	if err != nil || zeroTruncated || len(zeroOffers) != 0 {
		t.Fatalf("ListAllOffers(0): len=%d truncated=%v err=%v", len(zeroOffers), zeroTruncated, err)
	}

	// Seller cap isolates sellers_truncated + sold_partial even with a healthy
	// ledger summary, and prioritizes offer holders over ledger-only sellers
	// even when a ledger-only seller sorts earlier lexically.
	e.mu.Lock()
	e.accounts = []map[string]any{
		{"seller_account_id": "acct_000_ledger_only", "track": "open", "frozen": false},
		{"seller_account_id": acct, "track": "partner", "frozen": false},
		{"seller_account_id": second.SellerAccountID, "track": "open", "frozen": false},
	}
	e.summary = map[string]any{
		"seller_account_id":    acct,
		"total_earned_credits": 100_000,
		"recent_earnings": []any{
			map[string]any{"earning_id": 1, "offer_id": offerID, "seller_account_id": acct, "amount_credits": 100_000, "created_at_utc": now.Format(time.RFC3339)},
		},
	}
	e.mu.Unlock()
	capped, err := buildSellerAnalyticsWithSellerCap(context.Background(), e.sm, append(allOffers, second), false, 1, now, true)
	if err != nil {
		t.Fatalf("capped buildSellerAnalyticsWithSellerCap: %v", err)
	}
	cappedTotals := capped["totals"].(map[string]any)
	cappedSellers := capped["sellers"].([]adminAnalyticsSeller)
	if cappedTotals["sellers"] != 1 || cappedTotals["sellers_truncated"] != true || cappedTotals["sold_partial"] != true {
		t.Fatalf("expected isolated seller cap truncation: %v", cappedTotals)
	}
	if len(cappedSellers) != 1 || cappedSellers[0].SellerAccountID != acct {
		t.Fatalf("expected priority offer holder %q first, got %+v", acct, cappedSellers)
	}
	// When an offer holder is excluded by the cap, its offer row is sold_partial
	// while the summarized offer holder with complete feed has sold_partial=false.
	cappedRows := capped["offers"].([]adminAnalyticsOffer)
	if cappedRows[0].SoldPartial || !cappedRows[1].SoldPartial {
		t.Fatalf("expected summarized offer sold_partial=false and truncated offer sold_partial=true: %+v", cappedRows)
	}

	// Even when len(recent_earnings) < adminAnalyticsFeedLimit, feed sum < total_earned_credits
	// marks the seller's offers, model, and totals as sold_partial=true.
	e.mu.Lock()
	e.accounts = []map[string]any{{"seller_account_id": acct, "track": "partner", "frozen": false}}
	e.summary = map[string]any{
		"seller_account_id":    acct,
		"total_earned_credits": 500_000,
		"recent_earnings": []any{
			map[string]any{"earning_id": 1, "offer_id": offerID, "seller_account_id": acct, "amount_credits": 100_000, "created_at_utc": now.Format(time.RFC3339)},
		},
	}
	e.mu.Unlock()
	feedGap, err := buildSellerAnalyticsWithSellerCap(context.Background(), e.sm, allOffers, false, 10, now, true)
	if err != nil {
		t.Fatalf("feedGap buildSellerAnalyticsWithSellerCap: %v", err)
	}
	feedGapTotals := feedGap["totals"].(map[string]any)
	feedGapOffers := feedGap["offers"].([]adminAnalyticsOffer)
	feedGapModels := feedGap["models"].([]adminAnalyticsModel)
	if feedGapTotals["sold_partial"] != true || !feedGapOffers[0].SoldPartial || !feedGapModels[0].SoldPartial {
		t.Fatalf("expected sold_partial=true when feed sum trails total_earned_credits: totals=%v offers=%+v models=%+v", feedGapTotals, feedGapOffers, feedGapModels)
	}

	// An explicitly empty Track populated from Ledger.Accounts is not overwritten by Summary.Track.
	e.mu.Lock()
	e.accounts = []map[string]any{{"seller_account_id": acct, "track": "", "trust_level": "trusted", "frozen": false}}
	e.summary = map[string]any{"seller_account_id": acct, "track": "fallback_should_not_overwrite", "total_earned_credits": 100_000}
	e.mu.Unlock()
	preserved, err := buildSellerAnalyticsWithSellerCap(context.Background(), e.sm, allOffers, false, 10, now, true)
	if err != nil {
		t.Fatalf("empty track buildSellerAnalyticsWithSellerCap: %v", err)
	}
	preservedSellers := preserved["sellers"].([]adminAnalyticsSeller)
	if len(preservedSellers) != 1 || preservedSellers[0].Track != "" || preservedSellers[0].TrustLevel == nil || *preservedSellers[0].TrustLevel != "trusted" {
		t.Fatalf("expected Accounts metadata with empty track to be preserved, got %+v", preservedSellers)
	}
}

// TestAdminSellerAnalyticsConcurrencyAndEdges tests real concurrent in-flight
// requests, mid-fanout request cancellation, empty analytics state, Accounts
// fallback to Summary, and subset Summary failure over the HTTP handler.
func TestAdminSellerAnalyticsConcurrencyAndEdges(t *testing.T) {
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

	var mu sync.Mutex
	var onAccounts func(http.ResponseWriter, *http.Request) bool
	var onSummary func(http.ResponseWriter, *http.Request, string) bool
	var failAccounts bool
	var failSeller string

	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		acctHook := onAccounts
		sumHook := onSummary
		accountsErr := failAccounts
		badSeller := failSeller
		mu.Unlock()

		switch r.URL.Path {
		case sellermarket.LedgerPathAccounts:
			if acctHook != nil && acctHook(w, r) {
				return
			}
			if accountsErr {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"accounts": []any{}})
		case sellermarket.LedgerPathSummary:
			acct, _ := body["seller_account_id"].(string)
			if sumHook != nil && sumHook(w, r, acct) {
				return
			}
			if badSeller != "" && acct == badSeller {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"seller_account_id":    acct,
				"track":                sellermarket.SellerTrackOpen,
				"trust_level":          sellermarket.SellerLevelEstablished,
				"total_earned_credits": 1_500_000,
			})
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	t.Cleanup(coord.Close)

	target, _ := url.Parse(coord.URL)
	client := &http.Client{Transport: &sellerRewriteTransport{target: target}}
	prober, err := sellermarket.NewProber(client)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := sellermarket.NewLedgerClient(coord.URL, func() string { return "svc" }, nil)
	if err != nil {
		t.Fatal(err)
	}
	sm := &SellerMarket{Store: store, Vault: vault, Prober: prober, Ledger: ledger, Client: client, Book: sellermarket.NewOrderBook(store, vault, ledger, 0)}
	e := newSellerAPIEnvConfig(t, false, "777", nil, WithSellerMarket(sm))
	op := e.srv.cfg.Coordinator.OperatorKey

	// 1. Empty store + empty ledger returns 200 with empty arrays and ledger_ok=true.
	status, emptyOut := e.do(t, http.MethodGet, "/admin/seller/analytics", op, nil)
	if status != http.StatusOK || emptyOut["ledger_ok"] != true {
		t.Fatalf("empty analytics: status=%d body=%v", status, emptyOut)
	}
	if len(emptyOut["offers"].([]any)) != 0 || len(emptyOut["models"].([]any)) != 0 || len(emptyOut["sellers"].([]any)) != 0 {
		t.Fatalf("expected empty slices on fresh store, got %v", emptyOut)
	}

	// Seed two offers owned by two distinct sellers.
	for i, acct := range []string{"seller_a", "seller_b"} {
		id := "off_" + acct
		sealed, err := vault.Encrypt(sellerAPIKey, id)
		if err != nil {
			t.Fatalf("vault.Encrypt: %v", err)
		}
		if _, err := store.CreateOffer(ctx, sellermarket.Offer{
			ID:                 id,
			SellerAccountID:    acct,
			ProviderID:         "prov_1",
			BaseURL:            "https://example.invalid/v1",
			RouteKind:          "openai_compatible",
			Model:              "deepseek/deepseek-v4.1-flash",
			UpstreamModel:      "deepseek/deepseek-v4.1-flash",
			Status:             sellermarket.OfferStatusActive,
			Healthy:            true,
			PricingMode:        "cost_multiplier",
			CostMultiplierBps:  7000,
			EncryptedKey:       sealed,
			KeyFingerprint:     strings.Repeat(string(rune('a'+i)), 64),
			KeyLast4:           "6789",
			TermsVersion:       "1",
			AckProviderTermsAt: time.Now().UTC(),
			AckPersistsStateAt: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("CreateOffer %s: %v", acct, err)
		}
	}

	// 2. Accounts failure + subset Summary failure: ledger_ok=false, healthy seller keeps Summary track fallback, failing seller gets ledger_error=true.
	mu.Lock()
	failAccounts = true
	failSeller = "seller_b"
	mu.Unlock()
	status, partialOut := e.do(t, http.MethodGet, "/admin/seller/analytics", op, nil)
	if status != http.StatusOK || partialOut["ledger_ok"] != false {
		t.Fatalf("partial ledger failure: status=%d body=%v", status, partialOut)
	}
	sellers := partialOut["sellers"].([]any)
	if len(sellers) != 2 {
		t.Fatalf("expected 2 sellers, got %v", sellers)
	}
	if sellers[0].(map[string]any)["seller_account_id"] != "seller_a" || sellers[0].(map[string]any)["track"] != sellermarket.SellerTrackOpen {
		t.Fatalf("expected seller_a with Summary track fallback, got %v", sellers[0])
	}
	if sellers[1].(map[string]any)["seller_account_id"] != "seller_b" || sellers[1].(map[string]any)["ledger_error"] != true {
		t.Fatalf("expected seller_b with ledger_error=true, got %v", sellers[1])
	}

	// 3. Real concurrent overlap: 2 HTTP requests enter and block on Accounts while a 3rd gets 503 seller_analytics_busy.
	entered := make(chan struct{}, adminAnalyticsMaxInFlight)
	release := make(chan struct{})
	mu.Lock()
	failAccounts = false
	failSeller = ""
	onAccounts = func(w http.ResponseWriter, r *http.Request) bool {
		entered <- struct{}{}
		<-release
		return false
	}
	mu.Unlock()

	var wg sync.WaitGroup
	results := make([]int, adminAnalyticsMaxInFlight)
	for i := range adminAnalyticsMaxInFlight {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/admin/seller/analytics", nil)
			req.Header.Set("Authorization", "Bearer "+op)
			rec := httptest.NewRecorder()
			e.h.ServeHTTP(rec, req)
			results[idx] = rec.Code
		}(i)
		<-entered
	}
	status, busyOut := e.do(t, http.MethodGet, "/admin/seller/analytics", op, nil)
	if status != http.StatusServiceUnavailable || errCode(busyOut) != "seller_analytics_busy" {
		close(release)
		wg.Wait()
		t.Fatalf("expected 503 seller_analytics_busy during 2 concurrent calls, got %d %v", status, busyOut)
	}
	close(release)
	wg.Wait()
	for i, code := range results {
		if code != http.StatusOK {
			t.Fatalf("concurrent request %d returned %d want 200", i, code)
		}
	}
	if got := sm.analyticsInFlight.Load(); got != 0 {
		t.Fatalf("analyticsInFlight after concurrent completion=%d want 0", got)
	}

	// 4. Mid-fanout HTTP request cancellation during Ledger.Summary aborts with 503 seller_analytics_failed instead of returning partial 200.
	cctx, cancel := context.WithCancel(context.Background())
	var cancelledOnce atomic.Bool
	mu.Lock()
	onAccounts = nil
	onSummary = func(w http.ResponseWriter, r *http.Request, acct string) bool {
		if cancelledOnce.CompareAndSwap(false, true) {
			cancel()
		}
		<-r.Context().Done()
		w.WriteHeader(http.StatusRequestTimeout)
		return true
	}
	mu.Unlock()

	req := httptest.NewRequest(http.MethodGet, "/admin/seller/analytics", nil).WithContext(cctx)
	req.Header.Set("Authorization", "Bearer "+op)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	var cancelBody map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &cancelBody)
	if rec.Code != http.StatusServiceUnavailable || errCode(cancelBody) != "seller_analytics_failed" {
		t.Fatalf("expected 503 seller_analytics_failed on mid-fanout cancel, got %d %v", rec.Code, cancelBody)
	}
}
