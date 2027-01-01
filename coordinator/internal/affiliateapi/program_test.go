package affiliateapi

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

func newProgramTestHandler(t *testing.T, enabled bool) (*Handler, *billing.Store, time.Time) {
	t.Helper()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	store := openTestBillingStore(t)
	store.SetAffiliateConfig(config.DefaultAffiliateConfig())
	if err := store.EnsurePartnerIndexes(context.Background()); err != nil {
		t.Fatalf("EnsurePartnerIndexes: %v", err)
	}
	h := NewHandler(Deps{
		GatewayServiceToken:      "gw-secret",
		Store:                    store,
		PartnersEnabled:          enabled,
		PartnersPayableAfterDays: 120,
		Logger:                   zerolog.Nop(),
		Now:                      func() time.Time { return now },
	})
	return h, store, now
}

func doProgramReq(h *Handler, path, accountID string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set(AccountIDHeader, accountID)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestAffiliateProgramRoutes(t *testing.T) {
	// Disabled flag returns 404 on every program route.
	hOff, _, _ := newProgramTestHandler(t, false)
	for _, p := range []string{
		"/internal/affiliate/program/me",
		"/internal/affiliate/program/summary",
		"/internal/affiliate/program/statements",
		"/internal/affiliate/program/timeseries",
	} {
		rec := doProgramReq(hOff, p, "acct_p1")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("disabled %s = %d %s, want 404", p, rec.Code, rec.Body.String())
		}
	}

	h, store, now := newProgramTestHandler(t, true)
	ctx := context.Background()

	// Unenrolled account returns 404 program_not_enrolled.
	rec := doProgramReq(h, "/internal/affiliate/program/me", "acct_unreg")
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "program_not_enrolled") {
		t.Fatalf("unenrolled = %d %s", rec.Code, rec.Body.String())
	}

	if _, err := store.CreatePartner(ctx, billing.Partner{
		Code: "botco", AccountID: "acct_p1", UnlimitedShareBps: 2000, AttributionTermDays: 365, Enabled: true,
	}, now); err != nil {
		t.Fatalf("CreatePartner: %v", err)
	}
	if _, err := store.RecordAffiliateClick(ctx, "botco", now); err != nil {
		t.Fatalf("RecordAffiliateClick: %v", err)
	}

	// All 4 endpoints return 200 for an enrolled account.
	for _, p := range []string{
		"/internal/affiliate/program/me",
		"/internal/affiliate/program/summary",
		"/internal/affiliate/program/statements?month=2026-12",
		"/internal/affiliate/program/timeseries?granularity=week&days=30",
	} {
		r := doProgramReq(h, p, "acct_p1")
		if r.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", p, r.Code, r.Body.String())
		}
		var obj map[string]any
		if err := json.Unmarshal(r.Body.Bytes(), &obj); err != nil {
			t.Fatalf("GET %s invalid JSON: %v", p, err)
		}
		if obj["code"] != "botco" {
			t.Fatalf("GET %s unexpected code: %v", p, obj["code"])
		}
	}

	// Invalid query parameters return 400 invalid_request.
	for _, bad := range []string{
		"/internal/affiliate/program/statements?month=2026-13",
		"/internal/affiliate/program/timeseries?granularity=month",
		"/internal/affiliate/program/timeseries?days=0",
		"/internal/affiliate/program/timeseries?days=-1",
		"/internal/affiliate/program/timeseries?days=abc",
		"/internal/affiliate/program/timeseries?days=999",
	} {
		r := doProgramReq(h, bad, "acct_p1")
		if r.Code != http.StatusBadRequest {
			t.Fatalf("bad %s = %d %s, want 400", bad, r.Code, r.Body.String())
		}
	}
}

