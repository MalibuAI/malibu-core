package router

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/notifications"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

type fakeAppleVerifier struct {
	mu       sync.Mutex
	identity auth.AppleIdentity
	err      error
}

func (f *fakeAppleVerifier) Verify(_ context.Context, _, _ string, _ time.Time) (auth.AppleIdentity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return auth.AppleIdentity{}, f.err
	}
	return f.identity, nil
}

type captureEmailSender struct {
	mu   sync.Mutex
	msgs []notifications.Message
}

func (c *captureEmailSender) Send(_ context.Context, msg notifications.Message) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.msgs = append(c.msgs, msg)
	return "msg_test", nil
}

func (c *captureEmailSender) lastCode(t *testing.T) string {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.msgs) == 0 {
		t.Fatal("expected an email message to be sent")
	}
	re := regexp.MustCompile(`\b([0-9]{6})\b`)
	m := re.FindStringSubmatch(c.msgs[len(c.msgs)-1].Text)
	if len(m) < 2 {
		t.Fatalf("could not find 6-digit code in %q", c.msgs[len(c.msgs)-1].Text)
	}
	return m[1]
}

func enableAppleAndEmailTestAuth(cfg *config.Config) {
	enableGoogleTestOAuth(cfg)
	cfg.Auth.KeyHashSecret = "test-key-hash-secret-32-bytes-min"
	cfg.Auth.AppleAuthEnabled = true
	cfg.Auth.Apple.AllowedAudiences = []string{"tech.malibu.ios"}
	cfg.Auth.Apple.JWKSURL = "https://appleid.apple.com/auth/keys"
	cfg.Auth.Apple.Issuer = "https://appleid.apple.com"
	cfg.Auth.EmailOTPAuthEnabled = true
	cfg.Auth.OAuth.ReturnToAllowlist = append(cfg.Auth.OAuth.ReturnToAllowlist, "malibu-signin://auth/callback")
}

