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
	type pair struct {
		s1, r1, s2, r2 chan struct{}
		n              atomic.Int32
		res            []string
	}
	mc := func() chan struct{} { return make(chan struct{}) }
	np := func(r ...string) *pair { return &pair{s1: mc(), r1: mc(), s2: mc(), r2: mc(), res: r} }
	b0, b5, b9, bx := `{"paid":"0","available":"0"}`, `{"paid":"0","available":"5"}`, `{"paid":"9","available":"9"}`, `{"status":"credited","credited_usdc":"9","usdc_available":"9","available":"9"}`
	gs := map[string]*pair{
		"1": np(b9, b0), "2": np(b9, b0), "3": np(b9, b0), "4": np(b0, b9),
		"6": np(b5, b5), "7": np(b0, b9), "8": np(b0, bx), "9": np(bx, b0, b9),
		"a": np(bx, b0), "d": np(bx), "n": np(bx, b9),
	}
	st, pr, o1, o2 := mc(), mc(), mc(), mc()
	var inf atomic.Int32
	okJ := func(b string) *http.Response { return responseWithBody(200, nil, b) }
	c := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		a := r.Header.Get(prepaidAccountHeader)
		if a == "p1" || a == "a1" {
			if inf.Add(1) == 2 {
				close(st)
			}
			<-pr
		} else if a == "p2" {
			close(o1)
			<-o2
		} else if g := gs[a]; g != nil {
			k := int(g.n.Add(1))
			if k == 1 {
				close(g.s1)
				<-g.r1
			} else if k == 2 && len(g.res) > 1 && a != "1" && a != "2" && a != "n" {
				close(g.s2)
				<-g.r2
			}
			if k-1 < len(g.res) {
				return okJ(g.res[k-1]), nil
			}
		}
		return okJ(b0), nil
	})}
	_, store, _, cfg := newRetryHarness(t, c, nil)
	cfg.Quotas.WalletFreeTier.MinDepositUSD = 1
	s, ctx := New(cfg, store, nil, WithHTTPClient(c)), t.Context()
	hd, po, fu := s.Handler(), s.isPrepaidOnlyAccountBestEffort, s.hasSpendableFunding
	npd, naf, pb, rc, rv := s.notePrepaid, s.noteAccountFunding, s.probePrepaidBalanceAndNote, s.recheckWalletFreeTierFromBalance, s.revokeWalletFreeTier
	al := func(a string) bool { return s.allowanceActive(ctx, a, prepaidMarker) }
	goC := func(f func()) chan struct{} {
		d := mc()
		go func() { f(); close(d) }()
		return d
	}
	npd(ctx, "a1")
	naf("a1", true)
	dA := goC(func() { pb(ctx, "p1") })
	dB := goC(func() { pb(ctx, "a1") })
	<-st
	npd(ctx, "p1")
	naf("p1", true)
	npd(ctx, "cx")
	close(pr)
	<-dA
	<-dB
	if !al("p1") || !fu("p1") || fu("a1") {
		t.Fatal("probe")
	}
	naf("p2", true)
	of := true
	oD := goC(func() { of = pb(ctx, "p2") })
	<-o1
	npd(ctx, "p2")
	close(o2)
	<-oD
	if of || fu("p2") || !al("p2") {
		t.Fatal("opt")
	}
	for _, a := range []string{"prepaid_0", "acct_inst_0"} {
		npd(ctx, a)
		naf(a, true)
		_ = rv(ctx, a, "w", "sd", false)
		if fu(a) || al(a) {
			t.Fatal("rev", a)
		}
		npd(ctx, a)
		naf(a, true)
		_ = rc(ctx, a, "w")
		if fu(a) || (!isPrepaidAccount(a) && al(a)) {
			t.Fatal("rec", a)
		}
	}
	now, tb, bp, tp := s.now().UTC(), `{"tx_hash":"0x1"}`, "/v1/balance", "/v1/balance/deposit-tx"
	mkW := func(id string, upg bool) string {
		_ = store.CreateAccount(ctx, storage.Account{AccountID: id, Status: "active", QuotaClass: "prepaid", ConcurrencyClass: "default", CreatedAt: now})
		_ = store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: id, Provider: "evm", ProviderUserID: id, CreatedAt: now})
		k, _ := issueKey(t, store, cfg, id)
		if upg {
			_, _ = store.UpgradeWalletPrepaidToDefault(ctx, id, storage.AuditEvent{EventID: id, RequestID: "r", AccountID: id, Actor: id, Type: "wallet_free_tier_unlocked", Payload: `{"reason":"paid_deposit"}`, CreatedAt: now})
		}
		return k
	}
	nr, rq := httptest.NewRecorder, httptest.NewRequest
	doReq := func(k, p, b string) chan struct{} {
		return goC(func() {
			q := rq("GET", p, nil)
			if b != "" {
				q = rq("POST", p, strings.NewReader(b))
				q.Header.Set("Content-Type", "application/json")
			}
			q.Header.Set("Authorization", "Bearer "+k)
			hd.ServeHTTP(nr(), q)
		})
	}
	fin := func(c, d chan struct{}) { close(c); <-d }
	chkW := func(id string, wPO, wF bool) {
		if po(id) != wPO || fu(id) != wF {
			t.Fatal(id)
		}
	}
	mkW("5", true)
	s.noteConfirmedFundingSeq("5", s.beginObs("5"))
	defer s.endObs("5")
	if s.syncWalletFreeTierFromBalance(ctx, "5", "w", []byte(b5), true) != nil {
		t.Fatal("5")
	}
	chkW("5", true, false)
	for _, id := range []string{"1", "2"} {
		d := doReq(mkW(id, id == "1"), bp, "")
		<-gs[id].s1
		_ = rc(ctx, id, "w")
		fin(gs[id].r1, d)
		chkW(id, true, false)
	}
	for _, tc := range []struct {
		id, p, b       string
		u, c, f, po, w bool
	}{
		{"3", bp, "", false, false, true, true, false}, {"4", bp, "", false, true, false, false, true},
		{"6", bp, "", true, true, false, true, true}, {"7", bp, "", false, true, true, false, true},
		{"8", tp, tb, true, true, false, false, true}, {"9", tp, tb, true, false, false, false, true},
		{"a", tp, tb, true, false, true, false, true},
	} {
		k, g := mkW(tc.id, tc.u), gs[tc.id]
		pk := func(r bool) chan struct{} {
			if r {
				return goC(func() { _ = rc(ctx, tc.id, "w") })
			}
			return doReq(k, tc.p, tc.b)
		}
		d1 := pk(tc.c)
		<-g.s1
		d2 := pk(!tc.c)
		<-g.s2
		if !tc.f {
			fin(g.r2, d2)
			fin(g.r1, d1)
		} else {
			fin(g.r1, d1)
			fin(g.r2, d2)
		}
		chkW(tc.id, tc.po, tc.w)
	}
	for _, tc := range []struct {
		id, rs         string
		u, od, wPO, wF bool
	}{
		{"d", "d", false, false, true, false}, {"n", "r", true, true, false, true},
	} {
		g, d := gs[tc.id], doReq(mkW(tc.id, tc.u), tp, tb)
		<-g.s1
		if rv(ctx, tc.id, "rv", tc.rs, tc.od) != nil {
			t.Fatal(tc.id)
		}
		fin(g.r1, d)
		chkW(tc.id, tc.wPO, tc.wF)
	}
}
