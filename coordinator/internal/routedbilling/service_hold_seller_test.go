package routedbilling

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
	"github.com/rs/zerolog"
)

const (
	holdSellerPayoutTok = "payout-token-test"
	holdSellerAddr      = "0x3333333333333333333333333333333333333333"
	holdSellerAddr2     = "0x4444444444444444444444444444444444444444"
)

type holdSellerFixture struct {
	svc      *Service
	h        http.Handler
	store    *billing.Store
	outcomes map[string]int
	logs     *bytes.Buffer
}

func newHoldSellerFixture(t *testing.T, require bool) *holdSellerFixture {
	t.Helper()
	svc, store := newTestService(t, map[string]config.RateCardEntry{
		"qwen-4-35b-a3b-uncensored": {PromptCreditsPerMtok: 120_000, CompletionCreditsPerMtok: 720_000},
	})
	f := &holdSellerFixture{svc: svc, store: store, outcomes: map[string]int{}, logs: &bytes.Buffer{}}
	svc.cfg.SellerLedgerCredentials = auth.GatewayRouteCredentials{Tokens: []string{holdSellerPayoutTok}}
	svc.cfg.RequireSellerBinding = require
	svc.cfg.OnSellerBinding = func(o string) { f.outcomes[o]++ }
	svc.cfg.Logger = zerolog.New(f.logs)
	f.h = WithSellerAccounts(svc, "operator-key-test")
	mustCreditCrypto(t, store, "acct-buyer", "0xpayerbuyer", "buyer", 1_000_000_000, time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC))
	return f
}

func (f *holdSellerFixture) admit(t *testing.T, reqID string) string {
	t.Helper()
	rec := doReq(t, f.svc, "svc-token-test", "admit", admitRequest{
		AccountID: "acct-buyer", RequestID: reqID, Model: "qwen-4-35b-a3b-uncensored",
		Funding: "prepaid", MaxPromptTokensBound: 10_000, MaxOutputTokensBound: 10_000,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("admit %s: %d %s", reqID, rec.Code, rec.Body.String())
	}
	var adm admitResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &adm); err != nil {
		t.Fatal(err)
	}
	return adm.HoldID
}

func (f *holdSellerFixture) bind(t *testing.T, tok string, body holdSellerRequest) (int, string) {
	t.Helper()
	rec := doSLReq(t, f.h, http.MethodPost, tok, "hold-seller", body)
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &env)
	return rec.Code, env.Error.Code
}

func (f *holdSellerFixture) close(t *testing.T, req closeRequest) (int, string, closeResponse) {
	t.Helper()
	if req.SettleReason == "" {
		req.SettleReason = "completed"
	}
	rec := doReq(t, f.svc, "svc-token-test", "close", req)
	var env struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	var out closeResponse
	if rec.Code == http.StatusOK {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
	} else {
		_ = json.Unmarshal(rec.Body.Bytes(), &env)
	}
	return rec.Code, env.Error.Code, out
}

func sellerClose(holdID, offer, seller, addr string) closeRequest {
	return closeRequest{
		HoldID: holdID, PromptTokens: 10_000, CompletionTokens: 10_000,
		SupplierOfferID: offer, SellerAccountID: seller, SellerPayoutAddress: addr, SellerEarnedCredits: 1_000_000,
	}
}

