package router

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// SPEC-052: a key issued without a sign-in has no free quota, reaches the
// coordinator once it paid in, and is refused locally before that.
func TestPrepaidAccountPaysFromItsBalance(t *testing.T) {
	var paths []string
	chatStatus, funding := http.StatusOK, "allowance"
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		jsonHeader := http.Header{"Content-Type": []string{"application/json"}}
		if r.URL.Path == "/internal/prepaid/balance" {
			return responseWithBody(http.StatusOK, jsonHeader, `{"paid":"0.000000"}`), nil
		}
		paths = append(paths, r.URL.Path)
		if r.Body != nil {
			_, _ = io.Copy(io.Discard, r.Body)
		}
		switch r.URL.Path {
		case "/internal/prepaid/topup":
			if !isPrepaidAccount(r.Header.Get(prepaidAccountHeader)) || r.URL.Query().Get("amount") != "5" ||
				!strings.HasSuffix(r.Header.Get(prepaidResourceHeader), "/v1/balance/topup?amount=5") {
				t.Errorf("topup url %s headers %v", r.URL, r.Header)
			}
			if r.Header.Get("PAYMENT-SIGNATURE") == "" {
				jsonHeader.Set("PAYMENT-REQUIRED", "terms")
				return responseWithBody(http.StatusPaymentRequired, jsonHeader, `{"x402Version":2}`), nil
			}
			return responseWithBody(http.StatusOK, jsonHeader, `{"paid":"5.000000","payment":"credited"}`), nil
		}
		if r.Header.Get(allowanceRequiredHeader) != "1" {
			t.Error("a prepaid account was sent on free quota")
		}
		if chatStatus != http.StatusOK {
			h := markedNoProviderHeaders()
			return responseWithBody(chatStatus, h, `{"error":{"code":"insufficient_balance","message":"low","type":"insufficient_quota"}}`), nil
		}
		return responseWithBody(http.StatusOK, allowanceOKHeaders(funding, "0"), retryChatSuccessBody), nil
	})}
	h, _, _, _ := newRetryHarness(t, client, func(cfg *config.Config) { cfg.Retry503.Enabled = false })

	do := func(method, path, key, payment string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		if payment != "" {
			req.Header.Set("PAYMENT-SIGNATURE", payment)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	rec := do(http.MethodPost, "/v1/balance/account", "", "")
	var created struct {
		Key string `json:"api_key"`
	}
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &created) != nil || created.Key == "" {
		t.Fatalf("create status %d body %s", rec.Code, rec.Body)
	}
	if rec := do(http.MethodGet, "/v1/balance", created.Key, ""); rec.Code != http.StatusOK {
		t.Fatalf("balance status %d body %s", rec.Code, rec.Body)
	}
	if rec := do(http.MethodGet, "/v1/balance", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("balance without a key: %d", rec.Code)
	}
	if rec := do(http.MethodPost, "/v1/balance/topup?amount=5", created.Key, ""); rec.Code != http.StatusPaymentRequired || rec.Header().Get("PAYMENT-REQUIRED") != "terms" {
		t.Fatalf("terms status %d headers %v", rec.Code, rec.Header())
	}
	before := len(paths)
	if rec := postChat(t, h, created.Key, chatBody(false), map[string]string{"X-Request-ID": "00000000-0000-4000-8000-000000000300"}); rec.Code != http.StatusTooManyRequests || len(paths) != before {
		t.Fatalf("unpaid chat status %d, hops %v", rec.Code, paths[before:])
	}
	if rec := do(http.MethodPost, "/v1/balance/topup?amount=5", created.Key, "signed"); rec.Code != http.StatusOK {
		t.Fatalf("topup status %d body %s", rec.Code, rec.Body)
	}
	if rec := postChat(t, h, created.Key, chatBody(false), map[string]string{"X-Request-ID": "00000000-0000-4000-8000-000000000301"}); rec.Code != http.StatusOK {
		t.Fatalf("paid chat status %d body %s", rec.Code, rec.Body)
	}
	chatStatus = http.StatusPaymentRequired
	if rec := postChat(t, h, created.Key, chatBody(false), map[string]string{"X-Request-ID": "00000000-0000-4000-8000-000000000302"}); rec.Code != http.StatusPaymentRequired || !strings.Contains(rec.Body.String(), "insufficient_balance") {
		t.Fatalf("refused chat status %d body %s", rec.Code, rec.Body)
	}
	if used := dailyTokensUsed(t, h, created.Key); used != 0 {
		t.Fatalf("daily_tokens_used %v", used)
	}
	// A coordinator that serves without funding knows no balance: the refusal
	// above kept the account going, this answer stops it.
	chatStatus, funding = http.StatusOK, "quota"
	if rec := postChat(t, h, created.Key, chatBody(false), map[string]string{"X-Request-ID": "00000000-0000-4000-8000-000000000303"}); rec.Code != http.StatusOK {
		t.Fatalf("unfunded chat status %d", rec.Code)
	}
	if rec := postChat(t, h, created.Key, chatBody(false), map[string]string{"X-Request-ID": "00000000-0000-4000-8000-000000000304"}); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("chat after an unfunded answer: %d", rec.Code)
	}
}

