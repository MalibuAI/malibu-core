package router

import (
	"context"
	"encoding/json"
	"errors"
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

// Balance purchases of Unlimited (activate, subscribe tier=unlimited) need
// the same sign-in; other subscribe tiers and a client copy of the email
// header are unaffected.
func TestUnlimitedBalancePurchaseRequiresRecoverableLogin(t *testing.T) {
	var mu sync.Mutex
	var upstream []string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body []byte
		if r.Body != nil {
			body, _ = io.ReadAll(r.Body)
		}
		mu.Lock()
		upstream = append(upstream, r.URL.Path+" "+string(body))
		mu.Unlock()
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{}`), nil
	})}
	h, store, _, cfg := newRetryHarness(t, client, nil)
	keyless := createAccountAndKey(t, store, cfg, "prepaid_bal")
	instant := createAccountAndKey(t, store, cfg, "acct_inst_bal")
	github := createAccountAndKey(t, store, cfg, "acct_gh_bal")
	if err := store.AddAccountIdentity(context.Background(), storage.AccountIdentity{AccountID: "acct_gh_bal", Provider: "github", ProviderUserID: "gh_bal", CreatedAt: fixedNow()}); err != nil {
		t.Fatal(err)
	}
	post := func(key, route, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/plans/"+route, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	for _, key := range []string{keyless, instant} {
		for _, c := range []struct{ route, body string }{
			{"unlimited/activate", `{}`},
			{"subscribe", `{"tier":"unlimited"}`},
			{"subscribe", `{"tier":" UNLIMITED ","agents":2}`},
			{"subscribe", `{"TIER":"unlimited"}`},
		} {
			rec := post(key, c.route, c.body)
			if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "unlimited_sign_in_required") {
				t.Fatalf("%s %s: %d %s", c.route, c.body, rec.Code, rec.Body)
			}
		}
	}
	mu.Lock()
	if len(upstream) != 0 {
		t.Fatalf("refused purchases reached the coordinator: %v", upstream)
	}
	mu.Unlock()

	// Other tiers stay open to keyless accounts, and the body is forwarded intact.
	if rec := post(keyless, "subscribe", `{"tier":"builder"}`); rec.Code != http.StatusOK {
		t.Fatalf("keyless builder: %d %s", rec.Code, rec.Body)
	}
	// Signed-in accounts pass on every Unlimited route.
	if rec := post(github, "subscribe", `{"tier":"unlimited"}`); rec.Code != http.StatusOK {
		t.Fatalf("github subscribe unlimited: %d %s", rec.Code, rec.Body)
	}
	if rec := post(github, "unlimited/activate", `{}`); rec.Code != http.StatusOK {
		t.Fatalf("github activate: %d %s", rec.Code, rec.Body)
	}
	mu.Lock()
	want := []string{`/internal/plans/subscribe {"tier":"builder"}`, `/internal/plans/subscribe {"tier":"unlimited"}`, `/internal/plans/unlimited/activate {}`}
	if strings.Join(upstream, "\n") != strings.Join(want, "\n") {
		t.Fatalf("upstream = %q", upstream)
	}
	mu.Unlock()

	// Order is unchanged: method and route are checked first, then the rate
	// limit, then the 16 KiB body cap, then the gate.
	big := `{"tier":"unlimited","pad":"` + strings.Repeat("x", plansProxyMaxBody+64) + `"}`
	if rec := post(keyless, "subscribe", big); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized keyless subscribe: %d %s", rec.Code, rec.Body)
	}
	if rec := post(keyless, "unknown-route", `{}`); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown route: %d %s", rec.Code, rec.Body)
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/plans/subscribe", nil)
	req.Header.Set("Authorization", "Bearer "+keyless)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET subscribe: %d %s", rec.Code, rec.Body)
	}

	if !isInternalMacProviderHeader(plansBuyerEmailHeader) {
		t.Fatal("the buyer email header must be stripped at ingress")
	}
}

type identityStub struct {
	Store
	ids map[string]storage.AccountIdentity
	err error
}

func (s identityStub) LookupAccountIdentityByProvider(_ context.Context, _ string, provider string) (storage.AccountIdentity, error) {
	if s.err != nil {
		return storage.AccountIdentity{}, s.err
	}
	if id, ok := s.ids[provider]; ok {
		return id, nil
	}
	return storage.AccountIdentity{}, storage.ErrNotFound
}

type noLookupStub struct{ Store }

func TestUnlimitedSignInGateFailsClosed(t *testing.T) {
	gate := func(st Store, account string) (bool, int, string) {
		s := &Server{store: st}
		rec := httptest.NewRecorder()
		ok := s.unlimitedSignInGate(context.Background(), rec, account)
		return ok, rec.Code, rec.Body.String()
	}
	// Read error: 503, never let through.
	if ok, code, body := gate(identityStub{err: errors.New("db down")}, "prepaid_x"); ok || code != http.StatusServiceUnavailable || !strings.Contains(body, "plans_unavailable") {
		t.Fatalf("read error: ok=%v %d %s", ok, code, body)
	}
	// A store without identity lookup refuses keyless accounts (server
	// fault: retryable 503).
	if ok, code, _ := gate(noLookupStub{}, "acct_inst_x"); ok || code != http.StatusServiceUnavailable {
		t.Fatalf("no lookup: ok=%v %d", ok, code)
	}
	// An identity row with an empty provider user id does not count.
	empty := identityStub{ids: map[string]storage.AccountIdentity{"github": {ProviderUserID: "  "}}}
	if ok, code, _ := gate(empty, "prepaid_x"); ok || code != http.StatusForbidden {
		t.Fatalf("empty identity: ok=%v %d", ok, code)
	}
	// Signed-in accounts never touch the store, even a broken one.
	if ok, _, _ := gate(identityStub{err: errors.New("db down")}, "acct_x"); !ok {
		t.Fatal("acct_ account refused")
	}
	if ok, _, _ := gate(identityStub{ids: map[string]storage.AccountIdentity{"solana": {ProviderUserID: "So1"}}}, "prepaid_x"); !ok {
		t.Fatal("wallet identity refused")
	}
}
