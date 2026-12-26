package plansapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/rs/zerolog"
)

func TestAdminUnlimitedGrant(t *testing.T) {
	store := openTestBillingStore(t)
	cfg := config.DefaultUnlimitedPlanConfig()
	cfg.RevocationEnabled = true
	store.SetUnlimitedPlanConfig(cfg)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	if err := store.SyncAccountGoogle(context.Background(), "acct_gift", "1001", now); err != nil {
		t.Fatal(err)
	}
	do := func(operatorKey, method, path, bearer, body string) *httptest.ResponseRecorder {
		h := NewUnlimitedGrantHandler(AdminDeps{OperatorKey: operatorKey, Store: store, Logger: zerolog.Nop(), Now: func() time.Time { return now }})
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+bearer)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	const op = "op-secret"
	body := `{"account_id":"acct_gift","note":"goodwill month","idempotency_key":"gift-1"}`
	for _, tc := range []struct {
		name, operatorKey, method, path, bearer, body string
		code                                          int
		want                                          string
	}{
		{"wrong key", op, http.MethodPost, AdminUnlimitedGrantPath, "wrong", body, 401, "unauthorized"},
		{"no configured key", "", http.MethodPost, AdminUnlimitedGrantPath, "", body, 401, "unauthorized"},
		{"other path", op, http.MethodPost, AdminUnlimitedGrantPath + "/x", op, body, 404, "not_found"},
		{"get", op, http.MethodGet, AdminUnlimitedGrantPath, op, "", 405, "method_not_allowed"},
		{"unknown field", op, http.MethodPost, AdminUnlimitedGrantPath, op, `{"account_id":"acct_gift","days":90}`, 400, "invalid_json"},
		{"bad account", op, http.MethodPost, AdminUnlimitedGrantPath, op, `{"account_id":"a b","note":"n","idempotency_key":"k"}`, 400, "invalid_account"},
		{"no note", op, http.MethodPost, AdminUnlimitedGrantPath, op, `{"account_id":"acct_gift","idempotency_key":"k"}`, 400, "invalid_request"},
		{"too large", op, http.MethodPost, AdminUnlimitedGrantPath, op, `{"note":"` + strings.Repeat("x", 20<<10) + `"}`, 413, "request_too_large"},
		{"unknown account", op, http.MethodPost, AdminUnlimitedGrantPath, op, strings.Replace(body, "acct_gift", "acct_typo", 1), 404, "account_not_found"},
		{"grant", op, http.MethodPost, AdminUnlimitedGrantPath, op, body, 200, `"replayed":false`},
		{"replay", op, http.MethodPost, AdminUnlimitedGrantPath, op, body, 200, `"replayed":true`},
		{"key with other note", op, http.MethodPost, AdminUnlimitedGrantPath, op, strings.Replace(body, "goodwill", "other", 1), 409, "plan_idempotency_conflict"},
		{"already live", op, http.MethodPost, AdminUnlimitedGrantPath, op, strings.Replace(body, "gift-1", "gift-2", 1), 409, "plan_already_active"},
	} {
		rec := do(tc.operatorKey, tc.method, tc.path, tc.bearer, tc.body)
		if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.want) {
			t.Fatalf("%s: %d %s", tc.name, rec.Code, rec.Body.String())
		}
	}
	cfg.RevocationEnabled = false
	store.SetUnlimitedPlanConfig(cfg)
	if rec := do(op, http.MethodPost, AdminUnlimitedGrantPath, op, strings.Replace(body, "gift-1", "gift-3", 1)); rec.Code != 503 || !strings.Contains(rec.Body.String(), "revocation_disabled") {
		t.Fatalf("revocation off: %d %s", rec.Code, rec.Body.String())
	}
	var res billing.GrantUnlimitedResult
	rec := do(op, http.MethodPost, AdminUnlimitedGrantPath, op, body)
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil || !res.Unlimited.Active || res.PeriodEndUTC != "2027-01-25T12:00:00Z" {
		t.Fatalf("response = %+v %v", res, err)
	}
}