func TestPrepaidTronRailForwarding(t *testing.T) {
	var gotIntentBody, gotTxBody string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		jsonHeader := http.Header{"Content-Type": []string{"application/json"}}
		switch r.URL.Path {
		case "/internal/prepaid/deposit-intent":
			gotIntentBody = string(raw)
			return responseWithBody(http.StatusCreated, jsonHeader, `{"rail":"tron_trc20","deposit_address":"TUEZSdKsoDHQMeZwihtdoBiN46zxhGWYdH","status":"open"}`), nil
		case "/internal/prepaid/deposit-tx":
			gotTxBody = string(raw)
			return responseWithBody(http.StatusOK, jsonHeader, `{"status":"credited","rail":"tron_trc20","credited_usdt":"10.000000"}`), nil
		default:
			return responseWithBody(http.StatusOK, jsonHeader, `{"paid":"0.000000","deposit_rails":["base_usdc","tron_trc20"]}`), nil
		}
	})}
	h, _, _, _ := newRetryHarness(t, client, func(cfg *config.Config) { cfg.Retry503.Enabled = false })

	// Create a prepaid account + API key.
	createReq := httptest.NewRequest(http.MethodPost, "/v1/balance/account", nil)
	createRec := httptest.NewRecorder()
	h.ServeHTTP(createRec, createReq)
	var created struct {
		Key string `json:"api_key"`
	}
	if createRec.Code != http.StatusCreated || json.Unmarshal(createRec.Body.Bytes(), &created) != nil {
		t.Fatalf("create account: %d %s", createRec.Code, createRec.Body)
	}

	// POST /v1/balance/deposit-intent with rail: "tron_trc20".
	intentReq := httptest.NewRequest(http.MethodPost, "/v1/balance/deposit-intent", strings.NewReader(`{"rail":"tron_trc20"}`))
	intentReq.Header.Set("Authorization", "Bearer "+created.Key)
	intentReq.Header.Set("Content-Type", "application/json")
	intentRec := httptest.NewRecorder()
	h.ServeHTTP(intentRec, intentReq)
	if intentRec.Code != http.StatusCreated || !strings.Contains(gotIntentBody, `"rail":"tron_trc20"`) {
		t.Fatalf("deposit-intent status=%d forwarded=%q body=%s", intentRec.Code, gotIntentBody, intentRec.Body)
	}

	// POST /v1/balance/deposit-tx with rail: "tron_trc20".
	txPayload := `{"rail":"tron_trc20","tx_hash":"` + strings.Repeat("a", 64) + `"}`
	txReq := httptest.NewRequest(http.MethodPost, "/v1/balance/deposit-tx", strings.NewReader(txPayload))
	txReq.Header.Set("Authorization", "Bearer "+created.Key)
	txReq.Header.Set("Content-Type", "application/json")
	txRec := httptest.NewRecorder()
	h.ServeHTTP(txRec, txReq)
	if txRec.Code != http.StatusOK || !strings.Contains(gotTxBody, `"rail":"tron_trc20"`) || !strings.Contains(gotTxBody, `"tx_hash"`) {
		t.Fatalf("deposit-tx status=%d forwarded=%q body=%s", txRec.Code, gotTxBody, txRec.Body)
	}
}

