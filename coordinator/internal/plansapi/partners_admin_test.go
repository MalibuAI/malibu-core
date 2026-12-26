package plansapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/rs/zerolog"
)

func TestPartnersAdminRoutes(t *testing.T) {
	store := openTestBillingStore(t)
	at := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	h := NewPartnersAdminHandler(PartnersAdminDeps{OperatorKey: "op-secret", Store: store, PayableAfterDays: 60, Logger: zerolog.Nop(), Now: func() time.Time { return at }})
	do := func(method, path, bearer, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	for _, bearer := range []string{"", "wrong"} {
		if rec := do(http.MethodGet, AdminPartnersPath, bearer, ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("bearer %q: %d", bearer, rec.Code)
		}
	}
	noKey := NewPartnersAdminHandler(PartnersAdminDeps{Store: store, Logger: zerolog.Nop()})
	req := httptest.NewRequest(http.MethodGet, AdminPartnersPath, nil)
	req.Header.Set("Authorization", "Bearer ")
	rec := httptest.NewRecorder()
	noKey.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("empty configured key must deny: %d", rec.Code)
	}

	const op = "op-secret"
	for name, c := range map[string]struct {
		body string
		code int
	}{
		"missing terms": {`{"code":"botco","account_id":"acct_p"}`, http.StatusBadRequest},
		"unknown field": {`{"code":"botco","account_id":"acct_p","unlimited_share_bps":2000,"attribution_term_days":365,"x":1}`, http.StatusBadRequest},
		"bad code":      {`{"code":"b","account_id":"acct_p","unlimited_share_bps":2000,"attribution_term_days":365}`, http.StatusBadRequest},
		"share too big": {`{"code":"botco","account_id":"acct_p","unlimited_share_bps":6000,"attribution_term_days":365}`, http.StatusBadRequest},
	} {
		if rec := do(http.MethodPost, AdminPartnersPath, op, c.body); rec.Code != c.code {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	create := `{"code":"botco","account_id":"acct_p","unlimited_share_bps":2000,"attribution_term_days":365,"notes":"first partner"}`
	if rec := do(http.MethodPost, AdminPartnersPath, op, create); rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	if rec := do(http.MethodPost, AdminPartnersPath+"/", op, create); rec.Code != http.StatusConflict {
		t.Fatalf("dup: %d %s", rec.Code, rec.Body)
	}
	rec = do(http.MethodGet, AdminPartnersPath, op, "")
	var list struct {
		Partners []struct {
			Code    string `json:"code"`
			Enabled bool   `json:"enabled"`
		} `json:"partners"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &list) != nil || len(list.Partners) != 1 || !list.Partners[0].Enabled {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	if rec := do(http.MethodPatch, AdminPartnersPath+"/botco", op, `{"enabled":false}`); rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"enabled":false`)) {
		t.Fatalf("patch: %d %s", rec.Code, rec.Body)
	}
	if rec := do(http.MethodPatch, AdminPartnersPath+"/nope", op, `{}`); rec.Code != http.StatusNotFound {
		t.Fatalf("patch missing: %d", rec.Code)
	}
	if rec := do(http.MethodGet, AdminPartnersPath+"/botco/statement", op, ""); rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"balance_due_cents":0`)) {
		t.Fatalf("statement: %d %s", rec.Code, rec.Body)
	}
	if rec := do(http.MethodPost, AdminPartnersPath+"/botco/reconcile", op, ""); rec.Code != http.StatusOK {
		t.Fatalf("reconcile: %d %s", rec.Code, rec.Body)
	}
	if rec := do(http.MethodPost, AdminPartnersPath+"/nope/reconcile", op, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("reconcile missing: %d", rec.Code)
	}
	if rec := do(http.MethodPost, AdminPartnersPath+"/botco/payouts", op, `{"month":"2026-11","amount_cents":100,"reference":"wire-1"}`); rec.Code != http.StatusConflict {
		t.Fatalf("payout nothing due: %d %s", rec.Code, rec.Body)
	}
	if rec := do(http.MethodPost, AdminPartnersPath+"/botco/payouts", op, `{"month":"2026-13","amount_cents":100,"reference":"wire-1"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("payout bad month: %d", rec.Code)
	}
	if rec := do(http.MethodDelete, AdminPartnersPath+"/botco", op, ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("delete: %d", rec.Code)
	}
	if rec := do(http.MethodGet, AdminPartnersPath+"/botco/statement/x", op, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("deep path: %d", rec.Code)
	}
	if rec := do(http.MethodGet, "/admin/partnersx", op, ""); rec.Code != http.StatusNotFound {
		t.Fatalf("prefix sibling: %d", rec.Code)
	}
	if rec := do(http.MethodPost, AdminPartnersPath, op, `{"code":"channel","account_id":"acct_ch","unlimited_share_bps":2000,"attribution_term_days":365}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("reserved channel code: %d %s", rec.Code, rec.Body)
	}
}

func TestPartnersAdminChannelRoute(t *testing.T) {
	store := openTestBillingStore(t)
	at := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	h := NewPartnersAdminHandler(PartnersAdminDeps{
		OperatorKey:      "op-secret",
		Store:            store,
		PayableAfterDays: 60,
		WholesaleAccounts: []billing.PartnerWholesaleAccountSpec{
			{
				AccountID:               "acct_cfg_pool",
				Label:                   "Configured Pool",
				RebateMinMonthlyCredits: 1_000_000,
				RebateBps:               250,
			},
		},
		Logger: zerolog.Nop(),
		Now:    func() time.Time { return at },
	})
	do := func(method, path, bearer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Auth required.
	if rec := do(http.MethodGet, AdminPartnersPath+"/channel", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing auth: %d", rec.Code)
	}
	if rec := do(http.MethodGet, AdminPartnersPath+"/channel", "wrong"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong auth: %d", rec.Code)
	}

	// Strictly GET only (including mixed-case channel guard).
	for _, method := range []string{http.MethodPost, http.MethodPatch, http.MethodPut, http.MethodDelete} {
		if rec := do(method, AdminPartnersPath+"/channel", "op-secret"); rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("%s /channel: %d %s", method, rec.Code, rec.Body)
		}
	}
	if rec := do(http.MethodPatch, AdminPartnersPath+"/CHANNEL", "op-secret"); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PATCH /CHANNEL: %d %s", rec.Code, rec.Body)
	}
	if rec := do(http.MethodGet, AdminPartnersPath+"/channel/extra", "op-secret"); rec.Code != http.StatusNotFound {
		t.Fatalf("GET /channel/extra: %d %s", rec.Code, rec.Body)
	}

	// Invalid query params rejected with 400 invalid_wholesale_account.
	tooMany := make([]string, billing.PartnerChannelMaxWholesaleAccounts)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("acct_extra_%d", i)
	}
	tooManyDups := make([]string, maxWholesaleQueryTokens+1)
	for i := range tooManyDups {
		tooManyDups[i] = "acct_dup"
	}
	for _, path := range []string{
		AdminPartnersPath + "/channel?wholesale_accounts=",
		AdminPartnersPath + "/channel?wholesale_accounts=acct_ok,",
		AdminPartnersPath + "/channel?wholesale_accounts=bad%20id",
		AdminPartnersPath + "/channel?wholesale_accounts=bad%ZZ",
		AdminPartnersPath + "/channel?wholesale_accounts=" + strings.Join(tooMany, ","),
		AdminPartnersPath + "/channel?wholesale_accounts=" + strings.Join(tooManyDups, ","),
	} {
		rec := do(http.MethodGet, path, "op-secret")
		if rec.Code != http.StatusBadRequest || !bytes.Contains(rec.Body.Bytes(), []byte(`"invalid_wholesale_account"`)) {
			t.Fatalf("%s: got %d %s", path, rec.Code, rec.Body)
		}
	}

	// Valid GET merges & dedupes query param with config metadata preserved.
	rec := do(http.MethodGet, AdminPartnersPath+"/channel?wholesale_accounts=acct_cfg_pool,acct_query_1", "op-secret")
	if rec.Code != http.StatusOK {
		t.Fatalf("valid GET /channel: %d %s", rec.Code, rec.Body)
	}
	var got billing.PartnerChannelOverview
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(got.WholesaleAccounts) != 2 {
		t.Fatalf("wholesale len=%d, want 2: %+v", len(got.WholesaleAccounts), got.WholesaleAccounts)
	}
	if got.WholesaleAccounts[0].AccountID != "acct_cfg_pool" || got.WholesaleAccounts[0].Label != "Configured Pool" || got.WholesaleAccounts[0].Rebate.RebateBps != 250 {
		t.Fatalf("config metadata lost: %+v", got.WholesaleAccounts[0])
	}
	if got.WholesaleAccounts[1].AccountID != "acct_query_1" || got.WholesaleAccounts[1].Found {
		t.Fatalf("query account unexpected: %+v", got.WholesaleAccounts[1])
	}
	if got.Affiliates == nil {
		t.Fatalf("affiliates should serialize as [], not null")
	}
}