func sellerEarnedTotal(t *testing.T, store *billing.Store, seller string) int64 {
	t.Helper()
	sum, err := store.GetSellerEarningsSummary(context.Background(), seller, 50, time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	return sum.TotalEarned
}

// The seller recorded on a hold with the payout credential is the only one
// a close can pay; the general gateway token can neither record a seller nor
// close the hold naming a different one.
func TestHoldSellerRecordedSellerIsTheOnlyOnePaid(t *testing.T) {
	f := newHoldSellerFixture(t, true)
	hold := f.admit(t, "req-bound")
	rec := holdSellerRequest{HoldID: hold, SupplierOfferID: "off-1", SellerAccountID: "acct-seller", SellerPayoutAddress: strings.ToLower(holdSellerAddr)}

	if code, _ := f.bind(t, "svc-token-test", rec); code != http.StatusUnauthorized {
		t.Fatalf("bind with the general token: %d, want 401", code)
	}
	if code, _ := f.bind(t, holdSellerPayoutTok, rec); code != http.StatusOK {
		t.Fatalf("bind: %d", code)
	}
	// Same seller again: the stored record (idempotent).
	if code, _ := f.bind(t, holdSellerPayoutTok, rec); code != http.StatusOK {
		t.Fatalf("repeat bind: %d", code)
	}
	// A different seller, offer or address is refused.
	for _, other := range []holdSellerRequest{
		{HoldID: hold, SupplierOfferID: "off-1", SellerAccountID: "acct-other", SellerPayoutAddress: holdSellerAddr},
		{HoldID: hold, SupplierOfferID: "off-2", SellerAccountID: "acct-seller", SellerPayoutAddress: holdSellerAddr},
		{HoldID: hold, SupplierOfferID: "off-1", SellerAccountID: "acct-seller", SellerPayoutAddress: holdSellerAddr2},
	} {
		if code, errCode := f.bind(t, holdSellerPayoutTok, other); code != http.StatusConflict || errCode != "routed_hold_seller_mismatch" {
			t.Fatalf("rebind %+v: %d %s", other, code, errCode)
		}
	}
	// Closes naming another seller are refused and leave the hold open.
	for _, bad := range []closeRequest{
		sellerClose(hold, "off-1", "acct-other", holdSellerAddr),
		sellerClose(hold, "off-2", "acct-seller", holdSellerAddr),
		sellerClose(hold, "off-1", "acct-seller", holdSellerAddr2),
		sellerClose(hold, "", "acct-other", holdSellerAddr),
	} {
		if code, errCode, _ := f.close(t, bad); code != http.StatusConflict || errCode != "routed_hold_seller_mismatch" {
			t.Fatalf("close %+v: %d %s", bad, code, errCode)
		}
	}
	if got := sellerEarnedTotal(t, f.store, "acct-other"); got != 0 {
		t.Fatalf("other seller earned %d", got)
	}
	if !strings.Contains(f.logs.String(), `"event":"routed_seller_mismatch"`) || !strings.Contains(f.logs.String(), `"requested_seller_account_id":"acct-other"`) {
		t.Fatalf("mismatch not logged: %s", f.logs.String())
	}
	// The recorded seller closes (checksummed address equals the recorded
	// lowercase one) and is paid.
	code, errCode, out := f.close(t, sellerClose(hold, "off-1", "acct-seller", holdSellerAddr))
	if code != http.StatusOK || out.SellerEarnedCredits <= 0 || out.SupplierOfferID != "off-1" {
		t.Fatalf("matching close: %d %s %+v", code, errCode, out)
	}
	if got := sellerEarnedTotal(t, f.store, "acct-seller"); got != out.SellerEarnedCredits {
		t.Fatalf("seller earned %d, close said %d", got, out.SellerEarnedCredits)
	}
	// A replayed close returns the stored charge whatever it names.
	if code, _, again := f.close(t, sellerClose(hold, "off-1", "acct-other", holdSellerAddr)); code != http.StatusOK || again.ChargeID != out.ChargeID {
		t.Fatalf("replay: %d %+v", code, again)
	}
	// No record on a charged hold.
	other := f.admit(t, "req-closed")
	if code, _, _ := f.close(t, closeRequest{HoldID: other, PromptTokens: 1, CompletionTokens: 1}); code != http.StatusOK {
		t.Fatalf("plain close: %d", code)
	}
	if code, errCode := f.bind(t, holdSellerPayoutTok, holdSellerRequest{HoldID: other, SupplierOfferID: "off-1", SellerAccountID: "acct-seller"}); code != http.StatusConflict || errCode != "routed_hold_conflict" {
		t.Fatalf("bind on closed hold: %d %s", code, errCode)
	}
	if f.outcomes[SellerBindingRecorded] != 2 || f.outcomes[billing.RoutedSellerBindingMatched] != 1 || f.outcomes[SellerBindingMismatch] != 7 {
		t.Fatalf("outcomes: %v", f.outcomes)
	}
}

// A bound hold may close without a seller (the gateway decided not to pay
// it); nothing is attributed.
func TestHoldSellerBoundHoldClosesWithoutSeller(t *testing.T) {
	f := newHoldSellerFixture(t, true)
	hold := f.admit(t, "req-noseller")
	if code, _ := f.bind(t, holdSellerPayoutTok, holdSellerRequest{HoldID: hold, SupplierOfferID: "off-1", SellerAccountID: "acct-seller", SellerPayoutAddress: holdSellerAddr}); code != http.StatusOK {
		t.Fatalf("bind: %d", code)
	}
	code, _, out := f.close(t, closeRequest{HoldID: hold, PromptTokens: 10, CompletionTokens: 10})
	if code != http.StatusOK || out.SupplierOfferID != "" || out.SellerEarnedCredits != 0 {
		t.Fatalf("close: %d %+v", code, out)
	}
	if got := sellerEarnedTotal(t, f.store, "acct-seller"); got != 0 {
		t.Fatalf("seller earned %d", got)
	}
}

// Without a record: with require_seller_binding off the close is accepted
// as before (legacy) and counted; with it on a close naming a seller is
// refused and one naming none still closes.
func TestHoldSellerUnboundHolds(t *testing.T) {
	t.Run("legacy accepted when not required", func(t *testing.T) {
		f := newHoldSellerFixture(t, false)
		hold := f.admit(t, "req-legacy")
		code, _, out := f.close(t, sellerClose(hold, "off-1", "acct-seller", holdSellerAddr))
		if code != http.StatusOK || out.SellerEarnedCredits <= 0 {
			t.Fatalf("legacy close: %d %+v", code, out)
		}
		if f.outcomes[billing.RoutedSellerBindingLegacy] != 1 {
			t.Fatalf("outcomes: %v", f.outcomes)
		}
		if !strings.Contains(f.logs.String(), `"event":"routed_seller_legacy_close"`) {
			t.Fatalf("legacy close not logged: %s", f.logs.String())
		}
	})
	t.Run("refused when required", func(t *testing.T) {
		f := newHoldSellerFixture(t, true)
		hold := f.admit(t, "req-unbound")
		if code, errCode, _ := f.close(t, sellerClose(hold, "off-1", "acct-seller", holdSellerAddr)); code != http.StatusConflict || errCode != "routed_hold_seller_mismatch" {
			t.Fatalf("unbound seller close: %d %s", code, errCode)
		}
		if !strings.Contains(f.logs.String(), `"reason":"unbound"`) {
			t.Fatalf("unbound refusal not logged: %s", f.logs.String())
		}
		code, _, out := f.close(t, closeRequest{HoldID: hold, PromptTokens: 10, CompletionTokens: 10})
		if code != http.StatusOK || out.SupplierOfferID != "" {
			t.Fatalf("seller-less close: %d %+v", code, out)
		}
	})
}

func TestHoldSellerRequestValidation(t *testing.T) {
	f := newHoldSellerFixture(t, true)
	hold := f.admit(t, "req-valid")
	for _, tc := range []struct {
		body     holdSellerRequest
		code     int
		wantCode string
	}{
		{holdSellerRequest{HoldID: "missing", SupplierOfferID: "o", SellerAccountID: "s"}, http.StatusNotFound, "routed_hold_not_found"},
		{holdSellerRequest{HoldID: hold, SellerAccountID: "s"}, http.StatusBadRequest, "invalid_request"},
		{holdSellerRequest{HoldID: hold, SupplierOfferID: "o"}, http.StatusBadRequest, "invalid_request"},
		{holdSellerRequest{HoldID: hold, SupplierOfferID: strings.Repeat("o", 257), SellerAccountID: "s"}, http.StatusBadRequest, "invalid_request"},
	} {
		if code, errCode := f.bind(t, holdSellerPayoutTok, tc.body); code != tc.code || errCode != tc.wantCode {
			t.Fatalf("%+v: %d %s, want %d %s", tc.body, code, errCode, tc.code, tc.wantCode)
		}
	}
	// Unknown fields are refused, as on every routed route.
	rec := doSLReq(t, f.h, http.MethodPost, holdSellerPayoutTok, "hold-seller", map[string]any{"hold_id": hold, "supplier_offer_id": "o", "seller_account_id": "s", "seller_earned_credits": 5})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field: %d", rec.Code)
	}
	// Non-POST methods are refused with 405 method_not_allowed.
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		mrec := doSLReq(t, f.h, method, holdSellerPayoutTok, "hold-seller", nil)
		if mrec.Code != http.StatusMethodNotAllowed || errCode(t, mrec.Body.Bytes()) != "method_not_allowed" || mrec.Header().Get("Allow") != http.MethodPost {
			t.Fatalf("method %s: status=%d allow=%q body=%s", method, mrec.Code, mrec.Header().Get("Allow"), mrec.Body.String())
		}
	}
	// General gateway token is refused with 401 once gateway_payout_token is set.
	grec := doSLReq(t, f.h, http.MethodPost, "svc-token-test", "hold-seller", holdSellerRequest{HoldID: hold, SupplierOfferID: "o", SellerAccountID: "s"})
	if grec.Code != http.StatusUnauthorized {
		t.Fatalf("general token with payout token configured: status=%d body=%s, want 401", grec.Code, grec.Body.String())
	}
	// An invalid payout address is recorded as none, as close reads it; a
	// close naming the same invalid address then matches.
	if code, _ := f.bind(t, holdSellerPayoutTok, holdSellerRequest{HoldID: hold, SupplierOfferID: "o", SellerAccountID: "s", SellerPayoutAddress: "not-an-address"}); code != http.StatusOK {
		t.Fatalf("bind invalid address: %d", code)
	}
	if code, errCode, out := f.close(t, sellerClose(hold, "o", "s", "0x0000000000000000000000000000000000000000")); code != http.StatusOK || out.SellerEarnedCredits != 0 {
		t.Fatalf("close with no usable address: %d %s %+v", code, errCode, out)
	}
}

