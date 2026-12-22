package plansapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/rs/zerolog"
)

func TestAccountFreezeAdminRoutes(t *testing.T) {
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	seedDeposit(t, store, "acct_x", "n1", 7_000_000, now)
	h := NewAccountFreezeHandler(AdminDeps{OperatorKey: "op-secret", Store: store, Logger: zerolog.Nop(), Now: func() time.Time { return now }})
	do := func(method, target, key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	freezeBody := `{"account_id":"acct_x","note":"under review"}`
	for _, tc := range []struct {
		method, target, key, body string
		want                      int
	}{
		{http.MethodPost, AdminAccountFreezePath, "", freezeBody, http.StatusUnauthorized},
		{http.MethodPost, AdminAccountFreezePath, "wrong", freezeBody, http.StatusUnauthorized},
		{http.MethodGet, AdminAccountFreezePath, "", "", http.StatusUnauthorized},
		{http.MethodDelete, AdminAccountFreezePath, "op-secret", "", http.StatusMethodNotAllowed},
		{http.MethodGet, AdminAccountUnfreezePath, "op-secret", "", http.StatusMethodNotAllowed},
		{http.MethodPost, "/admin/accounts/other", "op-secret", freezeBody, http.StatusNotFound},
		{http.MethodPost, AdminAccountFreezePath, "op-secret", `{"account_id":"acct_x"}`, http.StatusBadRequest},
		{http.MethodPost, AdminAccountFreezePath, "op-secret", `{"account_id":"bad id","note":"x"}`, http.StatusBadRequest},
		{http.MethodPost, AdminAccountFreezePath, "op-secret", `{"account_id":"acct_x","note":"x","extra":1}`, http.StatusBadRequest},
		{http.MethodPost, AdminAccountFreezePath, "op-secret", `{"account_id":"acct_x","note":"` + strings.Repeat("x", 20<<10) + `"}`, http.StatusRequestEntityTooLarge},
		{http.MethodPost, AdminAccountFreezePath, "op-secret", `{"account_id":"acct_x","note":"x","max_freeze_id":1}`, http.StatusBadRequest},
		{http.MethodPost, AdminAccountUnfreezePath, "op-secret", `{"account_id":"acct_x","note":"x","max_freeze_id":0}`, http.StatusBadRequest},
		{http.MethodPost, AdminAccountUnfreezePath, "op-secret", `{"account_id":"acct_x","note":"x","max_freeze_id":null}`, http.StatusBadRequest},
		{http.MethodPost, AdminAccountUnfreezePath, "op-secret", `{"account_id":"acct_x","note":"x","max_freeze_id":"1"}`, http.StatusBadRequest},
		{http.MethodGet, AdminAccountFreezePath + "?account_id=", "op-secret", "", http.StatusBadRequest},
	} {
		if rec := do(tc.method, tc.target, tc.key, tc.body); rec.Code != tc.want {
			t.Fatalf("%s %s %.60s: %d want %d: %s", tc.method, tc.target, tc.body, rec.Code, tc.want, rec.Body)
		}
	}
	noKey := NewAccountFreezeHandler(AdminDeps{Store: store, Logger: zerolog.Nop()})
	req := httptest.NewRequest(http.MethodPost, AdminAccountFreezePath, strings.NewReader(freezeBody))
	req.Header.Set("Authorization", "Bearer ")
	rec := httptest.NewRecorder()
	noKey.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unset operator key must refuse: %d", rec.Code)
	}

	type reply struct {
		Changed bool `json:"changed"`
		billing.AccountFreezeStatus
	}
	post := func(path string) reply {
		t.Helper()
		rec := do(http.MethodPost, path, "op-secret", freezeBody)
		var out reply
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
		return out
	}
	if r := post(AdminAccountFreezePath); !r.Changed || !r.Frozen || !r.SpendBlocked || r.UnspentPaidCredits != 7_000_000 || len(r.Freezes) != 1 {
		t.Fatalf("freeze %+v", r)
	}
	if r := post(AdminAccountFreezePath); r.Changed || !r.Frozen || len(r.Freezes) != 1 {
		t.Fatalf("repeat freeze %+v", r)
	}
	if rec := do(http.MethodGet, AdminAccountFreezePath, "op-secret", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"account_id":"acct_x"`) {
		t.Fatalf("list %d %s", rec.Code, rec.Body)
	}
	if r := post(AdminAccountUnfreezePath); !r.Changed || r.Frozen || r.SpendBlocked {
		t.Fatalf("unfreeze %+v", r)
	}
	if rec := do(http.MethodGet, AdminAccountFreezePath, "op-secret", ""); strings.TrimSpace(rec.Body.String()) != `{"freezes":[]}` {
		t.Fatalf("empty list %s", rec.Body)
	}
	if rec := do(http.MethodGet, AdminAccountFreezePath+"?account_id=acct_x", "op-secret", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"released_at_utc"`) {
		t.Fatalf("history %d %s", rec.Code, rec.Body)
	}
}
