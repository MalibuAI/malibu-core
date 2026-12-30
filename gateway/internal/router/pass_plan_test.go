package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestPassPerReplicaRPMLimit(t *testing.T) {
	if got := passPerReplicaRPMLimit(30, 1); got != 30 {
		t.Fatalf("1 replica got %d want 30", got)
	}
	if got := passPerReplicaRPMLimit(30, 0); got != 30 {
		t.Fatalf("0 replica got %d want 30", got)
	}
	if got := passPerReplicaRPMLimit(30, 3); got != 10 {
		t.Fatalf("3 replicas got %d want 10", got)
	}
	if got := passPerReplicaRPMLimit(60, 4); got != 15 {
		t.Fatalf("4 replicas got %d want 15", got)
	}
	if got := passPerReplicaRPMLimit(2, 10); got != 1 {
		t.Fatalf("floor got %d want 1", got)
	}
	if got := passPerReplicaRPMLimit(0, 3); got != 0 {
		t.Fatalf("disabled got %d want 0", got)
	}
}

func TestPassGitHubExchangeDecodesCreatedAt(t *testing.T) {
	wantCreated := time.Date(2020, 5, 10, 12, 30, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "tok", "scope": "read:user user:email"})
		case "/user":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": 12345, "email": "dev@example.com", "created_at": wantCreated.Format(time.RFC3339)})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p := auth.NewGitHubProvider(config.GitHubOAuthConfig{
		ClientID:     "cid",
		ClientSecret: "csec",
		TokenURL:     srv.URL + "/token",
		UserURL:      srv.URL + "/user",
	}, srv.Client())
	id, err := p.Exchange(context.Background(), "code", "https://api.malibu.tech/cb")
	if err != nil {
		t.Fatalf("Exchange failed: %v", err)
	}
	if !id.ProviderCreatedAt.Equal(wantCreated) {
		t.Fatalf("ProviderCreatedAt = %v, want %v", id.ProviderCreatedAt, wantCreated)
	}
}

type fakePassIdentityStore struct {
	Store
	identities map[string]storage.AccountIdentity
}

func (f fakePassIdentityStore) LookupAccountIdentityByProvider(_ context.Context, _, provider string) (storage.AccountIdentity, error) {
	id, ok := f.identities[provider]
	if !ok {
		return storage.AccountIdentity{}, storage.ErrNotFound
	}
	return id, nil
}

