package router

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// TestFreeTierAccountConcurrencyCapAndFundedLift verifies that a regular
// GitHub free account is capped at quotas.free_account_concurrency (2)
// concurrent slots (3rd gets 429 account_concurrency_exceeded), while a funded
// account (with spendable balance > 0) exceeds 2 cleanly and still retains its
// full 1M free daily quota.
func TestFreeTierAccountConcurrencyCapAndFundedLift(t *testing.T) {
	entered := make(chan struct{}, 8)
	release := make(chan struct{})
	balanceByAccount := map[string]string{
		"acct_free_github": `{"paid":"0.000000","available":"0.000000"}`,
		"acct_paid_github": `{"paid":"10.000000","available":"5.000000"}`,
	}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		jsonHeader := http.Header{"Content-Type": []string{"application/json"}}
		if r.URL.Path == "/internal/prepaid/balance" {
			acct := r.Header.Get(prepaidAccountHeader)
			body := balanceByAccount[acct]
			if body == "" {
				body = `{"paid":"0.000000","available":"0.000000"}`
			}
			return responseWithBody(http.StatusOK, jsonHeader, body), nil
		}
		if r.URL.Path == "/internal/prepaid/deposit-intent" {
			return responseWithBody(http.StatusCreated, jsonHeader, `{"rail":"base_usdc","status":"open"}`), nil
		}
		entered <- struct{}{}
		<-release
		return responseWithBody(http.StatusOK, jsonHeader, retryChatSuccessBody), nil
	})}

	h, store, _, cfg := newRetryHarness(t, client, func(c *config.Config) {
		c.Quotas.AccountConcurrency = 10
		c.Quotas.FreeAccountConcurrency = 2
		c.Quotas.AccountRequestRatePerSecond = 100
		c.Retry503.Enabled = false
	})

	freeKey := createAccountAndKey(t, store, cfg, "acct_free_github")
	paidKey := createAccountAndKey(t, store, cfg, "acct_paid_github")

	// Forged/unfunded deposit intent must NOT lift the free-tier concurrency cap.
	intentReq := httptest.NewRequest(http.MethodPost, "/v1/balance/deposit-intent", strings.NewReader(`{"amount":"1"}`))
	intentReq.Header.Set("Authorization", "Bearer "+freeKey)
	intentReq.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(httptest.NewRecorder(), intentReq)

	// Confirm spendable balance for the paid account via GET /v1/balance.
	balReq := httptest.NewRequest(http.MethodGet, "/v1/balance", nil)
	balReq.Header.Set("Authorization", "Bearer "+paidKey)
	balRec := httptest.NewRecorder()
	h.ServeHTTP(balRec, balReq)
	if balRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/balance paid status=%d body=%s", balRec.Code, balRec.Body.String())
	}

	// Paid account still retains its full daily free quota (never downgraded).
	srv := New(cfg, store, nil, WithHTTPClient(client))
	if got := srv.dailyQuotaForAccount(context.Background(), "acct_paid_github"); got != cfg.Quotas.AccountDailyTokens {
		t.Fatalf("paid account daily quota=%d want %d", got, cfg.Quotas.AccountDailyTokens)
	}

	// Free account: 2 concurrent requests admitted, 3rd gets 429.
	freeDone := make(chan int, 2)
	for i := 1; i <= 2; i++ {
		id := fmt.Sprintf("00000000-0000-4000-8000-00000000100%d", i)
		go func(reqID string) {
			freeDone <- postChat(t, h, freeKey, chatBody(false), map[string]string{"X-Request-ID": reqID}).Code
		}(id)
	}
	for i := 0; i < 2; i++ {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatalf("free request %d never reached upstream", i+1)
		}
	}

	third := postChat(t, h, freeKey, chatBody(false), map[string]string{"X-Request-ID": "00000000-0000-4000-8000-000000001003"})
	if third.Code != http.StatusTooManyRequests || !strings.Contains(third.Body.String(), "account_concurrency_exceeded") {
		close(release)
		t.Fatalf("3rd free concurrent request: status=%d body=%s", third.Code, third.Body.String())
	}

	// Paid account: 3 concurrent requests all admitted cleanly while free slots are occupied.
	paidDone := make(chan int, 3)
	for i := 1; i <= 3; i++ {
		id := fmt.Sprintf("00000000-0000-4000-8000-00000000200%d", i)
		go func(reqID string) {
			paidDone <- postChat(t, h, paidKey, chatBody(false), map[string]string{"X-Request-ID": reqID}).Code
		}(id)
	}
	for i := 0; i < 3; i++ {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			close(release)
			t.Fatalf("paid request %d never reached upstream", i+1)
		}
	}

	close(release)
	for i := 0; i < 2; i++ {
		if code := <-freeDone; code != http.StatusOK {
			t.Fatalf("free request %d status=%d", i+1, code)
		}
	}
	for i := 0; i < 3; i++ {
		if code := <-paidDone; code != http.StatusOK {
			t.Fatalf("paid request %d status=%d", i+1, code)
		}
	}
}

