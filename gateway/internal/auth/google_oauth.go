package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

const (
	googleOAuthBodyLimit  = 64 << 10
	googleDefaultTimeout  = 30 * time.Second
	googleMaxSubjectBytes = 255
)

// GoogleProvider implements OAuth 2.0 + OIDC userinfo sign-in for Google accounts.
type GoogleProvider struct {
	cfg    config.GoogleOAuthConfig
	client *http.Client
}

// NewGoogleProvider constructs a GoogleProvider bound to cfg and client.
func NewGoogleProvider(cfg config.GoogleOAuthConfig, client *http.Client) GoogleProvider {
	if client == nil {
		client = &http.Client{Timeout: googleDefaultTimeout}
	}
	return GoogleProvider{cfg: cfg, client: client}
}

// AuthURL builds the Google OAuth authorization redirect URL for redirectURI and state.
func (p GoogleProvider) AuthURL(redirectURI, state string) string {
	values := url.Values{}
	values.Set("client_id", p.cfg.ClientID)
	values.Set("redirect_uri", redirectURI)
	values.Set("response_type", "code")
	values.Set("state", state)
	values.Set("scope", "openid email profile")
	values.Set("access_type", "online")
	values.Set("prompt", "select_account")
	return p.cfg.AuthorizeURL + "?" + values.Encode()
}

// Exchange swaps the authorization code at Google's token endpoint and fetches the
// user's OIDC subject and verified deliverable email (if verified).
func (p GoogleProvider) Exchange(ctx context.Context, code, redirectURI string) (OAuthIdentity, error) {
	form := url.Values{}
	form.Set("client_id", p.cfg.ClientID)
	form.Set("client_secret", p.cfg.ClientSecret)
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	form.Set("grant_type", "authorization_code")

	client := p.client
	if client == nil {
		client = &http.Client{Timeout: googleDefaultTimeout}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.cfg.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return OAuthIdentity{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := client.Do(req)
	if err != nil {
		return OAuthIdentity{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return OAuthIdentity{}, fmt.Errorf("google token exchange status %d", resp.StatusCode)
	}

	var tokenResp struct {
		AccessToken string `json:"access_token"`
		Scope       string `json:"scope"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, googleOAuthBodyLimit)).Decode(&tokenResp); err != nil {
		return OAuthIdentity{}, err
	}
	accessToken := strings.TrimSpace(tokenResp.AccessToken)
	if accessToken == "" {
		return OAuthIdentity{}, errors.New("google access_token missing")
	}
	scopes := splitScopes(tokenResp.Scope)
	if !GoogleScopesAllowed(scopes) {
		return OAuthIdentity{}, ErrForbiddenScope
	}

	userReq, err := http.NewRequestWithContext(ctx, http.MethodGet, p.cfg.UserInfoURL, nil)
	if err != nil {
		return OAuthIdentity{}, err
	}
	userReq.Header.Set("Accept", "application/json")
	userReq.Header.Set("Authorization", "Bearer "+accessToken)

	userResp, err := client.Do(userReq)
	if err != nil {
		return OAuthIdentity{}, err
	}
	defer userResp.Body.Close()
	if userResp.StatusCode < 200 || userResp.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, io.LimitReader(userResp.Body, 4<<10))
		return OAuthIdentity{}, fmt.Errorf("google userinfo status %d", userResp.StatusCode)
	}

	var user struct {
		Sub           string `json:"sub"`
		Email         string `json:"email"`
		EmailVerified bool   `json:"email_verified"`
	}
	if err := json.NewDecoder(io.LimitReader(userResp.Body, googleOAuthBodyLimit)).Decode(&user); err != nil {
		return OAuthIdentity{}, err
	}
	sub := strings.TrimSpace(user.Sub)
	if sub == "" || len(sub) > googleMaxSubjectBytes {
		return OAuthIdentity{}, errors.New("google user sub missing or invalid")
	}
	email := ""
	trimmedEmail := strings.TrimSpace(user.Email)
	if user.EmailVerified && DeliverableEmail(trimmedEmail) {
		email = trimmedEmail
	}
	return OAuthIdentity{
		ProviderUserID: sub,
		Email:          email,
		Scopes:         scopes,
	}, nil
}

var allowedGoogleScopes = map[string]bool{
	"openid":  true,
	"email":   true,
	"profile": true,
	"https://www.googleapis.com/auth/userinfo.email":   true,
	"https://www.googleapis.com/auth/userinfo.profile": true,
}

// GoogleScopesAllowed validates that granted Google OAuth scopes contain only
// identity scopes (openid/email/profile) and no broader API grants.
func GoogleScopesAllowed(scopes []string) bool {
	if len(scopes) == 0 {
		return false
	}
	for _, scope := range scopes {
		if !allowedGoogleScopes[scope] {
			return false
		}
	}
	return true
}