func TestPassReputationGatePaths(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	oldGH := now.Add(-200 * 24 * time.Hour)
	newGH := now.Add(-30 * 24 * time.Hour)

	var rep passReputationResponse
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(rep)
	}))
	defer coord.Close()

	makeServer := func(ids map[string]storage.AccountIdentity) *Server {
		cfg := config.Default()
		cfg.Coordinator.BuyerURL = coord.URL
		cfg.Coordinator.ServiceToken = "tok"
		return &Server{
			cfg:    cfg,
			client: coord.Client(),
			store:  fakePassIdentityStore{identities: ids},
			now:    func() time.Time { return now },
		}
	}

	cases := []struct {
		name   string
		ids    map[string]storage.AccountIdentity
		rep    passReputationResponse
		body   string
		expect bool
	}{
		{
			name:   "old github with verified email allowed",
			ids:    map[string]storage.AccountIdentity{"github": {Provider: "github", Email: "dev@example.com", ProviderCreatedAt: &oldGH, ProviderEmailVerified: true}},
			rep:    passReputationResponse{MinGitHubAgeDays: 180, MinSettledPAYGCredits: 5_000_000, MinAccountAgeDays: 14},
			body:   `{"tier":"pass"}`,
			expect: true,
		},
		{
			name:   "old github with unverified email rejected",
			ids:    map[string]storage.AccountIdentity{"github": {Provider: "github", Email: "dev@example.com", ProviderCreatedAt: &oldGH, ProviderEmailVerified: false}},
			rep:    passReputationResponse{MinGitHubAgeDays: 180, MinSettledPAYGCredits: 5_000_000, MinAccountAgeDays: 14},
			body:   `{"tier":"pass"}`,
			expect: false,
		},
		{
			name:   "old github with empty email rejected",
			ids:    map[string]storage.AccountIdentity{"github": {Provider: "github", Email: "", ProviderCreatedAt: &oldGH}},
			rep:    passReputationResponse{MinGitHubAgeDays: 180, MinSettledPAYGCredits: 5_000_000, MinAccountAgeDays: 14},
			body:   `{"tier":"pass"}`,
			expect: false,
		},
		{
			name:   "young github rejected",
			ids:    map[string]storage.AccountIdentity{"github": {Provider: "github", Email: "dev@example.com", ProviderCreatedAt: &newGH}},
			rep:    passReputationResponse{MinGitHubAgeDays: 180, MinSettledPAYGCredits: 5_000_000, MinAccountAgeDays: 14},
			body:   `{"tier":"pass"}`,
			expect: false,
		},
		{
			name:   "anonymous keyless rejected",
			ids:    map[string]storage.AccountIdentity{},
			rep:    passReputationResponse{MinGitHubAgeDays: 180, MinSettledPAYGCredits: 5_000_000, MinAccountAgeDays: 14},
			body:   `{"tier":"pass"}`,
			expect: false,
		},
		{
			name:   "wallet only rejected without spend",
			ids:    map[string]storage.AccountIdentity{"evm": {Provider: "evm", ProviderUserID: "0xabc"}},
			rep:    passReputationResponse{MinGitHubAgeDays: 180, MinSettledPAYGCredits: 5_000_000, MinAccountAgeDays: 14},
			body:   `{"tier":"pass"}`,
			expect: false,
		},
		{
			name:   "email otp only rejected without spend",
			ids:    map[string]storage.AccountIdentity{"email": {Provider: "email", Email: "user@example.com"}},
			rep:    passReputationResponse{MinGitHubAgeDays: 180, MinSettledPAYGCredits: 5_000_000, MinAccountAgeDays: 14},
			body:   `{"tier":"pass"}`,
			expect: false,
		},
		{
			name:   "existing account with $5 settled PAYG and 14d age allowed",
			ids:    map[string]storage.AccountIdentity{"email": {Provider: "email", Email: "user@example.com"}},
			rep:    passReputationResponse{MinGitHubAgeDays: 180, MinSettledPAYGCredits: 5_000_000, MinAccountAgeDays: 14, SettledPAYGCredits: 5_000_000, FirstActivityMs: now.Add(-15 * 24 * time.Hour).UnixMilli()},
			body:   `{"tier":"pass"}`,
			expect: true,
		},
		{
			name:   "valid invite code allowed",
			ids:    map[string]storage.AccountIdentity{},
			rep:    passReputationResponse{MinGitHubAgeDays: 180, MinSettledPAYGCredits: 5_000_000, MinAccountAgeDays: 14, InviteCodesEnabled: true, InviteValid: true},
			body:   `{"tier":"pass","invite_code":"ONE-TIME"}`,
			expect: true,
		},
		{
			name:   "zero min github age days fails closed",
			ids:    map[string]storage.AccountIdentity{"github": {Provider: "github", Email: "dev@example.com", ProviderCreatedAt: &oldGH, ProviderEmailVerified: true}},
			rep:    passReputationResponse{MinGitHubAgeDays: 0, MinSettledPAYGCredits: 5_000_000, MinAccountAgeDays: 14},
			body:   `{"tier":"pass"}`,
			expect: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rep = tc.rep
			s := makeServer(tc.ids)
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/v1/plans/pass/checkout", nil)
			got := s.passReputationGate(context.Background(), rec, req, "acct_1", []byte(tc.body))
			if got != tc.expect {
				t.Fatalf("got %v want %v (code=%d body=%s)", got, tc.expect, rec.Code, rec.Body.String())
			}
			if !tc.expect && rec.Code != http.StatusForbidden {
				t.Fatalf("expected 403, got %d", rec.Code)
			}
		})
	}
}

func TestPassFetchReputationSendsInviteInHeader(t *testing.T) {
	var gotHeader, gotQuery string
	coord := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("X-Malibu-Invite-Code")
		gotQuery = r.URL.RawQuery
		_ = json.NewEncoder(w).Encode(passReputationResponse{InviteCodesEnabled: true, InviteValid: true})
	}))
	defer coord.Close()
	cfg := config.Default()
	cfg.Coordinator.BuyerURL = coord.URL
	cfg.Coordinator.ServiceToken = "tok"
	s := &Server{
		cfg:    cfg,
		client: coord.Client(),
		now:    func() time.Time { return time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC) },
	}
	if rep, ok := s.fetchPassReputation(context.Background(), "acct_1", "req_1", "SECRET-INV"); !ok || !rep.InviteValid {
		t.Fatalf("fetch failed: ok=%v rep=%+v", ok, rep)
	}
	if gotHeader != "SECRET-INV" || gotQuery != "" {
		t.Fatalf("invite code must be in header only: header=%q query=%q", gotHeader, gotQuery)
	}
}
