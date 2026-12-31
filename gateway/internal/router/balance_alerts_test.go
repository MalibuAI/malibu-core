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

	"github.com/augstar/macprovider-gateway/internal/config"
	"github.com/augstar/macprovider-gateway/internal/storage"
)

// SPEC-052-R007: the gateway proxies the caller's alert configuration and
// test send, relays only fixed codes, and refuses changes and test sends from
// a key-budget-locked key before reaching the coordinator.
func TestBalanceAlertsGateway(t *testing.T) {
	var mu sync.Mutex
	var alertCalls []string
	budgets := map[string]any{}
	budgetsDown := false
	answer := func() (int, string) {
		return http.StatusOK, `{"threshold_credits":5000000,"enabled":true,"signing_secret":"whsec_x","webhook_url":"https://hooks.example.com/T0/secret-token","internal_note":"x"}`
	}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body []byte
		if r.Body != nil {
			body, _ = io.ReadAll(r.Body)
		}
		mu.Lock()
		defer mu.Unlock()
		jsonHeader := http.Header{"Content-Type": []string{"application/json"}}
		switch {
		case r.URL.Path == "/internal/prepaid/key-budgets" && budgetsDown:
			return responseWithBody(http.StatusInternalServerError, jsonHeader, `{}`), nil
		case r.URL.Path == "/internal/prepaid/key-budgets":
			var data []map[string]any
			for k, b := range budgets {
				data = append(data, map[string]any{"key_id": k, "budget_credits": b, "spent_credits": 0})
			}
			out, _ := json.Marshal(map[string]any{"data": data})
			return responseWithBody(http.StatusOK, jsonHeader, string(out)), nil
		case strings.HasPrefix(r.URL.Path, "/internal/prepaid/balance-alerts"):
			if r.Header.Get(prepaidAccountHeader) != "acct-alerts" {
				t.Errorf("alerts for %q", r.Header.Get(prepaidAccountHeader))
			}
			alertCalls = append(alertCalls, r.Method+" "+r.URL.Path+" "+string(body))
			status, out := answer()
			return responseWithBody(status, jsonHeader, out), nil
		}
		return responseWithBody(http.StatusNotFound, jsonHeader, `{}`), nil
	})}
	h, store, _, cfg := newRetryHarness(t, client, func(cfg *config.Config) { cfg.Retry503.Enabled = false })
	if err := store.CreateAccount(context.Background(), storage.Account{AccountID: "acct-alerts", Status: "active", QuotaClass: "default", ConcurrencyClass: "default", CreatedAt: fixedNow()}); err != nil {
		t.Fatal(err)
	}
	ownerKey, _ := issueKey(t, store, cfg, "acct-alerts")
	agentKey, agent := issueKey(t, store, cfg, "acct-alerts")
	do := func(method, path, key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	calls := func() int { mu.Lock(); defer mu.Unlock(); return len(alertCalls) }

	put := `{"threshold_credits":5000000,"webhook_url":"https://example.com/hook","enabled":true}`
	if rec := do(http.MethodPut, "/v1/balance/alerts", ownerKey, put); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"signing_secret":"whsec_x"`) {
		t.Fatalf("put %d %s", rec.Code, rec.Body)
	}
	if got := alertCalls[0]; got != "PUT /internal/prepaid/balance-alerts "+put {
		t.Fatalf("forwarded %q", got)
	}
	if rec := do(http.MethodGet, "/v1/balance/alerts", ownerKey, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "secret-token") || strings.Contains(rec.Body.String(), "internal_note") {
		t.Fatalf("get %d %s", rec.Code, rec.Body)
	}
	before := calls()
	if rec := do(http.MethodPut, "/v1/balance/alerts", ownerKey, `not json`); rec.Code != http.StatusBadRequest || calls() != before {
		t.Fatalf("non-JSON body %d %s", rec.Code, rec.Body)
	}
	for _, m := range []struct {
		status   int
		body     string
		want     int
		wantCode string
	}{
		{http.StatusBadRequest, `{"error":{"code":"invalid_webhook_url","message":"internal detail"}}`, http.StatusBadRequest, "invalid_webhook_url"},
		{http.StatusBadRequest, `{"error":{"code":"something_else"}}`, http.StatusServiceUnavailable, "balance_alerts_unavailable"},
		{http.StatusNotFound, `{"error":{"code":"not_found"}}`, http.StatusServiceUnavailable, "balance_alerts_unavailable"},
		{http.StatusInternalServerError, `oops`, http.StatusServiceUnavailable, "balance_alerts_unavailable"},
	} {
		answer = func() (int, string) { return m.status, m.body }
		rec := do(http.MethodPut, "/v1/balance/alerts", ownerKey, put)
		if rec.Code != m.want || !strings.Contains(rec.Body.String(), m.wantCode) || strings.Contains(rec.Body.String(), "internal detail") {
			t.Fatalf("coordinator %d %s: %d %s", m.status, m.body, rec.Code, rec.Body)
		}
	}
	answer = func() (int, string) {
		return http.StatusTooManyRequests, `{"error":{"code":"alert_test_rate_limited"}}`
	}
	if rec := do(http.MethodPost, "/v1/balance/alerts/test", ownerKey, ""); rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("rate limited test %d %s", rec.Code, rec.Body)
	}
	answer = func() (int, string) { return http.StatusOK, `{"delivered":true,"status":204,"result":"http_204"}` }
	if rec := do(http.MethodPost, "/v1/balance/alerts/test", ownerKey, ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"delivered":true`) {
		t.Fatalf("test %d %s", rec.Code, rec.Body)
	}

	// A budgeted agent key may read, but not change or test, the alert.
	mu.Lock()
	five := int64(5)
	budgets[agent.KeyID] = &five
	mu.Unlock()
	before = calls()
	for _, req := range [][2]string{{http.MethodPut, "/v1/balance/alerts"}, {http.MethodPost, "/v1/balance/alerts/test"}} {
		if rec := do(req[0], req[1], agentKey, put); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "key_budget_locked") {
			t.Fatalf("locked key %s %s: %d %s", req[0], req[1], rec.Code, rec.Body)
		}
	}
	if calls() != before {
		t.Fatal("a locked key reached the coordinator")
	}
	answer = func() (int, string) {
		return http.StatusOK, `{"threshold_credits":5000000,"enabled":true,"webhook_url":"https://hooks.example.com/T0/secret-token"}`
	}
	if rec := do(http.MethodGet, "/v1/balance/alerts", agentKey, ""); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "secret-token") ||
		strings.Contains(rec.Body.String(), "hooks.example.com") || !strings.Contains(rec.Body.String(), `"webhook_url_masked":true`) {
		t.Fatalf("locked key read %d %s", rec.Code, rec.Body)
	}
	// A lock state the gateway cannot read is refused on every method, so
	// an owner never receives a masked URL.
	mu.Lock()
	budgetsDown = true
	mu.Unlock()
	before = calls()
	for _, req := range [][2]string{{http.MethodGet, "/v1/balance/alerts"}, {http.MethodPut, "/v1/balance/alerts"}, {http.MethodPost, "/v1/balance/alerts/test"}} {
		if rec := do(req[0], req[1], ownerKey, put); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "balance_alerts_unavailable") {
			t.Fatalf("lock check down %s %s: %d %s", req[0], req[1], rec.Code, rec.Body)
		}
	}
	if calls() != before {
		t.Fatal("reached the coordinator without a lock state")
	}
	mu.Lock()
	budgetsDown = false
	mu.Unlock()
	if rec := do(http.MethodDelete, "/v1/balance/alerts", ownerKey, ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("delete %d", rec.Code)
	}
	if rec := do(http.MethodGet, "/v1/balance/alerts/test", ownerKey, ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET test %d", rec.Code)
	}
	if rec := do(http.MethodGet, "/v1/balance/alerts", "", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("no key %d", rec.Code)
	}
}
