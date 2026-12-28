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
	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
	"github.com/augstar/macprovider-gateway/internal/storage/sqlite"
)

type identitySyncRecorder struct {
	mu     sync.Mutex
	calls  []map[string]string
	status int
	done   chan string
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
				"wallet":  r.Header.Get(internalWalletAddressHeader),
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

func (rec *identitySyncRecorder) setStatus(code int) {
	rec.mu.Lock()
	rec.status = code
	rec.mu.Unlock()
}

func (rec *identitySyncRecorder) count() int {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return len(rec.calls)
}

func (rec *identitySyncRecorder) last() map[string]string {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return rec.calls[len(rec.calls)-1]
}

// waitSynced blocks until the background sync for accountID has finished.
func (rec *identitySyncRecorder) waitSynced(t *testing.T, accountID string) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case got := <-rec.done:
			if got == accountID {
				return
			}
		case <-timeout:
			t.Fatalf("background identity sync for %s did not finish", accountID)
		}
	}
}

// assertNoSyncStarted checks that no background sync is pending.
func (rec *identitySyncRecorder) assertNoSyncStarted(t *testing.T) {
	t.Helper()
	select {
	case got := <-rec.done:
		t.Fatalf("unexpected identity sync for %s", got)
	case <-time.After(50 * time.Millisecond):
	}
}

func newIdentitySyncHarness(t *testing.T, rec *identitySyncRecorder, now func() time.Time) (http.Handler, *sqlite.Store, config.Config) {
	t.Helper()
	rec.done = make(chan string, 16)
	h, store, _, cfg := newTestHarnessConfig(t, fakeOAuth{}, func(cfg *config.Config) {
		cfg.Coordinator.BuyerURL = "http://coordinator.test"
	}, WithHTTPClient(rec.client()), WithNow(now), func(s *Server) {
		s.identitySyncDoneForTest = func(accountID string) {
			select {
			case rec.done <- accountID:
			default:
			}
		}
	})
	return h, store, cfg
}

func addIdentity(t *testing.T, store *sqlite.Store, accountID, provider, providerUserID string) {
	t.Helper()
	if err := store.AddAccountIdentity(context.Background(), storage.AccountIdentity{
		AccountID: accountID, Provider: provider, ProviderUserID: providerUserID, CreatedAt: fixedNow(),
	}); err != nil {
		t.Fatal(err)
	}
}

func getWithKey(t *testing.T, h http.Handler, path, key string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+key)
	resp := httptest.NewRecorder()
	h.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("GET %s = %d %s", path, resp.Code, resp.Body.String())
	}
}

// A brand-new Google/GitHub signup is synced to the coordinator as soon as
// the console exchanges the OAuth handoff, without visiting Billing (#658).
func TestHandoffExchangeSyncsOAuthIdentity(t *testing.T) {
	rec := &identitySyncRecorder{}
	h, store, cfg := newIdentitySyncHarness(t, rec, fixedNow)
	createAccountAndKey(t, store, cfg, "acct_new_google")
	addIdentity(t, store, "acct_new_google", "google", "google-sub-658")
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
	rec.waitSynced(t, "acct_new_google")
	if rec.count() != 1 {
		t.Fatalf("identity sync calls = %d, want 1", rec.count())
	}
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
	var mu sync.Mutex
	current := fixedNow()
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return current }
	h, store, cfg := newIdentitySyncHarness(t, rec, clock)
	key := createAccountAndKey(t, store, cfg, "acct_old_github")
	addIdentity(t, store, "acct_old_github", "github", "424242")

	getWithKey(t, h, "/v1/plans/me", key)
	rec.waitSynced(t, "acct_old_github")
	if got := rec.last(); rec.count() != 1 || got["account"] != "acct_old_github" || got["github"] != "424242" {
		t.Fatalf("identity sync calls = %d, last %+v", rec.count(), got)
	}
	getWithKey(t, h, "/v1/plans/me", key)
	getWithKey(t, h, "/v1/balance", key)
	rec.assertNoSyncStarted(t)

	mu.Lock()
	current = current.Add(identitySyncInterval)
	mu.Unlock()
	getWithKey(t, h, "/v1/balance", key)
	rec.waitSynced(t, "acct_old_github")
	if rec.count() != 2 {
		t.Fatalf("identity sync calls after the interval = %d, want 2", rec.count())
	}
}

// No identity means no coordinator call; a wallet-only account is synced too.
func TestIdentitySyncSkipsAccountsWithoutIdentity(t *testing.T) {
	rec := &identitySyncRecorder{}
	h, store, cfg := newIdentitySyncHarness(t, rec, fixedNow)
	plainKey := createAccountAndKey(t, store, cfg, "acct_plain_key")
	walletKey := createAccountAndKey(t, store, cfg, "acct_wallet_only")
	addIdentity(t, store, "acct_wallet_only", auth.WalletAuthChainEVM, "0x00000000000000000000000000000000000000aa")

	getWithKey(t, h, "/v1/balance", plainKey)
	rec.waitSynced(t, "acct_plain_key")
	if rec.count() != 0 {
		t.Fatalf("account without identity made %d coordinator calls", rec.count())
	}
	getWithKey(t, h, "/v1/balance", walletKey)
	rec.waitSynced(t, "acct_wallet_only")
	if got := rec.last(); rec.count() != 1 || got["wallet"] == "" {
		t.Fatalf("wallet-only sync calls = %d, last %+v", rec.count(), got)
	}
}

// A transient failure is retried after identitySyncRetryAfter, not on every
// poll (429 included); another 4xx (e.g. a coordinator without the route)
// waits the full interval.
func TestIdentitySyncBacksOffAfterFailure(t *testing.T) {
	rec := &identitySyncRecorder{status: http.StatusServiceUnavailable}
	var mu sync.Mutex
	current := fixedNow()
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return current }
	advance := func(d time.Duration) { mu.Lock(); current = current.Add(d); mu.Unlock() }
	h, store, cfg := newIdentitySyncHarness(t, rec, clock)
	key := createAccountAndKey(t, store, cfg, "acct_retry_gh")
	addIdentity(t, store, "acct_retry_gh", "github", "777")

	getWithKey(t, h, "/v1/balance", key)
	rec.waitSynced(t, "acct_retry_gh")
	getWithKey(t, h, "/v1/balance", key)
	rec.assertNoSyncStarted(t)

	advance(identitySyncRetryAfter)
	rec.setStatus(http.StatusTooManyRequests)
	getWithKey(t, h, "/v1/balance", key)
	rec.waitSynced(t, "acct_retry_gh")
	advance(identitySyncRetryAfter)
	rec.setStatus(http.StatusNotFound)
	getWithKey(t, h, "/v1/balance", key)
	rec.waitSynced(t, "acct_retry_gh")
	if rec.count() != 3 {
		t.Fatalf("calls after retry windows = %d, want 3", rec.count())
	}

	advance(identitySyncRetryAfter)
	getWithKey(t, h, "/v1/balance", key)
	rec.assertNoSyncStarted(t)

	advance(identitySyncInterval)
	rec.setStatus(http.StatusOK)
	getWithKey(t, h, "/v1/balance", key)
	rec.waitSynced(t, "acct_retry_gh")
	if rec.count() != 4 {
		t.Fatalf("calls after refusal interval = %d, want 4", rec.count())
	}
}
