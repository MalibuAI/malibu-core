package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
)

func enableGoogleTestOAuth(cfg *config.Config) {
	cfg.Auth.GoogleOAuthEnabled = true
	cfg.Auth.OAuth.Google.ClientID = "google-client-id"
	cfg.Auth.OAuth.Google.ClientSecret = "google-client-secret"
	cfg.Auth.OAuth.CallbackAllowlist = append(cfg.Auth.OAuth.CallbackAllowlist, "https://api.malibu.tech/auth/google/callback")
}

func startGoogleOAuth(t *testing.T, h http.Handler, extraQuery string) (string, *http.Cookie) {
	t.Helper()
	path := "/auth/google/start?return_to=" + url.QueryEscape(testReturnTo) + extraQuery
	req := httptest.NewRequest(http.MethodGet, path, nil)
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	if resp.Code != http.StatusFound {
		t.Fatalf("google start status=%d body=%s", resp.Code, resp.Body.String())
	}
	loc, err := url.Parse(resp.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse location: %v", err)
	}
	if loc.Host != "accounts.google.com" {
		t.Fatalf("expected Google authorize host, got %q", loc.String())
	}
	if got := loc.Query().Get("redirect_uri"); got != "https://api.malibu.tech/auth/google/callback" {
		t.Fatalf("default redirect_uri = %q, want google callback", got)
	}
	state := loc.Query().Get("state")
	if state == "" {
		t.Fatal("state missing from Google authorize redirect")
	}
	for _, cookie := range resp.Result().Cookies() {
		if cookie.Name == "mp_google_oauth_session" {
			if cookie.Path != "/auth/google" {
				t.Fatalf("google cookie path = %q, want /auth/google", cookie.Path)
			}
			return state, cookie
		}
	}
	t.Fatal("mp_google_oauth_session cookie missing")
	return "", nil
}

