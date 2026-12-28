package affiliateapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
)

func doIdentitySync(h http.Handler, accountID string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, AffiliatePrefix+"identity", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(AccountIDHeader, accountID)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// A brand-new GitHub or Google signup must be grant-eligible once the gateway
// has called the identity route, without first opening Billing or Affiliates.
func TestIdentitySyncMakesNewOAuthAccountsGrantEligible(t *testing.T) {
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.RevocationEnabled = true
	store.SetUnlimitedPlanConfig(cfg)
	h := NewHandler(Deps{
		GatewayServiceToken: "gw-secret",
		Store:               store,
		Now:                 func() time.Time { return now },
	})
	ctx := context.Background()
	grant := func(accountID string) error {
		_, err := store.GrantUnlimited(ctx, billing.GrantUnlimitedInput{AccountID: accountID, Note: "welcome", IdempotencyKey: "k-" + accountID}, now)
		return err
	}

	for _, tc := range []struct {
		name, account string
		headers       map[string]string
	}{
		{"github", "acct_new_gh", map[string]string{GitHubUserIDHeader: "424242"}},
		{"google", "acct_new_gg", map[string]string{GoogleUserIDHeader: "google-sub-658"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := grant(tc.account); !errors.Is(err, billing.ErrUnlimitedGrantUnknownAccount) {
				t.Fatalf("grant before sync = %v, want ErrUnlimitedGrantUnknownAccount", err)
			}
			for i := 0; i < 2; i++ { // the repeat takes the read-only fast path
				if rec := doIdentitySync(h, tc.account, tc.headers); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"synced":true`) {
					t.Fatalf("identity sync #%d = %d %s", i+1, rec.Code, rec.Body.String())
				}
			}
			if err := grant(tc.account); err != nil {
				t.Fatalf("grant after sync: %v", err)
			}
		})
	}
}

func TestIdentitySyncValidation(t *testing.T) {
	store := openTestBillingStore(t)
	h := NewHandler(Deps{GatewayServiceToken: "gw-secret", Store: store})

	// No identity headers: nothing to record, still OK.
	if rec := doIdentitySync(h, "acct_plain", nil); rec.Code != http.StatusOK {
		t.Fatalf("no headers = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doIdentitySync(h, "acct_bad_gh", map[string]string{GitHubUserIDHeader: "-1"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad github id = %d %s", rec.Code, rec.Body.String())
	}
	if rec := doIdentitySync(h, "acct_bad_gg", map[string]string{GoogleUserIDHeader: "bad id!"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad google id = %d %s", rec.Code, rec.Body.String())
	}
	// Wrong bearer.
	req := httptest.NewRequest(http.MethodPost, AffiliatePrefix+"identity", nil)
	req.Header.Set("Authorization", "Bearer nope")
	req.Header.Set(AccountIDHeader, "acct_x")
	req.Header.Set(GitHubUserIDHeader, "1")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong bearer = %d", rec.Code)
	}
	// Wrong method.
	req = httptest.NewRequest(http.MethodGet, AffiliatePrefix+"identity", nil)
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set(AccountIDHeader, "acct_x")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET identity = %d", rec.Code)
	}
}
