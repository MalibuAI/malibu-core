package routedbilling

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
)

type stubHTTPSTV struct {
	v   bool
	err error
}

func (s stubHTTPSTV) CurrentBlockNumber(context.Context) (uint64, error) {
	return 100, s.err
}
func (s stubHTTPSTV) VerifyBaseUSDCTransfer(context.Context, string, string, string, int64, uint64) (bool, error) {
	return s.v, s.err
}
func (s stubHTTPSTV) VerifyBaseTxInvalidated(context.Context, string, string, int64, string, uint64) (bool, error) {
	return s.v, s.err
}

func doSLReq(t *testing.T, svc http.Handler, m, tok, p string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(m, SellerLedgerPrefix+p, bytes.NewReader(raw))
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	rec := httptest.NewRecorder()
	svc.ServeHTTP(rec, req)
	return rec
}

func TestSellerLedgerHTTPRoutesAndLifecycle(t *testing.T) {
	rs, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "sl.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rs.Close() })
	store, err := billing.NewStore(rs.DB())
	if err != nil {
		t.Fatal(err)
	}
	rc := config.RewardsConfig{RateCard: map[string]config.RateCardEntry{"qwen-4-35b-a3b-uncensored": {PromptCreditsPerMtok: 4_000_000, CompletionCreditsPerMtok: 6_000_000}}, GlobalMultiplier: 1, ProviderShare: 0.9}
	a, txh, t0 := func(c string) string { return "0x" + strings.Repeat(c, 40) }, func(c string) string { return "0x" + strings.Repeat(c, 64) }, time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	noHold := config.DefaultSellerLedgerConfig()
	noHold.HoldHours = config.SellerLevelValues{} // payout mechanics only; holds are covered below
	if _, err := store.SetSellerLedgerConfig(context.Background(), noHold); err != nil {
		t.Fatal(err)
	}
	svc := New(Config{GatewayServiceToken: "svc-token-test", RewardsConfig: func() config.RewardsConfig { return rc }, SellerTransferVerifier: stubHTTPSTV{v: true}, SellerTreasuryAddress: a("9")}, store)
	svc.now = func() time.Time { return t0 }
	type m = map[string]any
	sp := func(p, sa string, ex m, want int, out any) string {
		t.Helper()
		b := m{"seller_account_id": sa}
		for k, v := range ex {
			b[k] = v
		}
		rec := doSLReq(t, svc, http.MethodPost, "svc-token-test", p, b)
		if rec.Code != want {
			t.Fatalf("%s: %d!=%d %s", p, rec.Code, want, rec.Body.String())
		}
		if out != nil {
			_ = json.Unmarshal(rec.Body.Bytes(), out)
		}
		return rec.Body.String()
	}
	for _, tc := range []struct {
		m, tk string
		w     int
	}{{http.MethodPost, "", 401}, {http.MethodGet, "svc-token-test", 405}} {
		if r := doSLReq(t, svc, tc.m, tc.tk, "summary", m{"seller_account_id": "s1"}); r.Code != tc.w {
			t.Fatalf("%d!=%d", r.Code, tc.w)
		}
	}
	bW := a("b")
	mustCreditCrypto(t, store, "b1", bW, "hs", 25_000_000, t0)
	if cls := mustClose(t, svc, mustAdmit(t, svc, "b1", "rh1", 1_000_000, 1_000_000).HoldID, 1_000_000, 1_000_000, "o1", "s1", a("2"), 12_000_000); cls.SellerEarnedCredits != 9_500_000 {
		t.Fatal(cls.SellerEarnedCredits)
	}
	const pw, ps, pf, pc = "payouts/withdraw", "payouts/submit", "payouts/fail", "payouts/confirm"
	tx1, tx3 := txh("d"), txh("e")
	sp("wallet", "s1", m{"payout_address": "0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B"}, 200, nil)
	var p1, p2, p3 billing.SellerPayout
	sp(pw, "s1", m{"amount_credits": 6_000_000}, 200, &p1)
	for i := 0; i < 2; i++ {
		sp(pf, "s1", m{"payout_id": p1.PayoutID, "reason": "pre"}, 200, nil)
	}
	sp(pw, "s1", m{"amount_credits": 9_500_000, "mode": "self_submit"}, 200, &p2)
	for _, b := range []m{{"payout_id": p2.PayoutID, "tx_hash": tx1, "tx_nonce": 1}, {"seller_account_id": "s1", "payout_id": p2.PayoutID, "tx_hash": tx1}, {"seller_account_id": "s1", "payout_id": p2.PayoutID, "tx_hash": tx1, "tx_nonce": -1}} {
		if r := doSLReq(t, svc, http.MethodPost, "svc-token-test", ps, b); r.Code != 400 {
			t.Fatal(r.Code)
		}
	}
	sp(ps, "s1", m{"payout_id": p2.PayoutID, "tx_hash": tx1, "tx_nonce": 1}, 200, nil)
	sp(pf, "s1", m{"payout_id": p2.PayoutID, "reason": "x"}, 409, nil)
	for i := 0; i < 2; i++ {
		sp(pc, "s1", m{"payout_id": p2.PayoutID, "tx_hash": tx1}, 200, nil)
	}
	var sum billing.SellerEarningsSummary
	sp("summary", "s1", nil, 200, &sum)
	if sum.PaidCredits != 9_500_000 || sum.AvailableCredits != 0 || sum.InFlightCredits != 0 {
		t.Fatalf("sum: %+v", sum)
	}
	_ = mustClose(t, svc, mustAdmit(t, svc, "b1", "rh2", 1_000_000, 1_000_000).HoldID, 1_000_000, 1_000_000, "o2", "s2", a("3"), 9_500_000)
	if body := sp("wallet", "s2", m{"payout_address": bW}, 409, nil); !strings.Contains(body, "seller_payout_self_dealing") {
		t.Fatal(body)
	}
	sp("wallet", "s2", m{"payout_address": a("4")}, 200, nil)
	if body := sp("wallet", "s2", m{"payout_address": a("5")}, 409, nil); !strings.Contains(body, "seller_payout_wallet_locked") {
		t.Fatal(body)
	}
	sp("wallet", "s2", m{"payout_address": a("4")}, 200, nil)
	sp(pw, "s2", m{"amount_credits": 5_000_000}, 200, &p3)
	sp(ps, "s2", m{"payout_id": p3.PayoutID, "tx_hash": tx3, "tx_nonce": 2}, 409, nil) // sponsored: worker only
	sp(pf, "s2", m{"payout_id": p3.PayoutID, "reason": "s"}, 200, nil)
	sp(pw, "s2", m{"amount_credits": 5_000_000, "mode": "self_submit"}, 200, &p3)
	sp(ps, "s2", m{"payout_id": p3.PayoutID, "tx_hash": tx3, "tx_nonce": 2}, 200, nil)
	for _, tc := range []struct {
		v billing.BaseTransferVerifier
		w int
	}{{stubHTTPSTV{err: errors.New("rpc")}, 503}, {stubHTTPSTV{v: false}, 422}} {
		svc.cfg.SellerTransferVerifier = tc.v
		sp(pc, "s2", m{"payout_id": p3.PayoutID, "tx_hash": tx3}, tc.w, nil)
	}
	sp(pf, "s2", m{"payout_id": p3.PayoutID, "reason": "u"}, 409, nil)
	sp(ps, "s2", m{"payout_id": p2.PayoutID, "tx_hash": tx1, "tx_nonce": 1}, 404, nil)
	sp(pf, "s1", m{"payout_id": p3.PayoutID, "reason": "s"}, 404, nil)
	sp(pc, "s2", m{"payout_id": p2.PayoutID, "tx_hash": tx1}, 404, nil)
	sp("nope", "s1", nil, 404, nil)
	var lr struct {
		Payouts []billing.SellerPayout `json:"payouts"`
	}
	sp("payouts", "s1", m{"limit": 10}, 200, &lr)
	if len(lr.Payouts) != 2 {
		t.Fatal(len(lr.Payouts))
	}
	sum = billing.SellerEarningsSummary{}
	sp("summary", "s-o", nil, 200, &sum)
	if sum.TotalEarned != 0 || sum.AvailableCredits != 0 {
		t.Fatalf("other: %+v", sum)
	}
	svc.cfg.SellerTransferVerifier = nil
	sp(pw, "s2", m{"amount_credits": 4_500_000}, 503, nil)
	svc.cfg.SellerTransferVerifier = stubHTTPSTV{v: true}
	sp(pc, "s2", m{"payout_id": p3.PayoutID, "tx_hash": tx3}, 200, nil)
	// A frozen seller's withdraw is 423 seller_frozen.
	if _, err := store.SeedSellerPartnerTracks(context.Background(), nil, true, t0); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FreezeSeller(context.Background(), billing.SellerFreeze{SellerAccountID: "s2", CaseID: "k", Reason: "report", Actor: billing.SellerActorOperator}, true, t0); err != nil {
		t.Fatal(err)
	}
	if body := sp(pw, "s2", m{"amount_credits": 4_500_000}, 423, nil); !strings.Contains(body, "seller_frozen") {
		t.Fatal(body)
	}
}

