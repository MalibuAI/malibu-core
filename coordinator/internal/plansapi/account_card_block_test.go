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

func TestAccountCardBlockAdminRoutes(t *testing.T) {
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	seedDeposit(t, store, "acct_x", "n1", 7_000_000, now)
	h := NewAccountCardBlockHandler(AdminDeps{OperatorKey: "op-secret", Store: store, Logger: zerolog.Nop(), Now: func() time.Time { return now }})
	do := func(method, target, key, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, strings.NewReader(body))
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	blockBody := `{"account_id":"acct_x","note":"crypto only"}`
	for _, tc := range []struct {
		method, target, key, body string
		want                      int
	}{
		{http.MethodPost, AdminAccountCardBlockPath, "", blockBody, http.StatusUnauthorized},
		{http.MethodPost, AdminAccountCardBlockPath, "wrong", blockBody, http.StatusUnauthorized},
		{http.MethodGet, AdminAccountCardBlockPath, "", "", http.StatusUnauthorized},
		{http.MethodDelete, AdminAccountCardBlockPath, "op-secret", "", http.StatusMethodNotAllowed},
		{http.MethodGet, AdminAccountCardUnblockPath, "op-secret", "", http.StatusMethodNotAllowed},
		{http.MethodPost, "/admin/accounts/other", "op-secret", blockBody, http.StatusNotFound},
		{http.MethodPost, AdminAccountCardBlockPath, "op-secret", `{"account_id":"acct_x"}`, http.StatusBadRequest},
		{http.MethodPost, AdminAccountCardBlockPath, "op-secret", `{"account_id":"bad id","note":"x"}`, http.StatusBadRequest},
		{http.MethodPost, AdminAccountCardBlockPath, "op-secret", `{"account_id":"acct_x","note":"x","extra":1}`, http.StatusBadRequest},
		{http.MethodPost, AdminAccountCardBlockPath, "op-secret", `{"account_id":"acct_x","note":"` + strings.Repeat("x", 20<<10) + `"}`, http.StatusRequestEntityTooLarge},
		{http.MethodGet, AdminAccountCardBlockPath + "?account_id=", "op-secret", "", http.StatusBadRequest},
	} {
		if rec := do(tc.method, tc.target, tc.key, tc.body); rec.Code != tc.want {
			t.Fatalf("%s %s %.60s: %d want %d: %s", tc.method, tc.target, tc.body, rec.Code, tc.want, rec.Body)
		}
	}
	noKey := NewAccountCardBlockHandler(AdminDeps{Store: store, Logger: zerolog.Nop()})
	req := httptest.NewRequest(http.MethodPost, AdminAccountCardBlockPath, strings.NewReader(blockBody))
	req.Header.Set("Authorization", "Bearer ")
	rec := httptest.NewRecorder()
	noKey.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unset operator key must refuse: %d", rec.Code)
	}

	type reply struct {
		Changed bool `json:"changed"`
		billing.AccountCardBlockStatus
	}
	post := func(path string) reply {
		t.Helper()
		rec := do(http.MethodPost, path, "op-secret", blockBody)
		var out reply
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Body)
		}
		return out
	}
	if r := post(AdminAccountCardBlockPath); !r.Changed || !r.CardsBlocked || r.UnspentPaidCredits != 7_000_000 || len(r.Blocks) != 1 {
		t.Fatalf("block %+v", r)
	}
	if r := post(AdminAccountCardBlockPath); r.Changed || !r.CardsBlocked || len(r.Blocks) != 1 {
		t.Fatalf("repeat block %+v", r)
	}
	if rec := do(http.MethodGet, AdminAccountCardBlockPath, "op-secret", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"account_id":"acct_x"`) {
		t.Fatalf("list %d %s", rec.Code, rec.Body)
	}
	if r := post(AdminAccountCardUnblockPath); !r.Changed || r.CardsBlocked {
		t.Fatalf("unblock %+v", r)
	}
	if rec := do(http.MethodGet, AdminAccountCardBlockPath, "op-secret", ""); strings.TrimSpace(rec.Body.String()) != `{"blocks":[]}` {
		t.Fatalf("empty list %s", rec.Body)
	}
	if rec := do(http.MethodGet, AdminAccountCardBlockPath+"?account_id=acct_x", "op-secret", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"released_at_utc"`) {
		t.Fatalf("history %d %s", rec.Code, rec.Body)
	}
}