// TestFreeTierStreamWallTimeCapAndPaidUnaffected verifies that a free-tier
// stream is cleanly terminated at timeouts.free_stream_max_seconds while a
// paid/funded stream on the same server runs past that bound and completes.
func TestFreeTierStreamWallTimeCapAndPaidUnaffected(t *testing.T) {
	const paidReqID = "00000000-0000-4000-8000-000000009001"
	var deadlineMu sync.Mutex
	var freeUpstreamDeadline, paidUpstreamDeadline string
	endless := seamStreamingUpstreamCtx(endlessContentStream(100 * time.Millisecond))
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/internal/prepaid/balance" {
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"paid":"10.000000","available":"5.000000"}`), nil
		}
		if r.Header.Get("X-Request-ID") == paidReqID {
			deadlineMu.Lock()
			paidUpstreamDeadline = r.Header.Get(gatewayStreamDeadlineHeader)
			deadlineMu.Unlock()
			// Run for 1.3s (> 1s free cap) and finish cleanly.
			body := "data: {\"id\":\"cmpl-paid\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n"
			time.Sleep(1300 * time.Millisecond)
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"text/event-stream"}}, body), nil
		}
		deadlineMu.Lock()
		freeUpstreamDeadline = r.Header.Get(gatewayStreamDeadlineHeader)
		deadlineMu.Unlock()
		return endless.Transport.RoundTrip(r)
	})}

	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Coordinator.BuyerURL = "http://coordinator.test"
		c.Timeouts.CoordinatorRequestSeconds = 10
		c.Timeouts.StreamCeilingFloorSeconds = 10
		c.Timeouts.StreamCeilingPerTokenMS = 10
		c.Timeouts.StreamCeilingMaxSeconds = 60
		c.Timeouts.FreeStreamMaxSeconds = 1
		c.Timeouts.StreamingIdleMS = 30000
		c.Timeouts.FirstTokenSeconds = 300
	}, WithHTTPClient(client))

	freeKey := createAccountAndKey(t, store, cfg, "acct_free_stream")
	paidKey := createAccountAndKey(t, store, cfg, "acct_paid_stream")

	// Mark paid account as funded via GET /v1/balance.
	balReq := httptest.NewRequest(http.MethodGet, "/v1/balance", nil)
	balReq.Header.Set("Authorization", "Bearer "+paidKey)
	balRec := httptest.NewRecorder()
	h.ServeHTTP(balRec, balReq)
	if balRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/balance paid status=%d", balRec.Code)
	}

	// Free stream must terminate cleanly at the 1s free_stream_max_seconds cap.
	freeStart := time.Now()
	freeResp := postChat(t, h, freeKey, `{"model":"llama","stream":true,"max_tokens":20,"messages":[{"role":"user","content":"hi"}]}`, nil)
	freeElapsed := time.Since(freeStart)
	if freeElapsed < 800*time.Millisecond || freeElapsed > 4*time.Second {
		t.Fatalf("free stream ran %s; want termination near 1s cap", freeElapsed)
	}
	terminal := lastSSEDataFrameBeforeDone(t, freeResp.Body.String())
	if !strings.Contains(terminal, requestTimeoutCode) || !strings.Contains(terminal, "streaming time limit of 1 s") {
		t.Fatalf("free stream terminal=%q want request_timeout naming 1 s limit", terminal)
	}
	deadlineMu.Lock()
	gotFreeDeadline := freeUpstreamDeadline
	deadlineMu.Unlock()
	freeDeadlineMS, err := strconv.ParseInt(gotFreeDeadline, 10, 64)
	if err != nil {
		t.Fatalf("free upstream deadline=%q: %v", gotFreeDeadline, err)
	}
	if got := time.UnixMilli(freeDeadlineMS); got.After(freeStart.Add(2 * time.Second)) {
		t.Fatalf("free upstream deadline=%s exceeds 1s free cap (start=%s)", got, freeStart)
	}

	// Paid stream must NOT be cut at 1s; it completes past 1.3s with full ceiling.
	paidStart := time.Now()
	paidResp := postChat(t, h, paidKey, `{"model":"llama","stream":true,"max_tokens":20,"messages":[{"role":"user","content":"hi"}]}`, map[string]string{"X-Request-ID": paidReqID})
	if paidResp.Code != http.StatusOK || !strings.Contains(paidResp.Body.String(), `"content":"ok"`) {
		t.Fatalf("paid stream failed: status=%d body=%s", paidResp.Code, paidResp.Body.String())
	}
	if strings.Contains(paidResp.Body.String(), requestTimeoutCode) {
		t.Fatalf("paid stream hit timeout unexpectedly: %s", paidResp.Body.String())
	}
	deadlineMu.Lock()
	gotPaidDeadline := paidUpstreamDeadline
	deadlineMu.Unlock()
	paidDeadlineMS, err := strconv.ParseInt(gotPaidDeadline, 10, 64)
	if err != nil {
		t.Fatalf("paid upstream deadline=%q: %v", gotPaidDeadline, err)
	}
	if got := time.UnixMilli(paidDeadlineMS); got.Before(paidStart.Add(8 * time.Second)) {
		t.Fatalf("paid upstream deadline=%s was wrongly capped (start=%s)", got, paidStart)
	}
}

// TestFreeTierBoundsPolicyMatrix covers concurrency and stream ceiling
// resolution across free, instant-signup, funded, wholesale, prepaid-only,
// model-exempt, and disabled-cap configurations.
func TestFreeTierBoundsPolicyMatrix(t *testing.T) {
	_, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(c *config.Config) {
		c.Quotas.AccountConcurrency = 1000
		c.Quotas.WholesaleAccountConcurrency = 500
		c.Quotas.FreeAccountConcurrency = 2
		c.Quotas.InstantSignupConcurrency = 2
		c.Auth.WholesaleAccountIDs = []string{"acct_wholesale", "acct_wholesale_exempt"}
		c.Limits.ModelSharedConcurrency = map[string]config.ModelSharedConcurrency{
			"zai-org/glm-5.3-flash-uncensored": {
				MaxInFlight:      4,
				ExemptAccountIDs: []string{"acct_exempt_partner", "acct_wholesale_exempt", "acct_inst_exempt"},
			},
		}
		c.Timeouts.FreeStreamMaxSeconds = 180
	})
	srv := New(cfg, store, nil)
	srv.noteAccountFunding("acct_funded_regular", true)
	srv.noteAccountFunding("acct_inst_funded", true)

	const glm = "zai-org/glm-5.3-flash-uncensored"
	fullCeiling := srv.effectiveStreamCeiling(32768, 0, false)
	if fullCeiling <= 180*time.Second {
		t.Fatalf("precondition: fullCeiling=%s want > 180s", fullCeiling)
	}

	cases := []struct {
		name        string
		accountID   string
		model       string
		wantConc    int
		wantCeiling time.Duration
	}{
		{"free regular on glm", "acct_free_user", glm, 2, 180 * time.Second},
		{"free instant on glm", "acct_inst_free", glm, 2, 180 * time.Second},
		{"funded regular on glm", "acct_funded_regular", glm, 1000, fullCeiling},
		{"funded instant on glm", "acct_inst_funded", glm, 1000, fullCeiling},
		{"wholesale on glm", "acct_wholesale", glm, 500, fullCeiling},
		{"prepaid-only on glm", "prepaid_anon", glm, 1000, fullCeiling},
		{"exempt partner on glm", "acct_exempt_partner", glm, 1000, fullCeiling},
		{"exempt partner on glm uppercase", "acct_exempt_partner", "ZAI-ORG/GLM-5.3-Flash-Uncensored", 1000, fullCeiling},
		{"exempt partner on glm alias", "acct_exempt_partner", "glm-5.3-flash-uncensored", 1000, fullCeiling},
		{"exempt partner on other model (unfunded)", "acct_exempt_partner", "other/model", 2, 180 * time.Second},
		{"exempt wholesale keeps wholesale cap", "acct_wholesale_exempt", glm, 500, fullCeiling},
		{"exempt instant keeps instant cap", "acct_inst_exempt", glm, 2, fullCeiling},
		{"demo synthetic subject stays free-bounded", "demo:1.2.3.4", glm, 2, 180 * time.Second},
		{"empty subject stays free-bounded", "", glm, 2, 180 * time.Second},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := srv.concurrencyLimitForModel(tc.accountID, tc.model); got != tc.wantConc {
				t.Fatalf("concurrencyLimitForModel(%q, %q)=%d want %d", tc.accountID, tc.model, got, tc.wantConc)
			}
			if got := srv.effectiveStreamCeilingForAccount(tc.accountID, tc.model, 32768, 0, false); got != tc.wantCeiling {
				t.Fatalf("effectiveStreamCeilingForAccount(%q, %q)=%s want %s", tc.accountID, tc.model, got, tc.wantCeiling)
			}
			if got := srv.effectiveRoutedStreamBudget(tc.accountID, tc.model, 300*time.Second, 32768, 0, false); got != tc.wantCeiling {
				t.Fatalf("effectiveRoutedStreamBudget(%q, %q)=%s want %s", tc.accountID, tc.model, got, tc.wantCeiling)
			}
		})
	}

	// Emptying a funded account restores both free-tier bounds.
	srv.noteAccountFunding("acct_funded_regular", false)
	if got := srv.concurrencyLimitForModel("acct_funded_regular", glm); got != 2 {
		t.Fatalf("emptied account concurrency=%d want 2", got)
	}
	if got := srv.effectiveStreamCeilingForAccount("acct_funded_regular", glm, 32768, 0, false); got != 180*time.Second {
		t.Fatalf("emptied account stream ceiling=%s want 180s", got)
	}

	// Setting both caps to 0 disables free-tier caps (zero-regression escape hatch).
	disabledCfg := cfg
	disabledCfg.Quotas.FreeAccountConcurrency = 0
	disabledCfg.Timeouts.FreeStreamMaxSeconds = 0
	disabledSrv := New(disabledCfg, store, nil)
	if got := disabledSrv.concurrencyLimitForModel("acct_free_user", glm); got != 1000 {
		t.Fatalf("disabled free concurrency=%d want 1000", got)
	}
	if got := disabledSrv.effectiveStreamCeilingForAccount("acct_free_user", glm, 32768, 0, false); got != fullCeiling {
		t.Fatalf("disabled free stream ceiling=%s want %s", got, fullCeiling)
	}

	// /v1/usage reports the effective free concurrency limit.
	h, store2, _, cfg2 := newRetryHarness(t, nil, func(c *config.Config) {
		c.Quotas.AccountConcurrency = 100
		c.Quotas.FreeAccountConcurrency = 2
	})
	freeKey := createAccountAndKey(t, store2, cfg2, "acct_usage_free")
	req := httptest.NewRequest(http.MethodGet, "/v1/usage", nil)
	req.Header.Set("Authorization", "Bearer "+freeKey)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var usage struct {
		Quota struct {
			ConcurrencyLimit int `json:"concurrency_limit"`
		} `json:"quota"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &usage); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("usage status=%d err=%v body=%s", rec.Code, err, rec.Body.String())
	}
	if usage.Quota.ConcurrencyLimit != 2 {
		t.Fatalf("usage concurrency_limit=%d want 2", usage.Quota.ConcurrencyLimit)
	}
}

