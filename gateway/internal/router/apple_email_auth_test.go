package router

import (
	"bytes"
	"context"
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
	}
	if err := json.Unmarshal(handoffRec.Body.Bytes(), &handoffBody); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(handoffBody.APIKey, "mp_") || handoffBody.KeyID == "" || handoffBody.KeyPrefix == "" {
		t.Fatalf("unexpected handoff body: %+v", handoffBody)
	}
	ggAcct, err := store.LookupAccountByIdentity(context.Background(), "google", "gg-alice")
	if err != nil {
		t.Fatal(err)
	}

	// 2. GitHub with same email stays strictly isolated.
	ghState, ghCookie := startOAuth(t, h, "https://api.malibu.tech/auth/github/callback")
	ghReq := httptest.NewRequest(http.MethodGet, "/auth/github/callback?code=ok&state="+url.QueryEscape(ghState), nil)
	ghReq.AddCookie(ghCookie)
	ghResp := httptest.NewRecorder()
	h.ServeHTTP(ghResp, ghReq)
	ghAcct, err := store.LookupAccountByIdentity(context.Background(), "github", "gh-alice")
	if err != nil || ghAcct.AccountID == ggAcct.AccountID {
		t.Fatalf("github must remain isolated: gh=%+v gg=%+v err=%v", ghAcct, ggAcct, err)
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
		IsNew          bool   `json:"is_new_account"`
		LinkedExisting bool   `json:"linked_existing_account"`
	}
	if err := json.Unmarshal(appleRec.Body.Bytes(), &appleBody); err != nil {
		t.Fatal(err)
	}
	if appleBody.IsNew || !appleBody.LinkedExisting || !strings.HasPrefix(appleBody.APIKey, "mp_") {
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
		IsNew          bool   `json:"is_new_account"`
		LinkedExisting bool   `json:"linked_existing_account"`
	}
	if err := json.Unmarshal(verifyRec.Body.Bytes(), &verifyBody); err != nil {
		t.Fatal(err)
	}
	if verifyBody.IsNew || !verifyBody.LinkedExisting || !strings.HasPrefix(verifyBody.APIKey, "mp_") {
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

	// Google sign-in with dotted Gmail + action=mint links to the same account!
	ggState, ggCookie := startGoogleOAuthWithQuery(t, h, "&action=mint")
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
