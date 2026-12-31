package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

func TestCardPaymentsDisabledReachesBuyer(t *testing.T) {
	jsonHeader := http.Header{"Content-Type": []string{"application/json"}}
	const refusal = `{"error":{"type":"permission_error","code":"card_payments_disabled","message":"upstream wording"}}`
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/internal/prepaid/stripe/checkout":
			return responseWithBody(http.StatusForbidden, jsonHeader, refusal), nil
		case "/internal/prepaid/auto-recharge":
			if r.Method == http.MethodPatch {
				return responseWithBody(http.StatusForbidden, jsonHeader, refusal), nil
			}
			return responseWithBody(http.StatusOK, jsonHeader, `{"enabled":false,"card_payments_disabled":true}`), nil
		case "/internal/prepaid/key-budgets":
			return responseWithBody(http.StatusOK, jsonHeader, `{"data":[]}`), nil
		default:
			if strings.HasPrefix(r.URL.Path, "/internal/prepaid/key-budgets/") && r.Method == http.MethodGet {
				return responseWithBody(http.StatusNotFound, jsonHeader, `{}`), nil
			}
		}
		return responseWithBody(http.StatusOK, jsonHeader, `{}`), nil
	})}
	h, store, _, cfg := newRetryHarness(t, client, func(cfg *config.Config) { cfg.Retry503.Enabled = false })
	if err := store.CreateAccount(context.Background(), storage.Account{
		AccountID: "acct-crypto", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: fixedNow(),
	}); err != nil {
		t.Fatal(err)
	}
	key, _ := issueKey(t, store, cfg, "acct-crypto")
	do := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	for _, rec := range []*httptest.ResponseRecorder{
		do(http.MethodPost, "/v1/balance/stripe/checkout", `{"amount_usd":25}`),
		do(http.MethodPatch, "/v1/balance/auto-recharge", `{"enabled":true}`),
	} {
		body := rec.Body.String()
		if rec.Code != http.StatusForbidden || !strings.Contains(body, `"code":"card_payments_disabled"`) || !strings.Contains(body, "Card payments are not available") || !strings.Contains(body, `"retryable":false`) {
			t.Fatalf("refusal: %d %s", rec.Code, body)
		}
	}
	if rec := do(http.MethodGet, "/v1/balance/auto-recharge", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"card_payments_disabled":true`) {
		t.Fatalf("settings: %d %s", rec.Code, rec.Body)
	}
	// A card block is not a freeze: the account stays spendable.
	if spendable, _, ok := parsePrepaidBalance([]byte(`{"available":"5.000000","card_payments_disabled":true}`)); !ok || !spendable {
		t.Fatal("a crypto-only account must stay spendable")
	}
}
