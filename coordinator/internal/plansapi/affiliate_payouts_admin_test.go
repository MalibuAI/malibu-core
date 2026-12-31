package plansapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rs/zerolog"
)

func TestAffiliatePayoutsAdminRoutes(t *testing.T) {
	h := NewAffiliatePayoutsAdminHandler(AffiliatePayoutsAdminDeps{OperatorKey: "op-secret", Store: openTestBillingStore(t), Logger: zerolog.Nop()})
	const p = AdminAffiliatePayoutsPath
	for _, c := range []struct {
		method, path, bearer, body string
		code                       int
		want                       string
	}{
		{"GET", p, "", "", http.StatusUnauthorized, "unauthorized"},
		{"GET", p, "wrong", "", http.StatusUnauthorized, "unauthorized"},
		{"GET", p, "op-secret", "", http.StatusOK, `"open":false`},
		{"GET", p + "/gifts?account_id=a", "op-secret", "", http.StatusOK, `"used_credits":0`},
		{"GET", p + "/gifts", "op-secret", "", http.StatusBadRequest, "invalid_payout"},
		{"GET", p + "/apo_1/paid", "op-secret", "", http.StatusMethodNotAllowed, "method_not_allowed"},
		{"POST", p + "/apo_1", "op-secret", "{}", http.StatusNotFound, "not_found"},
		{"POST", p + "/apo_1/refund", "op-secret", "{}", http.StatusNotFound, "not_found"},
		{"POST", p, "op-secret", "{", http.StatusBadRequest, "invalid_json"},
		{"POST", p, "op-secret", `{"by":"operator"}`, http.StatusBadRequest, "invalid_payout"},
		{"POST", p + "/apo_1/cancel", "op-secret", `{"by":"operator","note":"not sent"}`, http.StatusNotFound, "payout_not_found"},
	} {
		req := httptest.NewRequest(c.method, c.path, strings.NewReader(c.body))
		if c.bearer != "" {
			req.Header.Set("Authorization", "Bearer "+c.bearer)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != c.code || !strings.Contains(rec.Body.String(), c.want) {
			t.Errorf("%s %s %s: %d %s", c.method, c.path, c.body, rec.Code, rec.Body)
		}
	}
}
