package plansapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
)

func TestAdminCreditGrant(t *testing.T) {
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	if err := store.SyncAccountGoogle(context.Background(), "acct_gift", "1001", now); err != nil {
		t.Fatal(err)
	}
	if err := store.SyncAccountGoogle(context.Background(), "acct_frozen", "1002", now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FreezeAccount(context.Background(), "acct_frozen", "review", now); err != nil {
		t.Fatal(err)
	}
	const op = "op-secret"
	body := `{"account_id":"acct_gift","amount_usd":25,"note":"goodwill","idempotency_key":"gift-1"}`
	for _, tc := range []struct {
		name, operatorKey, method, path, bearer, body string
		code                                          int
		want                                          string
	}{
		{"wrong key", op, http.MethodPost, AdminCreditGrantPath, "wrong", body, 401, "unauthorized"},
		{"no configured key", "", http.MethodPost, AdminCreditGrantPath, "", body, 401, "unauthorized"},
		{"other path", op, http.MethodPost, AdminCreditGrantPath + "/x", op, body, 404, "not_found"},
		{"get", op, http.MethodGet, AdminCreditGrantPath, op, "", 405, "method_not_allowed"},
		{"unknown field", op, http.MethodPost, AdminCreditGrantPath, op, strings.Replace(body, "amount_usd", "amount", 1), 400, "invalid_json"},
		{"fraction", op, http.MethodPost, AdminCreditGrantPath, op, strings.Replace(body, ":25", ":2.5", 1), 400, "invalid_json"},
		{"bad account", op, http.MethodPost, AdminCreditGrantPath, op, strings.Replace(body, "acct_gift", "a b", 1), 400, "invalid_account"},
		{"no amount", op, http.MethodPost, AdminCreditGrantPath, op, strings.Replace(body, `"amount_usd":25,`, "", 1), 400, "invalid_request"},
		{"over cap", op, http.MethodPost, AdminCreditGrantPath, op, strings.Replace(body, ":25", ":25000000", 1), 400, "invalid_request"},
		{"too large", op, http.MethodPost, AdminCreditGrantPath, op, `{"note":"` + strings.Repeat("x", 20<<10) + `"}`, 413, "request_too_large"},
		{"unknown account", op, http.MethodPost, AdminCreditGrantPath, op, strings.Replace(body, "acct_gift", "acct_typo", 1), 404, "account_not_found"},
		{"frozen", op, http.MethodPost, AdminCreditGrantPath, op, strings.Replace(body, "acct_gift", "acct_frozen", 1), 409, "account_blocked"},
		{"grant", op, http.MethodPost, AdminCreditGrantPath, op, body, 200, `"replayed":false`},
		{"replay", op, http.MethodPost, AdminCreditGrantPath, op, body, 200, `"replayed":true`},
		{"key with other amount", op, http.MethodPost, AdminCreditGrantPath, op, strings.Replace(body, ":25", ":30", 1), 409, "idempotency_conflict"},
		{"balance", op, http.MethodPost, AdminCreditGrantPath, op, body, 200, `"bonus_available_credits":25000000`},
	} {
		h := NewCreditGrantHandler(AdminDeps{OperatorKey: tc.operatorKey, Store: store, Logger: zerolog.Nop(), Now: func() time.Time { return now }})
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+tc.bearer)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.code || !strings.Contains(rec.Body.String(), tc.want) {
			t.Fatalf("%s: %d %s", tc.name, rec.Code, rec.Body.String())
		}
	}
}
