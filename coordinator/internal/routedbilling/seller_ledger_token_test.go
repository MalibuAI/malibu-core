package routedbilling

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/auth"
	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/requestlog"
)

func newSellerLedgerTokenTestHandler(t *testing.T, creds auth.GatewayRouteCredentials) http.Handler {
	t.Helper()
	rs, err := requestlog.OpenStore(filepath.Join(t.TempDir(), "sltok.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rs.Close() })
	store, err := billing.NewStore(rs.DB())
	if err != nil {
		t.Fatal(err)
	}
	base := New(Config{GatewayServiceToken: "svc-token-test", SellerLedgerCredentials: creds}, store)
	base.now = func() time.Time { return time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC) }
	return WithSellerAccounts(base, "operator-key-test")
}

// With a payout token configured, the seller-ledger routes accept it and
// refuse the general gateway service token; the routed-billing routes keep
// the general token.
func TestSellerLedgerRoutesUseSellerLedgerTokens(t *testing.T) {
	const svcTok, payoutTok, opKey = "svc-token-test", "payout-token-test", "operator-key-test"
	type m = map[string]any
	cases := []struct {
		name        string
		tokens      []string
		rollout     string
		tok         string
		want        int
		wantRollout int
	}{
		{"payout token only: payout token opens", []string{payoutTok}, "", payoutTok, http.StatusOK, 0},
		{"payout token only: service token refused", []string{payoutTok}, "", svcTok, http.StatusUnauthorized, 0},
		{"payout token only: operator key refused", []string{payoutTok}, "", opKey, http.StatusUnauthorized, 0},
		{"rollout: payout token opens", []string{payoutTok}, svcTok, payoutTok, http.StatusOK, 0},
		{"rollout: service token opens and is counted", []string{payoutTok}, svcTok, svcTok, http.StatusOK, 2},
		{"unset: service token opens", nil, "", svcTok, http.StatusOK, 0},
		{"unset: payout token refused", nil, "", payoutTok, http.StatusUnauthorized, 0},
		{"blank entry denies", []string{""}, "", svcTok, http.StatusUnauthorized, 0},
		{"blank entry denies blank bearer", []string{""}, "", "", http.StatusUnauthorized, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rolloutAccepts := 0
			h := newSellerLedgerTokenTestHandler(t, auth.GatewayRouteCredentials{Tokens: tc.tokens, RolloutToken: tc.rollout, OnRolloutAccept: func() { rolloutAccepts++ }})
			// summary is a "gateway" route served by Service.ServeHTTP.
			if rec := doSLReq(t, h, http.MethodPost, tc.tok, "summary", m{"seller_account_id": "s1"}); rec.Code != tc.want {
				t.Fatalf("summary: %d != %d %s", rec.Code, tc.want, rec.Body.String())
			}
			// config is a "gateway_read" route served by the accounts handler.
			if rec := doSLReq(t, h, http.MethodGet, tc.tok, "config", nil); rec.Code != tc.want {
				t.Fatalf("config: %d != %d %s", rec.Code, tc.want, rec.Body.String())
			}
			if rolloutAccepts != tc.wantRollout {
				t.Fatalf("rollout accepts: %d != %d", rolloutAccepts, tc.wantRollout)
			}
		})
	}

	h := newSellerLedgerTokenTestHandler(t, auth.GatewayRouteCredentials{Tokens: []string{payoutTok}})
	// The payout token never opens routed billing.
	for tok, want := range map[string]int{payoutTok: http.StatusUnauthorized, svcTok: http.StatusBadRequest} {
		req := httptest.NewRequest(http.MethodPost, Prefix+"admit", bytes.NewReader([]byte("{")))
		req.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("admit with %q: %d != %d %s", tok, rec.Code, want, rec.Body.String())
		}
	}
	// Operator-only routes still take the operator key, never a gateway token.
	if rec := doSLReq(t, h, http.MethodPost, payoutTok, "track", m{"seller_account_id": "p", "track": "open", "reason": "x"}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("track with payout token: %d", rec.Code)
	}
	if rec := doSLReq(t, h, http.MethodPost, opKey, "track", m{"seller_account_id": "p", "track": "open", "reason": "x"}); rec.Code != http.StatusOK {
		t.Fatalf("track with operator key: %d %s", rec.Code, rec.Body.String())
	}
}

// An operator key equal to a seller-ledger token never opens the
// operator-only routes.
func TestSellerLedgerOperatorKeyEqualToPayoutTokenRefused(t *testing.T) {
	const payoutTok = "operator-key-test"
	h := newSellerLedgerTokenTestHandler(t, auth.GatewayRouteCredentials{Tokens: []string{payoutTok}})
	if rec := doSLReq(t, h, http.MethodPost, payoutTok, "track", map[string]any{"seller_account_id": "p", "track": "open", "reason": "x"}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("track: %d %s", rec.Code, rec.Body.String())
	}
}
