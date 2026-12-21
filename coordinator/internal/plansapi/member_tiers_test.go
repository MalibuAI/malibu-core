package plansapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/augstar/macprovider-coordinator/internal/billing"
	"github.com/augstar/macprovider-coordinator/internal/config"
	"github.com/rs/zerolog"
)

func TestPlansHandlerMemberTiers(t *testing.T) {
	store := openTestBillingStore(t)
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	h := NewHandler(Deps{
		GatewayServiceToken: "gw-secret-token",
		Store:               store,
		Logger:              zerolog.Nop(),
		Now:                 func() time.Time { return now },
	})
	do := func(method, path, account, body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, PlansPrefix+path, bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer gw-secret-token")
		if account != "" {
			req.Header.Set(AccountIDHeader, account)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// Disabled: no member_tiers in the catalog, no member block.
	if rec := do(http.MethodGet, "catalog", "", ""); rec.Code != http.StatusOK || bytes.Contains(rec.Body.Bytes(), []byte("member_tiers")) {
		t.Fatalf("disabled catalog: %d %s", rec.Code, rec.Body.String())
	}

	store.SetMemberTiersConfig(config.MemberTiersConfig{
		Enabled:     true,
		DiscountBps: map[string]int{"starter": 500, "builder": 800, "pro": 1000, "max": 1200},
		Models:      []string{"deepseek/deepseek-v4.1-flash-1214"},
	})

	rec := do(http.MethodGet, "catalog", "", "")
	var cat struct {
		MemberTiers *billing.MemberTiersCatalog `json:"member_tiers"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &cat); err != nil || cat.MemberTiers == nil || len(cat.MemberTiers.Tiers) != 4 {
		t.Fatalf("enabled catalog: %s err=%v", rec.Body.String(), err)
	}

	seedDeposit(t, store, "acct_mt", "n1", 49_000_000, now)
	rec = do(http.MethodGet, "me", "acct_mt", "")
	var me billing.PlanAccountSummary
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil || me.Member == nil || me.Member.Tier != "pro" || me.Member.DiscountBps != 1000 {
		t.Fatalf("me: %s err=%v", rec.Body.String(), err)
	}

	// Deposit plans can no longer be bought; Unlimited is unaffected.
	rec = do(http.MethodPost, "subscribe", "acct_mt", `{"tier":"builder"}`)
	if rec.Code != http.StatusGone || !bytes.Contains(rec.Body.Bytes(), []byte("plans_replaced_by_member_tiers")) {
		t.Fatalf("subscribe while member tiers on: %d %s", rec.Code, rec.Body.String())
	}
	rec = do(http.MethodPost, "subscribe", "acct_mt", `{"tier":"bogus"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown tier while member tiers on: %d %s", rec.Code, rec.Body.String())
	}
	rec = do(http.MethodPost, "subscribe", "acct_mt", `{"tier":" Builder "}`)
	if rec.Code != http.StatusGone {
		t.Fatalf("mixed-case deposit tier: %d %s", rec.Code, rec.Body.String())
	}
	rec = do(http.MethodPost, "subscribe", "acct_mt", `{"tier":"unlimited"}`)
	if rec.Code == http.StatusGone {
		t.Fatalf("unlimited subscribe refused as a deposit plan: %s", rec.Body.String())
	}
}
