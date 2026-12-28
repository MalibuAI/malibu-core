package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/augstar/macprovider-gateway/internal/auth"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

type identitySyncRecorder struct {
	mu     sync.Mutex
	calls  []map[string]string
	status int
}

func (rec *identitySyncRecorder) client() *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == affiliateUpstreamPrefix+identitySyncRoute {
			rec.mu.Lock()
			rec.calls = append(rec.calls, map[string]string{
				"method":  r.Method,
				"account": r.Header.Get(affiliateAccountHeader),
				"github":  r.Header.Get(affiliateGitHubHeader),
				"google":  r.Header.Get(affiliateGoogleHeader),
				"auth":    r.Header.Get("Authorization"),
			})
			status := rec.status
			rec.mu.Unlock()
			if status == 0 {
				status = http.StatusOK
			}
			return responseWithBody(status, http.Header{"Content-Type": []string{"application/json"}}, `{"synced":true}`), nil
		}
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"ok":true}`), nil
	})}
}

func (rec *identitySyncRecorder) count() int {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return len(rec.calls)
}

// waitCount waits for the background sync to reach want calls, then checks it
// stays there briefly so an extra unexpected call is caught too.
func (rec *identitySyncRecorder) waitCount(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for rec.count() < want && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	if got := rec.count(); got != want {
		t.Fatalf("identity sync calls = %d, want %d", got, want)
	}
}

func (rec *identitySyncRecorder) last() map[string]string {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return rec.calls[len(rec.calls)-1]
}

// A brand-new Google/GitHub signup is synced to the coordinator as soon as
// the console exchanges the OAuth handoff, without visiting Billing (#658).
func TestHandoffExchangeSyncsOAuthIdentity(t *testing.T) {
	rec := &identitySyncRecorder{}
	h, store, _, cfg := newRetryHarness(t, rec.client(), nil)
	createAccountAndKey(t, store, cfg, "acct_new_google")
	if err := store.AddAccountIdentity(context.Background(), storage.AccountIdentity{
		AccountID: "acct_new_google", Provider: "google", ProviderUserID: "google-sub-658", CreatedAt: fixedNow(),
	}); err != nil {
		t.Fatal(err)
	}
	handoffRaw := "handoff-identity-sync"
	if err := store.StoreOAuthHandoff(context.Background(), storage.OAuthHandoff{
		TokenHash: auth.StateHash(handoffRaw), AccountID: "acct_new_google", Action: "mint", IsNewAccount: true,
		ExpiresAt: fixedNow().Add(5 * time.Minute), CreatedAt: fixedNow(),
	}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/auth/handoff/exchange", strings.NewReader(`{"handoff":"`+handoffRaw+`"}`))
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("handoff exchange = %d %s", resp.Code, resp.Body.String())
	}
	rec.waitCount(t, 1)
	got := rec.last()
	if got["method"] != http.MethodPost || got["account"] != "acct_new_google" || got["google"] != "google-sub-658" || got["github"] != "" {
		t.Fatalf("identity sync call = %+v", got)
	}
	if got["auth"] != "Bearer "+cfg.Coordinator.UpstreamCoordinatorBearer() {
		t.Fatalf("identity sync used the wrong coordinator bearer")
	}
}

// Accounts that signed up before this fix are covered by the Console's
// /v1/plans/me and /v1/balance reads, deduped per account.
func TestPlansMeAndBalanceSyncOAuthIdentityOnce(t *testing.T) {
	rec := &identitySyncRecorder{}
	h, store, _, cfg := newRetryHarness(t, rec.client(), nil)
	key := createAccountAndKey(t, store, cfg, "acct_old_github")
	if err := store.AddAccountIdentity(context.Background(), storage.AccountIdentity{
		AccountID: "acct_old_github", Provider: "github", ProviderUserID: "424242", CreatedAt: fixedNow(),
	}); err != nil {
		t.Fatal(err)
	}
	get := func(path string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+key)
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, req)
		if resp.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, resp.Code, resp.Body.String())
		}
	}
	get("/v1/plans/me")
	rec.waitCount(t, 1)
	if got := rec.last(); got["account"] != "acct_old_github" || got["github"] != "424242" {
		t.Fatalf("identity sync call = %+v", got)
	}
	get("/v1/plans/me")
	get("/v1/balance")
	rec.waitCount(t, 1)
}

// An account with no GitHub or Google sign-in makes no coordinator call, and
// a refused sync is retried on the next read instead of waiting out the window.
func TestIdentitySyncSkipsAndRetries(t *testing.T) {
	rec := &identitySyncRecorder{status: http.StatusServiceUnavailable}
	h, store, _, cfg := newRetryHarness(t, rec.client(), nil)
	plainKey := createAccountAndKey(t, store, cfg, "acct_plain_key")
	ghKey := createAccountAndKey(t, store, cfg, "acct_retry_gh")
	if err := store.AddAccountIdentity(context.Background(), storage.AccountIdentity{
		AccountID: "acct_retry_gh", Provider: "github", ProviderUserID: "777", CreatedAt: fixedNow(),
	}); err != nil {
		t.Fatal(err)
	}
	get := func(key string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v1/balance", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		h.ServeHTTP(httptest.NewRecorder(), req)
	}
	get(plainKey)
	rec.waitCount(t, 0)
	get(ghKey)
	rec.waitCount(t, 1)
	rec.mu.Lock()
	rec.status = http.StatusOK
	rec.mu.Unlock()
	get(ghKey)
	rec.waitCount(t, 2)
	get(ghKey)
	rec.waitCount(t, 2)
}