func postJSON(h http.Handler, path string, body any) *httptest.ResponseRecorder {
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestAppleAndEmailAuthLinkToGoogleAccountAndIsolateGitHub(t *testing.T) {
	now := time.Now().UTC()
	ggID := auth.OAuthIdentity{ProviderUserID: "gg-alice", Email: "alice.smith@gmail.com", Scopes: []string{"openid", "email"}}
	ghID := auth.OAuthIdentity{ProviderUserID: "gh-alice", Email: "alice.smith@gmail.com", Scopes: []string{"read:user", "user:email"}}
	apple := &fakeAppleVerifier{identity: auth.AppleIdentity{
		Sub: "apple-alice", Email: "alicesmith@gmail.com", EmailVerified: true, IsPrivateEmail: false, ExpiresAt: now.Add(time.Hour),
		TokenHash: func() []byte { s := sha256.Sum256([]byte("tok-apple-1")); return s[:] }(),
	}}
	mailer := &captureEmailSender{}

	h, store, _, _ := newTestHarnessConfig(t,
		fakeOAuth{identity: ghID},
		enableAppleAndEmailTestAuth,
		WithGoogleOAuthProvider(fakeOAuth{identity: ggID}),
		WithAppleVerifier(apple),
		WithEmailAuthSender(mailer),
	)

	// 1. Seed Google account and confirm handoff response includes key_id and key_prefix.
	ggState, ggCookie := startGoogleOAuth(t, h, "")
	ggReq := httptest.NewRequest(http.MethodGet, "/auth/google/callback?code=ok&state="+url.QueryEscape(ggState), nil)
	ggReq.AddCookie(ggCookie)
	ggResp := httptest.NewRecorder()
	h.ServeHTTP(ggResp, ggReq)
	loc, _ := url.Parse(ggResp.Header().Get("Location"))
	handoffRec := postJSON(h, "/auth/handoff/exchange", map[string]any{"handoff": loc.Query().Get("handoff")})
	if handoffRec.Code != http.StatusOK {
		t.Fatalf("handoff exchange failed: %d %s", handoffRec.Code, handoffRec.Body.String())
	}
	var handoffBody struct {
		APIKey    string `json:"api_key"`
		KeyID     string `json:"key_id"`
		KeyPrefix string `json:"key_prefix"`
		Email     string `json:"email"`
	}
	if err := json.Unmarshal(handoffRec.Body.Bytes(), &handoffBody); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(handoffBody.APIKey, "mp_") || handoffBody.KeyID == "" || handoffBody.KeyPrefix == "" || handoffBody.Email != "alice.smith@gmail.com" {
		t.Fatalf("unexpected handoff body: %+v", handoffBody)
	}
	ggAcct, err := store.LookupAccountByIdentity(context.Background(), "google", "gg-alice")
	if err != nil {
		t.Fatal(err)
	}

	// 2. GitHub with verified deliverable email links via CanonicalEmail (matching Google).
	ghState, ghCookie := startOAuth(t, h, "https://api.malibu.tech/auth/github/callback")
	ghReq := httptest.NewRequest(http.MethodGet, "/auth/github/callback?code=ok&state="+url.QueryEscape(ghState), nil)
	ghReq.AddCookie(ghCookie)
	ghResp := httptest.NewRecorder()
	h.ServeHTTP(ghResp, ghReq)
	ghAcct, err := store.LookupAccountByIdentity(context.Background(), "github", "gh-alice")
	if err != nil || ghAcct.AccountID != ggAcct.AccountID {
		t.Fatalf("verified github email must link to google account: gh=%+v gg=%+v err=%v", ghAcct, ggAcct, err)
	}

	// 3. Apple Sign-In with matching verified Gmail links to Google account.
	appleRec := postJSON(h, "/v1/auth/apple/exchange", map[string]any{
		"identity_token": "tok-apple-1",
		"nonce":          "nonce-1234567890abcdef",
	})
	if appleRec.Code != http.StatusOK {
		t.Fatalf("apple exchange failed: %d %s", appleRec.Code, appleRec.Body.String())
	}
	var appleBody struct {
		APIKey         string `json:"api_key"`
		KeyID          string `json:"key_id"`
		KeyPrefix      string `json:"key_prefix"`
		Email          string `json:"email"`
		IsNew          bool   `json:"is_new_account"`
		LinkedExisting bool   `json:"linked_existing_account"`
	}
	if err := json.Unmarshal(appleRec.Body.Bytes(), &appleBody); err != nil {
		t.Fatal(err)
	}
	if appleBody.IsNew || !appleBody.LinkedExisting || !strings.HasPrefix(appleBody.APIKey, "mp_") || appleBody.Email != "alicesmith@gmail.com" {
		t.Fatalf("expected apple link to existing google account: %+v", appleBody)
	}
	appleAcct, err := store.LookupAccountByIdentity(context.Background(), "apple", "apple-alice")
	if err != nil || appleAcct.AccountID != ggAcct.AccountID {
		t.Fatalf("apple should map to ggAcct=%s, got %+v err=%v", ggAcct.AccountID, appleAcct, err)
	}

	// 4. Replaying same Apple identity token fails 401 apple_token_reused.
	replayRec := postJSON(h, "/v1/auth/apple/exchange", map[string]any{
		"identity_token": "tok-apple-1",
		"nonce":          "nonce-1234567890abcdef",
	})
	if replayRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 replay, got %d %s", replayRec.Code, replayRec.Body.String())
	}
	assertErrorCode(t, replayRec.Body.String(), "apple_token_reused")

	// 5. Email OTP with matching canonical Gmail links to the same Google account.
	startRec := postJSON(h, "/v1/auth/email/start", map[string]any{"email": "alice.smith+ios@googlemail.com"})
	if startRec.Code != http.StatusOK {
		t.Fatalf("email start failed: %d %s", startRec.Code, startRec.Body.String())
	}
	var startBody struct {
		ChallengeID string `json:"challenge_id"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(startRec.Body.Bytes(), &startBody); err != nil {
		t.Fatal(err)
	}
	code := mailer.lastCode(t)

	verifyRec := postJSON(h, "/v1/auth/email/verify", map[string]any{
		"challenge_id": startBody.ChallengeID,
		"email":        "alice.smith+ios@googlemail.com",
		"code":         code,
	})
	if verifyRec.Code != http.StatusOK {
		t.Fatalf("email verify failed: %d %s", verifyRec.Code, verifyRec.Body.String())
	}
	var verifyBody struct {
		APIKey         string `json:"api_key"`
		Email          string `json:"email"`
		IsNew          bool   `json:"is_new_account"`
		LinkedExisting bool   `json:"linked_existing_account"`
	}
	if err := json.Unmarshal(verifyRec.Body.Bytes(), &verifyBody); err != nil {
		t.Fatal(err)
	}
	if verifyBody.IsNew || !verifyBody.LinkedExisting || !strings.HasPrefix(verifyBody.APIKey, "mp_") || verifyBody.Email != "alice.smith+ios@googlemail.com" {
		t.Fatalf("expected email OTP link to google account: %+v", verifyBody)
	}
	emailAcct, err := store.LookupAccountByIdentity(context.Background(), "email", storage.CanonicalEmail("alice.smith+ios@googlemail.com"))
	if err != nil || emailAcct.AccountID != ggAcct.AccountID {
		t.Fatalf("email should map to ggAcct=%s, got %+v err=%v", ggAcct.AccountID, emailAcct, err)
	}

	// 6. Reusing the consumed OTP fails 401 email_code_invalid.
	reuseRec := postJSON(h, "/v1/auth/email/verify", map[string]any{
		"challenge_id": startBody.ChallengeID,
		"email":        "alice.smith+ios@googlemail.com",
		"code":         code,
	})
	if reuseRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on reused OTP, got %d %s", reuseRec.Code, reuseRec.Body.String())
	}
}

func TestGoogleOAuthLinksToExistingEmailAccount(t *testing.T) {
	mailer := &captureEmailSender{}
	ggID := auth.OAuthIdentity{ProviderUserID: "gg-new", Email: "new.buyer@gmail.com", Scopes: []string{"openid", "email"}}
	h, store, _, _ := newTestHarnessConfig(t,
		fakeOAuth{},
		enableAppleAndEmailTestAuth,
		WithGoogleOAuthProvider(fakeOAuth{identity: ggID}),
		WithEmailAuthSender(mailer),
	)

	startRec := postJSON(h, "/v1/auth/email/start", map[string]any{"email": "newbuyer@gmail.com"})
	if startRec.Code != http.StatusOK {
		t.Fatalf("email start failed: %d %s", startRec.Code, startRec.Body.String())
	}
	var startBody struct {
		ChallengeID string `json:"challenge_id"`
	}
	_ = json.Unmarshal(startRec.Body.Bytes(), &startBody)
	verifyRec := postJSON(h, "/v1/auth/email/verify", map[string]any{
		"challenge_id": startBody.ChallengeID,
		"email":        "newbuyer@gmail.com",
		"code":         mailer.lastCode(t),
	})
	if verifyRec.Code != http.StatusOK {
		t.Fatalf("email verify failed: %d %s", verifyRec.Code, verifyRec.Body.String())
	}
	emailAcct, err := store.LookupAccountByIdentity(context.Background(), "email", "newbuyer@gmail.com")
	if err != nil {
		t.Fatal(err)
	}

	// Google sign-in with dotted Gmail (even without action=mint!) links and mints a key.
	ggState, ggCookie := startGoogleOAuthWithQuery(t, h, "")
	ggReq := httptest.NewRequest(http.MethodGet, "/auth/google/callback?code=ok&state="+url.QueryEscape(ggState), nil)
	ggReq.AddCookie(ggCookie)
	ggResp := httptest.NewRecorder()
	h.ServeHTTP(ggResp, ggReq)
	if !strings.HasPrefix(exchangeHandoff(t, h, ggResp), "mp_") {
		t.Fatal("expected google handoff mint after linking")
	}
	ggAcct, err := store.LookupAccountByIdentity(context.Background(), "google", "gg-new")
	if err != nil || ggAcct.AccountID != emailAcct.AccountID {
		t.Fatalf("expected google to link to emailAcct=%s, got %+v err=%v", emailAcct.AccountID, ggAcct, err)
	}
}

func TestEmailAuthVerifyCapCountsFailedProbesAndRejectsPrivateRelay(t *testing.T) {
	mailer := &captureEmailSender{}
	h, _, _, _ := newTestHarnessConfig(t,
		fakeOAuth{},
		enableAppleAndEmailTestAuth,
		WithEmailAuthSender(mailer),
	)

	// Private relay rejected on email/start.
	relayRec := postJSON(h, "/v1/auth/email/start", map[string]any{"email": "hidden@sub.privaterelay.appleid.com"})
	if relayRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for private relay email, got %d %s", relayRec.Code, relayRec.Body.String())
	}

	// Repeated unknown challenge probes hit 429 email_auth_rate_limited.
	hitLimit := false
	for i := 0; i < emailOTPVerifyPerIPPerHr+2; i++ {
		rec := postJSON(h, "/v1/auth/email/verify", map[string]any{
			"challenge_id": "eotp_missing",
			"email":        "probe@example.com",
			"code":         "123456",
		})
		if rec.Code == http.StatusTooManyRequests {
			assertErrorCode(t, rec.Body.String(), "email_auth_rate_limited")
			hitLimit = true
			break
		}
	}
	if !hitLimit {
		t.Fatal("expected email_otp_verify_ip cap to fire on repeated invalid probes")
	}
}

func TestCustomSchemeOAuthRequiresAndEnforcesPKCE(t *testing.T) {
	ggID := auth.OAuthIdentity{ProviderUserID: "gg-pkce", Email: "pkce@gmail.com", Scopes: []string{"openid", "email"}}
	h, _, _, _ := newTestHarnessConfig(t,
		fakeOAuth{},
		enableAppleAndEmailTestAuth,
		WithGoogleOAuthProvider(fakeOAuth{identity: ggID}),
	)

	// Custom scheme without code_challenge is rejected.
	noPKCE := httptest.NewRecorder()
	h.ServeHTTP(noPKCE, httptest.NewRequest(http.MethodGet, "/auth/google/start?return_to="+url.QueryEscape("malibu-signin://auth/callback"), nil))
	if noPKCE.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 oauth_pkce_required, got %d %s", noPKCE.Code, noPKCE.Body.String())
	}
	assertErrorCode(t, noPKCE.Body.String(), "oauth_pkce_required")

	// Custom scheme with action=seller_bind is always rejected even with PKCE.
	verifier := "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFG"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	sellerBind := httptest.NewRecorder()
	h.ServeHTTP(sellerBind, httptest.NewRequest(http.MethodGet, "/auth/google/start?action=seller_bind&return_to="+url.QueryEscape("malibu-signin://auth/callback")+"&code_challenge="+url.QueryEscape(challenge)+"&code_challenge_method=S256", nil))
	if sellerBind.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on custom-scheme seller_bind, got %d %s", sellerBind.Code, sellerBind.Body.String())
	}
	assertErrorCode(t, sellerBind.Body.String(), "oauth_return_to_not_allowed")

	// Start with valid S256 PKCE.
	startURL := "/auth/google/start?return_to=" + url.QueryEscape("malibu-signin://auth/callback") +
		"&code_challenge=" + url.QueryEscape(challenge) + "&code_challenge_method=S256"
	startRec := httptest.NewRecorder()
	h.ServeHTTP(startRec, httptest.NewRequest(http.MethodGet, startURL, nil))
	if startRec.Code != http.StatusFound {
		t.Fatalf("expected 302 start with PKCE, got %d %s", startRec.Code, startRec.Body.String())
	}
	loc, _ := url.Parse(startRec.Header().Get("Location"))
	var cookie *http.Cookie
	for _, c := range startRec.Result().Cookies() {
		if c.Name == "mp_google_oauth_session" {
			cookie = c
		}
	}
	cbReq := httptest.NewRequest(http.MethodGet, "/auth/google/callback?code=ok&state="+url.QueryEscape(loc.Query().Get("state")), nil)
	cbReq.AddCookie(cookie)
	cbResp := httptest.NewRecorder()
	h.ServeHTTP(cbResp, cbReq)
	if cbResp.Code != http.StatusFound {
		t.Fatalf("expected 302 callback, got %d %s", cbResp.Code, cbResp.Body.String())
	}
	retLoc, _ := url.Parse(cbResp.Header().Get("Location"))
	handoff := retLoc.Query().Get("handoff")
	if retLoc.Scheme != "malibu-signin" || handoff == "" || retLoc.Fragment != "" {
		t.Fatalf("unexpected custom-scheme redirect: %s", cbResp.Header().Get("Location"))
	}

	// Wrong verifier fails 400 invalid_handoff and does NOT consume the handoff.
	badEx := postJSON(h, "/auth/handoff/exchange", map[string]any{
		"handoff":       handoff,
		"code_verifier": "zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz",
	})
	if badEx.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on bad verifier, got %d %s", badEx.Code, badEx.Body.String())
	}

	// Correct verifier succeeds 200 and returns the minted key and email.
	goodEx := postJSON(h, "/auth/handoff/exchange", map[string]any{
		"handoff":       handoff,
		"code_verifier": verifier,
	})
	if goodEx.Code != http.StatusOK || !strings.Contains(goodEx.Body.String(), `"mp_`) || !strings.Contains(goodEx.Body.String(), `"email":"pkce@gmail.com"`) {
		t.Fatalf("expected 200 with mp_ key and email, got %d %s", goodEx.Code, goodEx.Body.String())
	}
}

