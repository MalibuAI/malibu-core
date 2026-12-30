package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/augstar/macprovider-gateway/internal/config"
)

var ErrForbiddenScope = errors.New("oauth scope forbidden")

type OAuthIdentity struct {
	ProviderUserID string
	Email          string
	// VerifiedEmails lists every deliverable address the provider reports as
	// verified for this user. Only GitHub fills it; Email is one of them.
	VerifiedEmails    []string
	Scopes            []string
	ProviderCreatedAt time.Time
}

type OAuthProvider interface {
	Exchange(ctx context.Context, code, redirectURI string) (OAuthIdentity, error)
}

type GitHubProvider struct {
	cfg    config.GitHubOAuthConfig
	client *http.Client
}

func NewGitHubProvider(cfg config.GitHubOAuthConfig, client *http.Client) GitHubProvider {
	if client == nil {
		client = http.DefaultClient
	}
	return GitHubProvider{cfg: cfg, client: client}
}

func (p GitHubProvider) AuthURL(redirectURI, state string) string {
	values := url.Values{}
	values.Set("client_id", p.cfg.ClientID)
	values.Set("redirect_uri", redirectURI)
	values.Set("state", state)
	values.Set("scope", "read:user user:email")
	return p.cfg.AuthorizeURL + "?" + values.Encode()
}

func (p GitHubProvider) Exchange(ctx context.Context, code, redirectURI string) (OAuthIdentity, error) {
	form := url.Values{}
	form.Set("client_id", p.cfg.ClientID)
	form.Set("client_secret", p.cfg.ClientSecret)
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.cfg.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return OAuthIdentity{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := p.client.Do(req)
	if err != nil {
		return OAuthIdentity{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return OAuthIdentity{}, fmt.Errorf("github token exchange status %d", resp.StatusCode)
	}
	var tokenResp struct {
		AccessToken string `json:"access_token"`
		Scope       string `json:"scope"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tokenResp); err != nil {
		return OAuthIdentity{}, err
	}
	scopes := splitScopes(tokenResp.Scope)
	if !ScopesAllowed(scopes) {
		return OAuthIdentity{}, ErrForbiddenScope
	}
	userReq, err := http.NewRequestWithContext(ctx, http.MethodGet, p.cfg.UserURL, nil)
	if err != nil {
		return OAuthIdentity{}, err
	}
	userReq.Header.Set("Accept", "application/json")
	userReq.Header.Set("Authorization", "Bearer "+tokenResp.AccessToken)
	userResp, err := p.client.Do(userReq)
	if err != nil {
		return OAuthIdentity{}, err
	}
	defer userResp.Body.Close()
	if userResp.StatusCode < 200 || userResp.StatusCode > 299 {
		return OAuthIdentity{}, fmt.Errorf("github user status %d", userResp.StatusCode)
	}
	var user struct {
		ID        int64  `json:"id"`
		Email     string `json:"email"`
		CreatedAt string `json:"created_at"`
	}
	if err := json.NewDecoder(userResp.Body).Decode(&user); err != nil {
		return OAuthIdentity{}, err
	}
	if user.ID == 0 {
		return OAuthIdentity{}, errors.New("github user id missing")
	}
	// Parse created_at best-effort so an unexpected timestamp format from
	// GitHub never breaks OAuth sign-in.
	var providerCreatedAt time.Time
	if raw := strings.TrimSpace(user.CreatedAt); raw != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			providerCreatedAt = parsed.UTC()
		}
	}
	email := ""
	var verifiedEmails []string
	if strings.TrimSpace(p.cfg.EmailsURL) != "" {
		// Always confirm email ownership via /user/emails (verified: true)
		// before using it for cross-provider linking or reputation gating.
		email, verifiedEmails = p.verifiedEmails(ctx, tokenResp.AccessToken)
	}
	return OAuthIdentity{
		ProviderUserID:    fmt.Sprintf("%d", user.ID),
		Email:             email,
		VerifiedEmails:    verifiedEmails,
		Scopes:            scopes,
		ProviderCreatedAt: providerCreatedAt,
	}, nil
}

// githubNoreplySuffix ends GitHub's private commit-email aliases, which never
// reach a person.
const githubNoreplySuffix = "@users.noreply.github.com"

// maxEmailLength bounds a stored address (RFC 5321 path limit).
const maxEmailLength = 254

// DeliverableEmail reports an address worth storing for mail: non-empty,
// one plain addr-spec without spaces or control characters, within the RFC
// 5321 length, and not a GitHub noreply alias.
func DeliverableEmail(email string) bool {
	if email == "" || len(email) > maxEmailLength || email != strings.TrimSpace(email) {
		return false
	}
	if strings.HasSuffix(strings.ToLower(email), githubNoreplySuffix) {
		return false
	}
	for _, r := range email {
		if r <= ' ' || r == 0x7f || r == '<' || r == '>' || r == ',' || r == '"' {
			return false
		}
	}
	at := strings.LastIndexByte(email, '@')
	if at <= 0 || at == len(email)-1 || strings.Count(email, "@") != 1 {
		return false
	}
	addr, err := mail.ParseAddress(email)
	return err == nil && addr.Address == email
}

// verifiedEmails reads GitHub's /user/emails and returns the preferred address
// (the primary verified deliverable one, else the first verified deliverable
// one, else "") and all verified deliverable addresses. It never returns an
// error: email capture must not fail a sign-in.
func (p GitHubProvider) verifiedEmails(ctx context.Context, accessToken string) (string, []string) {
	if strings.TrimSpace(p.cfg.EmailsURL) == "" || accessToken == "" {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(ctx, githubEmailsTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.cfg.EmailsURL, nil)
	if err != nil {
		return "", nil
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := p.client.Do(req)
	if err != nil {
		return "", nil
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return "", nil
	}
	var emails []struct {
		Email    string `json:"email"`
		Primary  bool   `json:"primary"`
		Verified bool   `json:"verified"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, githubEmailsBodyLimit)).Decode(&emails); err != nil {
		return "", nil
	}
	preferred := ""
	var all []string
	for _, e := range emails {
		if !e.Verified || !DeliverableEmail(e.Email) {
			continue
		}
		if preferred == "" || e.Primary {
			preferred = e.Email
		}
		all = append(all, e.Email)
	}
	return preferred, all
}

// githubEmailsBodyLimit bounds the /user/emails response read.
const githubEmailsBodyLimit = 64 << 10

// githubEmailsTimeout bounds the /user/emails call so a slow answer only
// delays a sign-in briefly; on timeout the email is left empty.
const githubEmailsTimeout = 5 * time.Second

func ScopesAllowed(scopes []string) bool {
	if len(scopes) == 0 {
		return false
	}
	allowed := map[string]bool{"read:user": true, "user:email": true}
	for _, scope := range scopes {
		if !allowed[scope] {
			return false
		}
	}
	return true
}

func splitScopes(raw string) []string {
	fields := strings.FieldsFunc(raw, func(r rune) bool { return r == ' ' || r == ',' })
	out := make([]string, 0, len(fields))
	for _, field := range fields {
		field = strings.TrimSpace(field)
		if field != "" {
			out = append(out, field)
		}
	}
	sort.Strings(out)
	return out
}

func OAuthStateExpiry(now time.Time) time.Time {
	return now.UTC().Add(10 * time.Minute)
}