func TestSellerLedgerHTTPTracksAndAuth(t *testing.T) {
	rs, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "sl2.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rs.Close() })
	store, err := billing.NewStore(rs.DB())
	if err != nil {
		t.Fatal(err)
	}
	const svcTok, opKey = "svc-token-test", "operator-key-test"
	base := New(Config{GatewayServiceToken: svcTok}, store)
	base.now = func() time.Time { return time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC) }
	var svc http.Handler = WithSellerAccounts(base, opKey)
	type m = map[string]any
	call := func(method, tok, p string, body any, want int) string {
		t.Helper()
		rec := doSLReq(t, svc, method, tok, p, body)
		if rec.Code != want {
			t.Fatalf("%s %s: %d!=%d %s", method, p, rec.Code, want, rec.Body.String())
		}
		return rec.Body.String()
	}
	// track is operator-only: the Gateway service token never sets a track.
	call(http.MethodPost, svcTok, "track", m{"seller_account_id": "p", "track": "partner", "reason": "x"}, 401)
	call(http.MethodPost, "", "track", m{"seller_account_id": "p", "track": "partner", "reason": "x"}, 401)
	// One route table, default deny: an unlisted sub-path never reaches a
	// handler, and trailing-slash variants of operator routes are unknown.
	call(http.MethodPost, svcTok, "thaw", m{"seller_account_id": "p"}, 404)
	call(http.MethodPost, svcTok, "freeze/", m{"seller_account_id": "p"}, 404)
	call(http.MethodPost, "", "thaw", m{"seller_account_id": "p"}, 401)
	// unfreeze and void are operator-only; freeze takes either credential.
	for _, p := range []string{"unfreeze", "void"} {
		call(http.MethodPost, svcTok, p, m{"seller_account_id": "s"}, 401)
	}
	call(http.MethodPost, "", "freeze", m{"seller_account_id": "s"}, 401)
	// Gateway reads refuse the operator key and need GET.
	call(http.MethodGet, opKey, "accounts", nil, 401)
	call(http.MethodPost, svcTok, "config", m{}, 405)
	if body := call(http.MethodGet, svcTok, "config", nil, 200); !strings.Contains(body, `"hold_hours":{"new":72,"established":24,"trusted":0}`) || !strings.Contains(body, `"payout_cap_24h_credits":{"new":25000000,"established":150000000,"trusted":500000000}`) || !strings.Contains(body, `"promotion":{"established_after_days":7,"trusted_after_days":14,"trusted_min_matured_credits":100000000}`) {
		t.Fatal(body)
	}
	// An invalid stored policy serves the strictest holds and caps without
	// promotion (the moving-up job promotes nobody).
	if _, err := rs.DB().Exec(`INSERT INTO seller_ledger_meta (key,value,updated_at_utc) VALUES ('policy','{}','x') ON CONFLICT(key) DO UPDATE SET value='{}'`); err != nil {
		t.Fatal(err)
	}
	if body := call(http.MethodGet, svcTok, "config", nil, 200); strings.Contains(body, `"promotion"`) || !strings.Contains(body, `"hold_hours":{"new":72,"established":72,"trusted":72}`) {
		t.Fatal(body)
	}
	if _, err := rs.DB().Exec(`DELETE FROM seller_ledger_meta WHERE key='policy'`); err != nil {
		t.Fatal(err)
	}
	if body := call(http.MethodPost, opKey, "track", m{"seller_account_id": "p", "track": "gold", "reason": "x"}, 400); !strings.Contains(body, "seller_track_invalid") {
		t.Fatal(body)
	}
	if body := call(http.MethodPost, opKey, "track", m{"seller_account_id": "p", "track": "partner", "reason": "agreement", "payout_cap_24h_credits": 900_000_000}, 200); !strings.Contains(body, `"trust_level":null`) || !strings.Contains(body, `"payout_cap_24h_credits":900000000`) {
		t.Fatal(body)
	}
	call(http.MethodPost, opKey, "track", m{"seller_account_id": "o", "track": "open", "reason": "self-serve"}, 200)
	body := call(http.MethodGet, svcTok, "accounts", nil, 200)
	for _, want := range []string{`{"seller_account_id":"o","track":"open","trust_level":"new","frozen":false}`, `{"seller_account_id":"p","track":"partner","trust_level":null,"frozen":false}`} {
		if !strings.Contains(body, want) {
			t.Fatalf("accounts %s missing %s", body, want)
		}
	}
	// The Gateway never freezes a partner; an operator may.
	if body := call(http.MethodPost, svcTok, "freeze", m{"seller_account_id": "p", "case_id": "c1", "reason": "report"}, 403); !strings.Contains(body, "seller_freeze_operator_only") {
		t.Fatal(body)
	}
	// Any freeze waits for the one-time partner seed.
	if body := call(http.MethodPost, svcTok, "freeze", m{"seller_account_id": "f", "case_id": "c2", "reason": "report"}, 503); !strings.Contains(body, "seller_accounts_unavailable") {
		t.Fatal(body)
	}
	call(http.MethodPost, opKey, "freeze", m{"seller_account_id": "p", "case_id": "c1", "reason": "review"}, 503)
	if _, err := store.SeedSellerPartnerTracks(context.Background(), nil, true, time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	call(http.MethodPost, opKey, "freeze", m{"seller_account_id": "p", "case_id": "c1", "reason": "review"}, 200)
	call(http.MethodPost, svcTok, "freeze", m{"seller_account_id": "f", "case_id": "c2", "reason": "report"}, 200)
	if body := call(http.MethodGet, svcTok, "accounts", nil, 200); !strings.Contains(body, `{"seller_account_id":"f","track":"open","trust_level":"new","frozen":true}`) {
		t.Fatal(body)
	}
	call(http.MethodPost, opKey, "unfreeze", m{"seller_account_id": "p", "case_id": "c1"}, 200)
	call(http.MethodPost, opKey, "void", m{"seller_account_id": "f", "case_id": "v1", "reason": "none"}, 200)
	if body := call(http.MethodPost, opKey, "void", m{"seller_account_id": "p", "case_id": "v1", "reason": "x"}, 409); !strings.Contains(body, "seller_void_case_conflict") {
		t.Fatal(body)
	}
	call(http.MethodPost, opKey, "void", m{"seller_account_id": "f", "case_id": "v2", "reason": "x", "amount_credits": 5}, 400)
	var sum billing.SellerEarningsSummary
	if err := json.Unmarshal([]byte(call(http.MethodPost, svcTok, "summary", m{"seller_account_id": "o"}, 200)), &sum); err != nil || sum.Track != "open" || sum.HoldWindowHours != 72 || sum.PayoutCap24h != 25_000_000 || sum.NextMatureAtUTC != nil {
		t.Fatalf("summary %+v %v", sum, err)
	}
	// An operator key equal to the service token authorizes nothing operator-only.
	svc = WithSellerAccounts(base, svcTok)
	call(http.MethodPost, svcTok, "track", m{"seller_account_id": "p", "track": "open", "reason": "x"}, 401)
	call(http.MethodPost, svcTok, "void", m{"seller_account_id": "f", "case_id": "v3", "reason": "x"}, 401)
	call(http.MethodPost, svcTok, "freeze", m{"seller_account_id": "p", "case_id": "c4", "reason": "x"}, 403)
}