// A database from before this change has holds and no routed_hold_sellers
// table. Opening it creates the table without touching the holds, and a hold
// admitted before then closes on the legacy path.
func TestHoldSellerTableCreatedOnExistingDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	rs, err := requestlog.OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	store, err := billing.NewStore(rs.DB())
	if err != nil {
		t.Fatal(err)
	}
	svc := New(Config{GatewayServiceToken: "svc-token-test", RewardsConfig: func() config.RewardsConfig {
		return config.RewardsConfig{RateCard: map[string]config.RateCardEntry{"m": {PromptCreditsPerMtok: 120_000, CompletionCreditsPerMtok: 720_000}}, GlobalMultiplier: 1}
	}}, store)
	now := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
	svc.now = func() time.Time { return now }
	mustCreditCrypto(t, store, "acct-old", "0xpayerold", "old", 1_000_000_000, now)
	rec := doReq(t, svc, "svc-token-test", "admit", admitRequest{AccountID: "acct-old", RequestID: "req-old", Model: "m", Funding: "prepaid", MaxPromptTokensBound: 1000, MaxOutputTokensBound: 1000})
	if rec.Code != http.StatusOK {
		t.Fatalf("admit: %d %s", rec.Code, rec.Body.String())
	}
	var adm admitResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &adm)
	// Make the database look like one from before the change.
	for _, q := range []string{`DROP TRIGGER routed_hold_sellers_no_update`, `DROP TRIGGER routed_hold_sellers_no_delete`, `DROP TABLE routed_hold_sellers`} {
		if _, err := rs.DB().Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	// Reopen: the store creates the table again.
	store2, err := billing.NewStore(rs.DB())
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err := rs.DB().QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'routed_hold_sellers'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("routed_hold_sellers not created: %d %v", n, err)
	}
	svc2 := New(Config{GatewayServiceToken: "svc-token-test", RewardsConfig: svc.cfg.RewardsConfig}, store2)
	svc2.now = svc.now
	code := doReq(t, svc2, "svc-token-test", "close", sellerClose(adm.HoldID, "off-old", "acct-seller-old", holdSellerAddr)).Code
	if code != http.StatusOK {
		t.Fatalf("legacy hold close: %d", code)
	}
	_ = rs.Close()
}
