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