func TestAffiliateGoogleIdentityHeaderSyncAndValidation(t *testing.T) {
	store := openTestBillingStore(t)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	affCfg := config.DefaultAffiliateConfig()
	affCfg.Enabled = true
	store.SetAffiliateConfig(affCfg)

	h := NewHandler(Deps{
		GatewayServiceToken: "gw-secret",
		Store:               store,
		PartnersEnabled:     true,
		Now:                 func() time.Time { return now },
	})

	// Referrer requests dashboard with X-MacProvider-Google-User-ID -> synced.
	req := httptest.NewRequest(http.MethodGet, "/internal/affiliate/me", nil)
	req.Header.Set("Authorization", "Bearer gw-secret")
	req.Header.Set(AccountIDHeader, "acct_gg_ref")
	req.Header.Set(GoogleUserIDHeader, "google-sub-777")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("referrer /me = %d %s", rec.Code, rec.Body.String())
	}
	var me struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil || me.Code == "" {
		t.Fatalf("parse /me: %v %s", err, rec.Body.String())
	}

	// Buyer with same Google ID tries to attribute -> blocked as self-referral.
	attrReq := httptest.NewRequest(http.MethodPost, "/internal/affiliate/attribute", strings.NewReader(`{"code":"`+me.Code+`","source":"link"}`))
	attrReq.Header.Set("Authorization", "Bearer gw-secret")
	attrReq.Header.Set("Content-Type", "application/json")
	attrReq.Header.Set(AccountIDHeader, "acct_gg_buyer")
	attrReq.Header.Set(GoogleUserIDHeader, "google-sub-777")
	attrRec := httptest.NewRecorder()
	h.ServeHTTP(attrRec, attrReq)
	if attrRec.Code != http.StatusForbidden || !strings.Contains(attrRec.Body.String(), "self_referral_blocked") {
		t.Fatalf("expected self_referral_blocked 403, got %d %s", attrRec.Code, attrRec.Body.String())
	}

	// Invalid Google ID header returns 400 invalid_google_user_id.
	badReq := httptest.NewRequest(http.MethodGet, "/internal/affiliate/me", nil)
	badReq.Header.Set("Authorization", "Bearer gw-secret")
	badReq.Header.Set(AccountIDHeader, "acct_gg_bad")
	badReq.Header.Set(GoogleUserIDHeader, "invalid id!")
	badRec := httptest.NewRecorder()
	h.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest || !strings.Contains(badRec.Body.String(), "invalid_google_user_id") {
		t.Fatalf("expected invalid_google_user_id 400, got %d %s", badRec.Code, badRec.Body.String())
	}

	// Duplicate Google ID header returns 400 invalid_google_user_id.
	dupReq := httptest.NewRequest(http.MethodGet, "/internal/affiliate/me", nil)
	dupReq.Header.Set("Authorization", "Bearer gw-secret")
	dupReq.Header.Set(AccountIDHeader, "acct_gg_dup")
	dupReq.Header.Add(GoogleUserIDHeader, "google-a")
	dupReq.Header.Add(GoogleUserIDHeader, "google-b")
	dupRec := httptest.NewRecorder()
	h.ServeHTTP(dupRec, dupReq)
	if dupRec.Code != http.StatusBadRequest || !strings.Contains(dupRec.Body.String(), "invalid_google_user_id") {
		t.Fatalf("expected duplicate invalid_google_user_id 400, got %d %s", dupRec.Code, dupRec.Body.String())
	}
}

func TestBuyerGiftsRoute(t *testing.T) {
	h, _, _ := newProgramTestHandler(t, false)
	rec := doProgramReq(h, "/internal/affiliate/gifts", "acct_buyer")
	if got := strings.TrimSpace(rec.Body.String()); rec.Code != http.StatusOK || got != `{"gift":null,"offer":null}` {
		t.Fatalf("gifts = %d %s", rec.Code, got)
	}
	// The GitHub creation time the gateway sends must be a time.
	for raw, want := range map[string]int{"2020-01-02T03:04:05Z": http.StatusOK, "soon": http.StatusBadRequest} {
		req := httptest.NewRequest(http.MethodGet, "/internal/affiliate/gifts", nil)
		req.Header.Set("Authorization", "Bearer gw-secret")
		req.Header.Set(AccountIDHeader, "acct_buyer")
		req.Header.Set(GitHubUserIDHeader, "77")
		req.Header.Set(GitHubCreatedHeader, raw)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("created %q = %d %s", raw, rec.Code, rec.Body.String())
		}
	}
}
