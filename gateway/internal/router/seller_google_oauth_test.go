package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

func TestSellerGoogleOAuthAuthBindAndUnverifiedRejection(t *testing.T) {
	ctx := context.Background()
	gg := &mutableFakeOAuth{identity: auth.OAuthIdentity{
		ProviderUserID: "gg-verified-1",
		Email:          "alice@example.com",
		Scopes:         []string{"openid", "email"},
	}}
	e := newSellerAPIEnvConfig(t, true, "777", enableGoogleTestOAuth, WithGoogleOAuthProvider(gg))
	gw := e.srv.store.(*sqlite.Store)

	// Seed a verified Google OAuth Console account (non-empty deliverable email)
	// and an unverified Google OAuth account (email="" when email_verified: false).
	verifiedKey := createAccountAndKey(t, gw, e.srv.cfg, "acct_google_verified")
	if err := gw.AddAccountIdentity(ctx, storage.AccountIdentity{
		AccountID: "acct_google_verified", Provider: "google", ProviderUserID: "gg-verified-1",
		Email: "alice@example.com", CreatedAt: fixedNow(),
	}); err != nil {
		t.Fatalf("AddAccountIdentity verified: %v", err)
	}
	unverifiedKey := createAccountAndKey(t, gw, e.srv.cfg, "acct_google_unverified")
	if err := gw.AddAccountIdentity(ctx, storage.AccountIdentity{
		AccountID: "acct_google_unverified", Provider: "google", ProviderUserID: "gg-unverified-1",
		Email: "", CreatedAt: fixedNow(),
	}); err != nil {
		t.Fatalf("AddAccountIdentity unverified: %v", err)
	}

	// 1. Verified Google Console account is accepted on /v1/seller/offers and /v1/seller/payouts/convert-credits.
	if st, out := e.do(t, http.MethodGet, "/v1/seller/offers", verifiedKey, nil); st != http.StatusOK {
		t.Fatalf("verified Google GET /v1/seller/offers: %d %v", st, out)
	}
	if st, out := e.do(t, http.MethodPost, "/v1/seller/payouts/convert-credits", verifiedKey, map[string]any{
		"idempotency_key": "idem-google-1", "amount_credits": 50_000,
	}); st != http.StatusOK {
		t.Fatalf("verified Google convert-credits: %d %v", st, out)
	}

	// 2. Unverified Google account (email == "") is rejected with 403 seller_console_auth_required.
	if st, out := e.do(t, http.MethodGet, "/v1/seller/offers", unverifiedKey, nil); st != http.StatusForbidden || errCode(out) != "seller_console_auth_required" {
		t.Fatalf("unverified Google GET /v1/seller/offers: got %d %v, want 403 seller_console_auth_required", st, out)
	}

	// 3. Google OAuth action=seller_bind issues a fresh bind ticket for verified Google email,
	//    which binds the Base payout wallet with SIWE signature.
	startRec := httptest.NewRecorder()
	e.h.ServeHTTP(startRec, httptest.NewRequest(http.MethodGet, "/auth/google/start?action=seller_bind&return_to="+url.QueryEscape(testReturnTo), nil))
	if startRec.Code != http.StatusFound {
		t.Fatalf("google seller_bind start: %d %s", startRec.Code, startRec.Body.String())
	}
	loc, err := url.Parse(startRec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse start location: %v", err)
	}
	stParam := loc.Query().Get("state")
	var sessCookie *http.Cookie
	for _, c := range startRec.Result().Cookies() {
		if c.Name == "mp_google_oauth_session" {
			sessCookie = c
		}
	}
	if stParam == "" || sessCookie == nil {
		t.Fatalf("missing state or cookie on google seller_bind start")
	}
	cbReq := httptest.NewRequest(http.MethodGet, "/auth/google/callback?code=ok&state="+url.QueryEscape(stParam), nil)
	cbReq.AddCookie(sessCookie)
	cbRec := httptest.NewRecorder()
	e.h.ServeHTTP(cbRec, cbReq)
	if cbRec.Code != http.StatusFound {
		t.Fatalf("google seller_bind callback: %d %s", cbRec.Code, cbRec.Body.String())
	}
	cbLoc, err := url.Parse(cbRec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse callback location: %v", err)
	}
	frag, err := url.ParseQuery(cbLoc.Fragment)
	if err != nil {
		t.Fatalf("parse callback fragment: %v", err)
	}
	ticket := frag.Get("seller_bind")
	if ticket == "" {
		t.Fatalf("expected #seller_bind ticket in Google callback redirect %q", cbLoc.String())
	}

	// Bind payout wallet using that Google fresh-signin ticket + SIWE signature.
	priv, _ := secp256k1.GeneratePrivateKey()
	addr, nonce, sig := e.signedChallenge(t, priv)
	if st, out := e.doWith(t, http.MethodPost, "/v1/seller/payout-wallet", verifiedKey, map[string]string{SellerBindTicketHeader: ticket}, map[string]any{
		"payout_address": addr, "nonce": nonce, "signature": sig,
	}); st != http.StatusOK || out["payout_address"] != addr {
		t.Fatalf("google payout wallet bind: %d %v", st, out)
	}

	// 4. Google OAuth action=seller_bind for an unverified Google email redirects with ?error=seller_console_auth_required and mints no ticket.
	gg.identity = auth.OAuthIdentity{
		ProviderUserID: "gg-unverified-1",
		Email:          "",
		Scopes:         []string{"openid", "email"},
	}
	startRec2 := httptest.NewRecorder()
	e.h.ServeHTTP(startRec2, httptest.NewRequest(http.MethodGet, "/auth/google/start?action=seller_bind&return_to="+url.QueryEscape(testReturnTo), nil))
	loc2, _ := url.Parse(startRec2.Header().Get("Location"))
	var sessCookie2 *http.Cookie
	for _, c := range startRec2.Result().Cookies() {
		if c.Name == "mp_google_oauth_session" {
			sessCookie2 = c
		}
	}
	cbReq2 := httptest.NewRequest(http.MethodGet, "/auth/google/callback?code=ok&state="+url.QueryEscape(loc2.Query().Get("state")), nil)
	cbReq2.AddCookie(sessCookie2)
	cbRec2 := httptest.NewRecorder()
	e.h.ServeHTTP(cbRec2, cbReq2)
	cbLoc2, _ := url.Parse(cbRec2.Header().Get("Location"))
	if cbLoc2.Query().Get("error") != "seller_console_auth_required" || cbLoc2.Fragment != "" {
		t.Fatalf("unverified Google seller_bind redirect = %q, want ?error=seller_console_auth_required and empty fragment", cbLoc2.String())
	}

	// 5. Setting auth.google_oauth_enabled=false blocks new /auth/google/start?action=seller_bind (503)
	//    while existing Console key for verifiedAcct keeps working on /v1/seller/offers.
	e.srv.cfg.Auth.GoogleOAuthEnabled = false
	offRec := httptest.NewRecorder()
	e.h.ServeHTTP(offRec, httptest.NewRequest(http.MethodGet, "/auth/google/start?action=seller_bind&return_to="+url.QueryEscape(testReturnTo), nil))
	if offRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("disabled google start status = %d, want 503", offRec.Code)
	}
	if st, out := e.do(t, http.MethodGet, "/v1/seller/offers", verifiedKey, nil); st != http.StatusOK {
		t.Fatalf("existing verified Google key after google_oauth_enabled=false: %d %v", st, out)
	}
	_ = config.Config{}
}

type mutableFakeOAuth struct {
	identity auth.OAuthIdentity
}

func (m *mutableFakeOAuth) Exchange(_ context.Context, _, _ string) (auth.OAuthIdentity, error) {
	return m.identity, nil
}
