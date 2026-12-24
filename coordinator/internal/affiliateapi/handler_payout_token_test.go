package affiliateapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/rs/zerolog"
)

// The payout-account routes take PayoutAccountCredentials; the affiliate routes
// keep the general gateway service token.
func TestHandler_PayoutAccountRoutesUsePayoutAccountCredentials(t *testing.T) {
	const svcTok, payoutTok = "gw-secret-token", "gw-payout-token"
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name        string
		tokens      []string
		rollout     string
		tok         string
		wantPayout  int
		wantAff     int
		wantRollout int
	}{
		{"payout token only: payout token", []string{payoutTok}, "", payoutTok, http.StatusOK, http.StatusUnauthorized, 0},
		{"payout token only: service token", []string{payoutTok}, "", svcTok, http.StatusUnauthorized, http.StatusOK, 0},
		{"rollout: service token", []string{payoutTok}, svcTok, svcTok, http.StatusOK, http.StatusOK, 1},
		{"rollout: payout token", []string{payoutTok}, svcTok, payoutTok, http.StatusOK, http.StatusUnauthorized, 0},
		{"unset: service token", nil, "", svcTok, http.StatusOK, http.StatusOK, 0},
		{"unset: payout token", nil, "", payoutTok, http.StatusUnauthorized, http.StatusUnauthorized, 0},
		{"blank entry", []string{""}, "", svcTok, http.StatusUnauthorized, http.StatusOK, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rolloutAccepts := 0
			h := NewHandler(Deps{
				GatewayServiceToken:      svcTok,
				PayoutAccountCredentials: auth.GatewayRouteCredentials{Tokens: tc.tokens, RolloutToken: tc.rollout, OnRolloutAccept: func() { rolloutAccepts++ }},
				Store:                    openTestBillingStore(t),
				Logger:                   zerolog.Nop(),
				Now:                      func() time.Time { return now },
			})
			do := func(path string) int {
				req := httptest.NewRequest(http.MethodGet, path, nil)
				req.Header.Set("Authorization", "Bearer "+tc.tok)
				req.Header.Set(AccountIDHeader, "acct_tok_1")
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				return rec.Code
			}
			if got := do(PayoutAccountPrefix + "summary"); got != tc.wantPayout {
				t.Fatalf("payout-account summary: %d != %d", got, tc.wantPayout)
			}
			if got := do(AffiliatePrefix + "me"); got != tc.wantAff {
				t.Fatalf("affiliate me: %d != %d", got, tc.wantAff)
			}
			if rolloutAccepts != tc.wantRollout {
				t.Fatalf("rollout accepts: %d != %d", rolloutAccepts, tc.wantRollout)
			}
		})
	}
}
