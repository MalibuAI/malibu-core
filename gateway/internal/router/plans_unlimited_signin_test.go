package router

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

// Unlimited card checkout needs a recoverable login. Keyless
// prepaid_ and instant-signup acct_inst_ accounts are refused before the
// coordinator is called; OAuth and wallet accounts pass, and the buyer's
// verified email goes to the coordinator for the Stripe Customer.
func TestUnlimitedCheckoutRequiresRecoverableLogin(t *testing.T) {
	var mu sync.Mutex
	var upstream []string
	var gotEmail []string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			_, _ = io.ReadAll(r.Body)
		}
		mu.Lock()
		upstream = append(upstream, r.URL.Path)
		gotEmail = append(gotEmail, strings.Join(r.Header.Values(plansBuyerEmailHeader), "|"))
		mu.Unlock()
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"checkout_url":"https://checkout.stripe.com/c/pay/cs_1"}`), nil
	})}
	h, store, _, cfg := newRetryHarness(t, client, nil)
	ctx := context.Background()
	addIdentity := func(acct, provider, uid, email string) {
		t.Helper()
		if err := store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: acct, Provider: provider, ProviderUserID: uid, Email: email, CreatedAt: fixedNow()}); err != nil {
			t.Fatal(err)
		}
	}

	keyless := createAccountAndKey(t, store, cfg, "prepaid_abc123")
	instant := createAccountAndKey(t, store, cfg, "acct_inst_abc123")
	addIdentity("acct_inst_abc123", "instant_email", "instant:x@example.com", "x@example.com")
	instantLinked := createAccountAndKey(t, store, cfg, "acct_inst_linked")
	addIdentity("acct_inst_linked", "instant_email", "instant:y@example.com", "y@example.com")
	addIdentity("acct_inst_linked", "github", "gh_linked", "linked@example.com")
	github := createAccountAndKey(t, store, cfg, "acct_gh")
	addIdentity("acct_gh", "github", "gh_1", "gh@example.com")
	ghNoreply := createAccountAndKey(t, store, cfg, "acct_gh_noreply")
	addIdentity("acct_gh_noreply", "github", "gh_2", "2+bob@users.noreply.github.com")
	wallet := createAccountAndKey(t, store, cfg, "acct_wallet")
	addIdentity("acct_wallet", "evm", "0x00000000000000000000000000000000000000aa", "")
	google := createAccountAndKey(t, store, cfg, "acct_google")
	addIdentity("acct_google", "google", "g_1", "g@example.com")

	post := func(key, route string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/plans/"+route, strings.NewReader(`{"mode":"trial"}`))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set(plansBuyerEmailHeader, "spoof@example.com")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	errCode := func(rec *httptest.ResponseRecorder) string {
		var env struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &env)
		return env.Error.Code
	}

	for name, key := range map[string]string{"keyless prepaid": keyless, "instant signup": instant} {
		rec := post(key, "unlimited/checkout")
		if rec.Code != http.StatusForbidden || errCode(rec) != "unlimited_sign_in_required" {
			t.Fatalf("%s: status=%d body=%s", name, rec.Code, rec.Body)
		}
	}
	mu.Lock()
	if len(upstream) != 0 {
		t.Fatalf("refused checkouts reached the coordinator: %v", upstream)
	}
	mu.Unlock()

	// Other plan routes are unchanged for keyless accounts (PAYG stays).
	if rec := post(keyless, "unlimited/portal"); rec.Code != http.StatusOK {
		t.Fatalf("keyless portal: %d %s", rec.Code, rec.Body)
	}

	for _, tc := range []struct {
		name, key, email string
	}{
		{"instant with github linked", instantLinked, "linked@example.com"},
		{"github", github, "gh@example.com"},
		{"github noreply email", ghNoreply, ""},
		{"wallet", wallet, ""},
		{"google", google, "g@example.com"},
	} {
		mu.Lock()
		upstream, gotEmail = nil, nil
		mu.Unlock()
		rec := post(tc.key, "unlimited/checkout")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status=%d body=%s", tc.name, rec.Code, rec.Body)
		}
		mu.Lock()
		if len(upstream) != 1 || upstream[0] != "/internal/plans/unlimited/checkout" || gotEmail[0] != tc.email {
			t.Fatalf("%s: upstream=%v email=%v want %q", tc.name, upstream, gotEmail, tc.email)
		}
		mu.Unlock()
	}

	// The email header is only sent on checkout, never on other routes, and
	// a client copy never passes through.
	mu.Lock()
	upstream, gotEmail = nil, nil
	mu.Unlock()
	if rec := post(github, "unlimited/portal"); rec.Code != http.StatusOK {
		t.Fatalf("portal: %d %s", rec.Code, rec.Body)
	}
	mu.Lock()
	if len(gotEmail) != 1 || gotEmail[0] != "" {
		t.Fatalf("portal forwarded an email header: %v", gotEmail)
	}
	mu.Unlock()
}