func TestPrepaidZeroProbeAndWalletRevokeRaces(t *testing.T) {
	st, pr, rSt, rPr := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	rSt2, rPr2, w3s, w3a, w3r, w3b := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	oSt, oPr, w4s, w4a, w4r, w4b := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	w6s, w6a, w6r, w6b := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	w7s, w7a, w7r, w7b := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	w8s, w8a, w8r, w8b := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	w9s, w9a, w9r, w9b := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	w10s, w10a, w10r, w10b := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	wds, wda, wnds, wnda := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	var inf, wc, wc2, wc3, wc4, wc6, wc7, wc8, wc9, wc10, wcnd atomic.Int32
	okJSON := func(b string) *http.Response {
		return responseWithBody(200, http.Header{"Content-Type": []string{"application/json"}}, b)
	}
	c := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.Header.Get(prepaidAccountHeader) {
		case "prepaid_ra", "acct_ub":
			if inf.Add(1) == 2 {
				close(st)
			}
			<-pr
		case "prepaid_opt":
			close(oSt)
			<-oPr
		case "acct_wr":
			if wc.Add(1) == 1 {
				close(rSt)
				<-rPr
				return okJSON(`{"paid":"9.00","available":"9.00"}`), nil
			}
		case "acct_wr2":
			if wc2.Add(1) == 1 {
				close(rSt2)
				<-rPr2
				return okJSON(`{"paid":"9.00","available":"9.00"}`), nil
			}
		case "acct_wr3":
			if wc3.Add(1) == 1 {
				close(w3s)
				<-w3a
				return okJSON(`{"paid":"9.00","available":"9.00"}`), nil
			}
			close(w3r)
			<-w3b
		case "acct_wr4":
			if wc4.Add(1) == 1 {
				close(w4s)
				<-w4a
				return okJSON(`{"paid":"0","available":"0"}`), nil
			}
			close(w4r)
			<-w4b
			return okJSON(`{"paid":"9.00","available":"9.00"}`), nil
		case "acct_wr6":
			if wc6.Add(1) == 1 {
				close(w6s)
				<-w6a
				return okJSON(`{"paid":"0.00","available":"5.00"}`), nil
			}
			close(w6r)
			<-w6b
			return okJSON(`{"paid":"0.00","available":"5.00"}`), nil
		case "acct_wr7":
			if wc7.Add(1) == 1 {
				close(w7s)
				<-w7a
				return okJSON(`{"paid":"0.00","available":"0.00"}`), nil
			}
			close(w7r)
			<-w7b
			return okJSON(`{"paid":"9.00","available":"9.00"}`), nil
		case "acct_wr8":
			if wc8.Add(1) == 1 {
				close(w8s)
				<-w8a
				return okJSON(`{"paid":"0.00","available":"0.00"}`), nil
			}
			close(w8r)
			<-w8b
			return okJSON(`{"status":"credited","credited_usdc":"9.000000","usdc_available":"9.000000","available":"9.000000"}`), nil
		case "acct_wr9":
			if wc9.Add(1) == 1 {
				close(w9s)
				<-w9a
				return okJSON(`{"status":"credited","credited_usdc":"9.000000","usdc_available":"9.000000","available":"9.000000"}`), nil
			}
			if wc9.Load() == 2 {
				close(w9r)
				<-w9b
				return okJSON(`{"paid":"0.00","available":"0.00"}`), nil
			}
			return okJSON(`{"paid":"9.00","available":"9.00"}`), nil
		case "acct_wr10":
			if wc10.Add(1) == 1 {
				close(w10s)
				<-w10a
				return okJSON(`{"status":"credited","credited_usdc":"9.000000","usdc_available":"9.000000","available":"9.000000"}`), nil
			}
			close(w10r)
			<-w10b
			return okJSON(`{"paid":"0.00","available":"0.00"}`), nil
		case "acct_wrd":
			close(wds)
			<-wda
			return okJSON(`{"status":"credited","credited_usdc":"9.000000","usdc_available":"9.000000","available":"9.000000"}`), nil
		case "acct_wr_nd":
			if wcnd.Add(1) == 1 {
				close(wnds)
				<-wnda
				return okJSON(`{"status":"credited","credited_usdc":"9.000000","usdc_available":"9.000000","available":"9.000000"}`), nil
			}
			return okJSON(`{"paid":"9.00","available":"9.00"}`), nil
		}
		return okJSON(`{"paid":"0","available":"0"}`), nil
	})}
	_, store, _, cfg := newRetryHarness(t, c, nil)
	cfg.Quotas.WalletFreeTier.MinDepositUSD = 1
	s, ctx, dA, dB, rd := New(cfg, store, nil, WithHTTPClient(c)), t.Context(), make(chan struct{}), make(chan struct{}), make(chan struct{})
	s.notePrepaid(ctx, "acct_ub")
	s.noteAccountFunding("acct_ub", true)
	go func() { s.probePrepaidBalanceAndNote(ctx, "prepaid_ra"); close(dA) }()
	go func() { s.probePrepaidBalanceAndNote(ctx, "acct_ub"); close(dB) }()
	<-st
	s.notePrepaid(ctx, "prepaid_ra")
	s.noteAccountFunding("prepaid_ra", true)
	s.notePrepaid(ctx, "c_other")
	close(pr)
	<-dA
	<-dB
	if !s.allowanceActive(ctx, "prepaid_ra", prepaidMarker) || !s.hasSpendableFunding("prepaid_ra") || s.hasSpendableFunding("acct_ub") {
		t.Fatal("probe race")
	}
	now := s.now().UTC()
	_ = store.CreateAccount(ctx, storage.Account{AccountID: "acct_wr", Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "default", CreatedAt: now})
	_ = store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_wr", Provider: "evm", ProviderUserID: "0x1", CreatedAt: now})
	k, _ := issueKey(t, store, cfg, "acct_wr")
	_, _ = store.UpgradeWalletPrepaidToDefault(ctx, "acct_wr", storage.AuditEvent{EventID: "e", RequestID: "r", AccountID: "acct_wr", Actor: "acct_wr", Type: "wallet_free_tier_unlocked", Payload: `{"reason":"paid_deposit"}`, CreatedAt: now})
	go func() {
		q := httptest.NewRequest("GET", "/v1/balance", nil)
		q.Header.Set("Authorization", "Bearer "+k)
		s.Handler().ServeHTTP(httptest.NewRecorder(), q)
		close(rd)
	}()
	<-rSt
	_ = s.recheckWalletFreeTierFromBalance(ctx, "acct_wr", "w")
	close(rPr)
	<-rd
	if !s.isPrepaidOnlyAccountBestEffort("acct_wr") || s.hasSpendableFunding("acct_wr") {
		t.Fatal("revoked")
	}
	_ = store.CreateAccount(ctx, storage.Account{AccountID: "acct_wr2", Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "default", CreatedAt: now})
	_ = store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_wr2", Provider: "evm", ProviderUserID: "0x2", CreatedAt: now})
	k2, _ := issueKey(t, store, cfg, "acct_wr2")
	rd2 := make(chan struct{})
	go func() {
		q := httptest.NewRequest("GET", "/v1/balance", nil)
		q.Header.Set("Authorization", "Bearer "+k2)
		s.Handler().ServeHTTP(httptest.NewRecorder(), q)
		close(rd2)
	}()
	<-rSt2
	_ = s.recheckWalletFreeTierFromBalance(ctx, "acct_wr2", "w2")
	close(rPr2)
	<-rd2
	if !s.isPrepaidOnlyAccountBestEffort("acct_wr2") || s.hasSpendableFunding("acct_wr2") {
		t.Fatal("po revoked")
	}
	for _, a := range []string{"prepaid_s", "acct_inst_s"} {
		s.notePrepaid(ctx, a)
		s.noteAccountFunding(a, true)
		_ = s.revokeWalletFreeTier(ctx, a, "w", "stripe_dispute", false)
		if s.hasSpendableFunding(a) || s.allowanceActive(ctx, a, prepaidMarker) {
			t.Fatal("revoke clear", a)
		}
		s.notePrepaid(ctx, a)
		s.noteAccountFunding(a, true)
		_ = s.recheckWalletFreeTierFromBalance(ctx, a, "w")
		if s.hasSpendableFunding(a) || (!isPrepaidAccount(a) && s.allowanceActive(ctx, a, prepaidMarker)) {
			t.Fatal("recheck clear", a)
		}
	}
	_ = store.CreateAccount(ctx, storage.Account{AccountID: "acct_wr3", Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "default", CreatedAt: now})
	_ = store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_wr3", Provider: "evm", ProviderUserID: "0x3", CreatedAt: now})
	k3, _ := issueKey(t, store, cfg, "acct_wr3")
	rd3, rd3r := make(chan struct{}), make(chan struct{})
	go func() {
		q := httptest.NewRequest("GET", "/v1/balance", nil)
		q.Header.Set("Authorization", "Bearer "+k3)
		s.Handler().ServeHTTP(httptest.NewRecorder(), q)
		close(rd3)
	}()
	<-w3s
	go func() { _ = s.recheckWalletFreeTierFromBalance(ctx, "acct_wr3", "w3"); close(rd3r) }()
	<-w3r
	close(w3a)
	<-rd3
	close(w3b)
	<-rd3r
	if !s.isPrepaidOnlyAccountBestEffort("acct_wr3") || s.hasSpendableFunding("acct_wr3") {
		t.Fatal("wr3")
	}
	s.noteAccountFunding("prepaid_opt", true)
	optFunded := true
	oDone := make(chan struct{})
	go func() { optFunded = s.probePrepaidBalanceAndNote(ctx, "prepaid_opt"); close(oDone) }()
	<-oSt
	s.notePrepaid(ctx, "prepaid_opt")
	close(oPr)
	<-oDone
	if optFunded || s.hasSpendableFunding("prepaid_opt") || !s.allowanceActive(ctx, "prepaid_opt", prepaidMarker) {
		t.Fatal("opt")
	}
	_ = store.CreateAccount(ctx, storage.Account{AccountID: "acct_wr4", Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "default", CreatedAt: now})
	_ = store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_wr4", Provider: "evm", ProviderUserID: "0x4", CreatedAt: now})
	k4, _ := issueKey(t, store, cfg, "acct_wr4")
	rd4, rd4r := make(chan struct{}), make(chan struct{})
	go func() { _ = s.recheckWalletFreeTierFromBalance(ctx, "acct_wr4", "w4"); close(rd4r) }()
	<-w4s
	go func() {
		q := httptest.NewRequest("GET", "/v1/balance", nil)
		q.Header.Set("Authorization", "Bearer "+k4)
		s.Handler().ServeHTTP(httptest.NewRecorder(), q)
		close(rd4)
	}()
	<-w4r
	close(w4b)
	<-rd4
	close(w4a)
	<-rd4r
	if s.isPrepaidOnlyAccountBestEffort("acct_wr4") || !s.hasSpendableFunding("acct_wr4") {
		t.Fatal("wr4")
	}
	_ = store.CreateAccount(ctx, storage.Account{AccountID: "acct_wr5", Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "default", CreatedAt: now})
	_ = store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_wr5", Provider: "evm", ProviderUserID: "0x5", CreatedAt: now})
	_, _ = store.UpgradeWalletPrepaidToDefault(ctx, "acct_wr5", storage.AuditEvent{EventID: "e5", RequestID: "r5", AccountID: "acct_wr5", Actor: "acct_wr5", Type: "wallet_free_tier_unlocked", Payload: `{"reason":"paid_deposit"}`, CreatedAt: now})
	obs5 := s.beginObs("acct_wr5")
	defer s.endObs("acct_wr5")
	s.noteConfirmedFundingSeq("acct_wr5", obs5)
	if err := s.syncWalletFreeTierFromBalance(ctx, "acct_wr5", "w5", []byte(`{"paid":"0.00","available":"5.00"}`), true); err != nil {
		t.Fatal(err)
	}
	if !s.isPrepaidOnlyAccountBestEffort("acct_wr5") {
		t.Fatal("wr5")
	}
	_ = store.CreateAccount(ctx, storage.Account{AccountID: "acct_wr6", Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "default", CreatedAt: now})
	_ = store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_wr6", Provider: "evm", ProviderUserID: "0x6", CreatedAt: now})
	k6, _ := issueKey(t, store, cfg, "acct_wr6")
	_, _ = store.UpgradeWalletPrepaidToDefault(ctx, "acct_wr6", storage.AuditEvent{EventID: "e6", RequestID: "r6", AccountID: "acct_wr6", Actor: "acct_wr6", Type: "wallet_free_tier_unlocked", Payload: `{"reason":"paid_deposit"}`, CreatedAt: now})
	rd6, rd6r := make(chan struct{}), make(chan struct{})
	go func() { _ = s.recheckWalletFreeTierFromBalance(ctx, "acct_wr6", "w6"); close(rd6r) }()
	<-w6s
	go func() {
		q := httptest.NewRequest("GET", "/v1/balance", nil)
		q.Header.Set("Authorization", "Bearer "+k6)
		s.Handler().ServeHTTP(httptest.NewRecorder(), q)
		close(rd6)
	}()
	<-w6r
	close(w6b)
	<-rd6
	close(w6a)
	<-rd6r
	if !s.isPrepaidOnlyAccountBestEffort("acct_wr6") || !s.hasSpendableFunding("acct_wr6") {
		t.Fatal("wr6")
	}
	_ = store.CreateAccount(ctx, storage.Account{AccountID: "acct_wr7", Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "default", CreatedAt: now})
	_ = store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_wr7", Provider: "evm", ProviderUserID: "0x7", CreatedAt: now})
	k7, _ := issueKey(t, store, cfg, "acct_wr7")
	rd7, rd7r := make(chan struct{}), make(chan struct{})
	go func() { _ = s.recheckWalletFreeTierFromBalance(ctx, "acct_wr7", "w7"); close(rd7r) }()
	<-w7s
	go func() {
		q := httptest.NewRequest("GET", "/v1/balance", nil)
		q.Header.Set("Authorization", "Bearer "+k7)
		s.Handler().ServeHTTP(httptest.NewRecorder(), q)
		close(rd7)
	}()
	<-w7r
	close(w7a)
	<-rd7r
	close(w7b)
	<-rd7
	if s.isPrepaidOnlyAccountBestEffort("acct_wr7") || !s.hasSpendableFunding("acct_wr7") {
		t.Fatal("wr7")
	}
	_ = store.CreateAccount(ctx, storage.Account{AccountID: "acct_wr8", Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "default", CreatedAt: now})
	_ = store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_wr8", Provider: "evm", ProviderUserID: "0x8", CreatedAt: now})
	k8, _ := issueKey(t, store, cfg, "acct_wr8")
	_, _ = store.UpgradeWalletPrepaidToDefault(ctx, "acct_wr8", storage.AuditEvent{EventID: "e8", RequestID: "r8", AccountID: "acct_wr8", Actor: "acct_wr8", Type: "wallet_free_tier_unlocked", Payload: `{"reason":"paid_deposit"}`, CreatedAt: now})
	rd8, rd8r := make(chan struct{}), make(chan struct{})
	go func() { _ = s.recheckWalletFreeTierFromBalance(ctx, "acct_wr8", "w8"); close(rd8r) }()
	<-w8s
	go func() {
		q := httptest.NewRequest("POST", "/v1/balance/deposit-tx", strings.NewReader(`{"tx_hash":"0xabc"}`))
		q.Header.Set("Authorization", "Bearer "+k8)
		q.Header.Set("Content-Type", "application/json")
		s.Handler().ServeHTTP(httptest.NewRecorder(), q)
		close(rd8)
	}()
	<-w8r
	close(w8b)
	<-rd8
	close(w8a)
	<-rd8r
	if s.isPrepaidOnlyAccountBestEffort("acct_wr8") || !s.hasSpendableFunding("acct_wr8") {
		t.Fatal("wr8")
	}
	for _, tc := range []struct {
		id      string
		s, a    chan struct{}
		r, b    chan struct{}
		t1First bool
	}{
		{"acct_wr9", w9s, w9a, w9r, w9b, true},
		{"acct_wr10", w10s, w10a, w10r, w10b, false},
	} {
		_ = store.CreateAccount(ctx, storage.Account{AccountID: tc.id, Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "default", CreatedAt: now})
		_ = store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: tc.id, Provider: "evm", ProviderUserID: tc.id, CreatedAt: now})
		kt, _ := issueKey(t, store, cfg, tc.id)
		_, _ = store.UpgradeWalletPrepaidToDefault(ctx, tc.id, storage.AuditEvent{EventID: "e_" + tc.id, RequestID: "r_" + tc.id, AccountID: tc.id, Actor: tc.id, Type: "wallet_free_tier_unlocked", Payload: `{"reason":"paid_deposit"}`, CreatedAt: now})
		dDone, rDone := make(chan struct{}), make(chan struct{})
		go func() {
			q := httptest.NewRequest("POST", "/v1/balance/deposit-tx", strings.NewReader(`{"tx_hash":"0xabc"}`))
			q.Header.Set("Authorization", "Bearer "+kt)
			q.Header.Set("Content-Type", "application/json")
			s.Handler().ServeHTTP(httptest.NewRecorder(), q)
			close(dDone)
		}()
		<-tc.s
		go func() { _ = s.recheckWalletFreeTierFromBalance(ctx, tc.id, "w_"+tc.id); close(rDone) }()
		<-tc.r
		if tc.t1First {
			close(tc.b)
			<-rDone
			close(tc.a)
			<-dDone
		} else {
			close(tc.a)
			<-dDone
			close(tc.b)
			<-rDone
		}
		if s.isPrepaidOnlyAccountBestEffort(tc.id) || !s.hasSpendableFunding(tc.id) {
			t.Fatal(tc.id)
		}
	}
	_ = store.CreateAccount(ctx, storage.Account{AccountID: "acct_wrd", Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "default", CreatedAt: now})
	_ = store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_wrd", Provider: "evm", ProviderUserID: "0xwrd", CreatedAt: now})
	kd, _ := issueKey(t, store, cfg, "acct_wrd")
	dDone := make(chan struct{})
	go func() {
		q := httptest.NewRequest("POST", "/v1/balance/deposit-tx", strings.NewReader(`{"tx_hash":"0xdef"}`))
		q.Header.Set("Authorization", "Bearer "+kd)
		q.Header.Set("Content-Type", "application/json")
		s.Handler().ServeHTTP(httptest.NewRecorder(), q)
		close(dDone)
	}()
	<-wds
	if err := s.revokeWalletFreeTier(ctx, "acct_wrd", "wd", "stripe_dispute", false); err != nil {
		t.Fatal(err)
	}
	close(wda)
	<-dDone
	if !s.isPrepaidOnlyAccountBestEffort("acct_wrd") || s.hasSpendableFunding("acct_wrd") {
		t.Fatal("wrd")
	}
	_ = store.CreateAccount(ctx, storage.Account{AccountID: "acct_wr_nd", Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "default", CreatedAt: now})
	_ = store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: "acct_wr_nd", Provider: "evm", ProviderUserID: "0xwrnd", CreatedAt: now})
	knd, _ := issueKey(t, store, cfg, "acct_wr_nd")
	_, _ = store.UpgradeWalletPrepaidToDefault(ctx, "acct_wr_nd", storage.AuditEvent{EventID: "end", RequestID: "rnd", AccountID: "acct_wr_nd", Actor: "acct_wr_nd", Type: "wallet_free_tier_unlocked", Payload: `{"reason":"paid_deposit"}`, CreatedAt: now})
	ndDone := make(chan struct{})
	go func() {
		q := httptest.NewRequest("POST", "/v1/balance/deposit-tx", strings.NewReader(`{"tx_hash":"0x123"}`))
		q.Header.Set("Authorization", "Bearer "+knd)
		q.Header.Set("Content-Type", "application/json")
		s.Handler().ServeHTTP(httptest.NewRecorder(), q)
		close(ndDone)
	}()
	<-wnds
	if err := s.revokeWalletFreeTier(ctx, "acct_wr_nd", "rnd", "refund", true); err != nil {
		t.Fatal(err)
	}
	close(wnda)
	<-ndDone
	if !s.hasSpendableFunding("acct_wr_nd") || s.isPrepaidOnlyAccountBestEffort("acct_wr_nd") {
		t.Fatal("wr_nd")
	}
}
