package router

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/storage"
)

type failingIdentityStore struct{ Store }

func (failingIdentityStore) ListAccountIdentities(context.Context, string) ([]storage.AccountIdentity, error) {
	return nil, errors.New("disk")
}

func TestPlanRoutesSendSignInHashes(t *testing.T) {
	got := map[string]string{}
	banned := `{"account_ids":["acct_a","acct_none"]}`
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			_, _ = io.ReadAll(r.Body)
		}
		if strings.HasPrefix(r.URL.Path, "/internal/prepaid/key-budgets/") {
			return responseWithBody(http.StatusNotFound, http.Header{"Content-Type": []string{"application/json"}}, `{}`), nil
		}
		got[r.Method+" "+r.URL.Path+" "+r.Header.Get(affiliateAccountHeader)+r.Header.Get(prepaidAccountHeader)] = strings.Join(r.Header.Values(signInHashesHeader), "|")
		body := `{"ok":true}`
		if r.Method == http.MethodGet && r.URL.Path == subscriptionBanSignInsPath {
			body = banned
		}
		return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, body), nil
	})}
	_, store, _, cfg := newRetryHarness(t, client, nil)
	off := New(cfg, store, fakeOAuth{}, WithNow(fixedNow), WithHTTPClient(client))
	cfg.Features.SubscriptionBanMatchingEnabled = true
	h := New(cfg, store, fakeOAuth{}, WithNow(fixedNow), WithHTTPClient(client)).Handler()
	ctx := context.Background()
	identities := map[string]storage.AccountIdentity{
		"acct_a":             {Provider: "github", ProviderUserID: "gh_a", Email: "Same@example.com"},
		"acct_b":             {Provider: "google", ProviderUserID: "g_b", Email: "same@example.com"},
		"acct_unverified_gh": {Provider: "github", ProviderUserID: "gh_u", Email: "Same@example.com"},
	}
	keys := map[string]string{"acct_none": createAccountAndKey(t, store, cfg, "acct_none")}
	for acct, id := range identities {
		keys[acct] = createAccountAndKey(t, store, cfg, acct)
		id.AccountID, id.CreatedAt = acct, fixedNow()
		if err := store.AddAccountIdentity(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if changed, err := store.MarkGitHubIdentityEmailVerified(ctx, "gh_a", []string{"same@example.com"}); err != nil || !changed {
		t.Fatalf("mark github verified: changed=%v err=%v", changed, err)
	}
	call := func(h http.Handler, method, acct, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+keys[acct])
		req.Header.Set(signInHashesHeader, "spoof")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	// Off is the default: nothing is read or sent, and the poll ends at once.
	off.RunSubscriptionBanSignIns(ctx)
	off.store = failingIdentityStore{store}
	if hashes, ok := off.planSignInHashes(ctx, httptest.NewRecorder(), "acct_a", http.MethodPost, "subscribe"); !ok || hashes != "" {
		t.Fatalf("off: %q %v", hashes, ok)
	}
	off.store = store
	call(off.Handler(), http.MethodPost, "acct_a", "/v1/plans/subscribe", `{}`)
	call(off.Handler(), http.MethodPost, "acct_a", "/v1/balance/stripe/checkout", `{"plan":"unlimited","wallet":"alipay"}`)
	for _, req := range []string{"POST /internal/plans/subscribe acct_a", "POST /internal/prepaid/stripe/checkout acct_a"} {
		if v, called := got[req]; !called || v != "" {
			t.Fatalf("off: %s called %v with %q", req, called, v)
		}
	}
	if _, polled := got["GET "+subscriptionBanSignInsPath+" "]; polled {
		t.Fatal("polled while off")
	}
	for _, route := range []string{"subscribe", "unlimited/checkout", "unlimited/activate", "unlimited/resume", "unlimited/seats", "unlimited/cancel"} {
		if rec := call(h, http.MethodPost, "acct_a", "/v1/plans/"+route, `{}`); rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", route, rec.Code, rec.Body)
		}
		hashes := got["POST /internal/plans/"+route+" acct_a"]
		if want := route != "unlimited/cancel"; (len(strings.Split(hashes, ",")) == 2 && len(hashes) == 129) != want || (!want && hashes != "") {
			t.Fatalf("%s sent %q", route, hashes)
		}
	}
	call(h, http.MethodGet, "acct_b", "/v1/plans/me", "")
	a, b := strings.Split(got["POST /internal/plans/subscribe acct_a"], ","), strings.Split(got["GET /internal/plans/me acct_b"], ",")
	if len(b) != 2 || a[0] == b[0] || a[1] != b[1] {
		t.Fatalf("the shared address must give one shared hash: %v %v", a, b)
	}
	// An unverified legacy GitHub email must not produce the shared email hash.
	call(h, http.MethodGet, "acct_unverified_gh", "/v1/plans/me", "")
	if u := strings.Split(got["GET /internal/plans/me acct_unverified_gh"], ","); len(u) != 1 || u[0] == a[1] {
		t.Fatalf("unverified github email must not hash email: %v (shared %q)", u, a[1])
	}
	if v := strings.Join(append(a, b...), ","); strings.Contains(v, "example") || strings.Contains(v, "gh_a") || strings.Contains(v, "spoof") {
		t.Fatalf("header %q", v)
	}
	call(h, http.MethodPost, "acct_a", "/v1/balance/stripe/checkout", `{"plan":"unlimited","wallet":"alipay"}`)
	call(h, http.MethodPost, "acct_b", "/v1/balance/stripe/checkout", `{"amount_usd":10}`)
	if v := got["POST /internal/prepaid/stripe/checkout acct_a"]; v != strings.Join(a, ",") {
		t.Fatalf("plan payment sent %q", v)
	}
	if v := got["POST /internal/prepaid/stripe/checkout acct_b"]; v != "" {
		t.Fatalf("top-up sent %q", v)
	}

	// The coordinator's list of newly banned accounts.
	srv := New(cfg, store, fakeOAuth{}, WithNow(fixedNow), WithHTTPClient(client))
	if err := srv.sendSubscriptionBanSignIns(ctx); err != nil {
		t.Fatal(err)
	}
	if v := got["POST "+subscriptionBanSignInsPath+" acct_a"]; v != strings.Join(a, ",") {
		t.Fatalf("banned account sent %q", v)
	}
	if _, sent := got["POST "+subscriptionBanSignInsPath+" acct_none"]; sent {
		t.Fatal("an account without sign-ins was sent")
	}

	// Sign-ins that cannot be read stop a purchase, never a cancel or a read.
	broken := New(cfg, store, fakeOAuth{}, WithNow(fixedNow), WithHTTPClient(client))
	broken.store = failingIdentityStore{store}
	for route, want := range map[string]bool{"unlimited/resume": false, "unlimited/cancel": true} {
		rec := httptest.NewRecorder()
		if _, ok := broken.planSignInHashes(ctx, rec, "acct_a", http.MethodPost, route); ok != want || (!want && rec.Code != http.StatusServiceUnavailable) {
			t.Fatalf("%s: ok=%v status %d", route, ok, rec.Code)
		}
	}
	if _, ok := broken.planSignInHashes(ctx, httptest.NewRecorder(), "acct_a", http.MethodGet, "me"); !ok {
		t.Fatal("a read was refused")
	}
}
