package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

func TestGoogleAuthURLParameters(t *testing.T) {
	p := NewGoogleProvider(config.GoogleOAuthConfig{
		ClientID:     "google-client-id",
		AuthorizeURL: "https://accounts.google.com/o/oauth2/v2/auth",
	}, nil)
	raw := p.AuthURL("https://api.malibu.tech/auth/google/callback", "state-123")
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	q := u.Query()
	for k, want := range map[string]string{
		"client_id":     "google-client-id",
		"redirect_uri":  "https://api.malibu.tech/auth/google/callback",
		"response_type": "code",
		"state":         "state-123",
		"scope":         "openid email profile",
		"access_type":   "online",
		"prompt":        "select_account",
	} {
		if got := q.Get(k); got != want {
			t.Fatalf("%s = %q, want %q", k, got, want)
		}
	}
}

func TestGoogleScopesAllowed(t *testing.T) {
	if !GoogleScopesAllowed([]string{"openid", "email", "profile"}) {
		t.Fatal("expected minimal OIDC scopes to be allowed")
	}
	if !GoogleScopesAllowed([]string{
		"openid",
		"https://www.googleapis.com/auth/userinfo.email",
		"https://www.googleapis.com/auth/userinfo.profile",
	}) {
		t.Fatal("expected Google userinfo alias scopes to be allowed")
	}
	if GoogleScopesAllowed(nil) {
		t.Fatal("empty scopes must be rejected")
	}
	if GoogleScopesAllowed([]string{"openid", "https://www.googleapis.com/auth/drive.readonly"}) {
		t.Fatal("broader Drive scope must be rejected")
	}
}

func TestGoogleExchangeVariants(t *testing.T) {
	type setup struct {
		tokenStatus int
		tokenBody   any
		userStatus  int
		userBody    any
	}
	cases := []struct {
		name      string
		setup     setup
		wantSub   string
		wantEmail string
		wantErr   error
		wantAny   bool
	}{
		{
			name: "verified_email",
			setup: setup{
				tokenStatus: http.StatusOK,
				tokenBody:   map[string]any{"access_token": "tok_123", "scope": "openid email profile"},
				userStatus:  http.StatusOK,
				userBody:    map[string]any{"sub": "110248495921238986420", "email": " Alice@Example.com ", "email_verified": true},
			},
			wantSub:   "110248495921238986420",
			wantEmail: "Alice@Example.com",
		},
		{
			name: "unverified_email_dropped",
			setup: setup{
				tokenStatus: http.StatusOK,
				tokenBody:   map[string]any{"access_token": "tok_123", "scope": "openid https://www.googleapis.com/auth/userinfo.email"},
				userStatus:  http.StatusOK,
				userBody:    map[string]any{"sub": "sub-2", "email": "alice@example.com", "email_verified": false},
			},
			wantSub:   "sub-2",
			wantEmail: "",
		},
		{
			name: "nondeliverable_email_dropped",
			setup: setup{
				tokenStatus: http.StatusOK,
				tokenBody:   map[string]any{"access_token": "tok_123", "scope": "openid email"},
				userStatus:  http.StatusOK,
				userBody:    map[string]any{"sub": "sub-3", "email": "invalid", "email_verified": true},
			},
			wantSub:   "sub-3",
			wantEmail: "",
		},
		{
			name: "forbidden_scope_skips_userinfo",
			setup: setup{
				tokenStatus: http.StatusOK,
				tokenBody:   map[string]any{"access_token": "tok_123", "scope": "openid https://www.googleapis.com/auth/gmail.readonly"},
			},
			wantErr: ErrForbiddenScope,
			wantAny: true,
		},
		{
			name: "empty_scope_rejected",
			setup: setup{
				tokenStatus: http.StatusOK,
				tokenBody:   map[string]any{"access_token": "tok_123", "scope": ""},
			},
			wantErr: ErrForbiddenScope,
			wantAny: true,
		},
		{
			name: "missing_access_token",
			setup: setup{
				tokenStatus: http.StatusOK,
				tokenBody:   map[string]any{"scope": "openid email"},
			},
			wantAny: true,
		},
		{
			name: "missing_sub",
			setup: setup{
				tokenStatus: http.StatusOK,
				tokenBody:   map[string]any{"access_token": "tok_123", "scope": "openid email"},
				userStatus:  http.StatusOK,
				userBody:    map[string]any{"sub": "   ", "email": "a@example.com", "email_verified": true},
			},
			wantAny: true,
		},
		{
			name: "oversize_sub",
			setup: setup{
				tokenStatus: http.StatusOK,
				tokenBody:   map[string]any{"access_token": "tok_123", "scope": "openid email"},
				userStatus:  http.StatusOK,
				userBody:    map[string]any{"sub": strings.Repeat("a", 256), "email": "a@example.com", "email_verified": true},
			},
			wantAny: true,
		},
		{
			name: "token_http_error",
			setup: setup{
				tokenStatus: http.StatusBadGateway,
				tokenBody:   map[string]any{"error": "bad_gateway"},
			},
			wantAny: true,
		},
		{
			name: "userinfo_http_error",
			setup: setup{
				tokenStatus: http.StatusOK,
				tokenBody:   map[string]any{"access_token": "tok_123", "scope": "openid email"},
				userStatus:  http.StatusUnauthorized,
				userBody:    map[string]any{"error": "invalid_token"},
			},
			wantAny: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var userinfoCalls atomic.Int32
			mux := http.NewServeMux()
			mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					t.Fatalf("token method = %s", r.Method)
				}
				if err := r.ParseForm(); err != nil {
					t.Fatalf("ParseForm: %v", err)
				}
				if r.Form.Get("code") != "code-1" || r.Form.Get("client_id") != "gid" || r.Form.Get("client_secret") != "gsec" {
					t.Fatalf("unexpected token form: %v", r.Form)
				}
				w.WriteHeader(tc.setup.tokenStatus)
				_ = json.NewEncoder(w).Encode(tc.setup.tokenBody)
			})
			mux.HandleFunc("/userinfo", func(w http.ResponseWriter, r *http.Request) {
				userinfoCalls.Add(1)
				if r.Header.Get("Authorization") != "Bearer tok_123" {
					t.Fatalf("unexpected Authorization header: %q", r.Header.Get("Authorization"))
				}
				w.WriteHeader(tc.setup.userStatus)
				_ = json.NewEncoder(w).Encode(tc.setup.userBody)
			})
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)

			p := NewGoogleProvider(config.GoogleOAuthConfig{
				ClientID:     "gid",
				ClientSecret: "gsec",
				TokenURL:     srv.URL + "/token",
				UserInfoURL:  srv.URL + "/userinfo",
			}, srv.Client())

			id, err := p.Exchange(context.Background(), "code-1", "https://api.malibu.tech/auth/google/callback")
			if tc.wantAny {
				if err == nil {
					t.Fatalf("expected error, got nil (id=%+v)", id)
				}
				if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				if errors.Is(tc.wantErr, ErrForbiddenScope) && userinfoCalls.Load() != 0 {
					t.Fatalf("userinfo must not be called after scope rejection")
				}
				return
			}
			if err != nil {
				t.Fatalf("Exchange unexpected error: %v", err)
			}
			if id.ProviderUserID != tc.wantSub || id.Email != tc.wantEmail {
				t.Fatalf("got (%q, %q), want (%q, %q)", id.ProviderUserID, id.Email, tc.wantSub, tc.wantEmail)
			}
		})
	}
}
