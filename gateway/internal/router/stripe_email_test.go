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

func TestStripeRoutesForwardVerifiedBuyerEmailAndRejectSpoof(t *testing.T) {
	var mu sync.Mutex
	var gotPath []string
	var gotEmail []string

	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			_, _ = io.ReadAll(r.Body)
		}
		if r.URL.Path == "/internal/prepaid/stripe/checkout" || r.URL.Path == "/internal/prepaid/auto-recharge" {
			mu.Lock()
			gotPath = append(gotPath, r.URL.Path)
			gotEmail = append(gotEmail, strings.Join(r.Header.Values(plansBuyerEmailHeader), "|"))
			mu.Unlock()
		}
		switch r.URL.Path {
		case "/internal/prepaid/key-budgets":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"locked":false}`), nil
		case "/internal/prepaid/stripe/checkout":
			return responseWithBody(http.StatusCreated, http.Header{"Content-Type": []string{"application/json"}}, `{"session_id":"cs_1","checkout_url":"https://checkout.stripe.com/pay/cs_1","amount_usd":"19","credits":19000000,"save_payment_method":false}`), nil
		case "/internal/prepaid/auto-recharge":
			return responseWithBody(http.StatusOK, http.Header{"Content-Type": []string{"application/json"}}, `{"enabled":true,"trigger_usd":"5","recharge_usd":"20","monthly_cap_usd":"100"}`), nil
		default:
			return responseWithBody(http.StatusNotFound, nil, `{}`), nil
		}
	})}
	h, store, _, cfg := newRetryHarness(t, client, nil)
	ctx := context.Background()
	addID := func(acct, provider, uid, email string) {
		t.Helper()
		if err := store.AddAccountIdentity(ctx, storage.AccountIdentity{
			AccountID: acct, Provider: provider, ProviderUserID: uid, Email: email, CreatedAt: fixedNow(),
		}); err != nil {
			t.Fatal(err)
		}
	}

	ghKey := createAccountAndKey(t, store, cfg, "acct_stripe_gh")
	addID("acct_stripe_gh", "github", "gh_stripe_1", "buyer@example.com")

	googleKey := createAccountAndKey(t, store, cfg, "acct_stripe_google")
	addID("acct_stripe_google", "google", "g_stripe_1", "google@example.com")

	noEmailKey := createAccountAndKey(t, store, cfg, "acct_stripe_noreply")
	addID("acct_stripe_noreply", "github", "gh_stripe_2", "123+alice@users.noreply.github.com")

	walletKey := createAccountAndKey(t, store, cfg, "acct_stripe_wallet")
	addID("acct_stripe_wallet", "evm", "0x00000000000000000000000000000000000000bb", "")

	call := func(method, path, key, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(plansBuyerEmailHeader, "spoof@evil.example")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	cases := []struct {
		name   string
		method string
		path   string
		key    string
		body   string
		want   string
		status int
	}{
		{"checkout github", http.MethodPost, "/v1/balance/stripe/checkout", ghKey, `{"amount_usd":19,"save_payment_method":false}`, "buyer@example.com", http.StatusCreated},
		{"checkout google", http.MethodPost, "/v1/balance/stripe/checkout", googleKey, `{"amount_usd":19,"save_payment_method":false}`, "google@example.com", http.StatusCreated},
		{"checkout noreply omitted", http.MethodPost, "/v1/balance/stripe/checkout", noEmailKey, `{"amount_usd":19,"save_payment_method":false}`, "", http.StatusCreated},
		{"checkout wallet omitted + spoof dropped", http.MethodPost, "/v1/balance/stripe/checkout", walletKey, `{"amount_usd":19,"save_payment_method":false}`, "", http.StatusCreated},
		{"patch auto-recharge github", http.MethodPatch, "/v1/balance/auto-recharge", ghKey, `{"trigger_usd":5}`, "buyer@example.com", http.StatusOK},
		{"patch auto-recharge wallet spoof dropped", http.MethodPatch, "/v1/balance/auto-recharge", walletKey, `{"trigger_usd":5}`, "", http.StatusOK},
		{"get auto-recharge omits email", http.MethodGet, "/v1/balance/auto-recharge", ghKey, "", "", http.StatusOK},
	}

	for _, tc := range cases {
		mu.Lock()
		gotPath, gotEmail = nil, nil
		mu.Unlock()
		rec := call(tc.method, tc.path, tc.key, tc.body)
		if rec.Code != tc.status {
			t.Fatalf("%s: status=%d want=%d body=%s", tc.name, rec.Code, tc.status, rec.Body.String())
		}
		mu.Lock()
		if len(gotEmail) != 1 || gotEmail[0] != tc.want {
			t.Fatalf("%s: path=%v email=%v want=%q", tc.name, gotPath, gotEmail, tc.want)
		}
		mu.Unlock()
	}
}
