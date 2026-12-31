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
	var got []string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Body != nil {
			_, _ = io.ReadAll(r.Body)
		}
		if r.URL.Path == "/internal/prepaid/stripe/checkout" || r.URL.Path == "/internal/prepaid/auto-recharge" {
			mu.Lock()
			got = append(got, strings.Join(r.Header.Values(plansBuyerEmailHeader), "|"))
			mu.Unlock()
		}
		switch r.URL.Path {
		case "/internal/prepaid/key-budgets":
			return responseWithBody(200, http.Header{"Content-Type": {"application/json"}}, `{"locked":false}`), nil
		case "/internal/prepaid/stripe/checkout":
			return responseWithBody(201, http.Header{"Content-Type": {"application/json"}}, `{"session_id":"cs_1","checkout_url":"https://checkout.stripe.com/pay/cs_1","amount_usd":"19","credits":19000000,"save_payment_method":false}`), nil
		default:
			if strings.HasPrefix(r.URL.Path, "/internal/prepaid/key-budgets/") && r.Method == http.MethodGet {
				return responseWithBody(http.StatusNotFound, http.Header{"Content-Type": {"application/json"}}, `{}`), nil
			}
			return responseWithBody(200, http.Header{"Content-Type": {"application/json"}}, `{"enabled":true,"trigger_usd":"5","recharge_usd":"20","monthly_cap_usd":"100"}`), nil
		}
	})}
	h, store, _, cfg := newRetryHarness(t, client, nil)
	ctx := context.Background()
	mk := func(acct, prov, uid, email string) string {
		k := createAccountAndKey(t, store, cfg, acct)
		if err := store.AddAccountIdentity(ctx, storage.AccountIdentity{AccountID: acct, Provider: prov, ProviderUserID: uid, Email: email, CreatedAt: fixedNow()}); err != nil {
			t.Fatal(err)
		}
		return k
	}
	gh, go_, nr, wa := mk("acct_s_gh", "github", "gh_1", "buyer@example.com"), mk("acct_s_go", "google", "g_1", "g@example.com"), mk("acct_s_nr", "github", "gh_2", "1+a@users.noreply.github.com"), mk("acct_s_wa", "evm", "0x00000000000000000000000000000000000000bb", "")
	for _, tc := range []struct {
		m, p, k, b, want string
		code             int
	}{
		{"POST", "/v1/balance/stripe/checkout", gh, `{"amount_usd":19,"save_payment_method":false}`, "buyer@example.com", 201},
		{"POST", "/v1/balance/stripe/checkout", go_, `{"amount_usd":19,"save_payment_method":false}`, "g@example.com", 201},
		{"POST", "/v1/balance/stripe/checkout", nr, `{"amount_usd":19,"save_payment_method":false}`, "", 201},
		{"POST", "/v1/balance/stripe/checkout", wa, `{"amount_usd":19,"save_payment_method":false}`, "", 201},
		{"PATCH", "/v1/balance/auto-recharge", gh, `{"trigger_usd":5}`, "buyer@example.com", 200},
		{"PATCH", "/v1/balance/auto-recharge", wa, `{"trigger_usd":5}`, "", 200},
		{"GET", "/v1/balance/auto-recharge", gh, "", "", 200},
	} {
		mu.Lock()
		got = nil
		mu.Unlock()
		req := httptest.NewRequest(tc.m, tc.p, strings.NewReader(tc.b))
		req.Header.Set("Authorization", "Bearer "+tc.k)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(plansBuyerEmailHeader, "spoof@evil.example")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		mu.Lock()
		ok := rec.Code == tc.code && len(got) == 1 && got[0] == tc.want
		mu.Unlock()
		if !ok {
			t.Fatalf("%s %s: code=%d got=%v want=%q", tc.m, tc.p, rec.Code, got, tc.want)
		}
	}
}
