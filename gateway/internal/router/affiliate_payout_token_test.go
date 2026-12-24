package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
)

// The account payout routes carry coordinator.payout_token when it is set;
// the affiliate routes keep coordinator.service_token.
func TestAccountPayoutRoutesSendPayoutToken(t *testing.T) {
	payoutToken := strings.Repeat("p", 40)
	for _, tc := range []struct {
		name       string
		payout     string
		wantPayout string
	}{
		{"payout token set", payoutToken, payoutToken},
		{"payout token unset", "", "SERVICE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			seen := map[string]string{}
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				mu.Lock()
				seen[r.URL.Path] = r.Header.Get("Authorization")
				mu.Unlock()
				return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"ok":true}`), nil
			})}
			h, store, _, cfg := newRetryHarness(t, client, func(c *config.Config) {
				c.Coordinator.PayoutToken = tc.payout
			})
			key := createAccountAndKey(t, store, cfg, "acct_gw_payout_tok")
			for _, p := range []string{"/v1/payout/summary", "/v1/affiliate/me"} {
				req := httptest.NewRequest(http.MethodGet, p, nil).WithContext(context.Background())
				req.Header.Set("Authorization", "Bearer "+key)
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("%s: %d %s", p, rec.Code, rec.Body.String())
				}
			}
			want := tc.wantPayout
			if want == "SERVICE" {
				want = cfg.Coordinator.ServiceToken
			}
			mu.Lock()
			defer mu.Unlock()
			if got := seen["/internal/payout-account/summary"]; got != "Bearer "+want {
				t.Fatalf("payout-account bearer = %q, want the %s", got, tc.name)
			}
			if got := seen["/internal/affiliate/me"]; got != "Bearer "+cfg.Coordinator.ServiceToken {
				t.Fatalf("affiliate bearer = %q, want the service token", got)
			}
		})
	}
}
