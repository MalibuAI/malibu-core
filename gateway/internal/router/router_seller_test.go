package router

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/sellermarket"
)

const (
	sellerTestModel  = "deepseek/deepseek-v4.1-flash-uncensored"
	sellerTestKey    = "sk-seller-test-0123456789abcdef"
	sellerTestPayout = "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
)

// waitFor polls cond (seller store writes are async).
func waitFor(t *testing.T, cond func() bool) bool {
	t.Helper()
	for i := 0; i < 100; i++ {
		if cond() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return cond()
}

func (e *sellerTestEnv) offer() sellermarket.Offer {
	o, _ := e.store.GetOfferForAccount(context.Background(), "seller_wallet_test", "off_1")
	return o
}

// sellerRewriteTransport sends allowlisted seller hosts to a local test server.
type sellerRewriteTransport struct {
	target *url.URL
	hosts  atomic.Value
}

func (t *sellerRewriteTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	t.hosts.Store(r.URL.Host)
	out := r.Clone(r.Context())
	out.URL.Scheme, out.URL.Host = t.target.Scheme, t.target.Host
	return http.DefaultTransport.RoundTrip(out)
}

type sellerTestWallets struct{}

func (sellerTestWallets) Summary(_ context.Context, sa string, _ int) (sellermarket.LedgerSummary, error) {
	return sellermarket.LedgerSummary{SellerAccountID: sa, Wallet: &sellermarket.LedgerWallet{SellerAccountID: sa, PayoutAddress: sellerTestPayout}}, nil
}

type sellerTestEnv struct {
	h          http.Handler
	key        string
	store      *sellermarket.Store
	sellerMode atomic.Value
	// sellerGate releases a "hold" seller stream after its first token.
	sellerGate   chan struct{}
	sellerHits   atomic.Int32
	malibuHits   atomic.Int32
	admit        atomic.Value // routedBillingAdmitResponse
	mu           sync.Mutex
	closes       []routedBillingCloseRequest
	sellerBodies []map[string]any
	sellerAuth   []string
	// holdSellerMode: "ok" (default), "notfound" (coordinator without the
	// route), "conflict", "closed", "badrequest", "unauthorized", "down",
	// "flaky" (first try 503, then ok) or "slow" (ok after holdSellerDelay).
	holdSellerMode  atomic.Value
	holdSellerDelay time.Duration
	// closeRefusesSeller: a close that names a seller is answered 409
	// routed_hold_seller_mismatch (no record while records are required).
	closeRefusesSeller atomic.Bool
	holdSellers        []routedHoldSellerRequest
	holdSellerAuth     []string
	coordEvents        []string // hold-seller / close, in arrival order
}

func (e *sellerTestEnv) lastClose(t *testing.T) routedBillingCloseRequest {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.closes) == 0 {
		t.Fatal("no routed close")
	}
	return e.closes[len(e.closes)-1]
}

