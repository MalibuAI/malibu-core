package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// SPEC-006-R031 bounds on instant-signup accounts. The class is the acct_inst_
// account-id prefix, so these tests create such accounts directly in the store.

// TestInstantSignupBoundsAdmissionAcrossEndpoints drives real requests: an
// unfunded instant-signup (acct_inst_) key gets quotas.instant_signup_request_rate_per_second
// (2) request starts per second, shared by Chat Completions, Messages and
// Responses; the same traffic on a regular account is admitted.
func TestInstantSignupBoundsAdmissionAcrossEndpoints(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, retryChatSuccessBody), nil
	})}
	h, store, _, cfg := newRetryHarness(t, client, func(c *config.Config) {
		c.Features.ResponsesAPIEnabled = true
		c.Features.AnthropicMessagesEnabled = true
	})
	signupKey := createAccountAndKey(t, store, cfg, "acct_inst_rate_test")
	send := func(key, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		out := httptest.NewRecorder()
		h.ServeHTTP(out, req)
		return out
	}
	messagesBody := `{"model":"test-model","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
	responsesBody := `{"model":"test-model","input":"hi","max_output_tokens":16}`

	for i, step := range []struct{ path, body string }{
		{"/v1/chat/completions", chatBody(false)},
		{"/v1/messages", messagesBody},
	} {
		if out := send(signupKey, step.path, step.body); out.Code == http.StatusTooManyRequests {
			t.Fatalf("request %d (%s) refused early: %s", i+1, step.path, out.Body.String())
		}
	}
	out := send(signupKey, "/v1/responses", responsesBody)
	if out.Code != http.StatusTooManyRequests || !strings.Contains(out.Body.String(), "account_request_rate_exceeded") {
		t.Fatalf("3rd request start in one second: status=%d body=%s", out.Code, out.Body.String())
	}

	regular := createAccountAndKey(t, store, cfg, "acct_regular_rate")
	for i := 0; i < 3; i++ {
		if out := send(regular, "/v1/chat/completions", chatBody(false)); out.Code == http.StatusTooManyRequests {
			t.Fatalf("regular account request %d limited: %s", i+1, out.Body.String())
		}
	}
}

func TestInstantSignupFundingNeedsConfirmedBalance(t *testing.T) {
	var balance = `{"paid":"0.000000","available":"0.000000"}`
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		jsonHeader := http.Header{"Content-Type": []string{"application/json"}}
		switch r.URL.Path {
		case "/internal/prepaid/deposit-intent":
			return responseWithBody(http.StatusCreated, jsonHeader, `{"rail":"base_usdc","deposit_address":"0x0000000000000000000000000000000000000001","status":"open"}`), nil
		case "/internal/prepaid/topup":
			return responseWithBody(http.StatusPaymentRequired, jsonHeader, `{"error":{"code":"payment_invalid"}}`), nil
		default:
			return responseWithBody(http.StatusOK, jsonHeader, balance), nil
		}
	})}
	h, store, _, cfg := newRetryHarness(t, client, nil)
	signupKey := createAccountAndKey(t, store, cfg, "acct_inst_fund_test")
	do := func(method, path, body string, header map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+signupKey)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range header {
			req.Header.Set(k, v)
		}
		out := httptest.NewRecorder()
		h.ServeHTTP(out, req)
		return out
	}
	usageConcurrency := func() int {
		out := do(http.MethodGet, "/v1/usage", "", nil)
		var usage struct {
			Quota struct {
				ConcurrencyLimit int `json:"concurrency_limit"`
			} `json:"quota"`
		}
		if err := json.Unmarshal(out.Body.Bytes(), &usage); err != nil {
			t.Fatalf("usage: %d %s", out.Code, out.Body.String())
		}
		return usage.Quota.ConcurrencyLimit
	}
	bounded := cfg.Quotas.InstantSignupConcurrency
	if cfg.Quotas.AccountConcurrency < bounded {
		bounded = cfg.Quotas.AccountConcurrency
	}
	do(http.MethodPost, "/v1/balance/deposit-intent", `{"amount":"1"}`, nil)
	do(http.MethodPost, "/v1/balance/topup?amount=5", "", map[string]string{"PAYMENT-SIGNATURE": "forged"})
	if got := usageConcurrency(); got != bounded {
		t.Fatalf("deposit intent + forged payment lifted the bound: concurrency=%d want %d", got, bounded)
	}
	balance = `{"paid":"5.000000","available":"5.000000"}`
	if out := do(http.MethodGet, "/v1/balance", "", nil); out.Code != http.StatusOK {
		t.Fatalf("balance status=%d", out.Code)
	}
	if got := usageConcurrency(); got != cfg.Quotas.AccountConcurrency {
		t.Fatalf("confirmed balance did not lift the bound: concurrency=%d", got)
	}
}

func TestCapacityPauseKeepsInstantSignupOff(t *testing.T) {
	_, store, _, _ := newTestHarnessConfig(t, nil, nil)
	srv := New(config.Default(), store, nil)
	srv.mu.Lock()
	srv.cfg.KillSwitch.InstantSignupOff = true
	srv.mu.Unlock()
	if err := srv.setAllPublicPaused(context.Background(), true, "test"); err != nil {
		t.Fatal(err)
	}
	state, err := store.GetKillSwitch(context.Background())
	if err != nil || !state.InstantSignupOff || !state.AllPublicAPI {
		t.Fatalf("persisted state=%+v err=%v", state, err)
	}
}

func TestInstantSignupConcurrencyBoundAtAdmission(t *testing.T) {
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		entered <- struct{}{}
		<-release
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, retryChatSuccessBody), nil
	})}
	h, store, _, cfg := newRetryHarness(t, client, func(c *config.Config) {
		c.Quotas.InstantSignupConcurrency = 1
		c.Quotas.InstantSignupRequestRatePerSecond = 100
		c.Retry503.Enabled = false
	})
	signupKey := createAccountAndKey(t, store, cfg, "acct_inst_conc_test")
	done := make(chan int, 1)
	go func() {
		done <- postChat(t, h, signupKey, chatBody(false), map[string]string{"X-Request-ID": "00000000-0000-4000-8000-000000000a01"}).Code
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("first request never reached the upstream")
	}
	secondCh := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		secondCh <- postChat(t, h, signupKey, chatBody(false), map[string]string{"X-Request-ID": "00000000-0000-4000-8000-000000000a02"})
	}()
	var second *httptest.ResponseRecorder
	select {
	case second = <-secondCh:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("second concurrent request was neither admitted nor refused")
	}
	close(release)
	if second.Code != http.StatusTooManyRequests || !strings.Contains(second.Body.String(), "account_concurrency_exceeded") {
		t.Fatalf("second concurrent request: status=%d body=%s", second.Code, second.Body.String())
	}
	if code := <-done; code != http.StatusOK {
		t.Fatalf("first request status=%d", code)
	}
}

func TestInstantFundingProbeFollowsSpendableBalance(t *testing.T) {
	balance := `{"paid":"5.000000","available":"0.400000"}`
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, balance), nil
	})}
	_, store, _, cfg := newRetryHarness(t, client, nil)
	srv := New(cfg, store, nil, WithHTTPClient(client))
	if strings.TrimSpace(cfg.Coordinator.UpstreamCoordinatorBearer()) == "" {
		t.Fatal("harness has no coordinator bearer")
	}
	account := "acct_inst_probe_test"
	srv.noteInstantFunding(account, true)

	// Credit left after a 402 for one large request: still funded.
	srv.probePrepaidBalanceAndNote(context.Background(), account)
	if srv.isInstantSignupBounded(account) {
		t.Fatal("an account with spendable credit was re-bounded")
	}
	// Spent down: lifetime paid credits alone do not keep it funded.
	balance = `{"paid":"5.000000","available":"0.000000"}`
	srv.prepaidZeroProbeMu.Lock()
	delete(srv.prepaidZeroProbe, account)
	srv.prepaidZeroProbeMu.Unlock()
	srv.probePrepaidBalanceAndNote(context.Background(), account)
	if !srv.isInstantSignupBounded(account) {
		t.Fatal("an emptied account kept its funded limits")
	}
}

func TestHasSpendablePrepaidBalance(t *testing.T) {
	for body, want := range map[string]bool{
		`{"available":"0.400000"}`:                    true,
		`{"credit_balance":"1"}`:                      true,
		`{"status":"credited"}`:                       true,
		`{"paid":"5.000000","available":"0.000000"}`:  false,
		`{"available":"-0.500000"}`:                   false,
		`{"available":"abc","credit_balance":"0.00"}`: false,
		`{"available":"NaN"}`:                         false,
		`{"available":"Inf"}`:                         false,
		`not json`:                                    false,
	} {
		if got := hasSpendablePrepaidBalance([]byte(body)); got != want {
			t.Errorf("hasSpendablePrepaidBalance(%s) = %v, want %v", body, got, want)
		}
	}
}

func TestPrepaidProbeHardeningPart1(t *testing.T) {
	chk := func(ok bool, args ...any) {
		t.Helper()
		if !ok {
			t.Fatal(args...)
		}
	}
	for _, b := range []string{`{"paid":"9","held":"9","available":"0"}`, `{"paid":9,"credit_held":1}`} {
		chk(!hasSpendablePrepaidBalance([]byte(b)) && hasPositivePrepaidBalance([]byte(b)), b)
	}
	spPromo, posPromo, okPromo := parsePrepaidBalance([]byte(`{"available":"5.000000","usdc_available":"0.000000","credit_balance":"5.000000","held":"0.000000","credit_held":"0.000000"}`))
	chk(spPromo && posPromo && okPromo, "promo funded")
	for _, b := range []string{`{"paid":"9","available":"0"}`, `{"status":"credited","available":"0.000000","credit_balance":"5"}`, `{"available":9,"stripe_dispute_frozen":1}`, `{"credit_balance":"5","stripe_dispute_frozen":"true"}`, `{"credit_balance":"5","stripe_clawback_owed_usd":"1"}`, `{"credit_balance":"5","stripe_clawback_owed_usd":"NaN"}`} {
		chk(!hasSpendablePrepaidBalance([]byte(b)) && !hasPositivePrepaidBalance([]byte(b)), b)
	}
	bal, okJSON := `{"paid":"9","available":"9"}`, func(s string) *http.Response {
		return responseWithBody(200, http.Header{"Content-Type": []string{"application/json"}}, s)
	}
	lSt, lPr := make(chan struct{}), make(chan struct{})
	var lOnce sync.Once
	var lHits atomic.Int32
	c := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != prepaidUpstreamPrefix+"balance" {
			return responseWithBody(404, nil, `{}`), nil
		}
		if r.Header.Get(prepaidAccountHeader) == "prepaid_l" {
			lHits.Add(1)
			lOnce.Do(func() { close(lSt) })
			<-lPr
		}
		return okJSON(bal), nil
	})}
	_, store, _, cfg := newRetryHarness(t, c, nil)
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	srv, ctx := New(cfg, store, nil, WithHTTPClient(c), WithNow(func() time.Time { return now })), t.Context()
	key := createAccountAndKey(t, store, cfg, "acct_gp")
	br, _ := http.NewRequest("GET", "/v1/balance", nil)
	br.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, br)
	chk(rec.Code == 200 && srv.hasSpendableFunding("acct_gp"), "gp")
	srv.instantFunding.Store("acct_gp", instantFundingEntry{isErr: true, until: now.Add(instantFundedErrorTTL)})
	now = now.Add(instantFundedErrorTTL + time.Second)
	chk(srv.hasSpendableFunding("acct_gp"), "err recovery")
	srv.noteAccountFunding("acct_gp", false)
	srv.instantFunding.Store("acct_gp", instantFundingEntry{isErr: true, until: now.Add(instantFundedErrorTTL)})
	srv.noteAccountFunding("acct_gp", true)
	chk(srv.hasSpendableFunding("acct_gp"), "err override")
	bal, rec = `{"paid":"9","held":"9","available":"0"}`, httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, br)
	chk(rec.Code == 200 && srv.allowanceActive(ctx, "acct_gp", prepaidMarker) && !srv.hasSpendableFunding("acct_gp"), "held")
	srv.noteAccountFunding("acct_gp", true)
	for _, bad := range []string{`{"available":"NaN"}`, `{bad`} {
		chk(!srv.applyBalanceOutcomeWithWalletSync(ctx, "acct_gp", "", []byte(bad), 0, 0, false, true, true) && srv.hasSpendableFunding("acct_gp"), bad)
		cz, _ := srv.prepaidZeroCooldownActive("acct_gp", now)
		chk(!cz, bad)
	}
	bal = `{"paid":"5","available":"0"}`
	srv.noteAccountFunding("acct_gs", false)
	for _, a := range []string{"acct_gs", "prepaid_sd"} {
		srv.notePrepaid(ctx, a)
		chk(!srv.probePrepaidBalanceAndNote(ctx, a) && srv.allowanceActive(ctx, a, prepaidMarker) == (a == "prepaid_sd"), a)
	}
	for range cap(srv.syncFundingProbeSem) {
		srv.syncFundingProbeSem <- struct{}{}
	}
	srv.recordPrepaidZeroProbe("prepaid_cz", now)
	f, cz, ss := srv.probePrepaidBalanceStatus(ctx, "prepaid_cz")
	chk(!f && cz && !ss, f, cz, ss)
	for _, tc := range [][2]string{{"prepaid_ms", "prepaid"}, {"acct_inst_m", "default"}} {
		u, err := srv.isUnfundedMediaAccount(ctx, tc[0], tc[1])
		chk(!u && errors.Is(err, errFundingProbeBusy), tc[0], u, err)
	}
	bal = `{"paid":"9","available":"9"}`
	for len(srv.syncFundingProbeSem) > 0 {
		<-srv.syncFundingProbeSem
	}
	c1, cancel1 := context.WithCancel(ctx)
	c2, cancel2 := context.WithCancel(ctx)
	wRes, wCancelErr, lDone := make(chan bool, 1), make(chan error, 1), make(chan struct{})
	go func() { _, _, _ = srv.probePrepaidBalanceStatus(c1, "prepaid_l"); close(lDone) }()
	<-lSt
	go func() { f, cz, ss := srv.probePrepaidBalanceStatus(ctx, "prepaid_l"); wRes <- f && !cz && !ss }()
	go func() { _, err := srv.isUnfundedMediaAccount(c2, "prepaid_l", "prepaid"); wCancelErr <- err }()
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(100 * time.Microsecond) {
		srv.prepaidZeroProbeMu.Lock()
		fl := srv.syncProbeFlights["prepaid_l"]
		joined := fl != nil && fl.joinedWaiters >= 2
		srv.prepaidZeroProbeMu.Unlock()
		if joined || time.Now().After(deadline) {
			break
		}
	}
	cancel2()
	chk(errors.Is(<-wCancelErr, context.Canceled), "waiter cancel")
	cancel1()
	close(lPr)
	<-lDone
	chk(<-wRes && lHits.Load() == 1, "waiter")
	ec := 500
	s5 := New(cfg, store, nil, WithHTTPClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return responseWithBody(ec, http.Header{"Content-Type": []string{"application/json"}}, `{"available":"9.00","paid":"9.00"}`), nil
	})}))
	f5, cz5, ss5 := s5.probePrepaidBalanceStatus(ctx, "prepaid_err")
	chk(!f5 && !cz5 && !ss5, f5, cz5, ss5)
	ek := createAccountAndKey(t, store, cfg, "acct_err")
	for _, code := range []int{500, 402} {
		ec = code
		rq, _ := http.NewRequest("GET", "/v1/balance", nil)
		rq.Header.Set("Authorization", "Bearer "+ek)
		s5.Handler().ServeHTTP(httptest.NewRecorder(), rq)
		chk(!s5.hasSpendableFunding("acct_err") && !s5.allowanceActive(ctx, "acct_err", prepaidMarker), code)
	}
	srv.prepaidZeroProbeMu.Lock()
	srv.prepaidZeroProbe = make(map[string]time.Time, 4096)
	for i := range 4096 {
		srv.prepaidZeroProbe[fmt.Sprintf("a%04d", i)] = now.Add([]time.Duration{-time.Second, -10 * time.Second}[i%2])
	}
	srv.prepaidZeroSweep = time.Time{}
	srv.prepaidZeroProbeMu.Unlock()
	srv.recordPrepaidZeroProbe("anew", now)
	srv.prepaidZeroProbeMu.Lock()
	_, act := srv.prepaidZeroProbe["a0001"]
	sz := len(srv.prepaidZeroProbe)
	srv.prepaidZeroProbeMu.Unlock()
	chk(!act && sz == 2049, act, sz)
}