func TestGoogleOAuthDisabledRoutesAndStatus(t *testing.T) {
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, nil)

	for _, path := range []string{"/auth/google/start", "/auth/google/callback"} {
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, path, nil))
		if resp.Code != http.StatusNotFound {
			t.Fatalf("%s when disabled status=%d, want 404", path, resp.Code)
		}
	}

	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
	if resp.Code != http.StatusOK {
		t.Fatalf("/v1/status status=%d body=%s", resp.Code, resp.Body.String())
	}
	var body struct {
		Auth struct {
			GitHub bool `json:"github"`
			Google bool `json:"google"`
		} `json:"auth"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /v1/status: %v", err)
	}
	if !body.Auth.GitHub || body.Auth.Google {
		t.Fatalf("unexpected /v1/status auth flags: %+v", body.Auth)
	}
}

func TestGoogleOAuthSignInHandoffMintAndScopeReject(t *testing.T) {
	googleID := auth.OAuthIdentity{
		ProviderUserID: "google-sub-1",
		Email:          "alice@example.com",
		Scopes:         []string{"openid", "email", "profile"},
	}
	h, store, _, _ := newTestHarnessConfig(t, fakeOAuth{}, enableGoogleTestOAuth, WithGoogleOAuthProvider(fakeOAuth{identity: googleID}))

	// /v1/status advertises google: true.
	statusResp := httptest.NewRecorder()
	h.ServeHTTP(statusResp, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
	var statusBody struct {
		Auth struct {
			GitHub bool `json:"github"`
			Google bool `json:"google"`
		} `json:"auth"`
	}
	if err := json.Unmarshal(statusResp.Body.Bytes(), &statusBody); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if !statusBody.Auth.GitHub || !statusBody.Auth.Google {
		t.Fatalf("expected both providers enabled in /v1/status, got %+v", statusBody.Auth)
	}

	// New Google account signup + handoff exchange issues a key and sets default quota class.
	state, cookie := startGoogleOAuth(t, h, "")
	cbReq := httptest.NewRequest(http.MethodGet, "/auth/google/callback?code=ok&state="+url.QueryEscape(state), nil)
	cbReq.AddCookie(cookie)
	cbResp := httptest.NewRecorder()
	h.ServeHTTP(cbResp, cbReq)
	if cbResp.Code != http.StatusFound || !strings.HasPrefix(cbResp.Header().Get("Location"), testReturnTo+"?handoff=") {
		t.Fatalf("callback status=%d loc=%q body=%s", cbResp.Code, cbResp.Header().Get("Location"), cbResp.Body.String())
	}
	key1 := exchangeHandoff(t, h, cbResp)
	if !strings.HasPrefix(key1, "mp_") {
		t.Fatalf("expected API key, got %q", key1)
	}
	acct, err := store.LookupAccountByIdentity(context.Background(), "google", "google-sub-1")
	if err != nil {
		t.Fatalf("LookupAccountByIdentity: %v", err)
	}
	if acct.QuotaClass != "default" {
		t.Fatalf("QuotaClass = %q, want default", acct.QuotaClass)
	}

	// Returning user without ?action=mint redirects with ?error=no_key and backfills email.
	// Confirm /v1/account/notifications sees email_on_file for Google identity.
	notifReq := httptest.NewRequest(http.MethodGet, "/v1/account/notifications", nil)
	notifReq.Header.Set("Authorization", "Bearer "+key1)
	notifResp := httptest.NewRecorder()
	h.ServeHTTP(notifResp, notifReq)
	if notifResp.Code != http.StatusOK || !strings.Contains(notifResp.Body.String(), `"email_on_file":true`) {
		t.Fatalf("/v1/account/notifications = %d body=%s", notifResp.Code, notifResp.Body.String())
	}

	state2, cookie2 := startGoogleOAuth(t, h, "")
	cbReq2 := httptest.NewRequest(http.MethodGet, "/auth/google/callback?code=ok&state="+url.QueryEscape(state2), nil)
	cbReq2.AddCookie(cookie2)
	cbResp2 := httptest.NewRecorder()
	h.ServeHTTP(cbResp2, cbReq2)
	if cbResp2.Code != http.StatusFound || !strings.Contains(cbResp2.Header().Get("Location"), "error=no_key") {
		t.Fatalf("returning without mint status=%d loc=%q", cbResp2.Code, cbResp2.Header().Get("Location"))
	}

	// Returning user with ?action=mint issues a fresh API key.
	state3, cookie3 := startGoogleOAuth(t, h, "&action=mint")
	cbReq3 := httptest.NewRequest(http.MethodGet, "/auth/google/callback?code=ok&state="+url.QueryEscape(state3), nil)
	cbReq3.AddCookie(cookie3)
	cbResp3 := httptest.NewRecorder()
	h.ServeHTTP(cbResp3, cbReq3)
	key2 := exchangeHandoff(t, h, cbResp3)
	if !strings.HasPrefix(key2, "mp_") || key2 == key1 {
		t.Fatalf("expected fresh key on mint, got %q (first %q)", key2, key1)
	}
	keys, err := store.ListAPIKeys(context.Background(), acct.AccountID)
	if err != nil || len(keys) != 2 {
		t.Fatalf("expected 2 active keys, got %d err=%v", len(keys), err)
	}

	// Forbidden Google scope redirects back with oauth_scope_forbidden.
	hBad, _, _, _ := newTestHarnessConfig(t, fakeOAuth{}, enableGoogleTestOAuth, WithGoogleOAuthProvider(fakeOAuth{err: auth.ErrForbiddenScope}))
	stateBad, cookieBad := startGoogleOAuth(t, hBad, "")
	cbBad := httptest.NewRecorder()
	reqBad := httptest.NewRequest(http.MethodGet, "/auth/google/callback?code=ok&state="+url.QueryEscape(stateBad), nil)
	reqBad.AddCookie(cookieBad)
	hBad.ServeHTTP(cbBad, reqBad)
	if cbBad.Code != http.StatusFound || !strings.Contains(cbBad.Header().Get("Location"), "error=oauth_scope_forbidden") {
		t.Fatalf("forbidden scope redirect = %d loc=%q", cbBad.Code, cbBad.Header().Get("Location"))
	}
}

func TestGoogleOAuthIdentityIsolationFromGitHub(t *testing.T) {
	ghID := auth.OAuthIdentity{ProviderUserID: "gh-123", Email: "shared@example.com", Scopes: []string{"read:user", "user:email"}}
	ggID := auth.OAuthIdentity{ProviderUserID: "google-sub-123", Email: "shared@example.com", Scopes: []string{"openid", "email"}}
	h, store, _, _ := newTestHarnessConfig(t, fakeOAuth{identity: ghID}, enableGoogleTestOAuth, WithGoogleOAuthProvider(fakeOAuth{identity: ggID}))

	ghState, ghCookie := startOAuth(t, h, "https://api.malibu.tech/auth/github/callback")
	ghReq := httptest.NewRequest(http.MethodGet, "/auth/github/callback?code=ok&state="+url.QueryEscape(ghState), nil)
	ghReq.AddCookie(ghCookie)
	ghResp := httptest.NewRecorder()
	h.ServeHTTP(ghResp, ghReq)
	if !strings.HasPrefix(exchangeHandoff(t, h, ghResp), "mp_") {
		t.Fatal("github signup handoff failed")
	}

	ggState, ggCookie := startGoogleOAuth(t, h, "")
	ggReq := httptest.NewRequest(http.MethodGet, "/auth/google/callback?code=ok&state="+url.QueryEscape(ggState), nil)
	ggReq.AddCookie(ggCookie)
	ggResp := httptest.NewRecorder()
	h.ServeHTTP(ggResp, ggReq)
	if !strings.HasPrefix(exchangeHandoff(t, h, ggResp), "mp_") {
		t.Fatal("google signup handoff failed")
	}

	ghAcct, err := store.LookupAccountByIdentity(context.Background(), "github", "gh-123")
	if err != nil {
		t.Fatalf("LookupAccountByIdentity github: %v", err)
	}
	ggAcct, err := store.LookupAccountByIdentity(context.Background(), "google", "google-sub-123")
	if err != nil {
		t.Fatalf("LookupAccountByIdentity google: %v", err)
	}
	if ghAcct.AccountID != ggAcct.AccountID {
		t.Fatalf("GitHub and Google accounts with identical verified email must link (gh=%s gg=%s)", ghAcct.AccountID, ggAcct.AccountID)
	}
}

func TestGoogleOAuthRejectsSellerBindAndCrossProviderReplay(t *testing.T) {
	h, _, _, _ := newTestHarnessConfig(t,
		fakeOAuth{identity: auth.OAuthIdentity{ProviderUserID: "gh-1", Scopes: []string{"read:user"}}},
		enableGoogleTestOAuth,
		WithGoogleOAuthProvider(fakeOAuth{identity: auth.OAuthIdentity{ProviderUserID: "gg-1", Scopes: []string{"openid", "email"}}}),
	)

	// Unknown action is rejected; ?action=seller_bind is allowed on Google (SPEC-056 v0.4.19).
	badAction := httptest.NewRecorder()
	h.ServeHTTP(badAction, httptest.NewRequest(http.MethodGet, "/auth/google/start?action=bogus&return_to="+url.QueryEscape(testReturnTo), nil))
	if badAction.Code != http.StatusBadRequest {
		t.Fatalf("bogus action on google status=%d body=%s", badAction.Code, badAction.Body.String())
	}
	assertErrorCode(t, badAction.Body.String(), "oauth_action_unknown")

	bindResp := httptest.NewRecorder()
	h.ServeHTTP(bindResp, httptest.NewRequest(http.MethodGet, "/auth/google/start?action=seller_bind&return_to="+url.QueryEscape(testReturnTo), nil))
	if bindResp.Code != http.StatusFound {
		t.Fatalf("seller_bind on google status=%d body=%s, want 302", bindResp.Code, bindResp.Body.String())
	}

	// Cross-provider callback URI on start must be rejected.
	crossStart := httptest.NewRecorder()
	h.ServeHTTP(crossStart, httptest.NewRequest(http.MethodGet, "/auth/google/start?return_to="+url.QueryEscape(testReturnTo)+"&redirect_uri="+url.QueryEscape("https://api.malibu.tech/auth/github/callback"), nil))
	if crossStart.Code != http.StatusBadRequest {
		t.Fatalf("github callback on google start status=%d body=%s", crossStart.Code, crossStart.Body.String())
	}
	assertErrorCode(t, crossStart.Body.String(), "oauth_callback_not_allowed")

	// State + session minted by /auth/github/start cannot be replayed against /auth/google/callback.
	ghState, ghCookie := startOAuth(t, h, "https://api.malibu.tech/auth/github/callback")
	replayReq := httptest.NewRequest(http.MethodGet, "/auth/google/callback?code=ok&state="+url.QueryEscape(ghState), nil)
	replayReq.AddCookie(&http.Cookie{Name: "mp_google_oauth_session", Value: ghCookie.Value})
	replayResp := httptest.NewRecorder()
	h.ServeHTTP(replayResp, replayReq)
	if replayResp.Code != http.StatusBadRequest {
		t.Fatalf("cross-provider replay status=%d body=%s", replayResp.Code, replayResp.Body.String())
	}
	assertErrorCode(t, replayResp.Body.String(), "oauth_callback_not_allowed")
}

func TestGoogleOAuthSignupCapsIsolatedFromGitHub(t *testing.T) {
	ggProvider := &seqGoogleOAuth{}
	h, _, _, _ := newTestHarnessConfig(t,
		fakeOAuth{identity: auth.OAuthIdentity{ProviderUserID: "gh-user-cap", Scopes: []string{"read:user"}}},
		func(cfg *config.Config) {
			enableGoogleTestOAuth(cfg)
			cfg.Quotas.GoogleSignupAccountsPerIPPerDay = 1
			cfg.Quotas.GitHubSignupAccountsPerIPPerDay = 1
		},
		WithGoogleOAuthProvider(ggProvider),
	)

	// First Google signup succeeds.
	st1, ck1 := startGoogleOAuth(t, h, "")
	req1 := httptest.NewRequest(http.MethodGet, "/auth/google/callback?code=ok&state="+url.QueryEscape(st1), nil)
	req1.RemoteAddr = "198.51.100.10:1234"
	req1.AddCookie(ck1)
	resp1 := httptest.NewRecorder()
	h.ServeHTTP(resp1, req1)
	if !strings.HasPrefix(exchangeHandoff(t, h, resp1), "mp_") {
		t.Fatal("first google signup failed")
	}

	// Second Google signup from the same IP hits the Google IP cap.
	st2, ck2 := startGoogleOAuth(t, h, "")
	req2 := httptest.NewRequest(http.MethodGet, "/auth/google/callback?code=ok&state="+url.QueryEscape(st2), nil)
	req2.RemoteAddr = "198.51.100.10:1235"
	req2.AddCookie(ck2)
	resp2 := httptest.NewRecorder()
	h.ServeHTTP(resp2, req2)
	if resp2.Code != http.StatusFound || !strings.Contains(resp2.Header().Get("Location"), "error=signup_rate_limited") {
		t.Fatalf("second google signup expected signup_rate_limited, got %d loc=%q", resp2.Code, resp2.Header().Get("Location"))
	}

	// GitHub signup from the exact same IP still succeeds (rails are isolated).
	ghSt, ghCk := startOAuth(t, h, "https://api.malibu.tech/auth/github/callback")
	ghReq := httptest.NewRequest(http.MethodGet, "/auth/github/callback?code=ok&state="+url.QueryEscape(ghSt), nil)
	ghReq.RemoteAddr = "198.51.100.10:1236"
	ghReq.AddCookie(ghCk)
	ghResp := httptest.NewRecorder()
	h.ServeHTTP(ghResp, ghReq)
	if !strings.HasPrefix(exchangeHandoff(t, h, ghResp), "mp_") {
		t.Fatal("github signup from same IP should not share google cap")
	}

	// /admin/signup-metrics tracks google creations, surfaces, and denials separately.
	mReq := httptest.NewRequest(http.MethodGet, "/admin/signup-metrics", nil)
	mReq.Header.Set("Authorization", "Bearer operator-key")
	mResp := httptest.NewRecorder()
	h.ServeHTTP(mResp, mReq)
	if mResp.Code != http.StatusOK {
		t.Fatalf("/admin/signup-metrics = %d body=%s", mResp.Code, mResp.Body.String())
	}
	var metrics struct {
		Created24h map[string]int            `json:"signups_created_24h"`
		Surfaces   map[string]map[string]any `json:"issuance_surfaces"`
		Denials    map[string]map[string]int `json:"signup_rate_limited"`
	}
	if err := json.Unmarshal(mResp.Body.Bytes(), &metrics); err != nil {
		t.Fatalf("decode signup-metrics: %v", err)
	}
	if metrics.Created24h["google"] != 1 || metrics.Created24h["github"] != 1 {
		t.Fatalf("signups_created_24h = %+v, want google=1 github=1", metrics.Created24h)
	}
	if _, ok := metrics.Surfaces["signup_google"]; !ok {
		t.Fatalf("missing signup_google in issuance_surfaces: %+v", metrics.Surfaces)
	}
	if metrics.Denials["google"]["24h"] != 1 {
		t.Fatalf("google denials = %+v, want 24h=1", metrics.Denials["google"])
	}
}

func TestGoogleOAuthSubnetAndGlobalCapsEnforced(t *testing.T) {
	ggProvider := &seqGoogleOAuth{}
	h, _, _, _ := newTestHarnessConfig(t,
		fakeOAuth{},
		func(cfg *config.Config) {
			enableGoogleTestOAuth(cfg)
			cfg.Quotas.GoogleSignupAccountsPerIPPerDay = 5
			cfg.Quotas.GoogleSignupAccountsPerSubnetPerDay = 1
			cfg.Quotas.GoogleSignupGlobalPerDay = 2
		},
		WithGoogleOAuthProvider(ggProvider),
	)

	attempt := func(ip string) (int, string) {
		st, ck := startGoogleOAuth(t, h, "")
		req := httptest.NewRequest(http.MethodGet, "/auth/google/callback?code=ok&state="+url.QueryEscape(st), nil)
		req.RemoteAddr = ip + ":1234"
		req.AddCookie(ck)
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, req)
		return resp.Code, resp.Header().Get("Location")
	}

	// First IP in /24 succeeds.
	st1, ck1 := startGoogleOAuth(t, h, "")
	req1 := httptest.NewRequest(http.MethodGet, "/auth/google/callback?code=ok&state="+url.QueryEscape(st1), nil)
	req1.RemoteAddr = "198.51.100.11:1234"
	req1.AddCookie(ck1)
	resp1 := httptest.NewRecorder()
	h.ServeHTTP(resp1, req1)
	if !strings.HasPrefix(exchangeHandoff(t, h, resp1), "mp_") {
		t.Fatal("first google signup failed")
	}

	// Distinct IP in the same /24 subnet is refused when subnet cap is 1.
	code2, loc2 := attempt("198.51.100.12")
	if code2 != http.StatusFound || !strings.Contains(loc2, "error=signup_rate_limited") {
		t.Fatalf("same-subnet IP expected signup_rate_limited, got %d loc=%q", code2, loc2)
	}

	// IP in a different /24 subnet succeeds (global cap is 2).
	st3, ck3 := startGoogleOAuth(t, h, "")
	req3 := httptest.NewRequest(http.MethodGet, "/auth/google/callback?code=ok&state="+url.QueryEscape(st3), nil)
	req3.RemoteAddr = "198.51.101.11:1234"
	req3.AddCookie(ck3)
	resp3 := httptest.NewRecorder()
	h.ServeHTTP(resp3, req3)
	if !strings.HasPrefix(exchangeHandoff(t, h, resp3), "mp_") {
		t.Fatal("different-subnet google signup should succeed under global cap")
	}

	// IP in a third /24 subnet hits global cap (2).
	code4, loc4 := attempt("198.51.102.11")
	if code4 != http.StatusFound || !strings.Contains(loc4, "error=signup_rate_limited") {
		t.Fatalf("third-subnet IP expected global cap signup_rate_limited, got %d loc=%q", code4, loc4)
	}
}

type seqGoogleOAuth struct {
	seq atomic.Int32
}

func (s *seqGoogleOAuth) Exchange(context.Context, string, string) (auth.OAuthIdentity, error) {
	n := s.seq.Add(1)
	return auth.OAuthIdentity{
		ProviderUserID: "gg-seq-" + strconv.Itoa(int(n)),
		Email:          "seq@example.com",
		Scopes:         []string{"openid", "email"},
	}, nil
}