func newSellerTestEnv(t *testing.T, mutate ...func(*config.Config)) *sellerTestEnv {
	t.Helper()
	e := &sellerTestEnv{sellerGate: make(chan struct{})}
	e.sellerMode.Store("ok")
	e.holdSellerMode.Store("ok")
	e.admit.Store(routedBillingAdmitResponse{
		HoldID: "rh_seller", Funding: "prepaid", Day: "2026-12-14", BoundCredits: 5000,
		PromptRatePerMtok: 1_000_000, PromptCacheHitRatePerMtok: 0, CompletionRateMtok: 2_000_000, GlobalMultiplierPPM: 1_000_000,
	})
	completionWithUsage := func(w http.ResponseWriter, stream bool, content, usage string) {
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"`+content+`"}}]}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]`+usage+`}`+"\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"`+content+`"},"finish_reason":"stop"}]`+usage+`}`)
	}
	const goodUsage = `,"usage":{"prompt_tokens":100,"completion_tokens":50,"total_tokens":150}`
	completion := func(w http.ResponseWriter, stream bool, content string) {
		completionWithUsage(w, stream, content, goodUsage)
	}
	malibu := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.malibuHits.Add(1)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		completion(w, body["stream"] == true, "from malibu")
	}))
	t.Cleanup(malibu.Close)
	seller := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.sellerHits.Add(1)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		e.mu.Lock()
		e.sellerBodies = append(e.sellerBodies, body)
		e.sellerAuth = append(e.sellerAuth, r.URL.Path+" "+r.Header.Get("Authorization"))
		e.mu.Unlock()
		switch mode := e.sellerMode.Load().(string); mode {
		case "ok":
			completion(w, body["stream"] == true, "from seller")
		case "hold":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"from seller"}}]}`+"\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-e.sellerGate:
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, `data: {"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]`+goodUsage+`}`+"\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case "nousage":
			completionWithUsage(w, body["stream"] == true, "from seller", "")
		case "absurd":
			completionWithUsage(w, body["stream"] == true, "from seller", `,"usage":{"prompt_tokens":1000000000,"completion_tokens":50}`)
		case "garbage":
			_, _ = io.WriteString(w, "this is not json")
		case "noquota":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"You exceeded your current quota","type":"insufficient_quota","code":"insufficient_quota"}}`)
		default:
			http.Error(w, "seller upstream error", map[string]int{"429": 429, "400": 400, "500": 500}[mode])
		}
	}))
	t.Cleanup(seller.Close)
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/routed-billing/admit":
			writeJSON(w, http.StatusOK, e.admit.Load().(routedBillingAdmitResponse))
		case routedHoldSellerPath:
			var hs routedHoldSellerRequest
			_ = json.NewDecoder(r.Body).Decode(&hs)
			e.mu.Lock()
			e.holdSellers = append(e.holdSellers, hs)
			e.holdSellerAuth = append(e.holdSellerAuth, r.Header.Get("Authorization"))
			e.coordEvents = append(e.coordEvents, "hold-seller")
			tries := len(e.holdSellers)
			e.mu.Unlock()
			switch e.holdSellerMode.Load().(string) {
			case "closed":
				writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]string{"type": "invalid_request_error", "code": "routed_hold_conflict", "message": "x"}})
			case "badrequest":
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": map[string]string{"type": "invalid_request_error", "code": "invalid_request", "message": "x"}})
			case "unauthorized":
				writeJSON(w, http.StatusUnauthorized, map[string]any{"error": map[string]string{"type": "authentication_error", "code": "unauthorized", "message": "x"}})
			case "flaky":
				if tries == 1 {
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
				} else {
					writeJSON(w, http.StatusOK, hs)
				}
			case "slow":
				time.Sleep(e.holdSellerDelay)
				e.mu.Lock()
				e.coordEvents = append(e.coordEvents, "hold-seller-done")
				e.mu.Unlock()
				writeJSON(w, http.StatusOK, hs)
			case "notfound":
				writeJSON(w, http.StatusNotFound, map[string]any{"error": map[string]string{"type": "invalid_request_error", "code": "not_found", "message": "Not found"}})
			case "conflict":
				writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]string{"type": "invalid_request_error", "code": "routed_hold_seller_mismatch", "message": "x"}})
			case "down":
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
			default:
				writeJSON(w, http.StatusOK, hs)
			}
		case "/internal/routed-billing/close":
			var c routedBillingCloseRequest
			_ = json.NewDecoder(r.Body).Decode(&c)
			e.mu.Lock()
			e.closes = append(e.closes, c)
			e.coordEvents = append(e.coordEvents, "close")
			e.mu.Unlock()
			if e.closeRefusesSeller.Load() && (c.SupplierOfferID != "" || c.SellerAccountID != "") {
				writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]string{"type": "invalid_request_error", "code": "routed_hold_seller_mismatch", "message": "x"}})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 200, "settle_reason": c.SettleReason})
		default:
			writeJSON(w, http.StatusOK, map[string]any{})
		}
	}))
	t.Cleanup(coord.Close)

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
	o := sellermarket.Offer{
		ID: "off_1", SellerAccountID: "seller_wallet_test", ProviderID: "openai", BaseURL: "https://api.openai.com/v1",
		RouteKind: sellermarket.RouteKindOpenAI, Model: sellerTestModel, UpstreamModel: "seller-upstream-model",
		KeyFingerprint: "fp1", KeyLast4: "cdef", PricingMode: sellermarket.PricingModeCostMultiplier, CostMultiplierBps: 7000,
		TermsVersion: sellermarket.SellerTermsVersion, AckProviderTermsAt: time.Unix(1_700_000_000, 0), AckPersistsStateAt: time.Unix(1_700_000_000, 0),
	}
	if o.EncryptedKey, err = vault.Encrypt(sellerTestKey, sellermarket.OfferAAD(o.SellerAccountID, o.ID, o.ProviderID, o.BaseURL)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateOffer(ctx, o); err != nil {
		t.Fatal(err)
	}
	e.store = store
	book := sellermarket.NewOrderBook(store, vault, sellerTestWallets{}, 0)
	if err := book.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	target, _ := url.Parse(seller.URL)
	client := &http.Client{Transport: &sellerRewriteTransport{target: target}}

	base := testRouterBackendConfig(coord.URL, malibu.URL)
	h, gwStore, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		base(c)
		for _, m := range mutate {
			m(c)
		}
	}, WithSellerMarketplace(book, client))
	e.h = h
	e.key = createAccountAndKey(t, gwStore, cfg, "acct-buyer")
	return e
}

func (e *sellerTestEnv) call(t *testing.T, stream bool, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	body := `{"model":"` + sellerTestModel + `","max_tokens":256,"messages":[{"role":"user","content":"hi"}]`
	if stream {
		body += `,"stream":true`
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body+"}"))
	req.Header.Set("Authorization", "Bearer "+e.key)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func TestSellerOfferServesEligibleRequestAndAttributesClose(t *testing.T) {
	for _, stream := range []bool{false, true} {
		e := newSellerTestEnv(t)
		rec := e.call(t, stream, nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "from seller") || rec.Header().Get(sellerSupplierHeader) != "marketplace" {
			t.Fatalf("stream=%v status=%d body=%s", stream, rec.Code, rec.Body.String())
		}
		if e.malibuHits.Load() != 0 || e.sellerHits.Load() != 1 {
			t.Fatalf("hits malibu=%d seller=%d", e.malibuHits.Load(), e.sellerHits.Load())
		}
		c := e.lastClose(t)
		// gross 100*1+50*2 = 200; 70% quote (30% discount).
		if c.SettleReason != "completed" || c.SupplierOfferID != "off_1" || c.SellerAccountID != "seller_wallet_test" ||
			c.SellerPayoutAddress != sellerTestPayout || c.SellerEarnedCredits != 140 {
			t.Fatalf("stream=%v close attribution: %+v", stream, c)
		}
		e.mu.Lock()
		body, auth := e.sellerBodies[0], e.sellerAuth[0]
		e.mu.Unlock()
		if auth != "/v1/chat/completions Bearer "+sellerTestKey || body["model"] != "seller-upstream-model" {
			t.Fatalf("seller request: %q model=%v", auth, body["model"])
		}
		if _, ok := body["prompt_cache_key"]; ok {
			t.Fatal("buyer-derived prompt_cache_key sent to seller")
		}
		if !waitFor(t, func() bool { return e.offer().DailySpentCredits == 200 }) || e.offer().ConsecutiveFailures != 0 {
			t.Fatalf("spend/health after serve: %+v", e.offer())
		}
	}
}

func TestSellerOfferFailureFallsThroughWithoutBuyerError(t *testing.T) {
	cases := []struct {
		mode     string
		penalize bool
		status   int
	}{{"429", true, 429}, {"noquota", true, 402}, {"500", true, 500}, {"400", false, 400}, {"garbage", true, 502}, {"nousage", true, 502}, {"absurd", true, 502}}
	for _, tc := range cases {
		e := newSellerTestEnv(t)
		e.sellerMode.Store(tc.mode)
		rec := e.call(t, false, nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "from malibu") {
			t.Fatalf("mode=%s status=%d body=%s", tc.mode, rec.Code, rec.Body.String())
		}
		if c := e.lastClose(t); c.SupplierOfferID != "" || c.SellerEarnedCredits != 0 || c.SellerPayoutAddress != "" {
			t.Fatalf("mode=%s Malibu-served close carries seller fields: %+v", tc.mode, c)
		}
		penalized := waitFor(t, func() bool { o := e.offer(); return o.ConsecutiveFailures == 1 && o.LastErrorStatus == tc.status })
		if penalized != tc.penalize {
			t.Fatalf("mode=%s offer health: %+v", tc.mode, e.offer())
		}
		if e.offer().DailySpentCredits != 0 {
			t.Fatalf("mode=%s seller spend recorded for Malibu-served request", tc.mode)
		}
	}
}

func TestSellerOfferSkippedForIneligibleRequests(t *testing.T) {
	cases := []struct {
		name  string
		admit func(*routedBillingAdmitResponse)
		hdr   map[string]string
	}{
		{"allowance funding", func(a *routedBillingAdmitResponse) { a.Funding = "allowance" }, nil},
		{"stripe funded", func(a *routedBillingAdmitResponse) { a.StripeFunded = true }, nil},
		{"promo credit", func(a *routedBillingAdmitResponse) { a.PromoBoundCredits = 10 }, nil},
		{"wholesale", func(a *routedBillingAdmitResponse) { a.WholesaleApplied = true }, nil},
		{"privacy sort", nil, map[string]string{"X-Malibu-Sort": "privacy"}},
		{"trust tier", nil, map[string]string{"X-Malibu-Trust": "zdr"}},
	}
	for _, tc := range cases {
		e := newSellerTestEnv(t)
		if tc.admit != nil {
			a := e.admit.Load().(routedBillingAdmitResponse)
			tc.admit(&a)
			e.admit.Store(a)
		}
		_ = e.call(t, false, tc.hdr)
		if e.sellerHits.Load() != 0 {
			t.Fatalf("%s: seller offer used", tc.name)
		}
	}
}

func TestSellerRouteEligibleRequiresPoolPrivacyAndNonTEE(t *testing.T) {
	ok, m := routedBillingAdmitResponse{Funding: "prepaid"}, config.RouterBackendModelConfig{ID: sellerTestModel}
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	tee := config.RouterBackendModelConfig{ID: "m", EHBPEnabled: true, EHBPUpstreamURL: "https://tee.example/v1"}
	if sellerRouteEligible(r, tee, ok, "", false, false, false, false) || sellerRouteEligible(r, m, ok, "", true, false, false, false) ||
		sellerRouteEligible(r, m, ok, "", false, true, false, false) || sellerRouteEligible(r, m, ok, "", false, false, true, false) ||
		sellerRouteEligible(r, m, ok, "", false, false, false, true) {
		t.Fatal("TEE, wholesale, video, Anthropic-native and logprobs requests must be ineligible")
	}
	r.Header.Set(privacyClassHeader, "strict")
	if sellerRouteEligible(r, m, ok, "", false, false, false, false) {
		t.Fatal("privacy class must be ineligible")
	}
}

func TestEstimateRoutedGrossCreditsMirrorsCoordinator(t *testing.T) {
	a := routedBillingAdmitResponse{BoundCredits: 1000, PromptRatePerMtok: 3, PromptCacheHitRatePerMtok: 1, CompletionRateMtok: 7, GlobalMultiplierPPM: 1_500_000}
	// ((10-4)*3 + 4*1 + 5*7) * 1.5e6 / 1e12, ceiling => 1
	const big = int64(1) << 40
	if got := estimateRoutedGrossCredits(a, 10, 4, 5, false, false, big, big); got != 1 {
		t.Fatalf("tiny gross = %d", got)
	}
	a.PromptRatePerMtok, a.CompletionRateMtok, a.GlobalMultiplierPPM = 1_000_000, 2_000_000, 1_000_000
	if got := estimateRoutedGrossCredits(a, 100, 0, 50, false, false, big, big); got != 200 {
		t.Fatalf("gross = %d", got)
	}
	if got := estimateRoutedGrossCredits(a, 150, 0, 80, false, false, 100, 50); got != 200 {
		t.Fatalf("per-count hold clamps not applied: %d", got)
	}
	if estimateRoutedGrossCredits(a, 1_000_000, 0, 0, false, false, big, big) != 1000 || estimateRoutedGrossCredits(a, 0, 0, 0, true, false, big, big) != 1000 {
		t.Fatal("gross must cap at, and use_bound must charge, the bound")
	}
	// Observed UseBound quotes off uncached (prompt, 0, comp) capped at bound,
	// and fails closed to BoundCredits when both counts are <= 0.
	a.PromptCacheHitRatePerMtok = 100_000
	if got := estimateRoutedGrossCredits(a, 100, 90, 50, true, true, 1000, 1000); got != 200 {
		t.Fatalf("observed use_bound must ignore cache and quote 200, got %d", got)
	}
	if got := estimateRoutedGrossCredits(a, 0, 0, 0, true, true, 1000, 1000); got != 1000 {
		t.Fatalf("observed use_bound with (0,0) must fail closed to bound 1000, got %d", got)
	}
	// Half-zero prompt on positive-prompt hold, mixed-sign negatives, and post-clamp (0,0) fail closed.
	for _, tc := range []struct{ p, c, maxP, maxC int64 }{
		{0, 5, 1000, 1000},
		{-5, 5, 1000, 1000},
		{100, -1, 1000, 1000},
		{100, 0, 0, 1000},
	} {
		if got := estimateRoutedGrossCredits(a, tc.p, 0, tc.c, true, true, tc.maxP, tc.maxC); got != 1000 {
			t.Fatalf("observed use_bound (%d,%d) bounds (%d,%d) must fail closed to 1000, got %d", tc.p, tc.c, tc.maxP, tc.maxC, got)
		}
	}
	// Cache-write surcharge preserved on observed use_bound.
	cw := a
	cw.PromptCacheWritePPM = 1_250_000
	if got := estimateRoutedGrossCredits(cw, 100, 90, 50, true, true, 1000, 1000); got != 225 {
		t.Fatalf("observed use_bound cache_write = %d, want 225 (100*1.25 + 50*2)", got)
	}
	// Zero-bound Unlimited/free returns 0; non-positive rates on observed use_bound fail closed to bound.
	zeroBound := a
	zeroBound.BoundCredits = 0
	if got := estimateRoutedGrossCredits(zeroBound, 100, 0, 50, true, true, 1000, 1000); got != 0 {
		t.Fatalf("observed use_bound with BoundCredits=0 = %d, want 0", got)
	}
	noRate := a
	noRate.PromptRatePerMtok = 0
	if got := estimateRoutedGrossCredits(noRate, 100, 0, 50, true, true, 1000, 1000); got != 1000 {
		t.Fatalf("observed use_bound with zero rate = %d, want fail-closed 1000", got)
	}
	if got := estimateRoutedGrossCredits(a, 1_000_000, 0, 0, true, true, big, big); got != 1000 {
		t.Fatalf("observed use_bound must cap at bound 1000, got %d", got)
	}
}

func TestSellerStreamWithoutTrustworthyUsageSettlesAtZero(t *testing.T) {
	for _, mode := range []string{"nousage", "absurd"} {
		e := newSellerTestEnv(t)
		e.sellerMode.Store(mode)
		rec := e.call(t, true, nil)
		if !strings.Contains(rec.Body.String(), "from seller") {
			t.Fatalf("%s: body=%s", mode, rec.Body.String())
		}
		c := e.lastClose(t)
		if c.UseBound || c.PromptTokens != 0 || c.CompletionTokens != 0 || c.SupplierOfferID != "" || c.SellerEarnedCredits != 0 {
			t.Fatalf("%s: close must settle at zero without attribution: %+v", mode, c)
		}
		if !waitFor(t, func() bool { return e.offer().ConsecutiveFailures == 1 }) {
			t.Fatalf("%s: offer health %+v", mode, e.offer())
		}
	}
}

func TestSellerSettlementPolicy(t *testing.T) {
	// Buyer left before usage: bound charge kept and attributed.
	if _, _, _, _, bound, attr, _ := sellerSettlement(0, 0, 0, 0, true, "client_disconnect_without_usage", 100, 50, 0); !bound || attr {
		t.Fatal("buyer disconnect keeps the bound charge and pays the seller nothing")
	}
	// Seller-caused bound close: zero, unattributed.
	if p, _, c, _, bound, attr, _ := sellerSettlement(0, 0, 0, 0, true, "stream_incomplete", 100, 50, 0); bound || attr || p != 0 || c != 0 {
		t.Fatal("seller-caused bound close must settle at zero")
	}
	// Measured and plausible: charged and attributed; implausible: zero and flagged.
	if _, _, c, _, bound, attr, bad := sellerSettlement(90, 0, 40, 0, false, "stream_error_with_usage", 100, 50, 2); bound || !attr || bad || c != 40 {
		t.Fatal("measured usage must be attributed")
	}
	if _, _, _, _, _, attr, bad := sellerSettlement(100000, 0, 40, 0, false, "completed", 100, 50, 0); attr || !bad {
		t.Fatal("implausible usage must be flagged")
	}
	if _, _, c, _, _, _, _ := sellerSettlement(90, 0, 120, 0, false, "completed", 100, 200, 20); c != 74 {
		t.Fatalf("completion must be capped by delivered text: %d", c)
	}
}

func TestSellerClientRefusesRedirects(t *testing.T) {
	m := &routerBackendManager{}
	if m.SetSellerMarketplace(&sellermarket.OrderBook{}, &http.Client{}); m.sellerMarketplace().client.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatal("seller egress followed a redirect")
	}
}

// The serving seller is recorded on the hold with the payout credential
// before the close, and the close names exactly that seller.
func TestSellerRecordedOnHoldBeforeClose(t *testing.T) {
	const payoutTok = "gw-payout-token-0123456789abcdefABCDEF"
	for _, stream := range []bool{false, true} {
		e := newSellerTestEnv(t, func(c *config.Config) { c.Coordinator.PayoutToken = payoutTok })
		if rec := e.call(t, stream, nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "from seller") {
			t.Fatalf("stream=%v status=%d body=%s", stream, rec.Code, rec.Body.String())
		}
		c := e.lastClose(t)
		e.mu.Lock()
		hs, auth, events := e.holdSellers, e.holdSellerAuth, append([]string(nil), e.coordEvents...)
		e.mu.Unlock()
		if len(hs) != 1 || hs[0].HoldID != "rh_seller" || hs[0].SupplierOfferID != "off_1" || hs[0].SellerAccountID != "seller_wallet_test" || hs[0].SellerPayoutAddress != sellerTestPayout {
			t.Fatalf("stream=%v hold-seller: %+v", stream, hs)
		}
		if auth[0] != "Bearer "+payoutTok {
			t.Fatalf("stream=%v hold-seller sent %q, want the payout credential", stream, auth[0])
		}
		if len(events) < 2 || events[0] != "hold-seller" || events[len(events)-1] != "close" {
			t.Fatalf("stream=%v order: %v", stream, events)
		}
		if c.SupplierOfferID != hs[0].SupplierOfferID || c.SellerAccountID != hs[0].SellerAccountID || c.SellerPayoutAddress != hs[0].SellerPayoutAddress || c.SellerEarnedCredits <= 0 {
			t.Fatalf("stream=%v close %+v does not name the recorded seller", stream, c)
		}
	}
}

// A coordinator without the route settles the seller from the close as
// before, and so does a record with no definite outcome (the coordinator
// decides). A 4xx refusal serves the buyer and closes without seller
// attribution, and the request does not use up the offer's daily cap. A
// transport error, 5xx or other non-200, non-4xx answer is tried once more.
func TestSellerHoldRecordFallbacks(t *testing.T) {
	for _, tc := range []struct {
		mode       string
		attributed bool
		tries      int
	}{
		{"notfound", true, 1},
		{"flaky", true, 2},
		{"conflict", false, 1},
		{"closed", false, 1},
		{"badrequest", false, 1},
		{"unauthorized", false, 1},
		{"down", true, 2}, // unknown outcome after the retry
	} {
		for _, stream := range []bool{false, true} {
			e := newSellerTestEnv(t)
			e.holdSellerMode.Store(tc.mode)
			rec := e.call(t, stream, nil)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "from seller") {
				t.Fatalf("%s stream=%v: status=%d body=%s", tc.mode, stream, rec.Code, rec.Body.String())
			}
			c := e.lastClose(t)
			e.mu.Lock()
			tries := len(e.holdSellers)
			e.mu.Unlock()
			if tries != tc.tries {
				t.Fatalf("%s stream=%v: %d record tries, want %d", tc.mode, stream, tries, tc.tries)
			}
			if got := c.SupplierOfferID != ""; got != tc.attributed {
				t.Fatalf("%s stream=%v: attributed=%v, want %v (%+v)", tc.mode, stream, got, tc.attributed, c)
			}
			if !tc.attributed && (c.SellerAccountID != "" || c.SellerPayoutAddress != "" || c.SellerEarnedCredits != 0) {
				t.Fatalf("%s stream=%v: seller fields left on close: %+v", tc.mode, stream, c)
			}
			if tc.attributed && (c.SellerAccountID != "seller_wallet_test" || c.SellerPayoutAddress != sellerTestPayout) {
				t.Fatalf("%s stream=%v: close does not name the serving seller: %+v", tc.mode, stream, c)
			}
			if c.PromptTokens != 100 || c.CompletionTokens == 0 {
				t.Fatalf("%s stream=%v: buyer usage not closed: %+v", tc.mode, stream, c)
			}
			if tc.attributed {
				if !waitFor(t, func() bool { return e.offer().DailySpentCredits == 200 }) {
					t.Fatalf("%s stream=%v: spend %d", tc.mode, stream, e.offer().DailySpentCredits)
				}
			} else if time.Sleep(100 * time.Millisecond); e.offer().DailySpentCredits != 0 {
				t.Fatalf("%s stream=%v: spend %d counted for an unpaid request", tc.mode, stream, e.offer().DailySpentCredits)
			}
		}
	}
}

// A record still running when the close's wait ends is an unknown outcome:
// the close names the seller and the coordinator decides.
func TestSellerHoldRecordCloseWaitBounded(t *testing.T) {
	prevWait := holdSellerCloseWait
	holdSellerCloseWait = 50 * time.Millisecond
	t.Cleanup(func() { holdSellerCloseWait = prevWait })
	for _, stream := range []bool{false, true} {
		e := newSellerTestEnv(t)
		e.holdSellerDelay = 400 * time.Millisecond
		e.holdSellerMode.Store("slow")
		start := time.Now()
		rec := e.call(t, stream, nil)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "from seller") {
			t.Fatalf("stream=%v: status=%d body=%s", stream, rec.Code, rec.Body.String())
		}
		c := e.lastClose(t)
		if c.SupplierOfferID != "off_1" || c.SellerAccountID != "seller_wallet_test" {
			t.Fatalf("stream=%v: close %+v does not name the serving seller", stream, c)
		}
		if d := time.Since(start); d >= 400*time.Millisecond {
			t.Fatalf("stream=%v: close waited %v for the record", stream, d)
		}
	}
}

// A close that names no seller (untrustworthy seller usage) still waits for
// the record, so it cannot overtake it and turn it into a refusal.
func TestSellerUnattributedCloseWaitsForRecord(t *testing.T) {
	e := newSellerTestEnv(t)
	e.sellerMode.Store("absurd")
	e.holdSellerDelay = 300 * time.Millisecond
	e.holdSellerMode.Store("slow")
	failedBefore := sellerMetrics.holdSellerFailed.Load()
	if rec := e.call(t, true, nil); !strings.Contains(rec.Body.String(), "from seller") {
		t.Fatalf("body=%s", rec.Body.String())
	}
	if c := e.lastClose(t); c.SupplierOfferID != "" || c.SellerEarnedCredits != 0 {
		t.Fatalf("close must name no seller: %+v", c)
	}
	e.mu.Lock()
	events := append([]string(nil), e.coordEvents...)
	e.mu.Unlock()
	done, closed := slices.Index(events, "hold-seller-done"), slices.Index(events, "close")
	if done < 0 || closed < 0 || done > closed {
		t.Fatalf("close did not wait for the record: %v", events)
	}
	if sellerMetrics.holdSellerFailed.Load() != failedBefore {
		t.Fatal("record counted as refused")
	}
}

// A seller the coordinator refuses at close (no record while records are
// required) is dropped from the close: the buyer's usage settles and the
// request does not use up the offer's daily cap.
func TestSellerRefusedAtCloseSettlesBuyer(t *testing.T) {
	for _, stream := range []bool{false, true} {
		e := newSellerTestEnv(t)
		e.holdSellerMode.Store("down")
		e.closeRefusesSeller.Store(true)
		rec := e.call(t, stream, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("stream=%v: status=%d body=%s", stream, rec.Code, rec.Body.String())
		}
		e.mu.Lock()
		closes := append([]routedBillingCloseRequest(nil), e.closes...)
		e.mu.Unlock()
		if len(closes) != 2 || closes[0].SupplierOfferID == "" || closes[1].SupplierOfferID != "" || closes[1].SellerEarnedCredits != 0 {
			t.Fatalf("stream=%v: closes %+v, want a seller close then a seller-less one", stream, closes)
		}
		if closes[1].PromptTokens != 100 || closes[1].CompletionTokens == 0 {
			t.Fatalf("stream=%v: buyer usage not closed: %+v", stream, closes[1])
		}
		if time.Sleep(100 * time.Millisecond); e.offer().DailySpentCredits != 0 {
			t.Fatalf("stream=%v: spend %d counted for an unpaid request", stream, e.offer().DailySpentCredits)
		}
	}
}

// The record is not tied to the buyer's connection.
func TestSellerHoldRecordOutlivesRequestContext(t *testing.T) {
	var hits atomic.Int32
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != routedHoldSellerPath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		hits.Add(1)
		var hs routedHoldSellerRequest
		_ = json.NewDecoder(r.Body).Decode(&hs)
		writeJSON(w, http.StatusOK, hs)
	}))
	t.Cleanup(coordSrv.Close)
	srv := &Server{cfg: config.Config{Coordinator: config.CoordinatorConfig{BuyerURL: coordSrv.URL, ServiceToken: "svc-tok"}}}
	sv := &sellerServed{lease: sellermarket.Lease{Offer: sellermarket.Offer{ID: "off_1", SellerAccountID: "acct_s"}, PayoutAddress: sellerTestPayout}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	srv.startHoldSellerRecord(ctx, "rh_ctx", sv)
	if !sv.resolveHoldSeller() || sv.recordedOfferID != "off_1" || sv.recordedSellerAccountID != "acct_s" || sv.recordedPayoutAddress != sellerTestPayout {
		t.Fatalf("record not resolved as recorded: %+v", sv)
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("record tries %d, want 1 (a cancelled request must not cancel it)", n)
	}
}

func TestHoldSellerOutcomeUnknown(t *testing.T) {
	for _, tc := range []struct {
		call    coordinatorBillingCall
		unknown bool
	}{
		{coordinatorBillingCall{transportFailed: true}, true},
		{coordinatorBillingCall{status: 200}, false},
		{coordinatorBillingCall{status: 204}, true},
		{coordinatorBillingCall{status: 302}, true},
		{coordinatorBillingCall{status: 400}, false},
		{coordinatorBillingCall{status: 401}, false},
		{coordinatorBillingCall{status: 409}, false},
		{coordinatorBillingCall{status: 429}, false},
		{coordinatorBillingCall{status: 500}, true},
		{coordinatorBillingCall{status: 503}, true},
	} {
		if got := holdSellerOutcomeUnknown(tc.call); got != tc.unknown {
			t.Errorf("%+v: unknown=%v, want %v", tc.call, got, tc.unknown)
		}
	}
	if got := cutHoldSellerLogValue(strings.Repeat("x", 300)); len(got) != 256 {
		t.Fatalf("cut to %d bytes", len(got))
	}
}

func TestIsExactCoordinatorNotFoundBody(t *testing.T) {
	if !isExactCoordinatorNotFoundBody([]byte(`{"error":{"type":"invalid_request_error","code":"not_found","message":"Not found"}}`)) {
		t.Fatal("expected exact coordinator 404 body to match")
	}
	for _, body := range []string{
		`{"error":{"code":"not_found"}}`,
		`{"error":{"type":"invalid_request_error","code":"not_found","message":"upstream missing"}}`,
		`{"error":{"type":"invalid_request_error","code":"not_found","message":"Not found"},"extra":1}`,
		`{"error":{"type":"invalid_request_error","code":"not_found","message":"Not found","retryable":false}}`,
		`{"error":{"type":"invalid_request_error","code":"not_found","message":"Not found"}}{}`,
		`not found`,
		`{}`,
	} {
		if isExactCoordinatorNotFoundBody([]byte(body)) {
			t.Fatalf("expected non-exact 404 body to be rejected: %s", body)
		}
	}
}

func TestSellerCloseAttributionReusesRecordedValues(t *testing.T) {
	sv := &sellerServed{
		attributable:            true,
		recordedOfferID:         "offer-recorded",
		recordedSellerAccountID: "acct-recorded",
		recordedPayoutAddress:   "0x1111111111111111111111111111111111111111",
	}
	// Mutate lease values after recording to simulate a wallet/offer rebind.
	sv.lease.Offer.ID = "offer-mutated"
	sv.lease.Offer.SellerAccountID = "acct-mutated"
	sv.lease.PayoutAddress = "0x2222222222222222222222222222222222222222"
	var req routedBillingCloseRequest
	sellerCloseAttribution(&req, sv, routedBillingAdmitResponse{}, 100, 100)
	if req.SupplierOfferID != "offer-recorded" || req.SellerAccountID != "acct-recorded" || req.SellerPayoutAddress != "0x1111111111111111111111111111111111111111" {
		t.Fatalf("close did not reuse recorded values: %+v", req)
	}
}

func TestCloseRoutedBillingRetriesWithoutSellerOnMismatch(t *testing.T) {
	var mu sync.Mutex
	var closes []routedBillingCloseRequest
	coordSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != routedBillingClosePath {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var req routedBillingCloseRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		closes = append(closes, req)
		mu.Unlock()
		if req.SupplierOfferID != "" || req.SellerAccountID != "" {
			writeJSON(w, http.StatusConflict, map[string]any{"error": map[string]string{
				"type": "invalid_request_error", "code": "routed_hold_seller_mismatch", "message": "mismatch",
			}})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"gross_credits": 42})
	}))
	t.Cleanup(coordSrv.Close)
	srv := &Server{
		cfg:           config.Config{Coordinator: config.CoordinatorConfig{BuyerURL: coordSrv.URL, ServiceToken: "svc-tok"}},
		routerBackend: &routerBackendManager{billingClient: coordSrv.Client()},
	}
	resp, cErr := srv.closeRoutedBillingWithResponse(context.Background(), routedBillingCloseRequest{
		HoldID:              "rh_mismatch",
		PromptTokens:        100,
		CompletionTokens:    20,
		SettleReason:        "completed",
		SupplierOfferID:     "off_1",
		SellerAccountID:     "acct_s",
		SellerPayoutAddress: "0x1111111111111111111111111111111111111111",
		SellerEarnedCredits: 10,
	})
	if cErr != nil || resp.GrossCredits != 42 {
		t.Fatalf("resp=%+v err=%v, want gross_credits=42", resp, cErr)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(closes) != 2 {
		t.Fatalf("closes=%+v, want 2 attempts", closes)
	}
	if closes[1].SupplierOfferID != "" || closes[1].SellerAccountID != "" || closes[1].SellerPayoutAddress != "" || closes[1].SellerEarnedCredits != 0 {
		t.Fatalf("retry left seller fields: %+v", closes[1])
	}
}
