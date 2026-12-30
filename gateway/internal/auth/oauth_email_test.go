package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func TestGitHubAuthURLRequestsUserEmailScope(t *testing.T) {
	p := NewGitHubProvider(config.GitHubOAuthConfig{ClientID: "cid", AuthorizeURL: "https://github.com/login/oauth/authorize"}, nil)
	u, err := url.Parse(p.AuthURL("https://api.malibu.tech/auth/github/callback", "state"))
	if err != nil {
		t.Fatal(err)
	}
	if got := u.Query().Get("scope"); got != "read:user user:email" {
		t.Fatalf("scope = %q", got)
	}
	if !ScopesAllowed(splitScopes("read:user,user:email")) {
		t.Fatal("granted scopes rejected")
	}
}

type githubFake struct {
	userEmail     string
	userCreatedAt string
	emailsStatus  int
	emails        any
	emailsCalls   atomic.Int32
	sawBearer     atomic.Bool
}

func (f *githubFake) server(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "gho_test", "scope": "read:user,user:email"})
	})
	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) {
		body := map[string]any{"id": 4242, "email": f.userEmail}
		if f.userCreatedAt != "" {
			body["created_at"] = f.userCreatedAt
		}
		_ = json.NewEncoder(w).Encode(body)
	})
	mux.HandleFunc("/user/emails", func(w http.ResponseWriter, r *http.Request) {
		f.emailsCalls.Add(1)
		f.sawBearer.Store(r.Header.Get("Authorization") == "Bearer gho_test")
		if f.emailsStatus != 0 {
			w.WriteHeader(f.emailsStatus)
			_, _ = w.Write([]byte(`{"message":"nope"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(f.emails)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func exchangeWith(t *testing.T, f *githubFake) OAuthIdentity {
	t.Helper()
	srv := f.server(t)
	p := NewGitHubProvider(config.GitHubOAuthConfig{
		ClientID: "cid", ClientSecret: "secret",
		TokenURL: srv.URL + "/token", UserURL: srv.URL + "/user", EmailsURL: srv.URL + "/user/emails",
	}, srv.Client())
	identity, err := p.Exchange(context.Background(), "code", "https://api.malibu.tech/auth/github/callback")
	if err != nil {
		t.Fatalf("Exchange must not fail: %v", err)
	}
	if identity.ProviderUserID != "4242" {
		t.Fatalf("provider user id = %q", identity.ProviderUserID)
	}
	return identity
}

type ghEmail struct {
	Email    string `json:"email"`
	Primary  bool   `json:"primary"`
	Verified bool   `json:"verified"`
}

func TestGitHubExchangeEmailSelection(t *testing.T) {
	cases := []struct {
		name        string
		fake        *githubFake
		want        string
		wantEmailsQ bool
	}{
		{name: "public profile email confirmed via /user/emails", fake: &githubFake{userEmail: "pub@example.com", emails: []ghEmail{
			{"pub@example.com", true, true},
		}}, want: "pub@example.com", wantEmailsQ: true},
		{name: "unverified public profile email dropped", fake: &githubFake{userEmail: "pub@example.com", emails: []ghEmail{
			{"pub@example.com", true, false},
		}}, want: "", wantEmailsQ: true},
		{name: "primary verified preferred", fake: &githubFake{emails: []ghEmail{
			{"other@example.com", false, true}, {"prim@example.com", true, true},
		}}, want: "prim@example.com", wantEmailsQ: true},
		{name: "noreply public email replaced", fake: &githubFake{userEmail: "1+me@users.noreply.github.com", emails: []ghEmail{
			{"1+me@users.noreply.github.com", true, true}, {"real@example.com", false, true},
		}}, want: "real@example.com", wantEmailsQ: true},
		{name: "unverified primary skipped", fake: &githubFake{emails: []ghEmail{
			{"unverified@example.com", true, false}, {"verified@example.com", false, true},
		}}, want: "verified@example.com", wantEmailsQ: true},
		{name: "only noreply leaves empty", fake: &githubFake{emails: []ghEmail{
			{"1+me@USERS.NOREPLY.GITHUB.COM", true, true},
		}}, want: "", wantEmailsQ: true},
		{name: "403 leaves empty and login succeeds", fake: &githubFake{emailsStatus: http.StatusForbidden}, want: "", wantEmailsQ: true},
		{name: "500 leaves empty and login succeeds", fake: &githubFake{emailsStatus: http.StatusInternalServerError}, want: "", wantEmailsQ: true},
		{name: "malformed body leaves empty", fake: &githubFake{emails: map[string]string{"x": "y"}}, want: "", wantEmailsQ: true},
		{name: "header-injection address rejected", fake: &githubFake{emails: []ghEmail{
			{"a@example.com\r\nBcc: x@example.com", true, true},
		}}, want: "", wantEmailsQ: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.fake
			identity := exchangeWith(t, f)
			if identity.Email != tc.want {
				t.Fatalf("email = %q, want %q", identity.Email, tc.want)
			}
			if called := f.emailsCalls.Load() > 0; called != tc.wantEmailsQ {
				t.Fatalf("emails endpoint called=%v want %v", called, tc.wantEmailsQ)
			}
			if tc.wantEmailsQ && !f.sawBearer.Load() {
				t.Fatal("emails call lacked the bearer token")
			}
		})
	}
}

func TestGitHubExchangeEmailsUnreachable(t *testing.T) {
	f := &githubFake{}
	srv := f.server(t)
	p := NewGitHubProvider(config.GitHubOAuthConfig{
		ClientID: "cid", ClientSecret: "secret",
		TokenURL: srv.URL + "/token", UserURL: srv.URL + "/user", EmailsURL: "http://127.0.0.1:1/user/emails",
	}, srv.Client())
	identity, err := p.Exchange(context.Background(), "code", "cb")
	if err != nil || identity.Email != "" || identity.ProviderUserID != "4242" {
		t.Fatalf("identity=%+v err=%v", identity, err)
	}
}

func TestDeliverableEmail(t *testing.T) {
	for email, want := range map[string]bool{
		"a@example.com":                    true,
		"first.last+tag@sub.example.co.uk": true,
		"":                                 false,
		" a@example.com":                   false,
		"a@example.com\n":                  false,
		"no-at-sign":                       false,
		"a@b@example.com":                  false,
		"Name <a@example.com>":             false,
		"a@":                               false,
		"@example.com":                     false,
		"123+me@users.noreply.github.com":  false,
		"123+me@Users.NoReply.GitHub.com":  false,
		"a,b@example.com":                  false,
	} {
		if got := DeliverableEmail(email); got != want {
			t.Errorf("DeliverableEmail(%q) = %v, want %v", email, got, want)
		}
	}
}

func TestGitHubExchangeCreatedAtBestEffort(t *testing.T) {
	id := exchangeWith(t, &githubFake{userEmail: "ok@example.com", userCreatedAt: "2024-06-01T12:34:56Z", emails: []ghEmail{{"ok@example.com", true, true}}})
	if id.ProviderCreatedAt.IsZero() || id.ProviderCreatedAt.Year() != 2024 {
		t.Fatalf("expected parsed 2024 created_at, got %v", id.ProviderCreatedAt)
	}
	malformed := exchangeWith(t, &githubFake{userEmail: "ok@example.com", userCreatedAt: "not-a-timestamp", emails: []ghEmail{{"ok@example.com", true, true}}})
	if !malformed.ProviderCreatedAt.IsZero() {
		t.Fatalf("expected zero created_at for malformed value, got %v", malformed.ProviderCreatedAt)
	}
	missing := exchangeWith(t, &githubFake{userEmail: "ok@example.com", emails: []ghEmail{{"ok@example.com", true, true}}})
	if !missing.ProviderCreatedAt.IsZero() {
		t.Fatalf("expected zero created_at for missing value, got %v", missing.ProviderCreatedAt)
	}
}

func TestGitHubExchangeWithoutEmailsURLDropsProfileEmail(t *testing.T) {
	srv := (&githubFake{userEmail: "unverified@example.com"}).server(t)
	p := NewGitHubProvider(config.GitHubOAuthConfig{
		ClientID: "cid", ClientSecret: "secret",
		TokenURL: srv.URL + "/token", UserURL: srv.URL + "/user",
		EmailsURL: "",
	}, srv.Client())
	id, err := p.Exchange(context.Background(), "code", "https://api.malibu.tech/auth/github/callback")
	if err != nil {
		t.Fatalf("Exchange must not fail: %v", err)
	}
	if id.Email != "" {
		t.Fatalf("unverified profile email must be dropped when EmailsURL is empty, got %q", id.Email)
	}
}

func TestGitHubExchangeListsOnlyVerifiedDeliverableEmails(t *testing.T) {
	identity := exchangeWith(t, &githubFake{emails: []ghEmail{
		{"second@example.com", false, true},
		{"unverified@example.com", false, false},
		{"1+me@users.noreply.github.com", false, true},
		{"prim@example.com", true, true},
	}})
	want := []string{"second@example.com", "prim@example.com"}
	if identity.Email != "prim@example.com" || !slices.Equal(identity.VerifiedEmails, want) {
		t.Fatalf("email=%q verified=%q, want prim@example.com and %q", identity.Email, identity.VerifiedEmails, want)
	}
}