func TestHandoffOmitsNoReplyEmailAndRepeatAppleReturnsStoredEmail(t *testing.T) {
	now := time.Now().UTC()
	ghID := auth.OAuthIdentity{ProviderUserID: "gh-noreply-1", Email: "999+dev@users.noreply.github.com", Scopes: []string{"read:user", "user:email"}}
	apple := &fakeAppleVerifier{identity: auth.AppleIdentity{
		Sub: "apple-repeat", Email: "repeat@example.com", EmailVerified: true, IsPrivateEmail: false, ExpiresAt: now.Add(time.Hour),
		TokenHash: func() []byte { s := sha256.Sum256([]byte("tok-rep-1")); return s[:] }(),
	}}
	h, _, _, _ := newTestHarnessConfig(t, fakeOAuth{identity: ghID}, enableAppleAndEmailTestAuth, WithAppleVerifier(apple))

	// GitHub account with noreply email omits "email" on handoff exchange.
	ghState, ghCookie := startOAuth(t, h, "https://api.malibu.tech/auth/github/callback")
	ghReq := httptest.NewRequest(http.MethodGet, "/auth/github/callback?code=ok&state="+url.QueryEscape(ghState), nil)
	ghReq.AddCookie(ghCookie)
	ghResp := httptest.NewRecorder()
	h.ServeHTTP(ghResp, ghReq)
	loc, _ := url.Parse(ghResp.Header().Get("Location"))
	exRec := postJSON(h, "/auth/handoff/exchange", map[string]any{"handoff": loc.Query().Get("handoff")})
	if exRec.Code != http.StatusOK || strings.Contains(exRec.Body.String(), `"email"`) {
		t.Fatalf("expected noreply GitHub handoff to omit email, got %d %s", exRec.Code, exRec.Body.String())
	}

	// First Apple sign-in stores email and returns it.
	first := postJSON(h, "/v1/auth/apple/exchange", map[string]any{"identity_token": "tok-rep-1", "nonce": "nonce-1"})
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), `"email":"repeat@example.com"`) {
		t.Fatalf("expected first apple exchange to return email, got %d %s", first.Code, first.Body.String())
	}
	// Repeat Apple sign-in omits email claim in JWT; gateway still returns stored email.
	apple.mu.Lock()
	apple.identity.Email = ""
	apple.identity.TokenHash = func() []byte { s := sha256.Sum256([]byte("tok-rep-2")); return s[:] }()
	apple.mu.Unlock()
	second := postJSON(h, "/v1/auth/apple/exchange", map[string]any{"identity_token": "tok-rep-2", "nonce": "nonce-2"})
	if second.Code != http.StatusOK || !strings.Contains(second.Body.String(), `"email":"repeat@example.com"`) {
		t.Fatalf("expected repeat apple exchange to return stored email, got %d %s", second.Code, second.Body.String())
	}
}

func startGoogleOAuthWithQuery(t *testing.T, h http.Handler, extraQuery string) (string, *http.Cookie) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/auth/google/start?return_to="+url.QueryEscape(testReturnTo)+extraQuery, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusFound {
		t.Fatalf("google start status=%d body=%s", rec.Code, rec.Body.String())
	}
	loc, _ := url.Parse(rec.Header().Get("Location"))
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "mp_google_oauth_session" {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("missing mp_google_oauth_session cookie")
	}
	return loc.Query().Get("state"), cookie
}
