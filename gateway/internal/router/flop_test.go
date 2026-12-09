package router

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestGatewayFlopCampaignProxy(t *testing.T) {
	var mu sync.Mutex
	var recorded []struct {
		method string
		path   string
		acct   string
		gh     string
		body   string
	}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var raw []byte
		if r.Body != nil {
			raw, _ = io.ReadAll(r.Body)
		}
		mu.Lock()
		recorded = append(recorded, struct {
			method string
			path   string
			acct   string
			gh     string
			body   string
		}{
			method: r.Method,
			path:   r.URL.Path,
			acct:   r.Header.Get(affiliateAccountHeader),
			gh:     r.Header.Get(affiliateGitHubHeader),
			body:   string(raw),
		})
		mu.Unlock()
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"ok":true}`), nil
	})}

	h, store, _, cfg := newRetryHarness(t, client, nil)
	keyNoGH := createAccountAndKey(t, store, cfg, "acct_flop_no_gh")
	keyWithGH := createAccountAndKey(t, store, cfg, "acct_flop_with_gh")
	if err := store.AddAccountIdentity(context.Background(), storage.AccountIdentity{
		AccountID:      "acct_flop_with_gh",
		Provider:       "github",
		ProviderUserID: "987654",
		CreatedAt:      fixedNow(),
	}); err != nil {
		t.Fatalf("AddAccountIdentity: %v", err)
	}

	// 1. Demo & wallet session tokens are rejected with 403 on claim/profile/my-miners.
	for _, tc := range []struct {
		name string
		hdrs map[string]string
	}{
		{"demo", map[string]string{"X-Demo-Token": "demo-tok"}},
		{"wallet_session", map[string]string{"Authorization": "Bearer " + walletSessionBearerPrefix + "abc"}},
	} {
		req := httptest.NewRequest(http.MethodPost, "/v1/flop/claim", strings.NewReader(`{}`))
		for k, v := range tc.hdrs {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s token should be rejected with 403, got %d", tc.name, rec.Code)
		}
	}

	// 2. Account without GitHub link is rejected with 403 on claim/profile/my-miners.
	noGHReq := httptest.NewRequest(http.MethodGet, "/v1/flop/my-miners", nil)
	noGHReq.Header.Set("Authorization", "Bearer "+keyNoGH)
	noGHRec := httptest.NewRecorder()
	h.ServeHTTP(noGHRec, noGHReq)
	if noGHRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when GitHub identity missing, got %d body=%s", noGHRec.Code, noGHRec.Body.String())
	}

	// 3. Authenticated GitHub-linked user succeeds on claim/challenge, claim, profile, my-miners.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/v1/flop/claim/challenge", `{"ss58_address":"5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY","action":"flop_miner_claim_v1"}`},
		{http.MethodPost, "/v1/flop/claim", `{"ss58_address":"5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY","nonce":"n","signature":"0x00"}`},
		{http.MethodPost, "/v1/flop/profile", `{"ss58_address":"5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY","display_handle":"rig1"}`},
		{http.MethodGet, "/v1/flop/my-miners", ""},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+keyWithGH)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s %s status=%d body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// 4. Public opt-out challenge and opt-out work without API key (sr25519 proof).
	optChReq := httptest.NewRequest(http.MethodPost, "/v1/flop/claim/challenge", strings.NewReader(`{"ss58_address":"5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY","action":"flop_miner_opt_out_v1"}`))
	optChRec := httptest.NewRecorder()
	h.ServeHTTP(optChRec, optChReq)
	if optChRec.Code != http.StatusOK {
		t.Fatalf("public opt-out challenge status=%d body=%s", optChRec.Code, optChRec.Body.String())
	}

	optReq := httptest.NewRequest(http.MethodPost, "/v1/flop/opt-out", strings.NewReader(`{"ss58_address":"5GrwvaEF5zXb26Fz9rcQpDWS57CtERHpNehXCPcNoHGKutQY","nonce":"n","signature":"0x00"}`))
	optRec := httptest.NewRecorder()
	h.ServeHTTP(optRec, optReq)
	if optRec.Code != http.StatusOK {
		t.Fatalf("public opt-out status=%d body=%s", optRec.Code, optRec.Body.String())
	}

	// 5. Wrong method and unknown route return 405 and 404.
	wrongMethod := httptest.NewRequest(http.MethodGet, "/v1/flop/opt-out", nil)
	wrongRec := httptest.NewRecorder()
	h.ServeHTTP(wrongRec, wrongMethod)
	if wrongRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405, got %d", wrongRec.Code)
	}

	notFound := httptest.NewRequest(http.MethodGet, "/v1/flop/unknown", nil)
	nfRec := httptest.NewRecorder()
	h.ServeHTTP(nfRec, notFound)
	if nfRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", nfRec.Code)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(recorded) != 6 {
		t.Fatalf("expected 6 upstream calls, got %d", len(recorded))
	}
	if recorded[0].acct != "acct_flop_with_gh" || recorded[0].gh != "987654" || recorded[0].path != "/internal/flop/claim/challenge" {
		t.Fatalf("unexpected first upstream call: %+v", recorded[0])
	}
	if recorded[5].acct != "" || recorded[5].gh != "" || recorded[5].path != "/internal/flop/opt-out" {
		t.Fatalf("public opt-out should not attach account headers: %+v", recorded[5])
	}
}