// TestFreeTierCooldownEvictsExpiredWithoutBulkReset verifies that when the
// per-account probe cooldown map reaches its 4096-entry bound, expired entries
// are evicted without wiping active cooldowns for other accounts.
func TestFreeTierCooldownEvictsExpiredWithoutBulkReset(t *testing.T) {
	probed := make(chan string, 4)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		probed <- r.Header.Get(prepaidAccountHeader)
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"paid":"0","available":"0"}`), nil
	})}
	_, store, _, cfg := newRetryHarness(t, client, nil)
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	srv := New(cfg, store, nil, WithHTTPClient(client), WithNow(func() time.Time { return now }))

	srv.fundingProbeCooldownMu.Lock()
	srv.fundingProbeCooldown = make(map[string]time.Time, 4096)
	for i := 0; i < 4095; i++ {
		srv.fundingProbeCooldown[fmt.Sprintf("acct_expired_%d", i)] = now.Add(-fundingProbeMinInterval - time.Second)
	}
	srv.fundingProbeCooldown["acct_active_hot"] = now.Add(-time.Second)
	srv.fundingProbeCooldownMu.Unlock()

	// Triggering a probe for a new account must evict expired entries while
	// keeping acct_active_hot's cooldown intact.
	srv.maybeProbeAccountFundingAsync("acct_new_trigger")
	select {
	case got := <-probed:
		if got != "acct_new_trigger" {
			t.Fatalf("probed=%q want acct_new_trigger", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected probe for acct_new_trigger")
	}

	srv.maybeProbeAccountFundingAsync("acct_active_hot")
	select {
	case got := <-probed:
		t.Fatalf("active cooldown was wiped; unexpectedly probed %q", got)
	case <-time.After(100 * time.Millisecond):
	}
}

// TestFreeTierTopUpAndDepositTxLiftWithoutBalanceCall verifies that a regular
// account funded via POST /v1/balance/topup or POST /v1/balance/deposit-tx
// (returning spendable credit or status="credited") lifts immediately without
// ever calling GET /v1/balance.
func TestFreeTierTopUpAndDepositTxLiftWithoutBalanceCall(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		jsonHeader := http.Header{"Content-Type": []string{"application/json"}}
		switch r.URL.Path {
		case "/internal/prepaid/topup":
			return responseWithBody(http.StatusOK, jsonHeader, `{"paid":"5.000000","available":"5.000000"}`), nil
		case "/internal/prepaid/deposit-tx":
			return responseWithBody(http.StatusOK, jsonHeader, `{"status":"credited"}`), nil
		default:
			t.Fatalf("unexpected upstream path %q (should not require /internal/prepaid/balance)", r.URL.Path)
			return nil, nil
		}
	})}
	h, store, _, cfg := newRetryHarness(t, client, func(c *config.Config) {
		c.Quotas.AccountConcurrency = 10
		c.Quotas.FreeAccountConcurrency = 2
	})

	topupKey := createAccountAndKey(t, store, cfg, "acct_regular_topup")
	depositKey := createAccountAndKey(t, store, cfg, "acct_regular_deposit_tx")

	req1 := httptest.NewRequest(http.MethodPost, "/v1/balance/topup?amount=5", nil)
	req1.Header.Set("Authorization", "Bearer "+topupKey)
	rec1 := httptest.NewRecorder()
	h.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("topup status=%d body=%s", rec1.Code, rec1.Body.String())
	}

	req2 := httptest.NewRequest(http.MethodPost, "/v1/balance/deposit-tx", strings.NewReader(`{"tx_hash":"0xabc"}`))
	req2.Header.Set("Authorization", "Bearer "+depositKey)
	req2.Header.Set("Content-Type", "application/json")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("deposit-tx status=%d body=%s", rec2.Code, rec2.Body.String())
	}

	srv := New(cfg, store, nil)
	if got := srv.concurrencyLimitForAccount("acct_regular_topup"); got != 10 {
		t.Fatalf("topup account concurrency=%d want 10", got)
	}
	if got := srv.concurrencyLimitForAccount("acct_regular_deposit_tx"); got != 10 {
		t.Fatalf("deposit-tx account concurrency=%d want 10", got)
	}
}

func TestWalletPrepaidOnlyQuotaCacheAndBoundsExemption(t *testing.T) {
	_, store, _, cfg := newRetryHarness(t, nil, func(c *config.Config) {
		c.Quotas.AccountConcurrency = 10
		c.Quotas.FreeAccountConcurrency = 2
		c.Timeouts.FreeStreamMaxSeconds = 180
	})

	ctx := context.Background()
	if err := store.CreateAccount(ctx, storage.Account{
		AccountID:        "acct_wallet_prepaid_bounds",
		Status:           "active",
		QuotaClass:       "prepaid",
		ConcurrencyClass: "default",
		CreatedAt:        time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	srv := New(cfg, store, nil)
	fullCeiling := srv.effectiveStreamCeiling(32768, 0, false)
	if fullCeiling <= 180*time.Second {
		t.Fatalf("precondition: fullCeiling=%s want > 180s", fullCeiling)
	}

	if srv.isFreeAccountBounded("acct_wallet_prepaid_bounds") {
		t.Fatal("wallet prepaid account should be exempt from free-tier bounds")
	}
	if got := srv.concurrencyLimitForAccount("acct_wallet_prepaid_bounds"); got != 10 {
		t.Fatalf("wallet prepaid concurrency=%d want 10", got)
	}
	if got := srv.effectiveStreamCeilingForAccount("acct_wallet_prepaid_bounds", "llama", 32768, 0, false); got != fullCeiling {
		t.Fatalf("wallet prepaid stream ceiling=%s want %s", got, fullCeiling)
	}

	// Verify the cached entry serves subsequent checks without re-reading the DB.
	v, ok := srv.prepaidOnlyQuota.Load("acct_wallet_prepaid_bounds")
	if !ok {
		t.Fatal("expected prepaidOnlyQuota cache entry to be populated")
	}
	if entry := v.(prepaidOnlyEntry); !entry.prepaid {
		t.Fatalf("expected cached prepaid=true, got %+v", entry)
	}

	// Simulate an account whose identity link flips knownQuotaClass to "default":
	// observing the fresh knownQuotaClass updates the cache immediately.
	prepaid, err := srv.isPrepaidOnlyQuota(ctx, "acct_wallet_prepaid_bounds", "default")
	if err != nil || prepaid {
		t.Fatalf("isPrepaidOnlyQuota(..., default) = (%v, %v), want (false, nil)", prepaid, err)
	}
	if !srv.isFreeAccountBounded("acct_wallet_prepaid_bounds") {
		t.Fatal("expected default quota class with no funding to enter free-tier bounds immediately after knownQuotaClass refresh")
	}
}
