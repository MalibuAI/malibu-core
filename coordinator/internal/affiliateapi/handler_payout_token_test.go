package affiliateapi

import (
	"net/http"
	"net/http/httptest"
	"net/url"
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

// A non-canonical path that cleans to a payout-account route never opens with
// the general gateway token once a payout token is set, through a ServeMux
// like the coordinator's, for any method (ServeMux does not clean CONNECT).
func TestHandler_PayoutAccountNonCanonicalPathsRefuseGeneralToken(t *testing.T) {
	const svcTok, payoutTok = "gw-secret-token", "gw-payout-token"
	h := NewHandler(Deps{
		GatewayServiceToken:      svcTok,
		PayoutAccountCredentials: auth.GatewayRouteCredentials{Tokens: []string{payoutTok}},
		Store:                    openTestBillingStore(t),
		Logger:                   zerolog.Nop(),
		Now:                      func() time.Time { return time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC) },
	})
	mux := http.NewServeMux()
	mux.Handle(AffiliatePrefix, h)
	mux.Handle(PayoutAccountPrefix, h)
	paths := []string{
		"/internal//payout-account/summary",
		AffiliatePrefix + "../payout-account/summary",
		PayoutAccountPrefix + "./summary",
		PayoutAccountPrefix + "x/../summary",
		"/internal/payout-account//summary",
	}
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodConnect} {
		for _, p := range paths {
			req := httptest.NewRequest(http.MethodGet, "http://coordinator.test/", nil)
			req.Method = method
			req.URL.Path = p
			req.URL.RawPath = ""
			req.RequestURI = p
			req.Header.Set("Authorization", "Bearer "+svcTok)
			req.Header.Set(AccountIDHeader, "acct_tok_1")
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code == http.StatusOK {
				t.Fatalf("%s %s opened with the general token: %s", method, p, rec.Body.String())
			}
		}
		// Encoded forms: the decoded path (which the handler reads) differs
		// from the escaped path (which ServeMux routes on).
		for _, raw := range []string{
			"/internal/payout-account%2Fsummary",
			"/internal/affiliate/%2e%2e/payout-account/summary",
			"/internal/affiliate%2F..%2Fpayout-account%2Fsummary",
			"/internal/%73ayout-account/summary",
		} {
			u, err := url.ParseRequestURI(raw)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(http.MethodGet, "http://coordinator.test/", nil)
			req.Method = method
			req.URL.Path, req.URL.RawPath = u.Path, u.RawPath
			req.RequestURI = raw
			req.Header.Set("Authorization", "Bearer "+svcTok)
			req.Header.Set(AccountIDHeader, "acct_tok_1")
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			if rec.Code == http.StatusOK {
				t.Fatalf("%s %s opened with the general token: %s", method, raw, rec.Body.String())
			}
		}
	}
}
