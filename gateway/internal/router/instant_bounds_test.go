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
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

type hookStore struct {
	*sqlite.Store
	onRead func()
}

func (h *hookStore) AllowanceDayActive(ctx context.Context, a, d string) (bool, error) {
	ok, err := h.Store.AllowanceDayActive(ctx, a, d)
	if d == instantFundedMarker && h.onRead != nil {
		h.onRead()
	}
	return ok, err
}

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
	chk := func(ok bool, a ...any) {
		t.Helper()
		if !ok {
			t.Fatal(a...)
		}
	}
	hs, hp := hasSpendablePrepaidBalance, hasPositivePrepaidBalance
	for _, b := range []string{`{"paid":"9","held":"9","available":"0"}`, `{"paid":9,"credit_held":1}`} {
		chk(!hs([]byte(b)) && hp([]byte(b)), b)
	}
	spP, posP, okP := parsePrepaidBalance([]byte(`{"available":"5","usdc_available":"0","credit_balance":"5"}`))
	chk(spP && posP && okP, "promo")
	for _, b := range []string{`{"paid":"9","available":"0"}`, `{"status":"credited","available":"0.000000","credit_balance":"5"}`, `{"available":9,"stripe_dispute_frozen":1}`, `{"credit_balance":"5","stripe_dispute_frozen":"true"}`, `{"available":9,"account_frozen":true}`, `{"credit_balance":"5","stripe_clawback_owed_usd":"1"}`, `{"credit_balance":"5","stripe_clawback_owed_usd":"NaN"}`} {
		chk(!hs([]byte(b)) && !hp([]byte(b)), b)
	}
	bal, rb := `{"paid":"9","available":"9"}`, responseWithBody
	okJ := func(s string) *http.Response { return rb(200, nil, s) }
	hc := func(f func(*http.Request) (*http.Response, error)) *http.Client {
		return &http.Client{Transport: roundTripFunc(f)}
	}
	l1, l2 := make(chan struct{}), make(chan struct{})
	var lO sync.Once
	var lh atomic.Int32
	c := hc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != prepaidUpstreamPrefix+"balance" {
			return rb(404, nil, `{}`), nil
		}
		if r.Header.Get(prepaidAccountHeader) == "pl" {
			lh.Add(1)
			lO.Do(func() { close(l1) })
			<-l2
		}
		return okJ(bal), nil
	})
	_, store, _, cfg := newRetryHarness(t, c, nil)
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	srv, ctx := New(cfg, store, nil, WithHTTPClient(c), WithNow(func() time.Time { return now })), t.Context()
	ck := func(id string) string { return createAccountAndKey(t, store, cfg, id) }
	fu, al, k := srv.hasSpendableFunding, func(a string) bool { return srv.allowanceActive(ctx, a, prepaidMarker) }, ck("ap")
	nf, ps, sem := srv.noteAccountFunding, srv.probePrepaidBalanceStatus, srv.syncFundingProbeSem
	gb := func(s *Server, key string) int {
		r := httptest.NewRequest("GET", "/v1/balance", nil)
		r.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, r)
		return rec.Code
	}
	chk(gb(srv, k) == 200 && fu("ap"), "gp")
	ie := instantFundingEntry{isErr: true, until: now.Add(instantFundedErrorTTL)}
	srv.instantFunding.Store("ap", ie)
	chk(!fu("ap"), "eb")
	now = now.Add(instantFundedErrorTTL + time.Second)
	chk(fu("ap"), "er")
	nf("ap", false)
	srv.instantFunding.Store("ap", ie)
	nf("ap", true)
	chk(fu("ap"), "eo")
	bal = `{"paid":"9","held":"9","available":"0"}`
	chk(gb(srv, k) == 200 && al("ap") && !fu("ap"), "held")
	nf("ap", true)
	for _, bad := range []string{`{"available":"NaN"}`, `{bad`} {
		chk(!srv.applyBalanceOutcomeWithWalletSync(ctx, "ap", "", []byte(bad), 0, 0, false, true, true) && fu("ap"), bad)
		cz, _ := srv.prepaidZeroCooldownActive("ap", now)
		chk(!cz, bad)
	}
	bal = `{"paid":"5","available":"0"}`
	nf("ag", false)
	for _, a := range []string{"ag", "prepaid_d"} {
		srv.notePrepaid(ctx, a)
		chk(!srv.probePrepaidBalanceAndNote(ctx, a) && al(a) == (a == "prepaid_d"), a)
	}
	chk(srv.isFreeAccountBounded("ag") && !srv.isFreeAccountBounded("prepaid_d") && !srv.isFreeAccountBoundedForModel("prepaid_d", "m"), "fb")
	cL, cLF := context.WithTimeout(ctx, time.Minute)
	wc, wcF := withFundingStoreTimeout(cL)
	dl, ok := wc.Deadline()
	wcF()
	cLF()
	chk(ok && time.Until(dl) <= fundingStoreWriteTimeout+time.Second, "dl")
	hst := &hookStore{Store: store}
	sh := New(cfg, hst, nil, WithNow(func() time.Time { return now }))
	sh.noteAccountFunding("ai", true)
	sh.instantFunding.Store("ai", instantFundingEntry{funded: true, until: now.Add(-time.Second)})
	hst.onRead = func() { hst.onRead = nil; sh.noteAccountFunding("ai", false) }
	chk(!sh.hasSpendableFunding("ai") && !sh.hasSpendableFunding("ai"), "il")
	for range cap(sem) {
		sem <- struct{}{}
	}
	srv.recordPrepaidZeroProbe("pc", now)
	f, cz, ss := ps(ctx, "pc")
	chk(!f && cz && !ss, f, cz, ss)
	um := srv.isUnfundedMediaAccount
	for _, tc := range [][2]string{{"pm", "prepaid"}, {"acct_inst_m", "default"}} {
		_, e := um(ctx, tc[0], tc[1])
		chk(errors.Is(e, errFundingProbeBusy), tc[0], e)
	}
	bal = `{"paid":"9","available":"9"}`
	for len(sem) > 0 {
		<-sem
	}
	x1, f1 := context.WithCancel(ctx)
	x2, f2 := context.WithCancel(ctx)
	wr, we, ld := make(chan bool, 1), make(chan error, 1), make(chan struct{})
	go func() { _, _, _ = ps(x1, "pl"); close(ld) }()
	<-l1
	go func() { f, cz, ss := ps(ctx, "pl"); wr <- f && !cz && !ss }()
	go func() { _, err := um(x2, "pl", "prepaid"); we <- err }()
	j := false
	zm := &srv.prepaidZeroProbeMu
	for range 20000 {
		zm.Lock()
		fl := srv.syncProbeFlights["pl"]
		j = fl != nil && fl.joinedWaiters >= 2
		zm.Unlock()
		if j {
			break
		}
		time.Sleep(100 * time.Microsecond)
	}
	chk(j, "join")
	f2()
	chk(errors.Is(<-we, context.Canceled), "cancel")
	f1()
	close(l2)
	<-ld
	chk(<-wr && lh.Load() == 1, "waiter")
	ec := 500
	s5 := New(cfg, store, nil, WithHTTPClient(hc(func(*http.Request) (*http.Response, error) { return rb(ec, nil, bal), nil })))
	f, cz, ss = s5.probePrepaidBalanceStatus(ctx, "pe")
	chk(!f && !cz && !ss, "err")
	ek, zr := ck("ae"), make(map[string]time.Time, 4096)
	for _, code := range []int{500, 402} {
		ec = code
		gb(s5, ek)
		chk(!s5.hasSpendableFunding("ae") && !s5.allowanceActive(ctx, "ae", prepaidMarker), code)
	}
	zm.Lock()
	srv.prepaidZeroProbe = zr
	for i := range 4096 {
		zr[fmt.Sprintf("a%04d", i)] = now.Add(time.Duration(-1-9*(i%2)) * time.Second)
	}
	zm.Unlock()
	srv.recordPrepaidZeroProbe("anew", now)
	zm.Lock()
	_, act := zr["a0001"]
	sz := len(zr)
	zm.Unlock()
	chk(!act && sz == 2049, act, sz)
}
